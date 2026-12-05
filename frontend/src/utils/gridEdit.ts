import {
  CellInputMode,
  EngineType,
  RowIdentityKind,
  ValueKind,
  type CellValue,
  type ColumnDetail,
  type ColumnMeta,
  type ConnectionDTO,
  type NewCellValue,
  type OriginalCellValue,
  type TableDetail,
  type TableEditability,
} from '@/api/types'
import { t } from '@/i18n'
import { formatTablePath } from './tableMeta'

export interface TableWriteCapabilities {
  canInsert: boolean
  canMutateExisting: boolean
  detailLoaded: boolean
  lockedReason: string
  mutateLockedReason: string
  columnMap: Record<string, ColumnDetail>
}

export interface RowMutationGuard {
  canMutate: boolean
  reason: string
}

export interface CellEditGuard {
  editable: boolean
  allowNull: boolean
  allowDefault: boolean
  reason: string
  isMultiline: boolean
  isJson: boolean
}

export function existingRowKey(rowNumberOffset: number, existingRowIdx: number): string {
  return `row-${rowNumberOffset + existingRowIdx + 1}`
}

export function formatConnectionTargetSummary(
  conn: ConnectionDTO | undefined,
  database: string,
  schema: string,
  table: string,
  hasDatabases = true,
): string {
  const tablePath = formatTablePath(database, schema, table, hasDatabases)
  if (!conn) return tablePath
  if (conn.driver === EngineType.EngineSQLite) {
    const fp = conn.params.filePath || t('wb.gridEdit.unconfiguredPath')
    return `sqlite://${fp} · ${tablePath}`
  }
  const host = conn.params.host || '127.0.0.1'
  const port = conn.params.port || 0
  const endpoint = port > 0 ? `${conn.driver}://${host}:${port}` : `${conn.driver}://${host}`
  return `${endpoint} · ${tablePath}`
}

/**
 * Creates a null-prototype dictionary keyed by database column name so columns named
 * `__proto__`, `constructor`, or `toString` never collide with `Object.prototype`.
 */
export function createColDict<T>(): Record<string, T> {
  return Object.create(null) as Record<string, T>
}

/**
 * Reads an own property value from a column-keyed dictionary via `Object.getOwnPropertyDescriptor`,
 * bypassing both `Object.prototype` lookups AND Vue reactive Proxy reserved-key traps
 * (`__v_isReactive`, `__v_isReadonly`, `__v_isShallow`, `__v_raw`, `__v_skip`).
 */
export function getOwnColValue<T>(dict: Record<string, T> | undefined, key: string): T | undefined {
  if (!dict) return undefined
  return Object.getOwnPropertyDescriptor(dict, key)?.value as T | undefined
}

/**
 * Enumerates own `[colName, value]` pairs from a column-keyed dictionary (including Vue reactive proxies)
 * without triggering Vue's reserved-key `get` trap on keys like `__v_isReactive` or `__v_isShallow`.
 */
export function ownColEntries<T>(dict: Record<string, T> | undefined): [string, T][] {
  if (!dict) return []
  const out: [string, T][] = []
  for (const key of Object.keys(dict)) {
    const desc = Object.getOwnPropertyDescriptor(dict, key)
    if (desc) out.push([key, desc.value as T])
  }
  return out
}

export function buildColumnDetailMap(tableDetail: TableDetail | null | undefined): Record<string, ColumnDetail> {
  const map = createColDict<ColumnDetail>()
  for (const col of tableDetail?.columns ?? []) {
    map[col.name] = col
  }
  return map
}

export function lookupColumnDetail(
  columnMap: Record<string, ColumnDetail>,
  colName: string,
): ColumnDetail | undefined {
  const exact = getOwnColValue(columnMap, colName)
  if (exact) return exact
  const lower = colName.toLowerCase()
  for (const [k, v] of ownColEntries(columnMap)) {
    if (k.toLowerCase() === lower) return v
  }
  return undefined
}

export function findColumnIndex(columns: ColumnMeta[], colName: string): number {
  const exact = columns.findIndex((c) => c.name === colName)
  if (exact >= 0) return exact
  const lower = colName.toLowerCase()
  return columns.findIndex((c) => c.name.toLowerCase() === lower)
}

/**
 * Returns a concise display label for a non-insertable column on a draft insert row
 * without assuming every non-insertable column is a generated column (e.g. BLOB columns).
 */
export function getNonInsertableCellLabel(colDetail?: ColumnDetail): string {
  if (colDetail?.generatedKind) return t('wb.gridEdit.labelGenerated')
  if (colDetail?.identityKind === 'always') return t('wb.gridEdit.labelIdentity')
  return t('wb.gridEdit.labelReadOnly')
}

export function getNonInsertableCellReason(colDetail?: ColumnDetail): string {
  if (colDetail?.readOnlyReason) return colDetail.readOnlyReason
  if (colDetail?.generatedKind) return t('wb.gridEdit.reasonGeneratedInsert')
  if (colDetail?.identityKind === 'always') return t('wb.gridEdit.reasonIdentityAlwaysInsert')
  return t('wb.gridEdit.reasonNotInsertable')
}

/**
 * Computes table-level write gates strictly from backend-authoritative TableEditability,
 * TableDetail column metadata, connection readOnly flags, and transient/terminal locks.
 */
export function getTableWriteCapabilities(
  editability: TableEditability | null | undefined,
  tableDetail: TableDetail | null | undefined,
  connReadOnly: boolean,
  detailError = '',
  extraLockReason = '',
): TableWriteCapabilities {
  const columnMap = buildColumnDetailMap(tableDetail)
  const effectiveEditability = editability ?? tableDetail?.editability ?? null
  const detailLoaded = Boolean(tableDetail && (tableDetail.columns?.length ?? 0) > 0)

  if (extraLockReason) {
    return {
      canInsert: false,
      canMutateExisting: false,
      detailLoaded,
      lockedReason: extraLockReason,
      mutateLockedReason: extraLockReason,
      columnMap,
    }
  }

  if (detailError) {
    const reason = t('wb.gridEdit.detailLoadFailed')
    return {
      canInsert: false,
      canMutateExisting: false,
      detailLoaded: false,
      lockedReason: reason,
      mutateLockedReason: reason,
      columnMap,
    }
  }

  if (connReadOnly) {
    const reason = t('wb.gridEdit.connReadOnly')
    return {
      canInsert: false,
      canMutateExisting: false,
      detailLoaded,
      lockedReason: reason,
      mutateLockedReason: reason,
      columnMap,
    }
  }

  if (!effectiveEditability) {
    const reason = t('wb.gridEdit.loadingEditability')
    return {
      canInsert: false,
      canMutateExisting: false,
      detailLoaded,
      lockedReason: reason,
      mutateLockedReason: reason,
      columnMap,
    }
  }

  const reasonsText = (effectiveEditability.reasons ?? []).filter(Boolean).join(t('wb.common.reasonSep'))

  if (!effectiveEditability.canWrite) {
    const reason = reasonsText || t('wb.gridEdit.objectNotWritable')
    return {
      canInsert: false,
      canMutateExisting: false,
      detailLoaded,
      lockedReason: reason,
      mutateLockedReason: reason,
      columnMap,
    }
  }

  if (!effectiveEditability.batchTransactional) {
    const reason = reasonsText || t('wb.gridEdit.nonTransactionalEngine')
    return {
      canInsert: false,
      canMutateExisting: false,
      detailLoaded,
      lockedReason: reason,
      mutateLockedReason: reason,
      columnMap,
    }
  }

  if (!detailLoaded) {
    const reason = t('wb.gridEdit.loadingColumnMeta')
    return {
      canInsert: false,
      canMutateExisting: false,
      detailLoaded: false,
      lockedReason: reason,
      mutateLockedReason: reason,
      columnMap,
    }
  }

  const hasStableIdentity =
    effectiveEditability.rowIdentity !== RowIdentityKind.RowIdentityNone &&
    (effectiveEditability.keyColumns?.length ?? 0) > 0

  return {
    canInsert: true,
    canMutateExisting: hasStableIdentity,
    detailLoaded: true,
    lockedReason: '',
    mutateLockedReason: hasStableIdentity
      ? ''
      : reasonsText || t('wb.gridEdit.noStableIdentity'),
    columnMap,
  }
}

/**
 * Checks whether one specific existing row can be updated or deleted safely
 * (all editability.keyColumns present and neither NULL, truncated, nor binary).
 */
export function getRowMutationGuard(
  row: CellValue[] | null | undefined,
  columns: ColumnMeta[],
  editability: TableEditability | null | undefined,
  caps: TableWriteCapabilities,
): RowMutationGuard {
  if (!caps.canMutateExisting) {
    return {
      canMutate: false,
      reason: caps.mutateLockedReason || caps.lockedReason || t('wb.gridEdit.cannotMutateExisting'),
    }
  }
  if (!row) {
    return { canMutate: false, reason: t('wb.gridEdit.rowUnavailable') }
  }
  const keyColumns = editability?.keyColumns ?? []
  if (keyColumns.length === 0) {
    return { canMutate: false, reason: t('wb.gridEdit.missingKeyColumns') }
  }
  for (const keyCol of keyColumns) {
    const idx = findColumnIndex(columns, keyCol)
    if (idx < 0) {
      return { canMutate: false, reason: t('wb.gridEdit.keyColMissingInResult', { col: keyCol }) }
    }
    const cell = row[idx]
    if (!cell || cell.kind === ValueKind.KindNull) {
      return { canMutate: false, reason: t('wb.gridEdit.keyColNull', { col: keyCol }) }
    }
    if (cell.truncated) {
      return { canMutate: false, reason: t('wb.gridEdit.keyColTruncated', { col: keyCol }) }
    }
    if (cell.kind === ValueKind.KindBinary) {
      return { canMutate: false, reason: t('wb.gridEdit.keyColBinary', { col: keyCol }) }
    }
  }
  return { canMutate: true, reason: '' }
}

function baseSqlType(colMeta: ColumnMeta, colDetail?: ColumnDetail): string {
  const raw = colDetail?.dataType || colMeta.databaseType || ''
  return raw.replace(/\(.*$/s, '').trim()
}

export function isJsonColumn(colMeta: ColumnMeta, colDetail?: ColumnDetail): boolean {
  if (colMeta.kind === ValueKind.KindJSON) return true
  return /\bjsonb?\b/i.test(baseSqlType(colMeta, colDetail))
}

export function isBinaryColumn(colMeta: ColumnMeta, colDetail?: ColumnDetail): boolean {
  if (colMeta.kind === ValueKind.KindBinary) return true
  return /\b(blob|bytea|binary|varbinary|tinyblob|mediumblob|longblob)\b/i.test(baseSqlType(colMeta, colDetail))
}

export function isTextAreaColumn(colMeta: ColumnMeta, colDetail?: ColumnDetail): boolean {
  return /\b(text|tinytext|mediumtext|longtext|clob|xml)\b/i.test(baseSqlType(colMeta, colDetail))
}

/**
 * Computes per-cell editability and input constraints strictly from backend metadata.
 */
export function getCellEditGuard(opts: {
  colMeta: ColumnMeta
  colDetail?: ColumnDetail
  origCell?: CellValue | null
  effectiveText: string
  isInsertRow: boolean
  isRowDeleted: boolean
  caps: TableWriteCapabilities
  rowGuard: RowMutationGuard
}): CellEditGuard {
  const { colMeta, colDetail, origCell, effectiveText, isInsertRow, isRowDeleted, caps, rowGuard } = opts
  const isJson = isJsonColumn(colMeta, colDetail)
  const isBin = isBinaryColumn(colMeta, colDetail)
  const isMultiline =
    isJson || isTextAreaColumn(colMeta, colDetail) || effectiveText.includes('\n') || effectiveText.length > 120

  if (isInsertRow) {
    if (!caps.canInsert) {
      return {
        editable: false,
        allowNull: false,
        allowDefault: false,
        reason: caps.lockedReason || t('wb.gridEdit.insertDisabled'),
        isMultiline,
        isJson,
      }
    }
    if (!colDetail) {
      return {
        editable: false,
        allowNull: false,
        allowDefault: false,
        reason: t('wb.gridEdit.missingColMetaWrite'),
        isMultiline,
        isJson,
      }
    }
    if (!colDetail.insertable) {
      return {
        editable: false,
        allowNull: false,
        allowDefault: false,
        reason: getNonInsertableCellReason(colDetail),
        isMultiline,
        isJson,
      }
    }
    if (isBin) {
      return {
        editable: false,
        allowNull: false,
        allowDefault: false,
        reason: colDetail.readOnlyReason || t('wb.gridEdit.binaryInsertUnsupported'),
        isMultiline: false,
        isJson: false,
      }
    }
    return {
      editable: true,
      allowNull: Boolean(colDetail.nullable),
      allowDefault: true,
      reason: '',
      isMultiline,
      isJson,
    }
  }

  if (isRowDeleted) {
    return {
      editable: false,
      allowNull: false,
      allowDefault: false,
      reason: t('wb.gridEdit.rowMarkedDeleted'),
      isMultiline,
      isJson,
    }
  }

  if (!rowGuard.canMutate) {
    return {
      editable: false,
      allowNull: false,
      allowDefault: false,
      reason: rowGuard.reason,
      isMultiline,
      isJson,
    }
  }

  if (!colDetail) {
    return {
      editable: false,
      allowNull: false,
      allowDefault: false,
      reason: t('wb.gridEdit.missingColMetaUpdate'),
      isMultiline,
      isJson,
    }
  }

  if (!colDetail.updatable) {
    const reason =
      colDetail.readOnlyReason ||
      (colDetail.generatedKind
        ? t('wb.gridEdit.reasonGeneratedUpdate')
        : colDetail.identityKind === 'always'
          ? t('wb.gridEdit.reasonIdentityAlwaysUpdate')
          : t('wb.gridEdit.reasonNotUpdatable'))
    return { editable: false, allowNull: false, allowDefault: false, reason, isMultiline, isJson }
  }

  if (origCell?.truncated) {
    return {
      editable: false,
      allowNull: false,
      allowDefault: false,
      reason: t('wb.gridEdit.cellTruncatedUpdate'),
      isMultiline,
      isJson,
    }
  }

  if (origCell?.kind === ValueKind.KindBinary || isBin) {
    return {
      editable: false,
      allowNull: false,
      allowDefault: false,
      reason: colDetail.readOnlyReason || t('wb.gridEdit.binaryUpdateUnsupported'),
      isMultiline: false,
      isJson: false,
    }
  }

  return {
    editable: true,
    allowNull: Boolean(colDetail.nullable),
    allowDefault: false,
    reason: '',
    isMultiline,
    isJson,
  }
}

export function toOriginalCellValue(cell: CellValue | null | undefined): OriginalCellValue {
  if (!cell || cell.kind === ValueKind.KindNull) {
    return {
      kind: ValueKind.KindNull,
      storageClass: cell?.storageClass || undefined,
    }
  }
  return {
    kind: cell.kind,
    text: cell.text ?? '',
    truncated: cell.truncated ? true : undefined,
    storageClass: cell.storageClass || undefined,
  }
}

/**
 * Only folds deterministic no-ops (NULL -> NULL, or exact string equality on non-truncated,
 * non-binary cells without SQLite per-value storageClass ambiguity).
 * When orig.storageClass is present (SQLite), identical display text (e.g. integer 42 vs
 * literal text "42" in STRICT ANY) may still change storage class, so let the backend planner decide.
 */
export function isSameAsOriginalCell(orig: CellValue | null | undefined, next: NewCellValue): boolean {
  if (next.mode === CellInputMode.CellInputNull) {
    return !orig || orig.kind === ValueKind.KindNull
  }
  if (next.mode === CellInputMode.CellInputLiteral) {
    if (!orig || orig.kind === ValueKind.KindNull || orig.truncated || orig.kind === ValueKind.KindBinary) {
      return false
    }
    if (orig.storageClass) {
      return false
    }
    return (next.text ?? '') === (orig.text ?? '')
  }
  return false
}

export function findFirstWritableColIndex(columns: ColumnMeta[], caps: TableWriteCapabilities): number {
  let fallback = -1
  for (let i = 0; i < columns.length; i++) {
    const colMeta = columns[i]
    const detail = lookupColumnDetail(caps.columnMap, colMeta.name)
    if (!detail || !detail.insertable || isBinaryColumn(colMeta, detail)) continue
    if (fallback < 0) fallback = i
    if (!detail.autoIncrement && !detail.identityKind && !(detail.isPrimaryKey && detail.hasDefault)) {
      return i
    }
  }
  return fallback
}

export function newCellValueToDisplayCell(nv: NewCellValue, colMeta: ColumnMeta): CellValue {
  if (nv.mode === CellInputMode.CellInputNull) {
    return { kind: ValueKind.KindNull }
  }
  return {
    kind: colMeta.kind === ValueKind.KindNull ? ValueKind.KindString : colMeta.kind,
    text: nv.text ?? '',
  }
}
