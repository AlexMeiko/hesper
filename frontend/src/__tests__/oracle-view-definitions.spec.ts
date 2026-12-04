import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { api } from '@/api/client'
import { EngineType, ErrorCode, RowIdentityKind, SessionState, ValueKind } from '@/api/types'
import App from '@/App.vue'
import CommandPalette from '@/components/CommandPalette.vue'
import ConnectionModal from '@/components/ConnectionModal.vue'
import DatabaseOverviewView from '@/components/DatabaseOverviewView.vue'
import ExplorerSidebar from '@/components/ExplorerSidebar.vue'
import QueryTabView from '@/components/QueryTabView.vue'
import TableBrowseView from '@/components/TableBrowseView.vue'
import TableDdlModal from '@/components/TableDdlModal.vue'
import { useConnectionsStore } from '@/stores/connections'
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

  it('sends a single service, default Oracle port and read-only settings when testing the profile', async () => {
    useUiStore().openNewConnectionModal()
    const modal = mount(ConnectionModal)
    await modal.findAll('button').find((button) => button.text() === 'Oracle')!.trigger('click')
    const service = modal.get('input[placeholder*="FREEPDB1"]')
    expect(service.attributes('required')).toBeDefined()
    await service.setValue(database)
    expect(modal.get('[data-testid="tls-mode-select"]').attributes('disabled')).toBeDefined()
    expect(modal.find('[data-testid="ssh-tunnel-section"]').exists()).toBe(false)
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

function oracleReadOnlyConnection() {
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
      supportsMatViews: false,
      supportsRoutines: false,
      supportsTriggers: false,
      supportsSequences: false,
      supportsSavepoint: false,
      supportsExplain: false,
      ddlTransactional: false,
      supportsSingleStmtAlterAll: false,
    },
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
    expect(modal.text()).toContain('Oracle 受限只读查询模式')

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
})
