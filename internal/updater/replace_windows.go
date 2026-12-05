//go:build windows

package updater

import (
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

const movefileReplaceExisting = 0x1

var (
	kernel32DLL   = syscall.NewLazyDLL("kernel32.dll")
	moveFileExWFn = kernel32DLL.NewProc("MoveFileExW")
)

func toWindowsExtendedPath(p string) string {
	if strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `\\.\`) {
		return p
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	if strings.HasPrefix(abs, `\\?\`) || strings.HasPrefix(abs, `\\.\`) {
		return abs
	}
	if strings.HasPrefix(abs, `\\`) {
		return `\\?\UNC\` + strings.TrimPrefix(abs, `\\`)
	}
	if len(abs) >= 2 && abs[1] == ':' {
		return `\\?\` + abs
	}
	return abs
}

func replaceFileAtomic(tmpPath, targetPath string) error {
	extSrc := toWindowsExtendedPath(tmpPath)
	extDst := toWindowsExtendedPath(targetPath)
	src, err := syscall.UTF16PtrFromString(extSrc)
	if err != nil {
		return err
	}
	dst, err := syscall.UTF16PtrFromString(extDst)
	if err != nil {
		return err
	}
	r1, _, callErr := moveFileExWFn.Call(
		uintptr(unsafe.Pointer(src)),
		uintptr(unsafe.Pointer(dst)),
		uintptr(movefileReplaceExisting),
	)
	if r1 == 0 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return fmt.Errorf("MoveFileExW replace %q -> %q: %w", tmpPath, targetPath, callErr)
		}
		return fmt.Errorf("MoveFileExW replace %q -> %q failed", tmpPath, targetPath)
	}
	return nil
}
