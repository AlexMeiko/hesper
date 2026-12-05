package binding

import (
	"context"
	"sync"

	"hesper/internal/dto"
	"hesper/internal/service"
	"hesper/internal/updater"
)

const maxApprovedSavePaths = 64

// UpdaterBinding is the thin Wails v3 boundary adapter for in-app update checking,
// SHA-256 verified release downloads, and allowlisted browser release page opening.
type UpdaterBinding struct {
	svc          *service.UpdaterService
	pickSavePath func(defaultName string) (string, error)

	mu            sync.Mutex
	approvedPaths map[string]struct{}
}

func NewUpdaterBinding(svc *service.UpdaterService) *UpdaterBinding {
	return &UpdaterBinding{
		svc:           svc,
		approvedPaths: make(map[string]struct{}),
	}
}

// AttachUpdateSavePathPicker injects the Wails native SaveFile dialog callback from bootstrap
// without exposing a callback setter method over Wails RPC.
func AttachUpdateSavePathPicker(b *UpdaterBinding, fn func(defaultName string) (string, error)) {
	b.mu.Lock()
	b.pickSavePath = fn
	b.approvedPaths = make(map[string]struct{})
	b.mu.Unlock()
}

func (b *UpdaterBinding) GetAppInfo() dto.AppInfo {
	return b.svc.GetAppInfo()
}

func (b *UpdaterBinding) CheckForUpdates(ctx context.Context) (*dto.UpdateCheckResult, error) {
	return b.svc.CheckForUpdates(ctx)
}

func (b *UpdaterBinding) PickUpdateSavePath(defaultName string) (string, error) {
	b.mu.Lock()
	picker := b.pickSavePath
	b.mu.Unlock()
	if picker == nil {
		return "", dto.NewAppError(dto.ErrUnsupported, "当前运行模式不支持本地文件保存选择器，请手动输入文件路径", "")
	}

	picked, err := picker(updater.SanitizeDownloadFilename(defaultName))
	if err != nil || picked == "" {
		return picked, err
	}

	b.mu.Lock()
	if b.approvedPaths == nil || len(b.approvedPaths) >= maxApprovedSavePaths {
		b.approvedPaths = make(map[string]struct{})
	}
	b.approvedPaths[picked] = struct{}{}
	b.mu.Unlock()
	return picked, nil
}

func (b *UpdaterBinding) DownloadUpdate(ctx context.Context, req dto.UpdateDownloadRequest) (*dto.UpdateDownloadResult, error) {
	b.mu.Lock()
	hasPicker := b.pickSavePath != nil
	if hasPicker {
		if _, ok := b.approvedPaths[req.DestPath]; !ok {
			b.mu.Unlock()
			return nil, dto.NewAppError(dto.ErrInvalidArgument, "下载目标路径必须通过系统保存文件对话框选择", "")
		}
		delete(b.approvedPaths, req.DestPath)
	}
	b.mu.Unlock()

	return b.svc.DownloadUpdate(ctx, req)
}

func (b *UpdaterBinding) CancelUpdateDownload(taskID string) bool {
	return b.svc.CancelUpdateDownload(taskID)
}

func (b *UpdaterBinding) OpenReleaseURL(rawURL string) error {
	return b.svc.OpenReleaseURL(rawURL)
}
