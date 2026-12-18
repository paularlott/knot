package egress

import (
	"fmt"
	"strconv"
	"sync"
	"time"
)

// Egress decisions go to the audit log, but a space can open connections
// as fast as it likes, so the log is fed through an Auditor: the first
// decision for a space, destination and outcome is recorded at once, and
// repeats within the window are counted and recorded as one summary entry
// when the window ends. A space that tries many different destinations is
// capped too: past MaxKeysPerSpace distinct destinations in a window, the
// rest are only counted, in one overflow summary.

// Decision is one egress allow or deny.
type Decision struct {
	SpaceId   string
	SpaceName string
	User      string
	Host      string
	Port      uint16
	Allowed   bool
	Reason    string // why it was denied, or the rule that allowed it
}

// AuditEntry is what the Auditor asks its sink to record.
type AuditEntry struct {
	Decision
	// Count is 1 for a first occurrence, or the number of repeats a
	// summary covers.
	Count int
	// Summary is set for an entry that covers repeats in a window.
	Summary bool
	// Overflow is set for a summary of destinations past the per-space cap;
	// Host and Port are then empty.
	Overflow bool
	Window   time.Duration
}

// Details is a one-line description of the entry for the audit log.
func (e AuditEntry) Details() string {
	verb := "denied"
	if e.Allowed {
		verb = "allowed"
	}
	dest := e.Host + ":" + strconv.Itoa(int(e.Port))
	switch {
	case e.Overflow:
		return fmt.Sprintf("Egress from space %s: %d more connections to other destinations in the last %s", e.SpaceName, e.Count, e.Window)
	case e.Summary:
		return fmt.Sprintf("Egress %s for space %s to %s, %d more times in the last %s", verb, e.SpaceName, dest, e.Count, e.Window)
	}
	return fmt.Sprintf("Egress %s for space %s to %s", verb, e.SpaceName, dest)
}

const (
	// DefaultAuditWindow is the aggregation window.
	DefaultAuditWindow = time.Minute
	// DefaultMaxKeysPerSpace caps distinct destinations recorded per space
	// per window.
	DefaultMaxKeysPerSpace = 50
)

type auditKey struct {
	space   string
	host    string
	port    uint16
	allowed bool
}

type auditCount struct {
	d     Decision
	count int // repeats since the entry was recorded
}

// Auditor aggregates egress decisions before they reach the audit log.
type Auditor struct {
	Window          time.Duration
	MaxKeysPerSpace int
	Sink            func(AuditEntry)

	mu       sync.Mutex
	keys     map[auditKey]*auditCount
	perSpace map[string]int
	overflow map[string]*auditCount
	stop     chan struct{}
	once     sync.Once
}

func (a *Auditor) window() time.Duration {
	if a.Window <= 0 {
		return DefaultAuditWindow
	}
	return a.Window
}

func (a *Auditor) init() {
	a.once.Do(func() {
		a.keys = map[auditKey]*auditCount{}
		a.perSpace = map[string]int{}
		a.overflow = map[string]*auditCount{}
	})
}

// Record takes one decision.
func (a *Auditor) Record(d Decision) {
	a.init()
	maxKeys := a.MaxKeysPerSpace
	if maxKeys <= 0 {
		maxKeys = DefaultMaxKeysPerSpace
	}
	k := auditKey{space: d.SpaceId, host: d.Host, port: d.Port, allowed: d.Allowed}

	a.mu.Lock()
	if c, ok := a.keys[k]; ok {
		c.count++
		a.mu.Unlock()
		return
	}
	if a.perSpace[d.SpaceId] >= maxKeys {
		o, ok := a.overflow[d.SpaceId]
		if !ok {
			o = &auditCount{d: Decision{SpaceId: d.SpaceId, SpaceName: d.SpaceName, User: d.User}}
			a.overflow[d.SpaceId] = o
		}
		o.count++
		a.mu.Unlock()
		return
	}
	a.keys[k] = &auditCount{d: d}
	a.perSpace[d.SpaceId]++
	a.mu.Unlock()

	if a.Sink != nil {
		a.Sink(AuditEntry{Decision: d, Count: 1})
	}
}

// Flush records summaries for the window that has ended and starts a new
// one. Start calls it on a timer.
func (a *Auditor) Flush() {
	a.init()
	w := a.window()

	a.mu.Lock()
	var out []AuditEntry
	for _, c := range a.keys {
		if c.count > 0 {
			out = append(out, AuditEntry{Decision: c.d, Count: c.count, Summary: true, Window: w})
		}
	}
	for _, o := range a.overflow {
		if o.count > 0 {
			out = append(out, AuditEntry{Decision: o.d, Count: o.count, Summary: true, Overflow: true, Window: w})
		}
	}
	a.keys = map[auditKey]*auditCount{}
	a.perSpace = map[string]int{}
	a.overflow = map[string]*auditCount{}
	a.mu.Unlock()

	if a.Sink != nil {
		for _, e := range out {
			a.Sink(e)
		}
	}
}

// Start flushes every window in the background until Stop.
func (a *Auditor) Start() {
	a.init()
	a.mu.Lock()
	if a.stop != nil {
		a.mu.Unlock()
		return
	}
	a.stop = make(chan struct{})
	stop := a.stop
	a.mu.Unlock()

	go func() {
		t := time.NewTicker(a.window())
		defer t.Stop()
		for {
			select {
			case <-t.C:
				a.Flush()
			case <-stop:
				return
			}
		}
	}()
}
