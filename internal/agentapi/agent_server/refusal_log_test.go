package agent_server

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// auditGossip also takes the audit entries an egress refusal gossips.
type auditGossip struct{ nopGossip }

func (auditGossip) GossipAuditLog(*model.AuditLogEntry) {}

// suppressedSince freezes oversizedLimit's clock while f runs, then moves
// it past the interval and reports how many lines of kind from source the
// limiter suppressed: every refusal f provoked but the first.
func suppressedSince(t *testing.T, kind, source string, f func()) int {
	t.Helper()
	now := time.Unix(2_000_000, 0)
	oversizedLimit.Now = func() time.Time { return now }
	t.Cleanup(func() { oversizedLimit.Now = nil })
	f()
	now = now.Add(time.Minute)
	ok, suppressed, _ := oversizedLimit.Allow(kind, source)
	if !ok {
		t.Fatalf("%s: the limiter refused a line a minute later", kind)
	}
	return suppressed
}

// What a restricted space is refused, which it can ask for as fast as it
// likes, logs through the rate limiter: of 300 refusals, one line.
func TestRefusalWarningsRateLimited(t *testing.T) {
	space := restrictedFixture(t, "image: x\nrestrictions:\n  update_custom_fields: [status]\n")
	service.SetTransport(auditGossip{}) // the fixture restores the transport
	session := &Session{Id: space.Id, ViaRelay: true}
	const n = 300

	if got := suppressedSince(t, "refused custom field read", space.Id, func() {
		for i := 0; i < n; i++ {
			c := agentCall(t, session, msg.CmdGetSpaceVar, &msg.SpaceGetVar{Name: "other"})
			var resp msg.SpaceGetVarResponse
			if err := msg.ReadMessage(c, &resp); err != nil || resp.Error == "" {
				t.Fatalf("get-field not refused: %v %+v", err, resp)
			}
			c.Close()
		}
	}); got != n-1 {
		t.Errorf("refused get-field: %d suppressed, want %d", got, n-1)
	}

	if got := suppressedSince(t, "refused command", space.Id, func() {
		for i := 0; i < n; i++ {
			c := agentCall(t, session, msg.CmdSpaceStop, nil)
			c.Read(make([]byte, 1)) // closed once refused
			c.Close()
		}
	}); got != n-1 {
		t.Errorf("refused command: %d suppressed, want %d", got, n-1)
	}

	if got := suppressedSince(t, "refused event", space.Id, func() {
		for i := 0; i < n; i++ {
			client, server := net.Pipe()
			go handleAgentSession(server, session)
			client.SetDeadline(time.Now().Add(5 * time.Second))
			if err := msg.SendEvent(client, &msg.Event{EventId: uuid.NewString(), EventType: "t"}); err == nil {
				t.Fatal("event not refused")
			}
			client.Close()
		}
	}); got != n-1 {
		t.Errorf("refused event: %d suppressed, want %d", got, n-1)
	}

	if got := suppressedSince(t, "egress denied", space.Id, func() {
		for i := 0; i < n; i++ {
			c := agentCall(t, session, msg.CmdEgressConnect, &msg.EgressConnect{Host: "example.com", Port: 0})
			var resp msg.EgressConnectResponse
			if err := msg.ReadMessage(c, &resp); err != nil || resp.Allowed {
				t.Fatalf("egress not denied: %v %+v", err, resp)
			}
			c.Close()
		}
	}); got != n-1 {
		t.Errorf("egress denied: %d suppressed, want %d", got, n-1)
	}
}

// Allowed connections are audited in aggregate; their log line is rate
// limited per space and host, so a space opening them in a loop cannot
// flood the log while each host it uses still logs.
func TestEgressAllowedLogRateLimited(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip("no loopback listener:", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	space := restrictedFixture(t, fmt.Sprintf("image: x\nrestrictions:\n  network:\n    allow: [\"127.0.0.1:%d\"]\n", port))
	service.SetTransport(auditGossip{})
	prevAgents, prevMembers := agentEndpoints, clusterAPIEndpoints
	agentEndpoints = func() []string { return nil }
	clusterAPIEndpoints = func() []string { return nil }
	t.Cleanup(func() { agentEndpoints, clusterAPIEndpoints = prevAgents, prevMembers })
	session := &Session{Id: space.Id, ViaRelay: true}
	const n = 50

	if got := suppressedSince(t, "egress allowed", space.Id+"/127.0.0.1", func() {
		for i := 0; i < n; i++ {
			c := agentCall(t, session, msg.CmdEgressConnect, &msg.EgressConnect{Host: "127.0.0.1", Port: uint16(port)})
			var resp msg.EgressConnectResponse
			if err := msg.ReadMessage(c, &resp); err != nil || !resp.Allowed {
				t.Fatalf("egress not allowed: %v %+v", err, resp)
			}
			c.Close()
		}
	}); got != n-1 {
		t.Errorf("egress allowed: %d suppressed, want %d", got, n-1)
	}
}

// A version-mismatch restart is skipped when the restart's start would be
// refused, so the agent isn't frozen with nothing restarting it.
func TestVersionRestartRefusal(t *testing.T) {
	plain := restrictedFixture(t, "image: x\n")
	if err := versionRestartRefusal(plain); err != nil {
		t.Fatalf("an ordinary space's restart refused: %v", err)
	}
	db := database.GetInstance()
	tpl := &model.Template{Id: uuid.NewString(), Name: "n", Platform: model.PlatformNomad, Job: "job \"x\" {}\nrestrictions: {}\n"}
	if err := db.SaveTemplate(tpl, nil); err != nil {
		t.Fatal(err)
	}
	refused := &model.Space{Id: uuid.NewString(), Name: "r", UserId: plain.UserId, TemplateId: tpl.Id}
	if err := db.SaveSpace(refused, nil); err != nil {
		t.Fatal(err)
	}
	if err := versionRestartRefusal(refused); err == nil {
		t.Fatal("a space whose start is refused was not reported")
	}
}
