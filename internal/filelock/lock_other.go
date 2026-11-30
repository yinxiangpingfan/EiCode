//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris && !windows

package filelock

import (
	"errors"
	"os"
)

// Try attempts an exclusive lock without waiting.
func Try(*os.File) error {
	return errors.New("此平台不支持文件独占锁")
}
