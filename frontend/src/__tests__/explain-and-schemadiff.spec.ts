import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick, reactive } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { api } from '@/api/client'
import {
  EngineType,
  ErrorCode,
  SCHEMA_DIFF_CHANGE,
  SCHEMA_DIFF_STATUS,
  SessionState,
  ValueKind,
  type ExplainResult,
  type SchemaDiffResult,
} from '@/api/types'
import App from '@/App.vue'
import CommandPalette from '@/components/CommandPalette.vue'
import DatabaseOverviewView from '@/components/DatabaseOverviewView.vue'
import ExplainPlanTree from '@/components/ExplainPlanTree.vue'
import ExplorerSidebar from '@/components/ExplorerSidebar.vue'
import QueryTabView from '@/components/QueryTabView.vue'
import SchemaDiffView from '@/components/SchemaDiffView.vue'
import { useConnectionsStore } from '@/stores/connections'
import { useSchemaStore } from '@/stores/schema'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore, type OverviewTab, type SchemaDiffTab } from '@/stores/workspace'
import * as clipboard from '@/utils/clipboard'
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

function makeOracleConn(id = 'ora-1', readOnly = true) {
  return makeConn({
    id,
    name: 'prod-oracle',
    driver: EngineType.EngineOracle,
    envColor: 'amber',
    readOnly,
    params: {
      host: '127.0.0.1',
      port: 1521,
      username: 'HESPER_OWNER',
      defaultDatabase: 'FREEPDB1',
      tls: { mode: 'disable' },
    },
  })
}

function makeOracleConnectResult(connectionId = 'ora-1') {
  return makeConnectResult({
    connectionId,
    detectedType: EngineType.EngineOracle,
    serverVersion: '23.26.4.0.0',
    currentDb: 'FREEPDB1',
    currentSchema: 'HESPER_OWNER',
    capabilities: {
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
      supportsTriggers: true,
      supportsSequences: true,
      supportsSavepoint: true,
      supportsExplain: false,
      ddlTransactional: false,
      supportsSingleStmtAlterAll: false,
    },
  })
}

function makeExplainResult(overrides: Partial<ExplainResult> = {}): ExplainResult {
  return {
    engine: EngineType.EnginePostgres,
    sql: 'SELECT u.id, o.total FROM users u JOIN orders o ON o.user_id = u.id WHERE o.status = \'paid\'',
    summary: 'Hash Join (cost 1.20..248.50, rows 420)',
    durationMs: 14,
    warnings: ['全表扫描: orders', 'Using filesort', 'Using temporary', 'TEMP B-TREE'],
    rawPlan: `[
  {
    "Plan": {
      "Node Type": "Hash Join",
      "Total Cost": 248.5,
      "Plan Rows": 420,
      "ExactBigInt": 9007199254740993
    }
  }
]`,
    root: {
      id: 'n1',
      nodeType: 'Hash Join',
      joinCondition: '(o.user_id = u.id)',
      startupCost: 1.2,
      totalCost: 248.5,
      planRows: 420,
      planWidth: 48,
      warnings: ['Using temporary'],
      extra: ['Hash Cond: (o.user_id = u.id)'],
      children: [
        {
          id: 'n2',
          nodeType: 'Index Scan',
          relation: 'users',
          alias: 'u',
          indexName: 'idx_users_pk',
          accessType: 'ref',
          startupCost: 0.15,
          totalCost: 24.3,
          planRows: 120,
          planWidth: 24,
          filter: '(u.active = true)',
        },
        {
          id: 'n3',
          nodeType: 'Seq Scan',
          relation: 'orders',
          alias: 'o',
          accessType: 'ALL',
          startupCost: 0,
          totalCost: 198.4,
          planRows: 8500,
          planWidth: 24,
          filter: "(o.status = 'paid')",
          warnings: ['全表扫描', 'Using filesort', 'TEMP B-TREE'],
        },
      ],
    },
    ...overrides,
  }
}

function makeSchemaDiffResult(overrides: Partial<SchemaDiffResult> = {}): SchemaDiffResult {
  return {
    sourceEngine: EngineType.EnginePostgres,
    targetEngine: EngineType.EnginePostgres,
    sourceLabel: 'src-pg / app_src.public',
    targetLabel: 'tgt-pg / app_tgt.public',
    sourceDatabase: 'app_src',
    sourceSchema: 'public',
    targetDatabase: 'app_tgt',
    targetSchema: 'public',
    sameEngine: true,
    durationMs: 38,
    summary: {
      totalTables: 5,
      onlyInSource: 1,
      onlyInTarget: 1,
      modified: 1,
      identical: 1,
      unsupported: 1,
    },
    tables: [
      {
        tableName: 'orders',
        status: SCHEMA_DIFF_STATUS.Modified,
        requiresRebuild: true,
        syncWarnings: ['修改列类型可能导致隐式转换，请先在测试环境核验'],
        columnDiffs: [
          {
            name: 'total_amount',
            kind: SCHEMA_DIFF_CHANGE.Modified,
            source: {
              name: 'total_amount',
              dataType: 'NUMERIC(14,2)',
              nullable: false,
              defaultExpr: '0',
              primaryKey: false,
              autoIncrement: false,
              isGenerated: false,
              generatedStored: false,
              comment: '订单金额',
            },
            target: {
              name: 'total_amount',
              dataType: 'NUMERIC(10,2)',
              nullable: true,
              defaultExpr: null,
              primaryKey: false,
              autoIncrement: false,
              isGenerated: false,
              generatedStored: false,
            },
            changes: [
              { field: 'DataType', sourceValue: 'NUMERIC(14,2)', targetValue: 'NUMERIC(10,2)' },
              { field: 'Nullable', sourceValue: 'false', targetValue: 'true' },
            ],
          },
          {
            name: 'coupon_code',
            kind: SCHEMA_DIFF_CHANGE.Added,
            source: {
              name: 'coupon_code',
              dataType: 'VARCHAR(32)',
              nullable: true,
              primaryKey: false,
              autoIncrement: false,
              isGenerated: false,
              generatedStored: false,
            },
          },
        ],
        indexDiffs: [
          {
            name: 'idx_orders_user_status',
            kind: SCHEMA_DIFF_CHANGE.Added,
            source: {
              name: 'idx_orders_user_status',
              unique: false,
              method: 'btree',
              columns: ['user_id', 'status'],
              isPrimary: false,
              isExpression: false,
              whereClause: "status <> 'archived'",
            },
          },
        ],
        fkDiffs: [
          {
            name: 'fk_orders_user',
            kind: SCHEMA_DIFF_CHANGE.Modified,
            source: {
              name: 'fk_orders_user',
              columns: ['user_id'],
              refSchema: 'public',
              refTable: 'users',
              refColumns: ['id'],
              onUpdate: 'NO ACTION',
              onDelete: 'CASCADE',
            },
            target: {
              name: 'fk_orders_user',
              columns: ['user_id'],
              refSchema: 'public',
              refTable: 'users',
              refColumns: ['id'],
              onUpdate: 'NO ACTION',
              onDelete: 'RESTRICT',
            },
            changes: [{ field: 'OnDelete', sourceValue: 'CASCADE', targetValue: 'RESTRICT' }],
          },
        ],
        checkDiffs: [
          {
            name: 'chk_orders_total',
            kind: SCHEMA_DIFF_CHANGE.Added,
            source: {
              name: 'chk_orders_total',
              expression: 'total_amount >= 0',
            },
          },
        ],
        optionDiffs: [
          {
            option: 'Comment',
            sourceValue: '订单主表 v2',
            targetValue: '订单主表 v1',
          },
        ],
        syncSql: 'ALTER TABLE "public"."orders" ADD COLUMN "coupon_code" VARCHAR(32);',
      },
      {
        tableName: 'invoices',
        status: SCHEMA_DIFF_STATUS.OnlyInSource,
        syncSql: 'CREATE TABLE "public"."invoices" ("id" BIGINT PRIMARY KEY);',
      },
      {
        tableName: 'legacy_logs',
        status: SCHEMA_DIFF_STATUS.OnlyInTarget,
        syncSql: '-- DROP TABLE "public"."legacy_logs";',
      },
      {
        tableName: 'users',
        status: SCHEMA_DIFF_STATUS.Identical,
      },
      {
        tableName: 'events_part',
        status: SCHEMA_DIFF_STATUS.Unsupported,
        unsupportedReasons: ['PostgreSQL 分区父表暂不支持自动结构同步'],
      },
    ],
    syncSql: [
      'CREATE TABLE "public"."invoices" ("id" BIGINT PRIMARY KEY);',
      'ALTER TABLE "public"."orders" ADD COLUMN "coupon_code" VARCHAR(32);',
      '-- DROP TABLE "public"."legacy_logs";',
    ].join('\n'),
    ...overrides,
  }
}

describe('Phase 5 EXPLAIN Tree Analyzer & 5-Engine Schema Diff UI', () => {
  let restoreViewport: () => void

  beforeEach(() => {
    setActivePinia(createPinia())
    restoreViewport = mockVirtualViewport(1280, 800)
  })

  afterEach(() => {
    restoreViewport()
    vi.restoreAllMocks()
  })

  describe('ExplainPlanTree.vue', () => {
    it('renders hierarchical plan nodes, metrics, badges, amber warnings, collapse/expand all, and raw plan toggle/copy', async () => {
      const copySpy = vi.spyOn(clipboard, 'copyToClipboard').mockResolvedValue(true)
      const uiStore = useUiStore()
      const res = makeExplainResult()

      const wrapper = mount(ExplainPlanTree, {
        props: { result: res },
      })

      // Tree nodes, relation/alias, indexName, accessType, cost, rows, join/filter conditions
      expect(wrapper.get('[data-testid="explain-node-n1"]').text()).toContain('Hash Join')
      expect(wrapper.get('[data-testid="explain-node-n1"]').text()).toContain('Join:')
      expect(wrapper.get('[data-testid="explain-node-n1"]').text()).toContain('o.user_id = u.id')
      expect(wrapper.get('[data-testid="explain-node-n1"]').text()).toContain('cost 1.20..248.50')
      expect(wrapper.get('[data-testid="explain-node-n1"]').text()).toContain('rows 420')

      const n2Text = wrapper.get('[data-testid="explain-node-n2"]').text()
      expect(n2Text).toContain('Index Scan')
      expect(n2Text).toContain('users AS u')
      expect(n2Text).toContain('idx_users_pk')
      expect(n2Text).toContain('ref')
      expect(n2Text).toContain('Filter:')

      const n3Text = wrapper.get('[data-testid="explain-node-n3"]').text()
      expect(n3Text).toContain('Seq Scan')
      expect(n3Text).toContain('orders AS o')
      expect(n3Text).toContain('ALL')
      expect(n3Text).toContain('全表扫描')
      expect(n3Text).toContain('Using filesort')
      expect(n3Text).toContain('TEMP B-TREE')

      // Aggregated amber warning pills
      const summaryPills = wrapper.findAll('[data-testid="explain-summary-warning-pill"]')
      expect(summaryPills.map((p) => p.text())).toEqual([
        '全表扫描: orders',
        'Using filesort',
        'Using temporary',
        'TEMP B-TREE',
      ])
      expect(wrapper.findAll('[data-testid="explain-node-warning-pill"]').length).toBe(4)

      // Collapse root via toggle button
      const toggleBtn = wrapper.get('[data-testid="explain-toggle-n1"]')
      expect(toggleBtn.attributes('aria-expanded')).toBe('true')
      await toggleBtn.trigger('click')
      expect(toggleBtn.attributes('aria-expanded')).toBe('false')
      expect(wrapper.find('[data-testid="explain-node-n2"]').exists()).toBe(false)
      expect(wrapper.find('[data-testid="explain-node-n3"]').exists()).toBe(false)
      expect(wrapper.get('[data-testid="explain-node-n1"]').text()).toContain('+2 子节点')

      // Expand all restores children
      await wrapper.get('[data-testid="explain-expand-all-btn"]').trigger('click')
      expect(wrapper.find('[data-testid="explain-node-n2"]').exists()).toBe(true)
      expect(wrapper.find('[data-testid="explain-node-n3"]').exists()).toBe(true)

      // Collapse all collapses back to root
      await wrapper.get('[data-testid="explain-collapse-all-btn"]').trigger('click')
      expect(wrapper.find('[data-testid="explain-node-n2"]').exists()).toBe(false)

      // Switch to raw plan view & verify verbatim rawPlan (preserving >2^53 integer precision)
      await wrapper.get('[data-testid="explain-view-raw"]').trigger('click')
      expect(wrapper.find('[data-testid="explain-tree-view"]').exists()).toBe(false)
      const rawText = wrapper.get('[data-testid="explain-raw-plan"]').text()
      expect(rawText).toBe(res.rawPlan)
      expect(rawText).toContain('9007199254740993')

      // Copy raw plan verbatim
      await wrapper.get('[data-testid="explain-copy-raw-btn"]').trigger('click')
      await flushPromises()
      expect(copySpy).toHaveBeenCalledTimes(1)
      expect(copySpy.mock.calls[0][0]).toBe(res.rawPlan)
      expect(copySpy.mock.calls[0][0]).toContain('9007199254740993')
      expect(uiStore.toasts.some((t) => t.message.includes('已复制原始执行计划'))).toBe(true)

      // Switch back to tree view
      await wrapper.get('[data-testid="explain-view-tree"]').trigger('click')
      expect(wrapper.find('[data-testid="explain-tree-view"]').exists()).toBe(true)
    })

    it('renders deep plan trees (>64 levels) iteratively without truncating nodes', () => {
      // Build a 72-level deep chain (depth 0..71)
      let current = { id: 'deep-71', nodeType: 'Seq Scan', relation: 'leaf_tbl' }
      for (let d = 70; d >= 0; d--) {
        current = { id: `deep-${d}`, nodeType: `NestLoop-${d}`, relation: '', children: [current] } as typeof current & {
          children: typeof current[]
        }
      }
      const deepRes = makeExplainResult({
        root: current,
        warnings: [],
      })

      const wrapper = mount(ExplainPlanTree, { props: { result: deepRes } })
      expect(wrapper.text()).toContain('72 个节点')
      expect(wrapper.find('[data-testid="explain-node-deep-0"]').exists()).toBe(true)
      expect(wrapper.find('[data-testid="explain-node-deep-71"]').exists()).toBe(true)

      // Cyclic node references terminate cleanly via O(N) enter/exit activePath guard
      const cycRoot: { id: string; nodeType: string; children?: Array<{ id: string; nodeType: string; children?: unknown[] }> } = {
        id: 'cyc-root',
        nodeType: 'Nested Loop',
      }
      const cycChild = { id: 'cyc-child', nodeType: 'Seq Scan', children: [cycRoot] }
      cycRoot.children = [cycChild]
      const cycWrapper = mount(ExplainPlanTree, {
        props: { result: makeExplainResult({ root: cycRoot as unknown as ExplainResult['root'], warnings: [] }) },
      })
      expect(cycWrapper.text()).toContain('2 个节点')
      expect(cycWrapper.find('[data-testid="explain-node-cyc-root"]').exists()).toBe(true)
      expect(cycWrapper.find('[data-testid="explain-node-cyc-child"]').exists()).toBe(true)
    })
  })

  describe('QueryTabView.vue EXPLAIN Integration & Oracle Guard', () => {
    it('invokes api.explainSQL on supported engines, renders ExplainPlanTree, and preserves statement tabs', async () => {
      const connStore = useConnectionsStore()
      const wsStore = useWorkspaceStore()

      const pgConn = makeConn({ id: 'pg-1', name: 'pg-dev', driver: EngineType.EnginePostgres })
      connStore.connections = [pgConn]
      connStore.activeMap['pg-1'] = makeConnectResult({ connectionId: 'pg-1' })

      const tab = reactive(makeQueryTab({
        id: 'q-pg',
        connectionId: 'pg-1',
        database: 'app_db',
        schema: 'public',
        schemaExplicit: true,
        sql: 'SELECT * FROM users;',
        statements: [
          {
            index: 0,
            sql: 'SELECT * FROM users;',
            startLine: 1,
            isResultSet: true,
            columns: [{ name: 'id', databaseType: 'bigint', kind: ValueKind.KindBigInt, nullable: false }],
            rows: [[{ kind: ValueKind.KindBigInt, text: '1' }]],
            affectedRows: 0,
            durationMs: 5,
            page: 1,
            pageSize: 50,
            totalBuffered: 1,
            hasMorePages: false,
            truncatedByLimit: false,
          },
        ],
        activeResultIdx: 0,
      }))
      wsStore.tabs.push(tab)
      wsStore.activeTabId = tab.id

      const explainSpy = vi.spyOn(api, 'explainSQL').mockResolvedValue(makeExplainResult())

      const wrapper = mount(QueryTabView, {
        props: { tab, active: true },
        global: {
          stubs: {
            SqlEditor: {
              template: '<div data-testid="sql-editor-stub" />',
              methods: {
                getExecutionContext: () => ({ runMode: 'current', cursorOffset: 7 }),
              },
            },
            DataGrid: true,
            PaginationBar: true,
          },
        },
      })

      const explainBtn = wrapper.get('[data-testid="query-explain-btn"]')
      expect((explainBtn.element as HTMLButtonElement).disabled).toBe(false)

      await explainBtn.trigger('click')
      await flushPromises()

      expect(explainSpy).toHaveBeenCalledWith({
        connectionId: 'pg-1',
        tabId: 'q-pg',
        database: 'app_db',
        schema: 'public',
        sql: 'SELECT * FROM users;',
        cursorOffset: 7,
        runMode: 'current',
      })
      expect(tab.activeResultIdx).toBe(-2)
      expect(wrapper.find('[data-testid="explain-plan-tree"]').exists()).toBe(true)
      expect(wrapper.find('[data-testid="query-result-tab-explain"]').exists()).toBe(true)

      // Switch back to statement result tab and then back to explain tab
      wsStore.setQueryActiveResult(tab.id, 0)
      await nextTick()
      expect(wrapper.find('[data-testid="explain-plan-tree"]').exists()).toBe(false)

      await wrapper.get('[data-testid="query-result-tab-explain"]').trigger('click')
      expect(wrapper.find('[data-testid="explain-plan-tree"]').exists()).toBe(true)
    })

    it('sends empty schema on default-scope PG tabs to preserve inherited search_path, explicit schema after switch, and clears/discards stale explain on DB/schema switch', async () => {
      const connStore = useConnectionsStore()
      const wsStore = useWorkspaceStore()

      const pgConn = makeConn({ id: 'pg-1', name: 'pg-dev', driver: EngineType.EnginePostgres })
      connStore.connections = [pgConn]
      connStore.activeMap['pg-1'] = makeConnectResult({ connectionId: 'pg-1' })

      // 1. Default-scope PG tab (schemaExplicit = false) sends schema: ''
      const tab = reactive(makeQueryTab({
        id: 'q-pg-default',
        connectionId: 'pg-1',
        database: 'app_db',
        schema: 'public',
        schemaExplicit: false,
        schemaKnown: true,
        sql: 'SELECT * FROM events;',
      }))
      wsStore.tabs.push(tab)
      wsStore.activeTabId = tab.id

      const explainSpy = vi.spyOn(api, 'explainSQL').mockResolvedValue(makeExplainResult())
      await wsStore.explainQuery(tab.id, { runMode: 'current', cursorOffset: 0 })
      expect(explainSpy).toHaveBeenLastCalledWith(
        expect.objectContaining({ database: 'app_db', schema: '' }),
      )
      expect(tab.explainResult).not.toBeNull()

      // 2. Switching schema sets schemaExplicit=true, clears previous explainResult, and subsequent explain sends explicit schema
      vi.spyOn(api, 'switchTabSchema').mockResolvedValue({
        tabId: tab.id,
        connectionId: 'pg-1',
        currentDb: 'app_db',
        currentDbKnown: true,
        currentSchema: 'analytics',
        currentSchemaKnown: true,
        contextVersion: 2,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 1,
        serverConnId: '100',
        readOnly: false,
      })
      vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue({ database: 'app_db', tables: {} })

      await wsStore.switchQuerySchema(tab.id, 'analytics')
      expect(tab.schemaExplicit).toBe(true)
      expect(tab.explainResult).toBeNull()

      await wsStore.explainQuery(tab.id, { runMode: 'current', cursorOffset: 0 })
      expect(explainSpy).toHaveBeenLastCalledWith(
        expect.objectContaining({ database: 'app_db', schema: 'analytics' }),
      )

      // 3. In-flight explain discarded & schemaExplicit reset when switching database
      let resolveInflight!: (val: ExplainResult) => void
      explainSpy.mockImplementationOnce(
        () => new Promise<ExplainResult>((resolve) => {
          resolveInflight = resolve
        }),
      )
      vi.spyOn(api, 'switchTabDatabase').mockResolvedValue({
        tabId: tab.id,
        connectionId: 'pg-1',
        currentDb: 'other_db',
        currentDbKnown: true,
        currentSchema: 'public',
        currentSchemaKnown: true,
        contextVersion: 3,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 2,
        serverConnId: '101',
        readOnly: false,
      })
      vi.spyOn(api, 'listSchemas').mockResolvedValue(['public'])
      vi.spyOn(api, 'listSchemaInfos').mockResolvedValue(makeSchemaInfos(['public']))

      const pendingExplain = wsStore.explainQuery(tab.id, { runMode: 'current', cursorOffset: 0 })
      await wsStore.switchQueryDatabase(tab.id, 'other_db')
      expect(tab.schemaExplicit).toBe(false)
      expect(tab.explainResult).toBeNull()

      resolveInflight(makeExplainResult({ summary: 'stale-plan' }))
      await pendingExplain
      // Stale response from app_db must NOT overwrite state after switching to other_db
      expect(tab.explainResult).toBeNull()
      expect(tab.explainLoading).toBe(false)

      // 4. Mid-flight connection epoch change discards stale result AND still clears explainLoading so retry succeeds
      let resolveEpochInflight!: (val: ExplainResult) => void
      explainSpy.mockImplementationOnce(
        () => new Promise<ExplainResult>((resolve) => {
          resolveEpochInflight = resolve
        }),
      )
      vi.spyOn(api, 'saveConnection').mockResolvedValue({ ...pgConn, updatedAt: Date.now() })
      vi.spyOn(api, 'listConnections').mockResolvedValue([pgConn])

      const pendingEpochExplain = wsStore.explainQuery(tab.id, { runMode: 'current', cursorOffset: 0 })
      expect(tab.explainLoading).toBe(true)
      expect(explainSpy).toHaveBeenLastCalledWith(
        expect.objectContaining({ tabId: tab.id, database: 'other_db', schema: '' }),
      )

      // Edit connection mid-flight -> bumps connection epoch
      await connStore.saveConnection({
        id: pgConn.id,
        name: pgConn.name,
        driver: pgConn.driver,
        envColor: pgConn.envColor,
        readOnly: pgConn.readOnly,
        updatePassword: false,
        params: { ...pgConn.params, host: '10.0.0.55' },
      })

      resolveEpochInflight(makeExplainResult({ summary: 'stale-old-epoch' }))
      await pendingEpochExplain
      // Stale result discarded, yet explainLoading MUST be cleared so subsequent retry is unblocked
      expect(tab.explainResult).toBeNull()
      expect(tab.explainLoading).toBe(false)

      explainSpy.mockResolvedValueOnce(makeExplainResult({ summary: 'fresh-retry-plan' }))
      await wsStore.explainQuery(tab.id, { runMode: 'current', cursorOffset: 0 })
      expect(tab.explainResult?.summary).toBe('fresh-retry-plan')
      expect(tab.explainLoading).toBe(false)
    })

    it('renders structured error cleanly when api.explainSQL rejects non-SELECT SQL', async () => {
      const connStore = useConnectionsStore()
      const wsStore = useWorkspaceStore()

      const pgConn = makeConn({ id: 'pg-1', name: 'pg-dev' })
      connStore.connections = [pgConn]
      connStore.activeMap['pg-1'] = makeConnectResult({ connectionId: 'pg-1' })

      const tab = reactive(makeQueryTab({
        id: 'q-err',
        connectionId: 'pg-1',
        sql: 'DELETE FROM users;',
      }))
      wsStore.tabs.push(tab)
      wsStore.activeTabId = tab.id

      vi.spyOn(api, 'explainSQL').mockRejectedValue({
        code: ErrorCode.ErrUnsupported,
        message: '仅支持对单条只读 SELECT 查询执行 EXPLAIN',
        retrySafe: false,
      })

      const wrapper = mount(QueryTabView, {
        props: { tab, active: true },
        global: { stubs: { SqlEditor: true, DataGrid: true, PaginationBar: true } },
      })

      await wrapper.get('[data-testid="query-explain-btn"]').trigger('click')
      await flushPromises()

      const errBox = wrapper.get('[data-testid="query-explain-error"]')
      expect(errBox.text()).toContain(ErrorCode.ErrUnsupported)
      expect(errBox.text()).toContain('仅支持对单条只读 SELECT 查询执行 EXPLAIN')
    })

    it('disables EXPLAIN button on Oracle (supportsExplain=false) with PLAN_TABLE tooltip and blocks store dispatch', async () => {
      const connStore = useConnectionsStore()
      const wsStore = useWorkspaceStore()

      const oraConn = makeOracleConn('ora-1', true)
      connStore.connections = [oraConn]
      connStore.activeMap['ora-1'] = makeOracleConnectResult('ora-1')

      const tab = reactive(makeQueryTab({
        id: 'q-ora',
        connectionId: 'ora-1',
        database: 'FREEPDB1',
        schema: 'HESPER_OWNER',
        sql: 'SELECT 1 FROM DUAL',
      }))
      wsStore.tabs.push(tab)
      wsStore.activeTabId = tab.id

      const explainSpy = vi.spyOn(api, 'explainSQL')

      const wrapper = mount(QueryTabView, {
        props: { tab, active: true },
        global: { stubs: { SqlEditor: true, DataGrid: true, PaginationBar: true } },
      })

      const explainBtn = wrapper.get('[data-testid="query-explain-btn"]')
      expect((explainBtn.element as HTMLButtonElement).disabled).toBe(true)
      expect(explainBtn.attributes('title')).toBe('Oracle EXPLAIN PLAN 可能写入 PLAN_TABLE，受限查询模式已禁用')

      // Even direct store invocation respects supportsExplain === false without touching api.explainSQL
      const res = await wsStore.explainQuery(tab.id, { runMode: 'current', cursorOffset: 0 })
      expect(res).toBeNull()
      expect(explainSpy).not.toHaveBeenCalled()
      expect(tab.explainError?.code).toBe(ErrorCode.ErrUnsupported)
      expect(tab.explainError?.message).toContain('PLAN_TABLE')

      // Even when Oracle connection is offline (activeMap missing), store guard still blocks EXPLAIN
      delete connStore.activeMap['ora-1']
      tab.explainError = null
      const offlineRes = await wsStore.explainQuery(tab.id, { runMode: 'current', cursorOffset: 0 })
      expect(offlineRes).toBeNull()
      expect(explainSpy).not.toHaveBeenCalled()
      const updatedTab = wsStore.tabs.find((t) => t.id === tab.id)
      expect(updatedTab && updatedTab.kind === 'query' ? updatedTab.explainError?.code : '').toBe(ErrorCode.ErrUnsupported)
      expect(updatedTab && updatedTab.kind === 'query' ? updatedTab.explainError?.message : '').toContain('PLAN_TABLE')
    })
  })

  describe('SchemaDiffView.vue', () => {
    it('filters all 5 statuses, renders column/index/FK/check/option diffs, copies Sync SQL, and opens Sync SQL in QueryTab', async () => {
      const connStore = useConnectionsStore()
      const schemaStore = useSchemaStore()
      const wsStore = useWorkspaceStore()
      const uiStore = useUiStore()

      const pgSrc = makeConn({ id: 'pg-src', name: 'src-pg', driver: EngineType.EnginePostgres })
      const pgTgt = makeConn({ id: 'pg-tgt', name: 'tgt-pg', driver: EngineType.EnginePostgres })
      connStore.connections = [pgSrc, pgTgt]
      connStore.activeMap['pg-src'] = makeConnectResult({ connectionId: 'pg-src', currentDb: 'app_src' })
      connStore.activeMap['pg-tgt'] = makeConnectResult({ connectionId: 'pg-tgt', currentDb: 'app_tgt' })
      schemaStore.databasesMap['pg-src'] = [{ name: 'app_src', isSystem: false }]
      schemaStore.databasesMap['pg-tgt'] = [{ name: 'app_tgt', isSystem: false }]
      schemaStore.schemasMap[schemaStore.dbKey('pg-src', 'app_src')] = ['public']
      schemaStore.schemasMap[schemaStore.dbKey('pg-tgt', 'app_tgt')] = ['public']

      const diffResult = makeSchemaDiffResult()
      const compareSpy = vi.spyOn(api, 'compareSchemas').mockResolvedValue(diffResult)
      const copySpy = vi.spyOn(clipboard, 'copyToClipboard').mockResolvedValue(true)
      const openSessionSpy = vi.spyOn(api, 'openTabSession').mockResolvedValue({
        tabId: 'q-new',
        connectionId: 'pg-tgt',
        currentDb: 'app_tgt',
        currentDbKnown: true,
        currentSchema: 'public',
        currentSchemaKnown: true,
        contextVersion: 1,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 1,
        serverConnId: '201',
        readOnly: false,
      })
      vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue({ database: 'app_tgt', tables: {} })

      const tab: SchemaDiffTab = wsStore.openSchemaDiff({
        sourceConnectionId: 'pg-src',
        sourceDatabase: 'app_src',
        sourceSchema: 'public',
        targetConnectionId: 'pg-tgt',
        targetDatabase: 'app_tgt',
        targetSchema: 'public',
      })

      const wrapper = mount(SchemaDiffView, {
        props: { tab, active: true },
      })
      await flushPromises()

      await wrapper.get('[data-testid="schemadiff-run-btn"]').trigger('click')
      await flushPromises()

      expect(compareSpy).toHaveBeenCalledWith({
        sourceConnectionId: 'pg-src',
        sourceDatabase: 'app_src',
        sourceSchema: 'public',
        targetConnectionId: 'pg-tgt',
        targetDatabase: 'app_tgt',
        targetSchema: 'public',
      })

      // Verify all 5 status counts
      expect(wrapper.get('[data-testid="schemadiff-stat-all"]').text()).toContain('5')
      expect(wrapper.get('[data-testid="schemadiff-stat-only_in_source"]').text()).toContain('1')
      expect(wrapper.get('[data-testid="schemadiff-stat-only_in_target"]').text()).toContain('1')
      expect(wrapper.get('[data-testid="schemadiff-stat-modified"]').text()).toContain('1')
      expect(wrapper.get('[data-testid="schemadiff-stat-identical"]').text()).toContain('1')
      expect(wrapper.get('[data-testid="schemadiff-stat-unsupported"]').text()).toContain('1')

      // Modified table "orders" auto-selected with column, index, FK, check, option diffs & rebuild badge
      const detail = wrapper.get('[data-testid="schemadiff-detail-pane"]').text()
      expect(detail).toContain('orders')
      expect(detail).toContain('SQLite 需 12 步安全表重建')
      expect(detail).toContain('total_amount')
      expect(detail).toContain('NUMERIC(14,2)')
      expect(detail).toContain('NUMERIC(10,2)')
      expect(detail).toContain('coupon_code')
      expect(detail).toContain('idx_orders_user_status')
      expect(detail).toContain('fk_orders_user')
      expect(detail).toContain('ON DELETE CASCADE')
      expect(detail).toContain('chk_orders_total')
      expect(detail).toContain('total_amount >= 0')
      expect(detail).toContain('订单主表 v2')

      // Test all 5 status filter chips
      await wrapper.get('[data-testid="schemadiff-filter-only_in_source"]').trigger('click')
      expect(wrapper.find('[data-testid="schemadiff-table-item-invoices"]').exists()).toBe(true)
      expect(wrapper.find('[data-testid="schemadiff-table-item-orders"]').exists()).toBe(false)

      await wrapper.get('[data-testid="schemadiff-filter-only_in_target"]').trigger('click')
      expect(wrapper.find('[data-testid="schemadiff-table-item-legacy_logs"]').exists()).toBe(true)
      expect(wrapper.find('[data-testid="schemadiff-table-item-invoices"]').exists()).toBe(false)

      await wrapper.get('[data-testid="schemadiff-filter-identical"]').trigger('click')
      expect(wrapper.find('[data-testid="schemadiff-table-item-users"]').exists()).toBe(true)
      expect(wrapper.get('[data-testid="schemadiff-detail-pane"]').text()).toContain('完全一致')

      await wrapper.get('[data-testid="schemadiff-filter-unsupported"]').trigger('click')
      expect(wrapper.find('[data-testid="schemadiff-table-item-events_part"]').exists()).toBe(true)
      expect(wrapper.get('[data-testid="schemadiff-unsupported-reasons"]').text()).toContain('分区父表')

      await wrapper.get('[data-testid="schemadiff-filter-all"]').trigger('click')
      expect(wrapper.find('[data-testid="schemadiff-table-item-orders"]').exists()).toBe(true)

      // Full Sync DDL panel copy & open-in-query-tab
      expect(wrapper.get('[data-testid="schemadiff-sync-sql-code"]').text()).toContain('CREATE TABLE "public"."invoices"')
      await wrapper.get('[data-testid="schemadiff-copy-sync-sql"]').trigger('click')
      await flushPromises()
      expect(copySpy).toHaveBeenCalledWith(diffResult.syncSql)
      expect(uiStore.toasts.some((t) => t.message.includes('已复制同步 DDL'))).toBe(true)

      const openQueryBtn = wrapper.get('[data-testid="schemadiff-open-in-query"]')
      expect((openQueryBtn.element as HTMLButtonElement).disabled).toBe(false)
      await openQueryBtn.trigger('click')
      await flushPromises()

      expect(openSessionSpy).toHaveBeenCalled()
      const openedQuery = wsStore.tabs.find((t) => t.kind === 'query')
      expect(openedQuery).toBeDefined()
      if (openedQuery && openedQuery.kind === 'query') {
        expect(openedQuery.connectionId).toBe('pg-tgt')
        expect(openedQuery.sql).toBe(diffResult.syncSql)
      }
    })

    it('shows cross-engine warning and disables Sync DDL actions when source and target engines differ', async () => {
      const connStore = useConnectionsStore()
      const schemaStore = useSchemaStore()
      const wsStore = useWorkspaceStore()

      const pgConn = makeConn({ id: 'pg-1', name: 'pg-src', driver: EngineType.EnginePostgres })
      const sqliteConn = makeSqliteConn('sq-1')
      connStore.connections = [pgConn, sqliteConn]
      connStore.activeMap['pg-1'] = makeConnectResult({ connectionId: 'pg-1' })
      connStore.activeMap['sq-1'] = makeSqliteConnectResult('sq-1')
      schemaStore.databasesMap['pg-1'] = [{ name: 'app_db', isSystem: false }]
      schemaStore.schemasMap[schemaStore.dbKey('pg-1', 'app_db')] = ['public']

      vi.spyOn(api, 'compareSchemas').mockResolvedValue(
        makeSchemaDiffResult({
          sourceEngine: EngineType.EnginePostgres,
          targetEngine: EngineType.EngineSQLite,
          sameEngine: false,
          syncSql: '',
          warnings: ['跨引擎对比不生成自动同步 DDL'],
        }),
      )

      const tab = wsStore.openSchemaDiff({
        sourceConnectionId: 'pg-1',
        sourceDatabase: 'app_db',
        sourceSchema: 'public',
        targetConnectionId: 'sq-1',
        targetDatabase: 'main',
      })

      const wrapper = mount(SchemaDiffView, { props: { tab, active: true } })
      await flushPromises()

      await wrapper.get('[data-testid="schemadiff-run-btn"]').trigger('click')
      await flushPromises()

      expect(wrapper.get('[data-testid="schemadiff-cross-engine-banner"]').text()).toContain('跨引擎对比')
      expect(wrapper.get('[data-testid="schemadiff-sync-sql-cross-engine-msg"]').text()).toContain('仅支持同方言目标')
      expect((wrapper.get('[data-testid="schemadiff-copy-sync-sql"]').element as HTMLButtonElement).disabled).toBe(true)
      expect((wrapper.get('[data-testid="schemadiff-open-in-query"]').element as HTMLButtonElement).disabled).toBe(true)

      // Cross-engine OnlyInSource / OnlyInTarget banners must NOT claim sync CREATE/DROP SQL was generated
      await wrapper.get('[data-testid="schemadiff-filter-only_in_source"]').trigger('click')
      expect(wrapper.get('[data-testid="schemadiff-detail-pane"]').text()).toContain('未自动生成同步')
      await wrapper.get('[data-testid="schemadiff-filter-only_in_target"]').trigger('click')
      expect(wrapper.get('[data-testid="schemadiff-detail-pane"]').text()).toContain('未生成同步删除语句')

      // Distinct aria-labels on source/target selectors
      expect(wrapper.get('[data-testid="schemadiff-source-conn"]').attributes('aria-label')).toBe('源端连接')
      expect(wrapper.get('[data-testid="schemadiff-target-conn"]').attributes('aria-label')).toBe('目标端连接')
    })

    it('keeps Oracle Sync DDL preview copyable while disabling open-in-query with restricted read-only notice', async () => {
      const connStore = useConnectionsStore()
      const schemaStore = useSchemaStore()
      const wsStore = useWorkspaceStore()

      const oraA = makeOracleConn('ora-a', true)
      const oraB = makeOracleConn('ora-b', false)
      connStore.connections = [oraA, oraB]
      connStore.activeMap['ora-a'] = makeOracleConnectResult('ora-a')
      connStore.activeMap['ora-b'] = makeOracleConnectResult('ora-b')
      schemaStore.databasesMap['ora-a'] = [{ name: 'FREEPDB1', isSystem: false }]
      schemaStore.databasesMap['ora-b'] = [{ name: 'FREEPDB1', isSystem: false }]
      schemaStore.schemasMap[schemaStore.dbKey('ora-a', 'FREEPDB1')] = ['APP_A']
      schemaStore.schemasMap[schemaStore.dbKey('ora-b', 'FREEPDB1')] = ['APP_B']

      const copySpy = vi.spyOn(clipboard, 'copyToClipboard').mockResolvedValue(true)
      vi.spyOn(api, 'compareSchemas').mockResolvedValue(
        makeSchemaDiffResult({
          sourceEngine: EngineType.EngineOracle,
          targetEngine: EngineType.EngineOracle,
          sourceDatabase: 'FREEPDB1',
          sourceSchema: 'APP_A',
          targetDatabase: 'FREEPDB1',
          targetSchema: 'APP_B',
          sameEngine: true,
          syncSql: 'ALTER TABLE "APP_B"."ORDERS" ADD ("MEMO" VARCHAR2(200));',
        }),
      )

      const tab = wsStore.openSchemaDiff({
        sourceConnectionId: 'ora-a',
        sourceDatabase: 'FREEPDB1',
        sourceSchema: 'APP_A',
        targetConnectionId: 'ora-b',
        targetDatabase: 'FREEPDB1',
        targetSchema: 'APP_B',
      })

      const wrapper = mount(SchemaDiffView, { props: { tab, active: true } })
      await flushPromises()

      await wrapper.get('[data-testid="schemadiff-run-btn"]').trigger('click')
      await flushPromises()

      expect(wrapper.get('[data-testid="schemadiff-oracle-readonly-notice"]').text()).toContain('受限只读模式')
      expect((wrapper.get('[data-testid="schemadiff-copy-sync-sql"]').element as HTMLButtonElement).disabled).toBe(false)
      const openBtn = wrapper.get('[data-testid="schemadiff-open-in-query"]')
      expect((openBtn.element as HTMLButtonElement).disabled).toBe(true)
      expect(openBtn.attributes('title')).toContain('受限只读')

      await wrapper.get('[data-testid="schemadiff-copy-sync-sql"]').trigger('click')
      await flushPromises()
      expect(copySpy).toHaveBeenCalledWith('ALTER TABLE "APP_B"."ORDERS" ADD ("MEMO" VARCHAR2(200));')
    })

    it('blocks openSyncSqlInQueryTab with stale banner when selectors swap, switch to prod, or target connection is removed', async () => {
      const connStore = useConnectionsStore()
      const schemaStore = useSchemaStore()
      const wsStore = useWorkspaceStore()

      const devPg = makeConn({ id: 'pg-dev', name: 'dev-pg', driver: EngineType.EnginePostgres, envColor: 'green' })
      const stgPg = makeConn({ id: 'pg-stg', name: 'staging-pg', driver: EngineType.EnginePostgres, envColor: 'amber' })
      const prodPg = makeConn({ id: 'pg-prod', name: 'prod-pg', driver: EngineType.EnginePostgres, envColor: 'red' })
      connStore.connections = [devPg, stgPg, prodPg]
      connStore.activeMap['pg-dev'] = makeConnectResult({ connectionId: 'pg-dev', currentDb: 'app_dev' })
      connStore.activeMap['pg-stg'] = makeConnectResult({ connectionId: 'pg-stg', currentDb: 'app_stg' })
      connStore.activeMap['pg-prod'] = makeConnectResult({ connectionId: 'pg-prod', currentDb: 'app_prod' })
      schemaStore.databasesMap['pg-dev'] = [{ name: 'app_dev', isSystem: false }]
      schemaStore.databasesMap['pg-stg'] = [{ name: 'app_stg', isSystem: false }]
      schemaStore.databasesMap['pg-prod'] = [{ name: 'app_prod', isSystem: false }]
      schemaStore.schemasMap[schemaStore.dbKey('pg-dev', 'app_dev')] = ['public']
      schemaStore.schemasMap[schemaStore.dbKey('pg-stg', 'app_stg')] = ['public']
      schemaStore.schemasMap[schemaStore.dbKey('pg-prod', 'app_prod')] = ['public']

      vi.spyOn(api, 'compareSchemas').mockResolvedValue(
        makeSchemaDiffResult({
          sourceDatabase: 'app_dev',
          targetDatabase: 'app_stg',
          syncSql: 'ALTER TABLE "public"."orders" ADD COLUMN "note" TEXT;',
        }),
      )
      const openQuerySpy = vi.spyOn(wsStore, 'openQueryTab')

      const tab = wsStore.openSchemaDiff({
        sourceConnectionId: 'pg-dev',
        sourceDatabase: 'app_dev',
        sourceSchema: 'public',
        targetConnectionId: 'pg-stg',
        targetDatabase: 'app_stg',
        targetSchema: 'public',
      })

      const wrapper = mount(SchemaDiffView, { props: { tab, active: true } })
      await flushPromises()

      await wrapper.get('[data-testid="schemadiff-run-btn"]').trigger('click')
      await flushPromises()

      // Fresh result: no stale banner, open-in-query enabled
      expect(wrapper.find('[data-testid="schemadiff-stale-banner"]').exists()).toBe(false)
      expect((wrapper.get('[data-testid="schemadiff-open-in-query"]').element as HTMLButtonElement).disabled).toBe(false)

      // 1. Clicking Swap invalidates sync DDL target and disables open-in-query
      await wrapper.get('[data-testid="schemadiff-swap-btn"]').trigger('click')
      await nextTick()
      expect(wrapper.find('[data-testid="schemadiff-stale-banner"]').exists()).toBe(true)
      expect((wrapper.get('[data-testid="schemadiff-open-in-query"]').element as HTMLButtonElement).disabled).toBe(true)

      // Swap back restores matching scope
      await wrapper.get('[data-testid="schemadiff-swap-btn"]').trigger('click')
      await nextTick()
      expect(wrapper.find('[data-testid="schemadiff-stale-banner"]').exists()).toBe(false)
      expect((wrapper.get('[data-testid="schemadiff-open-in-query"]').element as HTMLButtonElement).disabled).toBe(false)

      // 2. Switching target connection dropdown to prod-pg marks result stale and blocks opening staging DDL against prod
      await wrapper.get('[data-testid="schemadiff-target-conn"]').setValue('pg-prod')
      await flushPromises()
      expect(wrapper.find('[data-testid="schemadiff-stale-banner"]').exists()).toBe(true)
      expect((wrapper.get('[data-testid="schemadiff-open-in-query"]').element as HTMLButtonElement).disabled).toBe(true)
      await wrapper.get('[data-testid="schemadiff-open-in-query"]').trigger('click')
      expect(openQuerySpy).not.toHaveBeenCalled()

      // 3. Switch back to staging-pg, then edit/save staging connection (bumps connection epoch) -> marks stale and blocks open-in-query
      await wrapper.get('[data-testid="schemadiff-target-conn"]').setValue('pg-stg')
      await flushPromises()
      expect(wrapper.find('[data-testid="schemadiff-stale-banner"]').exists()).toBe(false)

      vi.spyOn(api, 'saveConnection').mockResolvedValue({ ...stgPg, updatedAt: Date.now() })
      vi.spyOn(api, 'listConnections').mockResolvedValue([devPg, stgPg, prodPg])
      await connStore.saveConnection({
        id: stgPg.id,
        name: stgPg.name,
        driver: stgPg.driver,
        envColor: stgPg.envColor,
        readOnly: stgPg.readOnly,
        updatePassword: false,
        params: { ...stgPg.params, host: '10.0.0.99' },
      })
      await nextTick()
      expect(wrapper.find('[data-testid="schemadiff-stale-banner"]').exists()).toBe(true)
      expect((wrapper.get('[data-testid="schemadiff-open-in-query"]').element as HTMLButtonElement).disabled).toBe(true)
      await wrapper.get('[data-testid="schemadiff-open-in-query"]').trigger('click')
      expect(openQuerySpy).not.toHaveBeenCalled()

      // 4. Re-compare, then start a second failing refresh -> old Sync DDL stays locked!
      await wrapper.get('[data-testid="schemadiff-run-btn"]').trigger('click')
      await flushPromises()
      expect(wrapper.find('[data-testid="schemadiff-stale-banner"]').exists()).toBe(false)
      expect((wrapper.get('[data-testid="schemadiff-open-in-query"]').element as HTMLButtonElement).disabled).toBe(false)

      vi.spyOn(api, 'compareSchemas').mockRejectedValueOnce({
        code: ErrorCode.ErrInternal,
        message: '临时超时',
        retrySafe: true,
      })
      await wrapper.get('[data-testid="schemadiff-run-btn"]').trigger('click')
      await flushPromises()
      expect(wrapper.find('[data-testid="schemadiff-stale-banner"]').exists()).toBe(true)
      expect((wrapper.get('[data-testid="schemadiff-open-in-query"]').element as HTMLButtonElement).disabled).toBe(true)

      // 5. Removing staging connection disables both canCompare & open-in-query
      connStore.connections = [devPg, prodPg]
      await nextTick()
      expect((wrapper.get('[data-testid="schemadiff-open-in-query"]').element as HTMLButtonElement).disabled).toBe(true)
      expect((wrapper.get('[data-testid="schemadiff-run-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    })

    it('disables Swap button while target metadata is loading and preserves target scope via CommandPalette', async () => {
      const connStore = useConnectionsStore()
      const schemaStore = useSchemaStore()
      const wsStore = useWorkspaceStore()
      const uiStore = useUiStore()

      const pgA = makeConn({ id: 'pg-a', name: 'pg-a', driver: EngineType.EnginePostgres })
      const pgB = makeConn({ id: 'pg-b', name: 'pg-b', driver: EngineType.EnginePostgres })
      connStore.connections = [pgA, pgB]
      connStore.activeMap['pg-a'] = makeConnectResult({ connectionId: 'pg-a', currentDb: 'db_a' })
      connStore.activeMap['pg-b'] = makeConnectResult({ connectionId: 'pg-b', currentDb: 'db_b' })
      schemaStore.databasesMap['pg-a'] = [{ name: 'db_a', isSystem: false }]
      schemaStore.schemasMap[schemaStore.dbKey('pg-a', 'db_a')] = ['public']

      let resolveDbs!: (dbs: Array<{ name: string; isSystem: boolean }>) => void
      vi.spyOn(api, 'listDatabases').mockImplementationOnce(
        () => new Promise((resolve) => {
          resolveDbs = resolve
        }),
      )
      vi.spyOn(api, 'listSchemas').mockResolvedValue(['public'])
      vi.spyOn(api, 'listSchemaInfos').mockResolvedValue(makeSchemaInfos(['public']))

      const tab = wsStore.openSchemaDiff({
        sourceConnectionId: 'pg-a',
        sourceDatabase: 'db_a',
        sourceSchema: 'public',
      })
      const wrapper = mount(SchemaDiffView, { props: { tab, active: true } })
      await flushPromises()

      // Changing target to pg-b triggers loadingTargetMeta -> Swap must be disabled until metadata settles
      await wrapper.get('[data-testid="schemadiff-target-conn"]').setValue('pg-b')
      await nextTick()
      expect((wrapper.get('[data-testid="schemadiff-swap-btn"]').element as HTMLButtonElement).disabled).toBe(true)

      resolveDbs([{ name: 'db_b', isSystem: false }])
      await flushPromises()
      expect((wrapper.get('[data-testid="schemadiff-swap-btn"]').element as HTMLButtonElement).disabled).toBe(false)
      expect(tab.targetConnectionId).toBe('pg-b')
      expect(tab.targetDatabase).toBe('db_b')

      // Opening CommandPalette while already on schema_diff keeps active tab and preserves target selection
      uiStore.openCommandPalette()
      const palWrapper = mount(CommandPalette)
      await nextTick()
      const diffCmd = palWrapper.findAll('button').find((b) => b.text().includes('结构对比 (Schema Diff)'))
      await diffCmd!.trigger('click')
      expect(wsStore.activeTabId).toBe(tab.id)
      expect(tab.targetConnectionId).toBe('pg-b')
      expect(tab.targetDatabase).toBe('db_b')
    })

    it('ignores stale loadSchemas rejection on connection switch and does not claim CREATE TABLE for skipped OnlyInSource tables', async () => {
      const connStore = useConnectionsStore()
      const schemaStore = useSchemaStore()
      const wsStore = useWorkspaceStore()

      const pgSlow = makeConn({ id: 'pg-slow', name: 'pg-slow', driver: EngineType.EnginePostgres })
      const pgFast = makeConn({ id: 'pg-fast', name: 'pg-fast', driver: EngineType.EnginePostgres })
      connStore.connections = [pgSlow, pgFast]
      connStore.activeMap['pg-slow'] = makeConnectResult({ connectionId: 'pg-slow', currentDb: 'db_slow' })
      connStore.activeMap['pg-fast'] = makeConnectResult({ connectionId: 'pg-fast', currentDb: 'db_fast' })
      schemaStore.databasesMap['pg-slow'] = [{ name: 'db_slow', isSystem: false }]
      schemaStore.databasesMap['pg-fast'] = [{ name: 'db_fast', isSystem: false }]
      schemaStore.schemasMap[schemaStore.dbKey('pg-fast', 'db_fast')] = ['reporting']

      let rejectSlowSchemas!: (err: unknown) => void
      vi.spyOn(api, 'listSchemaInfos').mockImplementationOnce(
        () => new Promise((_, reject) => {
          rejectSlowSchemas = reject
        }),
      )

      const tab = wsStore.openSchemaDiff({
        sourceConnectionId: 'pg-slow',
        sourceDatabase: 'db_slow',
        targetConnectionId: 'pg-fast',
        targetDatabase: 'db_fast',
        targetSchema: 'reporting',
      })
      const wrapper = mount(SchemaDiffView, { props: { tab, active: true } })
      await nextTick()

      // Switch source connection to pg-fast BEFORE pg-slow's listSchemaInfos rejects
      await wrapper.get('[data-testid="schemadiff-source-conn"]').setValue('pg-fast')
      await flushPromises()
      expect(tab.sourceConnectionId).toBe('pg-fast')
      expect(tab.sourceDatabase).toBe('db_fast')
      expect(tab.sourceSchema).toBe('reporting')

      // Now reject stale pg-slow loadSchemas -> must NOT overwrite pg-fast's state
      rejectSlowSchemas({ code: ErrorCode.ErrInternal, message: 'slow timeout', retrySafe: false })
      await flushPromises()
      expect(tab.sourceConnectionId).toBe('pg-fast')
      expect(tab.sourceDatabase).toBe('db_fast')
      expect(tab.sourceSchema).toBe('reporting')

      // Same-engine OnlyInSource table with skip-only comment / unsupportedReasons must NOT falsely claim CREATE TABLE was generated
      vi.spyOn(api, 'compareSchemas').mockResolvedValue(
        makeSchemaDiffResult({
          sameEngine: true,
          tables: [
            {
              tableName: 'skipped_tbl',
              status: SCHEMA_DIFF_STATUS.OnlyInSource,
              syncSql: '-- [跳过创建表 skipped_tbl]: 包含不支持的生成列类型',
              unsupportedReasons: ['包含不支持的生成列类型'],
            },
          ],
          summary: {
            totalTables: 1,
            onlyInSource: 1,
            onlyInTarget: 0,
            modified: 0,
            identical: 0,
            unsupported: 0,
          },
          syncSql: '-- [跳过创建表 skipped_tbl]: 包含不支持的生成列类型',
        }),
      )

      await wrapper.get('[data-testid="schemadiff-run-btn"]').trigger('click')
      await flushPromises()

      const detailText = wrapper.get('[data-testid="schemadiff-detail-pane"]').text()
      expect(detailText).toContain('未自动生成同步')
      expect(detailText).not.toContain('已按外键拓扑序生成对应 CREATE TABLE')
      expect(detailText).toContain('-- [跳过创建表 skipped_tbl]')
      expect(wrapper.get('[data-testid="schemadiff-unsupported-reasons"]').text()).toContain('包含不支持的生成列类型')
    })
  })

  describe('Schema Diff Workspace Entry Points', () => {
    it('opens SchemaDiffTab from DatabaseOverviewView header, ExplorerSidebar db/schema context menu, and CommandPalette', async () => {
      const connStore = useConnectionsStore()
      const schemaStore = useSchemaStore()
      const wsStore = useWorkspaceStore()
      const uiStore = useUiStore()

      const pgConn = makeConn({ id: 'pg-1', name: 'pg-prod', readOnly: true })
      connStore.connections = [pgConn]
      connStore.activeMap['pg-1'] = makeConnectResult({ connectionId: 'pg-1' })
      vi.spyOn(api, 'listSchemas').mockResolvedValue(['public', 'analytics'])
      vi.spyOn(api, 'listSchemaInfos').mockResolvedValue(makeSchemaInfos(['public', 'analytics']))
      vi.spyOn(api, 'listTables').mockResolvedValue([])
      vi.spyOn(api, 'listViews').mockResolvedValue([])
      vi.spyOn(api, 'listSequences').mockResolvedValue([])

      schemaStore.databasesMap['pg-1'] = [{ name: 'app_db', isSystem: false }]
      await schemaStore.loadSchemas('pg-1', 'app_db')
      schemaStore.objectsMap[schemaStore.objKey('pg-1', 'app_db', 'public')] = {
        tables: [{ database: 'app_db', schema: 'public', name: 'users', engine: '', estimatedRows: 10, comment: '' }],
        views: [],
        sequences: [],
        loading: false,
        loaded: true,
      }

      // 1. DatabaseOverviewView header button (works even on readOnly connections!)
      const overviewTab: OverviewTab = reactive({
        id: 'ov-1',
        kind: 'overview',
        title: 'app_db.public',
        connectionId: 'pg-1',
        database: 'app_db',
        schema: 'public',
        activeSection: 'tables',
        searchQuery: '',
      })
      wsStore.tabs.push(overviewTab)
      wsStore.activeTabId = overviewTab.id

      const ovWrapper = mount(DatabaseOverviewView, { props: { tab: overviewTab, active: true } })
      const diffBtn = ovWrapper.get('[data-testid="overview-schema-diff-btn"]')
      expect((diffBtn.element as HTMLButtonElement).disabled).toBe(false)
      await diffBtn.trigger('click')

      const fromOverview = wsStore.activeTab
      expect(fromOverview?.kind).toBe('schema_diff')
      if (fromOverview && fromOverview.kind === 'schema_diff') {
        expect(fromOverview.sourceConnectionId).toBe('pg-1')
        expect(fromOverview.sourceDatabase).toBe('app_db')
        expect(fromOverview.sourceSchema).toBe('public')
      }

      // 2. ExplorerSidebar database & schema context menu

      const sidebarWrapper = mount(ExplorerSidebar)
      // Expand connection and database so database & schema nodes render
      await sidebarWrapper.get('[data-testid="explorer-conn-chevron"]').trigger('click')
      await nextTick()
      await sidebarWrapper.get('[data-testid="explorer-db-chevron"]').trigger('click')
      await flushPromises()

      // Right-click PG database node -> scope menu shows 结构对比 and hides 新建表 (requires schema!)
      await sidebarWrapper.get('[data-testid="explorer-db-row"]').trigger('contextmenu')
      await nextTick()
      expect(sidebarWrapper.find('[data-testid="explorer-scope-ctx-menu"]').exists()).toBe(true)
      expect(sidebarWrapper.find('[data-testid="explorer-ctx-schema-diff"]').exists()).toBe(true)
      expect(sidebarWrapper.find('[data-testid="explorer-ctx-new-table"]').exists()).toBe(false)

      // Right-click schema node 'analytics' -> open scope context menu -> shows 新建表 & click 结构对比
      const schemaRows = sidebarWrapper.findAll('[data-testid="explorer-schema-row"]')
      const analyticsRow = schemaRows.find((r) => r.text().includes('analytics'))
      expect(analyticsRow).toBeDefined()
      await analyticsRow!.trigger('contextmenu')
      await nextTick()

      expect(sidebarWrapper.find('[data-testid="explorer-scope-ctx-menu"]').exists()).toBe(true)
      expect(sidebarWrapper.find('[data-testid="explorer-ctx-new-table"]').exists()).toBe(true)
      await sidebarWrapper.get('[data-testid="explorer-ctx-schema-diff"]').trigger('click')

      const fromSidebar = wsStore.activeTab
      expect(fromSidebar?.kind).toBe('schema_diff')
      if (fromSidebar && fromSidebar.kind === 'schema_diff') {
        expect(fromSidebar.sourceSchema).toBe('analytics')
      }

      // 3. CommandPalette entry
      uiStore.openCommandPalette()
      const palWrapper = mount(CommandPalette)
      await nextTick()
      const diffCmd = palWrapper.findAll('button').find((b) => b.text().includes('结构对比 (Schema Diff)'))
      expect(diffCmd).toBeDefined()
      await diffCmd!.trigger('click')
      expect(wsStore.activeTab?.kind).toBe('schema_diff')

      // 4. App.vue renders SchemaDiffView for active schema_diff tab
      vi.spyOn(api, 'listConnections').mockResolvedValue([pgConn])
      const appWrapper = mount(App, {
        global: {
          stubs: {
            ExplorerSidebar: true,
            TopBar: true,
            ConnectionModal: true,
            SettingsModal: true,
            TableDdlModal: true,
            CommandPalette: true,
            ChangePlanModal: true,
            CleanupConfirmModal: true,
            DDLReportModal: true,
            SqlExportModal: true,
            SqlImportModal: true,
            DataExportModal: true,
            DataImportModal: true,
            ValueInspector: true,
            ConfirmDialog: true,
            SSHSecretModal: true,
            ToastHost: true,
          },
        },
      })
      await flushPromises()
      expect(appWrapper.find('[data-testid="schema-diff-view"]').exists()).toBe(true)
    })
  })
})
