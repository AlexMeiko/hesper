package version

// Build-time metadata injected via -ldflags "-X hesper/internal/version.<Var>=...".
var (
	Version   = "0.0.0-dev"
	Commit    = ""
	BuildDate = ""
)

const (
	RepoOwner = "AlexMeiko"
	RepoName  = "hesper"
	RepoURL   = "https://github.com/AlexMeiko/hesper"
)
