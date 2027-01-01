//go:build !windows

// Package lock makes sure only one shared server uses a data folder.
package lock

import (
	"errors"
	"os"
	"syscall"
)

// ErrBusy means another gm-reader is using this data folder.
var ErrBusy = errors.New("another gm-reader is already running with this data folder; stop it first")

// Take locks path until the returned function is called or the program ends.
func Take(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return func() { f.Close() }, nil
}
