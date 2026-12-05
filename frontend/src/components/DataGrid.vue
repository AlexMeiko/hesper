<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import { useVirtualizer } from '@tanstack/vue-virtual'
import { AlertTriangle, ArrowDown, ArrowUp, Copy, Eye, KeyRound, Pilcrow } from 'lucide-vue-next'
import {
  CellInputMode,
  EngineType,
  ValueKind,
  type CellValue,
  type ColumnMeta,
  type NewCellValue,
  type TableDetail,
  type TableEditability,
} from '@/api/types'
import { useDragResize } from '@/composables/useDragResize'
import { useI18n } from '@/i18n'
import { useGridEditStore, type DraftInsertRow } from '@/stores/gridEdit'
import { useSettingsStore } from '@/stores/settings'
import { useUiStore } from '@/stores/ui'
import { copyToClipboard } from '@/utils/clipboard'
import {
  cellToPlainText,
  estimateColumnWidth,
  formatBytes,
  formatExportCaveat,
  inspectExportFidelity,
  isNumericKind,
  rowsToCSV,
  rowsToInsertSQL,
  rowsToJSON,
  rowsToTSV,
} from '@/utils/format'
import {
  existingRowKey,
  getCellEditGuard,
  getNonInsertableCellLabel,
  getOwnColValue,
  getRowMutationGuard,
  lookupColumnDetail,
  newCellValueToDisplayCell,
  type TableWriteCapabilities,
} from '@/utils/gridEdit'
import type { TableTarget } from '@/utils/tableMeta'
import CellEditorDrawer, { type DrawerSelectedCell } from './CellEditorDrawer.vue'
import CellPopoverEditor from './CellPopoverEditor.vue'
import CellText from './CellText.vue'

export interface GridCopyNotice {
  kind: 'success' | 'warning'
  message: string
  detail?: string
}

export interface GridEditAdapter {
  tabId: string
  editability: TableEditability | null | undefined
  tableDetail: TableDetail | null | undefined
  caps: TableWriteCapabilities
}

export interface GridSelectedRow {
  kind: 'insert' | 'existing'
  rowKey: string
  existingIdx: number
  isDeleted: boolean
  canMutate: boolean
  mutateReason: string
}

interface DisplayRow {
  kind: 'insert' | 'existing'
  rowKey: string
  label: string
  existingIdx: number
  insertRow?: DraftInsertRow
}

const props = withDefaults(
  defineProps<{
    columns: ColumnMeta[]
    rows: (CellValue[] | null)[]
    rowNumberOffset?: number
    sortable?: boolean
    sortColumn?: string
    sortDir?: '' | 'asc' | 'desc'
    tableTarget?: TableTarget | null
    dialect?: EngineType
    allowInsertCopy?: boolean
    loading?: boolean
    active?: boolean
    editAdapter?: GridEditAdapter | null
  }>(),
  {
    rowNumberOffset: 0,
    sortable: false,
    sortColumn: '',
    sortDir: '',
    tableTarget: null,
    dialect: undefined,
    allowInsertCopy: true,
    loading: false,
    active: true,
    editAdapter: null,
  },
)

const canCopyInsert = computed(() => props.allowInsertCopy && props.dialect !== EngineType.EngineOracle)

const emit = defineEmits<{
  (e: 'sort', colName: string): void
  (e: 'inspect', payload: { column: ColumnMeta; cell: CellValue; rowIndex: number }): void
  (e: 'copied', notice: GridCopyNotice): void
  (e: 'selection-change', selected: GridSelectedRow | null): void
}>()

const settings = useSettingsStore()
const uiStore = useUiStore()
const gridEdit = useGridEditStore()
const { startDrag } = useDragResize()
const { t } = useI18n()

const gridRootRef = ref<HTMLElement | null>(null)
const scrollContainerRef = ref<HTMLElement | null>(null)
let savedScrollTop = 0
let savedScrollLeft = 0
const colWidths = ref<Record<number, number>>({})
const lastColSig = ref('')
const widthsSeededFromRows = ref(false)

// Selection state anchored by stable rowKey (survives top/bottom draft insert reordering cleanly)
interface CellCoord {
  rowKey: string
  col: number
}
const anchorCell = ref<CellCoord | null>(null)
const focusCell = ref<CellCoord | null>(null)

// Right-click context menu state (browse edit mode only)
interface CellContextMenu {
  x: number
  y: number
  displayRowIdx: number
  colIdx: number
}
const ctxMenu = ref<CellContextMenu | null>(null)

const activeDraft = computed(() => (props.editAdapter ? gridEdit.getDraft(props.editAdapter.tabId) : null))

// In commit-unknown verification mode, grid MUST render pure DB readback values without frozen draft overlays!
const hideDraftOverlay = computed(() =>
  Boolean(props.editAdapter && gridEdit.isCommitUnknown(props.editAdapter.tabId)),
)

const displayRows = computed<DisplayRow[]>(() => {
  const existing: DisplayRow[] = props.rows.map((_r, idx) => ({
    kind: 'existing',
    rowKey: existingRowKey(props.rowNumberOffset, idx),
    label: String(props.rowNumberOffset + idx + 1),
    existingIdx: idx,
  }))
  if (!props.editAdapter || hideDraftOverlay.value) {
    return existing
  }
  const inserts: DisplayRow[] = (activeDraft.value?.inserts ?? []).map((ins, idx) => ({
    kind: 'insert',
    rowKey: ins.rowKey,
    label: `+${idx + 1}`,
    existingIdx: -1,
    insertRow: ins,
  }))
  if (inserts.length === 0) return existing
  return settings.draftInsertPosition === 'bottom' ? [...existing, ...inserts] : [...inserts, ...existing]
})

const rowIndexByKey = computed(() => {
  const map = new Map<string, number>()
  const list = displayRows.value
  for (let i = 0; i < list.length; i++) {
    map.set(list[i].rowKey, i)
  }
  return map
})

const columnSignature = computed(() =>
  props.columns.map((c) => `${c.name}:${c.databaseType}:${c.kind}:${c.isPrimaryKey ? '1' : '0'}`).join('|'),
)

function computeInitialWidths() {
  const next: Record<number, number> = {}
  props.columns.forEach((col, idx) => {
    next[idx] = estimateColumnWidth(col, props.rows, idx, { maxSampleRows: 100, autoFit: false })
  })
  colWidths.value = next
}

// Recalculate column widths when column structure changes OR when initial rows arrive for a column set.
// Preserves user-resized widths when paging within the same result/table, while resetting stale scroll
// offsets whenever a new result set or page replaces the displayed rows (including in background tabs).
watch(
  [columnSignature, () => props.rows],
  ([sig, rows], prev) => {
    const prevRows = prev?.[1]
    const colChanged = sig !== lastColSig.value
    const rowsChanged = prevRows !== undefined && rows !== prevRows

    if (colChanged) {
      lastColSig.value = sig
      widthsSeededFromRows.value = rows.length > 0
      computeInitialWidths()
      anchorCell.value = null
      focusCell.value = null
      ctxMenu.value = null
      savedScrollTop = 0
      savedScrollLeft = 0
      if (scrollContainerRef.value) {
        scrollContainerRef.value.scrollTop = 0
        scrollContainerRef.value.scrollLeft = 0
      }
      return
    }

    if (rowsChanged) {
      ctxMenu.value = null
      if (props.editAdapter) {
        gridEdit.closeCellEditor(props.editAdapter.tabId)
      }
      savedScrollTop = 0
      if (!props.active) {
        savedScrollLeft = 0
      }
      if (scrollContainerRef.value) {
        scrollContainerRef.value.scrollTop = 0
        if (!props.active) {
          scrollContainerRef.value.scrollLeft = 0
        }
      }
    }

    if (!widthsSeededFromRows.value && rows.length > 0) {
      widthsSeededFromRows.value = true
      computeInitialWidths()
    }
  },
  { immediate: true },
)

watch([() => props.active, () => settings.draftInsertPosition, hideDraftOverlay], () => {
  ctxMenu.value = null
  if (!props.active && props.editAdapter) {
    const tabId = props.editAdapter.tabId
    if (gridEdit.activeEditor?.tabId === tabId && gridEdit.activeEditor.surface === 'drawer') {
      commitDrawerIfDifferentCell()
    } else {
      gridEdit.closeCellEditor(tabId)
    }
  }
})

// Clear selection whenever an anchored or focused rowKey disappears (e.g. removing a draft insert row or shrinking page)
watch(rowIndexByKey, (indexMap) => {
  if (!anchorCell.value && !focusCell.value) return
  if (
    (anchorCell.value && !indexMap.has(anchorCell.value.rowKey)) ||
    (focusCell.value && !indexMap.has(focusCell.value.rowKey))
  ) {
    anchorCell.value = null
    focusCell.value = null
  }
})

const rowHeight = computed(() => settings.densityMetrics.gridRowHeight)
const ROW_NUM_WIDTH = 56
const HEADER_HEIGHT = 48

const rowVirtualizer = useVirtualizer(
  computed(() => ({
    count: displayRows.value.length,
    getScrollElement: () => scrollContainerRef.value,
    estimateSize: () => rowHeight.value,
    overscan: 14,
    initialRect: { width: 1000, height: 480 },
  })),
)

const colVirtualizer = useVirtualizer(
  computed(() => ({
    horizontal: true,
    count: props.columns.length,
    getScrollElement: () => scrollContainerRef.value,
    estimateSize: (index: number) => colWidths.value[index] ?? 160,
    paddingStart: ROW_NUM_WIDTH,
    overscan: 6,
    initialRect: { width: 1000, height: 480 },
  })),
)

watch(
  () => settings.fontScale,
  () => {
    rowVirtualizer.value.measure()
  },
)

watch(
  colWidths,
  () => {
    colVirtualizer.value.measure()
  },
  { flush: 'sync' },
)

function onViewportScroll() {
  ctxMenu.value = null
  if (!props.active || !scrollContainerRef.value) return
  savedScrollTop = scrollContainerRef.value.scrollTop
  savedScrollLeft = scrollContainerRef.value.scrollLeft
}

watch(
  () => props.active,
  async (isActive, wasActive) => {
    if (isActive && !wasActive && scrollContainerRef.value) {
      await nextTick()
      if (!scrollContainerRef.value) return
      scrollContainerRef.value.scrollTop = savedScrollTop
      scrollContainerRef.value.scrollLeft = savedScrollLeft
      rowVirtualizer.value.measure()
      colVirtualizer.value.measure()
    }
  },
)

const virtualRows = computed(() => rowVirtualizer.value.getVirtualItems())
const virtualCols = computed(() => colVirtualizer.value.getVirtualItems())
const totalHeight = computed(() => rowVirtualizer.value.getTotalSize())
const totalWidth = computed(() => Math.max(ROW_NUM_WIDTH, colVirtualizer.value.getTotalSize()))

function isExistingRowDeleted(dRow: DisplayRow): boolean {
  if (!props.editAdapter || hideDraftOverlay.value || dRow.kind !== 'existing') return false
  return gridEdit.isRowDeleted(props.editAdapter.tabId, dRow.existingIdx)
}

function isRowConflicted(dRow: DisplayRow): boolean {
  if (!props.editAdapter || hideDraftOverlay.value) return false
  return Boolean(activeDraft.value?.conflictRowKey && activeDraft.value.conflictRowKey === dRow.rowKey)
}

interface EffectiveCellView {
  displayCell: CellValue
  isModified: boolean
  isDefaultPlaceholder: boolean
  nonInsertableLabel: string
  override?: NewCellValue
}

function getEffectiveCellView(dRow: DisplayRow, colIdx: number): EffectiveCellView {
  // Explicitly depend on draftVersion so Vue re-renders cells when drafts change even though
  // getOwnColValue reads own property descriptors directly to bypass Vue's reserved-key get traps.
  void activeDraft.value?.draftVersion
  const col = props.columns[colIdx]
  if (!col) {
    return {
      displayCell: { kind: ValueKind.KindNull },
      isModified: false,
      isDefaultPlaceholder: false,
      nonInsertableLabel: '',
    }
  }

  if (dRow.kind === 'insert' && props.editAdapter) {
    const colDetail = lookupColumnDetail(props.editAdapter.caps.columnMap, col.name)
    if (colDetail && !colDetail.insertable) {
      return {
        displayCell: { kind: ValueKind.KindNull },
        isModified: false,
        isDefaultPlaceholder: false,
        nonInsertableLabel: getNonInsertableCellLabel(colDetail),
      }
    }
    const nv = getOwnColValue(dRow.insertRow?.values, col.name)
    if (!nv || nv.mode === CellInputMode.CellInputDefault) {
      return {
        displayCell: { kind: ValueKind.KindNull },
        isModified: false,
        isDefaultPlaceholder: true,
        nonInsertableLabel: '',
      }
    }
    return {
      displayCell: newCellValueToDisplayCell(nv, col),
      isModified: true,
      isDefaultPlaceholder: false,
      nonInsertableLabel: '',
      override: nv,
    }
  }

  const orig = props.rows[dRow.existingIdx]?.[colIdx] ?? { kind: ValueKind.KindNull }
  if (!props.editAdapter || hideDraftOverlay.value) {
    return {
      displayCell: orig,
      isModified: false,
      isDefaultPlaceholder: false,
      nonInsertableLabel: '',
    }
  }

  const upd = getOwnColValue(activeDraft.value?.updates[dRow.existingIdx], col.name)
  if (upd) {
    return {
      displayCell: newCellValueToDisplayCell(upd, col),
      isModified: true,
      isDefaultPlaceholder: false,
      nonInsertableLabel: '',
      override: upd,
    }
  }

  return {
    displayCell: orig,
    isModified: false,
    isDefaultPlaceholder: false,
    nonInsertableLabel: '',
  }
}

function cellAt(displayRowIdx: number, c: number): CellValue {
  const dRow = displayRows.value[displayRowIdx]
  if (!dRow) return { kind: ValueKind.KindNull }
  return getEffectiveCellView(dRow, c).displayCell
}

function getGuardForCell(dRow: DisplayRow, colIdx: number) {
  const adapter = props.editAdapter
  const col = props.columns[colIdx]
  if (!adapter || !col) return null
  const colDetail = lookupColumnDetail(adapter.caps.columnMap, col.name)
  const isDeleted = isExistingRowDeleted(dRow)
  const origRow = dRow.kind === 'existing' ? props.rows[dRow.existingIdx] : null
  const origCell = dRow.kind === 'existing' ? origRow?.[colIdx] : null
  const eff = getEffectiveCellView(dRow, colIdx)
  const rowGuard =
    dRow.kind === 'existing'
      ? getRowMutationGuard(origRow, props.columns, adapter.editability, adapter.caps)
      : { canMutate: adapter.caps.canInsert, reason: adapter.caps.lockedReason }

  return {
    guard: getCellEditGuard({
      colMeta: col,
      colDetail,
      origCell,
      effectiveText: eff.displayCell.kind === ValueKind.KindNull ? '' : eff.displayCell.text ?? '',
      isInsertRow: dRow.kind === 'insert',
      isRowDeleted: isDeleted,
      caps: adapter.caps,
      rowGuard,
    }),
    rowGuard,
    colDetail,
    origCell: origCell ?? { kind: ValueKind.KindNull },
    eff,
  }
}

function cellTooltip(dRow: DisplayRow, colIdx: number): string | undefined {
  if (!props.editAdapter) return undefined
  const info = getGuardForCell(dRow, colIdx)
  if (!info) return undefined
  if (!info.guard.editable && info.guard.reason) return info.guard.reason
  return undefined
}

const selectionBounds = computed(() => {
  if (!anchorCell.value || !focusCell.value) return null
  const maxC = props.columns.length - 1
  if (maxC < 0) return null
  const rA = rowIndexByKey.value.get(anchorCell.value.rowKey)
  const rF = rowIndexByKey.value.get(focusCell.value.rowKey)
  if (rA === undefined || rF === undefined) return null
  return {
    r1: Math.min(rA, rF),
    r2: Math.max(rA, rF),
    c1: Math.max(0, Math.min(maxC, Math.min(anchorCell.value.col, focusCell.value.col))),
    c2: Math.max(0, Math.min(maxC, Math.max(anchorCell.value.col, focusCell.value.col))),
  }
})

const singleSelectedCell = computed(() => {
  const b = selectionBounds.value
  if (!b || b.r1 !== b.r2 || b.c1 !== b.c2) return null
  const col = props.columns[b.c1]
  const dRow = displayRows.value[b.r1]
  if (!col || !dRow) return null
  const eff = getEffectiveCellView(dRow, b.c1)
  return { row: b.r1, colIdx: b.c1, column: col, cell: eff.displayCell, dRow, eff }
})

const selectedRowInfo = computed<GridSelectedRow | null>(() => {
  const b = selectionBounds.value
  if (!b) return null
  const dRow = displayRows.value[b.r1]
  if (!dRow) return null
  const isDeleted = isExistingRowDeleted(dRow)
  if (!props.editAdapter) {
    return {
      kind: dRow.kind,
      rowKey: dRow.rowKey,
      existingIdx: dRow.existingIdx,
      isDeleted: false,
      canMutate: false,
      mutateReason: '',
    }
  }
  if (dRow.kind === 'insert') {
    return {
      kind: 'insert',
      rowKey: dRow.rowKey,
      existingIdx: -1,
      isDeleted: false,
      canMutate: props.editAdapter.caps.canInsert,
      mutateReason: props.editAdapter.caps.lockedReason,
    }
  }
  const origRow = props.rows[dRow.existingIdx]
  const rg = getRowMutationGuard(origRow, props.columns, props.editAdapter.editability, props.editAdapter.caps)
  return {
    kind: 'existing',
    rowKey: dRow.rowKey,
    existingIdx: dRow.existingIdx,
    isDeleted,
    canMutate: rg.canMutate,
    mutateReason: rg.reason,
  }
})

watch(
  selectedRowInfo,
  (val) => {
    emit('selection-change', val)
  },
  { immediate: true },
)

function isCellSelected(r: number, c: number): boolean {
  const b = selectionBounds.value
  if (!b) return false
  return r >= b.r1 && r <= b.r2 && c >= b.c1 && c <= b.c2
}

function onCellClick(r: number, c: number, ev: MouseEvent) {
  ctxMenu.value = null
  const dRow = displayRows.value[r]
  if (!dRow) return
  if (ev.shiftKey && anchorCell.value && rowIndexByKey.value.has(anchorCell.value.rowKey)) {
    focusCell.value = { rowKey: dRow.rowKey, col: c }
  } else {
    anchorCell.value = { rowKey: dRow.rowKey, col: c }
    focusCell.value = { rowKey: dRow.rowKey, col: c }
  }
}

const isDrawerMode = computed(() => Boolean(props.editAdapter) && settings.gridEditSurface === 'drawer')
const isDrawerOpen = computed(() =>
  Boolean(props.editAdapter && isDrawerMode.value && gridEdit.isDrawerOpen(props.editAdapter.tabId)),
)

const singleSelectedCellKey = computed(() => {
  const s = singleSelectedCell.value
  if (!s) return ''
  const r = displayRows.value[s.row]
  return r ? `${r.rowKey}:${s.colIdx}` : ''
})

const drawerSelectedCell = computed<DrawerSelectedCell | null>(() => {
  if (!props.editAdapter || !singleSelectedCell.value) return null
  const { row, colIdx } = singleSelectedCell.value
  const dRow = displayRows.value[row]
  const col = props.columns[colIdx]
  if (!dRow || !col) return null
  const info = getGuardForCell(dRow, colIdx)
  if (!info) return null
  return {
    rowKey: dRow.rowKey,
    colIdx,
    rowIndex: dRow.existingIdx >= 0 ? props.rowNumberOffset + dRow.existingIdx : 0,
    rowLabel: dRow.label,
    column: col,
    cell: info.eff.displayCell,
    typeLabel: info.colDetail?.columnType || col.databaseType || col.kind,
    readOnlyReason: info.guard.reason,
    isModified: info.eff.isModified,
  }
})

function preferredEditSurface(): 'popover' | 'drawer' {
  return isDrawerMode.value ? 'drawer' : 'popover'
}

function seedDraftForCell(
  dRow: DisplayRow,
  col: ColumnMeta,
  info: NonNullable<ReturnType<typeof getGuardForCell>>,
): { value: NewCellValue; fromDraft: boolean } {
  if (dRow.kind === 'insert') {
    const existingVal = getOwnColValue(dRow.insertRow?.values, col.name)
    return existingVal
      ? { value: { mode: existingVal.mode, text: existingVal.text }, fromDraft: true }
      : { value: { mode: CellInputMode.CellInputDefault }, fromDraft: false }
  }
  const existingUpd = getOwnColValue(activeDraft.value?.updates[dRow.existingIdx], col.name)
  if (existingUpd) {
    return { value: { mode: existingUpd.mode, text: existingUpd.text }, fromDraft: true }
  }
  if (info.origCell.kind === ValueKind.KindNull) {
    return { value: { mode: CellInputMode.CellInputNull }, fromDraft: false }
  }
  return { value: { mode: CellInputMode.CellInputLiteral, text: info.origCell.text ?? '' }, fromDraft: false }
}

function sameNewCellValue(a?: NewCellValue, b?: NewCellValue): boolean {
  if (!a || !b) return false
  if (a.mode !== b.mode) return false
  if (a.mode === CellInputMode.CellInputLiteral) {
    return (a.text ?? '') === (b.text ?? '')
  }
  return true
}

function syncDrawerToCell(
  displayRowIdx: number,
  colIdx: number,
  opts?: { focus?: boolean; openDrawer?: boolean; preserveUnchangedTouched?: boolean },
) {
  if (!props.editAdapter) return
  const tabId = props.editAdapter.tabId
  if (opts?.openDrawer) {
    gridEdit.setDrawerOpen(tabId, true)
  }
  if (!gridEdit.isDrawerOpen(tabId)) return

  const dRow = displayRows.value[displayRowIdx]
  const col = props.columns[colIdx]
  const info = dRow && col ? getGuardForCell(dRow, colIdx) : null
  if (!dRow || !col || !info || !info.guard.editable || hideDraftOverlay.value || gridEdit.isDraftLocked(tabId)) {
    if (gridEdit.activeEditor?.tabId === tabId && gridEdit.activeEditor.surface === 'drawer') {
      gridEdit.closeCellEditor(tabId)
    }
    return
  }

  const nextSeed = seedDraftForCell(dRow, col, info)
  const existingEd = gridEdit.activeEditor
  const isSameCellTouched = Boolean(
    existingEd &&
      existingEd.tabId === tabId &&
      existingEd.surface === 'drawer' &&
      existingEd.rowKey === dRow.rowKey &&
      existingEd.colIdx === colIdx &&
      existingEd.touched,
  )
  if (isSameCellTouched && existingEd) {
    if (opts?.focus) {
      gridEdit.setActiveEditorSurface('drawer', { focus: true })
      return
    }
    if (
      opts?.preserveUnchangedTouched &&
      sameNewCellValue(existingEd.initialDraftValue, nextSeed.value) &&
      Boolean(existingEd.initialSeedFromDraft) === nextSeed.fromDraft
    ) {
      if (existingEd.rowLabel !== dRow.label) {
        existingEd.rowLabel = dRow.label
        existingEd.title = `${dRow.label} · ${col.name}`
      }
      return
    }
  }

  gridEdit.openCellEditor(
    {
      tabId,
      rowKey: dRow.rowKey,
      colIdx,
      isInsertRow: dRow.kind === 'insert',
      existingRowIdx: dRow.existingIdx,
      colName: col.name,
      column: col,
      origCell: info.origCell,
      rowIndex: dRow.existingIdx >= 0 ? props.rowNumberOffset + dRow.existingIdx : 0,
      rowLabel: dRow.label,
      title: `${dRow.label} · ${col.name}`,
      typeLabel: info.colDetail?.columnType || col.databaseType || col.kind,
      surface: 'drawer',
      draftValue: nextSeed.value,
      initialSeedFromDraft: nextSeed.fromDraft,
      allowNull: info.guard.allowNull,
      allowDefault: info.guard.allowDefault,
      isMultiline: info.guard.isMultiline,
      isJson: info.guard.isJson,
    },
    { focus: Boolean(opts?.focus) },
  )
}

function commitDrawerIfDifferentCell(targetRowKey?: string, targetColIdx?: number) {
  if (!props.editAdapter) return
  const tabId = props.editAdapter.tabId
  const ed = gridEdit.activeEditor
  if (!ed || ed.tabId !== tabId || ed.surface !== 'drawer') return
  if (targetRowKey !== undefined && ed.rowKey === targetRowKey && ed.colIdx === targetColIdx) return
  if (ed.touched && !hideDraftOverlay.value && rowIndexByKey.value.has(ed.rowKey) && !gridEdit.isDraftLocked(tabId)) {
    gridEdit.commitActiveEditor(tabId)
  } else {
    gridEdit.closeCellEditor(tabId)
  }
}

function isAnchorVisibleInViewport(anchorEl: HTMLElement | null): boolean {
  if (!anchorEl) return false
  const container = scrollContainerRef.value
  if (!container) return true
  const rect = anchorEl.getBoundingClientRect()
  const cRect = container.getBoundingClientRect()
  if (cRect.width > 0 && cRect.height > 0 && (rect.width > 0 || rect.height > 0)) {
    if (
      rect.bottom < cRect.top + 2 ||
      rect.top > cRect.bottom - 2 ||
      rect.right < cRect.left + 2 ||
      rect.left > cRect.right - 2
    ) {
      return false
    }
  }
  return true
}

// Keep right drawer state & active buffer seamlessly synchronized when switching edit surface preference
watch(
  () => settings.gridEditSurface,
  async (surface, oldSurface) => {
    if (!props.editAdapter) return
    const tabId = props.editAdapter.tabId
    if (surface === 'drawer') {
      if (!gridEdit.hasDrawerPreference(tabId) || oldSurface === 'popover') {
        gridEdit.setDrawerOpen(tabId, true)
      }
      if (gridEdit.activeEditor?.tabId === tabId && gridEdit.activeEditor.surface === 'popover') {
        gridEdit.setActiveEditorSurface('drawer', { focus: false })
        return
      }
      if (props.active && gridEdit.isDrawerOpen(tabId) && singleSelectedCell.value) {
        syncDrawerToCell(singleSelectedCell.value.row, singleSelectedCell.value.colIdx, { focus: false })
      }
    } else if (oldSurface === 'drawer') {
      const ed = gridEdit.activeEditor
      if (!ed || ed.tabId !== tabId || ed.surface !== 'drawer') return
      if (!ed.touched) {
        gridEdit.closeCellEditor(tabId)
        return
      }

      // Inactive tab: commit touched buffer directly to that tab's local draft instead of popping over the active tab
      if (!props.active) {
        if (rowIndexByKey.value.has(ed.rowKey) && !gridEdit.isDraftLocked(tabId)) {
          gridEdit.commitActiveEditor(tabId)
        } else {
          gridEdit.closeCellEditor(tabId)
        }
        return
      }

      // Active tab: if anchor is already visible, transition immediately without scrolling or async race
      if (isAnchorVisibleInViewport(getPopoverAnchorEl(ed.rowKey, ed.colIdx))) {
        gridEdit.setActiveEditorSurface('popover')
        return
      }

      // Anchor is unmounted or outside viewport: scroll it back into view first so CellPopoverEditor does not close & drop edits
      const rowIdx = rowIndexByKey.value.get(ed.rowKey)
      if (rowIdx !== undefined) {
        rowVirtualizer.value.scrollToIndex(rowIdx, { align: 'center' })
        colVirtualizer.value.scrollToIndex(ed.colIdx, { align: 'center' })
        await nextTick()
        await nextTick()
      }

      if (settings.gridEditSurface !== 'popover') return
      const latest = gridEdit.activeEditor
      if (
        !latest ||
        latest.tabId !== tabId ||
        latest.surface !== 'drawer' ||
        latest.rowKey !== ed.rowKey ||
        latest.colIdx !== ed.colIdx
      ) {
        return
      }
      if (!latest.touched) {
        gridEdit.closeCellEditor(tabId)
        return
      }

      if (props.active && isAnchorVisibleInViewport(getPopoverAnchorEl(latest.rowKey, latest.colIdx))) {
        gridEdit.setActiveEditorSurface('popover')
      } else {
        // Fallback to modal editor if anchor cell is still unmounted/offscreen so unapplied input is never lost
        gridEdit.setActiveEditorSurface('modal', { focus: false })
      }
    }
  },
  { immediate: true },
)

// Live-sync drawer content when single-cell selection moves or drawer toggles open (without stealing grid focus)
watch([singleSelectedCellKey, isDrawerOpen, () => props.active], () => {
  if (!props.editAdapter || !isDrawerMode.value || !isDrawerOpen.value || !props.active) return
  const tabId = props.editAdapter.tabId
  if (gridEdit.activeEditor?.tabId === tabId && gridEdit.activeEditor.surface === 'modal') return

  const sel = singleSelectedCell.value
  if (!sel) {
    commitDrawerIfDifferentCell()
    return
  }
  const dRow = displayRows.value[sel.row]
  if (!dRow) {
    commitDrawerIfDifferentCell()
    return
  }
  const ed = gridEdit.activeEditor
  if (ed && ed.tabId === tabId && ed.surface === 'drawer' && ed.rowKey === dRow.rowKey && ed.colIdx === sel.colIdx) {
    return
  }
  commitDrawerIfDifferentCell(dRow.rowKey, sel.colIdx)
  syncDrawerToCell(sel.row, sel.colIdx, { focus: false })
})

// Re-sync open drawer on external draft mutations (Undo/Redo/context menu), row refreshes, or capability locks
watch(
  [() => activeDraft.value?.draftVersion ?? 0, () => props.rows, () => props.editAdapter?.caps, hideDraftOverlay],
  ([, rows], [, prevRows]) => {
    if (!props.editAdapter || !isDrawerMode.value || !isDrawerOpen.value || !props.active) return
    const tabId = props.editAdapter.tabId
    if (gridEdit.activeEditor?.tabId === tabId && gridEdit.activeEditor.surface === 'modal') return
    if (singleSelectedCell.value) {
      syncDrawerToCell(singleSelectedCell.value.row, singleSelectedCell.value.colIdx, {
        focus: false,
        preserveUnchangedTouched: rows === prevRows,
      })
    } else if (gridEdit.activeEditor?.tabId === tabId && gridEdit.activeEditor.surface === 'drawer') {
      gridEdit.closeCellEditor(tabId)
    }
  },
)

watch(
  () => gridEdit.activeEditor?.surface ?? null,
  (surface, prevSurface) => {
    if (
      prevSurface === 'modal' &&
      surface === null &&
      props.editAdapter &&
      isDrawerMode.value &&
      isDrawerOpen.value &&
      props.active &&
      singleSelectedCell.value
    ) {
      syncDrawerToCell(singleSelectedCell.value.row, singleSelectedCell.value.colIdx, { focus: false })
    }
  },
)

function openCellEditorOrInspect(displayRowIdx: number, colIdx: number, surface: 'popover' | 'drawer' | 'modal') {
  const dRow = displayRows.value[displayRowIdx]
  const col = props.columns[colIdx]
  if (!dRow || !col) return

  // Read-only QueryTabView path: emit inspect unchanged
  if (!props.editAdapter) {
    emit('inspect', { column: col, cell: cellAt(displayRowIdx, colIdx), rowIndex: dRow.existingIdx + props.rowNumberOffset })
    return
  }

  const tabId = props.editAdapter.tabId
  if (surface === 'drawer') {
    commitDrawerIfDifferentCell(dRow.rowKey, colIdx)
    syncDrawerToCell(displayRowIdx, colIdx, { openDrawer: true, focus: true })
    return
  }

  const info = getGuardForCell(dRow, colIdx)
  if (!info) return

  if (!info.guard.editable) {
    commitDrawerIfDifferentCell(dRow.rowKey, colIdx)
    uiStore.inspectCell(
      col,
      info.eff.displayCell,
      dRow.existingIdx >= 0 ? props.rowNumberOffset + dRow.existingIdx : 0,
      {
        readOnlyReason: info.guard.reason,
        rowLabel: dRow.label,
      },
    )
    return
  }

  const existingEd = gridEdit.activeEditor
  if (
    surface === 'modal' &&
    existingEd &&
    existingEd.tabId === tabId &&
    existingEd.rowKey === dRow.rowKey &&
    existingEd.colIdx === colIdx &&
    !hideDraftOverlay.value &&
    !gridEdit.isDraftLocked(tabId)
  ) {
    gridEdit.setActiveEditorSurface('modal', { focus: true })
    return
  }

  commitDrawerIfDifferentCell(dRow.rowKey, colIdx)

  // Seed shared NewCellValue buffer from existing draft first, else untouched raw original cell!
  const seed = seedDraftForCell(dRow, col, info)

  gridEdit.openCellEditor(
    {
      tabId,
      rowKey: dRow.rowKey,
      colIdx,
      isInsertRow: dRow.kind === 'insert',
      existingRowIdx: dRow.existingIdx,
      colName: col.name,
      column: col,
      origCell: info.origCell,
      rowIndex: dRow.existingIdx >= 0 ? props.rowNumberOffset + dRow.existingIdx : 0,
      rowLabel: dRow.label,
      title: `${dRow.label} · ${col.name}`,
      typeLabel: info.colDetail?.columnType || col.databaseType || col.kind,
      surface,
      draftValue: seed.value,
      initialSeedFromDraft: seed.fromDraft,
      allowNull: info.guard.allowNull,
      allowDefault: info.guard.allowDefault,
      isMultiline: info.guard.isMultiline,
      isJson: info.guard.isJson,
    },
    { focus: true },
  )
}

function onCellDblClick(r: number, c: number) {
  const dRow = displayRows.value[r]
  if (!dRow) return
  anchorCell.value = { rowKey: dRow.rowKey, col: c }
  focusCell.value = { rowKey: dRow.rowKey, col: c }
  openCellEditorOrInspect(r, c, preferredEditSurface())
}

function onCellContextMenu(r: number, c: number, ev: MouseEvent) {
  if (!props.editAdapter || hideDraftOverlay.value) return
  const dRow = displayRows.value[r]
  if (!dRow) return
  ev.preventDefault()
  anchorCell.value = { rowKey: dRow.rowKey, col: c }
  focusCell.value = { rowKey: dRow.rowKey, col: c }
  const menuW = 200
  const menuH = 260
  const vw = window.innerWidth || 1280
  const vh = window.innerHeight || 720
  ctxMenu.value = {
    x: Math.max(8, Math.min(ev.clientX, vw - menuW - 8)),
    y: Math.max(8, Math.min(ev.clientY, vh - menuH - 8)),
    displayRowIdx: r,
    colIdx: c,
  }
}

function getPopoverAnchorEl(rowKey: string, colIdx: number): HTMLElement | null {
  if (!scrollContainerRef.value) return null
  const safeKey = typeof CSS !== 'undefined' && typeof CSS.escape === 'function' ? CSS.escape(rowKey) : rowKey
  return scrollContainerRef.value.querySelector<HTMLElement>(
    `[data-row-key="${safeKey}"][data-cell-col="${colIdx}"]`,
  )
}

function restoreGridFocus() {
  if (!uiStore.hasOpenModal && (!gridEdit.activeEditor || gridEdit.activeEditor.surface === 'drawer')) {
    gridRootRef.value?.focus()
  }
}

async function onEditorApplied(moveDir?: 'next' | 'prev', surface: 'popover' | 'drawer' = 'popover') {
  if (!moveDir || !props.editAdapter) {
    if (surface === 'drawer' && isDrawerOpen.value && singleSelectedCell.value) {
      syncDrawerToCell(singleSelectedCell.value.row, singleSelectedCell.value.colIdx, { focus: false })
    }
    await nextTick()
    restoreGridFocus()
    return
  }
  const b = selectionBounds.value
  if (!b) {
    await nextTick()
    restoreGridFocus()
    return
  }
  const dRow = displayRows.value[b.r1]
  if (!dRow) {
    await nextTick()
    restoreGridFocus()
    return
  }

  const step = moveDir === 'next' ? 1 : -1
  for (let c = b.c1 + step; c >= 0 && c < props.columns.length; c += step) {
    const info = getGuardForCell(dRow, c)
    if (info?.guard.editable) {
      anchorCell.value = { rowKey: dRow.rowKey, col: c }
      focusCell.value = { rowKey: dRow.rowKey, col: c }
      colVirtualizer.value.scrollToIndex(c, { align: 'auto' })
      await nextTick()
      openCellEditorOrInspect(b.r1, c, surface)
      return
    }
  }
  if (surface === 'drawer' && isDrawerOpen.value && singleSelectedCell.value) {
    syncDrawerToCell(singleSelectedCell.value.row, singleSelectedCell.value.colIdx, { focus: false })
  }
  await nextTick()
  restoreGridFocus()
}

function onPopoverApplied(moveDir?: 'next' | 'prev') {
  void onEditorApplied(moveDir, 'popover')
}

async function onDrawerApplied(moveDir?: 'next' | 'prev', opts?: { restoreFocus?: boolean }) {
  if (moveDir) {
    await onEditorApplied(moveDir, 'drawer')
    return
  }
  if (isDrawerOpen.value && singleSelectedCell.value) {
    syncDrawerToCell(singleSelectedCell.value.row, singleSelectedCell.value.colIdx, { focus: false })
  }
  if (opts?.restoreFocus) {
    await nextTick()
    restoreGridFocus()
  }
}

async function onDrawerRevertInput() {
  if (!props.editAdapter) return
  if (!gridEdit.revertActiveEditor(props.editAdapter.tabId)) {
    gridEdit.closeCellEditor(props.editAdapter.tabId)
    if (isDrawerOpen.value && singleSelectedCell.value) {
      syncDrawerToCell(singleSelectedCell.value.row, singleSelectedCell.value.colIdx, { focus: false })
    }
  }
  await nextTick()
  restoreGridFocus()
}

function onDrawerRevertCellDraft() {
  if (!props.editAdapter || !singleSelectedCell.value) return
  const dRow = displayRows.value[singleSelectedCell.value.row]
  const col = props.columns[singleSelectedCell.value.colIdx]
  if (!dRow || dRow.kind !== 'existing' || !col) return
  gridEdit.revertExistingCell(props.editAdapter.tabId, dRow.existingIdx, col.name)
}

async function onDrawerClose() {
  if (!props.editAdapter) return
  gridEdit.setDrawerOpen(props.editAdapter.tabId, false)
  gridEdit.closeCellEditor(props.editAdapter.tabId)
  await nextTick()
  restoreGridFocus()
}

function onDrawerExpandReadonly() {
  const sc = drawerSelectedCell.value
  if (!sc) return
  uiStore.inspectCell(sc.column, sc.cell, sc.rowIndex, {
    readOnlyReason: sc.readOnlyReason,
    rowLabel: sc.rowLabel,
  })
}

function closeCtxMenu() {
  ctxMenu.value = null
}

function onDocMousedown(ev: MouseEvent) {
  if (!ctxMenu.value) return
  const target = ev.target as HTMLElement | null
  if (target?.closest('[data-testid="grid-cell-context-menu"]')) return
  ctxMenu.value = null
}

if (typeof document !== 'undefined') {
  document.addEventListener('mousedown', onDocMousedown, true)
}

onBeforeUnmount(() => {
  if (typeof document !== 'undefined') {
    document.removeEventListener('mousedown', onDocMousedown, true)
  }
})

// Column drag resize (up to 960px) using shared useDragResize composable
function startColumnResize(colIdx: number, ev: MouseEvent) {
  ev.stopPropagation()
  const startWidth = colWidths.value[colIdx] ?? 160
  startDrag(ev, {
    axis: 'x',
    onMove: (delta) => {
      const next = Math.max(64, Math.min(960, startWidth + delta))
      colWidths.value = { ...colWidths.value, [colIdx]: next }
    },
  })
}

function autoFitColumn(colIdx: number) {
  const col = props.columns[colIdx]
  if (!col) return
  const fit = estimateColumnWidth(col, props.rows, colIdx, { autoFit: true })
  colWidths.value = { ...colWidths.value, [colIdx]: fit }
}

// Live selection summary stats (safe for non-overflow numbers; never mutates display text!)
const selectionStats = computed(() => {
  const b = selectionBounds.value
  if (!b) return null
  let count = 0
  let nonNull = 0
  let numericCount = 0
  let numericSum = 0
  let hasPrecisionWarning = false

  for (let r = b.r1; r <= b.r2; r++) {
    for (let c = b.c1; c <= b.c2; c++) {
      count++
      const cell = cellAt(r, c)
      if (!cell || cell.kind === ValueKind.KindNull) continue
      nonNull++
      if (isNumericKind(cell.kind) && cell.text) {
        if (cell.kind === ValueKind.KindBigInt || cell.kind === ValueKind.KindDecimal) {
          if (cell.text.replace(/[-.]/g, '').length > 15) {
            hasPrecisionWarning = true
            continue
          }
        }
        const n = Number(cell.text)
        if (Number.isFinite(n)) {
          numericCount++
          numericSum += n
        }
      }
    }
  }
  return { count, nonNull, numericCount, numericSum, hasPrecisionWarning }
})

const copyMenuOpen = ref(false)

async function writeClipboardWithFidelity(
  text: string,
  baseLabel: string,
  cols: ColumnMeta[],
  rows: (CellValue[] | null)[],
  format: 'raw' | 'tsv' | 'csv' | 'json' | 'sql',
) {
  const ok = await copyToClipboard(text)
  copyMenuOpen.value = false
  if (!ok) return
  const caveat = formatExportCaveat(inspectExportFidelity(cols, rows), format)
  emit('copied', {
    kind: caveat ? 'warning' : 'success',
    message: baseLabel,
    detail: caveat,
  })
}

function getTargetRowsAndCols(): {
  cols: ColumnMeta[]
  rows: (CellValue[] | null)[]
  insertOmitMask: boolean[][]
  insertForceStringMask: boolean[][]
  fidelityRows: (CellValue[] | null)[]
} {
  const b = selectionBounds.value
  const useAll = !b || (b.r1 === b.r2 && b.c1 === b.c2 && displayRows.value.length > 1)
  const c1 = useAll ? 0 : b.c1
  const c2 = useAll ? props.columns.length - 1 : b.c2
  const r1 = useAll ? 0 : b.r1
  const r2 = useAll ? displayRows.value.length - 1 : b.r2

  const cols = props.columns.slice(c1, c2 + 1)
  const rows: CellValue[][] = []
  const insertOmitMask: boolean[][] = []
  const insertForceStringMask: boolean[][] = []
  const fidelityRows: CellValue[][] = []

  for (let r = r1; r <= r2; r++) {
    const dRow = displayRows.value[r]
    const slice: CellValue[] = []
    const omitRow: boolean[] = []
    const forceStrRow: boolean[] = []
    const fidRow: CellValue[] = []
    for (let c = c1; c <= c2; c++) {
      if (!dRow) {
        slice.push({ kind: ValueKind.KindNull })
        omitRow.push(false)
        forceStrRow.push(false)
        fidRow.push({ kind: ValueKind.KindNull })
        continue
      }
      const eff = getEffectiveCellView(dRow, c)
      const colMeta = props.columns[c]
      const colDetail =
        props.editAdapter && colMeta ? lookupColumnDetail(props.editAdapter.caps.columnMap, colMeta.name) : undefined
      const shouldOmitInsertCol =
        dRow.kind === 'insert'
          ? eff.isDefaultPlaceholder || Boolean(eff.nonInsertableLabel)
          : Boolean(colDetail?.generatedKind) || colDetail?.identityKind?.toLowerCase() === 'always'
      const isUserDraftLiteral = eff.override?.mode === CellInputMode.CellInputLiteral
      slice.push(eff.displayCell)
      omitRow.push(shouldOmitInsertCol)
      forceStrRow.push(isUserDraftLiteral)
      // Do not count omitted DEFAULT / generated placeholders as SQL NULL in fidelity caveats.
      fidRow.push(shouldOmitInsertCol ? { kind: ValueKind.KindString, text: 'DEFAULT' } : eff.displayCell)
    }
    rows.push(slice)
    insertOmitMask.push(omitRow)
    insertForceStringMask.push(forceStrRow)
    fidelityRows.push(fidRow)
  }
  return { cols, rows, insertOmitMask, insertForceStringMask, fidelityRows }
}

function copySelectedCell() {
  const b = selectionBounds.value
  if (!b) return
  const selCols = props.columns.slice(b.c1, b.c2 + 1)
  const selRows: (CellValue[] | null)[] = []
  const lines: string[] = []
  for (let r = b.r1; r <= b.r2; r++) {
    const dRow = displayRows.value[r]
    const rowSlice: CellValue[] = []
    const vals: string[] = []
    for (let c = b.c1; c <= b.c2; c++) {
      if (!dRow) {
        rowSlice.push({ kind: ValueKind.KindNull })
        vals.push('NULL')
        continue
      }
      const eff = getEffectiveCellView(dRow, c)
      if (eff.isDefaultPlaceholder) {
        rowSlice.push({ kind: ValueKind.KindString, text: 'DEFAULT' })
        vals.push('DEFAULT')
      } else if (eff.nonInsertableLabel) {
        rowSlice.push({ kind: ValueKind.KindString, text: '' })
        vals.push('')
      } else {
        rowSlice.push(eff.displayCell)
        vals.push(cellToPlainText(eff.displayCell))
      }
    }
    selRows.push(rowSlice)
    lines.push(vals.join('\t'))
  }
  void writeClipboardWithFidelity(lines.join('\n'), t('wb.grid.copiedCells'), selCols, selRows, 'raw')
}

function copyAsTSV() {
  const { cols, rows } = getTargetRowsAndCols()
  void writeClipboardWithFidelity(rowsToTSV(cols, rows), t('wb.grid.copiedTsv'), cols, rows, 'tsv')
}

function copyAsCSV() {
  const { cols, rows } = getTargetRowsAndCols()
  void writeClipboardWithFidelity(rowsToCSV(cols, rows), t('wb.grid.copiedCsv'), cols, rows, 'csv')
}

function copyAsJSON() {
  const { cols, rows } = getTargetRowsAndCols()
  void writeClipboardWithFidelity(rowsToJSON(cols, rows), t('wb.grid.copiedJson'), cols, rows, 'json')
}

function copyAsInsert() {
  if (!canCopyInsert.value) return
  const { cols, rows, insertOmitMask, insertForceStringMask, fidelityRows } = getTargetRowsAndCols()
  void writeClipboardWithFidelity(
    rowsToInsertSQL(props.tableTarget, cols, rows, props.dialect, {
      omitMask: insertOmitMask,
      forceStringMask: insertForceStringMask,
    }),
    t('wb.grid.copiedInsert'),
    cols,
    fidelityRows,
    'sql',
  )
}

function inspectSelectedCell() {
  const b = selectionBounds.value
  if (!b) return
  openCellEditorOrInspect(b.r1, b.c1, 'modal')
}

function applyNullToCell(displayRowIdx: number, colIdx: number) {
  if (!props.editAdapter) return
  const dRow = displayRows.value[displayRowIdx]
  const col = props.columns[colIdx]
  if (!dRow || !col) return
  const info = getGuardForCell(dRow, colIdx)
  if (!info || !info.guard.editable) {
    uiStore.notify('warning', t('wb.grid.cannotSetNull'), info?.guard.reason || t('wb.grid.cellNotEditable'))
    return
  }
  if (!info.guard.allowNull) {
    uiStore.notify('warning', t('wb.grid.cannotSetNull'), t('wb.grid.columnNotNull', { column: col.name }))
    return
  }
  if (dRow.kind === 'insert') {
    gridEdit.setInsertCell(props.editAdapter.tabId, dRow.rowKey, col.name, { mode: CellInputMode.CellInputNull })
  } else {
    gridEdit.setExistingCell(
      props.editAdapter.tabId,
      dRow.existingIdx,
      col.name,
      info.origCell,
      { mode: CellInputMode.CellInputNull },
      dRow.rowKey,
    )
  }
}

function applyDefaultToCell(displayRowIdx: number, colIdx: number) {
  if (!props.editAdapter) return
  const dRow = displayRows.value[displayRowIdx]
  const col = props.columns[colIdx]
  if (!dRow || !col || dRow.kind !== 'insert') return
  const info = getGuardForCell(dRow, colIdx)
  if (!info?.guard.editable || !info.guard.allowDefault) return
  gridEdit.setInsertCell(props.editAdapter.tabId, dRow.rowKey, col.name, { mode: CellInputMode.CellInputDefault })
}

function onGridKeydown(ev: KeyboardEvent) {
  const target = ev.target as HTMLElement | null
  if (target && (target.tagName === 'INPUT' || target.tagName === 'TEXTAREA')) return

  if ((ev.ctrlKey || ev.metaKey) && !ev.shiftKey && ev.key.toLowerCase() === 'c' && selectionBounds.value) {
    ev.preventDefault()
    copySelectedCell()
    return
  }

  if ((ev.ctrlKey || ev.metaKey) && ev.shiftKey && ev.key.toLowerCase() === 'n' && singleSelectedCell.value && props.editAdapter) {
    ev.preventDefault()
    applyNullToCell(singleSelectedCell.value.row, singleSelectedCell.value.colIdx)
    return
  }

  if (ev.key === ' ' && singleSelectedCell.value) {
    ev.preventDefault()
    openCellEditorOrInspect(singleSelectedCell.value.row, singleSelectedCell.value.colIdx, 'modal')
    return
  }

  if ((ev.key === 'Enter' || ev.key === 'F2') && singleSelectedCell.value) {
    ev.preventDefault()
    openCellEditorOrInspect(singleSelectedCell.value.row, singleSelectedCell.value.colIdx, preferredEditSurface())
    return
  }

  if (
    singleSelectedCell.value &&
    !ev.ctrlKey &&
    !ev.metaKey &&
    !ev.altKey &&
    (ev.key === 'ArrowUp' || ev.key === 'ArrowDown' || ev.key === 'ArrowLeft' || ev.key === 'ArrowRight')
  ) {
    ev.preventDefault()
    let nextR = singleSelectedCell.value.row
    let nextC = singleSelectedCell.value.colIdx
    if (ev.key === 'ArrowUp') nextR = Math.max(0, nextR - 1)
    else if (ev.key === 'ArrowDown') nextR = Math.min(displayRows.value.length - 1, nextR + 1)
    else if (ev.key === 'ArrowLeft') nextC = Math.max(0, nextC - 1)
    else if (ev.key === 'ArrowRight') nextC = Math.min(props.columns.length - 1, nextC + 1)
    const nextRow = displayRows.value[nextR]
    if (!nextRow) return
    anchorCell.value = { rowKey: nextRow.rowKey, col: nextC }
    focusCell.value = { rowKey: nextRow.rowKey, col: nextC }
    rowVirtualizer.value.scrollToIndex(nextR, { align: 'auto' })
    colVirtualizer.value.scrollToIndex(nextC, { align: 'auto' })
  }
}

const ctxMenuInfo = computed(() => {
  if (!ctxMenu.value || !props.editAdapter) return null
  const dRow = displayRows.value[ctxMenu.value.displayRowIdx]
  const col = props.columns[ctxMenu.value.colIdx]
  if (!dRow || !col) return null
  const info = getGuardForCell(dRow, ctxMenu.value.colIdx)
  if (!info) return null
  const tabId = props.editAdapter.tabId
  const hasRowDraft =
    dRow.kind === 'existing' &&
    (Boolean(activeDraft.value?.updates[dRow.existingIdx] && Object.keys(activeDraft.value.updates[dRow.existingIdx]).length > 0) ||
      isExistingRowDeleted(dRow))
  return {
    tabId,
    dRow,
    col,
    colIdx: ctxMenu.value.colIdx,
    displayRowIdx: ctxMenu.value.displayRowIdx,
    guard: info.guard,
    rowGuard: info.rowGuard,
    eff: info.eff,
    isDeleted: isExistingRowDeleted(dRow),
    hasRowDraft,
  }
})

function singleCellLengthLabel(cell: CellValue): string {
  if (cell.kind === ValueKind.KindNull) return 'NULL'
  if (cell.kind === ValueKind.KindBinary) return formatBytes(cell.byteLength)
  const base = t('wb.valueInspector.charCount', { count: (cell.text ?? '').length })
  return cell.truncated ? t('wb.grid.truncatedSuffix', { base }) : base
}

async function scrollToRowKey(rowKey: string) {
  const idx = rowIndexByKey.value.get(rowKey)
  if (idx === undefined) return
  rowVirtualizer.value.scrollToIndex(idx, { align: 'center' })
  anchorCell.value = { rowKey, col: 0 }
  focusCell.value = { rowKey, col: 0 }
  await nextTick()
}

async function focusAndEditCell(rowKey: string, colIdx: number) {
  const idx = rowIndexByKey.value.get(rowKey)
  if (idx === undefined || colIdx < 0 || colIdx >= props.columns.length) return
  rowVirtualizer.value.scrollToIndex(idx, { align: 'auto' })
  colVirtualizer.value.scrollToIndex(colIdx, { align: 'auto' })
  anchorCell.value = { rowKey, col: colIdx }
  focusCell.value = { rowKey, col: colIdx }
  await nextTick()
  openCellEditorOrInspect(idx, colIdx, preferredEditSurface())
}

defineExpose({
  scrollToRowKey,
  focusAndEditCell,
  selectedRowInfo,
})
</script>

<template>
  <div class="flex flex-1 min-h-0 min-w-0 overflow-hidden">
    <div
      ref="gridRootRef"
      data-testid="data-grid-root"
      class="flex flex-col flex-1 min-w-0 min-h-0 overflow-hidden select-none"
      tabindex="0"
      @keydown="onGridKeydown"
    >
    <!-- Virtual Scrollable Grid Viewport (row + column virtualization) -->
    <div ref="scrollContainerRef" class="flex-1 min-h-0 overflow-auto relative bg-canvas" @scroll="onViewportScroll">
      <div v-if="columns.length === 0 && !loading" class="h-full flex items-center justify-center text-xs text-ink-muted">
        {{ t('wb.grid.noColumns') }}
      </div>

      <div v-else :style="{ width: `${totalWidth}px`, minWidth: '100%' }">
        <!-- Sticky Column Header -->
        <div
          class="sticky top-0 z-20 relative border-b border-border bg-surface"
          :style="{ height: `${HEADER_HEIGHT}px` }"
        >
          <!-- Sticky Left Row-Number Header -->
          <div
            class="sticky left-0 z-30 h-full flex items-center justify-center text-xs font-mono-tabular border-r border-border bg-surface text-ink-faint"
            :style="{ width: `${ROW_NUM_WIDTH}px` }"
          >
            #
          </div>

          <div
            v-for="vCol in virtualCols"
            :key="`${columns[vCol.index]?.name}-${vCol.index}`"
            :data-col-idx="vCol.index"
            class="absolute top-0 bottom-0 left-0 flex flex-col justify-center px-2.5 border-r border-border bg-surface group"
            :class="sortable ? 'cursor-pointer hover:bg-subtle' : ''"
            :style="{
              width: `${vCol.size}px`,
              transform: `translateX(${vCol.start}px)`,
            }"
            @click="sortable && columns[vCol.index] && emit('sort', columns[vCol.index].name)"
          >
            <template v-if="columns[vCol.index]">
              <div class="flex items-center gap-1 min-w-0">
                <KeyRound
                  v-if="columns[vCol.index].isPrimaryKey"
                  class="w-3.5 h-3.5 shrink-0 text-warning"
                  :title="t('wb.grid.primaryKeyTitle')"
                />
                <span
                  class="font-medium truncate leading-snug text-ink"
                  style="font-size: var(--grid-header-font-size)"
                  :title="columns[vCol.index].name"
                >
                  {{ columns[vCol.index].name }}
                </span>
                <span v-if="sortable && sortColumn === columns[vCol.index].name" class="ml-auto shrink-0 text-accent">
                  <ArrowUp v-if="sortDir === 'asc'" class="w-3.5 h-3.5" />
                  <ArrowDown v-else-if="sortDir === 'desc'" class="w-3.5 h-3.5" />
                </span>
              </div>
              <div
                class="font-mono-tabular truncate leading-tight mt-0.5 text-ink-faint"
                style="font-size: var(--grid-type-font-size)"
              >
                {{ columns[vCol.index].databaseType || columns[vCol.index].kind }}
              </div>

              <!-- Column Resize & Double-Click Auto-Fit Handle -->
              <div
                class="absolute top-0 right-0 bottom-0 w-1.5 cursor-col-resize hover:bg-accent opacity-0 group-hover:opacity-60 transition-opacity"
                :title="t('wb.grid.resizeColTitle')"
                @mousedown="startColumnResize(vCol.index, $event)"
                @dblclick.stop="autoFitColumn(vCol.index)"
                @click.stop
              />
            </template>
          </div>
        </div>

        <!-- Empty Rows Hint (only when both existing rows AND draft insert rows are empty!) -->
        <div v-if="displayRows.length === 0 && !loading" class="py-12 text-center text-sm text-ink-muted">
          {{ t('wb.grid.zeroRows') }}
        </div>

        <!-- Virtualized Rows Container (strictly single-line rows, virtualized columns) -->
        <div v-else class="relative" :style="{ height: `${totalHeight}px` }">
          <template v-for="vRow in virtualRows" :key="displayRows[vRow.index]?.rowKey ?? vRow.index">
            <div
              v-if="displayRows[vRow.index]"
              :data-row-key="displayRows[vRow.index].rowKey"
              :data-row-kind="displayRows[vRow.index].kind"
              :data-row-conflict="isRowConflicted(displayRows[vRow.index]) ? 'true' : undefined"
              :data-row-deleted="isExistingRowDeleted(displayRows[vRow.index]) ? 'true' : undefined"
              class="absolute left-0 right-0 border-b border-border"
              :class="[
                isRowConflicted(displayRows[vRow.index])
                  ? 'bg-danger-soft/65 ring-2 ring-inset ring-danger z-[5]'
                  : displayRows[vRow.index].kind === 'insert'
                    ? 'bg-success-soft/45 grid-row-insert'
                    : isExistingRowDeleted(displayRows[vRow.index])
                      ? 'bg-danger-soft/50 grid-row-delete'
                      : vRow.index % 2 === 1
                        ? 'bg-surface'
                        : 'bg-canvas',
              ]"
              :style="{
                height: `${rowHeight}px`,
                transform: `translateY(${vRow.start}px)`,
              }"
            >
              <!-- Sticky Left Row Number -->
              <div
                class="sticky left-0 z-10 h-full flex items-center justify-center gap-0.5 text-xs font-mono-tabular border-r border-border"
                :class="[
                  isRowConflicted(displayRows[vRow.index])
                    ? 'bg-danger-soft text-danger font-semibold'
                    : displayRows[vRow.index].kind === 'insert'
                      ? 'bg-success-soft/60 text-success font-semibold'
                      : isExistingRowDeleted(displayRows[vRow.index])
                        ? 'bg-danger-soft/60 text-danger font-semibold'
                        : 'bg-surface text-ink-faint',
                ]"
                :style="{ width: `${ROW_NUM_WIDTH}px` }"
              >
                <AlertTriangle v-if="isRowConflicted(displayRows[vRow.index])" class="w-3 h-3 shrink-0" />
                <span>
                  {{ isExistingRowDeleted(displayRows[vRow.index]) ? '✕' : displayRows[vRow.index].label }}
                </span>
              </div>

              <!-- Virtualized Data Cells -->
              <div
                v-for="vCol in virtualCols"
                :key="vCol.index"
                :data-row-key="displayRows[vRow.index].rowKey"
                :data-cell-col="vCol.index"
                :data-cell-modified="
                  getEffectiveCellView(displayRows[vRow.index], vCol.index).isModified &&
                  displayRows[vRow.index].kind === 'existing' &&
                  !isExistingRowDeleted(displayRows[vRow.index])
                    ? 'true'
                    : undefined
                "
                :title="cellTooltip(displayRows[vRow.index], vCol.index)"
                class="absolute top-0 bottom-0 left-0 flex items-center px-2.5 border-r border-border overflow-hidden whitespace-nowrap text-ink"
                :class="[
                  columns[vCol.index] && isNumericKind(columns[vCol.index].kind) ? 'justify-end font-mono-tabular' : '',
                  columns[vCol.index]?.kind === ValueKind.KindDateTime ? 'font-mono-tabular' : '',
                  getEffectiveCellView(displayRows[vRow.index], vCol.index).isModified &&
                  displayRows[vRow.index].kind === 'existing' &&
                  !isExistingRowDeleted(displayRows[vRow.index])
                    ? 'bg-warning-soft/55 grid-cell-modified'
                    : '',
                  isExistingRowDeleted(displayRows[vRow.index]) ? 'line-through opacity-75' : '',
                  isCellSelected(vRow.index, vCol.index) ? 'bg-selected ring-1 ring-inset ring-accent' : '',
                ]"
                :style="{
                  width: `${vCol.size}px`,
                  transform: `translateX(${vCol.start}px)`,
                  fontSize: 'var(--grid-font-size)',
                }"
                @click="onCellClick(vRow.index, vCol.index, $event)"
                @dblclick="onCellDblClick(vRow.index, vCol.index)"
                @contextmenu="onCellContextMenu(vRow.index, vCol.index, $event)"
              >
                <span
                  v-if="getEffectiveCellView(displayRows[vRow.index], vCol.index).nonInsertableLabel"
                  class="italic text-ink-faint text-xs truncate"
                >
                  {{ getEffectiveCellView(displayRows[vRow.index], vCol.index).nonInsertableLabel }}
                </span>
                <span
                  v-else-if="getEffectiveCellView(displayRows[vRow.index], vCol.index).isDefaultPlaceholder"
                  class="italic font-mono-tabular text-ink-faint text-xs truncate"
                >
                  {{
                    editAdapter &&
                    (lookupColumnDetail(editAdapter.caps.columnMap, columns[vCol.index]?.name ?? '')?.autoIncrement ||
                      lookupColumnDetail(editAdapter.caps.columnMap, columns[vCol.index]?.name ?? '')?.identityKind)
                      ? t('wb.grid.defaultAuto')
                      : 'DEFAULT'
                  }}
                </span>
                <CellText
                  v-else
                  :cell="getEffectiveCellView(displayRows[vRow.index], vCol.index).displayCell"
                  :show-whitespace="settings.showWhitespace"
                  :show-truncated-badge="true"
                />
              </div>
            </div>
          </template>
        </div>
      </div>
    </div>

    <!-- Mode C Anchored Cell Popover Editor (Browse Edit Mode Only) -->
    <CellPopoverEditor
      v-if="editAdapter"
      :tab-id="editAdapter.tabId"
      :get-anchor-el="getPopoverAnchorEl"
      :scroll-container="scrollContainerRef"
      @applied="onPopoverApplied"
    />

    <!-- Right-Click Cell Context Menu (Browse Edit Mode Only) -->
    <Teleport to="body">
      <div
        v-if="ctxMenu && ctxMenuInfo"
        data-testid="grid-cell-context-menu"
        class="fixed z-[48] w-52 rounded-lg border border-border-strong bg-elevated py-1 shadow-xl text-xs text-ink"
        :style="{ left: `${ctxMenu.x}px`, top: `${ctxMenu.y}px` }"
      >
        <button
          v-if="ctxMenuInfo.guard.editable"
          type="button"
          class="w-full text-left px-3 py-1.5 hover:bg-subtle cursor-pointer border-0 bg-transparent text-ink"
          @click="openCellEditorOrInspect(ctxMenuInfo.displayRowIdx, ctxMenuInfo.colIdx, preferredEditSurface()); closeCtxMenu()"
        >
          {{ t('wb.grid.ctxEditCell') }}
        </button>
        <button
          type="button"
          class="w-full text-left px-3 py-1.5 hover:bg-subtle cursor-pointer border-0 bg-transparent text-ink"
          @click="openCellEditorOrInspect(ctxMenuInfo.displayRowIdx, ctxMenuInfo.colIdx, 'modal'); closeCtxMenu()"
        >
          {{ ctxMenuInfo.guard.editable ? t('wb.grid.ctxEditModal') : t('wb.grid.ctxInspectModal') }}
        </button>
        <button
          v-if="ctxMenuInfo.guard.editable && ctxMenuInfo.guard.allowNull"
          type="button"
          class="w-full text-left px-3 py-1.5 hover:bg-subtle cursor-pointer border-0 bg-transparent text-ink"
          @click="applyNullToCell(ctxMenuInfo.displayRowIdx, ctxMenuInfo.colIdx); closeCtxMenu()"
        >
          {{ t('wb.grid.ctxSetNull') }}
        </button>
        <button
          v-if="ctxMenuInfo.guard.editable && ctxMenuInfo.guard.allowDefault"
          type="button"
          class="w-full text-left px-3 py-1.5 hover:bg-subtle cursor-pointer border-0 bg-transparent text-ink"
          @click="applyDefaultToCell(ctxMenuInfo.displayRowIdx, ctxMenuInfo.colIdx); closeCtxMenu()"
        >
          {{ t('wb.grid.ctxResetDefault') }}
        </button>
        <div
          v-if="ctxMenuInfo.dRow.kind === 'existing' && (ctxMenuInfo.eff.isModified || ctxMenuInfo.hasRowDraft)"
          class="my-1 border-t border-border"
        />
        <button
          v-if="ctxMenuInfo.dRow.kind === 'existing' && ctxMenuInfo.eff.isModified"
          type="button"
          class="w-full text-left px-3 py-1.5 hover:bg-subtle cursor-pointer border-0 bg-transparent text-ink"
          @click="gridEdit.revertExistingCell(ctxMenuInfo.tabId, ctxMenuInfo.dRow.existingIdx, ctxMenuInfo.col.name); closeCtxMenu()"
        >
          {{ t('wb.grid.ctxRevertCell') }}
        </button>
        <button
          v-if="ctxMenuInfo.dRow.kind === 'existing' && ctxMenuInfo.hasRowDraft"
          type="button"
          class="w-full text-left px-3 py-1.5 hover:bg-subtle cursor-pointer border-0 bg-transparent text-ink"
          @click="gridEdit.revertExistingRow(ctxMenuInfo.tabId, ctxMenuInfo.dRow.existingIdx); closeCtxMenu()"
        >
          {{ t('wb.grid.ctxRevertRow') }}
        </button>
        <div class="my-1 border-t border-border" />
        <button
          v-if="ctxMenuInfo.dRow.kind === 'insert' && editAdapter?.caps.canInsert"
          type="button"
          class="w-full text-left px-3 py-1.5 hover:bg-subtle cursor-pointer border-0 bg-transparent text-danger"
          @click="gridEdit.removeInsertRow(ctxMenuInfo.tabId, ctxMenuInfo.dRow.rowKey); closeCtxMenu()"
        >
          {{ t('wb.grid.ctxRemoveInsertRow') }}
        </button>
        <button
          v-else-if="ctxMenuInfo.dRow.kind === 'existing' && ctxMenuInfo.rowGuard.canMutate"
          type="button"
          class="w-full text-left px-3 py-1.5 hover:bg-subtle cursor-pointer border-0 bg-transparent"
          :class="ctxMenuInfo.isDeleted ? 'text-ink' : 'text-danger'"
          @click="gridEdit.toggleDeleteExistingRow(ctxMenuInfo.tabId, ctxMenuInfo.dRow.existingIdx, ctxMenuInfo.dRow.rowKey); closeCtxMenu()"
        >
          {{ ctxMenuInfo.isDeleted ? t('wb.grid.ctxUnmarkDelete') : t('wb.grid.ctxMarkDelete') }}
        </button>
        <button
          type="button"
          class="w-full text-left px-3 py-1.5 hover:bg-subtle cursor-pointer border-0 bg-transparent text-ink"
          @click="copySelectedCell(); closeCtxMenu()"
        >
          {{ t('wb.grid.ctxCopyCell') }}
        </button>
      </div>
    </Teleport>

    <!-- Bottom Status Bar: Single-Cell Full Preview OR Multi-Cell Stats + Whitespace Toggle + Copy/Export -->
    <div class="shrink-0 h-9 px-3 border-t border-border bg-surface text-ink-muted flex items-center justify-between gap-3 text-xs">
      <!-- Left: Live Value Preview (single cell) OR Multi-Cell Selection Stats -->
      <div class="flex items-center gap-2 min-w-0 flex-1 overflow-hidden">
        <template v-if="singleSelectedCell">
          <span class="shrink-0 font-medium text-ink-secondary">
            {{ singleSelectedCell.column.name }}:
          </span>
          <span
            v-if="singleSelectedCell.eff.nonInsertableLabel"
            class="italic text-ink-faint truncate"
          >
            {{ singleSelectedCell.eff.nonInsertableLabel }}
          </span>
          <span
            v-else-if="singleSelectedCell.eff.isDefaultPlaceholder"
            class="italic font-mono-tabular text-ink-faint truncate"
          >
            DEFAULT
          </span>
          <span
            v-else
            data-testid="selected-cell-preview"
            class="min-w-0 truncate font-mono-tabular select-text text-ink"
            :title="cellToPlainText(singleSelectedCell.cell)"
          >
            <CellText
              :cell="singleSelectedCell.cell"
              :show-whitespace="settings.showWhitespace"
              :show-truncated-badge="true"
            />
          </span>
          <span
            v-if="!singleSelectedCell.eff.nonInsertableLabel && !singleSelectedCell.eff.isDefaultPlaceholder"
            class="shrink-0 font-mono-tabular text-[11px] text-ink-faint"
          >
            ({{ singleCellLengthLabel(singleSelectedCell.cell) }})
          </span>
        </template>

        <span v-else-if="selectionStats" class="flex items-center gap-2.5 font-mono-tabular truncate">
          <span>{{ t('wb.grid.selectedCells', { count: selectionStats.count }) }}</span>
          <span>{{ t('wb.grid.nonNullCells', { count: selectionStats.nonNull }) }}</span>
          <span v-if="selectionStats.numericCount > 1">
            {{
              t('wb.grid.sumAndAvg', {
                sum: Number(selectionStats.numericSum.toFixed(6)),
                avg: Number((selectionStats.numericSum / selectionStats.numericCount).toFixed(6)),
              })
            }}
          </span>
          <span v-if="selectionStats.hasPrecisionWarning" class="text-warning">
            {{ t('wb.grid.precisionWarning') }}
          </span>
        </span>

        <span v-else class="truncate">
          {{
            editAdapter
              ? dialect === EngineType.EngineOracle && editAdapter.caps.canInsert
                ? t('wb.grid.hintEditableOracle')
                : t('wb.grid.hintEditable')
              : t('wb.grid.hintReadOnly')
          }}
        </span>

        <span
          v-if="editAdapter && dialect === EngineType.EngineOracle && editAdapter.caps.canInsert && singleSelectedCell"
          data-testid="grid-oracle-empty-null-hint"
          class="shrink-0 px-1.5 py-0.5 rounded bg-subtle text-[11px] text-ink-secondary"
          :title="t('wb.grid.oracleEmptyNullTitle')"
        >
          {{ t('wb.grid.oracleEmptyNullBadge') }}
        </span>
      </div>

      <!-- Right: Whitespace Visibility Toggle, Inspect, Copy & Export -->
      <div class="flex items-center gap-1 shrink-0 relative">
        <button
          type="button"
          data-testid="toggle-whitespace-btn"
          class="btn btn-sm"
          :class="settings.showWhitespace ? 'btn-active' : 'btn-ghost'"
          :title="t('wb.grid.whitespaceTitle')"
          @click="settings.toggleWhitespace()"
        >
          <Pilcrow class="w-3.5 h-3.5" />
          {{ t('wb.common.whitespace') }}
        </button>

        <button
          v-if="selectionBounds"
          type="button"
          class="btn btn-ghost btn-sm"
          :title="t('wb.grid.inspectBtnTitle')"
          @click="inspectSelectedCell"
        >
          <Eye class="w-3.5 h-3.5" />
          {{ t('wb.grid.inspectBtn') }}
        </button>

        <button
          v-if="selectionBounds"
          type="button"
          class="btn btn-ghost btn-sm"
          :title="t('wb.grid.copyValTitle')"
          @click="copySelectedCell"
        >
          <Copy class="w-3.5 h-3.5" />
          {{ t('wb.grid.copyValBtn') }}
        </button>

        <div class="relative">
          <button
            type="button"
            data-testid="grid-copy-menu-btn"
            class="btn btn-ghost btn-sm"
            :disabled="displayRows.length === 0"
            @click="copyMenuOpen = !copyMenuOpen"
          >
            {{ t('wb.grid.exportCopyMenu') }}
          </button>

          <div
            v-if="copyMenuOpen"
            class="absolute right-0 bottom-8 z-30 w-56 rounded-lg border border-border-strong bg-elevated py-1 shadow-lg"
            @mouseleave="copyMenuOpen = false"
          >
            <button
              type="button"
              class="w-full text-left px-3 py-1.5 text-xs text-ink hover:bg-subtle cursor-pointer border-0 bg-transparent"
              @click="copyAsTSV"
            >
              {{ t('wb.grid.copyTsvOption') }}
            </button>
            <button
              type="button"
              class="w-full text-left px-3 py-1.5 text-xs text-ink hover:bg-subtle cursor-pointer border-0 bg-transparent"
              @click="copyAsCSV"
            >
              {{ t('wb.grid.copyCsvOption') }}
            </button>
            <button
              type="button"
              class="w-full text-left px-3 py-1.5 text-xs text-ink hover:bg-subtle cursor-pointer border-0 bg-transparent"
              @click="copyAsJSON"
            >
              {{ t('wb.grid.copyJsonOption') }}
            </button>
            <button
              type="button"
              data-testid="grid-copy-insert-btn"
              class="w-full text-left px-3 py-1.5 text-xs border-0 bg-transparent"
              :class="canCopyInsert ? 'text-ink hover:bg-subtle cursor-pointer' : 'text-ink-faint cursor-not-allowed'"
              :disabled="!canCopyInsert"
              :title="canCopyInsert ? '' : t('wb.grid.copyInsertOracleDisabled')"
              @click="copyAsInsert"
            >
              {{ t('wb.grid.copyInsertOption') }}
            </button>
          </div>
        </div>
      </div>
    </div>
    </div>

    <!-- Collapsible Right-Side Persistent Cell Editor Drawer (Browse Edit Mode Only) -->
    <CellEditorDrawer
      v-if="editAdapter && isDrawerOpen"
      :tab-id="editAdapter.tabId"
      :selected-cell="drawerSelectedCell"
      @applied="onDrawerApplied"
      @revert-input="onDrawerRevertInput"
      @revert-cell-draft="onDrawerRevertCellDraft"
      @close="onDrawerClose"
      @expand-readonly="onDrawerExpandReadonly"
    />
  </div>
</template>
