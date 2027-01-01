//go:build !windows

package main

import (
	"os"
	"syscall"
)

// privateFiles makes every file gm-reader creates readable only by its owner,
// including the ones SQLite makes, and fixes older ones.
func privateFiles(existing ...string) {
	syscall.Umask(0o077)
	for _, p := range existing {
		_ = os.Chmod(p, 0o600)
	}
}
