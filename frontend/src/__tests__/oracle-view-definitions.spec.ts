import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { api } from '@/api/client'
import {
  CellInputMode,
  CleanupAction,
  DDLAtomicity,
  EngineType,
  ErrorCode,
  GridApplyOutcome,
  ObjectKind,
  RowIdentityKind,
  SessionState,
  StepOutcome,
  ValueKind,
} from '@/api/types'
import App from '@/App.vue'
import ChangePlanModal from '@/components/ChangePlanModal.vue'
import CleanupConfirmModal from '@/components/CleanupConfirmModal.vue'
import CommandPalette from '@/components/CommandPalette.vue'
import ConnectionModal from '@/components/ConnectionModal.vue'
import DatabaseOverviewView from '@/components/DatabaseOverviewView.vue'
import ExplorerSidebar from '@/components/ExplorerSidebar.vue'
import QueryTabView from '@/components/QueryTabView.vue'
import TableBrowseView from '@/components/TableBrowseView.vue'
import TableDdlModal from '@/components/TableDdlModal.vue'
import { useConnectionsStore } from '@/stores/connections'
import { useGridEditStore } from '@/stores/gridEdit'
import { useSchemaStore } from '@/stores/schema'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore } from '@/stores/workspace'
import * as clipboard from '@/utils/clipboard'
import { buildQuickSelectSQL, formatEditabilitySummary, quoteIdent } from '@/utils/tableMeta'
import { makeConn, makeConnectResult, mockVirtualViewport } from './testHelpers'

enableAutoUnmount(afterEach)

const connectionId = 'oracle-views'
const database = 'FREEPDB1'
const schema = 'Owner.One'
const table = 'Report.View'
const target = { kind: 'view' as const, connectionId, database, schema, table }
const fullDDL = '\n  CREATE OR REPLACE FORCE EDITIONABLE VIEW "Owner.One"."Report.View" ("值") AS\n  SELECT 1 FROM DUAL\n'
const body = 'SELECT 1 AS "值"\nFROM DUAL'

function oracleConnection() {
  return makeConnectResult({
    connectionId,
    detectedType: EngineType.EngineOracle,
    currentDb: database,
    capabilities: { ...makeConnectResult().capabilities, viewDefinitionsOnly: true, supportsSequences: false },
  })
}

describe('Oracle view definitions', () => {
  let restoreViewport: () => void
  beforeEach(() => {
    setActivePinia(createPinia())
    restoreViewport = mockVirtualViewport(320, 600)
  })
  afterEach(() => {
    restoreViewport()
    vi.restoreAllMocks()
  })

  it('sends a single service, default Oracle port, allowed TLS modes and optional SSH settings when testing the profile', async () => {
    useUiStore().openNewConnectionModal()
    const modal = mount(ConnectionModal)
    await modal.findAll('button').find((button) => button.text() === 'Oracle')!.trigger('click')
    const service = modal.get('input[placeholder*="FREEPDB1"]')
    expect(service.attributes('required')).toBeDefined()
    await service.setValue(database)
    const tlsSelect = modal.get('[data-testid="tls-mode-select"]')
    expect(tlsSelect.attributes('disabled')).toBeUndefined()
    expect(tlsSelect.get('option[value="disable"]').attributes('disabled')).toBeUndefined()
    expect(tlsSelect.get('option[value="verify-full"]').attributes('disabled')).toBeUndefined()
    expect(tlsSelect.get('option[value="prefer"]').attributes('disabled')).toBeDefined()
    expect(tlsSelect.get('option[value="require"]').attributes('disabled')).toBeDefined()
    expect(tlsSelect.get('option[value="verify-ca"]').attributes('disabled')).toBeDefined()
    expect(modal.get('[data-testid="oracle-tls-helper"]').text()).toContain('校验失败绝不降级为 TCP')
    expect(modal.find('[data-testid="ssh-tunnel-section"]').exists()).toBe(true)
    expect((modal.get('[data-testid="ssh-enabled-checkbox"]').element as HTMLInputElement).checked).toBe(false)
    const test = vi.spyOn(api, 'testConnection').mockResolvedValue({
      success: true, detectedType: EngineType.EngineOracle, serverVersion: '23', latencyMs: 1,
      capabilities: oracleConnection().capabilities,
    })
    await modal.findAll('button').find((button) => button.text() === '测试连接')!.trigger('click')
    expect(test).toHaveBeenCalledOnce()
    const [req] = test.mock.calls[0]
    expect(req).toMatchObject({
      driver: EngineType.EngineOracle, readOnly: true, params: { defaultDatabase: database, port: 1521, tls: { mode: 'disable' } },
    })
    expect(req.params.ssh).toBeUndefined()
  })

  it.each([
    { kind: 'ddl', text: fullDDL, label: '完整 DDL', copy: '复制 DDL' },
    { kind: 'query_text', text: body, label: '查询正文 (当前账号无法读取完整 DDL)', copy: '复制查询正文' },
  ])('opens and copies verbatim $kind from the view tree', async ({ kind, text, label, copy }) => {
    const conns = useConnectionsStore()
    conns.connections = [makeConn({ id: connectionId, driver: EngineType.EngineOracle, readOnly: true })]
    vi.spyOn(api, 'connect').mockResolvedValue(oracleConnection())
    vi.spyOn(api, 'listDatabases').mockResolvedValue([{ name: database, isSystem: false }])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([{ name: schema }])
    const views = vi.spyOn(api, 'listViews').mockResolvedValue([{ database, schema, name: table, kind: 'view' }])
    const listTables = vi.spyOn(api, 'listTables')
    const browse = vi.spyOn(api, 'browseTable')
    const detail = vi.spyOn(api, 'getTableDetail')
    const tableDDL = vi.spyOn(api, 'getTableDDL')
    const openSql = vi.spyOn(api, 'openTabSession')
    const execute = vi.spyOn(api, 'executeSQL')
    const previewCleanup = vi.spyOn(api, 'previewCleanup')
    const read = vi.spyOn(api, 'getViewDefinition').mockResolvedValue({ kind, text })
    const write = vi.spyOn(clipboard, 'copyToClipboard').mockResolvedValue(true)
    const sidebar = mount(ExplorerSidebar)
    const modal = mount(TableDdlModal)
    await sidebar.get('.cursor-pointer').trigger('click')
    await flushPromises()
    expect(views).toHaveBeenCalledWith(connectionId, database, schema)
    expect(sidebar.find('[title="新建 SQL 查询"]').exists()).toBe(false)
    expect(sidebar.find('[title="在此库新建查询"]').exists()).toBe(false)
    expect(sidebar.find('[title="在此 Schema 新建查询"]').exists()).toBe(false)
    if (kind === 'ddl') await sidebar.get('[title*="双击查看视图声明"]').trigger('dblclick')
    else await sidebar.get('button[title="查看视图声明"]').trigger('click')
    await flushPromises()
    expect(read).toHaveBeenCalledWith(connectionId, database, schema, table)
    expect(modal.text()).toContain(label)
    expect(modal.get('pre').element.textContent).toBe(text)
    await modal.findAll('button').find((button) => button.text() === copy)!.trigger('click')
    expect(write).toHaveBeenCalledWith(text)
    expect(await useWorkspaceStore().openQueryTab(connectionId)).toBeNull()
    expect(await useWorkspaceStore().openDatabaseOverview(connectionId, database)).toBeNull()
    for (const blocked of [listTables, browse, tableDDL, detail, openSql, execute, previewCleanup]) {
      expect(blocked).not.toHaveBeenCalled()
    }
  })

  it('discards late definitions after selecting another view or disconnecting', async () => {
    const conns = useConnectionsStore()
    conns.activeMap[connectionId] = oracleConnection()
    const ui = useUiStore()
    let resolveOld!: (definition: { kind: string; text: string }) => void
    const read = vi.spyOn(api, 'getViewDefinition')
      .mockImplementationOnce(() => new Promise((resolve) => { resolveOld = resolve }))
      .mockResolvedValueOnce({ kind: 'query_text', text: body })
    const modal = mount(TableDdlModal)
    ui.openTableDdl(target)
    await nextTick()
    ui.openTableDdl({ ...target, table: 'Another.View' })
    await flushPromises()
    resolveOld({ kind: 'ddl', text: fullDDL })
    await flushPromises()
    expect(modal.get('pre').element.textContent).toBe(body)

    read.mockImplementationOnce(() => new Promise((resolve) => { resolveOld = resolve }))
    ui.openTableDdl(target)
    await nextTick()
    vi.spyOn(api, 'disconnect').mockResolvedValue()
    await conns.disconnect(connectionId)
    resolveOld({ kind: 'ddl', text: fullDDL })
    await flushPromises()
    expect(ui.ddlTarget).toBeNull()
    expect(modal.find('pre').exists()).toBe(false)
  })

  it('invalidates stale Oracle capabilities when an active profile changes driver to MySQL', async () => {
    const conns = useConnectionsStore()
    const ws = useWorkspaceStore()
    conns.connections = [makeConn({ id: connectionId, driver: EngineType.EngineOracle, readOnly: true })]
    conns.activeMap[connectionId] = oracleConnection()

    // While active as Oracle viewDefinitionsOnly, openQueryTab is blocked.
    expect(await ws.openQueryTab(connectionId)).toBeNull()

    const updatedMySQL = makeConn({
      id: connectionId,
      name: 'switched-mysql',
      driver: EngineType.EngineMySQL,
      envColor: 'green',
      readOnly: false,
      params: { host: '127.0.0.1', port: 3306, username: 'root', defaultDatabase: 'app', tls: { mode: 'disable' } },
    })
    vi.spyOn(api, 'saveConnection').mockResolvedValueOnce(updatedMySQL)
    vi.spyOn(api, 'listConnections').mockResolvedValueOnce([updatedMySQL])

    const epochBefore = conns.getConnectionEpoch(connectionId)
    await conns.saveConnection({
      id: connectionId,
      name: updatedMySQL.name,
      driver: EngineType.EngineMySQL,
      envColor: 'green',
      readOnly: false,
      params: updatedMySQL.params,
      password: '',
      updatePassword: false,
    })

    // Driver change must invalidate activeMap so stale Oracle viewDefinitionsOnly is dropped.
    expect(conns.getConnectionEpoch(connectionId)).toBeGreaterThan(epochBefore)
    expect(conns.getActive(connectionId)).toBeUndefined()

    const mysqlConnect = vi.spyOn(api, 'connect').mockResolvedValueOnce(
      makeConnectResult({
        connectionId,
        detectedType: EngineType.EngineMySQL,
        currentDb: 'app',
        capabilities: { ...makeConnectResult().capabilities, hasSchemas: false },
      }),
    )
    vi.spyOn(api, 'listDatabases').mockResolvedValueOnce([{ name: 'app', isSystem: false }])
    vi.spyOn(api, 'openTabSession').mockResolvedValueOnce({
      tabId: 'q-1',
      connectionId,
      currentDb: 'app',
      currentDbKnown: true,
      currentSchema: '',
      currentSchemaKnown: true,
      contextVersion: 1,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      serverConnId: '77',
      readOnly: false,
    })
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValueOnce({ database: 'app', schema: '', tables: {} })

    const tab = await ws.openQueryTab(connectionId, 'app')
    await flushPromises()
    expect(mysqlConnect).toHaveBeenCalledWith(connectionId)
    expect(tab).not.toBeNull()
    expect(tab?.connectionId).toBe(connectionId)
    expect(tab?.sessionEstablished).toBe(true)
    expect(tab?.sessionState).toBe(SessionState.SessionAliveIdle)
  })
})

function oracleReadOnlyConnection(overrides: Partial<ReturnType<typeof makeConnectResult>> = {}) {
  return makeConnectResult({
    connectionId,
    detectedType: EngineType.EngineOracle,
    serverVersion: '23.26.4.0.0',
    currentDb: database,
    currentSchema: 'HESPER_QA',
    serverService: 'freepdb1',
    serverPdb: 'FREEPDB1',
    transportMode: 'TCP',
    capabilities: {
      viewDefinitionsOnly: false,
      fixedDatabase: true,
      viewsDefinitionOnly: true,
      restrictedReadOnlyQuery: true,
      hasDatabases: true,
      hasSchemas: true,
      switchDbReconnects: false,
      supportsCancel: false,
      supportsViews: true,
      supportsMatViews: true,
      supportsRoutines: false,
      supportsTriggers: false,
      supportsSequences: true,
      supportsSavepoint: false,
      supportsExplain: false,
      ddlTransactional: false,
      supportsSingleStmtAlterAll: false,
    },
    ...overrides,
  })
}

describe('Oracle Read-Only Query Edition UI', () => {
  let restoreViewport: () => void
  beforeEach(() => {
    setActivePinia(createPinia())
    restoreViewport = mockVirtualViewport(960, 720)
  })
  afterEach(() => {
    restoreViewport()
    vi.restoreAllMocks()
  })

  it('generates double-quoted Oracle quick SELECT with FETCH FIRST and avoids false non-transactional copy', () => {
    expect(quoteIdent('Sales.Orders', EngineType.EngineOracle)).toBe('"Sales.Orders"')
    expect(quoteIdent('a"b', EngineType.EngineOracle)).toBe('"a""b"')
    expect(buildQuickSelectSQL('HESPER_OWNER', 'Sales.Orders', EngineType.EngineOracle, 50)).toBe(
      'SELECT *\nFROM "HESPER_OWNER"."Sales.Orders"\nFETCH FIRST 50 ROWS ONLY;\n',
    )
    const summary = formatEditabilitySummary(
      {
        canWrite: false,
        rowIdentity: RowIdentityKind.RowIdentityPrimaryKey,
        keyColumns: ['ORDER_ID'],
        batchTransactional: false,
        storageEngine: 'Heap',
        reasons: ['Oracle 当前版本仅支持受限只读查询'],
      },
      true,
    )
    expect(summary).toContain('主键 (ORDER_ID)')
    expect(summary).toContain('只读连接')
    expect(summary).not.toContain('非事务引擎')
  })

  it('displays server PDB, service, owner, and TCP transport in ConnectionModal test feedback without altering configured service', async () => {
    useUiStore().openNewConnectionModal()
    const modal = mount(ConnectionModal)
    await modal.findAll('button').find((button) => button.text() === 'Oracle')!.trigger('click')
    const serviceInput = modal.get('input[placeholder*="FREEPDB1"]')
    await serviceInput.setValue('MY_SVC_ALIAS')
    expect(modal.text()).toContain('只读模式 (默认勾选，拦截网格写入与对象清理)')

    vi.spyOn(api, 'testConnection').mockResolvedValueOnce({
      success: true,
      detectedType: EngineType.EngineOracle,
      serverVersion: '23.26.4.0.0',
      currentSchema: 'HESPER_QA',
      serverService: 'freepdb1',
      serverPdb: 'FREEPDB1',
      transportMode: 'TCP',
      latencyMs: 12,
      capabilities: oracleReadOnlyConnection().capabilities,
    })

    await modal.findAll('button').find((button) => button.text() === '测试连接')!.trigger('click')
    await flushPromises()

    const identity = modal.get('[data-testid="test-connection-identity"]')
    expect(identity.text()).toContain('PDB: FREEPDB1')
    expect(identity.text()).toContain('Service: freepdb1')
    expect(identity.text()).toContain('Owner: HESPER_QA')
    expect(identity.text()).toContain('传输: TCP')
    // Configured service alias must never be overwritten by probed PDB or server service name.
    expect((serviceInput.element as HTMLInputElement).value).toBe('MY_SVC_ALIAS')
  })

  it('opens Oracle Explorer, Overview, View definitions, and isolates table GET_DDL ORA-31603 from Columns/Indexes', async () => {
    const conns = useConnectionsStore()
    const ws = useWorkspaceStore()
    const ui = useUiStore()
    conns.connections = [
      makeConn({
        id: connectionId,
        name: 'Oracle Free',
        driver: EngineType.EngineOracle,
        readOnly: true,
        params: { host: '127.0.0.1', port: 1521, username: 'HESPER_QA', defaultDatabase: database, tls: { mode: 'disable' } },
      }),
    ]
    vi.spyOn(api, 'connect').mockResolvedValue(oracleReadOnlyConnection())
    vi.spyOn(api, 'listDatabases').mockResolvedValue([{ name: database, isSystem: false }])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([{ name: 'HESPER_QA' }, { name: 'HESPER_OWNER' }])
    vi.spyOn(api, 'listTables').mockResolvedValue([
      { database, schema: 'HESPER_OWNER', name: 'ORDERS', engine: 'Heap', estimatedRows: 5, comment: 'orders' },
    ])
    vi.spyOn(api, 'listViews').mockResolvedValue([
      { database, schema: 'HESPER_OWNER', name: 'V_ORDERS_SHORT', kind: 'view' },
    ])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    const browseSpy = vi.spyOn(api, 'browseTable')
    const viewDefSpy = vi.spyOn(api, 'getViewDefinition').mockResolvedValue({ kind: 'query_text', text: body })
    vi.spyOn(api, 'getTableDetail').mockResolvedValue({
      database,
      schema: 'HESPER_OWNER',
      name: 'ORDERS',
      engine: 'Heap',
      columns: [
        {
          name: 'ORDER_ID',
          dataType: 'NUMBER',
          columnType: 'NUMBER(18)',
          nullable: false,
          isPrimaryKey: true,
          autoIncrement: false,
          ordinalPos: 1,
          hasDefault: false,
          insertable: false,
          updatable: false,
          readOnlyReason: 'Oracle 只读',
        },
      ],
      indexes: [{ name: 'IDX_ORDERS_STATE_LOWER', columns: ['<expression>'], unique: false, primary: false, indexType: 'FUNCTION-BASED NORMAL' }],
      editability: {
        canWrite: false,
        rowIdentity: RowIdentityKind.RowIdentityPrimaryKey,
        keyColumns: ['ORDER_ID'],
        batchTransactional: false,
        storageEngine: 'Heap',
        reasons: ['Oracle 当前版本仅支持受限只读查询'],
      },
    })
    vi.spyOn(api, 'getTableDDL').mockRejectedValue({
      code: ErrorCode.ErrNotFound,
      message: '当前 Oracle 账号无法查看该对象或其声明',
      detail: 'ORA-31603',
      retrySafe: false,
    })

    const sidebar = mount(ExplorerSidebar)
    const modal = mount(TableDdlModal)
    await sidebar.get('.cursor-pointer').trigger('click')
    await flushPromises()

    // New SQL query button is now enabled on Oracle connection row.
    expect(sidebar.find('[title="新建 SQL 查询"]').exists()).toBe(true)

    // Open Database Overview on HESPER_OWNER -> shows identity badge, restricted read-only badge, disables cleanup.
    const overviewTab = (await ws.openDatabaseOverview(connectionId, database, 'HESPER_OWNER'))!
    await flushPromises()
    expect(overviewTab).not.toBeNull()
    const overview = mount(DatabaseOverviewView, { props: { tab: overviewTab, active: true } })
    await flushPromises()
    expect(overview.get('[data-testid="overview-oracle-identity-badge"]').text()).toContain('PDB FREEPDB1')
    expect(overview.text()).toContain('受限只读')

    // Selecting table row keeps batch truncate/drop disabled for Oracle.
    await overview.get('[data-testid="overview-row-check-ORDERS"]').trigger('change')
    expect((overview.get('[data-testid="overview-batch-truncate"]').element as HTMLButtonElement).disabled).toBe(true)
    expect((overview.get('[data-testid="overview-batch-drop"]').element as HTMLButtonElement).disabled).toBe(true)

    // Switch Overview to Views tab: Oracle views open definition modal and NEVER browseTable.
    await overview.get('[data-testid="overview-section-views"]').trigger('click')
    await flushPromises()
    await overview.get('[data-testid="overview-row-view-def-V_ORDERS_SHORT"]').trigger('click')
    await flushPromises()
    expect(viewDefSpy).toHaveBeenCalledWith(connectionId, database, 'HESPER_OWNER', 'V_ORDERS_SHORT')
    expect(browseSpy).not.toHaveBeenCalled()
    expect(modal.get('pre').element.textContent).toBe(body)
    ui.closeTableDdl()

    // Opening TableDdlModal on ORDERS where getTableDDL fails with ORA-31603 must still render Columns & Indexes!
    ui.openTableDdl({ connectionId, database, schema: 'HESPER_OWNER', table: 'ORDERS' })
    await flushPromises()
    expect(modal.text()).toContain('ORDER_ID')
    expect(modal.text()).toContain('NUMBER(18)')
    await modal.findAll('button').find((b) => b.text().includes('索引'))!.trigger('click')
    expect(modal.text()).toContain('IDX_ORDERS_STATE_LOWER')
    expect(modal.text()).toContain('<expression>')
    await modal.findAll('button').find((b) => b.text().includes('DDL 源码'))!.trigger('click')
    expect(modal.get('[data-testid="table-ddl-error"]').text()).toContain('ORA-31603')
  })

  it('renders read-only TableBrowseView with unstable-order badge and disables INSERT SQL copy while allowing TSV', async () => {
    const conns = useConnectionsStore()
    const ws = useWorkspaceStore()
    conns.connections = [
      makeConn({ id: connectionId, name: 'Oracle Free', driver: EngineType.EngineOracle, readOnly: true }),
    ]
    conns.activeMap[connectionId] = oracleReadOnlyConnection()

    vi.spyOn(api, 'browseTable').mockResolvedValueOnce({
      columns: [
        { name: 'BIG_NUM', databaseType: 'NUMBER(38)', kind: ValueKind.KindDecimal, nullable: true },
        { name: 'CHAR_COL', databaseType: 'CHAR(6 CHAR)', kind: ValueKind.KindString, nullable: true },
      ],
      rows: [
        [
          { kind: ValueKind.KindDecimal, text: '12345678901234567890123456789012345678' },
          { kind: ValueKind.KindString, text: 'AB    ' },
        ],
      ],
      page: 1,
      pageSize: 200,
      hasMore: false,
      totalKnown: false,
      totalRows: 0,
      durationMs: 4,
      executedSql: 'SELECT ... FROM "HESPER_OWNER"."KEYLESS_LOGS"',
      stableOrderUsed: false,
      editability: {
        canWrite: false,
        rowIdentity: RowIdentityKind.RowIdentityNone,
        keyColumns: [],
        batchTransactional: false,
        storageEngine: 'Heap',
        reasons: ['Oracle 当前版本仅支持受限只读查询'],
      },
    })
    vi.spyOn(api, 'getTableDetail').mockResolvedValueOnce({
      database,
      schema: 'HESPER_OWNER',
      name: 'KEYLESS_LOGS',
      engine: 'Heap',
      columns: [],
      indexes: [],
      editability: {
        canWrite: false,
        rowIdentity: RowIdentityKind.RowIdentityNone,
        keyColumns: [],
        batchTransactional: false,
        storageEngine: 'Heap',
        reasons: ['Oracle 当前版本仅支持受限只读查询'],
      },
    })
    const writeClip = vi.spyOn(clipboard, 'copyToClipboard').mockResolvedValue(true)

    const browseTab = (await ws.openTableBrowse(connectionId, database, 'HESPER_OWNER', 'KEYLESS_LOGS'))!
    await flushPromises()
    const view = mount(TableBrowseView, { props: { tab: browseTab, active: true } })
    await flushPromises()

    expect((view.get('[data-testid="browse-add-row-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    expect((view.get('[data-testid="browse-delete-row-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    expect(view.get('[data-testid="browse-unstable-order-badge"]').text()).toContain('无稳定键排序')
    expect(view.text()).toContain('12345678901234567890123456789012345678')

    // Open copy menu: INSERT SQL is disabled; TSV works with exact 38-digit precision.
    await view.get('[data-testid="grid-copy-menu-btn"]').trigger('click')
    const insertBtn = view.get('[data-testid="grid-copy-insert-btn"]')
    expect((insertBtn.element as HTMLButtonElement).disabled).toBe(true)
    await insertBtn.trigger('click')
    expect(writeClip).not.toHaveBeenCalled()

    const tsvBtn = view.findAll('button').find((b) => b.text().includes('复制为 TSV'))!
    await tsvBtn.trigger('click')
    await flushPromises()
    expect(writeClip).toHaveBeenCalledOnce()
    expect(writeClip.mock.calls[0][0]).toContain('12345678901234567890123456789012345678')
  })

  it('renders Oracle QueryTabView with fixed service badge, restricted notice, interrupt-and-disconnect flow, and CommandPalette entry', async () => {
    const conns = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const ws = useWorkspaceStore()
    const ui = useUiStore()
    conns.connections = [
      makeConn({
        id: connectionId,
        name: 'Oracle Prod RO',
        driver: EngineType.EngineOracle,
        readOnly: true,
        params: { host: '127.0.0.1', port: 1521, username: 'HESPER_QA', defaultDatabase: database, tls: { mode: 'disable' } },
      }),
    ]
    conns.activeMap[connectionId] = oracleReadOnlyConnection()
    schemaStore.setDatabases(connectionId, [{ name: database, isSystem: false }])

    // CommandPalette lists Oracle connection for quick query creation.
    ui.toggleCommandPalette()
    const palette = mount(CommandPalette)
    expect(palette.text()).toContain('新建查询 · Oracle Prod RO')
    ui.closeCommandPalette()

    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([{ name: 'HESPER_QA' }, { name: 'HESPER_OWNER' }])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue({
      database,
      schema: 'HESPER_QA',
      tables: { ORDERS: ['ORDER_ID', 'TOTAL'] },
    })
    vi.spyOn(api, 'openTabSession').mockResolvedValueOnce({
      tabId: 'q-ora-1',
      connectionId,
      currentDb: database,
      currentDbKnown: true,
      currentSchema: 'HESPER_QA',
      currentSchemaKnown: true,
      contextVersion: 1,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      serverConnId: '1/42',
      serverService: 'freepdb1',
      serverPdb: 'FREEPDB1',
      transportMode: 'TCP',
      readOnly: true,
    })
    const switchDbSpy = vi.spyOn(api, 'switchTabDatabase')

    const qTab = (await ws.openQueryTab(connectionId, database, 'HESPER_QA'))!
    await flushPromises()
    const qView = mount(QueryTabView, { props: { tab: qTab, active: true } })
    await flushPromises()

    // Fixed service badge shown instead of switchable DB select; switchQueryDatabase is a no-op.
    expect(qView.find('[data-testid="query-db-select"]').exists()).toBe(false)
    expect(qView.get('[data-testid="query-fixed-db-badge"]').text()).toContain(database)
    await ws.switchQueryDatabase(qTab.id, 'OTHER_SVC')
    expect(switchDbSpy).not.toHaveBeenCalled()

    // Restricted query badge, identity pill, and notice text match roadmap §5.4.
    expect(qView.get('[data-testid="query-restricted-ro-badge"]').text()).toContain('受限只读查询')
    expect(qView.get('[data-testid="query-oracle-identity-pill"]').text()).toContain('PDB FREEPDB1')
    expect(qView.get('[data-testid="query-restricted-notice"]').text()).toContain('受限查询，数据库权限由账号决定')

    // Running state shows explicit "中断并断开该标签" button (NEVER graceful cancel); clicking transitions to SessionLost.
    qTab.running = true
    qTab.activeExecId = 'exec-ora-1'
    qTab.startedAt = Date.now()
    await nextTick()
    const interruptBtn = qView.get('[data-testid="query-interrupt-disconnect-btn"]')
    expect(interruptBtn.text()).toContain('中断并断开该标签')

    const cancelSpy = vi.spyOn(api, 'cancelExecution').mockResolvedValueOnce({
      tabId: qTab.id,
      execId: 'exec-ora-1',
      status: 'session_lost',
      sessionState: SessionState.SessionLost,
      sessionEpoch: 2,
      message: '已中断当前语句并断开该标签物理会话，请显式重新连接',
    })
    await interruptBtn.trigger('click')
    await flushPromises()

    expect(cancelSpy).toHaveBeenCalledWith(qTab.id, 'exec-ora-1')
    expect(qTab.sessionState).toBe(SessionState.SessionLost)
    expect(qTab.sessionEpoch).toBe(2)
    expect(qView.find('[data-testid="session-lost-banner"]').exists()).toBe(true)
    expect(qView.find('[data-testid="canceled-banner"]').exists()).toBe(false)
  })

  it('keeps ConnectionModal test feedback conditional on testResult.success for non-Oracle engines', async () => {
    useUiStore().openNewConnectionModal()
    const modal = mount(ConnectionModal)
    await modal.findAll('button').find((button) => button.text() === 'MySQL')!.trigger('click')

    vi.spyOn(api, 'testConnection').mockResolvedValueOnce({
      success: true,
      detectedType: EngineType.EngineMySQL,
      serverVersion: '8.4.0',
      latencyMs: 9,
      capabilities: makeConnectResult().capabilities,
    })
    await modal.findAll('button').find((button) => button.text() === '测试连接')!.trigger('click')
    await flushPromises()

    expect(modal.text()).toContain('连接成功 · MySQL 8.4.0')
    expect(modal.text()).not.toContain('连接测试失败')
    expect(modal.find('[data-testid="test-connection-identity"]').exists()).toBe(false)

    vi.spyOn(api, 'testConnection').mockResolvedValueOnce({
      success: false,
      detectedType: EngineType.EngineMySQL,
      serverVersion: '',
      latencyMs: 4,
      capabilities: makeConnectResult().capabilities,
      error: {
        code: ErrorCode.ErrConnectionFailed,
        message: 'dial tcp 127.0.0.1:3306: refused',
        retrySafe: true,
      },
    })
    await modal.findAll('button').find((button) => button.text() === '测试连接')!.trigger('click')
    await flushPromises()

    expect(modal.text()).toContain('dial tcp 127.0.0.1:3306: refused')
    expect(modal.text()).not.toContain('连接成功')
  })

  it('guards cancelQuery and executeQuery against stale epoch replies and superseded executions after reconnect', async () => {
    const conns = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const ws = useWorkspaceStore()
    const ui = useUiStore()
    conns.connections = [
      makeConn({ id: connectionId, name: 'Oracle Race', driver: EngineType.EngineOracle, readOnly: true }),
    ]
    conns.activeMap[connectionId] = oracleReadOnlyConnection()
    schemaStore.setDatabases(connectionId, [{ name: database, isSystem: false }])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([{ name: 'HESPER_QA' }])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue({ database, schema: 'HESPER_QA', tables: {} })
    vi.spyOn(api, 'openTabSession').mockResolvedValueOnce({
      tabId: 'q-race-1',
      connectionId,
      currentDb: database,
      currentDbKnown: true,
      currentSchema: 'HESPER_QA',
      currentSchemaKnown: true,
      contextVersion: 1,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      serverConnId: '1/1',
      readOnly: true,
    })

    const qTab = (await ws.openQueryTab(connectionId, database, 'HESPER_QA'))!
    await flushPromises()

    type ExecResolve = (v: Awaited<ReturnType<typeof api.executeSQL>>) => void
    let resolveExecA!: ExecResolve
    let resolveExecB!: ExecResolve
    let resolveCancelA!: (v: Awaited<ReturnType<typeof api.cancelExecution>>) => void

    const execSpy = vi
      .spyOn(api, 'executeSQL')
      .mockImplementationOnce(() => new Promise((resolve) => { resolveExecA = resolve }))
      .mockImplementationOnce(() => new Promise((resolve) => { resolveExecB = resolve }))
    vi.spyOn(api, 'cancelExecution').mockImplementationOnce(
      () => new Promise((resolve) => { resolveCancelA = resolve }),
    )
    vi.spyOn(api, 'forceAbortSession').mockResolvedValueOnce({
      tabId: qTab.id,
      connectionId,
      currentDb: database,
      currentDbKnown: true,
      currentSchema: 'HESPER_QA',
      currentSchemaKnown: true,
      contextVersion: 1,
      sessionState: SessionState.SessionLost,
      sessionEpoch: 2,
      serverConnId: '1/1',
      readOnly: true,
    })
    vi.spyOn(api, 'reconnectTabSession').mockResolvedValueOnce({
      tabId: qTab.id,
      connectionId,
      currentDb: database,
      currentDbKnown: true,
      currentSchema: 'HESPER_QA',
      currentSchemaKnown: true,
      contextVersion: 2,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 3,
      serverConnId: '1/2',
      readOnly: true,
    })

    // Start query A (epoch 1) and send cancel A (still pending).
    const execAPromise = ws.executeQuery(qTab.id, { sqlOverride: 'SELECT 1 FROM DUAL', runMode: 'all', cursorOffset: 0 })
    const execAId = qTab.activeExecId
    expect(execAId).toBeTruthy()
    const cancelAPromise = ws.cancelQuery(qTab.id)

    // Meanwhile, force abort (epoch 2), reconnect (epoch 3), and start query B (epoch 3).
    await ws.forceAbortQuery(qTab.id)
    expect(qTab.sessionEpoch).toBe(2)
    expect(qTab.running).toBe(false)
    await ws.reconnectQueryTab(qTab.id)
    expect(qTab.sessionEpoch).toBe(3)
    expect(qTab.sessionState).toBe(SessionState.SessionAliveIdle)

    const execBPromise = ws.executeQuery(qTab.id, { sqlOverride: 'SELECT 2 FROM DUAL', runMode: 'all', cursorOffset: 0 })
    const execBId = qTab.activeExecId
    expect(execBId).toBeTruthy()
    expect(execBId).not.toBe(execAId)
    expect(execSpy).toHaveBeenCalledTimes(2)
    const toastCountBefore = ui.toasts.length

    // Late cancel A reply arrives for stale epoch 2: must be ignored completely!
    resolveCancelA({
      tabId: qTab.id,
      execId: execAId,
      status: 'session_lost',
      sessionState: SessionState.SessionLost,
      sessionEpoch: 2,
      message: '已中断当前语句并断开该标签物理会话，请显式重新连接',
    })
    await cancelAPromise
    expect(qTab.sessionEpoch).toBe(3)
    expect(qTab.sessionState).toBe(SessionState.SessionAliveIdle)
    expect(qTab.running).toBe(true)
    expect(qTab.activeExecId).toBe(execBId)
    expect(ui.toasts.length).toBe(toastCountBefore)

    // Late query A response arrives: must NOT clear query B's running state or overwrite statements/totalMs!
    resolveExecA({
      tabId: qTab.id,
      execId: execAId,
      sessionState: SessionState.SessionLost,
      sessionEpoch: 2,
      currentDb: database,
      currentDbKnown: true,
      currentSchema: 'HESPER_QA',
      currentSchemaKnown: true,
      contextVersion: 1,
      totalMs: 999,
      executedAll: true,
      statements: [
        {
          index: 0,
          sql: 'SELECT 1 FROM DUAL',
          startLine: 1,
          isResultSet: true,
          columns: [{ name: 'N', databaseType: 'NUMBER', kind: ValueKind.KindInt, nullable: false }],
          rows: [[{ kind: ValueKind.KindInt, text: '1' }]],
          page: 1,
          pageSize: 200,
          totalBuffered: 1,
          hasMorePages: false,
          truncatedByLimit: false,
          affectedRows: 0,
          durationMs: 999,
        },
      ],
    })
    await execAPromise
    expect(qTab.running).toBe(true)
    expect(qTab.activeExecId).toBe(execBId)
    expect(qTab.statements).toHaveLength(0)
    expect(qTab.totalMs).toBe(0)
    expect(qTab.sessionEpoch).toBe(3)

    // Query B completes normally and owns the tab result.
    resolveExecB({
      tabId: qTab.id,
      execId: execBId,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 3,
      currentDb: database,
      currentDbKnown: true,
      currentSchema: 'HESPER_QA',
      currentSchemaKnown: true,
      contextVersion: 2,
      totalMs: 7,
      executedAll: true,
      statements: [
        {
          index: 0,
          sql: 'SELECT 2 FROM DUAL',
          startLine: 1,
          isResultSet: true,
          columns: [{ name: 'N', databaseType: 'NUMBER', kind: ValueKind.KindInt, nullable: false }],
          rows: [[{ kind: ValueKind.KindInt, text: '2' }]],
          page: 1,
          pageSize: 200,
          totalBuffered: 1,
          hasMorePages: false,
          truncatedByLimit: false,
          affectedRows: 0,
          durationMs: 7,
        },
      ],
    })
    await execBPromise
    expect(qTab.running).toBe(false)
    expect(qTab.activeExecId).toBe('')
    expect(qTab.totalMs).toBe(7)
    expect(qTab.statements[0].rows?.[0]?.[0]?.text).toBe('2')
  })

  it('captures target section before DatabaseOverviewView batch copyDdls even if user switches section mid-batch', async () => {
    const conns = useConnectionsStore()
    const ws = useWorkspaceStore()
    conns.connections = [
      makeConn({ id: connectionId, name: 'Oracle Free', driver: EngineType.EngineOracle, readOnly: true }),
    ]
    conns.activeMap[connectionId] = oracleReadOnlyConnection()
    vi.spyOn(api, 'listDatabases').mockResolvedValue([{ name: database, isSystem: false }])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([{ name: 'HESPER_OWNER' }])
    vi.spyOn(api, 'listTables').mockResolvedValue([
      { database, schema: 'HESPER_OWNER', name: 'ORDERS', engine: 'Heap', estimatedRows: 1 },
    ])
    vi.spyOn(api, 'listViews').mockResolvedValue([
      { database, schema: 'HESPER_OWNER', name: 'V_A', kind: 'view' },
      { database, schema: 'HESPER_OWNER', name: 'V_B', kind: 'view' },
    ])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])

    let resolveFirstView!: (v: { kind: string; text: string }) => void
    const viewDefSpy = vi
      .spyOn(api, 'getViewDefinition')
      .mockImplementationOnce(() => new Promise((resolve) => { resolveFirstView = resolve }))
      .mockResolvedValueOnce({ kind: 'query_text', text: 'SELECT 2 FROM DUAL' })
    const tableDdlSpy = vi.spyOn(api, 'getTableDDL').mockResolvedValue('CREATE TABLE ORDERS ...')
    const writeClip = vi.spyOn(clipboard, 'copyToClipboard').mockResolvedValue(true)

    const overviewTab = (await ws.openDatabaseOverview(connectionId, database, 'HESPER_OWNER'))!
    ws.setOverviewSection(overviewTab.id, 'views')
    await flushPromises()
    const view = mount(DatabaseOverviewView, { props: { tab: overviewTab, active: true } })
    await flushPromises()

    await view.get('[data-testid="overview-row-check-V_A"]').trigger('change')
    await view.get('[data-testid="overview-row-check-V_B"]').trigger('change')
    await view.get('[data-testid="overview-batch-copy-ddl"]').trigger('click')
    expect(viewDefSpy).toHaveBeenCalledTimes(1)

    // Switch section to tables while the first view-definition request is still pending.
    overviewTab.activeSection = 'tables'
    await nextTick()
    resolveFirstView({ kind: 'query_text', text: 'SELECT 1 FROM DUAL' })
    await flushPromises()

    expect(viewDefSpy).toHaveBeenCalledTimes(2)
    expect(viewDefSpy).toHaveBeenNthCalledWith(1, connectionId, database, 'HESPER_OWNER', 'V_A')
    expect(viewDefSpy).toHaveBeenNthCalledWith(2, connectionId, database, 'HESPER_OWNER', 'V_B')
    expect(tableDdlSpy).not.toHaveBeenCalled()
    expect(writeClip).toHaveBeenCalledWith('SELECT 1 FROM DUAL\n\nSELECT 2 FROM DUAL')
    const ui = useUiStore()
    expect(ui.toasts.some((t) => t.message.includes('已复制 2 个视图的声明'))).toBe(true)
    expect(ui.toasts.some((t) => t.message.includes('DDL'))).toBe(false)
  })

  it('discards stale ConnectionModal test replies and clears identity feedback when target service is edited', async () => {
    useUiStore().openNewConnectionModal()
    const modal = mount(ConnectionModal)
    await modal.findAll('button').find((button) => button.text() === 'Oracle')!.trigger('click')
    const serviceInput = modal.get('input[placeholder*="FREEPDB1"]')
    await serviceInput.setValue('SVC_A')

    let resolveTestA!: (v: Awaited<ReturnType<typeof api.testConnection>>) => void
    vi.spyOn(api, 'testConnection').mockImplementationOnce(
      () => new Promise((resolve) => { resolveTestA = resolve }),
    )
    const testBtn = modal.findAll('button').find((button) => button.text() === '测试连接')!
    await testBtn.trigger('click')

    // Edit service from SVC_A to SVC_B while test A is still in-flight: stale reply must be ignored.
    await serviceInput.setValue('SVC_B')
    resolveTestA({
      success: true,
      detectedType: EngineType.EngineOracle,
      serverVersion: '23.26.4.0.0',
      currentSchema: 'HESPER_QA',
      serverService: 'svc_a',
      serverPdb: 'PDB_A',
      transportMode: 'TCP',
      latencyMs: 11,
      capabilities: oracleReadOnlyConnection().capabilities,
    })
    await flushPromises()
    expect(modal.find('[data-testid="test-connection-identity"]').exists()).toBe(false)

    // Testing SVC_B displays B's identity, and editing SVC_B -> SVC_C clears it immediately.
    vi.spyOn(api, 'testConnection').mockResolvedValueOnce({
      success: true,
      detectedType: EngineType.EngineOracle,
      serverVersion: '23.26.4.0.0',
      currentSchema: 'HESPER_QA',
      serverService: 'svc_b',
      serverPdb: 'PDB_B',
      transportMode: 'TCP',
      latencyMs: 8,
      capabilities: oracleReadOnlyConnection().capabilities,
    })
    await testBtn.trigger('click')
    await flushPromises()
    expect(modal.get('[data-testid="test-connection-identity"]').text()).toContain('PDB: PDB_B')

    await serviceInput.setValue('SVC_C')
    await nextTick()
    expect(modal.find('[data-testid="test-connection-identity"]').exists()).toBe(false)
  })

  it('preserves Force Disconnect on graceful-cancel failure, applies superseded schemaChanges, and ignores stale forceAbort errors', async () => {
    const conns = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const ws = useWorkspaceStore()
    const ui = useUiStore()
    const mysqlConnId = 'mysql-race'
    conns.connections = [makeConn({ id: mysqlConnId, name: 'MySQL', driver: EngineType.EngineMySQL })]
    conns.activeMap[mysqlConnId] = makeConnectResult({
      connectionId: mysqlConnId,
      detectedType: EngineType.EngineMySQL,
      currentDb: 'appdb',
      capabilities: { ...makeConnectResult().capabilities, hasSchemas: false },
    })
    schemaStore.setDatabases(mysqlConnId, [{ name: 'appdb', isSystem: false }, { name: 'olddb', isSystem: false }])
    vi.spyOn(api, 'listDatabases').mockResolvedValue([{ name: 'appdb', isSystem: false }])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue({ database: 'appdb', schema: '', tables: {} })
    vi.spyOn(api, 'openTabSession').mockResolvedValueOnce({
      tabId: 'q-mysql-1',
      connectionId: mysqlConnId,
      currentDb: 'appdb',
      currentDbKnown: true,
      currentSchema: '',
      currentSchemaKnown: false,
      contextVersion: 1,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      serverConnId: '10',
      readOnly: false,
    })
    vi.spyOn(api, 'browseTable').mockResolvedValueOnce({
      columns: [],
      rows: [],
      page: 1,
      pageSize: 200,
      hasMore: false,
      totalKnown: true,
      totalRows: 0,
      durationMs: 1,
      executedSql: 'SELECT * FROM t',
      stableOrderUsed: true,
      editability: {
        canWrite: false,
        rowIdentity: RowIdentityKind.RowIdentityNone,
        keyColumns: [],
        batchTransactional: true,
        storageEngine: 'InnoDB',
        reasons: [],
      },
    })
    vi.spyOn(api, 'getTableDetail').mockResolvedValueOnce({
      database: 'olddb',
      schema: '',
      name: 't',
      engine: 'InnoDB',
      columns: [],
      indexes: [],
      editability: {
        canWrite: false,
        rowIdentity: RowIdentityKind.RowIdentityNone,
        keyColumns: [],
        batchTransactional: true,
        storageEngine: 'InnoDB',
        reasons: [],
      },
    })

    const browseTab = (await ws.openTableBrowse(mysqlConnId, 'olddb', '', 't'))!
    const qTab = (await ws.openQueryTab(mysqlConnId, 'appdb'))!
    await flushPromises()

    const applyChangesSpy = vi.spyOn(schemaStore, 'applySchemaChanges').mockResolvedValue()
    let resolveExecA!: (v: Awaited<ReturnType<typeof api.executeSQL>>) => void
    let resolveExecB!: (v: Awaited<ReturnType<typeof api.executeSQL>>) => void
    let rejectStaleAbort!: (err: unknown) => void
    vi.spyOn(api, 'executeSQL')
      .mockImplementationOnce(() => new Promise((resolve) => { resolveExecA = resolve }))
      .mockImplementationOnce(() => new Promise((resolve) => { resolveExecB = resolve }))

    // 1. Graceful-cancel engine returning session_lost must KEEP running=true & cancelPending=true
    // so Force Disconnect remains available while the statement still holds execMu.
    const execAPromise = ws.executeQuery(qTab.id, { sqlOverride: 'DROP DATABASE olddb; SELECT SLEEP(60);', runMode: 'all', cursorOffset: 0 })
    const execAId = qTab.activeExecId
    vi.spyOn(api, 'cancelExecution').mockResolvedValueOnce({
      tabId: qTab.id,
      execId: execAId,
      status: 'session_lost',
      sessionState: SessionState.SessionLost,
      sessionEpoch: 2,
      message: '无法建立旁路取消连接，原会话已停止复用',
    })
    await ws.cancelQuery(qTab.id)
    expect(qTab.sessionState).toBe(SessionState.SessionLost)
    expect(qTab.running).toBe(true)
    expect(qTab.cancelPending).toBe(true)
    expect(qTab.activeExecId).toBe(execAId)

    // 2. Two forceAbort calls race: first succeeds (epoch 3), user reconnects (epoch 4) and starts query B;
    // second forceAbort later rejects with a transport error -> must NOT overwrite query B's banner or toast!
    vi.spyOn(api, 'forceAbortSession')
      .mockResolvedValueOnce({
        tabId: qTab.id,
        connectionId: mysqlConnId,
        currentDb: 'appdb',
        currentDbKnown: true,
        currentSchema: '',
        currentSchemaKnown: false,
        contextVersion: 1,
        sessionState: SessionState.SessionLost,
        sessionEpoch: 3,
        serverConnId: '10',
        readOnly: false,
      })
      .mockImplementationOnce(() => new Promise((_, reject) => { rejectStaleAbort = reject }))
    vi.spyOn(api, 'reconnectTabSession').mockResolvedValueOnce({
      tabId: qTab.id,
      connectionId: mysqlConnId,
      currentDb: 'appdb',
      currentDbKnown: true,
      currentSchema: '',
      currentSchemaKnown: false,
      contextVersion: 2,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 4,
      serverConnId: '11',
      readOnly: false,
    })

    const abort1 = ws.forceAbortQuery(qTab.id)
    const abort2 = ws.forceAbortQuery(qTab.id)
    await abort1
    expect(qTab.running).toBe(false)
    await ws.reconnectQueryTab(qTab.id)
    const execBPromise = ws.executeQuery(qTab.id, { sqlOverride: 'SELECT 2', runMode: 'all', cursorOffset: 0 })
    const toastsBefore = ui.toasts.length

    rejectStaleAbort(new Error('transport closed'))
    await abort2
    expect(qTab.bannerError).toBeNull()
    expect(ui.toasts.length).toBe(toastsBefore)

    // 3. Superseded exec A finally resolves with committed DROP DATABASE schemaChanges:
    // Explorer caches are still invalidated & reconciled, WITHOUT stamping historical droppedNotice
    // onto a browse tab that may belong to a recreated replacement database.
    resolveExecA({
      tabId: qTab.id,
      execId: execAId,
      sessionState: SessionState.SessionLost,
      sessionEpoch: 3,
      currentDb: 'appdb',
      currentDbKnown: true,
      currentSchema: '',
      currentSchemaKnown: false,
      contextVersion: 1,
      totalMs: 500,
      executedAll: false,
      statements: [],
      schemaChanges: {
        databasesChanged: true,
        droppedDatabases: ['olddb'],
      },
    })
    await execAPromise
    expect(applyChangesSpy).toHaveBeenCalledWith(mysqlConnId, { databasesChanged: true, droppedDatabases: ['olddb'] })
    expect(browseTab.droppedNotice).toBe('')
    expect(qTab.running).toBe(true)

    resolveExecB({
      tabId: qTab.id,
      execId: qTab.activeExecId,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 4,
      currentDb: 'appdb',
      currentDbKnown: true,
      currentSchema: '',
      currentSchemaKnown: false,
      contextVersion: 2,
      totalMs: 3,
      executedAll: true,
      statements: [],
    })
    await execBPromise
    expect(qTab.running).toBe(false)
  })

  it('allows saved disconnected Oracle profile through openQuickQuery and App welcome screen', async () => {
    const conns = useConnectionsStore()
    const ws = useWorkspaceStore()
    const ui = useUiStore()
    const savedOracle = makeConn({
      id: connectionId,
      name: 'Oracle Saved Only',
      driver: EngineType.EngineOracle,
      readOnly: true,
      params: { host: '127.0.0.1', port: 1521, username: 'HESPER_QA', defaultDatabase: database, tls: { mode: 'disable' } },
    })
    conns.connections = [savedOracle]

    vi.spyOn(api, 'listConnections').mockResolvedValue([savedOracle])
    vi.spyOn(api, 'onSessionStateChanged').mockReturnValue(() => {})
    const appWrapper = mount(App)
    await flushPromises()
    expect(appWrapper.text()).toContain('在「Oracle Saved Only」新建查询')
    appWrapper.unmount()

    vi.spyOn(api, 'connect').mockResolvedValueOnce(oracleReadOnlyConnection())
    vi.spyOn(api, 'listDatabases').mockResolvedValue([{ name: database, isSystem: false }])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([{ name: 'HESPER_QA' }])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue({ database, schema: 'HESPER_QA', tables: {} })
    const openSessionSpy = vi.spyOn(api, 'openTabSession').mockResolvedValueOnce({
      tabId: 'q-quick-ora',
      connectionId,
      currentDb: database,
      currentDbKnown: true,
      currentSchema: 'HESPER_QA',
      currentSchemaKnown: true,
      contextVersion: 1,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      serverConnId: '1/9',
      readOnly: true,
    })

    ws.openQuickQuery()
    await flushPromises()

    expect(openSessionSpy).toHaveBeenCalledOnce()
    expect(ws.tabs).toHaveLength(1)
    expect(ws.tabs[0].kind).toBe('query')
    expect(ui.toasts.some((t) => t.message.includes('查看声明'))).toBe(false)
  })

  it('supports Oracle SSH + TCPS verify-full/mTLS form submission, default port switching, host-key & secret flow, and transportMode badges', async () => {
    const ui = useUiStore()
    const conns = useConnectionsStore()
    const ws = useWorkspaceStore()
    ui.openNewConnectionModal()
    const modal = mount(ConnectionModal, {
      global: { stubs: { teleport: true } },
    })
    await modal.findAll('button').find((button) => button.text() === 'Oracle')!.trigger('click')
    const hostInput = modal.findAll('input[type="text"]').find((i) => (i.element as HTMLInputElement).value === '127.0.0.1')!
    const portInput = modal.get('input[type="number"]')
    const serviceInput = modal.get('input[placeholder*="FREEPDB1"]')
    const tlsSelect = modal.get('[data-testid="tls-mode-select"]')

    expect((portInput.element as HTMLInputElement).value).toBe('1521')
    await hostInput.setValue('oracle-db.internal')
    await serviceInput.setValue(database)

    // Switching TCP -> TCPS verify-full auto-switches default port 1521 -> 2484 and back;
    // explicit user input (even 1521 or custom 12484) is preserved across TLS mode changes.
    await tlsSelect.setValue('verify-full')
    expect((portInput.element as HTMLInputElement).value).toBe('2484')
    await tlsSelect.setValue('disable')
    expect((portInput.element as HTMLInputElement).value).toBe('1521')
    await portInput.setValue('1521')
    await tlsSelect.setValue('verify-full')
    expect((portInput.element as HTMLInputElement).value).toBe('1521')
    await portInput.setValue('12484')
    await tlsSelect.setValue('disable')
    await tlsSelect.setValue('verify-full')
    expect((portInput.element as HTMLInputElement).value).toBe('12484')

    // Fill CA + paired mTLS client cert/key and enable SSH tunnel.
    await modal.get('[data-testid="tls-ca-input"]').setValue('/etc/oracle/ca.pem')
    await modal.get('[data-testid="tls-cert-input"]').setValue('/etc/oracle/client.pem')
    await modal.get('[data-testid="tls-key-input"]').setValue('/etc/oracle/client.key')
    await modal.get('[data-testid="ssh-enabled-checkbox"]').setValue(true)
    await modal.get('[data-testid="ssh-host-input"]').setValue('bastion.internal')
    await modal.get('[data-testid="ssh-username-input"]').setValue('ops')
    await modal.get('[data-testid="ssh-save-credential-checkbox"]').setValue(false)

    expect(modal.get('[data-testid="oracle-ssh-tcps-note"]').text()).toContain('oracle-db.internal')

    const trustSpy = vi.spyOn(api, 'trustSSHHostKey').mockResolvedValue()
    const testSpy = vi
      .spyOn(api, 'testConnection')
      .mockResolvedValueOnce({
        success: false,
        detectedType: EngineType.EngineOracle,
        serverVersion: '',
        latencyMs: 5,
        capabilities: oracleReadOnlyConnection().capabilities,
        error: {
          code: ErrorCode.ErrTunnelFailed,
          message: '首次连接 SSH 主机',
          retrySafe: false,
          hostKeyChallenge: {
            hostPort: 'bastion.internal:22',
            algorithm: 'ssh-ed25519',
            fingerprint: 'SHA256:oracle-bastion',
            mismatch: false,
          },
        },
      })
      .mockResolvedValueOnce({
        success: false,
        detectedType: EngineType.EngineOracle,
        serverVersion: '',
        latencyMs: 6,
        capabilities: oracleReadOnlyConnection().capabilities,
        error: {
          code: ErrorCode.ErrAuthFailed,
          message: '请输入 SSH 密码',
          retrySafe: false,
          sshAuthPrompt: {
            connectionId: '',
            hostPort: 'bastion.internal:22',
            username: 'ops',
            authMethod: 'password',
            reason: '请输入 SSH 密码',
          },
        },
      })
      .mockResolvedValueOnce({
        success: true,
        detectedType: EngineType.EngineOracle,
        serverVersion: '23.26.4.0.0',
        currentSchema: 'HESPER_QA',
        serverService: 'freepdb1',
        serverPdb: 'FREEPDB1',
        transportMode: 'SSH+TCPS (mTLS)',
        latencyMs: 18,
        capabilities: oracleReadOnlyConnection().capabilities,
      })

    const clickPromise = modal.get('[data-testid="test-connection-btn"]').trigger('click')
    await vi.waitFor(() => expect(ui.confirmDialog).not.toBeNull())
    ui.resolveConfirm(true)
    await vi.waitFor(() => expect(ui.sshSecretPrompt).not.toBeNull())
    ui.resolveSSHSecret({ secret: 'runtime-ssh-pw', saveSecret: false })
    await clickPromise
    await flushPromises()

    expect(trustSpy).toHaveBeenCalledWith('bastion.internal:22', 'ssh-ed25519', 'SHA256:oracle-bastion')
    expect(testSpy).toHaveBeenCalledTimes(3)
    const lastReq = testSpy.mock.calls[2][0]
    expect(lastReq).toMatchObject({
      driver: EngineType.EngineOracle,
      readOnly: true,
      sshPassword: 'runtime-ssh-pw',
      params: {
        host: 'oracle-db.internal',
        port: 12484,
        defaultDatabase: database,
        tls: {
          mode: 'verify-full',
          caCertPath: '/etc/oracle/ca.pem',
          certPath: '/etc/oracle/client.pem',
          keyPath: '/etc/oracle/client.key',
        },
        ssh: {
          enabled: true,
          host: 'bastion.internal',
          port: 22,
          username: 'ops',
          authMethod: 'password',
          saveCredential: false,
        },
      },
    })
    expect(modal.get('[data-testid="test-connection-identity"]').text()).toContain('传输: SSH+TCPS (mTLS)')

    // Switching back to disable strips hidden TLS cert paths from the request payload.
    await tlsSelect.setValue('disable')
    testSpy.mockResolvedValueOnce({
      success: true,
      detectedType: EngineType.EngineOracle,
      serverVersion: '23.26.4.0.0',
      currentSchema: 'HESPER_QA',
      serverService: 'freepdb1',
      serverPdb: 'FREEPDB1',
      transportMode: 'SSH+TCP',
      latencyMs: 9,
      capabilities: oracleReadOnlyConnection().capabilities,
    })
    await modal.get('[data-testid="test-connection-btn"]').trigger('click')
    await flushPromises()
    const tcpReq = testSpy.mock.calls[3][0]
    expect(tcpReq.params.tls).toEqual({ mode: 'disable' })
    expect(modal.get('[data-testid="test-connection-identity"]').text()).toContain('传输: SSH+TCP')
    ui.closeConnectionModal()

    // Verify exact TransportMode strings across ExplorerSidebar, DatabaseOverviewView, and QueryTabView.
    conns.connections = [
      makeConn({
        id: connectionId,
        name: 'Oracle SSH TCPS',
        driver: EngineType.EngineOracle,
        readOnly: true,
        params: {
          host: 'oracle-db.internal',
          port: 2484,
          username: 'HESPER_QA',
          defaultDatabase: database,
          tls: { mode: 'verify-full' },
          ssh: { enabled: true, host: 'bastion.internal', port: 22, username: 'ops', authMethod: 'agent', saveCredential: false },
        },
      }),
    ]
    conns.activeMap[connectionId] = oracleReadOnlyConnection({ transportMode: 'SSH+TCPS (verify-full)' })
    useSchemaStore().setDatabases(connectionId, [{ name: database, isSystem: false }])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([{ name: 'HESPER_OWNER' }])
    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue({ database, schema: 'HESPER_OWNER', tables: {} })
    vi.spyOn(api, 'openTabSession').mockResolvedValueOnce({
      tabId: 'q-tcps-1',
      connectionId,
      currentDb: database,
      currentDbKnown: true,
      currentSchema: 'HESPER_OWNER',
      currentSchemaKnown: true,
      contextVersion: 1,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      serverConnId: '1/88',
      serverService: 'freepdb1',
      serverPdb: 'FREEPDB1',
      transportMode: 'SSH+TCPS (verify-full)',
      readOnly: true,
    })

    const sidebar = mount(ExplorerSidebar)
    const connRow = sidebar.get('[data-testid="explorer-conn-row"]')
    expect(connRow.text()).toContain('SSH+TCPS (verify-full)')
    expect(connRow.find('[title*="传输: SSH+TCPS (verify-full)"]').exists()).toBe(true)

    const overviewTab = (await ws.openDatabaseOverview(connectionId, database, 'HESPER_OWNER'))!
    const overview = mount(DatabaseOverviewView, { props: { tab: overviewTab, active: true } })
    await flushPromises()
    expect(overview.get('[data-testid="overview-oracle-identity-badge"]').text()).toContain('SSH+TCPS (verify-full)')

    const qTab = (await ws.openQueryTab(connectionId, database, 'HESPER_OWNER'))!
    const qView = mount(QueryTabView, { props: { tab: qTab, active: true } })
    await flushPromises()
    expect(qView.get('[data-testid="query-oracle-identity-pill"]').text()).toContain('SSH+TCPS (verify-full)')
  })

  it('prevents disallowed Oracle TLS modes and half-configured mTLS client keypairs before calling backend APIs', async () => {
    const ui = useUiStore()
    const conns = useConnectionsStore()
    const testSpy = vi.spyOn(api, 'testConnection')
    const saveSpy = vi.spyOn(conns, 'saveConnection')

    // 1. Switching from MySQL require -> Oracle coerces tlsMode to disable.
    ui.openNewConnectionModal()
    const modal = mount(ConnectionModal, { global: { stubs: { teleport: true } } })
    await modal.get('[data-testid="tls-mode-select"]').setValue('require')
    await modal.findAll('button').find((button) => button.text() === 'Oracle')!.trigger('click')
    expect((modal.get('[data-testid="tls-mode-select"]').element as HTMLSelectElement).value).toBe('disable')
    expect(modal.find('[data-testid="tls-cert-section"]').exists()).toBe(false)

    // 2. Half-configured mTLS (cert without key) is blocked locally for both test and save.
    await modal.get('input[placeholder*="FREEPDB1"]').setValue(database)
    await modal.get('[data-testid="tls-mode-select"]').setValue('verify-full')
    await modal.get('[data-testid="tls-cert-input"]').setValue('/etc/oracle/client.pem')
    await modal.get('[data-testid="test-connection-btn"]').trigger('click')
    expect(modal.text()).toContain('必须成对填写')
    await modal.get('form').trigger('submit')
    expect(testSpy).not.toHaveBeenCalled()
    expect(saveSpy).not.toHaveBeenCalled()
    ui.closeConnectionModal()

    // 3. Editing a legacy Oracle profile saved with unsupported TLS mode (require / prefer / verify-ca) warns & blocks RPCs.
    for (const badMode of ['prefer', 'require', 'verify-ca'] as const) {
      ui.openEditConnectionModal(
        makeConn({
          id: `legacy-${badMode}`,
          name: `Legacy Oracle ${badMode}`,
          driver: EngineType.EngineOracle,
          readOnly: true,
          params: {
            host: '127.0.0.1',
            port: 1521,
            username: 'HESPER_QA',
            defaultDatabase: database,
            tls: { mode: badMode },
          },
        }),
      )
      await nextTick()
      expect(modal.get('[data-testid="oracle-tls-helper"]').text()).toContain(`(${badMode})`)
      expect(modal.find('[data-testid="tls-cert-section"]').exists()).toBe(false)
      await modal.get('[data-testid="test-connection-btn"]').trigger('click')
      expect(modal.text()).toContain('Oracle 仅支持 disable (TCP) 与 verify-full (TCPS / mTLS)')
      await modal.get('form').trigger('submit')
      expect(testSpy).not.toHaveBeenCalled()
      expect(saveSpy).not.toHaveBeenCalled()
      ui.closeConnectionModal()
    }

    // 4. Editing a saved Oracle profile with whitespace/uppercase ' VERIFY-FULL ' normalizes to 'verify-full',
    //    defaults stored port 0 -> 2484 (while preserving explicit nonzero port 1521), and allows testing.
    ui.openEditConnectionModal(
      makeConn({
        id: 'oracle-edit-normalized-zero-port',
        name: 'Oracle VerifyFull Zero Port',
        driver: EngineType.EngineOracle,
        readOnly: true,
        params: {
          host: 'oracle-db.internal',
          port: 0,
          username: 'HESPER_QA',
          defaultDatabase: database,
          tls: { mode: ' VERIFY-FULL ', caCertPath: '/etc/oracle/ca.pem' },
        },
      }),
    )
    await nextTick()
    expect((modal.get('[data-testid="tls-mode-select"]').element as HTMLSelectElement).value).toBe('verify-full')
    expect((modal.get('[data-testid="connection-port-input"]').element as HTMLInputElement).value).toBe('2484')
    expect(modal.find('[data-testid="tls-cert-section"]').exists()).toBe(true)
    expect(modal.get('[data-testid="oracle-tls-helper"]').text()).not.toContain('不受 Oracle 支持')
    testSpy.mockResolvedValueOnce({
      success: true,
      detectedType: EngineType.EngineOracle,
      serverVersion: '23.26.4.0.0',
      currentSchema: 'HESPER_QA',
      serverService: 'freepdb1',
      serverPdb: 'FREEPDB1',
      transportMode: 'TCPS (verify-full)',
      latencyMs: 7,
      capabilities: oracleReadOnlyConnection().capabilities,
    })
    await modal.get('[data-testid="test-connection-btn"]').trigger('click')
    await flushPromises()
    expect(testSpy).toHaveBeenCalledTimes(1)
    expect(testSpy.mock.calls[0][0].params).toMatchObject({
      port: 2484,
      tls: { mode: 'verify-full', caCertPath: '/etc/oracle/ca.pem' },
    })
    ui.closeConnectionModal()

    ui.openEditConnectionModal(
      makeConn({
        id: 'oracle-edit-explicit-1521',
        name: 'Oracle VerifyFull Port 1521',
        driver: EngineType.EngineOracle,
        readOnly: true,
        params: {
          host: 'oracle-db.internal',
          port: 1521,
          username: 'HESPER_QA',
          defaultDatabase: database,
          tls: { mode: 'verify-full' },
        },
      }),
    )
    await nextTick()
    expect((modal.get('[data-testid="connection-port-input"]').element as HTMLInputElement).value).toBe('1521')
    ui.closeConnectionModal()
  })

  it('lists Oracle Materialized Views (read-only definition & copy, never browse/DROP) and Sequences (read-only metadata & copy, DROP disabled)', async () => {
    const conns = useConnectionsStore()
    const ws = useWorkspaceStore()
    const ui = useUiStore()
    const mvDDL = 'CREATE MATERIALIZED VIEW "HESPER_OWNER"."MV_ORDER_SUMMARY" AS SELECT "STATE", COUNT(*) FROM "HESPER_OWNER"."ORDERS" GROUP BY "STATE"'
    const mvQueryBody = 'SELECT "STATE", COUNT(*) FROM "HESPER_OWNER"."ORDERS" GROUP BY "STATE"'
    const seqMeta = 'min=1, max=999999, inc=10, cache=20, cycle=N, last=100'

    conns.connections = [
      makeConn({
        id: connectionId,
        name: 'Oracle Catalog',
        driver: EngineType.EngineOracle,
        readOnly: true,
        params: { host: '127.0.0.1', port: 1521, username: 'HESPER_QA', defaultDatabase: database, tls: { mode: 'disable' } },
      }),
    ]
    vi.spyOn(api, 'connect').mockResolvedValue(oracleReadOnlyConnection())
    vi.spyOn(api, 'listDatabases').mockResolvedValue([{ name: database, isSystem: false }])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([{ name: 'HESPER_OWNER' }])
    vi.spyOn(api, 'listTables').mockResolvedValue([
      { database, schema: 'HESPER_OWNER', name: 'ORDERS', engine: 'Heap', estimatedRows: 5 },
    ])
    vi.spyOn(api, 'listViews').mockResolvedValue([
      { database, schema: 'HESPER_OWNER', name: 'V_ORDERS_SHORT', kind: 'view' },
      { database, schema: 'HESPER_OWNER', name: 'MV_ORDER_SUMMARY', kind: 'matview', comment: '订单按状态汇总物化视图' },
    ])
    const seqSpy = vi.spyOn(api, 'listSequences').mockResolvedValue([
      { database, schema: 'HESPER_OWNER', name: 'SEQ_ORDER_NO', kind: 'sequence', comment: seqMeta },
    ])
    const viewDefSpy = vi
      .spyOn(api, 'getViewDefinition')
      .mockResolvedValueOnce({ kind: 'ddl', text: mvDDL })
      .mockResolvedValueOnce({ kind: 'query_text', text: mvQueryBody })
      .mockResolvedValueOnce({ kind: 'query_text', text: mvQueryBody })
    const browseSpy = vi.spyOn(api, 'browseTable')
    const previewCleanupSpy = vi.spyOn(api, 'previewCleanup')
    const dropSpy = vi.spyOn(api, 'dropObjects')
    const writeClip = vi.spyOn(clipboard, 'copyToClipboard').mockResolvedValue(true)

    // 1. ExplorerSidebar: MatView badge, definition modal (ddl), Sequence row + copy name, NEVER browseTable.
    const sidebar = mount(ExplorerSidebar)
    const modal = mount(TableDdlModal)
    await sidebar.get('.cursor-pointer').trigger('click')
    await flushPromises()
    expect(seqSpy).toHaveBeenCalledWith(connectionId, database, 'HESPER_OWNER')

    const mvNode = sidebar.get('[data-object-kind="matview"]')
    expect(mvNode.get('[data-testid="explorer-matview-badge"]').text()).toBe('物化')
    await mvNode.trigger('dblclick')
    await flushPromises()
    expect(viewDefSpy).toHaveBeenNthCalledWith(1, connectionId, database, 'HESPER_OWNER', 'MV_ORDER_SUMMARY')
    expect(modal.text()).toContain('物化视图声明')
    expect(modal.get('pre').element.textContent).toBe(mvDDL)
    writeClip.mockClear()
    await modal.findAll('button').find((b) => b.text() === '复制 DDL')!.trigger('click')
    expect(writeClip).toHaveBeenCalledTimes(1)
    expect(writeClip).toHaveBeenCalledWith(mvDDL)
    ui.closeTableDdl()

    const seqRow = sidebar.get('[data-testid="explorer-sequence-row"]')
    expect(seqRow.attributes('title')).toContain(seqMeta)
    const seqCopyBtn = seqRow.get('button[title="复制序列名"]')
    expect(seqCopyBtn.classes()).not.toContain('hidden')
    expect(seqCopyBtn.classes()).toContain('focus-visible:opacity-100')
    writeClip.mockClear()
    await seqCopyBtn.trigger('click')
    expect(writeClip).toHaveBeenCalledTimes(1)
    expect(writeClip).toHaveBeenCalledWith('HESPER_OWNER.SEQ_ORDER_NO')

    // 2. DatabaseOverviewView Views tab: MatView opens query_text definition on dblclick / 查看声明, copy works, DROP disabled.
    const overviewTab = (await ws.openDatabaseOverview(connectionId, database, 'HESPER_OWNER'))!
    const overview = mount(DatabaseOverviewView, { props: { tab: overviewTab, active: true } })
    await flushPromises()

    await overview.get('[data-testid="overview-section-views"]').trigger('click')
    await flushPromises()
    const mvRow = overview.get('[data-object-name="MV_ORDER_SUMMARY"]')
    expect(mvRow.attributes('data-object-kind')).toBe('matview')
    expect(mvRow.text()).toContain('物化视图')
    expect(mvRow.text()).not.toContain('浏览')

    await mvRow.trigger('dblclick')
    await flushPromises()
    expect(viewDefSpy).toHaveBeenNthCalledWith(2, connectionId, database, 'HESPER_OWNER', 'MV_ORDER_SUMMARY')
    expect(modal.text()).toContain('查询正文 (当前账号无法读取完整 DDL)')
    expect(modal.get('pre').element.textContent).toBe(mvQueryBody)
    writeClip.mockClear()
    await modal.findAll('button').find((b) => b.text() === '复制查询正文')!.trigger('click')
    expect(writeClip).toHaveBeenCalledTimes(1)
    expect(writeClip).toHaveBeenCalledWith(mvQueryBody)
    ui.closeTableDdl()

    // Row overflow menu on MatView: 复制视图声明 works, 删除物化视图 disabled.
    await overview.get('[data-testid="overview-row-menu-btn-MV_ORDER_SUMMARY"]').trigger('click')
    const menu = overview.get('[data-testid="overview-row-menu"]')
    const menuDrop = menu.get('[data-testid="overview-row-menu-drop"]')
    expect(menuDrop.text()).toContain('删除物化视图')
    expect((menuDrop.element as HTMLButtonElement).disabled).toBe(true)
    writeClip.mockClear()
    await menu.findAll('button').find((b) => b.text() === '复制视图声明')!.trigger('click')
    await flushPromises()
    expect(viewDefSpy).toHaveBeenNthCalledWith(3, connectionId, database, 'HESPER_OWNER', 'MV_ORDER_SUMMARY')
    expect(writeClip).toHaveBeenCalledTimes(1)
    expect(writeClip).toHaveBeenCalledWith(mvQueryBody)

    // 3. DatabaseOverviewView Sequences tab: lists sequence metadata, copy works, row & batch DROP disabled, dblclick is no-op.
    await overview.get('[data-testid="overview-section-sequences"]').trigger('click')
    await flushPromises()
    const overviewSeqRow = overview.get('[data-object-name="SEQ_ORDER_NO"]')
    expect(overviewSeqRow.text()).toContain(seqMeta)
    await overviewSeqRow.trigger('dblclick')
    writeClip.mockClear()
    await overview.get('[data-testid="overview-row-copy-seq-SEQ_ORDER_NO"]').trigger('click')
    expect(writeClip).toHaveBeenCalledTimes(1)
    expect(writeClip).toHaveBeenCalledWith('HESPER_OWNER.SEQ_ORDER_NO')

    const rowDropSeq = overview.get('[data-testid="overview-row-drop-seq-SEQ_ORDER_NO"]')
    expect((rowDropSeq.element as HTMLButtonElement).disabled).toBe(true)
    await rowDropSeq.trigger('click')

    await overview.get('[data-testid="overview-row-check-SEQ_ORDER_NO"]').trigger('change')
    expect((overview.get('[data-testid="overview-batch-drop"]').element as HTMLButtonElement).disabled).toBe(true)
    expect(overview.find('[data-testid="overview-batch-copy-ddl"]').exists()).toBe(false)
    await overview.get('[data-testid="overview-batch-drop"]').trigger('click')

    expect(browseSpy).not.toHaveBeenCalled()
    expect(previewCleanupSpy).not.toHaveBeenCalled()
    expect(dropSpy).not.toHaveBeenCalled()
    expect(ui.cleanupModal).toBeNull()
  })

  it('defaults new Oracle profiles to read-only while allowing opt-in writable mode and preserving saved writable profiles on edit', async () => {
    const ui = useUiStore()
    ui.openNewConnectionModal()
    const modal = mount(ConnectionModal, { global: { stubs: { teleport: true } } })
    await modal.findAll('button').find((button) => button.text() === 'Oracle')!.trigger('click')
    await modal.get('input[placeholder*="FREEPDB1"]').setValue(database)

    const roCheckbox = modal.get('[data-testid="connection-readonly-checkbox"]')
    expect(roCheckbox.attributes('disabled')).toBeUndefined()
    expect((roCheckbox.element as HTMLInputElement).checked).toBe(true)
    expect(modal.get('[data-testid="oracle-readonly-helper"]').text()).toContain('取消勾选后可启用参数化事务网格编辑与对象清理')

    // Explicitly uncheck read-only -> opt into writable grid & cleanup while SQL workbench stays restricted RO.
    await roCheckbox.setValue(false)
    expect((roCheckbox.element as HTMLInputElement).checked).toBe(false)
    expect(modal.get('[data-testid="oracle-readonly-helper"]').text()).toContain('已开放参数化事务网格编辑')
    expect(modal.get('[data-testid="oracle-readonly-helper"]').text()).toContain('SQL 查询工作台仍保持受限只读查询')

    const testSpy = vi.spyOn(api, 'testConnection').mockResolvedValueOnce({
      success: true,
      detectedType: EngineType.EngineOracle,
      serverVersion: '23.26.4.0.0',
      currentSchema: 'HESPER_OWNER',
      serverService: 'freepdb1',
      serverPdb: 'FREEPDB1',
      transportMode: 'TCP',
      latencyMs: 5,
      capabilities: oracleReadOnlyConnection().capabilities,
    })
    await modal.get('[data-testid="test-connection-btn"]').trigger('click')
    await flushPromises()
    expect(testSpy).toHaveBeenCalledOnce()
    expect(testSpy.mock.calls[0][0].readOnly).toBe(false)
    ui.closeConnectionModal()

    // Editing a saved writable Oracle profile preserves readOnly: false (never forces readOnly back to true).
    ui.openEditConnectionModal(
      makeConn({
        id: 'oracle-rw-1',
        name: 'Oracle Writable',
        driver: EngineType.EngineOracle,
        readOnly: false,
        params: { host: '127.0.0.1', port: 1521, username: 'HESPER_OWNER', defaultDatabase: database, tls: { mode: 'disable' } },
      }),
    )
    await nextTick()
    expect((modal.get('[data-testid="connection-readonly-checkbox"]').element as HTMLInputElement).checked).toBe(false)
    ui.closeConnectionModal()

    // Editing an existing non-Oracle writable profile and switching driver to Oracle resets readOnly to true,
    // while still allowing the user to explicitly uncheck to opt into writable Oracle mode.
    ui.openEditConnectionModal(
      makeConn({
        id: 'pg-rw-1',
        name: 'PG Writable',
        driver: EngineType.EnginePostgres,
        readOnly: false,
        params: { host: '127.0.0.1', port: 5432, username: 'postgres', defaultDatabase: 'postgres', tls: { mode: 'disable' } },
      }),
    )
    await nextTick()
    expect((modal.get('[data-testid="connection-readonly-checkbox"]').element as HTMLInputElement).checked).toBe(false)
    await modal.findAll('button').find((button) => button.text() === 'Oracle')!.trigger('click')
    await nextTick()
    const switchedRoCheckbox = modal.get('[data-testid="connection-readonly-checkbox"]')
    expect((switchedRoCheckbox.element as HTMLInputElement).checked).toBe(true)
    await switchedRoCheckbox.setValue(false)
    expect((switchedRoCheckbox.element as HTMLInputElement).checked).toBe(false)
    ui.closeConnectionModal()
  })

  it('enables transactional grid editing, ChangePlan :1/:2 preview & commit, empty-string=NULL hints, and keyless insert-only on writable Oracle while locking read-only Oracle', async () => {
    const conns = useConnectionsStore()
    const ws = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const ui = useUiStore()
    const rwConnId = 'oracle-grid-rw'

    conns.connections = [
      makeConn({
        id: rwConnId,
        name: 'Oracle Writable',
        driver: EngineType.EngineOracle,
        envColor: 'green',
        readOnly: false,
        params: { host: '127.0.0.1', port: 1521, username: 'HESPER_OWNER', defaultDatabase: database, tls: { mode: 'disable' } },
      }),
    ]
    conns.activeMap[rwConnId] = oracleReadOnlyConnection({ connectionId: rwConnId, currentSchema: 'HESPER_OWNER' })

    const keyedEditability = {
      canWrite: true,
      rowIdentity: RowIdentityKind.RowIdentityPrimaryKey,
      keyColumns: ['ORDER_ID'],
      batchTransactional: true,
      storageEngine: 'Heap',
      reasons: [],
    }
    const keyedDetail = {
      database,
      schema: 'HESPER_OWNER',
      name: 'ORDERS',
      engine: 'Heap',
      columns: [
        {
          name: 'ORDER_ID',
          dataType: 'NUMBER',
          columnType: 'NUMBER(18)',
          nullable: false,
          isPrimaryKey: true,
          autoIncrement: false,
          identityKind: 'always',
          ordinalPos: 1,
          hasDefault: false,
          insertable: false,
          updatable: false,
          readOnlyReason: 'IDENTITY ALWAYS 列不可手动写入',
        },
        {
          name: 'NOTE',
          dataType: 'VARCHAR2',
          columnType: 'VARCHAR2(200 CHAR)',
          nullable: true,
          isPrimaryKey: false,
          autoIncrement: false,
          ordinalPos: 2,
          hasDefault: false,
          insertable: true,
          updatable: true,
        },
        {
          name: 'VIRT_COL',
          dataType: 'NUMBER',
          columnType: 'NUMBER',
          nullable: true,
          isPrimaryKey: false,
          autoIncrement: false,
          generatedKind: 'virtual',
          ordinalPos: 3,
          hasDefault: false,
          insertable: false,
          updatable: false,
          readOnlyReason: '虚拟生成列不可写入',
        },
      ],
      indexes: [],
      editability: keyedEditability,
    }
    const browseResp = {
      columns: [
        { name: 'ORDER_ID', databaseType: 'NUMBER(18)', kind: ValueKind.KindInt, nullable: false, isPrimaryKey: true },
        { name: 'NOTE', databaseType: 'VARCHAR2(200 CHAR)', kind: ValueKind.KindString, nullable: true },
        { name: 'VIRT_COL', databaseType: 'NUMBER', kind: ValueKind.KindDecimal, nullable: true },
      ],
      rows: [
        [
          { kind: ValueKind.KindInt, text: '1' },
          { kind: ValueKind.KindString, text: 'initial' },
          { kind: ValueKind.KindDecimal, text: '2' },
        ],
      ],
      page: 1,
      pageSize: 200,
      hasMore: false,
      totalKnown: false,
      totalRows: 0,
      durationMs: 4,
      executedSql: 'SELECT "ORDER_ID", "NOTE", "VIRT_COL" FROM "HESPER_OWNER"."ORDERS"',
      stableOrderUsed: true,
      tableIdentity: {
        databaseOid: 1001,
        schemaOid: 2002,
        relationOid: 3003,
      },
      editability: keyedEditability,
    }
    vi.spyOn(api, 'browseTable').mockResolvedValue(browseResp)
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(keyedDetail)
    const previewSpy = vi.spyOn(api, 'previewGridChanges').mockImplementationOnce(async (req) => {
      expect(req.tableIdentity).toEqual(browseResp.tableIdentity)
      return {
        planId: 'ora-plan-1',
        isProduction: false,
        deleteCount: 0,
        updateCount: 1,
        insertCount: 1,
        steps: [
          {
            index: 0,
            op: 'update',
            rowKey: 'row-1',
            sql: 'UPDATE "HESPER_OWNER"."ORDERS" SET "NOTE" = :1 WHERE "ORDER_ID" = :2 AND "NOTE" = :3',
            previewSql: 'UPDATE "HESPER_OWNER"."ORDERS" SET "NOTE" = \'updated\' WHERE "ORDER_ID" = 1 AND "NOTE" = \'initial\'',
            params: ['updated', '1', 'initial'],
          },
          {
            index: 1,
            op: 'insert',
            rowKey: 'insert-1',
            sql: 'INSERT INTO "HESPER_OWNER"."ORDERS" ("NOTE") VALUES (:1)',
            previewSql: 'INSERT INTO "HESPER_OWNER"."ORDERS" ("NOTE") VALUES (\'new-row\')',
            params: ['new-row'],
          },
        ],
      }
    })
    const applySpy = vi.spyOn(api, 'applyGridChanges').mockResolvedValueOnce({
      planId: 'ora-plan-1',
      outcome: GridApplyOutcome.GridApplyCommitted,
      appliedCount: 2,
      deleteCount: 0,
      updateCount: 1,
      insertCount: 1,
    })

    const tab = (await ws.openTableBrowse(rwConnId, database, 'HESPER_OWNER', 'ORDERS'))!
    await flushPromises()
    const wrapper = mount(
      {
        components: { TableBrowseView, ChangePlanModal },
        setup: () => ({ tab }),
        template: '<div><TableBrowseView :tab="tab" :active="true" /><ChangePlanModal /></div>',
      },
      { global: { stubs: { teleport: true } } },
    )
    await flushPromises()

    expect(wrapper.get('[data-testid="browse-editability-summary"]').text()).toContain('可编辑')
    expect((wrapper.get('[data-testid="browse-add-row-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    // Click row-1 NOTE cell -> delete button unlocks AND DataGrid displays Oracle empty-string=NULL hint.
    await wrapper.get('[data-row-key="row-1"][data-cell-col="1"]').trigger('click')
    await nextTick()
    expect((wrapper.get('[data-testid="browse-delete-row-btn"]').element as HTMLButtonElement).disabled).toBe(false)
    expect(wrapper.get('[data-testid="grid-oracle-empty-null-hint"]').text()).toContain('Oracle: 字符列 "" 等价 NULL')

    // Stage UPDATE + INSERT -> draft bar shows Oracle empty-string=NULL hint.
    gridEdit.setExistingCell(tab.id, 0, 'NOTE', browseResp.rows[0][1], {
      mode: CellInputMode.CellInputLiteral,
      text: 'updated',
    })
    const insKey = gridEdit.addInsertRow(tab.id)!
    gridEdit.setInsertCell(tab.id, insKey, 'NOTE', {
      mode: CellInputMode.CellInputLiteral,
      text: 'new-row',
    })
    await nextTick()
    expect(wrapper.get('[data-testid="oracle-empty-string-hint"]').text()).toContain('空字符串 "" 在服务端等价于 NULL')

    // Open ChangePlanModal -> verifies Oracle notice, :1/:2 parameterized template, and commits cleanly.
    await wrapper.get('[data-testid="browse-preview-commit-btn"]').trigger('click')
    await flushPromises()
    expect(previewSpy).toHaveBeenCalledOnce()
    expect(wrapper.get('[data-testid="change-plan-oracle-notice"]').text()).toContain(':1/:2 参数化绑定')
    const toggleBtns = wrapper.findAll('[data-testid="toggle-step-params-btn"]')
    await toggleBtns[0].trigger('click')
    expect(wrapper.get('[data-testid="change-plan-step-params"]').text()).toContain('SET "NOTE" = :1 WHERE "ORDER_ID" = :2')

    await wrapper.get('[data-testid="change-plan-submit-btn"]').trigger('click')
    await flushPromises()
    expect(applySpy).toHaveBeenCalledWith({ connectionId: rwConnId, planId: 'ora-plan-1' })
    expect(ui.changePlanTabId).toBeNull()
    expect(gridEdit.hasChanges(tab.id)).toBe(false)
    wrapper.unmount()

    // Keyless writable Oracle table: + 新增行 enabled, 删除行 disabled.
    const keylessEditability = {
      canWrite: true,
      rowIdentity: RowIdentityKind.RowIdentityNone,
      keyColumns: [],
      batchTransactional: true,
      storageEngine: 'Heap',
      reasons: [],
    }
    vi.spyOn(api, 'browseTable').mockResolvedValueOnce({ ...browseResp, stableOrderUsed: false, editability: keylessEditability })
    vi.spyOn(api, 'getTableDetail').mockResolvedValueOnce({ ...keyedDetail, name: 'KEYLESS_LOGS', editability: keylessEditability })
    const keylessTab = (await ws.openTableBrowse(rwConnId, database, 'HESPER_OWNER', 'KEYLESS_LOGS'))!
    await flushPromises()
    const keylessView = mount(TableBrowseView, { props: { tab: keylessTab, active: true } })
    await flushPromises()
    expect(keylessView.get('[data-testid="browse-editability-summary"]').text()).toContain('仅支持新增行')
    expect((keylessView.get('[data-testid="browse-add-row-btn"]').element as HTMLButtonElement).disabled).toBe(false)
    await keylessView.get('[data-row-key="row-1"][data-cell-col="1"]').trigger('click')
    expect((keylessView.get('[data-testid="browse-delete-row-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    keylessView.unmount()

    // Read-only Oracle profile locks both + 新增行 and 删除行 even when backend editability reports canWrite: true.
    conns.connections[0].readOnly = true
    const roView = mount(TableBrowseView, { props: { tab, active: true } })
    await flushPromises()
    expect(roView.get('[data-testid="browse-editability-summary"]').text()).toContain('只读连接')
    expect((roView.get('[data-testid="browse-add-row-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    await roView.get('[data-row-key="row-1"][data-cell-col="1"]').trigger('click')
    expect((roView.get('[data-testid="browse-delete-row-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    roView.unmount()
  })

  it('enables TRUNCATE/DROP cleanup UI on writable Oracle while keeping QueryTabView restricted read-only and read-only Oracle locked', async () => {
    const conns = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const ws = useWorkspaceStore()
    const ui = useUiStore()
    const rwConnId = 'oracle-cleanup-rw'

    conns.connections = [
      makeConn({
        id: rwConnId,
        name: 'Oracle Writable',
        driver: EngineType.EngineOracle,
        envColor: 'green',
        readOnly: false,
        params: { host: '127.0.0.1', port: 1521, username: 'HESPER_OWNER', defaultDatabase: database, tls: { mode: 'disable' } },
      }),
    ]
    conns.activeMap[rwConnId] = oracleReadOnlyConnection({ connectionId: rwConnId, currentSchema: 'HESPER_OWNER' })
    schemaStore.setDatabases(rwConnId, [{ name: database, isSystem: false }])
    vi.spyOn(api, 'listDatabases').mockResolvedValue([{ name: database, isSystem: false }])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([{ name: 'HESPER_OWNER' }])
    vi.spyOn(api, 'listTables').mockResolvedValue([
      { database, schema: 'HESPER_OWNER', name: 'SCRATCH_T', oid: 1001, engine: 'Heap', estimatedRows: 3 },
    ])
    vi.spyOn(api, 'listViews').mockResolvedValue([
      { database, schema: 'HESPER_OWNER', name: 'MV_SCRATCH', oid: 1002, kind: 'matview' },
    ])
    vi.spyOn(api, 'listSequences').mockResolvedValue([
      { database, schema: 'HESPER_OWNER', name: 'SEQ_SCRATCH', oid: 1003, kind: 'sequence', comment: 'min=1, max=999, inc=1, cache=20, cycle=N, last=1' },
      { database, schema: 'HESPER_OWNER', name: 'SEQ_SCRATCH_2', oid: 1004, kind: 'sequence', comment: 'min=1, max=999, inc=1, cache=20, cycle=N, last=1' },
    ])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue({ database, schema: 'HESPER_OWNER', tables: {} })
    vi.spyOn(api, 'openTabSession').mockResolvedValueOnce({
      tabId: 'q-ora-rw',
      connectionId: rwConnId,
      currentDb: database,
      currentDbKnown: true,
      currentSchema: 'HESPER_OWNER',
      currentSchemaKnown: true,
      contextVersion: 1,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      serverConnId: '1/55',
      serverService: 'freepdb1',
      serverPdb: 'FREEPDB1',
      transportMode: 'TCP',
      readOnly: false,
    })

    // 1. QueryTabView MUST keep 受限只读查询 badge and notice even when connection is writable!
    const qTab = (await ws.openQueryTab(rwConnId, database, 'HESPER_OWNER'))!
    const qView = mount(QueryTabView, { props: { tab: qTab, active: true } })
    await flushPromises()
    expect(qView.get('[data-testid="query-restricted-ro-badge"]').text()).toContain('受限只读查询')
    expect(qView.get('[data-testid="query-restricted-notice"]').text()).toContain('自由编辑器 SQL 保持只读，数据写入请使用表浏览事务网格')
    qView.unmount()

    // 2. DatabaseOverviewView + CleanupConfirmModal: TRUNCATE/DROP enabled on writable Oracle (tables, matviews, sequences).
    const previewCleanupSpy = vi
      .spyOn(api, 'previewCleanup')
      .mockResolvedValueOnce({
        action: CleanupAction.CleanupActionTruncate,
        engine: EngineType.EngineOracle,
        targetSnapshot: {
          connectionId: rwConnId,
          configVersion: 1,
          lifecycleEpoch: 1,
          engine: EngineType.EngineOracle,
          host: '127.0.0.1',
          port: 1521,
          database,
          schema: 'HESPER_OWNER',
          readOnly: false,
        },
        planAtomicity: DDLAtomicity.AtomicitySingleStmt,
        steps: [{ index: 0, targets: ['SCRATCH_T'], title: '清空表 SCRATCH_T', sql: 'TRUNCATE TABLE "HESPER_OWNER"."SCRATCH_T"' }],
        warnings: ['存在入向启用外键引用，清空可能受外键约束拦截'],
        mayAffectOtherTables: true,
        confirmTarget: 'SCRATCH_T',
      })
      .mockResolvedValueOnce({
        action: CleanupAction.CleanupActionDrop,
        engine: EngineType.EngineOracle,
        targetSnapshot: {
          connectionId: rwConnId,
          configVersion: 1,
          lifecycleEpoch: 1,
          engine: EngineType.EngineOracle,
          host: '127.0.0.1',
          port: 1521,
          database,
          schema: 'HESPER_OWNER',
          readOnly: false,
        },
        planAtomicity: DDLAtomicity.AtomicitySingleStmt,
        steps: [
          { index: 0, targets: ['SEQ_SCRATCH'], title: '删除序列 SEQ_SCRATCH', sql: 'DROP SEQUENCE "HESPER_OWNER"."SEQ_SCRATCH"' },
        ],
        warnings: ['Oracle DDL 会自动隐式提交，无法回滚'],
        mayAffectOtherTables: false,
        confirmTarget: 'SEQ_SCRATCH',
      })
      .mockResolvedValueOnce({
        action: CleanupAction.CleanupActionDrop,
        engine: EngineType.EngineOracle,
        targetSnapshot: {
          connectionId: rwConnId,
          configVersion: 1,
          lifecycleEpoch: 1,
          engine: EngineType.EngineOracle,
          host: '127.0.0.1',
          port: 1521,
          database,
          schema: 'HESPER_OWNER',
          readOnly: false,
        },
        planAtomicity: DDLAtomicity.AtomicityNonAtomic,
        steps: [
          { index: 0, targets: ['SEQ_SCRATCH'], title: '删除序列 SEQ_SCRATCH', sql: 'DROP SEQUENCE "HESPER_OWNER"."SEQ_SCRATCH"' },
          { index: 1, targets: ['SEQ_SCRATCH_2'], title: '删除序列 SEQ_SCRATCH_2', sql: 'DROP SEQUENCE "HESPER_OWNER"."SEQ_SCRATCH_2"' },
        ],
        warnings: ['Oracle DDL 会自动隐式提交，不支持整批回滚'],
        mayAffectOtherTables: false,
        confirmTarget: 'HESPER_OWNER',
      })
    const truncateSpy = vi.spyOn(api, 'truncateTables').mockResolvedValueOnce({
      action: CleanupAction.CleanupActionTruncate,
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      overallStatus: 'succeeded',
      stepResults: [{ index: 0, targets: ['SCRATCH_T'], title: '清空表 SCRATCH_T', sql: 'TRUNCATE TABLE "HESPER_OWNER"."SCRATCH_T"', outcome: StepOutcome.StepApplied }],
      requireInspectDdl: false,
      succeededCount: 1,
      failedCount: 0,
      unknownCount: 0,
    })

    const overviewTab = (await ws.openDatabaseOverview(rwConnId, database, 'HESPER_OWNER'))!
    const host = mount(
      {
        components: { DatabaseOverviewView, CleanupConfirmModal },
        setup: () => ({ tab: overviewTab }),
        template: '<div><DatabaseOverviewView :tab="tab" :active="true" /><CleanupConfirmModal /></div>',
      },
      { global: { stubs: { teleport: true } } },
    )
    await flushPromises()

    expect(host.get('[data-testid="overview-writable-restricted-sql-badge"]').text()).toContain('网格与清理可写')
    await host.get('[data-testid="overview-row-check-SCRATCH_T"]').trigger('change')
    expect((host.get('[data-testid="overview-batch-truncate"]').element as HTMLButtonElement).disabled).toBe(false)
    expect((host.get('[data-testid="overview-batch-drop"]').element as HTMLButtonElement).disabled).toBe(false)

    // Open CleanupConfirmModal for TRUNCATE: Oracle hides RESTART IDENTITY & CASCADE and renders single_stmt badge + warning.
    await host.get('[data-testid="overview-batch-truncate"]').trigger('click')
    await flushPromises()
    expect(previewCleanupSpy).toHaveBeenCalledTimes(1)
    expect(host.find('[data-testid="cleanup-opt-restart-identity"]').exists()).toBe(false)
    expect(host.find('[data-testid="cleanup-opt-cascade"]').exists()).toBe(false)
    expect(host.get('[data-testid="cleanup-atomicity-badge"]').text()).toContain('Oracle 单语句 DDL')
    expect(host.get('[data-testid="cleanup-warnings"]').text()).toContain('外键')
    expect(host.get('[data-testid="cleanup-preview-sql"]').text()).toBe('TRUNCATE TABLE "HESPER_OWNER"."SCRATCH_T"')

    await host.get('[data-testid="cleanup-confirm-btn"]').trigger('click')
    await flushPromises()
    expect(truncateSpy).toHaveBeenCalledOnce()
    expect(ui.cleanupModal).toBeNull()

    // MatView row menu DROP enabled on writable Oracle (while 查看声明 stays read-only), Sequence row DROP enabled!
    await host.get('[data-testid="overview-section-views"]').trigger('click')
    await flushPromises()
    await host.get('[data-testid="overview-row-menu-btn-MV_SCRATCH"]').trigger('click')
    expect((host.get('[data-testid="overview-row-menu-drop"]').element as HTMLButtonElement).disabled).toBe(false)

    await host.get('[data-testid="overview-section-sequences"]').trigger('click')
    await flushPromises()
    const dropSeqBtn = host.get('[data-testid="overview-row-drop-seq-SEQ_SCRATCH"]')
    expect((dropSeqBtn.element as HTMLButtonElement).disabled).toBe(false)
    await dropSeqBtn.trigger('click')
    await flushPromises()
    expect(previewCleanupSpy).toHaveBeenCalledTimes(2)
    expect(host.get('[data-testid="cleanup-atomicity-badge"]').text()).toContain('Oracle 单语句 DDL')
    expect(host.get('[data-testid="cleanup-preview-sql"]').text()).toBe('DROP SEQUENCE "HESPER_OWNER"."SEQ_SCRATCH"')
    ui.closeCleanupModal()
    await nextTick()

    // Multi-object (2-target) DROP uses AtomicityNonAtomic and renders Oracle 非原子逐项 DDL badge.
    await host.get('[data-testid="overview-row-check-SEQ_SCRATCH"]').trigger('change')
    await host.get('[data-testid="overview-row-check-SEQ_SCRATCH_2"]').trigger('change')
    await host.get('[data-testid="overview-batch-drop"]').trigger('click')
    await flushPromises()
    expect(previewCleanupSpy).toHaveBeenCalledTimes(3)
    expect(host.get('[data-testid="cleanup-atomicity-badge"]').text()).toContain('Oracle 非原子逐项 DDL')
    const multiDropSqls = host.findAll('[data-testid="cleanup-preview-sql"]').map((el) => el.text())
    expect(multiDropSqls).toEqual([
      'DROP SEQUENCE "HESPER_OWNER"."SEQ_SCRATCH"',
      'DROP SEQUENCE "HESPER_OWNER"."SEQ_SCRATCH_2"',
    ])
    ui.closeCleanupModal()
    host.unmount()

    // 3. ExplorerSidebar table context menu enables 清空表/删除表 on writable Oracle and disables them on read-only Oracle.
    const sidebar = mount(ExplorerSidebar)
    await sidebar.get('[data-testid="explorer-conn-chevron"]').trigger('click')
    await flushPromises()
    await sidebar.get('[data-testid="explorer-db-chevron"]').trigger('click')
    await flushPromises()
    const tableRow = sidebar.findAll('[title]').find((el) => el.attributes('title')?.startsWith('SCRATCH_T - '))!
    await tableRow.trigger('contextmenu')
    await nextTick()
    const ctxTrunc = sidebar.findAll('button').find((b) => b.text() === '清空表')!
    const ctxDrop = sidebar.findAll('button').find((b) => b.text() === '删除表')!
    expect((ctxTrunc.element as HTMLButtonElement).disabled).toBe(false)
    expect((ctxDrop.element as HTMLButtonElement).disabled).toBe(false)

    conns.connections[0].readOnly = true
    await nextTick()
    expect((ctxTrunc.element as HTMLButtonElement).disabled).toBe(true)
    expect((ctxDrop.element as HTMLButtonElement).disabled).toBe(true)
    sidebar.unmount()
  })

  it('allows double-clicking Oracle views to browse read-only data while opening both definition and columns in TableDdlModal', async () => {
    const conns = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const ws = useWorkspaceStore()
    const ui = useUiStore()

    conns.connections = [makeConn({ id: 'ora-views-live', driver: EngineType.EngineOracle, readOnly: true })]
    conns.activeMap['ora-views-live'] = makeConnectResult({
      connectionId: 'ora-views-live',
      detectedType: EngineType.EngineOracle,
      currentDb: 'JHEMR',
      currentSchema: 'VIEW_YYXT',
      capabilities: {
        ...makeConnectResult().capabilities,
        fixedDatabase: true,
        viewsDefinitionOnly: false,
        viewDefinitionsOnly: false,
        restrictedReadOnlyQuery: true,
        supportsViews: true,
        supportsMatViews: true,
        supportsSequences: true,
      },
    })
    schemaStore.databasesMap['ora-views-live'] = [{ name: 'JHEMR', isSystem: false }]
    schemaStore.schemasMap[schemaStore.dbKey('ora-views-live', 'JHEMR')] = ['VIEW_YYXT', 'JHEMR']
    schemaStore.objectsMap[schemaStore.objKey('ora-views-live', 'JHEMR', 'JHEMR')] = {
      tables: [],
      views: [{ database: 'JHEMR', schema: 'JHEMR', name: 'VIEW_YSTXL_ILLNESS', kind: 'view' }],
      sequences: [],
      loaded: true,
      loading: false,
    }

    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValue({
      columns: [{ name: 'HOSPITAL_COUNT', databaseType: 'VARCHAR2(10)', kind: ValueKind.KindString, nullable: true }],
      rows: [[{ kind: ValueKind.KindString, text: '001' }]],
      page: 1,
      pageSize: 200,
      hasMore: false,
      totalKnown: false,
      totalRows: 0,
      durationMs: 5,
      executedSql: 'SELECT "HOSPITAL_COUNT" FROM "JHEMR"."VIEW_YSTXL_ILLNESS"',
      stableOrderUsed: false,
      editability: {
        canWrite: false,
        rowIdentity: RowIdentityKind.RowIdentityNone,
        keyColumns: [],
        batchTransactional: false,
        reasons: ['non_base_table'],
      },
    })
    const viewDefSpy = vi.spyOn(api, 'getViewDefinition').mockResolvedValue({
      kind: 'query_text',
      text: 'select m.inp_no as hospital_count -- 主诉视图\nfrom jhmr_file_index a',
    })
    const detailSpy = vi.spyOn(api, 'getTableDetail').mockResolvedValue({
      database: 'JHEMR',
      schema: 'JHEMR',
      name: 'VIEW_YSTXL_ILLNESS',
      engine: 'View',
      columns: [
        {
          name: 'HOSPITAL_COUNT',
          dataType: 'VARCHAR2',
          columnType: 'VARCHAR2(10)',
          nullable: true,
          isPrimaryKey: false,
          hasDefault: false,
          autoIncrement: false,
          insertable: false,
          updatable: false,
          ordinalPos: 1,
        },
        {
          name: 'CHIEF_COMPLAINT',
          dataType: 'VARCHAR2',
          columnType: 'VARCHAR2(4000)',
          nullable: true,
          isPrimaryKey: false,
          hasDefault: false,
          autoIncrement: false,
          insertable: false,
          updatable: false,
          ordinalPos: 2,
        },
      ],
      indexes: [],
      editability: {
        canWrite: false,
        rowIdentity: RowIdentityKind.RowIdentityNone,
        keyColumns: [],
        batchTransactional: false,
        reasons: ['non_base_table'],
      },
    })
    const tableDdlSpy = vi.spyOn(api, 'getTableDDL')

    // 1. DatabaseOverviewView: double-click view opens live read-only browse; 查看声明 button uses getViewDefinition + shows Columns tab
    const overviewTab = (await ws.openDatabaseOverview('ora-views-live', 'JHEMR', 'JHEMR'))!
    const host = mount({
      components: { DatabaseOverviewView, TableDdlModal },
      template: '<div><DatabaseOverviewView :tab="tab" :active="true" /><TableDdlModal /></div>',
      setup: () => ({ tab: overviewTab }),
    })
    await flushPromises()
    await host.get('[data-testid="overview-section-views"]').trigger('click')
    await flushPromises()

    const row = host.get('[data-object-name="VIEW_YSTXL_ILLNESS"]')
    expect(row.text()).toContain('浏览')
    expect(row.text()).toContain('查看声明')
    expect(row.text()).toContain('查询')

    await row.trigger('dblclick')
    await flushPromises()
    expect(browseSpy).toHaveBeenCalledTimes(1)
    expect(detailSpy).toHaveBeenCalledTimes(1)
    const browseTab = ws.tabs.find((t) => t.kind === 'browse' && t.table === 'VIEW_YSTXL_ILLNESS')
    expect(browseTab && browseTab.kind === 'browse' && browseTab.objectKind).toBe('view')

    detailSpy.mockClear()
    await host.get('[data-testid="overview-row-view-def-VIEW_YSTXL_ILLNESS"]').trigger('click')
    await flushPromises()
    expect(viewDefSpy).toHaveBeenCalledTimes(1)
    expect(detailSpy).toHaveBeenCalledTimes(1)
    expect(tableDdlSpy).not.toHaveBeenCalled()

    const modal = host.getComponent(TableDdlModal)
    expect(modal.get('pre').text()).toContain('主诉视图')
    expect(modal.text()).toContain('查询正文 (当前账号无法读取完整 DDL)')
    await modal.findAll('button').find((b) => b.text().includes('列'))!.trigger('click')
    await nextTick()
    expect(modal.text()).toContain('CHIEF_COMPLAINT')
    expect(modal.text()).toContain('VARCHAR2(4000)')

    ui.closeTableDdl()
    host.unmount()

    // 2. TableBrowseView on an Oracle view routes its DDL button to kind='view' (getViewDefinition)
    const browseWrapper = mount(TableBrowseView, {
      props: { tab: browseTab as any, active: true },
    })
    await flushPromises()
    await browseWrapper.findAll('button').find((b) => b.text().includes('DDL'))!.trigger('click')
    await nextTick()
    expect(ui.ddlTarget).toMatchObject({
      kind: 'view',
      connectionId: 'ora-views-live',
      database: 'JHEMR',
      schema: 'JHEMR',
      table: 'VIEW_YSTXL_ILLNESS',
    })
    ui.closeTableDdl()
    browseWrapper.unmount()
  })
})
