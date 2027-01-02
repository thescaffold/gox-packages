package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExposed_FindsASecretInAnotherProcess(t *testing.T) {
	get := env(map[string]string{"DB_PASS": "hunter2", "S3_SECRET_ACCESS_KEY": "k"})
	proc := t.TempDir()
	put := func(pid, environ string) {
		t.Helper()
		dir := filepath.Join(proc, pid)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "environ"), []byte(environ), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Not 1: inside a container this test may itself be the first process, which is passed over.
	put("7", "PATH=/bin\x00DB_PASS=\x00OTHER=hunter2\x00DB_PASS2=hunter2\x00")
	put("self", "DB_PASS=hunter2\x00")
	if err := exposed(proc, get); err != nil {
		t.Fatal(err)
	}
	put("2", "PATH=/bin\x00S3_SECRET_ACCESS_KEY=k\x00")
	err := exposed(proc, get)
	if err == nil || !strings.Contains(err.Error(), "process 2 has S3_SECRET_ACCESS_KEY") {
		t.Fatal(err)
	}
	if err := exposed(filepath.Join(proc, "none"), get); err != nil {
		t.Fatal(err)
	}
}
