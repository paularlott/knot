package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util"
)

// A zone whose servers, sakura and asgard, share a URL that always leads to
// sakura, called from another zone. What is for asgard gets there by way of
// sakura and no further, without sakura looking at its own records.
func TestForwardFromAnotherZone(t *testing.T) {
	prevCfg, prevTransport := config.GetServerConfig(), service.GetTransport()
	t.Cleanup(func() { config.SetServerConfig(prevCfg); service.SetTransport(prevTransport) })
	dir := t.TempDir()
	configFor := func(name, url string) *config.ServerConfig {
		return &config.ServerConfig{
			URL: url, Hostname: name,
			BadgerDB: config.BadgerDBConfig{Enabled: true, Path: dir},
			Cluster:  config.ClusterConfig{Key: "cluster-key"},
		}
	}
	config.SetServerConfig(configFor("caller", "https://zone-b.example.com"))
	model.SetRoleCache(nil)
	db := database.GetInstance()
	prevNode, _ := db.GetCfgValue("node_id")
	t.Cleanup(func() {
		if prevNode != nil {
			db.SaveCfgValue(prevNode)
		}
	})

	// The servers run in one process, so each takes on its own config and
	// node ID as a request reaches it.
	become := func(id string, cfg *config.ServerConfig) {
		config.SetServerConfig(cfg)
		if err := db.SaveCfgValue(&model.CfgValue{Name: "node_id", Value: id}); err != nil {
			t.Error(err)
		}
	}
	idCaller, sakura, asgard, other := uuid.NewString(), uuid.New(), uuid.New(), uuid.New()

	var shared string
	var gotAsgard []*http.Request
	hitsSakura, handledSakura := 0, 0
	b := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		become(asgard.String(), configFor("asgard", shared))
		gotAsgard = append(gotAsgard, r)
		if service.RelayForwarded(w, r) {
			return
		}
		if websocket.IsWebSocketUpgrade(r) {
			conn := util.UpgradeToWS(w, r)
			conn.WriteMessage(websocket.TextMessage, []byte("asgard's console"))
			conn.Close()
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
		w.Write(append([]byte("asgard got "), body...))
	}))
	b.EnableHTTP2 = true
	b.StartTLS()
	defer b.Close()
	mux := http.NewServeMux()
	handled := middleware.ApiAuth(func(http.ResponseWriter, *http.Request) { handledSakura++ })
	mux.HandleFunc("POST /api/spaces/{space_id}/start", handled)
	mux.HandleFunc("GET /proxy/spaces/{space_id}/console", handled)
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		become(sakura.String(), configFor("sakura", shared))
		hitsSakura++
		mux.ServeHTTP(w, r)
	}))
	defer a.Close()
	shared = a.URL

	node := func(id uuid.UUID, name, api, direct string) *gossip.Node {
		return gossip.NewTestNode(gossip.NodeID(id), "", map[string]string{"hostname": name, "api_endpoint": api, "direct_url": direct})
	}
	service.SetTransport(nodesTransport{nodes: []*gossip.Node{
		node(sakura, "sakura", shared, "http://127.0.0.1:1"), node(asgard, "asgard", shared, b.URL), node(other, "other", "https://zone-c.example.com", b.URL),
	}})

	user := &model.User{Id: uuid.NewString(), Username: "zone", Email: "zone@example.com", Active: true, Roles: []string{model.RoleAdminUUID}}
	template := &model.Template{Id: uuid.NewString(), Name: "vm", Platform: model.PlatformKvm, WithTerminal: true}
	space := &model.Space{Id: uuid.NewString(), UserId: user.Id, Name: "vm", TemplateId: template.Id, NodeId: asgard.String(), ContainerId: "vm"}
	for _, err := range []error{db.SaveUser(user, nil), db.SaveTemplate(template, nil), db.SaveSpace(space, nil)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	reset := func() {
		become(idCaller, configFor("caller", "https://zone-b.example.com"))
		gotAsgard, hitsSakura, handledSakura = nil, 0, 0
	}

	t.Run("space", func(t *testing.T) {
		reset()
		// No server has this one's record: sakura must not wait for it.
		req := httptest.NewRequest("POST", "/api/spaces/"+uuid.NewString()+"/start?x=1", strings.NewReader("a body"))
		req.Header.Set("X-Forwarded-For", "192.0.2.7")
		req = req.WithContext(context.WithValue(req.Context(), "user", user))
		rr := httptest.NewRecorder()
		began := time.Now()
		if err := service.ForwardToNode(rr, req, asgard.String()); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(began); took > 3*time.Second {
			t.Errorf("took %s", took)
		}
		if rr.Code != http.StatusAccepted || rr.Body.String() != "asgard got a body" || hitsSakura != 1 || handledSakura != 0 || len(gotAsgard) != 1 {
			t.Fatalf("got %d %s; sakura asked %d times, handled %d, asgard asked %d times", rr.Code, rr.Body.String(), hitsSakura, handledSakura, len(gotAsgard))
		}
		r := gotAsgard[0]
		if "http://"+r.Host != shared || r.URL.RawQuery != "x=1" || r.Header.Get("X-Cluster-User-Id") != user.Id ||
			r.Header.Get("X-Forwarded-For") != "192.0.2.7" || r.Header.Get(service.ForwardedHeader) != asgard.String()+" final" {
			t.Errorf("asgard got %s for %s with %v", r.URL, r.Host, r.Header)
		}
	})

	t.Run("console", func(t *testing.T) {
		reset()
		callerMux := http.NewServeMux()
		callerMux.HandleFunc("GET /proxy/spaces/{space_id}/console", func(w http.ResponseWriter, r *http.Request) {
			HandleSpacesConsoleProxy(w, r.WithContext(context.WithValue(r.Context(), "user", user)))
		})
		caller := httptest.NewServer(callerMux)
		defer caller.Close()
		read := func() string {
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(caller.URL, "http")+"/proxy/spaces/"+space.Id+"/console", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_, message, err := conn.ReadMessage()
			if err != nil {
				t.Fatal(err)
			}
			return string(message)
		}
		if got := read(); got != "asgard's console" || hitsSakura != 1 || handledSakura != 0 || len(gotAsgard) != 1 {
			t.Errorf("got %q; sakura asked %d times, handled %d, asgard asked %d times", got, hitsSakura, handledSakura, len(gotAsgard))
		}

		// When asgard can't be reached, the terminal says what sakura did.
		service.SetTransport(nodesTransport{nodes: []*gossip.Node{node(asgard, "asgard", shared, "")}})
		reset()
		if got := read(); !strings.Contains(got, "server.cluster.direct_url") {
			t.Errorf("got %q", got)
		}
		service.SetTransport(nodesTransport{nodes: []*gossip.Node{
			node(sakura, "sakura", shared, ""), node(asgard, "asgard", shared, b.URL), node(other, "other", "https://zone-c.example.com", b.URL),
		}})
	})

	// What reaches sakura as it is, and whether asgard hears of it.
	for name, tc := range map[string]struct {
		key, mark      string
		status, asgard int
		handled        int
		says           string
	}{
		"named here":              {"cluster-key", sakura.String(), http.StatusOK, 0, 1, ""},
		"named here, final":       {"cluster-key", sakura.String() + " final", http.StatusOK, 0, 1, ""},
		"no third hop":            {"cluster-key", asgard.String() + " final", http.StatusConflict, 0, 0, "server asgard"},
		"a node with another URL": {"cluster-key", other.String(), http.StatusConflict, 0, 0, "server other"},
		"an unknown node":         {"cluster-key", "nobody", http.StatusConflict, 0, 0, "server nobody"},
		"forged, no key":          {"", asgard.String(), http.StatusUnauthorized, 0, 0, ""},
		"forged, wrong key":       {"wrong", asgard.String(), http.StatusUnauthorized, 0, 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			reset()
			prev := middleware.HasUsers
			middleware.HasUsers = true
			defer func() { middleware.HasUsers = prev }()
			req, _ := http.NewRequest("POST", shared+"/api/spaces/"+space.Id+"/start", nil)
			// The record says sakura has it: for passing on, only the mark
			// counts.
			space.NodeId = sakura.String()
			db.SaveSpace(space, nil)
			req.Header.Set("X-Cluster-Key", tc.key)
			req.Header.Set("X-Cluster-User-Id", user.Id)
			req.Header.Set(service.ForwardedHeader, tc.mark)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != tc.status || len(gotAsgard) != tc.asgard || handledSakura != tc.handled || !strings.Contains(string(body), tc.says) {
				t.Errorf("got %d %s; asgard asked %d times, sakura handled %d", resp.StatusCode, body, len(gotAsgard), handledSakura)
			}
		})
	}
}
