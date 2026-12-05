package transfer

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	mysqldrv "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

const (
	// DataPreviewMaxBytes bounds the prefix read by PreviewImportData (64 KiB).
	DataPreviewMaxBytes = 64 << 10
	// DataPreviewMaxRows bounds sample rows extracted by PreviewImportData (20 rows).
	DataPreviewMaxRows = 20
	// DefaultImportBatchRows is the default row count per batch during streaming data import.
	DefaultImportBatchRows = 500
	// MaxImportBatchRows is the hard upper bound on rows per batch during streaming data import.
	MaxImportBatchRows = 2000
	// DataImportMaxRowBytes caps a single CSV row, NDJSON line, or JSON array object (16 MiB).
	DataImportMaxRowBytes = 16 << 20
	// DataImportMaxBatchBytes caps buffered batch payload bytes before flushing (8 MiB).
	DataImportMaxBatchBytes = 8 << 20
	// DataImportMaxErrorDetails caps detailed ImportRowError records kept in TransferResult.RowErrors.
	DataImportMaxErrorDetails = ImportMaxErrorDetails
	// maxParameterizedPlaceholders keeps multi-row parameterized INSERT within SQLite/MySQL/PG limits.
	maxParameterizedPlaceholders = 30000
)

var (
	errImportRowTooLarge = errors.New("import row exceeds maximum byte limit")
	errStopDataImport    = errors.New("stop data import")
)

// BoundedDataPreview holds bounded file metadata, auto-detected format/columns, and sample rows
// read strictly from the first <= 64 KiB / <= 20 rows of a local regular file.
type BoundedDataPreview struct {
	FileSizeBytes     int64
	FileModTimeNs     string
	FileHeadSHA256    string
	DetectedFormat    dto.DataFileFormat
	DetectedDelimiter string
	DetectedColumns   []string
	SampleRows        [][]string
	Warnings          []string
	PreviewTruncated  bool
}

// ImportDataOptions configures one streaming CSV / JSON Array / NDJSON import execution
// on a caller-owned dedicated physical connection.
type ImportDataOptions struct {
	TaskID                 string
	Dialect                dto.EngineType
	Database               string
	Schema                 string
	Table                  string
	FilePath               string
	Format                 dto.DataFileFormat
	Delimiter              string
	HasHeader              bool
	NullToken              string
	EmptyStringAsNull      bool
	Mappings               []dto.DataColumnMapping
	BatchRows              int
	ContinueOnError        bool
	ExpectedFileSizeBytes  int64
	ExpectedFileModTimeNs  string
	ExpectedFileHeadSHA256 string
	MaxRowBytes            int // Optional override for unit tests; defaults to DataImportMaxRowBytes
	CancelRequested        *atomic.Bool
	AbortedViaFallback     *atomic.Bool
	OnProgress             func(dto.TransferProgressEvent)
}

type importTargetCol struct {
	Name           string
	DataType       string
	ColumnType     string
	NativeType     string
	SQLiteAffinity string
	Nullable       bool
	Kind           dto.ValueKind
}

type parsedCell struct {
	IsNull    bool
	RawString string
	Number    json.Number
	IsNumber  bool
	BoolVal   bool
	IsBool    bool
	IsJSONObj bool
}

type importRowMeta struct {
	RowNumber int64
	Line      int64
}

// ValidateImportDataArgs validates import request parameters independent of live DB inspection.
func ValidateImportDataArgs(
	table string,
	format dto.DataFileFormat,
	delimiter string,
	hasHeader bool,
	mappings []dto.DataColumnMapping,
	batchRows int,
) (activeMappings []dto.DataColumnMapping, effComma rune, effBatchRows int, appErr *dto.AppError) {
	if strings.TrimSpace(table) == "" {
		return nil, 0, 0, dto.NewAppError(dto.ErrInvalidArgument, "导入目标表名不能为空", "")
	}
	if strings.ContainsRune(table, '\x00') {
		return nil, 0, 0, dto.NewAppError(dto.ErrInvalidArgument, "导入目标表名包含非法空字符", "")
	}

	switch format {
	case dto.DataFormatCSV, dto.DataFormatJSONArray, dto.DataFormatNDJSON:
	default:
		return nil, 0, 0, dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("不支持的导入文件格式: %q (仅支持 csv, json_array, ndjson)", format),
			string(format),
		)
	}

	comma, delimErr := parseCSVDelimiter(delimiter)
	if delimErr != nil {
		if format == dto.DataFormatCSV || delimiter != "" {
			return nil, 0, 0, delimErr
		}
		comma = ','
	}

	effBatch := batchRows
	if effBatch == 0 {
		effBatch = DefaultImportBatchRows
	}
	if effBatch < 1 || effBatch > MaxImportBatchRows {
		return nil, 0, 0, dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("每批导入行数必须在 1..%d 之间 (收到 %d)", MaxImportBatchRows, batchRows),
			"",
		)
	}

	seenTargets := make(map[string]struct{}, len(mappings))
	active := make([]dto.DataColumnMapping, 0, len(mappings))
	for _, m := range mappings {
		if m.Skip {
			continue
		}
		if m.SourceColumn == "" {
			return nil, 0, 0, dto.NewAppError(dto.ErrInvalidArgument, "列映射中的源列名不能为空", "")
		}
		if m.TargetColumn == "" {
			return nil, 0, 0, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("源列 %q 尚未选择目标表列 (若无需导入请勾选跳过)", m.SourceColumn), m.SourceColumn)
		}
		if strings.ContainsRune(m.TargetColumn, '\x00') {
			return nil, 0, 0, dto.NewAppError(dto.ErrInvalidArgument, "目标列名包含非法空字符", "")
		}
		if _, dup := seenTargets[m.TargetColumn]; dup {
			return nil, 0, 0, dto.NewAppError(
				dto.ErrInvalidArgument,
				fmt.Sprintf("目标列 %q 被重复映射，每个目标列最多只能映射一次", m.TargetColumn),
				m.TargetColumn,
			)
		}
		if format == dto.DataFormatCSV && !hasHeader {
			if _, ok := parseHeaderlessCSVColumnIndex(m.SourceColumn); !ok {
				return nil, 0, 0, dto.NewAppError(
					dto.ErrInvalidArgument,
					fmt.Sprintf("无表头 CSV 模式要求源列名为 col_1/col_2... 形式，收到 %q", m.SourceColumn),
					m.SourceColumn,
				)
			}
		}
		seenTargets[m.TargetColumn] = struct{}{}
		active = append(active, m)
	}
	if len(active) == 0 {
		return nil, 0, 0, dto.NewAppError(dto.ErrInvalidArgument, "请至少配置一列有效的源列到目标列映射", "")
	}

	return active, comma, effBatch, nil
}

// ReadBoundedDataPreview inspects a local regular CSV, JSON Array, or NDJSON file using
// at most DataPreviewMaxBytes (64 KiB) and DataPreviewMaxRows (20 rows), never loading the
// entire file into memory.
func ReadBoundedDataPreview(
	path string,
	format dto.DataFileFormat,
	delimiter string,
	hasHeader bool,
) (BoundedDataPreview, error) {
	if strings.TrimSpace(path) == "" {
		return BoundedDataPreview{}, dto.NewAppError(dto.ErrInvalidArgument, "请先选择要导入的数据文件", "")
	}

	f, st, err := openRegularSQLFile(path)
	if err != nil {
		return BoundedDataPreview{}, err
	}
	defer func() { _ = f.Close() }()

	out := BoundedDataPreview{
		FileSizeBytes: st.Size(),
		FileModTimeNs: strconv.FormatInt(st.ModTime().UnixNano(), 10),
	}

	buf := make([]byte, DataPreviewMaxBytes)
	n, readErr := io.ReadFull(f, buf)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return BoundedDataPreview{}, dto.NewAppError(dto.ErrInternal, "读取数据文件预览失败", readErr.Error())
	}
	raw := buf[:n]
	sum := sha256.Sum256(raw)
	out.FileHeadSHA256 = hex.EncodeToString(sum[:])

	prefixTruncated := st.Size() > int64(n)
	if prefixTruncated {
		out.PreviewTruncated = true
	}

	// Strip UTF-8 BOM from preview content (SHA-256 above hashes raw file bytes).
	data := stripUTF8BOMBytes(raw)

	detectedFmt := format
	if detectedFmt == "" {
		detectedFmt = detectDataFileFormat(path, data)
	}
	switch detectedFmt {
	case dto.DataFormatCSV, dto.DataFormatJSONArray, dto.DataFormatNDJSON:
	default:
		return BoundedDataPreview{}, dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("不支持的数据文件格式: %q", detectedFmt),
			string(detectedFmt),
		)
	}
	out.DetectedFormat = detectedFmt

	switch detectedFmt {
	case dto.DataFormatCSV:
		effDelim := delimiter
		if effDelim == "" {
			effDelim = detectCSVDelimiter(data)
		}
		comma, dErr := parseCSVDelimiter(effDelim)
		if dErr != nil {
			return BoundedDataPreview{}, dErr
		}
		out.DetectedDelimiter = string(comma)
		cols, samples, truncated, pErr := previewCSVBounded(data, comma, hasHeader, prefixTruncated)
		if pErr != nil {
			return BoundedDataPreview{}, pErr
		}
		out.DetectedColumns = cols
		out.SampleRows = samples
		if truncated {
			out.PreviewTruncated = true
		}

	case dto.DataFormatJSONArray:
		cols, samples, truncated, pErr := previewJSONArrayBounded(data, prefixTruncated)
		if pErr != nil {
			return BoundedDataPreview{}, pErr
		}
		out.DetectedColumns = cols
		out.SampleRows = samples
		if truncated {
			out.PreviewTruncated = true
		}

	case dto.DataFormatNDJSON:
		cols, samples, truncated, warnings, pErr := previewNDJSONBounded(data, prefixTruncated)
		if pErr != nil {
			return BoundedDataPreview{}, pErr
		}
		out.DetectedColumns = cols
		out.SampleRows = samples
		out.Warnings = warnings
		if truncated {
			out.PreviewTruncated = true
		}
	}

	if out.DetectedColumns == nil {
		out.DetectedColumns = []string{}
	}
	if out.SampleRows == nil {
		out.SampleRows = [][]string{}
	}
	return out, nil
}

// BuildSuggestedDataMappings builds initial column mappings matching detected source columns
// against writable target columns (automatically skipping generated and GENERATED ALWAYS columns).
func BuildSuggestedDataMappings(
	detectedCols []string,
	targetCols []dto.ColumnDetail,
	format dto.DataFileFormat,
	hasHeader bool,
) []dto.DataColumnMapping {
	if len(detectedCols) == 0 {
		return nil
	}
	if len(targetCols) == 0 {
		out := make([]dto.DataColumnMapping, len(detectedCols))
		for i, src := range detectedCols {
			if format == dto.DataFormatCSV && !hasHeader {
				out[i] = dto.DataColumnMapping{SourceColumn: src, TargetColumn: "", Skip: false}
			} else {
				out[i] = dto.DataColumnMapping{SourceColumn: src, TargetColumn: src, Skip: false}
			}
		}
		return out
	}

	importable := make([]dto.ColumnDetail, 0, len(targetCols))
	for _, tc := range targetCols {
		if isTargetColumnImportable(tc) {
			importable = append(importable, tc)
		}
	}

	claimed := make(map[string]bool, len(importable))
	out := make([]dto.DataColumnMapping, len(detectedCols))

	// Pass 1: exact name match.
	matched := make([]bool, len(detectedCols))
	for i, src := range detectedCols {
		for _, tc := range importable {
			if !claimed[tc.Name] && tc.Name == src {
				claimed[tc.Name] = true
				matched[i] = true
				out[i] = dto.DataColumnMapping{SourceColumn: src, TargetColumn: tc.Name, Skip: false}
				break
			}
		}
	}
	// Pass 2: case-insensitive match.
	for i, src := range detectedCols {
		if matched[i] {
			continue
		}
		for _, tc := range importable {
			if !claimed[tc.Name] && strings.EqualFold(tc.Name, src) {
				claimed[tc.Name] = true
				matched[i] = true
				out[i] = dto.DataColumnMapping{SourceColumn: src, TargetColumn: tc.Name, Skip: false}
				break
			}
		}
	}
	// Pass 3: normalized identifier match (trim, spaces/hyphens -> underscores, lowercase).
	for i, src := range detectedCols {
		if matched[i] {
			continue
		}
		normSrc := normalizeColMatchKey(src)
		if normSrc != "" {
			for _, tc := range importable {
				if !claimed[tc.Name] && normalizeColMatchKey(tc.Name) == normSrc {
					claimed[tc.Name] = true
					matched[i] = true
					out[i] = dto.DataColumnMapping{SourceColumn: src, TargetColumn: tc.Name, Skip: false}
					break
				}
			}
		}
		if !matched[i] {
			out[i] = dto.DataColumnMapping{SourceColumn: src, TargetColumn: "", Skip: true}
		}
	}
	return out
}

func isTargetColumnImportable(col dto.ColumnDetail) bool {
	if strings.TrimSpace(col.GeneratedKind) != "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(col.IdentityKind), "always") {
		return false
	}
	return true
}

func normalizeColMatchKey(s string) string {
	trimmed := strings.ToLower(strings.TrimSpace(s))
	if trimmed == "" {
		return ""
	}
	repl := strings.NewReplacer(" ", "_", "-", "_")
	return repl.Replace(trimmed)
}

func stripUTF8BOMBytes(b []byte) []byte {
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		return b[3:]
	}
	return b
}

func detectDataFileFormat(path string, bomStripped []byte) dto.DataFileFormat {
	trimmed := bytes.TrimSpace(bomStripped)
	if len(trimmed) > 0 {
		switch trimmed[0] {
		case '[':
			return dto.DataFormatJSONArray
		case '{':
			return dto.DataFormatNDJSON
		}
	}
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(path)))
	switch ext {
	case ".ndjson", ".jsonl":
		return dto.DataFormatNDJSON
	case ".json":
		return dto.DataFormatJSONArray
	default:
		return dto.DataFormatCSV
	}
}

func detectCSVDelimiter(data []byte) string {
	if len(data) == 0 {
		return ","
	}
	var commas, semis, tabs int
	inQuotes := false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if c == '"' {
			if inQuotes && i+1 < len(data) && data[i+1] == '"' {
				i++
				continue
			}
			inQuotes = !inQuotes
			continue
		}
		if !inQuotes {
			if c == '\n' || c == '\r' {
				break
			}
			switch c {
			case ',':
				commas++
			case ';':
				semis++
			case '\t':
				tabs++
			}
		}
	}
	if commas == 0 && semis == 0 && tabs == 0 {
		return ","
	}
	if tabs > commas && tabs >= semis {
		return "\t"
	}
	if semis > commas && semis > tabs {
		return ";"
	}
	return ","
}

func previewCSVBounded(data []byte, comma rune, hasHeader, prefixTruncated bool) ([]string, [][]string, bool, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil, prefixTruncated, nil
	}
	src := data
	// When the 64 KiB prefix truncated a larger file mid-line, trim to the last newline
	// if at least one complete line exists so csv.Reader never sees a half-cut final record.
	if prefixTruncated {
		if lastNL := bytes.LastIndexByte(src, '\n'); lastNL >= 0 {
			src = src[:lastNL+1]
		}
	}

	r := csv.NewReader(bytes.NewReader(src))
	r.Comma = comma
	r.FieldsPerRecord = -1

	var cols []string
	var samples [][]string
	truncated := prefixTruncated

	if hasHeader {
		hdr, err := r.Read()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, nil, truncated, nil
			}
			return nil, nil, false, dto.NewAppError(dto.ErrInvalidArgument, "解析 CSV 表头失败", err.Error())
		}
		var dupErr *dto.AppError
		cols, _, dupErr = normalizeAndValidateCSVHeaders(hdr)
		if dupErr != nil {
			return nil, nil, false, dupErr
		}
	}

	maxCols := len(cols)
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if prefixTruncated && (len(samples) > 0 || len(cols) > 0) {
				truncated = true
				break
			}
			return nil, nil, false, dto.NewAppError(dto.ErrInvalidArgument, "解析 CSV 预览数据失败", err.Error())
		}
		if len(samples) >= DataPreviewMaxRows {
			truncated = true
			break
		}
		if len(rec) > maxCols {
			maxCols = len(rec)
		}
		samples = append(samples, rec)
	}

	if !hasHeader && maxCols > 0 {
		cols = make([]string, maxCols)
		for i := 0; i < maxCols; i++ {
			cols[i] = fmt.Sprintf("col_%d", i+1)
		}
	}
	for i := range samples {
		if len(samples[i]) < len(cols) {
			padded := make([]string, len(cols))
			copy(padded, samples[i])
			samples[i] = padded
		}
	}
	return cols, samples, truncated, nil
}

func normalizeAndValidateCSVHeaders(hdr []string) ([]string, map[string]int, *dto.AppError) {
	cols := make([]string, len(hdr))
	hdrIndex := make(map[string]int, len(hdr))
	for i, h := range hdr {
		name := h
		if name == "" {
			name = fmt.Sprintf("col_%d", i+1)
		}
		if prevIdx, exists := hdrIndex[name]; exists {
			return nil, nil, dto.NewAppError(
				dto.ErrInvalidArgument,
				fmt.Sprintf("CSV 表头存在重复列名 %q (第 %d 列与第 %d 列冲突)，请修正表头或取消勾选首行表头后重试", name, prevIdx+1, i+1),
				name,
			)
		}
		hdrIndex[name] = i
		cols[i] = name
	}
	return cols, hdrIndex, nil
}

type orderedJSONField struct {
	Key string
	Val parsedCell
}

func previewJSONArrayBounded(data []byte, prefixTruncated bool) ([]string, [][]string, bool, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil, prefixTruncated, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return nil, nil, false, dto.NewAppError(dto.ErrInvalidArgument, "解析 JSON Array 预览失败", err.Error())
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '[' {
		return nil, nil, false, dto.NewAppError(dto.ErrInvalidArgument, "JSON Array 文件必须以 '[' 开头", "")
	}

	var cols []string
	colIdx := make(map[string]int)
	var rawRows []map[string]string
	truncated := prefixTruncated

	for dec.More() {
		if len(rawRows) >= DataPreviewMaxRows {
			truncated = true
			break
		}
		fields, objErr := decodeOrderedJSONObject(dec)
		if objErr != nil {
			if prefixTruncated {
				for _, f := range fields {
					if _, exists := colIdx[f.Key]; !exists {
						colIdx[f.Key] = len(cols)
						cols = append(cols, f.Key)
					}
				}
				truncated = true
				break
			}
			return nil, nil, false, dto.NewAppError(dto.ErrInvalidArgument, "解析 JSON Array 对象元素失败", objErr.Error())
		}
		rowMap := make(map[string]string, len(fields))
		for _, f := range fields {
			if _, exists := colIdx[f.Key]; !exists {
				colIdx[f.Key] = len(cols)
				cols = append(cols, f.Key)
			}
			rowMap[f.Key] = formatParsedCellForPreview(f.Val)
		}
		rawRows = append(rawRows, rowMap)
	}

	samples := materializePreviewMatrix(cols, rawRows)
	return cols, samples, truncated, nil
}

func previewNDJSONBounded(data []byte, prefixTruncated bool) ([]string, [][]string, bool, []string, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil, prefixTruncated, nil, nil
	}
	src := data
	trailingPartialDropped := false
	if prefixTruncated {
		if lastNL := bytes.LastIndexByte(src, '\n'); lastNL >= 0 {
			src = src[:lastNL+1]
			trailingPartialDropped = true
		}
	}

	var cols []string
	colIdx := make(map[string]int)
	var rawRows []map[string]string
	truncated := prefixTruncated
	var (
		lineNum          int
		invalidLines     int
		firstInvalidLine int
		firstInvalidErr  string
	)

	br := bufio.NewReader(bytes.NewReader(src))
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			lineNum++
		}
		if len(bytes.TrimSpace(line)) > 0 {
			if len(rawRows) >= DataPreviewMaxRows {
				truncated = true
				break
			}
			fields, decErr := decodeSingleNDJSONLine(line)
			if decErr != nil {
				// If a single NDJSON object exceeded the 64 KiB preview cap with no newline,
				// salvage any keys already decoded from its prefix instead of failing preview.
				if prefixTruncated && !trailingPartialDropped {
					for _, f := range fields {
						if _, exists := colIdx[f.Key]; !exists {
							colIdx[f.Key] = len(cols)
							cols = append(cols, f.Key)
						}
					}
					truncated = true
					break
				}
				invalidLines++
				if firstInvalidLine == 0 {
					firstInvalidLine = lineNum
					firstInvalidErr = decErr.Error()
				}
			} else {
				rowMap := make(map[string]string, len(fields))
				for _, f := range fields {
					if _, exists := colIdx[f.Key]; !exists {
						colIdx[f.Key] = len(cols)
						cols = append(cols, f.Key)
					}
					rowMap[f.Key] = formatParsedCellForPreview(f.Val)
				}
				rawRows = append(rawRows, rowMap)
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, false, nil, dto.NewAppError(dto.ErrInternal, "读取 NDJSON 预览行失败", err.Error())
		}
	}

	if len(rawRows) == 0 && invalidLines > 0 && len(cols) == 0 {
		return nil, nil, false, nil, dto.NewAppError(
			dto.ErrInvalidArgument,
			fmt.Sprintf("解析 NDJSON 预览失败: 第 %d 行起共 %d 行不是有效 JSON 对象", firstInvalidLine, invalidLines),
			firstInvalidErr,
		)
	}

	var warnings []string
	if invalidLines > 0 {
		warnings = append(warnings, fmt.Sprintf(
			"NDJSON 预览窗口中检测到 %d 行格式异常 (首个错误位于第 %d 行)；若需跳过异常行请启用遇错继续，或先修复源文件",
			invalidLines, firstInvalidLine,
		))
	}

	samples := materializePreviewMatrix(cols, rawRows)
	return cols, samples, truncated, warnings, nil
}

func materializePreviewMatrix(cols []string, rawRows []map[string]string) [][]string {
	samples := make([][]string, len(rawRows))
	for i, rm := range rawRows {
		row := make([]string, len(cols))
		for j, c := range cols {
			if v, ok := rm[c]; ok {
				row[j] = v
			}
		}
		samples[i] = row
	}
	return samples
}

func formatParsedCellForPreview(c parsedCell) string {
	if c.IsNull {
		return "null"
	}
	if c.IsNumber {
		return c.Number.String()
	}
	if c.IsBool {
		return strconv.FormatBool(c.BoolVal)
	}
	return c.RawString
}

func decodeSingleNDJSONLine(line []byte) ([]orderedJSONField, error) {
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	fields, err := decodeOrderedJSONObject(dec)
	if err != nil {
		return fields, err
	}
	if tok, extraErr := dec.Token(); !errors.Is(extraErr, io.EOF) {
		if extraErr != nil {
			return fields, extraErr
		}
		return fields, fmt.Errorf("unexpected trailing JSON token: %v", tok)
	}
	return fields, nil
}

var errJSONElementNotObject = errors.New("JSON element is not an object")

// decodeOrderedJSONObject reads ONE JSON object token-by-token from dec (configured with UseNumber()),
// preserving key order and exact lossless numbers without unmarshaling the entire document.
// If the next value is a valid non-object JSON value (scalar/array/null), it consumes that entire
// value cleanly and returns errJSONElementNotObject so ContinueOnError can advance to the next item.
func decodeOrderedJSONObject(dec *json.Decoder) ([]orderedJSONField, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		if ok && delim == '[' {
			if skipErr := skipJSONArrayRest(dec); skipErr != nil {
				return nil, skipErr
			}
		}
		return nil, errJSONElementNotObject
	}

	var fields []orderedJSONField
	for dec.More() {
		keyTok, kErr := dec.Token()
		if kErr != nil {
			return fields, kErr
		}
		key, ok := keyTok.(string)
		if !ok {
			return fields, fmt.Errorf("expected JSON object key string, got %T", keyTok)
		}
		val, vErr := decodeJSONCellValue(dec)
		if vErr != nil {
			fields = append(fields, orderedJSONField{Key: key})
			return fields, vErr
		}
		fields = append(fields, orderedJSONField{Key: key, Val: val})
	}
	endTok, endErr := dec.Token()
	if endErr != nil {
		return fields, endErr
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return fields, fmt.Errorf("expected closing '}', got %v", endTok)
	}
	return fields, nil
}

func skipJSONArrayRest(dec *json.Decoder) error {
	for dec.More() {
		var discard json.RawMessage
		if err := dec.Decode(&discard); err != nil {
			return err
		}
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if d, ok := tok.(json.Delim); !ok || d != ']' {
		return fmt.Errorf("expected closing ']', got %v", tok)
	}
	return nil
}

func decodeJSONCellValue(dec *json.Decoder) (parsedCell, error) {
	tok, err := dec.Token()
	if err != nil {
		return parsedCell{}, err
	}
	switch v := tok.(type) {
	case nil:
		return parsedCell{IsNull: true}, nil
	case bool:
		return parsedCell{IsBool: true, BoolVal: v}, nil
	case json.Number:
		return parsedCell{IsNumber: true, Number: v, RawString: v.String()}, nil
	case string:
		return parsedCell{RawString: v}, nil
	case json.Delim:
		if v == '{' || v == '[' {
			raw, subErr := readNestedJSONValue(dec, v)
			if subErr != nil {
				return parsedCell{}, subErr
			}
			return parsedCell{RawString: raw, IsJSONObj: true}, nil
		}
		return parsedCell{}, fmt.Errorf("unexpected JSON delimiter %q", v)
	default:
		return parsedCell{RawString: fmt.Sprint(v)}, nil
	}
}

func readNestedJSONValue(dec *json.Decoder, openDelim json.Delim) (string, error) {
	var buf bytes.Buffer
	buf.WriteByte(byte(openDelim))
	closeDelim := json.Delim('}')
	if openDelim == '[' {
		closeDelim = ']'
	}
	first := true
	for dec.More() {
		if !first {
			buf.WriteByte(',')
		}
		first = false
		if openDelim == '{' {
			kTok, err := dec.Token()
			if err != nil {
				return "", err
			}
			key, ok := kTok.(string)
			if !ok {
				return "", fmt.Errorf("expected nested JSON key string, got %T", kTok)
			}
			if err := appendJSONString(&buf, key); err != nil {
				return "", err
			}
			buf.WriteByte(':')
		}
		var elem json.RawMessage
		if err := dec.Decode(&elem); err != nil {
			return "", err
		}
		if err := json.Compact(&buf, elem); err != nil {
			buf.Write(elem)
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return "", err
	}
	if d, ok := endTok.(json.Delim); !ok || d != closeDelim {
		return "", fmt.Errorf("expected closing %q, got %v", closeDelim, endTok)
	}
	buf.WriteByte(byte(closeDelim))
	return buf.String(), nil
}

// ImportTableData streams a CSV, JSON Array, or NDJSON file into one target table on a dedicated
// physical connection, enforcing live target column validation, per-row memory bounds, PostgreSQL
// BulkCopyImporter fast path, Oracle OracleDataImporter path, and strict WriteSent() unknown-outcome safety.
func ImportTableData(ctx context.Context, conn driver.Conn, opts ImportDataOptions) (dto.TransferResult, error) {
	start := time.Now()
	result := dto.TransferResult{
		TaskID:   opts.TaskID,
		Kind:     dto.TransferKindImportData,
		FilePath: opts.FilePath,
		Format:   opts.Format,
	}

	if strings.TrimSpace(opts.FilePath) == "" {
		return result, dto.NewAppError(dto.ErrInvalidArgument, "导入文件路径不能为空", "")
	}
	activeMappings, effComma, effBatchRows, argErr := ValidateImportDataArgs(
		opts.Table, opts.Format, opts.Delimiter, opts.HasHeader, opts.Mappings, opts.BatchRows,
	)
	if argErr != nil {
		return result, argErr
	}

	dialect := opts.Dialect
	db := opts.Database
	schema := opts.Schema
	if dialect == dto.EngineOracle && strings.TrimSpace(schema) == "" {
		return result, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 导入必须指定目标 Schema (Owner)", "")
	}
	if dialect == dto.EnginePostgres && schema == "" {
		schema = "public"
	}
	if dialect == dto.EngineSQLite && db == "" {
		db = "main"
	}

	// Verify driver execution capability upfront (fail closed for Oracle if OracleDataImporter missing).
	var (
		oraImporter  driver.OracleDataImporter
		qExec        driver.QueryExecutor
		bulkImporter driver.BulkCopyImporter
		useFastCopy  bool
	)
	if dialect == dto.EngineOracle {
		var ok bool
		oraImporter, ok = conn.(driver.OracleDataImporter)
		if !ok {
			return result, dto.NewAppError(dto.ErrUnsupported, "当前 Oracle 驱动不支持参数化流式数据导入", string(dialect))
		}
	} else {
		var ok bool
		qExec, ok = conn.(driver.QueryExecutor)
		if !ok {
			return result, dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持流式数据导入执行", string(dialect))
		}
		if dialect == dto.EnginePostgres && !opts.ContinueOnError {
			if bci, hasBCI := conn.(driver.BulkCopyImporter); hasBCI {
				bulkImporter = bci
				useFastCopy = true
			}
		}
	}

	// Open regular file and verify optional staleness fingerprint captured at PreviewImportData time.
	f, stat, openErr := openRegularSQLFile(opts.FilePath)
	if openErr != nil {
		return result, openErr
	}
	defer func() { _ = f.Close() }()

	totalBytes := stat.Size()
	if opts.ExpectedFileSizeBytes > 0 || opts.ExpectedFileModTimeNs != "" || opts.ExpectedFileHeadSHA256 != "" {
		if opts.ExpectedFileSizeBytes > 0 && totalBytes != opts.ExpectedFileSizeBytes {
			return result, dto.NewAppError(
				dto.ErrPlanInvalidated,
				"所选数据文件大小在预览后已发生变化，为确保安全已拒绝导入，请重新预览",
				fmt.Sprintf("expected_size=%d actual_size=%d", opts.ExpectedFileSizeBytes, totalBytes),
			)
		}
		actualModTimeNs := strconv.FormatInt(stat.ModTime().UnixNano(), 10)
		if opts.ExpectedFileModTimeNs != "" && actualModTimeNs != opts.ExpectedFileModTimeNs {
			return result, dto.NewAppError(
				dto.ErrPlanInvalidated,
				"所选数据文件修改时间在预览后已发生变化，为确保安全已拒绝导入，请重新预览",
				fmt.Sprintf("expected_mtime=%s actual_mtime=%s", opts.ExpectedFileModTimeNs, actualModTimeNs),
			)
		}
		if opts.ExpectedFileHeadSHA256 != "" {
			headHash, hErr := hashOpenedFileHead(f)
			if hErr != nil {
				return result, dto.NewAppError(dto.ErrInternal, "校验导入文件摘要失败", hErr.Error())
			}
			if !strings.EqualFold(headHash, opts.ExpectedFileHeadSHA256) {
				return result, dto.NewAppError(
					dto.ErrPlanInvalidated,
					"所选数据文件内容在预览后已发生变更，为确保安全已拒绝导入，请重新预览",
					fmt.Sprintf("expected_sha256=%s actual_sha256=%s", opts.ExpectedFileHeadSHA256, headHash),
				)
			}
		}
	}

	isCanceled := func() bool {
		if opts.CancelRequested != nil && opts.CancelRequested.Load() {
			return true
		}
		return ctx.Err() != nil
	}
	wasAbortedFallback := func() bool {
		return opts.AbortedViaFallback != nil && opts.AbortedViaFallback.Load()
	}

	if isCanceled() {
		result.Status = dto.TransferStatusCanceled
		result.DurationMs = time.Since(start).Milliseconds()
		return result, nil
	}

	var (
		rowsProcessed int64
		rowsImported  int64
		failedRows    int64
		currentLine   int64
		lastEmit      time.Time
		oraTx         driver.OracleDataImportTx
		inTx          bool
		committed     bool
		stopped       bool
		txInspector   driver.TxStateInspector
		hasTxInsp     bool
		rbCounter     driver.RollbackCounter
		hasRBCounter  bool
	)
	txInspector, hasTxInsp = conn.(driver.TxStateInspector)
	rbCounter, hasRBCounter = conn.(driver.RollbackCounter)

	rollbackTx := func() (rolledBack bool, incomplete bool) {
		if !inTx {
			return false, false
		}
		inTx = false
		rbCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if dialect == dto.EngineOracle && oraTx != nil {
			return oraTx.Rollback(rbCtx) == nil, false
		}
		if qExec == nil {
			return false, false
		}
		rbSQL := "ROLLBACK"
		if dialect == dto.EngineMySQL || dialect == dto.EngineMariaDB {
			rbSQL = "ROLLBACK AND NO CHAIN NO RELEASE"
		}
		var rbErr error
		if ctxExec, ok := conn.(driver.ContextExecutor); ok {
			_, rbErr = ctxExec.ExecWithContext(rbCtx, driver.BoundStatement{SQL: rbSQL})
		} else {
			_, rbErr = qExec.Exec(rbCtx, driver.BoundStatement{SQL: rbSQL})
		}
		if rbErr != nil {
			if aborter, ok := conn.(driver.InFlightAborter); ok {
				aborter.AbortInFlight()
			}
			return false, false
		}
		if dialect == dto.EngineMySQL || dialect == dto.EngineMariaDB {
			if hasMySQLIncompleteRollbackWarning(rbCtx, qExec) {
				return false, true
			}
		}
		return true, false
	}

	rollbackAndMarkError := func() dto.StepOutcome {
		rolledBack, incomplete := rollbackTx()
		rowsImported = 0
		if incomplete {
			result.RequireInspectDDL = true
			result.SnapshotWarnings = append(
				result.SnapshotWarnings,
				"MySQL/MariaDB 回滚返回警告 1196 (ER_WARNING_NOT_COMPLETE_ROLLBACK): 存在未能回滚的非事务表变更，请先核对数据库状态后再重试",
			)
			return dto.StepFailed
		}
		if rolledBack {
			result.TxRolledBackOnError = true
			return dto.StepRolledBack
		}
		return dto.StepFailed
	}

	rollbackAndMarkCancel := func() {
		rolledBack, incomplete := rollbackTx()
		rowsImported = 0
		if incomplete {
			result.RequireInspectDDL = true
			result.SnapshotWarnings = append(
				result.SnapshotWarnings,
				"MySQL/MariaDB 取消回滚返回警告 1196 (ER_WARNING_NOT_COMPLETE_ROLLBACK): 存在未能回滚的非事务表变更，请先核对数据库状态后再重试",
			)
			return
		}
		if rolledBack {
			result.UncommittedTxRolledBack = true
		}
	}

	defer func() {
		if !committed {
			if inTx {
				_, _ = rollbackTx()
			} else if dialect == dto.EngineOracle && oraTx != nil {
				// Always release OracleDataImportTx's active slot (no-op if already finished;
				// sends zero wire bytes if Conn was aborted/closed on outcome_unknown) so
				// subsequent lease.Release() -> Conn.Close() can never deadlock.
				rbCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				_ = oraTx.Rollback(rbCtx)
				cancel()
			}
		}
	}()

	qualTable := QualifyTable(dialect, db, schema, opts.Table)

	// For MySQL / MariaDB, open the write transaction and acquire a transaction-scoped
	// SHARED_READ metadata lock (MDL) BEFORE reading information_schema storage engine
	// and column metadata, closing the TOCTOU window against concurrent ALTER TABLE ... ENGINE=MyISAM.
	if dialect == dto.EngineMySQL || dialect == dto.EngineMariaDB {
		if _, initErr := qExec.Exec(ctx, driver.BoundStatement{SQL: "SET SESSION autocommit = 1"}); initErr != nil {
			if isCanceled() {
				result.Status = dto.TransferStatusCanceled
				result.DurationMs = time.Since(start).Milliseconds()
				return result, nil
			}
			return result, wrapDriverErr(conn, initErr, "初始化 MySQL/MariaDB 导入会话 autocommit=1 失败")
		}
		if _, bErr := qExec.Exec(ctx, driver.BoundStatement{SQL: "START TRANSACTION"}); bErr != nil {
			if isCanceled() {
				result.Status = dto.TransferStatusCanceled
				result.DurationMs = time.Since(start).Milliseconds()
				return result, nil
			}
			return result, wrapDriverErr(conn, bErr, "开启 MySQL/MariaDB 数据导入事务失败")
		}
		inTx = true
		mdlStream, mdlErr := qExec.Query(ctx, driver.BoundStatement{SQL: fmt.Sprintf("SELECT 1 FROM %s WHERE 1 = 0", qualTable)})
		if mdlErr != nil {
			if isCanceled() {
				result.Status = dto.TransferStatusCanceled
				result.DurationMs = time.Since(start).Milliseconds()
				return result, nil
			}
			return result, wrapDriverErr(conn, mdlErr, "获取 MySQL/MariaDB 目标表元数据锁失败")
		}
		if mdlStream != nil {
			_, _, nextErr := mdlStream.Next(nil)
			closeErr := mdlStream.Close()
			if nextErr != nil {
				if isCanceled() {
					result.Status = dto.TransferStatusCanceled
					result.DurationMs = time.Since(start).Milliseconds()
					return result, nil
				}
				return result, wrapDriverErr(conn, nextErr, "读取 MySQL/MariaDB 元数据锁查询结果失败")
			}
			if closeErr != nil {
				if isCanceled() {
					result.Status = dto.TransferStatusCanceled
					result.DurationMs = time.Since(start).Milliseconds()
					return result, nil
				}
				return result, wrapDriverErr(conn, closeErr, "关闭 MySQL/MariaDB 元数据锁查询结果失败")
			}
		}
	}

	// Validate target columns against live table metadata BEFORE writing any rows!
	// Rejects missing tables, views, read-only tables, non-transactional tables,
	// generated columns (VIRTUAL/STORED), and GENERATED ALWAYS identity columns upfront.
	targetCols, metaErr := inspectAndValidateImportTargetColumns(ctx, conn, dialect, db, schema, opts.Table, activeMappings)
	if metaErr != nil {
		if isCanceled() {
			result.Status = dto.TransferStatusCanceled
			result.DurationMs = time.Since(start).Milliseconds()
			return result, nil
		}
		return result, wrapDriverErr(conn, metaErr, "校验导入目标表列元数据失败")
	}

	targetColNames := make([]string, len(targetCols))
	for i, c := range targetCols {
		targetColNames[i] = c.Name
	}

	maxRowBytes := opts.MaxRowBytes
	if maxRowBytes <= 0 {
		maxRowBytes = DataImportMaxRowBytes
	}

	// Prepare streaming file reader (auto-stripping UTF-8 BOM across all 3 formats).
	cr := &countingReader{r: f}
	br := bufio.NewReaderSize(cr, 64*1024)
	if bom, peekErr := br.Peek(3); peekErr == nil && len(bom) == 3 && bom[0] == 0xEF && bom[1] == 0xBB && bom[2] == 0xBF {
		_, _ = br.Discard(3)
	}

	// For CSV with HasHeader, parse header upfront BEFORE starting a DB write transaction so
	// missing mapped columns fail fast without opening any write lock.
	var (
		csvBounded *rowBoundedReader
		csvReader  *csv.Reader
		csvColIdx  []int
	)
	if opts.Format == dto.DataFormatCSV {
		csvBounded = newRowBoundedReader(br, maxRowBytes)
		csvReader = csv.NewReader(csvBounded)
		csvReader.Comma = effComma
		csvReader.FieldsPerRecord = -1
		if opts.HasHeader {
			hdr, hErr := csvReader.Read()
			if errors.Is(hErr, io.EOF) {
				result.Status = dto.TransferStatusSucceeded
				result.DurationMs = time.Since(start).Milliseconds()
				return result, nil
			}
			if hErr != nil {
				if errors.Is(hErr, errImportRowTooLarge) {
					return result, dto.NewAppError(dto.ErrStatementTooLarge, fmt.Sprintf("CSV 表头行大小超过单行上限 (%d 字节)", maxRowBytes), "")
				}
				return result, dto.NewAppError(dto.ErrInvalidArgument, "解析 CSV 表头行失败", hErr.Error())
			}
			_, hdrIndex, dupErr := normalizeAndValidateCSVHeaders(hdr)
			if dupErr != nil {
				return result, dupErr
			}
			csvColIdx = make([]int, len(activeMappings))
			for i, m := range activeMappings {
				idx, ok := hdrIndex[m.SourceColumn]
				if !ok {
					return result, dto.NewAppError(
						dto.ErrInvalidArgument,
						fmt.Sprintf("CSV 表头中找不到映射源列 %q，请重新预览文件", m.SourceColumn),
						m.SourceColumn,
					)
				}
				csvColIdx[i] = idx
			}
		} else {
			csvColIdx = make([]int, len(activeMappings))
			for i, m := range activeMappings {
				idx, ok := parseHeaderlessCSVColumnIndex(m.SourceColumn)
				if !ok {
					return result, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("无效的无表头 CSV 列索引 %q", m.SourceColumn), m.SourceColumn)
				}
				csvColIdx[i] = idx
			}
		}
	}

	// PostgreSQL COPY FROM rejects tables with active row-level security (SQLSTATE 0A000).
	// Probe pg_catalog.row_security_active(oid) before starting the write transaction and fall
	// back to atomic parameterized batch INSERT when RLS is active for the current role.
	if dialect == dto.EnginePostgres && useFastCopy {
		rlsActive, rlsErr := isPostgresRowSecurityActive(ctx, qExec, schema, opts.Table)
		if rlsErr != nil {
			if isCanceled() {
				result.Status = dto.TransferStatusCanceled
				result.DurationMs = time.Since(start).Milliseconds()
				return result, nil
			}
		} else if rlsActive {
			useFastCopy = false
		}
	}

	emitProgress := func(status dto.TransferStatus, force bool) {
		if opts.OnProgress == nil {
			return
		}
		now := time.Now()
		if !force && !lastEmit.IsZero() && now.Sub(lastEmit) < 100*time.Millisecond {
			return
		}
		lastEmit = now
		opts.OnProgress(dto.TransferProgressEvent{
			TaskID:         opts.TaskID,
			Kind:           dto.TransferKindImportData,
			Status:         status,
			CurrentObject:  opts.Table,
			TotalTables:    1,
			RowsProcessed:  rowsProcessed,
			FailedRows:     failedRows,
			BytesProcessed: cr.read.Load(),
			TotalBytes:     totalBytes,
			CurrentLine:    int(currentLine),
		})
	}
	emitProgress(dto.TransferStatusRunning, true)

	appendRowErr := func(rowNum, line int64, code dto.ErrorCode, msg string, outcome dto.StepOutcome) {
		if len(result.RowErrors) >= DataImportMaxErrorDetails {
			return
		}
		result.RowErrors = append(result.RowErrors, dto.ImportRowError{
			RowNumber: rowNum,
			Line:      line,
			Message:   msg,
			ErrorCode: code,
			Outcome:   outcome,
		})
	}

	// Open dialect-appropriate write transaction (MySQL/MariaDB already opened with MDL above).
	if !inTx {
		if dialect == dto.EngineOracle {
			oraCols := make([]driver.OracleDataImportColumn, len(targetCols))
			for i, c := range targetCols {
				dt := c.NativeType
				if dt == "" {
					dt = c.DataType
				}
				oraCols[i] = driver.OracleDataImportColumn{Name: c.Name, DataType: dt}
			}
			var bErr error
			oraTx, bErr = oraImporter.BeginDataImport(ctx, driver.OracleDataImportTarget{
				Database: db,
				Schema:   schema,
				Table:    opts.Table,
				Columns:  oraCols,
			}, false)
			if bErr != nil {
				if isCanceled() {
					result.Status = dto.TransferStatusCanceled
					result.DurationMs = time.Since(start).Milliseconds()
					return result, nil
				}
				return result, wrapDriverErr(conn, bErr, "开启 Oracle 数据导入事务失败")
			}
			inTx = true
		} else if dialect == dto.EnginePostgres {
			if _, bErr := qExec.Exec(ctx, driver.BoundStatement{SQL: "BEGIN"}); bErr != nil {
				if isCanceled() {
					result.Status = dto.TransferStatusCanceled
					result.DurationMs = time.Since(start).Milliseconds()
					return result, nil
				}
				return result, wrapDriverErr(conn, bErr, "开启 PostgreSQL 数据导入事务失败")
			}
			inTx = true
		} else if dialect == dto.EngineSQLite {
			if _, bErr := qExec.Exec(ctx, driver.BoundStatement{SQL: "BEGIN IMMEDIATE"}); bErr != nil {
				if isCanceled() {
					result.Status = dto.TransferStatusCanceled
					result.DurationMs = time.Since(start).Milliseconds()
					return result, nil
				}
				return result, wrapDriverErr(conn, bErr, "开启 SQLite 数据导入事务失败")
			}
			inTx = true
		} else {
			// Generic / fake dialect
			if _, bErr := qExec.Exec(ctx, driver.BoundStatement{SQL: "BEGIN"}); bErr != nil {
				if isCanceled() {
					result.Status = dto.TransferStatusCanceled
					result.DurationMs = time.Since(start).Milliseconds()
					return result, nil
				}
				return result, wrapDriverErr(conn, bErr, "开启数据导入事务失败")
			}
			inTx = true
		}
	}

	// Effective batch cap accounting for parameterized placeholder limits on multi-row INSERT.
	batchLimit := effBatchRows
	if dialect != dto.EngineOracle && !useFastCopy {
		maxByParams := maxParameterizedPlaceholders / len(targetCols)
		if maxByParams < 1 {
			maxByParams = 1
		}
		if batchLimit > maxByParams {
			batchLimit = maxByParams
		}
	}

	quotedColList := make([]string, len(targetCols))
	for i, c := range targetCols {
		quotedColList[i] = QuoteIdent(dialect, c.Name)
	}
	joinedCols := strings.Join(quotedColList, ", ")

	var (
		batchVals  [][]any
		batchMeta  []importRowMeta
		batchBytes int
	)

	handleWriteFailure := func(meta importRowMeta, execErr error, writeSent bool) error {
		classified := conn.ClassifyError(execErr, inTx)
		fallbackAborted := wasAbortedFallback()
		definitive := isDefinitiveImportServerOutcome(dialect, execErr, classified, fallbackAborted)

		// Priority 1: outcome_unknown (STRICTLY higher priority than canceled!).
		if writeSent && !definitive {
			failedRows++
			result.Status = dto.TransferStatusOutcomeUnknown
			result.RequireInspectDDL = true
			result.UnknownStmtIndex = int(meta.RowNumber)
			result.UnknownStmtLine = int(meta.Line)
			msg := "导入数据已发送至数据库但未收到明确最终结果，请先核对目标表状态，切勿盲目重试"
			if classified != nil && classified.Message != "" {
				msg = classified.Message
			}
			appendRowErr(meta.RowNumber, meta.Line, dto.ErrCommitOutcomeUnknown, msg, dto.StepOutcomeUnknown)
			inTx = false // Connection may be broken; do not overwrite unknown state with rollback.
			stopped = true
			return errStopDataImport
		}

		// Priority 2: canceled (pre-send cancel or server-confirmed cancel e.g. PG 57014 / MySQL 1317 / SQLite interrupt).
		if isCanceled() && (!writeSent || (definitive && classified != nil && classified.Code == dto.ErrStatementCanceled)) {
			rolledBack, incomplete := rollbackTx()
			rowsImported = 0
			if incomplete {
				result.RequireInspectDDL = true
				result.SnapshotWarnings = append(
					result.SnapshotWarnings,
					"MySQL/MariaDB 取消回滚返回警告 1196 (ER_WARNING_NOT_COMPLETE_ROLLBACK): 存在未能回滚的非事务表变更，请先核对数据库状态后再重试",
				)
			} else if rolledBack {
				result.TxRolledBackOnError = true
			}
			result.Status = dto.TransferStatusCanceled
			stopped = true
			return errStopDataImport
		}

		// Priority 3: definitive server/validation error.
		errCode, errMsg := extractImportErrorInfo(execErr, classified)
		failedRows++
		if !opts.ContinueOnError {
			outcome := rollbackAndMarkError()
			appendRowErr(meta.RowNumber, meta.Line, errCode, errMsg, outcome)
			result.Status = dto.TransferStatusFailed
			stopped = true
			return errStopDataImport
		}

		// ContinueOnError == true: verify connection health and live transaction survival.
		connHealthy := !fallbackAborted &&
			errCode != dto.ErrSessionLost &&
			errCode != dto.ErrConnectionFailed &&
			errCode != dto.ErrTunnelFailed &&
			errCode != dto.ErrCommitOutcomeUnknown

		if !connHealthy || !definitive || isCanceled() {
			outcome := dto.StepFailed
			if connHealthy {
				outcome = rollbackAndMarkError()
			} else {
				rowsImported = 0
			}
			appendRowErr(meta.RowNumber, meta.Line, errCode, errMsg, outcome)
			result.Status = dto.TransferStatusFailed
			stopped = true
			return errStopDataImport
		}

		appendRowErr(meta.RowNumber, meta.Line, errCode, errMsg, dto.StepFailed)
		return nil
	}

	// handleTxControlFailure handles failures of transaction/savepoint control statements
	// (SAVEPOINT, ROLLBACK TO SAVEPOINT, RELEASE SAVEPOINT). Unlike per-row data errors under
	// ContinueOnError, a tx-control failure leaves savepoint/transaction state untrustworthy
	// and must ALWAYS abort and roll back (or mark outcome_unknown), never continue to later rows.
	handleTxControlFailure := func(meta importRowMeta, execErr error, writeSent bool, countFailedRow bool) error {
		classified := conn.ClassifyError(execErr, inTx)
		fallbackAborted := wasAbortedFallback()
		definitive := isDefinitiveImportServerOutcome(dialect, execErr, classified, fallbackAborted)

		// Priority 1: outcome_unknown (STRICTLY higher priority than canceled!).
		if writeSent && !definitive {
			if countFailedRow {
				failedRows++
			}
			result.Status = dto.TransferStatusOutcomeUnknown
			result.RequireInspectDDL = true
			result.UnknownStmtIndex = int(meta.RowNumber)
			result.UnknownStmtLine = int(meta.Line)
			msg := "事务控制语句已发送至数据库但未收到明确最终结果，请先核对目标表状态，切勿盲目重试"
			if classified != nil && classified.Message != "" {
				msg = classified.Message
			}
			appendRowErr(meta.RowNumber, meta.Line, dto.ErrCommitOutcomeUnknown, msg, dto.StepOutcomeUnknown)
			inTx = false
			stopped = true
			return errStopDataImport
		}

		// Priority 2: canceled (pre-send cancel or server-confirmed cancel).
		if isCanceled() && (!writeSent || (definitive && classified != nil && classified.Code == dto.ErrStatementCanceled)) {
			rollbackAndMarkCancel()
			result.Status = dto.TransferStatusCanceled
			stopped = true
			return errStopDataImport
		}

		// Priority 3: definitive tx-control failure -> abort & roll back enclosing transaction.
		errCode, errMsg := extractImportErrorInfo(execErr, classified)
		if countFailedRow {
			failedRows++
		}
		connHealthy := !fallbackAborted &&
			errCode != dto.ErrSessionLost &&
			errCode != dto.ErrConnectionFailed &&
			errCode != dto.ErrTunnelFailed &&
			errCode != dto.ErrCommitOutcomeUnknown
		outcome := dto.StepFailed
		if connHealthy {
			outcome = rollbackAndMarkError()
		} else {
			inTx = false
			rowsImported = 0
		}
		appendRowErr(meta.RowNumber, meta.Line, errCode, errMsg, outcome)
		result.Status = dto.TransferStatusFailed
		stopped = true
		return errStopDataImport
	}

	flushBatch := func() error {
		if len(batchVals) == 0 {
			return nil
		}
		if isCanceled() {
			rollbackAndMarkCancel()
			result.Status = dto.TransferStatusCanceled
			stopped = true
			return errStopDataImport
		}

		if dialect == dto.EngineOracle {
			inserted, failedIdx, execErr := oraTx.InsertRows(ctx, batchVals)
			writeSent := conn.WriteSent()
			if execErr != nil {
				meta := batchMeta[0]
				if failedIdx >= 0 && failedIdx < len(batchMeta) {
					meta = batchMeta[failedIdx]
				}
				return handleWriteFailure(meta, execErr, writeSent)
			}
			rowsImported += inserted
		} else if useFastCopy {
			nCopied, copyErr := bulkImporter.CopyFromRows(ctx, schema, opts.Table, targetColNames, batchVals)
			writeSent := conn.WriteSent()
			if copyErr != nil {
				return handleWriteFailure(batchMeta[0], copyErr, writeSent)
			}
			result.UsedFastCopy = true
			rowsImported += nCopied
		} else {
			stmt := buildBatchInsertStatement(dialect, qualTable, joinedCols, len(targetCols), batchVals)
			conn.ResetWireTracker()
			fact, execErr := qExec.Exec(ctx, stmt)
			writeSent := conn.WriteSent()
			if execErr != nil {
				return handleWriteFailure(batchMeta[0], execErr, writeSent)
			}
			if dialect == dto.EngineSQLite {
				if fact.AffectedRows > 0 {
					rowsImported += fact.AffectedRows
				}
			} else {
				rowsImported += int64(len(batchVals))
			}
		}

		batchVals = batchVals[:0]
		batchMeta = batchMeta[:0]
		batchBytes = 0
		emitProgress(dto.TransferStatusRunning, false)
		return nil
	}

	insertSingleContinueRow := func(meta importRowMeta, vals []any) error {
		if isCanceled() {
			rollbackAndMarkCancel()
			result.Status = dto.TransferStatusCanceled
			stopped = true
			return errStopDataImport
		}

		if dialect == dto.EngineOracle {
			execErr := oraTx.InsertRow(ctx, vals)
			writeSent := conn.WriteSent()
			if execErr != nil {
				return handleWriteFailure(meta, execErr, writeSent)
			}
			rowsImported++
			emitProgress(dto.TransferStatusRunning, false)
			return nil
		}

		if dialect == dto.EnginePostgres || dialect == dto.EngineSQLite {
			var rbBefore uint64
			if hasRBCounter {
				rbBefore = rbCounter.RollbackCount()
			}
			conn.ResetWireTracker()
			if _, spErr := qExec.Exec(ctx, driver.BoundStatement{SQL: "SAVEPOINT hesper_row_ins"}); spErr != nil {
				return handleTxControlFailure(meta, spErr, conn.WriteSent(), true)
			}
			stmt := buildSingleInsertStatement(dialect, qualTable, joinedCols, vals)
			conn.ResetWireTracker()
			fact, execErr := qExec.Exec(ctx, stmt)
			writeSent := conn.WriteSent()
			if execErr != nil {
				// Capture WriteSent() BEFORE issuing ROLLBACK TO SAVEPOINT!
				if stopErr := handleWriteFailure(meta, execErr, writeSent); stopErr != nil {
					return stopErr
				}
				// Verify the enclosing transaction was NOT implicitly rolled back
				// (e.g. SQLite ON CONFLICT ROLLBACK constraint/trigger).
				if hasRBCounter && rbCounter.RollbackCount() != rbBefore {
					inTx = false
					rowsImported = 0
					result.TxRolledBackOnError = true
					result.Status = dto.TransferStatusFailed
					stopped = true
					return errStopDataImport
				}
				if dialect == dto.EngineSQLite && hasTxInsp {
					probeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					txState, stErr := txInspector.InspectTxState(probeCtx)
					cancel()
					if stErr != nil || txState != driver.ConnTxInTx {
						if txState == driver.ConnTxIdle {
							inTx = false
							result.TxRolledBackOnError = true
						}
						rowsImported = 0
						result.Status = dto.TransferStatusFailed
						stopped = true
						return errStopDataImport
					}
				}
				conn.ResetWireTracker()
				if _, rbErr := qExec.Exec(ctx, driver.BoundStatement{SQL: "ROLLBACK TO SAVEPOINT hesper_row_ins"}); rbErr != nil {
					return handleTxControlFailure(meta, rbErr, conn.WriteSent(), false)
				}
				conn.ResetWireTracker()
				if _, relErr := qExec.Exec(ctx, driver.BoundStatement{SQL: "RELEASE SAVEPOINT hesper_row_ins"}); relErr != nil {
					return handleTxControlFailure(meta, relErr, conn.WriteSent(), false)
				}
				emitProgress(dto.TransferStatusRunning, false)
				return nil
			}
			conn.ResetWireTracker()
			if _, relErr := qExec.Exec(ctx, driver.BoundStatement{SQL: "RELEASE SAVEPOINT hesper_row_ins"}); relErr != nil {
				return handleTxControlFailure(meta, relErr, conn.WriteSent(), true)
			}
			if dialect == dto.EngineSQLite {
				if fact.AffectedRows > 0 {
					rowsImported += fact.AffectedRows
				}
			} else {
				rowsImported++
			}
			emitProgress(dto.TransferStatusRunning, false)
			return nil
		}

		// MySQL / MariaDB / fake: single-row parameterized INSERT inside tx.
		var rbBefore uint64
		if hasRBCounter {
			rbBefore = rbCounter.RollbackCount()
		}
		stmt := buildSingleInsertStatement(dialect, qualTable, joinedCols, vals)
		conn.ResetWireTracker()
		_, execErr := qExec.Exec(ctx, stmt)
		writeSent := conn.WriteSent()
		if execErr != nil {
			if stopErr := handleWriteFailure(meta, execErr, writeSent); stopErr != nil {
				return stopErr
			}
			// Verify the enclosing transaction was NOT implicitly rolled back (e.g. MySQL deadlock 1213).
			if hasRBCounter && rbCounter.RollbackCount() != rbBefore {
				inTx = false
				rowsImported = 0
				result.TxRolledBackOnError = true
				result.Status = dto.TransferStatusFailed
				stopped = true
				return errStopDataImport
			}
			if hasTxInsp {
				probeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				txState, stErr := txInspector.InspectTxState(probeCtx)
				cancel()
				if stErr != nil || txState != driver.ConnTxInTx {
					if txState == driver.ConnTxIdle {
						inTx = false
						result.TxRolledBackOnError = true
					}
					rowsImported = 0
					result.Status = dto.TransferStatusFailed
					stopped = true
					return errStopDataImport
				}
			}
			emitProgress(dto.TransferStatusRunning, false)
			return nil
		}

		rowsImported++
		emitProgress(dto.TransferStatusRunning, false)
		return nil
	}

	handleRowParseError := func(meta importRowMeta, code dto.ErrorCode, msg string, fatal bool) error {
		failedRows++
		if !opts.ContinueOnError || fatal {
			outcome := rollbackAndMarkError()
			appendRowErr(meta.RowNumber, meta.Line, code, msg, outcome)
			result.Status = dto.TransferStatusFailed
			stopped = true
			return errStopDataImport
		}
		appendRowErr(meta.RowNumber, meta.Line, code, msg, dto.StepFailed)
		emitProgress(dto.TransferStatusRunning, false)
		return nil
	}

	dispatchParsedRow := func(meta importRowMeta, cells []parsedCell) error {
		vals := make([]any, len(targetCols))
		estBytes := 0
		for i, col := range targetCols {
			v, bErr := bindImportCellValue(dialect, col, cells[i])
			if bErr != nil {
				var ae *dto.AppError
				code := dto.ErrInvalidArgument
				msg := bErr.Error()
				if errors.As(bErr, &ae) && ae != nil {
					if ae.Code != "" {
						code = ae.Code
					}
					if ae.Message != "" {
						msg = ae.Message
					}
				}
				return handleRowParseError(meta, code, msg, false)
			}
			vals[i] = v
			estBytes += estimateArgBytes(v)
		}

		if opts.ContinueOnError {
			return insertSingleContinueRow(meta, vals)
		}

		if len(batchVals) > 0 && (len(batchVals) >= batchLimit || batchBytes+estBytes > DataImportMaxBatchBytes) {
			if err := flushBatch(); err != nil {
				return err
			}
		}
		batchVals = append(batchVals, vals)
		batchMeta = append(batchMeta, meta)
		batchBytes += estBytes
		if len(batchVals) >= batchLimit || batchBytes >= DataImportMaxBatchBytes {
			return flushBatch()
		}
		return nil
	}

	// Stream rows according to file format.
	var streamErr error
	switch opts.Format {
	case dto.DataFormatCSV:
		streamErr = streamImportCSV(
			csvReader, csvBounded, maxRowBytes, csvColIdx,
			opts.NullToken, opts.EmptyStringAsNull,
			isCanceled,
			&rowsProcessed, &currentLine,
			dispatchParsedRow, handleRowParseError,
		)

	case dto.DataFormatJSONArray:
		streamErr = streamImportJSONArray(
			br, maxRowBytes, activeMappings,
			isCanceled,
			&rowsProcessed, &currentLine,
			dispatchParsedRow, handleRowParseError,
		)

	case dto.DataFormatNDJSON:
		streamErr = streamImportNDJSON(
			br, maxRowBytes, activeMappings,
			isCanceled,
			&rowsProcessed, &currentLine,
			dispatchParsedRow, handleRowParseError,
		)
	}

	if streamErr != nil && !errors.Is(streamErr, errStopDataImport) {
		if isCanceled() && !stopped {
			rollbackAndMarkCancel()
			result.Status = dto.TransferStatusCanceled
			stopped = true
		} else if !stopped {
			_ = handleRowParseError(
				importRowMeta{RowNumber: rowsProcessed + 1, Line: currentLine},
				dto.ErrInvalidArgument,
				streamErr.Error(),
				true,
			)
		}
	}

	if !stopped {
		if isCanceled() {
			rollbackAndMarkCancel()
			result.Status = dto.TransferStatusCanceled
			stopped = true
		}
	}

	// Flush remaining buffered batch rows when !ContinueOnError.
	if !stopped && !opts.ContinueOnError {
		if err := flushBatch(); err != nil && !errors.Is(err, errStopDataImport) {
			_ = handleRowParseError(importRowMeta{RowNumber: rowsProcessed, Line: currentLine}, dto.ErrInternal, err.Error(), true)
		}
	}

	// Commit transaction (unless already stopped or canceled).
	if !stopped {
		if isCanceled() {
			rollbackAndMarkCancel()
			result.Status = dto.TransferStatusCanceled
			stopped = true
		} else if inTx {
			if dialect == dto.EngineOracle {
				commitRes := oraTx.Commit(ctx)
				inTx = false
				switch commitRes.Outcome {
				case driver.CommitOutcomeCommitted:
					committed = true
				case driver.CommitOutcomeUnknown:
					result.Status = dto.TransferStatusOutcomeUnknown
					result.RequireInspectDDL = true
					msg := "事务提交已发出但未收到完整确认，请先核对目标表数据状态，切勿盲目重试"
					if commitRes.Err != nil && commitRes.Err.Message != "" {
						msg = commitRes.Err.Message
					}
					appendRowErr(rowsProcessed, currentLine, dto.ErrCommitOutcomeUnknown, msg, dto.StepOutcomeUnknown)
					stopped = true
				default:
					rowsImported = 0
					if isCanceled() && commitRes.Err != nil && commitRes.Err.Code == dto.ErrStatementCanceled {
						if !strings.Contains(commitRes.Err.Detail, "cleanup rollback failed") {
							result.UncommittedTxRolledBack = true
						}
						result.Status = dto.TransferStatusCanceled
						stopped = true
						break
					}
					failedRows++
					msg := "提交 Oracle 数据导入事务失败"
					code := dto.ErrTxAborted
					if commitRes.Err != nil {
						if commitRes.Err.Code != "" {
							code = commitRes.Err.Code
						}
						if commitRes.Err.Message != "" {
							msg = commitRes.Err.Message
						}
					}
					appendRowErr(rowsProcessed, currentLine, code, msg, dto.StepRolledBack)
					result.Status = dto.TransferStatusFailed
					stopped = true
				}
			} else {
				conn.ResetWireTracker()
				commitFact, commitErr := qExec.Exec(ctx, driver.BoundStatement{SQL: "COMMIT"})
				commitWriteSent := conn.WriteSent()
				if commitErr == nil && dialect == dto.EnginePostgres && strings.EqualFold(strings.TrimSpace(commitFact.CommandTag), "ROLLBACK") {
					inTx = false
					rowsImported = 0
					failedRows++
					result.TxRolledBackOnError = true
					appendRowErr(
						rowsProcessed,
						currentLine,
						dto.ErrTxAborted,
						"PostgreSQL 在 COMMIT 时返回 ROLLBACK，事务已回滚，数据未持久化",
						dto.StepRolledBack,
					)
					result.Status = dto.TransferStatusFailed
					stopped = true
				} else if commitErr == nil {
					inTx = false
					committed = true
				} else {
					classified := conn.ClassifyError(commitErr, true)
					fallbackAborted := wasAbortedFallback()
					definitiveNotCommitted := isDefinitiveCommitNotCommitted(dialect, commitErr, classified, fallbackAborted)
					if commitWriteSent && !definitiveNotCommitted {
						inTx = false
						result.Status = dto.TransferStatusOutcomeUnknown
						result.RequireInspectDDL = true
						msg := "事务提交已发出但未收到完整确认，请先核对目标表数据状态，切勿盲目重试"
						if classified != nil && classified.Message != "" {
							msg = classified.Message
						}
						appendRowErr(rowsProcessed, currentLine, dto.ErrCommitOutcomeUnknown, msg, dto.StepOutcomeUnknown)
						stopped = true
					} else if isCanceled() && !commitWriteSent {
						rollbackAndMarkCancel()
						result.Status = dto.TransferStatusCanceled
						stopped = true
					} else {
						outcome := rollbackAndMarkError()
						inTx = false
						failedRows++
						code, msg := extractImportErrorInfo(commitErr, classified)
						appendRowErr(rowsProcessed, currentLine, code, msg, outcome)
						result.Status = dto.TransferStatusFailed
						stopped = true
					}
				}
			}
		}
	}

	if !stopped && result.Status == "" {
		if failedRows > 0 && rowsImported > 0 {
			result.Status = dto.TransferStatusPartialFailed
		} else if failedRows > 0 && rowsImported == 0 {
			result.Status = dto.TransferStatusFailed
		} else {
			result.Status = dto.TransferStatusSucceeded
		}
	}

	result.RowsImported = rowsImported
	result.FailedRows = failedRows
	result.DurationMs = time.Since(start).Milliseconds()
	emitProgress(result.Status, true)
	return result, nil
}

func streamImportCSV(
	r *csv.Reader,
	bounded *rowBoundedReader,
	maxRowBytes int,
	colIdx []int,
	nullToken string,
	emptyAsNull bool,
	isCanceled func() bool,
	rowsProcessed *int64,
	currentLine *int64,
	dispatch func(importRowMeta, []parsedCell) error,
	onParseErr func(importRowMeta, dto.ErrorCode, string, bool) error,
) error {
	for {
		if isCanceled() {
			return context.Canceled
		}
		bounded.Reset(maxRowBytes)
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			*rowsProcessed++
			lineNum := *currentLine + 1
			var pe *csv.ParseError
			if errors.As(err, &pe) && pe.StartLine > 0 {
				lineNum = int64(pe.StartLine)
			}
			*currentLine = lineNum
			meta := importRowMeta{RowNumber: *rowsProcessed, Line: lineNum}
			if errors.Is(err, errImportRowTooLarge) {
				return onParseErr(
					meta,
					dto.ErrStatementTooLarge,
					fmt.Sprintf("CSV 第 %d 行大小超过单行上限 (%d 字节)", lineNum, maxRowBytes),
					true,
				)
			}
			if stopErr := onParseErr(meta, dto.ErrInvalidArgument, fmt.Sprintf("CSV 第 %d 行解析失败: %v", lineNum, err), false); stopErr != nil {
				return stopErr
			}
			continue
		}

		line, _ := r.FieldPos(0)
		if line > 0 {
			*currentLine = int64(line)
		}
		*rowsProcessed++
		meta := importRowMeta{RowNumber: *rowsProcessed, Line: *currentLine}

		cells := make([]parsedCell, len(colIdx))
		for i, srcIdx := range colIdx {
			if srcIdx >= len(rec) {
				if emptyAsNull || nullToken == "" {
					cells[i] = parsedCell{IsNull: true}
				} else {
					cells[i] = parsedCell{RawString: ""}
				}
				continue
			}
			raw := rec[srcIdx]
			if nullToken != "" && raw == nullToken {
				cells[i] = parsedCell{IsNull: true}
			} else if emptyAsNull && raw == "" {
				cells[i] = parsedCell{IsNull: true}
			} else {
				cells[i] = parsedCell{RawString: raw}
			}
		}

		if err := dispatch(meta, cells); err != nil {
			return err
		}
	}
}

func streamImportJSONArray(
	br *bufio.Reader,
	maxRowBytes int,
	mappings []dto.DataColumnMapping,
	isCanceled func() bool,
	rowsProcessed *int64,
	currentLine *int64,
	dispatch func(importRowMeta, []parsedCell) error,
	onParseErr func(importRowMeta, dto.ErrorCode, string, bool) error,
) error {
	lcr := &lineCountingReader{r: br, line: 1}
	bounded := newRowBoundedReader(lcr, maxRowBytes)
	dec := json.NewDecoder(bounded)
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		if errors.Is(err, errImportRowTooLarge) {
			return onParseErr(importRowMeta{RowNumber: 1, Line: lcr.line}, dto.ErrStatementTooLarge, fmt.Sprintf("JSON Array 起始内容超过单行上限 (%d 字节)", maxRowBytes), true)
		}
		return onParseErr(importRowMeta{RowNumber: 1, Line: lcr.line}, dto.ErrInvalidArgument, fmt.Sprintf("JSON Array 解析失败: %v", err), true)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '[' {
		return onParseErr(importRowMeta{RowNumber: 1, Line: lcr.line}, dto.ErrInvalidArgument, "JSON Array 文件必须以 '[' 开头", true)
	}

	srcIndex := make(map[string][]int, len(mappings))
	for i, m := range mappings {
		srcIndex[m.SourceColumn] = append(srcIndex[m.SourceColumn], i)
	}

	for dec.More() {
		if isCanceled() {
			return context.Canceled
		}
		bounded.Reset(maxRowBytes)
		startLine := lcr.line
		*currentLine = startLine

		fields, objErr := decodeOrderedJSONObject(dec)
		*rowsProcessed++
		meta := importRowMeta{RowNumber: *rowsProcessed, Line: startLine}

		if objErr != nil {
			if errors.Is(objErr, errImportRowTooLarge) {
				return onParseErr(meta, dto.ErrStatementTooLarge, fmt.Sprintf("JSON Array 第 %d 行对象超过单行上限 (%d 字节)", meta.RowNumber, maxRowBytes), true)
			}
			if errors.Is(objErr, errJSONElementNotObject) {
				if stopErr := onParseErr(meta, dto.ErrInvalidArgument, fmt.Sprintf("JSON Array 第 %d 条记录不是 JSON 对象", meta.RowNumber), false); stopErr != nil {
					return stopErr
				}
				continue
			}
			return onParseErr(meta, dto.ErrInvalidArgument, fmt.Sprintf("JSON Array 第 %d 条记录语法错误: %v", meta.RowNumber, objErr), true)
		}

		cells := make([]parsedCell, len(mappings))
		for i := range cells {
			cells[i] = parsedCell{IsNull: true}
		}
		for _, f := range fields {
			if idxs, ok := srcIndex[f.Key]; ok {
				for _, idx := range idxs {
					cells[idx] = f.Val
				}
			}
		}
		if err := dispatch(meta, cells); err != nil {
			return err
		}
	}

	bounded.Reset(maxRowBytes)
	endTok, endErr := dec.Token()
	if endErr != nil {
		return onParseErr(importRowMeta{RowNumber: *rowsProcessed, Line: lcr.line}, dto.ErrInvalidArgument, fmt.Sprintf("JSON Array 缺少闭合 ']': %v", endErr), true)
	}
	if d, ok := endTok.(json.Delim); !ok || d != ']' {
		return onParseErr(importRowMeta{RowNumber: *rowsProcessed, Line: lcr.line}, dto.ErrInvalidArgument, "JSON Array 缺少闭合 ']'", true)
	}
	if extraTok, extraErr := dec.Token(); !errors.Is(extraErr, io.EOF) {
		return onParseErr(importRowMeta{RowNumber: *rowsProcessed, Line: lcr.line}, dto.ErrInvalidArgument, fmt.Sprintf("JSON Array 末尾存在多余内容: %v", extraTok), true)
	}
	return nil
}

func streamImportNDJSON(
	br *bufio.Reader,
	maxRowBytes int,
	mappings []dto.DataColumnMapping,
	isCanceled func() bool,
	rowsProcessed *int64,
	currentLine *int64,
	dispatch func(importRowMeta, []parsedCell) error,
	onParseErr func(importRowMeta, dto.ErrorCode, string, bool) error,
) error {
	srcIndex := make(map[string][]int, len(mappings))
	for i, m := range mappings {
		srcIndex[m.SourceColumn] = append(srcIndex[m.SourceColumn], i)
	}

	var lineNum int64
	for {
		if isCanceled() {
			return context.Canceled
		}
		line, eof, err := readBoundedLine(br, maxRowBytes)
		if err != nil {
			lineNum++
			*currentLine = lineNum
			*rowsProcessed++
			meta := importRowMeta{RowNumber: *rowsProcessed, Line: lineNum}
			if errors.Is(err, errImportRowTooLarge) {
				if stopErr := onParseErr(meta, dto.ErrStatementTooLarge, fmt.Sprintf("NDJSON 第 %d 行大小超过单行上限 (%d 字节)", lineNum, maxRowBytes), false); stopErr != nil {
					return stopErr
				}
				if eof {
					return nil
				}
				continue
			}
			return onParseErr(meta, dto.ErrInternal, fmt.Sprintf("读取 NDJSON 第 %d 行失败: %v", lineNum, err), true)
		}
		if len(line) == 0 && eof {
			return nil
		}
		lineNum++
		*currentLine = lineNum
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if eof {
				return nil
			}
			continue
		}

		*rowsProcessed++
		meta := importRowMeta{RowNumber: *rowsProcessed, Line: lineNum}

		fields, decErr := decodeSingleNDJSONLine(trimmed)
		if decErr != nil {
			msg := fmt.Sprintf("NDJSON 第 %d 行解析失败: %v", lineNum, decErr)
			if errors.Is(decErr, errJSONElementNotObject) {
				msg = fmt.Sprintf("NDJSON 第 %d 行不是合法的 JSON 对象", lineNum)
			}
			if stopErr := onParseErr(meta, dto.ErrInvalidArgument, msg, false); stopErr != nil {
				return stopErr
			}
			if eof {
				return nil
			}
			continue
		}

		cells := make([]parsedCell, len(mappings))
		for i := range cells {
			cells[i] = parsedCell{IsNull: true}
		}
		for _, f := range fields {
			if idxs, ok := srcIndex[f.Key]; ok {
				for _, idx := range idxs {
					cells[idx] = f.Val
				}
			}
		}
		if err := dispatch(meta, cells); err != nil {
			return err
		}
		if eof {
			return nil
		}
	}
}

func readBoundedLine(br *bufio.Reader, maxBytes int) ([]byte, bool, error) {
	var out []byte
	exceeded := false
	for {
		frag, err := br.ReadSlice('\n')
		if !exceeded {
			if len(out)+len(frag) > maxBytes {
				exceeded = true
				out = nil
			} else {
				out = append(out, frag...)
			}
		}
		if err == nil {
			if exceeded {
				return nil, false, errImportRowTooLarge
			}
			return out, false, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if exceeded {
				return nil, true, errImportRowTooLarge
			}
			return out, true, nil
		}
		return nil, false, err
	}
}

type rowBoundedReader struct {
	r         io.Reader
	remaining int
}

func newRowBoundedReader(r io.Reader, limit int) *rowBoundedReader {
	return &rowBoundedReader{r: r, remaining: limit}
}

func (b *rowBoundedReader) Reset(limit int) {
	b.remaining = limit
}

func (b *rowBoundedReader) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		return 0, errImportRowTooLarge
	}
	if len(p) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.r.Read(p)
	b.remaining -= n
	if b.remaining <= 0 && err == nil {
		return n, nil
	}
	return n, err
}

type lineCountingReader struct {
	r    io.Reader
	line int64
}

func (l *lineCountingReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	for i := 0; i < n; i++ {
		if p[i] == '\n' {
			l.line++
		}
	}
	return n, err
}

func parseHeaderlessCSVColumnIndex(sourceCol string) (int, bool) {
	s := strings.TrimSpace(sourceCol)
	if strings.HasPrefix(strings.ToLower(s), "col_") {
		s = s[4:]
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, false
	}
	return n - 1, true
}

// hasMySQLIncompleteRollbackWarning queries SHOW WARNINGS after a MySQL/MariaDB ROLLBACK
// and returns true if warning 1196 (ER_WARNING_NOT_COMPLETE_ROLLBACK) is reported.
func hasMySQLIncompleteRollbackWarning(ctx context.Context, qExec driver.QueryExecutor) bool {
	if qExec == nil {
		return false
	}
	stream, err := qExec.Query(ctx, driver.BoundStatement{SQL: "SHOW WARNINGS"})
	if err != nil || stream == nil {
		return false
	}
	defer func() { _ = stream.Close() }()
	for {
		row, ok, nextErr := stream.Next(nil)
		if nextErr != nil || !ok {
			return false
		}
		if len(row) >= 2 && strings.TrimSpace(row[1].Text) == "1196" {
			return true
		}
	}
}

func isPostgresRowSecurityActive(ctx context.Context, qExec driver.QueryExecutor, schema, table string) (bool, error) {
	if qExec == nil || strings.TrimSpace(table) == "" {
		return false, nil
	}
	const rlsSQL = `SELECT COALESCE(pg_catalog.row_security_active(cls.oid), false)
FROM pg_catalog.pg_class cls
JOIN pg_catalog.pg_namespace n ON n.oid = cls.relnamespace
WHERE (($1 <> '' AND n.nspname = $1) OR ($1 = '' AND pg_catalog.pg_table_is_visible(cls.oid)))
  AND cls.relname = $2
  AND cls.relkind IN ('r', 'p')
LIMIT 1`
	stream, err := qExec.Query(ctx, driver.BoundStatement{SQL: rlsSQL, Args: []any{schema, table}})
	if err != nil {
		return false, err
	}
	defer func() { _ = stream.Close() }()
	row, ok, nextErr := stream.Next(nil)
	if nextErr != nil {
		return false, nextErr
	}
	if !ok || len(row) == 0 || row[0].Kind == dto.KindNull {
		return false, nil
	}
	return isTruthyBoolText(row[0].Text), nil
}

func inspectAndValidateImportTargetColumns(
	ctx context.Context,
	conn driver.Conn,
	dialect dto.EngineType,
	db, schema, table string,
	activeMappings []dto.DataColumnMapping,
) ([]importTargetCol, error) {
	type colInfo struct {
		col           importTargetCol
		generatedKind string
		identityKind  string
	}
	byName := make(map[string]colInfo)

	if writeInsp, ok := conn.(driver.TableWriteInspector); ok {
		ws, err := writeInsp.InspectWriteSchema(ctx, driver.WriteTarget{
			Database: db,
			Schema:   schema,
			Table:    table,
		}, false)
		if err != nil {
			return nil, err
		}
		for _, reason := range ws.Editability.Reasons {
			if strings.HasPrefix(reason, "non_base_table:") {
				return nil, dto.NewAppError(dto.ErrUnsupported, fmt.Sprintf("目标对象 %s 不是可写入的普通基表 (%s)", table, reason), reason)
			}
			if reason == "read_only_connection" || reason == "table_read_only" {
				return nil, dto.NewAppError(dto.ErrReadOnlyDenied, "目标表或当前连接为只读状态，禁止导入写入", reason)
			}
			if strings.HasPrefix(reason, "non_transactional_engine:") {
				return nil, dto.NewAppError(
					dto.ErrUnsupported,
					fmt.Sprintf("目标表 %s 使用非事务存储引擎 (%s)，不支持流式数据导入以避免产生无法回滚的部分写入；请先迁移至事务型存储引擎 (如 InnoDB)", table, reason),
					reason,
				)
			}
		}
		for _, wc := range ws.Columns {
			byName[wc.Detail.Name] = colInfo{
				col: importTargetCol{
					Name:           wc.Detail.Name,
					DataType:       wc.Detail.DataType,
					ColumnType:     wc.Detail.ColumnType,
					NativeType:     wc.NativeType,
					SQLiteAffinity: wc.SQLiteAffinity,
					Nullable:       wc.Detail.Nullable,
					Kind:           inferValueKindFromDataType(wc.Detail.DataType, wc.NativeType),
				},
				generatedKind: wc.Detail.GeneratedKind,
				identityKind:  wc.Detail.IdentityKind,
			}
		}
	} else if metaInsp, ok := conn.(driver.MetaInspector); ok {
		detail, err := metaInsp.GetTableDetail(ctx, db, schema, table)
		if err != nil {
			return nil, err
		}
		if detail == nil {
			return nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %s 不存在", table), table)
		}
		for _, c := range detail.Columns {
			byName[c.Name] = colInfo{
				col: importTargetCol{
					Name:           c.Name,
					DataType:       c.DataType,
					ColumnType:     c.ColumnType,
					NativeType:     c.ColumnType,
					SQLiteAffinity: inferSQLiteAffinityFromType(c.DataType),
					Nullable:       c.Nullable,
					Kind:           inferValueKindFromDataType(c.DataType, c.ColumnType),
				},
				generatedKind: c.GeneratedKind,
				identityKind:  c.IdentityKind,
			}
		}
	} else if expInsp, ok := conn.(driver.TableExportInspector); ok {
		spec, err := expInsp.InspectTableForExport(ctx, db, schema, table)
		if err != nil {
			return nil, err
		}
		if spec == nil {
			return nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("表 %s 不存在", table), table)
		}
		if !spec.IsTransactional && strings.TrimSpace(spec.StorageEngine) != "" {
			reason := "non_transactional_engine:" + strings.TrimSpace(spec.StorageEngine)
			return nil, dto.NewAppError(
				dto.ErrUnsupported,
				fmt.Sprintf("目标表 %s 使用非事务存储引擎 (%s)，不支持流式数据导入以避免产生无法回滚的部分写入；请先迁移至事务型存储引擎 (如 InnoDB)", table, reason),
				reason,
			)
		}
		for _, c := range spec.Columns {
			genKind := ""
			if c.IsGenerated {
				genKind = "generated"
			}
			byName[c.Name] = colInfo{
				col: importTargetCol{
					Name:           c.Name,
					DataType:       c.DatabaseType,
					ColumnType:     c.DatabaseType,
					NativeType:     c.DatabaseType,
					SQLiteAffinity: inferSQLiteAffinityFromType(c.DatabaseType),
					Nullable:       true,
					Kind:           c.Kind,
				},
				generatedKind: genKind,
				identityKind:  c.IdentityKind,
			}
		}
	} else {
		return nil, dto.NewAppError(dto.ErrUnsupported, "当前数据库驱动不支持导入目标表列元数据校验", string(dialect))
	}

	if len(byName) == 0 {
		return nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("目标表 %s 不存在或不包含列元数据", table), table)
	}

	resolved := make([]importTargetCol, 0, len(activeMappings))
	for _, m := range activeMappings {
		info, ok := byName[m.TargetColumn]
		if !ok {
			return nil, dto.NewAppError(
				dto.ErrSchemaChanged,
				fmt.Sprintf("目标列 %q 在表 %s 中不存在，请重新预览表结构", m.TargetColumn, table),
				m.TargetColumn,
			)
		}
		if strings.TrimSpace(info.generatedKind) != "" {
			return nil, dto.NewAppError(
				dto.ErrInvalidArgument,
				fmt.Sprintf("目标列 %q 为生成列 (%s)，禁止写入数据", m.TargetColumn, info.generatedKind),
				m.TargetColumn,
			)
		}
		if strings.EqualFold(strings.TrimSpace(info.identityKind), "always") {
			return nil, dto.NewAppError(
				dto.ErrInvalidArgument,
				fmt.Sprintf("目标列 %q 为 GENERATED ALWAYS 身份列，禁止直接导入写入", m.TargetColumn),
				m.TargetColumn,
			)
		}
		resolved = append(resolved, info.col)
	}
	return resolved, nil
}

func inferSQLiteAffinityFromType(decl string) string {
	upper := strings.ToUpper(decl)
	switch {
	case strings.Contains(upper, "INT"):
		return "integer"
	case strings.Contains(upper, "CHAR") || strings.Contains(upper, "CLOB") || strings.Contains(upper, "TEXT"):
		return "text"
	case upper == "" || strings.Contains(upper, "BLOB"):
		return "blob"
	case strings.Contains(upper, "REAL") || strings.Contains(upper, "FLOA") || strings.Contains(upper, "DOUB"):
		return "real"
	default:
		return "numeric"
	}
}

func isBinaryTargetColumn(col importTargetCol) bool {
	if col.Kind == dto.KindBinary {
		return true
	}
	upper := strings.ToUpper(col.DataType + " " + col.NativeType)
	if strings.Contains(upper, "BINARY_FLOAT") || strings.Contains(upper, "BINARY_DOUBLE") {
		return false
	}
	return strings.Contains(upper, "BLOB") ||
		strings.Contains(upper, "BYTEA") ||
		strings.Contains(upper, "BINARY") ||
		strings.Contains(upper, "RAW")
}

func isBoolTargetColumn(col importTargetCol) bool {
	if col.Kind == dto.KindBool {
		return true
	}
	upper := strings.ToUpper(strings.TrimSpace(col.DataType))
	colTypeUpper := strings.ToUpper(strings.TrimSpace(col.ColumnType))
	nativeUpper := strings.ToUpper(strings.TrimSpace(col.NativeType))
	return upper == "BOOL" || upper == "BOOLEAN" ||
		colTypeUpper == "BOOL" || colTypeUpper == "BOOLEAN" ||
		nativeUpper == "BOOL" || nativeUpper == "BOOLEAN" ||
		strings.HasPrefix(colTypeUpper, "TINYINT(1)") ||
		strings.HasPrefix(nativeUpper, "TINYINT(1)")
}

func isOracleNumericColumn(col importTargetCol) bool {
	upper := strings.ToUpper(strings.TrimSpace(col.DataType))
	if upper == "" {
		upper = strings.ToUpper(strings.TrimSpace(col.NativeType))
	}
	return strings.HasPrefix(upper, "NUMBER") ||
		strings.HasPrefix(upper, "NUMERIC") ||
		strings.HasPrefix(upper, "DECIMAL") ||
		strings.HasPrefix(upper, "INT") ||
		strings.HasPrefix(upper, "FLOAT")
}

func decodeBinaryInputText(colName, raw string) ([]byte, error) {
	if raw == "" {
		return []byte{}, nil
	}
	trimmed := strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(trimmed, "0x") || strings.HasPrefix(trimmed, "0X"):
		dec, err := hex.DecodeString(trimmed[2:])
		if err != nil {
			return nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("二进制列 %s 的十六进制值无效: %v", colName, err), colName)
		}
		return dec, nil
	case strings.HasPrefix(trimmed, `\x`) || strings.HasPrefix(trimmed, `\X`):
		dec, err := hex.DecodeString(trimmed[2:])
		if err != nil {
			return nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("二进制列 %s 的十六进制值无效: %v", colName, err), colName)
		}
		return dec, nil
	case strings.HasPrefix(trimmed, "base64:"):
		dec, err := base64.StdEncoding.DecodeString(trimmed[len("base64:"):])
		if err != nil {
			return nil, dto.NewAppError(dto.ErrInvalidArgument, fmt.Sprintf("二进制列 %s 的 Base64 值无效: %v", colName, err), colName)
		}
		return dec, nil
	default:
		return []byte(raw), nil
	}
}

func bindImportCellValue(dialect dto.EngineType, col importTargetCol, cell parsedCell) (any, error) {
	if cell.IsNull {
		return nil, nil
	}

	if isBinaryTargetColumn(col) {
		rawText := cell.RawString
		if cell.IsNumber {
			rawText = cell.Number.String()
		} else if cell.IsBool {
			rawText = strconv.FormatBool(cell.BoolVal)
		}
		return decodeBinaryInputText(col.Name, rawText)
	}

	switch dialect {
	case dto.EngineOracle:
		if isOracleNumericColumn(col) {
			numStr := cell.RawString
			if cell.IsNumber {
				numStr = cell.Number.String()
			} else if cell.IsBool {
				if cell.BoolVal {
					numStr = "1"
				} else {
					numStr = "0"
				}
			}
			trimmed := strings.TrimSpace(numStr)
			if trimmed == "" {
				return "", nil
			}
			return driver.OracleNumberParam(trimmed), nil
		}
		if isBoolTargetColumn(col) {
			if cell.IsBool {
				return cell.BoolVal, nil
			}
			switch strings.ToLower(strings.TrimSpace(cell.RawString)) {
			case "true", "1":
				return true, nil
			case "false", "0":
				return false, nil
			}
		}
		if cell.IsNumber {
			return cell.Number.String(), nil
		}
		if cell.IsBool {
			return strconv.FormatBool(cell.BoolVal), nil
		}
		return cell.RawString, nil

	case dto.EnginePostgres:
		if cell.IsBool {
			return cell.BoolVal, nil
		}
		if isBoolTargetColumn(col) {
			switch strings.ToLower(strings.TrimSpace(cell.RawString)) {
			case "true", "t", "1":
				return true, nil
			case "false", "f", "0":
				return false, nil
			}
		}
		if cell.IsNumber {
			// Exact string preserves >2^53 integers and 38-digit decimals across both
			// BulkCopyImporter (pgx binary CopyFrom) and SimpleProtocol parameterized INSERT.
			return cell.Number.String(), nil
		}
		return cell.RawString, nil

	case dto.EngineMySQL, dto.EngineMariaDB:
		if cell.IsBool {
			if cell.BoolVal {
				return int64(1), nil
			}
			return int64(0), nil
		}
		if isBoolTargetColumn(col) {
			switch strings.ToLower(strings.TrimSpace(cell.RawString)) {
			case "true":
				return int64(1), nil
			case "false":
				return int64(0), nil
			}
		}
		if cell.IsNumber {
			return cell.Number.String(), nil
		}
		return cell.RawString, nil

	case dto.EngineSQLite:
		if cell.IsBool {
			if cell.BoolVal {
				return int64(1), nil
			}
			return int64(0), nil
		}
		aff := strings.ToLower(col.SQLiteAffinity)
		if aff == "" {
			aff = inferSQLiteAffinityFromType(col.DataType)
		}
		if cell.IsNumber {
			numText := strings.TrimSpace(cell.Number.String())
			switch aff {
			case "text", "blob":
				return numText, nil
			case "integer":
				if v, err := strconv.ParseInt(numText, 10, 64); err == nil {
					return v, nil
				}
				return numText, nil
			case "real":
				if f, err := strconv.ParseFloat(numText, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
					return f, nil
				}
				return numText, nil
			default:
				if v, err := strconv.ParseInt(numText, 10, 64); err == nil {
					return v, nil
				}
				if f, ok := parseLosslessFloat64(numText); ok {
					return f, nil
				}
				return numText, nil
			}
		}
		// String input on SQLite: preserve exact text on TEXT/BLOB columns (including leading zeros
		// and arbitrary-precision decimal strings), convert clean integer/float literals for INTEGER/REAL.
		switch aff {
		case "integer":
			trimmed := strings.TrimSpace(cell.RawString)
			if v, err := strconv.ParseInt(trimmed, 10, 64); err == nil && trimmed == strconv.FormatInt(v, 10) {
				return v, nil
			}
			return cell.RawString, nil
		case "real":
			trimmed := strings.TrimSpace(cell.RawString)
			if f, ok := parseLosslessFloat64(trimmed); ok {
				return f, nil
			}
			return cell.RawString, nil
		default:
			return cell.RawString, nil
		}

	default:
		if cell.IsNumber {
			return cell.Number.String(), nil
		}
		if cell.IsBool {
			return cell.BoolVal, nil
		}
		return cell.RawString, nil
	}
}

func parseLosslessFloat64(trimmed string) (float64, bool) {
	if trimmed == "" || len(trimmed) > 400 {
		return 0, false
	}
	f, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	rIn, ok := new(big.Rat).SetString(trimmed)
	if !ok {
		return 0, false
	}
	rFloat := new(big.Rat).SetFloat64(f)
	if rFloat == nil || rIn.Cmp(rFloat) != 0 {
		return 0, false
	}
	return f, true
}

func buildBatchInsertStatement(
	dialect dto.EngineType,
	qualTable string,
	joinedCols string,
	numCols int,
	rows [][]any,
) driver.BoundStatement {
	args := make([]any, 0, len(rows)*numCols)
	var sb strings.Builder
	sb.WriteString("INSERT INTO ")
	sb.WriteString(qualTable)
	sb.WriteString(" (")
	sb.WriteString(joinedCols)
	sb.WriteString(") VALUES ")

	paramIdx := 1
	for rIdx, row := range rows {
		if rIdx > 0 {
			sb.WriteString(", ")
		}
		sb.WriteByte('(')
		for cIdx := 0; cIdx < numCols; cIdx++ {
			if cIdx > 0 {
				sb.WriteString(", ")
			}
			if dialect == dto.EnginePostgres {
				sb.WriteByte('$')
				sb.WriteString(strconv.Itoa(paramIdx))
				paramIdx++
			} else {
				sb.WriteByte('?')
			}
			args = append(args, row[cIdx])
		}
		sb.WriteByte(')')
	}
	return driver.BoundStatement{SQL: sb.String(), Args: args}
}

func buildSingleInsertStatement(
	dialect dto.EngineType,
	qualTable string,
	joinedCols string,
	vals []any,
) driver.BoundStatement {
	return buildBatchInsertStatement(dialect, qualTable, joinedCols, len(vals), [][]any{vals})
}

func estimateArgBytes(v any) int {
	switch x := v.(type) {
	case nil:
		return 4
	case string:
		return len(x) + 8
	case driver.OracleNumberParam:
		return len(x) + 8
	case []byte:
		return len(x) + 16
	default:
		return 16
	}
}

func extractImportErrorInfo(execErr error, classified *dto.AppError) (dto.ErrorCode, string) {
	code := dto.ErrInternal
	msg := execErr.Error()
	if classified != nil {
		if classified.Code != "" {
			code = classified.Code
		}
		if classified.Message != "" {
			msg = classified.Message
			if classified.Detail != "" && !strings.Contains(msg, classified.Detail) {
				msg = fmt.Sprintf("%s (%s)", msg, classified.Detail)
			}
		}
	}
	return code, msg
}

func isDefinitiveCommitNotCommitted(dialect dto.EngineType, err error, classified *dto.AppError, fallbackAborted bool) bool {
	if fallbackAborted || err == nil {
		return false
	}
	if errors.Is(err, pgx.ErrTxCommitRollback) {
		return true
	}
	switch dialect {
	case dto.EnginePostgres:
		var pe *pgconn.PgError
		if errors.As(err, &pe) && len(pe.Code) >= 2 {
			switch pe.Code {
			case "40000", "40001", "40002", "40P01":
				return true
			case "40003":
				return false
			}
			switch pe.Code[:2] {
			case "22", "23", "25", "42", "44", "53", "55":
				return true
			}
		}
		return false
	case dto.EngineMySQL, dto.EngineMariaDB:
		var me *mysqldrv.MySQLError
		if errors.As(err, &me) {
			sqlState := string(me.SQLState[:])
			if sqlState == "40003" || strings.HasPrefix(sqlState, "08") {
				return false
			}
			switch me.Number {
			case 1053, 1317, 1927, 2006, 2013, 3100, 3101:
				return false
			case 1048, 1062, 1142, 1143, 1205, 1213, 1216, 1217, 1227,
				1264, 1265, 1290, 1292, 1364, 1366, 1406, 1451, 1452,
				1644, 1690, 1792, 3819, 4025:
				return true
			}
			if sqlState == "40000" || sqlState == "40001" || sqlState == "40002" {
				return true
			}
			if len(sqlState) >= 2 {
				switch sqlState[:2] {
				case "22", "23", "25", "42", "44":
					return true
				}
			}
		}
		return false
	case dto.EngineSQLite:
		return isDefinitiveImportServerOutcome(dialect, err, classified, fallbackAborted)
	default:
		if classified != nil && classified.Code != "" {
			switch classified.Code {
			case dto.ErrSQLSyntax, dto.ErrInvalidArgument, dto.ErrNotFound, dto.ErrUnsupported,
				dto.ErrReadOnlyDenied, dto.ErrTxAborted, dto.ErrConcurrencyConflict:
				return true
			}
		}
		return false
	}
}
