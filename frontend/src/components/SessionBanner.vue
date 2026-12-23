<script setup lang="ts">
import { computed } from 'vue'
import { AlertOctagon, Ban, Info, RefreshCw, RotateCcw, ShieldAlert } from 'lucide-vue-next'
import { ErrorCode, SessionState, type AppError } from '@/api/types'
import { AlertBanner } from '@/components/ui'
import { useI18n } from '@/i18n'

const { t } = useI18n()

const props = defineProps<{
  error?: AppError | null
  sessionState?: SessionState
  snapshotExpired?: boolean
  expiredMessage?: string
  noticeMessage?: string
}>()

const emit = defineEmits<{
  (e: 'reconnect'): void
  (e: 'rollback'): void
  (e: 'rerun-expired'): void
}>()

const isCommitUnknown = computed(
  () =>
    props.sessionState === SessionState.SessionCommitUnknown ||
    props.error?.code === ErrorCode.ErrCommitOutcomeUnknown,
)

const isSessionLost = computed(
  () =>
    !isCommitUnknown.value &&
    (props.sessionState === SessionState.SessionLost || props.error?.code === ErrorCode.ErrSessionLost),
)

const isFailedTx = computed(
  () => !isCommitUnknown.value && !isSessionLost.value && props.sessionState === SessionState.SessionAliveFailedTx,
)

const isCanceled = computed(() => props.error?.code === ErrorCode.ErrStatementCanceled)
const isReadOnlyDenied = computed(() => props.error?.code === ErrorCode.ErrReadOnlyDenied)
</script>

<template>
  <div class="flex flex-col gap-1.5">
    <!-- 1. HIGHEST SEVERITY: Commit / Write Outcome Unknown — NEVER show a retry button! -->
    <AlertBanner
      v-if="isCommitUnknown"
      data-testid="commit-unknown-banner"
      tone="danger"
    >
      <template #icon>
        <AlertOctagon class="w-4 h-4 shrink-0 mt-0.5" />
      </template>
      <div class="font-semibold text-[13px]">{{ t('wb.sessionBanner.commitUnknownTitle') }}</div>
      <p class="m-0 leading-relaxed opacity-95">
        {{ t('wb.sessionBanner.commitUnknownDefault') }}
      </p>
      <p
        v-if="error?.message && error.message !== t('wb.sessionBanner.commitUnknownDefault')"
        class="m-0 leading-relaxed text-[11px] opacity-90 break-words"
      >
        {{ error.message }}
      </p>
      <p v-if="error?.detail" class="m-0 font-mono-tabular text-[11px] opacity-80 break-all">
        {{ error.detail }}
      </p>
      <template #action>
        <button
          type="button"
          data-testid="commit-unknown-reconnect-btn"
          class="btn border-danger text-danger"
          @click="emit('reconnect')"
        >
          <RefreshCw class="w-3.5 h-3.5" />
          {{ t('wb.sessionBanner.commitUnknownReconnect') }}
        </button>
      </template>
    </AlertBanner>

    <!-- 2. Session Lost (unconfirmed cancel, force abort, or network drop before write) -->
    <AlertBanner
      v-else-if="isSessionLost"
      data-testid="session-lost-banner"
      tone="warning"
      compact
      :title="t('wb.sessionBanner.sessionLostTitle')"
    >
      <p class="m-0 opacity-95">
        {{ error?.message || t('wb.sessionBanner.sessionLostDefault') }}
      </p>
      <p v-if="error?.detail" class="m-0 font-mono-tabular text-[11px] opacity-80 break-all">
        {{ error.detail }}
      </p>
      <template #action>
        <button type="button" class="btn shrink-0" @click="emit('reconnect')">
          <RefreshCw class="w-3.5 h-3.5" />
          {{ t('wb.sessionBanner.reconnectInNewSession') }}
        </button>
      </template>
    </AlertBanner>

    <!-- 3. Failed Transaction (e.g. PostgreSQL after error/cancel inside BEGIN) -->
    <AlertBanner
      v-if="isFailedTx"
      data-testid="failed-tx-banner"
      tone="warning"
      compact
      align="center"
    >
      <span>{{ t('wb.sessionBanner.failedTxMessage') }}</span>
      <template #action>
        <button type="button" class="btn shrink-0" @click="emit('rollback')">
          <RotateCcw class="w-3.5 h-3.5" />
          {{ t('wb.sessionBanner.runRollback') }}
        </button>
      </template>
    </AlertBanner>

    <!-- 4. Statement Canceled (Session Preserved) -->
    <AlertBanner
      v-if="isCanceled && !isSessionLost && !isCommitUnknown"
      data-testid="canceled-banner"
      tone="info"
      compact
    >
      <template #icon>
        <Ban class="w-4 h-4 shrink-0 mt-0.5" />
      </template>
      <span class="font-semibold">{{ t('wb.sessionBanner.canceledPrefix') }}</span>
      <span>{{ error?.message || t('wb.sessionBanner.canceledDefault') }}</span>
      <span v-if="error?.detail" class="ml-1.5 font-mono-tabular opacity-80">({{ error.detail }})</span>
    </AlertBanner>

    <!-- 5. Read-Only Denied -->
    <AlertBanner
      v-else-if="isReadOnlyDenied && !isCommitUnknown && !isSessionLost"
      data-testid="readonly-banner"
      tone="warning"
      compact
      :title="t('wb.sessionBanner.readOnlyDeniedTitle')"
    >
      <template #icon>
        <ShieldAlert class="w-4 h-4 shrink-0 mt-0.5" />
      </template>
      <p class="m-0">{{ error?.message }}</p>
      <p v-if="error?.detail" class="m-0 font-mono-tabular text-[11px] opacity-85 break-all">{{ error.detail }}</p>
    </AlertBanner>

    <!-- 6. Other SQL / Execution Errors -->
    <AlertBanner
      v-else-if="error && !isCommitUnknown && !isSessionLost"
      data-testid="error-banner"
      tone="danger"
      compact
    >
      <div class="font-semibold">
        {{ error.message }}
        <span v-if="error.sqlState" class="ml-1.5 font-mono-tabular text-[11px] opacity-80">
          SQLSTATE {{ error.sqlState }}
        </span>
        <span v-if="error.line" class="ml-1.5 font-mono-tabular text-[11px] opacity-80">
          {{ t('wb.sessionBanner.errorLine', { line: error.line }) }}
        </span>
      </div>
      <p v-if="error.detail" class="m-0 font-mono-tabular text-[11px] opacity-90 break-all">{{ error.detail }}</p>
    </AlertBanner>

    <!-- 7. Snapshot Expired (Execute-Once Rule: NEVER auto-rerun, explicit button only) -->
    <AlertBanner
      v-if="snapshotExpired"
      data-testid="snapshot-expired-banner"
      tone="warning"
      compact
      align="center"
    >
      <template #icon>
        <Info class="w-4 h-4 shrink-0" />
      </template>
      <span>
        {{ expiredMessage || t('wb.sessionBanner.snapshotExpiredDefault') }}
      </span>
      <template #action>
        <button type="button" class="btn shrink-0" @click="emit('rerun-expired')">
          <RefreshCw class="w-3.5 h-3.5" />
          {{ t('wb.sessionBanner.rerunSql') }}
        </button>
      </template>
    </AlertBanner>

    <!-- 8. Calm Notice (e.g. Cancel sent / Reconnected) -->
    <AlertBanner
      v-else-if="noticeMessage && !error && !isCommitUnknown && !isSessionLost"
      tone="neutral"
      compact
      align="center"
      class="py-1.5"
    >
      <template #icon>
        <Info class="w-3.5 h-3.5 shrink-0" />
      </template>
      <span>{{ noticeMessage }}</span>
    </AlertBanner>
  </div>
</template>
