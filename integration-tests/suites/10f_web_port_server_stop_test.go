//go:build integration

package suites

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/integration-tests/harness"
)

// slowWebServer answers /slow in two halves, two seconds apart.
const slowWebServer = `
import http.server, time
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.send_header("Content-Length", "10")
        self.end_headers()
        self.wfile.write(b"first")
        self.wfile.flush()
        if self.path == "/slow":
            time.sleep(2)
        self.wfile.write(b"-last")
http.server.ThreadingHTTPServer(("", 8080), H).serve_forever()
`

// TestWebPortServerStop restarts the server with a slow answer from a space's
// web port under way: it is finished, not cut off.
func TestWebPortServerStop(t *testing.T) {
	harness.Feature(t, "web-ports")
	lan := harness.LanIP()
	s, err := harness.StartServerAt(cfg, bins, "webportstop", lan, "--wildcard-domain", "*."+lan)
	if err != nil {
		t.Fatalf("boot server: %v", err)
	}
	t.Cleanup(s.Stop)
	admin, err := harness.ProvisionAdmin(s, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}
	tmpl, err := harness.CreateTemplate(s, admin.Client, uniqueName("it_web_stop"), harness.TemplateOptions{Port: 8080})
	if err != nil {
		t.Fatal(err)
	}
	space := harness.CreateSpace(t, admin.Client, "webstop", tmpl, admin.Id)
	t.Cleanup(func() { harness.DeleteSpaceAndWait(t, admin.Client, space) })
	harness.WaitForSpaceReady(t, s, admin.Client, space)
	harness.RunCommand(t, admin.Client, space, 30, "sh", "-c", "cat > /tmp/slow.py <<'PY'\n"+slowWebServer+"PY\n(nohup python3 /tmp/slow.py >/dev/null 2>&1 &)")

	client := &http.Client{Timeout: 30 * time.Second}
	get := func(path string) (*http.Response, error) {
		req, _ := http.NewRequest("GET", s.BaseURL+path, nil)
		req.Host = "admin--webstop--8080." + lan + s.BaseURL[strings.LastIndex(s.BaseURL, ":"):]
		return client.Do(req)
	}
	if !waitForCond(60, func() bool {
		resp, err := get("/")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}) {
		t.Fatal("the web port was never served")
	}

	type answer struct {
		status int
		body   string
		err    error
	}
	answered := make(chan answer, 1)
	go func() {
		resp, err := get("/slow")
		if err != nil {
			answered <- answer{err: err}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		answered <- answer{resp.StatusCode, string(body), err}
	}()
	time.Sleep(500 * time.Millisecond) // the space has the request, and has yet to answer
	if err := s.Restart(); err != nil {
		t.Fatal(err)
	}
	if got := <-answered; got.err != nil || got.status != http.StatusOK || got.body != "first-last" {
		t.Errorf("the answer under way as the server stopped: status %d, %q, %v", got.status, got.body, got.err)
	}
}
