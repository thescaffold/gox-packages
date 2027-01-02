package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// A program run as the same user cannot read the environment of a process that
// has hidden it. The process started with, and so /proc shows, is this one.
func TestHideSecrets_FromAChild(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	// An earlier test may have hidden this process already.
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 1, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	file := fmt.Sprintf("/proc/%d/environ", os.Getpid())
	if out, err := exec.Command("cat", file).CombinedOutput(); err != nil {
		t.Skipf("/proc cannot be read here even before: %s", out)
	}
	if err := hideSecrets(); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cat", file).CombinedOutput(); err == nil || !strings.Contains(string(out), "ermission denied") {
		t.Fatalf("a child read %d bytes of the environment: %v", len(out), err)
	}
}
