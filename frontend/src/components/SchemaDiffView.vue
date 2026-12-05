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
import { useI18n } from '@/i18n'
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

const { t, locale } = useI18n()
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
    return t('tools.schemaDiff.openQueryComparing')
  }
  if (isResultStale.value) {
    return t('tools.schemaDiff.openQueryStale')
  }
  if (!comparedTargetConnExists.value) {
    return t('tools.schemaDiff.openQueryTargetMissing')
  }
  if (!result.value.sameEngine) {
    return t('tools.schemaDiff.openQueryCrossEngine')
  }
  if (isTargetOracle.value) {
    return t('tools.schemaDiff.openQueryOracleReadOnly')
  }
  if (!hasSyncSql.value) {
    return t('tools.schemaDiff.openQueryNoSql')
  }
  return t('tools.schemaDiff.openQueryReady')
})

function syncTabMetadata() {
  const srcLabel = [sourceDb.value || sourceConn.value?.name || '', sourceSchema.value].filter(Boolean).join('.')
  const tgtLabel = [targetDb.value || targetConn.value?.name || '', targetSchema.value].filter(Boolean).join('.')
  let title = t('tools.schemaDiff.tabTitleDefault')
  if (srcLabel && tgtLabel) {
    title = t('tools.schemaDiff.tabTitlePair', { src: srcLabel, tgt: tgtLabel })
  } else if (srcLabel) {
    title = t('tools.schemaDiff.tabTitleSourceOnly', { src: srcLabel })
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
      return { label: t('tools.schemaDiff.statusOnlyInSource'), badgeClass: 'bg-success-soft text-success' }
    case SCHEMA_DIFF_STATUS.OnlyInTarget:
      return { label: t('tools.schemaDiff.statusOnlyInTarget'), badgeClass: 'bg-warning-soft text-warning' }
    case SCHEMA_DIFF_STATUS.Modified:
      return { label: t('tools.schemaDiff.statusModified'), badgeClass: 'bg-accent-soft text-accent-text' }
    case SCHEMA_DIFF_STATUS.Identical:
      return { label: t('tools.schemaDiff.statusIdentical'), badgeClass: 'bg-subtle text-ink-muted' }
    case SCHEMA_DIFF_STATUS.Unsupported:
      return { label: t('tools.schemaDiff.statusUnsupported'), badgeClass: 'bg-danger-soft text-danger' }
    default:
      return { label: status, badgeClass: 'bg-subtle text-ink-secondary' }
  }
}

function changeKindMeta(kind: string): { label: string; badgeClass: string } {
  switch (kind) {
    case SCHEMA_DIFF_CHANGE.Added:
      return { label: t('tools.schemaDiff.changeAdded'), badgeClass: 'bg-success-soft text-success' }
    case SCHEMA_DIFF_CHANGE.Removed:
      return { label: t('tools.schemaDiff.changeRemoved'), badgeClass: 'bg-danger-soft text-danger' }
    case SCHEMA_DIFF_CHANGE.Modified:
      return { label: t('tools.schemaDiff.changeModified'), badgeClass: 'bg-warning-soft text-warning' }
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
  if (item.columnDiffs?.length) chips.push(t('tools.schemaDiff.chipColumns', { count: item.columnDiffs.length }))
  if (item.indexDiffs?.length) chips.push(t('tools.schemaDiff.chipIndexes', { count: item.indexDiffs.length }))
  if (item.fkDiffs?.length) chips.push(t('tools.schemaDiff.chipFks', { count: item.fkDiffs.length }))
  if (item.checkDiffs?.length) chips.push(t('tools.schemaDiff.chipChecks', { count: item.checkDiffs.length }))
  if (item.optionDiffs?.length) chips.push(t('tools.schemaDiff.chipOptions', { count: item.optionDiffs.length }))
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
    uiStore.notify('success', t('tools.schemaDiff.copiedFullSql'))
    window.setTimeout(() => {
      copiedFullSql.value = false
    }, 1800)
  } else {
    uiStore.notify('warning', t('tools.common.copyFailed'), t('tools.common.clipboardUnsupported'))
  }
}

async function copyTableSyncSql(sql: string) {
  if (!sql.trim()) return
  if (await copyToClipboard(sql)) {
    copiedTableSql.value = true
    uiStore.notify('success', t('tools.schemaDiff.copiedTableSql'))
    window.setTimeout(() => {
      copiedTableSql.value = false
    }, 1800)
  } else {
    uiStore.notify('warning', t('tools.common.copyFailed'), t('tools.common.clipboardUnsupported'))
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
    label ? t('tools.schemaDiff.queryTabTitleWithScope', { scope: label }) : t('tools.schemaDiff.queryTabTitle'),
    { explicitSchema: Boolean(targetSchemaName) },
  )
}

watch(locale, () => {
  syncTabMetadata()
})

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
          <span class="font-semibold text-sm text-ink">{{ t('tools.schemaDiff.title') }}</span>
          <span
            data-testid="schemadiff-readonly-badge"
            class="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] font-medium bg-subtle text-ink-secondary"
            :title="t('tools.schemaDiff.readOnlyBadgeTitle')"
          >
            <Shield class="w-3 h-3 text-success" />
            {{ t('tools.schemaDiff.readOnlyBadge') }}
          </span>
        </div>

        <div class="flex items-center gap-2 shrink-0">
          <button
            type="button"
            data-testid="schemadiff-swap-btn"
            class="btn btn-sm"
            :disabled="comparing || loadingSourceMeta || loadingTargetMeta || (!sourceConnId && !targetConnId)"
            :title="t('tools.schemaDiff.swapTitle')"
            @click="swapSides"
          >
            <ArrowLeftRight class="w-3.5 h-3.5" />
            {{ t('tools.schemaDiff.swapBtn') }}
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
            {{ comparing ? t('tools.schemaDiff.comparing') : t('tools.schemaDiff.startCompare') }}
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
            <span>{{ t('tools.schemaDiff.sourceSideLabel') }}</span>
          </div>

          <select
            data-testid="schemadiff-source-conn"
            :aria-label="t('tools.schemaDiff.sourceConnAria')"
            :value="sourceConnId"
            class="input-field select-xs flex-1 min-w-[130px]"
            :disabled="comparing"
            @change="onSourceConnChange(($event.target as HTMLSelectElement).value)"
          >
            <option value="">{{ t('tools.schemaDiff.selectSourceConn') }}</option>
            <option v-for="c in connStore.connections" :key="c.id" :value="c.id">
              {{ c.name }} ({{ engineLabel(c.driver) }})
            </option>
          </select>

          <template v-if="sourceConnId">
            <div v-if="sourceHasDatabases" class="flex items-center gap-1">
              <Database class="w-3.5 h-3.5 text-ink-muted shrink-0" />
              <select
                data-testid="schemadiff-source-db"
                :aria-label="t('tools.schemaDiff.sourceDbAria')"
                :value="sourceDb"
                class="input-field select-xs max-w-[150px]"
                :disabled="comparing || loadingSourceMeta"
                @change="onSourceDbChange(($event.target as HTMLSelectElement).value)"
              >
                <option value="">{{ t('tools.schemaDiff.selectDb') }}</option>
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
                :aria-label="t('tools.schemaDiff.sourceSchemaAria')"
                :value="sourceSchema"
                class="input-field select-xs max-w-[140px]"
                :disabled="comparing || loadingSourceMeta"
                @change="onSourceSchemaChange(($event.target as HTMLSelectElement).value)"
              >
                <option value="">{{ t('tools.schemaDiff.selectSchema') }}</option>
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
            <span>{{ t('tools.schemaDiff.targetSideLabel') }}</span>
          </div>

          <select
            data-testid="schemadiff-target-conn"
            :aria-label="t('tools.schemaDiff.targetConnAria')"
            :value="targetConnId"
            class="input-field select-xs flex-1 min-w-[130px]"
            :disabled="comparing"
            @change="onTargetConnChange(($event.target as HTMLSelectElement).value)"
          >
            <option value="">{{ t('tools.schemaDiff.selectTargetConn') }}</option>
            <option v-for="c in connStore.connections" :key="c.id" :value="c.id">
              {{ c.name }} ({{ engineLabel(c.driver) }})
            </option>
          </select>

          <template v-if="targetConnId">
            <div v-if="targetHasDatabases" class="flex items-center gap-1">
              <Database class="w-3.5 h-3.5 text-ink-muted shrink-0" />
              <select
                data-testid="schemadiff-target-db"
                :aria-label="t('tools.schemaDiff.targetDbAria')"
                :value="targetDb"
                class="input-field select-xs max-w-[150px]"
                :disabled="comparing || loadingTargetMeta"
                @change="onTargetDbChange(($event.target as HTMLSelectElement).value)"
              >
                <option value="">{{ t('tools.schemaDiff.selectDb') }}</option>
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
                :aria-label="t('tools.schemaDiff.targetSchemaAria')"
                :value="targetSchema"
                class="input-field select-xs max-w-[140px]"
                :disabled="comparing || loadingTargetMeta"
                @change="onTargetSchemaChange(($event.target as HTMLSelectElement).value)"
              >
                <option value="">{{ t('tools.schemaDiff.selectSchema') }}</option>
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
        <div class="font-semibold">{{ t('tools.schemaDiff.compareErrorTitle', { code: compareError.code }) }}</div>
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
      <div class="text-sm font-medium text-ink">{{ t('tools.schemaDiff.emptyTitle') }}</div>
      <div class="max-w-md leading-relaxed">
        {{ t('tools.schemaDiff.emptyDesc') }}
      </div>
    </div>

    <!-- Loading Overlay State (first run) -->
    <div
      v-else-if="!result && comparing"
      class="flex-1 flex items-center justify-center gap-2 text-xs text-ink-muted"
    >
      <Loader2 class="w-4 h-4 animate-spin text-accent" />
      <span>{{ t('tools.schemaDiff.loadingMeta') }}</span>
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
            {{ t('tools.schemaDiff.staleBanner') }}
          </span>
        </div>
        <div
          v-if="isCrossEngine"
          data-testid="schemadiff-cross-engine-banner"
          class="px-3 py-2 rounded-lg border border-warning bg-warning-soft text-warning text-xs flex items-center gap-2"
        >
          <AlertTriangle class="w-4 h-4 shrink-0" />
          <span>
            {{ t('tools.schemaDiff.crossEngineBanner', { src: engineLabel(result.sourceEngine), tgt: engineLabel(result.targetEngine) }) }}
          </span>
        </div>

        <div
          v-if="isTargetOracle"
          data-testid="schemadiff-oracle-readonly-notice"
          class="px-3 py-2 rounded-lg border border-border-strong bg-subtle text-ink-secondary text-xs flex items-center gap-2"
        >
          <Shield class="w-4 h-4 text-accent shrink-0" />
          <span>
            {{ t('tools.schemaDiff.oracleTargetNotice') }}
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
            <div class="text-[11px] opacity-80">{{ t('tools.schemaDiff.statAllTables') }}</div>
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
            <div class="text-[11px] opacity-80">{{ t('tools.schemaDiff.statusOnlyInSource') }}</div>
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
            <div class="text-[11px] opacity-80">{{ t('tools.schemaDiff.statusOnlyInTarget') }}</div>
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
            <div class="text-[11px] opacity-80">{{ t('tools.schemaDiff.statusModified') }}</div>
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
            <div class="text-[11px] opacity-80">{{ t('tools.schemaDiff.statusIdentical') }}</div>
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
            <div class="text-[11px] opacity-80">{{ t('tools.schemaDiff.statusUnsupported') }}</div>
            <div class="text-base font-semibold font-mono-tabular text-danger">{{ result.summary.unsupported }}</div>
          </button>
        </div>

        <!-- Filter Chips & Table Search -->
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="flex flex-wrap items-center gap-1">
            <button
              v-for="chip in [
                { key: 'all', label: t('tools.schemaDiff.filterAll') },
                { key: SCHEMA_DIFF_STATUS.OnlyInSource, label: t('tools.schemaDiff.statusOnlyInSource') },
                { key: SCHEMA_DIFF_STATUS.OnlyInTarget, label: t('tools.schemaDiff.statusOnlyInTarget') },
                { key: SCHEMA_DIFF_STATUS.Modified, label: t('tools.schemaDiff.statusModified') },
                { key: SCHEMA_DIFF_STATUS.Identical, label: t('tools.schemaDiff.statusIdentical') },
                { key: SCHEMA_DIFF_STATUS.Unsupported, label: t('tools.schemaDiff.statusUnsupported') },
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
                :placeholder="t('tools.schemaDiff.searchPlaceholder')"
              />
              <button
                v-if="tableSearch"
                type="button"
                :aria-label="t('tools.schemaDiff.clearSearch')"
                :title="t('tools.schemaDiff.clearSearch')"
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
            {{ t('tools.schemaDiff.noMatchingTables') }}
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
                {{ t('tools.schemaDiff.rebuildShortBadge') }}
              </span>
            </div>
          </button>
        </div>

        <!-- Right Pane: Top Detailed Diff + Bottom Sync DDL Preview -->
        <div class="flex-1 min-w-0 flex flex-col overflow-hidden">
          <!-- Selected Table Detail Diff -->
          <div data-testid="schemadiff-detail-pane" class="flex-1 min-h-0 overflow-y-auto p-4 space-y-4">
            <div v-if="!selectedTable" class="py-12 text-center text-xs text-ink-muted">
              {{ t('tools.schemaDiff.selectTablePrompt') }}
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
                    {{ t('tools.schemaDiff.sqliteRebuildBadge') }}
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
                  {{ t('tools.schemaDiff.copyTableSqlBtn') }}
                </button>
              </div>

              <!-- Identical / Only-in-Source / Only-in-Target Summary -->
              <div
                v-if="selectedTable.status === SCHEMA_DIFF_STATUS.Identical"
                class="rounded-lg border border-border bg-surface p-4 flex items-center gap-2 text-xs text-ink-secondary"
              >
                <CheckCircle2 class="w-4 h-4 text-success shrink-0" />
                <span>{{ t('tools.schemaDiff.identicalSummary') }}</span>
              </div>

              <div
                v-else-if="selectedTable.status === SCHEMA_DIFF_STATUS.OnlyInSource"
                class="rounded-lg border border-success/40 bg-success-soft/50 p-3 text-xs text-ink"
              >
                <template v-if="result.sameEngine && hasExecutableSyncSql(selectedTable)">
                  {{ t('tools.schemaDiff.onlyInSourceGeneratedPrefix') }}<code class="font-mono-tabular">CREATE TABLE</code>{{ t('tools.schemaDiff.onlyInSourceGeneratedSuffix') }}
                </template>
                <template v-else>
                  {{ t('tools.schemaDiff.onlyInSourceNotGeneratedPrefix') }}<code class="font-mono-tabular">CREATE TABLE</code>{{ t('tools.schemaDiff.onlyInSourceNotGeneratedSuffix') }}
                </template>
              </div>

              <div
                v-else-if="selectedTable.status === SCHEMA_DIFF_STATUS.OnlyInTarget"
                class="rounded-lg border border-warning/40 bg-warning-soft/50 p-3 text-xs text-ink"
              >
                <template v-if="result.sameEngine && selectedTable.syncSql">
                  {{ t('tools.schemaDiff.onlyInTargetCommentPrefix') }}<code class="font-mono-tabular">-- DROP TABLE ...;</code>{{ t('tools.schemaDiff.onlyInTargetCommentSuffix') }}
                </template>
                <template v-else>
                  {{ t('tools.schemaDiff.onlyInTargetNoSql') }}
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
                  {{ t('tools.schemaDiff.unsupportedReasonsTitle') }}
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
                  {{ t('tools.schemaDiff.syncWarningsTitle') }}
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
                  <span>{{ t('tools.schemaDiff.sectionColumns', { count: selectedTable.columnDiffs.length }) }}</span>
                </div>
                <div class="rounded-lg border border-border overflow-hidden">
                  <table class="w-full border-collapse text-xs">
                    <thead>
                      <tr class="bg-subtle/70 text-ink-muted text-left border-b border-border">
                        <th class="px-2.5 py-1.5 font-medium w-16">{{ t('tools.schemaDiff.colHeaderChange') }}</th>
                        <th class="px-2.5 py-1.5 font-medium w-36">{{ t('tools.schemaDiff.colHeaderColName') }}</th>
                        <th class="px-2.5 py-1.5 font-medium">{{ t('tools.schemaDiff.colHeaderSourceDef') }}</th>
                        <th class="px-2.5 py-1.5 font-medium">{{ t('tools.schemaDiff.colHeaderTargetDef') }}</th>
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
                              {{ ch.field }}: {{ ch.targetValue || t('tools.schemaDiff.emptyValue') }} -> {{ ch.sourceValue || t('tools.schemaDiff.emptyValue') }}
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
                  <span>{{ t('tools.schemaDiff.sectionIndexes', { count: selectedTable.indexDiffs.length }) }}</span>
                </div>
                <div class="rounded-lg border border-border overflow-hidden">
                  <table class="w-full border-collapse text-xs">
                    <thead>
                      <tr class="bg-subtle/70 text-ink-muted text-left border-b border-border">
                        <th class="px-2.5 py-1.5 font-medium w-16">{{ t('tools.schemaDiff.colHeaderChange') }}</th>
                        <th class="px-2.5 py-1.5 font-medium w-40">{{ t('tools.schemaDiff.colHeaderIdxName') }}</th>
                        <th class="px-2.5 py-1.5 font-medium">{{ t('tools.schemaDiff.colHeaderSourceDef') }}</th>
                        <th class="px-2.5 py-1.5 font-medium">{{ t('tools.schemaDiff.colHeaderTargetDef') }}</th>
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
                              {{ ch.field }}: {{ ch.targetValue || t('tools.schemaDiff.emptyValue') }} -> {{ ch.sourceValue || t('tools.schemaDiff.emptyValue') }}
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
                  <span>{{ t('tools.schemaDiff.sectionFks', { count: selectedTable.fkDiffs.length }) }}</span>
                </div>
                <div class="rounded-lg border border-border overflow-hidden">
                  <table class="w-full border-collapse text-xs">
                    <thead>
                      <tr class="bg-subtle/70 text-ink-muted text-left border-b border-border">
                        <th class="px-2.5 py-1.5 font-medium w-16">{{ t('tools.schemaDiff.colHeaderChange') }}</th>
                        <th class="px-2.5 py-1.5 font-medium w-40">{{ t('tools.schemaDiff.colHeaderFkName') }}</th>
                        <th class="px-2.5 py-1.5 font-medium">{{ t('tools.schemaDiff.colHeaderSourceDef') }}</th>
                        <th class="px-2.5 py-1.5 font-medium">{{ t('tools.schemaDiff.colHeaderTargetDef') }}</th>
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
                              {{ ch.field }}: {{ ch.targetValue || t('tools.schemaDiff.emptyValue') }} -> {{ ch.sourceValue || t('tools.schemaDiff.emptyValue') }}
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
                  <span>{{ t('tools.schemaDiff.sectionChecks', { count: selectedTable.checkDiffs.length }) }}</span>
                </div>
                <div class="rounded-lg border border-border overflow-hidden">
                  <table class="w-full border-collapse text-xs">
                    <thead>
                      <tr class="bg-subtle/70 text-ink-muted text-left border-b border-border">
                        <th class="px-2.5 py-1.5 font-medium w-16">{{ t('tools.schemaDiff.colHeaderChange') }}</th>
                        <th class="px-2.5 py-1.5 font-medium w-40">{{ t('tools.schemaDiff.colHeaderConstraintName') }}</th>
                        <th class="px-2.5 py-1.5 font-medium">{{ t('tools.schemaDiff.colHeaderSourceExpr') }}</th>
                        <th class="px-2.5 py-1.5 font-medium">{{ t('tools.schemaDiff.colHeaderTargetExpr') }}</th>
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
                  <span>{{ t('tools.schemaDiff.sectionOptions', { count: selectedTable.optionDiffs.length }) }}</span>
                </div>
                <div class="rounded-lg border border-border overflow-hidden">
                  <table class="w-full border-collapse text-xs">
                    <thead>
                      <tr class="bg-subtle/70 text-ink-muted text-left border-b border-border">
                        <th class="px-2.5 py-1.5 font-medium w-40">{{ t('tools.schemaDiff.colHeaderOption') }}</th>
                        <th class="px-2.5 py-1.5 font-medium">{{ t('tools.schemaDiff.colHeaderSourceVal') }}</th>
                        <th class="px-2.5 py-1.5 font-medium">{{ t('tools.schemaDiff.colHeaderTargetVal') }}</th>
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
                          {{ opt.sourceValue || t('tools.schemaDiff.emptyValue') }}
                        </td>
                        <td class="px-2.5 py-2 font-mono-tabular text-[11px] text-ink-secondary">
                          {{ opt.targetValue || t('tools.schemaDiff.emptyValue') }}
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
                  <span>{{ t('tools.schemaDiff.tableSyncSqlTitle') }}</span>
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
                <span>{{ t('tools.schemaDiff.syncDdlPreviewTitle') }}</span>
                <span class="text-[11px] font-normal text-ink-muted">
                  {{ t('tools.schemaDiff.syncDdlPreviewHint') }}
                </span>
              </button>

              <div class="flex items-center gap-1.5">
                <button
                  type="button"
                  data-testid="schemadiff-copy-sync-sql"
                  class="btn btn-xs"
                  :disabled="!hasSyncSql"
                  :title="hasSyncSql ? t('tools.schemaDiff.copyFullSqlTitle') : t('tools.schemaDiff.copyFullSqlDisabledTitle')"
                  @click="copyFullSyncSql"
                >
                  <Check v-if="copiedFullSql" class="w-3 h-3 text-success" />
                  <Copy v-else class="w-3 h-3" />
                  {{ t('tools.schemaDiff.copyFullSqlBtn') }}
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
                  {{ t('tools.schemaDiff.openInQueryBtn') }}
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
                <span>{{ t('tools.schemaDiff.crossEngineSyncMsg') }}</span>
              </div>
              <pre
                v-else-if="hasSyncSql"
                data-testid="schemadiff-sync-sql-code"
                class="m-0 font-mono-tabular text-[11px] text-ink whitespace-pre-wrap break-all"
              >{{ result.syncSql }}</pre>
              <div v-else class="text-xs text-ink-muted">
                {{ t('tools.schemaDiff.noSyncSqlMsg') }}
              </div>
            </div>
          </div>
        </div>
      </div>
    </template>
  </div>
</template>
