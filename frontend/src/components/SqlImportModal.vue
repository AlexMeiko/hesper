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
import { useConnectionsStore } from '@/stores/connections'
import { useSchemaStore } from '@/stores/schema'
import { useTransferStore } from '@/stores/transfer'
import { useUiStore } from '@/stores/ui'
import { copyToClipboard } from '@/utils/clipboard'
import { envColorHex, formatBytes, formatDuration } from '@/utils/format'
import { runWithSSHChallenges } from '@/utils/sshChallenge'
import BaseModal from './BaseModal.vue'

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

const cancelBtnRef = ref<HTMLButtonElement | null>(null)
const filePath = ref('')
const preview = ref<ImportSQLPreview | null>(null)
const previewLoading = ref(false)
const previewError = ref<AppError | null>(null)
const continueOnError = ref(false)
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
      return { label: '导入完成', cls: 'bg-success-soft text-success', icon: CheckCircle2 }
    case TransferStatus.TransferStatusPartialFailed:
      return { label: '部分语句失败', cls: 'bg-warning-soft text-warning', icon: AlertTriangle }
    case TransferStatus.TransferStatusCanceled:
      return { label: '已取消', cls: 'bg-warning-soft text-warning', icon: AlertTriangle }
    case TransferStatus.TransferStatusOutcomeUnknown:
      return { label: '存在最终结果未知语句', cls: 'bg-danger text-white', icon: HelpCircle }
    default:
      return { label: '导入失败', cls: 'bg-danger-soft text-danger', icon: XCircle }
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
    previewError.value = null
    return
  }

  const seq = ++previewSeq
  previewingPath = path
  previewLoading.value = true
  previewError.value = null
  invalidatedNotice.value = ''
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
      invalidatedNotice.value = '连接配置或连接状态已变化，旧导入预览已失效，请重新预览确认后再执行。'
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
  invalidatedNotice.value = ''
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
        'SQL 文件导入完成',
        `执行成功语句数: ${outcome.value.executedSucceededStmts ?? 0}`,
      )
    } else if (outcome.value.status === TransferStatus.TransferStatusOutcomeUnknown) {
      uiStore.notify(
        'error',
        'SQL 导入存在最终结果未知语句',
        `第 #${outcome.value.unknownStmtIndex ?? 0} 条语句 (第 ${outcome.value.unknownStmtLine ?? 0} 行) 请先核对目标库现状`,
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
    invalidatedNotice.value = err.message || '连接配置或目标在预览后已变化，为防止误导入其他数据库已拦截，请重新预览。'
    preview.value = null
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
  if (!res) return
  const lines: string[] = []
  if (res.status === TransferStatus.TransferStatusOutcomeUnknown || res.requireInspectDdl) {
    lines.push(
      `[OUTCOME_UNKNOWN] 语句 #${res.unknownStmtIndex ?? 0} (第 ${res.unknownStmtLine ?? 0} 行) 写入已发送但未收到服务端明确结果，请先人工核对数据库状态`,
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
    preview.value = null
    previewError.value = null
    continueOnError.value = false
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
    previewError.value = null
    typedConfirm.value = ''
    outcomeUnknownAck.value = false
    invalidatedNotice.value = ''
    result.value = null
    runError.value = null
  }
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
        <span class="font-semibold text-sm text-ink truncate">导入 SQL 文件 (.sql)</span>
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
        data-testid="import-readonly-banner"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 flex items-start gap-2"
      >
        <ShieldAlert class="w-4 h-4 shrink-0 mt-0.5" />
        <div>
          <div class="font-semibold">只读连接已拦截 SQL 导入</div>
          <p class="m-0 mt-0.5">当前连接处于只读模式，禁止执行 SQL 文件导入操作。</p>
        </div>
      </div>

      <!-- Target Connection Strip -->
      <div class="rounded-lg border border-border bg-subtle px-3 py-2 flex flex-wrap items-center justify-between gap-2">
        <div class="min-w-0">
          <span class="text-ink-muted">目标连接：</span>
          <span class="font-medium text-ink">{{ conn?.name || req.connectionId }}</span>
          <span
            data-testid="import-starting-scope"
            class="font-mono-tabular text-ink-secondary"
          >
            · 起始库 {{ preview?.startingDb || req.database || conn?.name || 'main' }}
            <template v-if="preview?.startingSchema || req.schema">
              / Schema {{ preview?.startingSchema || req.schema }}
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
          执行作用域说明：脚本内的显式限定对象名将按原名直接执行，不做 Schema 重映射；脚本中的
          <code class="font-mono-tabular">USE</code> / <code class="font-mono-tabular">SET search_path</code>
          等语句也可能作用到其他数据库或 Schema。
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
          Oracle 流式导入说明：支持标准 Oracle SQL 与含独立 <code class="font-mono-tabular">/</code> 终结符的 PL/SQL 块 (触发器/过程/匿名块)；派发前直接拒绝 SQL*Plus 客户端指令 (<code class="font-mono-tabular">SET DEFINE</code> / <code class="font-mono-tabular">SPOOL</code> / <code class="font-mono-tabular">@script</code> / <code class="font-mono-tabular">&amp;var</code> 等)，并在活跃未提交事务内拒绝隐式提交 DDL；自由 SQL 编辑器仍保持受限只读查询。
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
          重新预览
        </button>
      </div>

      <!-- SQL File Picker -->
      <div class="space-y-1.5">
        <label class="font-medium text-ink block">选择本地 .sql 文件</label>
        <div class="flex items-center gap-2">
          <input
            v-model="filePath"
            data-testid="import-file-path-input"
            type="text"
            class="input-field input-field-sm flex-1 font-mono-tabular"
            placeholder="请选择本地 .sql 文件..."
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
            加载预览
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
            选择 .sql 文件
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
        <span>正在读取文件元数据与前段预览...</span>
      </div>

      <div
        v-else-if="previewError"
        data-testid="import-preview-error"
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

      <!-- File Metadata & Bounded Preview -->
      <template v-else-if="preview">
        <div class="rounded-lg border border-border bg-canvas p-3 space-y-2">
          <div class="flex flex-wrap items-center justify-between gap-2 text-[11px]">
            <span data-testid="import-file-path" class="font-mono-tabular text-ink break-all">
              {{ preview.filePath }}
            </span>
            <span data-testid="import-file-size" class="font-mono-tabular text-ink-secondary shrink-0">
              大小: {{ formatBytes(preview.fileSizeBytes) }}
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
              <span>文件前段有限预览 (绝不整文件载入内存)</span>
              <span v-if="preview.previewTruncated" class="text-warning">已截断显示</span>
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
            <span class="font-medium">遇错继续执行后续语句</span>
          </label>
          <p class="m-0 text-[11px] text-ink-muted leading-relaxed">
            仅在报错前后均确认处于显式事务外、连接健康且服务端返回明确 SQL 拒绝错误时生效；显式事务内出错、不支持语句或传输中断均立即中止。
          </p>
        </div>

        <!-- Production Environment Missing ConfirmTarget Fail-Closed Banner -->
        <div
          v-if="isProduction && !preview.confirmTarget && !isReadOnly"
          data-testid="import-prod-missing-confirm-banner"
          class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 flex items-start gap-2"
        >
          <ShieldAlert class="w-4 h-4 shrink-0 mt-0.5" />
          <span>生产环境预览未返回确认目标名，已安全拦截导入操作，请重新预览或核对连接配置。</span>
        </div>

        <!-- Production Environment Confirm Target Gate -->
        <div
          v-if="isProduction && preview.confirmTarget && !isReadOnly"
          data-testid="import-prod-confirm-box"
          class="rounded-lg border border-danger bg-danger-soft/50 p-3 space-y-2"
        >
          <div class="font-semibold text-danger flex items-center gap-1.5">
            <ShieldAlert class="w-4 h-4 shrink-0" />
            生产环境二次确认
          </div>
          <p class="m-0 text-ink leading-relaxed">
            当前连接标记为生产环境 (红标)。请准确输入起始目标名称
            <code class="px-1.5 py-0.5 rounded bg-surface border border-border font-mono-tabular text-danger font-semibold">
              {{ preview.confirmTarget }}
            </code>
            以解锁导入操作：
          </p>
          <input
            v-model="typedConfirm"
            data-testid="import-prod-confirm-input"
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
        data-testid="import-progress-panel"
        class="rounded-lg border border-accent bg-accent-soft/40 p-3 space-y-2"
      >
        <div class="flex items-center justify-between gap-2">
          <div class="flex items-center gap-2 font-medium text-ink">
            <Loader2 class="w-4 h-4 animate-spin text-accent shrink-0" />
            <span>
              正在流式导入 (第 {{ activeTask.progress.currentLine ?? 0 }} 行)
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
          <span>已执行语句数: {{ activeTask.progress.executedStmts ?? 0 }}</span>
          <span data-testid="import-progress-succeeded-stmts">
            执行成功语句数: {{ activeTask.progress.executedSucceededStmts ?? 0 }}
          </span>
          <span>失败语句数: {{ activeTask.progress.failedStmts ?? 0 }}</span>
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
        data-testid="import-result-panel"
        class="rounded-lg border border-border bg-surface p-3.5 space-y-2.5"
      >
        <div class="flex items-center justify-between gap-2">
          <span class="inline-flex items-center gap-1.5 px-2 py-0.5 rounded-full text-[11px] font-semibold" :class="resultBadge.cls">
            <component :is="resultBadge.icon" class="w-3.5 h-3.5" />
            {{ resultBadge.label }}
          </span>
          <span class="text-[11px] font-mono-tabular text-ink-muted">
            耗时 {{ formatDuration(result.durationMs) }}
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
            第 #{{ result.unknownStmtIndex ?? 0 }} 条语句 (第 {{ result.unknownStmtLine ?? 0 }} 行) 最终结果未知
          </div>
          <p class="m-0 leading-relaxed">
            语句字节已发送到数据库，但在收到服务端明确回执前连接中断或被强制打断。请先人工核对目标数据库对象与数据现状，切勿直接重复导入。
          </p>
          <label class="inline-flex items-center gap-1.5 pt-1 cursor-pointer select-none font-medium text-danger">
            <input
              v-model="outcomeUnknownAck"
              data-testid="import-outcome-unknown-ack"
              type="checkbox"
              :disabled="isRunning"
            />
            <span>我已人工核对目标数据库现状，知晓重复导入风险</span>
          </label>
        </div>

        <!-- Honest Transaction Rollback Notices -->
        <div
          v-if="result.txRolledBackOnError"
          data-testid="import-tx-rolled-back-notice"
          class="rounded-lg border border-border bg-subtle text-ink px-3 py-2 flex items-center gap-2"
        >
          <RotateCcw class="w-3.5 h-3.5 shrink-0 text-accent" />
          <span>检测到显式事务内出错，事务性改动已回滚 (非事务引擎表写入不受 ROLLBACK 撤销)。</span>
        </div>

        <div
          v-if="result.uncommittedTxRolledBack"
          data-testid="import-uncommitted-tx-rolled-back-notice"
          class="rounded-lg border border-warning bg-warning-soft text-warning px-3 py-2 flex items-center gap-2"
        >
          <RotateCcw class="w-3.5 h-3.5 shrink-0" />
          <span>脚本结束时检测到未提交的活跃事务，已自动执行回滚 (事务性改动已回滚，未自动提交)。</span>
        </div>

        <!-- Statement Counters (strictly 执行成功语句数, NEVER 已提交数) -->
        <div class="flex flex-wrap items-center gap-4 font-mono-tabular text-[11px] text-ink">
          <span>已执行语句数: {{ result.executedStmts ?? 0 }}</span>
          <span data-testid="import-result-succeeded-stmts" class="font-semibold text-success">
            执行成功语句数: {{ result.executedSucceededStmts ?? 0 }}
          </span>
          <span :class="(result.failedStmts ?? 0) > 0 ? 'font-semibold text-danger' : 'text-ink-secondary'">
            失败语句数: {{ result.failedStmts ?? 0 }}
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
                错误明细 (显示前 {{ (result.errors ?? []).length }} 条)
              </template>
              <template v-else>
                异常详情
              </template>
            </span>
            <button
              type="button"
              data-testid="import-copy-errors-btn"
              class="btn btn-xs"
              @click="copyErrorDetails"
            >
              <Copy class="w-3 h-3" />
              复制错误明细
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
                  #{{ item.index }} · 第 {{ item.line }} 行 · {{ item.errorCode }}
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
          流式按句执行，支持点击「取消导入」即时打断阻塞或慢语句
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
            {{ result ? '关闭' : '取消' }}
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
            {{ isRunning ? '导入中...' : '开始导入' }}
          </button>
        </div>
      </div>
    </template>
  </BaseModal>
</template>
