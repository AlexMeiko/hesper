<script setup lang="ts">
import { computed, nextTick, ref, watch } from 'vue'
import { AlertTriangle, Braces, Check, Copy, Download, Pilcrow } from 'lucide-vue-next'
import { CellInputMode, streamUrl, ValueKind } from '@/api/types'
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
          streamError.value = `按需读取大对象失败 (HTTP ${res.status})，可能已随快照释放`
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
        streamError.value = `加载流式内容失败: ${String(err)}`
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
    return bytes !== len ? `${len} 字符 · ${formatBytes(bytes)}` : `${len} 字符`
  }
  if (!readOnlyItem.value) return ''
  const { cell } = readOnlyItem.value
  if (cell.kind === ValueKind.KindNull) return 'NULL'
  if (cell.kind === ValueKind.KindBinary) {
    return formatBytes(binaryBytesLen.value || cell.byteLength)
  }
  const len = rawText.value.length
  const bytes = new TextEncoder().encode(rawText.value).length
  return bytes !== len ? `${len} 字符 · ${formatBytes(bytes)}` : `${len} 字符`
})

const modalTitle = computed(() => {
  if (activeModalEditor.value) return `${activeModalEditor.value.column.name} · 编辑单元格`
  return readOnlyItem.value?.column.name ?? ''
})

const modalSubtitle = computed(() => {
  if (activeModalEditor.value) {
    const ed = activeModalEditor.value
    return `行 ${ed.rowLabel} · ${ed.typeLabel} · ${lengthSummary.value}`
  }
  if (!readOnlyItem.value) return ''
  const col = readOnlyItem.value.column
  const rowText = readOnlyItem.value.rowLabel ? `行 ${readOnlyItem.value.rowLabel}` : `第 ${readOnlyItem.value.rowIndex + 1} 行`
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
      uiStore.notify('success', '已复制当前编辑原文')
    }
    return
  }
  if (!readOnlyItem.value) return
  if (await copyToClipboard(displayContent.value)) {
    const isPreviewOnly = Boolean(readOnlyItem.value.cell.truncated && !fullText.value)
    uiStore.notify(
      isPreviewOnly ? 'warning' : 'success',
      isPreviewOnly ? '已复制预览文本 (后端截断)' : '已复制完整原文',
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
              文本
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
            <span>只读预览</span>
            <span v-if="isEmptyStringCell(readOnlyItem.cell)">· 空字符串 (长度 0，非 NULL)</span>
            <span v-else-if="readOnlyItem.cell.truncated && !fullText" class="text-warning">
              · 当前仅展示截断预览{{ readOnlyItem.cell.streamRef ? '' : ' (无流式原文句柄)' }}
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
              title="无损格式化 JSON (保持大整数、转义与键顺序不变)"
              @click="formatEditorJson"
            >
              <Braces class="w-3 h-3" />
              格式化 JSON
            </button>
            <button
              v-if="activeModalEditor.isJson && activeModalEditor.draftValue.mode === CellInputMode.CellInputLiteral"
              type="button"
              data-testid="inspector-minify-json-btn"
              class="btn btn-xs"
              @click="minifyEditorJson"
            >
              压缩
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
              {{ prettyJson ? '已格式化' : '原始 JSON' }}
            </button>

            <button
              v-if="readOnlyItem.cell.kind !== ValueKind.KindNull && readOnlyItem.cell.kind !== ValueKind.KindBinary"
              type="button"
              class="btn btn-xs"
              :class="settings.showWhitespace ? 'btn-active' : ''"
              title="显示/隐藏空格、制表符、换行与零宽字符"
              @click="settings.toggleWhitespace()"
            >
              <Pilcrow class="w-3 h-3" />
              空白符
            </button>
          </template>

          <button type="button" class="btn btn-xs" @click="copyContent">
            <Copy class="w-3 h-3" />
            复制原文
          </button>

          <a
            v-if="readOnlyItem?.cell.streamRef"
            :href="streamUrl(readOnlyItem.cell.streamRef, true)"
            download
            class="btn btn-xs no-underline"
          >
            <Download class="w-3 h-3" />
            下载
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
            ? '当前已选 NULL (直接输入可切回文本，Ctrl+Enter 应用到草稿)'
            : activeModalEditor.draftValue.mode === CellInputMode.CellInputDefault
              ? '当前已选 DEFAULT (直接输入可切回文本，Ctrl+Enter 应用到草稿)'
              : '输入单元格内容 (Ctrl+Enter 应用到草稿)'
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
        <span>只读原因：{{ readOnlyItem.readOnlyReason }}</span>
      </div>

      <div v-if="streamLoading" class="text-xs py-10 text-center text-ink-muted">
        正在通过 /stream 按需加载完整数据...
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
        "" (空字符串，长度为 0，与 NULL 不同)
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
          <template v-if="activeModalEditor.draftValue.mode === CellInputMode.CellInputNull">将设为 SQL NULL</template>
          <template v-else-if="activeModalEditor.draftValue.mode === CellInputMode.CellInputDefault">将恢复数据库 DEFAULT</template>
          <template v-else>文本原文 ({{ (activeModalEditor.draftValue.text ?? '').length }} 字符)</template>
        </span>
        <div class="flex items-center gap-2 ml-auto">
          <button type="button" class="btn btn-sm" @click="handleClose">取消</button>
          <button
            type="button"
            data-testid="value-inspector-save-btn"
            class="btn btn-primary btn-sm"
            @click="commitEdit"
          >
            <Check class="w-3.5 h-3.5" />
            应用到草稿 (Ctrl+Enter)
          </button>
        </div>
      </div>
    </template>
  </BaseModal>
</template>
