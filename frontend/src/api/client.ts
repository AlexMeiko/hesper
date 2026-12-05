import {
  ErrorCode,
  UPDATE_DOWNLOAD_PROGRESS_EVENT,
  streamUrl,
  type AppError,
  type AppInfo,
  type ApplyGridChangesRequest,
  type ApplyGridChangesResponse,
  type ApplyTableDesignRequest,
  type BrowseTableRequest,
  type BrowseTableResponse,
  type CancelExecutionResponse,
  type CleanupPreview,
  type CleanupPreviewRequest,
  type CleanupVerifyRequest,
  type CleanupVerifyResult,
  type CompletionCatalog,
  type ConnectionDTO,
  type ConnectResult,
  type DataFileFormat,
  type DatabaseInfo,
  type DropObjectsRequest,
  type DropVerifyRequest,
  type DropVerifyResult,
  type ERGraphRequest,
  type ERGraphResult,
  type ExecuteSQLRequest,
  type ExecuteSQLResponse,
  type ExplainResult,
  type ExplainSQLRequest,
  type ExportDataPreview,
  type ExportDataPreviewRequest,
  type ExportDataRequest,
  type ExportSQLPreview,
  type ExportSQLPreviewRequest,
  type ExportSQLRequest,
  type FetchResultPageRequest,
  type FetchResultPageResponse,
  type ImportDataPreview,
  type ImportDataPreviewRequest,
  type ImportDataRequest,
  type ImportSQLPreview,
  type ImportSQLPreviewRequest,
  type ImportSQLRequest,
  type MigrationReport,
  type ObjectSummary,
  type PreviewGridChangesRequest,
  type PreviewGridChangesResponse,
  type QueryHistoryItem,
  type SaveConnectionRequest,
  type SchemaDiffRequest,
  type SchemaDiffResult,
  type SchemaInfo,
  type SessionStateEvent,
  type TableDesignPlan,
  type TableDesignPlanRequest,
  type TableDesignSpec,
  type TableDetail,
  type TableSummary,
  type TabSessionInfo,
  type TestConnectionResult,
  type TransferProgressEvent,
  type TransferResult,
  type TruncateTablesRequest,
  type UpdateCheckResult,
  type UpdateDownloadProgress,
  type UpdateDownloadRequest,
  type UpdateDownloadResult,
  type ViewDefinition,
} from './types'

export * from './types'

// Lazy-load Wails binding modules on first actual RPC invocation so importing stores/api in
// unit tests (where individual api methods are mocked) never initializes @wailsio/runtime.
const connBinding = () => import('@bindings/hesper/internal/binding/connectionbinding')
const schemaBinding = () => import('@bindings/hesper/internal/binding/schemabinding')
const queryBinding = () => import('@bindings/hesper/internal/binding/querybinding')
const changeBinding = () => import('@bindings/hesper/internal/binding/changebinding')
const designerBinding = () => import('@bindings/hesper/internal/binding/designerbinding')
const erBinding = () => import('@bindings/hesper/internal/binding/erbinding')
const schemaDiffBinding = () => import('@bindings/hesper/internal/binding/schemadiffbinding')
const transferBinding = () => import('@bindings/hesper/internal/binding/transferbinding')
const updaterBinding = () => import('@bindings/hesper/internal/binding/updaterbinding')

export function isAppError(err: unknown): err is AppError {
  if (!err || typeof err !== 'object') return false
  const e = err as Partial<AppError>
  return typeof e.code === 'string' && typeof e.message === 'string' && typeof e.retrySafe === 'boolean'
}

function normalizeAppError(obj: Partial<AppError> | null | undefined): AppError | null {
  if (!obj || typeof obj.code !== 'string' || typeof obj.message !== 'string') {
    return null
  }
  return {
    code: obj.code as ErrorCode,
    message: obj.message,
    detail: obj.detail,
    sqlState: obj.sqlState,
    line: obj.line,
    column: obj.column,
    position: obj.position,
    retrySafe: Boolean(obj.retrySafe),
    sessionState: obj.sessionState,
    sessionEpoch: typeof obj.sessionEpoch === 'number' ? obj.sessionEpoch : undefined,
    hostKeyChallenge: obj.hostKeyChallenge ?? undefined,
    sshAuthPrompt: obj.sshAuthPrompt ?? undefined,
    credentialSaved: obj.credentialSaved ? true : undefined,
    saveWarning: obj.saveWarning || undefined,
    conflictRowKey: obj.conflictRowKey || undefined,
  }
}

function tryParseAppErrorJSON(raw: string): AppError | null {
  const trimmed = raw.trim()
  const idx = trimmed.indexOf('{')
  if (idx < 0) return null
  try {
    return normalizeAppError(JSON.parse(trimmed.slice(idx)) as Partial<AppError>)
  } catch {
    return null
  }
}

function extractAppErrorFromCause(cause: unknown, depth = 0): AppError | null {
  if (depth > 4 || cause == null) return null
  if (typeof cause === 'string') {
    return tryParseAppErrorJSON(cause)
  }
  if (typeof cause === 'object') {
    const direct = normalizeAppError(cause as Partial<AppError>)
    if (direct) return direct
    if ('cause' in cause && (cause as { cause: unknown }).cause !== undefined) {
      const nested = extractAppErrorFromCause((cause as { cause: unknown }).cause, depth + 1)
      if (nested) return nested
    }
    if ('message' in cause && typeof (cause as { message: unknown }).message === 'string') {
      return tryParseAppErrorJSON((cause as { message: string }).message)
    }
  }
  return null
}

/**
 * Extracts a structured AppError from any Wails v3 rejection payload.
 * Inspects Error.cause first (Wails 3.1.0 places structured Go errors on err.cause),
 * then falls back to top-level structured objects and JSON-encoded error messages.
 */
export function parseAppError(err: unknown): AppError {
  if (isAppError(err)) {
    return normalizeAppError(err) ?? err
  }
  if (err && typeof err === 'object') {
    if ('cause' in err && (err as { cause: unknown }).cause !== undefined) {
      const fromCause = extractAppErrorFromCause((err as { cause: unknown }).cause)
      if (fromCause) return fromCause
    }

    const normalized = normalizeAppError(err as Partial<AppError>)
    if (normalized) return normalized

    if ('message' in err && typeof (err as { message: unknown }).message === 'string') {
      const msg = (err as { message: string }).message
      return (
        tryParseAppErrorJSON(msg) ?? {
          code: ErrorCode.ErrInternal,
          message: msg,
          retrySafe: false,
        }
      )
    }
  }
  if (typeof err === 'string') {
    return (
      tryParseAppErrorJSON(err) ?? {
        code: ErrorCode.ErrInternal,
        message: err,
        retrySafe: false,
      }
    )
  }
  return {
    code: ErrorCode.ErrInternal,
    message: '发生未知错误',
    detail: String(err),
    retrySafe: false,
  }
}

async function call<T>(fn: () => Promise<T>): Promise<T> {
  try {
    return await fn()
  } catch (err) {
    throw parseAppError(err)
  }
}

export const api = {
  // --- Connections ---
  async listConnections(): Promise<ConnectionDTO[]> {
    return (await call(async () => (await connBinding()).ListConnections())) ?? []
  },
  saveConnection(req: SaveConnectionRequest): Promise<ConnectionDTO> {
    return call(async () => (await connBinding()).SaveConnection(req))
  },
  deleteConnection(id: string): Promise<void> {
    return call(async () => (await connBinding()).DeleteConnection(id))
  },
  testConnection(req: SaveConnectionRequest): Promise<TestConnectionResult> {
    return call(async () => (await connBinding()).TestConnection(req))
  },
  trustSSHHostKey(hostPort: string, algorithm: string, fingerprint: string): Promise<void> {
    return call(async () => (await connBinding()).TrustSSHHostKey(hostPort, algorithm, fingerprint))
  },
  connect(connID: string): Promise<ConnectResult> {
    return call(async () => (await connBinding()).Connect(connID))
  },
  connectWithSSHSecret(connID: string, sshSecret: string, saveSecret: boolean): Promise<ConnectResult> {
    return call(async () => (await connBinding()).ConnectWithSSHSecret(connID, sshSecret, saveSecret))
  },
  disconnect(connID: string): Promise<void> {
    return call(async () => (await connBinding()).Disconnect(connID))
  },
  pickSQLiteFile(): Promise<string> {
    return call(async () => (await connBinding()).PickSQLiteFile())
  },
  pickLocalFile(kind: string): Promise<string> {
    return call(async () => (await connBinding()).PickLocalFile(kind))
  },

  // --- Schema / Explorer (Track A) ---
  async listDatabases(connID: string): Promise<DatabaseInfo[]> {
    return (await call(async () => (await schemaBinding()).ListDatabases(connID))) ?? []
  },
  async listSchemas(connID: string, db: string): Promise<string[]> {
    return (await call(async () => (await schemaBinding()).ListSchemas(connID, db))) ?? []
  },
  async listSchemaInfos(connID: string, db: string): Promise<SchemaInfo[]> {
    return (await call(async () => (await schemaBinding()).ListSchemaInfos(connID, db))) ?? []
  },
  async listTables(connID: string, db: string, schema: string): Promise<TableSummary[]> {
    return (await call(async () => (await schemaBinding()).ListTables(connID, db, schema))) ?? []
  },
  async listViews(connID: string, db: string, schema: string): Promise<ObjectSummary[]> {
    return (await call(async () => (await schemaBinding()).ListViews(connID, db, schema))) ?? []
  },
  async listSequences(connID: string, db: string, schema: string): Promise<ObjectSummary[]> {
    return (await call(async () => (await schemaBinding()).ListSequences(connID, db, schema))) ?? []
  },
  getTableDetail(connID: string, db: string, schema: string, table: string): Promise<TableDetail | null> {
    return call(async () => (await schemaBinding()).GetTableDetail(connID, db, schema, table))
  },
  getTableDDL(connID: string, db: string, schema: string, table: string): Promise<string> {
    return call(async () => (await schemaBinding()).GetTableDDL(connID, db, schema, table))
  },
  getViewDefinition(connID: string, db: string, schema: string, view: string): Promise<ViewDefinition> {
    return call(async () => (await schemaBinding()).GetViewDefinition(connID, db, schema, view))
  },
  fetchCompletionCatalog(connID: string, db: string, schema: string): Promise<CompletionCatalog | null> {
    return call(async () => (await schemaBinding()).FetchCompletionCatalog(connID, db, schema))
  },
  previewCleanup(req: CleanupPreviewRequest): Promise<CleanupPreview> {
    return call(async () => (await schemaBinding()).PreviewCleanup(req))
  },
  truncateTables(req: TruncateTablesRequest): Promise<MigrationReport> {
    return call(async () => (await schemaBinding()).TruncateTables(req))
  },
  truncateTablesWithSSHSecret(
    req: TruncateTablesRequest,
    sshSecret: string,
    saveSecret: boolean,
  ): Promise<MigrationReport> {
    return call(async () => (await schemaBinding()).TruncateTablesWithSSHSecret(req, sshSecret, saveSecret))
  },
  dropObjects(req: DropObjectsRequest): Promise<MigrationReport> {
    return call(async () => (await schemaBinding()).DropObjects(req))
  },
  dropObjectsWithSSHSecret(
    req: DropObjectsRequest,
    sshSecret: string,
    saveSecret: boolean,
  ): Promise<MigrationReport> {
    return call(async () => (await schemaBinding()).DropObjectsWithSSHSecret(req, sshSecret, saveSecret))
  },
  verifyCleanupTargets(req: CleanupVerifyRequest): Promise<CleanupVerifyResult> {
    return call(async () => (await schemaBinding()).VerifyCleanupTargets(req))
  },
  verifyCleanupTargetsWithSSHSecret(
    req: CleanupVerifyRequest,
    sshSecret: string,
    saveSecret: boolean,
  ): Promise<CleanupVerifyResult> {
    return call(async () => (await schemaBinding()).VerifyCleanupTargetsWithSSHSecret(req, sshSecret, saveSecret))
  },
  verifyDropTargets(req: DropVerifyRequest): Promise<DropVerifyResult> {
    return call(async () => (await schemaBinding()).VerifyDropTargets(req))
  },
  verifyDropTargetsWithSSHSecret(
    req: DropVerifyRequest,
    sshSecret: string,
    saveSecret: boolean,
  ): Promise<DropVerifyResult> {
    return call(async () => (await schemaBinding()).VerifyDropTargetsWithSSHSecret(req, sshSecret, saveSecret))
  },

  // --- Query & Live Browse (Track A Browse + Track B Dedicated Query Session) ---
  openTabSession(tabID: string, connID: string, db: string, schema: string): Promise<TabSessionInfo> {
    return call(async () => (await queryBinding()).OpenTabSession(tabID, connID, db, schema))
  },
  openTabSessionWithSSHSecret(
    tabID: string,
    connID: string,
    db: string,
    schema: string,
    sshSecret: string,
    saveSecret: boolean,
  ): Promise<TabSessionInfo> {
    return call(async () =>
      (await queryBinding()).OpenTabSessionWithSSHSecret(tabID, connID, db, schema, sshSecret, saveSecret),
    )
  },
  switchTabDatabase(tabID: string, targetDB: string): Promise<TabSessionInfo> {
    return call(async () => (await queryBinding()).SwitchTabDatabase(tabID, targetDB))
  },
  switchTabSchema(tabID: string, targetSchema: string): Promise<TabSessionInfo> {
    return call(async () => (await queryBinding()).SwitchTabSchema(tabID, targetSchema))
  },
  reconnectTabSession(tabID: string, db: string, schema: string): Promise<TabSessionInfo> {
    return call(async () => (await queryBinding()).ReconnectTabSession(tabID, db, schema))
  },
  reconnectTabSessionWithSSHSecret(
    tabID: string,
    db: string,
    schema: string,
    sshSecret: string,
    saveSecret: boolean,
  ): Promise<TabSessionInfo> {
    return call(async () =>
      (await queryBinding()).ReconnectTabSessionWithSSHSecret(tabID, db, schema, sshSecret, saveSecret),
    )
  },
  closeTab(tabID: string): Promise<void> {
    return call(async () => (await queryBinding()).CloseTab(tabID))
  },
  browseTable(req: BrowseTableRequest): Promise<BrowseTableResponse | null> {
    return call(async () => (await queryBinding()).BrowseTable(req))
  },
  executeSQL(req: ExecuteSQLRequest): Promise<ExecuteSQLResponse | null> {
    return call(async () => (await queryBinding()).ExecuteSQL(req))
  },
  async explainSQL(req: ExplainSQLRequest): Promise<ExplainResult> {
    const res = await call(async () => (await queryBinding()).ExplainSQL(req))
    if (!res) {
      throw { code: ErrorCode.ErrInternal, message: '未获取到执行计划结果', retrySafe: false } satisfies AppError
    }
    return res
  },
  fetchResultPage(req: FetchResultPageRequest): Promise<FetchResultPageResponse | null> {
    return call(async () => (await queryBinding()).FetchResultPage(req))
  },
  cancelExecution(tabID: string, execID: string): Promise<CancelExecutionResponse> {
    return call(async () => (await queryBinding()).CancelExecution(tabID, execID))
  },
  forceAbortSession(tabID: string): Promise<TabSessionInfo> {
    return call(async () => (await queryBinding()).ForceAbortSession(tabID))
  },
  async listHistory(connID: string, limit = 80): Promise<QueryHistoryItem[]> {
    return (await call(async () => (await queryBinding()).ListHistory(connID, limit))) ?? []
  },

  // --- Transactional Grid Writes (Preview & Apply) ---
  previewGridChanges(req: PreviewGridChangesRequest): Promise<PreviewGridChangesResponse> {
    return call(async () => (await changeBinding()).PreviewGridChanges(req))
  },
  previewGridChangesWithSSHSecret(
    req: PreviewGridChangesRequest,
    sshSecret: string,
    saveSecret: boolean,
  ): Promise<PreviewGridChangesResponse> {
    return call(async () => (await changeBinding()).PreviewGridChangesWithSSHSecret(req, sshSecret, saveSecret))
  },
  applyGridChanges(req: ApplyGridChangesRequest): Promise<ApplyGridChangesResponse> {
    return call(async () => (await changeBinding()).ApplyGridChanges(req))
  },
  applyGridChangesWithSSHSecret(
    req: ApplyGridChangesRequest,
    sshSecret: string,
    saveSecret: boolean,
  ): Promise<ApplyGridChangesResponse> {
    return call(async () => (await changeBinding()).ApplyGridChangesWithSSHSecret(req, sshSecret, saveSecret))
  },

  // --- Streaming SQL Export / Import (PR #15) ---
  pickExportSQLPath(defaultFilename: string): Promise<string> {
    return call(async () => (await transferBinding()).PickExportSQLPath(defaultFilename))
  },
  pickImportSQLFile(): Promise<string> {
    return call(async () => (await transferBinding()).PickImportSQLFile())
  },
  previewExportSQL(req: ExportSQLPreviewRequest): Promise<ExportSQLPreview> {
    return call(async () => (await transferBinding()).PreviewExportSQL(req))
  },
  previewExportSQLWithSSHSecret(
    req: ExportSQLPreviewRequest,
    sshSecret: string,
    saveSecret: boolean,
  ): Promise<ExportSQLPreview> {
    return call(async () => (await transferBinding()).PreviewExportSQLWithSSHSecret(req, sshSecret, saveSecret))
  },
  exportTablesSQL(req: ExportSQLRequest): Promise<TransferResult> {
    return call(async () => (await transferBinding()).ExportTablesSQL(req))
  },
  exportTablesSQLWithSSHSecret(
    req: ExportSQLRequest,
    sshSecret: string,
    saveSecret: boolean,
  ): Promise<TransferResult> {
    return call(async () => (await transferBinding()).ExportTablesSQLWithSSHSecret(req, sshSecret, saveSecret))
  },
  previewImportSQL(req: ImportSQLPreviewRequest): Promise<ImportSQLPreview> {
    return call(async () => (await transferBinding()).PreviewImportSQL(req))
  },
  importSQLFile(req: ImportSQLRequest): Promise<TransferResult> {
    return call(async () => (await transferBinding()).ImportSQLFile(req))
  },
  importSQLFileWithSSHSecret(
    req: ImportSQLRequest,
    sshSecret: string,
    saveSecret: boolean,
  ): Promise<TransferResult> {
    return call(async () => (await transferBinding()).ImportSQLFileWithSSHSecret(req, sshSecret, saveSecret))
  },
  cancelTransfer(taskID: string): Promise<boolean> {
    return call(async () => (await transferBinding()).CancelTransfer(taskID))
  },

  // --- Streaming CSV / JSON Data Export / Import (PR #17) ---
  pickExportDataPath(defaultFilename: string, format: DataFileFormat | string): Promise<string> {
    return call(async () => (await transferBinding()).PickExportDataPath(defaultFilename, format))
  },
  pickImportDataFile(): Promise<string> {
    return call(async () => (await transferBinding()).PickImportDataFile())
  },
  previewExportData(req: ExportDataPreviewRequest): Promise<ExportDataPreview> {
    return call(async () => (await transferBinding()).PreviewExportData(req))
  },
  previewExportDataWithSSHSecret(
    req: ExportDataPreviewRequest,
    sshSecret: string,
    saveSecret: boolean,
  ): Promise<ExportDataPreview> {
    return call(async () => (await transferBinding()).PreviewExportDataWithSSHSecret(req, sshSecret, saveSecret))
  },
  exportTableData(req: ExportDataRequest): Promise<TransferResult> {
    return call(async () => (await transferBinding()).ExportTableData(req))
  },
  exportTableDataWithSSHSecret(
    req: ExportDataRequest,
    sshSecret: string,
    saveSecret: boolean,
  ): Promise<TransferResult> {
    return call(async () => (await transferBinding()).ExportTableDataWithSSHSecret(req, sshSecret, saveSecret))
  },
  previewImportData(req: ImportDataPreviewRequest): Promise<ImportDataPreview> {
    return call(async () => (await transferBinding()).PreviewImportData(req))
  },
  importTableData(req: ImportDataRequest): Promise<TransferResult> {
    return call(async () => (await transferBinding()).ImportTableData(req))
  },
  importTableDataWithSSHSecret(
    req: ImportDataRequest,
    sshSecret: string,
    saveSecret: boolean,
  ): Promise<TransferResult> {
    return call(async () => (await transferBinding()).ImportTableDataWithSSHSecret(req, sshSecret, saveSecret))
  },

  // --- Transparent Table Designer (PR #18) ---
  async loadTableDesign(connID: string, db: string, schema: string, table: string): Promise<TableDesignSpec> {
    const res = await call(async () => (await designerBinding()).LoadTableDesign(connID, db, schema, table))
    if (!res) {
      throw { code: ErrorCode.ErrInternal, message: '未获取到表结构设计数据', retrySafe: false } satisfies AppError
    }
    return res
  },
  async loadTableDesignWithSSHSecret(
    connID: string,
    db: string,
    schema: string,
    table: string,
    sshSecret: string,
    saveSecret: boolean,
  ): Promise<TableDesignSpec> {
    const res = await call(async () =>
      (await designerBinding()).LoadTableDesignWithSSHSecret(connID, db, schema, table, sshSecret, saveSecret),
    )
    if (!res) {
      throw { code: ErrorCode.ErrInternal, message: '未获取到表结构设计数据', retrySafe: false } satisfies AppError
    }
    return res
  },
  async previewTableDesign(req: TableDesignPlanRequest): Promise<TableDesignPlan> {
    const res = await call(async () => (await designerBinding()).PreviewTableDesign(req))
    if (!res) {
      throw { code: ErrorCode.ErrInternal, message: '未获取到迁移计划预览', retrySafe: false } satisfies AppError
    }
    return res
  },
  async previewTableDesignWithSSHSecret(
    req: TableDesignPlanRequest,
    sshSecret: string,
    saveSecret: boolean,
  ): Promise<TableDesignPlan> {
    const res = await call(async () =>
      (await designerBinding()).PreviewTableDesignWithSSHSecret(req, sshSecret, saveSecret),
    )
    if (!res) {
      throw { code: ErrorCode.ErrInternal, message: '未获取到迁移计划预览', retrySafe: false } satisfies AppError
    }
    return res
  },
  async applyTableDesign(req: ApplyTableDesignRequest): Promise<MigrationReport> {
    const res = await call(async () => (await designerBinding()).ApplyTableDesign(req))
    if (!res) {
      throw { code: ErrorCode.ErrInternal, message: '未获取到表结构变更执行报告', retrySafe: false } satisfies AppError
    }
    return res
  },
  async applyTableDesignWithSSHSecret(
    req: ApplyTableDesignRequest,
    sshSecret: string,
    saveSecret: boolean,
  ): Promise<MigrationReport> {
    const res = await call(async () =>
      (await designerBinding()).ApplyTableDesignWithSSHSecret(req, sshSecret, saveSecret),
    )
    if (!res) {
      throw { code: ErrorCode.ErrInternal, message: '未获取到表结构变更执行报告', retrySafe: false } satisfies AppError
    }
    return res
  },

  // --- 5-Engine Schema Diff (PR #19) ---
  async compareSchemas(req: SchemaDiffRequest): Promise<SchemaDiffResult> {
    const res = await call(async () => (await schemaDiffBinding()).CompareSchemas(req))
    if (!res) {
      throw { code: ErrorCode.ErrInternal, message: '未获取到结构对比结果', retrySafe: false } satisfies AppError
    }
    return res
  },

  // --- 5-Engine Visual ER Diagram (PR #20) ---
  async getSchemaERGraph(req: ERGraphRequest): Promise<ERGraphResult> {
    const res = await call(async () => (await erBinding()).GetSchemaERGraph(req))
    if (!res) {
      throw { code: ErrorCode.ErrInternal, message: '未获取到 ER 关系图数据', retrySafe: false } satisfies AppError
    }
    return {
      ...res,
      tables: (res.tables ?? []).map((t) => ({
        ...t,
        columns: t.columns ?? [],
        primaryKeys: t.primaryKeys ?? [],
      })),
      edges: (res.edges ?? []).map((e) => ({
        ...e,
        sourceColumns: e.sourceColumns ?? [],
        targetColumns: e.targetColumns ?? [],
      })),
    }
  },

  // --- In-App Update Checker & SHA-256 Verified Release Download (PR #21) ---
  getAppInfo(): Promise<AppInfo> {
    return call(async () => (await updaterBinding()).GetAppInfo())
  },
  async checkForUpdates(): Promise<UpdateCheckResult> {
    const res = await call(async () => (await updaterBinding()).CheckForUpdates())
    if (!res) {
      throw { code: ErrorCode.ErrInternal, message: '未获取到更新检查结果', retrySafe: true } satisfies AppError
    }
    return res
  },
  pickUpdateSavePath(defaultName: string): Promise<string> {
    return call(async () => (await updaterBinding()).PickUpdateSavePath(defaultName))
  },
  async downloadUpdate(req: UpdateDownloadRequest): Promise<UpdateDownloadResult> {
    const res = await call(async () => (await updaterBinding()).DownloadUpdate(req))
    if (!res) {
      throw { code: ErrorCode.ErrInternal, message: '未获取到更新包下载结果', retrySafe: false } satisfies AppError
    }
    return res
  },
  cancelUpdateDownload(taskID: string): Promise<boolean> {
    return call(async () => (await updaterBinding()).CancelUpdateDownload(taskID))
  },
  openReleaseURL(rawURL: string): Promise<void> {
    return call(async () => (await updaterBinding()).OpenReleaseURL(rawURL))
  },

  // --- Background Wails Events ---
  onUpdateDownloadProgress(handler: (evt: UpdateDownloadProgress) => void): () => void {
    // Avoid booting @wailsio/runtime background timers/fetches in headless unit tests.
    if ((import.meta as { env?: { MODE?: string } }).env?.MODE === 'test') {
      return () => {}
    }
    let canceled = false
    let unsub: (() => void) | null = null
    void import('@wailsio/runtime')
      .then(({ Events }) => {
        if (canceled) return
        unsub = Events.On(UPDATE_DOWNLOAD_PROGRESS_EVENT, (ev: { data?: UpdateDownloadProgress }) => {
          if (ev?.data && typeof ev.data.taskId === 'string') {
            handler(ev.data)
          }
        })
      })
      .catch(() => {
        // Ignore in non-Wails preview environments
      })
    return () => {
      canceled = true
      if (unsub) {
        unsub()
        unsub = null
      }
    }
  },
  onTransferProgress(handler: (evt: TransferProgressEvent) => void): () => void {
    // Avoid booting @wailsio/runtime background timers/fetches in headless unit tests.
    if ((import.meta as { env?: { MODE?: string } }).env?.MODE === 'test') {
      return () => {}
    }
    let canceled = false
    let unsub: (() => void) | null = null
    void import('@wailsio/runtime')
      .then(({ Events }) => {
        if (canceled) return
        unsub = Events.On('transfer:progress', (ev: { data?: TransferProgressEvent }) => {
          if (ev?.data && typeof ev.data.taskId === 'string') {
            handler(ev.data)
          }
        })
      })
      .catch(() => {
        // Ignore in non-Wails preview environments
      })
    return () => {
      canceled = true
      if (unsub) {
        unsub()
        unsub = null
      }
    }
  },
  onSessionStateChanged(handler: (evt: SessionStateEvent) => void): () => void {
    // Avoid booting @wailsio/runtime background timers/fetches in headless unit tests.
    if ((import.meta as { env?: { MODE?: string } }).env?.MODE === 'test') {
      return () => {}
    }
    let canceled = false
    let unsub: (() => void) | null = null
    void Promise.all([import('@wailsio/runtime'), import('@bindings/events')])
      .then(([{ Events }, { SessionStateChanged }]) => {
        if (canceled) return
        unsub = Events.On(SessionStateChanged, (ev: { data?: SessionStateEvent }) => {
          if (ev?.data && typeof ev.data.tabId === 'string') {
            handler(ev.data)
          }
        })
      })
      .catch(() => {
        // Ignore in non-Wails preview environments
      })
    return () => {
      canceled = true
      if (unsub) {
        unsub()
        unsub = null
      }
    }
  },

  // --- Desktop Frameless Window Controls ---
  isWailsRuntime(): boolean {
    if (typeof window === 'undefined') return false
    if (api.hasDesktopWindowControls()) return true
    const w = window as unknown as { _wails?: unknown; wails?: unknown }
    if (w._wails || w.wails) return true
    // Intentionally allow non-test browser sessions so Hesper's `-tags server` HTTP mode
    // (where desktop WebView globals are absent) works while headless Vitest runs stay silent.
    return (import.meta as { env?: { MODE?: string } }).env?.MODE !== 'test'
  },
  hasDesktopWindowControls(): boolean {
    if (typeof window === 'undefined') return false
    const w = window as unknown as {
      chrome?: { webview?: { postMessage?: unknown } }
      webkit?: { messageHandlers?: { external?: { postMessage?: unknown } } }
    }
    return Boolean(w.chrome?.webview?.postMessage || w.webkit?.messageHandlers?.external?.postMessage)
  },
  async windowMinimise(): Promise<void> {
    if (!api.hasDesktopWindowControls()) return
    const { Window } = await import('@wailsio/runtime')
    await Window.Minimise()
  },
  async windowToggleMaximise(): Promise<boolean> {
    if (!api.hasDesktopWindowControls()) return false
    const { Window } = await import('@wailsio/runtime')
    await Window.ToggleMaximise()
    return Boolean(await Window.IsMaximised())
  },
  async windowClose(): Promise<void> {
    if (!api.hasDesktopWindowControls()) return
    const { Window } = await import('@wailsio/runtime')
    await Window.Close()
  },
  onWindowMaximiseChanged(handler: (maximised: boolean) => void): () => void {
    if ((import.meta as { env?: { MODE?: string } }).env?.MODE === 'test' || !api.hasDesktopWindowControls()) {
      return () => {}
    }
    let canceled = false
    const unsubs: Array<() => void> = []
    void import('@wailsio/runtime')
      .then(({ Events, Window }) => {
        if (canceled) return
        void Window.IsMaximised()
          .then((m) => {
            if (!canceled) handler(Boolean(m))
          })
          .catch(() => {})
        unsubs.push(
          Events.On(Events.Types.Common.WindowMaximise, () => handler(true)),
          Events.On(Events.Types.Common.WindowUnMaximise, () => handler(false)),
          Events.On(Events.Types.Common.WindowRestore, () => handler(false)),
        )
      })
      .catch(() => {})
    return () => {
      canceled = true
      for (const u of unsubs) u()
      unsubs.length = 0
    }
  },

  // --- Binary / Oversized Stream URL ---
  streamUrl,
}
