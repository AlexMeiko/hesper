<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { AlertOctagon, AlertTriangle, Info } from 'lucide-vue-next'
import { useI18n } from '@/i18n'
import { useUiStore } from '@/stores/ui'
import { AlertBanner } from '@/components/ui'
import BaseModal from './BaseModal.vue'

const uiStore = useUiStore()
const { t } = useI18n()
const dlg = computed(() => uiStore.confirmDialog)

const BATCH_COLLAPSE_THRESHOLD = 6
const STMT_COLLAPSE_CHARS = 240
const STMT_COLLAPSE_LINES = 4

const batchExpanded = ref(false)
const expandedStmtIndices = ref<Set<number>>(new Set())

watch(dlg, () => {
  batchExpanded.value = false
  expandedStmtIndices.value = new Set()
})

const batchList = computed(() => dlg.value?.batchStatements ?? [])
const hasBatchStatements = computed(() => batchList.value.length > 0)
const batchHighRiskCount = computed(() => batchList.value.filter((s) => s.highRisk).length)
const visibleBatchStatements = computed(() => {
  if (batchExpanded.value || batchList.value.length <= BATCH_COLLAPSE_THRESHOLD) {
    return batchList.value
  }
  return batchList.value.slice(0, BATCH_COLLAPSE_THRESHOLD)
})
const hiddenBatchStatements = computed(() => {
  if (batchExpanded.value || batchList.value.length <= BATCH_COLLAPSE_THRESHOLD) {
    return []
  }
  return batchList.value.slice(BATCH_COLLAPSE_THRESHOLD)
})
const hiddenHighRiskCount = computed(() => hiddenBatchStatements.value.filter((s) => s.highRisk).length)

function isLongStatement(sql: string): boolean {
  if (sql.length > STMT_COLLAPSE_CHARS) return true
  let newlines = 0
  for (let i = 0; i < sql.length; i++) {
    if (sql[i] === '\n') {
      newlines++
      if (newlines >= STMT_COLLAPSE_LINES) return true
    }
  }
  return false
}

function isStmtExpanded(index: number): boolean {
  return expandedStmtIndices.value.has(index)
}

function toggleStmtExpanded(index: number) {
  const next = new Set(expandedStmtIndices.value)
  if (next.has(index)) {
    next.delete(index)
  } else {
    next.add(index)
  }
  expandedStmtIndices.value = next
}

function formatStatementSql(sql: string, index: number): string {
  if (!isLongStatement(sql) || isStmtExpanded(index)) {
    return sql
  }
  const lines = sql.split('\n')
  const clippedLines = lines.slice(0, STMT_COLLAPSE_LINES).join('\n')
  if (clippedLines.length > STMT_COLLAPSE_CHARS) {
    return `${clippedLines.slice(0, STMT_COLLAPSE_CHARS)}...`
  }
  return `${clippedLines}...`
}
</script>

<template>
  <BaseModal
    :open="Boolean(dlg)"
    :max-width-class="hasBatchStatements ? 'max-w-2xl' : 'max-w-lg'"
    max-height-class="max-h-[82vh]"
    z-index-class="z-60"
    test-id="confirm-dialog"
    @close="uiStore.resolveConfirm(false)"
  >
    <template #header>
      <div class="flex items-center gap-2">
        <AlertOctagon v-if="dlg?.tone === 'danger'" class="w-4 h-4 shrink-0 text-danger" />
        <AlertTriangle v-else-if="dlg?.tone === 'warning'" class="w-4 h-4 shrink-0 text-warning" />
        <Info v-else class="w-4 h-4 shrink-0 text-accent" />
        <span class="font-semibold text-sm text-ink truncate">{{ dlg?.title }}</span>
      </div>
    </template>

    <div v-if="dlg" class="p-5 space-y-3.5 overflow-y-auto text-xs">
      <p class="m-0 leading-relaxed text-ink">{{ dlg.message }}</p>

      <AlertBanner
        v-if="dlg.contextInfo?.contextChanged"
        data-testid="confirm-context-changed-notice"
        tone="warning"
        compact
        hide-icon
        class="font-medium"
      >
        {{
          dlg.contextInfo.contextChangedNotice || t('core.confirm.contextChangedDefault')
        }}
      </AlertBanner>

      <div
        v-if="dlg.contextInfo"
        data-testid="confirm-context-summary"
        class="rounded-lg border border-border bg-subtle/60 px-3 py-2.5 space-y-1.5 text-xs"
      >
        <div
          v-if="dlg.contextInfo.isBatch"
          data-testid="confirm-batch-context-note"
          class="text-[11px] leading-relaxed text-warning font-medium"
        >
          {{ t('core.confirm.batchContextNote', { count: dlg.contextInfo.batchTotalCount ?? batchList.length }) }}
        </div>
        <div class="flex items-baseline gap-2">
          <span data-testid="confirm-context-db-label" class="text-ink-muted shrink-0">{{
            dlg.contextInfo.isBatch ? t('core.confirm.dbLabelBatch') : t('core.confirm.dbLabelSingle')
          }}</span>
          <code data-testid="confirm-context-db" class="font-mono-tabular text-ink whitespace-break-spaces break-all">{{ dlg.contextInfo.database || t('core.common.unspecifiedParen') }}</code>
        </div>
        <div v-if="dlg.contextInfo.previousDatabase" class="flex items-baseline gap-2">
          <span class="text-ink-muted shrink-0">{{ t('core.confirm.prevDbLabel') }}</span>
          <code data-testid="confirm-context-prev-db" class="font-mono-tabular text-ink-muted whitespace-break-spaces break-all">{{ dlg.contextInfo.previousDatabase }}</code>
        </div>
        <div v-if="dlg.contextInfo.showSchema" class="flex items-baseline gap-2">
          <span data-testid="confirm-context-schema-label" class="text-ink-muted shrink-0">{{
            dlg.contextInfo.isBatch ? t('core.confirm.schemaLabelBatch') : t('core.confirm.schemaLabelSingle')
          }}</span>
          <code data-testid="confirm-context-schema" class="font-mono-tabular text-ink whitespace-break-spaces break-all">{{ dlg.contextInfo.schemaKnown ? dlg.contextInfo.schema || t('core.common.emptyParen') : t('core.common.unknown') }}</code>
        </div>
        <div v-if="dlg.contextInfo.effectiveSearchPath !== undefined" class="space-y-1">
          <div data-testid="confirm-context-search-path-label" class="text-ink-muted">
            {{ dlg.contextInfo.isBatch ? t('core.confirm.searchPathLabelBatch') : t('core.confirm.searchPathLabelSingle') }}
          </div>
          <div
            v-if="dlg.contextInfo.effectiveSearchPath.length > 0"
            data-testid="confirm-context-search-path"
            class="flex flex-wrap items-center gap-1"
          >
            <template v-for="(item, idx) in dlg.contextInfo.effectiveSearchPath" :key="`${idx}-${item}`">
              <span v-if="idx > 0" class="text-ink-muted select-none" aria-hidden="true">→</span>
              <code data-testid="confirm-context-search-path-item" class="px-1.5 py-0.5 rounded border border-border bg-canvas font-mono-tabular text-ink whitespace-break-spaces break-all">{{ item }}</code>
            </template>
          </div>
          <code v-else data-testid="confirm-context-search-path" class="font-mono-tabular text-ink-muted">{{ t('core.common.emptyParen') }}</code>
        </div>
        <div
          v-if="dlg.contextInfo.previousSearchPath && dlg.contextInfo.previousSearchPath.length > 0"
          class="space-y-1 pt-1 border-t border-border/60"
        >
          <div class="text-ink-muted">{{ t('core.confirm.prevSearchPathLabel') }}</div>
          <div data-testid="confirm-context-prev-search-path" class="flex flex-wrap items-center gap-1">
            <template v-for="(item, idx) in dlg.contextInfo.previousSearchPath" :key="`${idx}-${item}`">
              <span v-if="idx > 0" class="text-ink-muted select-none" aria-hidden="true">→</span>
              <code data-testid="confirm-context-prev-search-path-item" class="px-1.5 py-0.5 rounded border border-border/60 bg-canvas/60 font-mono-tabular text-ink-muted whitespace-break-spaces break-all">{{ item }}</code>
            </template>
          </div>
        </div>
      </div>

      <ul
        v-if="dlg.bullets && dlg.bullets.length > 0"
        class="m-0 pl-4 space-y-1 rounded-lg border px-3 py-2"
        :class="
          dlg.tone === 'danger'
            ? 'bg-danger-soft border-danger text-danger'
            : 'bg-warning-soft border-warning text-warning'
        "
      >
        <li v-for="(item, idx) in dlg.bullets" :key="idx" class="font-medium">{{ item }}</li>
      </ul>

      <div
        v-if="hasBatchStatements"
        data-testid="confirm-batch-preview"
        class="space-y-2 rounded-lg border border-border bg-canvas p-2.5"
      >
        <div class="flex items-center justify-between gap-2 text-[11px] text-ink-muted">
          <span data-testid="confirm-batch-preview-header" class="font-medium text-ink">
            {{ t('core.confirm.batchPreviewHeader', { total: batchList.length, highRisk: batchHighRiskCount }) }}
          </span>
          <button
            v-if="batchList.length > BATCH_COLLAPSE_THRESHOLD"
            type="button"
            data-testid="confirm-batch-toggle-all"
            class="px-2 py-0.5 rounded border border-border bg-surface text-ink hover:bg-subtle cursor-pointer text-[11px]"
            @click="batchExpanded = !batchExpanded"
          >
            {{
              batchExpanded
                ? t('core.confirm.collapseBatch')
                : hiddenHighRiskCount > 0
                  ? t('core.confirm.expandAllBatchHighRisk', {
                      total: batchList.length,
                      hidden: hiddenBatchStatements.length,
                      highRisk: hiddenHighRiskCount,
                    })
                  : t('core.confirm.expandAllBatch', {
                      total: batchList.length,
                      hidden: hiddenBatchStatements.length,
                    })
            }}
          </button>
        </div>

        <ol class="m-0 p-0 list-none space-y-1.5 max-h-64 overflow-y-auto">
          <li
            v-for="stmt in visibleBatchStatements"
            :key="stmt.index"
            :data-testid="`confirm-batch-stmt-${stmt.index}`"
            :data-high-risk="stmt.highRisk ? 'true' : 'false'"
            class="rounded-md border px-2.5 py-2 space-y-1"
            :class="
              stmt.highRisk
                ? 'border-danger bg-danger-soft/60'
                : 'border-border bg-surface/70'
            "
          >
            <div class="flex flex-wrap items-center justify-between gap-1.5 text-[11px]">
              <div class="flex flex-wrap items-center gap-1.5">
                <span class="font-mono-tabular font-semibold text-ink-muted">#{{ stmt.index + 1 }}</span>
                <span
                  v-if="stmt.highRisk"
                  data-testid="confirm-batch-stmt-risk-badge"
                  class="px-1.5 py-0.5 rounded bg-danger text-white font-semibold text-[10px]"
                >{{ t('core.confirm.highRiskBadge') }}</span>
                <span
                  v-for="(label, lidx) in stmt.riskLabels ?? []"
                  :key="lidx"
                  class="text-danger font-medium"
                >{{ label }}</span>
              </div>
              <button
                v-if="isLongStatement(stmt.sql)"
                type="button"
                :data-testid="`confirm-batch-stmt-toggle-${stmt.index}`"
                class="px-1.5 py-0.5 rounded border border-border bg-canvas text-ink-muted hover:text-ink cursor-pointer text-[10px]"
                @click="toggleStmtExpanded(stmt.index)"
              >
                {{ isStmtExpanded(stmt.index) ? t('core.common.collapse') : t('core.confirm.expandFullStmt') }}
              </button>
            </div>
            <pre
              :data-testid="`confirm-batch-stmt-sql-${stmt.index}`"
              class="m-0 font-mono-tabular text-[12px] text-ink whitespace-break-spaces break-all select-text"
            >{{ formatStatementSql(stmt.sql, stmt.index) }}</pre>
          </li>
        </ol>
      </div>

      <pre
        v-else-if="dlg.codePreview"
        data-testid="confirm-single-code-preview"
        class="m-0 p-3 rounded-lg border border-border bg-canvas text-ink font-mono-tabular text-[12px] whitespace-break-spaces break-all max-h-48 overflow-auto select-text"
      >{{ dlg.codePreview }}</pre>
    </div>

    <template #footer>
      <div class="ml-auto flex items-center gap-2">
        <button
          type="button"
          data-testid="confirm-dialog-cancel-btn"
          data-modal-initial-focus
          class="btn"
          @click="uiStore.resolveConfirm(false)"
        >
          {{ dlg?.cancelLabel }}
        </button>
        <button
          type="button"
          data-testid="confirm-dialog-confirm-btn"
          class="btn"
          :class="dlg?.tone === 'danger' ? 'btn-danger' : 'btn-primary'"
          @click="uiStore.resolveConfirm(true)"
        >
          {{ dlg?.confirmLabel }}
        </button>
      </div>
    </template>
  </BaseModal>
</template>
