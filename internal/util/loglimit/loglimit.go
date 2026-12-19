// Package loglimit rate limits warnings that something outside the server's
// control can provoke as fast as it likes, such as a restricted space
// opening relay connections that fail or sending oversized messages, so it
// cannot flood the server's log.
package loglimit

import (
	"fmt"
	"sync"
	"time"
)

const (
	// DefaultInterval is the least time between two lines of one kind
	// from one source.
	DefaultInterval = 10 * time.Second
	// MaxKeys bounds a limiter's state. Past it, sources share one limit
	// per kind.
	MaxKeys = 1024
)

// Limiter logs the first line of each kind from each source, then at most
// one per interval, saying how many it suppressed in between. The zero
// value is ready to use.
type Limiter struct {
	// Interval replaces DefaultInterval; Now replaces time.Now. Tests
	// set them.
	Interval time.Duration
	Now      func() time.Time

	mu   sync.Mutex
	seen map[string]*entry
}

type entry struct {
	logged     time.Time
	suppressed int
}

// Allow reports whether a line of kind from source may be logged now and,
// if so, how many were suppressed since the last one logged and how long
// ago that was.
func (l *Limiter) Allow(kind, source string) (ok bool, suppressed int, since time.Duration) {
	interval := l.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	now := time.Now()
	if l.Now != nil {
		now = l.Now()
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[string]*entry{}
	}
	key := kind + "\x00" + source
	e := l.seen[key]
	if e == nil && len(l.seen) >= MaxKeys {
		// Drop the entries whose interval has passed; if that frees
		// nothing, every source shares the kind's own limit.
		for k, old := range l.seen {
			if now.Sub(old.logged) >= interval {
				delete(l.seen, k)
			}
		}
		if len(l.seen) >= MaxKeys {
			key = kind
			e = l.seen[key]
		}
	}
	if e == nil {
		l.seen[key] = &entry{logged: now}
		return true, 0, 0
	}
	if now.Sub(e.logged) < interval {
		e.suppressed++
		return false, 0, 0
	}
	suppressed, since = e.suppressed, now.Sub(e.logged)
	e.logged, e.suppressed = now, 0
	return true, suppressed, since
}

// Log calls emit with msg and keysAndValues unless the limit for kind and
// source suppresses it; a line logged after suppressed ones says how many.
func (l *Limiter) Log(emit func(msg string, keysAndValues ...any), kind, source, msg string, keysAndValues ...any) {
	ok, suppressed, since := l.Allow(kind, source)
	if !ok {
		return
	}
	if suppressed > 0 {
		msg += fmt.Sprintf(" (%d more in the last %s)", suppressed, since.Round(time.Second))
		keysAndValues = append(keysAndValues[:len(keysAndValues):len(keysAndValues)], "suppressed", suppressed)
	}
	emit(msg, keysAndValues...)
}
