//go:build windows

package platform

import (
	"os"
	"syscall"
	"unsafe"
)

const (
	muiLanguageName          = 0x8
	localeNameMaxLength      = 85
	maxPreferredUILangBufLen = 4096
)

var (
	kernel32DLL                     = syscall.NewLazyDLL("kernel32.dll")
	procGetUserPreferredUILanguages = kernel32DLL.NewProc("GetUserPreferredUILanguages")
	procGetUserDefaultLocaleName    = kernel32DLL.NewProc("GetUserDefaultLocaleName")
)

// DetectSystemLocale returns the normalized OS UI language/locale tag on Windows
// (e.g. "zh-CN", "en-US") using pure Go Win32 syscalls (CGO_ENABLED=0).
// Priority: user preferred UI display language -> user default locale -> POSIX env fallback.
func DetectSystemLocale() string {
	if loc := detectWindowsPreferredUILanguage(); loc != "" {
		return loc
	}
	if loc := detectWindowsDefaultLocale(); loc != "" {
		return loc
	}
	return detectLocaleFromEnv(os.Getenv)
}

func detectWindowsPreferredUILanguage() string {
	if err := procGetUserPreferredUILanguages.Find(); err != nil {
		return ""
	}
	var numLangs uint32
	var bufLen uint32
	r1, _, _ := procGetUserPreferredUILanguages.Call(
		uintptr(muiLanguageName),
		uintptr(unsafe.Pointer(&numLangs)),
		0,
		uintptr(unsafe.Pointer(&bufLen)),
	)
	if r1 == 0 || bufLen == 0 || bufLen > maxPreferredUILangBufLen {
		return ""
	}
	buf := make([]uint16, bufLen)
	r1, _, _ = procGetUserPreferredUILanguages.Call(
		uintptr(muiLanguageName),
		uintptr(unsafe.Pointer(&numLangs)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&bufLen)),
	)
	if r1 == 0 {
		return ""
	}
	n := int(bufLen)
	if n > len(buf) {
		n = len(buf)
	}
	return parseFirstPreferredUILanguage(buf[:n])
}

func detectWindowsDefaultLocale() string {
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
