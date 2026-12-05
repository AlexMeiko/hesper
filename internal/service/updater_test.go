package service_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hesper/internal/binding"
	"hesper/internal/dto"
	"hesper/internal/service"
	"hesper/internal/updater"
	"hesper/internal/version"
)

func TestUpdaterServiceGetAppInfo(t *testing.T) {
	svc := service.NewUpdaterService(service.UpdaterServiceOptions{
		Version:   "0.5.0-dev",
		Commit:    "1d8a280",
		BuildDate: "2026-12-05T10:00:00Z",
		GOOS:      "windows",
		GOARCH:    "amd64",
	})
	info := svc.GetAppInfo()
	if info.Version != "0.5.0-dev" || info.Commit != "1d8a280" || info.BuildDate != "2026-12-05T10:00:00Z" ||
		info.OS != "windows" || info.Arch != "amd64" || info.RepoURL != "https://github.com/AlexMeiko/hesper" {
		t.Fatalf("unexpected AppInfo: %+v", info)
	}

	defaultInfo := service.NewUpdaterService(service.UpdaterServiceOptions{}).GetAppInfo()
	if defaultInfo.Version != version.Version || defaultInfo.Version != "0.0.0-dev" {
		t.Fatalf("default AppInfo.Version = %q, want %q (version.Version=%q)", defaultInfo.Version, "0.0.0-dev", version.Version)
	}
}

func TestUpdaterServiceCheckForUpdatesDeduplication(t *testing.T) {
	var hits atomic.Int32
	gate := make(chan struct{})

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		<-gate
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v0.6.0",
			"name":     "Hesper v0.6.0",
			"html_url": "https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0",
		})
	}))
	defer srv.Close()

	checker := updater.NewChecker(updater.CheckerConfig{
		CurrentVersion:  "0.5.0-dev",
		APIBaseURL:      srv.URL,
		AllowedAPIHosts: []string{"127.0.0.1"},
		HTTPClient:      srv.Client(),
	})
	svc := service.NewUpdaterService(service.UpdaterServiceOptions{
		Version: "0.5.0-dev",
		Checker: checker,
	})

	const callers = 6
	results := make([]*dto.UpdateCheckResult, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	wg.Add(callers)

	for i := 0; i < callers; i++ {
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = svc.CheckForUpdates(context.Background())
		}(i)
	}

	// Wait until the single flight hits the mock server, then release.
	deadline := time.Now().Add(3 * time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	// Give sibling goroutines a brief moment to join the in-flight check.
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()

	if got := hits.Load(); got != 1 {
		t.Fatalf("expected exactly 1 deduplicated GitHub API call, got %d", got)
	}
	for i := 0; i < callers; i++ {
		if errs[i] != nil {
			t.Fatalf("caller %d error: %v", i, errs[i])
		}
		if results[i] == nil || !results[i].HasUpdate || results[i].LatestVersion != "0.6.0" {
			t.Fatalf("caller %d unexpected result: %+v", i, results[i])
		}
	}
	// Ensure callers receive independent struct copies.
	results[0].ReleaseNotes = "mutated"
	if results[1].ReleaseNotes == "mutated" {
		t.Fatalf("expected shallow copy isolation across deduplicated callers")
	}
}

func TestUpdaterServiceDownloadAndCancelRaceSafe(t *testing.T) {
	chunkStarted := make(chan struct{}, 1)
	releaseStream := make(chan struct{})

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow.zip" {
			flusher, _ := w.(http.Flusher)
			w.Header().Set("Content-Length", "1048576")
			_, _ = w.Write(bytes.Repeat([]byte("A"), 8192))
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case chunkStarted <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
				return
			case <-releaseStream:
				return
			}
		}
		_, _ = w.Write([]byte("verified-installer-payload"))
	}))
	defer srv.Close()
	defer close(releaseStream)

	dl := updater.NewDownloader(updater.DownloaderConfig{
		AllowedDownloadHosts: []string{"127.0.0.1"},
		HTTPClient:           srv.Client(),
		ProgressInterval:     5 * time.Millisecond,
	})
	svc := service.NewUpdaterService(service.UpdaterServiceOptions{
		Version:    "0.5.0-dev",
		Downloader: dl,
	})

	var progMu sync.Mutex
	var progressEvents []dto.UpdateDownloadProgress
	svc.SetOnProgress(func(evt dto.UpdateDownloadProgress) {
		progMu.Lock()
		progressEvents = append(progressEvents, evt)
		progMu.Unlock()
	})

	dir := t.TempDir()
	destPath := filepath.Join(dir, "Hesper-0.6.0.zip")
	existing := []byte("keep-me-intact")
	if err := os.WriteFile(destPath, existing, 0o600); err != nil {
		t.Fatalf("seed dest: %v", err)
	}

	if svc.CancelUpdateDownload("non-existent-task") {
		t.Fatalf("expected false for unknown taskID")
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := svc.DownloadUpdate(context.Background(), dto.UpdateDownloadRequest{
			TaskID:         "dl-cancel-1",
			AssetURL:       srv.URL + "/slow.zip",
			ExpectedSHA256: strings.Repeat("a", 64),
			DestPath:       destPath,
		})
		errCh <- err
	}()

	select {
	case <-chunkStarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for slow stream to start")
	}

	if !svc.CancelUpdateDownload("dl-cancel-1") {
		t.Fatalf("expected CancelUpdateDownload to return true for active download")
	}
	if svc.CancelUpdateDownload("dl-cancel-1") {
		t.Fatalf("expected second CancelUpdateDownload to return false")
	}

	err := <-errCh
	var appErr *dto.AppError
	if !errors.As(err, &appErr) || appErr.Code != dto.ErrStatementCanceled {
		t.Fatalf("expected ErrStatementCanceled after cancel, got %v", err)
	}

	// Verify existing file preserved and zero leftover temp files.
	gotExisting, readErr := os.ReadFile(destPath)
	if readErr != nil || !bytes.Equal(gotExisting, existing) {
		t.Fatalf("existing file must remain untouched on cancel: %v %q", readErr, gotExisting)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".hesper-update-") {
			t.Fatalf("leftover temp file after cancel: %s", e.Name())
		}
	}

	// Verify successful download through UpdaterService.
	payload := []byte("verified-installer-payload")
	sum := sha256.Sum256(payload)
	wantHash := hex.EncodeToString(sum[:])

	res, err := svc.DownloadUpdate(context.Background(), dto.UpdateDownloadRequest{
		TaskID:         "dl-ok-2",
		AssetURL:       srv.URL + "/ok.zip",
		ExpectedSHA256: wantHash,
		DestPath:       destPath,
	})
	if err != nil {
		t.Fatalf("verified DownloadUpdate failed: %v", err)
	}
	if res.VerifiedSHA256 != wantHash || res.BytesWritten != int64(len(payload)) || res.SavedPath != destPath {
		t.Fatalf("unexpected DownloadUpdate result: %+v", res)
	}

	progMu.Lock()
	sawSucceeded := false
	for _, evt := range progressEvents {
		if evt.TaskID == "dl-ok-2" && evt.Status == dto.UpdateDownloadSucceeded && evt.Percent == 100 {
			sawSucceeded = true
		}
	}
	progMu.Unlock()
	if !sawSucceeded {
		t.Fatalf("expected succeeded progress event for dl-ok-2")
	}
}

func TestUpdaterServiceOpenReleaseURLAllowlist(t *testing.T) {
	svc := service.NewUpdaterService(service.UpdaterServiceOptions{})

	// Without opener configured, valid URL returns ErrUnsupported.
	err := svc.OpenReleaseURL("https://github.com/AlexMeiko/hesper/releases")
	var appErr *dto.AppError
	if !errors.As(err, &appErr) || appErr.Code != dto.ErrUnsupported {
		t.Fatalf("expected ErrUnsupported when opener nil, got %v", err)
	}

	var opened []string
	svc.SetURLOpener(func(u string) error {
		opened = append(opened, u)
		return nil
	})

	// Reject malicious URLs before calling opener.
	blocked := []string{
		"javascript:alert(1)",
		"file:///C:/Windows/System32/cmd.exe",
		"http://github.com/AlexMeiko/hesper/releases",
		"https://evil.example.com/AlexMeiko/hesper/releases",
		"https://github.com/AlexMeiko/hesper-evil/releases",
		"https://github.com/AlexMeiko/hesper/../../evil/repo",
	}
	for _, u := range blocked {
		err := svc.OpenReleaseURL(u)
		var blockedErr *dto.AppError
		if !errors.As(err, &blockedErr) || blockedErr.Code != dto.ErrInvalidArgument {
			t.Fatalf("OpenReleaseURL(%q): expected ErrInvalidArgument, got %v", u, err)
		}
	}
	if len(opened) != 0 {
		t.Fatalf("blocked URLs must never invoke opener, got %v", opened)
	}

	valid := "https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0"
	if err := svc.OpenReleaseURL(valid); err != nil {
		t.Fatalf("OpenReleaseURL(%q) unexpected error: %v", valid, err)
	}
	if len(opened) != 1 || opened[0] != valid {
		t.Fatalf("expected opener called with %q, got %v", valid, opened)
	}
}

func TestUpdaterBindingPickSavePathSanitizationAndWailsMethodIDs(t *testing.T) {
	svc := service.NewUpdaterService(service.UpdaterServiceOptions{})
	b := binding.NewUpdaterBinding(svc)

	// Nil picker returns ErrUnsupported.
	if _, err := b.PickUpdateSavePath("Hesper-0.6.0.zip"); err == nil {
		t.Fatalf("expected error when save path picker not attached")
	}

	var receivedDefault string
	binding.AttachUpdateSavePathPicker(b, func(defaultName string) (string, error) {
		receivedDefault = defaultName
		return filepath.Join(os.TempDir(), defaultName), nil
	})

	picked, err := b.PickUpdateSavePath(`../../evil\Hesper-0.6.0-windows-x86_64.zip`)
	if err != nil {
		t.Fatalf("PickUpdateSavePath failed: %v", err)
	}
	if receivedDefault != "Hesper-0.6.0-windows-x86_64.zip" {
		t.Fatalf("expected sanitized basename, got %q", receivedDefault)
	}
	if !strings.HasSuffix(picked, "Hesper-0.6.0-windows-x86_64.zip") {
		t.Fatalf("unexpected picked path: %q", picked)
	}

	// Verify exact exported method surface and Wails v3 FNV-1a method binding IDs
	// without initializing global Wails GUI state.
	ptrType := reflect.TypeOf(b)
	elemType := ptrType.Elem()

	expectedIDs := map[string]uint32{
		"GetAppInfo":           3480939713,
		"CheckForUpdates":      1054466021,
		"PickUpdateSavePath":   55232924,
		"DownloadUpdate":       1141058927,
		"CancelUpdateDownload": 3356644297,
		"OpenReleaseURL":       1304129376,
	}
	if ptrType.NumMethod() != len(expectedIDs) {
		t.Fatalf("UpdaterBinding exported method count = %d, want %d (must not expose Attach* helpers)", ptrType.NumMethod(), len(expectedIDs))
	}
	for i := 0; i < ptrType.NumMethod(); i++ {
		m := ptrType.Method(i)
		wantID, ok := expectedIDs[m.Name]
		if !ok {
			t.Fatalf("unexpected exported method on UpdaterBinding: %s", m.Name)
		}
		fqn := fmt.Sprintf("%s.%s.%s", elemType.PkgPath(), elemType.Name(), m.Name)
		h := fnv.New32a()
		_, _ = h.Write([]byte(fqn))
		if gotID := h.Sum32(); gotID != wantID {
			t.Fatalf("Wails binding ID for %s = %d, want %d", fqn, gotID, wantID)
		}
	}
}

func TestUpdaterServicePartialCallerCancelAndCancelAll(t *testing.T) {
	gate := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-gate:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.6.0",
				"html_url": "https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0",
			})
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	checker := updater.NewChecker(updater.CheckerConfig{
		CurrentVersion:  "0.5.0-dev",
		APIBaseURL:      srv.URL,
		AllowedAPIHosts: []string{"127.0.0.1"},
		HTTPClient:      srv.Client(),
	})
	svc := service.NewUpdaterService(service.UpdaterServiceOptions{
		Version: "0.5.0-dev",
		Checker: checker,
	})

	ctxA, cancelA := context.WithCancel(context.Background())
	errChA := make(chan error, 1)
	resChB := make(chan *dto.UpdateCheckResult, 1)
	errChB := make(chan error, 1)

	go func() {
		_, err := svc.CheckForUpdates(ctxA)
		errChA <- err
	}()
	go func() {
		res, err := svc.CheckForUpdates(context.Background())
		resChB <- res
		errChB <- err
	}()

	time.Sleep(30 * time.Millisecond)
	cancelA()

	errA := <-errChA
	var appErrA *dto.AppError
	if !errors.As(errA, &appErrA) || appErrA.Code != dto.ErrStatementCanceled {
		t.Fatalf("expected caller A ErrStatementCanceled, got %v", errA)
	}

	// Release server; caller B must still complete cleanly.
	close(gate)
	if errB := <-errChB; errB != nil {
		t.Fatalf("caller B unexpected error: %v", errB)
	}
	if resB := <-resChB; resB == nil || !resB.HasUpdate || resB.LatestVersion != "0.6.0" {
		t.Fatalf("caller B unexpected result: %+v", resB)
	}

	// CancelAll cancels active downloads cleanly.
	started := make(chan struct{}, 1)
	dlSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("chunk"))
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer dlSrv.Close()

	dlSvc := service.NewUpdaterService(service.UpdaterServiceOptions{
		Downloader: updater.NewDownloader(updater.DownloaderConfig{
			AllowedDownloadHosts: []string{"127.0.0.1"},
			HTTPClient:           dlSrv.Client(),
		}),
	})

	dir := t.TempDir()
	doneErr := make(chan error, 1)
	go func() {
		_, err := dlSvc.DownloadUpdate(context.Background(), dto.UpdateDownloadRequest{
			TaskID:         "shutdown-task",
			AssetURL:       dlSrv.URL + "/file.zip",
			ExpectedSHA256: strings.Repeat("a", 64),
			DestPath:       filepath.Join(dir, "out.zip"),
		})
		doneErr <- err
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for download start")
	}

	dlSvc.CancelAll()
	err := <-doneErr
	var cancelErr *dto.AppError
	if !errors.As(err, &cancelErr) || cancelErr.Code != dto.ErrStatementCanceled {
		t.Fatalf("expected ErrStatementCanceled from CancelAll, got %v", err)
	}
}

func TestUpdaterBindingApprovedSavePathEnforcement(t *testing.T) {
	payload := []byte("binding-approved-download-payload")
	sum := sha256.Sum256(payload)
	wantHash := hex.EncodeToString(sum[:])

	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	svc := service.NewUpdaterService(service.UpdaterServiceOptions{
		Downloader: updater.NewDownloader(updater.DownloaderConfig{
			AllowedDownloadHosts: []string{"127.0.0.1"},
			HTTPClient:           srv.Client(),
		}),
	})
	b := binding.NewUpdaterBinding(svc)

	dir := t.TempDir()
	unapprovedPath := filepath.Join(dir, "unapproved.zip")
	approvedPath := filepath.Join(dir, "Hesper-0.6.0-windows-x86_64.zip")

	// When no picker is attached, DownloadUpdate delegates directly to UpdaterService.
	if _, err := b.DownloadUpdate(context.Background(), dto.UpdateDownloadRequest{
		TaskID:         "no-picker-dl",
		AssetURL:       srv.URL + "/ok.zip",
		ExpectedSHA256: wantHash,
		DestPath:       unapprovedPath,
	}); err != nil {
		t.Fatalf("DownloadUpdate without picker attached should succeed, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 HTTP hit without picker, got %d", hits.Load())
	}

	// Once native SaveFile picker is attached, only exact paths returned by PickUpdateSavePath are allowed.
	binding.AttachUpdateSavePathPicker(b, func(defaultName string) (string, error) {
		return approvedPath, nil
	})

	// Unapproved path rejected with ErrInvalidArgument and 0 HTTP calls.
	_, err := b.DownloadUpdate(context.Background(), dto.UpdateDownloadRequest{
		TaskID:         "blocked-unapproved",
		AssetURL:       srv.URL + "/ok.zip",
		ExpectedSHA256: wantHash,
		DestPath:       unapprovedPath,
	})
	var appErr *dto.AppError
	if !errors.As(err, &appErr) || appErr.Code != dto.ErrInvalidArgument {
		t.Fatalf("expected ErrInvalidArgument for unapproved DestPath, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("unapproved DestPath must not trigger HTTP download, hits=%d", hits.Load())
	}

	// Pick path -> DownloadUpdate with exact returned path succeeds.
	picked, err := b.PickUpdateSavePath("Hesper-0.6.0-windows-x86_64.zip")
	if err != nil || picked != approvedPath {
		t.Fatalf("PickUpdateSavePath got (%q, %v), want (%q, nil)", picked, err, approvedPath)
	}
	res, err := b.DownloadUpdate(context.Background(), dto.UpdateDownloadRequest{
		TaskID:         "approved-dl",
		AssetURL:       srv.URL + "/ok.zip",
		ExpectedSHA256: wantHash,
		DestPath:       picked,
	})
	if err != nil {
		t.Fatalf("approved DownloadUpdate failed: %v", err)
	}
	if res.SavedPath != approvedPath || res.VerifiedSHA256 != wantHash {
		t.Fatalf("unexpected approved download result: %+v", res)
	}

	// Approval is consumed on use: replaying same path without re-picking must be rejected.
	_, err = b.DownloadUpdate(context.Background(), dto.UpdateDownloadRequest{
		TaskID:         "replayed-dl",
		AssetURL:       srv.URL + "/ok.zip",
		ExpectedSHA256: wantHash,
		DestPath:       picked,
	})
	var replayErr *dto.AppError
	if !errors.As(err, &replayErr) || replayErr.Code != dto.ErrInvalidArgument {
		t.Fatalf("expected ErrInvalidArgument when replaying consumed save path, got %v", err)
	}
}

type blockingCloseBody struct {
	ctx           context.Context
	started       chan struct{}
	startOnce     sync.Once
	inClose       chan struct{}
	releaseClose  chan struct{}
	closeOnce     sync.Once
}

func (b *blockingCloseBody) Read(p []byte) (int, error) {
	b.startOnce.Do(func() { close(b.started) })
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *blockingCloseBody) Close() error {
	b.closeOnce.Do(func() {
		close(b.inClose)
		<-b.releaseClose
	})
	return nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestUpdaterServiceTaskIDReservedUntilWorkerExits(t *testing.T) {
	started := make(chan struct{})
	inClose := make(chan struct{})
	releaseClose := make(chan struct{})
	var callNum atomic.Int32

	payload := []byte("second-run-after-exit")
	sum := sha256.Sum256(payload)
	wantHash := hex.EncodeToString(sum[:])

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if callNum.Add(1) == 1 {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body: &blockingCloseBody{
					ctx:          req.Context(),
					started:      started,
					inClose:      inClose,
					releaseClose: releaseClose,
				},
			}, nil
		}
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: int64(len(payload)),
			Header:        http.Header{},
			Body:          io.NopCloser(bytes.NewReader(payload)),
		}, nil
	})

	svc := service.NewUpdaterService(service.UpdaterServiceOptions{
		Downloader: updater.NewDownloader(updater.DownloaderConfig{
			AllowedDownloadHosts: []string{"127.0.0.1"},
			HTTPClient:           &http.Client{Transport: rt},
		}),
	})

	dir := t.TempDir()
	destPath := filepath.Join(dir, "reserved.zip")
	workerDone := make(chan error, 1)
	go func() {
		_, err := svc.DownloadUpdate(context.Background(), dto.UpdateDownloadRequest{
			TaskID:         "reserved-task-1",
			AssetURL:       "https://127.0.0.1/file.zip",
			ExpectedSHA256: wantHash,
			DestPath:       destPath,
		})
		workerDone <- err
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for download worker start")
	}

	if !svc.CancelUpdateDownload("reserved-task-1") {
		t.Fatalf("expected first CancelUpdateDownload to return true")
	}
	if svc.CancelUpdateDownload("reserved-task-1") {
		t.Fatalf("expected repeated CancelUpdateDownload to return false")
	}

	// Wait until worker is inside deferred Close() cleanup (not yet exited DownloadUpdate).
	select {
	case <-inClose:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for canceled worker to enter cleanup")
	}

	// Reusing the same taskID while worker is still exiting must be rejected.
	_, dupErr := svc.DownloadUpdate(context.Background(), dto.UpdateDownloadRequest{
		TaskID:         "reserved-task-1",
		AssetURL:       "https://127.0.0.1/file.zip",
		ExpectedSHA256: wantHash,
		DestPath:       destPath,
	})
	var appErr *dto.AppError
	if !errors.As(dupErr, &appErr) || appErr.Code != dto.ErrInvalidArgument {
		t.Fatalf("expected ErrInvalidArgument while taskID still reserved by exiting worker, got %v", dupErr)
	}

	// Allow worker to finish cleanup and exit.
	close(releaseClose)
	err := <-workerDone
	var cancelErr *dto.AppError
	if !errors.As(err, &cancelErr) || cancelErr.Code != dto.ErrStatementCanceled {
		t.Fatalf("expected worker to return ErrStatementCanceled, got %v", err)
	}

	// Now that worker has exited, the taskID is released and may be reused cleanly.
	res, err := svc.DownloadUpdate(context.Background(), dto.UpdateDownloadRequest{
		TaskID:         "reserved-task-1",
		AssetURL:       "https://127.0.0.1/file.zip",
		ExpectedSHA256: wantHash,
		DestPath:       destPath,
	})
	if err != nil {
		t.Fatalf("expected taskID reuse after worker exit to succeed, got %v", err)
	}
	if res.VerifiedSHA256 != wantHash {
		t.Fatalf("unexpected reuse download result: %+v", res)
	}
}
