import { defineStore } from 'pinia'
import { reactive, ref } from 'vue'
import {
  CellInputMode,
  type AppError,
  type CellValue,
  type ColumnMeta,
  type GridRowDelete,
  type GridRowInsert,
  type GridRowUpdate,
  type NewCellValue,
  type OriginalCellValue,
  type PreviewGridChangesRequest,
  type TableDetail,
  type TableEditability,
  type TableIdentity,
} from '@/api/types'
import {
  buildColumnDetailMap,
  createColDict,
  existingRowKey,
  findColumnIndex,
  getOwnColValue,
  isSameAsOriginalCell,
  lookupColumnDetail,
  ownColEntries,
  toOriginalCellValue,
} from '@/utils/gridEdit'

export interface DraftInsertRow {
  rowKey: string
  values: Record<string, NewCellValue>
}

export type GridCommitStatus = 'idle' | 'submitting' | 'unknown'

export interface CommitUnknownContext {
  error: AppError
  planId: string
  connEpoch: number
  connectionId: string
  connectionName: string
  targetSummary: string
  database: string
  schema: string
  table: string
  tableIdentity?: TableIdentity
  deleteCount: number
  updateCount: number
  insertCount: number
  stepsPreview: string[]
  refreshedOnSameTarget: boolean
  targetInvalidatedReason?: string
}

export type ActiveEditorSurface = 'popover' | 'drawer' | 'modal'

export interface ActiveCellEditor {
  tabId: string
  rowKey: string
  colIdx: number
  isInsertRow: boolean
  existingRowIdx: number
  colName: string
  column: ColumnMeta
  origCell: CellValue
  rowIndex: number
  rowLabel: string
  title: string
  typeLabel: string
  surface: ActiveEditorSurface
  draftValue: NewCellValue
  initialDraftValue?: NewCellValue
  initialSeedFromDraft?: boolean
  touched?: boolean
  focusSeq?: number
  allowNull: boolean
  allowDefault: boolean
  isMultiline: boolean
  isJson: boolean
}

type DraftPatch =
  | {
      kind: 'existing-cell'
      rowIdx: number
      colName: string
      before?: NewCellValue
      after?: NewCellValue
    }
  | {
      kind: 'insert-cell'
      rowKey: string
      colName: string
      before?: NewCellValue
      after?: NewCellValue
    }
  | {
      kind: 'insert-row-add'
      row: DraftInsertRow
      index: number
    }
  | {
      kind: 'insert-row-remove'
      row: DraftInsertRow
      index: number
    }
  | {
      kind: 'toggle-delete'
      rowIdx: number
      beforeDeleted: boolean
      afterDeleted: boolean
    }
  | {
      kind: 'revert-row'
      rowIdx: number
      beforeUpdates?: Record<string, NewCellValue>
      beforeDeleted: boolean
    }

export interface TabGridState {
  updates: Record<number, Record<string, NewCellValue>>
  deletedRows: number[]
  inserts: DraftInsertRow[]
  insertSeq: number
  draftVersion: number
  commitStatus: GridCommitStatus
  submittingPlanId: string
  commitUnknown: CommitUnknownContext | null
  postCommitRefreshError: AppError | null
  conflictRowKey: string
  conflictMessage: string
  undoStack: DraftPatch[]
  redoStack: DraftPatch[]
}

export interface GridDraftCounts {
  insertCount: number
  updateCount: number
  deleteCount: number
  total: number
}

export interface BuildPreviewParams {
  tabId: string
  connectionId: string
  database: string
  schema: string
  table: string
  rowNumberOffset: number
  columns: ColumnMeta[]
  rows: (CellValue[] | null)[]
  editability: TableEditability | null | undefined
  tableDetail: TableDetail | null | undefined
  tableIdentity?: TableIdentity | null
}

const MAX_UNDO_HISTORY = 100

function cloneNewCellValue(nv: NewCellValue | undefined): NewCellValue | undefined {
  if (!nv) return undefined
  if (nv.mode === CellInputMode.CellInputLiteral) {
    return { mode: CellInputMode.CellInputLiteral, text: nv.text ?? '' }
  }
  return { mode: nv.mode }
}

function cloneInsertRow(row: DraftInsertRow): DraftInsertRow {
  const values = createColDict<NewCellValue>()
  for (const [k, v] of ownColEntries(row.values)) {
    const cloned = cloneNewCellValue(v)
    if (cloned) values[k] = cloned
  }
  return { rowKey: row.rowKey, values }
}

function cloneRowMap(rowMap: Record<string, NewCellValue> | undefined): Record<string, NewCellValue> | undefined {
  if (!rowMap) return undefined
  const out = createColDict<NewCellValue>()
  for (const [k, v] of ownColEntries(rowMap)) {
    const cloned = cloneNewCellValue(v)
    if (cloned) out[k] = cloned
  }
  return Object.keys(out).length > 0 ? out : undefined
}

function normalizeNewCellValue(nv: NewCellValue): NewCellValue {
  if (nv.mode === CellInputMode.CellInputLiteral) {
    return { mode: CellInputMode.CellInputLiteral, text: nv.text ?? '' }
  }
  return { mode: nv.mode }
}

function sameNewCellValue(a: NewCellValue | undefined, b: NewCellValue | undefined): boolean {
  if (!a && !b) return true
  if (!a || !b) return false
  if (a.mode !== b.mode) return false
  if (a.mode === CellInputMode.CellInputLiteral) {
    return (a.text ?? '') === (b.text ?? '')
  }
  return true
}

function setRowCellRaw(
  updates: Record<number, Record<string, NewCellValue>>,
  rowIdx: number,
  colName: string,
  val: NewCellValue | undefined,
) {
  if (!val) {
    if (updates[rowIdx]) {
      delete updates[rowIdx][colName]
      if (Object.keys(updates[rowIdx]).length === 0) {
        delete updates[rowIdx]
      }
    }
    return
  }
  if (!updates[rowIdx]) {
    updates[rowIdx] = createColDict<NewCellValue>()
  }
  updates[rowIdx][colName] = normalizeNewCellValue(val)
}

function setRowDeletedRaw(deletedRows: number[], rowIdx: number, deleted: boolean) {
  const pos = deletedRows.indexOf(rowIdx)
  if (deleted && pos < 0) {
    deletedRows.push(rowIdx)
  } else if (!deleted && pos >= 0) {
    deletedRows.splice(pos, 1)
  }
}

function applyPatch(draft: TabGridState, patch: DraftPatch, direction: 'undo' | 'redo') {
  switch (patch.kind) {
    case 'existing-cell': {
      const target = direction === 'undo' ? patch.before : patch.after
      setRowCellRaw(draft.updates, patch.rowIdx, patch.colName, cloneNewCellValue(target))
      break
    }
    case 'insert-cell': {
      const row = draft.inserts.find((r) => r.rowKey === patch.rowKey)
      if (!row) break
      const target = direction === 'undo' ? patch.before : patch.after
      if (!target) {
        delete row.values[patch.colName]
      } else {
        row.values[patch.colName] = normalizeNewCellValue(target)
      }
      break
    }
    case 'insert-row-add': {
      if (direction === 'undo') {
        const idx = draft.inserts.findIndex((r) => r.rowKey === patch.row.rowKey)
        if (idx >= 0) draft.inserts.splice(idx, 1)
      } else {
        const idx = Math.max(0, Math.min(patch.index, draft.inserts.length))
        draft.inserts.splice(idx, 0, cloneInsertRow(patch.row))
      }
      break
    }
    case 'insert-row-remove': {
      if (direction === 'undo') {
        const idx = Math.max(0, Math.min(patch.index, draft.inserts.length))
        draft.inserts.splice(idx, 0, cloneInsertRow(patch.row))
      } else {
        const idx = draft.inserts.findIndex((r) => r.rowKey === patch.row.rowKey)
        if (idx >= 0) draft.inserts.splice(idx, 1)
      }
      break
    }
    case 'toggle-delete': {
      const target = direction === 'undo' ? patch.beforeDeleted : patch.afterDeleted
      setRowDeletedRaw(draft.deletedRows, patch.rowIdx, target)
      break
    }
    case 'revert-row': {
      if (direction === 'undo') {
        delete draft.updates[patch.rowIdx]
        const restored = cloneRowMap(patch.beforeUpdates)
        if (restored) {
          for (const [colName, nv] of ownColEntries(restored)) {
            setRowCellRaw(draft.updates, patch.rowIdx, colName, nv)
          }
        }
        setRowDeletedRaw(draft.deletedRows, patch.rowIdx, patch.beforeDeleted)
      } else {
        delete draft.updates[patch.rowIdx]
        setRowDeletedRaw(draft.deletedRows, patch.rowIdx, false)
      }
      break
    }
  }
  draft.conflictRowKey = ''
  draft.conflictMessage = ''
  draft.draftVersion++
}

/**
 * Single-source-of-truth per-tab transactional grid edit store.
 * Owns sparse uncommitted drafts, patch-based Undo/Redo (never touching commit status),
 * single-flight commit status / commit-unknown context, and the shared NewCellValue editor
 * buffer used by both CellPopoverEditor and ValueInspector.
 */
export const useGridEditStore = defineStore('gridEdit', () => {
  const drafts = reactive<Record<string, TabGridState>>({})
  const activeEditor = ref<ActiveCellEditor | null>(null)
  const drawerOpenByTab = reactive<Record<string, boolean>>({})
  let editorFocusSeq = 1

  function ensureDraft(tabId: string): TabGridState {
    if (!drafts[tabId]) {
      drafts[tabId] = {
        updates: {},
        deletedRows: [],
        inserts: [],
        insertSeq: 1,
        draftVersion: 0,
        commitStatus: 'idle',
        submittingPlanId: '',
        commitUnknown: null,
        postCommitRefreshError: null,
        conflictRowKey: '',
        conflictMessage: '',
        undoStack: [],
        redoStack: [],
      }
    }
    return drafts[tabId]
  }

  function getDraft(tabId: string): TabGridState | null {
    return drafts[tabId] ?? null
  }

  function getDraftVersion(tabId: string): number {
    return drafts[tabId]?.draftVersion ?? 0
  }

  function isSubmitting(tabId: string): boolean {
    return drafts[tabId]?.commitStatus === 'submitting'
  }

  function isCommitUnknown(tabId: string): boolean {
    return drafts[tabId]?.commitStatus === 'unknown'
  }

  function hasPostCommitRefreshError(tabId: string): boolean {
    return Boolean(drafts[tabId]?.postCommitRefreshError)
  }

  /**
   * True whenever drafts on this tab are frozen/locked (in-flight Apply, unknown outcome,
   * or committed batch waiting for post-commit re-read).
   */
  function isDraftLocked(tabId: string): boolean {
    const d = drafts[tabId]
    if (!d) return false
    return d.commitStatus !== 'idle' || Boolean(d.postCommitRefreshError)
  }

  function recordPatch(draft: TabGridState, patch: DraftPatch) {
    draft.undoStack.push(patch)
    if (draft.undoStack.length > MAX_UNDO_HISTORY) {
      draft.undoStack.shift()
    }
    draft.redoStack = []
    draft.draftVersion++
  }

  function getChangeCounts(tabId: string): GridDraftCounts {
    const draft = drafts[tabId]
    if (!draft) return { insertCount: 0, updateCount: 0, deleteCount: 0, total: 0 }
    const deletedSet = new Set(draft.deletedRows)
    const insertCount = draft.inserts.length
    const deleteCount = deletedSet.size
    let updateCount = 0
    for (const [k, cols] of Object.entries(draft.updates)) {
      const idx = Number(k)
      if (!deletedSet.has(idx) && Object.keys(cols).length > 0) {
        updateCount++
      }
    }
    return {
      insertCount,
      updateCount,
      deleteCount,
      total: insertCount + updateCount + deleteCount,
    }
  }

  function hasChanges(tabId: string): boolean {
    return getChangeCounts(tabId).total > 0
  }

  function canUndo(tabId: string): boolean {
    if (isDraftLocked(tabId)) return false
    return (drafts[tabId]?.undoStack.length ?? 0) > 0
  }

  function canRedo(tabId: string): boolean {
    if (isDraftLocked(tabId)) return false
    return (drafts[tabId]?.redoStack.length ?? 0) > 0
  }

  function undo(tabId: string): boolean {
    if (isDraftLocked(tabId)) return false
    const draft = drafts[tabId]
    if (!draft || draft.undoStack.length === 0) return false
    const patch = draft.undoStack.pop()!
    applyPatch(draft, patch, 'undo')
    draft.redoStack.push(patch)
    return true
  }

  function redo(tabId: string): boolean {
    if (isDraftLocked(tabId)) return false
    const draft = drafts[tabId]
    if (!draft || draft.redoStack.length === 0) return false
    const patch = draft.redoStack.pop()!
    applyPatch(draft, patch, 'redo')
    draft.undoStack.push(patch)
    return true
  }

  function addInsertRow(tabId: string): string | null {
    if (isDraftLocked(tabId)) return null
    const draft = ensureDraft(tabId)
    const row: DraftInsertRow = { rowKey: `insert-${draft.insertSeq++}`, values: createColDict<NewCellValue>() }
    const index = draft.inserts.length
    draft.inserts.push(row)
    recordPatch(draft, { kind: 'insert-row-add', row: cloneInsertRow(row), index })
    return row.rowKey
  }

  function removeInsertRow(tabId: string, rowKey: string) {
    if (isDraftLocked(tabId)) return
    const draft = drafts[tabId]
    if (!draft) return
    const index = draft.inserts.findIndex((r) => r.rowKey === rowKey)
    if (index < 0) return
    const removed = cloneInsertRow(draft.inserts[index])
    draft.inserts.splice(index, 1)
    if (draft.conflictRowKey === rowKey) {
      draft.conflictRowKey = ''
      draft.conflictMessage = ''
    }
    if (activeEditor.value?.tabId === tabId && activeEditor.value.rowKey === rowKey) {
      activeEditor.value = null
    }
    recordPatch(draft, { kind: 'insert-row-remove', row: removed, index })
  }

  function setInsertCell(tabId: string, rowKey: string, colName: string, nextVal: NewCellValue) {
    if (isDraftLocked(tabId)) return
    const draft = drafts[tabId]
    if (!draft) return
    const row = draft.inserts.find((r) => r.rowKey === rowKey)
    if (!row) return
    const before = cloneNewCellValue(getOwnColValue(row.values, colName))
    const after =
      nextVal.mode === CellInputMode.CellInputDefault ? undefined : normalizeNewCellValue(nextVal)
    if (sameNewCellValue(before, after)) return

    if (!after) {
      delete row.values[colName]
    } else {
      row.values[colName] = after
    }
    if (draft.conflictRowKey === rowKey) {
      draft.conflictRowKey = ''
      draft.conflictMessage = ''
    }
    recordPatch(draft, { kind: 'insert-cell', rowKey, colName, before, after: cloneNewCellValue(after) })
  }

  function setExistingCell(
    tabId: string,
    existingRowIdx: number,
    colName: string,
    origCell: CellValue | null | undefined,
    nextVal: NewCellValue,
    rowKey?: string,
  ) {
    if (isDraftLocked(tabId)) return
    // Planner forbids CellInputDefault on UPDATE.
    if (nextVal.mode === CellInputMode.CellInputDefault) return

    const draft = ensureDraft(tabId)
    const normalized = normalizeNewCellValue(nextVal)
    const foldToOrig = isSameAsOriginalCell(origCell, normalized)
    const before = cloneNewCellValue(getOwnColValue(draft.updates[existingRowIdx], colName))
    const after = foldToOrig ? undefined : normalized

    if (sameNewCellValue(before, after)) return

    setRowCellRaw(draft.updates, existingRowIdx, colName, after)
    if (rowKey && draft.conflictRowKey === rowKey) {
      draft.conflictRowKey = ''
      draft.conflictMessage = ''
    }
    recordPatch(draft, {
      kind: 'existing-cell',
      rowIdx: existingRowIdx,
      colName,
      before,
      after: cloneNewCellValue(after),
    })
  }

  function revertExistingCell(tabId: string, existingRowIdx: number, colName: string) {
    if (isDraftLocked(tabId)) return
    const draft = drafts[tabId]
    const before = cloneNewCellValue(getOwnColValue(draft?.updates[existingRowIdx], colName))
    if (!draft || !before) return
    setRowCellRaw(draft.updates, existingRowIdx, colName, undefined)
    recordPatch(draft, { kind: 'existing-cell', rowIdx: existingRowIdx, colName, before, after: undefined })
  }

  function revertExistingRow(tabId: string, existingRowIdx: number) {
    if (isDraftLocked(tabId)) return
    const draft = drafts[tabId]
    if (!draft) return
    const beforeUpdates = cloneRowMap(draft.updates[existingRowIdx])
    const beforeDeleted = draft.deletedRows.includes(existingRowIdx)
    if (!beforeUpdates && !beforeDeleted) return
    delete draft.updates[existingRowIdx]
    setRowDeletedRaw(draft.deletedRows, existingRowIdx, false)
    recordPatch(draft, { kind: 'revert-row', rowIdx: existingRowIdx, beforeUpdates, beforeDeleted })
  }

  function toggleDeleteExistingRow(tabId: string, existingRowIdx: number, rowKey?: string) {
    if (isDraftLocked(tabId)) return
    const draft = ensureDraft(tabId)
    const beforeDeleted = draft.deletedRows.includes(existingRowIdx)
    const afterDeleted = !beforeDeleted
    setRowDeletedRaw(draft.deletedRows, existingRowIdx, afterDeleted)
    if (rowKey && draft.conflictRowKey === rowKey) {
      draft.conflictRowKey = ''
      draft.conflictMessage = ''
    }
    if (afterDeleted && activeEditor.value?.tabId === tabId && !activeEditor.value.isInsertRow && activeEditor.value.existingRowIdx === existingRowIdx) {
      activeEditor.value = null
    }
    recordPatch(draft, { kind: 'toggle-delete', rowIdx: existingRowIdx, beforeDeleted, afterDeleted })
  }

  function isRowDeleted(tabId: string, existingRowIdx: number): boolean {
    return Boolean(drafts[tabId]?.deletedRows.includes(existingRowIdx))
  }

  // --- Shared Active Cell Editor Buffer (CellPopoverEditor + CellEditorDrawer + ValueInspector) ---

  function isDrawerOpen(tabId: string): boolean {
    return Boolean(drawerOpenByTab[tabId])
  }

  function hasDrawerPreference(tabId: string): boolean {
    return Object.prototype.hasOwnProperty.call(drawerOpenByTab, tabId)
  }

  function setDrawerOpen(tabId: string, open: boolean) {
    drawerOpenByTab[tabId] = open
    if (!open && activeEditor.value?.tabId === tabId && activeEditor.value.surface === 'drawer') {
      activeEditor.value = null
    }
  }

  function toggleDrawer(tabId: string): boolean {
    const next = !isDrawerOpen(tabId)
    setDrawerOpen(tabId, next)
    return next
  }

  function openCellEditor(editor: ActiveCellEditor, opts?: { focus?: boolean }) {
    if (isDraftLocked(editor.tabId)) return
    const nextFocusSeq = opts?.focus ? editorFocusSeq++ : editor.focusSeq ?? 0
    const normalizedDraft = normalizeNewCellValue(editor.draftValue)
    const normalizedInitial = normalizeNewCellValue(editor.initialDraftValue ?? normalizedDraft)
    activeEditor.value = {
      ...editor,
      draftValue: normalizedDraft,
      initialDraftValue: normalizedInitial,
      initialSeedFromDraft: Boolean(editor.initialSeedFromDraft),
      touched: Boolean(editor.touched),
      focusSeq: nextFocusSeq,
    }
  }

  function setActiveEditorSurface(surface: ActiveEditorSurface, opts?: { focus?: boolean }) {
    if (!activeEditor.value) return
    const nextFocusSeq = opts?.focus ? editorFocusSeq++ : activeEditor.value.focusSeq ?? 0
    activeEditor.value = { ...activeEditor.value, surface, focusSeq: nextFocusSeq }
  }

  function updateActiveEditorValue(next: NewCellValue) {
    if (!activeEditor.value) return
    activeEditor.value.draftValue = normalizeNewCellValue(next)
    activeEditor.value.touched = true
  }

  function revertActiveEditor(tabId?: string): boolean {
    const ed = activeEditor.value
    if (!ed) return false
    if (tabId && ed.tabId !== tabId) return false
    if (!ed.touched) return false
    const base = normalizeNewCellValue(ed.initialDraftValue ?? ed.draftValue)
    activeEditor.value = {
      ...ed,
      draftValue: base,
      touched: false,
    }
    return true
  }

  function closeCellEditor(tabId?: string) {
    if (!activeEditor.value) return
    if (tabId && activeEditor.value.tabId !== tabId) return
    activeEditor.value = null
  }

  function commitActiveEditor(tabId?: string, overrideValue?: NewCellValue): boolean {
    const ed = activeEditor.value
    if (!ed) return false
    if (tabId && ed.tabId !== tabId) return false
    if (isDraftLocked(ed.tabId)) {
      activeEditor.value = null
      return false
    }
    if (!overrideValue && !ed.touched) {
      activeEditor.value = null
      return false
    }
    const val = normalizeNewCellValue(overrideValue ?? ed.draftValue)
    if (ed.isInsertRow) {
      setInsertCell(ed.tabId, ed.rowKey, ed.colName, val)
    } else {
      setExistingCell(ed.tabId, ed.existingRowIdx, ed.colName, ed.origCell, val, ed.rowKey)
    }
    activeEditor.value = null
    return true
  }

  // --- Commit Lifecycle & Conflict Management ---

  function beginSubmitting(tabId: string, planId: string): boolean {
    const draft = ensureDraft(tabId)
    if (draft.commitStatus !== 'idle') return false
    draft.commitStatus = 'submitting'
    draft.submittingPlanId = planId
    closeCellEditor(tabId)
    return true
  }

  function finishSubmittingIdle(tabId: string) {
    const draft = drafts[tabId]
    if (!draft) return
    if (draft.commitStatus === 'submitting') {
      draft.commitStatus = 'idle'
      draft.submittingPlanId = ''
    }
  }

  function markCommitted(tabId: string) {
    const draft = ensureDraft(tabId)
    draft.updates = {}
    draft.deletedRows = []
    draft.inserts = []
    draft.conflictRowKey = ''
    draft.conflictMessage = ''
    draft.undoStack = []
    draft.redoStack = []
    draft.commitStatus = 'idle'
    draft.submittingPlanId = ''
    draft.commitUnknown = null
    draft.postCommitRefreshError = null
    draft.draftVersion++
    closeCellEditor(tabId)
  }

  function setPostCommitRefreshError(tabId: string, err: AppError | null) {
    const draft = ensureDraft(tabId)
    draft.postCommitRefreshError = err
    if (err) {
      closeCellEditor(tabId)
    }
  }

  function setCommitUnknown(tabId: string, ctx: CommitUnknownContext) {
    const draft = ensureDraft(tabId)
    draft.commitStatus = 'unknown'
    draft.submittingPlanId = ''
    draft.commitUnknown = ctx
    draft.conflictRowKey = ''
    draft.conflictMessage = ''
    closeCellEditor(tabId)
  }

  function markUnknownRefreshedOnSameTarget(tabId: string) {
    const draft = drafts[tabId]
    if (!draft?.commitUnknown || draft.commitUnknown.targetInvalidatedReason) return
    draft.commitUnknown = {
      ...draft.commitUnknown,
      refreshedOnSameTarget: true,
    }
  }

  function invalidateCommitUnknownTarget(tabId: string, reason: string) {
    const draft = drafts[tabId]
    if (!draft?.commitUnknown) return
    draft.commitUnknown = {
      ...draft.commitUnknown,
      targetInvalidatedReason: reason,
      refreshedOnSameTarget: false,
    }
  }

  /**
   * Explicitly resolves commit-unknown lock ONLY after user acknowledges verification.
   * Clears frozen drafts, undo/redo stacks, old planId, and restores idle state.
   */
  function resolveCommitUnknown(tabId: string) {
    const draft = drafts[tabId]
    if (!draft) return
    draft.updates = {}
    draft.deletedRows = []
    draft.inserts = []
    draft.undoStack = []
    draft.redoStack = []
    draft.conflictRowKey = ''
    draft.conflictMessage = ''
    draft.commitStatus = 'idle'
    draft.submittingPlanId = ''
    draft.commitUnknown = null
    draft.postCommitRefreshError = null
    draft.draftVersion++
    closeCellEditor(tabId)
  }

  function setConflict(tabId: string, rowKey: string, message: string) {
    const draft = ensureDraft(tabId)
    draft.conflictRowKey = rowKey
    draft.conflictMessage = message
  }

  function clearConflict(tabId: string) {
    const draft = drafts[tabId]
    if (!draft) return
    draft.conflictRowKey = ''
    draft.conflictMessage = ''
  }

  /**
   * Discards uncommitted drafts when NOT in unknown or submitting state.
   */
  function discardDrafts(tabId: string, opts?: { allowWhenPostCommitError?: boolean }) {
    const draft = drafts[tabId]
    if (!draft) return
    if (draft.commitStatus === 'submitting' || draft.commitStatus === 'unknown') return
    if (draft.postCommitRefreshError && !opts?.allowWhenPostCommitError) return
    draft.updates = {}
    draft.deletedRows = []
    draft.inserts = []
    draft.conflictRowKey = ''
    draft.conflictMessage = ''
    draft.undoStack = []
    draft.redoStack = []
    draft.draftVersion++
    closeCellEditor(tabId)
  }

  function clearTab(tabId: string) {
    closeCellEditor(tabId)
    delete drafts[tabId]
    delete drawerOpenByTab[tabId]
  }

  /**
   * Builds a PreviewGridChangesRequest in canonical backend order (Deletes -> Updates -> Inserts):
   * - keyValues ALWAYS captures all original values of editability.keyColumns (PK or composite UNIQUE NOT NULL)
   * - rows marked deleted emit ONLY in deletes (never in updates)
   * - updates omit unmodified columns and strictly forbid CellInputDefault
   * - inserts omit unfilled / CellInputDefault columns and non-insertable columns
   */
  function buildPreviewRequest(params: BuildPreviewParams): PreviewGridChangesRequest {
    const draft = drafts[params.tabId]
    const deletes: GridRowDelete[] = []
    const updates: GridRowUpdate[] = []
    const inserts: GridRowInsert[] = []

    if (!draft) {
      return {
        connectionId: params.connectionId,
        database: params.database,
        schema: params.schema,
        table: params.table,
        tableIdentity: params.tableIdentity ?? undefined,
        deletes,
        updates,
        inserts,
      }
    }

    const keyCols = params.editability?.keyColumns ?? []
    const colDetailMap = buildColumnDetailMap(params.tableDetail)

    const extractKeyValues = (rowIdx: number): Record<string, OriginalCellValue> => {
      const row = params.rows[rowIdx]
      const kv = createColDict<OriginalCellValue>()
      for (const kc of keyCols) {
        const colIdx = findColumnIndex(params.columns, kc)
        kv[kc] = toOriginalCellValue(colIdx >= 0 ? row?.[colIdx] : undefined)
      }
      return kv
    }

    const deletedSorted = [...new Set(draft.deletedRows)].sort((a, b) => a - b)
    const deletedSet = new Set(deletedSorted)

    for (const rowIdx of deletedSorted) {
      if (rowIdx < 0 || rowIdx >= params.rows.length) continue
      deletes.push({
        rowKey: existingRowKey(params.rowNumberOffset, rowIdx),
        keyValues: extractKeyValues(rowIdx),
      })
    }

    const updatedIndices = Object.keys(draft.updates)
      .map(Number)
      .filter((idx) => !deletedSet.has(idx) && idx >= 0 && idx < params.rows.length)
      .sort((a, b) => a - b)

    for (const rowIdx of updatedIndices) {
      const colChanges = draft.updates[rowIdx]
      const colNames = Object.keys(colChanges)
      if (colNames.length === 0) continue

      const row = params.rows[rowIdx]
      const originalValues = createColDict<OriginalCellValue>()
      const newValues = createColDict<NewCellValue>()

      for (const colName of colNames) {
        const nv = getOwnColValue(colChanges, colName)
        if (!nv || nv.mode === CellInputMode.CellInputDefault) continue
        const colIdx = findColumnIndex(params.columns, colName)
        originalValues[colName] = toOriginalCellValue(colIdx >= 0 ? row?.[colIdx] : undefined)
        newValues[colName] = normalizeNewCellValue(nv)
      }

      if (Object.keys(newValues).length === 0) continue
      updates.push({
        rowKey: existingRowKey(params.rowNumberOffset, rowIdx),
        keyValues: extractKeyValues(rowIdx),
        originalValues,
        newValues,
      })
    }

    for (const ins of draft.inserts) {
      const values = createColDict<NewCellValue>()
      for (const [colName, nv] of ownColEntries(ins.values)) {
        if (!nv || nv.mode === CellInputMode.CellInputDefault) continue
        const detail = lookupColumnDetail(colDetailMap, colName)
        if (detail && !detail.insertable) continue
        values[colName] = normalizeNewCellValue(nv)
      }
      inserts.push({
        rowKey: ins.rowKey,
        values,
      })
    }

    return {
      connectionId: params.connectionId,
      database: params.database,
      schema: params.schema,
      table: params.table,
      tableIdentity: params.tableIdentity ?? undefined,
      deletes,
      updates,
      inserts,
    }
  }

  return {
    drafts,
    activeEditor,
    getDraft,
    getDraftVersion,
    getChangeCounts,
    hasChanges,
    isSubmitting,
    isCommitUnknown,
    hasPostCommitRefreshError,
    isDraftLocked,
    canUndo,
    canRedo,
    undo,
    redo,
    addInsertRow,
    removeInsertRow,
    setInsertCell,
    setExistingCell,
    revertExistingCell,
    revertExistingRow,
    toggleDeleteExistingRow,
    isRowDeleted,
    drawerOpenByTab,
    isDrawerOpen,
    hasDrawerPreference,
    setDrawerOpen,
    toggleDrawer,
    openCellEditor,
    setActiveEditorSurface,
    updateActiveEditorValue,
    revertActiveEditor,
    closeCellEditor,
    commitActiveEditor,
    beginSubmitting,
    finishSubmittingIdle,
    markCommitted,
    setPostCommitRefreshError,
    setCommitUnknown,
    markUnknownRefreshedOnSameTarget,
    invalidateCommitUnknownTarget,
    resolveCommitUnknown,
    setConflict,
    clearConflict,
    discardDrafts,
    clearTab,
    buildPreviewRequest,
  }
})
