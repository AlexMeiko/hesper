<script setup lang="ts">
import { computed } from 'vue'
import {
  CheckCircle2,
  Copy,
  Loader2,
  RefreshCw,
  Send,
  Shield,
  ShieldAlert,
} from 'lucide-vue-next'
import type { AppError, TableDesignMode, TableDesignPlan } from '@/api/types'
import { AlertBanner, Badge } from '@/components/ui'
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
          <Badge
            v-if="plan"
            data-testid="designer-plan-steps-count"
            tone="default"
            mono
          >
            {{ t('tools.designer.stepsCountBadge', { count: (plan.steps ?? []).length }) }}
          </Badge>
          <Badge
            v-if="previewOutdated"
            data-testid="designer-preview-outdated-badge"
            tone="warning"
          >
            {{ t('tools.designer.previewOutdatedBadge') }}
          </Badge>
        </div>
      </div>
    </template>

    <div class="flex-1 min-h-0 overflow-y-auto p-5 space-y-4 bg-canvas text-xs">
      <!-- Read-Only Inspection Notice -->
      <AlertBanner
        v-if="isReadOnly"
        data-testid="designer-preview-readonly-banner"
        tone="warning"
        align="center"
      >
        <template #icon>
          <Shield class="w-4 h-4 shrink-0" />
        </template>
        <span>{{ t('tools.designer.previewReadOnlyBanner') }}</span>
      </AlertBanner>

      <!-- Production Environment Warning -->
      <AlertBanner
        v-if="isProduction && !isReadOnly"
        data-testid="designer-preview-prod-warning"
        tone="danger"
        :title="t('tools.designer.previewProdWarningTitle')"
      >
        <template #icon>
          <ShieldAlert class="w-4 h-4 shrink-0 mt-0.5" />
        </template>
        <p class="m-0 leading-relaxed opacity-95">
          {{ t('tools.designer.previewProdWarningBody') }}
        </p>
      </AlertBanner>

      <!-- Plan Invalidated / Schema Changed / Outdated Banner -->
      <AlertBanner
        v-if="staleBannerMessage"
        data-testid="designer-preview-stale-banner"
        tone="warning"
      >
        <span class="leading-relaxed font-medium">{{ staleBannerMessage }}</span>
        <template v-if="needsLiveReload" #action>
          <button
            type="button"
            data-testid="designer-preview-reload-live-btn"
            class="btn btn-sm shrink-0"
            :disabled="editLocked"
            @click="emit('reload')"
          >
            <RefreshCw class="w-3.5 h-3.5" />
            {{ t('tools.designer.reloadLiveBtn') }}
          </button>
        </template>
      </AlertBanner>

      <!-- Preview or Apply RPC Error -->
      <AlertBanner
        v-if="previewError || applyError"
        data-testid="designer-preview-error"
        tone="danger"
        :title="applyError ? t('tools.designer.applyFailed') : t('tools.designer.previewFailed')"
      >
        <p class="m-0 leading-relaxed">{{ errorMessage }}</p>
        <p v-if="(applyError || previewError)?.detail" class="m-0 font-mono-tabular text-[11px] opacity-90 break-all">
          {{ (applyError || previewError)?.detail }}
        </p>
      </AlertBanner>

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
        <AlertBanner
          v-if="plan.requiresTableRebuild"
          data-testid="designer-rebuild-banner"
          tone="warning"
          class="p-4"
        >
          <div class="font-semibold text-[13px]">
            {{ t('tools.designer.sqliteRebuildTitle') }}
          </div>
          <p class="m-0 leading-relaxed">
            {{ t('tools.designer.sqliteRebuildDesc') }}
          </p>

          <template #extra>
            <div
              v-if="(plan.affectedViews ?? []).length > 0"
              data-testid="designer-rebuild-affected-views"
              class="rounded border border-warning/40 bg-canvas/80 text-ink px-3 py-2 space-y-1"
            >
              <div class="text-[11px] font-semibold text-ink-secondary">{{ t('tools.designer.affectedViewsLabel') }}</div>
              <div class="flex flex-wrap gap-1.5">
                <Badge
                  v-for="vName in plan.affectedViews"
                  :key="vName"
                  tone="accent"
                  shape="rounded"
                  mono
                >
                  {{ vName }}
                </Badge>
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
                <Badge
                  v-for="tName in plan.affectedTriggers"
                  :key="tName"
                  tone="warning"
                  shape="rounded"
                  mono
                >
                  {{ tName }}
                </Badge>
              </div>
            </div>
          </template>
        </AlertBanner>

        <!-- Unsupported Reasons Blockers -->
        <AlertBanner
          v-if="(plan.unsupportedReasons ?? []).length > 0"
          data-testid="designer-plan-blockers"
          tone="danger"
          :title="t('tools.designer.planBlockersTitle')"
        >
          <ul class="m-0 pl-5 space-y-1">
            <li v-for="(reason, rIdx) in plan.unsupportedReasons" :key="rIdx">{{ reason }}</li>
          </ul>
        </AlertBanner>

        <!-- Plan Warnings -->
        <AlertBanner
          v-if="(plan.warnings ?? []).length > 0"
          data-testid="designer-plan-warnings"
          tone="warning"
          :title="t('tools.designer.planWarningsTitle')"
          class="border-warning/70 bg-warning-soft/50"
        >
          <ul class="m-0 pl-5 space-y-1">
            <li v-for="(warn, wIdx) in plan.warnings" :key="wIdx">{{ warn }}</li>
          </ul>
        </AlertBanner>

        <!-- No-Op State -->
        <div
          v-if="(plan.steps ?? []).length === 0 && (plan.unsupportedReasons ?? []).length === 0"
          data-testid="designer-plan-empty"
          class="panel p-8 text-center text-ink-muted space-y-1.5"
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
            class="panel p-3 space-y-2"
          >
            <div class="flex flex-wrap items-center justify-between gap-2">
              <span class="font-semibold text-ink">
                {{ t('tools.designer.stepHeading', { num: step.index + 1, title: step.title }) }}
              </span>
            </div>
            <pre
              class="code-block whitespace-pre-wrap break-all select-text"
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
