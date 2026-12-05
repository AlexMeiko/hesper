<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import {
  AlertOctagon,
  AlertTriangle,
  CheckCircle2,
  Download,
  FileSpreadsheet,
  FolderOpen,
  Info,
  Loader2,
  RefreshCw,
  XCircle,
} from 'lucide-vue-next'
import { api, parseAppError } from '@/api/client'
import {
  DataFileFormat,
  EngineType,
  ErrorCode,
  TransferKind,
  TransferStatus,
  type AppError,
  type ColumnDetail,
  type ExportDataPreview,
  type TransferResult,
} from '@/api/types'
import { useI18n, type MessageKey, type MessageParams } from '@/i18n'
import { useConnectionsStore } from '@/stores/connections'
import { useTransferStore } from '@/stores/transfer'
import { useUiStore } from '@/stores/ui'
import { envColorHex, formatBytes, formatDuration } from '@/utils/format'
import { runWithSSHChallenges } from '@/utils/sshChallenge'
import BaseModal from './BaseModal.vue'

const { t } = useI18n()
const uiStore = useUiStore()
const connStore = useConnectionsStore()
const transferStore = useTransferStore()

const req = computed(() => uiStore.dataExportModal)
const conn = computed(() => (req.value ? connStore.getConnection(req.value.connectionId) : undefined))
const activeConn = computed(() => (req.value ? connStore.getActive(req.value.connectionId) : undefined))
const dialect = computed(() => activeConn.value?.detectedType || conn.value?.driver)

const format = ref<DataFileFormat>(DataFileFormat.DataFormatCSV)
const delimiter = ref<string>(',')
const includeHeader = ref(true)
const includeBom = ref(false)
const nullToken = ref('')
const lineEnding = ref<'lf' | 'crlf'>('lf')
const prettyJson = ref(false)
const selectedColumns = ref<string[]>([])
const filePath = ref('')

type LocalizedNotice =
  | { kind: 'i18n'; key: MessageKey; params?: MessageParams }
  | { kind: 'raw'; text: string }

const preview = ref<ExportDataPreview | null>(null)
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
let pickSeq = 0
let modalConnEpoch = 0

const activeTask = computed(() => (activeTaskId.value ? transferStore.getTask(activeTaskId.value) : undefined))
const isRunning = computed(() => Boolean(activeTaskId.value && transferStore.isTaskRunning(activeTaskId.value)))

const availableColumns = computed<ColumnDetail[]>(() => preview.value?.columns ?? [])
const selectedColumnSet = computed(() => new Set(selectedColumns.value))
const unsupportedReasons = computed(() => preview.value?.unsupportedReasons ?? [])
const snapshotWarnings = computed(() => preview.value?.snapshotWarnings ?? [])

const targetSummary = computed(() => {
  if (!req.value) return ''
  const parts: string[] = []
  if (activeConn.value?.capabilities.hasDatabases !== false && req.value.database) {
    parts.push(req.value.database)
  }
  if (req.value.schema) {
    parts.push(req.value.schema)
  }
  parts.push(req.value.table)
  return parts.join(' / ')
})

const formatExtension = computed(() => {
  if (format.value === DataFileFormat.DataFormatJSONArray) return 'json'
  if (format.value === DataFileFormat.DataFormatNDJSON) return 'ndjson'
  return 'csv'
})

const formatLabel = computed(() => {
  if (format.value === DataFileFormat.DataFormatJSONArray) return 'JSON Array (.json)'
  if (format.value === DataFileFormat.DataFormatNDJSON) return 'NDJSON (.ndjson)'
  return 'CSV (.csv)'
})

const canStartExport = computed(() => {
  if (!req.value || isRunning.value || previewLoading.value) return false
  if (!preview.value || !preview.value.canExport) return false
  if (unsupportedReasons.value.length > 0) return false
  if (selectedColumns.value.length === 0) return false
  if (!filePath.value.trim()) return false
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

function toggleColumn(colName: string) {
  if (isRunning.value) return
  if (selectedColumns.value.includes(colName)) {
    selectedColumns.value = selectedColumns.value.filter((c) => c !== colName)
  } else {
    const order = availableColumns.value.map((c) => c.name)
    const nextSet = new Set([...selectedColumns.value, colName])
    selectedColumns.value = order.filter((name) => nextSet.has(name))
  }
}

function selectAllColumns() {
  if (isRunning.value) return
  selectedColumns.value = availableColumns.value.map((c) => c.name)
}

function clearAllColumns() {
  if (isRunning.value) return
  selectedColumns.value = []
}

function setFormat(nextFmt: DataFileFormat) {
  if (isRunning.value || pickingPath.value || format.value === nextFmt) return
  format.value = nextFmt
  filePath.value = ''
  result.value = null
  runError.value = null
  runErrorFallbackKey.value = null
}

async function pickSavePath() {
  const pickedReq = req.value
  if (!pickedReq || isRunning.value || pickingPath.value) return
  const pickedFormat = format.value
  const seq = ++pickSeq
  pickingPath.value = true
  try {
    const base = pickedReq.table || 'export'
    const safeBase = base.replace(/[^a-zA-Z0-9._-]+/g, '_')
    const picked = await api.pickExportDataPath(`${safeBase}.${formatExtension.value}`, pickedFormat)
    if (seq !== pickSeq || req.value !== pickedReq || format.value !== pickedFormat) return
    if (picked && picked.trim()) {
      filePath.value = picked.trim()
    }
  } catch (err) {
    if (seq !== pickSeq || req.value !== pickedReq) return
    const appErr = parseAppError(err)
    uiStore.notify('warning', t('tools.sqlExport.pickPathFailed'), appErr.message)
  } finally {
    if (seq === pickSeq) {
      pickingPath.value = false
    }
  }
}

async function loadPreview(preserveSelection = false) {
  const curReq = req.value
  if (!curReq) return
  const seq = ++previewSeq
  invalidatedNoticeState.value = null
  previewError.value = null
  previewLoading.value = true

  const payload = {
    connectionId: curReq.connectionId,
    database: curReq.database,
    schema: curReq.schema,
    table: curReq.table,
  }
  const capturedConnEpoch = connStore.getConnectionEpoch(curReq.connectionId)
  modalConnEpoch = capturedConnEpoch

  const outcome = await runWithSSHChallenges<ExportDataPreview>({
    run: (secret) =>
      secret
        ? api.previewExportDataWithSSHSecret(payload, secret.secret, secret.saveSecret)
        : api.previewExportData(payload),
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
    const cols = (outcome.value.columns ?? []).map((c) => c.name)
    if (preserveSelection) {
      const validSet = new Set(cols)
      selectedColumns.value = selectedColumns.value.filter((c) => validSet.has(c))
    } else {
      selectedColumns.value = cols
    }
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

watch(
  req,
  (nextReq) => {
    previewSeq++
    pickSeq++
    pickingPath.value = false
    preview.value = null
    previewError.value = null
    invalidatedNoticeState.value = null
    result.value = null
    runError.value = null
    runErrorFallbackKey.value = null
    activeTaskId.value = ''
    filePath.value = ''
    format.value = DataFileFormat.DataFormatCSV
    delimiter.value = ','
    includeHeader.value = true
    includeBom.value = false
    nullToken.value = ''
    lineEnding.value = 'lf'
    prettyJson.value = false
    selectedColumns.value = []
    if (nextReq) {
      modalConnEpoch = connStore.getConnectionEpoch(nextReq.connectionId)
      void loadPreview(false)
    }
  },
  { immediate: true },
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

  const taskId = transferStore.generateTaskId(TransferKind.TransferKindExportData)
  activeTaskId.value = taskId
  result.value = null
  runError.value = null
  runErrorFallbackKey.value = null
  invalidatedNoticeState.value = null

  const isCsv = format.value === DataFileFormat.DataFormatCSV
  const isJsonArray = format.value === DataFileFormat.DataFormatJSONArray

  const exportPayload = {
    taskId,
    connectionId: curReq.connectionId,
    database: curReq.database,
    schema: curReq.schema,
    table: curReq.table,
    filePath: filePath.value.trim(),
    format: format.value,
    columns: [...selectedColumns.value],
    delimiter: isCsv ? delimiter.value : undefined,
    includeHeader: isCsv ? includeHeader.value : undefined,
    includeBom: isCsv ? includeBom.value : undefined,
    nullToken: isCsv ? nullToken.value : undefined,
    lineEnding: isCsv || format.value === DataFileFormat.DataFormatNDJSON ? lineEnding.value : undefined,
    prettyJson: isJsonArray ? prettyJson.value : undefined,
    targetSnapshot: curPreview.targetSnapshot,
  }

  transferStore.startTask({
    taskId,
    kind: TransferKind.TransferKindExportData,
    connectionId: curReq.connectionId,
    database: curReq.database,
    schema: curReq.schema,
    table: curReq.table,
    filePath: exportPayload.filePath,
    totalTables: 1,
  })

  const outcome = await runWithSSHChallenges<TransferResult>({
    run: (secret) =>
      secret
        ? api.exportTableDataWithSSHSecret(exportPayload, secret.secret, secret.saveSecret)
        : api.exportTableData(exportPayload),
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
        t('tools.dataExport.notifySucceededTitle'),
        t('tools.dataExport.notifySucceededDetail', {
          table: curReq.table,
          rows: (outcome.value.rowsExported ?? 0).toLocaleString(),
        }),
      )
    } else if (outcome.value.status === TransferStatus.TransferStatusCanceled) {
      uiStore.notify('info', t('tools.dataExport.notifyCanceledTitle'), t('tools.sqlExport.notifyCanceledDetail'))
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
      : { kind: 'i18n', key: 'tools.dataExport.planInvalidatedFallback' }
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
  uiStore.closeDataExportModal()
}
</script>

<template>
  <BaseModal
    :open="Boolean(req)"
    max-width-class="max-w-2xl"
    max-height-class="max-h-[88vh]"
    z-index-class="z-50"
    test-id="data-export-modal"
    @close="handleClose"
  >
    <template #header>
      <div class="flex items-center gap-2 min-w-0">
        <span
          class="w-2.5 h-2.5 rounded-full shrink-0"
          :style="{ background: envColorHex(conn?.envColor) }"
        />
        <FileSpreadsheet class="w-4 h-4 shrink-0 text-accent" />
        <span class="font-semibold text-sm text-ink truncate">{{ t('tools.dataExport.title') }}</span>
      </div>
    </template>

    <div v-if="req" class="p-5 space-y-4 overflow-y-auto text-xs">
      <!-- Target Table Summary -->
      <div class="rounded-lg border border-border bg-subtle px-3 py-2 flex flex-wrap items-center justify-between gap-2">
        <div class="min-w-0">
          <span class="text-ink-muted">{{ t('tools.dataExport.sourceTableLabel') }}</span>
          <span class="font-medium text-ink">{{ conn?.name || req.connectionId }}</span>
          <span class="font-mono-tabular text-ink-secondary"> · {{ targetSummary }}</span>
        </div>
        <span class="text-[11px] text-ink-muted">{{ t('tools.dataExport.subtitle') }}</span>
      </div>

      <!-- Precision & Snapshot Notice -->
      <div
        v-if="dialect === EngineType.EngineOracle"
        data-testid="data-export-oracle-notice"
        class="rounded-lg border border-border bg-subtle px-3 py-2 flex items-start gap-2 text-ink-secondary leading-relaxed"
      >
        <Info class="w-4 h-4 shrink-0 mt-0.5 text-accent" />
        <span>
          {{ t('tools.dataExport.oracleNoticePrefix') }}<code class="font-mono-tabular">SET TRANSACTION READ ONLY</code>{{ t('tools.dataExport.oracleNoticeMid') }}<code class="font-mono-tabular">NUMBER</code>{{ t('tools.dataExport.oracleNoticeSuffix') }}
        </span>
      </div>

      <!-- Plan Invalidated Banner -->
      <div
        v-if="invalidatedNotice"
        data-testid="data-export-invalidated-banner"
        class="rounded-lg border border-warning bg-warning-soft text-warning px-3 py-2.5 flex items-start justify-between gap-3"
      >
        <div class="flex items-start gap-2 min-w-0">
          <AlertTriangle class="w-4 h-4 shrink-0 mt-0.5" />
          <span>{{ invalidatedNotice }}</span>
        </div>
        <button
          type="button"
          data-testid="data-export-repreview-btn"
          class="btn btn-xs shrink-0"
          :disabled="previewLoading || isRunning"
          @click="loadPreview(true)"
        >
          <RefreshCw class="w-3 h-3" />
          {{ t('tools.common.repreview') }}
        </button>
      </div>

      <!-- Format Selector -->
      <div class="space-y-1.5">
        <span class="font-medium text-ink block">{{ t('tools.dataExport.formatLabel') }}</span>
        <div class="grid grid-cols-3 gap-2">
          <button
            type="button"
            data-testid="data-export-fmt-csv"
            class="px-3 py-2 rounded-lg border text-left transition-colors cursor-pointer"
            :class="
              format === DataFileFormat.DataFormatCSV
                ? 'border-accent bg-accent-soft text-accent-text font-medium'
                : 'border-border bg-surface text-ink-secondary hover:bg-subtle'
            "
            :disabled="isRunning || pickingPath"
            @click="setFormat(DataFileFormat.DataFormatCSV)"
          >
            <div class="text-xs font-semibold">CSV</div>
            <div class="text-[11px] opacity-80">{{ t('tools.dataExport.csvDesc') }}</div>
          </button>
          <button
            type="button"
            data-testid="data-export-fmt-json-array"
            class="px-3 py-2 rounded-lg border text-left transition-colors cursor-pointer"
            :class="
              format === DataFileFormat.DataFormatJSONArray
                ? 'border-accent bg-accent-soft text-accent-text font-medium'
                : 'border-border bg-surface text-ink-secondary hover:bg-subtle'
            "
            :disabled="isRunning || pickingPath"
            @click="setFormat(DataFileFormat.DataFormatJSONArray)"
          >
            <div class="text-xs font-semibold">JSON Array</div>
            <div class="text-[11px] opacity-80">{{ t('tools.dataExport.jsonArrayDesc') }}</div>
          </button>
          <button
            type="button"
            data-testid="data-export-fmt-ndjson"
            class="px-3 py-2 rounded-lg border text-left transition-colors cursor-pointer"
            :class="
              format === DataFileFormat.DataFormatNDJSON
                ? 'border-accent bg-accent-soft text-accent-text font-medium'
                : 'border-border bg-surface text-ink-secondary hover:bg-subtle'
            "
            :disabled="isRunning || pickingPath"
            @click="setFormat(DataFileFormat.DataFormatNDJSON)"
          >
            <div class="text-xs font-semibold">NDJSON</div>
            <div class="text-[11px] opacity-80">{{ t('tools.dataExport.ndjsonDesc') }}</div>
          </button>
        </div>
      </div>

      <!-- Format-Specific Options -->
      <div class="rounded-lg border border-border bg-canvas p-3 space-y-2.5">
        <template v-if="format === DataFileFormat.DataFormatCSV">
          <div class="grid grid-cols-1 sm:grid-cols-3 gap-3">
            <label class="space-y-1 text-ink-secondary">
              <span class="block text-[11px] font-medium text-ink">{{ t('tools.dataExport.delimiterLabel') }}</span>
              <select
                v-model="delimiter"
                data-testid="data-export-csv-delimiter"
                class="input-field input-field-sm w-full font-mono-tabular"
                :disabled="isRunning"
              >
                <option value=",">{{ t('tools.common.delimComma') }}</option>
                <option value=";">{{ t('tools.common.delimSemicolon') }}</option>
                <option :value="'\t'">{{ t('tools.common.delimTab') }}</option>
              </select>
            </label>

            <label class="space-y-1 text-ink-secondary">
              <span class="block text-[11px] font-medium text-ink">{{ t('tools.dataExport.nullTokenLabel') }}</span>
              <input
                v-model="nullToken"
                data-testid="data-export-csv-null-token"
                type="text"
                class="input-field input-field-sm w-full font-mono-tabular"
                :placeholder="t('tools.dataExport.nullTokenPlaceholder')"
                :disabled="isRunning"
              />
            </label>

            <label class="space-y-1 text-ink-secondary">
              <span class="block text-[11px] font-medium text-ink">{{ t('tools.dataExport.lineEndingLabel') }}</span>
              <select
                v-model="lineEnding"
                data-testid="data-export-line-ending"
                class="input-field input-field-sm w-full font-mono-tabular"
                :disabled="isRunning"
              >
                <option value="lf">LF (\n)</option>
                <option value="crlf">CRLF (\r\n)</option>
              </select>
            </label>
          </div>

          <div class="flex flex-wrap items-center gap-4 pt-1 border-t border-border/60">
            <label class="inline-flex items-center gap-1.5 cursor-pointer select-none text-ink">
              <input
                v-model="includeHeader"
                data-testid="data-export-csv-header"
                type="checkbox"
                :disabled="isRunning"
              />
              <span>{{ t('tools.dataExport.includeHeader') }}</span>
            </label>
            <label class="inline-flex items-center gap-1.5 cursor-pointer select-none text-ink">
              <input
                v-model="includeBom"
                data-testid="data-export-csv-bom"
                type="checkbox"
                :disabled="isRunning"
              />
              <span>{{ t('tools.dataExport.includeBom') }}</span>
            </label>
          </div>
        </template>

        <template v-else-if="format === DataFileFormat.DataFormatJSONArray">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <label class="inline-flex items-center gap-1.5 cursor-pointer select-none text-ink">
              <input
                v-model="prettyJson"
                data-testid="data-export-json-pretty"
                type="checkbox"
                :disabled="isRunning"
              />
              <span>{{ t('tools.dataExport.prettyJson') }}</span>
            </label>
            <span class="text-[11px] text-ink-muted">{{ t('tools.dataExport.jsonLosslessNote') }}</span>
          </div>
        </template>

        <template v-else>
          <div class="flex flex-wrap items-center justify-between gap-3">
            <span class="text-ink-secondary">{{ t('tools.dataExport.ndjsonNote') }}</span>
            <label class="inline-flex items-center gap-1.5 text-ink-secondary shrink-0">
              <span class="text-[11px]">{{ t('tools.dataExport.lineEndingColon') }}</span>
              <select
                v-model="lineEnding"
                data-testid="data-export-line-ending"
                class="input-field input-field-sm font-mono-tabular"
                :disabled="isRunning"
              >
                <option value="lf">LF (\n)</option>
                <option value="crlf">CRLF (\r\n)</option>
              </select>
            </label>
          </div>
        </template>
      </div>

      <!-- Preview Loading / Error -->
      <div
        v-if="previewLoading"
        data-testid="data-export-preview-loading"
        class="rounded-lg border border-border bg-subtle px-3 py-2.5 flex items-center gap-2 text-ink-muted"
      >
        <Loader2 class="w-3.5 h-3.5 animate-spin" />
        <span>{{ t('tools.dataExport.previewLoading') }}</span>
      </div>

      <div
        v-else-if="previewError"
        data-testid="data-export-preview-error"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 flex items-start justify-between gap-2"
      >
        <div class="flex items-start gap-2 min-w-0">
          <AlertOctagon class="w-4 h-4 shrink-0 mt-0.5" />
          <div class="min-w-0">
            <div class="font-semibold">{{ t('tools.sqlExport.previewErrorTitle', { code: previewError.code }) }}</div>
            <div class="mt-0.5 break-all">{{ previewError.message }}</div>
          </div>
        </div>
        <button type="button" class="btn btn-xs shrink-0" @click="loadPreview(true)">{{ t('tools.common.retry') }}</button>
      </div>

      <!-- Preview Findings & Selectable Column Checklist -->
      <template v-else-if="preview">
        <div
          v-if="unsupportedReasons.length > 0"
          data-testid="data-export-unsupported-banner"
          class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 space-y-1.5"
        >
          <div class="font-semibold flex items-center gap-1.5">
            <AlertOctagon class="w-4 h-4 shrink-0" />
            {{ t('tools.dataExport.unsupportedTitle') }}
          </div>
          <ul class="m-0 pl-5 space-y-1">
            <li v-for="(reason, idx) in unsupportedReasons" :key="idx">{{ reason }}</li>
          </ul>
        </div>

        <ul
          v-if="snapshotWarnings.length > 0"
          data-testid="data-export-snapshot-warnings"
          class="m-0 pl-5 pr-3 py-2.5 space-y-1 rounded-lg border border-warning bg-warning-soft text-warning"
        >
          <li v-for="(w, idx) in snapshotWarnings" :key="idx" class="leading-relaxed">
            {{ w }}
          </li>
        </ul>

        <!-- Column Subset Checklist -->
        <div class="space-y-1.5">
          <div class="flex items-center justify-between gap-2">
            <span class="font-medium text-ink">
              {{ t('tools.dataExport.selectColsPrefix') }}<span class="font-mono-tabular text-accent-text">{{ selectedColumns.length }}</span>{{ t('tools.sqlExport.selectCountSuffix', { total: availableColumns.length }) }}
            </span>
            <div class="flex items-center gap-1.5">
              <button
                type="button"
                data-testid="data-export-cols-select-all"
                class="btn btn-ghost btn-xs"
                :disabled="isRunning"
                @click="selectAllColumns"
              >
                {{ t('tools.common.selectAll') }}
              </button>
              <button
                type="button"
                data-testid="data-export-cols-clear"
                class="btn btn-ghost btn-xs"
                :disabled="isRunning"
                @click="clearAllColumns"
              >
                {{ t('tools.common.clear') }}
              </button>
            </div>
          </div>

          <div class="max-h-36 overflow-y-auto rounded-lg border border-border bg-canvas p-2 flex flex-wrap gap-1.5">
            <label
              v-for="col in availableColumns"
              :key="col.name"
              class="inline-flex items-center gap-1.5 px-2 py-1 rounded border text-xs cursor-pointer select-none"
              :class="
                selectedColumnSet.has(col.name)
                  ? 'border-accent bg-accent-soft text-accent-text font-medium'
                  : 'border-border bg-surface text-ink-secondary hover:bg-subtle'
              "
              :title="`${col.name} (${col.columnType || col.dataType})`"
            >
              <input
                type="checkbox"
                :data-testid="`data-export-col-check-${col.name}`"
                :checked="selectedColumnSet.has(col.name)"
                :disabled="isRunning"
                @change="toggleColumn(col.name)"
              />
              <span class="font-mono-tabular">{{ col.name }}</span>
              <span class="text-[10px] opacity-75 font-mono-tabular">{{ col.dataType }}</span>
            </label>
            <span v-if="availableColumns.length === 0" class="text-ink-muted px-1 py-1">
              {{ t('tools.dataExport.noColumns') }}
            </span>
          </div>
          <div v-if="availableColumns.length > 0 && selectedColumns.length === 0" class="text-danger text-[11px]">
            {{ t('tools.dataExport.requireOneColumn') }}
          </div>
        </div>
      </template>

      <!-- Target File Path -->
      <div class="space-y-1.5">
        <label class="font-medium text-ink block">{{ t('tools.dataExport.filePathLabel', { format: formatLabel }) }}</label>
        <div class="flex items-center gap-2">
          <input
            v-model="filePath"
            data-testid="data-export-file-path-input"
            type="text"
            class="input-field input-field-sm flex-1 font-mono-tabular"
            :placeholder="t('tools.dataExport.filePathPlaceholder', { ext: formatExtension })"
            :disabled="isRunning"
          />
          <button
            type="button"
            data-testid="data-export-pick-path-btn"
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

      <!-- Live Progress Panel -->
      <div
        v-if="isRunning && activeTask"
        data-testid="data-export-progress-panel"
        class="rounded-lg border border-accent bg-accent-soft/40 p-3 space-y-2"
      >
        <div class="flex items-center justify-between gap-2">
          <div class="flex items-center gap-2 font-medium text-ink">
            <Loader2 class="w-4 h-4 animate-spin text-accent shrink-0" />
            <span>
              {{ t('tools.dataExport.exportingPrefix') }}
              <span class="font-mono-tabular text-accent-text">{{ activeTask.progress.currentObject || req.table }}</span>
              ...
            </span>
          </div>
          <button
            type="button"
            data-testid="data-export-cancel-btn"
            class="btn btn-danger btn-xs"
            :disabled="activeTask.cancelRequested"
            @click="handleCancelTransfer"
          >
            {{ activeTask.cancelRequested ? t('tools.common.canceling') : t('tools.common.cancel') }}
          </button>
        </div>
        <div class="w-full h-1.5 rounded-full bg-subtle overflow-hidden">
          <div class="h-full w-2/3 bg-accent animate-pulse rounded-full" />
        </div>
        <div class="flex flex-wrap items-center gap-4 text-[11px] font-mono-tabular text-ink-secondary">
          <span data-testid="data-export-progress-rows">
            {{ t('tools.common.progressRows', { rows: (activeTask.progress.rowsProcessed ?? 0).toLocaleString() }) }}
          </span>
          <span data-testid="data-export-progress-bytes">
            {{ t('tools.common.progressBytesWritten', { bytes: formatBytes(activeTask.progress.bytesProcessed) }) }}
          </span>
        </div>
      </div>

      <!-- Run Error Banner -->
      <div
        v-if="runError"
        data-testid="data-export-run-error"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 space-y-1"
      >
        <div class="font-semibold flex items-center gap-1.5">
          <XCircle class="w-4 h-4 shrink-0" />
          {{ t('tools.sqlExport.runErrorTitle', { code: runError.code }) }}
        </div>
        <p class="m-0 break-all">{{ runErrorMessage }}</p>
        <p v-if="runError.detail" class="m-0 text-[11px] font-mono-tabular opacity-85 break-all">
          {{ runError.detail }}
        </p>
      </div>

      <!-- Terminal Result Summary -->
      <div
        v-if="result"
        data-testid="data-export-result-panel"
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
          <span>{{ t('tools.common.resultRowsExported', { rows: (result.rowsExported ?? 0).toLocaleString() }) }}</span>
          <span>{{ t('tools.common.resultFileSize', { size: formatBytes(result.bytesWritten) }) }}</span>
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
            data-testid="data-export-close-btn"
            class="btn"
            :disabled="isRunning"
            @click="handleClose"
          >
            {{ result ? t('tools.common.close') : t('tools.common.cancel') }}
          </button>
          <button
            type="button"
            data-testid="data-export-submit-btn"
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
