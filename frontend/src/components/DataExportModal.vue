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
import { useConnectionsStore } from '@/stores/connections'
import { useTransferStore } from '@/stores/transfer'
import { useUiStore } from '@/stores/ui'
import { envColorHex, formatBytes, formatDuration } from '@/utils/format'
import { runWithSSHChallenges } from '@/utils/sshChallenge'
import BaseModal from './BaseModal.vue'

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

const preview = ref<ExportDataPreview | null>(null)
const previewLoading = ref(false)
const previewError = ref<AppError | null>(null)
const invalidatedNotice = ref('')
const pickingPath = ref(false)

const activeTaskId = ref('')
const result = ref<TransferResult | null>(null)
const runError = ref<AppError | null>(null)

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
      return { label: '导出完成', cls: 'bg-success-soft text-success', icon: CheckCircle2 }
    case TransferStatus.TransferStatusCanceled:
      return { label: '已取消', cls: 'bg-warning-soft text-warning', icon: AlertTriangle }
    default:
      return { label: '导出失败', cls: 'bg-danger-soft text-danger', icon: XCircle }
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
    uiStore.notify('warning', '选择导出路径失败', appErr.message)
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
  invalidatedNotice.value = ''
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
      invalidatedNotice.value = '连接配置或连接状态已变化，旧导出预览已失效，请重新预览确认后再执行。'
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
    invalidatedNotice.value = ''
    result.value = null
    runError.value = null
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
      invalidatedNotice.value = '连接配置或连接状态已变化，旧导出预览已失效，请重新预览确认后再执行。'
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
  invalidatedNotice.value = ''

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
        '数据导出完成',
        `${curReq.table} · ${(outcome.value.rowsExported ?? 0).toLocaleString()} 行`,
      )
    } else if (outcome.value.status === TransferStatus.TransferStatusCanceled) {
      uiStore.notify('info', '数据导出已取消', '未替换目标文件，临时文件已清理')
    }
    return
  }

  const err: AppError = outcome.error ?? {
    code: ErrorCode.ErrStatementCanceled,
    message: outcome.canceled ? '已取消导出' : '导出任务已中止',
    retrySafe: false,
  }
  transferStore.failTask(taskId, err)
  if (activeTaskId.value !== taskId) return
  if (err.code === ErrorCode.ErrPlanInvalidated) {
    invalidatedNotice.value = err.message || '连接配置或目标表在预览后已变化，请重新预览确认后再导出。'
    preview.value = null
  } else {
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
        <span class="font-semibold text-sm text-ink truncate">导出数据 (CSV / JSON)</span>
      </div>
    </template>

    <div v-if="req" class="p-5 space-y-4 overflow-y-auto text-xs">
      <!-- Target Table Summary -->
      <div class="rounded-lg border border-border bg-subtle px-3 py-2 flex flex-wrap items-center justify-between gap-2">
        <div class="min-w-0">
          <span class="text-ink-muted">导出源表：</span>
          <span class="font-medium text-ink">{{ conn?.name || req.connectionId }}</span>
          <span class="font-mono-tabular text-ink-secondary"> · {{ targetSummary }}</span>
        </div>
        <span class="text-[11px] text-ink-muted">单连接一致性读快照流式导出</span>
      </div>

      <!-- Precision & Snapshot Notice -->
      <div
        v-if="dialect === EngineType.EngineOracle"
        data-testid="data-export-oracle-notice"
        class="rounded-lg border border-border bg-subtle px-3 py-2 flex items-start gap-2 text-ink-secondary leading-relaxed"
      >
        <Info class="w-4 h-4 shrink-0 mt-0.5 text-accent" />
        <span>
          Oracle 流式导出采用 <code class="font-mono-tabular">SET TRANSACTION READ ONLY</code> 一致性读快照，完整保留 38 位 <code class="font-mono-tabular">NUMBER</code> 与日期时间文本，不消耗序列值。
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
          重新预览
        </button>
      </div>

      <!-- Format Selector -->
      <div class="space-y-1.5">
        <span class="font-medium text-ink block">导出格式</span>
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
            <div class="text-[11px] opacity-80">RFC 4180 表格文本 (.csv)</div>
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
            <div class="text-[11px] opacity-80">流式对象数组 (.json)</div>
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
            <div class="text-[11px] opacity-80">每行一条 JSON (.ndjson)</div>
          </button>
        </div>
      </div>

      <!-- Format-Specific Options -->
      <div class="rounded-lg border border-border bg-canvas p-3 space-y-2.5">
        <template v-if="format === DataFileFormat.DataFormatCSV">
          <div class="grid grid-cols-1 sm:grid-cols-3 gap-3">
            <label class="space-y-1 text-ink-secondary">
              <span class="block text-[11px] font-medium text-ink">分隔符</span>
              <select
                v-model="delimiter"
                data-testid="data-export-csv-delimiter"
                class="input-field input-field-sm w-full font-mono-tabular"
                :disabled="isRunning"
              >
                <option value=",">逗号 (,)</option>
                <option value=";">分号 (;)</option>
                <option :value="'\t'">制表符 (Tab)</option>
              </select>
            </label>

            <label class="space-y-1 text-ink-secondary">
              <span class="block text-[11px] font-medium text-ink">NULL 表示值</span>
              <input
                v-model="nullToken"
                data-testid="data-export-csv-null-token"
                type="text"
                class="input-field input-field-sm w-full font-mono-tabular"
                placeholder="默认为空，可填 \N 或 NULL"
                :disabled="isRunning"
              />
            </label>

            <label class="space-y-1 text-ink-secondary">
              <span class="block text-[11px] font-medium text-ink">换行符</span>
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
              <span>首行输出列名 (Header)</span>
            </label>
            <label class="inline-flex items-center gap-1.5 cursor-pointer select-none text-ink">
              <input
                v-model="includeBom"
                data-testid="data-export-csv-bom"
                type="checkbox"
                :disabled="isRunning"
              />
              <span>写入 UTF-8 BOM (方便 Excel 识别中文)</span>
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
              <span>格式化缩进输出 (Pretty JSON)</span>
            </label>
            <span class="text-[11px] text-ink-muted">大整数与高精度小数无损输出，不经过 float64</span>
          </div>
        </template>

        <template v-else>
          <div class="flex flex-wrap items-center justify-between gap-3">
            <span class="text-ink-secondary">每行输出一个独立 JSON 对象，适合大表流式处理与再次导入。</span>
            <label class="inline-flex items-center gap-1.5 text-ink-secondary shrink-0">
              <span class="text-[11px]">换行符:</span>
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
        <span>正在检查目标表列元数据与一致性快照边界...</span>
      </div>

      <div
        v-else-if="previewError"
        data-testid="data-export-preview-error"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 flex items-start justify-between gap-2"
      >
        <div class="flex items-start gap-2 min-w-0">
          <AlertOctagon class="w-4 h-4 shrink-0 mt-0.5" />
          <div class="min-w-0">
            <div class="font-semibold">导出预检失败 ({{ previewError.code }})</div>
            <div class="mt-0.5 break-all">{{ previewError.message }}</div>
          </div>
        </div>
        <button type="button" class="btn btn-xs shrink-0" @click="loadPreview(true)">重试</button>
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
            当前表存在暂不支持导出的特性，已阻断导出：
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
              选择导出列 (已选 <span class="font-mono-tabular text-accent-text">{{ selectedColumns.length }}</span> / {{ availableColumns.length }})
            </span>
            <div class="flex items-center gap-1.5">
              <button
                type="button"
                data-testid="data-export-cols-select-all"
                class="btn btn-ghost btn-xs"
                :disabled="isRunning"
                @click="selectAllColumns"
              >
                全选
              </button>
              <button
                type="button"
                data-testid="data-export-cols-clear"
                class="btn btn-ghost btn-xs"
                :disabled="isRunning"
                @click="clearAllColumns"
              >
                清空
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
              未检测到可导出的列
            </span>
          </div>
          <div v-if="availableColumns.length > 0 && selectedColumns.length === 0" class="text-danger text-[11px]">
            请至少勾选一列再开始导出。
          </div>
        </div>
      </template>

      <!-- Target File Path -->
      <div class="space-y-1.5">
        <label class="font-medium text-ink block">导出文件路径 ({{ formatLabel }})</label>
        <div class="flex items-center gap-2">
          <input
            v-model="filePath"
            data-testid="data-export-file-path-input"
            type="text"
            class="input-field input-field-sm flex-1 font-mono-tabular"
            :placeholder="`请选择或输入目标 .${formatExtension} 文件绝对路径...`"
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
            选择保存路径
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
              正在流式导出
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
            {{ activeTask.cancelRequested ? '正在取消...' : '取消' }}
          </button>
        </div>
        <div class="w-full h-1.5 rounded-full bg-subtle overflow-hidden">
          <div class="h-full w-2/3 bg-accent animate-pulse rounded-full" />
        </div>
        <div class="flex flex-wrap items-center gap-4 text-[11px] font-mono-tabular text-ink-secondary">
          <span data-testid="data-export-progress-rows">
            已处理行: {{ (activeTask.progress.rowsProcessed ?? 0).toLocaleString() }}
          </span>
          <span data-testid="data-export-progress-bytes">
            已写入: {{ formatBytes(activeTask.progress.bytesProcessed) }}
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
          导出失败 ({{ runError.code }})
        </div>
        <p class="m-0 break-all">{{ runError.message }}</p>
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
            耗时 {{ formatDuration(result.durationMs) }}
          </span>
        </div>
        <div class="font-mono-tabular text-[11px] text-ink-secondary break-all">
          文件：{{ result.filePath }}
        </div>
        <div class="flex flex-wrap items-center gap-4 font-mono-tabular text-[11px] text-ink">
          <span>导出行数: {{ (result.rowsExported ?? 0).toLocaleString() }}</span>
          <span>文件大小: {{ formatBytes(result.bytesWritten) }}</span>
        </div>
      </div>
    </div>

    <template #footer>
      <div class="flex items-center justify-between gap-2 w-full">
        <span class="text-[11px] text-ink-muted">
          先写目标目录唯一临时文件，全部落盘并 Sync 后原子替换原文件
        </span>
        <div class="flex items-center gap-2 shrink-0">
          <button
            type="button"
            data-testid="data-export-close-btn"
            class="btn"
            :disabled="isRunning"
            @click="handleClose"
          >
            {{ result ? '关闭' : '取消' }}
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
            {{ isRunning ? '导出中...' : '开始导出' }}
          </button>
        </div>
      </div>
    </template>
  </BaseModal>
</template>
