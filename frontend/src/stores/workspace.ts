import { defineStore } from 'pinia'
import { computed, markRaw, reactive, ref } from 'vue'
import { api, parseAppError } from '@/api/client'
import {
  CleanupAction,
  ErrorCode,
  SessionState,
  StepOutcome,
  type AppError,
  type BrowseTableResponse,
  type ExecuteSQLResponse,
  type MigrationReport,
  type QueryHistoryItem,
  type SessionStateEvent,
  type StatementResult,
  type TableDetail,
  type TabSessionInfo,
} from '@/api/types'
import { runWithSSHChallenges } from '@/utils/sshChallenge'
import { useConnectionsStore } from './connections'
import { useGridEditStore } from './gridEdit'
import { useSchemaStore, type SchemaRefreshResult } from './schema'
import { useSettingsStore } from './settings'
import { useUiStore } from './ui'

export interface BrowseTab {
  id: string
  kind: 'browse'
  title: string
  connectionId: string
  database: string
  schema: string
  table: string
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
  schema: string
  activeSection: 'tables' | 'views' | 'sequences'
  searchQuery: string
}

export interface QueryStatementView extends StatementResult {
  snapshotExpired?: boolean
  expiredMessage?: string
  pagingLoading?: boolean
}

export interface QueryTab {
  id: string
  kind: 'query'
  title: string
  connectionId: string
  database: string
  schema: string
  sql: string
  /** Baseline SQL (initial template or last executed SQL) used to decide if tab has unsaved edits. */
  cleanSql: string
  sessionState: SessionState
  sessionEpoch: number
  /** True once a backend Track B TabSession has been created for this tab.id. */
  sessionEstablished: boolean
  serverConnId: string
  readOnly: boolean
  running: boolean
  activeExecId: string
  cancelPending: boolean
  startedAt: number
  totalMs: number
  statements: QueryStatementView[]
  activeResultIdx: number // -1 = Messages/Summary tab, >=0 = statement index
  bannerError: AppError | null
  noticeMessage: string
  historyOpen: boolean
  history: QueryHistoryItem[]
}

export type WorkspaceTab = BrowseTab | QueryTab | OverviewTab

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

  const activeTab = computed<WorkspaceTab | null>(() => {
    return tabs.value.find((t) => t.id === activeTabId.value) ?? null
  })

  /**
   * Centralized monotonic epoch gate applied to EVERY RPC response and background event.
   * Once a tab holds a confirmed sessionEpoch > 0, missing, zero, negative, or older epochs
   * NEVER mutate sessionState or overwrite authoritative session-loss banners.
   */
  function applySessionState(
    tab: QueryTab,
    nextState: SessionState | undefined,
    nextEpoch: number | undefined,
    opts?: { sessionBannerError?: AppError | null; clearBanner?: boolean },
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

  function isQueryTabDirty(tab: QueryTab): boolean {
    return tab.running || tab.sql !== tab.cleanSql
  }

  function isBrowseTabDirty(tab: BrowseTab): boolean {
    const gridEdit = useGridEditStore()
    return gridEdit.hasChanges(tab.id) || gridEdit.isCommitUnknown(tab.id)
  }

  function hasSubmittingTabs(connectionId?: string): boolean {
    const gridEdit = useGridEditStore()
    return tabs.value.some((t) => {
      if (t.kind !== 'browse') return false
      if (connectionId && t.connectionId !== connectionId) return false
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
      if (t.kind !== 'browse' || t.connectionId !== connectionId) continue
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

  async function openTableBrowse(connectionId: string, database: string, schema: string, table: string) {
    const settings = useSettingsStore()
    const connStore = useConnectionsStore()
    const existing = tabs.value.find(
      (t): t is BrowseTab =>
        t.kind === 'browse' &&
        t.connectionId === connectionId &&
        t.database === database &&
        t.schema === schema &&
        t.table === table,
    )
    if (existing) {
      setActiveTab(existing.id)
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
    tab.error = null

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

  async function syncSchemaIfUnset(tab: QueryTab, hasSchemas: boolean, connEpoch: number) {
    if (!hasSchemas || !tab.database) return
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    try {
      const schemas = await schemaStore.loadSchemas(tab.connectionId, tab.database)
      if (!schemas || !connStore.isConnectionCurrent(tab.connectionId, connEpoch) || !findQueryTab(tab.id)) {
        return
      }
      if (!tab.schema && schemas.length > 0) {
        const chosen = schemaStore.resolveDefaultSchema(schemas)
        if (chosen) {
          // Synchronize backend session search_path with UI display — never guess locally!
          const info = await api.switchTabSchema(tab.id, chosen)
          if (!connStore.isConnectionCurrent(tab.connectionId, connEpoch) || !findQueryTab(tab.id)) {
            return
          }
          tab.schema = info.currentSchema || chosen
          applySessionState(tab, info.sessionState, info.sessionEpoch)
        }
      }
    } catch {
      // non-fatal; user can still execute SQL
    }
  }

  async function openQueryTab(
    connectionId: string,
    database = '',
    schema = '',
    initialSql = '',
    customTitle = '',
  ): Promise<QueryTab | null> {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()

    let active = connStore.getActive(connectionId)
    if (!active) {
      const connected = await connStore.connect(connectionId)
      if (!connected) return null
      active = connected
    }

    const connEpoch = connStore.getConnectionEpoch(connectionId)
    if (!connStore.isConnectionCurrent(connectionId, connEpoch)) {
      return null
    }

    const conn = connStore.getConnection(connectionId)
    const targetDb = schemaStore.resolveEffectiveDatabase(connectionId, database)
    const targetSchema = schema

    const id = makeId('query')
    const tab: QueryTab = reactive({
      id,
      kind: 'query',
      title: customTitle || `查询 ${querySeq++}`,
      connectionId,
      database: targetDb,
      schema: targetSchema,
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
      bannerError: null,
      noticeMessage: '',
      historyOpen: false,
      history: [],
    })
    tabs.value.push(tab)
    setActiveTab(tab.id)

    const abortPendingTab = (closeBackend: boolean) => {
      if (closeBackend) {
        void api.closeTab(tab.id).catch(() => {})
      }
      const idx = tabs.value.findIndex((t) => t.id === tab.id)
      if (idx >= 0) {
        tabs.value.splice(idx, 1)
        if (activeTabId.value === tab.id) {
          activeTabId.value = tabs.value[Math.max(0, idx - 1)]?.id ?? ''
        }
      }
    }

    // Open dedicated Track B physical connection immediately (supporting SSH TOFU & password prompts
    // even when activeMap already exists after a background tunnel disconnect!).
    let sessionOpened = false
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
        abortPendingTab(true)
        return null
      }
      tab.sessionEstablished = true
      tab.database = info.currentDb || targetDb
      tab.schema = info.currentSchema || targetSchema
      applySessionState(tab, info.sessionState, info.sessionEpoch, { clearBanner: true })
      tab.serverConnId = info.serverConnId || ''
      tab.readOnly = info.readOnly

      await syncSchemaIfUnset(tab, Boolean(active.capabilities.hasSchemas), connEpoch)
      if (!connStore.isConnectionCurrent(connectionId, connEpoch)) {
        abortPendingTab(true)
        return null
      }
      if (!findQueryTab(tab.id)) {
        return null
      }

      if (tab.database || !active.capabilities.hasDatabases) {
        void schemaStore.loadCompletionCatalog(connectionId, tab.database, tab.schema)
      }
    } else {
      if (!connStore.isConnectionCurrent(connectionId, connEpoch) || !findQueryTab(tab.id)) {
        abortPendingTab(sessionOpened)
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

  function applyExecutionResponse(tab: QueryTab, resp: ExecuteSQLResponse, executedBufferSql?: string) {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()

    const prevDb = tab.database
    const prevSchema = tab.schema

    // Strictly gate backend-authoritative session state with monotonic sessionEpoch.
    const stateAccepted = applySessionState(tab, resp.sessionState, resp.sessionEpoch)
    if (resp.currentDb) tab.database = resp.currentDb
    if (resp.currentSchema !== undefined && resp.currentSchema !== '') {
      tab.schema = resp.currentSchema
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
      void schemaStore.applySchemaChanges(tab.connectionId, resp.schemaChanges)
      const droppedDbs = resp.schemaChanges.droppedDatabases ?? []
      if (droppedDbs.length > 0) {
        const droppedSet = new Set(droppedDbs)
        const gridEdit = useGridEditStore()
        const uiStore = useUiStore()
        for (const t of tabs.value) {
          if (t.kind === 'browse' && t.connectionId === tab.connectionId && droppedSet.has(t.database)) {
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

    // Refresh autocomplete catalog & schema list when SQL execution switched DB/Schema (e.g. USE other_db)
    if (tab.database !== prevDb || tab.schema !== prevSchema) {
      const active = connStore.getActive(tab.connectionId)
      if (!active) return
      if (tab.database !== prevDb && active.capabilities.hasSchemas && tab.database) {
        void schemaStore.loadSchemas(tab.connectionId, tab.database)
      }
      if (tab.database || active.capabilities.hasDatabases === false) {
        void schemaStore.loadCompletionCatalog(tab.connectionId, tab.database, tab.schema)
      }
    }
  }

  async function executeQuery(
    tabId: string,
    opts: { sqlOverride?: string; runMode: 'current' | 'all' | 'selection'; cursorOffset: number },
  ) {
    const tab = findQueryTab(tabId)
    if (!tab || tab.running) return

    const rawSql = opts.sqlOverride ?? tab.sql
    if (!rawSql.trim()) return
    const executedBufferSql = opts.sqlOverride === undefined ? rawSql : undefined

    const settings = useSettingsStore()
    const connStore = useConnectionsStore()
    const uiStore = useUiStore()

    const runRequest = async (confirmToken?: string): Promise<ExecuteSQLResponse | null> => {
      const execId = makeId('exec')
      tab.running = true
      tab.activeExecId = execId
      tab.cancelPending = false
      tab.startedAt = Date.now()
      if (!isTerminalSessionState(tab.sessionState)) {
        tab.bannerError = null
      }
      tab.noticeMessage = ''

      try {
        return await api.executeSQL({
          tabId: tab.id,
          execId,
          connectionId: tab.connectionId,
          database: tab.database,
          schema: tab.schema,
          sql: rawSql,
          cursorOffset: opts.cursorOffset,
          runMode: opts.runMode,
          pageSize: settings.defaultPageSize,
          ...(confirmToken ? { confirmToken } : {}),
        })
      } catch (err) {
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
        return null
      } finally {
        tab.running = false
        tab.activeExecId = ''
        tab.cancelPending = false
      }
    }

    const resp = await runRequest()
    if (!resp) return

    // Backend single-source-of-truth high-risk production SQL confirmation gate (docs/03 §4.2)
    if (resp.requiresConfirm && resp.highRiskStatements && resp.highRiskStatements.length > 0 && resp.confirmToken) {
      const conn = connStore.getConnection(tab.connectionId)
      const preview = resp.highRiskStatements
        .map((r) => r.sql)
        .join(';\n')
        .slice(0, 600)
      const confirmed = await uiStore.requestConfirm({
        title: '生产环境高危 SQL 执行确认',
        message: `当前连接「${conn?.name ?? tab.connectionId}」已标记为生产环境，检测到以下高危语句，确认仍要继续执行吗？`,
        tone: 'danger',
        bullets: Array.from(new Set(resp.highRiskStatements.map((r) => r.label))),
        codePreview: preview,
        confirmLabel: '确认在生产环境执行',
        cancelLabel: '取消执行',
      })
      if (!findQueryTab(tabId)) return
      if (!confirmed) {
        tab.noticeMessage = '已取消生产环境高危 SQL 执行'
        return
      }
      const confirmedResp = await runRequest(resp.confirmToken)
      if (confirmedResp) {
        applyExecutionResponse(tab, confirmedResp, executedBufferSql)
      }
      return
    }

    applyExecutionResponse(tab, resp, executedBufferSql)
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
    const uiStore = useUiStore()
    tab.cancelPending = true
    try {
      const res = await api.cancelExecution(tab.id, tab.activeExecId)
      if (res.sessionState) {
        applySessionState(tab, res.sessionState, res.sessionEpoch)
      }
      tab.noticeMessage = res.message
      if (res.status === 'session_lost') {
        uiStore.notify('warning', '取消未获确认，原会话已标记结束', res.message)
      }
    } catch (err) {
      const appErr = parseAppError(err)
      tab.cancelPending = false
      uiStore.notify('error', '发送取消指令失败', appErr.message)
    }
  }

  async function forceAbortQuery(tabId: string) {
    const tab = findQueryTab(tabId)
    if (!tab) return
    const uiStore = useUiStore()
    try {
      const info = await api.forceAbortSession(tab.id)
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
      applySessionState(tab, info.sessionState, info.sessionEpoch, { sessionBannerError: banner })
      tab.running = false
      tab.activeExecId = ''
    } catch (err) {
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
      tab.cancelPending = false
    }
  }

  async function reconnectQueryTab(tabId: string) {
    const tab = findQueryTab(tabId)
    if (!tab) return
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const connEpoch = connStore.getConnectionEpoch(tab.connectionId)
    const needsInitialOpen = !tab.sessionEstablished
    let openedThisAttempt = false

    const outcome = await runWithSSHChallenges<TabSessionInfo>({
      run: async (secret) => {
        if (needsInitialOpen) {
          const info = secret
            ? await api.openTabSessionWithSSHSecret(
                tab.id,
                tab.connectionId,
                tab.database,
                tab.schema,
                secret.secret,
                secret.saveSecret,
              )
            : await api.openTabSession(tab.id, tab.connectionId, tab.database, tab.schema)
          openedThisAttempt = true
          return info
        }
        return secret
          ? api.reconnectTabSessionWithSSHSecret(tab.id, tab.database, tab.schema, secret.secret, secret.saveSecret)
          : api.reconnectTabSession(tab.id, tab.database, tab.schema)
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
        void api.closeTab(tab.id).catch(() => {})
      }
      return
    }
    if (outcome.ok) {
      const info = outcome.value
      tab.sessionEstablished = true
      tab.database = info.currentDb || tab.database
      tab.schema = info.currentSchema || tab.schema
      tab.readOnly = info.readOnly
      const accepted = applySessionState(tab, info.sessionState, info.sessionEpoch, { clearBanner: true })
      if (accepted) {
        tab.serverConnId = info.serverConnId || ''
        tab.noticeMessage = '已建立全新物理会话'
      }
      if (needsInitialOpen) {
        const active = connStore.getActive(tab.connectionId)
        await syncSchemaIfUnset(tab, Boolean(active?.capabilities.hasSchemas), connEpoch)
        if (findQueryTab(tabId) && connStore.getConnectionEpoch(tab.connectionId) === connEpoch) {
          if (tab.database || !active?.capabilities.hasDatabases) {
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
      if (!isSessionLevelError(appErr) || applySessionState(tab, appErr.sessionState, appErr.sessionEpoch)) {
        tab.bannerError = appErr
      }
      uiStore.notify('error', '重新连接失败', appErr.message)
    }
  }

  async function switchQueryDatabase(tabId: string, targetDb: string) {
    const tab = findQueryTab(tabId)
    if (!tab || !targetDb) return
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const connEpoch = connStore.getConnectionEpoch(tab.connectionId)
    try {
      const info = await api.switchTabDatabase(tab.id, targetDb)
      if (!connStore.isConnectionCurrent(tab.connectionId, connEpoch) || !findQueryTab(tabId)) {
        return
      }
      const accepted = applySessionState(tab, info.sessionState, info.sessionEpoch, { clearBanner: true })
      if (accepted) {
        tab.database = info.currentDb || targetDb
        tab.schema = info.currentSchema || ''
        tab.serverConnId = info.serverConnId || tab.serverConnId
      }

      const active = connStore.getActive(tab.connectionId)
      await syncSchemaIfUnset(tab, Boolean(active?.capabilities.hasSchemas), connEpoch)
      if (!connStore.isConnectionCurrent(tab.connectionId, connEpoch) || !findQueryTab(tabId)) {
        return
      }
      void schemaStore.loadCompletionCatalog(tab.connectionId, tab.database, tab.schema)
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
      uiStore.notify('warning', '切换数据库失败', appErr.message)
    }
  }

  async function switchQuerySchema(tabId: string, targetSchema: string) {
    const tab = findQueryTab(tabId)
    if (!tab || !targetSchema) return
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const connEpoch = connStore.getConnectionEpoch(tab.connectionId)
    try {
      const info = await api.switchTabSchema(tab.id, targetSchema)
      if (!connStore.isConnectionCurrent(tab.connectionId, connEpoch) || !findQueryTab(tabId)) {
        return
      }
      const accepted = applySessionState(tab, info.sessionState, info.sessionEpoch, { clearBanner: true })
      if (accepted) {
        tab.schema = info.currentSchema || targetSchema
      }
      void schemaStore.loadCompletionCatalog(tab.connectionId, tab.database, tab.schema)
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
    }

    const currentIdx = tabs.value.findIndex((t) => t.id === tabId)
    if (currentIdx < 0) return
    if (tab.kind === 'browse' && gridEdit.isSubmitting(tab.id)) return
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
      try {
        await api.closeTab(tab.id)
      } catch {
        // ignore close errors on already-closed sessions
      }
    } else if (tab.kind === 'browse') {
      delete browseLoadSeq[tab.id]
      gridEdit.clearTab(tab.id)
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

  /**
   * Resolves the schema list an overview opens with when it is not simply cached. A forced reload after SQL
   * DDL supersedes an earlier load, which then returns null: while the open is still wanted, wait for the
   * latest load of the same list in flight, and only when none is in flight use the cache that load filled.
   * While a forced reload runs the cache still holds the list from before the DDL, so it is not read first.
   * Returns null once the open is no longer wanted (another selection, or the connection changed), and []
   * after a real load failure, which it reports.
   */
  async function settleOverviewSchemas(
    connectionId: string,
    db: string,
    stillWanted: () => boolean,
  ): Promise<string[] | null> {
    const schemaStore = useSchemaStore()
    const dKey = schemaStore.dbKey(connectionId, db)
    for (let attempt = 0; attempt < OVERVIEW_SCHEMA_TAKEOVERS; attempt++) {
      let list: string[] | null
      try {
        const inflight = schemaStore.pendingSchemas(connectionId, db)
        list = inflight ? await inflight : (schemaStore.schemasMap[dKey] ?? (await schemaStore.loadSchemas(connectionId, db)))
      } catch (err) {
        if (!stillWanted()) return null
        useUiStore().notify(
          'error',
          '加载 Schema 列表失败',
          `${schemaStore.describeScope(connectionId, db, '')}：${parseAppError(err).message}`,
        )
        return []
      }
      if (!stillWanted()) return null
      if (list !== null) return list
      // That load was superseded by a newer one of the same list: wait for the newer one instead.
    }
    // Superseded again and again: open without choosing a schema rather than waiting without end.
    return []
  }

  async function openDatabaseOverview(
    connectionId: string,
    database = '',
    schema = '',
  ): Promise<OverviewTab | null> {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const openToken = ++overviewOpenSeq
    const isLatestSelection = () => overviewOpenSeq === openToken

    let active = connStore.getActive(connectionId)
    if (!active) {
      const connected = await connStore.connect(connectionId)
      if (!connected || !isLatestSelection()) return null
      active = connected
    }

    const connEpoch = connStore.getConnectionEpoch(connectionId)
    const targetDb = schemaStore.resolveEffectiveDatabase(connectionId, database)
    let targetSchema = active.capabilities.hasSchemas ? schema : ''

    if (active.capabilities.hasSchemas && targetDb) {
      // Use the cached list directly only while no reload of it is in flight.
      let schemas: string[] | null | undefined = schemaStore.pendingSchemas(connectionId, targetDb)
        ? undefined
        : schemaStore.schemasMap[schemaStore.dbKey(connectionId, targetDb)]
      if (!schemas) {
        schemas = await settleOverviewSchemas(
          connectionId,
          targetDb,
          () => isLatestSelection() && connStore.isConnectionCurrent(connectionId, connEpoch),
        )
      }
      if (schemas === null || !connStore.isConnectionCurrent(connectionId, connEpoch) || !isLatestSelection()) {
        return null
      }
      if (!targetSchema && schemas.length > 0) {
        targetSchema = schemaStore.resolveDefaultSchema(schemas)
      }
    }

    if (!connStore.isConnectionCurrent(connectionId, connEpoch) || !isLatestSelection()) {
      return null
    }

    const existing = tabs.value.find(
      (t): t is OverviewTab =>
        t.kind === 'overview' &&
        t.connectionId === connectionId &&
        (active && !active.capabilities.hasDatabases ? true : t.database === targetDb),
    )

    if (existing) {
      if (active.capabilities.hasSchemas && schema) {
        existing.schema = schema
        existing.title = computeOverviewTitle(connectionId, existing.database, existing.schema)
      } else if (active.capabilities.hasSchemas && !existing.schema && targetSchema) {
        existing.schema = targetSchema
        existing.title = computeOverviewTitle(connectionId, existing.database, existing.schema)
      }
      setActiveTab(existing.id)
      const oKey = schemaStore.objKey(connectionId, existing.database, existing.schema)
      if (!schemaStore.objectsMap[oKey]?.loaded) {
        void schemaStore.loadObjects(connectionId, existing.database, existing.schema).catch(() => {})
      }
      return existing
    }

    const tab: OverviewTab = reactive({
      id: makeId('overview'),
      kind: 'overview',
      title: computeOverviewTitle(connectionId, targetDb, targetSchema),
      connectionId,
      database: targetDb,
      schema: targetSchema,
      activeSection: 'tables',
      searchQuery: '',
    })
    tabs.value.push(tab)
    setActiveTab(tab.id)

    const oKey = schemaStore.objKey(connectionId, tab.database, tab.schema)
    if (!schemaStore.objectsMap[oKey]?.loaded) {
      void schemaStore.loadObjects(connectionId, tab.database, tab.schema).catch(() => {})
    }
    return tab
  }

  function setOverviewSchema(tabId: string, schema: string) {
    const tab = findOverviewTab(tabId)
    if (!tab || !schema || tab.schema === schema) return
    tab.schema = schema
    tab.title = computeOverviewTitle(tab.connectionId, tab.database, tab.schema)
    const schemaStore = useSchemaStore()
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

  async function closeTabsByConnection(connectionId: string) {
    const toClose = tabs.value.filter((t) => t.connectionId === connectionId).map((t) => t.id)
    for (const id of toClose) {
      await closeTab(id)
    }
  }

  function openQuickQuery() {
    const connStore = useConnectionsStore()
    const uiStore = useUiStore()
    const tab = activeTab.value
    if (tab) {
      void openQueryTab(tab.connectionId, tab.database, tab.schema)
      return
    }
    const firstActive = Object.keys(connStore.activeMap)[0]
    if (firstActive) {
      void openQueryTab(firstActive)
      return
    }
    const firstSaved = connStore.connections[0]
    if (firstSaved) {
      void openQueryTab(firstSaved.id)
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
    isQueryTabDirty,
    isBrowseTabDirty,
    hasSubmittingTabs,
    hasCommitUnknownTabs,
    hasBrowseDraftsForConnection,
    isBrowseTabStale,
    hasDirtyOrRunningTabs,
    setActiveTab,
    invalidateBrowseTabsForConnection,
    markBrowseTabStale,
    applySessionStateEvent,
    openTableBrowse,
    openDatabaseOverview,
    setOverviewSchema,
    setOverviewSection,
    setOverviewSearch,
    findBlockingBrowseTabsForCleanup,
    applyCleanupReport,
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
