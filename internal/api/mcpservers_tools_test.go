package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	internalmcp "github.com/paularlott/knot/internal/mcp"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/mcp"
)

type mcpServerTransport struct{ nopTransport }

func (mcpServerTransport) GossipMCPServer(*model.MCPServer) {}

// TestDisabledRemoteToolIsOff pins that a tool switched off under the name
// the tools list gives, as the web interface does, is neither offered nor
// callable, that one switched off when that name had the namespace in front
// is off too, and that either can be switched on again.
func TestDisabledRemoteToolIsOff(t *testing.T) {
	setupDataAccessAudit(t)
	service.SetTransport(mcpServerTransport{}) // put back by setupDataAccessAudit
	model.SetRoleCache(nil)
	user := &model.User{Id: uuid.NewString(), Username: "tools", Active: true, Roles: []string{model.RoleAdminUUID}}

	remote := mcp.NewServer("remote-test", "1.0.0")
	remote.RegisterTool(mcp.NewTool("echo", "echoes"), func(context.Context, *mcp.ToolRequest) (*mcp.ToolResponse, error) {
		return mcp.NewToolResponseAuto("ok"), nil
	})
	// Refused for good, or the client, which is kept, would go on connecting
	// its event stream after the test
	refused := make(chan struct{})
	refuse := sync.OnceFunc(func() { close(refused) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodGet || bytes.Contains(body, []byte(`"subscriptions/listen"`)) {
			w.WriteHeader(http.StatusMethodNotAllowed)
			refuse()
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		remote.HandleRequest(w, r)
	}))
	defer srv.Close()

	db := database.GetInstance()
	server := model.NewMCPServer("gh", user.Id, user.Id)
	server.URL = srv.URL
	server.Enabled = true
	if err := db.SaveMCPServer(server, nil); err != nil {
		t.Fatal(err)
	}

	call := func(handler http.HandlerFunc, method, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := filesRequest(method, "/api/mcp-servers/"+server.Id, body, user)
		req.SetPathValue("mcp_server_id", server.Id)
		rr := httptest.NewRecorder()
		handler(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, body, rr.Code, rr.Body.String())
		}
		return rr
	}
	listed := func() (name string, enabled bool) {
		t.Helper()
		var list struct {
			Tools []struct {
				Name    string `json:"name"`
				Enabled bool   `json:"enabled"`
			} `json:"tools"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(call(HandleListMCPServerTools, "GET", "").Body.Bytes(), &list); err != nil || len(list.Tools) != 1 {
			t.Fatalf("tools = %+v (%v)", list, err)
		}
		return list.Tools[0].Name, list.Tools[0].Enabled
	}
	check := func(when string, want bool) {
		t.Helper()
		if _, enabled := listed(); enabled != want {
			t.Errorf("%s: listed as enabled = %v, want %v", when, enabled, want)
		}
		provider := internalmcp.NewRemoteServerProvider(user)
		tools, err := provider.GetTools(context.Background())
		if err != nil || (len(tools) == 1) != want {
			t.Errorf("%s: offered %v (%v), want offered = %v", when, tools, err, want)
		}
		if _, err := provider.ExecuteTool(context.Background(), "gh__echo", nil); (err == nil) != want {
			t.Errorf("%s: call error = %v, want callable = %v", when, err, want)
		}
	}
	toggle := func(enabled string) {
		t.Helper()
		name, _ := listed()
		call(HandleToggleMCPServerTool, "POST", `{"tool_name":"`+name+`","enabled":`+enabled+`}`)
	}

	check("at first", true)
	toggle("false")
	check("switched off", false)
	toggle("true")
	check("switched on", true)

	server, _ = db.GetMCPServer(server.Id)
	server.DisabledTools = []string{"gh__echo"}
	if err := db.SaveMCPServer(server, nil); err != nil {
		t.Fatal(err)
	}
	check("switched off with the namespace", false)
	toggle("true")
	check("switched on again", true)

	select {
	case <-refused:
	case <-time.After(5 * time.Second):
		t.Error("the client did not ask for an event stream")
	}
}
