import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick, ref } from 'vue'
import { api, parseAppError } from '@/api/client'
import {
  CellInputMode,
  EngineType,
  ErrorCode,
  GridApplyOutcome,
  RowIdentityKind,
  SessionState,
  ValueKind,
  type BrowseTableResponse,
  type CellValue,
  type ColumnDetail,
  type ColumnMeta,
  type PreviewGridChangesResponse,
  type TableDetail,
} from '@/api/types'
import ChangePlanModal from '@/components/ChangePlanModal.vue'
import ConfirmDialog from '@/components/ConfirmDialog.vue'
import ConnectionModal from '@/components/ConnectionModal.vue'
import ExplorerSidebar from '@/components/ExplorerSidebar.vue'
import SettingsModal from '@/components/SettingsModal.vue'
import SSHSecretModal from '@/components/SSHSecretModal.vue'
import TableBrowseView from '@/components/TableBrowseView.vue'
import ValueInspector from '@/components/ValueInspector.vue'
import { useShortcuts } from '@/composables/useShortcuts'
import { useConnectionsStore } from '@/stores/connections'
import { useGridEditStore } from '@/stores/gridEdit'
import { useSettingsStore } from '@/stores/settings'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore } from '@/stores/workspace'
import { rowsToInsertSQL } from '@/utils/format'
import { getCellEditGuard, getTableWriteCapabilities } from '@/utils/gridEdit'
import { formatJsonLossless, minifyJsonLossless } from '@/utils/jsonFormat'
import { runWithSSHChallenges } from '@/utils/sshChallenge'
import { makeConn, makeConnectResult, makeSqliteConn, makeSqliteConnectResult, mockVirtualViewport } from './testHelpers'

const BASE_COLUMNS: ColumnMeta[] = [
  { name: 'id', databaseType: 'BIGINT', kind: ValueKind.KindBigInt, nullable: false, isPrimaryKey: true },
  { name: 'name', databaseType: 'VARCHAR(64)', kind: ValueKind.KindString, nullable: false },
  { name: 'val', databaseType: 'INT', kind: ValueKind.KindInt, nullable: true },
  { name: 'meta', databaseType: 'JSON', kind: ValueKind.KindJSON, nullable: true },
  { name: 'raw_blob', databaseType: 'BLOB', kind: ValueKind.KindBinary, nullable: true },
  { name: 'gen_col', databaseType: 'VARCHAR(64)', kind: ValueKind.KindString, nullable: true },
]

const BASE_COLUMN_DETAILS: ColumnDetail[] = [
  {
    name: 'id',
    dataType: 'bigint',
    columnType: 'BIGINT',
    nullable: false,
    isPrimaryKey: true,
    hasDefault: true,
    autoIncrement: true,
    insertable: true,
    updatable: true,
    ordinalPos: 1,
  },
  {
    name: 'name',
    dataType: 'varchar',
    columnType: 'VARCHAR(64)',
    nullable: false,
    isPrimaryKey: false,
    hasDefault: false,
    autoIncrement: false,
    insertable: true,
    updatable: true,
    ordinalPos: 2,
  },
  {
    name: 'val',
    dataType: 'int',
    columnType: 'INT',
    nullable: true,
    isPrimaryKey: false,
    hasDefault: false,
    autoIncrement: false,
    insertable: true,
    updatable: true,
    ordinalPos: 3,
  },
  {
    name: 'meta',
    dataType: 'json',
    columnType: 'JSON',
    nullable: true,
    isPrimaryKey: false,
    hasDefault: false,
    autoIncrement: false,
    insertable: true,
    updatable: true,
    ordinalPos: 4,
  },
  {
    name: 'raw_blob',
    dataType: 'blob',
    columnType: 'BLOB',
    nullable: true,
    isPrimaryKey: false,
    hasDefault: false,
    autoIncrement: false,
    insertable: false,
    updatable: false,
    readOnlyReason: 'BLOB 二进制列暂不支持网格文本写入',
    ordinalPos: 5,
  },
  {
    name: 'gen_col',
    dataType: 'varchar',
    columnType: 'VARCHAR(64)',
    nullable: true,
    isPrimaryKey: false,
    hasDefault: false,
    autoIncrement: false,
    generatedKind: 'virtual',
    insertable: false,
    updatable: false,
    readOnlyReason: 'GENERATED ALWAYS 虚拟生成列不可手动写入',
    ordinalPos: 6,
  },
]

function makeBrowseResp(
  rows: CellValue[][] = [
    [
      { kind: ValueKind.KindBigInt, text: '1' },
      { kind: ValueKind.KindString, text: 'alice' },
      { kind: ValueKind.KindInt, text: '10' },
      { kind: ValueKind.KindJSON, text: '{"id":9007199254740993,"esc":"a\\/b\\u003c","dec":10.00}' },
      { kind: ValueKind.KindBinary, text: '0xDEADBEEF', byteLength: 4 },
      { kind: ValueKind.KindString, text: 'alice-gen' },
    ],
    [
      { kind: ValueKind.KindBigInt, text: '2' },
      { kind: ValueKind.KindString, text: 'bob' },
      { kind: ValueKind.KindNull },
      { kind: ValueKind.KindNull },
      { kind: ValueKind.KindNull },
      { kind: ValueKind.KindString, text: 'bob-gen' },
    ],
  ],
  overrides: Partial<BrowseTableResponse> = {},
): BrowseTableResponse {
  return {
    columns: BASE_COLUMNS,
    rows,
    page: 1,
    pageSize: 200,
    hasMore: false,
    totalKnown: true,
    totalRows: rows.length,
    durationMs: 3,
    executedSql: 'SELECT * FROM "users" ORDER BY "id" ASC LIMIT 200',
    stableOrderUsed: true,
    orderColumns: ['id'],
    editability: {
      canWrite: true,
      rowIdentity: RowIdentityKind.RowIdentityPrimaryKey,
      keyColumns: ['id'],
      batchTransactional: true,
      storageEngine: 'InnoDB',
      reasons: [],
    },
    tableIdentity: {
      databaseOid: 16384,
      schemaOid: 2200,
      relationOid: 24576,
    },
    ...overrides,
  }
}

function makeTableDetail(overrides: Partial<TableDetail> = {}): TableDetail {
  return {
    database: 'app_db',
    schema: 'public',
    name: 'users',
    engine: 'InnoDB',
    columns: BASE_COLUMN_DETAILS,
    indexes: [{ name: 'PRIMARY', columns: ['id'], unique: true, primary: true }],
    editability: {
      canWrite: true,
      rowIdentity: RowIdentityKind.RowIdentityPrimaryKey,
      keyColumns: ['id'],
      batchTransactional: true,
      storageEngine: 'InnoDB',
      reasons: [],
    },
    ...overrides,
  }
}

function makePreviewResp(overrides: Partial<PreviewGridChangesResponse> = {}): PreviewGridChangesResponse {
  return {
    planId: 'plan-100',
    steps: [
      {
        index: 0,
        op: 'update',
        rowKey: 'row-1',
        sql: 'UPDATE "users" SET "val" = $1 WHERE "id" = $2 AND "val" = $3',
        previewSql: 'UPDATE "users" SET "val" = 20 WHERE "id" = 1 AND "val" = 10',
        params: ['20', '1', '10'],
      },
    ],
    deleteCount: 0,
    updateCount: 1,
    insertCount: 0,
    isProduction: false,
    ...overrides,
  }
}

describe('Grid Inline Editing & Transactional Change Plan', () => {
  let restoreViewport: (() => void) | null = null

  beforeEach(() => {
    setActivePinia(createPinia())
    localStorage.clear()
    vi.restoreAllMocks()
    restoreViewport = mockVirtualViewport(1280, 600)
  })

  afterEach(() => {
    restoreViewport?.()
    restoreViewport = null
    document.body.innerHTML = ''
  })

  it('parses Wails 3.1.0 structured errors from Error.cause (object, JSON string, nested) preserving conflictRowKey and prompts', () => {
    const expiredErr = new Error('plan expired')
    ;(expiredErr as Error & { cause?: unknown }).cause = {
      code: ErrorCode.ErrPlanInvalidated,
      message: '变更计划已过期，请重新预览',
      retrySafe: false,
    }
    const parsedExpired = parseAppError(expiredErr)
    expect(parsedExpired.code).toBe(ErrorCode.ErrPlanInvalidated)
    expect(parsedExpired.message).toBe('变更计划已过期，请重新预览')

    const sshErr = new Error('ssh auth')
    ;(sshErr as Error & { cause?: unknown }).cause = JSON.stringify({
      code: ErrorCode.ErrAuthFailed,
      message: '需要 SSH 密码',
      retrySafe: true,
      sshAuthPrompt: { hostPort: '10.0.0.1:22', username: 'ops', authMethod: 'password' },
    })
    const parsedSSH = parseAppError(sshErr)
    expect(parsedSSH.code).toBe(ErrorCode.ErrAuthFailed)
    expect(parsedSSH.sshAuthPrompt?.hostPort).toBe('10.0.0.1:22')
    expect(parsedSSH.retrySafe).toBe(true)

    const conflictErr = new Error('conflict')
    ;(conflictErr as Error & { cause?: unknown }).cause = {
      code: ErrorCode.ErrConcurrencyConflict,
      message: '并发冲突',
      conflictRowKey: 'row-201',
      retrySafe: false,
    }
    expect(parseAppError(conflictErr).conflictRowKey).toBe('row-201')
  })

  it('lossless JSON formatter preserves 64-bit integers, decimals, escapes, and key order while changing only external whitespace', () => {
    const raw = '{"id":9007199254740993,"esc":"a\\/b\\u003c","dec":10.00,"z":1,"a":2}'
    const pretty = formatJsonLossless(raw, 2)
    expect(pretty.ok).toBe(true)
    if (!pretty.ok) return
    expect(pretty.text).toContain('9007199254740993')
    expect(pretty.text).toContain('"a\\/b\\u003c"')
    expect(pretty.text).toContain('10.00')
    expect(pretty.text.indexOf('"z"')).toBeLessThan(pretty.text.indexOf('"a"'))

    const minified = minifyJsonLossless(pretty.text)
    expect(minified.ok).toBe(true)
    if (!minified.ok) return
    expect(minified.text).toBe(raw)

    const invalid = formatJsonLossless('{"broken": 01}')
    expect(invalid.ok).toBe(false)
  })

  it('builds requests strictly per backend contract: full composite unique key originals, delete-over-update, SQLite storageClass, and sparse Undo/Redo', () => {
    const gridEdit = useGridEditStore()
    const cols: ColumnMeta[] = [
      { name: 'tenant_id', databaseType: 'TEXT', kind: ValueKind.KindString, nullable: false },
      { name: 'code', databaseType: 'TEXT', kind: ValueKind.KindString, nullable: false },
      { name: 'amount', databaseType: 'INTEGER', kind: ValueKind.KindInt, nullable: true },
      { name: 'raw_blob', databaseType: 'BLOB', kind: ValueKind.KindBinary, nullable: true },
    ]
    const rows: CellValue[][] = [
      [
        { kind: ValueKind.KindString, text: 't1', storageClass: 'text' },
        { kind: ValueKind.KindString, text: 'c1', storageClass: 'text' },
        { kind: ValueKind.KindInt, text: '10', storageClass: 'integer' },
        { kind: ValueKind.KindBinary, text: '0x01', storageClass: 'blob' },
      ],
      [
        { kind: ValueKind.KindString, text: 't1', storageClass: 'text' },
        { kind: ValueKind.KindString, text: 'c2', storageClass: 'text' },
        { kind: ValueKind.KindNull, storageClass: 'null' },
        { kind: ValueKind.KindNull, storageClass: 'null' },
      ],
    ]
    const editability = {
      canWrite: true,
      rowIdentity: RowIdentityKind.RowIdentityUniqueNotNull,
      keyColumns: ['tenant_id', 'code'],
      batchTransactional: true,
      reasons: [],
    }
    const detail = makeTableDetail({
      columns: [
        { ...BASE_COLUMN_DETAILS[1], name: 'tenant_id', ordinalPos: 1 },
        { ...BASE_COLUMN_DETAILS[1], name: 'code', ordinalPos: 2 },
        { ...BASE_COLUMN_DETAILS[2], name: 'amount', ordinalPos: 3 },
        { ...BASE_COLUMN_DETAILS[4], name: 'raw_blob', ordinalPos: 4 },
      ],
      editability,
    })

    // Modify one column of the composite unique key on row 0
    gridEdit.setExistingCell('tab-1', 0, 'code', rows[0][1], { mode: CellInputMode.CellInputLiteral, text: 'c1-new' })
    // Reject CellInputDefault on existing-row UPDATE
    gridEdit.setExistingCell('tab-1', 0, 'amount', rows[0][2], { mode: CellInputMode.CellInputDefault })
    expect(gridEdit.getDraft('tab-1')?.updates[0]?.amount).toBeUndefined()

    // Distinguish NULL vs empty string "" on row 1
    gridEdit.setExistingCell('tab-1', 1, 'amount', rows[1][2], { mode: CellInputMode.CellInputLiteral, text: '' })
    expect(gridEdit.hasChanges('tab-1')).toBe(true)
    expect(gridEdit.getDraft('tab-1')?.updates[1]?.amount).toEqual({
      mode: CellInputMode.CellInputLiteral,
      text: '',
    })
    // Setting NULL back folds to no-op
    gridEdit.setExistingCell('tab-1', 1, 'amount', rows[1][2], { mode: CellInputMode.CellInputNull })
    expect(gridEdit.getDraft('tab-1')?.updates[1]).toBeUndefined()

    // Edit then delete row 0 -> only delete emitted; un-deleting restores prior edit!
    gridEdit.toggleDeleteExistingRow('tab-1', 0)
    const reqDeleted = gridEdit.buildPreviewRequest({
      tabId: 'tab-1',
      connectionId: 'conn-1',
      database: 'main',
      schema: '',
      table: 'items',
      rowNumberOffset: 200,
      columns: cols,
      rows,
      editability,
      tableDetail: detail,
    })
    expect(reqDeleted.deletes).toHaveLength(1)
    expect(reqDeleted.deletes![0].rowKey).toBe('row-201')
    expect(reqDeleted.deletes![0].keyValues).toEqual({
      tenant_id: { kind: ValueKind.KindString, text: 't1', truncated: undefined, storageClass: 'text' },
      code: { kind: ValueKind.KindString, text: 'c1', truncated: undefined, storageClass: 'text' },
    })
    expect(reqDeleted.updates).toHaveLength(0)

    // Un-delete restores edit; keyValues still holds original 'c1' while newValues holds 'c1-new'
    gridEdit.toggleDeleteExistingRow('tab-1', 0)
    const insKey = gridEdit.addInsertRow('tab-1')!
    gridEdit.setInsertCell('tab-1', insKey, 'tenant_id', { mode: CellInputMode.CellInputLiteral, text: 't2' })
    gridEdit.setInsertCell('tab-1', insKey, 'code', { mode: CellInputMode.CellInputDefault })
    gridEdit.setInsertCell('tab-1', insKey, 'raw_blob', { mode: CellInputMode.CellInputLiteral, text: 'ignored' })

    const reqUpdated = gridEdit.buildPreviewRequest({
      tabId: 'tab-1',
      connectionId: 'conn-1',
      database: 'main',
      schema: '',
      table: 'items',
      rowNumberOffset: 200,
      columns: cols,
      rows,
      editability,
      tableDetail: detail,
    })
    expect(reqUpdated.updates).toHaveLength(1)
    expect(reqUpdated.updates![0].keyValues?.code?.text).toBe('c1')
    expect(reqUpdated.updates![0].originalValues?.code?.storageClass).toBe('text')
    expect(reqUpdated.updates![0].newValues?.code).toEqual({ mode: CellInputMode.CellInputLiteral, text: 'c1-new' })
    expect(reqUpdated.inserts).toEqual([
      {
        rowKey: insKey,
        values: { tenant_id: { mode: CellInputMode.CellInputLiteral, text: 't2' } },
      },
    ])

    // Undo / Redo works sparsely
    expect(gridEdit.undo('tab-1')).toBe(true)
    expect(gridEdit.redo('tab-1')).toBe(true)
  })

  it('prevents drafts from an old DB being previewed after editing the same connection to point to a new DB', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()
    const gridEdit = useGridEditStore()

    const connOld = makeSqliteConn('sqlite-1', { name: 'my-sqlite', params: { host: '', port: 0, username: '', defaultDatabase: '', filePath: '/tmp/old.db', tls: { mode: 'disable' } } })
    connStore.connections = [connOld]
    connStore.activeMap['sqlite-1'] = makeSqliteConnectResult('sqlite-1')

    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail({ database: 'main', schema: '' }))
    const previewSpy = vi.spyOn(api, 'previewGridChanges').mockResolvedValue(makePreviewResp())
    const saveSpy = vi.spyOn(api, 'saveConnection')
    vi.spyOn(api, 'listConnections').mockResolvedValue([
      { ...connOld, params: { ...connOld.params, filePath: '/tmp/new.db' } },
    ])

    const tab = await wsStore.openTableBrowse('sqlite-1', 'main', '', 'users')
    // Edit 2 rows on old DB
    gridEdit.setExistingCell(tab.id, 0, 'name', tab.response!.rows![0]![1], { mode: CellInputMode.CellInputLiteral, text: 'alice-old' })
    gridEdit.setExistingCell(tab.id, 1, 'name', tab.response!.rows![1]![1], { mode: CellInputMode.CellInputLiteral, text: 'bob-old' })
    expect(gridEdit.getChangeCounts(tab.id).updateCount).toBe(2)

    const wrapper = mount({
      components: { ConnectionModal, ConfirmDialog, ChangePlanModal },
      template: '<div><ConnectionModal /><ChangePlanModal /><ConfirmDialog /></div>',
    })

    // 1. Open ConnectionModal to edit same connection -> user CANCELS confirmation -> drafts MUST stay intact
    uiStore.openEditConnectionModal(connOld)
    await flushPromises()
    await wrapper.find('form').trigger('submit.prevent')
    await nextTick()
    expect(uiStore.confirmDialog).not.toBeNull()
    await wrapper.find('[data-testid="confirm-dialog-cancel-btn"]').trigger('click')
    await flushPromises()
    expect(saveSpy).not.toHaveBeenCalled()
    expect(gridEdit.getChangeCounts(tab.id).updateCount).toBe(2)

    // 2. User confirms, but api.saveConnection FAILS -> drafts MUST stay intact
    saveSpy.mockRejectedValueOnce({ code: ErrorCode.ErrInternal, message: 'disk error', retrySafe: false })
    await wrapper.find('form').trigger('submit.prevent')
    await nextTick()
    await wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').trigger('click')
    await flushPromises()
    expect(gridEdit.getChangeCounts(tab.id).updateCount).toBe(2)
    expect(wsStore.isBrowseTabStale(tab)).toBe(false)

    // 3. User confirms and api.saveConnection SUCCEEDS -> connEpoch bumps, old page & drafts invalidated, preview blocked!
    saveSpy.mockResolvedValueOnce({ ...connOld, params: { ...connOld.params, filePath: '/tmp/new.db' } })
    await wrapper.find('form').trigger('submit.prevent')
    await nextTick()
    await wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').trigger('click')
    await flushPromises()

    expect(wsStore.isBrowseTabStale(tab)).toBe(true)
    expect(gridEdit.hasChanges(tab.id)).toBe(false)

    // Even if ChangePlanModal is opened against the stale tab, PreviewGridChanges MUST NOT be sent to new DB
    uiStore.openChangePlanModal(tab.id)
    await flushPromises()
    expect(previewSpy).not.toHaveBeenCalled()
    expect(wrapper.find('[data-testid="change-plan-stale-banner"]').exists()).toBe(true)

    wrapper.unmount()
  })

  it('keeps batch committed without restoring drafts when Apply succeeds but post-commit refresh fails', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()
    const gridEdit = useGridEditStore()

    connStore.connections = [makeConn({ id: 'c-1', envColor: 'green' })]
    connStore.activeMap['c-1'] = makeConnectResult({ connectionId: 'c-1' })

    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValueOnce(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())
    vi.spyOn(api, 'previewGridChanges').mockResolvedValue(makePreviewResp())
    vi.spyOn(api, 'applyGridChanges').mockResolvedValue({
      planId: 'plan-100',
      outcome: GridApplyOutcome.GridApplyCommitted,
      appliedCount: 1,
      deleteCount: 0,
      updateCount: 1,
      insertCount: 0,
    })

    const tab = await wsStore.openTableBrowse('c-1', 'app_db', 'public', 'users')
    gridEdit.setExistingCell(tab.id, 0, 'val', tab.response!.rows![0]![2], { mode: CellInputMode.CellInputLiteral, text: '20' })

    // Next browseTable (post-commit refresh) fails!
    browseSpy.mockRejectedValueOnce({ code: ErrorCode.ErrConnectionFailed, message: 'network blip', retrySafe: true })

    const wrapper = mount({
      components: { TableBrowseView, ChangePlanModal },
      setup: () => ({ tab }),
      template: '<div><TableBrowseView :tab="tab" /><ChangePlanModal /></div>',
    })

    uiStore.openChangePlanModal(tab.id)
    await flushPromises()
    await wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
    await flushPromises()

    // Drafts MUST NOT be restored; banner explicitly states committed + refresh failed; editing locked
    expect(gridEdit.hasChanges(tab.id)).toBe(false)
    expect(gridEdit.hasPostCommitRefreshError(tab.id)).toBe(true)
    expect(wrapper.find('[data-testid="browse-post-commit-refresh-banner"]').text()).toContain('已提交，刷新失败')
    expect(wrapper.find('[data-testid="browse-draft-bar"]').exists()).toBe(false)
    expect((wrapper.find('[data-testid="browse-add-row-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // Clicking "重新读取表数据" when DB recovers clears the post-commit failure banner
    browseSpy.mockResolvedValueOnce(makeBrowseResp())
    await wrapper.find('[data-testid="browse-post-commit-reload-btn"]').trigger('click')
    await flushPromises()
    expect(gridEdit.hasPostCommitRefreshError(tab.id)).toBe(false)
    expect(wrapper.find('[data-testid="browse-post-commit-refresh-banner"]').exists()).toBe(false)

    wrapper.unmount()
  })

  it('blocks duplicate Apply during submission and never opens a new plan on ERR_INVALID_ARGUMENT', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()
    const gridEdit = useGridEditStore()

    connStore.connections = [makeConn({ id: 'c-1', envColor: 'green' })]
    connStore.activeMap['c-1'] = makeConnectResult({ connectionId: 'c-1' })

    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())
    vi.spyOn(api, 'previewGridChanges').mockResolvedValue(makePreviewResp())

    let rejectApply!: (reason?: unknown) => void
    const applySpy = vi.spyOn(api, 'applyGridChanges').mockImplementation(
      () =>
        new Promise((_resolve, reject) => {
          rejectApply = reject
        }),
    )

    const tab = await wsStore.openTableBrowse('c-1', 'app_db', 'public', 'users')
    gridEdit.setExistingCell(tab.id, 0, 'val', tab.response!.rows![0]![2], { mode: CellInputMode.CellInputLiteral, text: '20' })

    const wrapper = mount({
      components: { TableBrowseView, ChangePlanModal },
      setup: () => {
        useShortcuts()
        return { tab }
      },
      template: '<div><TableBrowseView :tab="tab" /><ChangePlanModal /></div>',
    })

    uiStore.openChangePlanModal(tab.id)
    await flushPromises()

    // Click submit once -> now in submitting state
    await wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
    await nextTick()
    expect(gridEdit.isSubmitting(tab.id)).toBe(true)
    expect(applySpy).toHaveBeenCalledTimes(1)

    // Duplicate click, Ctrl+S, refresh, closeTab are ALL blocked while submitting
    await wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 's', ctrlKey: true }))
    expect(await wsStore.refreshBrowseTab(tab.id)).toBe(false)
    await wsStore.closeTab(tab.id)
    expect(wsStore.findBrowseTab(tab.id)).toBeDefined()
    expect(applySpy).toHaveBeenCalledTimes(1)

    // Backend rejects with ERR_INVALID_ARGUMENT (plan Preparing/Executing) via Error.cause
    const busyErr = new Error('busy')
    ;(busyErr as Error & { cause?: unknown }).cause = {
      code: ErrorCode.ErrInvalidArgument,
      message: '该变更计划正在提交中，请勿重复提交',
      retrySafe: false,
    }
    rejectApply(busyErr)
    await flushPromises()

    // MUST NOT open re-preview or submit buttons!
    expect(wrapper.find('[data-testid="change-plan-regenerate-btn"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="change-plan-submit-btn"]').exists()).toBe(false)
    expect(gridEdit.isCommitUnknown(tab.id)).toBe(true)

    wrapper.unmount()
  })

  it('locks drafts on unknown outcome, renders pure DB value 10 (not frozen 20) on verify refresh, blocks Ctrl+S after closing modal, and unlocks only on explicit acknowledgment', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()
    const gridEdit = useGridEditStore()

    connStore.connections = [
      makeConn({
        id: 'c-1',
        name: 'prod-pg',
        envColor: 'red',
        params: { host: '10.1.2.3', port: 5432, username: 'pg', defaultDatabase: 'app_db', tls: { mode: 'disable' } },
      }),
    ]
    connStore.activeMap['c-1'] = makeConnectResult({ connectionId: 'c-1' })

    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())
    const previewSpy = vi.spyOn(api, 'previewGridChanges').mockResolvedValue(makePreviewResp({ isProduction: true }))
    vi.spyOn(api, 'applyGridChanges').mockResolvedValue({
      planId: 'plan-100',
      outcome: GridApplyOutcome.GridApplyUnknown,
      appliedCount: 0,
      deleteCount: 0,
      updateCount: 0,
      insertCount: 0,
      error: {
        code: ErrorCode.ErrCommitOutcomeUnknown,
        message: 'COMMIT 已发出但在收到确认前断连',
        retrySafe: false,
      },
    })

    const tab = await wsStore.openTableBrowse('c-1', 'app_db', 'public', 'users')
    // Change val 10 -> 20, add a draft insert row, and mark row 2 deleted
    gridEdit.setExistingCell(tab.id, 0, 'val', tab.response!.rows![0]![2], { mode: CellInputMode.CellInputLiteral, text: '20' })
    const insKey = gridEdit.addInsertRow(tab.id)!
    gridEdit.setInsertCell(tab.id, insKey, 'name', { mode: CellInputMode.CellInputLiteral, text: 'ghost-insert' })
    gridEdit.toggleDeleteExistingRow(tab.id, 1)

    const wrapper = mount(
      {
        components: { TableBrowseView, ChangePlanModal, ConfirmDialog },
        setup: () => {
          useShortcuts()
          return { tab }
        },
        template: '<div><TableBrowseView :tab="tab" /><ChangePlanModal /><ConfirmDialog /></div>',
      },
      { attachTo: document.body },
    )

    uiStore.openChangePlanModal(tab.id)
    await flushPromises()

    // Production connection warning shown & Cancel button focused by default!
    expect(wrapper.find('[data-testid="change-plan-prod-warning"]').exists()).toBe(true)
    expect(document.activeElement).toBe(wrapper.find('[data-testid="change-plan-cancel-btn"]').element)

    // Submit -> unknown outcome
    await wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
    await flushPromises()

    // NEVER render submit/retry button!
    expect(wrapper.find('[data-testid="change-plan-commit-unknown-banner"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="change-plan-submit-btn"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="change-plan-commit-unknown-banner"]').text()).toContain('postgres://10.1.2.3:5432')

    // Close modal -> Ctrl+S, Undo/Redo, ordinary refresh MUST ALL remain blocked!
    await wrapper.find('[data-testid="change-plan-close-btn"]').trigger('click')
    await flushPromises()
    expect(uiStore.changePlanTabId).toBeNull()

    previewSpy.mockClear()
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 's', ctrlKey: true }))
    await flushPromises()
    expect(uiStore.changePlanTabId).toBeNull()
    expect(previewSpy).not.toHaveBeenCalled()
    expect(gridEdit.undo(tab.id)).toBe(false)
    expect(await wsStore.refreshBrowseTab(tab.id)).toBe(false)

    // Refresh for verification -> DB returns 10 -> grid MUST display 10 (NOT frozen 20), NO insert row, NO delete strike!
    browseSpy.mockResolvedValueOnce(makeBrowseResp())
    await wrapper.find('[data-testid="browse-refresh-unknown-btn"]').trigger('click')
    await flushPromises()

    const valCell = wrapper.find('[data-row-key="row-1"][data-cell-col="2"]')
    expect(valCell.text()).toContain('10')
    expect(valCell.text()).not.toContain('20')
    expect(wrapper.find(`[data-row-key="${insKey}"]`).exists()).toBe(false)
    expect(wrapper.find('[data-row-key="row-2"]').attributes('data-row-deleted')).toBeUndefined()
    // Frozen summary displays what was intended ("val" = 20), and unknown lock is STILL active!
    expect(wrapper.find('[data-testid="browse-unknown-frozen-summary"]').text()).toContain('20')
    expect(gridEdit.isCommitUnknown(tab.id)).toBe(true)

    // Simulate connection state change (e.g. reconnect/config change) -> conservative wording shown
    vi.spyOn(api, 'disconnect').mockResolvedValue()
    await connStore.disconnect('c-1')
    await flushPromises()
    expect(wrapper.find('[data-testid="browse-commit-unknown-banner"]').text()).toContain(
      '连接状态已变化，无法自动确认仍是原目标',
    )
    expect(wrapper.find('[data-testid="browse-refresh-unknown-btn"]').exists()).toBe(false)

    // Explicit user acknowledgment clears lock, frozen drafts, undo/redo, and old planId
    await wrapper.find('[data-testid="browse-ack-unknown-btn"]').trigger('click')
    await nextTick()
    await wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').trigger('click')
    await flushPromises()
    expect(gridEdit.isCommitUnknown(tab.id)).toBe(false)
    expect(gridEdit.hasChanges(tab.id)).toBe(false)
    expect(gridEdit.canUndo(tab.id)).toBe(false)

    wrapper.unmount()
  })

  it('handles SSH challenge retry with the SAME planId, expired plan re-preview, concurrency conflict locating, and 0-step empty preview', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()
    const gridEdit = useGridEditStore()

    connStore.connections = [makeConn({ id: 'c-1', envColor: 'green' })]
    connStore.activeMap['c-1'] = makeConnectResult({ connectionId: 'c-1' })

    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())
    const previewSpy = vi.spyOn(api, 'previewGridChanges')
    const applySpy = vi.spyOn(api, 'applyGridChanges')
    const applyWithSecretSpy = vi.spyOn(api, 'applyGridChangesWithSSHSecret')

    const tab = await wsStore.openTableBrowse('c-1', 'app_db', 'public', 'users')
    gridEdit.setExistingCell(tab.id, 0, 'val', tab.response!.rows![0]![2], { mode: CellInputMode.CellInputLiteral, text: '99' })

    const wrapper = mount({
      components: { TableBrowseView, ChangePlanModal, SSHSecretModal },
      setup: () => ({ tab }),
      template: '<div><TableBrowseView :tab="tab" /><ChangePlanModal /><SSHSecretModal /></div>',
    })

    // Case A: 0-step preview shows "没有实际变更" with no submit button
    previewSpy.mockResolvedValueOnce(makePreviewResp({ steps: [], updateCount: 0 }))
    uiStore.openChangePlanModal(tab.id)
    await flushPromises()
    expect(wrapper.find('[data-testid="change-plan-empty"]').text()).toContain('没有实际变更')
    expect(wrapper.find('[data-testid="change-plan-submit-btn"]').exists()).toBe(false)
    uiStore.closeChangePlanModal()
    await nextTick()

    // Case B: Expired plan via Wails Error.cause -> preserves drafts and offers re-preview
    previewSpy.mockResolvedValueOnce(makePreviewResp({ planId: 'plan-old' }))
    const expiredErr = new Error('expired')
    ;(expiredErr as Error & { cause?: unknown }).cause = {
      code: ErrorCode.ErrPlanInvalidated,
      message: '变更计划已过期，请重新预览',
      retrySafe: false,
    }
    applySpy.mockRejectedValueOnce(expiredErr)

    uiStore.openChangePlanModal(tab.id)
    await flushPromises()
    await wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
    await flushPromises()

    expect(gridEdit.isCommitUnknown(tab.id)).toBe(false)
    expect(gridEdit.hasChanges(tab.id)).toBe(true)
    expect(wrapper.find('[data-testid="change-plan-regenerate-btn"]').exists()).toBe(true)

    // Case C: Regenerate preview -> concurrency conflict reads resp.conflictRowKey and preserves drafts
    previewSpy.mockResolvedValueOnce(makePreviewResp({ planId: 'plan-conflict' }))
    applySpy.mockResolvedValueOnce({
      planId: 'plan-conflict',
      outcome: GridApplyOutcome.GridApplyNotCommitted,
      appliedCount: 0,
      deleteCount: 0,
      updateCount: 0,
      insertCount: 0,
      conflictRowKey: 'row-1',
      error: { code: ErrorCode.ErrConcurrencyConflict, message: 'row modified concurrently', retrySafe: false },
    })
    await wrapper.find('[data-testid="change-plan-regenerate-btn"]').trigger('click')
    await flushPromises()
    await wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
    await flushPromises()

    expect(gridEdit.hasChanges(tab.id)).toBe(true)
    expect(gridEdit.getDraft(tab.id)?.conflictRowKey).toBe('row-1')
    await wrapper.find('[data-testid="change-plan-locate-conflict-btn"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-row-key="row-1"]').attributes('data-row-conflict')).toBe('true')

    // Case D: SSH auth challenge on Apply -> retries with the EXACT SAME planId via applyGridChangesWithSSHSecret!
    previewSpy.mockResolvedValueOnce(makePreviewResp({ planId: 'plan-ssh-same' }))
    const sshErr = new Error('ssh')
    ;(sshErr as Error & { cause?: unknown }).cause = {
      code: ErrorCode.ErrAuthFailed,
      message: '请输入 SSH 密码',
      retrySafe: true,
      sshAuthPrompt: { hostPort: 'bastion:22', username: 'ops', authMethod: 'password' },
    }
    applySpy.mockRejectedValueOnce(sshErr)
    applyWithSecretSpy.mockResolvedValueOnce({
      planId: 'plan-ssh-same',
      outcome: GridApplyOutcome.GridApplyCommitted,
      appliedCount: 1,
      deleteCount: 0,
      updateCount: 1,
      insertCount: 0,
    })

    uiStore.openChangePlanModal(tab.id)
    await flushPromises()
    const submitPromise = wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
    await flushPromises()
    expect(uiStore.sshSecretPrompt).not.toBeNull()
    uiStore.resolveSSHSecret({ secret: 's3cr3t', saveSecret: false })
    await submitPromise
    await flushPromises()

    expect(applyWithSecretSpy).toHaveBeenCalledWith(
      { connectionId: 'c-1', planId: 'plan-ssh-same' },
      's3cr3t',
      false,
    )
    expect(gridEdit.hasChanges(tab.id)).toBe(false)

    wrapper.unmount()
  })

  it('preserves big-integer JSON verbatim across popover and ValueInspector shared NewCellValue buffer and handles Ctrl+S / Ctrl+Z / Esc precedence', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()
    const gridEdit = useGridEditStore()

    connStore.connections = [makeConn({ id: 'c-1', envColor: 'green' })]
    connStore.activeMap['c-1'] = makeConnectResult({ connectionId: 'c-1' })

    const rawJson = '{"id":9007199254740993,"esc":"a\\/b\\u003c","dec":10.00}'
    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())
    vi.spyOn(api, 'previewGridChanges').mockResolvedValue(makePreviewResp())

    const tab = await wsStore.openTableBrowse('c-1', 'app_db', 'public', 'users')

    const wrapper = mount({
      components: { TableBrowseView, ValueInspector, ChangePlanModal, ConfirmDialog },
      setup: () => {
        useShortcuts()
        return { tab }
      },
      template: '<div><TableBrowseView :tab="tab" /><ValueInspector /><ChangePlanModal /><ConfirmDialog /></div>',
    })

    // 1. Double-click JSON cell -> popover opens with exact untouched raw text
    await wrapper.find('[data-row-key="row-1"][data-cell-col="3"]').trigger('dblclick')
    await nextTick()
    const popTextarea = document.body.querySelector('[data-testid="popover-textarea"]') as HTMLTextAreaElement
    expect(popTextarea).not.toBeNull()
    expect(popTextarea.value).toBe(rawJson)

    // 2. Switch NULL mode in popover, then expand to ValueInspector modal -> mode preserved in shared buffer!
    ;(document.body.querySelector('[data-testid="popover-set-null-btn"]') as HTMLButtonElement).click()
    await nextTick()
    ;(document.body.querySelector('[data-testid="popover-expand-modal-btn"]') as HTMLButtonElement).click()
    await nextTick()

    expect(gridEdit.activeEditor?.surface).toBe('modal')
    expect(gridEdit.activeEditor?.draftValue.mode).toBe(CellInputMode.CellInputNull)

    // 3. Switch back to literal with original big-int JSON, format losslessly, apply -> verbatim integer/escape/decimal preserved!
    gridEdit.updateActiveEditorValue({ mode: CellInputMode.CellInputLiteral, text: rawJson })
    await nextTick()
    await wrapper.find('[data-testid="inspector-format-json-btn"]').trigger('click')
    await nextTick()
    const formatted = gridEdit.activeEditor?.draftValue.text ?? ''
    expect(formatted).toContain('9007199254740993')
    expect(formatted).toContain('"a\\/b\\u003c"')
    expect(formatted).toContain('10.00')
    expect(formatted.replace(/\s+/g, '')).toBe(rawJson)

    await wrapper.find('[data-testid="value-inspector-save-btn"]').trigger('click')
    await nextTick()
    expect(gridEdit.getDraft(tab.id)?.updates[0]?.meta?.text).toBe(formatted)

    // 4. Open popover on name cell, type unapplied text, press Ctrl+Z inside input (MUST NOT trigger grid undo!),
    //    then press Ctrl+S -> MUST commit active cell first and open ChangePlanModal!
    await wrapper.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('dblclick')
    await nextTick()
    const nameInput = document.body.querySelector('[data-testid="popover-input"]') as HTMLInputElement
    nameInput.value = 'alice-unapplied'
    nameInput.dispatchEvent(new Event('input'))
    await nextTick()

    // Ctrl+Z inside text input must NOT undo the earlier JSON draft edit
    nameInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'z', ctrlKey: true, bubbles: true }))
    await nextTick()
    expect(gridEdit.getDraft(tab.id)?.updates[0]?.meta?.text).toBe(formatted)

    // ConfirmDialog on top: Esc closes ONLY ConfirmDialog, NOT the popover underneath
    void uiStore.requestConfirm({ title: 'top', message: 'msg' })
    await nextTick()
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    await nextTick()
    expect(uiStore.confirmDialog).toBeNull()
    expect(gridEdit.activeEditor).not.toBeNull()

    // Ctrl+S applies 'alice-unapplied' first, then opens ChangePlanModal
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 's', ctrlKey: true }))
    await flushPromises()
    expect(gridEdit.getDraft(tab.id)?.updates[0]?.name?.text).toBe('alice-unapplied')
    expect(uiStore.changePlanTabId).toBe(tab.id)

    wrapper.unmount()
  })

  it('enforces 3-dimension editability gates, empty-table insert, Settings draftInsertPosition, non-insertable BLOB labels, GetTableDetail failure lock, and atomic filter/page cancel', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const uiStore = useUiStore()
    const settings = useSettingsStore()
    const gridEdit = useGridEditStore()

    connStore.connections = [makeConn({ id: 'c-1', envColor: 'green' })]
    connStore.activeMap['c-1'] = makeConnectResult({ connectionId: 'c-1' })

    // 1. Empty 0-row table + RowIdentityNone -> insert allowed, mutate locked, BLOB shows "只读" with backend readOnlyReason
    const emptyNoKeyResp = makeBrowseResp([], {
      editability: {
        canWrite: true,
        rowIdentity: RowIdentityKind.RowIdentityNone,
        keyColumns: [],
        batchTransactional: true,
        storageEngine: 'InnoDB',
        reasons: ['无主键或非空唯一键'],
      },
    })
    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValueOnce(emptyNoKeyResp)
    const detailSpy = vi.spyOn(api, 'getTableDetail').mockResolvedValueOnce(makeTableDetail({ editability: emptyNoKeyResp.editability }))

    const tab = await wsStore.openTableBrowse('c-1', 'app_db', 'public', 'users')
    const wrapper = mount({
      components: { TableBrowseView, SettingsModal, ValueInspector, ConfirmDialog },
      setup: () => ({ tab }),
      template: '<div><TableBrowseView :tab="tab" /><SettingsModal /><ValueInspector /><ConfirmDialog /></div>',
    })

    // Add first row into empty 0-row table
    expect((wrapper.find('[data-testid="browse-add-row-btn"]').element as HTMLButtonElement).disabled).toBe(false)
    await wrapper.find('[data-testid="browse-add-row-btn"]').trigger('click')
    await nextTick()
    expect(wrapper.find('[data-row-key="insert-1"]').exists()).toBe(true)
    // BLOB column (col 4) displays "只读" (NOT "自动生成"), and double-clicking surfaces backend readOnlyReason
    const blobCell = wrapper.find('[data-row-key="insert-1"][data-cell-col="4"]')
    expect(blobCell.text()).toBe('只读')
    await blobCell.trigger('dblclick')
    await nextTick()
    expect(wrapper.find('[data-testid="value-inspector-readonly-reason"]').text()).toContain('BLOB 二进制列暂不支持网格文本写入')
    uiStore.closeInspector()

    // 2. SettingsModal toggles draftInsertPosition ('top' default -> 'bottom') and persists
    expect(settings.draftInsertPosition).toBe('top')
    uiStore.openSettingsModal()
    await nextTick()
    await wrapper.find('[data-testid="draft-insert-pos-bottom"]').trigger('click')
    expect(settings.draftInsertPosition).toBe('bottom')
    expect(localStorage.getItem('sqlm:draftInsertPosition')).toBe('bottom')
    uiStore.closeSettingsModal()

    // 3. Reload with existing rows + top-pinned draft row keeps existing row numbers starting at 1
    settings.setDraftInsertPosition('top')
    browseSpy.mockResolvedValueOnce(makeBrowseResp())
    detailSpy.mockResolvedValueOnce(makeTableDetail())
    await wsStore.refreshBrowseTab(tab.id, { force: true, reloadDetail: true })
    await nextTick()

    await wrapper.find('[data-testid="browse-add-row-btn"]').trigger('click')
    await nextTick()
    const renderedRows = wrapper.findAll('[data-row-kind]')
    expect(renderedRows[0].attributes('data-row-kind')).toBe('insert')
    expect(renderedRows[1].attributes('data-row-key')).toBe('row-1')

    // 4. Filter input vs applied filter: typing filter + canceling draft-discard leaves appliedFilterWhere & page intact
    const filterInput = wrapper.find('[data-testid="browse-filter-input"]')
    await filterInput.setValue('id > 1')
    const filterPromise = wrapper.find('[data-testid="browse-filter-apply-btn"]').trigger('click')
    await nextTick()
    expect(uiStore.confirmDialog).not.toBeNull()
    await wrapper.find('[data-testid="confirm-dialog-cancel-btn"]').trigger('click')
    await filterPromise
    await flushPromises()
    expect(tab.appliedFilterWhere).toBe('')
    expect(tab.page).toBe(1)
    expect(gridEdit.hasChanges(tab.id)).toBe(true)

    // 5. Reload where BrowseTable succeeds but GetTableDetail fails -> read-only browse, NEVER inherits old tableDetail!
    browseSpy.mockResolvedValueOnce(makeBrowseResp())
    detailSpy.mockRejectedValueOnce({ code: ErrorCode.ErrInternal, message: 'detail timeout', retrySafe: true })
    await wsStore.refreshBrowseTab(tab.id, { force: true, reloadDetail: true })
    await flushPromises()
    expect(tab.tableDetail).toBeNull()
    expect(wrapper.find('[data-testid="browse-detail-error-banner"]').exists()).toBe(true)
    expect((wrapper.find('[data-testid="browse-add-row-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // 6. Non-transactional engine (MyISAM) locks ALL writes including inserts
    const myisamResp = makeBrowseResp(undefined, {
      editability: {
        canWrite: true,
        rowIdentity: RowIdentityKind.RowIdentityPrimaryKey,
        keyColumns: ['id'],
        batchTransactional: false,
        storageEngine: 'MyISAM',
        reasons: ['MyISAM 不支持事务整批提交'],
      },
    })
    browseSpy.mockResolvedValueOnce(myisamResp)
    detailSpy.mockResolvedValueOnce(makeTableDetail({ engine: 'MyISAM', editability: myisamResp.editability }))
    await wsStore.refreshBrowseTab(tab.id, { force: true, reloadDetail: true })
    await flushPromises()
    expect((wrapper.find('[data-testid="browse-add-row-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    wrapper.unmount()
  })

  it('locks editing/preview/commit when DROP DATABASE marks droppedNotice and invalidates pre-drop in-flight browse loads until a post-drop reload succeeds', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'c-1', envColor: 'green' })]
    connStore.activeMap['c-1'] = makeConnectResult({ connectionId: 'c-1' })

    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValueOnce(makeBrowseResp())
    const detailSpy = vi.spyOn(api, 'getTableDetail').mockResolvedValueOnce(makeTableDetail())
    const previewSpy = vi.spyOn(api, 'previewGridChanges')

    const tab = await wsStore.openTableBrowse('c-1', 'app_db', '', 'users')
    // Stage a delete draft on old database
    gridEdit.toggleDeleteExistingRow(tab.id, 0)

    // Start an in-flight refresh BEFORE DROP DATABASE notification arrives
    let resolvePreDrop!: (v: BrowseTableResponse) => void
    browseSpy.mockImplementationOnce(() => new Promise<BrowseTableResponse>((r) => (resolvePreDrop = r)))
    detailSpy.mockResolvedValueOnce(makeTableDetail())
    const preDropLoad = wsStore.refreshBrowseTab(tab.id, { force: true, reloadDetail: true })

    // Open a query tab and simulate DROP DATABASE app_db
    vi.spyOn(api, 'openTabSession').mockResolvedValue({
      tabId: 'q-drop',
      connectionId: 'c-1',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: '',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      readOnly: false,
    })
    vi.spyOn(api, 'executeSQL').mockImplementation(async (req) => ({
      tabId: req.tabId,
      execId: 'exec-drop',
      currentDb: '',
      currentDbKnown: true,
      currentSchema: '',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 2,
      totalMs: 4,
      statements: [],
      schemaChanges: { droppedDatabases: ['app_db'] },
    }))
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([])
    vi.spyOn(api, 'listDatabases').mockResolvedValue([])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue(null)
    vi.spyOn(api, 'listHistory').mockResolvedValue([])

    const qTab = await wsStore.openQueryTab('c-1', 'app_db', '')
    await wsStore.executeQuery(qTab!.id, { sqlOverride: 'DROP DATABASE app_db', runMode: 'all', cursorOffset: 0 })
    await flushPromises()

    expect(tab.droppedNotice).toContain('app_db')
    expect(wsStore.isBrowseTabStale(tab)).toBe(true)

    // Pre-drop browse response resolves LATE -> MUST be discarded and MUST NOT clear droppedNotice!
    resolvePreDrop(makeBrowseResp())
    expect(await preDropLoad).toBe(false)
    expect(tab.droppedNotice).toContain('app_db')
    expect(wsStore.isBrowseTabStale(tab)).toBe(true)

    // Mount TableBrowseView + ChangePlanModal + ConfirmDialog -> editing & preview MUST be blocked
    const wrapper = mount({
      components: { TableBrowseView, ChangePlanModal, ConfirmDialog },
      setup: () => ({ tab }),
      template: '<div><TableBrowseView :tab="tab" /><ChangePlanModal /><ConfirmDialog /></div>',
    })
    expect((wrapper.find('[data-testid="browse-add-row-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    expect((wrapper.find('[data-testid="browse-preview-commit-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // Even if ChangePlanModal is opened programmatically, it MUST NOT call PreviewGridChanges on the dropped tab
    uiStore.openChangePlanModal(tab.id)
    await flushPromises()
    expect(previewSpy).not.toHaveBeenCalled()
    expect(wrapper.find('[data-testid="change-plan-stale-banner"]').exists()).toBe(true)
    uiStore.closeChangePlanModal()

    // Reloading with drafts MUST ask for draft-discard confirmation; only after user confirms and reload succeeds
    // are old drafts discarded and write capability restored.
    browseSpy.mockResolvedValueOnce(makeBrowseResp())
    detailSpy.mockResolvedValueOnce(makeTableDetail())
    await wrapper.find('[data-testid="browse-dropped-reload-btn"]').trigger('click')
    await nextTick()
    expect(wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').exists()).toBe(true)
    await wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').trigger('click')
    await flushPromises()
    expect(tab.droppedNotice).toBe('')
    expect(wsStore.isBrowseTabStale(tab)).toBe(false)
    expect(gridEdit.hasChanges(tab.id)).toBe(false)
    expect((wrapper.find('[data-testid="browse-add-row-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    wrapper.unmount()
  })

  it('mouse mousedown+click on Preview & Commit preserves and commits the active CellPopoverEditor value instead of dropping it', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'c-1', envColor: 'green' })]
    connStore.activeMap['c-1'] = makeConnectResult({ connectionId: 'c-1' })

    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())
    const previewSpy = vi.spyOn(api, 'previewGridChanges').mockResolvedValue(
      makePreviewResp({
        deleteCount: 0,
        updateCount: 0,
        insertCount: 1,
        steps: [
          {
            index: 0,
            op: 'insert',
            rowKey: 'insert-1',
            sql: 'INSERT INTO users (name) VALUES (?)',
            previewSql: "INSERT INTO users (name) VALUES ('carol')",
            params: ['carol'],
          },
        ],
      }),
    )

    const tab = await wsStore.openTableBrowse('c-1', 'app_db', '', 'users')
    const wrapper = mount(
      {
        components: { TableBrowseView, ChangePlanModal },
        setup: () => ({ tab }),
        template: '<div><TableBrowseView :tab="tab" /><ChangePlanModal /></div>',
      },
      { attachTo: document.body },
    )

    // Add insert row -> automatically opens teleported CellPopoverEditor on first writable column (name)
    await wrapper.find('[data-testid="browse-add-row-btn"]').trigger('click')
    await nextTick()
    await nextTick()
    const popInput = document.body.querySelector<HTMLInputElement>('[data-testid="popover-input"]')
    expect(popInput).not.toBeNull()
    popInput!.value = 'carol'
    popInput!.dispatchEvent(new Event('input', { bubbles: true }))
    await nextTick()
    expect(gridEdit.activeEditor?.draftValue.text).toBe('carol')

    // Simulate real mouse interaction: mousedown in capture phase on Preview button, THEN click!
    const previewBtn = wrapper.find('[data-testid="browse-preview-commit-btn"]')
    previewBtn.element.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true }))
    await nextTick()
    // Active editor MUST survive mousedown on Preview button
    expect(gridEdit.activeEditor?.draftValue.text).toBe('carol')

    await previewBtn.trigger('click')
    await flushPromises()

    expect(uiStore.changePlanTabId).toBe(tab.id)
    expect(previewSpy).toHaveBeenCalledTimes(1)
    expect(previewSpy.mock.calls[0][0].inserts).toEqual([
      {
        rowKey: 'insert-1',
        values: { name: { mode: CellInputMode.CellInputLiteral, text: 'carol' } },
      },
    ])

    wrapper.unmount()
  })

  it('blocks preview/submit while saveConnection is in-flight, invalidates BEFORE listConnections resolves, and discards mid-flight browse responses on connEpoch mismatch', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'c-1', envColor: 'green' })]
    connStore.activeMap['c-1'] = makeConnectResult({ connectionId: 'c-1' })

    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValueOnce(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())
    const previewSpy = vi.spyOn(api, 'previewGridChanges').mockResolvedValue(makePreviewResp())
    const applySpy = vi.spyOn(api, 'applyGridChanges')

    const tab = await wsStore.openTableBrowse('c-1', 'app_db', '', 'users')
    gridEdit.setExistingCell(tab.id, 0, 'name', tab.response!.rows![0]![1], {
      mode: CellInputMode.CellInputLiteral,
      text: 'alice-edited',
    })

    // 1. Start saveConnection (in-flight) -> blocks preview button AND ChangePlanModal submit
    let resolveSave!: (v: ReturnType<typeof makeConn>) => void
    let rejectSave!: (err: unknown) => void
    const saveSpy = vi
      .spyOn(api, 'saveConnection')
      .mockImplementationOnce(
        () =>
          new Promise((res, rej) => {
            resolveSave = res
            rejectSave = rej
          }),
      )

    const wrapper = mount({
      components: { TableBrowseView, ChangePlanModal },
      setup: () => ({ tab }),
      template: '<div><TableBrowseView :tab="tab" /><ChangePlanModal /></div>',
    })

    // Open ChangePlanModal first while idle so a plan is loaded
    uiStore.openChangePlanModal(tab.id)
    await flushPromises()
    expect(previewSpy).toHaveBeenCalledTimes(1)
    expect((wrapper.find('[data-testid="change-plan-submit-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    // Begin saving existing connection -> submit MUST immediately disable
    const failedSavePromise = connStore.saveConnection({
      id: 'c-1',
      name: 'db-b',
      driver: EngineType.EngineMySQL,
      envColor: 'green',
      readOnly: false,
      params: { host: '10.0.0.2', port: 3306, username: 'root', defaultDatabase: 'db_b', tls: { mode: 'disable' } },
      password: '',
      updatePassword: false,
    })
    await nextTick()
    expect(connStore.isSavingConnection('c-1')).toBe(true)
    expect((wrapper.find('[data-testid="change-plan-submit-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    expect((wrapper.find('[data-testid="browse-preview-commit-btn"]').element as HTMLButtonElement).disabled).toBe(true)

    // If save fails -> lock releases and original drafts & plan remain intact!
    rejectSave({ code: ErrorCode.ErrInternal, message: 'save failed', retrySafe: false })
    await expect(failedSavePromise).rejects.toBeTruthy()
    await nextTick()
    expect(connStore.isSavingConnection('c-1')).toBe(false)
    expect(wsStore.isBrowseTabStale(tab)).toBe(false)
    expect(gridEdit.hasChanges(tab.id)).toBe(true)
    expect((wrapper.find('[data-testid="change-plan-submit-btn"]').element as HTMLButtonElement).disabled).toBe(false)

    // 2. Successful saveConnection MUST bump connEpoch & invalidate browse tab BEFORE listConnections() resolves!
    let resolveList!: (v: ReturnType<typeof makeConn>[]) => void
    vi.spyOn(api, 'listConnections').mockImplementationOnce(() => new Promise((r) => (resolveList = r)))
    saveSpy.mockImplementationOnce(() => new Promise((res) => (resolveSave = res)))

    const okSavePromise = connStore.saveConnection({
      id: 'c-1',
      name: 'db-b',
      driver: EngineType.EngineMySQL,
      envColor: 'green',
      readOnly: false,
      params: { host: '10.0.0.2', port: 3306, username: 'root', defaultDatabase: 'db_b', tls: { mode: 'disable' } },
      password: '',
      updatePassword: false,
    })
    const epochBeforeSave = connStore.getConnectionEpoch('c-1')
    resolveSave(makeConn({ id: 'c-1', name: 'db-b' }))
    await flushPromises()

    // Even BEFORE listConnections resolves, epoch is ALREADY bumped and tab/modal ALREADY invalidated!
    expect(connStore.getConnectionEpoch('c-1')).toBeGreaterThan(epochBeforeSave)
    expect(wsStore.isBrowseTabStale(tab)).toBe(true)
    expect(gridEdit.hasChanges(tab.id)).toBe(false)
    expect(uiStore.changePlanTabId).toBeNull()
    expect(applySpy).not.toHaveBeenCalled()

    resolveList([makeConn({ id: 'c-1', name: 'db-b' })])
    await okSavePromise

    // 3. Mid-flight connEpoch change during unknown-verify refresh MUST discard response & NOT set refreshedOnSameTarget!
    const currentEpoch = connStore.getConnectionEpoch('c-1')
    browseSpy.mockResolvedValueOnce(makeBrowseResp())
    await wsStore.refreshBrowseTab(tab.id, { force: true, reloadDetail: true })
    const originalRowsRef = tab.response
    gridEdit.setCommitUnknown(tab.id, {
      error: { code: ErrorCode.ErrCommitOutcomeUnknown, message: 'unknown', retrySafe: false },
      planId: 'plan-u-race',
      connEpoch: currentEpoch,
      connectionId: 'c-1',
      connectionName: 'db-b',
      targetSummary: 'mysql://10.0.0.2:3306 · app_db.users',
      database: 'app_db',
      schema: '',
      table: 'users',
      deleteCount: 0,
      updateCount: 1,
      insertCount: 0,
      stepsPreview: ['UPDATE users SET val = 20 WHERE id = 1'],
      refreshedOnSameTarget: false,
    })

    let resolveMidFlight!: (v: BrowseTableResponse) => void
    browseSpy.mockImplementationOnce(() => new Promise<BrowseTableResponse>((r) => (resolveMidFlight = r)))
    const verifyLoad = wsStore.refreshBrowseForUnknownVerify(tab.id)

    // Disconnect bumps connEpoch while browseTable is in-flight
    vi.spyOn(api, 'disconnect').mockResolvedValue()
    await connStore.disconnect('c-1')

    // Now the stale-epoch browseTable response arrives -> MUST be discarded completely!
    resolveMidFlight(
      makeBrowseResp([
        [
          { kind: ValueKind.KindBigInt, text: '999' },
          { kind: ValueKind.KindString, text: 'wrong-db-row' },
          { kind: ValueKind.KindInt, text: '999' },
          { kind: ValueKind.KindNull },
          { kind: ValueKind.KindNull },
          { kind: ValueKind.KindString, text: 'wrong' },
        ],
      ]),
    )
    expect(await verifyLoad).toBe(false)
    expect(tab.response).toBe(originalRowsRef)
    expect(gridEdit.getDraft(tab.id)?.commitUnknown?.refreshedOnSameTarget).toBe(false)

    wrapper.unmount()
  })

  it('does NOT freeze drafts as unknown when TrustSSHHostKey returns ERR_INVALID_ARGUMENT; allows retrying the SAME planId', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'c-1', envColor: 'green' })]
    connStore.activeMap['c-1'] = makeConnectResult({ connectionId: 'c-1' })

    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())
    vi.spyOn(api, 'previewGridChanges').mockResolvedValue(makePreviewResp({ planId: 'plan-ssh-trust-fail' }))

    const hostKeyErr = {
      code: ErrorCode.ErrTunnelFailed,
      message: '首次连接 SSH 跳板机，需要确认主机指纹',
      retrySafe: true,
      hostKeyChallenge: {
        hostPort: 'bastion.example.com:22',
        algorithm: 'ssh-ed25519',
        fingerprint: 'SHA256:abcdef123456',
        mismatch: false,
      },
    }
    const applySpy = vi
      .spyOn(api, 'applyGridChanges')
      .mockRejectedValueOnce(hostKeyErr)
      .mockResolvedValueOnce({
        planId: 'plan-ssh-trust-fail',
        outcome: GridApplyOutcome.GridApplyCommitted,
        appliedCount: 1,
        deleteCount: 0,
        updateCount: 1,
        insertCount: 0,
      })

    // First attempt to save SSH host key fails with backend ERR_INVALID_ARGUMENT (just like TrustSSHHostKey line 317)
    const trustSpy = vi.spyOn(api, 'trustSSHHostKey').mockRejectedValueOnce({
      code: ErrorCode.ErrInvalidArgument,
      message: '保存 SSH 主机指纹失败',
      detail: 'disk full',
      retrySafe: false,
    })

    const tab = await wsStore.openTableBrowse('c-1', 'app_db', '', 'users')
    gridEdit.setExistingCell(tab.id, 0, 'val', tab.response!.rows![0]![2], {
      mode: CellInputMode.CellInputLiteral,
      text: '20',
    })

    const wrapper = mount({
      components: { ChangePlanModal, ConfirmDialog },
      template: '<div><ChangePlanModal /><ConfirmDialog /></div>',
    })

    uiStore.openChangePlanModal(tab.id)
    await flushPromises()

    const submitPromise = wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
    await flushPromises()
    // Confirm the SSH TOFU host-key dialog
    expect(uiStore.confirmDialog).not.toBeNull()
    await wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').trigger('click')
    await submitPromise
    await flushPromises()

    // MUST NOT be frozen as commit-unknown; shows original error & allows retrying SAME planId!
    expect(trustSpy).toHaveBeenCalledTimes(1)
    expect(gridEdit.isCommitUnknown(tab.id)).toBe(false)
    expect(gridEdit.isSubmitting(tab.id)).toBe(false)
    expect(wrapper.find('[data-testid="change-plan-commit-unknown-banner"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="change-plan-apply-error"]').text()).toContain('保存 SSH 主机指纹失败')
    expect(wrapper.find('[data-testid="change-plan-submit-btn"]').text()).toContain('使用原计划重试提交')

    // Retrying submits the EXACT SAME planId and succeeds cleanly
    await wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
    await flushPromises()
    expect(applySpy).toHaveBeenCalledTimes(2)
    expect(applySpy.mock.calls[0][0].planId).toBe('plan-ssh-trust-fail')
    expect(applySpy.mock.calls[1][0].planId).toBe('plan-ssh-trust-fail')
    expect(uiStore.changePlanTabId).toBeNull()

    wrapper.unmount()
  })

  it('distinguishes untouched open vs explicit edit on SQLite STRICT ANY cells so integer 42 -> literal "42" is sent to backend instead of folded away', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()

    connStore.connections = [makeSqliteConn('c-sq')]
    connStore.activeMap['c-sq'] = makeSqliteConnectResult('c-sq')

    const strictCols: ColumnMeta[] = [
      { name: 'id', databaseType: 'INTEGER', kind: ValueKind.KindInt, nullable: false, isPrimaryKey: true },
      { name: 'payload', databaseType: 'ANY', kind: ValueKind.KindInt, nullable: true },
    ]
    const strictRows: CellValue[][] = [
      [
        { kind: ValueKind.KindInt, text: '1', storageClass: 'integer' },
        { kind: ValueKind.KindInt, text: '42', storageClass: 'integer' },
      ],
    ]
    const strictDetail = makeTableDetail({
      columns: [
        { ...BASE_COLUMN_DETAILS[0], name: 'id', dataType: 'integer', columnType: 'INTEGER', ordinalPos: 1 },
        { ...BASE_COLUMN_DETAILS[2], name: 'payload', dataType: 'any', columnType: 'ANY', ordinalPos: 2 },
      ],
    })
    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp(strictRows, { columns: strictCols }))
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(strictDetail)

    const tab = await wsStore.openTableBrowse('c-sq', 'main', '', 'items')
    const wrapper = mount(
      {
        components: { TableBrowseView },
        setup: () => ({ tab }),
        template: '<TableBrowseView :tab="tab" />',
      },
      { attachTo: document.body },
    )

    // 1. Open teleported cell popover and click Apply WITHOUT touching -> ZERO phantom draft!
    await wrapper.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('dblclick')
    await nextTick()
    await nextTick()
    expect(document.body.querySelector('[data-testid="cell-popover-editor"]')).not.toBeNull()
    document.body.querySelector<HTMLButtonElement>('[data-testid="popover-apply-btn"]')!.click()
    await nextTick()
    expect(gridEdit.hasChanges(tab.id)).toBe(false)

    // 2. Open cell, explicitly choose 文本 / type '42', click Apply -> MUST produce draft for backend storageClass check!
    await wrapper.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('dblclick')
    await nextTick()
    await nextTick()
    document.body.querySelector<HTMLButtonElement>('[data-testid="popover-mode-literal-btn"]')!.click()
    await nextTick()
    document.body.querySelector<HTMLButtonElement>('[data-testid="popover-apply-btn"]')!.click()
    await nextTick()

    expect(gridEdit.hasChanges(tab.id)).toBe(true)
    const req = gridEdit.buildPreviewRequest({
      tabId: tab.id,
      connectionId: 'c-sq',
      database: 'main',
      schema: '',
      table: 'items',
      rowNumberOffset: 0,
      columns: strictCols,
      rows: strictRows,
      editability: tab.response!.editability,
      tableDetail: strictDetail,
    })
    expect(req.updates).toHaveLength(1)
    expect(req.updates![0].originalValues?.payload).toMatchObject({
      kind: ValueKind.KindInt,
      text: '42',
      storageClass: 'integer',
    })
    expect(req.updates![0].newValues?.payload).toEqual({ mode: CellInputMode.CellInputLiteral, text: '42' })

    // 3. Non-SQLite cell (no storageClass) edited back to exact same text still folds cleanly to 0 drafts
    gridEdit.setExistingCell('tab-mysql', 0, 'name', { kind: ValueKind.KindString, text: 'alice' }, {
      mode: CellInputMode.CellInputLiteral,
      text: 'bob',
    })
    expect(gridEdit.hasChanges('tab-mysql')).toBe(true)
    gridEdit.setExistingCell('tab-mysql', 0, 'name', { kind: ValueKind.KindString, text: 'alice' }, {
      mode: CellInputMode.CellInputLiteral,
      text: 'alice',
    })
    expect(gridEdit.hasChanges('tab-mysql')).toBe(false)

    wrapper.unmount()
  })

  it('omits DEFAULT placeholders and generated/non-insertable columns when exporting draft rows as INSERT SQL instead of writing NULL', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()

    connStore.connections = [makeConn({ id: 'c-1', driver: EngineType.EnginePostgres, envColor: 'green' })]
    connStore.activeMap['c-1'] = makeConnectResult({ connectionId: 'c-1', detectedType: EngineType.EnginePostgres })

    const cols: ColumnMeta[] = [
      { name: 'id', databaseType: 'BIGINT', kind: ValueKind.KindBigInt, nullable: false, isPrimaryKey: true },
      { name: 'name', databaseType: 'TEXT', kind: ValueKind.KindString, nullable: false },
      { name: 'status', databaseType: 'TEXT', kind: ValueKind.KindString, nullable: false },
      { name: 'note', databaseType: 'TEXT', kind: ValueKind.KindString, nullable: true },
      { name: 'gen_col', databaseType: 'TEXT', kind: ValueKind.KindString, nullable: true },
    ]
    const details: ColumnDetail[] = [
      { ...BASE_COLUMN_DETAILS[0], name: 'id', insertable: false, identityKind: 'always', ordinalPos: 1 },
      { ...BASE_COLUMN_DETAILS[1], name: 'name', nullable: false, hasDefault: false, ordinalPos: 2 },
      { ...BASE_COLUMN_DETAILS[1], name: 'status', nullable: false, hasDefault: true, ordinalPos: 3 },
      { ...BASE_COLUMN_DETAILS[2], name: 'note', dataType: 'text', columnType: 'TEXT', nullable: true, ordinalPos: 4 },
      { ...BASE_COLUMN_DETAILS[5], name: 'gen_col', insertable: false, generatedKind: 'stored', ordinalPos: 5 },
    ]

    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp([], { columns: cols }))
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail({ columns: details }))

    const clipboardWrites: string[] = []
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: {
        writeText: vi.fn(async (txt: string) => {
          clipboardWrites.push(txt)
        }),
      },
    })

    const tab = await wsStore.openTableBrowse('c-1', 'app_db', 'public', 'users')
    const insKey = gridEdit.addInsertRow(tab.id)!
    gridEdit.setInsertCell(tab.id, insKey, 'name', { mode: CellInputMode.CellInputLiteral, text: 'carol' })
    // Leave `status` untouched (DEFAULT), explicitly set `note` to NULL!
    gridEdit.setInsertCell(tab.id, insKey, 'note', { mode: CellInputMode.CellInputNull })

    const wrapper = mount({
      components: { TableBrowseView },
      setup: () => ({ tab }),
      template: '<TableBrowseView :tab="tab" />',
    })
    await nextTick()

    // Trigger "复制为 INSERT SQL" from the grid export dropdown
    await wrapper.find('[data-testid="grid-copy-menu-btn"]').trigger('click')
    await nextTick()
    const insertMenuBtn = wrapper.findAll('button').find((b) => b.text().includes('INSERT SQL'))
    expect(insertMenuBtn).toBeDefined()
    await insertMenuBtn!.trigger('click')
    await flushPromises()

    expect(clipboardWrites).toHaveLength(1)
    // id (IDENTITY ALWAYS), status (DEFAULT), and gen_col (generated) MUST be omitted; explicit NULL note stays NULL!
    expect(clipboardWrites[0]).toBe('INSERT INTO "public"."users" ("name", "note") VALUES (\'carol\', NULL);')

    // All-omitted row produces dialect-appropriate DEFAULT VALUES / () VALUES ()
    expect(
      rowsToInsertSQL({ table: 'users' }, cols, [[null, null, null, null, null] as unknown as CellValue[]], EngineType.EnginePostgres, {
        omitMask: [[true, true, true, true, true]],
      }),
    ).toBe('INSERT INTO "users" DEFAULT VALUES;')
    expect(
      rowsToInsertSQL({ table: 'users' }, cols, [[null, null, null, null, null] as unknown as CellValue[]], EngineType.EngineMySQL, {
        omitMask: [[true, true, true, true, true]],
      }),
    ).toBe('INSERT INTO `users` () VALUES ();')

    wrapper.unmount()
  })

  it('invalidates commitUnknown target on DROP DATABASE, blocks SSH retry after target drop, yet still accepts real receipt of an already-sent Apply', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'c-1', envColor: 'green' })]
    connStore.activeMap['c-1'] = makeConnectResult({ connectionId: 'c-1' })

    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())
    vi.spyOn(api, 'openTabSession').mockResolvedValue({
      tabId: 'q-drop-2',
      connectionId: 'c-1',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: '',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      readOnly: false,
    })
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([])
    vi.spyOn(api, 'listDatabases').mockResolvedValue([])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue(null)
    vi.spyOn(api, 'listHistory').mockResolvedValue([])
    vi.spyOn(api, 'executeSQL').mockImplementation(async (req) => ({
      tabId: req.tabId,
      execId: 'exec-drop-2',
      currentDb: '',
      currentDbKnown: true,
      currentSchema: '',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 2,
      totalMs: 3,
      statements: [],
      schemaChanges: { droppedDatabases: ['app_db'] },
    }))

    const tab = await wsStore.openTableBrowse('c-1', 'app_db', '', 'users')
    const qTab = await wsStore.openQueryTab('c-1', 'app_db', '')

    // Part A: Existing commitUnknown batch -> DROP DATABASE invalidates original target across BOTH verify UIs
    gridEdit.setCommitUnknown(tab.id, {
      error: { code: ErrorCode.ErrCommitOutcomeUnknown, message: 'commit ack lost', retrySafe: false },
      planId: 'plan-drop-u',
      connEpoch: connStore.getConnectionEpoch('c-1'),
      connectionId: 'c-1',
      connectionName: 'prod-pg',
      targetSummary: 'postgres://127.0.0.1:5432 · app_db.users',
      database: 'app_db',
      schema: '',
      table: 'users',
      deleteCount: 0,
      updateCount: 1,
      insertCount: 0,
      stepsPreview: ['UPDATE users SET val = 20 WHERE id = 1'],
      refreshedOnSameTarget: false,
    })

    await wsStore.executeQuery(qTab!.id, { sqlOverride: 'DROP DATABASE app_db', runMode: 'all', cursorOffset: 0 })
    await flushPromises()

    expect(tab.droppedNotice).toContain('app_db')
    expect(gridEdit.getDraft(tab.id)?.commitUnknown?.targetInvalidatedReason).toContain('app_db')

    const wrapper = mount({
      components: { TableBrowseView, ChangePlanModal, ConfirmDialog },
      setup: () => ({ tab }),
      template: '<div><TableBrowseView :tab="tab" /><ChangePlanModal /><ConfirmDialog /></div>',
    })

    // Both TableBrowseView banner and ChangePlanModal MUST switch to manual verify (hide Refresh button!)
    expect(wrapper.find('[data-testid="browse-refresh-unknown-btn"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="browse-ack-unknown-btn"]').text()).toContain('我已在原目标核对')
    uiStore.openChangePlanModal(tab.id)
    await flushPromises()
    expect(wrapper.find('[data-testid="change-plan-refresh-verify-btn"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="change-plan-ack-unknown-btn"]').text()).toContain('我已在原目标核对')
    uiStore.closeChangePlanModal()

    // Clicking "关闭标签" on the dropped-DB banner MUST trigger confirmDirty confirmation and NOT silently drop the frozen unknown summary!
    const bannerClosePromise = wrapper.find('[data-testid="browse-dropped-close-btn"]').trigger('click')
    await nextTick()
    expect(uiStore.confirmDialog).not.toBeNull()
    expect(uiStore.confirmDialog?.title).toContain('关闭待核对的表格标签')
    await wrapper.find('[data-testid="confirm-dialog-cancel-btn"]').trigger('click')
    await bannerClosePromise
    await flushPromises()
    expect(wsStore.findBrowseTab(tab.id)).toBeDefined()
    expect(gridEdit.isCommitUnknown(tab.id)).toBe(true)

    // Even direct call to refreshBrowseForUnknownVerify MUST fail without calling browseTable or clearing droppedNotice!
    browseSpy.mockClear()
    expect(await wsStore.refreshBrowseForUnknownVerify(tab.id)).toBe(false)
    expect(browseSpy).not.toHaveBeenCalled()
    expect(tab.droppedNotice).toContain('app_db')
    expect(gridEdit.getDraft(tab.id)?.commitUnknown?.refreshedOnSameTarget).toBe(false)

    // Acknowledge unknown and reload fresh recreated table
    gridEdit.resolveCommitUnknown(tab.id)
    await wsStore.refreshBrowseTab(tab.id, { force: true, reloadDetail: true })
    expect(tab.droppedNotice).toBe('')

    // Part B: SSH challenge returned (pre-tx) -> DROP DATABASE happens BEFORE user confirms -> MUST abort retry!
    vi.spyOn(api, 'previewGridChanges').mockResolvedValue(makePreviewResp({ planId: 'plan-ssh-drop' }))
    const applySpy = vi.spyOn(api, 'applyGridChanges').mockRejectedValueOnce({
      code: ErrorCode.ErrTunnelFailed,
      message: '首次连接 SSH 跳板机',
      retrySafe: true,
      hostKeyChallenge: {
        hostPort: 'bastion:22',
        algorithm: 'ssh-ed25519',
        fingerprint: 'SHA256:xyz',
        mismatch: false,
      },
    })
    const trustSpy = vi.spyOn(api, 'trustSSHHostKey').mockResolvedValue()

    gridEdit.setExistingCell(tab.id, 0, 'val', tab.response!.rows![0]![2], {
      mode: CellInputMode.CellInputLiteral,
      text: '25',
    })
    uiStore.openChangePlanModal(tab.id)
    await flushPromises()

    const sshSubmitPromise = wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
    await flushPromises()
    expect(uiStore.confirmDialog).not.toBeNull()

    // DROP DATABASE arrives while waiting on SSH host-key confirmation!
    await wsStore.executeQuery(qTab!.id, { sqlOverride: 'DROP DATABASE app_db', runMode: 'all', cursorOffset: 0 })
    await flushPromises()

    // User clicks confirm on SSH dialog -> MUST abort before trusting/retrying Apply!
    await wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').trigger('click')
    await sshSubmitPromise
    await flushPromises()

    expect(applySpy).toHaveBeenCalledTimes(1)
    expect(trustSpy).not.toHaveBeenCalled()
    expect(gridEdit.isSubmitting(tab.id)).toBe(false)
    expect(gridEdit.isCommitUnknown(tab.id)).toBe(false)
    expect(wrapper.find('[data-testid="change-plan-stale-banner"]').exists()).toBe(true)
    uiStore.closeChangePlanModal()

    // Part C: Already-sent Apply is in-flight when DROP DATABASE arrives -> real committed receipt MUST still be accepted,
    // drafts cleared, AND post-commit auto-refresh MUST be skipped so droppedNotice & manual reload button stay intact!
    await wsStore.refreshBrowseTab(tab.id, { force: true, reloadDetail: true })
    gridEdit.setExistingCell(tab.id, 0, 'val', tab.response!.rows![0]![2], {
      mode: CellInputMode.CellInputLiteral,
      text: '30',
    })
    let resolveInFlightApply!: (v: {
      planId: string
      outcome: GridApplyOutcome
      appliedCount: number
      deleteCount: number
      updateCount: number
      insertCount: number
    }) => void
    applySpy.mockImplementationOnce(() => new Promise((r) => (resolveInFlightApply = r)))

    uiStore.openChangePlanModal(tab.id)
    await flushPromises()
    const inFlightSubmit = wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
    await flushPromises()
    expect(gridEdit.isSubmitting(tab.id)).toBe(true)

    // DROP DATABASE arrives AFTER Apply was already dispatched!
    await wsStore.executeQuery(qTab!.id, { sqlOverride: 'DROP DATABASE app_db', runMode: 'all', cursorOffset: 0 })
    await flushPromises()

    // Backend returns real committed receipt -> MUST honor commit (clear drafts, close modal),
    // yet skip auto-refresh so a recreated table is NOT silently shown as this commit's result!
    browseSpy.mockClear()
    resolveInFlightApply({
      planId: 'plan-ssh-drop',
      outcome: GridApplyOutcome.GridApplyCommitted,
      appliedCount: 1,
      deleteCount: 0,
      updateCount: 1,
      insertCount: 0,
    })
    await inFlightSubmit
    await flushPromises()

    expect(gridEdit.isCommitUnknown(tab.id)).toBe(false)
    expect(gridEdit.hasChanges(tab.id)).toBe(false)
    expect(uiStore.changePlanTabId).toBeNull()
    expect(browseSpy).not.toHaveBeenCalled()
    expect(tab.droppedNotice).toContain('app_db')
    expect(wrapper.find('[data-testid="browse-dropped-reload-btn"]').exists()).toBe(true)

    wrapper.unmount()
  })

  it('upserts returned saved ConnectionDTO immediately even when subsequent listConnections fails', async () => {
    const connStore = useConnectionsStore()
    const connOld = makeSqliteConn('c-sq-upsert', {
      name: 'old-name',
      params: {
        host: '',
        port: 0,
        username: '',
        defaultDatabase: '',
        filePath: '/tmp/a.db',
        tls: { mode: 'disable' },
      },
    })
    const connNew = {
      ...connOld,
      name: 'new-name',
      params: { ...connOld.params, filePath: '/tmp/b.db' },
    }
    connStore.connections = [connOld]
    vi.spyOn(api, 'saveConnection').mockResolvedValueOnce(connNew)
    vi.spyOn(api, 'listConnections').mockRejectedValueOnce({
      code: ErrorCode.ErrInternal,
      message: 'list failed',
      retrySafe: false,
    })

    await connStore.saveConnection({
      id: 'c-sq-upsert',
      name: 'new-name',
      driver: EngineType.EngineSQLite,
      envColor: 'green',
      readOnly: false,
      params: connNew.params,
      password: '',
      updatePassword: false,
    })

    // Local store MUST already show b.db even though loadConnections() failed!
    expect(connStore.getConnection('c-sq-upsert')?.params.filePath).toBe('/tmp/b.db')
    expect(connStore.getConnection('c-sq-upsert')?.name).toBe('new-name')
  })

  it('quotes user-typed draft literals on numeric columns (e.g. "1+2" on SQLite INTEGER) and omits PostgreSQL IDENTITY ALWAYS on existing rows in INSERT SQL export', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()

    const clipboardWrites: string[] = []
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: {
        writeText: vi.fn(async (txt: string) => {
          clipboardWrites.push(txt)
        }),
      },
    })

    // Part A: SQLite INTEGER column with draft literal "1+2" MUST be quoted as '1+2' (NOT bare 1+2!)
    connStore.connections = [makeSqliteConn('c-sq-ins')]
    connStore.activeMap['c-sq-ins'] = makeSqliteConnectResult('c-sq-ins')

    const sqCols: ColumnMeta[] = [
      { name: 'id', databaseType: 'INTEGER', kind: ValueKind.KindInt, nullable: false, isPrimaryKey: true },
      { name: 'score', databaseType: 'INTEGER', kind: ValueKind.KindInt, nullable: true },
    ]
    const sqDetails: ColumnDetail[] = [
      { ...BASE_COLUMN_DETAILS[0], name: 'id', dataType: 'integer', columnType: 'INTEGER', ordinalPos: 1 },
      { ...BASE_COLUMN_DETAILS[2], name: 'score', dataType: 'integer', columnType: 'INTEGER', ordinalPos: 2 },
    ]
    const sqRows: CellValue[][] = [
      [
        { kind: ValueKind.KindInt, text: '1', storageClass: 'integer' },
        { kind: ValueKind.KindInt, text: '42', storageClass: 'integer' },
      ],
    ]
    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValueOnce(makeBrowseResp(sqRows, { columns: sqCols }))
    const detailSpy = vi.spyOn(api, 'getTableDetail').mockResolvedValueOnce(makeTableDetail({ columns: sqDetails }))

    const sqTab = await wsStore.openTableBrowse('c-sq-ins', 'main', '', 'scores')
    const insKey = gridEdit.addInsertRow(sqTab.id)!
    gridEdit.setInsertCell(sqTab.id, insKey, 'score', { mode: CellInputMode.CellInputLiteral, text: '1+2' })

    const sqWrapper = mount({
      components: { TableBrowseView },
      setup: () => ({ tab: sqTab }),
      template: '<TableBrowseView :tab="tab" />',
    })
    await nextTick()

    await sqWrapper.find('[data-testid="grid-copy-menu-btn"]').trigger('click')
    await nextTick()
    await sqWrapper.findAll('button').find((b) => b.text().includes('INSERT SQL'))!.trigger('click')
    await flushPromises()

    expect(clipboardWrites[0]).toBe(
      `INSERT INTO "scores" ("score") VALUES ('1+2');\nINSERT INTO "scores" ("id", "score") VALUES (1, 42);`,
    )
    sqWrapper.unmount()

    // Part B: Existing PostgreSQL row with IDENTITY ALWAYS + generated column omits BOTH on INSERT SQL export
    connStore.connections = [makeConn({ id: 'c-pg-ins', driver: EngineType.EnginePostgres, envColor: 'green' })]
    connStore.activeMap['c-pg-ins'] = makeConnectResult({
      connectionId: 'c-pg-ins',
      detectedType: EngineType.EnginePostgres,
    })

    const pgCols: ColumnMeta[] = [
      { name: 'id', databaseType: 'BIGINT', kind: ValueKind.KindBigInt, nullable: false, isPrimaryKey: true },
      { name: 'name', databaseType: 'TEXT', kind: ValueKind.KindString, nullable: false },
      { name: 'gen_col', databaseType: 'TEXT', kind: ValueKind.KindString, nullable: true },
    ]
    const pgDetails: ColumnDetail[] = [
      { ...BASE_COLUMN_DETAILS[0], name: 'id', insertable: false, identityKind: 'always', ordinalPos: 1 },
      { ...BASE_COLUMN_DETAILS[1], name: 'name', ordinalPos: 2 },
      { ...BASE_COLUMN_DETAILS[5], name: 'gen_col', insertable: false, generatedKind: 'stored', ordinalPos: 3 },
    ]
    const pgRows: CellValue[][] = [
      [
        { kind: ValueKind.KindBigInt, text: '100' },
        { kind: ValueKind.KindString, text: 'alice' },
        { kind: ValueKind.KindString, text: 'ALICE' },
      ],
    ]
    browseSpy.mockResolvedValueOnce(makeBrowseResp(pgRows, { columns: pgCols }))
    detailSpy.mockResolvedValueOnce(makeTableDetail({ columns: pgDetails }))

    const pgTab = await wsStore.openTableBrowse('c-pg-ins', 'app_db', 'public', 'users')
    const pgWrapper = mount({
      components: { TableBrowseView },
      setup: () => ({ tab: pgTab }),
      template: '<TableBrowseView :tab="tab" />',
    })
    await nextTick()

    await pgWrapper.find('[data-testid="grid-copy-menu-btn"]').trigger('click')
    await nextTick()
    await pgWrapper.findAll('button').find((b) => b.text().includes('INSERT SQL'))!.trigger('click')
    await flushPromises()

    expect(clipboardWrites[1]).toBe(`INSERT INTO "public"."users" ("name") VALUES ('alice');`)
    pgWrapper.unmount()
  })

  it('ignores IME composition Enter/Escape/Tab in CellPopoverEditor and global shortcuts while committing normal Enter and restoring grid focus', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()

    connStore.connections = [makeConn({ id: 'c-ime', envColor: 'green' })]
    connStore.activeMap['c-ime'] = makeConnectResult({ connectionId: 'c-ime' })
    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())

    const tab = await wsStore.openTableBrowse('c-ime', 'app_db', '', 'users')
    const wrapper = mount(
      {
        components: { TableBrowseView },
        setup: () => {
          useShortcuts()
          return { tab }
        },
        template: '<TableBrowseView :tab="tab" />',
      },
      { attachTo: document.body },
    )
    try {
      await wrapper.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('dblclick')
      await nextTick()
      await nextTick()

      const inputEl = document.body.querySelector<HTMLInputElement>('[data-testid="popover-input"]')!
      expect(inputEl).not.toBeNull()
      inputEl.value = '中文候选'
      inputEl.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()

      // Composing Enter, Escape, and keyCode 229 Tab MUST all be ignored (neither commit nor close popover)
      const compEnter = new KeyboardEvent('keydown', { key: 'Enter', isComposing: true, bubbles: true, cancelable: true })
      inputEl.dispatchEvent(compEnter)
      const compEsc = new KeyboardEvent('keydown', { key: 'Escape', isComposing: true, bubbles: true, cancelable: true })
      inputEl.dispatchEvent(compEsc)
      const compTab = new KeyboardEvent('keydown', { key: 'Tab', bubbles: true, cancelable: true })
      Object.defineProperty(compTab, 'keyCode', { value: 229 })
      inputEl.dispatchEvent(compTab)
      await nextTick()

      expect(gridEdit.activeEditor).not.toBeNull()
      expect(gridEdit.hasChanges(tab.id)).toBe(false)

      // Non-composing Enter commits draft, closes popover, and restores focus to DataGrid root
      inputEl.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }))
      await nextTick()
      await nextTick()

      expect(gridEdit.activeEditor).toBeNull()
      expect(gridEdit.getDraft(tab.id)?.updates[0]?.name).toEqual({
        mode: CellInputMode.CellInputLiteral,
        text: '中文候选',
      })
      const gridRoot = wrapper.find('[data-testid="data-grid-root"]').element as HTMLElement
      expect(document.activeElement).toBe(gridRoot)
    } finally {
      wrapper.unmount()
    }
  })

  it('anchors DataGrid selection by rowKey across draftInsertPosition toggles, clears selection when a selected draft row is removed, and restores focus on Tab boundary', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const settings = useSettingsStore()

    connStore.connections = [makeConn({ id: 'c-sel', envColor: 'green' })]
    connStore.activeMap['c-sel'] = makeConnectResult({ connectionId: 'c-sel' })

    const cols: ColumnMeta[] = [
      { name: 'id', databaseType: 'BIGINT', kind: ValueKind.KindBigInt, nullable: false, isPrimaryKey: true },
      { name: 'name', databaseType: 'VARCHAR(64)', kind: ValueKind.KindString, nullable: false },
    ]
    const details: ColumnDetail[] = [
      { ...BASE_COLUMN_DETAILS[0], name: 'id', ordinalPos: 1 },
      { ...BASE_COLUMN_DETAILS[1], name: 'name', ordinalPos: 2 },
    ]
    const rows: CellValue[][] = [
      [
        { kind: ValueKind.KindBigInt, text: '1' },
        { kind: ValueKind.KindString, text: 'alice' },
      ],
      [
        { kind: ValueKind.KindBigInt, text: '2' },
        { kind: ValueKind.KindString, text: 'bob' },
      ],
    ]
    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp(rows, { columns: cols }))
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail({ columns: details }))

    const tab = await wsStore.openTableBrowse('c-sel', 'app_db', '', 'users')
    const wrapper = mount(
      {
        components: { TableBrowseView },
        setup: () => ({ tab }),
        template: '<TableBrowseView :tab="tab" />',
      },
      { attachTo: document.body },
    )
    try {
      await nextTick()

      // Add draft row at top (default) -> auto-focuses insert-1, col 1 (the LAST writable column)
      await wrapper.find('[data-testid="browse-add-row-btn"]').trigger('click')
      await nextTick()
      await nextTick()
      const popInput = document.body.querySelector<HTMLInputElement>('[data-testid="popover-input"]')!
      expect(popInput).not.toBeNull()

      // Pressing Tab on the last editable column commits/closes popover and restores focus to DataGrid root
      popInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'Tab', bubbles: true, cancelable: true }))
      await nextTick()
      await nextTick()
      expect(gridEdit.activeEditor).toBeNull()
      expect(document.activeElement).toBe(wrapper.find('[data-testid="data-grid-root"]').element)
      expect(wrapper.find('[data-testid="browse-delete-row-btn"]').text()).toContain('移除新增行')

      // Toggle draftInsertPosition top -> bottom: selection MUST follow insert-1 (NOT jump to row-1!)
      settings.setDraftInsertPosition('bottom')
      await nextTick()
      expect(wrapper.find('[data-testid="browse-delete-row-btn"]').text()).toContain('移除新增行')

      // Toggle back to top and remove the selected draft row: selection MUST clear cleanly instead of falling onto row-1!
      settings.setDraftInsertPosition('top')
      await nextTick()
      await wrapper.find('[data-testid="browse-delete-row-btn"]').trigger('click')
      await nextTick()
      expect(gridEdit.getDraft(tab.id)?.inserts).toHaveLength(0)
      expect((wrapper.find('[data-testid="browse-delete-row-btn"]').element as HTMLButtonElement).disabled).toBe(true)
    } finally {
      wrapper.unmount()
    }
  })

  it('suppresses native F5 reload on locked browse tabs, blocks Mod+K behind ChangePlanModal, and closes z-50 CommandPalette before underlying cell popover on Esc', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'c-key', envColor: 'green' })]
    connStore.activeMap['c-key'] = makeConnectResult({ connectionId: 'c-key' })
    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())
    vi.spyOn(api, 'previewGridChanges').mockResolvedValue(makePreviewResp({ planId: 'plan-k' }))

    const tab = await wsStore.openTableBrowse('c-key', 'app_db', '', 'users')
    const wrapper = mount({
      setup: () => {
        useShortcuts()
        return {}
      },
      template: '<div />',
    })
    try {
      // 1. F5 while commitUnknown is active: MUST preventDefault (no webview reload) AND NOT refresh table
      gridEdit.setCommitUnknown(tab.id, {
        error: { code: ErrorCode.ErrCommitOutcomeUnknown, message: 'lost ack', retrySafe: false },
        planId: 'plan-f5',
        connEpoch: connStore.getConnectionEpoch('c-key'),
        connectionId: 'c-key',
        connectionName: 'prod-pg',
        targetSummary: 'postgres://127.0.0.1:5432 · app_db.users',
        database: 'app_db',
        schema: '',
        table: 'users',
        deleteCount: 0,
        updateCount: 1,
        insertCount: 0,
        stepsPreview: ['UPDATE users SET val = 2 WHERE id = 1'],
        refreshedOnSameTarget: false,
      })
      browseSpy.mockClear()
      const f5Unknown = new KeyboardEvent('keydown', { key: 'F5', cancelable: true })
      window.dispatchEvent(f5Unknown)
      expect(f5Unknown.defaultPrevented).toBe(true)
      expect(browseSpy).not.toHaveBeenCalled()
      gridEdit.resolveCommitUnknown(tab.id)

      // 2. F5 while submitting: MUST preventDefault AND NOT refresh table
      gridEdit.beginSubmitting(tab.id, 'plan-sub')
      const f5Sub = new KeyboardEvent('keydown', { key: 'F5', cancelable: true })
      window.dispatchEvent(f5Sub)
      expect(f5Sub.defaultPrevented).toBe(true)
      expect(browseSpy).not.toHaveBeenCalled()
      gridEdit.finishSubmittingIdle(tab.id)

      // 3. Mod+K MUST be blocked while ChangePlanModal is open
      uiStore.openChangePlanModal(tab.id)
      const modK = new KeyboardEvent('keydown', { key: 'k', ctrlKey: true, cancelable: true })
      window.dispatchEvent(modK)
      expect(uiStore.commandPaletteOpen).toBe(false)
      uiStore.closeChangePlanModal()

      // 4. Esc stack order: when z-50 CommandPalette is open above z-45 cell popover, first Esc closes CommandPalette ONLY; second Esc closes popover
      gridEdit.openCellEditor({
        tabId: tab.id,
        rowKey: 'row-1',
        colIdx: 1,
        isInsertRow: false,
        existingRowIdx: 0,
        colName: 'name',
        column: BASE_COLUMNS[1],
        origCell: { kind: ValueKind.KindString, text: 'alice' },
        rowIndex: 0,
        rowLabel: '1',
        title: '1 · name',
        typeLabel: 'VARCHAR(64)',
        surface: 'popover',
        draftValue: { mode: CellInputMode.CellInputLiteral, text: 'alice' },
        allowNull: false,
        allowDefault: false,
        isMultiline: false,
        isJson: false,
      })
      uiStore.openCommandPalette()
      expect(uiStore.commandPaletteOpen).toBe(true)
      expect(gridEdit.activeEditor).not.toBeNull()

      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', cancelable: true }))
      expect(uiStore.commandPaletteOpen).toBe(false)
      expect(gridEdit.activeEditor).not.toBeNull()

      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', cancelable: true }))
      expect(gridEdit.activeEditor).toBeNull()
    } finally {
      wrapper.unmount()
    }
  })

  it('blocks forUnknownVerify during in-flight saveConnection, aborts ack if target changes during confirm, and keeps unrefreshed tab stale after ack', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    const baseSqlite = makeSqliteConn('c-u')
    connStore.connections = [{ ...baseSqlite, params: { ...baseSqlite.params, filePath: '/tmp/a.db' } }]
    connStore.activeMap['c-u'] = makeSqliteConnectResult('c-u')

    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())

    const tab = await wsStore.openTableBrowse('c-u', 'main', '', 'users')
    const setUnknown = () => {
      gridEdit.setCommitUnknown(tab.id, {
        error: { code: ErrorCode.ErrCommitOutcomeUnknown, message: 'commit ack lost', retrySafe: false },
        planId: 'plan-u-race',
        connEpoch: connStore.getConnectionEpoch('c-u'),
        connectionId: 'c-u',
        connectionName: 'local-sqlite',
        targetSummary: 'sqlite:///tmp/a.db · users',
        database: 'main',
        schema: '',
        table: 'users',
        deleteCount: 0,
        updateCount: 1,
        insertCount: 0,
        stepsPreview: ['UPDATE users SET val = 99 WHERE id = 1'],
        refreshedOnSameTarget: false,
      })
    }
    setUnknown()

    const wrapper = mount({
      components: { TableBrowseView, ConfirmDialog },
      setup: () => ({ tab }),
      template: '<div><TableBrowseView :tab="tab" /><ConfirmDialog /></div>',
    })
    try {
      await nextTick()

      // Part A: saveConnection already in flight -> refresh-unknown button disabled & direct call rejected without browseTable
      let rejectSave!: (err: unknown) => void
      vi.spyOn(api, 'saveConnection').mockImplementationOnce(
        () => new Promise((_res, rej) => (rejectSave = rej)),
      )
      const savePromiseA = connStore.saveConnection({
        id: 'c-u',
        name: 'local-sqlite',
        driver: EngineType.EngineSQLite,
        envColor: 'green',
        readOnly: false,
        params: { ...connStore.connections[0].params, filePath: '/tmp/b.db' },
        password: '',
        updatePassword: false,
      })
      await nextTick()
      expect(
        (wrapper.find('[data-testid="browse-refresh-unknown-btn"]').element as HTMLButtonElement).disabled,
      ).toBe(true)
      browseSpy.mockClear()
      expect(await wsStore.refreshBrowseForUnknownVerify(tab.id)).toBe(false)
      expect(browseSpy).not.toHaveBeenCalled()
      rejectSave(new Error('save aborted'))
      await savePromiseA.catch(() => {})
      await flushPromises()

      // Part B: refreshBrowseForUnknownVerify starts FIRST, then saveConnection starts BEFORE browseTable resolves ->
      // response MUST be discarded and refreshedOnSameTarget stays false!
      let resolveDeferredBrowse!: (v: BrowseTableResponse) => void
      browseSpy.mockImplementationOnce(() => new Promise((r) => (resolveDeferredBrowse = r)))
      const verifyPromise = wsStore.refreshBrowseForUnknownVerify(tab.id)
      await nextTick()
      // Ack button is also disabled while verify refresh is in flight
      expect((wrapper.find('[data-testid="browse-ack-unknown-btn"]').element as HTMLButtonElement).disabled).toBe(true)

      let rejectSaveB!: (err: unknown) => void
      vi.spyOn(api, 'saveConnection').mockImplementationOnce(
        () => new Promise((_res, rej) => (rejectSaveB = rej)),
      )
      const savePromiseB = connStore.saveConnection({
        id: 'c-u',
        name: 'local-sqlite',
        driver: EngineType.EngineSQLite,
        envColor: 'green',
        readOnly: false,
        params: { ...connStore.connections[0].params, filePath: '/tmp/b.db' },
        password: '',
        updatePassword: false,
      })
      await nextTick()
      resolveDeferredBrowse(makeBrowseResp())
      expect(await verifyPromise).toBe(false)
      expect(gridEdit.getDraft(tab.id)?.commitUnknown?.refreshedOnSameTarget).toBe(false)
      rejectSaveB(new Error('save aborted b'))
      await savePromiseB.catch(() => {})
      await flushPromises()

      // Part C: Target changes while ack confirm dialog is open -> confirm MUST abort without resolving commitUnknown!
      const ackPromiseC = wrapper.find('[data-testid="browse-ack-unknown-btn"]').trigger('click')
      await nextTick()
      expect(uiStore.confirmDialog).not.toBeNull()
      gridEdit.invalidateCommitUnknownTarget(tab.id, '数据库已被删除')
      await wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').trigger('click')
      await ackPromiseC
      await flushPromises()
      expect(gridEdit.isCommitUnknown(tab.id)).toBe(true)
      expect(uiStore.toasts.some((t) => t.message.includes('目标状态已变化'))).toBe(true)

      // Part D: Resolve unknown WITHOUT a completed same-target readback -> clears unknown BUT marks tab stale so pre-Apply rows stay locked!
      setUnknown()
      await nextTick()
      const ackPromiseD = wrapper.find('[data-testid="browse-ack-unknown-btn"]').trigger('click')
      await nextTick()
      await wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').trigger('click')
      await ackPromiseD
      await flushPromises()
      expect(gridEdit.isCommitUnknown(tab.id)).toBe(false)
      expect(wsStore.isBrowseTabStale(tab)).toBe(true)
      expect(wrapper.find('[data-testid="browse-stale-conn-banner"]').exists()).toBe(true)

      // Part E: After reloading + another unknown + COMPLETED same-target readback -> ack unlocks cleanly (NOT stale)
      browseSpy.mockResolvedValue(makeBrowseResp())
      await wsStore.refreshBrowseTab(tab.id, { force: true, reloadDetail: true })
      setUnknown()
      expect(await wsStore.refreshBrowseForUnknownVerify(tab.id)).toBe(true)
      expect(gridEdit.getDraft(tab.id)?.commitUnknown?.refreshedOnSameTarget).toBe(true)
      await nextTick()
      const ackPromiseE = wrapper.find('[data-testid="browse-ack-unknown-btn"]').trigger('click')
      await nextTick()
      await wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').trigger('click')
      await ackPromiseE
      await flushPromises()
      expect(gridEdit.isCommitUnknown(tab.id)).toBe(false)
      expect(wsStore.isBrowseTabStale(tab)).toBe(false)
    } finally {
      wrapper.unmount()
    }
  })

  it('handles __proto__/constructor columns safely, keeps MySQL ENUM(text,binary) editable, preserves filterInput during load, and skips SSH prompt when canRetry is already false', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'c-proto', driver: EngineType.EngineMySQL, envColor: 'green' })]
    connStore.activeMap['c-proto'] = makeConnectResult({
      connectionId: 'c-proto',
      detectedType: EngineType.EngineMySQL,
    })

    const cols: ColumnMeta[] = [
      { name: '__proto__', databaseType: 'INT', kind: ValueKind.KindInt, nullable: false, isPrimaryKey: true },
      { name: 'constructor', databaseType: 'VARCHAR(64)', kind: ValueKind.KindString, nullable: true },
      { name: 'mode_enum', databaseType: 'ENUM', kind: ValueKind.KindString, nullable: false },
    ]
    const details: ColumnDetail[] = [
      {
        ...BASE_COLUMN_DETAILS[0],
        name: '__proto__',
        dataType: 'int',
        columnType: 'INT',
        ordinalPos: 1,
      },
      {
        ...BASE_COLUMN_DETAILS[1],
        name: 'constructor',
        dataType: 'varchar',
        columnType: 'VARCHAR(64)',
        nullable: true,
        ordinalPos: 2,
      },
      {
        ...BASE_COLUMN_DETAILS[1],
        name: 'mode_enum',
        dataType: 'enum',
        columnType: "enum('text','binary')",
        nullable: false,
        ordinalPos: 3,
      },
    ]
    const editability = {
      canWrite: true,
      rowIdentity: RowIdentityKind.RowIdentityPrimaryKey,
      keyColumns: ['__proto__'],
      batchTransactional: true,
      reasons: [],
    }
    const rows: CellValue[][] = [
      [
        { kind: ValueKind.KindInt, text: '1' },
        { kind: ValueKind.KindString, text: 'orig-ctor' },
        { kind: ValueKind.KindString, text: 'text' },
      ],
      [
        { kind: ValueKind.KindInt, text: '2' },
        { kind: ValueKind.KindString, text: 'to-delete' },
        { kind: ValueKind.KindString, text: 'binary' },
      ],
    ]
    const tableDetail = makeTableDetail({ columns: details, editability })
    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValue(
      makeBrowseResp(rows, { columns: cols, editability }),
    )
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(tableDetail)

    // 1. MySQL ENUM('text','binary') MUST stay editable (base type is 'enum', NOT binary!)
    const caps = getTableWriteCapabilities(editability, tableDetail, false)
    const enumGuard = getCellEditGuard({
      colMeta: cols[2],
      colDetail: details[2],
      origCell: rows[0][2],
      effectiveText: 'text',
      isInsertRow: false,
      isRowDeleted: false,
      caps,
      rowGuard: { canMutate: true, reason: '' },
    })
    expect(enumGuard.editable).toBe(true)

    // 2. __proto__ & constructor columns work across update, delete, insert, and JSON serialization with zero prototype pollution
    const tab = await wsStore.openTableBrowse('c-proto', 'app_db', '', 'proto_tbl')
    gridEdit.setExistingCell(tab.id, 0, 'constructor', rows[0][1], {
      mode: CellInputMode.CellInputLiteral,
      text: 'new-ctor',
    })
    gridEdit.setExistingCell(tab.id, 0, '__proto__', rows[0][0], {
      mode: CellInputMode.CellInputLiteral,
      text: '10',
    })
    gridEdit.toggleDeleteExistingRow(tab.id, 1)
    const insKey = gridEdit.addInsertRow(tab.id)!
    gridEdit.setInsertCell(tab.id, insKey, '__proto__', { mode: CellInputMode.CellInputLiteral, text: '99' })
    gridEdit.setInsertCell(tab.id, insKey, 'constructor', { mode: CellInputMode.CellInputLiteral, text: 'ins-ctor' })

    expect(({} as Record<string, unknown>).mode).toBeUndefined()

    const req = gridEdit.buildPreviewRequest({
      tabId: tab.id,
      connectionId: 'c-proto',
      database: 'app_db',
      schema: '',
      table: 'proto_tbl',
      rowNumberOffset: 0,
      columns: cols,
      rows,
      editability,
      tableDetail,
    })
    const serialized = JSON.stringify(req)
    expect(serialized).toContain('"__proto__":{"kind":"int","text":"2"}')
    expect(serialized).toContain('"__proto__":{"mode":"literal","text":"10"}')
    expect(serialized).toContain('"constructor":{"mode":"literal","text":"new-ctor"}')
    expect(serialized).toContain('"__proto__":{"mode":"literal","text":"99"}')
    expect(serialized).toContain('"constructor":{"mode":"literal","text":"ins-ctor"}')

    // 3. loadBrowsePage preserves user typing in filterInput started while loading is in flight
    gridEdit.discardDrafts(tab.id)
    let resolveBrowse!: (v: BrowseTableResponse) => void
    browseSpy.mockImplementationOnce(() => new Promise((r) => (resolveBrowse = r)))
    const refreshP = wsStore.refreshBrowseTab(tab.id, { force: true })
    await nextTick()
    wsStore.setBrowseFilterInput(tab.id, 'id > 99')
    resolveBrowse(makeBrowseResp(rows, { columns: cols, editability }))
    expect(await refreshP).toBe(true)
    expect(tab.filterInput).toBe('id > 99')
    expect(tab.appliedFilterWhere).toBe('')

    // 4. SSH challenge helper checks canRetry BEFORE opening host-key confirmation dialog
    const confirmSpy = vi.spyOn(uiStore, 'requestConfirm')
    let targetStillValid = true
    const sshOutcome = await runWithSSHChallenges({
      run: async () => {
        targetStillValid = false
        throw {
          code: ErrorCode.ErrTunnelFailed,
          message: 'host key unknown',
          retrySafe: true,
          hostKeyChallenge: {
            hostPort: 'bastion:22',
            algorithm: 'ssh-ed25519',
            fingerprint: 'SHA256:abc',
            mismatch: false,
          },
        }
      },
      isStillCurrent: () => true,
      canRetry: () => targetStillValid,
      onTrustHostKey: vi.fn(async () => {}),
    })
    expect(sshOutcome).toEqual({ ok: false, failedStage: 'target_changed_before_retry' })
    expect(confirmSpy).not.toHaveBeenCalled()
  })

  it('suppresses native F5 reload while ChangePlanModal is open (submitting/unknown) and while filter input is focused', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    connStore.connections = [makeConn({ id: 'c-f5-modal', envColor: 'green' })]
    connStore.activeMap['c-f5-modal'] = makeConnectResult({ connectionId: 'c-f5-modal' })
    const browseSpy = vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())
    vi.spyOn(api, 'previewGridChanges').mockResolvedValue(makePreviewResp({ planId: 'plan-f5-modal' }))
    let resolveApply!: (v: {
      planId: string
      outcome: GridApplyOutcome
      appliedCount: number
      deleteCount: number
      updateCount: number
      insertCount: number
    }) => void
    vi.spyOn(api, 'applyGridChanges').mockImplementationOnce(() => new Promise((r) => (resolveApply = r)))

    const tab = await wsStore.openTableBrowse('c-f5-modal', 'app_db', '', 'users')
    gridEdit.setExistingCell(tab.id, 0, 'val', tab.response!.rows![0]![2], {
      mode: CellInputMode.CellInputLiteral,
      text: '42',
    })

    const wrapper = mount(
      {
        components: { TableBrowseView, ChangePlanModal },
        setup: () => {
          useShortcuts()
          return { tab }
        },
        template: '<div><TableBrowseView :tab="tab" /><ChangePlanModal /></div>',
      },
      { attachTo: document.body },
    )
    try {
      // 1. Open actual ChangePlanModal and start an in-flight Apply (uiStore.hasOpenModal === true!)
      uiStore.openChangePlanModal(tab.id)
      await flushPromises()
      expect(uiStore.hasOpenModal).toBe(true)

      const submitP = wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
      await flushPromises()
      expect(gridEdit.isSubmitting(tab.id)).toBe(true)

      browseSpy.mockClear()
      const f5WhileSubmitting = new KeyboardEvent('keydown', { key: 'F5', bubbles: true, cancelable: true })
      window.dispatchEvent(f5WhileSubmitting)
      expect(f5WhileSubmitting.defaultPrevented).toBe(true)
      expect(browseSpy).not.toHaveBeenCalled()

      // Finish Apply as unknown while ChangePlanModal remains open -> F5 MUST still suppress native reload!
      resolveApply({
        planId: 'plan-f5-modal',
        outcome: GridApplyOutcome.GridApplyUnknown,
        appliedCount: 0,
        deleteCount: 0,
        updateCount: 1,
        insertCount: 0,
      })
      await submitP
      await flushPromises()
      expect(gridEdit.isCommitUnknown(tab.id)).toBe(true)
      expect(uiStore.changePlanTabId).toBe(tab.id)

      const f5WhileUnknownModal = new KeyboardEvent('keydown', { key: 'F5', bubbles: true, cancelable: true })
      window.dispatchEvent(f5WhileUnknownModal)
      expect(f5WhileUnknownModal.defaultPrevented).toBe(true)
      expect(browseSpy).not.toHaveBeenCalled()

      // 2. Close ChangePlanModal WITHOUT clearing unknown on browse tab A, switch to SQL query tab B, and press F5:
      // MUST suppress native page reload, NOT call browseTable, and keep A's frozen summary intact!
      vi.spyOn(api, 'openTabSession').mockResolvedValue({
        tabId: 'q-f5-bg',
        connectionId: 'c-f5-modal',
        currentDb: 'app_db',
        currentDbKnown: true,
        currentSchema: '',
        currentSchemaKnown: true,
        sessionState: SessionState.SessionAliveIdle,
        sessionEpoch: 1,
        readOnly: false,
      })
      vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([])
      vi.spyOn(api, 'listDatabases').mockResolvedValue([])
      vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue(null)
      vi.spyOn(api, 'listHistory').mockResolvedValue([])

      uiStore.closeChangePlanModal()
      const qTab = await wsStore.openQueryTab('c-f5-modal', 'app_db', '')
      expect(wsStore.activeTab?.id).toBe(qTab?.id)
      expect(wsStore.activeTab?.kind).toBe('query')
      expect(uiStore.changePlanTabId).toBeNull()

      const f5OnSqlWithBgUnknown = new KeyboardEvent('keydown', { key: 'F5', bubbles: true, cancelable: true })
      window.dispatchEvent(f5OnSqlWithBgUnknown)
      expect(f5OnSqlWithBgUnknown.defaultPrevented).toBe(true)
      expect(browseSpy).not.toHaveBeenCalled()
      expect(gridEdit.isCommitUnknown(tab.id)).toBe(true)
      expect(gridEdit.getDraft(tab.id)?.commitUnknown?.stepsPreview.length).toBeGreaterThan(0)

      // 3. Once A's unknown is resolved (no drafts/unknown/submitting left on any browse tab), SQL tab B F5 is not intercepted
      gridEdit.resolveCommitUnknown(tab.id)
      const f5OnSqlClean = new KeyboardEvent('keydown', { key: 'F5', bubbles: true, cancelable: true })
      window.dispatchEvent(f5OnSqlClean)
      expect(f5OnSqlClean.defaultPrevented).toBe(false)

      // 4. Switch back to browse tab A and press F5 while focus is inside filter <input>:
      // MUST suppress native page reload WITHOUT triggering table refresh!
      wsStore.setActiveTab(tab.id)
      await nextTick()
      const filterEl = wrapper.find('[data-testid="browse-filter-input"]').element as HTMLInputElement
      const f5InInput = new KeyboardEvent('keydown', { key: 'F5', bubbles: true, cancelable: true })
      filterEl.dispatchEvent(f5InInput)
      expect(f5InInput.defaultPrevented).toBe(true)
      expect(browseSpy).not.toHaveBeenCalled()
    } finally {
      wrapper.unmount()
    }
  })

  it('aborts ChangePlanModal confirmResolveUnknown when saveConnection closes the modal while confirmation is pending', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    const baseSqlite = makeSqliteConn('c-modal-ack')
    connStore.connections = [{ ...baseSqlite, params: { ...baseSqlite.params, filePath: '/tmp/old.db' } }]
    connStore.activeMap['c-modal-ack'] = makeSqliteConnectResult('c-modal-ack')

    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())
    vi.spyOn(api, 'listConnections').mockResolvedValue([
      { ...baseSqlite, params: { ...baseSqlite.params, filePath: '/tmp/new.db' } },
    ])
    vi.spyOn(api, 'saveConnection').mockResolvedValue({
      ...baseSqlite,
      params: { ...baseSqlite.params, filePath: '/tmp/new.db' },
    })

    const tab = await wsStore.openTableBrowse('c-modal-ack', 'main', '', 'users')
    gridEdit.setCommitUnknown(tab.id, {
      error: { code: ErrorCode.ErrCommitOutcomeUnknown, message: 'commit ack lost', retrySafe: false },
      planId: 'plan-modal-ack',
      connEpoch: connStore.getConnectionEpoch('c-modal-ack'),
      connectionId: 'c-modal-ack',
      connectionName: 'local-sqlite',
      targetSummary: 'sqlite:///tmp/old.db · users',
      database: 'main',
      schema: '',
      table: 'users',
      deleteCount: 0,
      updateCount: 1,
      insertCount: 0,
      stepsPreview: ['UPDATE users SET val = 77 WHERE id = 1'],
      refreshedOnSameTarget: false,
    })

    const wrapper = mount({
      components: { ChangePlanModal, ConfirmDialog },
      template: '<div><ChangePlanModal /><ConfirmDialog /></div>',
    })
    try {
      uiStore.openChangePlanModal(tab.id)
      await flushPromises()

      // Click ack button inside ChangePlanModal -> ConfirmDialog opens with same-target copy
      const ackP = wrapper.find('[data-testid="change-plan-ack-unknown-btn"]').trigger('click')
      await nextTick()
      expect(uiStore.confirmDialog).not.toBeNull()
      expect(uiStore.changePlanTabId).toBe(tab.id)

      // Connection save completes while ConfirmDialog is waiting: bumps connEpoch AND closes ChangePlanModal!
      await connStore.saveConnection({
        id: 'c-modal-ack',
        name: 'local-sqlite',
        driver: EngineType.EngineSQLite,
        envColor: 'green',
        readOnly: false,
        params: { ...baseSqlite.params, filePath: '/tmp/new.db' },
        password: '',
        updatePassword: false,
      })
      await flushPromises()
      expect(uiStore.changePlanTabId).toBeNull()

      // Clicking Confirm on the outdated dialog MUST abort and preserve commitUnknown & frozen summary!
      await wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').trigger('click')
      await ackP
      await flushPromises()

      expect(gridEdit.isCommitUnknown(tab.id)).toBe(true)
      expect(gridEdit.getDraft(tab.id)?.commitUnknown?.stepsPreview).toEqual(['UPDATE users SET val = 77 WHERE id = 1'])
      expect(uiStore.toasts.some((t) => t.message.includes('目标状态已变化'))).toBe(true)
    } finally {
      wrapper.unmount()
    }
  })

  it('explicitly warns about potential DB commit and losing frozen verification summary when disconnecting or deleting a connection with commitUnknown batches', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    const conn = makeConn({ id: 'c-side-u', name: 'prod-orders', envColor: 'red' })
    connStore.connections = [conn]
    connStore.activeMap['c-side-u'] = makeConnectResult({ connectionId: 'c-side-u' })
    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())
    vi.spyOn(api, 'listDatabases').mockResolvedValue([])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([])
    vi.spyOn(api, 'listTables').mockResolvedValue([])
    vi.spyOn(api, 'listViews').mockResolvedValue([])
    vi.spyOn(api, 'listSequences').mockResolvedValue([])
    const disconnectSpy = vi.spyOn(api, 'disconnect').mockResolvedValue()
    const deleteSpy = vi.spyOn(api, 'deleteConnection').mockResolvedValue()
    vi.spyOn(api, 'listConnections').mockResolvedValue([])

    const tab = await wsStore.openTableBrowse('c-side-u', 'app_db', '', 'users')
    const markUnknown = () => {
      gridEdit.setCommitUnknown(tab.id, {
        error: { code: ErrorCode.ErrCommitOutcomeUnknown, message: 'commit ack lost', retrySafe: false },
        planId: 'plan-side-u',
        connEpoch: connStore.getConnectionEpoch('c-side-u'),
        connectionId: 'c-side-u',
        connectionName: 'prod-orders',
        targetSummary: 'postgres://127.0.0.1:5432 · app_db.users',
        database: 'app_db',
        schema: '',
        table: 'users',
        deleteCount: 0,
        updateCount: 1,
        insertCount: 0,
        stepsPreview: ['UPDATE users SET val = 88 WHERE id = 1'],
        refreshedOnSameTarget: false,
      })
    }
    markUnknown()

    const wrapper = mount({
      components: { ExplorerSidebar, ConfirmDialog },
      template: '<div><ExplorerSidebar /><ConfirmDialog /></div>',
    })
    try {
      await nextTick()

      // 1. Disconnect while unknown batch exists: MUST warn that DB may have committed and frozen summary will be lost
      const discP = wrapper.find('button[title="断开连接"]').trigger('click')
      await nextTick()
      expect(uiStore.confirmDialog).not.toBeNull()
      expect(uiStore.confirmDialog?.tone).toBe('danger')
      expect(uiStore.confirmDialog?.message).toContain('数据库可能已提交')
      expect(uiStore.confirmDialog?.message).toContain('丢失本地冻结的核对摘要')

      // Canceling keeps connection and unknown summary intact
      await wrapper.find('[data-testid="confirm-dialog-cancel-btn"]').trigger('click')
      await discP
      await flushPromises()
      expect(disconnectSpy).not.toHaveBeenCalled()
      expect(gridEdit.isCommitUnknown(tab.id)).toBe(true)

      // 2. Delete while offline (keeping tab with unknown batch): MUST also warn about DB commit & summary loss, and allow proceeding once confirmed
      delete connStore.activeMap['c-side-u']
      await nextTick()
      const delP = wrapper.find('button[title="删除连接"]').trigger('click')
      await nextTick()
      expect(uiStore.confirmDialog).not.toBeNull()
      expect(uiStore.confirmDialog?.message).toContain('数据库可能已提交')
      expect(uiStore.confirmDialog?.message).toContain('丢失本地冻结的核对摘要')
      await wrapper.find('[data-testid="confirm-dialog-confirm-btn"]').trigger('click')
      await delP
      await flushPromises()
      expect(deleteSpy).toHaveBeenCalledWith('c-side-u')
      expect(wsStore.findBrowseTab(tab.id)).toBeUndefined()
    } finally {
      wrapper.unmount()
    }
  })

  it('handles Vue Proxy reserved column names (__v_isReactive, __v_isReadonly, __v_isShallow, __v_raw, __v_skip) across store, DataGrid reactivity, popover seeding, undo/redo, and preview request', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()

    connStore.connections = [makeConn({ id: 'c-vue-keys', driver: EngineType.EnginePostgres, envColor: 'green' })]
    connStore.activeMap['c-vue-keys'] = makeConnectResult({
      connectionId: 'c-vue-keys',
      detectedType: EngineType.EnginePostgres,
    })

    const reservedNames = ['__v_isReactive', '__v_isReadonly', '__v_isShallow', '__v_raw', '__v_skip']
    const cols: ColumnMeta[] = [
      { name: 'id', databaseType: 'INT', kind: ValueKind.KindInt, nullable: false, isPrimaryKey: true },
      ...reservedNames.map((name) => ({
        name,
        databaseType: 'VARCHAR(64)',
        kind: ValueKind.KindString,
        nullable: true,
      })),
    ]
    const details: ColumnDetail[] = [
      { ...BASE_COLUMN_DETAILS[0], name: 'id', dataType: 'int4', columnType: 'INT', ordinalPos: 1 },
      ...reservedNames.map((name, idx) => ({
        ...BASE_COLUMN_DETAILS[1],
        name,
        dataType: 'varchar',
        columnType: 'VARCHAR(64)',
        nullable: true,
        ordinalPos: idx + 2,
      })),
    ]
    const editability = {
      canWrite: true,
      rowIdentity: RowIdentityKind.RowIdentityPrimaryKey,
      keyColumns: ['id'],
      batchTransactional: true,
      reasons: [],
    }
    const rows: CellValue[][] = [
      [
        { kind: ValueKind.KindInt, text: '1' },
        ...reservedNames.map((name) => ({ kind: ValueKind.KindString, text: `orig-${name}` })),
      ],
    ]
    const tableDetail = makeTableDetail({ columns: details, editability })
    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp(rows, { columns: cols, editability }))
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(tableDetail)

    const tab = await wsStore.openTableBrowse('c-vue-keys', 'app_db', 'public', 'vue_reserved_tbl')
    const wrapper = mount(
      {
        components: { TableBrowseView },
        setup: () => ({ tab }),
        template: '<TableBrowseView :tab="tab" />',
      },
      { attachTo: document.body },
    )
    try {
      await nextTick()

      // 1. Update every reserved-key column on existing row 0 and verify DataGrid reactively renders the new text!
      for (let i = 0; i < reservedNames.length; i++) {
        const colName = reservedNames[i]
        gridEdit.setExistingCell(tab.id, 0, colName, rows[0][i + 1], {
          mode: CellInputMode.CellInputLiteral,
          text: `upd-${colName}`,
        })
      }
      await nextTick()

      const reactiveCell = wrapper.find('[data-row-key="row-1"][data-cell-col="1"]')
      expect(reactiveCell.attributes('data-cell-modified')).toBe('true')
      expect(reactiveCell.text()).toContain('upd-__v_isReactive')

      const shallowCell = wrapper.find('[data-row-key="row-1"][data-cell-col="3"]')
      expect(shallowCell.attributes('data-cell-modified')).toBe('true')
      expect(shallowCell.text()).toContain('upd-__v_isShallow')

      // Double-clicking __v_isReactive cell MUST seed popover input with 'upd-__v_isReactive' (never boolean true!)
      await reactiveCell.trigger('dblclick')
      await nextTick()
      await nextTick()
      const popInput = document.body.querySelector<HTMLInputElement>('[data-testid="popover-input"]')!
      expect(popInput).not.toBeNull()
      expect(popInput.value).toBe('upd-__v_isReactive')
      gridEdit.closeCellEditor(tab.id)

      // 2. Stage an insert row setting EVERY reserved-key column, plus test undo/redo round-trip!
      const insKey = gridEdit.addInsertRow(tab.id)!
      for (const colName of reservedNames) {
        gridEdit.setInsertCell(tab.id, insKey, colName, {
          mode: CellInputMode.CellInputLiteral,
          text: `ins-${colName}`,
        })
      }
      await nextTick()
      const insReactiveCell = wrapper.find(`[data-row-key="${insKey}"][data-cell-col="1"]`)
      expect(insReactiveCell.text()).toContain('ins-__v_isReactive')

      // Undo & redo last insert edit and revert/undo existing row to verify cloneRowMap / cloneInsertRow!
      expect(gridEdit.undo(tab.id)).toBe(true)
      expect(gridEdit.redo(tab.id)).toBe(true)
      gridEdit.revertExistingRow(tab.id, 0)
      expect(gridEdit.undo(tab.id)).toBe(true)

      // 3. buildPreviewRequest MUST serialize exact { mode: 'literal', text } for ALL 5 reserved keys in both updates & inserts!
      const req = gridEdit.buildPreviewRequest({
        tabId: tab.id,
        connectionId: 'c-vue-keys',
        database: 'app_db',
        schema: 'public',
        table: 'vue_reserved_tbl',
        rowNumberOffset: 0,
        columns: cols,
        rows,
        editability,
        tableDetail,
      })
      const serialized = JSON.stringify(req)
      for (const colName of reservedNames) {
        expect(serialized).toContain(`"${colName}":{"mode":"literal","text":"upd-${colName}"}`)
        expect(serialized).toContain(`"${colName}":{"mode":"literal","text":"ins-${colName}"}`)
      }

      // 4. Standalone __v_raw column ONLY (without __v_isReadonly / __v_isShallow on the same row):
      // reverting the row and undoing MUST preserve key '__v_raw' instead of Vue toRaw() unwrapping it into ['mode', 'text']!
      gridEdit.discardDrafts(tab.id)
      gridEdit.setExistingCell(tab.id, 0, '__v_raw', rows[0][4], {
        mode: CellInputMode.CellInputLiteral,
        text: 'solo-raw',
      })
      gridEdit.revertExistingRow(tab.id, 0)
      expect(gridEdit.undo(tab.id)).toBe(true)
      expect(Object.keys(gridEdit.getDraft(tab.id)?.updates[0] ?? {})).toEqual(['__v_raw'])

      const soloReq = gridEdit.buildPreviewRequest({
        tabId: tab.id,
        connectionId: 'c-vue-keys',
        database: 'app_db',
        schema: 'public',
        table: 'vue_reserved_tbl',
        rowNumberOffset: 0,
        columns: cols,
        rows,
        editability,
        tableDetail,
      })
      expect(JSON.stringify(soloReq)).toContain('"__v_raw":{"mode":"literal","text":"solo-raw"}')
      expect(Object.keys(soloReq.updates![0].newValues!)).toEqual(['__v_raw'])
    } finally {
      wrapper.unmount()
    }
  })

  it('exports MySQL/MariaDB draft literals containing backslashes using NO_BACKSLASH_ESCAPES-independent CHAR(92 USING utf8mb4)', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()

    connStore.connections = [makeConn({ id: 'c-my-esc', driver: EngineType.EngineMySQL, envColor: 'green' })]
    connStore.activeMap['c-my-esc'] = makeConnectResult({
      connectionId: 'c-my-esc',
      detectedType: EngineType.EngineMySQL,
    })

    const cols: ColumnMeta[] = [
      { name: 'id', databaseType: 'INT', kind: ValueKind.KindInt, nullable: false, isPrimaryKey: true },
      { name: 'path', databaseType: 'VARCHAR(255)', kind: ValueKind.KindString, nullable: true },
    ]
    const details: ColumnDetail[] = [
      { ...BASE_COLUMN_DETAILS[0], name: 'id', dataType: 'int', columnType: 'INT', ordinalPos: 1 },
      { ...BASE_COLUMN_DETAILS[1], name: 'path', dataType: 'varchar', columnType: 'VARCHAR(255)', nullable: true, ordinalPos: 2 },
    ]
    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp([], { columns: cols }))
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail({ columns: details }))

    const clipboardWrites: string[] = []
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: {
        writeText: vi.fn(async (txt: string) => {
          clipboardWrites.push(txt)
        }),
      },
    })

    const tab = await wsStore.openTableBrowse('c-my-esc', 'app_db', '', 'paths')
    const insKey = gridEdit.addInsertRow(tab.id)!
    gridEdit.setInsertCell(tab.id, insKey, 'path', {
      mode: CellInputMode.CellInputLiteral,
      text: "C:\\tmp\\O'Brien\\n",
    })

    const wrapper = mount({
      components: { TableBrowseView },
      setup: () => ({ tab }),
      template: '<TableBrowseView :tab="tab" />',
    })
    try {
      await nextTick()
      await wrapper.find('[data-testid="grid-copy-menu-btn"]').trigger('click')
      await nextTick()
      await wrapper.findAll('button').find((b) => b.text().includes('INSERT SQL'))!.trigger('click')
      await flushPromises()

      expect(clipboardWrites).toHaveLength(1)
      expect(clipboardWrites[0]).toBe(
        "INSERT INTO `paths` (`path`) VALUES (CONCAT('C:', CHAR(92 USING utf8mb4), 'tmp', CHAR(92 USING utf8mb4), 'O''Brien', CHAR(92 USING utf8mb4), 'n'));",
      )
      expect(clipboardWrites[0]).not.toContain('\\')
    } finally {
      wrapper.unmount()
    }
  })

  it('persists gridEditSurface and cellDrawerWidth settings via SettingsModal and defaults safely to popover', async () => {
    const settings = useSettingsStore()
    const uiStore = useUiStore()

    expect(settings.gridEditSurface).toBe('popover')
    expect(settings.cellDrawerWidth).toBe(340)

    uiStore.openSettingsModal()
    const wrapper = mount(SettingsModal, { attachTo: document.body })
    try {
      await nextTick()
      const popoverBtn = document.body.querySelector<HTMLButtonElement>('[data-testid="grid-edit-surface-popover"]')!
      const drawerBtn = document.body.querySelector<HTMLButtonElement>('[data-testid="grid-edit-surface-drawer"]')!
      expect(popoverBtn).not.toBeNull()
      expect(drawerBtn).not.toBeNull()
      expect(popoverBtn.getAttribute('aria-pressed')).toBe('true')
      expect(drawerBtn.getAttribute('aria-pressed')).toBe('false')

      drawerBtn.click()
      await nextTick()
      expect(settings.gridEditSurface).toBe('drawer')
      expect(localStorage.getItem('sqlm:gridEditSurface')).toBe('drawer')
      expect(drawerBtn.getAttribute('aria-pressed')).toBe('true')

      settings.setCellDrawerWidth(120)
      expect(settings.cellDrawerWidth).toBe(260)
      settings.setCellDrawerWidth(900)
      expect(settings.cellDrawerWidth).toBe(560)
      settings.setCellDrawerWidth(410)
      expect(settings.cellDrawerWidth).toBe(410)
      expect(localStorage.getItem('sqlm:cellDrawerWidth')).toBe('410')

      popoverBtn.click()
      await nextTick()
      expect(settings.gridEditSurface).toBe('popover')
      expect(localStorage.getItem('sqlm:gridEditSurface')).toBe('popover')
    } finally {
      wrapper.unmount()
    }

    // Invalid persisted value safely falls back to default 'popover'
    localStorage.setItem('sqlm:gridEditSurface', 'invalid-mode')
    setActivePinia(createPinia())
    const freshSettings = useSettingsStore()
    expect(freshSettings.gridEditSurface).toBe('popover')
  })

  it('supports collapsible right-side CellEditorDrawer: live-tracks clicks without stealing focus, closes via button, stays closed on single-click, and re-opens on double-click (editable & read-only), Enter/F2, and + Add Row', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const settings = useSettingsStore()

    settings.setGridEditSurface('drawer')
    connStore.connections = [makeConn({ id: 'c-drawer-1', envColor: 'green' })]
    connStore.activeMap['c-drawer-1'] = makeConnectResult({ connectionId: 'c-drawer-1' })

    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())

    const tab = await wsStore.openTableBrowse('c-drawer-1', 'app_db', 'public', 'users')
    const wrapper = mount(
      {
        components: { TableBrowseView, ValueInspector },
        setup: () => ({ tab }),
        template: '<div class="flex flex-col h-[600px]"><TableBrowseView :tab="tab" /><ValueInspector /></div>',
      },
      { attachTo: document.body },
    )

    try {
      await nextTick()
      await nextTick()

      // 1. Drawer starts open by default in drawer mode, showing empty state & toolbar toggle
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(true)
      expect(wrapper.find('[data-testid="drawer-empty-state"]').exists()).toBe(true)
      expect(wrapper.find('[data-testid="browse-toggle-drawer-btn"]').exists()).toBe(true)

      // 2. Single-clicking a cell live-tracks into drawer WITHOUT stealing focus from DataGrid
      const gridRoot = wrapper.find('[data-testid="data-grid-root"]').element as HTMLElement
      gridRoot.focus()
      await wrapper.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('click')
      await nextTick()
      await nextTick()
      const inputEl = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      expect(inputEl.value).toBe('alice')
      expect(document.activeElement).toBe(gridRoot)
      expect(document.body.querySelector('[data-testid="cell-popover-editor"]')).toBeNull()

      // 3. Closing drawer via x hides it and restores focus to grid
      await wrapper.find('[data-testid="drawer-close-btn"]').trigger('click')
      await nextTick()
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(false)
      expect(gridEdit.isDrawerOpen(tab.id)).toBe(false)

      // 4. Single-clicking another cell while closed MUST NOT re-open the drawer
      await wrapper.find('[data-row-key="row-2"][data-cell-col="1"]').trigger('click')
      await nextTick()
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(false)

      // 5. Double-clicking an editable cell while closed MUST re-open the drawer AND focus the input (never popover)
      await wrapper.find('[data-row-key="row-2"][data-cell-col="1"]').trigger('dblclick')
      await nextTick()
      await nextTick()
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(true)
      expect(document.body.querySelector('[data-testid="cell-popover-editor"]')).toBeNull()
      const reopenedInput = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      expect(reopenedInput.value).toBe('bob')
      expect(document.activeElement).toBe(reopenedInput)

      // 6. Close again -> double-clicking a READ-ONLY generated column re-opens drawer in read-only mode
      await wrapper.find('[data-testid="drawer-close-btn"]').trigger('click')
      await nextTick()
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(false)

      await wrapper.find('[data-row-key="row-1"][data-cell-col="5"]').trigger('dblclick')
      await nextTick()
      await nextTick()
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(true)
      expect(wrapper.find('[data-testid="drawer-readonly-banner"]').text()).toContain('GENERATED ALWAYS')
      expect(wrapper.find('[data-testid="drawer-readonly-content"]').text()).toContain('alice-gen')
      expect(wrapper.find('[data-testid="drawer-input"]').exists()).toBe(false)

      // 7. Close again -> Enter on selected editable cell re-opens and focuses drawer
      await wrapper.find('[data-testid="drawer-close-btn"]').trigger('click')
      await nextTick()
      await wrapper.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('click')
      await nextTick()
      await wrapper.find('[data-testid="data-grid-root"]').trigger('keydown', { key: 'Enter' })
      await nextTick()
      await nextTick()
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(true)
      expect(document.activeElement).toBe(wrapper.find('[data-testid="drawer-input"]').element)

      // 8. Close via toolbar toggle -> clicking [+ 新增行] re-opens drawer on first writable column
      await wrapper.find('[data-testid="browse-toggle-drawer-btn"]').trigger('click')
      await nextTick()
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(false)

      await wrapper.find('[data-testid="browse-add-row-btn"]').trigger('click')
      await nextTick()
      await nextTick()
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(true)
      expect(gridEdit.activeEditor?.surface).toBe('drawer')
      expect(gridEdit.activeEditor?.isInsertRow).toBe(true)
    } finally {
      wrapper.unmount()
    }
  })

  it('handles right drawer editing workflows: auto-commit on cell switch, Tab navigation, IME Enter protection, lossless JSON + ValueInspector modal expansion, Undo/Redo re-sync, and popover<->drawer switching without losing unapplied text', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const settings = useSettingsStore()

    settings.setGridEditSurface('drawer')
    connStore.connections = [makeConn({ id: 'c-drawer-2', envColor: 'green' })]
    connStore.activeMap['c-drawer-2'] = makeConnectResult({ connectionId: 'c-drawer-2' })

    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())

    const tab = await wsStore.openTableBrowse('c-drawer-2', 'app_db', 'public', 'users')
    const wrapper = mount(
      {
        components: { TableBrowseView, ValueInspector },
        setup: () => ({ tab }),
        template: '<div class="flex flex-col h-[600px]"><TableBrowseView :tab="tab" /><ValueInspector /></div>',
      },
      { attachTo: document.body },
    )

    try {
      await nextTick()
      await nextTick()

      // 1. Double-click row-1 name -> IME Enter MUST NOT commit; real Enter commits and keeps drawer open
      await wrapper.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('dblclick')
      await nextTick()
      await nextTick()
      const nameInput = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      nameInput.value = 'alice-ime'
      nameInput.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()
      expect(wrapper.find('[data-testid="drawer-unsaved-badge"]').exists()).toBe(true)

      nameInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', isComposing: true, bubbles: true }))
      await nextTick()
      expect(gridEdit.hasChanges(tab.id)).toBe(false)
      expect(gridEdit.activeEditor?.touched).toBe(true)

      nameInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))
      await nextTick()
      await nextTick()
      expect(gridEdit.hasChanges(tab.id)).toBe(true)
      expect(gridEdit.getDraft(tab.id)?.updates[0]?.name?.text).toBe('alice-ime')
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(true)
      expect(gridEdit.activeEditor?.touched).toBe(false)

      // 2. Edit name again, then single-click another cell (val) -> auto-commits touched name to draft, zero spurious edit on untouched val
      const nameInput2 = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      nameInput2.value = 'alice-auto'
      nameInput2.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()

      await wrapper.find('[data-row-key="row-1"][data-cell-col="2"]').trigger('click')
      await nextTick()
      await nextTick()
      expect(gridEdit.getDraft(tab.id)?.updates[0]?.name?.text).toBe('alice-auto')
      expect(gridEdit.getDraft(tab.id)?.updates[0]?.val).toBeUndefined()
      expect((wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement).value).toBe('10')

      // 3. Edit val and press Tab -> commits val and moves focus to next editable column (meta JSON)
      await wrapper.find('[data-row-key="row-1"][data-cell-col="2"]').trigger('dblclick')
      await nextTick()
      await nextTick()
      const valInput = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      valInput.value = '99'
      valInput.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()
      valInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'Tab', bubbles: true }))
      await nextTick()
      await nextTick()
      await nextTick()
      expect(gridEdit.getDraft(tab.id)?.updates[0]?.val?.text).toBe('99')
      expect(gridEdit.activeEditor?.colName).toBe('meta')

      // 4. Lossless JSON format in drawer preserves 64-bit integer 9007199254740993, then expand to ValueInspector modal without losing unapplied text
      await wrapper.find('[data-testid="drawer-format-json-btn"]').trigger('click')
      await nextTick()
      const jsonArea = wrapper.find('[data-testid="drawer-textarea"]').element as HTMLTextAreaElement
      expect(jsonArea.value).toContain('9007199254740993')
      expect(jsonArea.value).toContain('\n')

      await wrapper.find('[data-testid="drawer-expand-modal-btn"]').trigger('click')
      await nextTick()
      expect(gridEdit.activeEditor?.surface).toBe('modal')
      const modalArea = document.body.querySelector<HTMLTextAreaElement>('[data-testid="value-inspector-editor"]')!
      expect(modalArea).not.toBeNull()
      expect(modalArea.value).toContain('9007199254740993')

      // Closing ValueInspector without saving re-syncs drawer cleanly (never blank)
      gridEdit.closeCellEditor(tab.id)
      await nextTick()
      await nextTick()
      expect(gridEdit.activeEditor?.surface).toBe('drawer')
      expect(gridEdit.activeEditor?.colName).toBe('meta')

      // 5. External Undo / Redo immediately updates open drawer content
      await wrapper.find('[data-row-key="row-1"][data-cell-col="2"]').trigger('click')
      await nextTick()
      expect((wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement).value).toBe('99')
      expect(gridEdit.undo(tab.id)).toBe(true)
      await nextTick()
      expect((wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement).value).toBe('10')
      expect(gridEdit.redo(tab.id)).toBe(true)
      await nextTick()
      expect((wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement).value).toBe('99')

      // 6. Switching drawer -> popover -> drawer while typing preserves unapplied touched input
      const editVal = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      editVal.value = '123-mid-edit'
      editVal.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()

      settings.setGridEditSurface('popover')
      await nextTick()
      await nextTick()
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(false)
      expect(gridEdit.activeEditor?.surface).toBe('popover')
      expect(gridEdit.activeEditor?.draftValue.text).toBe('123-mid-edit')

      settings.setGridEditSurface('drawer')
      await nextTick()
      await nextTick()
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(true)
      expect(gridEdit.activeEditor?.surface).toBe('drawer')
      expect((wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement).value).toBe('123-mid-edit')
    } finally {
      wrapper.unmount()
    }
  })

  it('enforces right drawer safety invariants: pure DB readback lock during unknown state, Esc revert/close priority without intercepting background QueryTab cancellation, and Ctrl+S commit-before-preview', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()
    const settings = useSettingsStore()

    settings.setGridEditSurface('drawer')
    connStore.connections = [makeConn({ id: 'c-drawer-safe', envColor: 'green' })]
    connStore.activeMap['c-drawer-safe'] = makeConnectResult({ connectionId: 'c-drawer-safe' })

    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())
    const previewSpy = vi
      .spyOn(api, 'previewGridChanges')
      .mockResolvedValue(makePreviewResp({ planId: 'plan-drawer-ctrl-s' }))
    vi.spyOn(api, 'openTabSession').mockResolvedValue({
      tabId: 'q-running-drawer-check',
      connectionId: 'c-drawer-safe',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'public',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      serverConnId: 'srv-1',
      readOnly: false,
    })
    vi.spyOn(api, 'listHistory').mockResolvedValue([])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([{ name: 'public' }])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue({ database: 'app_db', schema: 'public', tables: {} })
    const cancelSpy = vi.spyOn(wsStore, 'cancelQuery').mockResolvedValue()

    const browseTab = await wsStore.openTableBrowse('c-drawer-safe', 'app_db', 'public', 'users')
    const activeBrowseRef = ref(true)

    const Harness = {
      components: { TableBrowseView, ChangePlanModal },
      setup() {
        useShortcuts()
        return { browseTab, activeBrowseRef }
      },
      template:
        '<div class="flex flex-col h-[600px]"><TableBrowseView :tab="browseTab" :active="activeBrowseRef" /><ChangePlanModal /></div>',
    }
    const wrapper = mount(Harness, { attachTo: document.body })

    try {
      await nextTick()
      await nextTick()

      // 1. Esc inside touched drawer input reverts unapplied text (keeps drawer open); second Esc closes drawer
      await wrapper.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('dblclick')
      await nextTick()
      await nextTick()
      const inputEl = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      inputEl.value = 'alice-typo'
      inputEl.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()
      expect(gridEdit.activeEditor?.touched).toBe(true)

      inputEl.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
      await nextTick()
      await nextTick()
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(true)
      expect((wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement).value).toBe('alice')
      expect(gridEdit.hasChanges(browseTab.id)).toBe(false)

      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
      await nextTick()
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(false)

      // 2. Ctrl+S while focused inside drawer input commits unapplied text FIRST and opens ChangePlanModal
      await wrapper.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('dblclick')
      await nextTick()
      await nextTick()
      const inputEl2 = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      inputEl2.value = 'alice-ctrl-s'
      inputEl2.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()

      window.dispatchEvent(new KeyboardEvent('keydown', { key: 's', ctrlKey: true, bubbles: true }))
      await flushPromises()
      await nextTick()
      expect(gridEdit.getDraft(browseTab.id)?.updates[0]?.name?.text).toBe('alice-ctrl-s')
      expect(uiStore.changePlanTabId).toBe(browseTab.id)
      expect(previewSpy).toHaveBeenCalledTimes(1)

      // Esc while ChangePlanModal is open closes ONLY ChangePlanModal, keeping drawer intact underneath
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
      await nextTick()
      expect(uiStore.changePlanTabId).toBeNull()
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(true)

      // 3. Background BrowseTab with open drawer MUST NOT swallow Esc on an active running QueryTab!
      const qTab = await wsStore.openQueryTab('c-drawer-safe', 'app_db', 'public', 'SELECT SLEEP(10)', 'Running SQL')
      expect(qTab).not.toBeNull()
      qTab!.running = true
      qTab!.activeExecId = 'exec-1'
      activeBrowseRef.value = false
      await nextTick()
      expect(gridEdit.isDrawerOpen(browseTab.id)).toBe(true)

      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
      await nextTick()
      expect(cancelSpy).toHaveBeenCalledWith(qTab!.id)
      expect(gridEdit.isDrawerOpen(browseTab.id)).toBe(true)

      // 4. Switch back to BrowseTab and enter unknown state -> drawer MUST lock read-only and display pure DB value ('alice'), NOT frozen draft ('alice-ctrl-s')!
      wsStore.activeTabId = browseTab.id
      activeBrowseRef.value = true
      await nextTick()

      gridEdit.setCommitUnknown(browseTab.id, {
        error: { code: ErrorCode.ErrCommitOutcomeUnknown, message: '连接在 COMMIT 后中断', retrySafe: false },
        planId: 'plan-drawer-unknown',
        connEpoch: connStore.getConnectionEpoch('c-drawer-safe'),
        connectionId: 'c-drawer-safe',
        connectionName: 'dev',
        targetSummary: 'mysql://127.0.0.1:3306 · app_db.users',
        database: 'app_db',
        schema: 'public',
        table: 'users',
        deleteCount: 0,
        updateCount: 1,
        insertCount: 0,
        stepsPreview: ['UPDATE users SET name = ? WHERE id = ?'],
        refreshedOnSameTarget: false,
      })
      await nextTick()
      await nextTick()

      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(true)
      expect(wrapper.find('[data-testid="drawer-input"]').exists()).toBe(false)
      expect(wrapper.find('[data-testid="drawer-readonly-banner"]').text()).toContain('结果未知')
      expect(wrapper.find('[data-testid="drawer-readonly-content"]').text()).toBe('alice')
    } finally {
      wrapper.unmount()
    }
  })

  it('preserves drawer input focus past 96 chars, commits touched edits on + Add Row (drawer & popover), transfers touched drawer edits to ValueInspector via Space/context-menu/footer, safely preserves offscreen drawer->popover edits, and performs two-step Esc revert from drawer buttons', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()
    const settings = useSettingsStore()

    settings.setGridEditSurface('drawer')
    connStore.connections = [makeConn({ id: 'c-drawer-reg', envColor: 'green' })]
    connStore.activeMap['c-drawer-reg'] = makeConnectResult({ connectionId: 'c-drawer-reg' })

    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())
    vi.spyOn(api, 'previewGridChanges').mockResolvedValue(makePreviewResp({ planId: 'plan-reg-esc' }))

    const tab = await wsStore.openTableBrowse('c-drawer-reg', 'app_db', 'public', 'users')
    const activeBrowseRef = ref(true)

    const Harness = {
      components: { TableBrowseView, ValueInspector, ChangePlanModal },
      setup() {
        useShortcuts()
        return { tab, activeBrowseRef }
      },
      template:
        '<div class="flex flex-col h-[600px]"><TableBrowseView :tab="tab" :active="activeBrowseRef" /><ValueInspector /><ChangePlanModal /></div>',
    }
    const wrapper = mount(Harness, { attachTo: document.body })

    try {
      await nextTick()
      await nextTick()

      // 1. Typing past 96 characters in single-line drawer input MUST NOT swap to <textarea> or drop focus;
      //    clicking manual multiline toggle switches to <textarea> and keeps focus.
      await wrapper.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('dblclick')
      await nextTick()
      await nextTick()
      const shortInput = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      expect(document.activeElement).toBe(shortInput)
      const longText = 'x'.repeat(120)
      shortInput.value = longText
      shortInput.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()
      expect(wrapper.find('[data-testid="drawer-input"]').exists()).toBe(true)
      expect(wrapper.find('[data-testid="drawer-input"]').element).toBe(shortInput)
      expect(wrapper.find('[data-testid="drawer-textarea"]').exists()).toBe(false)
      expect(document.activeElement).toBe(shortInput)
      expect(shortInput.value).toBe(longText)

      await wrapper.find('[data-testid="drawer-toggle-multiline-btn"]').trigger('click')
      await nextTick()
      await nextTick()
      const manualArea = wrapper.find('[data-testid="drawer-textarea"]').element as HTMLTextAreaElement
      expect(manualArea.value).toBe(longText)
      expect(document.activeElement).toBe(manualArea)

      // 2. Pressing Esc while focused on a button inside drawer (or outside drawer on window) MUST revert touched
      //    draft first (keeping drawer open), then close drawer on 2nd Esc; higher ChangePlanModal still takes priority.
      const applyBtn = wrapper.find('[data-testid="drawer-apply-btn"]').element as HTMLButtonElement
      applyBtn.focus()
      expect(document.activeElement).toBe(applyBtn)
      applyBtn.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
      await nextTick()
      await nextTick()
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(true)
      expect(gridEdit.activeEditor?.touched).toBe(false)
      expect(gridEdit.activeEditor?.draftValue.text).toBe('alice')
      expect(gridEdit.hasChanges(tab.id)).toBe(false)

      // Re-edit and press Esc on window (outside drawer) -> 1st Esc reverts via uiStore.closeTopModal, 2nd closes drawer
      gridEdit.updateActiveEditorValue({ mode: CellInputMode.CellInputLiteral, text: 'alice-window-esc' })
      await nextTick()
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
      await nextTick()
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(true)
      expect(gridEdit.activeEditor?.touched).toBe(false)
      expect(gridEdit.activeEditor?.draftValue.text).toBe('alice')

      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
      await nextTick()
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(false)

      // Higher modal priority: ChangePlanModal open + Escape dispatched on drawer button closes ONLY modal first
      await wrapper.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('dblclick')
      await nextTick()
      await nextTick()
      gridEdit.setExistingCell(tab.id, 0, 'val', tab.response!.rows![0]![2], {
        mode: CellInputMode.CellInputLiteral,
        text: '77',
      })
      await nextTick()
      uiStore.openChangePlanModal(tab.id)
      await flushPromises()
      const drawerApplyBtn2 = wrapper.find('[data-testid="drawer-apply-btn"]').element as HTMLButtonElement
      drawerApplyBtn2.focus()
      drawerApplyBtn2.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
      await nextTick()
      expect(uiStore.changePlanTabId).toBeNull()
      expect(wrapper.find('[data-testid="cell-editor-drawer"]').exists()).toBe(true)

      // 3. Opening ValueInspector via Space, context menu, and footer button on SAME cell MUST preserve touched drawer text
      await wrapper.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('dblclick')
      await nextTick()
      await nextTick()
      const nameIn = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      nameIn.value = 'alice-space-modal'
      nameIn.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()

      await wrapper.find('[data-testid="data-grid-root"]').trigger('keydown', { key: ' ' })
      await nextTick()
      expect(gridEdit.activeEditor?.surface).toBe('modal')
      expect(document.body.querySelector<HTMLTextAreaElement>('[data-testid="value-inspector-editor"]')!.value).toBe(
        'alice-space-modal',
      )
      gridEdit.closeCellEditor(tab.id)
      await nextTick()
      await nextTick()

      // Via context menu "大窗编辑全文 (Space)"
      const nameIn2 = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      nameIn2.value = 'alice-ctx-modal'
      nameIn2.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()
      await wrapper.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('contextmenu')
      await nextTick()
      const ctxModalBtn = Array.from(
        document.body.querySelectorAll<HTMLButtonElement>('[data-testid="grid-cell-context-menu"] button'),
      ).find((b) => b.textContent?.includes('大窗编辑全文'))
      expect(ctxModalBtn).toBeDefined()
      ctxModalBtn!.click()
      await nextTick()
      expect(gridEdit.activeEditor?.surface).toBe('modal')
      expect(document.body.querySelector<HTMLTextAreaElement>('[data-testid="value-inspector-editor"]')!.value).toBe(
        'alice-ctx-modal',
      )
      gridEdit.closeCellEditor(tab.id)
      await nextTick()
      await nextTick()

      // Via bottom status bar "查看全文" button
      const nameIn3 = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      nameIn3.value = 'alice-footer-modal'
      nameIn3.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()
      const footerInspectBtn = wrapper.findAll('button').find((b) => b.text().includes('查看全文'))
      expect(footerInspectBtn).toBeDefined()
      await footerInspectBtn!.trigger('click')
      await nextTick()
      expect(gridEdit.activeEditor?.surface).toBe('modal')
      expect(document.body.querySelector<HTMLTextAreaElement>('[data-testid="value-inspector-editor"]')!.value).toBe(
        'alice-footer-modal',
      )
      gridEdit.closeCellEditor(tab.id)
      await nextTick()
      await nextTick()

      // 4. Clicking [+ 新增行] while drawer has touched text MUST commit that cell before adding & focusing the insert row
      const nameIn4 = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      nameIn4.value = 'alice-before-add-row'
      nameIn4.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()
      expect(gridEdit.activeEditor?.touched).toBe(true)

      await wrapper.find('[data-testid="browse-add-row-btn"]').trigger('click')
      await nextTick()
      await nextTick()
      expect(gridEdit.getDraft(tab.id)?.updates[0]?.name?.text).toBe('alice-before-add-row')
      expect(gridEdit.getDraft(tab.id)?.inserts).toHaveLength(1)
      expect(gridEdit.activeEditor?.isInsertRow).toBe(true)

      // 5. Switching drawer -> popover when anchor cell is outside viewport MUST preserve unapplied touched text
      //    (falling back to modal editor instead of letting CellPopoverEditor close & discard it)
      await wrapper.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('dblclick')
      await nextTick()
      await nextTick()
      const nameIn5 = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      nameIn5.value = 'alice-offscreen-keep'
      nameIn5.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()

      const scrollEl = wrapper.find('[data-testid="data-grid-root"] > div').element as HTMLElement
      const anchorCellEl = wrapper.find('[data-row-key="row-1"][data-cell-col="1"]').element as HTMLElement
      const scrollRectSpy = vi.spyOn(scrollEl, 'getBoundingClientRect').mockReturnValue({
        top: 0,
        bottom: 300,
        left: 0,
        right: 600,
        width: 600,
        height: 300,
        x: 0,
        y: 0,
        toJSON: () => ({}),
      } as DOMRect)
      const cellRectSpy = vi.spyOn(anchorCellEl, 'getBoundingClientRect').mockReturnValue({
        top: -200,
        bottom: -160,
        left: 0,
        right: 120,
        width: 120,
        height: 40,
        x: 0,
        y: -200,
        toJSON: () => ({}),
      } as DOMRect)

      settings.setGridEditSurface('popover')
      await flushPromises()
      await nextTick()

      expect(gridEdit.activeEditor).not.toBeNull()
      expect(gridEdit.activeEditor?.surface).toBe('modal')
      expect(gridEdit.activeEditor?.draftValue.text).toBe('alice-offscreen-keep')
      expect(document.body.querySelector<HTMLTextAreaElement>('[data-testid="value-inspector-editor"]')!.value).toBe(
        'alice-offscreen-keep',
      )

      scrollRectSpy.mockRestore()
      cellRectSpy.mockRestore()
      gridEdit.closeCellEditor(tab.id)
      await nextTick()

      // Popover mode + Add Row preserves touched popover across mousedown (data-preserve-cell-editor) and commits before insert
      await wrapper.find('[data-row-key="row-2"][data-cell-col="1"]').trigger('dblclick')
      await nextTick()
      await nextTick()
      const popInput = document.body.querySelector<HTMLInputElement>('[data-testid="popover-input"]')!
      expect(popInput).not.toBeNull()
      popInput.value = 'bob-popover-add-row'
      popInput.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()

      const addRowBtn = wrapper.find('[data-testid="browse-add-row-btn"]')
      addRowBtn.element.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))
      await nextTick()
      expect(gridEdit.activeEditor?.touched).toBe(true)
      await addRowBtn.trigger('click')
      await nextTick()
      await nextTick()
      expect(gridEdit.getDraft(tab.id)?.updates[1]?.name?.text).toBe('bob-popover-add-row')
      expect(gridEdit.getDraft(tab.id)?.inserts).toHaveLength(2)

      // Inactive tab with touched drawer buffer switching drawer -> popover commits cleanly to draft instead of popping over active tab
      gridEdit.closeCellEditor(tab.id)
      settings.setGridEditSurface('drawer')
      await nextTick()
      await nextTick()
      await wrapper.find('[data-row-key="row-2"][data-cell-col="2"]').trigger('dblclick')
      await nextTick()
      await nextTick()
      await wrapper.find('[data-testid="drawer-mode-literal-btn"]').trigger('click')
      await nextTick()
      const valIn = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      valIn.value = '222'
      valIn.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()

      activeBrowseRef.value = false
      await nextTick()
      settings.setGridEditSurface('popover')
      await nextTick()
      await nextTick()
      expect(gridEdit.activeEditor).toBeNull()
      expect(gridEdit.getDraft(tab.id)?.updates[1]?.val?.text).toBe('222')
    } finally {
      wrapper.unmount()
    }
  })

  it('commits outgoing drawer edits on workspace.setActiveTab (while still closing popover/modal) and preserves unrelated touched drawer input during toolbar Undo/Redo', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const settings = useSettingsStore()

    settings.setGridEditSurface('drawer')
    connStore.connections = [makeConn({ id: 'c-drawer-r2', envColor: 'green' })]
    connStore.activeMap['c-drawer-r2'] = makeConnectResult({ connectionId: 'c-drawer-r2' })

    vi.spyOn(api, 'browseTable').mockResolvedValue(makeBrowseResp())
    vi.spyOn(api, 'getTableDetail').mockResolvedValue(makeTableDetail())
    vi.spyOn(api, 'openTabSession').mockResolvedValue({
      tabId: 'q-switch-target',
      connectionId: 'c-drawer-r2',
      currentDb: 'app_db',
      currentDbKnown: true,
      currentSchema: 'public',
      currentSchemaKnown: true,
      sessionState: SessionState.SessionAliveIdle,
      sessionEpoch: 1,
      serverConnId: 'srv-2',
      readOnly: false,
    })
    vi.spyOn(api, 'listHistory').mockResolvedValue([])
    vi.spyOn(api, 'listSchemaInfos').mockResolvedValue([{ name: 'public' }])
    vi.spyOn(api, 'fetchCompletionCatalog').mockResolvedValue({ database: 'app_db', schema: 'public', tables: {} })

    const browseTab = await wsStore.openTableBrowse('c-drawer-r2', 'app_db', 'public', 'users')
    const queryTab = await wsStore.openQueryTab('c-drawer-r2', 'app_db', 'public', 'SELECT 1', 'SQL 2')
    expect(queryTab).not.toBeNull()
    wsStore.setActiveTab(browseTab.id)

    const wrapper = mount(
      {
        components: { TableBrowseView },
        setup: () => ({ browseTab, wsStore }),
        template: '<div class="flex flex-col h-[600px]"><TableBrowseView :tab="browseTab" :active="wsStore.activeTabId === browseTab.id" /></div>',
      },
      { attachTo: document.body },
    )

    try {
      await nextTick()
      await nextTick()

      // 1. Apply an edit on row-2, then start typing unapplied input on row-1 in drawer;
      //    clicking toolbar Undo (which reverts row-2 only) MUST preserve row-1's touched input!
      await wrapper.find('[data-row-key="row-2"][data-cell-col="1"]').trigger('dblclick')
      await nextTick()
      await nextTick()
      const row2Input = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      row2Input.value = 'bob-applied'
      row2Input.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()
      await wrapper.find('[data-testid="drawer-apply-btn"]').trigger('click')
      await nextTick()
      await nextTick()
      expect(gridEdit.getDraft(browseTab.id)?.updates[1]?.name?.text).toBe('bob-applied')

      await wrapper.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('dblclick')
      await nextTick()
      await nextTick()
      const row1Input = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      row1Input.value = 'alice-in-progress'
      row1Input.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()
      expect(gridEdit.activeEditor?.touched).toBe(true)

      // Click toolbar Undo button -> reverts row-2 ONLY; row-1's touched pending input MUST survive!
      await wrapper.find('[data-testid="browse-undo-btn"]').trigger('click')
      await nextTick()
      await nextTick()
      expect(gridEdit.getDraft(browseTab.id)?.updates[1]?.name).toBeUndefined()
      expect(gridEdit.activeEditor?.rowKey).toBe('row-1')
      expect(gridEdit.activeEditor?.touched).toBe(true)
      expect(gridEdit.activeEditor?.draftValue.text).toBe('alice-in-progress')
      expect((wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement).value).toBe('alice-in-progress')

      // Redo row-2 back -> STILL preserves row-1's unrelated pending input
      expect(gridEdit.redo(browseTab.id)).toBe(true)
      await nextTick()
      await nextTick()
      expect(gridEdit.getDraft(browseTab.id)?.updates[1]?.name?.text).toBe('bob-applied')
      expect(gridEdit.activeEditor?.touched).toBe(true)
      expect(gridEdit.activeEditor?.draftValue.text).toBe('alice-in-progress')

      // 2. Switching tabs through workspace.setActiveTab MUST commit outgoing touched drawer input as a local draft!
      wsStore.setActiveTab(queryTab!.id)
      await nextTick()
      await nextTick()
      expect(wsStore.activeTabId).toBe(queryTab!.id)
      expect(gridEdit.activeEditor).toBeNull()
      expect(gridEdit.getDraft(browseTab.id)?.updates[0]?.name?.text).toBe('alice-in-progress')

      // 3. Switch back via setActiveTab -> drawer re-syncs to 'alice-in-progress' (untouched);
      //    Undo on row-1 (now affecting the selected cell) MUST immediately reseed drawer back to 'alice'
      wsStore.setActiveTab(browseTab.id)
      await nextTick()
      await nextTick()
      expect((wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement).value).toBe('alice-in-progress')
      expect(gridEdit.activeEditor?.touched).toBe(false)

      await wrapper.find('[data-testid="browse-undo-btn"]').trigger('click')
      await nextTick()
      await nextTick()
      expect((wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement).value).toBe('alice')

      // Redo row-1 back to 'alice-in-progress', type further pending text, then Undo row-1 itself ->
      // because row-1's own underlying draft changed, drawer reseeds to 'alice'
      expect(gridEdit.redo(browseTab.id)).toBe(true)
      await nextTick()
      await nextTick()
      const row1Again = wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement
      expect(row1Again.value).toBe('alice-in-progress')
      row1Again.value = 'alice-v2-pending'
      row1Again.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()
      expect(gridEdit.activeEditor?.touched).toBe(true)

      await wrapper.find('[data-testid="browse-undo-btn"]').trigger('click')
      await nextTick()
      await nextTick()
      expect((wrapper.find('[data-testid="drawer-input"]').element as HTMLInputElement).value).toBe('alice')
      expect(gridEdit.activeEditor?.touched).toBe(false)

      // 4. Popover surface still preserves existing close-without-commit behavior on setActiveTab
      settings.setGridEditSurface('popover')
      await nextTick()
      await nextTick()
      await wrapper.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('dblclick')
      await nextTick()
      await nextTick()
      const popIn = document.body.querySelector<HTMLInputElement>('[data-testid="popover-input"]')!
      popIn.value = 'alice-popover-discarded'
      popIn.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()

      wsStore.setActiveTab(queryTab!.id)
      await nextTick()
      expect(gridEdit.activeEditor).toBeNull()
      expect(gridEdit.getDraft(browseTab.id)?.updates[0]?.name).toBeUndefined()
    } finally {
      wrapper.unmount()
    }
  })

  it('commits outgoing drawer draft when openTableBrowse switches back to an earlier tab and reseeds drawer when Undo reverts a same-text SQLite explicit literal draft', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const settings = useSettingsStore()

    settings.setGridEditSurface('drawer')
    connStore.connections = [makeSqliteConn('c-sq-r3')]
    connStore.activeMap['c-sq-r3'] = makeSqliteConnectResult('c-sq-r3')

    const strictCols: ColumnMeta[] = [
      { name: 'id', databaseType: 'INTEGER', kind: ValueKind.KindInt, nullable: false, isPrimaryKey: true },
      { name: 'payload', databaseType: 'ANY', kind: ValueKind.KindInt, nullable: true },
    ]
    const strictRows: CellValue[][] = [
      [
        { kind: ValueKind.KindInt, text: '1', storageClass: 'integer' },
        { kind: ValueKind.KindInt, text: '42', storageClass: 'integer' },
      ],
    ]
    const strictDetail = makeTableDetail({
      columns: [
        { ...BASE_COLUMN_DETAILS[0], name: 'id', dataType: 'integer', columnType: 'INTEGER', ordinalPos: 1 },
        { ...BASE_COLUMN_DETAILS[2], name: 'payload', dataType: 'any', columnType: 'ANY', ordinalPos: 2 },
      ],
    })

    vi.spyOn(api, 'browseTable').mockImplementation(async (req) =>
      req.table === 'items_a' ? makeBrowseResp(strictRows, { columns: strictCols }) : makeBrowseResp(),
    )
    vi.spyOn(api, 'getTableDetail').mockImplementation(async (_connId, _db, _schema, table) =>
      table === 'items_a' ? strictDetail : makeTableDetail(),
    )

    // Tab A comes BEFORE Tab B in wsStore.tabs (matching App.vue v-for order!)
    const tabA = await wsStore.openTableBrowse('c-sq-r3', 'main', '', 'items_a')
    const tabB = await wsStore.openTableBrowse('c-sq-r3', 'main', '', 'items_b')
    wsStore.setActiveTab(tabA.id)

    const wrapper = mount(
      {
        components: { TableBrowseView },
        setup: () => ({ wsStore }),
        template: `
          <div class="flex flex-col h-[600px]">
            <div v-for="t in wsStore.tabs" :key="t.id" v-show="wsStore.activeTabId === t.id" class="flex-1 flex flex-col">
              <TableBrowseView v-if="t.kind === 'browse'" :tab="t" :active="wsStore.activeTabId === t.id" />
            </div>
          </div>
        `,
      },
      { attachTo: document.body },
    )

    try {
      await nextTick()
      await nextTick()

      const views = wrapper.findAllComponents(TableBrowseView)
      expect(views).toHaveLength(2)
      const viewA = views[0]
      const viewB = views[1]

      // 1. On Tab A (SQLite STRICT ANY cell with DB integer 42):
      //    explicitly commit literal "42" draft -> type "43" (touched) -> click toolbar Undo;
      //    even though DB seed "42" has identical mode/text as explicit draft "42", seed origin changed
      //    (draft -> DB) so drawer MUST resync to "42" with touched === false!
      await viewA.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('dblclick')
      await nextTick()
      await nextTick()
      await viewA.find('[data-testid="drawer-mode-literal-btn"]').trigger('click')
      await nextTick()
      await viewA.find('[data-testid="drawer-apply-btn"]').trigger('click')
      await nextTick()
      await nextTick()
      expect(gridEdit.getDraft(tabA.id)?.updates[0]?.payload).toEqual({
        mode: CellInputMode.CellInputLiteral,
        text: '42',
      })
      expect(gridEdit.activeEditor?.initialSeedFromDraft).toBe(true)

      const aInput = viewA.find('[data-testid="drawer-input"]').element as HTMLInputElement
      aInput.value = '43'
      aInput.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()
      expect(gridEdit.activeEditor?.touched).toBe(true)

      await viewA.find('[data-testid="browse-undo-btn"]').trigger('click')
      await nextTick()
      await nextTick()
      expect(gridEdit.getDraft(tabA.id)?.updates[0]?.payload).toBeUndefined()
      expect(gridEdit.activeEditor?.touched).toBe(false)
      expect(gridEdit.activeEditor?.initialSeedFromDraft).toBe(false)
      expect((viewA.find('[data-testid="drawer-input"]').element as HTMLInputElement).value).toBe('42')

      // 2. Switch to Tab B (later in v-for), type unapplied drawer input on Tab B, then reopen EARLIER Tab A
      //    via openTableBrowse -> Tab B's touched drawer input MUST be committed before Tab A syncs its drawer!
      wsStore.setActiveTab(tabB.id)
      await nextTick()
      await nextTick()
      await viewB.find('[data-row-key="row-1"][data-cell-col="1"]').trigger('dblclick')
      await nextTick()
      await nextTick()
      const bInput = viewB.find('[data-testid="drawer-input"]').element as HTMLInputElement
      bInput.value = 'alice-saved-before-reopen-a'
      bInput.dispatchEvent(new Event('input', { bubbles: true }))
      await nextTick()
      expect(gridEdit.activeEditor?.tabId).toBe(tabB.id)
      expect(gridEdit.activeEditor?.touched).toBe(true)

      await wsStore.openTableBrowse('c-sq-r3', 'main', '', 'items_a')
      await nextTick()
      await nextTick()
      expect(wsStore.activeTabId).toBe(tabA.id)
      expect(gridEdit.getDraft(tabB.id)?.updates[0]?.name?.text).toBe('alice-saved-before-reopen-a')
      expect(gridEdit.activeEditor?.tabId).toBe(tabA.id)
    } finally {
      wrapper.unmount()
    }
  })
})




