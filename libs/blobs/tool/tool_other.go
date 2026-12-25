//go:build !linux

package tool

import "context"

// limit: only Linux can set another process's limits; elsewhere the timeout and
// the directory's size are all there is.
func limit(int, Limits) error { return nil }

// CanIsolate reports whether Isolate works here.
func CanIsolate(context.Context) error { return ErrIsolation }
