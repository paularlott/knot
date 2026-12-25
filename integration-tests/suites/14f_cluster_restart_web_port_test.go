//go:build integration

package suites

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/integration-tests/harness"
)

// TestClusterRestartWebPort restarts one of a zone's two servers and asks it
// for a running space's web port from when it is back: it may take a moment,
// or say to try again, but never that there is no such space.
func TestClusterRestartWebPort(t *testing.T) {
	harness.Feature(t, "web-ports")
	lan := harness.LanIP()
	bindA, bindB := freePorts(t, 2)
	boot := func(name string, bind, peer int) *harness.Server {
		t.Helper()
		s, err := harness.StartServerAt(cfg, bins, name, lan,
			"--wildcard-domain", "*."+lan,
			"--cluster-key", "0123456789abcdef0123456789abcdef",
			"--cluster-bind-addr", fmt.Sprintf("127.0.0.1:%d", bind),
			"--cluster-advertise-addr", fmt.Sprintf("127.0.0.1:%d", bind),
			"--cluster-peer", fmt.Sprintf("127.0.0.1:%d", peer),
		)
		if err != nil {
			t.Fatalf("boot %s: %v", name, err)
		}
		t.Cleanup(s.Stop)
		return s
	}
	nodeA := boot("restartweba", bindA, bindB)
	nodeB := boot("restartwebb", bindB, bindA)
	admin, err := harness.ProvisionAdmin(nodeA, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}
	tmpl, err := harness.CreateTemplate(nodeA, admin.Client, uniqueName("it_restart_web"), harness.TemplateOptions{Port: 8080})
	if err != nil {
		t.Fatal(err)
	}
	space := harness.CreateSpace(t, admin.Client, "restartweb", tmpl, admin.Id)
	t.Cleanup(func() { harness.DeleteSpaceAndWait(t, admin.Client, space) })
	harness.WaitForSpaceReady(t, nodeA, admin.Client, space)
	harness.RunCommand(t, admin.Client, space, 30, "sh", "-c", "mkdir -p /tmp/www && cd /tmp/www && (nohup python3 -m http.server 8080 >/dev/null 2>&1 &)")

	client := &http.Client{Timeout: 30 * time.Second}
	get := func(s *harness.Server) int {
		t.Helper()
		req, _ := http.NewRequest("GET", s.BaseURL+"/", nil)
		req.Host = "admin--restartweb--8080." + lan + s.BaseURL[strings.LastIndex(s.BaseURL, ":"):]
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", req.Host, err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, s := range []*harness.Server{nodeA, nodeB} {
		if !waitForCond(90, func() bool { return get(s) == http.StatusOK }) {
			t.Fatalf("%s never served the web port", s.Name)
		}
	}

	if err := nodeA.Restart(); err != nil {
		t.Fatal(err)
	}
	code := 0
	for back := time.Now(); time.Since(back) < 15*time.Second; time.Sleep(100 * time.Millisecond) {
		code = get(nodeA)
		if code != http.StatusOK && code != http.StatusServiceUnavailable {
			t.Fatalf("status %d %s after the server was back", code, time.Since(back))
		}
	}
	if code != http.StatusOK {
		t.Errorf("status %d 15 seconds after the server was back", code)
	}
}
