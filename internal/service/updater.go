package service

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"hesper/internal/dto"
	"hesper/internal/platform"
	"hesper/internal/updater"
	"hesper/internal/version"
)

// UpdaterServiceOptions configures UpdaterService dependencies and metadata overrides.
type UpdaterServiceOptions struct {
	Version      string
	Commit       string
	BuildDate    string
	GOOS         string
	GOARCH       string
	RepoOwner    string
	RepoName     string
	RepoURL      string
	Checker      *updater.Checker
	Downloader   *updater.Downloader
	CheckTimeout time.Duration
}

type checkFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	res     *dto.UpdateCheckResult
	err     error
}

type downloadEntry struct {
	cancel   context.CancelFunc
	canceled bool
}

// UpdaterService coordinates version info, deduplicated GitHub Release update checks,
// tracked SHA-256 verified downloads, and allowlisted browser release page opening.
type UpdaterService struct {
	appInfo      dto.AppInfo
	repoOwner    string
	repoName     string
	checker      *updater.Checker
	downloader   *updater.Downloader
	checkTimeout time.Duration

	mu         sync.Mutex
	onProgress func(dto.UpdateDownloadProgress)
	openURL    func(string) error
	inflight   *checkFlight
	downloads  map[string]*downloadEntry
}

// NewUpdaterService constructs an UpdaterService with production defaults unless overridden.
func NewUpdaterService(opts UpdaterServiceOptions) *UpdaterService {
	ver := strings.TrimSpace(opts.Version)
	if ver == "" {
		ver = version.Version
	}
	commit := strings.TrimSpace(opts.Commit)
	if commit == "" {
		commit = version.Commit
	}
	buildDate := strings.TrimSpace(opts.BuildDate)
	if buildDate == "" {
		buildDate = version.BuildDate
	}
	goos := strings.TrimSpace(opts.GOOS)
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := strings.TrimSpace(opts.GOARCH)
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	owner := strings.TrimSpace(opts.RepoOwner)
	if owner == "" {
		owner = version.RepoOwner
	}
	repo := strings.TrimSpace(opts.RepoName)
	if repo == "" {
		repo = version.RepoName
	}
	repoURL := strings.TrimSpace(opts.RepoURL)
	if repoURL == "" {
		repoURL = version.RepoURL
	}
	checkTimeout := opts.CheckTimeout
	if checkTimeout <= 0 {
		checkTimeout = updater.DefaultCheckTimeout
	}

	checker := opts.Checker
	if checker == nil {
		checker = updater.NewChecker(updater.CheckerConfig{
			RepoOwner:      owner,
			RepoName:       repo,
			CurrentVersion: ver,
			GOOS:           goos,
			GOARCH:         goarch,
			Timeout:        checkTimeout,
		})
	}
	downloader := opts.Downloader
	if downloader == nil {
		downloader = updater.NewDownloader(updater.DownloaderConfig{
			RepoOwner:      owner,
			RepoName:       repo,
			CurrentVersion: ver,
		})
	}

	return &UpdaterService{
		appInfo: dto.AppInfo{
			Version:   ver,
			Commit:    commit,
			BuildDate: buildDate,
			OS:        goos,
			Arch:      goarch,
			RepoURL:   repoURL,
		},
		repoOwner:    owner,
		repoName:     repo,
		checker:      checker,
		downloader:   downloader,
		checkTimeout: checkTimeout,
		downloads:    make(map[string]*downloadEntry),
	}
}

// SetOnProgress registers a callback for throttled download progress events.
func (s *UpdaterService) SetOnProgress(fn func(dto.UpdateDownloadProgress)) {
	s.mu.Lock()
	s.onProgress = fn
	s.mu.Unlock()
}

// SetURLOpener registers a host browser opener callback (invoked only after strict allowlist validation).
func (s *UpdaterService) SetURLOpener(fn func(string) error) {
	s.mu.Lock()
	s.openURL = fn
	s.mu.Unlock()
}

// GetAppInfo returns build metadata and platform info for the running binary.
func (s *UpdaterService) GetAppInfo() dto.AppInfo {
	info := s.appInfo
	info.SystemLocale = platform.DetectSystemLocale()
	return info
}

// CheckForUpdates checks GitHub Releases for a newer version, deduplicating concurrent in-flight requests.
func (s *UpdaterService) CheckForUpdates(ctx context.Context) (*dto.UpdateCheckResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		canceled := dto.NewAppError(dto.ErrStatementCanceled, "更新检查已取消", err.Error())
		canceled.RetrySafe = true
		return nil, canceled
	}

	s.mu.Lock()
	flight := s.inflight
	if flight != nil {
		flight.waiters++
		s.mu.Unlock()
	} else {
		flightCtx, cancel := context.WithTimeout(context.Background(), s.checkTimeout)
		flight = &checkFlight{
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
		}
		s.inflight = flight
		s.mu.Unlock()

		go func(fl *checkFlight, runCtx context.Context) {
			defer fl.cancel()
			res, err := s.checker.Check(runCtx)
			s.mu.Lock()
			fl.res = res
			fl.err = err
			if s.inflight == fl {
				s.inflight = nil
			}
			s.mu.Unlock()
			close(fl.done)
		}(flight, flightCtx)
	}

	select {
	case <-flight.done:
		if flight.res != nil {
			cp := *flight.res
			return &cp, flight.err
		}
		return nil, flight.err
	case <-ctx.Done():
		s.mu.Lock()
		flight.waiters--
		if flight.waiters <= 0 {
			if s.inflight == flight {
				s.inflight = nil
			}
			flight.cancel()
		}
		s.mu.Unlock()
		canceled := dto.NewAppError(dto.ErrStatementCanceled, "更新检查已取消", ctx.Err().Error())
		canceled.RetrySafe = true
		return nil, canceled
	}
}

// DownloadUpdate downloads and SHA-256 verifies a release asset, tracking cancellation by taskID.
func (s *UpdaterService) DownloadUpdate(ctx context.Context, req dto.UpdateDownloadRequest) (*dto.UpdateDownloadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	taskID := strings.TrimSpace(req.TaskID)
	if taskID == "" {
		taskID = uuid.NewString()
	}
	req.TaskID = taskID

	taskCtx, cancel := context.WithCancel(ctx)
	entry := &downloadEntry{cancel: cancel}

	s.mu.Lock()
	if _, exists := s.downloads[taskID]; exists {
		s.mu.Unlock()
		cancel()
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "该更新下载任务已在进行中", taskID)
	}
	s.downloads[taskID] = entry
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		if s.downloads[taskID] == entry {
			delete(s.downloads, taskID)
		}
		s.mu.Unlock()
		cancel()
	}()

	return s.downloader.DownloadAndVerify(taskCtx, req, s.emitProgress)
}

// CancelUpdateDownload cancels an active download task by taskID, returning true if a running task was canceled.
// The taskID remains reserved in s.downloads until the download worker exits.
func (s *UpdaterService) CancelUpdateDownload(taskID string) bool {
	id := strings.TrimSpace(taskID)
	if id == "" {
		return false
	}

	s.mu.Lock()
	entry, ok := s.downloads[id]
	if !ok || entry.canceled {
		s.mu.Unlock()
		return false
	}
	entry.canceled = true
	cancelFn := entry.cancel
	s.mu.Unlock()

	cancelFn()
	return true
}

// CancelAll cancels all in-flight update checks and active release downloads (called on shutdown).
func (s *UpdaterService) CancelAll() {
	s.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.downloads)+1)
	if s.inflight != nil {
		cancels = append(cancels, s.inflight.cancel)
		s.inflight = nil
	}
	for _, entry := range s.downloads {
		if !entry.canceled {
			entry.canceled = true
			cancels = append(cancels, entry.cancel)
		}
	}
	s.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
}

// OpenReleaseURL validates that rawURL belongs strictly to https://github.com/<owner>/<repo>/...
// before invoking the configured browser opener.
func (s *UpdaterService) OpenReleaseURL(rawURL string) error {
	cleanURL, err := updater.ValidateReleaseURL(rawURL, s.repoOwner, s.repoName)
	if err != nil {
		return err
	}

	s.mu.Lock()
	opener := s.openURL
	s.mu.Unlock()

	if opener == nil {
		return dto.NewAppError(dto.ErrUnsupported, "当前运行模式不支持自动打开系统浏览器，请手动访问发布页面", cleanURL)
	}
	if err := opener(cleanURL); err != nil {
		return dto.NewAppError(dto.ErrInternal, "打开系统浏览器失败", err.Error())
	}
	return nil
}

func (s *UpdaterService) emitProgress(evt dto.UpdateDownloadProgress) {
	s.mu.Lock()
	fn := s.onProgress
	s.mu.Unlock()
	if fn != nil {
		fn(evt)
	}
}
