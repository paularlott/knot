package scriptling

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/extlibs/filesystem"
	"github.com/paularlott/scriptling/extlibs/netsecurity"
	"github.com/paularlott/scriptling/extlibs/requests"
	"github.com/paularlott/scriptling/libloader"
	"github.com/paularlott/scriptling/stdlib"
)

// TestEventEmitReportsAgentReason pins that knot.event.emit() in a space
// raises with the reason the agent answers (the server's refusal in a
// restricted space whose template does not enable events), not only the
// HTTP status.
func TestEventEmitReportsAgentReason(t *testing.T) {
	const refusal = "this space is restricted: events are not enabled for it"
	status := http.StatusForbidden
	body := refusal
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/event" {
			http.NotFound(w, r)
			return
		}
		if body != "" {
			http.Error(w, body, status)
			return
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(agent.Close)
	u, _ := url.Parse(agent.URL)
	t.Setenv("KNOT_API_PORT", u.Port())

	emit := func() error {
		env := scriptling.New()
		stdlib.RegisterAll(env)
		filesystem.RegisterOS(env, nil)
		requests.Register(env, &netsecurity.Config{AllowAll: true})
		env.SetLibraryLoader(libloader.NewFuncLoader(func(name string) (string, bool, error) {
			if name != "knot.event" {
				return "", false, nil
			}
			data, err := EmbeddedLibs.ReadFile("lib/knot/event.py")
			return string(data), err == nil, nil
		}, "test-embedded"))
		_, err := env.EvalWithContext(context.Background(), "import knot.event\nknot.event.emit(\"t.done\", {\"a\": 1})\n")
		return err
	}

	if err := emit(); err == nil || !strings.Contains(err.Error(), refusal) || !strings.Contains(err.Error(), "403") {
		t.Fatalf("refused: got %v, want the reason and the status", err)
	}
	status, body = http.StatusBadGateway, ""
	if err := emit(); err == nil || !strings.Contains(err.Error(), "agent returned HTTP 502") {
		t.Fatalf("no reason: got %v", err)
	}
	status = http.StatusAccepted
	if err := emit(); err != nil {
		t.Fatalf("accepted: %v", err)
	}
}

// TestEventEmitChoosesDelivery pins the one rule for knot.event.emit(): in a
// space (KNOT_API_PORT, exported by the agent to everything it runs, or the
// agent's command socket for a process it did not start) the event goes to
// the local agent; elsewhere, and always server-side where there is no os
// module, to /api/events/emit through knot.apiclient.
func TestEventEmitChoosesDelivery(t *testing.T) {
	var agentHits int
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/event" {
			agentHits++
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(agent.Close)
	u, _ := url.Parse(agent.URL)

	// emit runs knot.event.emit with a stub knot.apiclient that records the
	// path it is asked to post to, and returns that path ("" if none).
	emit := func(withOS bool) string {
		env := scriptling.New()
		stdlib.RegisterAll(env)
		if withOS {
			filesystem.RegisterOS(env, nil)
		}
		requests.Register(env, &netsecurity.Config{AllowAll: true})
		env.SetLibraryLoader(libloader.NewFuncLoader(func(name string) (string, bool, error) {
			switch name {
			case "knot.event":
				data, err := EmbeddedLibs.ReadFile("lib/knot/event.py")
				return string(data), err == nil, nil
			case "knot.apiclient":
				return "posted = []\ndef post(path, body):\n    posted.append(path)\n", true, nil
			}
			return "", false, nil
		}, "test-embedded"))
		_, err := env.EvalWithContext(context.Background(), `import knot.event
import knot.apiclient
knot.event.emit("t.done", {"a": 1})
result = knot.apiclient.posted[0] if knot.apiclient.posted else ""
`)
		if err != nil {
			t.Fatalf("emit: %v", err)
		}
		v, errObj := env.GetVar("result")
		if errObj != nil {
			t.Fatal(errObj)
		}
		return v.(string)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)

	// In a space, from anything the agent runs or starts.
	t.Setenv("KNOT_API_PORT", u.Port())
	if posted := emit(true); posted != "" || agentHits != 1 {
		t.Fatalf("KNOT_API_PORT set: posted %q, agent hits %d; want the agent", posted, agentHits)
	}

	// Server-side (no os module): never in a space, whatever the server
	// process's environment holds.
	if posted := emit(false); posted != "/api/events/emit" || agentHits != 1 {
		t.Fatalf("server-side: posted %q, agent hits %d; want /api/events/emit", posted, agentHits)
	}

	// Outside a space: no KNOT_API_PORT and no agent socket.
	os.Unsetenv("KNOT_API_PORT")
	if posted := emit(true); posted != "/api/events/emit" || agentHits != 1 {
		t.Fatalf("outside a space: posted %q, agent hits %d; want /api/events/emit", posted, agentHits)
	}

	// In a space from a process the agent did not start (docker exec,
	// cron): the agent's command socket says so, and the default port is
	// used.
	ln, err := net.Listen("tcp", "127.0.0.1:12201")
	if err != nil {
		t.Skipf("port 12201 is in use, skipping the default-port case: %v", err)
	}
	defaultAgent := &http.Server{Handler: agent.Config.Handler}
	go defaultAgent.Serve(ln)
	t.Cleanup(func() { defaultAgent.Close() })
	if err := os.MkdirAll(filepath.Join(home, ".knot"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".knot", "agent.sock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if posted := emit(true); posted != "" || agentHits != 2 {
		t.Fatalf("agent socket: posted %q, agent hits %d; want the agent on 12201", posted, agentHits)
	}
}
