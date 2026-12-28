package api_utils

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/tunnel_server"
	"github.com/paularlott/knot/internal/wsconn"
)

type auditTransport struct{ deleteTransport }

func (*auditTransport) GossipAuditLog(*model.AuditLogEntry) {}

// Disabling a user closes their tunnels, one that was being opened too, and leaves
// those of others.
func TestDisablingClosesTunnels(t *testing.T) {
	prevConfig, prevTransport := config.GetServerConfig(), service.GetTransport()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}, Audit: config.AuditConfig{Routing: "external"}})
	service.SetTransport(&auditTransport{})
	t.Cleanup(func() {
		config.SetServerConfig(prevConfig)
		service.SetTransport(prevTransport)
	})
	ended := make(chan string, 3) // tunnels, once all of their closing that uses the fixtures is done
	tunnel_server.TunnelLifecycleLogHook = func(_, _, name string, opened bool) {
		if !opened {
			ended <- name
		}
	}
	t.Cleanup(func() { tunnel_server.TunnelLifecycleLogHook = nil })
	model.SetRoleCache(nil)
	db := database.GetInstance()
	user := func(name string) *model.User {
		u := &model.User{Id: name, Username: name, Email: name, Active: true, Roles: []string{model.RoleAdminUUID}}
		if err := db.SaveUser(u, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteUser(u) })
		return u
	}
	dora, emil := user("dora"), user("emil")

	mux := http.NewServeMux()
	mux.HandleFunc("/{user}/{tunnel_name}", func(w http.ResponseWriter, r *http.Request) {
		as := *map[string]*model.User{"dora": dora, "emil": emil}[r.PathValue("user")]
		as.Active = true // as read when the request began
		tunnel_server.HandleTunnel(w, r.WithContext(context.WithValue(r.Context(), "user", &as)))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	open := func(path string) *yamux.Session {
		t.Helper()
		ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		session, err := yamux.Client(wsconn.New(ws), nil)
		if err != nil {
			t.Fatal(err)
		}
		go func() { // a client closes the stream of a close request
			for {
				stream, err := session.Accept()
				if err != nil {
					return
				}
				stream.Close()
			}
		}()
		t.Cleanup(func() { session.Close() })
		return session
	}
	closed := func(session *yamux.Session, within time.Duration) bool {
		select {
		case <-session.CloseChan():
			return true
		case <-time.After(within):
			return false
		}
	}
	count := func(user *model.User, want uint32) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); tunnel_server.CountUserTunnels(user.Id) != want; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s has %d tunnels, want %d", user.Username, tunnel_server.CountUserTunnels(user.Id), want)
			}
		}
	}

	doras, emils := open("/dora/web"), open("/emil/web")
	count(dora, 1)
	count(emil, 1)
	disabled := *dora
	disabled.Active = false
	if err := db.SaveUser(&disabled, nil); err != nil {
		t.Fatal(err)
	}
	NewApiUtilsUsers().UpdateUserSpaces(&disabled)
	if !closed(doras, 10*time.Second) {
		t.Fatal("the disabled user's tunnel is still open")
	}
	count(dora, 0)
	if closed(emils, 50*time.Millisecond) || tunnel_server.CountUserTunnels(emil.Id) != 1 {
		t.Error("another user's tunnel was closed")
	}

	if !closed(open("/dora/late"), 10*time.Second) {
		t.Error("a tunnel opened by a request from before stays open")
	}
	count(dora, 0)

	emils.Close()
	for range 3 {
		select {
		case <-ended:
		case <-time.After(10 * time.Second):
			t.Fatal("a tunnel was never closed")
		}
	}
}
