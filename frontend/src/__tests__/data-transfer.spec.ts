import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { api } from '@/api/client'
import {
  DataFileFormat,
  EngineType,
  ErrorCode,
  RowIdentityKind,
  StepOutcome,
  TransferKind,
  TransferStatus,
  ValueKind,
  type ColumnDetail,
  type ExportDataPreview,
  type ImportDataPreview,
  type OperationTargetSnapshot,
  type TransferResult,
} from '@/api/types'
import App from '@/App.vue'
import DatabaseOverviewView from '@/components/DatabaseOverviewView.vue'
import DataExportModal from '@/components/DataExportModal.vue'
import DataImportModal from '@/components/DataImportModal.vue'
import ExplorerSidebar from '@/components/ExplorerSidebar.vue'
import TableBrowseView from '@/components/TableBrowseView.vue'
import { useConnectionsStore } from '@/stores/connections'
import { useGridEditStore } from '@/stores/gridEdit'
import { useSchemaStore } from '@/stores/schema'
import { useTransferStore } from '@/stores/transfer'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore, type BrowseTab } from '@/stores/workspace'
import * as clipboard from '@/utils/clipboard'
import { makeConn, makeConnectResult, mockVirtualViewport } from './testHelpers'

enableAutoUnmount(afterEach)

function makeColumn(overrides: Partial<ColumnDetail> & { name: string }): ColumnDetail {
  return {
    dataType: 'text',
    columnType: 'text',
    nullable: true,
    isPrimaryKey: false,
    hasDefault: false,
    autoIncrement: false,
    insertable: true,
    updatable: true,
    ordinalPos: 1,
    ...overrides,
  }
}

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

function makeBrowseTab(overrides: Partial<BrowseTab> = {}): BrowseTab {
  return {
    id: 'browse-1',
    kind: 'browse',
    title: 'orders',
    connectionId: 'pg-1',
    database: 'app_db',
    schema: 'app',
    table: 'orders',
    page: 1,
    pageSize: 50,
    sortColumn: '',
    sortDir: '',
    filterInput: '',
    appliedFilterWhere: '',
    loading: false,
    showExecutedSql: false,
    response: {
      columns: [
        { name: 'id', databaseType: 'bigint', kind: ValueKind.KindBigInt, nullable: false, isPrimaryKey: true },
        { name: 'amount', databaseType: 'numeric', kind: ValueKind.KindDecimal, nullable: false },
      ],
      rows: [],
      page: 1,
      pageSize: 50,
      hasMore: false,
      totalKnown: true,
      totalRows: 0,
      durationMs: 5,
      executedSql: 'SELECT * FROM "app"."orders"',
      stableOrderUsed: true,
      orderColumns: ['id'],
      editability: {
        canWrite: true,
        rowIdentity: RowIdentityKind.RowIdentityPrimaryKey,
        keyColumns: ['id'],
        batchTransactional: true,
      },
    },
    tableDetail: null,
    tableDetailError: '',
    loadedConnEpoch: 0,
    staleConnectionNotice: '',
    error: null,
    ...overrides,
  }
}

describe('Phase 4 Streaming CSV/JSON Export & Import UI', () => {
  let restoreViewport: () => void

  beforeEach(() => {
    setActivePinia(createPinia())
    restoreViewport = mockVirtualViewport(1200, 800)
  })

  afterEach(() => {
    restoreViewport()
    vi.restoreAllMocks()
  })

  it('DataExportModal handles preview warnings/blocks, format options, column subset, live progress/cancel, and ERR_PLAN_INVALIDATED', async () => {
    const conns = useConnectionsStore()
    const transferStore = useTransferStore()
    const ui = useUiStore()
    const connId = 'pg-1'

    conns.connections = [
      makeConn({
        id: connId,
        name: 'PG Primary',
        driver: EngineType.EnginePostgres,
        envColor: 'green',
        readOnly: true, // Export MUST stay allowed on RO connections
      }),
    ]
    conns.activeMap[connId] = makeConnectResult({
      connectionId: connId,
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'app',
    })

    const cols: ColumnDetail[] = [
      makeColumn({ name: 'id', dataType: 'bigint', isPrimaryKey: true, nullable: false, ordinalPos: 1 }),
      makeColumn({ name: 'email', dataType: 'varchar', ordinalPos: 2 }),
      makeColumn({ name: 'balance', dataType: 'numeric', ordinalPos: 3 }),
    ]

    const previewSpy = vi
      .spyOn(api, 'previewExportData')
      // 1. Initial open: blocked by unsupportedReasons + snapshotWarnings
      .mockResolvedValueOnce({
        targetSnapshot: pgSnapshot({ readOnly: true }),
        columns: cols,
        unsupportedReasons: ['表包含暂不支持流式导出的特殊列'],
        snapshotWarnings: ['导出采用单连接 REPEATABLE READ READ ONLY 快照'],
        canExport: false,
      } satisfies ExportDataPreview)
      // 2. After re-preview: clean & exportable
      .mockResolvedValueOnce({
        targetSnapshot: pgSnapshot({ readOnly: true, configVersion: 2 }),
        columns: cols,
        unsupportedReasons: [],
        snapshotWarnings: ['导出采用单连接 REPEATABLE READ READ ONLY 快照'],
        canExport: true,
      } satisfies ExportDataPreview)
      // 3. After ERR_PLAN_INVALIDATED re-preview
      .mockResolvedValueOnce({
        targetSnapshot: pgSnapshot({ readOnly: true, configVersion: 3 }),
        columns: cols,
        canExport: true,
      } satisfies ExportDataPreview)

    const pickPathSpy = vi
      .spyOn(api, 'pickExportDataPath')
      .mockResolvedValueOnce('/tmp/orders.csv')
      .mockResolvedValueOnce('/tmp/orders.json')

    let resolveExport!: (res: TransferResult) => void
    const exportSpy = vi
      .spyOn(api, 'exportTableData')
      .mockImplementationOnce(
        () =>
          new Promise<TransferResult>((resolve) => {
            resolveExport = resolve
          }),
      )
      .mockRejectedValueOnce({
        code: ErrorCode.ErrPlanInvalidated,
        message: '连接配置在预览后已变化，请重新预览确认后再导出',
        retrySafe: false,
      })

    const cancelSpy = vi.spyOn(api, 'cancelTransfer').mockResolvedValue(true)

    ui.openDataExportModal({ connectionId: connId, database: 'app_db', schema: 'app', table: 'orders' })
    const modal = mount(DataExportModal, { global: { stubs: { teleport: true } } })
    await flushPromises()

    expect(previewSpy).toHaveBeenCalledTimes(1)
    expect(modal.get('[data-testid="data-export-unsupported-banner"]').text()).toContain('暂不支持流式导出')
    expect(modal.get('[data-testid="data-export-snapshot-warnings"]').text()).toContain('REPEATABLE READ')
    expect((modal.get('[data-testid="data-export-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // Connection config update bumps connection epoch -> invalidates preview -> click 重新预览
    vi.spyOn(api, 'saveConnection').mockResolvedValueOnce({
      ...conns.connections[0],
      updatedAt: Date.now(),
    })
    vi.spyOn(api, 'listConnections').mockResolvedValueOnce([...conns.connections])
    await conns.saveConnection({
      id: connId,
      name: 'PG Primary',
      driver: EngineType.EnginePostgres,
      envColor: 'green',
      readOnly: true,
      params: conns.connections[0].params,
      updatePassword: false,
    })
    await flushPromises()
    expect(modal.get('[data-testid="data-export-invalidated-banner"]').text()).toContain('已失效')
    await modal.get('[data-testid="data-export-repreview-btn"]').trigger('click')
    await flushPromises()
    expect(previewSpy).toHaveBeenCalledTimes(2)
    expect(modal.find('[data-testid="data-export-unsupported-banner"]').exists()).toBe(false)

    // Configure CSV options + column subset (uncheck balance -> export id, email)
    await modal.get('[data-testid="data-export-csv-delimiter"]').setValue(';')
    await modal.get('[data-testid="data-export-csv-null-token"]').setValue('\\N')
    await modal.get('[data-testid="data-export-line-ending"]').setValue('crlf')
    await modal.get('[data-testid="data-export-csv-bom"]').setValue(true)
    await modal.get('[data-testid="data-export-col-check-balance"]').trigger('change')
    await modal.get('[data-testid="data-export-pick-path-btn"]').trigger('click')
    await flushPromises()

    expect(pickPathSpy).toHaveBeenCalledWith('orders.csv', DataFileFormat.DataFormatCSV)
    expect((modal.get('[data-testid="data-export-submit-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    // Clearing all columns disables submit
    await modal.get('[data-testid="data-export-cols-clear"]').trigger('click')
    expect((modal.get('[data-testid="data-export-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    await modal.get('[data-testid="data-export-col-check-id"]').trigger('change')
    await modal.get('[data-testid="data-export-col-check-email"]').trigger('change')
    expect((modal.get('[data-testid="data-export-submit-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    // Start CSV export -> verify payload, live progress, cancel & Esc guard
    await modal.get('[data-testid="data-export-submit-btn"]').trigger('click')
    await nextTick()

    expect(exportSpy).toHaveBeenCalledTimes(1)
    const sentReq = exportSpy.mock.calls[0][0]
    expect(sentReq.format).toBe(DataFileFormat.DataFormatCSV)
    expect(sentReq.delimiter).toBe(';')
    expect(sentReq.nullToken).toBe('\\N')
    expect(sentReq.lineEnding).toBe('crlf')
    expect(sentReq.includeHeader).toBe(true)
    expect(sentReq.includeBom).toBe(true)
    expect(sentReq.columns).toEqual(['id', 'email'])
    expect(sentReq.targetSnapshot.configVersion).toBe(2)

    // Esc cannot close modal while export is running
    expect(ui.closeTopModal()).toBe(true)
    expect(ui.dataExportModal).not.toBeNull()

    // Live progress event updates rowsProcessed & bytesProcessed
    transferStore.applyProgressEvent({
      taskId: sentReq.taskId,
      kind: TransferKind.TransferKindExportData,
      status: TransferStatus.TransferStatusRunning,
      currentObject: 'orders',
      rowsProcessed: 1250,
      bytesProcessed: 65536,
    })
    await nextTick()
    expect(modal.get('[data-testid="data-export-progress-rows"]').text()).toContain('1,250')
    expect(modal.get('[data-testid="data-export-progress-bytes"]').text()).toContain('64.0 KB')

    // Click cancel -> delegates to api.cancelTransfer
    await modal.get('[data-testid="data-export-cancel-btn"]').trigger('click')
    await flushPromises()
    expect(cancelSpy).toHaveBeenCalledWith(sentReq.taskId)

    // Finish export
    resolveExport({
      taskId: sentReq.taskId,
      kind: TransferKind.TransferKindExportData,
      status: TransferStatus.TransferStatusSucceeded,
      format: DataFileFormat.DataFormatCSV,
      filePath: '/tmp/orders.csv',
      durationMs: 320,
      rowsExported: 2000,
      bytesWritten: 131072,
    })
    await flushPromises()
    expect(modal.get('[data-testid="data-export-result-panel"]').text()).toContain('导出完成')
    expect(modal.get('[data-testid="data-export-result-panel"]').text()).toContain('2,000')

    // Switch to JSON Array -> clears stale CSV filePath so orders.csv can never be overwritten with JSON
    await modal.get('[data-testid="data-export-fmt-json-array"]').trigger('click')
    await nextTick()
    expect((modal.get('[data-testid="data-export-file-path-input"]').element as HTMLInputElement).value).toBe('')
    expect((modal.get('[data-testid="data-export-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    await modal.get('[data-testid="data-export-json-pretty"]').setValue(true)
    await modal.get('[data-testid="data-export-pick-path-btn"]').trigger('click')
    await flushPromises()
    expect(pickPathSpy).toHaveBeenLastCalledWith('orders.json', DataFileFormat.DataFormatJSONArray)
    // Clicking the already-active format does NOT clear filePath
    await modal.get('[data-testid="data-export-fmt-json-array"]').trigger('click')
    expect((modal.get('[data-testid="data-export-file-path-input"]').element as HTMLInputElement).value).toBe('/tmp/orders.json')

    await modal.get('[data-testid="data-export-submit-btn"]').trigger('click')
    await flushPromises()
    expect(exportSpy.mock.calls[1][0].format).toBe(DataFileFormat.DataFormatJSONArray)
    expect(exportSpy.mock.calls[1][0].prettyJson).toBe(true)
    expect(modal.get('[data-testid="data-export-invalidated-banner"]').text()).toContain('重新预览')
    expect((modal.get('[data-testid="data-export-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    await modal.get('[data-testid="data-export-repreview-btn"]').trigger('click')
    await flushPromises()
    expect(previewSpy).toHaveBeenCalledTimes(3)
    expect((modal.get('[data-testid="data-export-submit-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    ui.closeDataExportModal()
  })

  it('DataImportModal enforces generated/GENERATED ALWAYS column guard, prod confirmTarget gate, PG CopyFrom badge, partial rowErrors, outcome_unknown, and BrowseTab/schemaStore refresh', async () => {
    const conns = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const ui = useUiStore()
    const connId = 'pg-prod-1'

    conns.connections = [
      makeConn({
        id: connId,
        name: 'PG Production',
        driver: EngineType.EnginePostgres,
        envColor: 'red',
        readOnly: false,
      }),
    ]
    conns.activeMap[connId] = makeConnectResult({
      connectionId: connId,
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'app',
    })

    // Two open BrowseTabs for the same table: one clean (should refresh), one dirty (should mark stale only)
    const cleanTab = makeBrowseTab({ id: 'browse-clean', connectionId: connId, database: 'app_db', schema: 'app', table: 'orders' })
    const dirtyTab = makeBrowseTab({ id: 'browse-dirty', connectionId: connId, database: 'app_db', schema: 'app', table: 'orders' })
    wsStore.tabs = [cleanTab, dirtyTab]
    gridEdit.addInsertRow('browse-dirty')

    const refreshBrowseSpy = vi.spyOn(wsStore, 'refreshBrowseTab').mockResolvedValue(true)
    const markStaleSpy = vi.spyOn(wsStore, 'markBrowseTabStale')
    const loadObjectsSpy = vi.spyOn(schemaStore, 'loadObjects').mockResolvedValue(null)

    const targetCols: ColumnDetail[] = [
      makeColumn({
        name: 'id',
        dataType: 'bigint',
        isPrimaryKey: true,
        identityKind: 'always',
        insertable: false,
        updatable: false,
        readOnlyReason: 'GENERATED ALWAYS AS IDENTITY',
        ordinalPos: 1,
      }),
      makeColumn({ name: 'sku', dataType: 'text', nullable: false, ordinalPos: 2 }),
      makeColumn({ name: 'qty', dataType: 'integer', nullable: false, ordinalPos: 3 }),
      makeColumn({
        name: 'total_price',
        dataType: 'numeric',
        generatedKind: 'stored',
        insertable: false,
        updatable: false,
        readOnlyReason: 'GENERATED ALWAYS AS (...) STORED',
        ordinalPos: 4,
      }),
    ]

    const previewPayload: ImportDataPreview = {
      targetSnapshot: pgSnapshot({ connectionId: connId }),
      filePath: '/tmp/orders.csv',
      fileSizeBytes: 2048,
      fileModTimeNs: '1733400000123456789',
      fileHeadSha256: 'deadbeef01',
      detectedFormat: DataFileFormat.DataFormatCSV,
      detectedDelimiter: ',',
      detectedColumns: ['id', 'sku', 'qty', 'total_price'],
      sampleRows: [
        ['1', 'SKU-A', '10', '99.50'],
        ['2', 'SKU-B', '20', '199.00'],
      ],
      targetColumns: targetCols,
      suggestedMappings: [
        { sourceColumn: 'id', targetColumn: 'id', skip: false }, // Backend suggested always-identity -> UI must auto-guard & skip!
        { sourceColumn: 'sku', targetColumn: 'sku', skip: false },
        { sourceColumn: 'qty', targetColumn: 'qty', skip: false },
        { sourceColumn: 'total_price', targetColumn: '', skip: true },
      ],
      confirmTarget: 'app.orders',
      previewTruncated: false,
    }

    vi.spyOn(api, 'pickImportDataFile').mockResolvedValueOnce('/tmp/orders.csv')
    const previewSpy = vi
      .spyOn(api, 'previewImportData')
      .mockResolvedValueOnce(previewPayload)
      .mockResolvedValueOnce({ ...previewPayload, targetSnapshot: pgSnapshot({ connectionId: connId, configVersion: 2 }) })

    const importSpy = vi
      .spyOn(api, 'importTableData')
      // 1. Atomic PG CopyFrom success
      .mockResolvedValueOnce({
        taskId: 'imp-1',
        kind: TransferKind.TransferKindImportData,
        status: TransferStatus.TransferStatusSucceeded,
        format: DataFileFormat.DataFormatCSV,
        filePath: '/tmp/orders.csv',
        durationMs: 85,
        rowsImported: 1000,
        failedRows: 0,
        usedFastCopy: true,
      })
      // 2. ContinueOnError partial failure with exact 1-based rowErrors
      .mockResolvedValueOnce({
        taskId: 'imp-2',
        kind: TransferKind.TransferKindImportData,
        status: TransferStatus.TransferStatusPartialFailed,
        format: DataFileFormat.DataFormatCSV,
        filePath: '/tmp/orders.csv',
        durationMs: 140,
        rowsImported: 998,
        failedRows: 2,
        usedFastCopy: false,
        rowErrors: [
          {
            rowNumber: 5,
            line: 6,
            message: 'duplicate key value violates unique constraint "orders_sku_key"',
            errorCode: ErrorCode.ErrTxAborted,
            outcome: StepOutcome.StepFailed,
          },
          {
            rowNumber: 12,
            line: 13,
            message: 'invalid input syntax for type integer: "abc"',
            errorCode: ErrorCode.ErrInvalidArgument,
            outcome: StepOutcome.StepFailed,
          },
        ],
      })
      // 3. ERR_PLAN_INVALIDATED
      .mockRejectedValueOnce({
        code: ErrorCode.ErrPlanInvalidated,
        message: '文件在预览后被修改，请重新预览后再导入',
        retrySafe: false,
      })
      // 4. outcome_unknown with requireInspectDdl
      .mockResolvedValueOnce({
        taskId: 'imp-4',
        kind: TransferKind.TransferKindImportData,
        status: TransferStatus.TransferStatusOutcomeUnknown,
        format: DataFileFormat.DataFormatCSV,
        filePath: '/tmp/orders.csv',
        durationMs: 210,
        rowsImported: 0,
        failedRows: 0,
        requireInspectDdl: true,
      })

    const copySpy = vi.spyOn(clipboard, 'copyToClipboard').mockResolvedValue(true)

    ui.openDataImportModal({ connectionId: connId, database: 'app_db', schema: 'app', table: 'orders' })
    const modal = mount(DataImportModal, {
      attachTo: document.body,
      global: { stubs: { teleport: true } },
    })
    await flushPromises()

    // Pick file -> loads preview & focuses Cancel button on production connection
    await modal.get('[data-testid="data-import-pick-file-btn"]').trigger('click')
    await flushPromises()

    expect(previewSpy).toHaveBeenCalledTimes(1)
    expect(document.activeElement).toBe(modal.get('[data-testid="data-import-close-btn"]').element)
    expect(modal.get('[data-testid="data-import-pg-copy-hint"]').text()).toContain('pgx.CopyFrom')
    expect(modal.get('[data-testid="data-import-sample-table"]').text()).toContain('SKU-A')

    // Generated & GENERATED ALWAYS columns show blocked badges and disabled <option>s
    expect(modal.get('[data-testid="data-import-blocked-col-badge-id"]').text()).toContain('GENERATED ALWAYS')
    expect(modal.get('[data-testid="data-import-blocked-col-badge-total_price"]').text()).toContain('STORED 生成列')
    const targetSelect = modal.get('[data-testid="data-import-map-target-1"]').element as HTMLSelectElement
    const idOption = Array.from(targetSelect.options).find((o) => o.value === 'id')
    const genOption = Array.from(targetSelect.options).find((o) => o.value === 'total_price')
    expect(idOption?.disabled).toBe(true)
    expect(genOption?.disabled).toBe(true)

    // Auto-sanitized mapping skipped `id` (GENERATED ALWAYS) and kept `sku` & `qty`
    expect((modal.get('[data-testid="data-import-map-skip-0"]').element as HTMLInputElement).checked).toBe(true)
    expect((modal.get('[data-testid="data-import-map-skip-1"]').element as HTMLInputElement).checked).toBe(false)
    expect((modal.get('[data-testid="data-import-map-skip-2"]').element as HTMLInputElement).checked).toBe(false)

    // Production confirmTarget gate blocks submit until verbatim match
    expect((modal.get('[data-testid="data-import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    await modal.get('[data-testid="data-import-prod-confirm-input"]').setValue('app.order')
    expect((modal.get('[data-testid="data-import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    await modal.get('[data-testid="data-import-prod-confirm-input"]').setValue('app.orders')
    expect((modal.get('[data-testid="data-import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    // 1. Run PG CopyFrom atomic import
    await modal.get('[data-testid="data-import-submit-btn"]').trigger('click')
    await flushPromises()

    expect(importSpy).toHaveBeenCalledTimes(1)
    expect(importSpy.mock.calls[0][0].continueOnError).toBe(false)
    expect(importSpy.mock.calls[0][0].confirmTarget).toBe('app.orders')
    expect(importSpy.mock.calls[0][0].expectedFileModTimeNs).toBe('1733400000123456789')
    expect(importSpy.mock.calls[0][0].mappings).toEqual([
      { sourceColumn: 'id', targetColumn: '', skip: true },
      { sourceColumn: 'sku', targetColumn: 'sku', skip: false },
      { sourceColumn: 'qty', targetColumn: 'qty', skip: false },
      { sourceColumn: 'total_price', targetColumn: '', skip: true },
    ])
    expect(modal.get('[data-testid="data-import-fast-copy-badge"]').text()).toContain('pgx.CopyFrom')
    expect(modal.get('[data-testid="data-import-result-imported-rows"]').text()).toContain('1,000')
    // Clean BrowseTab refreshed + dirty BrowseTab marked stale + schemaStore refreshed!
    expect(refreshBrowseSpy).toHaveBeenCalledWith('browse-clean', { force: true, reloadDetail: false })
    expect(markStaleSpy).toHaveBeenCalledWith('browse-dirty', expect.stringContaining('orders'))
    expect(loadObjectsSpy).toHaveBeenCalledWith(connId, 'app_db', 'app', true)

    // 2. Toggle continueOnError -> PG fast copy hint hides, partial rowErrors table renders & copies cleanly
    await modal.get('[data-testid="data-import-opt-continue-on-error"]').setValue(true)
    expect(modal.find('[data-testid="data-import-pg-copy-hint"]').exists()).toBe(false)
    await modal.get('[data-testid="data-import-submit-btn"]').trigger('click')
    await flushPromises()

    expect(importSpy.mock.calls[1][0].continueOnError).toBe(true)
    expect(modal.find('[data-testid="data-import-fast-copy-badge"]').exists()).toBe(false)
    expect(modal.get('[data-testid="data-import-result-failed-rows"]').text()).toContain('2')
    const errTableText = modal.get('[data-testid="data-import-row-errors-table"]').text()
    expect(errTableText).toContain('#5')
    expect(errTableText).toContain('第 6 行')
    expect(errTableText).toContain('orders_sku_key')
    expect(errTableText).toContain('#12')
    expect(errTableText).toContain('第 13 行')

    await modal.get('[data-testid="data-import-copy-errors-btn"]').trigger('click')
    await flushPromises()
    expect(copySpy).toHaveBeenCalledWith(expect.stringContaining('Row #5 (Line 6)'))

    // 3. ERR_PLAN_INVALIDATED clears preview and guides re-preview
    await modal.get('[data-testid="data-import-submit-btn"]').trigger('click')
    await flushPromises()
    expect(modal.get('[data-testid="data-import-invalidated-banner"]').text()).toContain('重新预览')
    expect((modal.get('[data-testid="data-import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    await modal.get('[data-testid="data-import-repreview-btn"]').trigger('click')
    await flushPromises()
    expect(previewSpy).toHaveBeenCalledTimes(2)
    await modal.get('[data-testid="data-import-prod-confirm-input"]').setValue('app.orders')

    // 4. outcome_unknown shows red alert, locks submit until ack checkbox ticked, copies warning
    await modal.get('[data-testid="data-import-submit-btn"]').trigger('click')
    await flushPromises()
    expect(modal.get('[data-testid="data-import-outcome-unknown-banner"]').text()).toContain('最终结果未知')
    expect((modal.get('[data-testid="data-import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    await modal.get('[data-testid="data-import-copy-errors-btn"]').trigger('click')
    await flushPromises()
    expect(copySpy).toHaveBeenLastCalledWith(expect.stringContaining('[OUTCOME_UNKNOWN]'))

    await modal.get('[data-testid="data-import-outcome-unknown-ack"]').setValue(true)
    expect((modal.get('[data-testid="data-import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    ui.closeDataImportModal()
  })

  it('blocks read-only connections in DataImportModal and exposes export (RO & RW) / import (RW only with RO tooltip) across TableBrowseView, DatabaseOverviewView, ExplorerSidebar, and App', async () => {
    const conns = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const wsStore = useWorkspaceStore()
    const ui = useUiStore()
    const connId = 'ora-ro-1'

    conns.connections = [
      makeConn({
        id: connId,
        name: 'Oracle RO',
        driver: EngineType.EngineOracle,
        envColor: 'amber',
        readOnly: true,
        params: { host: '127.0.0.1', port: 1521, username: 'HESPER_OWNER', defaultDatabase: 'FREEPDB1', tls: { mode: 'disable' } },
      }),
    ]
    conns.activeMap[connId] = makeConnectResult({
      connectionId: connId,
      detectedType: EngineType.EngineOracle,
      currentDb: 'FREEPDB1',
      currentSchema: 'HESPER_OWNER',
      capabilities: {
        ...makeConnectResult().capabilities,
        hasDatabases: true,
        fixedDatabase: true,
        hasSchemas: true,
        viewsDefinitionOnly: true,
        restrictedReadOnlyQuery: true,
      },
    })
    schemaStore.setDatabases(connId, [{ name: 'FREEPDB1', isSystem: false }])
    vi.spyOn(api, 'listDatabases').mockResolvedValue([{ name: 'FREEPDB1', isSystem: false }])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([{ name: 'HESPER_OWNER' }])
    vi.spyOn(api, 'listTables').mockResolvedValue([
      { database: 'FREEPDB1', schema: 'HESPER_OWNER', name: 'INVOICES', oid: 901, engine: 'Heap', estimatedRows: 12 },
    ])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue({ database: 'FREEPDB1', schema: 'HESPER_OWNER', tables: {} })
    await schemaStore.loadSchemas(connId, 'FREEPDB1', true)
    schemaStore.objectsMap[schemaStore.objKey(connId, 'FREEPDB1', 'HESPER_OWNER')] = {
      tables: [{ database: 'FREEPDB1', schema: 'HESPER_OWNER', name: 'INVOICES', oid: 901, engine: 'Heap', estimatedRows: 12 }],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }

    // 1. TableBrowseView: Export CSV/JSON enabled on RO; Import CSV/JSON disabled with read-only tooltip
    const browseTab = makeBrowseTab({
      id: 'browse-ora',
      connectionId: connId,
      database: 'FREEPDB1',
      schema: 'HESPER_OWNER',
      table: 'INVOICES',
    })
    const browseWrapper = mount(TableBrowseView, {
      props: { tab: browseTab, active: true },
      global: { stubs: { DataGrid: true, PaginationBar: true, SessionBanner: true } },
    })
    const browseExportBtn = browseWrapper.get('[data-testid="browse-export-data-btn"]')
    const browseImportBtn = browseWrapper.get('[data-testid="browse-import-data-btn"]')
    expect((browseExportBtn.element as HTMLButtonElement).disabled).toBe(false)
    expect((browseImportBtn.element as HTMLButtonElement).disabled).toBe(true)
    expect(browseImportBtn.attributes('title')).toContain('只读')

    await browseExportBtn.trigger('click')
    expect(ui.dataExportModal).toEqual({
      connectionId: connId,
      database: 'FREEPDB1',
      schema: 'HESPER_OWNER',
      table: 'INVOICES',
    })
    ui.closeDataExportModal()

    // 2. DatabaseOverviewView row overflow menu: Export CSV/JSON enabled on RO; Import CSV/JSON disabled with RO tooltip
    const overviewTab = {
      id: 'ov-ora',
      kind: 'overview' as const,
      title: 'FREEPDB1',
      connectionId: connId,
      database: 'FREEPDB1',
      schema: 'HESPER_OWNER',
      activeSection: 'tables' as const,
      searchQuery: '',
    }
    const ovWrapper = mount(DatabaseOverviewView, { props: { tab: overviewTab, active: true } })
    await flushPromises()
    await ovWrapper.get('[data-testid="overview-row-menu-btn-INVOICES"]').trigger('click')
    await nextTick()
    const ovExportBtn = ovWrapper.get('[data-testid="overview-row-menu-export-data"]')
    const ovImportBtn = ovWrapper.get('[data-testid="overview-row-menu-import-data"]')
    expect((ovExportBtn.element as HTMLButtonElement).disabled).toBe(false)
    expect((ovImportBtn.element as HTMLButtonElement).disabled).toBe(true)
    expect(ovImportBtn.attributes('title')).toContain('只读')

    // Flip to RW -> Import CSV/JSON unlocks and opens DataImportModal
    conns.connections[0].readOnly = false
    await nextTick()
    expect((ovImportBtn.element as HTMLButtonElement).disabled).toBe(false)
    await ovImportBtn.trigger('click')
    expect(ui.dataImportModal).toEqual({
      connectionId: connId,
      database: 'FREEPDB1',
      schema: 'HESPER_OWNER',
      table: 'INVOICES',
    })
    ui.closeDataImportModal()

    // 3. DataImportModal explicitly blocks read-only connections even if opened directly
    conns.connections[0].readOnly = true
    const impModal = mount(DataImportModal, { global: { stubs: { teleport: true } } })
    ui.openDataImportModal({ connectionId: connId, database: 'FREEPDB1', schema: 'HESPER_OWNER', table: 'INVOICES' })
    await nextTick()
    expect(impModal.get('[data-testid="data-import-readonly-banner"]').text()).toContain('只读连接已拦截数据导入')
    expect(impModal.get('[data-testid="data-import-oracle-notice"]').text()).toContain('LOCK TABLE')
    expect((impModal.get('[data-testid="data-import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    ui.closeDataImportModal()

    // 4. ExplorerSidebar table context menu: Export CSV/JSON enabled on RO & RW; Import CSV/JSON disabled on RO with tooltip & enabled on RW
    const sidebar = mount(ExplorerSidebar)
    await flushPromises()
    await sidebar.get('[data-testid="explorer-conn-chevron"]').trigger('click')
    await flushPromises()
    await sidebar.get('[data-testid="explorer-db-chevron"]').trigger('click')
    await flushPromises()
    const schemaChevrons = sidebar.findAll('[data-testid="explorer-schema-chevron"]')
    if (schemaChevrons[0] && schemaChevrons[0].attributes('aria-expanded') !== 'true') {
      await schemaChevrons[0].trigger('click')
      await flushPromises()
    }
    const tableRow = sidebar.findAll('[title]').find((el) => el.attributes('title')?.startsWith('INVOICES - '))
    expect(tableRow).toBeTruthy()
    await tableRow!.trigger('contextmenu')
    await nextTick()
    expect((sidebar.get('[data-testid="explorer-ctx-export-data"]').element as HTMLButtonElement).disabled).toBe(false)
    expect((sidebar.get('[data-testid="explorer-ctx-import-data"]').element as HTMLButtonElement).disabled).toBe(true)
    expect(sidebar.get('[data-testid="explorer-ctx-import-data"]').attributes('title')).toContain('只读')

    // Export CSV/JSON works even on RO connection
    await sidebar.get('[data-testid="explorer-ctx-export-data"]').trigger('click')
    expect(ui.dataExportModal).toEqual({
      connectionId: connId,
      database: 'FREEPDB1',
      schema: 'HESPER_OWNER',
      table: 'INVOICES',
    })
    ui.closeDataExportModal()

    // Flip to RW -> Import CSV/JSON enabled in context menu
    conns.connections[0].readOnly = false
    await tableRow!.trigger('contextmenu')
    await nextTick()
    expect((sidebar.get('[data-testid="explorer-ctx-import-data"]').element as HTMLButtonElement).disabled).toBe(false)
    await sidebar.get('[data-testid="explorer-ctx-import-data"]').trigger('click')
    expect(ui.dataImportModal).toEqual({
      connectionId: connId,
      database: 'FREEPDB1',
      schema: 'HESPER_OWNER',
      table: 'INVOICES',
    })
    ui.closeDataImportModal()

    // 5. App.vue mounts DataExportModal & DataImportModal wired via useUiStore
    vi.spyOn(conns, 'loadConnections').mockResolvedValue()
    vi.spyOn(api, 'previewExportData').mockResolvedValueOnce({
      targetSnapshot: pgSnapshot({ connectionId: connId, engine: EngineType.EngineOracle, database: 'FREEPDB1', schema: 'HESPER_OWNER', readOnly: false }),
      columns: [makeColumn({ name: 'ID', dataType: 'NUMBER', ordinalPos: 1 })],
      canExport: true,
    })
    wsStore.tabs = []
    const appWrapper = mount(App, { global: { stubs: { teleport: true } } })
    ui.openDataExportModal({ connectionId: connId, database: 'FREEPDB1', schema: 'HESPER_OWNER', table: 'INVOICES' })
    await flushPromises()
    expect(appWrapper.find('[data-testid="data-export-modal"]').exists()).toBe(true)
    ui.closeDataExportModal()
    await nextTick()
    ui.openDataImportModal({ connectionId: connId, database: 'FREEPDB1', schema: 'HESPER_OWNER', table: 'INVOICES' })
    await nextTick()
    expect(appWrapper.find('[data-testid="data-import-modal"]').exists()).toBe(true)
    ui.closeDataImportModal()
  })

  it('validates duplicate/empty column mappings, fails closed on missing prod confirmTarget, and tracks export_data/import_data lifecycle in useTransferStore', async () => {
    const conns = useConnectionsStore()
    const transferStore = useTransferStore()
    const ui = useUiStore()
    const connId = 'mysql-prod-1'

    conns.connections = [
      makeConn({
        id: connId,
        name: 'MySQL Prod',
        driver: EngineType.EngineMySQL,
        envColor: 'red',
        readOnly: false,
      }),
    ]
    conns.activeMap[connId] = makeConnectResult({
      connectionId: connId,
      detectedType: EngineType.EngineMySQL,
      currentDb: 'shop',
      capabilities: { ...makeConnectResult().capabilities, hasSchemas: false },
    })

    // 1. Validate duplicate target mapping, all-skipped mapping, and missing prod confirmTarget fail-closed
    vi.spyOn(api, 'pickImportDataFile').mockResolvedValueOnce('/tmp/items.ndjson')
    vi.spyOn(api, 'previewImportData').mockResolvedValueOnce({
      targetSnapshot: pgSnapshot({ connectionId: connId, engine: EngineType.EngineMySQL, database: 'shop', schema: '' }),
      filePath: '/tmp/items.ndjson',
      fileSizeBytes: 512,
      detectedFormat: DataFileFormat.DataFormatNDJSON,
      detectedColumns: ['col_a', 'col_b'],
      sampleRows: [['x', 'y']],
      targetColumns: [
        makeColumn({ name: 'name', dataType: 'varchar', ordinalPos: 1 }),
        makeColumn({ name: 'note', dataType: 'text', ordinalPos: 2 }),
      ],
      suggestedMappings: [
        { sourceColumn: 'col_a', targetColumn: 'name', skip: false },
        { sourceColumn: 'col_b', targetColumn: 'note', skip: false },
      ],
      confirmTarget: '', // Missing confirmTarget on red prod connection -> MUST fail closed
      previewTruncated: false,
    })

    const modal = mount(DataImportModal, { global: { stubs: { teleport: true } } })
    ui.openDataImportModal({ connectionId: connId, database: 'shop', schema: '', table: 'items' })
    await flushPromises()
    await modal.get('[data-testid="data-import-pick-file-btn"]').trigger('click')
    await flushPromises()

    expect(modal.find('[data-testid="data-import-prod-missing-confirm-banner"]').exists()).toBe(true)
    expect((modal.get('[data-testid="data-import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // Duplicate target column mapping triggers validation error
    await modal.get('[data-testid="data-import-map-target-1"]').setValue('name')
    await nextTick()
    expect(modal.get('[data-testid="data-import-mapping-errors"]').text()).toContain('重复映射')

    // Skipping all columns triggers validation error
    await modal.get('[data-testid="data-import-map-skip-0"]').setValue(true)
    await modal.get('[data-testid="data-import-map-skip-1"]').setValue(true)
    await nextTick()
    expect(modal.get('[data-testid="data-import-mapping-errors"]').text()).toContain('至少映射一个')

    ui.closeDataImportModal()

    // 2. useTransferStore task ID prefixes & finishTask rowsImported/failedRows updates
    const expId = transferStore.generateTaskId(TransferKind.TransferKindExportData)
    const impId = transferStore.generateTaskId(TransferKind.TransferKindImportData)
    expect(expId.startsWith('export-data-')).toBe(true)
    expect(impId.startsWith('import-data-')).toBe(true)

    transferStore.startTask({
      taskId: impId,
      kind: TransferKind.TransferKindImportData,
      connectionId: connId,
      database: 'shop',
      schema: '',
      table: 'items',
      filePath: '/tmp/items.ndjson',
      totalBytes: 512,
    })
    expect(transferStore.hasActiveTransfersByKind(TransferKind.TransferKindImportData, connId)).toBe(true)

    transferStore.finishTask(impId, {
      taskId: impId,
      kind: TransferKind.TransferKindImportData,
      status: TransferStatus.TransferStatusPartialFailed,
      format: DataFileFormat.DataFormatNDJSON,
      filePath: '/tmp/items.ndjson',
      durationMs: 42,
      rowsImported: 18,
      failedRows: 2,
    })
    expect(transferStore.hasActiveTransfersByKind(TransferKind.TransferKindImportData, connId)).toBe(false)
    expect(transferStore.getTask(impId)?.progress.rowsProcessed).toBe(18)
    expect(transferStore.getTask(impId)?.progress.failedRows).toBe(2)
  })

  it('covers CodeRabbit fixes: empty column intersection on re-preview, in-flight parse option reload, persistent outcome_unknown per target, exact spaced/cased metadata column names, and dropped/refreshing write locks', async () => {
    const conns = useConnectionsStore()
    const schemaStore = useSchemaStore()
    const transferStore = useTransferStore()
    const ui = useUiStore()
    const connId = 'pg-cr-1'

    conns.connections = [
      makeConn({
        id: connId,
        name: 'PG Dev',
        driver: EngineType.EnginePostgres,
        envColor: 'green',
        readOnly: false,
      }),
    ]
    conns.activeMap[connId] = makeConnectResult({
      connectionId: connId,
      detectedType: EngineType.EnginePostgres,
      currentDb: 'app_db',
      currentSchema: 'app',
    })
    schemaStore.setDatabases(connId, [{ name: 'app_db', isSystem: false }])
    vi.spyOn(api, 'listDatabases').mockResolvedValue([{ name: 'app_db', isSystem: false }])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([{ name: 'app' }])
    vi.spyOn(api, 'listTables').mockResolvedValue([
      { database: 'app_db', schema: 'app', name: 'items', oid: 501, engine: 'heap', estimatedRows: 10 },
    ])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue({ database: 'app_db', schema: 'app', tables: {} })
    await schemaStore.loadSchemas(connId, 'app_db', true)
    schemaStore.objectsMap[schemaStore.objKey(connId, 'app_db', 'app')] = {
      tables: [{ database: 'app_db', schema: 'app', name: 'items', oid: 501, engine: 'heap', estimatedRows: 10 }],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }

    // 1. DataExportModal re-preview with preserveSelection keeps empty intersection instead of re-selecting excluded columns
    vi.spyOn(api, 'previewExportData')
      .mockResolvedValueOnce({
        targetSnapshot: pgSnapshot({ connectionId: connId }),
        columns: [
          makeColumn({ name: 'id', dataType: 'bigint', ordinalPos: 1 }),
          makeColumn({ name: 'secret', dataType: 'text', ordinalPos: 2 }),
          makeColumn({ name: 'legacy_col', dataType: 'text', ordinalPos: 3 }),
        ],
        canExport: true,
      })
      .mockResolvedValueOnce({
        targetSnapshot: pgSnapshot({ connectionId: connId, configVersion: 2 }),
        columns: [
          makeColumn({ name: 'id', dataType: 'bigint', ordinalPos: 1 }),
          makeColumn({ name: 'secret', dataType: 'text', ordinalPos: 2 }),
        ],
        canExport: true,
      })
    vi.spyOn(api, 'pickExportDataPath').mockResolvedValueOnce('/tmp/items.csv')

    const expModal = mount(DataExportModal, { global: { stubs: { teleport: true } } })
    ui.openDataExportModal({ connectionId: connId, database: 'app_db', schema: 'app', table: 'items' })
    await flushPromises()
    // Keep only legacy_col selected (exclude id & secret)
    await expModal.get('[data-testid="data-export-cols-clear"]').trigger('click')
    await expModal.get('[data-testid="data-export-col-check-legacy_col"]').trigger('change')
    await expModal.get('[data-testid="data-export-pick-path-btn"]').trigger('click')
    await flushPromises()

    // Trigger epoch invalidation & re-preview where legacy_col no longer exists -> must keep [] (NOT re-select id/secret!)
    vi.spyOn(api, 'saveConnection').mockResolvedValueOnce({ ...conns.connections[0], updatedAt: Date.now() })
    vi.spyOn(api, 'listConnections').mockResolvedValueOnce([...conns.connections])
    await conns.saveConnection({
      id: connId,
      name: 'PG Dev',
      driver: EngineType.EnginePostgres,
      envColor: 'green',
      readOnly: false,
      params: conns.connections[0].params,
      updatePassword: false,
    })
    await flushPromises()
    await expModal.get('[data-testid="data-export-repreview-btn"]').trigger('click')
    await flushPromises()
    expect((expModal.get('[data-testid="data-export-col-check-id"]').element as HTMLInputElement).checked).toBe(false)
    expect((expModal.get('[data-testid="data-export-col-check-secret"]').element as HTMLInputElement).checked).toBe(false)
    expect((expModal.get('[data-testid="data-export-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // 1b. pickSavePath disables format buttons while pending & discards stale path if modal closes/reopens
    let resolveDeferredPick!: (path: string) => void
    vi.spyOn(api, 'pickExportDataPath').mockImplementationOnce(
      () =>
        new Promise<string>((resolve) => {
          resolveDeferredPick = resolve
        }),
    )
    vi.spyOn(api, 'previewExportData').mockResolvedValueOnce({
      targetSnapshot: pgSnapshot({ connectionId: connId, configVersion: 3 }),
      columns: [makeColumn({ name: 'id', dataType: 'bigint', ordinalPos: 1 })],
      canExport: true,
    })
    const pickClick = expModal.get('[data-testid="data-export-pick-path-btn"]').trigger('click')
    await nextTick()
    expect((expModal.get('[data-testid="data-export-fmt-json-array"]').element as HTMLButtonElement).disabled).toBe(true)
    expect((expModal.get('[data-testid="data-export-fmt-ndjson"]').element as HTMLButtonElement).disabled).toBe(true)
    // Close & reopen modal for another table before picker resolves -> stale path must NOT land in new modal
    ui.closeDataExportModal()
    await nextTick()
    ui.openDataExportModal({ connectionId: connId, database: 'app_db', schema: 'app', table: 'other_items' })
    await flushPromises()
    resolveDeferredPick('/tmp/stale_items.csv')
    await pickClick
    await flushPromises()
    expect((expModal.get('[data-testid="data-export-file-path-input"]').element as HTMLInputElement).value).toBe('')
    expect((expModal.get('[data-testid="data-export-fmt-json-array"]').element as HTMLButtonElement).disabled).toBe(false)

    ui.closeDataExportModal()
    expModal.unmount()

    // 2. DataImportModal: in-flight parse option change invalidates stale preview + preserves exact spaced/cased metadata col names + persistent outcome_unknown per target
    let resolvePreview1!: (res: ImportDataPreview) => void
    let resolvePreview2!: (res: ImportDataPreview) => void
    const exactMetaCols: ColumnDetail[] = [
      makeColumn({ name: ' name ', dataType: 'text', ordinalPos: 1 }),
      makeColumn({ name: 'Name', dataType: 'text', ordinalPos: 2 }),
      makeColumn({ name: 'name', dataType: 'text', ordinalPos: 3 }),
    ]
    const freshPreview: ImportDataPreview = {
      targetSnapshot: pgSnapshot({ connectionId: connId }),
      filePath: '/tmp/exact.csv',
      fileSizeBytes: 256,
      detectedFormat: DataFileFormat.DataFormatCSV,
      detectedDelimiter: ',',
      detectedColumns: ['col_1', 'col_2', 'col_3'],
      sampleRows: [['a', 'b', 'c']],
      targetColumns: exactMetaCols,
      suggestedMappings: [
        { sourceColumn: 'col_1', targetColumn: ' name ', skip: false },
        { sourceColumn: 'col_2', targetColumn: 'Name', skip: false },
        { sourceColumn: 'col_3', targetColumn: 'name', skip: false },
      ],
      confirmTarget: 'app.items',
      previewTruncated: false,
    }
    vi.spyOn(api, 'pickImportDataFile').mockResolvedValue('/tmp/exact.csv')
    const impPreviewSpy = vi
      .spyOn(api, 'previewImportData')
      .mockImplementationOnce(
        () =>
          new Promise<ImportDataPreview>((resolve) => {
            resolvePreview1 = resolve
          }),
      )
      .mockImplementationOnce(
        () =>
          new Promise<ImportDataPreview>((resolve) => {
            resolvePreview2 = resolve
          }),
      )
      .mockResolvedValue(freshPreview)

    const impExecSpy = vi
      .spyOn(api, 'importTableData')
      .mockResolvedValueOnce({
        taskId: 'unk-1',
        kind: TransferKind.TransferKindImportData,
        status: TransferStatus.TransferStatusOutcomeUnknown,
        format: DataFileFormat.DataFormatCSV,
        filePath: '/tmp/exact.csv',
        durationMs: 30,
        requireInspectDdl: true,
      })
      .mockResolvedValueOnce({
        taskId: 'ok-2',
        kind: TransferKind.TransferKindImportData,
        status: TransferStatus.TransferStatusSucceeded,
        format: DataFileFormat.DataFormatCSV,
        filePath: '/tmp/exact.csv',
        durationMs: 25,
        rowsImported: 1,
      })

    const impModal = mount(DataImportModal, { global: { stubs: { teleport: true } } })
    ui.openDataImportModal({ connectionId: connId, database: 'app_db', schema: 'app', table: 'items' })
    await flushPromises()

    // Start initial preview (stays in-flight) -> toggle hasHeader while loading -> fires 2nd preview immediately
    const pickPromise = impModal.get('[data-testid="data-import-pick-file-btn"]').trigger('click')
    await nextTick()
    await nextTick()
    expect(impPreviewSpy).toHaveBeenCalledTimes(1)
    expect(impPreviewSpy.mock.calls[0][0].hasHeader).toBe(true)

    await impModal.get('[data-testid="data-import-has-header"]').setValue(false)
    await nextTick()
    expect(impPreviewSpy).toHaveBeenCalledTimes(2)
    expect(impPreviewSpy.mock.calls[1][0].hasHeader).toBe(false)

    // Stale 1st preview resolving late MUST be ignored (submit remains disabled)
    resolvePreview1({ ...freshPreview, detectedColumns: ['stale_col'] })
    await pickPromise
    await flushPromises()
    expect(impModal.find('[data-testid="data-import-sample-table"]').exists()).toBe(false)
    expect((impModal.get('[data-testid="data-import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // Matching 2nd preview resolves -> exact spaced & case-distinct metadata column names validate with ZERO errors!
    resolvePreview2(freshPreview)
    await flushPromises()
    expect(impModal.find('[data-testid="data-import-mapping-errors"]').exists()).toBe(false)
    expect((impModal.get('[data-testid="data-import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    // Submit -> sends verbatim ' name ', 'Name', 'name' and undefined confirmTarget (non-prod) -> returns outcome_unknown
    await impModal.get('[data-testid="data-import-submit-btn"]').trigger('click')
    await flushPromises()
    expect(impExecSpy.mock.calls[0][0].confirmTarget).toBeUndefined()
    expect(impExecSpy.mock.calls[0][0].mappings).toEqual([
      { sourceColumn: 'col_1', targetColumn: ' name ', skip: false },
      { sourceColumn: 'col_2', targetColumn: 'Name', skip: false },
      { sourceColumn: 'col_3', targetColumn: 'name', skip: false },
    ])
    expect(transferStore.getImportTargetUnknown({ connectionId: connId, database: 'app_db', schema: 'app', table: 'items' })).toBeTruthy()

    // Close & reopen on DIFFERENT target -> NOT blocked
    ui.closeDataImportModal()
    await nextTick()
    ui.openDataImportModal({ connectionId: connId, database: 'app_db', schema: 'app', table: 'other_tbl' })
    await nextTick()
    expect(impModal.find('[data-testid="data-import-outcome-unknown-banner"]').exists()).toBe(false)

    // Close & reopen on SAME target -> STILL shows persistent outcome_unknown alert & blocks submit even after re-picking file!
    ui.closeDataImportModal()
    await nextTick()
    ui.openDataImportModal({ connectionId: connId, database: 'app_db', schema: 'app', table: 'items' })
    await nextTick()
    expect(impModal.get('[data-testid="data-import-outcome-unknown-banner"]').text()).toContain('/tmp/exact.csv')
    await impModal.get('[data-testid="data-import-pick-file-btn"]').trigger('click')
    await flushPromises()
    expect((impModal.get('[data-testid="data-import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // Explicitly check ack -> unlocks submit & clears persisted unknown state on subsequent import
    await impModal.get('[data-testid="data-import-outcome-unknown-ack"]').setValue(true)
    expect((impModal.get('[data-testid="data-import-submit-btn"]').element as HTMLButtonElement).disabled).toBe(false)
    await impModal.get('[data-testid="data-import-submit-btn"]').trigger('click')
    await flushPromises()
    expect(transferStore.getImportTargetUnknown({ connectionId: connId, database: 'app_db', schema: 'app', table: 'items' })).toBeUndefined()
    ui.closeDataImportModal()
    impModal.unmount()

    // 3. TableBrowseView disables Import CSV/JSON when droppedNotice OR isTabStale is set (even on RW) while Export stays enabled
    const droppedBrowseTab = makeBrowseTab({
      id: 'browse-dropped',
      connectionId: connId,
      database: 'app_db',
      schema: 'app',
      table: 'items',
      droppedNotice: '表 items 原对象已被删除，请重新读取',
    })
    const droppedBrowse = mount(TableBrowseView, {
      props: { tab: droppedBrowseTab, active: true },
      global: { stubs: { DataGrid: true, PaginationBar: true, SessionBanner: true } },
    })
    expect((droppedBrowse.get('[data-testid="browse-export-data-btn"]').element as HTMLButtonElement).disabled).toBe(false)
    const droppedImportBtn = droppedBrowse.get('[data-testid="browse-import-data-btn"]')
    expect((droppedImportBtn.element as HTMLButtonElement).disabled).toBe(true)
    expect(droppedImportBtn.attributes('title')).toContain('重新读取')
    droppedBrowse.unmount()

    const staleBrowseTab = makeBrowseTab({
      id: 'browse-stale',
      connectionId: connId,
      database: 'app_db',
      schema: 'app',
      table: 'items',
      staleConnectionNotice: '连接配置已更新，请重新读取表数据后再导入',
    })
    const staleBrowse = mount(TableBrowseView, {
      props: { tab: staleBrowseTab, active: true },
      global: { stubs: { DataGrid: true, PaginationBar: true, SessionBanner: true } },
    })
    expect((staleBrowse.get('[data-testid="browse-export-data-btn"]').element as HTMLButtonElement).disabled).toBe(false)
    const staleImportBtn = staleBrowse.get('[data-testid="browse-import-data-btn"]')
    expect((staleImportBtn.element as HTMLButtonElement).disabled).toBe(true)
    expect(staleImportBtn.attributes('title')).toContain('重新读取')
    await staleImportBtn.trigger('click')
    expect(ui.dataImportModal).toBeNull()
    staleBrowse.unmount()

    // 4. ExplorerSidebar disables Import CSV/JSON during catalog refreshing while keeping Export CSV/JSON enabled
    schemaStore.setDatabases(connId, [{ name: 'app_db', isSystem: false }])
    await schemaStore.loadSchemas(connId, 'app_db', true)
    schemaStore.objectsMap[schemaStore.objKey(connId, 'app_db', 'app')] = {
      tables: [{ database: 'app_db', schema: 'app', name: 'items', oid: 501, engine: 'heap', estimatedRows: 10 }],
      views: [],
      sequences: [],
      loaded: true,
      loading: false,
    }
    const sidebar = mount(ExplorerSidebar)
    await flushPromises()
    await sidebar.get('[data-testid="explorer-conn-chevron"]').trigger('click')
    await flushPromises()
    await sidebar.get('[data-testid="explorer-db-chevron"]').trigger('click')
    await flushPromises()
    const schChevrons = sidebar.findAll('[data-testid="explorer-schema-chevron"]')
    if (schChevrons[0] && schChevrons[0].attributes('aria-expanded') !== 'true') {
      await schChevrons[0].trigger('click')
      await flushPromises()
    }
    const itemRow = sidebar.findAll('[title]').find((el) => el.attributes('title')?.startsWith('items - '))
    expect(itemRow).toBeTruthy()
    await itemRow!.trigger('contextmenu')
    await nextTick()
    expect((sidebar.get('[data-testid="explorer-ctx-import-data"]').element as HTMLButtonElement).disabled).toBe(false)

    // Flip catalog to refreshing -> Import disabled with refreshing tooltip, Export stays enabled
    schemaStore.objectsMap[schemaStore.objKey(connId, 'app_db', 'app')].loading = true
    await nextTick()
    expect((sidebar.get('[data-testid="explorer-ctx-export-data"]').element as HTMLButtonElement).disabled).toBe(false)
    const refreshingImportBtn = sidebar.get('[data-testid="explorer-ctx-import-data"]')
    expect((refreshingImportBtn.element as HTMLButtonElement).disabled).toBe(true)
    expect(refreshingImportBtn.attributes('title')).toContain('刷新')
    sidebar.unmount()
  })
})
