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
import { useI18n } from '@/i18n'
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
const { t } = useI18n()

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
  if (isReadOnly.value) return t('wb.common.readOnlyDataImportDisabled')
  if (props.tab.droppedNotice) return props.tab.droppedNotice
  if (isTabStale.value) {
    return props.tab.staleConnectionNotice || t('wb.browse.staleImportTitle')
  }
  return t('wb.browse.importStreamTitle')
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
  if (isSubmitting.value) return t('wb.browse.lockSubmitting')
  if (unknownCtx.value) return t('wb.browse.lockUnknown')
  if (postCommitRefreshError.value) return t('wb.browse.lockPostCommitRefresh')
  if (isTabStale.value) {
    return props.tab.droppedNotice || props.tab.staleConnectionNotice || t('wb.browse.lockStale')
  }
  if (props.tab.loading) return t('wb.browse.lockLoading')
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
      label: t('wb.browse.deleteRow'),
      disabled: true,
      title: writeCaps.value.canMutateExisting
        ? t('wb.browse.selectRowFirst')
        : writeCaps.value.mutateLockedReason || writeCaps.value.lockedReason || t('wb.browse.deleteUnsupported'),
    }
  }
  if (sel.kind === 'insert') {
    return {
      label: t('wb.browse.removeNewRow'),
      disabled: !writeCaps.value.canInsert,
      title: writeCaps.value.canInsert ? t('wb.browse.removeNewRowTitle') : writeCaps.value.lockedReason,
    }
  }
  return {
    label: sel.isDeleted ? t('wb.browse.undoDelete') : t('wb.browse.deleteRow'),
    disabled: !sel.canMutate,
    title: sel.canMutate
      ? sel.isDeleted
        ? t('wb.browse.undoDeleteTitle')
        : t('wb.browse.markDeleteTitle')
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
    title: t('wb.browse.discardAllTitle'),
    message: t('wb.browse.discardAllMsg', {
      title: props.tab.title,
      inserts: changeCounts.value.insertCount,
      updates: changeCounts.value.updateCount,
      deletes: changeCounts.value.deleteCount,
    }),
    tone: 'warning',
    confirmLabel: t('wb.browse.discardDraftsBtn'),
    cancelLabel: t('wb.common.keep'),
  })
  if (!ok) return
  gridEdit.discardDrafts(props.tab.id)
}

async function discardAndRefreshFromConflict() {
  if (isSubmitting.value || unknownCtx.value) return
  await wsStore.refreshBrowseTab(props.tab.id, {
    reloadDetail: true,
    actionLabel: t('wb.changePlan.discardAndReloadAction'),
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
    title: t('wb.changePlan.resolveUnknownTitle'),
    message: wasConnChanged
      ? t('wb.changePlan.resolveUnknownChangedMsg', { target: ctx.targetSummary })
      : t('wb.browse.resolveUnknownSameTargetMsg'),
    tone: 'warning',
    confirmLabel: t('wb.changePlan.resolveUnknownConfirmLabel'),
    cancelLabel: t('wb.changePlan.resolveUnknownCancelLabel'),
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
    uiStore.notify('warning', t('wb.changePlan.resolveUnknownStateChanged'))
    return
  }
  const needsReload = !latestCtx.refreshedOnSameTarget
  gridEdit.resolveCommitUnknown(capturedTabId)
  if (needsReload && !wsStore.isBrowseTabStale(latestTab)) {
    wsStore.markBrowseTabStale(capturedTabId, t('wb.changePlan.resolveUnknownReloadNotice'), {
      key: 'wb.changePlan.resolveUnknownReloadNotice',
    })
  }
}

async function reloadAfterPostCommitFailure() {
  await wsStore.refreshBrowseTab(props.tab.id, { force: true, reloadDetail: true, postCommit: true })
}

async function reloadStaleTable() {
  await wsStore.refreshBrowseTab(props.tab.id, { reloadDetail: true, actionLabel: t('wb.common.reloadTableData') })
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
    t('wb.common.queryObjectTitle', { name: props.tab.table }),
    { titleI18n: { key: 'wb.common.queryObjectTitle', params: { name: props.tab.table } } },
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
        :title="t('wb.browse.liveBrowseTitle')"
      >
        <Table2 class="w-3.5 h-3.5" />
        {{ t('wb.browse.liveBrowseBadge') }}
      </span>

      <!-- Write Action Group -->
      <div class="flex items-center gap-1.5 shrink-0">
        <button
          type="button"
          data-testid="browse-add-row-btn"
          data-preserve-cell-editor="true"
          class="btn"
          :disabled="!writeCaps.canInsert"
          :title="writeCaps.canInsert ? t('wb.browse.addRowTitle') : writeCaps.lockedReason"
          @click="addDraftRow"
        >
          <Plus class="w-3.5 h-3.5" />
          {{ t('wb.browse.addRow') }}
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
                ? t('wb.browse.restrictedFilterPlaceholder')
                : t('wb.browse.filterPlaceholder')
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
          {{ t('wb.browse.filterBtn') }}
        </button>
        <button
          v-if="tab.filterInput || tab.appliedFilterWhere"
          type="button"
          data-testid="browse-filter-clear-btn"
          class="btn btn-ghost"
          :disabled="tab.loading || isSubmitting || Boolean(unknownCtx)"
          @click="wsStore.clearBrowseFilter(tab.id)"
        >
          {{ t('wb.browse.clearBtn') }}
        </button>
      </div>

      <div class="flex items-center gap-1.5 ml-auto">
        <button
          type="button"
          data-testid="browse-refresh-btn"
          class="btn"
          :disabled="tab.loading || isSubmitting || Boolean(unknownCtx)"
          :title="t('wb.browse.refreshPageTitle')"
          @click="wsStore.refreshBrowseTab(tab.id)"
        >
          <RefreshCw class="w-3.5 h-3.5" :class="tab.loading ? 'animate-spin' : ''" />
          {{ t('wb.common.refresh') }}
        </button>

        <button
          v-if="settings.gridEditSurface === 'drawer'"
          type="button"
          data-testid="browse-toggle-drawer-btn"
          class="btn"
          :class="isDrawerOpen ? 'btn-active' : ''"
          :title="isDrawerOpen ? t('wb.browse.collapseDrawerTitle') : t('wb.browse.expandDrawerTitle')"
          @click="gridEdit.toggleDrawer(tab.id)"
        >
          <PanelRight class="w-3.5 h-3.5" />
          {{ t('wb.browse.editorPanel') }}
        </button>

        <button
          type="button"
          class="btn"
          :class="tab.showExecutedSql ? 'btn-active' : ''"
          :title="t('wb.browse.toggleSqlTitle')"
          @click="wsStore.toggleBrowseExecutedSql(tab.id)"
        >
          <Code2 class="w-3.5 h-3.5" />
          SQL
        </button>

        <button
          type="button"
          data-testid="browse-export-data-btn"
          class="btn"
          :title="t('wb.browse.exportCurrentTableTitle')"
          @click="openDataExport"
        >
          <Download class="w-3.5 h-3.5" />
          {{ t('wb.common.exportCsvJson') }}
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
          {{ t('wb.common.importCsvJson') }}
        </button>

        <button
          v-if="!isViewBrowse"
          type="button"
          data-testid="browse-design-table-btn"
          class="btn"
          :title="isReadOnly ? t('wb.browse.roDesignTitle') : t('wb.browse.designCurrentTitle')"
          @click="openTableDesigner"
        >
          <Wrench class="w-3.5 h-3.5" />
          {{ t('wb.common.designTable') }}
        </button>

        <button type="button" class="btn" :title="t('wb.browse.ddlBtnTitle')" @click="openDdl">
          <FileCode2 class="w-3.5 h-3.5" />
          {{ t('wb.browse.ddlBtn') }}
        </button>

        <button type="button" class="btn" :title="t('wb.browse.newQueryBtnTitle')" @click="openNewQueryFromTable">
          <Database class="w-3.5 h-3.5" />
          {{ t('wb.common.newQuery') }}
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
        {{ t('wb.browse.stableOrder', { columns: (tab.response.orderColumns ?? []).join(', ') }) }}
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
              <div class="font-semibold text-[13px]">{{ t('wb.browse.unknownBannerTitle') }}</div>
              <p class="m-0 leading-relaxed">{{ unknownCtx.error.message }}</p>
              <p class="m-0 font-mono-tabular text-[11px] opacity-90">
                {{ t('wb.browse.unknownOriginalTarget', { target: unknownCtx.targetSummary }) }}
              </p>
              <p v-if="isUnknownConnChanged" class="m-0 font-semibold">
                {{
                  t('wb.browse.unknownConnChangedGuide', {
                    reason: unknownCtx.targetInvalidatedReason || t('wb.changePlan.unknownConnChangedDefault'),
                  })
                }}
              </p>
              <p v-else-if="unknownCtx.refreshedOnSameTarget" class="m-0 opacity-90">
                {{ t('wb.browse.unknownRefreshedNote') }}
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
              {{ t('wb.changePlan.refreshForVerifyBtn') }}
            </button>
            <button
              type="button"
              data-testid="browse-ack-unknown-btn"
              class="btn btn-danger btn-sm"
              :disabled="tab.loading"
              @click="confirmResolveUnknown"
            >
              {{ isUnknownConnChanged ? t('wb.changePlan.ackUnknownChangedBtn') : t('wb.changePlan.ackUnknownBtn') }}
            </button>
          </div>
        </div>

        <div class="rounded-md border border-danger/35 bg-canvas/90 text-ink px-2.5 py-2 space-y-1">
          <div class="text-[11px] font-medium text-ink-secondary">
            {{
              t('wb.browse.unknownFrozenSummary', {
                deletes: unknownCtx.deleteCount,
                updates: unknownCtx.updateCount,
                inserts: unknownCtx.insertCount,
              })
            }}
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
            {{ t('wb.browse.postCommitRefreshFailed', { message: postCommitRefreshError.message }) }}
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
          {{ t('wb.common.reloadTableData') }}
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
          <span>{{ tab.staleConnectionNotice || t('wb.browse.staleBannerDefault') }}</span>
        </div>
        <button
          type="button"
          data-testid="browse-stale-reload-btn"
          class="btn btn-sm shrink-0"
          :disabled="tab.loading"
          @click="reloadStaleTable"
        >
          <RefreshCw class="w-3.5 h-3.5" :class="tab.loading ? 'animate-spin' : ''" />
          {{ t('wb.common.reloadTableData') }}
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
            {{
              t('wb.browse.conflictBanner', {
                rowKey: draft.conflictRowKey,
                message: draft.conflictMessage || t('wb.browse.conflictDefaultMsg'),
              })
            }}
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
            {{ t('wb.browse.locateConflictBtn') }}
          </button>
          <button
            type="button"
            class="btn btn-xs"
            @click="discardAndRefreshFromConflict"
          >
            {{ t('wb.browse.discardAndRefreshBtn') }}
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
          <span>{{ t('wb.browse.detailErrorBanner', { error: tab.tableDetailError }) }}</span>
        </div>
        <button
          type="button"
          class="btn btn-xs shrink-0"
          :disabled="tab.loading"
          @click="wsStore.refreshBrowseTab(tab.id, { reloadDetail: true })"
        >
          {{ t('wb.browse.retryRefreshBtn') }}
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
          <span>{{ t('wb.browse.droppedNoticeLocked', { notice: tab.droppedNotice }) }}</span>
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
            {{ t('wb.common.reloadTableData') }}
          </button>
          <button
            type="button"
            data-testid="browse-dropped-close-btn"
            class="btn btn-xs"
            @click="wsStore.closeTab(tab.id, { confirmDirty: true })"
          >
            <X class="w-3 h-3" />
            {{ t('wb.common.closeTab') }}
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
            {{ t('wb.browse.pageRowCount', { count: rows.length }) }}<template v-if="tab.response.totalKnown">{{ t('wb.browse.totalRowCount', { total: tab.response.totalRows }) }}</template>
            · {{ formatDuration(tab.response.durationMs) }}
          </span>
        </template>
      </PaginationBar>

      <div class="flex items-center gap-2 text-xs text-ink-muted">
        <span
          v-if="tab.response && !tab.response.stableOrderUsed"
          data-testid="browse-unstable-order-badge"
          class="inline-flex items-center px-2 py-0.5 rounded-full text-[11px] bg-warning-soft text-warning"
          :title="t('wb.browse.unstableOrderTitle')"
        >
          {{ t('wb.browse.unstableOrderBadge') }}
        </span>
        <div
          v-if="editabilitySummary"
          data-testid="browse-editability-summary"
          class="flex items-center gap-1.5 text-xs text-ink-muted"
          :title="writeCaps.lockedReason || writeCaps.mutateLockedReason || (tab.response?.editability.reasons ?? []).join(t('wb.common.reasonSep'))"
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
          {{
            t('wb.browse.pendingDraftSummary', {
              inserts: changeCounts.insertCount,
              updates: changeCounts.updateCount,
              deletes: changeCounts.deleteCount,
            })
          }}
        </span>
        <span class="text-ink-muted">{{ t('wb.browse.draftLocalHint') }}</span>
        <span
          v-if="dialect === EngineType.EngineOracle"
          data-testid="oracle-empty-string-hint"
          class="text-[11px] text-ink-secondary"
        >
          {{ t('wb.browse.oracleEmptyStringHint') }}
        </span>
      </div>

      <div class="flex items-center gap-1.5">
        <button
          type="button"
          data-testid="browse-undo-btn"
          class="btn btn-sm"
          :disabled="draftActionsLocked || !gridEdit.canUndo(tab.id)"
          :title="t('wb.browse.undoTitle')"
          @click="gridEdit.undo(tab.id)"
        >
          <Undo2 class="w-3.5 h-3.5" />
          {{ t('wb.browse.undo') }}
        </button>
        <button
          type="button"
          data-testid="browse-redo-btn"
          class="btn btn-sm"
          :disabled="draftActionsLocked || !gridEdit.canRedo(tab.id)"
          :title="t('wb.browse.redoTitle')"
          @click="gridEdit.redo(tab.id)"
        >
          <Redo2 class="w-3.5 h-3.5" />
          {{ t('wb.browse.redo') }}
        </button>
        <button
          type="button"
          data-testid="browse-discard-drafts-btn"
          class="btn btn-sm"
          :disabled="draftActionsLocked"
          @click="discardAllDrafts"
        >
          {{ t('wb.browse.discard') }}
        </button>
        <button
          type="button"
          data-testid="browse-preview-commit-btn"
          data-preserve-cell-editor="true"
          class="btn btn-primary btn-sm"
          :disabled="draftActionsLocked || isSavingConn"
          :title="isSavingConn ? t('wb.browse.savingConnPreviewDisabled') : t('wb.browse.previewCommitTitle')"
          @click="openChangePlan"
        >
          <Send class="w-3.5 h-3.5" />
          {{ t('wb.browse.previewCommitBtn') }}
        </button>
      </div>
    </div>
  </div>
</template>
