package cluster

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/paularlott/gossip"
)

func TestWaitSpacesSyncedAlone(t *testing.T) {
	if !(&Cluster{}).WaitSpacesSynced(context.Background()) {
		t.Fatal("a server on its own must not wait")
	}
}

func TestWaitSynced(t *testing.T) {
	a := &gossip.Node{ID: gossip.NodeID{1}}
	b := &gossip.Node{ID: gossip.NodeID{2}}
	down := errors.New("no answer")

	run := func(alone, limit time.Duration, others func(look int) []*gossip.Node, syncWith func(*gossip.Node) error) (bool, map[gossip.NodeID]int, time.Duration) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		look, asked, began := 0, map[gossip.NodeID]int{}, time.Now()
		ok := waitSynced(ctx, time.Millisecond, alone, limit, func() []*gossip.Node { look++; return others(look) }, func(n *gossip.Node) error {
			asked[n.ID]++
			return syncWith(n)
		})
		return ok, asked, time.Since(began)
	}
	const short, long = 50 * time.Millisecond, 200 * time.Millisecond
	both := func(int) []*gossip.Node { return []*gossip.Node{a, b} }
	none := func(int) []*gossip.Node { return nil }
	answers := func(*gossip.Node) error { return nil }

	if ok, asked, _ := run(long, long, both, answers); !ok || asked[a.ID] != 1 || asked[b.ID] != 1 {
		t.Errorf("all answer: %v, asked %v", ok, asked)
	}
	if ok, _, took := run(short, time.Minute, none, answers); ok || took < short || took > 30*time.Second {
		t.Errorf("nobody known: synced %v after %s", ok, took)
	}
	if ok, _, took := run(long, long, none, answers); ok || took < long || took > 30*time.Second {
		t.Errorf("nobody answers: synced %v after %s", ok, took)
	}
	if ok, _, took := run(short, long, both, func(*gossip.Node) error { return down }); ok || took < long || took > 30*time.Second {
		t.Errorf("known, but nobody answers: synced %v after %s", ok, took)
	}
	if ok, asked, _ := run(long, long, both, func(n *gossip.Node) error {
		if n == b {
			return down
		}
		return nil
	}); !ok || asked[a.ID] != 1 || asked[b.ID] != spaceSyncRounds {
		t.Errorf("one answers: %v, asked %v", ok, asked)
	}
	if ok, _, _ := run(time.Minute, time.Minute, func(look int) []*gossip.Node {
		if look < 5 {
			return nil
		}
		return both(look)
	}, answers); !ok {
		t.Error("servers that come up later are not synced with")
	}

	ctx, cancel := context.WithTimeout(context.Background(), short)
	defer cancel()
	began := time.Now()
	if waitSynced(ctx, time.Millisecond, time.Minute, time.Minute, func() []*gossip.Node { return nil }, answers); time.Since(began) > 30*time.Second {
		t.Error("goes on after the server is stopped")
	}
}

func TestHasOtherPeers(t *testing.T) {
	for _, tc := range []struct {
		self  string
		peers []string
		want  bool
	}{
		{"10.0.0.1:3201", nil, false},
		{"10.0.0.1:3201", []string{"10.0.0.1:3201"}, false},
		{"10.0.0.1:3201", []string{"10.0.0.1:3201", "10.0.0.2:3201"}, true},
		{"https://a.test/cluster", []string{"https://a.test"}, false},
		{"https://a.test/cluster", []string{"https://a.test/cluster", "https://b.test/cluster"}, true},
		{"https://a.test:1/cluster", []string{"https://a.test:2/cluster"}, true},
		{"https://10.0.0.1:1/cluster", []string{"10.0.0.1:1"}, true}, // not a URL: an error, not itself
	} {
		if got := hasOtherPeers(tc.peers, tc.self); got != tc.want {
			t.Errorf("%s with peers %v: %v", tc.self, tc.peers, got)
		}
	}
}
