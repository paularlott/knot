//go:build !linux

package container

import "errors"

func emptyWithRuntime(string, EmptyAsRoot, []string) error {
	return errors.New("only done on Linux")
}

// ServeIfEmptyingFolder does nothing here.
func ServeIfEmptyingFolder() {}
