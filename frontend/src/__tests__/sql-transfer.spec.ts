import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { api } from '@/api/client'
import {
  EngineType,
  ErrorCode,
  StepOutcome,
  TransferKind,
  TransferStatus,
  type ExportSQLPreview,
  type ImportSQLPreview,
  type OperationTargetSnapshot,
  type TransferProgressEvent,
  type TransferResult,
} from '@/api/types'
import App from '@/App.vue'
import DatabaseOverviewView from '@/components/DatabaseOverviewView.vue'
import ExplorerSidebar from '@/components/ExplorerSidebar.vue'
import SqlExportModal from '@/components/SqlExportModal.vue'
import SqlImportModal from '@/components/SqlImportModal.vue'
import { useConnectionsStore } from '@/stores/connections'
import { useSchemaStore } from '@/stores/schema'
import { useTransferStore } from '@/stores/transfer'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore } from '@/stores/workspace'
import * as clipboard from '@/utils/clipboard'
import { makeConn, makeConnectResult, mockVirtualViewport } from './testHelpers'

enableAutoUnmount(afterEach)

function pgSnapshot(overrides: Partial<OperationTargetSnapshot> = {}): OperationTargetSnapshot {
  return {
    connectionId: 'pg-1',
    configVersion: 1,
    lifecycleEpoch: 1,
    engine: EngineType.EnginePostgres,
    host: '127.0.0.1',
    port: 5432,
    database: 'app_db',
    schema: 'app',
    readOnly: false,
    ...overrides,
  }
}

describe('Phase 3.2 Streaming SQL Export & Import UI (Gate 3)', () => {
  let restoreViewport: () => void

  beforeEach(() => {
    setActivePinia(createPinia())
    restoreViewport = mockVirtualViewport(1000, 700)
  })

  afterEach(() => {
    restoreViewport()
    vi.restoreAllMocks()
  })

  it('SqlExportModal previews exportability, adds missing FK parents in one click, gates DROP on DDL, tracks live progress/cancel, and handles ERR_PLAN_INVALIDATED', async () => {
    const conns = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const transferStore = useTransferStore()
    const ui = useUiStore()

    const connId = 'pg-1'
    conns.connections = [
      makeConn({
        id: connId,
        name: 'PG Primary',
        driver: EngineType.EnginePostgres,
        envColor: 'green',
        readOnly: false,
        params: { host: '127.0.0.1', port: 5432, username: 'postgres', defaultDatabase: 'app_db', tls: { mode: 'disable' } },
      }),
    ]
    conns.activeMap[connId] = makeConnectResult({
      connectionId: connId,
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'app',
      capabilities: {
        ...makeConnectResult().capabilities,
        hasDatabases: true,
        hasSchemas: true,
        supportsViews: true,
        supportsMatViews: true,
        supportsSequences: true,
      },
    })
    schemaStore.objectsMap[schemaStore.objKey(connId, 'app_db', 'app')] = {
      tables: [
        { database: 'app_db', schema: 'app', name: 'parent', oid: 101, engine: 'heap', estimatedRows: 2 },
        { database: 'app_db', schema: 'app', name: 'child', oid: 102, engine: 'heap', estimatedRows: 5 },
      ],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }

    const previewSpy = vi
      .spyOn(api, 'previewExportSQL')
      // 1. Initial open with only ['child']: unsupported object + missing parent + cross-schema parent + snapshot warning
      .mockResolvedValueOnce({
        targetSnapshot: pgSnapshot(),
        unsupportedObjects: [{ table: 'child', reasons: ['存在排他约束 (contype = x)'] }],
        externalFkParents: ['parent'],
        crossSchemaFkParents: ['shared.tenants'],
        snapshotWarnings: ['PostgreSQL 序列值不受表数据 MVCC 快照约束，将按导出读取时刻同步 (last_value, is_called)'],
        canExport: false,
      } satisfies ExportSQLPreview)
      // 2. After clicking one-click 补选缺失父表 -> ['child', 'parent'] clean & exportable
      .mockResolvedValueOnce({
        targetSnapshot: pgSnapshot(),
        unsupportedObjects: [],
        externalFkParents: [],
        crossSchemaFkParents: ['shared.tenants'],
        snapshotWarnings: ['PostgreSQL 序列值不受表数据 MVCC 快照约束，将按导出读取时刻同步 (last_value, is_called)'],
        canExport: true,
      } satisfies ExportSQLPreview)
      // 3. After toggling IncludeDDL off
      .mockResolvedValueOnce({
        targetSnapshot: pgSnapshot(),
        canExport: true,
      } satisfies ExportSQLPreview)
      // 4. After toggling IncludeDDL back on
      .mockResolvedValueOnce({
        targetSnapshot: pgSnapshot(),
        canExport: true,
      } satisfies ExportSQLPreview)
      // 5. After ERR_PLAN_INVALIDATED -> clicking 重新预览
      .mockResolvedValueOnce({
        targetSnapshot: pgSnapshot({ configVersion: 2 }),
        canExport: true,
      } satisfies ExportSQLPreview)

    vi.spyOn(api, 'pickExportSQLPath').mockResolvedValueOnce('/tmp/app_export.sql')

    let resolveExport!: (res: TransferResult) => void
    const exportSpy = vi
      .spyOn(api, 'exportTablesSQL')
      .mockImplementationOnce(
        () =>
          new Promise<TransferResult>((resolve) => {
            resolveExport = resolve
          }),
      )
      .mockRejectedValueOnce({
        code: ErrorCode.ErrPlanInvalidated,
        message: '连接配置在预览后已变化，请重新预览后再导出',
        retrySafe: false,
      })
    const cancelSpy = vi.spyOn(api, 'cancelTransfer').mockResolvedValue(true)

    ui.openSqlExportModal({ connectionId: connId, database: 'app_db', schema: 'app', tables: ['child'] })
    const modal = mount(SqlExportModal, { global: { stubs: { teleport: true } } })
    await flushPromises()

    expect(previewSpy).toHaveBeenCalledTimes(1)
    expect(modal.get('[data-testid="export-unsupported-banner"]').text()).toContain('排他约束')
    expect(modal.get('[data-testid="export-external-fk-banner"]').text()).toContain('parent')
    expect(modal.get('[data-testid="export-cross-schema-fk-banner"]').text()).toContain('shared.tenants')
    expect(modal.get('[data-testid="export-snapshot-warnings"]').text()).toContain('MVCC')
    expect((modal.get('[data-testid="export-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // One-click add missing same-schema parent triggers fresh PreviewExportSQL with ['child', 'parent']
    await modal.get('[data-testid="export-add-missing-parents-btn"]').trigger('click')
    await flushPromises()
    expect(previewSpy).toHaveBeenCalledTimes(2)
    expect(previewSpy.mock.calls[1][0].tables).toEqual(['child', 'parent'])
    expect(modal.find('[data-testid="export-unsupported-banner"]').exists()).toBe(false)
    expect(modal.find('[data-testid="export-external-fk-banner"]').exists()).toBe(false)

    // DROP TABLE IF EXISTS enabled when IncludeDDL=true, auto-cleared & disabled when IncludeDDL=false
    const ddlCheck = modal.get('[data-testid="export-opt-ddl"]')
    const dropCheck = modal.get('[data-testid="export-opt-drop"]')
    expect((dropCheck.element as HTMLInputElement).disabled).toBe(false)
    await dropCheck.setValue(true)
    expect((dropCheck.element as HTMLInputElement).checked).toBe(true)

    await ddlCheck.setValue(false)
    await flushPromises()
    expect((dropCheck.element as HTMLInputElement).checked).toBe(false)
    expect((dropCheck.element as HTMLInputElement).disabled).toBe(true)

    await ddlCheck.setValue(true)
    await flushPromises()
    expect((dropCheck.element as HTMLInputElement).disabled).toBe(false)

    // Pick destination file path -> unlocks Start Export
    await modal.get('[data-testid="export-pick-path-btn"]').trigger('click')
    await flushPromises()
    expect((modal.get('[data-testid="export-file-path-input"]').element as HTMLInputElement).value).toBe('/tmp/app_export.sql')
    expect((modal.get('[data-testid="export-submit-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    // Start export -> live progress + cancel button + Esc guard while running
    await modal.get('[data-testid="export-submit-btn"]').trigger('click')
    await nextTick()
    expect(exportSpy).toHaveBeenCalledTimes(1)
    const sentReq = exportSpy.mock.calls[0][0]
    expect(sentReq.targetSnapshot).toEqual(pgSnapshot())
    expect(sentReq.tables).toEqual(['child', 'parent'])
    expect(transferStore.hasActiveTransfers(connId)).toBe(true)

    // Esc cannot close export modal while running
    expect(ui.closeTopModal()).toBe(true)
    expect(ui.sqlExportModal).not.toBeNull()

    // Feed live progress event from Wails event bus
    transferStore.applyProgressEvent({
      taskId: sentReq.taskId,
      kind: TransferKind.TransferKindExportSQL,
      status: TransferStatus.TransferStatusRunning,
      currentObject: 'parent',
      completedTables: 1,
      totalTables: 2,
      rowsProcessed: 42,
      bytesProcessed: 2048,
    })
    await nextTick()
    expect(modal.get('[data-testid="export-progress-panel"]').text()).toContain('parent')
    expect(modal.get('[data-testid="export-progress-panel"]').text()).toContain('1 / 2')
    expect(modal.get('[data-testid="export-progress-panel"]').text()).toContain('42')

    // Click Cancel -> calls api.cancelTransfer(taskId)
    await modal.get('[data-testid="export-cancel-btn"]').trigger('click')
    await flushPromises()
    expect(cancelSpy).toHaveBeenCalledWith(sentReq.taskId)

    // Resolve export as canceled -> terminal result rendered, late running event ignored
    resolveExport({
      taskId: sentReq.taskId,
      kind: TransferKind.TransferKindExportSQL,
      status: TransferStatus.TransferStatusCanceled,
      filePath: '/tmp/app_export.sql',
      durationMs: 320,
      tablesExported: 1,
      rowsExported: 42,
      bytesWritten: 0,
    })
    await flushPromises()
    expect(transferStore.hasActiveTransfers(connId)).toBe(false)
    expect(modal.get('[data-testid="export-result-panel"]').text()).toContain('已取消')

    // Late throttled running event must not resurrect completed task
    transferStore.applyProgressEvent({
      taskId: sentReq.taskId,
      kind: TransferKind.TransferKindExportSQL,
      status: TransferStatus.TransferStatusRunning,
      bytesProcessed: 4096,
    })
    expect(transferStore.hasActiveTransfers(connId)).toBe(false)

    // Second submit hits ERR_PLAN_INVALIDATED -> banner + 重新预览 works
    await modal.get('[data-testid="export-submit-btn"]').trigger('click')
    await flushPromises()
    expect(modal.get('[data-testid="export-invalidated-banner"]').text()).toContain('重新预览')
    expect((modal.get('[data-testid="export-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    await modal.get('[data-testid="export-repreview-btn"]').trigger('click')
    await flushPromises()
    expect(previewSpy).toHaveBeenCalledTimes(5)
    expect(modal.find('[data-testid="export-invalidated-banner"]').exists()).toBe(false)
    expect((modal.get('[data-testid="export-submit-btn"]').element as HTMLButtonElement).disabled).toBe(false)
  })

  it('SqlImportModal enforces prod confirmTarget gate with Cancel default focus, blocks read-only, handles ERR_PLAN_INVALIDATED, renders honest 执行成功语句数 / 事务性改动已回滚 / outcome_unknown copy, and refreshes schemaStore', async () => {
    const conns = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const transferStore = useTransferStore()
    const ui = useUiStore()

    const connId = 'pg-prod'
    conns.connections = [
      makeConn({
        id: connId,
        name: 'Prod PG',
        driver: EngineType.EnginePostgres,
        envColor: 'red',
        readOnly: false,
        params: { host: '10.0.0.5', port: 5432, username: 'postgres', defaultDatabase: 'prod_db', tls: { mode: 'verify-full' } },
      }),
    ]
    conns.activeMap[connId] = makeConnectResult({
      connectionId: connId,
      detectedType: EngineType.EnginePostgres,
      currentDb: 'prod_db',
      currentSchema: 'public',
      capabilities: {
        ...makeConnectResult().capabilities,
        hasDatabases: true,
        hasSchemas: true,
        supportsViews: true,
        supportsMatViews: true,
        supportsSequences: true,
      },
    })

    const loadDbsSpy = vi.spyOn(schemaStore, 'loadDatabases').mockResolvedValue([])
    const loadSchemasSpy = vi.spyOn(schemaStore, 'loadSchemas').mockResolvedValue(['public'])
    const loadObjsSpy = vi.spyOn(schemaStore, 'loadObjects').mockResolvedValue(null)
    const writeClipSpy = vi.spyOn(clipboard, 'copyToClipboard').mockResolvedValue(true)

    const previewPayload: ImportSQLPreview = {
      targetSnapshot: pgSnapshot({ connectionId: connId, database: 'prod_db', schema: 'public' }),
      filePath: '/tmp/dump.sql',
      fileSizeBytes: 12_288,
      fileModTimeNs: '1733300000123456789',
      fileHeadSha256: 'deadbeef0123456789abcdef',
      startingDb: 'prod_db',
      startingSchema: 'public',
      previewText: 'BEGIN;\nINSERT INTO "public"."orders" VALUES (1);\n',
      previewTruncated: true,
      confirmTarget: 'prod_db',
      warnings: ['文件包含多条 DML/DDL 语句，请核对目标库后再执行'],
    }
    vi.spyOn(api, 'pickImportSQLFile').mockResolvedValue('/tmp/dump.sql')
    const previewImportSpy = vi
      .spyOn(api, 'previewImportSQL')
      .mockResolvedValueOnce(previewPayload)
      .mockResolvedValueOnce({
        ...previewPayload,
        targetSnapshot: pgSnapshot({ connectionId: connId, database: 'prod_db', schema: 'public', configVersion: 2 }),
      })

    let resolveImport!: (res: TransferResult) => void
    const importSpy = vi
      .spyOn(api, 'importSQLFile')
      // 1st attempt: ERR_PLAN_INVALIDATED
      .mockRejectedValueOnce({
        code: ErrorCode.ErrPlanInvalidated,
        message: '连接目标已变更为另一数据库，已阻止导入',
        retrySafe: false,
      })
      // 2nd attempt: live progress -> outcome_unknown + txRolledBackOnError=false + errors
      .mockImplementationOnce(
        () =>
          new Promise<TransferResult>((resolve) => {
            resolveImport = resolve
          }),
      )
      // 3rd attempt: explicit tx rollback on error
      .mockResolvedValueOnce({
        taskId: 'import-rb',
        kind: TransferKind.TransferKindImportSQL,
        status: TransferStatus.TransferStatusFailed,
        filePath: '/tmp/dump.sql',
        durationMs: 95,
        executedStmts: 2,
        executedSucceededStmts: 1,
        failedStmts: 1,
        txRolledBackOnError: true,
        uncommittedTxRolledBack: false,
        errors: [
          {
            index: 2,
            line: 14,
            sqlPreview: "INSERT INTO t VALUES ('bad')",
            errorCode: ErrorCode.ErrSQLSyntax,
            message: 'invalid input syntax for type integer',
            outcome: StepOutcome.StepRolledBack,
          },
        ],
      })

    ui.openSqlImportModal({ connectionId: connId, database: 'prod_db', schema: 'public' })
    const modal = mount(SqlImportModal, {
      attachTo: document.body,
      global: { stubs: { teleport: true } },
    })
    await flushPromises()

    // Explicit no-schema-remapping + USE/SET search_path warning is always visible
    const scopeWarning = modal.get('[data-testid="import-scope-warning"]').text()
    expect(scopeWarning).toContain('不做 Schema 重映射')
    expect(scopeWarning).toContain('USE')
    expect(scopeWarning).toContain('SET search_path')

    // Pick file -> runs PreviewImportSQL, displays bounded preview & focuses Cancel on prod!
    await modal.get('[data-testid="import-pick-file-btn"]').trigger('click')
    await flushPromises()
    expect(previewImportSpy).toHaveBeenCalledTimes(1)
    expect(modal.get('[data-testid="import-file-path"]').text()).toBe('/tmp/dump.sql')
    expect(modal.get('[data-testid="import-file-size"]').text()).toContain('12.0 KB')
    expect(modal.get('[data-testid="import-preview-text"]').text()).toContain('INSERT INTO "public"."orders"')
    expect(document.activeElement).toBe(modal.get('[data-testid="import-close-btn"]').element)

    // Production confirmTarget gate blocks submit until exact match
    const submitBtn = modal.get('[data-testid="import-submit-btn"]')
    expect((submitBtn.element as HTMLButtonElement).disabled).toBe(true)
    await modal.get('[data-testid="import-prod-confirm-input"]').setValue('wrong_db')
    expect((submitBtn.element as HTMLButtonElement).disabled).toBe(true)
    await modal.get('[data-testid="import-prod-confirm-input"]').setValue('prod_db')
    expect((submitBtn.element as HTMLButtonElement).disabled).toBe(false)

    // 1st submit -> ERR_PLAN_INVALIDATED prompts re-preview
    await submitBtn.trigger('click')
    await flushPromises()
    expect(modal.get('[data-testid="import-invalidated-banner"]').text()).toContain('已阻止导入')
    expect((submitBtn.element as HTMLButtonElement).disabled).toBe(true)

    await modal.get('[data-testid="import-repreview-btn"]').trigger('click')
    await flushPromises()
    expect(previewImportSpy).toHaveBeenCalledTimes(2)
    expect(modal.find('[data-testid="import-invalidated-banner"]').exists()).toBe(false)
    expect((submitBtn.element as HTMLButtonElement).disabled).toBe(true)
    await modal.get('[data-testid="import-prod-confirm-input"]').setValue('prod_db')
    expect((submitBtn.element as HTMLButtonElement).disabled).toBe(false)

    // 2nd submit -> live progress shows 执行成功语句数 (NEVER 已提交数!) and forwards file identity fields
    await submitBtn.trigger('click')
    await nextTick()
    expect(importSpy).toHaveBeenCalledTimes(2)
    const sentReq = importSpy.mock.calls[1][0]
    expect(sentReq.expectedFileSizeBytes).toBe(12_288)
    expect(sentReq.expectedFileModTimeNs).toBe('1733300000123456789')
    expect(sentReq.expectedFileHeadSha256).toBe('deadbeef0123456789abcdef')
    transferStore.applyProgressEvent({
      taskId: sentReq.taskId,
      kind: TransferKind.TransferKindImportSQL,
      status: TransferStatus.TransferStatusRunning,
      bytesProcessed: 6144,
      totalBytes: 12_288,
      executedStmts: 5,
      executedSucceededStmts: 5,
      failedStmts: 0,
      currentLine: 42,
    })
    await nextTick()
    const progressText = modal.get('[data-testid="import-progress-panel"]').text()
    expect(progressText).toContain('执行成功语句数: 5')
    expect(progressText).not.toContain('已提交数')

    // Complete as outcome_unknown -> red alert with statement index & line + copy errors + schemaStore refresh!
    resolveImport({
      taskId: sentReq.taskId,
      kind: TransferKind.TransferKindImportSQL,
      status: TransferStatus.TransferStatusOutcomeUnknown,
      filePath: '/tmp/dump.sql',
      durationMs: 410,
      executedStmts: 6,
      executedSucceededStmts: 5,
      failedStmts: 0,
      requireInspectDdl: true,
      unknownStmtIndex: 6,
      unknownStmtLine: 88,
      errors: [
        {
          index: 6,
          line: 88,
          sqlPreview: 'COMMIT',
          errorCode: ErrorCode.ErrCommitOutcomeUnknown,
          message: '连接在收到最终回执前中断',
          outcome: StepOutcome.StepOutcomeUnknown,
        },
      ],
    })
    await flushPromises()

    const resultPanelText = modal.get('[data-testid="import-result-panel"]').text()
    expect(resultPanelText).toContain('执行成功语句数: 5')
    expect(resultPanelText).not.toContain('已提交数')
    const unknownBanner = modal.get('[data-testid="import-outcome-unknown-banner"]').text()
    expect(unknownBanner).toContain('#6')
    expect(unknownBanner).toContain('第 88 行')

    await modal.get('[data-testid="import-copy-errors-btn"]').trigger('click')
    await flushPromises()
    expect(writeClipSpy).toHaveBeenCalledTimes(1)
    expect(writeClipSpy.mock.calls[0][0]).toContain('#6')
    expect(writeClipSpy.mock.calls[0][0]).toContain('Line 88')

    // Schema caches refreshed automatically after import completes
    expect(loadDbsSpy).toHaveBeenCalledWith(connId, true)
    expect(loadSchemasSpy).toHaveBeenCalledWith(connId, 'prod_db', true)
    expect(loadObjsSpy).toHaveBeenCalledWith(connId, 'prod_db', 'public', true)

    // After outcome_unknown, submit stays LOCKED until user explicitly acknowledges manual DB inspection!
    expect((submitBtn.element as HTMLButtonElement).disabled).toBe(true)
    await modal.get('[data-testid="import-outcome-unknown-ack"]').setValue(true)
    expect((submitBtn.element as HTMLButtonElement).disabled).toBe(false)

    // 3rd submit -> explicit tx error rollback strictly displays 「事务性改动已回滚」
    await submitBtn.trigger('click')
    await flushPromises()
    expect(modal.get('[data-testid="import-tx-rolled-back-notice"]').text()).toContain('事务性改动已回滚')
    expect(modal.get('[data-testid="import-result-panel"]').text()).not.toContain('已提交数')

    // Read-only connection blocks import clearly
    conns.connections[0].readOnly = true
    await nextTick()
    expect(modal.get('[data-testid="import-readonly-banner"]').text()).toContain('只读连接已拦截 SQL 导入')
    expect((modal.get('[data-testid="import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    ui.closeSqlImportModal()
  })

  it('wires Overview & Explorer SQL export/import entry points for all 5 engines including Oracle RW/RO export unlock and RO import guard', async () => {
    const conns = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const ws = useWorkspaceStore()
    const ui = useUiStore()

    const mysqlId = 'mysql-1'
    const oraId = 'ora-1'
    conns.connections = [
      makeConn({ id: mysqlId, name: 'MySQL Local', driver: EngineType.EngineMySQL, readOnly: false }),
      makeConn({ id: oraId, name: 'Oracle RW', driver: EngineType.EngineOracle, readOnly: false }),
    ]
    conns.activeMap[mysqlId] = makeConnectResult({
      connectionId: mysqlId,
      detectedType: EngineType.EngineMySQL,
      currentDb: 'shop',
      capabilities: {
        ...makeConnectResult().capabilities,
        hasDatabases: true,
        hasSchemas: false,
        supportsViews: true,
        supportsMatViews: false,
        supportsSequences: false,
      },
    })
    conns.activeMap[oraId] = makeConnectResult({
      connectionId: oraId,
      detectedType: EngineType.EngineOracle,
      currentDb: 'FREEPDB1',
      currentSchema: 'HESPER_OWNER',
      capabilities: {
        ...makeConnectResult().capabilities,
        hasDatabases: true,
        fixedDatabase: true,
        hasSchemas: true,
        supportsViews: true,
        supportsMatViews: true,
        supportsSequences: true,
        viewsDefinitionOnly: true,
        restrictedReadOnlyQuery: true,
      },
    })

    schemaStore.setDatabases(mysqlId, [{ name: 'shop', isSystem: false }])
    schemaStore.setDatabases(oraId, [{ name: 'FREEPDB1', isSystem: false }])
    schemaStore.schemasMap[schemaStore.dbKey(oraId, 'FREEPDB1')] = ['HESPER_OWNER']
    vi.spyOn(api, 'listDatabases').mockResolvedValue([{ name: 'shop', isSystem: false }])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([{ name: 'HESPER_OWNER' }])
    vi.spyOn(api, 'listTables').mockImplementation(async (connId) =>
      connId === mysqlId
        ? [
            { database: 'shop', schema: '', name: 'users', engine: 'InnoDB', estimatedRows: 10 },
            { database: 'shop', schema: '', name: 'orders', engine: 'InnoDB', estimatedRows: 20 },
          ]
        : [{ database: 'FREEPDB1', schema: 'HESPER_OWNER', name: 'ORDERS', engine: 'Heap', estimatedRows: 2 }],
    )
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue({ database: 'shop', schema: '', tables: {} })

    // MySQL Overview: Export / Import / Batch Export / Row menu Export all enabled and open modals
    const mysqlTab = (await ws.openDatabaseOverview(mysqlId, 'shop', ''))!
    const mysqlOverview = mount(DatabaseOverviewView, { props: { tab: mysqlTab, active: true } })
    await flushPromises()

    expect((mysqlOverview.get('[data-testid="overview-export-sql-btn"]').element as HTMLButtonElement).disabled).toBe(false)
    expect((mysqlOverview.get('[data-testid="overview-import-sql-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    await mysqlOverview.get('[data-testid="overview-row-check-users"]').trigger('change')
    await mysqlOverview.get('[data-testid="overview-batch-export-sql"]').trigger('click')
    expect(ui.sqlExportModal).toEqual({ connectionId: mysqlId, database: 'shop', schema: '', tables: ['users'] })
    ui.closeSqlExportModal()

    // Filtering out the selected row ('users') must STILL export ['users'] on header button (NOT silently all tables!)
    await mysqlOverview.get('[data-testid="overview-search-input"]').setValue('orders')
    await nextTick()
    await mysqlOverview.get('[data-testid="overview-export-sql-btn"]').trigger('click')
    expect(ui.sqlExportModal).toEqual({ connectionId: mysqlId, database: 'shop', schema: '', tables: ['users'] })
    ui.closeSqlExportModal()
    await mysqlOverview.get('[data-testid="overview-search-input"]').setValue('')
    await nextTick()

    await mysqlOverview.get('[data-testid="overview-import-sql-btn"]').trigger('click')
    expect(ui.sqlImportModal).toEqual({ connectionId: mysqlId, database: 'shop', schema: '' })
    ui.closeSqlImportModal()
    mysqlOverview.unmount()

    // Oracle RW Overview: Export & Import enabled; Oracle RO Overview: Export still enabled while Import is disabled with RO tooltip
    const oraTab = (await ws.openDatabaseOverview(oraId, 'FREEPDB1', 'HESPER_OWNER'))!
    const oraOverview = mount(DatabaseOverviewView, { props: { tab: oraTab, active: true } })
    await flushPromises()

    const oraExportBtn = oraOverview.get('[data-testid="overview-export-sql-btn"]')
    const oraImportBtn = oraOverview.get('[data-testid="overview-import-sql-btn"]')
    expect((oraExportBtn.element as HTMLButtonElement).disabled).toBe(false)
    expect((oraImportBtn.element as HTMLButtonElement).disabled).toBe(false)

    await oraExportBtn.trigger('click')
    expect(ui.sqlExportModal).toEqual({ connectionId: oraId, database: 'FREEPDB1', schema: 'HESPER_OWNER', tables: ['ORDERS'] })
    ui.closeSqlExportModal()

    await oraImportBtn.trigger('click')
    expect(ui.sqlImportModal).toEqual({ connectionId: oraId, database: 'FREEPDB1', schema: 'HESPER_OWNER' })
    ui.closeSqlImportModal()

    // Flip Oracle connection to read-only -> Export remains enabled, Import becomes disabled with RO tooltip!
    conns.connections[1].readOnly = true
    await nextTick()
    expect((oraExportBtn.element as HTMLButtonElement).disabled).toBe(false)
    expect((oraImportBtn.element as HTMLButtonElement).disabled).toBe(true)
    expect(oraImportBtn.attributes('title')).toContain('只读模式')
    oraOverview.unmount()

    // ExplorerSidebar table context menu: MySQL and Oracle (even RO) both enable 导出 SQL 文件
    const sidebar = mount(ExplorerSidebar)
    const connChevrons = sidebar.findAll('[data-testid="explorer-conn-chevron"]')
    await connChevrons[0].trigger('click')
    await flushPromises()
    const dbChevrons = sidebar.findAll('[data-testid="explorer-db-chevron"]')
    await dbChevrons[0].trigger('click')
    await flushPromises()

    const mysqlTableRow = sidebar.findAll('[title]').find((el) => el.attributes('title')?.startsWith('users - '))!
    await mysqlTableRow.trigger('contextmenu')
    await nextTick()
    const mysqlCtxExport = sidebar.get('[data-testid="explorer-ctx-export-sql"]')
    expect((mysqlCtxExport.element as HTMLButtonElement).disabled).toBe(false)
    await mysqlCtxExport.trigger('click')
    expect(ui.sqlExportModal).toEqual({ connectionId: mysqlId, database: 'shop', schema: '', tables: ['users'] })
    ui.closeSqlExportModal()

    // Expand Oracle connection -> FREEPDB1 -> HESPER_OWNER -> ORDERS context menu
    const allConnChevrons = sidebar.findAll('[data-testid="explorer-conn-chevron"]')
    await allConnChevrons[1].trigger('click')
    await flushPromises()
    const allDbChevrons = sidebar.findAll('[data-testid="explorer-db-chevron"]')
    await allDbChevrons[allDbChevrons.length - 1].trigger('click')
    await flushPromises()
    const schemaChevrons = sidebar.findAll('[data-testid="explorer-schema-chevron"]')
    if (schemaChevrons[0] && schemaChevrons[0].attributes('aria-expanded') !== 'true') {
      await schemaChevrons[0].trigger('click')
      await flushPromises()
    }

    const oraTableRow = sidebar.findAll('[title]').find((el) => el.attributes('title')?.startsWith('ORDERS - '))!
    await oraTableRow.trigger('contextmenu')
    await nextTick()
    const oraCtxExport = sidebar.get('[data-testid="explorer-ctx-export-sql"]')
    expect((oraCtxExport.element as HTMLButtonElement).disabled).toBe(false)
    await oraCtxExport.trigger('click')
    expect(ui.sqlExportModal).toEqual({ connectionId: oraId, database: 'FREEPDB1', schema: 'HESPER_OWNER', tables: ['ORDERS'] })
    ui.closeSqlExportModal()
    sidebar.unmount()
  })

  it('subscribes transfer:progress in App.vue and guards connection disconnect and overview tab close when a transfer is active', async () => {
    let progressHandler: ((evt: TransferProgressEvent) => void) | null = null
    const unsubSpy = vi.fn()
    vi.spyOn(api, 'listConnections').mockResolvedValue([])
    vi.spyOn(api, 'onSessionStateChanged').mockReturnValue(() => {})
    vi.spyOn(api, 'onTransferProgress').mockImplementation((cb) => {
      progressHandler = cb
      return unsubSpy
    })
    const cancelSpy = vi.spyOn(api, 'cancelTransfer').mockResolvedValue(true)
    const disconnectSpy = vi.spyOn(api, 'disconnect').mockResolvedValue(undefined)

    const app = mount(App, { global: { stubs: { teleport: true } } })
    await flushPromises()
    expect(progressHandler).not.toBeNull()

    const conns = useConnectionsStore()
    const ws = useWorkspaceStore()
    const transferStore = useTransferStore()
    const ui = useUiStore()

    const connId = 'pg-guard'
    conns.connections = [makeConn({ id: connId, name: 'PG Guard', driver: EngineType.EnginePostgres })]
    conns.activeMap[connId] = makeConnectResult({ connectionId: connId, detectedType: EngineType.EnginePostgres, currentDb: 'guard_db' })

    transferStore.startTask({
      taskId: 'exp-active-1',
      kind: TransferKind.TransferKindExportSQL,
      connectionId: connId,
      database: 'guard_db',
      schema: 'public',
      filePath: '/tmp/guard.sql',
      totalTables: 3,
    })

    // Event delivered via App.vue subscription updates useTransferStore reactively
    progressHandler!({
      taskId: 'exp-active-1',
      kind: TransferKind.TransferKindExportSQL,
      status: TransferStatus.TransferStatusRunning,
      currentObject: 'orders',
      completedTables: 2,
      totalTables: 3,
      rowsProcessed: 150,
      bytesProcessed: 8192,
    })
    expect(transferStore.getTask('exp-active-1')?.progress.currentObject).toBe('orders')
    expect(transferStore.getTask('exp-active-1')?.progress.rowsProcessed).toBe(150)

    // Guard 1: Closing OverviewTab with confirmDirty prompts confirm; declining keeps tab open, confirming closes it
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([{ name: 'public' }])
    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue({ database: 'guard_db', schema: 'public', tables: {} })
    const ovTab = (await ws.openDatabaseOverview(connId, 'guard_db', 'public'))!
    const confirmSpy = vi.spyOn(ui, 'requestConfirm').mockResolvedValueOnce(false)
    await ws.closeTab(ovTab.id, { confirmDirty: true })
    expect(confirmSpy).toHaveBeenCalledTimes(1)
    expect(ws.tabs.some((t) => t.id === ovTab.id)).toBe(true)

    // Guard 2: Disconnecting connection with active transfer prompts confirm; declining aborts disconnect
    confirmSpy.mockResolvedValueOnce(false)
    const declined = await conns.disconnect(connId, { confirmActiveTransfer: true })
    expect(declined).toBe(false)
    expect(cancelSpy).not.toHaveBeenCalled()
    expect(disconnectSpy).not.toHaveBeenCalled()

    // Confirming disconnect cancels active transfer first and proceeds to disconnect
    confirmSpy.mockResolvedValueOnce(true)
    const accepted = await conns.disconnect(connId, { confirmActiveTransfer: true })
    expect(accepted).toBe(true)
    expect(cancelSpy).toHaveBeenCalledWith('exp-active-1')
    expect(disconnectSpy).toHaveBeenCalledWith(connId)

    app.unmount()
    expect(unsubSpy).toHaveBeenCalledTimes(1)
  })

  it('prevents duplicate PreviewExportSQL on mounted-closed modal open, clears stale import preview on manual filePath edit, and fails closed when prod confirmTarget is empty', async () => {
    const conns = useConnectionsStore()
    const ui = useUiStore()
    const connId = 'pg-audit'

    conns.connections = [
      makeConn({
        id: connId,
        name: 'Prod Audit PG',
        driver: EngineType.EnginePostgres,
        envColor: 'red',
        readOnly: false,
      }),
    ]
    conns.activeMap[connId] = makeConnectResult({
      connectionId: connId,
      detectedType: EngineType.EnginePostgres,
      currentDb: 'prod_db',
      currentSchema: 'public',
    })

    // 1. Mount SqlExportModal while closed (real App.vue lifecycle), then open -> PreviewExportSQL called EXACTLY ONCE.
    const exportPreviewSpy = vi.spyOn(api, 'previewExportSQL').mockResolvedValue({
      targetSnapshot: pgSnapshot({ connectionId: connId, database: 'prod_db', schema: 'public' }),
      canExport: true,
    })
    const exportModal = mount(SqlExportModal, { global: { stubs: { teleport: true } } })
    await flushPromises()
    expect(exportPreviewSpy).not.toHaveBeenCalled()

    ui.openSqlExportModal({ connectionId: connId, database: 'prod_db', schema: 'public', tables: ['orders'] })
    await flushPromises()
    expect(exportPreviewSpy).toHaveBeenCalledTimes(1)
    expect(exportPreviewSpy.mock.calls[0][0].tables).toEqual(['orders'])
    ui.closeSqlExportModal()
    exportModal.unmount()

    // 2. SqlImportModal: manual filePath edit clears stale preview & disables submit until reloaded;
    //    empty confirmTarget on production connection fails closed!
    vi.spyOn(api, 'pickImportSQLFile').mockResolvedValueOnce('/tmp/a.sql')
    const importPreviewSpy = vi
      .spyOn(api, 'previewImportSQL')
      .mockResolvedValueOnce({
        targetSnapshot: pgSnapshot({ connectionId: connId, database: 'prod_db', schema: 'public' }),
        filePath: '/tmp/a.sql',
        fileSizeBytes: 512,
        startingDb: 'prod_db',
        startingSchema: 'public',
        previewText: 'INSERT INTO a VALUES (1);',
        previewTruncated: false,
        confirmTarget: 'prod_db',
      })
      .mockResolvedValueOnce({
        targetSnapshot: pgSnapshot({ connectionId: connId, database: 'prod_db', schema: 'public' }),
        filePath: '/tmp/b.sql',
        fileSizeBytes: 256,
        startingDb: 'prod_db',
        startingSchema: 'public',
        previewText: 'INSERT INTO b VALUES (2);',
        previewTruncated: false,
        confirmTarget: '',
      })
    const importExecSpy = vi.spyOn(api, 'importSQLFile')

    const importModal = mount(SqlImportModal, { global: { stubs: { teleport: true } } })
    ui.openSqlImportModal({ connectionId: connId, database: 'prod_db', schema: 'public' })
    await flushPromises()

    await importModal.get('[data-testid="import-pick-file-btn"]').trigger('click')
    await flushPromises()
    expect(importPreviewSpy).toHaveBeenCalledTimes(1)
    await importModal.get('[data-testid="import-prod-confirm-input"]').setValue('prod_db')
    expect((importModal.get('[data-testid="import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    // Manually edit filePath to /tmp/b.sql -> stale preview for /tmp/a.sql cleared & submit disabled!
    await importModal.get('[data-testid="import-file-path-input"]').setValue('/tmp/b.sql')
    await nextTick()
    expect(importModal.find('[data-testid="import-preview-text"]').exists()).toBe(false)
    expect((importModal.get('[data-testid="import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // Explicitly click 加载预览 for /tmp/b.sql -> backend returns empty confirmTarget on red prod connection -> MUST FAIL CLOSED!
    await importModal.get('[data-testid="import-load-preview-btn"]').trigger('click')
    await flushPromises()
    expect(importPreviewSpy).toHaveBeenCalledTimes(2)
    expect(importPreviewSpy.mock.calls[1][0].filePath).toBe('/tmp/b.sql')
    expect(importModal.get('[data-testid="import-file-path"]').text()).toBe('/tmp/b.sql')
    expect(importModal.find('[data-testid="import-prod-missing-confirm-banner"]').exists()).toBe(true)
    expect((importModal.get('[data-testid="import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    expect(importExecSpy).not.toHaveBeenCalled()

    ui.closeSqlImportModal()
    importModal.unmount()

    // 3. transferStore.cancelTransfer resets cancelRequested to false on false return or error so user can retry Cancel.
    const transferStore = useTransferStore()
    transferStore.startTask({
      taskId: 'cancel-retry-1',
      kind: TransferKind.TransferKindImportSQL,
      connectionId: connId,
      database: 'prod_db',
      schema: 'public',
      filePath: '/tmp/a.sql',
    })
    const cancelRetrySpy = vi
      .spyOn(api, 'cancelTransfer')
      .mockResolvedValueOnce(false)
      .mockRejectedValueOnce(new Error('temporary transport error'))
      .mockResolvedValueOnce(true)

    expect(await transferStore.cancelTransfer('cancel-retry-1')).toBe(false)
    expect(transferStore.getTask('cancel-retry-1')?.cancelRequested).toBe(false)

    expect(await transferStore.cancelTransfer('cancel-retry-1')).toBe(false)
    expect(transferStore.getTask('cancel-retry-1')?.cancelRequested).toBe(false)

    expect(await transferStore.cancelTransfer('cancel-retry-1')).toBe(true)
    expect(transferStore.getTask('cancel-retry-1')?.cancelRequested).toBe(true)
    expect(cancelRetrySpy).toHaveBeenCalledTimes(3)
  })

  it('supports Oracle streaming SQL export/import notices, snapshot warnings, unsupported object blocking, SQL*Plus/implicit-commit error display, and read-only import blocking', async () => {
    const conns = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const ui = useUiStore()
    const oraConnId = 'ora-transfer-1'

    conns.connections = [
      makeConn({
        id: oraConnId,
        name: 'Oracle Free 23ai',
        driver: EngineType.EngineOracle,
        envColor: 'amber',
        readOnly: true,
        params: { host: '127.0.0.1', port: 1521, username: 'HESPER_OWNER', defaultDatabase: 'FREEPDB1', tls: { mode: 'disable' } },
      }),
    ]
    conns.activeMap[oraConnId] = makeConnectResult({
      connectionId: oraConnId,
      detectedType: EngineType.EngineOracle,
      currentDb: 'FREEPDB1',
      currentSchema: 'HESPER_OWNER',
      capabilities: {
        ...makeConnectResult().capabilities,
        hasDatabases: true,
        fixedDatabase: true,
        hasSchemas: true,
        supportsViews: true,
        supportsMatViews: true,
        supportsSequences: true,
        viewsDefinitionOnly: true,
        restrictedReadOnlyQuery: true,
      },
    })
    schemaStore.objectsMap[schemaStore.objKey(oraConnId, 'FREEPDB1', 'HESPER_OWNER')] = {
      tables: [
        { database: 'FREEPDB1', schema: 'HESPER_OWNER', name: 'ORDERS', oid: 5001, engine: 'Heap', estimatedRows: 3 },
        { database: 'FREEPDB1', schema: 'HESPER_OWNER', name: 'BAD_XML_TBL', oid: 5002, engine: 'Heap', estimatedRows: 1 },
      ],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }

    const oraSnap: OperationTargetSnapshot = {
      connectionId: oraConnId,
      configVersion: 1,
      lifecycleEpoch: 1,
      engine: EngineType.EngineOracle,
      host: '127.0.0.1',
      port: 1521,
      database: 'FREEPDB1',
      schema: 'HESPER_OWNER',
      readOnly: true,
    }
    const expPreviewSpy = vi
      .spyOn(api, 'previewExportSQL')
      .mockResolvedValueOnce({
        targetSnapshot: oraSnap,
        unsupportedObjects: [{ table: 'BAD_XML_TBL', reasons: ['不支持导出的列类型: XMLTYPE'] }],
        snapshotWarnings: ['Oracle 序列 ALL_SEQUENCES.LAST_NUMBER 受缓存影响；IDENTITY 列将按 START WITH LIMIT VALUE 恢复而不消耗源 NEXTVAL'],
        canExport: false,
      })
      .mockResolvedValueOnce({
        targetSnapshot: oraSnap,
        unsupportedObjects: [],
        snapshotWarnings: ['Oracle 序列 ALL_SEQUENCES.LAST_NUMBER 受缓存影响；IDENTITY 列将按 START WITH LIMIT VALUE 恢复而不消耗源 NEXTVAL'],
        canExport: true,
      })
    vi.spyOn(api, 'pickExportSQLPath').mockResolvedValueOnce('/tmp/oracle_orders.sql')
    const expExecSpy = vi.spyOn(api, 'exportTablesSQL').mockResolvedValueOnce({
      taskId: 'ora-exp-1',
      kind: TransferKind.TransferKindExportSQL,
      status: TransferStatus.TransferStatusSucceeded,
      filePath: '/tmp/oracle_orders.sql',
      durationMs: 120,
      tablesExported: 1,
      rowsExported: 3,
      bytesWritten: 2048,
    })

    // 1. Oracle RO connection CAN export; shows Oracle notice, snapshot warning, and blocks unsupported XMLTYPE table.
    const expModal = mount(SqlExportModal, { global: { stubs: { teleport: true } } })
    ui.openSqlExportModal({
      connectionId: oraConnId,
      database: 'FREEPDB1',
      schema: 'HESPER_OWNER',
      tables: ['ORDERS', 'BAD_XML_TBL'],
    })
    await flushPromises()

    expect(expPreviewSpy).toHaveBeenCalledTimes(1)
    expect(expModal.get('[data-testid="export-oracle-notice"]').text()).toContain('SET TRANSACTION READ ONLY')
    expect(expModal.get('[data-testid="export-oracle-notice"]').text()).toContain('START WITH LIMIT VALUE')
    expect(expModal.find('[data-testid="export-batch-rows"]').exists()).toBe(false)
    expect(expModal.get('[data-testid="export-unsupported-banner"]').text()).toContain('XMLTYPE')
    expect(expModal.get('[data-testid="export-snapshot-warnings"]').text()).toContain('ALL_SEQUENCES.LAST_NUMBER')
    expect((expModal.get('[data-testid="export-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // Uncheck BAD_XML_TBL -> preview becomes exportable -> export succeeds on Oracle RO connection!
    await expModal.get('[data-testid="export-table-check-BAD_XML_TBL"]').trigger('change')
    await flushPromises()
    expect(expPreviewSpy).toHaveBeenCalledTimes(2)
    await expModal.get('[data-testid="export-pick-path-btn"]').trigger('click')
    await flushPromises()
    await expModal.get('[data-testid="export-submit-btn"]').trigger('click')
    await flushPromises()
    expect(expExecSpy).toHaveBeenCalledTimes(1)
    expect(expModal.get('[data-testid="export-result-panel"]').text()).toContain('导出完成')
    ui.closeSqlExportModal()
    expModal.unmount()

    // 2. Oracle Import: RO connection blocked; RW connection displays Oracle notice & SQL*Plus / implicit-commit errors cleanly.
    const impModal = mount(SqlImportModal, { global: { stubs: { teleport: true } } })
    ui.openSqlImportModal({ connectionId: oraConnId, database: 'FREEPDB1', schema: 'HESPER_OWNER' })
    await flushPromises()

    expect(impModal.get('[data-testid="import-oracle-notice"]').text()).toContain('SQL*Plus')
    expect(impModal.get('[data-testid="import-oracle-notice"]').text()).toContain('PL/SQL')
    expect(impModal.get('[data-testid="import-readonly-banner"]').text()).toContain('只读连接已拦截 SQL 导入')
    expect((impModal.get('[data-testid="import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // Flip to writable Oracle -> pick file -> preview -> import reports SQL*Plus & implicit-commit DDL rejections cleanly
    conns.connections[0].readOnly = false
    await nextTick()
    vi.spyOn(api, 'pickImportSQLFile').mockResolvedValueOnce('/tmp/oracle_bad.sql')
    vi.spyOn(api, 'previewImportSQL').mockResolvedValueOnce({
      targetSnapshot: { ...oraSnap, readOnly: false },
      filePath: '/tmp/oracle_bad.sql',
      fileSizeBytes: 512,
      fileModTimeNs: '1733400000987654321',
      fileHeadSha256: 'cafebabe1234',
      startingDb: 'FREEPDB1',
      startingSchema: 'HESPER_OWNER',
      previewText: 'SET DEFINE OFF;\nINSERT INTO "HESPER_OWNER"."ORDERS" VALUES (1);\n',
      previewTruncated: false,
      confirmTarget: 'FREEPDB1',
    })
    const oraImpExecSpy = vi.spyOn(api, 'importSQLFile').mockResolvedValueOnce({
      taskId: 'ora-imp-1',
      kind: TransferKind.TransferKindImportSQL,
      status: TransferStatus.TransferStatusFailed,
      filePath: '/tmp/oracle_bad.sql',
      durationMs: 45,
      executedStmts: 2,
      executedSucceededStmts: 1,
      failedStmts: 1,
      txRolledBackOnError: true,
      errors: [
        {
          index: 2,
          line: 4,
          sqlPreview: 'CREATE TABLE "HESPER_OWNER"."IMPLICIT_COMMIT_T" (ID NUMBER)',
          errorCode: ErrorCode.ErrUnsupported,
          message: '活跃事务中禁止执行会触发隐式提交的 DDL 语句',
          outcome: StepOutcome.StepFailed,
        },
      ],
    })
    vi.spyOn(schemaStore, 'loadDatabases').mockResolvedValue([])
    vi.spyOn(schemaStore, 'loadSchemas').mockResolvedValue(['HESPER_OWNER'])
    vi.spyOn(schemaStore, 'loadObjects').mockResolvedValue(null)

    await impModal.get('[data-testid="import-pick-file-btn"]').trigger('click')
    await flushPromises()
    expect((impModal.get('[data-testid="import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(false)
    await impModal.get('[data-testid="import-submit-btn"]').trigger('click')
    await flushPromises()
    expect(oraImpExecSpy).toHaveBeenCalledTimes(1)
    expect(oraImpExecSpy.mock.calls[0][0].expectedFileModTimeNs).toBe('1733400000987654321')

    const impResText = impModal.get('[data-testid="import-result-panel"]').text()
    expect(impResText).toContain('执行成功语句数: 1')
    expect(impResText).not.toContain('已提交数')
    expect(impModal.get('[data-testid="import-tx-rolled-back-notice"]').text()).toContain('事务性改动已回滚')
    expect(impModal.get('[data-testid="import-errors-list"]').text()).toContain('隐式提交')
    ui.closeSqlImportModal()
    impModal.unmount()
  })
})
