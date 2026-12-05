package updater

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"hesper/internal/dto"
	"hesper/internal/version"
)

const (
	DefaultAPIBaseURL    = "https://api.github.com"
	DefaultCheckTimeout  = 15 * time.Second
	MaxAPIResponseBytes  = 2 * 1024 * 1024   // 2 MiB
	MaxChecksumFileBytes = 256 * 1024        // 256 KiB
	MaxReleaseNotesBytes = 16 * 1024         // 16 KiB
	MaxDownloadBytes     = 512 * 1024 * 1024 // 512 MiB
)

var (
	DefaultAPIHosts = []string{
		"api.github.com",
	}
	DefaultInitialDownloadHosts = []string{
		"github.com",
	}
	DefaultDownloadHosts = []string{
		"github.com",
		"objects.githubusercontent.com",
		"release-assets.githubusercontent.com",
	}
	redirectOnlyDownloadHosts = map[string]struct{}{
		"objects.githubusercontent.com":        {},
		"release-assets.githubusercontent.com": {},
	}
)

// CheckerConfig configures GitHub Releases update discovery.
type CheckerConfig struct {
	RepoOwner            string
	RepoName             string
	CurrentVersion       string
	GOOS                 string
	GOARCH               string
	APIBaseURL           string
	AllowedAPIHosts      []string
	AllowedDownloadHosts []string
	HTTPClient           *http.Client
	Timeout              time.Duration
	Now                  func() time.Time
}

// Checker queries GitHub Releases and extracts verified SHA-256 checksums for the running platform.
type Checker struct {
	repoOwner            string
	repoName             string
	currentVersion       string
	goos                 string
	goarch               string
	apiBaseURL           string
	allowedAPIHosts      []string
	allowedDownloadHosts []string
	initialDownloadHosts []string
	apiClient            *http.Client
	checksumClient       *http.Client
	timeout              time.Duration
	now                  func() time.Time
}

type githubRelease struct {
	TagName     string        `json:"tag_name"`
	Name        string        `json:"name"`
	Body        string        `json:"body"`
	HTMLURL     string        `json:"html_url"`
	PublishedAt string        `json:"published_at"`
	Draft       bool          `json:"draft"`
	Prerelease  bool          `json:"prerelease"`
	Assets      []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
}

// NewChecker constructs a security-hardened GitHub Releases update checker.
func NewChecker(cfg CheckerConfig) *Checker {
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
	goos := strings.TrimSpace(cfg.GOOS)
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := strings.TrimSpace(cfg.GOARCH)
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	apiBase := strings.TrimSpace(cfg.APIBaseURL)
	if apiBase == "" {
		apiBase = DefaultAPIBaseURL
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultCheckTimeout
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	apiHosts := normalizeAllowedHosts(cfg.AllowedAPIHosts, DefaultAPIHosts)
	dlHosts := normalizeAllowedHosts(cfg.AllowedDownloadHosts, DefaultDownloadHosts)
	initialDLHosts := filterInitialDownloadHosts(dlHosts)

	return &Checker{
		repoOwner:            owner,
		repoName:             repo,
		currentVersion:       curVer,
		goos:                 goos,
		goarch:               goarch,
		apiBaseURL:           strings.TrimRight(apiBase, "/"),
		allowedAPIHosts:      apiHosts,
		allowedDownloadHosts: dlHosts,
		initialDownloadHosts: initialDLHosts,
		apiClient:            newPinnedHTTPClient(cfg.HTTPClient, timeout, apiHosts, 5, true, nil),
		checksumClient: newPinnedHTTPClient(cfg.HTTPClient, timeout, dlHosts, 10, false, func(raw string) error {
			_, err := ValidateDownloadURL(raw, dlHosts, owner, repo)
			return err
		}),
		timeout: timeout,
		now:     nowFn,
	}
}

// Check queries GitHub Releases for the latest version, matches the platform asset,
// and fetches its expected SHA-256 digest from the release's checksum file.
func (c *Checker) Check(ctx context.Context) (*dto.UpdateCheckResult, error) {
	currentVer, err := ParseSemVer(c.currentVersion)
	if err != nil {
		return nil, dto.NewAppError(dto.ErrInternal, "当前应用版本号格式无效", err.Error())
	}

	apiURL := fmt.Sprintf(
		"%s/repos/%s/%s/releases/latest",
		c.apiBaseURL,
		url.PathEscape(c.repoOwner),
		url.PathEscape(c.repoName),
	)
	if _, err := ValidateHTTPSURL(apiURL, c.allowedAPIHosts); err != nil {
		return nil, err
	}

	checkCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(checkCtx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "构造更新检查请求失败", err.Error())
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", buildUserAgent(c.currentVersion))
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := c.apiClient.Do(req)
	if err != nil {
		return nil, mapNetworkError(ctx, checkCtx, err, "无法连接到 GitHub 更新服务，请检查网络连接")
	}
	defer resp.Body.Close()

	checkedAt := c.now().UTC().Format(time.RFC3339)

	switch resp.StatusCode {
	case http.StatusNotFound:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return &dto.UpdateCheckResult{
			CurrentVersion:        currentVer.Canonical(),
			HasUpdate:             false,
			NoReleaseYet:          true,
			ReleaseURL:            c.defaultReleasesURL(),
			SupportedAutoDownload: false,
			CheckedAt:             checkedAt,
		}, nil

	case http.StatusForbidden, http.StatusTooManyRequests:
		snippet, _ := readBounded(resp.Body, 4096)
		appErr := buildRateLimitError(resp, string(snippet))
		return nil, appErr

	case http.StatusOK:
		// Handled below.

	default:
		snippet, _ := readBounded(resp.Body, 1024)
		appErr := dto.NewAppError(
			dto.ErrConnectionFailed,
			fmt.Sprintf("GitHub 更新服务返回异常状态 (%d)", resp.StatusCode),
			strings.TrimSpace(string(snippet)),
		)
		appErr.RetrySafe = true
		return nil, appErr
	}

	body, err := readBounded(resp.Body, MaxAPIResponseBytes)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			appErr := dto.NewAppError(dto.ErrInternal, "GitHub 发布元数据体积超过安全上限 (2 MiB)", "")
			appErr.RetrySafe = true
			return nil, appErr
		}
		return nil, mapNetworkError(ctx, checkCtx, err, "读取 GitHub 更新响应失败")
	}

	var rel githubRelease
	if err := json.Unmarshal(body, &rel); err != nil {
		appErr := dto.NewAppError(dto.ErrInternal, "解析 GitHub 发布元数据失败", err.Error())
		appErr.RetrySafe = true
		return nil, appErr
	}

	if rel.Draft {
		return &dto.UpdateCheckResult{
			CurrentVersion:        currentVer.Canonical(),
			HasUpdate:             false,
			NoReleaseYet:          true,
			ReleaseURL:            c.defaultReleasesURL(),
			SupportedAutoDownload: false,
			CheckedAt:             checkedAt,
		}, nil
	}

	latestVer, err := ParseSemVer(rel.TagName)
	if err != nil {
		return nil, dto.NewAppError(dto.ErrInternal, "GitHub 最新发布标签不是有效的 SemVer 版本号", rel.TagName)
	}

	hasUpdate := latestVer.Compare(currentVer) > 0
	notes, truncated := truncateUTF8(rel.Body, MaxReleaseNotesBytes)

	releaseURL := c.defaultReleasesURL()
	if validURL, vErr := ValidateReleaseURL(rel.HTMLURL, c.repoOwner, c.repoName); vErr == nil {
		releaseURL = validURL
	}

	result := &dto.UpdateCheckResult{
		CurrentVersion:        currentVer.Canonical(),
		LatestVersion:         latestVer.Canonical(),
		TagName:               strings.TrimSpace(rel.TagName),
		HasUpdate:             hasUpdate,
		ReleaseName:           strings.TrimSpace(rel.Name),
		ReleaseNotes:          notes,
		ReleaseNotesTruncated: truncated,
		ReleaseURL:            releaseURL,
		PublishedAt:           strings.TrimSpace(rel.PublishedAt),
		CheckedAt:             checkedAt,
	}

	releaseVer := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(rel.TagName)), "v")
	if asset, ok := matchPlatformAsset(rel.Assets, c.goos, c.goarch, releaseVer); ok {
		if validAssetURL, vErr := ValidateDownloadURL(asset.BrowserDownloadURL, c.initialDownloadHosts, c.repoOwner, c.repoName); vErr == nil {
			result.AssetName = asset.Name
			result.AssetURL = validAssetURL.String()
			result.AssetSize = asset.Size

			if hasUpdate && asset.Size <= MaxDownloadBytes {
				if expectedHash, found := c.resolveAssetSHA256(checkCtx, rel.Assets, asset.Name); found {
					result.ExpectedSHA256 = expectedHash
				}
			}
		}
	}

	// Never permit unverified or oversized auto-download without a valid expected SHA-256 digest.
	result.SupportedAutoDownload = hasUpdate && result.AssetURL != "" && result.ExpectedSHA256 != "" && result.AssetSize <= MaxDownloadBytes
	return result, nil
}

func (c *Checker) resolveAssetSHA256(ctx context.Context, assets []githubAsset, targetAssetName string) (string, bool) {
	candidates := matchChecksumAssets(assets, c.goos)
	for _, checksumAsset := range candidates {
		validURL, err := ValidateDownloadURL(checksumAsset.BrowserDownloadURL, c.initialDownloadHosts, c.repoOwner, c.repoName)
		if err != nil {
			continue
		}
		if checksumAsset.Size > MaxChecksumFileBytes {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, validURL.String(), nil)
		if err != nil {
			continue
		}
		req.Header.Set("User-Agent", buildUserAgent(c.currentVersion))

		resp, err := c.checksumClient.Do(req)
		if err != nil {
			continue
		}
		data, readErr := func() ([]byte, error) {
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("status %d", resp.StatusCode)
			}
			return readBounded(resp.Body, MaxChecksumFileBytes)
		}()
		if readErr != nil {
			continue
		}
		if hash, ok := ParseSHA256Sums(string(data), targetAssetName); ok {
			return hash, true
		}
	}
	return "", false
}

func (c *Checker) defaultReleasesURL() string {
	return fmt.Sprintf("https://github.com/%s/%s/releases", c.repoOwner, c.repoName)
}

// ParseSHA256Sums extracts the expected 64-char lowercase hex SHA-256 digest for targetAssetName
// from standard sha256sum / PowerShell checksum text (supports both "  filename" and " *filename").
// Returns ("", false) if not found or if conflicting digests exist for the same filename.
func ParseSHA256Sums(content string, targetAssetName string) (string, bool) {
	target := strings.TrimSpace(targetAssetName)
	if target == "" {
		return "", false
	}

	content = strings.TrimPrefix(content, "\uFEFF")

	var matched string
	lines := strings.Split(content, "\n")
	for _, rawLine := range lines {
		line := strings.TrimPrefix(strings.TrimSuffix(rawLine, "\r"), "\uFEFF")
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		sepIdx := strings.IndexAny(line, " \t")
		if sepIdx <= 0 {
			continue
		}
		rawHash := line[:sepIdx]
		normHash, ok := IsValidSHA256Hex(rawHash)
		if !ok {
			continue
		}
		rest := strings.TrimLeft(line[sepIdx:], " \t")
		if rest == "" {
			continue
		}
		// Standard sha256sum binary mode prefixes filename with '*'.
		rest = strings.TrimPrefix(rest, "*")
		rest = strings.TrimPrefix(rest, "./")
		rest = strings.TrimPrefix(rest, `.\`)
		if rest != target {
			continue
		}
		if matched != "" && matched != normHash {
			// Conflicting digests for the same asset: fail closed.
			return "", false
		}
		matched = normHash
	}
	if matched == "" {
		return "", false
	}
	return matched, true
}

func matchPlatformAsset(assets []githubAsset, goos, goarch, releaseVersion string) (githubAsset, bool) {
	goos = strings.ToLower(strings.TrimSpace(goos))
	goarch = strings.ToLower(strings.TrimSpace(goarch))
	relVer := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(releaseVersion)), "v")

	bestScore := 0
	var best githubAsset

	for _, a := range assets {
		name := strings.TrimSpace(a.Name)
		if name == "" || strings.TrimSpace(a.BrowserDownloadURL) == "" || a.Size < 0 {
			continue
		}
		lower := strings.ToLower(name)
		if !strings.HasPrefix(lower, "hesper-") {
			continue
		}
		if strings.HasSuffix(lower, ".sha256") || strings.HasSuffix(lower, ".sig") || strings.HasSuffix(lower, ".asc") || strings.HasSuffix(lower, ".txt") {
			continue
		}

		score := scoreAssetForPlatform(lower, goos, goarch, relVer)
		if score > bestScore {
			bestScore = score
			best = a
		}
	}

	if bestScore == 0 {
		return githubAsset{}, false
	}
	return best, true
}

func scoreAssetForPlatform(lowerName, goos, goarch, releaseVersion string) int {
	assetOS, assetArch, ext, ok := parseAssetPlatformTokens(lowerName, releaseVersion)
	if !ok {
		return 0
	}

	switch goos {
	case "windows":
		if ext != ".zip" || assetOS != "windows" {
			return 0
		}
		switch goarch {
		case "amd64":
			if assetArch == "x86_64" {
				return 100
			}
			if assetArch == "amd64" {
				return 90
			}
		case "arm64":
			if assetArch == "arm64" || assetArch == "aarch64" {
				return 100
			}
		}

	case "linux":
		if ext != ".appimage" || (assetOS != "" && assetOS != "linux") {
			return 0
		}
		switch goarch {
		case "amd64":
			if assetArch == "x86_64" {
				return 100
			}
			if assetArch == "amd64" {
				return 90
			}
		case "arm64":
			if assetArch == "aarch64" || assetArch == "arm64" {
				return 100
			}
		}

	case "darwin":
		if assetOS != "darwin" && assetOS != "macos" {
			return 0
		}
		extBonus := 0
		switch ext {
		case ".dmg":
			extBonus = 20
		case ".zip":
			extBonus = 10
		default:
			return 0
		}
		switch goarch {
		case "arm64":
			if assetArch == "arm64" || assetArch == "aarch64" {
				return 100 + extBonus
			}
			if assetArch == "universal" {
				return 60 + extBonus
			}
		case "amd64":
			if assetArch == "amd64" || assetArch == "x86_64" {
				return 100 + extBonus
			}
			if assetArch == "universal" {
				return 60 + extBonus
			}
		}
	}
	return 0
}

// parseAssetPlatformTokens extracts OS, arch, and package extension strictly from the trailing
// platform suffix after the version segment (e.g. hesper-<ver>-<os>-<arch>.zip or hesper-<ver>-<arch>.appimage).
// When releaseVersion is known and matches the leading "<releaseVersion>-" prefix, only the suffix
// strictly after "<releaseVersion>-" is parsed so build metadata such as "+ci-windows" or "+arm64"
// can never be mistaken for OS/arch tokens.
func parseAssetPlatformTokens(lowerName, releaseVersion string) (assetOS, assetArch, ext string, ok bool) {
	if !strings.HasPrefix(lowerName, "hesper-") {
		return "", "", "", false
	}
	var stem string
	switch {
	case strings.HasSuffix(lowerName, ".zip"):
		ext = ".zip"
		stem = strings.TrimSuffix(lowerName[len("hesper-"):], ".zip")
	case strings.HasSuffix(lowerName, ".appimage"):
		ext = ".appimage"
		stem = strings.TrimSuffix(lowerName[len("hesper-"):], ".appimage")
	case strings.HasSuffix(lowerName, ".dmg"):
		ext = ".dmg"
		stem = strings.TrimSuffix(lowerName[len("hesper-"):], ".dmg")
	default:
		return "", "", "", false
	}

	relVer := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(releaseVersion)), "v")
	if relVer != "" {
		var suffix string
		switch {
		case strings.HasPrefix(stem, relVer+"-"):
			suffix = stem[len(relVer)+1:]
		case strings.HasPrefix(stem, "v"+relVer+"-"):
			suffix = stem[len(relVer)+2:]
		}
		if suffix != "" {
			if isKnownAssetArch(suffix) {
				return "", suffix, ext, true
			}
			toks := strings.Split(suffix, "-")
			if len(toks) == 2 && isKnownAssetOS(toks[0]) && isKnownAssetArch(toks[1]) {
				return toks[0], toks[1], ext, true
			}
			return "", "", "", false
		}
	}

	parts := strings.Split(stem, "-")
	if len(parts) < 2 {
		return "", "", "", false
	}

	last := parts[len(parts)-1]
	if !isKnownAssetArch(last) {
		return "", "", "", false
	}
	assetArch = last

	// Check optional OS token immediately preceding the arch token.
	if len(parts) >= 3 && isKnownAssetOS(parts[len(parts)-2]) {
		assetOS = parts[len(parts)-2]
		if strings.Join(parts[:len(parts)-2], "-") == "" {
			return "", "", "", false
		}
		return assetOS, assetArch, ext, true
	}

	if strings.Join(parts[:len(parts)-1], "-") == "" {
		return "", "", "", false
	}
	return "", assetArch, ext, true
}

func isKnownAssetOS(tok string) bool {
	switch tok {
	case "windows", "linux", "darwin", "macos":
		return true
	default:
		return false
	}
}

func isKnownAssetArch(tok string) bool {
	switch tok {
	case "x86_64", "amd64", "arm64", "aarch64", "universal":
		return true
	default:
		return false
	}
}

func matchChecksumAssets(assets []githubAsset, goos string) []githubAsset {
	goos = strings.ToLower(strings.TrimSpace(goos))

	var primary []githubAsset
	var secondary []githubAsset

	for _, a := range assets {
		lower := strings.ToLower(strings.TrimSpace(a.Name))
		if lower == "" || strings.TrimSpace(a.BrowserDownloadURL) == "" {
			continue
		}
		switch {
		case goos == "windows" && lower == "sha256sums-windows.txt":
			primary = append(primary, a)
		case lower == "sha256sums" || lower == "sha256sums.txt":
			secondary = append(secondary, a)
		case lower == fmt.Sprintf("sha256sums-%s.txt", goos):
			primary = append(primary, a)
		}
	}

	if goos == "windows" {
		return append(primary, secondary...)
	}
	return append(secondary, primary...)
}

// ValidateHTTPSURL enforces strict HTTPS scheme, no embedded userinfo, exact host allowlist,
// and standard port 443 on non-loopback hosts.
func ValidateHTTPSURL(rawURL string, allowedHosts []string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "更新链接不能为空", "")
	}
	if hasControlOrBackslash(trimmed) {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "更新链接包含非法字符", "")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "更新链接格式无效", err.Error())
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "仅允许使用 HTTPS 更新链接", u.Scheme)
	}
	if u.User != nil {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "更新链接不得包含认证信息", "")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.HasSuffix(host, ".") {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "更新链接缺少有效主机名", "")
	}
	if !hostAllowed(host, allowedHosts) {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "更新链接主机不在受信任白名单内", host)
	}
	if port := u.Port(); port != "" && port != "443" && !isLoopbackHost(host) {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "更新链接使用了非标准 HTTPS 端口", port)
	}
	u.Scheme = "https"
	return u, nil
}

// ValidateInitialDownloadURL validates a starting asset or checksum URL before any redirects.
// Signed CDN hosts (objects.githubusercontent.com, release-assets.githubusercontent.com) are
// permitted only as CheckRedirect targets, so starting URLs on default hosts must originate
// from https://github.com/<owner>/<repo>/releases/download/...
func ValidateInitialDownloadURL(rawURL string, allowedHosts []string, repoOwner, repoName string) (*url.URL, error) {
	initialHosts := filterInitialDownloadHosts(allowedHosts)
	return ValidateDownloadURL(rawURL, initialHosts, repoOwner, repoName)
}

func filterInitialDownloadHosts(allowedHosts []string) []string {
	if allowedHosts == nil {
		return append([]string(nil), DefaultInitialDownloadHosts...)
	}
	out := make([]string, 0, len(allowedHosts))
	for _, h := range allowedHosts {
		norm := strings.ToLower(strings.TrimSpace(h))
		if norm == "" {
			continue
		}
		if _, redirectOnly := redirectOnlyDownloadHosts[norm]; redirectOnly {
			continue
		}
		out = append(out, norm)
	}
	return out
}

// ValidateDownloadURL enforces ValidateHTTPSURL and additionally pins github.com
// download URLs strictly under /<owner>/<repo>/releases/download/ (rejecting path traversal).
func ValidateDownloadURL(rawURL string, allowedHosts []string, repoOwner, repoName string) (*url.URL, error) {
	u, err := ValidateHTTPSURL(rawURL, allowedHosts)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(u.Hostname(), "github.com") {
		owner := strings.TrimSpace(repoOwner)
		if owner == "" {
			owner = version.RepoOwner
		}
		repo := strings.TrimSpace(repoName)
		if repo == "" {
			repo = version.RepoName
		}
		if err := validateCleanGitHubPath(u, "更新下载链接"); err != nil {
			return nil, err
		}
		downloadPrefix := "/" + owner + "/" + repo + "/releases/download/"
		if len(u.Path) <= len(downloadPrefix) || !strings.EqualFold(u.Path[:len(downloadPrefix)], downloadPrefix) {
			return nil, dto.NewAppError(dto.ErrInvalidArgument, "仅允许从 Hesper 官方仓库的发布附件路径下载更新", u.Path)
		}
	}
	return u, nil
}

// ValidateReleaseURL strictly validates that rawURL points to https://github.com/<owner>/<repo>
// or a subpath underneath it, rejecting javascript:, file://, non-HTTPS, external hosts,
// embedded credentials, backslashes, and path traversal segments.
func ValidateReleaseURL(rawURL, repoOwner, repoName string) (string, error) {
	owner := strings.TrimSpace(repoOwner)
	if owner == "" {
		owner = version.RepoOwner
	}
	repo := strings.TrimSpace(repoName)
	if repo == "" {
		repo = version.RepoName
	}

	u, err := ValidateHTTPSURL(rawURL, []string{"github.com"})
	if err != nil {
		return "", dto.NewAppError(dto.ErrInvalidArgument, "仅允许打开 Hesper 官方 GitHub 发布页面链接", err.Error())
	}

	if err := validateCleanGitHubPath(u, "发布页面链接"); err != nil {
		return "", err
	}

	repoPrefix := "/" + owner + "/" + repo
	cleanPath := u.Path
	isRepoRoot := strings.EqualFold(cleanPath, repoPrefix)
	isRepoSubpath := len(cleanPath) > len(repoPrefix) &&
		strings.EqualFold(cleanPath[:len(repoPrefix)], repoPrefix) &&
		cleanPath[len(repoPrefix)] == '/'
	if !isRepoRoot && !isRepoSubpath {
		return "", dto.NewAppError(dto.ErrInvalidArgument, "仅允许打开 Hesper 官方仓库页面", u.Path)
	}

	return u.String(), nil
}

func validateCleanGitHubPath(u *url.URL, label string) error {
	escapedPath := u.EscapedPath()
	lowerEscaped := strings.ToLower(escapedPath)
	if strings.Contains(lowerEscaped, "%2e") || strings.Contains(lowerEscaped, "%2f") || strings.Contains(lowerEscaped, "%5c") {
		return dto.NewAppError(dto.ErrInvalidArgument, label+"包含非法路径编码", "")
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return dto.NewAppError(dto.ErrInvalidArgument, label+"包含非法路径跳转", "")
		}
	}
	return nil
}

// SanitizeDownloadFilename extracts a safe base filename across both Unix and Windows path styles.
func SanitizeDownloadFilename(name string) string {
	s := strings.TrimSpace(name)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, `\`, "/")
	if idx := strings.LastIndexByte(s, '/'); idx >= 0 {
		s = s[idx+1:]
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f || c == '/' || c == '\\' {
			continue
		}
		b.WriteByte(c)
	}
	out := strings.TrimSpace(b.String())
	if out == "" || out == "." || out == ".." {
		return ""
	}
	return out
}

// IsValidSHA256Hex verifies that s is a 64-character hexadecimal SHA-256 digest and normalizes it to lowercase.
func IsValidSHA256Hex(s string) (string, bool) {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) != 64 {
		return "", false
	}
	var out [64]byte
	for i := 0; i < 64; i++ {
		c := trimmed[i]
		switch {
		case c >= '0' && c <= '9':
			out[i] = c
		case c >= 'a' && c <= 'f':
			out[i] = c
		case c >= 'A' && c <= 'F':
			out[i] = c + ('a' - 'A')
		default:
			return "", false
		}
	}
	return string(out[:]), true
}

func newPinnedHTTPClient(base *http.Client, timeout time.Duration, allowedHosts []string, maxRedirects int, strictSameOrigin bool, urlValidator func(string) error) *http.Client {
	var transport http.RoundTripper
	if base != nil && base.Transport != nil {
		transport = base.Transport
	} else {
		transport = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   15 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          10,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
			},
		}
	}

	hostsCopy := append([]string(nil), allowedHosts...)
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return dto.NewAppError(dto.ErrInvalidArgument, "更新请求重定向次数过多", "")
			}
			if urlValidator != nil {
				if err := urlValidator(req.URL.String()); err != nil {
					return err
				}
			} else if _, err := ValidateHTTPSURL(req.URL.String(), hostsCopy); err != nil {
				return err
			}
			if strictSameOrigin && len(via) > 0 {
				orig := via[0].URL
				if !strings.EqualFold(req.URL.Hostname(), orig.Hostname()) || req.URL.Port() != orig.Port() {
					return dto.NewAppError(dto.ErrInvalidArgument, "拒绝跨源更新 API 重定向", req.URL.Host)
				}
			}
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
			return nil
		},
	}
}

var errBodyTooLarge = errors.New("response body exceeds limit")

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errBodyTooLarge
	}
	return data, nil
}

func truncateUTF8(s string, maxBytes int) (string, bool) {
	if len(s) <= maxBytes {
		return s, false
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

func normalizeAllowedHosts(custom, defaults []string) []string {
	src := custom
	if src == nil {
		src = defaults
	}
	out := make([]string, 0, len(src))
	for _, h := range src {
		norm := strings.ToLower(strings.TrimSpace(h))
		if norm != "" {
			out = append(out, norm)
		}
	}
	return out
}

func hostAllowed(host string, allowed []string) bool {
	for _, h := range allowed {
		if host == h {
			return true
		}
	}
	return false
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func hasControlOrBackslash(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f || c == '\\' {
			return true
		}
	}
	return false
}

func buildUserAgent(ver string) string {
	clean := strings.TrimSpace(ver)
	var b strings.Builder
	for i := 0; i < len(clean); i++ {
		c := clean[i]
		if c >= 0x21 && c <= 0x7e {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return "Hesper/dev"
	}
	return "Hesper/" + b.String()
}

func buildRateLimitError(resp *http.Response, bodySnippet string) *dto.AppError {
	remaining := strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining"))
	reset := strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset"))
	retryAfter := strings.TrimSpace(resp.Header.Get("Retry-After"))
	lowerBody := strings.ToLower(bodySnippet)

	isRateLimit := resp.StatusCode == http.StatusTooManyRequests ||
		remaining == "0" ||
		strings.Contains(lowerBody, "rate limit")

	detailParts := []string{fmt.Sprintf("status=%d", resp.StatusCode)}
	if remaining != "" {
		detailParts = append(detailParts, "remaining="+remaining)
	}
	if retryAfter != "" {
		detailParts = append(detailParts, "retryAfter="+retryAfter)
	}
	if reset != "" {
		detailParts = append(detailParts, "reset="+reset)
	}
	detail := strings.Join(detailParts, " ")

	msg := "GitHub API 拒绝访问，请稍后重试"
	if isRateLimit {
		msg = "GitHub API 请求频率受限，请稍后重试"
	}
	appErr := dto.NewAppError(dto.ErrConnectionFailed, msg, detail)
	appErr.RetrySafe = true
	return appErr
}

func mapNetworkError(parentCtx, opCtx context.Context, err error, fallbackMsg string) error {
	var appErr *dto.AppError
	if errors.As(err, &appErr) && appErr != nil {
		return appErr
	}
	if errors.Is(parentCtx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		canceled := dto.NewAppError(dto.ErrStatementCanceled, "操作已取消", err.Error())
		canceled.RetrySafe = true
		return canceled
	}
	if errors.Is(opCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		timeoutErr := dto.NewAppError(dto.ErrConnectionFailed, "连接 GitHub 更新服务超时，请稍后重试", err.Error())
		timeoutErr.RetrySafe = true
		return timeoutErr
	}
	netErr := dto.NewAppError(dto.ErrConnectionFailed, fallbackMsg, err.Error())
	netErr.RetrySafe = true
	return netErr
}
