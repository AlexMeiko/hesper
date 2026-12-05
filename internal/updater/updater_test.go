package updater

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"hesper/internal/dto"
	"hesper/internal/version"
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func assertNoTempUpdateFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".hesper-update-") {
			t.Fatalf("unexpected leftover temp file: %s", e.Name())
		}
	}
}

func TestParseSemVer(t *testing.T) {
	valid := []struct {
		input     string
		canonical string
		build     string
	}{
		{"v0.5.0", "0.5.0", ""},
		{"0.5.0-dev", "0.5.0-dev", ""},
		{"0.5.0-rc.1+abc123", "0.5.0-rc.1", "abc123"},
		{"v1.2.3-alpha-1.0+build.001", "1.2.3-alpha-1.0", "build.001"},
		{"0.5.0-dev.g0123456", "0.5.0-dev.g0123456", ""},
		{"0.0.0", "0.0.0", ""},
		{"1.0.0-0a", "1.0.0-0a", ""},
	}
	for _, tc := range valid {
		v, err := ParseSemVer(tc.input)
		if err != nil {
			t.Fatalf("ParseSemVer(%q) unexpected error: %v", tc.input, err)
		}
		if v.Canonical() != tc.canonical {
			t.Fatalf("ParseSemVer(%q).Canonical() = %q, want %q", tc.input, v.Canonical(), tc.canonical)
		}
		if v.Build != tc.build {
			t.Fatalf("ParseSemVer(%q).Build = %q, want %q", tc.input, v.Build, tc.build)
		}
	}

	invalid := []string{
		"",
		"v",
		"vv0.5.0",
		"0.5",
		"0.5.0.1",
		"01.5.0",
		"0.05.0",
		"0.5.00",
		"0.5.0-",
		"0.5.0+",
		"0.5.0-01",
		"0.5.0-alpha..1",
		"0.5.0-alpha!",
		"0.5.0+build..1",
		"0.5.0+build!",
		"not-a-version",
	}
	for _, raw := range invalid {
		if _, err := ParseSemVer(raw); err == nil {
			t.Fatalf("ParseSemVer(%q) expected error, got nil", raw)
		}
	}
}

func TestSemVerComparePrecedence(t *testing.T) {
	// Strictly increasing SemVer 2.0.0 chain.
	ordered := []string{
		"0.5.0-dev",
		"0.5.0-dev.g1d8a280",
		"0.5.0-rc.1",
		"0.5.0",
		"1.0.0-1",
		"1.0.0-2",
		"1.0.0-10",
		"1.0.0-99999999999999999999",
		"1.0.0-100000000000000000000",
		"1.0.0-alpha",
		"1.0.0-alpha.1",
		"1.0.0-alpha.beta",
		"1.0.0-beta",
		"1.0.0-beta.2",
		"1.0.0-beta.11",
		"1.0.0-rc.1",
		"1.0.0",
		"1.0.1",
		"1.1.0",
		"2.0.0",
	}

	parsed := make([]SemVer, len(ordered))
	for i, s := range ordered {
		v, err := ParseSemVer(s)
		if err != nil {
			t.Fatalf("ParseSemVer(%q): %v", s, err)
		}
		parsed[i] = v
	}

	for i := 0; i < len(parsed); i++ {
		if got := parsed[i].Compare(parsed[i]); got != 0 {
			t.Fatalf("%s == %s: got %d", ordered[i], ordered[i], got)
		}
		for j := i + 1; j < len(parsed); j++ {
			if got := parsed[i].Compare(parsed[j]); got != -1 {
				t.Fatalf("expected %s < %s, got %d", ordered[i], ordered[j], got)
			}
			if got := parsed[j].Compare(parsed[i]); got != 1 {
				t.Fatalf("expected %s > %s, got %d", ordered[j], ordered[i], got)
			}
		}
	}

	// Build metadata must be ignored in precedence.
	a, _ := ParseSemVer("0.5.0-rc.1+abc123")
	b, _ := ParseSemVer("v0.5.0-rc.1+def456")
	if a.Compare(b) != 0 {
		t.Fatalf("expected build metadata to be ignored, got %d", a.Compare(b))
	}
}

func TestDevVersionPrecedenceAndUpdateCheck(t *testing.T) {
	if version.Version != "0.0.0-dev" {
		t.Fatalf("default version.Version = %q, want %q", version.Version, "0.0.0-dev")
	}

	chain := []string{
		"0.0.0-dev",
		"0.0.0-dev.gabcdef0",
		"0.1.0",
		"0.1.1-dev.gabcdef0",
		"0.1.1",
		"0.2.0",
	}
	parsed := make([]SemVer, len(chain))
	for i, s := range chain {
		v, err := ParseSemVer(s)
		if err != nil {
			t.Fatalf("ParseSemVer(%q): %v", s, err)
		}
		parsed[i] = v
	}
	for i := 0; i < len(parsed); i++ {
		for j := i + 1; j < len(parsed); j++ {
			if got := parsed[i].Compare(parsed[j]); got != -1 {
				t.Fatalf("expected %s < %s, got %d", chain[i], chain[j], got)
			}
			if got := parsed[j].Compare(parsed[i]); got != 1 {
				t.Fatalf("expected %s > %s, got %d", chain[j], chain[i], got)
			}
		}
	}

	cases := []struct {
		name           string
		currentVersion string
		wantCurrent    string
		latestTag      string
		wantHasUpdate  bool
	}{
		{
			name:           "uninjected_default_detects_v0_1_0",
			currentVersion: "",
			wantCurrent:    "0.0.0-dev",
			latestTag:      "v0.1.0",
			wantHasUpdate:  true,
		},
		{
			name:           "uninjected_default_detects_v0_2_0",
			currentVersion: "0.0.0-dev",
			wantCurrent:    "0.0.0-dev",
			latestTag:      "v0.2.0",
			wantHasUpdate:  true,
		},
		{
			name:           "ci_dev_after_v0_1_0_does_not_nag_for_v0_1_0",
			currentVersion: "0.1.1-dev.gabcdef0",
			wantCurrent:    "0.1.1-dev.gabcdef0",
			latestTag:      "v0.1.0",
			wantHasUpdate:  false,
		},
		{
			name:           "ci_dev_after_v0_1_0_detects_v0_1_1",
			currentVersion: "0.1.1-dev.gabcdef0",
			wantCurrent:    "0.1.1-dev.gabcdef0",
			latestTag:      "v0.1.1",
			wantHasUpdate:  true,
		},
		{
			name:           "ci_dev_after_v0_1_0_detects_v0_2_0",
			currentVersion: "0.1.1-dev.gabcdef0",
			wantCurrent:    "0.1.1-dev.gabcdef0",
			latestTag:      "v0.2.0",
			wantHasUpdate:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(githubRelease{
					TagName: tc.latestTag,
					HTMLURL: "https://github.com/AlexMeiko/hesper/releases/tag/" + tc.latestTag,
				})
			}))
			defer srv.Close()

			checker := NewChecker(CheckerConfig{
				CurrentVersion:       tc.currentVersion,
				APIBaseURL:           srv.URL,
				AllowedAPIHosts:      []string{"127.0.0.1"},
				AllowedDownloadHosts: []string{"127.0.0.1"},
				HTTPClient:           srv.Client(),
			})
			res, err := checker.Check(context.Background())
			if err != nil {
				t.Fatalf("Check failed: %v", err)
			}
			if res.CurrentVersion != tc.wantCurrent {
				t.Fatalf("CurrentVersion = %q, want %q", res.CurrentVersion, tc.wantCurrent)
			}
			if res.HasUpdate != tc.wantHasUpdate {
				t.Fatalf("Check(%s vs %s) HasUpdate = %v, want %v", tc.wantCurrent, tc.latestTag, res.HasUpdate, tc.wantHasUpdate)
			}
		})
	}
}

type recordingRoundTripper struct {
	mu      sync.Mutex
	visited []string
	fn      func(*http.Request) (*http.Response, error)
}

func (rt *recordingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	rt.visited = append(rt.visited, req.URL.String())
	rt.mu.Unlock()
	if rt.fn == nil {
		return nil, fmt.Errorf("unexpected outbound request to %s", req.URL.String())
	}
	return rt.fn(req)
}

func (rt *recordingRoundTripper) Visited() []string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return append([]string(nil), rt.visited...)
}

type stalledReadCloser struct {
	ctx         context.Context
	readEntered chan struct{}
	enterOnce   sync.Once
}

func (s *stalledReadCloser) Read(p []byte) (int, error) {
	s.enterOnce.Do(func() { close(s.readEntered) })
	<-s.ctx.Done()
	return 0, s.ctx.Err()
}

func (s *stalledReadCloser) Close() error { return nil }

type steppedChunkBody struct {
	ctx    context.Context
	chunks [][]byte
	delay  time.Duration
	idx    int
}

func (s *steppedChunkBody) Read(p []byte) (int, error) {
	if s.idx >= len(s.chunks) {
		return 0, io.EOF
	}
	if s.delay > 0 {
		timer := time.NewTimer(s.delay)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return 0, s.ctx.Err()
		case <-timer.C:
		}
	}
	n := copy(p, s.chunks[s.idx])
	if n < len(s.chunks[s.idx]) {
		s.chunks[s.idx] = s.chunks[s.idx][n:]
	} else {
		s.idx++
	}
	return n, nil
}

func (s *steppedChunkBody) Close() error { return nil }

func TestCheckerUpdateAvailableAndPlatformMatching(t *testing.T) {
	winHash := strings.Repeat("a", 64)
	linuxHash := strings.Repeat("b", 64)
	macArmHash := strings.Repeat("c", 64)
	macAmdHash := strings.Repeat("d", 64)

	var headerMu sync.Mutex
	var gotAccept, gotUA string
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/AlexMeiko/hesper/releases/latest":
			headerMu.Lock()
			gotAccept = r.Header.Get("Accept")
			gotUA = r.Header.Get("User-Agent")
			headerMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(githubRelease{
				TagName:     "v0.6.0",
				Name:        "Hesper v0.6.0",
				Body:        "## Release Notes\n- In-app updater",
				HTMLURL:     "https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0",
				PublishedAt: "2026-12-05T10:00:00Z",
				Assets: []githubAsset{
					{Name: "Hesper-0.6.0-windows-x86_64.zip", BrowserDownloadURL: srv.URL + "/dl/Hesper-0.6.0-windows-x86_64.zip", Size: 12345},
					{Name: "Hesper-0.6.0-x86_64.AppImage", BrowserDownloadURL: srv.URL + "/dl/Hesper-0.6.0-x86_64.AppImage", Size: 23456},
					{Name: "Hesper-0.6.0-darwin-arm64.zip", BrowserDownloadURL: srv.URL + "/dl/Hesper-0.6.0-darwin-arm64.zip", Size: 30000},
					{Name: "Hesper-0.6.0-darwin-arm64.dmg", BrowserDownloadURL: srv.URL + "/dl/Hesper-0.6.0-darwin-arm64.dmg", Size: 31000},
					{Name: "Hesper-0.6.0-darwin-amd64.zip", BrowserDownloadURL: srv.URL + "/dl/Hesper-0.6.0-darwin-amd64.zip", Size: 32000},
					{Name: "SHA256SUMS-windows.txt", BrowserDownloadURL: srv.URL + "/dl/SHA256SUMS-windows.txt", Size: 128},
					{Name: "SHA256SUMS", BrowserDownloadURL: srv.URL + "/dl/SHA256SUMS", Size: 512},
				},
			})
		case "/dl/SHA256SUMS-windows.txt":
			_, _ = fmt.Fprintf(w, "%s  Hesper-0.6.0-windows-x86_64.zip\r\n", strings.ToUpper(winHash))
		case "/dl/SHA256SUMS":
			_, _ = fmt.Fprintf(w, "%s *Hesper-0.6.0-x86_64.AppImage\n%s  ./Hesper-0.6.0-darwin-arm64.dmg\n%s  Hesper-0.6.0-darwin-amd64.zip\n",
				linuxHash, macArmHash, macAmdHash)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	platforms := []struct {
		goos      string
		goarch    string
		wantAsset string
		wantHash  string
	}{
		{"windows", "amd64", "Hesper-0.6.0-windows-x86_64.zip", winHash},
		{"linux", "amd64", "Hesper-0.6.0-x86_64.AppImage", linuxHash},
		{"darwin", "arm64", "Hesper-0.6.0-darwin-arm64.dmg", macArmHash},
		{"darwin", "amd64", "Hesper-0.6.0-darwin-amd64.zip", macAmdHash},
	}

	for _, tc := range platforms {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			checker := NewChecker(CheckerConfig{
				CurrentVersion:       "0.5.0-dev",
				GOOS:                 tc.goos,
				GOARCH:               tc.goarch,
				APIBaseURL:           srv.URL,
				AllowedAPIHosts:      []string{"127.0.0.1"},
				AllowedDownloadHosts: []string{"127.0.0.1"},
				HTTPClient:           srv.Client(),
			})
			res, err := checker.Check(context.Background())
			if err != nil {
				t.Fatalf("Check failed: %v", err)
			}
			if !res.HasUpdate || res.NoReleaseYet {
				t.Fatalf("expected HasUpdate=true, NoReleaseYet=false, got %+v", res)
			}
			if res.CurrentVersion != "0.5.0-dev" || res.LatestVersion != "0.6.0" || res.TagName != "v0.6.0" {
				t.Fatalf("unexpected version fields: %+v", res)
			}
			if res.AssetName != tc.wantAsset {
				t.Fatalf("AssetName = %q, want %q", res.AssetName, tc.wantAsset)
			}
			if res.ExpectedSHA256 != tc.wantHash {
				t.Fatalf("ExpectedSHA256 = %q, want %q", res.ExpectedSHA256, tc.wantHash)
			}
			if !res.SupportedAutoDownload {
				t.Fatalf("expected SupportedAutoDownload=true")
			}
			if res.ReleaseURL != "https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0" {
				t.Fatalf("unexpected ReleaseURL: %q", res.ReleaseURL)
			}
		})
	}

	headerMu.Lock()
	acceptVal := gotAccept
	uaVal := gotUA
	headerMu.Unlock()
	if acceptVal != "application/vnd.github+json" {
		t.Fatalf("Accept header = %q, want application/vnd.github+json", acceptVal)
	}
	if uaVal != "Hesper/0.5.0-dev" {
		t.Fatalf("User-Agent header = %q, want Hesper/0.5.0-dev", uaVal)
	}
}

func TestCheckerEdgeCases(t *testing.T) {
	t.Run("dev_less_than_stable", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(githubRelease{
				TagName: "v0.5.0",
				HTMLURL: "https://github.com/AlexMeiko/hesper/releases/tag/v0.5.0",
			})
		}))
		defer srv.Close()

		c := NewChecker(CheckerConfig{
			CurrentVersion:       "0.5.0-dev",
			APIBaseURL:           srv.URL,
			AllowedAPIHosts:      []string{"127.0.0.1"},
			AllowedDownloadHosts: []string{"127.0.0.1"},
			HTTPClient:           srv.Client(),
		})
		res, err := c.Check(context.Background())
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if !res.HasUpdate {
			t.Fatalf("expected 0.5.0-dev < 0.5.0 to report HasUpdate=true")
		}
		if res.SupportedAutoDownload {
			t.Fatalf("expected SupportedAutoDownload=false when no asset/checksum exists")
		}
	})

	t.Run("already_latest", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(githubRelease{
				TagName: "v0.5.0",
				HTMLURL: "https://github.com/AlexMeiko/hesper/releases/tag/v0.5.0",
			})
		}))
		defer srv.Close()

		c := NewChecker(CheckerConfig{
			CurrentVersion:       "0.5.0",
			APIBaseURL:           srv.URL,
			AllowedAPIHosts:      []string{"127.0.0.1"},
			AllowedDownloadHosts: []string{"127.0.0.1"},
			HTTPClient:           srv.Client(),
		})
		res, err := c.Check(context.Background())
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if res.HasUpdate || res.NoReleaseYet {
			t.Fatalf("expected up-to-date result, got %+v", res)
		}
	})

	t.Run("404_no_release_yet", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}))
		defer srv.Close()

		c := NewChecker(CheckerConfig{
			CurrentVersion:  "0.5.0-dev",
			APIBaseURL:      srv.URL,
			AllowedAPIHosts: []string{"127.0.0.1"},
			HTTPClient:      srv.Client(),
		})
		res, err := c.Check(context.Background())
		if err != nil {
			t.Fatalf("expected 404 to succeed gracefully, got error: %v", err)
		}
		if res.HasUpdate || !res.NoReleaseYet || res.SupportedAutoDownload {
			t.Fatalf("unexpected 404 result: %+v", res)
		}
		if res.ReleaseURL != "https://github.com/AlexMeiko/hesper/releases" {
			t.Fatalf("unexpected fallback ReleaseURL: %q", res.ReleaseURL)
		}
	})

	t.Run("403_and_429_rate_limit", func(t *testing.T) {
		for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.Header().Set("X-RateLimit-Reset", "1799999999")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
			}))
			c := NewChecker(CheckerConfig{
				CurrentVersion:  "0.5.0-dev",
				APIBaseURL:      srv.URL,
				AllowedAPIHosts: []string{"127.0.0.1"},
				HTTPClient:      srv.Client(),
			})
			_, err := c.Check(context.Background())
			srv.Close()
			var appErr *dto.AppError
			if !errors.As(err, &appErr) {
				t.Fatalf("status %d: expected *dto.AppError, got %v", status, err)
			}
			if appErr.Code != dto.ErrConnectionFailed || !appErr.RetrySafe {
				t.Fatalf("status %d: unexpected appErr: %+v", status, appErr)
			}
		}
	})

	t.Run("malformed_json", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"tag_name":`))
		}))
		defer srv.Close()

		c := NewChecker(CheckerConfig{
			CurrentVersion:  "0.5.0-dev",
			APIBaseURL:      srv.URL,
			AllowedAPIHosts: []string{"127.0.0.1"},
			HTTPClient:      srv.Client(),
		})
		_, err := c.Check(context.Background())
		var appErr *dto.AppError
		if !errors.As(err, &appErr) || appErr.Code != dto.ErrInternal {
			t.Fatalf("expected ErrInternal for malformed JSON, got %v", err)
		}
	})

	t.Run("oversized_api_body", func(t *testing.T) {
		// Serve syntactically valid release JSON exceeding MaxAPIResponseBytes (2 MiB)
		// to verify the size-limit error specifically rather than JSON syntax failure.
		validHugeJSON := `{"tag_name":"v0.6.0","html_url":"https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0","body":"` +
			strings.Repeat("a", MaxAPIResponseBytes+64*1024) + `"}`
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, validHugeJSON)
		}))
		defer srv.Close()

		c := NewChecker(CheckerConfig{
			CurrentVersion:  "0.5.0-dev",
			APIBaseURL:      srv.URL,
			AllowedAPIHosts: []string{"127.0.0.1"},
			HTTPClient:      srv.Client(),
		})
		_, err := c.Check(context.Background())
		var appErr *dto.AppError
		if !errors.As(err, &appErr) || appErr.Code != dto.ErrInternal || !strings.Contains(appErr.Message, "2 MiB") {
			t.Fatalf("expected ErrInternal with 2 MiB size-limit message, got %v", err)
		}
	})

	t.Run("release_notes_utf8_truncation_and_missing_checksum", func(t *testing.T) {
		longChinese := strings.Repeat("更新日志测试内容", 3000) // > 16 KiB
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/AlexMeiko/hesper/releases/latest":
				_ = json.NewEncoder(w).Encode(githubRelease{
					TagName: "v0.6.0",
					Body:    longChinese,
					HTMLURL: "https://evil.example.com/phish", // must be replaced with safe fallback!
					Assets: []githubAsset{
						{Name: "Hesper-0.6.0-windows-x86_64.zip", BrowserDownloadURL: srv.URL + "/dl/win.zip", Size: 100},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := NewChecker(CheckerConfig{
			CurrentVersion:       "0.5.0-dev",
			GOOS:                 "windows",
			GOARCH:               "amd64",
			APIBaseURL:           srv.URL,
			AllowedAPIHosts:      []string{"127.0.0.1"},
			AllowedDownloadHosts: []string{"127.0.0.1"},
			HTTPClient:           srv.Client(),
		})
		res, err := c.Check(context.Background())
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if !res.ReleaseNotesTruncated || len(res.ReleaseNotes) > MaxReleaseNotesBytes || !utf8.ValidString(res.ReleaseNotes) {
			t.Fatalf("invalid UTF-8 truncation: len=%d truncated=%v valid=%v", len(res.ReleaseNotes), res.ReleaseNotesTruncated, utf8.ValidString(res.ReleaseNotes))
		}
		if res.SupportedAutoDownload {
			t.Fatalf("must NOT allow auto-download without SHA256SUMS")
		}
		if res.ReleaseURL != "https://github.com/AlexMeiko/hesper/releases" {
			t.Fatalf("malicious html_url must fallback safely, got %q", res.ReleaseURL)
		}
	})

	t.Run("windows_unified_sha256sums_fallback_and_offline", func(t *testing.T) {
		winHash := strings.Repeat("e", 64)
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/AlexMeiko/hesper/releases/latest":
				_ = json.NewEncoder(w).Encode(githubRelease{
					TagName: "v0.6.0",
					HTMLURL: "https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0",
					Assets: []githubAsset{
						{Name: "Hesper-0.6.0-windows-x86_64.zip", BrowserDownloadURL: srv.URL + "/dl/Hesper-0.6.0-windows-x86_64.zip", Size: 12345},
						{Name: "SHA256SUMS", BrowserDownloadURL: srv.URL + "/dl/SHA256SUMS", Size: 128},
					},
				})
			case "/dl/SHA256SUMS":
				_, _ = fmt.Fprintf(w, "%s  Hesper-0.6.0-windows-x86_64.zip\n", winHash)
			default:
				http.NotFound(w, r)
			}
		}))

		c := NewChecker(CheckerConfig{
			CurrentVersion:       "0.5.0-dev",
			GOOS:                 "windows",
			GOARCH:               "amd64",
			APIBaseURL:           srv.URL,
			AllowedAPIHosts:      []string{"127.0.0.1"},
			AllowedDownloadHosts: []string{"127.0.0.1"},
			HTTPClient:           srv.Client(),
		})
		res, err := c.Check(context.Background())
		if err != nil {
			srv.Close()
			t.Fatalf("Check unified SHA256SUMS: %v", err)
		}
		if !res.SupportedAutoDownload || res.ExpectedSHA256 != winHash {
			srv.Close()
			t.Fatalf("expected unified SHA256SUMS fallback to succeed, got %+v", res)
		}

		// Close server to test network offline handling cleanly.
		srv.Close()
		_, offlineErr := c.Check(context.Background())
		var appErr *dto.AppError
		if !errors.As(offlineErr, &appErr) || appErr.Code != dto.ErrConnectionFailed || !appErr.RetrySafe {
			t.Fatalf("expected retryable ErrConnectionFailed when offline, got %v", offlineErr)
		}
	})

	t.Run("rejects_foreign_github_repo_asset_and_checksum_urls", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(githubRelease{
				TagName: "v0.6.0",
				HTMLURL: "https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0",
				Assets: []githubAsset{
					{
						Name:               "Hesper-0.6.0-windows-x86_64.zip",
						BrowserDownloadURL: "https://github.com/OtherOwner/evil/releases/download/v0.6.0/Hesper-0.6.0-windows-x86_64.zip",
						Size:               12345,
					},
					{
						Name:               "SHA256SUMS",
						BrowserDownloadURL: "https://github.com/OtherOwner/evil/releases/download/v0.6.0/SHA256SUMS",
						Size:               128,
					},
				},
			})
		}))
		defer srv.Close()

		c := NewChecker(CheckerConfig{
			CurrentVersion:       "0.5.0-dev",
			GOOS:                 "windows",
			GOARCH:               "amd64",
			APIBaseURL:           srv.URL,
			AllowedAPIHosts:      []string{"127.0.0.1"},
			AllowedDownloadHosts: DefaultDownloadHosts,
			HTTPClient:           srv.Client(),
		})
		res, err := c.Check(context.Background())
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if res.AssetURL != "" || res.ExpectedSHA256 != "" || res.SupportedAutoDownload {
			t.Fatalf("foreign github.com repo asset must be rejected, got %+v", res)
		}
	})

	t.Run("allowed_package_with_foreign_or_cdn_checksum_url_never_fetched", func(t *testing.T) {
		pkgURL := "https://github.com/AlexMeiko/hesper/releases/download/v0.6.0/Hesper-0.6.0-windows-x86_64.zip"
		foreignChecksumURL := "https://github.com/OtherOwner/evil/releases/download/v0.6.0/SHA256SUMS-windows.txt"
		cdnChecksumURL := "https://objects.githubusercontent.com/github-production-release-asset-123/SHA256SUMS"

		rt := &recordingRoundTripper{
			fn: func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != "https://api.github.com/repos/AlexMeiko/hesper/releases/latest" {
					return nil, fmt.Errorf("unexpected request to %s", req.URL.String())
				}
				body, _ := json.Marshal(githubRelease{
					TagName: "v0.6.0",
					HTMLURL: "https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0",
					Assets: []githubAsset{
						{Name: "Hesper-0.6.0-windows-x86_64.zip", BrowserDownloadURL: pkgURL, Size: 12345},
						{Name: "SHA256SUMS-windows.txt", BrowserDownloadURL: foreignChecksumURL, Size: 128},
						{Name: "SHA256SUMS", BrowserDownloadURL: cdnChecksumURL, Size: 128},
					},
				})
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(body)),
				}, nil
			},
		}

		c := NewChecker(CheckerConfig{
			CurrentVersion: "0.5.0-dev",
			GOOS:           "windows",
			GOARCH:         "amd64",
			HTTPClient:     &http.Client{Transport: rt},
		})
		res, err := c.Check(context.Background())
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if res.AssetName != "Hesper-0.6.0-windows-x86_64.zip" || res.AssetURL != pkgURL {
			t.Fatalf("expected valid package metadata preserved, got name=%q url=%q", res.AssetName, res.AssetURL)
		}
		if res.ExpectedSHA256 != "" || res.SupportedAutoDownload {
			t.Fatalf("expected empty ExpectedSHA256 and SupportedAutoDownload=false, got %+v", res)
		}
		visited := rt.Visited()
		if len(visited) != 1 || visited[0] != "https://api.github.com/repos/AlexMeiko/hesper/releases/latest" {
			t.Fatalf("expected 0 requests to foreign/CDN checksum URLs, visited=%v", visited)
		}
	})

	t.Run("asset_size_boundary_for_supported_auto_download", func(t *testing.T) {
		winHash := strings.Repeat("a", 64)
		cases := []struct {
			name        string
			size        int64
			wantAutoDL  bool
			wantHasHash bool
		}{
			{"exact_max_download_bytes", MaxDownloadBytes, true, true},
			{"exceeds_max_download_bytes", MaxDownloadBytes + 1, false, false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var srv *httptest.Server
				srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/repos/AlexMeiko/hesper/releases/latest":
						_ = json.NewEncoder(w).Encode(githubRelease{
							TagName: "v0.6.0",
							HTMLURL: "https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0",
							Assets: []githubAsset{
								{Name: "Hesper-0.6.0-windows-x86_64.zip", BrowserDownloadURL: srv.URL + "/dl/win.zip", Size: tc.size},
								{Name: "SHA256SUMS", BrowserDownloadURL: srv.URL + "/dl/SHA256SUMS", Size: 128},
							},
						})
					case "/dl/SHA256SUMS":
						_, _ = fmt.Fprintf(w, "%s  Hesper-0.6.0-windows-x86_64.zip\n", winHash)
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				c := NewChecker(CheckerConfig{
					CurrentVersion:       "0.5.0-dev",
					GOOS:                 "windows",
					GOARCH:               "amd64",
					APIBaseURL:           srv.URL,
					AllowedAPIHosts:      []string{"127.0.0.1"},
					AllowedDownloadHosts: []string{"127.0.0.1"},
					HTTPClient:           srv.Client(),
				})
				res, err := c.Check(context.Background())
				if err != nil {
					t.Fatalf("Check: %v", err)
				}
				if res.SupportedAutoDownload != tc.wantAutoDL {
					t.Fatalf("AssetSize=%d: SupportedAutoDownload=%v, want %v", tc.size, res.SupportedAutoDownload, tc.wantAutoDL)
				}
				if (res.ExpectedSHA256 != "") != tc.wantHasHash {
					t.Fatalf("AssetSize=%d: ExpectedSHA256=%q, wantHasHash=%v", tc.size, res.ExpectedSHA256, tc.wantHasHash)
				}
				if res.ReleaseURL != "https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0" {
					t.Fatalf("ReleaseURL must always be preserved, got %q", res.ReleaseURL)
				}
			})
		}
	})

	t.Run("arch_token_matching_ignores_version_and_build_metadata", func(t *testing.T) {
		assets := []githubAsset{
			{Name: "Hesper-0.6.0+arm64-windows-x86_64.zip", BrowserDownloadURL: "https://github.com/AlexMeiko/hesper/releases/download/v0.6.0/Hesper-0.6.0+arm64-windows-x86_64.zip", Size: 100},
			{Name: "Hesper-0.6.0-arm64-windows-x86_64.zip", BrowserDownloadURL: "https://github.com/AlexMeiko/hesper/releases/download/v0.6.0/Hesper-0.6.0-arm64-windows-x86_64.zip", Size: 100},
			{Name: "Hesper-0.6.0+arm64-x86_64.AppImage", BrowserDownloadURL: "https://github.com/AlexMeiko/hesper/releases/download/v0.6.0/Hesper-0.6.0+arm64-x86_64.AppImage", Size: 100},
			{Name: "Hesper-0.6.0+amd64-darwin-arm64.dmg", BrowserDownloadURL: "https://github.com/AlexMeiko/hesper/releases/download/v0.6.0/Hesper-0.6.0+amd64-darwin-arm64.dmg", Size: 100},
		}

		if a, ok := matchPlatformAsset(assets, "windows", "arm64", "0.6.0"); ok {
			t.Fatalf("windows/arm64 must NOT match x86_64 asset with +arm64/-arm64 version metadata, got %+v", a)
		}
		if a, ok := matchPlatformAsset(assets, "windows", "amd64", "0.6.0"); !ok || !strings.HasSuffix(a.Name, "-windows-x86_64.zip") {
			t.Fatalf("windows/amd64 expected x86_64 zip, got %+v ok=%v", a, ok)
		}
		if a, ok := matchPlatformAsset(assets, "linux", "arm64", "0.6.0"); ok {
			t.Fatalf("linux/arm64 must NOT match x86_64 AppImage with +arm64 build metadata, got %+v", a)
		}
		if a, ok := matchPlatformAsset(assets, "linux", "amd64", "0.6.0"); !ok || a.Name != "Hesper-0.6.0+arm64-x86_64.AppImage" {
			t.Fatalf("linux/amd64 expected AppImage, got %+v ok=%v", a, ok)
		}
		if a, ok := matchPlatformAsset(assets, "darwin", "amd64", "0.6.0"); ok {
			t.Fatalf("darwin/amd64 must NOT match darwin-arm64 dmg with +amd64 build metadata, got %+v", a)
		}
		if a, ok := matchPlatformAsset(assets, "darwin", "arm64", "0.6.0"); !ok || a.Name != "Hesper-0.6.0+amd64-darwin-arm64.dmg" {
			t.Fatalf("darwin/arm64 expected darwin-arm64 dmg, got %+v ok=%v", a, ok)
		}

		// Regression: build metadata containing "-windows" (e.g. "+ci-windows") must not fool
		// Linux AppImage matching when releaseVersion is passed from rel.TagName.
		ciAssets := []githubAsset{
			{Name: "Hesper-0.6.0+ci-windows-x86_64.AppImage", BrowserDownloadURL: "https://github.com/AlexMeiko/hesper/releases/download/v0.6.0+ci-windows/Hesper-0.6.0+ci-windows-x86_64.AppImage", Size: 100},
			{Name: "Hesper-0.6.0+ci-windows-windows-x86_64.zip", BrowserDownloadURL: "https://github.com/AlexMeiko/hesper/releases/download/v0.6.0+ci-windows/Hesper-0.6.0+ci-windows-windows-x86_64.zip", Size: 100},
		}
		if a, ok := matchPlatformAsset(ciAssets, "linux", "amd64", "0.6.0+ci-windows"); !ok || a.Name != "Hesper-0.6.0+ci-windows-x86_64.AppImage" {
			t.Fatalf("linux/amd64 expected +ci-windows AppImage match, got %+v ok=%v", a, ok)
		}
		if a, ok := matchPlatformAsset(ciAssets, "linux", "arm64", "0.6.0+ci-windows"); ok {
			t.Fatalf("linux/arm64 must NOT match x86_64 AppImage, got %+v", a)
		}
		if a, ok := matchPlatformAsset(ciAssets, "windows", "amd64", "0.6.0+ci-windows"); !ok || a.Name != "Hesper-0.6.0+ci-windows-windows-x86_64.zip" {
			t.Fatalf("windows/amd64 expected +ci-windows zip match, got %+v ok=%v", a, ok)
		}

		// End-to-end Checker.Check with "+ci-windows" tag for Linux AppImage.
		linuxHash := strings.Repeat("b", 64)
		var ciSrv *httptest.Server
		ciSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/AlexMeiko/hesper/releases/latest":
				_ = json.NewEncoder(w).Encode(githubRelease{
					TagName: "v0.6.0+ci-windows",
					HTMLURL: "https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0+ci-windows",
					Assets: []githubAsset{
						{Name: "Hesper-0.6.0+ci-windows-x86_64.AppImage", BrowserDownloadURL: ciSrv.URL + "/dl/app.AppImage", Size: 2048},
						{Name: "SHA256SUMS", BrowserDownloadURL: ciSrv.URL + "/dl/SHA256SUMS", Size: 128},
					},
				})
			case "/dl/SHA256SUMS":
				_, _ = fmt.Fprintf(w, "%s  Hesper-0.6.0+ci-windows-x86_64.AppImage\n", linuxHash)
			default:
				http.NotFound(w, r)
			}
		}))
		defer ciSrv.Close()

		ciChecker := NewChecker(CheckerConfig{
			CurrentVersion:       "0.5.0-dev",
			GOOS:                 "linux",
			GOARCH:               "amd64",
			APIBaseURL:           ciSrv.URL,
			AllowedAPIHosts:      []string{"127.0.0.1"},
			AllowedDownloadHosts: []string{"127.0.0.1"},
			HTTPClient:           ciSrv.Client(),
		})
		ciRes, err := ciChecker.Check(context.Background())
		if err != nil {
			t.Fatalf("Checker +ci-windows failed: %v", err)
		}
		if ciRes.AssetName != "Hesper-0.6.0+ci-windows-x86_64.AppImage" || !ciRes.SupportedAutoDownload || ciRes.ExpectedSHA256 != linuxHash {
			t.Fatalf("unexpected +ci-windows check result: %+v", ciRes)
		}
	})

	t.Run("empty_whitespace_allowed_download_hosts_rejects_github", func(t *testing.T) {
		rt := &recordingRoundTripper{
			fn: func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != "https://api.github.com/repos/AlexMeiko/hesper/releases/latest" {
					return nil, fmt.Errorf("unexpected request to %s", req.URL.String())
				}
				body, _ := json.Marshal(githubRelease{
					TagName: "v0.6.0",
					HTMLURL: "https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0",
					Assets: []githubAsset{
						{Name: "Hesper-0.6.0-windows-x86_64.zip", BrowserDownloadURL: "https://github.com/AlexMeiko/hesper/releases/download/v0.6.0/Hesper-0.6.0-windows-x86_64.zip", Size: 12345},
						{Name: "SHA256SUMS", BrowserDownloadURL: "https://github.com/AlexMeiko/hesper/releases/download/v0.6.0/SHA256SUMS", Size: 128},
					},
				})
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(body)),
				}, nil
			},
		}

		c := NewChecker(CheckerConfig{
			CurrentVersion:       "0.5.0-dev",
			GOOS:                 "windows",
			GOARCH:               "amd64",
			AllowedDownloadHosts: []string{" "},
			HTTPClient:           &http.Client{Transport: rt},
		})
		res, err := c.Check(context.Background())
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if res.AssetURL != "" || res.ExpectedSHA256 != "" || res.SupportedAutoDownload {
			t.Fatalf("whitespace-only AllowedDownloadHosts must reject github.com, got %+v", res)
		}

		dlRT := &recordingRoundTripper{}
		dl := NewDownloader(DownloaderConfig{
			AllowedDownloadHosts: []string{" "},
			HTTPClient:           &http.Client{Transport: dlRT},
		})
		_, dlErr := dl.DownloadAndVerify(context.Background(), dto.UpdateDownloadRequest{
			AssetURL:       "https://github.com/AlexMeiko/hesper/releases/download/v0.6.0/Hesper-0.6.0-windows-x86_64.zip",
			ExpectedSHA256: strings.Repeat("a", 64),
			DestPath:       filepath.Join(t.TempDir(), "out.zip"),
		}, nil)
		var appErr *dto.AppError
		if !errors.As(dlErr, &appErr) || appErr.Code != dto.ErrInvalidArgument {
			t.Fatalf("expected ErrInvalidArgument for whitespace-only AllowedDownloadHosts, got %v", dlErr)
		}
		if visited := dlRT.Visited(); len(visited) != 0 {
			t.Fatalf("expected 0 requests for whitespace-only AllowedDownloadHosts, visited=%v", visited)
		}
		if _, vErr := ValidateInitialDownloadURL(
			"https://github.com/AlexMeiko/hesper/releases/download/v0.6.0/Hesper-0.6.0-windows-x86_64.zip",
			[]string{" "},
			"AlexMeiko",
			"hesper",
		); vErr == nil {
			t.Fatalf("ValidateInitialDownloadURL with whitespace-only allowlist must reject github.com")
		}
	})

	t.Run("rejects_http_and_cross_origin_api_redirect", func(t *testing.T) {
		plainHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer plainHTTP.Close()

		// Direct HTTP API rejected.
		cHTTP := NewChecker(CheckerConfig{
			CurrentVersion:  "0.5.0-dev",
			APIBaseURL:      plainHTTP.URL,
			AllowedAPIHosts: []string{"127.0.0.1"},
		})
		if _, err := cHTTP.Check(context.Background()); err == nil {
			t.Fatalf("expected plain HTTP API to be rejected")
		}

		// HTTPS -> HTTP downgrade redirect rejected.
		otherTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(githubRelease{TagName: "v0.9.0"})
		}))
		defer otherTLS.Close()

		redirectToHTTP := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, plainHTTP.URL+"/evil", http.StatusFound)
		}))
		defer redirectToHTTP.Close()

		cDowngrade := NewChecker(CheckerConfig{
			CurrentVersion:  "0.5.0-dev",
			APIBaseURL:      redirectToHTTP.URL,
			AllowedAPIHosts: []string{"127.0.0.1"},
			HTTPClient:      redirectToHTTP.Client(),
		})
		if _, err := cDowngrade.Check(context.Background()); err == nil {
			t.Fatalf("expected HTTPS -> HTTP redirect to be rejected")
		}

		// Cross-origin redirect (different port on 127.0.0.1) rejected on API.
		redirectCrossOrigin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, otherTLS.URL+"/repos/AlexMeiko/hesper/releases/latest", http.StatusFound)
		}))
		defer redirectCrossOrigin.Close()

		cCross := NewChecker(CheckerConfig{
			CurrentVersion:  "0.5.0-dev",
			APIBaseURL:      redirectCrossOrigin.URL,
			AllowedAPIHosts: []string{"127.0.0.1"},
			HTTPClient:      redirectCrossOrigin.Client(),
		})
		if _, err := cCross.Check(context.Background()); err == nil {
			t.Fatalf("expected cross-origin API redirect to be rejected")
		}
	})
}

func TestParseSHA256SumsConflictAndBOM(t *testing.T) {
	h1 := strings.Repeat("1", 64)
	h2 := strings.Repeat("2", 64)
	content := fmt.Sprintf("%s  Hesper-0.6.0.zip\n%s  Hesper-0.6.0.zip\n", h1, h2)
	if got, ok := ParseSHA256Sums(content, "Hesper-0.6.0.zip"); ok || got != "" {
		t.Fatalf("expected conflicting digests to fail closed, got %q %v", got, ok)
	}

	// Windows UTF-8 BOM at file start and CRLF must parse cleanly.
	winHash := strings.Repeat("a", 64)
	bomContent := "\uFEFF" + strings.ToUpper(winHash) + "  Hesper-0.6.0-windows-x86_64.zip\r\n"
	got, ok := ParseSHA256Sums(bomContent, "Hesper-0.6.0-windows-x86_64.zip")
	if !ok || got != winHash {
		t.Fatalf("UTF-8 BOM ParseSHA256Sums failed: got=%q ok=%v want=%q", got, ok, winHash)
	}

	// Leading BOM on a subsequent line must also parse cleanly.
	multiBOM := "\uFEFF" + h1 + "  other.zip\r\n\uFEFF" + strings.ToUpper(winHash) + " *Hesper-0.6.0-windows-x86_64.zip\r\n"
	got2, ok2 := ParseSHA256Sums(multiBOM, "Hesper-0.6.0-windows-x86_64.zip")
	if !ok2 || got2 != winHash {
		t.Fatalf("multi-line UTF-8 BOM ParseSHA256Sums failed: got=%q ok=%v want=%q", got2, ok2, winHash)
	}
}

func TestDownloaderVerifiedAtomicReplaceAndProgress(t *testing.T) {
	payload := bytes.Repeat([]byte("HESPER-RELEASE-BINARY-PAYLOAD-"), 8192) // ~240 KiB
	expectedHash := sha256Hex(payload)

	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, srv.URL+"/asset.zip", http.StatusFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dir := t.TempDir()
	destPath := filepath.Join(dir, "Hesper-0.6.0-windows-x86_64.zip")
	if err := os.WriteFile(destPath, []byte("old-file-content"), 0o600); err != nil {
		t.Fatalf("write old dest: %v", err)
	}

	dl := NewDownloader(DownloaderConfig{
		CurrentVersion:       "0.5.0-dev",
		AllowedDownloadHosts: []string{"127.0.0.1"},
		HTTPClient:           srv.Client(),
		ProgressInterval:     time.Millisecond,
	})

	var mu sync.Mutex
	var events []dto.UpdateDownloadProgress
	res, err := dl.DownloadAndVerify(context.Background(), dto.UpdateDownloadRequest{
		TaskID:         "task-ok-1",
		AssetURL:       srv.URL + "/redirect",
		ExpectedSHA256: strings.ToUpper(expectedHash),
		DestPath:       destPath,
	}, func(evt dto.UpdateDownloadProgress) {
		mu.Lock()
		events = append(events, evt)
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("DownloadAndVerify failed: %v", err)
	}
	if res.TaskID != "task-ok-1" || res.SavedPath != destPath || res.BytesWritten != int64(len(payload)) || res.VerifiedSHA256 != expectedHash {
		t.Fatalf("unexpected download result: %+v", res)
	}

	gotBytes, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("read dest: %v", err)
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("dest content mismatch after atomic replace")
	}
	assertNoTempUpdateFiles(t, dir)

	mu.Lock()
	defer mu.Unlock()
	if len(events) < 3 {
		t.Fatalf("expected running, verifying, succeeded progress events, got %d", len(events))
	}
	last := events[len(events)-1]
	if last.Status != dto.UpdateDownloadSucceeded || last.Percent != 100 || last.BytesDownloaded != int64(len(payload)) {
		t.Fatalf("unexpected terminal progress event: %+v", last)
	}
}

func TestDownloaderSHA256MismatchPreservesExistingAndCleansTemp(t *testing.T) {
	payload := []byte("tampered-release-bytes")
	wrongHash := strings.Repeat("f", 64)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dir := t.TempDir()
	destPath := filepath.Join(dir, "Hesper-0.6.0.zip")
	original := []byte("important-existing-installer")
	if err := os.WriteFile(destPath, original, 0o600); err != nil {
		t.Fatalf("seed dest: %v", err)
	}

	dl := NewDownloader(DownloaderConfig{
		AllowedDownloadHosts: []string{"127.0.0.1"},
		HTTPClient:           srv.Client(),
	})

	_, err := dl.DownloadAndVerify(context.Background(), dto.UpdateDownloadRequest{
		AssetURL:       srv.URL + "/asset.zip",
		ExpectedSHA256: wrongHash,
		DestPath:       destPath,
	}, nil)
	var appErr *dto.AppError
	if !errors.As(err, &appErr) || appErr.Code != dto.ErrInternal {
		t.Fatalf("expected ErrInternal on SHA-256 mismatch, got %v", err)
	}

	got, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("read existing dest: %v", err)
	}
	if !bytes.Equal(got, original) {
		t.Fatalf("existing file was modified on mismatch: got %q, want %q", got, original)
	}
	assertNoTempUpdateFiles(t, dir)
}

func TestDownloaderSecurityRejectionsAndSizeLimit(t *testing.T) {
	dir := t.TempDir()
	destPath := filepath.Join(dir, "out.zip")
	validHash := strings.Repeat("a", 64)

	// 1. Missing/invalid SHA-256 must fail closed before network.
	var hitCount atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount.Add(1)
		_, _ = w.Write([]byte("should not be fetched"))
	}))
	defer srv.Close()

	dl := NewDownloader(DownloaderConfig{
		AllowedDownloadHosts: []string{"127.0.0.1"},
		HTTPClient:           srv.Client(),
	})
	for _, badHash := range []string{"", "abc123", strings.Repeat("z", 64)} {
		if _, err := dl.DownloadAndVerify(context.Background(), dto.UpdateDownloadRequest{
			AssetURL:       srv.URL + "/a.zip",
			ExpectedSHA256: badHash,
			DestPath:       destPath,
		}, nil); err == nil {
			t.Fatalf("expected error for invalid hash %q", badHash)
		}
	}
	if hitCount.Load() != 0 {
		t.Fatalf("expected zero HTTP requests for invalid SHA-256, got %d", hitCount.Load())
	}

	// 2. Default production allowlist rejects HTTP, evil hosts, credential URLs, foreign github.com paths,
	// and direct starting CDN URLs (with ErrInvalidArgument and 0 outbound requests).
	prodRT := &recordingRoundTripper{}
	prodDL := NewDownloader(DownloaderConfig{
		HTTPClient: &http.Client{Transport: prodRT},
	})
	badURLs := []string{
		"http://github.com/AlexMeiko/hesper/releases/download/v0.6.0/Hesper.zip",
		"https://evil.example.com/Hesper.zip",
		"https://github.com.evil.com/Hesper.zip",
		"https://user:pass@github.com/AlexMeiko/hesper/releases/download/v0.6.0/Hesper.zip",
		"https://github.com:8443/AlexMeiko/hesper/releases/download/v0.6.0/Hesper.zip",
		"https://github.com/OtherOwner/evil/releases/download/v0.6.0/Hesper.zip",
		"https://github.com/AlexMeiko/hesper-evil/releases/download/v0.6.0/Hesper.zip",
		"https://github.com/AlexMeiko/hesper/releases/download/",
		"https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0",
		"https://github.com/AlexMeiko/hesper/releases/download/../../OtherOwner/evil/releases/download/v1/Hesper.zip",
		"https://github.com/AlexMeiko/hesper/releases/download/%2e%2e/%2e%2e/OtherOwner/evil/Hesper.zip",
		"https://objects.githubusercontent.com/github-production-release-asset-2e65be/12345/Hesper.zip",
		"https://release-assets.githubusercontent.com/github-production-release-asset-2e65be/12345/Hesper.zip",
		"file:///C:/Windows/System32/calc.exe",
		"javascript:alert(1)",
	}
	for _, badURL := range badURLs {
		_, err := prodDL.DownloadAndVerify(context.Background(), dto.UpdateDownloadRequest{
			AssetURL:       badURL,
			ExpectedSHA256: validHash,
			DestPath:       destPath,
		}, nil)
		var appErr *dto.AppError
		if !errors.As(err, &appErr) || appErr.Code != dto.ErrInvalidArgument {
			t.Fatalf("expected ErrInvalidArgument for URL %q, got %v", badURL, err)
		}
	}
	if visited := prodRT.Visited(); len(visited) != 0 {
		t.Fatalf("rejected direct URLs must send 0 HTTP requests, visited=%v", visited)
	}

	// 3. Redirect policy via recording RoundTripper (zero live network):
	// - github.com repo download -> objects.githubusercontent.com SUCCEEDS.
	// - Redirects to HTTP, evil host, or foreign github.com repo fail with ErrInvalidArgument and 0 requests to forbidden target.
	cdnPayload := []byte("signed-cdn-release-bytes")
	cdnHash := sha256Hex(cdnPayload)
	startBase := "https://github.com/AlexMeiko/hesper/releases/download/v0.6.0/"
	cdnTarget := "https://objects.githubusercontent.com/github-production-release-asset-2e65be/12345/Hesper.zip"

	redirectMap := map[string]string{
		startBase + "ok.zip":                 cdnTarget,
		startBase + "to-http.zip":            "http://objects.githubusercontent.com/insecure.zip",
		startBase + "to-evil-host.zip":       "https://evil.example.com/malware.zip",
		startBase + "to-foreign-github.zip":  "https://github.com/OtherOwner/evil/releases/download/v1.0.0/evil.zip",
	}
	redirRT := &recordingRoundTripper{
		fn: func(req *http.Request) (*http.Response, error) {
			u := req.URL.String()
			if loc, ok := redirectMap[u]; ok {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{loc}},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}
			if u == cdnTarget {
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: int64(len(cdnPayload)),
					Header:        http.Header{},
					Body:          io.NopCloser(bytes.NewReader(cdnPayload)),
				}, nil
			}
			return nil, fmt.Errorf("forbidden target was contacted: %s", u)
		},
	}
	dlRedir := NewDownloader(DownloaderConfig{
		HTTPClient: &http.Client{Transport: redirRT},
	})

	// Allowed redirect to signed GitHub CDN succeeds.
	okRes, err := dlRedir.DownloadAndVerify(context.Background(), dto.UpdateDownloadRequest{
		AssetURL:       startBase + "ok.zip",
		ExpectedSHA256: cdnHash,
		DestPath:       destPath,
	}, nil)
	if err != nil {
		t.Fatalf("allowed github.com -> objects.githubusercontent.com redirect failed: %v", err)
	}
	if okRes.VerifiedSHA256 != cdnHash {
		t.Fatalf("unexpected verified hash: %+v", okRes)
	}

	// Forbidden redirects fail with ErrInvalidArgument and never contact the forbidden target.
	for _, name := range []string{"to-http.zip", "to-evil-host.zip", "to-foreign-github.zip"} {
		_, err := dlRedir.DownloadAndVerify(context.Background(), dto.UpdateDownloadRequest{
			AssetURL:       startBase + name,
			ExpectedSHA256: validHash,
			DestPath:       destPath,
		}, nil)
		var appErr *dto.AppError
		if !errors.As(err, &appErr) || appErr.Code != dto.ErrInvalidArgument {
			t.Fatalf("redirect %s: expected ErrInvalidArgument, got %v", name, err)
		}
	}
	for _, u := range redirRT.Visited() {
		if u == "http://objects.githubusercontent.com/insecure.zip" ||
			u == "https://evil.example.com/malware.zip" ||
			u == "https://github.com/OtherOwner/evil/releases/download/v1.0.0/evil.zip" {
			t.Fatalf("forbidden redirect target %q must never be requested", u)
		}
	}

	// 4. Oversized chunked download stream (no Content-Length) with matching SHA-256 fails on size limit,
	// cleans temp file, and preserves existing dest; exact MaxDownloadBytes boundary succeeds.
	existingBeforeOversize := []byte("preserve-before-oversize")
	if err := os.WriteFile(destPath, existingBeforeOversize, 0o600); err != nil {
		t.Fatalf("seed dest: %v", err)
	}
	oversizedPayload := bytes.Repeat([]byte("X"), 2048)
	oversizedHash := sha256Hex(oversizedPayload)
	exactPayload := bytes.Repeat([]byte("Y"), 1024)
	exactHash := sha256Hex(exactPayload)

	limitSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		switch r.URL.Path {
		case "/chunked-big.zip":
			// Flush chunks without Content-Length to force chunked transfer encoding.
			for offset := 0; offset < len(oversizedPayload); offset += 512 {
				_, _ = w.Write(oversizedPayload[offset : offset+512])
				if flusher != nil {
					flusher.Flush()
				}
			}
		case "/exact-limit.zip":
			for offset := 0; offset < len(exactPayload); offset += 512 {
				_, _ = w.Write(exactPayload[offset : offset+512])
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	}))
	defer limitSrv.Close()

	dlSmallLimit := NewDownloader(DownloaderConfig{
		AllowedDownloadHosts: []string{"127.0.0.1"},
		HTTPClient:           limitSrv.Client(),
		MaxDownloadBytes:     1024,
	})
	_, err = dlSmallLimit.DownloadAndVerify(context.Background(), dto.UpdateDownloadRequest{
		AssetURL:       limitSrv.URL + "/chunked-big.zip",
		ExpectedSHA256: oversizedHash,
		DestPath:       destPath,
	}, nil)
	var sizeErr *dto.AppError
	if !errors.As(err, &sizeErr) || sizeErr.Code != dto.ErrInternal || !strings.Contains(sizeErr.Message, "512 MiB") {
		t.Fatalf("expected ErrInternal size-limit failure for oversized chunked stream, got %v", err)
	}
	gotAfterOversize, err := os.ReadFile(destPath)
	if err != nil || !bytes.Equal(gotAfterOversize, existingBeforeOversize) {
		t.Fatalf("existing dest must be preserved on oversized download: err=%v got=%q", err, gotAfterOversize)
	}
	assertNoTempUpdateFiles(t, dir)

	// Boundary test: payload == MaxDownloadBytes succeeds.
	exactRes, err := dlSmallLimit.DownloadAndVerify(context.Background(), dto.UpdateDownloadRequest{
		AssetURL:       limitSrv.URL + "/exact-limit.zip",
		ExpectedSHA256: exactHash,
		DestPath:       destPath,
	}, nil)
	if err != nil {
		t.Fatalf("exact MaxDownloadBytes payload should succeed, got %v", err)
	}
	if exactRes.BytesWritten != int64(len(exactPayload)) || exactRes.VerifiedSHA256 != exactHash {
		t.Fatalf("unexpected exact-limit result: %+v", exactRes)
	}
	assertNoTempUpdateFiles(t, dir)
}

func TestDownloaderIdleTimeoutAndPostEOFCancel(t *testing.T) {
	t.Run("stalled_stream_hits_idle_timeout_and_cleans_temp", func(t *testing.T) {
		releaseServer := make(chan struct{})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			flusher, _ := w.(http.Flusher)
			w.Header().Set("Content-Length", "65536")
			_, _ = w.Write([]byte("partial-chunk"))
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-releaseServer:
			}
		}))
		defer func() {
			close(releaseServer)
			srv.Close()
		}()

		dir := t.TempDir()
		destPath := filepath.Join(dir, "stalled.zip")
		original := []byte("original-intact")
		if err := os.WriteFile(destPath, original, 0o600); err != nil {
			t.Fatalf("seed dest: %v", err)
		}

		var mu sync.Mutex
		var lastStatus dto.UpdateDownloadStatus
		dl := NewDownloader(DownloaderConfig{
			AllowedDownloadHosts: []string{"127.0.0.1"},
			HTTPClient:           srv.Client(),
			IdleTimeout:          60 * time.Millisecond,
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, err := dl.DownloadAndVerify(ctx, dto.UpdateDownloadRequest{
			AssetURL:       srv.URL + "/stall.zip",
			ExpectedSHA256: strings.Repeat("a", 64),
			DestPath:       destPath,
		}, func(evt dto.UpdateDownloadProgress) {
			mu.Lock()
			lastStatus = evt.Status
			mu.Unlock()
		})

		if ctx.Err() != nil {
			t.Fatalf("outer test deadline expired unexpectedly: %v", ctx.Err())
		}
		var appErr *dto.AppError
		if !errors.As(err, &appErr) || appErr.Code != dto.ErrConnectionFailed || !appErr.RetrySafe || !strings.Contains(appErr.Detail, "body read idle timeout") {
			t.Fatalf("expected retryable ErrConnectionFailed with body read idle timeout detail, got %v", err)
		}
		mu.Lock()
		gotStatus := lastStatus
		mu.Unlock()
		if gotStatus != dto.UpdateDownloadFailed {
			t.Fatalf("expected terminal UpdateDownloadFailed status, got %q", gotStatus)
		}
		gotDest, _ := os.ReadFile(destPath)
		if !bytes.Equal(gotDest, original) {
			t.Fatalf("existing file must remain untouched on idle timeout")
		}
		assertNoTempUpdateFiles(t, dir)
	})

	t.Run("stalled_redirect_body_hits_acquire_timeout", func(t *testing.T) {
		readEntered := make(chan struct{})
		rt := &recordingRoundTripper{
			fn: func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != "https://github.com/AlexMeiko/hesper/releases/download/v0.6.0/redir.zip" {
					return nil, fmt.Errorf("unexpected outbound request to %s", req.URL.String())
				}
				return &http.Response{
					StatusCode:    http.StatusFound,
					ContentLength: 1024,
					Header: http.Header{
						"Location": []string{"https://objects.githubusercontent.com/github-production-release-asset-123/final.zip"},
					},
					Body: &stalledReadCloser{
						ctx:         req.Context(),
						readEntered: readEntered,
					},
				}, nil
			},
		}

		dir := t.TempDir()
		destPath := filepath.Join(dir, "stalled-redir.zip")
		original := []byte("keep-original")
		if err := os.WriteFile(destPath, original, 0o600); err != nil {
			t.Fatalf("seed dest: %v", err)
		}

		var mu sync.Mutex
		var lastStatus dto.UpdateDownloadStatus
		dl := NewDownloader(DownloaderConfig{
			HTTPClient:     &http.Client{Transport: rt},
			AcquireTimeout: 60 * time.Millisecond,
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, err := dl.DownloadAndVerify(ctx, dto.UpdateDownloadRequest{
			AssetURL:       "https://github.com/AlexMeiko/hesper/releases/download/v0.6.0/redir.zip",
			ExpectedSHA256: strings.Repeat("a", 64),
			DestPath:       destPath,
		}, func(evt dto.UpdateDownloadProgress) {
			mu.Lock()
			lastStatus = evt.Status
			mu.Unlock()
		})

		select {
		case <-readEntered:
		default:
			t.Fatalf("expected net/http redirect body drain to enter Read()")
		}
		if ctx.Err() != nil {
			t.Fatalf("outer test deadline expired unexpectedly: %v", ctx.Err())
		}
		var appErr *dto.AppError
		if !errors.As(err, &appErr) || appErr.Code != dto.ErrConnectionFailed || !appErr.RetrySafe || !strings.Contains(appErr.Detail, "response acquisition timeout") {
			t.Fatalf("expected retryable ErrConnectionFailed with response acquisition timeout detail, got %v", err)
		}
		mu.Lock()
		gotStatus := lastStatus
		mu.Unlock()
		if gotStatus != dto.UpdateDownloadFailed {
			t.Fatalf("expected terminal UpdateDownloadFailed status, got %q", gotStatus)
		}
		gotDest, _ := os.ReadFile(destPath)
		if !bytes.Equal(gotDest, original) {
			t.Fatalf("existing file must remain untouched on redirect acquisition timeout")
		}
		assertNoTempUpdateFiles(t, dir)
	})

	t.Run("slow_progress_callback_does_not_trigger_read_idle_timeout", func(t *testing.T) {
		chunk1 := bytes.Repeat([]byte("FAST-NETWORK-CHUNK-1-"), 1024)
		chunk2 := bytes.Repeat([]byte("FAST-NETWORK-CHUNK-2-"), 1024)
		payload := append(append([]byte(nil), chunk1...), chunk2...)
		wantHash := sha256Hex(payload)

		rt := &recordingRoundTripper{
			fn: func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: int64(len(payload)),
					Header:        http.Header{},
					Body: &steppedChunkBody{
						ctx:    req.Context(),
						chunks: [][]byte{chunk1, chunk2},
						delay:  5 * time.Millisecond,
					},
				}, nil
			},
		}

		dir := t.TempDir()
		destPath := filepath.Join(dir, "slow-cb.zip")
		dl := NewDownloader(DownloaderConfig{
			HTTPClient:       &http.Client{Transport: rt},
			ProgressInterval: time.Millisecond,
			IdleTimeout:      50 * time.Millisecond,
		})

		var paused atomic.Bool
		res, err := dl.DownloadAndVerify(context.Background(), dto.UpdateDownloadRequest{
			AssetURL:       "https://github.com/AlexMeiko/hesper/releases/download/v0.6.0/fast.zip",
			ExpectedSHA256: wantHash,
			DestPath:       destPath,
		}, func(evt dto.UpdateDownloadProgress) {
			if evt.Status == dto.UpdateDownloadRunning && evt.BytesDownloaded > 0 && paused.CompareAndSwap(false, true) {
				// Pause longer than IdleTimeout while Read is NOT active.
				time.Sleep(90 * time.Millisecond)
			}
		})
		if err != nil {
			t.Fatalf("slow local callback must NOT trigger network read idle timeout, got %v", err)
		}
		if res.VerifiedSHA256 != wantHash || !paused.Load() {
			t.Fatalf("unexpected result=%+v paused=%v", res, paused.Load())
		}
		assertNoTempUpdateFiles(t, dir)
	})

	t.Run("steady_stream_longer_than_idle_timeout_succeeds", func(t *testing.T) {
		chunks := [][]byte{
			[]byte("chunk-1-"),
			[]byte("chunk-2-"),
			[]byte("chunk-3-"),
			[]byte("chunk-4-"),
			[]byte("chunk-5"),
		}
		var full []byte
		for _, c := range chunks {
			full = append(full, c...)
		}
		wantHash := sha256Hex(full)

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			flusher, _ := w.(http.Flusher)
			for _, c := range chunks {
				_, _ = w.Write(c)
				if flusher != nil {
					flusher.Flush()
				}
				time.Sleep(30 * time.Millisecond) // 5 * 30ms = 150ms > 90ms idle timeout
			}
		}))
		defer srv.Close()

		dir := t.TempDir()
		destPath := filepath.Join(dir, "steady.zip")
		dl := NewDownloader(DownloaderConfig{
			AllowedDownloadHosts: []string{"127.0.0.1"},
			HTTPClient:           srv.Client(),
			IdleTimeout:          90 * time.Millisecond,
		})
		res, err := dl.DownloadAndVerify(context.Background(), dto.UpdateDownloadRequest{
			AssetURL:       srv.URL + "/steady.zip",
			ExpectedSHA256: wantHash,
			DestPath:       destPath,
		}, nil)
		if err != nil {
			t.Fatalf("steady download longer than idle timeout should succeed, got %v", err)
		}
		if res.VerifiedSHA256 != wantHash || res.BytesWritten != int64(len(full)) {
			t.Fatalf("unexpected steady download result: %+v", res)
		}
		assertNoTempUpdateFiles(t, dir)
	})

	t.Run("cancel_after_eof_before_atomic_replace_preserves_existing", func(t *testing.T) {
		payload := []byte("complete-verified-payload")
		wantHash := sha256Hex(payload)

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(payload)
		}))
		defer srv.Close()

		dir := t.TempDir()
		destPath := filepath.Join(dir, "post-eof.zip")
		original := []byte("must-remain-unchanged")
		if err := os.WriteFile(destPath, original, 0o600); err != nil {
			t.Fatalf("seed dest: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var mu sync.Mutex
		var statuses []dto.UpdateDownloadStatus
		dl := NewDownloader(DownloaderConfig{
			AllowedDownloadHosts: []string{"127.0.0.1"},
			HTTPClient:           srv.Client(),
		})
		_, err := dl.DownloadAndVerify(ctx, dto.UpdateDownloadRequest{
			AssetURL:       srv.URL + "/ok.zip",
			ExpectedSHA256: wantHash,
			DestPath:       destPath,
		}, func(evt dto.UpdateDownloadProgress) {
			mu.Lock()
			statuses = append(statuses, evt.Status)
			mu.Unlock()
			if evt.Status == dto.UpdateDownloadVerifying {
				cancel()
			}
		})

		var appErr *dto.AppError
		if !errors.As(err, &appErr) || appErr.Code != dto.ErrStatementCanceled {
			t.Fatalf("expected ErrStatementCanceled on pre-replace cancel, got %v", err)
		}
		mu.Lock()
		last := statuses[len(statuses)-1]
		mu.Unlock()
		if last != dto.UpdateDownloadCanceled {
			t.Fatalf("expected terminal UpdateDownloadCanceled event, got %q", last)
		}
		gotDest, err := os.ReadFile(destPath)
		if err != nil || !bytes.Equal(gotDest, original) {
			t.Fatalf("existing dest must remain untouched on post-EOF cancel: err=%v got=%q", err, gotDest)
		}
		assertNoTempUpdateFiles(t, dir)
	})
}

func TestValidateReleaseURLAndSanitizeFilename(t *testing.T) {
	allowed := []string{
		"https://github.com/AlexMeiko/hesper",
		"https://github.com/AlexMeiko/hesper/releases",
		"https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0",
	}
	for _, u := range allowed {
		if _, err := ValidateReleaseURL(u, "AlexMeiko", "hesper"); err != nil {
			t.Fatalf("ValidateReleaseURL(%q) unexpected error: %v", u, err)
		}
	}

	rejected := []string{
		"",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"file:///C:/Windows/win.ini",
		"http://github.com/AlexMeiko/hesper/releases",
		"https://evil.com/AlexMeiko/hesper/releases",
		"https://github.com/AlexMeiko/hesper-evil/releases",
		"https://github.com/OtherOwner/hesper/releases",
		"https://github.com/AlexMeiko/hesper/../../OtherOwner/evil",
		"https://github.com/AlexMeiko/hesper/%2e%2e/evil",
		"https://user:pass@github.com/AlexMeiko/hesper/releases",
		"https://github.com:8443/AlexMeiko/hesper/releases",
		`https://github.com\AlexMeiko/hesper`,
	}
	for _, u := range rejected {
		if got, err := ValidateReleaseURL(u, "AlexMeiko", "hesper"); err == nil {
			t.Fatalf("ValidateReleaseURL(%q) expected rejection, got %q", u, got)
		}
	}

	filenameCases := map[string]string{
		"Hesper-0.6.0-windows-x86_64.zip":          "Hesper-0.6.0-windows-x86_64.zip",
		"../../evil/Hesper-0.6.0-x86_64.AppImage":  "Hesper-0.6.0-x86_64.AppImage",
		`C:\Users\alice\Downloads\Hesper-0.6.0.zip`: "Hesper-0.6.0.zip",
		"..":                                       "",
		".":                                        "",
		"   ":                                      "",
	}
	for in, want := range filenameCases {
		if got := SanitizeDownloadFilename(in); got != want {
			t.Fatalf("SanitizeDownloadFilename(%q) = %q, want %q", in, got, want)
		}
	}

	// ValidateInitialDownloadURL rejects CDN hosts directly while allowing github.com repo downloads;
	// ValidateDownloadURL permits both github.com repo downloads and signed GitHub asset CDN redirect targets.
	if _, err := ValidateInitialDownloadURL(
		"https://github.com/AlexMeiko/hesper/releases/download/v0.6.0/Hesper-0.6.0-windows-x86_64.zip",
		DefaultDownloadHosts,
		"AlexMeiko",
		"hesper",
	); err != nil {
		t.Fatalf("ValidateInitialDownloadURL valid repo download failed: %v", err)
	}
	for _, cdnURL := range []string{
		"https://objects.githubusercontent.com/github-production-release-asset-2e65be/12345/Hesper.zip",
		"https://release-assets.githubusercontent.com/github-production-release-asset-2e65be/12345/Hesper.zip",
	} {
		if got, err := ValidateInitialDownloadURL(cdnURL, DefaultDownloadHosts, "AlexMeiko", "hesper"); err == nil {
			t.Fatalf("ValidateInitialDownloadURL(%q) must reject direct CDN starting URL, got %q", cdnURL, got)
		}
	}

	validDownloadURLs := []string{
		"https://github.com/AlexMeiko/hesper/releases/download/v0.6.0/Hesper-0.6.0-windows-x86_64.zip",
		"https://objects.githubusercontent.com/github-production-release-asset-2e65be/12345/Hesper.zip",
		"https://release-assets.githubusercontent.com/github-production-release-asset-2e65be/12345/Hesper.zip",
	}
	for _, u := range validDownloadURLs {
		if _, err := ValidateDownloadURL(u, DefaultDownloadHosts, "AlexMeiko", "hesper"); err != nil {
			t.Fatalf("ValidateDownloadURL(%q) unexpected error: %v", u, err)
		}
	}
	invalidDownloadURLs := []string{
		"https://github.com/OtherOwner/evil/releases/download/v0.6.0/Hesper.zip",
		"https://github.com/AlexMeiko/hesper-evil/releases/download/v0.6.0/Hesper.zip",
		"https://github.com/AlexMeiko/hesper/releases/download/",
		"https://github.com/AlexMeiko/hesper/releases/tag/v0.6.0",
		"https://github.com/AlexMeiko/hesper/releases/download/../../OtherOwner/evil/releases/download/v1/Hesper.zip",
		"https://github.com/AlexMeiko/hesper/releases/download/%2e%2e/evil.zip",
	}
	for _, u := range invalidDownloadURLs {
		if got, err := ValidateDownloadURL(u, DefaultDownloadHosts, "AlexMeiko", "hesper"); err == nil {
			t.Fatalf("ValidateDownloadURL(%q) expected rejection, got %q", u, got)
		}
	}
}
