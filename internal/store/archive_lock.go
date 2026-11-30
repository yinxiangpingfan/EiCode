package store

import (
	"errors"
	"os"

	"eicode/internal/filelock"
)

func lockArchive(f *os.File) error {
	err := filelock.Try(f)
	if errors.Is(err, filelock.ErrBusy) {
		return ErrArchiveBusy
	}
	return err
}
