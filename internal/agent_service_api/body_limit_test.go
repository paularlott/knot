package agent_service_api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The local log endpoints answer 413 for a body over maxRequestBody,
// whether or not the client announces its length, and pass a body within
// it to the handler intact.
func TestLogEndpointBodyLimit(t *testing.T) {
	logs, mu := captureLogs(t)
	h := limitBody(handleLogMessage)

	big := `{"service":"s","level":"info","message":"` + strings.Repeat("x", maxRequestBody) + `"}`
	for _, announced := range []bool{true, false} {
		var body io.Reader = strings.NewReader(big)
		if !announced {
			body = io.MultiReader(body) // hides the length: sent chunked
		}
		req := httptest.NewRequest(http.MethodPost, "/logs", body)
		req.Header.Set("Content-Type", "application/json")
		if !announced {
			req.ContentLength = -1
		}
		rec := httptest.NewRecorder()
		h(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("announced=%v: status %d, want 413", announced, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/logs", bytes.NewBufferString(`{"service":"s","level":"info","message":"hello"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d, want 202", rec.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(*logs) != 1 || (*logs)[0].message != "hello" {
		t.Fatalf("logs: %+v", *logs)
	}
}
