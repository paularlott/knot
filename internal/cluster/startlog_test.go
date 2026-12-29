package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/internal/startlog"
)

func TestStartLogOnlyForOurZone(t *testing.T) {
	setZone(t, "here")
	id := uuid.NewString()
	startlog.Begin(id, "Starting")
	for zone, want := range map[string]int{"here": 1, "elsewhere": 0} {
		reply, err := testCluster().handleStartLog(zoneSender(zone), packetFor(t, StartLogMsg, &startLogRequest{SpaceId: id}))
		if err != nil {
			t.Fatal(err)
		}
		if got := len(reply.(*startlog.Reply).Entries); got != want {
			t.Errorf("a server of zone %q got %d lines, want %d", zone, got, want)
		}
	}
}

// Over real connections: only the servers of the zone are asked, and one that
// doesn't know the message is given up on in time.
func TestStartLogServers(t *testing.T) {
	setZone(t, "here")
	id := uuid.NewString()
	startlog.Begin(id, "Starting %s", "it")
	startlog.Error(id, "Couldn't")

	own, addr := gossipServer(t, "here")
	newer, _ := gossipServer(t, "here", addr)
	older, _ := gossipServer(t, "here", addr)
	gossipServer(t, "elsewhere", addr)
	newer.HandleFuncWithReply(StartLogMsg, testCluster().handleStartLog)
	c := testCluster()
	c.gossipCluster = own

	inZone := func(g *gossip.Cluster) bool {
		n := g.GetNode(own.LocalNode().ID)
		return n != nil && inOurZone(n)
	}
	var servers map[string]startlog.Ask
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if servers = c.startLogServers(); len(own.AliveNodes()) == 4 && len(servers) == 3 && inZone(newer) {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%d servers to ask, want 3", len(servers))
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	reply, err := servers[newer.LocalNode().ID.String()](ctx, id, 0)
	if err != nil || len(reply.Entries) != 2 || reply.Entries[1].Log.Message != "Couldn't" || reply.Begun == 0 || reply.Entries[0].Log.Date.IsZero() {
		t.Fatalf("got %+v, %v", reply, err)
	}
	if reply, err = servers[newer.LocalNode().ID.String()](ctx, id, reply.Entries[0].Stamp); err != nil || len(reply.Entries) != 1 {
		t.Errorf("after the first line: %+v, %v", reply, err)
	}

	began := time.Now()
	if _, err := servers[older.LocalNode().ID.String()](ctx, id, 0); err == nil {
		t.Error("a server that doesn't know the message answered")
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("waited %v for it", took)
	}
}
