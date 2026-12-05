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
  Zap,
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
  type DataColumnMapping,
  type ImportDataPreview,
  type TransferResult,
} from '@/api/types'
import { useI18n, type MessageKey, type MessageParams } from '@/i18n'
import { useConnectionsStore } from '@/stores/connections'
import { useGridEditStore } from '@/stores/gridEdit'
import { useSchemaStore } from '@/stores/schema'
import { useTransferStore } from '@/stores/transfer'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore } from '@/stores/workspace'
import { copyToClipboard } from '@/utils/clipboard'
import { envColorHex, formatBytes, formatDuration } from '@/utils/format'
import { runWithSSHChallenges } from '@/utils/sshChallenge'
import BaseModal from './BaseModal.vue'

interface TargetColumnGuard {
  blocked: boolean
  badge: string
  reason: string
}

interface ImportPreviewParseKey {
  filePath: string
  format: '' | DataFileFormat
  delimiter: string
  hasHeader: boolean
}

const { t } = useI18n()
const uiStore = useUiStore()
const connStore = useConnectionsStore()
const schemaStore = useSchemaStore()
const transferStore = useTransferStore()
const wsStore = useWorkspaceStore()
const gridEdit = useGridEditStore()

const req = computed(() => uiStore.dataImportModal)
const conn = computed(() => (req.value ? connStore.getConnection(req.value.connectionId) : undefined))
const activeConn = computed(() => (req.value ? connStore.getActive(req.value.connectionId) : undefined))
const dialect = computed(() => activeConn.value?.detectedType || conn.value?.driver)
const isPostgres = computed(() => dialect.value === EngineType.EnginePostgres)
const isOracle = computed(() => dialect.value === EngineType.EngineOracle)
const isProduction = computed(() => conn.value?.envColor === 'red')

const cancelBtnRef = ref<HTMLButtonElement | null>(null)
const filePath = ref('')
const formatOverride = ref<'' | DataFileFormat>('')
const delimiterOverride = ref<string>('')
const hasHeader = ref(true)
const nullToken = ref('')
const emptyStringAsNull = ref(false)
const batchRows = ref(500)
const continueOnError = ref(false)
const mappings = ref<DataColumnMapping[]>([])

type LocalizedNotice =
  | { kind: 'i18n'; key: MessageKey; params?: MessageParams }
  | { kind: 'raw'; text: string }

const preview = ref<ImportDataPreview | null>(null)
const previewedKey = ref<ImportPreviewParseKey | null>(null)
const previewLoading = ref(false)
const previewError = ref<AppError | null>(null)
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

const effectiveFormat = computed<DataFileFormat>(() => {
  if (formatOverride.value) return formatOverride.value
  return preview.value?.detectedFormat || DataFileFormat.DataFormatCSV
})

const showCsvOptions = computed(() => {
  if (formatOverride.value) return formatOverride.value === DataFileFormat.DataFormatCSV
  if (preview.value?.detectedFormat) return preview.value.detectedFormat === DataFileFormat.DataFormatCSV
  return true
})

const effectiveDelimiter = computed(() => {
  if (delimiterOverride.value) return delimiterOverride.value
  return preview.value?.detectedDelimiter || ','
})

const targetColumns = computed<ColumnDetail[]>(() => preview.value?.targetColumns ?? [])
const detectedColumns = computed<string[]>(() => preview.value?.detectedColumns ?? [])
const sampleRows = computed<string[][]>(() =>
  (preview.value?.sampleRows ?? []).map((row) => (Array.isArray(row) ? row : [])),
)

function getColumnGuard(col: ColumnDetail): TargetColumnGuard {
  if (col.generatedKind === 'virtual' || col.generatedKind === 'stored') {
    return {
      blocked: true,
      badge: col.generatedKind === 'virtual' ? t('tools.dataImport.virtualGenCol') : t('tools.dataImport.storedGenCol'),
      reason: col.readOnlyReason || t('tools.dataImport.genColReadOnlyReason'),
    }
  }
  if (col.identityKind === 'always') {
    return {
      blocked: true,
      badge: 'GENERATED ALWAYS',
      reason: col.readOnlyReason || t('tools.dataImport.identityAlwaysReadOnlyReason'),
    }
  }
  if (col.insertable === false) {
    return {
      blocked: true,
      badge: t('tools.dataImport.readOnlyColBadge'),
      reason: col.readOnlyReason || t('tools.dataImport.readOnlyColReason'),
    }
  }
  return { blocked: false, badge: '', reason: '' }
}

const targetColumnMap = computed(() => {
  const map = new Map<string, ColumnDetail>()
  for (const col of targetColumns.value) {
    map.set(col.name, col)
  }
  return map
})

const blockedTargetColumns = computed(() =>
  targetColumns.value
    .map((col) => ({ col, guard: getColumnGuard(col) }))
    .filter((entry) => entry.guard.blocked),
)

const mappingValidationErrors = computed<string[]>(() => {
  if (!preview.value) return []
  const errors: string[] = []
  const active = mappings.value.filter((m) => !m.skip)
  if (active.length === 0) {
    errors.push(t('tools.dataImport.errRequireMapping'))
    return errors
  }

  const hasMetadata = targetColumns.value.length > 0
  const usedTargets = new Set<string>()
  for (const m of active) {
    const target = hasMetadata ? m.targetColumn : m.targetColumn.trim()
    if (target === '') {
      errors.push(t('tools.dataImport.errMissingTarget', { source: m.sourceColumn }))
      continue
    }
    const colMeta = targetColumnMap.value.get(target)
    if (colMeta) {
      const guard = getColumnGuard(colMeta)
      if (guard.blocked) {
        errors.push(t('tools.dataImport.errBlockedTarget', { target, badge: guard.badge }))
      }
    }
    const dupKey = hasMetadata ? target : target.toLowerCase()
    if (usedTargets.has(dupKey)) {
      errors.push(t('tools.dataImport.errDuplicateTarget', { target }))
    } else {
      usedTargets.add(dupKey)
    }
  }
  return errors
})

const currentTargetRef = computed(() => {
  if (!req.value) return null
  return {
    connectionId: req.value.connectionId,
    database: schemaStore.resolveEffectiveDatabase(req.value.connectionId, req.value.database),
    schema: req.value.schema,
    table: req.value.table,
  }
})

const persistedOutcomeUnknown = computed(() =>
  currentTargetRef.value ? transferStore.getImportTargetUnknown(currentTargetRef.value) : undefined,
)

const isPreviewMatchingInputs = computed(() => {
  const trimmed = filePath.value.trim()
  const key = previewedKey.value
  if (!trimmed || !preview.value || !key) return false
  return (
    trimmed === preview.value.filePath &&
    trimmed === key.filePath &&
    formatOverride.value === key.format &&
    delimiterOverride.value === key.delimiter &&
    hasHeader.value === key.hasHeader
  )
})

const isConfirmTextValid = computed(() => {
  if (!isProduction.value) return true
  const expected = preview.value?.confirmTarget ?? ''
  if (!expected) return false
  return typedConfirm.value === expected
})

const isOutcomeUnknown = computed(() =>
  Boolean(
    persistedOutcomeUnknown.value ||
      (result.value &&
        (result.value.status === TransferStatus.TransferStatusOutcomeUnknown || result.value.requireInspectDdl)),
  ),
)

const canStartImport = computed(() => {
  if (!req.value || isRunning.value || isReadOnly.value || previewLoading.value) return false
  if (!isPreviewMatchingInputs.value) return false
  if (invalidatedNotice.value) return false
  if (mappingValidationErrors.value.length > 0) return false
  if (!isConfirmTextValid.value) return false
  if (isOutcomeUnknown.value && !outcomeUnknownAck.value) return false
  return true
})

const progressPercent = computed(() => {
  const prog = activeTask.value?.progress
  if (!prog || !prog.totalBytes || prog.totalBytes <= 0) return null
  return Math.max(0, Math.min(100, Math.round((prog.bytesProcessed / prog.totalBytes) * 100)))
})

const formatDisplayLabel = computed(() => {
  switch (effectiveFormat.value) {
    case DataFileFormat.DataFormatJSONArray:
      return 'JSON Array'
    case DataFileFormat.DataFormatNDJSON:
      return 'NDJSON'
    default:
      return 'CSV'
  }
})

const delimiterDisplayLabel = computed(() => {
  if (effectiveDelimiter.value === ';') return t('tools.common.delimSemicolon')
  if (effectiveDelimiter.value === '\t') return t('tools.common.delimTab')
  return t('tools.common.delimComma')
})

const resultBadge = computed(() => {
  switch (result.value?.status) {
    case TransferStatus.TransferStatusSucceeded:
      return { label: t('tools.sqlImport.statusSucceeded'), cls: 'bg-success-soft text-success', icon: CheckCircle2 }
    case TransferStatus.TransferStatusPartialFailed:
      return { label: t('tools.dataImport.statusPartialFailed'), cls: 'bg-warning-soft text-warning', icon: AlertTriangle }
    case TransferStatus.TransferStatusCanceled:
      return { label: t('tools.common.canceled'), cls: 'bg-warning-soft text-warning', icon: AlertTriangle }
    case TransferStatus.TransferStatusOutcomeUnknown:
      return { label: t('tools.dataImport.statusOutcomeUnknown'), cls: 'bg-danger text-white', icon: HelpCircle }
    default:
      return { label: t('tools.sqlImport.statusFailed'), cls: 'bg-danger-soft text-danger', icon: XCircle }
  }
})

function buildInitialMappings(res: ImportDataPreview): DataColumnMapping[] {
  const tCols = res.targetColumns ?? []
  const tColByName = new Map<string, ColumnDetail>()
  const tColByLower = new Map<string, ColumnDetail>()
  for (const col of tCols) {
    tColByName.set(col.name, col)
    tColByLower.set(col.name.toLowerCase(), col)
  }

  if ((res.suggestedMappings ?? []).length > 0) {
    return (res.suggestedMappings ?? []).map((m) => {
      const targetMeta = m.targetColumn ? tColByName.get(m.targetColumn) : undefined
      if (targetMeta && getColumnGuard(targetMeta).blocked) {
        return { sourceColumn: m.sourceColumn, targetColumn: '', skip: true }
      }
      return {
        sourceColumn: m.sourceColumn,
        targetColumn: m.targetColumn ?? '',
        skip: Boolean(m.skip),
      }
    })
  }

  return (res.detectedColumns ?? []).map((src) => {
    const matched = tColByName.get(src) ?? tColByLower.get(src.toLowerCase())
    if (matched) {
      if (getColumnGuard(matched).blocked) {
        return { sourceColumn: src, targetColumn: '', skip: true }
      }
      return { sourceColumn: src, targetColumn: matched.name, skip: false }
    }
    if (tCols.length === 0) {
      return { sourceColumn: src, targetColumn: src, skip: false }
    }
    return { sourceColumn: src, targetColumn: '', skip: true }
  })
}

async function pickImportFile() {
  if (!req.value || isRunning.value || pickingFile.value) return
  pickingFile.value = true
  try {
    const picked = await api.pickImportDataFile()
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
    previewedKey.value = null
    mappings.value = []
    previewError.value = null
    return
  }

  const seq = ++previewSeq
  const reqFormat = formatOverride.value
  const reqDelimiter = delimiterOverride.value
  const reqHasHeader = hasHeader.value
  previewingPath = path
  previewLoading.value = true
  previewedKey.value = null
  previewError.value = null
  invalidatedNoticeState.value = null
  typedConfirm.value = ''
  outcomeUnknownAck.value = false
  const capturedConnEpoch = connStore.getConnectionEpoch(curReq.connectionId)
  modalConnEpoch = capturedConnEpoch

  try {
    const res = await api.previewImportData({
      connectionId: curReq.connectionId,
      database: curReq.database,
      schema: curReq.schema,
      table: curReq.table,
      filePath: path,
      format: reqFormat || undefined,
      delimiter: reqDelimiter || undefined,
      hasHeader: reqHasHeader,
    })
    if (
      seq !== previewSeq ||
      !req.value ||
      filePath.value.trim() !== path ||
      formatOverride.value !== reqFormat ||
      delimiterOverride.value !== reqDelimiter ||
      hasHeader.value !== reqHasHeader
    ) {
      return
    }
    const resolvedPath = res.filePath || path
    if (res.filePath && res.filePath !== filePath.value) {
      previewingPath = res.filePath
      filePath.value = res.filePath
    }
    preview.value = res
    previewedKey.value = {
      filePath: resolvedPath,
      format: reqFormat,
      delimiter: reqDelimiter,
      hasHeader: reqHasHeader,
    }
    mappings.value = buildInitialMappings(res)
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
    if (
      seq !== previewSeq ||
      !req.value ||
      filePath.value.trim() !== path ||
      formatOverride.value !== reqFormat ||
      delimiterOverride.value !== reqDelimiter ||
      hasHeader.value !== reqHasHeader
    ) {
      return
    }
    preview.value = null
    previewedKey.value = null
    mappings.value = []
    previewError.value = parseAppError(err)
  } finally {
    if (seq === previewSeq) {
      previewLoading.value = false
    }
  }
}

function refreshAfterImport(connectionId: string, database: string, schema: string, table: string) {
  const effectiveDb = schemaStore.resolveEffectiveDatabase(connectionId, database)
  void schemaStore.loadObjects(connectionId, effectiveDb, schema, true).catch(() => {})

  for (const tab of wsStore.tabs) {
    if (tab.kind !== 'browse') continue
    if (tab.connectionId !== connectionId) continue
    const tabEffectiveDb = schemaStore.resolveEffectiveDatabase(connectionId, tab.database)
    if (tabEffectiveDb !== effectiveDb || tab.schema !== schema || tab.table !== table) continue
    if (!gridEdit.hasChanges(tab.id) && !gridEdit.isCommitUnknown(tab.id) && !gridEdit.isSubmitting(tab.id)) {
      void wsStore.refreshBrowseTab(tab.id, { force: true, reloadDetail: false }).catch(() => {})
    } else if (!gridEdit.isCommitUnknown(tab.id)) {
      wsStore.markBrowseTabStale(
        tab.id,
        t('tools.dataImport.browseTabStaleAfterImport', { table }),
      )
    }
  }
}

async function handleStartImport() {
  const curReq = req.value
  const curPreview = preview.value
  if (!curReq || !curPreview || !canStartImport.value) return

  const clampedBatch = Math.max(1, Math.min(2000, Math.floor(Number(batchRows.value) || 500)))
  batchRows.value = clampedBatch

  const targetRef = {
    connectionId: curReq.connectionId,
    database: schemaStore.resolveEffectiveDatabase(curReq.connectionId, curReq.database),
    schema: curReq.schema,
    table: curReq.table,
  }
  if (persistedOutcomeUnknown.value && outcomeUnknownAck.value) {
    transferStore.clearImportTargetUnknown(targetRef)
  }

  const taskId = transferStore.generateTaskId(TransferKind.TransferKindImportData)
  activeTaskId.value = taskId
  result.value = null
  runError.value = null
  runErrorFallbackKey.value = null
  invalidatedNoticeState.value = null
  outcomeUnknownAck.value = false

  const isCsv = effectiveFormat.value === DataFileFormat.DataFormatCSV
  const hasMetadata = targetColumns.value.length > 0

  const importPayload = {
    taskId,
    connectionId: curReq.connectionId,
    database: curReq.database,
    schema: curReq.schema,
    table: curReq.table,
    filePath: curPreview.filePath || filePath.value.trim(),
    format: effectiveFormat.value,
    delimiter: isCsv ? effectiveDelimiter.value : undefined,
    hasHeader: isCsv ? hasHeader.value : false,
    nullToken: isCsv ? nullToken.value : undefined,
    emptyStringAsNull: isCsv ? emptyStringAsNull.value : undefined,
    mappings: mappings.value.map((m) => ({
      sourceColumn: m.sourceColumn,
      targetColumn: m.skip ? '' : hasMetadata ? m.targetColumn : m.targetColumn.trim(),
      skip: m.skip,
    })),
    batchRows: clampedBatch,
    continueOnError: continueOnError.value,
    targetSnapshot: curPreview.targetSnapshot,
    confirmTarget: isProduction.value ? typedConfirm.value : undefined,
    expectedFileSizeBytes: curPreview.fileSizeBytes,
    expectedFileModTimeNs: curPreview.fileModTimeNs,
    expectedFileHeadSha256: curPreview.fileHeadSha256,
  }

  transferStore.startTask({
    taskId,
    kind: TransferKind.TransferKindImportData,
    connectionId: curReq.connectionId,
    database: curReq.database,
    schema: curReq.schema,
    table: curReq.table,
    filePath: importPayload.filePath,
    totalBytes: curPreview.fileSizeBytes,
  })

  const outcome = await runWithSSHChallenges<TransferResult>({
    run: (secret) =>
      secret
        ? api.importTableDataWithSSHSecret(importPayload, secret.secret, secret.saveSecret)
        : api.importTableData(importPayload),
    isStillCurrent: () => activeTaskId.value === taskId,
    onTrustHostKey: (hostPort, algorithm, fingerprint) => api.trustSSHHostKey(hostPort, algorithm, fingerprint),
    onCredentialSaved: () => {
      void connStore.loadConnections()
    },
  })

  if (outcome.ok) {
    transferStore.finishTask(taskId, outcome.value)
    if (
      outcome.value.status === TransferStatus.TransferStatusOutcomeUnknown ||
      outcome.value.requireInspectDdl
    ) {
      transferStore.markImportTargetUnknown({
        ...targetRef,
        filePath: outcome.value.filePath || importPayload.filePath,
      })
    }
    if (activeTaskId.value === taskId) {
      result.value = outcome.value
    }
    const shouldRefresh =
      outcome.value.status === TransferStatus.TransferStatusSucceeded ||
      outcome.value.status === TransferStatus.TransferStatusPartialFailed ||
      outcome.value.status === TransferStatus.TransferStatusOutcomeUnknown ||
      (outcome.value.rowsImported ?? 0) > 0
    if (shouldRefresh) {
      refreshAfterImport(curReq.connectionId, curReq.database, curReq.schema, curReq.table)
    }

    if (outcome.value.status === TransferStatus.TransferStatusSucceeded) {
      const fastLabel = outcome.value.usedFastCopy ? t('tools.dataImport.fastCopySuffix') : ''
      uiStore.notify(
        'success',
        t('tools.dataImport.notifySucceededTitle'),
        t('tools.dataImport.notifySucceededDetail', {
          table: curReq.table,
          rows: (outcome.value.rowsImported ?? 0).toLocaleString(),
          fastLabel,
        }),
      )
    } else if (outcome.value.status === TransferStatus.TransferStatusPartialFailed) {
      uiStore.notify(
        'warning',
        t('tools.dataImport.notifyPartialTitle'),
        t('tools.dataImport.notifyPartialDetail', {
          imported: (outcome.value.rowsImported ?? 0).toLocaleString(),
          failed: (outcome.value.failedRows ?? 0).toLocaleString(),
        }),
        5500,
      )
    } else if (outcome.value.status === TransferStatus.TransferStatusOutcomeUnknown) {
      uiStore.notify(
        'error',
        t('tools.dataImport.notifyUnknownTitle'),
        t('tools.dataImport.notifyUnknownDetail'),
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
      : { kind: 'i18n', key: 'tools.dataImport.planInvalidatedFallback' }
    preview.value = null
    previewedKey.value = null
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
  const lines: string[] = []
  if (
    isOutcomeUnknown.value ||
    res?.status === TransferStatus.TransferStatusOutcomeUnknown ||
    res?.requireInspectDdl
  ) {
    lines.push(t('tools.dataImport.copyUnknownLine'))
  }
  for (const item of res?.rowErrors ?? []) {
    lines.push(
      `Row #${item.rowNumber} (Line ${item.line}) [${item.outcome}] ${item.errorCode}: ${item.message}`,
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
    formatOverride.value = ''
    delimiterOverride.value = ''
    hasHeader.value = true
    nullToken.value = ''
    emptyStringAsNull.value = false
    batchRows.value = 500
    continueOnError.value = false
    mappings.value = []
    preview.value = null
    previewedKey.value = null
    previewError.value = null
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
    previewedKey.value = null
    mappings.value = []
    previewError.value = null
    typedConfirm.value = ''
    outcomeUnknownAck.value = false
    invalidatedNoticeState.value = null
    result.value = null
    runError.value = null
    runErrorFallbackKey.value = null
  }
})

watch([formatOverride, delimiterOverride, hasHeader], () => {
  if (!req.value || isRunning.value) return
  const shouldReload = Boolean(previewLoading.value || preview.value || previewError.value)
  if (!shouldReload) return
  previewSeq++
  preview.value = null
  previewedKey.value = null
  mappings.value = []
  previewError.value = null
  result.value = null
  runError.value = null
  runErrorFallbackKey.value = null
  if (!filePath.value.trim()) {
    previewLoading.value = false
    previewingPath = ''
    return
  }
  void loadPreview()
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
  uiStore.closeDataImportModal()
}
</script>

<template>
  <BaseModal
    :open="Boolean(req)"
    max-width-class="max-w-3xl"
    max-height-class="max-h-[90vh]"
    z-index-class="z-50"
    test-id="data-import-modal"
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
        <span class="font-semibold text-sm text-ink truncate">{{ t('tools.dataImport.title') }}</span>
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
        data-testid="data-import-readonly-banner"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 flex items-start gap-2"
      >
        <ShieldAlert class="w-4 h-4 shrink-0 mt-0.5" />
        <div>
          <div class="font-semibold">{{ t('tools.dataImport.readOnlyTitle') }}</div>
          <p class="m-0 mt-0.5">{{ t('tools.dataImport.readOnlyDesc') }}</p>
        </div>
      </div>

      <!-- Target Table Strip -->
      <div class="rounded-lg border border-border bg-subtle px-3 py-2 flex flex-wrap items-center justify-between gap-2">
        <div class="min-w-0">
          <span class="text-ink-muted">{{ t('tools.dataImport.targetTableLabel') }}</span>
          <span class="font-medium text-ink">{{ conn?.name || req.connectionId }}</span>
          <span data-testid="data-import-target-summary" class="font-mono-tabular text-ink-secondary">
            · {{ targetSummary }}
          </span>
        </div>
        <span
          v-if="isPostgres && !continueOnError"
          data-testid="data-import-pg-copy-hint"
          class="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] font-medium bg-accent-soft text-accent-text shrink-0"
        >
          <Zap class="w-3 h-3" />
          {{ t('tools.dataImport.pgCopyHint') }}
        </span>
      </div>

      <!-- Oracle Notice -->
      <div
        v-if="isOracle"
        data-testid="data-import-oracle-notice"
        class="rounded-lg border border-border bg-subtle text-ink-secondary px-3 py-2 flex items-start gap-2 leading-relaxed"
      >
        <AlertTriangle class="w-4 h-4 shrink-0 mt-0.5 text-accent" />
        <span>
          {{ t('tools.dataImport.oracleNoticePrefix') }}<code class="font-mono-tabular">LOCK TABLE ... IN ROW SHARE MODE NOWAIT</code>{{ t('tools.dataImport.oracleNoticeMid1') }}<code class="font-mono-tabular">:1</code>/<code class="font-mono-tabular">:2</code>{{ t('tools.dataImport.oracleNoticeMid2') }}<code class="font-mono-tabular">NUMBER</code>{{ t('tools.dataImport.oracleNoticeMid3') }}<code class="font-mono-tabular">NULL</code>{{ t('tools.dataImport.oracleNoticeSuffix') }}
        </span>
      </div>

      <!-- Plan Invalidated Banner -->
      <div
        v-if="invalidatedNotice"
        data-testid="data-import-invalidated-banner"
        class="rounded-lg border border-warning bg-warning-soft text-warning px-3 py-2.5 flex items-start justify-between gap-3"
      >
        <div class="flex items-start gap-2 min-w-0">
          <AlertTriangle class="w-4 h-4 shrink-0 mt-0.5" />
          <span>{{ invalidatedNotice }}</span>
        </div>
        <button
          type="button"
          data-testid="data-import-repreview-btn"
          class="btn btn-xs shrink-0"
          :disabled="previewLoading || isRunning || !filePath.trim()"
          @click="loadPreview"
        >
          <RefreshCw class="w-3 h-3" />
          {{ t('tools.common.repreview') }}
        </button>
      </div>

      <!-- Outcome Unknown High-Severity Persistent Alert -->
      <div
        v-if="isOutcomeUnknown"
        data-testid="data-import-outcome-unknown-banner"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 space-y-1"
      >
        <div class="font-semibold flex items-center gap-1.5">
          <HelpCircle class="w-4 h-4 shrink-0" />
          {{ t('tools.dataImport.unknownBannerTitle') }}
        </div>
        <p class="m-0 leading-relaxed">
          {{ t('tools.dataImport.unknownBannerDesc') }}
        </p>
        <p v-if="persistedOutcomeUnknown?.filePath" class="m-0 font-mono-tabular text-[11px] opacity-90 break-all">
          {{ t('tools.dataImport.unknownLastFile', { path: persistedOutcomeUnknown.filePath }) }}
        </p>
        <label class="inline-flex items-center gap-1.5 pt-1 cursor-pointer select-none font-medium text-danger">
          <input
            v-model="outcomeUnknownAck"
            data-testid="data-import-outcome-unknown-ack"
            type="checkbox"
            :disabled="isRunning"
          />
          <span>{{ t('tools.dataImport.unknownAckLabel') }}</span>
        </label>
      </div>

      <!-- File Picker -->
      <div class="space-y-1.5">
        <label class="font-medium text-ink block">{{ t('tools.dataImport.fileLabel') }}</label>
        <div class="flex items-center gap-2">
          <input
            v-model="filePath"
            data-testid="data-import-file-path-input"
            type="text"
            class="input-field input-field-sm flex-1 font-mono-tabular"
            :placeholder="t('tools.dataImport.filePlaceholder')"
            :disabled="isRunning"
            @keyup.enter="loadPreview"
          />
          <button
            type="button"
            data-testid="data-import-load-preview-btn"
            class="btn btn-sm shrink-0"
            :disabled="isRunning || previewLoading || !filePath.trim()"
            @click="loadPreview"
          >
            <RefreshCw class="w-3.5 h-3.5" />
            {{ t('tools.common.loadPreview') }}
          </button>
          <button
            type="button"
            data-testid="data-import-pick-file-btn"
            class="btn btn-sm shrink-0"
            :disabled="isRunning || pickingFile"
            @click="pickImportFile"
          >
            <Loader2 v-if="pickingFile" class="w-3.5 h-3.5 animate-spin" />
            <FolderOpen v-else class="w-3.5 h-3.5" />
            {{ t('tools.dataImport.pickFileBtn') }}
          </button>
        </div>
      </div>

      <!-- Parse Options (Format / Delimiter / Header / NULL) -->
      <div class="rounded-lg border border-border bg-canvas p-3 space-y-2.5">
        <div class="grid grid-cols-1 sm:grid-cols-3 gap-3">
          <label class="space-y-1 text-ink-secondary">
            <span class="block text-[11px] font-medium text-ink">{{ t('tools.dataImport.formatLabel') }}</span>
            <select
              v-model="formatOverride"
              data-testid="data-import-format-select"
              class="input-field input-field-sm w-full"
              :disabled="isRunning"
            >
              <option value="">{{ t('tools.dataImport.autoDetect') }}</option>
              <option :value="DataFileFormat.DataFormatCSV">CSV (.csv)</option>
              <option :value="DataFileFormat.DataFormatJSONArray">JSON Array (.json)</option>
              <option :value="DataFileFormat.DataFormatNDJSON">NDJSON (.ndjson)</option>
            </select>
          </label>

          <label v-if="showCsvOptions" class="space-y-1 text-ink-secondary">
            <span class="block text-[11px] font-medium text-ink">{{ t('tools.dataImport.csvDelimiterLabel') }}</span>
            <select
              v-model="delimiterOverride"
              data-testid="data-import-delimiter-select"
              class="input-field input-field-sm w-full font-mono-tabular"
              :disabled="isRunning"
            >
              <option value="">{{ t('tools.dataImport.autoDetect') }}</option>
              <option value=",">{{ t('tools.common.delimComma') }}</option>
              <option value=";">{{ t('tools.common.delimSemicolon') }}</option>
              <option :value="'\t'">{{ t('tools.common.delimTab') }}</option>
            </select>
          </label>

          <label v-if="showCsvOptions" class="space-y-1 text-ink-secondary">
            <span class="block text-[11px] font-medium text-ink">{{ t('tools.dataImport.nullTokenLabel') }}</span>
            <input
              v-model="nullToken"
              data-testid="data-import-null-token"
              type="text"
              class="input-field input-field-sm w-full font-mono-tabular"
              :placeholder="t('tools.dataImport.nullTokenPlaceholder')"
              :disabled="isRunning"
            />
          </label>
        </div>

        <div v-if="showCsvOptions" class="flex flex-wrap items-center gap-4 pt-1 border-t border-border/60">
          <label class="inline-flex items-center gap-1.5 cursor-pointer select-none text-ink">
            <input
              v-model="hasHeader"
              data-testid="data-import-has-header"
              type="checkbox"
              :disabled="isRunning"
            />
            <span>{{ t('tools.dataImport.hasHeaderLabel') }}</span>
          </label>
          <label class="inline-flex items-center gap-1.5 cursor-pointer select-none text-ink">
            <input
              v-model="emptyStringAsNull"
              data-testid="data-import-empty-as-null"
              type="checkbox"
              :disabled="isRunning"
            />
            <span>{{ t('tools.dataImport.emptyAsNullLabel') }}</span>
          </label>
        </div>
      </div>

      <!-- Preview Loading / Error -->
      <div
        v-if="previewLoading"
        data-testid="data-import-preview-loading"
        class="rounded-lg border border-border bg-subtle px-3 py-2.5 flex items-center gap-2 text-ink-muted"
      >
        <Loader2 class="w-3.5 h-3.5 animate-spin" />
        <span>{{ t('tools.dataImport.previewLoading') }}</span>
      </div>

      <div
        v-else-if="previewError"
        data-testid="data-import-preview-error"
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

      <!-- Preview Results: File Metadata, Sample Table, Interactive Column Mapping -->
      <template v-else-if="preview">
        <div class="rounded-lg border border-border bg-canvas p-3 space-y-2.5">
          <div class="flex flex-wrap items-center justify-between gap-2 text-[11px]">
            <span data-testid="data-import-file-path" class="font-mono-tabular text-ink break-all">
              {{ preview.filePath }}
            </span>
            <div class="flex items-center gap-2 shrink-0 font-mono-tabular">
              <span class="px-1.5 py-0.5 rounded bg-subtle text-ink-secondary">
                {{ formatDisplayLabel }}<template v-if="effectiveFormat === DataFileFormat.DataFormatCSV"> · {{ delimiterDisplayLabel }}</template>
              </span>
              <span data-testid="data-import-file-size" class="text-ink-secondary">
                {{ formatBytes(preview.fileSizeBytes) }}
              </span>
            </div>
          </div>

          <ul
            v-if="(preview.warnings ?? []).length > 0"
            data-testid="data-import-preview-warnings"
            class="m-0 pl-5 py-1.5 space-y-0.5 rounded border border-warning/50 bg-warning-soft/50 text-warning text-[11px]"
          >
            <li v-for="(w, idx) in preview.warnings ?? []" :key="idx">{{ w }}</li>
          </ul>

          <!-- Bounded Sample Table (<= 20 rows) -->
          <div class="space-y-1">
            <div class="flex items-center justify-between text-[11px] text-ink-muted">
              <span>{{ t('tools.dataImport.samplePreviewLabel') }}</span>
              <span v-if="preview.previewTruncated" class="text-warning">{{ t('tools.dataImport.sampleTruncated') }}</span>
            </div>
            <div class="max-h-40 overflow-auto rounded border border-border bg-surface">
              <table
                data-testid="data-import-sample-table"
                class="w-full border-collapse text-[11px] font-mono-tabular"
              >
                <thead class="sticky top-0 bg-subtle text-ink-secondary">
                  <tr>
                    <th class="px-2 py-1 text-left border-b border-border w-8">#</th>
                    <th
                      v-for="(col, idx) in detectedColumns"
                      :key="`${col}-${idx}`"
                      class="px-2 py-1 text-left border-b border-border whitespace-nowrap"
                    >
                      {{ col }}
                    </th>
                  </tr>
                </thead>
                <tbody>
                  <tr
                    v-for="(row, rIdx) in sampleRows"
                    :key="rIdx"
                    class="border-b border-border/50 last:border-b-0"
                  >
                    <td class="px-2 py-1 text-ink-muted">{{ rIdx + 1 }}</td>
                    <td
                      v-for="(_, cIdx) in detectedColumns"
                      :key="cIdx"
                      class="px-2 py-1 text-ink whitespace-nowrap max-w-[200px] truncate"
                      :title="row[cIdx] ?? ''"
                    >
                      {{ row[cIdx] ?? '' }}
                    </td>
                  </tr>
                  <tr v-if="sampleRows.length === 0">
                    <td :colspan="detectedColumns.length + 1" class="px-2 py-2 text-center text-ink-muted">
                      {{ t('tools.dataImport.noSampleRows') }}
                    </td>
                  </tr>
                </tbody>
              </table>
            </div>
          </div>
        </div>

        <!-- Interactive Column Mapping Table -->
        <div class="rounded-lg border border-border bg-canvas p-3 space-y-2">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="font-medium text-ink">{{ t('tools.dataImport.mappingTitle') }}</span>
            <span v-if="targetColumns.length === 0" class="text-[11px] text-warning">
              {{ t('tools.dataImport.offlineNoTargetMeta') }}
            </span>
          </div>

          <!-- Blocked Generated / GENERATED ALWAYS Columns Legend -->
          <div
            v-if="blockedTargetColumns.length > 0"
            data-testid="data-import-blocked-cols-notice"
            class="rounded border border-border bg-subtle px-2.5 py-1.5 flex flex-wrap items-center gap-1.5 text-[11px] text-ink-secondary"
          >
            <span class="font-medium text-ink">{{ t('tools.dataImport.blockedColsLabel') }}</span>
            <span
              v-for="item in blockedTargetColumns"
              :key="item.col.name"
              :data-testid="`data-import-blocked-col-badge-${item.col.name}`"
              class="inline-flex items-center gap-1 px-1.5 py-0.5 rounded bg-warning-soft text-warning font-mono-tabular"
              :title="item.guard.reason"
            >
              <span>{{ item.col.name }}</span>
              <span class="text-[10px]">({{ item.guard.badge }})</span>
            </span>
          </div>

          <div class="max-h-52 overflow-auto rounded border border-border bg-surface">
            <table data-testid="data-import-mapping-table" class="w-full border-collapse text-xs">
              <thead class="sticky top-0 bg-subtle text-ink-secondary text-[11px]">
                <tr>
                  <th class="px-2.5 py-1.5 text-left border-b border-border">{{ t('tools.dataImport.colHeaderSource') }}</th>
                  <th class="px-2.5 py-1.5 text-left border-b border-border">{{ t('tools.dataImport.colHeaderTarget', { table: req.table }) }}</th>
                  <th class="px-2.5 py-1.5 text-center border-b border-border w-20">{{ t('tools.dataImport.colHeaderSkip') }}</th>
                </tr>
              </thead>
              <tbody>
                <tr
                  v-for="(mapping, idx) in mappings"
                  :key="`${mapping.sourceColumn}-${idx}`"
                  class="border-b border-border/50 last:border-b-0"
                  :class="mapping.skip ? 'opacity-60' : ''"
                >
                  <td class="px-2.5 py-1.5 font-mono-tabular text-ink">
                    {{ mapping.sourceColumn }}
                  </td>
                  <td class="px-2.5 py-1.5">
                    <select
                      v-if="targetColumns.length > 0"
                      v-model="mapping.targetColumn"
                      :data-testid="`data-import-map-target-${idx}`"
                      class="input-field input-field-sm w-full font-mono-tabular"
                      :disabled="isRunning || isReadOnly || mapping.skip"
                    >
                      <option value="">{{ t('tools.dataImport.selectTargetPlaceholder') }}</option>
                      <option
                        v-for="col in targetColumns"
                        :key="col.name"
                        :value="col.name"
                        :disabled="getColumnGuard(col).blocked"
                      >
                        {{ col.name }} ({{ col.dataType }})<template v-if="getColumnGuard(col).blocked"> [{{ getColumnGuard(col).badge }}]</template>
                      </option>
                    </select>
                    <input
                      v-else
                      v-model="mapping.targetColumn"
                      :data-testid="`data-import-map-target-${idx}`"
                      type="text"
                      class="input-field input-field-sm w-full font-mono-tabular"
                      :placeholder="t('tools.dataImport.targetColInputPlaceholder')"
                      :disabled="isRunning || isReadOnly || mapping.skip"
                    />
                  </td>
                  <td class="px-2.5 py-1.5 text-center">
                    <input
                      v-model="mapping.skip"
                      :data-testid="`data-import-map-skip-${idx}`"
                      type="checkbox"
                      :disabled="isRunning || isReadOnly"
                    />
                  </td>
                </tr>
              </tbody>
            </table>
          </div>

          <ul
            v-if="mappingValidationErrors.length > 0"
            data-testid="data-import-mapping-errors"
            class="m-0 pl-5 py-1.5 space-y-0.5 rounded border border-danger bg-danger-soft text-danger text-[11px]"
          >
            <li v-for="(errMsg, idx) in mappingValidationErrors" :key="idx">{{ errMsg }}</li>
          </ul>
        </div>

        <!-- Execution Mode (Atomic / CopyFrom vs ContinueOnError) & Batch Rows -->
        <div class="rounded-lg border border-border bg-canvas px-3 py-2.5 space-y-2">
          <div class="flex flex-wrap items-center justify-between gap-3">
            <label class="inline-flex items-center gap-1.5 cursor-pointer select-none text-ink">
              <input
                v-model="continueOnError"
                data-testid="data-import-opt-continue-on-error"
                type="checkbox"
                :disabled="isRunning || isReadOnly"
              />
              <span class="font-medium">{{ t('tools.dataImport.continueOnErrorLabel') }}</span>
            </label>

            <label class="inline-flex items-center gap-1.5 text-ink-secondary">
              <span>{{ t('tools.dataImport.batchRowsLabel') }}</span>
              <input
                v-model.number="batchRows"
                data-testid="data-import-batch-rows"
                type="number"
                min="1"
                max="2000"
                class="input-field input-field-sm w-24 font-mono-tabular"
                :disabled="isRunning || isReadOnly"
              />
            </label>
          </div>
          <p class="m-0 text-[11px] text-ink-muted leading-relaxed">
            <template v-if="!continueOnError">
              {{ t('tools.dataImport.atomicDescPrefix') }}<strong>{{ t('tools.dataImport.atomicDescStrong') }}</strong>{{ t('tools.dataImport.atomicDescMid') }}<code class="font-mono-tabular">pgx.CopyFrom</code>{{ t('tools.dataImport.atomicDescSuffix') }}
            </template>
            <template v-else>
              {{ t('tools.dataImport.continueDescPrefix') }}<strong>{{ t('tools.dataImport.continueDescStrong') }}</strong>{{ t('tools.dataImport.continueDescSuffix') }}
            </template>
          </p>
        </div>

        <!-- Production Environment Missing ConfirmTarget Fail-Closed Banner -->
        <div
          v-if="isProduction && !preview.confirmTarget && !isReadOnly"
          data-testid="data-import-prod-missing-confirm-banner"
          class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 flex items-start gap-2"
        >
          <ShieldAlert class="w-4 h-4 shrink-0 mt-0.5" />
          <span>{{ t('tools.common.prodMissingConfirmTarget') }}</span>
        </div>

        <!-- Production Environment Confirm Target Gate -->
        <div
          v-if="isProduction && preview.confirmTarget && !isReadOnly"
          data-testid="data-import-prod-confirm-box"
          class="rounded-lg border border-danger bg-danger-soft/50 p-3 space-y-2"
        >
          <div class="font-semibold text-danger flex items-center gap-1.5">
            <ShieldAlert class="w-4 h-4 shrink-0" />
            {{ t('tools.common.prodConfirmTitle') }}
          </div>
          <p class="m-0 text-ink leading-relaxed">
            {{ t('tools.dataImport.prodConfirmPrefix') }}<code class="px-1.5 py-0.5 rounded bg-surface border border-border font-mono-tabular text-danger font-semibold">{{ preview.confirmTarget }}</code>{{ t('tools.dataImport.prodConfirmSuffix') }}
          </p>
          <input
            v-model="typedConfirm"
            data-testid="data-import-prod-confirm-input"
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
        data-testid="data-import-progress-panel"
        class="rounded-lg border border-accent bg-accent-soft/40 p-3 space-y-2"
      >
        <div class="flex items-center justify-between gap-2">
          <div class="flex items-center gap-2 font-medium text-ink">
            <Loader2 class="w-4 h-4 animate-spin text-accent shrink-0" />
            <span>
              {{ t('tools.dataImport.importingTable', { table: req.table }) }}<template v-if="activeTask.progress.currentLine">{{ t('tools.dataImport.importingLineSuffix', { line: activeTask.progress.currentLine }) }}</template>
              <template v-if="progressPercent !== null"> · {{ progressPercent }}%</template>
            </span>
          </div>
          <button
            type="button"
            data-testid="data-import-cancel-btn"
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
          <span data-testid="data-import-progress-rows">
            {{ t('tools.common.progressRows', { rows: (activeTask.progress.rowsProcessed ?? 0).toLocaleString() }) }}
          </span>
          <span v-if="(activeTask.progress.failedRows ?? 0) > 0" class="text-danger">
            {{ t('tools.dataImport.progressFailedRows', { rows: (activeTask.progress.failedRows ?? 0).toLocaleString() }) }}
          </span>
        </div>
      </div>

      <!-- Run Error Banner -->
      <div
        v-if="runError"
        data-testid="data-import-run-error"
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
        data-testid="data-import-result-panel"
        class="rounded-lg border border-border bg-surface p-3.5 space-y-2.5"
      >
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="flex flex-wrap items-center gap-2">
            <span class="inline-flex items-center gap-1.5 px-2 py-0.5 rounded-full text-[11px] font-semibold" :class="resultBadge.cls">
              <component :is="resultBadge.icon" class="w-3.5 h-3.5" />
              {{ resultBadge.label }}
            </span>
            <span
              v-if="result.usedFastCopy"
              data-testid="data-import-fast-copy-badge"
              class="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] font-semibold bg-accent-soft text-accent-text"
            >
              <Zap class="w-3 h-3" />
              {{ t('tools.dataImport.fastCopyBadge') }}
            </span>
          </div>
          <span class="text-[11px] font-mono-tabular text-ink-muted">
            {{ t('tools.common.elapsed', { duration: formatDuration(result.durationMs) }) }}
          </span>
        </div>

        <!-- Rollback Notice -->
        <div
          v-if="result.txRolledBackOnError"
          data-testid="data-import-tx-rolled-back-notice"
          class="rounded-lg border border-border bg-subtle text-ink px-3 py-2 flex items-center gap-2"
        >
          <RotateCcw class="w-3.5 h-3.5 shrink-0 text-accent" />
          <span>{{ t('tools.dataImport.txRolledBackNotice') }}</span>
        </div>

        <!-- Row Counters -->
        <div class="flex flex-wrap items-center gap-4 font-mono-tabular text-[11px] text-ink">
          <span data-testid="data-import-result-imported-rows" class="font-semibold text-success">
            {{ t('tools.dataImport.resultImportedRows', { rows: (result.rowsImported ?? 0).toLocaleString() }) }}
          </span>
          <span
            data-testid="data-import-result-failed-rows"
            :class="(result.failedRows ?? 0) > 0 ? 'font-semibold text-danger' : 'text-ink-secondary'"
          >
            {{ t('tools.dataImport.resultFailedRows', { rows: (result.failedRows ?? 0).toLocaleString() }) }}
          </span>
        </div>

        <!-- Exact Row Errors Table & Copy Action -->
        <div
          v-if="(result.rowErrors ?? []).length > 0 || isOutcomeUnknown"
          class="space-y-1.5 pt-1 border-t border-border"
        >
          <div class="flex items-center justify-between gap-2">
            <span class="font-medium text-ink">
              <template v-if="(result.rowErrors ?? []).length > 0">
                {{ t('tools.dataImport.rowErrorsTitle', { count: (result.rowErrors ?? []).length }) }}
              </template>
              <template v-else>
                {{ t('tools.common.exceptionDetails') }}
              </template>
            </span>
            <button
              type="button"
              data-testid="data-import-copy-errors-btn"
              class="btn btn-xs"
              @click="copyErrorDetails"
            >
              <Copy class="w-3 h-3" />
              {{ t('tools.common.copyErrorDetails') }}
            </button>
          </div>

          <div
            v-if="(result.rowErrors ?? []).length > 0"
            class="max-h-48 overflow-auto rounded border border-border bg-canvas"
          >
            <table data-testid="data-import-row-errors-table" class="w-full border-collapse text-[11px]">
              <thead class="sticky top-0 bg-subtle text-ink-secondary">
                <tr>
                  <th class="px-2 py-1 text-left border-b border-border whitespace-nowrap">{{ t('tools.dataImport.rowErrHeaderRow') }}</th>
                  <th class="px-2 py-1 text-left border-b border-border whitespace-nowrap">{{ t('tools.dataImport.rowErrHeaderLine') }}</th>
                  <th class="px-2 py-1 text-left border-b border-border whitespace-nowrap">{{ t('tools.dataImport.rowErrHeaderStatus') }}</th>
                  <th class="px-2 py-1 text-left border-b border-border">{{ t('tools.dataImport.rowErrHeaderMessage') }}</th>
                </tr>
              </thead>
              <tbody>
                <tr
                  v-for="(item, idx) in result.rowErrors ?? []"
                  :key="`${item.rowNumber}-${item.line}-${idx}`"
                  class="border-b border-border/50 last:border-b-0"
                >
                  <td class="px-2 py-1 font-mono-tabular font-semibold text-danger whitespace-nowrap">
                    #{{ item.rowNumber }}
                  </td>
                  <td class="px-2 py-1 font-mono-tabular text-ink-secondary whitespace-nowrap">
                    {{ t('tools.dataImport.lineNumberCell', { line: item.line }) }}
                  </td>
                  <td class="px-2 py-1 font-mono-tabular whitespace-nowrap">
                    <span class="px-1.5 py-0.5 rounded bg-subtle text-ink-secondary">{{ item.outcome }}</span>
                    <span class="ml-1 text-danger">{{ item.errorCode }}</span>
                  </td>
                  <td class="px-2 py-1 text-ink break-all">{{ item.message }}</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </div>
    </div>

    <template #footer>
      <div class="flex items-center justify-between gap-2 w-full">
        <span class="text-[11px] text-ink-muted">
          {{ t('tools.dataImport.footerHint') }}
        </span>
        <div class="flex items-center gap-2 shrink-0">
          <button
            ref="cancelBtnRef"
            type="button"
            data-testid="data-import-close-btn"
            :data-modal-initial-focus="isProduction ? '' : undefined"
            class="btn"
            :disabled="isRunning"
            @click="handleClose"
          >
            {{ result ? t('tools.common.close') : t('tools.common.cancel') }}
          </button>
          <button
            type="button"
            data-testid="data-import-submit-btn"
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
