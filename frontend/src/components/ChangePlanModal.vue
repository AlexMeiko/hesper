<script setup lang="ts">
import { computed, nextTick, ref, watch } from 'vue'
import {
  AlertOctagon,
  AlertTriangle,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Copy,
  Loader2,
  MapPin,
  RefreshCw,
  RotateCcw,
  ShieldAlert,
  Trash2,
} from 'lucide-vue-next'
import { api } from '@/api/client'
import {
  EngineType,
  ErrorCode,
  GridApplyOutcome,
  type AppError,
  type PreviewGridChangesResponse,
  type TableIdentity,
} from '@/api/types'
import { useConnectionsStore } from '@/stores/connections'
import { useI18n } from '@/i18n'
import { useGridEditStore, type CommitUnknownContext } from '@/stores/gridEdit'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore } from '@/stores/workspace'
import { copyToClipboard } from '@/utils/clipboard'
import { envColorHex } from '@/utils/format'
import { formatConnectionTargetSummary } from '@/utils/gridEdit'
import { runWithSSHChallenges } from '@/utils/sshChallenge'
import { formatTablePath } from '@/utils/tableMeta'
import BaseModal from './BaseModal.vue'

const uiStore = useUiStore()
const wsStore = useWorkspaceStore()
const connStore = useConnectionsStore()
const gridEdit = useGridEditStore()
const { t } = useI18n()

const tabId = computed(() => uiStore.changePlanTabId)
const tab = computed(() => (tabId.value ? wsStore.findBrowseTab(tabId.value) ?? null : null))
const conn = computed(() => (tab.value ? connStore.getConnection(tab.value.connectionId) : undefined))
const activeConn = computed(() => (tab.value ? connStore.getActive(tab.value.connectionId) : undefined))

const targetPath = computed(() => {
  if (!tab.value) return ''
  return formatTablePath(
    tab.value.database,
    tab.value.schema,
    tab.value.table,
    activeConn.value?.capabilities.hasDatabases !== false,
  )
})

const envHex = computed(() => envColorHex(conn.value?.envColor))
const isOracleTarget = computed(
  () => (activeConn.value?.detectedType ?? conn.value?.driver) === EngineType.EngineOracle,
)

const previewLoading = ref(false)
const previewError = ref<AppError | null>(null)
const plan = ref<PreviewGridChangesResponse | null>(null)
const previewConnEpoch = ref<number>(-1)
const previewDraftVersion = ref<number>(-1)
const previewStaleReason = ref('')
const expandedSteps = ref<Record<number, boolean>>({})

const applyOutcome = ref<GridApplyOutcome | null>(null)
const applyError = ref<AppError | null>(null)
const applyInFlightConflict = ref(false)
const applyFailedTrustHostKey = ref(false)
const canRetrySamePlan = ref(false)
const conflictRowKey = ref('')

const cancelBtnRef = ref<HTMLButtonElement | null>(null)
let openSeq = 0

const isSubmitting = computed(() => (tab.value ? gridEdit.isSubmitting(tab.value.id) : false))
const unknownCtx = computed(() => (tab.value ? gridEdit.getDraft(tab.value.id)?.commitUnknown ?? null : null))
const isCommitUnknown = computed(
  () => applyOutcome.value === GridApplyOutcome.GridApplyUnknown || Boolean(unknownCtx.value),
)
const isNotCommitted = computed(() => applyOutcome.value === GridApplyOutcome.GridApplyNotCommitted)

const isUnknownConnChanged = computed(() => {
  if (!unknownCtx.value || !tab.value) return false
  return (
    Boolean(unknownCtx.value.targetInvalidatedReason) ||
    Boolean(tab.value.droppedNotice) ||
    connStore.getConnectionEpoch(tab.value.connectionId) !== unknownCtx.value.connEpoch
  )
})

const isZeroSteps = computed(() => Boolean(plan.value && (plan.value.steps ?? []).length === 0))

const isPlanExpired = computed(() => applyError.value?.code === ErrorCode.ErrPlanInvalidated)
const isSchemaChanged = computed(
  () => applyError.value?.code === ErrorCode.ErrSchemaChanged || previewError.value?.code === ErrorCode.ErrSchemaChanged,
)

const isTabStale = computed(() => (tab.value ? wsStore.isBrowseTabStale(tab.value) : false))
const isSavingConn = computed(() => (tab.value ? connStore.isSavingConnection(tab.value.connectionId) : false))

const canSubmit = computed(() => {
  if (!tab.value || !plan.value) return false
  if (previewLoading.value || isSubmitting.value || isSavingConn.value) return false
  if (connStore.isPendingTeardown(tab.value.connectionId)) return false
  if (isCommitUnknown.value || isZeroSteps.value) return false
  if (applyInFlightConflict.value) return false
  if (isNotCommitted.value && !canRetrySamePlan.value) return false
  if (previewStaleReason.value || isTabStale.value) return false
  if (gridEdit.hasPostCommitRefreshError(tab.value.id)) return false
  if (gridEdit.getDraftVersion(tab.value.id) !== previewDraftVersion.value) return false
  if (connStore.getConnectionEpoch(tab.value.connectionId) !== previewConnEpoch.value) return false
  return true
})

function resetModalState() {
  previewLoading.value = false
  previewError.value = null
  plan.value = null
  previewConnEpoch.value = -1
  previewDraftVersion.value = -1
  previewStaleReason.value = ''
  expandedSteps.value = {}
  applyOutcome.value = null
  applyError.value = null
  applyInFlightConflict.value = false
  applyFailedTrustHostKey.value = false
  canRetrySamePlan.value = false
  conflictRowKey.value = ''
}

async function loadPreview(activeTabId: string, seq: number) {
  const curTab = wsStore.findBrowseTab(activeTabId)
  if (!curTab) return

  if (gridEdit.isCommitUnknown(activeTabId)) {
    applyOutcome.value = GridApplyOutcome.GridApplyUnknown
    applyError.value = gridEdit.getDraft(activeTabId)?.commitUnknown?.error ?? null
    return
  }

  if (gridEdit.isSubmitting(activeTabId)) {
    return
  }

  if (connStore.isSavingConnection(curTab.connectionId)) {
    previewError.value = {
      code: ErrorCode.ErrInvalidArgument,
      message: t('wb.changePlan.savingConnPreviewErr'),
      retrySafe: false,
    }
    return
  }

  if (gridEdit.hasPostCommitRefreshError(activeTabId)) {
    previewError.value = {
      code: ErrorCode.ErrInvalidArgument,
      message: t('wb.changePlan.postCommitRefreshErr'),
      retrySafe: false,
    }
    return
  }

  if (wsStore.isBrowseTabStale(curTab)) {
    previewStaleReason.value =
      curTab.droppedNotice || curTab.staleConnectionNotice || t('wb.changePlan.staleOnOpen')
    return
  }

  const capturedConnEpoch = connStore.getConnectionEpoch(curTab.connectionId)
  const capturedDraftVersion = gridEdit.getDraftVersion(activeTabId)

  const isStillCurrent = () => {
    const liveTab = wsStore.findBrowseTab(activeTabId)
    return (
      uiStore.changePlanTabId === activeTabId &&
      openSeq === seq &&
      Boolean(liveTab) &&
      !wsStore.isBrowseTabStale(liveTab!) &&
      !connStore.isSavingConnection(liveTab!.connectionId) &&
      connStore.getConnectionEpoch(curTab.connectionId) === capturedConnEpoch &&
      gridEdit.getDraftVersion(activeTabId) === capturedDraftVersion
    )
  }

  const req = gridEdit.buildPreviewRequest({
    tabId: curTab.id,
    connectionId: curTab.connectionId,
    database: curTab.database,
    schema: curTab.schema,
    table: curTab.table,
    rowNumberOffset: (curTab.page - 1) * curTab.pageSize,
    columns: curTab.response?.columns ?? [],
    rows: curTab.response?.rows ?? [],
    editability: curTab.response?.editability,
    tableDetail: curTab.tableDetail,
    tableIdentity: curTab.response?.tableIdentity,
  })

  previewLoading.value = true
  previewError.value = null
  previewStaleReason.value = ''
  plan.value = null
  applyOutcome.value = null
  applyError.value = null
  applyInFlightConflict.value = false
  applyFailedTrustHostKey.value = false
  canRetrySamePlan.value = false
  conflictRowKey.value = ''

  const outcome = await runWithSSHChallenges({
    run: (secret) =>
      secret
        ? api.previewGridChangesWithSSHSecret(req, secret.secret, secret.saveSecret)
        : api.previewGridChanges(req),
    isStillCurrent,
    onTrustHostKey: (hp, alg, fp) => api.trustSSHHostKey(hp, alg, fp),
    onCredentialSaved: () => void connStore.loadConnections(),
  })

  if (uiStore.changePlanTabId !== activeTabId || openSeq !== seq) return
  previewLoading.value = false

  if (!isStillCurrent()) {
    const latestTab = wsStore.findBrowseTab(activeTabId)
    previewStaleReason.value =
      latestTab?.droppedNotice ||
      latestTab?.staleConnectionNotice ||
      t('wb.changePlan.staleDuringPreview')
    return
  }

  if (outcome.ok) {
    plan.value = outcome.value
    previewConnEpoch.value = capturedConnEpoch
    previewDraftVersion.value = capturedDraftVersion
    if (outcome.value.isProduction) {
      await nextTick()
      if (
        isStillCurrent() &&
        !uiStore.confirmDialog &&
        !uiStore.sshSecretPrompt &&
        !uiStore.commandPaletteOpen &&
        !uiStore.settingsModalOpen &&
        !uiStore.connectionModalOpen &&
        !uiStore.ddlTarget &&
        !uiStore.inspectedCell &&
        !gridEdit.activeEditor
      ) {
        cancelBtnRef.value?.focus()
      }
    }
    return
  }

  if (outcome.canceled) {
    uiStore.closeChangePlanModal()
    return
  }

  if (outcome.error) {
    previewError.value = outcome.error
  }
}

watch(
  tabId,
  (nextId) => {
    openSeq++
    resetModalState()
    if (nextId) {
      void loadPreview(nextId, openSeq)
    }
  },
  { immediate: true },
)

// Invalidate preview if drafts, connection epoch, or dropped/stale notices mutate while modal is open (outside submitting)
watch(
  () => {
    if (!tab.value) return ''
    return `${gridEdit.getDraftVersion(tab.value.id)}:${connStore.getConnectionEpoch(tab.value.connectionId)}:${tab.value.droppedNotice ?? ''}:${tab.value.staleConnectionNotice}`
  },
  () => {
    if (!tab.value || !plan.value || isSubmitting.value || isCommitUnknown.value) return
    if (tab.value.droppedNotice) {
      previewStaleReason.value = tab.value.droppedNotice
    } else if (
      tab.value.staleConnectionNotice ||
      connStore.getConnectionEpoch(tab.value.connectionId) !== previewConnEpoch.value
    ) {
      previewStaleReason.value =
        tab.value.staleConnectionNotice || t('wb.changePlan.connChangedStale')
    } else if (gridEdit.getDraftVersion(tab.value.id) !== previewDraftVersion.value) {
      previewStaleReason.value = t('wb.changePlan.draftChangedStale')
    }
  },
)

interface FrozenApplyTarget {
  planId: string
  connEpoch: number
  connectionId: string
  connectionName: string
  targetSummary: string
  database: string
  schema: string
  table: string
  tableIdentity?: TableIdentity
  deleteCount: number
  updateCount: number
  insertCount: number
  stepsPreview: string[]
}

function captureFrozenApplyTarget(
  curTab: NonNullable<typeof tab.value>,
  curPlan: PreviewGridChangesResponse,
  capturedConnEpoch: number,
): FrozenApplyTarget {
  const curConn = connStore.getConnection(curTab.connectionId)
  const curActive = connStore.getActive(curTab.connectionId)
  return {
    planId: curPlan.planId,
    connEpoch: capturedConnEpoch,
    connectionId: curTab.connectionId,
    connectionName: curConn?.name ?? curTab.connectionId,
    targetSummary: formatConnectionTargetSummary(
      curConn,
      curTab.database,
      curTab.schema,
      curTab.table,
      curActive?.capabilities.hasDatabases !== false,
    ),
    database: curTab.database,
    schema: curTab.schema,
    table: curTab.table,
    tableIdentity: curTab.response?.tableIdentity ? { ...curTab.response.tableIdentity } : undefined,
    deleteCount: curPlan.deleteCount,
    updateCount: curPlan.updateCount,
    insertCount: curPlan.insertCount,
    stepsPreview: (curPlan.steps ?? []).map((s) => s.previewSql),
  }
}

function buildUnknownSnapshot(
  frozen: FrozenApplyTarget,
  liveTab: typeof tab.value | undefined,
  err: AppError,
): CommitUnknownContext {
  return {
    error: err,
    planId: frozen.planId,
    connEpoch: frozen.connEpoch,
    connectionId: frozen.connectionId,
    connectionName: frozen.connectionName,
    targetSummary: frozen.targetSummary,
    database: frozen.database,
    schema: frozen.schema,
    table: frozen.table,
    tableIdentity: frozen.tableIdentity ? { ...frozen.tableIdentity } : undefined,
    deleteCount: frozen.deleteCount,
    updateCount: frozen.updateCount,
    insertCount: frozen.insertCount,
    stepsPreview: [...frozen.stepsPreview],
    refreshedOnSameTarget: false,
    targetInvalidatedReason: liveTab?.droppedNotice
      ? t('wb.changePlan.droppedDbUnknownReason', { db: frozen.database })
      : liveTab?.staleConnectionNotice || undefined,
  }
}

// Immediately invalidate any open preview when the underlying BrowseTab turns stale (e.g. its schema
// disappeared or was replaced while the ChangePlanModal was already open).
watch(isTabStale, (stale) => {
  if (!stale || !tab.value || !uiStore.changePlanTabId || isSubmitting.value || isCommitUnknown.value) return
  plan.value = null
  previewLoading.value = false
  previewStaleReason.value =
    tab.value.droppedNotice ||
    tab.value.staleConnectionNotice ||
    t('wb.changePlan.schemaOrTableChanged')
})

async function submitPlan() {
  const curTab = tab.value
  const curPlan = plan.value
  if (!curTab || !curPlan || !canSubmit.value) return
  if (
    connStore.isSavingConnection(curTab.connectionId) ||
    connStore.isPendingTeardown(curTab.connectionId) ||
    wsStore.isBrowseTabStale(curTab)
  ) {
    return
  }

  const seq = openSeq
  const activeTabId = curTab.id
  const fixedPlanId = curPlan.planId
  const connId = curTab.connectionId
  const capturedConnEpoch = previewConnEpoch.value
  // Freeze target metadata and complete physical tableIdentity BEFORE first Apply dispatch so all
  // unknown-outcome branches share this exact pre-dispatch snapshot rather than re-reading tab.response later.
  const frozenTarget = captureFrozenApplyTarget(curTab, curPlan, capturedConnEpoch)

  // Enforce single in-flight Apply per tab
  if (!gridEdit.beginSubmitting(activeTabId, fixedPlanId)) {
    return
  }

  applyOutcome.value = null
  applyError.value = null
  applyInFlightConflict.value = false
  applyFailedTrustHostKey.value = false
  canRetrySamePlan.value = false
  conflictRowKey.value = ''

  const isStillModalCurrent = () =>
    uiStore.changePlanTabId === activeTabId && openSeq === seq && Boolean(wsStore.findBrowseTab(activeTabId))

  // Note: Apply outcome MUST still write back to owning tab even if user navigated or target
  // changed after Apply was already dispatched; only check target validity BEFORE issuing an SSH retry.
  const isTabAlive = () => Boolean(wsStore.findBrowseTab(activeTabId))
  const canRetryApply = () => {
    const liveTab = wsStore.findBrowseTab(activeTabId)
    return (
      Boolean(liveTab) &&
      !wsStore.isBrowseTabStale(liveTab!) &&
      !connStore.isSavingConnection(liveTab!.connectionId) &&
      !connStore.isPendingTeardown(liveTab!.connectionId) &&
      connStore.getConnectionEpoch(connId) === capturedConnEpoch
    )
  }

  const outcome = await runWithSSHChallenges({
    run: (secret) =>
      secret
        ? api.applyGridChangesWithSSHSecret(
            { connectionId: connId, planId: fixedPlanId },
            secret.secret,
            secret.saveSecret,
          )
        : api.applyGridChanges({ connectionId: connId, planId: fixedPlanId }),
    isStillCurrent: isTabAlive,
    canRetry: canRetryApply,
    onTrustHostKey: (hp, alg, fp) => api.trustSSHHostKey(hp, alg, fp),
    onCredentialSaved: () => void connStore.loadConnections(),
  })

  if (!isTabAlive()) {
    gridEdit.finishSubmittingIdle(activeTabId)
    return
  }

  // --- Promise rejection branch (transport / Wails Error.cause / pre-tx rejection) ---
  if (!outcome.ok) {
    if (outcome.canceled) {
      gridEdit.finishSubmittingIdle(activeTabId)
      return
    }
    if (outcome.failedStage === 'target_changed_before_retry') {
      // Previous Apply returned a pre-tx SSH challenge and target became stale BEFORE retrying ->
      // next Apply was never sent, so release submitting lock and invalidate stale preview cleanly.
      gridEdit.finishSubmittingIdle(activeTabId)
      if (isStillModalCurrent()) {
        const liveTab = wsStore.findBrowseTab(activeTabId)
        previewStaleReason.value =
          liveTab?.droppedNotice ||
          liveTab?.staleConnectionNotice ||
          t('wb.changePlan.sshRetryAborted')
      }
      return
    }
    const err: AppError = outcome.error ?? {
      code: ErrorCode.ErrCommitOutcomeUnknown,
      message: t('wb.changePlan.applyNoReceipt'),
      retrySafe: false,
    }

    // 0. SSH host-key persistence failed BEFORE the retried Apply was sent:
    // previous Apply returned an SSH challenge (pre-tx) and next Apply never started ->
    // display original error and allow retrying the SAME planId without freezing drafts.
    if (outcome.failedStage === 'trust_host_key') {
      gridEdit.finishSubmittingIdle(activeTabId)
      if (isStillModalCurrent()) {
        applyOutcome.value = GridApplyOutcome.GridApplyNotCommitted
        applyError.value = err
        applyFailedTrustHostKey.value = true
        canRetrySamePlan.value = true
      }
      return
    }

    // 1. Explicitly retrySafe pre-tx failure (e.g. connect timeout before BEGIN): allow retrying SAME planId
    if (err.retrySafe) {
      gridEdit.finishSubmittingIdle(activeTabId)
      if (isStillModalCurrent()) {
        applyOutcome.value = GridApplyOutcome.GridApplyNotCommitted
        applyError.value = err
        canRetrySamePlan.value = true
      }
      return
    }

    // 2. Plan explicitly invalidated/expired or pre-tx read-only denied: tx NEVER started -> keep drafts & allow re-preview
    if (err.code === ErrorCode.ErrPlanInvalidated || err.code === ErrorCode.ErrReadOnlyDenied) {
      gridEdit.finishSubmittingIdle(activeTabId)
      if (isStillModalCurrent()) {
        applyOutcome.value = GridApplyOutcome.GridApplyNotCommitted
        applyError.value = err
      }
      return
    }

    // 3. ERR_INVALID_ARGUMENT returned directly by Apply may mean backend already has this plan Preparing/Executing:
    // NEVER classify as "not_committed / allow re-preview" to prevent double writes!
    if (err.code === ErrorCode.ErrInvalidArgument) {
      const unknownErr: AppError = {
        ...err,
        retrySafe: false,
      }
      gridEdit.setCommitUnknown(activeTabId, buildUnknownSnapshot(frozenTarget, wsStore.findBrowseTab(activeTabId), unknownErr))
      if (isStillModalCurrent()) {
        applyInFlightConflict.value = true
        applyOutcome.value = GridApplyOutcome.GridApplyUnknown
        applyError.value = unknownErr
      }
      return
    }

    // 4. Any other non-retrySafe rejection after Apply was sent: NEVER claim "not committed" -> lock as unknown!
    const unknownErr: AppError =
      err.code === ErrorCode.ErrCommitOutcomeUnknown
        ? err
        : {
            code: ErrorCode.ErrCommitOutcomeUnknown,
            message: t('wb.changePlan.applyNoReceiptVerify'),
            detail: `${err.code}: ${err.message}${err.detail ? ` (${err.detail})` : ''}`,
            retrySafe: false,
          }
    gridEdit.setCommitUnknown(activeTabId, buildUnknownSnapshot(frozenTarget, wsStore.findBrowseTab(activeTabId), unknownErr))
    if (isStillModalCurrent()) {
      applyOutcome.value = GridApplyOutcome.GridApplyUnknown
      applyError.value = unknownErr
    }
    return
  }

  // --- Resolved ApplyGridChangesResponse branch (definitive backend outcome) ---
  const resp = outcome.value
  if (resp.outcome === GridApplyOutcome.GridApplyCommitted) {
    // Immediately clear drafts BEFORE refreshing so a refresh failure NEVER resurrects committed drafts!
    gridEdit.markCommitted(activeTabId)
    if (uiStore.changePlanTabId === activeTabId) {
      uiStore.closeChangePlanModal()
    }
    const parts: string[] = []
    if (resp.deleteCount > 0) parts.push(t('wb.common.rowCountDelete', { count: resp.deleteCount }))
    if (resp.updateCount > 0) parts.push(t('wb.common.rowCountUpdate', { count: resp.updateCount }))
    if (resp.insertCount > 0) parts.push(t('wb.common.rowCountInsert', { count: resp.insertCount }))
    uiStore.notify(
      'success',
      t('wb.changePlan.commitSuccessTitle'),
      parts.join(' · ') || t('wb.changePlan.appliedStepsFallback', { count: resp.appliedCount }),
    )
    // If the browse tab target became stale/dropped while Apply was in flight, honor the committed
    // receipt & clear drafts, but skip auto-refresh so a recreated or switched table is not silently
    // presented as the result of this commit (leaving the manual reload button intact).
    const liveTab = wsStore.findBrowseTab(activeTabId)
    if (liveTab && !wsStore.isBrowseTabStale(liveTab)) {
      void wsStore.refreshBrowseTab(activeTabId, { force: true, reloadDetail: true, postCommit: true })
    }
    return
  }

  if (resp.outcome === GridApplyOutcome.GridApplyUnknown) {
    const unknownErr: AppError = resp.error ?? {
      code: ErrorCode.ErrCommitOutcomeUnknown,
      message: t('wb.changePlan.commitUnknownDefault'),
      retrySafe: false,
    }
    gridEdit.setCommitUnknown(activeTabId, buildUnknownSnapshot(frozenTarget, wsStore.findBrowseTab(activeTabId), unknownErr))
    if (isStillModalCurrent()) {
      applyOutcome.value = GridApplyOutcome.GridApplyUnknown
      applyError.value = unknownErr
    }
    return
  }

  // GridApplyNotCommitted: keep ALL user drafts untouched; read resp.conflictRowKey first!
  gridEdit.finishSubmittingIdle(activeTabId)
  const err: AppError = resp.error ?? {
    code: ErrorCode.ErrInternal,
    message: t('wb.changePlan.notCommittedDefault'),
    retrySafe: false,
  }
  const cKey = resp.conflictRowKey || err.conflictRowKey || ''
  if (err.code === ErrorCode.ErrConcurrencyConflict && cKey) {
    gridEdit.setConflict(activeTabId, cKey, err.message)
  }
  if (isStillModalCurrent()) {
    applyOutcome.value = GridApplyOutcome.GridApplyNotCommitted
    applyError.value = err
    conflictRowKey.value = cKey
  }
}

function regeneratePreview() {
  if (!tab.value || isSubmitting.value || isCommitUnknown.value) return
  openSeq++
  void loadPreview(tab.value.id, openSeq)
}

function toggleStepParams(index: number) {
  expandedSteps.value = {
    ...expandedSteps.value,
    [index]: !expandedSteps.value[index],
  }
}

function stepBadgeClass(op: string): string {
  switch (op.toLowerCase()) {
    case 'delete':
      return 'bg-danger-soft text-danger border-danger/30'
    case 'update':
      return 'bg-warning-soft text-warning border-warning/30'
    case 'insert':
      return 'bg-success-soft text-success border-success/30'
    default:
      return 'bg-subtle text-ink-secondary border-border'
  }
}

async function copyAllPreviewSql() {
  const steps = plan.value?.steps ?? []
  if (steps.length === 0) return
  const text = steps.map((s) => `${s.previewSql.replace(/;\s*$/, '')};`).join('\n')
  if (await copyToClipboard(text)) {
    uiStore.notify('success', t('wb.changePlan.copiedAllSql'))
  }
}

async function copySingleSql(sql: string) {
  if (await copyToClipboard(sql)) {
    uiStore.notify('success', t('wb.changePlan.copiedSingleSql'))
  }
}

function closeAndLocateConflict() {
  const curTab = tab.value
  if (curTab && conflictRowKey.value) {
    gridEdit.setConflict(
      curTab.id,
      conflictRowKey.value,
      applyError.value?.message ?? t('wb.changePlan.conflictDefault'),
    )
  }
  uiStore.closeChangePlanModal()
}

async function refreshForUnknownVerify() {
  const curTab = tab.value
  if (!curTab || curTab.loading || isSavingConn.value) return
  const activeId = curTab.id
  uiStore.closeChangePlanModal()
  await wsStore.refreshBrowseForUnknownVerify(activeId)
}

async function confirmResolveUnknown() {
  const curTab = tab.value
  const ctx = unknownCtx.value
  if (!curTab || !ctx || curTab.loading) return
  const capturedTabId = curTab.id
  const capturedConnId = curTab.connectionId
  const capturedCtx = ctx
  const capturedConnEpoch = connStore.getConnectionEpoch(capturedConnId)
  const wasConnChanged =
    Boolean(ctx.targetInvalidatedReason) ||
    Boolean(curTab.droppedNotice) ||
    capturedConnEpoch !== ctx.connEpoch
  const ok = await uiStore.requestConfirm({
    title: t('wb.changePlan.resolveUnknownTitle'),
    message: wasConnChanged
      ? t('wb.changePlan.resolveUnknownChangedMsg', { target: ctx.targetSummary })
      : t('wb.changePlan.resolveUnknownSameTargetMsg'),
    tone: 'warning',
    confirmLabel: t('wb.changePlan.resolveUnknownConfirmLabel'),
    cancelLabel: t('wb.changePlan.resolveUnknownCancelLabel'),
  })
  if (!ok) return
  const latestTab = wsStore.findBrowseTab(capturedTabId)
  const latestCtx = gridEdit.getDraft(capturedTabId)?.commitUnknown
  const latestConnEpoch = latestTab ? connStore.getConnectionEpoch(latestTab.connectionId) : -1
  const latestConnChanged =
    !latestTab ||
    !latestCtx ||
    Boolean(latestCtx.targetInvalidatedReason) ||
    Boolean(latestTab.droppedNotice) ||
    latestConnEpoch !== latestCtx.connEpoch
  if (
    !latestTab ||
    !latestCtx ||
    latestCtx !== capturedCtx ||
    latestConnEpoch !== capturedConnEpoch ||
    latestConnChanged !== wasConnChanged
  ) {
    uiStore.notify('warning', t('wb.changePlan.resolveUnknownStateChanged'))
    return
  }
  const needsReload = !latestCtx.refreshedOnSameTarget
  gridEdit.resolveCommitUnknown(capturedTabId)
  if (needsReload && !wsStore.isBrowseTabStale(latestTab)) {
    wsStore.markBrowseTabStale(capturedTabId, t('wb.changePlan.resolveUnknownReloadNotice'), {
      key: 'wb.changePlan.resolveUnknownReloadNotice',
    })
  }
  if (uiStore.changePlanTabId === capturedTabId) {
    uiStore.closeChangePlanModal()
  }
}

async function discardAndRefresh() {
  const activeId = tab.value?.id
  if (!activeId || gridEdit.isCommitUnknown(activeId) || gridEdit.isSubmitting(activeId)) return
  const ok = await wsStore.refreshBrowseTab(activeId, {
    reloadDetail: true,
    actionLabel: t('wb.changePlan.discardAndReloadAction'),
  })
  if (ok && uiStore.changePlanTabId === activeId) {
    uiStore.closeChangePlanModal()
  }
}

function handleClose() {
  if (isSubmitting.value) return
  uiStore.closeChangePlanModal()
}
</script>

<template>
  <BaseModal
    :open="Boolean(tab)"
    max-width-class="max-w-3xl"
    max-height-class="max-h-[86vh]"
    z-index-class="z-50"
    test-id="change-plan-modal"
    @close="handleClose"
  >
    <template #header>
      <div class="flex items-center gap-2 min-w-0">
        <span class="w-2 h-4 rounded-full shrink-0" :style="{ background: envHex }" />
        <div class="min-w-0">
          <div class="font-semibold text-sm text-ink truncate">{{ t('wb.changePlan.title') }}</div>
          <div class="text-[11px] font-mono-tabular text-ink-muted truncate mt-0.5">
            {{ conn?.name }} · {{ targetPath }}
          </div>
        </div>
      </div>
    </template>

    <div class="flex-1 min-h-0 overflow-y-auto p-5 space-y-4 bg-canvas text-xs">
      <!-- Commit Outcome Unknown Banner (HIGHEST SEVERITY — NEVER RENDER SUBMIT/RETRY!) -->
      <div
        v-if="isCommitUnknown"
        data-testid="change-plan-commit-unknown-banner"
        class="rounded-lg border border-danger bg-danger-soft text-danger p-4 space-y-2.5"
      >
        <div class="flex items-center gap-2 font-semibold text-[13px]">
          <AlertOctagon class="w-4 h-4 shrink-0" />
          <span>
            {{ applyInFlightConflict ? t('wb.changePlan.unknownInFlightTitle') : t('wb.changePlan.unknownTitle') }}
          </span>
        </div>
        <p class="m-0 leading-relaxed">
          {{
            unknownCtx?.error.message ||
            applyError?.message ||
            t('wb.changePlan.unknownBodyDefault')
          }}
        </p>
        <p
          v-if="unknownCtx?.error.detail || applyError?.detail"
          class="m-0 font-mono-tabular text-[11px] opacity-85 break-all"
        >
          {{ unknownCtx?.error.detail || applyError?.detail }}
        </p>
        <div v-if="unknownCtx" class="rounded-md border border-danger/40 bg-canvas/85 text-ink p-3 space-y-1.5">
          <div class="font-medium text-xs">
            {{ t('wb.changePlan.originalTargetLabel') }}<span class="font-mono-tabular">{{ unknownCtx.targetSummary }}</span>
          </div>
          <div v-if="isUnknownConnChanged" class="text-danger font-medium">
            {{
              t('wb.changePlan.unknownConnChangedGuide', {
                reason: unknownCtx.targetInvalidatedReason || t('wb.changePlan.unknownConnChangedDefault'),
              })
            }}
          </div>
          <div class="text-[11px] text-ink-secondary">
            {{
              t('wb.changePlan.frozenSummary', {
                deletes: unknownCtx.deleteCount,
                updates: unknownCtx.updateCount,
                inserts: unknownCtx.insertCount,
              })
            }}
          </div>
          <pre
            v-if="unknownCtx.stepsPreview.length > 0"
            class="m-0 p-2 rounded border border-border bg-surface font-mono-tabular text-[11px] text-ink whitespace-pre-wrap break-all max-h-40 overflow-auto"
          >{{ unknownCtx.stepsPreview.join('\n') }}</pre>
        </div>
      </div>

      <!-- Stale Connection / Draft Notice -->
      <div
        v-else-if="previewStaleReason || isTabStale"
        data-testid="change-plan-stale-banner"
        class="rounded-lg border border-warning bg-warning-soft text-warning p-4 space-y-1.5"
      >
        <div class="flex items-center gap-2 font-semibold text-[13px]">
          <AlertTriangle class="w-4 h-4 shrink-0" />
          <span>{{ t('wb.changePlan.staleBannerTitle') }}</span>
        </div>
        <p class="m-0 leading-relaxed">
          {{ previewStaleReason || tab?.staleConnectionNotice || t('wb.changePlan.staleBannerDefault') }}
        </p>
      </div>

      <!-- Loading State -->
      <div
        v-else-if="previewLoading"
        data-testid="change-plan-loading"
        class="py-12 flex flex-col items-center justify-center gap-2.5 text-ink-muted"
      >
        <Loader2 class="w-5 h-5 animate-spin text-accent" />
        <span>{{ t('wb.changePlan.loadingPreview') }}</span>
      </div>

      <!-- Preview Error -->
      <div
        v-else-if="previewError"
        data-testid="change-plan-preview-error"
        class="rounded-lg border border-danger bg-danger-soft text-danger p-4 space-y-1.5"
      >
        <div class="flex items-center gap-2 font-semibold text-[13px]">
          <AlertTriangle class="w-4 h-4 shrink-0" />
          <span>{{ t('wb.changePlan.previewErrorTitle', { code: previewError.code }) }}</span>
        </div>
        <p class="m-0 leading-relaxed">{{ previewError.message }}</p>
        <p v-if="previewError.detail" class="m-0 font-mono-tabular text-[11px] opacity-85 break-all">
          {{ previewError.detail }}
        </p>
      </div>

      <!-- Zero Steps Notice -->
      <div
        v-else-if="plan && isZeroSteps"
        data-testid="change-plan-empty"
        class="py-10 text-center space-y-1.5 text-ink-muted"
      >
        <div class="font-medium text-sm text-ink">{{ t('wb.changePlan.noChangesTitle') }}</div>
        <p class="m-0 text-xs">{{ t('wb.changePlan.noChangesDesc') }}</p>
      </div>

      <!-- Loaded Plan -->
      <template v-else-if="plan">
        <!-- Not Committed Error Banner (Drafts Preserved) -->
        <div
          v-if="isNotCommitted && applyError"
          data-testid="change-plan-apply-error"
          class="rounded-lg border border-warning bg-warning-soft text-warning p-3.5 space-y-1.5"
        >
          <div class="flex items-center gap-2 font-semibold text-[13px]">
            <AlertTriangle class="w-4 h-4 shrink-0" />
            <span>
              {{
                applyError.code === ErrorCode.ErrConcurrencyConflict
                  ? t('wb.changePlan.errConflictTitle')
                  : isPlanExpired
                    ? t('wb.changePlan.errPlanExpiredTitle')
                    : applyFailedTrustHostKey
                      ? t('wb.changePlan.errTrustHostKeyTitle')
                      : canRetrySamePlan
                        ? t('wb.changePlan.errConnectRetryTitle')
                        : t('wb.changePlan.errRolledBackTitle')
              }}
              ({{ applyError.code }})
            </span>
          </div>
          <p class="m-0 leading-relaxed">{{ applyError.message }}</p>
          <p v-if="conflictRowKey" class="m-0 font-mono-tabular text-[11px]">
            {{ t('wb.changePlan.conflictRowKeyNotice', { rowKey: conflictRowKey }) }}
          </p>
          <p v-if="applyError.detail" class="m-0 font-mono-tabular text-[11px] opacity-85 break-all">
            {{ applyError.detail }}
          </p>
        </div>

        <!-- Production Environment Warning -->
        <div
          v-if="plan.isProduction"
          data-testid="change-plan-prod-warning"
          class="rounded-lg border border-danger bg-danger-soft text-danger px-3.5 py-2.5 flex items-start gap-2.5"
        >
          <ShieldAlert class="w-4 h-4 shrink-0 mt-0.5" />
          <div class="space-y-0.5">
            <div class="font-semibold">{{ t('wb.changePlan.prodWarningTitle') }}</div>
            <p class="m-0 leading-relaxed opacity-95">
              {{ t('wb.changePlan.prodWarningBody') }}
            </p>
          </div>
        </div>

        <!-- Oracle Transactional Write Notice -->
        <div
          v-if="isOracleTarget"
          data-testid="change-plan-oracle-notice"
          class="rounded-lg border border-border bg-subtle px-3 py-2 text-[11px] text-ink-secondary leading-relaxed"
        >
          {{ t('wb.changePlan.oracleNotice') }}
        </div>

        <!-- Summary Bar -->
        <div class="flex flex-wrap items-center justify-between gap-2 pb-1">
          <div class="flex flex-wrap items-center gap-2">
            <span class="text-ink-secondary font-medium">{{ t('wb.changePlan.totalSteps', { count: (plan.steps ?? []).length }) }}</span>
            <span
              v-if="plan.deleteCount > 0"
              class="px-2 py-0.5 rounded-full font-medium bg-danger-soft text-danger"
            >
              {{ t('wb.common.rowCountDelete', { count: plan.deleteCount }) }}
            </span>
            <span
              v-if="plan.updateCount > 0"
              class="px-2 py-0.5 rounded-full font-medium bg-warning-soft text-warning"
            >
              {{ t('wb.common.rowCountUpdate', { count: plan.updateCount }) }}
            </span>
            <span
              v-if="plan.insertCount > 0"
              class="px-2 py-0.5 rounded-full font-medium bg-success-soft text-success"
            >
              {{ t('wb.common.rowCountInsert', { count: plan.insertCount }) }}
            </span>
          </div>

          <button
            type="button"
            class="btn btn-xs"
            :disabled="(plan.steps ?? []).length === 0"
            @click="copyAllPreviewSql"
          >
            <Copy class="w-3 h-3" />
            {{ t('wb.changePlan.copyAllSqlBtn') }}
          </button>
        </div>

        <!-- Steps List (Exact Backend Execution Order: DELETE -> UPDATE -> INSERT) -->
        <div class="space-y-2.5">
          <div
            v-for="step in plan.steps ?? []"
            :key="`${step.index}-${step.rowKey}`"
            data-testid="change-plan-step"
            class="rounded-lg border bg-surface overflow-hidden"
            :class="conflictRowKey && conflictRowKey === step.rowKey ? 'border-danger ring-1 ring-danger' : 'border-border'"
          >
            <div class="px-3 py-1.5 border-b border-border bg-subtle/60 flex items-center justify-between gap-2">
              <div class="flex items-center gap-2 min-w-0">
                <span class="font-mono-tabular text-[11px] text-ink-muted">#{{ step.index + 1 }}</span>
                <span
                  class="px-1.5 py-0.5 rounded border text-[11px] font-semibold uppercase"
                  :class="stepBadgeClass(step.op)"
                >
                  {{ step.op }}
                </span>
                <span class="font-mono-tabular text-[11px] text-ink-secondary">{{ step.rowKey }}</span>
                <span
                  v-if="conflictRowKey && conflictRowKey === step.rowKey"
                  class="px-1.5 py-0.5 rounded text-[11px] font-medium bg-danger-soft text-danger"
                >
                  {{ t('wb.changePlan.conflictBadge') }}
                </span>
              </div>

              <div class="flex items-center gap-1 shrink-0">
                <button
                  type="button"
                  data-testid="toggle-step-params-btn"
                  class="btn btn-ghost btn-xs"
                  @click="toggleStepParams(step.index)"
                >
                  <ChevronDown v-if="expandedSteps[step.index]" class="w-3 h-3" />
                  <ChevronRight v-else class="w-3 h-3" />
                  {{ t('wb.changePlan.paramsCount', { count: (step.params ?? []).length }) }}
                </button>
                <button
                  type="button"
                  class="btn btn-ghost btn-xs"
                  :title="t('wb.changePlan.copyStepSqlTitle')"
                  @click="copySingleSql(step.previewSql)"
                >
                  <Copy class="w-3 h-3" />
                </button>
              </div>
            </div>

            <pre
              class="m-0 px-3 py-2.5 font-mono-tabular text-[12px] text-ink whitespace-pre-wrap break-all leading-relaxed select-text bg-canvas"
            >{{ step.previewSql }}</pre>

            <!-- Collapsible Parameterized Template & Bound Params -->
            <div
              v-if="expandedSteps[step.index]"
              data-testid="change-plan-step-params"
              class="px-3 py-2 border-t border-border bg-subtle/40 space-y-1.5"
            >
              <div class="text-[11px] text-ink-muted">{{ t('wb.changePlan.paramTemplate') }}</div>
              <pre
                class="m-0 p-2 rounded border border-border bg-canvas font-mono-tabular text-[11px] text-ink-secondary whitespace-pre-wrap break-all select-text"
              >{{ step.sql }}</pre>
              <div v-if="(step.params ?? []).length > 0" class="space-y-1">
                <div class="text-[11px] text-ink-muted">{{ t('wb.changePlan.boundParams') }}</div>
                <div class="flex flex-wrap gap-1.5">
                  <span
                    v-for="(p, pIdx) in step.params ?? []"
                    :key="pIdx"
                    class="px-2 py-0.5 rounded border border-border bg-canvas font-mono-tabular text-[11px] text-ink"
                  >
                    #{{ pIdx + 1 }} = {{ p }}
                  </span>
                </div>
              </div>
              <div v-else class="text-[11px] text-ink-muted">{{ t('wb.changePlan.noBoundParams') }}</div>
            </div>
          </div>
        </div>
      </template>
    </div>

    <template #footer>
      <div class="flex items-center justify-between gap-2 w-full">
        <span class="text-[11px] text-ink-muted truncate">
          <template v-if="isCommitUnknown">
            {{ t('wb.changePlan.footerUnknownHint') }}
          </template>
          <template v-else-if="plan && !isZeroSteps">
            {{ t('wb.changePlan.footerFrozenHint') }}
          </template>
        </span>

        <div class="flex items-center gap-2 shrink-0">
          <!-- Commit Unknown: ONLY Refresh-for-verify / Explicit Acknowledge / Close — NEVER a Submit/Retry button! -->
          <template v-if="isCommitUnknown">
            <button
              type="button"
              data-testid="change-plan-close-btn"
              class="btn"
              @click="handleClose"
            >
              {{ t('wb.common.close') }}
            </button>
            <button
              v-if="!isUnknownConnChanged"
              type="button"
              data-testid="change-plan-refresh-verify-btn"
              class="btn"
              :disabled="Boolean(tab?.loading) || isSavingConn"
              @click="refreshForUnknownVerify"
            >
              <RefreshCw class="w-3.5 h-3.5" :class="tab?.loading ? 'animate-spin' : ''" />
              {{ t('wb.changePlan.refreshForVerifyBtn') }}
            </button>
            <button
              type="button"
              data-testid="change-plan-ack-unknown-btn"
              class="btn btn-danger"
              :disabled="Boolean(tab?.loading)"
              @click="confirmResolveUnknown"
            >
              {{ isUnknownConnChanged ? t('wb.changePlan.ackUnknownChangedBtn') : t('wb.changePlan.ackUnknownBtn') }}
            </button>
          </template>

          <!-- Stale Connection / Plan -->
          <template v-else-if="previewStaleReason || isTabStale">
            <button type="button" class="btn" @click="handleClose">{{ t('wb.common.close') }}</button>
            <button
              type="button"
              data-testid="change-plan-reload-table-btn"
              class="btn btn-primary"
              @click="discardAndRefresh"
            >
              <RefreshCw class="w-3.5 h-3.5" />
              {{ t('wb.common.reloadTableData') }}
            </button>
          </template>

          <!-- Zero steps -->
          <template v-else-if="plan && isZeroSteps">
            <button type="button" class="btn btn-primary" @click="handleClose">{{ t('wb.common.back') }}</button>
          </template>

          <!-- Conflict / Expired Plan / Not Committed (non-retryable same plan) / Preview Error -->
          <template v-else-if="(isNotCommitted && !canRetrySamePlan) || previewError">
            <button
              v-if="isSchemaChanged"
              type="button"
              data-testid="change-plan-discard-refresh-btn"
              class="btn"
              @click="discardAndRefresh"
            >
              <Trash2 class="w-3.5 h-3.5" />
              {{ t('wb.changePlan.discardAndRefreshBtn') }}
            </button>
            <button
              v-if="isPlanExpired"
              type="button"
              data-testid="change-plan-regenerate-btn"
              class="btn btn-primary"
              @click="regeneratePreview"
            >
              <RotateCcw class="w-3.5 h-3.5" />
              {{ t('wb.changePlan.regenerateBtn') }}
            </button>
            <button
              v-else-if="conflictRowKey"
              type="button"
              data-testid="change-plan-locate-conflict-btn"
              class="btn btn-primary"
              @click="closeAndLocateConflict"
            >
              <MapPin class="w-3.5 h-3.5" />
              {{ t('wb.changePlan.locateConflictBtn') }}
            </button>
            <button
              type="button"
              data-testid="change-plan-back-edit-btn"
              :class="isPlanExpired || conflictRowKey ? 'btn' : 'btn btn-primary'"
              @click="handleClose"
            >
              {{ t('wb.changePlan.backToEditBtn') }}
            </button>
          </template>

          <!-- Normal Preview Actions (or explicit retrySafe pre-tx retry with same planId) -->
          <template v-else>
            <button
              ref="cancelBtnRef"
              type="button"
              data-testid="change-plan-cancel-btn"
              :data-modal-initial-focus="plan?.isProduction ? '' : undefined"
              class="btn"
              :disabled="isSubmitting"
              @click="handleClose"
            >
              {{ t('wb.common.cancel') }}
            </button>
            <button
              type="button"
              data-testid="change-plan-submit-btn"
              class="btn"
              :class="plan?.isProduction ? 'btn-danger' : 'btn-primary'"
              :disabled="!canSubmit"
              @click="submitPlan"
            >
              <Loader2 v-if="isSubmitting" class="w-3.5 h-3.5 animate-spin" />
              <CheckCircle2 v-else class="w-3.5 h-3.5" />
              {{
                isSubmitting
                  ? t('wb.changePlan.submittingBtn')
                  : canRetrySamePlan
                    ? t('wb.changePlan.retrySamePlanBtn')
                    : plan?.isProduction
                      ? t('wb.changePlan.commitProdBtn')
                      : t('wb.changePlan.commitBtn')
              }}
            </button>
          </template>
        </div>
      </div>
    </template>
  </BaseModal>
</template>
