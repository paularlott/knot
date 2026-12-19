package relay

import (
	"fmt"
	"sync"
	"time"
)

// The relay socket is mounted into every restricted space, so anything in
// one can open connections that fail as fast as it likes. The warnings
// those failures log are rate limited, per kind of failure and source, so
// a space cannot flood the server's log.
const (
	// logLimitInterval is the least time between two lines of one kind
	// from one source.
	logLimitInterval = 10 * time.Second
	// logLimitMaxKeys bounds the limiter's state. Past it, sources share
	// one limit per kind.
	logLimitMaxKeys = 1024
)

// logLimiter logs the first line of each kind from each source, then at
// most one per interval, saying how many it suppressed in between. The
// zero value is ready to use.
type logLimiter struct {
	// interval replaces logLimitInterval; now replaces time.Now. Tests
	// set them.
	interval time.Duration
	now      func() time.Time

	mu   sync.Mutex
	seen map[string]*logLimitEntry
}

type logLimitEntry struct {
	logged     time.Time
	suppressed int
}

// allow reports whether a line of kind from source may be logged now and,
// if so, how many were suppressed since the last one logged and how long
// ago that was.
func (l *logLimiter) allow(kind, source string) (ok bool, suppressed int, since time.Duration) {
	interval := l.interval
	if interval <= 0 {
		interval = logLimitInterval
	}
	now := time.Now()
	if l.now != nil {
		now = l.now()
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[string]*logLimitEntry{}
	}
	key := kind + "\x00" + source
	e := l.seen[key]
	if e == nil && len(l.seen) >= logLimitMaxKeys {
		// Drop the entries whose interval has passed; if that frees
		// nothing, every source shares the kind's own limit.
		for k, old := range l.seen {
			if now.Sub(old.logged) >= interval {
				delete(l.seen, k)
			}
		}
		if len(l.seen) >= logLimitMaxKeys {
			key = kind
			e = l.seen[key]
		}
	}
	if e == nil {
		l.seen[key] = &logLimitEntry{logged: now}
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

// log calls emit with msg and keysAndValues unless the limit for kind and
// source suppresses it; a line logged after suppressed ones says how many.
func (l *logLimiter) log(emit func(msg string, keysAndValues ...any), kind, source, msg string, keysAndValues ...any) {
	ok, suppressed, since := l.allow(kind, source)
	if !ok {
		return
	}
	if suppressed > 0 {
		msg += fmt.Sprintf(" (%d more in the last %s)", suppressed, since.Round(time.Second))
		keysAndValues = append(keysAndValues[:len(keysAndValues):len(keysAndValues)], "suppressed", suppressed)
	}
	emit(msg, keysAndValues...)
}
