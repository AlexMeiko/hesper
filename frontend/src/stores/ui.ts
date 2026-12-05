import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import type {
  CellInputMode,
  CellValue,
  CleanupAction,
  ColumnMeta,
  ConnectionDTO,
  MigrationReport,
  NewCellValue,
  ObjectRef,
  OperationTargetSnapshot,
  SSHAuthPrompt,
} from '@/api/types'
import { useGridEditStore } from './gridEdit'
import { useSettingsStore } from './settings'
import { useTransferStore } from './transfer'
import { TransferKind } from '@/api/types'
import { t } from '@/i18n'

export interface ToastItem {
  id: number
  kind: 'info' | 'success' | 'warning' | 'error'
  message: string
  detail?: string
}

export interface InspectedCellEditOptions {
  editable?: boolean
  allowNull?: boolean
  allowDefault?: boolean
  readOnlyReason?: string
  initialMode?: CellInputMode
  initialText?: string
  rowLabel?: string
  onSave?: (next: NewCellValue) => void
}

export interface InspectedCell extends InspectedCellEditOptions {
  column: ColumnMeta
  cell: CellValue
  rowIndex: number
}

export interface DdlTarget {
  kind?: 'view'
  connectionId: string
  database: string
  schema: string
  table: string
}

export interface ConfirmBatchStatementItem {
  index: number
  sql: string
  highRisk: boolean
  riskLabels?: string[]
}

export interface ConfirmContextInfo {
  database?: string
  previousDatabase?: string
  showSchema?: boolean
  schema?: string
  schemaKnown?: boolean
  effectiveSearchPath?: string[]
  previousSearchPath?: string[]
  contextChanged?: boolean
  contextChangedNotice?: string
  isBatch?: boolean
  batchTotalCount?: number
}

export interface ConfirmOptions {
  title: string
  message: string
  tone?: 'danger' | 'warning' | 'default'
  contextInfo?: ConfirmContextInfo
  bullets?: string[]
  codePreview?: string
  batchStatements?: ConfirmBatchStatementItem[]
  confirmLabel?: string
  cancelLabel?: string
}

export interface ConfirmDialogState extends ConfirmOptions {
  tone: 'danger' | 'warning' | 'default'
  confirmLabel: string
  cancelLabel: string
}

export interface CleanupModalRequest {
  action: CleanupAction
  connectionId: string
  database: string
  schema: string
  tables?: string[]
  objects?: ObjectRef[]
}

export interface SqlExportModalRequest {
  connectionId: string
  database: string
  schema: string
  tables: string[]
}

export interface SqlImportModalRequest {
  connectionId: string
  database: string
  schema: string
}

export interface DataExportModalRequest {
  connectionId: string
  database: string
  schema: string
  table: string
}

export interface DataImportModalRequest {
  connectionId: string
  database: string
  schema: string
  table: string
}

export interface DDLReportModalState {
  connectionId: string
  database: string
  schema: string
  report: MigrationReport
  targetSnapshot?: OperationTargetSnapshot
  connEpoch: number
  targetSummary: string
}

export interface SSHSecretSubmission {
  secret: string
  saveSecret: boolean
}

export interface DesignerModalRegistration {
  tabId: string
  onEscape: () => boolean
}

/**
 * Centralized UI store owning global toasts and all modal overlays
 * so Esc priority handling and modal lifecycle stay in one predictable place.
 */
export const useUiStore = defineStore('ui', () => {
  // --- Toast notifications ---
  const toasts = ref<ToastItem[]>([])
  let toastSeq = 1

  function notify(kind: ToastItem['kind'], message: string, detail?: string, ttlMs = 3800) {
    const id = toastSeq++
    toasts.value.push({ id, kind, message, detail })
    window.setTimeout(() => {
      toasts.value = toasts.value.filter((t) => t.id !== id)
    }, ttlMs)
  }

  function dismissToast(id: number) {
    toasts.value = toasts.value.filter((t) => t.id !== id)
  }

  // --- Modal states ---
  const connectionModalOpen = ref(false)
  const editingConnection = ref<ConnectionDTO | null>(null)
  const settingsModalOpen = ref(false)
  const commandPaletteOpen = ref(false)
  const ddlTarget = ref<DdlTarget | null>(null)
  const inspectedCell = ref<InspectedCell | null>(null)
  const changePlanTabId = ref<string | null>(null)
  const designerModal = ref<DesignerModalRegistration | null>(null)
  const cleanupModal = ref<CleanupModalRequest | null>(null)
  const cleanupExecToken = ref<number | null>(null)
  let cleanupExecSeq = 0
  const cleanupExecuting = computed(() => cleanupExecToken.value !== null)
  const ddlReportModal = ref<DDLReportModalState | null>(null)
  const sqlExportModal = ref<SqlExportModalRequest | null>(null)
  const sqlImportModal = ref<SqlImportModalRequest | null>(null)
  const dataExportModal = ref<DataExportModalRequest | null>(null)
  const dataImportModal = ref<DataImportModalRequest | null>(null)
  const confirmDialog = ref<ConfirmDialogState | null>(null)
  let confirmResolver: ((ok: boolean) => void) | null = null
  const sshSecretPrompt = ref<SSHAuthPrompt | null>(null)
  const sshSecretSaveMode = ref<'immediate' | 'form'>('immediate')
  let sshSecretResolver: ((res: SSHSecretSubmission | null) => void) | null = null

  function openNewConnectionModal() {
    editingConnection.value = null
    connectionModalOpen.value = true
  }

  function openEditConnectionModal(conn: ConnectionDTO) {
    editingConnection.value = conn
    connectionModalOpen.value = true
  }

  function closeConnectionModal() {
    connectionModalOpen.value = false
    editingConnection.value = null
  }

  function openSettingsModal() {
    settingsModalOpen.value = true
  }

  function closeSettingsModal() {
    settingsModalOpen.value = false
  }

  function openCommandPalette() {
    commandPaletteOpen.value = true
  }

  function closeCommandPalette() {
    commandPaletteOpen.value = false
  }

  function toggleCommandPalette() {
    commandPaletteOpen.value = !commandPaletteOpen.value
  }

  function openTableDdl(target: DdlTarget) {
    ddlTarget.value = target
  }

  function closeTableDdl() {
    ddlTarget.value = null
  }

  function inspectCell(
    column: ColumnMeta,
    cell: CellValue,
    rowIndex: number,
    editOpts?: InspectedCellEditOptions,
  ) {
    inspectedCell.value = { column, cell, rowIndex, ...editOpts }
  }

  function closeInspector() {
    inspectedCell.value = null
  }

  function openChangePlanModal(tabId: string) {
    inspectedCell.value = null
    changePlanTabId.value = tabId
  }

  function closeChangePlanModal() {
    changePlanTabId.value = null
  }

  function registerDesignerModal(tabId: string, onEscape: () => boolean) {
    designerModal.value = { tabId, onEscape }
  }

  function unregisterDesignerModal(tabId: string) {
    if (designerModal.value?.tabId === tabId) {
      designerModal.value = null
    }
  }

  function openCleanupModal(req: CleanupModalRequest) {
    if (cleanupExecuting.value) return
    cleanupModal.value = req
  }

  function closeCleanupModal() {
    if (cleanupExecuting.value) return
    cleanupModal.value = null
  }

  function beginCleanupExecution(): number {
    const token = ++cleanupExecSeq
    cleanupExecToken.value = token
    return token
  }

  function endCleanupExecution(token: number) {
    if (cleanupExecToken.value === token) {
      cleanupExecToken.value = null
    }
  }

  function openDdlReportModal(state: DDLReportModalState) {
    ddlReportModal.value = state
  }

  function closeDdlReportModal() {
    ddlReportModal.value = null
  }

  function openSqlExportModal(req: SqlExportModalRequest) {
    sqlExportModal.value = {
      connectionId: req.connectionId,
      database: req.database,
      schema: req.schema,
      tables: [...req.tables],
    }
  }

  function closeSqlExportModal() {
    const transfer = useTransferStore()
    if (sqlExportModal.value && transfer.hasActiveTransfersByKind(TransferKind.TransferKindExportSQL, sqlExportModal.value.connectionId)) {
      return
    }
    sqlExportModal.value = null
  }

  function openSqlImportModal(req: SqlImportModalRequest) {
    sqlImportModal.value = {
      connectionId: req.connectionId,
      database: req.database,
      schema: req.schema,
    }
  }

  function closeSqlImportModal() {
    const transfer = useTransferStore()
    if (sqlImportModal.value && transfer.hasActiveTransfersByKind(TransferKind.TransferKindImportSQL, sqlImportModal.value.connectionId)) {
      return
    }
    sqlImportModal.value = null
  }

  function openDataExportModal(req: DataExportModalRequest) {
    dataExportModal.value = {
      connectionId: req.connectionId,
      database: req.database,
      schema: req.schema,
      table: req.table,
    }
  }

  function closeDataExportModal() {
    const transfer = useTransferStore()
    if (
      dataExportModal.value &&
      transfer.hasActiveTransfersByKind(TransferKind.TransferKindExportData, dataExportModal.value.connectionId)
    ) {
      return
    }
    dataExportModal.value = null
  }

  function openDataImportModal(req: DataImportModalRequest) {
    dataImportModal.value = {
      connectionId: req.connectionId,
      database: req.database,
      schema: req.schema,
      table: req.table,
    }
  }

  function closeDataImportModal() {
    const transfer = useTransferStore()
    if (
      dataImportModal.value &&
      transfer.hasActiveTransfersByKind(TransferKind.TransferKindImportData, dataImportModal.value.connectionId)
    ) {
      return
    }
    dataImportModal.value = null
  }

  function requestConfirm(opts: ConfirmOptions): Promise<boolean> {
    if (confirmResolver) {
      confirmResolver(false)
      confirmResolver = null
    }
    confirmDialog.value = {
      ...opts,
      tone: opts.tone ?? 'default',
      confirmLabel: opts.confirmLabel ?? t('core.common.confirm'),
      cancelLabel: opts.cancelLabel ?? t('core.common.cancel'),
    }
    return new Promise<boolean>((resolve) => {
      confirmResolver = resolve
    })
  }

  function resolveConfirm(ok: boolean) {
    const resolver = confirmResolver
    confirmResolver = null
    confirmDialog.value = null
    resolver?.(ok)
  }

  function requestSSHSecret(
    prompt: SSHAuthPrompt,
    opts?: { saveMode?: 'immediate' | 'form' },
  ): Promise<SSHSecretSubmission | null> {
    if (sshSecretResolver) {
      sshSecretResolver(null)
      sshSecretResolver = null
    }
    sshSecretSaveMode.value = opts?.saveMode ?? 'immediate'
    sshSecretPrompt.value = prompt
    return new Promise<SSHSecretSubmission | null>((resolve) => {
      sshSecretResolver = resolve
    })
  }

  function resolveSSHSecret(res: SSHSecretSubmission | null) {
    const resolver = sshSecretResolver
    sshSecretResolver = null
    sshSecretPrompt.value = null
    sshSecretSaveMode.value = 'immediate'
    resolver?.(res)
  }

  const hasNonDesignerModal = computed(() => {
    const gridEdit = useGridEditStore()
    return (
      Boolean(confirmDialog.value) ||
      Boolean(sshSecretPrompt.value) ||
      Boolean(changePlanTabId.value) ||
      Boolean(cleanupModal.value) ||
      Boolean(ddlReportModal.value) ||
      Boolean(sqlExportModal.value) ||
      Boolean(sqlImportModal.value) ||
      Boolean(dataExportModal.value) ||
      Boolean(dataImportModal.value) ||
      Boolean(inspectedCell.value) ||
      gridEdit.activeEditor?.surface === 'modal' ||
      commandPaletteOpen.value ||
      settingsModalOpen.value ||
      connectionModalOpen.value ||
      Boolean(ddlTarget.value)
    )
  })

  const hasOpenModal = computed(() => hasNonDesignerModal.value || Boolean(designerModal.value))

  /**
   * Closes only the topmost open modal, active cell popover, or active browse right drawer (matching visual z-order).
   * Returns true if an overlay/drawer was closed so global shortcuts (e.g. Esc cancel query) never fire underneath.
   */
  function closeTopModal(activeBrowseTabId?: string): boolean {
    const gridEdit = useGridEditStore()
    if (confirmDialog.value) {
      resolveConfirm(false)
      return true
    }
    if (sshSecretPrompt.value) {
      resolveSSHSecret(null)
      return true
    }
    if (changePlanTabId.value) {
      // Do not close ChangePlanModal via Esc while an Apply RPC is in flight
      if (gridEdit.isSubmitting(changePlanTabId.value)) {
        return true
      }
      closeChangePlanModal()
      return true
    }
    if (cleanupModal.value) {
      if (cleanupExecuting.value) {
        return true
      }
      closeCleanupModal()
      return true
    }
    if (ddlReportModal.value) {
      closeDdlReportModal()
      return true
    }
    if (sqlImportModal.value) {
      if (useTransferStore().hasActiveTransfersByKind(TransferKind.TransferKindImportSQL, sqlImportModal.value.connectionId)) {
        return true
      }
      closeSqlImportModal()
      return true
    }
    if (sqlExportModal.value) {
      if (useTransferStore().hasActiveTransfersByKind(TransferKind.TransferKindExportSQL, sqlExportModal.value.connectionId)) {
        return true
      }
      closeSqlExportModal()
      return true
    }
    if (dataImportModal.value) {
      if (
        useTransferStore().hasActiveTransfersByKind(TransferKind.TransferKindImportData, dataImportModal.value.connectionId)
      ) {
        return true
      }
      closeDataImportModal()
      return true
    }
    if (dataExportModal.value) {
      if (
        useTransferStore().hasActiveTransfersByKind(TransferKind.TransferKindExportData, dataExportModal.value.connectionId)
      ) {
        return true
      }
      closeDataExportModal()
      return true
    }
    if (inspectedCell.value) {
      closeInspector()
      return true
    }
    if (gridEdit.activeEditor?.surface === 'modal') {
      gridEdit.closeCellEditor()
      return true
    }
    if (commandPaletteOpen.value) {
      closeCommandPalette()
      return true
    }
    if (settingsModalOpen.value) {
      closeSettingsModal()
      return true
    }
    if (connectionModalOpen.value) {
      closeConnectionModal()
      return true
    }
    if (ddlTarget.value) {
      closeTableDdl()
      return true
    }
    if (designerModal.value) {
      if (designerModal.value.onEscape()) {
        return true
      }
    }
    if (gridEdit.activeEditor?.surface === 'popover') {
      gridEdit.closeCellEditor()
      return true
    }
    if (activeBrowseTabId) {
      const settings = useSettingsStore()
      if (settings.gridEditSurface === 'drawer' && gridEdit.isDrawerOpen(activeBrowseTabId)) {
        if (
          gridEdit.activeEditor?.tabId === activeBrowseTabId &&
          gridEdit.activeEditor.surface === 'drawer' &&
          gridEdit.activeEditor.touched
        ) {
          gridEdit.revertActiveEditor(activeBrowseTabId)
          return true
        }
        gridEdit.setDrawerOpen(activeBrowseTabId, false)
        gridEdit.closeCellEditor(activeBrowseTabId)
        return true
      }
    }
    if (!activeBrowseTabId && gridEdit.activeEditor) {
      if (gridEdit.activeEditor.surface === 'drawer') {
        if (gridEdit.activeEditor.touched) {
          gridEdit.revertActiveEditor()
          return true
        }
        gridEdit.setDrawerOpen(gridEdit.activeEditor.tabId, false)
      }
      gridEdit.closeCellEditor()
      return true
    }
    return false
  }

  return {
    toasts,
    notify,
    dismissToast,
    connectionModalOpen,
    editingConnection,
    settingsModalOpen,
    commandPaletteOpen,
    ddlTarget,
    inspectedCell,
    changePlanTabId,
    designerModal,
    cleanupModal,
    cleanupExecuting,
    ddlReportModal,
    sqlExportModal,
    sqlImportModal,
    dataExportModal,
    dataImportModal,
    confirmDialog,
    sshSecretPrompt,
    sshSecretSaveMode,
    hasNonDesignerModal,
    hasOpenModal,
    openNewConnectionModal,
    openEditConnectionModal,
    closeConnectionModal,
    openSettingsModal,
    closeSettingsModal,
    openCommandPalette,
    closeCommandPalette,
    toggleCommandPalette,
    openTableDdl,
    closeTableDdl,
    inspectCell,
    closeInspector,
    openChangePlanModal,
    closeChangePlanModal,
    registerDesignerModal,
    unregisterDesignerModal,
    openCleanupModal,
    closeCleanupModal,
    beginCleanupExecution,
    endCleanupExecution,
    openDdlReportModal,
    closeDdlReportModal,
    openSqlExportModal,
    closeSqlExportModal,
    openSqlImportModal,
    closeSqlImportModal,
    openDataExportModal,
    closeDataExportModal,
    openDataImportModal,
    closeDataImportModal,
    requestConfirm,
    resolveConfirm,
    requestSSHSecret,
    resolveSSHSecret,
    closeTopModal,
  }
})
