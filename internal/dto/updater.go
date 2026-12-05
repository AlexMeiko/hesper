package dto

// AppInfo describes the running Hesper binary build metadata and runtime platform.
type AppInfo struct {
	Version   string `json:"version"`
	Commit    string `json:"commit,omitempty"`
	BuildDate string `json:"buildDate,omitempty"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	RepoURL      string `json:"repoUrl"`
	SystemLocale string `json:"systemLocale,omitempty"`
}

// UpdateCheckResult describes the outcome of checking GitHub Releases for a newer Hesper version.
type UpdateCheckResult struct {
	CurrentVersion        string `json:"currentVersion"`
	LatestVersion         string `json:"latestVersion,omitempty"`
	TagName               string `json:"tagName,omitempty"`
	HasUpdate             bool   `json:"hasUpdate"`
	NoReleaseYet          bool   `json:"noReleaseYet,omitempty"`
	ReleaseName           string `json:"releaseName,omitempty"`
	ReleaseNotes          string `json:"releaseNotes,omitempty"`
	ReleaseNotesTruncated bool   `json:"releaseNotesTruncated,omitempty"`
	ReleaseURL            string `json:"releaseUrl,omitempty"`
	PublishedAt           string `json:"publishedAt,omitempty"`
	AssetName             string `json:"assetName,omitempty"`
	AssetURL              string `json:"assetUrl,omitempty"`
	AssetSize             int64  `json:"assetSize,omitempty"`
	ExpectedSHA256        string `json:"expectedSha256,omitempty"`
	SupportedAutoDownload bool   `json:"supportedAutoDownload"`
	CheckedAt             string `json:"checkedAt"`
}

// UpdateDownloadRequest specifies a SHA-256 verified release asset download target.
type UpdateDownloadRequest struct {
	TaskID         string `json:"taskId,omitempty"`
	AssetURL       string `json:"assetUrl"`
	AssetName      string `json:"assetName,omitempty"`
	ExpectedSHA256 string `json:"expectedSha256"`
	ExpectedSize   int64  `json:"expectedSize,omitempty"`
	DestPath       string `json:"destPath"`
}

// UpdateDownloadStatus reports the lifecycle state of a release download task.
type UpdateDownloadStatus string

const (
	UpdateDownloadRunning   UpdateDownloadStatus = "running"
	UpdateDownloadVerifying UpdateDownloadStatus = "verifying"
	UpdateDownloadSucceeded UpdateDownloadStatus = "succeeded"
	UpdateDownloadFailed    UpdateDownloadStatus = "failed"
	UpdateDownloadCanceled  UpdateDownloadStatus = "canceled"
)

// UpdateDownloadProgress is emitted at throttled intervals (~100ms) over Wails event "updater:progress".
type UpdateDownloadProgress struct {
	TaskID          string               `json:"taskId"`
	Status          UpdateDownloadStatus `json:"status"`
	BytesDownloaded int64                `json:"bytesDownloaded"`
	TotalBytes      int64                `json:"totalBytes"`
	Percent         float64              `json:"percent"`
}

// UpdateDownloadResult is returned after a release download completes SHA-256 verification
// and atomic file placement.
type UpdateDownloadResult struct {
	TaskID         string `json:"taskId"`
	SavedPath      string `json:"savedPath"`
	BytesWritten   int64  `json:"bytesWritten"`
	VerifiedSHA256 string `json:"verifiedSha256"`
}
