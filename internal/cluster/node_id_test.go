package cluster

import (
	"net"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// Gossip is told that a node_id is new only by a clustered server, in the run that
// generated it: not when it came with the database, and not by a leaf.
func TestGossipToldOfNewNodeID(t *testing.T) {
	if !ownProcess(t) {
		return
	}
	localVarCluster(t)
	config.GetServerConfig().Cluster.MinClusterSize = 1
	told := func(clustered bool) bool {
		t.Helper()
		addr := ""
		if clustered {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr = l.Addr().String()
			l.Close()
		}
		return NewCluster("0123456789abcdef0123456789abcdef", addr, addr, http.NewServeMux(), false, false, true).config.NodeIDIsNew
	}
	id, err := database.GetInstance().GetCfgValue("node_id")
	if err != nil || !database.NodeIDIsNew(id.Value) {
		t.Fatalf("this process has not generated the node_id %+v, %v", id, err)
	}
	if !told(true) {
		t.Error("not told of a node_id generated in this run")
	}
	if told(false) {
		t.Error("told by a server that isn't clustered, such as a leaf")
	}
	if err := database.GetInstance().SaveCfgValue(&model.CfgValue{Name: "node_id", Value: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	if told(true) {
		t.Error("told that a node_id is new which came with the database")
	}
}
