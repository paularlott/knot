package startlog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/agentapi/msg"
)

// server is another server of the zone, with a clock of its own.
type server struct {
	skew    time.Duration
	begun   hlc.Timestamp
	entries []Entry
	down    bool
	asked   int
}

func (s *server) now() hlc.Timestamp {
	time.Sleep(2 * time.Millisecond) // no two lines at once, whatever the clocks
	return hlc.FromTime(time.Now().Add(s.skew))
}

func (s *server) begin(text string) {
	s.begun = s.now()
	s.entries = append(s.entries, Entry{s.begun, &msg.LogMessage{Message: text}})
}

func (s *server) info(text string) {
	s.entries = append(s.entries, Entry{s.now(), &msg.LogMessage{Message: text}})
}

func (s *server) ask(_ context.Context, _ string, after hlc.Timestamp) (*Reply, error) {
	s.asked++
	if s.down {
		return nil, errors.New("down")
	}
	now := s.now()
	r := &Reply{Now: now, Begun: s.begun, Last: now}
	for _, e := range s.entries {
		if e.Stamp > after && (after != 0 || e.Stamp >= s.begun) {
			r.Entries = append(r.Entries, e)
		}
	}
	return r, nil
}

func follow(t *testing.T, spaceId string, servers map[string]*server) *Follower {
	t.Helper()
	SetZone(func() map[string]Ask {
		asks := map[string]Ask{}
		for id, s := range servers {
			asks[id] = s.ask
		}
		return asks
	})
	t.Cleanup(func() { SetZone(nil) })
	return FollowZone(spaceId)
}

func (f *Follower) expect(t *testing.T, want ...string) {
	t.Helper()
	var got []string
	for _, m := range f.Next() {
		got = append(got, m.Message)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestNoFollowerOutsideACluster(t *testing.T) {
	if FollowZone("space") != nil {
		t.Fatal("a follower with no zone")
	}
}

// The latest start is the one shown, wherever it was and whatever the servers'
// clocks say, with what another server wrote about it in its place.
func TestFollowLatestStart(t *testing.T) {
	for _, skew := range []time.Duration{0, -time.Hour, time.Hour} {
		t.Run(skew.String(), func(t *testing.T) {
			old, on := &server{}, &server{skew: skew}
			old.begin("old start")
			old.info("old failure")
			on.begin("start")
			on.info("refused")
			old.info("the pool gives up")
			servers := map[string]*server{"old": old, "on": on}
			f := follow(t, "space", servers)
			f.expect(t, "start", "refused", "the pool gives up")
			f.expect(t)

			// Another start, moved back, and one more before the next look
			old.begin("second")
			old.info("failed")
			on.begin("third")
			f.expect(t, "second", "failed", "third")
			on.info("up")
			f.expect(t, "up")

			follow(t, "space", servers).expect(t, "third", "up")
		})
	}
}

// A server that doesn't answer holds back only its own lines, is left alone
// for a while, and none of its lines are lost or come twice.
func TestFollowServerNotAnswering(t *testing.T) {
	a, b := &server{}, &server{}
	b.begin("stale")
	a.begin("start")
	b.down = true
	f := follow(t, "space", map[string]*server{"a": a, "b": b})
	f.expect(t, "start")
	b.down = false
	f.expect(t)
	if b.asked != 1 {
		t.Fatalf("asked %d times at once", b.asked)
	}
	clear(f.retry)
	f.expect(t) // not what is stale

	b.begin("moved")
	b.down = true
	f.expect(t)
	b.info("up")
	b.down = false
	clear(f.retry)
	f.expect(t, "moved", "up")
}

// This server's own logs, over a new start, trimming and lines of one instant.
func TestSince(t *testing.T) {
	id := uuid.NewString()
	texts := func(r *Reply) (texts []string) {
		for _, e := range r.Entries {
			texts = append(texts, e.Log.Message)
		}
		return texts
	}
	first, _ := Since(id, 0)
	if first.Begun != 0 || len(first.Entries) != 0 || logs[id] != nil {
		t.Fatalf("asking made a log: begun %d, %d lines", first.Begun, len(first.Entries))
	}

	Begin(id, "one")
	Info(id, "failed")
	Begin(id, "two")
	if r, _ := Since(id, first.Last); !slices.Equal(texts(r), []string{"one", "failed", "two"}) {
		t.Errorf("a watcher got %q", texts(r))
	}
	r, _ := Since(id, 0)
	if !slices.Equal(texts(r), []string{"two"}) {
		t.Errorf("a new watcher got %q", texts(r))
	}

	var got []string
	for i := range maxEntries + 50 {
		Info(id, "line %d", i)
		if i%7 == 0 {
			r, _ = Since(id, r.Last)
			got = append(got, texts(r)...)
		}
	}
	r, _ = Since(id, r.Last)
	got = append(got, texts(r)...)
	if len(got) != maxEntries+50 {
		t.Fatalf("got %d lines, want %d", len(got), maxEntries+50)
	}
	for i, text := range got {
		if text != fmt.Sprintf("line %d", i) {
			t.Fatalf("line %d is %q", i, text)
		}
	}
	if all, _ := Since(id, 0); len(all.Entries) != maxEntries {
		t.Errorf("history of %d lines, want %d", len(all.Entries), maxEntries)
	}
}

func TestSinceBoundsReply(t *testing.T) {
	id := uuid.NewString()
	Begin(id, "start")
	Info(id, "%s", strings.Repeat("x", maxReplyText+1))
	Info(id, "end")
	var sizes []int
	for after := hlc.Timestamp(0); len(sizes) < 3; {
		r, _ := Since(id, after)
		if len(r.Entries) != 1 {
			t.Fatalf("%d lines in a reply, want 1", len(r.Entries))
		}
		sizes = append(sizes, len(r.Entries[0].Log.Message))
		after = r.Last
	}
	if sizes[0] != 5 || sizes[1] > maxReplyText+100 || sizes[2] != 3 {
		t.Errorf("sizes %v", sizes)
	}
}

// Asking doesn't keep a log that is due to be dropped.
func TestSinceDoesNotKeep(t *testing.T) {
	id := uuid.NewString()
	Begin(id, "start")
	mu.Lock()
	logs[id].updated = time.Now().Add(-maxAge - time.Minute)
	mu.Unlock()
	if r, old := Since(id, 0); !old || len(r.Entries) != 1 {
		t.Errorf("old %v, %d lines; want true, 1", old, len(r.Entries))
	}
	mu.Lock()
	defer mu.Unlock()
	sweep(time.Now())
	if logs[id] != nil {
		t.Error("kept")
	}
}
