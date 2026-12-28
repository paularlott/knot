package cluster

import (
	"bytes"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip/lock"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// ownProcessEnv is set in a process that ownProcess has started.
const ownProcessEnv = "KNOT_TEST_OWN_PROCESS"

// ownProcess reports whether the test has a process to itself, and if not runs
// it in one: NewCluster leaves goroutines that go on reading the configuration,
// which the package's other tests replace.
func ownProcess(t *testing.T) bool {
	t.Helper()
	if os.Getenv(ownProcessEnv) != "" {
		return true
	}
	t.Parallel()
	for try := 1; ; try++ {
		cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
		cmd.Env = append(os.Environ(), ownProcessEnv+"=1", "PATH=/usr/bin:/bin") // which has no container runtime to look for
		out, err := cmd.CombinedOutput()
		if err == nil {
			return false
		}
		// Another program can take a server's port before the server does
		if try == 3 || !bytes.Contains(out, []byte("address already in use")) {
			t.Errorf("%v\n%s", err, out)
			return false
		}
	}
}

// zoneServer returns a server of the zone "here", not started, and its cluster
// address. Without clustered it has none, as a leaf node.
func zoneServer(t *testing.T, minSize int, clustered bool) (*Cluster, string) {
	t.Helper()
	localVarCluster(t) // the test's configuration
	config.GetServerConfig().Cluster.MinClusterSize = minSize

	prev := resourceLockWait
	resourceLockWait = 500 * time.Millisecond
	t.Cleanup(func() { resourceLockWait = prev })

	addr := ""
	if clustered {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr = l.Addr().String()
		l.Close()
	}
	if err := database.GetInstance().SaveCfgValue(&model.CfgValue{Name: "node_id", Value: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	c := NewCluster("0123456789abcdef0123456789abcdef", addr, addr, http.NewServeMux(), false, false, true)
	return c, addr
}

// startServer starts a server, which has to be given a peer: without one it is
// a server that is down.
func startServer(t *testing.T, c *Cluster, peers ...string) {
	t.Helper()
	if len(peers) == 0 {
		peers = []string{"127.0.0.1:1"}
	}
	if err := c.Start(peers, "", ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Stop)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(time.Minute); !cond(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timed out waiting for " + what)
		}
	}
}

// refused checks that a server gets no lock on an id.
func refused(t *testing.T, c *Cluster, id string) {
	t.Helper()
	if token := c.LockResource(id); token != "" {
		t.Errorf("got a lock on %s", id)
		c.UnlockResource(id, token)
	}
}

// lockTurns checks that a lock is had once at a time, and again once released.
func lockTurns(t *testing.T, c *Cluster) {
	t.Helper()
	id := uuid.NewString()
	token := waitLock(t, c, id)
	refused(t, c, id)
	c.UnlockResource(id, "another token")
	refused(t, c, id)
	c.UnlockResource(id, token)
	c.UnlockResource(id, waitLock(t, c, id))
}

func TestLeaderNotBeforeStart(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	c, _ := zoneServer(t, 1, true)
	if c.IsLeader() {
		t.Error("leader before the cluster has started")
	}
	refused(t, c, "a")
}

func TestLeaderAloneBelowMinSize(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	c, _ := zoneServer(t, 3, true)
	startServer(t, c)
	if c.IsLeader() {
		t.Error("leader without the servers it needs")
	}
	refused(t, c, "a")
	time.Sleep(1500 * time.Millisecond) // past the election's next check
	if c.IsLeader() {
		t.Error("leader after a while without the servers it needs")
	}
}

func TestLeaderAlone(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	c, _ := zoneServer(t, 1, true)
	startServer(t, c)
	waitFor(t, "a leader", c.IsLeader)
	lockTurns(t, c)

	// It still leads, and holds what it held, with no one to answer it for
	// longer than a leader is believed without a sign of life.
	token := waitLock(t, c, "held")
	for end := time.Now().Add(4 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if !c.IsLeader() {
			t.Fatal("no longer leader")
		}
	}
	refused(t, c, "held")
	c.UnlockResource("held", token)
	c.UnlockResource("held", waitLock(t, c, "held"))
}

func TestLeaderWithoutClustering(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	c, _ := zoneServer(t, 3, false)
	if !c.IsLeader() {
		t.Error("not leader")
	}
	lockTurns(t, c)
}

// twoServers starts a zone's two servers, and returns the one that leads, the
// other, and the other's cluster address.
func twoServers(t *testing.T, minSize int) (leads, follows *Cluster, addr string) {
	t.Helper()
	a, addrA := zoneServer(t, minSize, true)
	b, addrB := zoneServer(t, minSize, true)
	startServer(t, a)
	startServer(t, b, addrA)
	waitFor(t, "the two to agree on a leader", func() bool {
		return a.gossipCluster.NumAliveNodes() == 2 && b.gossipCluster.NumAliveNodes() == 2 &&
			a.election.HasLeader() && a.election.GetLeaderID() == b.election.GetLeaderID() && a.IsLeader() != b.IsLeader()
	})
	if b.IsLeader() {
		return b, a, addrA
	}
	return a, b, addrB
}

// A lock is held against the zone's other server, and is released by the one
// that has it though the leader that granted it is gone.
func TestLockAcrossLeadershipChange(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	leads, follows, _ := twoServers(t, 1)

	token := waitLock(t, follows, "id")
	refused(t, leads, "id")
	refused(t, follows, "id")

	leads.Stop()
	waitFor(t, "the other to lead", follows.IsLeader)
	refused(t, follows, "id")
	follows.UnlockResource("id", token)
	waitFor(t, "the lock to be released", func() bool {
		held, _, _, _, err := follows.lockPool.Query("id")
		return !held && err == nil
	})
	follows.UnlockResource("id", waitLock(t, follows, "id"))
}

// An event from before the cluster has started waits for this server to lead.
func TestEventBeforeStartIsDelivered(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	c, _ := zoneServer(t, 1, true)
	prev := service.GetTransport()
	service.SetTransport(c)
	t.Cleanup(func() { service.SetTransport(prev) })
	status := func(id string) string {
		for _, e := range service.GetEventDispatcher().GetEntriesForGossip() {
			if e.EventId == id {
				return e.Status
			}
		}
		return ""
	}

	id := uuid.NewString()
	service.GetEventDispatcher().Dispatch(&service.EventEnvelope{EventId: id, EventType: "space.stopped"})
	if got := status(id); got != "pending" {
		t.Fatalf("event is %q before the start, want pending", got)
	}
	startServer(t, c)
	waitFor(t, "the event to be delivered", func() bool { return status(id) == "done" })
}

// waitLock waits for a server to get a lock on an id, however slow the machine.
func waitLock(t *testing.T, c *Cluster, id string) string {
	t.Helper()
	token := ""
	waitFor(t, "a lock on "+id, func() bool {
		token = c.LockResource(id)
		return token != ""
	})
	return token
}

// lockedHere reports whether a server's local lock on an id is held, and how
// many locks of the pool the server has.
func lockedHere(c *Cluster, id string) (bool, int) {
	c.resourceLocksMux.Lock()
	rl := c.resourceLocks[id]
	held := rl != nil && !rl.IsDeleted && rl.ExpiresAfter.After(time.Now())
	c.resourceLocksMux.Unlock()
	c.heldLocksMu.Lock()
	defer c.heldLocksMu.Unlock()
	return held, len(c.heldLocks)
}

// Of the operations on one server that want a lock at once, one gets it.
func TestLockOnceOnOneServer(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	c, _ := zoneServer(t, 1, true)
	startServer(t, c)
	c.UnlockResource("first", waitLock(t, c, "first")) // it gives locks from here on

	var got []string
	waitFor(t, "one of them to get the lock", func() bool { // none may, if all are held up
		tokens := make([]string, 8)
		var wg sync.WaitGroup
		for i := range tokens {
			wg.Go(func() { tokens[i] = c.LockResource("id") })
		}
		wg.Wait()
		got = slices.DeleteFunc(tokens, func(token string) bool { return token == "" })
		return len(got) > 0
	})
	if len(got) != 1 {
		t.Fatalf("%d got the lock at once", len(got))
	}
	refused(t, c, "id")

	c.UnlockResource("id", got[0])
	token := waitLock(t, c, "id")
	c.UnlockResource("id", got[0]) // released before, and not this lock
	refused(t, c, "id")
	if held, pool := lockedHere(c, "id"); !held || pool != 1 {
		t.Errorf("after a stale unlock: held here %v, %d of the pool's", held, pool)
	}
	c.UnlockResource("id", token)
	c.UnlockResource("id", waitLock(t, c, "id"))
}

// A lock the zone doesn't give is not left held on this server.
func TestLockNotGivenLeavesNothing(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	c, _ := zoneServer(t, 3, true)
	startServer(t, c)
	refused(t, c, "id")
	if held, pool := lockedHere(c, "id"); held || pool != 0 {
		t.Errorf("held here %v, %d of the pool's", held, pool)
	}
}

// Nor is one that the zone can't be told is released.
func TestUnlockWithoutThePool(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	c, _ := zoneServer(t, 1, true)
	startServer(t, c)
	token := waitLock(t, c, "id")
	if held, pool := lockedHere(c, "id"); !held || pool != 1 {
		t.Fatalf("locked: held here %v, %d of the pool's", held, pool)
	}
	c.heldLocksMu.Lock()
	lk := *c.heldLocks[token] // a copy, as a lock is released once
	c.heldLocksMu.Unlock()
	c.lockPool.Close()
	if lk.Release() == nil {
		t.Fatal("the pool still takes a release")
	}
	c.UnlockResource("id", token)
	if held, pool := lockedHere(c, "id"); held || pool != 0 {
		t.Errorf("held here %v, %d of the pool's", held, pool)
	}
}

// poolToken returns the pool's own token for a lock a server holds.
func poolToken(c *Cluster, token string) lock.Token {
	c.heldLocksMu.Lock()
	defer c.heldLocksMu.Unlock()
	return c.heldLocks[token].Token()
}

// A lock released while the zone has no leader is released once it has one,
// and not from under the operation that has it next.
func TestUnlockWithoutLeader(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	prev := resourceUnlockWait
	t.Cleanup(func() { resourceUnlockWait = prev })

	leads, c, addr := twoServers(t, 2)
	token, given := waitLock(t, c, "id"), waitLock(t, c, "given up")
	first := poolToken(c, token)
	leads.Stop()
	waitFor(t, "the zone to have no leader", func() bool { return !c.election.HasLeader() })

	resourceUnlockWait = 300 * time.Millisecond
	c.UnlockResource("given up", given)
	waitFor(t, "the release to be given up", func() bool {
		held, _ := lockedHere(c, "given up")
		return !held
	})

	resourceUnlockWait = 10 * time.Minute // longer than the test may take
	c.UnlockResource("id", token)
	c.UnlockResource("id", token) // which is under way
	if held, pool := lockedHere(c, "id"); !held || pool != 0 {
		t.Fatalf("released without a leader: held here %v, %d of the pool's", held, pool)
	}
	refused(t, c, "id")

	// One waits for the lock as the zone gets a leader again
	d, _ := zoneServer(t, 2, true)
	resourceLockWait = time.Minute
	next := make(chan string)
	go func() { next <- c.LockResource("id") }()
	startServer(t, d, addr)
	token = <-next
	if token == "" {
		t.Fatal("the lock was not released")
	}
	second := poolToken(c, token)
	if second == first {
		t.Error("the next to have the lock was given the one being released")
	}
	time.Sleep(10 * resourceLockRetry) // for another try at the release
	waitFor(t, "the leader to say who has the lock", func() bool {
		held, _, now, _, err := c.lockPool.Query("id")
		if err == nil && (!held || now != second) {
			t.Fatalf("the next to have the lock lost it: held %v", held)
		}
		return err == nil
	})
	c.UnlockResource("id", token)
	waitFor(t, "the lock to be released", func() bool {
		held, _, _, _, err := c.lockPool.Query("id")
		return !held && err == nil
	})
}
