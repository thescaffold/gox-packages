package tool

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// isolateNetwork puts the program in a network of its own, which has not even a
// loopback address. The user namespace is what lets an ordinary user do it; no
// IDs are mapped, so the program reads and writes files as the same user but
// has no privileges anywhere.
func isolateNetwork(a *syscall.SysProcAttr) error {
	a.Cloneflags = syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET | syscall.CLONE_NEWIPC
	return nil
}

// limit sets the kernel limits on the program just started. They are inherited
// by whatever it starts later.
func limit(pid int, l Limits) error {
	for _, r := range []struct {
		what int
		max  uint64
	}{
		{unix.RLIMIT_CPU, uint64((l.CPU + time.Second - 1) / time.Second)},
		{unix.RLIMIT_AS, uint64(max(l.Memory, 0))},
		{unix.RLIMIT_FSIZE, uint64(max(l.FileSize, 0))},
	} {
		if r.max == 0 {
			continue
		}
		hard := r.max
		if r.what == unix.RLIMIT_CPU {
			hard++ // at the hard limit it is SIGKILL, which would pass for running out of memory
		}
		err := unix.Prlimit(pid, r.what, &unix.Rlimit{Cur: r.max, Max: hard}, nil)
		if err != nil && !errors.Is(err, unix.ESRCH) { // ESRCH: already finished
			return err
		}
	}
	return unixCore(pid)
}

// unixCore keeps a crash from writing the input's contents to a core file.
func unixCore(pid int) error {
	if err := unix.Prlimit(pid, unix.RLIMIT_CORE, &unix.Rlimit{}, nil); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	return nil
}

// CanIsolate reports whether Isolate works here, by trying it. Container
// runtimes often forbid it (Docker's default seccomp profile does).
func CanIsolate(ctx context.Context) error {
	dir, err := os.MkdirTemp("", "isolate-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := Run(ctx, Cmd{Path: "true", Dir: dir, Isolate: true, Limits: Limits{Timeout: 10 * time.Second}}); err != nil {
		return fmt.Errorf("%w: %w", ErrIsolation, err)
	}
	return nil
}
