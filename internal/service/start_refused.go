package service

import "errors"

// StartRefusedError is a space start refused for what the space's template
// says, not a failure of the platform: the request's fault, to report as
// such.
type StartRefusedError struct{ Reason string }

func (e *StartRefusedError) Error() string { return e.Reason }

// IsStartRefused reports whether err is, or wraps, a StartRefusedError.
func IsStartRefused(err error) bool {
	var refused *StartRefusedError
	return errors.As(err, &refused)
}
