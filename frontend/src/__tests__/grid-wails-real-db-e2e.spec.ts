import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { nextTick } from 'vue'
import { api } from '@/api/client'
import {
  CellInputMode,
  CleanupAction,
  EngineType,
  ErrorCode,
  ObjectKind,
  RowIdentityKind,
  SessionState,
  TransferStatus,
  ValueKind,
  type CellValue,
  type ColumnMeta,
  type ExecuteSQLResponse,
  type SaveConnectionRequest,
  type TLSConfig,
} from '@/api/types'
import ChangePlanModal from '@/components/ChangePlanModal.vue'
import CleanupConfirmModal from '@/components/CleanupConfirmModal.vue'
import DatabaseOverviewView from '@/components/DatabaseOverviewView.vue'
import ExplorerSidebar from '@/components/ExplorerSidebar.vue'
import QueryTabView from '@/components/QueryTabView.vue'
import TableBrowseView from '@/components/TableBrowseView.vue'
import TableDdlModal from '@/components/TableDdlModal.vue'
import ValueInspector from '@/components/ValueInspector.vue'
import { useConnectionsStore } from '@/stores/connections'
import { useGridEditStore } from '@/stores/gridEdit'
import { useSchemaStore } from '@/stores/schema'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore } from '@/stores/workspace'
import { rowsToInsertSQL } from '@/utils/format'
import { mockVirtualViewport } from './testHelpers'

const nodeEnv =
  (globalThis as unknown as { process?: { env?: Record<string, string | undefined> } }).process?.env ?? {}

const E2E_URL = nodeEnv.HESPER_E2E_URL || ''
const RUN_MYSQL = Boolean(E2E_URL && nodeEnv.HESPER_E2E_MYSQL === '1')
const RUN_POSTGRES = Boolean(E2E_URL && nodeEnv.HESPER_E2E_POSTGRES === '1')
const RUN_MARIADB = Boolean(E2E_URL && nodeEnv.HESPER_E2E_MARIADB === '1')

const MYSQL_HOST = nodeEnv.HESPER_E2E_MYSQL_HOST || '127.0.0.1'
const MYSQL_PORT = Number(nodeEnv.HESPER_E2E_MYSQL_PORT || '13306')
const MYSQL_USER = nodeEnv.HESPER_E2E_MYSQL_USER || 'sqlm_rw'
const MYSQL_PASS = nodeEnv.HESPER_E2E_MYSQL_PASS || 'sqlm_rw_pw'

const PG_HOST = nodeEnv.HESPER_E2E_PG_HOST || '127.0.0.1'
const PG_PORT = Number(nodeEnv.HESPER_E2E_PG_PORT || '15432')
const PG_USER = nodeEnv.HESPER_E2E_PG_USER || 'sqlm_rw'
const PG_PASS = nodeEnv.HESPER_E2E_PG_PASS || 'sqlm_rw_pw'

const MARIADB_HOST = nodeEnv.HESPER_E2E_MARIADB_HOST || '127.0.0.1'
const MARIADB_PORT = Number(nodeEnv.HESPER_E2E_MARIADB_PORT || '13307')
const MARIADB_USER = nodeEnv.HESPER_E2E_MARIADB_USER || 'sqlm_rw'
const MARIADB_PASS = nodeEnv.HESPER_E2E_MARIADB_PASS || 'sqlm_rw_pw'

const VALID_TLS_MODES = new Set(['disable', 'prefer', 'require', 'verify-ca', 'verify-full'])

function isLoopbackHost(host: string): boolean {
  const normalized = host.trim().toLowerCase().replace(/^\[|\]$/g, '')
  return (
    normalized === 'localhost' ||
    normalized === '::1' ||
    normalized === '127.0.0.1' ||
    normalized.startsWith('127.')
  )
}

function resolveE2ETlsConfig(host: string, engineEnvPrefix: string): TLSConfig {
  const caCertPath = (
    nodeEnv[`HESPER_E2E_${engineEnvPrefix}_TLS_CA`] ||
    nodeEnv.HESPER_E2E_TLS_CA ||
    ''
  ).trim()
  const rawMode = (nodeEnv[`HESPER_E2E_${engineEnvPrefix}_TLS_MODE`] || nodeEnv.HESPER_E2E_TLS_MODE || '')
    .trim()
    .toLowerCase()
  const loopback = isLoopbackHost(host)
  const mode = rawMode || (caCertPath ? 'verify-full' : loopback ? 'disable' : 'require')
  if (!VALID_TLS_MODES.has(mode)) {
    throw new Error(`Invalid TLS mode "${mode}" for ${engineEnvPrefix} E2E`)
  }
  if (!loopback && (mode === 'disable' || mode === 'prefer')) {
    throw new Error(
      `Refusing TLS mode="${mode}" (allows plaintext) for non-loopback ${engineEnvPrefix} E2E host "${host}"; use require, verify-ca, or verify-full via HESPER_E2E_${engineEnvPrefix}_TLS_MODE or HESPER_E2E_TLS_MODE`,
    )
  }
  return caCertPath ? { mode, caCertPath } : { mode }
}

function uniqueSuffix(): string {
  return `${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 7)}`
}

async function waitUntil(
  predicate: () => boolean,
  checkpoint: string,
  maxAttempts = 120,
  intervalMs = 25,
): Promise<void> {
  for (let i = 0; i < maxAttempts; i++) {
    await flushPromises()
    await nextTick()
    if (predicate()) return
    await new Promise((r) => setTimeout(r, intervalMs))
  }
  await flushPromises()
  await nextTick()
  if (!predicate()) {
    throw new Error(`Timed out waiting for UI checkpoint: ${checkpoint}`)
  }
}

async function selectExistingRow(wrapper: ReturnType<typeof mount>, rowKey = 'row-1'): Promise<void> {
  const cell = wrapper.find(`[data-row-key="${rowKey}"][data-cell-col="0"]`)
  expect(cell.exists()).toBe(true)
  await cell.trigger('click')
  await nextTick()
}

async function execHelperSQL(
  tabId: string,
  connectionId: string,
  database: string,
  schema: string,
  sql: string,
): Promise<ExecuteSQLResponse> {
  const execId = `e2e-exec-${uniqueSuffix()}`
  let resp = await api.executeSQL({
    tabId,
    execId,
    connectionId,
    database,
    schema,
    sql,
    cursorOffset: 0,
    runMode: 'all',
    pageSize: 100,
  })
  if (resp?.requiresConfirm && resp.confirmToken) {
    resp = await api.executeSQL({
      tabId,
      execId: `${execId}-confirm`,
      connectionId,
      database,
      schema,
      sql,
      cursorOffset: 0,
      runMode: 'all',
      pageSize: 100,
      confirmToken: resp.confirmToken,
    })
  }
  if (!resp) {
    throw new Error(`executeSQL returned null for: ${sql}`)
  }
  if (resp.error) {
    throw new Error(`executeSQL failed (${resp.error.code}): ${resp.error.message} :: ${sql}`)
  }
  for (const stmt of resp.statements ?? []) {
    if (stmt.error) {
      throw new Error(`statement failed (${stmt.error.code}): ${stmt.error.message} :: ${stmt.sql}`)
    }
  }
  return resp
}

async function editCellViaPopover(
  wrapper: ReturnType<typeof mount>,
  rowKey: string,
  colIdx: number,
  text: string,
): Promise<void> {
  const cell = wrapper.find(`[data-row-key="${rowKey}"][data-cell-col="${colIdx}"]`)
  expect(cell.exists()).toBe(true)
  await cell.trigger('dblclick')
  await nextTick()
  await nextTick()

  const popover = document.body.querySelector('[data-testid="cell-popover-editor"]')
  expect(popover).not.toBeNull()

  const input = (document.body.querySelector('[data-testid="popover-textarea"]') ??
    document.body.querySelector('[data-testid="popover-input"]')) as
    | HTMLTextAreaElement
    | HTMLInputElement
    | null
  expect(input).not.toBeNull()
  input!.value = text
  input!.dispatchEvent(new Event('input', { bubbles: true }))
  await nextTick()

  const applyBtn = document.body.querySelector<HTMLButtonElement>('[data-testid="popover-apply-btn"]')
  expect(applyBtn).not.toBeNull()
  applyBtn!.click()
  await nextTick()
}

function setupE2EEnv(): () => void {
  const originalHref = window.location.href
  const originalWebSocket = (window as unknown as { WebSocket?: unknown }).WebSocket

  setActivePinia(createPinia())
  localStorage.clear()
  const restoreViewport = mockVirtualViewport(1800, 600)

  // Wails v3 server mode injects /wails/custom.js which opens an event WebSocket;
  // happy-dom does not provide window.WebSocket, so attach a benign stub while
  // keeping HTTP /wails/runtime RPC calls 100% real.
  if (typeof (window as unknown as { WebSocket?: unknown }).WebSocket !== 'function') {
    class NoopWebSocket {
      readyState = 3
      close(): void {}
      send(): void {}
      addEventListener(): void {}
      removeEventListener(): void {}
    }
    ;(window as unknown as { WebSocket: unknown }).WebSocket = NoopWebSocket
  }

  const happyDom = (window as unknown as { happyDOM?: { setURL: (url: string) => void } }).happyDOM
  happyDom?.setURL(`${E2E_URL.replace(/\/+$/, '')}/`)

  return () => {
    happyDom?.setURL(originalHref)
    ;(window as unknown as { WebSocket?: unknown }).WebSocket = originalWebSocket
    restoreViewport()
    document.body.innerHTML = ''
  }
}

describe.runIf(nodeEnv.HESPER_E2E_ORACLE === '1')('Real Frontend -> Wails -> Oracle Read-Only Query Edition E2E', () => {
  let teardown: () => void
  beforeEach(() => {
    if (!E2E_URL) throw new Error('HESPER_E2E_URL is required for the Oracle E2E')
    teardown = setupE2EEnv()
  })
  afterEach(() => teardown?.())

  it('completes full Oracle UI save/connect -> Explorer/ViewDef -> TableBrowse/DDL -> QueryTab/Execute-Once/SwitchSchema -> write guards -> ForceAbort/Reconnect', async () => {
    const required = (key: string) => {
      if (!nodeEnv[key]) throw new Error(`Oracle fixture requires ${key}`)
      return nodeEnv[key]
    }
    const db = required('ORACLE_SERVICE')
    const owner = required('HESPER_ORACLE_TEST_OWNER')
    const view = required('HESPER_ORACLE_TEST_VIEW')
    const kind = required('HESPER_ORACLE_EXPECT_KIND')
    const fixtureOwner = nodeEnv.HESPER_ORACLE_FIXTURE_OWNER || ''
    const fixtureOwner2 = nodeEnv.HESPER_ORACLE_FIXTURE_OWNER2 || ''
    const password = required('ORACLE_PASSWORD')
    const name = `oracle-e2e-${uniqueSuffix()}`
    const req: SaveConnectionRequest = {
      name,
      driver: EngineType.EngineOracle,
      envColor: 'red',
      readOnly: true,
      params: {
        host: required('ORACLE_HOST'),
        port: Number(required('ORACLE_PORT')),
        username: required('ORACLE_USER'),
        defaultDatabase: db,
        tls: { mode: 'disable' },
      },
      password,
      updatePassword: true,
    }
    const tested = await api.testConnection(req)
    expect(tested.error?.code).toBeUndefined()
    expect(tested.success).toBe(true)
    expect(tested.capabilities.viewDefinitionsOnly).toBeFalsy()
    expect(tested.capabilities.fixedDatabase).toBe(true)
    expect(tested.capabilities.viewsDefinitionOnly).toBeFalsy()
    expect(tested.capabilities.restrictedReadOnlyQuery).toBe(true)
    expect(tested.capabilities.supportsMatViews).toBe(true)
    expect(tested.capabilities.supportsSequences).toBe(true)
    expect(tested.capabilities.supportsCancel).toBe(false)
    expect(tested.serverPdb).toBeTruthy()
    expect(tested.serverService).toBeTruthy()
    expect(tested.transportMode).toBe('TCP')

    const conns = useConnectionsStore()
    const schema = useSchemaStore()
    const ws = useWorkspaceStore()
    const ui = useUiStore()
    const saved = await conns.saveConnection(req)
    let wrapper: ReturnType<typeof mount> | undefined
    let overviewWrapper: ReturnType<typeof mount> | undefined
    let browseWrapper: ReturnType<typeof mount> | undefined
    let queryWrapper: ReturnType<typeof mount> | undefined
    try {
      expect(saved.readOnly && saved.hasPassword).toBe(true)
      wrapper = mount({
        components: { ExplorerSidebar, TableDdlModal },
        template: '<div><ExplorerSidebar /><TableDdlModal /></div>',
      })
      const tree = wrapper.getComponent(ExplorerSidebar)
      await tree.get(`[title="${name}"]`).trigger('click')
      const dbKey = schema.dbKey(saved.id, db)
      await waitUntil(() => {
        const owners = schema.schemasMap[dbKey]
        return Boolean(owners?.length && schema.objectsMap[schema.objKey(saved.id, db, schema.resolveDefaultSchema(owners))]?.loaded)
      }, 'Oracle service and initial owner', 400)
      expect(schema.databasesMap[saved.id].map((d) => d.name)).toEqual([db])
      expect(schema.schemasMap[dbKey]).toContain(owner)
      const key = schema.objKey(saved.id, db, owner)
      if (!schema.objectsMap[key]?.loaded) {
        const ownerNode = tree.findAll('span.truncate').find((el) => el.text() === owner)
        expect(ownerNode).toBeDefined()
        await ownerNode!.trigger('click')
      }
      await waitUntil(() => Boolean(schema.objectsMap[key]?.loaded), 'visible Oracle tables and views', 400)

      // 1. View definition modal opens verbatim DDL or query_text via sidebar icon & copies to clipboard,
      //    and double-clicking the view opens live read-only TableBrowseView.
      const row = tree.findAll('[title]').find((el) => el.attributes('title') === `${view} - 双击只读浏览视图数据`)
      expect(row).toBeDefined()
      await tree.get(`[data-testid="explorer-view-def-${view}"]`).trigger('click')
      const modal = wrapper.getComponent(TableDdlModal)
      if (kind === 'unsupported') {
        await waitUntil(() => modal.text().includes('无法核实查询正文完整性'), 'unverified source rejected', 400)
        expect(modal.find('pre').exists()).toBe(false)
      } else {
        expect(['ddl', 'query_text']).toContain(kind)
        await waitUntil(() => modal.find('pre').exists(), 'Oracle view definition', 400)
        const def = await api.getViewDefinition(saved.id, db, owner, view)
        expect(def.kind).toBe(kind)
        expect(modal.get('pre').element.textContent).toBe(def.text)
        if (nodeEnv.HESPER_ORACLE_TEST_MARKER) expect(def.text).toContain(nodeEnv.HESPER_ORACLE_TEST_MARKER)
        const label = kind === 'ddl' ? '复制 DDL' : '复制查询正文'
        await modal.findAll('button').find((button) => button.text() === label)!.trigger('click')
        await flushPromises()
        expect(await navigator.clipboard.readText()).toBe(def.text)
      }
      ui.closeTableDdl()

      await row!.trigger('dblclick')
      await waitUntil(() => {
        const vt = ws.tabs.find((t) => t.kind === 'browse' && t.table === view)
        return Boolean(vt && vt.kind === 'browse' && vt.response && !vt.loading)
      }, 'Oracle view live read-only browse', 400)
      const viewBrowseTab = ws.tabs.find((t) => t.kind === 'browse' && t.table === view)
      expect(viewBrowseTab && viewBrowseTab.kind === 'browse' && viewBrowseTab.objectKind).toBe('view')
      expect(viewBrowseTab && viewBrowseTab.kind === 'browse' && viewBrowseTab.response?.editability?.canWrite).toBe(false)

      if (fixtureOwner) {
        const ownerScope = schema.objectsMap[schema.objKey(saved.id, db, fixtureOwner)]
        const ownerTables = ownerScope?.tables.map((t) => t.name) ?? []
        expect(ownerTables).toContain('ORDERS')
        expect(ownerTables).toContain('ORDER_ITEMS')
        expect(ownerTables).toContain('Sales.Orders')
        expect(ownerTables).toContain('IOT_DOCS')
        expect(ownerTables).not.toContain('SECRET_UNGRANTED_TBL')
        expect(ownerTables).not.toContain('MV_ORDERS')
        expect(ownerTables).not.toContain('MV_ORDER_SUMMARY')

        // 1b. Materialized view catalog & read-only definition modal (MV_ORDER_SUMMARY visible, MV_ORDERS excluded).
        const ownerViews = ownerScope?.views ?? []
        const mvSummary = ownerViews.find((v) => v.name === 'MV_ORDER_SUMMARY')
        expect(mvSummary?.kind).toBe('matview')
        expect(ownerViews.some((v) => v.name === 'MV_ORDERS')).toBe(false)

        const mvTreeRow = tree
          .findAll('[title]')
          .find((el) => el.attributes('title') === 'MV_ORDER_SUMMARY - 双击只读浏览物化视图数据')
        expect(mvTreeRow).toBeDefined()
        await tree.get('[data-testid="explorer-view-def-MV_ORDER_SUMMARY"]').trigger('click')
        await waitUntil(() => modal.find('pre').exists(), 'Oracle matview definition', 400)
        const mvDef = await api.getViewDefinition(saved.id, db, fixtureOwner, 'MV_ORDER_SUMMARY')
        expect(['ddl', 'query_text']).toContain(mvDef.kind)
        expect(modal.text()).toContain('物化视图声明')
        expect(modal.get('pre').element.textContent).toBe(mvDef.text)
        expect(mvDef.text.toUpperCase()).toContain('ORDERS')
        expect(mvDef.text.toUpperCase()).toContain('GROUP BY')
        const mvCopyLabel = mvDef.kind === 'ddl' ? '复制 DDL' : '复制查询正文'
        await modal.findAll('button').find((button) => button.text() === mvCopyLabel)!.trigger('click')
        await flushPromises()
        expect(await navigator.clipboard.readText()).toBe(mvDef.text)
        ui.closeTableDdl()

        await mvTreeRow!.trigger('dblclick')
        await waitUntil(() => {
          const mt = ws.tabs.find((t) => t.kind === 'browse' && t.table === 'MV_ORDER_SUMMARY')
          return Boolean(mt && mt.kind === 'browse' && mt.response && !mt.loading)
        }, 'Oracle matview live read-only browse', 400)
        const mvBrowseTab = ws.tabs.find((t) => t.kind === 'browse' && t.table === 'MV_ORDER_SUMMARY')
        expect(mvBrowseTab && mvBrowseTab.kind === 'browse' && mvBrowseTab.objectKind).toBe('mview')
        expect(mvBrowseTab && mvBrowseTab.kind === 'browse' && mvBrowseTab.response?.editability?.canWrite).toBe(false)

        // 1c. Read-only Sequence catalog in Explorer & Overview (SEQ_ORDER_NO visible, SEQ_TEST excluded, DROP disabled).
        const ownerSequences = ownerScope?.sequences ?? []
        const seqOrderNo = ownerSequences.find((s) => s.name === 'SEQ_ORDER_NO')
        expect(seqOrderNo?.kind).toBe('sequence')
        expect(seqOrderNo?.comment).toContain('min=1')
        expect(seqOrderNo?.comment).toContain('max=999999')
        expect(seqOrderNo?.comment).toContain('inc=10')
        expect(seqOrderNo?.comment).toContain('cache=20')
        expect(seqOrderNo?.comment).toContain('cycle=N')
        expect(seqOrderNo?.comment).toContain('last=100')
        expect(ownerSequences.some((s) => s.name === 'SEQ_TEST')).toBe(false)

        const overviewTab = (await ws.openDatabaseOverview(saved.id, db, fixtureOwner))!
        overviewWrapper = mount(DatabaseOverviewView, { props: { tab: overviewTab, active: true } })
        await flushPromises()
        await overviewWrapper.get('[data-testid="overview-section-views"]').trigger('click')
        await flushPromises()
        const mvOverviewRow = overviewWrapper.get('[data-object-name="MV_ORDER_SUMMARY"]')
        expect(mvOverviewRow.attributes('data-object-kind')).toBe('matview')
        expect(mvOverviewRow.text()).toContain('物化视图')
        expect(mvOverviewRow.text()).toContain('浏览')
        expect(mvOverviewRow.text()).toContain('查看声明')

        await overviewWrapper.get('[data-testid="overview-section-sequences"]').trigger('click')
        await flushPromises()
        const seqOverviewRow = overviewWrapper.get('[data-object-name="SEQ_ORDER_NO"]')
        expect(seqOverviewRow.text()).toContain('min=1')
        expect((overviewWrapper.get('[data-testid="overview-row-drop-seq-SEQ_ORDER_NO"]').element as HTMLButtonElement).disabled).toBe(true)
        await overviewWrapper.get('[data-testid="overview-row-copy-seq-SEQ_ORDER_NO"]').trigger('click')
        await flushPromises()
        expect(await navigator.clipboard.readText()).toBe(`${fixtureOwner}.SEQ_ORDER_NO`)
        overviewWrapper.unmount()
        overviewWrapper = undefined

        // 2. TableDdlModal on ORDERS as reader renders Columns/Indexes even when GET_DDL returns ORA-31603.
        ui.openTableDdl({ connectionId: saved.id, database: db, schema: fixtureOwner, table: 'ORDERS' })
        await waitUntil(() => modal.text().includes('ORDER_ID') && modal.text().includes('NUMBER'), 'ORDERS columns', 400)
        await modal.findAll('button').find((b) => b.text().includes('索引'))!.trigger('click')
        expect(modal.text()).toContain('IDX_ORDERS_STATE_LOWER')
        expect(modal.text()).toContain('<expression>')
        ui.closeTableDdl()

        // 3. TableBrowseView live browse on ORDERS with FilterWhere, disabled writes & disabled INSERT copy, and keyless unstable-order badge.
        const ordersTab = (await ws.openTableBrowse(saved.id, db, fixtureOwner, 'ORDERS'))!
        await waitUntil(() => Boolean(ordersTab.response && !ordersTab.loading), 'ORDERS browse page', 400)
        browseWrapper = mount(TableBrowseView, { props: { tab: ordersTab, active: true } })
        await flushPromises()
        expect((browseWrapper.get('[data-testid="browse-add-row-btn"]').element as HTMLButtonElement).disabled).toBe(true)
        expect((browseWrapper.get('[data-testid="browse-delete-row-btn"]').element as HTMLButtonElement).disabled).toBe(true)
        await browseWrapper.get('[data-testid="grid-copy-menu-btn"]').trigger('click')
        expect((browseWrapper.get('[data-testid="grid-copy-insert-btn"]').element as HTMLButtonElement).disabled).toBe(true)

        ws.setBrowseFilterInput(ordersTab.id, `"STATE" = 'OPEN' AND "TOTAL" >= 100`)
        await ws.applyBrowseFilter(ordersTab.id)
        await waitUntil(() => !ordersTab.loading && (ordersTab.response?.rows?.length ?? 0) === 3, 'filtered ORDERS rows', 400)
        expect(ordersTab.response?.stableOrderUsed).toBe(true)
        browseWrapper.unmount()
        browseWrapper = undefined

        const keylessTab = (await ws.openTableBrowse(saved.id, db, fixtureOwner, 'KEYLESS_LOGS'))!
        await waitUntil(() => Boolean(keylessTab.response && !keylessTab.loading), 'KEYLESS_LOGS browse', 400)
        browseWrapper = mount(TableBrowseView, { props: { tab: keylessTab, active: true } })
        await flushPromises()
        expect(browseWrapper.get('[data-testid="browse-unstable-order-badge"]').text()).toContain('无稳定键排序')
        browseWrapper.unmount()
        browseWrapper = undefined

        // 4. QueryTabView: fixed service badge, SwitchTabSchema, Execute-Once pagination, lossless 38-digit NUMBER,
        //    sanitized error rejection, backend write/cleanup rejection, and ForceAbort -> Reconnect.
        const qTab = (await ws.openQueryTab(saved.id, db, fixtureOwner))!
        await waitUntil(() => qTab.sessionEstablished && !qTab.pendingOp, 'Oracle query tab open', 400)
        queryWrapper = mount(QueryTabView, { props: { tab: qTab, active: true } })
        await flushPromises()
        expect(queryWrapper.find('[data-testid="query-db-select"]').exists()).toBe(false)
        expect(queryWrapper.get('[data-testid="query-fixed-db-badge"]').text()).toContain(db)
        expect(queryWrapper.get('[data-testid="query-restricted-ro-badge"]').text()).toContain('受限只读查询')
        expect(queryWrapper.get('[data-testid="query-restricted-notice"]').text()).toContain('受限查询，数据库权限由账号决定')

        ws.setQuerySql(qTab.id, `SELECT "ID", "BIG_NUM", "DEC_NUM" FROM "TYPE_MATRIX" ORDER BY "ID" ASC`)
        await ws.executeQuery(qTab.id, { runMode: 'all', cursorOffset: 0 })
        await waitUntil(() => !qTab.running && qTab.statements.length === 1, 'Oracle TYPE_MATRIX query', 400)
        expect(qTab.statements[0].error).toBeFalsy()
        expect(qTab.statements[0].rows?.[0]?.[1]?.text).toBe('12345678901234567890123456789012345678')

        // 4b. Extended restricted SELECT: CTE + INNER JOIN + COUNT/SUM + GROUP BY/HAVING + OFFSET/FETCH.
        ws.setQuerySql(
          qTab.id,
          `WITH "OPEN_ORDERS" AS (
            SELECT "ORDER_ID", "STATE", "TOTAL"
            FROM "ORDERS"
            WHERE "STATE" = 'OPEN'
          )
          SELECT o."STATE", COUNT(*) AS "ITEM_CNT", SUM(i."QTY") AS "TOTAL_QTY"
          FROM "OPEN_ORDERS" o
          INNER JOIN "ORDER_ITEMS" i ON i."ORDER_ID" = o."ORDER_ID"
          GROUP BY o."STATE"
          HAVING COUNT(*) >= 1
          ORDER BY o."STATE" ASC
          OFFSET 0 ROWS FETCH NEXT 5 ROWS ONLY`,
        )
        await ws.executeQuery(qTab.id, { runMode: 'all', cursorOffset: 0 })
        await waitUntil(() => !qTab.running && qTab.statements.length === 1, 'Oracle JOIN/CTE/aggregation query', 400)
        expect(qTab.statements[0].error).toBeFalsy()
        expect(qTab.statements[0].rows).toHaveLength(1)
        expect(qTab.statements[0].rows?.[0]?.[0]?.text).toBe('OPEN')
        expect(Number(qTab.statements[0].rows?.[0]?.[1]?.text)).toBeGreaterThanOrEqual(4)
        expect(Number(qTab.statements[0].rows?.[0]?.[2]?.text)).toBeGreaterThan(0)

        // Disallowed sequence NEXTVAL rejected upfront without advancing SEQ_ORDER_NO.
        ws.setQuerySql(qTab.id, `SELECT "SEQ_ORDER_NO".NEXTVAL FROM DUAL`)
        await ws.executeQuery(qTab.id, { runMode: 'all', cursorOffset: 0 })
        await waitUntil(() => !qTab.running, 'Oracle blocked sequence NEXTVAL', 400)
        expect(qTab.bannerError?.code).toBe(ErrorCode.ErrUnsupported)
        const seqAfter = await api.listSequences(saved.id, db, fixtureOwner)
        expect(seqAfter.find((s) => s.name === 'SEQ_ORDER_NO')?.comment).toContain('last=100')

        // Disallowed write statement rejected cleanly without leaking password or DSN.
        ws.setQuerySql(qTab.id, `DELETE FROM "ORDERS" WHERE "ORDER_ID" = 1`)
        await ws.executeQuery(qTab.id, { runMode: 'all', cursorOffset: 0 })
        await waitUntil(() => !qTab.running, 'Oracle blocked DELETE', 400)
        expect(qTab.bannerError?.code).toBe(ErrorCode.ErrUnsupported)
        expect(JSON.stringify(qTab.bannerError)).not.toContain(password)

        // Direct Wails write/cleanup bindings fail closed on read-only Oracle.
        await expect(
          api.previewGridChanges({
            connectionId: saved.id,
            database: db,
            schema: fixtureOwner,
            table: 'ORDERS',
            tableIdentity: ordersTab.response?.tableIdentity,
            inserts: [],
            updates: [],
            deletes: [],
          }),
        ).rejects.toMatchObject({ code: ErrorCode.ErrReadOnlyDenied })
        await expect(
          api.previewCleanup({
            action: CleanupAction.CleanupActionTruncate,
            connectionId: saved.id,
            database: db,
            schema: fixtureOwner,
            tables: ['ORDERS'],
          }),
        ).rejects.toMatchObject({ code: ErrorCode.ErrReadOnlyDenied })
        await expect(
          api.previewCleanup({
            action: CleanupAction.CleanupActionDrop,
            connectionId: saved.id,
            database: db,
            schema: fixtureOwner,
            objects: [
              { kind: ObjectKind.ObjectMatView, name: 'MV_ORDER_SUMMARY' },
              { kind: ObjectKind.ObjectSequence, name: 'SEQ_ORDER_NO' },
            ],
          }),
        ).rejects.toMatchObject({ code: ErrorCode.ErrReadOnlyDenied })

        // Cross-owner SwitchTabSchema + query on second business owner.
        if (fixtureOwner2) {
          await ws.switchQuerySchema(qTab.id, fixtureOwner2)
          await waitUntil(() => !qTab.pendingOp && qTab.schema === fixtureOwner2, 'Oracle SwitchTabSchema', 400)
          ws.setQuerySql(qTab.id, `SELECT "ITEM_ID", "NAME" FROM "CROSS_ITEMS" ORDER BY "ITEM_ID"`)
          await ws.executeQuery(qTab.id, { runMode: 'all', cursorOffset: 0 })
          await waitUntil(() => !qTab.running && qTab.statements.length === 1, 'Oracle cross-owner query', 400)
          expect(qTab.statements[0].rows?.[0]?.[1]?.text).toBe('cross-item-1')
        }

        // ForceAbortSession -> SessionLost -> explicit reconnect -> fresh live session works.
        const prevEpoch = qTab.sessionEpoch
        await ws.forceAbortQuery(qTab.id)
        expect(qTab.sessionState).toBe(SessionState.SessionLost)
        expect(qTab.sessionEpoch).toBeGreaterThan(prevEpoch)
        await ws.reconnectQueryTab(qTab.id)
        await waitUntil(() => !qTab.pendingOp && qTab.sessionState === SessionState.SessionAliveIdle, 'Oracle reconnect', 400)
        ws.setQuerySql(qTab.id, `SELECT 1 FROM DUAL`)
        await ws.executeQuery(qTab.id, { runMode: 'all', cursorOffset: 0 })
        await waitUntil(() => !qTab.running && qTab.statements.length === 1, 'Oracle post-reconnect query', 400)
        expect(qTab.statements[0].rows?.[0]?.[0]?.text).toBe('1')
      }
    } finally {
      queryWrapper?.unmount()
      browseWrapper?.unmount()
      overviewWrapper?.unmount()
      wrapper?.unmount()
      await ws.closeTabsByConnection(saved.id).catch(() => {})
      try {
        await api.disconnect(saved.id)
      } finally {
        await api.deleteConnection(saved.id)
      }
    }
  }, 60_000)

  it('completes real Oracle writable opt-in grid INSERT/UPDATE/DELETE + ChangePlan + TRUNCATE/DROP cleanup and enforces ReadOnly=true fail-closed on owner account', async () => {
    const ownerUser = nodeEnv.ORACLE_OWNER_USER || ''
    const ownerPassword = nodeEnv.ORACLE_OWNER_PASSWORD || ''
    const fixtureOwner = nodeEnv.HESPER_ORACLE_FIXTURE_OWNER || ownerUser
    if (!ownerUser || !ownerPassword) return

    const required = (key: string) => {
      if (!nodeEnv[key]) throw new Error(`Oracle fixture requires ${key}`)
      return nodeEnv[key]
    }
    const db = required('ORACLE_SERVICE')
    const host = required('ORACLE_HOST')
    const port = Number(required('ORACLE_PORT'))
    const suffix = uniqueSuffix()

    const conns = useConnectionsStore()
    const ws = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const ui = useUiStore()

    let roSavedId = ''
    let rwSavedId = ''
    const tmpBase = nodeEnv.TMPDIR || nodeEnv.TEMP || nodeEnv.TMP || '/tmp'
    const tmpSep = tmpBase.includes('\\') ? '\\' : '/'
    const tmpSqlPath = `${tmpBase.replace(/[\\/]+$/, '')}${tmpSep}hesper-oracle-e2e-${suffix}.sql`
    let browseHost: ReturnType<typeof mount> | undefined
    let queryWrapper: ReturnType<typeof mount> | undefined
    let overviewHost: ReturnType<typeof mount> | undefined

    try {
      // 1. ReadOnly=true profile with business owner HESPER_OWNER MUST still fail closed on grid write & cleanup!
      const roSaved = await conns.saveConnection({
        name: `oracle-owner-ro-${suffix}`,
        driver: EngineType.EngineOracle,
        envColor: 'amber',
        readOnly: true,
        params: { host, port, username: ownerUser, defaultDatabase: db, tls: { mode: 'disable' } },
        password: ownerPassword,
        updatePassword: true,
      })
      roSavedId = roSaved.id
      expect(roSaved.readOnly).toBe(true)
      const roConnected = await conns.connect(roSaved.id)
      expect(roConnected).not.toBeNull()

      const roTab = (await ws.openTableBrowse(roSaved.id, db, fixtureOwner, 'E2E_WRITE_SCRATCH'))!
      await waitUntil(() => Boolean(roTab.response && !roTab.loading), 'Oracle RO owner browse', 400)
      expect(roTab.response?.editability?.canWrite).toBe(false)
      await expect(
        api.previewGridChanges({
          connectionId: roSaved.id,
          database: db,
          schema: fixtureOwner,
          table: 'E2E_WRITE_SCRATCH',
          tableIdentity: roTab.response?.tableIdentity,
          inserts: [],
          updates: [],
          deletes: [],
        }),
      ).rejects.toMatchObject({ code: ErrorCode.ErrReadOnlyDenied })
      await expect(
        api.previewCleanup({
          action: CleanupAction.CleanupActionTruncate,
          connectionId: roSaved.id,
          database: db,
          schema: fixtureOwner,
          tables: ['E2E_WRITE_SCRATCH'],
        }),
      ).rejects.toMatchObject({ code: ErrorCode.ErrReadOnlyDenied })

      // ReadOnly=true Oracle connection CAN preview export, while ImportSQLFile MUST reject with ErrReadOnlyDenied.
      const roExpPreview = await api.previewExportSQL({
        connectionId: roSaved.id,
        database: db,
        schema: fixtureOwner,
        tables: ['E2E_WRITE_SCRATCH'],
        includeDdl: true,
        includeData: true,
      })
      expect(roExpPreview.canExport).toBe(true)

      // 2. Writable opt-in profile (readOnly: false) with HESPER_OWNER: full Grid INSERT/UPDATE/DELETE + ChangePlan.
      const rwSaved = await conns.saveConnection({
        name: `oracle-owner-rw-${suffix}`,
        driver: EngineType.EngineOracle,
        envColor: 'green',
        readOnly: false,
        params: { host, port, username: ownerUser, defaultDatabase: db, tls: { mode: 'disable' } },
        password: ownerPassword,
        updatePassword: true,
      })
      rwSavedId = rwSaved.id
      expect(rwSaved.readOnly).toBe(false)
      const rwConnected = await conns.connect(rwSaved.id)
      expect(rwConnected).not.toBeNull()
      expect(rwConnected?.capabilities.restrictedReadOnlyQuery).toBe(true)

      const tab = (await ws.openTableBrowse(rwSaved.id, db, fixtureOwner, 'E2E_WRITE_SCRATCH'))!
      await waitUntil(() => Boolean(tab.response && !tab.loading && tab.tableDetail), 'Oracle RW scratch browse', 400)
      expect(tab.error).toBeNull()
      expect(tab.response?.rows).toHaveLength(2)
      expect(tab.response?.editability?.canWrite).toBe(true)
      expect(tab.response?.editability?.batchTransactional).toBe(true)
      expect(tab.response?.editability?.rowIdentity).toBe(RowIdentityKind.RowIdentityPrimaryKey)

      browseHost = mount(
        {
          components: { TableBrowseView, ChangePlanModal },
          setup: () => ({ tab }),
          template: '<div><TableBrowseView :tab="tab" :active="true" /><ChangePlanModal /></div>',
        },
        { attachTo: document.body },
      )
      await flushPromises()
      expect((browseHost.get('[data-testid="browse-add-row-btn"]').element as HTMLButtonElement).disabled).toBe(false)

      const cols = tab.response!.columns!
      const colIdx = (cName: string) => cols.findIndex((c) => c.name === cName)
      const row0 = tab.response!.rows![0]!
      const updatedRowId = row0[colIdx('ID')].text
      gridEdit.setExistingCell(tab.id, 0, 'TITLE', row0[colIdx('TITLE')], {
        mode: CellInputMode.CellInputLiteral,
        text: 'updated-via-e2e',
      })
      gridEdit.setExistingCell(tab.id, 0, 'AMOUNT', row0[colIdx('AMOUNT')], {
        mode: CellInputMode.CellInputLiteral,
        text: '123.45',
      })
      gridEdit.setExistingCell(tab.id, 0, 'NOTE', row0[colIdx('NOTE')], {
        mode: CellInputMode.CellInputNull,
        text: '',
      })
      gridEdit.toggleDeleteExistingRow(tab.id, 1)

      const insKey = gridEdit.addInsertRow(tab.id)!
      gridEdit.setInsertCell(tab.id, insKey, 'ID', { mode: CellInputMode.CellInputLiteral, text: '3' })
      gridEdit.setInsertCell(tab.id, insKey, 'TITLE', { mode: CellInputMode.CellInputLiteral, text: 'inserted-via-e2e' })
      gridEdit.setInsertCell(tab.id, insKey, 'AMOUNT', { mode: CellInputMode.CellInputLiteral, text: '99.95' })
      gridEdit.setInsertCell(tab.id, insKey, 'NOTE', { mode: CellInputMode.CellInputLiteral, text: 'e2e-note' })
      await nextTick()
      expect(browseHost.find('[data-testid="oracle-empty-string-hint"]').exists()).toBe(true)

      await browseHost.get('[data-testid="browse-preview-commit-btn"]').trigger('click')
      await waitUntil(
        () => !browseHost!.find('[data-testid="change-plan-loading"]').exists() && browseHost!.findAll('[data-testid="change-plan-step"]').length === 3,
        'Oracle ChangePlanModal preview',
        400,
      )
      expect(browseHost.find('[data-testid="change-plan-oracle-notice"]').exists()).toBe(true)
      await browseHost.findAll('[data-testid="toggle-step-params-btn"]')[0].trigger('click')
      expect(browseHost.get('[data-testid="change-plan-step-params"]').text()).toContain(':1')

      await browseHost.get('[data-testid="change-plan-submit-btn"]').trigger('click')
      await waitUntil(() => ui.changePlanTabId === null && !tab.loading, 'Oracle ChangePlanModal commit & refresh', 400)
      expect(gridEdit.hasChanges(tab.id)).toBe(false)
      expect(tab.response?.rows).toHaveLength(2)

      const refreshedCols = tab.response!.columns!
      const rColIdx = (cName: string) => refreshedCols.findIndex((c) => c.name === cName)
      const rUpdated = tab.response!.rows!.find((r) => r?.[rColIdx('ID')]?.text === updatedRowId)
      const rInserted = tab.response!.rows!.find((r) => r?.[rColIdx('ID')]?.text === '3')
      expect(rUpdated).toBeDefined()
      expect(rInserted).toBeDefined()
      expect(rUpdated![rColIdx('TITLE')].text).toBe('updated-via-e2e')
      expect(rUpdated![rColIdx('AMOUNT')].text).toBe('123.45')
      expect(rUpdated![rColIdx('NOTE')].kind).toBe(ValueKind.KindNull)
      expect(rInserted![rColIdx('TITLE')].text).toBe('inserted-via-e2e')
      expect(rInserted![rColIdx('AMOUNT')].text).toBe('99.95')
      expect(rInserted![rColIdx('NOTE')].text).toBe('e2e-note')

      browseHost.unmount()
      browseHost = undefined

      // 3. QueryTabView on writable Oracle STILL enforces restricted read-only SQL workbench!
      const qTab = (await ws.openQueryTab(rwSaved.id, db, fixtureOwner))!
      await waitUntil(() => qTab.sessionEstablished && !qTab.pendingOp, 'Oracle RW query tab open', 400)
      queryWrapper = mount(QueryTabView, { props: { tab: qTab, active: true } })
      await flushPromises()
      expect(queryWrapper.get('[data-testid="query-restricted-ro-badge"]').text()).toContain('受限只读查询')
      expect(queryWrapper.get('[data-testid="query-restricted-notice"]').text()).toContain('自由编辑器 SQL 保持只读')
      ws.setQuerySql(qTab.id, `DELETE FROM "E2E_WRITE_SCRATCH" WHERE "ID" = 3`)
      await ws.executeQuery(qTab.id, { runMode: 'all', cursorOffset: 0 })
      await waitUntil(() => !qTab.running, 'Oracle RW query tab blocked DELETE', 400)
      expect(qTab.bannerError?.code).toBe(ErrorCode.ErrUnsupported)
      queryWrapper.unmount()
      queryWrapper = undefined

      // 3b. Real Frontend -> Wails -> Oracle Free 23ai PreviewExportSQL -> ExportTablesSQL (2 live rows) + RO import rejection.
      const rwExpPreview = await api.previewExportSQL({
        connectionId: rwSaved.id,
        database: db,
        schema: fixtureOwner,
        tables: ['E2E_WRITE_SCRATCH'],
        includeDdl: true,
        includeData: true,
      })
      expect(rwExpPreview.canExport).toBe(true)
      const expRes = await api.exportTablesSQL({
        taskId: `e2e-ora-exp-${suffix}`,
        connectionId: rwSaved.id,
        database: db,
        schema: fixtureOwner,
        tables: ['E2E_WRITE_SCRATCH'],
        filePath: tmpSqlPath,
        includeDdl: true,
        includeData: true,
        includeDropTable: true,
        targetSnapshot: rwExpPreview.targetSnapshot,
      })
      expect(expRes.status).toBe(TransferStatus.TransferStatusSucceeded)
      expect(expRes.tablesExported).toBe(1)
      expect(expRes.rowsExported).toBe(2)
      expect(expRes.bytesWritten ?? 0).toBeGreaterThan(0)

      await expect(
        api.previewImportSQL({
          connectionId: roSaved.id,
          database: db,
          schema: fixtureOwner,
          filePath: tmpSqlPath,
        }),
      ).rejects.toMatchObject({ code: ErrorCode.ErrReadOnlyDenied })
      await expect(
        api.importSQLFile({
          taskId: `e2e-ora-ro-imp-${suffix}`,
          connectionId: roSaved.id,
          database: db,
          schema: fixtureOwner,
          filePath: tmpSqlPath,
          continueOnError: false,
          targetSnapshot: roExpPreview.targetSnapshot,
        }),
      ).rejects.toMatchObject({ code: ErrorCode.ErrReadOnlyDenied })

      // 4. DatabaseOverviewView + CleanupConfirmModal: real TRUNCATE TABLE on E2E_WRITE_SCRATCH + round-trip ImportSQLFile restore + DROP TABLE on E2E_DROP_SCRATCH.
      const overviewTab = (await ws.openDatabaseOverview(rwSaved.id, db, fixtureOwner))!
      await waitUntil(() => {
        const objs = useSchemaStore().objectsMap[useSchemaStore().objKey(rwSaved.id, db, fixtureOwner)]
        return Boolean(objs?.loaded && objs.tables.some((t) => t.name === 'E2E_WRITE_SCRATCH'))
      }, 'Oracle RW overview objects loaded', 400)

      overviewHost = mount(
        {
          components: { DatabaseOverviewView, CleanupConfirmModal },
          setup: () => ({ tab: overviewTab }),
          template: '<div><DatabaseOverviewView :tab="tab" :active="true" /><CleanupConfirmModal /></div>',
        },
        { attachTo: document.body },
      )
      await flushPromises()
      expect(overviewHost.get('[data-testid="overview-writable-restricted-sql-badge"]').text()).toContain('网格与清理可写')

      await overviewHost.get('[data-testid="overview-row-check-E2E_WRITE_SCRATCH"]').trigger('change')
      await overviewHost.get('[data-testid="overview-batch-truncate"]').trigger('click')
      await waitUntil(() => overviewHost!.find('[data-testid="cleanup-preview-sql"]').exists(), 'Oracle TRUNCATE preview', 400)
      expect(overviewHost.find('[data-testid="cleanup-opt-restart-identity"]').exists()).toBe(false)
      expect(overviewHost.find('[data-testid="cleanup-opt-cascade"]').exists()).toBe(false)
      expect(overviewHost.get('[data-testid="cleanup-atomicity-badge"]').text()).toContain('Oracle 单语句 DDL')
      expect(overviewHost.get('[data-testid="cleanup-preview-sql"]').text()).toBe(`TRUNCATE TABLE "${fixtureOwner}"."E2E_WRITE_SCRATCH"`)

      await overviewHost.get('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await waitUntil(() => ui.cleanupModal === null && !ui.cleanupExecuting, 'Oracle TRUNCATE executed', 400)
      await waitUntil(() => {
        const objs = useSchemaStore().objectsMap[useSchemaStore().objKey(rwSaved.id, db, fixtureOwner)]
        return Boolean(objs?.loaded && !objs.loading)
      }, 'Oracle post-TRUNCATE catalog settled', 400)
      const afterTrunc = await api.browseTable({
        connectionId: rwSaved.id,
        database: db,
        schema: fixtureOwner,
        table: 'E2E_WRITE_SCRATCH',
        page: 1,
        pageSize: 50,
      })
      expect(afterTrunc?.rows ?? []).toHaveLength(0)

      // 4b. Real PreviewImportSQL -> ImportSQLFile restores E2E_WRITE_SCRATCH and both edited rows verbatim!
      const rwImpPreview = await api.previewImportSQL({
        connectionId: rwSaved.id,
        database: db,
        schema: fixtureOwner,
        filePath: tmpSqlPath,
      })
      expect(rwImpPreview.fileSizeBytes).toBeGreaterThan(0)
      expect(rwImpPreview.previewText).toContain('E2E_WRITE_SCRATCH')
      const impRes = await api.importSQLFile({
        taskId: `e2e-ora-imp-${suffix}`,
        connectionId: rwSaved.id,
        database: db,
        schema: fixtureOwner,
        filePath: tmpSqlPath,
        continueOnError: false,
        targetSnapshot: rwImpPreview.targetSnapshot,
        expectedFileSizeBytes: rwImpPreview.fileSizeBytes,
        expectedFileModTimeNs: rwImpPreview.fileModTimeNs,
        expectedFileHeadSha256: rwImpPreview.fileHeadSha256,
      })
      expect(impRes.status).toBe(TransferStatus.TransferStatusSucceeded)
      expect(impRes.failedStmts ?? 0).toBe(0)
      expect(impRes.executedSucceededStmts ?? 0).toBeGreaterThanOrEqual(4)

      const afterImport = await api.browseTable({
        connectionId: rwSaved.id,
        database: db,
        schema: fixtureOwner,
        table: 'E2E_WRITE_SCRATCH',
        page: 1,
        pageSize: 50,
      })
      const impCols = afterImport?.columns ?? []
      const impColIdx = (cName: string) => impCols.findIndex((c) => c.name === cName)
      const impRows = afterImport?.rows ?? []
      expect(impRows).toHaveLength(2)
      const impUpdated = impRows.find((r) => r?.[impColIdx('ID')]?.text === updatedRowId)
      const impInserted = impRows.find((r) => r?.[impColIdx('ID')]?.text === '3')
      expect(impUpdated?.[impColIdx('TITLE')]?.text).toBe('updated-via-e2e')
      expect(impUpdated?.[impColIdx('AMOUNT')]?.text).toBe('123.45')
      expect(impUpdated?.[impColIdx('NOTE')]?.kind).toBe(ValueKind.KindNull)
      expect(impInserted?.[impColIdx('TITLE')]?.text).toBe('inserted-via-e2e')
      expect(impInserted?.[impColIdx('AMOUNT')]?.text).toBe('99.95')
      expect(impInserted?.[impColIdx('NOTE')]?.text).toBe('e2e-note')

      if (overviewHost.find('[data-testid="overview-batch-clear"]').exists()) {
        await overviewHost.get('[data-testid="overview-batch-clear"]').trigger('click')
        await nextTick()
      }
      await overviewHost.get('[data-testid="overview-row-check-E2E_DROP_SCRATCH"]').trigger('change')
      await overviewHost.get('[data-testid="overview-batch-drop"]').trigger('click')
      await waitUntil(() => overviewHost!.find('[data-testid="cleanup-preview-sql"]').exists(), 'Oracle DROP preview', 400)
      expect(overviewHost.get('[data-testid="cleanup-preview-sql"]').text()).toBe(`DROP TABLE "${fixtureOwner}"."E2E_DROP_SCRATCH"`)

      await overviewHost.get('[data-testid="cleanup-confirm-btn"]').trigger('click')
      await waitUntil(() => ui.cleanupModal === null && !ui.cleanupExecuting, 'Oracle DROP executed', 400)
      const tablesAfterDrop = await api.listTables(rwSaved.id, db, fixtureOwner)
      expect(tablesAfterDrop.some((t) => t.name === 'E2E_DROP_SCRATCH')).toBe(false)
    } finally {
      overviewHost?.unmount()
      queryWrapper?.unmount()
      browseHost?.unmount()
      await (
        new Function('m', 'return import(m)') as (
          m: string,
        ) => Promise<{ rmSync?: (p: string, opts?: { force?: boolean }) => void }>
      )('node:fs')
        .then((fsMod) => fsMod.rmSync?.(tmpSqlPath, { force: true }))
        .catch(() => {})
      for (const id of [rwSavedId, roSavedId]) {
        if (!id) continue
        await ws.closeTabsByConnection(id).catch(() => {})
        await api.disconnect(id).catch(() => {})
        await api.deleteConnection(id).catch(() => {})
      }
    }
  }, 90_000)
})

/**
 * Real full-stack Gate 2 E2E tests for MySQL 8.4, PostgreSQL 16, and MariaDB 11.4:
 * Frontend Vue components (TableBrowseView + DataGrid + CellPopoverEditor + ChangePlanModal)
 *   + Pinia stores + generated Wails v3 bindings + real @wailsio/runtime
 *   -> HTTP /wails/runtime -> compiled Go `hesper -tags server` -> real Docker database engines.
 *
 * Skipped during offline unit runs unless HESPER_E2E_URL and per-engine flags are provided.
 */
describe.runIf(RUN_MYSQL)('Gate 2 Real Frontend -> Wails -> MySQL 8.4 E2E', () => {
  let teardownEnv: (() => void) | null = null

  beforeEach(() => {
    teardownEnv = setupE2EEnv()
  })

  afterEach(() => {
    teardownEnv?.()
    teardownEnv = null
  })

  it(
    'completes full MySQL 8.4 UI Browse -> Popover Edit -> Preview -> Apply -> Re-browse, INSERT SQL backslash replay, concurrency conflict highlight, MyISAM/keyless guards, and Error.cause parsing',
    async () => {
      const connStore = useConnectionsStore()
      const wsStore = useWorkspaceStore()
      const gridEdit = useGridEditStore()
      const uiStore = useUiStore()

      const suffix = uniqueSuffix()
      const tbl = `gate2_ui_mysql_${suffix}`
      const replayTbl = `gate2_replay_mysql_${suffix}`
      const helperTabId = `e2e-mysql-helper-${suffix}`

      let savedId = ''
      let helperOpened = false
      let wrapper: ReturnType<typeof mount> | null = null
      let testErr: unknown = null

      try {
        const saved = await connStore.saveConnection({
          name: `gate2-e2e-mysql-${suffix}`,
          driver: EngineType.EngineMySQL,
          envColor: 'green',
          readOnly: false,
          params: {
            host: MYSQL_HOST,
            port: MYSQL_PORT,
            username: MYSQL_USER,
            defaultDatabase: 'sqlm_write_test',
            filePath: '',
            tls: resolveE2ETlsConfig(MYSQL_HOST, 'MYSQL'),
            connectTimeoutS: 10,
          },
          password: MYSQL_PASS,
          updatePassword: true,
        })
        savedId = saved.id

        const connRes = await connStore.connect(saved.id)
        expect(connRes).not.toBeNull()
        expect(connRes?.detectedType).toBe(EngineType.EngineMySQL)

        await api.openTabSession(helperTabId, saved.id, 'sqlm_write_test', '')
        helperOpened = true

        await execHelperSQL(
          helperTabId,
          saved.id,
          'sqlm_write_test',
          '',
          `CREATE TABLE \`${tbl}\` (
            id BIGINT NOT NULL AUTO_INCREMENT,
            name VARCHAR(120) NOT NULL,
            amount DECIMAL(38, 10) NOT NULL,
            note TEXT NULL,
            meta JSON NULL,
            gen_label VARCHAR(160) GENERATED ALWAYS AS (CONCAT(name, '#gen')) STORED,
            PRIMARY KEY (id)
          ) ENGINE=InnoDB`,
        )
        await execHelperSQL(
          helperTabId,
          saved.id,
          'sqlm_write_test',
          '',
          `INSERT INTO \`${tbl}\` (name, amount, note, meta) VALUES
            ('alice', 10.2500000000, NULL, '{"id":9007199254740992}'),
            ('bob', 20.5000000000, 'delete-me', NULL)`,
        )

        // 1. Open real TableBrowseView + ChangePlanModal on InnoDB table
        const tab = await wsStore.openTableBrowse(saved.id, 'sqlm_write_test', '', tbl)
        expect(tab.error).toBeNull()
        expect(tab.tableDetailError).toBe('')
        expect(tab.response?.rows).toHaveLength(2)

        const genCol = tab.tableDetail?.columns?.find((c) => c.name === 'gen_label')
        expect(genCol?.insertable).toBe(false)
        expect(genCol?.updatable).toBe(false)
        expect(genCol?.generatedKind).toBe('stored')

        wrapper = mount(
          {
            components: { TableBrowseView, ChangePlanModal, ValueInspector },
            setup: () => ({ tab }),
            template: '<div><TableBrowseView :tab="tab" /><ChangePlanModal /><ValueInspector /></div>',
          },
          { attachTo: document.body },
        )
        await nextTick()

        // Positive baseline: selecting an existing row on a keyed InnoDB table enables the delete button
        await selectExistingRow(wrapper, 'row-1')
        expect(
          (wrapper.find('[data-testid="browse-delete-row-btn"]').element as HTMLButtonElement).disabled,
        ).toBe(false)

        // 2. Edit row 0 note via real CellPopoverEditor with backslash + single quote
        const cols = tab.response!.columns!
        const noteColIdx = cols.findIndex((c) => c.name === 'note')
        const amountColIdx = cols.findIndex((c) => c.name === 'amount')
        const metaColIdx = cols.findIndex((c) => c.name === 'meta')
        expect(noteColIdx).toBeGreaterThan(-1)

        await editCellViaPopover(wrapper, 'row-1', noteColIdx, "C:\\tmp\\tab'quote")
        gridEdit.setExistingCell(tab.id, 0, 'amount', tab.response!.rows![0]![amountColIdx], {
          mode: CellInputMode.CellInputLiteral,
          text: '9876543210987654321012345678.1234567890',
        })
        gridEdit.setExistingCell(tab.id, 0, 'meta', tab.response!.rows![0]![metaColIdx], {
          mode: CellInputMode.CellInputLiteral,
          text: '{"id":9007199254740993}',
        })

        // Mark row 1 for DELETE
        gridEdit.toggleDeleteExistingRow(tab.id, 1)

        // Click real [+ 新增行] button and fill new row
        await wrapper.find('[data-testid="browse-add-row-btn"]').trigger('click')
        await nextTick()
        await nextTick()
        gridEdit.closeCellEditor()
        const insRow = gridEdit.getDraft(tab.id)?.inserts[0]
        expect(insRow).toBeDefined()
        gridEdit.setInsertCell(tab.id, insRow!.rowKey, 'name', {
          mode: CellInputMode.CellInputLiteral,
          text: 'carol',
        })
        gridEdit.setInsertCell(tab.id, insRow!.rowKey, 'amount', {
          mode: CellInputMode.CellInputLiteral,
          text: '30.5000000000',
        })
        gridEdit.setInsertCell(tab.id, insRow!.rowKey, 'note', {
          mode: CellInputMode.CellInputLiteral,
          text: '',
        })
        gridEdit.setInsertCell(tab.id, insRow!.rowKey, 'meta', {
          mode: CellInputMode.CellInputNull,
          text: '',
        })
        await nextTick()

        // 3. Click real [预览并提交] -> wait for PreviewGridChanges -> click Submit -> wait for ApplyGridChanges + auto-refresh
        await wrapper.find('[data-testid="browse-preview-commit-btn"]').trigger('click')
        await waitUntil(
          () => !wrapper!.find('[data-testid="change-plan-loading"]').exists(),
          'MySQL ChangePlanModal preview finished',
        )

        const steps = wrapper.findAll('[data-testid="change-plan-step"]')
        expect(steps).toHaveLength(3)
        expect(steps[0].text().toLowerCase()).toContain('delete')
        expect(steps[1].text().toLowerCase()).toContain('update')
        expect(steps[2].text().toLowerCase()).toContain('insert')

        await wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
        await waitUntil(
          () => uiStore.changePlanTabId === null && !tab.loading,
          'MySQL ChangePlanModal commit and post-commit refresh finished',
        )

        expect(uiStore.changePlanTabId).toBeNull()
        expect(tab.loading).toBe(false)
        expect(gridEdit.hasChanges(tab.id)).toBe(false)
        expect(gridEdit.hasPostCommitRefreshError(tab.id)).toBe(false)
        expect(tab.response?.rows).toHaveLength(2)

        const refreshedCols = tab.response!.columns!
        const colIdx = (name: string) => refreshedCols.findIndex((c) => c.name === name)
        const r0 = tab.response!.rows![0]!
        const r1 = tab.response!.rows![1]!

        expect(r0[colIdx('name')].text).toBe('alice')
        expect(r0[colIdx('amount')].text).toBe('9876543210987654321012345678.1234567890')
        expect(r0[colIdx('note')].text).toBe("C:\\tmp\\tab'quote")
        expect(r0[colIdx('meta')].text?.replace(/\s+/g, '')).toBe('{"id":9007199254740993}')
        expect(r0[colIdx('gen_label')].text).toBe('alice#gen')

        expect(r1[colIdx('name')].text).toBe('carol')
        expect(r1[colIdx('amount')].text).toBe('30.5000000000')
        expect(r1[colIdx('note')].kind).toBe(ValueKind.KindString)
        expect(r1[colIdx('note')].text ?? '').toBe('')
        expect(r1[colIdx('meta')].kind).toBe(ValueKind.KindNull)
        expect(r1[colIdx('gen_label')].text).toBe('carol#gen')

        // 4. Verify dialect-safe MySQL INSERT SQL export with backslash replays identically on real MySQL 8.4
        await execHelperSQL(
          helperTabId,
          saved.id,
          'sqlm_write_test',
          '',
          `CREATE TABLE \`${replayTbl}\` (
            name VARCHAR(120) NOT NULL,
            amount DECIMAL(38, 10) NOT NULL,
            note TEXT NULL,
            meta JSON NULL
          ) ENGINE=InnoDB`,
        )
        const exportNames = ['name', 'amount', 'note', 'meta']
        const exportCols: ColumnMeta[] = exportNames.map((n) => refreshedCols[colIdx(n)])
        const exportRows: CellValue[][] = [exportNames.map((n) => r0[colIdx(n)])]
        const insertSql = rowsToInsertSQL(
          { schema: 'sqlm_write_test', table: replayTbl },
          exportCols,
          exportRows,
          EngineType.EngineMySQL,
        )
        expect(insertSql).not.toContain('\\')
        await execHelperSQL(helperTabId, saved.id, 'sqlm_write_test', '', insertSql)
        const replayRes = await execHelperSQL(
          helperTabId,
          saved.id,
          'sqlm_write_test',
          '',
          `SELECT name, amount, note, meta FROM \`${replayTbl}\``,
        )
        const replayedRow = replayRes.statements?.[0]?.rows?.[0]
        expect(replayedRow?.[0]?.text).toBe('alice')
        expect(replayedRow?.[1]?.text).toBe('9876543210987654321012345678.1234567890')
        expect(replayedRow?.[2]?.text).toBe("C:\\tmp\\tab'quote")
        expect(replayedRow?.[3]?.text?.replace(/\s+/g, '')).toBe('{"id":9007199254740993}')

        // 5. Real Concurrency Conflict (ERR_CONCURRENCY_CONFLICT) UI flow + DB rollback readback
        gridEdit.setExistingCell(tab.id, 0, 'name', r0[colIdx('name')], {
          mode: CellInputMode.CellInputLiteral,
          text: 'alice-from-ui',
        })
        await nextTick()

        // Mutate same row externally before user submits
        await execHelperSQL(
          helperTabId,
          saved.id,
          'sqlm_write_test',
          '',
          `UPDATE \`${tbl}\` SET name = 'alice-concurrent-other-session' WHERE id = ${r0[colIdx('id')].text}`,
        )

        await wrapper.find('[data-testid="browse-preview-commit-btn"]').trigger('click')
        await waitUntil(
          () => !wrapper!.find('[data-testid="change-plan-loading"]').exists(),
          'MySQL concurrency conflict preview finished',
        )
        await wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
        await waitUntil(
          () => wrapper!.find('[data-testid="change-plan-apply-error"]').exists(),
          'MySQL concurrency conflict apply error rendered',
        )

        expect(wrapper.find('[data-testid="change-plan-apply-error"]').exists()).toBe(true)
        expect(wrapper.find('[data-testid="change-plan-locate-conflict-btn"]').exists()).toBe(true)
        expect(gridEdit.hasChanges(tab.id)).toBe(true)
        expect(gridEdit.getDraft(tab.id)?.conflictRowKey).toBe('row-1')

        // Read back the conflicting row directly from MySQL to prove rollback preserved the external update
        const conflictReadback = await execHelperSQL(
          helperTabId,
          saved.id,
          'sqlm_write_test',
          '',
          `SELECT name FROM \`${tbl}\` WHERE id = ${r0[colIdx('id')].text}`,
        )
        expect(conflictReadback.statements?.[0]?.rows?.[0]?.[0]?.text).toBe(
          'alice-concurrent-other-session',
        )

        await wrapper.find('[data-testid="change-plan-locate-conflict-btn"]').trigger('click')
        await nextTick()
        expect(uiStore.changePlanTabId).toBeNull()
        expect(wrapper.find('[data-testid="browse-conflict-banner"]').exists()).toBe(true)
        expect(wrapper.find('[data-row-key="row-1"][data-row-conflict="true"]').exists()).toBe(true)

        gridEdit.discardDrafts(tab.id)
        wrapper.unmount()
        wrapper = null

        // 6. MyISAM non-transactional table UI guard (sqlm_demo.legacy_logs)
        const myisamTab = await wsStore.openTableBrowse(saved.id, 'sqlm_demo', '', 'legacy_logs')
        expect(myisamTab.error).toBeNull()
        expect(myisamTab.response?.editability?.batchTransactional).toBe(false)
        wrapper = mount(
          {
            components: { TableBrowseView },
            setup: () => ({ tab: myisamTab }),
            template: '<TableBrowseView :tab="tab" />',
          },
          { attachTo: document.body },
        )
        await nextTick()
        await selectExistingRow(wrapper, 'row-1')
        expect(
          (wrapper.find('[data-testid="browse-add-row-btn"]').element as HTMLButtonElement).disabled,
        ).toBe(true)
        expect(
          (wrapper.find('[data-testid="browse-delete-row-btn"]').element as HTMLButtonElement).disabled,
        ).toBe(true)
        expect(wrapper.find('[data-testid="browse-editability-summary"]').text()).toContain('MyISAM')
        wrapper.unmount()
        wrapper = null

        // 7. Keyless InnoDB table UI guard (sqlm_demo.no_pk_notes) -> insert allowed, update/delete blocked even with a row selected
        const noPkTab = await wsStore.openTableBrowse(saved.id, 'sqlm_demo', '', 'no_pk_notes')
        expect(noPkTab.error).toBeNull()
        expect(noPkTab.response?.editability?.rowIdentity).toBe('none')
        expect(noPkTab.response?.editability?.batchTransactional).toBe(true)
        wrapper = mount(
          {
            components: { TableBrowseView },
            setup: () => ({ tab: noPkTab }),
            template: '<TableBrowseView :tab="tab" />',
          },
          { attachTo: document.body },
        )
        await nextTick()
        await selectExistingRow(wrapper, 'row-1')
        expect(
          (wrapper.find('[data-testid="browse-add-row-btn"]').element as HTMLButtonElement).disabled,
        ).toBe(false)
        expect(
          (wrapper.find('[data-testid="browse-delete-row-btn"]').element as HTMLButtonElement).disabled,
        ).toBe(true)
        wrapper.unmount()
        wrapper = null

        // 8. Real Wails 3.1.0 Error.cause parsing: non-existent planId -> ERR_PLAN_INVALIDATED
        let caught: unknown = null
        try {
          await api.applyGridChanges({ connectionId: saved.id, planId: `plan-missing-mysql-${suffix}` })
        } catch (err) {
          caught = err
        }
        expect(caught).not.toBeNull()
        expect((caught as { code?: string }).code).toBe(ErrorCode.ErrPlanInvalidated)
      } catch (err) {
        testErr = err
        throw err
      } finally {
        let cleanupErr: unknown = null
        wrapper?.unmount()
        if (helperOpened && savedId) {
          try {
            await execHelperSQL(
              helperTabId,
              savedId,
              'sqlm_write_test',
              '',
              `DROP TABLE IF EXISTS \`${tbl}\`, \`${replayTbl}\``,
            )
          } catch (err) {
            cleanupErr = err
          }
          await api.closeTab(helperTabId).catch(() => {})
        }
        if (savedId) {
          await connStore.disconnect(savedId).catch(() => {})
          await connStore.deleteConnection(savedId).catch(() => {})
        }
        if (cleanupErr) {
          const msg = `Failed to drop MySQL E2E fixture tables (${tbl}, ${replayTbl}): ${cleanupErr instanceof Error ? cleanupErr.message : String(cleanupErr)}`
          if (!testErr) {
            throw new Error(msg)
          }
          console.error(msg)
        }
      }
    },
    30_000,
  )
})

describe.runIf(RUN_POSTGRES)('Gate 2 Real Frontend -> Wails -> PostgreSQL 16 E2E', () => {
  let teardownEnv: (() => void) | null = null

  beforeEach(() => {
    teardownEnv = setupE2EEnv()
  })

  afterEach(() => {
    teardownEnv?.()
    teardownEnv = null
  })

  it(
    'completes full PostgreSQL 16 (analytics schema) UI Browse -> Popover Edit -> Preview -> Apply -> Re-browse, concurrency conflict highlight, keyless INSERT commit, and Error.cause parsing',
    async () => {
      const connStore = useConnectionsStore()
      const wsStore = useWorkspaceStore()
      const gridEdit = useGridEditStore()
      const uiStore = useUiStore()

      const suffix = uniqueSuffix()
      const tbl = `gate2_ui_pg_${suffix}`
      const noPkTbl = `gate2_nopk_pg_${suffix}`
      const helperTabId = `e2e-pg-helper-${suffix}`

      let savedId = ''
      let helperOpened = false
      let wrapper: ReturnType<typeof mount> | null = null
      let testErr: unknown = null

      try {
        const saved = await connStore.saveConnection({
          name: `gate2-e2e-pg-${suffix}`,
          driver: EngineType.EnginePostgres,
          envColor: 'green',
          readOnly: false,
          params: {
            host: PG_HOST,
            port: PG_PORT,
            username: PG_USER,
            defaultDatabase: 'sqlm_demo',
            filePath: '',
            tls: resolveE2ETlsConfig(PG_HOST, 'PG'),
            connectTimeoutS: 10,
          },
          password: PG_PASS,
          updatePassword: true,
        })
        savedId = saved.id

        const connRes = await connStore.connect(saved.id)
        expect(connRes).not.toBeNull()
        expect(connRes?.detectedType).toBe(EngineType.EnginePostgres)

        await api.openTabSession(helperTabId, saved.id, 'sqlm_demo', 'analytics')
        helperOpened = true

        await execHelperSQL(
          helperTabId,
          saved.id,
          'sqlm_demo',
          'analytics',
          `CREATE TABLE analytics."${tbl}" (
            id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
            name TEXT NOT NULL,
            balance NUMERIC(38, 10) NOT NULL,
            note TEXT NULL,
            meta JSONB NULL,
            gen_tag TEXT GENERATED ALWAYS AS (name || ':pg') STORED
          )`,
        )
        await execHelperSQL(
          helperTabId,
          saved.id,
          'sqlm_demo',
          'analytics',
          `INSERT INTO analytics."${tbl}" (name, balance, note, meta) VALUES
            ('alice', 10.2500000000, NULL, '{"id":9007199254740992}'),
            ('bob', 20.5000000000, 'delete-me', NULL)`,
        )

        // 1. Open real TableBrowseView on non-default schema `analytics`
        const tab = await wsStore.openTableBrowse(saved.id, 'sqlm_demo', 'analytics', tbl)
        expect(tab.error).toBeNull()
        expect(tab.tableDetailError).toBe('')
        expect(tab.response?.rows).toHaveLength(2)

        const idCol = tab.tableDetail?.columns?.find((c) => c.name === 'id')
        const genCol = tab.tableDetail?.columns?.find((c) => c.name === 'gen_tag')
        expect(idCol?.identityKind).toBe('always')
        expect(idCol?.insertable).toBe(false)
        expect(genCol?.generatedKind).toBe('stored')
        expect(genCol?.insertable).toBe(false)
        expect(genCol?.updatable).toBe(false)

        wrapper = mount(
          {
            components: { TableBrowseView, ChangePlanModal, ValueInspector },
            setup: () => ({ tab }),
            template: '<div><TableBrowseView :tab="tab" /><ChangePlanModal /><ValueInspector /></div>',
          },
          { attachTo: document.body },
        )
        await nextTick()

        // Positive baseline: selecting an existing row on a keyed PG table enables the delete button
        await selectExistingRow(wrapper, 'row-1')
        expect(
          (wrapper.find('[data-testid="browse-delete-row-btn"]').element as HTMLButtonElement).disabled,
        ).toBe(false)

        // 2. Edit row 0 via real CellPopoverEditor + stage UPDATE / DELETE / INSERT
        const cols = tab.response!.columns!
        const noteColIdx = cols.findIndex((c) => c.name === 'note')
        const balanceColIdx = cols.findIndex((c) => c.name === 'balance')
        const metaColIdx = cols.findIndex((c) => c.name === 'meta')

        await editCellViaPopover(wrapper, 'row-1', noteColIdx, "C:\\pg\\path'1")
        gridEdit.setExistingCell(tab.id, 0, 'balance', tab.response!.rows![0]![balanceColIdx], {
          mode: CellInputMode.CellInputLiteral,
          text: '9876543210987654321012345678.1234567890',
        })
        gridEdit.setExistingCell(tab.id, 0, 'meta', tab.response!.rows![0]![metaColIdx], {
          mode: CellInputMode.CellInputLiteral,
          text: '{"id":9007199254740993}',
        })
        gridEdit.toggleDeleteExistingRow(tab.id, 1)

        await wrapper.find('[data-testid="browse-add-row-btn"]').trigger('click')
        await nextTick()
        await nextTick()
        gridEdit.closeCellEditor()
        const insRow = gridEdit.getDraft(tab.id)?.inserts[0]
        expect(insRow).toBeDefined()
        gridEdit.setInsertCell(tab.id, insRow!.rowKey, 'name', {
          mode: CellInputMode.CellInputLiteral,
          text: 'carol',
        })
        gridEdit.setInsertCell(tab.id, insRow!.rowKey, 'balance', {
          mode: CellInputMode.CellInputLiteral,
          text: '42.2500000000',
        })
        gridEdit.setInsertCell(tab.id, insRow!.rowKey, 'note', {
          mode: CellInputMode.CellInputLiteral,
          text: '',
        })
        gridEdit.setInsertCell(tab.id, insRow!.rowKey, 'meta', {
          mode: CellInputMode.CellInputNull,
          text: '',
        })
        await nextTick()

        // 3. Preview & Commit through ChangePlanModal
        await wrapper.find('[data-testid="browse-preview-commit-btn"]').trigger('click')
        await waitUntil(
          () => !wrapper!.find('[data-testid="change-plan-loading"]').exists(),
          'PostgreSQL ChangePlanModal preview finished',
        )

        const steps = wrapper.findAll('[data-testid="change-plan-step"]')
        expect(steps).toHaveLength(3)
        expect(steps[0].text().toLowerCase()).toContain('delete')
        expect(steps[1].text().toLowerCase()).toContain('update')
        expect(steps[2].text().toLowerCase()).toContain('insert')

        await wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
        await waitUntil(
          () => uiStore.changePlanTabId === null && !tab.loading,
          'PostgreSQL ChangePlanModal commit and post-commit refresh finished',
        )

        expect(uiStore.changePlanTabId).toBeNull()
        expect(tab.loading).toBe(false)
        expect(gridEdit.hasChanges(tab.id)).toBe(false)
        expect(gridEdit.hasPostCommitRefreshError(tab.id)).toBe(false)
        expect(tab.response?.rows).toHaveLength(2)

        const refreshedCols = tab.response!.columns!
        const colIdx = (name: string) => refreshedCols.findIndex((c) => c.name === name)
        const r0 = tab.response!.rows![0]!
        const r1 = tab.response!.rows![1]!

        expect(r0[colIdx('name')].text).toBe('alice')
        expect(r0[colIdx('balance')].text).toBe('9876543210987654321012345678.1234567890')
        expect(r0[colIdx('note')].text).toBe("C:\\pg\\path'1")
        expect(r0[colIdx('meta')].text?.replace(/\s+/g, '')).toBe('{"id":9007199254740993}')
        expect(r0[colIdx('gen_tag')].text).toBe('alice:pg')

        expect(r1[colIdx('name')].text).toBe('carol')
        expect(r1[colIdx('balance')].text).toBe('42.2500000000')
        expect(r1[colIdx('note')].kind).toBe(ValueKind.KindString)
        expect(r1[colIdx('note')].text ?? '').toBe('')
        expect(r1[colIdx('meta')].kind).toBe(ValueKind.KindNull)
        expect(r1[colIdx('gen_tag')].text).toBe('carol:pg')

        // 4. Real Concurrency Conflict UI flow + DB rollback readback on PostgreSQL
        gridEdit.setExistingCell(tab.id, 0, 'name', r0[colIdx('name')], {
          mode: CellInputMode.CellInputLiteral,
          text: 'alice-from-ui',
        })
        await nextTick()

        await execHelperSQL(
          helperTabId,
          saved.id,
          'sqlm_demo',
          'analytics',
          `UPDATE analytics."${tbl}" SET name = 'alice-concurrent-pg' WHERE id = ${r0[colIdx('id')].text}`,
        )

        await wrapper.find('[data-testid="browse-preview-commit-btn"]').trigger('click')
        await waitUntil(
          () => !wrapper!.find('[data-testid="change-plan-loading"]').exists(),
          'PostgreSQL concurrency conflict preview finished',
        )
        await wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
        await waitUntil(
          () => wrapper!.find('[data-testid="change-plan-apply-error"]').exists(),
          'PostgreSQL concurrency conflict apply error rendered',
        )

        expect(wrapper.find('[data-testid="change-plan-apply-error"]').exists()).toBe(true)
        expect(wrapper.find('[data-testid="change-plan-locate-conflict-btn"]').exists()).toBe(true)
        expect(gridEdit.hasChanges(tab.id)).toBe(true)
        expect(gridEdit.getDraft(tab.id)?.conflictRowKey).toBe('row-1')

        // Read back the conflicting row directly from PostgreSQL to prove rollback preserved the external update
        const conflictReadback = await execHelperSQL(
          helperTabId,
          saved.id,
          'sqlm_demo',
          'analytics',
          `SELECT name FROM analytics."${tbl}" WHERE id = ${r0[colIdx('id')].text}`,
        )
        expect(conflictReadback.statements?.[0]?.rows?.[0]?.[0]?.text).toBe('alice-concurrent-pg')

        await wrapper.find('[data-testid="change-plan-locate-conflict-btn"]').trigger('click')
        await nextTick()
        expect(wrapper.find('[data-testid="browse-conflict-banner"]').exists()).toBe(true)
        expect(wrapper.find('[data-row-key="row-1"][data-row-conflict="true"]').exists()).toBe(true)

        gridEdit.discardDrafts(tab.id)
        wrapper.unmount()
        wrapper = null

        // 5. Keyless PostgreSQL table -> UPDATE/DELETE blocked even with a row selected, INSERT allowed and committed via ChangePlanModal
        await execHelperSQL(
          helperTabId,
          saved.id,
          'sqlm_demo',
          'analytics',
          `CREATE TABLE analytics."${noPkTbl}" (title TEXT NOT NULL, content TEXT NULL);
           INSERT INTO analytics."${noPkTbl}" (title, content) VALUES ('seed-1', 'initial');`,
        )

        const noPkTab = await wsStore.openTableBrowse(saved.id, 'sqlm_demo', 'analytics', noPkTbl)
        expect(noPkTab.error).toBeNull()
        expect(noPkTab.response?.editability?.rowIdentity).toBe('none')
        expect(noPkTab.response?.rows).toHaveLength(1)

        wrapper = mount(
          {
            components: { TableBrowseView, ChangePlanModal },
            setup: () => ({ tab: noPkTab }),
            template: '<div><TableBrowseView :tab="tab" /><ChangePlanModal /></div>',
          },
          { attachTo: document.body },
        )
        await nextTick()
        await selectExistingRow(wrapper, 'row-1')

        expect(
          (wrapper.find('[data-testid="browse-add-row-btn"]').element as HTMLButtonElement).disabled,
        ).toBe(false)
        expect(
          (wrapper.find('[data-testid="browse-delete-row-btn"]').element as HTMLButtonElement).disabled,
        ).toBe(true)

        await wrapper.find('[data-testid="browse-add-row-btn"]').trigger('click')
        await nextTick()
        await nextTick()
        gridEdit.closeCellEditor()
        const noPkIns = gridEdit.getDraft(noPkTab.id)?.inserts[0]
        expect(noPkIns).toBeDefined()
        gridEdit.setInsertCell(noPkTab.id, noPkIns!.rowKey, 'title', {
          mode: CellInputMode.CellInputLiteral,
          text: 'inserted-without-pk',
        })
        gridEdit.setInsertCell(noPkTab.id, noPkIns!.rowKey, 'content', {
          mode: CellInputMode.CellInputLiteral,
          text: 'pg-insert-ok',
        })
        await nextTick()

        await wrapper.find('[data-testid="browse-preview-commit-btn"]').trigger('click')
        await waitUntil(
          () => !wrapper!.find('[data-testid="change-plan-loading"]').exists(),
          'PostgreSQL keyless INSERT preview finished',
        )
        expect(wrapper.findAll('[data-testid="change-plan-step"]')).toHaveLength(1)
        await wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
        await waitUntil(
          () => uiStore.changePlanTabId === null && !noPkTab.loading,
          'PostgreSQL keyless INSERT commit and refresh finished',
        )

        expect(noPkTab.loading).toBe(false)
        expect(noPkTab.response?.rows).toHaveLength(2)
        expect(noPkTab.response?.rows?.some((r) => r?.[0]?.text === 'inserted-without-pk')).toBe(true)
        wrapper.unmount()
        wrapper = null

        // 6. Real Wails 3.1.0 Error.cause parsing
        let caught: unknown = null
        try {
          await api.applyGridChanges({ connectionId: saved.id, planId: `plan-missing-pg-${suffix}` })
        } catch (err) {
          caught = err
        }
        expect(caught).not.toBeNull()
        expect((caught as { code?: string }).code).toBe(ErrorCode.ErrPlanInvalidated)
      } catch (err) {
        testErr = err
        throw err
      } finally {
        let cleanupErr: unknown = null
        wrapper?.unmount()
        if (helperOpened && savedId) {
          try {
            await execHelperSQL(
              helperTabId,
              savedId,
              'sqlm_demo',
              'analytics',
              `DROP TABLE IF EXISTS analytics."${tbl}", analytics."${noPkTbl}"`,
            )
          } catch (err) {
            cleanupErr = err
          }
          await api.closeTab(helperTabId).catch(() => {})
        }
        if (savedId) {
          await connStore.disconnect(savedId).catch(() => {})
          await connStore.deleteConnection(savedId).catch(() => {})
        }
        if (cleanupErr) {
          const msg = `Failed to drop PostgreSQL E2E fixture tables (${tbl}, ${noPkTbl}): ${cleanupErr instanceof Error ? cleanupErr.message : String(cleanupErr)}`
          if (!testErr) {
            throw new Error(msg)
          }
          console.error(msg)
        }
      }
    },
    30_000,
  )
})

describe.runIf(RUN_MARIADB)('Gate 2 Real Frontend -> Wails -> MariaDB 11.4 E2E', () => {
  let teardownEnv: (() => void) | null = null

  beforeEach(() => {
    teardownEnv = setupE2EEnv()
  })

  afterEach(() => {
    teardownEnv?.()
    teardownEnv = null
  })

  it(
    'completes full MariaDB 11.4 UI Browse -> Popover Edit -> Preview -> Apply -> Re-browse, INSERT SQL backslash replay, concurrency conflict highlight, MyISAM/keyless guards, and Error.cause parsing',
    async () => {
      const connStore = useConnectionsStore()
      const wsStore = useWorkspaceStore()
      const gridEdit = useGridEditStore()
      const uiStore = useUiStore()

      const suffix = uniqueSuffix()
      const tbl = `gate2_ui_mdb_${suffix}`
      const replayTbl = `gate2_replay_mdb_${suffix}`
      const helperTabId = `e2e-mdb-helper-${suffix}`

      let savedId = ''
      let helperOpened = false
      let wrapper: ReturnType<typeof mount> | null = null
      let testErr: unknown = null

      try {
        const saved = await connStore.saveConnection({
          name: `gate2-e2e-mariadb-${suffix}`,
          driver: EngineType.EngineMariaDB,
          envColor: 'green',
          readOnly: false,
          params: {
            host: MARIADB_HOST,
            port: MARIADB_PORT,
            username: MARIADB_USER,
            defaultDatabase: 'sqlm_write_test',
            filePath: '',
            tls: resolveE2ETlsConfig(MARIADB_HOST, 'MARIADB'),
            connectTimeoutS: 10,
          },
          password: MARIADB_PASS,
          updatePassword: true,
        })
        savedId = saved.id

        const connRes = await connStore.connect(saved.id)
        expect(connRes).not.toBeNull()
        expect(connRes?.detectedType).toBe(EngineType.EngineMariaDB)

        await api.openTabSession(helperTabId, saved.id, 'sqlm_write_test', '')
        helperOpened = true

        await execHelperSQL(
          helperTabId,
          saved.id,
          'sqlm_write_test',
          '',
          `CREATE TABLE \`${tbl}\` (
            id BIGINT NOT NULL AUTO_INCREMENT,
            name VARCHAR(120) NOT NULL,
            amount DECIMAL(38, 10) NOT NULL,
            note TEXT NULL,
            meta JSON NULL,
            gen_label VARCHAR(160) GENERATED ALWAYS AS (CONCAT(name, '#mdb')) STORED,
            PRIMARY KEY (id)
          ) ENGINE=InnoDB`,
        )
        await execHelperSQL(
          helperTabId,
          saved.id,
          'sqlm_write_test',
          '',
          `INSERT INTO \`${tbl}\` (name, amount, note, meta) VALUES
            ('alice', 10.2500000000, NULL, '{"id":9007199254740992}'),
            ('bob', 20.5000000000, 'delete-me', NULL)`,
        )

        // 1. Open real TableBrowseView on MariaDB InnoDB table
        const tab = await wsStore.openTableBrowse(saved.id, 'sqlm_write_test', '', tbl)
        expect(tab.error).toBeNull()
        expect(tab.tableDetailError).toBe('')
        expect(tab.response?.rows).toHaveLength(2)

        const genCol = tab.tableDetail?.columns?.find((c) => c.name === 'gen_label')
        expect(genCol?.insertable).toBe(false)
        expect(genCol?.updatable).toBe(false)
        expect(genCol?.generatedKind).toBe('stored')

        wrapper = mount(
          {
            components: { TableBrowseView, ChangePlanModal, ValueInspector },
            setup: () => ({ tab }),
            template: '<div><TableBrowseView :tab="tab" /><ChangePlanModal /><ValueInspector /></div>',
          },
          { attachTo: document.body },
        )
        await nextTick()

        // Positive baseline: selecting an existing row on a keyed MariaDB InnoDB table enables the delete button
        await selectExistingRow(wrapper, 'row-1')
        expect(
          (wrapper.find('[data-testid="browse-delete-row-btn"]').element as HTMLButtonElement).disabled,
        ).toBe(false)

        // 2. Edit row 0 via real CellPopoverEditor + stage UPDATE / DELETE / INSERT
        const cols = tab.response!.columns!
        const noteColIdx = cols.findIndex((c) => c.name === 'note')
        const amountColIdx = cols.findIndex((c) => c.name === 'amount')
        const metaColIdx = cols.findIndex((c) => c.name === 'meta')

        await editCellViaPopover(wrapper, 'row-1', noteColIdx, "C:\\mariadb\\path'1")
        gridEdit.setExistingCell(tab.id, 0, 'amount', tab.response!.rows![0]![amountColIdx], {
          mode: CellInputMode.CellInputLiteral,
          text: '9876543210987654321012345678.1234567890',
        })
        gridEdit.setExistingCell(tab.id, 0, 'meta', tab.response!.rows![0]![metaColIdx], {
          mode: CellInputMode.CellInputLiteral,
          text: '{"id":9007199254740993}',
        })
        gridEdit.toggleDeleteExistingRow(tab.id, 1)

        await wrapper.find('[data-testid="browse-add-row-btn"]').trigger('click')
        await nextTick()
        await nextTick()
        gridEdit.closeCellEditor()
        const insRow = gridEdit.getDraft(tab.id)?.inserts[0]
        expect(insRow).toBeDefined()
        gridEdit.setInsertCell(tab.id, insRow!.rowKey, 'name', {
          mode: CellInputMode.CellInputLiteral,
          text: 'carol',
        })
        gridEdit.setInsertCell(tab.id, insRow!.rowKey, 'amount', {
          mode: CellInputMode.CellInputLiteral,
          text: '30.5000000000',
        })
        gridEdit.setInsertCell(tab.id, insRow!.rowKey, 'note', {
          mode: CellInputMode.CellInputLiteral,
          text: '',
        })
        gridEdit.setInsertCell(tab.id, insRow!.rowKey, 'meta', {
          mode: CellInputMode.CellInputNull,
          text: '',
        })
        await nextTick()

        // 3. Preview & Commit via ChangePlanModal
        await wrapper.find('[data-testid="browse-preview-commit-btn"]').trigger('click')
        await waitUntil(
          () => !wrapper!.find('[data-testid="change-plan-loading"]').exists(),
          'MariaDB ChangePlanModal preview finished',
        )

        const steps = wrapper.findAll('[data-testid="change-plan-step"]')
        expect(steps).toHaveLength(3)
        expect(steps[0].text().toLowerCase()).toContain('delete')
        expect(steps[1].text().toLowerCase()).toContain('update')
        expect(steps[2].text().toLowerCase()).toContain('insert')

        await wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
        await waitUntil(
          () => uiStore.changePlanTabId === null && !tab.loading,
          'MariaDB ChangePlanModal commit and post-commit refresh finished',
        )

        expect(uiStore.changePlanTabId).toBeNull()
        expect(tab.loading).toBe(false)
        expect(gridEdit.hasChanges(tab.id)).toBe(false)
        expect(gridEdit.hasPostCommitRefreshError(tab.id)).toBe(false)
        expect(tab.response?.rows).toHaveLength(2)

        const refreshedCols = tab.response!.columns!
        const colIdx = (name: string) => refreshedCols.findIndex((c) => c.name === name)
        const r0 = tab.response!.rows![0]!
        const r1 = tab.response!.rows![1]!

        expect(r0[colIdx('name')].text).toBe('alice')
        expect(r0[colIdx('amount')].text).toBe('9876543210987654321012345678.1234567890')
        expect(r0[colIdx('note')].text).toBe("C:\\mariadb\\path'1")
        expect(r0[colIdx('meta')].text?.replace(/\s+/g, '')).toBe('{"id":9007199254740993}')
        expect(r0[colIdx('gen_label')].text).toBe('alice#mdb')

        expect(r1[colIdx('name')].text).toBe('carol')
        expect(r1[colIdx('amount')].text).toBe('30.5000000000')
        expect(r1[colIdx('note')].kind).toBe(ValueKind.KindString)
        expect(r1[colIdx('note')].text ?? '').toBe('')
        expect(r1[colIdx('meta')].kind).toBe(ValueKind.KindNull)
        expect(r1[colIdx('gen_label')].text).toBe('carol#mdb')

        // 4. Verify dialect-safe MariaDB INSERT SQL export with backslash replays identically on real MariaDB 11.4
        await execHelperSQL(
          helperTabId,
          saved.id,
          'sqlm_write_test',
          '',
          `CREATE TABLE \`${replayTbl}\` (
            name VARCHAR(120) NOT NULL,
            amount DECIMAL(38, 10) NOT NULL,
            note TEXT NULL,
            meta JSON NULL
          ) ENGINE=InnoDB`,
        )
        const exportNames = ['name', 'amount', 'note', 'meta']
        const exportCols: ColumnMeta[] = exportNames.map((n) => refreshedCols[colIdx(n)])
        const exportRows: CellValue[][] = [exportNames.map((n) => r0[colIdx(n)])]
        const insertSql = rowsToInsertSQL(
          { schema: 'sqlm_write_test', table: replayTbl },
          exportCols,
          exportRows,
          EngineType.EngineMariaDB,
        )
        expect(insertSql).not.toContain('\\')
        await execHelperSQL(helperTabId, saved.id, 'sqlm_write_test', '', insertSql)
        const replayRes = await execHelperSQL(
          helperTabId,
          saved.id,
          'sqlm_write_test',
          '',
          `SELECT name, amount, note, meta FROM \`${replayTbl}\``,
        )
        const replayedRow = replayRes.statements?.[0]?.rows?.[0]
        expect(replayedRow?.[0]?.text).toBe('alice')
        expect(replayedRow?.[1]?.text).toBe('9876543210987654321012345678.1234567890')
        expect(replayedRow?.[2]?.text).toBe("C:\\mariadb\\path'1")
        expect(replayedRow?.[3]?.text?.replace(/\s+/g, '')).toBe('{"id":9007199254740993}')

        // 5. Real Concurrency Conflict UI flow + DB rollback readback on MariaDB
        gridEdit.setExistingCell(tab.id, 0, 'name', r0[colIdx('name')], {
          mode: CellInputMode.CellInputLiteral,
          text: 'alice-from-ui',
        })
        await nextTick()

        await execHelperSQL(
          helperTabId,
          saved.id,
          'sqlm_write_test',
          '',
          `UPDATE \`${tbl}\` SET name = 'alice-concurrent-mdb' WHERE id = ${r0[colIdx('id')].text}`,
        )

        await wrapper.find('[data-testid="browse-preview-commit-btn"]').trigger('click')
        await waitUntil(
          () => !wrapper!.find('[data-testid="change-plan-loading"]').exists(),
          'MariaDB concurrency conflict preview finished',
        )
        await wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
        await waitUntil(
          () => wrapper!.find('[data-testid="change-plan-apply-error"]').exists(),
          'MariaDB concurrency conflict apply error rendered',
        )

        expect(wrapper.find('[data-testid="change-plan-apply-error"]').exists()).toBe(true)
        expect(wrapper.find('[data-testid="change-plan-locate-conflict-btn"]').exists()).toBe(true)
        expect(gridEdit.hasChanges(tab.id)).toBe(true)
        expect(gridEdit.getDraft(tab.id)?.conflictRowKey).toBe('row-1')

        // Read back the conflicting row directly from MariaDB to prove rollback preserved the external update
        const conflictReadback = await execHelperSQL(
          helperTabId,
          saved.id,
          'sqlm_write_test',
          '',
          `SELECT name FROM \`${tbl}\` WHERE id = ${r0[colIdx('id')].text}`,
        )
        expect(conflictReadback.statements?.[0]?.rows?.[0]?.[0]?.text).toBe('alice-concurrent-mdb')

        await wrapper.find('[data-testid="change-plan-locate-conflict-btn"]').trigger('click')
        await nextTick()
        expect(wrapper.find('[data-testid="browse-conflict-banner"]').exists()).toBe(true)
        expect(wrapper.find('[data-row-key="row-1"][data-row-conflict="true"]').exists()).toBe(true)

        gridEdit.discardDrafts(tab.id)
        wrapper.unmount()
        wrapper = null

        // 6. MyISAM & Keyless table UI guards on MariaDB (sqlm_demo.legacy_logs & no_pk_notes)
        const myisamTab = await wsStore.openTableBrowse(saved.id, 'sqlm_demo', '', 'legacy_logs')
        expect(myisamTab.error).toBeNull()
        expect(myisamTab.response?.editability?.batchTransactional).toBe(false)
        wrapper = mount(
          {
            components: { TableBrowseView },
            setup: () => ({ tab: myisamTab }),
            template: '<TableBrowseView :tab="tab" />',
          },
          { attachTo: document.body },
        )
        await nextTick()
        await selectExistingRow(wrapper, 'row-1')
        expect(
          (wrapper.find('[data-testid="browse-add-row-btn"]').element as HTMLButtonElement).disabled,
        ).toBe(true)
        expect(
          (wrapper.find('[data-testid="browse-delete-row-btn"]').element as HTMLButtonElement).disabled,
        ).toBe(true)
        expect(wrapper.find('[data-testid="browse-editability-summary"]').text()).toContain('MyISAM')
        wrapper.unmount()
        wrapper = null

        const noPkTab = await wsStore.openTableBrowse(saved.id, 'sqlm_demo', '', 'no_pk_notes')
        expect(noPkTab.error).toBeNull()
        expect(noPkTab.response?.editability?.rowIdentity).toBe('none')
        expect(noPkTab.response?.editability?.batchTransactional).toBe(true)
        wrapper = mount(
          {
            components: { TableBrowseView },
            setup: () => ({ tab: noPkTab }),
            template: '<TableBrowseView :tab="tab" />',
          },
          { attachTo: document.body },
        )
        await nextTick()
        await selectExistingRow(wrapper, 'row-1')
        expect(
          (wrapper.find('[data-testid="browse-add-row-btn"]').element as HTMLButtonElement).disabled,
        ).toBe(false)
        expect(
          (wrapper.find('[data-testid="browse-delete-row-btn"]').element as HTMLButtonElement).disabled,
        ).toBe(true)
        wrapper.unmount()
        wrapper = null

        // 7. Real Wails 3.1.0 Error.cause parsing
        let caught: unknown = null
        try {
          await api.applyGridChanges({ connectionId: saved.id, planId: `plan-missing-mdb-${suffix}` })
        } catch (err) {
          caught = err
        }
        expect(caught).not.toBeNull()
        expect((caught as { code?: string }).code).toBe(ErrorCode.ErrPlanInvalidated)
      } catch (err) {
        testErr = err
        throw err
      } finally {
        let cleanupErr: unknown = null
        wrapper?.unmount()
        if (helperOpened && savedId) {
          try {
            await execHelperSQL(
              helperTabId,
              savedId,
              'sqlm_write_test',
              '',
              `DROP TABLE IF EXISTS \`${tbl}\`, \`${replayTbl}\``,
            )
          } catch (err) {
            cleanupErr = err
          }
          await api.closeTab(helperTabId).catch(() => {})
        }
        if (savedId) {
          await connStore.disconnect(savedId).catch(() => {})
          await connStore.deleteConnection(savedId).catch(() => {})
        }
        if (cleanupErr) {
          const msg = `Failed to drop MariaDB E2E fixture tables (${tbl}, ${replayTbl}): ${cleanupErr instanceof Error ? cleanupErr.message : String(cleanupErr)}`
          if (!testErr) {
            throw new Error(msg)
          }
          console.error(msg)
        }
      }
    },
    30_000,
  )
})
