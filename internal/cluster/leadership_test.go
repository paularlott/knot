package cluster

import (
	"bufio"
	"bytes"
	"errors"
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
	return sizedServer(t, minSize, 0, clustered)
}

// sizedServer is zoneServer for a zone with an expected number of servers.
func sizedServer(t *testing.T, minSize, expected int, clustered bool) (*Cluster, string) {
	t.Helper()
	localVarCluster(t) // the test's configuration
	if zone := os.Getenv(joinZoneEnv); zone != "" {
		config.GetServerConfig().Zone = zone
	}
	config.GetServerConfig().Cluster.MinClusterSize = minSize
	config.GetServerConfig().Cluster.ExpectedClusterSize = expected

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

// startServer starts a server. Given no peer, it has one that is down.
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

// held is why a lock is refused that something has.
const held = "held"

// refused checks that a server gets no lock on an id, and that it is told why:
// held, or the Why of a service.LocksUnavailableError. Given none, any will do.
func refused(t *testing.T, c *Cluster, id string, why ...string) {
	t.Helper()
	token, err := c.LockResource(id)
	if err == nil {
		t.Errorf("got a lock on %s", id)
		c.UnlockResource(id, token)
		return
	}
	got := held
	var unavailable *service.LocksUnavailableError
	if errors.As(err, &unavailable) {
		got = unavailable.Why
	} else if err != service.ErrLockHeld {
		t.Errorf("no lock on %s: %v", id, err)
	}
	if len(why) > 0 && !slices.Contains(why, got) {
		t.Errorf("no lock on %s: %v; want %q", id, err, why)
	}
}

// lockTurns checks that a lock is had once at a time, and again once released.
func lockTurns(t *testing.T, c *Cluster) {
	t.Helper()
	id := uuid.NewString()
	token := waitLock(t, c, id)
	refused(t, c, id, held)
	c.UnlockResource(id, "another token")
	refused(t, c, id, held)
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
	refused(t, c, "a", service.LocksNoLeader)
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
	refused(t, c, "a", service.LocksNoLeader)
	time.Sleep(5 * time.Second) // past the 3 seconds in which no server leads after its start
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
	refused(t, c, "held", held)
	c.UnlockResource("held", token)
	c.UnlockResource("held", waitLock(t, c, "held"))
}

// A server whose peers are none, or only itself, is a cluster of one.
func TestLeaderWithoutPeers(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	none, _ := zoneServer(t, 1, true)
	itself, addr := zoneServer(t, 1, true)
	for _, s := range []struct {
		c     *Cluster
		peers []string
	}{{none, nil}, {itself, []string{addr}}} {
		if err := s.c.Start(s.peers, "", ""); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.c.Stop)
	}
	for _, c := range []*Cluster{none, itself} {
		waitFor(t, "a leader", c.IsLeader)
		lockTurns(t, c)
		if n := c.gossipCluster.NumAliveNodes(); n != 1 {
			t.Errorf("a cluster of %d servers, want 1", n)
		}
	}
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
	refused(t, leads, "id", held)
	refused(t, follows, "id", held)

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
		var err error
		token, err = c.LockResource(id)
		return err == nil
	})
	return token
}

// locksHere returns how many locks of the pool a server has.
func locksHere(c *Cluster) int {
	c.heldLocksMu.Lock()
	defer c.heldLocksMu.Unlock()
	return len(c.heldLocks)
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
			wg.Go(func() { tokens[i], _ = c.LockResource("id") })
		}
		wg.Wait()
		got = slices.DeleteFunc(tokens, func(token string) bool { return token == "" })
		return len(got) > 0
	})
	if len(got) != 1 {
		t.Fatalf("%d got the lock at once", len(got))
	}
	refused(t, c, "id", held)

	c.UnlockResource("id", got[0])
	token := waitLock(t, c, "id")
	c.UnlockResource("id", got[0]) // released before, and not this lock
	refused(t, c, "id", held)
	if n := locksHere(c); n != 1 {
		t.Errorf("%d locks after a stale unlock, want 1", n)
	}
	c.UnlockResource("id", token)
	c.UnlockResource("id", waitLock(t, c, "id"))
}

// poolToken returns the pool's own token for a lock a server holds.
func poolToken(c *Cluster, token string) lock.Token {
	c.heldLocksMu.Lock()
	defer c.heldLocksMu.Unlock()
	return c.heldLocks[token].Token()
}

// A lock released while the zone has no leader is released once it has one, not
// when it would have expired, and not from under the operation that has it next.
func TestUnlockWithoutLeader(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	d, _ := zoneServer(t, 2, true) // for later: the configuration is set before a server runs
	leads, c, addr := twoServers(t, 2)
	token := waitLock(t, c, "id")
	first := poolToken(c, token)
	leads.Stop()
	waitFor(t, "the zone to have no leader", func() bool { return !c.election.HasLeader() })

	c.UnlockResource("id", token)
	c.UnlockResource("id", token) // which is under way
	if n := locksHere(c); n != 0 {
		t.Errorf("%d locks after the release, want 0", n)
	}
	refused(t, c, "id", service.LocksNoLeader)

	// One waits for the lock as the zone gets a leader again
	resourceLockWait = time.Minute
	next := make(chan string)
	go func() {
		token, _ := c.LockResource("id")
		next <- token
	}()
	startServer(t, d, addr)
	token = <-next
	if token == "" {
		t.Fatal("the lock was not released")
	}
	second := poolToken(c, token)
	if second == first {
		t.Error("the next to have the lock was given the one being released")
	}
	time.Sleep(2 * time.Second) // for another try at the release, made each second at least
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

// A zone of four that needs three has a leader, and gives locks, while three
// are up and not while two are.
func TestLeaderOfThreeInFour(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	servers := make([]*Cluster, 4)
	addrs := make([]string, 4)
	for i := range servers {
		servers[i], addrs[i] = sizedServer(t, 3, 4, true)
	}
	e := servers[0].election
	if e.MinClusterSize() != 3 || e.ExpectedClusterSize() != 4 || e.QuorumSize() != 3 {
		t.Fatalf("the election has min %d, expected %d, quorum %d", e.MinClusterSize(), e.ExpectedClusterSize(), e.QuorumSize())
	}
	leaders := func(of []*Cluster) (n int) {
		for _, c := range of {
			if c.IsLeader() {
				n++
			}
		}
		return n
	}
	see := func(of []*Cluster, alive int) {
		t.Helper()
		waitFor(t, "the servers to see each other", func() bool {
			return !slices.ContainsFunc(of, func(c *Cluster) bool { return c.gossipCluster.NumAliveNodes() != alive })
		})
	}

	startServer(t, servers[0])
	startServer(t, servers[1], addrs[0])
	see(servers[:2], 2)
	time.Sleep(5 * time.Second) // past the wait after a start
	if leaders(servers) != 0 {
		t.Error("two of four have a leader")
	}
	refused(t, servers[0], "id", service.LocksNoLeader)

	startServer(t, servers[2], addrs[0])
	waitFor(t, "three to have a leader", func() bool { return leaders(servers[:3]) == 1 })
	lockTurns(t, servers[1])

	startServer(t, servers[3], addrs[0])
	see(servers, 4)
	// Two leave, the leader last
	slices.SortStableFunc(servers, func(a, b *Cluster) int {
		switch {
		case a.IsLeader():
			return 1
		case b.IsLeader():
			return -1
		}
		return 0
	})
	servers[0].Stop()
	see(servers[1:], 3)
	waitFor(t, "the three left to have a leader", func() bool { return leaders(servers[1:]) == 1 })
	lockTurns(t, servers[1])
	servers[3].Stop()
	time.Sleep(5 * time.Second) // the leader's lease is 3 seconds
	if leaders(servers) != 0 {
		t.Error("the two left have a leader")
	}
	refused(t, servers[1], "id", service.LocksNoLeader)
}

// lostServerEnv has the process be a server that joins the one at the address,
// until it is killed.
const lostServerEnv = "KNOT_TEST_LOST_SERVER"

// While a leader can't know which locks a server had that was lost, no server says
// that something has a lock, or that there is no leader.
func TestLockAfterServerLost(t *testing.T) {
	if addr := os.Getenv(lostServerEnv); addr != "" {
		c, _ := zoneServer(t, 2, true)
		startServer(t, c, addr)
		c.UnlockResource("first", waitLock(t, c, "first"))
		if _, err := os.Stdout.WriteString("\njoined\n"); err != nil {
			t.Fatal(err)
		}
		select {}
	}
	if !ownProcess(t) {
		return
	}
	left, addr := zoneServer(t, 2, true)
	blank, _ := zoneServer(t, 2, true)
	startServer(t, left)

	lost := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	lost.Env = append(os.Environ(), lostServerEnv+"="+addr)
	out, err := lost.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := lost.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lost.Process.Kill(); lost.Wait() })
	for lines := bufio.NewScanner(out); lines.Text() != "joined"; {
		if !lines.Scan() {
			t.Fatal("the server to be lost never joined")
		}
	}
	token := waitLock(t, left, "id")
	lost.Process.Kill()
	// Nothing has this one, though a leader that hasn't noticed yet has it down
	// for the try that no other server could confirm.
	refused(t, left, "new", service.LocksUnknown, service.LocksNoLeader)
	waitFor(t, "the zone to have no leader", func() bool { return !left.election.HasLeader() })
	refused(t, left, "id", service.LocksNoLeader)

	startServer(t, blank, addr)
	waitFor(t, "the two to agree on a leader", func() bool {
		return left.election.HasLeader() && left.election.GetLeaderID() == blank.election.GetLeaderID() && left.IsLeader() != blank.IsLeader()
	})
	for _, c := range []*Cluster{left, blank} {
		refused(t, c, "id", service.LocksRecovering)
		refused(t, c, "another", service.LocksRecovering)
	}
	left.UnlockResource("id", token)
}
