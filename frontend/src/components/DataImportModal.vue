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

const preview = ref<ImportDataPreview | null>(null)
const previewedKey = ref<ImportPreviewParseKey | null>(null)
const previewLoading = ref(false)
const previewError = ref<AppError | null>(null)
const typedConfirm = ref('')
const outcomeUnknownAck = ref(false)
const invalidatedNotice = ref('')
const pickingFile = ref(false)

const activeTaskId = ref('')
const result = ref<TransferResult | null>(null)
const runError = ref<AppError | null>(null)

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
      badge: col.generatedKind === 'virtual' ? 'VIRTUAL 生成列' : 'STORED 生成列',
      reason: col.readOnlyReason || '生成列不可直接写入',
    }
  }
  if (col.identityKind === 'always') {
    return {
      blocked: true,
      badge: 'GENERATED ALWAYS',
      reason: col.readOnlyReason || 'GENERATED ALWAYS 身份列不可直接写入',
    }
  }
  if (col.insertable === false) {
    return {
      blocked: true,
      badge: '只读列',
      reason: col.readOnlyReason || '该列不可写入',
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
    errors.push('请至少映射一个未跳过的目标列后再开始导入。')
    return errors
  }

  const hasMetadata = targetColumns.value.length > 0
  const usedTargets = new Set<string>()
  for (const m of active) {
    const target = hasMetadata ? m.targetColumn : m.targetColumn.trim()
    if (target === '') {
      errors.push(`源列「${m.sourceColumn}」尚未选择目标列 (可选择目标列或勾选跳过)。`)
      continue
    }
    const colMeta = targetColumnMap.value.get(target)
    if (colMeta) {
      const guard = getColumnGuard(colMeta)
      if (guard.blocked) {
        errors.push(`目标列「${target}」为 ${guard.badge}，不可导入写入，请更换映射或跳过该源列。`)
      }
    }
    const dupKey = hasMetadata ? target : target.toLowerCase()
    if (usedTargets.has(dupKey)) {
      errors.push(`目标列「${target}」被多个源列重复映射，请调整映射关系。`)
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
  if (effectiveDelimiter.value === ';') return '分号 (;)'
  if (effectiveDelimiter.value === '\t') return '制表符 (Tab)'
  return '逗号 (,)'
})

const resultBadge = computed(() => {
  switch (result.value?.status) {
    case TransferStatus.TransferStatusSucceeded:
      return { label: '导入完成', cls: 'bg-success-soft text-success', icon: CheckCircle2 }
    case TransferStatus.TransferStatusPartialFailed:
      return { label: '部分行失败', cls: 'bg-warning-soft text-warning', icon: AlertTriangle }
    case TransferStatus.TransferStatusCanceled:
      return { label: '已取消', cls: 'bg-warning-soft text-warning', icon: AlertTriangle }
    case TransferStatus.TransferStatusOutcomeUnknown:
      return { label: '存在最终结果未知写入', cls: 'bg-danger text-white', icon: HelpCircle }
    default:
      return { label: '导入失败', cls: 'bg-danger-soft text-danger', icon: XCircle }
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
      invalidatedNotice.value = ''
      typedConfirm.value = ''
      outcomeUnknownAck.value = false
      await loadPreview()
    }
  } catch (err) {
    const appErr = parseAppError(err)
    uiStore.notify('warning', '选择导入文件失败', appErr.message)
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
  invalidatedNotice.value = ''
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
      invalidatedNotice.value = '连接配置或连接状态已变化，旧导入预览已失效，请重新预览确认后再执行。'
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
        `表「${table}」已完成数据导入，当前页数据已过期，请重新读取表数据后再编辑。`,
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
  invalidatedNotice.value = ''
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
      const fastLabel = outcome.value.usedFastCopy ? ' · pgx.CopyFrom 高速通道' : ''
      uiStore.notify(
        'success',
        '数据导入完成',
        `${curReq.table} · 已导入 ${(outcome.value.rowsImported ?? 0).toLocaleString()} 行${fastLabel}`,
      )
    } else if (outcome.value.status === TransferStatus.TransferStatusPartialFailed) {
      uiStore.notify(
        'warning',
        '数据导入部分失败',
        `已导入 ${(outcome.value.rowsImported ?? 0).toLocaleString()} 行 · 失败 ${(outcome.value.failedRows ?? 0).toLocaleString()} 行`,
        5500,
      )
    } else if (outcome.value.status === TransferStatus.TransferStatusOutcomeUnknown) {
      uiStore.notify(
        'error',
        '数据导入存在最终结果未知写入',
        '写入请求已发出但未收到服务端明确回执，请先核对目标表数据现状',
        6500,
      )
    }
    return
  }

  const err: AppError = outcome.error ?? {
    code: ErrorCode.ErrStatementCanceled,
    message: outcome.canceled ? '已取消导入' : '导入任务已中止',
    retrySafe: false,
  }
  transferStore.failTask(taskId, err)
  if (activeTaskId.value !== taskId) return
  if (err.code === ErrorCode.ErrPlanInvalidated) {
    invalidatedNotice.value = err.message || '连接配置、目标表或文件在预览后已变化，为防止误导入已拦截，请重新预览。'
    preview.value = null
    previewedKey.value = null
  } else {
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
    lines.push(
      '[OUTCOME_UNKNOWN] 写入数据已发送到数据库，但在收到服务端明确回执前连接中断或被打断，请先人工核对目标表数据现状',
    )
  }
  for (const item of res?.rowErrors ?? []) {
    lines.push(
      `Row #${item.rowNumber} (Line ${item.line}) [${item.outcome}] ${item.errorCode}: ${item.message}`,
    )
  }
  const text = lines.join('\n')
  if (!text) return
  if (await copyToClipboard(text)) {
    uiStore.notify('success', '已复制错误明细')
  } else {
    uiStore.notify('warning', '复制失败', '当前环境不支持剪贴板写入')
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
    invalidatedNotice.value = ''
    activeTaskId.value = ''
    result.value = null
    runError.value = null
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
    invalidatedNotice.value = ''
    result.value = null
    runError.value = null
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
      invalidatedNotice.value = '连接配置或连接状态已变化，旧导入预览已失效，请重新预览确认后再执行。'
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
        <span class="font-semibold text-sm text-ink truncate">导入数据 (CSV / JSON)</span>
        <span
          v-if="isProduction"
          class="px-1.5 py-0.5 rounded text-[11px] font-semibold bg-danger-soft text-danger shrink-0"
        >
          生产环境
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
          <div class="font-semibold">只读连接已拦截数据导入</div>
          <p class="m-0 mt-0.5">当前连接处于只读模式，禁止执行 CSV/JSON 数据导入操作。</p>
        </div>
      </div>

      <!-- Target Table Strip -->
      <div class="rounded-lg border border-border bg-subtle px-3 py-2 flex flex-wrap items-center justify-between gap-2">
        <div class="min-w-0">
          <span class="text-ink-muted">目标表：</span>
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
          PostgreSQL 将启用 pgx.CopyFrom 高速通道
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
          Oracle 数据导入在事务内先取得 <code class="font-mono-tabular">LOCK TABLE ... IN ROW SHARE MODE NOWAIT</code> 锁并采用顺序 <code class="font-mono-tabular">:1</code>/<code class="font-mono-tabular">:2</code> 参数化写入 (高精度 <code class="font-mono-tabular">NUMBER</code> 无损绑定)；字符列空字符串在 Oracle 服务端等价于 <code class="font-mono-tabular">NULL</code>。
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
          重新预览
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
          写入请求最终结果未知，请先人工核对目标表数据现状
        </div>
        <p class="m-0 leading-relaxed">
          对当前目标表的上一次导入写入或提交请求已发送到数据库，但在收到服务端明确回执前连接中断或被强制打断。请先核对目标表真实行数与数据，切勿直接重复导入。
        </p>
        <p v-if="persistedOutcomeUnknown?.filePath" class="m-0 font-mono-tabular text-[11px] opacity-90 break-all">
          上次未知文件：{{ persistedOutcomeUnknown.filePath }}
        </p>
        <label class="inline-flex items-center gap-1.5 pt-1 cursor-pointer select-none font-medium text-danger">
          <input
            v-model="outcomeUnknownAck"
            data-testid="data-import-outcome-unknown-ack"
            type="checkbox"
            :disabled="isRunning"
          />
          <span>我已人工核对目标表数据现状，知晓重复导入风险</span>
        </label>
      </div>

      <!-- File Picker -->
      <div class="space-y-1.5">
        <label class="font-medium text-ink block">选择本地数据文件 (.csv / .json / .ndjson)</label>
        <div class="flex items-center gap-2">
          <input
            v-model="filePath"
            data-testid="data-import-file-path-input"
            type="text"
            class="input-field input-field-sm flex-1 font-mono-tabular"
            placeholder="请选择本地 CSV / JSON Array / NDJSON 文件..."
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
            加载预览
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
            选择文件
          </button>
        </div>
      </div>

      <!-- Parse Options (Format / Delimiter / Header / NULL) -->
      <div class="rounded-lg border border-border bg-canvas p-3 space-y-2.5">
        <div class="grid grid-cols-1 sm:grid-cols-3 gap-3">
          <label class="space-y-1 text-ink-secondary">
            <span class="block text-[11px] font-medium text-ink">文件格式</span>
            <select
              v-model="formatOverride"
              data-testid="data-import-format-select"
              class="input-field input-field-sm w-full"
              :disabled="isRunning"
            >
              <option value="">自动检测</option>
              <option :value="DataFileFormat.DataFormatCSV">CSV (.csv)</option>
              <option :value="DataFileFormat.DataFormatJSONArray">JSON Array (.json)</option>
              <option :value="DataFileFormat.DataFormatNDJSON">NDJSON (.ndjson)</option>
            </select>
          </label>

          <label v-if="showCsvOptions" class="space-y-1 text-ink-secondary">
            <span class="block text-[11px] font-medium text-ink">CSV 分隔符</span>
            <select
              v-model="delimiterOverride"
              data-testid="data-import-delimiter-select"
              class="input-field input-field-sm w-full font-mono-tabular"
              :disabled="isRunning"
            >
              <option value="">自动检测</option>
              <option value=",">逗号 (,)</option>
              <option value=";">分号 (;)</option>
              <option :value="'\t'">制表符 (Tab)</option>
            </select>
          </label>

          <label v-if="showCsvOptions" class="space-y-1 text-ink-secondary">
            <span class="block text-[11px] font-medium text-ink">NULL 识别标记</span>
            <input
              v-model="nullToken"
              data-testid="data-import-null-token"
              type="text"
              class="input-field input-field-sm w-full font-mono-tabular"
              placeholder="可选，如 \N 或 NULL"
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
            <span>首行包含列名 (Has Header)</span>
          </label>
          <label class="inline-flex items-center gap-1.5 cursor-pointer select-none text-ink">
            <input
              v-model="emptyStringAsNull"
              data-testid="data-import-empty-as-null"
              type="checkbox"
              :disabled="isRunning"
            />
            <span>将空字符串 "" 解析为 SQL NULL</span>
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
        <span>正在读取文件前段采样与目标表列映射 (绝不整文件载入内存)...</span>
      </div>

      <div
        v-else-if="previewError"
        data-testid="data-import-preview-error"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 flex items-start justify-between gap-2"
      >
        <div class="flex items-start gap-2 min-w-0">
          <AlertOctagon class="w-4 h-4 shrink-0 mt-0.5" />
          <div class="min-w-0">
            <div class="font-semibold">读取导入预览失败 ({{ previewError.code }})</div>
            <div class="mt-0.5 break-all">{{ previewError.message }}</div>
          </div>
        </div>
        <button type="button" class="btn btn-xs shrink-0" @click="loadPreview">重试</button>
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
              <span>前段数据采样预览 (最多 20 行 / 64 KiB，绝不整文件载入内存)</span>
              <span v-if="preview.previewTruncated" class="text-warning">仅展示前段采样</span>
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
                      未读取到样例数据行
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
            <span class="font-medium text-ink">列映射配置 (源列 → 目标表列)</span>
            <span v-if="targetColumns.length === 0" class="text-[11px] text-warning">
              离线预览未获取到目标表列元数据，可手动核对目标列名，正式导入时将按实表校验
            </span>
          </div>

          <!-- Blocked Generated / GENERATED ALWAYS Columns Legend -->
          <div
            v-if="blockedTargetColumns.length > 0"
            data-testid="data-import-blocked-cols-notice"
            class="rounded border border-border bg-subtle px-2.5 py-1.5 flex flex-wrap items-center gap-1.5 text-[11px] text-ink-secondary"
          >
            <span class="font-medium text-ink">已自动禁用不可写目标列：</span>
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
                  <th class="px-2.5 py-1.5 text-left border-b border-border">源列 (文件)</th>
                  <th class="px-2.5 py-1.5 text-left border-b border-border">目标表列 ({{ req.table }})</th>
                  <th class="px-2.5 py-1.5 text-center border-b border-border w-20">跳过</th>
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
                      <option value="">-- 请选择目标列 --</option>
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
                      placeholder="输入目标列名"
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
              <span class="font-medium">遇错跳过坏行继续导入 (非原子模式)</span>
            </label>

            <label class="inline-flex items-center gap-1.5 text-ink-secondary">
              <span>每批行数 (1-2000):</span>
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
              当前为<strong>单事务原子模式</strong>：任一行校验或约束失败即整体回滚，不会留下部分数据；PostgreSQL 下自动走 <code class="font-mono-tabular">pgx.CopyFrom</code> 协议级高速通道。
            </template>
            <template v-else>
              当前为<strong>非原子逐行继续模式</strong>：跳过约束/数据类型失败行并记录精确行号明细 (前 200 条)，其余成功行会保留提交；PostgreSQL 下自动切换为 Savepoint 行隔离参数化 INSERT (不走 CopyFrom)。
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
          <span>生产环境预览未返回确认目标名，已安全拦截导入操作，请重新预览或核对连接配置。</span>
        </div>

        <!-- Production Environment Confirm Target Gate -->
        <div
          v-if="isProduction && preview.confirmTarget && !isReadOnly"
          data-testid="data-import-prod-confirm-box"
          class="rounded-lg border border-danger bg-danger-soft/50 p-3 space-y-2"
        >
          <div class="font-semibold text-danger flex items-center gap-1.5">
            <ShieldAlert class="w-4 h-4 shrink-0" />
            生产环境二次确认
          </div>
          <p class="m-0 text-ink leading-relaxed">
            当前连接标记为生产环境 (红标)。请准确输入目标名称
            <code class="px-1.5 py-0.5 rounded bg-surface border border-border font-mono-tabular text-danger font-semibold">
              {{ preview.confirmTarget }}
            </code>
            以解锁数据导入：
          </p>
          <input
            v-model="typedConfirm"
            data-testid="data-import-prod-confirm-input"
            type="text"
            class="input-field input-field-sm w-full font-mono-tabular"
            :placeholder="`请输入 ${preview.confirmTarget}`"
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
              正在流式导入 {{ req.table }}
              <template v-if="activeTask.progress.currentLine"> (第 {{ activeTask.progress.currentLine }} 行)</template>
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
            {{ activeTask.cancelRequested ? '正在取消...' : '取消导入' }}
          </button>
        </div>

        <div v-if="progressPercent !== null" class="w-full h-1.5 rounded-full bg-subtle overflow-hidden">
          <div class="h-full bg-accent transition-all duration-150" :style="{ width: `${progressPercent}%` }" />
        </div>

        <div class="flex flex-wrap items-center gap-4 text-[11px] font-mono-tabular text-ink-secondary">
          <span>
            已读取: {{ formatBytes(activeTask.progress.bytesProcessed) }}
            <template v-if="activeTask.progress.totalBytes">
              / {{ formatBytes(activeTask.progress.totalBytes) }}
            </template>
          </span>
          <span data-testid="data-import-progress-rows">
            已处理行: {{ (activeTask.progress.rowsProcessed ?? 0).toLocaleString() }}
          </span>
          <span v-if="(activeTask.progress.failedRows ?? 0) > 0" class="text-danger">
            失败行: {{ (activeTask.progress.failedRows ?? 0).toLocaleString() }}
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
          导入失败 ({{ runError.code }})
        </div>
        <p class="m-0 break-all">{{ runError.message }}</p>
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
              pgx.CopyFrom 高速通道
            </span>
          </div>
          <span class="text-[11px] font-mono-tabular text-ink-muted">
            耗时 {{ formatDuration(result.durationMs) }}
          </span>
        </div>

        <!-- Rollback Notice -->
        <div
          v-if="result.txRolledBackOnError"
          data-testid="data-import-tx-rolled-back-notice"
          class="rounded-lg border border-border bg-subtle text-ink px-3 py-2 flex items-center gap-2"
        >
          <RotateCcw class="w-3.5 h-3.5 shrink-0 text-accent" />
          <span>单事务内遇到错误，已整体回滚本次导入 (目标表未写入任何行)。</span>
        </div>

        <!-- Row Counters -->
        <div class="flex flex-wrap items-center gap-4 font-mono-tabular text-[11px] text-ink">
          <span data-testid="data-import-result-imported-rows" class="font-semibold text-success">
            已导入行数: {{ (result.rowsImported ?? 0).toLocaleString() }}
          </span>
          <span
            data-testid="data-import-result-failed-rows"
            :class="(result.failedRows ?? 0) > 0 ? 'font-semibold text-danger' : 'text-ink-secondary'"
          >
            失败行数: {{ (result.failedRows ?? 0).toLocaleString() }}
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
                行级错误明细 (显示前 {{ (result.rowErrors ?? []).length }} 条)
              </template>
              <template v-else>
                异常详情
              </template>
            </span>
            <button
              type="button"
              data-testid="data-import-copy-errors-btn"
              class="btn btn-xs"
              @click="copyErrorDetails"
            >
              <Copy class="w-3 h-3" />
              复制错误明细
            </button>
          </div>

          <div
            v-if="(result.rowErrors ?? []).length > 0"
            class="max-h-48 overflow-auto rounded border border-border bg-canvas"
          >
            <table data-testid="data-import-row-errors-table" class="w-full border-collapse text-[11px]">
              <thead class="sticky top-0 bg-subtle text-ink-secondary">
                <tr>
                  <th class="px-2 py-1 text-left border-b border-border whitespace-nowrap">数据行</th>
                  <th class="px-2 py-1 text-left border-b border-border whitespace-nowrap">文件行号</th>
                  <th class="px-2 py-1 text-left border-b border-border whitespace-nowrap">状态 / 错误码</th>
                  <th class="px-2 py-1 text-left border-b border-border">错误信息</th>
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
                    第 {{ item.line }} 行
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
          流式解析并分批写入，支持点击「取消导入」即时中断任务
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
            {{ result ? '关闭' : '取消' }}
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
            {{ isRunning ? '导入中...' : '开始导入' }}
          </button>
        </div>
      </div>
    </template>
  </BaseModal>
</template>
