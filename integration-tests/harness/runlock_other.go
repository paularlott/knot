//go:build !unix

package harness

import "os"

// tryLock does nothing: the suite runs on macOS and Linux only.
func tryLock(*os.File, bool) error { return nil }
