import { defineStore } from 'pinia'
import { computed, markRaw, reactive, ref } from 'vue'
import { api, parseAppError } from '@/api/client'
import {
  CleanupAction,
  EngineType,
  ErrorCode,
  SessionState,
  StepOutcome,
  type AppError,
  type BrowseTableResponse,
  type ExecuteSQLResponse,
  type ExplainResult,
  type MigrationReport,
  type QueryHistoryItem,
  type SessionStateEvent,
  type StatementResult,
  type TableDesignMode,
  type TableDetail,
  type TableIdentity,
  type TabSessionInfo,
} from '@/api/types'
import { runWithSSHChallenges } from '@/utils/sshChallenge'
import { buildQuickSelectSQL } from '@/utils/tableMeta'
import { useConnectionsStore } from './connections'
import { useGridEditStore } from './gridEdit'
import { useSchemaStore, type SchemaRefreshResult } from './schema'
import { useSettingsStore } from './settings'
import { useTransferStore } from './transfer'
import { useUiStore, type ConfirmBatchStatementItem, type ConfirmContextInfo } from './ui'

export interface BrowseTab {
  id: string
  kind: 'browse'
  title: string
  connectionId: string
  database: string
  schema: string
  table: string
  objectKind?: 'table' | 'view' | 'mview'
  page: number
  pageSize: number
  sortColumn: string
  sortDir: '' | 'asc' | 'desc'
  /** Live text inside the WHERE filter input (not yet applied until user submits). */
  filterInput: string
  /** Authoritative WHERE filter applied to the currently displayed rows. */
  appliedFilterWhere: string
  loading: boolean
  showExecutedSql: boolean
  response: BrowseTableResponse | null
  tableDetail: TableDetail | null
  tableDetailError: string
  loadedConnEpoch: number
  staleConnectionNotice: string
  error: AppError | null
  droppedNotice?: string
}

export interface OverviewTab {
  id: string
  kind: 'overview'
  title: string
  connectionId: string
  database: string
  /** Latest schema confirmed in a fresh schema list; empty until confirmed (gates object loading and cleanup). */
  schema: string
  /** The schema the user wanted to view (sidebar click, dropdown choice, or last confirmed schema); preserved across failed refreshes. */
  desiredSchema?: string
  activeSection: 'tables' | 'views' | 'sequences'
  searchQuery: string
}

export interface QueryStatementView extends StatementResult {
  snapshotExpired?: boolean
  expiredMessage?: string
  pagingLoading?: boolean
}

export type QueryTabPendingOp = '' | 'opening' | 'switching_db' | 'switching_schema' | 'reconnecting'

export interface QueryTab {
  id: string
  kind: 'query'
  title: string
  connectionId: string
  database: string
  schema: string
  /** Explicit user-requested schema preserved across failed initial open / reconnect until physically verified. */
  desiredSchema?: string
  /** True when the user explicitly scoped this query tab to a single schema (openSchemaQuery or switchQuerySchema); false preserves inherited multi-schema search_path. */
  schemaExplicit?: boolean
  /** True when backend confirmed the active schema (including confirmed empty ""); false when unknown (e.g. FailedTx or chained tx). */
  schemaKnown: boolean
  /** Backend monotonic DB/Schema context version; guards against executing stale SQL after a concurrent switch. */
  contextVersion: number
  /** Active non-query session operation sharing exclusivity with SQL execution on this tab. */
  pendingOp: QueryTabPendingOp
  sql: string
  /** Baseline SQL (initial template or last executed SQL) used to decide if tab has unsaved edits. */
  cleanSql: string
  sessionState: SessionState
  sessionEpoch: number
  /** True once a backend Track B TabSession has been created for this tab.id. */
  sessionEstablished: boolean
  serverConnId: string
  serverService?: string
  serverPdb?: string
  transportMode?: string
  readOnly: boolean
  running: boolean
  activeExecId: string
  cancelPending: boolean
  startedAt: number
  totalMs: number
  statements: QueryStatementView[]
  activeResultIdx: number // -2 = EXPLAIN plan view, -1 = Messages/Summary tab, >=0 = statement index
  explainLoading?: boolean
  explainResult?: ExplainResult | null
  explainError?: AppError | null
  bannerError: AppError | null
  noticeMessage: string
  historyOpen: boolean
  history: QueryHistoryItem[]
}

export type DesignerSection = 'columns' | 'indexes' | 'foreign_keys' | 'checks' | 'options' | 'sql_preview'

export interface DesignerTab {
  id: string
  kind: 'designer'
  mode: TableDesignMode
  title: string
  connectionId: string
  database: string
  schema: string
  table: string
  activeSection: DesignerSection
  dirty: boolean
  applying: boolean
  hasUnknownOutcome?: boolean
  staleNotice: string
  loadedConnEpoch: number
}

export interface SchemaDiffTab {
  id: string
  kind: 'schema_diff'
  title: string
  connectionId: string
  database: string
  schema: string
  sourceConnectionId: string
  sourceDatabase: string
  sourceSchema: string
  targetConnectionId: string
  targetDatabase: string
  targetSchema: string
}

export interface ERTab {
  id: string
  kind: 'er'
  title: string
  connectionId: string
  database: string
  schema: string
}

export type WorkspaceTab = BrowseTab | QueryTab | OverviewTab | DesignerTab | SchemaDiffTab | ERTab

function makeId(prefix: string): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return `${prefix}-${crypto.randomUUID()}`
  }
  return `${prefix}-${Date.now()}-${Math.random().toString(36).slice(2, 10)}`
}

function isTerminalSessionState(st: SessionState | undefined): boolean {
  return st === SessionState.SessionLost || st === SessionState.SessionCommitUnknown
}

function isSessionLevelError(err: AppError | null | undefined): boolean {
  if (!err) return false
  return (
    err.code === ErrorCode.ErrSessionLost ||
    err.code === ErrorCode.ErrCommitOutcomeUnknown ||
    err.code === ErrorCode.ErrTunnelFailed ||
    err.code === ErrorCode.ErrConnectionFailed
  )
}

export const useWorkspaceStore = defineStore('workspace', () => {
  const tabs = ref<WorkspaceTab[]>([])
  const activeTabId = ref<string>('')
  let querySeq = 1
  const browseLoadSeq: Record<string, number> = {}
  const queryExecSeq: Record<string, number> = {}
  const queryExplainSeq: Record<string, number> = {}

  const activeTab = computed<WorkspaceTab | null>(() => {
    return tabs.value.find((t) => t.id === activeTabId.value) ?? null
  })

  /**
   * Centralized monotonic epoch gate applied to EVERY RPC response and background event.
   * Once a tab holds a confirmed sessionEpoch > 0, missing, zero, negative, or older epochs
   * NEVER mutate sessionState or overwrite authoritative session-loss banners.
   */
  function canAcceptSessionState(
    tab: QueryTab,
    nextState: SessionState | undefined,
    nextEpoch: number | undefined,
  ): boolean {
    const validEpoch = typeof nextEpoch === 'number' && Number.isInteger(nextEpoch) && nextEpoch > 0
    if (tab.sessionEpoch > 0) {
      if (!validEpoch || nextEpoch < tab.sessionEpoch) {
        return false
      }
      if (
        nextEpoch === tab.sessionEpoch &&
        isTerminalSessionState(tab.sessionState) &&
        nextState &&
        !isTerminalSessionState(nextState)
      ) {
        return false
      }
    }
    return true
  }

  function applySessionState(
    tab: QueryTab,
    nextState: SessionState | undefined,
    nextEpoch: number | undefined,
    opts?: { sessionBannerError?: AppError | null; clearBanner?: boolean },
  ): boolean {
    if (!canAcceptSessionState(tab, nextState, nextEpoch)) {
      return false
    }
    const validEpoch = typeof nextEpoch === 'number' && Number.isInteger(nextEpoch) && nextEpoch > 0
    if (nextState) {
      tab.sessionState = nextState
    }
    if (validEpoch) {
      tab.sessionEpoch = nextEpoch
    }
    if (opts?.clearBanner) {
      tab.bannerError = null
    } else if (opts?.sessionBannerError) {
      tab.bannerError = opts.sessionBannerError
    }
    return true
  }

  function applySessionStateEvent(evt: SessionStateEvent) {
    const tab = tabs.value.find((t): t is QueryTab => t.kind === 'query' && t.id === evt.tabId)
    if (!tab) return
    let banner: AppError | null = null
    if (evt.sessionState === SessionState.SessionCommitUnknown) {
      banner = {
        code: ErrorCode.ErrCommitOutcomeUnknown,
        message: '写入或提交已发出，但在收到数据库确认前连接中断，结果未知。请先核对数据库实际数据，切勿直接重试。',
        retrySafe: false,
        sessionState: SessionState.SessionCommitUnknown,
        sessionEpoch: evt.sessionEpoch,
      }
    } else if (evt.sessionState === SessionState.SessionLost) {
      banner = {
        code: ErrorCode.ErrSessionLost,
        message: '后台检测到数据库连接或 SSH 隧道已断开 (原会话未提交事务与临时表已失效)，请点击重新连接建立新会话。',
        retrySafe: false,
        sessionState: SessionState.SessionLost,
        sessionEpoch: evt.sessionEpoch,
      }
    }
    applySessionState(tab, evt.sessionState, evt.sessionEpoch, {
      sessionBannerError: banner,
    })
  }

  function findBrowseTab(tabId: string): BrowseTab | undefined {
    return tabs.value.find((t): t is BrowseTab => t.id === tabId && t.kind === 'browse')
  }

  function findQueryTab(tabId: string): QueryTab | undefined {
    return tabs.value.find((t): t is QueryTab => t.id === tabId && t.kind === 'query')
  }

  function findOverviewTab(tabId: string): OverviewTab | undefined {
    return tabs.value.find((t): t is OverviewTab => t.id === tabId && t.kind === 'overview')
  }

  function findDesignerTab(tabId: string): DesignerTab | undefined {
    return tabs.value.find((t): t is DesignerTab => t.id === tabId && t.kind === 'designer')
  }

  function findSchemaDiffTab(tabId: string): SchemaDiffTab | undefined {
    return tabs.value.find((t): t is SchemaDiffTab => t.id === tabId && t.kind === 'schema_diff')
  }

  function findERTab(tabId: string): ERTab | undefined {
    return tabs.value.find((t): t is ERTab => t.id === tabId && t.kind === 'er')
  }

  function isQueryTabDirty(tab: QueryTab): boolean {
    return tab.running || tab.sql !== tab.cleanSql
  }

  function isBrowseTabDirty(tab: BrowseTab): boolean {
    const gridEdit = useGridEditStore()
    return gridEdit.hasChanges(tab.id) || gridEdit.isCommitUnknown(tab.id)
  }

  function isDesignerTabDirty(tab: DesignerTab): boolean {
    return tab.dirty || tab.applying || Boolean(tab.hasUnknownOutcome)
  }

  function hasSubmittingTabs(connectionId?: string): boolean {
    const gridEdit = useGridEditStore()
    return tabs.value.some((t) => {
      if (connectionId && t.connectionId !== connectionId) return false
      if (t.kind === 'designer') return t.applying
      if (t.kind !== 'browse') return false
      return gridEdit.isSubmitting(t.id)
    })
  }

  function hasCommitUnknownTabs(connectionId?: string): boolean {
    const gridEdit = useGridEditStore()
    return tabs.value.some((t) => {
      if (t.kind !== 'browse') return false
      if (connectionId && t.connectionId !== connectionId) return false
      return gridEdit.isCommitUnknown(t.id)
    })
  }

  function hasUnresolvedDesignerTabs(connectionId?: string): boolean {
    return tabs.value.some((t) => {
      if (t.kind !== 'designer') return false
      if (connectionId && t.connectionId !== connectionId) return false
      return Boolean(t.hasUnknownOutcome)
    })
  }

  function hasBrowseDraftsForConnection(connectionId: string): boolean {
    const gridEdit = useGridEditStore()
    return tabs.value.some((t) => {
      if (t.kind !== 'browse' || t.connectionId !== connectionId) return false
      return gridEdit.hasChanges(t.id) || gridEdit.isCommitUnknown(t.id)
    })
  }

  function isBrowseTabStale(tab: BrowseTab): boolean {
    const connStore = useConnectionsStore()
    return (
      Boolean(tab.droppedNotice) ||
      Boolean(tab.staleConnectionNotice) ||
      tab.loadedConnEpoch !== connStore.getConnectionEpoch(tab.connectionId)
    )
  }

  function hasDirtyOrRunningTabs(connectionId: string): boolean {
    return tabs.value.some((t) => {
      if (t.connectionId !== connectionId) return false
      if (t.kind === 'query') return isQueryTabDirty(t)
      if (t.kind === 'browse') return isBrowseTabDirty(t)
      if (t.kind === 'designer') return isDesignerTabDirty(t)
      return false
    })
  }

  // Selection sequence of overview opens, shared across connections: opening any overview supersedes a
  // still-pending open for another connection, and so does any explicit tab selection.
  let overviewOpenSeq = 0

  function setActiveTab(tabId: string) {
    // An explicit selection wins over an overview that is still opening, even when the selected tab is the one
    // already shown: the late overview must not take the focus back.
    overviewOpenSeq++
    const gridEdit = useGridEditStore()
    const ed = gridEdit.activeEditor
    if (ed && ed.surface === 'drawer' && ed.tabId !== tabId) {
      const sourceTab = findBrowseTab(ed.tabId)
      const rowStillExists = ed.isInsertRow
        ? Boolean(gridEdit.getDraft(ed.tabId)?.inserts.some((r) => r.rowKey === ed.rowKey))
        : Boolean(
            sourceTab?.response?.rows &&
              ed.existingRowIdx >= 0 &&
              ed.existingRowIdx < sourceTab.response.rows.length,
          )
      if (
        ed.touched &&
        sourceTab &&
        rowStillExists &&
        !sourceTab.loading &&
        !isBrowseTabStale(sourceTab) &&
        !gridEdit.isDraftLocked(ed.tabId)
      ) {
        gridEdit.commitActiveEditor(ed.tabId)
      } else {
        gridEdit.closeCellEditor(ed.tabId)
      }
    }
    activeTabId.value = tabId
    useUiStore().closeInspector()
    if (gridEdit.activeEditor && (gridEdit.activeEditor.tabId !== tabId || gridEdit.activeEditor.surface !== 'drawer')) {
      gridEdit.closeCellEditor()
    }
  }

  /**
   * Invalidates all live browse tabs belonging to a connection after its config is updated,
   * preventing drafts read from an old database/file from being previewed against a new target.
   */
  function invalidateBrowseTabsForConnection(connectionId: string) {
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()
    for (const t of tabs.value) {
      if (t.connectionId !== connectionId) continue
      if (t.kind === 'designer') {
        t.staleNotice = '连接配置已更新，旧预览已失效，请重新加载结构或重新预览后再应用'
        continue
      }
      if (t.kind !== 'browse') continue
      // Cancel any in-flight browse load started before config update so it cannot resurrect old data
      browseLoadSeq[t.id] = (browseLoadSeq[t.id] ?? 0) + 1
      t.loading = false
      gridEdit.closeCellEditor(t.id)
      if (uiStore.changePlanTabId === t.id && !gridEdit.isSubmitting(t.id)) {
        uiStore.closeChangePlanModal()
      }
      t.staleConnectionNotice = '连接配置已更新，当前浏览页数据与旧草稿已失效，请重新读取表数据后再编辑'
      if (!gridEdit.isCommitUnknown(t.id) && !gridEdit.isSubmitting(t.id)) {
        gridEdit.discardDrafts(t.id, { allowWhenPostCommitError: true })
      }
    }
  }

  /**
   * Marks one browse tab stale and cancels any in-flight browse readback so the user
   * must explicitly reload fresh table rows before editing (e.g. after resolving an
   * unknown batch without a completed same-target readback).
   */
  function markBrowseTabStale(tabId: string, notice: string) {
    const tab = findBrowseTab(tabId)
    if (!tab) return
    browseLoadSeq[tabId] = (browseLoadSeq[tabId] ?? 0) + 1
    tab.loading = false
    tab.staleConnectionNotice = notice
    useGridEditStore().closeCellEditor(tabId)
  }

  async function confirmDiscardBrowseDrafts(tabId: string, actionLabel: string): Promise<boolean> {
    const gridEdit = useGridEditStore()
    const counts = gridEdit.getChangeCounts(tabId)
    if (counts.total === 0) return true
    const tab = findBrowseTab(tabId)
    const uiStore = useUiStore()
    const parts: string[] = []
    if (counts.insertCount > 0) parts.push(`新增 ${counts.insertCount} 行`)
    if (counts.updateCount > 0) parts.push(`修改 ${counts.updateCount} 行`)
    if (counts.deleteCount > 0) parts.push(`删除 ${counts.deleteCount} 行`)
    return uiStore.requestConfirm({
      title: '放弃未提交的表格草稿',
      message: `表「${tab?.title ?? tabId}」当前有未提交的本地草稿 (${parts.join(' · ')})。继续${actionLabel}将清空这些草稿，确认放弃吗？`,
      tone: 'warning',
      confirmLabel: '放弃草稿并继续',
      cancelLabel: '保留草稿',
    })
  }

  // --- Live Table Browse Tab (Track A, separate from Execute-Once SQL snapshots) ---

  async function openTableBrowse(
    connectionId: string,
    database: string,
    schema: string,
    table: string,
    objectKind?: 'table' | 'view' | 'mview',
  ): Promise<BrowseTab> {
    const settings = useSettingsStore()
    const connStore = useConnectionsStore()
    if (connStore.isPendingTeardown(connectionId)) {
      // Early-exit without mutating tabs when connection teardown is in progress;
      // keep Promise<BrowseTab> return type for existing callers/tests.
      return null as unknown as BrowseTab
    }
    const existing = tabs.value.find(
      (t): t is BrowseTab =>
        t.kind === 'browse' &&
        t.connectionId === connectionId &&
        t.database === database &&
        t.schema === schema &&
        t.table === table,
    )
    if (existing) {
      if (objectKind !== undefined) {
        existing.objectKind = objectKind
      } else if (!existing.objectKind) {
        existing.objectKind = 'table'
      }
      setActiveTab(existing.id)
      const gridEdit = useGridEditStore()
      if (isBrowseTabStale(existing) && !gridEdit.hasChanges(existing.id) && !gridEdit.isCommitUnknown(existing.id)) {
        await loadBrowsePage(existing.id, {}, { force: true, reloadDetail: true })
      }
      return existing
    }

    const tab: BrowseTab = reactive({
      id: makeId('browse'),
      kind: 'browse',
      title: schema ? `${schema}.${table}` : table,
      connectionId,
      database,
      schema,
      table,
      objectKind: objectKind ?? 'table',
      page: 1,
      pageSize: settings.defaultPageSize,
      sortColumn: '',
      sortDir: '',
      filterInput: '',
      appliedFilterWhere: '',
      loading: false,
      showExecutedSql: false,
      response: null,
      tableDetail: null,
      tableDetailError: '',
      loadedConnEpoch: connStore.getConnectionEpoch(connectionId),
      staleConnectionNotice: '',
      error: null,
    })
    tabs.value.push(tab)
    setActiveTab(tab.id)
    await loadBrowsePage(tab.id, {}, { force: true, reloadDetail: true })
    return tab
  }

  interface BrowseQueryPatch {
    page?: number
    pageSize?: number
    sortColumn?: string
    sortDir?: '' | 'asc' | 'desc'
    filterWhere?: string
  }

  interface LoadBrowseOptions {
    force?: boolean
    reloadDetail?: boolean
    actionLabel?: string
    postCommit?: boolean
    forUnknownVerify?: boolean
    /**
     * For a caller bound to one target, such as a dialog acting for the target it was opened on: the connection
     * epoch of that target, and a check that the caller still wants the load (the dialog is still shown and
     * unchanged). Both are checked before the draft-discard confirm, again after it returns right before the
     * request, and once more before the response is applied. If either fails before the request, the load sends
     * nothing; if it fails after, the response is dropped. Either way the drafts are kept.
     */
    expectedConnEpoch?: number
    guard?: () => boolean
  }

  /**
   * Single atomic loader for ALL browse reloads (refresh, pagination, pageSize, sort, filter).
   * - Enforces submitting & commit-unknown gates before touching anything
   * - Confirms draft discard once BEFORE mutating any query parameter
   * - Locks editing via tab.loading while fetch is in flight
   * - Replaces page/sort/appliedFilter/response/connEpoch/drafts atomically ONLY on success
   * - Never carries over stale tableDetail permissions when GetTableDetail fails
   */
  async function loadBrowsePage(
    tabId: string,
    patch: BrowseQueryPatch,
    opts?: LoadBrowseOptions,
  ): Promise<boolean> {
    const initialTab = findBrowseTab(tabId)
    if (!initialTab) return false

    const gridEdit = useGridEditStore()
    const connStore = useConnectionsStore()
    const uiStore = useUiStore()

    if (gridEdit.isSubmitting(tabId)) {
      uiStore.notify('warning', '当前变更正在提交中', '请等待本次提交结果返回后再刷新或切换页码')
      return false
    }

    if (gridEdit.isCommitUnknown(tabId)) {
      if (!opts?.forUnknownVerify) {
        uiStore.notify('warning', '上一批提交结果未知', '请先在顶部横幅刷新核对并显式确认结束该批草稿')
        return false
      }
      if (connStore.isSavingConnection(initialTab.connectionId)) {
        uiStore.notify('warning', '连接配置正在保存中', '请等待连接配置保存完成后再核对当前表')
        return false
      }
      const unknownCtx = gridEdit.getDraft(tabId)?.commitUnknown
      if (
        unknownCtx &&
        (unknownCtx.targetInvalidatedReason ||
          initialTab.droppedNotice ||
          connStore.getConnectionEpoch(initialTab.connectionId) !== unknownCtx.connEpoch)
      ) {
        uiStore.notify(
          'warning',
          unknownCtx.targetInvalidatedReason || '连接状态已变化，无法自动确认仍是原目标',
          '请先在原目标核实变更，再手动结束该批草稿',
        )
        return false
      }
    }

    const callerTargetValid = (connectionId: string) =>
      (opts?.expectedConnEpoch === undefined ||
        connStore.getConnectionEpoch(connectionId) === opts.expectedConnEpoch) &&
      (!opts?.guard || opts.guard())
    if (!callerTargetValid(initialTab.connectionId)) return false

    if (!opts?.force && !opts?.forUnknownVerify) {
      const ok = await confirmDiscardBrowseDrafts(tabId, opts?.actionLabel ?? '刷新当前表')
      if (!ok) return false
    }

    const tab = findBrowseTab(tabId)
    if (!tab) return false
    if (gridEdit.isSubmitting(tabId)) return false
    if (gridEdit.isCommitUnknown(tabId) && !opts?.forUnknownVerify) return false
    // The confirm may have waited on the user while the connection was switched or a bound caller was closed
    // or replaced; stop before the request instead of loading whatever the connection points to now.
    if (!callerTargetValid(tab.connectionId)) return false

    const nextPage = patch.page ?? tab.page
    const nextPageSize = patch.pageSize ?? tab.pageSize
    const nextSortColumn = patch.sortColumn !== undefined ? patch.sortColumn : tab.sortColumn
    const nextSortDir = patch.sortDir !== undefined ? patch.sortDir : tab.sortDir
    const nextFilterWhere = patch.filterWhere !== undefined ? patch.filterWhere : tab.appliedFilterWhere
    const capturedFilterInput = tab.filterInput

    const reqConnEpoch = connStore.getConnectionEpoch(tab.connectionId)
    const seq = (browseLoadSeq[tabId] ?? 0) + 1
    browseLoadSeq[tabId] = seq

    const shouldLoadDetail = Boolean(
      opts?.reloadDetail ||
        !tab.tableDetail ||
        tab.tableDetailError ||
        tab.loadedConnEpoch !== reqConnEpoch ||
        tab.staleConnectionNotice ||
        tab.droppedNotice,
    )

    gridEdit.closeCellEditor(tabId)
    tab.loading = true

    try {
      const browsePromise = api.browseTable({
        connectionId: tab.connectionId,
        database: tab.database,
        schema: tab.schema,
        table: tab.table,
        page: nextPage,
        pageSize: nextPageSize,
        sortColumn: nextSortColumn,
        sortDir: nextSortDir,
        filterWhere: nextFilterWhere,
      })
      const detailPromise = shouldLoadDetail
        ? api.getTableDetail(tab.connectionId, tab.database, tab.schema, tab.table)
        : Promise.resolve(tab.tableDetail)

      const [browseRes, detailRes] = await Promise.allSettled([browsePromise, detailPromise])

      // Verify seq, tab existence, connection epoch, the caller's target, and unknown-target validity BEFORE
      // touching any tab data: a bound caller that was closed, replaced or retargeted while the read was in
      // flight gets neither its rows, page, error nor the draft discard applied.
      const curTab = findBrowseTab(tabId)
      if (
        browseLoadSeq[tabId] !== seq ||
        !curTab ||
        connStore.getConnectionEpoch(curTab.connectionId) !== reqConnEpoch ||
        !callerTargetValid(curTab.connectionId)
      ) {
        return false
      }
      if (opts?.forUnknownVerify) {
        const liveUnknown = gridEdit.getDraft(tabId)?.commitUnknown
        if (
          !liveUnknown ||
          liveUnknown.targetInvalidatedReason ||
          curTab.droppedNotice ||
          connStore.isSavingConnection(curTab.connectionId) ||
          connStore.getConnectionEpoch(curTab.connectionId) !== liveUnknown.connEpoch
        ) {
          return false
        }
      }

      if (browseRes.status === 'rejected') {
        const appErr = parseAppError(browseRes.reason)
        if (opts?.postCommit) {
          // Commit ALREADY succeeded; NEVER restore drafts — surface explicit refresh failure!
          gridEdit.setPostCommitRefreshError(tabId, appErr)
        } else {
          curTab.error = appErr
        }
        return false
      }

      if (opts?.forUnknownVerify) {
        const unknownCtx = gridEdit.getDraft(tabId)?.commitUnknown
        const isPostgres =
          (connStore.getActive(curTab.connectionId)?.detectedType ??
            connStore.getConnection(curTab.connectionId)?.driver) === EngineType.EnginePostgres
        const expectedId = unknownCtx?.tableIdentity
        const liveId = browseRes.value?.tableIdentity
        const isCompleteId = (id?: TableIdentity | null) =>
          Boolean(id && id.databaseOid && id.schemaOid && id.relationOid)
        const matchesId = (a?: TableIdentity | null, b?: TableIdentity | null) =>
          Boolean(
            a &&
              b &&
              a.databaseOid === b.databaseOid &&
              a.schemaOid === b.schemaOid &&
              a.relationOid === b.relationOid,
          )
        if (
          unknownCtx &&
          ((isPostgres && (!isCompleteId(expectedId) || !isCompleteId(liveId) || !matchesId(expectedId, liveId))) ||
            (!isPostgres && expectedId && !matchesId(expectedId, liveId)))
        ) {
          const reason =
            '当前同名表物理对象标识缺失或已与提交前不一致，已拒绝将新表数据标为原目标刷新，请在原目标核对后再决定是否结束这批草稿'
          gridEdit.invalidateCommitUnknownTarget(tabId, reason)
          markBrowseTabStale(tabId, reason)
          return false
        }
      }

      // Browse succeeded: NEVER carry over old column permissions when GetTableDetail fails!
      if (detailRes.status === 'fulfilled') {
        curTab.tableDetail = detailRes.value ? markRaw(detailRes.value) : null
        curTab.tableDetailError = ''
      } else if (shouldLoadDetail) {
        curTab.tableDetail = null
        curTab.tableDetailError = parseAppError(detailRes.reason).message
      }

      // Atomically replace query state + loaded data + connEpoch together
      curTab.page = nextPage
      curTab.pageSize = nextPageSize
      curTab.sortColumn = nextSortColumn
      curTab.sortDir = nextSortDir
      curTab.appliedFilterWhere = nextFilterWhere
      if (patch.filterWhere !== undefined && curTab.filterInput === capturedFilterInput) {
        curTab.filterInput = nextFilterWhere
      }
      curTab.response = browseRes.value ? markRaw(browseRes.value) : null
      curTab.loadedConnEpoch = reqConnEpoch
      curTab.error = null
      curTab.droppedNotice = ''
      curTab.staleConnectionNotice = ''

      if (opts?.forUnknownVerify) {
        // Keep commit-unknown lock & frozen summary; only record that same-target data was refreshed for comparison
        gridEdit.markUnknownRefreshedOnSameTarget(tabId)
      } else {
        gridEdit.setPostCommitRefreshError(tabId, null)
        gridEdit.discardDrafts(tabId, { allowWhenPostCommitError: true })
      }
      return true
    } finally {
      if (browseLoadSeq[tabId] === seq) {
        const cur = findBrowseTab(tabId)
        if (cur) cur.loading = false
      }
    }
  }

  async function refreshBrowseTab(
    tabId: string,
    opts?: Omit<LoadBrowseOptions, 'forUnknownVerify'>,
  ): Promise<boolean> {
    return loadBrowsePage(tabId, {}, { reloadDetail: true, ...opts })
  }

  async function refreshBrowseForUnknownVerify(tabId: string): Promise<boolean> {
    return loadBrowsePage(tabId, {}, { force: true, reloadDetail: true, forUnknownVerify: true })
  }

  function setBrowseFilterInput(tabId: string, filterInput: string) {
    const tab = findBrowseTab(tabId)
    if (!tab) return
    tab.filterInput = filterInput
  }

  async function applyBrowseFilter(tabId: string) {
    const tab = findBrowseTab(tabId)
    if (!tab) return
    await loadBrowsePage(
      tabId,
      { page: 1, filterWhere: tab.filterInput },
      { actionLabel: '应用筛选条件' },
    )
  }

  async function clearBrowseFilter(tabId: string) {
    const tab = findBrowseTab(tabId)
    if (!tab) return
    if (!tab.appliedFilterWhere && !tab.filterInput) return
    if (!tab.appliedFilterWhere) {
      tab.filterInput = ''
      return
    }
    await loadBrowsePage(tabId, { page: 1, filterWhere: '' }, { actionLabel: '清除筛选条件' })
  }

  async function setBrowsePage(tabId: string, page: number) {
    const tab = findBrowseTab(tabId)
    if (!tab || page < 1) return
    await loadBrowsePage(tabId, { page }, { actionLabel: '翻页' })
  }

  async function setBrowsePageSize(tabId: string, pageSize: number) {
    const tab = findBrowseTab(tabId)
    if (!tab || pageSize <= 0) return
    await loadBrowsePage(tabId, { page: 1, pageSize }, { actionLabel: '切换每页行数' })
  }

  async function toggleBrowseSort(tabId: string, colName: string) {
    const tab = findBrowseTab(tabId)
    if (!tab) return
    let sortColumn = colName
    let sortDir: '' | 'asc' | 'desc' = 'asc'
    if (tab.sortColumn === colName && tab.sortDir === 'asc') {
      sortDir = 'desc'
    } else if (tab.sortColumn === colName) {
      sortColumn = ''
      sortDir = ''
    }
    await loadBrowsePage(tabId, { page: 1, sortColumn, sortDir }, { actionLabel: '切换排序' })
  }

  function toggleBrowseExecutedSql(tabId: string) {
    const tab = findBrowseTab(tabId)
    if (!tab) return
    tab.showExecutedSql = !tab.showExecutedSql
  }

  // --- Dedicated-Connection Query Tab (Track B + Execute-Once Snapshot) ---

  /**
   * Unified session-readiness guard shared across Run buttons, keyboard shortcuts, DB/Schema switchers,
   * and executeQuery so SQL can never be dispatched while open/switch/reconnect is in flight or failed.
   */
  function isQueryTabReady(tab: QueryTab): boolean {
    return Boolean(
      tab.sessionEstablished &&
        !tab.running &&
        !tab.pendingOp &&
        tab.sessionState !== SessionState.SessionLost &&
        tab.sessionState !== SessionState.SessionCommitUnknown,
    )
  }

  function applyQueryDatabaseFromInfo(
    tab: QueryTab,
    hasDatabases: boolean,
    currentDb: string | undefined,
    currentDbKnown?: boolean,
    fallbackDb?: string,
  ) {
    if (!hasDatabases) {
      if (currentDb !== undefined && currentDb !== '') {
        tab.database = currentDb
      } else if (fallbackDb !== undefined && !tab.database) {
        tab.database = fallbackDb
      }
      return
    }
    if (currentDbKnown === false) {
      tab.database = ''
      return
    }
    if (currentDb !== undefined) {
      tab.database = currentDb
      return
    }
    if (fallbackDb !== undefined) {
      tab.database = fallbackDb
    }
  }

  function applyQuerySchemaFromInfo(
    tab: QueryTab,
    hasSchemas: boolean,
    currentSchema: string | undefined,
    currentSchemaKnown: boolean | undefined,
    fallbackSchema = '',
  ) {
    if (!hasSchemas) {
      tab.schemaKnown = true
      if (currentSchema !== undefined && currentSchema !== '') {
        tab.schema = currentSchema
      } else if (fallbackSchema) {
        tab.schema = fallbackSchema
      }
      return
    }
    if (currentSchemaKnown === true) {
      tab.schemaKnown = true
      tab.schema = currentSchema ?? ''
    } else if (currentSchemaKnown === false) {
      tab.schemaKnown = false
      tab.schema = ''
    } else if (currentSchema !== undefined) {
      tab.schemaKnown = true
      tab.schema = currentSchema
    }
  }

  function shouldLoadCompletionCatalog(tab: QueryTab, hasDatabases: boolean, hasSchemas: boolean): boolean {
    if (!tab.database && hasDatabases) return false
    if (hasSchemas) {
      return tab.schemaKnown && Boolean(tab.schema)
    }
    return true
  }

  /**
   * Loads available schema options for the query tab's dropdown independently of the physical session's
   * search_path. Never issues switchTabSchema and never overwrites a server-returned schema (including "").
   */
  async function loadSchemaOptionsForTab(tab: QueryTab, hasSchemas: boolean, connEpoch: number) {
    if (!hasSchemas || !tab.database) return
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    try {
      await schemaStore.loadSchemas(tab.connectionId, tab.database)
      if (!connStore.isConnectionCurrent(tab.connectionId, connEpoch) || !findQueryTab(tab.id)) {
        return
      }
    } catch {
      // Non-fatal: dropdown options stay empty/cached while user can still run SQL or refresh manually.
    }
  }

  async function openQueryTab(
    connectionId: string,
    database = '',
    schema = '',
    initialSql = '',
    customTitle = '',
    opts?: { explicitSchema?: boolean },
  ): Promise<QueryTab | null> {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    if (connStore.isPendingTeardown(connectionId)) {
      return null
    }

    let active = connStore.getActive(connectionId)
    if (!active) {
      const connected = await connStore.connect(connectionId)
      if (!connected) return null
      active = connected
    }

    if (active.capabilities.viewDefinitionsOnly) {
      useUiStore().notify('info', '请在对象树中选择视图以查看声明')
      return null
    }
    const connEpoch = connStore.getConnectionEpoch(connectionId)
    if (!connStore.isConnectionCurrent(connectionId, connEpoch)) {
      return null
    }

    const conn = connStore.getConnection(connectionId)
    const targetDb = schemaStore.resolveEffectiveDatabase(connectionId, database)
    const targetSchema = schema

    const id = makeId('query')
    const hasSchemasInitial = Boolean(active.capabilities.hasSchemas)
    const tab: QueryTab = reactive({
      id,
      kind: 'query',
      title: customTitle || `查询 ${querySeq++}`,
      connectionId,
      database: targetDb,
      schema: targetSchema,
      desiredSchema: hasSchemasInitial && targetSchema ? targetSchema : '',
      schemaExplicit: Boolean(opts?.explicitSchema && targetSchema),
      schemaKnown: !hasSchemasInitial || Boolean(targetSchema),
      contextVersion: 0,
      pendingOp: 'opening',
      sql: initialSql,
      cleanSql: initialSql,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 0,
      sessionEstablished: false,
      serverConnId: '',
      readOnly: Boolean(conn?.readOnly),
      running: false,
      activeExecId: '',
      cancelPending: false,
      startedAt: 0,
      totalMs: 0,
      statements: [],
      activeResultIdx: 0,
      explainLoading: false,
      explainResult: null,
      explainError: null,
      bannerError: null,
      noticeMessage: '',
      historyOpen: false,
      history: [],
    })
    tabs.value.push(tab)
    setActiveTab(tab.id)

    const abortPendingTab = async (closeBackend: boolean) => {
      if (closeBackend) {
        await api.closeTab(tab.id).catch(() => {})
      }
      const idx = tabs.value.findIndex((t) => t.id === tab.id)
      if (idx >= 0) {
        tabs.value.splice(idx, 1)
        if (activeTabId.value === tab.id) {
          activeTabId.value = tabs.value[Math.max(0, idx - 1)]?.id ?? ''
        }
      }
    }

    const keepDisconnectedEditedTab = (appErr: AppError) => {
      tab.sessionEstablished = false
      tab.desiredSchema = hasSchemasInitial && targetSchema ? targetSchema : ''
      tab.schemaKnown = !hasSchemasInitial
      if (hasSchemasInitial) {
        tab.schema = ''
      }
      applySessionState(tab, SessionState.SessionLost, tab.sessionEpoch || undefined, {
        sessionBannerError: { ...appErr, sessionState: SessionState.SessionLost },
      })
    }

    // Open dedicated Track B physical connection immediately (supporting SSH TOFU & password prompts
    // even when activeMap already exists after a background tunnel disconnect!).
    let sessionOpened = false
    try {
      const openOutcome = await runWithSSHChallenges<TabSessionInfo>({
        run: async (secret) => {
          const info = secret
            ? await api.openTabSessionWithSSHSecret(
                tab.id,
                connectionId,
                targetDb,
                targetSchema,
                secret.secret,
                secret.saveSecret,
              )
            : await api.openTabSession(tab.id, connectionId, targetDb, targetSchema)
          sessionOpened = true
          return info
        },
        isStillCurrent: () => connStore.isConnectionCurrent(connectionId, connEpoch) && Boolean(findQueryTab(tab.id)),
        onTrustHostKey: (hostPort, algorithm, fingerprint) =>
          api.trustSSHHostKey(hostPort, algorithm, fingerprint),
        onCredentialSaved: () => {
          void connStore.loadConnections()
        },
      })

      if (openOutcome.ok) {
        const info = openOutcome.value
        if (!connStore.isConnectionCurrent(connectionId, connEpoch) || !findQueryTab(tab.id)) {
          await abortPendingTab(true)
          return null
        }
        const hasSchemas = Boolean(active.capabilities.hasSchemas)
        // Record that backend registered this tab session so a subsequent manual reconnect
        // calls reconnectTabSession (not openTabSession) even if a newer disconnect event already arrived.
        tab.sessionEstablished = true
        if (!canAcceptSessionState(tab, info.sessionState, info.sessionEpoch)) {
          return tab
        }
        if (
          hasSchemas &&
          opts?.explicitSchema &&
          targetSchema &&
          (!info.currentSchemaKnown || info.currentSchema !== targetSchema)
        ) {
          await api.closeTab(tab.id).catch(() => {})
          tab.sessionEstablished = false
          const mismatchErr: AppError = {
            code: ErrorCode.ErrSchemaChanged,
            message: `物理会话实际解析为「${info.currentSchema || '空'}」，目标 Schema「${targetSchema}」可能不存在或缺少 USAGE 权限`,
            retrySafe: false,
            sessionState: SessionState.SessionLost,
          }
          useUiStore().notify('error', `无法在 Schema「${targetSchema}」上新建查询`, mismatchErr.message)
          if (tab.sql !== tab.cleanSql) {
            keepDisconnectedEditedTab(mismatchErr)
            return tab
          }
          await abortPendingTab(false)
          return null
        }
        if (!applySessionState(tab, info.sessionState, info.sessionEpoch, { clearBanner: true })) {
          return tab
        }
        tab.desiredSchema = ''
        applyQueryDatabaseFromInfo(
          tab,
          active.capabilities.hasDatabases !== false,
          info.currentDb,
          info.currentDbKnown,
          targetDb,
        )
        applyQuerySchemaFromInfo(tab, hasSchemas, info.currentSchema, info.currentSchemaKnown, targetSchema)
        if (info.contextVersion) {
          tab.contextVersion = info.contextVersion
        }
        tab.serverConnId = info.serverConnId || ''
        tab.serverService = info.serverService || active.serverService || ''
        tab.serverPdb = info.serverPdb || active.serverPdb || ''
        tab.transportMode = info.transportMode || active.transportMode || ''
        tab.readOnly = info.readOnly

        if (hasSchemas && tab.database) {
          void loadSchemaOptionsForTab(tab, hasSchemas, connEpoch)
        }
        if (!connStore.isConnectionCurrent(connectionId, connEpoch)) {
          await abortPendingTab(true)
          return null
        }
        if (!findQueryTab(tab.id)) {
          return null
        }

        if (shouldLoadCompletionCatalog(tab, active.capabilities.hasDatabases !== false, hasSchemas)) {
          void schemaStore.loadCompletionCatalog(connectionId, tab.database, tab.schema)
        }
      } else {
        if (!connStore.isConnectionCurrent(connectionId, connEpoch) || !findQueryTab(tab.id)) {
          await abortPendingTab(sessionOpened)
          return null
        }
        if (openOutcome.error && targetSchema && openOutcome.error.code === ErrorCode.ErrSchemaChanged) {
          if (sessionOpened) {
            await api.closeTab(tab.id).catch(() => {})
          }
          useUiStore().notify(
            'error',
            `无法在 Schema「${targetSchema}」上新建查询`,
            openOutcome.error.message,
          )
          if (tab.sql !== tab.cleanSql) {
            keepDisconnectedEditedTab(openOutcome.error)
            return tab
          }
          await abortPendingTab(false)
          return null
        }
        if (openOutcome.canceled) {
          applySessionState(tab, SessionState.SessionLost, tab.sessionEpoch || undefined, {
            sessionBannerError: {
              code: ErrorCode.ErrSessionLost,
              message: '已取消 SSH 验证，请点击重新连接建立会话',
              retrySafe: false,
              sessionState: SessionState.SessionLost,
            },
          })
        } else if (openOutcome.error) {
          const appErr = openOutcome.error
          applySessionState(tab, appErr.sessionState || SessionState.SessionLost, appErr.sessionEpoch, {
            sessionBannerError: appErr,
          })
        }
      }

      return tab
    } finally {
      if (tab.pendingOp === 'opening') {
        tab.pendingOp = ''
      }
    }
  }

  function setQuerySql(tabId: string, sql: string) {
    const tab = findQueryTab(tabId)
    if (!tab) return
    tab.sql = sql
  }

  function setQueryActiveResult(tabId: string, idx: number) {
    const tab = findQueryTab(tabId)
    if (!tab) return
    tab.activeResultIdx = idx
  }

  function setQueryHistoryOpen(tabId: string, open: boolean) {
    const tab = findQueryTab(tabId)
    if (!tab) return
    tab.historyOpen = open
    if (open) {
      void loadTabHistory(tabId)
    }
  }

  function applyHistorySql(tabId: string, sql: string) {
    const tab = findQueryTab(tabId)
    if (!tab) return
    tab.sql = sql
    tab.historyOpen = false
  }

  function applySchemaChangesForConnection(
    connectionId: string,
    connEpoch: number,
    schemaChanges: ExecuteSQLResponse['schemaChanges'],
    applyDroppedNotices: boolean,
  ) {
    if (!schemaChanges) return
    const connStore = useConnectionsStore()
    if (!connStore.getActive(connectionId) || connStore.getConnectionEpoch(connectionId) !== connEpoch) {
      return
    }
    const schemaStore = useSchemaStore()
    void schemaStore.applySchemaChanges(connectionId, schemaChanges)
    if (!applyDroppedNotices) {
      return
    }
    const droppedDbs = schemaChanges.droppedDatabases ?? []
    if (droppedDbs.length > 0) {
      const droppedSet = new Set(droppedDbs)
      const gridEdit = useGridEditStore()
      const uiStore = useUiStore()
      for (const t of tabs.value) {
        if (t.kind === 'browse' && t.connectionId === connectionId && droppedSet.has(t.database)) {
          t.droppedNotice = `所属数据库「${t.database}」已被删除，当前保留的是历史缓存数据。`
          if (gridEdit.isCommitUnknown(t.id)) {
            gridEdit.invalidateCommitUnknownTarget(
              t.id,
              `原目标数据库「${t.database}」已被删除，无法自动确认当前连接指向的仍是原目标`,
            )
          }
          // Invalidate any in-flight browse load started before DROP DATABASE so its response cannot clear droppedNotice
          browseLoadSeq[t.id] = (browseLoadSeq[t.id] ?? 0) + 1
          t.loading = false
          gridEdit.closeCellEditor(t.id)
          if (uiStore.changePlanTabId === t.id && !gridEdit.isSubmitting(t.id)) {
            uiStore.closeChangePlanModal()
          }
        }
      }
    }
  }

  function applyExecutionResponse(tab: QueryTab, resp: ExecuteSQLResponse, executedBufferSql?: string, connEpoch?: number) {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()

    const prevDb = tab.database
    const prevSchema = tab.schema
    const prevSchemaKnown = tab.schemaKnown
    const active = connStore.getActive(tab.connectionId)
    const hasSchemas = Boolean(active?.capabilities.hasSchemas)

    // Strictly gate backend-authoritative session state and physical DB/Schema/ContextVersion with monotonic sessionEpoch.
    const stateAccepted = applySessionState(tab, resp.sessionState, resp.sessionEpoch)
    if (stateAccepted) {
      applyQueryDatabaseFromInfo(tab, active?.capabilities.hasDatabases !== false, resp.currentDb, resp.currentDbKnown)
      if (resp.contextVersion) tab.contextVersion = resp.contextVersion
      applyQuerySchemaFromInfo(tab, hasSchemas, resp.currentSchema, resp.currentSchemaKnown)
    }
    tab.totalMs = resp.totalMs
    if (executedBufferSql !== undefined && resp.executedAll) {
      tab.cleanSql = executedBufferSql
    }

    const stmts: QueryStatementView[] = (resp.statements ?? []).map((s) => ({
      ...s,
      columns: s.columns ? markRaw(s.columns) : null,
      rows: s.rows ? markRaw(s.rows) : null,
      snapshotExpired: false,
      pagingLoading: false,
    }))
    tab.statements = stmts

    if (resp.error) {
      // Non-session errors (e.g. SQL syntax) can always display; session-level banners must respect epoch!
      if (!isSessionLevelError(resp.error)) {
        if (!isTerminalSessionState(tab.sessionState)) {
          tab.bannerError = resp.error
        }
      } else if (stateAccepted) {
        tab.bannerError = resp.error
      }
    }

    const firstResultIdx = stmts.findIndex((s) => s.isResultSet)
    tab.activeResultIdx = firstResultIdx >= 0 ? firstResultIdx : stmts.length > 0 ? 0 : -1

    // Apply backend-reported structural DDL changes to Explorer caches & open browse tabs.
    if (resp.schemaChanges) {
      applySchemaChangesForConnection(
        tab.connectionId,
        connEpoch ?? connStore.getConnectionEpoch(tab.connectionId),
        resp.schemaChanges,
        true,
      )
    }

    // Refresh autocomplete catalog & schema list when SQL execution switched DB/Schema (e.g. USE other_db).
    // Never request completion catalog for PG when schema is confirmed empty or unknown.
    if (tab.database !== prevDb || tab.schema !== prevSchema || tab.schemaKnown !== prevSchemaKnown) {
      if (tab.database !== prevDb) {
        tab.schemaExplicit = false
      }
      clearQueryExplainState(tab)
      if (!active) return
      if (tab.database !== prevDb && hasSchemas && tab.database) {
        void schemaStore.loadSchemas(tab.connectionId, tab.database)
      }
      if (shouldLoadCompletionCatalog(tab, active.capabilities.hasDatabases !== false, hasSchemas)) {
        void schemaStore.loadCompletionCatalog(tab.connectionId, tab.database, tab.schema)
      }
    }
  }

  async function executeQuery(
    tabId: string,
    opts: { sqlOverride?: string; runMode: 'current' | 'all' | 'selection'; cursorOffset: number },
  ) {
    const tab = findQueryTab(tabId)
    if (!tab || !isQueryTabReady(tab)) return

    const rawSql = opts.sqlOverride ?? tab.sql
    if (!rawSql.trim()) return
    const executedBufferSql = opts.sqlOverride === undefined ? rawSql : undefined

    const settings = useSettingsStore()
    const connStore = useConnectionsStore()
    const uiStore = useUiStore()

    const capturedDb = tab.database
    const capturedSchema = tab.schemaKnown ? tab.schema : ''
    const capturedCtxVer = tab.contextVersion

    const runRequest = async (
      reqDb: string,
      reqSchema: string,
      reqCtxVer: number,
      confirmToken?: string,
    ): Promise<{ resp: ExecuteSQLResponse; seq: number; connEpoch: number } | null> => {
      const execId = makeId('exec')
      const startConnEpoch = connStore.getConnectionEpoch(tab.connectionId)
      const seq = (queryExecSeq[tab.id] ?? 0) + 1
      queryExecSeq[tab.id] = seq
      tab.running = true
      tab.activeExecId = execId
      tab.cancelPending = false
      tab.startedAt = Date.now()
      if (!isTerminalSessionState(tab.sessionState)) {
        tab.bannerError = null
      }
      tab.noticeMessage = ''

      const ownsExecution = () =>
        findQueryTab(tabId) === tab &&
        queryExecSeq[tab.id] === seq &&
        tab.activeExecId === execId

      try {
        const resp = await api.executeSQL({
          tabId: tab.id,
          execId,
          connectionId: tab.connectionId,
          database: reqDb,
          schema: reqSchema,
          ...(reqCtxVer > 0 ? { expectedContextVersion: reqCtxVer } : {}),
          sql: rawSql,
          cursorOffset: opts.cursorOffset,
          runMode: opts.runMode,
          pageSize: settings.defaultPageSize,
          ...(confirmToken ? { confirmToken } : {}),
        })
        if (!ownsExecution()) {
          // Superseded by abort/reconnect or a newer execution: never mutate the newer execution's
          // results/flags/banner or stamp historical deletion notices onto possibly recreated browse tabs;
          // invalidate caches and reconcile live metadata while preserving epoch-gated terminal state.
          if (resp?.schemaChanges) {
            applySchemaChangesForConnection(tab.connectionId, startConnEpoch, resp.schemaChanges, false)
          }
          if (resp?.sessionState && isTerminalSessionState(resp.sessionState)) {
            applySessionState(tab, resp.sessionState, resp.sessionEpoch, {
              sessionBannerError: resp.error && isSessionLevelError(resp.error) ? resp.error : undefined,
            })
          }
          return null
        }
        if (!resp) {
          return null
        }
        return { resp, seq, connEpoch: startConnEpoch }
      } catch (err) {
        const appErr = parseAppError(err)
        if (!ownsExecution()) {
          if (appErr.sessionState && isTerminalSessionState(appErr.sessionState)) {
            applySessionState(tab, appErr.sessionState, appErr.sessionEpoch, {
              sessionBannerError: isSessionLevelError(appErr) ? appErr : undefined,
            })
          }
          return null
        }
        const accepted = appErr.sessionState
          ? applySessionState(tab, appErr.sessionState, appErr.sessionEpoch, {
              sessionBannerError: isSessionLevelError(appErr) ? appErr : undefined,
            })
          : false
        if (!isSessionLevelError(appErr) && !isTerminalSessionState(tab.sessionState)) {
          tab.bannerError = appErr
        } else if (accepted) {
          tab.bannerError = appErr
        }
        return null
      } finally {
        if (ownsExecution()) {
          tab.running = false
          tab.activeExecId = ''
          tab.cancelPending = false
        }
      }
    }

    const initialOutcome = await runRequest(capturedDb, capturedSchema, capturedCtxVer)
    if (!initialOutcome) return
    const { resp, seq: initialSeq, connEpoch: initialConnEpoch } = initialOutcome
    if (findQueryTab(tabId) !== tab || queryExecSeq[tab.id] !== initialSeq) return

    // Backend single-source-of-truth high-risk production SQL confirmation gate (docs/03 §4.2)
    if (!resp.error && resp.requiresConfirm && resp.highRiskStatements && resp.highRiskStatements.length > 0 && resp.confirmToken) {
      if (!findQueryTab(tabId)) return
      // Sync backend's epoch-verified DB / Schema / contextVersion onto the tab BEFORE opening the dialog
      // (e.g. when live PG search_path verification detected an external visibility change before issue and
      // advanced contextVersion from 10 -> 11) so the user's first confirmation is not falsely canceled.
      const active = connStore.getActive(tab.connectionId)
      const hasSchemas = Boolean(active?.capabilities.hasSchemas)
      const prevDb = tab.database
      const prevSchema = tab.schema
      const prevSchemaKnown = tab.schemaKnown
      const stateAccepted = applySessionState(tab, resp.sessionState, resp.sessionEpoch)
      if (!stateAccepted) {
        return
      }
      const hasDatabases = active?.capabilities.hasDatabases !== false
      applyQueryDatabaseFromInfo(tab, hasDatabases, resp.currentDb, resp.currentDbKnown)
      if (resp.contextVersion) tab.contextVersion = resp.contextVersion
      applyQuerySchemaFromInfo(tab, hasSchemas, resp.currentSchema, resp.currentSchemaKnown)
      if (tab.database !== prevDb || tab.schema !== prevSchema || tab.schemaKnown !== prevSchemaKnown) {
        if (active) {
          const schemaStore = useSchemaStore()
          if (tab.database !== prevDb && hasSchemas && tab.database) {
            void schemaStore.loadSchemas(tab.connectionId, tab.database)
          }
          if (shouldLoadCompletionCatalog(tab, hasDatabases, hasSchemas)) {
            void schemaStore.loadCompletionCatalog(tab.connectionId, tab.database, tab.schema)
          }
        }
      }

      const confirmDb =
        hasDatabases && resp.currentDbKnown === false
          ? ''
          : hasDatabases && resp.currentDb !== undefined
            ? resp.currentDb
            : tab.database || capturedDb
      const confirmSchema = tab.schemaKnown ? tab.schema : ''
      const confirmSchemaKnown = tab.schemaKnown
      const confirmCtxVer = tab.contextVersion || capturedCtxVer
      const confirmEpoch = tab.sessionEpoch
      const contextChanged = Boolean(
        resp.confirmContextChanged ||
          tab.database !== prevDb ||
          (hasSchemas && (tab.schema !== prevSchema || tab.schemaKnown !== prevSchemaKnown)) ||
          (capturedCtxVer > 0 &&
            resp.contextVersion !== undefined &&
            resp.contextVersion > 0 &&
            resp.contextVersion !== capturedCtxVer),
      )
      const effectiveSearchPath = Array.isArray(resp.effectiveSearchPath)
        ? resp.effectiveSearchPath
        : undefined
      const previousSearchPath =
        contextChanged && Array.isArray(resp.previousSearchPath) && resp.previousSearchPath.length > 0
          ? resp.previousSearchPath
          : undefined
      const previousDatabase =
        contextChanged && resp.previousDb && resp.previousDb !== confirmDb
          ? resp.previousDb
          : contextChanged && prevDb && prevDb !== confirmDb
            ? prevDb
            : undefined
      const rawBatch = Array.isArray(resp.confirmStatements) ? resp.confirmStatements : []
      const batchStatements: ConfirmBatchStatementItem[] | undefined =
        rawBatch.length > 1
          ? rawBatch.map((s) => ({
              index: s.index,
              sql: s.sql,
              highRisk: Boolean(s.highRisk),
              riskLabels: s.riskLabels ?? undefined,
            }))
          : undefined
      const isBatch = Boolean(batchStatements && batchStatements.length > 1)
      const contextInfo: ConfirmContextInfo = {
        database: confirmDb,
        ...(previousDatabase ? { previousDatabase } : {}),
        showSchema: hasSchemas || effectiveSearchPath !== undefined,
        schema: confirmSchema,
        schemaKnown: confirmSchemaKnown,
        ...(effectiveSearchPath !== undefined ? { effectiveSearchPath } : {}),
        ...(previousSearchPath !== undefined ? { previousSearchPath } : {}),
        contextChanged,
        isBatch,
        ...(isBatch ? { batchTotalCount: batchStatements?.length } : {}),
      }
      const conn = connStore.getConnection(tab.connectionId)
      const singlePreview = !isBatch
        ? rawBatch.length === 1
          ? rawBatch[0].sql
          : resp.highRiskStatements.map((r) => r.sql).join(';\n')
        : undefined
      const confirmed = await uiStore.requestConfirm({
        title: '生产环境高危 SQL 执行确认',
        message: `当前连接「${conn?.name ?? tab.connectionId}」已标记为生产环境，检测到以下高危语句，确认仍要继续执行吗？`,
        tone: 'danger',
        contextInfo,
        bullets: Array.from(new Set(resp.highRiskStatements.map((r) => r.label))),
        ...(singlePreview ? { codePreview: singlePreview } : {}),
        ...(batchStatements ? { batchStatements } : {}),
        confirmLabel: '确认在生产环境执行',
        cancelLabel: '取消执行',
      })
      const liveTab = findQueryTab(tabId)
      if (!liveTab) return
      if (!confirmed) {
        liveTab.noticeMessage = '已取消生产环境高危 SQL 执行'
        return
      }
      // Abort if the tab switched DB/Schema, reconnected, or started another op while the confirm dialog was open.
      if (
        !isQueryTabReady(liveTab) ||
        queryExecSeq[liveTab.id] !== initialSeq ||
        liveTab.database !== confirmDb ||
        liveTab.schemaKnown !== confirmSchemaKnown ||
        (liveTab.schemaKnown ? liveTab.schema : '') !== confirmSchema ||
        (confirmCtxVer > 0 && liveTab.contextVersion !== confirmCtxVer) ||
        (confirmEpoch > 0 && liveTab.sessionEpoch !== confirmEpoch)
      ) {
        uiStore.notify('warning', '目标上下文已变化', '确认期间当前标签页已切换数据库或 Schema，已取消本次高危 SQL 执行')
        return
      }
      const confirmedOutcome = await runRequest(confirmDb, confirmSchema, confirmCtxVer, resp.confirmToken)
      if (confirmedOutcome && findQueryTab(tabId) === liveTab && queryExecSeq[liveTab.id] === confirmedOutcome.seq) {
        applyExecutionResponse(liveTab, confirmedOutcome.resp, executedBufferSql, confirmedOutcome.connEpoch)
      }
      return
    }

    applyExecutionResponse(tab, resp, executedBufferSql, initialConnEpoch)
  }

  function clearQueryExplainState(tab: QueryTab) {
    queryExplainSeq[tab.id] = (queryExplainSeq[tab.id] ?? 0) + 1
    tab.explainLoading = false
    tab.explainResult = null
    tab.explainError = null
    if (tab.activeResultIdx === -2) {
      const firstResultIdx = tab.statements.findIndex((s) => s.isResultSet)
      tab.activeResultIdx = firstResultIdx >= 0 ? firstResultIdx : 0
    }
  }

  /**
   * Runs a plan-only EXPLAIN on Track A metadata connection for the active statement or selection.
   * Never mutates data and never disturbs an open Track B transaction on this QueryTab.
   */
  async function explainQuery(
    tabId: string,
    opts: { sqlOverride?: string; runMode: 'current' | 'all' | 'selection'; cursorOffset: number },
  ): Promise<ExplainResult | null> {
    const tab = findQueryTab(tabId)
    if (!tab || tab.explainLoading) return null

    const connStore = useConnectionsStore()
    const active = connStore.getActive(tab.connectionId)
    const conn = connStore.getConnection(tab.connectionId)
    const explainUnsupported = active
      ? active.capabilities.supportsExplain === false
      : conn?.driver === EngineType.EngineOracle
    if (explainUnsupported) {
      const err: AppError = {
        code: ErrorCode.ErrUnsupported,
        message: 'Oracle EXPLAIN PLAN 可能写入 PLAN_TABLE，受限查询模式已禁用',
        retrySafe: false,
      }
      tab.explainError = err
      tab.activeResultIdx = -2
      return null
    }

    const rawSql = opts.sqlOverride ?? tab.sql
    if (!rawSql.trim()) return null

    const reqConnEpoch = connStore.getConnectionEpoch(tab.connectionId)
    const reqDb = tab.database
    const reqSchema = tab.schema
    const reqSchemaExplicit = Boolean(tab.schemaExplicit)
    const effectiveExplainSchema = reqSchemaExplicit && tab.schemaKnown ? reqSchema : ''

    const seq = (queryExplainSeq[tab.id] ?? 0) + 1
    queryExplainSeq[tab.id] = seq
    tab.explainLoading = true
    tab.explainError = null
    tab.activeResultIdx = -2

    const isOwner = () => findQueryTab(tabId) === tab && queryExplainSeq[tab.id] === seq
    const canPublish = () =>
      isOwner() &&
      connStore.getConnectionEpoch(tab.connectionId) === reqConnEpoch &&
      tab.database === reqDb &&
      tab.schema === reqSchema &&
      Boolean(tab.schemaExplicit) === reqSchemaExplicit

    try {
      const res = await api.explainSQL({
        connectionId: tab.connectionId,
        tabId: tab.id,
        database: reqDb,
        schema: effectiveExplainSchema,
        sql: rawSql,
        cursorOffset: opts.cursorOffset,
        runMode: opts.runMode,
      })
      if (!canPublish()) return null
      tab.explainResult = markRaw(res)
      tab.explainError = null
      tab.activeResultIdx = -2
      return res
    } catch (err) {
      if (!canPublish()) return null
      tab.explainError = parseAppError(err)
      tab.activeResultIdx = -2
      return null
    } finally {
      if (isOwner()) {
        tab.explainLoading = false
      }
    }
  }

  /**
   * Pagination on editor SQL results strictly calls FetchResultPage against the Execute-Once snapshot.
   * NEVER re-runs the SQL statement!
   */
  async function fetchSnapshotPage(tabId: string, stmtIdx: number, page: number, pageSize?: number) {
    const tab = findQueryTab(tabId)
    if (!tab) return
    const stmt = tab.statements[stmtIdx]
    if (!stmt || !stmt.resultId) return

    stmt.pagingLoading = true
    stmt.snapshotExpired = false
    stmt.expiredMessage = undefined

    try {
      const resp = await api.fetchResultPage({
        resultId: stmt.resultId,
        page,
        pageSize: pageSize ?? stmt.pageSize ?? 200,
      })
      if (!resp) return
      stmt.columns = resp.columns ? markRaw(resp.columns) : null
      stmt.rows = resp.rows ? markRaw(resp.rows) : null
      stmt.page = resp.page
      stmt.pageSize = resp.pageSize
      stmt.totalBuffered = resp.totalBuffered
      stmt.hasMorePages = resp.hasMorePages
      stmt.truncatedByLimit = resp.truncatedByLimit
      stmt.limitReason = resp.limitReason
    } catch (err) {
      const appErr = parseAppError(err)
      if (appErr.code === ErrorCode.ErrResultExpired) {
        stmt.snapshotExpired = true
        stmt.expiredMessage = appErr.message
      } else {
        tab.bannerError = appErr
      }
    } finally {
      stmt.pagingLoading = false
    }
  }

  async function cancelQuery(tabId: string) {
    const tab = findQueryTab(tabId)
    if (!tab || !tab.running || !tab.activeExecId) return
    const connStore = useConnectionsStore()
    const uiStore = useUiStore()
    const supportsGracefulCancel = connStore.getActive(tab.connectionId)?.capabilities.supportsCancel !== false
    const targetExecId = tab.activeExecId
    const targetSeq = queryExecSeq[tab.id] ?? 0
    tab.cancelPending = true
    try {
      const res = await api.cancelExecution(tab.id, targetExecId)
      if (findQueryTab(tabId) !== tab) return
      if (res.status === 'session_lost') {
        if (tab.activeExecId && tab.activeExecId !== targetExecId) {
          return
        }
        const isUnknown = res.sessionState === SessionState.SessionCommitUnknown
        const banner: AppError = {
          code: isUnknown ? ErrorCode.ErrCommitOutcomeUnknown : ErrorCode.ErrSessionLost,
          message:
            res.message ||
            (supportsGracefulCancel
              ? '取消未获确认，原会话已标记结束，请重新连接'
              : '已中断当前语句并断开该标签物理会话，请显式重新连接'),
          retrySafe: false,
          sessionState: res.sessionState || SessionState.SessionLost,
          sessionEpoch: res.sessionEpoch,
        }
        const accepted = applySessionState(tab, res.sessionState || SessionState.SessionLost, res.sessionEpoch, {
          sessionBannerError: banner,
        })
        if (!accepted) {
          return
        }
        // Only non-graceful drivers (e.g. Oracle) close the physical connection inside CancelExecution
        // before replying session_lost. Graceful-cancel engines that failed to send cancel still hold
        // execMu until the statement ends or the operator triggers Force Disconnect, so keep running/
        // cancelPending intact on those engines.
        if (!supportsGracefulCancel) {
          if (tab.activeExecId === targetExecId && (queryExecSeq[tab.id] ?? 0) === targetSeq) {
            queryExecSeq[tab.id] = targetSeq + 1
            tab.running = false
            tab.activeExecId = ''
            tab.cancelPending = false
            tab.noticeMessage = ''
          } else if (!tab.activeExecId) {
            tab.cancelPending = false
          }
        }
        uiStore.notify(
          'warning',
          supportsGracefulCancel ? '取消未获确认，原会话已标记结束' : '已中断查询并断开该标签会话',
          res.message,
        )
        return
      }
      if (res.sessionState) {
        applySessionState(tab, res.sessionState, res.sessionEpoch)
      }
      if (tab.activeExecId !== targetExecId || (queryExecSeq[tab.id] ?? 0) !== targetSeq) {
        return
      }
      tab.noticeMessage = res.message
      if (res.status === 'noop') {
        tab.cancelPending = false
      }
    } catch (err) {
      if (findQueryTab(tabId) !== tab || tab.activeExecId !== targetExecId || (queryExecSeq[tab.id] ?? 0) !== targetSeq) {
        return
      }
      const appErr = parseAppError(err)
      tab.cancelPending = false
      uiStore.notify('error', supportsGracefulCancel ? '发送取消指令失败' : '中断查询失败', appErr.message)
    }
  }

  async function forceAbortQuery(tabId: string) {
    const tab = findQueryTab(tabId)
    if (!tab) return
    const uiStore = useUiStore()
    const startEpoch = tab.sessionEpoch
    const startExecId = tab.activeExecId
    const startSeq = queryExecSeq[tab.id] ?? 0
    const isStillTarget = () =>
      findQueryTab(tabId) === tab &&
      tab.sessionEpoch === startEpoch &&
      tab.activeExecId === startExecId &&
      (queryExecSeq[tab.id] ?? 0) === startSeq
    try {
      const info = await api.forceAbortSession(tab.id)
      if (findQueryTab(tabId) !== tab) return
      const isUnknown = info.sessionState === SessionState.SessionCommitUnknown
      const banner: AppError = isUnknown
        ? {
            code: ErrorCode.ErrCommitOutcomeUnknown,
            message: '写入或提交结果仍未知，请先核对数据库实际数据并显式重新连接，切勿直接重试',
            retrySafe: false,
            sessionState: SessionState.SessionCommitUnknown,
            sessionEpoch: info.sessionEpoch,
          }
        : {
            code: ErrorCode.ErrSessionLost,
            message: '已强制中断当前物理连接，原会话的未提交事务与临时表已失效',
            retrySafe: false,
            sessionState: SessionState.SessionLost,
            sessionEpoch: info.sessionEpoch,
          }
      const accepted = applySessionState(tab, info.sessionState, info.sessionEpoch, { sessionBannerError: banner })
      if (!accepted) {
        return
      }
      if (tab.running || tab.activeExecId) {
        queryExecSeq[tab.id] = (queryExecSeq[tab.id] ?? 0) + 1
      }
      tab.running = false
      tab.activeExecId = ''
      tab.cancelPending = false
    } catch (err) {
      if (!isStillTarget()) return
      const appErr = parseAppError(err)
      const accepted = appErr.sessionState
        ? applySessionState(tab, appErr.sessionState, appErr.sessionEpoch, { sessionBannerError: appErr })
        : false
      if (!isSessionLevelError(appErr) && !isTerminalSessionState(tab.sessionState)) {
        tab.bannerError = appErr
      } else if (accepted) {
        tab.bannerError = appErr
      }
      uiStore.notify('error', '强制中断会话失败', appErr.message)
    } finally {
      if (findQueryTab(tabId) === tab && (!tab.running || isStillTarget())) {
        tab.cancelPending = false
      }
    }
  }

  async function reconnectQueryTab(tabId: string) {
    const tab = findQueryTab(tabId)
    if (!tab || tab.running || tab.pendingOp) return
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const connEpoch = connStore.getConnectionEpoch(tab.connectionId)
    const startSessionEpoch = tab.sessionEpoch
    const needsInitialOpen = !tab.sessionEstablished
    const requestedSchema = tab.desiredSchema || (tab.schemaKnown ? tab.schema : '')
    let openedThisAttempt = false

    tab.pendingOp = 'reconnecting'
    try {
      const outcome = await runWithSSHChallenges<TabSessionInfo>({
        run: async (secret) => {
          if (needsInitialOpen) {
            const info = secret
              ? await api.openTabSessionWithSSHSecret(
                  tab.id,
                  tab.connectionId,
                  tab.database,
                  requestedSchema,
                  secret.secret,
                  secret.saveSecret,
                )
              : await api.openTabSession(tab.id, tab.connectionId, tab.database, requestedSchema)
            openedThisAttempt = true
            return info
          }
          return secret
            ? api.reconnectTabSessionWithSSHSecret(tab.id, tab.database, requestedSchema, secret.secret, secret.saveSecret)
            : api.reconnectTabSession(tab.id, tab.database, requestedSchema)
        },
        isStillCurrent: () => Boolean(findQueryTab(tabId)) && connStore.getConnectionEpoch(tab.connectionId) === connEpoch,
        onTrustHostKey: (hostPort, algorithm, fingerprint) =>
          api.trustSSHHostKey(hostPort, algorithm, fingerprint),
        onCredentialSaved: () => {
          void connStore.loadConnections()
        },
      })

      if (!findQueryTab(tabId) || connStore.getConnectionEpoch(tab.connectionId) !== connEpoch) {
        if (openedThisAttempt) {
          await api.closeTab(tab.id).catch(() => {})
        }
        return
      }
      if (outcome.ok) {
        const info = outcome.value
        const active = connStore.getActive(tab.connectionId)
        const hasSchemas = Boolean(active?.capabilities.hasSchemas)
        if (openedThisAttempt) {
          tab.sessionEstablished = true
        }
        if (!canAcceptSessionState(tab, info.sessionState, info.sessionEpoch)) {
          return
        }
        if (hasSchemas && requestedSchema && (!info.currentSchemaKnown || info.currentSchema !== requestedSchema)) {
          // Wait for backend CloseTab to finish before releasing pendingOp so a subsequent Reconnect
          // opening a fresh session for tab.id can never race with a late closeTab call!
          await api.closeTab(tab.id).catch(() => {})
          tab.sessionEstablished = false
          tab.desiredSchema = requestedSchema
          tab.schema = ''
          tab.schemaKnown = false
          const mismatchErr: AppError = {
            code: ErrorCode.ErrSchemaChanged,
            message: `重连后未能进入 Schema「${requestedSchema}」(会话实际解析为「${info.currentSchema || '空'}」)`,
            retrySafe: false,
            sessionState: SessionState.SessionLost,
          }
          applySessionState(tab, SessionState.SessionLost, info.sessionEpoch || tab.sessionEpoch || undefined, {
            sessionBannerError: mismatchErr,
          })
          uiStore.notify('error', '重新连接失败', mismatchErr.message)
          return
        }
        if (!applySessionState(tab, info.sessionState, info.sessionEpoch, { clearBanner: true })) {
          return
        }
        tab.sessionEstablished = true
        tab.desiredSchema = ''
        applyQueryDatabaseFromInfo(
          tab,
          active?.capabilities.hasDatabases !== false,
          info.currentDb,
          info.currentDbKnown,
          tab.database,
        )
        applyQuerySchemaFromInfo(tab, hasSchemas, info.currentSchema, info.currentSchemaKnown, requestedSchema)
        if (info.contextVersion) {
          tab.contextVersion = info.contextVersion
        }
        tab.readOnly = info.readOnly
        tab.serverConnId = info.serverConnId || ''
        tab.serverService = info.serverService || active?.serverService || ''
        tab.serverPdb = info.serverPdb || active?.serverPdb || ''
        tab.transportMode = info.transportMode || active?.transportMode || ''
        tab.noticeMessage = '已建立全新物理会话'
        if (hasSchemas && tab.database) {
          void loadSchemaOptionsForTab(tab, hasSchemas, connEpoch)
        }
        if (needsInitialOpen) {
          if (findQueryTab(tabId) && connStore.getConnectionEpoch(tab.connectionId) === connEpoch) {
            if (shouldLoadCompletionCatalog(tab, active?.capabilities.hasDatabases !== false, hasSchemas)) {
              void schemaStore.loadCompletionCatalog(tab.connectionId, tab.database, tab.schema)
            }
          }
        }
        uiStore.notify('success', '已建立新会话', info.serverConnId ? `连接 ID: #${info.serverConnId}` : undefined)
        return
      }
      if (outcome.canceled || outcome.aborted) {
        return
      }
      if (outcome.error) {
        const appErr = outcome.error
        const hasFreshEpoch =
          typeof appErr.sessionEpoch === 'number' &&
          Number.isInteger(appErr.sessionEpoch) &&
          appErr.sessionEpoch >= tab.sessionEpoch
        const supersededByNewerTerminal =
          tab.sessionEpoch > startSessionEpoch && isTerminalSessionState(tab.sessionState) && !hasFreshEpoch
        if (!supersededByNewerTerminal) {
          if (!isSessionLevelError(appErr) || applySessionState(tab, appErr.sessionState, appErr.sessionEpoch)) {
            tab.bannerError = appErr
          }
        }
        uiStore.notify('error', '重新连接失败', appErr.message)
      }
    } finally {
      if (tab.pendingOp === 'reconnecting') {
        tab.pendingOp = ''
      }
    }
  }

  async function switchQueryDatabase(tabId: string, targetDb: string) {
    const tab = findQueryTab(tabId)
    if (!tab || !targetDb || !isQueryTabReady(tab)) return
    const connStore = useConnectionsStore()
    if (connStore.getActive(tab.connectionId)?.capabilities.fixedDatabase) return
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const connEpoch = connStore.getConnectionEpoch(tab.connectionId)
    tab.pendingOp = 'switching_db'
    try {
      const info = await api.switchTabDatabase(tab.id, targetDb)
      if (!connStore.isConnectionCurrent(tab.connectionId, connEpoch) || !findQueryTab(tabId)) {
        return
      }
      const active = connStore.getActive(tab.connectionId)
      const hasSchemas = Boolean(active?.capabilities.hasSchemas)
      const accepted = applySessionState(tab, info.sessionState, info.sessionEpoch, { clearBanner: true })
      if (!accepted) {
        return
      }
      tab.desiredSchema = ''
      tab.schemaExplicit = false
      applyQueryDatabaseFromInfo(
        tab,
        active?.capabilities.hasDatabases !== false,
        info.currentDb,
        info.currentDbKnown,
        targetDb,
      )
      applyQuerySchemaFromInfo(tab, hasSchemas, info.currentSchema, info.currentSchemaKnown)
      clearQueryExplainState(tab)
      if (info.contextVersion) {
        tab.contextVersion = info.contextVersion
      }
      tab.serverConnId = info.serverConnId || tab.serverConnId

      if (hasSchemas && tab.database) {
        void loadSchemaOptionsForTab(tab, true, connEpoch)
      }
      if (!connStore.isConnectionCurrent(tab.connectionId, connEpoch) || !findQueryTab(tabId)) {
        return
      }
      if (shouldLoadCompletionCatalog(tab, active?.capabilities.hasDatabases !== false, hasSchemas)) {
        void schemaStore.loadCompletionCatalog(tab.connectionId, tab.database, tab.schema)
      }
    } catch (err) {
      if (!connStore.isConnectionCurrent(tab.connectionId, connEpoch) || !findQueryTab(tabId)) {
        return
      }
      const appErr = parseAppError(err)
      const accepted = appErr.sessionState
        ? applySessionState(tab, appErr.sessionState, appErr.sessionEpoch, {
            sessionBannerError: isSessionLevelError(appErr) ? appErr : undefined,
          })
        : false
      if (!isSessionLevelError(appErr) && !isTerminalSessionState(tab.sessionState)) {
        tab.bannerError = appErr
        if (appErr.code === ErrorCode.ErrPlanInvalidated) {
          tab.database = ''
        }
      } else if (accepted) {
        tab.bannerError = appErr
        if (appErr.code === ErrorCode.ErrPlanInvalidated) {
          tab.database = ''
        }
      }
      uiStore.notify('warning', '切换数据库失败', appErr.message)
    } finally {
      if (tab.pendingOp === 'switching_db') {
        tab.pendingOp = ''
      }
    }
  }

  async function switchQuerySchema(tabId: string, targetSchema: string) {
    const tab = findQueryTab(tabId)
    if (!tab || !targetSchema || !isQueryTabReady(tab)) return
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const connEpoch = connStore.getConnectionEpoch(tab.connectionId)
    tab.pendingOp = 'switching_schema'
    try {
      const info = await api.switchTabSchema(tab.id, targetSchema)
      if (!connStore.isConnectionCurrent(tab.connectionId, connEpoch) || !findQueryTab(tabId)) {
        return
      }
      const active = connStore.getActive(tab.connectionId)
      const hasSchemas = Boolean(active?.capabilities.hasSchemas)
      if (!canAcceptSessionState(tab, info.sessionState, info.sessionEpoch)) {
        return
      }
      if (info.contextVersion) {
        tab.contextVersion = info.contextVersion
      }
      if (hasSchemas && info.currentSchema !== targetSchema) {
        applyQuerySchemaFromInfo(tab, hasSchemas, info.currentSchema, info.currentSchemaKnown)
        const mismatchErr: AppError = {
          code: ErrorCode.ErrSchemaChanged,
          message: `未能切换至 Schema「${targetSchema}」(会话实际解析为「${info.currentSchema || '空'}」)`,
          retrySafe: false,
        }
        tab.bannerError = mismatchErr
        uiStore.notify('warning', '切换 Schema 失败', mismatchErr.message)
        return
      }
      if (!applySessionState(tab, info.sessionState, info.sessionEpoch, { clearBanner: true })) {
        return
      }
      tab.desiredSchema = ''
      tab.schemaExplicit = true
      applyQuerySchemaFromInfo(tab, hasSchemas, info.currentSchema, info.currentSchemaKnown, targetSchema)
      clearQueryExplainState(tab)
      if (shouldLoadCompletionCatalog(tab, active?.capabilities.hasDatabases !== false, hasSchemas)) {
        void schemaStore.loadCompletionCatalog(tab.connectionId, tab.database, tab.schema)
      }
    } catch (err) {
      if (!connStore.isConnectionCurrent(tab.connectionId, connEpoch) || !findQueryTab(tabId)) {
        return
      }
      const appErr = parseAppError(err)
      const accepted = appErr.sessionState
        ? applySessionState(tab, appErr.sessionState, appErr.sessionEpoch, {
            sessionBannerError: isSessionLevelError(appErr) ? appErr : undefined,
          })
        : false
      if (!isSessionLevelError(appErr) && !isTerminalSessionState(tab.sessionState)) {
        tab.bannerError = appErr
      } else if (accepted) {
        tab.bannerError = appErr
      }
      uiStore.notify('warning', '切换 Schema 失败', appErr.message)
    } finally {
      if (tab.pendingOp === 'switching_schema') {
        tab.pendingOp = ''
      }
    }
  }

  async function loadTabHistory(tabId: string) {
    const tab = findQueryTab(tabId)
    if (!tab) return
    try {
      tab.history = await api.listHistory(tab.connectionId, 80)
    } catch {
      tab.history = []
    }
  }

  async function closeTab(tabId: string, opts?: { confirmDirty?: boolean }) {
    const idx = tabs.value.findIndex((t) => t.id === tabId)
    if (idx < 0) return
    const tab = tabs.value[idx]
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    if (tab.kind === 'browse' && gridEdit.isSubmitting(tab.id)) {
      uiStore.notify('warning', '该表有变更正在提交中', '请等待当前提交结果返回后再关闭标签页')
      return
    }
    if (tab.kind === 'designer' && tab.applying) {
      uiStore.notify('warning', '表结构变更正在执行中', '请等待当前迁移执行结果返回后再关闭标签页')
      return
    }

    if (opts?.confirmDirty && tab.kind === 'query' && isQueryTabDirty(tab)) {
      const msg = tab.running
        ? `标签「${tab.title}」正在执行查询，关闭将立即释放物理连接并中止执行，确认关闭吗？`
        : `标签「${tab.title}」包含尚未执行的修改内容，关闭将同步释放其物理连接与结果快照，确认关闭吗？`
      const ok = await uiStore.requestConfirm({
        title: '关闭查询标签',
        message: msg,
        tone: tab.running ? 'danger' : 'warning',
        confirmLabel: '关闭标签',
        cancelLabel: '保留',
      })
      if (!ok) return
    } else if (opts?.confirmDirty && tab.kind === 'browse' && gridEdit.isCommitUnknown(tab.id)) {
      const ok = await uiStore.requestConfirm({
        title: '关闭待核对的表格标签',
        message: `表「${tab.title}」上一批提交结果未知且尚未确认核对。关闭标签将清除此页的冻结变更摘要 (不会改变数据库实际结果)，确认关闭吗？`,
        tone: 'danger',
        confirmLabel: '仍要关闭',
        cancelLabel: '保留核对',
      })
      if (!ok) return
    } else if (opts?.confirmDirty && tab.kind === 'browse' && gridEdit.hasChanges(tab.id)) {
      const ok = await confirmDiscardBrowseDrafts(tab.id, '关闭标签页')
      if (!ok) return
    } else if (
      opts?.confirmDirty &&
      tab.kind === 'overview' &&
      useTransferStore().hasActiveTransfersForScope(tab.connectionId, tab.database)
    ) {
      const ok = await uiStore.requestConfirm({
        title: '关闭含运行中 SQL 传输的库总览标签',
        message: `当前数据库「${tab.title}」仍有运行中的 SQL 导入或导出任务，关闭总览标签不会自动中止传输任务，确认关闭标签页吗？`,
        tone: 'warning',
        confirmLabel: '关闭标签',
        cancelLabel: '保留',
      })
      if (!ok) return
    } else if (opts?.confirmDirty && tab.kind === 'designer' && tab.hasUnknownOutcome) {
      const ok = await uiStore.requestConfirm({
        title: '关闭含结果未知变更的表设计标签',
        message: `表设计标签「${tab.title}」存在结果未知的结构变更尚未完成核实。关闭标签将丢失本地保留的草稿、执行报告与同端点核实入口 (不会改变数据库实际结果)，确认关闭吗？`,
        tone: 'danger',
        confirmLabel: '仍要关闭',
        cancelLabel: '保留核实',
      })
      if (!ok) return
    } else if (opts?.confirmDirty && tab.kind === 'designer' && tab.dirty) {
      const ok = await uiStore.requestConfirm({
        title: '关闭未保存的表设计标签',
        message: `表设计标签「${tab.title}」存在尚未应用的结构修改草稿，关闭后草稿将丢失，确认关闭吗？`,
        tone: 'warning',
        confirmLabel: '放弃草稿并关闭',
        cancelLabel: '保留',
      })
      if (!ok) return
    }

    const currentIdx = tabs.value.findIndex((t) => t.id === tabId)
    if (currentIdx < 0) return
    if (tab.kind === 'browse' && gridEdit.isSubmitting(tab.id)) return
    if (tab.kind === 'designer' && tab.applying) return
    tabs.value.splice(currentIdx, 1)

    if (activeTabId.value === tabId) {
      const next = tabs.value[currentIdx] || tabs.value[currentIdx - 1]
      activeTabId.value = next ? next.id : ''
      uiStore.closeInspector()
      gridEdit.closeCellEditor(tabId)
    }
    if (uiStore.changePlanTabId === tabId) {
      uiStore.closeChangePlanModal()
    }

    // Release dedicated physical connection + ResultBuffer snapshots or local grid drafts
    if (tab.kind === 'query') {
      delete queryExecSeq[tab.id]
      delete queryExplainSeq[tab.id]
      try {
        await api.closeTab(tab.id)
      } catch {
        // ignore close errors on already-closed sessions
      }
    } else if (tab.kind === 'browse') {
      delete browseLoadSeq[tab.id]
      gridEdit.clearTab(tab.id)
    } else if (tab.kind === 'overview') {
      delete overviewTabOpSeq[tab.id]
    }
  }

  // --- Database Management Overview Tab (PR #10) ---

  function computeOverviewTitle(connectionId: string, database: string, schema: string): string {
    const connStore = useConnectionsStore()
    const active = connStore.getActive(connectionId)
    const conn = connStore.getConnection(connectionId)
    if (active && !active.capabilities.hasDatabases) {
      return conn?.name || database || '数据库总览'
    }
    if (active?.capabilities.hasSchemas && schema) {
      return `${database}.${schema}`
    }
    return database || conn?.name || '数据库总览'
  }

  // How many loads of one schema list an overview open waits for when SQL DDL keeps superseding them.
  const OVERVIEW_SCHEMA_TAKEOVERS = 3

  // Monotonic per-OverviewTab operation sequence shared by refresh, retry, sidebar reuse, and schema dropdown
  // selection so an older in-flight refresh can never overwrite a newer schema choice or emit duplicate notices.
  const overviewTabOpSeq: Record<string, number> = {}
  function nextOverviewOpSeq(tabId: string): number {
    const next = (overviewTabOpSeq[tabId] ?? 0) + 1
    overviewTabOpSeq[tabId] = next
    return next
  }
  function isOverviewOpCurrent(tabId: string, seq: number): boolean {
    return overviewTabOpSeq[tabId] === seq
  }

  type SettledSchemas = { ok: true; schemas: string[] } | { ok: false } | null

  function resolveConfirmedSchema(
    schemas: string[],
    desired: string,
    schemaStore: ReturnType<typeof useSchemaStore>,
  ): string {
    if (desired) {
      // Never silently switch away from a schema the user explicitly selected or was viewing.
      return schemas.includes(desired) ? desired : ''
    }
    // Only an initial open from a database node with no target schema picks the default schema.
    return schemaStore.resolveDefaultSchema(schemas)
  }

  /**
   * Resolves the schema list an overview opens or refreshes with when it is not simply fresh in cache. A forced
   * reload after SQL DDL supersedes an earlier load, which then returns null: while the caller is still wanted,
   * wait for the latest load of the same list (its success or failure). Returns null once no longer wanted
   * (another selection, a newer operation on the same tab, connection changed, or database evicted),
   * { ok: false } after reporting a real failure once, and { ok: true, schemas } only on a confirmed fresh list.
   */
  async function settleOverviewSchemas(
    connectionId: string,
    db: string,
    stillWanted: () => boolean,
  ): Promise<SettledSchemas> {
    const schemaStore = useSchemaStore()
    const dKey = schemaStore.dbKey(connectionId, db)
    let waitedSeq = 0
    const reportFailure = (seq: number, err: unknown): { ok: false } => {
      schemaStore.notifySchemaLoadFailureOnce(connectionId, db, seq, err)
      return { ok: false }
    }
    for (let attempt = 0; attempt < OVERVIEW_SCHEMA_TAKEOVERS; attempt++) {
      let list: string[] | null = null
      try {
        const inflight = schemaStore.pendingSchemas(connectionId, db)
        let pendingPromise: Promise<string[] | null> | null = null
        if (inflight) {
          waitedSeq = schemaStore.getSchemaSeq(connectionId, db)
          pendingPromise = inflight
        } else {
          if (waitedSeq > 0) {
            const latestErr = schemaStore.getLatestSchemaFailure(connectionId, db, waitedSeq)
            if (latestErr !== undefined) {
              return stillWanted() ? reportFailure(latestErr.seq, latestErr.err) : null
            }
          }
          if (schemaStore.hasFreshSchemas(connectionId, db)) {
            list = schemaStore.schemasMap[dKey]
          } else {
            pendingPromise = schemaStore.loadSchemas(connectionId, db, true)
            waitedSeq = schemaStore.getSchemaSeq(connectionId, db)
          }
        }
        if (pendingPromise) {
          const race = await schemaStore.awaitSchemaLoad(connectionId, db, pendingPromise, waitedSeq)
          if (!stillWanted()) return null
          if (race.kind === 'err') {
            throw race.err
          }
          if (race.kind === 'wakeup') {
            if (schemaStore.hasFreshSchemas(connectionId, db)) {
              return { ok: true, schemas: schemaStore.schemasMap[dKey] }
            }
            const latestErr = waitedSeq > 0 ? schemaStore.getLatestSchemaFailure(connectionId, db, waitedSeq) : undefined
            if (latestErr !== undefined) {
              return reportFailure(latestErr.seq, latestErr.err)
            }
            continue
          }
          list = race.list
        }
      } catch (err) {
        if (!stillWanted()) return null
        if (schemaStore.pendingSchemas(connectionId, db)) continue
        const latestErr = waitedSeq > 0 ? schemaStore.getLatestSchemaFailure(connectionId, db, waitedSeq) : undefined
        if (latestErr !== undefined) return reportFailure(latestErr.seq, latestErr.err)
        if (schemaStore.hasFreshSchemas(connectionId, db)) return { ok: true, schemas: schemaStore.schemasMap[dKey] }
        return reportFailure(waitedSeq, err)
      }
      if (!stillWanted()) return null
      if (list !== null) return { ok: true, schemas: list }
      // That load was superseded by a newer one of the same list: follow the newer load's success or failure.
    }
    // Superseded again and again without settling: leave schema unconfirmed rather than reading the wrong scope.
    return { ok: false }
  }

  /**
   * Unified handler invoked by schemaStore whenever one or more schemas are confirmed disappeared,
   * replaced under the same name (PG Schema OID changed), or directly mutated by SQL Schema DDL:
   * - OverviewTabs on those schemas enter unconfirmed state (preserving desiredSchema);
   * - BrowseTabs on those schemas are marked stale (canceling in-flight reads, closing cell editors,
   *   locking edits/preview/submit while preserving drafts);
   * - Any BrowseTab with an active commit-unknown batch keeps its frozen summary and marks the
   *   original target invalidated so automatic same-target verification is disabled.
   */
  function handleInvalidatedSchemas(connId: string, db: string, invalidatedSchemas: Set<string>, reason: string) {
    if (invalidatedSchemas.size === 0) return
    const gridEdit = useGridEditStore()
    for (const tab of tabs.value) {
      if (tab.connectionId !== connId || tab.database !== db) continue
      if (tab.kind === 'overview') {
        if (tab.schema && invalidatedSchemas.has(tab.schema)) {
          if (!tab.desiredSchema) {
            tab.desiredSchema = tab.schema
          }
          tab.schema = ''
          tab.title = computeOverviewTitle(connId, db, '')
        }
      } else if (tab.kind === 'browse') {
        if (tab.schema && invalidatedSchemas.has(tab.schema)) {
          markBrowseTabStale(tab.id, reason)
          if (gridEdit.isCommitUnknown(tab.id)) {
            gridEdit.invalidateCommitUnknownTarget(tab.id, reason)
          }
        }
      }
    }
  }

  /**
   * Immediately moves any open OverviewTab on (connId, db) whose active schema disappeared from the latest
   * confirmed schema list into unconfirmed state (preserving desiredSchema so UI prompts the user to re-select),
   * and marks any open BrowseTab targeting an absent schema stale so old drafts/views cannot submit to it.
   */
  function reconcileOverviewTabsForSchemas(connId: string, db: string, validSchemas: string[]) {
    const validSet = new Set(validSchemas)
    const gridEdit = useGridEditStore()
    const absentReason = '目录已确认所属 Schema 不再存在，原页数据与未提交草稿需重新核对后读取'
    for (const tab of tabs.value) {
      if (tab.connectionId !== connId || tab.database !== db) continue
      if (tab.kind === 'overview') {
        if (tab.schema && !validSet.has(tab.schema)) {
          if (!tab.desiredSchema) {
            tab.desiredSchema = tab.schema
          }
          tab.schema = ''
          tab.title = computeOverviewTitle(connId, db, '')
        }
      } else if (tab.kind === 'browse') {
        if (tab.schema && !validSet.has(tab.schema)) {
          if (!tab.staleConnectionNotice) {
            markBrowseTabStale(tab.id, absentReason)
          }
          if (gridEdit.isCommitUnknown(tab.id)) {
            gridEdit.invalidateCommitUnknownTarget(tab.id, absentReason)
          }
        }
      }
    }
  }

  function isSchemaConfirmedInCatalog(connectionId: string, database: string, schema: string): boolean {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const active = connStore.getActive(connectionId)
    if (!active?.capabilities.hasSchemas) return true
    const effectiveDb = schemaStore.resolveEffectiveDatabase(connectionId, database)
    if (!effectiveDb || !schema) return false
    if (!schemaStore.hasFreshSchemas(connectionId, effectiveDb)) return false
    const fresh = schemaStore.schemasMap[schemaStore.dbKey(connectionId, effectiveDb)] ?? []
    return fresh.includes(schema)
  }

  /**
   * Single source of truth for whether an OverviewTab currently has a confirmed query target.
   * For schema-bearing engines (PostgreSQL), returns null whenever the schema list failed to load,
   * is not fresh, or no longer contains tab.schema — never silently falling back to 'public'.
   */
  function getConfirmedQueryTarget(tab: OverviewTab): { database: string; schema: string } | null {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const active = connStore.getActive(tab.connectionId)
    const effectiveDb = schemaStore.resolveEffectiveDatabase(tab.connectionId, tab.database)
    if (!active?.capabilities.hasSchemas) {
      return { database: effectiveDb, schema: '' }
    }
    if (!tab.schema || !isSchemaConfirmedInCatalog(tab.connectionId, effectiveDb, tab.schema)) {
      return null
    }
    return { database: effectiveDb, schema: tab.schema }
  }

  function notifySchemaReselectRequired(detail?: string) {
    useUiStore().notify(
      'warning',
      '请先重新选择有效的 Schema',
      detail || '当前库的 Schema 列表尚未确认或原 Schema 已失效，请先重新选择 Schema 后再新建查询',
    )
  }

  async function openDatabaseOverview(
    connectionId: string,
    database = '',
    schema = '',
  ): Promise<OverviewTab | null> {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    if (connStore.isPendingTeardown(connectionId)) {
      return null
    }
    const openToken = ++overviewOpenSeq
    const isLatestSelection = () => overviewOpenSeq === openToken

    let active = connStore.getActive(connectionId)
    if (!active) {
      const connected = await connStore.connect(connectionId)
      if (!connected || !isLatestSelection()) return null
      active = connected
    }

    if (active.capabilities.viewDefinitionsOnly) {
      useUiStore().notify('info', '请在对象树中选择视图以查看声明')
      return null
    }
    const connEpoch = connStore.getConnectionEpoch(connectionId)
    const targetDb = schemaStore.resolveEffectiveDatabase(connectionId, database)
    const capturedEvictSeq = schemaStore.getDatabaseEvictSeq(connectionId, targetDb)

    const findMatchingOverview = () =>
      tabs.value.find(
        (t): t is OverviewTab =>
          t.kind === 'overview' &&
          t.connectionId === connectionId &&
          (active && !active.capabilities.hasDatabases ? true : t.database === targetDb),
      )

    // If an overview tab for this database already exists, immediately record any explicit requested schema and
    // claim the latest per-tab opSeq BEFORE awaiting loadSchemas. That way an immediate F5 / toolbar refresh /
    // retry reads the new target instead of reverting to the previous schema, while any older in-flight refresh
    // is superseded.
    const existingBefore = findMatchingOverview()
    const boundTabId = existingBefore?.id ?? null
    const boundOpSeq = boundTabId ? nextOverviewOpSeq(boundTabId) : 0
    if (existingBefore && active.capabilities.hasSchemas && schema) {
      existingBefore.desiredSchema = schema
      if (existingBefore.schema !== schema) {
        existingBefore.schema = ''
        existingBefore.title = computeOverviewTitle(connectionId, existingBefore.database, '')
      }
    }

    // Separate "should this open still confirm an existing tab's schema in the background?" from
    // "should this open take focus?". Switching to another tab bumps overviewOpenSeq (blocking focus steal),
    // but an existing tab whose opSeq is still current MUST still finish confirming its selected schema.
    const isTabOpStillWanted = () =>
      connStore.isConnectionCurrent(connectionId, connEpoch) &&
      schemaStore.getDatabaseEvictSeq(connectionId, targetDb) === capturedEvictSeq &&
      (boundTabId !== null
        ? Boolean(findOverviewTab(boundTabId)) && isOverviewOpCurrent(boundTabId, boundOpSeq)
        : isLatestSelection())

    const hasSchemas = Boolean(active.capabilities.hasSchemas)
    let settledSchemas: { ok: true; schemas: string[] } | { ok: false } = { ok: true, schemas: [] }

    if (hasSchemas && targetDb) {
      // Use the cached list directly only while it is fresh and no reload of it is in flight.
      const settled: SettledSchemas = schemaStore.hasFreshSchemas(connectionId, targetDb)
        ? { ok: true, schemas: schemaStore.schemasMap[schemaStore.dbKey(connectionId, targetDb)] }
        : await settleOverviewSchemas(connectionId, targetDb, isTabOpStillWanted)
      if (settled === null || !isTabOpStillWanted()) {
        return null
      }
      settledSchemas = settled
    }

    if (!isTabOpStillWanted()) {
      return null
    }

    const existing = boundTabId !== null ? findOverviewTab(boundTabId) : findMatchingOverview()

    if (existing) {
      if (boundTabId !== existing.id) {
        nextOverviewOpSeq(existing.id)
      }
      if (hasSchemas) {
        const desired = schema || existing.desiredSchema || existing.schema
        const nextSchema = settledSchemas.ok
          ? resolveConfirmedSchema(settledSchemas.schemas, desired, schemaStore)
          : ''
        existing.desiredSchema = desired || nextSchema
        existing.schema = nextSchema
        existing.title = computeOverviewTitle(connectionId, existing.database, nextSchema)
      }
      // Only steal focus if the user has not explicitly navigated to another tab while schemas were loading.
      if (isLatestSelection()) {
        setActiveTab(existing.id)
      }
      // For schema-bearing engines, load objects ONLY when the current schema was confirmed in the latest list.
      if (!hasSchemas || existing.schema) {
        const oKey = schemaStore.objKey(connectionId, existing.database, existing.schema)
        if (!schemaStore.objectsMap[oKey]?.loaded) {
          void schemaStore.loadObjects(connectionId, existing.database, existing.schema).catch(() => {})
        }
      }
      return existing
    }

    if (!isLatestSelection() || connStore.isPendingTeardown(connectionId)) {
      return null
    }

    const desiredSchema = hasSchemas ? schema : ''
    const targetSchema = hasSchemas
      ? settledSchemas.ok
        ? resolveConfirmedSchema(settledSchemas.schemas, desiredSchema, schemaStore)
        : ''
      : ''

    const tab: OverviewTab = reactive({
      id: makeId('overview'),
      kind: 'overview',
      title: computeOverviewTitle(connectionId, targetDb, targetSchema),
      connectionId,
      database: targetDb,
      schema: targetSchema,
      desiredSchema: hasSchemas ? (desiredSchema || targetSchema) : '',
      activeSection: 'tables',
      searchQuery: '',
    })
    nextOverviewOpSeq(tab.id)
    tabs.value.push(tab)
    setActiveTab(tab.id)

    if (!hasSchemas || tab.schema) {
      const oKey = schemaStore.objKey(connectionId, tab.database, tab.schema)
      if (!schemaStore.objectsMap[oKey]?.loaded) {
        void schemaStore.loadObjects(connectionId, tab.database, tab.schema).catch(() => {})
      }
    }
    return tab
  }

  /**
   * Refreshes an open database overview using the exact same schema-confirmation rule and per-tab opSeq as
   * openDatabaseOverview and setOverviewSchema (shared by toolbar refresh, retry button, and F5 shortcut).
   * Preserves desiredSchema across failed refreshes so retrying restores the user's chosen schema instead of
   * switching to public, and stops silently whenever a newer refresh or schema switch has taken over the tab.
   */
  async function refreshOverviewTab(tabId: string): Promise<boolean> {
    const tab = findOverviewTab(tabId)
    if (!tab) return false
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const active = connStore.getActive(tab.connectionId)
    if (!active) return false

    const connId = tab.connectionId
    const db = tab.database
    const connEpoch = connStore.getConnectionEpoch(connId)
    const capturedEvictSeq = schemaStore.getDatabaseEvictSeq(connId, db)
    const opSeq = nextOverviewOpSeq(tabId)
    const isStillValid = () => {
      const live = findOverviewTab(tabId)
      return (
        Boolean(live) &&
        isOverviewOpCurrent(tabId, opSeq) &&
        connStore.isConnectionCurrent(connId, connEpoch) &&
        schemaStore.getDatabaseEvictSeq(connId, db) === capturedEvictSeq
      )
    }

    if (active.capabilities.hasSchemas && db) {
      const desired = tab.desiredSchema || tab.schema
      void schemaStore.loadSchemas(connId, db, true).catch(() => {})
      const settled = await settleOverviewSchemas(connId, db, isStillValid)
      const live = findOverviewTab(tabId)
      if (!live || settled === null || !isStillValid()) return false
      if (!settled.ok) {
        live.desiredSchema = desired
        live.schema = ''
        live.title = computeOverviewTitle(connId, db, '')
        return false
      }
      const confirmed = resolveConfirmedSchema(settled.schemas, desired, schemaStore)
      live.desiredSchema = desired || confirmed
      live.schema = confirmed
      live.title = computeOverviewTitle(connId, db, confirmed)
      if (!confirmed) return false
      await schemaStore.loadObjects(connId, db, confirmed, true).catch(() => {})
      return isStillValid()
    }

    await schemaStore.loadObjects(connId, db, '', true).catch(() => {})
    return isStillValid()
  }

  function setOverviewSchema(tabId: string, schema: string) {
    const tab = findOverviewTab(tabId)
    if (!tab || !schema) return
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    if (connStore.getActive(tab.connectionId)?.capabilities.hasSchemas) {
      if (!schemaStore.hasFreshSchemas(tab.connectionId, tab.database)) return
      const fresh = schemaStore.schemasMap[schemaStore.dbKey(tab.connectionId, tab.database)] ?? []
      if (!fresh.includes(schema)) return
    }
    if (tab.schema === schema && tab.desiredSchema === schema) return
    nextOverviewOpSeq(tabId)
    tab.desiredSchema = schema
    tab.schema = schema
    tab.title = computeOverviewTitle(tab.connectionId, tab.database, tab.schema)
    const oKey = schemaStore.objKey(tab.connectionId, tab.database, tab.schema)
    if (!schemaStore.objectsMap[oKey]?.loaded) {
      void schemaStore.loadObjects(tab.connectionId, tab.database, tab.schema).catch(() => {})
    }
  }

  function setOverviewSection(tabId: string, section: OverviewTab['activeSection']) {
    const tab = findOverviewTab(tabId)
    if (!tab) return
    tab.activeSection = section
  }

  function setOverviewSearch(tabId: string, query: string) {
    const tab = findOverviewTab(tabId)
    if (!tab) return
    tab.searchQuery = query
  }

  function isSameDatabaseBrowseTab(tab: BrowseTab, connectionId: string, database: string): boolean {
    if (tab.connectionId !== connectionId) return false
    const active = useConnectionsStore().getActive(connectionId)
    if (active && !active.capabilities.hasDatabases) {
      return true
    }
    if (!database) return true
    return tab.database === database
  }

  /**
   * Checks open BrowseTabs that must block a cleanup execution:
   * - Only tabs actively submitting a grid write or holding an unresolved commit-unknown batch block cleanup.
   * - Ordinary uncommitted drafts do NOT block cleanup (they are preserved and marked stale if affected).
   * - When mayAffectOtherTables is true, ALL open BrowseTabs in the same database are checked.
   */
  function findBlockingBrowseTabsForCleanup(
    connectionId: string,
    database: string,
    schema: string,
    explicitTargets: string[],
    mayAffectOtherTables: boolean,
  ): { submitting: BrowseTab[]; commitUnknown: BrowseTab[] } {
    const gridEdit = useGridEditStore()
    const targetSet = new Set(explicitTargets)
    const submitting: BrowseTab[] = []
    const commitUnknown: BrowseTab[] = []

    for (const t of tabs.value) {
      if (t.kind !== 'browse') continue
      if (!isSameDatabaseBrowseTab(t, connectionId, database)) continue
      if (!mayAffectOtherTables && (t.schema !== schema || !targetSet.has(t.table))) {
        continue
      }
      if (gridEdit.isSubmitting(t.id)) {
        submitting.push(t)
      } else if (gridEdit.isCommitUnknown(t.id)) {
        commitUnknown.push(t)
      }
    }
    return { submitting, commitUnknown }
  }

  /**
   * Post-cleanup UI synchronization. Steps 1 and 2 update the tabs synchronously before this returns, so the
   * caller can publish its report right afterwards, while it still holds the cleanup lock. Tabs are matched by
   * name only, and another session may give a name to a new object at any time, so no tab is told what its name
   * leads to now. A tab only learns what the report knows happened to the original object, keeps its drafts, and
   * asks for a fresh read of the current object:
   * Step 1: Process explicit step.targets per five-state outcome (Applied / OutcomeUnknown). The original object of
   *         an applied DROP's own target, and of a target another step removed (step.cascaded, on a step of any
   *         outcome), is gone; a failed step that could not confirm targets (ERR_SCHEMA_CHANGED) names them in
   *         step.changedTargets and has the scope reloaded even when nothing was applied. droppedNotice is never
   *         set here. Other Failed / RolledBack / NotRun targets are NOT added to handledTabIds.
   * Step 2: If report.mayAffectOtherTables and any step reached Applied or OutcomeUnknown,
   *         mark ALL remaining open same-DB BrowseTabs (unselected tables AND explicit failed/not_run/rolled_back
   *         targets) as stale while preserving ordinary drafts and NEVER setting droppedNotice.
   * Step 3: When any step may have mutated metadata or found its target changed, reload cached schema objects &
   *         completion catalog in the background. The reload only updates caches; the returned promise resolves
   *         to the outcome per cache, with both skipped when nothing needed reloading.
   */
  function applyCleanupReport(
    connectionId: string,
    database: string,
    schema: string,
    report: MigrationReport,
  ): Promise<SchemaRefreshResult> {
    const gridEdit = useGridEditStore()
    const schemaStore = useSchemaStore()
    const handledTabIds = new Set<string>()
    let anyAppliedOrUnknown = false
    let anyTargetChanged = false

    const findMatchingTabs = (targetName: string): BrowseTab[] =>
      tabs.value.filter(
        (t): t is BrowseTab =>
          t.kind === 'browse' &&
          isSameDatabaseBrowseTab(t, connectionId, database) &&
          t.schema === schema &&
          t.table === targetName,
      )

    for (const step of report.stepResults ?? []) {
      // The backend allocated to this step the targets whose original object another step removed.
      const removedElsewhere = new Map((step.cascaded ?? []).map((c) => [c.target, c.byStep]))
      if (step.outcome === StepOutcome.StepApplied) {
        anyAppliedOrUnknown = true
        for (const targetName of step.targets ?? []) {
          if (removedElsewhere.has(targetName)) continue
          for (const tab of findMatchingTabs(targetName)) {
            handledTabIds.add(tab.id)
            if (report.action === CleanupAction.CleanupActionDrop) {
              markBrowseTabStale(
                tab.id,
                `「${targetName}」的原对象已在步骤 ${step.index + 1} 删除，当前对象需重新读取，已保留本地草稿。`,
              )
            } else {
              // Mark stale BEFORE auto-refreshing so if reload fails, stale rows remain locked from editing
              // until a fresh readback succeeds (which clears staleConnectionNotice atomically).
              markBrowseTabStale(
                tab.id,
                `表「${targetName}」已被清空，当前页数据已过期，请重新读取表数据后再编辑。`,
              )
              if (!gridEdit.hasChanges(tab.id) && !gridEdit.isCommitUnknown(tab.id) && !gridEdit.isSubmitting(tab.id)) {
                void refreshBrowseTab(tab.id, { force: true, reloadDetail: false })
              }
            }
          }
        }
      } else if (step.outcome === StepOutcome.StepOutcomeUnknown) {
        anyAppliedOrUnknown = true
        for (const targetName of step.targets ?? []) {
          for (const tab of findMatchingTabs(targetName)) {
            handledTabIds.add(tab.id)
            markBrowseTabStale(
              tab.id,
              `对「${targetName}」的清理操作结果未知，本地草稿已保留，请先核对数据库现状，切勿直接重试。`,
            )
          }
        }
      } else if (step.outcome === StepOutcome.StepFailed && step.errorCode === ErrorCode.ErrSchemaChanged) {
        // Reload the scope. For the names the step could not confirm, say only that, since a schema renamed away
        // and back leaves the original objects in place: their tabs keep their drafts and ask for a fresh read.
        // The step's other targets are as they were, a selected object another step expected to remove say.
        anyTargetChanged = true
        for (const targetName of step.changedTargets ?? []) {
          for (const tab of findMatchingTabs(targetName)) {
            handledTabIds.add(tab.id)
            markBrowseTabStale(
              tab.id,
              `清理时未能确认「${targetName}」仍是本次清理开始时的对象，当前对象需重新读取，已保留本地草稿。`,
            )
          }
        }
      }
      for (const [targetName, byStep] of removedElsewhere) {
        for (const tab of findMatchingTabs(targetName)) {
          handledTabIds.add(tab.id)
          markBrowseTabStale(
            tab.id,
            `「${targetName}」的原对象已随步骤 ${byStep + 1} 删除，当前对象需重新读取，已保留本地草稿。`,
          )
        }
      }
    }

    if (report.mayAffectOtherTables && anyAppliedOrUnknown) {
      for (const tab of tabs.value) {
        if (tab.kind !== 'browse') continue
        if (!isSameDatabaseBrowseTab(tab, connectionId, database)) continue
        if (handledTabIds.has(tab.id) || tab.droppedNotice) continue
        markBrowseTabStale(
          tab.id,
          '同库执行了可能波及其他表的清理操作，当前页数据可能已变化，已保留本地草稿，请重新读取表数据。',
        )
      }
    }

    if (!anyAppliedOrUnknown && !anyTargetChanged) {
      const skipped = { objects: 'skipped', catalog: 'skipped' } as const
      return Promise.resolve({ ...skipped, current: () => skipped })
    }
    const effectiveDb = schemaStore.resolveEffectiveDatabase(connectionId, database)
    if (anyAppliedOrUnknown && report.action === CleanupAction.CleanupActionDrop && report.mayAffectOtherTables) {
      schemaStore.invalidateDatabaseOtherSchemas(connectionId, effectiveDb, schema)
    }
    return schemaStore.refreshSchemaAfterDDL(connectionId, effectiveDb, schema, { reloadObjects: true })
  }

  /**
   * Applies the same browse-tab containment as applyCleanupReport's StepOutcomeUnknown branch when a
   * cleanup RPC rejects with an ambiguous/transport error that may have occurred after backend dispatch:
   * marks matching target browse tabs stale (preserving local drafts, never setting droppedNotice) and,
   * when mayAffectOtherTables is true, also marks all other open same-database browse tabs stale.
   */
  function markBrowseTabsUncertainForCleanup(
    connectionId: string,
    database: string,
    schema: string,
    targets: string[],
    mayAffectOtherTables: boolean,
  ) {
    const handledTabIds = new Set<string>()
    const targetSet = new Set(targets)
    for (const tab of tabs.value) {
      if (tab.kind !== 'browse') continue
      if (!isSameDatabaseBrowseTab(tab, connectionId, database)) continue
      if (tab.schema === schema && targetSet.has(tab.table)) {
        handledTabIds.add(tab.id)
        markBrowseTabStale(
          tab.id,
          `对「${tab.table}」的清理操作可能已派发但结果未知，本地草稿已保留，请先核对数据库现状，切勿直接重试。`,
        )
      }
    }
    if (mayAffectOtherTables) {
      for (const tab of tabs.value) {
        if (tab.kind !== 'browse') continue
        if (!isSameDatabaseBrowseTab(tab, connectionId, database)) continue
        if (handledTabIds.has(tab.id) || tab.droppedNotice) continue
        markBrowseTabStale(
          tab.id,
          '同库执行了可能波及其他表的清理操作且未收到明确报告，当前页数据可能已变化，已保留本地草稿，请重新读取表数据。',
        )
      }
    }
  }

  /**
   * Marks open browse tabs in sibling schemas of the same database stale (excluding excludeSchema)
   * when a cleanup with mayAffectOtherTables completes or rejects ambiguously after the initiating
   * schema itself was replaced, preserving refresh-before-edit protection on sibling schemas
   * without touching tabs opened against the replacement schema.
   */
  function markOtherSchemaBrowseTabsStaleForCleanup(
    connectionId: string,
    database: string,
    excludeSchema: string,
    notice: string,
  ) {
    if (!connectionId || !excludeSchema) return
    for (const tab of tabs.value) {
      if (tab.kind !== 'browse') continue
      if (!isSameDatabaseBrowseTab(tab, connectionId, database)) continue
      if (tab.schema === excludeSchema || tab.droppedNotice) continue
      markBrowseTabStale(tab.id, notice)
    }
  }

  /**
   * Opens or reuses a first-class Transparent Table Designer tab for creating a new table
   * (mode='create', table='') or altering an existing table (mode='alter', table='...').
   * Read-only connections are allowed to open the designer for inspection & SQL preview.
   */
  async function openTableDesigner(
    connectionId: string,
    database = '',
    schema = '',
    table = '',
  ): Promise<DesignerTab | null> {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    if (connStore.isPendingTeardown(connectionId)) {
      return null
    }
    let active = connStore.getActive(connectionId)
    if (!active) {
      const connected = await connStore.connect(connectionId)
      if (!connected) return null
      active = connected
    }
    if (active.capabilities.viewDefinitionsOnly) {
      uiStore.notify('info', '当前连接仅支持只读视图声明，不支持表设计器')
      return null
    }
    const effectiveDb = schemaStore.resolveEffectiveDatabase(connectionId, database)
    const connEpoch = connStore.getConnectionEpoch(connectionId)
    let effectiveSchema = schema
    if (active.capabilities.hasSchemas && !effectiveSchema) {
      const existingOverview = tabs.value.find(
        (t): t is OverviewTab =>
          t.kind === 'overview' && t.connectionId === connectionId && t.database === effectiveDb && Boolean(t.schema),
      )
      if (existingOverview?.schema) {
        effectiveSchema = existingOverview.schema
      } else {
        const dKey = schemaStore.dbKey(connectionId, effectiveDb)
        let dbSchemas = schemaStore.schemasMap[dKey]
        if (!dbSchemas || dbSchemas.length === 0) {
          try {
            const loaded = await schemaStore.loadSchemas(connectionId, effectiveDb)
            if (!connStore.isConnectionCurrent(connectionId, connEpoch)) {
              return null
            }
            dbSchemas = loaded ?? schemaStore.schemasMap[dKey] ?? []
          } catch (err) {
            if (!connStore.isConnectionCurrent(connectionId, connEpoch)) {
              return null
            }
            const appErr = parseAppError(err)
            uiStore.notify('warning', '请先选择有效的 Schema', appErr.message || '加载目标库 Schema 列表失败')
            return null
          }
        }
        effectiveSchema = schemaStore.resolveDefaultSchema(dbSchemas ?? [])
        if (!effectiveSchema) {
          uiStore.notify(
            'warning',
            '请先选择有效的 Schema',
            '目标库未返回可用的默认 Schema，请展开数据库并选择具体 Schema 后再新建表',
          )
          return null
        }
      }
    }
    const isCreate = table === '' || table.trim() === ''
    const targetTable = isCreate ? '' : table
    const mode: TableDesignMode = isCreate ? 'create' : 'alter'

    const existing = tabs.value.find(
      (t): t is DesignerTab =>
        t.kind === 'designer' &&
        t.mode === mode &&
        t.connectionId === connectionId &&
        (!active?.capabilities.hasDatabases ? true : t.database === effectiveDb) &&
        t.schema === effectiveSchema &&
        t.table === targetTable,
    )
    if (existing) {
      setActiveTab(existing.id)
      return existing
    }

    if (connStore.isPendingTeardown(connectionId)) {
      return null
    }
    const tab: DesignerTab = reactive({
      id: makeId('designer'),
      kind: 'designer',
      mode,
      title: mode === 'create' ? '新建表' : `设计表: ${targetTable}`,
      connectionId,
      database: effectiveDb,
      schema: effectiveSchema,
      table: targetTable,
      activeSection: 'columns',
      dirty: false,
      applying: false,
      hasUnknownOutcome: false,
      staleNotice: '',
      loadedConnEpoch: connStore.getConnectionEpoch(connectionId),
    })
    tabs.value.push(tab)
    setActiveTab(tab.id)
    return tab
  }

  function setDesignerTabState(
    tabId: string,
    patch: Partial<
      Pick<
        DesignerTab,
        'mode' | 'title' | 'table' | 'activeSection' | 'dirty' | 'applying' | 'hasUnknownOutcome' | 'staleNotice' | 'loadedConnEpoch'
      >
    >,
  ) {
    const tab = findDesignerTab(tabId)
    if (!tab) return
    if (patch.mode !== undefined) tab.mode = patch.mode
    if (patch.title !== undefined) tab.title = patch.title
    if (patch.table !== undefined) tab.table = patch.table
    if (patch.activeSection !== undefined) tab.activeSection = patch.activeSection
    if (patch.dirty !== undefined) tab.dirty = patch.dirty
    if (patch.applying !== undefined) tab.applying = patch.applying
    if (patch.hasUnknownOutcome !== undefined) tab.hasUnknownOutcome = patch.hasUnknownOutcome
    if (patch.staleNotice !== undefined) tab.staleNotice = patch.staleNotice
    if (patch.loadedConnEpoch !== undefined) tab.loadedConnEpoch = patch.loadedConnEpoch
  }

  /**
   * Synchronizes open BrowseTabs and schemaStore after a Table Designer migration finishes.
   * Marks affected BrowseTabs stale (preserving local drafts) and refreshes cached schema objects
   * whenever the migration succeeded, partially applied, or ended with an unknown outcome.
   */
  function applyTableDesignResult(
    connectionId: string,
    database: string,
    schema: string,
    opts: { originalTable?: string; newTable?: string; report: MigrationReport },
  ): Promise<SchemaRefreshResult> {
    const schemaStore = useSchemaStore()
    const { originalTable = '', newTable = '', report } = opts
    const anyAppliedOrUnknown =
      report.overallStatus === 'succeeded' ||
      report.overallStatus === 'partial_applied' ||
      report.overallStatus === 'outcome_unknown' ||
      report.requireInspectDdl ||
      (report.stepResults ?? []).some(
        (s) => s.outcome === StepOutcome.StepApplied || s.outcome === StepOutcome.StepOutcomeUnknown,
      )

    if (!anyAppliedOrUnknown) {
      const skipped = { objects: 'skipped', catalog: 'skipped' } as const
      return Promise.resolve({ ...skipped, current: () => skipped })
    }

    const targetNames = new Set<string>()
    if (originalTable) targetNames.add(originalTable)
    if (newTable) targetNames.add(newTable)

    const isUnknown = report.overallStatus === 'outcome_unknown' || report.requireInspectDdl
    const renamed = Boolean(originalTable && newTable && originalTable !== newTable)

    for (const t of tabs.value) {
      if (t.kind !== 'browse') continue
      if (!isSameDatabaseBrowseTab(t, connectionId, database)) continue
      const isDirectTarget = t.schema === schema && targetNames.has(t.table)
      if (!isDirectTarget && !report.mayAffectOtherTables) continue
      if (isUnknown) {
        markBrowseTabStale(
          t.id,
          `表「${t.table}」结构变更结果未知，本地草稿已保留，请先核对数据库现状后重新读取表数据。`,
        )
      } else if (renamed && t.table === originalTable) {
        markBrowseTabStale(
          t.id,
          `表「${originalTable}」已通过表设计器重命名为「${newTable}」，当前浏览页数据已过期，请重新读取或打开新表。`,
        )
      } else {
        markBrowseTabStale(
          t.id,
          `表「${t.table}」结构已通过表设计器更新，当前浏览页数据已过期，请重新读取表数据后再编辑。`,
        )
      }
    }

    const effectiveDb = schemaStore.resolveEffectiveDatabase(connectionId, database)
    return schemaStore.refreshSchemaAfterDDL(connectionId, effectiveDb, schema, { reloadObjects: true })
  }

  /**
   * Opens or reuses a read-only 5-engine Schema Diff workspace tab.
   */
  function openSchemaDiff(opts?: {
    sourceConnectionId?: string
    sourceDatabase?: string
    sourceSchema?: string
    targetConnectionId?: string
    targetDatabase?: string
    targetSchema?: string
  }): SchemaDiffTab {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const srcConnId = opts?.sourceConnectionId ?? ''
    const srcDb = srcConnId ? schemaStore.resolveEffectiveDatabase(srcConnId, opts?.sourceDatabase ?? '') : ''
    const srcSchema = opts?.sourceSchema ?? ''
    const tgtConnId = opts?.targetConnectionId ?? ''
    const tgtDb = tgtConnId ? schemaStore.resolveEffectiveDatabase(tgtConnId, opts?.targetDatabase ?? '') : ''
    const tgtSchema = opts?.targetSchema ?? ''

    const existing = tabs.value.find(
      (t): t is SchemaDiffTab =>
        t.kind === 'schema_diff' &&
        t.sourceConnectionId === srcConnId &&
        t.sourceDatabase === srcDb &&
        t.sourceSchema === srcSchema &&
        (!tgtConnId || (t.targetConnectionId === tgtConnId && t.targetDatabase === tgtDb && t.targetSchema === tgtSchema)),
    )
    if (existing) {
      setActiveTab(existing.id)
      return existing
    }

    const srcConn = srcConnId ? connStore.getConnection(srcConnId) : undefined
    const scopeLabel = [srcDb || srcConn?.name || '', srcSchema].filter(Boolean).join('.')
    const tab: SchemaDiffTab = reactive({
      id: makeId('schemadiff'),
      kind: 'schema_diff',
      title: scopeLabel ? `结构对比 · ${scopeLabel}` : '结构对比',
      connectionId: srcConnId,
      database: srcDb,
      schema: srcSchema,
      sourceConnectionId: srcConnId,
      sourceDatabase: srcDb,
      sourceSchema: srcSchema,
      targetConnectionId: tgtConnId,
      targetDatabase: tgtDb,
      targetSchema: tgtSchema,
    })
    tabs.value.push(tab)
    setActiveTab(tab.id)
    return tab
  }

  function setSchemaDiffTabState(
    tabId: string,
    patch: Partial<
      Pick<
        SchemaDiffTab,
        | 'title'
        | 'connectionId'
        | 'sourceConnectionId'
        | 'sourceDatabase'
        | 'sourceSchema'
        | 'targetConnectionId'
        | 'targetDatabase'
        | 'targetSchema'
      >
    >,
  ) {
    const tab = findSchemaDiffTab(tabId)
    if (!tab) return
    if (patch.title !== undefined) tab.title = patch.title
    if (patch.connectionId !== undefined) tab.connectionId = patch.connectionId
    if (patch.sourceConnectionId !== undefined) {
      tab.sourceConnectionId = patch.sourceConnectionId
      if (patch.connectionId === undefined) tab.connectionId = patch.sourceConnectionId
    }
    if (patch.sourceDatabase !== undefined) {
      tab.sourceDatabase = patch.sourceDatabase
      tab.database = patch.sourceDatabase
    }
    if (patch.sourceSchema !== undefined) {
      tab.sourceSchema = patch.sourceSchema
      tab.schema = patch.sourceSchema
    }
    if (patch.targetConnectionId !== undefined) tab.targetConnectionId = patch.targetConnectionId
    if (patch.targetDatabase !== undefined) tab.targetDatabase = patch.targetDatabase
    if (patch.targetSchema !== undefined) tab.targetSchema = patch.targetSchema
  }

  /**
   * Opens or reuses a read-only 5-engine Visual ER Diagram workspace tab for (connectionId, database, schema).
   */
  function openERDiagram(
    connectionId: string,
    database = '',
    schema = '',
  ): ERTab | null {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    if (!connectionId || connStore.isPendingTeardown(connectionId)) {
      return null
    }
    const active = connStore.getActive(connectionId)
    if (active?.capabilities.viewDefinitionsOnly) {
      return null
    }
    const conn = connStore.getConnection(connectionId)
    const effectiveDb = schemaStore.resolveEffectiveDatabase(
      connectionId,
      database || active?.currentDb || conn?.params.defaultDatabase || '',
    )
    const effectiveSchema = schema ?? ''

    const existing = tabs.value.find(
      (t): t is ERTab =>
        t.kind === 'er' &&
        t.connectionId === connectionId &&
        t.database === effectiveDb &&
        t.schema === effectiveSchema,
    )
    if (existing) {
      setActiveTab(existing.id)
      return existing
    }

    const scopeLabel = [effectiveDb || conn?.name || '', effectiveSchema].filter(Boolean).join('.')
    const tab: ERTab = reactive({
      id: makeId('er'),
      kind: 'er',
      title: scopeLabel ? `ER 图 · ${scopeLabel}` : 'ER 图',
      connectionId,
      database: effectiveDb,
      schema: effectiveSchema,
    })
    tabs.value.push(tab)
    setActiveTab(tab.id)
    return tab
  }

  function setERTabState(
    tabId: string,
    patch: Partial<Pick<ERTab, 'title' | 'database' | 'schema'>>,
  ) {
    const tab = findERTab(tabId)
    if (!tab) return
    if (patch.title !== undefined) tab.title = patch.title
    if (patch.database !== undefined) tab.database = patch.database
    if (patch.schema !== undefined) tab.schema = patch.schema
  }

  async function closeTabsByConnection(
    connectionId: string,
    opts?: { keepUnresolvedDesigner?: boolean },
  ): Promise<boolean> {
    // Atomic all-or-nothing guard: if any tab on this connection is currently applying/submitting,
    // reject immediately without closing ANY tab.
    if (hasSubmittingTabs(connectionId)) {
      return false
    }
    const shouldKeep = (t: WorkspaceTab) =>
      Boolean(opts?.keepUnresolvedDesigner && t.kind === 'designer' && t.hasUnknownOutcome)
    const toClose = tabs.value
      .filter((t) => t.connectionId === connectionId && !shouldKeep(t))
      .map((t) => t.id)
    for (const id of toClose) {
      await closeTab(id)
    }
    return !tabs.value.some((t) => t.connectionId === connectionId && !shouldKeep(t))
  }

  async function openOverviewQuery(tabId: string, objectName?: string): Promise<QueryTab | null> {
    const tab = findOverviewTab(tabId)
    if (!tab) return null
    const connStore = useConnectionsStore()
    if (connStore.isPendingTeardown(tab.connectionId)) return null
    let active = connStore.getActive(tab.connectionId)
    if (!active) {
      const connected = await connStore.connect(tab.connectionId)
      if (!connected) return null
      active = connected
      const liveTab = findOverviewTab(tabId)
      if (!liveTab) return null
      if (active.capabilities.hasSchemas) {
        const requestedSchema = liveTab.schema || liveTab.desiredSchema
        if (!requestedSchema) {
          notifySchemaReselectRequired()
          return null
        }
        const dialect = active.detectedType ?? connStore.getConnection(liveTab.connectionId)?.driver
        return openSchemaQuery(
          liveTab.connectionId,
          liveTab.database,
          requestedSchema,
          objectName ? buildQuickSelectSQL(requestedSchema, objectName, dialect) : '',
          objectName ? `查询 ${objectName}` : '',
        )
      }
    }
    const target = getConfirmedQueryTarget(tab)
    if (!target) {
      notifySchemaReselectRequired()
      return null
    }
    const explicitSchema = Boolean(target.schema)
    if (objectName) {
      const dialect = active.detectedType ?? connStore.getConnection(tab.connectionId)?.driver
      return openQueryTab(
        tab.connectionId,
        target.database,
        target.schema,
        buildQuickSelectSQL(target.schema, objectName, dialect),
        `查询 ${objectName}`,
        { explicitSchema },
      )
    }
    return openQueryTab(tab.connectionId, target.database, target.schema, '', '', { explicitSchema })
  }

  /**
   * Opens a query targeting an explicitly named schema (e.g. sidebar Schema node, table context menu,
   * or BrowseTab). Preserves the explicit schema across temporary disconnect/reconnect by connecting first
   * and re-confirming the schema in the latest fresh catalog before creating the physical session.
   */
  async function openSchemaQuery(
    connectionId: string,
    database: string,
    schema: string,
    initialSql = '',
    customTitle = '',
  ): Promise<QueryTab | null> {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    if (connStore.isPendingTeardown(connectionId)) return null
    let active = connStore.getActive(connectionId)
    if (!active) {
      const connected = await connStore.connect(connectionId)
      if (!connected) return null
      active = connected
    }
    const connEpoch = connStore.getConnectionEpoch(connectionId)
    const effectiveDb = schemaStore.resolveEffectiveDatabase(connectionId, database)
    if (active.capabilities.hasSchemas) {
      if (!schema) {
        notifySchemaReselectRequired()
        return null
      }
      if (!schemaStore.hasFreshSchemas(connectionId, effectiveDb)) {
        const capturedEvictSeq = schemaStore.getDatabaseEvictSeq(connectionId, effectiveDb)
        const stillValid = () =>
          connStore.isConnectionCurrent(connectionId, connEpoch) &&
          schemaStore.getDatabaseEvictSeq(connectionId, effectiveDb) === capturedEvictSeq
        const settled = await settleOverviewSchemas(connectionId, effectiveDb, stillValid)
        if (!settled || !settled.ok || !stillValid()) {
          return null
        }
      }
      if (!isSchemaConfirmedInCatalog(connectionId, effectiveDb, schema)) {
        notifySchemaReselectRequired()
        return null
      }
      return openQueryTab(connectionId, effectiveDb, schema, initialSql, customTitle, { explicitSchema: true })
    }
    return openQueryTab(connectionId, effectiveDb, '', initialSql, customTitle)
  }

  /**
   * Opens a query from a database node. If an OverviewTab for this database already exists, reuses its
   * confirmed target (blocking when unconfirmed rather than falling back to public). Otherwise opens
   * using the physical session's own default search_path (e.g. a PG role's default schema) without
   * forcing 'public'.
   */
  async function openDatabaseQuery(connectionId: string, database: string): Promise<QueryTab | null> {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    if (connStore.isPendingTeardown(connectionId)) return null
    let active = connStore.getActive(connectionId)
    if (!active) {
      const connected = await connStore.connect(connectionId)
      if (!connected) return null
      active = connected
    }
    const targetDb = schemaStore.resolveEffectiveDatabase(connectionId, database)
    if (!active.capabilities.hasSchemas) {
      return openQueryTab(connectionId, targetDb, '')
    }
    const existingOverview = tabs.value.find(
      (t): t is OverviewTab =>
        t.kind === 'overview' && t.connectionId === connectionId && t.database === targetDb,
    )
    if (existingOverview) {
      const target = getConfirmedQueryTarget(existingOverview)
      if (!target) {
        notifySchemaReselectRequired()
        return null
      }
      return openQueryTab(connectionId, target.database, target.schema, '', '', { explicitSchema: true })
    }
    // No overview tab exists for this database: honor the physical connection/role default search_path.
    return openQueryTab(connectionId, targetDb, '')
  }

  function openQuickQuery() {
    const connStore = useConnectionsStore()
    const uiStore = useUiStore()
    const tab = activeTab.value
    if (tab) {
      if (tab.kind === 'overview') {
        void openOverviewQuery(tab.id)
        return
      }
      if (tab.kind === 'schema_diff') {
        if (tab.sourceConnectionId) {
          if (tab.sourceSchema) {
            void openSchemaQuery(tab.sourceConnectionId, tab.sourceDatabase, tab.sourceSchema)
          } else {
            void openQueryTab(tab.sourceConnectionId, tab.sourceDatabase, '')
          }
          return
        }
      } else {
        if (tab.schema) {
          // Always delegate explicit-schema tabs through openSchemaQuery so even when `active` is temporarily
          // absent, we connect first, re-confirm the catalog, and preserve the explicit target schema.
          void openSchemaQuery(tab.connectionId, tab.database, tab.schema)
          return
        }
        const active = connStore.getActive(tab.connectionId)
        if (active?.capabilities.hasSchemas && tab.database && (tab.kind === 'browse' || tab.kind === 'designer')) {
          notifySchemaReselectRequired()
          return
        }
        void openQueryTab(tab.connectionId, tab.database, '')
        return
      }
    }
    const firstActive = Object.values(connStore.activeMap).find((conn) => !conn.capabilities.viewDefinitionsOnly)
    if (firstActive) {
      void openQueryTab(firstActive.connectionId)
      return
    }
    const firstSaved = connStore.connections.find(
      (conn) => !connStore.getActive(conn.id)?.capabilities.viewDefinitionsOnly,
    )
    if (firstSaved) {
      void openQueryTab(firstSaved.id)
      return
    }
    if (connStore.connections.length) {
      uiStore.notify('info', '请在对象树中选择视图以查看声明')
      return
    }
    uiStore.openNewConnectionModal()
  }

  return {
    tabs,
    activeTabId,
    activeTab,
    findBrowseTab,
    findOverviewTab,
    findDesignerTab,
    findSchemaDiffTab,
    findERTab,
    isQueryTabDirty,
    isQueryTabReady,
    isBrowseTabDirty,
    isDesignerTabDirty,
    hasSubmittingTabs,
    hasCommitUnknownTabs,
    hasUnresolvedDesignerTabs,
    hasBrowseDraftsForConnection,
    isBrowseTabStale,
    hasDirtyOrRunningTabs,
    setActiveTab,
    invalidateBrowseTabsForConnection,
    markBrowseTabStale,
    applySessionStateEvent,
    openTableBrowse,
    openTableDesigner,
    setDesignerTabState,
    applyTableDesignResult,
    openSchemaDiff,
    setSchemaDiffTabState,
    openERDiagram,
    setERTabState,
    openDatabaseOverview,
    refreshOverviewTab,
    handleInvalidatedSchemas,
    reconcileOverviewTabsForSchemas,
    isSchemaConfirmedInCatalog,
    getConfirmedQueryTarget,
    openOverviewQuery,
    openSchemaQuery,
    openDatabaseQuery,
    setOverviewSchema,
    setOverviewSection,
    setOverviewSearch,
    findBlockingBrowseTabsForCleanup,
    applyCleanupReport,
    markBrowseTabsUncertainForCleanup,
    markOtherSchemaBrowseTabsStaleForCleanup,
    refreshBrowseTab,
    refreshBrowseForUnknownVerify,
    setBrowseFilterInput,
    applyBrowseFilter,
    clearBrowseFilter,
    setBrowsePage,
    setBrowsePageSize,
    toggleBrowseSort,
    toggleBrowseExecutedSql,
    openQueryTab,
    setQuerySql,
    setQueryActiveResult,
    setQueryHistoryOpen,
    applyHistorySql,
    executeQuery,
    explainQuery,
    fetchSnapshotPage,
    cancelQuery,
    forceAbortQuery,
    reconnectQueryTab,
    switchQueryDatabase,
    switchQuerySchema,
    loadTabHistory,
    closeTab,
    closeTabsByConnection,
    openQuickQuery,
  }
})
