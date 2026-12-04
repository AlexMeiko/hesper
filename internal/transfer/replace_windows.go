//go:build windows

package transfer

import (
	"fmt"
	"syscall"
	"unsafe"
)

const movefileReplaceExisting = 0x1

var (
	kernel32DLL   = syscall.NewLazyDLL("kernel32.dll")
	moveFileExWFn = kernel32DLL.NewProc("MoveFileExW")
)

func replaceFileAtomic(tmpPath, targetPath string) error {
	src, err := syscall.UTF16PtrFromString(tmpPath)
	if err != nil {
		return err
	}
	dst, err := syscall.UTF16PtrFromString(targetPath)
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
