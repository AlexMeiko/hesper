<script setup lang="ts">
import { computed, nextTick, ref, watch } from 'vue'
import {
  AlertOctagon,
  AlertTriangle,
  CheckCircle2,
  Copy,
  FileUp,
  FolderOpen,
  HelpCircle,
  Loader2,
  RefreshCw,
  RotateCcw,
  ShieldAlert,
  XCircle,
} from 'lucide-vue-next'
import { api, parseAppError } from '@/api/client'
import {
  EngineType,
  ErrorCode,
  TransferKind,
  TransferStatus,
  type AppError,
  type ImportSQLPreview,
  type TransferResult,
} from '@/api/types'
import { useI18n, type MessageKey, type MessageParams } from '@/i18n'
import { useConnectionsStore } from '@/stores/connections'
import { useSchemaStore } from '@/stores/schema'
import { useTransferStore } from '@/stores/transfer'
import { useUiStore } from '@/stores/ui'
import { copyToClipboard } from '@/utils/clipboard'
import { envColorHex, formatBytes, formatDuration } from '@/utils/format'
import { runWithSSHChallenges } from '@/utils/sshChallenge'
import BaseModal from './BaseModal.vue'

const { t } = useI18n()
const uiStore = useUiStore()
const connStore = useConnectionsStore()
const schemaStore = useSchemaStore()
const transferStore = useTransferStore()

const req = computed(() => uiStore.sqlImportModal)
const conn = computed(() => (req.value ? connStore.getConnection(req.value.connectionId) : undefined))
const isOracle = computed(() => {
  const active = req.value ? connStore.getActive(req.value.connectionId) : undefined
  return (active?.detectedType || conn.value?.driver) === EngineType.EngineOracle
})
const isProduction = computed(() => conn.value?.envColor === 'red')

type LocalizedNotice =
  | { kind: 'i18n'; key: MessageKey; params?: MessageParams }
  | { kind: 'raw'; text: string }

const cancelBtnRef = ref<HTMLButtonElement | null>(null)
const filePath = ref('')
const preview = ref<ImportSQLPreview | null>(null)
const previewLoading = ref(false)
const previewError = ref<AppError | null>(null)
const continueOnError = ref(false)
const typedConfirm = ref('')
const outcomeUnknownAck = ref(false)
const invalidatedNoticeState = ref<LocalizedNotice | null>(null)
const invalidatedNotice = computed(() => {
  const state = invalidatedNoticeState.value
  if (!state) return ''
  return state.kind === 'i18n' ? t(state.key, state.params) : state.text
})
const pickingFile = ref(false)

const activeTaskId = ref('')
const result = ref<TransferResult | null>(null)
const runError = ref<AppError | null>(null)
const runErrorFallbackKey = ref<MessageKey | null>(null)
const runErrorMessage = computed(() =>
  runErrorFallbackKey.value ? t(runErrorFallbackKey.value) : (runError.value?.message ?? ''),
)

let previewSeq = 0
let modalConnEpoch = 0
let previewingPath = ''

const activeTask = computed(() => (activeTaskId.value ? transferStore.getTask(activeTaskId.value) : undefined))
const isRunning = computed(() => Boolean(activeTaskId.value && transferStore.isTaskRunning(activeTaskId.value)))

const isReadOnly = computed(() => Boolean(conn.value?.readOnly || preview.value?.targetSnapshot?.readOnly))

const isPreviewMatchingPath = computed(() => {
  const trimmed = filePath.value.trim()
  return Boolean(trimmed && preview.value && trimmed === preview.value.filePath)
})

const isConfirmTextValid = computed(() => {
  if (!isProduction.value) return true
  const expected = preview.value?.confirmTarget ?? ''
  if (!expected) return false
  return typedConfirm.value === expected
})

const canStartImport = computed(() => {
  if (!req.value || isRunning.value || isReadOnly.value || previewLoading.value) return false
  if (!isPreviewMatchingPath.value) return false
  if (invalidatedNotice.value) return false
  if (!isConfirmTextValid.value) return false
  if (isOutcomeUnknown.value && !outcomeUnknownAck.value) return false
  return true
})

const progressPercent = computed(() => {
  const prog = activeTask.value?.progress
  if (!prog || !prog.totalBytes || prog.totalBytes <= 0) return null
  return Math.max(0, Math.min(100, Math.round((prog.bytesProcessed / prog.totalBytes) * 100)))
})

const isOutcomeUnknown = computed(() =>
  Boolean(
    result.value &&
      (result.value.status === TransferStatus.TransferStatusOutcomeUnknown || result.value.requireInspectDdl),
  ),
)

const resultBadge = computed(() => {
  switch (result.value?.status) {
    case TransferStatus.TransferStatusSucceeded:
      return { label: t('tools.sqlImport.statusSucceeded'), cls: 'bg-success-soft text-success', icon: CheckCircle2 }
    case TransferStatus.TransferStatusPartialFailed:
      return { label: t('tools.sqlImport.statusPartialFailed'), cls: 'bg-warning-soft text-warning', icon: AlertTriangle }
    case TransferStatus.TransferStatusCanceled:
      return { label: t('tools.common.canceled'), cls: 'bg-warning-soft text-warning', icon: AlertTriangle }
    case TransferStatus.TransferStatusOutcomeUnknown:
      return { label: t('tools.sqlImport.statusOutcomeUnknown'), cls: 'bg-danger text-white', icon: HelpCircle }
    default:
      return { label: t('tools.sqlImport.statusFailed'), cls: 'bg-danger-soft text-danger', icon: XCircle }
  }
})

async function pickImportFile() {
  if (!req.value || isRunning.value || pickingFile.value) return
  pickingFile.value = true
  try {
    const picked = await api.pickImportSQLFile()
    if (picked && picked.trim()) {
      filePath.value = picked.trim()
      result.value = null
      runError.value = null
      runErrorFallbackKey.value = null
      invalidatedNoticeState.value = null
      typedConfirm.value = ''
      outcomeUnknownAck.value = false
      await loadPreview()
    }
  } catch (err) {
    const appErr = parseAppError(err)
    uiStore.notify('warning', t('tools.common.pickImportFileFailed'), appErr.message)
  } finally {
    pickingFile.value = false
  }
}

async function loadPreview() {
  const curReq = req.value
  const path = filePath.value.trim()
  if (!curReq || !path) {
    previewSeq++
    previewingPath = ''
    previewLoading.value = false
    preview.value = null
    previewError.value = null
    return
  }

  const seq = ++previewSeq
  previewingPath = path
  previewLoading.value = true
  previewError.value = null
  invalidatedNoticeState.value = null
  typedConfirm.value = ''
  outcomeUnknownAck.value = false
  const capturedConnEpoch = connStore.getConnectionEpoch(curReq.connectionId)
  modalConnEpoch = capturedConnEpoch

  try {
    const res = await api.previewImportSQL({
      connectionId: curReq.connectionId,
      database: curReq.database,
      schema: curReq.schema,
      filePath: path,
    })
    if (seq !== previewSeq || !req.value || filePath.value.trim() !== path) return
    if (res.filePath && res.filePath !== filePath.value) {
      previewingPath = res.filePath
      filePath.value = res.filePath
    }
    preview.value = res
    if (connStore.getConnectionEpoch(curReq.connectionId) !== capturedConnEpoch) {
      invalidatedNoticeState.value = { kind: 'i18n', key: 'tools.common.importPreviewInvalidated' }
    }
    if (isProduction.value) {
      await nextTick()
      if (seq === previewSeq && req.value && !uiStore.confirmDialog && !uiStore.sshSecretPrompt) {
        cancelBtnRef.value?.focus()
      }
    }
  } catch (err) {
    if (seq !== previewSeq || !req.value || filePath.value.trim() !== path) return
    preview.value = null
    previewError.value = parseAppError(err)
  } finally {
    if (seq === previewSeq) {
      previewLoading.value = false
    }
  }
}

function refreshSchemaAfterImport(connectionId: string, database: string, schema: string) {
  const active = connStore.getActive(connectionId)
  const effectiveDb = schemaStore.resolveEffectiveDatabase(connectionId, database)
  if (active?.capabilities.hasDatabases !== false) {
    void schemaStore.loadDatabases(connectionId, true).catch(() => {})
  }
  if (active?.capabilities.hasSchemas) {
    void schemaStore.loadSchemas(connectionId, effectiveDb, true).catch(() => {})
    schemaStore.invalidateDatabaseOtherSchemas(connectionId, effectiveDb, schema)
  }
  void schemaStore.loadObjects(connectionId, effectiveDb, schema, true).catch(() => {})
}

async function handleStartImport() {
  const curReq = req.value
  const curPreview = preview.value
  if (!curReq || !curPreview || !canStartImport.value) return

  const taskId = transferStore.generateTaskId(TransferKind.TransferKindImportSQL)
  activeTaskId.value = taskId
  result.value = null
  runError.value = null
  runErrorFallbackKey.value = null
  invalidatedNoticeState.value = null
  outcomeUnknownAck.value = false

  const importPayload = {
    taskId,
    connectionId: curReq.connectionId,
    database: curReq.database,
    schema: curReq.schema,
    filePath: curPreview.filePath || filePath.value.trim(),
    continueOnError: continueOnError.value,
    targetSnapshot: curPreview.targetSnapshot,
    expectedFileSizeBytes: curPreview.fileSizeBytes,
    expectedFileModTimeNs: curPreview.fileModTimeNs,
    expectedFileHeadSha256: curPreview.fileHeadSha256,
  }

  transferStore.startTask({
    taskId,
    kind: TransferKind.TransferKindImportSQL,
    connectionId: curReq.connectionId,
    database: curReq.database,
    schema: curReq.schema,
    filePath: importPayload.filePath,
    totalBytes: curPreview.fileSizeBytes,
  })

  const outcome = await runWithSSHChallenges<TransferResult>({
    run: (secret) =>
      secret
        ? api.importSQLFileWithSSHSecret(importPayload, secret.secret, secret.saveSecret)
        : api.importSQLFile(importPayload),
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
    refreshSchemaAfterImport(curReq.connectionId, curReq.database, curReq.schema)
    if (outcome.value.status === TransferStatus.TransferStatusSucceeded) {
      uiStore.notify(
        'success',
        t('tools.sqlImport.notifySucceededTitle'),
        t('tools.sqlImport.succeededStmts', { count: outcome.value.executedSucceededStmts ?? 0 }),
      )
    } else if (outcome.value.status === TransferStatus.TransferStatusOutcomeUnknown) {
      uiStore.notify(
        'error',
        t('tools.sqlImport.notifyUnknownTitle'),
        t('tools.sqlImport.notifyUnknownDetail', {
          index: outcome.value.unknownStmtIndex ?? 0,
          line: outcome.value.unknownStmtLine ?? 0,
        }),
        6500,
      )
    }
    return
  }

  const fallbackKey: MessageKey | null = outcome.error
    ? null
    : outcome.canceled
      ? 'tools.common.errImportCanceled'
      : 'tools.common.errImportAborted'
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
      : { kind: 'i18n', key: 'tools.sqlImport.planInvalidatedFallback' }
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

async function copyErrorDetails() {
  const res = result.value
  if (!res) return
  const lines: string[] = []
  if (res.status === TransferStatus.TransferStatusOutcomeUnknown || res.requireInspectDdl) {
    lines.push(
      t('tools.sqlImport.copyUnknownLine', {
        index: res.unknownStmtIndex ?? 0,
        line: res.unknownStmtLine ?? 0,
      }),
    )
  }
  for (const item of res.errors ?? []) {
    lines.push(
      `#${item.index} (Line ${item.line}) [${item.outcome}] ${item.errorCode}: ${item.message} | SQL: ${item.sqlPreview}`,
    )
  }
  const text = lines.join('\n')
  if (!text) return
  if (await copyToClipboard(text)) {
    uiStore.notify('success', t('tools.common.copiedErrorDetails'))
  } else {
    uiStore.notify('warning', t('tools.common.copyFailed'), t('tools.common.clipboardUnsupported'))
  }
}

watch(
  req,
  (nextReq) => {
    previewSeq++
    previewingPath = ''
    previewLoading.value = false
    filePath.value = ''
    preview.value = null
    previewError.value = null
    continueOnError.value = false
    typedConfirm.value = ''
    outcomeUnknownAck.value = false
    invalidatedNoticeState.value = null
    activeTaskId.value = ''
    result.value = null
    runError.value = null
    runErrorFallbackKey.value = null
    if (nextReq) {
      modalConnEpoch = connStore.getConnectionEpoch(nextReq.connectionId)
    }
  },
  { immediate: true },
)

watch(filePath, (nextPath) => {
  if (!req.value || isRunning.value) return
  const trimmed = nextPath.trim()
  if (trimmed === previewingPath) return
  if (trimmed !== (preview.value?.filePath ?? '')) {
    previewSeq++
    previewingPath = ''
    previewLoading.value = false
    preview.value = null
    previewError.value = null
    typedConfirm.value = ''
    outcomeUnknownAck.value = false
    invalidatedNoticeState.value = null
    result.value = null
    runError.value = null
    runErrorFallbackKey.value = null
  }
})

watch(
  () => (req.value ? connStore.getConnectionEpoch(req.value.connectionId) : 0),
  (nextEpoch) => {
    if (!req.value || isRunning.value || !preview.value) return
    if (nextEpoch !== modalConnEpoch) {
      invalidatedNoticeState.value = { kind: 'i18n', key: 'tools.common.importPreviewInvalidated' }
    }
  },
)

function handleClose() {
  if (isRunning.value) return
  uiStore.closeSqlImportModal()
}
</script>

<template>
  <BaseModal
    :open="Boolean(req)"
    max-width-class="max-w-2xl"
    max-height-class="max-h-[88vh]"
    z-index-class="z-50"
    test-id="sql-import-modal"
    @close="handleClose"
  >
    <template #header>
      <div class="flex items-center gap-2 min-w-0">
        <span
          class="w-2.5 h-2.5 rounded-full shrink-0"
          :style="{ background: envColorHex(conn?.envColor) }"
        />
        <AlertOctagon v-if="isProduction" class="w-4 h-4 shrink-0 text-danger" />
        <FileUp v-else class="w-4 h-4 shrink-0 text-accent" />
        <span class="font-semibold text-sm text-ink truncate">{{ t('tools.sqlImport.title') }}</span>
        <span
          v-if="isProduction"
          class="px-1.5 py-0.5 rounded text-[11px] font-semibold bg-danger-soft text-danger shrink-0"
        >
          {{ t('tools.common.productionEnv') }}
        </span>
      </div>
    </template>

    <div v-if="req" class="p-5 space-y-4 overflow-y-auto text-xs">
      <!-- Read-Only Block Banner -->
      <div
        v-if="isReadOnly"
        data-testid="import-readonly-banner"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 flex items-start gap-2"
      >
        <ShieldAlert class="w-4 h-4 shrink-0 mt-0.5" />
        <div>
          <div class="font-semibold">{{ t('tools.sqlImport.readOnlyTitle') }}</div>
          <p class="m-0 mt-0.5">{{ t('tools.sqlImport.readOnlyDesc') }}</p>
        </div>
      </div>

      <!-- Target Connection Strip -->
      <div class="rounded-lg border border-border bg-subtle px-3 py-2 flex flex-wrap items-center justify-between gap-2">
        <div class="min-w-0">
          <span class="text-ink-muted">{{ t('tools.sqlImport.targetConnLabel') }}</span>
          <span class="font-medium text-ink">{{ conn?.name || req.connectionId }}</span>
          <span
            data-testid="import-starting-scope"
            class="font-mono-tabular text-ink-secondary"
          >
            {{ t('tools.sqlImport.startingDb', { db: preview?.startingDb || req.database || conn?.name || 'main' }) }}
            <template v-if="preview?.startingSchema || req.schema">
              {{ t('tools.sqlImport.startingSchema', { schema: preview?.startingSchema || req.schema }) }}
            </template>
          </span>
        </div>
      </div>

      <!-- Explicit Scope & No Schema Remapping Warning -->
      <div
        data-testid="import-scope-warning"
        class="rounded-lg border border-warning bg-warning-soft text-warning px-3 py-2 flex items-start gap-2 leading-relaxed"
      >
        <AlertTriangle class="w-4 h-4 shrink-0 mt-0.5" />
        <span>
          {{ t('tools.sqlImport.scopeWarningPrefix') }}<code class="font-mono-tabular">USE</code> / <code class="font-mono-tabular">SET search_path</code>{{ t('tools.sqlImport.scopeWarningSuffix') }}
        </span>
      </div>

      <!-- Oracle Import Rules Notice -->
      <div
        v-if="isOracle"
        data-testid="import-oracle-notice"
        class="rounded-lg border border-border bg-subtle text-ink-secondary px-3 py-2 flex items-start gap-2 leading-relaxed"
      >
        <AlertTriangle class="w-4 h-4 shrink-0 mt-0.5 text-accent" />
        <span>
          {{ t('tools.sqlImport.oracleNoticePrefix') }}<code class="font-mono-tabular">/</code>{{ t('tools.sqlImport.oracleNoticeMid') }}<code class="font-mono-tabular">SET DEFINE</code> / <code class="font-mono-tabular">SPOOL</code> / <code class="font-mono-tabular">@script</code> / <code class="font-mono-tabular">&amp;var</code>{{ t('tools.sqlImport.oracleNoticeSuffix') }}
        </span>
      </div>

      <!-- Plan Invalidated Banner -->
      <div
        v-if="invalidatedNotice"
        data-testid="import-invalidated-banner"
        class="rounded-lg border border-warning bg-warning-soft text-warning px-3 py-2.5 flex items-start justify-between gap-3"
      >
        <div class="flex items-start gap-2 min-w-0">
          <AlertTriangle class="w-4 h-4 shrink-0 mt-0.5" />
          <span>{{ invalidatedNotice }}</span>
        </div>
        <button
          type="button"
          data-testid="import-repreview-btn"
          class="btn btn-xs shrink-0"
          :disabled="previewLoading || isRunning || !filePath.trim()"
          @click="loadPreview"
        >
          <RefreshCw class="w-3 h-3" />
          {{ t('tools.common.repreview') }}
        </button>
      </div>

      <!-- SQL File Picker -->
      <div class="space-y-1.5">
        <label class="font-medium text-ink block">{{ t('tools.sqlImport.fileLabel') }}</label>
        <div class="flex items-center gap-2">
          <input
            v-model="filePath"
            data-testid="import-file-path-input"
            type="text"
            class="input-field input-field-sm flex-1 font-mono-tabular"
            :placeholder="t('tools.sqlImport.filePlaceholder')"
            :disabled="isRunning"
            @keyup.enter="loadPreview"
          />
          <button
            type="button"
            data-testid="import-load-preview-btn"
            class="btn btn-sm shrink-0"
            :disabled="isRunning || previewLoading || !filePath.trim()"
            @click="loadPreview"
          >
            <RefreshCw class="w-3.5 h-3.5" />
            {{ t('tools.common.loadPreview') }}
          </button>
          <button
            type="button"
            data-testid="import-pick-file-btn"
            class="btn btn-sm shrink-0"
            :disabled="isRunning || pickingFile"
            @click="pickImportFile"
          >
            <Loader2 v-if="pickingFile" class="w-3.5 h-3.5 animate-spin" />
            <FolderOpen v-else class="w-3.5 h-3.5" />
            {{ t('tools.sqlImport.pickFileBtn') }}
          </button>
        </div>
      </div>

      <!-- Preview Loading / Error -->
      <div
        v-if="previewLoading"
        data-testid="import-preview-loading"
        class="rounded-lg border border-border bg-subtle px-3 py-2.5 flex items-center gap-2 text-ink-muted"
      >
        <Loader2 class="w-3.5 h-3.5 animate-spin" />
        <span>{{ t('tools.sqlImport.previewLoading') }}</span>
      </div>

      <div
        v-else-if="previewError"
        data-testid="import-preview-error"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 flex items-start justify-between gap-2"
      >
        <div class="flex items-start gap-2 min-w-0">
          <AlertOctagon class="w-4 h-4 shrink-0 mt-0.5" />
          <div class="min-w-0">
            <div class="font-semibold">{{ t('tools.common.importPreviewErrorTitle', { code: previewError.code }) }}</div>
            <div class="mt-0.5 break-all">{{ previewError.message }}</div>
          </div>
        </div>
        <button type="button" class="btn btn-xs shrink-0" @click="loadPreview">{{ t('tools.common.retry') }}</button>
      </div>

      <!-- File Metadata & Bounded Preview -->
      <template v-else-if="preview">
        <div class="rounded-lg border border-border bg-canvas p-3 space-y-2">
          <div class="flex flex-wrap items-center justify-between gap-2 text-[11px]">
            <span data-testid="import-file-path" class="font-mono-tabular text-ink break-all">
              {{ preview.filePath }}
            </span>
            <span data-testid="import-file-size" class="font-mono-tabular text-ink-secondary shrink-0">
              {{ t('tools.sqlImport.fileSizeLabel', { size: formatBytes(preview.fileSizeBytes) }) }}
            </span>
          </div>

          <ul
            v-if="(preview.warnings ?? []).length > 0"
            data-testid="import-preview-warnings"
            class="m-0 pl-5 py-1.5 space-y-0.5 rounded border border-warning/50 bg-warning-soft/50 text-warning text-[11px]"
          >
            <li v-for="(w, idx) in preview.warnings ?? []" :key="idx">{{ w }}</li>
          </ul>

          <div class="space-y-1">
            <div class="flex items-center justify-between text-[11px] text-ink-muted">
              <span>{{ t('tools.sqlImport.boundedPreviewLabel') }}</span>
              <span v-if="preview.previewTruncated" class="text-warning">{{ t('tools.sqlImport.previewTruncated') }}</span>
            </div>
            <pre
              data-testid="import-preview-text"
              class="m-0 p-2.5 rounded border border-border bg-surface text-ink font-mono-tabular text-[11px] whitespace-pre-wrap break-all max-h-40 overflow-auto select-text"
            >{{ preview.previewText }}</pre>
          </div>
        </div>

        <!-- ContinueOnError Option -->
        <div class="rounded-lg border border-border bg-canvas px-3 py-2.5 space-y-1">
          <label class="inline-flex items-center gap-1.5 cursor-pointer select-none text-ink">
            <input
              v-model="continueOnError"
              data-testid="import-opt-continue-on-error"
              type="checkbox"
              :disabled="isRunning || isReadOnly"
            />
            <span class="font-medium">{{ t('tools.sqlImport.continueOnErrorLabel') }}</span>
          </label>
          <p class="m-0 text-[11px] text-ink-muted leading-relaxed">
            {{ t('tools.sqlImport.continueOnErrorDesc') }}
          </p>
        </div>

        <!-- Production Environment Missing ConfirmTarget Fail-Closed Banner -->
        <div
          v-if="isProduction && !preview.confirmTarget && !isReadOnly"
          data-testid="import-prod-missing-confirm-banner"
          class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 flex items-start gap-2"
        >
          <ShieldAlert class="w-4 h-4 shrink-0 mt-0.5" />
          <span>{{ t('tools.common.prodMissingConfirmTarget') }}</span>
        </div>

        <!-- Production Environment Confirm Target Gate -->
        <div
          v-if="isProduction && preview.confirmTarget && !isReadOnly"
          data-testid="import-prod-confirm-box"
          class="rounded-lg border border-danger bg-danger-soft/50 p-3 space-y-2"
        >
          <div class="font-semibold text-danger flex items-center gap-1.5">
            <ShieldAlert class="w-4 h-4 shrink-0" />
            {{ t('tools.common.prodConfirmTitle') }}
          </div>
          <p class="m-0 text-ink leading-relaxed">
            {{ t('tools.sqlImport.prodConfirmPrefix') }}<code class="px-1.5 py-0.5 rounded bg-surface border border-border font-mono-tabular text-danger font-semibold">{{ preview.confirmTarget }}</code>{{ t('tools.sqlImport.prodConfirmSuffix') }}
          </p>
          <input
            v-model="typedConfirm"
            data-testid="import-prod-confirm-input"
            type="text"
            class="input-field input-field-sm w-full font-mono-tabular"
            :placeholder="t('tools.common.prodConfirmPlaceholder', { target: preview.confirmTarget })"
            :disabled="isRunning"
          />
        </div>
      </template>

      <!-- Live Progress Panel -->
      <div
        v-if="isRunning && activeTask"
        data-testid="import-progress-panel"
        class="rounded-lg border border-accent bg-accent-soft/40 p-3 space-y-2"
      >
        <div class="flex items-center justify-between gap-2">
          <div class="flex items-center gap-2 font-medium text-ink">
            <Loader2 class="w-4 h-4 animate-spin text-accent shrink-0" />
            <span>
              {{ t('tools.sqlImport.importingLine', { line: activeTask.progress.currentLine ?? 0 }) }}
              <template v-if="progressPercent !== null"> · {{ progressPercent }}%</template>
            </span>
          </div>
          <button
            type="button"
            data-testid="import-cancel-btn"
            class="btn btn-danger btn-xs"
            :disabled="activeTask.cancelRequested"
            @click="handleCancelTransfer"
          >
            {{ activeTask.cancelRequested ? t('tools.common.canceling') : t('tools.common.cancelImport') }}
          </button>
        </div>

        <div v-if="progressPercent !== null" class="w-full h-1.5 rounded-full bg-subtle overflow-hidden">
          <div class="h-full bg-accent transition-all duration-150" :style="{ width: `${progressPercent}%` }" />
        </div>

        <div class="flex flex-wrap items-center gap-4 text-[11px] font-mono-tabular text-ink-secondary">
          <span>
            {{ t('tools.common.progressBytesRead', { bytes: formatBytes(activeTask.progress.bytesProcessed) }) }}
            <template v-if="activeTask.progress.totalBytes">
              / {{ formatBytes(activeTask.progress.totalBytes) }}
            </template>
          </span>
          <span>{{ t('tools.sqlImport.executedStmts', { count: activeTask.progress.executedStmts ?? 0 }) }}</span>
          <span data-testid="import-progress-succeeded-stmts">
            {{ t('tools.sqlImport.succeededStmts', { count: activeTask.progress.executedSucceededStmts ?? 0 }) }}
          </span>
          <span>{{ t('tools.sqlImport.failedStmts', { count: activeTask.progress.failedStmts ?? 0 }) }}</span>
        </div>
      </div>

      <!-- Run Error Banner -->
      <div
        v-if="runError"
        data-testid="import-run-error"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 space-y-1"
      >
        <div class="font-semibold flex items-center gap-1.5">
          <XCircle class="w-4 h-4 shrink-0" />
          {{ t('tools.common.importRunErrorTitle', { code: runError.code }) }}
        </div>
        <p class="m-0 break-all">{{ runErrorMessage }}</p>
        <p v-if="runError.detail" class="m-0 text-[11px] font-mono-tabular opacity-85 break-all">
          {{ runError.detail }}
        </p>
      </div>

      <!-- Terminal Result Summary -->
      <div
        v-if="result"
        data-testid="import-result-panel"
        class="rounded-lg border border-border bg-surface p-3.5 space-y-2.5"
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

        <!-- Outcome Unknown High-Severity Alert -->
        <div
          v-if="isOutcomeUnknown"
          data-testid="import-outcome-unknown-banner"
          class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 space-y-1"
        >
          <div class="font-semibold flex items-center gap-1.5">
            <HelpCircle class="w-4 h-4 shrink-0" />
            {{ t('tools.sqlImport.unknownBannerTitle', { index: result.unknownStmtIndex ?? 0, line: result.unknownStmtLine ?? 0 }) }}
          </div>
          <p class="m-0 leading-relaxed">
            {{ t('tools.sqlImport.unknownBannerDesc') }}
          </p>
          <label class="inline-flex items-center gap-1.5 pt-1 cursor-pointer select-none font-medium text-danger">
            <input
              v-model="outcomeUnknownAck"
              data-testid="import-outcome-unknown-ack"
              type="checkbox"
              :disabled="isRunning"
            />
            <span>{{ t('tools.sqlImport.unknownAckLabel') }}</span>
          </label>
        </div>

        <!-- Honest Transaction Rollback Notices -->
        <div
          v-if="result.txRolledBackOnError"
          data-testid="import-tx-rolled-back-notice"
          class="rounded-lg border border-border bg-subtle text-ink px-3 py-2 flex items-center gap-2"
        >
          <RotateCcw class="w-3.5 h-3.5 shrink-0 text-accent" />
          <span>{{ t('tools.sqlImport.txRolledBackNotice') }}</span>
        </div>

        <div
          v-if="result.uncommittedTxRolledBack"
          data-testid="import-uncommitted-tx-rolled-back-notice"
          class="rounded-lg border border-warning bg-warning-soft text-warning px-3 py-2 flex items-center gap-2"
        >
          <RotateCcw class="w-3.5 h-3.5 shrink-0" />
          <span>{{ t('tools.sqlImport.uncommittedTxRolledBackNotice') }}</span>
        </div>

        <!-- Statement Counters (strictly Succeeded statements, NEVER Committed) -->
        <div class="flex flex-wrap items-center gap-4 font-mono-tabular text-[11px] text-ink">
          <span>{{ t('tools.sqlImport.executedStmts', { count: result.executedStmts ?? 0 }) }}</span>
          <span data-testid="import-result-succeeded-stmts" class="font-semibold text-success">
            {{ t('tools.sqlImport.succeededStmts', { count: result.executedSucceededStmts ?? 0 }) }}
          </span>
          <span :class="(result.failedStmts ?? 0) > 0 ? 'font-semibold text-danger' : 'text-ink-secondary'">
            {{ t('tools.sqlImport.failedStmts', { count: result.failedStmts ?? 0 }) }}
          </span>
        </div>

        <!-- Error Details & Copy Action -->
        <div
          v-if="(result.errors ?? []).length > 0 || isOutcomeUnknown"
          class="space-y-1.5 pt-1 border-t border-border"
        >
          <div class="flex items-center justify-between gap-2">
            <span class="font-medium text-ink">
              <template v-if="(result.errors ?? []).length > 0">
                {{ t('tools.sqlImport.errorDetailsTitle', { count: (result.errors ?? []).length }) }}
              </template>
              <template v-else>
                {{ t('tools.common.exceptionDetails') }}
              </template>
            </span>
            <button
              type="button"
              data-testid="import-copy-errors-btn"
              class="btn btn-xs"
              @click="copyErrorDetails"
            >
              <Copy class="w-3 h-3" />
              {{ t('tools.common.copyErrorDetails') }}
            </button>
          </div>

          <div
            v-if="(result.errors ?? []).length > 0"
            data-testid="import-errors-list"
            class="max-h-44 overflow-y-auto space-y-1.5"
          >
            <div
              v-for="item in result.errors ?? []"
              :key="`${item.index}-${item.line}`"
              class="rounded border border-border bg-canvas px-2.5 py-2 space-y-1 text-[11px]"
            >
              <div class="flex flex-wrap items-center justify-between gap-2 font-mono-tabular">
                <span class="font-semibold text-danger">
                  {{ t('tools.sqlImport.errorItemHeader', { index: item.index, line: item.line, code: item.errorCode }) }}
                </span>
                <span class="px-1.5 py-0.5 rounded bg-subtle text-ink-secondary">{{ item.outcome }}</span>
              </div>
              <div class="text-ink break-all">{{ item.message }}</div>
              <pre
                v-if="item.sqlPreview"
                class="m-0 p-1.5 rounded bg-surface border border-border/60 font-mono-tabular text-[10px] text-ink-secondary whitespace-pre-wrap break-all"
              >{{ item.sqlPreview }}</pre>
            </div>
          </div>
        </div>
      </div>
    </div>

    <template #footer>
      <div class="flex items-center justify-between gap-2 w-full">
        <span class="text-[11px] text-ink-muted">
          {{ t('tools.sqlImport.footerHint') }}
        </span>
        <div class="flex items-center gap-2 shrink-0">
          <button
            ref="cancelBtnRef"
            type="button"
            data-testid="import-close-btn"
            :data-modal-initial-focus="isProduction ? '' : undefined"
            class="btn"
            :disabled="isRunning"
            @click="handleClose"
          >
            {{ result ? t('tools.common.close') : t('tools.common.cancel') }}
          </button>
          <button
            type="button"
            data-testid="import-submit-btn"
            class="btn"
            :class="isProduction ? 'btn-danger' : 'btn-primary'"
            :disabled="!canStartImport"
            @click="handleStartImport"
          >
            <Loader2 v-if="isRunning" class="w-3.5 h-3.5 animate-spin" />
            <FileUp v-else class="w-3.5 h-3.5" />
            {{ isRunning ? t('tools.common.importing') : t('tools.common.startImport') }}
          </button>
        </div>
      </div>
    </template>
  </BaseModal>
</template>
