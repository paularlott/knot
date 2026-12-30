package cluster

import (
	"bufio"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/service"
)

// For TestServerToKill: the address of the server that it joins, and its zone.
const joinEnv, joinZoneEnv = "KNOT_TEST_JOIN", "KNOT_TEST_JOIN_ZONE"

// TestServerToKill is not a test: it is the server that otherServer starts.
func TestServerToKill(t *testing.T) {
	addr := os.Getenv(joinEnv)
	if addr == "" {
		t.Skip("run by other tests")
	}
	c, _ := zoneServer(t, 1, true)
	c.gossipCluster.LocalMetadata().SetString("hostname", "gone")
	startServer(t, c, addr)
	os.Stdout.WriteString("server " + serverId(c) + "\n")
	select {}
}

func observedState(c *Cluster, id string) gossip.NodeState {
	if n := c.GetNodeByIDString(id); n != nil && n.Metadata.GetString("zone") != "" {
		return n.GetObservedState()
	}
	return gossip.NodeUnknown
}

// otherServer starts a server that joins c, and returns its ID and what kills it without a
// word.
func otherServer(t *testing.T, c *Cluster, addr, zone string) (string, func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestServerToKill$")
	cmd.Env = append(os.Environ(), joinEnv+"="+addr, joinZoneEnv+"="+zone)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	id := ""
	for lines := bufio.NewScanner(out); id == "" && lines.Scan(); {
		id, _ = strings.CutPrefix(lines.Text(), "server ")
		if uuid.Validate(id) != nil {
			id = ""
		}
	}
	waitFor(t, "the other server to join", func() bool { return observedState(c, id) == gossip.NodeAlive })
	return id, func() {
		cmd.Process.Kill()
		waitFor(t, "the other server to be dead", func() bool { return observedState(c, id) == gossip.NodeDead || c.GetNodeByIDString(id) == nil })
	}
}

// killedServer returns a server and the ID of another that was in its zone, and went without
// a word. The first is given to whileUp before that.
func killedServer(t *testing.T, whileUp ...func(*Cluster, *gossip.Node)) (*Cluster, string) {
	t.Helper()
	stays, addr := zoneServer(t, 1, true)
	startServer(t, stays)
	id, kill := otherServer(t, stays, addr, "here")
	if err := stays.ForgetServer(id); err != service.ErrServerNotOffline {
		t.Errorf("forget a server that is alive: %v", err)
	}
	for _, f := range whileUp {
		f(stays, stays.GetNodeByIDString(id))
	}
	kill()
	return stays, id
}

// The number of servers that a zone's majority is of goes down with a forgotten server only
// if it was in that number. Too low, both halves of a zone that is split could elect a leader.
func TestForgetServerMajority(t *testing.T) {
	counted := func(t *testing.T, c *Cluster, want int) {
		t.Helper()
		waitFor(t, "the zone's servers to be counted", func() bool { return c.election.BaselineSize() == want })
	}
	forget := func(t *testing.T, c *Cluster, id string, want int) {
		t.Helper()
		if err := c.ForgetServer(id); err != nil {
			t.Fatal(err)
		}
		if got := c.election.BaselineSize(); got != want {
			t.Errorf("a majority of %d servers, want of %d", got, want)
		}
		members, _, _ := c.election.Members()
		if c.GetNodeByIDString(id) != nil || slices.Contains(members, gossip.NodeID(uuid.MustParse(id))) {
			t.Error("not forgotten")
		}
	}
	for name, test := range map[string]func(*testing.T, *Cluster, string){
		"one of the zone": func(t *testing.T, c *Cluster, addr string) {
			otherServer(t, c, addr, "here")
			id, kill := otherServer(t, c, addr, "here")
			counted(t, c, 3)
			kill()
			forget(t, c, id, 2)
		},
		"one of another zone": func(t *testing.T, c *Cluster, addr string) {
			otherServer(t, c, addr, "here")
			id, kill := otherServer(t, c, addr, "there")
			counted(t, c, 2)
			kill()
			forget(t, c, id, 2)
		},
		"two of the zone, lost more than an hour ago": func(t *testing.T, c *Cluster, addr string) {
			first, killFirst := otherServer(t, c, addr, "here")
			second, killSecond := otherServer(t, c, addr, "here")
			counted(t, c, 3)
			killFirst()
			killSecond()
			for _, id := range []string{first, second} {
				c.gossipCluster.ForgetNode(gossip.NodeID(uuid.MustParse(id))) // as then
			}
			counted(t, c, 3)
			forget(t, c, first, 2)
			forget(t, c, second, 1)
		},
		"one that was replaced": func(t *testing.T, c *Cluster, addr string) {
			id, kill := otherServer(t, c, addr, "here")
			counted(t, c, 2)
			kill()
			otherServer(t, c, addr, "here")
			waitFor(t, "the new server to be counted", func() bool { ids, _, _ := c.election.Members(); return len(ids) == 3 })
			forget(t, c, id, 2)
		},
	} {
		t.Run(name, func(t *testing.T) {
			if !ownProcess(t) {
				return
			}
			c, addr := zoneServer(t, 1, true)
			startServer(t, c)
			test(t, c, addr)
		})
	}
}

// A lost server is still counted, and shown, after it has gone from the node list, and not
// any more once it is forgotten.
func TestForgetServer(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	stays, id := killedServer(t)
	if zone := config.GetServerConfig().Zone; zone != "here" {
		t.Fatal(zone)
	}
	for what, tt := range map[string]struct {
		id   string
		want error
	}{
		"itself":         {serverId(stays), service.ErrServerNotOffline},
		"one never seen": {uuid.NewString(), service.ErrServerUnknown},
		"no id":          {"x", service.ErrServerUnknown},
	} {
		if err := stays.ForgetServer(tt.id); err != tt.want {
			t.Errorf("forget %s: %v, want %v", what, err, tt.want)
		}
	}
	if lost := stays.LostServers(); len(lost) != 0 {
		t.Errorf("%v is lost and still in the node list", lost)
	}

	// As after an hour.
	stays.gossipCluster.ForgetNode(gossip.NodeID(uuid.MustParse(id)))
	if lost := stays.LostServers(); len(lost) != 1 || lost[0] != (service.LostServer{Id: id, Hostname: "gone"}) {
		t.Fatalf("lost servers %+v, want %s with its name", lost, id)
	}
	if err := stays.ForgetServer(id); err != nil {
		t.Error(err)
	}
	if lost := stays.LostServers(); len(lost) != 0 {
		t.Errorf("%v is still counted", lost)
	}
	if err := stays.ForgetServer(id); err != service.ErrServerUnknown {
		t.Errorf("forget it again: %v", err)
	}
}

// One in the node list is dropped from there too.
func TestForgetServerStillListed(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	stays, id := killedServer(t)
	if err := stays.ForgetServer(id); err != nil {
		t.Fatal(err)
	}
	if n, lost := stays.GetNodeByIDString(id), stays.LostServers(); n != nil || len(lost) != 0 {
		t.Errorf("still there: %v, %v", n, lost)
	}
}

// A server that was cut off is told what was forgotten before it sees that the server is dead.
func TestForgetServerToldEarly(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	stays, id := killedServer(t, func(c *Cluster, n *gossip.Node) {
		c.serverForgotten(serverForget{Id: n.ID, At: hlc.Now()})
		if c.GetNodeByIDString(n.ID.String()) == nil {
			t.Error("forgot a server that is alive")
		}
	})
	waitFor(t, "it to be forgotten", func() bool {
		return stays.GetNodeByIDString(id) == nil && len(stays.LostServers()) == 0
	})
}

// A forgotten server that came back counts, also when another server passes on the old news,
// until someone has it forgotten again.
func TestForgetServerThatCameBack(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	old := serverForget{At: hlc.Now()}
	stays, id := killedServer(t, func(c *Cluster, n *gossip.Node) {
		old.Id = n.ID
		c.serverForgotten(old)
		c.forgottenStateChange(n, gossip.NodeDead) // to alive
		c.serverForgotten(old)
	})
	time.Sleep(500 * time.Millisecond)
	stays.serverForgotten(old)
	if stays.GetNodeByIDString(id) == nil {
		t.Fatal("forgotten on old news")
	}
	if err := stays.ForgetServer(id); err != nil {
		t.Fatal(err)
	}
	if stays.GetNodeByIDString(id) != nil || len(stays.LostServers()) != 0 {
		t.Error("not forgotten again")
	}
}

// It is forgotten again after it came back, also on a server whose clock is behind that of
// the one it was forgotten on before.
func TestForgetServerAgainClockBehind(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	stays, id := killedServer(t, func(c *Cluster, n *gossip.Node) {
		c.serverForgotten(serverForget{Id: n.ID, At: hlc.FromTime(time.Now().Add(time.Hour))})
		c.forgottenStateChange(n, gossip.NodeDead) // to alive
	})
	if err := stays.ForgetServer(id); err != nil {
		t.Fatal(err)
	}
	if stays.GetNodeByIDString(id) != nil || len(stays.LostServers()) != 0 {
		t.Error("said to be forgotten, and isn't")
	}
}

// A server that has restarted doesn't know that a forgotten one came back since. When that
// is alive as the old news comes, and then goes, it is not forgotten.
func TestForgetServerOldNewsAfterRestart(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	old := serverForget{At: hlc.FromTime(time.Now().Add(-time.Hour))}
	stays, id := killedServer(t, func(c *Cluster, n *gossip.Node) {
		old.Id = n.ID
		c.serverForgotten(old)
	})
	time.Sleep(500 * time.Millisecond)
	if stays.GetNodeByIDString(id) == nil {
		t.Error("forgotten on old news")
	}
}
