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
import { useI18n } from '@/i18n'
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
const { t } = useI18n()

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
  catalogInvalidatedReason.value = reason || t('wb.cleanup.catalogInvalidatedDefault')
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
  catalogEval.value.status === 'failed' ? catalogEval.value.reason || t('wb.cleanup.catalogFailedDefault') : '',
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
    return t('wb.cleanup.uncertainRefreshingHint')
  }
  if (catalogFailedReason.value) {
    return t('wb.cleanup.uncertainFailedHint')
  }
  const cur = req.value
  if (cur) {
    const oKey = schemaStore.objKey(cur.connectionId, initialEffectiveDb.value, cur.schema)
    const objEntry = schemaStore.objectsMap[oKey]
    if (objEntry?.loaded && !objEntry.loading && !objEntry.error && catalogEval.value.status === 'invalidated') {
      return t('wb.cleanup.uncertainMissingOidHint')
    }
  }
  return t('wb.cleanup.uncertainPromptHint')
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
    return count > 1
      ? t('wb.cleanup.titleBatchTruncate', { count })
      : t('wb.cleanup.titleSingleTruncate', { name: explicitTargetNames.value[0] ?? '' })
  }
  return count > 1
    ? t('wb.cleanup.titleBatchDrop', { count })
    : t('wb.cleanup.titleSingleDrop', { name: explicitTargetNames.value[0] ?? '' })
})

const atomicityLabel = computed(() => {
  const isOracle = effectiveEngine.value === EngineType.EngineOracle
  switch (preview.value?.planAtomicity) {
    case DDLAtomicity.AtomicityTransactional:
      return t('wb.cleanup.atomicityTransactional')
    case DDLAtomicity.AtomicitySingleStmt:
      return isOracle ? t('wb.cleanup.atomicityOracleSingle') : t('wb.cleanup.atomicitySingle')
    case DDLAtomicity.AtomicityNonAtomic:
      return isOracle ? t('wb.cleanup.atomicityOracleNonAtomic') : t('wb.cleanup.atomicityNonAtomic')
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
    invalidateCurrentModal(t('wb.cleanup.ackTargetChanged'))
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
    const reason = t('wb.cleanup.scopeInvalidated')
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
        pendingExecInvalidationReason.value = evalRes.reason || t('wb.cleanup.catalogInvalidatedDefault')
      }
      return
    }
    if (activeUncertainReason.value) {
      // Ignore unloaded/refreshing caches evicted by markScopeCleanupUncertain, but if a
      // successfully loaded catalog observes any originally selected target absent (or
      // kind/OID replaced), invalidate this old dialog immediately so acknowledgment can
      // never rebind it to a later same-name replacement table.
      if (hasObservedMissingOrReplacedTargetInLoadedCatalog(cur)) {
        invalidateCurrentModal(evalRes.reason || t('wb.cleanup.uncertainTargetObservedChanged'))
      }
      return
    }
    invalidateCurrentModal(evalRes.reason || t('wb.cleanup.catalogInvalidatedDefault'))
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
  invalidatedNotice.value = t('wb.cleanup.connChangedPreviewRefreshed')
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
        reason: t('wb.cleanup.dispatchConnChanged'),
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
        reason: t('wb.cleanup.dispatchScopeInvalidated'),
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
            ? t('wb.cleanup.dispatchCatalogChanged')
            : t('wb.cleanup.dispatchCatalogNotReady')),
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
      const names = [...latestBlock.submitting, ...latestBlock.commitUnknown]
        .map((tab) => tab.title)
        .join(t('wb.common.listSep'))
      return {
        ok: false,
        kind: 'blocking_tabs',
        reason: t('wb.cleanup.dispatchBlockingTabs', { names }),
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
        invalidateCurrentModal(t('wb.cleanup.postExecScopeChanged'))
      }
      return
    }
    if (pendingExecInvalidationReason.value) {
      invalidateCurrentModal(pendingExecInvalidationReason.value)
      return
    }
    if (!isTargetScopeStillCurrent()) {
      invalidateCurrentModal(t('wb.cleanup.waitScopeInvalidated'))
      return
    }
    const postEval = evaluateCurrentTargets()
    if (postEval.status === 'invalidated') {
      invalidateCurrentModal(postEval.reason || t('wb.cleanup.catalogInvalidatedDefault'))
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
            (!retryCheck.ok ? retryCheck.reason : '') || t('wb.cleanup.sshRetryCatalogChanged')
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
        invalidatedNotice.value = t('wb.cleanup.planInvalidatedRefreshed', { message: appErr.message })
        typedConfirm.value = ''
        void loadPreview()
        return
      }
      const parsedErr = appErr ?? parseAppError(new Error(t('wb.cleanup.execFailedDefault')))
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
          const reason = t('wb.cleanup.execUncertainReason')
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
              t('wb.cleanup.otherSchemaUncertainStale'),
              { key: 'wb.cleanup.otherSchemaUncertainStale' },
            )
          }
          invalidateCurrentModal(t('wb.cleanup.execUncertainScopeChanged'))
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
          t('wb.cleanup.otherSchemaAppliedStale'),
          { key: 'wb.cleanup.otherSchemaAppliedStale' },
        )
      }
    }

    if (report.saveWarning) {
      uiStore.notify('warning', t('wb.cleanup.sshCredentialSaveWarning'), report.saveWarning, 6000)
    }

    if (report.overallStatus === 'succeeded') {
      const doneTitle =
        currentReq.action === CleanupAction.CleanupActionTruncate
          ? t('wb.cleanup.truncateDone')
          : t('wb.cleanup.dropDone')
      // A step whose targets an earlier step removed sent nothing, so it is not counted as executed.
      const removal = describeRemoval(report)
      const detail =
        removal && hasCascadedRemoval(report)
          ? removal
          : t('wb.cleanup.executedStepsCount', { count: report.succeededCount })
      uiStore.notify('success', doneTitle, detail)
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
    uiStore.notify(
      'warning',
      t('wb.cleanup.objectsAutoRefreshFailed'),
      t('wb.cleanup.objectsManualRefreshDetail', { target }),
    )
    return
  }
  const { objects, catalog } = (await refresh).current()
  if (catalog === 'failed') {
    const detail =
      objects === 'refreshed'
        ? t('wb.cleanup.catalogReloadNextUseWithObjects', { target })
        : t('wb.cleanup.catalogReloadNextUse', { target })
    uiStore.notify('warning', t('wb.cleanup.catalogAutoRefreshFailed'), detail)
  } else if (objects === 'refreshed') {
    uiStore.notify('info', t('wb.cleanup.objectsRefreshed'), target)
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
          {{ t('wb.cleanup.productionBadge') }}
        </span>
      </div>
    </template>

    <div v-if="req" class="p-5 space-y-4 overflow-y-auto text-xs">
      <!-- Target Identity Strip -->
      <div class="rounded-lg border border-border bg-subtle px-3 py-2 flex flex-wrap items-center justify-between gap-2">
        <div class="min-w-0">
          <span class="text-ink-muted">{{ t('wb.cleanup.targetLabel') }}</span>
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
        <span>{{ t('wb.cleanup.catalogRefreshingBanner') }}</span>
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
          {{ t('wb.cleanup.blockingTabsTitle') }}
        </div>
        <p v-if="blockingTabs.submitting.length > 0" class="m-0">
          {{ t('wb.cleanup.blockingSubmitting', { names: blockingTabs.submitting.map((tab) => tab.title).join(', ') }) }}
        </p>
        <p v-if="blockingTabs.commitUnknown.length > 0" class="m-0">
          {{ t('wb.cleanup.blockingUnknown', { names: blockingTabs.commitUnknown.map((tab) => tab.title).join(', ') }) }}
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
          <span>{{ t('wb.cleanup.optRestartIdentity') }}</span>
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
          <span>{{ t('wb.cleanup.optCascade') }}</span>
        </label>

        <label v-if="showContinueOnError" class="inline-flex items-center gap-1.5 cursor-pointer select-none text-ink">
          <input
            v-model="continueOnError"
            data-testid="cleanup-opt-continue-on-error"
            type="checkbox"
            :disabled="uiStore.cleanupExecuting"
          />
          <span>{{ t('wb.cleanup.optContinueOnError') }}</span>
        </label>
      </div>

      <!-- Loading State -->
      <div
        v-if="previewLoading && !preview"
        class="py-8 flex items-center justify-center gap-2 text-ink-muted"
      >
        <Loader2 class="w-4 h-4 animate-spin" />
        <span>{{ t('wb.cleanup.loadingPreview') }}</span>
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
            <div class="font-semibold">{{ t('wb.cleanup.previewErrorTitle') }}</div>
            <div class="mt-0.5 break-all">{{ previewError.message }}</div>
          </div>
        </div>
        <button type="button" class="btn btn-xs shrink-0" @click="loadPreview">
          <RefreshCw class="w-3 h-3" />
          {{ t('wb.cleanup.retryPreviewBtn') }}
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
            <span class="font-medium">{{ t('wb.cleanup.exactSqlHeader', { count: (preview.steps ?? []).length }) }}</span>
            <span v-if="previewLoading" class="inline-flex items-center gap-1 text-[11px] text-ink-muted">
              <Loader2 class="w-3 h-3 animate-spin" />
              {{ t('wb.cleanup.updatingPreview') }}
            </span>
          </div>
          <p data-testid="cleanup-preview-binding-note" class="m-0 text-[11px] text-ink-muted">
            {{ t('wb.cleanup.previewBindingNote') }}
          </p>

          <div
            v-for="step in preview.steps ?? []"
            :key="step.index"
            data-testid="cleanup-preview-step"
            class="rounded-lg border border-border bg-canvas p-3 space-y-1.5"
          >
            <div class="flex flex-wrap items-center justify-between gap-2">
              <span class="font-medium text-ink">{{ t('wb.common.stepTitle', { index: step.index + 1, title: step.title }) }}</span>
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
              {{ t('wb.cleanup.stepParams', { params: JSON.stringify(step.params) }) }}
            </div>

            <div
              v-for="(note, nIdx) in step.notes ?? []"
              :key="nIdx"
              class="text-[11px] text-ink-muted"
            >
              {{ t('wb.cleanup.stepNote', { note }) }}
            </div>
          </div>
        </div>

        <!-- Production Environment Double Confirmation Input -->
        <div
          v-if="isProduction && preview.confirmTarget"
          class="rounded-lg border border-danger bg-danger-soft/50 p-3 space-y-1.5"
        >
          <label class="block font-semibold text-danger">
            {{ t('wb.cleanup.prodConfirmPrefix') }}<span class="font-mono-tabular select-text">{{ preview.confirmTarget }}</span>{{ t('wb.cleanup.prodConfirmSuffix') }}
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
              {{ t('wb.cleanup.lastUnconfirmedTargets', { targets: persistentUncertain.targets.join(', ') }) }}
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
            {{ t('wb.common.refreshObjectList') }}
          </button>
          <button
            type="button"
            data-testid="cleanup-ack-uncertain-btn"
            class="btn btn-xs"
            :disabled="uiStore.cleanupExecuting || !isOriginalCatalogReadyForAck"
            @click="acknowledgeUncertainCleanup"
          >
            {{ t('wb.cleanup.ackUncertainBtn') }}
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
          {{ t('wb.common.cancel') }}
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
                ? t('wb.cleanup.executingBtn')
                : req?.action === CleanupAction.CleanupActionTruncate
                  ? t('wb.cleanup.confirmTruncateBtn')
                  : t('wb.cleanup.confirmDropBtn')
            }}
          </span>
        </button>
      </div>
    </template>
  </BaseModal>
</template>
