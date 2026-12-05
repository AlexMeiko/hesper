package updater

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

func TestCheckerUpdateAvailableAndPlatformMatching(t *testing.T) {
	winHash := strings.Repeat("a", 64)
	linuxHash := strings.Repeat("b", 64)
	macArmHash := strings.Repeat("c", 64)
	macAmdHash := strings.Repeat("d", 64)

	var gotAccept, gotUA string
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/AlexMeiko/hesper/releases/latest":
			gotAccept = r.Header.Get("Accept")
			gotUA = r.Header.Get("User-Agent")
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

	if gotAccept != "application/vnd.github+json" {
		t.Fatalf("Accept header = %q, want application/vnd.github+json", gotAccept)
	}
	if gotUA != "Hesper/0.5.0-dev" {
		t.Fatalf("User-Agent header = %q, want Hesper/0.5.0-dev", gotUA)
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
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			chunk := bytes.Repeat([]byte("a"), 64*1024)
			for i := 0; i < 40; i++ { // 2.5 MiB > 2 MiB
				_, _ = w.Write(chunk)
			}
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
			t.Fatalf("expected ErrInternal for oversized API body, got %v", err)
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

	// 2. Default production allowlist rejects HTTP, evil hosts, credential URLs, and foreign github.com repo paths.
	prodDL := NewDownloader(DownloaderConfig{})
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
		"file:///C:/Windows/System32/calc.exe",
		"javascript:alert(1)",
	}
	for _, badURL := range badURLs {
		if _, err := prodDL.DownloadAndVerify(context.Background(), dto.UpdateDownloadRequest{
			AssetURL:       badURL,
			ExpectedSHA256: validHash,
			DestPath:       destPath,
		}, nil); err == nil {
			t.Fatalf("expected production downloader to reject URL %q", badURL)
		}
	}

	// 3. Redirect escape to HTTP, disallowed host, or foreign github.com repo path rejected by CheckRedirect.
	plainHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("insecure"))
	}))
	defer plainHTTP.Close()

	evilHTTPS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("evil-host"))
	}))
	defer evilHTTPS.Close()

	redirectSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-http":
			http.Redirect(w, r, plainHTTP.URL+"/a.zip", http.StatusFound)
		case "/to-disallowed-host":
			evilURL := strings.Replace(evilHTTPS.URL, "127.0.0.1", "localhost", 1)
			http.Redirect(w, r, evilURL+"/a.zip", http.StatusFound)
		case "/to-foreign-github-repo":
			http.Redirect(w, r, "https://github.com/OtherOwner/evil/releases/download/v1.0.0/evil.zip", http.StatusFound)
		}
	}))
	defer redirectSrv.Close()

	dlRedirect := NewDownloader(DownloaderConfig{
		AllowedDownloadHosts: []string{"127.0.0.1", "github.com"},
		HTTPClient:           redirectSrv.Client(),
	})
	for _, path := range []string{"/to-http", "/to-disallowed-host", "/to-foreign-github-repo"} {
		if _, err := dlRedirect.DownloadAndVerify(context.Background(), dto.UpdateDownloadRequest{
			AssetURL:       redirectSrv.URL + path,
			ExpectedSHA256: validHash,
			DestPath:       destPath,
		}, nil); err == nil {
			t.Fatalf("expected redirect %s to be rejected", path)
		}
	}

	// 4. Oversized download stream rejected and temp file deleted.
	oversizeSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("X"), 4096))
	}))
	defer oversizeSrv.Close()

	dlSmallLimit := NewDownloader(DownloaderConfig{
		AllowedDownloadHosts: []string{"127.0.0.1"},
		HTTPClient:           oversizeSrv.Client(),
		MaxDownloadBytes:     1024,
	})
	if _, err := dlSmallLimit.DownloadAndVerify(context.Background(), dto.UpdateDownloadRequest{
		AssetURL:       oversizeSrv.URL + "/big.zip",
		ExpectedSHA256: validHash,
		DestPath:       destPath,
	}, nil); err == nil {
		t.Fatalf("expected oversized stream to fail")
	}
	assertNoTempUpdateFiles(t, dir)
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

	// ValidateDownloadURL pins github.com strictly under /<owner>/<repo>/releases/download/
	// while still permitting signed GitHub asset CDN hosts.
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
