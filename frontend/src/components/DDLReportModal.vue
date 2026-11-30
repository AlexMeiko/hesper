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
import { CleanupAction, DDLAtomicity, StepOutcome, type MigrationStepResult } from '@/api/types'
import { useConnectionsStore } from '@/stores/connections'
import { useSchemaStore } from '@/stores/schema'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore } from '@/stores/workspace'
import BaseModal from './BaseModal.vue'

const uiStore = useUiStore()
const connStore = useConnectionsStore()
const schemaStore = useSchemaStore()
const wsStore = useWorkspaceStore()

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
  return report.value.action === CleanupAction.CleanupActionTruncate ? '清空表执行报告' : '删除对象执行报告'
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

const unknownSteps = computed<MigrationStepResult[]>(() =>
  (report.value?.stepResults ?? []).filter((s) => s.outcome === StepOutcome.StepOutcomeUnknown),
)

const verifyActionKind = computed<'verify_table_data' | 'verify_object_exists' | null>(() => {
  if (!report.value?.requireInspectDdl) return null
  if (unknownSteps.value.some((s) => s.recoveryFact === 'verify_table_data')) {
    return 'verify_table_data'
  }
  if (unknownSteps.value.some((s) => s.recoveryFact === 'verify_object_exists')) {
    return 'verify_object_exists'
  }
  return report.value.action === CleanupAction.CleanupActionTruncate
    ? 'verify_table_data'
    : 'verify_object_exists'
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

async function handleVerifyObjectExists() {
  const cur = state.value
  if (!cur || verifyingFor.value === cur || isTargetChanged.value) return
  verifyingFor.value = cur
  try {
    const res = await schemaStore.loadObjects(cur.connectionId, cur.database, cur.schema, true)
    // Only report back to the report that asked; a closed or replaced report must not get this notice.
    if (!res || uiStore.ddlReportModal !== cur || isTargetChanged.value) return
    uiStore.notify('info', '已刷新原目标对象列表', '请核对目标对象是否仍存在于当前数据库')
  } catch {
    // schemaStore.loadObjects already notifies on error; keep report open
  } finally {
    if (verifyingFor.value === cur) verifyingFor.value = null
  }
}

async function handleVerifyTableData() {
  const cur = state.value
  if (!cur || verifyingFor.value === cur || isTargetChanged.value) return
  verifyingFor.value = cur
  try {
    const targets: string[] = []
    for (const s of unknownSteps.value) {
      for (const t of s.targets ?? []) {
        if (t && !targets.includes(t)) targets.push(t)
      }
    }
    if (targets.length === 0) return

    const isMultiDb = connStore.getActive(cur.connectionId)?.capabilities.hasDatabases !== false
    let allVerified = true
    for (const table of targets) {
      // Stop as soon as this report was replaced or closed so old targets are never refreshed or opened.
      if (isTargetChanged.value || uiStore.ddlReportModal !== cur) {
        allVerified = false
        break
      }
      const existing = wsStore.tabs.find(
        (t): t is Extract<typeof t, { kind: 'browse' }> =>
          t.kind === 'browse' &&
          t.connectionId === cur.connectionId &&
          t.schema === cur.schema &&
          t.table === table &&
          (!isMultiDb || t.database === cur.database || !cur.database),
      )
      if (existing) {
        wsStore.setActiveTab(existing.id)
        // The draft-discard confirm can keep this refresh waiting; bind it to this report's target so it
        // sends nothing once the connection changed or this report was replaced or closed meanwhile.
        const refreshed = await wsStore.refreshBrowseTab(existing.id, {
          reloadDetail: false,
          actionLabel: '核对目标表数据',
          expectedConnEpoch: cur.connEpoch,
          guard: () => uiStore.ddlReportModal === cur && !isTargetChanged.value,
        })
        if (!refreshed || isTargetChanged.value || existing.loadedConnEpoch !== cur.connEpoch) {
          allVerified = false
          break
        }
      } else {
        const tab = await wsStore.openTableBrowse(cur.connectionId, cur.database, cur.schema, table)
        if (!tab || tab.error || !tab.response || tab.loadedConnEpoch !== cur.connEpoch || isTargetChanged.value) {
          allVerified = false
          break
        }
      }
    }

    if (allVerified && !isTargetChanged.value && uiStore.ddlReportModal === cur) {
      uiStore.closeDdlReportModal()
    }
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
            <p v-else-if="verifyActionKind === 'verify_table_data'" class="m-0 font-medium">
              注意：仅刷新左侧对象树不能证明表内数据已被清空，请直接打开目标表查看实际数据行。
            </p>
          </div>
        </div>

        <div v-if="!isTargetChanged" class="flex flex-wrap items-center gap-2 pt-0.5">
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
            刷新对象列表核对是否存在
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
            打开 / 刷新目标表数据核对
          </button>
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
