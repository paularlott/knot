package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util"
)

type nodesTransport struct {
	service.Transport
	nodes []*gossip.Node
}

func (n nodesTransport) Nodes() []*gossip.Node { return n.nodes }

// The console and display of a VM on a server with the same URL are reached
// at its direct address, and a forwarded one goes no further.
func TestVMBridgesSharedURL(t *testing.T) {
	prevCfg, prevTransport := config.GetServerConfig(), service.GetTransport()
	config.SetServerConfig(&config.ServerConfig{
		URL:      "https://knot.example.com",
		BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()},
		Cluster:  config.ClusterConfig{Key: "cluster-key"},
	})
	t.Cleanup(func() { config.SetServerConfig(prevCfg); service.SetTransport(prevTransport) })
	model.SetRoleCache(nil)

	var asked []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if service.IsForwarded(r) {
			asked = append(asked, r.Host+r.URL.Path)
		}
		conn := util.UpgradeToWS(w, r)
		conn.WriteMessage(websocket.TextMessage, []byte("from the other server"))
		conn.Close()
	}))
	defer other.Close()
	there, metadata := uuid.New(), gossip.NewMetadata()
	metadata.SetString("hostname", "asgard")
	metadata.SetString("api_endpoint", "https://knot.example.com")
	metadata.SetString("direct_url", other.URL)
	service.SetTransport(nodesTransport{nodes: []*gossip.Node{{ID: gossip.NodeID(there), Metadata: metadata}}})

	db := database.GetInstance()
	user := &model.User{Id: uuid.NewString(), Username: "vm", Email: "vm@example.com", Active: true, Roles: []string{model.RoleAdminUUID}}
	template := &model.Template{Id: uuid.NewString(), Name: "vm", Platform: model.PlatformKvm, WithTerminal: true, WithVNC: true}
	space := &model.Space{Id: uuid.NewString(), UserId: user.Id, Name: "vm", TemplateId: template.Id, NodeId: there.String(), ContainerId: "vm"}
	for _, err := range []error{
		db.SaveCfgValue(&model.CfgValue{Name: "node_id", Value: uuid.NewString()}),
		db.SaveUser(user, nil), db.SaveTemplate(template, nil), db.SaveSpace(space, nil),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}

	for kind, handler := range map[string]http.HandlerFunc{"console": HandleSpacesConsoleProxy, "vnc": HandleSpacesVNCProxy} {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /proxy/spaces/{space_id}/"+kind, func(w http.ResponseWriter, r *http.Request) {
			handler(w, r.WithContext(context.WithValue(r.Context(), "user", user)))
		})
		here := httptest.NewServer(mux)
		defer here.Close()
		path := "/proxy/spaces/" + space.Id + "/" + kind
		for _, forwarded := range []bool{false, true} {
			asked = nil
			header := http.Header{}
			want, times := "from the other server", 1
			if forwarded {
				header.Set("X-Cluster-Key", "cluster-key")
				header.Set(service.ForwardedHeader, "here")
				want, times = "belongs to server asgard", 0
			}
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(here.URL, "http")+path, header)
			if err != nil {
				t.Fatal(err)
			}
			_, message, err := conn.ReadMessage()
			conn.Close()
			if err != nil || !strings.Contains(string(message), want) || len(asked) != times {
				t.Errorf("%s, forwarded %v: got %q (%v), the other server was asked for %v", kind, forwarded, message, err, asked)
			}
			if len(asked) == 1 && asked[0] != "knot.example.com"+path {
				t.Errorf("%s: asked for %s", kind, asked[0])
			}
		}
	}
}
