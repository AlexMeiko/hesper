<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useVirtualizer } from '@tanstack/vue-virtual'
import {
  Copy,
  Database,
  Download,
  Eraser,
  Eye,
  FileCode2,
  FileUp,
  GitCompareArrows,
  Hash,
  Layers,
  Loader2,
  MoreVertical,
  Network,
  Play,
  Plus,
  RefreshCw,
  Search,
  Shield,
  Table2,
  Trash2,
  Wrench,
  X,
} from 'lucide-vue-next'
import { api, parseAppError } from '@/api/client'
import {
  CleanupAction,
  ObjectKind,
  type DatabaseInfo,
  type ObjectRef,
  type ObjectSummary,
  type TableSummary,
} from '@/api/types'
import { useConnectionsStore } from '@/stores/connections'
import { useSchemaStore } from '@/stores/schema'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore, type OverviewTab } from '@/stores/workspace'
import { copyToClipboard } from '@/utils/clipboard'
import { engineLabel, envColorHex } from '@/utils/format'

const props = defineProps<{
  tab: OverviewTab
  active: boolean
}>()

const connStore = useConnectionsStore()
const schemaStore = useSchemaStore()
const wsStore = useWorkspaceStore()
const uiStore = useUiStore()

const scrollRef = ref<HTMLElement | null>(null)
const selectedSet = ref<Set<string>>(new Set())
const copyingDdl = ref(false)
const rowMenu = ref<{
  x: number
  y: number
  kind: ObjectKind
  name: string
  isTable: boolean
  isView: boolean
} | null>(null)

const conn = computed(() => connStore.getConnection(props.tab.connectionId))
const activeConn = computed(() => connStore.getActive(props.tab.connectionId))
const caps = computed(() => activeConn.value?.capabilities)
const dialect = computed(() => activeConn.value?.detectedType || conn.value?.driver)
const isReadOnly = computed(() => Boolean(conn.value?.readOnly))
const isRestrictedReadOnly = computed(() => Boolean(caps.value?.restrictedReadOnlyQuery))
const cleanupDisabled = computed(() => isReadOnly.value || Boolean(caps.value?.viewDefinitionsOnly))
const sqlTransferDisabled = computed(() => !isSchemaConfirmed.value)
const sqlImportDisabled = computed(() => isReadOnly.value || !isSchemaConfirmed.value)
const newTableDisabled = computed(() => !isSchemaConfirmed.value || Boolean(caps.value?.viewDefinitionsOnly))
const newTableDisabledTitle = computed(() =>
  !isSchemaConfirmed.value
    ? '请先确认当前 Schema 后再新建表'
    : Boolean(caps.value?.viewDefinitionsOnly)
      ? '当前连接仅支持只读视图声明'
      : isReadOnly.value
        ? '只读连接：可打开表设计器预览建表 SQL (已禁用应用变更)'
        : '在当前库/Schema 打开表设计器新建表',
)
const sqlExportDisabledTitle = computed(() =>
  !isSchemaConfirmed.value
    ? '请先确认当前 Schema 后再导出'
    : '导出所选表为同方言 .sql 文件',
)
const sqlImportDisabledTitle = computed(() =>
  isReadOnly.value
    ? '当前连接处于只读模式，已禁用 SQL 文件导入'
    : !isSchemaConfirmed.value
      ? '请先确认当前 Schema 后再导入'
      : '流式导入本地 .sql 文件',
)
const dataExportDisabledTitle = computed(() =>
  !isSchemaConfirmed.value
    ? '请先确认当前 Schema 后再导出'
    : '导出该表数据为 CSV / JSON / NDJSON',
)
const dataImportDisabledTitle = computed(() =>
  isReadOnly.value
    ? '当前连接处于只读模式，已禁用 CSV/JSON 数据导入'
    : !isSchemaConfirmed.value
      ? '请先确认当前 Schema 后再导入'
      : '从本地 CSV / JSON / NDJSON 文件导入数据到该表',
)
const viewsDefinitionOnly = computed(() => Boolean(caps.value?.viewDefinitionsOnly || caps.value?.viewsDefinitionOnly))
const isMultiDb = computed(() => caps.value?.hasDatabases !== false)
const hasSchemas = computed(() => Boolean(caps.value?.hasSchemas))
const supportsViews = computed(() => caps.value?.supportsViews !== false)
const supportsMatViews = computed(() => Boolean(caps.value?.supportsMatViews))
const supportsSequences = computed(() => Boolean(caps.value?.supportsSequences))

const dbInfo = computed<DatabaseInfo | undefined>(() => {
  const list = schemaStore.databasesMap[props.tab.connectionId] ?? []
  return list.find((d) => d.name === props.tab.database)
})

const isSchemaLoading = computed(() =>
  hasSchemas.value && schemaStore.isSchemasLoading(props.tab.connectionId, props.tab.database),
)

const hasFreshSchemaList = computed(() =>
  !hasSchemas.value || schemaStore.hasFreshSchemas(props.tab.connectionId, props.tab.database),
)

const availableSchemas = computed<string[]>(() => {
  if (!hasSchemas.value || !hasFreshSchemaList.value) return []
  return schemaStore.schemasMap[schemaStore.dbKey(props.tab.connectionId, props.tab.database)] ?? []
})

// On schema-bearing engines (PostgreSQL), objects and row/cleanup actions are shown ONLY when the active schema
// is confirmed in the latest fresh schema list, preventing stale objects or wrong-scope public tables from appearing.
const isSchemaConfirmed = computed(() => {
  if (!hasSchemas.value) return true
  return Boolean(props.tab.schema) && availableSchemas.value.includes(props.tab.schema)
})

const unconfirmedSchemaState = computed<'none' | 'load_failed' | 'empty_list' | 'desired_missing' | 'select_needed'>(() => {
  if (!hasSchemas.value || isSchemaConfirmed.value) return 'none'
  if (!hasFreshSchemaList.value) return 'load_failed'
  if (availableSchemas.value.length === 0) return 'empty_list'
  if (props.tab.desiredSchema && !availableSchemas.value.includes(props.tab.desiredSchema)) {
    return 'desired_missing'
  }
  return 'select_needed'
})

const objectKey = computed(() =>
  schemaStore.objKey(props.tab.connectionId, props.tab.database, props.tab.schema),
)
const objs = computed(() => (isSchemaConfirmed.value ? schemaStore.objectsMap[objectKey.value] : undefined))
const isLoading = computed(() => isSchemaLoading.value || Boolean(objs.value?.loading))
const objectsLoadError = computed(() =>
  isSchemaConfirmed.value && !isLoading.value && objs.value && !objs.value.loaded && objs.value.error
    ? objs.value.error
    : '',
)

const allTables = computed<TableSummary[]>(() => objs.value?.tables ?? [])
const allViews = computed<ObjectSummary[]>(() => objs.value?.views ?? [])
const allSequences = computed<ObjectSummary[]>(() => objs.value?.sequences ?? [])

const queryLower = computed(() => props.tab.searchQuery.trim().toLowerCase())

function matchesSearch(name: string, comment?: string): boolean {
  if (!queryLower.value) return true
  if (name.toLowerCase().includes(queryLower.value)) return true
  return Boolean(comment && comment.toLowerCase().includes(queryLower.value))
}

type OverviewRow =
  | { section: 'tables'; name: string; kind: ObjectKind; table: TableSummary }
  | { section: 'views'; name: string; kind: ObjectKind; view: ObjectSummary }
  | { section: 'sequences'; name: string; kind: ObjectKind; sequence: ObjectSummary }

const filteredTables = computed(() =>
  allTables.value.filter((t) => matchesSearch(t.name, t.comment)),
)
const filteredViews = computed(() =>
  allViews.value.filter((v) => matchesSearch(v.name, v.comment)),
)
const filteredSequences = computed(() =>
  allSequences.value.filter((s) => matchesSearch(s.name, s.comment)),
)

const activeRows = computed<OverviewRow[]>(() => {
  if (props.tab.activeSection === 'views') {
    return filteredViews.value.map((view) => ({
      section: 'views',
      name: view.name,
      kind: view.kind === 'matview' ? ObjectKind.ObjectMatView : ObjectKind.ObjectView,
      view,
    }))
  }
  if (props.tab.activeSection === 'sequences') {
    return filteredSequences.value.map((sequence) => ({
      section: 'sequences',
      name: sequence.name,
      kind: ObjectKind.ObjectSequence,
      sequence,
    }))
  }
  return filteredTables.value.map((table) => ({
    section: 'tables',
    name: table.name,
    kind: ObjectKind.ObjectTable,
    table,
  }))
})

const rowVirtualizer = useVirtualizer(
  computed(() => ({
    count: activeRows.value.length,
    getScrollElement: () => scrollRef.value,
    getItemKey: (index: number) => `${props.tab.activeSection}::${activeRows.value[index]?.name ?? index}`,
    estimateSize: () => 38,
    overscan: 14,
    initialRect: { width: 880, height: 520 },
  })),
)

const visibleRows = computed(() => {
  const rows = activeRows.value
  return rowVirtualizer.value
    .getVirtualItems()
    .flatMap((vItem) => {
      const row = rows[vItem.index]
      return row ? [{ vItem, row }] : []
    })
})

const totalRowsHeight = computed(() => rowVirtualizer.value.getTotalSize())

// Reset selection whenever section, schema, confirmation state, or underlying object list changes
watch(
  [() => props.tab.activeSection, () => props.tab.schema, () => props.tab.database, isSchemaConfirmed, objs],
  () => {
    selectedSet.value = new Set()
    rowMenu.value = null
  },
)

watch(
  () => [props.tab.activeSection, activeRows.value.length],
  () => {
    rowVirtualizer.value.measure()
  },
)

// Ensure invalid section falls back to 'tables' if engine lacks views/sequences
watch([supportsViews, supportsSequences], () => {
  if (props.tab.activeSection === 'views' && !supportsViews.value) {
    wsStore.setOverviewSection(props.tab.id, 'tables')
  } else if (props.tab.activeSection === 'sequences' && !supportsSequences.value) {
    wsStore.setOverviewSection(props.tab.id, 'tables')
  }
})

const selectedRows = computed<OverviewRow[]>(() =>
  activeRows.value.filter((r) => selectedSet.value.has(r.name)),
)

const allVisibleSelected = computed(() => {
  if (activeRows.value.length === 0) return false
  return activeRows.value.every((r) => selectedSet.value.has(r.name))
})

const someVisibleSelected = computed(() => {
  if (activeRows.value.length === 0) return false
  return activeRows.value.some((r) => selectedSet.value.has(r.name)) && !allVisibleSelected.value
})

function toggleSelectAll() {
  const next = new Set(selectedSet.value)
  if (allVisibleSelected.value) {
    for (const r of activeRows.value) next.delete(r.name)
  } else {
    for (const r of activeRows.value) next.add(r.name)
  }
  selectedSet.value = next
}

function toggleSelectRow(name: string) {
  const next = new Set(selectedSet.value)
  if (next.has(name)) {
    next.delete(name)
  } else {
    next.add(name)
  }
  selectedSet.value = next
}

function clearSelection() {
  selectedSet.value = new Set()
}

function formatRowCount(rows?: number): string {
  if (typeof rows !== 'number' || !Number.isFinite(rows) || rows < 0) return '—'
  return rows.toLocaleString()
}

async function refreshObjects() {
  await wsStore.refreshOverviewTab(props.tab.id)
}

function onSchemaChange(ev: Event) {
  const nextSchema = (ev.target as HTMLSelectElement).value
  wsStore.setOverviewSchema(props.tab.id, nextSchema)
}

function openBrowse(name: string, objectKind: 'table' | 'view' | 'mview' = 'table') {
  if (!isSchemaConfirmed.value) return
  void wsStore.openTableBrowse(props.tab.connectionId, props.tab.database, props.tab.schema, name, objectKind)
}

function openDdl(name: string) {
  if (!isSchemaConfirmed.value) return
  uiStore.openTableDdl({
    connectionId: props.tab.connectionId,
    database: props.tab.database,
    schema: props.tab.schema,
    table: name,
  })
}

function openViewDef(name: string) {
  if (!isSchemaConfirmed.value) return
  uiStore.openTableDdl({
    kind: 'view',
    connectionId: props.tab.connectionId,
    database: props.tab.database,
    schema: props.tab.schema,
    table: name,
  })
}

function onRowDblClick(row: OverviewRow) {
  if (row.section === 'sequences') return
  if (row.section === 'views' && viewsDefinitionOnly.value) {
    openViewDef(row.name)
    return
  }
  const objectKind =
    row.section === 'views' ? (row.kind === ObjectKind.ObjectMatView ? 'mview' : 'view') : 'table'
  openBrowse(row.name, objectKind)
}

function openQuickQuery(name?: string) {
  void wsStore.openOverviewQuery(props.tab.id, name)
}

function openNewTableDesigner() {
  if (newTableDisabled.value) return
  void wsStore.openTableDesigner(props.tab.connectionId, props.tab.database, props.tab.schema, '')
}

function openTableDesigner(name: string) {
  if (!isSchemaConfirmed.value || !name) return
  void wsStore.openTableDesigner(props.tab.connectionId, props.tab.database, props.tab.schema, name)
}

function openSchemaDiff() {
  if (Boolean(caps.value?.viewDefinitionsOnly)) return
  wsStore.openSchemaDiff({
    sourceConnectionId: props.tab.connectionId,
    sourceDatabase: props.tab.database,
    sourceSchema: isSchemaConfirmed.value ? props.tab.schema : '',
  })
}

function openERDiagram() {
  if (Boolean(caps.value?.viewDefinitionsOnly) || !isSchemaConfirmed.value) return
  wsStore.openERDiagram(
    props.tab.connectionId,
    props.tab.database,
    hasSchemas.value ? props.tab.schema : '',
  )
}

function openSqlExport(tables?: string[]) {
  if (sqlTransferDisabled.value) return
  const storedSelectedTables =
    props.tab.activeSection === 'tables'
      ? allTables.value.filter((t) => selectedSet.value.has(t.name)).map((t) => t.name)
      : []
  const targetTables =
    tables && tables.length > 0
      ? tables
      : storedSelectedTables.length > 0
        ? storedSelectedTables
        : allTables.value.map((t) => t.name)
  uiStore.openSqlExportModal({
    connectionId: props.tab.connectionId,
    database: props.tab.database,
    schema: props.tab.schema,
    tables: targetTables,
  })
}

function openSqlImport() {
  if (sqlImportDisabled.value) return
  uiStore.openSqlImportModal({
    connectionId: props.tab.connectionId,
    database: props.tab.database,
    schema: props.tab.schema,
  })
}

function openDataExport(table: string) {
  if (sqlTransferDisabled.value || !table) return
  uiStore.openDataExportModal({
    connectionId: props.tab.connectionId,
    database: props.tab.database,
    schema: props.tab.schema,
    table,
  })
}

function openDataImport(table: string) {
  if (sqlImportDisabled.value || !table) return
  uiStore.openDataImportModal({
    connectionId: props.tab.connectionId,
    database: props.tab.database,
    schema: props.tab.schema,
    table,
  })
}

async function copyNames(names: string[]) {
  if (!isSchemaConfirmed.value || names.length === 0) return
  const formatted = names.map((n) => (props.tab.schema ? `${props.tab.schema}.${n}` : n)).join('\n')
  if (await copyToClipboard(formatted)) {
    uiStore.notify('success', names.length > 1 ? `已复制 ${names.length} 个对象名` : `已复制 ${formatted}`)
  } else {
    uiStore.notify('warning', '复制失败', '当前环境不支持剪贴板写入')
  }
}

async function copyDdls(names: string[]) {
  if (!isSchemaConfirmed.value || names.length === 0 || copyingDdl.value) return
  copyingDdl.value = true
  const targetConnId = props.tab.connectionId
  const targetDb = props.tab.database
  const targetSchema = props.tab.schema
  const startEpoch = connStore.getConnectionEpoch(targetConnId)
  const targetNames = [...names]
  const useViewDefApi = props.tab.activeSection === 'views' && viewsDefinitionOnly.value
  const label = useViewDefApi ? '视图声明' : 'DDL'
  try {
    const parts: string[] = []
    for (const name of targetNames) {
      if (connStore.getConnectionEpoch(targetConnId) !== startEpoch) {
        uiStore.notify('warning', `连接状态已变化，已中止批量复制${label}`)
        return
      }
      const ddl = useViewDefApi
        ? (await api.getViewDefinition(targetConnId, targetDb, targetSchema, name)).text
        : await api.getTableDDL(targetConnId, targetDb, targetSchema, name)
      if (connStore.getConnectionEpoch(targetConnId) !== startEpoch) {
        uiStore.notify('warning', `连接状态已变化，已中止批量复制${label}`)
        return
      }
      parts.push(ddl.trim())
    }
    const combined = parts.filter(Boolean).join('\n\n')
    if (combined && (await copyToClipboard(combined))) {
      uiStore.notify(
        'success',
        useViewDefApi
          ? targetNames.length > 1
            ? `已复制 ${targetNames.length} 个视图的声明`
            : `已复制 ${targetNames[0]} 的视图声明`
          : targetNames.length > 1
            ? `已复制 ${targetNames.length} 个对象的 DDL`
            : `已复制 ${targetNames[0]} 的 DDL`,
      )
    } else {
      uiStore.notify('warning', `未获取到可复制的${label}`)
    }
  } catch (err) {
    if (connStore.getConnectionEpoch(targetConnId) !== startEpoch) {
      return
    }
    const appErr = parseAppError(err)
    uiStore.notify('error', `获取${label}失败`, appErr.message)
  } finally {
    copyingDdl.value = false
  }
}

function requestTruncate(tables: string[]) {
  if (!isSchemaConfirmed.value || tables.length === 0) return
  if (cleanupDisabled.value) {
    uiStore.notify('warning', '只读连接已禁用清空表操作')
    return
  }
  uiStore.openCleanupModal({
    action: CleanupAction.CleanupActionTruncate,
    connectionId: props.tab.connectionId,
    database: props.tab.database,
    schema: props.tab.schema,
    tables,
  })
}

function requestDrop(objects: ObjectRef[]) {
  if (!isSchemaConfirmed.value || objects.length === 0) return
  if (cleanupDisabled.value) {
    uiStore.notify('warning', '只读连接已禁用删除对象操作')
    return
  }
  uiStore.openCleanupModal({
    action: CleanupAction.CleanupActionDrop,
    connectionId: props.tab.connectionId,
    database: props.tab.database,
    schema: props.tab.schema,
    objects,
  })
}

function openRowMenu(ev: MouseEvent, row: OverviewRow) {
  ev.stopPropagation()
  const rect = (ev.currentTarget as HTMLElement).getBoundingClientRect()
  rowMenu.value = {
    x: Math.max(8, Math.min(rect.right - 176, window.innerWidth - 188)),
    y: Math.max(8, Math.min(rect.bottom + 4, window.innerHeight - 260)),
    kind: row.kind,
    name: row.name,
    isTable: row.section === 'tables',
    isView: row.section === 'views',
  }
}

function closeRowMenu() {
  rowMenu.value = null
}

onMounted(() => {
  window.addEventListener('click', closeRowMenu)
})

onBeforeUnmount(() => {
  window.removeEventListener('click', closeRowMenu)
})
</script>

<template>
  <div data-testid="database-overview-view" class="flex flex-col flex-1 min-h-0 overflow-hidden bg-canvas">
    <!-- Top Header & Metadata Bar -->
    <div class="px-4 py-2.5 border-b border-border bg-surface flex flex-wrap items-center justify-between gap-3 shrink-0">
      <div class="flex flex-wrap items-center gap-2 min-w-0">
        <span
          class="w-2.5 h-2.5 rounded-full shrink-0"
          :style="{ background: envColorHex(conn?.envColor) }"
        />
        <Database class="w-4 h-4 shrink-0 text-accent" />
        <span class="font-semibold text-sm text-ink truncate">
          {{ isMultiDb ? tab.database : conn?.name || tab.database }}
        </span>
        <span v-if="conn" class="text-xs text-ink-muted truncate">
          {{ engineLabel(dialect || conn.driver) }} · {{ conn.name }}
        </span>

        <!-- PostgreSQL Schema Switcher -->
        <div v-if="hasSchemas" class="flex items-center gap-1 ml-1">
          <Layers class="w-3.5 h-3.5 text-ink-muted shrink-0" />
          <select
            :value="isSchemaConfirmed ? tab.schema : ''"
            data-testid="overview-schema-select"
            class="input-field input-field-sm h-7 py-0 text-xs font-mono-tabular"
            @change="onSchemaChange"
          >
            <option v-if="!isSchemaConfirmed && availableSchemas.length > 0" value="" disabled>
              请选择 Schema
            </option>
            <option v-for="sch in availableSchemas" :key="sch" :value="sch">
              {{ sch }}
            </option>
          </select>
        </div>

        <!-- Charset / Collation Badge -->
        <span
          v-if="dbInfo?.charset || dbInfo?.collation"
          class="px-2 py-0.5 rounded-full text-[11px] font-mono-tabular bg-subtle text-ink-secondary shrink-0"
        >
          {{ [dbInfo?.charset, dbInfo?.collation].filter(Boolean).join(' / ') }}
        </span>

        <!-- SQLite File Path Badge -->
        <span
          v-if="!isMultiDb && conn?.params.filePath"
          class="px-2 py-0.5 rounded-full text-[11px] font-mono-tabular bg-subtle text-ink-secondary max-w-[320px] truncate"
          :title="conn.params.filePath"
        >
          {{ conn.params.filePath }}
        </span>

        <!-- Oracle Server Identity Badge -->
        <span
          v-if="activeConn?.serverPdb || activeConn?.transportMode"
          data-testid="overview-oracle-identity-badge"
          class="px-2 py-0.5 rounded-full text-[11px] font-mono-tabular bg-subtle text-ink-secondary shrink-0"
          :title="[
            activeConn.serverPdb ? `PDB: ${activeConn.serverPdb}` : '',
            activeConn.serverService ? `Service: ${activeConn.serverService}` : '',
            activeConn.serverVersion ? `版本: ${activeConn.serverVersion}` : '',
            activeConn.transportMode ? `传输: ${activeConn.transportMode}` : '',
          ].filter(Boolean).join(' · ')"
        >
          {{ [activeConn.serverPdb ? `PDB ${activeConn.serverPdb}` : '', activeConn.transportMode || ''].filter(Boolean).join(' · ') }}
        </span>

        <!-- Read-only / Query-Restricted Badge -->
        <span
          v-if="cleanupDisabled"
          data-testid="overview-readonly-badge"
          class="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] font-medium bg-warning-soft text-warning shrink-0"
          :title="isRestrictedReadOnly ? '只读连接：已禁用网格写入与对象清理，查询工作台为受限只读' : '只读连接'"
        >
          <Shield class="w-3 h-3" />
          {{ isRestrictedReadOnly ? '受限只读' : '只读连接' }}
        </span>
        <span
          v-else-if="isRestrictedReadOnly"
          data-testid="overview-writable-restricted-sql-badge"
          class="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] font-medium bg-subtle text-ink-secondary shrink-0"
          title="已开放参数化网格编辑与对象清理 (受数据库账号权限决定)；SQL 查询工作台仍保持受限只读"
        >
          <Shield class="w-3 h-3 text-accent" />
          网格与清理可写 · 查询受限
        </span>
      </div>

      <div class="flex items-center gap-1.5 shrink-0">
        <button
          type="button"
          data-testid="overview-new-table-btn"
          class="btn btn-primary btn-sm"
          :disabled="newTableDisabled"
          :title="newTableDisabledTitle"
          @click="openNewTableDesigner"
        >
          <Plus class="w-3.5 h-3.5" />
          新建表
        </button>
        <button
          type="button"
          data-testid="overview-new-query-btn"
          class="btn btn-sm"
          @click="openQuickQuery()"
        >
          <Play class="w-3.5 h-3.5" />
          新建查询
        </button>
        <button
          type="button"
          data-testid="overview-schema-diff-btn"
          class="btn btn-sm"
          :disabled="Boolean(caps?.viewDefinitionsOnly)"
          :title="caps?.viewDefinitionsOnly ? '当前连接仅支持只读视图声明' : '以当前库/Schema 为源打开只读结构对比'"
          @click="openSchemaDiff"
        >
          <GitCompareArrows class="w-3.5 h-3.5" />
          结构对比
        </button>
        <button
          type="button"
          data-testid="overview-er-diagram-btn"
          class="btn btn-sm"
          :disabled="Boolean(caps?.viewDefinitionsOnly) || !isSchemaConfirmed"
          :title="
            caps?.viewDefinitionsOnly
              ? '当前连接仅支持只读视图声明'
              : !isSchemaConfirmed
                ? '请先确认当前 Schema 后再查看 ER 图'
                : '查看当前库/Schema 的只读可视化 ER 关系图'
          "
          @click="openERDiagram"
        >
          <Network class="w-3.5 h-3.5" />
          ER 图
        </button>
        <button
          type="button"
          data-testid="overview-export-sql-btn"
          class="btn btn-sm"
          :disabled="sqlTransferDisabled"
          :title="sqlExportDisabledTitle"
          @click="openSqlExport()"
        >
          <Download class="w-3.5 h-3.5" />
          导出 SQL
        </button>
        <button
          type="button"
          data-testid="overview-import-sql-btn"
          class="btn btn-sm"
          :disabled="sqlImportDisabled"
          :title="sqlImportDisabledTitle"
          @click="openSqlImport()"
        >
          <FileUp class="w-3.5 h-3.5" />
          导入 SQL
        </button>
        <button
          type="button"
          data-testid="overview-refresh-btn"
          class="btn btn-sm"
          :disabled="isLoading"
          title="刷新当前库对象列表 (F5)"
          @click="refreshObjects"
        >
          <RefreshCw class="w-3.5 h-3.5" :class="isLoading ? 'animate-spin' : ''" />
          刷新
        </button>
      </div>
    </div>

    <!-- Section Tabs & Search Toolbar -->
    <div class="px-4 py-2 border-b border-border bg-surface/60 flex flex-wrap items-center justify-between gap-2 shrink-0">
      <div role="tablist" aria-label="数据库对象分类" class="flex items-center gap-1">
        <button
          :id="`overview-tab-tables-${tab.id}`"
          type="button"
          role="tab"
          :aria-selected="tab.activeSection === 'tables'"
          :aria-controls="`overview-tabpanel-${tab.id}`"
          data-testid="overview-section-tables"
          class="px-3 py-1.5 rounded-md text-xs font-medium border-0 cursor-pointer transition-colors flex items-center gap-1.5"
          :class="
            tab.activeSection === 'tables'
              ? 'bg-accent-soft text-accent-text'
              : 'bg-transparent text-ink-secondary hover:bg-subtle'
          "
          @click="wsStore.setOverviewSection(tab.id, 'tables')"
        >
          <Table2 class="w-3.5 h-3.5" />
          <span>表</span>
          <span class="font-mono-tabular text-[11px] opacity-80">{{ allTables.length }}</span>
        </button>

        <button
          v-if="supportsViews"
          :id="`overview-tab-views-${tab.id}`"
          type="button"
          role="tab"
          :aria-selected="tab.activeSection === 'views'"
          :aria-controls="`overview-tabpanel-${tab.id}`"
          data-testid="overview-section-views"
          :title="supportsMatViews ? '视图与物化视图' : '视图'"
          class="px-3 py-1.5 rounded-md text-xs font-medium border-0 cursor-pointer transition-colors flex items-center gap-1.5"
          :class="
            tab.activeSection === 'views'
              ? 'bg-accent-soft text-accent-text'
              : 'bg-transparent text-ink-secondary hover:bg-subtle'
          "
          @click="wsStore.setOverviewSection(tab.id, 'views')"
        >
          <Eye class="w-3.5 h-3.5" />
          <span>视图</span>
          <span class="font-mono-tabular text-[11px] opacity-80">{{ allViews.length }}</span>
        </button>

        <button
          v-if="supportsSequences"
          :id="`overview-tab-sequences-${tab.id}`"
          type="button"
          role="tab"
          :aria-selected="tab.activeSection === 'sequences'"
          :aria-controls="`overview-tabpanel-${tab.id}`"
          data-testid="overview-section-sequences"
          class="px-3 py-1.5 rounded-md text-xs font-medium border-0 cursor-pointer transition-colors flex items-center gap-1.5"
          :class="
            tab.activeSection === 'sequences'
              ? 'bg-accent-soft text-accent-text'
              : 'bg-transparent text-ink-secondary hover:bg-subtle'
          "
          @click="wsStore.setOverviewSection(tab.id, 'sequences')"
        >
          <Hash class="w-3.5 h-3.5" />
          <span>序列</span>
          <span class="font-mono-tabular text-[11px] opacity-80">{{ allSequences.length }}</span>
        </button>
      </div>

      <!-- Search Filter -->
      <div class="relative w-64 max-w-full">
        <Search class="w-3.5 h-3.5 absolute left-2.5 top-1/2 -translate-y-1/2 pointer-events-none text-ink-faint" />
        <input
          :value="tab.searchQuery"
          data-testid="overview-search-input"
          type="text"
          class="input-field input-field-sm w-full pl-8 pr-7"
          placeholder="搜索名称或注释..."
          @input="wsStore.setOverviewSearch(tab.id, ($event.target as HTMLInputElement).value)"
        />
        <button
          v-if="tab.searchQuery"
          type="button"
          class="absolute right-1.5 top-1/2 -translate-y-1/2 w-5 h-5 rounded flex items-center justify-center border-0 bg-transparent text-ink-muted hover:text-ink cursor-pointer"
          title="清除搜索"
          @click="wsStore.setOverviewSearch(tab.id, '')"
        >
          <X class="w-3 h-3" />
        </button>
      </div>
    </div>

    <!-- Column Header -->
    <div class="px-4 h-8 border-b border-border bg-subtle/60 flex items-center gap-3 text-[11px] font-medium text-ink-muted shrink-0 select-none">
      <div class="w-6 flex items-center justify-center shrink-0">
        <input
          type="checkbox"
          data-testid="overview-select-all"
          :checked="allVisibleSelected"
          :indeterminate="someVisibleSelected"
          :disabled="activeRows.length === 0"
          @change="toggleSelectAll"
        />
      </div>
      <div class="w-60 min-w-[160px] shrink-0">名称</div>
      <div v-if="tab.activeSection === 'tables'" class="w-24 shrink-0">引擎</div>
      <div v-if="tab.activeSection === 'tables'" class="w-24 text-right shrink-0">估算行数</div>
      <div v-if="tab.activeSection === 'views'" class="w-24 shrink-0">类型</div>
      <div class="flex-1 min-w-0">{{ tab.activeSection === 'sequences' ? '元数据 / 注释' : '注释' }}</div>
      <div class="w-56 text-right shrink-0">操作</div>
    </div>

    <!-- Virtualized Object List Body -->
    <div
      :id="`overview-tabpanel-${tab.id}`"
      ref="scrollRef"
      role="tabpanel"
      :aria-labelledby="`overview-tab-${tab.activeSection}-${tab.id}`"
      class="flex-1 min-h-0 overflow-y-auto"
    >
      <div v-if="isLoading && activeRows.length === 0" class="py-16 flex items-center justify-center gap-2 text-xs text-ink-muted">
        <Loader2 class="w-4 h-4 animate-spin" />
        <span>正在加载对象列表...</span>
      </div>

      <div
        v-else-if="hasSchemas && !isSchemaConfirmed"
        data-testid="overview-schema-unconfirmed"
        :data-schema-state="unconfirmedSchemaState"
        class="py-16 text-center text-xs text-ink-muted space-y-2.5"
      >
        <template v-if="unconfirmedSchemaState === 'empty_list'">
          <div>当前库没有可用的 Schema</div>
        </template>
        <template v-else-if="unconfirmedSchemaState === 'desired_missing'">
          <div>原选择的 Schema「{{ tab.desiredSchema }}」不在当前列表中，请从上方下拉框重新选择</div>
        </template>
        <template v-else-if="unconfirmedSchemaState === 'select_needed'">
          <div>请从上方下拉框选择要查看的 Schema</div>
        </template>
        <template v-else>
          <div>未能加载当前库的 Schema 列表，未加载对象</div>
          <button
            type="button"
            data-testid="overview-retry-schemas-btn"
            class="btn btn-sm"
            :disabled="isLoading"
            @click="refreshObjects"
          >
            <RefreshCw class="w-3.5 h-3.5" />
            重新加载
          </button>
        </template>
      </div>

      <div
        v-else-if="objectsLoadError"
        data-testid="overview-objects-load-error"
        class="py-16 text-center text-xs text-ink-muted space-y-2.5"
      >
        <div>加载对象列表失败：{{ objectsLoadError }}</div>
        <button
          type="button"
          data-testid="overview-retry-objects-btn"
          class="btn btn-sm"
          :disabled="isLoading"
          @click="refreshObjects"
        >
          <RefreshCw class="w-3.5 h-3.5" />
          重新加载
        </button>
      </div>

      <div v-else-if="activeRows.length === 0" class="py-16 text-center text-xs text-ink-muted space-y-1">
        <div>{{ tab.searchQuery ? '未找到匹配的对象' : '当前分类暂无对象' }}</div>
      </div>

      <div v-else class="relative w-full" :style="{ height: `${totalRowsHeight}px` }">
        <div
          v-for="{ vItem, row } in visibleRows"
          :key="`${row.section}::${row.name}`"
          data-testid="overview-object-row"
          :data-object-name="row.name"
          :data-object-kind="row.kind"
          class="absolute left-0 top-0 w-full px-4 border-b border-border/60 flex items-center gap-3 text-xs transition-colors"
          :class="selectedSet.has(row.name) ? 'bg-accent-soft/50' : 'hover:bg-subtle/60'"
          :style="{
            height: `${vItem.size}px`,
            transform: `translateY(${vItem.start}px)`,
          }"
          @dblclick="onRowDblClick(row)"
        >
          <div class="w-6 flex items-center justify-center shrink-0" @click.stop>
            <input
              type="checkbox"
              :data-testid="`overview-row-check-${row.name}`"
              :checked="selectedSet.has(row.name)"
              @change="toggleSelectRow(row.name)"
            />
          </div>

          <div class="w-60 min-w-[160px] shrink-0 flex items-center gap-1.5 min-w-0">
            <Table2 v-if="row.section === 'tables'" class="w-3.5 h-3.5 shrink-0 text-ink-muted" />
            <Eye v-else-if="row.section === 'views'" class="w-3.5 h-3.5 shrink-0 text-accent-text" />
            <Hash v-else class="w-3.5 h-3.5 shrink-0 text-ink-muted" />
            <span class="truncate font-medium text-ink" :title="row.name">{{ row.name }}</span>
          </div>

          <div v-if="row.section === 'tables'" class="w-24 shrink-0 text-ink-secondary font-mono-tabular truncate">
            {{ row.table.engine || '—' }}
          </div>
          <div v-if="row.section === 'tables'" class="w-24 shrink-0 text-right text-ink-secondary font-mono-tabular">
            {{ formatRowCount(row.table.estimatedRows) }}
          </div>
          <div v-if="row.section === 'views'" class="w-24 shrink-0">
            <span
              class="px-1.5 py-0.5 rounded text-[11px]"
              :class="
                row.kind === ObjectKind.ObjectMatView
                  ? 'bg-accent-soft text-accent-text'
                  : 'bg-subtle text-ink-secondary'
              "
            >
              {{ row.kind === ObjectKind.ObjectMatView ? '物化视图' : '视图' }}
            </span>
          </div>

          <div
            class="flex-1 min-w-0 truncate text-ink-muted"
            :title="
              row.section === 'tables'
                ? row.table.comment
                : row.section === 'views'
                  ? row.view.comment
                  : row.sequence.comment
            "
          >
            {{
              (row.section === 'tables'
                ? row.table.comment
                : row.section === 'views'
                  ? row.view.comment
                  : row.sequence.comment) || '—'
            }}
          </div>

          <div class="w-56 shrink-0 flex items-center justify-end gap-1" @click.stop>
            <button
              v-if="row.section === 'views' && viewsDefinitionOnly"
              type="button"
              :data-testid="`overview-row-view-def-${row.name}`"
              class="btn btn-ghost btn-xs"
              :title="row.kind === ObjectKind.ObjectMatView ? '查看物化视图声明' : '查看视图声明'"
              @click="openViewDef(row.name)"
            >
              查看声明
            </button>
            <button
              v-if="row.section !== 'sequences' && !(row.section === 'views' && viewsDefinitionOnly)"
              type="button"
              class="btn btn-ghost btn-xs"
              title="实时浏览数据"
              @click="
                openBrowse(
                  row.name,
                  row.section === 'views' ? (row.kind === ObjectKind.ObjectMatView ? 'mview' : 'view') : 'table',
                )
              "
            >
              浏览
            </button>
            <button
              v-if="row.section === 'tables'"
              type="button"
              :data-testid="`overview-row-design-${row.name}`"
              class="btn btn-ghost btn-xs"
              :title="isReadOnly ? '以只读检查模式打开表设计器' : '打开透明表设计器修改表结构'"
              @click="openTableDesigner(row.name)"
            >
              <Wrench class="w-3 h-3" />
              设计表
            </button>
            <button
              v-if="row.section !== 'sequences' && !(row.section === 'views' && viewsDefinitionOnly)"
              type="button"
              class="btn btn-ghost btn-xs"
              title="查看结构与 DDL"
              @click="openDdl(row.name)"
            >
              DDL
            </button>
            <button
              v-if="row.section !== 'sequences' && !(row.section === 'views' && viewsDefinitionOnly)"
              type="button"
              :data-testid="`overview-row-query-${row.name}`"
              class="btn btn-ghost btn-xs"
              title="以此表新建查询"
              @click="openQuickQuery(row.name)"
            >
              查询
            </button>
            <button
              v-if="row.section === 'sequences'"
              type="button"
              :data-testid="`overview-row-copy-seq-${row.name}`"
              class="btn btn-ghost btn-xs"
              title="复制序列名"
              @click="copyNames([row.name])"
            >
              复制
            </button>
            <button
              v-if="row.section === 'sequences'"
              type="button"
              :data-testid="`overview-row-drop-seq-${row.name}`"
              class="btn btn-ghost btn-xs"
              :class="cleanupDisabled ? 'text-ink-faint cursor-not-allowed' : 'text-danger'"
              :disabled="cleanupDisabled"
              :title="cleanupDisabled ? '当前连接处于只读模式，已禁用破坏性操作' : '删除序列'"
              @click="!cleanupDisabled && requestDrop([{ kind: row.kind, name: row.name }])"
            >
              删除
            </button>
            <button
              v-if="row.section !== 'sequences'"
              type="button"
              :data-testid="`overview-row-menu-btn-${row.name}`"
              class="btn btn-ghost btn-icon-xs"
              title="更多操作"
              @click="openRowMenu($event, row)"
            >
              <MoreVertical class="w-3.5 h-3.5" />
            </button>
          </div>
        </div>
      </div>
    </div>

    <!-- Bottom Contextual Batch Action Bar -->
    <div
      v-if="selectedRows.length > 0"
      data-testid="overview-batch-bar"
      class="px-4 py-2 border-t border-border-strong bg-elevated flex flex-wrap items-center justify-between gap-2 text-xs shrink-0"
    >
      <div class="font-medium text-ink">
        已选择 <span class="font-mono-tabular text-accent-text">{{ selectedRows.length }}</span> 项
      </div>

      <div class="flex flex-wrap items-center gap-1.5">
        <button
          type="button"
          data-testid="overview-batch-copy-names"
          class="btn btn-sm"
          @click="copyNames(selectedRows.map((r) => r.name))"
        >
          <Copy class="w-3.5 h-3.5" />
          复制名称
        </button>

        <button
          v-if="tab.activeSection !== 'sequences'"
          type="button"
          data-testid="overview-batch-copy-ddl"
          class="btn btn-sm"
          :disabled="copyingDdl"
          @click="copyDdls(selectedRows.map((r) => r.name))"
        >
          <Loader2 v-if="copyingDdl" class="w-3.5 h-3.5 animate-spin" />
          <FileCode2 v-else class="w-3.5 h-3.5" />
          {{ tab.activeSection === 'views' && viewsDefinitionOnly ? '复制视图声明' : '复制 DDL' }}
        </button>

        <button
          v-if="tab.activeSection === 'tables'"
          type="button"
          data-testid="overview-batch-export-sql"
          class="btn btn-sm"
          :disabled="sqlTransferDisabled"
          :title="sqlExportDisabledTitle"
          @click="openSqlExport(selectedRows.map((r) => r.name))"
        >
          <Download class="w-3.5 h-3.5" />
          导出 SQL 文件
        </button>

        <button
          v-if="tab.activeSection === 'tables'"
          type="button"
          data-testid="overview-batch-truncate"
          class="btn btn-danger btn-sm"
          :disabled="cleanupDisabled"
          :title="cleanupDisabled ? '当前连接处于只读模式，已禁用破坏性操作' : '清空所选表的数据'"
          @click="requestTruncate(selectedRows.map((r) => r.name))"
        >
          <Eraser class="w-3.5 h-3.5" />
          批量清空
        </button>

        <button
          type="button"
          data-testid="overview-batch-drop"
          class="btn btn-danger btn-sm"
          :disabled="cleanupDisabled"
          :title="cleanupDisabled ? '当前连接处于只读模式，已禁用破坏性操作' : '删除所选对象'"
          @click="requestDrop(selectedRows.map((r) => ({ kind: r.kind, name: r.name })))"
        >
          <Trash2 class="w-3.5 h-3.5" />
          批量删除
        </button>

        <button
          type="button"
          data-testid="overview-batch-clear"
          class="btn btn-ghost btn-sm"
          @click="clearSelection"
        >
          取消选择
        </button>
      </div>
    </div>

    <!-- Row Overflow Action Menu -->
    <div
      v-if="rowMenu"
      data-testid="overview-row-menu"
      class="fixed z-50 w-44 rounded-lg border border-border-strong bg-elevated py-1 shadow-xl"
      :style="{ left: `${rowMenu.x}px`, top: `${rowMenu.y}px` }"
      @click.stop
    >
      <button
        v-if="rowMenu.isTable"
        type="button"
        data-testid="overview-row-menu-design"
        class="w-full text-left px-3 py-1.5 text-xs text-ink hover:bg-subtle border-0 bg-transparent cursor-pointer"
        @click="openTableDesigner(rowMenu.name); closeRowMenu()"
      >
        设计表
      </button>
      <button
        type="button"
        class="w-full text-left px-3 py-1.5 text-xs text-ink hover:bg-subtle border-0 bg-transparent cursor-pointer"
        @click="copyNames([rowMenu.name]); closeRowMenu()"
      >
        复制名称
      </button>
      <button
        type="button"
        class="w-full text-left px-3 py-1.5 text-xs text-ink hover:bg-subtle border-0 bg-transparent cursor-pointer"
        @click="copyDdls([rowMenu.name]); closeRowMenu()"
      >
        {{ !rowMenu.isTable && viewsDefinitionOnly ? '复制视图声明' : '复制 DDL' }}
      </button>
      <button
        v-if="rowMenu.isTable"
        type="button"
        data-testid="overview-row-menu-export-sql"
        class="w-full text-left px-3 py-1.5 text-xs border-0 bg-transparent"
        :class="sqlTransferDisabled ? 'text-ink-faint cursor-not-allowed' : 'text-ink hover:bg-subtle cursor-pointer'"
        :disabled="sqlTransferDisabled"
        :title="sqlExportDisabledTitle"
        @click="!sqlTransferDisabled && (openSqlExport([rowMenu.name]), closeRowMenu())"
      >
        导出 SQL 文件
      </button>
      <button
        v-if="rowMenu.isTable"
        type="button"
        data-testid="overview-row-menu-export-data"
        class="w-full text-left px-3 py-1.5 text-xs border-0 bg-transparent"
        :class="sqlTransferDisabled ? 'text-ink-faint cursor-not-allowed' : 'text-ink hover:bg-subtle cursor-pointer'"
        :disabled="sqlTransferDisabled"
        :title="dataExportDisabledTitle"
        @click="!sqlTransferDisabled && (openDataExport(rowMenu.name), closeRowMenu())"
      >
        导出 CSV/JSON
      </button>
      <button
        v-if="rowMenu.isTable"
        type="button"
        data-testid="overview-row-menu-import-data"
        class="w-full text-left px-3 py-1.5 text-xs border-0 bg-transparent"
        :class="sqlImportDisabled ? 'text-ink-faint cursor-not-allowed' : 'text-ink hover:bg-subtle cursor-pointer'"
        :disabled="sqlImportDisabled"
        :title="dataImportDisabledTitle"
        @click="!sqlImportDisabled && (openDataImport(rowMenu.name), closeRowMenu())"
      >
        导入 CSV/JSON
      </button>
      <div class="my-1 border-t border-border" />
      <button
        v-if="rowMenu.isTable"
        type="button"
        data-testid="overview-row-menu-truncate"
        class="w-full text-left px-3 py-1.5 text-xs border-0 bg-transparent"
        :class="cleanupDisabled ? 'text-ink-faint cursor-not-allowed' : 'text-danger hover:bg-danger-soft cursor-pointer'"
        :disabled="cleanupDisabled"
        :title="cleanupDisabled ? '当前连接处于只读模式，已禁用破坏性操作' : ''"
        @click="!cleanupDisabled && (requestTruncate([rowMenu.name]), closeRowMenu())"
      >
        清空表
      </button>
      <button
        type="button"
        data-testid="overview-row-menu-drop"
        class="w-full text-left px-3 py-1.5 text-xs border-0 bg-transparent"
        :class="cleanupDisabled ? 'text-ink-faint cursor-not-allowed' : 'text-danger hover:bg-danger-soft cursor-pointer'"
        :disabled="cleanupDisabled"
        :title="cleanupDisabled ? '当前连接处于只读模式，已禁用破坏性操作' : ''"
        @click="!cleanupDisabled && (requestDrop([{ kind: rowMenu.kind, name: rowMenu.name }]), closeRowMenu())"
      >
        删除{{ rowMenu.isTable ? '表' : rowMenu.kind === ObjectKind.ObjectMatView ? '物化视图' : '视图' }}
      </button>
    </div>
  </div>
</template>
