package binding

import (
	"context"

	"hesper/internal/dto"
	"hesper/internal/service"
)

// TransferBinding is the Wails v3 boundary adapter for streaming SQL and structured data export & import.
type TransferBinding struct {
	svc                *service.TransferService
	pickExportPath     func(defaultFilename string) (string, error)
	pickImportSQL      func() (string, error)
	pickExportDataPath func(defaultFilename, format string) (string, error)
	pickImportDataFile func() (string, error)
}

func NewTransferBinding(svc *service.TransferService) *TransferBinding {
	return &TransferBinding{svc: svc}
}

// AttachExportSQLPathPicker injects the Wails native SaveFile dialog callback from bootstrap
// without exposing a callback setter method over Wails RPC.
func AttachExportSQLPathPicker(b *TransferBinding, fn func(defaultFilename string) (string, error)) {
	b.pickExportPath = fn
}

// AttachImportSQLFilePicker injects the Wails native OpenFile dialog callback from bootstrap
// without exposing a callback setter method over Wails RPC.
func AttachImportSQLFilePicker(b *TransferBinding, fn func() (string, error)) {
	b.pickImportSQL = fn
}

// AttachExportDataPathPicker injects the Wails native SaveFile dialog callback for CSV/JSON export.
func AttachExportDataPathPicker(b *TransferBinding, fn func(defaultFilename, format string) (string, error)) {
	b.pickExportDataPath = fn
}

// AttachImportDataFilePicker injects the Wails native OpenFile dialog callback for CSV/JSON import.
func AttachImportDataFilePicker(b *TransferBinding, fn func() (string, error)) {
	b.pickImportDataFile = fn
}

func (b *TransferBinding) PickExportSQLPath(defaultFilename string) (string, error) {
	if b.pickExportPath == nil {
		return "", dto.NewAppError(dto.ErrUnsupported, "当前运行模式不支持本地文件保存选择器，请手动输入文件路径", "")
	}
	return b.pickExportPath(defaultFilename)
}

func (b *TransferBinding) PickImportSQLFile() (string, error) {
	if b.pickImportSQL == nil {
		return "", dto.NewAppError(dto.ErrUnsupported, "当前运行模式不支持本地文件选择器，请手动输入文件路径", "")
	}
	return b.pickImportSQL()
}

func (b *TransferBinding) PickExportDataPath(defaultFilename string, format string) (string, error) {
	if b.pickExportDataPath == nil {
		return "", dto.NewAppError(dto.ErrUnsupported, "当前运行模式不支持本地文件保存选择器，请手动输入文件路径", "")
	}
	return b.pickExportDataPath(defaultFilename, format)
}

func (b *TransferBinding) PickImportDataFile() (string, error) {
	if b.pickImportDataFile == nil {
		return "", dto.NewAppError(dto.ErrUnsupported, "当前运行模式不支持本地文件选择器，请手动输入文件路径", "")
	}
	return b.pickImportDataFile()
}

func (b *TransferBinding) PreviewExportSQL(ctx context.Context, req dto.ExportSQLPreviewRequest) (dto.ExportSQLPreview, error) {
	return b.svc.PreviewExportSQL(ctx, req)
}

func (b *TransferBinding) PreviewExportSQLWithSSHSecret(
	ctx context.Context,
	req dto.ExportSQLPreviewRequest,
	sshSecret string,
	saveSecret bool,
) (dto.ExportSQLPreview, error) {
	return b.svc.PreviewExportSQLWithSSHSecret(ctx, req, sshSecret, saveSecret)
}

func (b *TransferBinding) ExportTablesSQL(ctx context.Context, req dto.ExportSQLRequest) (dto.TransferResult, error) {
	return b.svc.ExportTablesSQL(ctx, req)
}

func (b *TransferBinding) ExportTablesSQLWithSSHSecret(
	ctx context.Context,
	req dto.ExportSQLRequest,
	sshSecret string,
	saveSecret bool,
) (dto.TransferResult, error) {
	return b.svc.ExportTablesSQLWithSSHSecret(ctx, req, sshSecret, saveSecret)
}

func (b *TransferBinding) PreviewImportSQL(ctx context.Context, req dto.ImportSQLPreviewRequest) (dto.ImportSQLPreview, error) {
	return b.svc.PreviewImportSQL(ctx, req)
}

func (b *TransferBinding) ImportSQLFile(ctx context.Context, req dto.ImportSQLRequest) (dto.TransferResult, error) {
	return b.svc.ImportSQLFile(ctx, req)
}

func (b *TransferBinding) ImportSQLFileWithSSHSecret(
	ctx context.Context,
	req dto.ImportSQLRequest,
	sshSecret string,
	saveSecret bool,
) (dto.TransferResult, error) {
	return b.svc.ImportSQLFileWithSSHSecret(ctx, req, sshSecret, saveSecret)
}

func (b *TransferBinding) CancelTransfer(ctx context.Context, taskID string) bool {
	return b.svc.CancelTransfer(ctx, taskID)
}

func (b *TransferBinding) PreviewExportData(ctx context.Context, req dto.ExportDataPreviewRequest) (dto.ExportDataPreview, error) {
	return b.svc.PreviewExportData(ctx, req)
}

func (b *TransferBinding) PreviewExportDataWithSSHSecret(
	ctx context.Context,
	req dto.ExportDataPreviewRequest,
	sshSecret string,
	saveSecret bool,
) (dto.ExportDataPreview, error) {
	return b.svc.PreviewExportDataWithSSHSecret(ctx, req, sshSecret, saveSecret)
}

func (b *TransferBinding) ExportTableData(ctx context.Context, req dto.ExportDataRequest) (dto.TransferResult, error) {
	return b.svc.ExportTableData(ctx, req)
}

func (b *TransferBinding) ExportTableDataWithSSHSecret(
	ctx context.Context,
	req dto.ExportDataRequest,
	sshSecret string,
	saveSecret bool,
) (dto.TransferResult, error) {
	return b.svc.ExportTableDataWithSSHSecret(ctx, req, sshSecret, saveSecret)
}

func (b *TransferBinding) PreviewImportData(ctx context.Context, req dto.ImportDataPreviewRequest) (dto.ImportDataPreview, error) {
	return b.svc.PreviewImportData(ctx, req)
}

func (b *TransferBinding) ImportTableData(ctx context.Context, req dto.ImportDataRequest) (dto.TransferResult, error) {
	return b.svc.ImportTableData(ctx, req)
}

func (b *TransferBinding) ImportTableDataWithSSHSecret(
	ctx context.Context,
	req dto.ImportDataRequest,
	sshSecret string,
	saveSecret bool,
) (dto.TransferResult, error) {
	return b.svc.ImportTableDataWithSSHSecret(ctx, req, sshSecret, saveSecret)
}
