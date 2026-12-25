//go:build unix && !linux

package tool

import "syscall"

func isolateNetwork(*syscall.SysProcAttr) error { return ErrIsolation }
