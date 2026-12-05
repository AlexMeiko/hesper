<script setup lang="ts">
import { computed, shallowRef } from 'vue'
import {
  AlertOctagon,
  AlertTriangle,
  CheckCircle2,
  CircleSlash,
  Database,
  HelpCircle,
  Loader2,
  RefreshCw,
  RotateCcw,
  XCircle,
} from 'lucide-vue-next'
import { api } from '@/api/client'
import {
  CleanupAction,
  CleanupVerifyStatus,
  DDLAtomicity,
  DropVerifyStatus,
  ObjectKind,
  StepOutcome,
  type CleanupVerifyResult,
  type CleanupVerifyTargetResult,
  type DropVerifyResult,
  type DropVerifyTargetResult,
  type MigrationStepResult,
} from '@/api/types'
import { useConnectionsStore } from '@/stores/connections'
import { useUiStore, type DDLReportModalState } from '@/stores/ui'
import { describeRemoval, describeStepCompletion } from '@/utils/cleanupReport'
import { runWithSSHChallenges } from '@/utils/sshChallenge'
import BaseModal from './BaseModal.vue'

const uiStore = useUiStore()
const connStore = useConnectionsStore()

const state = computed(() => uiStore.ddlReportModal)
const report = computed(() => state.value?.report ?? null)
// The modal instance is shared by every report, so the busy state belongs to the report that started the
// verification: a slow request of a closed or replaced report must not disable the report shown now.
const verifyingFor = shallowRef<typeof uiStore.ddlReportModal>(null)
const verifying = computed(() => verifyingFor.value !== null && verifyingFor.value === state.value)

const isTargetChanged = computed(() => {
  const cur = state.value
  if (!cur) return false
  if (connStore.isSavingConnection(cur.connectionId)) return true
  if (connStore.getConnectionEpoch(cur.connectionId) !== cur.connEpoch) return true
  const liveConn = connStore.getConnection(cur.connectionId)
  if (!liveConn) return true
  const snap = cur.targetSnapshot
  if (snap) {
    if (liveConn.driver !== snap.engine) return true
    if ((snap.filePath ?? '') !== (liveConn.params.filePath ?? '')) return true
    if ((snap.host ?? '') !== (liveConn.params.host ?? '')) return true
    if (snap.port && snap.port !== liveConn.params.port) return true
  }
  return false
})

const displayTargetSummary = computed(() => {
  const cur = state.value
  if (!cur) return ''
  if (cur.targetSummary) return cur.targetSummary
  const snap = cur.targetSnapshot
  if (snap?.filePath) return snap.filePath
  const parts: string[] = [cur.connectionId]
  if (snap?.host) parts.push(snap.port ? `${snap.host}:${snap.port}` : snap.host)
  if (cur.database) parts.push(cur.database)
  if (cur.schema) parts.push(cur.schema)
  return parts.join(' · ')
})

const modalTitle = computed(() => {
  if (!report.value) return '执行报告'
  if (report.value.action === CleanupAction.CleanupActionTruncate) return '清空表执行报告'
  if (report.value.action === CleanupAction.CleanupActionDrop) return '删除对象执行报告'
  return '表结构变更执行报告'
})

const overallBadge = computed(() => {
  switch (report.value?.overallStatus) {
    case 'succeeded':
      return { label: '全部生效', cls: 'bg-success-soft text-success' }
    case 'rolled_back':
      return { label: '已全部回滚', cls: 'bg-subtle text-ink-secondary' }
    case 'partial_applied':
      return { label: '部分已生效', cls: 'bg-warning-soft text-warning' }
    case 'outcome_unknown':
      return { label: '存在结果未知步骤', cls: 'bg-danger-soft text-danger' }
    default:
      return { label: '执行失败', cls: 'bg-danger-soft text-danger' }
  }
})

const atomicityLabel = computed(() => {
  switch (report.value?.planAtomicity) {
    case DDLAtomicity.AtomicityTransactional:
      return '事务执行'
    case DDLAtomicity.AtomicitySingleStmt:
      return '单语句执行'
    case DDLAtomicity.AtomicityNonAtomic:
      return '非原子逐项执行'
    default:
      return ''
  }
})

// What the batch removed, each target counted once, when the report says where each removal came from (PostgreSQL
// DROP).
const completionSummary = computed(() => describeRemoval(report.value) ?? '')

const unknownSteps = computed<MigrationStepResult[]>(() =>
  (report.value?.stepResults ?? []).filter((s) => s.outcome === StepOutcome.StepOutcomeUnknown),
)

const verifyActionKind = computed<'verify_table_data' | 'verify_object_exists' | 'verify_table_ddl' | null>(() => {
  if (!report.value?.requireInspectDdl) return null
  if (unknownSteps.value.some((s) => s.recoveryFact === 'verify_table_ddl')) {
    return 'verify_table_ddl'
  }
  if (unknownSteps.value.some((s) => s.recoveryFact === 'verify_table_data')) {
    return 'verify_table_data'
  }
  if (unknownSteps.value.some((s) => s.recoveryFact === 'verify_object_exists')) {
    return 'verify_object_exists'
  }
  if (report.value.action === CleanupAction.CleanupActionTruncate) {
    return 'verify_table_data'
  }
  if (report.value.action === CleanupAction.CleanupActionDrop) {
    return 'verify_object_exists'
  }
  return 'verify_table_ddl'
})

function stepBadge(outcome: StepOutcome) {
  switch (outcome) {
    case StepOutcome.StepApplied:
      return { label: '已生效', cls: 'bg-success-soft text-success', icon: CheckCircle2 }
    case StepOutcome.StepRolledBack:
      return { label: '已回滚', cls: 'bg-subtle text-ink-secondary', icon: RotateCcw }
    case StepOutcome.StepFailed:
      return { label: '失败', cls: 'bg-danger-soft text-danger', icon: XCircle }
    case StepOutcome.StepNotRun:
      return { label: '未执行', cls: 'bg-subtle text-ink-muted', icon: CircleSlash }
    case StepOutcome.StepOutcomeUnknown:
      return { label: '结果未知', cls: 'bg-danger text-white', icon: HelpCircle }
    default:
      return { label: String(outcome), cls: 'bg-subtle text-ink-muted', icon: HelpCircle }
  }
}

// Independent read-only catalog check for a DROP whose outcome is unknown, pinned to this report's snapshot.
interface DropCheck {
  for: DDLReportModalState
  results: DropVerifyTargetResult[]
  error: string
  batchWarning: string
  checkedAt: Date | null
}
const dropCheck = shallowRef<DropCheck | null>(null)
const shownDropCheck = computed(() =>
  dropCheck.value && dropCheck.value.for === state.value ? dropCheck.value : null,
)

function collectUnknownVerifyTargets(): string[] {
  const targets: string[] = []
  for (const s of unknownSteps.value) {
    const names = s.verifyTargets && s.verifyTargets.length > 0 ? s.verifyTargets : (s.targets ?? [])
    for (const t of names) {
      if (t && !targets.includes(t)) targets.push(t)
    }
  }
  return targets
}

function dropCheckLabel(r: DropVerifyTargetResult): string {
  switch (r.status) {
    case DropVerifyStatus.DropVerifyVisible:
      return `同名对象当前可见 (${(r.actualKind && kindLabels[r.actualKind]) || '其他类型'})`
    case DropVerifyStatus.DropVerifyNotFound:
      return '当前账号目录中未见'
    case DropVerifyStatus.DropVerifyNoPrivilege:
      return '无法核对：当前账号无权核对该目标'
    case DropVerifyStatus.DropVerifyNotChecked:
      return r.disconnected ? '未核对：连接已断开，本对象未核对' : '未核对：核对已中止，本对象未核对'
    default:
      return '无法核对：目录读取失败'
  }
}

// Asks the backend to check, on a connection pinned to this report's original TargetSnapshot, whether each
// unknown-DROP target name (including any guarded cascade candidates reported in verifyTargets) is currently
// visible in the catalog and its kind. The report stays open with its unknown outcome; even a visible
// same-named object may have been recreated afterward.
async function handleVerifyObjectExists() {
  const cur = state.value
  if (!cur || verifyingFor.value === cur || isTargetChanged.value) return
  const targets = collectUnknownVerifyTargets()
  const snapshot = cur.targetSnapshot
  if (targets.length === 0 || !snapshot) {
    const error =
      targets.length === 0
        ? '报告中没有结果未知的目标对象'
        : '报告缺少原执行目标信息，无法核对，请手动连接原目标核实'
    dropCheck.value = { for: cur, results: [], error, batchWarning: '', checkedAt: null }
    return
  }
  verifyingFor.value = cur
  try {
    const req = {
      connectionId: cur.connectionId,
      database: cur.database,
      schema: cur.schema,
      targets,
      targetSnapshot: snapshot,
    }
    const outcome = await runWithSSHChallenges<DropVerifyResult>({
      run: (secret) =>
        secret
          ? api.verifyDropTargetsWithSSHSecret(req, secret.secret, secret.saveSecret)
          : api.verifyDropTargets(req),
      isStillCurrent: () => uiStore.ddlReportModal === cur && !isTargetChanged.value,
      onTrustHostKey: (hostPort, algorithm, fingerprint) => api.trustSSHHostKey(hostPort, algorithm, fingerprint),
      onCredentialSaved: () => {
        void connStore.loadConnections()
      },
    })
    // Only the report that asked gets the result: a closed or replaced report gets nothing written back.
    if (uiStore.ddlReportModal !== cur) return
    if (!outcome.ok) {
      if (outcome.canceled || outcome.aborted) return
      dropCheck.value = {
        for: cur,
        results: [],
        error: outcome.error?.message || '目录核对请求失败，请手动连接原目标核实',
        batchWarning: '',
        checkedAt: null,
      }
      return
    }
    dropCheck.value = {
      for: cur,
      results: outcome.value.targets ?? [],
      error: '',
      batchWarning: outcome.value.batchWarning ?? '',
      checkedAt: new Date(),
    }
  } finally {
    if (verifyingFor.value === cur) verifyingFor.value = null
  }
}

// The independent read-only check of a TRUNCATE whose outcome is unknown, bound to the report that asked for it.
interface TableCheck {
  for: DDLReportModalState
  results: CleanupVerifyTargetResult[]
  error: string
  checkedAt: Date | null
}
const tableCheck = shallowRef<TableCheck | null>(null)
const shownTableCheck = computed(() =>
  tableCheck.value && tableCheck.value.for === state.value ? tableCheck.value : null,
)

const kindLabels: Partial<Record<ObjectKind, string>> = {
  [ObjectKind.ObjectTable]: '表',
  [ObjectKind.ObjectView]: '视图',
  [ObjectKind.ObjectMatView]: '物化视图',
  [ObjectKind.ObjectSequence]: '序列',
}

// Each label says only what the check saw: rows written or deleted by other sessions look the same as a TRUNCATE
// that did or did not take effect, so none of them claims the outcome of the step. Only the two "rows" labels
// come from a read, and only of an object the check confirmed to be a table; "未读取" appears only where no row of
// the object was read. A table left unchecked names a lost connection only when the check confirmed it.
function tableCheckLabel(r: CleanupVerifyTargetResult): string {
  switch (r.status) {
    case CleanupVerifyStatus.VerifyHasVisibleRows:
      return '核对时有可见行 (当前账号可见)'
    case CleanupVerifyStatus.VerifyNoVisibleRows:
      return '核对时无可见行 (仅限当前账号可见的范围)'
    case CleanupVerifyStatus.VerifyTargetMissing:
      return '无法核对：原名称下未找到该表'
    case CleanupVerifyStatus.VerifyKindChanged:
      return `无法核对：该名称现在是${(r.actualKind && kindLabels[r.actualKind]) || '其他类型的对象'}，未读取`
    case CleanupVerifyStatus.VerifyKindUnconfirmed:
      return '无法核对：目录中查不到该名称 (可能已不存在，或当前账号无权查看)，无法确认它是表，未读取'
    case CleanupVerifyStatus.VerifySchemaChanged:
      return '无法核对：核对期间所属 Schema 被改名或替换，无法确认核对的是原表，未读取'
    case CleanupVerifyStatus.VerifyNoPrivilege:
      return '无法核对：当前账号无权核对该目标'
    case CleanupVerifyStatus.VerifyNotChecked:
      return r.disconnected ? '未核对：连接已断开，本表未核对' : '未核对：核对已中止，本表未核对'
    default:
      return '无法核对：读取失败'
  }
}

function formatCheckTime(d: Date): string {
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
}

// Asks the backend to read, on a connection pinned to this report's original target, whether each target table
// still has a row the account can see. Open tabs, their pages, filters and drafts are left untouched, and the
// report stays open with its unknown outcome; the result only describes the tables when they were read.
async function handleVerifyTableData() {
  const cur = state.value
  if (!cur || verifyingFor.value === cur || isTargetChanged.value) return
  const targets = collectUnknownVerifyTargets()
  const snapshot = cur.targetSnapshot
  if (targets.length === 0 || !snapshot) {
    const error = targets.length === 0 ? '报告中没有结果未知的目标表' : '报告缺少原执行目标信息，无法核对'
    tableCheck.value = { for: cur, results: [], error, checkedAt: null }
    return
  }
  verifyingFor.value = cur
  try {
    const req = {
      connectionId: cur.connectionId,
      database: cur.database,
      schema: cur.schema,
      tables: targets,
      targetSnapshot: snapshot,
    }
    const outcome = await runWithSSHChallenges<CleanupVerifyResult>({
      run: (secret) =>
        secret
          ? api.verifyCleanupTargetsWithSSHSecret(req, secret.secret, secret.saveSecret)
          : api.verifyCleanupTargets(req),
      isStillCurrent: () => uiStore.ddlReportModal === cur && !isTargetChanged.value,
      onTrustHostKey: (hostPort, algorithm, fingerprint) => api.trustSSHHostKey(hostPort, algorithm, fingerprint),
      onCredentialSaved: () => {
        void connStore.loadConnections()
      },
    })
    // Only the report that asked gets the result: a closed or replaced report gets nothing written back.
    if (uiStore.ddlReportModal !== cur) return
    if (!outcome.ok) {
      if (outcome.canceled || outcome.aborted) return
      tableCheck.value = {
        for: cur,
        results: [],
        error: outcome.error?.message || '核对请求失败',
        checkedAt: null,
      }
      return
    }
    tableCheck.value = { for: cur, results: outcome.value.targets ?? [], error: '', checkedAt: new Date() }
  } finally {
    if (verifyingFor.value === cur) verifyingFor.value = null
  }
}
</script>

<template>
  <BaseModal
    :open="Boolean(state && report)"
    max-width-class="max-w-2xl"
    max-height-class="max-h-[86vh]"
    z-index-class="z-50"
    test-id="ddl-report-modal"
    @close="uiStore.closeDdlReportModal()"
  >
    <template #header>
      <div class="flex items-center gap-2 min-w-0">
        <AlertOctagon v-if="report?.requireInspectDdl" class="w-4 h-4 shrink-0 text-danger" />
        <CheckCircle2 v-else-if="report?.overallStatus === 'succeeded'" class="w-4 h-4 shrink-0 text-success" />
        <AlertTriangle v-else class="w-4 h-4 shrink-0 text-warning" />
        <span class="font-semibold text-sm text-ink truncate">{{ modalTitle }}</span>
        <span
          data-testid="ddl-report-overall-badge"
          class="px-2 py-0.5 rounded-full text-[11px] font-semibold shrink-0"
          :class="overallBadge.cls"
        >
          {{ overallBadge.label }}
        </span>
        <span
          v-if="atomicityLabel"
          class="px-2 py-0.5 rounded-full text-[11px] bg-subtle text-ink-secondary shrink-0"
        >
          {{ atomicityLabel }}
        </span>
      </div>
    </template>

    <div v-if="state && report" class="p-5 space-y-4 overflow-y-auto text-xs">
      <!-- Critical Outcome Unknown Warning (NO RETRY BUTTON) -->
      <div
        v-if="report.requireInspectDdl"
        data-testid="ddl-report-unknown-banner"
        class="rounded-lg border border-danger bg-danger-soft text-danger p-3.5 space-y-2.5"
      >
        <div class="flex items-start gap-2">
          <AlertOctagon class="w-4 h-4 shrink-0 mt-0.5" />
          <div class="space-y-1 min-w-0">
            <div class="font-semibold text-[13px]">存在结果未知步骤，请先核对数据库现状，切勿直接重试</div>
            <p class="m-0 leading-relaxed">
              对应语句已发送至数据库，但在收到最终确认前连接中断或发生未知传输异常，因此无法确认该步骤是否已经生效。
            </p>
            <p
              v-if="displayTargetSummary"
              data-testid="ddl-report-target-summary"
              class="m-0 font-mono-tabular text-[11px] opacity-90 break-all"
            >
              原执行目标：{{ displayTargetSummary }}
            </p>
            <p
              v-if="isTargetChanged"
              data-testid="ddl-report-target-changed-notice"
              class="m-0 font-semibold"
            >
              原连接配置或状态已变化，已停用自动核对以避免误读其他目标。请手动连接上述原目标核实现状。
            </p>
            <p
              v-else-if="verifyActionKind === 'verify_object_exists'"
              data-testid="ddl-verify-drop-note"
              class="m-0 font-medium"
            >
              点击核对后，将按原执行目标快照在只读连接上查询本次待核对对象是否在目录中可见及其类型；即使看见同名对象也可能是事后重建的，原报告仍保留结果未知状态。
            </p>
            <p
              v-else-if="verifyActionKind === 'verify_table_data'"
              data-testid="ddl-verify-table-note"
              class="m-0 font-medium"
            >
              点击核对后，将在原执行目标上逐表只读检查是否还有当前账号可见的行：先确认该名称仍是一张表，再从这张表最多读取一行常量，不读取业务列，也不改动已打开的标签、筛选和草稿。
            </p>
            <p
              v-else-if="verifyActionKind === 'verify_table_ddl'"
              data-testid="ddl-verify-designer-note"
              class="m-0 font-medium"
            >
              请在表设计器中点击「重新加载」或通过「结构 / DDL」核实目标表的当前列、索引、约束与触发器现状，确认实际生效状态后再决定后续操作，切勿直接重试。
            </p>
          </div>
        </div>

        <div
          v-if="!isTargetChanged && (verifyActionKind === 'verify_object_exists' || verifyActionKind === 'verify_table_data')"
          class="flex flex-wrap items-center gap-2 pt-0.5"
        >
          <button
            v-if="verifyActionKind === 'verify_object_exists'"
            type="button"
            data-testid="ddl-verify-objects-btn"
            class="btn btn-sm"
            :disabled="verifying"
            @click="handleVerifyObjectExists"
          >
            <Loader2 v-if="verifying" class="w-3.5 h-3.5 animate-spin" />
            <RefreshCw v-else class="w-3.5 h-3.5" />
            核对原目标对象是否存在
          </button>

          <button
            v-if="verifyActionKind === 'verify_table_data'"
            type="button"
            data-testid="ddl-verify-table-data-btn"
            class="btn btn-sm"
            :disabled="verifying"
            @click="handleVerifyTableData"
          >
            <Loader2 v-if="verifying" class="w-3.5 h-3.5 animate-spin" />
            <Database v-else class="w-3.5 h-3.5" />
            只读核对目标表现状
          </button>
        </div>

        <div
          v-if="shownDropCheck"
          data-testid="ddl-verify-drop-results"
          class="rounded border border-danger/40 bg-surface text-ink p-2.5 space-y-1.5"
        >
          <div class="flex flex-wrap items-baseline justify-between gap-2">
            <span class="font-semibold">只读目录核对结果</span>
            <span
              v-if="!shownDropCheck.error && shownDropCheck.checkedAt && shownDropCheck.results.length > 0"
              data-testid="ddl-verify-drop-time"
              class="text-[11px] text-ink-muted"
            >
              本批核对完成于 {{ formatCheckTime(shownDropCheck.checkedAt) }}，即使同名对象当前可见也可能是事后重建的，不能证明删除是否生效
            </span>
          </div>
          <p
            v-if="shownDropCheck.error"
            data-testid="ddl-verify-drop-error"
            class="m-0 text-danger break-all"
          >
            核对未完成：{{ shownDropCheck.error }}
          </p>
          <template v-else>
            <p
              v-if="shownDropCheck.batchWarning"
              data-testid="ddl-verify-drop-warning"
              class="m-0 text-warning break-all"
            >
              {{ shownDropCheck.batchWarning }}
            </p>
            <ul class="m-0 p-0 list-none space-y-1">
              <li
                v-for="r in shownDropCheck.results"
                :key="r.target"
                data-testid="ddl-verify-drop-result"
                :data-target="r.target"
                :data-status="r.status"
                class="flex flex-wrap items-baseline gap-x-2 gap-y-0.5"
              >
                <span class="font-mono-tabular text-[11px] px-1.5 py-0.5 rounded bg-subtle text-ink-secondary">{{ r.target }}</span>
                <span>{{ dropCheckLabel(r) }}</span>
                <span
                  v-if="r.rawDbError"
                  class="w-full font-mono-tabular text-[11px] text-danger break-all select-text"
                >
                  {{ r.rawDbError }}
                </span>
              </li>
            </ul>
          </template>
        </div>

        <div
          v-if="shownTableCheck"
          data-testid="ddl-verify-table-results"
          class="rounded border border-danger/40 bg-surface text-ink p-2.5 space-y-1.5"
        >
          <div class="flex flex-wrap items-baseline justify-between gap-2">
            <span class="font-semibold">只读核对结果</span>
            <span
              v-if="!shownTableCheck.error && shownTableCheck.checkedAt && shownTableCheck.results.length > 0"
              data-testid="ddl-verify-table-time"
              class="text-[11px] text-ink-muted"
            >
              本批核对完成于 {{ formatCheckTime(shownTableCheck.checkedAt) }}，各表结果仅说明各自读取当时的现状，不能证明清空是否生效
            </span>
          </div>
          <p
            v-if="shownTableCheck.error"
            data-testid="ddl-verify-table-error"
            class="m-0 text-danger break-all"
          >
            核对未完成：{{ shownTableCheck.error }}
          </p>
          <ul v-else class="m-0 p-0 list-none space-y-1">
            <li
              v-for="r in shownTableCheck.results"
              :key="r.table"
              data-testid="ddl-verify-table-result"
              :data-table="r.table"
              :data-status="r.status"
              class="flex flex-wrap items-baseline gap-x-2 gap-y-0.5"
            >
              <span class="font-mono-tabular text-[11px] px-1.5 py-0.5 rounded bg-subtle text-ink-secondary">{{ r.table }}</span>
              <span>{{ tableCheckLabel(r) }}</span>
              <span
                v-if="r.rawDbError"
                class="w-full font-mono-tabular text-[11px] text-danger break-all select-text"
              >
                {{ r.rawDbError }}
              </span>
            </li>
          </ul>
        </div>
      </div>

      <!-- Prominent Post-Execution / Diagnostic Warning (shown for ALL overallStatus values) -->
      <div
        v-if="report.saveWarning"
        data-testid="ddl-report-save-warning"
        class="rounded-lg border border-warning bg-warning-soft text-warning p-3 flex items-start gap-2"
      >
        <AlertTriangle class="w-4 h-4 shrink-0 mt-0.5" />
        <div class="space-y-0.5 min-w-0">
          <div class="font-semibold">执行告警 / 恢复提示</div>
          <p class="m-0 leading-relaxed whitespace-pre-wrap break-all select-text">
            {{ report.saveWarning }}
          </p>
        </div>
      </div>

      <!-- Summary Counters -->
      <div class="rounded-lg border border-border bg-subtle px-3 py-2 flex flex-wrap items-center gap-4 text-ink-secondary">
        <span>已生效：<strong class="text-success">{{ report.succeededCount }}</strong></span>
        <span
          v-if="(report.stepResults ?? []).some((s) => s.outcome === StepOutcome.StepRolledBack)"
        >
          已回滚：<strong class="text-ink">{{ (report.stepResults ?? []).filter((s) => s.outcome === StepOutcome.StepRolledBack).length }}</strong>
        </span>
        <span>失败：<strong class="text-danger">{{ report.failedCount }}</strong></span>
        <span>结果未知：<strong class="text-danger">{{ report.unknownCount }}</strong></span>
        <span>总步数：<strong class="text-ink">{{ (report.stepResults ?? []).length }}</strong></span>
      </div>
      <p v-if="completionSummary" data-testid="ddl-report-completion-summary" class="m-0 text-ink-secondary">
        {{ completionSummary }}
      </p>

      <!-- Step-by-Step Five-State Breakdown -->
      <div class="space-y-2.5">
        <div
          v-for="step in report.stepResults ?? []"
          :key="step.index"
          data-testid="ddl-report-step"
          :data-outcome="step.outcome"
          class="rounded-lg border bg-canvas p-3 space-y-2"
          :class="
            step.outcome === StepOutcome.StepOutcomeUnknown
              ? 'border-danger'
              : step.outcome === StepOutcome.StepFailed
                ? 'border-danger/60'
                : 'border-border'
          "
        >
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div class="flex items-center gap-2 min-w-0">
              <span
                class="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] font-semibold shrink-0"
                :class="stepBadge(step.outcome).cls"
              >
                <component :is="stepBadge(step.outcome).icon" class="w-3 h-3" />
                {{ stepBadge(step.outcome).label }}
              </span>
              <span class="font-medium text-ink truncate">步骤 {{ step.index + 1 }} · {{ step.title }}</span>
            </div>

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

          <p
            v-if="describeStepCompletion(step)"
            data-testid="ddl-report-step-completion"
            :data-completion="step.completion || ''"
            class="m-0 text-[11px] text-ink-secondary"
          >
            {{ describeStepCompletion(step) }}
          </p>

          <pre
            class="m-0 p-2 rounded border border-border bg-surface text-ink font-mono-tabular text-[12px] whitespace-pre-wrap break-all max-h-36 overflow-auto select-text"
          >{{ step.sql }}</pre>

          <div
            v-if="step.rawDbError"
            class="rounded border border-danger/35 bg-danger-soft/50 text-danger px-2.5 py-1.5 font-mono-tabular text-[11px] break-all select-text"
          >
            {{ step.rawDbError }}
          </div>
        </div>
      </div>
    </div>

    <template #footer>
      <div class="ml-auto flex items-center gap-2">
        <button
          type="button"
          data-testid="ddl-report-close-btn"
          data-modal-initial-focus
          class="btn btn-primary"
          @click="uiStore.closeDdlReportModal()"
        >
          关闭
        </button>
      </div>
    </template>
  </BaseModal>
</template>
