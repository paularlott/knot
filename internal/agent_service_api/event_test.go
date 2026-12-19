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

// A payload of &, < and > is sent as it came, not six bytes per character,
// so 2 MiB of them is not refused as too large (with no agent client the
// event gets as far as delivery: 503).
func TestEventPayloadNotHTMLEscaped(t *testing.T) {
	encoded, err := encodeEventPayload(map[string]interface{}{"s": "a&b<c>"})
	if err != nil || string(encoded) != `{"s":"a&b<c>"}` {
		t.Fatalf("encodeEventPayload = %q, %v", encoded, err)
	}

	body := `{"type":"t","payload":{"s":"` + strings.Repeat("&", 2<<20) + `"}}`
	rec := httptest.NewRecorder()
	handleEvent(rec, httptest.NewRequest(http.MethodPost, "/event", strings.NewReader(body)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("2 MiB of & answered %d %q, want 503 (not too large)", rec.Code, rec.Body.String())
	}
}

// A payload that re-encodes larger than the server's limit (1e20 is
// written out as 21 digits) is answered 413 by the agent.
func TestEventReEncodedOverServerLimit(t *testing.T) {
	n := (2 << 20) / 5
	body := `{"type":"t","payload":{"n":[` + strings.Repeat("1e20,", n) + `1]}}`
	if len(body) >= 8<<20 {
		t.Fatalf("test body is %d bytes, want under the 8 MiB request limit", len(body))
	}
	rec := httptest.NewRecorder()
	handleEvent(rec, httptest.NewRequest(http.MethodPost, "/event", strings.NewReader(body)))
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "too large") {
		t.Fatalf("answered %d %q, want 413", rec.Code, rec.Body.String())
	}
}
