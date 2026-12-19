package startlog

import (
	"testing"
	"time"

	"github.com/paularlott/knot/internal/agentapi/msg"
)

func TestBeginResetsAndSubscribeStreams(t *testing.T) {
	const id = "space-1"
	Begin(id, "first %d", 1)
	Info(id, "step")
	Begin(id, "second")

	history, lines, cancel := Subscribe(id)
	defer cancel()
	if len(history) != 1 || history[0].Message != "second" {
		t.Fatalf("history after Begin = %+v, want only the new start", history)
	}

	Error(id, "boom: %s", "pull failed")
	select {
	case m := <-lines:
		if m.Level != msg.LogLevelError || m.Message != "boom: pull failed" || m.Service != Service {
			t.Fatalf("streamed line = %+v", m)
		}
	case <-time.After(time.Second):
		t.Fatal("no line streamed")
	}

	cancel()
	cancel() // idempotent
	if _, ok := <-lines; ok {
		t.Fatal("channel not closed by cancel")
	}
}

func TestEntriesAreCapped(t *testing.T) {
	const id = "space-cap"
	Begin(id, "start")
	for i := 0; i < maxEntries+50; i++ {
		Info(id, "line %d", i)
	}
	history, _, cancel := Subscribe(id)
	defer cancel()
	if len(history) != maxEntries {
		t.Fatalf("len(history) = %d, want %d", len(history), maxEntries)
	}
}

// Keep stops an old log nobody watches from being dropped; without it the
// log goes.
func TestKeepHoldsAnOldLog(t *testing.T) {
	const kept, dropped = "space-kept", "space-dropped"
	Begin(kept, "start")
	Begin(dropped, "start")
	mu.Lock()
	old := time.Now().Add(-maxAge - time.Minute)
	logs[kept].updated = old
	logs[dropped].updated = old
	mu.Unlock()

	Keep(kept)
	Keep("space-never-started") // no log: nothing is made
	mu.Lock()
	sweep(time.Now())
	_, keptOk := logs[kept]
	_, droppedOk := logs[dropped]
	_, neverOk := logs["space-never-started"]
	mu.Unlock()
	if !keptOk || droppedOk || neverOk {
		t.Fatalf("after sweep: kept %v, dropped %v, never started %v; want true, false, false", keptOk, droppedOk, neverOk)
	}
}
