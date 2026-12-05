<script setup lang="ts">
import { computed } from 'vue'
import {
  AlertOctagon,
  AlertTriangle,
  CheckCircle2,
  Copy,
  Loader2,
  RefreshCw,
  Send,
  Shield,
  ShieldAlert,
} from 'lucide-vue-next'
import type { AppError, TableDesignMode, TableDesignPlan } from '@/api/types'
import { useI18n } from '@/i18n'
import BaseModal from './BaseModal.vue'

const props = defineProps<{
  open: boolean
  mode: TableDesignMode
  envHex: string
  targetPath: string
  isProduction: boolean
  isReadOnly: boolean
  plan: TableDesignPlan | null
  atomicityBadge: { label: string; cls: string } | null
  previewLoading: boolean
  previewOutdated: boolean
  applying: boolean
  editLocked: boolean
  applyDisabled: boolean
  applyDisabledReason: string
  previewError: AppError | null
  applyError: AppError | null
  errorMessage: string
  schemaChangedPrompt: string
  planInvalidatedPrompt: string
  staleNotice: string
  isConnEpochStale: boolean
  reloadRequired: boolean
}>()

const emit = defineEmits<{
  (e: 'close'): void
  (e: 'refresh'): void
  (e: 'copy'): void
  (e: 'apply'): void
  (e: 'reload'): void
}>()

const { t } = useI18n()

const staleBannerMessage = computed(() => {
  if (props.schemaChangedPrompt) return props.schemaChangedPrompt
  if (props.planInvalidatedPrompt) return props.planInvalidatedPrompt
  if (props.staleNotice) return props.staleNotice
  if (props.isConnEpochStale) return t('tools.designer.staleFallbackNotice')
  if (props.previewOutdated) return t('tools.designer.previewOutdatedBanner')
  return ''
})

const needsLiveReload = computed(
  () => Boolean(props.schemaChangedPrompt || props.reloadRequired),
)

function handleClose() {
  if (props.applying) return
  emit('close')
}
</script>

<template>
  <BaseModal
    :open="open"
    max-width-class="max-w-3xl"
    max-height-class="max-h-[86vh]"
    z-index-class="z-50"
    test-id="designer-plan-modal"
    @close="handleClose"
  >
    <template #header>
      <div class="flex flex-wrap items-center justify-between gap-2 min-w-0 pr-2">
        <div class="flex items-center gap-2 min-w-0">
          <span class="w-2 h-4 rounded-full shrink-0" :style="{ background: envHex }" />
          <div class="min-w-0">
            <div class="font-semibold text-sm text-ink truncate">
              {{ mode === 'create' ? t('tools.designer.planModalTitleCreate') : t('tools.designer.planModalTitleAlter') }}
            </div>
            <div class="text-[11px] font-mono-tabular text-ink-muted truncate mt-0.5">
              {{ targetPath }}
            </div>
          </div>
        </div>

        <div class="flex flex-wrap items-center gap-1.5 shrink-0">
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
            data-testid="designer-plan-steps-count"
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
      </div>
    </template>

    <div class="flex-1 min-h-0 overflow-y-auto p-5 space-y-4 bg-canvas text-xs">
      <!-- Read-Only Inspection Notice -->
      <div
        v-if="isReadOnly"
        data-testid="designer-preview-readonly-banner"
        class="rounded-lg border border-warning bg-warning-soft text-warning px-3.5 py-2.5 flex items-center gap-2"
      >
        <Shield class="w-4 h-4 shrink-0" />
        <span>{{ t('tools.designer.previewReadOnlyBanner') }}</span>
      </div>

      <!-- Production Environment Warning -->
      <div
        v-if="isProduction && !isReadOnly"
        data-testid="designer-preview-prod-warning"
        class="rounded-lg border border-danger bg-danger-soft text-danger px-3.5 py-2.5 flex items-start gap-2.5"
      >
        <ShieldAlert class="w-4 h-4 shrink-0 mt-0.5" />
        <div class="space-y-0.5">
          <div class="font-semibold">{{ t('tools.designer.previewProdWarningTitle') }}</div>
          <p class="m-0 leading-relaxed opacity-95">
            {{ t('tools.designer.previewProdWarningBody') }}
          </p>
        </div>
      </div>

      <!-- Plan Invalidated / Schema Changed / Outdated Banner -->
      <div
        v-if="staleBannerMessage"
        data-testid="designer-preview-stale-banner"
        class="rounded-lg border border-warning bg-warning-soft text-warning px-3.5 py-2.5 flex flex-wrap items-center justify-between gap-2"
      >
        <div class="flex items-start gap-2 min-w-0 flex-1">
          <AlertTriangle class="w-4 h-4 shrink-0 mt-0.5" />
          <span class="leading-relaxed font-medium">{{ staleBannerMessage }}</span>
        </div>
        <button
          v-if="needsLiveReload"
          type="button"
          data-testid="designer-preview-reload-live-btn"
          class="btn btn-sm shrink-0"
          :disabled="editLocked"
          @click="emit('reload')"
        >
          <RefreshCw class="w-3.5 h-3.5" />
          {{ t('tools.designer.reloadLiveBtn') }}
        </button>
      </div>

      <!-- Preview or Apply RPC Error -->
      <div
        v-if="previewError || applyError"
        data-testid="designer-preview-error"
        class="rounded-lg border border-danger bg-danger-soft text-danger p-3.5 space-y-1"
      >
        <div class="font-semibold flex items-center gap-1.5">
          <AlertOctagon class="w-4 h-4 shrink-0" />
          <span>{{ applyError ? t('tools.designer.applyFailed') : t('tools.designer.previewFailed') }}</span>
        </div>
        <p class="m-0 leading-relaxed">{{ errorMessage }}</p>
        <p v-if="(applyError || previewError)?.detail" class="m-0 font-mono-tabular text-[11px] opacity-90 break-all">
          {{ (applyError || previewError)?.detail }}
        </p>
      </div>

      <!-- Preview Loading -->
      <div
        v-if="previewLoading"
        data-testid="designer-preview-loading"
        class="py-12 flex items-center justify-center gap-2 text-ink-muted"
      >
        <Loader2 class="w-4 h-4 animate-spin text-accent" />
        <span>{{ t('tools.designer.previewLoadingText') }}</span>
      </div>

      <template v-else-if="plan">
        <!-- SQLite RequiresTableRebuild Banner -->
        <div
          v-if="plan.requiresTableRebuild"
          data-testid="designer-rebuild-banner"
          class="rounded-lg border border-warning bg-warning-soft text-warning p-4 space-y-2.5"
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
          class="rounded-lg border border-danger bg-danger-soft text-danger p-3.5 space-y-1.5"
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
          class="rounded-lg border border-warning/70 bg-warning-soft/50 text-warning p-3.5 space-y-1.5"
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
          class="rounded-lg border border-border bg-surface p-8 text-center text-ink-muted space-y-1.5"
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
            class="rounded-lg border border-border bg-surface p-3 space-y-2"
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

    <template #footer>
      <div class="flex flex-wrap items-center justify-between gap-2 w-full">
        <div class="flex items-center gap-1.5">
          <button
            type="button"
            data-testid="designer-refresh-preview-btn"
            class="btn btn-sm"
            :disabled="previewLoading || editLocked"
            @click="emit('refresh')"
          >
            <RefreshCw class="w-3.5 h-3.5" :class="previewLoading ? 'animate-spin' : ''" />
            {{ t('tools.designer.refreshPreviewBtn') }}
          </button>

          <button
            type="button"
            data-testid="designer-copy-sql-btn"
            class="btn btn-sm"
            :disabled="!plan || (plan.steps ?? []).length === 0"
            @click="emit('copy')"
          >
            <Copy class="w-3.5 h-3.5" />
            {{ t('tools.designer.copySqlBtn') }}
          </button>
        </div>

        <div class="flex items-center gap-2 shrink-0">
          <button
            type="button"
            data-testid="designer-preview-close-btn"
            :data-modal-initial-focus="isProduction ? '' : undefined"
            class="btn btn-sm"
            :disabled="applying"
            @click="handleClose"
          >
            {{ isReadOnly ? t('tools.common.close') : t('tools.common.cancel') }}
          </button>

          <button
            type="button"
            data-testid="designer-apply-btn"
            class="btn btn-sm"
            :class="isProduction ? 'btn-danger' : 'btn-primary'"
            :disabled="applyDisabled"
            :title="applyDisabledReason || t('tools.designer.applyBtnTitle')"
            @click="emit('apply')"
          >
            <Loader2 v-if="applying" class="w-3.5 h-3.5 animate-spin" />
            <Send v-else class="w-3.5 h-3.5" />
            {{ t('tools.designer.applyBtn') }}
          </button>
        </div>
      </div>
    </template>
  </BaseModal>
</template>
