//go:build unix

package harness

import (
	"errors"
	"os"
	"syscall"
)

// tryLock locks f for this process alone. With another holding it, it waits
// for that one when wait is set, else gives errLocked.
func tryLock(f *os.File, wait bool) error {
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	for {
		err := syscall.Flock(int(f.Fd()), how)
		switch {
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK):
			return errLocked
		}
		return err
	}
}
