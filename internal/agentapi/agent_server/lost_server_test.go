package agent_server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/yamux"
	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// lostTransport has a node that is offline and one that is alive.
type lostTransport struct {
	connTransport
	alive *gossip.Node
}

func (l lostTransport) Nodes() []*gossip.Node { return []*gossip.Node{l.node, l.alive} }
func (l lostTransport) GetNodeByIDString(id string) *gossip.Node {
	for _, node := range l.Nodes() {
		if node.ID.String() == id {
			return node
		}
	}
	return nil
}

// A space whose server is offline isn't moved while its agent answers here, as
// it is still in use; one whose agent doesn't is, without a long wait.
func TestMoveFromLostServerAsksAgent(t *testing.T) {
	model.SetRoleCache(nil)
	for name, tc := range map[string]struct {
		connected, answers, stopped bool
	}{
		"answering":                      {true, true, false},
		"answering, recorded as stopped": {true, true, true},
		"connected but not answering":    {true, false, false},
		"no session":                     {false, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newKeysFixture(t)
			config.GetServerConfig().Zone = "here"
			db := database.GetInstance()
			lost := &gossip.Node{ID: gossip.NodeID(uuid.New()), Metadata: gossip.NewMetadata().SetString("hostname", "asgard").SetString("zone", "here")}
			alive := gossip.NewTestNode(gossip.NodeID(uuid.New()), "", map[string]string{"hostname": "third", "zone": "here", "runtimes": "docker"})
			service.SetTransport(lostTransport{connTransport{node: lost}, alive})
			if err := db.SaveCfgValue(&model.CfgValue{Name: "node_id", Value: "here"}); err != nil {
				t.Fatal(err)
			}
			template, err := db.GetTemplate(f.space.TemplateId)
			if err != nil {
				t.Fatal(err)
			}
			template.Platform = model.PlatformDocker
			if err := db.SaveTemplate(template, nil); err != nil {
				t.Fatal(err)
			}
			f.owner.Roles = []string{model.RoleAdminUUID}
			f.space.NodeId, f.space.ContainerId, f.space.TemplateHash, f.space.IsDeployed = lost.ID.String(), "old", "hash", !tc.stopped
			f.saveSpace(t)

			if tc.connected {
				pingedAgent(t, f.space, tc.answers)
			}
			agent_server.SetAgentAnswerWait(t, 200*time.Millisecond)

			w := httptest.NewRecorder()
			r := httptest.NewRequest("PUT", "/", nil)
			r = r.WithContext(context.WithValue(r.Context(), "user", f.owner))
			r.SetPathValue("space_id", f.space.Id)
			setBody(t, r, &apiclient.SpaceRequest{Name: f.space.Name, TemplateId: template.Id, UserId: f.owner.Id, Shell: "bash", SelectedNodeId: alive.ID.String()})
			began := time.Now()
			api.HandleUpdateSpace(w, r)
			if took := time.Since(began); took > 3*time.Second {
				t.Errorf("took %s", took)
			}

			now, err := db.GetSpace(f.space.Id)
			if err != nil {
				t.Fatal(err)
			}
			if tc.answers {
				if w.Code != http.StatusLocked || !strings.Contains(w.Body.String(), "the space is still running on server asgard, though knot there is offline: start knot on it again, or shut that machine down before choosing another server") {
					t.Errorf("got %d %s", w.Code, w.Body)
				}
				if now.NodeId != lost.ID.String() || now.ContainerId != "old" || now.IsDeployed == tc.stopped {
					t.Errorf("the space changed: %+v", now)
				}
				if agent_server.GetSession(f.space.Id) == nil {
					t.Error("the agent's session was dropped")
				}
				return
			}
			if w.Code != http.StatusOK || now.NodeId != alive.ID.String() || now.IsDeployed {
				t.Errorf("got %d %s; the space is on %s, running %v", w.Code, w.Body, now.NodeId, now.IsDeployed)
			}
			if agent_server.GetSession(f.space.Id) != nil {
				t.Error("the dead agent's session was kept")
			}
		})
	}
}

func setBody(t *testing.T, r *http.Request, body any) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(data)), int64(len(data))
	r.Header.Set("Content-Type", "application/json")
}

// pingedAgent connects an agent that answers pings, or takes them and doesn't.
func pingedAgent(t *testing.T, space *model.Space, answers bool) {
	t.Helper()
	c1, c2 := net.Pipe()
	agent, err := yamux.Client(c2, nil)
	if err != nil {
		t.Fatal(err)
	}
	server, err := yamux.Server(c1, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server.Close()
		agent.Close()
	})
	session := agent_server.NewSession(space.Id, "")
	session.MuxSession = server
	agent_server.AddSession(t, session)
	go func() {
		for {
			stream, err := agent.Accept()
			if err != nil {
				return
			}
			go func() {
				defer stream.Close()
				if cmd, err := msg.ReadCommand(stream); err != nil || cmd != byte(msg.CmdPing) || !answers {
					io.Copy(io.Discard, stream)
					return
				}
				msg.WriteMessage(stream, &msg.Pong{Payload: "pong"})
			}()
		}
	}()
}
