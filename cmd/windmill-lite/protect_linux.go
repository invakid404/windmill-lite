package main

import "golang.org/x/sys/unix"

// Unsetting the token does not erase the initial environment in /proc.
func protectEngine() error {
	return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
}
