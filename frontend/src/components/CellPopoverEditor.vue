<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { Braces, Maximize2 } from 'lucide-vue-next'
import { CellInputMode } from '@/api/types'
import { useI18n } from '@/i18n'
import { useGridEditStore } from '@/stores/gridEdit'
import { useUiStore } from '@/stores/ui'
import { formatJsonLossless } from '@/utils/jsonFormat'

const props = defineProps<{
  tabId: string
  getAnchorEl: (rowKey: string, colIdx: number) => HTMLElement | null
  scrollContainer?: HTMLElement | null
}>()

const emit = defineEmits<{
  (e: 'applied', moveDir?: 'next' | 'prev'): void
}>()

const gridEdit = useGridEditStore()
const uiStore = useUiStore()
const { t } = useI18n()

const editor = computed(() => {
  const ed = gridEdit.activeEditor
  if (!ed || ed.tabId !== props.tabId || ed.surface !== 'popover') return null
  return ed
})

const popRef = ref<HTMLElement | null>(null)
const inputRef = ref<HTMLInputElement | HTMLTextAreaElement | null>(null)
const jsonError = ref('')

const posLeft = ref(12)
const posTop = ref(12)
const arrowLeft = ref(20)
const placement = ref<'below' | 'above'>('below')

let resizeObserver: ResizeObserver | null = null

const currentText = computed({
  get: () => (editor.value?.draftValue.mode === CellInputMode.CellInputLiteral ? editor.value.draftValue.text ?? '' : ''),
  set: (val: string) => {
    jsonError.value = ''
    gridEdit.updateActiveEditorValue({ mode: CellInputMode.CellInputLiteral, text: val })
  },
})

function updatePosition() {
  const ed = editor.value
  if (!ed) return
  const anchorEl = props.getAnchorEl(ed.rowKey, ed.colIdx)
  if (!anchorEl) {
    gridEdit.closeCellEditor(props.tabId)
    return
  }

  const rect = anchorEl.getBoundingClientRect()
  const container = props.scrollContainer
  if (container) {
    const cRect = container.getBoundingClientRect()
    if (cRect.width > 0 && cRect.height > 0 && (rect.width > 0 || rect.height > 0)) {
      if (
        rect.bottom < cRect.top + 2 ||
        rect.top > cRect.bottom - 2 ||
        rect.right < cRect.left + 2 ||
        rect.left > cRect.right - 2
      ) {
        gridEdit.closeCellEditor(props.tabId)
        return
      }
    }
  }

  const popEl = popRef.value
  const popW = popEl?.offsetWidth || (ed.isMultiline ? 400 : 348)
  const popH = popEl?.offsetHeight || (ed.isMultiline ? 236 : 152)
  const gap = 8
  const margin = 8
  const vw = window.innerWidth || 1280
  const vh = window.innerHeight || 720

  const cellCenterX = rect.left + rect.width / 2
  let left = rect.left
  if (left + popW > vw - margin) {
    left = vw - popW - margin
  }
  if (left < margin) left = margin

  const spaceBelow = vh - rect.bottom - margin
  const spaceAbove = rect.top - margin
  const placeAbove = spaceBelow < popH + gap && spaceAbove >= spaceBelow

  let top: number
  if (placeAbove) {
    top = Math.max(margin, rect.top - popH - gap)
  } else {
    top = Math.min(Math.max(margin, vh - popH - margin), rect.bottom + gap)
  }

  posLeft.value = Math.round(left)
  posTop.value = Math.round(top)
  placement.value = placeAbove ? 'above' : 'below'

  const arrowSize = 12
  arrowLeft.value = Math.round(Math.min(popW - arrowSize - 12, Math.max(12, cellCenterX - left - arrowSize / 2)))
}

function onOutsideMousedown(ev: MouseEvent) {
  if (!editor.value || !popRef.value) return
  if (
    uiStore.confirmDialog ||
    uiStore.sshSecretPrompt ||
    uiStore.changePlanTabId ||
    uiStore.inspectedCell ||
    uiStore.commandPaletteOpen ||
    uiStore.settingsModalOpen ||
    uiStore.connectionModalOpen ||
    uiStore.ddlTarget
  ) {
    return
  }
  if (ev.target instanceof Node && popRef.value.contains(ev.target)) return
  const targetEl = ev.target instanceof Element ? ev.target : ev.target instanceof Node ? ev.target.parentElement : null
  if (targetEl?.closest('[data-preserve-cell-editor="true"]')) return
  gridEdit.closeCellEditor(props.tabId)
}

function attachListeners() {
  document.addEventListener('mousedown', onOutsideMousedown, true)
  window.addEventListener('resize', updatePosition)
  window.addEventListener('scroll', updatePosition, true)
  if (typeof ResizeObserver !== 'undefined' && popRef.value) {
    resizeObserver = new ResizeObserver(() => updatePosition())
    resizeObserver.observe(popRef.value)
  }
}

function detachListeners() {
  document.removeEventListener('mousedown', onOutsideMousedown, true)
  window.removeEventListener('resize', updatePosition)
  window.removeEventListener('scroll', updatePosition, true)
  if (resizeObserver) {
    resizeObserver.disconnect()
    resizeObserver = null
  }
}

watch(
  () => (editor.value ? `${editor.value.tabId}:${editor.value.rowKey}:${editor.value.colIdx}` : ''),
  async (key) => {
    jsonError.value = ''
    detachListeners()
    if (!key) return

    await nextTick()
    if (!editor.value) return

    updatePosition()
    attachListeners()

    const focusTarget = inputRef.value
    if (focusTarget) {
      focusTarget.focus()
      if (
        !editor.value.isMultiline &&
        editor.value.draftValue.mode === CellInputMode.CellInputLiteral &&
        focusTarget instanceof HTMLInputElement
      ) {
        focusTarget.select()
      }
    }
    if (typeof requestAnimationFrame === 'function') {
      requestAnimationFrame(() => updatePosition())
    }
  },
  { immediate: true },
)

onMounted(() => {
  if (editor.value) updatePosition()
})

onBeforeUnmount(() => {
  detachListeners()
})

function setModeLiteral() {
  jsonError.value = ''
  const prevText = editor.value?.draftValue.mode === CellInputMode.CellInputLiteral ? editor.value.draftValue.text ?? '' : ''
  gridEdit.updateActiveEditorValue({ mode: CellInputMode.CellInputLiteral, text: prevText })
  void nextTick(() => inputRef.value?.focus())
}

function setModeNull() {
  if (!editor.value?.allowNull) return
  jsonError.value = ''
  gridEdit.updateActiveEditorValue({ mode: CellInputMode.CellInputNull })
}

function setModeDefault() {
  if (!editor.value?.allowDefault) return
  jsonError.value = ''
  gridEdit.updateActiveEditorValue({ mode: CellInputMode.CellInputDefault })
}

function applyCurrent(moveDir?: 'next' | 'prev') {
  if (!editor.value) return
  gridEdit.commitActiveEditor(props.tabId)
  emit('applied', moveDir)
}

function expandToModal() {
  if (!editor.value) return
  gridEdit.setActiveEditorSurface('modal')
}

function formatJson() {
  if (!editor.value) return
  jsonError.value = ''
  const res = formatJsonLossless(currentText.value, 2)
  if (!res.ok) {
    jsonError.value = res.error
    return
  }
  gridEdit.updateActiveEditorValue({ mode: CellInputMode.CellInputLiteral, text: res.text })
}

function onInputKeydown(ev: KeyboardEvent) {
  if (ev.isComposing || ev.keyCode === 229) return
  const ed = editor.value
  if (!ed) return
  if (ev.key === 'Escape') {
    // If a higher-priority z-50 modal is on top, let global Esc close ONLY that layer
    if (
      uiStore.confirmDialog ||
      uiStore.sshSecretPrompt ||
      uiStore.changePlanTabId ||
      uiStore.commandPaletteOpen ||
      uiStore.settingsModalOpen ||
      uiStore.connectionModalOpen ||
      uiStore.ddlTarget
    ) {
      return
    }
    ev.preventDefault()
    ev.stopPropagation()
    gridEdit.closeCellEditor(props.tabId)
    return
  }
  if (!ed.isMultiline) {
    if (ev.key === 'Enter') {
      ev.preventDefault()
      ev.stopPropagation()
      applyCurrent()
    } else if (ev.key === 'Tab') {
      ev.preventDefault()
      ev.stopPropagation()
      applyCurrent(ev.shiftKey ? 'prev' : 'next')
    }
  } else if (ev.key === 'Enter' && (ev.ctrlKey || ev.metaKey)) {
    ev.preventDefault()
    ev.stopPropagation()
    applyCurrent()
  }
}
</script>

<template>
  <Teleport to="body">
    <div
      v-if="editor"
      ref="popRef"
      data-testid="cell-popover-editor"
      :data-placement="placement"
      class="fixed z-[45] rounded-lg border-2 border-accent bg-elevated shadow-2xl p-3 text-xs text-ink"
      :style="{
        left: `${posLeft}px`,
        top: `${posTop}px`,
        width: editor.isMultiline ? '400px' : '348px',
        maxWidth: '92vw',
      }"
    >
      <!-- Directional Pointer Caret -->
      <div
        data-testid="cell-popover-arrow"
        class="w-3 h-3 bg-elevated rotate-45 absolute pointer-events-none"
        :style="
          placement === 'above'
            ? {
                left: `${arrowLeft}px`,
                bottom: '-7px',
                borderRight: '2px solid var(--accent)',
                borderBottom: '2px solid var(--accent)',
              }
            : {
                left: `${arrowLeft}px`,
                top: '-7px',
                borderTop: '2px solid var(--accent)',
                borderLeft: '2px solid var(--accent)',
              }
        "
      />

      <div class="space-y-2.5">
        <!-- Header -->
        <div class="flex items-center justify-between gap-2">
          <div class="font-medium text-ink truncate" :title="editor.title">{{ editor.title }}</div>
          <div class="flex items-center gap-1.5 shrink-0">
            <span class="font-mono-tabular text-[11px] text-ink-muted">{{ editor.typeLabel }}</span>
            <button
              type="button"
              data-testid="popover-expand-modal-btn"
              class="btn btn-ghost btn-icon-xs"
              :title="t('wb.cellPopover.expandModalTitle')"
              @click="expandToModal"
            >
              <Maximize2 class="w-3 h-3" />
            </button>
          </div>
        </div>

        <!-- Explicit Input Mode Bar (distinguishes "" literal vs NULL vs DEFAULT cleanly) -->
        <div class="flex flex-wrap items-center gap-1.5">
          <button
            type="button"
            data-testid="popover-mode-literal-btn"
            class="btn btn-xs"
            :class="editor.draftValue.mode === CellInputMode.CellInputLiteral ? 'btn-active' : ''"
            @click="setModeLiteral"
          >
            {{ t('wb.common.text') }}
          </button>
          <button
            v-if="editor.allowNull"
            type="button"
            data-testid="popover-set-null-btn"
            class="btn btn-xs"
            :class="editor.draftValue.mode === CellInputMode.CellInputNull ? 'btn-active' : ''"
            :title="t('wb.cellPopover.setNullTitle')"
            @click="setModeNull"
          >
            NULL
          </button>
          <button
            v-if="editor.allowDefault"
            type="button"
            data-testid="popover-set-default-btn"
            class="btn btn-xs"
            :class="editor.draftValue.mode === CellInputMode.CellInputDefault ? 'btn-active' : ''"
            :title="t('wb.cellPopover.setDefaultTitle')"
            @click="setModeDefault"
          >
            DEFAULT
          </button>
          <button
            v-if="editor.isJson && editor.draftValue.mode === CellInputMode.CellInputLiteral"
            type="button"
            data-testid="popover-format-json-btn"
            class="btn btn-xs ml-auto"
            :title="t('wb.valueInspector.formatJsonTitle')"
            @click="formatJson"
          >
            <Braces class="w-3 h-3" />
            {{ t('wb.common.format') }}
          </button>
        </div>

        <!-- Editor Input (always initialized verbatim from raw text) -->
        <div>
          <textarea
            v-if="editor.isMultiline"
            ref="inputRef"
            v-model="currentText"
            data-testid="popover-textarea"
            rows="5"
            class="input-field w-full min-h-[112px] py-2 font-mono-tabular text-xs resize-y leading-relaxed"
            :placeholder="
              editor.draftValue.mode === CellInputMode.CellInputNull
                ? t('wb.cellPopover.multilinePlaceholderNull')
                : editor.draftValue.mode === CellInputMode.CellInputDefault
                  ? t('wb.cellPopover.multilinePlaceholderDefault')
                  : t('wb.cellPopover.multilinePlaceholderText')
            "
            @keydown="onInputKeydown"
          />
          <input
            v-else
            ref="inputRef"
            v-model="currentText"
            data-testid="popover-input"
            type="text"
            class="input-field input-field-sm w-full font-mono-tabular text-xs"
            :placeholder="
              editor.draftValue.mode === CellInputMode.CellInputNull
                ? t('wb.cellPopover.singlePlaceholderNull')
                : editor.draftValue.mode === CellInputMode.CellInputDefault
                  ? t('wb.cellPopover.singlePlaceholderDefault')
                  : t('wb.cellPopover.singlePlaceholderText')
            "
            @keydown="onInputKeydown"
          />
          <div v-if="jsonError" class="mt-1 text-[11px] text-danger">
            {{ jsonError }}
          </div>
        </div>

        <!-- Footer -->
        <div class="flex items-center justify-between gap-2 pt-1.5 border-t border-border">
          <span class="text-[11px] text-ink-muted font-mono-tabular">
            <template v-if="editor.draftValue.mode === CellInputMode.CellInputNull">{{ t('wb.cellPopover.willSetNull') }}</template>
            <template v-else-if="editor.draftValue.mode === CellInputMode.CellInputDefault">{{ t('wb.cellPopover.willUseDefault') }}</template>
            <template v-else>{{ (editor.draftValue.text ?? '').length === 0 ? t('wb.cellPopover.emptyString') : t('wb.valueInspector.charCount', { count: (editor.draftValue.text ?? '').length }) }}</template>
          </span>

          <div class="flex items-center gap-1.5">
            <button
              type="button"
              data-testid="popover-cancel-btn"
              class="btn btn-xs"
              @click="gridEdit.closeCellEditor(tabId)"
            >
              {{ t('wb.common.cancel') }}
            </button>
            <button
              type="button"
              data-testid="popover-apply-btn"
              class="btn btn-primary btn-xs"
              @click="applyCurrent()"
            >
              {{ t('wb.common.apply') }}
            </button>
          </div>
        </div>
      </div>
    </div>
  </Teleport>
</template>
