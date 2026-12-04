//go:build !windows

package transfer

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"hesper/internal/dto"
)

func replaceFileAtomic(tmpPath, targetPath string) error {
	return os.Rename(tmpPath, targetPath)
}

// openRegularSQLFile opens path non-blockingly so FIFOs/named pipes never hang,
// verifies the target is a regular file, and restores blocking mode for streaming reads.
func openRegularSQLFile(path string) (*os.File, os.FileInfo, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) || os.IsNotExist(err) {
			return nil, nil, dto.NewAppError(dto.ErrNotFound, fmt.Sprintf("SQL 文件不存在: %s", path), err.Error())
		}
		return nil, nil, dto.NewAppError(dto.ErrInternal, "无法打开 SQL 文件", err.Error())
	}
	f := os.NewFile(uintptr(fd), path)
	if f == nil {
		_ = syscall.Close(fd)
		return nil, nil, dto.NewAppError(dto.ErrInternal, "无法打开 SQL 文件", path)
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
	if err := syscall.SetNonblock(fd, false); err != nil {
		_ = f.Close()
		return nil, nil, dto.NewAppError(dto.ErrInternal, "初始化 SQL 文件阻塞读模式失败", err.Error())
	}
	return f, st, nil
}
