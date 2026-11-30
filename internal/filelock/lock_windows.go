package filelock

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// Try attempts an exclusive lock without waiting.
func Try(f *os.File) error {
	// The byte beyond EOF leaves archive reads available to read-only sessions.
	target := windows.Overlapped{OffsetHigh: 1 << 30}
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &target)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return ErrBusy
	}
	return err
}
