//go:build !linux && !darwin

package container

import "errors"

func localDisk(string) (bool, error) { return false, nil }

func mountPoints() ([]string, error) { return nil, errors.New("not known on this system") }
