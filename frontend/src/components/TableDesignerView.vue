<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, toRaw, watch } from 'vue'
import {
  AlertOctagon,
  AlertTriangle,
  ArrowDown,
  ArrowUp,
  CheckCircle2,
  Code2,
  Copy,
  Eye,
  KeyRound,
  Link2,
  ListChecks,
  Loader2,
  Lock,
  Plus,
  RefreshCw,
  Send,
  Settings2,
  Shield,
  ShieldAlert,
  Sparkles,
  Table2,
  Trash2,
  Wrench,
  X,
} from 'lucide-vue-next'
import { api, parseAppError } from '@/api/client'
import {
  DDLAtomicity,
  EngineType,
  ErrorCode,
  type AppError,
  type ApplyTableDesignRequest,
  type DesignerCheck,
  type DesignerColumn,
  type DesignerDependentView,
  type DesignerForeignKey,
  type DesignerIndex,
  type DesignerTrigger,
  type MigrationReport,
  type OperationTargetSnapshot,
  type TableDesignMode,
  type TableDesignPlan,
  type TableDesignPlanRequest,
  type TableDesignSpec,
} from '@/api/types'
import { useConnectionsStore } from '@/stores/connections'
import { useSchemaStore } from '@/stores/schema'
import { useUiStore, type DDLReportModalState } from '@/stores/ui'
import { useWorkspaceStore, type DesignerSection, type DesignerTab } from '@/stores/workspace'
import { copyToClipboard } from '@/utils/clipboard'
import { engineLabel, envColorHex } from '@/utils/format'
import { runWithSSHChallenges, type SaveFeedbackPayload } from '@/utils/sshChallenge'
import BaseModal from './BaseModal.vue'

const props = withDefaults(
  defineProps<{
    tab: DesignerTab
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

const conn = computed(() => connStore.getConnection(props.tab.connectionId))
const activeConn = computed(() => connStore.getActive(props.tab.connectionId))
const caps = computed(() => activeConn.value?.capabilities)
const dialect = computed<EngineType>(
  () => activeConn.value?.detectedType ?? conn.value?.driver ?? EngineType.EngineMySQL,
)
const isProduction = computed(() => conn.value?.envColor === 'red')
const isMySqlLike = computed(
  () => dialect.value === EngineType.EngineMySQL || dialect.value === EngineType.EngineMariaDB,
)
const isPostgres = computed(() => dialect.value === EngineType.EnginePostgres)
const isSQLite = computed(() => dialect.value === EngineType.EngineSQLite)
const isOracle = computed(() => dialect.value === EngineType.EngineOracle)
const hasSchemas = computed(() => Boolean(caps.value?.hasSchemas))

const loadingSpec = ref(false)
const loadError = ref<AppError | null>(null)
const originalSpec = ref<TableDesignSpec | null>(null)
const originalFingerprint = ref('')
const draft = ref<TableDesignSpec>(createStarterSpec())
const baselineJson = ref('')

const previewLoading = ref(false)
const previewError = ref<AppError | null>(null)
const plan = ref<TableDesignPlan | null>(null)
const lastPreviewDraftJson = ref('')

const applying = ref(false)
const applyError = ref<AppError | null>(null)
const schemaChangedPrompt = ref('')
const planInvalidatedPrompt = ref('')
const reloadRequiredAfterApply = ref(false)
const lastReportPayload = ref<DDLReportModalState | null>(null)

interface CapturedExecutionTarget {
  connEpoch: number
  targetSnapshot: OperationTargetSnapshot
  driver: EngineType
  host: string
  port: number
  filePath: string
  database: string
  schema: string
  readOnly: boolean
  updatedAt: number
}

interface UnknownOutcomeState {
  mode: TableDesignMode
  attemptedTable: string
  originalTable: string
  targetSummary: string
  capturedTarget: CapturedExecutionTarget
  reportPayload: DDLReportModalState
  inspected: boolean
  verifiedConnEpoch: number
  inspectMessage: string
  tableMissingConfirmed: boolean
}
const unknownOutcomeState = ref<UnknownOutcomeState | null>(null)
const verifyingUnknown = ref(false)

const editLocked = computed(() => applying.value || loadingSpec.value || verifyingUnknown.value)

const prodConfirmOpen = ref(false)
const typedConfirm = ref('')
const prodCancelBtnRef = ref<HTMLButtonElement | null>(null)

let loadSeq = 0
let previewSeq = 0

function makeStarterColumn(eng: EngineType): DesignerColumn {
  if (eng === EngineType.EnginePostgres) {
    return {
      originalName: '',
      name: 'id',
      dataType: 'BIGINT',
      nullable: false,
      defaultExpr: null,
      primaryKey: true,
      primaryKeyOrdinal: 1,
      autoIncrement: false,
      identityKind: 'by_default',
      isGenerated: false,
      generatedExpr: '',
      generatedStored: false,
      comment: '',
      charset: '',
      collation: '',
    }
  }
  if (eng === EngineType.EngineSQLite) {
    return {
      originalName: '',
      name: 'id',
      dataType: 'INTEGER',
      nullable: false,
      defaultExpr: null,
      primaryKey: true,
      primaryKeyOrdinal: 1,
      autoIncrement: true,
      identityKind: '',
      isGenerated: false,
      generatedExpr: '',
      generatedStored: false,
      comment: '',
      charset: '',
      collation: '',
    }
  }
  if (eng === EngineType.EngineOracle) {
    return {
      originalName: '',
      name: 'ID',
      dataType: 'NUMBER(19)',
      nullable: false,
      defaultExpr: null,
      primaryKey: true,
      primaryKeyOrdinal: 1,
      autoIncrement: false,
      identityKind: 'by_default',
      isGenerated: false,
      generatedExpr: '',
      generatedStored: false,
      comment: '',
      charset: '',
      collation: '',
    }
  }
  return {
    originalName: '',
    name: 'id',
    dataType: 'BIGINT',
    nullable: false,
    defaultExpr: null,
    primaryKey: true,
    primaryKeyOrdinal: 1,
    autoIncrement: true,
    identityKind: '',
    isGenerated: false,
    generatedExpr: '',
    generatedStored: false,
    comment: '',
    charset: '',
    collation: '',
  }
}

function createStarterSpec(): TableDesignSpec {
  const eng = dialect.value
  const mysqlLike = eng === EngineType.EngineMySQL || eng === EngineType.EngineMariaDB
  return {
    database: props.tab.database,
    schema: props.tab.schema,
    table: '',
    dialect: eng,
    engine: mysqlLike ? 'InnoDB' : '',
    charset: mysqlLike ? 'utf8mb4' : '',
    collation:
      eng === EngineType.EngineMySQL
        ? 'utf8mb4_0900_ai_ci'
        : eng === EngineType.EngineMariaDB
          ? 'utf8mb4_unicode_ci'
          : '',
    comment: '',
    withoutRowId: false,
    strict: false,
    columns: [makeStarterColumn(eng)],
    indexes: [],
    foreignKeys: [],
    checks: [],
    triggers: [],
    dependentViews: [],
    createTableSql: '',
    fingerprint: '',
    unsupportedReasons: [],
    readOnly: Boolean(conn.value?.readOnly),
    tableIdentity: null,
  }
}

function normalizeSpec(spec: TableDesignSpec, preserveOriginalNames: boolean): TableDesignSpec {
  const cols: DesignerColumn[] = (spec.columns ?? []).map((c) => ({
    originalName: preserveOriginalNames ? (c.originalName || c.name) : (c.originalName ?? ''),
    name: c.name ?? '',
    dataType: c.dataType ?? '',
    nullable: Boolean(c.nullable),
    defaultExpr: c.defaultExpr ?? null,
    primaryKey: Boolean(c.primaryKey),
    primaryKeyOrdinal: c.primaryKeyOrdinal ?? 0,
    ...(c.primaryKeyDesc ? { primaryKeyDesc: true } : {}),
    ...(c.primaryKeyTableLevel ? { primaryKeyTableLevel: true } : {}),
    autoIncrement: Boolean(c.autoIncrement),
    identityKind: c.identityKind ?? '',
    isGenerated: Boolean(c.isGenerated),
    generatedExpr: c.generatedExpr ?? '',
    generatedStored: Boolean(c.generatedStored),
    ...(c.onUpdateExpr ? { onUpdateExpr: c.onUpdateExpr } : {}),
    comment: c.comment ?? '',
    charset: c.charset ?? '',
    ...(c.collationSchema ? { collationSchema: c.collationSchema } : {}),
    collation: c.collation ?? '',
  }))
  const idxs: DesignerIndex[] = (spec.indexes ?? []).map((i) => ({
    originalName: preserveOriginalNames ? (i.originalName || i.name) : (i.originalName ?? ''),
    name: i.name ?? '',
    unique: Boolean(i.unique),
    method: i.method ?? '',
    columns: [...(i.columns ?? [])],
    ...(i.prefixLengths && i.prefixLengths.length > 0 ? { prefixLengths: [...i.prefixLengths] } : {}),
    ...(i.constraintName ? { constraintName: i.constraintName } : {}),
    isPrimary: Boolean(i.isPrimary),
    isExpression: Boolean(i.isExpression),
    rawCreateSql: i.rawCreateSql ?? '',
    whereClause: i.whereClause ?? '',
  }))
  const fks: DesignerForeignKey[] = (spec.foreignKeys ?? []).map((f) => ({
    originalName: preserveOriginalNames ? (f.originalName || f.name) : (f.originalName ?? ''),
    name: f.name ?? '',
    columns: [...(f.columns ?? [])],
    refSchema: f.refSchema ?? '',
    refTable: f.refTable ?? '',
    refColumns: [...(f.refColumns ?? [])],
    onUpdate: f.onUpdate ?? '',
    onDelete: f.onDelete ?? '',
    ...(f.deferrable ? { deferrable: f.deferrable } : {}),
    ...(f.onDeleteColumns && f.onDeleteColumns.length > 0 ? { onDeleteColumns: [...f.onDeleteColumns] } : {}),
    ...(f.modifier ? { modifier: f.modifier } : {}),
  }))
  const chks: DesignerCheck[] = (spec.checks ?? []).map((ck) => ({
    originalName: preserveOriginalNames ? (ck.originalName || ck.name) : (ck.originalName ?? ''),
    name: ck.name ?? '',
    expression: ck.expression ?? '',
    ...(ck.modifier ? { modifier: ck.modifier } : {}),
  }))
  const trigs: DesignerTrigger[] = (spec.triggers ?? []).map((t) => ({
    name: t.name ?? '',
    timing: t.timing ?? '',
    event: t.event ?? '',
    ...(t.status ? { status: t.status } : {}),
    definition: t.definition ?? '',
    targetView: t.targetView ?? '',
  }))
  const views: DesignerDependentView[] = (spec.dependentViews ?? []).map((v) => ({
    name: v.name ?? '',
    definition: v.definition ?? '',
    ...(v.bequeath ? { bequeath: v.bequeath } : {}),
    insteadOfTriggers: (v.insteadOfTriggers ?? []).map((t) => ({
      name: t.name ?? '',
      timing: t.timing ?? '',
      event: t.event ?? '',
      ...(t.status ? { status: t.status } : {}),
      definition: t.definition ?? '',
      targetView: t.targetView || v.name,
    })),
  }))

  return {
    database: spec.database || props.tab.database,
    schema: spec.schema ?? props.tab.schema,
    table: spec.table ?? '',
    dialect: spec.dialect ?? dialect.value,
    engine: spec.engine ?? '',
    charset: spec.charset ?? '',
    collation: spec.collation ?? '',
    comment: spec.comment ?? '',
    withoutRowId: Boolean(spec.withoutRowId),
    strict: Boolean(spec.strict),
    columns: cols,
    indexes: idxs,
    foreignKeys: fks,
    checks: chks,
    triggers: trigs,
    dependentViews: views,
    createTableSql: spec.createTableSql ?? '',
    fingerprint: spec.fingerprint ?? '',
    unsupportedReasons: [...(spec.unsupportedReasons ?? [])],
    readOnly: Boolean(spec.readOnly),
    tableIdentity: spec.tableIdentity ? { ...spec.tableIdentity } : null,
  }
}

function serializeEditableDraft(spec: TableDesignSpec): string {
  return JSON.stringify({
    table: spec.table,
    engine: spec.engine ?? '',
    charset: spec.charset ?? '',
    collation: spec.collation ?? '',
    comment: spec.comment ?? '',
    withoutRowId: Boolean(spec.withoutRowId),
    strict: Boolean(spec.strict),
    columns: spec.columns ?? [],
    indexes: spec.indexes ?? [],
    foreignKeys: spec.foreignKeys ?? [],
    checks: spec.checks ?? [],
  })
}

const currentDraftJson = computed(() => serializeEditableDraft(draft.value))
const isDirty = computed(() => Boolean(baselineJson.value) && currentDraftJson.value !== baselineJson.value)

watch(
  isDirty,
  (dirty) => {
    wsStore.setDesignerTabState(props.tab.id, { dirty })
  },
  { immediate: true },
)

watch(
  () => Boolean(unknownOutcomeState.value),
  (hasUnknown) => {
    wsStore.setDesignerTabState(props.tab.id, { hasUnknownOutcome: hasUnknown })
  },
  { immediate: true },
)

const isConnEpochStale = computed(
  () => connStore.getConnectionEpoch(props.tab.connectionId) !== props.tab.loadedConnEpoch,
)

function captureExecutionTarget(curPlan: TableDesignPlan, connEpoch: number): CapturedExecutionTarget {
  const curConn = connStore.getConnection(props.tab.connectionId)
  const snap = curPlan.targetSnapshot
  return {
    connEpoch,
    targetSnapshot: { ...snap },
    driver: curConn?.driver ?? dialect.value,
    host: curConn?.params.host ?? snap.host ?? '',
    port: curConn?.params.port ?? snap.port ?? 0,
    filePath: curConn?.params.filePath ?? snap.filePath ?? '',
    database: props.tab.database,
    schema: props.tab.schema ?? '',
    readOnly: Boolean(curConn?.readOnly ?? snap.readOnly),
    updatedAt: curConn?.updatedAt ?? 0,
  }
}

function matchesTargetSnapshot(a: OperationTargetSnapshot, b: OperationTargetSnapshot): boolean {
  return (
    a.connectionId === b.connectionId &&
    a.configVersion === b.configVersion &&
    a.lifecycleEpoch === b.lifecycleEpoch &&
    a.engine === b.engine &&
    (a.host ?? '') === (b.host ?? '') &&
    (a.port ?? 0) === (b.port ?? 0) &&
    (a.filePath ?? '') === (b.filePath ?? '') &&
    a.database === b.database &&
    (a.schema ?? '') === (b.schema ?? '') &&
    Boolean(a.readOnly) === Boolean(b.readOnly)
  )
}

function matchesPhysicalEndpoint(captured: CapturedExecutionTarget): boolean {
  if (connStore.isSavingConnection(props.tab.connectionId)) return false
  const curConn = connStore.getConnection(props.tab.connectionId)
  if (!curConn) return false
  const snap = captured.targetSnapshot
  if (snap.connectionId && curConn.id !== snap.connectionId) return false
  if (curConn.driver !== captured.driver) return false
  if (snap.engine && curConn.driver !== snap.engine) return false
  if ((curConn.params.host ?? '') !== captured.host) return false
  if ((curConn.params.port ?? 0) !== captured.port) return false
  if ((curConn.params.filePath ?? '') !== captured.filePath) return false
  if (Boolean(curConn.readOnly) !== captured.readOnly) return false
  if (Boolean(curConn.readOnly) !== Boolean(snap.readOnly)) return false
  if (curConn.updatedAt !== captured.updatedAt) return false
  if (props.tab.database !== captured.database) return false
  if ((props.tab.schema ?? '') !== captured.schema) return false
  if (snap.database && props.tab.database !== snap.database) return false
  if (snap.schema !== undefined && (props.tab.schema ?? '') !== snap.schema) return false
  if (plan.value?.targetSnapshot) {
    const pSnap = plan.value.targetSnapshot
    // Compare physical target identity & configVersion (allowing lifecycleEpoch to increase on same-endpoint reconnect).
    if (
      pSnap.connectionId !== snap.connectionId ||
      pSnap.configVersion !== snap.configVersion ||
      pSnap.engine !== snap.engine ||
      (pSnap.host ?? '') !== (snap.host ?? '') ||
      (pSnap.port ?? 0) !== (snap.port ?? 0) ||
      (pSnap.filePath ?? '') !== (snap.filePath ?? '') ||
      pSnap.database !== snap.database ||
      (pSnap.schema ?? '') !== (snap.schema ?? '') ||
      Boolean(pSnap.readOnly) !== Boolean(snap.readOnly)
    ) {
      return false
    }
  }
  return true
}

function matchesExecutionTarget(captured: CapturedExecutionTarget): boolean {
  if (connStore.getConnectionEpoch(props.tab.connectionId) !== captured.connEpoch) return false
  if (plan.value?.targetSnapshot && !matchesTargetSnapshot(plan.value.targetSnapshot, captured.targetSnapshot)) {
    return false
  }
  return matchesPhysicalEndpoint(captured)
}

const isUnknownEndpointMatching = computed(() => {
  const cur = unknownOutcomeState.value
  if (!cur) return false
  return matchesPhysicalEndpoint(cur.capturedTarget)
})

const isUnknownReconnectedSameEndpoint = computed(() => {
  const cur = unknownOutcomeState.value
  if (!cur || !isUnknownEndpointMatching.value) return false
  return connStore.getConnectionEpoch(props.tab.connectionId) !== cur.capturedTarget.connEpoch
})

const canAcknowledgeUnknown = computed(() => {
  const cur = unknownOutcomeState.value
  if (!cur || !cur.inspected || !isUnknownEndpointMatching.value) return false
  return cur.verifiedConnEpoch === connStore.getConnectionEpoch(props.tab.connectionId)
})

const isReadOnly = computed(() =>
  Boolean(conn.value?.readOnly || originalSpec.value?.readOnly || plan.value?.targetSnapshot?.readOnly),
)

const columns = computed<DesignerColumn[]>(() => draft.value.columns ?? [])
const indexes = computed<DesignerIndex[]>(() => draft.value.indexes ?? [])
const foreignKeys = computed<DesignerForeignKey[]>(() => draft.value.foreignKeys ?? [])
const checks = computed<DesignerCheck[]>(() => draft.value.checks ?? [])
const triggers = computed<DesignerTrigger[]>(() => draft.value.triggers ?? [])
const dependentViews = computed<DesignerDependentView[]>(() => draft.value.dependentViews ?? [])
const totalInsteadOfTriggers = computed(() =>
  dependentViews.value.reduce((acc, v) => acc + (v.insteadOfTriggers?.length ?? 0), 0),
)
const primaryKeyCount = computed(() => columns.value.filter((c) => c.primaryKey).length)

const knownTables = computed<string[]>(() => {
  const key = schemaStore.objKey(props.tab.connectionId, props.tab.database, props.tab.schema)
  return (schemaStore.objectsMap[key]?.tables ?? []).map((t) => t.name)
})

const typePresets = computed<string[]>(() => {
  switch (dialect.value) {
    case EngineType.EnginePostgres:
      return [
        'BIGINT',
        'INTEGER',
        'SMALLINT',
        'VARCHAR(255)',
        'TEXT',
        'NUMERIC(18,2)',
        'DOUBLE PRECISION',
        'BOOLEAN',
        'TIMESTAMPTZ',
        'TIMESTAMP',
        'DATE',
        'JSONB',
        'JSON',
        'UUID',
        'BYTEA',
      ]
    case EngineType.EngineSQLite:
      return ['INTEGER', 'TEXT', 'REAL', 'BLOB', 'NUMERIC']
    case EngineType.EngineOracle:
      return [
        'NUMBER(19)',
        'NUMBER(10)',
        'NUMBER(18,2)',
        'VARCHAR2(255 CHAR)',
        'VARCHAR2(64 CHAR)',
        'NVARCHAR2(255)',
        'CLOB',
        'BLOB',
        'DATE',
        'TIMESTAMP',
        'TIMESTAMP WITH TIME ZONE',
        'RAW(16)',
      ]
    default:
      return [
        'BIGINT',
        'INT',
        'SMALLINT',
        'TINYINT(1)',
        'VARCHAR(255)',
        'VARCHAR(64)',
        'TEXT',
        'LONGTEXT',
        'DECIMAL(18,2)',
        'DOUBLE',
        'DATETIME',
        'TIMESTAMP',
        'DATE',
        'JSON',
        'BLOB',
      ]
  }
})

const autoIdentityOptions = computed<Array<{ value: string; label: string }>>(() => {
  if (isPostgres.value) {
    return [
      { value: '', label: '无' },
      { value: 'by_default', label: 'IDENTITY BY DEFAULT' },
      { value: 'always', label: 'IDENTITY ALWAYS' },
    ]
  }
  if (isOracle.value) {
    return [
      { value: '', label: '无' },
      { value: 'by_default', label: 'IDENTITY BY DEFAULT' },
      { value: 'always', label: 'IDENTITY ALWAYS' },
      { value: 'by_default_on_null', label: 'IDENTITY BY DEFAULT ON NULL' },
    ]
  }
  if (isSQLite.value) {
    return [
      { value: '', label: '无' },
      { value: 'auto_increment', label: 'AUTOINCREMENT' },
    ]
  }
  return [
    { value: '', label: '无' },
    { value: 'auto_increment', label: 'AUTO_INCREMENT' },
  ]
})

const indexMethodOptions = computed<Array<{ value: string; label: string }>>(() => {
  if (isPostgres.value) {
    return [
      { value: '', label: '默认 (btree)' },
      { value: 'btree', label: 'btree' },
      { value: 'hash', label: 'hash' },
      { value: 'gin', label: 'gin' },
      { value: 'gist', label: 'gist' },
      { value: 'brin', label: 'brin' },
    ]
  }
  if (isOracle.value) {
    return [
      { value: '', label: '默认 (B-Tree)' },
      { value: 'BITMAP', label: 'BITMAP' },
    ]
  }
  if (isSQLite.value) {
    return [{ value: '', label: '默认 (B-Tree)' }]
  }
  return [
    { value: '', label: '默认 (BTREE)' },
    { value: 'BTREE', label: 'BTREE' },
    { value: 'HASH', label: 'HASH' },
    { value: 'FULLTEXT', label: 'FULLTEXT' },
  ]
})

const fkActionOptions = computed<Array<{ value: string; label: string }>>(() => {
  if (isOracle.value) {
    return [
      { value: '', label: '默认 (NO ACTION)' },
      { value: 'NO ACTION', label: 'NO ACTION' },
      { value: 'CASCADE', label: 'CASCADE' },
      { value: 'SET NULL', label: 'SET NULL' },
    ]
  }
  return [
    { value: '', label: '默认' },
    { value: 'NO ACTION', label: 'NO ACTION' },
    { value: 'RESTRICT', label: 'RESTRICT' },
    { value: 'CASCADE', label: 'CASCADE' },
    { value: 'SET NULL', label: 'SET NULL' },
    { value: 'SET DEFAULT', label: 'SET DEFAULT' },
  ]
})

const atomicityBadge = computed(() => {
  switch (plan.value?.planAtomicity) {
    case DDLAtomicity.AtomicityTransactional:
      return { label: '事务原子', cls: 'bg-success-soft text-success' }
    case DDLAtomicity.AtomicitySingleStmt:
      return { label: '单条语句', cls: 'bg-accent-soft text-accent-text' }
    case DDLAtomicity.AtomicityNonAtomic:
      return { label: '非原子多步', cls: 'bg-warning-soft text-warning' }
    default:
      return null
  }
})

const previewOutdated = computed(
  () => Boolean(plan.value) && lastPreviewDraftJson.value !== currentDraftJson.value,
)

const applyDisabledReason = computed(() => {
  if (isReadOnly.value) return '当前连接处于只读模式，仅支持查看结构与预览 SQL，已禁用应用变更'
  if (connStore.isPendingTeardown(props.tab.connectionId)) return '连接正在断开或删除中，已禁止发起新的表结构变更'
  if (unknownOutcomeState.value) return '上次变更存在结果未知步骤，请先核实目标表结构并显式确认解除锁定，切勿直接重试'
  if (applying.value) return '正在执行表结构变更...'
  if (previewLoading.value) return '正在生成 SQL 预览...'
  if (loadingSpec.value || verifyingUnknown.value) return '正在加载表结构...'
  if (reloadRequiredAfterApply.value || (props.tab.mode === 'alter' && !originalSpec.value)) {
    return '请先重新加载最新表结构后再预览并应用'
  }
  if (schemaChangedPrompt.value) return '表结构已被其他会话修改，请先重新加载最新表结构'
  if (planInvalidatedPrompt.value || isConnEpochStale.value || props.tab.staleNotice) {
    return '连接状态或目标已变化，请先重新加载或刷新预览'
  }
  if (!plan.value) return '请先刷新并检查 SQL 预览'
  if (previewOutdated.value) return '草稿已修改，请先刷新 SQL 预览后再应用'
  if ((plan.value.unsupportedReasons ?? []).length > 0) return '存在阻断项，无法应用变更'
  if (!plan.value.canApply) return '当前预览计划不可应用'
  if ((plan.value.steps ?? []).length === 0) return '当前没有需要执行的表结构变更'
  return ''
})

const applyDisabled = computed(() => Boolean(applyDisabledReason.value))

const isProdConfirmValid = computed(() => {
  if (!isProduction.value) return true
  const expected = plan.value?.confirmTarget ?? ''
  if (!expected) return false
  return typedConfirm.value === expected
})

const designerTabs = computed<Array<{ id: DesignerSection; label: string; badge?: string }>>(() => [
  { id: 'columns', label: '列', badge: String(columns.value.length) },
  { id: 'indexes', label: '索引', badge: String(indexes.value.length) },
  { id: 'foreign_keys', label: '外键', badge: String(foreignKeys.value.length) },
  { id: 'checks', label: '检查约束', badge: String(checks.value.length) },
  {
    id: 'options',
    label: '选项',
    badge:
      triggers.value.length + dependentViews.value.length > 0
        ? String(triggers.value.length + dependentViews.value.length)
        : undefined,
  },
  {
    id: 'sql_preview',
    label: 'SQL 预览',
    badge: plan.value ? String((plan.value.steps ?? []).length) : undefined,
  },
])

function switchSection(section: DesignerSection) {
  wsStore.setDesignerTabState(props.tab.id, { activeSection: section })
  if (section === 'sql_preview') {
    const needsReloadFirst = reloadRequiredAfterApply.value || (props.tab.mode === 'alter' && !originalSpec.value)
    if (
      !previewLoading.value &&
      !loadingSpec.value &&
      !needsReloadFirst &&
      (!plan.value || previewOutdated.value || Boolean(planInvalidatedPrompt.value))
    ) {
      void loadPreview()
    }
  }
}

// --- Column Operations ---

function addColumn() {
  if (editLocked.value) return
  if (!draft.value.columns) draft.value.columns = []
  const idx = draft.value.columns.length + 1
  const defaultType = isSQLite.value
    ? 'TEXT'
    : isOracle.value
      ? 'VARCHAR2(255 CHAR)'
      : 'VARCHAR(255)'
  draft.value.columns.push({
    originalName: '',
    name: `col_${idx}`,
    dataType: defaultType,
    nullable: true,
    defaultExpr: null,
    primaryKey: false,
    primaryKeyOrdinal: 0,
    autoIncrement: false,
    identityKind: '',
    isGenerated: false,
    generatedExpr: '',
    generatedStored: false,
    comment: '',
    charset: '',
    collation: '',
  })
}

function removeColumn(index: number) {
  if (editLocked.value || !draft.value.columns) return
  const target = draft.value.columns[index]
  if (!target || target.isGenerated) return
  draft.value.columns.splice(index, 1)
  renumberPrimaryKeys()
}

function moveColumn(index: number, delta: -1 | 1) {
  if (editLocked.value) return
  const list = draft.value.columns
  if (!list) return
  const targetIdx = index + delta
  if (targetIdx < 0 || targetIdx >= list.length) return
  if (list[index]?.isGenerated) return
  const [item] = list.splice(index, 1)
  list.splice(targetIdx, 0, item)
}

function renumberPrimaryKeys() {
  const list = draft.value.columns ?? []
  const pkCols = list
    .filter((c) => c.primaryKey)
    .sort((a, b) => (a.primaryKeyOrdinal || 9999) - (b.primaryKeyOrdinal || 9999))
  pkCols.forEach((c, idx) => {
    c.primaryKeyOrdinal = idx + 1
  })
  for (const c of list) {
    if (!c.primaryKey) c.primaryKeyOrdinal = 0
  }
}

function toggleColumnPrimaryKey(col: DesignerColumn, checked: boolean) {
  if (editLocked.value || col.isGenerated) return
  col.primaryKey = checked
  if (checked) {
    col.nullable = false
    const maxOrd = (draft.value.columns ?? []).reduce(
      (max, c) => (c.primaryKey && c !== col ? Math.max(max, c.primaryKeyOrdinal || 0) : max),
      0,
    )
    col.primaryKeyOrdinal = maxOrd + 1
  } else {
    col.primaryKeyOrdinal = 0
  }
  renumberPrimaryKeys()
}

function getAutoIdentityValue(col: DesignerColumn): string {
  if (col.identityKind) return col.identityKind
  if (col.autoIncrement) return 'auto_increment'
  return ''
}

function setAutoIdentityValue(col: DesignerColumn, value: string) {
  if (editLocked.value || col.isGenerated) return
  if (value === 'auto_increment') {
    col.autoIncrement = true
    col.identityKind = ''
  } else if (value === 'always' || value === 'by_default' || value === 'by_default_on_null') {
    col.autoIncrement = false
    col.identityKind = value
  } else {
    col.autoIncrement = false
    col.identityKind = ''
  }
}

function onColumnDefaultInput(col: DesignerColumn, val: string) {
  if (editLocked.value || col.isGenerated) return
  col.defaultExpr = val === '' ? null : val
}

// --- Index Operations ---

function addIndex() {
  if (editLocked.value) return
  if (!draft.value.indexes) draft.value.indexes = []
  const seq = draft.value.indexes.length + 1
  const baseName = (draft.value.table || 'tbl').replace(/\s+/g, '_')
  draft.value.indexes.push({
    originalName: '',
    name: `idx_${baseName}_${seq}`,
    unique: false,
    method: '',
    columns: [],
    isPrimary: false,
    isExpression: false,
    rawCreateSql: '',
    whereClause: '',
  })
}

function removeIndex(index: number) {
  if (editLocked.value || !draft.value.indexes) return
  if (draft.value.indexes[index]?.isPrimary) return
  draft.value.indexes.splice(index, 1)
}

function addColumnToIndex(idxObj: DesignerIndex, colName: string) {
  if (editLocked.value || !colName || idxObj.isPrimary || idxObj.isExpression) return
  if (!idxObj.columns) idxObj.columns = []
  if (!idxObj.columns.includes(colName)) {
    idxObj.columns.push(colName)
    if (idxObj.prefixLengths && idxObj.prefixLengths.length > 0) {
      while (idxObj.prefixLengths.length < idxObj.columns.length - 1) {
        idxObj.prefixLengths.push(0)
      }
      idxObj.prefixLengths.push(0)
    }
  }
}

function removeColumnFromIndex(idxObj: DesignerIndex, colIdx: number) {
  if (editLocked.value || !idxObj.columns || idxObj.isPrimary || idxObj.isExpression) return
  if (colIdx < 0 || colIdx >= idxObj.columns.length) return
  idxObj.columns.splice(colIdx, 1)
  if (idxObj.prefixLengths && idxObj.prefixLengths.length > 0) {
    if (colIdx < idxObj.prefixLengths.length) {
      idxObj.prefixLengths.splice(colIdx, 1)
    }
    if (idxObj.prefixLengths.length === 0) {
      delete idxObj.prefixLengths
    }
  }
}

// --- Foreign Key Operations ---

function addForeignKey() {
  if (editLocked.value) return
  if (!draft.value.foreignKeys) draft.value.foreignKeys = []
  const seq = draft.value.foreignKeys.length + 1
  const baseName = (draft.value.table || 'tbl').replace(/\s+/g, '_')
  draft.value.foreignKeys.push({
    originalName: '',
    name: `fk_${baseName}_${seq}`,
    columns: [],
    refSchema: hasSchemas.value ? props.tab.schema : '',
    refTable: '',
    refColumns: [],
    onUpdate: '',
    onDelete: '',
  })
}

function removeForeignKey(index: number) {
  if (editLocked.value || !draft.value.foreignKeys) return
  const target = draft.value.foreignKeys[index]
  if (target) {
    fkRefColDraft.delete(toRaw(target))
  }
  draft.value.foreignKeys.splice(index, 1)
}

function addLocalColumnToFk(fk: DesignerForeignKey, colName: string) {
  if (editLocked.value || !colName) return
  if (!fk.columns) fk.columns = []
  if (!fk.columns.includes(colName)) {
    fk.columns.push(colName)
  }
}

function removeLocalColumnFromFk(fk: DesignerForeignKey, colIdx: number) {
  if (editLocked.value || !fk.columns) return
  fk.columns.splice(colIdx, 1)
}

const fkRefColDraft = new WeakMap<DesignerForeignKey, string>()
const fkRefColDraftTick = ref(0)

function getFkRefColDraft(fk: DesignerForeignKey): string {
  void fkRefColDraftTick.value
  return fkRefColDraft.get(toRaw(fk)) ?? ''
}

function setFkRefColDraft(fk: DesignerForeignKey, raw: string) {
  fkRefColDraft.set(toRaw(fk), raw)
  fkRefColDraftTick.value++
}

function commitFkRefColDraft(fk: DesignerForeignKey) {
  if (editLocked.value) return
  const key = toRaw(fk)
  const raw = fkRefColDraft.get(key) ?? ''
  if (raw === '') return
  if (!fk.refColumns) fk.refColumns = []
  fk.refColumns.push(raw)
  fkRefColDraft.delete(key)
  fkRefColDraftTick.value++
}

function removeFkRefColumn(fk: DesignerForeignKey, colIdx: number) {
  if (editLocked.value || !fk.refColumns) return
  fk.refColumns.splice(colIdx, 1)
}

// --- Check Constraint Operations ---

function addCheck() {
  if (editLocked.value) return
  if (!draft.value.checks) draft.value.checks = []
  const seq = draft.value.checks.length + 1
  const baseName = (draft.value.table || 'tbl').replace(/\s+/g, '_')
  draft.value.checks.push({
    originalName: '',
    name: `chk_${baseName}_${seq}`,
    expression: '',
  })
}

function removeCheck(index: number) {
  if (editLocked.value || !draft.value.checks) return
  draft.value.checks.splice(index, 1)
}

// --- Load, Preview & Apply ---

async function loadLiveSpec(targetTableOverride?: string): Promise<boolean> {
  // Invalidate any in-flight preview started before this reload so stale plans cannot be installed.
  previewSeq++
  previewLoading.value = false

  const rawTable = targetTableOverride ?? props.tab.table
  if (rawTable.trim() === '') {
    const starter = createStarterSpec()
    originalSpec.value = null
    originalFingerprint.value = ''
    draft.value = starter
    baselineJson.value = serializeEditableDraft(starter)
    plan.value = null
    lastPreviewDraftJson.value = ''
    loadError.value = null
    schemaChangedPrompt.value = ''
    planInvalidatedPrompt.value = ''
    reloadRequiredAfterApply.value = false
    wsStore.setDesignerTabState(props.tab.id, {
      dirty: false,
      staleNotice: '',
      loadedConnEpoch: connStore.getConnectionEpoch(props.tab.connectionId),
    })
    return true
  }
  const tableName = rawTable

  const seq = ++loadSeq
  loadingSpec.value = true
  loadError.value = null
  const startEpoch = connStore.getConnectionEpoch(props.tab.connectionId)

  try {
    const outcome = await runWithSSHChallenges<TableDesignSpec & SaveFeedbackPayload>({
      run: (secret) =>
        secret
          ? api.loadTableDesignWithSSHSecret(
              props.tab.connectionId,
              props.tab.database,
              props.tab.schema,
              tableName,
              secret.secret,
              secret.saveSecret,
            )
          : api.loadTableDesign(props.tab.connectionId, props.tab.database, props.tab.schema, tableName),
      isStillCurrent: () =>
        seq === loadSeq &&
        Boolean(wsStore.findDesignerTab(props.tab.id)) &&
        connStore.getConnectionEpoch(props.tab.connectionId) === startEpoch,
      canRetry: () =>
        seq === loadSeq &&
        Boolean(wsStore.findDesignerTab(props.tab.id)) &&
        connStore.getConnectionEpoch(props.tab.connectionId) === startEpoch,
      onTrustHostKey: (hostPort, algorithm, fingerprint) => api.trustSSHHostKey(hostPort, algorithm, fingerprint),
      onCredentialSaved: () => {
        void connStore.loadConnections()
      },
    })
    if (
      seq !== loadSeq ||
      !wsStore.findDesignerTab(props.tab.id) ||
      connStore.getConnectionEpoch(props.tab.connectionId) !== startEpoch
    ) {
      return false
    }
    if (!outcome.ok) {
      if (outcome.canceled || outcome.aborted) {
        if (reloadRequiredAfterApply.value) {
          planInvalidatedPrompt.value = '变更已生效，但重新加载最新表结构已取消，请点击重新加载后再继续预览或应用'
        }
        return false
      }
      loadError.value = outcome.error ?? {
        code: ErrorCode.ErrInternal,
        message: '加载表结构失败',
        retrySafe: false,
      }
      if (reloadRequiredAfterApply.value) {
        planInvalidatedPrompt.value = '变更已生效，但重新加载最新表结构失败，请先重新加载后再继续预览或应用'
      }
      return false
    }
    const normalized = normalizeSpec(outcome.value, true)
    originalSpec.value = normalizeSpec(outcome.value, true)
    originalFingerprint.value = normalized.fingerprint ?? ''
    draft.value = normalized
    baselineJson.value = serializeEditableDraft(normalized)
    plan.value = null
    lastPreviewDraftJson.value = ''
    previewError.value = null
    applyError.value = null
    schemaChangedPrompt.value = ''
    planInvalidatedPrompt.value = ''
    reloadRequiredAfterApply.value = false
    wsStore.setDesignerTabState(props.tab.id, {
      dirty: false,
      staleNotice: '',
      loadedConnEpoch: startEpoch,
    })
    return true
  } finally {
    if (seq === loadSeq) {
      loadingSpec.value = false
    }
  }
}

async function confirmDiscardDirtyForReload(): Promise<boolean> {
  if (!isDirty.value) return true
  return uiStore.requestConfirm({
    title: props.tab.mode === 'create' ? '重置新建表草稿' : '重新加载数据库表结构',
    message:
      props.tab.mode === 'create'
        ? '当前新建表草稿存在未应用的编辑内容，重置将清空草稿，确认继续吗？'
        : `表「${props.tab.table}」存在未应用的修改草稿，重新加载将丢弃本地草稿并读取最新数据库结构，确认继续吗？`,
    tone: 'warning',
    confirmLabel: '放弃草稿并重新加载',
    cancelLabel: '保留草稿',
  })
}

async function handleReloadClick() {
  if (applying.value || loadingSpec.value || verifyingUnknown.value) return
  if (!(await confirmDiscardDirtyForReload())) return
  const ok = await loadLiveSpec()
  if (ok && props.tab.activeSection === 'sql_preview' && !loadError.value) {
    await loadPreview()
  }
}

async function handleReloadFromPrompt() {
  if (applying.value || loadingSpec.value || verifyingUnknown.value) return
  if (!(await confirmDiscardDirtyForReload())) return
  const ok = await loadLiveSpec()
  if (ok && props.tab.activeSection === 'sql_preview' && !loadError.value) {
    await loadPreview()
  }
}

function reopenLastReport() {
  if (lastReportPayload.value) {
    uiStore.openDdlReportModal(lastReportPayload.value)
  }
}

function reopenUnknownReport() {
  if (unknownOutcomeState.value) {
    uiStore.openDdlReportModal(unknownOutcomeState.value.reportPayload)
  }
}

async function verifyUnknownOutcomeTarget() {
  const curUnknown = unknownOutcomeState.value
  if (
    !curUnknown ||
    verifyingUnknown.value ||
    applying.value ||
    loadingSpec.value ||
    !matchesPhysicalEndpoint(curUnknown.capturedTarget)
  ) {
    return
  }
  verifyingUnknown.value = true
  previewSeq++
  previewLoading.value = false
  const verifyStartEpoch = connStore.getConnectionEpoch(props.tab.connectionId)
  const isStillValid = () =>
    unknownOutcomeState.value === curUnknown &&
    Boolean(wsStore.findDesignerTab(props.tab.id)) &&
    connStore.getConnectionEpoch(props.tab.connectionId) === verifyStartEpoch &&
    matchesPhysicalEndpoint(curUnknown.capturedTarget)

  const inspectOne = (targetTable: string) =>
    runWithSSHChallenges<TableDesignSpec & SaveFeedbackPayload>({
      run: (secret) =>
        secret
          ? api.loadTableDesignWithSSHSecret(
              props.tab.connectionId,
              props.tab.database,
              props.tab.schema,
              targetTable,
              secret.secret,
              secret.saveSecret,
            )
          : api.loadTableDesign(props.tab.connectionId, props.tab.database, props.tab.schema, targetTable),
      isStillCurrent: isStillValid,
      canRetry: isStillValid,
      onTrustHostKey: (hostPort, algorithm, fingerprint) => api.trustSSHHostKey(hostPort, algorithm, fingerprint),
      onCredentialSaved: () => {
        void connStore.loadConnections()
      },
    })

  try {
    const primaryTarget = curUnknown.attemptedTable || curUnknown.originalTable
    if (primaryTarget.trim() === '') {
      curUnknown.inspected = false
      curUnknown.inspectMessage = '缺少目标表名，无法自动核实数据库现状，恢复锁仍保持生效。'
      return
    }
    let inspectedTarget = primaryTarget
    let outcome = await inspectOne(primaryTarget)
    if (!isStillValid()) return

    // If an ALTER rename target is missing, also inspect the original table name.
    if (
      !outcome.ok &&
      outcome.error?.code === ErrorCode.ErrNotFound &&
      curUnknown.mode === 'alter' &&
      curUnknown.originalTable &&
      curUnknown.originalTable !== primaryTarget
    ) {
      const fallback = await inspectOne(curUnknown.originalTable)
      if (!isStillValid()) return
      if (fallback.ok) {
        outcome = fallback
        inspectedTarget = curUnknown.originalTable
      } else if (fallback.canceled || fallback.aborted) {
        curUnknown.inspected = false
        curUnknown.tableMissingConfirmed = false
        curUnknown.inspectMessage = `已取消原表「${curUnknown.originalTable}」回退核实，恢复锁仍保持生效，请重试核实后再解除锁定。`
        return
      } else if (fallback.error?.code === ErrorCode.ErrNotFound) {
        curUnknown.inspected = true
        curUnknown.verifiedConnEpoch = verifyStartEpoch
        curUnknown.tableMissingConfirmed = true
        wsStore.setDesignerTabState(props.tab.id, {
          staleNotice: '',
          loadedConnEpoch: verifyStartEpoch,
        })
        curUnknown.inspectMessage = `核实结果：数据库中未找到目标表「${primaryTarget}」及原表「${curUnknown.originalTable}」，请手动核实对象状态后再决定下一步操作。`
        return
      } else {
        curUnknown.inspected = false
        curUnknown.tableMissingConfirmed = false
        curUnknown.inspectMessage = `未找到目标表「${primaryTarget}」，回退核实原表「${curUnknown.originalTable}」失败：${fallback.error?.message || '未知错误'}。恢复锁仍保持生效，请修复后重试核实。`
        return
      }
    }

    if (outcome.ok) {
      const spec = normalizeSpec(outcome.value, true)
      const resolvedTable = spec.table || inspectedTarget
      originalSpec.value = normalizeSpec(outcome.value, true)
      originalFingerprint.value = spec.fingerprint ?? ''
      draft.value = spec
      baselineJson.value = serializeEditableDraft(spec)
      plan.value = null
      lastPreviewDraftJson.value = ''
      reloadRequiredAfterApply.value = false
      schemaChangedPrompt.value = ''
      planInvalidatedPrompt.value = ''
      wsStore.setDesignerTabState(props.tab.id, {
        mode: 'alter',
        table: resolvedTable,
        title: `设计表: ${resolvedTable}`,
        dirty: false,
        staleNotice: '',
        loadedConnEpoch: verifyStartEpoch,
      })
      curUnknown.inspected = true
      curUnknown.verifiedConnEpoch = verifyStartEpoch
      curUnknown.tableMissingConfirmed = false
      curUnknown.inspectMessage =
        curUnknown.mode === 'create'
          ? `核实结果：目标表「${resolvedTable}」已存在于数据库并已载入最新结构，请对照执行报告核实后解除锁定。`
          : `核实结果：已读取表「${resolvedTable}」的最新数据库结构，请对照执行报告核实实际生效状态后解除锁定。`
      return
    }

    if (outcome.canceled || outcome.aborted) return

    if (outcome.error?.code === ErrorCode.ErrNotFound) {
      curUnknown.inspected = true
      curUnknown.verifiedConnEpoch = verifyStartEpoch
      curUnknown.tableMissingConfirmed = true
      wsStore.setDesignerTabState(props.tab.id, {
        staleNotice: '',
        loadedConnEpoch: verifyStartEpoch,
      })
      curUnknown.inspectMessage =
        curUnknown.mode === 'create'
          ? `核实结果：数据库中未找到表「${primaryTarget}」(建表可能未生效)，原新建表草稿已保留，确认后可解除锁定。`
          : `核实结果：数据库中未找到表「${primaryTarget}」，请手动核实表名或对象状态后再决定下一步操作。`
      return
    }

    curUnknown.inspected = false
    curUnknown.tableMissingConfirmed = false
    curUnknown.inspectMessage = `核实失败：${outcome.error?.message || '未知错误'}。恢复锁仍保持生效，请修复后重试核实。`
  } finally {
    verifyingUnknown.value = false
  }
}

function acknowledgeUnknownOutcome() {
  if (!canAcknowledgeUnknown.value) return
  unknownOutcomeState.value = null
}

function buildPlanDraftPayload(): TableDesignSpec {
  // Preserve existing items' originalName populated by loadLiveSpec without backfilling newly added items.
  const cloned = normalizeSpec(draft.value, false)
  cloned.database = props.tab.database
  cloned.schema = props.tab.schema
  cloned.dialect = dialect.value
  if (cloned.columns) {
    for (const col of cloned.columns) {
      if (!col.primaryKey) {
        delete col.primaryKeyDesc
        delete col.primaryKeyTableLevel
      }
    }
  }
  if (cloned.foreignKeys) {
    for (const fk of cloned.foreignKeys) {
      if (isOracle.value) {
        fk.onUpdate = ''
      }
      const delAction = (fk.onDelete ?? '').trim().toUpperCase()
      if (delAction !== 'SET NULL' && delAction !== 'SET DEFAULT') {
        delete fk.onDeleteColumns
      }
    }
  }
  return cloned
}

async function loadPreview() {
  if (applying.value || loadingSpec.value || verifyingUnknown.value) return
  if (reloadRequiredAfterApply.value || (props.tab.mode === 'alter' && !originalSpec.value)) {
    planInvalidatedPrompt.value = '请先重新加载最新表结构后再刷新 SQL 预览'
    return
  }
  const seq = ++previewSeq
  const startEpoch = connStore.getConnectionEpoch(props.tab.connectionId)
  const requestedMode = props.tab.mode
  const requestedTable = props.tab.table
  const requestedFingerprint = requestedMode === 'alter' ? originalFingerprint.value : ''
  const isPreviewContextStillCurrent = () =>
    seq === previewSeq &&
    Boolean(wsStore.findDesignerTab(props.tab.id)) &&
    connStore.getConnectionEpoch(props.tab.connectionId) === startEpoch &&
    props.tab.mode === requestedMode &&
    props.tab.table === requestedTable &&
    (requestedMode !== 'alter' || originalFingerprint.value === requestedFingerprint)

  previewLoading.value = true
  previewError.value = null
  applyError.value = null
  planInvalidatedPrompt.value = ''
  const draftSnapshotJson = currentDraftJson.value
  const req: TableDesignPlanRequest = {
    connectionId: props.tab.connectionId,
    database: props.tab.database,
    schema: props.tab.schema,
    mode: requestedMode,
    originalTable: requestedMode === 'alter' ? requestedTable : '',
    draft: buildPlanDraftPayload(),
    originalFingerprint: requestedFingerprint,
  }

  try {
    const outcome = await runWithSSHChallenges<TableDesignPlan & SaveFeedbackPayload>({
      run: (secret) =>
        secret
          ? api.previewTableDesignWithSSHSecret(req, secret.secret, secret.saveSecret)
          : api.previewTableDesign(req),
      isStillCurrent: isPreviewContextStillCurrent,
      canRetry: isPreviewContextStillCurrent,
      onTrustHostKey: (hostPort, algorithm, fingerprint) => api.trustSSHHostKey(hostPort, algorithm, fingerprint),
      onCredentialSaved: () => {
        void connStore.loadConnections()
      },
    })
    if (!isPreviewContextStillCurrent()) return
    if (!outcome.ok) {
      if (outcome.canceled || outcome.aborted) return
      const err = outcome.error ?? {
        code: ErrorCode.ErrInternal,
        message: '生成 SQL 预览失败',
        retrySafe: false,
      }
      plan.value = null
      if (err.code === ErrorCode.ErrSchemaChanged) {
        schemaChangedPrompt.value = err.message || '目标表结构已发生变更，请重新加载最新表结构后再预览'
      } else if (err.code === ErrorCode.ErrPlanInvalidated) {
        planInvalidatedPrompt.value = err.message || '连接配置或目标状态已变化，请重新加载或重新预览'
      } else {
        previewError.value = err
      }
      return
    }
    plan.value = outcome.value
    lastPreviewDraftJson.value = draftSnapshotJson
    schemaChangedPrompt.value = ''
    planInvalidatedPrompt.value = ''
    wsStore.setDesignerTabState(props.tab.id, {
      staleNotice: '',
      loadedConnEpoch: startEpoch,
    })
  } finally {
    if (seq === previewSeq) {
      previewLoading.value = false
    }
  }
}

async function copyAllPreviewSql() {
  const steps = plan.value?.steps ?? []
  if (steps.length === 0) return
  const text = steps
    .map((s) => s.sql.trim())
    .filter(Boolean)
    .map((sql) => (sql.endsWith(';') ? sql : `${sql};`))
    .join('\n\n')
  if (text && (await copyToClipboard(text))) {
    uiStore.notify('success', `已复制 ${steps.length} 步迁移 SQL`)
  } else {
    uiStore.notify('warning', '复制失败', '当前环境不支持剪贴板写入')
  }
}

async function handleApplyClick() {
  if (connStore.isPendingTeardown(props.tab.connectionId)) {
    uiStore.notify('warning', '连接正在断开或删除中', '请等待连接操作完成后再应用表结构变更')
    return
  }
  if (applyDisabled.value || !plan.value) return
  if (isProduction.value) {
    typedConfirm.value = ''
    prodConfirmOpen.value = true
    await nextTick()
    prodCancelBtnRef.value?.focus()
    return
  }
  await executeApply('')
}

function closeProdConfirm() {
  if (applying.value) return
  prodConfirmOpen.value = false
  typedConfirm.value = ''
}

async function submitProdConfirm() {
  if (connStore.isPendingTeardown(props.tab.connectionId)) {
    uiStore.notify('warning', '连接正在断开或删除中', '请等待连接操作完成后再应用表结构变更')
    prodConfirmOpen.value = false
    typedConfirm.value = ''
    return
  }
  if (!isProdConfirmValid.value || applying.value) return
  const confirmText = typedConfirm.value
  prodConfirmOpen.value = false
  typedConfirm.value = ''
  await executeApply(confirmText)
}

function buildTargetSummary(curPlan: TableDesignPlan): string {
  const snap = curPlan.targetSnapshot
  const parts: string[] = [conn.value?.name || props.tab.connectionId]
  if (snap?.filePath) {
    parts.push(snap.filePath)
  } else if (snap?.host) {
    parts.push(snap.port ? `${snap.host}:${snap.port}` : snap.host)
  }
  if (props.tab.database) parts.push(props.tab.database)
  if (props.tab.schema) parts.push(props.tab.schema)
  const tbl = draft.value.table.trim() === '' ? props.tab.table : draft.value.table
  if (tbl) parts.push(tbl)
  return parts.join(' · ')
}

async function executeApply(confirmText: string) {
  if (connStore.isPendingTeardown(props.tab.connectionId)) {
    uiStore.notify('warning', '连接正在断开或删除中', '请等待连接操作完成后再应用表结构变更')
    return
  }
  const curPlan = plan.value
  if (!curPlan || applyDisabled.value) return
  applying.value = true
  applyError.value = null
  wsStore.setDesignerTabState(props.tab.id, { applying: true })

  const appliedMode = props.tab.mode
  const originalTable = appliedMode === 'alter' ? props.tab.table : ''
  const targetTableName = draft.value.table.trim() === '' ? originalTable : draft.value.table
  const capturedEpoch = connStore.getConnectionEpoch(props.tab.connectionId)
  const capturedTarget = captureExecutionTarget(curPlan, capturedEpoch)
  const appliedTargetSummary = buildTargetSummary(curPlan)
  const req: ApplyTableDesignRequest = {
    connectionId: props.tab.connectionId,
    database: props.tab.database,
    schema: props.tab.schema,
    mode: appliedMode,
    originalTable,
    draft: buildPlanDraftPayload(),
    originalFingerprint: appliedMode === 'alter' ? (curPlan.originalFingerprint || originalFingerprint.value) : '',
    targetSnapshot: curPlan.targetSnapshot,
    confirmText: confirmText || undefined,
  }

  try {
    const outcome = await runWithSSHChallenges<MigrationReport>({
      run: (secret) =>
        secret
          ? api.applyTableDesignWithSSHSecret(req, secret.secret, secret.saveSecret)
          : api.applyTableDesign(req),
      isStillCurrent: () => Boolean(wsStore.findDesignerTab(props.tab.id)),
      onTrustHostKey: (hostPort, algorithm, fingerprint) => api.trustSSHHostKey(hostPort, algorithm, fingerprint),
      onCredentialSaved: () => {
        void connStore.loadConnections()
      },
    })
    if (!wsStore.findDesignerTab(props.tab.id)) return
    if (!outcome.ok) {
      if (outcome.canceled || outcome.aborted) return
      const err = outcome.error ?? {
        code: ErrorCode.ErrInternal,
        message: '执行表结构变更失败',
        retrySafe: false,
      }
      if (err.code === ErrorCode.ErrSchemaChanged) {
        schemaChangedPrompt.value =
          err.message || '执行前检测到表结构已被其他会话修改，未执行变更，请重新加载最新表结构后再预览'
        plan.value = null
        uiStore.notify('warning', '表结构已变化', schemaChangedPrompt.value)
      } else if (err.code === ErrorCode.ErrPlanInvalidated) {
        planInvalidatedPrompt.value =
          err.message || '连接配置或目标状态已变化，旧执行计划已失效，请重新加载或重新预览后再应用'
        plan.value = null
        uiStore.notify('warning', '执行计划已失效', planInvalidatedPrompt.value)
      } else {
        applyError.value = err
        uiStore.notify('error', '应用表结构变更失败', err.message)
      }
      return
    }

    const report = outcome.value
    const targetStillMatches = matchesExecutionTarget(capturedTarget)
    if (targetStillMatches) {
      void wsStore.applyTableDesignResult(props.tab.connectionId, props.tab.database, props.tab.schema, {
        originalTable,
        newTable: targetTableName,
        report,
      })
    }

    const reportPayload: DDLReportModalState = {
      connectionId: props.tab.connectionId,
      database: props.tab.database,
      schema: props.tab.schema,
      report,
      targetSnapshot: curPlan.targetSnapshot,
      connEpoch: capturedEpoch,
      targetSummary: appliedTargetSummary,
    }
    lastReportPayload.value = reportPayload
    uiStore.openDdlReportModal(reportPayload)

    if (report.overallStatus === 'succeeded') {
      // Immediately invalidate consumed plan BEFORE transitioning mode or reloading live table spec.
      plan.value = null
      lastPreviewDraftJson.value = ''
      reloadRequiredAfterApply.value = true
      if (!targetStillMatches) {
        // Execution target changed while Apply was in flight (e.g. Host A -> Host B):
        // retain the original target's report, skip auto-reloading from the new target and skip
        // overwriting baselineJson, and keep the explicit reload gate active.
        planInvalidatedPrompt.value =
          '变更已在原执行目标应用成功，但执行期间连接目标已变化，已跳过自动重载；请核对目标后显式重新加载最新表结构。'
      } else {
        baselineJson.value = currentDraftJson.value
        const nextTable = targetTableName
        wsStore.setDesignerTabState(props.tab.id, {
          mode: 'alter',
          table: nextTable,
          title: `设计表: ${nextTable}`,
          dirty: false,
        })
        await loadLiveSpec(nextTable)
      }
    } else if (report.overallStatus === 'partial_applied') {
      plan.value = null
      lastPreviewDraftJson.value = ''
      planInvalidatedPrompt.value = '部分步骤已生效，请重新加载数据库最新表结构以查看当前状态'
    } else if (report.overallStatus === 'outcome_unknown' || report.requireInspectDdl) {
      plan.value = null
      lastPreviewDraftJson.value = ''
      unknownOutcomeState.value = {
        mode: appliedMode,
        attemptedTable: targetTableName,
        originalTable,
        targetSummary: reportPayload.targetSummary,
        capturedTarget,
        reportPayload,
        inspected: false,
        verifiedConnEpoch: -1,
        inspectMessage: '',
        tableMissingConfirmed: false,
      }
    }
  } catch (err) {
    const appErr = parseAppError(err)
    applyError.value = appErr
    uiStore.notify('error', '应用表结构变更失败', appErr.message)
  } finally {
    applying.value = false
    wsStore.setDesignerTabState(props.tab.id, { applying: false })
  }
}

watch(
  isConnEpochStale,
  (stale) => {
    if (stale) {
      plan.value = null
    }
  },
)

function onWindowKeydown(ev: KeyboardEvent) {
  if (ev.key === 'Escape' && prodConfirmOpen.value) {
    ev.preventDefault()
    ev.stopPropagation()
    closeProdConfirm()
  }
}

onMounted(() => {
  window.addEventListener('keydown', onWindowKeydown, true)
  if (props.tab.mode === 'alter' && props.tab.table) {
    void loadLiveSpec()
  } else {
    const starter = createStarterSpec()
    draft.value = starter
    baselineJson.value = serializeEditableDraft(starter)
  }
})

onBeforeUnmount(() => {
  window.removeEventListener('keydown', onWindowKeydown, true)
})
</script>

<template>
  <div data-testid="table-designer-view" class="flex flex-col flex-1 min-h-0 overflow-hidden bg-canvas">
    <!-- Top Header Toolbar -->
    <div class="px-4 py-2.5 border-b border-border bg-surface flex flex-wrap items-center justify-between gap-3 shrink-0">
      <div class="flex flex-wrap items-center gap-2 min-w-0">
        <span
          class="w-2.5 h-2.5 rounded-full shrink-0"
          :style="{ background: envColorHex(conn?.envColor) }"
        />
        <Wrench class="w-4 h-4 shrink-0 text-warning" />
        <span
          data-testid="designer-mode-badge"
          class="px-2 py-0.5 rounded-full text-[11px] font-semibold shrink-0"
          :class="tab.mode === 'create' ? 'bg-accent-soft text-accent-text' : 'bg-subtle text-ink-secondary'"
        >
          {{ tab.mode === 'create' ? '新建表' : '设计表' }}
        </span>

        <input
          v-model="draft.table"
          data-testid="designer-table-name-input"
          type="text"
          class="input-field input-field-sm w-48 font-mono-tabular font-semibold"
          placeholder="输入表名..."
          :disabled="editLocked"
        />

        <span class="text-xs text-ink-muted truncate">
          {{ engineLabel(dialect) }}
          <template v-if="conn"> · {{ conn.name }}</template>
          <template v-if="tab.database"> · {{ tab.database }}</template>
          <template v-if="tab.schema"> · {{ tab.schema }}</template>
        </span>

        <span
          v-if="isReadOnly"
          data-testid="designer-readonly-badge"
          class="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] font-medium bg-warning-soft text-warning shrink-0"
          title="只读连接：可完整浏览 6 个页签并预览 SQL，已禁用 [应用变更]"
        >
          <Shield class="w-3 h-3" />
          只读检查模式
        </span>

        <span
          v-if="isDirty"
          data-testid="designer-dirty-badge"
          class="px-2 py-0.5 rounded-full text-[11px] font-medium bg-warning-soft text-warning shrink-0"
        >
          有未应用修改
        </span>
      </div>

      <div class="flex items-center gap-1.5 shrink-0">
        <button
          v-if="lastReportPayload"
          type="button"
          data-testid="designer-reopen-report-btn"
          class="btn btn-sm"
          title="重新打开本标签最近一次表结构变更执行报告"
          @click="reopenLastReport"
        >
          <ListChecks class="w-3.5 h-3.5" />
          查看上次执行报告
        </button>

        <button
          type="button"
          data-testid="designer-reload-btn"
          class="btn btn-sm"
          :disabled="editLocked"
          :title="tab.mode === 'create' ? '重置新建表草稿' : '重新从数据库加载最新表结构'"
          @click="handleReloadClick"
        >
          <RefreshCw class="w-3.5 h-3.5" :class="loadingSpec ? 'animate-spin' : ''" />
          {{ tab.mode === 'create' ? '重置草稿' : '重新加载' }}
        </button>

        <button
          type="button"
          data-testid="designer-goto-preview-btn"
          class="btn btn-primary btn-sm"
          :disabled="editLocked"
          @click="switchSection('sql_preview')"
        >
          <Code2 class="w-3.5 h-3.5" />
          SQL 预览
        </button>
      </div>
    </div>

    <!-- Priority Banner: Persistent Outcome Unknown Recovery Gate -->
    <div
      v-if="unknownOutcomeState"
      data-testid="designer-unknown-outcome-banner"
      class="px-4 py-3 border-b border-danger bg-danger-soft text-danger flex flex-wrap items-start justify-between gap-3 text-xs shrink-0"
    >
      <div class="flex items-start gap-2 min-w-0 flex-1">
        <AlertOctagon class="w-4 h-4 shrink-0 mt-0.5" />
        <div class="space-y-1 min-w-0">
          <div class="font-semibold text-[13px]">
            上次对「{{ unknownOutcomeState.attemptedTable || unknownOutcomeState.originalTable || tab.table }}」的结构变更结果未知，已锁定再次应用 (切勿直接重试)
          </div>
          <p class="m-0 font-mono-tabular text-[11px] opacity-90 break-all">
            原执行目标：{{ unknownOutcomeState.targetSummary }}
          </p>
          <p v-if="!isUnknownEndpointMatching" data-testid="designer-unknown-target-mismatch-msg" class="m-0 font-medium">
            当前连接或目标快照已与原执行目标不一致，禁止自动核实或解除原目标锁定；请核实原目标后关闭并重新打开设计器。
          </p>
          <p
            v-else-if="unknownOutcomeState.inspectMessage"
            data-testid="designer-unknown-inspect-msg"
            class="m-0 font-medium"
          >
            {{ unknownOutcomeState.inspectMessage }}
          </p>
          <p
            v-else-if="isUnknownReconnectedSameEndpoint"
            data-testid="designer-unknown-reconnected-msg"
            class="m-0 font-medium"
          >
            连接已断开或重连至同一目标端点 (未切换目标配置)；请点击「复核同端点并核实表现状」重新核查目标表实际结构后再解除锁定。
          </p>
          <p v-else class="m-0">
            请先查看执行报告并点击「核实目标表现状」检查数据库实际结构，确认现状后再显式解除锁定。
          </p>
        </div>
      </div>
      <div class="flex flex-wrap items-center gap-1.5 shrink-0">
        <button
          type="button"
          data-testid="designer-unknown-view-report-btn"
          class="btn btn-sm"
          @click="reopenUnknownReport"
        >
          查看执行报告
        </button>
        <button
          v-if="isUnknownEndpointMatching"
          type="button"
          data-testid="designer-unknown-verify-btn"
          class="btn btn-sm"
          :disabled="verifyingUnknown || applying || loadingSpec"
          @click="verifyUnknownOutcomeTarget"
        >
          <Loader2 v-if="verifyingUnknown" class="w-3.5 h-3.5 animate-spin" />
          <RefreshCw v-else class="w-3.5 h-3.5" />
          {{ isUnknownReconnectedSameEndpoint ? '复核同端点并核实表现状' : '核实目标表现状' }}
        </button>
        <button
          type="button"
          data-testid="designer-unknown-ack-btn"
          class="btn btn-danger btn-sm"
          :disabled="!canAcknowledgeUnknown || verifyingUnknown || applying"
          :title="
            !isUnknownEndpointMatching
              ? '当前连接或目标已与原执行目标不一致，禁止解除原目标锁定'
              : !canAcknowledgeUnknown
                ? '请先在当前连接上完成「核实目标表现状」后再解除锁定'
                : '确认已核实数据库现状并解除应用锁定'
          "
          @click="acknowledgeUnknownOutcome"
        >
          我已核实，解除锁定
        </button>
      </div>
    </div>

    <!-- Global Status Banners -->
    <div
      v-if="schemaChangedPrompt || planInvalidatedPrompt || tab.staleNotice || isConnEpochStale"
      data-testid="designer-schema-changed-banner"
      class="px-4 py-2 border-b border-warning bg-warning-soft text-warning flex flex-wrap items-center justify-between gap-2 text-xs shrink-0"
    >
      <div class="flex items-center gap-2 min-w-0">
        <AlertTriangle class="w-4 h-4 shrink-0" />
        <span class="font-medium">
          {{
            schemaChangedPrompt ||
            planInvalidatedPrompt ||
            tab.staleNotice ||
            '连接配置或状态已变化，请重新加载最新表结构后再预览并应用。'
          }}
        </span>
      </div>
      <button
        type="button"
        data-testid="designer-reload-live-btn"
        class="btn btn-sm shrink-0"
        :disabled="editLocked"
        @click="handleReloadFromPrompt"
      >
        <RefreshCw class="w-3.5 h-3.5" :class="loadingSpec ? 'animate-spin' : ''" />
        重新加载最新表结构
      </button>
    </div>

    <div
      v-if="loadError"
      data-testid="designer-load-error"
      class="px-4 py-2.5 border-b border-danger bg-danger-soft text-danger flex flex-wrap items-center justify-between gap-2 text-xs shrink-0"
    >
      <div class="flex items-center gap-2 min-w-0">
        <AlertOctagon class="w-4 h-4 shrink-0" />
        <span>加载表结构失败：{{ loadError.message }}</span>
      </div>
      <button
        type="button"
        data-testid="designer-load-error-retry-btn"
        class="btn btn-sm shrink-0"
        :disabled="editLocked"
        @click="handleReloadClick"
      >
        <RefreshCw class="w-3.5 h-3.5" />
        重试
      </button>
    </div>

    <div
      v-if="originalSpec && (originalSpec.unsupportedReasons ?? []).length > 0"
      data-testid="designer-spec-unsupported-banner"
      class="px-4 py-2 border-b border-warning bg-warning-soft/70 text-warning text-xs shrink-0 space-y-1"
    >
      <div class="font-semibold flex items-center gap-1.5">
        <AlertTriangle class="w-3.5 h-3.5 shrink-0" />
        <span>当前表包含设计器受限特性：</span>
      </div>
      <ul class="m-0 pl-5 space-y-0.5">
        <li v-for="(reason, rIdx) in originalSpec.unsupportedReasons" :key="rIdx">{{ reason }}</li>
      </ul>
    </div>

    <!-- 6-Tab Navigation Bar -->
    <div
      role="tablist"
      aria-label="表设计器页签"
      class="px-4 py-1.5 border-b border-border bg-surface/60 flex items-center gap-1 overflow-x-auto shrink-0 select-none"
    >
      <button
        v-for="item in designerTabs"
        :key="item.id"
        :id="`designer-tab-${tab.id}-${item.id}`"
        type="button"
        role="tab"
        :aria-selected="tab.activeSection === item.id"
        :data-testid="`designer-tab-${item.id}`"
        class="px-3 py-1.5 rounded-md text-xs font-medium border-0 cursor-pointer transition-colors flex items-center gap-1.5 shrink-0"
        :class="
          tab.activeSection === item.id
            ? 'bg-accent-soft text-accent-text'
            : 'bg-transparent text-ink-secondary hover:bg-subtle'
        "
        @click="switchSection(item.id)"
      >
        <Table2 v-if="item.id === 'columns'" class="w-3.5 h-3.5" />
        <KeyRound v-else-if="item.id === 'indexes'" class="w-3.5 h-3.5" />
        <Link2 v-else-if="item.id === 'foreign_keys'" class="w-3.5 h-3.5" />
        <ListChecks v-else-if="item.id === 'checks'" class="w-3.5 h-3.5" />
        <Settings2 v-else-if="item.id === 'options'" class="w-3.5 h-3.5" />
        <Code2 v-else class="w-3.5 h-3.5" />
        <span>{{ item.label }}</span>
        <span
          v-if="item.badge !== undefined"
          class="font-mono-tabular text-[11px] px-1.5 py-0.2 rounded-full bg-canvas/80 text-ink-secondary"
        >
          {{ item.badge }}
        </span>
      </button>
    </div>

    <!-- Loading Overlay for initial Alter inspection -->
    <div v-if="loadingSpec && !originalSpec" class="flex-1 flex items-center justify-center gap-2 text-xs text-ink-muted">
      <Loader2 class="w-4 h-4 animate-spin text-accent" />
      <span>正在读取表「{{ tab.table }}」的列、索引、约束、触发器与依赖视图...</span>
    </div>

    <!-- Tab Body -->
    <div v-else class="flex-1 min-h-0 overflow-y-auto p-4">
      <!-- ==================== TAB 1: 列 (columns) ==================== -->
      <div v-if="tab.activeSection === 'columns'" data-testid="designer-panel-columns" class="space-y-3">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="flex items-center gap-2">
            <button
              type="button"
              data-testid="designer-add-column-btn"
              class="btn btn-sm btn-primary"
              :disabled="editLocked"
              @click="addColumn"
            >
              <Plus class="w-3.5 h-3.5" />
              新增列
            </button>
            <span class="text-xs text-ink-muted">
              支持方言类型预设或自由输入；生成列仅作只读展示。
            </span>
          </div>
          <span v-if="primaryKeyCount > 1" class="text-[11px] text-ink-secondary">
            复合主键：共 {{ primaryKeyCount }} 列
          </span>
        </div>

        <datalist :id="`designer-type-presets-${tab.id}`">
          <option v-for="t in typePresets" :key="t" :value="t" />
        </datalist>

        <div class="rounded-lg border border-border overflow-x-auto bg-surface/40">
          <table class="w-full border-collapse text-xs">
            <thead>
              <tr class="border-b border-border bg-subtle/70 text-ink-muted text-[11px] text-left">
                <th class="px-2 py-2 w-16">顺序</th>
                <th class="px-2 py-2 min-w-[150px]">列名</th>
                <th class="px-2 py-2 min-w-[160px]">数据类型</th>
                <th class="px-2 py-2 w-14 text-center">可空</th>
                <th class="px-2 py-2 w-16 text-center">主键</th>
                <th class="px-2 py-2 min-w-[155px]">自增 / Identity</th>
                <th class="px-2 py-2 min-w-[150px]">默认值 (SQL 表达式)</th>
                <th class="px-2 py-2 min-w-[140px]">注释</th>
                <th class="px-2 py-2 w-12 text-center">操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="columns.length === 0">
                <td colspan="9" class="px-4 py-8 text-center text-ink-muted">
                  暂无列定义，点击上方「新增列」添加第一列
                </td>
              </tr>
              <tr
                v-for="(col, idx) in columns"
                :key="idx"
                data-testid="designer-col-row"
                :data-generated="col.isGenerated ? 'true' : 'false'"
                class="border-b border-border/60 transition-colors"
                :class="col.isGenerated ? 'bg-subtle/50 text-ink-muted' : 'hover:bg-subtle/30'"
              >
                <td class="px-2 py-1.5">
                  <div class="flex items-center gap-0.5">
                    <button
                      type="button"
                      :data-testid="`designer-col-up-${idx}`"
                      class="btn btn-ghost btn-icon-xs"
                      :disabled="idx === 0 || col.isGenerated || editLocked"
                      title="上移列"
                      @click="moveColumn(idx, -1)"
                    >
                      <ArrowUp class="w-3 h-3" />
                    </button>
                    <button
                      type="button"
                      :data-testid="`designer-col-down-${idx}`"
                      class="btn btn-ghost btn-icon-xs"
                      :disabled="idx === columns.length - 1 || col.isGenerated || editLocked"
                      title="下移列"
                      @click="moveColumn(idx, 1)"
                    >
                      <ArrowDown class="w-3 h-3" />
                    </button>
                  </div>
                </td>

                <td class="px-2 py-1.5">
                  <div class="space-y-1">
                    <input
                      v-model="col.name"
                      :data-testid="`designer-col-name-${idx}`"
                      type="text"
                      class="input-field input-field-sm w-full font-mono-tabular"
                      placeholder="列名"
                      :disabled="col.isGenerated || editLocked"
                      :title="col.isGenerated ? '生成列为只读，暂不支持编辑' : ''"
                    />
                    <div class="flex flex-wrap items-center gap-1">
                      <span
                        v-if="col.originalName && col.name !== col.originalName"
                        class="text-[10px] px-1.5 py-0.2 rounded bg-accent-soft text-accent-text font-mono-tabular"
                      >
                        原名: {{ col.originalName }}
                      </span>
                      <span
                        v-if="col.isGenerated"
                        :data-testid="`designer-col-generated-badge-${idx}`"
                        class="inline-flex items-center gap-1 text-[10px] px-1.5 py-0.2 rounded bg-warning-soft text-warning font-medium"
                        :title="`生成表达式: ${col.generatedExpr || ''}`"
                      >
                        <Lock class="w-2.5 h-2.5" />
                        生成列 ({{ col.generatedStored ? 'STORED' : 'VIRTUAL' }}) 只读
                      </span>
                    </div>
                  </div>
                </td>

                <td class="px-2 py-1.5">
                  <div class="space-y-1">
                    <input
                      v-model="col.dataType"
                      :data-testid="`designer-col-type-${idx}`"
                      :list="`designer-type-presets-${tab.id}`"
                      type="text"
                      class="input-field input-field-sm w-full font-mono-tabular"
                      placeholder="如 VARCHAR(255)"
                      :disabled="col.isGenerated || editLocked"
                    />
                    <div
                      v-if="col.isGenerated && col.generatedExpr"
                      class="text-[10px] font-mono-tabular text-ink-muted truncate max-w-[200px]"
                      :title="col.generatedExpr"
                    >
                      AS ({{ col.generatedExpr }})
                    </div>
                  </div>
                </td>

                <td class="px-2 py-1.5 text-center">
                  <input
                    v-model="col.nullable"
                    :data-testid="`designer-col-nullable-${idx}`"
                    type="checkbox"
                    :disabled="col.isGenerated || col.primaryKey || editLocked"
                    :title="col.primaryKey ? '主键列不可为空' : '允许 NULL'"
                  />
                </td>

                <td class="px-2 py-1.5 text-center">
                  <label class="inline-flex items-center justify-center gap-0.5 cursor-pointer">
                    <input
                      :data-testid="`designer-col-pk-${idx}`"
                      type="checkbox"
                      :checked="col.primaryKey"
                      :disabled="col.isGenerated || editLocked"
                      @change="toggleColumnPrimaryKey(col, ($event.target as HTMLInputElement).checked)"
                    />
                    <span
                      v-if="col.primaryKey && primaryKeyCount > 1"
                      class="text-[10px] font-mono-tabular text-accent-text font-semibold"
                    >
                      #{{ col.primaryKeyOrdinal }}
                    </span>
                  </label>
                </td>

                <td class="px-2 py-1.5">
                  <select
                    :data-testid="`designer-col-auto-${idx}`"
                    :value="getAutoIdentityValue(col)"
                    class="input-field select-sm w-full font-mono-tabular"
                    :disabled="col.isGenerated || editLocked"
                    @change="setAutoIdentityValue(col, ($event.target as HTMLSelectElement).value)"
                  >
                    <option v-for="opt in autoIdentityOptions" :key="opt.value" :value="opt.value">
                      {{ opt.label }}
                    </option>
                  </select>
                </td>

                <td class="px-2 py-1.5">
                  <input
                    :data-testid="`designer-col-default-${idx}`"
                    type="text"
                    class="input-field input-field-sm w-full font-mono-tabular"
                    :value="col.defaultExpr ?? ''"
                    placeholder="无默认 (如 0 / 'ok')"
                    :disabled="col.isGenerated || editLocked"
                    @input="onColumnDefaultInput(col, ($event.target as HTMLInputElement).value)"
                  />
                </td>

                <td class="px-2 py-1.5">
                  <input
                    v-model="col.comment"
                    :data-testid="`designer-col-comment-${idx}`"
                    type="text"
                    class="input-field input-field-sm w-full"
                    :placeholder="isSQLite ? 'SQLite 不支持列注释' : '列注释'"
                    :disabled="col.isGenerated || isSQLite || editLocked"
                    :title="isSQLite ? 'SQLite 不支持列注释' : ''"
                  />
                </td>

                <td class="px-2 py-1.5 text-center">
                  <button
                    type="button"
                    :data-testid="`designer-col-remove-${idx}`"
                    class="btn btn-ghost btn-icon-xs text-danger"
                    :disabled="col.isGenerated || editLocked"
                    :title="col.isGenerated ? '生成列暂不支持移除' : '删除该列'"
                    @click="removeColumn(idx)"
                  >
                    <Trash2 class="w-3.5 h-3.5" />
                  </button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- ==================== TAB 2: 索引 (indexes) ==================== -->
      <div v-else-if="tab.activeSection === 'indexes'" data-testid="designer-panel-indexes" class="space-y-3">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="flex items-center gap-2">
            <button
              type="button"
              data-testid="designer-add-index-btn"
              class="btn btn-sm btn-primary"
              :disabled="editLocked"
              @click="addIndex"
            >
              <Plus class="w-3.5 h-3.5" />
              新增索引
            </button>
            <span class="text-xs text-ink-muted">
              管理独立二级索引与唯一索引；主键请在「列」页签中勾选维护。
            </span>
          </div>
        </div>

        <div class="rounded-lg border border-border overflow-x-auto bg-surface/40">
          <table class="w-full border-collapse text-xs">
            <thead>
              <tr class="border-b border-border bg-subtle/70 text-ink-muted text-[11px] text-left">
                <th class="px-2.5 py-2 min-w-[180px]">索引名称</th>
                <th class="px-2.5 py-2 w-20 text-center">UNIQUE</th>
                <th class="px-2.5 py-2 min-w-[260px]">索引列 (按顺序)</th>
                <th class="px-2.5 py-2 min-w-[140px]">索引方法</th>
                <th v-if="isPostgres || isSQLite" class="px-2.5 py-2 min-w-[160px]">WHERE 过滤 (可选)</th>
                <th class="px-2.5 py-2 w-12 text-center">操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="indexes.length === 0">
                <td :colspan="isPostgres || isSQLite ? 6 : 5" class="px-4 py-8 text-center text-ink-muted">
                  暂无索引定义，点击上方「新增索引」添加
                </td>
              </tr>
              <tr
                v-for="(idxObj, i) in indexes"
                :key="i"
                data-testid="designer-index-row"
                class="border-b border-border/60"
                :class="idxObj.isPrimary || idxObj.isExpression ? 'bg-subtle/50 text-ink-muted' : 'hover:bg-subtle/30'"
              >
                <td class="px-2.5 py-2">
                  <div class="space-y-1">
                    <input
                      v-model="idxObj.name"
                      :data-testid="`designer-idx-name-${i}`"
                      type="text"
                      class="input-field input-field-sm w-full font-mono-tabular"
                      placeholder="idx_name"
                      :disabled="idxObj.isPrimary || idxObj.isExpression || editLocked"
                    />
                    <div class="flex flex-wrap gap-1">
                      <span
                        v-if="idxObj.isPrimary"
                        class="text-[10px] px-1.5 py-0.2 rounded bg-accent-soft text-accent-text"
                      >
                        主键索引 (只读)
                      </span>
                      <span
                        v-if="idxObj.isExpression"
                        class="text-[10px] px-1.5 py-0.2 rounded bg-warning-soft text-warning"
                        :title="idxObj.rawCreateSql"
                      >
                        表达式索引 (只读)
                      </span>
                    </div>
                  </div>
                </td>

                <td class="px-2.5 py-2 text-center">
                  <input
                    v-model="idxObj.unique"
                    :data-testid="`designer-idx-unique-${i}`"
                    type="checkbox"
                    :disabled="idxObj.isPrimary || idxObj.isExpression || editLocked"
                  />
                </td>

                <td class="px-2.5 py-2">
                  <div :data-testid="`designer-idx-cols-${i}`" class="flex flex-wrap items-center gap-1">
                    <span
                      v-for="(colName, cIdx) in idxObj.columns ?? []"
                      :key="`${colName}-${cIdx}`"
                      class="inline-flex items-center gap-1 px-1.5 py-0.5 rounded bg-accent-soft text-accent-text font-mono-tabular text-[11px]"
                    >
                      <span>{{ colName }}</span>
                      <button
                        v-if="!idxObj.isPrimary && !idxObj.isExpression"
                        type="button"
                        :data-testid="`designer-idx-col-remove-${i}-${cIdx}`"
                        class="border-0 bg-transparent p-0 text-inherit cursor-pointer hover:opacity-75 disabled:opacity-40 disabled:cursor-not-allowed"
                        :disabled="editLocked"
                        title="移除此列"
                        @click="removeColumnFromIndex(idxObj, cIdx)"
                      >
                        <X class="w-3 h-3" />
                      </button>
                    </span>

                    <select
                      v-if="!idxObj.isPrimary && !idxObj.isExpression"
                      :data-testid="`designer-idx-add-col-${i}`"
                      class="input-field select-xs font-mono-tabular min-w-[110px]"
                      :disabled="editLocked"
                      value=""
                      @change="
                        addColumnToIndex(idxObj, ($event.target as HTMLSelectElement).value);
                        ($event.target as HTMLSelectElement).value = ''
                      "
                    >
                      <option value="">+ 添加列...</option>
                      <option
                        v-for="c in columns"
                        :key="c.name"
                        :value="c.name"
                        :disabled="!c.name || (idxObj.columns ?? []).includes(c.name)"
                      >
                        {{ c.name }}
                      </option>
                    </select>
                  </div>
                </td>

                <td class="px-2.5 py-2">
                  <select
                    v-model="idxObj.method"
                    :data-testid="`designer-idx-method-${i}`"
                    class="input-field select-sm w-full font-mono-tabular"
                    :disabled="idxObj.isPrimary || idxObj.isExpression || isSQLite || editLocked"
                  >
                    <option v-for="opt in indexMethodOptions" :key="opt.value" :value="opt.value">
                      {{ opt.label }}
                    </option>
                  </select>
                </td>

                <td v-if="isPostgres || isSQLite" class="px-2.5 py-2">
                  <input
                    v-model="idxObj.whereClause"
                    :data-testid="`designer-idx-where-${i}`"
                    type="text"
                    class="input-field input-field-sm w-full font-mono-tabular"
                    placeholder="如 deleted_at IS NULL"
                    :disabled="idxObj.isPrimary || idxObj.isExpression || editLocked"
                  />
                </td>

                <td class="px-2.5 py-2 text-center">
                  <button
                    type="button"
                    :data-testid="`designer-idx-remove-${i}`"
                    class="btn btn-ghost btn-icon-xs text-danger"
                    :disabled="idxObj.isPrimary || editLocked"
                    :title="idxObj.isPrimary ? '主键索引请在「列」页签维护' : '删除索引'"
                    @click="removeIndex(i)"
                  >
                    <Trash2 class="w-3.5 h-3.5" />
                  </button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- ==================== TAB 3: 外键 (foreign_keys) ==================== -->
      <div v-else-if="tab.activeSection === 'foreign_keys'" data-testid="designer-panel-foreign_keys" class="space-y-3">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="flex items-center gap-2">
            <button
              type="button"
              data-testid="designer-add-fk-btn"
              class="btn btn-sm btn-primary"
              :disabled="editLocked"
              @click="addForeignKey"
            >
              <Plus class="w-3.5 h-3.5" />
              新增外键
            </button>
            <span v-if="isOracle" data-testid="designer-oracle-fk-note" class="text-xs text-warning font-medium">
              Oracle 仅支持外键 ON DELETE 动作，ON UPDATE 已按引擎语义禁用。
            </span>
            <span v-else class="text-xs text-ink-muted">
              定义引用父表的外键约束及级联动作。
            </span>
          </div>
        </div>

        <datalist :id="`designer-ref-tables-${tab.id}`">
          <option v-for="tbl in knownTables" :key="tbl" :value="tbl" />
        </datalist>

        <div class="rounded-lg border border-border overflow-x-auto bg-surface/40">
          <table class="w-full border-collapse text-xs">
            <thead>
              <tr class="border-b border-border bg-subtle/70 text-ink-muted text-[11px] text-left">
                <th class="px-2.5 py-2 min-w-[150px]">约束名称</th>
                <th class="px-2.5 py-2 min-w-[180px]">本表列</th>
                <th v-if="hasSchemas" class="px-2.5 py-2 min-w-[110px]">引用 Schema</th>
                <th class="px-2.5 py-2 min-w-[140px]">引用父表</th>
                <th class="px-2.5 py-2 min-w-[200px]">引用父表列 (按顺序精确添加)</th>
                <th class="px-2.5 py-2 min-w-[130px]">ON UPDATE</th>
                <th class="px-2.5 py-2 min-w-[130px]">ON DELETE</th>
                <th class="px-2.5 py-2 w-12 text-center">操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="foreignKeys.length === 0">
                <td :colspan="hasSchemas ? 8 : 7" class="px-4 py-8 text-center text-ink-muted">
                  暂无外键约束，点击上方「新增外键」添加
                </td>
              </tr>
              <tr
                v-for="(fk, idx) in foreignKeys"
                :key="idx"
                data-testid="designer-fk-row"
                class="border-b border-border/60 hover:bg-subtle/30"
              >
                <td class="px-2.5 py-2">
                  <input
                    v-model="fk.name"
                    :data-testid="`designer-fk-name-${idx}`"
                    type="text"
                    class="input-field input-field-sm w-full font-mono-tabular"
                    placeholder="fk_name"
                    :disabled="editLocked"
                  />
                </td>

                <td class="px-2.5 py-2">
                  <div class="flex flex-wrap items-center gap-1">
                    <span
                      v-for="(colName, cIdx) in fk.columns ?? []"
                      :key="`${colName}-${cIdx}`"
                      class="inline-flex items-center gap-1 px-1.5 py-0.5 rounded bg-accent-soft text-accent-text font-mono-tabular text-[11px]"
                    >
                      <span>{{ colName }}</span>
                      <button
                        type="button"
                        :data-testid="`designer-fk-local-col-remove-${idx}-${cIdx}`"
                        class="border-0 bg-transparent p-0 text-inherit cursor-pointer disabled:opacity-40 disabled:cursor-not-allowed"
                        :disabled="editLocked"
                        title="移除本表列"
                        @click="removeLocalColumnFromFk(fk, cIdx)"
                      >
                        <X class="w-3 h-3" />
                      </button>
                    </span>
                    <select
                      :data-testid="`designer-fk-local-col-select-${idx}`"
                      class="input-field select-xs font-mono-tabular min-w-[100px]"
                      :disabled="editLocked"
                      value=""
                      @change="
                        addLocalColumnToFk(fk, ($event.target as HTMLSelectElement).value);
                        ($event.target as HTMLSelectElement).value = ''
                      "
                    >
                      <option value="">+ 选择列...</option>
                      <option
                        v-for="c in columns"
                        :key="c.name"
                        :value="c.name"
                        :disabled="!c.name || (fk.columns ?? []).includes(c.name)"
                      >
                        {{ c.name }}
                      </option>
                    </select>
                  </div>
                </td>

                <td v-if="hasSchemas" class="px-2.5 py-2">
                  <input
                    v-model="fk.refSchema"
                    :data-testid="`designer-fk-ref-schema-${idx}`"
                    type="text"
                    class="input-field input-field-sm w-full font-mono-tabular"
                    :placeholder="tab.schema || 'schema'"
                    :disabled="editLocked"
                  />
                </td>

                <td class="px-2.5 py-2">
                  <input
                    v-model="fk.refTable"
                    :data-testid="`designer-fk-ref-table-${idx}`"
                    :list="`designer-ref-tables-${tab.id}`"
                    type="text"
                    class="input-field input-field-sm w-full font-mono-tabular"
                    placeholder="parent_table"
                    :disabled="editLocked"
                  />
                </td>

                <td class="px-2.5 py-2">
                  <div :data-testid="`designer-fk-ref-cols-${idx}`" class="flex flex-wrap items-center gap-1">
                    <span
                      v-for="(refCol, rIdx) in fk.refColumns ?? []"
                      :key="`${refCol}-${rIdx}`"
                      :data-testid="`designer-fk-ref-col-chip-${idx}-${rIdx}`"
                      class="inline-flex items-center gap-1 px-1.5 py-0.5 rounded bg-accent-soft text-accent-text font-mono-tabular text-[11px]"
                    >
                      <span>{{ refCol }}</span>
                      <button
                        type="button"
                        :data-testid="`designer-fk-ref-col-remove-${idx}-${rIdx}`"
                        class="border-0 bg-transparent p-0 text-inherit cursor-pointer disabled:opacity-40 disabled:cursor-not-allowed"
                        :disabled="editLocked"
                        title="移除父表列"
                        @click="removeFkRefColumn(fk, rIdx)"
                      >
                        <X class="w-3 h-3" />
                      </button>
                    </span>
                    <div class="inline-flex items-center gap-1 min-w-[120px] flex-1">
                      <input
                        :data-testid="`designer-fk-ref-col-input-${idx}`"
                        type="text"
                        class="input-field input-field-sm h-6 text-xs w-full font-mono-tabular"
                        :value="getFkRefColDraft(fk)"
                        placeholder="父表列名 (回车添加)"
                        :disabled="editLocked"
                        @input="setFkRefColDraft(fk, ($event.target as HTMLInputElement).value)"
                        @keydown.enter.prevent="commitFkRefColDraft(fk)"
                        @blur="commitFkRefColDraft(fk)"
                      />
                      <button
                        type="button"
                        :data-testid="`designer-fk-ref-col-add-${idx}`"
                        class="btn btn-ghost btn-icon-xs shrink-0"
                        :disabled="editLocked || getFkRefColDraft(fk) === ''"
                        title="按原样添加父表列 (不按逗号拆分)"
                        @mousedown.prevent
                        @click="commitFkRefColDraft(fk)"
                      >
                        <Plus class="w-3 h-3" />
                      </button>
                    </div>
                  </div>
                </td>

                <td class="px-2.5 py-2">
                  <select
                    v-model="fk.onUpdate"
                    :data-testid="`designer-fk-on-update-${idx}`"
                    class="input-field select-sm w-full font-mono-tabular"
                    :disabled="isOracle || editLocked"
                    :title="isOracle ? 'Oracle 不支持外键 ON UPDATE' : 'ON UPDATE 级联动作'"
                  >
                    <option v-if="isOracle" value="">Oracle 不支持</option>
                    <option v-for="opt in fkActionOptions" v-else :key="opt.value" :value="opt.value">
                      {{ opt.label }}
                    </option>
                  </select>
                </td>

                <td class="px-2.5 py-2">
                  <select
                    v-model="fk.onDelete"
                    :data-testid="`designer-fk-on-delete-${idx}`"
                    class="input-field select-sm w-full font-mono-tabular"
                    :disabled="editLocked"
                  >
                    <option v-for="opt in fkActionOptions" :key="opt.value" :value="opt.value">
                      {{ opt.label }}
                    </option>
                  </select>
                </td>

                <td class="px-2.5 py-2 text-center">
                  <button
                    type="button"
                    :data-testid="`designer-fk-remove-${idx}`"
                    class="btn btn-ghost btn-icon-xs text-danger"
                    :disabled="editLocked"
                    title="删除外键"
                    @click="removeForeignKey(idx)"
                  >
                    <Trash2 class="w-3.5 h-3.5" />
                  </button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- ==================== TAB 4: 检查约束 (checks) ==================== -->
      <div v-else-if="tab.activeSection === 'checks'" data-testid="designer-panel-checks" class="space-y-3">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="flex items-center gap-2">
            <button
              type="button"
              data-testid="designer-add-check-btn"
              class="btn btn-sm btn-primary"
              :disabled="editLocked"
              @click="addCheck"
            >
              <Plus class="w-3.5 h-3.5" />
              新增检查约束
            </button>
            <span class="text-xs text-ink-muted">
              添加命名 CHECK 表达式 (如 amount &gt;= 0)。
            </span>
          </div>
        </div>

        <div class="rounded-lg border border-border overflow-x-auto bg-surface/40">
          <table class="w-full border-collapse text-xs">
            <thead>
              <tr class="border-b border-border bg-subtle/70 text-ink-muted text-[11px] text-left">
                <th class="px-2.5 py-2 w-60">约束名称</th>
                <th class="px-2.5 py-2">CHECK 表达式</th>
                <th class="px-2.5 py-2 w-12 text-center">操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="checks.length === 0">
                <td colspan="3" class="px-4 py-8 text-center text-ink-muted">
                  暂无 CHECK 检查约束，点击上方「新增检查约束」添加
                </td>
              </tr>
              <tr
                v-for="(chk, idx) in checks"
                :key="idx"
                data-testid="designer-check-row"
                class="border-b border-border/60 hover:bg-subtle/30"
              >
                <td class="px-2.5 py-2">
                  <input
                    v-model="chk.name"
                    :data-testid="`designer-check-name-${idx}`"
                    type="text"
                    class="input-field input-field-sm w-full font-mono-tabular"
                    placeholder="chk_amount_non_negative"
                    :disabled="editLocked"
                  />
                </td>
                <td class="px-2.5 py-2">
                  <input
                    v-model="chk.expression"
                    :data-testid="`designer-check-expr-${idx}`"
                    type="text"
                    class="input-field input-field-sm w-full font-mono-tabular"
                    placeholder="amount >= 0"
                    :disabled="editLocked"
                  />
                </td>
                <td class="px-2.5 py-2 text-center">
                  <button
                    type="button"
                    :data-testid="`designer-check-remove-${idx}`"
                    class="btn btn-ghost btn-icon-xs text-danger"
                    :disabled="editLocked"
                    title="删除检查约束"
                    @click="removeCheck(idx)"
                  >
                    <Trash2 class="w-3.5 h-3.5" />
                  </button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- ==================== TAB 5: 选项 (options) ==================== -->
      <div v-else-if="tab.activeSection === 'options'" data-testid="designer-panel-options" class="space-y-5 max-w-4xl">
        <!-- Core Table Options -->
        <div class="rounded-lg border border-border bg-surface p-4 space-y-4">
          <div class="font-semibold text-xs text-ink">表基础选项</div>

          <div class="grid grid-cols-1 md:grid-cols-2 gap-4 text-xs">
            <div class="space-y-1">
              <label class="block text-ink-secondary font-medium">
                表名
                <span
                  v-if="tab.mode === 'alter' && tab.table && draft.table !== tab.table"
                  class="ml-1.5 text-[11px] text-accent-text font-mono-tabular"
                >
                  (原表名: {{ tab.table }} → 将执行重命名)
                </span>
              </label>
              <input
                v-model="draft.table"
                data-testid="designer-opt-table-name"
                type="text"
                class="input-field input-field-sm w-full font-mono-tabular"
                placeholder="输入表名..."
                :disabled="editLocked"
              />
            </div>

            <template v-if="isMySqlLike">
              <div class="space-y-1">
                <label class="block text-ink-secondary font-medium">存储引擎 (Storage Engine)</label>
                <input
                  v-model="draft.engine"
                  data-testid="designer-opt-engine"
                  :list="`designer-mysql-engines-${tab.id}`"
                  type="text"
                  class="input-field input-field-sm w-full font-mono-tabular"
                  placeholder="InnoDB"
                  :disabled="editLocked"
                />
                <datalist :id="`designer-mysql-engines-${tab.id}`">
                  <option value="InnoDB" />
                  <option value="MyISAM" />
                  <option value="MEMORY" />
                  <option value="ARCHIVE" />
                  <option value="Aria" />
                </datalist>
              </div>

              <div class="space-y-1">
                <label class="block text-ink-secondary font-medium">默认字符集 (Charset)</label>
                <input
                  v-model="draft.charset"
                  data-testid="designer-opt-charset"
                  :list="`designer-mysql-charsets-${tab.id}`"
                  type="text"
                  class="input-field input-field-sm w-full font-mono-tabular"
                  placeholder="utf8mb4"
                  :disabled="editLocked"
                />
                <datalist :id="`designer-mysql-charsets-${tab.id}`">
                  <option value="utf8mb4" />
                  <option value="utf8mb3" />
                  <option value="latin1" />
                  <option value="ascii" />
                </datalist>
              </div>

              <div class="space-y-1">
                <label class="block text-ink-secondary font-medium">排序规则 (Collation)</label>
                <input
                  v-model="draft.collation"
                  data-testid="designer-opt-collation"
                  :list="`designer-mysql-collations-${tab.id}`"
                  type="text"
                  class="input-field input-field-sm w-full font-mono-tabular"
                  placeholder="utf8mb4_0900_ai_ci"
                  :disabled="editLocked"
                />
                <datalist :id="`designer-mysql-collations-${tab.id}`">
                  <option value="utf8mb4_0900_ai_ci" />
                  <option value="utf8mb4_unicode_ci" />
                  <option value="utf8mb4_general_ci" />
                  <option value="utf8mb4_bin" />
                </datalist>
              </div>
            </template>

            <template v-if="isSQLite">
              <div class="space-y-1.5">
                <span class="block text-ink-secondary font-medium">SQLite 建表修饰</span>
                <div class="flex items-center gap-4 pt-1">
                  <label class="inline-flex items-center gap-1.5 cursor-pointer">
                    <input
                      v-model="draft.strict"
                      data-testid="designer-opt-sqlite-strict"
                      type="checkbox"
                      :disabled="tab.mode === 'alter' || editLocked"
                    />
                    <span class="font-mono-tabular">STRICT</span>
                  </label>
                  <label class="inline-flex items-center gap-1.5 cursor-pointer">
                    <input
                      v-model="draft.withoutRowId"
                      data-testid="designer-opt-sqlite-without-rowid"
                      type="checkbox"
                      :disabled="tab.mode === 'alter' || editLocked"
                    />
                    <span class="font-mono-tabular">WITHOUT ROWID</span>
                  </label>
                </div>
              </div>
            </template>
          </div>

          <div class="space-y-1 text-xs">
            <label class="block text-ink-secondary font-medium">
              表注释 (Table Comment)
              <span v-if="isSQLite" class="ml-1 text-[11px] text-ink-muted">(SQLite 不支持表级注释)</span>
            </label>
            <textarea
              v-model="draft.comment"
              data-testid="designer-opt-comment"
              rows="2"
              class="input-field w-full py-2 h-auto min-h-[60px]"
              :placeholder="isSQLite ? 'SQLite 不支持表级注释' : '输入表级业务说明...'"
              :disabled="isSQLite || editLocked"
            />
          </div>
        </div>

        <!-- Read-Only Dependent Views & Attached Triggers Panel -->
        <div
          data-testid="designer-dependent-panel"
          class="rounded-lg border border-border bg-surface p-4 space-y-4 text-xs"
        >
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div class="flex items-center gap-2 font-semibold text-ink">
              <Eye class="w-4 h-4 text-accent" />
              <span>关联触发器与依赖视图 (只读)</span>
            </div>
            <div class="flex items-center gap-2 text-[11px] text-ink-muted">
              <span>表触发器：{{ triggers.length }}</span>
              <span>依赖视图：{{ dependentViews.length }}</span>
              <span
                v-if="totalInsteadOfTriggers > 0"
                class="px-1.5 py-0.5 rounded bg-warning-soft text-warning font-semibold"
              >
                INSTEAD OF 触发器：{{ totalInsteadOfTriggers }}
              </span>
            </div>
          </div>

          <!-- Attached Table Triggers -->
          <div class="space-y-2">
            <div class="text-[11px] font-semibold text-ink-secondary">表级触发器</div>
            <div v-if="triggers.length === 0" class="text-ink-muted">暂无表级触发器</div>
            <div v-else class="space-y-2">
              <div
                v-for="trg in triggers"
                :key="trg.name"
                data-testid="designer-opt-trigger"
                class="rounded-md border border-border bg-canvas p-2.5 space-y-1.5"
              >
                <div class="flex flex-wrap items-center gap-2">
                  <span class="font-mono-tabular font-semibold text-ink">{{ trg.name }}</span>
                  <span
                    v-if="trg.timing || trg.event"
                    class="px-1.5 py-0.5 rounded bg-subtle text-ink-secondary font-mono-tabular text-[10px]"
                  >
                    {{ [trg.timing, trg.event].filter(Boolean).join(' ') }}
                  </span>
                </div>
                <pre
                  class="m-0 p-2 rounded border border-border/70 bg-surface font-mono-tabular text-[11px] whitespace-pre-wrap break-all max-h-32 overflow-auto select-text"
                >{{ trg.definition }}</pre>
              </div>
            </div>
          </div>

          <!-- Dependent Views & SQLite INSTEAD OF Triggers -->
          <div class="space-y-2 pt-2 border-t border-border/70">
            <div class="flex flex-wrap items-center justify-between gap-2">
              <span class="text-[11px] font-semibold text-ink-secondary">依赖视图及视图 INSTEAD OF 触发器</span>
              <span v-if="isSQLite && dependentViews.length > 0" class="text-[11px] text-warning">
                SQLite 触发安全表重建时，将按拓扑顺序原样删除并重建下列依赖视图与 INSTEAD OF 触发器
              </span>
            </div>
            <div v-if="dependentViews.length === 0" class="text-ink-muted">暂无检测到依赖视图</div>
            <div v-else class="space-y-2.5">
              <div
                v-for="view in dependentViews"
                :key="view.name"
                data-testid="designer-opt-dependent-view"
                class="rounded-md border border-border bg-canvas p-3 space-y-2"
              >
                <div class="flex flex-wrap items-center justify-between gap-2">
                  <div class="flex items-center gap-1.5">
                    <Eye class="w-3.5 h-3.5 text-accent" />
                    <span class="font-mono-tabular font-semibold text-ink">{{ view.name }}</span>
                  </div>
                  <span
                    v-if="(view.insteadOfTriggers ?? []).length > 0"
                    class="px-2 py-0.5 rounded-full bg-warning-soft text-warning text-[10px] font-semibold"
                  >
                    含 {{ view.insteadOfTriggers?.length }} 个 INSTEAD OF 触发器
                  </span>
                </div>
                <pre
                  class="m-0 p-2 rounded border border-border/70 bg-surface font-mono-tabular text-[11px] whitespace-pre-wrap break-all max-h-32 overflow-auto select-text"
                >{{ view.definition }}</pre>

                <div v-if="(view.insteadOfTriggers ?? []).length > 0" class="space-y-1.5 pt-1">
                  <div
                    v-for="iot in view.insteadOfTriggers"
                    :key="iot.name"
                    data-testid="designer-opt-instead-of-trigger"
                    class="rounded border border-warning/60 bg-warning-soft/35 p-2 space-y-1"
                  >
                    <div class="flex flex-wrap items-center gap-1.5">
                      <Sparkles class="w-3 h-3 text-warning shrink-0" />
                      <span class="px-1.5 py-0.2 rounded bg-warning text-white font-semibold text-[10px]">
                        INSTEAD OF 触发器
                      </span>
                      <span class="font-mono-tabular font-semibold text-ink">{{ iot.name }}</span>
                      <span
                        v-if="iot.timing || iot.event"
                        class="px-1.5 py-0.2 rounded bg-surface text-ink-secondary font-mono-tabular text-[10px]"
                      >
                        {{ [iot.timing, iot.event].filter(Boolean).join(' ') }}
                      </span>
                      <span class="text-[11px] text-ink-muted font-mono-tabular">
                        → {{ iot.targetView || view.name }}
                      </span>
                    </div>
                    <pre
                      class="m-0 p-1.5 rounded border border-warning/30 bg-canvas font-mono-tabular text-[11px] whitespace-pre-wrap break-all max-h-28 overflow-auto select-text"
                    >{{ iot.definition }}</pre>
                  </div>
                </div>
              </div>
            </div>
          </div>
        </div>
      </div>

      <!-- ==================== TAB 6: SQL 预览 (sql_preview) ==================== -->
      <div v-else data-testid="designer-panel-sql_preview" class="space-y-4 max-w-5xl">
        <!-- Read-Only Inspection Notice -->
        <div
          v-if="isReadOnly"
          data-testid="designer-preview-readonly-banner"
          class="rounded-lg border border-warning bg-warning-soft text-warning px-3.5 py-2.5 text-xs flex items-center gap-2"
        >
          <Shield class="w-4 h-4 shrink-0" />
          <span>当前连接处于只读模式：您可以检查所有设计项并预览迁移 SQL，但「应用变更」已禁用。</span>
        </div>

        <!-- Preview Action & Atomicity Bar -->
        <div class="rounded-lg border border-border bg-surface px-4 py-3 flex flex-wrap items-center justify-between gap-3">
          <div class="flex flex-wrap items-center gap-2 text-xs">
            <span class="font-semibold text-ink">后端同源迁移计划预览</span>
            <span
              v-if="atomicityBadge"
              data-testid="designer-plan-atomicity"
              class="px-2 py-0.5 rounded-full text-[11px] font-semibold"
              :class="atomicityBadge.cls"
            >
              {{ atomicityBadge.label }}
            </span>
            <span
              v-if="plan"
              class="px-2 py-0.5 rounded-full text-[11px] bg-subtle text-ink-secondary font-mono-tabular"
            >
              共 {{ (plan.steps ?? []).length }} 步
            </span>
            <span
              v-if="previewOutdated"
              data-testid="designer-preview-outdated-badge"
              class="px-2 py-0.5 rounded-full text-[11px] bg-warning-soft text-warning font-medium"
            >
              草稿已改动，请刷新预览
            </span>
          </div>

          <div class="flex items-center gap-2">
            <button
              type="button"
              data-testid="designer-refresh-preview-btn"
              class="btn btn-sm"
              :disabled="previewLoading || editLocked"
              @click="loadPreview"
            >
              <RefreshCw class="w-3.5 h-3.5" :class="previewLoading ? 'animate-spin' : ''" />
              刷新预览
            </button>

            <button
              type="button"
              data-testid="designer-copy-sql-btn"
              class="btn btn-sm"
              :disabled="!plan || (plan.steps ?? []).length === 0"
              @click="copyAllPreviewSql"
            >
              <Copy class="w-3.5 h-3.5" />
              复制 SQL
            </button>

            <button
              type="button"
              data-testid="designer-apply-btn"
              class="btn btn-sm"
              :class="isProduction ? 'btn-danger' : 'btn-primary'"
              :disabled="applyDisabled"
              :title="applyDisabledReason || '按上方同源 SQL 计划应用表结构变更'"
              @click="handleApplyClick"
            >
              <Loader2 v-if="applying" class="w-3.5 h-3.5 animate-spin" />
              <Send v-else class="w-3.5 h-3.5" />
              应用变更
            </button>
          </div>
        </div>

        <!-- Preview or Apply RPC Error -->
        <div
          v-if="previewError || applyError"
          data-testid="designer-preview-error"
          class="rounded-lg border border-danger bg-danger-soft text-danger p-3.5 text-xs space-y-1"
        >
          <div class="font-semibold flex items-center gap-1.5">
            <AlertOctagon class="w-4 h-4 shrink-0" />
            <span>{{ applyError ? '执行表结构变更失败' : '生成 SQL 预览失败' }}</span>
          </div>
          <p class="m-0 leading-relaxed">{{ (applyError || previewError)?.message }}</p>
          <p v-if="(applyError || previewError)?.detail" class="m-0 font-mono-tabular text-[11px] opacity-90 break-all">
            {{ (applyError || previewError)?.detail }}
          </p>
        </div>

        <!-- Preview Loading -->
        <div v-if="previewLoading" class="py-12 flex items-center justify-center gap-2 text-xs text-ink-muted">
          <Loader2 class="w-4 h-4 animate-spin text-accent" />
          <span>正在由后端计算精确迁移 SQL 计划...</span>
        </div>

        <template v-else-if="plan">
          <!-- SQLite RequiresTableRebuild Banner -->
          <div
            v-if="plan.requiresTableRebuild"
            data-testid="designer-rebuild-banner"
            class="rounded-lg border border-warning bg-warning-soft text-warning p-4 text-xs space-y-2.5"
          >
            <div class="flex items-start gap-2">
              <AlertTriangle class="w-4 h-4 shrink-0 mt-0.5" />
              <div class="space-y-1 min-w-0">
                <div class="font-semibold text-[13px]">
                  SQLite 安全表重建计划 (RequiresTableRebuild)
                </div>
                <p class="m-0 leading-relaxed">
                  本次变更超出 SQLite 原生 ALTER TABLE 能力，将在单一事务内执行 12 步安全表重建 (建临时表、迁移映射列、替换表名、重建索引/触发器/依赖视图与 INSTEAD OF 触发器、执行 PRAGMA foreign_key_check 后提交；提交前任一步骤失败将尝试事务回滚，仅在回滚确认成功后报告已回滚；若提交确认丢失或回滚未获确认，则报告结果未知并要求核对表结构现状)。
                </p>
              </div>
            </div>

            <div
              v-if="(plan.affectedViews ?? []).length > 0"
              data-testid="designer-rebuild-affected-views"
              class="rounded border border-warning/40 bg-canvas/80 text-ink px-3 py-2 space-y-1"
            >
              <div class="text-[11px] font-semibold text-ink-secondary">受影响并原样重建的依赖视图：</div>
              <div class="flex flex-wrap gap-1.5">
                <span
                  v-for="vName in plan.affectedViews"
                  :key="vName"
                  class="px-2 py-0.5 rounded bg-accent-soft text-accent-text font-mono-tabular text-[11px]"
                >
                  {{ vName }}
                </span>
              </div>
            </div>

            <div
              v-if="(plan.affectedTriggers ?? []).length > 0"
              data-testid="designer-rebuild-affected-triggers"
              class="rounded border border-warning/40 bg-canvas/80 text-ink px-3 py-2 space-y-1"
            >
              <div class="text-[11px] font-semibold text-ink-secondary">
                受影响并原样重建的触发器 (含视图 INSTEAD OF 触发器)：
              </div>
              <div class="flex flex-wrap gap-1.5">
                <span
                  v-for="tName in plan.affectedTriggers"
                  :key="tName"
                  class="px-2 py-0.5 rounded bg-warning-soft text-warning font-mono-tabular text-[11px] font-medium"
                >
                  {{ tName }}
                </span>
              </div>
            </div>
          </div>

          <!-- Unsupported Reasons Blockers -->
          <div
            v-if="(plan.unsupportedReasons ?? []).length > 0"
            data-testid="designer-plan-blockers"
            class="rounded-lg border border-danger bg-danger-soft text-danger p-3.5 text-xs space-y-1.5"
          >
            <div class="font-semibold flex items-center gap-1.5">
              <AlertOctagon class="w-4 h-4 shrink-0" />
              <span>存在阻断原因，当前无法应用此变更：</span>
            </div>
            <ul class="m-0 pl-5 space-y-1">
              <li v-for="(reason, rIdx) in plan.unsupportedReasons" :key="rIdx">{{ reason }}</li>
            </ul>
          </div>

          <!-- Plan Warnings -->
          <div
            v-if="(plan.warnings ?? []).length > 0"
            data-testid="designer-plan-warnings"
            class="rounded-lg border border-warning/70 bg-warning-soft/50 text-warning p-3.5 text-xs space-y-1.5"
          >
            <div class="font-semibold flex items-center gap-1.5">
              <AlertTriangle class="w-4 h-4 shrink-0" />
              <span>执行注意事项与引擎边界提示：</span>
            </div>
            <ul class="m-0 pl-5 space-y-1">
              <li v-for="(warn, wIdx) in plan.warnings" :key="wIdx">{{ warn }}</li>
            </ul>
          </div>

          <!-- No-Op State -->
          <div
            v-if="(plan.steps ?? []).length === 0 && (plan.unsupportedReasons ?? []).length === 0"
            data-testid="designer-plan-empty"
            class="rounded-lg border border-border bg-surface p-8 text-center text-xs text-ink-muted space-y-1.5"
          >
            <CheckCircle2 class="w-5 h-5 mx-auto text-success" />
            <div>当前草稿与数据库表结构一致，无需执行任何 DDL 语句。</div>
          </div>

          <!-- Ordered Single-Source SQL Steps -->
          <div v-else-if="(plan.steps ?? []).length > 0" class="space-y-2.5">
            <div
              v-for="step in plan.steps"
              :key="step.index"
              data-testid="designer-plan-step"
              class="rounded-lg border border-border bg-surface p-3 space-y-2 text-xs"
            >
              <div class="flex flex-wrap items-center justify-between gap-2">
                <span class="font-semibold text-ink">
                  步骤 {{ step.index + 1 }} · {{ step.title }}
                </span>
              </div>
              <pre
                class="m-0 p-2.5 rounded border border-border bg-canvas text-ink font-mono-tabular text-[12px] whitespace-pre-wrap break-all overflow-x-auto select-text"
              >{{ step.sql }}</pre>
              <ul
                v-if="(step.notes ?? []).length > 0"
                class="m-0 pl-4 space-y-0.5 text-[11px] text-ink-secondary"
              >
                <li v-for="(note, nIdx) in step.notes" :key="nIdx">{{ note }}</li>
              </ul>
            </div>
          </div>
        </template>
      </div>
    </div>

    <!-- Production Red Connection Verbatim Confirm Modal (default focus on Cancel!) -->
    <BaseModal
      :open="prodConfirmOpen"
      max-width-class="max-w-lg"
      z-index-class="z-60"
      test-id="designer-prod-confirm-modal"
      @close="closeProdConfirm"
    >
      <template #header>
        <div class="flex items-center gap-2 text-danger">
          <ShieldAlert class="w-4 h-4 shrink-0" />
          <span class="font-semibold text-sm">生产环境表结构变更二次确认</span>
        </div>
      </template>

      <div class="p-5 space-y-3.5 text-xs">
        <div class="rounded-lg border border-danger bg-danger-soft text-danger p-3 space-y-1">
          <div class="font-semibold">当前目标属于生产环境 (红色标识)</div>
          <p class="m-0 leading-relaxed">
            表结构变更 (DDL) 可能持有元数据锁或引起不可回滚的结构变化。确认前请核实 SQL 预览中的全部步骤。
          </p>
        </div>

        <div class="space-y-1.5">
          <div class="text-ink-secondary">
            请原样输入以下目标标识以解锁执行按钮：
          </div>
          <code
            data-testid="designer-prod-confirm-target"
            class="block px-2.5 py-1.5 rounded border border-border bg-subtle font-mono-tabular text-ink select-all break-all"
          >{{ plan?.confirmTarget || '(缺少确认标识，已拒绝执行)' }}</code>
          <input
            v-model="typedConfirm"
            data-testid="designer-prod-confirm-input"
            type="text"
            class="input-field input-field-sm w-full font-mono-tabular"
            placeholder="请逐字输入上方目标标识..."
            autocomplete="off"
            @keydown.enter.prevent="isProdConfirmValid && submitProdConfirm()"
          />
        </div>
      </div>

      <template #footer>
        <div class="ml-auto flex items-center gap-2">
          <button
            ref="prodCancelBtnRef"
            type="button"
            data-testid="designer-prod-confirm-cancel"
            data-modal-initial-focus
            class="btn"
            :disabled="applying"
            @click="closeProdConfirm"
          >
            取消
          </button>
          <button
            type="button"
            data-testid="designer-prod-confirm-submit"
            class="btn btn-danger"
            :disabled="!isProdConfirmValid || applying"
            @click="submitProdConfirm"
          >
            确认执行变更
          </button>
        </div>
      </template>
    </BaseModal>
  </div>
</template>
