//go:build !(darwin || linux || freebsd || netbsd || openbsd || dragonfly)

package transcode

import (
	"os"
	"time"
)

func lock(string) (func(), error) { return func() {}, nil }

func removeAbandoned(dir string) error {
	if i, err := os.Lstat(dir); err != nil || time.Since(i.ModTime()) < staleAfter {
		return nil
	}
	return os.RemoveAll(dir)
}
