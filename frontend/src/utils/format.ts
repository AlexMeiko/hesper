import { EngineType, ValueKind, type CellValue, type ColumnMeta } from '@/api/types'
import { t } from '@/i18n'
import { defaultPortForEngine, quoteIdent, quoteTableTarget, type TableTarget } from './tableMeta'

export function formatBytes(bytes?: number): string {
  if (bytes == null || bytes < 0) return '0 B'
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  return `${(bytes / (1024 * 1024)).toFixed(2)} MB`
}

export function formatDuration(ms: number): string {
  if (ms < 1000) return `${ms} ms`
  if (ms < 60000) return `${(ms / 1000).toFixed(2)} s`
  const mins = Math.floor(ms / 60000)
  const secs = ((ms % 60000) / 1000).toFixed(1)
  return `${mins}m ${secs}s`
}

export function isNumericKind(kind: ValueKind): boolean {
  return (
    kind === ValueKind.KindInt ||
    kind === ValueKind.KindBigInt ||
    kind === ValueKind.KindDecimal ||
    kind === ValueKind.KindFloat
  )
}

export function isEmptyStringCell(cell: CellValue | null | undefined): boolean {
  if (!cell) return false
  return cell.kind !== ValueKind.KindNull && cell.kind !== ValueKind.KindBinary && (cell.text ?? '') === ''
}

export function cellToPlainText(cell: CellValue | null | undefined): string {
  if (!cell || cell.kind === ValueKind.KindNull) return 'NULL'
  return cell.text ?? ''
}

/**
 * Estimates single-line visual pixel width of a string (distinguishing CJK/wide chars vs ASCII/monospace digits).
 * Caps inspection length so huge TEXT cells stay O(1) fast.
 */
export function estimateTextWidth(text: string, isMono = false, maxChars = 160): number {
  const sample = text.length > maxChars ? text.slice(0, maxChars) : text
  const asciiPx = isMono ? 8.3 : 7.8
  const widePx = isMono ? 13.8 : 13.4
  let px = 0
  for (let i = 0; i < sample.length; i++) {
    const code = sample.charCodeAt(i)
    if (code === 10 || code === 13) {
      px += asciiPx
    } else if (code > 0x2e7f) {
      px += widePx
    } else {
      px += asciiPx
    }
  }
  return Math.ceil(px)
}

/**
 * Computes content-aware column width by sampling visible/first rows alongside header metadata.
 * Gives high-precision BIGINT / DECIMAL generous room (up to 420px default) so numbers do not truncate prematurely.
 */
export function estimateColumnWidth(
  col: ColumnMeta,
  rows: (CellValue[] | null)[],
  colIdx: number,
  opts?: { maxSampleRows?: number; autoFit?: boolean },
): number {
  const autoFit = Boolean(opts?.autoFit)
  const sampleLimit = autoFit ? rows.length : Math.min(rows.length, opts?.maxSampleRows ?? 100)
  const isMono =
    isNumericKind(col.kind) ||
    col.kind === ValueKind.KindDateTime ||
    col.kind === ValueKind.KindBinary ||
    col.kind === ValueKind.KindJSON

  const headerNamePx = estimateTextWidth(col.name, false) + (col.isPrimaryKey ? 18 : 0) + 34
  const headerTypePx = estimateTextWidth(col.databaseType || col.kind, true) + 24
  let maxPx = Math.max(headerNamePx, headerTypePx)

  for (let r = 0; r < sampleLimit; r++) {
    const cell = rows[r]?.[colIdx]
    if (!cell || cell.kind === ValueKind.KindNull) {
      maxPx = Math.max(maxPx, 68)
      continue
    }
    let sampleText = cell.text ?? ''
    if (cell.kind === ValueKind.KindBinary) {
      sampleText = `BLOB ${formatBytes(cell.byteLength)} · ${sampleText.slice(0, 24)}`
    }
    const cellPx = estimateTextWidth(sampleText, isMono, autoFit ? 220 : 120) + 26
    if (cellPx > maxPx) {
      maxPx = cellPx
    }
  }

  if (autoFit) {
    return Math.max(72, Math.min(maxPx, 800))
  }

  switch (col.kind) {
    case ValueKind.KindBigInt:
    case ValueKind.KindDecimal:
      return Math.max(120, Math.min(maxPx, 420))
    case ValueKind.KindInt:
    case ValueKind.KindBool:
    case ValueKind.KindFloat:
      return Math.max(88, Math.min(maxPx, 200))
    case ValueKind.KindDateTime:
      return Math.max(160, Math.min(maxPx, 240))
    case ValueKind.KindBinary:
      return Math.max(150, Math.min(maxPx, 280))
    default:
      return Math.max(116, Math.min(maxPx, 320))
  }
}

export interface WhitespaceToken {
  text: string
  kind: 'text' | 'space' | 'tab' | 'newline' | 'special'
  lineBreakAfter?: boolean
}

/**
 * Splits text into safe display tokens for rendering invisible whitespace characters
 * without touching raw values or introducing v-html XSS risk.
 */
export function tokenizeWhitespace(text: string, preserveLineBreaks = false): WhitespaceToken[] {
  const tokens: WhitespaceToken[] = []
  let buf = ''

  const flush = () => {
    if (buf) {
      tokens.push({ text: buf, kind: 'text' })
      buf = ''
    }
  }

  for (let i = 0; i < text.length; i++) {
    const ch = text[i]
    if (ch === ' ') {
      flush()
      tokens.push({ text: '·', kind: 'space' })
    } else if (ch === '\u3000') {
      flush()
      tokens.push({ text: '□', kind: 'space' })
    } else if (ch === '\t') {
      flush()
      tokens.push({ text: '→', kind: 'tab' })
    } else if (ch === '\r' && text[i + 1] === '\n') {
      flush()
      tokens.push({ text: '␍↵', kind: 'newline', lineBreakAfter: preserveLineBreaks })
      i++
    } else if (ch === '\n') {
      flush()
      tokens.push({ text: '↵', kind: 'newline', lineBreakAfter: preserveLineBreaks })
    } else if (ch === '\r') {
      flush()
      tokens.push({ text: '␍', kind: 'newline', lineBreakAfter: preserveLineBreaks })
    } else if (ch === '\u00A0') {
      flush()
      tokens.push({ text: '[NBSP]', kind: 'special' })
    } else if (ch === '\u200B') {
      flush()
      tokens.push({ text: '[ZWSP]', kind: 'special' })
    } else if (ch === '\uFEFF') {
      flush()
      tokens.push({ text: '[BOM]', kind: 'special' })
    } else {
      buf += ch
    }
  }
  flush()
  return tokens
}

export interface ExportFidelitySummary {
  truncatedCount: number
  binaryPreviewCount: number
  hasNullAndEmpty: boolean
  hasTsvNormalizedWhitespace: boolean
}

/**
 * Inspects exported cells so the UI can honestly report any preview/format loss
 * (e.g. backend-truncated text, BLOB hex previews, or TSV tab/newline flattening).
 */
export function inspectExportFidelity(
  columns: ColumnMeta[],
  rows: (CellValue[] | null)[],
): ExportFidelitySummary {
  let truncatedCount = 0
  let binaryPreviewCount = 0
  let sawNull = false
  let sawEmpty = false
  let hasTsvNormalizedWhitespace = false

  for (const row of rows) {
    for (let i = 0; i < columns.length; i++) {
      const cell = row?.[i]
      if (!cell || cell.kind === ValueKind.KindNull) {
        sawNull = true
        continue
      }
      if (cell.kind === ValueKind.KindBinary) {
        binaryPreviewCount++
      } else if (cell.truncated) {
        truncatedCount++
      }
      if (isEmptyStringCell(cell)) {
        sawEmpty = true
      } else if (cell.text && /[\t\r\n]/.test(cell.text)) {
        hasTsvNormalizedWhitespace = true
      }
    }
  }

  return {
    truncatedCount,
    binaryPreviewCount,
    hasNullAndEmpty: sawNull && sawEmpty,
    hasTsvNormalizedWhitespace,
  }
}

export function formatExportCaveat(
  summary: ExportFidelitySummary,
  format: 'raw' | 'tsv' | 'csv' | 'json' | 'sql',
): string | undefined {
  const notes: string[] = []
  if (summary.truncatedCount > 0) {
    notes.push(t('wb.format.caveatTruncated', { count: summary.truncatedCount }))
  }
  if (summary.binaryPreviewCount > 0) {
    notes.push(t('wb.format.caveatBinary', { count: summary.binaryPreviewCount }))
  }
  if (format === 'tsv' && summary.hasTsvNormalizedWhitespace) {
    notes.push(t('wb.format.caveatTsvWhitespace'))
  }
  if ((format === 'tsv' || format === 'csv') && summary.hasNullAndEmpty) {
    notes.push(t('wb.format.caveatNullAndEmpty', { format: format.toUpperCase() }))
  }
  return notes.length > 0 ? notes.join(t('wb.common.reasonSep')) : undefined
}

export function rowsToTSV(columns: ColumnMeta[], rows: (CellValue[] | null)[]): string {
  const header = columns.map((c) => c.name).join('\t')
  const lines = rows.map((row) =>
    columns
      .map((_, i) => {
        const cell = row?.[i]
        if (!cell || cell.kind === ValueKind.KindNull) return ''
        return (cell.text ?? '').replace(/\t/g, ' ').replace(/\r?\n/g, ' ')
      })
      .join('\t'),
  )
  return [header, ...lines].join('\n')
}

export function rowsToCSV(columns: ColumnMeta[], rows: (CellValue[] | null)[]): string {
  const esc = (v: string) => (/[",\n\r]/.test(v) ? `"${v.replace(/"/g, '""')}"` : v)
  const header = columns.map((c) => esc(c.name)).join(',')
  const lines = rows.map((row) =>
    columns
      .map((_, i) => {
        const cell = row?.[i]
        if (!cell || cell.kind === ValueKind.KindNull) return ''
        return esc(cell.text ?? '')
      })
      .join(','),
  )
  return [header, ...lines].join('\n')
}

export function rowsToJSON(columns: ColumnMeta[], rows: (CellValue[] | null)[]): string {
  const objs = rows.map((row) => {
    const rec: Record<string, string | boolean | null> = Object.create(null)
    columns.forEach((col, i) => {
      const cell = row?.[i]
      if (!cell || cell.kind === ValueKind.KindNull) {
        rec[col.name] = null
      } else if (cell.kind === ValueKind.KindBool) {
        rec[col.name] = cell.text === 'true' || cell.text === '1'
      } else {
        // Preserve BIGINT / DECIMAL as exact JSON strings to prevent precision loss!
        rec[col.name] = cell.text ?? ''
      }
    })
    return rec
  })
  return JSON.stringify(objs, null, 2)
}

/**
 * Formats a SQL string literal safely for the target dialect:
 * - PostgreSQL / SQLite: standard SQL single-quote doubling (`'...'`).
 * - MySQL / MariaDB: when text contains no backslash (`\`) or NUL (`\0`), emits standard
 *   single-quoted `'...'` with `''` quote doubling (valid under both default mode and
 *   `NO_BACKSLASH_ESCAPES`). When text contains `\` or `\0`, encodes those code points as
 *   `CHAR(... USING utf8mb4)` (joined via `CONCAT(...)` when mixed with text segments) so zero
 *   backslashes appear inside quoted string literals and replay stores identical bytes regardless
 *   of whether `NO_BACKSLASH_ESCAPES` is enabled or disabled.
 */
export function formatSqlStringLiteral(text: string, dialect?: EngineType): string {
  const isMySQLFamily = dialect === EngineType.EngineMySQL || dialect === EngineType.EngineMariaDB
  if (!isMySQLFamily || (!text.includes('\\') && !text.includes('\0'))) {
    return `'${text.replace(/'/g, "''")}'`
  }

  const parts: string[] = []
  let literalBuf = ''
  let charCodes: number[] = []

  const flushLiteral = () => {
    if (literalBuf.length > 0) {
      parts.push(`'${literalBuf.replace(/'/g, "''")}'`)
      literalBuf = ''
    }
  }
  const flushCharCodes = () => {
    if (charCodes.length > 0) {
      parts.push(`CHAR(${charCodes.join(', ')} USING utf8mb4)`)
      charCodes = []
    }
  }

  for (let i = 0; i < text.length; i++) {
    const code = text.charCodeAt(i)
    if (code === 92 || code === 0) {
      flushLiteral()
      charCodes.push(code)
    } else {
      flushCharCodes()
      literalBuf += text[i]
    }
  }
  flushLiteral()
  flushCharCodes()

  if (parts.length === 0) return "''"
  if (parts.length === 1) return parts[0]
  return `CONCAT(${parts.join(', ')})`
}

export interface InsertSQLOptions {
  /** Per-row, per-column mask where `true` omits that column from the row's INSERT statement. */
  omitMask?: boolean[][]
  /** Per-row, per-column mask where `true` marks a user-typed draft literal that must be quoted as SQL text instead of inferred as an unquoted number/boolean from column metadata. */
  forceStringMask?: boolean[][]
}

/**
 * Generates dialect-aware INSERT SQL statements:
 * - Quotes table & column identifiers using `"` for PostgreSQL/SQLite and `` ` `` for MySQL/MariaDB.
 * - Formats NULL, numeric literals, booleans, and dialect-safe string literals faithfully
 *   (MySQL/MariaDB strings with `\` or `\0` use `NO_BACKSLASH_ESCAPES`-independent `CHAR(... USING utf8mb4)`).
 * - Omits per-row DEFAULT / generated / non-insertable columns when specified via `opts.omitMask`
 *   instead of writing placeholder cells as SQL NULL.
 * - Quotes user-typed draft literals (and SQLite `storageClass === 'text'` cells) as SQL string literals
 *   so values like `1+2` on an INTEGER column are never emitted as raw SQL expressions.
 * - Adds a clear placeholder notice when no target table name is known (e.g. arbitrary SQL query result).
 */
export function rowsToInsertSQL(
  target: TableTarget | null | undefined,
  columns: ColumnMeta[],
  rows: (CellValue[] | null)[],
  dialect?: EngineType,
  opts?: InsertSQLOptions,
): string {
  const hasRealTable = Boolean(target?.table)
  const tbl = quoteTableTarget(hasRealTable ? target : { table: 'table_name' }, dialect)
  const quotedCols = columns.map((c) => quoteIdent(c.name, dialect))

  const lines = rows.map((row, rIdx) => {
    const rowOmit = opts?.omitMask?.[rIdx]
    const rowForceString = opts?.forceStringMask?.[rIdx]
    const rowCols: string[] = []
    const rowVals: string[] = []
    for (let i = 0; i < columns.length; i++) {
      if (rowOmit?.[i]) continue
      rowCols.push(quotedCols[i])
      const cell = row?.[i]
      if (!cell || cell.kind === ValueKind.KindNull) {
        rowVals.push('NULL')
        continue
      }
      const forceQuotedText = Boolean(rowForceString?.[i]) || cell.storageClass === 'text'
      if (!forceQuotedText && isNumericKind(cell.kind) && cell.text) {
        rowVals.push(cell.text)
        continue
      }
      if (!forceQuotedText && cell.kind === ValueKind.KindBool && cell.text) {
        const lower = cell.text.toLowerCase()
        if (lower === 'true' || lower === 't' || lower === '1') {
          rowVals.push('TRUE')
          continue
        }
        if (lower === 'false' || lower === 'f' || lower === '0') {
          rowVals.push('FALSE')
          continue
        }
      }
      rowVals.push(formatSqlStringLiteral(cell.text ?? '', dialect))
    }
    if (rowCols.length === 0) {
      if (dialect === EngineType.EngineMySQL || dialect === EngineType.EngineMariaDB) {
        return `INSERT INTO ${tbl} () VALUES ();`
      }
      return `INSERT INTO ${tbl} DEFAULT VALUES;`
    }
    return `INSERT INTO ${tbl} (${rowCols.join(', ')}) VALUES (${rowVals.join(', ')});`
  })

  if (!hasRealTable) {
    return `${t('wb.format.insertSqlNoTableComment', { table: tbl })}\n${lines.join('\n')}`
  }
  return lines.join('\n')
}

export function formatHexDump(bytes: Uint8Array, maxBytes = 4096): string {
  const len = Math.min(bytes.length, maxBytes)
  const lines: string[] = []
  for (let offset = 0; offset < len; offset += 16) {
    const slice = bytes.subarray(offset, Math.min(offset + 16, len))
    const addr = offset.toString(16).padStart(8, '0')
    const hex = Array.from(slice)
      .map((b) => b.toString(16).padStart(2, '0'))
      .join(' ')
      .padEnd(16 * 3 - 1, ' ')
    const ascii = Array.from(slice)
      .map((b) => (b >= 0x20 && b <= 0x7e ? String.fromCharCode(b) : '.'))
      .join('')
    lines.push(`${addr}  ${hex}  |${ascii}|`)
  }
  if (bytes.length > maxBytes) {
    lines.push(t('wb.format.hexDumpMoreBytes', { count: bytes.length - maxBytes }))
  }
  return lines.join('\n')
}

export function envColorHex(envColor?: string): string {
  switch (envColor) {
    case 'red':
      return 'var(--env-red)'
    case 'amber':
      return 'var(--env-amber)'
    case 'green':
      return 'var(--env-green)'
    default:
      return 'var(--env-default)'
  }
}

export function envColorLabel(envColor?: string): string {
  switch (envColor) {
    case 'red':
      return t('wb.format.envProd')
    case 'amber':
      return t('wb.format.envStaging')
    case 'green':
      return t('wb.format.envDev')
    default:
      return t('wb.format.envDefault')
  }
}

export function engineLabel(driver?: string): string {
  switch (driver) {
    case 'mysql':
      return 'MySQL'
    case 'postgres':
      return 'PostgreSQL'
    case 'mariadb':
      return 'MariaDB'
    case 'sqlite':
      return 'SQLite'
    case 'oracle':
      return 'Oracle'
    default:
      return (driver || '').toUpperCase()
  }
}

export function fileBaseName(filePath?: string): string {
  const raw = (filePath || '').trim()
  if (!raw) return ''
  const parts = raw.split(/[\\/]/)
  return parts[parts.length - 1] || raw
}

export function connectionEndpointSummary(conn: {
  driver: string
  params: { host?: string; port?: number; filePath?: string; defaultDatabase?: string }
}): string {
  if (conn.driver === 'sqlite') {
    return fileBaseName(conn.params.filePath) || conn.params.filePath || t('wb.format.sqliteFile')
  }
  const host = conn.params.host || '127.0.0.1'
  const port = conn.params.port || defaultPortForEngine(conn.driver)
  if (conn.driver === 'oracle') {
    const listener = host.includes(':') && !host.startsWith('[') ? `[${host}]:${port}` : `${host}:${port}`
    return conn.params.defaultDatabase ? `${listener}/${conn.params.defaultDatabase}` : listener
  }
  return port > 0 ? `${host}:${port}` : host
}
