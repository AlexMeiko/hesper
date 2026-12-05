package transfer

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sijms/go-ora/v3/network"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

const (
	jsMaxSafeInteger int64 = 9007199254740991  //  2^53 - 1
	jsMinSafeInteger int64 = -9007199254740991 // -(2^53 - 1)

	oracleDataExportMaxRetries = 4
)

// oracleDataExportRetryDelay controls the pause between bounded ORA-01466 snapshot retries.
// Mutable in package tests for fast deterministic coverage.
var oracleDataExportRetryDelay = 750 * time.Millisecond

// DataExportPlan holds inspected single-table columns, unsupported reasons, and snapshot warnings
// for streaming CSV / JSON Array / NDJSON export.
type DataExportPlan struct {
	Dialect            dto.EngineType
	Database           string
	Schema             string
	Table              string
	Columns            []dto.ColumnDetail
	UnsupportedReasons []string
	SnapshotWarnings   []string
	CanExport          bool
}

// ExportDataOptions configures one streaming single-table CSV / JSON export on a caller-owned connection.
type ExportDataOptions struct {
	TaskID          string
	Dialect         dto.EngineType
	Database        string
	Schema          string
	Table           string
	FilePath        string
	SourceFilePath  string // Optional SQLite DB file path guarded against accidental overwrite
	Format          dto.DataFileFormat
	Columns         []string // Optional subset; empty exports all live columns
	Delimiter       string   // CSV only: ",", ";", or "\t" (default ",")
	IncludeHeader   bool     // CSV only
	IncludeBOM      bool     // CSV only
	NullToken       string   // CSV only
	LineEnding      string   // "lf" (default) | "crlf"
	PrettyJSON      bool     // json_array only
	CancelRequested *atomic.Bool
	CommitGate      func() bool // Optional atomic gate before replaceFileAtomic; false aborts as canceled
	OnProgress      func(dto.TransferProgressEvent)
}

// ValidateExportDataArgs validates request arguments independent of database inspection.
func ValidateExportDataArgs(
	dialect dto.EngineType,
	table string,
	format dto.DataFileFormat,
	columns []string,
	delimiter string,
	lineEnding string,
) ([]string, rune, bool, *dto.AppError) {
	if strings.TrimSpace(table) == "" {
		return nil, 0, false, dto.NewAppError(dto.ErrInvalidArgument, "导出表名不能为空", "")
	}
	if strings.ContainsRune(table, '\x00') {
		return nil, 0, false, dto.NewAppError(dto.ErrInvalidArgument, "导出表名包含非法空字符", "")
	}

	switch format {
	case dto.DataFormatCSV, dto.DataFormatJSONArray, dto.DataFormatNDJSON:
	default:
		return nil, 0, false, dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("不支持的导出文件格式: %q (仅支持 csv, json_array, ndjson)", format),
			string(format),
		)
	}

	comma, delimErr := parseCSVDelimiter(delimiter)
	if delimErr != nil {
		if format == dto.DataFormatCSV || delimiter != "" {
			return nil, 0, false, delimErr
		}
		comma = ','
	}

	useCRLF, eolErr := parseLineEnding(lineEnding)
	if eolErr != nil {
		return nil, 0, false, eolErr
	}

	cleanCols := make([]string, 0, len(columns))
	seenCols := make(map[string]struct{}, len(columns))
	for _, col := range columns {
		if col == "" {
			return nil, 0, false, dto.NewAppError(dto.ErrInvalidArgument, "导出列清单包含空列名", "")
		}
		if strings.ContainsRune(col, '\x00') {
			return nil, 0, false, dto.NewAppError(dto.ErrInvalidArgument, "导出列名包含非法空字符", "")
		}
		if _, dup := seenCols[col]; dup {
			return nil, 0, false, dto.NewAppError(
				dto.ErrInvalidArgument,
				fmt.Sprintf("导出列清单包含重复列名: %s", col),
				col,
			)
		}
		seenCols[col] = struct{}{}
		cleanCols = append(cleanCols, col)
	}

	_ = dialect
	return cleanCols, comma, useCRLF, nil
}

func parseCSVDelimiter(delimiter string) (rune, *dto.AppError) {
	switch delimiter {
	case "", ",":
		return ',', nil
	case ";":
		return ';', nil
	case "\t":
		return '\t', nil
	default:
		return 0, dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("不支持的 CSV 分隔符: %q (仅支持逗号、分号或制表符)", delimiter),
			delimiter,
		)
	}
}

func parseLineEnding(lineEnding string) (bool, *dto.AppError) {
	switch strings.ToLower(strings.TrimSpace(lineEnding)) {
	case "", "lf":
		return false, nil
	case "crlf":
		return true, nil
	default:
		return false, dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("不支持的换行符设置: %q (仅支持 lf 或 crlf)", lineEnding),
			lineEnding,
		)
	}
}

// InspectExportDataPlan inspects a single table's columns, exportability, and snapshot warnings
// for PreviewExportData without creating any temporary file.
func InspectExportDataPlan(
	ctx context.Context,
	conn driver.Conn,
	dialect dto.EngineType,
	db, schema, table string,
) (*DataExportPlan, error) {
	if strings.TrimSpace(table) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "导出表名不能为空", "")
	}
	if strings.ContainsRune(table, '\x00') {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "导出表名包含非法空字符", "")
	}
	if dialect == dto.EngineOracle && strings.TrimSpace(schema) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导出必须指定目标 Schema (Owner)", "")
	}
	if dialect == dto.EnginePostgres && schema == "" {
		schema = "public"
	}
	if dialect == dto.EngineSQLite && db == "" {
		db = "main"
	}

	plan := &DataExportPlan{
		Dialect:  dialect,
		Database: db,
		Schema:   schema,
		Table:    table,
	}

	var spec *driver.ExportTableSpec
	if expInsp, ok := conn.(driver.TableExportInspector); ok {
		var err error
		spec, err = expInsp.InspectTableForExport(ctx, db, schema, table)
		if err != nil {
			return nil, err
		}
		if spec == nil {
			return nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %s 不存在或无法读取导出元数据", table), table)
		}
		if spec.Table != "" {
			plan.Table = spec.Table
		}
		if spec.Database != "" {
			plan.Database = spec.Database
		}
		if spec.Schema != "" {
			plan.Schema = spec.Schema
		}
		for _, r := range spec.UnsupportedReasons {
			if strings.TrimSpace(r) != "" && !slices.Contains(plan.UnsupportedReasons, r) {
				plan.UnsupportedReasons = append(plan.UnsupportedReasons, r)
			}
		}
		if !spec.IsTransactional && spec.StorageEngine != "" {
			plan.SnapshotWarnings = append(plan.SnapshotWarnings, fmt.Sprintf(
				"目标表 %s 使用非事务存储引擎 (%s)，单连接只读快照无法保证并发写入期间的行级一致性",
				plan.Table, spec.StorageEngine,
			))
		}
		for _, w := range spec.Warnings {
			trimmed := strings.TrimSpace(w)
			if trimmed != "" && !slices.Contains(plan.SnapshotWarnings, trimmed) {
				plan.SnapshotWarnings = append(plan.SnapshotWarnings, trimmed)
			}
		}
	}

	// Prefer rich ColumnDetail metadata from MetaInspector / TableWriteInspector when available
	// (only called in preview mode where no Oracle exportTx snapshot is held).
	if metaInsp, ok := conn.(driver.MetaInspector); ok {
		if detail, err := metaInsp.GetTableDetail(ctx, plan.Database, plan.Schema, plan.Table); err == nil && detail != nil && len(detail.Columns) > 0 {
			plan.Columns = append([]dto.ColumnDetail(nil), detail.Columns...)
		} else if spec == nil && err != nil {
			return nil, err
		}
	}
	if len(plan.Columns) == 0 {
		if writeInsp, ok := conn.(driver.TableWriteInspector); ok {
			ws, err := writeInsp.InspectWriteSchema(ctx, driver.WriteTarget{
				Database: plan.Database,
				Schema:   plan.Schema,
				Table:    plan.Table,
			}, true)
			if err == nil && len(ws.Columns) > 0 {
				cols := make([]dto.ColumnDetail, len(ws.Columns))
				for i, wc := range ws.Columns {
					cols[i] = wc.Detail
				}
				plan.Columns = cols
			} else if spec == nil && err != nil {
				return nil, err
			}
		}
	}
	if len(plan.Columns) == 0 && spec != nil {
		plan.Columns = exportSpecToColumnDetails(spec.Columns)
	}
	if spec == nil && len(plan.Columns) == 0 {
		return nil, dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持流式数据导出元数据探测", string(dialect))
	}

	if len(plan.Columns) == 0 && len(plan.UnsupportedReasons) == 0 {
		plan.UnsupportedReasons = append(plan.UnsupportedReasons, fmt.Sprintf("表 %s 不包含可导出的列", plan.Table))
	}
	plan.CanExport = len(plan.UnsupportedReasons) == 0 && len(plan.Columns) > 0
	return plan, nil
}

func exportSpecToColumnDetails(cols []driver.ExportColumnSpec) []dto.ColumnDetail {
	out := make([]dto.ColumnDetail, len(cols))
	for i, c := range cols {
		genKind := ""
		if c.IsGenerated {
			genKind = "generated"
		}
		dataType := c.DatabaseType
		if dataType == "" {
			dataType = string(c.Kind)
		}
		insertable := !c.IsGenerated && !strings.EqualFold(c.IdentityKind, "always")
		out[i] = dto.ColumnDetail{
			Name:          c.Name,
			DataType:      dataType,
			ColumnType:    dataType,
			Nullable:      true,
			AutoIncrement: c.AutoIncrement,
			GeneratedKind: genKind,
			IdentityKind:  c.IdentityKind,
			Insertable:    insertable,
			Updatable:     insertable,
			OrdinalPos:    i + 1,
		}
	}
	return out
}

// ExportTableData streams a single table into CSV, JSON Array, or NDJSON under a single-connection
// read-consistent snapshot, using per-row blob capture and atomic unique temp-file replacement.
func ExportTableData(ctx context.Context, conn driver.Conn, opts ExportDataOptions) (dto.TransferResult, error) {
	start := time.Now()
	result := dto.TransferResult{
		TaskID:   opts.TaskID,
		Kind:     dto.TransferKindExportData,
		FilePath: opts.FilePath,
		Format:   opts.Format,
	}

	isCanceled := func() bool {
		if opts.CancelRequested != nil && opts.CancelRequested.Load() {
			return true
		}
		return ctx.Err() != nil
	}

	cleanCols, comma, useCRLF, argErr := ValidateExportDataArgs(
		opts.Dialect, opts.Table, opts.Format, opts.Columns, opts.Delimiter, opts.LineEnding,
	)
	if argErr != nil {
		return result, argErr
	}
	if strings.TrimSpace(opts.FilePath) == "" {
		return result, dto.NewAppError(dto.ErrInvalidArgument, "导出目标文件路径不能为空", "")
	}
	if opts.Dialect == dto.EngineSQLite && strings.TrimSpace(opts.SourceFilePath) != "" &&
		sameFilePathIdentity(opts.SourceFilePath, opts.FilePath) {
		return result, dto.NewAppError(dto.ErrInvalidArgument, "导出目标文件路径不能与源 SQLite 数据库文件相同，避免覆盖源库", opts.FilePath)
	}

	qExec, hasQueryExec := conn.(driver.QueryExecutor)
	rowStreamer, hasRowStreamer := conn.(driver.TableExportRowStreamer)
	snapStarter, hasSnapStarter := conn.(driver.ExportSnapshotStarter)
	if !hasQueryExec && !(hasRowStreamer && hasSnapStarter) {
		return result, dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持流式数据导出查询", string(opts.Dialect))
	}

	dialect := opts.Dialect
	db := opts.Database
	schema := opts.Schema
	if dialect == dto.EngineOracle && strings.TrimSpace(schema) == "" {
		return result, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导出必须指定目标 Schema (Owner)", "")
	}
	if dialect == dto.EnginePostgres && schema == "" {
		schema = "public"
	}
	if dialect == dto.EngineSQLite && db == "" {
		db = "main"
	}

	// Open single-connection read-consistent snapshot, validate live columns, and open row stream.
	// On Oracle, wrap snapshot + metadata inspect + stream open in a bounded ORA-01466 retry loop
	// before creating any temporary file or emitting any rows.
	var (
		cleanupSnapshot  func()
		spec             *driver.ExportTableSpec
		selectedCols     []driver.ExportColumnSpec
		selectedColNames []string
		stream           driver.RowStream
		openErr          error
	)

	maxAttempts := 1
	if dialect == dto.EngineOracle {
		maxAttempts = oracleDataExportMaxRetries + 1
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if isCanceled() {
			result.Status = dto.TransferStatusCanceled
			result.DurationMs = time.Since(start).Milliseconds()
			return result, nil
		}

		var curCleanup func()
		if hasSnapStarter {
			curCleanup, openErr = snapStarter.BeginExportSnapshot(ctx)
		} else {
			curCleanup, openErr = beginExportSnapshot(ctx, qExec, dialect)
		}
		if openErr != nil {
			if dialect == dto.EngineOracle && isOracleTableDefChangedError(openErr) && attempt+1 < maxAttempts && !isCanceled() {
				if waitErr := waitOracleDataExportRetry(ctx); waitErr != nil {
					result.Status = dto.TransferStatusCanceled
					result.DurationMs = time.Since(start).Milliseconds()
					return result, nil
				}
				continue
			}
			if isCanceled() {
				result.Status = dto.TransferStatusCanceled
				result.DurationMs = time.Since(start).Milliseconds()
				return result, nil
			}
			return result, wrapDriverErr(conn, openErr, "开启导出只读一致快照失败")
		}

		releaseAttempt := func() {
			if curCleanup != nil {
				curCleanup()
				curCleanup = nil
			}
		}

		if dialect == dto.EnginePostgres {
			if lockErr := lockPGExportTablesAccessShare(ctx, qExec, schema, []string{opts.Table}); lockErr != nil {
				releaseAttempt()
				if isCanceled() {
					result.Status = dto.TransferStatusCanceled
					result.DurationMs = time.Since(start).Milliseconds()
					return result, nil
				}
				return result, wrapDriverErr(conn, lockErr, "锁定 PostgreSQL 导出表只读快照失败")
			}
		}

		curSpec, inspErr := inspectLiveTableForDataExport(ctx, conn, dialect, db, schema, opts.Table)
		if inspErr != nil {
			releaseAttempt()
			if dialect == dto.EngineOracle && isOracleTableDefChangedError(inspErr) && attempt+1 < maxAttempts && !isCanceled() {
				if waitErr := waitOracleDataExportRetry(ctx); waitErr != nil {
					result.Status = dto.TransferStatusCanceled
					result.DurationMs = time.Since(start).Milliseconds()
					return result, nil
				}
				continue
			}
			if isCanceled() {
				result.Status = dto.TransferStatusCanceled
				result.DurationMs = time.Since(start).Milliseconds()
				return result, nil
			}
			return result, wrapDriverErr(conn, inspErr, "检查导出表结构失败")
		}

		if len(curSpec.UnsupportedReasons) > 0 {
			releaseAttempt()
			return result, dto.NewAppError(
				dto.ErrUnsupported,
				fmt.Sprintf("表 %s 包含不支持流式数据导出的结构，已取消导出 (未生成文件)", curSpec.Table),
				strings.Join(curSpec.UnsupportedReasons, "; "),
			)
		}

		selCols, selNames, colErr := resolveExportDataColumns(curSpec, cleanCols)
		if colErr != nil {
			releaseAttempt()
			return result, colErr
		}

		var curStream driver.RowStream
		var stErr error
		if hasRowStreamer {
			curStream, stErr = rowStreamer.StreamTableForExport(ctx, curSpec.Database, curSpec.Schema, curSpec.Table, selNames)
		} else {
			quotedCols := make([]string, len(selNames))
			for i, name := range selNames {
				quotedCols[i] = QuoteIdent(dialect, name)
			}
			readTbl := QualifyTable(dialect, curSpec.Database, curSpec.Schema, curSpec.Table)
			selectSQL := fmt.Sprintf("SELECT %s FROM %s", strings.Join(quotedCols, ", "), readTbl)
			curStream, stErr = qExec.Query(ctx, driver.BoundStatement{SQL: selectSQL})
		}
		if stErr != nil {
			releaseAttempt()
			if dialect == dto.EngineOracle && isOracleTableDefChangedError(stErr) && attempt+1 < maxAttempts && !isCanceled() {
				if waitErr := waitOracleDataExportRetry(ctx); waitErr != nil {
					result.Status = dto.TransferStatusCanceled
					result.DurationMs = time.Since(start).Milliseconds()
					return result, nil
				}
				continue
			}
			if isCanceled() {
				result.Status = dto.TransferStatusCanceled
				result.DurationMs = time.Since(start).Milliseconds()
				return result, nil
			}
			return result, wrapDriverErr(conn, stErr, fmt.Sprintf("读取表 %s 数据失败", curSpec.Table))
		}

		cleanupSnapshot = curCleanup
		spec = curSpec
		selectedCols = selCols
		selectedColNames = selNames
		stream = curStream
		break
	}

	if cleanupSnapshot != nil {
		defer cleanupSnapshot()
	}
	if stream == nil || spec == nil {
		return result, dto.NewAppError(dto.ErrInternal, "初始化数据导出流失败", "")
	}
	streamClosed := false
	closeStream := func() error {
		if streamClosed {
			return nil
		}
		streamClosed = true
		return stream.Close()
	}
	defer func() { _ = closeStream() }()

	if !spec.IsTransactional && spec.StorageEngine != "" {
		result.SnapshotWarnings = append(result.SnapshotWarnings, fmt.Sprintf(
			"目标表 %s 使用非事务存储引擎 (%s)，单连接只读快照无法保证并发写入期间的行级一致性",
			spec.Table, spec.StorageEngine,
		))
	}
	for _, w := range spec.Warnings {
		trimmed := strings.TrimSpace(w)
		if trimmed != "" && !slices.Contains(result.SnapshotWarnings, trimmed) {
			result.SnapshotWarnings = append(result.SnapshotWarnings, trimmed)
		}
	}

	if isCanceled() {
		result.Status = dto.TransferStatusCanceled
		result.DurationMs = time.Since(start).Milliseconds()
		return result, nil
	}

	// Enrich stream column metadata with inspected column types and names.
	streamCols := enrichExportStreamCols(stream.Columns(), selectedCols)

	// Verify target directory exists and create unique temp file in destination directory
	// so atomic replacement never crosses filesystem boundaries.
	targetDir := filepath.Dir(opts.FilePath)
	if info, statErr := os.Stat(targetDir); statErr != nil || !info.IsDir() {
		return result, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("导出目标目录不存在: %s", targetDir), "")
	}
	tmpFile, err := os.CreateTemp(targetDir, ".hesper-export-*.tmp")
	if err != nil {
		return result, dto.NewAppError(dto.ErrInternal, "无法在目标目录创建临时导出文件", err.Error())
	}
	tmpPath := tmpFile.Name()
	committedFile := false
	defer func() {
		if !committedFile {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	cw := &countingWriter{w: tmpFile}
	bw := bufio.NewWriterSize(cw, 256*1024)
	var rowsExported int64

	var lastEmit time.Time
	emitProgress := func(status dto.TransferStatus, completedTables int, force bool) {
		if opts.OnProgress == nil {
			return
		}
		now := time.Now()
		if !force && !lastEmit.IsZero() && now.Sub(lastEmit) < 100*time.Millisecond {
			return
		}
		lastEmit = now
		opts.OnProgress(dto.TransferProgressEvent{
			TaskID:          opts.TaskID,
			Kind:            dto.TransferKindExportData,
			Status:          status,
			CurrentObject:   spec.Table,
			CompletedTables: completedTables,
			TotalTables:     1,
			RowsProcessed:   rowsExported,
			BytesProcessed:  cw.written.Load() + int64(bw.Buffered()),
		})
	}
	emitProgress(dto.TransferStatusRunning, 0, true)

	eol := "\n"
	if useCRLF {
		eol = "\r\n"
	}

	var csvWriter *csv.Writer
	var csvRecord []string
	var jsonKeys [][]byte
	var rowBuf bytes.Buffer

	switch opts.Format {
	case dto.DataFormatCSV:
		if opts.IncludeBOM {
			if _, wErr := bw.Write([]byte{0xEF, 0xBB, 0xBF}); wErr != nil {
				return result, dto.NewAppError(dto.ErrInternal, "写入 UTF-8 BOM 失败", wErr.Error())
			}
		}
		csvWriter = csv.NewWriter(bw)
		csvWriter.Comma = comma
		csvWriter.UseCRLF = useCRLF
		if opts.IncludeHeader {
			if wErr := csvWriter.Write(selectedColNames); wErr != nil {
				return result, dto.NewAppError(dto.ErrInternal, "写入 CSV 表头失败", wErr.Error())
			}
		}
		csvRecord = make([]string, len(selectedCols))

	case dto.DataFormatJSONArray, dto.DataFormatNDJSON:
		jsonKeys = make([][]byte, len(selectedColNames))
		for i, name := range selectedColNames {
			kBytes, mErr := json.Marshal(name)
			if mErr != nil {
				return result, dto.NewAppError(dto.ErrInternal, fmt.Sprintf("编码 JSON 列名 %q 失败", name), mErr.Error())
			}
			jsonKeys[i] = kBytes
		}
		if opts.Format == dto.DataFormatJSONArray {
			if _, wErr := bw.WriteString("["); wErr != nil {
				return result, dto.NewAppError(dto.ErrInternal, "写入 JSON 数组开头失败", wErr.Error())
			}
		}
	}

	for {
		if isCanceled() {
			result.Status = dto.TransferStatusCanceled
			result.DurationMs = time.Since(start).Milliseconds()
			return result, nil
		}

		rowBlobs := make(map[string][]byte)
		blobSeq := 0
		captureBlob := func(_, _ string, data []byte) string {
			blobSeq++
			ref := "b" + strconv.Itoa(blobSeq)
			cp := make([]byte, len(data))
			copy(cp, data)
			rowBlobs[ref] = cp
			return ref
		}

		row, ok, nextErr := stream.Next(captureBlob)
		if nextErr != nil {
			if isCanceled() {
				result.Status = dto.TransferStatusCanceled
				result.DurationMs = time.Since(start).Milliseconds()
				return result, nil
			}
			return result, wrapDriverErr(conn, nextErr, fmt.Sprintf("流式读取表 %s 第 %d 行失败", spec.Table, rowsExported+1))
		}
		if !ok {
			break
		}
		if len(row) < len(selectedCols) {
			return result, dto.NewAppError(
				dto.ErrInternal,
				fmt.Sprintf("表 %s 第 %d 行返回列数不足 (%d < %d)", spec.Table, rowsExported+1, len(row), len(selectedCols)),
				"",
			)
		}

		switch opts.Format {
		case dto.DataFormatCSV:
			for i := range selectedCols {
				val, fmtErr := formatDataCellCSV(dialect, row[i], streamCols[i], rowBlobs, opts.NullToken)
				if fmtErr != nil {
					rowBlobs = nil
					return result, fmtErr
				}
				csvRecord[i] = val
			}
			rowBlobs = nil
			if len(csvRecord) == 1 && csvRecord[0] == "" {
				// encoding/csv.Writer emits a bare newline for []string{""}, which
				// encoding/csv.Reader skips as a blank line. Emit an explicit quoted
				// empty field so single-column empty rows round-trip losslessly.
				csvWriter.Flush()
				if wErr := csvWriter.Error(); wErr != nil {
					return result, dto.NewAppError(dto.ErrInternal, "写入 CSV 数据行失败", wErr.Error())
				}
				if _, wErr := bw.WriteString(`""` + eol); wErr != nil {
					return result, dto.NewAppError(dto.ErrInternal, "写入 CSV 数据行失败", wErr.Error())
				}
			} else if wErr := csvWriter.Write(csvRecord); wErr != nil {
				return result, dto.NewAppError(dto.ErrInternal, "写入 CSV 数据行失败", wErr.Error())
			}

		case dto.DataFormatJSONArray:
			rowBuf.Reset()
			if rowsExported == 0 {
				rowBuf.WriteString(eol)
			} else {
				rowBuf.WriteString(",")
				rowBuf.WriteString(eol)
			}
			if fmtErr := appendJSONRowObject(&rowBuf, dialect, row[:len(selectedCols)], streamCols, jsonKeys, rowBlobs, opts.PrettyJSON, eol); fmtErr != nil {
				rowBlobs = nil
				return result, fmtErr
			}
			rowBlobs = nil
			if _, wErr := bw.Write(rowBuf.Bytes()); wErr != nil {
				return result, dto.NewAppError(dto.ErrInternal, "写入 JSON 数据行失败", wErr.Error())
			}

		case dto.DataFormatNDJSON:
			rowBuf.Reset()
			if fmtErr := appendJSONRowObject(&rowBuf, dialect, row[:len(selectedCols)], streamCols, jsonKeys, rowBlobs, false, eol); fmtErr != nil {
				rowBlobs = nil
				return result, fmtErr
			}
			rowBlobs = nil
			rowBuf.WriteString(eol)
			if _, wErr := bw.Write(rowBuf.Bytes()); wErr != nil {
				return result, dto.NewAppError(dto.ErrInternal, "写入 NDJSON 数据行失败", wErr.Error())
			}
		}

		rowsExported++
		emitProgress(dto.TransferStatusRunning, 0, false)
	}

	if cErr := closeStream(); cErr != nil {
		if isCanceled() {
			result.Status = dto.TransferStatusCanceled
			result.DurationMs = time.Since(start).Milliseconds()
			return result, nil
		}
		return result, wrapDriverErr(conn, cErr, fmt.Sprintf("关闭表 %s 数据游标失败", spec.Table))
	}

	if isCanceled() {
		result.Status = dto.TransferStatusCanceled
		result.DurationMs = time.Since(start).Milliseconds()
		return result, nil
	}

	switch opts.Format {
	case dto.DataFormatCSV:
		csvWriter.Flush()
		if wErr := csvWriter.Error(); wErr != nil {
			return result, dto.NewAppError(dto.ErrInternal, "刷新 CSV 写入器失败", wErr.Error())
		}
	case dto.DataFormatJSONArray:
		if rowsExported > 0 {
			if _, wErr := bw.WriteString(eol); wErr != nil {
				return result, dto.NewAppError(dto.ErrInternal, "写入 JSON 数组结尾失败", wErr.Error())
			}
		}
		if _, wErr := bw.WriteString("]" + eol); wErr != nil {
			return result, dto.NewAppError(dto.ErrInternal, "写入 JSON 数组结尾失败", wErr.Error())
		}
	}

	if err := bw.Flush(); err != nil {
		return result, dto.NewAppError(dto.ErrInternal, "刷新导出文件缓冲区失败", err.Error())
	}
	if err := tmpFile.Sync(); err != nil {
		return result, dto.NewAppError(dto.ErrInternal, "同步临时导出文件落盘失败", err.Error())
	}
	if err := tmpFile.Close(); err != nil {
		return result, dto.NewAppError(dto.ErrInternal, "关闭临时导出文件失败", err.Error())
	}
	if isCanceled() || (opts.CommitGate != nil && !opts.CommitGate()) {
		result.Status = dto.TransferStatusCanceled
		result.DurationMs = time.Since(start).Milliseconds()
		return result, nil
	}
	if err := replaceFileAtomic(tmpPath, opts.FilePath); err != nil {
		return result, dto.NewAppError(dto.ErrInternal, "原子替换导出目标文件失败", err.Error())
	}
	committedFile = true

	result.Status = dto.TransferStatusSucceeded
	result.DurationMs = time.Since(start).Milliseconds()
	result.TablesExported = 1
	result.RowsExported = rowsExported
	result.BytesWritten = cw.written.Load()
	emitProgress(dto.TransferStatusSucceeded, 1, true)
	return result, nil
}

func inspectLiveTableForDataExport(
	ctx context.Context,
	conn driver.Conn,
	dialect dto.EngineType,
	db, schema, table string,
) (*driver.ExportTableSpec, error) {
	if expInsp, ok := conn.(driver.TableExportInspector); ok {
		spec, err := expInsp.InspectTableForExport(ctx, db, schema, table)
		if err != nil {
			return nil, err
		}
		if spec == nil {
			return nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %s 不存在或无法读取导出元数据", table), table)
		}
		if spec.Table == "" {
			spec.Table = table
		}
		if spec.Database == "" {
			spec.Database = db
		}
		if spec.Schema == "" {
			spec.Schema = schema
		}
		return spec, nil
	}

	// Fallback for non-TableExportInspector connections (e.g. lightweight test doubles).
	if writeInsp, ok := conn.(driver.TableWriteInspector); ok {
		ws, err := writeInsp.InspectWriteSchema(ctx, driver.WriteTarget{Database: db, Schema: schema, Table: table}, true)
		if err != nil {
			return nil, err
		}
		cols := make([]driver.ExportColumnSpec, len(ws.Columns))
		for i, wc := range ws.Columns {
			cols[i] = driver.ExportColumnSpec{
				Name:          wc.Detail.Name,
				DatabaseType:  wc.NativeType,
				Kind:          inferValueKindFromDataType(wc.Detail.DataType, wc.NativeType),
				IsGenerated:   wc.Detail.GeneratedKind != "",
				IdentityKind:  wc.Detail.IdentityKind,
				AutoIncrement: wc.Detail.AutoIncrement,
			}
		}
		return &driver.ExportTableSpec{
			Database:        db,
			Schema:          schema,
			Table:           table,
			StorageEngine:   ws.StorageEngine,
			IsTransactional: ws.Editability.BatchTransactional,
			Columns:         cols,
		}, nil
	}

	if metaInsp, ok := conn.(driver.MetaInspector); ok {
		detail, err := metaInsp.GetTableDetail(ctx, db, schema, table)
		if err != nil {
			return nil, err
		}
		if detail == nil {
			return nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %s 不存在", table), table)
		}
		cols := make([]driver.ExportColumnSpec, len(detail.Columns))
		for i, c := range detail.Columns {
			cols[i] = driver.ExportColumnSpec{
				Name:          c.Name,
				DatabaseType:  c.DataType,
				Kind:          inferValueKindFromDataType(c.DataType, c.ColumnType),
				IsGenerated:   c.GeneratedKind != "",
				IdentityKind:  c.IdentityKind,
				AutoIncrement: c.AutoIncrement,
			}
		}
		return &driver.ExportTableSpec{
			Database:        db,
			Schema:          schema,
			Table:           table,
			StorageEngine:   detail.Engine,
			IsTransactional: detail.Editability.BatchTransactional,
			Columns:         cols,
		}, nil
	}

	return nil, dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持流式数据导出元数据探测", string(dialect))
}

func resolveExportDataColumns(
	spec *driver.ExportTableSpec,
	requested []string,
) ([]driver.ExportColumnSpec, []string, *dto.AppError) {
	if len(spec.Columns) == 0 {
		return nil, nil, dto.NewAppError(dto.ErrUnsupported, fmt.Sprintf("表 %s 不包含可导出的列", spec.Table), spec.Table)
	}
	if len(requested) == 0 {
		names := make([]string, len(spec.Columns))
		for i, c := range spec.Columns {
			names[i] = c.Name
		}
		return spec.Columns, names, nil
	}

	byName := make(map[string]driver.ExportColumnSpec, len(spec.Columns))
	for _, c := range spec.Columns {
		byName[c.Name] = c
	}
	selCols := make([]driver.ExportColumnSpec, 0, len(requested))
	selNames := make([]string, 0, len(requested))
	for _, name := range requested {
		col, ok := byName[name]
		if !ok {
			return nil, nil, dto.NewAppError(
				dto.ErrInvalidArgument,
				fmt.Sprintf("表 %s 中不存在指定的导出列 %q，请重新预览表结构", spec.Table, name),
				name,
			)
		}
		selCols = append(selCols, col)
		selNames = append(selNames, col.Name)
	}
	return selCols, selNames, nil
}

func enrichExportStreamCols(streamCols []dto.ColumnMeta, selectedCols []driver.ExportColumnSpec) []dto.ColumnMeta {
	if len(streamCols) < len(selectedCols) {
		out := make([]dto.ColumnMeta, len(selectedCols))
		for i, c := range selectedCols {
			out[i] = dto.ColumnMeta{Name: c.Name, DatabaseType: c.DatabaseType, Kind: c.Kind}
		}
		return out
	}
	out := make([]dto.ColumnMeta, len(selectedCols))
	for i, c := range selectedCols {
		out[i] = streamCols[i]
		if out[i].DatabaseType == "" {
			out[i].DatabaseType = c.DatabaseType
		}
		if out[i].Name == "" {
			out[i].Name = c.Name
		}
		if out[i].Kind == "" {
			out[i].Kind = c.Kind
		}
	}
	return out
}

func formatDataCellCSV(
	dialect dto.EngineType,
	cell dto.CellValue,
	col dto.ColumnMeta,
	blobs map[string][]byte,
	nullToken string,
) (string, error) {
	if cell.Truncated && cell.StreamRef == "" {
		return "", dto.NewAppError(
			dto.ErrInternal,
			fmt.Sprintf("列 %s 的数据已被截断且缺少完整数据引用，已终止导出以避免数据丢失", col.Name),
			col.Name,
		)
	}
	if cell.Kind == dto.KindNull {
		return nullToken, nil
	}
	if dialect == dto.EngineSQLite && cell.StorageClass != "" {
		switch strings.ToLower(cell.StorageClass) {
		case "null":
			return nullToken, nil
		case "blob":
			raw, err := resolveFullBinary(cell, col, blobs)
			if err != nil {
				return "", err
			}
			return "0x" + hex.EncodeToString(raw), nil
		case "text", "integer", "real":
			return resolveFullText(cell, col, blobs)
		}
	}

	switch cell.Kind {
	case dto.KindBinary:
		raw, err := resolveFullBinary(cell, col, blobs)
		if err != nil {
			return "", err
		}
		return "0x" + hex.EncodeToString(raw), nil
	case dto.KindBool:
		if isTruthyBoolText(cell.Text) {
			return "true", nil
		}
		return "false", nil
	default:
		return resolveFullText(cell, col, blobs)
	}
}

func appendJSONRowObject(
	buf *bytes.Buffer,
	dialect dto.EngineType,
	row []dto.CellValue,
	cols []dto.ColumnMeta,
	encodedKeys [][]byte,
	blobs map[string][]byte,
	pretty bool,
	eol string,
) error {
	if pretty {
		buf.WriteString("  {")
		buf.WriteString(eol)
	} else {
		buf.WriteByte('{')
	}
	for i := range cols {
		if i > 0 {
			buf.WriteByte(',')
			if pretty {
				buf.WriteString(eol)
			}
		}
		if pretty {
			buf.WriteString("    ")
		}
		buf.Write(encodedKeys[i])
		if pretty {
			buf.WriteString(": ")
		} else {
			buf.WriteByte(':')
		}
		if err := appendJSONCellValue(buf, dialect, row[i], cols[i], blobs); err != nil {
			return err
		}
	}
	if pretty {
		buf.WriteString(eol)
		buf.WriteString("  }")
	} else {
		buf.WriteByte('}')
	}
	return nil
}

func appendJSONCellValue(
	buf *bytes.Buffer,
	dialect dto.EngineType,
	cell dto.CellValue,
	col dto.ColumnMeta,
	blobs map[string][]byte,
) error {
	if cell.Truncated && cell.StreamRef == "" {
		return dto.NewAppError(
			dto.ErrInternal,
			fmt.Sprintf("列 %s 的数据已被截断且缺少完整数据引用，已终止导出以避免数据丢失", col.Name),
			col.Name,
		)
	}
	if cell.Kind == dto.KindNull {
		buf.WriteString("null")
		return nil
	}

	if dialect == dto.EngineSQLite && cell.StorageClass != "" {
		switch strings.ToLower(cell.StorageClass) {
		case "null":
			buf.WriteString("null")
			return nil
		case "text":
			text, err := resolveFullText(cell, col, blobs)
			if err != nil {
				return err
			}
			return appendJSONString(buf, text)
		case "blob":
			raw, err := resolveFullBinary(cell, col, blobs)
			if err != nil {
				return err
			}
			return appendJSONString(buf, "0x"+hex.EncodeToString(raw))
		case "integer":
			text, err := resolveFullText(cell, col, blobs)
			if err != nil {
				return err
			}
			return appendLosslessJSONInt(buf, text)
		case "real":
			text, err := resolveFullText(cell, col, blobs)
			if err != nil {
				return err
			}
			return appendLosslessJSONFloat(buf, text)
		}
	}

	switch cell.Kind {
	case dto.KindBool:
		if isTruthyBoolText(cell.Text) {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
		return nil

	case dto.KindBinary:
		raw, err := resolveFullBinary(cell, col, blobs)
		if err != nil {
			return err
		}
		return appendJSONString(buf, "0x"+hex.EncodeToString(raw))

	case dto.KindInt, dto.KindBigInt:
		text, err := resolveFullText(cell, col, blobs)
		if err != nil {
			return err
		}
		return appendLosslessJSONInt(buf, text)

	case dto.KindDecimal:
		// Preserve arbitrary-precision DECIMAL/NUMBER text and trailing scale losslessly
		// across all JSON consumers (including IEEE-754 float64 JavaScript runtimes).
		text, err := resolveFullText(cell, col, blobs)
		if err != nil {
			return err
		}
		return appendJSONString(buf, strings.TrimSpace(text))

	case dto.KindFloat:
		text, err := resolveFullText(cell, col, blobs)
		if err != nil {
			return err
		}
		return appendLosslessJSONFloat(buf, text)

	case dto.KindJSON:
		text, err := resolveFullText(cell, col, blobs)
		if err != nil {
			return err
		}
		raw := []byte(strings.TrimSpace(text))
		if len(raw) > 0 && json.Valid(raw) {
			var compacted bytes.Buffer
			if cErr := json.Compact(&compacted, raw); cErr == nil {
				cBytes := compacted.Bytes()
				if len(cBytes) > 0 && (cBytes[0] == '{' || cBytes[0] == '[') {
					buf.Write(cBytes)
					return nil
				}
				// Emit JSON scalar documents (e.g. JSON null, "null", numbers, booleans)
				// as JSON strings so JSON null ("null") stays distinct from SQL NULL (null)
				// and JSON "null" ("\"null\"") round-trips losslessly.
				return appendJSONString(buf, compacted.String())
			}
		}
		return appendJSONString(buf, text)

	default:
		text, err := resolveFullText(cell, col, blobs)
		if err != nil {
			return err
		}
		return appendJSONString(buf, text)
	}
}

func appendLosslessJSONInt(buf *bytes.Buffer, raw string) error {
	trimmed := strings.TrimSpace(raw)
	if v, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		if v >= jsMinSafeInteger && v <= jsMaxSafeInteger && isValidRFC8259Number(trimmed) {
			buf.WriteString(trimmed)
			return nil
		}
	}
	// Integers exceeding 2^53 - 1 (or BIGINT UNSIGNED > MaxInt64) are emitted as exact JSON strings
	// so neither Go nor JavaScript JSON parsers ever round them through float64.
	return appendJSONString(buf, trimmed)
}

func appendLosslessJSONFloat(buf *bytes.Buffer, raw string) error {
	trimmed := strings.TrimSpace(raw)
	if isValidRFC8259Number(trimmed) {
		buf.WriteString(trimmed)
		return nil
	}
	return appendJSONString(buf, raw)
}

func appendJSONString(buf *bytes.Buffer, s string) error {
	// Use json.NewEncoder with SetEscapeHTML(false) so '<', '>', '&' stay clean UTF-8 text.
	var tmp bytes.Buffer
	enc := json.NewEncoder(&tmp)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return dto.NewAppError(dto.ErrInternal, "编码 JSON 字符串失败", err.Error())
	}
	out := tmp.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	buf.Write(out)
	return nil
}

// isValidRFC8259Number reports whether s strictly conforms to the RFC 8259 JSON number grammar.
func isValidRFC8259Number(s string) bool {
	if len(s) == 0 {
		return false
	}
	i := 0
	if s[i] == '-' {
		i++
		if i >= len(s) {
			return false
		}
	}
	if s[i] == '0' {
		i++
	} else if s[i] >= '1' && s[i] <= '9' {
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	} else {
		return false
	}
	if i < len(s) && s[i] == '.' {
		i++
		if i >= len(s) || s[i] < '0' || s[i] > '9' {
			return false
		}
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if i >= len(s) || s[i] < '0' || s[i] > '9' {
			return false
		}
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	}
	return i == len(s)
}

func isOracleTableDefChangedError(err error) bool {
	if err == nil {
		return false
	}
	var oraErr *network.OracleError
	if errors.As(err, &oraErr) && oraErr.ErrCode == 1466 {
		return true
	}
	var appErr *dto.AppError
	if errors.As(err, &appErr) && appErr != nil {
		if appErr.Detail == "ORA-01466" || strings.Contains(appErr.Message, "ORA-01466") {
			return true
		}
	}
	return strings.Contains(err.Error(), "ORA-01466")
}

func waitOracleDataExportRetry(ctx context.Context) error {
	if oracleDataExportRetryDelay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(oracleDataExportRetryDelay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func inferValueKindFromDataType(dataType, nativeType string) dto.ValueKind {
	upper := strings.ToUpper(strings.TrimSpace(dataType))
	if upper == "" {
		upper = strings.ToUpper(strings.TrimSpace(nativeType))
	}
	switch {
	case strings.Contains(upper, "BOOL"):
		return dto.KindBool
	case strings.Contains(upper, "FLOAT") || strings.Contains(upper, "DOUBLE") || strings.Contains(upper, "REAL"):
		return dto.KindFloat
	case strings.Contains(upper, "BLOB") || strings.Contains(upper, "BYTEA") ||
		strings.Contains(upper, "BINARY") || strings.Contains(upper, "RAW"):
		return dto.KindBinary
	case strings.Contains(upper, "BIGINT") || upper == "INT8":
		return dto.KindBigInt
	case strings.Contains(upper, "DECIMAL") || strings.Contains(upper, "NUMERIC") || strings.Contains(upper, "NUMBER"):
		return dto.KindDecimal
	case strings.Contains(upper, "INT"):
		return dto.KindInt
	case strings.Contains(upper, "JSON"):
		return dto.KindJSON
	case strings.Contains(upper, "DATE") || strings.Contains(upper, "TIME"):
		return dto.KindDateTime
	default:
		return dto.KindString
	}
}
