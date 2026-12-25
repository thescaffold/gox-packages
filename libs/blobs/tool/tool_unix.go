//go:build unix

package tool

import (
	"errors"
	"os/exec"
	"syscall"
)

var (
	sigCPU      = syscall.SIGXCPU.String()
	sigFileSize = syscall.SIGXFSZ.String()
)

func prepare(cmd *exec.Cmd, isolate bool) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if isolate {
		return isolateNetwork(cmd.SysProcAttr)
	}
	return nil
}

// killGroup ends the program and everything it started.
func killGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM) {
		return nil
	}
	return err
}

func signalOf(ee *exec.ExitError) string {
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return ws.Signal().String()
	}
	return ""
}
