<script setup lang="ts">
import { computed, nextTick, ref, watch } from 'vue'
import { AlertTriangle, Braces, Check, Copy, Download, Pilcrow } from 'lucide-vue-next'
import { CellInputMode, streamUrl, ValueKind } from '@/api/types'
import { useI18n } from '@/i18n'
import { useGridEditStore } from '@/stores/gridEdit'
import { useSettingsStore } from '@/stores/settings'
import { useUiStore } from '@/stores/ui'
import { copyToClipboard } from '@/utils/clipboard'
import { formatBytes, formatHexDump, isEmptyStringCell } from '@/utils/format'
import { formatJsonLossless, minifyJsonLossless, tryFormatJsonLossless } from '@/utils/jsonFormat'
import BaseModal from './BaseModal.vue'
import CellText from './CellText.vue'

const settings = useSettingsStore()
const uiStore = useUiStore()
const gridEdit = useGridEditStore()
const { t } = useI18n()

// Shared editable cell buffer opened in full-size modal surface
const activeModalEditor = computed(() => {
  const ed = gridEdit.activeEditor
  return ed && ed.surface === 'modal' ? ed : null
})

// Read-only inspector item (QueryTabView, read-only/truncated/BLOB browse cells)
const readOnlyItem = computed(() => (activeModalEditor.value ? null : uiStore.inspectedCell))

const isOpen = computed(() => Boolean(activeModalEditor.value || readOnlyItem.value))
const isEditable = computed(() => Boolean(activeModalEditor.value))

const streamLoading = ref(false)
const streamError = ref('')
const fullText = ref('')
const binaryHex = ref('')
const binaryBytesLen = ref(0)
const prettyJson = ref(true)

const editorRef = ref<HTMLTextAreaElement | null>(null)
const jsonError = ref('')

const editorText = computed({
  get: () =>
    activeModalEditor.value?.draftValue.mode === CellInputMode.CellInputLiteral
      ? activeModalEditor.value.draftValue.text ?? ''
      : '',
  set: (val: string) => {
    jsonError.value = ''
    gridEdit.updateActiveEditorValue({ mode: CellInputMode.CellInputLiteral, text: val })
  },
})

watch(
  activeModalEditor,
  async (ed) => {
    jsonError.value = ''
    if (!ed) return
    await nextTick()
    editorRef.value?.focus()
  },
  { immediate: true },
)

watch(
  readOnlyItem,
  async (val) => {
    streamError.value = ''
    fullText.value = ''
    binaryHex.value = ''
    binaryBytesLen.value = 0
    prettyJson.value = true
    if (!val) return

    const { cell } = val
    if (cell.streamRef) {
      streamLoading.value = true
      try {
        const res = await fetch(streamUrl(cell.streamRef))
        if (!res.ok) {
          streamError.value = t('wb.valueInspector.streamHttpError', { status: res.status })
          return
        }
        if (cell.kind === ValueKind.KindBinary) {
          const buf = new Uint8Array(await res.arrayBuffer())
          binaryBytesLen.value = buf.byteLength
          binaryHex.value = formatHexDump(buf)
        } else {
          fullText.value = await res.text()
        }
      } catch (err) {
        streamError.value = t('wb.valueInspector.streamLoadError', { error: String(err) })
      } finally {
        streamLoading.value = false
      }
    }
  },
  { immediate: true },
)

const rawText = computed(() => {
  if (!readOnlyItem.value) return ''
  const { cell } = readOnlyItem.value
  if (cell.kind === ValueKind.KindNull) return 'NULL'
  if (cell.kind === ValueKind.KindBinary) {
    return binaryHex.value || cell.text || ''
  }
  return fullText.value || cell.text || ''
})

// Lossless JSON pretty preview (never uses JSON.parse so 64-bit integers stay intact!)
const displayContent = computed(() => {
  if (!readOnlyItem.value) return ''
  const { cell } = readOnlyItem.value
  if (cell.kind === ValueKind.KindJSON && prettyJson.value) {
    return tryFormatJsonLossless(rawText.value, 2)
  }
  return rawText.value
})

const lengthSummary = computed(() => {
  if (activeModalEditor.value) {
    const dv = activeModalEditor.value.draftValue
    if (dv.mode === CellInputMode.CellInputNull) return 'NULL'
    if (dv.mode === CellInputMode.CellInputDefault) return 'DEFAULT'
    const text = dv.text ?? ''
    const len = text.length
    const bytes = new TextEncoder().encode(text).length
    return bytes !== len
      ? t('wb.valueInspector.charAndBytes', { count: len, bytes: formatBytes(bytes) })
      : t('wb.valueInspector.charCount', { count: len })
  }
  if (!readOnlyItem.value) return ''
  const { cell } = readOnlyItem.value
  if (cell.kind === ValueKind.KindNull) return 'NULL'
  if (cell.kind === ValueKind.KindBinary) {
    return formatBytes(binaryBytesLen.value || cell.byteLength)
  }
  const len = rawText.value.length
  const bytes = new TextEncoder().encode(rawText.value).length
  return bytes !== len
    ? t('wb.valueInspector.charAndBytes', { count: len, bytes: formatBytes(bytes) })
    : t('wb.valueInspector.charCount', { count: len })
})

const modalTitle = computed(() => {
  if (activeModalEditor.value) {
    return t('wb.valueInspector.editCellTitle', { column: activeModalEditor.value.column.name })
  }
  return readOnlyItem.value?.column.name ?? ''
})

const modalSubtitle = computed(() => {
  if (activeModalEditor.value) {
    const ed = activeModalEditor.value
    return `${t('wb.valueInspector.rowLabel', { row: ed.rowLabel })} · ${ed.typeLabel} · ${lengthSummary.value}`
  }
  if (!readOnlyItem.value) return ''
  const col = readOnlyItem.value.column
  const rowText = readOnlyItem.value.rowLabel
    ? t('wb.valueInspector.rowLabel', { row: readOnlyItem.value.rowLabel })
    : t('wb.valueInspector.rowNumber', { row: readOnlyItem.value.rowIndex + 1 })
  return `${rowText} · ${col.databaseType || col.kind} · ${lengthSummary.value}`
})

async function copyContent() {
  if (activeModalEditor.value) {
    const dv = activeModalEditor.value.draftValue
    const textToCopy =
      dv.mode === CellInputMode.CellInputNull
        ? 'NULL'
        : dv.mode === CellInputMode.CellInputDefault
          ? 'DEFAULT'
          : dv.text ?? ''
    if (await copyToClipboard(textToCopy)) {
      uiStore.notify('success', t('wb.valueInspector.copiedDraft'))
    }
    return
  }
  if (!readOnlyItem.value) return
  if (await copyToClipboard(displayContent.value)) {
    const isPreviewOnly = Boolean(readOnlyItem.value.cell.truncated && !fullText.value)
    uiStore.notify(
      isPreviewOnly ? 'warning' : 'success',
      isPreviewOnly ? t('wb.valueInspector.copiedTruncatedPreview') : t('wb.valueInspector.copiedFullText'),
    )
  }
}

function setModeLiteral() {
  jsonError.value = ''
  const prevText =
    activeModalEditor.value?.draftValue.mode === CellInputMode.CellInputLiteral
      ? activeModalEditor.value.draftValue.text ?? ''
      : ''
  gridEdit.updateActiveEditorValue({ mode: CellInputMode.CellInputLiteral, text: prevText })
  void nextTick(() => editorRef.value?.focus())
}

function setModeNull() {
  if (!activeModalEditor.value?.allowNull) return
  jsonError.value = ''
  gridEdit.updateActiveEditorValue({ mode: CellInputMode.CellInputNull })
}

function setModeDefault() {
  if (!activeModalEditor.value?.allowDefault) return
  jsonError.value = ''
  gridEdit.updateActiveEditorValue({ mode: CellInputMode.CellInputDefault })
}

function formatEditorJson() {
  if (!activeModalEditor.value) return
  jsonError.value = ''
  const res = formatJsonLossless(editorText.value, 2)
  if (!res.ok) {
    jsonError.value = res.error
    return
  }
  gridEdit.updateActiveEditorValue({ mode: CellInputMode.CellInputLiteral, text: res.text })
}

function minifyEditorJson() {
  if (!activeModalEditor.value) return
  jsonError.value = ''
  const res = minifyJsonLossless(editorText.value)
  if (!res.ok) {
    jsonError.value = res.error
    return
  }
  gridEdit.updateActiveEditorValue({ mode: CellInputMode.CellInputLiteral, text: res.text })
}

function commitEdit() {
  if (!activeModalEditor.value) return
  gridEdit.commitActiveEditor(activeModalEditor.value.tabId)
}

function handleClose() {
  if (activeModalEditor.value) {
    gridEdit.closeCellEditor(activeModalEditor.value.tabId)
  } else {
    uiStore.closeInspector()
  }
}

function onEditorKeydown(ev: KeyboardEvent) {
  if (ev.isComposing || ev.keyCode === 229) return
  if ((ev.ctrlKey || ev.metaKey) && ev.key === 'Enter') {
    ev.preventDefault()
    commitEdit()
  }
}
</script>

<template>
  <BaseModal
    :open="isOpen"
    :title="modalTitle"
    :subtitle="modalSubtitle"
    max-width-class="max-w-2xl"
    max-height-class="max-h-[82vh]"
    test-id="value-inspector-modal"
    @close="handleClose"
  >
    <template #toolbar>
      <div
        v-if="isOpen"
        class="px-4 py-2 border-b border-border bg-surface flex flex-wrap items-center justify-between gap-2 text-xs shrink-0"
      >
        <div class="flex items-center gap-1.5 text-[11px] text-ink-muted">
          <template v-if="activeModalEditor">
            <button
              type="button"
              data-testid="inspector-mode-literal-btn"
              class="btn btn-xs"
              :class="activeModalEditor.draftValue.mode === CellInputMode.CellInputLiteral ? 'btn-active' : ''"
              @click="setModeLiteral"
            >
              {{ t('wb.common.text') }}
            </button>
            <button
              v-if="activeModalEditor.allowNull"
              type="button"
              data-testid="inspector-set-null-btn"
              class="btn btn-xs"
              :class="activeModalEditor.draftValue.mode === CellInputMode.CellInputNull ? 'btn-active' : ''"
              @click="setModeNull"
            >
              NULL
            </button>
            <button
              v-if="activeModalEditor.allowDefault"
              type="button"
              data-testid="inspector-set-default-btn"
              class="btn btn-xs"
              :class="activeModalEditor.draftValue.mode === CellInputMode.CellInputDefault ? 'btn-active' : ''"
              @click="setModeDefault"
            >
              DEFAULT
            </button>
          </template>
          <template v-else-if="readOnlyItem">
            <span>{{ t('wb.valueInspector.readOnlyPreview') }}</span>
            <span v-if="isEmptyStringCell(readOnlyItem.cell)">{{ t('wb.valueInspector.emptyStringBadge') }}</span>
            <span v-else-if="readOnlyItem.cell.truncated && !fullText" class="text-warning">
              {{
                readOnlyItem.cell.streamRef
                  ? t('wb.valueInspector.truncatedPreviewOnly')
                  : t('wb.valueInspector.truncatedPreviewNoStream')
              }}
            </span>
          </template>
        </div>

        <div class="flex items-center gap-1.5">
          <template v-if="activeModalEditor">
            <button
              v-if="activeModalEditor.isJson && activeModalEditor.draftValue.mode === CellInputMode.CellInputLiteral"
              type="button"
              data-testid="inspector-format-json-btn"
              class="btn btn-xs"
              :title="t('wb.valueInspector.formatJsonTitle')"
              @click="formatEditorJson"
            >
              <Braces class="w-3 h-3" />
              {{ t('wb.valueInspector.formatJson') }}
            </button>
            <button
              v-if="activeModalEditor.isJson && activeModalEditor.draftValue.mode === CellInputMode.CellInputLiteral"
              type="button"
              data-testid="inspector-minify-json-btn"
              class="btn btn-xs"
              @click="minifyEditorJson"
            >
              {{ t('wb.valueInspector.minify') }}
            </button>
          </template>
          <template v-else-if="readOnlyItem">
            <button
              v-if="readOnlyItem.cell.kind === ValueKind.KindJSON"
              type="button"
              class="btn btn-xs"
              :class="prettyJson ? 'btn-active' : ''"
              @click="prettyJson = !prettyJson"
            >
              <Braces class="w-3 h-3" />
              {{ prettyJson ? t('wb.valueInspector.formattedJson') : t('wb.valueInspector.rawJson') }}
            </button>

            <button
              v-if="readOnlyItem.cell.kind !== ValueKind.KindNull && readOnlyItem.cell.kind !== ValueKind.KindBinary"
              type="button"
              class="btn btn-xs"
              :class="settings.showWhitespace ? 'btn-active' : ''"
              :title="t('wb.valueInspector.whitespaceTitle')"
              @click="settings.toggleWhitespace()"
            >
              <Pilcrow class="w-3 h-3" />
              {{ t('wb.common.whitespace') }}
            </button>
          </template>

          <button type="button" class="btn btn-xs" @click="copyContent">
            <Copy class="w-3 h-3" />
            {{ t('wb.valueInspector.copyRaw') }}
          </button>

          <a
            v-if="readOnlyItem?.cell.streamRef"
            :href="streamUrl(readOnlyItem.cell.streamRef, true)"
            download
            class="btn btn-xs no-underline"
          >
            <Download class="w-3 h-3" />
            {{ t('wb.common.download') }}
          </a>
        </div>
      </div>
    </template>

    <!-- Shared Buffer Editable Full-Value Body -->
    <div v-if="activeModalEditor" class="flex-1 min-h-0 flex flex-col p-4 gap-2 bg-canvas">
      <textarea
        ref="editorRef"
        v-model="editorText"
        data-testid="value-inspector-editor"
        rows="12"
        class="input-field flex-1 min-h-[220px] w-full py-2.5 font-mono-tabular leading-relaxed resize-y"
        style="font-size: var(--editor-font-size)"
        :placeholder="
          activeModalEditor.draftValue.mode === CellInputMode.CellInputNull
            ? t('wb.valueInspector.placeholderNull')
            : activeModalEditor.draftValue.mode === CellInputMode.CellInputDefault
              ? t('wb.valueInspector.placeholderDefault')
              : t('wb.valueInspector.placeholderText')
        "
        @keydown="onEditorKeydown"
      />
      <div v-if="jsonError" class="text-xs text-danger">
        {{ jsonError }}
      </div>
    </div>

    <!-- Scrollable Read-Only Full-Value Body -->
    <div v-else-if="readOnlyItem" class="flex-1 min-h-0 overflow-y-auto p-4 bg-canvas space-y-3">
      <div
        v-if="readOnlyItem.readOnlyReason"
        data-testid="value-inspector-readonly-reason"
        class="flex items-start gap-2 rounded-lg border border-warning bg-warning-soft text-warning px-3 py-2 text-xs"
      >
        <AlertTriangle class="w-4 h-4 shrink-0 mt-0.5" />
        <span>{{ t('wb.valueInspector.readOnlyReason', { reason: readOnlyItem.readOnlyReason }) }}</span>
      </div>

      <div v-if="streamLoading" class="text-xs py-10 text-center text-ink-muted">
        {{ t('wb.valueInspector.loadingStream') }}
      </div>

      <div v-else-if="streamError" class="rounded-md p-3 text-xs bg-danger-soft text-danger">
        {{ streamError }}
      </div>

      <div v-else-if="readOnlyItem.cell.kind === ValueKind.KindNull" class="py-8 text-center text-sm">
        <CellText :cell="readOnlyItem.cell" />
      </div>

      <div
        v-else-if="isEmptyStringCell(readOnlyItem.cell)"
        class="py-8 text-center font-mono-tabular text-xs text-ink-faint"
      >
        {{ t('wb.valueInspector.emptyStringDetail') }}
      </div>

      <pre
        v-else
        data-testid="value-inspector-content"
        class="m-0 font-mono-tabular whitespace-pre-wrap break-all select-text leading-relaxed text-ink"
        style="font-size: var(--editor-font-size)"
      ><CellText
        :cell="readOnlyItem.cell"
        :override-text="displayContent"
        :show-whitespace="settings.showWhitespace"
        :preserve-line-breaks="true"
        :hide-binary-prefix="true"
        :single-line="false"
      /></pre>
    </div>

    <template v-if="isEditable && activeModalEditor" #footer>
      <div class="flex flex-wrap items-center justify-between gap-2 w-full">
        <span class="text-xs text-ink-muted font-mono-tabular">
          <template v-if="activeModalEditor.draftValue.mode === CellInputMode.CellInputNull">{{ t('wb.valueInspector.willSetSqlNull') }}</template>
          <template v-else-if="activeModalEditor.draftValue.mode === CellInputMode.CellInputDefault">{{ t('wb.valueInspector.willUseDbDefault') }}</template>
          <template v-else>{{ t('wb.valueInspector.rawTextLength', { count: (activeModalEditor.draftValue.text ?? '').length }) }}</template>
        </span>
        <div class="flex items-center gap-2 ml-auto">
          <button type="button" class="btn btn-sm" @click="handleClose">{{ t('wb.common.cancel') }}</button>
          <button
            type="button"
            data-testid="value-inspector-save-btn"
            class="btn btn-primary btn-sm"
            @click="commitEdit"
          >
            <Check class="w-3.5 h-3.5" />
            {{ t('wb.valueInspector.applyToDraft') }}
          </button>
        </div>
      </div>
    </template>
  </BaseModal>
</template>
