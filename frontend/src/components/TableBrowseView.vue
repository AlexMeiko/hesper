<script setup lang="ts">
import { computed, nextTick, ref, watch } from 'vue'
import {
  AlertOctagon,
  AlertTriangle,
  Code2,
  Database,
  Download,
  FileCode2,
  FileUp,
  Filter,
  Info,
  MapPin,
  PanelRight,
  Plus,
  Redo2,
  RefreshCw,
  Send,
  ShieldCheck,
  Table2,
  Trash2,
  Undo2,
  Wrench,
  X,
} from 'lucide-vue-next'
import { EngineType, RowIdentityKind } from '@/api/types'
import { useConnectionsStore } from '@/stores/connections'
import { useGridEditStore } from '@/stores/gridEdit'
import { useSettingsStore } from '@/stores/settings'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore, type BrowseTab } from '@/stores/workspace'
import { formatDuration } from '@/utils/format'
import { findFirstWritableColIndex, getTableWriteCapabilities } from '@/utils/gridEdit'
import { buildQuickSelectSQL, formatEditabilitySummary } from '@/utils/tableMeta'
import DataGrid, { type GridCopyNotice, type GridEditAdapter, type GridSelectedRow } from './DataGrid.vue'
import PaginationBar from './PaginationBar.vue'
import SessionBanner from './SessionBanner.vue'

const props = withDefaults(
  defineProps<{
    tab: BrowseTab
    active?: boolean
  }>(),
  {
    active: true,
  },
)

const connStore = useConnectionsStore()
const wsStore = useWorkspaceStore()
const uiStore = useUiStore()
const gridEdit = useGridEditStore()
const settings = useSettingsStore()

const gridRef = ref<InstanceType<typeof DataGrid> | null>(null)
const selectedRow = ref<GridSelectedRow | null>(null)
const isDrawerOpen = computed(() => gridEdit.isDrawerOpen(props.tab.id))

const conn = computed(() => connStore.getConnection(props.tab.connectionId))
const activeConn = computed(() => connStore.getActive(props.tab.connectionId))
const isReadOnly = computed(() => Boolean(conn.value?.readOnly))
const isViewBrowse = computed(() => props.tab.objectKind === 'view' || props.tab.objectKind === 'mview')
const isRestrictedReadOnly = computed(() => Boolean(activeConn.value?.capabilities.restrictedReadOnlyQuery))
const dialect = computed<EngineType>(
  () => activeConn.value?.detectedType ?? conn.value?.driver ?? EngineType.EngineMySQL,
)
const columns = computed(() => props.tab.response?.columns ?? [])
const rows = computed(() => props.tab.response?.rows ?? [])
const rowOffset = computed(() => (props.tab.page - 1) * props.tab.pageSize)

const draft = computed(() => gridEdit.getDraft(props.tab.id))
const changeCounts = computed(() => gridEdit.getChangeCounts(props.tab.id))
const isSubmitting = computed(() => gridEdit.isSubmitting(props.tab.id))
const unknownCtx = computed(() => draft.value?.commitUnknown ?? null)
const postCommitRefreshError = computed(() => draft.value?.postCommitRefreshError ?? null)
const isTabStale = computed(() => wsStore.isBrowseTabStale(props.tab))
const isDataImportDisabled = computed(
  () => isReadOnly.value || Boolean(props.tab.droppedNotice) || isTabStale.value,
)
const dataImportDisabledTitle = computed(() => {
  if (isReadOnly.value) return '当前连接处于只读模式，已禁用 CSV/JSON 数据导入'
  if (props.tab.droppedNotice) return props.tab.droppedNotice
  if (isTabStale.value) {
    return props.tab.staleConnectionNotice || '连接配置或目标表状态已变化，请先重新读取表数据后再导入'
  }
  return '从本地 CSV / JSON / NDJSON 文件流式导入数据到当前表'
})
const isSavingConn = computed(() => connStore.isSavingConnection(props.tab.connectionId))

const isUnknownConnChanged = computed(() => {
  if (!unknownCtx.value) return false
  return (
    Boolean(unknownCtx.value.targetInvalidatedReason) ||
    Boolean(props.tab.droppedNotice) ||
    connStore.getConnectionEpoch(props.tab.connectionId) !== unknownCtx.value.connEpoch
  )
})

const extraLockReason = computed(() => {
  if (isSubmitting.value) return '当前批次正在提交中，暂不可编辑'
  if (unknownCtx.value) return '上一批提交结果未知，请先在顶部横幅核对并显式结束该批草稿'
  if (postCommitRefreshError.value) return '上一批变更已提交但刷新失败，请先点击重新读取表数据'
  if (isTabStale.value) {
    return props.tab.droppedNotice || props.tab.staleConnectionNotice || '连接状态已变化，请重新读取表数据后再编辑'
  }
  if (props.tab.loading) return '正在加载最新表数据，暂不可编辑'
  return ''
})

const writeCaps = computed(() =>
  getTableWriteCapabilities(
    props.tab.response?.editability,
    props.tab.tableDetail,
    Boolean(conn.value?.readOnly),
    props.tab.tableDetailError,
    extraLockReason.value,
  ),
)

const editAdapter = computed<GridEditAdapter>(() => ({
  tabId: props.tab.id,
  editability: props.tab.response?.editability,
  tableDetail: props.tab.tableDetail,
  caps: writeCaps.value,
}))

const editabilitySummary = computed(() =>
  formatEditabilitySummary(props.tab.response?.editability, Boolean(conn.value?.readOnly)),
)

const deleteButtonState = computed(() => {
  const sel = selectedRow.value
  if (!sel) {
    return {
      label: '删除行',
      disabled: true,
      title: writeCaps.value.canMutateExisting
        ? '请先点击选中一行'
        : writeCaps.value.mutateLockedReason || writeCaps.value.lockedReason || '当前表不支持删除行',
    }
  }
  if (sel.kind === 'insert') {
    return {
      label: '移除新增行',
      disabled: !writeCaps.value.canInsert,
      title: writeCaps.value.canInsert ? '移除当前选中的未提交新增草稿行' : writeCaps.value.lockedReason,
    }
  }
  return {
    label: sel.isDeleted ? '取消删除' : '删除行',
    disabled: !sel.canMutate,
    title: sel.canMutate
      ? sel.isDeleted
        ? '取消该行的待删除标记'
        : '将当前选中行标记为待删除 (提交前不会真正删除数据库行)'
      : sel.mutateReason || writeCaps.value.mutateLockedReason || writeCaps.value.lockedReason,
  }
})

const draftActionsLocked = computed(
  () =>
    props.tab.loading ||
    isSubmitting.value ||
    Boolean(unknownCtx.value) ||
    Boolean(postCommitRefreshError.value) ||
    isTabStale.value,
)

// Automatically scroll to conflict row when a conflict is recorded (e.g. after returning from ChangePlanModal)
watch(
  () => draft.value?.conflictRowKey ?? '',
  async (rowKey) => {
    if (!rowKey || !props.active) return
    await nextTick()
    await gridRef.value?.scrollToRowKey(rowKey)
  },
)

async function addDraftRow() {
  if (!writeCaps.value.canInsert) return
  if (gridEdit.activeEditor?.tabId === props.tab.id && gridEdit.activeEditor.touched) {
    gridEdit.commitActiveEditor(props.tab.id)
  }
  const rowKey = gridEdit.addInsertRow(props.tab.id)
  if (!rowKey) return
  const firstCol = findFirstWritableColIndex(columns.value, writeCaps.value)
  await nextTick()
  await gridRef.value?.focusAndEditCell(rowKey, firstCol >= 0 ? firstCol : 0)
}

function toggleDeleteSelectedRow() {
  const sel = selectedRow.value
  if (!sel || deleteButtonState.value.disabled) return
  if (sel.kind === 'insert') {
    gridEdit.removeInsertRow(props.tab.id, sel.rowKey)
  } else {
    gridEdit.toggleDeleteExistingRow(props.tab.id, sel.existingIdx, sel.rowKey)
  }
}

function openChangePlan() {
  if (draftActionsLocked.value || isSavingConn.value || connStore.isPendingTeardown(props.tab.connectionId)) return
  if (gridEdit.activeEditor?.tabId === props.tab.id) {
    gridEdit.commitActiveEditor(props.tab.id)
  }
  if (!gridEdit.hasChanges(props.tab.id)) return
  uiStore.openChangePlanModal(props.tab.id)
}

async function discardAllDrafts() {
  if (draftActionsLocked.value || !gridEdit.hasChanges(props.tab.id)) return
  const ok = await uiStore.requestConfirm({
    title: '放弃全部未提交草稿',
    message: `确认放弃表「${props.tab.title}」的本地未提交草稿 (新增 ${changeCounts.value.insertCount} · 修改 ${changeCounts.value.updateCount} · 删除 ${changeCounts.value.deleteCount}) 吗？`,
    tone: 'warning',
    confirmLabel: '放弃草稿',
    cancelLabel: '保留',
  })
  if (!ok) return
  gridEdit.discardDrafts(props.tab.id)
}

async function discardAndRefreshFromConflict() {
  if (isSubmitting.value || unknownCtx.value) return
  await wsStore.refreshBrowseTab(props.tab.id, {
    reloadDetail: true,
    actionLabel: '放弃未提交草稿并重新读取表数据',
  })
}

async function locateConflictRow() {
  const key = draft.value?.conflictRowKey
  if (!key) return
  await gridRef.value?.scrollToRowKey(key)
}

async function refreshUnknownForVerify() {
  await wsStore.refreshBrowseForUnknownVerify(props.tab.id)
}

async function confirmResolveUnknown() {
  const ctx = unknownCtx.value
  if (!ctx || props.tab.loading) return
  const capturedTabId = props.tab.id
  const capturedConnId = props.tab.connectionId
  const capturedCtx = ctx
  const capturedConnEpoch = connStore.getConnectionEpoch(capturedConnId)
  const wasConnChanged =
    Boolean(ctx.targetInvalidatedReason) ||
    Boolean(props.tab.droppedNotice) ||
    capturedConnEpoch !== ctx.connEpoch
  const ok = await uiStore.requestConfirm({
    title: '确认已核对并结束未知批次',
    message: wasConnChanged
      ? `请确认你已在原目标 (${ctx.targetSummary}) 核实该批变更的实际结果。确认后将清除冻结摘要、旧草稿与旧计划并解除锁定。`
      : `请确认你已对照数据库回读结果核实该批变更 (注意新增行可能不在当前页、已改行可能不再满足当前筛选)。确认后将清除冻结摘要、旧草稿与旧计划并解除锁定。`,
    tone: 'warning',
    confirmLabel: '确认已核对，结束这批草稿',
    cancelLabel: '继续核对',
  })
  if (!ok) return
  const latestTab = wsStore.findBrowseTab(capturedTabId)
  const latestCtx = gridEdit.getDraft(capturedTabId)?.commitUnknown
  const latestConnEpoch = latestTab ? connStore.getConnectionEpoch(latestTab.connectionId) : -1
  const latestConnChanged =
    !latestTab ||
    !latestCtx ||
    Boolean(latestCtx.targetInvalidatedReason) ||
    Boolean(latestTab.droppedNotice) ||
    latestConnEpoch !== latestCtx.connEpoch
  if (
    !latestTab ||
    !latestCtx ||
    latestCtx !== capturedCtx ||
    latestConnEpoch !== capturedConnEpoch ||
    latestConnChanged !== wasConnChanged
  ) {
    uiStore.notify('warning', '核对期间目标状态已变化，请按最新提示重新确认')
    return
  }
  const needsReload = !latestCtx.refreshedOnSameTarget
  gridEdit.resolveCommitUnknown(capturedTabId)
  if (needsReload && !wsStore.isBrowseTabStale(latestTab)) {
    wsStore.markBrowseTabStale(capturedTabId, '未知批次已结束，当前页仍为提交前旧视图，请重新读取表数据后再编辑')
  }
}

async function reloadAfterPostCommitFailure() {
  await wsStore.refreshBrowseTab(props.tab.id, { force: true, reloadDetail: true, postCommit: true })
}

async function reloadStaleTable() {
  await wsStore.refreshBrowseTab(props.tab.id, { reloadDetail: true, actionLabel: '重新读取表数据' })
}

function openDdl() {
  uiStore.openTableDdl({
    connectionId: props.tab.connectionId,
    database: props.tab.database,
    schema: props.tab.schema,
    table: props.tab.table,
  })
}

function openTableDesigner() {
  void wsStore.openTableDesigner(props.tab.connectionId, props.tab.database, props.tab.schema, props.tab.table)
}

function openNewQueryFromTable() {
  void wsStore.openSchemaQuery(
    props.tab.connectionId,
    props.tab.database,
    props.tab.schema,
    buildQuickSelectSQL(props.tab.schema, props.tab.table, dialect.value),
    `查询 ${props.tab.table}`,
  )
}

function openDataExport() {
  uiStore.openDataExportModal({
    connectionId: props.tab.connectionId,
    database: props.tab.database,
    schema: props.tab.schema,
    table: props.tab.table,
  })
}

function openDataImport() {
  if (isDataImportDisabled.value) return
  uiStore.openDataImportModal({
    connectionId: props.tab.connectionId,
    database: props.tab.database,
    schema: props.tab.schema,
    table: props.tab.table,
  })
}

function onGridCopied(notice: GridCopyNotice) {
  uiStore.notify(notice.kind, notice.message, notice.detail, notice.detail ? 5500 : 3800)
}
</script>

<template>
  <div class="flex flex-col flex-1 min-h-0 overflow-hidden">
    <!-- Top Live-Browse Toolbar -->
    <div class="px-3 py-2 border-b border-border bg-surface flex flex-wrap items-center gap-2 shrink-0">
      <span
        class="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-xs font-medium bg-success-soft text-success shrink-0"
        title="双击表打开实时表浏览：按稳定键排序实时查库，与编辑器一次性快照严格分离"
      >
        <Table2 class="w-3.5 h-3.5" />
        实时浏览
      </span>

      <!-- Write Action Group -->
      <div class="flex items-center gap-1.5 shrink-0">
        <button
          type="button"
          data-testid="browse-add-row-btn"
          data-preserve-cell-editor="true"
          class="btn"
          :disabled="!writeCaps.canInsert"
          :title="writeCaps.canInsert ? '新增一条未提交草稿行' : writeCaps.lockedReason"
          @click="addDraftRow"
        >
          <Plus class="w-3.5 h-3.5" />
          新增行
        </button>

        <button
          type="button"
          data-testid="browse-delete-row-btn"
          class="btn"
          :disabled="deleteButtonState.disabled"
          :title="deleteButtonState.title"
          @click="toggleDeleteSelectedRow"
        >
          <Trash2 class="w-3.5 h-3.5" />
          {{ deleteButtonState.label }}
        </button>
      </div>

      <!-- Quick WHERE Filter (split input vs applied filter) -->
      <div class="flex items-center gap-1.5 flex-1 min-w-[200px] max-w-md">
        <div class="relative flex-1">
          <Filter class="w-3.5 h-3.5 absolute left-2.5 top-1/2 -translate-y-1/2 pointer-events-none text-ink-faint" />
          <input
            :value="tab.filterInput"
            data-testid="browse-filter-input"
            type="text"
            class="input-field input-field-sm w-full pl-8 font-mono-tabular"
            :placeholder="
              isRestrictedReadOnly
                ? '受限 WHERE 过滤，例如 &quot;STATE&quot; = \'OPEN\' AND &quot;TOTAL&quot; >= 100 (按 Enter 应用)'
                : 'WHERE 过滤条件，例如 id > 10 (按 Enter 应用)'
            "
            :disabled="isSubmitting || Boolean(unknownCtx)"
            @input="wsStore.setBrowseFilterInput(tab.id, ($event.target as HTMLInputElement).value)"
            @keydown.enter="wsStore.applyBrowseFilter(tab.id)"
          />
        </div>
        <button
          type="button"
          data-testid="browse-filter-apply-btn"
          class="btn"
          :disabled="tab.loading || isSubmitting || Boolean(unknownCtx)"
          @click="wsStore.applyBrowseFilter(tab.id)"
        >
          筛选
        </button>
        <button
          v-if="tab.filterInput || tab.appliedFilterWhere"
          type="button"
          data-testid="browse-filter-clear-btn"
          class="btn btn-ghost"
          :disabled="tab.loading || isSubmitting || Boolean(unknownCtx)"
          @click="wsStore.clearBrowseFilter(tab.id)"
        >
          清除
        </button>
      </div>

      <div class="flex items-center gap-1.5 ml-auto">
        <button
          type="button"
          data-testid="browse-refresh-btn"
          class="btn"
          :disabled="tab.loading || isSubmitting || Boolean(unknownCtx)"
          title="刷新当前页 (F5)"
          @click="wsStore.refreshBrowseTab(tab.id)"
        >
          <RefreshCw class="w-3.5 h-3.5" :class="tab.loading ? 'animate-spin' : ''" />
          刷新
        </button>

        <button
          v-if="settings.gridEditSurface === 'drawer'"
          type="button"
          data-testid="browse-toggle-drawer-btn"
          class="btn"
          :class="isDrawerOpen ? 'btn-active' : ''"
          :title="isDrawerOpen ? '收起右侧编辑面板' : '展开右侧编辑面板 (双击单元格也可打开)'"
          @click="gridEdit.toggleDrawer(tab.id)"
        >
          <PanelRight class="w-3.5 h-3.5" />
          编辑面板
        </button>

        <button
          type="button"
          class="btn"
          :class="tab.showExecutedSql ? 'btn-active' : ''"
          title="展开/收起本次实时浏览执行的 SQL"
          @click="wsStore.toggleBrowseExecutedSql(tab.id)"
        >
          <Code2 class="w-3.5 h-3.5" />
          SQL
        </button>

        <button
          type="button"
          data-testid="browse-export-data-btn"
          class="btn"
          title="导出当前表数据为 CSV / JSON / NDJSON"
          @click="openDataExport"
        >
          <Download class="w-3.5 h-3.5" />
          导出 CSV/JSON
        </button>

        <button
          type="button"
          data-testid="browse-import-data-btn"
          class="btn"
          :disabled="isDataImportDisabled"
          :title="dataImportDisabledTitle"
          @click="openDataImport"
        >
          <FileUp class="w-3.5 h-3.5" />
          导入 CSV/JSON
        </button>

        <button
          v-if="!isViewBrowse"
          type="button"
          data-testid="browse-design-table-btn"
          class="btn"
          :title="isReadOnly ? '以只读检查模式打开表设计器 (可预览 SQL，已禁用应用变更)' : '打开透明表设计器修改当前表结构'"
          @click="openTableDesigner"
        >
          <Wrench class="w-3.5 h-3.5" />
          设计表
        </button>

        <button type="button" class="btn" title="查看列定义、索引与 DDL" @click="openDdl">
          <FileCode2 class="w-3.5 h-3.5" />
          结构 / DDL
        </button>

        <button type="button" class="btn" title="以此表为基础新建 SQL 查询标签" @click="openNewQueryFromTable">
          <Database class="w-3.5 h-3.5" />
          新建查询
        </button>
      </div>
    </div>

    <!-- Collapsible Executed SQL Preview -->
    <div
      v-if="tab.showExecutedSql && tab.response?.executedSql"
      class="px-3 py-1.5 border-b border-border bg-subtle text-ink-secondary flex items-center justify-between gap-2 text-xs font-mono-tabular shrink-0"
    >
      <span class="truncate select-text" :title="tab.response.executedSql">{{ tab.response.executedSql }}</span>
      <span v-if="tab.response.stableOrderUsed" class="shrink-0 text-xs text-ink-muted">
        稳定排序: {{ (tab.response.orderColumns ?? []).join(', ') }}
      </span>
    </div>

    <!-- Priority Banner 1: Commit Outcome Unknown (Pure DB grid below; frozen summary here; NO RETRY BUTTON) -->
    <div
      v-if="unknownCtx"
      data-testid="browse-commit-unknown-banner"
      class="px-3 pt-2 shrink-0"
    >
      <div class="rounded-lg border border-danger bg-danger-soft text-danger px-3.5 py-2.5 text-xs space-y-2">
        <div class="flex flex-wrap items-start justify-between gap-3">
          <div class="flex items-start gap-2 min-w-0">
            <AlertOctagon class="w-4 h-4 shrink-0 mt-0.5" />
            <div class="space-y-0.5 min-w-0">
              <div class="font-semibold text-[13px]">上一批提交结果未知，已锁定本页编辑与提交 (切勿重试)</div>
              <p class="m-0 leading-relaxed">{{ unknownCtx.error.message }}</p>
              <p class="m-0 font-mono-tabular text-[11px] opacity-90">
                原提交目标：{{ unknownCtx.targetSummary }}
              </p>
              <p v-if="isUnknownConnChanged" class="m-0 font-semibold">
                {{ unknownCtx.targetInvalidatedReason || '连接状态已变化，无法自动确认仍是原目标' }}。请前往上述原目标核实变更，确认后再手动结束这批草稿。
              </p>
              <p v-else-if="unknownCtx.refreshedOnSameTarget" class="m-0 opacity-90">
                已重新读取数据库原值供对照 (下方网格仅显示库内真实值，不叠加冻结草稿；注意新增行可能不在当前页，已改行可能不满足当前筛选)。
              </p>
            </div>
          </div>
          <div class="flex items-center gap-1.5 shrink-0">
            <button
              v-if="!isUnknownConnChanged"
              type="button"
              data-testid="browse-refresh-unknown-btn"
              class="btn btn-sm"
              :disabled="tab.loading || isSavingConn"
              @click="refreshUnknownForVerify"
            >
              <RefreshCw class="w-3.5 h-3.5" :class="tab.loading ? 'animate-spin' : ''" />
              刷新当前表以便核对
            </button>
            <button
              type="button"
              data-testid="browse-ack-unknown-btn"
              class="btn btn-danger btn-sm"
              :disabled="tab.loading"
              @click="confirmResolveUnknown"
            >
              {{ isUnknownConnChanged ? '我已在原目标核对，结束这批草稿' : '已核对，结束这批草稿' }}
            </button>
          </div>
        </div>

        <div class="rounded-md border border-danger/35 bg-canvas/90 text-ink px-2.5 py-2 space-y-1">
          <div class="text-[11px] font-medium text-ink-secondary">
            冻结变更摘要 (当时打算执行：删除 {{ unknownCtx.deleteCount }} 行 · 修改 {{ unknownCtx.updateCount }} 行 · 新增
            {{ unknownCtx.insertCount }} 行)：
          </div>
          <pre
            v-if="unknownCtx.stepsPreview.length > 0"
            data-testid="browse-unknown-frozen-summary"
            class="m-0 font-mono-tabular text-[11px] text-ink whitespace-pre-wrap break-all max-h-24 overflow-auto select-text"
          >{{ unknownCtx.stepsPreview.join('\n') }}</pre>
        </div>
      </div>
    </div>

    <!-- Priority Banner 2: Committed but Post-Commit Refresh Failed (NEVER restore drafts) -->
    <div
      v-else-if="postCommitRefreshError"
      data-testid="browse-post-commit-refresh-banner"
      class="px-3 pt-2 shrink-0"
    >
      <div class="flex items-center justify-between gap-3 rounded-lg border border-warning bg-warning-soft text-warning px-3 py-2 text-xs">
        <div class="flex items-center gap-2 min-w-0">
          <AlertTriangle class="w-4 h-4 shrink-0" />
          <span>
            已提交，刷新失败 ({{ postCommitRefreshError.message }})。该批变更已在数据库提交且草稿不再恢复，请重新读取表数据查看最新结果。
          </span>
        </div>
        <button
          type="button"
          data-testid="browse-post-commit-reload-btn"
          class="btn btn-sm shrink-0"
          :disabled="tab.loading"
          @click="reloadAfterPostCommitFailure"
        >
          <RefreshCw class="w-3.5 h-3.5" :class="tab.loading ? 'animate-spin' : ''" />
          重新读取表数据
        </button>
      </div>
    </div>

    <!-- Priority Banner 3: Stale Connection Notice (e.g. Connection config edited after loading this page) -->
    <div
      v-else-if="isTabStale && !tab.droppedNotice"
      data-testid="browse-stale-conn-banner"
      class="px-3 pt-2 shrink-0"
    >
      <div class="flex items-center justify-between gap-3 rounded-lg border border-warning bg-warning-soft text-warning px-3 py-2 text-xs">
        <div class="flex items-center gap-2 min-w-0">
          <AlertTriangle class="w-4 h-4 shrink-0" />
          <span>{{ tab.staleConnectionNotice || '连接状态已变化，当前浏览页数据与旧草稿已失效，请重新读取表数据后再编辑。' }}</span>
        </div>
        <button
          type="button"
          data-testid="browse-stale-reload-btn"
          class="btn btn-sm shrink-0"
          :disabled="tab.loading"
          @click="reloadStaleTable"
        >
          <RefreshCw class="w-3.5 h-3.5" :class="tab.loading ? 'animate-spin' : ''" />
          重新读取表数据
        </button>
      </div>
    </div>

    <!-- Priority Banner 4: Concurrency Conflict Banner (Drafts preserved) -->
    <div
      v-else-if="draft?.conflictRowKey"
      data-testid="browse-conflict-banner"
      class="px-3 pt-2 shrink-0"
    >
      <div class="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2 text-xs">
        <div class="flex items-center gap-2 min-w-0">
          <AlertTriangle class="w-4 h-4 shrink-0" />
          <span>
            并发冲突 ({{ draft.conflictRowKey }})：{{ draft.conflictMessage || '目标行已被其他会话修改或删除，全部本地草稿已保留。' }}
          </span>
        </div>
        <div class="flex items-center gap-1.5 shrink-0">
          <button
            type="button"
            data-testid="browse-locate-conflict-btn"
            class="btn btn-xs"
            @click="locateConflictRow"
          >
            <MapPin class="w-3 h-3" />
            定位冲突行
          </button>
          <button
            type="button"
            class="btn btn-xs"
            @click="discardAndRefreshFromConflict"
          >
            放弃草稿并刷新
          </button>
        </div>
      </div>
    </div>

    <!-- Priority Banner 5: Table Column Detail Load Error (Read-only browse, never inherit old permissions) -->
    <div
      v-if="tab.tableDetailError && !unknownCtx"
      data-testid="browse-detail-error-banner"
      class="px-3 pt-2 shrink-0"
    >
      <div class="flex items-center justify-between gap-3 rounded-lg border border-warning bg-warning-soft text-warning px-3 py-2 text-xs">
        <div class="flex items-center gap-2 min-w-0">
          <AlertTriangle class="w-4 h-4 shrink-0" />
          <span>表列元数据加载失败 ({{ tab.tableDetailError }})，当前页仅可只读浏览，不沿用旧列权限。</span>
        </div>
        <button
          type="button"
          class="btn btn-xs shrink-0"
          :disabled="tab.loading"
          @click="wsStore.refreshBrowseTab(tab.id, { reloadDetail: true })"
        >
          重试刷新
        </button>
      </div>
    </div>

    <!-- Dropped Database Notice Banner (Locks editing/preview/commit until a fresh post-drop reload succeeds) -->
    <div
      v-if="tab.droppedNotice"
      data-testid="browse-dropped-db-banner"
      class="px-3 pt-2 shrink-0"
    >
      <div class="flex items-center justify-between gap-3 rounded-lg border border-warning bg-warning-soft text-warning px-3 py-2 text-xs">
        <div class="flex items-center gap-2 min-w-0">
          <AlertTriangle class="w-4 h-4 shrink-0" />
          <span>{{ tab.droppedNotice }} 已锁定编辑与提交，需重新读取最新表数据后方可恢复写入。</span>
        </div>
        <div class="flex items-center gap-1.5 shrink-0">
          <button
            type="button"
            data-testid="browse-dropped-reload-btn"
            class="btn btn-xs"
            :disabled="tab.loading || isSubmitting || Boolean(unknownCtx)"
            @click="reloadStaleTable"
          >
            <RefreshCw class="w-3 h-3" :class="tab.loading ? 'animate-spin' : ''" />
            重新读取表数据
          </button>
          <button
            type="button"
            data-testid="browse-dropped-close-btn"
            class="btn btn-xs"
            @click="wsStore.closeTab(tab.id, { confirmDirty: true })"
          >
            <X class="w-3 h-3" />
            关闭标签
          </button>
        </div>
      </div>
    </div>

    <!-- General Browse Error Banner -->
    <div v-if="tab.error" class="p-2.5 shrink-0">
      <SessionBanner :error="tab.error" />
    </div>

    <!-- Pagination & Editability Info Strip -->
    <div class="px-3 py-1.5 border-b border-border bg-canvas text-ink-secondary flex flex-wrap items-center justify-between gap-2 text-xs shrink-0">
      <PaginationBar
        :page="tab.page"
        :page-size="tab.pageSize"
        :has-more="Boolean(tab.response?.hasMore)"
        :loading="tab.loading || isSubmitting || Boolean(unknownCtx)"
        @update:page="(p) => wsStore.setBrowsePage(tab.id, p)"
        @update:page-size="(s) => wsStore.setBrowsePageSize(tab.id, s)"
      >
        <template #summary>
          <span v-if="tab.response" class="font-mono-tabular text-xs ml-1 text-ink-muted">
            本页 {{ rows.length }} 行
            <template v-if="tab.response.totalKnown"> · 共 {{ tab.response.totalRows }} 行</template>
            · {{ formatDuration(tab.response.durationMs) }}
          </span>
        </template>
      </PaginationBar>

      <div class="flex items-center gap-2 text-xs text-ink-muted">
        <span
          v-if="tab.response && !tab.response.stableOrderUsed"
          data-testid="browse-unstable-order-badge"
          class="inline-flex items-center px-2 py-0.5 rounded-full text-[11px] bg-warning-soft text-warning"
          title="当前表无主键或非空唯一键，实时翻页可能受并发改动影响"
        >
          无稳定键排序
        </span>
        <div
          v-if="editabilitySummary"
          data-testid="browse-editability-summary"
          class="flex items-center gap-1.5 text-xs text-ink-muted"
          :title="writeCaps.lockedReason || writeCaps.mutateLockedReason || (tab.response?.editability.reasons ?? []).join('；')"
        >
          <ShieldCheck
            v-if="writeCaps.canMutateExisting"
            class="w-3.5 h-3.5 text-success"
          />
          <Info v-else class="w-3.5 h-3.5 text-warning" />
          <span>{{ editabilitySummary }}</span>
        </div>
      </div>
    </div>

    <!-- Main Virtualized Data Grid -->
    <DataGrid
      ref="gridRef"
      :columns="columns"
      :rows="rows"
      :row-number-offset="rowOffset"
      :sortable="true"
      :sort-column="tab.sortColumn"
      :sort-dir="tab.sortDir"
      :table-target="{ schema: tab.schema, table: tab.table }"
      :dialect="dialect"
      :allow-insert-copy="!isRestrictedReadOnly"
      :loading="tab.loading"
      :active="active"
      :edit-adapter="editAdapter"
      @sort="(col) => wsStore.toggleBrowseSort(tab.id, col)"
      @inspect="(p) => uiStore.inspectCell(p.column, p.cell, p.rowIndex)"
      @copied="onGridCopied"
      @selection-change="(sel) => (selectedRow = sel)"
    />

    <!-- Pending Uncommitted Draft Action Bar (hidden during unknown verification where top banner takes over) -->
    <div
      v-if="changeCounts.total > 0 && !unknownCtx"
      data-testid="browse-draft-bar"
      class="shrink-0 px-3 py-2 border-t border-warning/50 bg-warning-soft/75 flex flex-wrap items-center justify-between gap-2 text-xs"
    >
      <div class="flex flex-wrap items-center gap-2 text-ink">
        <span class="font-semibold text-warning">
          待提交草稿：新增 {{ changeCounts.insertCount }} · 修改 {{ changeCounts.updateCount }} · 删除
          {{ changeCounts.deleteCount }}
        </span>
        <span class="text-ink-muted">变更仅存于本地，提交前不会写入数据库</span>
        <span
          v-if="dialect === EngineType.EngineOracle"
          data-testid="oracle-empty-string-hint"
          class="text-[11px] text-ink-secondary"
        >
          Oracle 提示：VARCHAR2 / CHAR 中空字符串 "" 在服务端等价于 NULL；为防静默转 NULL，请显式设为 NULL (空串文本会在预览时拦截)
        </span>
      </div>

      <div class="flex items-center gap-1.5">
        <button
          type="button"
          data-testid="browse-undo-btn"
          class="btn btn-sm"
          :disabled="draftActionsLocked || !gridEdit.canUndo(tab.id)"
          title="撤销上一步草稿修改 (Ctrl+Z)"
          @click="gridEdit.undo(tab.id)"
        >
          <Undo2 class="w-3.5 h-3.5" />
          撤销
        </button>
        <button
          type="button"
          data-testid="browse-redo-btn"
          class="btn btn-sm"
          :disabled="draftActionsLocked || !gridEdit.canRedo(tab.id)"
          title="重做草稿修改 (Ctrl+Shift+Z)"
          @click="gridEdit.redo(tab.id)"
        >
          <Redo2 class="w-3.5 h-3.5" />
          重做
        </button>
        <button
          type="button"
          data-testid="browse-discard-drafts-btn"
          class="btn btn-sm"
          :disabled="draftActionsLocked"
          @click="discardAllDrafts"
        >
          放弃
        </button>
        <button
          type="button"
          data-testid="browse-preview-commit-btn"
          data-preserve-cell-editor="true"
          class="btn btn-primary btn-sm"
          :disabled="draftActionsLocked || isSavingConn"
          :title="isSavingConn ? '连接配置正在保存中，暂不可预览或提交' : '预览同源事务 SQL 并确认提交 (Ctrl+S)'"
          @click="openChangePlan"
        >
          <Send class="w-3.5 h-3.5" />
          预览并提交 (Ctrl+S)
        </button>
      </div>
    </div>
  </div>
</template>
