import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { api } from '@/api/client'
import { EngineType, SessionState } from '@/api/types'
import ConnectionModal from '@/components/ConnectionModal.vue'
import ExplorerSidebar from '@/components/ExplorerSidebar.vue'
import TableDdlModal from '@/components/TableDdlModal.vue'
import { useConnectionsStore } from '@/stores/connections'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore } from '@/stores/workspace'
import * as clipboard from '@/utils/clipboard'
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
