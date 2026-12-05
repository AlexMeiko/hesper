package updater

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"hesper/internal/dto"
	"hesper/internal/version"
)

const (
	defaultProgressInterval       = 100 * time.Millisecond
	DefaultDownloadAcquireTimeout = 60 * time.Second
	DefaultDownloadIdleTimeout    = 60 * time.Second
)

// DownloaderConfig configures the SHA-256 verified release asset downloader.
type DownloaderConfig struct {
	RepoOwner            string
	RepoName             string
	CurrentVersion       string
	AllowedDownloadHosts []string
	HTTPClient           *http.Client
	MaxDownloadBytes     int64
	ProgressInterval     time.Duration
	AcquireTimeout       time.Duration
	IdleTimeout          time.Duration
}

// Downloader streams GitHub release assets to a unique temporary file, verifies SHA-256
// before atomic replacement, and cleans up temporary files on any failure or cancellation.
type Downloader struct {
	repoOwner            string
	repoName             string
	currentVersion       string
	allowedDownloadHosts []string
	initialDownloadHosts []string
	client               *http.Client
	maxDownloadBytes     int64
	progressInterval     time.Duration
	acquireTimeout       time.Duration
	idleTimeout          time.Duration
}

// NewDownloader creates a hardened release asset downloader.
func NewDownloader(cfg DownloaderConfig) *Downloader {
	owner := strings.TrimSpace(cfg.RepoOwner)
	if owner == "" {
		owner = version.RepoOwner
	}
	repo := strings.TrimSpace(cfg.RepoName)
	if repo == "" {
		repo = version.RepoName
	}
	curVer := strings.TrimSpace(cfg.CurrentVersion)
	if curVer == "" {
		curVer = version.Version
	}
	maxBytes := cfg.MaxDownloadBytes
	if maxBytes <= 0 {
		maxBytes = MaxDownloadBytes
	}
	interval := cfg.ProgressInterval
	if interval <= 0 {
		interval = defaultProgressInterval
	}
	acquireTimeout := cfg.AcquireTimeout
	if acquireTimeout <= 0 {
		acquireTimeout = DefaultDownloadAcquireTimeout
	}
	idleTimeout := cfg.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = DefaultDownloadIdleTimeout
	}
	dlHosts := normalizeAllowedHosts(cfg.AllowedDownloadHosts, DefaultDownloadHosts)
	initialDLHosts := filterInitialDownloadHosts(dlHosts)

	return &Downloader{
		repoOwner:            owner,
		repoName:             repo,
		currentVersion:       curVer,
		allowedDownloadHosts: dlHosts,
		initialDownloadHosts: initialDLHosts,
		client: newPinnedHTTPClient(cfg.HTTPClient, 0, dlHosts, 10, false, func(raw string) error {
			_, err := ValidateDownloadURL(raw, dlHosts, owner, repo)
			return err
		}),
		maxDownloadBytes: maxBytes,
		progressInterval: interval,
		acquireTimeout:   acquireTimeout,
		idleTimeout:      idleTimeout,
	}
}

// DownloadAndVerify downloads req.AssetURL over HTTPS from an allowed starting GitHub repo URL
// (permitting redirects only to validated GitHub CDN hosts), computes SHA-256 while streaming
// (bounded by MaxDownloadBytes, AcquireTimeout, and per-read IdleTimeout), verifies against
// req.ExpectedSHA256, and atomically replaces req.DestPath on match. Downloaded binaries are never executed.
func (d *Downloader) DownloadAndVerify(
	ctx context.Context,
	req dto.UpdateDownloadRequest,
	onProgress func(dto.UpdateDownloadProgress),
) (*dto.UpdateDownloadResult, error) {
	validURL, err := ValidateDownloadURL(req.AssetURL, d.initialDownloadHosts, d.repoOwner, d.repoName)
	if err != nil {
		return nil, err
	}

	expectedSHA, ok := IsValidSHA256Hex(req.ExpectedSHA256)
	if !ok {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "缺少有效的 64 位 SHA-256 校验摘要，拒绝下载未校验安装包", "")
	}

	if req.DestPath == "" || strings.TrimSpace(req.DestPath) == "" || strings.ContainsRune(req.DestPath, '\x00') {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "保存路径无效", "")
	}
	destPath := filepath.Clean(req.DestPath)

	if st, statErr := os.Stat(destPath); statErr == nil && st.IsDir() {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "保存路径不能是目录", destPath)
	}
	parentDir := filepath.Dir(destPath)
	parentInfo, err := os.Stat(parentDir)
	if err != nil || !parentInfo.IsDir() {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "目标保存目录不存在", parentDir)
	}

	taskID := strings.TrimSpace(req.TaskID)
	if taskID == "" {
		taskID = uuid.NewString()
	}

	emit := func(status dto.UpdateDownloadStatus, downloaded, total int64) {
		if onProgress == nil {
			return
		}
		percent := calcPercent(downloaded, total)
		if status == dto.UpdateDownloadSucceeded {
			percent = 100
		}
		onProgress(dto.UpdateDownloadProgress{
			TaskID:          taskID,
			Status:          status,
			BytesDownloaded: downloaded,
			TotalBytes:      total,
			Percent:         percent,
		})
	}

	dlCtx, cancelDL := context.WithCancel(ctx)
	defer cancelDL()

	httpReq, err := http.NewRequestWithContext(dlCtx, http.MethodGet, validURL.String(), nil)
	if err != nil {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "构造下载请求失败", err.Error())
	}
	httpReq.Header.Set("User-Agent", buildUserAgent(d.currentVersion))

	// Mutex-retired watchdog bounding response acquisition (including redirect body drains)
	// without imposing a whole-transfer deadline on the subsequent body stream.
	var acquireMu sync.Mutex
	acquireActive := true
	acquireTimedOut := false
	acquireTimer := time.AfterFunc(d.acquireTimeout, func() {
		acquireMu.Lock()
		if !acquireActive {
			acquireMu.Unlock()
			return
		}
		acquireTimedOut = true
		acquireMu.Unlock()
		cancelDL()
	})

	resp, err := d.client.Do(httpReq)

	acquireMu.Lock()
	acquireActive = false
	didAcquireTimeout := acquireTimedOut
	acquireMu.Unlock()
	acquireTimer.Stop()

	if err != nil {
		if didAcquireTimeout && ctx.Err() == nil {
			emit(dto.UpdateDownloadFailed, 0, req.ExpectedSize)
			timeoutErr := dto.NewAppError(dto.ErrConnectionFailed, "下载更新安装包响应超时，请重试", "response acquisition timeout")
			timeoutErr.RetrySafe = true
			return nil, timeoutErr
		}
		mapped := mapNetworkError(ctx, dlCtx, err, "下载更新安装包失败，请检查网络连接")
		if errors.Is(ctx.Err(), context.Canceled) {
			emit(dto.UpdateDownloadCanceled, 0, req.ExpectedSize)
		} else {
			emit(dto.UpdateDownloadFailed, 0, req.ExpectedSize)
		}
		return nil, mapped
	}
	defer resp.Body.Close()
	if didAcquireTimeout && ctx.Err() == nil {
		emit(dto.UpdateDownloadFailed, 0, req.ExpectedSize)
		timeoutErr := dto.NewAppError(dto.ErrConnectionFailed, "下载更新安装包响应超时，请重试", "response acquisition timeout")
		timeoutErr.RetrySafe = true
		return nil, timeoutErr
	}

	if resp.StatusCode != http.StatusOK {
		emit(dto.UpdateDownloadFailed, 0, req.ExpectedSize)
		appErr := dto.NewAppError(
			dto.ErrConnectionFailed,
			fmt.Sprintf("下载更新安装包失败 (HTTP %d)", resp.StatusCode),
			"",
		)
		appErr.RetrySafe = resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests
		return nil, appErr
	}

	if resp.ContentLength > d.maxDownloadBytes {
		emit(dto.UpdateDownloadFailed, 0, resp.ContentLength)
		return nil, dto.NewAppError(dto.ErrInternal, "安装包体积超过安全上限 (512 MiB)，已中止下载", fmt.Sprintf("contentLength=%d", resp.ContentLength))
	}

	totalBytes := resp.ContentLength
	if totalBytes <= 0 && req.ExpectedSize > 0 {
		totalBytes = req.ExpectedSize
	}
	if totalBytes < 0 {
		totalBytes = 0
	}

	tmpFile, err := os.CreateTemp(parentDir, ".hesper-update-*.tmp")
	if err != nil {
		emit(dto.UpdateDownloadFailed, 0, totalBytes)
		return nil, dto.NewAppError(dto.ErrInternal, "创建临时下载文件失败", err.Error())
	}
	tmpPath := tmpFile.Name()
	tmpClosed := false
	committed := false
	defer func() {
		if !tmpClosed {
			_ = tmpFile.Close()
		}
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()

	emit(dto.UpdateDownloadRunning, 0, totalBytes)

	bw := bufio.NewWriterSize(tmpFile, 64*1024)
	hasher := sha256.New()
	limitedReader := io.LimitReader(resp.Body, d.maxDownloadBytes+1)
	buf := make([]byte, 32*1024)

	var downloaded int64
	lastEmit := time.Now()

	// Mutex + generation-retired idle watchdog armed strictly while limitedReader.Read blocks,
	// so slow local disk writes or progress callbacks can never trigger a network idle timeout.
	var readMu sync.Mutex
	readInProgress := false
	var readGen uint64
	idleTimedOut := false

	armReadWatchdog := func() *time.Timer {
		readMu.Lock()
		readGen++
		gen := readGen
		readInProgress = true
		readMu.Unlock()

		return time.AfterFunc(d.idleTimeout, func() {
			readMu.Lock()
			if !readInProgress || readGen != gen {
				readMu.Unlock()
				return
			}
			idleTimedOut = true
			readMu.Unlock()
			cancelDL()
		})
	}

	retireReadWatchdog := func(t *time.Timer) bool {
		readMu.Lock()
		readInProgress = false
		timedOut := idleTimedOut
		readMu.Unlock()
		t.Stop()
		return timedOut
	}

	for {
		if err := ctx.Err(); err != nil {
			emit(dto.UpdateDownloadCanceled, downloaded, totalBytes)
			canceled := dto.NewAppError(dto.ErrStatementCanceled, "更新下载已取消", err.Error())
			canceled.RetrySafe = true
			return nil, canceled
		}

		readTimer := armReadWatchdog()
		n, readErr := limitedReader.Read(buf)
		didIdleTimeout := retireReadWatchdog(readTimer)

		if didIdleTimeout && ctx.Err() == nil {
			emit(dto.UpdateDownloadFailed, downloaded, totalBytes)
			timeoutErr := dto.NewAppError(dto.ErrConnectionFailed, "下载更新安装包长时间无响应，请重试", "body read idle timeout")
			timeoutErr.RetrySafe = true
			return nil, timeoutErr
		}

		if n > 0 {
			downloaded += int64(n)
			if downloaded > d.maxDownloadBytes {
				emit(dto.UpdateDownloadFailed, downloaded, totalBytes)
				return nil, dto.NewAppError(dto.ErrInternal, "安装包体积超过安全上限 (512 MiB)，已中止下载", "")
			}

			chunk := buf[:n]
			if _, wErr := bw.Write(chunk); wErr != nil {
				emit(dto.UpdateDownloadFailed, downloaded, totalBytes)
				return nil, dto.NewAppError(dto.ErrInternal, "写入临时安装包文件失败", wErr.Error())
			}
			_, _ = hasher.Write(chunk)

			if time.Since(lastEmit) >= d.progressInterval {
				emit(dto.UpdateDownloadRunning, downloaded, totalBytes)
				lastEmit = time.Now()
			}
		}

		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			if errors.Is(ctx.Err(), context.Canceled) || errors.Is(readErr, context.Canceled) {
				emit(dto.UpdateDownloadCanceled, downloaded, totalBytes)
				canceled := dto.NewAppError(dto.ErrStatementCanceled, "更新下载已取消", readErr.Error())
				canceled.RetrySafe = true
				return nil, canceled
			}
			emit(dto.UpdateDownloadFailed, downloaded, totalBytes)
			return nil, mapNetworkError(ctx, dlCtx, readErr, "下载更新安装包中断，请重试")
		}
	}

	effectiveTotal := totalBytes
	if effectiveTotal <= 0 {
		effectiveTotal = downloaded
	}
	if err := ctx.Err(); err != nil {
		emit(dto.UpdateDownloadCanceled, downloaded, effectiveTotal)
		canceled := dto.NewAppError(dto.ErrStatementCanceled, "更新下载已取消", err.Error())
		canceled.RetrySafe = true
		return nil, canceled
	}

	emit(dto.UpdateDownloadVerifying, downloaded, effectiveTotal)

	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(actualSHA), []byte(expectedSHA)) != 1 {
		emit(dto.UpdateDownloadFailed, downloaded, effectiveTotal)
		mismatchErr := dto.NewAppError(
			dto.ErrInternal,
			"安装包 SHA-256 校验失败，已自动清理临时文件",
			fmt.Sprintf("expected=%s actual=%s", expectedSHA, actualSHA),
		)
		mismatchErr.RetrySafe = true
		return nil, mismatchErr
	}

	if err := bw.Flush(); err != nil {
		emit(dto.UpdateDownloadFailed, downloaded, effectiveTotal)
		return nil, dto.NewAppError(dto.ErrInternal, "刷新临时安装包缓冲失败", err.Error())
	}
	if err := tmpFile.Sync(); err != nil {
		emit(dto.UpdateDownloadFailed, downloaded, effectiveTotal)
		return nil, dto.NewAppError(dto.ErrInternal, "同步临时安装包到磁盘失败", err.Error())
	}
	if err := tmpFile.Close(); err != nil {
		tmpClosed = true
		emit(dto.UpdateDownloadFailed, downloaded, effectiveTotal)
		return nil, dto.NewAppError(dto.ErrInternal, "关闭临时安装包文件失败", err.Error())
	}
	tmpClosed = true

	if err := ctx.Err(); err != nil {
		emit(dto.UpdateDownloadCanceled, downloaded, effectiveTotal)
		canceled := dto.NewAppError(dto.ErrStatementCanceled, "更新下载已取消", err.Error())
		canceled.RetrySafe = true
		return nil, canceled
	}

	if err := replaceFileAtomic(tmpPath, destPath); err != nil {
		emit(dto.UpdateDownloadFailed, downloaded, effectiveTotal)
		return nil, dto.NewAppError(dto.ErrInternal, "写入目标安装包文件失败", err.Error())
	}
	committed = true

	emit(dto.UpdateDownloadSucceeded, downloaded, downloaded)
	return &dto.UpdateDownloadResult{
		TaskID:         taskID,
		SavedPath:      destPath,
		BytesWritten:   downloaded,
		VerifiedSHA256: actualSHA,
	}, nil
}

func calcPercent(downloaded, total int64) float64 {
	if total <= 0 {
		return 0
	}
	p := (float64(downloaded) / float64(total)) * 100.0
	if p < 0 {
		return 0
	}
	if p > 100 {
		return 100
	}
	return math.Round(p*10) / 10
}
