//go:build !unix

package main

// supervise is for containers; nothing here is a container's first process.
func supervise() int { return 1 }
