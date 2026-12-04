<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { AlertOctagon, AlertTriangle, Loader2, RefreshCw, ShieldAlert, Trash2 } from 'lucide-vue-next'
import { api, parseAppError } from '@/api/client'
import {
  CleanupAction,
  DDLAtomicity,
  EngineType,
  ErrorCode,
  ObjectKind,
  StepOutcome,
  type AppError,
  type CleanupPreview,
  type MigrationReport,
} from '@/api/types'
import { useConnectionsStore } from '@/stores/connections'
import {
  useSchemaStore,
  type CleanupTargetEvaluation,
  type CleanupTargetRef,
  type SchemaRefreshResult,
} from '@/stores/schema'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore } from '@/stores/workspace'
import { describeRemoval, hasCascadedRemoval } from '@/utils/cleanupReport'
import { envColorHex } from '@/utils/format'
import { runWithSSHChallenges } from '@/utils/sshChallenge'
import BaseModal from './BaseModal.vue'

const uiStore = useUiStore()
const connStore = useConnectionsStore()
const schemaStore = useSchemaStore()
const wsStore = useWorkspaceStore()

const req = computed(() => uiStore.cleanupModal)
const conn = computed(() => (req.value ? connStore.getConnection(req.value.connectionId) : undefined))
const connEpoch = computed(() => (req.value ? connStore.getConnectionEpoch(req.value.connectionId) : 0))
const isProduction = computed(() => conn.value?.envColor === 'red')

const restartIdentity = ref(false)
const cascade = ref(false)
const continueOnError = ref(false)
const typedConfirm = ref('')

const preview = ref<CleanupPreview | null>(null)
const previewLoading = ref(false)
const previewError = ref<AppError | null>(null)
const invalidatedNotice = ref('')
const catalogInvalidatedReason = ref('')
const execUncertainReason = ref('')
const execError = ref<AppError | null>(null)
const initializedForReq = ref<typeof req.value>(null)
const initialEffectiveDb = ref('')
const initialDbEvictSeq = ref(0)
const initialSchemaInvalidationVer = ref(0)
const initialSchemaOid = ref<number | undefined>(undefined)
const initialTargets = ref<CleanupTargetRef[]>([])
const uncertainBoundScope = ref<{
  connEpoch: number
  effectiveDb: string
  dbEvictSeq: number
  schemaInvalidationVer: number
  schemaOid?: number
} | null>(null)
const pendingExecInvalidationReason = ref('')
const uncertainRefreshing = ref(false)

// Structured backend error codes guaranteed to be rejected BEFORE any cleanup SQL is dispatched.
// After step 0 begins executing, executeCleanupInternal always returns a MigrationReport rather than
// an RPC error, and unstructured IPC/transport rejections map to ErrInternal via parseAppError.
const PRE_DISPATCH_ERROR_CODES = new Set<ErrorCode>([
  ErrorCode.ErrInvalidArgument,
  ErrorCode.ErrReadOnlyDenied,
  ErrorCode.ErrUnsupported,
  ErrorCode.ErrNotFound,
  ErrorCode.ErrAuthFailed,
  ErrorCode.ErrConnectionFailed,
  ErrorCode.ErrTunnelFailed,
  ErrorCode.ErrConcurrencyConflict,
  ErrorCode.ErrSchemaChanged,
  ErrorCode.ErrPlanInvalidated,
])

let previewSeq = 0

const explicitTargetNames = computed<string[]>(() => {
  if (!req.value) return []
  if (req.value.action === CleanupAction.CleanupActionTruncate) {
    return req.value.tables ?? []
  }
  return (req.value.objects ?? []).map((o) => o.name)
})

const effectiveEngine = computed<EngineType | undefined>(() => {
  if (preview.value?.engine) return preview.value.engine
  const active = req.value ? connStore.getActive(req.value.connectionId) : undefined
  return active?.detectedType || conn.value?.driver
})

const showRestartIdentity = computed(() => {
  if (req.value?.action !== CleanupAction.CleanupActionTruncate) return false
  return effectiveEngine.value === EngineType.EnginePostgres || effectiveEngine.value === EngineType.EngineSQLite
})

const showCascade = computed(() => {
  return effectiveEngine.value === EngineType.EnginePostgres
})

const showContinueOnError = computed(() => {
  if (explicitTargetNames.value.length <= 1) return false
  if (
    req.value?.action === CleanupAction.CleanupActionTruncate &&
    effectiveEngine.value === EngineType.EnginePostgres
  ) {
    return false
  }
  return true
})

const blockingTabs = computed(() => {
  if (!req.value) return { submitting: [], commitUnknown: [] }
  return wsStore.findBlockingBrowseTabsForCleanup(
    req.value.connectionId,
    req.value.database,
    req.value.schema,
    explicitTargetNames.value,
    Boolean(preview.value?.mayAffectOtherTables),
  )
})

const hasBlockingTabs = computed(
  () => blockingTabs.value.submitting.length > 0 || blockingTabs.value.commitUnknown.length > 0,
)

const isConfirmTextValid = computed(() => {
  if (!isProduction.value) return true
  const expected = preview.value?.confirmTarget ?? ''
  if (!expected) return true
  return typedConfirm.value === expected
})

function evaluateCurrentTargets(): CleanupTargetEvaluation {
  const cur = req.value
  if (!cur) return { status: 'invalidated' }
  return schemaStore.evaluateCleanupTargets({
    connectionId: cur.connectionId,
    database: cur.database,
    schema: cur.schema,
    targets: initialTargets.value,
    initialDbEvictSeq: initialDbEvictSeq.value,
    initialSchemaInvalidationVer: initialSchemaInvalidationVer.value,
    initialSchemaOid: initialSchemaOid.value,
  })
}

function isOriginalScopeStillCurrent(
  targetReq: NonNullable<typeof req.value>,
  opts?: {
    checkConnEpoch?: number
    effectiveDb?: string
    dbEvictSeq?: number
    schemaInvalidationVer?: number
    schemaOid?: number
  },
): boolean {
  const effectiveDb = opts?.effectiveDb ?? initialEffectiveDb.value
  const expectedDbEvictSeq = opts?.dbEvictSeq ?? initialDbEvictSeq.value
  const expectedSchemaVer = opts?.schemaInvalidationVer ?? initialSchemaInvalidationVer.value
  const expectedSchemaOid = opts && 'schemaOid' in opts ? opts.schemaOid : initialSchemaOid.value

  if (
    opts?.checkConnEpoch !== undefined &&
    connStore.getConnectionEpoch(targetReq.connectionId) !== opts.checkConnEpoch
  ) {
    return false
  }
  if (schemaStore.resolveEffectiveDatabase(targetReq.connectionId, targetReq.database) !== effectiveDb) {
    return false
  }
  if (schemaStore.getDatabaseEvictSeq(targetReq.connectionId, effectiveDb) !== expectedDbEvictSeq) {
    return false
  }
  if (
    schemaStore.getSchemaInvalidationVer(targetReq.connectionId, effectiveDb, targetReq.schema) !==
    expectedSchemaVer
  ) {
    return false
  }
  if (expectedSchemaOid !== undefined) {
    const liveOid = schemaStore.getSchemaOid(targetReq.connectionId, effectiveDb, targetReq.schema)
    if (liveOid !== expectedSchemaOid) return false
  }
  return true
}

const originalScopeValid = computed(() => {
  const cur = req.value
  if (!cur || initializedForReq.value !== cur) return true
  return isOriginalScopeStillCurrent(cur)
})

const uncertainScopeValid = computed(() => {
  const cur = req.value
  if (!cur || initializedForReq.value !== cur) return true
  if (uncertainBoundScope.value) {
    return isOriginalScopeStillCurrent(cur, {
      checkConnEpoch: uncertainBoundScope.value.connEpoch,
      effectiveDb: uncertainBoundScope.value.effectiveDb,
      dbEvictSeq: uncertainBoundScope.value.dbEvictSeq,
      schemaInvalidationVer: uncertainBoundScope.value.schemaInvalidationVer,
      schemaOid: uncertainBoundScope.value.schemaOid,
    })
  }
  return isOriginalScopeStillCurrent(cur)
})

function invalidateCurrentModal(reason: string) {
  catalogInvalidatedReason.value =
    reason || '目标目录状态已失效，当前清理确认已作废，请关闭后从最新对象列表重新选择。'
  execUncertainReason.value = ''
  uncertainBoundScope.value = null
  preview.value = null
  previewLoading.value = false
  previewSeq++
  typedConfirm.value = ''
}

function hasObservedMissingOrReplacedTargetInLoadedCatalog(targetReq: NonNullable<typeof req.value>): boolean {
  const effectiveDb = initialEffectiveDb.value
  const oKey = schemaStore.objKey(targetReq.connectionId, effectiveDb, targetReq.schema)
  const objEntry = schemaStore.objectsMap[oKey]
  if (!objEntry || !objEntry.loaded || objEntry.loading || objEntry.error) {
    return false
  }
  const checkOid =
    effectiveEngine.value === EngineType.EnginePostgres || effectiveEngine.value === EngineType.EngineOracle
  for (const target of initialTargets.value) {
    const found = schemaStore.findCatalogObject(
      targetReq.connectionId,
      effectiveDb,
      targetReq.schema,
      target.kind,
      target.name,
    )
    if (!found.exists) return true
    if (checkOid && target.initialOid !== undefined && found.oid !== undefined && found.oid !== target.initialOid) {
      return true
    }
  }
  return false
}

const catalogEval = computed<CleanupTargetEvaluation>(() => evaluateCurrentTargets())
const isCatalogRefreshing = computed(() => catalogEval.value.status === 'refreshing')
const catalogFailedReason = computed(() =>
  catalogEval.value.status === 'failed' ? catalogEval.value.reason || '目录加载失败，请重新加载对象列表后再选择。' : '',
)

const persistentUncertain = computed(() => {
  const cur = req.value
  if (!cur) return null
  return schemaStore.getScopeCleanupUncertain(cur.connectionId, cur.database, cur.schema)
})
const activeUncertainReason = computed(() => execUncertainReason.value || persistentUncertain.value?.reason || '')

const isOriginalCatalogReadyForAck = computed(() => {
  const cur = req.value
  if (!cur || initializedForReq.value !== cur || catalogInvalidatedReason.value) return false
  if (!uncertainScopeValid.value || !isOriginalScopeStillCurrent(cur)) return false
  const oKey = schemaStore.objKey(cur.connectionId, initialEffectiveDb.value, cur.schema)
  const objEntry = schemaStore.objectsMap[oKey]
  if (!objEntry || !objEntry.loaded || objEntry.loading || objEntry.error) return false
  return catalogEval.value.status === 'valid'
})

const uncertainAckBlockHint = computed(() => {
  if (isOriginalCatalogReadyForAck.value) return ''
  if (uncertainRefreshing.value || isCatalogRefreshing.value) {
    return '正在刷新对象列表以核对目标最新状态，请稍候...'
  }
  if (catalogFailedReason.value) {
    return '对象列表刷新失败，请先重新刷新并确认目标现状后再解除警告。'
  }
  const cur = req.value
  if (cur) {
    const oKey = schemaStore.objKey(cur.connectionId, initialEffectiveDb.value, cur.schema)
    const objEntry = schemaStore.objectsMap[oKey]
    if (objEntry?.loaded && !objEntry.loading && !objEntry.error && catalogEval.value.status === 'invalidated') {
      return '对象列表已刷新，但当前弹窗缺少原对象物理标识；请关闭弹窗并从最新对象列表重新选择以核对后再解除警告。'
    }
  }
  return '请先点击“刷新对象列表”并核对目标实际状态，确认无误后再解除警告。'
})

const canExecute = computed(() => {
  return Boolean(
    req.value &&
      preview.value &&
      !previewLoading.value &&
      !previewError.value &&
      !catalogInvalidatedReason.value &&
      !activeUncertainReason.value &&
      catalogEval.value.status === 'valid' &&
      !uiStore.cleanupExecuting &&
      !hasBlockingTabs.value &&
      isConfirmTextValid.value,
  )
})

const modalTitle = computed(() => {
  const count = explicitTargetNames.value.length
  if (req.value?.action === CleanupAction.CleanupActionTruncate) {
    return count > 1 ? `批量清空 ${count} 张表` : `清空表 ${explicitTargetNames.value[0] ?? ''}`
  }
  return count > 1 ? `批量删除 ${count} 个对象` : `删除对象 ${explicitTargetNames.value[0] ?? ''}`
})

const atomicityLabel = computed(() => {
  const isOracle = effectiveEngine.value === EngineType.EngineOracle
  switch (preview.value?.planAtomicity) {
    case DDLAtomicity.AtomicityTransactional:
      return '单表事务保护'
    case DDLAtomicity.AtomicitySingleStmt:
      return isOracle ? 'Oracle 单语句 DDL (隐式提交，不可回滚)' : '单语句原子执行'
    case DDLAtomicity.AtomicityNonAtomic:
      return isOracle
        ? 'Oracle 非原子逐项 DDL (每步隐式提交，不支持整批回滚)'
        : '非原子逐项执行 (不支持整批回滚)'
    default:
      return ''
  }
})

const targetSummary = computed(() => {
  if (!req.value) return ''
  const snap = preview.value?.targetSnapshot
  if (snap?.filePath) {
    return snap.filePath
  }
  const parts: string[] = []
  if (snap?.host) {
    parts.push(snap.port ? `${snap.host}:${snap.port}` : snap.host)
  }
  if (snap?.database || req.value.database) {
    parts.push(snap?.database || req.value.database)
  }
  if (snap?.schema || req.value.schema) {
    parts.push(snap?.schema || req.value.schema)
  }
  return parts.join(' / ')
})

async function loadPreview() {
  const currentReq = req.value
  if (!currentReq) return
  const seq = ++previewSeq
  previewLoading.value = true
  previewError.value = null
  execError.value = null

  try {
    const res = await api.previewCleanup({
      action: currentReq.action,
      connectionId: currentReq.connectionId,
      database: currentReq.database,
      schema: currentReq.schema,
      tables: currentReq.tables,
      objects: currentReq.objects,
      restartIdentity: restartIdentity.value,
      cascade: cascade.value,
      continueOnError: continueOnError.value,
    })
    if (seq !== previewSeq || !req.value) return
    const prevConfirmTarget = preview.value?.confirmTarget ?? ''
    preview.value = res
    if (prevConfirmTarget && prevConfirmTarget !== res.confirmTarget) {
      typedConfirm.value = ''
    }
  } catch (err) {
    if (seq !== previewSeq || !req.value) return
    preview.value = null
    previewError.value = parseAppError(err)
  } finally {
    if (seq === previewSeq) {
      previewLoading.value = false
    }
  }
}

watch(
  req,
  (next) => {
    previewSeq++
    previewLoading.value = false
    preview.value = null
    previewError.value = null
    execError.value = null
    execUncertainReason.value = ''
    uncertainBoundScope.value = null
    pendingExecInvalidationReason.value = ''
    uncertainRefreshing.value = false
    invalidatedNotice.value = ''
    catalogInvalidatedReason.value = ''
    typedConfirm.value = ''
    restartIdentity.value = false
    cascade.value = false
    continueOnError.value = false
    if (next) {
      captureInitialTargetRefs(next)
      initializedForReq.value = next
      if (!schemaStore.getScopeCleanupUncertain(next.connectionId, next.database, next.schema)) {
        void loadPreview()
      }
    } else {
      initializedForReq.value = null
      initialEffectiveDb.value = ''
      initialDbEvictSeq.value = 0
      initialSchemaInvalidationVer.value = 0
      initialSchemaOid.value = undefined
      initialTargets.value = []
    }
  },
  { immediate: true },
)

function captureInitialTargetRefs(next: NonNullable<typeof req.value>) {
  const effectiveDb = schemaStore.resolveEffectiveDatabase(next.connectionId, next.database)
  initialEffectiveDb.value = effectiveDb
  initialDbEvictSeq.value = schemaStore.getDatabaseEvictSeq(next.connectionId, effectiveDb)
  initialSchemaInvalidationVer.value = schemaStore.getSchemaInvalidationVer(
    next.connectionId,
    effectiveDb,
    next.schema,
  )
  initialSchemaOid.value = next.schema
    ? schemaStore.getSchemaOid(next.connectionId, effectiveDb, next.schema)
    : undefined
  const rawRefs: Array<{ kind: ObjectKind; name: string }> =
    next.action === CleanupAction.CleanupActionTruncate
      ? (next.tables ?? []).map((name) => ({ kind: ObjectKind.ObjectTable, name }))
      : (next.objects ?? []).map((o) => ({ kind: o.kind, name: o.name }))
  initialTargets.value = rawRefs.map((t) => ({
    kind: t.kind,
    name: t.name,
    initialOid: schemaStore.findCatalogObject(next.connectionId, effectiveDb, next.schema, t.kind, t.name).oid,
  }))
}

async function refreshCatalogForUncertain() {
  const cur = req.value
  if (!cur || uiStore.cleanupExecuting || uncertainRefreshing.value || catalogInvalidatedReason.value) return
  const effectiveDb = initialEffectiveDb.value
  uncertainRefreshing.value = true
  try {
    const active = connStore.getActive(cur.connectionId)
    if (
      active?.capabilities.hasSchemas &&
      effectiveDb &&
      cur.schema &&
      !schemaStore.hasFreshSchemas(cur.connectionId, effectiveDb)
    ) {
      await schemaStore.loadSchemas(cur.connectionId, effectiveDb, true)
    }
    if (req.value !== cur || catalogInvalidatedReason.value || !isOriginalScopeStillCurrent(cur)) return
    await schemaStore.loadObjects(cur.connectionId, effectiveDb, cur.schema, true)
  } catch {
    // Store loaders already record the failure state and surface a toast; keep uncertain warning active.
  } finally {
    uncertainRefreshing.value = false
  }
}

function acknowledgeUncertainCleanup() {
  const cur = req.value
  if (!cur || uiStore.cleanupExecuting || catalogInvalidatedReason.value) return
  if (
    !uncertainScopeValid.value ||
    !isOriginalScopeStillCurrent(cur) ||
    hasObservedMissingOrReplacedTargetInLoadedCatalog(cur)
  ) {
    invalidateCurrentModal(
      '原清理目标所属连接、数据库、Schema 或对象状态已变化或被重建；当前确认已作废，请关闭弹窗并从最新对象列表重新选择。',
    )
    return
  }
  // Never clear persisted uncertainty until a valid, loaded object list for the original scope confirms the targets.
  if (!isOriginalCatalogReadyForAck.value) {
    return
  }
  schemaStore.clearScopeCleanupUncertain(cur.connectionId, cur.database, cur.schema)
  execUncertainReason.value = ''
  uncertainBoundScope.value = null
  execError.value = null
  catalogInvalidatedReason.value = ''
  void loadPreview()
}

// Even while an uncertain-outcome banner is active, invalidate the obsolete dialog immediately if
// the originally selected database or schema (or bound uncertain scope) is invalidated or replaced,
// so the acknowledgment button disappears and can never adopt replacement objects.
watch(
  [originalScopeValid, uncertainScopeValid],
  ([origOk, uncertainOk]) => {
    const cur = req.value
    if (!cur || initializedForReq.value !== cur || catalogInvalidatedReason.value) return
    if (origOk && uncertainOk) return
    const reason = '目标数据库或 Schema 已失效或已被重建，当前清理确认已作废，请关闭弹窗并从最新对象列表重新选择。'
    if (uiStore.cleanupExecuting) {
      if (!pendingExecInvalidationReason.value) {
        pendingExecInvalidationReason.value = reason
      }
      return
    }
    invalidateCurrentModal(reason)
  },
  { flush: 'sync' },
)

// Subscribe to unified catalog target evaluation so if a background refresh removes, replaces (OID change),
// or changes the kind of any target while the confirmation modal is open (including while cleanupExecuting
// holds the lock during SSH prompts), the stale preview is invalidated (deferred until lock release if busy).
watch(
  catalogEval,
  (evalRes) => {
    const cur = req.value
    if (!cur || initializedForReq.value !== cur || catalogInvalidatedReason.value) return
    if (evalRes.status !== 'invalidated') return
    if (uiStore.cleanupExecuting) {
      // Ignore our own markScopeCleanupUncertain cache eviction (execUncertainReason is set right before it).
      if (!execUncertainReason.value && !pendingExecInvalidationReason.value) {
        pendingExecInvalidationReason.value =
          evalRes.reason || '目标目录状态已失效，当前清理确认已作废，请关闭后从最新对象列表重新选择。'
      }
      return
    }
    if (activeUncertainReason.value) {
      // Ignore unloaded/refreshing caches evicted by markScopeCleanupUncertain, but if a
      // successfully loaded catalog observes any originally selected target absent (or
      // kind/OID replaced), invalidate this old dialog immediately so acknowledgment can
      // never rebind it to a later same-name replacement table.
      if (hasObservedMissingOrReplacedTargetInLoadedCatalog(cur)) {
        invalidateCurrentModal(
          evalRes.reason ||
            '核对期间已观测到原目标对象缺失、类型变化或已被重建；当前确认已作废，请关闭弹窗并从最新对象列表重新选择。',
        )
      }
      return
    }
    invalidateCurrentModal(
      evalRes.reason || '目标目录状态已失效，当前清理确认已作废，请关闭后从最新对象列表重新选择。',
    )
  },
  { flush: 'sync' },
)

watch([restartIdentity, cascade, continueOnError], () => {
  if (!req.value || catalogInvalidatedReason.value || activeUncertainReason.value) return
  invalidatedNotice.value = ''
  void loadPreview()
})

watch(connEpoch, (next, prev) => {
  if (!req.value || next === prev || uiStore.cleanupExecuting || activeUncertainReason.value) return
  invalidatedNotice.value = '检测到连接配置或状态已变化，已自动重新拉取最新预览，请核对目标与 SQL。'
  typedConfirm.value = ''
  void loadPreview()
})

function handleClose() {
  if (uiStore.cleanupExecuting) return
  uiStore.closeCleanupModal()
}

async function handleExecute() {
  const currentReq = req.value
  const currentPreview = preview.value
  if (!currentReq || !currentPreview || !canExecute.value) return

  const capturedConnEpoch = connStore.getConnectionEpoch(currentReq.connectionId)
  const capturedEffectiveDb = initialEffectiveDb.value
  const capturedDbEvictSeq = initialDbEvictSeq.value
  const capturedSchemaInvalidationVer = initialSchemaInvalidationVer.value
  const capturedSchemaOid = initialSchemaOid.value
  const isConnAndDbStillCurrent = () =>
    connStore.getConnectionEpoch(currentReq.connectionId) === capturedConnEpoch &&
    schemaStore.resolveEffectiveDatabase(currentReq.connectionId, currentReq.database) === capturedEffectiveDb &&
    schemaStore.getDatabaseEvictSeq(currentReq.connectionId, capturedEffectiveDb) === capturedDbEvictSeq
  const isTargetScopeStillCurrent = () =>
    isConnAndDbStillCurrent() &&
    isOriginalScopeStillCurrent(currentReq, {
      effectiveDb: capturedEffectiveDb,
      dbEvictSeq: capturedDbEvictSeq,
      schemaInvalidationVer: capturedSchemaInvalidationVer,
      schemaOid: capturedSchemaOid,
    })
  const snapshot = currentPreview.targetSnapshot
  const userConfirmText = typedConfirm.value
  const targetsForBlock = [...explicitTargetNames.value]
  const mayAffectOther = Boolean(currentPreview.mayAffectOtherTables)

  type DispatchCheck =
    | { ok: true }
    | { ok: false; kind: 'conn_changed' | 'catalog_invalidated' | 'catalog_not_ready' | 'blocking_tabs'; reason: string }

  const checkDispatchPreconditions = (): DispatchCheck => {
    if (uiStore.cleanupModal !== currentReq || connStore.getConnectionEpoch(currentReq.connectionId) !== capturedConnEpoch) {
      return {
        ok: false,
        kind: 'conn_changed',
        reason: '连接状态或配置已变化，已中止执行，请核对最新预览后再确认。',
      }
    }
    if (pendingExecInvalidationReason.value) {
      return {
        ok: false,
        kind: 'catalog_invalidated',
        reason: pendingExecInvalidationReason.value,
      }
    }
    if (!isTargetScopeStillCurrent()) {
      return {
        ok: false,
        kind: 'catalog_invalidated',
        reason: '目标数据库或 Schema 已失效或被重建，当前清理确认已作废，请关闭后从最新对象列表重新选择。',
      }
    }
    if (catalogInvalidatedReason.value) {
      return {
        ok: false,
        kind: 'catalog_invalidated',
        reason: catalogInvalidatedReason.value,
      }
    }
    const evalRes = evaluateCurrentTargets()
    if (evalRes.status !== 'valid') {
      return {
        ok: false,
        kind: evalRes.status === 'invalidated' ? 'catalog_invalidated' : 'catalog_not_ready',
        reason:
          evalRes.reason ||
          (evalRes.status === 'invalidated'
            ? '目标目录已变化，当前清理确认已失效，请关闭后从最新对象列表重新选择。'
            : '目录状态尚未就绪，暂不能执行清理。'),
      }
    }
    const latestBlock = wsStore.findBlockingBrowseTabsForCleanup(
      currentReq.connectionId,
      currentReq.database,
      currentReq.schema,
      targetsForBlock,
      mayAffectOther,
    )
    if (latestBlock.submitting.length > 0 || latestBlock.commitUnknown.length > 0) {
      const names = [...latestBlock.submitting, ...latestBlock.commitUnknown].map((t) => t.title).join('、')
      return {
        ok: false,
        kind: 'blocking_tabs',
        reason: `等待期间出现正在提交或结果未知的表浏览页 (${names})，已中止本次清理派发，请先核对相关标签页。`,
      }
    }
    return { ok: true }
  }

  // Re-verify connection epoch, catalog validity, and blocking tabs right before first RPC dispatch.
  const preDispatch = checkDispatchPreconditions()
  if (!preDispatch.ok) {
    if (preDispatch.kind === 'catalog_invalidated') {
      catalogInvalidatedReason.value = preDispatch.reason
      preview.value = null
      previewLoading.value = false
      previewSeq++
    } else if (preDispatch.kind === 'blocking_tabs' || preDispatch.kind === 'catalog_not_ready') {
      execError.value = { code: ErrorCode.ErrPlanInvalidated, message: preDispatch.reason, retrySafe: false }
    }
    return
  }

  pendingExecInvalidationReason.value = ''
  const applyPendingOrCurrentInvalidation = () => {
    if (uiStore.cleanupModal !== currentReq || catalogInvalidatedReason.value) return
    if (execUncertainReason.value) {
      if (!uncertainScopeValid.value) {
        invalidateCurrentModal(
          '原清理目标所属连接、数据库或 Schema 已变化或被重建；当前确认已作废，请关闭弹窗并从最新对象列表重新选择。',
        )
      }
      return
    }
    if (pendingExecInvalidationReason.value) {
      invalidateCurrentModal(pendingExecInvalidationReason.value)
      return
    }
    if (!isTargetScopeStillCurrent()) {
      invalidateCurrentModal(
        '执行等待期间目标数据库或 Schema 已失效或被重建，当前清理确认已作废，请关闭后从最新对象列表重新选择。',
      )
      return
    }
    const postEval = evaluateCurrentTargets()
    if (postEval.status === 'invalidated') {
      invalidateCurrentModal(
        postEval.reason || '目标目录状态已失效，当前清理确认已作废，请关闭后从最新对象列表重新选择。',
      )
    }
  }
  const execToken = uiStore.beginCleanupExecution()
  execError.value = null
  invalidatedNotice.value = ''

  try {
    const outcome = await runWithSSHChallenges<MigrationReport>({
      run: async (secret) => {
        if (currentReq.action === CleanupAction.CleanupActionTruncate) {
          const payload = {
            connectionId: currentReq.connectionId,
            database: currentReq.database,
            schema: currentReq.schema,
            tables: currentReq.tables ?? [],
            restartIdentity: restartIdentity.value,
            cascade: cascade.value,
            continueOnError: continueOnError.value,
            targetSnapshot: snapshot,
            confirmText: userConfirmText,
          }
          return secret
            ? api.truncateTablesWithSSHSecret(payload, secret.secret, secret.saveSecret)
            : api.truncateTables(payload)
        }
        const payload = {
          connectionId: currentReq.connectionId,
          database: currentReq.database,
          schema: currentReq.schema,
          objects: currentReq.objects ?? [],
          cascade: cascade.value,
          continueOnError: continueOnError.value,
          targetSnapshot: snapshot,
          confirmText: userConfirmText,
        }
        return secret
          ? api.dropObjectsWithSSHSecret(payload, secret.secret, secret.saveSecret)
          : api.dropObjects(payload)
      },
      isStillCurrent: () => uiStore.cleanupModal === currentReq,
      // Share the exact same dispatch preconditions (connection epoch, catalog target validity, and blocking tabs)
      // before issuing any SSH challenge retry, while allowing already-dispatched RPCs to receive their real report.
      canRetry: () => checkDispatchPreconditions().ok,
      onTrustHostKey: (hostPort, algorithm, fingerprint) =>
        api.trustSSHHostKey(hostPort, algorithm, fingerprint),
      onCredentialSaved: () => {
        void connStore.loadConnections()
      },
    })

    if (!outcome.ok) {
      if (outcome.failedStage === 'target_changed_before_retry') {
        const retryCheck = checkDispatchPreconditions()
        if (!retryCheck.ok && retryCheck.kind === 'blocking_tabs') {
          execError.value = { code: ErrorCode.ErrPlanInvalidated, message: retryCheck.reason, retrySafe: false }
        } else if (!retryCheck.ok && retryCheck.kind === 'conn_changed') {
          invalidatedNotice.value = retryCheck.reason
          typedConfirm.value = ''
          void loadPreview()
        } else if (!retryCheck.ok && retryCheck.kind === 'catalog_not_ready') {
          // Transient catalog refresh/failure: keep preview intact so once catalog settles and
          // confirms targets are still valid, user can continue without reopening the modal.
          execError.value = { code: ErrorCode.ErrPlanInvalidated, message: retryCheck.reason, retrySafe: false }
        } else {
          catalogInvalidatedReason.value =
            (!retryCheck.ok ? retryCheck.reason : '') ||
            'SSH 验证重试前目录状态已变化，已中止执行，请关闭后从最新对象列表重新选择。'
          preview.value = null
          previewLoading.value = false
          previewSeq++
        }
        return
      }
      if (outcome.canceled || outcome.aborted) {
        applyPendingOrCurrentInvalidation()
        return
      }
      const appErr = outcome.error
      if (appErr?.code === ErrorCode.ErrPlanInvalidated) {
        invalidatedNotice.value = `${appErr.message}。已自动重新预览最新目标，请核对后再确认。`
        typedConfirm.value = ''
        void loadPreview()
        return
      }
      const parsedErr = appErr ?? parseAppError(new Error('执行清理操作失败'))
      execError.value = parsedErr
      if (outcome.failedStage !== 'trust_host_key' && !PRE_DISPATCH_ERROR_CODES.has(parsedErr.code)) {
        // Generic / transport / unknown RPC rejection may occur after backend already began dispatching.
        // When the target connection/database/schema scope is still current, persist the uncertain-outcome
        // gate across modal close/reopen, evict stale cached objects, mark affected browse tabs stale,
        // and require explicit refresh + user acknowledgment rather than blind replay.
        // When the scope is already obsolete (reset/reconnect, DB eviction, or PG schema replacement),
        // never overwrite new-lifetime state and never offer acknowledgment in this obsolete dialog:
        // invalidate the modal so the user must close and make a fresh selection.
        if (isTargetScopeStillCurrent()) {
          const reason =
            '清理请求可能已派发但未收到明确执行报告，当前预览已作废。请刷新对象列表并核对目标实际状态，确认后再解除警告，切勿直接重复执行。'
          const hadPendingInvalidation = pendingExecInvalidationReason.value
          if (!hadPendingInvalidation) {
            execUncertainReason.value = reason
            uncertainBoundScope.value = {
              connEpoch: capturedConnEpoch,
              effectiveDb: capturedEffectiveDb,
              dbEvictSeq: capturedDbEvictSeq,
              schemaInvalidationVer: capturedSchemaInvalidationVer,
              schemaOid: capturedSchemaOid,
            }
          }
          schemaStore.markScopeCleanupUncertain(
            currentReq.connectionId,
            capturedEffectiveDb,
            currentReq.schema,
            {
              reason,
              targets: targetsForBlock,
              errorMessage: parsedErr.message,
            },
            capturedConnEpoch,
            capturedDbEvictSeq,
            capturedSchemaInvalidationVer,
            capturedSchemaOid,
          )
          if (mayAffectOther) {
            schemaStore.invalidateDatabaseOtherSchemas(currentReq.connectionId, capturedEffectiveDb, currentReq.schema)
          }
          wsStore.markBrowseTabsUncertainForCleanup(
            currentReq.connectionId,
            capturedEffectiveDb,
            currentReq.schema,
            targetsForBlock,
            mayAffectOther,
          )
          if (hadPendingInvalidation) {
            invalidateCurrentModal(hadPendingInvalidation)
            return
          }
        } else {
          if (mayAffectOther && isConnAndDbStillCurrent()) {
            if (currentReq.action === CleanupAction.CleanupActionDrop) {
              schemaStore.invalidateDatabaseOtherSchemas(currentReq.connectionId, capturedEffectiveDb, currentReq.schema)
            }
            wsStore.markOtherSchemaBrowseTabsStaleForCleanup(
              currentReq.connectionId,
              capturedEffectiveDb,
              currentReq.schema,
              '同库执行了可能波及其他表的清理操作且未收到明确报告，当前页数据可能已变化，已保留本地草稿，请重新读取表数据。',
            )
          }
          invalidateCurrentModal(
            '旧清理请求未收到明确执行报告，且期间连接状态、目标数据库或 Schema 已变化；当前确认已作废，请关闭弹窗并核对最新对象后重新选择。',
          )
          return
        }
        preview.value = null
        previewLoading.value = false
        previewSeq++
        typedConfirm.value = ''
      }
      return
    }

    const report = outcome.value
    const capturedTargetSummary = [conn.value?.name || currentReq.connectionId, targetSummary.value]
      .filter(Boolean)
      .join(' · ')

    // Update the affected tabs and publish this report synchronously, while the cleanup lock is still held:
    // another cleanup can only start after the release below, so its report can never be replaced by this
    // one. The catalog reload continues in the background and only updates caches.
    const targetScopeCurrent = isTargetScopeStillCurrent()
    const catalogRefresh = targetScopeCurrent
      ? wsStore.applyCleanupReport(currentReq.connectionId, capturedEffectiveDb, currentReq.schema, report)
      : null
    if (!targetScopeCurrent && isConnAndDbStillCurrent()) {
      const anyAppliedOrUnknown = (report.stepResults ?? []).some(
        (step) => step.outcome === StepOutcome.StepApplied || step.outcome === StepOutcome.StepOutcomeUnknown,
      )
      if (anyAppliedOrUnknown && report.mayAffectOtherTables) {
        if (report.action === CleanupAction.CleanupActionDrop) {
          schemaStore.invalidateDatabaseOtherSchemas(currentReq.connectionId, capturedEffectiveDb, currentReq.schema)
        }
        wsStore.markOtherSchemaBrowseTabsStaleForCleanup(
          currentReq.connectionId,
          capturedEffectiveDb,
          currentReq.schema,
          '同库执行了可能波及其他表的清理操作，当前页数据可能已变化，已保留本地草稿，请重新读取表数据。',
        )
      }
    }

    if (report.saveWarning) {
      uiStore.notify('warning', 'SSH 凭据保存提示', report.saveWarning, 6000)
    }

    if (report.overallStatus === 'succeeded') {
      const verb = currentReq.action === CleanupAction.CleanupActionTruncate ? '清空' : '删除'
      // A step whose targets an earlier step removed sent nothing, so it is not counted as executed.
      const removal = describeRemoval(report)
      const detail = removal && hasCascadedRemoval(report) ? removal : `共执行 ${report.succeededCount} 步`
      uiStore.notify('success', `${verb}完成`, detail)
      void notifyCatalogRefresh(catalogRefresh, capturedTargetSummary)
    } else {
      uiStore.openDdlReportModal({
        connectionId: currentReq.connectionId,
        database: currentReq.database,
        schema: currentReq.schema,
        report,
        targetSnapshot: snapshot,
        connEpoch: capturedConnEpoch,
        targetSummary: capturedTargetSummary,
      })
    }
    uiStore.endCleanupExecution(execToken)
    uiStore.closeCleanupModal()
  } finally {
    uiStore.endCleanupExecution(execToken)
    applyPendingOrCurrentInvalidation()
    pendingExecInvalidationReason.value = ''
  }
}

// The database result of a successful cleanup is already reported; this only tells which caches were
// refreshed after it, naming whatever actually failed. Each cache is judged when the notice is shown: once a
// newer load of it has taken over (another cleanup, a SQL DDL, a manual reload), that load's owner reports it,
// so this one neither claims the cache was refreshed nor warns about it. A failed object list reload was
// already announced once by the loader, naming its scope, and is not repeated here. No reload at all (the
// connection changed meanwhile) counts as an object list that was not refreshed.
async function notifyCatalogRefresh(refresh: Promise<SchemaRefreshResult> | null, target: string) {
  if (!refresh) {
    uiStore.notify('warning', '对象列表未能自动刷新', `数据库操作已完成，请手动刷新 ${target} 的对象列表`)
    return
  }
  const { objects, catalog } = (await refresh).current()
  if (catalog === 'failed') {
    const detail =
      objects === 'refreshed'
        ? `对象列表已刷新；${target} 的补全目录会在下次使用时重新加载`
        : `${target} 的补全目录会在下次使用时重新加载`
    uiStore.notify('warning', 'SQL 补全目录未能自动刷新', detail)
  } else if (objects === 'refreshed') {
    uiStore.notify('info', '已刷新对象列表', target)
  }
}
</script>

<template>
  <BaseModal
    :open="Boolean(req)"
    max-width-class="max-w-2xl"
    max-height-class="max-h-[86vh]"
    z-index-class="z-50"
    test-id="cleanup-confirm-modal"
    @close="handleClose"
  >
    <template #header>
      <div class="flex items-center gap-2 min-w-0">
        <span
          class="w-2.5 h-2.5 rounded-full shrink-0"
          :style="{ background: envColorHex(conn?.envColor) }"
        />
        <AlertOctagon v-if="isProduction || cascade" class="w-4 h-4 shrink-0 text-danger" />
        <Trash2 v-else class="w-4 h-4 shrink-0 text-warning" />
        <span class="font-semibold text-sm text-ink truncate">{{ modalTitle }}</span>
        <span
          v-if="isProduction"
          class="px-1.5 py-0.5 rounded text-[11px] font-semibold bg-danger-soft text-danger shrink-0"
        >
          生产环境
        </span>
      </div>
    </template>

    <div v-if="req" class="p-5 space-y-4 overflow-y-auto text-xs">
      <!-- Target Identity Strip -->
      <div class="rounded-lg border border-border bg-subtle px-3 py-2 flex flex-wrap items-center justify-between gap-2">
        <div class="min-w-0">
          <span class="text-ink-muted">执行目标：</span>
          <span class="font-medium text-ink">{{ conn?.name || req.connectionId }}</span>
          <span v-if="targetSummary" class="font-mono-tabular text-ink-secondary"> · {{ targetSummary }}</span>
        </div>
        <span
          v-if="atomicityLabel"
          data-testid="cleanup-atomicity-badge"
          class="px-2 py-0.5 rounded-full text-[11px] font-medium bg-canvas border border-border text-ink-secondary shrink-0"
        >
          {{ atomicityLabel }}
        </span>
      </div>

      <!-- Catalog Invalidated / Failed / Refreshing Notice -->
      <div
        v-if="catalogInvalidatedReason || (!activeUncertainReason && catalogEval.status === 'invalidated')"
        data-testid="cleanup-catalog-invalidated-banner"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2 flex items-start gap-2"
      >
        <AlertTriangle class="w-4 h-4 shrink-0 mt-0.5" />
        <span>{{ catalogInvalidatedReason || catalogEval.reason }}</span>
      </div>
      <div
        v-else-if="!catalogInvalidatedReason && !activeUncertainReason && catalogFailedReason"
        data-testid="cleanup-catalog-failed-banner"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2 flex items-start gap-2"
      >
        <AlertOctagon class="w-4 h-4 shrink-0 mt-0.5" />
        <span>{{ catalogFailedReason }}</span>
      </div>
      <div
        v-else-if="!catalogInvalidatedReason && !activeUncertainReason && isCatalogRefreshing"
        data-testid="cleanup-catalog-refreshing-banner"
        class="rounded-lg border border-warning bg-warning-soft text-warning px-3 py-2 flex items-center gap-2"
      >
        <Loader2 class="w-4 h-4 shrink-0 animate-spin" />
        <span>目录正在刷新中，已暂缓危险操作，请等待刷新完成后核对目标再执行。</span>
      </div>

      <!-- Plan Invalidated Notice -->
      <div
        v-if="invalidatedNotice"
        data-testid="cleanup-invalidated-banner"
        class="rounded-lg border border-warning bg-warning-soft text-warning px-3 py-2 flex items-start gap-2"
      >
        <AlertTriangle class="w-4 h-4 shrink-0 mt-0.5" />
        <span>{{ invalidatedNotice }}</span>
      </div>

      <!-- Pre-execution Blocking Open Browse Tabs -->
      <div
        v-if="hasBlockingTabs"
        data-testid="cleanup-blocking-tabs-banner"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 space-y-1"
      >
        <div class="font-semibold flex items-center gap-1.5">
          <ShieldAlert class="w-4 h-4 shrink-0" />
          已阻断执行：当前存在未收尾的表格提交状态
        </div>
        <p v-if="blockingTabs.submitting.length > 0" class="m-0">
          正在提交中的表：{{ blockingTabs.submitting.map((t) => t.title).join(', ') }} (请等待提交完成后再操作)。
        </p>
        <p v-if="blockingTabs.commitUnknown.length > 0" class="m-0">
          存在提交结果未知待核对的表：{{ blockingTabs.commitUnknown.map((t) => t.title).join(', ') }} (请先在该标签页核对并结束未知批次)。
        </p>
      </div>

      <!-- Execution Options (re-queries backend PreviewCleanup on every toggle) -->
      <div
        v-if="showRestartIdentity || showCascade || showContinueOnError"
        class="flex flex-wrap items-center gap-4 rounded-lg border border-border bg-canvas px-3 py-2"
      >
        <label v-if="showRestartIdentity" class="inline-flex items-center gap-1.5 cursor-pointer select-none text-ink">
          <input
            v-model="restartIdentity"
            data-testid="cleanup-opt-restart-identity"
            type="checkbox"
            :disabled="uiStore.cleanupExecuting"
          />
          <span>重置自增序列 (RESTART IDENTITY / sqlite_sequence)</span>
        </label>

        <label
          v-if="showCascade"
          class="inline-flex items-center gap-1.5 cursor-pointer select-none"
          :class="cascade ? 'text-danger font-semibold' : 'text-ink'"
        >
          <input
            v-model="cascade"
            data-testid="cleanup-opt-cascade"
            type="checkbox"
            :disabled="uiStore.cleanupExecuting"
          />
          <span>级联 CASCADE (高风险，默认关闭)</span>
        </label>

        <label v-if="showContinueOnError" class="inline-flex items-center gap-1.5 cursor-pointer select-none text-ink">
          <input
            v-model="continueOnError"
            data-testid="cleanup-opt-continue-on-error"
            type="checkbox"
            :disabled="uiStore.cleanupExecuting"
          />
          <span>遇错继续执行后续项</span>
        </label>
      </div>

      <!-- Loading State -->
      <div
        v-if="previewLoading && !preview"
        class="py-8 flex items-center justify-center gap-2 text-ink-muted"
      >
        <Loader2 class="w-4 h-4 animate-spin" />
        <span>正在向后端生成精确执行 SQL...</span>
      </div>

      <!-- Preview Error -->
      <div
        v-else-if="previewError"
        data-testid="cleanup-preview-error"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 flex items-center justify-between gap-3"
      >
        <div class="flex items-start gap-2 min-w-0">
          <AlertOctagon class="w-4 h-4 shrink-0 mt-0.5" />
          <div class="min-w-0">
            <div class="font-semibold">预览生成失败</div>
            <div class="mt-0.5 break-all">{{ previewError.message }}</div>
          </div>
        </div>
        <button type="button" class="btn btn-xs shrink-0" @click="loadPreview">
          <RefreshCw class="w-3 h-3" />
          重试预览
        </button>
      </div>

      <!-- Authoritative Preview Body -->
      <template v-else-if="preview">
        <!-- Warnings -->
        <ul
          v-if="preview.warnings && preview.warnings.length > 0"
          data-testid="cleanup-warnings"
          class="m-0 pl-5 pr-3 py-2.5 space-y-1 rounded-lg border"
          :class="
            cascade || isProduction
              ? 'bg-danger-soft border-danger text-danger'
              : 'bg-warning-soft border-warning text-warning'
          "
        >
          <li v-for="(w, idx) in preview.warnings" :key="idx" class="leading-relaxed font-medium">
            {{ w }}
          </li>
        </ul>

        <!-- Exact SQL Steps -->
        <div class="space-y-2">
          <div class="flex items-center justify-between text-ink-secondary">
            <span class="font-medium">待执行的精确 SQL (共 {{ (preview.steps ?? []).length }} 步，预览与执行同源生成)</span>
            <span v-if="previewLoading" class="inline-flex items-center gap-1 text-[11px] text-ink-muted">
              <Loader2 class="w-3 h-3 animate-spin" />
              更新预览中...
            </span>
          </div>
          <p data-testid="cleanup-preview-binding-note" class="m-0 text-[11px] text-ink-muted">
            按名称选择对象。预览不访问目标库，执行时核对连接并解析对象。
          </p>

          <div
            v-for="step in preview.steps ?? []"
            :key="step.index"
            data-testid="cleanup-preview-step"
            class="rounded-lg border border-border bg-canvas p-3 space-y-1.5"
          >
            <div class="flex flex-wrap items-center justify-between gap-2">
              <span class="font-medium text-ink">步骤 {{ step.index + 1 }} · {{ step.title }}</span>
              <div class="flex flex-wrap items-center gap-1">
                <span
                  v-for="tgt in step.targets ?? []"
                  :key="tgt"
                  class="px-1.5 py-0.5 rounded bg-subtle text-ink-secondary font-mono-tabular text-[11px]"
                >
                  {{ tgt }}
                </span>
              </div>
            </div>

            <pre
              data-testid="cleanup-preview-sql"
              class="m-0 p-2.5 rounded border border-border bg-surface text-ink font-mono-tabular text-[12px] whitespace-pre-wrap break-all max-h-40 overflow-auto select-text"
            >{{ step.sql }}</pre>

            <div
              v-if="step.params && step.params.length > 0"
              class="text-[11px] font-mono-tabular text-ink-muted"
            >
              绑定参数：{{ JSON.stringify(step.params) }}
            </div>

            <div
              v-for="(note, nIdx) in step.notes ?? []"
              :key="nIdx"
              class="text-[11px] text-ink-muted"
            >
              说明：{{ note }}
            </div>
          </div>
        </div>

        <!-- Production Environment Double Confirmation Input -->
        <div
          v-if="isProduction && preview.confirmTarget"
          class="rounded-lg border border-danger bg-danger-soft/50 p-3 space-y-1.5"
        >
          <label class="block font-semibold text-danger">
            生产环境高危确认：请输入「<span class="font-mono-tabular select-text">{{ preview.confirmTarget }}</span>」以启用执行按钮
          </label>
          <input
            v-model="typedConfirm"
            data-testid="cleanup-confirm-input"
            type="text"
            autocomplete="off"
            spellcheck="false"
            class="input-field w-full font-mono-tabular"
            :placeholder="preview.confirmTarget"
            :disabled="uiStore.cleanupExecuting"
          />
        </div>
      </template>

      <!-- Uncertain Execution Outcome Banner (persists across modal close/reopen until acknowledged) -->
      <div
        v-if="activeUncertainReason && !catalogInvalidatedReason"
        data-testid="cleanup-exec-uncertain-banner"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2.5 space-y-2"
      >
        <div class="flex items-start gap-2">
          <AlertOctagon class="w-4 h-4 shrink-0 mt-0.5" />
          <div class="min-w-0 space-y-1">
            <div>{{ activeUncertainReason }}</div>
            <div v-if="persistentUncertain?.targets?.length" class="text-[11px] opacity-90">
              上次未确认目标：{{ persistentUncertain.targets.join(', ') }}
            </div>
            <div
              v-if="uncertainAckBlockHint"
              data-testid="cleanup-uncertain-refresh-hint"
              class="text-[11px] font-medium"
            >
              {{ uncertainAckBlockHint }}
            </div>
          </div>
        </div>
        <div class="flex items-center justify-end gap-2">
          <button
            type="button"
            data-testid="cleanup-refresh-uncertain-btn"
            class="btn btn-xs"
            :disabled="uiStore.cleanupExecuting || uncertainRefreshing || isCatalogRefreshing"
            @click="refreshCatalogForUncertain"
          >
            <RefreshCw class="w-3 h-3" :class="uncertainRefreshing || isCatalogRefreshing ? 'animate-spin' : ''" />
            刷新对象列表
          </button>
          <button
            type="button"
            data-testid="cleanup-ack-uncertain-btn"
            class="btn btn-xs"
            :disabled="uiStore.cleanupExecuting || !isOriginalCatalogReadyForAck"
            @click="acknowledgeUncertainCleanup"
          >
            我已刷新并核对状态，解除警告
          </button>
        </div>
      </div>

      <!-- Execution Transport / Validation Error -->
      <div
        v-if="execError"
        data-testid="cleanup-exec-error"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3 py-2 flex items-start gap-2"
      >
        <AlertOctagon class="w-4 h-4 shrink-0 mt-0.5" />
        <div class="min-w-0 break-all">{{ execError.message }}</div>
      </div>
    </div>

    <template #footer>
      <div class="ml-auto flex items-center gap-2">
        <button
          type="button"
          data-testid="cleanup-cancel-btn"
          data-modal-initial-focus
          class="btn"
          :disabled="uiStore.cleanupExecuting"
          @click="handleClose"
        >
          取消
        </button>
        <button
          type="button"
          data-testid="cleanup-confirm-btn"
          class="btn btn-danger"
          :disabled="!canExecute"
          @click="handleExecute"
        >
          <Loader2 v-if="uiStore.cleanupExecuting" class="w-3.5 h-3.5 animate-spin" />
          <span>
            {{
              uiStore.cleanupExecuting
                ? '执行中...'
                : req?.action === CleanupAction.CleanupActionTruncate
                  ? '确认清空'
                  : '确认删除'
            }}
          </span>
        </button>
      </div>
    </template>
  </BaseModal>
</template>
