package cluster

import (
	"bufio"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/service"
)

const joinEnv = "KNOT_TEST_JOIN" // the address of the server that TestServerToKill joins

// TestServerToKill is not a test: it is the server that killedServer kills.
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

// killedServer returns a server and the ID of another that was in its zone, and went without
// a word. The first is given to whileUp before that.
func killedServer(t *testing.T, whileUp ...func(*Cluster, *gossip.Node)) (*Cluster, string) {
	t.Helper()
	stays, addr := zoneServer(t, 1, true)
	startServer(t, stays)
	cmd := exec.Command(os.Args[0], "-test.run=^TestServerToKill$")
	cmd.Env = append(os.Environ(), joinEnv+"="+addr)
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
	state := func() gossip.NodeState {
		if n := stays.GetNodeByIDString(id); n != nil && n.Metadata.GetString("zone") != "" {
			return n.GetObservedState()
		}
		return gossip.NodeUnknown
	}
	waitFor(t, "the other server to join", func() bool { return state() == gossip.NodeAlive })
	if err := stays.ForgetServer(id); err != service.ErrServerNotOffline {
		t.Errorf("forget a server that is alive: %v", err)
	}
	for _, f := range whileUp {
		f(stays, stays.GetNodeByIDString(id))
	}
	cmd.Process.Kill()
	waitFor(t, "the other server to be dead", func() bool { return state() == gossip.NodeDead || stays.GetNodeByIDString(id) == nil })
	return stays, id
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
