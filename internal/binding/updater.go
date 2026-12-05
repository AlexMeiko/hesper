package binding

import (
	"context"

	"hesper/internal/dto"
	"hesper/internal/service"
	"hesper/internal/updater"
)

// UpdaterBinding is the thin Wails v3 boundary adapter for in-app update checking,
// SHA-256 verified release downloads, and allowlisted browser release page opening.
type UpdaterBinding struct {
	svc          *service.UpdaterService
	pickSavePath func(defaultName string) (string, error)
}

func NewUpdaterBinding(svc *service.UpdaterService) *UpdaterBinding {
	return &UpdaterBinding{svc: svc}
}

// AttachUpdateSavePathPicker injects the Wails native SaveFile dialog callback from bootstrap
// without exposing a callback setter method over Wails RPC.
func AttachUpdateSavePathPicker(b *UpdaterBinding, fn func(defaultName string) (string, error)) {
	b.pickSavePath = fn
}

func (b *UpdaterBinding) GetAppInfo() dto.AppInfo {
	return b.svc.GetAppInfo()
}

func (b *UpdaterBinding) CheckForUpdates(ctx context.Context) (*dto.UpdateCheckResult, error) {
	return b.svc.CheckForUpdates(ctx)
}

func (b *UpdaterBinding) PickUpdateSavePath(defaultName string) (string, error) {
	if b.pickSavePath == nil {
		return "", dto.NewAppError(dto.ErrUnsupported, "当前运行模式不支持本地文件保存选择器，请手动输入文件路径", "")
	}
	return b.pickSavePath(updater.SanitizeDownloadFilename(defaultName))
}

func (b *UpdaterBinding) DownloadUpdate(ctx context.Context, req dto.UpdateDownloadRequest) (*dto.UpdateDownloadResult, error) {
	return b.svc.DownloadUpdate(ctx, req)
}

func (b *UpdaterBinding) CancelUpdateDownload(taskID string) bool {
	return b.svc.CancelUpdateDownload(taskID)
}

func (b *UpdaterBinding) OpenReleaseURL(rawURL string) error {
	return b.svc.OpenReleaseURL(rawURL)
}
