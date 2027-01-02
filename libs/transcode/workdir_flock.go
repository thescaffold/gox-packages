//go:build darwin || linux || freebsd || netbsd || openbsd || dragonfly

package transcode

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// lock takes the folder's lock, or fails at once if another holds it. The tools
// do not inherit it: Go opens files close-on-exec.
func lock(dir string) (unlock func(), err error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, &os.PathError{Op: "lock", Path: dir, Err: err}
	}
	return func() { _ = f.Close() }, nil
}

func removeAbandoned(dir string) error {
	unlock, err := lock(dir)
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		return nil // in use, just finished, or another user's
	}
	if err != nil {
		return err
	}
	defer unlock()
	return os.RemoveAll(dir)
}
