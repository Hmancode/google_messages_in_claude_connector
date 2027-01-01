// Package lock makes sure only one shared server uses a data folder.
package lock

import "errors"

// Take always fails: the shared server doesn't run on Windows.
func Take(string) (func(), error) {
	return nil, errors.New("the shared server runs on Linux, not on Windows")
}
