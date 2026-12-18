package egress

import (
	"strings"
	"sync"
	"testing"
)

type sinkRecorder struct {
	mu      sync.Mutex
	entries []AuditEntry
}

func (s *sinkRecorder) sink(e AuditEntry) {
	s.mu.Lock()
	s.entries = append(s.entries, e)
	s.mu.Unlock()
}

func (s *sinkRecorder) take() []AuditEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.entries
	s.entries = nil
	return out
}

func TestAuditorFirstThenSummary(t *testing.T) {
	rec := &sinkRecorder{}
	a := &Auditor{Sink: rec.sink}

	d := Decision{SpaceId: "s1", SpaceName: "dev", Host: "api.example.com", Port: 443, Allowed: true}
	a.Record(d)
	if got := rec.take(); len(got) != 1 || got[0].Count != 1 || got[0].Summary {
		t.Fatalf("first decision should be recorded at once, got %+v", got)
	}

	for i := 0; i < 5; i++ {
		a.Record(d)
	}
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("repeats should wait for the flush, got %+v", got)
	}

	// A deny to the same destination is a different key.
	deny := d
	deny.Allowed = false
	a.Record(deny)
	if got := rec.take(); len(got) != 1 || got[0].Allowed {
		t.Fatalf("deny should be recorded at once, got %+v", got)
	}

	a.Flush()
	got := rec.take()
	if len(got) != 1 || !got[0].Summary || got[0].Count != 5 || !got[0].Allowed {
		t.Fatalf("flush should summarise 5 repeats, got %+v", got)
	}
	if !strings.Contains(got[0].Details(), "5 more times") {
		t.Fatalf("summary details: %q", got[0].Details())
	}

	// After a flush the window starts over.
	a.Record(d)
	if got := rec.take(); len(got) != 1 || got[0].Summary {
		t.Fatalf("new window should record the first decision again, got %+v", got)
	}
	a.Flush()
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("nothing repeated, nothing to summarise, got %+v", got)
	}
}

func TestAuditorOverflow(t *testing.T) {
	rec := &sinkRecorder{}
	a := &Auditor{Sink: rec.sink, MaxKeysPerSpace: 3}

	for i, host := range []string{"a", "b", "c", "d", "e", "f"} {
		a.Record(Decision{SpaceId: "s1", SpaceName: "dev", Host: host, Port: uint16(i + 1)})
	}
	// Another space has its own cap.
	a.Record(Decision{SpaceId: "s2", SpaceName: "other", Host: "z", Port: 1})

	if got := rec.take(); len(got) != 4 {
		t.Fatalf("expected 3 entries for s1 plus 1 for s2, got %d: %+v", len(got), got)
	}
	a.Flush()
	got := rec.take()
	if len(got) != 1 || !got[0].Overflow || got[0].Count != 3 || got[0].SpaceId != "s1" {
		t.Fatalf("expected one overflow summary of 3, got %+v", got)
	}
	if !strings.Contains(got[0].Details(), "3 more connections") {
		t.Fatalf("overflow details: %q", got[0].Details())
	}
}

func TestAuditorStartStop(t *testing.T) {
	a := &Auditor{}
	a.Start()
	a.Start() // idempotent
	a.Stop()
	a.Stop()
}
