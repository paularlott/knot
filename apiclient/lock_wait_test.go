package apiclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The server says why it can't have a lock only once it has waited for it,
// which is longer than the client waits for other answers.
func TestLockRefusalIsWaitedFor(t *testing.T) {
	const text = "the zone can't start spaces just now: try again shortly"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"error":"` + text + `"}`))
	}))
	defer server.Close()
	c, err := NewClient(server.URL, "token", true)
	if err != nil {
		t.Fatal(err)
	}
	c.SetTimeout(20 * time.Millisecond)
	ctx := context.Background()
	for name, call := range map[string]func() (int, error){
		"start a space":  func() (int, error) { return c.StartSpace(ctx, "a") },
		"start a volume": func() (int, error) { _, code, err := c.StartVolume(ctx, "a"); return code, err },
		"stop a volume":  func() (int, error) { return c.StopVolume(ctx, "a") },
		"restrict": func() (int, error) {
			_, code, err := c.RestrictSpace(ctx, "a", &SpaceRestrictRequest{})
			return code, err
		},
		"lift": func() (int, error) { _, code, err := c.ClearSpaceRestrictions(ctx, "a"); return code, err },
		"lease": func() (int, error) {
			_, code, err := c.AcquirePoolLease(ctx, "a", &PoolLeaseAcquireRequest{})
			return code, err
		},
		"extend": func() (int, error) {
			_, code, err := c.ExtendSpaceLease(ctx, "a", &PoolLeaseExtendRequest{})
			return code, err
		},
		"release": func() (int, error) { _, code, err := c.ReleaseSpaceLease(ctx, "a", false); return code, err },
	} {
		code, err := call()
		if he := AsHTTPError(err); code != http.StatusServiceUnavailable || he == nil || he.ServerMessage != text {
			t.Errorf("%s: %d %v", name, code, err)
		}
	}
}
