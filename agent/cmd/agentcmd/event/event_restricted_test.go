package event

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/paularlott/knot/internal/util/netrestrictenv"
)

// In a restricted space knot event asks the agent, which asks the server:
// a refusal is reported as the server's reason, and an accepted event as
// emitted.
func TestEventRefusalReported(t *testing.T) {
	t.Setenv(netrestrictenv.DialEnvVar, "unix:/run/knot/agent.sock")
	status := http.StatusForbidden
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/event" {
			http.NotFound(w, r)
			return
		}
		if status == http.StatusForbidden {
			http.Error(w, netrestrictenv.EventRefusal, status)
			return
		}
		w.WriteHeader(status)
	}))
	defer agent.Close()
	u, _ := url.Parse(agent.URL)
	t.Setenv("KNOT_API_PORT", u.Port())

	err := EventCmd.Run(context.Background(), EventCmd)
	if err == nil || err.Error() != netrestrictenv.EventRefusal {
		t.Fatalf("got %v, want the event refusal", err)
	}

	status = http.StatusAccepted
	if err := EventCmd.Run(context.Background(), EventCmd); err != nil {
		t.Fatalf("accepted event: %v", err)
	}
}
