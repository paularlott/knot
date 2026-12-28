package harness

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// errLocked is why tryLock gave no lock when another process holds it.
var errLocked = errors.New("locked by another process")

// runLock is the lock of this run. It is kept here as a file nothing refers to
// is closed when garbage is collected, which would free the lock.
var runLock *os.File

// LockRun makes this the only run of the suite by this user on this machine,
// from any checkout, OSS or Pro, until the process ends: each run removes the
// test containers of every other. With another going on it fails, naming it,
// or waits for it to end with KNOT_TEST_WAIT=1.
func LockRun() error {
	// Not in the temporary folder, which runs are given different ones of.
	dir, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	runLock, err = lockRun(filepath.Join(dir, "knot-integration-tests.lock"), envBool("KNOT_TEST_WAIT", false), os.Stdout)
	return err
}

// lockRun locks the file at path, which holds the process and folder of the
// run that has it. The system frees the lock when the run ends, however it
// does, and the processes it started don't inherit it, as Go opens files
// close-on-exec. The file itself stays: removing it would let two runs each
// lock a file of that name.
func lockRun(path string, wait bool, out io.Writer) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	err = tryLock(f, false)
	if errors.Is(err, errLocked) {
		holder, _ := os.ReadFile(path)
		who := strings.TrimSpace(string(holder))
		if who == "" {
			who = "one just starting"
		}
		if !wait {
			f.Close()
			return nil, fmt.Errorf("another integration run is going on: %s. Each would remove the other's containers; wait for it to end, or set KNOT_TEST_WAIT=1 to have this one wait (lock: %s)", who, path)
		}
		fmt.Fprintf(out, "== waiting for another integration run to end: %s ==\n", who)
		err = tryLock(f, true)
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}

	dir, err := findRepoRoot()
	if err != nil {
		dir, _ = os.Getwd()
	}
	if err = f.Truncate(0); err == nil {
		_, err = f.WriteAt(fmt.Appendf(nil, "process %d in %s\n", os.Getpid(), dir), 0)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
