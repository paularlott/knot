//go:build integration && windows

package suites

import "os"

// deviceOf is not used on Windows, where NFS is never mounted.
func deviceOf(fi os.FileInfo) uint64 { return 0 }
