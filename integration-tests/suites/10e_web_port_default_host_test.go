//go:build integration

package suites

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/integration-tests/harness"
)

// TestWebPortDefaultAndUserHosts reaches a space's web port at the host
// without a port, <user>--<space>, which serves the template's default web
// port, and, with per-user subdomains on, at <space>.<user> and
// <space>--<port>.<user> under the wildcard domain. The numbered host keeps
// working, and a per-user host for a port the space does not serve reaches
// nothing.
func TestWebPortDefaultAndUserHosts(t *testing.T) {
	harness.Feature(t, "web-ports")
	lan := harness.LanIP()
	s, err := harness.StartServerAt(cfg, bins, "defaulthost", lan, "--wildcard-domain", "*."+lan, "--user-subdomains", "on")
	if err != nil {
		t.Fatalf("boot server: %v", err)
	}
	t.Cleanup(s.Stop)
	admin, err := harness.ProvisionAdmin(s, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}
	tmpl, err := harness.CreateTemplate(s, admin.Client, uniqueName("it_default_host"), harness.TemplateOptions{Port: 8080})
	if err != nil {
		t.Fatal(err)
	}

	const name = "defaulthost"
	space := harness.CreateSpace(t, admin.Client, name, tmpl, admin.Id)
	// Synchronous: this test owns its server, which t.Cleanup(s.Stop) stops
	// right after (LIFO), so the delete must finish first.
	t.Cleanup(func() { harness.DeleteSpaceAndWait(t, admin.Client, space) })
	harness.WaitForSpaceReady(t, s, admin.Client, space)

	harness.RunCommand(t, admin.Client, space, 30, "sh", "-c", "mkdir -p /tmp/www && echo default-host-ok > /tmp/www/index.html && cd /tmp/www && (nohup python3 -m http.server 8080 >/dev/null 2>&1 &)")
	if !waitForCond(60, func() bool {
		out, err := harness.TryRunCommand(admin.Client, space, 20, "sh", "-c", "curl -s http://127.0.0.1:8080/ || true")
		return err == nil && strings.Contains(out, "default-host-ok")
	}) {
		t.Fatal("the web server in the space never came up")
	}

	_, port, _ := strings.Cut(strings.TrimPrefix(s.BaseURL, "http://"), ":")
	client := &http.Client{Timeout: 30 * time.Second}
	get := func(labels string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", s.BaseURL+"/", nil)
		req.Host = labels + "." + lan + ":" + port
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", req.Host, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}

	var code int
	var body string
	if !waitForCond(60, func() bool { code, body = get("admin--" + name); return code == http.StatusOK }) {
		t.Fatalf("the default host = %d %q", code, body)
	}
	for _, labels := range []string{"admin--" + name, "admin--" + name + "--8080", name + ".admin", name + "--8080.admin"} {
		if code, body := get(labels); code != http.StatusOK || !strings.Contains(body, "default-host-ok") {
			t.Errorf("%s = %d %q", labels, code, body)
		}
	}
	// The API gives the per-user URLs, the default one first.
	def, _, err := admin.Client.GetSpace(context.Background(), space)
	if err != nil {
		t.Fatal(err)
	}
	if !def.UserSubdomains || def.DefaultHttpPort != "8080" || !strings.HasPrefix(def.DefaultURL, "https://"+name+".admin.") || !strings.HasPrefix(def.HttpURLs["8080"], "https://"+name+"--8080.admin.") {
		t.Errorf("space web links: user_subdomains %v, default_http_port %q, default_url %q, http_urls %v", def.UserSubdomains, def.DefaultHttpPort, def.DefaultURL, def.HttpURLs)
	}

	for _, labels := range []string{name + "--9999.admin", name + "--vnc.admin", "nothing.admin"} {
		if code, _ := get(labels); code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", labels, code)
		}
	}
}
