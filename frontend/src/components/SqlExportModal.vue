<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import {
  AlertOctagon,
  AlertTriangle,
  CheckCircle2,
  Download,
  FolderOpen,
  Info,
  Loader2,
  Plus,
  RefreshCw,
  XCircle,
} from 'lucide-vue-next'
import { api, parseAppError } from '@/api/client'
import {
  EngineType,
  ErrorCode,
  TransferKind,
  TransferStatus,
  type AppError,
  type ExportSQLPreview,
  type TransferResult,
} from '@/api/types'
import { useI18n, type MessageKey, type MessageParams } from '@/i18n'
import { useConnectionsStore } from '@/stores/connections'
import { useSchemaStore } from '@/stores/schema'
import { useTransferStore } from '@/stores/transfer'
import { useUiStore } from '@/stores/ui'
import { envColorHex, formatBytes, formatDuration } from '@/utils/format'
import { runWithSSHChallenges } from '@/utils/sshChallenge'
import { AlertBanner, ProgressBar } from '@/components/ui'
import BaseModal from './BaseModal.vue'

const { t } = useI18n()
const uiStore = useUiStore()
const connStore = useConnectionsStore()
const schemaStore = useSchemaStore()
const transferStore = useTransferStore()

const req = computed(() => uiStore.sqlExportModal)
const conn = computed(() => (req.value ? connStore.getConnection(req.value.connectionId) : undefined))
const activeConn = computed(() => (req.value ? connStore.getActive(req.value.connectionId) : undefined))
const isOracle = computed(() => (activeConn.value?.detectedType || conn.value?.driver) === EngineType.EngineOracle)

const selectedTables = ref<string[]>([])
const includeDdl = ref(true)
const includeData = ref(true)
const includeDropTable = ref(false)
const batchRows = ref(100)
const filePath = ref('')

type LocalizedNotice =
  | { kind: 'i18n'; key: MessageKey; params?: MessageParams }
  | { kind: 'raw'; text: string }

const preview = ref<ExportSQLPreview | null>(null)
const previewLoading = ref(false)
const previewError = ref<AppError | null>(null)
const invalidatedNoticeState = ref<LocalizedNotice | null>(null)
const invalidatedNotice = computed(() => {
  const state = invalidatedNoticeState.value
  if (!state) return ''
  return state.kind === 'i18n' ? t(state.key, state.params) : state.text
})
const pickingPath = ref(false)

const activeTaskId = ref('')
const result = ref<TransferResult | null>(null)
const runError = ref<AppError | null>(null)
const runErrorFallbackKey = ref<MessageKey | null>(null)
const runErrorMessage = computed(() =>
  runErrorFallbackKey.value ? t(runErrorFallbackKey.value) : (runError.value?.message ?? ''),
)

let previewSeq = 0
let modalConnEpoch = 0
let lastPreviewedKey = ''

const previewInputKey = computed(() => {
  if (!req.value) return ''
  return `${req.value.connectionId}\0${req.value.database}\0${req.value.schema}\0${selectedTables.value.join('\u0001')}\0${includeDdl.value ? 1 : 0}\0${includeData.value ? 1 : 0}`
})

const activeTask = computed(() => (activeTaskId.value ? transferStore.getTask(activeTaskId.value) : undefined))
const isRunning = computed(() => Boolean(activeTaskId.value && transferStore.isTaskRunning(activeTaskId.value)))
const selectedTableSet = computed(() => new Set(selectedTables.value))

const availableTables = computed<string[]>(() => {
  if (!req.value) return []
  const effectiveDb = schemaStore.resolveEffectiveDatabase(req.value.connectionId, req.value.database)
  const key = schemaStore.objKey(req.value.connectionId, effectiveDb, req.value.schema)
  const fromCatalog = (schemaStore.objectsMap[key]?.tables ?? []).map((t) => t.name)
  const seen = new Set<string>()
  const merged: string[] = []
  for (const name of [...fromCatalog, ...selectedTables.value]) {
    if (!name || seen.has(name)) continue
    seen.add(name)
    merged.push(name)
  }
  return merged
})

const targetSummary = computed(() => {
  if (!req.value) return ''
  const parts: string[] = []
  if (activeConn.value?.capabilities.hasDatabases !== false && req.value.database) {
    parts.push(req.value.database)
  }
  if (req.value.schema) {
    parts.push(req.value.schema)
  }
  return parts.join(' / ')
})

const unsupportedObjects = computed(() => preview.value?.unsupportedObjects ?? [])
const externalFkParents = computed(() => preview.value?.externalFkParents ?? [])
const crossSchemaFkParents = computed(() => preview.value?.crossSchemaFkParents ?? [])
const snapshotWarnings = computed(() => preview.value?.snapshotWarnings ?? [])

const canStartExport = computed(() => {
  if (!req.value || isRunning.value || previewLoading.value) return false
  if (selectedTables.value.length === 0) return false
  if (!includeDdl.value && !includeData.value) return false
  if (!filePath.value.trim()) return false
  if (!preview.value || !preview.value.canExport) return false
  if (unsupportedObjects.value.length > 0) return false
  if (invalidatedNotice.value) return false
  return true
})

const resultBadge = computed(() => {
  switch (result.value?.status) {
    case TransferStatus.TransferStatusSucceeded:
      return { label: t('tools.sqlExport.statusSucceeded'), cls: 'bg-success-soft text-success', icon: CheckCircle2 }
    case TransferStatus.TransferStatusCanceled:
      return { label: t('tools.common.canceled'), cls: 'bg-warning-soft text-warning', icon: AlertTriangle }
    default:
      return { label: t('tools.sqlExport.statusFailed'), cls: 'bg-danger-soft text-danger', icon: XCircle }
  }
})

function toggleTable(name: string) {
  if (isRunning.value) return
  if (selectedTables.value.includes(name)) {
    selectedTables.value = selectedTables.value.filter((t) => t !== name)
  } else {
    selectedTables.value = [...selectedTables.value, name]
  }
}

function selectAllTables() {
  if (isRunning.value) return
  selectedTables.value = [...availableTables.value]
}

function clearAllTables() {
  if (isRunning.value) return
  selectedTables.value = []
}

function addMissingParents() {
  if (isRunning.value || externalFkParents.value.length === 0) return
  const next = new Set(selectedTables.value)
  for (const parent of externalFkParents.value) {
    if (parent) next.add(parent)
  }
  selectedTables.value = Array.from(next)
}

async function pickSavePath() {
  if (!req.value || isRunning.value || pickingPath.value) return
  pickingPath.value = true
  try {
    const base = req.value.schema || req.value.database || conn.value?.name || 'export'
    const safeBase = base.replace(/[^a-zA-Z0-9._-]+/g, '_')
    const picked = await api.pickExportSQLPath(`${safeBase}.sql`)
    if (picked && picked.trim()) {
      filePath.value = picked.trim()
    }
  } catch (err) {
    const appErr = parseAppError(err)
    uiStore.notify('warning', t('tools.sqlExport.pickPathFailed'), appErr.message)
  } finally {
    pickingPath.value = false
  }
}

async function loadPreview() {
  const curReq = req.value
  if (!curReq) return
  const seq = ++previewSeq
  lastPreviewedKey = previewInputKey.value
  invalidatedNoticeState.value = null
  previewError.value = null

  if (selectedTables.value.length === 0 || (!includeDdl.value && !includeData.value)) {
    preview.value = null
    previewLoading.value = false
    return
  }

  previewLoading.value = true
  const payload = {
    connectionId: curReq.connectionId,
    database: curReq.database,
    schema: curReq.schema,
    tables: [...selectedTables.value],
    includeDdl: includeDdl.value,
    includeData: includeData.value,
  }
  const capturedConnEpoch = connStore.getConnectionEpoch(curReq.connectionId)
  modalConnEpoch = capturedConnEpoch

  const outcome = await runWithSSHChallenges<ExportSQLPreview>({
    run: (secret) =>
      secret
        ? api.previewExportSQLWithSSHSecret(payload, secret.secret, secret.saveSecret)
        : api.previewExportSQL(payload),
    isStillCurrent: () => seq === previewSeq && Boolean(req.value) && req.value?.connectionId === curReq.connectionId,
    onTrustHostKey: (hostPort, algorithm, fingerprint) => api.trustSSHHostKey(hostPort, algorithm, fingerprint),
    onCredentialSaved: () => {
      void connStore.loadConnections()
    },
  })

  if (seq !== previewSeq || !req.value) return
  previewLoading.value = false

  if (outcome.ok) {
    preview.value = outcome.value
    if (connStore.getConnectionEpoch(curReq.connectionId) !== capturedConnEpoch) {
      invalidatedNoticeState.value = { kind: 'i18n', key: 'tools.sqlExport.previewInvalidated' }
    }
    return
  }
  preview.value = null
  if (outcome.error) {
    previewError.value = outcome.error
  }
}

watch(includeDdl, (next) => {
  if (!next) {
    includeDropTable.value = false
  }
})

watch(
  req,
  (nextReq) => {
    previewSeq++
    lastPreviewedKey = ''
    preview.value = null
    previewError.value = null
    invalidatedNoticeState.value = null
    result.value = null
    runError.value = null
    runErrorFallbackKey.value = null
    activeTaskId.value = ''
    filePath.value = ''
    includeDdl.value = true
    includeData.value = true
    includeDropTable.value = false
    batchRows.value = 100
    if (nextReq) {
      selectedTables.value = Array.from(new Set(nextReq.tables.filter(Boolean)))
      modalConnEpoch = connStore.getConnectionEpoch(nextReq.connectionId)
      void loadPreview()
    } else {
      selectedTables.value = []
    }
  },
  { immediate: true },
)

watch(
  [() => selectedTables.value.join('\0'), includeDdl, includeData],
  () => {
    if (!req.value || isRunning.value) return
    if (previewInputKey.value === lastPreviewedKey) return
    if (result.value || runError.value) {
      result.value = null
      runError.value = null
      runErrorFallbackKey.value = null
    }
    void loadPreview()
  },
)

watch(
  () => (req.value ? connStore.getConnectionEpoch(req.value.connectionId) : 0),
  (nextEpoch) => {
    if (!req.value || isRunning.value || !preview.value) return
    if (nextEpoch !== modalConnEpoch) {
      invalidatedNoticeState.value = { kind: 'i18n', key: 'tools.sqlExport.previewInvalidated' }
    }
  },
)

async function handleStartExport() {
  const curReq = req.value
  const curPreview = preview.value
  if (!curReq || !curPreview || !canStartExport.value) return

  const clampedBatch = Math.max(1, Math.min(500, Math.floor(Number(batchRows.value) || 100)))
  batchRows.value = clampedBatch

  const taskId = transferStore.generateTaskId(TransferKind.TransferKindExportSQL)
  activeTaskId.value = taskId
  result.value = null
  runError.value = null
  runErrorFallbackKey.value = null
  invalidatedNoticeState.value = null

  const exportPayload = {
    taskId,
    connectionId: curReq.connectionId,
    database: curReq.database,
    schema: curReq.schema,
    tables: [...selectedTables.value],
    filePath: filePath.value.trim(),
    includeDdl: includeDdl.value,
    includeData: includeData.value,
    includeDropTable: includeDdl.value && includeDropTable.value,
    batchRows: clampedBatch,
    targetSnapshot: curPreview.targetSnapshot,
  }

  transferStore.startTask({
    taskId,
    kind: TransferKind.TransferKindExportSQL,
    connectionId: curReq.connectionId,
    database: curReq.database,
    schema: curReq.schema,
    filePath: exportPayload.filePath,
    totalTables: exportPayload.tables.length,
  })

  const outcome = await runWithSSHChallenges<TransferResult>({
    run: (secret) =>
      secret
        ? api.exportTablesSQLWithSSHSecret(exportPayload, secret.secret, secret.saveSecret)
        : api.exportTablesSQL(exportPayload),
    isStillCurrent: () => activeTaskId.value === taskId,
    onTrustHostKey: (hostPort, algorithm, fingerprint) => api.trustSSHHostKey(hostPort, algorithm, fingerprint),
    onCredentialSaved: () => {
      void connStore.loadConnections()
    },
  })

  if (outcome.ok) {
    transferStore.finishTask(taskId, outcome.value)
    if (activeTaskId.value === taskId) {
      result.value = outcome.value
    }
    if (outcome.value.status === TransferStatus.TransferStatusSucceeded) {
      uiStore.notify(
        'success',
        t('tools.sqlExport.notifySucceededTitle'),
        t('tools.sqlExport.notifySucceededDetail', {
          tables: outcome.value.tablesExported ?? 0,
          rows: outcome.value.rowsExported ?? 0,
        }),
      )
    } else if (outcome.value.status === TransferStatus.TransferStatusCanceled) {
      uiStore.notify('info', t('tools.sqlExport.notifyCanceledTitle'), t('tools.sqlExport.notifyCanceledDetail'))
    }
    return
  }

  const fallbackKey: MessageKey | null = outcome.error
    ? null
    : outcome.canceled
      ? 'tools.sqlExport.errCanceled'
      : 'tools.sqlExport.errAborted'
  const err: AppError = outcome.error ?? {
    code: ErrorCode.ErrStatementCanceled,
    message: t(fallbackKey!),
    retrySafe: false,
  }
  transferStore.failTask(taskId, err)
  if (activeTaskId.value !== taskId) return
  if (err.code === ErrorCode.ErrPlanInvalidated) {
    invalidatedNoticeState.value = err.message
      ? { kind: 'raw', text: err.message }
      : { kind: 'i18n', key: 'tools.sqlExport.planInvalidatedFallback' }
    preview.value = null
  } else {
    runErrorFallbackKey.value = fallbackKey
    runError.value = err
  }
}

async function handleCancelTransfer() {
  if (!activeTaskId.value || !isRunning.value) return
  await transferStore.cancelTransfer(activeTaskId.value)
}

function handleClose() {
  if (isRunning.value) return
  uiStore.closeSqlExportModal()
}
</script>

<template>
  <BaseModal
    :open="Boolean(req)"
    max-width-class="max-w-2xl"
    max-height-class="max-h-[88vh]"
    z-index-class="z-50"
    test-id="sql-export-modal"
    @close="handleClose"
  >
    <template #header>
      <div class="flex items-center gap-2 min-w-0">
        <span
          class="w-2.5 h-2.5 rounded-full shrink-0"
          :style="{ background: envColorHex(conn?.envColor) }"
        />
        <Download class="w-4 h-4 shrink-0 text-accent" />
        <span class="font-semibold text-sm text-ink truncate">{{ t('tools.sqlExport.title') }}</span>
      </div>
    </template>

    <div v-if="req" class="p-5 space-y-4 overflow-y-auto text-xs">
      <!-- Target Scope Summary -->
      <div class="rounded-lg border border-border bg-subtle px-3 py-2 flex flex-wrap items-center justify-between gap-2">
        <div class="min-w-0">
          <span class="text-ink-muted">{{ t('tools.sqlExport.sourceLabel') }}</span>
          <span class="font-medium text-ink">{{ conn?.name || req.connectionId }}</span>
          <span v-if="targetSummary" class="font-mono-tabular text-ink-secondary"> · {{ targetSummary }}</span>
        </div>
        <span class="text-[11px] text-ink-muted">{{ t('tools.sqlExport.subtitle') }}</span>
      </div>

      <!-- Oracle Export Semantics Notice -->
      <div
        v-if="isOracle"
        data-testid="export-oracle-notice"
        class="rounded-lg border border-border bg-subtle px-3 py-2 flex items-start gap-2 text-ink-secondary leading-relaxed"
      >
        <Info class="w-4 h-4 shrink-0 mt-0.5 text-accent" />
        <span>
          {{ t('tools.sqlExport.oracleNoticePrefix') }}<code class="font-mono-tabular">SET TRANSACTION READ ONLY</code>{{ t('tools.sqlExport.oracleNoticeMid1') }}<code class="font-mono-tabular">/</code>{{ t('tools.sqlExport.oracleNoticeMid2') }}<code class="font-mono-tabular">START WITH LIMIT VALUE</code>{{ t('tools.sqlExport.oracleNoticeMid3') }}<code class="font-mono-tabular">NEXTVAL</code>{{ t('tools.sqlExport.oracleNoticeMid4') }}<code class="font-mono-tabular">CLOB</code>/<code class="font-mono-tabular">NCLOB</code>/<code class="font-mono-tabular">BLOB</code>/<code class="font-mono-tabular">RAW</code>{{ t('tools.sqlExport.oracleNoticeMid5') }}<code class="font-mono-tabular">NULL</code>{{ t('tools.sqlExport.oracleNoticeMid6') }}<code class="font-mono-tabular">EMPTY_CLOB()</code>/<code class="font-mono-tabular">EMPTY_BLOB()</code>{{ t('tools.sqlExport.oracleNoticeSuffix') }}
        </span>
      </div>

      <!-- Plan Invalidated Banner -->
      <div
        v-if="invalidatedNotice"
        data-testid="export-invalidated-banner"
        class="rounded-lg border border-warning bg-warning-soft text-warning px-3 py-2.5 flex items-start justify-between gap-3"
      >
        <div class="flex items-start gap-2 min-w-0">
          <AlertTriangle class="w-4 h-4 shrink-0 mt-0.5" />
          <span>{{ invalidatedNotice }}</span>
        </div>
        <button
          type="button"
          data-testid="export-repreview-btn"
          class="btn btn-xs shrink-0"
          :disabled="previewLoading || isRunning"
          @click="loadPreview"
        >
          <RefreshCw class="w-3 h-3" />
          {{ t('tools.common.repreview') }}
        </button>
      </div>

      <!-- Table Selection -->
      <div class="space-y-1.5">
        <div class="flex items-center justify-between gap-2">
          <span class="font-medium text-ink">
            {{ t('tools.sqlExport.selectTablesPrefix') }}<span class="font-mono-tabular text-accent-text">{{ selectedTables.length }}</span>{{ t('tools.sqlExport.selectCountSuffix', { total: availableTables.length }) }}
          </span>
          <div class="flex items-center gap-1.5">
            <button type="button" class="btn btn-ghost btn-xs" :disabled="isRunning" @click="selectAllTables">
              {{ t('tools.common.selectAll') }}
            </button>
            <button type="button" class="btn btn-ghost btn-xs" :disabled="isRunning" @click="clearAllTables">
              {{ t('tools.common.clear') }}
            </button>
          </div>
        </div>
        <div class="max-h-36 overflow-y-auto rounded-lg border border-border bg-canvas p-2 flex flex-wrap gap-1.5">
          <label
            v-for="tbl in availableTables"
            :key="tbl"
            class="inline-flex items-center gap-1.5 px-2 py-1 rounded border text-xs cursor-pointer select-none"
            :class="
              selectedTableSet.has(tbl)
                ? 'border-accent bg-accent-soft text-accent-text font-medium'
                : 'border-border bg-surface text-ink-secondary hover:bg-subtle'
            "
          >
            <input
              type="checkbox"
              :data-testid="`export-table-check-${tbl}`"
              :checked="selectedTableSet.has(tbl)"
              :disabled="isRunning"
              @change="toggleTable(tbl)"
            />
            <span class="font-mono-tabular">{{ tbl }}</span>
          </label>
          <span v-if="availableTables.length === 0" class="text-ink-muted px-1 py-1">
            {{ t('tools.sqlExport.noTables') }}
          </span>
        </div>
      </div>

      <!-- Export Content & Batch Options -->
      <div class="rounded-lg border border-border bg-canvas p-3 space-y-2.5">
        <div class="flex flex-wrap items-center gap-4">
          <label class="inline-flex items-center gap-1.5 cursor-pointer select-none text-ink">
            <input
              v-model="includeDdl"
              data-testid="export-opt-ddl"
              type="checkbox"
              :disabled="isRunning"
            />
            <span>{{ t('tools.sqlExport.includeDdl') }}</span>
          </label>
          <label class="inline-flex items-center gap-1.5 cursor-pointer select-none text-ink">
            <input
              v-model="includeData"
              data-testid="export-opt-data"
              type="checkbox"
              :disabled="isRunning"
            />
            <span>{{ t('tools.sqlExport.includeData') }}</span>
          </label>
        </div>

        <div class="flex flex-wrap items-center justify-between gap-3 pt-1 border-t border-border/60">
          <label
            class="inline-flex items-center gap-1.5 select-none"
            :class="!includeDdl ? 'text-ink-faint cursor-not-allowed' : 'text-ink cursor-pointer'"
            :title="!includeDdl ? t('tools.sqlExport.dropDisabledTitle') : t('tools.sqlExport.dropEnabledTitle')"
          >
            <input
              v-model="includeDropTable"
              data-testid="export-opt-drop"
              type="checkbox"
              :disabled="!includeDdl || isRunning"
            />
            <span>{{ t('tools.sqlExport.includeDropTable') }}</span>
          </label>

          <label v-if="includeData && !isOracle" class="inline-flex items-center gap-1.5 text-ink-secondary">
            <span>{{ t('tools.sqlExport.batchRowsLabel') }}</span>
            <input
              v-model.number="batchRows"
              data-testid="export-batch-rows"
              type="number"
              min="1"
              max="500"
              class="input-field input-field-sm w-20 font-mono-tabular"
              :disabled="isRunning"
            />
          </label>
          <span v-else-if="includeData && isOracle" class="text-[11px] text-ink-muted">
            {{ t('tools.sqlExport.oracleBatchNote') }}
          </span>
        </div>

        <div v-if="!includeDdl && !includeData" class="text-danger text-[11px]">
          {{ t('tools.sqlExport.requireDdlOrData') }}
        </div>
      </div>

      <!-- Target File Path -->
      <div class="space-y-1.5">
        <label class="font-medium text-ink block">{{ t('tools.sqlExport.filePathLabel') }}</label>
        <div class="flex items-center gap-2">
          <input
            v-model="filePath"
            data-testid="export-file-path-input"
            type="text"
            class="input-field input-field-sm flex-1 font-mono-tabular"
            :placeholder="t('tools.sqlExport.filePathPlaceholder')"
            :disabled="isRunning"
          />
          <button
            type="button"
            data-testid="export-pick-path-btn"
            class="btn btn-sm shrink-0"
            :disabled="isRunning || pickingPath"
            @click="pickSavePath"
          >
            <Loader2 v-if="pickingPath" class="w-3.5 h-3.5 animate-spin" />
            <FolderOpen v-else class="w-3.5 h-3.5" />
            {{ t('tools.common.chooseSavePath') }}
          </button>
        </div>
      </div>

      <!-- Preview Loading / Error -->
      <div
        v-if="previewLoading"
        data-testid="export-preview-loading"
        class="rounded-lg border border-border bg-subtle px-3 py-2.5 flex items-center gap-2 text-ink-muted"
      >
        <Loader2 class="w-3.5 h-3.5 animate-spin" />
        <span>{{ t('tools.sqlExport.previewLoading') }}</span>
      </div>

      <div
        v-else-if="previewError"
        data-testid="export-preview-error"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 flex items-start justify-between gap-2"
      >
        <div class="flex items-start gap-2 min-w-0">
          <AlertOctagon class="w-4 h-4 shrink-0 mt-0.5" />
          <div class="min-w-0">
            <div class="font-semibold">{{ t('tools.sqlExport.previewErrorTitle', { code: previewError.code }) }}</div>
            <div class="mt-0.5 break-all">{{ previewError.message }}</div>
          </div>
        </div>
        <button type="button" class="btn btn-xs shrink-0" @click="loadPreview">{{ t('tools.common.retry') }}</button>
      </div>

      <!-- Preview Findings: Unsupported Objects, Missing FK Parents, Cross-Schema Prerequisites, Snapshot Warnings -->
      <template v-else-if="preview">
        <div
          v-if="unsupportedObjects.length > 0"
          data-testid="export-unsupported-banner"
          class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 space-y-1.5"
        >
          <div class="font-semibold flex items-center gap-1.5">
            <AlertOctagon class="w-4 h-4 shrink-0" />
            {{ t('tools.sqlExport.unsupportedTitle') }}
          </div>
          <ul class="m-0 pl-5 space-y-1">
            <li v-for="obj in unsupportedObjects" :key="obj.table">
              <span class="font-mono-tabular font-semibold">{{ obj.table }}</span>{{ t('tools.common.colonSep') }}{{ (obj.reasons ?? []).join(t('tools.common.semicolonSep')) }}
            </li>
          </ul>
        </div>

        <div
          v-if="externalFkParents.length > 0"
          data-testid="export-external-fk-banner"
          class="rounded-lg border border-warning bg-warning-soft text-warning px-3 py-2.5 space-y-1.5"
        >
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div class="font-semibold flex items-center gap-1.5">
              <AlertTriangle class="w-4 h-4 shrink-0" />
              {{ t('tools.sqlExport.externalFkTitle', { count: externalFkParents.length }) }}
            </div>
            <button
              type="button"
              data-testid="export-add-missing-parents-btn"
              class="btn btn-xs shrink-0"
              :disabled="isRunning"
              @click="addMissingParents"
            >
              <Plus class="w-3 h-3" />
              {{ t('tools.sqlExport.addMissingParents') }}
            </button>
          </div>
          <div class="font-mono-tabular text-[11px] break-all">
            {{ externalFkParents.join(', ') }}
          </div>
          <p class="m-0 text-[11px] opacity-90">
            {{ t('tools.sqlExport.externalFkNote') }}
          </p>
        </div>

        <div
          v-if="crossSchemaFkParents.length > 0"
          data-testid="export-cross-schema-fk-banner"
          class="rounded-lg border border-border bg-subtle text-ink-secondary px-3 py-2 space-y-1"
        >
          <div class="font-medium flex items-center gap-1.5 text-ink">
            <Info class="w-3.5 h-3.5 shrink-0 text-accent" />
            {{ t('tools.sqlExport.crossSchemaFkTitle') }}
          </div>
          <div class="font-mono-tabular text-[11px] break-all">{{ crossSchemaFkParents.join(', ') }}</div>
          <p class="m-0 text-[11px] text-ink-muted">
            {{ t('tools.sqlExport.crossSchemaFkNote') }}
          </p>
        </div>

        <ul
          v-if="snapshotWarnings.length > 0"
          data-testid="export-snapshot-warnings"
          class="m-0 pl-5 pr-3 py-2.5 space-y-1 rounded-lg border border-warning bg-warning-soft text-warning"
        >
          <li v-for="(w, idx) in snapshotWarnings" :key="idx" class="leading-relaxed">
            {{ w }}
          </li>
        </ul>
      </template>

      <!-- Live Progress Panel -->
      <div
        v-if="isRunning && activeTask"
        data-testid="export-progress-panel"
        class="rounded-lg border border-accent bg-accent-soft/40 p-3 space-y-2"
      >
        <div class="flex items-center justify-between gap-2">
          <div class="flex items-center gap-2 font-medium text-ink">
            <Loader2 class="w-4 h-4 animate-spin text-accent shrink-0" />
            <span>
              {{ t('tools.sqlExport.exportingPrefix') }}
              <span v-if="activeTask.progress.currentObject" class="font-mono-tabular text-accent-text">
                {{ activeTask.progress.currentObject }}
              </span>
              ...
            </span>
          </div>
          <button
            type="button"
            data-testid="export-cancel-btn"
            class="btn btn-danger btn-xs"
            :disabled="activeTask.cancelRequested"
            @click="handleCancelTransfer"
          >
            {{ activeTask.cancelRequested ? t('tools.common.canceling') : t('tools.sqlExport.cancelExport') }}
          </button>
        </div>
        <ProgressBar
          :percent="
            (activeTask.progress.totalTables ?? selectedTables.length) > 0
              ? ((activeTask.progress.completedTables ?? 0) / (activeTask.progress.totalTables ?? selectedTables.length)) * 100
              : null
          "
          :label="t('tools.sqlExport.title')"
        />
        <div class="flex flex-wrap items-center gap-4 text-[11px] font-mono-tabular text-ink-secondary">
          <span>{{ t('tools.sqlExport.progressTables', { done: activeTask.progress.completedTables ?? 0, total: activeTask.progress.totalTables ?? selectedTables.length }) }}</span>
          <span>{{ t('tools.common.progressRows', { rows: (activeTask.progress.rowsProcessed ?? 0).toLocaleString() }) }}</span>
          <span>{{ t('tools.common.progressBytesWritten', { bytes: formatBytes(activeTask.progress.bytesProcessed) }) }}</span>
        </div>
      </div>

      <!-- Run Error Banner -->
      <AlertBanner
        v-if="runError"
        data-testid="export-run-error"
        tone="danger"
        :title="t('tools.sqlExport.runErrorTitle', { code: runError.code })"
      >
        <template #icon>
          <XCircle class="w-4 h-4 shrink-0 mt-0.5" />
        </template>
        <p class="m-0 break-all">{{ runErrorMessage }}</p>
        <p v-if="runError.detail" class="m-0 text-[11px] font-mono-tabular opacity-85 break-all">
          {{ runError.detail }}
        </p>
      </AlertBanner>

      <!-- Terminal Result Summary -->
      <div
        v-if="result"
        data-testid="export-result-panel"
        class="rounded-lg border border-border bg-surface p-3.5 space-y-2"
      >
        <div class="flex items-center justify-between gap-2">
          <span class="inline-flex items-center gap-1.5 px-2 py-0.5 rounded-full text-[11px] font-semibold" :class="resultBadge.cls">
            <component :is="resultBadge.icon" class="w-3.5 h-3.5" />
            {{ resultBadge.label }}
          </span>
          <span class="text-[11px] font-mono-tabular text-ink-muted">
            {{ t('tools.common.elapsed', { duration: formatDuration(result.durationMs) }) }}
          </span>
        </div>
        <div class="font-mono-tabular text-[11px] text-ink-secondary break-all">
          {{ t('tools.common.fileWithColon', { path: result.filePath }) }}
        </div>
        <div class="flex flex-wrap items-center gap-4 font-mono-tabular text-[11px] text-ink">
          <span>{{ t('tools.sqlExport.resultTables', { count: result.tablesExported ?? 0 }) }}</span>
          <span>{{ t('tools.common.resultRowsExported', { rows: (result.rowsExported ?? 0).toLocaleString() }) }}</span>
          <span>{{ t('tools.common.resultFileSize', { size: formatBytes(result.bytesWritten) }) }}</span>
        </div>
        <div
          v-if="(result.externalFkPrerequisites ?? []).length > 0"
          class="text-[11px] text-ink-muted"
        >
          {{ t('tools.sqlExport.resultExternalFkPrefix') }}<span class="font-mono-tabular">{{ (result.externalFkPrerequisites ?? []).join(', ') }}</span>
        </div>
      </div>
    </div>

    <template #footer>
      <div class="flex items-center justify-between gap-2 w-full">
        <span class="text-[11px] text-ink-muted">
          {{ t('tools.common.atomicWriteHint') }}
        </span>
        <div class="flex items-center gap-2 shrink-0">
          <button
            type="button"
            data-testid="export-close-btn"
            class="btn"
            :disabled="isRunning"
            @click="handleClose"
          >
            {{ result ? t('tools.common.close') : t('tools.common.cancel') }}
          </button>
          <button
            type="button"
            data-testid="export-submit-btn"
            class="btn btn-primary"
            :disabled="!canStartExport"
            @click="handleStartExport"
          >
            <Loader2 v-if="isRunning" class="w-3.5 h-3.5 animate-spin" />
            <Download v-else class="w-3.5 h-3.5" />
            {{ isRunning ? t('tools.common.exporting') : t('tools.common.startExport') }}
          </button>
        </div>
      </div>
    </template>
  </BaseModal>
</template>
