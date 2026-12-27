package cluster

import (
	"net"
	"net/http"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// ownProcess reports whether the test has a process to itself, and if not runs
// it in one: NewCluster leaves goroutines that go on reading the configuration,
// which the package's other tests replace.
func ownProcess(t *testing.T) bool {
	t.Helper()
	const env = "KNOT_TEST_OWN_PROCESS"
	if os.Getenv(env) != "" {
		return true
	}
	t.Parallel()
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), env+"=1", "PATH=/usr/bin:/bin") // which has no container runtime to look for
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
	return false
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
	for end := time.Now().Add(20 * time.Second); !cond(); time.Sleep(20 * time.Millisecond) {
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
	token := c.LockResource(id)
	if token == "" {
		t.Fatal("no lock")
	}
	refused(t, c, id)
	c.UnlockResource(id, "another token")
	refused(t, c, id)
	c.UnlockResource(id, token)
	if token = c.LockResource(id); token == "" {
		t.Fatal("no lock once it was released")
	}
	c.UnlockResource(id, token)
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
	token := c.LockResource("held")
	if token == "" {
		t.Fatal("no lock")
	}
	for end := time.Now().Add(4 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if !c.IsLeader() {
			t.Fatal("no longer leader")
		}
	}
	refused(t, c, "held")
	c.UnlockResource("held", token)
	if token = c.LockResource("held"); token == "" {
		t.Error("the lock was not released")
	}
	c.UnlockResource("held", token)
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

// A lock is held against the zone's other server, and is released by the one
// that has it though the leader that granted it is gone.
func TestLockAcrossLeadershipChange(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	a, addr := zoneServer(t, 1, true)
	b, _ := zoneServer(t, 1, true)
	startServer(t, a)
	startServer(t, b, addr)
	waitFor(t, "the two to agree on a leader", func() bool {
		return a.gossipCluster.NumAliveNodes() == 2 && b.gossipCluster.NumAliveNodes() == 2 &&
			a.election.HasLeader() && a.election.GetLeaderID() == b.election.GetLeaderID() && a.IsLeader() != b.IsLeader()
	})
	leads, follows := a, b
	if b.IsLeader() {
		leads, follows = b, a
	}

	token := ""
	waitFor(t, "a lock from the leader", func() bool {
		token = follows.LockResource("id")
		return token != ""
	})
	refused(t, leads, "id")
	refused(t, follows, "id")

	leads.Stop()
	waitFor(t, "the other to lead", follows.IsLeader)
	refused(t, follows, "id")
	follows.UnlockResource("id", token)
	if held, _, _, _, err := follows.lockPool.Query("id"); held || err != nil {
		t.Errorf("held %v, %v once released", held, err)
	}
	if token = follows.LockResource("id"); token == "" {
		t.Error("no lock once it was released")
	}
	follows.UnlockResource("id", token)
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
