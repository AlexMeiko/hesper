import { defineStore } from 'pinia'
import { computed, reactive, ref } from 'vue'
import { api, parseAppError } from '@/api/client'
import {
  TransferKind,
  TransferStatus,
  type AppError,
  type TransferProgressEvent,
  type TransferResult,
} from '@/api/types'
import { t } from '@/i18n'
import { useUiStore } from './ui'

export interface ActiveTransferTask {
  taskId: string
  kind: TransferKind
  connectionId: string
  database: string
  schema: string
  table?: string
  filePath: string
  status: TransferStatus
  startedAt: number
  cancelRequested: boolean
  progress: TransferProgressEvent
  result: TransferResult | null
  error: AppError | null
}

export interface StartTransferTaskOptions {
  taskId: string
  kind: TransferKind
  connectionId: string
  database: string
  schema: string
  table?: string
  filePath: string
  totalTables?: number
  totalBytes?: number
}

export interface ImportOutcomeUnknownRecord {
  targetKey: string
  connectionId: string
  database: string
  schema: string
  table: string
  filePath: string
  recordedAt: number
}

export function makeImportTargetKey(
  connectionId: string,
  database: string,
  schema: string,
  table: string,
): string {
  return JSON.stringify([connectionId, database, schema, table])
}

function isTerminalTransferStatus(status: TransferStatus | undefined): boolean {
  return (
    status === TransferStatus.TransferStatusSucceeded ||
    status === TransferStatus.TransferStatusPartialFailed ||
    status === TransferStatus.TransferStatusFailed ||
    status === TransferStatus.TransferStatusCanceled ||
    status === TransferStatus.TransferStatusOutcomeUnknown
  )
}

function makeTaskId(kind: TransferKind): string {
  const prefix =
    kind === TransferKind.TransferKindExportSQL
      ? 'export'
      : kind === TransferKind.TransferKindImportSQL
        ? 'import'
        : kind === TransferKind.TransferKindExportData
          ? 'export-data'
          : 'import-data'
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return `${prefix}-${crypto.randomUUID()}`
  }
  return `${prefix}-${Date.now()}-${Math.random().toString(36).slice(2, 10)}`
}

/**
 * Tracks streaming SQL and CSV/JSON export/import tasks, live throttled Wails `transfer:progress` events,
 * cancellation requests, and active-transfer guards for disconnect / tab-close flows.
 */
export const useTransferStore = defineStore('transfer', () => {
  const tasks = reactive<Record<string, ActiveTransferTask>>({})
  const lastCompletedTaskId = ref<string>('')
  const unknownImportTargets = reactive<Record<string, ImportOutcomeUnknownRecord>>({})

  const activeTasks = computed<ActiveTransferTask[]>(() =>
    Object.values(tasks).filter((t) => t.status === TransferStatus.TransferStatusRunning),
  )

  const lastCompletedTask = computed<ActiveTransferTask | null>(() =>
    lastCompletedTaskId.value ? (tasks[lastCompletedTaskId.value] ?? null) : null,
  )

  function generateTaskId(kind: TransferKind): string {
    return makeTaskId(kind)
  }

  function startTask(opts: StartTransferTaskOptions): ActiveTransferTask {
    const task: ActiveTransferTask = {
      taskId: opts.taskId,
      kind: opts.kind,
      connectionId: opts.connectionId,
      database: opts.database,
      schema: opts.schema,
      table: opts.table ?? '',
      filePath: opts.filePath,
      status: TransferStatus.TransferStatusRunning,
      startedAt: Date.now(),
      cancelRequested: false,
      progress: {
        taskId: opts.taskId,
        kind: opts.kind,
        status: TransferStatus.TransferStatusRunning,
        currentObject: opts.table ?? '',
        completedTables: 0,
        totalTables: opts.totalTables ?? 0,
        rowsProcessed: 0,
        bytesProcessed: 0,
        totalBytes: opts.totalBytes ?? 0,
        executedStmts: 0,
        executedSucceededStmts: 0,
        failedStmts: 0,
        failedRows: 0,
        currentLine: 0,
      },
      result: null,
      error: null,
    }
    tasks[opts.taskId] = task
    return task
  }

  function applyProgressEvent(evt: TransferProgressEvent) {
    if (!evt || typeof evt.taskId !== 'string' || !evt.taskId) return
    const existing = tasks[evt.taskId]
    if (existing) {
      // Never let a late throttled `running` event overwrite a terminal task result.
      if (isTerminalTransferStatus(existing.status) && !isTerminalTransferStatus(evt.status)) {
        return
      }
      existing.progress = {
        ...existing.progress,
        ...evt,
      }
      if (!isTerminalTransferStatus(existing.status)) {
        existing.status = evt.status
      }
      return
    }
    tasks[evt.taskId] = {
      taskId: evt.taskId,
      kind: evt.kind,
      connectionId: '',
      database: '',
      schema: '',
      filePath: '',
      status: evt.status,
      startedAt: Date.now(),
      cancelRequested: false,
      progress: { ...evt },
      result: null,
      error: null,
    }
  }

  function finishTask(taskId: string, result: TransferResult) {
    const task = tasks[taskId]
    if (!task) return
    task.status = result.status
    task.result = result
    task.error = null
    task.progress = {
      ...task.progress,
      status: result.status,
      completedTables:
        typeof result.tablesExported === 'number' && result.tablesExported > 0
          ? result.tablesExported
          : task.progress.completedTables,
      rowsProcessed:
        typeof result.rowsExported === 'number' && result.rowsExported > 0
          ? result.rowsExported
          : typeof result.rowsImported === 'number' && result.rowsImported > 0
            ? result.rowsImported
            : task.progress.rowsProcessed,
      bytesProcessed:
        typeof result.bytesWritten === 'number' && result.bytesWritten > 0
          ? result.bytesWritten
          : task.progress.bytesProcessed,
      executedStmts:
        typeof result.executedStmts === 'number' ? result.executedStmts : task.progress.executedStmts,
      executedSucceededStmts:
        typeof result.executedSucceededStmts === 'number'
          ? result.executedSucceededStmts
          : task.progress.executedSucceededStmts,
      failedStmts: typeof result.failedStmts === 'number' ? result.failedStmts : task.progress.failedStmts,
      failedRows: typeof result.failedRows === 'number' ? result.failedRows : task.progress.failedRows,
    }
    lastCompletedTaskId.value = taskId
  }

  function failTask(taskId: string, error: AppError) {
    const task = tasks[taskId]
    if (!task) return
    task.status = TransferStatus.TransferStatusFailed
    task.error = error
    task.progress = {
      ...task.progress,
      status: TransferStatus.TransferStatusFailed,
    }
    lastCompletedTaskId.value = taskId
  }

  async function cancelTransfer(taskId: string): Promise<boolean> {
    const task = tasks[taskId]
    if (task) {
      task.cancelRequested = true
    }
    try {
      const canceled = await api.cancelTransfer(taskId)
      if (!canceled && task) {
        task.cancelRequested = false
      }
      return canceled
    } catch (err) {
      if (task) {
        task.cancelRequested = false
      }
      const appErr = parseAppError(err)
      useUiStore().notify('warning', t('tools.transfer.cancelFailed'), appErr.message)
      return false
    }
  }

  async function cancelActiveTransfers(connectionId?: string): Promise<void> {
    const targets = activeTasks.value.filter((t) => !connectionId || t.connectionId === connectionId)
    await Promise.allSettled(targets.map((t) => cancelTransfer(t.taskId)))
  }

  function getTask(taskId: string): ActiveTransferTask | undefined {
    return tasks[taskId]
  }

  function isTaskRunning(taskId: string): boolean {
    return tasks[taskId]?.status === TransferStatus.TransferStatusRunning
  }

  function hasActiveTransfers(connectionId?: string): boolean {
    return activeTasks.value.some((t) => !connectionId || t.connectionId === connectionId)
  }

  function hasActiveTransfersByKind(kind: TransferKind, connectionId?: string): boolean {
    return activeTasks.value.some(
      (t) => t.kind === kind && (!connectionId || t.connectionId === connectionId),
    )
  }

  function hasActiveTransfersForScope(connectionId: string, database?: string): boolean {
    return activeTasks.value.some(
      (t) => t.connectionId === connectionId && (!database || !t.database || t.database === database),
    )
  }

  function clearTask(taskId: string) {
    delete tasks[taskId]
    if (lastCompletedTaskId.value === taskId) {
      lastCompletedTaskId.value = ''
    }
  }

  function markImportTargetUnknown(target: {
    connectionId: string
    database: string
    schema: string
    table: string
    filePath?: string
  }) {
    const targetKey = makeImportTargetKey(target.connectionId, target.database, target.schema, target.table)
    unknownImportTargets[targetKey] = {
      targetKey,
      connectionId: target.connectionId,
      database: target.database,
      schema: target.schema,
      table: target.table,
      filePath: target.filePath ?? '',
      recordedAt: Date.now(),
    }
  }

  function getImportTargetUnknown(target: {
    connectionId: string
    database: string
    schema: string
    table: string
  }): ImportOutcomeUnknownRecord | undefined {
    const targetKey = makeImportTargetKey(target.connectionId, target.database, target.schema, target.table)
    return unknownImportTargets[targetKey]
  }

  function clearImportTargetUnknown(target: {
    connectionId: string
    database: string
    schema: string
    table: string
  }) {
    const targetKey = makeImportTargetKey(target.connectionId, target.database, target.schema, target.table)
    delete unknownImportTargets[targetKey]
  }

  return {
    tasks,
    activeTasks,
    lastCompletedTask,
    unknownImportTargets,
    generateTaskId,
    startTask,
    applyProgressEvent,
    finishTask,
    failTask,
    cancelTransfer,
    cancelActiveTransfers,
    getTask,
    isTaskRunning,
    hasActiveTransfers,
    hasActiveTransfersByKind,
    hasActiveTransfersForScope,
    clearTask,
    markImportTargetUnknown,
    getImportTargetUnknown,
    clearImportTargetUnknown,
  }
})
