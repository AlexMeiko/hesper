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
import { useI18n, type MessageKey, type MessageParams } from '@/i18n'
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

const { t, locale } = useI18n()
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

type LocalizedNotice =
  | { kind: 'i18n'; key: MessageKey; params?: MessageParams; paramKeys?: Record<string, MessageKey> }
  | { kind: 'raw'; text: string }

function resolveLocalizedNotice(notice: LocalizedNotice | null | undefined): string {
  if (!notice) return ''
  if (notice.kind === 'raw') return notice.text
  if (!notice.paramKeys) return t(notice.key, notice.params)
  const resolvedParams: MessageParams = { ...(notice.params ?? {}) }
  for (const [paramName, paramKey] of Object.entries(notice.paramKeys)) {
    resolvedParams[paramName] = t(paramKey)
  }
  return t(notice.key, resolvedParams)
}

const loadingSpec = ref(false)
const loadError = ref<AppError | null>(null)
const loadErrorFallbackKey = ref<MessageKey | null>(null)
const loadErrorMessage = computed(() =>
  loadError.value?.message || (loadErrorFallbackKey.value ? t(loadErrorFallbackKey.value) : ''),
)
const originalSpec = ref<TableDesignSpec | null>(null)
const originalFingerprint = ref('')
const draft = ref<TableDesignSpec>(createStarterSpec())
const baselineJson = ref('')

const previewLoading = ref(false)
const previewError = ref<AppError | null>(null)
const previewErrorFallbackKey = ref<MessageKey | null>(null)
const plan = ref<TableDesignPlan | null>(null)
const lastPreviewDraftJson = ref('')

const applying = ref(false)
const applyError = ref<AppError | null>(null)
const applyErrorFallbackKey = ref<MessageKey | null>(null)
const previewOrApplyErrorMessage = computed(() => {
  if (applyError.value) {
    return applyError.value.message || (applyErrorFallbackKey.value ? t(applyErrorFallbackKey.value) : '')
  }
  if (previewError.value) {
    return previewError.value.message || (previewErrorFallbackKey.value ? t(previewErrorFallbackKey.value) : '')
  }
  return ''
})
const schemaChangedPromptState = ref<LocalizedNotice | null>(null)
const schemaChangedPrompt = computed(() => resolveLocalizedNotice(schemaChangedPromptState.value))
const planInvalidatedPromptState = ref<LocalizedNotice | null>(null)
const planInvalidatedPrompt = computed(() => resolveLocalizedNotice(planInvalidatedPromptState.value))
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
  inspectNotice: LocalizedNotice | null
  tableMissingConfirmed: boolean
}
const unknownOutcomeState = ref<UnknownOutcomeState | null>(null)
const unknownInspectMessage = computed(() => resolveLocalizedNotice(unknownOutcomeState.value?.inspectNotice))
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
      { value: '', label: t('tools.designer.noneOption') },
      { value: 'by_default', label: 'IDENTITY BY DEFAULT' },
      { value: 'always', label: 'IDENTITY ALWAYS' },
    ]
  }
  if (isOracle.value) {
    return [
      { value: '', label: t('tools.designer.noneOption') },
      { value: 'by_default', label: 'IDENTITY BY DEFAULT' },
      { value: 'always', label: 'IDENTITY ALWAYS' },
      { value: 'by_default_on_null', label: 'IDENTITY BY DEFAULT ON NULL' },
    ]
  }
  if (isSQLite.value) {
    return [
      { value: '', label: t('tools.designer.noneOption') },
      { value: 'auto_increment', label: 'AUTOINCREMENT' },
    ]
  }
  return [
    { value: '', label: t('tools.designer.noneOption') },
    { value: 'auto_increment', label: 'AUTO_INCREMENT' },
  ]
})

const indexMethodOptions = computed<Array<{ value: string; label: string }>>(() => {
  if (isPostgres.value) {
    return [
      { value: '', label: t('tools.designer.defaultWithName', { name: 'btree' }) },
      { value: 'btree', label: 'btree' },
      { value: 'hash', label: 'hash' },
      { value: 'gin', label: 'gin' },
      { value: 'gist', label: 'gist' },
      { value: 'brin', label: 'brin' },
    ]
  }
  if (isOracle.value) {
    return [
      { value: '', label: t('tools.designer.defaultWithName', { name: 'B-Tree' }) },
      { value: 'BITMAP', label: 'BITMAP' },
    ]
  }
  if (isSQLite.value) {
    return [{ value: '', label: t('tools.designer.defaultWithName', { name: 'B-Tree' }) }]
  }
  return [
    { value: '', label: t('tools.designer.defaultWithName', { name: 'BTREE' }) },
    { value: 'BTREE', label: 'BTREE' },
    { value: 'HASH', label: 'HASH' },
    { value: 'FULLTEXT', label: 'FULLTEXT' },
  ]
})

const fkActionOptions = computed<Array<{ value: string; label: string }>>(() => {
  if (isOracle.value) {
    return [
      { value: '', label: t('tools.designer.defaultWithName', { name: 'NO ACTION' }) },
      { value: 'NO ACTION', label: 'NO ACTION' },
      { value: 'CASCADE', label: 'CASCADE' },
      { value: 'SET NULL', label: 'SET NULL' },
    ]
  }
  return [
    { value: '', label: t('tools.designer.defaultOption') },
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
      return { label: t('tools.designer.atomicityTransactional'), cls: 'bg-success-soft text-success' }
    case DDLAtomicity.AtomicitySingleStmt:
      return { label: t('tools.designer.atomicitySingleStmt'), cls: 'bg-accent-soft text-accent-text' }
    case DDLAtomicity.AtomicityNonAtomic:
      return { label: t('tools.designer.atomicityNonAtomic'), cls: 'bg-warning-soft text-warning' }
    default:
      return null
  }
})

const previewOutdated = computed(
  () => Boolean(plan.value) && lastPreviewDraftJson.value !== currentDraftJson.value,
)

const applyDisabledReason = computed(() => {
  if (isReadOnly.value) return t('tools.designer.applyDisabledReadOnly')
  if (connStore.isPendingTeardown(props.tab.connectionId)) return t('tools.designer.applyDisabledTeardown')
  if (unknownOutcomeState.value) return t('tools.designer.applyDisabledUnknown')
  if (applying.value) return t('tools.designer.applyDisabledApplying')
  if (previewLoading.value) return t('tools.designer.applyDisabledPreviewLoading')
  if (loadingSpec.value || verifyingUnknown.value) return t('tools.designer.applyDisabledLoading')
  if (reloadRequiredAfterApply.value || (props.tab.mode === 'alter' && !originalSpec.value)) {
    return t('tools.designer.applyDisabledReloadRequired')
  }
  if (schemaChangedPrompt.value) return t('tools.designer.applyDisabledSchemaChanged')
  if (planInvalidatedPrompt.value || isConnEpochStale.value || props.tab.staleNotice) {
    return t('tools.designer.applyDisabledStale')
  }
  if (!plan.value) return t('tools.designer.applyDisabledNoPlan')
  if (previewOutdated.value) return t('tools.designer.applyDisabledOutdated')
  if ((plan.value.unsupportedReasons ?? []).length > 0) return t('tools.designer.applyDisabledBlockers')
  if (!plan.value.canApply) return t('tools.designer.applyDisabledCannotApply')
  if ((plan.value.steps ?? []).length === 0) return t('tools.designer.applyDisabledNoSteps')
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
  { id: 'columns', label: t('tools.designer.tabColumns'), badge: String(columns.value.length) },
  { id: 'indexes', label: t('tools.designer.tabIndexes'), badge: String(indexes.value.length) },
  { id: 'foreign_keys', label: t('tools.designer.tabForeignKeys'), badge: String(foreignKeys.value.length) },
  { id: 'checks', label: t('tools.designer.tabChecks'), badge: String(checks.value.length) },
  {
    id: 'options',
    label: t('tools.designer.tabOptions'),
    badge:
      triggers.value.length + dependentViews.value.length > 0
        ? String(triggers.value.length + dependentViews.value.length)
        : undefined,
  },
  {
    id: 'sql_preview',
    label: t('tools.designer.tabSqlPreview'),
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
    loadErrorFallbackKey.value = null
    schemaChangedPromptState.value = null
    planInvalidatedPromptState.value = null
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
  loadErrorFallbackKey.value = null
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
          planInvalidatedPromptState.value = { kind: 'i18n', key: 'tools.designer.reloadCanceledAfterApply' }
        }
        return false
      }
      loadErrorFallbackKey.value = outcome.error?.message ? null : 'tools.designer.loadSpecFailed'
      loadError.value = outcome.error ?? {
        code: ErrorCode.ErrInternal,
        message: '',
        retrySafe: false,
      }
      if (reloadRequiredAfterApply.value) {
        planInvalidatedPromptState.value = { kind: 'i18n', key: 'tools.designer.reloadFailedAfterApply' }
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
    loadErrorFallbackKey.value = null
    previewError.value = null
    previewErrorFallbackKey.value = null
    applyError.value = null
    applyErrorFallbackKey.value = null
    schemaChangedPromptState.value = null
    planInvalidatedPromptState.value = null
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
    title: props.tab.mode === 'create' ? t('tools.designer.resetDraftTitle') : t('tools.designer.reloadLiveTitle'),
    message:
      props.tab.mode === 'create'
        ? t('tools.designer.resetDraftMsg')
        : t('tools.designer.reloadLiveMsg', { table: props.tab.table }),
    tone: 'warning',
    confirmLabel: t('tools.designer.discardAndReload'),
    cancelLabel: t('tools.designer.keepDraft'),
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
      curUnknown.inspectNotice = { kind: 'i18n', key: 'tools.designer.unknownMissingTableName' }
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
        curUnknown.inspectNotice = {
          kind: 'i18n',
          key: 'tools.designer.unknownFallbackCanceled',
          params: { table: curUnknown.originalTable },
        }
        return
      } else if (fallback.error?.code === ErrorCode.ErrNotFound) {
        curUnknown.inspected = true
        curUnknown.verifiedConnEpoch = verifyStartEpoch
        curUnknown.tableMissingConfirmed = true
        wsStore.setDesignerTabState(props.tab.id, {
          staleNotice: '',
          loadedConnEpoch: verifyStartEpoch,
        })
        curUnknown.inspectNotice = {
          kind: 'i18n',
          key: 'tools.designer.unknownBothMissing',
          params: {
            primary: primaryTarget,
            original: curUnknown.originalTable,
          },
        }
        return
      } else {
        curUnknown.inspected = false
        curUnknown.tableMissingConfirmed = false
        curUnknown.inspectNotice = fallback.error?.message
          ? {
              kind: 'i18n',
              key: 'tools.designer.unknownFallbackFailed',
              params: {
                primary: primaryTarget,
                original: curUnknown.originalTable,
                message: fallback.error.message,
              },
            }
          : {
              kind: 'i18n',
              key: 'tools.designer.unknownFallbackFailed',
              params: {
                primary: primaryTarget,
                original: curUnknown.originalTable,
              },
              paramKeys: { message: 'tools.designer.unknownError' },
            }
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
      schemaChangedPromptState.value = null
      planInvalidatedPromptState.value = null
      wsStore.setDesignerTabState(props.tab.id, {
        mode: 'alter',
        table: resolvedTable,
        title: t('tools.designer.tabTitleAlter', { table: resolvedTable }),
        dirty: false,
        staleNotice: '',
        loadedConnEpoch: verifyStartEpoch,
      })
      curUnknown.inspected = true
      curUnknown.verifiedConnEpoch = verifyStartEpoch
      curUnknown.tableMissingConfirmed = false
      curUnknown.inspectNotice = {
        kind: 'i18n',
        key:
          curUnknown.mode === 'create'
            ? 'tools.designer.unknownCreateExists'
            : 'tools.designer.unknownAlterLoaded',
        params: { table: resolvedTable },
      }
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
      curUnknown.inspectNotice = {
        kind: 'i18n',
        key:
          curUnknown.mode === 'create'
            ? 'tools.designer.unknownCreateMissing'
            : 'tools.designer.unknownAlterMissing',
        params: { table: primaryTarget },
      }
      return
    }

    curUnknown.inspected = false
    curUnknown.tableMissingConfirmed = false
    curUnknown.inspectNotice = outcome.error?.message
      ? {
          kind: 'i18n',
          key: 'tools.designer.unknownVerifyFailed',
          params: { message: outcome.error.message },
        }
      : {
          kind: 'i18n',
          key: 'tools.designer.unknownVerifyFailed',
          paramKeys: { message: 'tools.designer.unknownError' },
        }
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
    planInvalidatedPromptState.value = { kind: 'i18n', key: 'tools.designer.reloadBeforePreview' }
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
  previewErrorFallbackKey.value = null
  applyError.value = null
  applyErrorFallbackKey.value = null
  planInvalidatedPromptState.value = null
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
      const err = outcome.error
      plan.value = null
      if (err?.code === ErrorCode.ErrSchemaChanged) {
        schemaChangedPromptState.value = err.message
          ? { kind: 'raw', text: err.message }
          : { kind: 'i18n', key: 'tools.designer.schemaChangedPreviewFallback' }
      } else if (err?.code === ErrorCode.ErrPlanInvalidated) {
        planInvalidatedPromptState.value = err.message
          ? { kind: 'raw', text: err.message }
          : { kind: 'i18n', key: 'tools.designer.planInvalidatedPreviewFallback' }
      } else {
        previewErrorFallbackKey.value = err?.message ? null : 'tools.designer.previewFailed'
        previewError.value = err ?? {
          code: ErrorCode.ErrInternal,
          message: '',
          retrySafe: false,
        }
      }
      return
    }
    plan.value = outcome.value
    lastPreviewDraftJson.value = draftSnapshotJson
    schemaChangedPromptState.value = null
    planInvalidatedPromptState.value = null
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
    uiStore.notify('success', t('tools.designer.copiedStepsSql', { count: steps.length }))
  } else {
    uiStore.notify('warning', t('tools.common.copyFailed'), t('tools.common.clipboardUnsupported'))
  }
}

async function handleApplyClick() {
  if (connStore.isPendingTeardown(props.tab.connectionId)) {
    uiStore.notify('warning', t('tools.designer.teardownNotifyTitle'), t('tools.designer.teardownNotifyDetail'))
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
    uiStore.notify('warning', t('tools.designer.teardownNotifyTitle'), t('tools.designer.teardownNotifyDetail'))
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
    uiStore.notify('warning', t('tools.designer.teardownNotifyTitle'), t('tools.designer.teardownNotifyDetail'))
    return
  }
  const curPlan = plan.value
  if (!curPlan || applyDisabled.value) return
  applying.value = true
  applyError.value = null
  applyErrorFallbackKey.value = null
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
      const err = outcome.error
      if (err?.code === ErrorCode.ErrSchemaChanged) {
        schemaChangedPromptState.value = err.message
          ? { kind: 'raw', text: err.message }
          : { kind: 'i18n', key: 'tools.designer.schemaChangedApplyFallback' }
        plan.value = null
        uiStore.notify('warning', t('tools.designer.schemaChangedNotifyTitle'), schemaChangedPrompt.value)
      } else if (err?.code === ErrorCode.ErrPlanInvalidated) {
        planInvalidatedPromptState.value = err.message
          ? { kind: 'raw', text: err.message }
          : { kind: 'i18n', key: 'tools.designer.planInvalidatedApplyFallback' }
        plan.value = null
        uiStore.notify('warning', t('tools.designer.planInvalidatedNotifyTitle'), planInvalidatedPrompt.value)
      } else {
        applyErrorFallbackKey.value = err?.message ? null : 'tools.designer.applyFailed'
        applyError.value = err ?? {
          code: ErrorCode.ErrInternal,
          message: '',
          retrySafe: false,
        }
        uiStore.notify('error', t('tools.designer.applyFailedNotifyTitle'), previewOrApplyErrorMessage.value)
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
        planInvalidatedPromptState.value = { kind: 'i18n', key: 'tools.designer.targetChangedAfterApply' }
      } else {
        baselineJson.value = currentDraftJson.value
        const nextTable = targetTableName
        wsStore.setDesignerTabState(props.tab.id, {
          mode: 'alter',
          table: nextTable,
          title: t('tools.designer.tabTitleAlter', { table: nextTable }),
          dirty: false,
        })
        await loadLiveSpec(nextTable)
      }
    } else if (report.overallStatus === 'partial_applied') {
      plan.value = null
      lastPreviewDraftJson.value = ''
      planInvalidatedPromptState.value = { kind: 'i18n', key: 'tools.designer.partialAppliedPrompt' }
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
        inspectNotice: null,
        tableMissingConfirmed: false,
      }
    }
  } catch (err) {
    const appErr = parseAppError(err)
    applyErrorFallbackKey.value = null
    applyError.value = appErr
    uiStore.notify('error', t('tools.designer.applyFailedNotifyTitle'), appErr.message)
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

watch(locale, () => {
  wsStore.setDesignerTabState(props.tab.id, {
    title:
      props.tab.mode === 'alter' && props.tab.table
        ? t('tools.designer.tabTitleAlter', { table: props.tab.table })
        : t('tools.designer.modeCreate'),
  })
})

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
          {{ tab.mode === 'create' ? t('tools.designer.modeCreate') : t('tools.designer.modeAlter') }}
        </span>

        <input
          v-model="draft.table"
          data-testid="designer-table-name-input"
          type="text"
          class="input-field input-field-sm w-48 font-mono-tabular font-semibold"
          :placeholder="t('tools.designer.tableNamePlaceholder')"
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
          :title="t('tools.designer.readOnlyBadgeTitle')"
        >
          <Shield class="w-3 h-3" />
          {{ t('tools.designer.readOnlyBadge') }}
        </span>

        <span
          v-if="isDirty"
          data-testid="designer-dirty-badge"
          class="px-2 py-0.5 rounded-full text-[11px] font-medium bg-warning-soft text-warning shrink-0"
        >
          {{ t('tools.designer.dirtyBadge') }}
        </span>
      </div>

      <div class="flex items-center gap-1.5 shrink-0">
        <button
          v-if="lastReportPayload"
          type="button"
          data-testid="designer-reopen-report-btn"
          class="btn btn-sm"
          :title="t('tools.designer.reopenReportTitle')"
          @click="reopenLastReport"
        >
          <ListChecks class="w-3.5 h-3.5" />
          {{ t('tools.designer.reopenReportBtn') }}
        </button>

        <button
          type="button"
          data-testid="designer-reload-btn"
          class="btn btn-sm"
          :disabled="editLocked"
          :title="tab.mode === 'create' ? t('tools.designer.resetDraftTitle') : t('tools.designer.reloadAlterTitle')"
          @click="handleReloadClick"
        >
          <RefreshCw class="w-3.5 h-3.5" :class="loadingSpec ? 'animate-spin' : ''" />
          {{ tab.mode === 'create' ? t('tools.designer.resetDraftBtn') : t('tools.common.reload') }}
        </button>

        <button
          type="button"
          data-testid="designer-goto-preview-btn"
          class="btn btn-primary btn-sm"
          :disabled="editLocked"
          @click="switchSection('sql_preview')"
        >
          <Code2 class="w-3.5 h-3.5" />
          {{ t('tools.designer.tabSqlPreview') }}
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
            {{ t('tools.designer.unknownBannerTitle', { table: unknownOutcomeState.attemptedTable || unknownOutcomeState.originalTable || tab.table }) }}
          </div>
          <p class="m-0 font-mono-tabular text-[11px] opacity-90 break-all">
            {{ t('tools.designer.unknownOriginalTarget', { target: unknownOutcomeState.targetSummary }) }}
          </p>
          <p v-if="!isUnknownEndpointMatching" data-testid="designer-unknown-target-mismatch-msg" class="m-0 font-medium">
            {{ t('tools.designer.unknownTargetMismatch') }}
          </p>
          <p
            v-else-if="unknownInspectMessage"
            data-testid="designer-unknown-inspect-msg"
            class="m-0 font-medium"
          >
            {{ unknownInspectMessage }}
          </p>
          <p
            v-else-if="isUnknownReconnectedSameEndpoint"
            data-testid="designer-unknown-reconnected-msg"
            class="m-0 font-medium"
          >
            {{ t('tools.designer.unknownReconnectedMsg') }}
          </p>
          <p v-else class="m-0">
            {{ t('tools.designer.unknownDefaultPrompt') }}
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
          {{ t('tools.designer.viewReportBtn') }}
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
          {{ isUnknownReconnectedSameEndpoint ? t('tools.designer.recheckSameEndpointBtn') : t('tools.designer.verifyTargetBtn') }}
        </button>
        <button
          type="button"
          data-testid="designer-unknown-ack-btn"
          class="btn btn-danger btn-sm"
          :disabled="!canAcknowledgeUnknown || verifyingUnknown || applying"
          :title="
            !isUnknownEndpointMatching
              ? t('tools.designer.unknownAckMismatchTitle')
              : !canAcknowledgeUnknown
                ? t('tools.designer.unknownAckNeedVerifyTitle')
                : t('tools.designer.unknownAckReadyTitle')
          "
          @click="acknowledgeUnknownOutcome"
        >
          {{ t('tools.designer.unknownAckBtn') }}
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
            t('tools.designer.staleFallbackNotice')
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
        {{ t('tools.designer.reloadLiveBtn') }}
      </button>
    </div>

    <div
      v-if="loadError"
      data-testid="designer-load-error"
      class="px-4 py-2.5 border-b border-danger bg-danger-soft text-danger flex flex-wrap items-center justify-between gap-2 text-xs shrink-0"
    >
      <div class="flex items-center gap-2 min-w-0">
        <AlertOctagon class="w-4 h-4 shrink-0" />
        <span>{{ t('tools.designer.loadErrorPrefix', { message: loadErrorMessage }) }}</span>
      </div>
      <button
        type="button"
        data-testid="designer-load-error-retry-btn"
        class="btn btn-sm shrink-0"
        :disabled="editLocked"
        @click="handleReloadClick"
      >
        <RefreshCw class="w-3.5 h-3.5" />
        {{ t('tools.common.retry') }}
      </button>
    </div>

    <div
      v-if="originalSpec && (originalSpec.unsupportedReasons ?? []).length > 0"
      data-testid="designer-spec-unsupported-banner"
      class="px-4 py-2 border-b border-warning bg-warning-soft/70 text-warning text-xs shrink-0 space-y-1"
    >
      <div class="font-semibold flex items-center gap-1.5">
        <AlertTriangle class="w-3.5 h-3.5 shrink-0" />
        <span>{{ t('tools.designer.specUnsupportedTitle') }}</span>
      </div>
      <ul class="m-0 pl-5 space-y-0.5">
        <li v-for="(reason, rIdx) in originalSpec.unsupportedReasons" :key="rIdx">{{ reason }}</li>
      </ul>
    </div>

    <!-- 6-Tab Navigation Bar -->
    <div
      role="tablist"
      :aria-label="t('tools.designer.tablistAriaLabel')"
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
      <span>{{ t('tools.designer.loadingSpecText', { table: tab.table }) }}</span>
    </div>

    <!-- Tab Body -->
    <div v-else class="flex-1 min-h-0 overflow-y-auto p-4">
      <!-- ==================== TAB 1: Columns ==================== -->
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
              {{ t('tools.designer.addColumnBtn') }}
            </button>
            <span class="text-xs text-ink-muted">
              {{ t('tools.designer.columnsHint') }}
            </span>
          </div>
          <span v-if="primaryKeyCount > 1" class="text-[11px] text-ink-secondary">
            {{ t('tools.designer.compositePkLabel', { count: primaryKeyCount }) }}
          </span>
        </div>

        <datalist :id="`designer-type-presets-${tab.id}`">
          <option v-for="preset in typePresets" :key="preset" :value="preset" />
        </datalist>

        <div class="rounded-lg border border-border overflow-x-auto bg-surface/40">
          <table class="w-full border-collapse text-xs">
            <thead>
              <tr class="border-b border-border bg-subtle/70 text-ink-muted text-[11px] text-left">
                <th class="px-2 py-2 w-16">{{ t('tools.designer.colHeaderOrder') }}</th>
                <th class="px-2 py-2 min-w-[150px]">{{ t('tools.designer.colHeaderName') }}</th>
                <th class="px-2 py-2 min-w-[160px]">{{ t('tools.designer.colHeaderType') }}</th>
                <th class="px-2 py-2 w-14 text-center">{{ t('tools.designer.colHeaderNullable') }}</th>
                <th class="px-2 py-2 w-16 text-center">{{ t('tools.designer.colHeaderPk') }}</th>
                <th class="px-2 py-2 min-w-[155px]">{{ t('tools.designer.colHeaderAuto') }}</th>
                <th class="px-2 py-2 min-w-[150px]">{{ t('tools.designer.colHeaderDefault') }}</th>
                <th class="px-2 py-2 min-w-[140px]">{{ t('tools.designer.colHeaderComment') }}</th>
                <th class="px-2 py-2 w-12 text-center">{{ t('tools.designer.colHeaderAction') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="columns.length === 0">
                <td colspan="9" class="px-4 py-8 text-center text-ink-muted">
                  {{ t('tools.designer.emptyColumns') }}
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
                      :title="t('tools.designer.moveColUpTitle')"
                      @click="moveColumn(idx, -1)"
                    >
                      <ArrowUp class="w-3 h-3" />
                    </button>
                    <button
                      type="button"
                      :data-testid="`designer-col-down-${idx}`"
                      class="btn btn-ghost btn-icon-xs"
                      :disabled="idx === columns.length - 1 || col.isGenerated || editLocked"
                      :title="t('tools.designer.moveColDownTitle')"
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
                      :placeholder="t('tools.designer.colNamePlaceholder')"
                      :disabled="col.isGenerated || editLocked"
                      :title="col.isGenerated ? t('tools.designer.generatedReadOnlyTitle') : ''"
                    />
                    <div class="flex flex-wrap items-center gap-1">
                      <span
                        v-if="col.originalName && col.name !== col.originalName"
                        class="text-[10px] px-1.5 py-0.2 rounded bg-accent-soft text-accent-text font-mono-tabular"
                      >
                        {{ t('tools.designer.originalNameBadge', { name: col.originalName }) }}
                      </span>
                      <span
                        v-if="col.isGenerated"
                        :data-testid="`designer-col-generated-badge-${idx}`"
                        class="inline-flex items-center gap-1 text-[10px] px-1.5 py-0.2 rounded bg-warning-soft text-warning font-medium"
                        :title="t('tools.designer.generatedExprTitle', { expr: col.generatedExpr || '' })"
                      >
                        <Lock class="w-2.5 h-2.5" />
                        {{ t('tools.designer.generatedBadge', { kind: col.generatedStored ? 'STORED' : 'VIRTUAL' }) }}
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
                      :placeholder="t('tools.designer.colTypePlaceholder')"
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
                    :title="col.primaryKey ? t('tools.designer.pkNotNullTitle') : t('tools.designer.allowNullTitle')"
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
                    :placeholder="t('tools.designer.colDefaultPlaceholder')"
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
                    :placeholder="isSQLite ? t('tools.designer.sqliteNoColComment') : t('tools.designer.colCommentPlaceholder')"
                    :disabled="col.isGenerated || isSQLite || editLocked"
                    :title="isSQLite ? t('tools.designer.sqliteNoColComment') : ''"
                  />
                </td>

                <td class="px-2 py-1.5 text-center">
                  <button
                    type="button"
                    :data-testid="`designer-col-remove-${idx}`"
                    class="btn btn-ghost btn-icon-xs text-danger"
                    :disabled="col.isGenerated || editLocked"
                    :title="col.isGenerated ? t('tools.designer.generatedNoRemoveTitle') : t('tools.designer.removeColTitle')"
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

      <!-- ==================== TAB 2: Indexes ==================== -->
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
              {{ t('tools.designer.addIndexBtn') }}
            </button>
            <span class="text-xs text-ink-muted">
              {{ t('tools.designer.indexesHint') }}
            </span>
          </div>
        </div>

        <div class="rounded-lg border border-border overflow-x-auto bg-surface/40">
          <table class="w-full border-collapse text-xs">
            <thead>
              <tr class="border-b border-border bg-subtle/70 text-ink-muted text-[11px] text-left">
                <th class="px-2.5 py-2 min-w-[180px]">{{ t('tools.designer.idxHeaderName') }}</th>
                <th class="px-2.5 py-2 w-20 text-center">UNIQUE</th>
                <th class="px-2.5 py-2 min-w-[260px]">{{ t('tools.designer.idxHeaderColumns') }}</th>
                <th class="px-2.5 py-2 min-w-[140px]">{{ t('tools.designer.idxHeaderMethod') }}</th>
                <th v-if="isPostgres || isSQLite" class="px-2.5 py-2 min-w-[160px]">{{ t('tools.designer.idxHeaderWhere') }}</th>
                <th class="px-2.5 py-2 w-12 text-center">{{ t('tools.designer.colHeaderAction') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="indexes.length === 0">
                <td :colspan="isPostgres || isSQLite ? 6 : 5" class="px-4 py-8 text-center text-ink-muted">
                  {{ t('tools.designer.emptyIndexes') }}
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
                        {{ t('tools.designer.primaryIndexReadOnly') }}
                      </span>
                      <span
                        v-if="idxObj.isExpression"
                        class="text-[10px] px-1.5 py-0.2 rounded bg-warning-soft text-warning"
                        :title="idxObj.rawCreateSql"
                      >
                        {{ t('tools.designer.exprIndexReadOnly') }}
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
                        :title="t('tools.designer.removeColFromIdxTitle')"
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
                      <option value="">{{ t('tools.designer.addColOption') }}</option>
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
                    :placeholder="t('tools.designer.idxWherePlaceholder')"
                    :disabled="idxObj.isPrimary || idxObj.isExpression || editLocked"
                  />
                </td>

                <td class="px-2.5 py-2 text-center">
                  <button
                    type="button"
                    :data-testid="`designer-idx-remove-${i}`"
                    class="btn btn-ghost btn-icon-xs text-danger"
                    :disabled="idxObj.isPrimary || editLocked"
                    :title="idxObj.isPrimary ? t('tools.designer.primaryIdxNoRemoveTitle') : t('tools.designer.removeIdxTitle')"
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

      <!-- ==================== TAB 3: Foreign Keys ==================== -->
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
              {{ t('tools.designer.addFkBtn') }}
            </button>
            <span v-if="isOracle" data-testid="designer-oracle-fk-note" class="text-xs text-warning font-medium">
              {{ t('tools.designer.oracleFkNote') }}
            </span>
            <span v-else class="text-xs text-ink-muted">
              {{ t('tools.designer.fkHint') }}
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
                <th class="px-2.5 py-2 min-w-[150px]">{{ t('tools.designer.fkHeaderName') }}</th>
                <th class="px-2.5 py-2 min-w-[180px]">{{ t('tools.designer.fkHeaderLocalCols') }}</th>
                <th v-if="hasSchemas" class="px-2.5 py-2 min-w-[110px]">{{ t('tools.designer.fkHeaderRefSchema') }}</th>
                <th class="px-2.5 py-2 min-w-[140px]">{{ t('tools.designer.fkHeaderRefTable') }}</th>
                <th class="px-2.5 py-2 min-w-[200px]">{{ t('tools.designer.fkHeaderRefCols') }}</th>
                <th class="px-2.5 py-2 min-w-[130px]">ON UPDATE</th>
                <th class="px-2.5 py-2 min-w-[130px]">ON DELETE</th>
                <th class="px-2.5 py-2 w-12 text-center">{{ t('tools.designer.colHeaderAction') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="foreignKeys.length === 0">
                <td :colspan="hasSchemas ? 8 : 7" class="px-4 py-8 text-center text-ink-muted">
                  {{ t('tools.designer.emptyFks') }}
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
                        :title="t('tools.designer.removeLocalColTitle')"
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
                      <option value="">{{ t('tools.designer.selectColOption') }}</option>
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
                        :title="t('tools.designer.removeRefColTitle')"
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
                        :placeholder="t('tools.designer.refColInputPlaceholder')"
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
                        :title="t('tools.designer.refColAddTitle')"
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
                    :title="isOracle ? t('tools.designer.oracleNoOnUpdateTitle') : t('tools.designer.onUpdateActionTitle')"
                  >
                    <option v-if="isOracle" value="">{{ t('tools.designer.oracleUnsupportedOption') }}</option>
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
                    :title="t('tools.designer.removeFkTitle')"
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

      <!-- ==================== TAB 4: Check Constraints ==================== -->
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
              {{ t('tools.designer.addCheckBtn') }}
            </button>
            <span class="text-xs text-ink-muted">
              {{ t('tools.designer.checksHint') }}
            </span>
          </div>
        </div>

        <div class="rounded-lg border border-border overflow-x-auto bg-surface/40">
          <table class="w-full border-collapse text-xs">
            <thead>
              <tr class="border-b border-border bg-subtle/70 text-ink-muted text-[11px] text-left">
                <th class="px-2.5 py-2 w-60">{{ t('tools.designer.fkHeaderName') }}</th>
                <th class="px-2.5 py-2">{{ t('tools.designer.checkHeaderExpr') }}</th>
                <th class="px-2.5 py-2 w-12 text-center">{{ t('tools.designer.colHeaderAction') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="checks.length === 0">
                <td colspan="3" class="px-4 py-8 text-center text-ink-muted">
                  {{ t('tools.designer.emptyChecks') }}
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
                    :title="t('tools.designer.removeCheckTitle')"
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

      <!-- ==================== TAB 5: Options ==================== -->
      <div v-else-if="tab.activeSection === 'options'" data-testid="designer-panel-options" class="space-y-5 max-w-4xl">
        <!-- Core Table Options -->
        <div class="rounded-lg border border-border bg-surface p-4 space-y-4">
          <div class="font-semibold text-xs text-ink">{{ t('tools.designer.tableBasicOptionsTitle') }}</div>

          <div class="grid grid-cols-1 md:grid-cols-2 gap-4 text-xs">
            <div class="space-y-1">
              <label class="block text-ink-secondary font-medium">
                {{ t('tools.designer.tableNameLabel') }}
                <span
                  v-if="tab.mode === 'alter' && tab.table && draft.table !== tab.table"
                  class="ml-1.5 text-[11px] text-accent-text font-mono-tabular"
                >
                  {{ t('tools.designer.tableRenameHint', { name: tab.table }) }}
                </span>
              </label>
              <input
                v-model="draft.table"
                data-testid="designer-opt-table-name"
                type="text"
                class="input-field input-field-sm w-full font-mono-tabular"
                :placeholder="t('tools.designer.tableNamePlaceholder')"
                :disabled="editLocked"
              />
            </div>

            <template v-if="isMySqlLike">
              <div class="space-y-1">
                <label class="block text-ink-secondary font-medium">{{ t('tools.designer.storageEngineLabel') }}</label>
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
                <label class="block text-ink-secondary font-medium">{{ t('tools.designer.charsetLabel') }}</label>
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
                <label class="block text-ink-secondary font-medium">{{ t('tools.designer.collationLabel') }}</label>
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
                <span class="block text-ink-secondary font-medium">{{ t('tools.designer.sqliteModifiersLabel') }}</span>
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
              {{ t('tools.designer.tableCommentLabel') }}
              <span v-if="isSQLite" class="ml-1 text-[11px] text-ink-muted">{{ t('tools.designer.sqliteNoTableCommentParen') }}</span>
            </label>
            <textarea
              v-model="draft.comment"
              data-testid="designer-opt-comment"
              rows="2"
              class="input-field w-full py-2 h-auto min-h-[60px]"
              :placeholder="isSQLite ? t('tools.designer.sqliteNoTableComment') : t('tools.designer.tableCommentPlaceholder')"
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
              <span>{{ t('tools.designer.dependentPanelTitle') }}</span>
            </div>
            <div class="flex items-center gap-2 text-[11px] text-ink-muted">
              <span>{{ t('tools.designer.tableTriggersCount', { count: triggers.length }) }}</span>
              <span>{{ t('tools.designer.dependentViewsCount', { count: dependentViews.length }) }}</span>
              <span
                v-if="totalInsteadOfTriggers > 0"
                class="px-1.5 py-0.5 rounded bg-warning-soft text-warning font-semibold"
              >
                {{ t('tools.designer.insteadOfTriggersCount', { count: totalInsteadOfTriggers }) }}
              </span>
            </div>
          </div>

          <!-- Attached Table Triggers -->
          <div class="space-y-2">
            <div class="text-[11px] font-semibold text-ink-secondary">{{ t('tools.designer.tableTriggersSubtitle') }}</div>
            <div v-if="triggers.length === 0" class="text-ink-muted">{{ t('tools.designer.emptyTableTriggers') }}</div>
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
              <span class="text-[11px] font-semibold text-ink-secondary">{{ t('tools.designer.dependentViewsSubtitle') }}</span>
              <span v-if="isSQLite && dependentViews.length > 0" class="text-[11px] text-warning">
                {{ t('tools.designer.sqliteRebuildViewsNote') }}
              </span>
            </div>
            <div v-if="dependentViews.length === 0" class="text-ink-muted">{{ t('tools.designer.emptyDependentViews') }}</div>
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
                    {{ t('tools.designer.viewInsteadOfCountBadge', { count: view.insteadOfTriggers?.length ?? 0 }) }}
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
                        {{ t('tools.designer.insteadOfTriggerBadge') }}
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

      <!-- ==================== TAB 6: SQL Preview ==================== -->
      <div v-else data-testid="designer-panel-sql_preview" class="space-y-4 max-w-5xl">
        <!-- Read-Only Inspection Notice -->
        <div
          v-if="isReadOnly"
          data-testid="designer-preview-readonly-banner"
          class="rounded-lg border border-warning bg-warning-soft text-warning px-3.5 py-2.5 text-xs flex items-center gap-2"
        >
          <Shield class="w-4 h-4 shrink-0" />
          <span>{{ t('tools.designer.previewReadOnlyBanner') }}</span>
        </div>

        <!-- Preview Action & Atomicity Bar -->
        <div class="rounded-lg border border-border bg-surface px-4 py-3 flex flex-wrap items-center justify-between gap-3">
          <div class="flex flex-wrap items-center gap-2 text-xs">
            <span class="font-semibold text-ink">{{ t('tools.designer.previewBarTitle') }}</span>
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
              {{ t('tools.designer.stepsCountBadge', { count: (plan.steps ?? []).length }) }}
            </span>
            <span
              v-if="previewOutdated"
              data-testid="designer-preview-outdated-badge"
              class="px-2 py-0.5 rounded-full text-[11px] bg-warning-soft text-warning font-medium"
            >
              {{ t('tools.designer.previewOutdatedBadge') }}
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
              {{ t('tools.designer.refreshPreviewBtn') }}
            </button>

            <button
              type="button"
              data-testid="designer-copy-sql-btn"
              class="btn btn-sm"
              :disabled="!plan || (plan.steps ?? []).length === 0"
              @click="copyAllPreviewSql"
            >
              <Copy class="w-3.5 h-3.5" />
              {{ t('tools.designer.copySqlBtn') }}
            </button>

            <button
              type="button"
              data-testid="designer-apply-btn"
              class="btn btn-sm"
              :class="isProduction ? 'btn-danger' : 'btn-primary'"
              :disabled="applyDisabled"
              :title="applyDisabledReason || t('tools.designer.applyBtnTitle')"
              @click="handleApplyClick"
            >
              <Loader2 v-if="applying" class="w-3.5 h-3.5 animate-spin" />
              <Send v-else class="w-3.5 h-3.5" />
              {{ t('tools.designer.applyBtn') }}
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
            <span>{{ applyError ? t('tools.designer.applyFailed') : t('tools.designer.previewFailed') }}</span>
          </div>
          <p class="m-0 leading-relaxed">{{ previewOrApplyErrorMessage }}</p>
          <p v-if="(applyError || previewError)?.detail" class="m-0 font-mono-tabular text-[11px] opacity-90 break-all">
            {{ (applyError || previewError)?.detail }}
          </p>
        </div>

        <!-- Preview Loading -->
        <div v-if="previewLoading" class="py-12 flex items-center justify-center gap-2 text-xs text-ink-muted">
          <Loader2 class="w-4 h-4 animate-spin text-accent" />
          <span>{{ t('tools.designer.previewLoadingText') }}</span>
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
                  {{ t('tools.designer.sqliteRebuildTitle') }}
                </div>
                <p class="m-0 leading-relaxed">
                  {{ t('tools.designer.sqliteRebuildDesc') }}
                </p>
              </div>
            </div>

            <div
              v-if="(plan.affectedViews ?? []).length > 0"
              data-testid="designer-rebuild-affected-views"
              class="rounded border border-warning/40 bg-canvas/80 text-ink px-3 py-2 space-y-1"
            >
              <div class="text-[11px] font-semibold text-ink-secondary">{{ t('tools.designer.affectedViewsLabel') }}</div>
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
                {{ t('tools.designer.affectedTriggersLabel') }}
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
              <span>{{ t('tools.designer.planBlockersTitle') }}</span>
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
              <span>{{ t('tools.designer.planWarningsTitle') }}</span>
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
            <div>{{ t('tools.designer.planEmptyText') }}</div>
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
                  {{ t('tools.designer.stepHeading', { num: step.index + 1, title: step.title }) }}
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
          <span class="font-semibold text-sm">{{ t('tools.designer.prodConfirmTitle') }}</span>
        </div>
      </template>

      <div class="p-5 space-y-3.5 text-xs">
        <div class="rounded-lg border border-danger bg-danger-soft text-danger p-3 space-y-1">
          <div class="font-semibold">{{ t('tools.designer.prodConfirmBannerTitle') }}</div>
          <p class="m-0 leading-relaxed">
            {{ t('tools.designer.prodConfirmBannerDesc') }}
          </p>
        </div>

        <div class="space-y-1.5">
          <div class="text-ink-secondary">
            {{ t('tools.designer.prodConfirmPrompt') }}
          </div>
          <code
            data-testid="designer-prod-confirm-target"
            class="block px-2.5 py-1.5 rounded border border-border bg-subtle font-mono-tabular text-ink select-all break-all"
          >{{ plan?.confirmTarget || t('tools.designer.prodConfirmMissingTarget') }}</code>
          <input
            v-model="typedConfirm"
            data-testid="designer-prod-confirm-input"
            type="text"
            class="input-field input-field-sm w-full font-mono-tabular"
            :placeholder="t('tools.designer.prodConfirmInputPlaceholder')"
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
            {{ t('tools.common.cancel') }}
          </button>
          <button
            type="button"
            data-testid="designer-prod-confirm-submit"
            class="btn btn-danger"
            :disabled="!isProdConfirmValid || applying"
            @click="submitProdConfirm"
          >
            {{ t('tools.designer.prodConfirmSubmitBtn') }}
          </button>
        </div>
      </template>
    </BaseModal>
  </div>
</template>
