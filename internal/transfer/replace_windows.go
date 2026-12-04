//go:build windows

package transfer

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"hesper/internal/dto"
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

// openRegularSQLFile rejects Windows named pipe / device paths without blocking
// and confirms the opened handle refers to a regular file.
func openRegularSQLFile(path string) (*os.File, os.FileInfo, error) {
	lower := strings.ToLower(strings.TrimSpace(path))
	if strings.HasPrefix(lower, `\\.\`) || strings.HasPrefix(lower, `\\?\pipe\`) {
		return nil, nil, dto.NewAppError(dto.ErrInvalidArgument, "仅支持导入普通本地 SQL 文件 (不支持命名管道或设备路径)", path)
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("SQL 文件不存在: %s", path), err.Error())
		}
		return nil, nil, dto.NewAppError(dto.ErrInternal, "无法打开 SQL 文件", err.Error())
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, dto.NewAppError(dto.ErrInternal, "读取 SQL 文件信息失败", err.Error())
	}
	if st.IsDir() {
		_ = f.Close()
		return nil, nil, dto.NewAppError(dto.ErrInvalidArgument, "所选路径是目录而非 SQL 文件", path)
	}
	if !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, dto.NewAppError(dto.ErrInvalidArgument, "仅支持导入普通本地 SQL 文件 (不支持管道或设备文件)", path)
	}
	return f, st, nil
}
