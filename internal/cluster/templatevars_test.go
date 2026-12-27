package cluster

import (
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip"
	"github.com/paularlott/gossip/codec/shamaton"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

func localVarCluster(t *testing.T) *Cluster {
	t.Helper()
	c := responsesCluster(t)
	config.GetServerConfig().Zone = "here"
	// The database, shared by the package's tests, has protected variables
	config.GetServerConfig().EncryptionKey = "0123456789abcdef0123456789abcdef"
	return c
}

func localVar(value string, at hlc.Timestamp) *model.TemplateVar {
	return &model.TemplateVar{Id: "0197-id", Name: "thevar", Value: value, Zones: []string{}, Local: true, UpdatedAt: at}
}

// changed returns a copy of a variable with a change made to it.
func changed(v *model.TemplateVar, change func(*model.TemplateVar)) *model.TemplateVar {
	copied := *v
	change(&copied)
	return &copied
}

func removed(v *model.TemplateVar) *model.TemplateVar {
	return changed(v, func(v *model.TemplateVar) { v.IsDeleted = true })
}

func everywhere(v *model.TemplateVar) *model.TemplateVar {
	return changed(v, func(v *model.TemplateVar) { v.Local = false })
}

// withheld is what a server in another zone is sent, and so holds, of v.
func withheld(v *model.TemplateVar) *model.TemplateVar {
	return templateVarsBetween(zoneSender("elsewhere"), []*model.TemplateVar{v})[0]
}

func describeVar(v *model.TemplateVar) string {
	return fmt.Sprintf("%s=%q local %v deleted %v at %d", v.Name, v.Value, v.Local, v.IsDeleted, v.UpdatedAt)
}

// receiveVar delivers a variable from a server through the gossip handler and
// waits for it to be merged.
func receiveVar(t *testing.T, c *Cluster, sender *gossip.Node, v *model.TemplateVar) {
	t.Helper()
	// Merged with it, and new each time, so there once the merge is over
	marker := &model.TemplateVar{Id: uuid.NewString(), Name: "marker", UpdatedAt: hlc.Now()}
	if err := c.handleTemplateVarGossip(sender, packetFor(t, TemplateVarGossipMsg, []*model.TemplateVar{v, marker})); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, err := database.GetInstance().GetTemplateVar(marker.Id); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("never merged")
		}
	}
}

func TestLocalVarMerge(t *testing.T) {
	localVarCluster(t) // for the zone
	t1, t2 := hlc.Now(), hlc.Now()
	v1, v2 := localVar("one", t1), localVar("two", t2)
	mate, other := zoneSender("here"), zoneSender("elsewhere")
	noZone := gossip.NewTestNode(gossip.NodeID(uuid.New()), "", nil)

	for name, test := range map[string]struct {
		stored, received *model.TemplateVar
		from             *gossip.Node
		want             *model.TemplateVar
	}{
		"the live copy replaces a withheld one of the same time": {withheld(v1), v1, mate, v1},
		"a withheld copy of the same time doesn't replace it":    {v1, withheld(v1), mate, v1},
		"nor does a deleted one":                                 {v1, removed(v1), mate, v1},
		"a newer live copy":                                      {v1, v2, mate, v2},
		"an older live copy":                                     {v2, v1, mate, v2},
		"a newer withheld copy from another zone":                {v1, withheld(v2), other, v1},
		"a newer withheld copy a server of the zone passed on":   {v1, withheld(v2), mate, v1},
		"a deletion made in the zone":                            {v1, removed(v2), mate, removed(v2)},
		"a deletion after which an old live copy comes":          {removed(v2), v1, mate, removed(v2)},
		"a deletion known first as withheld":                     {withheld(v2), removed(v2), mate, removed(v2)},
		"a deletion from another zone, where none can be made":   {v1, removed(v2), other, v1},
		"made local in another zone":                             {everywhere(v1), withheld(v2), other, withheld(v2)},
		"made local in this zone":                                {everywhere(v1), v2, mate, v2},
		"made local in this zone, withheld first":                {withheld(v2), v2, mate, v2},
		"no longer local":                                        {v1, everywhere(v2), mate, everywhere(v2)},
		"no longer local, another zone":                          {withheld(v1), everywhere(v2), other, everywhere(v2)},
		"no longer local, then deleted in another zone":          {v1, removed(everywhere(v2)), other, removed(everywhere(v2))},
		"live from another zone":                                 {nil, v1, other, withheld(v1)},
		"live from another zone over an older one":               {v1, v2, other, v1},
		"live from a server without a zone":                      {nil, v1, noZone, withheld(v1)},
		"live from an unknown server":                            {nil, v1, nil, withheld(v1)},
	} {
		t.Run(name, func(t *testing.T) {
			c := localVarCluster(t)
			db := database.GetInstance()
			db.DeleteTemplateVar(v1)
			if test.stored != nil {
				saveRecord(t, test.stored)
			}
			receiveVar(t, c, test.from, test.received)
			got, err := db.GetTemplateVar(v1.Id)
			if err != nil {
				t.Fatal(err)
			}
			if describeVar(got) != describeVar(test.want) {
				t.Errorf("holds %s, want %s", describeVar(got), describeVar(test.want))
			}
		})
	}
}

// A full sync's reply has the values of local variables for servers of this
// zone alone, and the variables sent with the request are treated as gossip is.
func TestLocalVarFullSyncReply(t *testing.T) {
	c := localVarCluster(t)
	db := database.GetInstance()
	v, shared := localVar("one", hlc.Now()), &model.TemplateVar{Id: "0197-shared", Name: "shared", Value: "all", UpdatedAt: hlc.Now()}
	saveRecord(t, v)
	saveRecord(t, shared)
	for name, test := range map[string]struct {
		sender *gossip.Node
		want   *model.TemplateVar
	}{
		"same zone":    {zoneSender("here"), v},
		"another zone": {zoneSender("elsewhere"), withheld(v)},
		"empty zone":   {zoneSender(""), withheld(v)},
		"no zone":      {gossip.NewTestNode(gossip.NodeID(uuid.New()), "", nil), withheld(v)},
		"no server":    {nil, withheld(v)},
	} {
		t.Run(name, func(t *testing.T) {
			sent := localVar("sent", hlc.Now())
			sent.Id = uuid.NewString()
			reply, err := c.handleTemplateVarFullSync(test.sender, packetFor(t, TemplateVarFullSyncMsg, []*model.TemplateVar{sent}))
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, v := range reply.([]*model.TemplateVar) {
				got[v.Id] = describeVar(v)
			}
			if got[v.Id] != describeVar(test.want) || got[shared.Id] != describeVar(shared) {
				t.Errorf("replied %s and %s, want %s", got[v.Id], got[shared.Id], describeVar(test.want))
			}
			var stored *model.TemplateVar
			for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				if stored, err = db.GetTemplateVar(sent.Id); err == nil {
					break
				}
			}
			wantValue := map[bool]string{true: "sent"}[test.want == v]
			if stored == nil || stored.Value != wantValue || stored.IsDeleted == (test.want == v) {
				t.Errorf("stored %+v, want the value %q", stored, wantValue)
			}
		})
	}
}

// A zone that is empty here is not that of a server which has none.
func TestLocalVarEmptyZone(t *testing.T) {
	localVarCluster(t)
	config.GetServerConfig().Zone = ""
	if inOurZone(gossip.NewTestNode(gossip.NodeID(uuid.New()), "", nil)) || inOurZone(nil) {
		t.Error("a server with no zone is taken to be in ours")
	}
	if !inOurZone(zoneSender("")) {
		t.Error("a server with our own zone is not taken to be in it")
	}
}

// varPeer is another server of the cluster that records what it is sent.
type varPeer struct {
	*gossip.Cluster
	mux  sync.Mutex
	got  []*model.TemplateVar
	sync []*model.TemplateVar
}

func (p *varPeer) received() []*model.TemplateVar {
	p.mux.Lock()
	defer p.mux.Unlock()
	return append([]*model.TemplateVar(nil), p.got...)
}

func gossipServer(t *testing.T, zone string, peers ...string) (*gossip.Cluster, string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	conf := gossip.DefaultConfig()
	conf.NodeID = uuid.NewString()
	conf.BindAddr, conf.AdvertiseAddr = addr, addr
	conf.MsgCodec = shamaton.New()
	conf.ForceReliableTransport = true
	conf.Transport = gossip.NewSocketTransport(conf)
	g, err := gossip.NewCluster(conf)
	if err != nil {
		t.Fatal(err)
	}
	g.LocalMetadata().SetString("zone", zone)
	g.Start()
	t.Cleanup(g.Stop)
	if len(peers) > 0 {
		if err := g.Join(peers); err != nil {
			t.Fatal(err)
		}
	}
	return g, addr
}

// Every way of sending variables, over real connections: the server in the zone
// is only ever sent a local variable whole, the one in another zone never.
func TestLocalVarSending(t *testing.T) {
	c := localVarCluster(t)
	db := database.GetInstance()
	all, err := db.GetTemplateVars()
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range all { // of the package's other tests
		db.DeleteTemplateVar(v)
	}
	g, addr := gossipServer(t, "here")
	c.gossipCluster = g
	peers := map[string]*varPeer{}
	for name, zone := range map[string]string{"mate": "here", "other": "elsewhere"} {
		peer := &varPeer{}
		peer.Cluster, _ = gossipServer(t, zone, addr)
		peer.HandleFunc(TemplateVarGossipMsg, func(_ *gossip.Node, packet *gossip.Packet) error {
			vars := []*model.TemplateVar{}
			err := packet.Unmarshal(&vars)
			peer.mux.Lock()
			defer peer.mux.Unlock()
			peer.got = append(peer.got, vars...)
			return err
		})
		peer.HandleFuncWithReply(TemplateVarFullSyncMsg, func(_ *gossip.Node, packet *gossip.Packet) (interface{}, error) {
			vars := []*model.TemplateVar{}
			err := packet.Unmarshal(&vars)
			peer.mux.Lock()
			defer peer.mux.Unlock()
			peer.got = append(peer.got, vars...)
			return peer.sync, err
		})
		peers[name] = peer
	}
	wait := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("timed out: " + what)
			}
		}
	}
	node := func(name string) *gossip.Node { return g.GetNode(peers[name].LocalNode().ID) }
	wait("the servers to know each other", func() bool {
		return node("mate") != nil && inOurZone(node("mate")) && node("other") != nil && node("other").Metadata.Exists("zone") &&
			len(peers["mate"].AliveNodes()) == 3 && len(peers["other"].AliveNodes()) == 3
	})

	v := localVar("one", hlc.Now())
	shared := &model.TemplateVar{Id: "0197-shared", Name: "shared", Value: "all", Zones: []string{}, UpdatedAt: hlc.Now()}
	saveRecord(t, v)
	saveRecord(t, shared)
	for name, send := range map[string]func(){
		"on a change": func() { c.GossipTemplateVar(v); c.GossipTemplateVar(shared) },
		"regularly":   c.gossipTemplateVars,
		"full sync": func() {
			for name := range peers {
				if err := c.DoTemplateVarFullSync(node(name)); err != nil {
					t.Error(err)
				}
			}
		},
	} {
		for _, peer := range peers {
			peer.mux.Lock()
			peer.got = nil
			peer.mux.Unlock()
		}
		send()
		for peerName := range peers {
			wait(name+", to "+peerName, func() bool {
				seen := map[string]bool{}
				for _, got := range peers[peerName].received() {
					seen[got.Id] = true
				}
				return seen[v.Id] && seen[shared.Id]
			})
		}
		time.Sleep(200 * time.Millisecond) // for anything one passes on to the other
		for peerName, want := range map[string]*model.TemplateVar{"mate": v, "other": withheld(v)} {
			for _, got := range peers[peerName].received() {
				if got.Id == v.Id && describeVar(got) != describeVar(want) {
					t.Errorf("%s, %s was sent %s, want %s", name, peerName, describeVar(got), describeVar(want))
				}
				if got.Id == shared.Id && got.Value != "all" {
					t.Errorf("%s, %s was sent %s", name, peerName, describeVar(got))
				}
			}
		}
	}

	// What a full sync brings back depends on the zone too
	for name, peer := range peers {
		answer := localVar("from "+name, hlc.Now())
		answer.Id = "0197-" + name
		peer.mux.Lock()
		peer.sync = []*model.TemplateVar{answer}
		peer.mux.Unlock()
		if err := c.DoTemplateVarFullSync(node(name)); err != nil {
			t.Fatal(err)
		}
		want := answer
		if name == "other" {
			want = withheld(answer)
		}
		if got, err := db.GetTemplateVar(answer.Id); err != nil || describeVar(got) != describeVar(want) {
			t.Errorf("a full sync with %s brought %+v, %v; want %s", name, got, err, describeVar(want))
		}
	}
	if got, err := db.GetTemplateVar(v.Id); err != nil || describeVar(got) != describeVar(v) {
		t.Errorf("sending changed the variable: %+v, %v", got, err)
	}
}

// No leaf gets a local variable, whichever way this server came by it: a
// change here, one another server sent, the regular pass or a full sync.
func TestLocalVarWithheldFromLeaf(t *testing.T) {
	c, session, _ := leafFixture(t)
	config.GetServerConfig().Zone = "here"
	db := database.GetInstance()
	v := localVar("WITHHELD", hlc.Now())
	v.Name = "WITHHELDname"
	db.DeleteTemplateVar(v)
	check := func(how string, s *sent) {
		t.Helper()
		if r := s.records[v.Id]; r == nil || r["is_deleted"] != true || r["value"] != "" || r["name"] != v.Id {
			t.Errorf("%s: the leaf was sent %v", how, r)
		}
	}
	receiveVar(t, c, zoneSender("here"), v)
	var s *sent
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if s = drain(t, session); len(s.records) > 0 {
			break
		}
	}
	check("sent by another server", s)
	if got, err := db.GetTemplateVar(v.Id); err != nil || got.Value != v.Value {
		t.Fatalf("this server holds %+v, %v", got, err)
	}
	c.GossipTemplateVar(v)
	check("a change", drain(t, session))
	all, err := db.GetTemplateVars()
	if err != nil {
		t.Fatal(err)
	}
	for _, other := range all { // so that it is in the regular pass
		if other.Id != v.Id {
			db.DeleteTemplateVar(other)
		}
	}
	c.config = gossip.DefaultConfig()
	c.gossipTemplateVars()
	check("the regular pass", drain(t, session))
	c.handleLeafFullSync(session)
	check("a full sync", drain(t, session))
}
