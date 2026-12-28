package service

import (
	"errors"
	"fmt"
)

// ErrLockHeld is why Transport.LockResource gave no lock when something else
// has it, here or on another server.
var ErrLockHeld = errors.New("it is locked by another operation")

// LocksUnavailableError is why Transport.LockResource gave no lock when the
// zone can't give any just now, or can't say whether something else has it.
type LocksUnavailableError struct {
	What string // what can't be done without the lock, such as "start spaces"
	Why  string // the rest of the message
}

const (
	// LocksRecovering is the Why of a zone whose leader doesn't know yet which
	// locks a server that went had: it waits as long as those may last, 5.5
	// minutes.
	LocksRecovering = "a server was lost or restarted, and any locks it held have to run out first. This can take up to 6 minutes. Try again shortly."
	// LocksNoLeader is the Why of a zone without a leader.
	LocksNoLeader = "it has no leader, which it gets once enough of its servers are up. Try again shortly."
	// LocksUnknown is the Why when neither is known.
	LocksUnknown = "the lock this needs could not be had in time. Try again shortly."
)

func (e *LocksUnavailableError) Error() string {
	what := e.What
	if what == "" {
		what = "give locks"
	}
	return fmt.Sprintf("the zone can't %s just now: %s", what, e.Why)
}

// LocksUnavailable reports whether err is, or wraps, a LocksUnavailableError.
// Another try at once, for whatever lock, would fail too.
func LocksUnavailable(err error) bool {
	var unavailable *LocksUnavailableError
	return errors.As(err, &unavailable)
}

// LockRefusal words an error of LockResource for whoever asked: that the zone
// can't do what (such as "start spaces") just now, or held, which says what
// something else is doing. That one is an ErrLockHeld still.
func LockRefusal(err error, what, held string) error {
	var unavailable *LocksUnavailableError
	if errors.As(err, &unavailable) {
		return &LocksUnavailableError{What: what, Why: unavailable.Why}
	}
	return lockHeldError(held)
}

// lockHeldError is ErrLockHeld in words for whoever asked.
type lockHeldError string

func (e lockHeldError) Error() string        { return string(e) }
func (e lockHeldError) Is(target error) bool { return target == ErrLockHeld }
