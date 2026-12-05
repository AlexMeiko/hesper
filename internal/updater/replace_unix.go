//go:build !windows

package updater

import "os"

func replaceFileAtomic(tmpPath, targetPath string) error {
	return os.Rename(tmpPath, targetPath)
}
