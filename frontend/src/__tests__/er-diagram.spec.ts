import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick, reactive } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { api } from '@/api/client'
import {
  EngineType,
  ER_CARDINALITY,
  ErrorCode,
  type EREdge,
  type ERGraphResult,
  type ERTableNode,
} from '@/api/types'
import App from '@/App.vue'
import CommandPalette from '@/components/CommandPalette.vue'
import DatabaseOverviewView from '@/components/DatabaseOverviewView.vue'
import ERDiagramView from '@/components/ERDiagramView.vue'
import ExplorerSidebar from '@/components/ExplorerSidebar.vue'
import { useConnectionsStore } from '@/stores/connections'
import { useSchemaStore } from '@/stores/schema'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore, type ERTab, type OverviewTab } from '@/stores/workspace'
import * as clipboard from '@/utils/clipboard'
import {
  computeEREdgeRoute,
  computeEREdgeRoutes,
  computeERHighlights,
  computeERLayout,
  computeGraphBounds,
  computeNodeHeight,
  createPositionMap,
  ER_CARD_WIDTH,
  escapeXML,
  exportERToMermaid,
  exportERToSVG,
  getPosition,
  mergeERPositions,
} from '@/utils/erLayout'
import {
  makeConn,
  makeConnectResult,
  makeSchemaInfos,
  makeSqliteConn,
  makeSqliteConnectResult,
  mockVirtualViewport,
} from './testHelpers'

enableAutoUnmount(afterEach)

function makeSampleERGraph(overrides: Partial<ERGraphResult> = {}): ERGraphResult {
  const tables: ERTableNode[] = [
    {
      name: 'users',
      schema: 'public',
      comment: '用户主表',
      estimatedRows: 1200,
      primaryKeys: ['id'],
      columns: [
        { name: 'id', dataType: 'bigint', nullable: false, isPrimaryKey: true, isForeignKey: false, isUnique: true },
        { name: 'email', dataType: 'varchar(255)', nullable: false, isPrimaryKey: false, isForeignKey: false, isUnique: true },
        { name: 'full_name', dataType: 'varchar(120)', nullable: true, isPrimaryKey: false, isForeignKey: false, isUnique: false },
      ],
    },
    {
      name: 'user_profiles',
      schema: 'public',
      comment: '用户一对一档案',
      estimatedRows: 1200,
      primaryKeys: ['user_id'],
      columns: [
        { name: 'user_id', dataType: 'bigint', nullable: false, isPrimaryKey: true, isForeignKey: true, isUnique: true },
        { name: 'bio', dataType: 'text', nullable: true, isPrimaryKey: false, isForeignKey: false, isUnique: false },
      ],
    },
    {
      name: 'orders',
      schema: 'public',
      comment: '订单表',
      estimatedRows: 8500,
      primaryKeys: ['id'],
      columns: [
        { name: 'id', dataType: 'bigint', nullable: false, isPrimaryKey: true, isForeignKey: false, isUnique: true },
        { name: 'user_id', dataType: 'bigint', nullable: false, isPrimaryKey: false, isForeignKey: true, isUnique: false },
        { name: 'total_amount', dataType: 'numeric(14, 2)', nullable: false, isPrimaryKey: false, isForeignKey: false, isUnique: false },
      ],
    },
    {
      name: 'order_items',
      schema: 'public',
      estimatedRows: 24000,
      primaryKeys: ['id'],
      columns: [
        { name: 'id', dataType: 'bigint', nullable: false, isPrimaryKey: true, isForeignKey: false, isUnique: true },
        { name: 'order_id', dataType: 'bigint', nullable: false, isPrimaryKey: false, isForeignKey: true, isUnique: false },
        { name: 'sku', dataType: 'varchar(64)', nullable: false, isPrimaryKey: false, isForeignKey: false, isUnique: false },
      ],
    },
    {
      name: 'categories',
      schema: 'public',
      comment: '树形分类',
      estimatedRows: 80,
      primaryKeys: ['id'],
      columns: [
        { name: 'id', dataType: 'int', nullable: false, isPrimaryKey: true, isForeignKey: false, isUnique: true },
        { name: 'parent_id', dataType: 'int', nullable: true, isPrimaryKey: false, isForeignKey: true, isUnique: false },
        { name: 'label', dataType: 'varchar(64)', nullable: false, isPrimaryKey: false, isForeignKey: false, isUnique: false },
      ],
    },
    {
      name: 'audit_logs',
      schema: 'public',
      estimatedRows: 50000,
      primaryKeys: ['id'],
      columns: [
        { name: 'id', dataType: 'bigint', nullable: false, isPrimaryKey: true, isForeignKey: false, isUnique: true },
        { name: 'tenant_id', dataType: 'bigint', nullable: true, isPrimaryKey: false, isForeignKey: true, isUnique: false },
      ],
    },
  ]

  const edges: EREdge[] = [
    {
      id: 'fk-profile-user',
      name: 'fk_user_profiles_user_id',
      sourceTable: 'user_profiles',
      sourceColumns: ['user_id'],
      targetTable: 'users',
      targetColumns: ['id'],
      cardinality: ER_CARDINALITY.OneToOne,
      onUpdate: 'CASCADE',
      onDelete: 'CASCADE',
      crossSchema: false,
      externalTarget: false,
    },
    {
      id: 'fk-orders-user',
      name: 'fk_orders_user_id',
      sourceTable: 'orders',
      sourceColumns: ['user_id'],
      targetTable: 'users',
      targetColumns: ['id'],
      cardinality: ER_CARDINALITY.OneToMany,
      onUpdate: 'NO ACTION',
      onDelete: 'RESTRICT',
      crossSchema: false,
      externalTarget: false,
    },
    {
      id: 'fk-items-order',
      name: 'fk_order_items_order_id',
      sourceTable: 'order_items',
      sourceColumns: ['order_id'],
      targetTable: 'orders',
      targetColumns: ['id'],
      cardinality: ER_CARDINALITY.OneToMany,
      onUpdate: 'NO ACTION',
      onDelete: 'CASCADE',
      crossSchema: false,
      externalTarget: false,
    },
    {
      id: 'fk-cat-self',
      name: 'fk_categories_parent',
      sourceTable: 'categories',
      sourceColumns: ['parent_id'],
      targetTable: 'categories',
      targetColumns: ['id'],
      cardinality: ER_CARDINALITY.OneToMany,
      onUpdate: 'NO ACTION',
      onDelete: 'SET NULL',
      crossSchema: false,
      externalTarget: false,
    },
    {
      id: 'fk-audit-ext',
      name: 'fk_audit_tenant',
      sourceTable: 'audit_logs',
      sourceColumns: ['tenant_id'],
      targetSchema: 'shared',
      targetTable: 'tenants',
      targetColumns: ['id'],
      cardinality: ER_CARDINALITY.OneToMany,
      onUpdate: 'NO ACTION',
      onDelete: 'NO ACTION',
      crossSchema: true,
      externalTarget: true,
    },
  ]

  return {
    engine: EngineType.EnginePostgres,
    database: 'app_db',
    schema: 'public',
    tables,
    edges,
    warnings: [],
    truncated: false,
    totalTables: tables.length,
    durationMs: 18,
    ...overrides,
  }
}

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

function makeERTab(overrides: Partial<ERTab> = {}): ERTab {
  return reactive({
    id: 'er-1',
    kind: 'er',
    title: 'ER 图 · app_db.public',
    connectionId: 'conn-1',
    database: 'app_db',
    schema: 'public',
    ...overrides,
  })
}

describe('erLayout.ts pure-TS ER layout, edge router & exporters', () => {
  it('computes deterministic layered DAG layout placing parent tables upstream of child tables with zero overlap', () => {
    const graphA = makeSampleERGraph()
    const graphB = makeSampleERGraph({
      tables: [...graphA.tables].reverse(),
      edges: [...graphA.edges].reverse(),
    })

    const layoutA = computeERLayout(graphA)
    const layoutB = computeERLayout(graphB)

    // Determinism across arbitrary input order
    expect(layoutA.positions).toEqual(layoutB.positions)

    // Parent / referenced tables placed strictly upstream (smaller X) of child tables
    expect(layoutA.boxes.users.x).toBeLessThan(layoutA.boxes.orders.x)
    expect(layoutA.boxes.users.x).toBeLessThan(layoutA.boxes.user_profiles.x)
    expect(layoutA.boxes.orders.x).toBeLessThan(layoutA.boxes.order_items.x)

    // Verify no pair of table cards overlaps
    const allBoxes = Object.values(layoutA.boxes)
    for (let i = 0; i < allBoxes.length; i++) {
      for (let j = i + 1; j < allBoxes.length; j++) {
        const a = allBoxes[i]
        const b = allBoxes[j]
        const overlapsX = a.x < b.x + b.width && a.x + a.width > b.x
        const overlapsY = a.y < b.y + b.height && a.y + a.height > b.y
        expect(overlapsX && overlapsY).toBe(false)
      }
    }
  })

  it('handles cyclic foreign keys deterministically without infinite loops or overlaps', () => {
    const cyclicGraph = makeSampleERGraph({
      tables: [
        {
          name: 'departments',
          estimatedRows: 10,
          primaryKeys: ['id'],
          columns: [
            { name: 'id', dataType: 'int', nullable: false, isPrimaryKey: true, isForeignKey: false, isUnique: true },
            { name: 'lead_emp_id', dataType: 'int', nullable: true, isPrimaryKey: false, isForeignKey: true, isUnique: false },
          ],
        },
        {
          name: 'employees',
          estimatedRows: 100,
          primaryKeys: ['id'],
          columns: [
            { name: 'id', dataType: 'int', nullable: false, isPrimaryKey: true, isForeignKey: false, isUnique: true },
            { name: 'dept_id', dataType: 'int', nullable: false, isPrimaryKey: false, isForeignKey: true, isUnique: false },
          ],
        },
      ],
      edges: [
        {
          id: 'e1',
          name: 'fk_emp_dept',
          sourceTable: 'employees',
          sourceColumns: ['dept_id'],
          targetTable: 'departments',
          targetColumns: ['id'],
          cardinality: '1:N',
          crossSchema: false,
          externalTarget: false,
        },
        {
          id: 'e2',
          name: 'fk_dept_lead',
          sourceTable: 'departments',
          sourceColumns: ['lead_emp_id'],
          targetTable: 'employees',
          targetColumns: ['id'],
          cardinality: '1:1',
          crossSchema: false,
          externalTarget: false,
        },
      ],
    })

    const layout1 = computeERLayout(cyclicGraph)
    const layout2 = computeERLayout(cyclicGraph)
    expect(layout1.positions).toEqual(layout2.positions)
    expect(layout1.boxes.departments).toBeDefined()
    expect(layout1.boxes.employees).toBeDefined()
    expect(layout1.boxes.departments.x).not.toBe(layout1.boxes.employees.x)
  })

  it('dynamically chooses left/right Bezier ports from relative X positions and draws clean self-loop arcs', () => {
    const graph = makeSampleERGraph()
    const users = graph.tables.find((t) => t.name === 'users')!
    const orders = graph.tables.find((t) => t.name === 'orders')!
    const categories = graph.tables.find((t) => t.name === 'categories')!
    const ordersEdge = graph.edges.find((e) => e.id === 'fk-orders-user')!
    const selfEdge = graph.edges.find((e) => e.id === 'fk-cat-self')!

    // Target (users) to the left of Source (orders) -> source left <-> target right
    const leftToRight = computeEREdgeRoute(ordersEdge, orders, users, { x: 460, y: 100 }, { x: 40, y: 100 })
    expect(leftToRight.sourceSide).toBe('left')
    expect(leftToRight.targetSide).toBe('right')
    expect(leftToRight.sourceX).toBe(460)
    expect(leftToRight.targetX).toBe(40 + ER_CARD_WIDTH)
    expect(leftToRight.path.startsWith('M 460 ')).toBe(true)
    expect(leftToRight.isSelfLoop).toBe(false)

    // Target (users) dragged to the right of Source (orders) -> source right <-> target left
    const rightToLeft = computeEREdgeRoute(ordersEdge, orders, users, { x: 40, y: 100 }, { x: 460, y: 100 })
    expect(rightToLeft.sourceSide).toBe('right')
    expect(rightToLeft.targetSide).toBe('left')
    expect(rightToLeft.sourceX).toBe(40 + ER_CARD_WIDTH)
    expect(rightToLeft.targetX).toBe(460)

    // Horizontally overlapping cards -> route smoothly around right side
    const stacked = computeEREdgeRoute(ordersEdge, orders, users, { x: 100, y: 320 }, { x: 120, y: 40 })
    expect(stacked.sourceSide).toBe('right')
    expect(stacked.targetSide).toBe('right')

    // Self-loop arc protrudes past card right edge with distinct midpoint label
    const selfLoop = computeEREdgeRoute(selfEdge, categories, categories, { x: 100, y: 200 }, { x: 100, y: 200 })
    expect(selfLoop.isSelfLoop).toBe(true)
    expect(selfLoop.sourceSide).toBe('right')
    expect(selfLoop.targetSide).toBe('right')
    expect(selfLoop.labelX).toBeGreaterThan(100 + ER_CARD_WIDTH)
    expect(selfLoop.path).toContain(' C ')

    // External edge is omitted from canvas routes
    const layout = computeERLayout(graph)
    const routes = computeEREdgeRoutes(graph, layout.positions)
    expect(routes.some((r) => r.edge.id === 'fk-audit-ext')).toBe(false)
    expect(routes.some((r) => r.edge.id === 'fk-cat-self')).toBe(true)
  })

  it('exports valid XML-safe standalone SVG escaping XSS payloads and control characters', () => {
    const xssGraph = makeSampleERGraph({
      database: 'db<script>&"1"',
      schema: "pub'lic",
      tables: [
        {
          name: 'evil"<table>&1',
          comment: '<img src=x onerror="alert(1)">',
          estimatedRows: 42,
          primaryKeys: ['id<1>'],
          columns: [
            {
              name: 'id<1>',
              dataType: 'varchar("a&b")',
              nullable: false,
              isPrimaryKey: true,
              isForeignKey: false,
              isUnique: true,
              comment: 'bad\x00ctrl',
            },
          ],
        },
      ],
      edges: [],
    })

    const svg = exportERToSVG(xssGraph, undefined, { theme: 'dark', showTypes: true })
    expect(svg.startsWith('<?xml version="1.0" encoding="UTF-8"?>')).toBe(true)
    expect(svg).toContain('<svg xmlns="http://www.w3.org/2000/svg"')
    expect(svg).toContain('<style>')
    expect(svg).toContain('PK')
    expect(svg).not.toContain('<script>')
    expect(svg).not.toContain('<img ')
    expect(svg).toContain('&lt;script&gt;')
    expect(svg).toContain('evil&quot;&lt;table&gt;&amp;1')
    expect(escapeXML('a&b<c>"d\'e\x00')).toBe('a&amp;b&lt;c&gt;&quot;d&#39;e')
  })

  it('exports valid Mermaid erDiagram with ||--|| for 1:1, }o--|| for 1:N, self-loops, and external comments', () => {
    const graph = makeSampleERGraph()
    const mmd = exportERToMermaid(graph)

    expect(mmd.startsWith('erDiagram')).toBe(true)
    expect(mmd).toContain('user_profiles ||--|| users : "fk_user_profiles_user_id: user_id -> id"')
    expect(mmd).toContain('orders }o--|| users : "fk_orders_user_id: user_id -> id"')
    expect(mmd).toContain('categories }o--|| categories : "fk_categories_parent: parent_id -> id"')
    // External/cross-schema FK is documented cleanly as a comment rather than a dangling entity line
    expect(mmd).toContain('%% cross-schema FK: audit_logs(tenant_id) }o--|| shared.tenants(id)')
    expect(mmd).not.toContain('audit_logs }o--|| tenants')
    // Types with spaces/commas normalized safely
    expect(mmd).toContain('numeric(14_2) total_amount')
    expect(mmd).toContain('bigint user_id PK, FK')

    // Edge cases: leading-digit/hyphen data types prefixed with t_, and colliding non-ASCII column names deduplicated
    const edgeCaseGraph = makeSampleERGraph({
      tables: [
        {
          name: '报表',
          estimatedRows: 1,
          primaryKeys: [],
          columns: [
            { name: '姓名', dataType: '2d_point', nullable: false, isPrimaryKey: false, isForeignKey: false, isUnique: false },
            { name: '年龄', dataType: '-custom_type', nullable: true, isPrimaryKey: false, isForeignKey: false, isUnique: false },
            { name: '备注', dataType: '   ', nullable: true, isPrimaryKey: false, isForeignKey: false, isUnique: false },
          ],
        },
      ],
      edges: [],
    })
    const edgeMmd = exportERToMermaid(edgeCaseGraph)
    expect(edgeMmd).toContain('t_2d_point col')
    expect(edgeMmd).toContain('t_-custom_type col_2')
    expect(edgeMmd).toContain('unknown col_3')

    // Bare PK/FK/UK column names escaped so Mermaid lexer never mistakes them for key tokens
    const keywordColGraph = makeSampleERGraph({
      tables: [
        {
          name: 'tokens',
          estimatedRows: 5,
          primaryKeys: ['pk'],
          columns: [
            { name: 'pk', dataType: 'int', nullable: false, isPrimaryKey: true, isForeignKey: false, isUnique: true },
            { name: 'FK', dataType: 'int', nullable: true, isPrimaryKey: false, isForeignKey: true, isUnique: false },
            { name: 'uk', dataType: 'varchar(32)', nullable: true, isPrimaryKey: false, isForeignKey: false, isUnique: true },
            { name: 'pk_col', dataType: 'text', nullable: true, isPrimaryKey: false, isForeignKey: false, isUnique: false },
            { name: 'typed_pk', dataType: 'PK', nullable: true, isPrimaryKey: false, isForeignKey: false, isUnique: false },
            { name: 'typed_fk', dataType: 'fk', nullable: true, isPrimaryKey: false, isForeignKey: false, isUnique: false },
            { name: 'typed_uk', dataType: 'Uk', nullable: true, isPrimaryKey: false, isForeignKey: false, isUnique: false },
          ],
        },
      ],
      edges: [],
    })
    const kwMmd = exportERToMermaid(keywordColGraph)
    expect(kwMmd).toContain('int pk_col PK')
    expect(kwMmd).toContain('int FK_col FK')
    expect(kwMmd).toContain('varchar(32) uk_col UK')
    expect(kwMmd).toContain('text pk_col_2')
    expect(kwMmd).toContain('PK_type typed_pk')
    expect(kwMmd).toContain('fk_type typed_fk')
    expect(kwMmd).toContain('Uk_type typed_uk')
  })

  it('handles __proto__ and constructor table names safely across layout, bounds, routes, SVG, and position merge', () => {
    const protoGraph = makeSampleERGraph({
      tables: [
        {
          name: '__proto__',
          estimatedRows: 2,
          primaryKeys: ['id'],
          columns: [
            { name: 'id', dataType: 'int', nullable: false, isPrimaryKey: true, isForeignKey: false, isUnique: true },
          ],
        },
        {
          name: 'constructor',
          estimatedRows: 3,
          primaryKeys: ['id'],
          columns: [
            { name: 'id', dataType: 'int', nullable: false, isPrimaryKey: true, isForeignKey: false, isUnique: true },
            { name: 'proto_id', dataType: 'int', nullable: false, isPrimaryKey: false, isForeignKey: true, isUnique: false },
          ],
        },
      ],
      edges: [
        {
          id: 'e-proto',
          name: 'fk_ctor_proto',
          sourceTable: 'constructor',
          sourceColumns: ['proto_id'],
          targetTable: '__proto__',
          targetColumns: ['id'],
          cardinality: '1:N',
          crossSchema: false,
          externalTarget: false,
        },
      ],
    })

    const layout = computeERLayout(protoGraph)
    expect(Object.getPrototypeOf(layout.positions)).toBeNull()
    expect(Object.getPrototypeOf(layout.boxes)).toBeNull()
    expect(getPosition(layout.positions, '__proto__')).toBeDefined()
    expect(getPosition(layout.positions, 'constructor')).toBeDefined()

    const bounds = computeGraphBounds(protoGraph.tables, layout.positions)
    expect(bounds.width).toBeGreaterThan(ER_CARD_WIDTH)

    const routes = computeEREdgeRoutes(protoGraph, layout.positions)
    expect(routes.length).toBe(1)

    const svg = exportERToSVG(protoGraph, layout.positions)
    expect(svg).toContain('data-table="__proto__"')
    expect(svg).toContain('data-table="constructor"')

    // Merge preserves existing dragged card and places newly added table without overlap
    const extraTable: ERTableNode = {
      name: 'toString',
      estimatedRows: 1,
      primaryKeys: ['id'],
      columns: [
        { name: 'id', dataType: 'int', nullable: false, isPrimaryKey: true, isForeignKey: false, isUnique: true },
      ],
    }
    const expandedGraph = makeSampleERGraph({
      tables: [...protoGraph.tables, extraTable],
      edges: protoGraph.edges,
    })
    const autoExpanded = computeERLayout(expandedGraph)
    const collidingExisting = createPositionMap(layout.positions)
    // Drag constructor right onto toString's auto-layout position
    collidingExisting['constructor'] = { ...getPosition(autoExpanded.positions, 'toString')! }

    const merged = mergeERPositions(expandedGraph.tables, collidingExisting, autoExpanded.positions)
    expect(getPosition(merged, 'constructor')).toEqual(getPosition(collidingExisting, 'constructor'))
    const ctorPos = getPosition(merged, 'constructor')!
    const toStrPos = getPosition(merged, 'toString')!
    const ctorHeight = computeNodeHeight(protoGraph.tables[1])
    const toStrHeight = computeNodeHeight(extraTable)
    const overlapsX = ctorPos.x < toStrPos.x + ER_CARD_WIDTH && ctorPos.x + ER_CARD_WIDTH > toStrPos.x
    const overlapsY = ctorPos.y < toStrPos.y + toStrHeight && ctorPos.y + ctorHeight > toStrPos.y
    expect(overlapsX && overlapsY).toBe(false)
  })

  it('computes 1-hop neighborhood and search highlights accurately', () => {
    const graph = makeSampleERGraph()

    // Selecting `orders` highlights orders + users (parent) + order_items (child), not categories
    const tblHl = computeERHighlights(graph, { selectedTable: 'orders' })
    expect(tblHl.active).toBe(true)
    expect(tblHl.highlightedTables.has('orders')).toBe(true)
    expect(tblHl.highlightedTables.has('users')).toBe(true)
    expect(tblHl.highlightedTables.has('order_items')).toBe(true)
    expect(tblHl.highlightedTables.has('categories')).toBe(false)
    expect(tblHl.highlightedEdgeIds.has('fk-orders-user')).toBe(true)
    expect(tblHl.highlightedEdgeIds.has('fk-items-order')).toBe(true)
    expect(tblHl.highlightedEdgeIds.has('fk-cat-self')).toBe(false)

    // Search by column name matches `orders` and highlights its connected edges
    const searchHl = computeERHighlights(graph, { searchQuery: 'total_amount' })
    expect(searchHl.matchedTables.has('orders')).toBe(true)
    expect(searchHl.matchedTables.size).toBe(1)
    expect(searchHl.highlightedEdgeIds.has('fk-orders-user')).toBe(true)
  })
})

describe('ERDiagramView.vue interactive canvas & 5-engine integration', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.restoreAllMocks()
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('loads and renders ER graphs across all 5 engines (MySQL, MariaDB, PostgreSQL, SQLite, Oracle read-only)', async () => {
    const cases = [
      {
        engine: EngineType.EngineMySQL,
        conn: makeConn({ id: 'mysql-1', name: 'local-mysql', driver: EngineType.EngineMySQL }),
        active: makeConnectResult({
          connectionId: 'mysql-1',
          detectedType: EngineType.EngineMySQL,
          currentDb: 'shop',
          capabilities: { ...makeConnectResult().capabilities, hasSchemas: false },
        }),
        db: 'shop',
        schema: '',
        expectSchemaSelect: false,
      },
      {
        engine: EngineType.EngineMariaDB,
        conn: makeConn({ id: 'maria-1', name: 'local-maria', driver: EngineType.EngineMariaDB }),
        active: makeConnectResult({
          connectionId: 'maria-1',
          detectedType: EngineType.EngineMariaDB,
          currentDb: 'shop_m',
          capabilities: { ...makeConnectResult().capabilities, hasSchemas: false },
        }),
        db: 'shop_m',
        schema: '',
        expectSchemaSelect: false,
      },
      {
        engine: EngineType.EnginePostgres,
        conn: makeConn({ id: 'pg-1', name: 'prod-pg', driver: EngineType.EnginePostgres }),
        active: makeConnectResult({
          connectionId: 'pg-1',
          detectedType: EngineType.EnginePostgres,
          currentDb: 'app_db',
          currentSchema: 'public',
        }),
        db: 'app_db',
        schema: 'public',
        expectSchemaSelect: true,
      },
      {
        engine: EngineType.EngineSQLite,
        conn: makeSqliteConn('sqlite-1'),
        active: makeSqliteConnectResult('sqlite-1'),
        db: 'main',
        schema: '',
        expectSchemaSelect: false,
      },
      {
        engine: EngineType.EngineOracle,
        conn: makeOracleConn('ora-1', true),
        active: makeOracleConnectResult('ora-1'),
        db: 'FREEPDB1',
        schema: 'HESPER_OWNER',
        expectSchemaSelect: true,
      },
    ]

    for (const c of cases) {
      setActivePinia(createPinia())
      const connStore = useConnectionsStore()
      const schemaStore = useSchemaStore()
      connStore.connections = [c.conn]
      connStore.activeMap[c.conn.id] = c.active
      if (c.schema) {
        schemaStore.schemasMap[schemaStore.dbKey(c.conn.id, c.db)] = [c.schema, 'extra_schema']
      }

      const spy = vi
        .spyOn(api, 'getSchemaERGraph')
        .mockResolvedValue(makeSampleERGraph({ engine: c.engine, database: c.db, schema: c.schema }))

      const tab = makeERTab({
        id: `er-${c.conn.id}`,
        connectionId: c.conn.id,
        database: c.db,
        schema: c.schema,
      })

      const wrapper = mount(ERDiagramView, { props: { tab } })
      await flushPromises()

      expect(spy).toHaveBeenCalledWith({
        connectionId: c.conn.id,
        database: c.db,
        schema: c.schema,
      })
      expect(wrapper.findAll('[data-testid="er-table-card"]').length).toBe(6)
      expect(wrapper.find('[data-testid="er-schema-select"]').exists()).toBe(c.expectSchemaSelect)
      wrapper.unmount()
      spy.mockRestore()
    }
  })

  it('supports schema switching, search dimming, display toggles, selection inspector, and zoom controls', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()

    connStore.connections = [makeConn()]
    connStore.activeMap['conn-1'] = makeConnectResult({ currentSchema: 'public' })
    schemaStore.schemasMap[schemaStore.dbKey('conn-1', 'app_db')] = ['public', 'billing']

    const getER = vi.spyOn(api, 'getSchemaERGraph').mockImplementation(async (req) => {
      if (req.schema === 'billing') {
        return makeSampleERGraph({
          schema: 'billing',
          tables: [
            {
              name: 'invoices',
              schema: 'billing',
              estimatedRows: 50,
              primaryKeys: ['id'],
              columns: [
                { name: 'id', dataType: 'bigint', nullable: false, isPrimaryKey: true, isForeignKey: false, isUnique: true },
              ],
            },
          ],
          edges: [],
        })
      }
      return makeSampleERGraph()
    })

    const tab = wsStore.openERDiagram('conn-1', 'app_db', 'public')!
    const wrapper = mount(ERDiagramView, { props: { tab } })
    await flushPromises()

    // Search dims non-matching tables and highlights matching table
    const searchInput = wrapper.find('[data-testid="er-search-input"]')
    await searchInput.setValue('orders')
    expect(wrapper.find('[data-testid="er-search-match-count"]').text()).toContain('匹配 1/6')
    const ordersCard = wrapper.find('[data-table-name="orders"]')
    const categoriesCard = wrapper.find('[data-table-name="categories"]')
    expect(ordersCard.attributes('data-dimmed')).toBe('false')
    expect(categoriesCard.attributes('data-dimmed')).toBe('true')
    await wrapper.find('[data-testid="er-search-clear-btn"]').trigger('click')

    // Toggle column types and keys-only
    expect(wrapper.findAll('[data-testid="er-column-type"]').length).toBeGreaterThan(0)
    await wrapper.find('[data-testid="er-toggle-types-btn"]').trigger('click')
    expect(wrapper.findAll('[data-testid="er-column-type"]').length).toBe(0)

    const allRowsCount = wrapper.findAll('[data-testid="er-column-row"]').length
    await wrapper.find('[data-testid="er-toggle-keys-btn"]').trigger('click')
    expect(wrapper.findAll('[data-testid="er-column-row"]').length).toBeLessThan(allRowsCount)

    // Table selection shows table inspector with PK and outgoing/incoming FKs
    await ordersCard.trigger('click')
    const tableInspector = wrapper.find('[data-testid="er-inspector-table"]')
    expect(tableInspector.exists()).toBe(true)
    expect(tableInspector.text()).toContain('orders')
    expect(tableInspector.text()).toContain('fk_orders_user_id')

    // Edge selection shows FK constraint name, columns, cardinality, ON UPDATE/DELETE
    await wrapper.find('[data-testid="er-edge-hit-fk-orders-user"]').trigger('click')
    const edgeInspector = wrapper.find('[data-testid="er-inspector-edge"]')
    expect(edgeInspector.exists()).toBe(true)
    expect(edgeInspector.text()).toContain('fk_orders_user_id')
    expect(edgeInspector.text()).toContain('1:N')
    expect(edgeInspector.text()).toContain('RESTRICT')

    // External/cross-schema FK chip displays badges in inspector
    await wrapper.find('[data-testid="er-external-fk-chip"]').trigger('click')
    expect(wrapper.find('[data-testid="er-edge-cross-schema-badge"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="er-edge-external-badge"]').exists()).toBe(true)

    // Zoom controls clamp cleanly
    const beforeZoom = wrapper.find('[data-testid="er-zoom-readout"]').text()
    await wrapper.find('[data-testid="er-zoom-in-btn"]').trigger('click')
    expect(wrapper.find('[data-testid="er-zoom-readout"]').text()).not.toBe(beforeZoom)
    await wrapper.find('[data-testid="er-canvas"]').trigger('wheel', { deltaY: 120 })
    await wrapper.find('[data-testid="er-fit-canvas-btn"]').trigger('click')

    // Schema switcher reloads graph and updates tab metadata
    const schemaSelect = wrapper.find('[data-testid="er-schema-select"]')
    await schemaSelect.setValue('billing')
    await flushPromises()
    expect(getER).toHaveBeenLastCalledWith({
      connectionId: 'conn-1',
      database: 'app_db',
      schema: 'billing',
    })
    expect(tab.schema).toBe('billing')
    expect(wrapper.findAll('[data-testid="er-table-card"]').length).toBe(1)
  })

  it('re-routes SVG edges live when dragging a table card and resets on auto-layout', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    connStore.connections = [makeConn()]
    connStore.activeMap['conn-1'] = makeConnectResult({ currentSchema: 'public' })
    schemaStore.schemasMap[schemaStore.dbKey('conn-1', 'app_db')] = ['public']

    vi.spyOn(api, 'getSchemaERGraph').mockResolvedValue(makeSampleERGraph())

    const wrapper = mount(ERDiagramView, { props: { tab: makeERTab() } })
    await flushPromises()

    const ordersCard = wrapper.find('[data-table-name="orders"]')
    const ordersHeader = ordersCard.find('[data-testid="er-table-card-header"]')
    const edgePathBefore = wrapper.find('[data-testid="er-edge-path-fk-orders-user"]').attributes('d')
    const leftBefore = ordersCard.attributes('style')

    // Drag orders card by (+120, +80) screen pixels
    await ordersHeader.trigger('pointerdown', { button: 0, clientX: 200, clientY: 200 })
    window.dispatchEvent(new PointerEvent('pointermove', { clientX: 320, clientY: 280 }))
    await nextTick()
    window.dispatchEvent(new PointerEvent('pointerup', { clientX: 320, clientY: 280 }))
    // Browser emits a trailing click when pointerup lands on the moved card; drag must NOT open selection inspector
    await ordersCard.trigger('click')
    await nextTick()

    const leftAfter = ordersCard.attributes('style')
    const edgePathAfter = wrapper.find('[data-testid="er-edge-path-fk-orders-user"]').attributes('d')
    expect(leftAfter).not.toBe(leftBefore)
    expect(edgePathAfter).not.toBe(edgePathBefore)
    expect(wrapper.find('[data-testid="er-inspector"]').exists()).toBe(false)

    // Subsequent ordinary click (without drag) opens table inspector cleanly
    await ordersCard.trigger('click')
    await nextTick()
    expect(wrapper.find('[data-testid="er-inspector-table"]').exists()).toBe(true)

    // Auto-layout restores deterministic layout
    await wrapper.find('[data-testid="er-auto-layout-btn"]').trigger('click')
    await nextTick()
    expect(ordersCard.attributes('style')).toBe(leftBefore)
  })

  it('copies Mermaid, exports standalone SVG, and jumps to Table Browse / Table Designer', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn()]
    connStore.activeMap['conn-1'] = makeConnectResult({ currentSchema: 'public' })
    schemaStore.schemasMap[schemaStore.dbKey('conn-1', 'app_db')] = ['public']

    vi.spyOn(api, 'getSchemaERGraph').mockResolvedValue(makeSampleERGraph())
    const copySpy = vi.spyOn(clipboard, 'copyToClipboard').mockResolvedValue(true)
    const browseSpy = vi.spyOn(wsStore, 'openTableBrowse').mockResolvedValue(null as never)
    const designerSpy = vi.spyOn(wsStore, 'openTableDesigner').mockResolvedValue(null)

    const createObjUrlSpy = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:hesper-er-test')
    const revokeObjUrlSpy = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => {})

    const wrapper = mount(ERDiagramView, { props: { tab: makeERTab() } })
    await flushPromises()

    // Copy Mermaid
    await wrapper.find('[data-testid="er-copy-mermaid-btn"]').trigger('click')
    await flushPromises()
    expect(copySpy).toHaveBeenCalled()
    const mermaidArg = copySpy.mock.calls[0][0]
    expect(mermaidArg).toContain('erDiagram')
    expect(mermaidArg).toContain('user_profiles ||--|| users')
    expect(mermaidArg).toContain('orders }o--|| users')

    // Export SVG file download
    await wrapper.find('[data-testid="er-export-svg-btn"]').trigger('click')
    await flushPromises()
    expect(createObjUrlSpy).toHaveBeenCalledTimes(1)
    expect(revokeObjUrlSpy).toHaveBeenCalledWith('blob:hesper-er-test')
    expect(uiStore.toasts.some((t) => t.message.includes('导出 SVG'))).toBe(true)

    // Copy SVG source directly
    await wrapper.find('[data-testid="er-copy-svg-btn"]').trigger('click')
    await flushPromises()
    const svgCopied = copySpy.mock.calls[copySpy.mock.calls.length - 1][0]
    expect(svgCopied).toContain('<svg xmlns="http://www.w3.org/2000/svg"')

    // Jump to Table Browse & Table Designer from card quick buttons
    const usersCard = wrapper.find('[data-table-name="users"]')
    await usersCard.find('[data-testid="er-card-browse-btn"]').trigger('click')
    expect(browseSpy).toHaveBeenCalledWith('conn-1', 'app_db', 'public', 'users')

    await usersCard.find('[data-testid="er-card-design-btn"]').trigger('click')
    expect(designerSpy).toHaveBeenCalledWith('conn-1', 'app_db', 'public', 'users')
  })

  it('shows honest truncation, warning, empty, and error states', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()
    connStore.connections = [makeConn()]
    connStore.activeMap['conn-1'] = makeConnectResult({ currentSchema: 'public' })
    schemaStore.schemasMap[schemaStore.dbKey('conn-1', 'app_db')] = ['public']

    // 1. Truncated + warnings + external FK banners
    const getER = vi.spyOn(api, 'getSchemaERGraph').mockResolvedValue(
      makeSampleERGraph({
        truncated: true,
        totalTables: 320,
        warnings: ['表 secret_audit 缺少元数据权限，已跳过详细列探测', '已按上限截断展示前 200 张表'],
      }),
    )

    const wrapper = mount(ERDiagramView, { props: { tab: makeERTab() } })
    await flushPromises()

    expect(wrapper.find('[data-testid="er-truncated-banner"]').text()).toContain('320')
    expect(wrapper.find('[data-testid="er-warnings-banner"]').text()).toContain('secret_audit')
    expect(wrapper.find('[data-testid="er-external-fk-banner"]').exists()).toBe(true)
    wrapper.unmount()

    // 2. Empty schema state
    getER.mockResolvedValueOnce(makeSampleERGraph({ tables: [], edges: [], totalTables: 0 }))
    const emptyWrap = mount(ERDiagramView, { props: { tab: makeERTab() } })
    await flushPromises()
    expect(emptyWrap.find('[data-testid="er-empty-state"]').exists()).toBe(true)
    emptyWrap.unmount()

    // 3. Error state
    getER.mockRejectedValueOnce({
      code: ErrorCode.ErrAuthFailed,
      message: '当前账号无权读取该 Schema 元数据',
      retrySafe: false,
    })
    const errWrap = mount(ERDiagramView, { props: { tab: makeERTab() } })
    await flushPromises()
    expect(errWrap.find('[data-testid="er-error-state"]').text()).toContain('无权读取')
    errWrap.unmount()

    // 4. Schema switch failure clears stale tables instead of showing previous schema tables under new schema title
    schemaStore.schemasMap[schemaStore.dbKey('conn-1', 'app_db')] = ['public', 'restricted']
    getER
      .mockResolvedValueOnce(makeSampleERGraph({ schema: 'public' }))
      .mockRejectedValueOnce({
        code: ErrorCode.ErrAuthFailed,
        message: '无权访问 restricted Schema',
        retrySafe: false,
      })
    const switchWrap = mount(ERDiagramView, { props: { tab: makeERTab({ id: 'er-switch-fail', schema: 'public' }) } })
    await flushPromises()
    expect(switchWrap.findAll('[data-testid="er-table-card"]').length).toBe(6)

    await switchWrap.find('[data-testid="er-schema-select"]').setValue('restricted')
    await flushPromises()
    expect(switchWrap.findAll('[data-testid="er-table-card"]').length).toBe(0)
    expect(switchWrap.find('[data-testid="er-error-state"]').text()).toContain('无权访问 restricted')
    switchWrap.unmount()

    // 5. Refresh failure on an empty schema surfaces er-error-state instead of hiding behind er-empty-state
    getER
      .mockResolvedValueOnce(makeSampleERGraph({ tables: [], edges: [], totalTables: 0 }))
      .mockRejectedValueOnce({
        code: ErrorCode.ErrConnectionFailed,
        message: '刷新空库时连接中断',
        retrySafe: true,
      })
    const emptyErrWrap = mount(ERDiagramView, { props: { tab: makeERTab({ id: 'er-empty-refresh-err' }) } })
    await flushPromises()
    expect(emptyErrWrap.find('[data-testid="er-empty-state"]').exists()).toBe(true)

    await emptyErrWrap.find('[data-testid="er-refresh-btn"]').trigger('click')
    await flushPromises()
    expect(emptyErrWrap.find('[data-testid="er-error-state"]').text()).toContain('刷新空库时连接中断')
    emptyErrWrap.unmount()
  })

  it('handles CodeRabbit fixes: prototype table names, explicit schema preservation, vetoed disconnect loading release, epoch invalidation, constrained external banner, refresh merge, keyboard selection, and deferred initial fit', async () => {
    const connStore = useConnectionsStore()
    const schemaStore = useSchemaStore()

    connStore.connections = [makeConn()]
    connStore.activeMap['conn-1'] = makeConnectResult({ currentSchema: 'public' })
    schemaStore.schemasMap[schemaStore.dbKey('conn-1', 'app_db')] = ['public']

    // A. Explicit requested schema not in cached schemasMap is preserved (never silently replaced with 'public')
    const explicitSpy = vi.spyOn(api, 'getSchemaERGraph').mockResolvedValueOnce(
      makeSampleERGraph({ schema: 'custom_missing', tables: [], edges: [] }),
    )
    const explicitWrap = mount(ERDiagramView, {
      props: { tab: makeERTab({ id: 'er-explicit', schema: 'custom_missing' }) },
    })
    await flushPromises()
    expect(explicitSpy).toHaveBeenCalledWith({
      connectionId: 'conn-1',
      database: 'app_db',
      schema: 'custom_missing',
    })
    explicitWrap.unmount()

    // B. Table named __proto__ / constructor + >6 external FKs banner toggle + keyboard card select button
    const extEdges: EREdge[] = Array.from({ length: 8 }, (_, idx) => ({
      id: `ext-${idx}`,
      name: `fk_ext_${idx}`,
      sourceTable: 'constructor',
      sourceColumns: ['ref_id'],
      targetSchema: 'shared',
      targetTable: `ext_tbl_${idx}`,
      targetColumns: ['id'],
      cardinality: '1:N',
      crossSchema: true,
      externalTarget: true,
    }))
    const protoViewGraph = makeSampleERGraph({
      tables: [
        {
          name: '__proto__',
          estimatedRows: 1,
          primaryKeys: ['id'],
          columns: [
            { name: 'id', dataType: 'int', nullable: false, isPrimaryKey: true, isForeignKey: false, isUnique: true },
          ],
        },
        {
          name: 'constructor',
          estimatedRows: 2,
          primaryKeys: ['id'],
          columns: [
            { name: 'id', dataType: 'int', nullable: false, isPrimaryKey: true, isForeignKey: false, isUnique: true },
            { name: 'ref_id', dataType: 'int', nullable: true, isPrimaryKey: false, isForeignKey: true, isUnique: false },
          ],
        },
      ],
      edges: extEdges,
    })
    explicitSpy.mockResolvedValueOnce(protoViewGraph)
    const protoWrap = mount(ERDiagramView, { props: { tab: makeERTab({ id: 'er-proto' }) } })
    await flushPromises()
    expect(protoWrap.findAll('[data-testid="er-table-card"]').length).toBe(2)
    // Constrained external FK banner shows 6 chips initially and expands to 8 on toggle
    expect(protoWrap.findAll('[data-testid="er-external-fk-chip"]').length).toBe(6)
    await protoWrap.get('[data-testid="er-external-fk-toggle-btn"]').trigger('click')
    expect(protoWrap.findAll('[data-testid="er-external-fk-chip"]').length).toBe(8)
    // Keyboard focusable native button selects table into inspector
    const selectBtn = protoWrap.find('[data-table-name="constructor"] [data-testid="er-card-select-btn"]')
    expect(selectBtn.element.tagName).toBe('BUTTON')
    await selectBtn.trigger('click')
    expect(protoWrap.find('[data-testid="er-inspector-table"]').text()).toContain('constructor')
    protoWrap.unmount()

    // C. Vetoed disconnect (isPendingTeardown flips true mid-flight) releases loading cleanly without publishing stale graph
    let resolveTeardownER!: (val: ERGraphResult) => void
    explicitSpy.mockImplementationOnce(
      () => new Promise<ERGraphResult>((resolve) => {
        resolveTeardownER = resolve
      }),
    )
    const pendingTeardownRef = { value: false }
    const teardownSpy = vi.spyOn(connStore, 'isPendingTeardown').mockImplementation(() => pendingTeardownRef.value)
    const tdWrap = mount(ERDiagramView, { props: { tab: makeERTab({ id: 'er-teardown' }) } })
    await nextTick()
    expect(tdWrap.find('[data-testid="er-loading-state"]').exists()).toBe(true)
    pendingTeardownRef.value = true
    resolveTeardownER(makeSampleERGraph())
    await flushPromises()
    expect(tdWrap.find('[data-testid="er-loading-state"]').exists()).toBe(false)
    expect(tdWrap.findAll('[data-testid="er-table-card"]').length).toBe(0)
    tdWrap.unmount()
    teardownSpy.mockRestore()

    // D. Connection epoch change discards in-flight response, shows stale prompt, and reloads cleanly; ordinary tab switches preserve graph
    let resolveInFlight!: (val: ERGraphResult) => void
    explicitSpy.mockImplementationOnce(
      () => new Promise<ERGraphResult>((resolve) => {
        resolveInFlight = resolve
      }),
    )
    vi.spyOn(api, 'saveConnection').mockResolvedValue(makeConn({ name: 'prod-pg-edited' }))
    vi.spyOn(api, 'listConnections').mockResolvedValue([makeConn({ name: 'prod-pg-edited' })])
    vi.spyOn(api, 'connect').mockResolvedValue(makeConnectResult({ currentSchema: 'public' }))
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue(makeSchemaInfos(['public']))

    const epochWrap = mount(ERDiagramView, {
      props: { tab: makeERTab({ id: 'er-epoch' }), active: false },
    })
    await nextTick()
    // Simulate connection config edit bumping connection epoch while ER request is in flight
    await connStore.saveConnection({
      id: 'conn-1',
      name: 'prod-pg-edited',
      driver: EngineType.EnginePostgres,
      envColor: 'red',
      readOnly: false,
      params: makeConn().params,
      updatePassword: false,
    })
    await nextTick()
    expect(epochWrap.find('[data-testid="er-stale-state"]').text()).toContain('连接配置已更新，请重新加载 ER 图')

    // Old in-flight response arrives after epoch bump -> must be discarded
    resolveInFlight(makeSampleERGraph())
    await flushPromises()
    expect(epochWrap.find('[data-testid="er-stale-state"]').exists()).toBe(true)
    expect(epochWrap.findAll('[data-testid="er-table-card"]').length).toBe(0)

    // Clicking reload loads fresh graph; hidden tab defers initial fit until active becomes true, and subsequent switches keep user zoom
    explicitSpy.mockResolvedValueOnce(makeSampleERGraph())
    await epochWrap.get('[data-testid="er-stale-reload-btn"]').trigger('click')
    await flushPromises()
    expect(epochWrap.findAll('[data-testid="er-table-card"]').length).toBe(6)

    // Tab becomes active -> deferred initial fit runs once
    await epochWrap.setProps({ active: true })
    await flushPromises()
    await epochWrap.get('[data-testid="er-zoom-in-btn"]').trigger('click')
    const customZoom = epochWrap.get('[data-testid="er-zoom-readout"]').text()
    // Ordinary tab hide & show preserves graph and user zoom without invalidation or refit
    await epochWrap.setProps({ active: false })
    await epochWrap.setProps({ active: true })
    await flushPromises()
    expect(epochWrap.find('[data-testid="er-stale-state"]').exists()).toBe(false)
    expect(epochWrap.get('[data-testid="er-zoom-readout"]').text()).toBe(customZoom)

    // E. Refresh with newly added table preserves dragged card coordinates and places new table without overlap
    const ordersCard = epochWrap.get('[data-table-name="orders"]')
    const ordersHeader = ordersCard.get('[data-testid="er-table-card-header"]')
    const styleBeforeDrag = ordersCard.attributes('style')
    await ordersHeader.trigger('pointerdown', { button: 0, clientX: 100, clientY: 100 })
    window.dispatchEvent(new PointerEvent('pointermove', { clientX: 180, clientY: 140 }))
    window.dispatchEvent(new PointerEvent('pointerup', { clientX: 180, clientY: 140 }))
    await nextTick()
    const draggedStyle = ordersCard.attributes('style')
    expect(draggedStyle).not.toBe(styleBeforeDrag)

    const refreshedWithNew = makeSampleERGraph({
      tables: [
        ...makeSampleERGraph().tables,
        {
          name: 'payments',
          schema: 'public',
          estimatedRows: 400,
          primaryKeys: ['id'],
          columns: [
            { name: 'id', dataType: 'bigint', nullable: false, isPrimaryKey: true, isForeignKey: false, isUnique: true },
          ],
        },
      ],
    })
    explicitSpy.mockResolvedValueOnce(refreshedWithNew)
    await epochWrap.get('[data-testid="er-refresh-btn"]').trigger('click')
    await flushPromises()
    expect(epochWrap.findAll('[data-testid="er-table-card"]').length).toBe(7)
    expect(epochWrap.get('[data-table-name="orders"]').attributes('style')).toBe(draggedStyle)
    expect(epochWrap.find('[data-table-name="payments"]').exists()).toBe(true)
    epochWrap.unmount()

    // F. Oracle fixedDatabase service edit FREEPDB1 -> OTHERPDB reloads against OTHERPDB and syncs tab metadata
    const oraInitial = makeOracleConn('ora-edit', true)
    const oraEdited = makeOracleConn('ora-edit', true)
    oraEdited.params.defaultDatabase = 'OTHERPDB'
    connStore.connections = [oraInitial]
    connStore.activeMap['ora-edit'] = makeOracleConnectResult('ora-edit')
    schemaStore.schemasMap[schemaStore.dbKey('ora-edit', 'FREEPDB1')] = ['HESPER_OWNER']

    const oraER = vi
      .spyOn(api, 'getSchemaERGraph')
      .mockResolvedValueOnce(makeSampleERGraph({ engine: EngineType.EngineOracle, database: 'FREEPDB1', schema: 'HESPER_OWNER' }))
      .mockResolvedValueOnce(makeSampleERGraph({ engine: EngineType.EngineOracle, database: 'OTHERPDB', schema: 'HESPER_OWNER' }))
    vi.spyOn(api, 'saveConnection').mockResolvedValue(oraEdited)
    vi.spyOn(api, 'listConnections').mockResolvedValue([oraEdited])
    vi.spyOn(api, 'connect').mockResolvedValue({
      ...makeOracleConnectResult('ora-edit'),
      currentDb: 'OTHERPDB',
      currentSchema: 'HESPER_OWNER',
    })
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue(makeSchemaInfos(['HESPER_OWNER']))

    const wsStore = useWorkspaceStore()
    const oraTab = wsStore.openERDiagram('ora-edit', 'FREEPDB1', 'HESPER_OWNER')!
    const oraWrap = mount(ERDiagramView, { props: { tab: oraTab } })
    await flushPromises()
    expect(oraER).toHaveBeenCalledWith({
      connectionId: 'ora-edit',
      database: 'FREEPDB1',
      schema: 'HESPER_OWNER',
    })

    await connStore.saveConnection({
      id: 'ora-edit',
      name: oraEdited.name,
      driver: EngineType.EngineOracle,
      envColor: 'amber',
      readOnly: true,
      params: oraEdited.params,
      updatePassword: false,
    })
    await nextTick()
    expect(oraWrap.find('[data-testid="er-stale-state"]').exists()).toBe(true)

    await oraWrap.get('[data-testid="er-stale-reload-btn"]').trigger('click')
    await flushPromises()
    expect(oraER).toHaveBeenLastCalledWith({
      connectionId: 'ora-edit',
      database: 'OTHERPDB',
      schema: 'HESPER_OWNER',
    })
    expect(oraTab.database).toBe('OTHERPDB')
    expect(oraTab.title).toContain('OTHERPDB')
    expect(oraWrap.findAll('[data-testid="er-table-card"]').length).toBe(6)
    oraWrap.unmount()
  })
})

describe('ER workspace store, entry points & isPendingTeardown guard', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.restoreAllMocks()
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('reuses existing ERTab for the same (connId, db, schema) and blocks opening during isPendingTeardown', () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()

    connStore.connections = [makeConn()]
    connStore.activeMap['conn-1'] = makeConnectResult({ currentSchema: 'public' })

    const first = wsStore.openERDiagram('conn-1', 'app_db', 'public')
    expect(first).not.toBeNull()
    expect(first!.kind).toBe('er')
    expect(wsStore.tabs.length).toBe(1)

    // Same scope reuses tab
    const reused = wsStore.openERDiagram('conn-1', 'app_db', 'public')
    expect(reused?.id).toBe(first!.id)
    expect(wsStore.tabs.length).toBe(1)

    // Different schema creates separate tab
    const second = wsStore.openERDiagram('conn-1', 'app_db', 'analytics')
    expect(second?.id).not.toBe(first!.id)
    expect(wsStore.tabs.length).toBe(2)

    // Guarded when connection teardown is in progress
    vi.spyOn(connStore, 'isPendingTeardown').mockReturnValue(true)
    const blocked = wsStore.openERDiagram('conn-1', 'app_db', 'billing')
    expect(blocked).toBeNull()
    expect(wsStore.tabs.length).toBe(2)
  })

  it('wires DatabaseOverviewView, ExplorerSidebar, CommandPalette, and App.vue entry points to ERTab', async () => {
    const restoreViewport = mockVirtualViewport()
    try {
      const connStore = useConnectionsStore()
      const schemaStore = useSchemaStore()
      const wsStore = useWorkspaceStore()
      const uiStore = useUiStore()

      const pgConn = makeConn({ id: 'conn-1', name: 'prod-pg', readOnly: true })
      connStore.connections = [pgConn]
      connStore.activeMap['conn-1'] = makeConnectResult({ connectionId: 'conn-1', currentSchema: 'public' })
      vi.spyOn(api, 'listSchemas').mockResolvedValue(['public', 'analytics'])
      vi.spyOn(api, 'listSchemaInfos').mockResolvedValue(makeSchemaInfos(['public', 'analytics']))
      vi.spyOn(api, 'listTables').mockResolvedValue([])
      vi.spyOn(api, 'listViews').mockResolvedValue([])
      vi.spyOn(api, 'listSequences').mockResolvedValue([])
      vi.spyOn(api, 'listConnections').mockResolvedValue([pgConn])
      vi.spyOn(api, 'getSchemaERGraph').mockResolvedValue(makeSampleERGraph())

      schemaStore.databasesMap['conn-1'] = [{ name: 'app_db', isSystem: false }]
      await schemaStore.loadSchemas('conn-1', 'app_db')
      schemaStore.objectsMap[schemaStore.objKey('conn-1', 'app_db', 'public')] = {
        tables: [{ database: 'app_db', schema: 'public', name: 'users', engine: '', estimatedRows: 10, comment: '' }],
        views: [],
        sequences: [],
        loaded: true,
        loading: false,
      }

      // 1. DatabaseOverviewView header "ER 图" button (works even on readOnly connections)
      const ovTab: OverviewTab = reactive({
        id: 'ov-1',
        kind: 'overview',
        title: 'app_db.public',
        connectionId: 'conn-1',
        database: 'app_db',
        schema: 'public',
        activeSection: 'tables',
        searchQuery: '',
      })
      wsStore.tabs.push(ovTab)
      wsStore.setActiveTab(ovTab.id)

      const ovWrap = mount(DatabaseOverviewView, { props: { tab: ovTab, active: true } })
      await nextTick()
      const erBtn = ovWrap.get('[data-testid="overview-er-diagram-btn"]')
      expect((erBtn.element as HTMLButtonElement).disabled).toBe(false)
      await erBtn.trigger('click')
      expect(wsStore.activeTab?.kind).toBe('er')
      expect(wsStore.activeTab?.schema).toBe('public')
      ovWrap.unmount()

      // 2. ExplorerSidebar DB & Schema context menu "查看 ER 图"
      wsStore.tabs.splice(0, wsStore.tabs.length)
      const sidebarWrap = mount(ExplorerSidebar)
      await sidebarWrap.get('[data-testid="explorer-conn-chevron"]').trigger('click')
      await nextTick()
      await sidebarWrap.get('[data-testid="explorer-db-chevron"]').trigger('click')
      await flushPromises()

      // Database node context menu includes "查看 ER 图"
      await sidebarWrap.get('[data-testid="explorer-db-row"]').trigger('contextmenu')
      await nextTick()
      expect(sidebarWrap.find('[data-testid="explorer-ctx-er-diagram"]').exists()).toBe(true)

      // Schema node context menu opens ERTab scoped to 'analytics'
      const schemaRows = sidebarWrap.findAll('[data-testid="explorer-schema-row"]')
      const analyticsRow = schemaRows.find((r) => r.text().includes('analytics'))
      expect(analyticsRow).toBeDefined()
      await analyticsRow!.trigger('contextmenu')
      await nextTick()
      await sidebarWrap.get('[data-testid="explorer-ctx-er-diagram"]').trigger('click')
      expect(wsStore.activeTab?.kind).toBe('er')
      expect(wsStore.activeTab?.schema).toBe('analytics')
      sidebarWrap.unmount()

      // 3a. CommandPalette inherits active tab scope ('analytics') even when connection default is 'public'
      wsStore.tabs.splice(0, wsStore.tabs.length)
      const analyticsOv: OverviewTab = reactive({
        id: 'ov-analytics',
        kind: 'overview',
        title: 'app_db.analytics',
        connectionId: 'conn-1',
        database: 'app_db',
        schema: 'analytics',
        activeSection: 'tables',
        searchQuery: '',
      })
      wsStore.tabs.push(analyticsOv)
      wsStore.setActiveTab(analyticsOv.id)

      uiStore.openCommandPalette()
      const paletteWrap = mount(CommandPalette)
      await nextTick()
      const erCmd = paletteWrap
        .findAll('button')
        .find((b) => b.text().includes('查看 ER 图'))
      expect(erCmd).toBeDefined()
      await erCmd!.trigger('click')
      expect(wsStore.activeTab?.kind).toBe('er')
      expect(wsStore.activeTab?.connectionId).toBe('conn-1')
      expect(wsStore.activeTab?.database).toBe('app_db')
      expect(wsStore.activeTab?.schema).toBe('analytics')
      paletteWrap.unmount()

      // 3b. CommandPalette blocks unconfirmed OverviewTab schema on schema-bearing engines instead of silently loading default
      wsStore.tabs.splice(0, wsStore.tabs.length)
      const unconfirmedOv: OverviewTab = reactive({
        id: 'ov-unconfirmed',
        kind: 'overview',
        title: 'app_db',
        connectionId: 'conn-1',
        database: 'app_db',
        schema: '',
        desiredSchema: 'analytics',
        activeSection: 'tables',
        searchQuery: '',
      })
      wsStore.tabs.push(unconfirmedOv)
      wsStore.setActiveTab(unconfirmedOv.id)
      uiStore.openCommandPalette()
      const guardPaletteWrap = mount(CommandPalette)
      await nextTick()
      const guardErCmd = guardPaletteWrap
        .findAll('button')
        .find((b) => b.text().includes('查看 ER 图'))
      await guardErCmd!.trigger('click')
      expect(wsStore.activeTab?.kind).toBe('overview')
      expect(uiStore.toasts.some((t) => t.message.includes('先确认当前 Schema'))).toBe(true)
      guardPaletteWrap.unmount()

      // 3c. CommandPalette falls back to active connection default scope when no tab is open
      wsStore.tabs.splice(0, wsStore.tabs.length)
      wsStore.activeTabId = ''
      uiStore.openCommandPalette()
      const defaultPaletteWrap = mount(CommandPalette)
      await nextTick()
      const defaultErCmd = defaultPaletteWrap
        .findAll('button')
        .find((b) => b.text().includes('查看 ER 图'))
      await defaultErCmd!.trigger('click')
      expect(wsStore.activeTab?.kind).toBe('er')
      expect(wsStore.activeTab?.connectionId).toBe('conn-1')
      expect(wsStore.activeTab?.database).toBe('app_db')
      expect(wsStore.activeTab?.schema).toBe('public')
      defaultPaletteWrap.unmount()

      // 4. App.vue mounts ERDiagramView for active ERTab
      const appWrap = mount(App, {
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
      expect(appWrap.find('[data-testid="er-diagram-view"]').exists()).toBe(true)
      appWrap.unmount()
    } finally {
      restoreViewport()
    }
  })

  it('opens ER diagram from ExplorerSidebar SQLite connection context menu', async () => {
    const restoreViewport = mockVirtualViewport()
    try {
      const connStore = useConnectionsStore()
      const schemaStore = useSchemaStore()
      const wsStore = useWorkspaceStore()

      connStore.connections = [makeSqliteConn('sqlite-1')]
      connStore.activeMap['sqlite-1'] = makeSqliteConnectResult('sqlite-1')
      schemaStore.objectsMap[schemaStore.objKey('sqlite-1', 'main', '')] = {
        tables: [{ database: 'main', schema: '', name: 'items', engine: '', estimatedRows: 3, comment: '' }],
        views: [],
        sequences: [],
        loaded: true,
        loading: false,
      }

      const sidebarWrap = mount(ExplorerSidebar)
      await flushPromises()

      // Find the SQLite connection node row that handles contextmenu
      const connChevron = sidebarWrap.get('[data-testid="explorer-conn-chevron"]')
      await connChevron.element.parentElement!.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true }))
      await nextTick()

      const erItem = sidebarWrap.find('[data-testid="explorer-ctx-er-diagram"]')
      expect(erItem.exists()).toBe(true)
      await erItem.trigger('click')
      expect(wsStore.activeTab?.kind).toBe('er')
      expect(wsStore.activeTab?.connectionId).toBe('sqlite-1')
      sidebarWrap.unmount()
    } finally {
      restoreViewport()
    }
  })
})
