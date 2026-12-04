import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { nextTick } from 'vue'
import { api } from '@/api/client'
import {
  CellInputMode,
  EngineType,
  ErrorCode,
  ValueKind,
  type CellValue,
  type ColumnMeta,
  type ExecuteSQLResponse,
  type SaveConnectionRequest,
  type TLSConfig,
} from '@/api/types'
import ChangePlanModal from '@/components/ChangePlanModal.vue'
import ExplorerSidebar from '@/components/ExplorerSidebar.vue'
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

describe.runIf(nodeEnv.HESPER_E2E_ORACLE === '1')('Real Frontend -> Wails -> Oracle view definitions', () => {
  let teardown: () => void
  beforeEach(() => {
    if (!E2E_URL) throw new Error('HESPER_E2E_URL is required for the Oracle E2E')
    teardown = setupE2EEnv()
  })
  afterEach(() => teardown?.())

  it('tests and saves a profile, expands service and owner, and copies the view source', async () => {
    const required = (key: string) => {
      if (!nodeEnv[key]) throw new Error(`Oracle fixture requires ${key}`)
      return nodeEnv[key]
    }
    const db = required('ORACLE_SERVICE')
    const owner = required('HESPER_ORACLE_TEST_OWNER')
    const view = required('HESPER_ORACLE_TEST_VIEW')
    const kind = required('HESPER_ORACLE_EXPECT_KIND')
    const name = `oracle-e2e-${uniqueSuffix()}`
    const req: SaveConnectionRequest = {
      name, driver: EngineType.EngineOracle, envColor: 'green', readOnly: false,
      params: {
        host: required('ORACLE_HOST'), port: Number(required('ORACLE_PORT')),
        username: required('ORACLE_USER'), defaultDatabase: db, tls: { mode: 'disable' },
      },
      password: required('ORACLE_PASSWORD'), updatePassword: true,
    }
    const tested = await api.testConnection(req)
    expect(tested.error?.code).toBeUndefined()
    expect(tested.success).toBe(true)
    expect(tested.capabilities.viewDefinitionsOnly).toBe(true)
    const conns = useConnectionsStore()
    const schema = useSchemaStore()
    const saved = await conns.saveConnection(req)
    let wrapper: ReturnType<typeof mount> | undefined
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
      await waitUntil(() => Boolean(schema.objectsMap[key]?.loaded), 'visible Oracle views', 400)
      const row = tree.findAll('[title]').find((el) => el.attributes('title') === `${view} - 双击查看视图声明`)
      expect(row).toBeDefined()
      await row!.trigger('dblclick')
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
      expect(useWorkspaceStore().tabs).toHaveLength(0)
      await expect(api.openTabSession(`tab-${name}`, saved.id, db, owner)).rejects.toMatchObject({ code: ErrorCode.ErrUnsupported })
    } finally {
      wrapper?.unmount()
      try {
        await api.disconnect(saved.id)
      } finally {
        await api.deleteConnection(saved.id)
      }
    }
  }, 30_000)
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
