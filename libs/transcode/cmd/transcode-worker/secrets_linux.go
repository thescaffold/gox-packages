package main

import "golang.org/x/sys/unix"

// hideSecrets keeps the converters, which run as the same user, from reading
// this process's memory and environment (/proc/<pid>/environ), where the
// database password and storage keys are.
func hideSecrets() error { return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) }
