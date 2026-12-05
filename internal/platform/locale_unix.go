//go:build !windows

package platform

import "os"

// DetectSystemLocale inspects POSIX locale environment variables in standard priority order
// (LC_ALL -> LC_MESSAGES -> LANG -> LANGUAGE) and returns a normalized BCP-47 tag
// (e.g. "zh_CN.UTF-8" -> "zh-CN"), ignoring non-linguistic C / POSIX locales.
func DetectSystemLocale() string {
	return detectLocaleFromEnv(os.Getenv)
}
