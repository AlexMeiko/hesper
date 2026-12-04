import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { api } from '@/api/client'
import {
  CellInputMode,
  CleanupAction,
  CleanupVerifyStatus,
  DDLAtomicity,
  DropVerifyStatus,
  EngineType,
  ErrorCode,
  GridApplyOutcome,
  ObjectKind,
  RowIdentityKind,
  SessionState,
  StepCompletion,
  StepOutcome,
  ValueKind,
  type BrowseTableResponse,
  type CleanupPreview,
  type CleanupVerifyResult,
  type CompletionCatalog,
  type DropVerifyResult,
  type TabSessionInfo,
  type MigrationReport,
  type MigrationStepResult,
  type OperationTargetSnapshot,
} from '@/api/types'
import ChangePlanModal from '@/components/ChangePlanModal.vue'
import CleanupConfirmModal from '@/components/CleanupConfirmModal.vue'
import ConfirmDialog from '@/components/ConfirmDialog.vue'
import DatabaseOverviewView from '@/components/DatabaseOverviewView.vue'
import DDLReportModal from '@/components/DDLReportModal.vue'
import ExplorerSidebar from '@/components/ExplorerSidebar.vue'
import QueryTabView from '@/components/QueryTabView.vue'
import SessionBanner from '@/components/SessionBanner.vue'
import SSHSecretModal from '@/components/SSHSecretModal.vue'
import TableBrowseView from '@/components/TableBrowseView.vue'
import TopBar from '@/components/TopBar.vue'
import { useConnectionsStore } from '@/stores/connections'
import { useGridEditStore } from '@/stores/gridEdit'
import { useSchemaStore } from '@/stores/schema'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore } from '@/stores/workspace'
import { describeRemoval } from '@/utils/cleanupReport'
import {
  makeConn,
  makeConnectResult,
  makeQueryTab,
  makeSchemaInfos,
  makeSqliteConn,
  makeSqliteConnectResult,
  mockVirtualViewport,
} from './testHelpers'

enableAutoUnmount(afterEach)

function makeSnapshot(overrides: Partial<CleanupPreview['targetSnapshot']> = {}): CleanupPreview['targetSnapshot'] {
  return {
    connectionId: 'conn-1',
    configVersion: 1,
    lifecycleEpoch: 0,
    engine: EngineType.EnginePostgres,
    host: '127.0.0.1',
    port: 5432,
    database: 'app_db',
    schema: 'public',
    readOnly: false,
    ...overrides,
  }
}

// Preview of a DROP selection on a PG connection: one RESTRICT step per selected table.
function mockPerTableDropPreview(connectionId: string) {
  return vi.spyOn(api, 'previewCleanup').mockImplementation(async (req) => {
    const schema = req.schema || 'public'
    return {
      action: req.action,
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId, schema }),
      planAtomicity: DDLAtomicity.AtomicityNonAtomic,
      steps: (req.objects ?? []).map((o, index) => ({
        index,
        targets: [o.name],
        title: `删除表 ${o.name}`,
        sql: `DROP TABLE "${schema}"."${o.name}" RESTRICT`,
      })),
      confirmTarget: 'app_db',
    }
  })
}

function seedPgCatalogScope(
  schemaStore: ReturnType<typeof useSchemaStore>,
  connectionId: string,
  database: string,
  schema: string,
  opts: {
    tables?: Array<{ name: string; oid?: number }>
    views?: Array<{ name: string; oid?: number; kind?: ObjectKind }>
    sequences?: Array<{ name: string; oid?: number }>
    schemaOid?: number
    schemas?: string[]
  } = {},
) {
  const dbk = schemaStore.dbKey(connectionId, database)
  const existingSchemas = schemaStore.schemasMap[dbk] ?? []
  const merged = Array.from(new Set([...existingSchemas, ...(opts.schemas ?? [schema]), schema]))
  schemaStore.schemasMap[dbk] = merged
  const oidMap = schemaStore.schemaOidsMap.get(dbk) ?? new Map<string, number>()
  oidMap.set(schema, opts.schemaOid ?? 2200)
  schemaStore.schemaOidsMap.set(dbk, oidMap)
  const ok = schemaStore.objKey(connectionId, database, schema)
  schemaStore.objectsMap[ok] = {
    tables: (opts.tables ?? []).map((t, i) => ({
      database,
      schema,
      name: t.name,
      oid: t.oid ?? 10000 + i + 1,
      engine: '',
      estimatedRows: 0,
    })),
    views: (opts.views ?? []).map((v, i) => ({
      database,
      schema,
      name: v.name,
      kind: v.kind ?? ObjectKind.ObjectView,
      oid: v.oid ?? 20000 + i + 1,
    })),
    sequences: (opts.sequences ?? []).map((s, i) => ({
      database,
      schema,
      name: s.name,
      kind: ObjectKind.ObjectSequence,
      oid: s.oid ?? 30000 + i + 1,
    })),
    loaded: true,
    loading: false,
  }
}

function dropTableStep(index: number, name: string, outcome: StepOutcome): MigrationStepResult {
  return {
    index,
    targets: [name],
    title: `删除表 ${name}`,
    sql: `DROP TABLE "public"."${name}" RESTRICT`,
    outcome,
    ...(outcome === StepOutcome.StepOutcomeUnknown ? { recoveryFact: 'verify_object_exists', rawDbError: 'EOF' } : {}),
  }
}

function makeBrowseResponse(table: string): BrowseTableResponse {
  return {
    columns: [
      { name: 'id', databaseType: 'INT', kind: ValueKind.KindInt, nullable: false, isPrimaryKey: true },
      { name: 'name', databaseType: 'TEXT', kind: ValueKind.KindString, nullable: true, isPrimaryKey: false },
    ],
    rows: [[{ kind: ValueKind.KindInt, text: '1' }, { kind: ValueKind.KindString, text: 'alice' }]],
    page: 1,
    pageSize: 100,
    hasMore: false,
    totalKnown: true,
    totalRows: 1,
    durationMs: 2,
    executedSql: `SELECT * FROM ${table}`,
    stableOrderUsed: true,
    orderColumns: ['id'],
    editability: {
      canWrite: true,
      rowIdentity: RowIdentityKind.RowIdentityPrimaryKey,
      keyColumns: ['id'],
      batchTransactional: true,
    },
  }
}

describe('PR #10: DatabaseOverviewView, Explorer navigation & Cleanup workflows', () => {
  let restoreViewport: (() => void) | null = null

  beforeEach(() => {
    setActivePinia(createPinia())
    restoreViewport = mockVirtualViewport(900, 600)
  })

  afterEach(() => {
    restoreViewport?.()
    restoreViewport = null
    vi.restoreAllMocks()
  })

  it('splits ExplorerSidebar chevron expand/collapse from opening and reusing OverviewTab across PG, MySQL, and SQLite', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    const pgConn = makeConn({ id: 'pg-1', name: 'pg-dev', driver: EngineType.EnginePostgres, envColor: 'green' })
    const sqliteConn = makeSqliteConn('sq-1')
    connStore.connections = [pgConn, sqliteConn]
    connStore.activeMap['pg-1'] = makeConnectResult({
      connectionId: 'pg-1',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'sales',
      capabilities: {
        hasDatabases: true,
        hasSchemas: true,
        switchDbReconnects: true,
        supportsCancel: true,
        supportsViews: true,
        supportsMatViews: true,
        supportsRoutines: true,
        supportsTriggers: true,
        supportsSequences: true,
        supportsSavepoint: true,
        supportsExplain: true,
        ddlTransactional: true,
        supportsSingleStmtAlterAll: true,
      },
    })
    connStore.activeMap['sq-1'] = makeSqliteConnectResult('sq-1')

    schemaStore.setDatabases('pg-1', [{ name: 'sales', isSystem: false }])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue(makeSchemaInfos(['public', 'analytics']))
    vi.spyOn(api, 'listTables').mockResolvedValue([{ database: 'sales', name: 'orders', engine: '', estimatedRows: 12 }])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])

    const sidebar = mount(ExplorerSidebar)

    // Expand PG connection node via click
    const pgRow = sidebar.findAll('[data-testid="explorer-conn-row"]')[0]
    await pgRow.trigger('click')
    await nextTick()
    expect(wsStore.tabs).toHaveLength(0)

    // Clicking DB chevron ONLY expands tree and MUST NOT open OverviewTab
    const dbChevron = sidebar.find('[data-testid="explorer-db-chevron"]')
    await dbChevron.trigger('click')
    await flushPromises()
    expect(wsStore.tabs).toHaveLength(0)

    // Clicking PG Schema chevron ONLY expands tree and MUST NOT open OverviewTab
    const schemaChevrons = sidebar.findAll('[data-testid="explorer-schema-chevron"]')
    expect(schemaChevrons.length).toBe(2)
    await schemaChevrons[1].trigger('click')
    await flushPromises()
    expect(wsStore.tabs).toHaveLength(0)

    // Clicking PG Schema row opens OverviewTab for (pg-1, sales, analytics)
    const schemaRows = sidebar.findAll('[data-testid="explorer-schema-row"]')
    await schemaRows[1].trigger('click')
    await flushPromises()
    expect(wsStore.tabs).toHaveLength(1)
    expect(wsStore.tabs[0].kind).toBe('overview')
    expect(wsStore.tabs[0].database).toBe('sales')
    expect(wsStore.tabs[0].schema).toBe('analytics')

    // Clicking another schema ('public') in the SAME DB reuses the single OverviewTab and updates schema
    await schemaRows[0].trigger('click')
    await flushPromises()
    expect(wsStore.tabs).toHaveLength(1)
    expect(wsStore.tabs[0].schema).toBe('public')

    // Clicking connected SQLite chevron ONLY expands/collapses without opening OverviewTab
    const sqliteChevron = sidebar.findAll('[data-testid="explorer-conn-chevron"]')[1]
    await sqliteChevron.trigger('click')
    await flushPromises()
    expect(wsStore.tabs).toHaveLength(1)

    // Clicking connected SQLite connection row opens its OverviewTab
    const sqliteRow = sidebar.findAll('[data-testid="explorer-conn-row"]')[1]
    await sqliteRow.trigger('click')
    await flushPromises()
    expect(wsStore.tabs).toHaveLength(2)
    expect(wsStore.activeTab?.kind).toBe('overview')
    expect(wsStore.activeTab?.connectionId).toBe('sq-1')
  })

  it('filters objects, handles multi-select batch bar, copies DDL, and disables destructive buttons on read-only connections', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    const roConn = makeConn({
      id: 'pg-ro',
      name: 'pg-readonly',
      driver: EngineType.EnginePostgres,
      readOnly: true,
    })
    connStore.connections = [roConn]
    connStore.activeMap['pg-ro'] = makeConnectResult({
      connectionId: 'pg-ro',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      capabilities: {
        hasDatabases: true,
        hasSchemas: true,
        switchDbReconnects: true,
        supportsCancel: true,
        supportsViews: true,
        supportsMatViews: true,
        supportsRoutines: false,
        supportsTriggers: true,
        supportsSequences: true,
        supportsSavepoint: true,
        supportsExplain: true,
        ddlTransactional: true,
        supportsSingleStmtAlterAll: true,
      },
    })
    schemaStore.setDatabases('pg-ro', [{ name: 'app_db', charset: 'UTF8', isSystem: false }])
    schemaStore.schemasMap[schemaStore.dbKey('pg-ro', 'app_db')] = ['public']
    schemaStore.objectsMap[schemaStore.objKey('pg-ro', 'app_db', 'public')] = {
      tables: [
        { database: 'app_db', schema: 'public', name: 'orders', engine: 'heap', estimatedRows: 100, comment: '订单表' },
        { database: 'app_db', schema: 'public', name: 'users', engine: 'heap', estimatedRows: 50, comment: '用户表' },
      ],
      views: [
        { database: 'app_db', schema: 'public', name: 'mv_daily', kind: 'matview', comment: '日汇总物化视图' },
      ],
      sequences: [
        { database: 'app_db', schema: 'public', name: 'seq_order_id', kind: 'sequence' },
      ],
      loaded: true,
      loading: false,
    }

    const ddlSpy = vi.spyOn(api, 'getTableDDL').mockResolvedValue('CREATE TABLE orders (id INT);')
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    })

    const tab = (await wsStore.openDatabaseOverview('pg-ro', 'app_db', 'public'))!
    const view = mount(DatabaseOverviewView, { props: { tab, active: true } })
    await flushPromises()

    expect(view.findAll('[data-testid="overview-object-row"]')).toHaveLength(2)

    // Filter by Chinese comment
    await view.find('[data-testid="overview-search-input"]').setValue('订单')
    await nextTick()
    expect(view.findAll('[data-testid="overview-object-row"]')).toHaveLength(1)
    expect(view.find('[data-testid="overview-object-row"]').attributes('data-object-name')).toBe('orders')

    // Select row -> batch bar appears; read-only disables batch truncate & drop, while copy DDL works
    await view.find('[data-testid="overview-row-check-orders"]').setValue(true)
    await nextTick()
    expect(view.find('[data-testid="overview-batch-bar"]').exists()).toBe(true)
    expect((view.find('[data-testid="overview-batch-truncate"]').element as HTMLButtonElement).disabled).toBe(true)
    expect((view.find('[data-testid="overview-batch-drop"]').element as HTMLButtonElement).disabled).toBe(true)

    await view.find('[data-testid="overview-batch-copy-ddl"]').trigger('click')
    await flushPromises()
    expect(ddlSpy).toHaveBeenCalledWith('pg-ro', 'app_db', 'public', 'orders')
    expect(writeText).toHaveBeenCalledWith('CREATE TABLE orders (id INT);')

    // Switch to Views tab and verify matview badge
    await view.find('[data-testid="overview-search-input"]').setValue('')
    await view.find('[data-testid="overview-section-views"]').trigger('click')
    await nextTick()
    expect(view.text()).toContain('mv_daily')
    expect(view.text()).toContain('物化视图')
  })

  it('re-previews on option toggle, enforces production confirmTarget, blocks on submitting/unknown same-DB tabs, and refreshes on ERR_PLAN_INVALIDATED', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    const prodConn = makeConn({
      id: 'pg-prod',
      name: 'prod-main',
      driver: EngineType.EnginePostgres,
      envColor: 'red',
    })
    connStore.connections = [prodConn]
    connStore.activeMap['pg-prod'] = makeConnectResult({
      connectionId: 'pg-prod',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'billing',
    })
    seedPgCatalogScope(useSchemaStore(), 'pg-prod', 'billing', 'public', {
      tables: [{ name: 'child' }, { name: 'parent' }, { name: 'audit_logs' }],
    })

    let previewCalls = 0
    const previewSpy = vi.spyOn(api, 'previewCleanup').mockImplementation(async (req) => {
      previewCalls++
      return {
        action: req.action,
        engine: EngineType.EnginePostgres,
        targetSnapshot: makeSnapshot({
          connectionId: 'pg-prod',
          database: 'billing',
          schema: 'public',
          configVersion: previewCalls >= 3 ? 8 : 7,
        }),
        planAtomicity: DDLAtomicity.AtomicitySingleStmt,
        steps: [
          {
            index: 0,
            targets: req.tables ?? [],
            title: '合并清空',
            sql: `TRUNCATE TABLE "public"."child", "public"."parent"${req.restartIdentity ? ' RESTART IDENTITY' : ''}${req.cascade ? ' CASCADE' : ' RESTRICT'}`,
          },
        ],
        warnings: ['PG TRUNCATE includes partitions/inherited tables'],
        mayAffectOtherTables: true,
        confirmTarget: 'billing',
      }
    })

    const recordedTruncateReqs: Array<{
      restartIdentity?: boolean
      confirmText?: string
      targetSnapshot: OperationTargetSnapshot
    }> = []
    let truncCalls = 0
    const truncateSpy = vi.spyOn(api, 'truncateTables').mockImplementation(async (req) => {
      recordedTruncateReqs.push({
        restartIdentity: req.restartIdentity,
        confirmText: req.confirmText,
        targetSnapshot: req.targetSnapshot,
      })
      truncCalls++
      if (truncCalls === 1) {
        throw {
          code: ErrorCode.ErrPlanInvalidated,
          message: '连接配置在预览后已被修改，请重新预览',
          retrySafe: false,
        }
      }
      return {
        action: CleanupAction.CleanupActionTruncate,
        planAtomicity: DDLAtomicity.AtomicitySingleStmt,
        overallStatus: 'succeeded',
        stepResults: [
          {
            index: 0,
            targets: ['child', 'parent'],
            title: '合并清空',
            sql: 'TRUNCATE TABLE "public"."child", "public"."parent" RESTART IDENTITY RESTRICT',
            outcome: StepOutcome.StepApplied,
          },
        ],
        mayAffectOtherTables: true,
        requireInspectDdl: false,
        succeededCount: 1,
        failedCount: 0,
        unknownCount: 0,
      }
    })
    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])

    // Open an UNSELECTED same-DB BrowseTab with an ordinary uncommitted draft -> MUST NOT block!
    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResponse('audit_logs'))
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)
    const auditTab = await wsStore.openTableBrowse('pg-prod', 'billing', 'public', 'audit_logs')
    gridEdit.addInsertRow(auditTab.id)

    uiStore.openCleanupModal({
      action: CleanupAction.CleanupActionTruncate,
      connectionId: 'pg-prod',
      database: 'billing',
      schema: 'public',
      tables: ['child', 'parent'],
    })

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    await flushPromises()

    expect(previewSpy).toHaveBeenCalledTimes(1)
    expect(modal.find('[data-testid="cleanup-preview-sql"]').text()).toContain('RESTRICT')
    // Ordinary draft on unselected table does NOT block
    expect(modal.find('[data-testid="cleanup-blocking-tabs-banner"]').exists()).toBe(false)
    // Cancel button carries default initial focus
    expect(modal.find('[data-testid="cleanup-cancel-btn"]').attributes('data-modal-initial-focus')).toBeDefined()

    // Toggle RESTART IDENTITY -> re-calls backend PreviewCleanup
    await modal.find('[data-testid="cleanup-opt-restart-identity"]').setValue(true)
    await flushPromises()
    expect(previewSpy).toHaveBeenCalledTimes(2)
    expect(modal.find('[data-testid="cleanup-preview-sql"]').text()).toContain('RESTART IDENTITY RESTRICT')

    // Production confirmTarget ('billing') locks confirm button until exact match
    const confirmBtn = modal.find('[data-testid="cleanup-confirm-btn"]')
    expect((confirmBtn.element as HTMLButtonElement).disabled).toBe(true)
    await modal.find('[data-testid="cleanup-confirm-input"]').setValue('wrong')
    await nextTick()
    expect((confirmBtn.element as HTMLButtonElement).disabled).toBe(true)
    await modal.find('[data-testid="cleanup-confirm-input"]').setValue('billing')
    await nextTick()
    expect((confirmBtn.element as HTMLButtonElement).disabled).toBe(false)

    // Putting the unselected same-DB BrowseTab into submitting blocks execution because mayAffectOtherTables=true!
    gridEdit.beginSubmitting(auditTab.id, 'plan-in-flight')
    await nextTick()
    expect(modal.find('[data-testid="cleanup-blocking-tabs-banner"]').exists()).toBe(true)
    expect((confirmBtn.element as HTMLButtonElement).disabled).toBe(true)
    gridEdit.finishSubmittingIdle(auditTab.id)
    await nextTick()
    expect((confirmBtn.element as HTMLButtonElement).disabled).toBe(false)

    // First execute returns ERR_PLAN_INVALIDATED -> shows warning, clears input, and re-previews automatically
    await confirmBtn.trigger('click')
    await flushPromises()
    expect(truncateSpy).toHaveBeenCalledTimes(1)
    expect(recordedTruncateReqs[0].targetSnapshot.configVersion).toBe(7)
    expect(recordedTruncateReqs[0].restartIdentity).toBe(true)
    expect(recordedTruncateReqs[0].confirmText).toBe('billing')
    expect(modal.find('[data-testid="cleanup-invalidated-banner"]').exists()).toBe(true)
    expect(previewSpy).toHaveBeenCalledTimes(3)
    expect((modal.find('[data-testid="cleanup-confirm-input"]').element as HTMLInputElement).value).toBe('')

    // Re-confirm after fresh preview -> succeeds with refreshed snapshot (configVersion 8), closes modal, marks unselected audit_logs stale preserving draft!
    await modal.find('[data-testid="cleanup-confirm-input"]').setValue('billing')
    await nextTick()
    await confirmBtn.trigger('click')
    await flushPromises()

    expect(truncateSpy).toHaveBeenCalledTimes(2)
    expect(recordedTruncateReqs[1].targetSnapshot.configVersion).toBe(8)
    expect(recordedTruncateReqs[1].restartIdentity).toBe(true)
    expect(recordedTruncateReqs[1].confirmText).toBe('billing')
    expect(uiStore.cleanupModal).toBeNull()
    expect(auditTab.staleConnectionNotice).toBeTruthy()
    expect(auditTab.droppedNotice).toBeFalsy()
    expect(gridEdit.hasChanges(auditTab.id)).toBe(true)
  })

  it('applies two-step post-cleanup UI sync: a dropped target asks for a fresh read keeping its draft, and stale broadcast to failed/not_run/unselected tabs on MayAffectOtherTables', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()

    // Case 1: MySQL partial DROP (A applied, B failed, mayAffectOtherTables=false)
    const mysqlConn = makeConn({ id: 'my-1', name: 'my-dev', driver: EngineType.EngineMySQL })
    connStore.connections = [mysqlConn]
    connStore.activeMap['my-1'] = makeConnectResult({
      connectionId: 'my-1',
      detectedType: EngineType.EngineMySQL,
      currentDb: 'shop',
      capabilities: {
        hasDatabases: true,
        hasSchemas: false,
        switchDbReconnects: false,
        supportsCancel: true,
        supportsViews: true,
        supportsMatViews: false,
        supportsRoutines: true,
        supportsTriggers: true,
        supportsSequences: false,
        supportsSavepoint: true,
        supportsExplain: true,
        ddlTransactional: false,
        supportsSingleStmtAlterAll: true,
      },
    })
    vi.spyOn(api, 'browseTable').mockImplementation(async (req) => makeBrowseResponse(req.table))
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)
    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])

    const tabA = await wsStore.openTableBrowse('my-1', 'shop', '', 'table_a')
    const tabB = await wsStore.openTableBrowse('my-1', 'shop', '', 'table_b')
    gridEdit.addInsertRow(tabA.id)

    await wsStore.applyCleanupReport('my-1', 'shop', '', {
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicityNonAtomic,
      overallStatus: 'partial_applied',
      stepResults: [
        { index: 0, targets: ['table_a'], title: '删除表 table_a', sql: 'DROP TABLE `shop`.`table_a`', outcome: StepOutcome.StepApplied },
        { index: 1, targets: ['table_b'], title: '删除表 table_b', sql: 'DROP TABLE `shop`.`table_b`', outcome: StepOutcome.StepFailed, rawDbError: 'FK error' },
      ],
      mayAffectOtherTables: false,
      requireInspectDdl: false,
      succeededCount: 1,
      failedCount: 1,
      unknownCount: 0,
    })

    // Step 1 removed the object table_a led to then, but the tab is only matched by the name, which another
    // session may have given to a new table since: the tab keeps its draft and asks for a fresh read, with no
    // definite verdict. B remains untouched.
    expect(tabA.droppedNotice).toBeFalsy()
    expect(tabA.staleConnectionNotice).toContain('「table_a」的原对象已在步骤 1 删除，当前对象需重新读取')
    expect(gridEdit.hasChanges(tabA.id)).toBe(true)
    expect(tabB.droppedNotice).toBeFalsy()
    expect(tabB.staleConnectionNotice).toBe('')

    // Case 2: SQLite batch truncate [parent(applied), mid(failed), child(not_run)] with mayAffectOtherTables=true
    const sqConn = makeSqliteConn('sq-2')
    connStore.connections.push(sqConn)
    connStore.activeMap['sq-2'] = makeSqliteConnectResult('sq-2')

    const tParent = await wsStore.openTableBrowse('sq-2', 'main', '', 'parent')
    const tMid = await wsStore.openTableBrowse('sq-2', 'main', '', 'mid')
    const tChild = await wsStore.openTableBrowse('sq-2', 'main', '', 'child')
    const tLogs = await wsStore.openTableBrowse('sq-2', 'main', '', 'logs')

    // Put ordinary uncommitted drafts on child and logs -> MUST be preserved & marked stale (NEVER droppedNotice!)
    gridEdit.addInsertRow(tChild.id)
    gridEdit.addInsertRow(tLogs.id)

    await wsStore.applyCleanupReport('sq-2', 'main', '', {
      action: CleanupAction.CleanupActionTruncate,
      planAtomicity: DDLAtomicity.AtomicityNonAtomic,
      overallStatus: 'partial_applied',
      stepResults: [
        { index: 0, targets: ['parent'], title: '清空表 parent', sql: 'DELETE FROM "parent"', outcome: StepOutcome.StepApplied },
        { index: 1, targets: ['mid'], title: '清空表 mid', sql: 'DELETE FROM "mid"', outcome: StepOutcome.StepFailed, rawDbError: 'RAISE(FAIL)' },
        { index: 2, targets: ['child'], title: '清空表 child', sql: 'DELETE FROM "child"', outcome: StepOutcome.StepNotRun },
      ],
      mayAffectOtherTables: true,
      requireInspectDdl: false,
      succeededCount: 1,
      failedCount: 1,
      unknownCount: 0,
    })

    // Parent had no drafts -> auto-refreshed cleanly; mid, child (failed/not_run explicit targets), and logs (unselected)
    // MUST ALL be marked stale with drafts preserved and NEVER droppedNotice!
    expect(tParent.droppedNotice).toBeFalsy()
    expect(tMid.staleConnectionNotice).toBeTruthy()
    expect(tMid.droppedNotice).toBeFalsy()
    expect(tChild.staleConnectionNotice).toBeTruthy()
    expect(tChild.droppedNotice).toBeFalsy()
    expect(gridEdit.hasChanges(tChild.id)).toBe(true)
    expect(tLogs.staleConnectionNotice).toBeTruthy()
    expect(tLogs.droppedNotice).toBeFalsy()
    expect(gridEdit.hasChanges(tLogs.id)).toBe(true)
  })

  it('renders DDLReportModal five-state outcomes, hides retry on requireInspectDdl, and matches verification action to DROP vs TRUNCATE', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    const conn = makeConn({ id: 'pg-rep', name: 'pg-rep', driver: EngineType.EnginePostgres })
    connStore.connections = [conn]
    connStore.activeMap['pg-rep'] = makeConnectResult({ connectionId: 'pg-rep', currentDb: 'app_db' })

    const listTablesSpy = vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResponse('orders'))
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)
    const verifySpy = vi.spyOn(api, 'verifyCleanupTargets').mockRejectedValue(new Error('unexpected check'))
    const verifyDropSpy = vi.spyOn(api, 'verifyDropTargets').mockResolvedValue({
      targets: [{ target: 't2', status: DropVerifyStatus.DropVerifyVisible, actualKind: ObjectKind.ObjectTable }],
    })

    const connEpoch = connStore.getConnectionEpoch('pg-rep')
    const snap = makeSnapshot({ connectionId: 'pg-rep', database: 'app_db', schema: 'public' })

    // 1. DROP outcome_unknown -> offers snapshot-pinned verify_object_exists check, NO retry button
    const dropReport: MigrationReport = {
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicityNonAtomic,
      overallStatus: 'outcome_unknown',
      stepResults: [
        { index: 0, targets: ['t1'], title: '删除表 t1', sql: 'DROP TABLE t1', outcome: StepOutcome.StepApplied },
        { index: 1, targets: ['t2'], title: '删除表 t2', sql: 'DROP TABLE t2', outcome: StepOutcome.StepOutcomeUnknown, recoveryFact: 'verify_object_exists', rawDbError: 'EOF after partial response' },
        { index: 2, targets: ['t3'], title: '删除表 t3', sql: 'DROP TABLE t3', outcome: StepOutcome.StepNotRun },
      ],
      requireInspectDdl: true,
      succeededCount: 1,
      failedCount: 0,
      unknownCount: 1,
    }
    uiStore.openDdlReportModal({
      connectionId: 'pg-rep',
      database: 'app_db',
      schema: 'public',
      report: dropReport,
      targetSnapshot: snap,
      connEpoch,
      targetSummary: 'pg-rep · 127.0.0.1:5432 / app_db / public',
    })
    const modal = mount(DDLReportModal, { global: { stubs: { teleport: true } } })
    await flushPromises()

    expect(modal.find('[data-testid="ddl-report-unknown-banner"]').exists()).toBe(true)
    expect(modal.find('[data-testid="ddl-report-target-summary"]').text()).toContain('app_db / public')
    expect(modal.text()).not.toContain('重新执行')
    expect(modal.text()).not.toContain('立即重试')
    expect(modal.find('[data-testid="ddl-verify-objects-btn"]').exists()).toBe(true)
    expect(modal.find('[data-testid="ddl-verify-table-data-btn"]').exists()).toBe(false)

    await modal.find('[data-testid="ddl-verify-objects-btn"]').trigger('click')
    await flushPromises()
    expect(verifyDropSpy).toHaveBeenCalledWith({
      connectionId: 'pg-rep',
      database: 'app_db',
      schema: 'public',
      targets: ['t2'],
      targetSnapshot: snap,
    })
    expect(listTablesSpy).not.toHaveBeenCalled()
    expect(verifySpy).not.toHaveBeenCalled()
    expect(modal.find('[data-testid="ddl-verify-drop-results"]').text()).toContain('同名对象当前可见 (表)')
    expect(modal.find('[data-testid="ddl-verify-drop-time"]').text()).toContain('本批核对完成于')

    // 2. TRUNCATE outcome_unknown -> an independent read-only check inside the report, which stays open either way.
    const truncReport: MigrationReport = {
      action: CleanupAction.CleanupActionTruncate,
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      overallStatus: 'outcome_unknown',
      stepResults: [
        { index: 0, targets: ['orders'], title: '清空表 orders', sql: 'TRUNCATE TABLE "public"."orders" RESTRICT', outcome: StepOutcome.StepOutcomeUnknown, recoveryFact: 'verify_table_data', rawDbError: 'EOF' },
      ],
      requireInspectDdl: true,
      succeededCount: 0,
      failedCount: 0,
      unknownCount: 1,
    }
    uiStore.openDdlReportModal({
      connectionId: 'pg-rep',
      database: 'app_db',
      schema: 'public',
      report: truncReport,
      targetSnapshot: snap,
      connEpoch,
      targetSummary: 'pg-rep · 127.0.0.1:5432 / app_db / public',
    })
    await nextTick()

    expect(modal.find('[data-testid="ddl-verify-table-data-btn"]').exists()).toBe(true)
    expect(modal.find('[data-testid="ddl-verify-objects-btn"]').exists()).toBe(false)
    expect(modal.find('[data-testid="ddl-verify-table-note"]').text()).toContain('当前账号可见')

    // A failed check request is shown in the report, which stays open.
    verifySpy.mockRejectedValueOnce({ code: ErrorCode.ErrConnectionFailed, message: 'network error during verify', retrySafe: true })
    await modal.find('[data-testid="ddl-verify-table-data-btn"]').trigger('click')
    await flushPromises()
    expect(uiStore.ddlReportModal).not.toBeNull()
    expect(modal.find('[data-testid="ddl-verify-table-error"]').text()).toContain('network error during verify')

    // An open tab of the target with drafts is neither asked about nor read: the check has its own request, and the
    // report stays open with its unknown outcome.
    const gridEdit = useGridEditStore()
    const ordersTab = await wsStore.openTableBrowse('pg-rep', 'app_db', 'public', 'orders')
    gridEdit.addInsertRow(ordersTab.id)
    const browseCallsBefore = browseSpy.mock.calls.length
    const confirmSpy = vi.spyOn(uiStore, 'requestConfirm')
    verifySpy.mockResolvedValueOnce({ targets: [{ table: 'orders', status: CleanupVerifyStatus.VerifyHasVisibleRows }] })
    await modal.find('[data-testid="ddl-verify-table-data-btn"]').trigger('click')
    await flushPromises()
    expect(confirmSpy).not.toHaveBeenCalled()
    expect(browseSpy).toHaveBeenCalledTimes(browseCallsBefore)
    expect(gridEdit.hasChanges(ordersTab.id)).toBe(true)
    expect(uiStore.ddlReportModal).not.toBeNull()
    expect(modal.find('[data-testid="ddl-report-overall-badge"]').text()).toBe('存在结果未知步骤')
    expect(modal.find('[data-testid="ddl-verify-table-error"]').exists()).toBe(false)
    const rows = modal.findAll('[data-testid="ddl-verify-table-result"]')
    expect(rows.map((r) => [r.attributes('data-table'), r.attributes('data-status')])).toEqual([
      ['orders', 'has_visible_rows'],
    ])
    expect(rows[0].text()).toContain('核对时有可见行')

    // 3. Target changed (e.g. SQLite a.db -> b.db): report displays original target and disables auto-verify!
    const sqConn = makeSqliteConn('sq-swap', {
      params: {
        host: '',
        port: 0,
        username: '',
        defaultDatabase: 'main',
        filePath: '/tmp/a.db',
        tls: { mode: 'disable' },
      },
    })
    connStore.connections.push(sqConn)
    connStore.activeMap['sq-swap'] = makeSqliteConnectResult('sq-swap')
    const sqEpoch = connStore.getConnectionEpoch('sq-swap')

    uiStore.openDdlReportModal({
      connectionId: 'sq-swap',
      database: 'main',
      schema: '',
      report: truncReport,
      targetSnapshot: makeSnapshot({
        connectionId: 'sq-swap',
        engine: EngineType.EngineSQLite,
        host: '',
        port: 0,
        filePath: '/tmp/a.db',
        database: 'main',
        schema: '',
      }),
      connEpoch: sqEpoch,
      targetSummary: 'local.db · /tmp/a.db',
    })
    await nextTick()
    expect(modal.find('[data-testid="ddl-verify-table-data-btn"]').exists()).toBe(true)

    // Mutate connection in store to point to b.db -> auto-verify button disappears and warning appears!
    connStore.connections = connStore.connections.map((c) =>
      c.id === 'sq-swap' ? { ...c, params: { ...c.params, filePath: '/tmp/b.db' } } : c,
    )
    await nextTick()
    expect(modal.find('[data-testid="ddl-report-target-changed-notice"]').exists()).toBe(true)
    expect(modal.find('[data-testid="ddl-report-target-summary"]').text()).toContain('/tmp/a.db')
    expect(modal.find('[data-testid="ddl-verify-table-data-btn"]').exists()).toBe(false)
  })

  it('locks draftless BrowseTab as stale when confirmed TRUNCATE auto-refresh fails, unlocking only after a later reload succeeds', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()

    const conn = makeConn({ id: 'pg-stale', name: 'pg-stale', driver: EngineType.EnginePostgres })
    connStore.connections = [conn]
    connStore.activeMap['pg-stale'] = makeConnectResult({ connectionId: 'pg-stale', currentDb: 'app_db' })

    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValueOnce(makeBrowseResponse('items'))
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)
    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])

    const tab = await wsStore.openTableBrowse('pg-stale', 'app_db', 'public', 'items')
    expect(wsStore.isBrowseTabStale(tab)).toBe(false)

    // Next browseTable (triggered by applyCleanupReport auto-refresh) FAILS!
    browseSpy.mockRejectedValueOnce(new Error('transient connection hiccup'))

    await wsStore.applyCleanupReport('pg-stale', 'app_db', 'public', {
      action: CleanupAction.CleanupActionTruncate,
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      overallStatus: 'succeeded',
      stepResults: [
        { index: 0, targets: ['items'], title: '清空表 items', sql: 'TRUNCATE TABLE "public"."items" RESTRICT', outcome: StepOutcome.StepApplied },
      ],
      mayAffectOtherTables: true,
      requireInspectDdl: false,
      succeededCount: 1,
      failedCount: 0,
      unknownCount: 0,
    })
    await flushPromises()

    // Old rows remain visible, tab.error is set, AND tab MUST STAY STALE (editing locked)!
    expect(tab.response?.rows).toHaveLength(1)
    expect(tab.error).not.toBeNull()
    expect(tab.staleConnectionNotice).toBeTruthy()
    expect(wsStore.isBrowseTabStale(tab)).toBe(true)

    // Subsequent reload succeeds -> clears staleConnectionNotice and unlocks!
    browseSpy.mockResolvedValueOnce({ ...makeBrowseResponse('items'), rows: [], totalRows: 0 })
    const ok = await wsStore.refreshBrowseTab(tab.id, { force: true, reloadDetail: true })
    expect(ok).toBe(true)
    expect(tab.staleConnectionNotice).toBe('')
    expect(wsStore.isBrowseTabStale(tab)).toBe(false)
    expect(tab.response?.rows).toHaveLength(0)
  })

  it('prevents objKey collisions with "::" in db/schema names and isolates cleanupExecuting lock by owner token', () => {
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()

    // Collision-free tuple keys: ("conn-1", "sales::archive", "public") != ("conn-1", "sales", "archive::public")
    const k1 = schemaStore.objKey('conn-1', 'sales::archive', 'public')
    const k2 = schemaStore.objKey('conn-1', 'sales', 'archive::public')
    expect(k1).not.toBe(k2)
    expect(schemaStore.parseObjKey(k1)).toEqual(['conn-1', 'sales::archive', 'public'])
    expect(schemaStore.parseObjKey(k2)).toEqual(['conn-1', 'sales', 'archive::public'])

    // Sibling schema invalidation clears other schemas in the same DB while preserving excluded schema & other DBs
    schemaStore.objectsMap[k1] = { tables: [], views: [], sequences: [], loaded: true, loading: false }
    const k1Sibling = schemaStore.objKey('conn-1', 'sales::archive', 'reporting')
    schemaStore.objectsMap[k1Sibling] = { tables: [], views: [], sequences: [], loaded: true, loading: false }
    schemaStore.objectsMap[k2] = { tables: [], views: [], sequences: [], loaded: true, loading: false }
    schemaStore.invalidateDatabaseOtherSchemas('conn-1', 'sales::archive', 'public')
    expect(schemaStore.objectsMap[k1]).toBeDefined()
    expect(schemaStore.objectsMap[k1Sibling]).toBeUndefined()
    expect(schemaStore.objectsMap[k2]).toBeDefined()

    // Owner-token cleanupExecuting lock: an older token cannot clear a newer execution's lock
    const token1 = uiStore.beginCleanupExecution()
    expect(uiStore.cleanupExecuting).toBe(true)
    const token2 = uiStore.beginCleanupExecution()
    uiStore.endCleanupExecution(token1)
    expect(uiStore.cleanupExecuting).toBe(true)
    uiStore.endCleanupExecution(token2)
    expect(uiStore.cleanupExecuting).toBe(false)
  })

  it('suppresses native F5 reload when DDLReportModal is open on a query tab and freezes copyDdls scope across schema switches', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    const pgConn = makeConn({ id: 'pg-ddl-copy', name: 'pg-copy', driver: EngineType.EnginePostgres })
    connStore.connections = [pgConn]
    connStore.activeMap['pg-ddl-copy'] = makeConnectResult({
      connectionId: 'pg-ddl-copy',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.schemasMap[schemaStore.dbKey('pg-ddl-copy', 'app_db')] = ['public', 'analytics']
    schemaStore.objectsMap[schemaStore.objKey('pg-ddl-copy', 'app_db', 'public')] = {
      tables: [
        { database: 'app_db', schema: 'public', name: 'orders', engine: 'heap', estimatedRows: 10, comment: '' },
        { database: 'app_db', schema: 'public', name: 'users', engine: 'heap', estimatedRows: 5, comment: '' },
      ],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }
    schemaStore.objectsMap[schemaStore.objKey('pg-ddl-copy', 'app_db', 'analytics')] = {
      tables: [{ database: 'app_db', schema: 'analytics', name: 'users', engine: 'heap', estimatedRows: 1, comment: '' }],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }

    const tab = (await wsStore.openDatabaseOverview('pg-ddl-copy', 'app_db', 'public'))!
    const ddlCalls: Array<{ schema: string; table: string }> = []
    let resolveFirstDdl!: (v: string) => void
    vi.spyOn(api, 'getTableDDL').mockImplementation((_connId, _db, schema, table) => {
      ddlCalls.push({ schema, table })
      if (ddlCalls.length === 1) {
        return new Promise<string>((resolve) => {
          resolveFirstDdl = resolve
        })
      }
      return Promise.resolve(`CREATE TABLE "${schema}"."${table}" (id int);`)
    })

    const view = mount(DatabaseOverviewView, { props: { tab, active: true } })
    await flushPromises()
    await view.find('[data-testid="overview-row-check-orders"]').setValue(true)
    await view.find('[data-testid="overview-row-check-users"]').setValue(true)
    await nextTick()

    // Start batch DDL copy while on 'public', then switch overview schema to 'analytics' mid-flight
    const copyDdlBtn = view.findAll('button').find((b) => b.text().includes('复制 DDL'))!
    await copyDdlBtn.trigger('click')
    wsStore.setOverviewSchema(tab.id, 'analytics')
    resolveFirstDdl('CREATE TABLE "public"."orders" (id int);')
    await flushPromises()

    // Both DDL fetches MUST stay pinned to 'public' (the scope selected at dispatch), never 'analytics'!
    expect(ddlCalls).toEqual([
      { schema: 'public', table: 'orders' },
      { schema: 'public', table: 'users' },
    ])

    // Verify F5 is suppressed while DDLReportModal is open even on a query tab
    const { useShortcuts } = await import('@/composables/useShortcuts')
    const Harness = {
      template: '<div />',
      setup() {
        useShortcuts()
        return {}
      },
    }
    const scWrapper = mount(Harness)
    vi.spyOn(api, 'openTabSession').mockResolvedValue({
      tabId: 'q-tab-1',
      connectionId: 'pg-ddl-copy',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'public',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      serverConnId: '100',
      readOnly: false,
    })
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue(null)
    vi.spyOn(api, 'listHistory').mockResolvedValue([])
    const qTab = await wsStore.openQueryTab('pg-ddl-copy', 'app_db', 'public', 'SELECT 1')
    expect(qTab).not.toBeNull()
    wsStore.setActiveTab(qTab!.id)
    uiStore.openDdlReportModal({
      connectionId: 'pg-ddl-copy',
      database: 'app_db',
      schema: 'public',
      connEpoch: connStore.getConnectionEpoch('pg-ddl-copy'),
      targetSummary: 'pg-copy · app_db · public',
      report: {
        action: CleanupAction.CleanupActionTruncate,
        planAtomicity: DDLAtomicity.AtomicitySingleStmt,
        overallStatus: 'outcome_unknown',
        stepResults: [],
        mayAffectOtherTables: true,
        requireInspectDdl: true,
        succeededCount: 0,
        failedCount: 0,
        unknownCount: 1,
      },
    })
    const f5Ev = new KeyboardEvent('keydown', { key: 'F5', cancelable: true })
    window.dispatchEvent(f5Ev)
    expect(f5Ev.defaultPrevented).toBe(true)
    scWrapper.unmount()
  })

  it('writes a table-data check back only to the report that asked: a closed or replaced report gets nothing', async () => {
    const connStore = useConnectionsStore()
    const uiStore = useUiStore()

    const conn = makeConn({ id: 'pg-verify-id', name: 'pg-verify-id', driver: EngineType.EnginePostgres })
    connStore.connections = [conn]
    connStore.activeMap['pg-verify-id'] = makeConnectResult({ connectionId: 'pg-verify-id', currentDb: 'app_db' })

    const browseSpy = vi.spyOn(api, 'browseTable').mockRejectedValue(new Error('unexpected browse'))
    const answers: Array<(res: CleanupVerifyResult) => void> = []
    const verifySpy = vi.spyOn(api, 'verifyCleanupTargets').mockImplementation(
      () =>
        new Promise((resolve) => {
          answers.push(resolve)
        }),
    )
    const answer = (status: CleanupVerifyStatus): CleanupVerifyResult => ({
      targets: [
        { table: 'orders', status },
        { table: 'items', status },
      ],
    })

    const truncReport: MigrationReport = {
      action: CleanupAction.CleanupActionTruncate,
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      overallStatus: 'outcome_unknown',
      stepResults: [
        {
          index: 0,
          targets: ['orders', 'items'],
          title: '合并清空 2 张表 (orders, items)',
          sql: 'TRUNCATE TABLE "public"."orders", "public"."items" RESTRICT',
          outcome: StepOutcome.StepOutcomeUnknown,
          recoveryFact: 'verify_table_data',
          rawDbError: 'EOF',
        },
      ],
      requireInspectDdl: true,
      succeededCount: 0,
      failedCount: 0,
      unknownCount: 1,
    }
    const openReport = (summary: string) =>
      uiStore.openDdlReportModal({
        connectionId: 'pg-verify-id',
        database: 'app_db',
        schema: 'public',
        report: truncReport,
        targetSnapshot: makeSnapshot({ connectionId: 'pg-verify-id', database: 'app_db', schema: 'public' }),
        connEpoch: connStore.getConnectionEpoch('pg-verify-id'),
        targetSummary: summary,
      })

    const modal = mount(DDLReportModal, { global: { stubs: { teleport: true } } })
    const verifyBtn = () => modal.find('[data-testid="ddl-verify-table-data-btn"]')
    const results = () => modal.find('[data-testid="ddl-verify-table-results"]')
    const shownStatuses = () =>
      modal.findAll('[data-testid="ddl-verify-table-result"]').map((r) => r.attributes('data-status'))

    // 1. Report A is closed while its check is in flight: the late answer is not shown to the next report.
    openReport('report A')
    await nextTick()
    await verifyBtn().trigger('click')
    await flushPromises()
    expect(verifySpy).toHaveBeenCalledTimes(1)
    expect(verifySpy.mock.calls[0][0].tables).toEqual(['orders', 'items'])
    uiStore.closeDdlReportModal()
    answers[0](answer(CleanupVerifyStatus.VerifyHasVisibleRows))
    await flushPromises()
    openReport('report B')
    await nextTick()
    expect(results().exists()).toBe(false)

    // 2. Report B is replaced by report C while B's check is in flight. C is usable at once, shows its own answer,
    // and B's late answer neither replaces it nor appears anywhere.
    await verifyBtn().trigger('click')
    await flushPromises()
    expect(verifyBtn().attributes('disabled')).toBeDefined()
    openReport('report C')
    const reportC = uiStore.ddlReportModal
    await nextTick()
    expect(verifyBtn().attributes('disabled')).toBeUndefined()
    await verifyBtn().trigger('click')
    await flushPromises()
    answers[2](answer(CleanupVerifyStatus.VerifyNoVisibleRows))
    await flushPromises()
    expect(shownStatuses()).toEqual(['no_visible_rows', 'no_visible_rows'])
    answers[1](answer(CleanupVerifyStatus.VerifyHasVisibleRows))
    await flushPromises()
    expect(uiStore.ddlReportModal).toBe(reportC)
    expect(shownStatuses()).toEqual(['no_visible_rows', 'no_visible_rows'])

    // 3. A report opened later shows no conclusion of an earlier one, and no check ever browsed a table.
    openReport('report D')
    await nextTick()
    expect(results().exists()).toBe(false)
    expect(browseSpy).not.toHaveBeenCalled()
  })

  it('shows the object-existence notice only to the report that asked, never after it was closed or replaced', async () => {
    const connStore = useConnectionsStore()
    const uiStore = useUiStore()

    const conn = makeConn({ id: 'pg-verify-obj', name: 'pg-verify-obj', driver: EngineType.EnginePostgres })
    connStore.connections = [conn]
    connStore.activeMap['pg-verify-obj'] = makeConnectResult({ connectionId: 'pg-verify-obj', currentDb: 'app_db' })

    let releaseVerify!: () => void
    const listTablesSpy = vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'verifyDropTargets').mockImplementation(
      () =>
        new Promise<DropVerifyResult>((resolve) => {
          releaseVerify = () => resolve({ targets: [{ target: 't1', status: DropVerifyStatus.DropVerifyNotFound }] })
        }),
    )

    const dropReport: MigrationReport = {
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      overallStatus: 'outcome_unknown',
      stepResults: [
        {
          index: 0,
          targets: ['t1'],
          title: '删除表 t1',
          sql: 'DROP TABLE "public"."t1" RESTRICT',
          outcome: StepOutcome.StepOutcomeUnknown,
          recoveryFact: 'verify_object_exists',
          rawDbError: 'EOF',
        },
      ],
      requireInspectDdl: true,
      succeededCount: 0,
      failedCount: 0,
      unknownCount: 1,
    }
    const openReport = (summary: string) =>
      uiStore.openDdlReportModal({
        connectionId: 'pg-verify-obj',
        database: 'app_db',
        schema: 'public',
        report: dropReport,
        targetSnapshot: makeSnapshot({ connectionId: 'pg-verify-obj', database: 'app_db', schema: 'public' }),
        connEpoch: connStore.getConnectionEpoch('pg-verify-obj'),
        targetSummary: summary,
      })

    const modal = mount(DDLReportModal, { global: { stubs: { teleport: true } } })

    // 1. Report A is replaced by report B while A's drop verify is in flight -> B gets no result from A.
    openReport('report A')
    await nextTick()
    await modal.find('[data-testid="ddl-verify-objects-btn"]').trigger('click')
    await flushPromises()
    openReport('report B')
    releaseVerify()
    await flushPromises()
    expect(modal.find('[data-testid="ddl-verify-drop-results"]').exists()).toBe(false)

    // 2. Report B is closed while its own drop verify is in flight -> nothing written back.
    await modal.find('[data-testid="ddl-verify-objects-btn"]').trigger('click')
    await flushPromises()
    uiStore.closeDdlReportModal()
    releaseVerify()
    await flushPromises()
    expect(modal.find('[data-testid="ddl-verify-drop-results"]').exists()).toBe(false)

    // 3. The report that asked is still open when drop verify returns -> its in-modal result is shown.
    openReport('report C')
    await nextTick()
    await modal.find('[data-testid="ddl-verify-objects-btn"]').trigger('click')
    await flushPromises()
    releaseVerify()
    await flushPromises()
    expect(modal.find('[data-testid="ddl-verify-drop-results"]').text()).toContain('当前账号目录中未见')
    expect(listTablesSpy).not.toHaveBeenCalled()
  })

  it('keeps a new report verifiable while an older report is still verifying, and a late old request does not unlock it', async () => {
    const connStore = useConnectionsStore()
    const uiStore = useUiStore()

    const conn = makeConn({ id: 'pg-verify-busy', name: 'pg-verify-busy', driver: EngineType.EnginePostgres })
    connStore.connections = [conn]
    connStore.activeMap['pg-verify-busy'] = makeConnectResult({ connectionId: 'pg-verify-busy', currentDb: 'app_db' })

    const releases: Array<() => void> = []
    const verifyDropSpy = vi.spyOn(api, 'verifyDropTargets').mockImplementation(
      () =>
        new Promise<DropVerifyResult>((resolve) => {
          releases.push(() => resolve({ targets: [{ target: 't1', status: DropVerifyStatus.DropVerifyNotFound }] }))
        }),
    )

    const openReport = (summary: string) =>
      uiStore.openDdlReportModal({
        connectionId: 'pg-verify-busy',
        database: 'app_db',
        schema: 'public',
        report: {
          action: CleanupAction.CleanupActionDrop,
          planAtomicity: DDLAtomicity.AtomicitySingleStmt,
          overallStatus: 'outcome_unknown',
          stepResults: [
            {
              index: 0,
              targets: ['t1'],
              title: '删除表 t1',
              sql: 'DROP TABLE "public"."t1" RESTRICT',
              outcome: StepOutcome.StepOutcomeUnknown,
              recoveryFact: 'verify_object_exists',
              rawDbError: 'EOF',
            },
          ],
          requireInspectDdl: true,
          succeededCount: 0,
          failedCount: 0,
          unknownCount: 1,
        },
        targetSnapshot: makeSnapshot({ connectionId: 'pg-verify-busy', database: 'app_db', schema: 'public' }),
        connEpoch: connStore.getConnectionEpoch('pg-verify-busy'),
        targetSummary: summary,
      })

    const modal = mount(DDLReportModal, { global: { stubs: { teleport: true } } })
    const verifyBtn = () => modal.find('[data-testid="ddl-verify-objects-btn"]')

    openReport('report A')
    await nextTick()
    await verifyBtn().trigger('click')
    await flushPromises()
    expect(verifyBtn().attributes('disabled')).toBeDefined()

    // Report B is usable at once, even though A's request has not returned yet.
    openReport('report B')
    await nextTick()
    expect(verifyBtn().attributes('disabled')).toBeUndefined()
    await verifyBtn().trigger('click')
    await flushPromises()
    expect(verifyDropSpy).toHaveBeenCalledTimes(2)
    expect(verifyBtn().attributes('disabled')).toBeDefined()

    // A returns late: B must stay busy until its own request finishes and receive none of A's result.
    releases[0]()
    await flushPromises()
    expect(verifyBtn().attributes('disabled')).toBeDefined()
    expect(modal.find('[data-testid="ddl-verify-drop-results"]').exists()).toBe(false)

    releases[1]()
    await flushPromises()
    expect(verifyBtn().attributes('disabled')).toBeUndefined()
    expect(modal.find('[data-testid="ddl-verify-drop-results"]').text()).toContain('当前账号目录中未见')
  })

  it('discards first loads that were still in flight when database or sibling-schema caches were invalidated', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()

    connStore.connections = [makeConn({ id: 'pg-cat', name: 'pg-cat', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-cat'] = makeConnectResult({ connectionId: 'pg-cat', currentDb: 'app_db' })

    const releaseCatalog: Array<() => void> = []
    vi.spyOn(api, 'fetchCompletionCatalog').mockImplementation(
      (_connId, db, schema) =>
        new Promise((resolve) => {
          releaseCatalog.push(() => resolve({ database: db, schema, tables: { dropped_view: ['id'] } }))
        }),
    )
    const releaseTables: Array<() => void> = []
    vi.spyOn(api, 'listTables').mockImplementation(
      (_connId, db, schema) =>
        new Promise((resolve) => {
          releaseTables.push(() =>
            resolve([{ database: db, schema, name: 'dropped_table', engine: 'heap', estimatedRows: 1, comment: '' }]),
          )
        }),
    )
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    const reportingKey = schemaStore.objKey('pg-cat', 'app_db', 'reporting')
    const publicKey = schemaStore.objKey('pg-cat', 'app_db', 'public')

    // 1. Sibling-schema invalidation (PG DROP ... CASCADE) while 'reporting' loads for the first time
    const siblingCatalog = schemaStore.loadCompletionCatalog('pg-cat', 'app_db', 'reporting')
    const siblingObjects = schemaStore.loadObjects('pg-cat', 'app_db', 'reporting')
    schemaStore.invalidateDatabaseOtherSchemas('pg-cat', 'app_db', 'public')
    releaseCatalog.shift()!()
    releaseTables.shift()!()
    expect(await siblingCatalog).toBeNull()
    expect(await siblingObjects).toBeNull()
    expect(schemaStore.catalogMap[reportingKey]).toBeUndefined()
    expect(schemaStore.objectsMap[reportingKey]).toBeUndefined()

    // 2. Whole-database eviction while 'public' loads for the first time
    const dbCatalog = schemaStore.loadCompletionCatalog('pg-cat', 'app_db', 'public')
    schemaStore.evictDatabaseCache('pg-cat', 'app_db')
    releaseCatalog.shift()!()
    expect(await dbCatalog).toBeNull()
    expect(schemaStore.catalogMap[publicKey]).toBeUndefined()

    // 3. A load started after the invalidation is current and caches normally
    const freshCatalog = schemaStore.loadCompletionCatalog('pg-cat', 'app_db', 'public')
    releaseCatalog.shift()!()
    expect(await freshCatalog).not.toBeNull()
    expect(schemaStore.catalogMap[publicKey]).toBeDefined()
  })

  it('lets the latest overview open win across connections while an earlier one is still loading schemas', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    connStore.connections = [
      makeConn({ id: 'pg-a', name: 'pg-a', driver: EngineType.EnginePostgres }),
      makeConn({ id: 'pg-b', name: 'pg-b', driver: EngineType.EnginePostgres }),
    ]
    connStore.activeMap['pg-a'] = makeConnectResult({ connectionId: 'pg-a', currentDb: 'db_a' })
    connStore.activeMap['pg-b'] = makeConnectResult({ connectionId: 'pg-b', currentDb: 'db_b' })
    schemaStore.schemasMap[schemaStore.dbKey('pg-b', 'db_b')] = ['public']

    let releaseSchemasA!: () => void
    vi.spyOn(api, 'listSchemaInfos').mockImplementation(
      () =>
        new Promise((resolve) => {
          releaseSchemasA = () => resolve(makeSchemaInfos(['public']))
        }),
    )
    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])

    const openA = wsStore.openDatabaseOverview('pg-a', 'db_a')
    const tabB = await wsStore.openDatabaseOverview('pg-b', 'db_b')
    expect(tabB?.connectionId).toBe('pg-b')
    expect(wsStore.activeTab?.id).toBe(tabB!.id)

    releaseSchemasA()
    expect(await openA).toBeNull()
    expect(wsStore.activeTab?.id).toBe(tabB!.id)
    expect(wsStore.tabs.some((t) => t.kind === 'overview' && t.connectionId === 'pg-a')).toBe(false)

    // Once it is the latest selection again, connection A opens normally from the cached schemas.
    const tabA = await wsStore.openDatabaseOverview('pg-a', 'db_a')
    expect(tabA?.connectionId).toBe('pg-a')
    expect(wsStore.activeTab?.id).toBe(tabA!.id)
  })

  it('publishes each cleanup report before releasing the lock, so a slow catalog refresh of an older cleanup never replaces a newer report', async () => {
    const connStore = useConnectionsStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'pg-order', name: 'pg-order', driver: EngineType.EnginePostgres, envColor: 'green' })]
    connStore.activeMap['pg-order'] = makeConnectResult({ connectionId: 'pg-order', currentDb: 'app_db' })
    const orderSchemaStore = useSchemaStore()
    seedPgCatalogScope(orderSchemaStore, 'pg-order', 'app_db', 'public', {
      schemas: ['public', 'archive'],
      tables: [{ name: 'a1' }, { name: 'a2' }],
    })
    seedPgCatalogScope(orderSchemaStore, 'pg-order', 'app_db', 'archive', {
      schemas: ['public', 'archive'],
      schemaOid: 2201,
      tables: [{ name: 'b1', oid: 10101 }],
    })
    mockPerTableDropPreview('pg-order')

    const reportA: MigrationReport = {
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicityNonAtomic,
      overallStatus: 'partial_applied',
      stepResults: [dropTableStep(0, 'a1', StepOutcome.StepApplied), dropTableStep(1, 'a2', StepOutcome.StepFailed)],
      requireInspectDdl: false,
      succeededCount: 1,
      failedCount: 1,
      unknownCount: 0,
    }
    const reportB: MigrationReport = {
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicityNonAtomic,
      overallStatus: 'outcome_unknown',
      stepResults: [dropTableStep(0, 'b1', StepOutcome.StepOutcomeUnknown)],
      requireInspectDdl: true,
      succeededCount: 0,
      failedCount: 0,
      unknownCount: 1,
    }
    vi.spyOn(api, 'dropObjects').mockImplementation(async (req) => (req.objects?.[0]?.name === 'a1' ? reportA : reportB))
    // The catalog refresh after cleanup A hangs until released; later reloads answer at once.
    let releaseA!: () => void
    const listTablesSpy = vi.spyOn(api, 'listTables').mockImplementation(() => {
      if (listTablesSpy.mock.calls.length === 1) {
        return new Promise((resolve) => {
          releaseA = () => resolve([])
        })
      }
      return Promise.resolve([])
    })
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    const shownReportTarget = () => uiStore.ddlReportModal?.report.stepResults?.[0]?.targets?.[0]

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    const runCleanup = async (schema: string, names: string[]) => {
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionDrop,
        connectionId: 'pg-order',
        database: 'app_db',
        schema,
        objects: names.map((name) => ({ kind: ObjectKind.ObjectTable, name })),
      })
      await flushPromises()
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
    }

    // A's report is shown while its catalog refresh is still running, and the lock is already released.
    await runCleanup('public', ['a1', 'a2'])
    expect(listTablesSpy).toHaveBeenCalledTimes(1)
    expect(shownReportTarget()).toBe('a1')
    expect(uiStore.cleanupExecuting).toBe(false)
    expect(uiStore.cleanupModal).toBeNull()

    // B runs in another loaded schema ('archive') and reports an unknown outcome; A's refresh returning
    // afterwards must not bring A's report back.
    await runCleanup('archive', ['b1'])
    expect(shownReportTarget()).toBe('b1')
    releaseA()
    await flushPromises()
    expect(shownReportTarget()).toBe('b1')
    expect(uiStore.ddlReportModal?.report.overallStatus).toBe('outcome_unknown')
  })

  it('reports a successful cleanup at once and says the object list was refreshed only after that refresh succeeded', async () => {
    const connStore = useConnectionsStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'pg-ok', name: 'pg-ok', driver: EngineType.EnginePostgres, envColor: 'green' })]
    connStore.activeMap['pg-ok'] = makeConnectResult({ connectionId: 'pg-ok', currentDb: 'app_db' })
    seedPgCatalogScope(useSchemaStore(), 'pg-ok', 'app_db', 'public', {
      tables: [{ name: 't1', oid: 11001 }, { name: 't2', oid: 11002 }],
    })
    mockPerTableDropPreview('pg-ok')
    vi.spyOn(api, 'dropObjects').mockImplementation(async (req) => ({
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicityNonAtomic,
      overallStatus: 'succeeded',
      stepResults: [dropTableStep(0, req.objects?.[0]?.name ?? '', StepOutcome.StepApplied)],
      requireInspectDdl: false,
      succeededCount: 1,
      failedCount: 0,
      unknownCount: 0,
    }))
    const tableLoads: Array<{ resolve: () => void; reject: () => void }> = []
    vi.spyOn(api, 'listTables').mockImplementation(
      () =>
        new Promise((resolve, reject) => {
          tableLoads.push({
            resolve: () =>
              resolve([{ database: 'app_db', schema: 'public', name: 't2', oid: 11002, engine: '', estimatedRows: 0 }]),
            reject: () => reject({ code: ErrorCode.ErrInternal, message: 'list tables failed', retrySafe: true }),
          })
        }),
    )
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    const notifySpy = vi.spyOn(uiStore, 'notify')
    const notices = () => notifySpy.mock.calls.map(([kind, title, detail]) => `${kind}|${title}|${detail ?? ''}`)

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    const runCleanup = async (name: string) => {
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionDrop,
        connectionId: 'pg-ok',
        database: 'app_db',
        schema: 'public',
        objects: [{ kind: ObjectKind.ObjectTable, name }],
      })
      await flushPromises()
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
    }

    // The database result is reported at once, without claiming a refresh that has not finished.
    await runCleanup('t1')
    expect(tableLoads).toHaveLength(1)
    expect(notices()).toEqual(['success|删除完成|共执行 1 步'])
    tableLoads[0].resolve()
    await flushPromises()
    expect(notices()).toHaveLength(2)
    expect(notices()[1]).toMatch(/^info\|已刷新对象列表\|pg-ok/)

    // A failed refresh does not claim the list is current. The failure is announced exactly once, by the shared
    // object tree loader, naming the tree to reload.
    await runCleanup('t2')
    expect(notices()).toHaveLength(3)
    expect(notices()[2]).toBe('success|删除完成|共执行 1 步')
    tableLoads[1].reject()
    await flushPromises()
    expect(notices()).toHaveLength(4)
    expect(notices()[3]).toBe('error|加载对象列表失败|连接 pg-ok · 库 app_db · Schema public：list tables failed')
    expect(notices().filter((n) => n.startsWith('info|已刷新对象列表|'))).toHaveLength(1)
  })

  it('stops a bound browse refresh that waited on the draft confirm once its caller is gone or the connection changed', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'pg-draft', name: 'pg-draft', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-draft'] = makeConnectResult({ connectionId: 'pg-draft', currentDb: 'app_db' })
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)
    const browseSpy = vi.spyOn(api, 'browseTable').mockImplementation(async (req) => makeBrowseResponse(req.table))
    vi.spyOn(api, 'disconnect').mockResolvedValue()

    const tab = await wsStore.openTableBrowse('pg-draft', 'app_db', 'public', 'orders')
    gridEdit.addInsertRow(tab.id)
    expect(browseSpy).toHaveBeenCalledTimes(1)

    // A caller bound to this connection epoch, which may stop wanting the load while the confirm is open.
    let wanted = true
    const epoch = connStore.getConnectionEpoch('pg-draft')
    const boundRefresh = () => wsStore.refreshBrowseTab(tab.id, { expectedConnEpoch: epoch, guard: () => wanted })

    // 1. The caller is gone while the discard-draft confirm is open: confirming sends nothing.
    const first = boundRefresh()
    await flushPromises()
    expect(uiStore.confirmDialog).not.toBeNull()
    wanted = false
    uiStore.resolveConfirm(true)
    expect(await first).toBe(false)
    expect(browseSpy).toHaveBeenCalledTimes(1)
    expect(gridEdit.hasChanges(tab.id)).toBe(true)

    // 2. The connection is switched while the confirm is open: nothing reaches the new target.
    wanted = true
    const second = boundRefresh()
    await flushPromises()
    expect(uiStore.confirmDialog).not.toBeNull()
    await connStore.disconnect('pg-draft')
    connStore.activeMap['pg-draft'] = makeConnectResult({ connectionId: 'pg-draft', currentDb: 'other_db' })
    uiStore.resolveConfirm(true)
    expect(await second).toBe(false)
    expect(browseSpy).toHaveBeenCalledTimes(1)
    expect(gridEdit.hasChanges(tab.id)).toBe(true)
  })

  it('discards first loads still in flight when a cleanup or a SQL DDL refreshes their schema', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    connStore.connections = [makeConn({ id: 'pg-ddl', name: 'pg-ddl', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-ddl'] = makeConnectResult({ connectionId: 'pg-ddl', currentDb: 'app_db' })

    // Each response lists the table that existed when its request was sent; every DDL bumps the generation.
    let generation = 0
    const pendingCatalogs: Array<() => void> = []
    const catalogSpy = vi.spyOn(api, 'fetchCompletionCatalog').mockImplementation((_connId, db, schema) => {
      const table = `t_gen${generation}`
      return new Promise((resolve) => {
        pendingCatalogs.push(() => resolve({ database: db, schema, tables: { [table]: ['id'] } }))
      })
    })
    const pendingTables: Array<() => void> = []
    const tablesSpy = vi.spyOn(api, 'listTables').mockImplementation((_connId, db, schema) => {
      const table = `t_gen${generation}`
      return new Promise((resolve) => {
        pendingTables.push(() => resolve([{ database: db, schema, name: table, engine: 'heap', estimatedRows: 0, comment: '' }]))
      })
    })
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    const releaseAll = async () => {
      while (pendingCatalogs.length > 0 || pendingTables.length > 0) {
        pendingCatalogs.shift()?.()
        pendingTables.shift()?.()
        await flushPromises()
      }
    }
    const cachedTables = (schema: string) => {
      const key = schemaStore.objKey('pg-ddl', 'app_db', schema)
      return {
        catalog: Object.keys(schemaStore.catalogMap[key]?.tables ?? {}),
        objects: (schemaStore.objectsMap[key]?.tables ?? []).map((t) => t.name),
      }
    }

    // 1. Cleanup: the first completion catalog load of 'public' is still in flight when the DROP report arrives.
    const firstCatalog = schemaStore.loadCompletionCatalog('pg-ddl', 'app_db', 'public')
    generation = 1
    const refreshed = wsStore.applyCleanupReport('pg-ddl', 'app_db', 'public', {
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      overallStatus: 'succeeded',
      stepResults: [dropTableStep(0, 't_gen0', StepOutcome.StepApplied)],
      requireInspectDdl: false,
      succeededCount: 1,
      failedCount: 0,
      unknownCount: 0,
    })
    // Both reloads are dispatched before applyCleanupReport returns, so the old response is already stale.
    expect(catalogSpy).toHaveBeenCalledTimes(2)
    expect(tablesSpy).toHaveBeenCalledTimes(1)
    pendingCatalogs.shift()!()
    expect(await firstCatalog).toBeNull()
    expect(cachedTables('public').catalog).toEqual([])
    await releaseAll()
    const refreshedResult = await refreshed
    expect(refreshedResult.current()).toEqual({ objects: 'refreshed', catalog: 'refreshed' })
    expect(cachedTables('public')).toEqual({ catalog: ['t_gen1'], objects: ['t_gen1'] })

    // 2. SQL DDL: first loads of the schema list and of the 'reporting' objects and catalog are in flight
    // when the DDL result arrives.
    const pendingSchemas: Array<() => void> = []
    const schemasSpy = vi.spyOn(api, 'listSchemaInfos').mockImplementation(() => {
      const schemas = generation >= 2 ? ['public', 'reporting', 'staging'] : ['public', 'reporting']
      return new Promise((resolve) => {
        pendingSchemas.push(() => resolve(makeSchemaInfos(schemas)))
      })
    })
    const firstSchemas = schemaStore.loadSchemas('pg-ddl', 'app_db')
    const firstObjects = schemaStore.loadObjects('pg-ddl', 'app_db', 'reporting')
    const firstReportingCatalog = schemaStore.loadCompletionCatalog('pg-ddl', 'app_db', 'reporting')
    generation = 2
    const applied = schemaStore.applySchemaChanges('pg-ddl', {
      changedSchemas: ['app_db'],
      changedObjects: [{ database: 'app_db', schema: 'reporting' }],
    })
    expect(schemasSpy).toHaveBeenCalledTimes(2)
    expect(tablesSpy).toHaveBeenCalledTimes(3)
    expect(catalogSpy).toHaveBeenCalledTimes(4)
    pendingSchemas.shift()!()
    pendingTables.shift()!()
    pendingCatalogs.shift()!()
    expect(await firstSchemas).toBeNull()
    expect(await firstObjects).toBeNull()
    expect(await firstReportingCatalog).toBeNull()
    pendingSchemas.shift()!()
    await releaseAll()
    await applied
    expect(schemaStore.schemasMap[schemaStore.dbKey('pg-ddl', 'app_db')]).toEqual(['public', 'reporting', 'staging'])
    expect(cachedTables('reporting')).toEqual({ catalog: ['t_gen2'], objects: ['t_gen2'] })
  })

  it('drops the stale completion catalog before the DDL refresh and names a failed catalog refresh as such', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'pg-cat-fail', name: 'pg-cat-fail', driver: EngineType.EnginePostgres, envColor: 'green' })]
    connStore.activeMap['pg-cat-fail'] = makeConnectResult({ connectionId: 'pg-cat-fail', currentDb: 'app_db' })
    seedPgCatalogScope(schemaStore, 'pg-cat-fail', 'app_db', 'public', {
      tables: [{ name: 'gone_t', oid: 12001 }],
    })
    mockPerTableDropPreview('pg-cat-fail')
    vi.spyOn(api, 'dropObjects').mockResolvedValue({
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      overallStatus: 'succeeded',
      stepResults: [dropTableStep(0, 'gone_t', StepOutcome.StepApplied)],
      requireInspectDdl: false,
      succeededCount: 1,
      failedCount: 0,
      unknownCount: 0,
    })
    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    // 1st load: the catalog before the DROP. 2nd: the refresh after it fails. 3rd: the next access.
    const catalogAnswers: Array<() => Promise<CompletionCatalog>> = [
      async () => ({ database: 'app_db', schema: 'public', tables: { gone_t: ['id'] } }),
      async () => {
        throw { code: ErrorCode.ErrInternal, message: 'catalog read failed', retrySafe: true }
      },
      async () => ({ database: 'app_db', schema: 'public', tables: {} }),
    ]
    let releaseRefresh!: () => void
    const refreshGate = new Promise<void>((resolve) => {
      releaseRefresh = resolve
    })
    const catalogSpy = vi.spyOn(api, 'fetchCompletionCatalog').mockImplementation(async () => {
      const call = catalogSpy.mock.calls.length
      if (call === 2) await refreshGate
      return catalogAnswers[call - 1]()
    })
    const notifySpy = vi.spyOn(uiStore, 'notify')
    const notices = () => notifySpy.mock.calls.map(([kind, title]) => `${kind}|${title}`)
    const key = schemaStore.objKey('pg-cat-fail', 'app_db', 'public')

    await schemaStore.loadCompletionCatalog('pg-cat-fail', 'app_db', 'public')
    expect(Object.keys(schemaStore.catalogMap[key]?.tables ?? {})).toEqual(['gone_t'])

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    uiStore.openCleanupModal({
      action: CleanupAction.CleanupActionDrop,
      connectionId: 'pg-cat-fail',
      database: 'app_db',
      schema: 'public',
      objects: [{ kind: ObjectKind.ObjectTable, name: 'gone_t' }],
    })
    await flushPromises()
    await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
    await flushPromises()

    // The editor stops offering the dropped table as soon as the DROP is reported, while the refresh runs.
    expect(catalogSpy).toHaveBeenCalledTimes(2)
    expect(schemaStore.catalogMap[key]).toBeUndefined()

    releaseRefresh()
    await flushPromises()
    // The object list refreshed, only the catalog failed, and the notice says exactly that.
    expect(notices()).toEqual(['success|删除完成', 'warning|SQL 补全目录未能自动刷新'])
    expect(schemaStore.catalogMap[key]).toBeUndefined()

    // The next access loads the catalog again instead of reusing anything stale.
    const next = await schemaStore.loadCompletionCatalog('pg-cat-fail', 'app_db', 'public')
    expect(catalogSpy).toHaveBeenCalledTimes(3)
    expect(Object.keys(next?.tables ?? {})).toEqual([])
  })

  it('judges each refreshed cache when the notice is shown: an outdated or superseded refresh neither claims success nor warns', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'pg-race', name: 'pg-race', driver: EngineType.EnginePostgres, envColor: 'green' })]
    connStore.activeMap['pg-race'] = makeConnectResult({ connectionId: 'pg-race', currentDb: 'app_db' })
    const raceTables = ['a', 'b', 'c', 'd', 'e', 'f'].map((name, idx) => ({
      database: 'app_db',
      schema: 'public',
      name,
      oid: 13000 + idx + 1,
      engine: '',
      estimatedRows: 0,
    }))
    seedPgCatalogScope(schemaStore, 'pg-race', 'app_db', 'public', {
      tables: raceTables.map((t) => ({ name: t.name, oid: t.oid })),
    })
    mockPerTableDropPreview('pg-race')
    vi.spyOn(api, 'dropObjects').mockImplementation(async (req) => ({
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      overallStatus: 'succeeded',
      stepResults: [dropTableStep(0, req.objects?.[0]?.name ?? '', StepOutcome.StepApplied)],
      requireInspectDdl: false,
      succeededCount: 1,
      failedCount: 0,
      unknownCount: 0,
    }))
    type Gate = { resolve: () => void; reject: () => void }
    const failure = { code: ErrorCode.ErrInternal, message: 'metadata read failed', retrySafe: true }
    const tableLoads: Gate[] = []
    vi.spyOn(api, 'listTables').mockImplementation(
      () =>
        new Promise((resolve, reject) => {
          tableLoads.push({ resolve: () => resolve(raceTables), reject: () => reject(failure) })
        }),
    )
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    const catalogLoads: Gate[] = []
    vi.spyOn(api, 'fetchCompletionCatalog').mockImplementation(
      (_connId, db, schema) =>
        new Promise((resolve, reject) => {
          catalogLoads.push({ resolve: () => resolve({ database: db, schema, tables: {} }), reject: () => reject(failure) })
        }),
    )
    const notifySpy = vi.spyOn(uiStore, 'notify')
    const notices = () => notifySpy.mock.calls.map(([kind, title]) => `${kind}|${title}`)

    // The completion catalog of 'public' is cached, so every cleanup reloads it along with the object list.
    const firstCatalog = schemaStore.loadCompletionCatalog('pg-race', 'app_db', 'public')
    catalogLoads[0].resolve()
    await firstCatalog

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    const runCleanup = async (name: string) => {
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionDrop,
        connectionId: 'pg-race',
        database: 'app_db',
        schema: 'public',
        objects: [{ kind: ObjectKind.ObjectTable, name }],
      })
      await flushPromises()
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
    }

    // 1. A refreshes the object list while its catalog reload is still pending; then B's object list reload
    // fails. When A's catalog returns at last, A speaks for neither cache: no old success message appears.
    await runCleanup('a')
    tableLoads[0].resolve()
    await flushPromises()
    await runCleanup('b')
    tableLoads[1].reject()
    catalogLoads[2].resolve()
    await flushPromises()
    catalogLoads[1].resolve()
    await flushPromises()
    expect(notices()).toEqual(['success|删除完成', 'success|删除完成', 'error|加载对象列表失败'])
    expect(notifySpy.mock.calls[2][2]).toBe('连接 pg-race · 库 app_db · Schema public：metadata read failed')

    // Recover object list so C can run on a valid catalog, then let a superseding refresh take over.
    seedPgCatalogScope(schemaStore, 'pg-race', 'app_db', 'public', {
      tables: raceTables.map((t) => ({ name: t.name, oid: t.oid })),
    })

    // 2. C is superseded by a newer refresh D (e.g. SQL DDL / manual reload) that refreshes both caches:
    // C neither claims success nor warns when its older reloads return.
    notifySpy.mockClear()
    await runCleanup('c')
    const supersededD = schemaStore.refreshSchemaAfterDDL('pg-race', 'app_db', 'public')
    tableLoads[3].resolve()
    catalogLoads[4].resolve()
    await supersededD
    await flushPromises()
    tableLoads[2].resolve()
    catalogLoads[3].resolve()
    await flushPromises()
    expect(notices()).toEqual(['success|删除完成'])

    // 3. E is superseded by F, whose object list reload fails: the only failure notice is the loader's own,
    // for the scope it names, and E adds nothing when its older reloads return.
    notifySpy.mockClear()
    await runCleanup('e')
    const supersededF = schemaStore.refreshSchemaAfterDDL('pg-race', 'app_db', 'public')
    tableLoads[5].reject()
    catalogLoads[6].resolve()
    await supersededF
    await flushPromises()
    tableLoads[4].resolve()
    catalogLoads[5].resolve()
    await flushPromises()
    expect(notices()).toEqual(['success|删除完成', 'error|加载对象列表失败'])
  })

  it('keeps one shared notice naming the tree when a verification reload fails after its report was closed, and gives a newer report none of the old conclusion', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'pg-tree', name: 'pg-tree', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-tree'] = makeConnectResult({ connectionId: 'pg-tree', currentDb: 'app_db' })
    const tableLoads: Array<{ resolve: () => void; reject: () => void }> = []
    vi.spyOn(api, 'listTables').mockImplementation(
      () =>
        new Promise((resolve, reject) => {
          tableLoads.push({
            resolve: () => resolve([]),
            reject: () => reject({ code: ErrorCode.ErrInternal, message: 'list tables failed', retrySafe: true }),
          })
        }),
    )
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    const dropChecks: Array<{ resolve: () => void; reject: () => void }> = []
    vi.spyOn(api, 'verifyDropTargets').mockImplementation(
      () =>
        new Promise<DropVerifyResult>((resolve, reject) => {
          dropChecks.push({
            resolve: () => resolve({ targets: [{ target: 't1', status: DropVerifyStatus.DropVerifyNotFound }] }),
            reject: () => reject({ code: ErrorCode.ErrPlanInvalidated, message: 'target snapshot invalidated', retrySafe: false }),
          })
        }),
    )
    const notifySpy = vi.spyOn(uiStore, 'notify')
    const notices = () => notifySpy.mock.calls.map(([kind, title, detail]) => `${kind}|${title}|${detail ?? ''}`)

    const openReport = (schema: string) =>
      uiStore.openDdlReportModal({
        connectionId: 'pg-tree',
        database: 'app_db',
        schema,
        report: {
          action: CleanupAction.CleanupActionDrop,
          planAtomicity: DDLAtomicity.AtomicitySingleStmt,
          overallStatus: 'outcome_unknown',
          stepResults: [
            {
              index: 0,
              targets: ['t1'],
              title: '删除表 t1',
              sql: `DROP TABLE "${schema}"."t1" RESTRICT`,
              outcome: StepOutcome.StepOutcomeUnknown,
              recoveryFact: 'verify_object_exists',
              rawDbError: 'EOF',
            },
          ],
          requireInspectDdl: true,
          succeededCount: 0,
          failedCount: 0,
          unknownCount: 1,
        },
        targetSnapshot: makeSnapshot({ connectionId: 'pg-tree', database: 'app_db', schema }),
        connEpoch: connStore.getConnectionEpoch('pg-tree'),
        targetSummary: `report ${schema}`,
      })
    const modal = mount(DDLReportModal, { global: { stubs: { teleport: true } } })
    const verifyBtn = () => modal.find('[data-testid="ddl-verify-objects-btn"]')

    // 1. Report A (schema public) is closed while its drop verify runs, and report B (schema reporting) is opened.
    // A's failure does not leak into B or emit a stray toast; B's own check renders inside B.
    openReport('public')
    await nextTick()
    await verifyBtn().trigger('click')
    await flushPromises()
    uiStore.closeDdlReportModal()
    openReport('reporting')
    await nextTick()
    dropChecks[0].reject()
    await flushPromises()
    expect(modal.find('[data-testid="ddl-verify-drop-results"]').exists()).toBe(false)
    expect(notices()).toEqual([])

    // 2. B's own verification reports back to B inside the modal without touching the shared object tree.
    await verifyBtn().trigger('click')
    await flushPromises()
    dropChecks[1].resolve()
    await flushPromises()
    expect(modal.find('[data-testid="ddl-verify-drop-results"]').text()).toContain('当前账号目录中未见')
    expect(notices()).toEqual([])

    // 3. A failed shared tree load reports once with scope, and a superseded load failing late stays silent.
    const failedTreeLoad = schemaStore.loadObjects('pg-tree', 'app_db', 'public', true).catch(() => null)
    tableLoads[0].reject()
    await failedTreeLoad
    expect(notices()).toEqual(['error|加载对象列表失败|连接 pg-tree · 库 app_db · Schema public：list tables failed'])

    const publicKey = schemaStore.objKey('pg-tree', 'app_db', 'public')
    const older = schemaStore.loadObjects('pg-tree', 'app_db', 'public', true)
    const newer = schemaStore.loadObjects('pg-tree', 'app_db', 'public', true)
    tableLoads[2].resolve()
    await newer
    tableLoads[1].reject()
    expect(await older).toBeNull()
    expect(schemaStore.objectsMap[publicKey]?.loaded).toBe(true)
    expect(notices()).toHaveLength(1)
  })

  it('keeps a later tab selection active when an overview that was still loading its schemas returns', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    connStore.connections = [makeConn({ id: 'pg-focus', name: 'pg-focus', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-focus'] = makeConnectResult({ connectionId: 'pg-focus', currentDb: 'app_db' })
    const schemaLoads: Array<() => void> = []
    vi.spyOn(api, 'listSchemaInfos').mockImplementation(
      () =>
        new Promise((resolve) => {
          schemaLoads.push(() => resolve(makeSchemaInfos(['public'])))
        }),
    )
    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    wsStore.tabs.push(
      makeQueryTab({ id: 'q-sql', connectionId: 'pg-focus' }),
      makeQueryTab({ id: 'q-other', connectionId: 'pg-focus' }),
    )
    wsStore.setActiveTab('q-other')
    const overviewTabs = () => wsStore.tabs.filter((t) => t.kind === 'overview')

    // 1. The user clicks the SQL tab while the overview is still loading: the overview never takes the focus.
    const first = wsStore.openDatabaseOverview('pg-focus', 'app_db')
    wsStore.setActiveTab('q-sql')
    schemaLoads[0]()
    expect(await first).toBeNull()
    expect(wsStore.activeTab?.id).toBe('q-sql')
    expect(overviewTabs()).toHaveLength(0)

    // 2. Clicking the tab that is already shown is a selection too.
    schemaStore.evictDatabaseCache('pg-focus', 'app_db')
    const second = wsStore.openDatabaseOverview('pg-focus', 'app_db')
    wsStore.setActiveTab('q-sql')
    schemaLoads[1]()
    expect(await second).toBeNull()
    expect(wsStore.activeTab?.id).toBe('q-sql')
    expect(overviewTabs()).toHaveLength(0)

    // 3. Without a selection in between, the overview opens and takes the focus.
    const third = await wsStore.openDatabaseOverview('pg-focus', 'app_db')
    expect(third).not.toBeNull()
    expect(wsStore.activeTab?.id).toBe(third!.id)
  })

  it('opens an overview once from the reload that superseded its schema load, and not at all once the selection or the connection changed', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'pg-sch', name: 'pg-sch', driver: EngineType.EnginePostgres })]
    const markConnected = () => {
      connStore.activeMap['pg-sch'] = makeConnectResult({ connectionId: 'pg-sch', currentDb: 'app_db' })
    }
    markConnected()
    const schemaLoads: Array<{ resolve: (list: string[]) => void; reject: () => void }> = []
    const listSchemasSpy = vi.spyOn(api, 'listSchemaInfos').mockImplementation(
      () =>
        new Promise((resolve, reject) => {
          schemaLoads.push({
            resolve: (names) => resolve(makeSchemaInfos(names)),
            reject: () => reject({ code: ErrorCode.ErrInternal, message: 'list schemas failed', retrySafe: true }),
          })
        }),
    )
    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    vi.spyOn(api, 'disconnect').mockResolvedValue()
    const notifySpy = vi.spyOn(uiStore, 'notify')
    const overviewTabs = () => wsStore.tabs.filter((t) => t.kind === 'overview' && t.connectionId === 'pg-sch')
    const ddlChangesSchemas = () => schemaStore.applySchemaChanges('pg-sch', { changedSchemas: ['app_db'] })

    // 1. SQL DDL forces a reload while the first schema list load is pending. The first load is superseded;
    // the overview opens once, from the reload, with the schema the DDL created.
    const opening = wsStore.openDatabaseOverview('pg-sch', 'app_db')
    const ddl = ddlChangesSchemas()
    expect(listSchemasSpy).toHaveBeenCalledTimes(2)
    schemaLoads[0].resolve(['legacy'])
    await flushPromises()
    expect(overviewTabs()).toHaveLength(0)
    schemaLoads[1].resolve(['fresh'])
    const tab = await opening
    await ddl
    expect(tab?.schema).toBe('fresh')
    expect(overviewTabs()).toHaveLength(1)
    expect(wsStore.activeTab?.id).toBe(tab!.id)
    expect(listSchemasSpy).toHaveBeenCalledTimes(2)

    // 2. The user selects another tab before the reload returns: the overview is not opened.
    await wsStore.closeTab(tab!.id)
    wsStore.tabs.push(makeQueryTab({ id: 'q-sch', connectionId: 'pg-sch' }))
    schemaStore.evictDatabaseCache('pg-sch', 'app_db')
    const switched = wsStore.openDatabaseOverview('pg-sch', 'app_db')
    const ddl2 = ddlChangesSchemas()
    schemaLoads[2].resolve(['legacy'])
    await flushPromises()
    wsStore.setActiveTab('q-sch')
    schemaLoads[3].resolve(['fresh'])
    expect(await switched).toBeNull()
    await ddl2
    expect(overviewTabs()).toHaveLength(0)
    expect(wsStore.activeTab?.id).toBe('q-sch')

    // 3. The connection is closed before the reload returns: the overview is not opened either.
    schemaStore.evictDatabaseCache('pg-sch', 'app_db')
    const disconnected = wsStore.openDatabaseOverview('pg-sch', 'app_db')
    const ddl3 = ddlChangesSchemas()
    schemaLoads[4].resolve(['legacy'])
    await flushPromises()
    await connStore.disconnect('pg-sch')
    schemaLoads[5].resolve(['fresh'])
    expect(await disconnected).toBeNull()
    await ddl3
    expect(overviewTabs()).toHaveLength(0)

    // 4. A real failure is reported, naming the database, and the overview opens without a schema as before.
    markConnected()
    notifySpy.mockClear()
    const failing = wsStore.openDatabaseOverview('pg-sch', 'app_db')
    schemaLoads[6].reject()
    const failedTab = await failing
    expect(notifySpy.mock.calls.map(([kind, title, detail]) => `${kind}|${title}|${detail}`)).toEqual([
      'error|加载 Schema 列表失败|连接 pg-sch · 库 app_db：list schemas failed',
    ])
    expect(failedTab?.schema).toBe('')
    expect(listSchemasSpy).toHaveBeenCalledTimes(7)
  })

  it('drops a bound browse read that returns after its caller is gone: rows, error and drafts stay as they were', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'pg-own', name: 'pg-own', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-own'] = makeConnectResult({ connectionId: 'pg-own', currentDb: 'app_db' })
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)
    const reads: Array<{ resolve: () => void; reject: () => void }> = []
    const browseSpy = vi.spyOn(api, 'browseTable').mockImplementation((req) => {
      if (browseSpy.mock.calls.length === 1) return Promise.resolve(makeBrowseResponse(req.table))
      return new Promise((resolve, reject) => {
        const later = makeBrowseResponse(req.table)
        later.rows = [[{ kind: ValueKind.KindInt, text: '2' }, { kind: ValueKind.KindString, text: 'bob' }]]
        reads.push({
          resolve: () => resolve(later),
          reject: () => reject({ code: ErrorCode.ErrInternal, message: 'browse failed', retrySafe: true }),
        })
      })
    })

    const openedTab = await wsStore.openTableBrowse('pg-own', 'app_db', 'public', 'orders')
    if (!openedTab) throw new Error('browse tab not opened')
    const opened = openedTab
    const browseTab = () => {
      const t = wsStore.tabs.find((x) => x.id === opened.id)
      if (!t || t.kind !== 'browse') throw new Error('browse tab missing')
      return t
    }
    gridEdit.addInsertRow(opened.id)
    const shownName = () => browseTab().response?.rows?.[0]?.[1]?.text
    expect(shownName()).toBe('alice')

    // A caller bound to this connection epoch that may stop wanting the load while the read is in flight. It starts
    // the refresh and confirms discarding the drafts, so the read is sent.
    let wanted = true
    const epoch = connStore.getConnectionEpoch('pg-own')
    const startBoundRead = async () => {
      wanted = true
      const pending = wsStore.refreshBrowseTab(opened.id, { expectedConnEpoch: epoch, guard: () => wanted })
      await flushPromises()
      expect(uiStore.confirmDialog).not.toBeNull()
      uiStore.resolveConfirm(true)
      await flushPromises()
      return { pending }
    }

    // 1. The caller is gone before the rows arrive: they are not applied and the drafts are not discarded.
    const { pending: first } = await startBoundRead()
    expect(browseSpy).toHaveBeenCalledTimes(2)
    wanted = false
    reads[0].resolve()
    expect(await first).toBe(false)
    expect(shownName()).toBe('alice')
    expect(gridEdit.hasChanges(opened.id)).toBe(true)
    expect(browseTab().loading).toBe(false)

    // 2. The caller is gone before a failing read returns: the tab shows no error and keeps its drafts.
    const { pending: second } = await startBoundRead()
    expect(browseSpy).toHaveBeenCalledTimes(3)
    wanted = false
    reads[1].reject()
    expect(await second).toBe(false)
    expect(browseTab().error).toBeNull()
    expect(shownName()).toBe('alice')
    expect(gridEdit.hasChanges(opened.id)).toBe(true)
    expect(browseTab().loading).toBe(false)

    // 3. Control: while the caller still wants it, the same late read is applied and the drafts are discarded.
    const { pending: third } = await startBoundRead()
    expect(browseSpy).toHaveBeenCalledTimes(4)
    reads[2].resolve()
    expect(await third).toBe(true)
    expect(shownName()).toBe('bob')
    expect(gridEdit.hasChanges(opened.id)).toBe(false)
  })

  it('checks an unknown TRUNCATE only on click, on the original target, leaving a tab on page 8 with a filter and drafts untouched', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'pg-chk', name: 'pg-chk', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-chk'] = makeConnectResult({ connectionId: 'pg-chk', currentDb: 'app_db' })
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)
    const browseSpy = vi.spyOn(api, 'browseTable').mockImplementation(async (req) => makeBrowseResponse(req.table))
    const tables = ['orders', 'items', 'gone', 'now_view', 'hidden', 'swapped', 'locked', 'broken', 'after', 'stopped']
    // One row per label the check can produce, so the rows need not come from one run.
    const verifySpy = vi.spyOn(api, 'verifyCleanupTargets').mockResolvedValue({
      targets: [
        { table: 'orders', status: CleanupVerifyStatus.VerifyHasVisibleRows },
        { table: 'items', status: CleanupVerifyStatus.VerifyNoVisibleRows },
        { table: 'gone', status: CleanupVerifyStatus.VerifyTargetMissing },
        { table: 'now_view', status: CleanupVerifyStatus.VerifyKindChanged, actualKind: ObjectKind.ObjectView },
        { table: 'hidden', status: CleanupVerifyStatus.VerifyKindUnconfirmed },
        { table: 'swapped', status: CleanupVerifyStatus.VerifySchemaChanged },
        {
          table: 'locked',
          status: CleanupVerifyStatus.VerifyNoPrivilege,
          errorCode: ErrorCode.ErrReadOnlyDenied,
          rawDbError: 'permission denied for table locked',
        },
        {
          table: 'broken',
          status: CleanupVerifyStatus.VerifyFailed,
          errorCode: ErrorCode.ErrSessionLost,
          rawDbError: 'connection lost',
        },
        { table: 'after', status: CleanupVerifyStatus.VerifyNotChecked, disconnected: true },
        { table: 'stopped', status: CleanupVerifyStatus.VerifyNotChecked },
      ],
    })

    // The user browses orders on page 8 with a filter, and has a draft there.
    const opened = await wsStore.openTableBrowse('pg-chk', 'app_db', 'public', 'orders')
    wsStore.setBrowseFilterInput(opened.id, 'id > 100')
    await wsStore.applyBrowseFilter(opened.id)
    await wsStore.setBrowsePage(opened.id, 8)
    gridEdit.addInsertRow(opened.id)
    wsStore.markBrowseTabStale(opened.id, '对「orders」的清理操作结果未知，本地草稿已保留，请先核对数据库现状，切勿直接重试。')
    const browseTab = () => {
      const t = wsStore.tabs.find((x) => x.id === opened.id)
      if (!t || t.kind !== 'browse') throw new Error('browse tab missing')
      return t
    }
    expect(browseTab().page).toBe(8)
    expect(browseTab().appliedFilterWhere).toBe('id > 100')
    const before = {
      response: browseTab().response,
      notice: browseTab().staleConnectionNotice,
      browseCalls: browseSpy.mock.calls.length,
      activeTabId: wsStore.activeTabId,
      tabCount: wsStore.tabs.length,
    }

    const snap = makeSnapshot({ connectionId: 'pg-chk', database: 'app_db', schema: 'public' })
    uiStore.openDdlReportModal({
      connectionId: 'pg-chk',
      database: 'app_db',
      schema: 'public',
      report: {
        action: CleanupAction.CleanupActionTruncate,
        planAtomicity: DDLAtomicity.AtomicitySingleStmt,
        overallStatus: 'outcome_unknown',
        stepResults: [
          {
            index: 0,
            targets: tables,
            title: `合并清空 ${tables.length} 张表`,
            sql: `TRUNCATE TABLE ${tables.map((t) => `"public"."${t}"`).join(', ')} RESTRICT`,
            outcome: StepOutcome.StepOutcomeUnknown,
            recoveryFact: 'verify_table_data',
            rawDbError: 'EOF',
          },
        ],
        requireInspectDdl: true,
        succeededCount: 0,
        failedCount: 0,
        unknownCount: 1,
      },
      targetSnapshot: snap,
      connEpoch: connStore.getConnectionEpoch('pg-chk'),
      targetSummary: 'pg-chk · 127.0.0.1:5432 / app_db / public',
    })
    const modal = mount(DDLReportModal, { global: { stubs: { teleport: true } } })
    await flushPromises()

    // Showing the report reads nothing.
    expect(verifySpy).not.toHaveBeenCalled()
    expect(modal.find('[data-testid="ddl-verify-table-results"]').exists()).toBe(false)

    await modal.find('[data-testid="ddl-verify-table-data-btn"]').trigger('click')
    await flushPromises()

    // One request names the report's target and tables only, with no SQL, filter, page or order.
    expect(verifySpy).toHaveBeenCalledTimes(1)
    expect(verifySpy.mock.calls[0][0]).toEqual({
      connectionId: 'pg-chk',
      database: 'app_db',
      schema: 'public',
      tables,
      targetSnapshot: snap,
    })
    const rows = modal.findAll('[data-testid="ddl-verify-table-result"]')
    expect(rows.map((r) => [r.attributes('data-table'), r.attributes('data-status')])).toEqual([
      ['orders', 'has_visible_rows'],
      ['items', 'no_visible_rows'],
      ['gone', 'target_missing'],
      ['now_view', 'kind_changed'],
      ['hidden', 'kind_unconfirmed'],
      ['swapped', 'schema_changed'],
      ['locked', 'no_privilege'],
      ['broken', 'failed'],
      ['after', 'not_checked'],
      ['stopped', 'not_checked'],
    ])
    expect(rows[0].text()).toContain('核对时有可见行 (当前账号可见)')
    expect(rows[1].text()).toContain('核对时无可见行')
    expect(rows[2].text()).toContain('无法核对：原名称下未找到该表')
    expect(rows[3].text()).toContain('该名称现在是视图，未读取')
    // A name the catalog does not show was neither confirmed to be a table nor read.
    expect(rows[4].text()).toContain('无法确认它是表，未读取')
    // A schema renamed during the check leaves the bound object unconfirmed, so nothing was read.
    expect(rows[5].text()).toContain('核对期间所属 Schema 被改名或替换')
    expect(rows[5].text()).toContain('无法确认核对的是原表，未读取')
    expect(rows[5].text()).not.toContain('可见行')
    // A privilege refusal of any step is no write refusal, and keeps the server's own text.
    expect(rows[6].text()).toContain('当前账号无权核对该目标')
    expect(rows[6].text()).toContain('permission denied for table locked')
    expect(rows[6].text()).not.toContain('写入')
    expect(rows[7].text()).toContain('无法核对：读取失败')
    expect(rows[7].text()).toContain('connection lost')
    // Only a confirmed lost connection is given as the reason; otherwise the run was aborted.
    expect(rows[8].text()).toContain('未核对：连接已断开，本表未核对')
    expect(rows[9].text()).toContain('未核对：核对已中止，本表未核对')
    expect(rows[9].text()).not.toContain('断开')
    expect(modal.find('[data-testid="ddl-verify-table-time"]').text()).toContain('本批核对完成于')
    expect(modal.find('[data-testid="ddl-verify-table-time"]').text()).toContain('各表结果仅说明各自读取当时的现状')

    // The report stays open with its unknown outcome, and the tab keeps page 8, the filter, its rows and draft.
    expect(uiStore.ddlReportModal).not.toBeNull()
    expect(modal.find('[data-testid="ddl-report-unknown-banner"]').exists()).toBe(true)
    expect(modal.find('[data-testid="ddl-report-overall-badge"]').text()).toBe('存在结果未知步骤')
    expect(uiStore.confirmDialog).toBeNull()
    expect(browseSpy).toHaveBeenCalledTimes(before.browseCalls)
    expect(browseTab().page).toBe(8)
    expect(browseTab().appliedFilterWhere).toBe('id > 100')
    expect(browseTab().filterInput).toBe('id > 100')
    expect(browseTab().response).toBe(before.response)
    expect(browseTab().staleConnectionNotice).toBe(before.notice)
    expect(gridEdit.hasChanges(opened.id)).toBe(true)
    expect(wsStore.activeTabId).toBe(before.activeTabId)
    expect(wsStore.tabs).toHaveLength(before.tabCount)

    // When the TRUNCATE check request fails before returning results, only the error reason is shown (no timestamp).
    verifySpy.mockRejectedValueOnce({
      code: ErrorCode.ErrUnsupported,
      message: '原内存库仅存在于原会话，无法通过独立连接核实',
      retrySafe: false,
    })
    await modal.find('[data-testid="ddl-verify-table-data-btn"]').trigger('click')
    await flushPromises()
    expect(modal.find('[data-testid="ddl-verify-table-error"]').text()).toContain('原内存库仅存在于原会话')
    expect(modal.find('[data-testid="ddl-verify-table-time"]').exists()).toBe(false)
  })

  it('treats a PG DROP of only a partitioned parent as reaching a child partition in another schema: submitting and commit-unknown block, a draft is kept and marked stale', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()

    connStore.connections = [
      makeConn({ id: 'pg-part', name: 'pg-part', driver: EngineType.EnginePostgres, envColor: 'green' }),
    ]
    connStore.activeMap['pg-part'] = makeConnectResult({ connectionId: 'pg-part', currentDb: 'app_db' })
    seedPgCatalogScope(schemaStore, 'pg-part', 'app_db', 'public', {
      tables: [{ name: 'events', oid: 14001 }],
    })
    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)
    vi.spyOn(api, 'browseTable').mockImplementation(async (req) => makeBrowseResponse(req.table))
    const partitionWarning = '删除分区父表可能同时删除未选中的分区；列拥有的序列也可能随所属对象删除'
    const dropSql = 'DROP TABLE "public"."events" RESTRICT'
    // The preview the backend now returns for a RESTRICT DROP that includes a table.
    vi.spyOn(api, 'previewCleanup').mockImplementation(async (req) => ({
      action: req.action,
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: 'pg-part' }),
      planAtomicity: DDLAtomicity.AtomicityNonAtomic,
      steps: [{ index: 0, targets: ['events'], title: '删除表 events', sql: dropSql }],
      warnings: [partitionWarning],
      mayAffectOtherTables: true,
      confirmTarget: 'app_db',
    }))
    const dropSpy = vi.spyOn(api, 'dropObjects').mockResolvedValue({
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicityNonAtomic,
      overallStatus: 'succeeded',
      stepResults: [{ index: 0, targets: ['events'], title: '删除表 events', sql: dropSql, outcome: StepOutcome.StepApplied }],
      mayAffectOtherTables: true,
      requireInspectDdl: false,
      succeededCount: 1,
      failedCount: 0,
      unknownCount: 0,
    })

    // A child partition of public.events in schema archive, and an unrelated archive table with the parent's name.
    const childTab = await wsStore.openTableBrowse('pg-part', 'app_db', 'archive', 'events_2025')
    const sameNameTab = await wsStore.openTableBrowse('pg-part', 'app_db', 'archive', 'events')
    const archiveKey = schemaStore.objKey('pg-part', 'app_db', 'archive')
    schemaStore.objectsMap[archiveKey] = { tables: [], views: [], sequences: [], loaded: true, loading: false }

    uiStore.openCleanupModal({
      action: CleanupAction.CleanupActionDrop,
      connectionId: 'pg-part',
      database: 'app_db',
      schema: 'public',
      objects: [{ name: 'events', kind: ObjectKind.ObjectTable }],
    })
    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    await flushPromises()
    const confirmBtn = () => modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement
    const banner = () => modal.find('[data-testid="cleanup-blocking-tabs-banner"]')
    expect(modal.find('[data-testid="cleanup-warnings"]').text()).toContain(partitionWarning)
    expect(modal.find('[data-testid="cleanup-preview-binding-note"]').text()).toContain('预览不访问目标库')
    expect(banner().exists()).toBe(false)
    expect(confirmBtn().disabled).toBe(false)

    // 1. The child partition tab is submitting a grid write: the DROP is blocked.
    gridEdit.beginSubmitting(childTab.id, 'plan-child')
    await nextTick()
    expect(banner().text()).toContain(childTab.title)
    expect(confirmBtn().disabled).toBe(true)
    gridEdit.finishSubmittingIdle(childTab.id)
    await nextTick()
    expect(banner().exists()).toBe(false)

    // 2. The child partition tab holds a batch whose commit is unknown: blocked as well.
    gridEdit.setCommitUnknown(childTab.id, {
      error: { code: ErrorCode.ErrSessionLost, message: 'EOF', retrySafe: false },
      planId: 'plan-child',
      connEpoch: connStore.getConnectionEpoch('pg-part'),
      connectionId: 'pg-part',
      connectionName: 'pg-part',
      targetSummary: 'pg-part · app_db / archive',
      database: 'app_db',
      schema: 'archive',
      table: 'events_2025',
      deleteCount: 0,
      updateCount: 1,
      insertCount: 0,
      stepsPreview: [],
      refreshedOnSameTarget: false,
    })
    await nextTick()
    expect(banner().text()).toContain(childTab.title)
    expect(confirmBtn().disabled).toBe(true)
    gridEdit.resolveCommitUnknown(childTab.id)
    await nextTick()
    expect(banner().exists()).toBe(false)

    // 3. An ordinary draft does not block. After the DROP the tab keeps it and is marked stale, never dropped.
    gridEdit.addInsertRow(childTab.id)
    await nextTick()
    expect(banner().exists()).toBe(false)
    expect(confirmBtn().disabled).toBe(false)
    await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
    await flushPromises()
    expect(dropSpy).toHaveBeenCalledTimes(1)
    expect(childTab.staleConnectionNotice).toBeTruthy()
    expect(childTab.droppedNotice).toBeFalsy()
    expect(gridEdit.hasChanges(childTab.id)).toBe(true)
    // The same name in another schema is not taken for the dropped table, and is only marked stale.
    expect(sameNameTab.droppedNotice).toBeFalsy()
    expect(sameNameTab.staleConnectionNotice).toBeTruthy()
    // The other schema's cached object list is dropped, so a dropped partition does not linger in its tree.
    expect(schemaStore.objectsMap[archiveKey]).toBeUndefined()
  })

  it('reports which step removed each target, and claims nothing for a report without that attribution', async () => {
    const connStore = useConnectionsStore()
    const uiStore = useUiStore()
    connStore.connections = [makeConn({ id: 'pg-attr', name: 'pg-attr', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-attr'] = makeConnectResult({ connectionId: 'pg-attr', currentDb: 'app_db' })

    // As the backend allocates the batch's removal records: step 0 removed orders itself and, along with it, the
    // selected orders_id_seq of step 1 and mt_a of the merged step 2, which stopped before sending anything.
    const attributed: MigrationReport = {
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicityNonAtomic,
      overallStatus: 'partial_applied',
      stepResults: [
        {
          ...dropTableStep(0, 'orders', StepOutcome.StepApplied),
          completion: StepCompletion.CompletionExplicit,
          alsoRemoved: [
            { target: 'orders_id_seq', step: 1 },
            { target: 'mt_a', step: 2 },
          ],
        },
        {
          index: 1,
          targets: ['orders_id_seq'],
          title: '删除序列 orders_id_seq',
          sql: 'DROP SEQUENCE "public"."orders_id_seq" RESTRICT',
          outcome: StepOutcome.StepApplied,
          completion: StepCompletion.CompletionCascaded,
          cascaded: [{ target: 'orders_id_seq', byStep: 0 }],
        },
        {
          index: 2,
          targets: ['mt_a', 'mt_b'],
          title: '合并删除 2 个表 (mt_a, mt_b)',
          sql: 'DROP TABLE "public"."mt_a", "public"."mt_b" RESTRICT',
          outcome: StepOutcome.StepFailed,
          errorCode: ErrorCode.ErrSchemaChanged,
          rawDbError:
            '本步的部分目标已随前序步骤删除 (mt_a 随步骤 1 删除)，其余目标 mt_b 本步未执行，现状未核实。继续执行需要改写预览中的 SQL，本步未发送 DROP，请刷新对象列表后重新预览',
          cascaded: [{ target: 'mt_a', byStep: 0 }],
        },
      ],
      mayAffectOtherTables: true,
      requireInspectDdl: false,
      succeededCount: 2,
      failedCount: 1,
      unknownCount: 0,
      removal: { targets: 3, explicitSteps: 1, cascaded: [{ byStep: 0, count: 2 }] },
    }
    // One explicit step, two targets removed along with it, three targets in all: mt_a counts although its own
    // step failed.
    expect(describeRemoval(attributed)).toBe('3 个目标已确认删除。1 个显式删除步骤成功，另 2 个目标随步骤 1 删除')

    const open = (report: MigrationReport) =>
      uiStore.openDdlReportModal({
        connectionId: 'pg-attr',
        database: 'app_db',
        schema: 'public',
        report,
        targetSnapshot: makeSnapshot({ connectionId: 'pg-attr' }),
        connEpoch: connStore.getConnectionEpoch('pg-attr'),
        targetSummary: 'pg-attr · app_db / public',
      })
    open(attributed)
    const modal = mount(DDLReportModal, { global: { stubs: { teleport: true } } })
    await flushPromises()

    expect(modal.find('[data-testid="ddl-report-completion-summary"]').text()).toBe(
      '3 个目标已确认删除。1 个显式删除步骤成功，另 2 个目标随步骤 1 删除',
    )
    const notes = modal.findAll('[data-testid="ddl-report-step-completion"]')
    expect(notes.map((n) => [n.attributes('data-completion'), n.text()])).toEqual([
      ['explicit', '本步显式执行成功，同时删除了已选的 orders_id_seq (步骤 2)、mt_a (步骤 3)'],
      ['cascaded', '原对象已由前序步骤连带删除：orders_id_seq 已随步骤 1 删除。本步未发送语句'],
      // Each name of the merged step is accounted for, and nothing is claimed about the one never read.
      ['', 'mt_a 已随步骤 1 删除；mt_b 本步未执行，现状未核实'],
    ])
    expect(modal.text()).not.toContain('仍在')
    // The five outcomes stay as they were.
    expect(modal.findAll('[data-testid="ddl-report-step"]').map((s) => s.attributes('data-outcome'))).toEqual([
      StepOutcome.StepApplied,
      StepOutcome.StepApplied,
      StepOutcome.StepFailed,
    ])

    // A report without attribution, as other operations are, only shows its outcomes.
    const plain: MigrationReport = {
      ...attributed,
      removal: undefined,
      stepResults: (attributed.stepResults ?? []).map(
        ({ completion: _c, cascaded: _k, alsoRemoved: _a, ...rest }) => rest,
      ),
    }
    expect(describeRemoval(plain)).toBeNull()
    open(plain)
    await nextTick()
    expect(modal.find('[data-testid="ddl-report-completion-summary"]').exists()).toBe(false)
    expect(modal.findAll('[data-testid="ddl-report-step-completion"]')).toHaveLength(0)
  })

  it('counts a target removed along on a step the stopped batch never ran, and keeps that step not run', async () => {
    const connStore = useConnectionsStore()
    const uiStore = useUiStore()
    connStore.connections = [makeConn({ id: 'pg-stop', name: 'pg-stop', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-stop'] = makeConnectResult({ connectionId: 'pg-stop', currentDb: 'app_db' })
    const stopped: MigrationReport = {
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicityNonAtomic,
      overallStatus: 'partial_applied',
      stepResults: [
        {
          ...dropTableStep(0, 'orders', StepOutcome.StepApplied),
          completion: StepCompletion.CompletionExplicit,
          alsoRemoved: [{ target: 'orders_id_seq', step: 2 }],
        },
        {
          index: 1,
          targets: ['free_seq'],
          title: '删除序列 free_seq',
          sql: 'DROP SEQUENCE "public"."free_seq" RESTRICT',
          outcome: StepOutcome.StepFailed,
          errorCode: ErrorCode.ErrReadOnlyDenied,
          rawDbError: 'must be owner of sequence free_seq',
        },
        {
          index: 2,
          targets: ['orders_id_seq'],
          title: '删除序列 orders_id_seq',
          sql: 'DROP SEQUENCE "public"."orders_id_seq" RESTRICT',
          outcome: StepOutcome.StepNotRun,
          cascaded: [{ target: 'orders_id_seq', byStep: 0 }],
        },
      ],
      mayAffectOtherTables: true,
      requireInspectDdl: false,
      succeededCount: 1,
      failedCount: 1,
      unknownCount: 0,
      removal: { targets: 2, explicitSteps: 1, cascaded: [{ byStep: 0, count: 1 }] },
    }
    uiStore.openDdlReportModal({
      connectionId: 'pg-stop',
      database: 'app_db',
      schema: 'public',
      report: stopped,
      targetSnapshot: makeSnapshot({ connectionId: 'pg-stop' }),
      connEpoch: connStore.getConnectionEpoch('pg-stop'),
      targetSummary: 'pg-stop · app_db / public',
    })
    const modal = mount(DDLReportModal, { global: { stubs: { teleport: true } } })
    await flushPromises()
    expect(modal.find('[data-testid="ddl-report-completion-summary"]').text()).toBe(
      '2 个目标已确认删除。1 个显式删除步骤成功，另 1 个目标随步骤 1 删除',
    )
    const notes = modal.findAll('[data-testid="ddl-report-step-completion"]')
    expect(notes.map((n) => n.text())).toEqual([
      '本步显式执行成功，同时删除了已选的 orders_id_seq (步骤 3)',
      'orders_id_seq 已随步骤 1 删除',
    ])
    expect(modal.findAll('[data-testid="ddl-report-step"]').map((s) => s.attributes('data-outcome'))).toEqual([
      StepOutcome.StepApplied,
      StepOutcome.StepFailed,
      StepOutcome.StepNotRun,
    ])
  })

  it('names a target removed by an earlier step as done, not as an executed step, when the drop succeeds', async () => {
    const connStore = useConnectionsStore()
    const uiStore = useUiStore()
    connStore.connections = [
      makeConn({ id: 'pg-attr-ok', name: 'pg-attr-ok', driver: EngineType.EnginePostgres, envColor: 'green' }),
    ]
    connStore.activeMap['pg-attr-ok'] = makeConnectResult({ connectionId: 'pg-attr-ok', currentDb: 'app_db' })
    seedPgCatalogScope(useSchemaStore(), 'pg-attr-ok', 'app_db', 'public', {
      tables: [{ name: 'orders', oid: 15001 }],
      sequences: [{ name: 'orders_id_seq', oid: 15002 }],
    })
    vi.spyOn(api, 'listTables').mockResolvedValue([
      { database: 'app_db', schema: 'public', name: 'orders', oid: 15001, engine: '', estimatedRows: 0 },
    ])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([
      { database: 'app_db', schema: 'public', name: 'orders_id_seq', kind: ObjectKind.ObjectSequence, oid: 15002 },
    ])
    vi.spyOn(api, 'previewCleanup').mockImplementation(async (req) => ({
      action: req.action,
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: 'pg-attr-ok' }),
      planAtomicity: DDLAtomicity.AtomicityNonAtomic,
      steps: [
        { index: 0, targets: ['orders'], title: '删除表 orders', sql: 'DROP TABLE "public"."orders" RESTRICT' },
        { index: 1, targets: ['orders_id_seq'], title: '删除序列 orders_id_seq', sql: 'DROP SEQUENCE "public"."orders_id_seq" RESTRICT' },
      ],
      mayAffectOtherTables: true,
      confirmTarget: 'app_db',
    }))
    // The report as the backend writes it for these completions: with attribution it carries the removal records
    // and their summary, without it neither.
    const succeeded = (completions: Array<StepCompletion | undefined>): MigrationReport => {
      const cascadedSeq = completions[1] === StepCompletion.CompletionCascaded
      return {
        action: CleanupAction.CleanupActionDrop,
        planAtomicity: DDLAtomicity.AtomicityNonAtomic,
        overallStatus: 'succeeded',
        stepResults: [
          {
            ...dropTableStep(0, 'orders', StepOutcome.StepApplied),
            completion: completions[0],
            ...(cascadedSeq ? { alsoRemoved: [{ target: 'orders_id_seq', step: 1 }] } : {}),
          },
          {
            index: 1,
            targets: ['orders_id_seq'],
            title: '删除序列 orders_id_seq',
            sql: 'DROP SEQUENCE "public"."orders_id_seq" RESTRICT',
            outcome: StepOutcome.StepApplied,
            completion: completions[1],
            ...(cascadedSeq ? { cascaded: [{ target: 'orders_id_seq', byStep: 0 }] } : {}),
          },
        ],
        mayAffectOtherTables: true,
        requireInspectDdl: false,
        succeededCount: 2,
        failedCount: 0,
        unknownCount: 0,
        ...(completions[0]
          ? {
              removal: cascadedSeq
                ? { targets: 2, explicitSteps: 1, cascaded: [{ byStep: 0, count: 1 }] }
                : { targets: 2, explicitSteps: 2 },
            }
          : {}),
      }
    }
    const dropSpy = vi.spyOn(api, 'dropObjects')
    const notifySpy = vi.spyOn(uiStore, 'notify')
    const successNotices = () =>
      notifySpy.mock.calls.filter(([kind]) => kind === 'success').map(([, title, detail]) => `${title}|${detail}`)
    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    const runDrop = async () => {
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionDrop,
        connectionId: 'pg-attr-ok',
        database: 'app_db',
        schema: 'public',
        objects: [
          { kind: ObjectKind.ObjectTable, name: 'orders' },
          { kind: ObjectKind.ObjectSequence, name: 'orders_id_seq' },
        ],
      })
      await flushPromises()
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
    }

    dropSpy.mockResolvedValueOnce(succeeded([StepCompletion.CompletionExplicit, StepCompletion.CompletionCascaded]))
    await runDrop()
    expect(successNotices()).toEqual(['删除完成|2 个目标已确认删除。1 个显式删除步骤成功，另 1 个目标随步骤 1 删除'])

    // Every step ran its own statement, or the report has no attribution: the step count stays the message.
    dropSpy.mockResolvedValueOnce(succeeded([StepCompletion.CompletionExplicit, StepCompletion.CompletionExplicit]))
    await runDrop()
    dropSpy.mockResolvedValueOnce(succeeded([undefined, undefined]))
    await runDrop()
    expect(successNotices().slice(1)).toEqual(['删除完成|共执行 2 步', '删除完成|共执行 2 步'])
  })

  it('reloads the scope and marks the tab stale, never dropped, when a step found its target replaced', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    connStore.connections = [makeConn({ id: 'pg-chg', name: 'pg-chg', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-chg'] = makeConnectResult({ connectionId: 'pg-chg', currentDb: 'app_db' })
    const listTablesSpy = vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)
    vi.spyOn(api, 'browseTable').mockImplementation(async (req) => makeBrowseResponse(req.table))
    const tab = await wsStore.openTableBrowse('pg-chg', 'app_db', 'public', 'v_orders')
    gridEdit.addInsertRow(tab.id)

    const failedView = (errorCode: ErrorCode): MigrationReport => ({
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      overallStatus: 'failed',
      stepResults: [
        {
          index: 0,
          targets: ['v_orders'],
          title: '删除视图 v_orders',
          sql: 'DROP VIEW "public"."v_orders" RESTRICT',
          outcome: StepOutcome.StepFailed,
          errorCode,
          rawDbError: 'x',
          ...(errorCode === ErrorCode.ErrSchemaChanged ? { changedTargets: ['v_orders'] } : {}),
        },
      ],
      mayAffectOtherTables: false,
      requireInspectDdl: false,
      succeededCount: 0,
      failedCount: 1,
      unknownCount: 0,
    })

    // Control: an ordinary failure changes nothing and reloads nothing.
    const untouched = await wsStore.applyCleanupReport('pg-chg', 'app_db', 'public', failedView(ErrorCode.ErrInternal))
    expect(untouched.objects).toBe('skipped')
    expect(tab.staleConnectionNotice).toBe('')
    expect(listTablesSpy).not.toHaveBeenCalled()

    // The name now holds another object: the tab keeps its draft and is marked stale, and the scope reloads.
    const refreshed = await wsStore.applyCleanupReport('pg-chg', 'app_db', 'public', failedView(ErrorCode.ErrSchemaChanged))
    expect(refreshed.objects).toBe('refreshed')
    expect(listTablesSpy).toHaveBeenCalledWith('pg-chg', 'app_db', 'public')
    expect(tab.staleConnectionNotice).toContain('清理时未能确认「v_orders」仍是本次清理开始时的对象，当前对象需重新读取')
    expect(tab.droppedNotice).toBeFalsy()
    expect(gridEdit.hasChanges(tab.id)).toBe(true)
  })

  it('marks only the replaced matview, not the view whose step stopped because of it', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    connStore.connections = [makeConn({ id: 'pg-cand', name: 'pg-cand', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-cand'] = makeConnectResult({ connectionId: 'pg-cand', currentDb: 'app_db' })
    const listViewsSpy = vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)
    vi.spyOn(api, 'browseTable').mockImplementation(async (req) => makeBrowseResponse(req.table))
    const viewTab = await wsStore.openTableBrowse('pg-cand', 'app_db', 'public', 'v_a')
    const matviewTab = await wsStore.openTableBrowse('pg-cand', 'app_db', 'public', 'mv_b')
    gridEdit.addInsertRow(viewTab.id)
    gridEdit.addInsertRow(matviewTab.id)

    // DROP VIEW v_a CASCADE was expected to remove the selected mv_b, but another object took mv_b's name: the
    // view's step stopped before sending anything, and the matview's step never ran.
    const report: MigrationReport = {
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicityNonAtomic,
      overallStatus: 'failed',
      stepResults: [
        {
          index: 0,
          targets: ['v_a'],
          title: '删除视图 v_a',
          sql: 'DROP VIEW "public"."v_a" CASCADE',
          outcome: StepOutcome.StepFailed,
          errorCode: ErrorCode.ErrSchemaChanged,
          rawDbError: '目标对象已变化：本步预计会连带删除已选的物化视图 mv_b，但原名下未找到预期对象，本步未发送 DROP，没有删除任何对象，请刷新对象列表后重新预览',
          changedTargets: ['mv_b'],
        },
        {
          index: 1,
          targets: ['mv_b'],
          title: '删除物化视图 mv_b',
          sql: 'DROP MATERIALIZED VIEW "public"."mv_b" CASCADE',
          outcome: StepOutcome.StepNotRun,
        },
      ],
      mayAffectOtherTables: true,
      requireInspectDdl: false,
      succeededCount: 0,
      failedCount: 1,
      unknownCount: 0,
      removal: { targets: 0, explicitSteps: 0 },
    }
    const refreshed = await wsStore.applyCleanupReport('pg-cand', 'app_db', 'public', report)
    expect(refreshed.objects).toBe('refreshed')
    expect(listViewsSpy).toHaveBeenCalledWith('pg-cand', 'app_db', 'public')
    // The view is as it was: nothing is said about it.
    expect(viewTab.staleConnectionNotice).toBe('')
    expect(viewTab.droppedNotice).toBeFalsy()
    // The matview's name led elsewhere during the cleanup: its tab keeps its draft and asks for a fresh read.
    expect(matviewTab.staleConnectionNotice).toContain('清理时未能确认「mv_b」仍是本次清理开始时的对象，当前对象需重新读取')
    expect(matviewTab.droppedNotice).toBeFalsy()
    expect(gridEdit.hasChanges(viewTab.id)).toBe(true)
    expect(gridEdit.hasChanges(matviewTab.id)).toBe(true)
  })

  it('keeps the draft of a tab whose object another step removed along, as its name may hold a new object', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    connStore.connections = [makeConn({ id: 'pg-reuse', name: 'pg-reuse', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-reuse'] = makeConnectResult({ connectionId: 'pg-reuse', currentDb: 'app_db' })
    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)
    vi.spyOn(api, 'browseTable').mockImplementation(async (req) => makeBrowseResponse(req.table))
    const parentTab = await wsStore.openTableBrowse('pg-reuse', 'app_db', 'public', 'events')
    const partitionTab = await wsStore.openTableBrowse('pg-reuse', 'app_db', 'public', 'events_2025')
    gridEdit.addInsertRow(partitionTab.id)

    // Step 0 dropped the partitioned parent and, along with it, the selected partition of step 1, which sent
    // nothing. Another session may have created a new events_2025 since.
    const report: MigrationReport = {
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicityNonAtomic,
      overallStatus: 'succeeded',
      stepResults: [
        {
          ...dropTableStep(0, 'events', StepOutcome.StepApplied),
          completion: StepCompletion.CompletionExplicit,
          alsoRemoved: [{ target: 'events_2025', step: 1 }],
        },
        {
          ...dropTableStep(1, 'events_2025', StepOutcome.StepApplied),
          completion: StepCompletion.CompletionCascaded,
          cascaded: [{ target: 'events_2025', byStep: 0 }],
        },
      ],
      mayAffectOtherTables: true,
      requireInspectDdl: false,
      succeededCount: 2,
      failedCount: 0,
      unknownCount: 0,
      removal: { targets: 2, explicitSteps: 1, cascaded: [{ byStep: 0, count: 1 }] },
    }
    await wsStore.applyCleanupReport('pg-reuse', 'app_db', 'public', report)
    // Both tabs are only matched by their names: each learns what happened to its original object, keeps its draft
    // and asks for a fresh read of the current one, with no definite verdict.
    expect(parentTab.droppedNotice).toBeFalsy()
    expect(parentTab.staleConnectionNotice).toContain('「events」的原对象已在步骤 1 删除，当前对象需重新读取')
    expect(partitionTab.droppedNotice).toBeFalsy()
    expect(partitionTab.staleConnectionNotice).toContain('「events_2025」的原对象已随步骤 1 删除，当前对象需重新读取')
    expect(gridEdit.hasChanges(partitionTab.id)).toBe(true)
  })

  it('pins DROP outcome_unknown verification to targetSnapshot, renders every status, handles missing/invalidated snapshots, and preserves outcome_unknown', async () => {
    const connStore = useConnectionsStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'pg-drop-chk', name: 'pg-drop-chk', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-drop-chk'] = makeConnectResult({ connectionId: 'pg-drop-chk', currentDb: 'app_db' })
    const listTablesSpy = vi.spyOn(api, 'listTables').mockResolvedValue([])
    const listViewsSpy = vi.spyOn(api, 'listViews').mockResolvedValue([])
    const listSeqSpy = vi.spyOn(api, 'listSequences').mockResolvedValue([])

    const snap = makeSnapshot({ connectionId: 'pg-drop-chk', database: 'app_db', schema: 'public', configVersion: 7 })
    const targets = ['t_vis', 'v_vis', 'mv_vis', 'seq_vis', 'other_vis', 'gone', 'denied', 'broken', 'disc', 'aborted']
    const verifyDropSpy = vi.spyOn(api, 'verifyDropTargets').mockResolvedValueOnce({
      targets: [
        { target: 't_vis', status: DropVerifyStatus.DropVerifyVisible, actualKind: ObjectKind.ObjectTable },
        { target: 'v_vis', status: DropVerifyStatus.DropVerifyVisible, actualKind: ObjectKind.ObjectView },
        { target: 'mv_vis', status: DropVerifyStatus.DropVerifyVisible, actualKind: ObjectKind.ObjectMatView },
        { target: 'seq_vis', status: DropVerifyStatus.DropVerifyVisible, actualKind: ObjectKind.ObjectSequence },
        { target: 'other_vis', status: DropVerifyStatus.DropVerifyVisible },
        { target: 'gone', status: DropVerifyStatus.DropVerifyNotFound },
        { target: 'denied', status: DropVerifyStatus.DropVerifyNoPrivilege, rawDbError: 'permission denied for schema public (SQLSTATE 42501)' },
        { target: 'broken', status: DropVerifyStatus.DropVerifyFailed, rawDbError: 'catalog timeout' },
        { target: 'disc', status: DropVerifyStatus.DropVerifyNotChecked, disconnected: true },
        { target: 'aborted', status: DropVerifyStatus.DropVerifyNotChecked, disconnected: false },
      ],
    })

    const report: MigrationReport = {
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      overallStatus: 'outcome_unknown',
      stepResults: [
        {
          index: 0,
          targets,
          title: '删除对象',
          sql: 'DROP TABLE "public"."t_vis" RESTRICT',
          outcome: StepOutcome.StepOutcomeUnknown,
          recoveryFact: 'verify_object_exists',
          rawDbError: 'EOF',
        },
      ],
      requireInspectDdl: true,
      succeededCount: 0,
      failedCount: 0,
      unknownCount: 1,
    }
    uiStore.openDdlReportModal({
      connectionId: 'pg-drop-chk',
      database: 'app_db',
      schema: 'public',
      report,
      targetSnapshot: snap,
      connEpoch: connStore.getConnectionEpoch('pg-drop-chk'),
      targetSummary: 'pg-drop-chk · 127.0.0.1:5432 / app_db / public',
    })
    const modal = mount(DDLReportModal, { global: { stubs: { teleport: true } } })
    await flushPromises()

    await modal.find('[data-testid="ddl-verify-objects-btn"]').trigger('click')
    await flushPromises()

    expect(verifyDropSpy).toHaveBeenCalledTimes(1)
    expect(verifyDropSpy).toHaveBeenCalledWith({
      connectionId: 'pg-drop-chk',
      database: 'app_db',
      schema: 'public',
      targets,
      targetSnapshot: snap,
    })
    expect(listTablesSpy).not.toHaveBeenCalled()
    expect(listViewsSpy).not.toHaveBeenCalled()
    expect(listSeqSpy).not.toHaveBeenCalled()

    const rows = modal.findAll('[data-testid="ddl-verify-drop-result"]')
    expect(rows.map((r) => [r.attributes('data-target'), r.attributes('data-status')])).toEqual([
      ['t_vis', 'visible'],
      ['v_vis', 'visible'],
      ['mv_vis', 'visible'],
      ['seq_vis', 'visible'],
      ['other_vis', 'visible'],
      ['gone', 'not_found'],
      ['denied', 'no_privilege'],
      ['broken', 'failed'],
      ['disc', 'not_checked'],
      ['aborted', 'not_checked'],
    ])
    expect(rows[0].text()).toContain('同名对象当前可见 (表)')
    expect(rows[1].text()).toContain('同名对象当前可见 (视图)')
    expect(rows[2].text()).toContain('同名对象当前可见 (物化视图)')
    expect(rows[3].text()).toContain('同名对象当前可见 (序列)')
    expect(rows[4].text()).toContain('同名对象当前可见 (其他类型)')
    expect(rows[5].text()).toContain('当前账号目录中未见')
    expect(rows[6].text()).toContain('无法核对：当前账号无权核对该目标')
    expect(rows[6].text()).toContain('permission denied for schema public (SQLSTATE 42501)')
    expect(rows[7].text()).toContain('无法核对：目录读取失败')
    expect(rows[7].text()).toContain('catalog timeout')
    expect(rows[8].text()).toContain('未核对：连接已断开，本对象未核对')
    expect(rows[9].text()).toContain('未核对：核对已中止，本对象未核对')
    expect(rows[9].text()).not.toContain('断开')
    expect(modal.find('[data-testid="ddl-verify-drop-time"]').text()).toContain('本批核对完成于')
    expect(modal.find('[data-testid="ddl-verify-drop-time"]').text()).toContain('即使同名对象当前可见也可能是事后重建的')
    expect(modal.find('[data-testid="ddl-report-overall-badge"]').text()).toBe('存在结果未知步骤')
    expect(uiStore.ddlReportModal).not.toBeNull()

    // Invalidated snapshot error from backend renders inside the modal without a completion timestamp.
    verifyDropSpy.mockRejectedValueOnce({
      code: ErrorCode.ErrPlanInvalidated,
      message: '无法确认仍是报告中的原执行目标，已停止核对，请手动连接原目标核实',
      retrySafe: false,
    })
    await modal.find('[data-testid="ddl-verify-objects-btn"]').trigger('click')
    await flushPromises()
    expect(modal.find('[data-testid="ddl-verify-drop-error"]').text()).toContain('请手动连接原目标核实')
    expect(modal.find('[data-testid="ddl-verify-drop-time"]').exists()).toBe(false)
    expect(modal.find('[data-testid="ddl-report-overall-badge"]').text()).toBe('存在结果未知步骤')

    // Missing snapshot refuses locally without calling verifyDropTargets or showing a completion timestamp.
    uiStore.openDdlReportModal({
      connectionId: 'pg-drop-chk',
      database: 'app_db',
      schema: 'public',
      report,
      connEpoch: connStore.getConnectionEpoch('pg-drop-chk'),
      targetSummary: 'pg-drop-chk · 127.0.0.1:5432 / app_db / public',
    })
    await nextTick()
    await modal.find('[data-testid="ddl-verify-objects-btn"]').trigger('click')
    await flushPromises()
    expect(verifyDropSpy).toHaveBeenCalledTimes(2)
    expect(modal.find('[data-testid="ddl-verify-drop-error"]').text()).toContain('报告缺少原执行目标信息')
    expect(modal.find('[data-testid="ddl-verify-drop-time"]').exists()).toBe(false)

    // Unknown PG DROP with guarded cascade candidates (verifyTargets) submits both table and owned sequence
    // (deduped), while step targets remain explicit SQL targets and the report stays outcome_unknown.
    const cascadeUnknownReport: MigrationReport = {
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicityNonAtomic,
      overallStatus: 'outcome_unknown',
      stepResults: [
        {
          index: 0,
          targets: ['a5_t'],
          verifyTargets: ['a5_t', 'a5_seq', 'a5_t'],
          title: '删除表 a5_t',
          sql: 'DROP TABLE "public"."a5_t" RESTRICT',
          outcome: StepOutcome.StepOutcomeUnknown,
          recoveryFact: 'verify_object_exists',
          rawDbError: 'EOF',
        },
        {
          index: 1,
          targets: ['a5_seq'],
          title: '删除序列 a5_seq',
          sql: 'DROP SEQUENCE "public"."a5_seq" RESTRICT',
          outcome: StepOutcome.StepNotRun,
        },
      ],
      requireInspectDdl: true,
      succeededCount: 0,
      failedCount: 0,
      unknownCount: 1,
    }
    verifyDropSpy.mockResolvedValueOnce({
      targets: [
        { target: 'a5_t', status: DropVerifyStatus.DropVerifyNotFound },
        { target: 'a5_seq', status: DropVerifyStatus.DropVerifyNotFound },
      ],
    })
    uiStore.openDdlReportModal({
      connectionId: 'pg-drop-chk',
      database: 'app_db',
      schema: 'public',
      report: cascadeUnknownReport,
      targetSnapshot: snap,
      connEpoch: connStore.getConnectionEpoch('pg-drop-chk'),
      targetSummary: 'pg-drop-chk · 127.0.0.1:5432 / app_db / public',
    })
    await nextTick()
    await modal.find('[data-testid="ddl-verify-objects-btn"]').trigger('click')
    await flushPromises()
    expect(verifyDropSpy).toHaveBeenLastCalledWith({
      connectionId: 'pg-drop-chk',
      database: 'app_db',
      schema: 'public',
      targets: ['a5_t', 'a5_seq'],
      targetSnapshot: snap,
    })
    expect(modal.findAll('[data-testid="ddl-verify-drop-result"]').map((r) => r.attributes('data-target'))).toEqual([
      'a5_t',
      'a5_seq',
    ])
    expect(modal.find('[data-testid="ddl-verify-drop-time"]').exists()).toBe(true)
    expect(modal.find('[data-testid="ddl-report-overall-badge"]').text()).toBe('存在结果未知步骤')

    // Preserved observations alongside a read-only transaction teardown warning render both results and warning,
    // while keeping outcome_unknown intact.
    verifyDropSpy.mockResolvedValueOnce({
      targets: [
        { target: 'a5_t', status: DropVerifyStatus.DropVerifyVisible, actualKind: ObjectKind.ObjectTable },
        { target: 'a5_seq', status: DropVerifyStatus.DropVerifyNotFound },
      ],
      batchWarning: '只读目录查询已完成，但结束只读事务失败：SQLITE_BUSY',
    })
    await modal.find('[data-testid="ddl-verify-objects-btn"]').trigger('click')
    await flushPromises()
    expect(modal.find('[data-testid="ddl-verify-drop-warning"]').text()).toContain('结束只读事务失败')
    const teardownRows = modal.findAll('[data-testid="ddl-verify-drop-result"]')
    expect(teardownRows[0].text()).toContain('同名对象当前可见 (表)')
    expect(teardownRows[1].text()).toContain('当前账号目录中未见')
    expect(modal.find('[data-testid="ddl-report-overall-badge"]').text()).toBe('存在结果未知步骤')
  })

  it('reports the latest completion catalog refresh failure once when applySchemaChanges takes over, and keeps superseded failures silent', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'pg-ddl-cat', name: 'pg-ddl-cat', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-ddl-cat'] = makeConnectResult({ connectionId: 'pg-ddl-cat', currentDb: 'app_db' })
    const failure = { code: ErrorCode.ErrInternal, message: 'catalog load failed', retrySafe: true }
    type Gate = { resolve: () => void; reject: () => void }
    const tableLoads: Gate[] = []
    vi.spyOn(api, 'listTables').mockImplementation(
      () =>
        new Promise((resolve, reject) => {
          tableLoads.push({ resolve: () => resolve([]), reject: () => reject(failure) })
        }),
    )
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    const catalogLoads: Gate[] = []
    vi.spyOn(api, 'fetchCompletionCatalog').mockImplementation(
      (_connId, db, schema) =>
        new Promise((resolve, reject) => {
          catalogLoads.push({
            resolve: () => resolve({ database: db, schema, tables: {} }),
            reject: () => reject(failure),
          })
        }),
    )
    const notifySpy = vi.spyOn(uiStore, 'notify')
    const notices = () => notifySpy.mock.calls.map(([kind, title]) => `${kind}|${title}`)

    // Seed cached catalog so refreshSchemaAfterDDL reloads it.
    const seed = schemaStore.loadCompletionCatalog('pg-ddl-cat', 'app_db', 'public')
    catalogLoads[0].resolve()
    await seed

    // 1. Cleanup refresh starts; SQL DDL applySchemaChanges supersedes it and its catalog reload fails ->
    //    exactly one warning is reported by applySchemaChanges; the older superseded catalog settling stays silent.
    const cleanupRefresh = schemaStore.refreshSchemaAfterDDL('pg-ddl-cat', 'app_db', 'public', { reloadObjects: true })
    const ddlTakeover = schemaStore.applySchemaChanges('pg-ddl-cat', {
      changedObjects: [{ database: 'app_db', schema: 'public' }],
    })
    tableLoads[1].resolve()
    catalogLoads[2].reject()
    await ddlTakeover
    tableLoads[0].resolve()
    catalogLoads[1].reject()
    const cleanupOutcome = (await cleanupRefresh).current()
    expect(cleanupOutcome.catalog).toBe('superseded')
    expect(notices()).toEqual(['warning|SQL 补全目录未能自动刷新'])

    // 2. A SQL DDL catalog reload that is itself superseded by a newer reload fails late -> silent.
    notifySpy.mockClear()
    const seed2 = schemaStore.loadCompletionCatalog('pg-ddl-cat', 'app_db', 'public')
    catalogLoads[3].resolve()
    await seed2

    const ddlFirst = schemaStore.applySchemaChanges('pg-ddl-cat', {
      changedObjects: [{ database: 'app_db', schema: 'public' }],
    })
    const ddlSecond = schemaStore.applySchemaChanges('pg-ddl-cat', {
      changedObjects: [{ database: 'app_db', schema: 'public' }],
    })
    tableLoads[3].resolve()
    catalogLoads[5].resolve()
    await ddlSecond
    tableLoads[2].resolve()
    catalogLoads[4].reject()
    await ddlFirst
    expect(notices()).toEqual([])
  })

  it('follows the replacement schema load when a superseded loadSchemas rejects, and stops openDatabaseOverview when the database is evicted', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'pg-sch-edge', name: 'pg-sch-edge', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-sch-edge'] = makeConnectResult({ connectionId: 'pg-sch-edge', currentDb: 'app_db' })
    const schemaLoads: Array<{ resolve: (list: string[]) => void; reject: () => void }> = []
    const listSchemasSpy = vi.spyOn(api, 'listSchemaInfos').mockImplementation(
      () =>
        new Promise((resolve, reject) => {
          schemaLoads.push({
            resolve: (names) => resolve(makeSchemaInfos(names)),
            reject: () => reject({ code: ErrorCode.ErrInternal, message: 'stale schemas err', retrySafe: true }),
          })
        }),
    )
    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    const notifySpy = vi.spyOn(uiStore, 'notify')
    const overviewTabs = () => wsStore.tabs.filter((t) => t.kind === 'overview' && t.connectionId === 'pg-sch-edge')

    // 1. Superseded loadSchemas rejects while replacement load is in flight: no error toast, follows replacement.
    const opening = wsStore.openDatabaseOverview('pg-sch-edge', 'app_db')
    const ddl = schemaStore.applySchemaChanges('pg-sch-edge', { changedSchemas: ['app_db'] })
    expect(listSchemasSpy).toHaveBeenCalledTimes(2)
    schemaLoads[0].reject()
    await flushPromises()
    expect(notifySpy).not.toHaveBeenCalled()
    expect(overviewTabs()).toHaveLength(0)

    schemaLoads[1].resolve(['fresh'])
    const openedTab = await opening
    await ddl
    expect(openedTab?.schema).toBe('fresh')
    expect(overviewTabs()).toHaveLength(1)
    expect(notifySpy).not.toHaveBeenCalled()

    // 1b. Replacement load finishes FIRST, then the older superseded load rejects late: loadSchemas resolves
    //     to null (never throws) and openDatabaseOverview still opens with the replacement schema and no error.
    await wsStore.closeTab(openedTab!.id)
    schemaStore.evictDatabaseCache('pg-sch-edge', 'app_db')
    const openingLate = wsStore.openDatabaseOverview('pg-sch-edge', 'app_db')
    const ddlLate = schemaStore.applySchemaChanges('pg-sch-edge', { changedSchemas: ['app_db'] })
    schemaLoads[3].resolve(['after_late_reject'])
    await ddlLate
    schemaLoads[2].reject()
    const openedLateTab = await openingLate
    expect(openedLateTab?.schema).toBe('after_late_reject')
    expect(notifySpy).not.toHaveBeenCalled()

    // 2. Database evicted (droppedDatabases) while loadSchemas is pending: openDatabaseOverview ends without
    //    re-requesting listSchemas or opening an overview tab.
    await wsStore.closeTab(openedLateTab!.id)
    schemaStore.evictDatabaseCache('pg-sch-edge', 'app_db')
    const evictedOpening = wsStore.openDatabaseOverview('pg-sch-edge', 'app_db')
    expect(listSchemasSpy).toHaveBeenCalledTimes(5)
    await schemaStore.applySchemaChanges('pg-sch-edge', { droppedDatabases: ['app_db'] })
    schemaLoads[4].resolve(['stale'])
    expect(await evictedOpening).toBeNull()
    expect(listSchemasSpy).toHaveBeenCalledTimes(5)
    expect(overviewTabs()).toHaveLength(0)

    // 3. Pre-existing cache -> forced reload L0 in flight -> replacement L1 fails FIRST -> older L0 settles later:
    //    overview must NOT reuse the pre-DDL cached schema, reports L1's error once, opens with empty schema,
    //    and dispatches zero extra listSchemas calls.
    notifySpy.mockClear()
    const dKey = schemaStore.dbKey('pg-sch-edge', 'app_db')
    schemaStore.schemasMap[dKey] = ['deleted_schema']
    const l0 = schemaStore.loadSchemas('pg-sch-edge', 'app_db', true)
    const openingCached = wsStore.openDatabaseOverview('pg-sch-edge', 'app_db')
    const ddlFail = schemaStore.applySchemaChanges('pg-sch-edge', { changedSchemas: ['app_db'] })
    expect(listSchemasSpy).toHaveBeenCalledTimes(7)
    // Replacement L1 (index 6) fails FIRST while older L0 (index 5) is still in flight.
    schemaLoads[6].reject()
    await ddlFail
    // Pre-DDL cache must already be cleared on latest forced reload failure.
    expect(schemaStore.schemasMap[dKey]).toBeUndefined()
    // Now older L0 settles with the stale schema list: must be ignored and overview must report L1's failure once.
    schemaLoads[5].resolve(['deleted_schema'])
    await l0
    const failedOverview = await openingCached
    expect(failedOverview).not.toBeNull()
    expect(failedOverview!.schema).toBe('')
    expect(listSchemasSpy).toHaveBeenCalledTimes(7)
    expect(notifySpy.mock.calls.map(([kind, title, detail]) => `${kind}|${title}|${detail}`)).toEqual([
      'error|加载 Schema 列表失败|连接 pg-sch-edge · 库 app_db：stale schemas err',
    ])

    // 3b. Database evicted while superseded L0 and replacement L1 are still in flight: overview wakes up
    //     immediately on eviction and ends cleanly without error or tab (even before L0/L1 settle).
    await wsStore.closeTab(failedOverview!.id)
    notifySpy.mockClear()
    schemaStore.schemasMap[dKey] = ['deleted_schema']
    const l0Evict = schemaStore.loadSchemas('pg-sch-edge', 'app_db', true)
    const openingThenEvict = wsStore.openDatabaseOverview('pg-sch-edge', 'app_db')
    const ddlFail2 = schemaStore.applySchemaChanges('pg-sch-edge', { changedSchemas: ['app_db'] })
    await schemaStore.applySchemaChanges('pg-sch-edge', { droppedDatabases: ['app_db'] })
    schemaLoads[8].reject()
    await ddlFail2
    schemaLoads[7].resolve(['deleted_schema'])
    await l0Evict
    expect(await openingThenEvict).toBeNull()
    expect(overviewTabs()).toHaveLength(0)
    expect(notifySpy).not.toHaveBeenCalled()
  })

  it('preserves existing browse tab error across rejected loads and clears it only when an accepted load succeeds', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()

    connStore.connections = [makeConn({ id: 'pg-err-keep', name: 'pg-err-keep', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-err-keep'] = makeConnectResult({ connectionId: 'pg-err-keep', currentDb: 'app_db' })
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)

    const reads: Array<{ resolve: () => void; reject: (msg: string) => void }> = []
    const browseSpy = vi.spyOn(api, 'browseTable').mockImplementation((req) => {
      if (browseSpy.mock.calls.length === 1) return Promise.resolve(makeBrowseResponse(req.table))
      return new Promise((resolve, reject) => {
        reads.push({
          resolve: () => resolve(makeBrowseResponse(req.table)),
          reject: (msg) => reject({ code: ErrorCode.ErrInternal, message: msg, retrySafe: true }),
        })
      })
    })

    const opened = await wsStore.openTableBrowse('pg-err-keep', 'app_db', 'public', 'orders')
    if (!opened) throw new Error('browse tab not opened')
    const tab = () => {
      const t = wsStore.tabs.find((x) => x.id === opened.id)
      if (!t || t.kind !== 'browse') throw new Error('browse tab missing')
      return t
    }

    // Seed an existing browse error on the tab.
    const failing = wsStore.refreshBrowseTab(opened.id)
    await flushPromises()
    reads[0].reject('previous browse error')
    expect(await failing).toBe(false)
    expect(tab().error?.message).toBe('previous browse error')

    // A bound load starts and is later rejected by its guard: tab.error must stay intact both in flight and after.
    let wanted = true
    const rejectedLoad = wsStore.refreshBrowseTab(opened.id, {
      expectedConnEpoch: connStore.getConnectionEpoch('pg-err-keep'),
      guard: () => wanted,
    })
    await flushPromises()
    expect(tab().error?.message).toBe('previous browse error')
    wanted = false
    reads[1].resolve()
    expect(await rejectedLoad).toBe(false)
    expect(tab().error?.message).toBe('previous browse error')

    // An accepted successful load clears tab.error.
    const acceptedLoad = wsStore.refreshBrowseTab(opened.id, {
      expectedConnEpoch: connStore.getConnectionEpoch('pg-err-keep'),
      guard: () => true,
    })
    await flushPromises()
    expect(tab().error?.message).toBe('previous browse error')
    reads[2].resolve()
    expect(await acceptedLoad).toBe(true)
    expect(tab().error).toBeNull()
  })

  it('never loads public or displays stale cached objects when PG schema list loading fails across new open, reuse, old schema click, and manual refresh, reports once, and loads only the confirmed schema on retry', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    const pgConn = makeConn({ id: 'pg-r45', name: 'pg-r45', driver: EngineType.EnginePostgres, envColor: 'green' })
    connStore.connections = [pgConn]
    connStore.activeMap['pg-r45'] = makeConnectResult({
      connectionId: 'pg-r45',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      capabilities: {
        hasDatabases: true,
        hasSchemas: true,
        switchDbReconnects: true,
        supportsCancel: true,
        supportsViews: true,
        supportsMatViews: true,
        supportsRoutines: true,
        supportsTriggers: true,
        supportsSequences: true,
        supportsSavepoint: true,
        supportsExplain: true,
        ddlTransactional: true,
        supportsSingleStmtAlterAll: true,
      },
    })
    schemaStore.setDatabases('pg-r45', [{ name: 'app_db', isSystem: false }])

    // Seed an existing cached object list under old_schema AND make the backend return public tables whenever
    // schema is empty or 'public' (mirroring the PG driver defaulting empty schema to public).
    const oldSchemaObjKey = schemaStore.objKey('pg-r45', 'app_db', 'old_schema')
    schemaStore.objectsMap[oldSchemaObjKey] = {
      tables: [{ database: 'app_db', name: 'legacy_cached_tbl', engine: '', estimatedRows: 10 }],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }

    const listTablesSpy = vi.spyOn(api, 'listTables').mockImplementation(async (_connId, db, schema) => {
      if (!schema || schema === 'public') {
        return [{ database: db, name: 'pub_secret_tbl', engine: '', estimatedRows: 99 }]
      }
      if (schema === 'analytics') {
        return [{ database: db, name: 'analytics_tbl', engine: '', estimatedRows: 7 }]
      }
      return [{ database: db, name: 'legacy_cached_tbl', engine: '', estimatedRows: 10 }]
    })
    const listViewsSpy = vi.spyOn(api, 'listViews').mockResolvedValue([])
    const listSeqSpy = vi.spyOn(api, 'listSequences').mockResolvedValue([])
    const listSchemasSpy = vi.spyOn(api, 'listSchemaInfos').mockRejectedValueOnce({
      code: ErrorCode.ErrInternal,
      message: 'schemas unavailable',
      retrySafe: true,
    })
    const notifySpy = vi.spyOn(uiStore, 'notify')
    const errorNotices = () =>
      notifySpy.mock.calls
        .filter(([kind]) => kind === 'error')
        .map(([, title, detail]) => `${title}|${detail ?? ''}`)

    // 1. Collapsed DB click in ExplorerSidebar when listSchemas fails: single notice, ZERO object API calls,
    //    overview opens with empty schema, no public or cached rows, no cleanup buttons, and offers retry.
    const sidebar = mount(ExplorerSidebar)
    await sidebar.find('[data-testid="explorer-conn-row"]').trigger('click')
    await nextTick()
    const dbRow = sidebar.findAll('[data-testid="explorer-db-row"]')[0]
    await dbRow.trigger('click')
    await flushPromises()

    expect(listSchemasSpy).toHaveBeenCalledTimes(1)
    expect(listTablesSpy).not.toHaveBeenCalled()
    expect(listViewsSpy).not.toHaveBeenCalled()
    expect(listSeqSpy).not.toHaveBeenCalled()
    expect(errorNotices()).toEqual(['加载 Schema 列表失败|连接 pg-r45 · 库 app_db：schemas unavailable'])

    const overviewTab = wsStore.tabs.find((t) => t.kind === 'overview' && t.connectionId === 'pg-r45')
    expect(overviewTab).toBeDefined()
    if (!overviewTab || overviewTab.kind !== 'overview') throw new Error('overview tab missing')
    expect(overviewTab.schema).toBe('')

    const view = mount(DatabaseOverviewView, { props: { tab: overviewTab, active: true } })
    await flushPromises()
    expect(view.findAll('[data-testid="overview-object-row"]')).toHaveLength(0)
    expect(view.text()).not.toContain('pub_secret_tbl')
    expect(view.text()).not.toContain('legacy_cached_tbl')
    expect(view.text()).not.toContain('清空')
    expect(view.find('[data-testid="overview-schema-unconfirmed"]').exists()).toBe(true)
    expect(view.find('[data-testid="overview-retry-schemas-btn"]').exists()).toBe(true)

    // 2. Load old_schema successfully, select its row (opening batch cleanup bar), then fail a forced schema
    //    reload: reuse tab, click old_schema node, and click manual refresh -> ZERO object calls, old_schema rows
    //    and cleanup entry are cleared, and each failed load reports once.
    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['old_schema', 'public']))
    await view.find('[data-testid="overview-retry-schemas-btn"]').trigger('click')
    await flushPromises()
    wsStore.setOverviewSchema(overviewTab.id, 'old_schema')
    await flushPromises()
    expect(overviewTab.schema).toBe('old_schema')
    expect(view.findAll('[data-testid="overview-object-row"]').map((r) => r.attributes('data-object-name'))).toEqual([
      'legacy_cached_tbl',
    ])
    await view.find('[data-testid="overview-row-check-legacy_cached_tbl"]').setValue(true)
    await nextTick()
    expect(view.text()).toContain('批量清空')

    // Reset object call counts and force schema reload to fail (e.g. via SQL DDL changedSchemas).
    listTablesSpy.mockClear()
    listViewsSpy.mockClear()
    listSeqSpy.mockClear()
    notifySpy.mockClear()
    listSchemasSpy.mockRejectedValueOnce({ code: ErrorCode.ErrInternal, message: 'ddl reload failed', retrySafe: true })
    await schemaStore.applySchemaChanges('pg-r45', { changedSchemas: ['app_db'] })
    await nextTick()
    // Even before clicking anything, stale old_schema rows, tab counts, and batch cleanup bar are cleared immediately.
    expect(view.findAll('[data-testid="overview-object-row"]')).toHaveLength(0)
    expect(view.find('[data-testid="overview-section-tables"]').text()).toContain('0')
    expect(view.text()).not.toContain('legacy_cached_tbl')
    expect(view.text()).not.toContain('批量清空')

    // Reusing existing tab while schema load fails clears existing.schema and calls ZERO object APIs.
    listSchemasSpy.mockRejectedValueOnce({ code: ErrorCode.ErrInternal, message: 'reuse failed', retrySafe: true })
    await wsStore.openDatabaseOverview('pg-r45', 'app_db')
    await flushPromises()
    expect(overviewTab.schema).toBe('')
    expect(listTablesSpy).not.toHaveBeenCalled()
    expect(errorNotices()).toEqual(['加载 Schema 列表失败|连接 pg-r45 · 库 app_db：reuse failed'])

    // Clicking old_schema node while schema load fails refuses unconfirmed old_schema and calls ZERO object APIs.
    notifySpy.mockClear()
    listSchemasSpy.mockRejectedValueOnce({ code: ErrorCode.ErrInternal, message: 'schema node failed', retrySafe: true })
    await wsStore.openDatabaseOverview('pg-r45', 'app_db', 'old_schema')
    await flushPromises()
    expect(overviewTab.schema).toBe('')
    expect(listTablesSpy).not.toHaveBeenCalled()
    expect(view.findAll('[data-testid="overview-object-row"]')).toHaveLength(0)
    expect(errorNotices()).toEqual(['加载 Schema 列表失败|连接 pg-r45 · 库 app_db：schema node failed'])

    // Clicking toolbar Refresh while schema load fails calls ZERO object APIs and keeps overview + retry button.
    notifySpy.mockClear()
    listSchemasSpy.mockRejectedValueOnce({ code: ErrorCode.ErrInternal, message: 'manual refresh failed', retrySafe: true })
    await view.find('[data-testid="overview-refresh-btn"]').trigger('click')
    await flushPromises()
    expect(overviewTab.schema).toBe('')
    expect(listTablesSpy).not.toHaveBeenCalled()
    expect(view.findAll('[data-testid="overview-object-row"]')).toHaveLength(0)
    expect(view.find('[data-testid="overview-retry-schemas-btn"]').exists()).toBe(true)
    expect(errorNotices()).toEqual(['加载 Schema 列表失败|连接 pg-r45 · 库 app_db：manual refresh failed'])

    // 3. Retry succeeds returning ['public', 'old_schema']: desiredSchema ('old_schema') is restored instead of
    //    falling back to 'public', and ONLY old_schema objects are fetched and shown.
    notifySpy.mockClear()
    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public', 'old_schema']))
    await view.find('[data-testid="overview-retry-schemas-btn"]').trigger('click')
    await flushPromises()
    expect(overviewTab.schema).toBe('old_schema')
    expect(overviewTab.desiredSchema).toBe('old_schema')
    expect(listTablesSpy).toHaveBeenCalledTimes(1)
    expect(listTablesSpy).toHaveBeenCalledWith('pg-r45', 'app_db', 'old_schema')
    expect(view.findAll('[data-testid="overview-object-row"]').map((r) => r.attributes('data-object-name'))).toEqual([
      'legacy_cached_tbl',
    ])
    expect(view.text()).not.toContain('pub_secret_tbl')
    expect(errorNotices()).toEqual([])

    // 4. Refresh succeeds returning ['analytics', 'public'] where 'old_schema' disappeared: NEVER silently switch
    //    to 'analytics' or 'public'; prompt the user to re-select, then load ONLY the schema they explicitly pick.
    listTablesSpy.mockClear()
    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['analytics', 'public']))
    await view.find('[data-testid="overview-refresh-btn"]').trigger('click')
    await flushPromises()
    expect(overviewTab.schema).toBe('')
    expect(overviewTab.desiredSchema).toBe('old_schema')
    expect(listTablesSpy).not.toHaveBeenCalled()
    expect(view.findAll('[data-testid="overview-object-row"]')).toHaveLength(0)
    expect(view.find('[data-testid="overview-schema-unconfirmed"]').attributes('data-schema-state')).toBe(
      'desired_missing',
    )
    expect(view.text()).toContain('原选择的 Schema「old_schema」不在当前列表中')
    expect(view.text()).not.toContain('清空')

    await view.find('[data-testid="overview-schema-select"]').setValue('analytics')
    await flushPromises()
    expect(overviewTab.schema).toBe('analytics')
    expect(overviewTab.desiredSchema).toBe('analytics')
    expect(listTablesSpy).toHaveBeenCalledTimes(1)
    expect(listTablesSpy).toHaveBeenCalledWith('pg-r45', 'app_db', 'analytics')
    expect(view.findAll('[data-testid="overview-object-row"]').map((r) => r.attributes('data-object-name'))).toEqual([
      'analytics_tbl',
    ])
    expect(view.text()).not.toContain('pub_secret_tbl')
    expect(view.text()).not.toContain('legacy_cached_tbl')
    expect(errorNotices()).toEqual([])
  })

  it('preserves desiredSchema across failed refreshes, prompts when chosen schema disappears, and distinguishes empty schema list from load failure', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    const pgConn = makeConn({ id: 'pg-p2-1', name: 'pg-p2-1', driver: EngineType.EnginePostgres })
    connStore.connections = [pgConn]
    connStore.activeMap['pg-p2-1'] = makeConnectResult({
      connectionId: 'pg-p2-1',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-p2-1'] = [
      { name: 'app_db', isSystem: false },
      { name: 'empty_db', isSystem: false },
    ]

    const listTablesSpy = vi.spyOn(api, 'listTables').mockImplementation(async (_connId, db, schema) => {
      if (schema === 'analytics') {
        return [{ database: db, name: 'analytics_orders', engine: '', estimatedRows: 12 }]
      }
      return [{ database: db, name: 'public_users', engine: '', estimatedRows: 30 }]
    })
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    const listSchemasSpy = vi.spyOn(api, 'listSchemaInfos')

    // 1. Open on analytics, fail manual refresh, then retry returning ['public', 'analytics']:
    //    MUST stay on analytics and NEVER jump to public.
    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public', 'analytics']))
    const tab = (await wsStore.openDatabaseOverview('pg-p2-1', 'app_db', 'analytics'))!
    await flushPromises()
    expect(tab.schema).toBe('analytics')
    expect(tab.desiredSchema).toBe('analytics')

    const view = mount(DatabaseOverviewView, { props: { tab, active: true } })
    await flushPromises()
    expect(view.findAll('[data-testid="overview-object-row"]').map((r) => r.attributes('data-object-name'))).toEqual([
      'analytics_orders',
    ])

    listTablesSpy.mockClear()
    listSchemasSpy.mockRejectedValueOnce({ code: ErrorCode.ErrInternal, message: 'transient fail', retrySafe: true })
    await view.find('[data-testid="overview-refresh-btn"]').trigger('click')
    await flushPromises()
    expect(tab.schema).toBe('')
    expect(tab.desiredSchema).toBe('analytics')
    expect(listTablesSpy).not.toHaveBeenCalled()
    expect(view.find('[data-testid="overview-schema-unconfirmed"]').attributes('data-schema-state')).toBe('load_failed')
    expect(view.find('[data-testid="overview-retry-schemas-btn"]').exists()).toBe(true)

    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public', 'analytics']))
    await view.find('[data-testid="overview-retry-schemas-btn"]').trigger('click')
    await flushPromises()
    expect(tab.schema).toBe('analytics')
    expect(tab.desiredSchema).toBe('analytics')
    expect(tab.title).toBe('app_db.analytics')
    expect(listTablesSpy).toHaveBeenCalledTimes(1)
    expect(listTablesSpy).toHaveBeenCalledWith('pg-p2-1', 'app_db', 'analytics')
    expect(view.findAll('[data-testid="overview-object-row"]').map((r) => r.attributes('data-object-name'))).toEqual([
      'analytics_orders',
    ])
    expect(view.text()).not.toContain('public_users')

    // 2. Manual refresh returns only ['public'] (analytics disappeared): do NOT silently open public;
    //    keep objects & cleanup empty and prompt re-selection until the user explicitly chooses 'public'.
    listTablesSpy.mockClear()
    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public']))
    await view.find('[data-testid="overview-refresh-btn"]').trigger('click')
    await flushPromises()
    expect(tab.schema).toBe('')
    expect(tab.desiredSchema).toBe('analytics')
    expect(listTablesSpy).not.toHaveBeenCalled()
    expect(view.findAll('[data-testid="overview-object-row"]')).toHaveLength(0)
    expect(view.find('[data-testid="overview-schema-unconfirmed"]').attributes('data-schema-state')).toBe(
      'desired_missing',
    )
    expect(view.text()).toContain('原选择的 Schema「analytics」不在当前列表中')
    expect(view.text()).not.toContain('清空')

    await view.find('[data-testid="overview-schema-select"]').setValue('public')
    await flushPromises()
    expect(tab.schema).toBe('public')
    expect(tab.desiredSchema).toBe('public')
    expect(listTablesSpy).toHaveBeenCalledTimes(1)
    expect(listTablesSpy).toHaveBeenCalledWith('pg-p2-1', 'app_db', 'public')
    expect(view.findAll('[data-testid="overview-object-row"]').map((r) => r.attributes('data-object-name'))).toEqual([
      'public_users',
    ])
    view.unmount()

    // 3. Sidebar explicitly opens a disappeared schema on a fresh tab: do NOT silently switch to 'public'.
    await wsStore.closeTab(tab.id)
    delete schemaStore.schemasMap[schemaStore.dbKey('pg-p2-1', 'app_db')]
    listTablesSpy.mockClear()
    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public']))
    const missingTab = (await wsStore.openDatabaseOverview('pg-p2-1', 'app_db', 'analytics'))!
    await flushPromises()
    expect(missingTab.schema).toBe('')
    expect(missingTab.desiredSchema).toBe('analytics')
    expect(listTablesSpy).not.toHaveBeenCalled()
    const missingView = mount(DatabaseOverviewView, { props: { tab: missingTab, active: true } })
    await flushPromises()
    expect(missingView.find('[data-testid="overview-schema-unconfirmed"]').attributes('data-schema-state')).toBe(
      'desired_missing',
    )
    expect(missingView.findAll('[data-testid="overview-object-row"]')).toHaveLength(0)
    expect(missingView.text()).not.toContain('public_users')
    missingView.unmount()

    // 4. Query succeeds returning [] (empty schema list): show "当前库没有可用的 Schema" distinct from load failure.
    listTablesSpy.mockClear()
    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos([]))
    const emptyTab = (await wsStore.openDatabaseOverview('pg-p2-1', 'empty_db'))!
    await flushPromises()
    expect(emptyTab.schema).toBe('')
    expect(emptyTab.desiredSchema).toBe('')
    expect(listTablesSpy).not.toHaveBeenCalled()
    const emptyView = mount(DatabaseOverviewView, { props: { tab: emptyTab, active: true } })
    await flushPromises()
    const emptyNotice = emptyView.find('[data-testid="overview-schema-unconfirmed"]')
    expect(emptyNotice.attributes('data-schema-state')).toBe('empty_list')
    expect(emptyNotice.text()).toContain('当前库没有可用的 Schema')
    expect(emptyNotice.text()).not.toContain('未能加载')
    expect(emptyView.find('[data-testid="overview-retry-schemas-btn"]').exists()).toBe(false)
    emptyView.unmount()
  })

  it('prevents an older late-arriving F5 refresh from overwriting a newer schema choice or emitting duplicate error notices', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    const pgConn = makeConn({ id: 'pg-p2-2', name: 'pg-p2-2', driver: EngineType.EnginePostgres })
    connStore.connections = [pgConn]
    connStore.activeMap['pg-p2-2'] = makeConnectResult({
      connectionId: 'pg-p2-2',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-p2-2'] = [{ name: 'app_db', isSystem: false }]

    const listTablesSpy = vi.spyOn(api, 'listTables').mockImplementation(async (_connId, db, schema) => {
      if (schema === 'analytics') {
        return [{ database: db, name: 'analytics_tbl', engine: '', estimatedRows: 5 }]
      }
      return [{ database: db, name: 'public_tbl', engine: '', estimatedRows: 20 }]
    })
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    const notifySpy = vi.spyOn(uiStore, 'notify')
    const errorNotices = () =>
      notifySpy.mock.calls
        .filter(([kind]) => kind === 'error')
        .map(([, title, detail]) => `${title}|${detail ?? ''}`)

    type Deferred<T> = { promise: Promise<T>; resolve: (v: T) => void; reject: (e: unknown) => void }
    const makeDeferred = <T,>(): Deferred<T> => {
      let resolve!: (v: T) => void
      let reject!: (e: unknown) => void
      const promise = new Promise<T>((res, rej) => {
        resolve = res
        reject = rej
      })
      return { promise, resolve, reject }
    }

    const listSchemasSpy = vi
      .spyOn(api, 'listSchemaInfos')
      .mockResolvedValue(makeSchemaInfos(['public', 'billing']))
      .mockResolvedValueOnce(makeSchemaInfos(['public', 'analytics']))
    const tab = (await wsStore.openDatabaseOverview('pg-p2-2', 'app_db', 'public'))!
    await flushPromises()
    wsStore.setActiveTab(tab.id)

    const { useShortcuts } = await import('@/composables/useShortcuts')
    const ShortcutHarness = {
      template: '<div />',
      setup() {
        useShortcuts()
        return {}
      },
    }
    const scWrapper = mount(ShortcutHarness)
    const view = mount(DatabaseOverviewView, { props: { tab, active: true } })
    await flushPromises()
    expect(tab.schema).toBe('public')

    const pressF5 = () => {
      const ev = new KeyboardEvent('keydown', { key: 'F5', cancelable: true })
      window.dispatchEvent(ev)
      expect(ev.defaultPrevented).toBe(true)
    }

    // 1. On 'public', press F5 twice (R1, R2). R2 completes first -> user switches dropdown to 'analytics' ->
    //    R1 resolves late: final title & rows stay on 'analytics' with ZERO extra listTables calls for 'public'.
    const d1 = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    const d2 = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    listSchemasSpy.mockReturnValueOnce(d1.promise).mockReturnValueOnce(d2.promise)
    listTablesSpy.mockClear()

    pressF5()
    pressF5()
    expect(listSchemasSpy).toHaveBeenCalledTimes(3)

    d2.resolve(makeSchemaInfos(['public', 'analytics']))
    await flushPromises()
    expect(tab.schema).toBe('public')
    expect(listTablesSpy).toHaveBeenCalledTimes(1)
    expect(listTablesSpy).toHaveBeenLastCalledWith('pg-p2-2', 'app_db', 'public')

    listTablesSpy.mockClear()
    await view.find('[data-testid="overview-schema-select"]').setValue('analytics')
    await flushPromises()
    expect(tab.schema).toBe('analytics')
    expect(tab.title).toBe('app_db.analytics')
    expect(listTablesSpy).toHaveBeenCalledTimes(1)
    expect(listTablesSpy).toHaveBeenCalledWith('pg-p2-2', 'app_db', 'analytics')
    expect(view.findAll('[data-testid="overview-object-row"]').map((r) => r.attributes('data-object-name'))).toEqual([
      'analytics_tbl',
    ])

    // Now the older R1 resolves late: MUST NOT revert tab to 'public' or fetch 'public' tables again!
    d1.resolve(makeSchemaInfos(['public', 'analytics']))
    await flushPromises()
    expect(tab.schema).toBe('analytics')
    expect(tab.desiredSchema).toBe('analytics')
    expect(tab.title).toBe('app_db.analytics')
    expect(view.findAll('[data-testid="overview-object-row"]').map((r) => r.attributes('data-object-name'))).toEqual([
      'analytics_tbl',
    ])
    expect(listTablesSpy).toHaveBeenCalledTimes(1)
    expect(listTablesSpy.mock.calls.filter(([, , s]) => s === 'public')).toHaveLength(0)

    // 2. Press F5 twice (R1, R2); R2 fails first, then R1 rejects late -> error reported EXACTLY ONCE.
    await view.find('[data-testid="overview-schema-select"]').setValue('public')
    await flushPromises()
    listTablesSpy.mockClear()
    notifySpy.mockClear()

    const failR1 = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    const failR2 = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    listSchemasSpy.mockReturnValueOnce(failR1.promise).mockReturnValueOnce(failR2.promise)
    pressF5()
    pressF5()

    failR2.reject({ code: ErrorCode.ErrInternal, message: 'r2 failed', retrySafe: true })
    await flushPromises()
    expect(tab.schema).toBe('')
    expect(tab.desiredSchema).toBe('public')
    expect(errorNotices()).toEqual(['加载 Schema 列表失败|连接 pg-p2-2 · 库 app_db：r2 failed'])

    failR1.reject({ code: ErrorCode.ErrInternal, message: 'r1 late failed', retrySafe: true })
    await flushPromises()
    expect(tab.schema).toBe('')
    expect(tab.desiredSchema).toBe('public')
    expect(listTablesSpy).not.toHaveBeenCalled()
    expect(errorNotices()).toEqual(['加载 Schema 列表失败|连接 pg-p2-2 · 库 app_db：r2 failed'])

    // 3. Same double F5 when R2 fails first and R1 resolves late -> still reported EXACTLY ONCE and schema stays unconfirmed.
    notifySpy.mockClear()
    const lateResolveR1 = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    const fail2R2 = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    listSchemasSpy.mockReturnValueOnce(lateResolveR1.promise).mockReturnValueOnce(fail2R2.promise)
    pressF5()
    pressF5()

    fail2R2.reject({ code: ErrorCode.ErrInternal, message: 'r2 second fail', retrySafe: true })
    await flushPromises()
    expect(errorNotices()).toEqual(['加载 Schema 列表失败|连接 pg-p2-2 · 库 app_db：r2 second fail'])

    lateResolveR1.resolve(makeSchemaInfos(['public', 'analytics']))
    await flushPromises()
    expect(tab.schema).toBe('')
    expect(tab.desiredSchema).toBe('public')
    expect(listTablesSpy).not.toHaveBeenCalled()
    expect(errorNotices()).toEqual(['加载 Schema 列表失败|连接 pg-p2-2 · 库 app_db：r2 second fail'])

    // 4. Sidebar reuse targeting 'analytics' while an F5 refresh for 'public' is still in flight supersedes R1.
    notifySpy.mockClear()
    const inFlight = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    listSchemasSpy.mockReturnValueOnce(inFlight.promise)
    pressF5()
    const reusePromise = wsStore.openDatabaseOverview('pg-p2-2', 'app_db', 'analytics')
    inFlight.resolve(makeSchemaInfos(['public', 'analytics']))
    await reusePromise
    await flushPromises()
    expect(tab.schema).toBe('analytics')
    expect(tab.desiredSchema).toBe('analytics')
    expect(tab.title).toBe('app_db.analytics')
    expect(listTablesSpy.mock.calls.filter(([, , s]) => s === 'public')).toHaveLength(0)

    // 5. Dropdown switch supersedes an earlier F5 refresh even when the newer schema list came from a
    //    background DDL reload (which does not itself touch overviewTabOpSeq).
    await view.find('[data-testid="overview-schema-select"]').setValue('public')
    await flushPromises()
    listTablesSpy.mockClear()
    const slowRefresh = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    const fastBgReload = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    listSchemasSpy.mockReturnValueOnce(slowRefresh.promise).mockReturnValueOnce(fastBgReload.promise)
    pressF5()
    const bgPromise = schemaStore.applySchemaChanges('pg-p2-2', { changedSchemas: ['app_db'] })
    fastBgReload.resolve(makeSchemaInfos(['public', 'analytics']))
    await bgPromise
    await flushPromises()
    await view.find('[data-testid="overview-schema-select"]').setValue('analytics')
    await flushPromises()
    expect(tab.schema).toBe('analytics')
    listTablesSpy.mockClear()

    slowRefresh.resolve(makeSchemaInfos(['public', 'analytics']))
    await flushPromises()
    expect(tab.schema).toBe('analytics')
    expect(tab.desiredSchema).toBe('analytics')
    expect(tab.title).toBe('app_db.analytics')
    expect(listTablesSpy).not.toHaveBeenCalled()

    view.unmount()
    scWrapper.unmount()
  })

  it('preserves sidebar schema selection when F5 is pressed immediately before schema list settles in any completion order', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    const pgConn = makeConn({ id: 'pg-r5-1', name: 'pg-r5-1', driver: EngineType.EnginePostgres })
    connStore.connections = [pgConn]
    connStore.activeMap['pg-r5-1'] = makeConnectResult({
      connectionId: 'pg-r5-1',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-r5-1'] = [{ name: 'app_db', isSystem: false }]

    const listTablesSpy = vi.spyOn(api, 'listTables').mockImplementation(async (_connId, db, schema) => {
      if (schema === 'analytics') {
        return [{ database: db, name: 'analytics_tbl', engine: '', estimatedRows: 11 }]
      }
      return [{ database: db, name: 'public_tbl', engine: '', estimatedRows: 22 }]
    })
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])

    type Deferred<T> = { promise: Promise<T>; resolve: (v: T) => void; reject: (e: unknown) => void }
    const makeDeferred = <T,>(): Deferred<T> => {
      let resolve!: (v: T) => void
      let reject!: (e: unknown) => void
      const promise = new Promise<T>((res, rej) => {
        resolve = res
        reject = rej
      })
      return { promise, resolve, reject }
    }

    const listSchemasSpy = vi
      .spyOn(api, 'listSchemaInfos')
      .mockResolvedValue(makeSchemaInfos(['public', 'billing']))
      .mockResolvedValueOnce(makeSchemaInfos(['public', 'analytics']))
    const tab = (await wsStore.openDatabaseOverview('pg-r5-1', 'app_db', 'public'))!
    await flushPromises()
    wsStore.setActiveTab(tab.id)

    const { useShortcuts } = await import('@/composables/useShortcuts')
    const ShortcutHarness = {
      template: '<div />',
      setup() {
        useShortcuts()
        return {}
      },
    }
    const scWrapper = mount(ShortcutHarness)
    const view = mount(DatabaseOverviewView, { props: { tab, active: true } })
    await flushPromises()
    expect(tab.schema).toBe('public')

    const pressF5 = () => {
      const ev = new KeyboardEvent('keydown', { key: 'F5', cancelable: true })
      window.dispatchEvent(ev)
      expect(ev.defaultPrevented).toBe(true)
    }

    // Order A: schema refresh in flight -> click sidebar 'analytics' -> press F5 immediately ->
    //          initial refresh resolves first, F5 refresh resolves second.
    const dInitA = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    const dF5A = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    listSchemasSpy.mockReturnValueOnce(dInitA.promise).mockReturnValueOnce(dF5A.promise)
    listTablesSpy.mockClear()

    void schemaStore.loadSchemas('pg-r5-1', 'app_db', true)
    const sidebarOpenA = wsStore.openDatabaseOverview('pg-r5-1', 'app_db', 'analytics')
    expect(tab.desiredSchema).toBe('analytics')
    expect(tab.schema).toBe('')
    pressF5()

    dInitA.resolve(makeSchemaInfos(['public', 'analytics']))
    await flushPromises()
    dF5A.resolve(makeSchemaInfos(['public', 'analytics']))
    await sidebarOpenA
    await flushPromises()

    expect(tab.desiredSchema).toBe('analytics')
    expect(tab.schema).toBe('analytics')
    expect(tab.title).toBe('app_db.analytics')
    expect(view.findAll('[data-testid="overview-object-row"]').map((r) => r.attributes('data-object-name'))).toEqual([
      'analytics_tbl',
    ])
    expect(listTablesSpy.mock.calls.filter(([, , s]) => s === 'public')).toHaveLength(0)
    expect(listTablesSpy).toHaveBeenCalledWith('pg-r5-1', 'app_db', 'analytics')

    // Order B: switch back to 'public', then schema refresh in flight -> click sidebar 'analytics' ->
    //          press F5 immediately -> F5 refresh resolves FIRST, earlier refresh resolves LATE.
    await view.find('[data-testid="overview-schema-select"]').setValue('public')
    await flushPromises()
    expect(tab.schema).toBe('public')

    const dInitB = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    const dF5B = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    listSchemasSpy.mockReturnValueOnce(dInitB.promise).mockReturnValueOnce(dF5B.promise)
    listTablesSpy.mockClear()

    void schemaStore.loadSchemas('pg-r5-1', 'app_db', true)
    const sidebarOpenB = wsStore.openDatabaseOverview('pg-r5-1', 'app_db', 'analytics')
    expect(tab.desiredSchema).toBe('analytics')
    pressF5()

    dF5B.resolve(makeSchemaInfos(['public', 'analytics']))
    await flushPromises()
    dInitB.resolve(makeSchemaInfos(['public', 'analytics']))
    await sidebarOpenB
    await flushPromises()

    expect(tab.desiredSchema).toBe('analytics')
    expect(tab.schema).toBe('analytics')
    expect(tab.title).toBe('app_db.analytics')
    expect(view.findAll('[data-testid="overview-object-row"]').map((r) => r.attributes('data-object-name'))).toEqual([
      'analytics_tbl',
    ])
    expect(listTablesSpy.mock.calls.filter(([, , s]) => s === 'public')).toHaveLength(0)

    // Order C: if 'analytics' actually disappeared when F5 settles, keep desiredSchema='analytics' and prompt re-select.
    await view.find('[data-testid="overview-schema-select"]').setValue('public')
    await flushPromises()
    const dInitC = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    const dF5C = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    listSchemasSpy.mockReturnValueOnce(dInitC.promise).mockReturnValueOnce(dF5C.promise)
    listTablesSpy.mockClear()

    void schemaStore.loadSchemas('pg-r5-1', 'app_db', true)
    const sidebarOpenC = wsStore.openDatabaseOverview('pg-r5-1', 'app_db', 'analytics')
    pressF5()
    dF5C.resolve(makeSchemaInfos(['public']))
    dInitC.resolve(makeSchemaInfos(['public', 'analytics']))
    await sidebarOpenC
    await flushPromises()

    expect(tab.desiredSchema).toBe('analytics')
    expect(tab.schema).toBe('')
    expect(listTablesSpy).not.toHaveBeenCalled()
    expect(view.find('[data-testid="overview-schema-unconfirmed"]').attributes('data-schema-state')).toBe(
      'desired_missing',
    )

    view.unmount()
    scWrapper.unmount()
  })

  it('blocks stale schema queries across overview, topbar, Ctrl+N, sidebar schema/db/context-menu, and browse entries until a valid schema is re-selected', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    const pgConn = makeConn({ id: 'pg-r5-2', name: 'pg-r5-2', driver: EngineType.EnginePostgres })
    connStore.connections = [pgConn]
    connStore.activeMap['pg-r5-2'] = makeConnectResult({
      connectionId: 'pg-r5-2',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-r5-2'] = [
      { name: 'app_db', isSystem: false },
      { name: 'fresh_db', isSystem: false },
    ]

    vi.spyOn(api, 'listTables').mockImplementation(async (_connId, db, schema) => {
      if (schema === 'analytics') {
        return [{ database: db, name: 'analytics_tbl', engine: '', estimatedRows: 3 }]
      }
      return [{ database: db, name: 'public_tbl', engine: '', estimatedRows: 8 }]
    })
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue(null)
    vi.spyOn(api, 'listHistory').mockResolvedValue([])

    const openTabSessionSpy = vi.spyOn(api, 'openTabSession').mockImplementation(
      async (tabId, connectionId, db, schema) => ({
        tabId,
        connectionId,
        currentDb: db,
        currentDbKnown: true,
        currentSchema: schema,
        currentSchemaKnown: true,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 1,
        serverConnId: '101',
        readOnly: false,
      }),
    )
    const notifySpy = vi.spyOn(uiStore, 'notify')

    const listSchemasSpy = vi
      .spyOn(api, 'listSchemaInfos')
      .mockResolvedValue(makeSchemaInfos(['public', 'billing']))
      .mockResolvedValueOnce(makeSchemaInfos(['public', 'analytics']))
    const tab = (await wsStore.openDatabaseOverview('pg-r5-2', 'app_db', 'analytics'))!
    await flushPromises()
    wsStore.setActiveTab(tab.id)
    expect(wsStore.getConfirmedQueryTarget(tab)).toEqual({ database: 'app_db', schema: 'analytics' })

    const { useShortcuts } = await import('@/composables/useShortcuts')
    const ShortcutHarness = {
      template: '<div />',
      setup() {
        useShortcuts()
        return {}
      },
    }
    const scWrapper = mount(ShortcutHarness)
    const view = mount(DatabaseOverviewView, { props: { tab, active: true } })
    const topBar = mount(TopBar)
    const sidebar = mount(ExplorerSidebar)
    await flushPromises()

    // Expand connection and app_db in sidebar so DB / Schema buttons exist in DOM.
    await sidebar.find('[data-testid="explorer-conn-row"]').trigger('click')
    await nextTick()
    const dbChevron = sidebar.findAll('[data-testid="explorer-db-chevron"]')[0]
    await dbChevron.trigger('click')
    await flushPromises()

    // 1. 'analytics' disappears from catalog via DDL refresh -> overview enters unconfirmed state.
    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public']))
    await schemaStore.applySchemaChanges('pg-r5-2', { changedSchemas: ['app_db'] })
    await flushPromises()

    expect(tab.schema).toBe('')
    expect(tab.desiredSchema).toBe('analytics')
    expect(wsStore.getConfirmedQueryTarget(tab)).toBeNull()
    expect(topBar.text()).not.toContain('.analytics')

    openTabSessionSpy.mockClear()
    notifySpy.mockClear()

    // (a) Overview toolbar "新建查询"
    await view.find('[data-testid="overview-new-query-btn"]').trigger('click')
    await flushPromises()
    expect(openTabSessionSpy).not.toHaveBeenCalled()

    // (b) Overview object-row "查询"
    await wsStore.openOverviewQuery(tab.id, 'analytics_tbl')
    await flushPromises()
    expect(openTabSessionSpy).not.toHaveBeenCalled()

    // (c) TopBar "新建查询"
    await topBar.find('[data-testid="topbar-new-query-btn"]').trigger('click')
    await flushPromises()
    expect(openTabSessionSpy).not.toHaveBeenCalled()

    // (d) Ctrl+N shortcut
    const ctrlN = new KeyboardEvent('keydown', { key: 'n', ctrlKey: true, cancelable: true })
    window.dispatchEvent(ctrlN)
    await flushPromises()
    expect(ctrlN.defaultPrevented).toBe(true)
    expect(openTabSessionSpy).not.toHaveBeenCalled()

    // (e) Sidebar DB node "在此库新建查询" while existing overview for app_db is unconfirmed
    await sidebar.findAll('[data-testid="explorer-db-new-query-btn"]')[0].trigger('click')
    await flushPromises()
    expect(openTabSessionSpy).not.toHaveBeenCalled()

    // (f) Sidebar Schema node "在此 Schema 新建查询" for disappeared 'analytics'
    await wsStore.openSchemaQuery('pg-r5-2', 'app_db', 'analytics')
    await flushPromises()
    expect(openTabSessionSpy).not.toHaveBeenCalled()

    // (g) Sidebar table context menu / BrowseTab query for disappeared 'analytics'
    await wsStore.openSchemaQuery('pg-r5-2', 'app_db', 'analytics', 'SELECT * FROM "analytics"."analytics_tbl"', '查询 analytics_tbl')
    await flushPromises()
    expect(openTabSessionSpy).not.toHaveBeenCalled()

    // All invalid attempts emitted guidance warnings and created ZERO query tabs.
    expect(wsStore.tabs.filter((t) => t.kind === 'query')).toHaveLength(0)
    expect(notifySpy.mock.calls.some(([kind, title]) => kind === 'warning' && title.includes('Schema'))).toBe(true)

    // 2. Opening from a PG database node with NO overview tab honors the role's actual default search_path
    //    (passes empty schema instead of forcing 'public', so a role defaulting to 'billing' stays on 'billing').
    openTabSessionSpy.mockResolvedValueOnce({
      tabId: 'fresh-q',
      connectionId: 'pg-r5-2',
      currentDb: 'fresh_db',
      currentDbKnown: true,
      currentSchema: 'billing',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      serverConnId: '102',
      readOnly: false,
    })
    await sidebar.findAll('[data-testid="explorer-db-new-query-btn"]')[1].trigger('click')
    await flushPromises()
    expect(openTabSessionSpy).toHaveBeenCalledTimes(1)
    expect(openTabSessionSpy).toHaveBeenLastCalledWith(expect.any(String), 'pg-r5-2', 'fresh_db', '')
    const freshQueryTab = wsStore.tabs.find((t) => t.kind === 'query' && t.database === 'fresh_db')
    expect(freshQueryTab?.schema).toBe('billing')

    // 3. Re-select valid 'public' on app_db overview -> ALL query entry points recover cleanly with 'public'.
    wsStore.setActiveTab(tab.id)
    openTabSessionSpy.mockClear()
    await view.find('[data-testid="overview-schema-select"]').setValue('public')
    await flushPromises()
    expect(wsStore.getConfirmedQueryTarget(tab)).toEqual({ database: 'app_db', schema: 'public' })

    // Overview toolbar button
    await view.find('[data-testid="overview-new-query-btn"]').trigger('click')
    await flushPromises()
    expect(openTabSessionSpy).toHaveBeenLastCalledWith(expect.any(String), 'pg-r5-2', 'app_db', 'public')

    // Overview object-row query button
    wsStore.setActiveTab(tab.id)
    await nextTick()
    await view.find('[data-testid="overview-row-query-public_tbl"]').trigger('click')
    await flushPromises()
    expect(openTabSessionSpy).toHaveBeenLastCalledWith(expect.any(String), 'pg-r5-2', 'app_db', 'public')

    // TopBar button
    wsStore.setActiveTab(tab.id)
    await nextTick()
    await topBar.find('[data-testid="topbar-new-query-btn"]').trigger('click')
    await flushPromises()
    expect(openTabSessionSpy).toHaveBeenLastCalledWith(expect.any(String), 'pg-r5-2', 'app_db', 'public')

    // Ctrl+N shortcut
    wsStore.setActiveTab(tab.id)
    await nextTick()
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'n', ctrlKey: true, cancelable: true }))
    await flushPromises()
    expect(openTabSessionSpy).toHaveBeenLastCalledWith(expect.any(String), 'pg-r5-2', 'app_db', 'public')

    // Sidebar Schema node button (for confirmed 'public')
    await sidebar.find('[data-testid="explorer-schema-new-query-btn"]').trigger('click')
    await flushPromises()
    expect(openTabSessionSpy).toHaveBeenLastCalledWith(expect.any(String), 'pg-r5-2', 'app_db', 'public')
    expect(openTabSessionSpy).toHaveBeenCalledTimes(5)

    // 4. When schema list load fails, getConfirmedQueryTarget returns null and TopBar / Ctrl+N refuse to open.
    wsStore.setActiveTab(tab.id)
    openTabSessionSpy.mockClear()
    listSchemasSpy.mockRejectedValueOnce({ code: ErrorCode.ErrInternal, message: 'down', retrySafe: true })
    await wsStore.refreshOverviewTab(tab.id)
    await flushPromises()
    expect(wsStore.getConfirmedQueryTarget(tab)).toBeNull()
    await topBar.find('[data-testid="topbar-new-query-btn"]').trigger('click')
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'n', ctrlKey: true, cancelable: true }))
    await flushPromises()
    expect(openTabSessionSpy).not.toHaveBeenCalled()

    sidebar.unmount()
    topBar.unmount()
    view.unmount()
    scWrapper.unmount()
  })

  it('evicts objects, completion catalog, and in-flight loads when a schema disappears so same-name recreation never shows stale objects', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    const pgConn = makeConn({ id: 'pg-r5-3', name: 'pg-r5-3', driver: EngineType.EnginePostgres })
    connStore.connections = [pgConn]
    connStore.activeMap['pg-r5-3'] = makeConnectResult({
      connectionId: 'pg-r5-3',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-r5-3'] = [{ name: 'app_db', isSystem: false }]

    type Deferred<T> = { promise: Promise<T>; resolve: (v: T) => void; reject: (e: unknown) => void }
    const makeDeferred = <T,>(): Deferred<T> => {
      let resolve!: (v: T) => void
      let reject!: (e: unknown) => void
      const promise = new Promise<T>((res, rej) => {
        resolve = res
        reject = rej
      })
      return { promise, resolve, reject }
    }

    let phase: 'old' | 'new' = 'old'
    const listTablesSpy = vi.spyOn(api, 'listTables').mockImplementation(async (_connId, db, schema) => {
      if (schema === 'analytics') {
        return [
          {
            database: db,
            name: phase === 'old' ? 'old_table' : 'new_table',
            engine: '',
            estimatedRows: phase === 'old' ? 10 : 1,
          },
        ]
      }
      return [{ database: db, name: 'public_tbl', engine: '', estimatedRows: 5 }]
    })
    const listViewsSpy = vi.spyOn(api, 'listViews').mockImplementation(async (_connId, db, schema) => {
      if (schema === 'analytics') {
        return [{ database: db, name: phase === 'old' ? 'old_view' : 'new_view', kind: ObjectKind.ObjectView }]
      }
      return []
    })
    const listSeqSpy = vi.spyOn(api, 'listSequences').mockImplementation(async (_connId, db, schema) => {
      if (schema === 'analytics') {
        return [{ database: db, name: phase === 'old' ? 'old_seq' : 'new_seq', kind: ObjectKind.ObjectSequence }]
      }
      return []
    })
    const fetchCatalogSpy = vi.spyOn(api, 'fetchCompletionCatalog').mockImplementation(async (_connId, db, schema) => ({
      database: db,
      schema,
      tables: phase === 'old' ? { old_table: ['id'] } : { new_table: ['id'] },
    }))
    const listSchemasSpy = vi
      .spyOn(api, 'listSchemaInfos')
      .mockResolvedValue(makeSchemaInfos(['public', 'billing']))
      .mockResolvedValueOnce(makeSchemaInfos(['public', 'analytics']))

    // 1. Load old analytics objects + completion catalog.
    const tab = (await wsStore.openDatabaseOverview('pg-r5-3', 'app_db', 'analytics'))!
    await flushPromises()
    await schemaStore.loadCompletionCatalog('pg-r5-3', 'app_db', 'analytics')
    const oKey = schemaStore.objKey('pg-r5-3', 'app_db', 'analytics')
    expect(schemaStore.objectsMap[oKey]?.tables.map((t) => t.name)).toEqual(['old_table'])
    expect(Object.keys(schemaStore.catalogMap[oKey]?.tables ?? {})).toEqual(['old_table'])

    const view = mount(DatabaseOverviewView, { props: { tab, active: true } })
    await flushPromises()
    expect(view.findAll('[data-testid="overview-object-row"]').map((r) => r.attributes('data-object-name'))).toEqual([
      'old_table',
    ])

    // 2. Start in-flight object + catalog loads for old analytics, then analytics disappears from schema list.
    const lateObj = makeDeferred<Array<{ database: string; name: string; engine: string; estimatedRows: number }>>()
    const lateCat = makeDeferred<CompletionCatalog>()
    listTablesSpy.mockReturnValueOnce(lateObj.promise)
    fetchCatalogSpy.mockReturnValueOnce(lateCat.promise)
    const pendingObjLoad = schemaStore.loadObjects('pg-r5-3', 'app_db', 'analytics', true)
    const pendingCatLoad = schemaStore.loadCompletionCatalog('pg-r5-3', 'app_db', 'analytics', true)

    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public']))
    await schemaStore.loadSchemas('pg-r5-3', 'app_db', true)
    await flushPromises()

    // Removed schema's caches are purged immediately and overview tab becomes unconfirmed.
    expect(schemaStore.objectsMap[oKey]).toBeUndefined()
    expect(schemaStore.catalogMap[oKey]).toBeUndefined()
    expect(tab.schema).toBe('')
    expect(tab.desiredSchema).toBe('analytics')
    expect(view.findAll('[data-testid="overview-object-row"]')).toHaveLength(0)

    // 3. Old in-flight object & catalog loads arrive late -> MUST NOT write back stale objects/catalog!
    lateObj.resolve([{ database: 'app_db', name: 'stale_inflight_table', engine: '', estimatedRows: 99 }])
    lateCat.resolve({
      database: 'app_db',
      schema: 'analytics',
      tables: { stale_inflight_table: ['id'] },
    })
    await Promise.all([pendingObjLoad, pendingCatLoad])
    await flushPromises()
    expect(schemaStore.objectsMap[oKey]).toBeUndefined()
    expect(schemaStore.catalogMap[oKey]).toBeUndefined()

    // 4. Same-name schema 'analytics' is recreated with 'new_table' -> refresh MUST re-fetch tables/views/sequences
    //    and completion catalog, showing ONLY 'new_table' and NEVER 'old_table'.
    phase = 'new'
    listTablesSpy.mockClear()
    listViewsSpy.mockClear()
    listSeqSpy.mockClear()
    fetchCatalogSpy.mockClear()

    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public', 'analytics']))
    await schemaStore.loadSchemas('pg-r5-3', 'app_db', true)
    await flushPromises()
    // Re-open / select recreated 'analytics' via dropdown (does NOT pass force=true, proving cache was evicted!).
    await view.find('[data-testid="overview-schema-select"]').setValue('analytics')
    await flushPromises()

    expect(listTablesSpy).toHaveBeenCalledTimes(1)
    expect(listTablesSpy).toHaveBeenCalledWith('pg-r5-3', 'app_db', 'analytics')
    expect(listViewsSpy).toHaveBeenCalledTimes(1)
    expect(listSeqSpy).toHaveBeenCalledTimes(1)
    expect(view.findAll('[data-testid="overview-object-row"]').map((r) => r.attributes('data-object-name'))).toEqual([
      'new_table',
    ])
    expect(view.text()).not.toContain('old_table')
    expect(view.text()).not.toContain('stale_inflight_table')

    const freshCat = await schemaStore.loadCompletionCatalog('pg-r5-3', 'app_db', 'analytics')
    expect(fetchCatalogSpy).toHaveBeenCalledTimes(1)
    expect(Object.keys(freshCat?.tables ?? {})).toEqual(['new_table'])

    view.unmount()
  })

  it('notifies once when sidebar refresh and overview open share a failing schema load, and suppresses notices after tab close or replacement', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    const pgConn = makeConn({ id: 'pg-r5-4', name: 'pg-r5-4', driver: EngineType.EnginePostgres })
    connStore.connections = [pgConn]
    connStore.activeMap['pg-r5-4'] = makeConnectResult({
      connectionId: 'pg-r5-4',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-r5-4'] = [
      { name: 'app_db', isSystem: false },
      { name: 'other_db', isSystem: false },
    ]

    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    const notifySpy = vi.spyOn(uiStore, 'notify')
    const errorNotices = () =>
      notifySpy.mock.calls
        .filter(([kind]) => kind === 'error')
        .map(([, title, detail]) => `${title}|${detail ?? ''}`)

    type Deferred<T> = { promise: Promise<T>; resolve: (v: T) => void; reject: (e: unknown) => void }
    const makeDeferred = <T,>(): Deferred<T> => {
      let resolve!: (v: T) => void
      let reject!: (e: unknown) => void
      const promise = new Promise<T>((res, rej) => {
        resolve = res
        reject = rej
      })
      return { promise, resolve, reject }
    }

    const listSchemasSpy = vi.spyOn(api, 'listSchemaInfos')
    const sidebar = mount(ExplorerSidebar)
    await sidebar.find('[data-testid="explorer-conn-row"]').trigger('click')
    await nextTick()

    // 1. Order A: click sidebar DB refresh FIRST, then click DB node to open overview -> shared in-flight request
    //    fails -> EXACTLY ONE scoped error notice.
    const dSharedA = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    listSchemasSpy.mockReturnValueOnce(dSharedA.promise)
    notifySpy.mockClear()

    await sidebar.findAll('[data-testid="explorer-db-refresh-btn"]')[0].trigger('click')
    await sidebar.findAll('[data-testid="explorer-db-row"]')[0].trigger('click')
    expect(listSchemasSpy).toHaveBeenCalledTimes(1)

    dSharedA.reject({ code: ErrorCode.ErrInternal, message: 'shared fail A', retrySafe: true })
    await flushPromises()
    expect(errorNotices()).toEqual(['加载 Schema 列表失败|连接 pg-r5-4 · 库 app_db：shared fail A'])

    // 2. Order B: click DB node FIRST, then click sidebar DB refresh -> forced refresh supersedes initial load
    //    and both await the same second request -> fails -> EXACTLY ONE scoped error notice.
    notifySpy.mockClear()
    const dInitB = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    const dRefreshB = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    listSchemasSpy.mockReturnValueOnce(dInitB.promise).mockReturnValueOnce(dRefreshB.promise)

    await sidebar.findAll('[data-testid="explorer-db-row"]')[0].trigger('click')
    await sidebar.findAll('[data-testid="explorer-db-refresh-btn"]')[0].trigger('click')

    dInitB.resolve(makeSchemaInfos(['public']))
    dRefreshB.reject({ code: ErrorCode.ErrInternal, message: 'shared fail B', retrySafe: true })
    await flushPromises()
    expect(errorNotices()).toEqual(['加载 Schema 列表失败|连接 pg-r5-4 · 库 app_db：shared fail B'])

    // 3. Closing the overview tab before a refresh fails -> late failure emits ZERO notices.
    const appTab = wsStore.tabs.find((t) => t.kind === 'overview' && t.database === 'app_db')!
    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public']))
    await wsStore.refreshOverviewTab(appTab.id)
    await flushPromises()
    notifySpy.mockClear()

    const dClose = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    listSchemasSpy.mockReturnValueOnce(dClose.promise)
    const refreshP = wsStore.refreshOverviewTab(appTab.id)
    await wsStore.closeTab(appTab.id)
    dClose.reject({ code: ErrorCode.ErrInternal, message: 'late after close', retrySafe: true })
    await refreshP
    await flushPromises()
    expect(errorNotices()).toEqual([])

    // 4. Replacing a pending overview open with another database before the earlier load fails -> ZERO notices.
    delete schemaStore.schemasMap[schemaStore.dbKey('pg-r5-4', 'app_db')]
    notifySpy.mockClear()
    const dOldDb = makeDeferred<ReturnType<typeof makeSchemaInfos>>()
    listSchemasSpy.mockReturnValueOnce(dOldDb.promise).mockResolvedValueOnce(makeSchemaInfos(['public']))

    const openOld = wsStore.openDatabaseOverview('pg-r5-4', 'app_db')
    const otherTab = await wsStore.openDatabaseOverview('pg-r5-4', 'other_db')
    expect(otherTab?.database).toBe('other_db')

    dOldDb.reject({ code: ErrorCode.ErrInternal, message: 'late after replace', retrySafe: true })
    await openOld
    await flushPromises()
    expect(errorNotices()).toEqual([])
    expect(wsStore.activeTab?.kind === 'overview' && wsStore.activeTab.database).toBe('other_db')

    sidebar.unmount()
  })

  it('invalidates open BrowseTab drafts, ChangePlanModal preview, and commit-unknown target when schema disappears or is OID-replaced', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    const pgConn = makeConn({ id: 'pg-r6-1', name: 'pg-r6-1', driver: EngineType.EnginePostgres, envColor: 'green' })
    connStore.connections = [pgConn]
    connStore.activeMap['pg-r6-1'] = makeConnectResult({
      connectionId: 'pg-r6-1',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-r6-1'] = [{ name: 'app_db', isSystem: false }]

    const listSchemasSpy = vi
      .spyOn(api, 'listSchemaInfos')
      .mockResolvedValueOnce(makeSchemaInfos(['public', 'analytics'], { public: 2200, analytics: 20001 }))
    vi.spyOn(api, 'listTables').mockResolvedValue([{ database: 'app_db', name: 'items', engine: '', estimatedRows: 1 }])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    vi.spyOn(api, 'getTableDetail').mockResolvedValue({
      database: 'app_db',
      schema: 'analytics',
      name: 'items',
      columns: [
        {
          name: 'id',
          dataType: 'int4',
          columnType: 'integer',
          nullable: false,
          isPrimaryKey: true,
          hasDefault: false,
          autoIncrement: false,
          insertable: true,
          updatable: true,
          ordinalPos: 1,
        },
        {
          name: 'name',
          dataType: 'text',
          columnType: 'text',
          nullable: false,
          isPrimaryKey: false,
          hasDefault: false,
          autoIncrement: false,
          insertable: true,
          updatable: true,
          ordinalPos: 2,
        },
      ],
      indexes: [],
      editability: {
        canWrite: true,
        rowIdentity: RowIdentityKind.RowIdentityPrimaryKey,
        keyColumns: ['id'],
        batchTransactional: true,
      },
    })
    const origIdentity = { databaseOid: 10001, schemaOid: 20001, relationOid: 30001 }
    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValue({
      columns: [
        { name: 'id', databaseType: 'int4', kind: ValueKind.KindInt, nullable: false, isPrimaryKey: true },
        { name: 'name', databaseType: 'text', kind: ValueKind.KindString, nullable: false, isPrimaryKey: false },
      ],
      rows: [[{ kind: ValueKind.KindInt, text: '1' }, { kind: ValueKind.KindString, text: 'old' }]],
      page: 1,
      pageSize: 50,
      hasMore: false,
      totalKnown: true,
      totalRows: 1,
      durationMs: 1,
      executedSql: 'SELECT * FROM "analytics"."items"',
      stableOrderUsed: true,
      editability: {
        canWrite: true,
        rowIdentity: RowIdentityKind.RowIdentityPrimaryKey,
        keyColumns: ['id'],
        batchTransactional: true,
      },
      tableIdentity: origIdentity,
    })
    const previewSpy = vi.spyOn(api, 'previewGridChanges').mockResolvedValue({
      planId: 'plan-oid-1',
      steps: [
        {
          index: 0,
          op: 'insert',
          rowKey: 'insert#1',
          sql: 'INSERT INTO "analytics"."items" ("id", "name") VALUES ($1, $2)',
          previewSql: 'INSERT INTO "analytics"."items" ("id", "name") VALUES (99, \'draft\')',
        },
      ],
      deleteCount: 0,
      updateCount: 0,
      insertCount: 1,
      isProduction: false,
    })

    await schemaStore.loadSchemas('pg-r6-1', 'app_db', true)
    const browseTab = await wsStore.openTableBrowse('pg-r6-1', 'app_db', 'analytics', 'items')
    await flushPromises()
    expect(browseTab.response?.tableIdentity).toEqual(origIdentity)

    // Add a pure INSERT draft row and open ChangePlanModal -> preview request carries TableIdentity.
    const insRowKey = gridEdit.addInsertRow(browseTab.id)
    expect(insRowKey).toBeTruthy()
    gridEdit.setInsertCell(browseTab.id, insRowKey!, 'id', { mode: CellInputMode.CellInputLiteral, text: '99' })
    gridEdit.setInsertCell(browseTab.id, insRowKey!, 'name', { mode: CellInputMode.CellInputLiteral, text: 'draft' })

    const modal = mount(ChangePlanModal, { global: { stubs: { teleport: true } } })
    uiStore.openChangePlanModal(browseTab.id)
    await flushPromises()
    expect(previewSpy).toHaveBeenCalledTimes(1)
    expect(previewSpy.mock.calls[0][0].tableIdentity).toEqual(origIdentity)
    expect(modal.find('[data-testid="change-plan-submit-btn"]').exists()).toBe(true)
    expect(modal.find('[data-testid="change-plan-submit-btn"]').attributes('disabled')).toBeUndefined()

    // Also create a second BrowseTab with an active commitUnknown frozen summary on the same schema.
    const unknownTab = await wsStore.openTableBrowse('pg-r6-1', 'app_db', 'analytics', 'orders')
    await flushPromises()
    gridEdit.setCommitUnknown(unknownTab.id, {
      error: { code: ErrorCode.ErrCommitOutcomeUnknown, message: 'commit unknown', retrySafe: false },
      planId: 'plan-unk-1',
      connEpoch: connStore.getConnectionEpoch('pg-r6-1'),
      connectionId: 'pg-r6-1',
      connectionName: 'pg-r6-1',
      targetSummary: 'app_db.analytics.orders',
      database: 'app_db',
      schema: 'analytics',
      table: 'orders',
      deleteCount: 0,
      updateCount: 1,
      insertCount: 0,
      stepsPreview: ['UPDATE "analytics"."orders" ...'],
      refreshedOnSameTarget: false,
    })

    // 1. Directory refresh confirms 'analytics' disappeared -> BrowseTab turns stale, draft preserved,
    //    open ChangePlanModal preview invalidated & submit disabled, commitUnknown summary preserved & invalidated!
    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public'], { public: 2200 }))
    await schemaStore.loadSchemas('pg-r6-1', 'app_db', true)
    await flushPromises()

    expect(wsStore.isBrowseTabStale(browseTab)).toBe(true)
    expect(browseTab.staleConnectionNotice).toContain('Schema')
    expect(gridEdit.getChangeCounts(browseTab.id).insertCount).toBe(1)
    expect(modal.find('[data-testid="change-plan-submit-btn"]').exists()).toBe(false)
    expect(modal.find('[data-testid="change-plan-reload-table-btn"]').exists()).toBe(true)
    expect(modal.text()).toContain('Schema')
    expect(gridEdit.isCommitUnknown(unknownTab.id)).toBe(true)
    expect(gridEdit.getDraft(unknownTab.id)?.commitUnknown?.targetInvalidatedReason).toContain('Schema')

    // 2. Recreating 'analytics' with a new OID (even without an intermediate absence!) also invalidates caches & BrowseTab!
    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public', 'analytics'], { public: 2200, analytics: 20002 }))
    await schemaStore.loadSchemas('pg-r6-1', 'app_db', true)
    await flushPromises()
    // Clear stale notice to simulate a user who had already reloaded on OID 20002, then external drop+recreate happens -> OID 20003.
    browseTab.staleConnectionNotice = ''
    const oKey = schemaStore.objKey('pg-r6-1', 'app_db', 'analytics')
    schemaStore.objectsMap[oKey] = {
      tables: [{ database: 'app_db', name: 'old_table_oid2', engine: '', estimatedRows: 1 }],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }
    schemaStore.catalogMap[oKey] = { database: 'app_db', schema: 'analytics', tables: { old_table_oid2: ['id'] } }

    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public', 'analytics'], { public: 2200, analytics: 20003 }))
    await schemaStore.loadSchemas('pg-r6-1', 'app_db', true)
    await flushPromises()
    expect(schemaStore.objectsMap[oKey]).toBeUndefined()
    expect(schemaStore.catalogMap[oKey]).toBeUndefined()
    expect(wsStore.isBrowseTabStale(browseTab)).toBe(true)
    expect(browseTab.staleConnectionNotice).toContain('重建')

    // 3. Re-clicking the recreated same-name table while drafts exist activates the stale tab WITHOUT discarding drafts
    //    or reloading; once drafts are discarded, re-clicking reloads fresh rows and new tableIdentity.
    const callsBeforeReopen = browseSpy.mock.calls.length
    await wsStore.openTableBrowse('pg-r6-1', 'app_db', 'analytics', 'items')
    expect(wsStore.activeTabId).toBe(browseTab.id)
    expect(wsStore.isBrowseTabStale(browseTab)).toBe(true)
    expect(gridEdit.getChangeCounts(browseTab.id).insertCount).toBe(1)
    expect(browseSpy.mock.calls.length).toBe(callsBeforeReopen)

    const newIdentity = { databaseOid: 10001, schemaOid: 20003, relationOid: 30099 }
    browseSpy.mockResolvedValueOnce({
      columns: [
        { name: 'id', databaseType: 'int4', kind: ValueKind.KindInt, nullable: false, isPrimaryKey: true },
        { name: 'name', databaseType: 'text', kind: ValueKind.KindString, nullable: false, isPrimaryKey: false },
      ],
      rows: [],
      page: 1,
      pageSize: 50,
      hasMore: false,
      totalKnown: true,
      totalRows: 0,
      durationMs: 1,
      executedSql: 'SELECT * FROM "analytics"."items"',
      stableOrderUsed: true,
      editability: {
        canWrite: true,
        rowIdentity: RowIdentityKind.RowIdentityPrimaryKey,
        keyColumns: ['id'],
        batchTransactional: true,
      },
      tableIdentity: newIdentity,
    })
    gridEdit.discardDrafts(browseTab.id)
    await wsStore.openTableBrowse('pg-r6-1', 'app_db', 'analytics', 'items')
    await flushPromises()
    expect(wsStore.isBrowseTabStale(browseTab)).toBe(false)
    expect(browseTab.response?.tableIdentity).toEqual(newIdentity)

    // 4. Even after an intermediate loadSchemas failure wipes schemasMap, a subsequent retry returning ['public']
    //    STILL detects analytics vanished and marks browseTab stale.
    listSchemasSpy.mockRejectedValueOnce(new Error('transient net error'))
    await expect(schemaStore.loadSchemas('pg-r6-1', 'app_db', true)).rejects.toThrow('transient net error')
    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public'], { public: 2200 }))
    await schemaStore.loadSchemas('pg-r6-1', 'app_db', true)
    await flushPromises()
    expect(wsStore.isBrowseTabStale(browseTab)).toBe(true)

    uiStore.closeChangePlanModal()
    modal.unmount()
  })

  it('dismisses stale sidebar context menu and invalidates open CleanupConfirmModal when catalog removes/replaces target or while schema list is refreshing', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()

    const pgConn = makeConn({ id: 'pg-r6-2', name: 'pg-r6-2', driver: EngineType.EnginePostgres, envColor: 'green' })
    connStore.connections = [pgConn]
    connStore.activeMap['pg-r6-2'] = makeConnectResult({
      connectionId: 'pg-r6-2',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-r6-2'] = [{ name: 'app_db', isSystem: false }]
    const listSchemasSpy = vi
      .spyOn(api, 'listSchemaInfos')
      .mockResolvedValueOnce(makeSchemaInfos(['public', 'analytics'], { public: 2200, analytics: 30001 }))
    let analyticsTables = [
      { database: 'app_db', schema: 'analytics', name: 'orders', oid: 40001, engine: '', estimatedRows: 10 },
    ]
    const listTablesSpy = vi.spyOn(api, 'listTables').mockImplementation(async (_c, _db, schema) =>
      schema === 'analytics' ? analyticsTables : [],
    )
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    vi.spyOn(api, 'previewCleanup').mockResolvedValue({
      action: CleanupAction.CleanupActionDrop,
      engine: EngineType.EnginePostgres,
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      steps: [
        {
          index: 0,
          targets: ['orders'],
          title: '删除表 orders',
          sql: 'DROP TABLE "analytics"."orders" RESTRICT',
        },
      ],
      confirmTarget: 'orders',
      mayAffectOtherTables: true,
      targetSnapshot: {
        connectionId: 'pg-r6-2',
        configVersion: 1,
        lifecycleEpoch: 1,
        engine: EngineType.EnginePostgres,
        database: 'app_db',
        schema: 'analytics',
        readOnly: false,
      },
    })

    const sidebar = mount(ExplorerSidebar)
    await sidebar.find('[data-testid="explorer-conn-row"]').trigger('click')
    await nextTick()
    await sidebar.find('[data-testid="explorer-db-chevron"]').trigger('click')
    await flushPromises()
    const analyticsChevron = sidebar
      .findAll('[data-testid="explorer-schema-chevron"]')
      .find((el) => el.element.parentElement?.textContent?.includes('analytics'))
    expect(analyticsChevron).toBeDefined()
    await analyticsChevron!.trigger('click')
    await flushPromises()

    // 1. Open right-click menu on table 'orders' in sidebar, then background object refresh removes 'orders':
    //    context menu MUST immediately close from DOM!
    const tableRow = sidebar.findAll('.cursor-pointer').find((el) => el.text().includes('orders'))
    expect(tableRow).toBeDefined()
    await tableRow!.trigger('contextmenu')
    await nextTick()
    expect(sidebar.text()).toContain('清空表')

    analyticsTables = []
    await schemaStore.loadObjects('pg-r6-2', 'app_db', 'analytics', true)
    await flushPromises()
    expect(sidebar.text()).not.toContain('清空表')

    // 2. Open CleanupConfirmModal for 'analytics.orders', verify execute enabled; while schema refresh is in flight,
    //    execute MUST be deferred; when schema is OID-replaced or removed, modal MUST invalidate and disable execute!
    analyticsTables = [
      { database: 'app_db', schema: 'analytics', name: 'orders', oid: 40001, engine: '', estimatedRows: 10 },
    ]
    await schemaStore.loadObjects('pg-r6-2', 'app_db', 'analytics', true)
    await flushPromises()

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    uiStore.openCleanupModal({
      action: CleanupAction.CleanupActionDrop,
      connectionId: 'pg-r6-2',
      database: 'app_db',
      schema: 'analytics',
      objects: [{ kind: ObjectKind.ObjectTable, name: 'orders' }],
    })
    await flushPromises()
    expect(modal.find('[data-testid="cleanup-confirm-btn"]').attributes('disabled')).toBeUndefined()

    // Schema list refresh starts -> dangerous execution is paused while refreshing.
    let resolveSchemas!: (v: ReturnType<typeof makeSchemaInfos>) => void
    listSchemasSpy.mockReturnValueOnce(new Promise((r) => (resolveSchemas = r)))
    const refreshP = schemaStore.loadSchemas('pg-r6-2', 'app_db', true)
    await nextTick()
    expect(modal.find('[data-testid="cleanup-catalog-refreshing-banner"]').exists()).toBe(true)
    expect(modal.find('[data-testid="cleanup-confirm-btn"]').attributes('disabled')).toBeDefined()

    // Refresh completes reporting a brand-new OID for 'analytics' -> modal invalidates immediately!
    resolveSchemas(makeSchemaInfos(['public', 'analytics'], { public: 2200, analytics: 30002 }))
    await refreshP
    await flushPromises()
    expect(modal.find('[data-testid="cleanup-catalog-invalidated-banner"]').exists()).toBe(true)
    expect(modal.find('[data-testid="cleanup-confirm-btn"]').attributes('disabled')).toBeDefined()

    uiStore.closeCleanupModal()
    modal.unmount()
    sidebar.unmount()
  })

  it('preserves explicit schema across auto-connect and rejects mismatched physical currentSchema on open, switch, and reconnect', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    const pgConn = makeConn({ id: 'pg-r6-3', name: 'pg-r6-3', driver: EngineType.EnginePostgres })
    connStore.connections = [pgConn]
    // Connection is NOT yet in activeMap when openSchemaQuery is invoked!
    const connectSpy = vi.spyOn(connStore, 'connect').mockImplementation(async (id) => {
      const res = makeConnectResult({ connectionId: id, detectedType: EngineType.EnginePostgres, currentDb: 'app_db' })
      connStore.activeMap[id] = res
      return res
    })
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue(makeSchemaInfos(['public', 'analytics']))
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue(null)
    vi.spyOn(api, 'listHistory').mockResolvedValue([])
    const closeTabSpy = vi.spyOn(api, 'closeTab').mockResolvedValue()
    const notifySpy = vi.spyOn(uiStore, 'notify')

    // 1. openSchemaQuery when activeMap is initially absent -> connects first, preserves 'analytics' (never clears to ''),
    //    and rejects if physical session returns mismatched currentSchema ('public' instead of 'analytics').
    const openSessionSpy = vi.spyOn(api, 'openTabSession').mockResolvedValueOnce({
      tabId: 'q-mismatch',
      connectionId: 'pg-r6-3',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'public',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      serverConnId: '201',
      readOnly: false,
    })

    const badTab = await wsStore.openSchemaQuery('pg-r6-3', 'app_db', 'analytics')
    expect(connectSpy).toHaveBeenCalledTimes(1)
    expect(openSessionSpy).toHaveBeenCalledWith(expect.any(String), 'pg-r6-3', 'app_db', 'analytics')
    expect(badTab).toBeNull()
    expect(closeTabSpy).toHaveBeenCalledTimes(1)
    expect(wsStore.tabs.filter((t) => t.kind === 'query')).toHaveLength(0)

    // 2. When backend confirms currentSchema === 'analytics', tab opens cleanly on 'analytics'.
    openSessionSpy.mockResolvedValueOnce({
      tabId: 'q-ok',
      connectionId: 'pg-r6-3',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'analytics',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      serverConnId: '202',
      readOnly: false,
    })
    const okTab = (await wsStore.openSchemaQuery('pg-r6-3', 'app_db', 'analytics'))!
    expect(okTab).not.toBeNull()
    expect(okTab.schema).toBe('analytics')

    // 3. switchQuerySchema returns mismatched schema ('public' instead of 'secret') -> MUST NOT display 'secret'!
    vi.spyOn(api, 'switchTabSchema').mockResolvedValueOnce({
      tabId: okTab.id,
      connectionId: 'pg-r6-3',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'analytics',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      serverConnId: '202',
      readOnly: false,
    })
    await wsStore.switchQuerySchema(okTab.id, 'secret')
    expect(okTab.schema).toBe('analytics')
    expect(notifySpy.mock.calls.some(([k, t]) => k === 'warning' && t === '切换 Schema 失败')).toBe(true)

    // 4. reconnectQueryTab returns mismatched schema ('public' instead of 'analytics') -> closes session & marks SessionLost!
    vi.spyOn(api, 'reconnectTabSession').mockResolvedValueOnce({
      tabId: okTab.id,
      connectionId: 'pg-r6-3',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'public',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 2,
      serverConnId: '203',
      readOnly: false,
    })
    closeTabSpy.mockClear()
    await wsStore.reconnectQueryTab(okTab.id)
    expect(closeTabSpy).toHaveBeenCalledWith(okTab.id)
    expect(okTab.sessionState).toBe(SessionState.SessionLost)
    expect(schemaStore.schemasMap[schemaStore.dbKey('pg-r6-3', 'app_db')]).toEqual(['public', 'analytics'])
  })

  it('prevents ExplorerSidebar browse sync from caching an empty loaded list for a vanished schema and invalidates caches on changedSchemaTargets', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    const pgConn = makeConn({ id: 'pg-r6-4', name: 'pg-r6-4', driver: EngineType.EnginePostgres })
    connStore.connections = [pgConn]
    connStore.activeMap['pg-r6-4'] = makeConnectResult({
      connectionId: 'pg-r6-4',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-r6-4'] = [{ name: 'app_db', isSystem: false }]

    const listSchemasSpy = vi
      .spyOn(api, 'listSchemaInfos')
      .mockResolvedValueOnce(makeSchemaInfos(['public', 'analytics']))
    let phase: 'old' | 'new' = 'old'
    const listTablesSpy = vi.spyOn(api, 'listTables').mockImplementation(async (_c, db, schema) => {
      if (schema === 'analytics') {
        return [{ database: db, name: phase === 'old' ? 'old_tbl' : 'recreated_tbl', engine: '', estimatedRows: 1 }]
      }
      return [{ database: db, name: 'pub_tbl', engine: '', estimatedRows: 1 }]
    })
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)
    vi.spyOn(api, 'browseTable').mockResolvedValue(null)

    await schemaStore.loadSchemas('pg-r6-4', 'app_db', true)
    const browseTab = await wsStore.openTableBrowse('pg-r6-4', 'app_db', 'analytics', 'old_tbl')
    const otherTab = await wsStore.openDatabaseOverview('pg-r6-4', 'app_db', 'public')
    expect(otherTab).not.toBeNull()
    const sidebar = mount(ExplorerSidebar)
    await flushPromises()

    // 1. 'analytics' disappears -> activate old BrowseTab -> sidebar sync MUST NOT call listTables('analytics')
    //    or cache an empty loaded object list for vanished 'analytics'!
    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public']))
    await schemaStore.loadSchemas('pg-r6-4', 'app_db', true)
    await flushPromises()

    listTablesSpy.mockClear()
    wsStore.setActiveTab(browseTab.id)
    await flushPromises()
    const aKey = schemaStore.objKey('pg-r6-4', 'app_db', 'analytics')
    expect(listTablesSpy.mock.calls.filter(([, , s]) => s === 'analytics')).toHaveLength(0)
    expect(schemaStore.objectsMap[aKey]).toBeUndefined()

    // 2. Recreate 'analytics' -> loading objects fetches fresh 'recreated_tbl', NOT empty cached list!
    phase = 'new'
    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public', 'analytics']))
    await schemaStore.loadSchemas('pg-r6-4', 'app_db', true)
    await flushPromises()
    const loaded = await schemaStore.loadObjects('pg-r6-4', 'app_db', 'analytics')
    expect(loaded?.tables.map((t) => t.name)).toEqual(['recreated_tbl'])

    // 3. P2-7: changedSchemaTargets is a refresh cue rather than blind invalidation:
    //    - When refreshed schema OID is unchanged (e.g. no-op CREATE SCHEMA IF NOT EXISTS / ALTER OWNER),
    //      existing objects & catalog caches stay intact.
    //    - When refreshed schema OID actually changes (or schema disappears), caches are invalidated.
    schemaStore.catalogMap[aKey] = { database: 'app_db', schema: 'analytics', tables: { recreated_tbl: ['id'] } }
    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public', 'analytics'], { public: 2200, analytics: 50001 }))
    await schemaStore.loadSchemas('pg-r6-4', 'app_db', true)
    await schemaStore.loadObjects('pg-r6-4', 'app_db', 'analytics', true)
    schemaStore.catalogMap[aKey] = { database: 'app_db', schema: 'analytics', tables: { recreated_tbl: ['id'] } }

    // 3a. Same OID -> preserved!
    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public', 'analytics'], { public: 2200, analytics: 50001 }))
    await schemaStore.applySchemaChanges('pg-r6-4', {
      changedSchemas: ['app_db'],
      changedSchemaTargets: [{ database: 'app_db', schema: 'analytics' }],
    })
    await flushPromises()
    expect(schemaStore.objectsMap[aKey]?.tables.map((t) => t.name)).toEqual(['recreated_tbl'])
    expect(schemaStore.catalogMap[aKey]).toBeDefined()

    // 3b. Changed OID -> invalidated!
    listSchemasSpy.mockResolvedValueOnce(makeSchemaInfos(['public', 'analytics'], { public: 2200, analytics: 50002 }))
    await schemaStore.applySchemaChanges('pg-r6-4', {
      changedSchemas: ['app_db'],
      changedSchemaTargets: [{ database: 'app_db', schema: 'analytics' }],
    })
    await flushPromises()
    expect(schemaStore.objectsMap[aKey]).toBeUndefined()
    expect(schemaStore.catalogMap[aKey]).toBeUndefined()

    sidebar.unmount()
  })

  it('completes background schema confirmation without stealing focus when switching tabs, and wakes up immediately when a newer schema load finishes before a hung old request', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    const pgConn = makeConn({ id: 'pg-r6-5', name: 'pg-r6-5', driver: EngineType.EnginePostgres })
    connStore.connections = [pgConn]
    connStore.activeMap['pg-r6-5'] = makeConnectResult({
      connectionId: 'pg-r6-5',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-r6-5'] = [{ name: 'app_db', isSystem: false }]
    vi.spyOn(api, 'listTables').mockImplementation(async (_c, db, schema) => [
      { database: db, name: `${schema}_tbl`, engine: '', estimatedRows: 1 },
    ])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])

    const listSchemasSpy = vi
      .spyOn(api, 'listSchemaInfos')
      .mockResolvedValueOnce(makeSchemaInfos(['public', 'analytics']))

    const tabA = (await wsStore.openDatabaseOverview('pg-r6-5', 'app_db', 'public'))!
    const tabB = makeQueryTab({ id: 'q-other-tab', connectionId: 'pg-r6-5', database: 'app_db', schema: 'public' })
    wsStore.tabs.push(tabB)
    wsStore.setActiveTab(tabA.id)
    await flushPromises()

    // 1. Start a hung slow schema load dHung (never resolves during test!), click sidebar 'analytics' on tabA,
    //    IMMEDIATELY switch away to tabB, then trigger a newer refresh dFast that completes first:
    //    - tabA wakes up IMMEDIATELY on dFast without waiting for dHung!
    //    - tabA confirms 'analytics' in background!
    //    - tabA MUST NOT steal active focus away from tabB!
    const dHung = new Promise<ReturnType<typeof makeSchemaInfos>>(() => {})
    let resolveFast!: (v: ReturnType<typeof makeSchemaInfos>) => void
    const dFast = new Promise<ReturnType<typeof makeSchemaInfos>>((r) => (resolveFast = r))
    listSchemasSpy.mockReturnValueOnce(dHung).mockReturnValueOnce(dFast)

    void schemaStore.loadSchemas('pg-r6-5', 'app_db', true)
    const openAnalyticsP = wsStore.openDatabaseOverview('pg-r6-5', 'app_db', 'analytics')
    expect(tabA.schema).toBe('')
    expect(tabA.desiredSchema).toBe('analytics')

    // User immediately switches to another tab!
    wsStore.setActiveTab(tabB.id)
    expect(wsStore.activeTab?.id).toBe(tabB.id)

    // Newer schema load completes while dHung is still pending forever!
    const fastLoadP = schemaStore.loadSchemas('pg-r6-5', 'app_db', true)
    resolveFast(makeSchemaInfos(['public', 'analytics']))
    await fastLoadP
    await openAnalyticsP
    await flushPromises()

    expect(wsStore.activeTab?.id).toBe(tabB.id)
    expect(tabA.schema).toBe('analytics')
    expect(tabA.title).toBe('app_db.analytics')
    expect(schemaStore.objectsMap[schemaStore.objKey('pg-r6-5', 'app_db', 'analytics')]?.loaded).toBe(true)
  })

  it('reports object-load failure once without misreporting as schema failure and shows retry UI instead of empty state in overview', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    const pgConn = makeConn({ id: 'pg-r6-6', name: 'pg-r6-6', driver: EngineType.EnginePostgres })
    connStore.connections = [pgConn]
    connStore.activeMap['pg-r6-6'] = makeConnectResult({
      connectionId: 'pg-r6-6',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-r6-6'] = [{ name: 'app_db', isSystem: false }]

    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue(makeSchemaInfos(['public']))
    const listTablesSpy = vi.spyOn(api, 'listTables').mockRejectedValueOnce({
      code: ErrorCode.ErrInternal,
      message: 'permission denied for relation pg_class',
      retrySafe: true,
    })
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])

    const notifySpy = vi.spyOn(uiStore, 'notify')
    const errorNotices = () =>
      notifySpy.mock.calls
        .filter(([kind]) => kind === 'error')
        .map(([, title, detail]) => `${title}|${detail ?? ''}`)

    // 1. Expand DB chevron in ExplorerSidebar: listSchemaInfos succeeds, listTables fails ->
    //    EXACTLY ONE '加载对象列表失败' notice (NEVER a second '加载 Schema 列表失败' notice!).
    const sidebar = mount(ExplorerSidebar)
    await sidebar.find('[data-testid="explorer-conn-row"]').trigger('click')
    await nextTick()
    await sidebar.find('[data-testid="explorer-db-chevron"]').trigger('click')
    await flushPromises()

    expect(errorNotices()).toEqual([
      '加载对象列表失败|连接 pg-r6-6 · 库 app_db · Schema public：permission denied for relation pg_class',
    ])

    // 2. Mount DatabaseOverviewView on that failed object scope -> shows retry error UI, NOT '当前分类暂无对象'!
    listTablesSpy.mockRejectedValueOnce({
      code: ErrorCode.ErrInternal,
      message: 'permission denied for relation pg_class',
      retrySafe: true,
    })
    const tab = (await wsStore.openDatabaseOverview('pg-r6-6', 'app_db', 'public'))!
    await flushPromises()
    const view = mount(DatabaseOverviewView, { props: { tab, active: true } })
    await flushPromises()

    expect(view.find('[data-testid="overview-objects-load-error"]').exists()).toBe(true)
    expect(view.find('[data-testid="overview-retry-objects-btn"]').exists()).toBe(true)
    expect(view.text()).not.toContain('当前分类暂无对象')

    // 3. Clicking retry when objects succeed returning [] -> NOW shows '当前分类暂无对象' cleanly!
    listTablesSpy.mockResolvedValueOnce([])
    await view.find('[data-testid="overview-retry-objects-btn"]').trigger('click')
    await flushPromises()
    expect(view.find('[data-testid="overview-objects-load-error"]').exists()).toBe(false)
    expect(view.text()).toContain('当前分类暂无对象')

    view.unmount()
    sidebar.unmount()
  })

  it('P1-3: accepts confirmed empty currentSchema from ExecuteSQL response, renders (无当前 Schema), and gates stale epochs', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    connStore.connections = [makeConn({ id: 'pg-r7-1', name: 'pg-r7-1', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-r7-1'] = makeConnectResult({
      connectionId: 'pg-r7-1',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.schemasMap[schemaStore.dbKey('pg-r7-1', 'app_db')] = ['public', 'analytics']

    const tab = makeQueryTab({
      id: 'q-r7-1',
      connectionId: 'pg-r7-1',
      database: 'app_db',
      schema: 'public',
      sessionEpoch: 2,
      sessionEstablished: true,
      sessionState: SessionState.SessionAliveIdle,
    })
    wsStore.tabs.push(tab)
    const reactiveTab = wsStore.tabs[wsStore.tabs.length - 1]
    if (reactiveTab.kind !== 'query') throw new Error('expected query tab')
    wsStore.activeTabId = reactiveTab.id

    const view = mount(QueryTabView, {
      props: { tab: reactiveTab, active: true },
      global: { stubs: { SqlEditor: true, ResultPanel: true, QueryHistoryDrawer: true } },
    })
    await nextTick()
    expect((view.find('[data-testid="query-schema-select"]').element as HTMLSelectElement).value).toBe('public')

    const execSpy = vi.spyOn(api, 'executeSQL')
    vi.spyOn(api, 'listHistory').mockResolvedValue([])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue(null)

    // Confirmed empty current_schema('') clears tab.schema and renders "(无当前 Schema)".
    execSpy.mockResolvedValueOnce({
      tabId: tab.id,
      execId: 'e-1',
      statements: [],
      totalMs: 2,
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: '',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 2,
    })
    await wsStore.executeQuery(tab.id, { runMode: 'current', sqlOverride: 'SET search_path TO ""', cursorOffset: 0 })
    await nextTick()
    expect(tab.schema).toBe('')
    const selectEl = view.find('[data-testid="query-schema-select"]').element as HTMLSelectElement
    expect(selectEl.value).toBe('')
    expect(view.find('[data-testid="query-schema-select"]').text()).toContain('(无当前 Schema)')

    // Stale epoch response MUST NOT overwrite tab.schema back to 'public'.
    execSpy.mockResolvedValueOnce({
      tabId: tab.id,
      execId: 'e-old',
      statements: [],
      totalMs: 1,
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'public',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
    })
    await wsStore.executeQuery(tab.id, { runMode: 'current', sqlOverride: 'SELECT 1', cursorOffset: 0 })
    await nextTick()
    expect(tab.schema).toBe('')

    // Confirmed switch to 'analytics', followed by unknown-schema failure response -> clears stale schema name
    // and marks schemaKnown=false so UI renders "(Schema 未知)" instead of continuing to display 'analytics'.
    execSpy.mockResolvedValueOnce({
      tabId: tab.id,
      execId: 'e-2',
      statements: [],
      totalMs: 2,
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'analytics',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 2,
    })
    await wsStore.executeQuery(tab.id, { runMode: 'current', sqlOverride: 'SET search_path TO analytics', cursorOffset: 0 })
    expect(tab.schema).toBe('analytics')
    expect(tab.schemaKnown).toBe(true)

    execSpy.mockResolvedValueOnce({
      tabId: tab.id,
      execId: 'e-3',
      statements: [],
      totalMs: 2,
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: '',
      currentSchemaKnown: false,
      sessionState: SessionState.SessionAliveFailedTx,
      sessionEpoch: 2,
    })
    await wsStore.executeQuery(tab.id, { runMode: 'current', sqlOverride: 'SELECT 1/0', cursorOffset: 0 })
    await nextTick()
    expect(tab.schemaKnown).toBe(false)
    expect(tab.schema).toBe('')
    expect(selectEl.value).toBe('__hesper_unknown_schema__')
    expect(view.find('[data-testid="query-schema-select"]').text()).toContain('(Schema 未知)')

    view.unmount()
  })

  it('P2-1: freezes tableIdentity in commitUnknown and rejects replacing tab.response when verify-reload sees a replaced PG table or missing identity', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()
    const gridEdit = useGridEditStore()

    connStore.connections = [makeConn({ id: 'pg-r7-2', name: 'pg-r7-2', driver: EngineType.EnginePostgres, envColor: 'green' })]
    connStore.activeMap['pg-r7-2'] = makeConnectResult({
      connectionId: 'pg-r7-2',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })

    const origIdentity = { databaseOid: 16384, schemaOid: 2200, relationOid: 70001 }
    const origResp: BrowseTableResponse = {
      ...makeBrowseResponse('orders'),
      rows: [[{ kind: ValueKind.KindInt, text: '1' }, { kind: ValueKind.KindString, text: 'original-row' }]],
      tableIdentity: origIdentity,
    }
    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValueOnce(origResp)
    vi.spyOn(api, 'getTableDetail').mockResolvedValue({
      database: 'app_db',
      schema: 'public',
      name: 'orders',
      engine: '',
      columns: [
        { name: 'id', dataType: 'int4', columnType: 'integer', nullable: false, isPrimaryKey: true, hasDefault: false, autoIncrement: false, insertable: true, updatable: true, ordinalPos: 1 },
        { name: 'name', dataType: 'text', columnType: 'text', nullable: true, isPrimaryKey: false, hasDefault: false, autoIncrement: false, insertable: true, updatable: true, ordinalPos: 2 },
      ],
      indexes: [{ name: 'orders_pkey', columns: ['id'], unique: true, primary: true }],
      editability: origResp.editability,
    })
    vi.spyOn(api, 'previewGridChanges').mockResolvedValue({
      planId: 'plan-r7-p21',
      isProduction: false,
      deleteCount: 0,
      updateCount: 1,
      insertCount: 0,
      steps: [{ index: 0, op: 'update', rowKey: 'row-1', sql: 'UPDATE "public"."orders" SET "name" = $1 WHERE "id" = $2', previewSql: 'UPDATE "public"."orders" SET "name" = \'edited-row\' WHERE "id" = 1', params: ["'edited-row'", '1'] }],
    })
    vi.spyOn(api, 'applyGridChanges').mockResolvedValue({
      planId: 'plan-r7-p21',
      outcome: GridApplyOutcome.GridApplyUnknown,
      appliedCount: 0,
      deleteCount: 0,
      updateCount: 0,
      insertCount: 0,
      error: { code: ErrorCode.ErrCommitOutcomeUnknown, message: 'COMMIT unknown', retrySafe: false },
    })

    const tab = await wsStore.openTableBrowse('pg-r7-2', 'app_db', 'public', 'orders')
    gridEdit.setExistingCell(tab.id, 0, 'name', tab.response!.rows![0]![1], {
      mode: CellInputMode.CellInputLiteral,
      text: 'edited-row',
    })

    const wrapper = mount({
      components: { TableBrowseView, ChangePlanModal },
      setup: () => ({ tab }),
      template: '<div><TableBrowseView :tab="tab" /><ChangePlanModal /></div>',
    })
    uiStore.openChangePlanModal(tab.id)
    await flushPromises()
    await wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
    await flushPromises()

    const unk = gridEdit.drafts[tab.id]?.commitUnknown
    expect(unk?.tableIdentity).toEqual(origIdentity)
    expect(unk?.refreshedOnSameTarget).toBe(false)

    // Verify-reload returns a brand-new PG relation with DIFFERENT relationOid (same name/structure).
    browseSpy.mockResolvedValueOnce({
      ...origResp,
      rows: [[{ kind: ValueKind.KindInt, text: '1' }, { kind: ValueKind.KindString, text: 'brand-new-table-row' }]],
      tableIdentity: { databaseOid: 16384, schemaOid: 2200, relationOid: 70002 },
    })
    await wrapper.find('[data-testid="browse-refresh-unknown-btn"]').trigger('click')
    await flushPromises()

    // MUST NOT replace tab.response or mark refreshedOnSameTarget=true!
    expect(tab.response?.rows?.[0]?.[1]?.text).toBe('original-row')
    expect(gridEdit.drafts[tab.id]?.commitUnknown?.refreshedOnSameTarget).toBe(false)
    expect(gridEdit.drafts[tab.id]?.commitUnknown?.targetInvalidatedReason).toContain('物理对象标识')
    expect(wrapper.find('[data-testid="browse-unknown-frozen-summary"]').text()).toContain('edited-row')
    expect(wrapper.find('[data-testid="browse-refresh-unknown-btn"]').exists()).toBe(false)

    wrapper.unmount()
  })

  it('P2-2: blocks CleanupConfirmModal on object-list refresh/failure, invalidates on kind or PG OID change, aborts SSH retry via canRetry, and delivers already-dispatched reports', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'pg-r7-3', name: 'pg-r7-3', driver: EngineType.EnginePostgres, envColor: 'green' })]
    connStore.activeMap['pg-r7-3'] = makeConnectResult({
      connectionId: 'pg-r7-3',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-r7-3'] = [{ name: 'app_db', isSystem: false }]
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue(makeSchemaInfos(['public'], { public: 2200 }))
    let liveTables = [{ database: 'app_db', schema: 'public', name: 'items', oid: 5001, engine: '', estimatedRows: 3 }]
    let liveViews: Array<{ database: string; schema: string; name: string; kind: ObjectKind; oid: number }> = []
    const listTablesSpy = vi.spyOn(api, 'listTables').mockImplementation(async () => liveTables)
    vi.spyOn(api, 'listViews').mockImplementation(async () => liveViews)
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    mockPerTableDropPreview('pg-r7-3')

    await schemaStore.loadSchemas('pg-r7-3', 'app_db', true)
    await schemaStore.loadObjects('pg-r7-3', 'app_db', 'public', true)

    const modal = mount({
      components: { CleanupConfirmModal, SSHSecretModal },
      template: '<div><CleanupConfirmModal /><SSHSecretModal /></div>',
    })
    uiStore.openCleanupModal({
      action: CleanupAction.CleanupActionDrop,
      connectionId: 'pg-r7-3',
      database: 'app_db',
      schema: 'public',
      objects: [{ kind: ObjectKind.ObjectTable, name: 'items' }],
    })
    await flushPromises()
    expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    // 1. Object list refresh in flight -> blocks with refreshing banner while preserving preview SQL.
    let resolveObjRefresh!: (v: typeof liveTables) => void
    let rejectObjRefresh!: (e: unknown) => void
    listTablesSpy.mockReturnValueOnce(
      new Promise((res, rej) => {
        resolveObjRefresh = res
        rejectObjRefresh = rej
      }),
    )
    const p1 = schemaStore.loadObjects('pg-r7-3', 'app_db', 'public', true)
    await nextTick()
    expect(modal.find('[data-testid="cleanup-catalog-refreshing-banner"]').exists()).toBe(true)
    expect(modal.find('[data-testid="cleanup-preview-sql"]').text()).toContain('DROP TABLE')
    expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // 2. Object list refresh fails -> shows failed banner and keeps execute disabled (offline preview still visible).
    rejectObjRefresh({ code: ErrorCode.ErrInternal, message: 'catalog timeout', retrySafe: true })
    await p1.catch(() => {})
    await flushPromises()
    expect(modal.find('[data-testid="cleanup-catalog-failed-banner"]').exists()).toBe(true)
    expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // 3. Reload recovers same OID -> execute re-enables; then kind changes from Table to View -> invalidates!
    await schemaStore.loadObjects('pg-r7-3', 'app_db', 'public', true)
    await flushPromises()
    expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    liveTables = []
    liveViews = [{ database: 'app_db', schema: 'public', name: 'items', kind: ObjectKind.ObjectView, oid: 5002 }]
    await schemaStore.loadObjects('pg-r7-3', 'app_db', 'public', true)
    await flushPromises()
    expect(modal.find('[data-testid="cleanup-catalog-invalidated-banner"]').exists()).toBe(true)
    expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    uiStore.closeCleanupModal()

    // 4. Same-schema PG OID replacement invalidates BOTH ExplorerSidebar context menu AND CleanupConfirmModal,
    //    and aborts SSH challenge retry via canRetry before dropObjectsWithSSHSecret is called!
    liveViews = []
    liveTables = [{ database: 'app_db', schema: 'public', name: 'items', oid: 5001, engine: '', estimatedRows: 3 }]
    await schemaStore.loadObjects('pg-r7-3', 'app_db', 'public', true)

    const sidebar = mount(ExplorerSidebar)
    await sidebar.find('[data-testid="explorer-conn-row"]').trigger('click')
    await nextTick()
    await sidebar.find('[data-testid="explorer-db-chevron"]').trigger('click')
    await flushPromises()
    const row = sidebar.findAll('.cursor-pointer').find((el) => el.text().includes('items'))
    expect(row).toBeDefined()
    await row!.trigger('contextmenu')
    await nextTick()
    expect(sidebar.text()).toContain('清空表')

    // Replace PG table OID 5001 -> 5009 in-place -> sidebar context menu MUST close!
    liveTables = [{ database: 'app_db', schema: 'public', name: 'items', oid: 5009, engine: '', estimatedRows: 0 }]
    await schemaStore.loadObjects('pg-r7-3', 'app_db', 'public', true)
    await flushPromises()
    expect(sidebar.text()).not.toContain('清空表')
    sidebar.unmount()

    // Now test SSH challenge retry abort: first dropObjects requires SSH auth; before user enters password,
    // OID changes 5009 -> 5099 -> submitting SSH modal aborts retry via canRetry (dropObjectsWithSSHSecret NOT called).
    const dropSpy = vi.spyOn(api, 'dropObjects').mockRejectedValueOnce({
      code: ErrorCode.ErrAuthFailed,
      message: 'SSH 密码验证',
      retrySafe: true,
      sshAuthPrompt: {
        connectionId: 'pg-r7-3',
        hostPort: '10.0.0.1:22',
        username: 'ops',
        authMethod: 'password',
      },
    })
    const dropWithSecretSpy = vi.spyOn(api, 'dropObjectsWithSSHSecret')

    uiStore.openCleanupModal({
      action: CleanupAction.CleanupActionDrop,
      connectionId: 'pg-r7-3',
      database: 'app_db',
      schema: 'public',
      objects: [{ kind: ObjectKind.ObjectTable, name: 'items' }],
    })
    await flushPromises()
    await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
    await flushPromises()
    expect(dropSpy).toHaveBeenCalledTimes(1)
    expect(modal.find('[data-testid="ssh-secret-input"]').exists()).toBe(true)

    // Catalog changes while SSH modal is waiting!
    liveTables = [{ database: 'app_db', schema: 'public', name: 'items', oid: 5099, engine: '', estimatedRows: 0 }]
    await schemaStore.loadObjects('pg-r7-3', 'app_db', 'public', true)
    await flushPromises()

    await modal.find('[data-testid="ssh-secret-input"]').setValue('s3cr3t')
    await modal.findComponent(SSHSecretModal).find('form').trigger('submit')
    await flushPromises()
    expect(uiStore.cleanupExecuting).toBe(false)
    expect(modal.find('[data-testid="ssh-secret-input"]').exists()).toBe(false)
    expect(dropWithSecretSpy).not.toHaveBeenCalled()
    expect(modal.find('[data-testid="cleanup-catalog-invalidated-banner"]').exists()).toBe(true)
    uiStore.closeCleanupModal()
    await nextTick()

    // 5. Already-dispatched RPC still delivers its real MigrationReport even if catalog changes while in flight!
    let resolveInFlight!: (r: MigrationReport) => void
    dropSpy.mockReturnValueOnce(new Promise((r) => (resolveInFlight = r)))
    uiStore.openCleanupModal({
      action: CleanupAction.CleanupActionDrop,
      connectionId: 'pg-r7-3',
      database: 'app_db',
      schema: 'public',
      objects: [{ kind: ObjectKind.ObjectTable, name: 'items' }],
    })
    await flushPromises()
    await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
    await nextTick()
    expect(dropSpy).toHaveBeenCalledTimes(2)

    // Background refresh removes 'items' while dropObjects RPC is ALREADY in flight.
    liveTables = []
    await schemaStore.loadObjects('pg-r7-3', 'app_db', 'public', true)
    resolveInFlight({
      action: CleanupAction.CleanupActionDrop,
      planAtomicity: DDLAtomicity.AtomicityNonAtomic,
      overallStatus: 'outcome_unknown',
      stepResults: [dropTableStep(0, 'items', StepOutcome.StepOutcomeUnknown)],
      requireInspectDdl: true,
      succeededCount: 0,
      failedCount: 0,
      unknownCount: 1,
    })
    await flushPromises()
    expect(uiStore.ddlReportModal?.report.overallStatus).toBe('outcome_unknown')

    void resolveObjRefresh
    modal.unmount()
  })

  it('P2-4: loads dropdown schema options without switching empty session schema, and auto-connects while preserving explicit schema on openOverviewQuery and openQuickQuery', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    connStore.connections = [makeConn({ id: 'pg-r7-4', name: 'pg-r7-4', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-r7-4'] = makeConnectResult({
      connectionId: 'pg-r7-4',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    const listSchemasSpy = vi
      .spyOn(api, 'listSchemaInfos')
      .mockResolvedValue(makeSchemaInfos(['public', 'billing', 'analytics']))
    const switchSchemaSpy = vi.spyOn(api, 'switchTabSchema')
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue(null)
    vi.spyOn(api, 'listHistory').mockResolvedValue([])

    // 1. Cold-start openQueryTab returning non-empty 'billing' STILL loads dropdown schema options!
    const openSpy = vi.spyOn(api, 'openTabSession').mockResolvedValueOnce({
      tabId: 'q-cold',
      connectionId: 'pg-r7-4',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'billing',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      serverConnId: '301',
      readOnly: false,
    })
    const q1 = (await wsStore.openQueryTab('pg-r7-4', 'app_db'))!
    expect(q1.schema).toBe('billing')
    expect(schemaStore.schemasMap[schemaStore.dbKey('pg-r7-4', 'app_db')]).toEqual(['public', 'billing', 'analytics'])
    expect(switchSchemaSpy).not.toHaveBeenCalled()

    // 2. switchQueryDatabase returning empty currentSchema preserves '' and loads dropdown for new DB without switchTabSchema!
    vi.spyOn(api, 'switchTabDatabase').mockResolvedValueOnce({
      tabId: q1.id,
      connectionId: 'pg-r7-4',
      currentDb: 'other_db',
      currentDbKnown: true,
      currentSchema: '',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 2,
      serverConnId: '302',
      readOnly: false,
    })
    await wsStore.switchQueryDatabase(q1.id, 'other_db')
    expect(q1.database).toBe('other_db')
    expect(q1.schema).toBe('')
    expect(switchSchemaSpy).not.toHaveBeenCalled()
    expect(schemaStore.schemasMap[schemaStore.dbKey('pg-r7-4', 'other_db')]).toEqual(['public', 'billing', 'analytics'])

    // 3. openOverviewQuery & openQuickQuery when disconnected (!activeMap) connect first and preserve explicit schema!
    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    const ov = (await wsStore.openDatabaseOverview('pg-r7-4', 'app_db', 'analytics'))!
    await flushPromises()
    wsStore.setActiveTab(ov.id)

    delete connStore.activeMap['pg-r7-4']
    const connectSpy = vi.spyOn(connStore, 'connect').mockImplementation(async (id) => {
      const res = makeConnectResult({ connectionId: id, detectedType: EngineType.EnginePostgres, currentDb: 'app_db' })
      connStore.activeMap[id] = res
      return res
    })
    openSpy.mockImplementation(async (tabId, connectionId, db, schema) => ({
      tabId,
      connectionId,
      currentDb: db,
      currentDbKnown: true,
      currentSchema: schema,
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 3,
      serverConnId: '303',
      readOnly: false,
    }))

    const qFromOv = await wsStore.openOverviewQuery(ov.id, 'orders')
    expect(connectSpy).toHaveBeenCalledTimes(1)
    expect(qFromOv?.schema).toBe('analytics')
    expect(openSpy).toHaveBeenLastCalledWith(expect.any(String), 'pg-r7-4', 'app_db', 'analytics')

    wsStore.setActiveTab(ov.id)
    delete connStore.activeMap['pg-r7-4']
    await wsStore.openQuickQuery()
    expect(connectSpy).toHaveBeenCalledTimes(2)
    expect(wsStore.activeTab?.kind === 'query' && wsStore.activeTab.schema).toBe('analytics')
    expect(openSpy).toHaveBeenLastCalledWith(expect.any(String), 'pg-r7-4', 'app_db', 'analytics')
    void listSchemasSpy
  })

  it('P2-5: aborts explicit openQueryTab on ErrSchemaChanged, gates QueryTabView and executeQuery until sessionEstablished, and recovers on 2nd reconnect via openTabSession', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()

    connStore.connections = [makeConn({ id: 'pg-r7-5', name: 'pg-r7-5', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-r7-5'] = makeConnectResult({
      connectionId: 'pg-r7-5',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue(makeSchemaInfos(['public', 'analytics']))
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue(null)
    vi.spyOn(api, 'listHistory').mockResolvedValue([])
    const closeTabSpy = vi.spyOn(api, 'closeTab').mockResolvedValue()
    const execSpy = vi.spyOn(api, 'executeSQL')

    // 1. Explicit schema open receiving ErrSchemaChanged removes pending tab and returns null.
    const openSpy = vi.spyOn(api, 'openTabSession').mockRejectedValueOnce({
      code: ErrorCode.ErrSchemaChanged,
      message: 'schema analytics not found',
      retrySafe: false,
    })
    const rejectedTab = await wsStore.openQueryTab('pg-r7-5', 'app_db', 'analytics')
    expect(rejectedTab).toBeNull()
    expect(wsStore.tabs.filter((t) => t.kind === 'query')).toHaveLength(0)

    // 2. While openTabSession is still pending (sessionEstablished === false), QueryTabView disables Run/RunAll/Schema
    //    and executeQuery refuses to call api.executeSQL.
    let resolveOpen!: (v: Awaited<ReturnType<typeof api.openTabSession>>) => void
    openSpy.mockReturnValueOnce(new Promise((r) => (resolveOpen = r)))
    const openP = wsStore.openQueryTab('pg-r7-5', 'app_db', 'analytics')
    await nextTick()
    const pendingTab = wsStore.tabs.find((t) => t.kind === 'query')!
    expect(pendingTab.kind === 'query' && pendingTab.sessionEstablished).toBe(false)
    expect(wsStore.isQueryTabReady(pendingTab)).toBe(false)

    const view = mount(QueryTabView, {
      props: { tab: pendingTab, active: true },
      global: { stubs: { SqlEditor: true, ResultPanel: true, QueryHistoryDrawer: true } },
    })
    await nextTick()
    expect((view.find('[data-testid="query-run-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    expect((view.find('[data-testid="query-run-all-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    expect((view.find('[data-testid="query-schema-select"]').element as HTMLSelectElement).disabled).toBe(true)
    await wsStore.executeQuery(pendingTab.id, { runMode: 'current', sqlOverride: 'SELECT 1', cursorOffset: 0 })
    expect(execSpy).not.toHaveBeenCalled()

    // Resolve openTabSession -> tab becomes ready.
    resolveOpen({
      tabId: pendingTab.id,
      connectionId: 'pg-r7-5',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'analytics',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      serverConnId: '401',
      readOnly: false,
    })
    await openP
    await nextTick()
    expect(wsStore.isQueryTabReady(pendingTab)).toBe(true)

    // 3. First reconnect returns mismatched schema ('public' instead of 'analytics') -> closes backend tab and
    //    resets sessionEstablished = false. Second reconnect MUST call openTabSession (NOT reconnectTabSession) and recover!
    const reconnectSpy = vi.spyOn(api, 'reconnectTabSession').mockResolvedValueOnce({
      tabId: pendingTab.id,
      connectionId: 'pg-r7-5',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'public',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 2,
      serverConnId: '402',
      readOnly: false,
    })
    await wsStore.reconnectQueryTab(pendingTab.id)
    expect(closeTabSpy).toHaveBeenCalledWith(pendingTab.id)
    expect(pendingTab.sessionEstablished).toBe(false)
    expect(pendingTab.sessionState).toBe(SessionState.SessionLost)

    openSpy.mockResolvedValueOnce({
      tabId: pendingTab.id,
      connectionId: 'pg-r7-5',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'analytics',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 3,
      serverConnId: '403',
      readOnly: false,
    })
    await wsStore.reconnectQueryTab(pendingTab.id)
    expect(reconnectSpy).toHaveBeenCalledTimes(1)
    expect(openSpy).toHaveBeenLastCalledWith(pendingTab.id, 'pg-r7-5', 'app_db', 'analytics')
    expect(pendingTab.sessionEstablished).toBe(true)
    expect(pendingTab.sessionState).toBe(SessionState.SessionAliveIdle)
    expect(pendingTab.schema).toBe('analytics')

    view.unmount()
  })

  it('P2-6: wakes up initial schema-load initiator immediately from empty cache when a newer forced loadSchemas finishes first (overview and ExplorerSidebar)', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    connStore.connections = [makeConn({ id: 'pg-r7-6', name: 'pg-r7-6', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-r7-6'] = makeConnectResult({
      connectionId: 'pg-r7-6',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-r7-6'] = [{ name: 'app_db', isSystem: false }]
    vi.spyOn(api, 'listTables').mockResolvedValue([
      { database: 'app_db', schema: 'analytics', name: 'metrics', oid: 6001, engine: '', estimatedRows: 1 },
    ])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)
    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResponse('metrics'))

    // 1. From EMPTY schemasMap cache, openDatabaseOverview initiates hung 1st loadSchemas; newer forced refresh finishes first.
    const dHung1 = new Promise<ReturnType<typeof makeSchemaInfos>>(() => {})
    let resolveFast1!: (v: ReturnType<typeof makeSchemaInfos>) => void
    const dFast1 = new Promise<ReturnType<typeof makeSchemaInfos>>((r) => (resolveFast1 = r))
    const listSchemasSpy = vi.spyOn(api, 'listSchemaInfos').mockReturnValueOnce(dHung1).mockReturnValueOnce(dFast1)

    const ovP = wsStore.openDatabaseOverview('pg-r7-6', 'app_db', 'analytics')
    await nextTick()
    const forceP1 = schemaStore.loadSchemas('pg-r7-6', 'app_db', true)
    resolveFast1(makeSchemaInfos(['public', 'analytics'], { public: 2200, analytics: 61001 }))
    await forceP1
    const ovTab = await ovP
    expect(ovTab?.schema).toBe('analytics')
    expect(ovTab?.desiredSchema).toBe('analytics')

    // 2. Same empty-cache initiator wake-up in ExplorerSidebar.syncExplorerToActiveBrowseTab!
    delete schemaStore.schemasMap[schemaStore.dbKey('pg-r7-6', 'app_db')]
    delete schemaStore.objectsMap[schemaStore.objKey('pg-r7-6', 'app_db', 'analytics')]

    const dHung2 = new Promise<ReturnType<typeof makeSchemaInfos>>(() => {})
    let resolveFast2!: (v: ReturnType<typeof makeSchemaInfos>) => void
    const dFast2 = new Promise<ReturnType<typeof makeSchemaInfos>>((r) => (resolveFast2 = r))
    listSchemasSpy.mockReturnValueOnce(dHung2).mockReturnValueOnce(dFast2)

    const browseTab = await wsStore.openTableBrowse('pg-r7-6', 'app_db', 'analytics', 'metrics')
    wsStore.setActiveTab(browseTab.id)
    const sidebar = mount(ExplorerSidebar)
    await nextTick()
    const forceP2 = schemaStore.loadSchemas('pg-r7-6', 'app_db', true)
    resolveFast2(makeSchemaInfos(['public', 'analytics'], { public: 2200, analytics: 61001 }))
    await forceP2
    await flushPromises()
    expect(schemaStore.objectsMap[schemaStore.objKey('pg-r7-6', 'app_db', 'analytics')]?.tables.map((t) => t.name)).toEqual(['metrics'])
    sidebar.unmount()
  })

  it('P2-7 and P3-1: preserves BrowseTab drafts and commitUnknown on no-op changedSchemaTargets and handles __proto__ schema name safely in Map-based OID tracking', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()

    connStore.connections = [makeConn({ id: 'pg-r7-7', name: 'pg-r7-7', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-r7-7'] = makeConnectResult({
      connectionId: 'pg-r7-7',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)
    vi.spyOn(api, 'browseTable').mockImplementation(async (req) => makeBrowseResponse(req.table))

    const listSchemasSpy = vi.spyOn(api, 'listSchemaInfos').mockResolvedValueOnce([
      { name: 'public', oid: 2200 },
      { name: 'analytics', oid: 30001 },
      { name: '__proto__', oid: 77777 },
    ])
    await schemaStore.loadSchemas('pg-r7-7', 'app_db', true)

    const draftTab = await wsStore.openTableBrowse('pg-r7-7', 'app_db', 'analytics', 'orders')
    gridEdit.addInsertRow(draftTab.id)
    const unkTab = await wsStore.openTableBrowse('pg-r7-7', 'app_db', 'analytics', 'invoices')
    gridEdit.setCommitUnknown(unkTab.id, {
      error: { code: ErrorCode.ErrCommitOutcomeUnknown, message: 'EOF', retrySafe: false },
      planId: 'p-unk',
      connEpoch: connStore.getConnectionEpoch('pg-r7-7'),
      connectionId: 'pg-r7-7',
      connectionName: 'pg-r7-7',
      targetSummary: 'pg-r7-7 · app_db / analytics',
      database: 'app_db',
      schema: 'analytics',
      table: 'invoices',
      tableIdentity: { databaseOid: 16384, schemaOid: 30001, relationOid: 80001 },
      deleteCount: 0,
      updateCount: 1,
      insertCount: 0,
      stepsPreview: [],
      refreshedOnSameTarget: false,
    })
    const protoTab = await wsStore.openTableBrowse('pg-r7-7', 'app_db', '__proto__', 'weird')
    gridEdit.addInsertRow(protoTab.id)

    // 1. P2-7: No-op Schema DDL (same OID 30001) + P3-1: same OID 77777 for '__proto__' -> NOTHING invalidated!
    listSchemasSpy.mockResolvedValueOnce([
      { name: 'public', oid: 2200 },
      { name: 'analytics', oid: 30001 },
      { name: '__proto__', oid: 77777 },
    ])
    await schemaStore.applySchemaChanges('pg-r7-7', {
      changedSchemas: ['app_db'],
      changedSchemaTargets: [{ database: 'app_db', schema: 'analytics' }],
    })
    await flushPromises()
    expect(draftTab.staleConnectionNotice).toBe('')
    expect(gridEdit.hasChanges(draftTab.id)).toBe(true)
    expect(gridEdit.drafts[unkTab.id]?.commitUnknown?.targetInvalidatedReason).toBeUndefined()
    expect(protoTab.staleConnectionNotice).toBe('')
    expect(gridEdit.hasChanges(protoTab.id)).toBe(true)

    // 2. Real OID change for BOTH 'analytics' (30001 -> 30002) and '__proto__' (77777 -> 77778) -> BOTH invalidated!
    listSchemasSpy.mockResolvedValueOnce([
      { name: 'public', oid: 2200 },
      { name: 'analytics', oid: 30002 },
      { name: '__proto__', oid: 77778 },
    ])
    await schemaStore.applySchemaChanges('pg-r7-7', {
      changedSchemas: ['app_db'],
      changedSchemaTargets: [{ database: 'app_db', schema: 'analytics' }],
    })
    await flushPromises()
    expect(draftTab.staleConnectionNotice).toContain('重建')
    expect(gridEdit.drafts[unkTab.id]?.commitUnknown?.targetInvalidatedReason).toContain('重建')
    expect(protoTab.staleConnectionNotice).toContain('重建')
  })

  it('R8 P1-A: blocks executeQuery and disables controls while DB/Schema switch is in flight, sends expectedContextVersion, and aborts high-risk confirm if context changed', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'pg-r8-1', name: 'pg-r8-1', driver: EngineType.EnginePostgres, envColor: 'red' })]
    connStore.activeMap['pg-r8-1'] = makeConnectResult({
      connectionId: 'pg-r8-1',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'db_a',
    })
    schemaStore.databasesMap['pg-r8-1'] = [
      { name: 'db_a', isSystem: false },
      { name: 'db_b', isSystem: false },
    ]
    schemaStore.schemasMap[schemaStore.dbKey('pg-r8-1', 'db_a')] = ['public', 'analytics']
    schemaStore.schemasMap[schemaStore.dbKey('pg-r8-1', 'db_b')] = ['public']
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue(makeSchemaInfos(['public']))
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue(null)
    vi.spyOn(api, 'listHistory').mockResolvedValue([])

    const rawTab = makeQueryTab({
      id: 'q-r8-1',
      connectionId: 'pg-r8-1',
      database: 'db_a',
      schema: 'public',
      schemaKnown: true,
      contextVersion: 5,
      sql: 'DELETE FROM t;',
      sessionEstablished: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
    })
    wsStore.tabs.push(rawTab)
    const tab = wsStore.tabs[wsStore.tabs.length - 1]
    if (tab.kind !== 'query') throw new Error('expected query tab')
    wsStore.activeTabId = tab.id

    const wrapper = mount({
      components: { QueryTabView, ConfirmDialog },
      setup: () => ({ tab }),
      template: '<div><QueryTabView :tab="tab" :active="true" /><ConfirmDialog /></div>',
      global: { stubs: { SqlEditor: true, ResultPanel: true, QueryHistoryDrawer: true } },
    })

    // 1. Start switching DB from db_a -> db_b (hangs in flight): Run/RunAll/DB/Schema disabled & executeQuery blocked!
    let resolveSwitch!: (v: Awaited<ReturnType<typeof api.switchTabDatabase>>) => void
    vi.spyOn(api, 'switchTabDatabase').mockReturnValueOnce(new Promise((r) => (resolveSwitch = r)))
    const execSpy = vi.spyOn(api, 'executeSQL')

    const swP = wsStore.switchQueryDatabase(tab.id, 'db_b')
    await nextTick()
    expect(tab.pendingOp).toBe('switching_db')
    expect(wsStore.isQueryTabReady(tab)).toBe(false)
    expect((wrapper.find('[data-testid="query-run-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    expect((wrapper.find('[data-testid="query-db-select"]').element as HTMLSelectElement).disabled).toBe(true)
    expect((wrapper.find('[data-testid="query-schema-select"]').element as HTMLSelectElement).disabled).toBe(true)

    await wsStore.executeQuery(tab.id, { runMode: 'all', cursorOffset: 0 })
    expect(execSpy).not.toHaveBeenCalled()

    resolveSwitch({
      tabId: tab.id,
      connectionId: 'pg-r8-1',
      currentDb: 'db_b',
      currentDbKnown: true,
      currentSchema: 'public',
      currentSchemaKnown: true,
      contextVersion: 6,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 2,
      serverConnId: '501',
      readOnly: false,
    })
    await swP
    await nextTick()
    expect(tab.pendingOp).toBe('')
    expect(tab.database).toBe('db_b')
    expect(tab.contextVersion).toBe(6)

    // 2. High-risk confirmation: executeQuery sends expectedContextVersion=6; if context changes while ConfirmDialog is open,
    //    confirming MUST abort and NEVER dispatch the 2nd executeSQL!
    execSpy.mockResolvedValueOnce({
      tabId: tab.id,
      execId: 'hr-1',
      currentDb: 'db_b',
      currentDbKnown: true,
      currentSchema: 'public',
      currentSchemaKnown: true,
      contextVersion: 6,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 2,
      statements: [],
      totalMs: 1,
      requiresConfirm: true,
      confirmToken: 'tok-6',
      highRiskStatements: [{ kind: 'delete_no_where', label: '无 WHERE 的 DELETE', sql: 'DELETE FROM t' }],
    })
    const notifySpy = vi.spyOn(uiStore, 'notify')
    const execP = wsStore.executeQuery(tab.id, { runMode: 'all', cursorOffset: 0 })
    await flushPromises()
    expect(execSpy).toHaveBeenCalledTimes(1)
    expect(execSpy.mock.calls[0][0].expectedContextVersion).toBe(6)
    expect(wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').exists()).toBe(true)

    // Simulate context switch occurring while ConfirmDialog is waiting.
    tab.database = 'db_a'
    tab.contextVersion = 7
    await wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').trigger('click')
    await execP
    expect(execSpy).toHaveBeenCalledTimes(1)
    expect(notifySpy.mock.calls.some(([k, title]) => k === 'warning' && title === '目标上下文已变化')).toBe(true)

    wrapper.unmount()
  })

  it('R8 P2-1: freezes tableIdentity BEFORE first Apply dispatch so mutating tab.response mid-flight cannot corrupt commitUnknown identity', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()
    const gridEdit = useGridEditStore()

    connStore.connections = [makeConn({ id: 'pg-r8-2', name: 'pg-r8-2', driver: EngineType.EnginePostgres, envColor: 'green' })]
    connStore.activeMap['pg-r8-2'] = makeConnectResult({
      connectionId: 'pg-r8-2',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })

    const origId = { databaseOid: 16384, schemaOid: 2200, relationOid: 90001 }
    const origResp: BrowseTableResponse = {
      ...makeBrowseResponse('orders'),
      tableIdentity: origId,
    }
    vi.spyOn(api, 'browseTable').mockResolvedValueOnce(origResp)
    vi.spyOn(api, 'getTableDetail').mockResolvedValue({
      database: 'app_db',
      schema: 'public',
      name: 'orders',
      engine: '',
      columns: [
        { name: 'id', dataType: 'int4', columnType: 'integer', nullable: false, isPrimaryKey: true, hasDefault: false, autoIncrement: false, insertable: true, updatable: true, ordinalPos: 1 },
        { name: 'name', dataType: 'text', columnType: 'text', nullable: true, isPrimaryKey: false, hasDefault: false, autoIncrement: false, insertable: true, updatable: true, ordinalPos: 2 },
      ],
      indexes: [{ name: 'orders_pkey', columns: ['id'], unique: true, primary: true }],
      editability: origResp.editability,
    })
    vi.spyOn(api, 'previewGridChanges').mockResolvedValue({
      planId: 'plan-r8-freeze',
      isProduction: false,
      deleteCount: 0,
      updateCount: 1,
      insertCount: 0,
      steps: [{ index: 0, op: 'update', rowKey: 'row-1', sql: 'UPDATE', previewSql: 'UPDATE "public"."orders"', params: [] }],
    })
    let resolveApply!: (r: Awaited<ReturnType<typeof api.applyGridChanges>>) => void
    vi.spyOn(api, 'applyGridChanges').mockReturnValueOnce(new Promise((r) => (resolveApply = r)))

    const tab = await wsStore.openTableBrowse('pg-r8-2', 'app_db', 'public', 'orders')
    gridEdit.setExistingCell(tab.id, 0, 'name', tab.response!.rows![0]![1], {
      mode: CellInputMode.CellInputLiteral,
      text: 'v2',
    })

    const modal = mount(ChangePlanModal, { global: { stubs: { teleport: true } } })
    uiStore.openChangePlanModal(tab.id)
    await flushPromises()
    await modal.find('[data-testid="change-plan-submit-btn"]').trigger('click')
    await nextTick()

    // Mutate tab.response.tableIdentity WHILE Apply is in flight!
    tab.response = { ...origResp, tableIdentity: { databaseOid: 16384, schemaOid: 2200, relationOid: 99999 } }

    resolveApply({
      planId: 'plan-r8-freeze',
      outcome: GridApplyOutcome.GridApplyUnknown,
      appliedCount: 0,
      deleteCount: 0,
      updateCount: 0,
      insertCount: 0,
      error: { code: ErrorCode.ErrCommitOutcomeUnknown, message: 'EOF', retrySafe: false },
    })
    await flushPromises()

    expect(gridEdit.drafts[tab.id]?.commitUnknown?.tableIdentity).toEqual(origId)
    modal.unmount()
  })

  it('R8 P2-2: CleanupConfirmModal SSH retry aborts when a blocking submitting tab appears during SSH wait while already-dispatched RPC still delivers its report', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'pg-r8-3', name: 'pg-r8-3', driver: EngineType.EnginePostgres, envColor: 'green' })]
    connStore.activeMap['pg-r8-3'] = makeConnectResult({
      connectionId: 'pg-r8-3',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    seedPgCatalogScope(schemaStore, 'pg-r8-3', 'app_db', 'public', {
      tables: [{ name: 'items', oid: 5101 }, { name: 'other', oid: 5102 }],
    })
    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResponse('items'))
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)
    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    mockPerTableDropPreview('pg-r8-3')

    const browseTab = await wsStore.openTableBrowse('pg-r8-3', 'app_db', 'public', 'items')
    const dropSpy = vi.spyOn(api, 'dropObjects').mockRejectedValueOnce({
      code: ErrorCode.ErrAuthFailed,
      message: 'SSH 密码验证',
      retrySafe: true,
      sshAuthPrompt: { connectionId: 'pg-r8-3', hostPort: '10.0.0.1:22', username: 'ops', authMethod: 'password' },
    })
    const dropWithSecretSpy = vi.spyOn(api, 'dropObjectsWithSSHSecret')

    const modal = mount({
      components: { CleanupConfirmModal, SSHSecretModal },
      template: '<div><CleanupConfirmModal /><SSHSecretModal /></div>',
    })
    uiStore.openCleanupModal({
      action: CleanupAction.CleanupActionDrop,
      connectionId: 'pg-r8-3',
      database: 'app_db',
      schema: 'public',
      objects: [{ kind: ObjectKind.ObjectTable, name: 'items' }],
    })
    await flushPromises()
    await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
    await flushPromises()
    expect(dropSpy).toHaveBeenCalledTimes(1)
    expect(modal.find('[data-testid="ssh-secret-input"]').exists()).toBe(true)

    // While waiting for SSH password, browseTab enters submitting -> retry MUST abort!
    gridEdit.beginSubmitting(browseTab.id, 'plan-concurrent')
    await modal.find('[data-testid="ssh-secret-input"]').setValue('pw')
    await modal.findComponent(SSHSecretModal).find('form').trigger('submit')
    await flushPromises()

    expect(dropWithSecretSpy).not.toHaveBeenCalled()
    expect(uiStore.cleanupExecuting).toBe(false)
    expect(modal.text()).toContain('正在提交或结果未知的表浏览页')
    gridEdit.finishSubmittingIdle(browseTab.id)
    uiStore.closeCleanupModal()
    modal.unmount()
  })

  it('R8 P2-5: preserves user-edited SQL when slow explicit-schema open fails with ErrSchemaChanged, and awaits closeTab before allowing a 2nd reconnect', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()

    connStore.connections = [makeConn({ id: 'pg-r8-4', name: 'pg-r8-4', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-r8-4'] = makeConnectResult({
      connectionId: 'pg-r8-4',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue(makeSchemaInfos(['public', 'analytics']))
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue(null)
    vi.spyOn(api, 'listHistory').mockResolvedValue([])

    // 1. Slow open: user types SQL while openTabSession is pending -> ErrSchemaChanged MUST keep tab, SQL, and desiredSchema!
    let rejectOpen!: (e: unknown) => void
    const openSpy = vi.spyOn(api, 'openTabSession').mockReturnValueOnce(new Promise((_, rej) => (rejectOpen = rej)))
    const openP = wsStore.openQueryTab('pg-r8-4', 'app_db', 'analytics', '', '', { explicitSchema: true })
    await nextTick()
    const pendingTab = wsStore.tabs.find((t) => t.kind === 'query')!
    if (pendingTab.kind !== 'query') throw new Error('expected query tab')
    pendingTab.sql = 'SELECT * FROM unsaved_draft_query;'

    rejectOpen({ code: ErrorCode.ErrSchemaChanged, message: 'schema analytics missing', retrySafe: false })
    const resTab = await openP
    expect(resTab).not.toBeNull()
    expect(wsStore.tabs.some((t) => t.id === pendingTab.id)).toBe(true)
    expect(pendingTab.sql).toBe('SELECT * FROM unsaved_draft_query;')
    expect(pendingTab.sessionEstablished).toBe(false)
    expect(pendingTab.sessionState).toBe(SessionState.SessionLost)
    expect(pendingTab.schema).toBe('')
    expect(pendingTab.schemaKnown).toBe(false)
    expect(pendingTab.desiredSchema).toBe('analytics')
    expect(wsStore.isQueryTabReady(pendingTab)).toBe(false)

    // 2. Directly click Reconnect from the failed tab WITHOUT mutating tab state:
    //    MUST still request 'analytics' (never falling back to '' / default 'public'),
    //    reject a mismatched 'public' response, await closeTab before allowing a 2nd reconnect,
    //    and keep desiredSchema === 'analytics' until verified!
    openSpy.mockResolvedValueOnce({
      tabId: pendingTab.id,
      connectionId: 'pg-r8-4',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'public',
      currentSchemaKnown: true,
      contextVersion: 2,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 2,
      serverConnId: '601',
      readOnly: false,
    })
    let resolveClose!: () => void
    const closeSpy = vi.spyOn(api, 'closeTab').mockReturnValueOnce(new Promise((r) => (resolveClose = r)))
    openSpy.mockResolvedValueOnce({
      tabId: pendingTab.id,
      connectionId: 'pg-r8-4',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'analytics',
      currentSchemaKnown: true,
      contextVersion: 3,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 3,
      serverConnId: '602',
      readOnly: false,
    })

    const rec1 = wsStore.reconnectQueryTab(pendingTab.id)
    await flushPromises()
    expect(openSpy).toHaveBeenNthCalledWith(2, pendingTab.id, 'pg-r8-4', 'app_db', 'analytics')
    expect(closeSpy).toHaveBeenCalledWith(pendingTab.id)
    expect(pendingTab.pendingOp).toBe('reconnecting')

    // Attempting a 2nd reconnect BEFORE closeTab resolves MUST be blocked (openTabSession NOT called a 3rd time)!
    await wsStore.reconnectQueryTab(pendingTab.id)
    expect(openSpy).toHaveBeenCalledTimes(2)

    resolveClose()
    await rec1
    expect(pendingTab.pendingOp).toBe('')
    expect(pendingTab.sessionEstablished).toBe(false)
    expect(pendingTab.schema).toBe('')
    expect(pendingTab.schemaKnown).toBe(false)
    expect(pendingTab.desiredSchema).toBe('analytics')
    expect(wsStore.isQueryTabReady(pendingTab)).toBe(false)

    // Now 2nd reconnect STILL requests 'analytics' and opens Run ONLY after 'analytics' is verified!
    await wsStore.reconnectQueryTab(pendingTab.id)
    expect(openSpy).toHaveBeenCalledTimes(3)
    expect(openSpy).toHaveBeenNthCalledWith(3, pendingTab.id, 'pg-r8-4', 'app_db', 'analytics')
    expect(pendingTab.sessionEstablished).toBe(true)
    expect(pendingTab.schema).toBe('analytics')
    expect(pendingTab.schemaKnown).toBe(true)
    expect(pendingTab.desiredSchema).toBe('')
    expect(wsStore.isQueryTabReady(pendingTab)).toBe(true)
    expect(pendingTab.sessionEstablished).toBe(true)
  })

  it('R8 Issue 8: protects uncommitted drafts on stale TableBrowseView reload and ChangePlanModal discardAndRefresh (confirm, keep on cancel, keep on failed reload, clear only after success)', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'pg-r8-5', name: 'pg-r8-5', driver: EngineType.EnginePostgres, envColor: 'green' })]
    connStore.activeMap['pg-r8-5'] = makeConnectResult({
      connectionId: 'pg-r8-5',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    const origResp: BrowseTableResponse = {
      ...makeBrowseResponse('orders'),
      tableIdentity: { databaseOid: 16384, schemaOid: 2200, relationOid: 71001 },
    }
    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValueOnce(origResp)
    vi.spyOn(api, 'getTableDetail').mockResolvedValue({
      database: 'app_db',
      schema: 'public',
      name: 'orders',
      engine: '',
      columns: [
        { name: 'id', dataType: 'int4', columnType: 'integer', nullable: false, isPrimaryKey: true, hasDefault: false, autoIncrement: false, insertable: true, updatable: true, ordinalPos: 1 },
        { name: 'name', dataType: 'text', columnType: 'text', nullable: true, isPrimaryKey: false, hasDefault: false, autoIncrement: false, insertable: true, updatable: true, ordinalPos: 2 },
      ],
      indexes: [{ name: 'orders_pkey', columns: ['id'], unique: true, primary: true }],
      editability: origResp.editability,
    })

    const tab = await wsStore.openTableBrowse('pg-r8-5', 'app_db', 'public', 'orders')
    gridEdit.setExistingCell(tab.id, 0, 'name', tab.response!.rows![0]![1], {
      mode: CellInputMode.CellInputLiteral,
      text: 'precious-edit',
    })
    wsStore.markBrowseTabStale(tab.id, '目标表结构已变更，请重新读取表数据')

    const wrapper = mount({
      components: { TableBrowseView, ChangePlanModal, ConfirmDialog },
      setup: () => ({ tab }),
      template: '<div><TableBrowseView :tab="tab" /><ChangePlanModal /><ConfirmDialog /></div>',
    })

    // 1. TableBrowseView stale reload: opens ConfirmDialog with change count; canceling keeps drafts!
    await wrapper.find('[data-testid="browse-stale-reload-btn"]').trigger('click')
    await nextTick()
    expect(wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('修改 1 行')
    await wrapper.find('[data-testid="confirm-dialog-cancel-btn"]').trigger('click')
    await flushPromises()
    expect(gridEdit.hasChanges(tab.id)).toBe(true)

    // 2. Confirming stale reload when browseTable FAILS still keeps drafts!
    browseSpy.mockRejectedValueOnce({ code: ErrorCode.ErrInternal, message: 'network blip', retrySafe: true })
    await wrapper.find('[data-testid="browse-stale-reload-btn"]').trigger('click')
    await nextTick()
    await wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').trigger('click')
    await flushPromises()
    expect(gridEdit.hasChanges(tab.id)).toBe(true)

    // 3. ChangePlanModal discardAndRefresh: confirms first, keeps drafts on cancel AND on failed reload,
    //    and clears drafts + closes modal ONLY when reload succeeds!
    uiStore.openChangePlanModal(tab.id)
    await flushPromises()
    expect(wrapper.find('[data-testid="change-plan-reload-table-btn"]').exists()).toBe(true)

    // 3a. Cancel -> drafts intact, modal stays open!
    await wrapper.find('[data-testid="change-plan-reload-table-btn"]').trigger('click')
    await nextTick()
    expect(wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').exists()).toBe(true)
    await wrapper.find('[data-testid="confirm-dialog-cancel-btn"]').trigger('click')
    await flushPromises()
    expect(gridEdit.hasChanges(tab.id)).toBe(true)
    expect(uiStore.changePlanTabId).toBe(tab.id)

    // 3b. Confirm + reload fails -> drafts STILL intact (NEVER discarded before request)!
    browseSpy.mockRejectedValueOnce({ code: ErrorCode.ErrInternal, message: 'server offline', retrySafe: true })
    await wrapper.find('[data-testid="change-plan-reload-table-btn"]').trigger('click')
    await nextTick()
    await wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').trigger('click')
    await flushPromises()
    expect(gridEdit.hasChanges(tab.id)).toBe(true)
    expect(uiStore.changePlanTabId).toBe(tab.id)

    // 3c. Confirm + reload succeeds -> drafts cleared and modal closed!
    browseSpy.mockResolvedValueOnce(origResp)
    await wrapper.find('[data-testid="change-plan-reload-table-btn"]').trigger('click')
    await nextTick()
    await wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').trigger('click')
    await flushPromises()
    expect(gridEdit.hasChanges(tab.id)).toBe(false)
    expect(uiStore.changePlanTabId).toBeNull()

    wrapper.unmount()
  })

  it('R8 Issue 11 & 12: clears stale completion catalog on PG empty/unknown schema without requesting public, and stops ExplorerSidebar schema wait loop on evictDatabaseCache', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    connStore.connections = [makeConn({ id: 'pg-r8-6', name: 'pg-r8-6', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-r8-6'] = makeConnectResult({
      connectionId: 'pg-r8-6',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-r8-6'] = [{ name: 'app_db', isSystem: false }]
    schemaStore.catalogMap[schemaStore.objKey('pg-r8-6', 'app_db', '')] = {
      database: 'app_db',
      schema: '',
      tables: { ghost_public_tbl: ['id'] },
    }

    const fetchCatSpy = vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue({
      database: 'app_db',
      schema: 'public',
      tables: { real_public_tbl: ['id'] },
    })
    vi.spyOn(api, 'listHistory').mockResolvedValue([])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue(makeSchemaInfos(['public']))

    // 1. Issue 11: Tri-state PG schema (known 'public' -> unknown currentSchemaKnown:false -> confirmed empty '')
    //    must display distinct select values, clear stale completionCatalog, and never fetch public on empty/unknown.
    vi.spyOn(api, 'openTabSession').mockResolvedValueOnce({
      tabId: 'q-tri-schema',
      connectionId: 'pg-r8-6',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'public',
      currentSchemaKnown: true,
      contextVersion: 1,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      serverConnId: '701',
      readOnly: false,
    })
    const qTab = (await wsStore.openQueryTab('pg-r8-6', 'app_db'))!
    await flushPromises()
    expect(qTab.schema).toBe('public')
    expect(qTab.schemaKnown).toBe(true)
    expect(fetchCatSpy).toHaveBeenCalledTimes(1)
    expect(fetchCatSpy).toHaveBeenLastCalledWith('pg-r8-6', 'app_db', 'public')

    const qWrapper = mount(QueryTabView, {
      props: { tab: qTab, active: true },
      global: {
        stubs: {
          SqlEditor: {
            props: ['catalog', 'modelValue', 'dialect', 'theme', 'active'],
            template:
              '<div data-testid="sql-editor-catalog">{{ catalog ? Object.keys(catalog.tables).join(",") : "EMPTY" }}</div>',
          },
          ResultPanel: true,
          QueryHistoryDrawer: true,
        },
      },
    })
    await nextTick()
    expect(qWrapper.find('[data-testid="sql-editor-catalog"]').text()).toBe('real_public_tbl')
    expect((qWrapper.find('[data-testid="query-schema-select"]').element as HTMLSelectElement).value).toBe('public')

    // Transition to unknown schema (currentSchemaKnown: false, e.g. SET LOCAL inside fresh tx before first query)
    qTab.sql = 'BEGIN; SET LOCAL search_path TO analytics;'
    vi.spyOn(api, 'executeSQL').mockResolvedValueOnce({
      tabId: qTab.id,
      execId: 'e-unk',
      totalMs: 2,
      sessionState: SessionState.SessionAliveInTx,
      sessionEpoch: 1,
      contextVersion: 2,
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: '',
      currentSchemaKnown: false,
      statements: [{ index: 0, sql: 'BEGIN', startLine: 1, isResultSet: false, affectedRows: 0, durationMs: 1 }],
    })
    await wsStore.executeQuery(qTab.id, { runMode: 'all', cursorOffset: 0 })
    await flushPromises()
    expect(qTab.schemaKnown).toBe(false)
    expect(qTab.schema).toBe('')
    expect((qWrapper.find('[data-testid="query-schema-select"]').element as HTMLSelectElement).value).toBe(
      '__hesper_unknown_schema__',
    )
    expect(qWrapper.find('[data-testid="sql-editor-catalog"]').text()).toBe('EMPTY')
    expect(fetchCatSpy).toHaveBeenCalledTimes(1)

    // Transition to confirmed empty schema (currentSchemaKnown: true, currentSchema: '')
    qTab.sql = 'SELECT 1'
    vi.spyOn(api, 'executeSQL').mockResolvedValueOnce({
      tabId: qTab.id,
      execId: 'e-empty',
      totalMs: 2,
      sessionState: SessionState.SessionAliveInTx,
      sessionEpoch: 1,
      contextVersion: 3,
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: '',
      currentSchemaKnown: true,
      statements: [{ index: 0, sql: 'SELECT 1', startLine: 1, isResultSet: true, affectedRows: 0, durationMs: 1 }],
    })
    await wsStore.executeQuery(qTab.id, { runMode: 'all', cursorOffset: 0 })
    await flushPromises()
    expect(qTab.schemaKnown).toBe(true)
    expect(qTab.schema).toBe('')
    expect((qWrapper.find('[data-testid="query-schema-select"]').element as HTMLSelectElement).value).toBe('')
    expect(qWrapper.find('[data-testid="sql-editor-catalog"]').text()).toBe('EMPTY')
    expect(fetchCatSpy).toHaveBeenCalledTimes(1)
    qWrapper.unmount()

    // 2. Issue 12: ExplorerSidebar wait loop exits immediately on evictDatabaseCache with 0 extra listSchemaInfos calls!
    const dHung = new Promise<ReturnType<typeof makeSchemaInfos>>(() => {})
    const listSchemasSpy = vi.spyOn(api, 'listSchemaInfos').mockReturnValueOnce(dHung)
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)
    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResponse('orders'))
    delete schemaStore.schemasMap[schemaStore.dbKey('pg-r8-6', 'app_db')]

    const browseTab = await wsStore.openTableBrowse('pg-r8-6', 'app_db', 'analytics', 'orders')
    wsStore.setActiveTab(browseTab.id)
    const sidebar = mount(ExplorerSidebar)
    await nextTick()
    expect(listSchemasSpy).toHaveBeenCalledTimes(1)

    // Evict app_db cache (e.g. DROP DATABASE) -> wakes waiter, loop MUST exit with 0 extra listSchemaInfos calls!
    schemaStore.evictDatabaseCache('pg-r8-6', 'app_db')
    await flushPromises()
    expect(listSchemasSpy).toHaveBeenCalledTimes(1)
    sidebar.unmount()
  })

  it('R9 P1-1 & Conflict Draft Reload: handles real Go JSON payload with currentSchema omitted and currentSchemaKnown:false across FailedTx ROLLBACK and COMMIT AND CHAIN, and protects drafts on TableBrowseView conflict discardAndRefresh', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'pg-r9-1', name: 'pg-r9-1', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-r9-1'] = makeConnectResult({
      connectionId: 'pg-r9-1',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-r9-1'] = [{ name: 'app_db', isSystem: false }]
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue(makeSchemaInfos(['public']))
    vi.spyOn(api, 'listHistory').mockResolvedValue([])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue({
      database: 'app_db',
      schema: 'public',
      tables: { real_public_tbl: ['id'] },
    })
    vi.spyOn(api, 'openTabSession').mockResolvedValueOnce(
      JSON.parse(
        JSON.stringify({
          tabId: 'q-r9-json',
          connectionId: 'pg-r9-1',
          currentDb: 'app_db',
          currentDbKnown: true,
          currentSchema: 'public',
          currentSchemaKnown: true,
          contextVersion: 10,
          sessionState: SessionState.SessionAliveIdle,
          sessionEpoch: 1,
          serverConnId: '901',
          readOnly: false,
        }),
      ),
    )

    const qTab = (await wsStore.openQueryTab('pg-r9-1', 'app_db', 'public'))!
    await flushPromises()

    const qWrapper = mount(QueryTabView, {
      props: { tab: qTab, active: true },
      global: {
        stubs: {
          SqlEditor: {
            props: ['catalog', 'modelValue', 'dialect', 'theme', 'active'],
            template:
              '<div data-testid="sql-editor-catalog">{{ catalog ? Object.keys(catalog.tables).join(",") : "EMPTY" }}</div>',
          },
          ResultPanel: true,
          QueryHistoryDrawer: true,
        },
      },
    })
    await nextTick()
    expect(qWrapper.find('[data-testid="sql-editor-catalog"]').text()).toBe('real_public_tbl')

    // 1. Simulate REAL Go JSON payload where currentSchema is omitted (omitempty) and currentSchemaKnown:false IS present!
    const execSpy = vi.spyOn(api, 'executeSQL')
    const realFailedTxJSON = `{"tabId":"${qTab.id}","execId":"e-fail","currentDb":"app_db","currentSchemaKnown":false,"contextVersion":11,"sessionState":"alive_failed_tx","sessionEpoch":2,"statements":[{"index":0,"sql":"SELECT * FROM missing","startLine":1,"isResultSet":false,"affectedRows":0,"durationMs":1,"error":{"code":"ERR_QUERY_SYNTAX","message":"relation missing does not exist","retrySafe":false}}],"totalMs":1}`
    execSpy.mockResolvedValueOnce(JSON.parse(realFailedTxJSON))

    qTab.sql = 'SELECT * FROM missing;'
    await wsStore.executeQuery(qTab.id, { runMode: 'all', cursorOffset: 0 })
    await flushPromises()
    expect(qTab.schemaKnown).toBe(false)
    expect(qTab.schema).toBe('')
    expect((qWrapper.find('[data-testid="query-schema-select"]').element as HTMLSelectElement).value).toBe(
      '__hesper_unknown_schema__',
    )
    expect(qWrapper.find('[data-testid="sql-editor-catalog"]').text()).toBe('EMPTY')

    // Subsequent ROLLBACK MUST send schema:'' (never stale 'public') and succeed!
    const realRollbackJSON = `{"tabId":"${qTab.id}","execId":"e-rb","currentDb":"app_db","currentSchema":"public","currentSchemaKnown":true,"contextVersion":12,"sessionState":"alive_idle","sessionEpoch":3,"statements":[{"index":0,"sql":"ROLLBACK","startLine":1,"isResultSet":false,"affectedRows":0,"durationMs":1}],"executedAll":true,"totalMs":1}`
    execSpy.mockResolvedValueOnce(JSON.parse(realRollbackJSON))
    qTab.sql = 'ROLLBACK;'
    await wsStore.executeQuery(qTab.id, { runMode: 'all', cursorOffset: 0 })
    await flushPromises()
    expect(execSpy).toHaveBeenLastCalledWith(
      expect.objectContaining({
        schema: '',
        expectedContextVersion: 11,
        sql: 'ROLLBACK;',
      }),
    )
    expect(qTab.schemaKnown).toBe(true)
    expect(qTab.schema).toBe('public')

    // COMMIT AND CHAIN real Go JSON payload (currentSchema omitted, currentSchemaKnown:false)
    const realChainJSON = `{"tabId":"${qTab.id}","execId":"e-chain","currentDb":"app_db","currentSchemaKnown":false,"contextVersion":13,"sessionState":"alive_in_tx","sessionEpoch":4,"statements":[{"index":0,"sql":"COMMIT AND CHAIN","startLine":1,"isResultSet":false,"affectedRows":0,"durationMs":1}],"executedAll":true,"totalMs":1}`
    execSpy.mockResolvedValueOnce(JSON.parse(realChainJSON))
    qTab.sql = 'COMMIT AND CHAIN;'
    await wsStore.executeQuery(qTab.id, { runMode: 'all', cursorOffset: 0 })
    await flushPromises()
    expect(qTab.schemaKnown).toBe(false)
    expect(qTab.schema).toBe('')
    expect(qWrapper.find('[data-testid="sql-editor-catalog"]').text()).toBe('EMPTY')

    const realAfterChainJSON = `{"tabId":"${qTab.id}","execId":"e-after","currentDb":"app_db","currentSchema":"public","currentSchemaKnown":true,"contextVersion":14,"sessionState":"alive_in_tx","sessionEpoch":4,"statements":[{"index":0,"sql":"SELECT 1","startLine":1,"isResultSet":true,"affectedRows":0,"durationMs":1}],"executedAll":true,"totalMs":1}`
    execSpy.mockResolvedValueOnce(JSON.parse(realAfterChainJSON))
    qTab.sql = 'SELECT 1;'
    await wsStore.executeQuery(qTab.id, { runMode: 'all', cursorOffset: 0 })
    await flushPromises()
    expect(execSpy).toHaveBeenLastCalledWith(
      expect.objectContaining({
        schema: '',
        expectedContextVersion: 13,
        sql: 'SELECT 1;',
      }),
    )
    expect(qTab.schemaKnown).toBe(true)
    expect(qTab.schema).toBe('public')
    qWrapper.unmount()

    // 2. TableBrowseView conflict banner "放弃草稿并刷新" MUST confirm, preserve drafts on cancel or failed reload, and clear only on success!
    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValueOnce(makeBrowseResponse('orders'))
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(null)
    const bTab = await wsStore.openTableBrowse('pg-r9-1', 'app_db', 'public', 'orders')
    gridEdit.setExistingCell(bTab.id, 0, 'name', bTab.response!.rows![0]![1], {
      mode: CellInputMode.CellInputLiteral,
      text: 'edited-conflict',
    })
    gridEdit.setConflict(bTab.id, 'row-1', 'row changed concurrently')
    expect(gridEdit.hasChanges(bTab.id)).toBe(true)

    const bWrapper = mount(TableBrowseView, {
      props: { tab: bTab },
      global: { stubs: { DataGrid: true, PaginationBar: true, SessionBanner: true, ValueInspectorDrawer: true } },
    })
    await nextTick()
    const conflictBtn = bWrapper.find('[data-testid="browse-conflict-banner"] button:last-of-type')
    expect(conflictBtn.exists()).toBe(true)

    // Cancel confirm -> drafts & conflict preserved, browseTable NOT called again
    const reqConfirmSpy = vi.spyOn(uiStore, 'requestConfirm').mockResolvedValueOnce(false)
    await conflictBtn.trigger('click')
    await flushPromises()
    expect(reqConfirmSpy).toHaveBeenCalledTimes(1)
    expect(browseSpy).toHaveBeenCalledTimes(1)
    expect(gridEdit.hasChanges(bTab.id)).toBe(true)
    expect(gridEdit.drafts[bTab.id]?.conflictRowKey).toBe('row-1')

    // Confirm + failed reload -> drafts STILL preserved so user can still inspect them!
    reqConfirmSpy.mockResolvedValueOnce(true)
    browseSpy.mockRejectedValueOnce(new Error('network blip'))
    await conflictBtn.trigger('click')
    await flushPromises()
    expect(browseSpy).toHaveBeenCalledTimes(2)
    expect(gridEdit.hasChanges(bTab.id)).toBe(true)

    // Confirm + successful reload -> drafts cleared cleanly!
    reqConfirmSpy.mockResolvedValueOnce(true)
    browseSpy.mockResolvedValueOnce(makeBrowseResponse('orders'))
    await conflictBtn.trigger('click')
    await flushPromises()
    expect(browseSpy).toHaveBeenCalledTimes(3)
    expect(gridEdit.hasChanges(bTab.id)).toBe(false)
    bWrapper.unmount()
  })

  it('R10 P2-1: refreshes all loaded PG schemas (including analytics) when unknown-schema transactional DDL reports empty schema scope without requesting empty schema', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()

    connStore.connections = [makeConn({ id: 'pg-r10-1', name: 'pg-r10-1', driver: EngineType.EnginePostgres })]
    connStore.activeMap['pg-r10-1'] = makeConnectResult({
      connectionId: 'pg-r10-1',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-r10-1'] = [{ name: 'app_db', isSystem: false }]
    schemaStore.schemasMap[schemaStore.dbKey('pg-r10-1', 'app_db')] = ['public', 'analytics']
    schemaStore.objectsMap[schemaStore.objKey('pg-r10-1', 'app_db', 'public')] = {
      tables: [{ database: 'app_db', schema: 'public', name: 'pub_tbl', estimatedRows: 1 }],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }
    schemaStore.objectsMap[schemaStore.objKey('pg-r10-1', 'app_db', 'analytics')] = {
      tables: [{ database: 'app_db', schema: 'analytics', name: 'old_ana_tbl', estimatedRows: 1 }],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }

    const listTablesSpy = vi.spyOn(api, 'listTables').mockImplementation(async (_connId, _db, schema) => {
      if (schema === 'analytics') {
        return [
          { database: 'app_db', schema: 'analytics', name: 'old_ana_tbl', estimatedRows: 1 },
          { database: 'app_db', schema: 'analytics', name: 'v10_ana_tbl', estimatedRows: 0 },
        ]
      }
      if (schema === 'public') {
        return [{ database: 'app_db', schema: 'public', name: 'pub_tbl', estimatedRows: 1 }]
      }
      throw new Error(`unexpected empty/unknown schema listTables call: ${schema}`)
    })
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])

    // Backend reports ChangedObjects with schema:"" (unknown schema from BEGIN; SET LOCAL search_path TO analytics; CREATE TABLE v10_ana_tbl; COMMIT;)
    await schemaStore.applySchemaChanges('pg-r10-1', {
      changedObjects: [{ database: 'app_db', schema: '' }],
    })
    await flushPromises()

    expect(listTablesSpy).toHaveBeenCalledWith('pg-r10-1', 'app_db', 'analytics')
    expect(listTablesSpy).not.toHaveBeenCalledWith('pg-r10-1', 'app_db', '')
    const anaTables = (schemaStore.objectsMap[schemaStore.objKey('pg-r10-1', 'app_db', 'analytics')]?.tables ?? []).map(
      (t) => t.name,
    )
    expect(anaTables).toContain('v10_ana_tbl')
  })

  it('R11 P2: high-risk production confirm syncs backend-advanced contextVersion before dialog so first confirm succeeds, and shows ERR_PLAN_INVALIDATED without re-prompting when path changes during dialog', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    connStore.connections = [
      makeConn({ id: 'pg-r11-prod', name: 'PG Prod R11', driver: EngineType.EnginePostgres, envColor: 'red' }),
    ]
    connStore.activeMap['pg-r11-prod'] = makeConnectResult({
      connectionId: 'pg-r11-prod',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-r11-prod'] = [{ name: 'app_db', isSystem: false }]
    schemaStore.schemasMap[schemaStore.dbKey('pg-r11-prod', 'app_db')] = ['common', 's_a', 's_b']

    const rawTab = makeQueryTab({
      id: 'q-r11-hr',
      connectionId: 'pg-r11-prod',
      database: 'app_db',
      schema: 'common',
      schemaKnown: true,
      contextVersion: 10,
      sql: 'DELETE FROM target_tbl;',
      sessionEstablished: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
    })
    wsStore.tabs.push(rawTab)
    const tab = wsStore.tabs[wsStore.tabs.length - 1]
    if (tab.kind !== 'query') throw new Error('expected query tab')
    wsStore.activeTabId = tab.id

    const notifySpy = vi.spyOn(uiStore, 'notify')
    const execSpy = vi.spyOn(api, 'executeSQL')

    // Case 1: Search path changed BEFORE token issue -> backend live check advances contextVersion 10 -> 11
    //         and returns confirmToken bound to version 11. Frontend MUST sync tab.contextVersion to 11
    //         before opening dialog so the user's very first confirm succeeds (NOT falsely canceled!).
    execSpy
      .mockResolvedValueOnce({
        tabId: tab.id,
        execId: 'e1',
        currentDb: 'app_db',
        currentDbKnown: true,
        currentSchema: 'common',
        currentSchemaKnown: true,
        contextVersion: 11,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 1,
        statements: [],
        totalMs: 1,
        requiresConfirm: true,
        confirmToken: 'tok-v11',
        highRiskStatements: [{ kind: 'delete_no_where', label: '无 WHERE 条件 DELETE', sql: 'DELETE FROM target_tbl' }],
      })
      .mockResolvedValueOnce({
        tabId: tab.id,
        execId: 'e1-confirmed',
        currentDb: 'app_db',
        currentDbKnown: true,
        currentSchema: 'common',
        currentSchemaKnown: true,
        contextVersion: 11,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 1,
        statements: [{ index: 0, sql: 'DELETE FROM target_tbl', startLine: 1, isResultSet: false, affectedRows: 1, durationMs: 2 }],
        executedAll: true,
        totalMs: 2,
      })

    const run1 = wsStore.executeQuery(tab.id, { runMode: 'all', cursorOffset: 0 })
    await flushPromises()
    expect(uiStore.confirmDialog).not.toBeNull()
    expect(tab.contextVersion).toBe(11)

    uiStore.resolveConfirm(true)
    await run1
    expect(execSpy).toHaveBeenCalledTimes(2)
    expect(execSpy).toHaveBeenNthCalledWith(
      2,
      expect.objectContaining({
        database: 'app_db',
        schema: 'common',
        expectedContextVersion: 11,
        confirmToken: 'tok-v11',
      }),
    )
    expect(notifySpy).not.toHaveBeenCalledWith('warning', '目标上下文已变化', expect.anything())
    expect(tab.statements).toHaveLength(1)
    expect(tab.statements[0].affectedRows).toBe(1)

    // Case 2: Search path changes AFTER token issue while confirm dialog is open ->
    //         backend rejects old token with ERR_PLAN_INVALIDATED (no requiresConfirm / no new token)
    //         and advances contextVersion 11 -> 12. Frontend MUST surface the error visibly, update
    //         tab.contextVersion to 12, NOT execute SQL, and NOT pop up a second confirm dialog until re-run!
    execSpy
      .mockResolvedValueOnce({
        tabId: tab.id,
        execId: 'e2',
        currentDb: 'app_db',
        currentDbKnown: true,
        currentSchema: 'common',
        currentSchemaKnown: true,
        contextVersion: 11,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 1,
        statements: [],
        totalMs: 1,
        requiresConfirm: true,
        confirmToken: 'tok-v11-stale',
        highRiskStatements: [{ kind: 'delete_no_where', label: '无 WHERE 条件 DELETE', sql: 'DELETE FROM target_tbl' }],
      })
      .mockResolvedValueOnce({
        tabId: tab.id,
        execId: 'e2-stale-reject',
        currentDb: 'app_db',
        currentDbKnown: true,
        currentSchema: 'common',
        currentSchemaKnown: true,
        contextVersion: 12,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 1,
        statements: [],
        totalMs: 1,
        error: {
          code: ErrorCode.ErrPlanInvalidated,
          message: '确认期间当前会话的 Schema、有效 search_path 或待执行语句已变化，原确认已失效，未执行 SQL',
          retrySafe: false,
        },
      })

    const run2 = wsStore.executeQuery(tab.id, { runMode: 'all', cursorOffset: 0 })
    await flushPromises()
    expect(uiStore.confirmDialog).not.toBeNull()
    uiStore.resolveConfirm(true)
    await run2

    expect(uiStore.confirmDialog).toBeNull()
    expect(tab.contextVersion).toBe(12)
    expect(tab.bannerError?.code).toBe(ErrorCode.ErrPlanInvalidated)
    expect(tab.statements).toHaveLength(0)

    // User explicitly re-runs -> uses updated contextVersion 12 to obtain a fresh confirmToken and executes cleanly!
    execSpy
      .mockResolvedValueOnce({
        tabId: tab.id,
        execId: 'e3',
        currentDb: 'app_db',
        currentDbKnown: true,
        currentSchema: 'common',
        currentSchemaKnown: true,
        contextVersion: 12,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 1,
        statements: [],
        totalMs: 1,
        requiresConfirm: true,
        confirmToken: 'tok-v12',
        highRiskStatements: [{ kind: 'delete_no_where', label: '无 WHERE 条件 DELETE', sql: 'DELETE FROM target_tbl' }],
      })
      .mockResolvedValueOnce({
        tabId: tab.id,
        execId: 'e3-confirmed',
        currentDb: 'app_db',
        currentDbKnown: true,
        currentSchema: 'common',
        currentSchemaKnown: true,
        contextVersion: 12,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 1,
        statements: [{ index: 0, sql: 'DELETE FROM target_tbl', startLine: 1, isResultSet: false, affectedRows: 1, durationMs: 2 }],
        executedAll: true,
        totalMs: 2,
      })

    const run3 = wsStore.executeQuery(tab.id, { runMode: 'all', cursorOffset: 0 })
    await flushPromises()
    expect(execSpy).toHaveBeenNthCalledWith(
      5,
      expect.objectContaining({ expectedContextVersion: 12 }),
    )
    expect(uiStore.confirmDialog).not.toBeNull()
    uiStore.resolveConfirm(true)
    await run3
    expect(execSpy).toHaveBeenNthCalledWith(
      6,
      expect.objectContaining({ expectedContextVersion: 12, confirmToken: 'tok-v12' }),
    )
    expect(tab.bannerError).toBeNull()
    expect(tab.statements).toHaveLength(1)

    // Case 2b (defensive): Even if a response somehow carries BOTH error=ERR_PLAN_INVALIDATED and requiresConfirm=true,
    //                      error MUST win: surface bannerError, sync epoch-verified contextVersion, and NEVER pop ConfirmDialog!
    execSpy.mockResolvedValueOnce({
      tabId: tab.id,
      execId: 'e4-both',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'common',
      currentSchemaKnown: true,
      contextVersion: 13,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      statements: [],
      totalMs: 1,
      requiresConfirm: true,
      confirmToken: 'tok-should-ignore',
      highRiskStatements: [{ kind: 'delete_no_where', label: '无 WHERE 条件 DELETE', sql: 'DELETE FROM target_tbl' }],
      error: {
        code: ErrorCode.ErrPlanInvalidated,
        message: '上下文已变化，未执行 SQL',
        retrySafe: false,
      },
    })
    await wsStore.executeQuery(tab.id, { runMode: 'all', cursorOffset: 0 })
    expect(uiStore.confirmDialog).toBeNull()
    expect(tab.bannerError?.code).toBe(ErrorCode.ErrPlanInvalidated)
    expect(tab.contextVersion).toBe(13)
    expect(tab.statements).toHaveLength(0)

    // Case 2c (epoch guard): A stale-epoch requiresConfirm response (epoch 1 when tab has moved to epoch 2)
    //                        MUST NOT mutate tab.contextVersion or open ConfirmDialog.
    tab.sessionEpoch = 2
    tab.bannerError = null
    execSpy.mockResolvedValueOnce({
      tabId: tab.id,
      execId: 'e5-stale-epoch',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 's_b',
      currentSchemaKnown: true,
      contextVersion: 99,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      statements: [],
      totalMs: 1,
      requiresConfirm: true,
      confirmToken: 'tok-stale-epoch',
      highRiskStatements: [{ kind: 'delete_no_where', label: '无 WHERE 条件 DELETE', sql: 'DELETE FROM target_tbl' }],
    })
    await wsStore.executeQuery(tab.id, { runMode: 'all', cursorOffset: 0 })
    expect(uiStore.confirmDialog).toBeNull()
    expect(tab.contextVersion).toBe(13)
    expect(tab.schema).toBe('common')
  })

  it('R12 P2: ConfirmDialog displays database, current schema, ordered effective search_path, and explicit context-changed warning when secondary search_path entry changes before confirm', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    connStore.connections = [
      makeConn({ id: 'pg-r12-prod', name: 'PG Prod R12', driver: EngineType.EnginePostgres, envColor: 'red' }),
    ]
    connStore.activeMap['pg-r12-prod'] = makeConnectResult({
      connectionId: 'pg-r12-prod',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['pg-r12-prod'] = [{ name: 'app_db', isSystem: false }]
    schemaStore.schemasMap[schemaStore.dbKey('pg-r12-prod', 'app_db')] = ['common', 'a', 'b']

    const rawTab = makeQueryTab({
      id: 'q-r12-hr',
      connectionId: 'pg-r12-prod',
      database: 'app_db',
      schema: 'common',
      schemaKnown: true,
      contextVersion: 10,
      sql: 'DELETE FROM target_tbl;',
      sessionEstablished: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
    })
    wsStore.tabs.push(rawTab)
    const tab = wsStore.tabs[wsStore.tabs.length - 1]
    if (tab.kind !== 'query') throw new Error('expected query tab')
    wsStore.activeTabId = tab.id

    const wrapper = mount(ConfirmDialog, { attachTo: document.body })
    vi.spyOn(schemaStore, 'loadCompletionCatalog').mockResolvedValue(null)
    vi.spyOn(schemaStore, 'loadSchemas').mockResolvedValue([])
    const execSpy = vi.spyOn(api, 'executeSQL')

    try {
      // 1. Secondary schema 'a' revoked by another connection before confirm: current_schema() stays 'common',
      //    while effectiveSearchPath changes from ['pg_catalog', 'common', 'a', 'b'] -> ['pg_catalog', 'common', 'b']
      //    and contextVersion advances 10 -> 11. ConfirmDialog MUST clearly display DB, schema, ordered new path,
      //    previous path, and an explicit context-changed warning BEFORE the user confirms!
      execSpy.mockResolvedValueOnce({
        tabId: tab.id,
        execId: 'r12-e1',
        currentDb: 'app_db',
        currentDbKnown: true,
        currentSchema: 'common',
        currentSchemaKnown: true,
        effectiveSearchPath: ['pg_catalog', 'common', 'b'],
        previousSearchPath: ['pg_catalog', 'common', 'a', 'b'],
        confirmContextChanged: true,
        contextVersion: 11,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 1,
        statements: [],
        totalMs: 1,
        requiresConfirm: true,
        confirmToken: 'tok-r12-v11',
        highRiskStatements: [{ kind: 'delete_no_where', label: '无 WHERE 条件 DELETE', sql: 'DELETE FROM target_tbl' }],
      })

      const run1 = wsStore.executeQuery(tab.id, { runMode: 'all', cursorOffset: 0 })
      await flushPromises()
      await nextTick()

      const notice = wrapper.find('[data-testid="confirm-context-changed-notice"]')
      expect(notice.exists()).toBe(true)
      expect(notice.text()).toContain('执行上下文已变化')
      expect(wrapper.find('[data-testid="confirm-context-db"]').text()).toBe('app_db')
      expect(wrapper.find('[data-testid="confirm-context-schema"]').text()).toBe('common')
      expect(
        wrapper.findAll('[data-testid="confirm-context-search-path-item"]').map((n) => n.text()),
      ).toEqual(['pg_catalog', 'common', 'b'])
      expect(
        wrapper.findAll('[data-testid="confirm-context-prev-search-path-item"]').map((n) => n.text()),
      ).toEqual(['pg_catalog', 'common', 'a', 'b'])
      expect(tab.contextVersion).toBe(11)

      // User sees 'a' is missing and cancels -> SQL MUST NOT execute.
      await wrapper.find('[data-testid="confirm-dialog-cancel-btn"]').trigger('click')
      await run1
      expect(execSpy).toHaveBeenCalledTimes(1)
      expect(tab.statements).toHaveLength(0)

      // 2. Stable re-run at version 11 (unchanged path): ConfirmDialog STILL displays DB, schema, and ordered
      //    effectiveSearchPath, without showing a stale context-changed warning; confirming executes cleanly.
      execSpy
        .mockResolvedValueOnce({
          tabId: tab.id,
          execId: 'r12-e2',
          currentDb: 'app_db',
          currentDbKnown: true,
          currentSchema: 'common',
          currentSchemaKnown: true,
          effectiveSearchPath: ['pg_catalog', 'common', 'b'],
          confirmContextChanged: false,
          contextVersion: 11,
          sessionState: SessionState.SessionAliveIdle,
          sessionEpoch: 1,
          statements: [],
          totalMs: 1,
          requiresConfirm: true,
          confirmToken: 'tok-r12-v11-2',
          highRiskStatements: [{ kind: 'delete_no_where', label: '无 WHERE 条件 DELETE', sql: 'DELETE FROM target_tbl' }],
        })
        .mockResolvedValueOnce({
          tabId: tab.id,
          execId: 'r12-e2-exec',
          currentDb: 'app_db',
          currentDbKnown: true,
          currentSchema: 'common',
          currentSchemaKnown: true,
          contextVersion: 11,
          sessionState: SessionState.SessionAliveIdle,
          sessionEpoch: 1,
          statements: [{ index: 0, sql: 'DELETE FROM target_tbl', startLine: 1, isResultSet: false, affectedRows: 1, durationMs: 2 }],
          executedAll: true,
          totalMs: 2,
        })

      const run2 = wsStore.executeQuery(tab.id, { runMode: 'all', cursorOffset: 0 })
      await flushPromises()
      await nextTick()

      expect(wrapper.find('[data-testid="confirm-context-changed-notice"]').exists()).toBe(false)
      expect(wrapper.find('[data-testid="confirm-context-prev-search-path"]').exists()).toBe(false)
      expect(wrapper.find('[data-testid="confirm-context-db"]').text()).toBe('app_db')
      expect(wrapper.find('[data-testid="confirm-context-schema"]').text()).toBe('common')
      expect(
        wrapper.findAll('[data-testid="confirm-context-search-path-item"]').map((n) => n.text()),
      ).toEqual(['pg_catalog', 'common', 'b'])

      await wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').trigger('click')
      await run2
      expect(execSpy).toHaveBeenCalledTimes(3)
      expect(execSpy).toHaveBeenNthCalledWith(
        3,
        expect.objectContaining({ expectedContextVersion: 11, confirmToken: 'tok-r12-v11-2' }),
      )
      expect(tab.statements).toHaveLength(1)

      // 3. Even if backend only bumps contextVersion (11 -> 12) when pg_temp_3 enters front of search_path,
      //    frontend still flags contextChanged and displays pg_temp_3 first in lookup order.
      execSpy.mockResolvedValueOnce({
        tabId: tab.id,
        execId: 'r12-e3',
        currentDb: 'app_db',
        currentDbKnown: true,
        currentSchema: 'common',
        currentSchemaKnown: true,
        effectiveSearchPath: ['pg_temp_3', 'pg_catalog', 'common', 'b'],
        contextVersion: 12,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 1,
        statements: [],
        totalMs: 1,
        requiresConfirm: true,
        confirmToken: 'tok-r12-v12',
        highRiskStatements: [{ kind: 'delete_no_where', label: '无 WHERE 条件 DELETE', sql: 'DELETE FROM target_tbl' }],
      })

      const run3 = wsStore.executeQuery(tab.id, { runMode: 'all', cursorOffset: 0 })
      await flushPromises()
      await nextTick()

      expect(wrapper.find('[data-testid="confirm-context-changed-notice"]').exists()).toBe(true)
      expect(
        wrapper.findAll('[data-testid="confirm-context-search-path-item"]').map((n) => n.text()),
      ).toEqual(['pg_temp_3', 'pg_catalog', 'common', 'b'])

      await wrapper.find('[data-testid="confirm-dialog-cancel-btn"]').trigger('click')
      await run3
    } finally {
      wrapper.unmount()
    }
  })

  it('R13 P1/P2/P3: ConfirmDialog shows start-of-batch DB/Schema and collapsible full ordered batch preview (USE / SET search_path), keeps single-statement preview for runMode=current, and preserves consecutive spaces via whitespace-break-spaces', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    connStore.connections = [
      makeConn({ id: 'mysql-r13-prod', name: 'MariaDB Prod R13', driver: EngineType.EngineMariaDB, envColor: 'red' }),
      makeConn({ id: 'pg-r13-prod', name: 'PG Prod R13', driver: EngineType.EnginePostgres, envColor: 'red' }),
    ]
    connStore.activeMap['mysql-r13-prod'] = makeConnectResult({
      connectionId: 'mysql-r13-prod',
      detectedType: EngineType.EngineMariaDB,
      currentDb: 'ops east',
      capabilities: {
        hasDatabases: true,
        hasSchemas: false,
        switchDbReconnects: false,
        supportsCancel: true,
        supportsViews: true,
        supportsMatViews: false,
        supportsRoutines: true,
        supportsTriggers: true,
        supportsSequences: true,
        supportsSavepoint: true,
        supportsExplain: true,
        ddlTransactional: false,
        supportsSingleStmtAlterAll: false,
      },
    })
    connStore.activeMap['pg-r13-prod'] = makeConnectResult({
      connectionId: 'pg-r13-prod',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
    })
    schemaStore.databasesMap['mysql-r13-prod'] = [
      { name: 'ops east', isSystem: false },
      { name: 'ops  east', isSystem: false },
    ]
    schemaStore.databasesMap['pg-r13-prod'] = [{ name: 'app_db', isSystem: false }]
    schemaStore.schemasMap[schemaStore.dbKey('pg-r13-prod', 'app_db')] = ['ops east', 'ops  east']

    wsStore.tabs.push(
      makeQueryTab({
        id: 'q-r13-mysql',
        connectionId: 'mysql-r13-prod',
        database: 'ops east',
        schema: '',
        schemaKnown: true,
        contextVersion: 5,
        sql: 'USE `ops  east`;\nUPDATE items SET v = 2;',
        sessionEstablished: true,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 1,
      }),
      makeQueryTab({
        id: 'q-r13-pg',
        connectionId: 'pg-r13-prod',
        database: 'app_db',
        schema: 'ops east',
        schemaKnown: true,
        contextVersion: 8,
        sql: 'SET search_path TO "ops  east";\nDELETE FROM target_tbl;',
        sessionEstablished: true,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 1,
      }),
    )
    const mysqlTab = wsStore.tabs[wsStore.tabs.length - 2]
    const pgTab = wsStore.tabs[wsStore.tabs.length - 1]
    if (mysqlTab.kind !== 'query' || pgTab.kind !== 'query') throw new Error('expected query tabs')

    const wrapper = mount(ConfirmDialog, { attachTo: document.body })
    vi.spyOn(schemaStore, 'loadCompletionCatalog').mockResolvedValue(null)
    vi.spyOn(schemaStore, 'loadSchemas').mockResolvedValue([])
    const execSpy = vi.spyOn(api, 'executeSQL')

    try {
      // 1. MySQL/MariaDB multi-statement batch: USE `ops  east`; UPDATE items SET v = 2;
      //    Must label "批次开始时的数据库", show exact spaced DB with whitespace-break-spaces,
      //    and display BOTH statements in exact order with UPDATE highlighted as high-risk!
      execSpy.mockResolvedValueOnce({
        tabId: mysqlTab.id,
        execId: 'r13-m1',
        currentDb: 'ops east',
        currentDbKnown: true,
        currentSchemaKnown: true,
        contextVersion: 5,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 1,
        statements: [],
        totalMs: 1,
        requiresConfirm: true,
        confirmToken: 'tok-m1',
        highRiskStatements: [{ kind: 'update_no_where', label: '无 WHERE 条件 UPDATE', sql: 'UPDATE items SET v = 2' }],
        confirmStatements: [
          { index: 0, sql: 'USE `ops  east`', highRisk: false },
          { index: 1, sql: 'UPDATE items SET v = 2', highRisk: true, riskLabels: ['无 WHERE 条件 UPDATE'] },
        ],
      })

      const runM1 = wsStore.executeQuery(mysqlTab.id, { runMode: 'all', cursorOffset: 0 })
      await flushPromises()
      await nextTick()

      expect(wrapper.find('[data-testid="confirm-context-db-label"]').text()).toBe('批次开始时的数据库')
      expect(wrapper.find('[data-testid="confirm-batch-context-note"]').text()).toContain('USE / SET search_path')
      const dbEl = wrapper.find('[data-testid="confirm-context-db"]')
      expect(dbEl.text()).toBe('ops east')
      expect(dbEl.classes()).toContain('whitespace-break-spaces')
      expect(wrapper.find('[data-testid="confirm-single-code-preview"]').exists()).toBe(false)
      expect(wrapper.find('[data-testid="confirm-batch-preview"]').exists()).toBe(true)

      const stmt0 = wrapper.find('[data-testid="confirm-batch-stmt-0"]')
      const stmt1 = wrapper.find('[data-testid="confirm-batch-stmt-1"]')
      expect(stmt0.attributes('data-high-risk')).toBe('false')
      expect(stmt0.find('[data-testid="confirm-batch-stmt-sql-0"]').text()).toBe('USE `ops  east`')
      expect(stmt1.attributes('data-high-risk')).toBe('true')
      expect(stmt1.find('[data-testid="confirm-batch-stmt-risk-badge"]').text()).toBe('高危')
      expect(stmt1.find('[data-testid="confirm-batch-stmt-sql-1"]').text()).toBe('UPDATE items SET v = 2')

      await wrapper.find('[data-testid="confirm-dialog-cancel-btn"]').trigger('click')
      await runM1

      // 2. Single-statement runMode='current' preserves single-statement preview and non-batch labels!
      execSpy.mockResolvedValueOnce({
        tabId: mysqlTab.id,
        execId: 'r13-m2',
        currentDb: 'ops  east',
        currentDbKnown: true,
        previousDb: 'ops east',
        confirmContextChanged: true,
        currentSchemaKnown: true,
        contextVersion: 6,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 1,
        statements: [],
        totalMs: 1,
        requiresConfirm: true,
        confirmToken: 'tok-m2',
        highRiskStatements: [{ kind: 'update_no_where', label: '无 WHERE 条件 UPDATE', sql: 'UPDATE items SET v = 2' }],
        confirmStatements: [
          { index: 0, sql: 'UPDATE items SET v = 2', highRisk: true, riskLabels: ['无 WHERE 条件 UPDATE'] },
        ],
      })

      const runM2 = wsStore.executeQuery(mysqlTab.id, { runMode: 'current', cursorOffset: 20 })
      await flushPromises()
      await nextTick()

      expect(wrapper.find('[data-testid="confirm-context-db-label"]').text()).toBe('数据库')
      expect(wrapper.find('[data-testid="confirm-context-db"]').text()).toBe('ops  east')
      expect(wrapper.find('[data-testid="confirm-context-db"]').classes()).toContain('whitespace-break-spaces')
      expect(wrapper.find('[data-testid="confirm-context-prev-db"]').text()).toBe('ops east')
      expect(wrapper.find('[data-testid="confirm-context-prev-db"]').classes()).toContain('whitespace-break-spaces')
      expect(wrapper.find('[data-testid="confirm-batch-preview"]').exists()).toBe(false)
      expect(wrapper.find('[data-testid="confirm-single-code-preview"]').text()).toBe('UPDATE items SET v = 2')

      await wrapper.find('[data-testid="confirm-dialog-cancel-btn"]').trigger('click')
      await runM2

      // 3. PG long multi-statement batch (8 statements, including SET search_path, one long SQL > 240 chars,
      //    high-risk DELETE at #8, AND consecutive-space schema names 'ops east' -> 'ops  east'):
      //    Must label start-of-batch Schema/search_path, preserve consecutive spaces via whitespace-break-spaces
      //    on schema + current/previous search_path items, and allow expanding both the collapsed batch and long SQL!
      const longSelectSql = `SELECT '${'x'.repeat(280)}' AS long_payload_tail_marker`
      execSpy.mockResolvedValueOnce({
        tabId: pgTab.id,
        execId: 'r13-p1',
        currentDb: 'app_db',
        currentDbKnown: true,
        currentSchema: 'ops  east',
        currentSchemaKnown: true,
        effectiveSearchPath: ['pg_catalog', 'ops  east'],
        previousSearchPath: ['pg_catalog', 'ops east'],
        confirmContextChanged: true,
        contextVersion: 9,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 1,
        statements: [],
        totalMs: 1,
        requiresConfirm: true,
        confirmToken: 'tok-p1',
        highRiskStatements: [{ kind: 'delete_no_where', label: '无 WHERE 条件 DELETE', sql: 'DELETE FROM target_tbl' }],
        confirmStatements: [
          { index: 0, sql: 'SET search_path TO "ops  east"', highRisk: false },
          { index: 1, sql: longSelectSql, highRisk: false },
          { index: 2, sql: 'SELECT 2', highRisk: false },
          { index: 3, sql: 'SELECT 3', highRisk: false },
          { index: 4, sql: 'SELECT 4', highRisk: false },
          { index: 5, sql: 'SELECT 5', highRisk: false },
          { index: 6, sql: 'SELECT 6', highRisk: false },
          { index: 7, sql: 'DELETE FROM target_tbl', highRisk: true, riskLabels: ['无 WHERE 条件 DELETE'] },
        ],
      })

      const runP1 = wsStore.executeQuery(pgTab.id, { runMode: 'all', cursorOffset: 0 })
      await flushPromises()
      await nextTick()

      expect(wrapper.find('[data-testid="confirm-context-schema-label"]').text()).toBe('批次开始时的 Schema')
      expect(wrapper.find('[data-testid="confirm-context-search-path-label"]').text()).toContain('批次开始时的有效 search_path')

      const schemaEl = wrapper.find('[data-testid="confirm-context-schema"]')
      expect(schemaEl.text()).toBe('ops  east')
      expect(schemaEl.classes()).toContain('whitespace-break-spaces')

      const curPathItems = wrapper.findAll('[data-testid="confirm-context-search-path-item"]')
      const prevPathItems = wrapper.findAll('[data-testid="confirm-context-prev-search-path-item"]')
      expect(curPathItems.map((n) => n.text())).toEqual(['pg_catalog', 'ops  east'])
      expect(prevPathItems.map((n) => n.text())).toEqual(['pg_catalog', 'ops east'])
      expect(curPathItems.every((n) => n.classes().includes('whitespace-break-spaces'))).toBe(true)
      expect(prevPathItems.every((n) => n.classes().includes('whitespace-break-spaces'))).toBe(true)

      // Long statement #2 is initially collapsed and expands cleanly on click to reveal its tail marker.
      expect(wrapper.find('[data-testid="confirm-batch-stmt-sql-1"]').text()).not.toContain('long_payload_tail_marker')
      await wrapper.find('[data-testid="confirm-batch-stmt-toggle-1"]').trigger('click')
      await nextTick()
      expect(wrapper.find('[data-testid="confirm-batch-stmt-sql-1"]').text()).toContain('long_payload_tail_marker')

      // Batch > 6 statements is initially collapsed, and expanding reveals statement #8 (DELETE FROM target_tbl)!
      expect(wrapper.find('[data-testid="confirm-batch-stmt-7"]').exists()).toBe(false)
      const toggleAll = wrapper.find('[data-testid="confirm-batch-toggle-all"]')
      expect(toggleAll.exists()).toBe(true)
      expect(toggleAll.text()).toContain('含 1 条高危')
      await toggleAll.trigger('click')
      await nextTick()
      const stmt7 = wrapper.find('[data-testid="confirm-batch-stmt-7"]')
      expect(stmt7.exists()).toBe(true)
      expect(stmt7.attributes('data-high-risk')).toBe('true')
      expect(stmt7.find('[data-testid="confirm-batch-stmt-sql-7"]').text()).toBe('DELETE FROM target_tbl')

      await wrapper.find('[data-testid="confirm-dialog-cancel-btn"]').trigger('click')
      await runP1
    } finally {
      wrapper.unmount()
    }
  })

  it('R14 P2: dropping current database clears tab.database via real Go JSON empty currentDb and keeps two consecutive confirms free of stale DB', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    const connId = 'r14-mysql-drop-db'
    connStore.connections = [
      makeConn({
        id: connId,
        name: '生产 MySQL',
        driver: EngineType.EngineMySQL,
        envColor: 'red',
        params: {
          host: '127.0.0.1',
          port: 3306,
          username: 'root',
          defaultDatabase: 'old_db',
          tls: { mode: 'disable' },
        },
      }),
    ]
    connStore.activeMap[connId] = makeConnectResult({
      connectionId: connId,
      detectedType: EngineType.EngineMySQL,
      serverVersion: '8.4.13',
      currentDb: 'old_db',
      capabilities: {
        ...makeConnectResult().capabilities,
        hasDatabases: true,
        hasSchemas: false,
        switchDbReconnects: false,
      },
    })
    schemaStore.databasesMap[connId] = [
      { name: 'old_db', charset: 'utf8mb4', collation: 'utf8mb4_0900_ai_ci', isSystem: false },
      { name: 'other_db', charset: 'utf8mb4', collation: 'utf8mb4_0900_ai_ci', isSystem: false },
    ]
    vi.spyOn(api, 'listDatabases').mockResolvedValue([
      { name: 'other_db', charset: 'utf8mb4', collation: 'utf8mb4_0900_ai_ci', isSystem: false },
    ])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue(null)
    vi.spyOn(api, 'listHistory').mockResolvedValue([])

    const tab = makeQueryTab({
      id: 'q-r14-p2',
      connectionId: connId,
      database: 'old_db',
      schema: '',
      schemaKnown: true,
      contextVersion: 1,
      sessionEpoch: 1,
      sql: 'DROP DATABASE old_db;',
    })
    wsStore.tabs = [tab]
    wsStore.activeTabId = tab.id

    // Mount both QueryTabView and ConfirmDialog to verify DOM toolbar selector + confirm modal end-to-end.
    const wrapper = mount(
      {
        components: { QueryTabView, ConfirmDialog },
        props: ['tab'],
        template: '<div><QueryTabView :tab="tab" /><ConfirmDialog /></div>',
      },
      { props: { tab } },
    )

    try {
      const sentRequests: Array<{ database?: string; expectedContextVersion?: number; confirmToken?: string }> = []
      const execSpy = vi.spyOn(api, 'executeSQL').mockImplementation(async (req) => {
        sentRequests.push({
          database: req.database,
          expectedContextVersion: req.expectedContextVersion,
          confirmToken: req.confirmToken,
        })
        return null
      })

      // Helper reproducing exact Go json.Marshal output (currentDb:"", currentDbKnown:true, confirmContextChanged omitted when false).
      const realGoJSON = <T>(obj: T): T => JSON.parse(JSON.stringify(obj)) as T

      // Step 1: Execute DROP DATABASE old_db -> backend responds with currentDb: "", currentDbKnown: true, contextVersion: 2.
      execSpy.mockImplementationOnce(async (req) => {
        sentRequests.push({
          database: req.database,
          expectedContextVersion: req.expectedContextVersion,
          confirmToken: req.confirmToken,
        })
        return realGoJSON({
          tabId: tab.id,
          execId: 'r14-drop',
          currentDb: '',
          currentDbKnown: true,
          currentSchemaKnown: false,
          contextVersion: 2,
          sessionState: SessionState.SessionAliveIdle,
          sessionEpoch: 2,
          statements: [
            {
              index: 0,
              sql: 'DROP DATABASE old_db',
              startLine: 1,
              isResultSet: false,
              affectedRows: 0,
              durationMs: 3,
            },
          ],
          executedAll: true,
          totalMs: 3,
          schemaChanges: {
            databasesChanged: true,
            droppedDatabases: ['old_db'],
          },
        })
      })

      await wsStore.executeQuery(tab.id, { runMode: 'all', cursorOffset: 0 })
      await flushPromises()
      await nextTick()

      // Immediately after DROP DATABASE, tab.database and toolbar selector MUST be empty (never old_db).
      expect(tab.database).toBe('')
      expect(tab.contextVersion).toBe(2)
      const dbSelect = wrapper.find('[data-testid="query-db-select"]').element as HTMLSelectElement
      expect(dbSelect.value).toBe('')

      // Step 2: Consecutive high-risk confirmation #1 while DB remains empty (confirmContextChanged is false/omitted!).
      tab.sql = 'DELETE FROM other_db.items;'
      execSpy.mockImplementationOnce(async (req) => {
        sentRequests.push({
          database: req.database,
          expectedContextVersion: req.expectedContextVersion,
          confirmToken: req.confirmToken,
        })
        return realGoJSON({
          tabId: tab.id,
          execId: 'r14-c1',
          currentDb: '',
          currentDbKnown: true,
          currentSchemaKnown: false,
          contextVersion: 2,
          sessionState: SessionState.SessionAliveIdle,
          sessionEpoch: 2,
          statements: [],
          totalMs: 1,
          requiresConfirm: true,
          confirmToken: 'tok-r14-1',
          highRiskStatements: [{ kind: 'delete_no_where', label: '无 WHERE 条件 DELETE', sql: 'DELETE FROM other_db.items' }],
          confirmStatements: [
            { index: 0, sql: 'DELETE FROM other_db.items', highRisk: true, riskLabels: ['无 WHERE 条件 DELETE'] },
          ],
        })
      })

      const runC1 = wsStore.executeQuery(tab.id, { runMode: 'all', cursorOffset: 0 })
      await flushPromises()
      await nextTick()

      expect(sentRequests[1].database).toBe('')
      expect(tab.database).toBe('')
      expect(wrapper.find('[data-testid="confirm-context-db"]').text()).toBe('(未指定)')
      expect(wrapper.find('[data-testid="confirm-context-db"]').text()).not.toContain('old_db')

      await wrapper.find('[data-testid="confirm-dialog-cancel-btn"]').trigger('click')
      await runC1

      // Step 3: Consecutive high-risk confirmation #2 while DB remains empty (still confirmContextChanged=false!).
      tab.sql = 'TRUNCATE TABLE other_db.items;'
      execSpy
        .mockImplementationOnce(async (req) => {
          sentRequests.push({
            database: req.database,
            expectedContextVersion: req.expectedContextVersion,
            confirmToken: req.confirmToken,
          })
          return realGoJSON({
            tabId: tab.id,
            execId: 'r14-c2',
            currentDb: '',
            currentDbKnown: true,
            currentSchemaKnown: false,
            contextVersion: 2,
            sessionState: SessionState.SessionAliveIdle,
            sessionEpoch: 2,
            statements: [],
            totalMs: 1,
            requiresConfirm: true,
            confirmToken: 'tok-r14-2',
            highRiskStatements: [{ kind: 'truncate', label: 'TRUNCATE 清空表', sql: 'TRUNCATE TABLE other_db.items' }],
            confirmStatements: [
              { index: 0, sql: 'TRUNCATE TABLE other_db.items', highRisk: true, riskLabels: ['TRUNCATE 清空表'] },
            ],
          })
        })
        .mockImplementationOnce(async (req) => {
          sentRequests.push({
            database: req.database,
            expectedContextVersion: req.expectedContextVersion,
            confirmToken: req.confirmToken,
          })
          return realGoJSON({
            tabId: tab.id,
            execId: 'r14-c2-exec',
            currentDb: '',
            currentDbKnown: true,
            currentSchemaKnown: false,
            contextVersion: 2,
            sessionState: SessionState.SessionAliveIdle,
            sessionEpoch: 2,
            statements: [
              {
                index: 0,
                sql: 'TRUNCATE TABLE other_db.items',
                startLine: 1,
                isResultSet: false,
                affectedRows: 0,
                durationMs: 2,
              },
            ],
            executedAll: true,
            totalMs: 2,
          })
        })

      const runC2 = wsStore.executeQuery(tab.id, { runMode: 'all', cursorOffset: 0 })
      await flushPromises()
      await nextTick()

      expect(sentRequests[2].database).toBe('')
      expect(tab.database).toBe('')
      expect(wrapper.find('[data-testid="confirm-context-db"]').text()).toBe('(未指定)')
      expect(wrapper.find('[data-testid="confirm-context-db"]').text()).not.toContain('old_db')

      await wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').trigger('click')
      await runC2
      await flushPromises()

      expect(sentRequests[3]).toMatchObject({ database: '', confirmToken: 'tok-r14-2' })
      expect(tab.database).toBe('')

      // Step 4: Even if tab.database still held stale 'old_db' before confirm AND backend returns
      // currentDb: "" with confirmContextChanged omitted/false, confirm branch MUST clear tab.database and show '(未指定)'.
      tab.database = 'old_db'
      execSpy.mockResolvedValueOnce(
        realGoJSON({
          tabId: tab.id,
          execId: 'r14-c3',
          currentDb: '',
          currentDbKnown: true,
          currentSchemaKnown: false,
          contextVersion: 2,
          sessionState: SessionState.SessionAliveIdle,
          sessionEpoch: 2,
          statements: [],
          totalMs: 1,
          requiresConfirm: true,
          confirmToken: 'tok-r14-3',
          highRiskStatements: [{ kind: 'delete_no_where', label: '无 WHERE 条件 DELETE', sql: 'DELETE FROM other_db.items' }],
          confirmStatements: [
            { index: 0, sql: 'DELETE FROM other_db.items', highRisk: true, riskLabels: ['无 WHERE 条件 DELETE'] },
          ],
        }),
      )
      const runC3 = wsStore.executeQuery(tab.id, { runMode: 'all', cursorOffset: 0 })
      await flushPromises()
      await nextTick()
      expect(tab.database).toBe('')
      expect(wrapper.find('[data-testid="confirm-context-db"]').text()).toBe('(未指定)')
      await wrapper.find('[data-testid="confirm-dialog-cancel-btn"]').trigger('click')
      await runC3

      // Step 5: Stale sessionEpoch response MUST NOT clear a newer tab.database; omitted currentDb (undefined) preserves tab.database.
      tab.database = 'other_db'
      tab.sessionEpoch = 5
      execSpy.mockResolvedValueOnce(
        realGoJSON({
          tabId: tab.id,
          execId: 'r14-stale-ep',
          currentDb: '',
          currentDbKnown: true,
          currentSchemaKnown: false,
          contextVersion: 2,
          sessionState: SessionState.SessionAliveIdle,
          sessionEpoch: 3, // stale!
          statements: [],
          executedAll: true,
          totalMs: 1,
        }),
      )
      await wsStore.executeQuery(tab.id, { runMode: 'all', cursorOffset: 0 })
      await flushPromises()
      expect(tab.database).toBe('other_db')

      execSpy.mockResolvedValueOnce({
        tabId: tab.id,
        execId: 'r14-undef-db',
        currentDb: undefined as unknown as string,
        currentDbKnown: true,
        currentSchemaKnown: false,
        contextVersion: 6,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 5,
        statements: [],
        executedAll: true,
        totalMs: 1,
      })
      await wsStore.executeQuery(tab.id, { runMode: 'all', cursorOffset: 0 })
      await flushPromises()
      expect(tab.database).toBe('other_db')
    } finally {
      wrapper.unmount()
    }
  })

  it('R15 P2: openQueryTab and reconnectQueryTab ignore stale older-epoch replies after a newer SessionLost event and allow manual reconnect', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const wsStore = useWorkspaceStore()

    const connId = 'r15-stale-epoch'
    connStore.connections = [
      makeConn({
        id: connId,
        name: 'PG 乱序代次测试',
        driver: EngineType.EnginePostgres,
        envColor: 'green',
        params: {
          host: '127.0.0.1',
          port: 5432,
          username: 'postgres',
          defaultDatabase: 'app_db',
          tls: { mode: 'disable' },
        },
      }),
    ]
    connStore.activeMap[connId] = makeConnectResult({
      connectionId: connId,
      detectedType: EngineType.EnginePostgres,
      serverVersion: '16.16',
      currentDb: 'app_db',
    })

    const loadSchemasSpy = vi.spyOn(schemaStore, 'loadSchemas').mockResolvedValue([])
    const loadCatalogSpy = vi.spyOn(schemaStore, 'loadCompletionCatalog').mockResolvedValue(null)
    const notifySpy = vi.spyOn(uiStore, 'notify')

    // --- Path 1: openQueryTab receives epoch 12 disconnect event BEFORE late epoch 11 openTabSession reply ---
    let resolveOpen!: (info: TabSessionInfo) => void
    const openSpy = vi.spyOn(api, 'openTabSession').mockImplementationOnce(
      () =>
        new Promise<TabSessionInfo>((resolve) => {
          resolveOpen = resolve
        }),
    )

    const openPromise = wsStore.openQueryTab(connId, 'app_db', 'public')
    await flushPromises()
    expect(openSpy).toHaveBeenCalledTimes(1)
    const openedTab = wsStore.tabs.find((t) => t.kind === 'query')
    expect(openedTab).toBeTruthy()
    if (!openedTab || openedTab.kind !== 'query') throw new Error('expected query tab')

    // Newer epoch 12 SessionLost event arrives while openTabSession is still resolving.
    wsStore.applySessionStateEvent({
      tabId: openedTab.id,
      connectionId: connId,
      sessionState: SessionState.SessionLost,
      sessionEpoch: 12,
    })
    expect(openedTab.sessionState).toBe(SessionState.SessionLost)
    expect(openedTab.sessionEpoch).toBe(12)

    // Now late epoch 11 openTabSession reply arrives.
    resolveOpen({
      tabId: openedTab.id,
      connectionId: connId,
      currentDb: 'stale_db',
      currentDbKnown: true,
      currentSchema: 'stale_schema',
      currentSchemaKnown: true,
      contextVersion: 55,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 11,
      serverConnId: 'stale-conn-11',
      readOnly: true,
    })
    await openPromise
    await flushPromises()

    // Stale epoch 11 reply MUST NOT overwrite state, serverConnId, contextVersion, DB/Schema, or load catalogs!
    expect(openedTab.sessionState).toBe(SessionState.SessionLost)
    expect(openedTab.sessionEpoch).toBe(12)
    expect(openedTab.serverConnId).toBe('')
    expect(openedTab.contextVersion).toBe(0)
    expect(openedTab.database).toBe('app_db')
    expect(openedTab.schema).toBe('public')
    expect(openedTab.readOnly).toBe(false)
    expect(openedTab.bannerError?.code).toBe(ErrorCode.ErrSessionLost)
    expect(openedTab.pendingOp).toBe('')
    expect(wsStore.isQueryTabReady(openedTab)).toBe(false)
    expect(loadSchemasSpy).not.toHaveBeenCalled()
    expect(loadCatalogSpy).not.toHaveBeenCalled()

    // User can still manually reconnect afterwards (using reconnectTabSession with fresh epoch 13)!
    const reconnectSpy = vi.spyOn(api, 'reconnectTabSession').mockResolvedValueOnce({
      tabId: openedTab.id,
      connectionId: connId,
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'public',
      currentSchemaKnown: true,
      contextVersion: 60,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 13,
      serverConnId: 'fresh-conn-13',
      readOnly: false,
    })
    await wsStore.reconnectQueryTab(openedTab.id)
    await flushPromises()

    expect(reconnectSpy).toHaveBeenCalledTimes(1)
    expect(openSpy).toHaveBeenCalledTimes(1)
    expect(openedTab.sessionState).toBe(SessionState.SessionAliveIdle)
    expect(openedTab.sessionEpoch).toBe(13)
    expect(openedTab.serverConnId).toBe('fresh-conn-13')
    expect(openedTab.contextVersion).toBe(60)
    expect(openedTab.bannerError).toBeNull()
    expect(wsStore.isQueryTabReady(openedTab)).toBe(true)

    // --- Path 2: reconnectQueryTab receives epoch 12 disconnect event BEFORE late epoch 11 reconnect reply ---
    loadSchemasSpy.mockClear()
    loadCatalogSpy.mockClear()
    notifySpy.mockClear()

    const tab2 = makeQueryTab({
      id: 'q-r15-reconn',
      connectionId: connId,
      database: 'app_db',
      schema: 'public',
      schemaKnown: true,
      contextVersion: 5,
      sessionState: SessionState.SessionLost,
      sessionEpoch: 10,
      sessionEstablished: true,
      serverConnId: 'old-conn-10',
      noticeMessage: '',
    })
    wsStore.tabs.push(tab2)

    let resolveReconn!: (info: TabSessionInfo) => void
    reconnectSpy.mockImplementationOnce(
      () =>
        new Promise<TabSessionInfo>((resolve) => {
          resolveReconn = resolve
        }),
    )

    const reconnPromise = wsStore.reconnectQueryTab(tab2.id)
    await flushPromises()

    // Newer epoch 12 disconnect event arrives while reconnectTabSession is still in flight.
    wsStore.applySessionStateEvent({
      tabId: tab2.id,
      connectionId: connId,
      sessionState: SessionState.SessionLost,
      sessionEpoch: 12,
    })

    // Late epoch 11 reconnectTabSession reply arrives afterwards.
    resolveReconn({
      tabId: tab2.id,
      connectionId: connId,
      currentDb: 'stale_db',
      currentDbKnown: true,
      currentSchema: 'stale_schema',
      currentSchemaKnown: true,
      contextVersion: 99,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 11,
      serverConnId: 'stale-reconn-11',
      readOnly: true,
    })
    await reconnPromise
    await flushPromises()

    // Stale epoch 11 reply MUST NOT update contextVersion, DB/Schema, serverConnId, load catalogs, or show success toast!
    expect(tab2.sessionState).toBe(SessionState.SessionLost)
    expect(tab2.sessionEpoch).toBe(12)
    expect(tab2.contextVersion).toBe(5)
    expect(tab2.database).toBe('app_db')
    expect(tab2.schema).toBe('public')
    expect(tab2.serverConnId).toBe('old-conn-10')
    expect(tab2.readOnly).toBe(false)
    expect(tab2.noticeMessage).toBe('')
    expect(tab2.bannerError?.code).toBe(ErrorCode.ErrSessionLost)
    expect(tab2.pendingOp).toBe('')
    expect(loadSchemasSpy).not.toHaveBeenCalled()
    expect(loadCatalogSpy).not.toHaveBeenCalled()
    expect(notifySpy).not.toHaveBeenCalledWith('success', '已建立新会话', expect.anything())

    // Manual reconnect afterwards succeeds cleanly with epoch 13!
    reconnectSpy.mockResolvedValueOnce({
      tabId: tab2.id,
      connectionId: connId,
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'public',
      currentSchemaKnown: true,
      contextVersion: 100,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 13,
      serverConnId: 'fresh-reconn-13',
      readOnly: false,
    })
    await wsStore.reconnectQueryTab(tab2.id)
    await flushPromises()

    expect(tab2.sessionState).toBe(SessionState.SessionAliveIdle)
    expect(tab2.sessionEpoch).toBe(13)
    expect(tab2.contextVersion).toBe(100)
    expect(tab2.serverConnId).toBe('fresh-reconn-13')
    expect(tab2.bannerError).toBeNull()
    expect(notifySpy).toHaveBeenCalledWith('success', '已建立新会话', '连接 ID: #fresh-reconn-13')
    expect(wsStore.isQueryTabReady(tab2)).toBe(true)
  })

  it('R16 P3: late un-epoched reconnect auth error preserves newer disconnect banner in mounted SessionBanner while still notifying and allowing manual reconnect', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const wsStore = useWorkspaceStore()

    vi.spyOn(schemaStore, 'loadSchemas').mockResolvedValue([])
    vi.spyOn(schemaStore, 'loadCompletionCatalog').mockResolvedValue(null)

    const connId = 'r16-reconn-err-banner'
    connStore.connections = [
      makeConn({
        id: connId,
        name: 'PG 重连横幅保护',
        driver: EngineType.EnginePostgres,
        envColor: 'green',
      }),
    ]
    connStore.activeMap[connId] = makeConnectResult({
      connectionId: connId,
      detectedType: EngineType.EnginePostgres,
      serverVersion: '16.16',
      currentDb: 'app_db',
    })

    wsStore.tabs = [
      makeQueryTab({
        id: 'q-r16-banner',
        connectionId: connId,
        database: 'app_db',
        schema: 'public',
        schemaKnown: true,
        contextVersion: 7,
        sessionState: SessionState.SessionLost,
        sessionEpoch: 10,
        sessionEstablished: true,
        serverConnId: 'conn-10',
      }),
    ]
    const tab = wsStore.tabs[0]
    if (!tab || tab.kind !== 'query') throw new Error('expected reactive query tab')
    wsStore.activeTabId = tab.id

    const wrapper = mount(
      {
        components: { SessionBanner },
        props: ['tab'],
        template:
          '<SessionBanner :session-state="tab.sessionState" :error="tab.bannerError" :notice="tab.noticeMessage" @reconnect="onReconnect" />',
        setup() {
          return {
            onReconnect: () => void wsStore.reconnectQueryTab(tab.id),
          }
        },
      },
      { props: { tab } },
    )

    try {
      const notifySpy = vi.spyOn(uiStore, 'notify')
      let rejectReconn!: (err: unknown) => void
      const reconnectSpy = vi.spyOn(api, 'reconnectTabSession').mockImplementationOnce(
        () =>
          new Promise<TabSessionInfo>((_resolve, reject) => {
            rejectReconn = reject
          }),
      )

      // Start reconnect while tab is at epoch 10.
      const reconnPromise = wsStore.reconnectQueryTab(tab.id)
      await flushPromises()

      // Newer epoch 12 disconnect event arrives BEFORE the reconnect RPC rejects.
      wsStore.applySessionStateEvent({
        tabId: tab.id,
        connectionId: connId,
        sessionState: SessionState.SessionLost,
        sessionEpoch: 12,
      })
      await nextTick()

      const bannerBefore = wrapper.find('[data-testid="session-lost-banner"]')
      expect(bannerBefore.exists()).toBe(true)
      expect(bannerBefore.text()).toContain('原会话已结束')
      expect(bannerBefore.text()).toContain('后台检测到数据库连接或 SSH 隧道已断开')

      // Late un-epoched auth error returns from the older reconnect attempt.
      rejectReconn({
        code: ErrorCode.ErrAuthFailed,
        message: '数据库认证或访问权限失败',
        detail: 'password authentication failed',
        retrySafe: false,
      })
      await reconnPromise
      await flushPromises()
      await nextTick()

      // Mounted SessionBanner MUST preserve the newer epoch 12 disconnect explanation (NOT overwritten by auth error),
      // while the auth error is still reported via toast notification and manual reconnect remains usable!
      const bannerAfter = wrapper.find('[data-testid="session-lost-banner"]')
      expect(bannerAfter.exists()).toBe(true)
      expect(bannerAfter.text()).toContain('原会话已结束')
      expect(bannerAfter.text()).toContain('后台检测到数据库连接或 SSH 隧道已断开')
      expect(bannerAfter.text()).not.toContain('数据库认证或访问权限失败')
      expect(tab.bannerError?.code).toBe(ErrorCode.ErrSessionLost)
      expect(notifySpy).toHaveBeenCalledWith('error', '重新连接失败', '数据库认证或访问权限失败')

      // Clicking the reconnect button in SessionBanner triggers manual reconnect (epoch 13) and recovers cleanly!
      reconnectSpy.mockResolvedValueOnce({
        tabId: tab.id,
        connectionId: connId,
        currentDb: 'app_db',
        currentDbKnown: true,
        currentSchema: 'public',
        currentSchemaKnown: true,
        contextVersion: 8,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 13,
        serverConnId: 'conn-13',
        readOnly: false,
      })
      await bannerAfter.find('button').trigger('click')
      await flushPromises()
      await nextTick()

      expect(tab.sessionState).toBe(SessionState.SessionAliveIdle)
      expect(tab.sessionEpoch).toBe(13)
      expect(tab.bannerError).toBeNull()
      expect(wrapper.find('[data-testid="session-lost-banner"]').exists()).toBe(false)

      // Positive control: when NO newer terminal event arrived during reconnect, auth failure DOES update bannerError.
      tab.sessionState = SessionState.SessionLost
      tab.sessionEpoch = 14
      tab.bannerError = {
        code: ErrorCode.ErrSessionLost,
        message: '旧断连说明',
        retrySafe: false,
        sessionState: SessionState.SessionLost,
        sessionEpoch: 14,
      }
      reconnectSpy.mockRejectedValueOnce({
        code: ErrorCode.ErrAuthFailed,
        message: '密码错误 (当前代次)',
        retrySafe: false,
      })
      await wsStore.reconnectQueryTab(tab.id)
      await flushPromises()
      await nextTick()
      expect(tab.bannerError?.code).toBe(ErrorCode.ErrAuthFailed)
      expect(wrapper.find('[data-testid="session-lost-banner"]').text()).toContain('密码错误 (当前代次)')
    } finally {
      wrapper.unmount()
    }
  })

  it('CodeRabbit #2: editing a saved connection moves open query tab to positive-epoch SessionLost with reconnect banner, rejects SQL without replay, recovers on manual reconnect, and ignores older epochs', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const connId = 'pg-cr-edit'
    connStore.connections = [makeConn({ id: connId, name: 'pg-cr-edit', driver: EngineType.EnginePostgres })]
    connStore.activeMap[connId] = makeConnectResult({ connectionId: connId, currentDb: 'app_db' })

    wsStore.tabs = [
      makeQueryTab({
        id: 'q-cr-edit',
        connectionId: connId,
        database: 'app_db',
        schema: 'public',
        schemaKnown: true,
        contextVersion: 3,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 5,
        sessionEstablished: true,
        sql: 'DELETE FROM orders;',
      }),
    ]
    const tab = wsStore.tabs[0]
    if (!tab || tab.kind !== 'query') throw new Error('expected query tab')
    wsStore.activeTabId = tab.id

    const wrapper = mount(
      {
        components: { SessionBanner },
        props: ['tab'],
        template:
          '<SessionBanner :session-state="tab.sessionState" :error="tab.bannerError" :notice="tab.noticeMessage" @reconnect="onReconnect" />',
        setup() {
          return { onReconnect: () => void wsStore.reconnectQueryTab(tab.id) }
        },
      },
      { props: { tab } },
    )

    try {
      vi.spyOn(api, 'saveConnection').mockResolvedValueOnce(
        makeConn({ id: connId, name: 'pg-cr-edit-v2', driver: EngineType.EnginePostgres, readOnly: true }),
      )
      vi.spyOn(api, 'listConnections').mockResolvedValueOnce([
        makeConn({ id: connId, name: 'pg-cr-edit-v2', driver: EngineType.EnginePostgres, readOnly: true }),
      ])
      await connStore.saveConnection({
        id: connId,
        name: 'pg-cr-edit-v2',
        driver: EngineType.EnginePostgres,
        envColor: 'green',
        readOnly: true,
        updatePassword: false,
        params: {
          host: '127.0.0.1',
          port: 5432,
          defaultDatabase: 'app_db',
          username: 'u1',
          tls: { mode: 'disable' },
        },
      })

      // Even if user runs SQL before the background event arrives, backend returns positive epoch 6 SessionLost.
      const execSpy = vi.spyOn(api, 'executeSQL').mockResolvedValueOnce({
        tabId: tab.id,
        execId: 'exec-1',
        currentDb: 'app_db',
        currentDbKnown: true,
        currentSchema: '',
        currentSchemaKnown: false,
        contextVersion: 4,
        sessionState: SessionState.SessionLost,
        sessionEpoch: 6,
        statements: [],
        totalMs: 0,
        error: {
          code: ErrorCode.ErrSessionLost,
          message: '原会话已结束，请点击重新连接建立新会话',
          retrySafe: false,
          sessionState: SessionState.SessionLost,
          sessionEpoch: 6,
        },
      })
      await wsStore.executeQuery(tab.id, { runMode: 'all', cursorOffset: 0 })
      await flushPromises()
      await nextTick()

      expect(execSpy).toHaveBeenCalledTimes(1)
      expect(tab.sessionState).toBe(SessionState.SessionLost)
      expect(tab.sessionEpoch).toBe(6)
      expect(wrapper.find('[data-testid="session-lost-banner"]').exists()).toBe(true)

      // Stale older-epoch (epoch 4 < 6) event MUST still be rejected by monotonic epoch gate.
      wsStore.applySessionStateEvent({
        tabId: tab.id,
        connectionId: connId,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 4,
      })
      expect(tab.sessionState).toBe(SessionState.SessionLost)
      expect(tab.sessionEpoch).toBe(6)

      // Manual reconnect recovers cleanly at epoch 7 and never replays the editor SQL.
      vi.spyOn(api, 'reconnectTabSession').mockResolvedValueOnce({
        tabId: tab.id,
        connectionId: connId,
        currentDb: 'app_db',
        currentDbKnown: true,
        currentSchema: 'public',
        currentSchemaKnown: true,
        contextVersion: 5,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 7,
        serverConnId: 'conn-7',
        readOnly: true,
      })
      vi.spyOn(api, 'listSchemaInfos').mockResolvedValueOnce(makeSchemaInfos(['public']))
      vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValueOnce({ database: 'app_db', schema: 'public', tables: {} })

      await wrapper.find('[data-testid="session-lost-banner"] button').trigger('click')
      await flushPromises()
      await nextTick()

      expect(tab.sessionState).toBe(SessionState.SessionAliveIdle)
      expect(tab.sessionEpoch).toBe(7)
      expect(wrapper.find('[data-testid="session-lost-banner"]').exists()).toBe(false)
      expect(execSpy).toHaveBeenCalledTimes(1)
    } finally {
      wrapper.unmount()
    }
  })

  it('CodeRabbit #7 & #8 & #12: CleanupConfirmModal resets previewLoading on catalog invalidation, preserves preview across transient SSH catalog_not_ready, and invalidates preview on generic/transport RPC errors', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const connId = 'pg-cr-cleanup'
    connStore.connections = [
      makeConn({ id: connId, name: 'pg-cr-cleanup', driver: EngineType.EnginePostgres, envColor: 'green' }),
    ]
    connStore.activeMap[connId] = makeConnectResult({ connectionId: connId, currentDb: 'app_db' })
    seedPgCatalogScope(schemaStore, connId, 'app_db', 'public', { tables: [{ name: 't1', oid: 1001 }] })
    seedPgCatalogScope(schemaStore, connId, 'app_db', 'dependent', { tables: [{ name: 'dependent_t', oid: 2001 }] })

    const modal = mount(
      {
        components: { CleanupConfirmModal, SSHSecretModal },
        template: '<div><CleanupConfirmModal /><SSHSecretModal /></div>',
      },
      { global: { stubs: { teleport: true } } },
    )

    try {
      // Case #7: catalog invalidation while preview is still loading MUST reset previewLoading (no stuck spinner).
      let resolveSlowPreview!: (v: CleanupPreview) => void
      const previewSpy = vi.spyOn(api, 'previewCleanup').mockImplementationOnce(
        () =>
          new Promise<CleanupPreview>((resolve) => {
            resolveSlowPreview = resolve
          }),
      )
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: 'public',
        tables: ['t1'],
      })
      await nextTick()
      expect(modal.text()).toContain('正在向后端生成精确执行 SQL')

      // Background catalog update removes t1 while preview is still in flight.
      schemaStore.objectsMap[schemaStore.objKey(connId, 'app_db', 'public')].tables = []
      await nextTick()
      expect(modal.find('[data-testid="cleanup-catalog-invalidated-banner"]').exists()).toBe(true)
      expect(modal.text()).not.toContain('正在向后端生成精确执行 SQL')

      // Late preview reply from superseded seq MUST be ignored and must not re-enable execute.
      resolveSlowPreview({
        action: CleanupAction.CleanupActionTruncate,
        engine: EngineType.EnginePostgres,
        targetSnapshot: makeSnapshot({ connectionId: connId }),
        planAtomicity: DDLAtomicity.AtomicityTransactional,
        steps: [{ index: 0, targets: ['t1'], title: '清空 t1', sql: 'TRUNCATE TABLE "public"."t1"' }],
        confirmTarget: 'app_db',
      })
      await flushPromises()
      expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(true)
      uiStore.closeCleanupModal()
      await nextTick()

      // Case #8: SSH retry hitting transient catalog_not_ready keeps preview intact so recovery succeeds.
      seedPgCatalogScope(schemaStore, connId, 'app_db', 'public', { tables: [{ name: 't1', oid: 1001 }] })
      previewSpy.mockResolvedValueOnce({
        action: CleanupAction.CleanupActionTruncate,
        engine: EngineType.EnginePostgres,
        targetSnapshot: makeSnapshot({ connectionId: connId }),
        planAtomicity: DDLAtomicity.AtomicityTransactional,
        steps: [{ index: 0, targets: ['t1'], title: '清空 t1', sql: 'TRUNCATE TABLE "public"."t1"' }],
        mayAffectOtherTables: true,
        confirmTarget: 'app_db',
      })
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: 'public',
        tables: ['t1'],
      })
      await flushPromises()

      const truncSpy = vi.spyOn(api, 'truncateTables').mockRejectedValueOnce({
        code: ErrorCode.ErrAuthFailed,
        message: '需要 SSH 密码',
        retrySafe: true,
        sshAuthPrompt: { connectionId: connId, hostPort: '127.0.0.1:22', username: 'ops', authMethod: 'password' },
      })
      const truncSSH = vi.spyOn(api, 'truncateTablesWithSSHSecret')

      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
      await nextTick()
      // Mark object list temporarily refreshing while SSH modal is open, then submit SSH secret.
      const oKey = schemaStore.objKey(connId, 'app_db', 'public')
      schemaStore.objectsMap[oKey].loading = true
      await modal.find('[data-testid="ssh-secret-input"]').setValue('secret')
      await modal.findComponent(SSHSecretModal).find('form').trigger('submit')
      await flushPromises()
      await nextTick()

      // Transient catalog_not_ready MUST NOT set sticky catalogInvalidatedReason or wipe preview!
      expect(truncSSH).not.toHaveBeenCalled()
      expect(modal.find('[data-testid="cleanup-catalog-invalidated-banner"]').exists()).toBe(false)
      expect(modal.find('[data-testid="cleanup-exec-error"]').exists()).toBe(true)

      // Once catalog finishes refreshing with intact OID, confirm button re-enables!
      schemaStore.objectsMap[oKey].loading = false
      await nextTick()
      expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(false)

      // Case #12: explicit pre-dispatch rejections (including dial/tunnel failures before step 0)
      // keep preview intact for direct retry; generic/transport ErrInternal invalidates preview!
      for (const preDispatchErr of [
        { code: ErrorCode.ErrReadOnlyDenied, message: '只读模式拒绝执行', retrySafe: false },
        { code: ErrorCode.ErrConnectionFailed, message: '建立清理执行连接失败', retrySafe: false },
        { code: ErrorCode.ErrTunnelFailed, message: 'SSH 隧道建连失败', retrySafe: false },
      ]) {
        truncSpy.mockRejectedValueOnce(preDispatchErr)
        await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
        await flushPromises()
        await nextTick()
        expect(modal.find('[data-testid="cleanup-exec-uncertain-banner"]').exists()).toBe(false)
        expect(modal.find('[data-testid="cleanup-exec-error"]').text()).toContain(preDispatchErr.message)
        expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(false)
      }

      truncSpy.mockRejectedValueOnce({
        code: ErrorCode.ErrInternal,
        message: 'IPC transport closed unexpectedly',
        retrySafe: false,
      })
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
      await nextTick()
      expect(modal.find('[data-testid="cleanup-exec-uncertain-banner"]').exists()).toBe(true)
      expect(modal.find('[data-testid="cleanup-exec-error"]').text()).toContain('IPC transport closed unexpectedly')
      expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(true)
      // Stale cached object list MUST be evicted immediately and uncertain gate MUST persist across close/reopen.
      expect(schemaStore.objectsMap[oKey]).toBeUndefined()
      expect(schemaStore.objectsMap[schemaStore.objKey(connId, 'app_db', 'dependent')]).toBeUndefined()
      expect(schemaStore.getScopeCleanupUncertain(connId, 'app_db', 'public')).not.toBeNull()

      const previewCallsBeforeReopen = previewSpy.mock.calls.length
      uiStore.closeCleanupModal()
      await nextTick()
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: 'public',
        tables: ['t1'],
      })
      await flushPromises()
      await nextTick()
      // Reopening MUST keep uncertain banner active, skip preview loading, and disable confirm.
      expect(previewSpy.mock.calls.length).toBe(previewCallsBeforeReopen)
      expect(modal.find('[data-testid="cleanup-exec-uncertain-banner"]').exists()).toBe(true)
      expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(true)

      // While the evicted object list is still missing, acknowledgment MUST stay disabled and never clear
      // the persisted warning (nor trigger preview) before a fresh loaded object list confirms the targets.
      expect((modal.find('[data-testid="cleanup-ack-uncertain-btn"]').element as HTMLButtonElement).disabled).toBe(true)
      expect(modal.find('[data-testid="cleanup-refresh-uncertain-btn"]').exists()).toBe(true)
      await modal.find('[data-testid="cleanup-ack-uncertain-btn"]').trigger('click')
      await flushPromises()
      await nextTick()
      expect(schemaStore.getScopeCleanupUncertain(connId, 'app_db', 'public')).not.toBeNull()
      expect(modal.find('[data-testid="cleanup-exec-uncertain-banner"]').exists()).toBe(true)
      expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(true)

      // After refreshing the object list and re-opening with live OID, acknowledgment becomes enabled,
      // clears the persisted gate, loads preview, and re-enables confirm cleanly.
      seedPgCatalogScope(schemaStore, connId, 'app_db', 'public', { tables: [{ name: 't1', oid: 1001 }] })
      uiStore.closeCleanupModal()
      await nextTick()
      previewSpy.mockResolvedValueOnce({
        action: CleanupAction.CleanupActionTruncate,
        engine: EngineType.EnginePostgres,
        targetSnapshot: makeSnapshot({ connectionId: connId }),
        planAtomicity: DDLAtomicity.AtomicityTransactional,
        steps: [{ index: 0, targets: ['t1'], title: '清空 t1', sql: 'TRUNCATE TABLE "public"."t1"' }],
        confirmTarget: 'app_db',
      })
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: 'public',
        tables: ['t1'],
      })
      await flushPromises()
      await nextTick()
      expect(modal.find('[data-testid="cleanup-exec-uncertain-banner"]').exists()).toBe(true)
      expect((modal.find('[data-testid="cleanup-ack-uncertain-btn"]').element as HTMLButtonElement).disabled).toBe(false)
      await modal.find('[data-testid="cleanup-ack-uncertain-btn"]').trigger('click')
      await flushPromises()
      await nextTick()
      expect(schemaStore.getScopeCleanupUncertain(connId, 'app_db', 'public')).toBeNull()
      expect(modal.find('[data-testid="cleanup-exec-uncertain-banner"]').exists()).toBe(false)
      expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(false)
    } finally {
      uiStore.closeCleanupModal()
      modal.unmount()
    }
  })

  it('CodeRabbit #9: applySchemaChanges on DROP SCHEMA CASCADE invalidates and refreshes sibling schema caches without clearing sibling BrowseTab drafts', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const connId = 'pg-cr-cascade'
    connStore.connections = [makeConn({ id: connId, name: 'pg-cr-cascade', driver: EngineType.EnginePostgres })]
    connStore.activeMap[connId] = makeConnectResult({ connectionId: connId, currentDb: 'app_db' })

    seedPgCatalogScope(schemaStore, connId, 'app_db', 'analytics', {
      tables: [{ name: 'base_tbl', oid: 5001 }],
      schemaOid: 2200,
    })
    seedPgCatalogScope(schemaStore, connId, 'app_db', 'reporting', {
      views: [{ name: 'dep_view', oid: 6001 }],
      tables: [{ name: 'summary', oid: 6002 }],
      schemaOid: 2201,
      schemas: ['analytics', 'reporting'],
    })
    const repKey = schemaStore.objKey(connId, 'app_db', 'reporting')
    schemaStore.catalogMap[repKey] = { database: 'app_db', schema: 'reporting', tables: { dep_view: ['id'] } }

    // Open BrowseTab on sibling schema 'reporting' with an unsaved grid edit draft.
    const browseTab = {
      id: 'b-rep-1',
      kind: 'browse' as const,
      title: 'reporting.summary',
      connectionId: connId,
      database: 'app_db',
      schema: 'reporting',
      table: 'summary',
      page: 1,
      pageSize: 50,
      sortColumn: '',
      sortDir: '' as const,
      filterInput: '',
      appliedFilterWhere: '',
      loading: false,
      showExecutedSql: false,
      response: null,
      tableDetail: null,
      tableDetailError: '',
      loadedConnEpoch: 0,
      staleConnectionNotice: '',
      error: null,
    }
    wsStore.tabs = [browseTab]
    gridEdit.addInsertRow(browseTab.id)
    expect(gridEdit.hasChanges(browseTab.id)).toBe(true)

    vi.spyOn(api, 'listSchemaInfos').mockResolvedValueOnce(makeSchemaInfos(['reporting'], { reporting: 2201 }))
    const listTablesSpy = vi.spyOn(api, 'listTables').mockResolvedValueOnce([
      { database: 'app_db', schema: 'reporting', name: 'summary', oid: 6002, engine: '', estimatedRows: 1 },
    ])
    vi.spyOn(api, 'listViews').mockResolvedValueOnce([])
    vi.spyOn(api, 'listSequences').mockResolvedValueOnce([])
    const catSpy = vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValueOnce({
      database: 'app_db',
      schema: 'reporting',
      tables: { summary: ['id'] },
    })

    await schemaStore.applySchemaChanges(connId, {
      changedSchemas: ['app_db'],
      changedSchemaTargets: [{ database: 'app_db', schema: 'analytics' }],
      crossSchemaDatabases: ['app_db'],
    })

    // Sibling schema 'reporting' objects & completion catalog were reloaded with dep_view gone.
    expect(listTablesSpy).toHaveBeenCalledWith(connId, 'app_db', 'reporting')
    expect(catSpy).toHaveBeenCalledWith(connId, 'app_db', 'reporting')
    expect(schemaStore.objectsMap[repKey]?.views).toEqual([])
    expect(schemaStore.catalogMap[repKey]?.tables).toEqual({ summary: ['id'] })
    // User grid drafts on sibling BrowseTab MUST remain preserved!
    expect(gridEdit.hasChanges(browseTab.id)).toBe(true)
  })

  it('CodeRabbit #10: QueryTabView omits UNKNOWN_SCHEMA_SENTINEL option when schemaKnown is true so a real schema with that name is selectable without collision', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const connId = 'pg-cr-sentinel'
    const sentinelName = '__hesper_unknown_schema__'
    connStore.connections = [makeConn({ id: connId, name: 'pg-cr-sentinel', driver: EngineType.EnginePostgres })]
    connStore.activeMap[connId] = makeConnectResult({ connectionId: connId, currentDb: 'app_db' })
    schemaStore.schemasMap[schemaStore.dbKey(connId, 'app_db')] = ['public', sentinelName]

    const tab = makeQueryTab({
      id: 'q-cr-sentinel',
      connectionId: connId,
      database: 'app_db',
      schema: sentinelName,
      schemaKnown: true,
      sessionEstablished: true,
    })

    const wrapper = mount(QueryTabView, {
      props: { tab, active: true },
      global: { stubs: { SqlEditor: true, DataGrid: true, PaginationBar: true } },
    })
    try {
      const sel = wrapper.find('[data-testid="query-schema-select"]')
      const optsKnown = sel.findAll('option')
      expect(optsKnown.map((o) => o.text().trim())).toEqual(['public', sentinelName])
      expect((sel.element as HTMLSelectElement).value).toBe(sentinelName)
      expect(optsKnown.every((o) => !o.text().includes('(Schema 未知)'))).toBe(true)

      // When schemaKnown becomes false, the unknown placeholder option renders and is selected.
      await wrapper.setProps({ tab: { ...tab, schemaKnown: false, schema: '' } })
      await nextTick()
      const optsUnknown = wrapper.find('[data-testid="query-schema-select"]').findAll('option')
      expect(optsUnknown[0]?.text().trim()).toBe('(Schema 未知)')
      expect((wrapper.find('[data-testid="query-schema-select"]').element as HTMLSelectElement).value).toBe(sentinelName)
    } finally {
      wrapper.unmount()
    }
  })

  it('CodeRabbit #14: evaluateCleanupTargets validates mixed-kind batches and PG OIDs via single-pass lookup index', () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const connId = 'pg-cr-idx-eval'
    connStore.connections = [makeConn({ id: connId, name: 'pg-cr-idx-eval', driver: EngineType.EnginePostgres })]
    connStore.activeMap[connId] = makeConnectResult({ connectionId: connId, currentDb: 'app_db' })
    seedPgCatalogScope(schemaStore, connId, 'app_db', 'public', {
      tables: [
        { name: 't1', oid: 101 },
        { name: 't2', oid: 102 },
      ],
      views: [
        { name: 'v1', oid: 201, kind: ObjectKind.ObjectView },
        { name: 'mv1', oid: 202, kind: ObjectKind.ObjectMatView },
      ],
      sequences: [{ name: 's1', oid: 301 }],
    })

    expect(
      schemaStore.evaluateCleanupTargets({
        connectionId: connId,
        database: 'app_db',
        schema: 'public',
        targets: [
          { kind: ObjectKind.ObjectTable, name: 't1', initialOid: 101 },
          { kind: ObjectKind.ObjectTable, name: 't2', initialOid: 102 },
          { kind: ObjectKind.ObjectView, name: 'v1', initialOid: 201 },
          { kind: ObjectKind.ObjectMatView, name: 'mv1', initialOid: 202 },
          { kind: ObjectKind.ObjectSequence, name: 's1', initialOid: 301 },
        ],
      }).status,
    ).toBe('valid')

    // Kind mismatch (v1 checked as matview) MUST invalidate!
    expect(
      schemaStore.evaluateCleanupTargets({
        connectionId: connId,
        database: 'app_db',
        schema: 'public',
        targets: [{ kind: ObjectKind.ObjectMatView, name: 'v1', initialOid: 201 }],
      }).status,
    ).toBe('invalidated')

    // PG OID mismatch MUST invalidate!
    expect(
      schemaStore.evaluateCleanupTargets({
        connectionId: connId,
        database: 'app_db',
        schema: 'public',
        targets: [{ kind: ObjectKind.ObjectTable, name: 't2', initialOid: 999 }],
      }).status,
    ).toBe('invalidated')
  })

  it('CodeRabbit r5 #1: late uncertain cleanup error after connection reset/reconnect never overwrites reset or new-lifetime caches', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const wsStore = useWorkspaceStore()
    const connId = 'pg-r5-epoch'
    connStore.connections = [
      makeConn({ id: connId, name: 'pg-r5-epoch', driver: EngineType.EnginePostgres, envColor: 'green' }),
    ]
    connStore.activeMap[connId] = makeConnectResult({ connectionId: connId, currentDb: 'app_db' })
    seedPgCatalogScope(schemaStore, connId, 'app_db', 'public', {
      tables: [{ name: 't1', oid: 1001 }],
      schemas: ['public', 'dependent'],
    })
    seedPgCatalogScope(schemaStore, connId, 'app_db', 'dependent', {
      views: [{ name: 'v_dep', oid: 2001 }],
      schemas: ['public', 'dependent'],
    })

    const previewSpy = vi.spyOn(api, 'previewCleanup').mockResolvedValueOnce({
      action: CleanupAction.CleanupActionTruncate,
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: connId }),
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      steps: [{ index: 0, targets: ['t1'], title: '清空 t1', sql: 'TRUNCATE TABLE "public"."t1"' }],
      mayAffectOtherTables: true,
      confirmTarget: 'app_db',
    })
    let rejectTruncate!: (err: unknown) => void
    vi.spyOn(api, 'truncateTables').mockImplementationOnce(
      () =>
        new Promise((_resolve, reject) => {
          rejectTruncate = reject
        }),
    )
    vi.spyOn(api, 'disconnect').mockResolvedValueOnce(undefined)
    vi.spyOn(api, 'connect').mockResolvedValueOnce(makeConnectResult({ connectionId: connId, currentDb: 'app_db' }))
    vi.spyOn(api, 'listDatabases').mockResolvedValueOnce([{ name: 'app_db', isSystem: false }])

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    try {
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: 'public',
        tables: ['t1'],
      })
      await flushPromises()
      expect(previewSpy).toHaveBeenCalledTimes(1)

      const oldEpoch = connStore.getConnectionEpoch(connId)
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await nextTick()

      // Connection disconnects and reconnects while the old cleanup RPC is still in flight,
      // then fresh metadata and a new-lifetime browse tab are loaded under the new epoch.
      await connStore.disconnect(connId)
      await connStore.connect(connId)
      expect(connStore.getConnectionEpoch(connId)).toBeGreaterThan(oldEpoch)

      seedPgCatalogScope(schemaStore, connId, 'app_db', 'public', {
        tables: [{ name: 't1', oid: 9001 }],
        schemas: ['public', 'dependent'],
      })
      seedPgCatalogScope(schemaStore, connId, 'app_db', 'dependent', {
        views: [{ name: 'v_dep', oid: 9002 }],
        schemas: ['public', 'dependent'],
      })
      const pubKey = schemaStore.objKey(connId, 'app_db', 'public')
      const depKey = schemaStore.objKey(connId, 'app_db', 'dependent')
      schemaStore.catalogMap[pubKey] = { database: 'app_db', schema: 'public', tables: { t1: ['id'] } }
      const newBrowseTab = {
        id: 'b-new-epoch',
        kind: 'browse' as const,
        title: 'public.t1',
        connectionId: connId,
        database: 'app_db',
        schema: 'public',
        table: 't1',
        page: 1,
        pageSize: 50,
        sortColumn: '',
        sortDir: '' as const,
        filterInput: '',
        appliedFilterWhere: '',
        loading: false,
        showExecutedSql: false,
        response: null,
        tableDetail: null,
        tableDetailError: '',
        loadedConnEpoch: connStore.getConnectionEpoch(connId),
        staleConnectionNotice: '',
        error: null,
      }
      wsStore.tabs = [newBrowseTab]

      // Late generic/transport rejection from the OLD epoch arrives now.
      rejectTruncate({ code: ErrorCode.ErrInternal, message: 'old transport closed', retrySafe: false })
      await flushPromises()
      await nextTick()

      // Must NOT restore uncertain notice or wipe new-lifetime metadata/sibling cache/browse tab!
      expect(schemaStore.getScopeCleanupUncertain(connId, 'app_db', 'public')).toBeNull()
      expect(schemaStore.objectsMap[pubKey]?.loaded).toBe(true)
      expect(schemaStore.objectsMap[pubKey]?.tables[0]?.oid).toBe(9001)
      expect(schemaStore.catalogMap[pubKey]).toBeDefined()
      expect(schemaStore.objectsMap[depKey]?.loaded).toBe(true)
      expect(newBrowseTab.staleConnectionNotice).toBe('')

      // Direct store guard also refuses writes with a stale expectedConnEpoch.
      const wrote = schemaStore.markScopeCleanupUncertain(
        connId,
        'app_db',
        'public',
        { reason: 'stale', targets: ['t1'] },
        oldEpoch,
      )
      expect(wrote).toBe(false)
      expect(schemaStore.getScopeCleanupUncertain(connId, 'app_db', 'public')).toBeNull()
      expect(schemaStore.objectsMap[pubKey]?.loaded).toBe(true)
    } finally {
      uiStore.closeCleanupModal()
      modal.unmount()
    }
  })

  it('CodeRabbit r5 #5: lost cleanup RPC report marks affected browse tabs stale with draft preservation matching StepOutcomeUnknown', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const connId = 'pg-r5-stale'
    connStore.connections = [
      makeConn({ id: connId, name: 'pg-r5-stale', driver: EngineType.EnginePostgres, envColor: 'green' }),
    ]
    connStore.activeMap[connId] = makeConnectResult({ connectionId: connId, currentDb: 'app_db' })

    const makeBrowseTab = (id: string, database: string, schema: string, table: string) => ({
      id,
      kind: 'browse' as const,
      title: `${schema}.${table}`,
      connectionId: connId,
      database,
      schema,
      table,
      page: 1,
      pageSize: 50,
      sortColumn: '',
      sortDir: '' as const,
      filterInput: '',
      appliedFilterWhere: '',
      loading: false,
      showExecutedSql: false,
      response: null,
      tableDetail: null,
      tableDetailError: '',
      loadedConnEpoch: 0,
      staleConnectionNotice: '',
      droppedNotice: '',
      error: null,
    })

    // Case A: mayAffectOtherTables = true -> marks target tab AND same-DB sibling tabs stale, keeps drafts, leaves other DB untouched.
    seedPgCatalogScope(schemaStore, connId, 'app_db', 'public', {
      tables: [{ name: 't1', oid: 101 }],
      schemas: ['public', 'other_sch'],
    })
    const targetTab = makeBrowseTab('b-t1', 'app_db', 'public', 't1')
    const siblingTab = makeBrowseTab('b-sib', 'app_db', 'other_sch', 'child_tbl')
    const otherDbTab = makeBrowseTab('b-other-db', 'other_db', 'public', 't1')
    wsStore.tabs = [targetTab, siblingTab, otherDbTab]
    gridEdit.addInsertRow(targetTab.id)
    gridEdit.addInsertRow(siblingTab.id)

    vi.spyOn(api, 'previewCleanup').mockResolvedValueOnce({
      action: CleanupAction.CleanupActionTruncate,
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: connId }),
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      steps: [{ index: 0, targets: ['t1'], title: '清空 t1', sql: 'TRUNCATE TABLE "public"."t1"' }],
      mayAffectOtherTables: true,
      confirmTarget: 'app_db',
    })
    vi.spyOn(api, 'truncateTables').mockRejectedValueOnce({
      code: ErrorCode.ErrInternal,
      message: 'IPC lost after dispatch',
      retrySafe: false,
    })

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    try {
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: 'public',
        tables: ['t1'],
      })
      await flushPromises()
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
      await nextTick()

      expect(targetTab.staleConnectionNotice).toContain('t1')
      expect(targetTab.droppedNotice).toBe('')
      expect(gridEdit.hasChanges(targetTab.id)).toBe(true)

      expect(siblingTab.staleConnectionNotice).toContain('可能波及其他表')
      expect(siblingTab.droppedNotice).toBe('')
      expect(gridEdit.hasChanges(siblingTab.id)).toBe(true)

      expect(otherDbTab.staleConnectionNotice).toBe('')

      // Case B: mayAffectOtherTables = false -> marks ONLY matching target tab stale; sibling tab stays untouched.
      uiStore.closeCleanupModal()
      await nextTick()
      schemaStore.clearScopeCleanupUncertain(connId, 'app_db', 'public')
      seedPgCatalogScope(schemaStore, connId, 'app_db', 'public', {
        views: [{ name: 'v1', oid: 201 }],
        schemas: ['public', 'other_sch'],
      })
      const viewTab = makeBrowseTab('b-v1', 'app_db', 'public', 'v1')
      const unrelatedSameDb = makeBrowseTab('b-unrel', 'app_db', 'public', 'unrelated')
      wsStore.tabs = [viewTab, unrelatedSameDb]

      vi.spyOn(api, 'previewCleanup').mockResolvedValueOnce({
        action: CleanupAction.CleanupActionDrop,
        engine: EngineType.EnginePostgres,
        targetSnapshot: makeSnapshot({ connectionId: connId }),
        planAtomicity: DDLAtomicity.AtomicitySingleStmt,
        steps: [{ index: 0, targets: ['v1'], title: '删除视图 v1', sql: 'DROP VIEW "public"."v1" RESTRICT' }],
        mayAffectOtherTables: false,
        confirmTarget: 'app_db',
      })
      vi.spyOn(api, 'dropObjects').mockRejectedValueOnce({
        code: ErrorCode.ErrInternal,
        message: 'IPC lost on drop',
        retrySafe: false,
      })

      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionDrop,
        connectionId: connId,
        database: 'app_db',
        schema: 'public',
        objects: [{ kind: ObjectKind.ObjectView, name: 'v1' }],
      })
      await flushPromises()
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
      await nextTick()

      expect(viewTab.staleConnectionNotice).toContain('v1')
      expect(viewTab.droppedNotice).toBe('')
      expect(unrelatedSameDb.staleConnectionNotice).toBe('')
    } finally {
      uiStore.closeCleanupModal()
      modal.unmount()
    }
  })

  it('CodeRabbit r6 #1: late uncertain cleanup error after target database eviction never overwrites recreated DB caches or browse tabs', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const wsStore = useWorkspaceStore()
    const connId = 'pg-r6-dbevict'
    connStore.connections = [
      makeConn({ id: connId, name: 'pg-r6-dbevict', driver: EngineType.EnginePostgres, envColor: 'green' }),
    ]
    connStore.activeMap[connId] = makeConnectResult({ connectionId: connId, currentDb: 'app_db' })
    seedPgCatalogScope(schemaStore, connId, 'app_db', 'public', {
      tables: [{ name: 't1', oid: 1001 }],
      schemas: ['public', 'dependent'],
    })
    seedPgCatalogScope(schemaStore, connId, 'app_db', 'dependent', {
      views: [{ name: 'v_dep', oid: 2001 }],
      schemas: ['public', 'dependent'],
    })

    vi.spyOn(api, 'previewCleanup').mockResolvedValueOnce({
      action: CleanupAction.CleanupActionTruncate,
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: connId }),
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      steps: [{ index: 0, targets: ['t1'], title: '清空 t1', sql: 'TRUNCATE TABLE "public"."t1"' }],
      mayAffectOtherTables: true,
      confirmTarget: 'app_db',
    })
    let rejectTruncate!: (err: unknown) => void
    vi.spyOn(api, 'truncateTables').mockImplementationOnce(
      () =>
        new Promise((_resolve, reject) => {
          rejectTruncate = reject
        }),
    )

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    try {
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: 'public',
        tables: ['t1'],
      })
      await flushPromises()

      const oldDbEvictSeq = schemaStore.getDatabaseEvictSeq(connId, 'app_db')
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await nextTick()

      // Another tab drops app_db (evictDatabaseCache bumps dbEvictSeq WITHOUT advancing connEpoch),
      // and app_db is later recreated with fresh catalog and a new browse tab.
      schemaStore.evictDatabaseCache(connId, 'app_db')
      expect(schemaStore.getDatabaseEvictSeq(connId, 'app_db')).toBeGreaterThan(oldDbEvictSeq)

      seedPgCatalogScope(schemaStore, connId, 'app_db', 'public', {
        tables: [{ name: 't1', oid: 7777 }],
        schemas: ['public', 'dependent'],
      })
      seedPgCatalogScope(schemaStore, connId, 'app_db', 'dependent', {
        views: [{ name: 'v_dep', oid: 7778 }],
        schemas: ['public', 'dependent'],
      })
      const pubKey = schemaStore.objKey(connId, 'app_db', 'public')
      const depKey = schemaStore.objKey(connId, 'app_db', 'dependent')
      schemaStore.catalogMap[pubKey] = { database: 'app_db', schema: 'public', tables: { t1: ['id'] } }
      const recreatedTab = {
        id: 'b-recreated-db',
        kind: 'browse' as const,
        title: 'public.t1',
        connectionId: connId,
        database: 'app_db',
        schema: 'public',
        table: 't1',
        page: 1,
        pageSize: 50,
        sortColumn: '',
        sortDir: '' as const,
        filterInput: '',
        appliedFilterWhere: '',
        loading: false,
        showExecutedSql: false,
        response: null,
        tableDetail: null,
        tableDetailError: '',
        loadedConnEpoch: connStore.getConnectionEpoch(connId),
        staleConnectionNotice: '',
        error: null,
      }
      wsStore.tabs = [recreatedTab]

      rejectTruncate({ code: ErrorCode.ErrInternal, message: 'old db transport closed', retrySafe: false })
      await flushPromises()
      await nextTick()

      expect(schemaStore.getScopeCleanupUncertain(connId, 'app_db', 'public')).toBeNull()
      expect(schemaStore.objectsMap[pubKey]?.loaded).toBe(true)
      expect(schemaStore.objectsMap[pubKey]?.tables[0]?.oid).toBe(7777)
      expect(schemaStore.catalogMap[pubKey]).toBeDefined()
      expect(schemaStore.objectsMap[depKey]?.loaded).toBe(true)
      expect(recreatedTab.staleConnectionNotice).toBe('')

      // Direct store guard also rejects stale expectedDbEvictSeq.
      const wrote = schemaStore.markScopeCleanupUncertain(
        connId,
        'app_db',
        'public',
        { reason: 'stale db', targets: ['t1'] },
        connStore.getConnectionEpoch(connId),
        oldDbEvictSeq,
      )
      expect(wrote).toBe(false)
      expect(schemaStore.getScopeCleanupUncertain(connId, 'app_db', 'public')).toBeNull()
    } finally {
      uiStore.closeCleanupModal()
      modal.unmount()
    }
  })

  it('CodeRabbit r6 #2: uncertain cleanup with empty request database scopes browse-tab staleness strictly to effectiveDb', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const wsStore = useWorkspaceStore()
    const connId = 'pg-r6-effdb'
    connStore.connections = [
      makeConn({ id: connId, name: 'pg-r6-effdb', driver: EngineType.EnginePostgres, envColor: 'green' }),
    ]
    connStore.activeMap[connId] = makeConnectResult({ connectionId: connId, currentDb: 'app_db' })
    seedPgCatalogScope(schemaStore, connId, 'app_db', 'public', {
      tables: [{ name: 't1', oid: 501 }],
      schemas: ['public'],
    })

    const appTab = {
      id: 'b-app-t1',
      kind: 'browse' as const,
      title: 'public.t1',
      connectionId: connId,
      database: 'app_db',
      schema: 'public',
      table: 't1',
      page: 1,
      pageSize: 50,
      sortColumn: '',
      sortDir: '' as const,
      filterInput: '',
      appliedFilterWhere: '',
      loading: false,
      showExecutedSql: false,
      response: null,
      tableDetail: null,
      tableDetailError: '',
      loadedConnEpoch: 0,
      staleConnectionNotice: '',
      droppedNotice: '',
      error: null,
    }
    const otherDbTab = {
      ...appTab,
      id: 'b-other-t1',
      database: 'other_db',
    }
    wsStore.tabs = [appTab, otherDbTab]

    vi.spyOn(api, 'previewCleanup').mockResolvedValueOnce({
      action: CleanupAction.CleanupActionTruncate,
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: connId, database: 'app_db' }),
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      steps: [{ index: 0, targets: ['t1'], title: '清空 t1', sql: 'TRUNCATE TABLE "public"."t1"' }],
      mayAffectOtherTables: true,
      confirmTarget: 'app_db',
    })
    vi.spyOn(api, 'truncateTables').mockRejectedValueOnce({
      code: ErrorCode.ErrInternal,
      message: 'IPC lost with empty req db',
      retrySafe: false,
    })

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    try {
      // Open modal with empty database string (relying on activeMap default DB 'app_db').
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: '',
        schema: 'public',
        tables: ['t1'],
      })
      await flushPromises()
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
      await nextTick()

      expect(appTab.staleConnectionNotice).toContain('t1')
      expect(otherDbTab.staleConnectionNotice).toBe('')
    } finally {
      uiStore.closeCleanupModal()
      modal.unmount()
    }
  })

  it('CodeRabbit r7 #2: SSH retry is blocked and modal invalidated when MySQL target database is evicted and recreated during credential prompt', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const connId = 'my-r7-ssh-evict'
    connStore.connections = [
      makeConn({ id: connId, name: 'my-r7-ssh-evict', driver: EngineType.EngineMySQL, envColor: 'green' }),
    ]
    connStore.activeMap[connId] = makeConnectResult({
      connectionId: connId,
      detectedType: EngineType.EngineMySQL,
      currentDb: 'app_db',
      capabilities: {
        ...makeConnectResult().capabilities,
        hasDatabases: true,
        hasSchemas: false,
        switchDbReconnects: false,
        ddlTransactional: false,
      },
    })
    const oKey = schemaStore.objKey(connId, 'app_db', '')
    schemaStore.objectsMap[oKey] = {
      tables: [{ database: 'app_db', name: 't1', comment: '', estimatedRows: 0 }],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }

    vi.spyOn(api, 'previewCleanup').mockResolvedValueOnce({
      action: CleanupAction.CleanupActionTruncate,
      engine: EngineType.EngineMySQL,
      targetSnapshot: makeSnapshot({ connectionId: connId, engine: EngineType.EngineMySQL, database: 'app_db', schema: '' }),
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      steps: [{ index: 0, targets: ['t1'], title: '清空 t1', sql: 'TRUNCATE TABLE `app_db`.`t1`' }],
      confirmTarget: 'app_db',
    })
    vi.spyOn(api, 'truncateTables').mockRejectedValueOnce({
      code: ErrorCode.ErrAuthFailed,
      message: '需要 SSH 密码',
      retrySafe: true,
      sshAuthPrompt: { connectionId: connId, hostPort: '127.0.0.1:22', username: 'ops', authMethod: 'password' },
    })
    const truncSSH = vi.spyOn(api, 'truncateTablesWithSSHSecret')

    const modal = mount(
      {
        components: { CleanupConfirmModal, SSHSecretModal },
        template: '<div><CleanupConfirmModal /><SSHSecretModal /></div>',
      },
      { global: { stubs: { teleport: true } } },
    )
    try {
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: '',
        tables: ['t1'],
      })
      await flushPromises()
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
      await nextTick()

      // While SSH modal is open, app_db is dropped and recreated with a fresh table also named t1
      // (connEpoch unchanged, MySQL has no OID so name+kind matches).
      schemaStore.evictDatabaseCache(connId, 'app_db')
      schemaStore.objectsMap[oKey] = {
        tables: [{ database: 'app_db', name: 't1', comment: 'recreated', estimatedRows: 0 }],
        views: [],
        sequences: [],
        loaded: true,
        loading: false,
      }

      await modal.find('[data-testid="ssh-secret-input"]').setValue('secret')
      await modal.findComponent(SSHSecretModal).find('form').trigger('submit')
      await flushPromises()
      await nextTick()

      expect(truncSSH).not.toHaveBeenCalled()
      expect(modal.find('[data-testid="cleanup-catalog-invalidated-banner"]').exists()).toBe(true)
      expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    } finally {
      uiStore.closeCleanupModal()
      modal.unmount()
    }
  })

  it('CodeRabbit r7 #4 & #5: obsolete cleanup rejection after PG schema replacement or DB eviction never offers acknowledgment and preserves replacement state', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const wsStore = useWorkspaceStore()
    const connId = 'pg-r7-schema-replace'
    connStore.connections = [
      makeConn({ id: connId, name: 'pg-r7-schema-replace', driver: EngineType.EnginePostgres, envColor: 'green' }),
    ]
    connStore.activeMap[connId] = makeConnectResult({ connectionId: connId, currentDb: 'app_db' })
    seedPgCatalogScope(schemaStore, connId, 'app_db', 'analytics', {
      tables: [{ name: 't1', oid: 4001 }],
      schemas: ['public', 'analytics'],
      schemaOid: 2200,
    })

    vi.spyOn(api, 'previewCleanup').mockResolvedValueOnce({
      action: CleanupAction.CleanupActionTruncate,
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: connId, database: 'app_db', schema: 'analytics' }),
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      steps: [{ index: 0, targets: ['t1'], title: '清空 t1', sql: 'TRUNCATE TABLE "analytics"."t1"' }],
      mayAffectOtherTables: true,
      confirmTarget: 'app_db',
    })
    let rejectTruncate!: (err: unknown) => void
    vi.spyOn(api, 'truncateTables').mockImplementationOnce(
      () =>
        new Promise((_resolve, reject) => {
          rejectTruncate = reject
        }),
    )

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    try {
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: 'analytics',
        tables: ['t1'],
      })
      await flushPromises()

      const oldSchemaVer = schemaStore.getSchemaInvalidationVer(connId, 'app_db', 'analytics')
      const oldConnEpoch = connStore.getConnectionEpoch(connId)
      const oldDbEvictSeq = schemaStore.getDatabaseEvictSeq(connId, 'app_db')

      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await nextTick()

      // While RPC is pending, PG schema 'analytics' is dropped and recreated with a NEW pg_namespace.oid (2299)
      // without changing connEpoch or dbEvictSeq.
      vi.spyOn(api, 'listSchemaInfos').mockResolvedValueOnce(
        makeSchemaInfos(['public', 'analytics'], { public: 2201, analytics: 2299 }),
      )
      await schemaStore.loadSchemas(connId, 'app_db', true)
      expect(schemaStore.getSchemaInvalidationVer(connId, 'app_db', 'analytics')).toBeGreaterThan(oldSchemaVer)
      expect(connStore.getConnectionEpoch(connId)).toBe(oldConnEpoch)
      expect(schemaStore.getDatabaseEvictSeq(connId, 'app_db')).toBe(oldDbEvictSeq)

      // Fresh catalog and browse tab are loaded under the replacement 'analytics' schema.
      const anaKey = schemaStore.objKey(connId, 'app_db', 'analytics')
      schemaStore.objectsMap[anaKey] = {
        tables: [{ database: 'app_db', name: 't1', comment: '', estimatedRows: 0, oid: 8888 }],
        views: [],
        sequences: [],
        loaded: true,
        loading: false,
      }
      schemaStore.catalogMap[anaKey] = { database: 'app_db', schema: 'analytics', tables: { t1: ['id'] } }
      const replacementTab = {
        id: 'b-ana-new',
        kind: 'browse' as const,
        title: 'analytics.t1',
        connectionId: connId,
        database: 'app_db',
        schema: 'analytics',
        table: 't1',
        page: 1,
        pageSize: 50,
        sortColumn: '',
        sortDir: '' as const,
        filterInput: '',
        appliedFilterWhere: '',
        loading: false,
        showExecutedSql: false,
        response: null,
        tableDetail: null,
        tableDetailError: '',
        loadedConnEpoch: oldConnEpoch,
        staleConnectionNotice: '',
        error: null,
      }
      wsStore.tabs = [replacementTab]

      // Old RPC now rejects with ErrInternal.
      rejectTruncate({ code: ErrorCode.ErrInternal, message: 'old schema rpc lost', retrySafe: false })
      await flushPromises()
      await nextTick()

      // Must NOT pollute replacement schema state AND must NOT offer acknowledgment button in obsolete modal!
      expect(schemaStore.getScopeCleanupUncertain(connId, 'app_db', 'analytics')).toBeNull()
      expect(schemaStore.objectsMap[anaKey]?.loaded).toBe(true)
      expect(schemaStore.objectsMap[anaKey]?.tables[0]?.oid).toBe(8888)
      expect(schemaStore.catalogMap[anaKey]).toBeDefined()
      expect(replacementTab.staleConnectionNotice).toBe('')
      expect(modal.find('[data-testid="cleanup-ack-uncertain-btn"]').exists()).toBe(false)
      expect(modal.find('[data-testid="cleanup-catalog-invalidated-banner"]').exists()).toBe(true)
      expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(true)

      // Direct store guard rejects stale expectedSchemaInvalidationVer and stale expectedSchemaOid.
      expect(
        schemaStore.markScopeCleanupUncertain(
          connId,
          'app_db',
          'analytics',
          { reason: 'stale ver', targets: ['t1'] },
          oldConnEpoch,
          oldDbEvictSeq,
          oldSchemaVer,
        ),
      ).toBe(false)
      expect(
        schemaStore.markScopeCleanupUncertain(
          connId,
          'app_db',
          'analytics',
          { reason: 'stale oid', targets: ['t1'] },
          oldConnEpoch,
          oldDbEvictSeq,
          schemaStore.getSchemaInvalidationVer(connId, 'app_db', 'analytics'),
          2200,
        ),
      ).toBe(false)
    } finally {
      uiStore.closeCleanupModal()
      modal.unmount()
    }
  })

  it('CodeRabbit r8 #1: post-rejection PG schema replacement invalidates local uncertain banner and hides acknowledgment button', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const connId = 'pg-r8-1'

    connStore.connections = [makeConn({ id: connId, name: 'PG R8 #1', driver: EngineType.EnginePostgres, envColor: 'green' })]
    connStore.activeMap[connId] = makeConnectResult({ connectionId: connId, currentDb: 'app_db' })
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValueOnce(
      makeSchemaInfos(['public', 'analytics'], { public: 3101, analytics: 3100 }),
    )
    await schemaStore.loadSchemas(connId, 'app_db', true)
    const anaKey = schemaStore.objKey(connId, 'app_db', 'analytics')
    schemaStore.objectsMap[anaKey] = {
      tables: [{ database: 'app_db', name: 't1', comment: '', estimatedRows: 0, oid: 7001 }],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }

    vi.spyOn(api, 'previewCleanup').mockResolvedValue({
      action: CleanupAction.CleanupActionTruncate,
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: connId, database: 'app_db', schema: 'analytics' }),
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      steps: [{ index: 0, targets: ['t1'], title: '清空 t1', sql: 'TRUNCATE TABLE "analytics"."t1"' }],
      confirmTarget: 'app_db',
    })
    const truncSpy = vi.spyOn(api, 'truncateTables').mockRejectedValueOnce({
      code: ErrorCode.ErrInternal,
      message: 'transport lost before schema replaced',
      retrySafe: false,
    })

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    try {
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: 'analytics',
        tables: ['t1'],
      })
      await flushPromises()

      // 1. Cleanup rejects BEFORE analytics is replaced -> local uncertain banner + ack button shown.
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
      await nextTick()
      expect(truncSpy).toHaveBeenCalledTimes(1)
      expect(modal.find('[data-testid="cleanup-exec-uncertain-banner"]').exists()).toBe(true)
      expect(modal.find('[data-testid="cleanup-ack-uncertain-btn"]').exists()).toBe(true)

      // 2. Now analytics is dropped & recreated with a new OID (3199) and replacement t1 (oid 9001).
      vi.spyOn(api, 'listSchemaInfos').mockResolvedValueOnce(
        makeSchemaInfos(['public', 'analytics'], { public: 3101, analytics: 3199 }),
      )
      await schemaStore.loadSchemas(connId, 'app_db', true)
      schemaStore.objectsMap[anaKey] = {
        tables: [{ database: 'app_db', name: 't1', comment: '', estimatedRows: 0, oid: 9001 }],
        views: [],
        sequences: [],
        loaded: true,
        loading: false,
      }
      await flushPromises()
      await nextTick()

      // Local uncertain banner & ack button MUST vanish, replaced by catalog-invalidated banner,
      // and confirm MUST stay disabled so the old dialog cannot adopt replacement entities.
      expect(modal.find('[data-testid="cleanup-ack-uncertain-btn"]').exists()).toBe(false)
      expect(modal.find('[data-testid="cleanup-exec-uncertain-banner"]').exists()).toBe(false)
      expect(modal.find('[data-testid="cleanup-catalog-invalidated-banner"]').exists()).toBe(true)
      expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    } finally {
      uiStore.closeCleanupModal()
      modal.unmount()
    }
  })

  it('CodeRabbit r8 #2: MySQL table replacement during SSH prompt invalidates preview on cancel so next Confirm issues no RPC', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const connId = 'my-r8-2'

    connStore.connections = [makeConn({ id: connId, name: 'MySQL R8 #2', driver: EngineType.EngineMySQL, envColor: 'green' })]
    connStore.activeMap[connId] = makeConnectResult({
      connectionId: connId,
      detectedType: EngineType.EngineMySQL,
      currentDb: 'app_db',
      capabilities: {
        ...makeConnectResult().capabilities,
        hasDatabases: true,
        hasSchemas: false,
        switchDbReconnects: false,
        ddlTransactional: false,
      },
    })
    const objKey = schemaStore.objKey(connId, 'app_db', '')
    schemaStore.objectsMap[objKey] = {
      tables: [{ database: 'app_db', name: 't1', comment: '', estimatedRows: 0 }],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }

    vi.spyOn(api, 'previewCleanup').mockResolvedValue({
      action: CleanupAction.CleanupActionTruncate,
      engine: EngineType.EngineMySQL,
      targetSnapshot: makeSnapshot({ connectionId: connId, engine: EngineType.EngineMySQL, database: 'app_db', schema: '' }),
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      steps: [{ index: 0, targets: ['t1'], title: '清空 t1', sql: 'TRUNCATE TABLE `app_db`.`t1`' }],
      confirmTarget: 'app_db',
    })
    const truncSpy = vi.spyOn(api, 'truncateTables').mockRejectedValue({
      code: ErrorCode.ErrAuthFailed,
      message: '需要 SSH 密码',
      retrySafe: true,
      sshAuthPrompt: { connectionId: connId, hostPort: '127.0.0.1:22', username: 'ops', authMethod: 'password' },
    })
    const truncSshSpy = vi.spyOn(api, 'truncateTablesWithSSHSecret')

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    try {
      // Sub-case A: Table t1 is dropped (disappears from objectsMap) and recreated while SSH prompt is open
      // without evicting the entire database; user cancels SSH prompt and clicks Confirm without reopening.
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: '',
        tables: ['t1'],
      })
      await flushPromises()

      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
      await nextTick()
      expect(truncSpy).toHaveBeenCalledTimes(1)
      expect(uiStore.cleanupExecuting).toBe(true)
      expect(uiStore.sshSecretPrompt).not.toBeNull()

      // Replace t1 while SSH prompt is open (first absent, then recreated with same name & kind).
      schemaStore.objectsMap[objKey] = {
        tables: [],
        views: [],
        sequences: [],
        loaded: true,
        loading: false,
      }
      await nextTick()
      schemaStore.objectsMap[objKey] = {
        tables: [{ database: 'app_db', name: 't1', comment: 'recreated', estimatedRows: 0 }],
        views: [],
        sequences: [],
        loaded: true,
        loading: false,
      }
      await nextTick()

      // Cancel SSH prompt.
      uiStore.resolveSSHSecret(null)
      await flushPromises()
      await nextTick()

      expect(uiStore.cleanupExecuting).toBe(false)
      expect(modal.find('[data-testid="cleanup-catalog-invalidated-banner"]').exists()).toBe(true)
      expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(true)
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
      expect(truncSpy).toHaveBeenCalledTimes(1)
      expect(truncSshSpy).not.toHaveBeenCalled()

      // Sub-case B: Database evicted & recreated with same table during SSH prompt, then SSH canceled.
      uiStore.closeCleanupModal()
      await nextTick()
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: '',
        tables: ['t1'],
      })
      await flushPromises()

      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
      await nextTick()
      expect(truncSpy).toHaveBeenCalledTimes(2)
      expect(uiStore.sshSecretPrompt).not.toBeNull()

      schemaStore.evictDatabaseCache(connId, 'app_db')
      schemaStore.objectsMap[objKey] = {
        tables: [{ database: 'app_db', name: 't1', comment: 'db-recreated', estimatedRows: 0 }],
        views: [],
        sequences: [],
        loaded: true,
        loading: false,
      }
      await nextTick()

      uiStore.resolveSSHSecret(null)
      await flushPromises()
      await nextTick()

      expect(modal.find('[data-testid="cleanup-catalog-invalidated-banner"]').exists()).toBe(true)
      expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(true)
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
      expect(truncSpy).toHaveBeenCalledTimes(2)
      expect(truncSshSpy).not.toHaveBeenCalled()
    } finally {
      uiStore.resolveSSHSecret(null)
      uiStore.closeCleanupModal()
      modal.unmount()
    }
  })

  it('CodeRabbit r8 #3: successful DROP CASCADE still invalidates sibling schema caches when target schema was replaced in flight', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const connId = 'pg-r8-3'

    connStore.connections = [makeConn({ id: connId, name: 'PG R8 #3', driver: EngineType.EnginePostgres, envColor: 'green' })]
    connStore.activeMap[connId] = makeConnectResult({ connectionId: connId, currentDb: 'app_db' })
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValueOnce(
      makeSchemaInfos(['public', 'analytics'], { public: 4101, analytics: 4100 }),
    )
    await schemaStore.loadSchemas(connId, 'app_db', true)
    const anaKey = schemaStore.objKey(connId, 'app_db', 'analytics')
    const pubKey = schemaStore.objKey(connId, 'app_db', 'public')
    schemaStore.objectsMap[anaKey] = {
      tables: [{ database: 'app_db', name: 't1', comment: '', estimatedRows: 0, oid: 7101 }],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }
    schemaStore.objectsMap[pubKey] = {
      tables: [],
      views: [{ database: 'app_db', name: 'v', kind: 'view', comment: '', oid: 7102 }],
      sequences: [],
      loaded: true,
      loading: false,
    }
    schemaStore.catalogMap[pubKey] = { database: 'app_db', schema: 'public', tables: { v: ['id'] } }

    vi.spyOn(api, 'previewCleanup').mockImplementation(async (req) => ({
      action: CleanupAction.CleanupActionDrop,
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: connId, database: 'app_db', schema: 'analytics' }),
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      mayAffectOtherTables: Boolean(req.cascade),
      steps: [
        {
          index: 0,
          targets: ['t1'],
          title: '删除 t1',
          sql: req.cascade ? 'DROP TABLE "analytics"."t1" CASCADE' : 'DROP TABLE "analytics"."t1" RESTRICT',
        },
      ],
      confirmTarget: 'app_db',
    }))

    let resolveDrop!: (report: MigrationReport) => void
    const dropSpy = vi.spyOn(api, 'dropObjects').mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveDrop = resolve
        }),
    )

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    try {
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionDrop,
        connectionId: connId,
        database: 'app_db',
        schema: 'analytics',
        objects: [{ kind: ObjectKind.ObjectTable, name: 't1' }],
      })
      await flushPromises()

      // CodeRabbit r9 #4: enable CASCADE in modal, wait for updated preview, and assert cascade: true on dispatch.
      await modal.find('[data-testid="cleanup-opt-cascade"]').setValue(true)
      await flushPromises()
      await nextTick()

      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await nextTick()
      expect(dropSpy).toHaveBeenCalledTimes(1)
      expect(dropSpy).toHaveBeenCalledWith(expect.objectContaining({ cascade: true }))

      // Target schema analytics is replaced (OID 4100 -> 4199) while DROP CASCADE is in flight;
      // connEpoch and dbEvictSeq stay unchanged. Replacement analytics caches are loaded.
      vi.spyOn(api, 'listSchemaInfos').mockResolvedValueOnce(
        makeSchemaInfos(['public', 'analytics'], { public: 4101, analytics: 4199 }),
      )
      await schemaStore.loadSchemas(connId, 'app_db', true)
      schemaStore.objectsMap[anaKey] = {
        tables: [{ database: 'app_db', name: 't1', comment: 'new-schema', estimatedRows: 0, oid: 8199 }],
        views: [],
        sequences: [],
        loaded: true,
        loading: false,
      }
      schemaStore.catalogMap[anaKey] = { database: 'app_db', schema: 'analytics', tables: { t1: ['id'] } }

      // DROP CASCADE report arrives as succeeded with mayAffectOtherTables=true.
      resolveDrop({
        action: CleanupAction.CleanupActionDrop,
        planAtomicity: DDLAtomicity.AtomicityTransactional,
        overallStatus: 'succeeded',
        requireInspectDdl: false,
        succeededCount: 1,
        failedCount: 0,
        unknownCount: 0,
        mayAffectOtherTables: true,
        stepResults: [
          {
            index: 0,
            title: '删除 t1',
            targets: ['t1'],
            sql: 'DROP TABLE "analytics"."t1" CASCADE',
            outcome: StepOutcome.StepApplied,
          },
        ],
      })
      await flushPromises()
      await nextTick()

      // Sibling public caches MUST be invalidated so dropped dependent public.v does not linger,
      // while replacement analytics caches remain completely intact.
      expect(schemaStore.objectsMap[pubKey]).toBeUndefined()
      expect(schemaStore.catalogMap[pubKey]).toBeUndefined()
      expect(schemaStore.objectsMap[anaKey]?.tables[0]?.oid).toBe(8199)
      expect(schemaStore.catalogMap[anaKey]).toBeDefined()
    } finally {
      uiStore.closeCleanupModal()
      modal.unmount()
    }
  })

  it('CodeRabbit r9 #1: persists scope uncertainty even when target was temporarily absent during pending PG cleanup while still invalidating the old dialog', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const connId = 'pg-r9-1'

    connStore.connections = [makeConn({ id: connId, name: 'PG R9 #1', driver: EngineType.EnginePostgres, envColor: 'green' })]
    connStore.activeMap[connId] = makeConnectResult({ connectionId: connId, currentDb: 'app_db' })
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValueOnce(
      makeSchemaInfos(['public', 'analytics'], { public: 5101, analytics: 5100 }),
    )
    await schemaStore.loadSchemas(connId, 'app_db', true)
    const anaKey = schemaStore.objKey(connId, 'app_db', 'analytics')
    schemaStore.objectsMap[anaKey] = {
      tables: [{ database: 'app_db', name: 't1', comment: '', estimatedRows: 0, oid: 7501 }],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }

    vi.spyOn(api, 'previewCleanup').mockResolvedValue({
      action: CleanupAction.CleanupActionTruncate,
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: connId, database: 'app_db', schema: 'analytics' }),
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      steps: [{ index: 0, targets: ['t1'], title: '清空 t1', sql: 'TRUNCATE TABLE "analytics"."t1"' }],
      confirmTarget: 'app_db',
    })
    let rejectTruncate!: (err: unknown) => void
    vi.spyOn(api, 'truncateTables').mockImplementationOnce(
      () =>
        new Promise((_resolve, reject) => {
          rejectTruncate = reject
        }),
    )

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    try {
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: 'analytics',
        tables: ['t1'],
      })
      await flushPromises()

      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await nextTick()

      // While truncate is pending, catalog refresh observes t1 temporarily renamed to t1_tmp
      // WITHOUT replacing the database or schema -> records pendingExecInvalidationReason.
      schemaStore.objectsMap[anaKey] = {
        tables: [{ database: 'app_db', name: 't1_tmp', comment: '', estimatedRows: 0, oid: 7501 }],
        views: [],
        sequences: [],
        loaded: true,
        loading: false,
      }
      await nextTick()

      // Pending truncate rejects with ErrInternal.
      rejectTruncate({ code: ErrorCode.ErrInternal, message: 'ipc dropped during temp rename', retrySafe: false })
      await flushPromises()
      await nextTick()

      // 1. Store uncertainty notice MUST be persisted (scope itself was NOT replaced).
      expect(schemaStore.getScopeCleanupUncertain(connId, 'app_db', 'analytics')).not.toBeNull()
      // 2. Old dialog MUST be invalidated and hide the acknowledgment button.
      expect(modal.find('[data-testid="cleanup-catalog-invalidated-banner"]').exists()).toBe(true)
      expect(modal.find('[data-testid="cleanup-ack-uncertain-btn"]').exists()).toBe(false)
      expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(true)

      // 3. Even if original table returns under t1 (same OID 7501), closing & reopening MUST still
      // require acknowledging the persisted uncertainty before confirming cleanup again!
      schemaStore.objectsMap[anaKey] = {
        tables: [{ database: 'app_db', name: 't1', comment: '', estimatedRows: 0, oid: 7501 }],
        views: [],
        sequences: [],
        loaded: true,
        loading: false,
      }
      uiStore.closeCleanupModal()
      await nextTick()
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: 'analytics',
        tables: ['t1'],
      })
      await flushPromises()
      await nextTick()

      expect(modal.find('[data-testid="cleanup-exec-uncertain-banner"]').exists()).toBe(true)
      expect(modal.find('[data-testid="cleanup-ack-uncertain-btn"]').exists()).toBe(true)
      expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    } finally {
      uiStore.closeCleanupModal()
      modal.unmount()
    }
  })

  it('CodeRabbit r9 #2: observed absence of MySQL target in loaded catalog during uncertain state blocks acknowledgment even after same-name replacement', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const connId = 'my-r9-2'

    connStore.connections = [makeConn({ id: connId, name: 'MySQL R9 #2', driver: EngineType.EngineMySQL, envColor: 'green' })]
    connStore.activeMap[connId] = makeConnectResult({
      connectionId: connId,
      detectedType: EngineType.EngineMySQL,
      currentDb: 'app_db',
      capabilities: {
        ...makeConnectResult().capabilities,
        hasDatabases: true,
        hasSchemas: false,
        switchDbReconnects: false,
        ddlTransactional: false,
      },
    })
    const oKey = schemaStore.objKey(connId, 'app_db', '')
    schemaStore.objectsMap[oKey] = {
      tables: [{ database: 'app_db', name: 't1', comment: '', estimatedRows: 0 }],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }

    vi.spyOn(api, 'previewCleanup').mockResolvedValue({
      action: CleanupAction.CleanupActionTruncate,
      engine: EngineType.EngineMySQL,
      targetSnapshot: makeSnapshot({ connectionId: connId, engine: EngineType.EngineMySQL, database: 'app_db', schema: '' }),
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      steps: [{ index: 0, targets: ['t1'], title: '清空 t1', sql: 'TRUNCATE TABLE `app_db`.`t1`' }],
      confirmTarget: 'app_db',
    })
    const truncSpy = vi.spyOn(api, 'truncateTables')

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    try {
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: '',
        tables: ['t1'],
      })
      await flushPromises()

      // Sub-case A: Target remains present in refreshed catalog -> acknowledgment stays available & works!
      truncSpy.mockRejectedValueOnce({ code: ErrorCode.ErrInternal, message: 'lost #1', retrySafe: false })
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
      await nextTick()
      expect(modal.find('[data-testid="cleanup-ack-uncertain-btn"]').exists()).toBe(true)

      schemaStore.objectsMap[oKey] = {
        tables: [{ database: 'app_db', name: 't1', comment: 'still-there', estimatedRows: 0 }],
        views: [],
        sequences: [],
        loaded: true,
        loading: false,
      }
      await nextTick()
      expect(modal.find('[data-testid="cleanup-ack-uncertain-btn"]').exists()).toBe(true)
      await modal.find('[data-testid="cleanup-ack-uncertain-btn"]').trigger('click')
      await flushPromises()
      await nextTick()
      expect(modal.find('[data-testid="cleanup-exec-uncertain-banner"]').exists()).toBe(false)
      expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(false)

      // Sub-case B: Target is observed ABSENT in a loaded catalog during uncertain state, then a
      // same-name/same-kind replacement table appears -> dialog MUST invalidate and block acknowledgment!
      truncSpy.mockRejectedValueOnce({ code: ErrorCode.ErrInternal, message: 'lost #2', retrySafe: false })
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
      await nextTick()
      expect(modal.find('[data-testid="cleanup-ack-uncertain-btn"]').exists()).toBe(true)

      // First loaded list observes t1 absent.
      schemaStore.objectsMap[oKey] = {
        tables: [],
        views: [],
        sequences: [],
        loaded: true,
        loading: false,
      }
      await nextTick()
      // Later loaded list has a brand-new same-name, same-kind replacement t1.
      schemaStore.objectsMap[oKey] = {
        tables: [{ database: 'app_db', name: 't1', comment: 'replacement', estimatedRows: 0 }],
        views: [],
        sequences: [],
        loaded: true,
        loading: false,
      }
      await nextTick()

      expect(modal.find('[data-testid="cleanup-ack-uncertain-btn"]').exists()).toBe(false)
      expect(modal.find('[data-testid="cleanup-catalog-invalidated-banner"]').exists()).toBe(true)
      expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(true)
      // Store uncertainty gate stays persisted until user re-selects and acknowledges in a fresh dialog.
      expect(schemaStore.getScopeCleanupUncertain(connId, 'app_db', '')).not.toBeNull()
    } finally {
      uiStore.closeCleanupModal()
      modal.unmount()
    }
  })

  it('CodeRabbit r9 arch: TRUNCATE CASCADE marks sibling-schema browse tabs stale without touching replacement target-schema tabs when initiating schema is replaced', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const wsStore = useWorkspaceStore()
    const connId = 'pg-r9-arch'

    connStore.connections = [makeConn({ id: connId, name: 'PG R9 Arch', driver: EngineType.EnginePostgres, envColor: 'green' })]
    connStore.activeMap[connId] = makeConnectResult({ connectionId: connId, currentDb: 'app_db' })
    const anaKey = schemaStore.objKey(connId, 'app_db', 'analytics')

    const makeBrowseTab = (id: string, schema: string, table: string, epoch: number) => ({
      id,
      kind: 'browse' as const,
      title: `${schema}.${table}`,
      connectionId: connId,
      database: 'app_db',
      schema,
      table,
      page: 1,
      pageSize: 50,
      sortColumn: '',
      sortDir: '' as const,
      filterInput: '',
      appliedFilterWhere: '',
      loading: false,
      showExecutedSql: false,
      response: null,
      tableDetail: null,
      tableDetailError: '',
      loadedConnEpoch: epoch,
      staleConnectionNotice: '',
      error: null,
    })

    vi.spyOn(api, 'previewCleanup').mockImplementation(async (req) => ({
      action: CleanupAction.CleanupActionTruncate,
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: connId, database: 'app_db', schema: 'analytics' }),
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      mayAffectOtherTables: Boolean(req.cascade),
      steps: [
        {
          index: 0,
          targets: ['t1'],
          title: '清空 t1',
          sql: req.cascade ? 'TRUNCATE TABLE "analytics"."t1" CASCADE' : 'TRUNCATE TABLE "analytics"."t1" RESTRICT',
        },
      ],
      confirmTarget: 'app_db',
    }))

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    try {
      // Sub-case 1: TRUNCATE CASCADE completes after analytics schema was replaced.
      vi.spyOn(api, 'listSchemaInfos').mockResolvedValueOnce(
        makeSchemaInfos(['public', 'analytics'], { public: 6101, analytics: 6100 }),
      )
      await schemaStore.loadSchemas(connId, 'app_db', true)
      schemaStore.objectsMap[anaKey] = {
        tables: [{ database: 'app_db', name: 't1', comment: '', estimatedRows: 0, oid: 7601 }],
        views: [],
        sequences: [],
        loaded: true,
        loading: false,
      }

      let resolveTrunc!: (report: MigrationReport) => void
      const truncSpy = vi.spyOn(api, 'truncateTables').mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveTrunc = resolve
          }),
      )

      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: 'analytics',
        tables: ['t1'],
      })
      await flushPromises()
      await modal.find('[data-testid="cleanup-opt-cascade"]').setValue(true)
      await flushPromises()
      await nextTick()
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await nextTick()
      expect(truncSpy).toHaveBeenCalledTimes(1)
      expect(truncSpy).toHaveBeenLastCalledWith(expect.objectContaining({ cascade: true }))

      // Replace analytics schema (6100 -> 6199) while TRUNCATE is in flight.
      vi.spyOn(api, 'listSchemaInfos').mockResolvedValueOnce(
        makeSchemaInfos(['public', 'analytics'], { public: 6101, analytics: 6199 }),
      )
      await schemaStore.loadSchemas(connId, 'app_db', true)
      const epoch = connStore.getConnectionEpoch(connId)
      const siblingTab1 = makeBrowseTab('b-pub-1', 'public', 'child_tbl', epoch)
      const replacementTab1 = makeBrowseTab('b-ana-1', 'analytics', 't1', epoch)
      wsStore.tabs = [siblingTab1, replacementTab1]

      resolveTrunc({
        action: CleanupAction.CleanupActionTruncate,
        planAtomicity: DDLAtomicity.AtomicityTransactional,
        overallStatus: 'succeeded',
        requireInspectDdl: false,
        succeededCount: 1,
        failedCount: 0,
        unknownCount: 0,
        mayAffectOtherTables: true,
        stepResults: [
          {
            index: 0,
            title: '清空 t1',
            targets: ['t1'],
            sql: 'TRUNCATE TABLE "analytics"."t1" CASCADE',
            outcome: StepOutcome.StepApplied,
          },
        ],
      })
      await flushPromises()
      await nextTick()

      expect(siblingTab1.staleConnectionNotice).not.toBe('')
      expect(replacementTab1.staleConnectionNotice).toBe('')

      // Sub-case 2: TRUNCATE CASCADE rejects ambiguously after analytics schema was replaced.
      schemaStore.objectsMap[anaKey] = {
        tables: [{ database: 'app_db', name: 't1', comment: '', estimatedRows: 0, oid: 7699 }],
        views: [],
        sequences: [],
        loaded: true,
        loading: false,
      }
      let rejectTrunc!: (err: unknown) => void
      truncSpy.mockImplementationOnce(
        () =>
          new Promise((_resolve, reject) => {
            rejectTrunc = reject
          }),
      )

      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: 'analytics',
        tables: ['t1'],
      })
      await flushPromises()
      await modal.find('[data-testid="cleanup-opt-cascade"]').setValue(true)
      await flushPromises()
      await nextTick()
      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await nextTick()
      expect(truncSpy).toHaveBeenCalledTimes(2)
      expect(truncSpy).toHaveBeenLastCalledWith(expect.objectContaining({ cascade: true }))

      vi.spyOn(api, 'listSchemaInfos').mockResolvedValueOnce(
        makeSchemaInfos(['public', 'analytics'], { public: 6101, analytics: 6299 }),
      )
      await schemaStore.loadSchemas(connId, 'app_db', true)
      const siblingTab2 = makeBrowseTab('b-pub-2', 'public', 'child_tbl', epoch)
      const replacementTab2 = makeBrowseTab('b-ana-2', 'analytics', 't1', epoch)
      wsStore.tabs = [siblingTab2, replacementTab2]

      rejectTrunc({ code: ErrorCode.ErrInternal, message: 'lost after schema replaced', retrySafe: false })
      await flushPromises()
      await nextTick()

      expect(siblingTab2.staleConnectionNotice).not.toBe('')
      expect(replacementTab2.staleConnectionNotice).toBe('')
    } finally {
      uiStore.closeCleanupModal()
      modal.unmount()
    }
  })

  it('CodeRabbit r10 #1: blocks uncertain acknowledgment while object list is missing, loading, or failed, and enables it after in-banner refresh confirms targets', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const uiStore = useUiStore()
    const connId = 'pg-r10-1'

    connStore.connections = [makeConn({ id: connId, name: 'PG R10 #1', driver: EngineType.EnginePostgres, envColor: 'green' })]
    connStore.activeMap[connId] = makeConnectResult({ connectionId: connId, currentDb: 'app_db' })
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValueOnce(
      makeSchemaInfos(['public', 'analytics'], { public: 7101, analytics: 7100 }),
    )
    await schemaStore.loadSchemas(connId, 'app_db', true)
    const anaKey = schemaStore.objKey(connId, 'app_db', 'analytics')
    schemaStore.objectsMap[anaKey] = {
      tables: [{ database: 'app_db', name: 't1', comment: '', estimatedRows: 0, oid: 7701 }],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }

    vi.spyOn(api, 'previewCleanup').mockResolvedValue({
      action: CleanupAction.CleanupActionTruncate,
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: connId, database: 'app_db', schema: 'analytics' }),
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      steps: [{ index: 0, targets: ['t1'], title: '清空 t1', sql: 'TRUNCATE TABLE "analytics"."t1"' }],
      confirmTarget: 'app_db',
    })
    vi.spyOn(api, 'truncateTables').mockRejectedValueOnce({
      code: ErrorCode.ErrInternal,
      message: 'transport dropped',
      retrySafe: false,
    })

    const modal = mount(CleanupConfirmModal, { global: { stubs: { teleport: true } } })
    try {
      uiStore.openCleanupModal({
        action: CleanupAction.CleanupActionTruncate,
        connectionId: connId,
        database: 'app_db',
        schema: 'analytics',
        tables: ['t1'],
      })
      await flushPromises()

      await modal.find('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await flushPromises()
      await nextTick()

      // 1. Missing (evicted) object list: ack button MUST be disabled and warning MUST persist.
      expect(schemaStore.objectsMap[anaKey]).toBeUndefined()
      expect(modal.find('[data-testid="cleanup-exec-uncertain-banner"]').exists()).toBe(true)
      expect((modal.find('[data-testid="cleanup-ack-uncertain-btn"]').element as HTMLButtonElement).disabled).toBe(true)
      expect(modal.find('[data-testid="cleanup-uncertain-refresh-hint"]').exists()).toBe(true)
      await modal.find('[data-testid="cleanup-ack-uncertain-btn"]').trigger('click')
      await flushPromises()
      expect(schemaStore.getScopeCleanupUncertain(connId, 'app_db', 'analytics')).not.toBeNull()

      // 2. Loading object list: ack button MUST stay disabled while refresh is in flight.
      let resolveTables!: (list: Array<{ database: string; name: string; comment: string; estimatedRows: number; oid: number }>) => void
      let rejectTables!: (err: unknown) => void
      const listTablesSpy = vi.spyOn(api, 'listTables').mockImplementationOnce(
        () =>
          new Promise((resolve, reject) => {
            resolveTables = resolve
            rejectTables = reject
          }),
      )
      vi.spyOn(api, 'listViews').mockResolvedValue([])
      vi.spyOn(api, 'listSequences').mockResolvedValue([])

      await modal.find('[data-testid="cleanup-refresh-uncertain-btn"]').trigger('click')
      await nextTick()
      expect(schemaStore.objectsMap[anaKey]?.loading).toBe(true)
      expect((modal.find('[data-testid="cleanup-ack-uncertain-btn"]').element as HTMLButtonElement).disabled).toBe(true)

      // 3. Failed object list load: ack button MUST stay disabled and warning MUST remain visible.
      rejectTables(new Error('network blip during refresh'))
      await flushPromises()
      await nextTick()
      expect(schemaStore.objectsMap[anaKey]?.error).toBeTruthy()
      expect((modal.find('[data-testid="cleanup-ack-uncertain-btn"]').element as HTMLButtonElement).disabled).toBe(true)
      expect(modal.find('[data-testid="cleanup-exec-uncertain-banner"]').exists()).toBe(true)
      expect(schemaStore.getScopeCleanupUncertain(connId, 'app_db', 'analytics')).not.toBeNull()

      // 4. Successful in-banner refresh confirming original OID 7701 enables acknowledgment cleanly.
      listTablesSpy.mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveTables = resolve
          }),
      )
      await modal.find('[data-testid="cleanup-refresh-uncertain-btn"]').trigger('click')
      await nextTick()
      resolveTables([{ database: 'app_db', name: 't1', comment: '', estimatedRows: 0, oid: 7701 }])
      await flushPromises()
      await nextTick()

      expect((modal.find('[data-testid="cleanup-ack-uncertain-btn"]').element as HTMLButtonElement).disabled).toBe(false)
      await modal.find('[data-testid="cleanup-ack-uncertain-btn"]').trigger('click')
      await flushPromises()
      await nextTick()
      expect(schemaStore.getScopeCleanupUncertain(connId, 'app_db', 'analytics')).toBeNull()
      expect(modal.find('[data-testid="cleanup-exec-uncertain-banner"]').exists()).toBe(false)
      expect((modal.find('[data-testid="cleanup-confirm-btn"]').element as HTMLButtonElement).disabled).toBe(false)
    } finally {
      uiStore.closeCleanupModal()
      modal.unmount()
    }
  })
})
