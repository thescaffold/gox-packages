package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
)

// secretSettings are the settings a converter must not be able to read.
var secretSettings = []string{"DATABASE_URL", "DB_PASS", "S3_SECRET_ACCESS_KEY", "S3_SESSION_TOKEN", "BLOBS_MASTER_KEY", "BLOBS_PRESIGN_SECRET"}

// exposed refuses to start when a secret is in the environment of another
// process this user can read: hiding our own is no use beside a shell script or
// an init program that was given the same one. proc is /proc; without one there
// is nothing to look at.
func exposed(proc string, get func(string) string) error {
	files, err := filepath.Glob(filepath.Join(proc, "[0-9]*", "environ"))
	if err != nil {
		return err
	}
	for _, f := range files {
		pid := filepath.Base(filepath.Dir(f))
		if pid == fmt.Sprint(os.Getpid()) {
			continue // hideSecrets has dealt with it, and a process can always read its own
		}
		b, err := os.ReadFile(f)
		if err != nil {
			continue // hidden, another user's, or gone
		}
		for _, pair := range bytes.Split(b, []byte{0}) {
			name, value, _ := bytes.Cut(pair, []byte("="))
			for _, s := range secretSettings {
				if string(name) == s && len(value) > 0 && string(value) == get(s) {
					return fmt.Errorf("process %s has %s in an environment that the converters could read: "+
						"start the worker directly, not from a script or an init program (docker run --init)", pid, s)
				}
			}
		}
	}
	return nil
}
