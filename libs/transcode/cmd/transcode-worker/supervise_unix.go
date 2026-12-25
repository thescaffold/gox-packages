//go:build unix

package main

import (
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

// supervise is what a container's first process has to do: run the worker, pass
// on the signals that stop it, and reap what the converters leave behind
// (LibreOffice's launcher does), which would otherwise fill the process table.
//
// A separate init such as tini would do as well, but it would keep the
// container's environment, secrets included, where the converters can read it:
// they run as the same user. This one hides it first, as the worker does.
func supervise() int {
	self, err := os.Executable()
	if err == nil {
		err = hideSecrets()
	}
	var code int
	if err == nil {
		code, err = child(self, os.Args, os.Environ())
	}
	if err != nil {
		slog.Error("transcode-worker: cannot start the worker", "error", err)
		return 1
	}
	return code
}

// child runs a program and returns its exit code, reaping every other child
// that ends meanwhile. The process must have no children of its own.
func child(path string, args, env []string) (int, error) {
	stop := make(chan os.Signal, 4)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(stop)
	pid, err := syscall.ForkExec(path, args, &syscall.ProcAttr{Env: env, Files: []uintptr{0, 1, 2}})
	if err != nil {
		return 0, err
	}
	ended := make(chan struct{})
	defer close(ended)
	go func() {
		for {
			select {
			case s := <-stop:
				_ = syscall.Kill(pid, s.(syscall.Signal))
			case <-ended:
				return
			}
		}
	}()
	for {
		var ws syscall.WaitStatus
		got, err := syscall.Wait4(-1, &ws, 0, nil)
		switch {
		case errors.Is(err, syscall.EINTR):
		case err != nil:
			return 0, err
		case got != pid:
		case ws.Signaled():
			return 128 + int(ws.Signal()), nil
		case ws.Exited():
			return ws.ExitStatus(), nil
		}
	}
}
