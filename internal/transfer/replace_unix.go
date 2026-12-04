//go:build !windows

package transfer

import "os"

func replaceFileAtomic(tmpPath, targetPath string) error {
	return os.Rename(tmpPath, targetPath)
}
