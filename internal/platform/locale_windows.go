//go:build windows

package platform

import (
	"os"
	"syscall"
	"unsafe"
)

const localeNameMaxLength = 85

var (
	kernel32DLL                  = syscall.NewLazyDLL("kernel32.dll")
	procGetUserDefaultLocaleName = kernel32DLL.NewProc("GetUserDefaultLocaleName")
)

// DetectSystemLocale returns the normalized OS locale tag on Windows (e.g. "zh-CN", "en-US")
// using pure Go Win32 syscalls (CGO_ENABLED=0), falling back to POSIX locale env vars if unavailable.
func DetectSystemLocale() string {
	if loc := detectWindowsLocale(); loc != "" {
		return loc
	}
	return detectLocaleFromEnv(os.Getenv)
}

func detectWindowsLocale() string {
	if err := procGetUserDefaultLocaleName.Find(); err != nil {
		return ""
	}
	buf := make([]uint16, localeNameMaxLength)
	r1, _, _ := procGetUserDefaultLocaleName.Call(
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if r1 == 0 {
		return ""
	}
	n := int(r1)
	if n > len(buf) {
		n = len(buf)
	}
	return normalizeLocaleTag(syscall.UTF16ToString(buf[:n]))
}
