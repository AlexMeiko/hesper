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
})
