<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import {
  AlertTriangle,
  Check,
  ChevronDown,
  ChevronRight,
  ChevronsDownUp,
  ChevronsUpDown,
  Code2,
  Copy,
  KeyRound,
  ListTree,
  Shield,
} from 'lucide-vue-next'
import type { ExplainNode, ExplainResult } from '@/api/types'
import { useI18n } from '@/i18n'
import { useUiStore } from '@/stores/ui'
import { copyToClipboard } from '@/utils/clipboard'
import { engineLabel, formatDuration } from '@/utils/format'

const props = defineProps<{
  result: ExplainResult
}>()

const { t } = useI18n()
const uiStore = useUiStore()

const viewMode = ref<'tree' | 'raw'>('tree')
const collapsedKeys = ref<Set<string>>(new Set())
const copiedRaw = ref(false)

interface FlatPlanRow {
  key: string
  node: ExplainNode
  depth: number
  hasChildren: boolean
  childCount: number
  expanded: boolean
}

// Reset collapse state whenever a new ExplainResult arrives
watch(
  () => props.result,
  () => {
    collapsedKeys.value = new Set()
    copiedRaw.value = false
  },
)

function buildNodeKey(node: ExplainNode, path: string): string {
  return node.id ? `${path}/${node.id}` : path
}

const allParentKeys = computed<string[]>(() => {
  const parents: string[] = []
  if (!props.result?.root) return parents
  const activePath = new Set<ExplainNode>()
  const stack: Array<
    | { phase: 'enter'; node: ExplainNode; path: string }
    | { phase: 'exit'; node: ExplainNode }
  > = [{ phase: 'enter', node: props.result.root, path: 'root' }]
  while (stack.length > 0) {
    const frame = stack.pop()!
    if (frame.phase === 'exit') {
      activePath.delete(frame.node)
      continue
    }
    if (activePath.has(frame.node)) continue
    activePath.add(frame.node)
    stack.push({ phase: 'exit', node: frame.node })
    const key = buildNodeKey(frame.node, frame.path)
    const children = frame.node.children ?? []
    if (children.length > 0) {
      parents.push(key)
      for (let idx = children.length - 1; idx >= 0; idx--) {
        stack.push({ phase: 'enter', node: children[idx], path: `${frame.path}.${idx}` })
      }
    }
  }
  return parents
})

const totalNodeCount = computed<number>(() => {
  if (!props.result?.root) return 0
  let count = 0
  const activePath = new Set<ExplainNode>()
  const stack: Array<
    | { phase: 'enter'; node: ExplainNode }
    | { phase: 'exit'; node: ExplainNode }
  > = [{ phase: 'enter', node: props.result.root }]
  while (stack.length > 0) {
    const frame = stack.pop()!
    if (frame.phase === 'exit') {
      activePath.delete(frame.node)
      continue
    }
    if (activePath.has(frame.node)) continue
    activePath.add(frame.node)
    stack.push({ phase: 'exit', node: frame.node })
    count++
    const children = frame.node.children ?? []
    for (let idx = children.length - 1; idx >= 0; idx--) {
      stack.push({ phase: 'enter', node: children[idx] })
    }
  }
  return count
})

const visibleRows = computed<FlatPlanRow[]>(() => {
  const rows: FlatPlanRow[] = []
  if (!props.result?.root) return rows
  const collapsed = collapsedKeys.value
  const activePath = new Set<ExplainNode>()
  const stack: Array<
    | { phase: 'enter'; node: ExplainNode; path: string; depth: number }
    | { phase: 'exit'; node: ExplainNode }
  > = [{ phase: 'enter', node: props.result.root, path: 'root', depth: 0 }]
  while (stack.length > 0) {
    const frame = stack.pop()!
    if (frame.phase === 'exit') {
      activePath.delete(frame.node)
      continue
    }
    if (activePath.has(frame.node)) continue
    activePath.add(frame.node)
    stack.push({ phase: 'exit', node: frame.node })
    const key = buildNodeKey(frame.node, frame.path)
    const children = frame.node.children ?? []
    const hasChildren = children.length > 0
    const expanded = !collapsed.has(key)
    rows.push({
      key,
      node: frame.node,
      depth: frame.depth,
      hasChildren,
      childCount: children.length,
      expanded,
    })
    if (hasChildren && expanded) {
      for (let idx = children.length - 1; idx >= 0; idx--) {
        stack.push({
          phase: 'enter',
          node: children[idx],
          path: `${frame.path}.${idx}`,
          depth: frame.depth + 1,
        })
      }
    }
  }
  return rows
})

const allCollapsed = computed(
  () => allParentKeys.value.length > 0 && allParentKeys.value.every((k) => collapsedKeys.value.has(k)),
)

// Preserve rawPlan verbatim so >2^53 integers or backend-formatted JSON are never altered by JSON.parse/stringify.
const rawPlanText = computed<string>(() => props.result.rawPlan ?? '')

function toggleNode(key: string) {
  const next = new Set(collapsedKeys.value)
  if (next.has(key)) {
    next.delete(key)
  } else {
    next.add(key)
  }
  collapsedKeys.value = next
}

function expandAll() {
  collapsedKeys.value = new Set()
}

function collapseAll() {
  collapsedKeys.value = new Set(allParentKeys.value)
}

function formatCost(node: ExplainNode): string {
  const hasStart = typeof node.startupCost === 'number' && Number.isFinite(node.startupCost)
  const hasTotal = typeof node.totalCost === 'number' && Number.isFinite(node.totalCost)
  if (hasStart && hasTotal) {
    return `${node.startupCost!.toFixed(2)}..${node.totalCost!.toFixed(2)}`
  }
  if (hasTotal) {
    return node.totalCost!.toFixed(2)
  }
  if (hasStart) {
    return node.startupCost!.toFixed(2)
  }
  return ''
}

function formatRows(rows?: number | null): string {
  if (typeof rows !== 'number' || !Number.isFinite(rows)) return ''
  return rows.toLocaleString()
}

async function copyRawPlan() {
  const text = rawPlanText.value
  if (!text) return
  if (await copyToClipboard(text)) {
    copiedRaw.value = true
    uiStore.notify('success', t('tools.explain.copiedRawPlan'))
    window.setTimeout(() => {
      copiedRaw.value = false
    }, 1800)
  } else {
    uiStore.notify('warning', t('tools.common.copyFailed'), t('tools.common.clipboardUnsupported'))
  }
}
</script>

<template>
  <div data-testid="explain-plan-tree" class="flex flex-col flex-1 min-h-0 overflow-hidden bg-canvas">
    <!-- Explain Plan Header & Controls -->
    <div class="px-3 py-2 border-b border-border bg-surface/80 flex flex-wrap items-center justify-between gap-2 shrink-0">
      <div class="flex flex-wrap items-center gap-2 min-w-0">
        <span class="px-2 py-0.5 rounded-full text-[11px] font-medium bg-accent-soft text-accent-text">
          {{ engineLabel(result.engine) }}
        </span>
        <span
          class="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] bg-subtle text-ink-secondary"
          :title="t('tools.explain.estimatedOnlyTitle')"
        >
          <Shield class="w-3 h-3 text-success" />
          {{ t('tools.explain.estimatedOnlyBadge') }}
        </span>
        <span class="text-xs font-mono-tabular text-ink-muted">
          {{ t('tools.explain.nodeCountDuration', { count: totalNodeCount, duration: formatDuration(result.durationMs) }) }}
        </span>
        <span v-if="result.summary" class="text-xs text-ink-secondary truncate max-w-[360px]" :title="result.summary">
          {{ result.summary }}
        </span>
      </div>

      <div class="flex flex-wrap items-center gap-1.5 shrink-0">
        <!-- View Mode Switch: Tree View / Raw Plan -->
        <div class="inline-flex items-center rounded-md border border-border bg-canvas p-0.5">
          <button
            type="button"
            data-testid="explain-view-tree"
            class="btn btn-xs border-0"
            :class="viewMode === 'tree' ? 'btn-active' : 'btn-ghost'"
            @click="viewMode = 'tree'"
          >
            <ListTree class="w-3 h-3" />
            {{ t('tools.explain.treeView') }}
          </button>
          <button
            type="button"
            data-testid="explain-view-raw"
            class="btn btn-xs border-0"
            :class="viewMode === 'raw' ? 'btn-active' : 'btn-ghost'"
            @click="viewMode = 'raw'"
          >
            <Code2 class="w-3 h-3" />
            {{ t('tools.explain.rawPlanView') }}
          </button>
        </div>

        <template v-if="viewMode === 'tree' && allParentKeys.length > 0">
          <button
            type="button"
            data-testid="explain-expand-all-btn"
            class="btn btn-xs"
            :disabled="collapsedKeys.size === 0"
            :title="t('tools.explain.expandAllTitle')"
            @click="expandAll"
          >
            <ChevronsUpDown class="w-3 h-3" />
            {{ t('tools.explain.expandAll') }}
          </button>
          <button
            type="button"
            data-testid="explain-collapse-all-btn"
            class="btn btn-xs"
            :disabled="allCollapsed"
            :title="t('tools.explain.collapseAllTitle')"
            @click="collapseAll"
          >
            <ChevronsDownUp class="w-3 h-3" />
            {{ t('tools.explain.collapseAll') }}
          </button>
        </template>

        <button
          type="button"
          data-testid="explain-copy-raw-btn"
          class="btn btn-xs"
          :disabled="!result.rawPlan"
          :title="t('tools.explain.copyRawTitle')"
          @click="copyRawPlan"
        >
          <Check v-if="copiedRaw" class="w-3 h-3 text-success" />
          <Copy v-else class="w-3 h-3" />
          {{ copiedRaw ? t('tools.common.copied') : t('tools.explain.copyRawPlan') }}
        </button>
      </div>
    </div>

    <!-- Top-level Aggregated Warning Pills -->
    <div
      v-if="result.warnings && result.warnings.length > 0"
      data-testid="explain-summary-warnings"
      class="px-3 py-1.5 border-b border-warning/30 bg-warning-soft/50 flex flex-wrap items-center gap-1.5 shrink-0"
    >
      <span class="inline-flex items-center gap-1 text-[11px] font-semibold text-warning mr-1">
        <AlertTriangle class="w-3.5 h-3.5" />
        {{ t('tools.explain.perfWarningsLabel') }}
      </span>
      <span
        v-for="(w, idx) in result.warnings"
        :key="idx"
        data-testid="explain-summary-warning-pill"
        class="inline-flex items-center px-2 py-0.5 rounded-full text-[11px] font-medium bg-warning-soft text-warning border border-warning/30"
      >
        {{ w }}
      </span>
    </div>

    <!-- Tree View -->
    <div v-if="viewMode === 'tree'" data-testid="explain-tree-view" class="flex-1 min-h-0 overflow-auto p-3 space-y-1.5">
      <div
        v-for="row in visibleRows"
        :key="row.key"
        :data-testid="`explain-node-${row.node.id || row.key}`"
        class="flex items-stretch"
        :style="{ paddingLeft: `${row.depth * 20}px` }"
      >
        <!-- Hierarchy connector indicator -->
        <div
          v-if="row.depth > 0"
          class="w-3.5 mr-1 flex items-center justify-center shrink-0 relative"
          aria-hidden="true"
        >
          <span class="w-3 h-px bg-border-strong block" />
        </div>

        <!-- Plan Node Card -->
        <div
          class="flex-1 min-w-0 rounded-lg border bg-surface px-3 py-2 space-y-1.5 transition-colors"
          :class="
            row.node.warnings && row.node.warnings.length > 0
              ? 'border-warning/60 border-l-[3px] border-l-warning'
              : 'border-border'
          "
        >
          <!-- Primary Node Line -->
          <div class="flex flex-wrap items-center gap-1.5">
            <button
              v-if="row.hasChildren"
              type="button"
              :data-testid="`explain-toggle-${row.node.id || row.key}`"
              :aria-expanded="row.expanded"
              class="w-5 h-5 -ml-1 rounded flex items-center justify-center border-0 bg-transparent text-ink-muted hover:bg-hover cursor-pointer shrink-0"
              :title="row.expanded ? t('tools.explain.collapseChildrenTitle') : t('tools.explain.expandChildrenTitle')"
              @click="toggleNode(row.key)"
            >
              <ChevronDown v-if="row.expanded" class="w-3.5 h-3.5" />
              <ChevronRight v-else class="w-3.5 h-3.5" />
            </button>
            <span v-else class="w-3.5 inline-block shrink-0" />

            <!-- Node Type -->
            <span class="text-xs font-semibold text-ink">
              {{ row.node.nodeType }}
            </span>

            <!-- Relation / Alias -->
            <span
              v-if="row.node.relation || row.node.alias"
              class="px-1.5 py-0.5 rounded bg-subtle text-ink text-[11px] font-mono-tabular"
            >
              {{ row.node.relation || row.node.alias }}<template v-if="row.node.relation && row.node.alias && row.node.alias !== row.node.relation"> AS {{ row.node.alias }}</template>
            </span>

            <!-- Access Type Badge -->
            <span
              v-if="row.node.accessType"
              data-testid="explain-access-type-badge"
              class="px-1.5 py-0.5 rounded text-[10px] font-mono-tabular font-medium"
              :class="
                row.node.accessType.toUpperCase() === 'ALL'
                  ? 'bg-warning-soft text-warning'
                  : 'bg-subtle text-ink-secondary'
              "
            >
              {{ row.node.accessType }}
            </span>

            <!-- Index Name Badge -->
            <span
              v-if="row.node.indexName"
              data-testid="explain-index-badge"
              class="inline-flex items-center gap-1 px-1.5 py-0.5 rounded text-[11px] font-mono-tabular font-medium bg-accent-soft text-accent-text"
              :title="t('tools.explain.indexUsedTitle')"
            >
              <KeyRound class="w-3 h-3 shrink-0" />
              {{ row.node.indexName }}
            </span>

            <!-- Collapsed Child Count Pill -->
            <span
              v-if="row.hasChildren && !row.expanded"
              class="px-1.5 py-0.5 rounded-full text-[10px] bg-subtle text-ink-muted font-mono-tabular"
            >
              {{ t('tools.explain.collapsedChildCount', { count: row.childCount }) }}
            </span>

            <!-- Cost / Rows / Width Metrics -->
            <div class="flex items-center gap-2 ml-auto text-[11px] font-mono-tabular text-ink-muted">
              <span v-if="formatCost(row.node)" data-testid="explain-node-cost">
                cost {{ formatCost(row.node) }}
              </span>
              <span v-if="formatRows(row.node.planRows)" data-testid="explain-node-rows">
                rows {{ formatRows(row.node.planRows) }}
              </span>
              <span v-if="typeof row.node.planWidth === 'number'">
                width {{ row.node.planWidth }}
              </span>
            </div>
          </div>

          <!-- Amber Warning Pills -->
          <div
            v-if="row.node.warnings && row.node.warnings.length > 0"
            class="flex flex-wrap items-center gap-1 pl-5"
          >
            <span
              v-for="(w, wIdx) in row.node.warnings"
              :key="wIdx"
              data-testid="explain-node-warning-pill"
              class="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] font-medium bg-warning-soft text-warning border border-warning/30"
            >
              <AlertTriangle class="w-3 h-3 shrink-0" />
              {{ w }}
            </span>
          </div>

          <!-- Filter / Join Condition / Extra Details -->
          <div
            v-if="row.node.filter || row.node.joinCondition || (row.node.extra && row.node.extra.length > 0)"
            class="pl-5 space-y-1 text-[11px]"
          >
            <div v-if="row.node.joinCondition" class="font-mono-tabular text-ink-secondary break-all">
              <span class="font-semibold text-ink-muted mr-1">Join:</span>{{ row.node.joinCondition }}
            </div>
            <div v-if="row.node.filter" class="font-mono-tabular text-ink-secondary break-all">
              <span class="font-semibold text-ink-muted mr-1">Filter:</span>{{ row.node.filter }}
            </div>
            <div v-if="row.node.extra && row.node.extra.length > 0" class="flex flex-wrap gap-1 pt-0.5">
              <span
                v-for="(ex, eIdx) in row.node.extra"
                :key="eIdx"
                class="px-1.5 py-0.5 rounded bg-canvas border border-border font-mono-tabular text-[10px] text-ink-muted"
              >
                {{ ex }}
              </span>
            </div>
          </div>
        </div>
      </div>
    </div>

    <!-- Raw Plan View -->
    <div v-else data-testid="explain-raw-view" class="flex-1 min-h-0 overflow-auto p-3">
      <pre
        data-testid="explain-raw-plan"
        class="m-0 p-3 rounded-lg border border-border bg-surface font-mono-tabular text-xs text-ink whitespace-pre-wrap break-all"
      >{{ rawPlanText || t('tools.explain.emptyRawPlan') }}</pre>
    </div>
  </div>
</template>
