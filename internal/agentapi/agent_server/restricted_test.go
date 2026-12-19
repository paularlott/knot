package agent_server

import (
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util/netrestrictenv"
)

// The commands a restricted space's agent may initiate, one by one.
func TestRestrictedCommandAllowed(t *testing.T) {
	allowed := map[msg.CmdType]bool{
		msg.CmdUpdateState:          true,
		msg.CmdSSHPortAuthResult:    true,
		msg.CmdLogMessage:           true,
		msg.CmdPortForwardNotify:    true,
		msg.CmdTunnelPortConnection: true,
		msg.CmdEgressConnect:        true,
		msg.CmdUpdateSpaceVar:       true, // listed fields only
		msg.CmdGetSpaceVar:          true, // listed fields only
		msg.CmdResolveUserSecret:    true, // with user_secrets: true only
		msg.CmdEvent:                true, // with events: true only
	}
	for cmd := msg.CmdNone; cmd <= msg.CmdEgressConnect+1; cmd++ {
		if got := restrictedCommandAllowed(byte(cmd)); got != allowed[cmd] {
			t.Errorf("command %d: allowed=%v, want %v", cmd, got, allowed[cmd])
		}
	}
	for _, cmd := range []msg.CmdType{msg.CmdUpdateSpaceNote, msg.CmdSpaceStop, msg.CmdSpaceRestart, msg.CmdAddPortForward,
		msg.CmdRemovePortForward, msg.CmdRegisterMethods, msg.CmdUnregisterMethods, msg.CmdPeerRequestIntro} {
		if restrictedCommandAllowed(byte(cmd)) {
			t.Errorf("command %d must be denied", cmd)
		}
	}
}

type nopGossip struct{ service.Transport }

func (nopGossip) GossipSpace(*model.Space) {}

// restrictedFixture saves an owner, a template with job and custom fields
// status and other, and a space of it.
func restrictedFixture(t *testing.T, job string) *model.Space {
	t.Helper()
	if config.GetServerConfig() == nil {
		config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	}
	prevT := service.GetTransport()
	service.SetTransport(nopGossip{})
	t.Cleanup(func() { service.SetTransport(prevT) })

	db := database.GetInstance()
	name := "r" + uuid.NewString()[:8]
	user := &model.User{Id: uuid.NewString(), Username: name, Email: name + "@test.local", Active: true}
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	tpl := &model.Template{Id: uuid.NewString(), Name: "t", Platform: model.PlatformDocker, Job: job,
		CustomFields: []model.TemplateCustomField{{Name: "status"}, {Name: "other"}}}
	if err := db.SaveTemplate(tpl, nil); err != nil {
		t.Fatal(err)
	}
	space := &model.Space{Id: uuid.NewString(), Name: "s", UserId: user.Id, TemplateId: tpl.Id,
		CustomFields: []model.SpaceCustomField{{Name: "status", Value: "s0"}, {Name: "other", Value: "o0"}}}
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	return space
}

// agentCall runs one command against the session as its agent would, and
// returns the client end once the command is written.
func agentCall(t *testing.T, session *Session, cmd msg.CmdType, payload any) net.Conn {
	t.Helper()
	client, server := net.Pipe()
	go handleAgentSession(server, session)
	t.Cleanup(func() { client.Close() })
	client.SetDeadline(time.Now().Add(5 * time.Second))
	if err := msg.WriteCommand(client, cmd); err != nil {
		t.Fatal(err)
	}
	if payload != nil {
		if err := msg.WriteMessage(client, payload); err != nil {
			// A refused command is closed before its message is read.
			return client
		}
	}
	return client
}

func TestRestrictedSessionCommands(t *testing.T) {
	restricted := restrictedFixture(t, "image: x\nrestrictions:\n  update_custom_fields: [status]\n")
	plain := restrictedFixture(t, "image: x\n")

	setVar := func(session *Session, name string) string {
		c := agentCall(t, session, msg.CmdUpdateSpaceVar, &msg.SpaceVar{Name: name, Value: "new"})
		var resp msg.SpaceVarResponse
		if err := msg.ReadMessage(c, &resp); err != nil {
			t.Fatalf("set %s: no answer: %v", name, err)
		}
		return resp.Error
	}
	// A refused read is answered with the reason, never the value.
	getVar := func(session *Session, name string) (string, bool) {
		c := agentCall(t, session, msg.CmdGetSpaceVar, &msg.SpaceGetVar{Name: name})
		var resp msg.SpaceGetVarResponse
		if err := msg.ReadMessage(c, &resp); err != nil {
			t.Fatalf("get %s: no answer: %v", name, err)
		}
		if resp.Error != "" {
			if resp.Value != "" {
				t.Errorf("get %s: refusal carried the value %q", name, resp.Value)
			}
			return resp.Error, false
		}
		return resp.Value, true
	}

	// Through the relay: restricted whatever the template says, so the
	// plain template's space gets everything off too.
	rs := &Session{Id: restricted.Id, ViaRelay: true}
	if e := setVar(rs, "status"); e != "" {
		t.Errorf("listed field refused: %s", e)
	}
	if e := setVar(rs, "other"); e == "" {
		t.Error("unlisted field set")
	}
	if v, ok := getVar(rs, "status"); !ok || v != "new" {
		t.Errorf("listed field read = %q, %v", v, ok)
	}
	if e, ok := getVar(rs, "other"); ok || !strings.Contains(e, "this space is restricted") {
		t.Errorf("unlisted field read: %q, %v", e, ok)
	}
	if e := setVar(&Session{Id: plain.Id, ViaRelay: true}, "status"); e == "" {
		t.Error("a relayed session whose template dropped the block must have no fields")
	}

	// Not through the relay, the template decides.
	if e := setVar(&Session{Id: restricted.Id}, "other"); e == "" {
		t.Error("restricted template's space set an unlisted field")
	}
	ps := &Session{Id: plain.Id}
	if e := setVar(ps, "other"); e != "" {
		t.Errorf("ordinary space refused: %s", e)
	}
	if v, ok := getVar(ps, "other"); !ok || v != "new" {
		t.Errorf("ordinary space read = %q, %v", v, ok)
	}

	// Denied commands are closed without an answer.
	for _, cmd := range []msg.CmdType{msg.CmdSpaceStop, msg.CmdSpaceRestart, msg.CmdUpdateSpaceNote, msg.CmdAddPortForward, msg.CmdPeerRequestIntro} {
		c := agentCall(t, rs, cmd, nil)
		if _, err := c.Read(make([]byte, 1)); err == nil {
			t.Errorf("command %d answered for a restricted space", cmd)
		}
	}
}

// eventTransport records the events raised; as a follower it leaves them
// to the leader's dispatch.
type eventTransport struct {
	nopGossip
	raised chan string
}

func (t eventTransport) BroadcastEvent(e *service.EventEnvelope) { t.raised <- e.EventType }
func (eventTransport) IsLeader() bool                            { return false }

// A restricted space raises events only with restrictions events: true; a
// refused event is answered with the reason, and is never raised.
func TestRestrictedSessionEvents(t *testing.T) {
	for _, tc := range []struct {
		name, job string
		relayed   bool
		want      bool
	}{
		{"ordinary space", "image: x\n", false, true},
		{"restricted, off", "image: x\nrestrictions: {}\n", true, false},
		{"restricted, off, not relayed", "image: x\nrestrictions: {}\n", false, false},
		{"restricted, on", "image: x\nrestrictions:\n  events: true\n", true, true},
		{"template dropped the block, relayed", "image: x\n", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			space := restrictedFixture(t, tc.job)
			raised := make(chan string, 1)
			service.SetTransport(eventTransport{raised: raised})

			client, server := net.Pipe()
			go handleAgentSession(server, &Session{Id: space.Id, ViaRelay: tc.relayed})
			defer client.Close()
			client.SetDeadline(time.Now().Add(5 * time.Second))
			err := msg.SendEvent(client, &msg.Event{EventId: uuid.NewString(), EventType: "t.done"})

			var refused *msg.ServerRefusal
			if tc.want {
				if err != nil {
					t.Fatalf("event refused: %v", err)
				}
				select {
				case got := <-raised:
					if got != "custom.t.done" {
						t.Errorf("raised %q", got)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the event was not raised")
				}
				return
			}
			if !errors.As(err, &refused) || refused.Message != netrestrictenv.EventRefusal {
				t.Fatalf("want the refusal, got %v", err)
			}
			select {
			case got := <-raised:
				t.Errorf("a refused event was raised: %q", got)
			default:
			}
		})
	}
}

// Personal secrets reach the registered handler (Knot Pro's) from a
// restricted space only with restrictions user_secrets: true.
func TestRestrictedSessionUserSecrets(t *testing.T) {
	prev := streamHandler(byte(msg.CmdResolveUserSecret))
	t.Cleanup(func() {
		streamHandlersMu.Lock()
		if prev == nil {
			delete(streamHandlers, byte(msg.CmdResolveUserSecret))
		} else {
			streamHandlers[byte(msg.CmdResolveUserSecret)] = prev
		}
		streamHandlersMu.Unlock()
	})
	RegisterStreamHandler(byte(msg.CmdResolveUserSecret), func(stream net.Conn, _ *Session) {
		var req msg.UserSecretRequest
		if msg.ReadMessage(stream, &req) == nil {
			msg.WriteMessage(stream, &msg.UserSecretResponse{Value: "s3cret"})
		}
	})

	for _, tc := range []struct {
		name, job string
		relayed   bool
		want      bool
	}{
		{"ordinary space", "image: x\n", false, true},
		{"restricted, off", "image: x\nrestrictions: {}\n", true, false},
		{"restricted, on", "image: x\nrestrictions:\n  user_secrets: true\n", true, true},
		{"template dropped the block, relayed", "image: x\n", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			space := restrictedFixture(t, tc.job)
			c := agentCall(t, &Session{Id: space.Id, ViaRelay: tc.relayed}, msg.CmdResolveUserSecret, &msg.UserSecretRequest{})
			var resp msg.UserSecretResponse
			if err := msg.ReadMessage(c, &resp); err != nil {
				t.Fatal(err)
			}
			if got := resp.Value == "s3cret"; got != tc.want {
				t.Errorf("secret given=%v, want %v (error %q)", got, tc.want, resp.Error)
			}
		})
	}
}

// A restricted space's logs are still mirrored to its owner's log sinks.
func TestRestrictedSessionLogsMirrored(t *testing.T) {
	space := restrictedFixture(t, "image: x\nrestrictions: {}\n")
	got := make(chan string, 1)
	prev := LogSinkMirrorHook
	LogSinkMirrorHook = func(spaceId, _, _, _ string, m *msg.LogMessage) { got <- spaceId + ":" + m.Message }
	t.Cleanup(func() { LogSinkMirrorHook = prev })

	session := NewSession(space.Id, "")
	session.ViaRelay = true
	agentCall(t, session, msg.CmdLogMessage, &msg.LogMessage{Message: "hello", Date: time.Now()})
	select {
	case m := <-got:
		if m != space.Id+":hello" {
			t.Errorf("mirrored %q", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a restricted space's log was not mirrored")
	}
}

// A restricted space's agent cannot offer a peer port or a log sink.
func TestDropRestrictedOffers(t *testing.T) {
	restricted := restrictedFixture(t, "image: x\nrestrictions: {}\n")
	plain := restrictedFixture(t, "image: x\n")
	for _, tc := range []struct {
		name    string
		space   *model.Space
		relayed bool
		dropped bool
	}{
		{"ordinary", plain, false, false},
		{"restricted template", restricted, false, true},
		{"relayed", plain, true, true},
	} {
		reg := msg.Register{PeerPort: 12202, LogSinkPort: 5140}
		dropRestrictedOffers(&reg, tc.space, tc.relayed)
		if dropped := reg.PeerPort == 0 && reg.LogSinkPort == 0; dropped != tc.dropped {
			t.Errorf("%s: offers %+v, want dropped=%v", tc.name, reg, tc.dropped)
		}
	}
}

// A space that can't be loaded is treated as restricted, relayed or not,
// so a failed lookup never opens the restricted-command gate; only a space
// that loads and isn't restricted is unrestricted.
func TestSessionRestrictionsFailClosed(t *testing.T) {
	plain := restrictedFixture(t, "image: x\n")
	if res := sessionRestrictions(&Session{Id: plain.Id}); res != nil {
		t.Fatalf("ordinary space restricted: %+v", res)
	}
	missing := uuid.NewString()
	for _, relayed := range []bool{false, true} {
		res := sessionRestrictions(&Session{Id: missing, ViaRelay: relayed})
		if res == nil {
			t.Fatalf("relayed=%v: a space that can't be loaded is unrestricted", relayed)
		}
		if res.UserSecrets || res.Events || res.FieldListed("status") {
			t.Fatalf("relayed=%v: a space that can't be loaded has something on: %+v", relayed, res)
		}
	}

	// A command outside the restricted list is refused without an answer.
	c := agentCall(t, &Session{Id: missing}, msg.CmdSpaceStop, nil)
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Error("command answered for a space that can't be loaded")
	}
}
