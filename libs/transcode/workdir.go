package transcode

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A job works in "<TempDir>/transcode-job-*", and holds a lock on that folder
// for as long as it does. The system drops the lock when the process ends,
// however it ends, so a folder nobody has locked was left by a worker that died.
const (
	workPrefix = "transcode-job-"
	newPrefix  = "transcode-new-" // not locked yet
)

// staleAfter is how old a folder must be to count as left behind when a lock
// cannot tell: before it is taken, and where the system has none.
const staleAfter = 24 * time.Hour

// workdir makes a private folder; done removes it.
func workdir(parent string) (dir string, done func(), err error) {
	fresh, err := os.MkdirTemp(parent, newPrefix)
	if err != nil {
		return "", nil, err
	}
	if fresh, err = filepath.EvalSymlinks(fresh); err != nil { // tools compare real paths
		return "", nil, err
	}
	unlock, err := lock(fresh)
	if err != nil {
		_ = os.RemoveAll(fresh)
		return "", nil, err
	}
	// Named as a job's folder only once it is locked: ClearTemp never sees one
	// that is in use and looks abandoned.
	dir = filepath.Join(filepath.Dir(fresh), workPrefix+strings.TrimPrefix(filepath.Base(fresh), newPrefix))
	if err := os.Rename(fresh, dir); err != nil {
		unlock()
		_ = os.RemoveAll(fresh)
		return "", nil, err
	}
	return dir, func() { _ = os.RemoveAll(dir); unlock() }, nil
}

// ClearTemp removes the folders that workers which were killed left in TempDir.
// Those in use, by this worker or another on the same machine, stay. A worker
// does this before every job; call it at start to free the room sooner.
func (w *Worker) ClearTemp() error {
	parent := pick(w.TempDir, os.TempDir())
	all, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range all {
		p := filepath.Join(parent, e.Name())
		if !e.IsDir() { // nor a link to one
			continue
		}
		switch {
		case strings.HasPrefix(e.Name(), newPrefix):
			if i, err := e.Info(); err != nil || time.Since(i.ModTime()) < staleAfter {
				continue
			}
			errs = append(errs, os.RemoveAll(p))
		case strings.HasPrefix(e.Name(), workPrefix):
			errs = append(errs, removeAbandoned(p))
		}
	}
	return errors.Join(errs...)
}
