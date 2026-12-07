<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useVirtualizer } from '@tanstack/vue-virtual'
import {
  ChevronDown,
  ChevronRight,
  Copy,
  Database,
  Edit3,
  Eye,
  FileCode2,
  GitCompareArrows,
  Hash,
  Layers,
  Loader2,
  Network,
  Play,
  Plus,
  Plug,
  PowerOff,
  RefreshCw,
  Search,
  Shield,
  Table2,
  Trash2,
  Wrench,
} from 'lucide-vue-next'
import { parseAppError } from '@/api/client'
import {
  CleanupAction,
  ObjectKind,
  type ConnectionDTO,
  type ConnectResult,
  type DatabaseInfo,
  type ObjectSummary,
  type TableSummary,
} from '@/api/types'
import { useConnectionsStore } from '@/stores/connections'
import { useI18n } from '@/i18n'
import { useSchemaStore } from '@/stores/schema'
import { useSettingsStore } from '@/stores/settings'
import { useTransferStore } from '@/stores/transfer'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore } from '@/stores/workspace'
import { copyToClipboard } from '@/utils/clipboard'
import { connectionEndpointSummary, engineLabel, envColorHex } from '@/utils/format'
import { buildQuickSelectSQL } from '@/utils/tableMeta'

const connStore = useConnectionsStore()
const schemaStore = useSchemaStore()
const transferStore = useTransferStore()
const wsStore = useWorkspaceStore()
const uiStore = useUiStore()
const settings = useSettingsStore()
const { t } = useI18n()

const treeScrollRef = ref<HTMLElement | null>(null)
const filterText = ref('')
const expandedConns = ref<Record<string, boolean>>({})
const expandedDbs = ref<Record<string, boolean>>({})
const expandedSchemas = ref<Record<string, boolean>>({})
const showSystemDbs = ref(false)

// Context menu for tables
const ctxMenu = ref<{
  x: number
  y: number
  connId: string
  db: string
  schema: string
  table: string
} | null>(null)

// Context menu for databases, schemas, and single-file SQLite connections
const scopeCtxMenu = ref<{
  x: number
  y: number
  scope: 'database' | 'schema' | 'sqlite'
  connId: string
  db: string
  schema: string
} | null>(null)
const scopeCtxMenuRef = ref<HTMLElement | null>(null)

const filterQuery = computed(() => filterText.value.trim().toLowerCase())

type TreeNode =
  | { kind: 'connection'; key: string; depth: 0; conn: ConnectionDTO; active?: ConnectResult }
  | { kind: 'database'; key: string; depth: 1; connId: string; db: DatabaseInfo }
  | { kind: 'schema'; key: string; depth: 2; connId: string; db: string; schema: string }
  | { kind: 'loading'; key: string; depth: number; label: string }
  | { kind: 'empty'; key: string; depth: number; label: string }
  | { kind: 'table'; key: string; depth: number; connId: string; db: string; schema: string; table: TableSummary }
  | { kind: 'view'; key: string; depth: number; connId: string; db: string; schema: string; view: ObjectSummary }
  | { kind: 'sequence'; key: string; depth: number; connId: string; db: string; schema: string; sequence: ObjectSummary }

function visibleDatabases(connId: string): DatabaseInfo[] {
  const list = schemaStore.databasesMap[connId] ?? []
  if (showSystemDbs.value) return list
  const userDbs = list.filter((d) => !d.isSystem)
  return userDbs.length > 0 ? userDbs : list
}

function matchesFilter(name: string): boolean {
  return !filterQuery.value || name.toLowerCase().includes(filterQuery.value)
}

function viewDefinitionsOnly(connId: string): boolean {
  return Boolean(connStore.getActive(connId)?.capabilities.viewDefinitionsOnly)
}

function viewsDefinitionOnly(connId: string): boolean {
  const caps = connStore.getActive(connId)?.capabilities
  return Boolean(caps?.viewDefinitionsOnly || caps?.viewsDefinitionOnly)
}

function isFixedDatabase(connId: string): boolean {
  return Boolean(connStore.getActive(connId)?.capabilities.fixedDatabase)
}

function scopeHasSchemas(connId: string): boolean {
  const active = connStore.getActive(connId)
  if (active) return Boolean(active.capabilities.hasSchemas)
  const driver = connStore.getConnection(connId)?.driver
  return driver === 'postgres' || driver === 'oracle'
}

function formatActiveEndpointTooltip(conn: ConnectionDTO, active?: ConnectResult): string {
  if (conn.driver === 'sqlite') return conn.params.filePath || conn.name
  const base = connectionEndpointSummary(conn)
  if (!active) return base
  const parts = [base]
  if (active.serverPdb) parts.push(`PDB: ${active.serverPdb}`)
  if (active.serverService) parts.push(`Service: ${active.serverService}`)
  if (active.currentSchema) parts.push(`Owner: ${active.currentSchema}`)
  if (active.transportMode) parts.push(t('wb.common.transportLabel', { mode: active.transportMode }))
  return parts.join(' · ')
}

function usesViewDefApi(connId: string): boolean {
  if (viewsDefinitionOnly(connId)) return true
  const active = connStore.getActive(connId)
  const driver = active?.detectedType ?? connStore.getConnection(connId)?.driver
  return driver === 'oracle'
}

function openViewDefinition(node: Extract<TreeNode, { kind: 'view' }>) {
  uiStore.openTableDdl({
    kind: usesViewDefApi(node.connId) ? 'view' : undefined,
    connectionId: node.connId,
    database: node.db,
    schema: node.schema,
    table: node.view.name,
  })
}

function openView(node: Extract<TreeNode, { kind: 'view' }>) {
  if (viewsDefinitionOnly(node.connId)) {
    openViewDefinition(node)
    return
  }
  const objectKind = node.view.kind === 'matview' ? 'mview' : 'view'
  void wsStore.openTableBrowse(node.connId, node.db, node.schema, node.view.name, objectKind)
}

function pushObjectNodes(
  nodes: TreeNode[],
  connId: string,
  db: string,
  schema: string,
  depth: number,
  showEmptyHint: boolean,
) {
  const key = schemaStore.objKey(connId, db, schema)
  const objs = schemaStore.objectsMap[key]

  if (objs?.loading) {
    nodes.push({ kind: 'loading', key: `loading::${key}`, depth, label: t('wb.explorer.loading') })
    return
  }

  const tables = (objs?.tables ?? []).filter((t) => matchesFilter(t.name))
  const views = (objs?.views ?? []).filter((v) => matchesFilter(v.name))
  const sequences = (objs?.sequences ?? []).filter((s) => matchesFilter(s.name))

  for (const table of tables) {
    nodes.push({ kind: 'table', key: `tbl::${key}::${table.name}`, depth, connId, db, schema, table })
  }
  for (const view of views) {
    nodes.push({ kind: 'view', key: JSON.stringify(['view', connId, db, schema, view.name]), depth, connId, db, schema, view })
  }
  for (const sequence of sequences) {
    nodes.push({ kind: 'sequence', key: `seq::${key}::${sequence.name}`, depth, connId, db, schema, sequence })
  }

  if (
    showEmptyHint &&
    !filterQuery.value &&
    objs?.loaded &&
    tables.length === 0 &&
    views.length === 0 &&
    sequences.length === 0
  ) {
    nodes.push({
      kind: 'empty',
      key: `empty::${key}`,
      depth,
      label: viewDefinitionsOnly(connId) ? t('wb.explorer.emptyViews') : t('wb.explorer.emptyObjects'),
    })
  }
}

/**
 * Flattens all expanded connections, databases, schemas, and objects into one reactive array
 * for O(viewport) virtualized rendering via @tanstack/vue-virtual (docs/03).
 */
const flatNodes = computed<TreeNode[]>(() => {
  const nodes: TreeNode[] = []

  for (const conn of connStore.connections) {
    const active = connStore.activeMap[conn.id]
    nodes.push({ kind: 'connection', key: `conn::${conn.id}`, depth: 0, conn, active })

    if (!active || !expandedConns.value[conn.id]) continue

    // Single-file engine without multiple databases (e.g. SQLite)
    if (!active.capabilities.hasDatabases) {
      const db = schemaStore.resolveEffectiveDatabase(conn.id)
      pushObjectNodes(nodes, conn.id, db, '', 1, true)
      continue
    }

    // Multi-database engines (MySQL / MariaDB / PostgreSQL)
    for (const db of visibleDatabases(conn.id)) {
      const dKey = schemaStore.dbKey(conn.id, db.name)
      nodes.push({ kind: 'database', key: `db::${dKey}`, depth: 1, connId: conn.id, db })

      if (!expandedDbs.value[dKey]) continue

      if (active.capabilities.hasSchemas) {
        const schemas = schemaStore.schemasMap[dKey] ?? []
        for (const sch of schemas) {
          const sKey = schemaStore.objKey(conn.id, db.name, sch)
          nodes.push({ kind: 'schema', key: `sch::${sKey}`, depth: 2, connId: conn.id, db: db.name, schema: sch })
          if (expandedSchemas.value[sKey]) {
            pushObjectNodes(nodes, conn.id, db.name, sch, 3, false)
          }
        }
      } else {
        pushObjectNodes(nodes, conn.id, db.name, '', 2, false)
      }
    }
  }

  return nodes
})

const treeVirtualizer = useVirtualizer(
  computed(() => ({
    count: flatNodes.value.length,
    getScrollElement: () => treeScrollRef.value,
    getItemKey: (index: number) => flatNodes.value[index]?.key ?? index,
    estimateSize: (index: number) =>
      flatNodes.value[index]?.kind === 'connection'
        ? settings.densityMetrics.treeConnHeight
        : settings.densityMetrics.treeItemHeight,
    overscan: 16,
    initialRect: { width: 280, height: 600 },
  })),
)

watch([flatNodes, () => settings.fontScale], () => {
  treeVirtualizer.value.measure()
})

const activeBrowseTarget = computed(() => {
  const tab = wsStore.activeTab
  if (!tab || tab.kind !== 'browse') return null
  return {
    tabId: tab.id,
    connId: tab.connectionId,
    db: tab.database,
    schema: tab.schema,
    table: tab.table,
  }
})

function isActiveBrowseNode(node: TreeNode): boolean {
  const target = activeBrowseTarget.value
  if (!target) return false
  if (node.kind !== 'table' && node.kind !== 'view') return false
  const name = node.kind === 'table' ? node.table.name : node.view.name
  if (node.connId !== target.connId || name !== target.table || node.schema !== target.schema) {
    return false
  }
  const active = connStore.getActive(node.connId)
  if (active && !active.capabilities.hasDatabases) {
    return true
  }
  return node.db === target.db
}

const activeOverviewTarget = computed(() => {
  const tab = wsStore.activeTab
  if (!tab || tab.kind !== 'overview') return null
  return {
    connId: tab.connectionId,
    db: tab.database,
    schema: tab.schema,
  }
})

function isActiveOverviewNode(node: TreeNode): boolean {
  const target = activeOverviewTarget.value
  if (!target) return false
  if (node.kind === 'connection') {
    return Boolean(node.active && !node.active.capabilities.hasDatabases && node.conn.id === target.connId)
  }
  if (node.kind === 'database') {
    const active = connStore.getActive(node.connId)
    if (active?.capabilities.hasSchemas) return false
    return node.connId === target.connId && node.db.name === target.db
  }
  if (node.kind === 'schema') {
    return node.connId === target.connId && node.db === target.db && node.schema === target.schema
  }
  return false
}

function scrollNodeIntoView(idx: number) {
  if (idx < 0) return
  const el = treeScrollRef.value
  const existing = treeVirtualizer.value.getVirtualItems().find((item) => item.index === idx)
  if (el && existing && el.clientHeight > 0) {
    const top = el.scrollTop
    const bottom = top + el.clientHeight
    if (existing.start >= top && existing.end <= bottom) {
      return
    }
  }
  treeVirtualizer.value.scrollToIndex(idx, { align: 'center' })
}

let browseSyncSeq = 0

async function syncExplorerToActiveBrowseTab(target: NonNullable<typeof activeBrowseTarget.value>) {
  const seq = ++browseSyncSeq
  const active = connStore.getActive(target.connId)
  if (!active) return

  expandedConns.value[target.connId] = true

  if (active.capabilities.hasDatabases) {
    const allDbs = schemaStore.databasesMap[target.connId] ?? []
    const dbInfo = allDbs.find((d) => d.name === target.db)
    if (dbInfo?.isSystem && !showSystemDbs.value) {
      showSystemDbs.value = true
    }

    const dKey = schemaStore.dbKey(target.connId, target.db)
    expandedDbs.value[dKey] = true

    if (active.capabilities.hasSchemas) {
      const capturedConnEpoch = connStore.getConnectionEpoch(target.connId)
      const capturedEvictSeq = schemaStore.getDatabaseEvictSeq(target.connId, target.db)
      const isSyncStillValid = () =>
        seq === browseSyncSeq &&
        connStore.getConnectionEpoch(target.connId) === capturedConnEpoch &&
        schemaStore.getDatabaseEvictSeq(target.connId, target.db) === capturedEvictSeq

      for (let attempt = 0; attempt < 8 && !schemaStore.hasFreshSchemas(target.connId, target.db); attempt++) {
        if (!isSyncStillValid()) return
        const pending = schemaStore.pendingSchemas(target.connId, target.db)
        const p = pending ?? schemaStore.loadSchemas(target.connId, target.db)
        const waitedSeq = schemaStore.getSchemaSeq(target.connId, target.db)
        const race = await schemaStore.awaitSchemaLoad(target.connId, target.db, p, waitedSeq)
        if (!isSyncStillValid()) return
        if (race.kind === 'err') return
        if (race.kind === 'done' && race.list !== null) break
        if (race.kind === 'wakeup' && schemaStore.hasFreshSchemas(target.connId, target.db)) break
        if (race.kind === 'wakeup' && schemaStore.getLatestSchemaFailure(target.connId, target.db, waitedSeq)) return
      }
      if (!isSyncStillValid()) return
      const freshSchemas = schemaStore.schemasMap[dKey] ?? []
      if (target.schema && schemaStore.hasFreshSchemas(target.connId, target.db) && freshSchemas.includes(target.schema)) {
        const sKey = schemaStore.objKey(target.connId, target.db, target.schema)
        expandedSchemas.value[sKey] = true
        if (!schemaStore.objectsMap[sKey]?.loaded) {
          await schemaStore.loadObjects(target.connId, target.db, target.schema).catch(() => {})
          if (!isSyncStillValid()) return
        }
      }
    } else {
      const oKey = schemaStore.objKey(target.connId, target.db, '')
      if (!schemaStore.objectsMap[oKey]?.loaded) {
        await schemaStore.loadObjects(target.connId, target.db, '').catch(() => {})
        if (seq !== browseSyncSeq) return
      }
    }
  } else {
    const db = schemaStore.resolveEffectiveDatabase(target.connId)
    const oKey = schemaStore.objKey(target.connId, db, '')
    if (!schemaStore.objectsMap[oKey]?.loaded) {
      await schemaStore.loadObjects(target.connId, db, '').catch(() => {})
      if (seq !== browseSyncSeq) return
    }
  }

  await nextTick()
  if (seq !== browseSyncSeq) return
  treeVirtualizer.value.measure()
  const idx = flatNodes.value.findIndex((node) => isActiveBrowseNode(node))
  scrollNodeIntoView(idx)
}

watch(
  activeBrowseTarget,
  (target) => {
    if (!target) {
      browseSyncSeq++
      return
    }
    void syncExplorerToActiveBrowseTab(target)
  },
  { immediate: true },
)

const visibleTreeRows = computed(() => {
  const nodes = flatNodes.value
  return treeVirtualizer.value
    .getVirtualItems()
    .flatMap((vItem) => {
      const node = nodes[vItem.index]
      return node ? [{ vItem, node }] : []
    })
})
const totalTreeHeight = computed(() => treeVirtualizer.value.getTotalSize())

function indentPx(depth: number): number {
  return depth === 0 ? 8 : 8 + depth * 14
}

function toggleConnExpandOnly(connId: string) {
  expandedConns.value[connId] = !expandedConns.value[connId]
}

async function onClickConnNode(conn: ConnectionDTO) {
  const active = connStore.getActive(conn.id)
  if (!active) {
    const res = await connStore.connect(conn.id)
    if (!res || !connStore.getActive(conn.id)) return
    expandedConns.value[conn.id] = true
    if (res.capabilities.hasDatabases) {
      const dbs = schemaStore.databasesMap[conn.id] ?? []
      const defaultDb = res.currentDb || conn.params.defaultDatabase
      const match = dbs.find((d) => d.name === defaultDb) || dbs.find((d) => !d.isSystem)
      if (match) {
        await expandDatabase(conn.id, match.name)
      }
    }
    return
  }
  if (!active.capabilities.hasDatabases) {
    expandedConns.value[conn.id] = true
    const db = schemaStore.resolveEffectiveDatabase(conn.id)
    void wsStore.openDatabaseOverview(conn.id, db)
    return
  }
  expandedConns.value[conn.id] = !expandedConns.value[conn.id]
}

async function expandDatabase(connId: string, dbName: string) {
  const key = schemaStore.dbKey(connId, dbName)
  expandedDbs.value[key] = true
  const active = connStore.getActive(connId)
  if (active?.capabilities.hasSchemas) {
    let schemas: string[] | null = null
    const p = schemaStore.loadSchemas(connId, dbName)
    const reqSeq = schemaStore.getSchemaSeq(connId, dbName)
    try {
      schemas = await p
    } catch (err) {
      schemaStore.notifySchemaLoadFailureOnce(connId, dbName, reqSeq, err)
      return
    }
    if (!schemas) return
    const defaultSchema = schemaStore.resolveDefaultSchema(schemas)
    if (defaultSchema) {
      const sKey = schemaStore.objKey(connId, dbName, defaultSchema)
      expandedSchemas.value[sKey] = true
      await schemaStore.loadObjects(connId, dbName, defaultSchema).catch(() => {})
    }
  } else {
    await schemaStore.loadObjects(connId, dbName, '').catch(() => {})
  }
}

async function toggleDatabase(connId: string, dbName: string) {
  const key = schemaStore.dbKey(connId, dbName)
  if (expandedDbs.value[key]) {
    expandedDbs.value[key] = false
    return
  }
  await expandDatabase(connId, dbName)
}

async function openDatabaseNode(connId: string, dbName: string) {
  if (viewDefinitionsOnly(connId)) {
    await toggleDatabase(connId, dbName)
    return
  }
  const key = schemaStore.dbKey(connId, dbName)
  const shouldExpand = !expandedDbs.value[key]
  if (shouldExpand) {
    expandedDbs.value[key] = true
  }
  const active = connStore.getActive(connId)
  // openDatabaseOverview owns the single schema-list / object-list load and any failure notification so
  // clicking a collapsed database node never notifies twice for the same failed request.
  const tab = await wsStore.openDatabaseOverview(connId, dbName)
  if (shouldExpand && active?.capabilities.hasSchemas && tab?.schema) {
    const sKey = schemaStore.objKey(connId, dbName, tab.schema)
    expandedSchemas.value[sKey] = true
  }
}

async function toggleSchema(connId: string, dbName: string, schemaName: string) {
  const key = schemaStore.objKey(connId, dbName, schemaName)
  if (expandedSchemas.value[key]) {
    expandedSchemas.value[key] = false
    return
  }
  expandedSchemas.value[key] = true
  await schemaStore.loadObjects(connId, dbName, schemaName).catch(() => {})
}

async function openSchemaNode(connId: string, dbName: string, schemaName: string) {
  if (viewDefinitionsOnly(connId)) {
    await toggleSchema(connId, dbName, schemaName)
    return
  }
  const tab = await wsStore.openDatabaseOverview(connId, dbName, schemaName)
  if (tab?.schema === schemaName) {
    const key = schemaStore.objKey(connId, dbName, schemaName)
    expandedSchemas.value[key] = true
  }
}

function refreshConnectionDatabases(connId: string) {
  void schemaStore.loadDatabases(connId, true).catch((err) => {
    const e = parseAppError(err)
    uiStore.notify('error', t('wb.explorer.refreshDbsFailed'), e.message)
  })
}

async function refreshDatabase(connId: string, dbName: string) {
  const active = connStore.getActive(connId)
  if (active?.capabilities.hasSchemas) {
    const p = schemaStore.loadSchemas(connId, dbName, true)
    const reqSeq = schemaStore.getSchemaSeq(connId, dbName)
    try {
      const schemas = await p
      if (!schemas) return
      for (const sch of schemas) {
        const sKey = schemaStore.objKey(connId, dbName, sch)
        if (expandedSchemas.value[sKey]) {
          void schemaStore.loadObjects(connId, dbName, sch, true).catch(() => {})
        }
      }
    } catch (err) {
      schemaStore.notifySchemaLoadFailureOnce(connId, dbName, reqSeq, err)
    }
  } else {
    void schemaStore.loadObjects(connId, dbName, '', true).catch(() => {})
  }
}

function refreshSchema(connId: string, dbName: string, schemaName: string) {
  void schemaStore.loadObjects(connId, dbName, schemaName, true).catch(() => {})
}

function refreshSingleFileObjects(connId: string) {
  const db = schemaStore.resolveEffectiveDatabase(connId)
  void schemaStore.loadObjects(connId, db, '', true).catch(() => {})
}

// Prune stale expanded states whenever databases are dropped/removed from a connection's database list.
watch(
  () => schemaStore.databasesMap,
  (map) => {
    for (const [connId, dbs] of Object.entries(map)) {
      const valid = new Set((dbs ?? []).map((d) => d.name))
      for (const key of Object.keys(expandedDbs.value)) {
        const parsed = schemaStore.parseDbKey(key)
        if (!parsed || parsed[0] !== connId) continue
        if (!valid.has(parsed[1])) {
          delete expandedDbs.value[key]
        }
      }
      for (const key of Object.keys(expandedSchemas.value)) {
        const parsed = schemaStore.parseObjKey(key)
        if (!parsed || parsed[0] !== connId) continue
        if (!valid.has(parsed[1])) {
          delete expandedSchemas.value[key]
        }
      }
    }
  },
  { deep: true },
)

// Prune stale expanded schema states whenever a confirmed schema list removes a schema.
watch(
  () => schemaStore.schemasMap,
  (map) => {
    for (const [dKey, list] of Object.entries(map)) {
      if (!Array.isArray(list)) continue
      const parsedDb = schemaStore.parseDbKey(dKey)
      if (!parsedDb) continue
      const [connId, db] = parsedDb
      const valid = new Set(list)
      for (const key of Object.keys(expandedSchemas.value)) {
        const parsed = schemaStore.parseObjKey(key)
        if (!parsed || parsed[0] !== connId || parsed[1] !== db) continue
        if (!valid.has(parsed[2])) {
          delete expandedSchemas.value[key]
        }
      }
    }
  },
  { deep: true },
)

async function onDisconnect(connId: string) {
  if (wsStore.hasSubmittingTabs(connId)) {
    uiStore.notify(
      'warning',
      t('wb.explorer.disconnectSubmittingTitle'),
      t('wb.explorer.disconnectSubmittingDetail'),
    )
    return
  }
  const hasUnknown = wsStore.hasCommitUnknownTabs(connId)
  const hasActiveTransfer = transferStore.hasActiveTransfers(connId)
  if (hasUnknown || hasActiveTransfer || wsStore.hasDirtyOrRunningTabs(connId)) {
    const conn = connStore.getConnection(connId)
    const connName = conn?.name ?? connId
    const confirmed = await uiStore.requestConfirm({
      title: hasUnknown
        ? t('wb.explorer.disconnectUnknownTitle')
        : hasActiveTransfer
          ? t('wb.explorer.disconnectTransferTitle')
          : t('wb.explorer.disconnectTitle'),
      message: hasUnknown
        ? t('wb.explorer.disconnectUnknownMsg', { name: connName })
        : hasActiveTransfer
          ? t('wb.explorer.disconnectTransferMsg', { name: connName })
          : t('wb.explorer.disconnectDirtyMsg', { name: connName }),
      tone: hasUnknown || hasActiveTransfer ? 'danger' : 'warning',
      confirmLabel: hasActiveTransfer
        ? t('wb.explorer.disconnectCancelTransferBtn')
        : t('wb.explorer.disconnectConfirmBtn'),
      cancelLabel: t('wb.explorer.keepConnectedBtn'),
    })
    if (!confirmed) return
  }
  const disconnected = await connStore.disconnect(connId, {
    canProceed: () => !wsStore.hasSubmittingTabs(connId),
    beforeClose: async () => {
      // Runs AFTER pendingTeardown is set (preventing new TableDesigner Apply from starting):
      // check submitting/applying tabs BEFORE canceling any transfer or closing any tab!
      if (wsStore.hasSubmittingTabs(connId)) {
        uiStore.notify(
          'warning',
          t('wb.explorer.disconnectChangesSubmittingTitle'),
          t('wb.explorer.disconnectSubmittingDetail'),
        )
        return false
      }
      if (hasActiveTransfer || transferStore.hasActiveTransfers(connId)) {
        await transferStore.cancelActiveTransfers(connId)
      }
      if (wsStore.hasSubmittingTabs(connId)) {
        uiStore.notify(
          'warning',
          t('wb.explorer.disconnectChangesSubmittingTitle'),
          t('wb.explorer.disconnectSubmittingDetail'),
        )
        return false
      }
      return wsStore.closeTabsByConnection(connId, { keepUnresolvedDesigner: true })
    },
  })
  if (disconnected) {
    expandedConns.value[connId] = false
  }
}

async function onDelete(conn: ConnectionDTO) {
  if (wsStore.hasSubmittingTabs(conn.id)) {
    uiStore.notify('warning', t('wb.explorer.disconnectSubmittingTitle'), t('wb.explorer.deleteSubmittingDetail'))
    return
  }
  const hasUnknown = wsStore.hasCommitUnknownTabs(conn.id)
  const hasUnresolvedDesigner = wsStore.hasUnresolvedDesignerTabs(conn.id)
  const hasActiveTransfer = transferStore.hasActiveTransfers(conn.id)
  const hasDirty = wsStore.hasDirtyOrRunningTabs(conn.id)
  const confirmed = await uiStore.requestConfirm({
    title:
      hasUnknown && hasUnresolvedDesigner
        ? t('wb.explorer.deleteBothUnknownTitle')
        : hasUnknown
          ? t('wb.explorer.deleteUnknownTitle')
          : hasUnresolvedDesigner
            ? t('wb.explorer.deleteDesignerUnknownTitle')
            : hasActiveTransfer
              ? t('wb.explorer.deleteTransferTitle')
              : t('wb.explorer.deleteConfigTitle'),
    message:
      hasUnknown && hasUnresolvedDesigner
        ? t('wb.explorer.deleteBothUnknownMsg', { name: conn.name })
        : hasUnknown
          ? t('wb.explorer.deleteUnknownMsg', { name: conn.name })
          : hasUnresolvedDesigner
            ? t('wb.explorer.deleteDesignerUnknownMsg', { name: conn.name })
            : hasActiveTransfer
              ? t('wb.explorer.deleteTransferMsg', { name: conn.name })
              : hasDirty
                ? t('wb.explorer.deleteDirtyMsg', { name: conn.name })
                : t('wb.explorer.deletePlainMsg', { name: conn.name }),
    tone: 'danger',
    confirmLabel: t('wb.explorer.deleteConnBtn'),
    cancelLabel: t('wb.common.cancel'),
  })
  if (!confirmed) return
  const deleted = await connStore.deleteConnection(conn.id, {
    canProceed: () => !wsStore.hasSubmittingTabs(conn.id),
    beforeDelete: async () => {
      if (wsStore.hasSubmittingTabs(conn.id)) {
        uiStore.notify(
          'warning',
          t('wb.explorer.disconnectChangesSubmittingTitle'),
          t('wb.explorer.deleteSubmittingDetail'),
        )
        return false
      }
      if (hasActiveTransfer || transferStore.hasActiveTransfers(conn.id)) {
        await transferStore.cancelActiveTransfers(conn.id)
      }
      if (wsStore.hasSubmittingTabs(conn.id)) {
        uiStore.notify(
          'warning',
          t('wb.explorer.disconnectChangesSubmittingTitle'),
          t('wb.explorer.deleteSubmittingDetail'),
        )
        return false
      }
      return wsStore.closeTabsByConnection(conn.id)
    },
  })
  if (deleted) {
    expandedConns.value[conn.id] = false
  }
}

const ctxMenuRef = ref<HTMLElement | null>(null)
let ctxMenuSchemaInvalidationVer = 0
let ctxMenuTableOid: number | undefined

function openTableContextMenu(ev: MouseEvent, connId: string, db: string, schema: string, table: string) {
  ev.preventDefault()
  scopeCtxMenu.value = null
  const effectiveDb = schemaStore.resolveEffectiveDatabase(connId, db)
  ctxMenuSchemaInvalidationVer = schemaStore.getSchemaInvalidationVer(connId, effectiveDb, schema)
  ctxMenuTableOid = schemaStore.findCatalogObject(connId, effectiveDb, schema, ObjectKind.ObjectTable, table).oid
  ctxMenu.value = { x: ev.clientX, y: ev.clientY, connId, db, schema, table }
  void nextTick(() => {
    const el = ctxMenuRef.value
    const cur = ctxMenu.value
    if (!el || !cur) return
    const margin = 8
    const rect = el.getBoundingClientRect()
    const maxX = Math.max(margin, window.innerWidth - rect.width - margin)
    const maxY = Math.max(margin, window.innerHeight - rect.height - margin)
    cur.x = Math.min(Math.max(margin, cur.x), maxX)
    cur.y = Math.min(Math.max(margin, cur.y), maxY)
  })
}

function openScopeContextMenu(
  ev: MouseEvent,
  scope: 'database' | 'schema' | 'sqlite',
  connId: string,
  db: string,
  schema: string,
) {
  ev.preventDefault()
  ctxMenu.value = null
  ctxMenuTableOid = undefined
  scopeCtxMenu.value = { x: ev.clientX, y: ev.clientY, scope, connId, db, schema }
  void nextTick(() => {
    const el = scopeCtxMenuRef.value
    const cur = scopeCtxMenu.value
    if (!el || !cur) return
    const margin = 8
    const rect = el.getBoundingClientRect()
    const maxX = Math.max(margin, window.innerWidth - rect.width - margin)
    const maxY = Math.max(margin, window.innerHeight - rect.height - margin)
    cur.x = Math.min(Math.max(margin, cur.x), maxX)
    cur.y = Math.min(Math.max(margin, cur.y), maxY)
  })
}

function openSchemaDiffFromScopeMenu() {
  if (!scopeCtxMenu.value) return
  const { connId, db, schema } = scopeCtxMenu.value
  wsStore.openSchemaDiff({
    sourceConnectionId: connId,
    sourceDatabase: db,
    sourceSchema: schema,
  })
  closeContextMenu()
}

function openERDiagramFromScopeMenu() {
  if (!scopeCtxMenu.value) return
  const { connId, db, schema } = scopeCtxMenu.value
  wsStore.openERDiagram(connId, db, schema)
  closeContextMenu()
}

function closeContextMenu() {
  ctxMenu.value = null
  scopeCtxMenu.value = null
  ctxMenuTableOid = undefined
}

function openQuickQueryFromMenu() {
  if (!ctxMenu.value) return
  const { connId, db, schema, table } = ctxMenu.value
  const dialect = connStore.getActive(connId)?.detectedType ?? connStore.getConnection(connId)?.driver
  void wsStore.openSchemaQuery(
    connId,
    db,
    schema,
    buildQuickSelectSQL(schema, table, dialect),
    t('wb.common.queryObjectTitle', { name: table }),
    { titleI18n: { key: 'wb.common.queryObjectTitle', params: { name: table } } },
  )
  closeContextMenu()
}

async function copyTableName(schema: string, table: string) {
  const full = schema ? `${schema}.${table}` : table
  if (await copyToClipboard(full)) {
    uiStore.notify('success', t('wb.explorer.copiedTableName', { name: full }))
  }
  closeContextMenu()
}

async function copySequenceName(schema: string, sequence: string) {
  const full = schema ? `${schema}.${sequence}` : sequence
  if (await copyToClipboard(full)) {
    uiStore.notify('success', t('wb.explorer.copiedSequenceName', { name: full }))
  }
}

const ctxMenuReadOnly = computed(() => {
  if (!ctxMenu.value) return false
  const conn = connStore.getConnection(ctxMenu.value.connId)
  const active = connStore.getActive(ctxMenu.value.connId)
  return Boolean(conn?.readOnly || active?.capabilities.viewDefinitionsOnly)
})

const ctxMenuTargetEval = computed(() =>
  ctxMenu.value ? evaluateContextMenuTarget(ctxMenu.value) : null,
)

const ctxMenuImportDisabled = computed(
  () => ctxMenuReadOnly.value || ctxMenuTargetEval.value?.status !== 'valid',
)

const ctxMenuImportTitle = computed(() => {
  if (ctxMenuReadOnly.value) return t('wb.common.readOnlyDataImportDisabled')
  const ev = ctxMenuTargetEval.value
  if (ev && ev.status !== 'valid') {
    if (ev.status === 'refreshing') return t('wb.explorer.importRefreshingTitle')
    return ev.reason || t('wb.explorer.importInvalidatedTitle')
  }
  return t('wb.common.importDataIntoTableTitle')
})

function openExportSqlFromMenu() {
  if (!ctxMenu.value) return
  const { connId, db, schema, table } = ctxMenu.value
  uiStore.openSqlExportModal({
    connectionId: connId,
    database: db,
    schema,
    tables: [table],
  })
  closeContextMenu()
}

function openExportDataFromMenu() {
  if (!ctxMenu.value) return
  const { connId, db, schema, table } = ctxMenu.value
  uiStore.openDataExportModal({
    connectionId: connId,
    database: db,
    schema,
    table,
  })
  closeContextMenu()
}

function openImportDataFromMenu() {
  if (!ctxMenu.value || ctxMenuReadOnly.value) return
  const target = ctxMenu.value
  const evalRes = evaluateContextMenuTarget(target)
  if (evalRes.status !== 'valid') {
    const title =
      evalRes.status === 'refreshing'
        ? t('wb.explorer.catalogRefreshingTitle')
        : evalRes.status === 'failed'
          ? t('wb.explorer.catalogFailedTitle')
          : t('wb.explorer.targetInvalidatedTitle')
    uiStore.notify('warning', title, evalRes.reason || t('wb.explorer.waitOrRefreshHint'))
    closeContextMenu()
    return
  }
  const { connId, db, schema, table } = target
  uiStore.openDataImportModal({
    connectionId: connId,
    database: db,
    schema,
    table,
  })
  closeContextMenu()
}

function evaluateContextMenuTarget(target: NonNullable<typeof ctxMenu.value>) {
  return schemaStore.evaluateCleanupTargets({
    connectionId: target.connId,
    database: target.db,
    schema: target.schema,
    targets: [{ kind: ObjectKind.ObjectTable, name: target.table, initialOid: ctxMenuTableOid }],
    initialSchemaInvalidationVer: ctxMenuSchemaInvalidationVer,
  })
}

function openCleanupFromMenu(action: CleanupAction) {
  if (!ctxMenu.value || ctxMenuReadOnly.value) return
  const target = ctxMenu.value
  const evalRes = evaluateContextMenuTarget(target)
  if (evalRes.status !== 'valid') {
    const title =
      evalRes.status === 'refreshing'
        ? t('wb.explorer.catalogRefreshingTitle')
        : evalRes.status === 'failed'
          ? t('wb.explorer.catalogFailedTitle')
          : t('wb.explorer.targetInvalidatedTitle')
    uiStore.notify('warning', title, evalRes.reason || t('wb.explorer.waitOrRefreshHint'))
    closeContextMenu()
    return
  }
  const { connId, db, schema, table } = target
  uiStore.openCleanupModal(
    action === CleanupAction.CleanupActionTruncate
      ? { action, connectionId: connId, database: db, schema, tables: [table] }
      : { action, connectionId: connId, database: db, schema, objects: [{ kind: ObjectKind.ObjectTable, name: table }] },
  )
  closeContextMenu()
}

// Automatically dismiss an open table context menu as soon as the unified catalog evaluation confirms
// its schema/table vanished, changed kind/OID, or failed to load.
watch(
  () => (ctxMenu.value ? evaluateContextMenuTarget(ctxMenu.value).status : null),
  (status) => {
    if (status === 'invalidated' || status === 'failed') {
      closeContextMenu()
    }
  },
)

onMounted(() => window.addEventListener('click', closeContextMenu))
onBeforeUnmount(() => window.removeEventListener('click', closeContextMenu))
</script>

<template>
  <aside class="flex flex-col h-full min-h-0 overflow-hidden select-none bg-surface">
    <!-- Header & Search Filter -->
    <div class="p-2.5 border-b border-border space-y-2 shrink-0">
      <div class="flex items-center justify-between gap-2">
        <span class="text-[13px] font-semibold tracking-wide text-ink-secondary">{{ t('wb.explorer.title') }}</span>
        <div class="flex items-center gap-1">
          <button
            type="button"
            class="btn btn-ghost btn-sm"
            :class="showSystemDbs ? 'text-accent-text' : ''"
            :title="t('wb.explorer.toggleSystemDbsTitle')"
            @click="showSystemDbs = !showSystemDbs"
          >
            {{ showSystemDbs ? t('wb.explorer.showSystemDbs') : t('wb.explorer.hideSystemDbs') }}
          </button>
          <button
            type="button"
            class="btn btn-ghost btn-icon-sm"
            :title="t('wb.explorer.newConnectionTitle')"
            @click="uiStore.openNewConnectionModal()"
          >
            <Plus class="w-4 h-4" />
          </button>
        </div>
      </div>

      <div class="relative">
        <Search class="w-3.5 h-3.5 absolute left-2.5 top-1/2 -translate-y-1/2 pointer-events-none text-ink-faint" />
        <input
          v-model="filterText"
          type="text"
          class="input-field input-field-sm w-full pl-8"
          :placeholder="t('wb.explorer.filterPlaceholder')"
        />
      </div>
    </div>

    <!-- Virtualized Flattened Connections & Object Tree -->
    <div
      ref="treeScrollRef"
      class="flex-1 min-h-0 overflow-y-auto p-1.5"
      style="font-size: var(--tree-font-size)"
    >
      <div v-if="connStore.connections.length === 0" class="px-3 py-8 text-center space-y-3">
        <div class="text-xs text-ink-muted">{{ t('wb.explorer.noConnections') }}</div>
        <button type="button" class="btn btn-primary w-full" @click="uiStore.openNewConnectionModal()">
          <Plus class="w-3.5 h-3.5" />
          {{ t('wb.explorer.createFirstConnection') }}
        </button>
      </div>

      <div v-else class="relative w-full" :style="{ height: `${totalTreeHeight}px` }">
        <div
          v-for="{ vItem, node } in visibleTreeRows"
          :key="node.key"
          class="absolute left-0 right-0 flex items-center"
          :style="{
            height: `${vItem.size}px`,
            transform: `translateY(${vItem.start}px)`,
          }"
        >
          <!-- 1. Connection Node -->
          <div
            v-if="node.kind === 'connection'"
            data-testid="explorer-conn-row"
            :data-selected="isActiveOverviewNode(node) ? 'true' : undefined"
            class="group w-full h-full flex items-center gap-1.5 px-2 rounded-md transition-colors"
            :class="isActiveOverviewNode(node) ? 'bg-accent-soft text-accent-text' : 'hover:bg-subtle'"
            @click="onClickConnNode(node.conn)"
            @contextmenu="
              node.active && !node.active.capabilities.hasDatabases
                ? openScopeContextMenu($event, 'sqlite', node.conn.id, schemaStore.resolveEffectiveDatabase(node.conn.id), '')
                : undefined
            "
          >
            <span class="w-1.5 h-4 rounded-full shrink-0" :style="{ background: envColorHex(node.conn.envColor) }" />

            <Loader2 v-if="connStore.connectingMap[node.conn.id]" class="w-3.5 h-3.5 shrink-0 animate-spin text-accent" />
            <button
              v-else-if="node.active"
              type="button"
              data-testid="explorer-conn-chevron"
              class="w-4 h-4 -ml-0.5 flex items-center justify-center rounded border-0 bg-transparent text-ink-muted hover:bg-hover cursor-pointer shrink-0"
              :title="t('wb.explorer.toggleNodeTitle')"
              :aria-expanded="Boolean(expandedConns[node.conn.id])"
              @click.stop="toggleConnExpandOnly(node.conn.id)"
            >
              <ChevronDown v-if="expandedConns[node.conn.id]" class="w-3.5 h-3.5" />
              <ChevronRight v-else class="w-3.5 h-3.5" />
            </button>
            <Plug v-else class="w-3.5 h-3.5 shrink-0 text-ink-faint" />

            <button
              type="button"
              class="min-w-0 flex-1 text-left border-0 bg-transparent p-0 cursor-pointer"
              @click.stop="onClickConnNode(node.conn)"
            >
              <div class="flex items-center gap-1.5 min-w-0">
                <span class="font-medium truncate text-ink" :title="node.conn.name">
                  {{ node.conn.name }}
                </span>
                <Shield
                  v-if="node.conn.readOnly"
                  class="w-3.5 h-3.5 shrink-0 text-warning"
                  :title="
                    node.conn.driver === 'sqlite'
                      ? t('wb.explorer.roSqliteTitle')
                      : node.conn.driver === 'oracle'
                        ? t('wb.explorer.roOracleTitle')
                        : t('wb.explorer.roClientTitle')
                  "
                />
              </div>
              <div
                class="text-[11px] font-mono-tabular truncate text-ink-faint leading-tight"
                :title="formatActiveEndpointTooltip(node.conn, node.active)"
              >
                {{ engineLabel(node.conn.driver) }} · {{ connectionEndpointSummary(node.conn) }}
                <template v-if="node.active">
                  <template v-if="node.active.transportMode"> · {{ node.active.transportMode }}</template>
                  · <span class="text-success">{{ t('wb.explorer.connected') }}</span>
                </template>
              </div>
            </button>

            <!-- Hover / Focus Quick Actions -->
            <div
              class="flex items-center gap-0.5 shrink-0 opacity-0 group-hover:opacity-100 group-focus-within:opacity-100 transition-opacity"
              @click.stop
            >
              <button
                v-if="node.active && !node.active.capabilities.hasDatabases && !viewDefinitionsOnly(node.conn.id)"
                type="button"
                data-testid="explorer-conn-new-table-btn"
                class="btn btn-ghost btn-icon-xs focus-visible:opacity-100"
                :title="t('wb.common.newTable')"
                @click="wsStore.openTableDesigner(node.conn.id, schemaStore.resolveEffectiveDatabase(node.conn.id), '', '')"
              >
                <Plus class="w-3 h-3" />
              </button>
              <button
                v-if="!viewDefinitionsOnly(node.conn.id)"
                type="button"
                class="btn btn-ghost btn-icon-xs"
                :title="t('wb.explorer.newSqlQueryTitle')"
                @click="wsStore.openQueryTab(node.conn.id)"
              >
                <Play class="w-3 h-3" />
              </button>
              <button
                v-if="node.active"
                type="button"
                data-testid="refresh-conn-btn"
                class="btn btn-ghost btn-icon-xs"
                :title="node.active.capabilities.hasDatabases ? t('wb.explorer.refreshDbListTitle') : t('wb.explorer.refreshTablesViewsTitle')"
                @click="
                  node.active.capabilities.hasDatabases
                    ? refreshConnectionDatabases(node.conn.id)
                    : refreshSingleFileObjects(node.conn.id)
                "
              >
                <RefreshCw class="w-3 h-3" />
              </button>
              <button
                type="button"
                class="btn btn-ghost btn-icon-xs"
                :title="t('wb.explorer.editConnTitle')"
                @click="uiStore.openEditConnectionModal(node.conn)"
              >
                <Edit3 class="w-3 h-3" />
              </button>
              <button
                v-if="node.active"
                type="button"
                class="btn btn-ghost btn-icon-xs"
                :title="t('wb.explorer.disconnectConnTitle')"
                @click="onDisconnect(node.conn.id)"
              >
                <PowerOff class="w-3 h-3" />
              </button>
              <button
                v-else
                type="button"
                class="btn btn-ghost btn-icon-xs"
                :title="t('wb.explorer.deleteConnBtn')"
                @click="onDelete(node.conn)"
              >
                <Trash2 class="w-3 h-3" />
              </button>
            </div>
          </div>

          <!-- 2. Database Node -->
          <div
            v-else-if="node.kind === 'database'"
            data-testid="explorer-db-row"
            :data-selected="isActiveOverviewNode(node) ? 'true' : undefined"
            class="group w-full h-full flex items-center gap-1.5 pr-2 rounded-md transition-colors"
            :class="isActiveOverviewNode(node) ? 'bg-accent-soft text-accent-text font-medium' : 'hover:bg-subtle'"
            :style="{ paddingLeft: `${indentPx(node.depth)}px` }"
            @click="openDatabaseNode(node.connId, node.db.name)"
            @contextmenu="openScopeContextMenu($event, 'database', node.connId, node.db.name, '')"
          >
            <button
              type="button"
              data-testid="explorer-db-chevron"
              class="w-4 h-4 -ml-0.5 flex items-center justify-center rounded border-0 bg-transparent text-ink-muted hover:bg-hover cursor-pointer shrink-0"
              :title="t('wb.explorer.toggleDbNodeTitle')"
              :aria-expanded="Boolean(expandedDbs[schemaStore.dbKey(node.connId, node.db.name)])"
              @click.stop="toggleDatabase(node.connId, node.db.name)"
            >
              <ChevronDown
                v-if="expandedDbs[schemaStore.dbKey(node.connId, node.db.name)]"
                class="w-3.5 h-3.5"
              />
              <ChevronRight v-else class="w-3.5 h-3.5" />
            </button>
            <button
              type="button"
              class="min-w-0 flex-1 h-full flex items-center gap-1.5 text-left border-0 bg-transparent p-0 cursor-pointer"
              :title="isFixedDatabase(node.connId) ? t('wb.explorer.fixedOracleServiceTitle', { name: node.db.name }) : node.db.name"
              @click.stop="openDatabaseNode(node.connId, node.db.name)"
            >
              <Database class="w-3.5 h-3.5 shrink-0 text-accent" />
              <span
                class="truncate flex-1"
                :class="
                  isActiveOverviewNode(node)
                    ? 'text-accent-text'
                    : node.db.isSystem
                      ? 'text-ink-muted'
                      : 'text-ink'
                "
              >
                {{ node.db.name }}
              </span>
            </button>
            <div
              class="flex items-center gap-0.5 shrink-0 opacity-0 group-hover:opacity-100 group-focus-within:opacity-100 transition-opacity"
              @click.stop
            >
              <button
                v-if="!viewDefinitionsOnly(node.connId)"
                type="button"
                data-testid="explorer-db-new-table-btn"
                class="btn btn-ghost btn-icon-xs focus-visible:opacity-100"
                :title="t('wb.explorer.newTableInDbTitle')"
                @click="wsStore.openTableDesigner(node.connId, node.db.name, '', '')"
              >
                <Plus class="w-3 h-3" />
              </button>
              <button
                v-if="!viewDefinitionsOnly(node.connId)"
                type="button"
                data-testid="explorer-db-new-query-btn"
                class="btn btn-ghost btn-icon-xs"
                :title="t('wb.explorer.newQueryInDbTitle')"
                @click="wsStore.openDatabaseQuery(node.connId, node.db.name)"
              >
                <Play class="w-3 h-3" />
              </button>
              <button
                type="button"
                data-testid="explorer-db-refresh-btn"
                class="btn btn-ghost btn-icon-xs"
                :title="t('wb.common.refreshObjectList')"
                @click="refreshDatabase(node.connId, node.db.name)"
              >
                <RefreshCw class="w-3 h-3" />
              </button>
            </div>
          </div>

          <!-- 3. Schema Node (PostgreSQL) -->
          <div
            v-else-if="node.kind === 'schema'"
            data-testid="explorer-schema-row"
            :data-selected="isActiveOverviewNode(node) ? 'true' : undefined"
            class="group w-full h-full flex items-center gap-1.5 pr-2 rounded-md transition-colors"
            :class="isActiveOverviewNode(node) ? 'bg-accent-soft text-accent-text font-medium' : 'hover:bg-subtle'"
            :style="{ paddingLeft: `${indentPx(node.depth)}px` }"
            @click="openSchemaNode(node.connId, node.db, node.schema)"
            @contextmenu="openScopeContextMenu($event, 'schema', node.connId, node.db, node.schema)"
          >
            <button
              type="button"
              data-testid="explorer-schema-chevron"
              class="w-4 h-4 -ml-0.5 flex items-center justify-center rounded border-0 bg-transparent text-ink-muted hover:bg-hover cursor-pointer shrink-0"
              :title="t('wb.explorer.toggleSchemaNodeTitle')"
              :aria-expanded="Boolean(expandedSchemas[schemaStore.objKey(node.connId, node.db, node.schema)])"
              @click.stop="toggleSchema(node.connId, node.db, node.schema)"
            >
              <ChevronDown
                v-if="expandedSchemas[schemaStore.objKey(node.connId, node.db, node.schema)]"
                class="w-3.5 h-3.5"
              />
              <ChevronRight v-else class="w-3.5 h-3.5" />
            </button>
            <button
              type="button"
              class="min-w-0 flex-1 h-full flex items-center gap-1.5 text-left border-0 bg-transparent p-0 cursor-pointer"
              @click.stop="openSchemaNode(node.connId, node.db, node.schema)"
            >
              <Layers
                class="w-3.5 h-3.5 shrink-0"
                :class="isActiveOverviewNode(node) ? 'text-accent-text' : 'text-ink-secondary'"
              />
              <span class="truncate flex-1" :class="isActiveOverviewNode(node) ? 'text-accent-text' : 'text-ink'">
                {{ node.schema }}
              </span>
            </button>
            <div
              class="flex items-center gap-0.5 shrink-0 opacity-0 group-hover:opacity-100 group-focus-within:opacity-100 transition-opacity"
              @click.stop
            >
              <button
                v-if="!viewDefinitionsOnly(node.connId)"
                type="button"
                data-testid="explorer-schema-new-table-btn"
                class="btn btn-ghost btn-icon-xs focus-visible:opacity-100"
                :title="t('wb.explorer.newTableInSchemaTitle')"
                @click="wsStore.openTableDesigner(node.connId, node.db, node.schema, '')"
              >
                <Plus class="w-3 h-3" />
              </button>
              <button
                v-if="!viewDefinitionsOnly(node.connId)"
                type="button"
                data-testid="explorer-schema-new-query-btn"
                class="btn btn-ghost btn-icon-xs"
                :title="t('wb.explorer.newQueryInSchemaTitle')"
                @click="wsStore.openSchemaQuery(node.connId, node.db, node.schema)"
              >
                <Play class="w-3 h-3" />
              </button>
              <button
                type="button"
                class="btn btn-ghost btn-icon-xs"
                :title="t('wb.common.refreshObjectList')"
                @click="refreshSchema(node.connId, node.db, node.schema)"
              >
                <RefreshCw class="w-3 h-3" />
              </button>
            </div>
          </div>

          <!-- 4. Table Node (unified across all 4 engines!) -->
          <div
            v-else-if="node.kind === 'table'"
            :data-selected="isActiveBrowseNode(node) ? 'true' : undefined"
            class="group w-full h-full flex items-center gap-1.5 pr-2 rounded-md cursor-pointer transition-colors"
            :class="isActiveBrowseNode(node) ? 'bg-accent-soft text-accent-text font-medium' : 'hover:bg-subtle'"
            :style="{ paddingLeft: `${indentPx(node.depth)}px` }"
            :title="t('wb.explorer.tableNodeTitle', { name: node.table.name })"
            @dblclick="wsStore.openTableBrowse(node.connId, node.db, node.schema, node.table.name, 'table')"
            @contextmenu="openTableContextMenu($event, node.connId, node.db, node.schema, node.table.name)"
          >
            <Table2
              class="w-3.5 h-3.5 shrink-0"
              :class="isActiveBrowseNode(node) ? 'text-accent-text' : 'text-ink-muted'"
            />
            <span class="truncate flex-1" :class="isActiveBrowseNode(node) ? 'text-accent-text' : 'text-ink'">
              {{ node.table.name }}
            </span>
            <span
              v-if="node.table.engine && node.table.engine.toLowerCase() !== 'innodb'"
              class="text-[11px] px-1 rounded bg-subtle text-ink-faint shrink-0"
            >
              {{ node.table.engine }}
            </span>
            <button
              type="button"
              data-testid="explorer-table-design-btn"
              class="inline-flex opacity-0 group-hover:opacity-100 group-focus-within:opacity-100 focus:opacity-100 focus-visible:opacity-100 transition-opacity btn btn-ghost btn-icon-xs shrink-0"
              :title="t('wb.common.designTable')"
              @click.stop="wsStore.openTableDesigner(node.connId, node.db, node.schema, node.table.name)"
            >
              <Wrench class="w-3 h-3" />
            </button>
            <button
              type="button"
              class="inline-flex opacity-0 group-hover:opacity-100 group-focus-within:opacity-100 focus:opacity-100 focus-visible:opacity-100 transition-opacity btn btn-ghost btn-icon-xs shrink-0"
              :title="t('wb.explorer.viewStructureDdlTitle')"
              @click.stop="
                uiStore.openTableDdl({
                  connectionId: node.connId,
                  database: node.db,
                  schema: node.schema,
                  table: node.table.name,
                })
              "
            >
              <FileCode2 class="w-3 h-3" />
            </button>
          </div>

          <!-- 5. View / Materialized View Node -->
          <div
            v-else-if="node.kind === 'view'"
            :data-selected="isActiveBrowseNode(node) ? 'true' : undefined"
            :data-object-kind="node.view.kind === 'matview' ? 'matview' : 'view'"
            class="group w-full h-full flex items-center gap-1.5 pr-2 rounded-md cursor-pointer transition-colors"
            :class="isActiveBrowseNode(node) ? 'bg-accent-soft text-accent-text font-medium' : 'hover:bg-subtle'"
            :style="{ paddingLeft: `${indentPx(node.depth)}px` }"
            :title="
              viewsDefinitionOnly(node.connId)
                ? node.view.kind === 'matview'
                  ? t('wb.explorer.matViewDefTitle', { name: node.view.name })
                  : t('wb.explorer.viewDefTitle', { name: node.view.name })
                : node.view.kind === 'matview'
                  ? t('wb.explorer.matViewBrowseTitle', { name: node.view.name })
                  : t('wb.explorer.viewBrowseTitle', { name: node.view.name })
            "
            @dblclick="openView(node)"
          >
            <Eye class="w-3.5 h-3.5 shrink-0 text-accent-text" />
            <span class="truncate flex-1" :class="isActiveBrowseNode(node) ? 'text-accent-text' : 'text-ink-secondary'">
              {{ node.view.name }}
            </span>
            <span
              v-if="node.view.kind === 'matview'"
              data-testid="explorer-matview-badge"
              class="text-[10px] px-1 rounded bg-accent-soft text-accent-text shrink-0"
            >
              {{ t('wb.explorer.matViewBadge') }}
            </span>
            <button
              type="button"
              :data-testid="`explorer-view-def-${node.view.name}`"
              class="btn btn-ghost btn-icon-xs shrink-0 transition-opacity"
              :class="
                viewsDefinitionOnly(node.connId)
                  ? 'inline-flex'
                  : 'inline-flex opacity-0 group-hover:opacity-100 focus:opacity-100 focus-visible:opacity-100'
              "
              :title="node.view.kind === 'matview' ? t('wb.explorer.viewMatViewDefBtnTitle') : t('wb.explorer.viewViewDefBtnTitle')"
              @click.stop="openViewDefinition(node)"
            >
              <FileCode2 class="w-3 h-3" />
            </button>
          </div>

          <!-- 6. Sequence Node -->
          <div
            v-else-if="node.kind === 'sequence'"
            data-testid="explorer-sequence-row"
            :data-sequence-name="node.sequence.name"
            class="group w-full h-full flex items-center gap-1.5 pr-2 rounded-md text-ink-muted hover:bg-subtle transition-colors"
            :style="{ paddingLeft: `${indentPx(node.depth)}px` }"
            :title="
              node.sequence.comment
                ? `${node.sequence.name} · ${node.sequence.comment}`
                : t('wb.explorer.sequenceTitle', { name: node.sequence.name })
            "
          >
            <Hash class="w-3.5 h-3.5 shrink-0" />
            <span class="text-xs truncate flex-1">{{ node.sequence.name }}</span>
            <button
              type="button"
              class="inline-flex opacity-0 group-hover:opacity-100 focus:opacity-100 focus-visible:opacity-100 transition-opacity btn btn-ghost btn-icon-xs shrink-0"
              :title="t('wb.explorer.copySequenceNameTitle')"
              @click.stop="copySequenceName(node.schema, node.sequence.name)"
            >
              <Copy class="w-3 h-3" />
            </button>
          </div>

          <!-- 7. Loading / Empty Placeholder Node -->
          <div
            v-else
            class="w-full h-full flex items-center pr-2 text-xs"
            :class="node.kind === 'loading' ? 'text-ink-muted' : 'text-ink-faint'"
            :style="{ paddingLeft: `${indentPx(node.depth)}px` }"
          >
            {{ node.label }}
          </div>
        </div>
      </div>
    </div>

    <!-- Database / Schema Scope Context Menu -->
    <div
      v-if="scopeCtxMenu"
      ref="scopeCtxMenuRef"
      data-testid="explorer-scope-ctx-menu"
      class="fixed z-50 w-44 max-h-[calc(100vh-16px)] overflow-y-auto rounded-lg border border-border-strong bg-elevated py-1 shadow-xl"
      :style="{ left: `${scopeCtxMenu.x}px`, top: `${scopeCtxMenu.y}px` }"
      @click.stop
    >
      <button
        type="button"
        data-testid="explorer-ctx-schema-diff"
        class="w-full text-left px-3 py-1.5 text-xs text-ink hover:bg-subtle border-0 bg-transparent cursor-pointer flex items-center gap-1.5"
        @click="openSchemaDiffFromScopeMenu"
      >
        <GitCompareArrows class="w-3.5 h-3.5 text-accent shrink-0" />
        {{ t('wb.common.schemaDiff') }}
      </button>
      <button
        v-if="!viewDefinitionsOnly(scopeCtxMenu.connId)"
        type="button"
        data-testid="explorer-ctx-er-diagram"
        class="w-full text-left px-3 py-1.5 text-xs text-ink hover:bg-subtle border-0 bg-transparent cursor-pointer flex items-center gap-1.5"
        @click="openERDiagramFromScopeMenu"
      >
        <Network class="w-3.5 h-3.5 text-accent shrink-0" />
        {{ t('wb.explorer.viewErDiagram') }}
      </button>
      <div class="my-1 border-t border-border" />
      <button
        v-if="!viewDefinitionsOnly(scopeCtxMenu.connId)"
        type="button"
        class="w-full text-left px-3 py-1.5 text-xs text-ink hover:bg-subtle border-0 bg-transparent cursor-pointer"
        @click="
          scopeCtxMenu.scope === 'schema'
            ? openSchemaNode(scopeCtxMenu.connId, scopeCtxMenu.db, scopeCtxMenu.schema)
            : scopeCtxMenu.scope === 'database'
              ? openDatabaseNode(scopeCtxMenu.connId, scopeCtxMenu.db)
              : wsStore.openDatabaseOverview(scopeCtxMenu.connId, scopeCtxMenu.db);
          closeContextMenu()
        "
      >
        {{ scopeCtxMenu.scope === 'schema' ? t('wb.explorer.openSchemaOverview') : t('wb.explorer.openDbOverview') }}
      </button>
      <button
        v-if="!viewDefinitionsOnly(scopeCtxMenu.connId)"
        type="button"
        class="w-full text-left px-3 py-1.5 text-xs text-ink hover:bg-subtle border-0 bg-transparent cursor-pointer"
        @click="
          scopeCtxMenu.scope === 'schema'
            ? wsStore.openSchemaQuery(scopeCtxMenu.connId, scopeCtxMenu.db, scopeCtxMenu.schema)
            : scopeCtxMenu.scope === 'database'
              ? wsStore.openDatabaseQuery(scopeCtxMenu.connId, scopeCtxMenu.db)
              : wsStore.openQueryTab(scopeCtxMenu.connId);
          closeContextMenu()
        "
      >
        {{ t('wb.common.newQuery') }}
      </button>
      <button
        v-if="!viewDefinitionsOnly(scopeCtxMenu.connId) && !(scopeCtxMenu.scope === 'database' && scopeHasSchemas(scopeCtxMenu.connId))"
        type="button"
        data-testid="explorer-ctx-new-table"
        class="w-full text-left px-3 py-1.5 text-xs text-ink hover:bg-subtle border-0 bg-transparent cursor-pointer"
        @click="
          wsStore.openTableDesigner(scopeCtxMenu.connId, scopeCtxMenu.db, scopeCtxMenu.schema, '');
          closeContextMenu()
        "
      >
        {{ t('wb.common.newTable') }}
      </button>
      <div class="my-1 border-t border-border" />
      <button
        type="button"
        class="w-full text-left px-3 py-1.5 text-xs text-ink-secondary hover:bg-subtle border-0 bg-transparent cursor-pointer"
        @click="
          scopeCtxMenu.scope === 'schema'
            ? refreshSchema(scopeCtxMenu.connId, scopeCtxMenu.db, scopeCtxMenu.schema)
            : scopeCtxMenu.scope === 'database'
              ? refreshDatabase(scopeCtxMenu.connId, scopeCtxMenu.db)
              : refreshSingleFileObjects(scopeCtxMenu.connId);
          closeContextMenu()
        "
      >
        {{ t('wb.common.refreshObjectList') }}
      </button>
    </div>

    <!-- Table Context Menu -->
    <div
      v-if="ctxMenu"
      ref="ctxMenuRef"
      class="fixed z-50 w-44 max-h-[calc(100vh-16px)] overflow-y-auto rounded-lg border border-border-strong bg-elevated py-1 shadow-xl"
      :style="{ left: `${ctxMenu.x}px`, top: `${ctxMenu.y}px` }"
      @click.stop
    >
      <button
        type="button"
        class="w-full text-left px-3 py-1.5 text-xs text-ink hover:bg-subtle border-0 bg-transparent cursor-pointer"
        @click="wsStore.openTableBrowse(ctxMenu.connId, ctxMenu.db, ctxMenu.schema, ctxMenu.table, 'table'); closeContextMenu()"
      >
        {{ t('wb.explorer.liveBrowseData') }}
      </button>
      <button
        type="button"
        data-testid="explorer-ctx-design-table"
        class="w-full text-left px-3 py-1.5 text-xs text-ink hover:bg-subtle border-0 bg-transparent cursor-pointer"
        @click="wsStore.openTableDesigner(ctxMenu.connId, ctxMenu.db, ctxMenu.schema, ctxMenu.table); closeContextMenu()"
      >
        {{ t('wb.common.designTable') }}
      </button>
      <button
        type="button"
        class="w-full text-left px-3 py-1.5 text-xs text-ink hover:bg-subtle border-0 bg-transparent cursor-pointer"
        @click="
          uiStore.openTableDdl({
            connectionId: ctxMenu.connId,
            database: ctxMenu.db,
            schema: ctxMenu.schema,
            table: ctxMenu.table,
          });
          closeContextMenu()
        "
      >
        {{ t('wb.explorer.viewTableDdl') }}
      </button>
      <button
        type="button"
        class="w-full text-left px-3 py-1.5 text-xs text-ink hover:bg-subtle border-0 bg-transparent cursor-pointer"
        @click="openQuickQueryFromMenu"
      >
        {{ t('wb.explorer.newQueryFromTable') }}
      </button>
      <div class="my-1 border-t border-border" />
      <button
        type="button"
        class="w-full text-left px-3 py-1.5 text-xs text-ink-secondary hover:bg-subtle border-0 bg-transparent cursor-pointer"
        @click="copyTableName(ctxMenu.schema, ctxMenu.table)"
      >
        {{ t('wb.explorer.copyTableName') }}
      </button>
      <button
        type="button"
        data-testid="explorer-ctx-export-sql"
        class="w-full text-left px-3 py-1.5 text-xs text-ink hover:bg-subtle border-0 bg-transparent cursor-pointer"
        :title="t('wb.explorer.exportTableSqlTitle')"
        @click="openExportSqlFromMenu"
      >
        {{ t('wb.common.exportSqlFile') }}
      </button>
      <button
        type="button"
        data-testid="explorer-ctx-export-data"
        class="w-full text-left px-3 py-1.5 text-xs text-ink hover:bg-subtle border-0 bg-transparent cursor-pointer"
        :title="t('wb.common.exportTableDataTitle')"
        @click="openExportDataFromMenu"
      >
        {{ t('wb.common.exportCsvJson') }}
      </button>
      <button
        type="button"
        data-testid="explorer-ctx-import-data"
        class="w-full text-left px-3 py-1.5 text-xs border-0 bg-transparent"
        :class="ctxMenuImportDisabled ? 'text-ink-faint cursor-not-allowed' : 'text-ink hover:bg-subtle cursor-pointer'"
        :disabled="ctxMenuImportDisabled"
        :title="ctxMenuImportTitle"
        @click="openImportDataFromMenu"
      >
        {{ t('wb.common.importCsvJson') }}
      </button>
      <div class="my-1 border-t border-border" />
      <button
        type="button"
        class="w-full text-left px-3 py-1.5 text-xs border-0 bg-transparent"
        :class="ctxMenuReadOnly ? 'text-ink-faint cursor-not-allowed' : 'text-danger hover:bg-danger-soft cursor-pointer'"
        :disabled="ctxMenuReadOnly"
        :title="ctxMenuReadOnly ? t('wb.common.readOnlyDestructiveDisabled') : ''"
        @click="openCleanupFromMenu(CleanupAction.CleanupActionTruncate)"
      >
        {{ t('wb.common.truncateTable') }}
      </button>
      <button
        type="button"
        class="w-full text-left px-3 py-1.5 text-xs border-0 bg-transparent"
        :class="ctxMenuReadOnly ? 'text-ink-faint cursor-not-allowed' : 'text-danger hover:bg-danger-soft cursor-pointer'"
        :disabled="ctxMenuReadOnly"
        :title="ctxMenuReadOnly ? t('wb.common.readOnlyDestructiveDisabled') : ''"
        @click="openCleanupFromMenu(CleanupAction.CleanupActionDrop)"
      >
        {{ t('wb.explorer.dropTable') }}
      </button>
    </div>
  </aside>
</template>
