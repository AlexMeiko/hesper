import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { api } from '@/api/client'
import {
  DDLAtomicity,
  EngineType,
  ErrorCode,
  RowIdentityKind,
  StepOutcome,
  ValueKind,
  type MigrationReport,
  type OperationTargetSnapshot,
  type TableDesignPlan,
  type TableDesignSpec,
} from '@/api/types'
import App from '@/App.vue'
import DatabaseOverviewView from '@/components/DatabaseOverviewView.vue'
import DDLReportModal from '@/components/DDLReportModal.vue'
import ExplorerSidebar from '@/components/ExplorerSidebar.vue'
import TableBrowseView from '@/components/TableBrowseView.vue'
import TableDesignerView from '@/components/TableDesignerView.vue'
import { useConnectionsStore } from '@/stores/connections'
import { useSchemaStore } from '@/stores/schema'
import { useTransferStore } from '@/stores/transfer'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore, type BrowseTab, type OverviewTab } from '@/stores/workspace'
import * as clipboard from '@/utils/clipboard'
import {
  makeConn,
  makeConnectResult,
  makeSchemaInfos,
  makeSqliteConn,
  makeSqliteConnectResult,
  mockVirtualViewport,
} from './testHelpers'

enableAutoUnmount(afterEach)

function makeSnapshot(overrides: Partial<OperationTargetSnapshot> = {}): OperationTargetSnapshot {
  return {
    connectionId: 'pg-1',
    configVersion: 1,
    lifecycleEpoch: 1,
    engine: EngineType.EnginePostgres,
    host: '127.0.0.1',
    port: 5432,
    database: 'app_db',
    schema: 'public',
    readOnly: false,
    ...overrides,
  }
}

function makeAlterSpec(overrides: Partial<TableDesignSpec> = {}): TableDesignSpec {
  return {
    database: 'app_db',
    schema: 'public',
    table: 'items',
    dialect: EngineType.EnginePostgres,
    engine: '',
    charset: '',
    collation: '',
    comment: '商品主表',
    columns: [
      {
        originalName: 'id',
        name: 'id',
        dataType: 'BIGINT',
        nullable: false,
        defaultExpr: null,
        primaryKey: true,
        primaryKeyOrdinal: 1,
        autoIncrement: false,
        identityKind: 'by_default',
        isGenerated: false,
        generatedStored: false,
      },
      {
        originalName: 'price',
        name: 'price',
        dataType: 'NUMERIC(12,2)',
        nullable: false,
        defaultExpr: '0',
        primaryKey: false,
        autoIncrement: false,
        isGenerated: false,
        generatedStored: false,
        comment: '售价',
      },
      {
        originalName: 'tax_amount',
        name: 'tax_amount',
        dataType: 'NUMERIC(12,2)',
        nullable: true,
        defaultExpr: null,
        primaryKey: false,
        autoIncrement: false,
        isGenerated: true,
        generatedExpr: 'price * 0.1',
        generatedStored: true,
      },
    ],
    indexes: [
      {
        originalName: 'idx_items_price',
        name: 'idx_items_price',
        unique: false,
        method: 'btree',
        columns: ['price'],
        isPrimary: false,
        isExpression: false,
      },
    ],
    foreignKeys: [],
    checks: [
      {
        originalName: 'chk_items_price',
        name: 'chk_items_price',
        expression: 'price >= 0',
      },
    ],
    triggers: [],
    dependentViews: [],
    fingerprint: 'fp-items-v1',
    readOnly: false,
    ...overrides,
  }
}

function makeBrowseTab(overrides: Partial<BrowseTab> = {}): BrowseTab {
  return {
    id: 'browse-1',
    kind: 'browse',
    title: 'public.items',
    connectionId: 'pg-1',
    database: 'app_db',
    schema: 'public',
    table: 'items',
    page: 1,
    pageSize: 50,
    sortColumn: '',
    sortDir: '',
    filterInput: '',
    appliedFilterWhere: '',
    loading: false,
    showExecutedSql: false,
    response: {
      columns: [
        { name: 'id', databaseType: 'bigint', kind: ValueKind.KindBigInt, nullable: false, isPrimaryKey: true },
        { name: 'price', databaseType: 'numeric', kind: ValueKind.KindDecimal, nullable: false },
      ],
      rows: [],
      page: 1,
      pageSize: 50,
      hasMore: false,
      totalKnown: true,
      totalRows: 0,
      durationMs: 3,
      executedSql: 'SELECT * FROM "public"."items"',
      stableOrderUsed: true,
      orderColumns: ['id'],
      editability: {
        canWrite: true,
        rowIdentity: RowIdentityKind.RowIdentityPrimaryKey,
        keyColumns: ['id'],
        batchTransactional: true,
      },
    },
    tableDetail: null,
    tableDetailError: '',
    loadedConnEpoch: 0,
    staleConnectionNotice: '',
    error: null,
    ...overrides,
  }
}

describe('Phase 4 Transparent Table Designer UI (Gate 4)', () => {
  let restoreViewport: () => void

  beforeEach(() => {
    setActivePinia(createPinia())
    restoreViewport = mockVirtualViewport(1280, 800)
  })

  afterEach(() => {
    restoreViewport()
    vi.restoreAllMocks()
  })

  it('exercises all 6 tabs in create mode, previews single-source SQL, copies SQL, applies, transitions to alter mode, and refreshes schemaStore', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    const conn = makeConn({
      id: 'mysql-1',
      name: 'dev-mysql',
      driver: EngineType.EngineMySQL,
      envColor: 'green',
      readOnly: false,
    })
    connStore.connections = [conn]
    connStore.activeMap['mysql-1'] = makeConnectResult({
      connectionId: 'mysql-1',
      detectedType: EngineType.EngineMySQL,
      currentDb: 'shop',
      capabilities: {
        ...makeConnectResult().capabilities,
        hasSchemas: false,
        supportsSequences: false,
      },
    })
    schemaStore.objectsMap[schemaStore.objKey('mysql-1', 'shop', '')] = {
      tables: [{ database: 'shop', name: 'users', engine: 'InnoDB', estimatedRows: 10 }],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }

    const previewSpy = vi.spyOn(api, 'previewTableDesign').mockResolvedValue({
      mode: 'create',
      engine: EngineType.EngineMySQL,
      targetSnapshot: makeSnapshot({
        connectionId: 'mysql-1',
        engine: EngineType.EngineMySQL,
        port: 3306,
        database: 'shop',
        schema: '',
      }),
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      requiresTableRebuild: false,
      steps: [
        {
          index: 0,
          title: '创建表 orders',
          sql: 'CREATE TABLE `orders` (`id` BIGINT NOT NULL AUTO_INCREMENT, `user_id` BIGINT NOT NULL, `total` DECIMAL(18,2) NOT NULL, PRIMARY KEY (`id`)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4',
        },
      ],
      warnings: ['MySQL DDL 会隐式提交当前会话事务'],
      unsupportedReasons: [],
      canApply: true,
      confirmTarget: 'dev-mysql/shop/orders',
    } satisfies TableDesignPlan)

    const applySpy = vi.spyOn(api, 'applyTableDesign').mockResolvedValue({
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      overallStatus: 'succeeded',
      stepResults: [
        {
          index: 0,
          targets: ['orders'],
          title: '创建表 orders',
          sql: 'CREATE TABLE `orders` (...)',
          outcome: StepOutcome.StepApplied,
        },
      ],
      requireInspectDdl: false,
      succeededCount: 1,
      failedCount: 0,
      unknownCount: 0,
    } satisfies MigrationReport)

    const loadDesignSpy = vi.spyOn(api, 'loadTableDesign').mockResolvedValue(
      makeAlterSpec({
        database: 'shop',
        schema: '',
        table: 'orders',
        dialect: EngineType.EngineMySQL,
        engine: 'InnoDB',
        charset: 'utf8mb4',
        collation: 'utf8mb4_0900_ai_ci',
        comment: '订单表',
        columns: [
          {
            originalName: 'id',
            name: 'id',
            dataType: 'BIGINT',
            nullable: false,
            primaryKey: true,
            primaryKeyOrdinal: 1,
            autoIncrement: true,
            isGenerated: false,
            generatedStored: false,
          },
        ],
        indexes: [],
        foreignKeys: [],
        checks: [],
        fingerprint: 'fp-orders-created',
      }),
    )

    const refreshSpy = vi.spyOn(schemaStore, 'refreshSchemaAfterDDL').mockResolvedValue({
      objects: 'refreshed',
      catalog: 'refreshed',
      current: () => ({ objects: 'refreshed', catalog: 'refreshed' }),
    })
    const copySpy = vi.spyOn(clipboard, 'copyToClipboard').mockResolvedValue(true)

    const tab = await wsStore.openTableDesigner('mysql-1', 'shop', '', '')
    expect(tab).not.toBeNull()
    expect(tab!.mode).toBe('create')
    expect(tab!.title).toBe('新建表')

    const wrapper = mount(TableDesignerView, { props: { tab: tab!, active: true } })
    await flushPromises()

    // Verify all 6 tabs exist with exact Chinese labels
    expect(wrapper.find('[data-testid="designer-tab-columns"]').text()).toContain('列')
    expect(wrapper.find('[data-testid="designer-tab-indexes"]').text()).toContain('索引')
    expect(wrapper.find('[data-testid="designer-tab-foreign_keys"]').text()).toContain('外键')
    expect(wrapper.find('[data-testid="designer-tab-checks"]').text()).toContain('检查约束')
    expect(wrapper.find('[data-testid="designer-tab-options"]').text()).toContain('选项')
    expect(wrapper.find('[data-testid="designer-tab-sql_preview"]').text()).toContain('SQL 预览')

    // Tab 1: Set table name, add column, reorder columns
    await wrapper.find('[data-testid="designer-table-name-input"]').setValue('orders')
    await wrapper.find('[data-testid="designer-add-column-btn"]').trigger('click')
    await wrapper.find('[data-testid="designer-col-name-1"]').setValue('user_id')
    await wrapper.find('[data-testid="designer-col-type-1"]').setValue('BIGINT')
    await wrapper.find('[data-testid="designer-col-nullable-1"]').setValue(false)
    await wrapper.find('[data-testid="designer-col-comment-1"]').setValue('下单用户')
    expect(tab!.dirty).toBe(true)

    // Tab 2: Add unique index with column picker
    await wrapper.find('[data-testid="designer-tab-indexes"]').trigger('click')
    await wrapper.find('[data-testid="designer-add-index-btn"]').trigger('click')
    await wrapper.find('[data-testid="designer-idx-name-0"]').setValue('idx_orders_user')
    await wrapper.find('[data-testid="designer-idx-unique-0"]').setValue(true)
    await wrapper.find('[data-testid="designer-idx-add-col-0"]').setValue('user_id')
    expect(wrapper.find('[data-testid="designer-idx-cols-0"]').text()).toContain('user_id')

    // Tab 3: Add foreign key
    await wrapper.find('[data-testid="designer-tab-foreign_keys"]').trigger('click')
    await wrapper.find('[data-testid="designer-add-fk-btn"]').trigger('click')
    await wrapper.find('[data-testid="designer-fk-name-0"]').setValue('fk_orders_user')
    await wrapper.find('[data-testid="designer-fk-local-col-select-0"]').setValue('user_id')
    await wrapper.find('[data-testid="designer-fk-ref-table-0"]').setValue('users')
    await wrapper.find('[data-testid="designer-fk-ref-col-input-0"]').setValue('id')
    await wrapper.find('[data-testid="designer-fk-ref-col-add-0"]').trigger('click')
    await wrapper.find('[data-testid="designer-fk-on-delete-0"]').setValue('CASCADE')

    // Tab 4: Add CHECK constraint
    await wrapper.find('[data-testid="designer-tab-checks"]').trigger('click')
    await wrapper.find('[data-testid="designer-add-check-btn"]').trigger('click')
    await wrapper.find('[data-testid="designer-check-name-0"]').setValue('chk_user_positive')
    await wrapper.find('[data-testid="designer-check-expr-0"]').setValue('user_id > 0')

    // Tab 5: MySQL engine / charset / collation / comment
    await wrapper.find('[data-testid="designer-tab-options"]').trigger('click')
    expect(wrapper.find('[data-testid="designer-opt-engine"]').exists()).toBe(true)
    await wrapper.find('[data-testid="designer-opt-comment"]').setValue('订单表')

    // Tab 6: SQL Preview auto-triggers previewTableDesign
    await wrapper.find('[data-testid="designer-tab-sql_preview"]').trigger('click')
    await flushPromises()
    expect(previewSpy).toHaveBeenCalledTimes(1)
    expect(previewSpy.mock.calls[0][0].mode).toBe('create')
    expect(previewSpy.mock.calls[0][0].draft.table).toBe('orders')
    expect(previewSpy.mock.calls[0][0].draft.indexes?.[0]?.columns).toEqual(['user_id'])
    expect(previewSpy.mock.calls[0][0].draft.foreignKeys?.[0]?.refTable).toBe('users')
    expect(previewSpy.mock.calls[0][0].draft.checks?.[0]?.expression).toBe('user_id > 0')
    expect(wrapper.find('[data-testid="designer-plan-atomicity"]').text()).toBe('单条语句')
    expect(wrapper.find('[data-testid="designer-plan-warnings"]').text()).toContain('隐式提交')
    expect(wrapper.findAll('[data-testid="designer-plan-step"]')).toHaveLength(1)

    // Copy SQL button appends terminating semicolon without doubling
    await wrapper.find('[data-testid="designer-copy-sql-btn"]').trigger('click')
    await flushPromises()
    expect(copySpy).toHaveBeenCalledWith(expect.stringMatching(/^CREATE TABLE `orders`.*;$/))

    // Apply on non-production green connection executes immediately
    await wrapper.find('[data-testid="designer-apply-btn"]').trigger('click')
    await flushPromises()

    expect(applySpy).toHaveBeenCalledTimes(1)
    expect(refreshSpy).toHaveBeenCalledWith('mysql-1', 'shop', '', { reloadObjects: true })
    expect(uiStore.ddlReportModal?.report.overallStatus).toBe('succeeded')
    // Transitions create -> alter and reloads live table spec
    expect(tab!.mode).toBe('alter')
    expect(tab!.table).toBe('orders')
    expect(tab!.title).toBe('设计表: orders')
    expect(tab!.dirty).toBe(false)
    expect(loadDesignSpy).toHaveBeenCalledWith('mysql-1', 'shop', '', 'orders')
  })

  it('displays SQLite RequiresTableRebuild banner with affectedViews and INSTEAD OF triggers in both Options and SQL Preview tabs', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()

    const sqConn = makeSqliteConn('sq-1', { envColor: 'green', readOnly: false })
    connStore.connections = [sqConn]
    connStore.activeMap['sq-1'] = makeSqliteConnectResult('sq-1')

    const sqliteSpec: TableDesignSpec = {
      database: 'main',
      schema: '',
      table: 'items',
      dialect: EngineType.EngineSQLite,
      columns: [
        {
          originalName: 'id',
          name: 'id',
          dataType: 'INTEGER',
          nullable: false,
          primaryKey: true,
          primaryKeyOrdinal: 1,
          autoIncrement: true,
          isGenerated: false,
          generatedStored: false,
        },
        {
          originalName: 'price',
          name: 'price',
          dataType: 'INTEGER',
          nullable: true,
          primaryKey: false,
          autoIncrement: false,
          isGenerated: false,
          generatedStored: false,
        },
      ],
      indexes: [],
      foreignKeys: [],
      checks: [],
      triggers: [
        {
          name: 'trg_items_audit',
          timing: 'AFTER',
          event: 'INSERT',
          definition: 'CREATE TRIGGER trg_items_audit AFTER INSERT ON items BEGIN SELECT 1; END',
        },
      ],
      dependentViews: [
        {
          name: 'v_items',
          definition: 'CREATE VIEW v_items AS SELECT id, price FROM items',
          insteadOfTriggers: [
            {
              name: 'trg_v_items_ins',
              timing: 'INSTEAD OF',
              event: 'INSERT',
              targetView: 'v_items',
              definition:
                'CREATE TRIGGER trg_v_items_ins INSTEAD OF INSERT ON v_items BEGIN INSERT INTO items(price) VALUES (NEW.price); END',
            },
          ],
        },
      ],
      fingerprint: 'fp-sqlite-1',
      readOnly: false,
    }

    vi.spyOn(api, 'loadTableDesign').mockResolvedValue(sqliteSpec)
    vi.spyOn(api, 'previewTableDesign').mockResolvedValue({
      mode: 'alter',
      engine: EngineType.EngineSQLite,
      targetSnapshot: makeSnapshot({
        connectionId: 'sq-1',
        engine: EngineType.EngineSQLite,
        host: '',
        port: 0,
        filePath: '/tmp/local.db',
        database: 'main',
        schema: '',
      }),
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      requiresTableRebuild: true,
      steps: [
        { index: 0, title: '删除依赖视图 v_items', sql: 'DROP VIEW "v_items"' },
        { index: 1, title: '创建临时表', sql: 'CREATE TABLE "__hesper_tmp_items" ("id" INTEGER PRIMARY KEY AUTOINCREMENT, "price" REAL NOT NULL)' },
        { index: 2, title: '重建视图 v_items 与 INSTEAD OF 触发器', sql: 'CREATE TRIGGER trg_v_items_ins INSTEAD OF INSERT ON v_items BEGIN INSERT INTO items(price) VALUES (NEW.price); END' },
      ],
      affectedViews: ['v_items'],
      affectedTriggers: ['trg_items_audit', 'trg_v_items_ins (INSTEAD OF ON v_items)'],
      warnings: ['将执行 SQLite 12 步安全表重建并校验 PRAGMA foreign_key_check'],
      canApply: true,
      confirmTarget: 'local.db/main/items',
      originalFingerprint: 'fp-sqlite-1',
    } satisfies TableDesignPlan)

    const tab = await wsStore.openTableDesigner('sq-1', 'main', '', 'items')
    const wrapper = mount(TableDesignerView, { props: { tab: tab!, active: true } })
    await flushPromises()

    // Inspect Tab 5 Options -> read-only panel highlights dependent view & INSTEAD OF trigger
    await wrapper.find('[data-testid="designer-tab-options"]').trigger('click')
    expect(wrapper.find('[data-testid="designer-dependent-panel"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="designer-opt-trigger"]').text()).toContain('trg_items_audit')
    expect(wrapper.find('[data-testid="designer-opt-dependent-view"]').text()).toContain('v_items')
    expect(wrapper.find('[data-testid="designer-opt-instead-of-trigger"]').text()).toContain('INSTEAD OF 触发器')
    expect(wrapper.find('[data-testid="designer-opt-instead-of-trigger"]').text()).toContain('trg_v_items_ins')

    // Change column type & nullable -> open Tab 6 SQL Preview
    await wrapper.find('[data-testid="designer-tab-columns"]').trigger('click')
    await wrapper.find('[data-testid="designer-col-type-1"]').setValue('REAL')
    await wrapper.find('[data-testid="designer-col-nullable-1"]').setValue(false)
    await wrapper.find('[data-testid="designer-tab-sql_preview"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="designer-plan-atomicity"]').text()).toBe('事务原子')
    expect(wrapper.find('[data-testid="designer-rebuild-banner"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="designer-rebuild-affected-views"]').text()).toContain('v_items')
    expect(wrapper.find('[data-testid="designer-rebuild-affected-triggers"]').text()).toContain('trg_v_items_ins')
    expect(wrapper.findAll('[data-testid="designer-plan-step"]')).toHaveLength(3)
  })

  it('allows read-only inspection & SQL preview while strictly disabling [应用变更] with read-only tooltip, and disables Oracle FK ON UPDATE & generated columns', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()

    const oraConn = makeConn({
      id: 'ora-ro',
      name: 'ora-readonly',
      driver: EngineType.EngineOracle,
      envColor: 'amber',
      readOnly: true,
    })
    connStore.connections = [oraConn]
    connStore.activeMap['ora-ro'] = makeConnectResult({
      connectionId: 'ora-ro',
      detectedType: EngineType.EngineOracle,
      currentDb: 'FREEPDB1',
      currentSchema: 'APP_OWNER',
    })

    vi.spyOn(api, 'loadTableDesign').mockResolvedValue(
      makeAlterSpec({
        database: 'FREEPDB1',
        schema: 'APP_OWNER',
        table: 'INVOICES',
        dialect: EngineType.EngineOracle,
        readOnly: true,
        foreignKeys: [
          {
            originalName: 'FK_INV_CUST',
            name: 'FK_INV_CUST',
            columns: ['price'],
            refSchema: 'APP_OWNER',
            refTable: 'CUSTOMERS',
            refColumns: ['ID'],
            onUpdate: '',
            onDelete: 'CASCADE',
          },
        ],
      }),
    )
    vi.spyOn(api, 'previewTableDesign').mockResolvedValue({
      mode: 'alter',
      engine: EngineType.EngineOracle,
      targetSnapshot: makeSnapshot({
        connectionId: 'ora-ro',
        engine: EngineType.EngineOracle,
        port: 1521,
        database: 'FREEPDB1',
        schema: 'APP_OWNER',
        readOnly: true,
      }),
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      requiresTableRebuild: false,
      steps: [{ index: 0, title: '新增列', sql: 'ALTER TABLE "APP_OWNER"."INVOICES" ADD ("NOTE" VARCHAR2(100 CHAR))' }],
      canApply: true,
      confirmTarget: 'ora-readonly/FREEPDB1/APP_OWNER/INVOICES',
      originalFingerprint: 'fp-items-v1',
    })
    const applySpy = vi.spyOn(api, 'applyTableDesign')

    const tab = await wsStore.openTableDesigner('ora-ro', 'FREEPDB1', 'APP_OWNER', 'INVOICES')
    expect(tab).not.toBeNull()
    const wrapper = mount(TableDesignerView, { props: { tab: tab!, active: true } })
    await flushPromises()

    expect(wrapper.find('[data-testid="designer-readonly-badge"]').text()).toContain('只读检查模式')

    // Generated column (index 2) is clearly marked read-only and disabled
    expect(wrapper.find('[data-testid="designer-col-generated-badge-2"]').text()).toContain('生成列')
    expect((wrapper.find('[data-testid="designer-col-name-2"]').element as HTMLInputElement).disabled).toBe(true)
    expect((wrapper.find('[data-testid="designer-col-remove-2"]').element as HTMLButtonElement).disabled).toBe(true)

    // Oracle FK tab disables ON UPDATE
    await wrapper.find('[data-testid="designer-tab-foreign_keys"]').trigger('click')
    expect(wrapper.find('[data-testid="designer-oracle-fk-note"]').exists()).toBe(true)
    expect((wrapper.find('[data-testid="designer-fk-on-update-0"]').element as HTMLSelectElement).disabled).toBe(true)

    // Tab 6 SQL Preview loads cleanly, while [应用变更] is disabled with read-only tooltip
    await wrapper.find('[data-testid="designer-tab-sql_preview"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="designer-preview-readonly-banner"]').exists()).toBe(true)
    const applyBtn = wrapper.find('[data-testid="designer-apply-btn"]')
    expect((applyBtn.element as HTMLButtonElement).disabled).toBe(true)
    expect(applyBtn.attributes('title')).toContain('只读模式')
    await applyBtn.trigger('click')
    expect(applySpy).not.toHaveBeenCalled()
  })

  it('enforces production confirmTarget gate with default focus on Cancel and handles ERR_SCHEMA_CHANGED reload prompt', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()

    const prodConn = makeConn({
      id: 'pg-prod',
      name: 'prod-pg',
      driver: EngineType.EnginePostgres,
      envColor: 'red',
      readOnly: false,
    })
    connStore.connections = [prodConn]
    connStore.activeMap['pg-prod'] = makeConnectResult({
      connectionId: 'pg-prod',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'public',
    })

    const loadSpy = vi.spyOn(api, 'loadTableDesign').mockResolvedValue(makeAlterSpec())
    vi.spyOn(api, 'previewTableDesign').mockResolvedValue({
      mode: 'alter',
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: 'pg-prod' }),
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      requiresTableRebuild: false,
      steps: [{ index: 0, title: '新增列', sql: 'ALTER TABLE "public"."items" ADD COLUMN "sku" VARCHAR(64)' }],
      canApply: true,
      confirmTarget: 'prod-pg/app_db/public/items',
      originalFingerprint: 'fp-items-v1',
    })
    const applySpy = vi.spyOn(api, 'applyTableDesign').mockRejectedValueOnce({
      code: ErrorCode.ErrSchemaChanged,
      message: '表结构已被其他会话修改，指纹不匹配',
      retrySafe: false,
    })

    const tab = await wsStore.openTableDesigner('pg-prod', 'app_db', 'public', 'items')
    const wrapper = mount(TableDesignerView, {
      props: { tab: tab!, active: true },
      attachTo: document.body,
    })
    await flushPromises()

    await wrapper.find('[data-testid="designer-tab-sql_preview"]').trigger('click')
    await flushPromises()

    // Clicking [应用变更] on red production opens verbatim confirmTarget modal with default focus on Cancel
    await wrapper.find('[data-testid="designer-apply-btn"]').trigger('click')
    await nextTick()
    await flushPromises()

    expect(wrapper.find('[data-testid="designer-prod-confirm-modal"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="designer-prod-confirm-target"]').text()).toBe('prod-pg/app_db/public/items')
    const cancelEl = wrapper.find('[data-testid="designer-prod-confirm-cancel"]').element
    expect(document.activeElement).toBe(cancelEl)

    // Submit stays disabled until verbatim confirmTarget matches
    const submitBtn = wrapper.find('[data-testid="designer-prod-confirm-submit"]')
    expect((submitBtn.element as HTMLButtonElement).disabled).toBe(true)
    await wrapper.find('[data-testid="designer-prod-confirm-input"]').setValue('wrong-target')
    expect((submitBtn.element as HTMLButtonElement).disabled).toBe(true)

    await wrapper.find('[data-testid="designer-prod-confirm-input"]').setValue('prod-pg/app_db/public/items')
    expect((submitBtn.element as HTMLButtonElement).disabled).toBe(false)
    await submitBtn.trigger('click')
    await flushPromises()

    expect(applySpy).toHaveBeenCalledWith(
      expect.objectContaining({
        confirmText: 'prod-pg/app_db/public/items',
        originalFingerprint: 'fp-items-v1',
      }),
    )

    // ERR_SCHEMA_CHANGED displays reload prompt banner and clicking reload calls loadTableDesign again
    expect(wrapper.find('[data-testid="designer-schema-changed-banner"]').text()).toContain('表结构已被其他会话修改')
    expect(loadSpy).toHaveBeenCalledTimes(1)
    await wrapper.find('[data-testid="designer-reload-live-btn"]').trigger('click')
    await flushPromises()
    expect(loadSpy).toHaveBeenCalledTimes(2)
  })

  it('renders five-state DDLReportModal outcomes (succeeded, rolled_back, partial_applied, outcome_unknown) and marks affected BrowseTab stale + refreshes schemaStore', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    const conn = makeConn({
      id: 'pg-1',
      name: 'dev-pg',
      driver: EngineType.EnginePostgres,
      envColor: 'green',
      readOnly: false,
    })
    connStore.connections = [conn]
    connStore.activeMap['pg-1'] = makeConnectResult({
      connectionId: 'pg-1',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'public',
    })

    // Seed an open BrowseTab for "items"
    const browseTab = makeBrowseTab()
    wsStore.tabs.push(browseTab)

    const refreshSpy = vi.spyOn(schemaStore, 'refreshSchemaAfterDDL').mockResolvedValue({
      objects: 'refreshed',
      catalog: 'refreshed',
      current: () => ({ objects: 'refreshed', catalog: 'refreshed' }),
    })

    const modal = mount(DDLReportModal, { global: { stubs: { teleport: true } } })
    const snap = makeSnapshot()
    const epoch = connStore.getConnectionEpoch('pg-1')

    // 1. rolled_back -> browseTab stays clean, schema refresh skipped, modal renders rolled_back badge
    const rolledBackReport: MigrationReport = {
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      overallStatus: 'rolled_back',
      stepResults: [
        { index: 0, targets: ['items'], title: '重命名列', sql: 'ALTER TABLE "public"."items" RENAME COLUMN "price" TO "unit_price"', outcome: StepOutcome.StepRolledBack },
        { index: 1, targets: ['items'], title: '新增约束', sql: 'ALTER TABLE "public"."items" ADD CONSTRAINT chk CHECK (unit_price > 0)', outcome: StepOutcome.StepFailed, rawDbError: 'check constraint violated' },
      ],
      requireInspectDdl: false,
      succeededCount: 0,
      failedCount: 1,
      unknownCount: 0,
    }
    await wsStore.applyTableDesignResult('pg-1', 'app_db', 'public', {
      originalTable: 'items',
      newTable: 'items',
      report: rolledBackReport,
    })
    expect(browseTab.staleConnectionNotice).toBe('')
    expect(refreshSpy).not.toHaveBeenCalled()

    uiStore.openDdlReportModal({
      connectionId: 'pg-1',
      database: 'app_db',
      schema: 'public',
      report: rolledBackReport,
      targetSnapshot: snap,
      connEpoch: epoch,
      targetSummary: 'dev-pg · app_db · public · items',
    })
    await nextTick()
    expect(modal.text()).toContain('表结构变更执行报告')
    expect(modal.find('[data-testid="ddl-report-overall-badge"]').text()).toBe('已全部回滚')
    expect(modal.findAll('[data-testid="ddl-report-step"]').map((el) => el.attributes('data-outcome'))).toEqual([
      'rolled_back',
      'failed',
    ])

    // 2. partial_applied -> marks BrowseTab stale & refreshes schemaStore
    const partialReport: MigrationReport = {
      planAtomicity: DDLAtomicity.AtomicityNonAtomic,
      overallStatus: 'partial_applied',
      stepResults: [
        { index: 0, targets: ['items'], title: '新增列', sql: 'ALTER TABLE `items` ADD COLUMN `sku` VARCHAR(64)', outcome: StepOutcome.StepApplied },
        { index: 1, targets: ['items'], title: '创建唯一索引', sql: 'CREATE UNIQUE INDEX `idx_sku` ON `items`(`sku`)', outcome: StepOutcome.StepFailed, rawDbError: 'Duplicate entry' },
        { index: 2, targets: ['items'], title: '更新表注释', sql: 'ALTER TABLE `items` COMMENT = "x"', outcome: StepOutcome.StepNotRun },
      ],
      requireInspectDdl: false,
      succeededCount: 1,
      failedCount: 1,
      unknownCount: 0,
    }
    await wsStore.applyTableDesignResult('pg-1', 'app_db', 'public', {
      originalTable: 'items',
      newTable: 'items',
      report: partialReport,
    })
    expect(browseTab.staleConnectionNotice).toContain('结构已通过表设计器更新')
    expect(refreshSpy).toHaveBeenCalledTimes(1)

    uiStore.openDdlReportModal({
      connectionId: 'pg-1',
      database: 'app_db',
      schema: 'public',
      report: partialReport,
      targetSnapshot: snap,
      connEpoch: epoch,
      targetSummary: 'dev-pg · app_db · public · items',
    })
    await nextTick()
    expect(modal.find('[data-testid="ddl-report-overall-badge"]').text()).toBe('部分已生效')
    expect(modal.findAll('[data-testid="ddl-report-step"]').map((el) => el.attributes('data-outcome'))).toEqual([
      'applied',
      'failed',
      'not_run',
    ])

    // 3. outcome_unknown + requireInspectDdl -> shows designer DDL inspect note, NO cleanup verify buttons, marks BrowseTab stale
    browseTab.staleConnectionNotice = ''
    const unknownReport: MigrationReport = {
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      overallStatus: 'outcome_unknown',
      stepResults: [
        {
          index: 0,
          targets: ['items'],
          title: '提交变更',
          sql: 'ALTER TABLE "public"."items" ADD COLUMN "note" TEXT',
          outcome: StepOutcome.StepOutcomeUnknown,
          recoveryFact: 'verify_table_ddl',
          rawDbError: 'unexpected EOF after wire write',
        },
        {
          index: 1,
          targets: ['items'],
          title: '创建索引',
          sql: 'CREATE INDEX idx_note ON "public"."items"("note")',
          outcome: StepOutcome.StepNotRun,
        },
      ],
      requireInspectDdl: true,
      succeededCount: 0,
      failedCount: 0,
      unknownCount: 1,
    }
    await wsStore.applyTableDesignResult('pg-1', 'app_db', 'public', {
      originalTable: 'items',
      newTable: 'items',
      report: unknownReport,
    })
    expect(browseTab.staleConnectionNotice).toContain('结果未知')
    expect(refreshSpy).toHaveBeenCalledTimes(2)

    uiStore.openDdlReportModal({
      connectionId: 'pg-1',
      database: 'app_db',
      schema: 'public',
      report: unknownReport,
      targetSnapshot: snap,
      connEpoch: epoch,
      targetSummary: 'dev-pg · app_db · public · items',
    })
    await nextTick()
    expect(modal.find('[data-testid="ddl-report-overall-badge"]').text()).toBe('存在结果未知步骤')
    expect(modal.find('[data-testid="ddl-report-unknown-banner"]').exists()).toBe(true)
    expect(modal.find('[data-testid="ddl-verify-designer-note"]').exists()).toBe(true)
    expect(modal.find('[data-testid="ddl-verify-objects-btn"]').exists()).toBe(false)
    expect(modal.find('[data-testid="ddl-verify-table-data-btn"]').exists()).toBe(false)

    // 4. succeeded -> displays 全部生效 badge
    const succeededReport: MigrationReport = {
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      overallStatus: 'succeeded',
      stepResults: [
        { index: 0, targets: ['items'], title: '新增列', sql: 'ALTER TABLE "public"."items" ADD COLUMN "tag" TEXT', outcome: StepOutcome.StepApplied },
      ],
      requireInspectDdl: false,
      succeededCount: 1,
      failedCount: 0,
      unknownCount: 0,
    }
    uiStore.openDdlReportModal({
      connectionId: 'pg-1',
      database: 'app_db',
      schema: 'public',
      report: succeededReport,
      targetSnapshot: snap,
      connEpoch: epoch,
      targetSummary: 'dev-pg · app_db · public · items',
    })
    await nextTick()
    expect(modal.find('[data-testid="ddl-report-overall-badge"]').text()).toBe('全部生效')
  })

  it('wires Overview, Explorer, Browse entry points, reuses matching DesignerTab, renders dirty dot in App, and guards dirty tab close', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    const conn = makeConn({ id: 'pg-1', name: 'dev-pg', driver: EngineType.EnginePostgres, envColor: 'green' })
    connStore.connections = [conn]
    connStore.activeMap['pg-1'] = makeConnectResult({
      connectionId: 'pg-1',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'public',
    })
    schemaStore.databasesMap['pg-1'] = [{ name: 'app_db', isSystem: false }]
    schemaStore.schemasMap[schemaStore.dbKey('pg-1', 'app_db')] = ['public']
    schemaStore.objectsMap[schemaStore.objKey('pg-1', 'app_db', 'public')] = {
      tables: [{ database: 'app_db', schema: 'public', name: 'items', estimatedRows: 5 }],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }

    vi.spyOn(api, 'listConnections').mockResolvedValue([conn])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue(makeSchemaInfos(['public']))
    vi.spyOn(api, 'listTables').mockResolvedValue([
      { database: 'app_db', schema: 'public', name: 'items', estimatedRows: 5 },
    ])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    vi.spyOn(api, 'loadTableDesign').mockResolvedValue(makeAlterSpec())

    // 1. DatabaseOverviewView: 新建表 header button & 设计表 row button
    const overviewTab: OverviewTab = {
      id: 'ov-1',
      kind: 'overview',
      title: 'app_db.public',
      connectionId: 'pg-1',
      database: 'app_db',
      schema: 'public',
      activeSection: 'tables',
      searchQuery: '',
    }
    const ovWrapper = mount(DatabaseOverviewView, { props: { tab: overviewTab, active: true } })
    await flushPromises()

    await ovWrapper.find('[data-testid="overview-new-table-btn"]').trigger('click')
    await flushPromises()
    expect(wsStore.tabs).toHaveLength(1)
    expect(wsStore.tabs[0].kind).toBe('designer')
    expect(wsStore.tabs[0].kind === 'designer' && wsStore.tabs[0].mode).toBe('create')

    await ovWrapper.find('[data-testid="overview-row-design-items"]').trigger('click')
    await flushPromises()
    expect(wsStore.tabs).toHaveLength(2)
    const alterTab = wsStore.tabs[1]
    expect(alterTab.kind).toBe('designer')
    if (alterTab.kind === 'designer') {
      expect(alterTab.mode).toBe('alter')
      expect(alterTab.table).toBe('items')
    }

    // 2. TableBrowseView: 设计表 toolbar button reuses the exact same DesignerTab!
    const browseWrapper = mount(TableBrowseView, { props: { tab: makeBrowseTab(), active: true } })
    await flushPromises()
    await browseWrapper.find('[data-testid="browse-design-table-btn"]').trigger('click')
    await flushPromises()
    expect(wsStore.tabs).toHaveLength(2)
    expect(wsStore.activeTabId).toBe(alterTab.id)

    // 3. ExplorerSidebar: 新建表 on DB/Schema + 设计表 on table node & context menu
    const expWrapper = mount(ExplorerSidebar)
    await flushPromises()
    // Expand connection -> db (which auto-expands default schema "public" and loads tables)
    await expWrapper.find('[data-testid="explorer-conn-chevron"]').trigger('click')
    await flushPromises()
    expect(expWrapper.find('[data-testid="explorer-db-new-table-btn"]').exists()).toBe(true)
    await expWrapper.find('[data-testid="explorer-db-chevron"]').trigger('click')
    await flushPromises()
    expect(expWrapper.find('[data-testid="explorer-schema-new-table-btn"]').exists()).toBe(true)
    expect(expWrapper.find('[data-testid="explorer-table-design-btn"]').exists()).toBe(true)

    // Clicking 设计表 on table node reuses the existing alter DesignerTab
    await expWrapper.find('[data-testid="explorer-table-design-btn"]').trigger('click')
    await flushPromises()
    expect(wsStore.tabs).toHaveLength(2)
    expect(wsStore.activeTabId).toBe(alterTab.id)

    // 4. App.vue renders DesignerTab dirty dot upon real edit & closeTab guards dirty designer tab
    const appWrapper = mount(App)
    await flushPromises()
    expect(appWrapper.find('[data-testid="designer-tab-dirty-dot"]').exists()).toBe(false)
    await appWrapper
      .find(`#workspace-tabpanel-${alterTab.id} [data-testid="designer-table-name-input"]`)
      .setValue('items_v2')
    await nextTick()
    expect(appWrapper.find('[data-testid="designer-tab-dirty-dot"]').exists()).toBe(true)

    const confirmSpy = vi.spyOn(uiStore, 'requestConfirm').mockResolvedValueOnce(false).mockResolvedValueOnce(true)
    await wsStore.closeTab(alterTab.id, { confirmDirty: true })
    expect(confirmSpy).toHaveBeenCalledTimes(1)
    expect(wsStore.findDesignerTab(alterTab.id)).toBeDefined()

    await wsStore.closeTab(alterTab.id, { confirmDirty: true })
    expect(confirmSpy).toHaveBeenCalledTimes(2)
    expect(wsStore.findDesignerTab(alterTab.id)).toBeUndefined()
  })

  it('blocks apply on unsupportedReasons and prompts reload on ERR_PLAN_INVALIDATED', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()

    const conn = makeConn({ id: 'pg-2', name: 'dev-pg', driver: EngineType.EnginePostgres, envColor: 'green' })
    connStore.connections = [conn]
    connStore.activeMap['pg-2'] = makeConnectResult({
      connectionId: 'pg-2',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'public',
    })

    const loadSpy = vi.spyOn(api, 'loadTableDesign').mockResolvedValue(makeAlterSpec())
    vi.spyOn(api, 'previewTableDesign')
      .mockResolvedValueOnce({
        mode: 'alter',
        engine: EngineType.EnginePostgres,
        targetSnapshot: makeSnapshot({ connectionId: 'pg-2' }),
        planAtomicity: DDLAtomicity.AtomicityTransactional,
        requiresTableRebuild: false,
        steps: [],
        unsupportedReasons: ['暂不支持修改生成列表达式'],
        canApply: false,
        confirmTarget: 'dev-pg/app_db/public/items',
        originalFingerprint: 'fp-items-v1',
      })
      .mockResolvedValueOnce({
        mode: 'alter',
        engine: EngineType.EnginePostgres,
        targetSnapshot: makeSnapshot({ connectionId: 'pg-2' }),
        planAtomicity: DDLAtomicity.AtomicityTransactional,
        requiresTableRebuild: false,
        steps: [{ index: 0, title: '新增列', sql: 'ALTER TABLE "public"."items" ADD COLUMN "note" TEXT' }],
        unsupportedReasons: [],
        canApply: true,
        confirmTarget: 'dev-pg/app_db/public/items',
        originalFingerprint: 'fp-items-v1',
      })
    vi.spyOn(api, 'applyTableDesign').mockRejectedValueOnce({
      code: ErrorCode.ErrPlanInvalidated,
      message: '连接配置已更改，旧计划已失效',
      retrySafe: false,
    })

    const tab = await wsStore.openTableDesigner('pg-2', 'app_db', 'public', 'items')
    const wrapper = mount(TableDesignerView, { props: { tab: tab!, active: true } })
    await flushPromises()

    await wrapper.find('[data-testid="designer-tab-sql_preview"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="designer-plan-blockers"]').text()).toContain('暂不支持修改生成列表达式')
    expect((wrapper.find('[data-testid="designer-apply-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // Refresh preview -> second plan is valid; apply hits ERR_PLAN_INVALIDATED -> shows reload banner
    await wrapper.find('[data-testid="designer-refresh-preview-btn"]').trigger('click')
    await flushPromises()
    expect((wrapper.find('[data-testid="designer-apply-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    await wrapper.find('[data-testid="designer-apply-btn"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="designer-schema-changed-banner"]').text()).toContain('旧计划已失效')
    expect(loadSpy).toHaveBeenCalledTimes(1)
  })

  it('preserves empty originalName for newly added alter items, keeps originalName on renamed items, and preserves exact FK refColumns containing commas', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()

    const conn = makeConn({ id: 'pg-alt', name: 'dev-pg', driver: EngineType.EnginePostgres, envColor: 'green' })
    connStore.connections = [conn]
    connStore.activeMap['pg-alt'] = makeConnectResult({
      connectionId: 'pg-alt',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'public',
    })

    vi.spyOn(api, 'loadTableDesign').mockResolvedValue(makeAlterSpec())
    const previewSpy = vi.spyOn(api, 'previewTableDesign').mockResolvedValue({
      mode: 'alter',
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: 'pg-alt' }),
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      requiresTableRebuild: false,
      steps: [{ index: 0, title: '修改表', sql: 'ALTER TABLE "public"."items" RENAME COLUMN "price" TO "unit_price"' }],
      canApply: true,
      confirmTarget: 'dev-pg/app_db/public/items',
      originalFingerprint: 'fp-items-v1',
    })

    const tab = await wsStore.openTableDesigner('pg-alt', 'app_db', 'public', 'items')
    const wrapper = mount(TableDesignerView, { props: { tab: tab!, active: true } })
    await flushPromises()

    // Rename existing column "price" -> "unit_price" and add a brand-new column "sku"
    await wrapper.find('[data-testid="designer-col-name-1"]').setValue('unit_price')
    await wrapper.find('[data-testid="designer-add-column-btn"]').trigger('click')
    await wrapper.find('[data-testid="designer-col-name-3"]').setValue('sku')

    // Add a brand-new index in alter mode
    await wrapper.find('[data-testid="designer-tab-indexes"]').trigger('click')
    await wrapper.find('[data-testid="designer-add-index-btn"]').trigger('click')
    await wrapper.find('[data-testid="designer-idx-name-1"]').setValue('idx_items_sku')
    await wrapper.find('[data-testid="designer-idx-add-col-1"]').setValue('sku')

    // Add a brand-new composite FK preserving exact identifier containing comma ("region,id") and column order
    await wrapper.find('[data-testid="designer-tab-foreign_keys"]').trigger('click')
    await wrapper.find('[data-testid="designer-add-fk-btn"]').trigger('click')
    await wrapper.find('[data-testid="designer-fk-name-0"]').setValue('fk_items_parent')
    await wrapper.find('[data-testid="designer-fk-local-col-select-0"]').setValue('id')
    await wrapper.find('[data-testid="designer-fk-local-col-select-0"]').setValue('sku')
    await wrapper.find('[data-testid="designer-fk-ref-table-0"]').setValue('parents')
    const refColInput = wrapper.find('[data-testid="designer-fk-ref-col-input-0"]')
    await refColInput.setValue('region,id')
    await wrapper.find('[data-testid="designer-fk-ref-col-add-0"]').trigger('click')
    await refColInput.setValue('tenant_id')
    await refColInput.trigger('keydown', { key: 'Enter' })
    await nextTick()
    expect(wrapper.find('[data-testid="designer-fk-ref-col-chip-0-0"]').text()).toContain('region,id')
    expect(wrapper.find('[data-testid="designer-fk-ref-col-chip-0-1"]').text()).toContain('tenant_id')

    // Add a brand-new CHECK constraint in alter mode
    await wrapper.find('[data-testid="designer-tab-checks"]').trigger('click')
    await wrapper.find('[data-testid="designer-add-check-btn"]').trigger('click')
    await wrapper.find('[data-testid="designer-check-name-1"]').setValue('chk_sku_len')
    await wrapper.find('[data-testid="designer-check-expr-1"]').setValue("length(sku) > 0")

    // Trigger preview and inspect exact payload sent to backend
    await wrapper.find('[data-testid="designer-tab-sql_preview"]').trigger('click')
    await flushPromises()

    expect(previewSpy).toHaveBeenCalledTimes(1)
    const sentDraft = previewSpy.mock.calls[0][0].draft
    expect(sentDraft.columns?.[1]).toMatchObject({ originalName: 'price', name: 'unit_price' })
    expect(sentDraft.columns?.[3]).toMatchObject({ originalName: '', name: 'sku' })
    expect(sentDraft.indexes?.[0]).toMatchObject({ originalName: 'idx_items_price', name: 'idx_items_price' })
    expect(sentDraft.indexes?.[1]).toMatchObject({ originalName: '', name: 'idx_items_sku' })
    expect(sentDraft.foreignKeys?.[0]).toMatchObject({
      originalName: '',
      name: 'fk_items_parent',
      refColumns: ['region,id', 'tenant_id'],
    })
    expect(sentDraft.checks?.[0]).toMatchObject({ originalName: 'chk_items_price', name: 'chk_items_price' })
    expect(sentDraft.checks?.[1]).toMatchObject({ originalName: '', name: 'chk_sku_len' })
  })

  it('invalidates consumed plan immediately on CREATE success when reload fails, retains per-tab report for reopening, and copies multi-step SQL with semicolons', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()
    const schemaStore = useSchemaStore()

    const conn = makeConn({ id: 'pg-cr', name: 'dev-pg', driver: EngineType.EnginePostgres, envColor: 'green' })
    connStore.connections = [conn]
    connStore.activeMap['pg-cr'] = makeConnectResult({
      connectionId: 'pg-cr',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'public',
    })

    vi.spyOn(schemaStore, 'refreshSchemaAfterDDL').mockResolvedValue({
      objects: 'refreshed',
      catalog: 'refreshed',
      current: () => ({ objects: 'refreshed', catalog: 'refreshed' }),
    })
    vi.spyOn(api, 'previewTableDesign').mockResolvedValue({
      mode: 'create',
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: 'pg-cr' }),
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      requiresTableRebuild: false,
      steps: [
        { index: 0, title: '建表', sql: 'CREATE TABLE "public"."widgets" ("id" BIGINT PRIMARY KEY)' },
        { index: 1, title: '建索引', sql: 'CREATE INDEX idx_w ON "public"."widgets"("id");' },
      ],
      canApply: true,
      confirmTarget: 'dev-pg/app_db/public/widgets',
    })
    const copySpy = vi.spyOn(clipboard, 'copyToClipboard').mockResolvedValue(true)
    const report: MigrationReport = {
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      overallStatus: 'succeeded',
      stepResults: [
        { index: 0, targets: ['widgets'], title: '建表', sql: 'CREATE TABLE ...', outcome: StepOutcome.StepApplied },
      ],
      requireInspectDdl: false,
      succeededCount: 1,
      failedCount: 0,
      unknownCount: 0,
    }
    vi.spyOn(api, 'applyTableDesign').mockResolvedValue(report)
    const loadSpy = vi
      .spyOn(api, 'loadTableDesign')
      .mockRejectedValueOnce({ code: ErrorCode.ErrConnectionFailed, message: 'reload failed', retrySafe: true })
      .mockResolvedValueOnce(makeAlterSpec({ table: 'widgets', fingerprint: 'fp-widgets-1' }))

    const tab = await wsStore.openTableDesigner('pg-cr', 'app_db', 'public', '')
    const wrapper = mount(TableDesignerView, { props: { tab: tab!, active: true } })
    await flushPromises()

    await wrapper.find('[data-testid="designer-table-name-input"]').setValue('widgets')
    await wrapper.find('[data-testid="designer-tab-sql_preview"]').trigger('click')
    await flushPromises()

    // Copy multi-step SQL terminates step 0 with ';' and avoids doubling ';' on step 1
    await wrapper.find('[data-testid="designer-copy-sql-btn"]').trigger('click')
    await flushPromises()
    expect(copySpy).toHaveBeenCalledWith(
      'CREATE TABLE "public"."widgets" ("id" BIGINT PRIMARY KEY);\n\nCREATE INDEX idx_w ON "public"."widgets"("id");',
    )

    // Apply succeeds, but post-create loadTableDesign fails -> consumed plan MUST be invalidated and Apply disabled
    await wrapper.find('[data-testid="designer-apply-btn"]').trigger('click')
    await flushPromises()
    expect(tab!.mode).toBe('alter')
    expect(tab!.table).toBe('widgets')
    expect(wrapper.findAll('[data-testid="designer-plan-step"]')).toHaveLength(0)
    expect((wrapper.find('[data-testid="designer-apply-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // Simulate another tab closing/replacing the shared DDLReportModal -> per-tab reopen button restores exact report
    uiStore.closeDdlReportModal()
    expect(uiStore.ddlReportModal).toBeNull()
    await wrapper.find('[data-testid="designer-reopen-report-btn"]').trigger('click')
    expect(uiStore.ddlReportModal?.report).toEqual(report)
    expect(uiStore.ddlReportModal?.targetSummary).toContain('widgets')

    // Reload succeeds -> live spec loaded cleanly
    await wrapper.find('[data-testid="designer-reload-live-btn"]').trigger('click')
    await flushPromises()
    expect(loadSpy).toHaveBeenCalledTimes(2)
  })

  it('keeps outcome_unknown locked across loadPreview and supports CREATE verification without resetting draft', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()
    const schemaStore = useSchemaStore()

    const conn = makeConn({ id: 'pg-unk', name: 'dev-pg', driver: EngineType.EnginePostgres, envColor: 'green' })
    connStore.connections = [conn]
    connStore.activeMap['pg-unk'] = makeConnectResult({
      connectionId: 'pg-unk',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'public',
    })
    vi.spyOn(schemaStore, 'refreshSchemaAfterDDL').mockResolvedValue({
      objects: 'refreshed',
      catalog: 'refreshed',
      current: () => ({ objects: 'refreshed', catalog: 'refreshed' }),
    })

    const planResp: TableDesignPlan = {
      mode: 'create',
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: 'pg-unk' }),
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      requiresTableRebuild: false,
      steps: [{ index: 0, title: '建表', sql: 'CREATE TABLE "public"."draft_orders" ("id" BIGINT PRIMARY KEY)' }],
      canApply: true,
      confirmTarget: 'dev-pg/app_db/public/draft_orders',
    }
    vi.spyOn(api, 'previewTableDesign').mockResolvedValue(planResp)
    vi.spyOn(api, 'applyTableDesign').mockResolvedValue({
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      overallStatus: 'outcome_unknown',
      stepResults: [
        {
          index: 0,
          targets: ['draft_orders'],
          title: '建表',
          sql: 'CREATE TABLE "public"."draft_orders" ("id" BIGINT PRIMARY KEY)',
          outcome: StepOutcome.StepOutcomeUnknown,
          recoveryFact: 'verify_table_ddl',
          rawDbError: 'EOF after COMMIT write',
        },
      ],
      requireInspectDdl: true,
      succeededCount: 0,
      failedCount: 0,
      unknownCount: 1,
    })
    const loadSpy = vi.spyOn(api, 'loadTableDesign').mockRejectedValueOnce({
      code: ErrorCode.ErrNotFound,
      message: 'table draft_orders not found',
      retrySafe: true,
    })

    const tab = await wsStore.openTableDesigner('pg-unk', 'app_db', 'public', '')
    const wrapper = mount(TableDesignerView, { props: { tab: tab!, active: true } })
    await flushPromises()

    await wrapper.find('[data-testid="designer-table-name-input"]').setValue('draft_orders')
    await wrapper.find('[data-testid="designer-tab-sql_preview"]').trigger('click')
    await flushPromises()
    await wrapper.find('[data-testid="designer-apply-btn"]').trigger('click')
    await flushPromises()

    // Persistent outcome_unknown banner locks Apply even after refreshing preview!
    expect(wrapper.find('[data-testid="designer-unknown-outcome-banner"]').exists()).toBe(true)
    await wrapper.find('[data-testid="designer-refresh-preview-btn"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="designer-unknown-outcome-banner"]').exists()).toBe(true)
    expect((wrapper.find('[data-testid="designer-apply-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    expect((wrapper.find('[data-testid="designer-unknown-ack-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // Reopen report button inside unknown banner works
    uiStore.closeDdlReportModal()
    await wrapper.find('[data-testid="designer-unknown-view-report-btn"]').trigger('click')
    expect(uiStore.ddlReportModal?.report.overallStatus).toBe('outcome_unknown')

    // Verify target inspects attemptedTable "draft_orders" -> ErrNotFound keeps create draft intact & unlocks ack!
    await wrapper.find('[data-testid="designer-unknown-verify-btn"]').trigger('click')
    await flushPromises()
    expect(loadSpy).toHaveBeenCalledWith('pg-unk', 'app_db', 'public', 'draft_orders')
    expect((wrapper.find('[data-testid="designer-table-name-input"]').element as HTMLInputElement).value).toBe('draft_orders')
    expect(wrapper.find('[data-testid="designer-unknown-inspect-msg"]').text()).toContain('未找到表')
    expect((wrapper.find('[data-testid="designer-unknown-ack-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    // Explicit acknowledgment clears lock so fresh preview can be applied
    await wrapper.find('[data-testid="designer-unknown-ack-btn"]').trigger('click')
    await nextTick()
    expect(wrapper.find('[data-testid="designer-unknown-outcome-banner"]').exists()).toBe(false)
    expect((wrapper.find('[data-testid="designer-apply-btn"]').element as HTMLButtonElement).disabled).toBe(false)
  })

  it('rejects stale preview after connection epoch change, confirms before discarding dirty draft from recovery banner, and locks chip controls during loadingSpec', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    const conn = makeConn({ id: 'pg-race', name: 'dev-pg', driver: EngineType.EnginePostgres, envColor: 'green' })
    connStore.connections = [conn]
    connStore.activeMap['pg-race'] = makeConnectResult({
      connectionId: 'pg-race',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'public',
    })

    let resolveReload!: (spec: TableDesignSpec) => void
    const loadSpy = vi
      .spyOn(api, 'loadTableDesign')
      .mockResolvedValueOnce(makeAlterSpec())
      .mockImplementationOnce(
        () =>
          new Promise<TableDesignSpec>((resolve) => {
            resolveReload = resolve
          }),
      )

    let resolveStalePreview!: (plan: TableDesignPlan) => void
    vi.spyOn(api, 'previewTableDesign')
      .mockImplementationOnce(
        () =>
          new Promise<TableDesignPlan>((resolve) => {
            resolveStalePreview = resolve
          }),
      )
      .mockRejectedValueOnce({
        code: ErrorCode.ErrSchemaChanged,
        message: '表结构已变更',
        retrySafe: false,
      })

    const tab = await wsStore.openTableDesigner('pg-race', 'app_db', 'public', 'items')
    const wrapper = mount(TableDesignerView, { props: { tab: tab!, active: true } })
    await flushPromises()

    // Start preview on epoch 0, then simulate connection epoch change (e.g. saveConnection) before response resolves
    await wrapper.find('[data-testid="designer-tab-sql_preview"]').trigger('click')
    await nextTick()
    const epochBefore = connStore.getConnectionEpoch('pg-race')
    vi.spyOn(api, 'saveConnection').mockResolvedValue(conn)
    vi.spyOn(api, 'listConnections').mockResolvedValue([conn])
    await connStore.saveConnection({
      id: 'pg-race',
      name: 'dev-pg',
      driver: EngineType.EnginePostgres,
      envColor: 'green',
      readOnly: false,
      params: conn.params,
      updatePassword: false,
    })
    expect(connStore.getConnectionEpoch('pg-race')).toBeGreaterThan(epochBefore)

    // Stale preview resolves -> MUST be rejected (no steps rendered, loadedConnEpoch stays stale)
    resolveStalePreview({
      mode: 'alter',
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: 'pg-race' }),
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      requiresTableRebuild: false,
      steps: [{ index: 0, title: '过时步骤', sql: 'ALTER TABLE stale' }],
      canApply: true,
      confirmTarget: 'dev-pg/app_db/public/items',
      originalFingerprint: 'fp-items-v1',
    })
    await flushPromises()
    expect(wrapper.findAll('[data-testid="designer-plan-step"]')).toHaveLength(0)
    expect(tab!.loadedConnEpoch).toBe(epochBefore)

    // Make draft dirty and trigger recovery reload -> canceling confirm keeps banner and skips loadTableDesign
    await wrapper.find('[data-testid="designer-tab-columns"]').trigger('click')
    await wrapper.find('[data-testid="designer-col-name-1"]').setValue('price_dirty')
    expect(tab!.dirty).toBe(true)

    const confirmSpy = vi.spyOn(uiStore, 'requestConfirm').mockResolvedValueOnce(false).mockResolvedValueOnce(true)
    await wrapper.find('[data-testid="designer-reload-live-btn"]').trigger('click')
    await flushPromises()
    expect(confirmSpy).toHaveBeenCalledTimes(1)
    expect(loadSpy).toHaveBeenCalledTimes(1)
    expect(wrapper.find('[data-testid="designer-schema-changed-banner"]').exists()).toBe(true)

    // Confirm reload -> enters loadingSpec; verify index column chip remove button is disabled while loading!
    const reloadPromise = wrapper.find('[data-testid="designer-reload-live-btn"]').trigger('click')
    await nextTick()
    await wrapper.find('[data-testid="designer-tab-indexes"]').trigger('click')
    await nextTick()
    expect((wrapper.find('[data-testid="designer-idx-col-remove-0-0"]').element as HTMLButtonElement).disabled).toBe(true)

    resolveReload(makeAlterSpec({ fingerprint: 'fp-items-v2' }))
    await reloadPromise
    await flushPromises()
    expect(loadSpy).toHaveBeenCalledTimes(2)
    expect((wrapper.find('[data-testid="designer-idx-col-remove-0-0"]').element as HTMLButtonElement).disabled).toBe(false)
  })

  it('preserves exact catalog table names with spaces, loads DB schemas for DB-level New Table, blocks disconnect during in-flight Apply, and hides 设计表 on view browse', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    const conn = makeConn({ id: 'pg-edge', name: 'dev-pg', driver: EngineType.EnginePostgres, envColor: 'green' })
    connStore.connections = [conn]
    connStore.activeMap['pg-edge'] = makeConnectResult({
      connectionId: 'pg-edge',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'other_db_schema',
    })
    schemaStore.databasesMap['pg-edge'] = [
      { name: 'app_db', isSystem: false },
      { name: 'analytics_db', isSystem: false },
    ]

    // 1. Exact table name with leading space preserved verbatim
    const loadDesignSpy = vi.spyOn(api, 'loadTableDesign').mockResolvedValue(makeAlterSpec({ table: ' items' }))
    const spacedTab = await wsStore.openTableDesigner('pg-edge', 'app_db', 'public', ' items')
    expect(spacedTab?.mode).toBe('alter')
    expect(spacedTab?.table).toBe(' items')
    mount(TableDesignerView, { props: { tab: spacedTab!, active: true } })
    await flushPromises()
    expect(loadDesignSpy).toHaveBeenCalledWith('pg-edge', 'app_db', 'public', ' items')

    // 2. DB-level New Table loads schemas for target DB (NEVER falling back to connection-wide currentSchema!)
    const listSchemasSpy = vi
      .spyOn(api, 'listSchemaInfos')
      .mockResolvedValueOnce(makeSchemaInfos(['reporting']))
      .mockResolvedValueOnce([])
    const dbNewTab = await wsStore.openTableDesigner('pg-edge', 'analytics_db', '', '')
    expect(listSchemasSpy).toHaveBeenCalledWith('pg-edge', 'analytics_db')
    expect(dbNewTab?.mode).toBe('create')
    expect(dbNewTab?.schema).toBe('reporting')

    // When target DB has no schemas at all, returns null without falling back to "other_db_schema"
    const emptySchemaTab = await wsStore.openTableDesigner('pg-edge', 'empty_db', '', '')
    expect(emptySchemaTab).toBeNull()

    // 3. Disconnect blocked when designer Apply starts during confirmation OR during closeTabsByConnection
    const discSpy = vi.spyOn(api, 'disconnect').mockResolvedValue()
    wsStore.setDesignerTabState(spacedTab!.id, { dirty: true, applying: false })
    let resolveConfirm!: (ok: boolean) => void
    vi.spyOn(uiStore, 'requestConfirm').mockImplementationOnce(
      () =>
        new Promise<boolean>((resolve) => {
          resolveConfirm = resolve
        }),
    )
    const expWrapper = mount(ExplorerSidebar)
    await flushPromises()
    const discClick = expWrapper.find('[title="断开连接"]').trigger('click')
    await nextTick()
    // Apply starts while disconnect confirm dialog is awaiting
    wsStore.setDesignerTabState(spacedTab!.id, { applying: true })
    resolveConfirm(true)
    await discClick
    await flushPromises()
    expect(discSpy).not.toHaveBeenCalled()
    expect(connStore.activeMap['pg-edge']).toBeDefined()
    expect(schemaStore.databasesMap['pg-edge']).toHaveLength(2)

    // Direct connStore.disconnect with beforeClose returning false keeps activeMap, schema cache, and epoch intact!
    wsStore.setDesignerTabState(spacedTab!.id, { applying: false })
    const epochBeforeVeto = connStore.getConnectionEpoch('pg-edge')
    const vetoBeforeClose = vi.fn().mockResolvedValue(false)
    const directRes = await connStore.disconnect('pg-edge', {
      beforeClose: vetoBeforeClose,
    })
    expect(directRes).toBe(false)
    expect(vetoBeforeClose).toHaveBeenCalledTimes(1)
    expect(discSpy).not.toHaveBeenCalled()
    expect(connStore.activeMap['pg-edge']).toBeDefined()
    expect(schemaStore.databasesMap['pg-edge']).toHaveLength(2)
    expect(connStore.getConnectionEpoch('pg-edge')).toBe(epochBeforeVeto)

    // Direct connStore.deleteConnection with beforeDelete returning false also preserves activeMap, cache, and epoch
    const delSpy = vi.spyOn(api, 'deleteConnection').mockResolvedValue()
    const vetoBeforeDelete = vi.fn().mockResolvedValue(false)
    const directDelRes = await connStore.deleteConnection('pg-edge', {
      beforeDelete: vetoBeforeDelete,
    })
    expect(directDelRes).toBe(false)
    expect(vetoBeforeDelete).toHaveBeenCalledTimes(1)
    expect(delSpy).not.toHaveBeenCalled()
    expect(connStore.activeMap['pg-edge']).toBeDefined()
    expect(schemaStore.databasesMap['pg-edge']).toHaveLength(2)
    expect(connStore.getConnectionEpoch('pg-edge')).toBe(epochBeforeVeto)

    // 4. Browsing a view / materialized view hides [设计表] in TableBrowseView while keeping 结构 / DDL
    const viewBrowseTab = makeBrowseTab({
      id: 'browse-view-1',
      connectionId: 'pg-edge',
      table: 'v_items',
      objectKind: 'view',
    })
    const viewBrowseWrapper = mount(TableBrowseView, { props: { tab: viewBrowseTab, active: true } })
    await flushPromises()
    expect(viewBrowseWrapper.find('[data-testid="browse-design-table-btn"]').exists()).toBe(false)
    expect(viewBrowseWrapper.text()).toContain('结构 / DDL')
  })

  it('preserves primaryKeyTableLevel and keeps index prefixLengths 1:1 aligned when removing and adding index columns', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()

    const conn = makeConn({ id: 'mysql-pfx', name: 'dev-mysql', driver: EngineType.EngineMySQL, envColor: 'green' })
    connStore.connections = [conn]
    connStore.activeMap['mysql-pfx'] = makeConnectResult({
      connectionId: 'mysql-pfx',
      detectedType: EngineType.EngineMySQL,
      currentDb: 'shop',
      capabilities: {
        ...makeConnectResult().capabilities,
        hasSchemas: false,
        supportsSequences: false,
      },
    })

    const spec: TableDesignSpec = {
      database: 'shop',
      schema: '',
      table: 'articles',
      dialect: EngineType.EngineMySQL,
      engine: 'InnoDB',
      charset: 'utf8mb4',
      collation: 'utf8mb4_0900_ai_ci',
      columns: [
        {
          originalName: 'id',
          name: 'id',
          dataType: 'BIGINT',
          nullable: false,
          primaryKey: true,
          primaryKeyOrdinal: 1,
          primaryKeyDesc: true,
          primaryKeyTableLevel: true,
          autoIncrement: false,
          isGenerated: false,
          generatedStored: false,
        },
        {
          originalName: 'title',
          name: 'title',
          dataType: 'VARCHAR(255)',
          nullable: false,
          primaryKey: false,
          autoIncrement: false,
          isGenerated: false,
          generatedStored: false,
        },
        {
          originalName: 'body',
          name: 'body',
          dataType: 'TEXT',
          nullable: true,
          primaryKey: false,
          autoIncrement: false,
          isGenerated: false,
          generatedStored: false,
        },
        {
          originalName: 'slug',
          name: 'slug',
          dataType: 'VARCHAR(64)',
          nullable: true,
          primaryKey: false,
          autoIncrement: false,
          isGenerated: false,
          generatedStored: false,
        },
      ],
      indexes: [
        {
          originalName: 'idx_title_body',
          name: 'idx_title_body',
          unique: false,
          method: 'BTREE',
          columns: ['title', 'body'],
          prefixLengths: [16, 32],
          isPrimary: false,
          isExpression: false,
        },
      ],
      foreignKeys: [],
      checks: [],
      fingerprint: 'fp-articles-v1',
      readOnly: false,
    }

    vi.spyOn(api, 'loadTableDesign').mockResolvedValue(spec)
    const previewSpy = vi.spyOn(api, 'previewTableDesign').mockResolvedValue({
      mode: 'alter',
      engine: EngineType.EngineMySQL,
      targetSnapshot: makeSnapshot({
        connectionId: 'mysql-pfx',
        engine: EngineType.EngineMySQL,
        database: 'shop',
        schema: '',
      }),
      planAtomicity: DDLAtomicity.AtomicitySingleStmt,
      requiresTableRebuild: false,
      steps: [{ index: 0, title: '重建索引', sql: 'ALTER TABLE `articles` DROP INDEX `idx_title_body`' }],
      canApply: true,
      confirmTarget: 'dev-mysql/shop/articles',
      originalFingerprint: 'fp-articles-v1',
    })

    const tab = await wsStore.openTableDesigner('mysql-pfx', 'shop', '', 'articles')
    const wrapper = mount(TableDesignerView, { props: { tab: tab!, active: true } })
    await flushPromises()

    // Remove first column ("title", idx 0) -> prefixLengths splices 16, leaving [32] aligned with ["body"]
    await wrapper.find('[data-testid="designer-tab-indexes"]').trigger('click')
    await wrapper.find('[data-testid="designer-idx-col-remove-0-0"]').trigger('click')
    await nextTick()

    // Add "slug" -> prefixLengths appends 0 so ["body", "slug"] stays 1:1 aligned with [32, 0]
    await wrapper.find('[data-testid="designer-idx-add-col-0"]').setValue('slug')
    await nextTick()

    await wrapper.find('[data-testid="designer-tab-sql_preview"]').trigger('click')
    await flushPromises()

    expect(previewSpy).toHaveBeenCalledTimes(1)
    const sentDraft = previewSpy.mock.calls[0][0].draft
    expect(sentDraft.columns?.[0]?.primaryKeyDesc).toBe(true)
    expect(sentDraft.columns?.[0]?.primaryKeyTableLevel).toBe(true)
    expect(sentDraft.indexes?.[0]?.columns).toEqual(['body', 'slug'])
    expect(sentDraft.indexes?.[0]?.prefixLengths).toEqual([32, 0])
  })

  it('blocks unknown-outcome auto-verify and ack after target switch even if preview refreshes epoch, and preserves lock on rename fallback cancel or error', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()
    const schemaStore = useSchemaStore()

    vi.spyOn(schemaStore, 'refreshSchemaAfterDDL').mockResolvedValue({
      objects: 'refreshed',
      catalog: 'refreshed',
      current: () => ({ objects: 'refreshed', catalog: 'refreshed' }),
    })

    // Part A: Host A -> outcome_unknown -> edit connection to Host B -> refresh preview (updates loadedConnEpoch)
    const connA = makeConn({
      id: 'pg-unk-target',
      name: 'dev-pg',
      driver: EngineType.EnginePostgres,
      envColor: 'green',
      params: {
        host: 'db-a.internal',
        port: 5432,
        username: 'postgres',
        defaultDatabase: 'app_db',
        tls: { mode: 'disable' },
      },
      updatedAt: 100,
    })
    const connB = makeConn({
      ...connA,
      params: { ...connA.params, host: 'db-b.internal' },
      updatedAt: 200,
    })
    connStore.connections = [connA]
    connStore.activeMap['pg-unk-target'] = makeConnectResult({
      connectionId: 'pg-unk-target',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'public',
    })

    vi.spyOn(api, 'previewTableDesign')
      .mockResolvedValueOnce({
        mode: 'create',
        engine: EngineType.EnginePostgres,
        targetSnapshot: makeSnapshot({
          connectionId: 'pg-unk-target',
          configVersion: 1,
          host: 'db-a.internal',
          port: 5432,
        }),
        planAtomicity: DDLAtomicity.AtomicityTransactional,
        requiresTableRebuild: false,
        steps: [{ index: 0, title: '建表', sql: 'CREATE TABLE "public"."orders_a" ("id" BIGINT PRIMARY KEY)' }],
        canApply: true,
        confirmTarget: 'dev-pg/app_db/public/orders_a',
      })
      .mockResolvedValueOnce({
        mode: 'create',
        engine: EngineType.EnginePostgres,
        targetSnapshot: makeSnapshot({
          connectionId: 'pg-unk-target',
          configVersion: 2,
          host: 'db-b.internal',
          port: 5432,
        }),
        planAtomicity: DDLAtomicity.AtomicityTransactional,
        requiresTableRebuild: false,
        steps: [{ index: 0, title: '建表', sql: 'CREATE TABLE "public"."orders_a" ("id" BIGINT PRIMARY KEY)' }],
        canApply: true,
        confirmTarget: 'dev-pg/app_db/public/orders_a',
      })
    vi.spyOn(api, 'applyTableDesign').mockResolvedValueOnce({
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      overallStatus: 'outcome_unknown',
      stepResults: [
        {
          index: 0,
          targets: ['orders_a'],
          title: '建表',
          sql: 'CREATE TABLE "public"."orders_a" ("id" BIGINT PRIMARY KEY)',
          outcome: StepOutcome.StepOutcomeUnknown,
          recoveryFact: 'verify_table_ddl',
        },
      ],
      requireInspectDdl: true,
      succeededCount: 0,
      failedCount: 0,
      unknownCount: 1,
    })
    const loadSpyA = vi.spyOn(api, 'loadTableDesign')

    const tabA = await wsStore.openTableDesigner('pg-unk-target', 'app_db', 'public', '')
    const wrapperA = mount(TableDesignerView, { props: { tab: tabA!, active: true } })
    await flushPromises()
    await wrapperA.find('[data-testid="designer-table-name-input"]').setValue('orders_a')
    await wrapperA.find('[data-testid="designer-tab-sql_preview"]').trigger('click')
    await flushPromises()
    await wrapperA.find('[data-testid="designer-apply-btn"]').trigger('click')
    await flushPromises()

    // Switch connection to Host B and refresh preview (which updates tabA.loadedConnEpoch to the new epoch!)
    vi.spyOn(api, 'saveConnection').mockResolvedValueOnce(connB)
    vi.spyOn(api, 'listConnections').mockResolvedValueOnce([connB])
    await connStore.saveConnection({
      id: connB.id,
      name: connB.name,
      driver: connB.driver,
      envColor: connB.envColor,
      readOnly: connB.readOnly,
      params: connB.params,
      updatePassword: false,
    })
    await wrapperA.find('[data-testid="designer-refresh-preview-btn"]').trigger('click')
    await flushPromises()

    expect(tabA!.loadedConnEpoch).toBe(connStore.getConnectionEpoch('pg-unk-target'))
    // Even though loadedConnEpoch was refreshed by Host B preview, Host A unknown gate MUST block verify & ack!
    expect(wrapperA.find('[data-testid="designer-unknown-verify-btn"]').exists()).toBe(false)
    expect(wrapperA.find('[data-testid="designer-unknown-target-mismatch-msg"]').exists()).toBe(true)
    expect((wrapperA.find('[data-testid="designer-unknown-ack-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    expect((wrapperA.find('[data-testid="designer-apply-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    expect(loadSpyA).not.toHaveBeenCalled()

    // Original Host A report stays accessible
    uiStore.closeDdlReportModal()
    await wrapperA.find('[data-testid="designer-unknown-view-report-btn"]').trigger('click')
    expect(uiStore.ddlReportModal?.targetSnapshot?.host).toBe('db-a.internal')

    // Part B: Rename recovery fallback canceled (SSH cancel) or errored retains recovery lock until fallback succeeds
    const connRen = makeConn({ id: 'pg-ren', name: 'dev-pg', driver: EngineType.EnginePostgres, envColor: 'green' })
    connStore.connections.push(connRen)
    connStore.activeMap['pg-ren'] = makeConnectResult({
      connectionId: 'pg-ren',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'public',
    })

    loadSpyA.mockReset()
    loadSpyA
      .mockResolvedValueOnce(makeAlterSpec({ table: 'items' }))
      // Attempt 1: renamed table missing -> fallback original table hits SSH auth prompt -> user cancels!
      .mockRejectedValueOnce({ code: ErrorCode.ErrNotFound, message: 'items_v2 not found', retrySafe: true })
      .mockRejectedValueOnce({
        code: ErrorCode.ErrAuthFailed,
        message: 'SSH password required',
        retrySafe: true,
        sshAuthPrompt: { hostPort: 'bastion:22', username: 'ops', authMethod: 'password' },
      })
      // Attempt 2: renamed table missing -> fallback original table hits permission error!
      .mockRejectedValueOnce({ code: ErrorCode.ErrNotFound, message: 'items_v2 not found', retrySafe: true })
      .mockRejectedValueOnce({ code: ErrorCode.ErrAuthFailed, message: 'permission denied for items', retrySafe: false })
      // Attempt 3: renamed table missing -> fallback original table succeeds!
      .mockRejectedValueOnce({ code: ErrorCode.ErrNotFound, message: 'items_v2 not found', retrySafe: true })
      .mockResolvedValueOnce(makeAlterSpec({ table: 'items', fingerprint: 'fp-items-reloaded' }))

    vi.spyOn(uiStore, 'requestSSHSecret').mockResolvedValueOnce(null)
    vi.spyOn(api, 'previewTableDesign').mockResolvedValueOnce({
      mode: 'alter',
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({ connectionId: 'pg-ren' }),
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      requiresTableRebuild: false,
      steps: [{ index: 0, title: '重命名表', sql: 'ALTER TABLE "public"."items" RENAME TO "items_v2"' }],
      canApply: true,
      confirmTarget: 'dev-pg/app_db/public/items_v2',
      originalFingerprint: 'fp-items-v1',
    })
    vi.spyOn(api, 'applyTableDesign').mockResolvedValueOnce({
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      overallStatus: 'outcome_unknown',
      stepResults: [
        {
          index: 0,
          targets: ['items_v2'],
          title: '重命名表',
          sql: 'ALTER TABLE "public"."items" RENAME TO "items_v2"',
          outcome: StepOutcome.StepOutcomeUnknown,
          recoveryFact: 'verify_table_ddl',
        },
      ],
      requireInspectDdl: true,
      succeededCount: 0,
      failedCount: 0,
      unknownCount: 1,
    })

    const tabRen = await wsStore.openTableDesigner('pg-ren', 'app_db', 'public', 'items')
    const wrapperRen = mount(TableDesignerView, { props: { tab: tabRen!, active: true } })
    await flushPromises()
    await wrapperRen.find('[data-testid="designer-table-name-input"]').setValue('items_v2')
    await wrapperRen.find('[data-testid="designer-tab-sql_preview"]').trigger('click')
    await flushPromises()
    await wrapperRen.find('[data-testid="designer-apply-btn"]').trigger('click')
    await flushPromises()

    // Attempt 1 (fallback canceled): recovery lock stays active and ack remains disabled!
    await wrapperRen.find('[data-testid="designer-unknown-verify-btn"]').trigger('click')
    await flushPromises()
    expect((wrapperRen.find('[data-testid="designer-unknown-ack-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    expect(wrapperRen.find('[data-testid="designer-unknown-inspect-msg"]').text()).toContain('已取消')

    // Attempt 2 (fallback permission error): recovery lock stays active and ack remains disabled!
    await wrapperRen.find('[data-testid="designer-unknown-verify-btn"]').trigger('click')
    await flushPromises()
    expect((wrapperRen.find('[data-testid="designer-unknown-ack-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    expect(wrapperRen.find('[data-testid="designer-unknown-inspect-msg"]').text()).toContain('permission denied')

    // Attempt 3 (fallback succeeds): loads original table "items" and unlocks ack!
    await wrapperRen.find('[data-testid="designer-unknown-verify-btn"]').trigger('click')
    await flushPromises()
    expect(tabRen!.table).toBe('items')
    expect((wrapperRen.find('[data-testid="designer-unknown-ack-btn"]').element as HTMLButtonElement).disabled).toBe(false)
  })

  it('skips auto-reload on mid-Apply target switch, guards error-banner Retry on dirty drafts, and checks applying tabs before canceling active transfers', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()
    const transferStore = useTransferStore()

    // Part A: Target changes Host A -> Host B while Apply is in flight
    const connA = makeConn({
      id: 'pg-switch',
      name: 'switch-pg',
      driver: EngineType.EnginePostgres,
      envColor: 'green',
      params: {
        host: 'host-a.local',
        port: 5432,
        username: 'postgres',
        defaultDatabase: 'app_db',
        tls: { mode: 'disable' },
      },
      updatedAt: 10,
    })
    const connB = makeConn({
      ...connA,
      params: { ...connA.params, host: 'host-b.local' },
      updatedAt: 20,
    })
    connStore.connections = [connA]
    connStore.activeMap['pg-switch'] = makeConnectResult({
      connectionId: 'pg-switch',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'public',
    })

    const loadSpy = vi.spyOn(api, 'loadTableDesign').mockResolvedValueOnce(makeAlterSpec())
    vi.spyOn(api, 'previewTableDesign').mockResolvedValueOnce({
      mode: 'alter',
      engine: EngineType.EnginePostgres,
      targetSnapshot: makeSnapshot({
        connectionId: 'pg-switch',
        configVersion: 1,
        host: 'host-a.local',
      }),
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      requiresTableRebuild: false,
      steps: [{ index: 0, title: '重命名列', sql: 'ALTER TABLE "public"."items" RENAME COLUMN "price" TO "unit_price"' }],
      canApply: true,
      confirmTarget: 'switch-pg/app_db/public/items',
      originalFingerprint: 'fp-items-v1',
    })
    let resolveApply!: (r: MigrationReport) => void
    vi.spyOn(api, 'applyTableDesign').mockImplementationOnce(
      () =>
        new Promise<MigrationReport>((resolve) => {
          resolveApply = resolve
        }),
    )

    const tabA = await wsStore.openTableDesigner('pg-switch', 'app_db', 'public', 'items')
    const wrapperA = mount(TableDesignerView, { props: { tab: tabA!, active: true } })
    await flushPromises()
    expect(loadSpy).toHaveBeenCalledTimes(1)

    await wrapperA.find('[data-testid="designer-col-name-1"]').setValue('unit_price')
    await wrapperA.find('[data-testid="designer-tab-sql_preview"]').trigger('click')
    await flushPromises()
    const applyClick = wrapperA.find('[data-testid="designer-apply-btn"]').trigger('click')
    await nextTick()

    // While Apply is in flight, switch connection from Host A to Host B
    vi.spyOn(api, 'saveConnection').mockResolvedValueOnce(connB)
    vi.spyOn(api, 'listConnections').mockResolvedValueOnce([connB])
    await connStore.saveConnection({
      id: connB.id,
      name: connB.name,
      driver: connB.driver,
      envColor: connB.envColor,
      readOnly: connB.readOnly,
      params: connB.params,
      updatePassword: false,
    })

    // Resolve Host A Apply as succeeded
    resolveApply({
      planAtomicity: DDLAtomicity.AtomicityTransactional,
      overallStatus: 'succeeded',
      stepResults: [
        {
          index: 0,
          targets: ['items'],
          title: '重命名列',
          sql: 'ALTER TABLE "public"."items" RENAME COLUMN "price" TO "unit_price"',
          outcome: StepOutcome.StepApplied,
        },
      ],
      requireInspectDdl: false,
      succeededCount: 1,
      failedCount: 0,
      unknownCount: 0,
    })
    await applyClick
    await flushPromises()

    // Original Host A report preserved, auto-reload skipped (still 1 load call), baselineJson untouched (dirty stays true)
    expect(uiStore.ddlReportModal?.targetSnapshot?.host).toBe('host-a.local')
    expect(uiStore.ddlReportModal?.targetSummary).toContain('host-a.local')
    expect(loadSpy).toHaveBeenCalledTimes(1)
    expect(tabA!.dirty).toBe(true)
    expect(wrapperA.find('[data-testid="designer-schema-changed-banner"]').text()).toContain('连接目标已变化')
    expect((wrapperA.find('[data-testid="designer-apply-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // Part B: Error-banner Retry button guards dirty draft via confirmDiscardDirtyForReload and reloads clean directly
    const connRetry = makeConn({ id: 'pg-retry', name: 'retry-pg', driver: EngineType.EnginePostgres, envColor: 'green' })
    connStore.connections.push(connRetry)
    connStore.activeMap['pg-retry'] = makeConnectResult({
      connectionId: 'pg-retry',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'public',
    })

    loadSpy.mockReset()
    loadSpy
      .mockResolvedValueOnce(makeAlterSpec())
      .mockRejectedValueOnce({ code: ErrorCode.ErrInternal, message: 'temporary timeout', retrySafe: true })
      .mockResolvedValueOnce(makeAlterSpec({ fingerprint: 'fp-items-v2' }))

    const tabRetry = await wsStore.openTableDesigner('pg-retry', 'app_db', 'public', 'items')
    const wrapperRetry = mount(TableDesignerView, { props: { tab: tabRetry!, active: true } })
    await flushPromises()

    // Dirty the draft, trigger toolbar reload (user confirms -> load fails -> loadError banner appears, draft stays dirty)
    await wrapperRetry.find('[data-testid="designer-col-name-1"]').setValue('dirty_price')
    const confirmSpy = vi
      .spyOn(uiStore, 'requestConfirm')
      .mockResolvedValueOnce(true) // toolbar reload -> triggers failing load
      .mockResolvedValueOnce(false) // error-banner Retry #1 -> cancel preserves dirty draft!
      .mockResolvedValueOnce(true) // error-banner Retry #2 -> confirm succeeds!

    await wrapperRetry.find('[data-testid="designer-reload-btn"]').trigger('click')
    await flushPromises()
    expect(wrapperRetry.find('[data-testid="designer-load-error"]').exists()).toBe(true)
    expect(loadSpy).toHaveBeenCalledTimes(2)

    // Click Retry on load-error banner -> cancel MUST NOT reload and MUST keep dirty draft
    await wrapperRetry.find('[data-testid="designer-load-error-retry-btn"]').trigger('click')
    await flushPromises()
    expect(confirmSpy).toHaveBeenCalledTimes(2)
    expect(loadSpy).toHaveBeenCalledTimes(2)
    expect((wrapperRetry.find('[data-testid="designer-col-name-1"]').element as HTMLInputElement).value).toBe('dirty_price')

    // Click Retry again -> confirm reloads live spec and clears error banner
    await wrapperRetry.find('[data-testid="designer-load-error-retry-btn"]').trigger('click')
    await flushPromises()
    expect(confirmSpy).toHaveBeenCalledTimes(3)
    expect(loadSpy).toHaveBeenCalledTimes(3)
    expect(wrapperRetry.find('[data-testid="designer-load-error"]').exists()).toBe(false)

    // Clean initial load error -> Retry reloads directly WITHOUT popping a confirm dialog
    loadSpy.mockReset()
    loadSpy
      .mockRejectedValueOnce({ code: ErrorCode.ErrInternal, message: 'initial fail', retrySafe: true })
      .mockResolvedValueOnce(makeAlterSpec())
    confirmSpy.mockClear()
    const cleanTab = await wsStore.openTableDesigner('pg-retry', 'app_db', 'public', 'orders')
    const cleanWrapper = mount(TableDesignerView, { props: { tab: cleanTab!, active: true } })
    await flushPromises()
    expect(cleanWrapper.find('[data-testid="designer-load-error"]').exists()).toBe(true)
    await cleanWrapper.find('[data-testid="designer-load-error-retry-btn"]').trigger('click')
    await flushPromises()
    expect(confirmSpy).not.toHaveBeenCalled()
    expect(loadSpy).toHaveBeenCalledTimes(2)

    // Part C: ExplorerSidebar disconnect & delete check applying designer tabs BEFORE canceling active transfers
    const connXfer = makeConn({ id: 'pg-xfer', name: 'xfer-pg', driver: EngineType.EnginePostgres, envColor: 'green' })
    connStore.connections = [connXfer]
    connStore.activeMap['pg-xfer'] = makeConnectResult({
      connectionId: 'pg-xfer',
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'public',
    })
    const xferTab = await wsStore.openTableDesigner('pg-xfer', 'app_db', 'public', '')
    vi.spyOn(transferStore, 'hasActiveTransfers').mockReturnValue(true)
    const cancelTransfersSpy = vi.spyOn(transferStore, 'cancelActiveTransfers').mockResolvedValue()
    const discRpcSpy = vi.spyOn(api, 'disconnect').mockResolvedValue()
    const delRpcSpy = vi.spyOn(api, 'deleteConnection').mockResolvedValue()

    const expWrapper = mount(ExplorerSidebar)
    await flushPromises()

    // Disconnect: active transfer present -> confirm opens -> Apply starts during confirm -> confirm accepted -> NO cancelActiveTransfers!
    let resolveDiscConfirm!: (ok: boolean) => void
    vi.spyOn(uiStore, 'requestConfirm').mockImplementationOnce(
      () =>
        new Promise<boolean>((resolve) => {
          resolveDiscConfirm = resolve
        }),
    )
    const discClick = expWrapper.find('[title="断开连接"]').trigger('click')
    await nextTick()
    wsStore.setDesignerTabState(xferTab!.id, { applying: true })
    resolveDiscConfirm(true)
    await discClick
    await flushPromises()
    expect(cancelTransfersSpy).not.toHaveBeenCalled()
    expect(discRpcSpy).not.toHaveBeenCalled()

    // Delete (offline node): active transfer present -> confirm opens -> Apply starts during confirm -> NO cancelActiveTransfers!
    wsStore.setDesignerTabState(xferTab!.id, { applying: false })
    delete connStore.activeMap['pg-xfer']
    await nextTick()
    let resolveDelConfirm!: (ok: boolean) => void
    vi.spyOn(uiStore, 'requestConfirm').mockImplementationOnce(
      () =>
        new Promise<boolean>((resolve) => {
          resolveDelConfirm = resolve
        }),
    )
    const delClick = expWrapper.find('[title="删除连接"]').trigger('click')
    await nextTick()
    wsStore.setDesignerTabState(xferTab!.id, { applying: true })
    resolveDelConfirm(true)
    await delClick
    await flushPromises()
    expect(cancelTransfersSpy).not.toHaveBeenCalled()
    expect(delRpcSpy).not.toHaveBeenCalled()
  })
})
