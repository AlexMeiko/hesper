<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { AlertTriangle, Braces, Check, Copy, Maximize2, Minimize2, RotateCcw, X } from 'lucide-vue-next'
import { CellInputMode, ValueKind, type CellValue, type ColumnMeta } from '@/api/types'
import { useI18n } from '@/i18n'
import { useGridEditStore } from '@/stores/gridEdit'
import { useSettingsStore } from '@/stores/settings'
import { useUiStore } from '@/stores/ui'
import { copyToClipboard } from '@/utils/clipboard'
import { formatBytes, isEmptyStringCell } from '@/utils/format'
import { formatJsonLossless, minifyJsonLossless, tryFormatJsonLossless } from '@/utils/jsonFormat'

export interface DrawerSelectedCell {
  rowKey: string
  colIdx: number
  rowIndex: number
  rowLabel: string
  column: ColumnMeta
  cell: CellValue
  typeLabel: string
  readOnlyReason: string
  isModified: boolean
}

const props = defineProps<{
  tabId: string
  selectedCell: DrawerSelectedCell | null
}>()

const emit = defineEmits<{
  (e: 'applied', moveDir?: 'next' | 'prev', opts?: { restoreFocus?: boolean }): void
  (e: 'revert-input'): void
  (e: 'revert-cell-draft'): void
  (e: 'close'): void
  (e: 'expand-readonly'): void
}>()

const gridEdit = useGridEditStore()
const settings = useSettingsStore()
const uiStore = useUiStore()
const { t } = useI18n()

const editor = computed(() => {
  const ed = gridEdit.activeEditor
  if (!ed || ed.tabId !== props.tabId || ed.surface !== 'drawer') return null
  return ed
})

const inputRef = ref<HTMLInputElement | HTMLTextAreaElement | null>(null)
const jsonError = ref('')
const copied = ref(false)
const prettyReadonlyJson = ref(true)
const initialMultiline = ref(false)
const multilineOverride = ref<boolean | null>(null)

let copyTimer: number | null = null
let resizing = false
let resizeStartX = 0
let resizeStartWidth = 340

const currentText = computed({
  get: () => (editor.value?.draftValue.mode === CellInputMode.CellInputLiteral ? editor.value.draftValue.text ?? '' : ''),
  set: (val: string) => {
    jsonError.value = ''
    gridEdit.updateActiveEditorValue({ mode: CellInputMode.CellInputLiteral, text: val })
  },
})

const useMultilineInput = computed(() => {
  const ed = editor.value
  if (!ed) return false
  if (ed.isMultiline || ed.isJson) return true
  if (multilineOverride.value !== null) return multilineOverride.value
  return initialMultiline.value
})

const editorCellKey = computed(() =>
  editor.value ? `${editor.value.tabId}:${editor.value.rowKey}:${editor.value.colIdx}` : '',
)

watch(
  editorCellKey,
  () => {
    jsonError.value = ''
    multilineOverride.value = null
    const ed = editor.value
    if (!ed) {
      initialMultiline.value = false
      return
    }
    const text = ed.draftValue.mode === CellInputMode.CellInputLiteral ? ed.draftValue.text ?? '' : ''
    initialMultiline.value = Boolean(ed.isMultiline || ed.isJson || text.includes('\n') || text.length > 96)
  },
  { immediate: true },
)

watch(
  () => (props.selectedCell ? `${props.selectedCell.rowKey}:${props.selectedCell.colIdx}` : ''),
  () => {
    prettyReadonlyJson.value = true
  },
)

// Focus input ONLY when explicitly triggered (dblclick / Enter / F2 / + 新增行 / Tab navigation),
// never when passively live-tracking single-click or arrow-key navigation across the grid.
watch(
  () => editor.value?.focusSeq ?? 0,
  async (seq) => {
    if (!seq || !editor.value) return
    await nextTick()
    if (!editor.value) return
    const target = inputRef.value
    if (!target) return
    target.focus()
    if (
      !useMultilineInput.value &&
      editor.value.draftValue.mode === CellInputMode.CellInputLiteral &&
      target instanceof HTMLInputElement
    ) {
      target.select()
    }
  },
  { immediate: true },
)

const headerTitle = computed(() => {
  if (editor.value) return editor.value.column.name
  if (props.selectedCell) return props.selectedCell.column.name
  return t('wb.cellDrawer.defaultTitle')
})

const headerRowLabel = computed(() => {
  if (editor.value) return editor.value.rowLabel
  if (props.selectedCell) return props.selectedCell.rowLabel
  return ''
})

const headerTypeLabel = computed(() => {
  if (editor.value) return editor.value.typeLabel
  if (props.selectedCell) return props.selectedCell.typeLabel
  return ''
})

const lengthSummary = computed(() => {
  if (editor.value) {
    const dv = editor.value.draftValue
    if (dv.mode === CellInputMode.CellInputNull) return 'NULL'
    if (dv.mode === CellInputMode.CellInputDefault) return 'DEFAULT'
    const text = dv.text ?? ''
    const len = text.length
    const bytes = new TextEncoder().encode(text).length
    return bytes !== len
      ? t('wb.valueInspector.charAndBytes', { count: len, bytes: formatBytes(bytes) })
      : t('wb.valueInspector.charCount', { count: len })
  }
  const cell = props.selectedCell?.cell
  if (!cell) return ''
  if (cell.kind === ValueKind.KindNull) return 'NULL'
  if (cell.kind === ValueKind.KindBinary) return formatBytes(cell.byteLength)
  const text = cell.text ?? ''
  const len = text.length
  const bytes = new TextEncoder().encode(text).length
  return bytes !== len
    ? t('wb.valueInspector.charAndBytes', { count: len, bytes: formatBytes(bytes) })
    : t('wb.valueInspector.charCount', { count: len })
})

const readonlyRawText = computed(() => {
  const cell = props.selectedCell?.cell
  if (!cell) return ''
  if (cell.kind === ValueKind.KindNull) return 'NULL'
  return cell.text ?? ''
})

const readonlyDisplayText = computed(() => {
  const sc = props.selectedCell
  if (!sc) return ''
  if (sc.cell.kind === ValueKind.KindJSON && prettyReadonlyJson.value) {
    return tryFormatJsonLossless(readonlyRawText.value, 2)
  }
  return readonlyRawText.value
})

const origPreviewLabel = computed(() => {
  const ed = editor.value
  if (!ed || ed.isInsertRow) return ''
  const orig = ed.origCell
  if (orig.kind === ValueKind.KindNull) return 'NULL'
  if (isEmptyStringCell(orig)) return t('wb.cellDrawer.emptyString')
  const text = orig.text ?? ''
  return text.length > 120 ? `${text.slice(0, 120)}...` : text
})

function setModeLiteral() {
  jsonError.value = ''
  const prevText =
    editor.value?.draftValue.mode === CellInputMode.CellInputLiteral ? editor.value.draftValue.text ?? '' : ''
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

async function toggleMultiline() {
  const prev = inputRef.value
  const selStart = prev?.selectionStart ?? null
  const selEnd = prev?.selectionEnd ?? null
  multilineOverride.value = !useMultilineInput.value
  await nextTick()
  const next = inputRef.value
  if (next) {
    next.focus()
    if (selStart !== null && selEnd !== null && typeof next.setSelectionRange === 'function') {
      try {
        next.setSelectionRange(selStart, selEnd)
      } catch {
        // Ignore if input type does not support selection ranges
      }
    }
  }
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

function minifyJson() {
  if (!editor.value) return
  jsonError.value = ''
  const res = minifyJsonLossless(currentText.value)
  if (!res.ok) {
    jsonError.value = res.error
    return
  }
  gridEdit.updateActiveEditorValue({ mode: CellInputMode.CellInputLiteral, text: res.text })
}

async function copyCurrentValue() {
  let textToCopy = ''
  if (editor.value) {
    const dv = editor.value.draftValue
    textToCopy =
      dv.mode === CellInputMode.CellInputNull
        ? 'NULL'
        : dv.mode === CellInputMode.CellInputDefault
          ? 'DEFAULT'
          : dv.text ?? ''
  } else if (props.selectedCell) {
    textToCopy = readonlyRawText.value
  } else {
    return
  }
  if (await copyToClipboard(textToCopy)) {
    copied.value = true
    if (copyTimer !== null) window.clearTimeout(copyTimer)
    copyTimer = window.setTimeout(() => {
      copied.value = false
      copyTimer = null
    }, 1200)
  }
}

function applyCurrent(moveDir?: 'next' | 'prev', restoreFocus = false) {
  if (!editor.value) return
  gridEdit.commitActiveEditor(props.tabId)
  emit('applied', moveDir, { restoreFocus })
}

function expandToModal() {
  if (editor.value) {
    gridEdit.setActiveEditorSurface('modal', { focus: true })
    return
  }
  if (props.selectedCell) {
    emit('expand-readonly')
  }
}

function hasHigherModalOpen(): boolean {
  return Boolean(
    uiStore.confirmDialog ||
      uiStore.sshSecretPrompt ||
      uiStore.changePlanTabId ||
      uiStore.inspectedCell ||
      gridEdit.activeEditor?.surface === 'modal' ||
      gridEdit.activeEditor?.surface === 'popover' ||
      uiStore.commandPaletteOpen ||
      uiStore.settingsModalOpen ||
      uiStore.connectionModalOpen ||
      uiStore.ddlTarget,
  )
}

watch(
  () => editor.value?.touched ?? false,
  (touched) => {
    if (!touched) {
      jsonError.value = ''
    }
  },
)

function onDrawerKeydown(ev: KeyboardEvent) {
  if (ev.isComposing || ev.keyCode === 229) return
  if (ev.key !== 'Escape') return
  if (hasHigherModalOpen()) return
  ev.preventDefault()
  ev.stopPropagation()
  if (editor.value?.touched) {
    emit('revert-input')
  } else {
    emit('close')
  }
}

function onInputKeydown(ev: KeyboardEvent) {
  if (ev.isComposing || ev.keyCode === 229) return
  const ed = editor.value
  if (!ed) return
  if (ev.key === 'Escape') {
    onDrawerKeydown(ev)
    return
  }
  if (!useMultilineInput.value) {
    if (ev.key === 'Enter') {
      ev.preventDefault()
      ev.stopPropagation()
      applyCurrent(undefined, true)
    } else if (ev.key === 'Tab') {
      ev.preventDefault()
      ev.stopPropagation()
      applyCurrent(ev.shiftKey ? 'prev' : 'next', false)
    }
  } else if (ev.key === 'Enter' && (ev.ctrlKey || ev.metaKey)) {
    ev.preventDefault()
    ev.stopPropagation()
    applyCurrent(undefined, true)
  }
}

function onResizeMove(ev: MouseEvent) {
  if (!resizing) return
  const delta = resizeStartX - ev.clientX
  settings.setCellDrawerWidth(resizeStartWidth + delta)
}

function onResizeEnd() {
  if (!resizing) return
  resizing = false
  window.removeEventListener('mousemove', onResizeMove)
  window.removeEventListener('mouseup', onResizeEnd)
}

function onResizeStart(ev: MouseEvent) {
  ev.preventDefault()
  resizing = true
  resizeStartX = ev.clientX
  resizeStartWidth = settings.cellDrawerWidth
  window.addEventListener('mousemove', onResizeMove)
  window.addEventListener('mouseup', onResizeEnd)
}

onBeforeUnmount(() => {
  onResizeEnd()
  if (copyTimer !== null) {
    window.clearTimeout(copyTimer)
    copyTimer = null
  }
})
</script>

<template>
  <aside
    data-testid="cell-editor-drawer"
    data-preserve-cell-editor="true"
    class="relative shrink-0 flex flex-col min-h-0 border-l border-border bg-surface text-ink select-text"
    :style="{ width: `${settings.cellDrawerWidth}px` }"
    @keydown="onDrawerKeydown"
  >
    <!-- Left Resize Handle -->
    <div
      data-testid="drawer-resize-handle"
      class="absolute left-0 top-0 bottom-0 w-1.5 -translate-x-1/2 cursor-col-resize hover:bg-accent/35 transition-colors z-10"
      :title="t('wb.cellDrawer.resizeTitle')"
      @mousedown="onResizeStart"
    />

    <!-- Header -->
    <div class="px-3 py-2 border-b border-border bg-subtle/60 flex items-start justify-between gap-2 shrink-0">
      <div class="min-w-0 flex-1">
        <div class="flex items-center gap-1.5 min-w-0">
          <span class="font-mono-tabular font-semibold text-xs text-ink truncate" :title="headerTitle">
            {{ headerTitle }}
          </span>
          <span
            v-if="headerRowLabel"
            class="px-1.5 py-0.5 rounded bg-canvas border border-border text-[10px] font-mono-tabular text-ink-muted shrink-0"
          >
            {{ t('wb.valueInspector.rowLabel', { row: headerRowLabel }) }}
          </span>
          <span
            v-if="editor?.touched"
            data-testid="drawer-unsaved-badge"
            class="px-1.5 py-0.5 rounded bg-warning-soft text-warning text-[10px] font-medium shrink-0"
          >
            {{ t('wb.cellDrawer.badgeUnsaved') }}
          </span>
          <span
            v-else-if="selectedCell?.isModified"
            class="px-1.5 py-0.5 rounded bg-warning-soft/80 text-warning text-[10px] font-medium shrink-0"
          >
            {{ t('wb.cellDrawer.badgeModified') }}
          </span>
          <span
            v-else-if="!editor && selectedCell"
            class="px-1.5 py-0.5 rounded bg-canvas border border-border text-[10px] text-ink-muted shrink-0"
          >
            {{ t('wb.cellDrawer.badgeReadOnly') }}
          </span>
        </div>
        <div
          v-if="headerTypeLabel || lengthSummary"
          class="mt-0.5 text-[11px] font-mono-tabular text-ink-muted truncate"
        >
          {{ headerTypeLabel }}<template v-if="headerTypeLabel && lengthSummary"> · </template>{{ lengthSummary }}
        </div>
      </div>

      <div class="flex items-center gap-1 shrink-0">
        <button
          v-if="editor || selectedCell"
          type="button"
          data-testid="drawer-expand-modal-btn"
          class="p-1 rounded hover:bg-subtle text-ink-muted hover:text-ink cursor-pointer border-0 bg-transparent"
          :title="t('wb.cellDrawer.expandTitle')"
          @click="expandToModal"
        >
          <Maximize2 class="w-3.5 h-3.5" />
        </button>
        <button
          type="button"
          data-testid="drawer-close-btn"
          class="p-1 rounded hover:bg-subtle text-ink-muted hover:text-ink cursor-pointer border-0 bg-transparent"
          :title="t('wb.cellDrawer.closeTitle')"
          @click="emit('close')"
        >
          <X class="w-3.5 h-3.5" />
        </button>
      </div>
    </div>

    <!-- State 1: Editable Cell Buffer -->
    <template v-if="editor">
      <!-- Mode Switch & JSON/Copy Toolbar -->
      <div class="px-3 py-1.5 border-b border-border bg-canvas/50 flex flex-wrap items-center gap-1 text-xs shrink-0">
        <button
          type="button"
          data-testid="drawer-mode-literal-btn"
          class="btn btn-sm"
          :class="editor.draftValue.mode === CellInputMode.CellInputLiteral ? 'btn-active' : ''"
          @click="setModeLiteral"
        >
          {{ t('wb.common.text') }}
        </button>
        <button
          v-if="editor.allowNull"
          type="button"
          data-testid="drawer-set-null-btn"
          class="btn btn-sm"
          :class="editor.draftValue.mode === CellInputMode.CellInputNull ? 'btn-active' : ''"
          @click="setModeNull"
        >
          NULL
        </button>
        <button
          v-if="editor.allowDefault"
          type="button"
          data-testid="drawer-set-default-btn"
          class="btn btn-sm"
          :class="editor.draftValue.mode === CellInputMode.CellInputDefault ? 'btn-active' : ''"
          @click="setModeDefault"
        >
          DEFAULT
        </button>

        <div class="ml-auto flex items-center gap-1">
          <button
            v-if="editor.isJson && editor.draftValue.mode === CellInputMode.CellInputLiteral"
            type="button"
            data-testid="drawer-format-json-btn"
            class="btn btn-sm"
            :title="t('wb.cellDrawer.formatJsonTitle')"
            @click="formatJson"
          >
            <Braces class="w-3 h-3" />
            {{ t('wb.cellDrawer.prettify') }}
          </button>
          <button
            v-if="editor.isJson && editor.draftValue.mode === CellInputMode.CellInputLiteral"
            type="button"
            data-testid="drawer-minify-json-btn"
            class="btn btn-sm"
            :title="t('wb.cellDrawer.minifyJsonTitle')"
            @click="minifyJson"
          >
            <Minimize2 class="w-3 h-3" />
          </button>
          <button
            v-if="!editor.isMultiline && !editor.isJson && editor.draftValue.mode === CellInputMode.CellInputLiteral"
            type="button"
            data-testid="drawer-toggle-multiline-btn"
            class="btn btn-sm"
            :title="useMultilineInput ? t('wb.cellDrawer.switchToSingleTitle') : t('wb.cellDrawer.switchToMultiTitle')"
            @click="toggleMultiline"
          >
            {{ useMultilineInput ? t('wb.cellDrawer.singleLine') : t('wb.cellDrawer.multiLine') }}
          </button>
          <button
            type="button"
            class="btn btn-sm"
            :title="t('wb.cellDrawer.copyCurrentTitle')"
            @click="copyCurrentValue"
          >
            <Check v-if="copied" class="w-3 h-3 text-success" />
            <Copy v-else class="w-3 h-3" />
          </button>
        </div>
      </div>

      <!-- Editor Body -->
      <div class="flex-1 min-h-0 flex flex-col p-3 gap-2.5 overflow-auto">
        <div
          v-if="editor.draftValue.mode === CellInputMode.CellInputNull"
          class="rounded-md border border-dashed border-border bg-subtle px-3 py-4 text-center space-y-1.5"
        >
          <div class="text-xs italic font-medium text-ink-muted">{{ t('wb.cellPopover.willSetNull') }}</div>
          <div class="text-[11px] text-ink-faint">{{ t('wb.cellDrawer.nullHint') }}</div>
        </div>

        <div
          v-else-if="editor.draftValue.mode === CellInputMode.CellInputDefault"
          class="rounded-md border border-dashed border-border bg-subtle px-3 py-4 text-center space-y-1.5"
        >
          <div class="text-xs italic font-medium text-ink-muted">{{ t('wb.cellDrawer.willUseDbDefault') }}</div>
          <div class="text-[11px] text-ink-faint">{{ t('wb.cellDrawer.defaultHint') }}</div>
        </div>

        <template v-else>
          <textarea
            v-if="useMultilineInput"
            ref="inputRef"
            v-model="currentText"
            data-testid="drawer-textarea"
            spellcheck="false"
            class="input-field w-full flex-1 min-h-[180px] resize-none font-mono-tabular text-xs leading-relaxed"
            :placeholder="t('wb.cellDrawer.textareaPlaceholder')"
            @keydown="onInputKeydown"
          />
          <input
            v-else
            ref="inputRef"
            v-model="currentText"
            data-testid="drawer-input"
            type="text"
            spellcheck="false"
            class="input-field w-full font-mono-tabular text-xs"
            :placeholder="t('wb.cellDrawer.inputPlaceholder')"
            @keydown="onInputKeydown"
          />
        </template>

        <div
          v-if="jsonError"
          data-testid="drawer-json-error"
          class="rounded border border-danger/40 bg-danger-soft px-2.5 py-1.5 text-[11px] text-danger"
        >
          {{ t('wb.cellDrawer.jsonError', { error: jsonError }) }}
        </div>

        <!-- Original DB Value Reference -->
        <div
          v-if="!editor.isInsertRow"
          class="rounded-md border border-border bg-canvas/70 px-2.5 py-2 space-y-1 shrink-0"
        >
          <div class="flex items-center justify-between gap-2 text-[11px] text-ink-muted">
            <span>{{ t('wb.cellDrawer.origDbValue') }}</span>
            <button
              v-if="selectedCell?.isModified"
              type="button"
              data-testid="drawer-restore-orig-btn"
              class="inline-flex items-center gap-1 text-[11px] text-accent-text hover:underline cursor-pointer border-0 bg-transparent p-0"
              @click="emit('revert-cell-draft')"
            >
              <RotateCcw class="w-3 h-3" />
              {{ t('wb.cellDrawer.revertCellDraft') }}
            </button>
          </div>
          <div class="text-xs font-mono-tabular text-ink-secondary break-all">
            {{ origPreviewLabel }}
          </div>
        </div>
      </div>

      <!-- Footer -->
      <div class="px-3 py-2 border-t border-border bg-subtle/40 flex items-center justify-between gap-2 shrink-0">
        <span class="text-[11px] text-ink-faint truncate">
          {{ useMultilineInput ? t('wb.cellDrawer.multiShortcutHint') : t('wb.cellDrawer.singleShortcutHint') }}
        </span>
        <div class="flex items-center gap-1.5 shrink-0">
          <button
            v-if="editor.touched"
            type="button"
            data-testid="drawer-revert-btn"
            class="btn btn-sm"
            @click="emit('revert-input')"
          >
            {{ t('wb.cellDrawer.revert') }}
          </button>
          <button
            type="button"
            data-testid="drawer-apply-btn"
            class="btn btn-primary btn-sm"
            @click="applyCurrent(undefined, false)"
          >
            {{ t('wb.common.apply') }}
          </button>
        </div>
      </div>
    </template>

    <!-- State 2: Read-Only Cell Preview -->
    <template v-else-if="selectedCell">
      <div
        v-if="selectedCell.readOnlyReason"
        data-testid="drawer-readonly-banner"
        class="mx-3 mt-3 rounded-md border border-warning/40 bg-warning-soft/75 px-2.5 py-2 text-[11px] text-ink flex items-start gap-1.5 shrink-0"
      >
        <AlertTriangle class="w-3.5 h-3.5 text-warning shrink-0 mt-0.5" />
        <span>{{ selectedCell.readOnlyReason }}</span>
      </div>

      <div class="px-3 pt-2.5 pb-1.5 flex items-center justify-between gap-2 shrink-0">
        <span class="text-[11px] text-ink-muted">{{ t('wb.cellDrawer.readOnlyPreview') }}</span>
        <div class="flex items-center gap-1">
          <button
            v-if="selectedCell.cell.kind === ValueKind.KindJSON"
            type="button"
            class="btn btn-sm"
            :class="prettyReadonlyJson ? 'btn-active' : ''"
            @click="prettyReadonlyJson = !prettyReadonlyJson"
          >
            <Braces class="w-3 h-3" />
            {{ t('wb.common.format') }}
          </button>
          <button type="button" class="btn btn-sm" @click="copyCurrentValue">
            <Check v-if="copied" class="w-3 h-3 text-success" />
            <Copy v-else class="w-3 h-3" />
            {{ copied ? t('wb.common.copied') : t('wb.common.copy') }}
          </button>
        </div>
      </div>

      <div class="flex-1 min-h-0 px-3 pb-3 overflow-auto">
        <div
          v-if="selectedCell.cell.kind === ValueKind.KindNull"
          data-testid="drawer-readonly-content"
          class="rounded-md border border-border bg-canvas px-3 py-3 text-xs italic text-ink-muted"
        >
          NULL
        </div>
        <div
          v-else-if="isEmptyStringCell(selectedCell.cell)"
          data-testid="drawer-readonly-content"
          class="rounded-md border border-border bg-canvas px-3 py-3 text-xs font-mono-tabular text-ink-faint"
        >
          {{ t('wb.cellDrawer.emptyString') }}
        </div>
        <pre
          v-else
          data-testid="drawer-readonly-content"
          class="rounded-md border border-border bg-canvas p-2.5 text-xs font-mono-tabular text-ink whitespace-pre-wrap break-all m-0 select-text"
        >{{ readonlyDisplayText }}</pre>
      </div>
    </template>

    <!-- State 3: Empty State (No single cell selected yet) -->
    <div
      v-else
      data-testid="drawer-empty-state"
      class="flex-1 flex flex-col items-center justify-center text-center px-5 gap-2 text-ink-muted"
    >
      <div class="text-xs font-medium text-ink-secondary">{{ t('wb.cellDrawer.emptyTitle') }}</div>
      <div class="text-[11px] leading-relaxed text-ink-faint">
        {{ t('wb.cellDrawer.emptyHint') }}
      </div>
    </div>
  </aside>
</template>
