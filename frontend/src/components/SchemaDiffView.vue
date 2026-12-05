<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import {
  AlertTriangle,
  ArrowLeftRight,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Code2,
  Copy,
  Database,
  ExternalLink,
  GitCompareArrows,
  KeyRound,
  Layers,
  Link2,
  ListChecks,
  Loader2,
  Play,
  Search,
  Settings2,
  Shield,
  Table2,
  X,
} from 'lucide-vue-next'
import { api, parseAppError } from '@/api/client'
import {
  EngineType,
  SCHEMA_DIFF_CHANGE,
  SCHEMA_DIFF_STATUS,
  type AppError,
  type DesignerColumn,
  type DesignerForeignKey,
  type DesignerIndex,
  type SchemaDiffResult,
  type SchemaDiffStatus,
  type TableDiffItem,
} from '@/api/types'
import { useConnectionsStore } from '@/stores/connections'
import { useSchemaStore } from '@/stores/schema'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore, type SchemaDiffTab } from '@/stores/workspace'
import { copyToClipboard } from '@/utils/clipboard'
import { engineLabel, envColorHex, formatDuration } from '@/utils/format'

const props = withDefaults(
  defineProps<{
    tab: SchemaDiffTab
    active?: boolean
  }>(),
  {
    active: true,
  },
)

const connStore = useConnectionsStore()
const schemaStore = useSchemaStore()
const wsStore = useWorkspaceStore()
const uiStore = useUiStore()

const sourceConnId = ref(props.tab.sourceConnectionId)
const sourceDb = ref(props.tab.sourceDatabase)
const sourceSchema = ref(props.tab.sourceSchema)

const targetConnId = ref(props.tab.targetConnectionId)
const targetDb = ref(props.tab.targetDatabase)
const targetSchema = ref(props.tab.targetSchema)

const loadingSourceMeta = ref(false)
const loadingTargetMeta = ref(false)
const comparing = ref(false)
const compareError = ref<AppError | null>(null)
const result = ref<SchemaDiffResult | null>(null)

interface ComparedScope {
  sourceConnectionId: string
  sourceConnEpoch: number
  sourceDatabase: string
  sourceSchema: string
  targetConnectionId: string
  targetConnEpoch: number
  targetDatabase: string
  targetSchema: string
}
const comparedScope = ref<ComparedScope | null>(null)

const statusFilter = ref<'all' | SchemaDiffStatus>('all')
const tableSearch = ref('')
const selectedTableName = ref('')
const syncPanelExpanded = ref(true)
const copiedFullSql = ref(false)
const copiedTableSql = ref(false)

let sourceMetaSeq = 0
let targetMetaSeq = 0
let compareSeq = 0

const sourceConn = computed(() => connStore.getConnection(sourceConnId.value))
const targetConn = computed(() => connStore.getConnection(targetConnId.value))
const sourceActive = computed(() => connStore.getActive(sourceConnId.value))
const targetActive = computed(() => connStore.getActive(targetConnId.value))

const sourceHasDatabases = computed(() =>
  sourceActive.value
    ? sourceActive.value.capabilities.hasDatabases !== false
    : sourceConn.value?.driver !== EngineType.EngineSQLite,
)
const targetHasDatabases = computed(() =>
  targetActive.value
    ? targetActive.value.capabilities.hasDatabases !== false
    : targetConn.value?.driver !== EngineType.EngineSQLite,
)
const sourceHasSchemas = computed(() =>
  sourceActive.value
    ? Boolean(sourceActive.value.capabilities.hasSchemas)
    : sourceConn.value?.driver === EngineType.EnginePostgres ||
      sourceConn.value?.driver === EngineType.EngineOracle,
)
const targetHasSchemas = computed(() =>
  targetActive.value
    ? Boolean(targetActive.value.capabilities.hasSchemas)
    : targetConn.value?.driver === EngineType.EnginePostgres ||
      targetConn.value?.driver === EngineType.EngineOracle,
)

const sourceDatabases = computed(() => schemaStore.databasesMap[sourceConnId.value] ?? [])
const targetDatabases = computed(() => schemaStore.databasesMap[targetConnId.value] ?? [])

const sourceSchemas = computed(() => {
  if (!sourceHasSchemas.value || !sourceConnId.value || !sourceDb.value) return []
  return schemaStore.schemasMap[schemaStore.dbKey(sourceConnId.value, sourceDb.value)] ?? []
})
const targetSchemas = computed(() => {
  if (!targetHasSchemas.value || !targetConnId.value || !targetDb.value) return []
  return schemaStore.schemasMap[schemaStore.dbKey(targetConnId.value, targetDb.value)] ?? []
})

const canCompare = computed(() => {
  if (comparing.value) return false
  if (!sourceConnId.value || !targetConnId.value) return false
  if (!sourceConn.value || !targetConn.value) return false
  if (sourceHasDatabases.value && !sourceDb.value) return false
  if (targetHasDatabases.value && !targetDb.value) return false
  if (sourceHasSchemas.value && !sourceSchema.value) return false
  if (targetHasSchemas.value && !targetSchema.value) return false
  return true
})

const currentEffectiveScope = computed<ComparedScope>(() => ({
  sourceConnectionId: sourceConnId.value,
  sourceConnEpoch: sourceConnId.value ? connStore.getConnectionEpoch(sourceConnId.value) : 0,
  sourceDatabase: sourceHasDatabases.value
    ? sourceDb.value
    : sourceConnId.value
      ? schemaStore.resolveEffectiveDatabase(sourceConnId.value, sourceDb.value || 'main')
      : '',
  sourceSchema: sourceHasSchemas.value ? sourceSchema.value : '',
  targetConnectionId: targetConnId.value,
  targetConnEpoch: targetConnId.value ? connStore.getConnectionEpoch(targetConnId.value) : 0,
  targetDatabase: targetHasDatabases.value
    ? targetDb.value
    : targetConnId.value
      ? schemaStore.resolveEffectiveDatabase(targetConnId.value, targetDb.value || 'main')
      : '',
  targetSchema: targetHasSchemas.value ? targetSchema.value : '',
}))

const isResultStale = computed(() => {
  if (!result.value) return false
  if (!comparedScope.value) return true
  const a = comparedScope.value
  const b = currentEffectiveScope.value
  return (
    a.sourceConnectionId !== b.sourceConnectionId ||
    a.sourceConnEpoch !== connStore.getConnectionEpoch(a.sourceConnectionId) ||
    a.sourceDatabase !== b.sourceDatabase ||
    a.sourceSchema !== b.sourceSchema ||
    a.targetConnectionId !== b.targetConnectionId ||
    a.targetConnEpoch !== connStore.getConnectionEpoch(a.targetConnectionId) ||
    a.targetDatabase !== b.targetDatabase ||
    a.targetSchema !== b.targetSchema
  )
})

const comparedTargetConnExists = computed(() =>
  Boolean(comparedScope.value && connStore.getConnection(comparedScope.value.targetConnectionId)),
)

const allTables = computed<TableDiffItem[]>(() => result.value?.tables ?? [])

const filteredTables = computed<TableDiffItem[]>(() => {
  const q = tableSearch.value.trim().toLowerCase()
  return allTables.value.filter((item) => {
    if (statusFilter.value !== 'all' && item.status !== statusFilter.value) {
      return false
    }
    if (!q) return true
    return (
      item.tableName.toLowerCase().includes(q) ||
      Boolean(item.sourceTable && item.sourceTable.toLowerCase().includes(q)) ||
      Boolean(item.targetTable && item.targetTable.toLowerCase().includes(q))
    )
  })
})

const selectedTable = computed<TableDiffItem | null>(() => {
  if (!filteredTables.value.length) return null
  return filteredTables.value.find((t) => t.tableName === selectedTableName.value) ?? filteredTables.value[0]
})

watch(filteredTables, (list) => {
  if (list.length === 0) {
    selectedTableName.value = ''
    return
  }
  if (!list.some((t) => t.tableName === selectedTableName.value)) {
    selectedTableName.value = list[0].tableName
  }
})

const isTargetOracle = computed(() => result.value?.targetEngine === EngineType.EngineOracle)
const isCrossEngine = computed(() => Boolean(result.value && !result.value.sameEngine))
const hasSyncSql = computed(() => Boolean(result.value?.syncSql && result.value.syncSql.trim().length > 0))
const canOpenSyncInQuery = computed(() =>
  Boolean(
    !comparing.value &&
      result.value?.sameEngine &&
      hasSyncSql.value &&
      !isTargetOracle.value &&
      comparedScope.value &&
      comparedTargetConnExists.value &&
      !isResultStale.value &&
      connStore.getConnectionEpoch(comparedScope.value.sourceConnectionId) === comparedScope.value.sourceConnEpoch &&
      connStore.getConnectionEpoch(comparedScope.value.targetConnectionId) === comparedScope.value.targetConnEpoch,
  ),
)
const openSyncInQueryTitle = computed(() => {
  if (!result.value) return ''
  if (comparing.value) {
    return '正在重新对比结构，请等待新对比结果返回'
  }
  if (isResultStale.value) {
    return '源端或目标端选择/连接配置已变更，当前同步 DDL 已过期，请重新点击「开始对比」后再打开查询标签'
  }
  if (!comparedTargetConnExists.value) {
    return '原目标连接已不存在，无法在查询标签打开同步 DDL'
  }
  if (!result.value.sameEngine) {
    return '跨引擎对比不自动生成同步 DDL，同步脚本仅支持同方言目标'
  }
  if (isTargetOracle.value) {
    return 'Oracle 自由 SQL 编辑器为受限只读模式，同步 DDL 仅供只读预览与复制，不可直接打开执行'
  }
  if (!hasSyncSql.value) {
    return '当前无待同步的 DDL 语句'
  }
  return '在目标连接的新建查询标签中打开同步 DDL (需手动审阅后执行)'
})

function syncTabMetadata() {
  const srcLabel = [sourceDb.value || sourceConn.value?.name || '', sourceSchema.value].filter(Boolean).join('.')
  const tgtLabel = [targetDb.value || targetConn.value?.name || '', targetSchema.value].filter(Boolean).join('.')
  let title = '结构对比'
  if (srcLabel && tgtLabel) {
    title = `对比: ${srcLabel} -> ${tgtLabel}`
  } else if (srcLabel) {
    title = `结构对比 · ${srcLabel}`
  }
  wsStore.setSchemaDiffTabState(props.tab.id, {
    title,
    connectionId: sourceConnId.value,
    sourceConnectionId: sourceConnId.value,
    sourceDatabase: sourceDb.value,
    sourceSchema: sourceSchema.value,
    targetConnectionId: targetConnId.value,
    targetDatabase: targetDb.value,
    targetSchema: targetSchema.value,
  })
}

async function ensureSideMeta(side: 'source' | 'target', connId: string, preferredDb?: string, preferredSchema?: string) {
  const isSource = side === 'source'
  const seq = isSource ? ++sourceMetaSeq : ++targetMetaSeq
  const isStillCurrent = () => (isSource ? sourceMetaSeq === seq : targetMetaSeq === seq)
  const setLoading = (v: boolean) => {
    if (isSource) loadingSourceMeta.value = v
    else loadingTargetMeta.value = v
  }
  const setDb = (v: string) => {
    if (isSource) sourceDb.value = v
    else targetDb.value = v
  }
  const setSchema = (v: string) => {
    if (isSource) sourceSchema.value = v
    else targetSchema.value = v
  }

  if (!connId) {
    setLoading(false)
    setDb('')
    setSchema('')
    syncTabMetadata()
    return
  }

  setLoading(true)
  try {
    let active = connStore.getActive(connId)
    if (!active) {
      const connected = await connStore.connect(connId)
      if (!isStillCurrent()) return
      active = connected ?? undefined
    }
    if (!active) {
      syncTabMetadata()
      return
    }

    if (active.capabilities.hasDatabases === false) {
      const resolvedDb = schemaStore.resolveEffectiveDatabase(connId, preferredDb || 'main')
      setDb(resolvedDb)
      setSchema('')
      syncTabMetadata()
      return
    }

    let dbs = schemaStore.databasesMap[connId] ?? []
    if (dbs.length === 0) {
      try {
        await schemaStore.loadDatabases(connId)
        if (!isStillCurrent()) return
        dbs = schemaStore.databasesMap[connId] ?? []
      } catch {
        if (!isStillCurrent()) return
        // Keep current db fallback if listDatabases fails
      }
    }

    const conn = connStore.getConnection(connId)
    const candidateDb = preferredDb || (isSource ? sourceDb.value : targetDb.value)
    let nextDb = candidateDb
    if (!nextDb || (dbs.length > 0 && !dbs.some((d) => d.name === nextDb))) {
      const defDb = active.currentDb || conn?.params.defaultDatabase || ''
      const foundDef = dbs.find((d) => d.name === defDb)
      const firstUser = dbs.find((d) => !d.isSystem)
      nextDb = foundDef?.name || firstUser?.name || dbs[0]?.name || defDb
    }
    setDb(nextDb)

    if (active.capabilities.hasSchemas && nextDb) {
      const dKey = schemaStore.dbKey(connId, nextDb)
      let schList = schemaStore.schemasMap[dKey] ?? []
      if (schList.length === 0) {
        try {
          const loaded = await schemaStore.loadSchemas(connId, nextDb)
          if (!isStillCurrent()) return
          schList = loaded ?? schemaStore.schemasMap[dKey] ?? []
        } catch {
          if (!isStillCurrent()) return
          // Ignore schema list errors here; user can still inspect error on compare
        }
      }
      const candidateSchema = preferredSchema || (isSource ? sourceSchema.value : targetSchema.value)
      let nextSchema = candidateSchema
      if (!nextSchema || (schList.length > 0 && !schList.includes(nextSchema))) {
        nextSchema =
          (active.currentSchema && schList.includes(active.currentSchema) ? active.currentSchema : '') ||
          schemaStore.resolveDefaultSchema(schList) ||
          schList[0] ||
          ''
      }
      setSchema(nextSchema)
    } else {
      setSchema('')
    }

    syncTabMetadata()
  } finally {
    if (isStillCurrent()) {
      setLoading(false)
    }
  }
}

async function onSourceConnChange(nextConnId: string) {
  sourceConnId.value = nextConnId
  sourceDb.value = ''
  sourceSchema.value = ''
  await ensureSideMeta('source', nextConnId)
}

async function onTargetConnChange(nextConnId: string) {
  targetConnId.value = nextConnId
  targetDb.value = ''
  targetSchema.value = ''
  await ensureSideMeta('target', nextConnId)
}

async function onSourceDbChange(nextDb: string) {
  sourceDb.value = nextDb
  sourceSchema.value = ''
  if (sourceHasSchemas.value && sourceConnId.value && nextDb) {
    await ensureSideMeta('source', sourceConnId.value, nextDb, '')
  } else {
    syncTabMetadata()
  }
}

async function onTargetDbChange(nextDb: string) {
  targetDb.value = nextDb
  targetSchema.value = ''
  if (targetHasSchemas.value && targetConnId.value && nextDb) {
    await ensureSideMeta('target', targetConnId.value, nextDb, '')
  } else {
    syncTabMetadata()
  }
}

function onSourceSchemaChange(nextSchema: string) {
  sourceSchema.value = nextSchema
  syncTabMetadata()
}

function onTargetSchemaChange(nextSchema: string) {
  targetSchema.value = nextSchema
  syncTabMetadata()
}

function swapSides() {
  if (comparing.value || loadingSourceMeta.value || loadingTargetMeta.value) return
  const prevSrc = { c: sourceConnId.value, d: sourceDb.value, s: sourceSchema.value }
  sourceConnId.value = targetConnId.value
  sourceDb.value = targetDb.value
  sourceSchema.value = targetSchema.value
  targetConnId.value = prevSrc.c
  targetDb.value = prevSrc.d
  targetSchema.value = prevSrc.s
  syncTabMetadata()
}

async function runCompare() {
  if (!canCompare.value) return
  const seq = ++compareSeq
  const reqScope: ComparedScope = { ...currentEffectiveScope.value }
  // Immediately invalidate previous sync DDL binding so stale SQL cannot be opened during refresh or after failure.
  comparedScope.value = null
  comparing.value = true
  compareError.value = null
  try {
    const res = await api.compareSchemas({
      sourceConnectionId: reqScope.sourceConnectionId,
      sourceDatabase: reqScope.sourceDatabase,
      sourceSchema: reqScope.sourceSchema,
      targetConnectionId: reqScope.targetConnectionId,
      targetDatabase: reqScope.targetDatabase,
      targetSchema: reqScope.targetSchema,
    })
    if (seq !== compareSeq) return
    result.value = res
    comparedScope.value = reqScope
    statusFilter.value = 'all'
    tableSearch.value = ''
    const list = res.tables ?? []
    const firstInteresting = list.find((t) => t.status !== SCHEMA_DIFF_STATUS.Identical) ?? list[0]
    selectedTableName.value = firstInteresting?.tableName ?? ''
    syncPanelExpanded.value = true
    syncTabMetadata()
  } catch (err) {
    if (seq !== compareSeq) return
    compareError.value = parseAppError(err)
  } finally {
    if (seq === compareSeq) {
      comparing.value = false
    }
  }
}

function toggleStatusFilter(next: 'all' | SchemaDiffStatus) {
  if (next !== 'all' && statusFilter.value === next) {
    statusFilter.value = 'all'
    return
  }
  statusFilter.value = next
}

function statusMeta(status: string): { label: string; badgeClass: string } {
  switch (status) {
    case SCHEMA_DIFF_STATUS.OnlyInSource:
      return { label: '仅源库', badgeClass: 'bg-success-soft text-success' }
    case SCHEMA_DIFF_STATUS.OnlyInTarget:
      return { label: '仅目标库', badgeClass: 'bg-warning-soft text-warning' }
    case SCHEMA_DIFF_STATUS.Modified:
      return { label: '有差异', badgeClass: 'bg-accent-soft text-accent-text' }
    case SCHEMA_DIFF_STATUS.Identical:
      return { label: '一致', badgeClass: 'bg-subtle text-ink-muted' }
    case SCHEMA_DIFF_STATUS.Unsupported:
      return { label: '不支持', badgeClass: 'bg-danger-soft text-danger' }
    default:
      return { label: status, badgeClass: 'bg-subtle text-ink-secondary' }
  }
}

function changeKindMeta(kind: string): { label: string; badgeClass: string } {
  switch (kind) {
    case SCHEMA_DIFF_CHANGE.Added:
      return { label: '新增', badgeClass: 'bg-success-soft text-success' }
    case SCHEMA_DIFF_CHANGE.Removed:
      return { label: '移除', badgeClass: 'bg-danger-soft text-danger' }
    case SCHEMA_DIFF_CHANGE.Modified:
      return { label: '修改', badgeClass: 'bg-warning-soft text-warning' }
    default:
      return { label: kind, badgeClass: 'bg-subtle text-ink-secondary' }
  }
}

function formatColumnSummary(col?: DesignerColumn | null): string {
  if (!col) return '—'
  const parts: string[] = [col.dataType || '']
  parts.push(col.nullable ? 'NULL' : 'NOT NULL')
  if (col.primaryKey) parts.push('PK')
  if (col.autoIncrement) parts.push('AUTO_INCREMENT')
  if (col.identityKind) parts.push(`IDENTITY(${col.identityKind})`)
  if (col.isGenerated) parts.push(col.generatedStored ? 'GENERATED STORED' : 'GENERATED VIRTUAL')
  if (col.defaultExpr !== undefined && col.defaultExpr !== null && col.defaultExpr !== '') {
    parts.push(`DEFAULT ${col.defaultExpr}`)
  }
  if (col.comment) parts.push(`/* ${col.comment} */`)
  return parts.filter(Boolean).join(' · ')
}

function formatIndexSummary(idx?: DesignerIndex | null): string {
  if (!idx) return '—'
  const parts: string[] = []
  if (idx.unique) parts.push('UNIQUE')
  if (idx.method) parts.push(idx.method.toUpperCase())
  parts.push(`(${(idx.columns ?? []).join(', ')})`)
  if (idx.whereClause) parts.push(`WHERE ${idx.whereClause}`)
  return parts.join(' ')
}

function formatFkSummary(fk?: DesignerForeignKey | null): string {
  if (!fk) return '—'
  const cols = (fk.columns ?? []).join(', ')
  const refCols = (fk.refColumns ?? []).join(', ')
  const refTarget = fk.refSchema ? `${fk.refSchema}.${fk.refTable}` : fk.refTable
  const parts = [`(${cols}) -> ${refTarget}(${refCols})`]
  if (fk.onUpdate) parts.push(`ON UPDATE ${fk.onUpdate}`)
  if (fk.onDelete) parts.push(`ON DELETE ${fk.onDelete}`)
  return parts.join(' · ')
}

function tableDiffSummaryChips(item: TableDiffItem): string[] {
  const chips: string[] = []
  if (item.columnDiffs?.length) chips.push(`列 ${item.columnDiffs.length}`)
  if (item.indexDiffs?.length) chips.push(`索引 ${item.indexDiffs.length}`)
  if (item.fkDiffs?.length) chips.push(`外键 ${item.fkDiffs.length}`)
  if (item.checkDiffs?.length) chips.push(`检查 ${item.checkDiffs.length}`)
  if (item.optionDiffs?.length) chips.push(`选项 ${item.optionDiffs.length}`)
  return chips
}

function hasExecutableSyncSql(item: TableDiffItem): boolean {
  if ((item.unsupportedReasons?.length ?? 0) > 0) return false
  const sql = item.syncSql ?? ''
  if (!sql.trim()) return false
  return sql
    .split(/\r?\n/)
    .map((line) => line.trim())
    .some((line) => line.length > 0 && !line.startsWith('--'))
}

async function copyFullSyncSql() {
  if (!hasSyncSql.value || !result.value) return
  if (await copyToClipboard(result.value.syncSql)) {
    copiedFullSql.value = true
    uiStore.notify('success', '已复制同步 DDL 脚本')
    window.setTimeout(() => {
      copiedFullSql.value = false
    }, 1800)
  } else {
    uiStore.notify('warning', '复制失败', '当前环境不支持剪贴板写入')
  }
}

async function copyTableSyncSql(sql: string) {
  if (!sql.trim()) return
  if (await copyToClipboard(sql)) {
    copiedTableSql.value = true
    uiStore.notify('success', '已复制本表同步 SQL')
    window.setTimeout(() => {
      copiedTableSql.value = false
    }, 1800)
  } else {
    uiStore.notify('warning', '复制失败', '当前环境不支持剪贴板写入')
  }
}

async function openSyncSqlInQueryTab() {
  if (!canOpenSyncInQuery.value || !result.value || !comparedScope.value || isResultStale.value || comparing.value) {
    return
  }
  const lockedScope = comparedScope.value
  if (
    connStore.getConnectionEpoch(lockedScope.sourceConnectionId) !== lockedScope.sourceConnEpoch ||
    connStore.getConnectionEpoch(lockedScope.targetConnectionId) !== lockedScope.targetConnEpoch
  ) {
    return
  }
  const targetDbName = result.value.targetDatabase || lockedScope.targetDatabase
  const targetSchemaName = result.value.targetSchema || lockedScope.targetSchema
  const label = [targetDbName, targetSchemaName].filter(Boolean).join('.')
  await wsStore.openQueryTab(
    lockedScope.targetConnectionId,
    targetDbName,
    targetSchemaName,
    result.value.syncSql,
    label ? `同步 DDL · ${label}` : '同步 DDL',
    { explicitSchema: Boolean(targetSchemaName) },
  )
}

onMounted(() => {
  if (sourceConnId.value) {
    void ensureSideMeta('source', sourceConnId.value, sourceDb.value, sourceSchema.value)
  } else if (connStore.connections.length > 0) {
    const firstActive = connStore.connections.find((c) => Boolean(connStore.getActive(c.id)))
    const fallback = firstActive ?? connStore.connections[0]
    if (fallback) {
      sourceConnId.value = fallback.id
      void ensureSideMeta('source', fallback.id)
    }
  }
  if (targetConnId.value) {
    void ensureSideMeta('target', targetConnId.value, targetDb.value, targetSchema.value)
  }
})
</script>

<template>
  <div data-testid="schema-diff-view" class="flex flex-col flex-1 min-h-0 overflow-hidden bg-canvas">
    <!-- Top Header & Source/Target Selectors -->
    <div class="px-4 py-3 border-b border-border bg-surface space-y-2.5 shrink-0">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div class="flex items-center gap-2 min-w-0">
          <GitCompareArrows class="w-4 h-4 text-accent shrink-0" />
          <span class="font-semibold text-sm text-ink">五引擎结构对比 (Schema Diff)</span>
          <span
            data-testid="schemadiff-readonly-badge"
            class="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] font-medium bg-subtle text-ink-secondary"
            title="对比过程 100% 只读，仅读取目录元数据并生成预览同步脚本，绝不自动修改源库或目标库"
          >
            <Shield class="w-3 h-3 text-success" />
            只读对比 · 预览同步 DDL
          </span>
        </div>

        <div class="flex items-center gap-2 shrink-0">
          <button
            type="button"
            data-testid="schemadiff-swap-btn"
            class="btn btn-sm"
            :disabled="comparing || loadingSourceMeta || loadingTargetMeta || (!sourceConnId && !targetConnId)"
            title="互换源端与目标端"
            @click="swapSides"
          >
            <ArrowLeftRight class="w-3.5 h-3.5" />
            互换
          </button>
          <button
            type="button"
            data-testid="schemadiff-run-btn"
            class="btn btn-primary btn-sm"
            :disabled="!canCompare"
            @click="runCompare"
          >
            <Loader2 v-if="comparing" class="w-3.5 h-3.5 animate-spin" />
            <Play v-else class="w-3.5 h-3.5 fill-current" />
            {{ comparing ? '正在对比...' : '开始对比' }}
          </button>
        </div>
      </div>

      <!-- Source & Target Selector Cards -->
      <div class="grid grid-cols-1 lg:grid-cols-2 gap-2.5">
        <!-- Source Selector -->
        <div class="rounded-lg border border-border bg-canvas px-3 py-2 flex flex-wrap items-center gap-2">
          <div class="flex items-center gap-1.5 text-xs font-semibold text-success shrink-0">
            <span
              class="w-2 h-2 rounded-full shrink-0"
              :style="{ background: envColorHex(sourceConn?.envColor) }"
            />
            <span>源端 (基准)</span>
          </div>

          <select
            data-testid="schemadiff-source-conn"
            aria-label="源端连接"
            :value="sourceConnId"
            class="input-field select-xs flex-1 min-w-[130px]"
            :disabled="comparing"
            @change="onSourceConnChange(($event.target as HTMLSelectElement).value)"
          >
            <option value="">选择源连接...</option>
            <option v-for="c in connStore.connections" :key="c.id" :value="c.id">
              {{ c.name }} ({{ engineLabel(c.driver) }})
            </option>
          </select>

          <template v-if="sourceConnId">
            <div v-if="sourceHasDatabases" class="flex items-center gap-1">
              <Database class="w-3.5 h-3.5 text-ink-muted shrink-0" />
              <select
                data-testid="schemadiff-source-db"
                aria-label="源端数据库"
                :value="sourceDb"
                class="input-field select-xs max-w-[150px]"
                :disabled="comparing || loadingSourceMeta"
                @change="onSourceDbChange(($event.target as HTMLSelectElement).value)"
              >
                <option value="">选择数据库...</option>
                <option v-for="db in sourceDatabases" :key="db.name" :value="db.name">
                  {{ db.name }}
                </option>
              </select>
            </div>
            <span
              v-else
              class="px-2 py-0.5 rounded bg-subtle text-[11px] font-mono-tabular text-ink-secondary"
            >
              {{ sourceDb || 'main' }}
            </span>

            <div v-if="sourceHasSchemas" class="flex items-center gap-1">
              <Layers class="w-3.5 h-3.5 text-ink-muted shrink-0" />
              <select
                data-testid="schemadiff-source-schema"
                aria-label="源端 Schema"
                :value="sourceSchema"
                class="input-field select-xs max-w-[140px]"
                :disabled="comparing || loadingSourceMeta"
                @change="onSourceSchemaChange(($event.target as HTMLSelectElement).value)"
              >
                <option value="">选择 Schema...</option>
                <option v-for="sch in sourceSchemas" :key="sch" :value="sch">
                  {{ sch }}
                </option>
              </select>
            </div>

            <Loader2 v-if="loadingSourceMeta" class="w-3.5 h-3.5 animate-spin text-accent shrink-0" />
          </template>
        </div>

        <!-- Target Selector -->
        <div class="rounded-lg border border-border bg-canvas px-3 py-2 flex flex-wrap items-center gap-2">
          <div class="flex items-center gap-1.5 text-xs font-semibold text-accent-text shrink-0">
            <span
              class="w-2 h-2 rounded-full shrink-0"
              :style="{ background: envColorHex(targetConn?.envColor) }"
            />
            <span>目标端 (待对齐)</span>
          </div>

          <select
            data-testid="schemadiff-target-conn"
            aria-label="目标端连接"
            :value="targetConnId"
            class="input-field select-xs flex-1 min-w-[130px]"
            :disabled="comparing"
            @change="onTargetConnChange(($event.target as HTMLSelectElement).value)"
          >
            <option value="">选择目标连接...</option>
            <option v-for="c in connStore.connections" :key="c.id" :value="c.id">
              {{ c.name }} ({{ engineLabel(c.driver) }})
            </option>
          </select>

          <template v-if="targetConnId">
            <div v-if="targetHasDatabases" class="flex items-center gap-1">
              <Database class="w-3.5 h-3.5 text-ink-muted shrink-0" />
              <select
                data-testid="schemadiff-target-db"
                aria-label="目标端数据库"
                :value="targetDb"
                class="input-field select-xs max-w-[150px]"
                :disabled="comparing || loadingTargetMeta"
                @change="onTargetDbChange(($event.target as HTMLSelectElement).value)"
              >
                <option value="">选择数据库...</option>
                <option v-for="db in targetDatabases" :key="db.name" :value="db.name">
                  {{ db.name }}
                </option>
              </select>
            </div>
            <span
              v-else
              class="px-2 py-0.5 rounded bg-subtle text-[11px] font-mono-tabular text-ink-secondary"
            >
              {{ targetDb || 'main' }}
            </span>

            <div v-if="targetHasSchemas" class="flex items-center gap-1">
              <Layers class="w-3.5 h-3.5 text-ink-muted shrink-0" />
              <select
                data-testid="schemadiff-target-schema"
                aria-label="目标端 Schema"
                :value="targetSchema"
                class="input-field select-xs max-w-[140px]"
                :disabled="comparing || loadingTargetMeta"
                @change="onTargetSchemaChange(($event.target as HTMLSelectElement).value)"
              >
                <option value="">选择 Schema...</option>
                <option v-for="sch in targetSchemas" :key="sch" :value="sch">
                  {{ sch }}
                </option>
              </select>
            </div>

            <Loader2 v-if="loadingTargetMeta" class="w-3.5 h-3.5 animate-spin text-accent shrink-0" />
          </template>
        </div>
      </div>
    </div>

    <!-- Error Banner -->
    <div
      v-if="compareError"
      data-testid="schemadiff-error-banner"
      class="mx-4 mt-3 px-3 py-2 rounded-lg border border-danger bg-danger-soft text-danger text-xs flex items-start gap-2 shrink-0"
    >
      <AlertTriangle class="w-4 h-4 shrink-0 mt-0.5" />
      <div class="min-w-0 flex-1">
        <div class="font-semibold">结构对比失败 ({{ compareError.code }})</div>
        <div class="mt-0.5">{{ compareError.message }}</div>
        <div v-if="compareError.detail" class="mt-0.5 font-mono-tabular opacity-85">{{ compareError.detail }}</div>
      </div>
    </div>

    <!-- Empty / Initial State -->
    <div
      v-if="!result && !comparing"
      data-testid="schemadiff-empty-state"
      class="flex-1 flex flex-col items-center justify-center p-8 text-center gap-2 text-xs text-ink-muted"
    >
      <GitCompareArrows class="w-8 h-8 text-accent opacity-70" />
      <div class="text-sm font-medium text-ink">选择源端与目标端后点击「开始对比」</div>
      <div class="max-w-md leading-relaxed">
        支持 MySQL、MariaDB、PostgreSQL、SQLite 与 Oracle 五引擎只读表结构对比 (列、索引、外键、检查约束与表选项)；同方言目标自动生成预览同步 DDL，跨引擎对比清晰展示差异明细。
      </div>
    </div>

    <!-- Loading Overlay State (first run) -->
    <div
      v-else-if="!result && comparing"
      class="flex-1 flex items-center justify-center gap-2 text-xs text-ink-muted"
    >
      <Loader2 class="w-4 h-4 animate-spin text-accent" />
      <span>正在读取源端与目标端表结构元数据...</span>
    </div>

    <!-- Comparison Result Workspace -->
    <template v-else-if="result">
      <!-- Notices & Engine Compatibility Banners -->
      <div
        v-if="isResultStale || isCrossEngine || isTargetOracle || (result.warnings && result.warnings.length > 0)"
        class="px-4 pt-2.5 space-y-1.5 shrink-0"
      >
        <div
          v-if="isResultStale"
          data-testid="schemadiff-stale-banner"
          class="px-3 py-2 rounded-lg border border-warning bg-warning-soft text-warning text-xs flex items-center gap-2"
        >
          <AlertTriangle class="w-4 h-4 shrink-0" />
          <span>
            源端或目标端选择/连接配置已变更，当前对比结果与同步 DDL 基于旧目标生成，已禁用「在查询标签打开」，请重新点击「开始对比」后再操作。
          </span>
        </div>
        <div
          v-if="isCrossEngine"
          data-testid="schemadiff-cross-engine-banner"
          class="px-3 py-2 rounded-lg border border-warning bg-warning-soft text-warning text-xs flex items-center gap-2"
        >
          <AlertTriangle class="w-4 h-4 shrink-0" />
          <span>
            跨引擎对比 ({{ engineLabel(result.sourceEngine) }} -> {{ engineLabel(result.targetEngine) }})：已展示完整结构差异，同步 DDL 脚本仅在同方言目标之间自动生成。
          </span>
        </div>

        <div
          v-if="isTargetOracle"
          data-testid="schemadiff-oracle-readonly-notice"
          class="px-3 py-2 rounded-lg border border-border-strong bg-subtle text-ink-secondary text-xs flex items-center gap-2"
        >
          <Shield class="w-4 h-4 text-accent shrink-0" />
          <span>
            目标端为 Oracle：因自由 SQL 编辑器保持受限只读模式，同步 DDL 预览仅供只读审阅与复制，不支持直接打开至查询标签执行。
          </span>
        </div>

        <div
          v-for="(w, idx) in result.warnings ?? []"
          :key="idx"
          class="px-3 py-1.5 rounded-lg border border-warning/40 bg-warning-soft/60 text-warning text-xs flex items-center gap-2"
        >
          <AlertTriangle class="w-3.5 h-3.5 shrink-0" />
          <span>{{ w }}</span>
        </div>
      </div>

      <!-- Summary Stat Cards & Filter Bar -->
      <div class="px-4 py-2.5 border-b border-border bg-surface/60 space-y-2 shrink-0">
        <div class="grid grid-cols-2 sm:grid-cols-3 lg:grid-cols-6 gap-2">
          <button
            type="button"
            data-testid="schemadiff-stat-all"
            class="rounded-lg border px-2.5 py-1.5 text-left cursor-pointer transition-colors"
            :class="
              statusFilter === 'all'
                ? 'border-accent bg-accent-soft text-accent-text'
                : 'border-border bg-canvas text-ink hover:bg-subtle'
            "
            @click="toggleStatusFilter('all')"
          >
            <div class="text-[11px] opacity-80">全部表</div>
            <div class="text-base font-semibold font-mono-tabular">{{ result.summary.totalTables }}</div>
          </button>

          <button
            type="button"
            data-testid="schemadiff-stat-only_in_source"
            class="rounded-lg border px-2.5 py-1.5 text-left cursor-pointer transition-colors"
            :class="
              statusFilter === SCHEMA_DIFF_STATUS.OnlyInSource
                ? 'border-success bg-success-soft text-success'
                : 'border-border bg-canvas text-ink hover:bg-subtle'
            "
            @click="toggleStatusFilter(SCHEMA_DIFF_STATUS.OnlyInSource)"
          >
            <div class="text-[11px] opacity-80">仅源库</div>
            <div class="text-base font-semibold font-mono-tabular text-success">{{ result.summary.onlyInSource }}</div>
          </button>

          <button
            type="button"
            data-testid="schemadiff-stat-only_in_target"
            class="rounded-lg border px-2.5 py-1.5 text-left cursor-pointer transition-colors"
            :class="
              statusFilter === SCHEMA_DIFF_STATUS.OnlyInTarget
                ? 'border-warning bg-warning-soft text-warning'
                : 'border-border bg-canvas text-ink hover:bg-subtle'
            "
            @click="toggleStatusFilter(SCHEMA_DIFF_STATUS.OnlyInTarget)"
          >
            <div class="text-[11px] opacity-80">仅目标库</div>
            <div class="text-base font-semibold font-mono-tabular text-warning">{{ result.summary.onlyInTarget }}</div>
          </button>

          <button
            type="button"
            data-testid="schemadiff-stat-modified"
            class="rounded-lg border px-2.5 py-1.5 text-left cursor-pointer transition-colors"
            :class="
              statusFilter === SCHEMA_DIFF_STATUS.Modified
                ? 'border-accent bg-accent-soft text-accent-text'
                : 'border-border bg-canvas text-ink hover:bg-subtle'
            "
            @click="toggleStatusFilter(SCHEMA_DIFF_STATUS.Modified)"
          >
            <div class="text-[11px] opacity-80">有差异</div>
            <div class="text-base font-semibold font-mono-tabular text-accent-text">{{ result.summary.modified }}</div>
          </button>

          <button
            type="button"
            data-testid="schemadiff-stat-identical"
            class="rounded-lg border px-2.5 py-1.5 text-left cursor-pointer transition-colors"
            :class="
              statusFilter === SCHEMA_DIFF_STATUS.Identical
                ? 'border-border-strong bg-subtle text-ink'
                : 'border-border bg-canvas text-ink hover:bg-subtle'
            "
            @click="toggleStatusFilter(SCHEMA_DIFF_STATUS.Identical)"
          >
            <div class="text-[11px] opacity-80">一致</div>
            <div class="text-base font-semibold font-mono-tabular text-ink-secondary">{{ result.summary.identical }}</div>
          </button>

          <button
            type="button"
            data-testid="schemadiff-stat-unsupported"
            class="rounded-lg border px-2.5 py-1.5 text-left cursor-pointer transition-colors"
            :class="
              statusFilter === SCHEMA_DIFF_STATUS.Unsupported
                ? 'border-danger bg-danger-soft text-danger'
                : 'border-border bg-canvas text-ink hover:bg-subtle'
            "
            @click="toggleStatusFilter(SCHEMA_DIFF_STATUS.Unsupported)"
          >
            <div class="text-[11px] opacity-80">不支持</div>
            <div class="text-base font-semibold font-mono-tabular text-danger">{{ result.summary.unsupported }}</div>
          </button>
        </div>

        <!-- Filter Chips & Table Search -->
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="flex flex-wrap items-center gap-1">
            <button
              v-for="chip in [
                { key: 'all', label: '全部' },
                { key: SCHEMA_DIFF_STATUS.OnlyInSource, label: '仅源库' },
                { key: SCHEMA_DIFF_STATUS.OnlyInTarget, label: '仅目标库' },
                { key: SCHEMA_DIFF_STATUS.Modified, label: '有差异' },
                { key: SCHEMA_DIFF_STATUS.Identical, label: '一致' },
                { key: SCHEMA_DIFF_STATUS.Unsupported, label: '不支持' },
              ]"
              :key="chip.key"
              type="button"
              :data-testid="`schemadiff-filter-${chip.key}`"
              class="btn btn-xs"
              :class="statusFilter === chip.key ? 'btn-active' : 'btn-ghost'"
              @click="statusFilter = chip.key as 'all' | SchemaDiffStatus"
            >
              {{ chip.label }}
            </button>
          </div>

          <div class="flex items-center gap-2">
            <span class="text-[11px] font-mono-tabular text-ink-muted">
              {{ result.sourceLabel }} -> {{ result.targetLabel }} · {{ formatDuration(result.durationMs) }}
            </span>
            <div class="relative w-52">
              <Search class="w-3.5 h-3.5 absolute left-2 top-1/2 -translate-y-1/2 text-ink-faint pointer-events-none" />
              <input
                v-model="tableSearch"
                data-testid="schemadiff-table-search"
                type="text"
                class="input-field input-field-sm h-7 w-full pl-7 pr-6 text-xs"
                placeholder="筛选表名..."
              />
              <button
                v-if="tableSearch"
                type="button"
                aria-label="清除表名筛选"
                title="清除表名筛选"
                class="absolute right-1 top-1/2 -translate-y-1/2 border-0 bg-transparent text-ink-muted cursor-pointer"
                @click="tableSearch = ''"
              >
                <X class="w-3 h-3" />
              </button>
            </div>
          </div>
        </div>
      </div>

      <!-- Main Split: Left Table List + Right Diff Details & Sync DDL Panel -->
      <div class="flex-1 min-h-0 flex overflow-hidden">
        <!-- Left Table List -->
        <div
          data-testid="schemadiff-table-list"
          class="w-72 shrink-0 border-r border-border bg-surface/40 overflow-y-auto p-2 space-y-1"
        >
          <div v-if="filteredTables.length === 0" class="py-10 text-center text-xs text-ink-muted">
            当前筛选条件下无匹配表
          </div>

          <button
            v-for="item in filteredTables"
            :key="item.tableName"
            type="button"
            :data-testid="`schemadiff-table-item-${item.tableName}`"
            class="w-full text-left px-2.5 py-2 rounded-lg border transition-colors cursor-pointer space-y-1"
            :class="
              selectedTable?.tableName === item.tableName
                ? 'border-accent bg-accent-soft/70 text-ink'
                : 'border-transparent bg-transparent text-ink hover:bg-subtle'
            "
            @click="selectedTableName = item.tableName"
          >
            <div class="flex items-center justify-between gap-1.5">
              <div class="flex items-center gap-1.5 min-w-0">
                <Table2 class="w-3.5 h-3.5 shrink-0 text-ink-muted" />
                <span class="text-xs font-medium font-mono-tabular truncate">{{ item.tableName }}</span>
              </div>
              <span
                class="px-1.5 py-0.5 rounded text-[10px] font-medium shrink-0"
                :class="statusMeta(item.status).badgeClass"
              >
                {{ statusMeta(item.status).label }}
              </span>
            </div>

            <div
              v-if="tableDiffSummaryChips(item).length > 0 || item.requiresRebuild"
              class="flex flex-wrap items-center gap-1 text-[10px] text-ink-muted"
            >
              <span
                v-for="chip in tableDiffSummaryChips(item)"
                :key="chip"
                class="px-1.5 py-0.2 rounded bg-subtle"
              >
                {{ chip }}
              </span>
              <span
                v-if="item.requiresRebuild"
                class="px-1.5 py-0.2 rounded bg-warning-soft text-warning font-medium"
              >
                需重建
              </span>
            </div>
          </button>
        </div>

        <!-- Right Pane: Top Detailed Diff + Bottom Sync DDL Preview -->
        <div class="flex-1 min-w-0 flex flex-col overflow-hidden">
          <!-- Selected Table Detail Diff -->
          <div data-testid="schemadiff-detail-pane" class="flex-1 min-h-0 overflow-y-auto p-4 space-y-4">
            <div v-if="!selectedTable" class="py-12 text-center text-xs text-ink-muted">
              从左侧选择一张表查看详细结构差异
            </div>

            <template v-else>
              <!-- Table Detail Header -->
              <div class="flex flex-wrap items-center justify-between gap-2 pb-2 border-b border-border">
                <div class="flex items-center gap-2 min-w-0">
                  <Table2 class="w-4 h-4 text-accent shrink-0" />
                  <span class="text-sm font-semibold font-mono-tabular text-ink">{{ selectedTable.tableName }}</span>
                  <span
                    class="px-2 py-0.5 rounded-full text-[11px] font-medium"
                    :class="statusMeta(selectedTable.status).badgeClass"
                  >
                    {{ statusMeta(selectedTable.status).label }}
                  </span>
                  <span
                    v-if="selectedTable.requiresRebuild"
                    class="px-2 py-0.5 rounded-full text-[11px] font-medium bg-warning-soft text-warning"
                  >
                    SQLite 需 12 步安全表重建
                  </span>
                </div>

                <button
                  v-if="selectedTable.syncSql"
                  type="button"
                  data-testid="schemadiff-copy-table-sql"
                  class="btn btn-xs"
                  @click="copyTableSyncSql(selectedTable.syncSql || '')"
                >
                  <Check v-if="copiedTableSql" class="w-3 h-3 text-success" />
                  <Copy v-else class="w-3 h-3" />
                  复制本表 SQL
                </button>
              </div>

              <!-- Identical / Only-in-Source / Only-in-Target Summary -->
              <div
                v-if="selectedTable.status === SCHEMA_DIFF_STATUS.Identical"
                class="rounded-lg border border-border bg-surface p-4 flex items-center gap-2 text-xs text-ink-secondary"
              >
                <CheckCircle2 class="w-4 h-4 text-success shrink-0" />
                <span>源端与目标端结构完全一致，无需生成同步 DDL。</span>
              </div>

              <div
                v-else-if="selectedTable.status === SCHEMA_DIFF_STATUS.OnlyInSource"
                class="rounded-lg border border-success/40 bg-success-soft/50 p-3 text-xs text-ink"
              >
                <template v-if="result.sameEngine && hasExecutableSyncSql(selectedTable)">
                  该表仅存在于源端，目标端缺失。同方言同步 DDL 中已按外键拓扑序生成对应 <code class="font-mono-tabular">CREATE TABLE</code> 语句。
                </template>
                <template v-else>
                  该表仅存在于源端，目标端缺失。当前对比未自动生成同步 <code class="font-mono-tabular">CREATE TABLE</code> 语句。
                </template>
              </div>

              <div
                v-else-if="selectedTable.status === SCHEMA_DIFF_STATUS.OnlyInTarget"
                class="rounded-lg border border-warning/40 bg-warning-soft/50 p-3 text-xs text-ink"
              >
                <template v-if="result.sameEngine && selectedTable.syncSql">
                  该表仅存在于目标端，源端不存在。为防止误删数据，同步 DDL 仅输出注释态 <code class="font-mono-tabular">-- DROP TABLE ...;</code> 提示，绝不自动删表。
                </template>
                <template v-else>
                  该表仅存在于目标端，源端不存在。当前对比未生成同步删除语句，绝不自动删表。
                </template>
              </div>

              <!-- Unsupported Reasons -->
              <div
                v-if="selectedTable.unsupportedReasons && selectedTable.unsupportedReasons.length > 0"
                data-testid="schemadiff-unsupported-reasons"
                class="rounded-lg border border-danger/40 bg-danger-soft/60 p-3 space-y-1 text-xs text-danger"
              >
                <div class="font-semibold flex items-center gap-1.5">
                  <AlertTriangle class="w-3.5 h-3.5" />
                  不支持自动对比或同步的原因
                </div>
                <ul class="m-0 pl-4 space-y-0.5">
                  <li v-for="(reason, idx) in selectedTable.unsupportedReasons" :key="idx">{{ reason }}</li>
                </ul>
              </div>

              <!-- Per-table Sync Warnings -->
              <div
                v-if="selectedTable.syncWarnings && selectedTable.syncWarnings.length > 0"
                class="rounded-lg border border-warning/40 bg-warning-soft/60 p-3 space-y-1 text-xs text-warning"
              >
                <div class="font-semibold flex items-center gap-1.5">
                  <AlertTriangle class="w-3.5 h-3.5" />
                  同步注意事项
                </div>
                <ul class="m-0 pl-4 space-y-0.5">
                  <li v-for="(w, idx) in selectedTable.syncWarnings" :key="idx">{{ w }}</li>
                </ul>
              </div>

              <!-- 1. Column Diffs -->
              <section
                v-if="selectedTable.columnDiffs && selectedTable.columnDiffs.length > 0"
                data-testid="schemadiff-section-columns"
                class="space-y-2"
              >
                <div class="flex items-center gap-1.5 text-xs font-semibold text-ink">
                  <Table2 class="w-3.5 h-3.5 text-accent" />
                  <span>列差异 ({{ selectedTable.columnDiffs.length }})</span>
                </div>
                <div class="rounded-lg border border-border overflow-hidden">
                  <table class="w-full border-collapse text-xs">
                    <thead>
                      <tr class="bg-subtle/70 text-ink-muted text-left border-b border-border">
                        <th class="px-2.5 py-1.5 font-medium w-16">变更</th>
                        <th class="px-2.5 py-1.5 font-medium w-36">列名</th>
                        <th class="px-2.5 py-1.5 font-medium">源端定义</th>
                        <th class="px-2.5 py-1.5 font-medium">目标端定义</th>
                      </tr>
                    </thead>
                    <tbody>
                      <tr
                        v-for="col in selectedTable.columnDiffs"
                        :key="col.name"
                        class="border-b border-border last:border-b-0 align-top"
                      >
                        <td class="px-2.5 py-2">
                          <span
                            class="px-1.5 py-0.5 rounded text-[10px] font-medium"
                            :class="changeKindMeta(col.kind).badgeClass"
                          >
                            {{ changeKindMeta(col.kind).label }}
                          </span>
                        </td>
                        <td class="px-2.5 py-2 font-mono-tabular font-medium text-ink">{{ col.name }}</td>
                        <td class="px-2.5 py-2 font-mono-tabular text-[11px] text-ink-secondary">
                          {{ formatColumnSummary(col.source) }}
                        </td>
                        <td class="px-2.5 py-2 font-mono-tabular text-[11px] text-ink-secondary space-y-1">
                          <div>{{ formatColumnSummary(col.target) }}</div>
                          <div v-if="col.changes && col.changes.length > 0" class="flex flex-wrap gap-1 pt-0.5">
                            <span
                              v-for="(ch, cIdx) in col.changes"
                              :key="cIdx"
                              class="px-1.5 py-0.5 rounded bg-warning-soft text-warning text-[10px]"
                            >
                              {{ ch.field }}: {{ ch.targetValue || '(空)' }} -> {{ ch.sourceValue || '(空)' }}
                            </span>
                          </div>
                        </td>
                      </tr>
                    </tbody>
                  </table>
                </div>
              </section>

              <!-- 2. Index Diffs -->
              <section
                v-if="selectedTable.indexDiffs && selectedTable.indexDiffs.length > 0"
                data-testid="schemadiff-section-indexes"
                class="space-y-2"
              >
                <div class="flex items-center gap-1.5 text-xs font-semibold text-ink">
                  <KeyRound class="w-3.5 h-3.5 text-accent" />
                  <span>索引差异 ({{ selectedTable.indexDiffs.length }})</span>
                </div>
                <div class="rounded-lg border border-border overflow-hidden">
                  <table class="w-full border-collapse text-xs">
                    <thead>
                      <tr class="bg-subtle/70 text-ink-muted text-left border-b border-border">
                        <th class="px-2.5 py-1.5 font-medium w-16">变更</th>
                        <th class="px-2.5 py-1.5 font-medium w-40">索引名</th>
                        <th class="px-2.5 py-1.5 font-medium">源端定义</th>
                        <th class="px-2.5 py-1.5 font-medium">目标端定义</th>
                      </tr>
                    </thead>
                    <tbody>
                      <tr
                        v-for="idx in selectedTable.indexDiffs"
                        :key="idx.name"
                        class="border-b border-border last:border-b-0 align-top"
                      >
                        <td class="px-2.5 py-2">
                          <span
                            class="px-1.5 py-0.5 rounded text-[10px] font-medium"
                            :class="changeKindMeta(idx.kind).badgeClass"
                          >
                            {{ changeKindMeta(idx.kind).label }}
                          </span>
                        </td>
                        <td class="px-2.5 py-2 font-mono-tabular font-medium text-ink">{{ idx.name }}</td>
                        <td class="px-2.5 py-2 font-mono-tabular text-[11px] text-ink-secondary">
                          {{ formatIndexSummary(idx.source) }}
                        </td>
                        <td class="px-2.5 py-2 font-mono-tabular text-[11px] text-ink-secondary space-y-1">
                          <div>{{ formatIndexSummary(idx.target) }}</div>
                          <div v-if="idx.changes && idx.changes.length > 0" class="flex flex-wrap gap-1 pt-0.5">
                            <span
                              v-for="(ch, cIdx) in idx.changes"
                              :key="cIdx"
                              class="px-1.5 py-0.5 rounded bg-warning-soft text-warning text-[10px]"
                            >
                              {{ ch.field }}: {{ ch.targetValue || '(空)' }} -> {{ ch.sourceValue || '(空)' }}
                            </span>
                          </div>
                        </td>
                      </tr>
                    </tbody>
                  </table>
                </div>
              </section>

              <!-- 3. Foreign Key Diffs -->
              <section
                v-if="selectedTable.fkDiffs && selectedTable.fkDiffs.length > 0"
                data-testid="schemadiff-section-fks"
                class="space-y-2"
              >
                <div class="flex items-center gap-1.5 text-xs font-semibold text-ink">
                  <Link2 class="w-3.5 h-3.5 text-accent" />
                  <span>外键差异 ({{ selectedTable.fkDiffs.length }})</span>
                </div>
                <div class="rounded-lg border border-border overflow-hidden">
                  <table class="w-full border-collapse text-xs">
                    <thead>
                      <tr class="bg-subtle/70 text-ink-muted text-left border-b border-border">
                        <th class="px-2.5 py-1.5 font-medium w-16">变更</th>
                        <th class="px-2.5 py-1.5 font-medium w-40">外键名</th>
                        <th class="px-2.5 py-1.5 font-medium">源端定义</th>
                        <th class="px-2.5 py-1.5 font-medium">目标端定义</th>
                      </tr>
                    </thead>
                    <tbody>
                      <tr
                        v-for="fk in selectedTable.fkDiffs"
                        :key="fk.name"
                        class="border-b border-border last:border-b-0 align-top"
                      >
                        <td class="px-2.5 py-2">
                          <span
                            class="px-1.5 py-0.5 rounded text-[10px] font-medium"
                            :class="changeKindMeta(fk.kind).badgeClass"
                          >
                            {{ changeKindMeta(fk.kind).label }}
                          </span>
                        </td>
                        <td class="px-2.5 py-2 font-mono-tabular font-medium text-ink">{{ fk.name }}</td>
                        <td class="px-2.5 py-2 font-mono-tabular text-[11px] text-ink-secondary">
                          {{ formatFkSummary(fk.source) }}
                        </td>
                        <td class="px-2.5 py-2 font-mono-tabular text-[11px] text-ink-secondary space-y-1">
                          <div>{{ formatFkSummary(fk.target) }}</div>
                          <div v-if="fk.changes && fk.changes.length > 0" class="flex flex-wrap gap-1 pt-0.5">
                            <span
                              v-for="(ch, cIdx) in fk.changes"
                              :key="cIdx"
                              class="px-1.5 py-0.5 rounded bg-warning-soft text-warning text-[10px]"
                            >
                              {{ ch.field }}: {{ ch.targetValue || '(空)' }} -> {{ ch.sourceValue || '(空)' }}
                            </span>
                          </div>
                        </td>
                      </tr>
                    </tbody>
                  </table>
                </div>
              </section>

              <!-- 4. Check Constraint Diffs -->
              <section
                v-if="selectedTable.checkDiffs && selectedTable.checkDiffs.length > 0"
                data-testid="schemadiff-section-checks"
                class="space-y-2"
              >
                <div class="flex items-center gap-1.5 text-xs font-semibold text-ink">
                  <ListChecks class="w-3.5 h-3.5 text-accent" />
                  <span>检查约束差异 ({{ selectedTable.checkDiffs.length }})</span>
                </div>
                <div class="rounded-lg border border-border overflow-hidden">
                  <table class="w-full border-collapse text-xs">
                    <thead>
                      <tr class="bg-subtle/70 text-ink-muted text-left border-b border-border">
                        <th class="px-2.5 py-1.5 font-medium w-16">变更</th>
                        <th class="px-2.5 py-1.5 font-medium w-40">约束名</th>
                        <th class="px-2.5 py-1.5 font-medium">源端表达式</th>
                        <th class="px-2.5 py-1.5 font-medium">目标端表达式</th>
                      </tr>
                    </thead>
                    <tbody>
                      <tr
                        v-for="chk in selectedTable.checkDiffs"
                        :key="chk.name"
                        class="border-b border-border last:border-b-0 align-top"
                      >
                        <td class="px-2.5 py-2">
                          <span
                            class="px-1.5 py-0.5 rounded text-[10px] font-medium"
                            :class="changeKindMeta(chk.kind).badgeClass"
                          >
                            {{ changeKindMeta(chk.kind).label }}
                          </span>
                        </td>
                        <td class="px-2.5 py-2 font-mono-tabular font-medium text-ink">{{ chk.name }}</td>
                        <td class="px-2.5 py-2 font-mono-tabular text-[11px] text-ink-secondary">
                          {{ chk.source?.expression || '—' }}
                        </td>
                        <td class="px-2.5 py-2 font-mono-tabular text-[11px] text-ink-secondary">
                          {{ chk.target?.expression || '—' }}
                        </td>
                      </tr>
                    </tbody>
                  </table>
                </div>
              </section>

              <!-- 5. Table Option Diffs -->
              <section
                v-if="selectedTable.optionDiffs && selectedTable.optionDiffs.length > 0"
                data-testid="schemadiff-section-options"
                class="space-y-2"
              >
                <div class="flex items-center gap-1.5 text-xs font-semibold text-ink">
                  <Settings2 class="w-3.5 h-3.5 text-accent" />
                  <span>表选项差异 ({{ selectedTable.optionDiffs.length }})</span>
                </div>
                <div class="rounded-lg border border-border overflow-hidden">
                  <table class="w-full border-collapse text-xs">
                    <thead>
                      <tr class="bg-subtle/70 text-ink-muted text-left border-b border-border">
                        <th class="px-2.5 py-1.5 font-medium w-40">选项</th>
                        <th class="px-2.5 py-1.5 font-medium">源端值</th>
                        <th class="px-2.5 py-1.5 font-medium">目标端值</th>
                      </tr>
                    </thead>
                    <tbody>
                      <tr
                        v-for="opt in selectedTable.optionDiffs"
                        :key="opt.option"
                        class="border-b border-border last:border-b-0"
                      >
                        <td class="px-2.5 py-2 font-mono-tabular font-medium text-ink">{{ opt.option }}</td>
                        <td class="px-2.5 py-2 font-mono-tabular text-[11px] text-ink-secondary">
                          {{ opt.sourceValue || '(空)' }}
                        </td>
                        <td class="px-2.5 py-2 font-mono-tabular text-[11px] text-ink-secondary">
                          {{ opt.targetValue || '(空)' }}
                        </td>
                      </tr>
                    </tbody>
                  </table>
                </div>
              </section>

              <!-- Per-table Sync SQL Snippet -->
              <section v-if="selectedTable.syncSql" class="space-y-1.5">
                <div class="flex items-center gap-1.5 text-xs font-semibold text-ink">
                  <Code2 class="w-3.5 h-3.5 text-accent" />
                  <span>本表同步 SQL 片段</span>
                </div>
                <pre
                  class="m-0 p-3 rounded-lg border border-border bg-surface font-mono-tabular text-[11px] text-ink whitespace-pre-wrap break-all overflow-x-auto"
                >{{ selectedTable.syncSql }}</pre>
              </section>
            </template>
          </div>

          <!-- Collapsible Full Sync DDL Preview Panel -->
          <div
            data-testid="schemadiff-sync-sql-panel"
            class="border-t border-border-strong bg-surface shrink-0 flex flex-col"
          >
            <div class="px-3 py-1.5 border-b border-border flex flex-wrap items-center justify-between gap-2">
              <button
                type="button"
                class="flex items-center gap-1.5 text-xs font-semibold text-ink border-0 bg-transparent cursor-pointer p-0"
                @click="syncPanelExpanded = !syncPanelExpanded"
              >
                <ChevronDown v-if="syncPanelExpanded" class="w-3.5 h-3.5 text-ink-muted" />
                <ChevronRight v-else class="w-3.5 h-3.5 text-ink-muted" />
                <Code2 class="w-3.5 h-3.5 text-accent" />
                <span>同步 DDL 预览</span>
                <span class="text-[11px] font-normal text-ink-muted">
                  (仅供预览，目标端独有表仅生成注释提示，绝不自动删表)
                </span>
              </button>

              <div class="flex items-center gap-1.5">
                <button
                  type="button"
                  data-testid="schemadiff-copy-sync-sql"
                  class="btn btn-xs"
                  :disabled="!hasSyncSql"
                  :title="hasSyncSql ? '复制完整同步 DDL 脚本' : '当前无同步 DDL 可复制'"
                  @click="copyFullSyncSql"
                >
                  <Check v-if="copiedFullSql" class="w-3 h-3 text-success" />
                  <Copy v-else class="w-3 h-3" />
                  复制同步 SQL
                </button>
                <button
                  type="button"
                  data-testid="schemadiff-open-in-query"
                  class="btn btn-xs"
                  :disabled="!canOpenSyncInQuery"
                  :title="openSyncInQueryTitle"
                  @click="openSyncSqlInQueryTab"
                >
                  <ExternalLink class="w-3 h-3" />
                  在查询标签打开
                </button>
              </div>
            </div>

            <div v-if="syncPanelExpanded" class="max-h-52 overflow-auto p-3 bg-canvas">
              <div
                v-if="isCrossEngine"
                data-testid="schemadiff-sync-sql-cross-engine-msg"
                class="text-xs text-warning flex items-center gap-2"
              >
                <AlertTriangle class="w-3.5 h-3.5 shrink-0" />
                <span>跨引擎结构对比不自动生成同步 DDL，同步脚本仅支持同方言目标。</span>
              </div>
              <pre
                v-else-if="hasSyncSql"
                data-testid="schemadiff-sync-sql-code"
                class="m-0 font-mono-tabular text-[11px] text-ink whitespace-pre-wrap break-all"
              >{{ result.syncSql }}</pre>
              <div v-else class="text-xs text-ink-muted">
                当前对比无待同步 DDL 语句。
              </div>
            </div>
          </div>
        </div>
      </div>
    </template>
  </div>
</template>
