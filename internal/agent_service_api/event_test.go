package agent_service_api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/util/netrestrictenv"
)

// The agent answers an event with the outcome: 202 when a server raised it,
// 403 with the server's reason when refused, 502 when no server could be
// reached.
func TestEventOutcome(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		code     int
		wantBody string
	}{
		{"raised", nil, http.StatusAccepted, ""},
		{"refused", &msg.ServerRefusal{Message: netrestrictenv.EventRefusal}, http.StatusForbidden, netrestrictenv.EventRefusal},
		{"undelivered", errors.New("no servers accepted the event"), http.StatusBadGateway, "failed to deliver event: no servers accepted the event"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeEventOutcome(rec, tc.err)
			if rec.Code != tc.code || strings.TrimSpace(rec.Body.String()) != tc.wantBody {
				t.Fatalf("got %d %q, want %d %q", rec.Code, rec.Body.String(), tc.code, tc.wantBody)
			}
		})
	}
}
