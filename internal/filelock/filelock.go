// Package filelock wraps operating-system locks on open files.
package filelock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// ErrBusy indicates another holder has the lock.
var ErrBusy = errors.New("文件锁已被占用")

func acquire(ctx context.Context, f *os.File) error {
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := Try(f)
		if !errors.Is(err, ErrBusy) {
			return err
		}
		if ticker == nil {
			ticker = time.NewTicker(10 * time.Millisecond)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Open acquires a stable lock file inside root. Callers close the returned file
// after the operation and keep the file on disk across operations.
func Open(ctx context.Context, root *os.Root, name string) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := openLockFile(root, name)
	if err != nil {
		return nil, err
	}
	if err := acquireCurrent(ctx, root, name, f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func openLockFile(root *os.Root, name string) (*os.File, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		f, createErr := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if !errors.Is(createErr, os.ErrExist) {
			return f, createErr
		}
		info, err = root.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("锁路径 %s 不是普通文件", name)
	}
	return root.OpenFile(name, os.O_RDWR, 0)
}

func acquireCurrent(ctx context.Context, root *os.Root, name string, f *os.File) error {
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	if !opened.Mode().IsRegular() {
		return fmt.Errorf("锁路径 %s 不是普通文件", name)
	}
	if err := acquire(ctx, f); err != nil {
		return err
	}
	current, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !current.Mode().IsRegular() || !os.SameFile(opened, current) {
		return fmt.Errorf("锁文件 %s 在获取期间已替换", name)
	}
	return ctx.Err()
}
