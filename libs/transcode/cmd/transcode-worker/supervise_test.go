//go:build unix

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestChild_PassesOnItsEndAndTheSignalToStop(t *testing.T) {
	sh := func(body string) (int, error) {
		return child("/bin/sh", []string{"sh", "-c", body}, []string{"PATH=/bin:/usr/bin", "X=3"})
	}
	if code, err := sh("exit $X"); err != nil || code != 3 {
		t.Fatal(code, err)
	}
	if code, err := sh("kill -9 $$"); err != nil || code != 128+9 {
		t.Fatal(code, err)
	}
	if _, err := child("/no/such/program", nil, nil); err == nil {
		t.Fatal("no error")
	}

	ready := filepath.Join(t.TempDir(), "ready")
	go func() {
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(ready); err == nil {
				_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
				return
			}
		}
	}()
	code, err := sh("trap 'exit 7' TERM; touch " + ready + "; i=0; while [ $i -lt 200 ]; do sleep 0.05; i=$((i+1)); done")
	if err != nil || code != 7 {
		t.Fatal(code, err)
	}
}
