//go:build !unix

package tool

import "os/exec"

const (
	sigCPU      = "\x00cpu"
	sigFileSize = "\x00fsize"
)

func prepare(_ *exec.Cmd, isolate bool) error {
	if isolate {
		return ErrIsolation
	}
	return nil
}

func killGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	_ = cmd.Process.Kill()
	return nil
}

func signalOf(*exec.ExitError) string { return "" }
