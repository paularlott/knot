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

// TestWebPortUserDomain serves per-user hosts under a user_domain that holds
// the wildcard domain: there alone, with the API's URLs giving them, while
// the flat hosts stay under the wildcard domain. The space is sent the host
// the visitor asked for, and other names under user_domain are not served.
func TestWebPortUserDomain(t *testing.T) {
	harness.Feature(t, "web-ports")
	lan := harness.LanIP()
	const wildcard, userDomain = "knot.userdomain.test", "userdomain.test"
	s, err := harness.StartServerAt(cfg, bins, "userdomain", lan, "--wildcard-domain", "*."+wildcard, "--user-subdomains", "on", "--user-domain", "*.UserDomain.test:8443")
	if err != nil {
		t.Fatalf("boot server: %v", err)
	}
	t.Cleanup(s.Stop)
	admin, err := harness.ProvisionAdmin(s, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}
	tmpl, err := harness.CreateTemplate(s, admin.Client, uniqueName("it_user_domain"), harness.TemplateOptions{Port: 8080})
	if err != nil {
		t.Fatal(err)
	}

	const name = "userdomain"
	space := harness.CreateSpace(t, admin.Client, name, tmpl, admin.Id)
	// Synchronous: see TestWebPortDefaultAndUserHosts.
	t.Cleanup(func() { harness.DeleteSpaceAndWait(t, admin.Client, space) })
	harness.WaitForSpaceReady(t, s, admin.Client, space)

	// Answers with the Host it was sent.
	harness.RunCommand(t, admin.Client, space, 30, "sh", "-c", `cat > /tmp/host.py <<'EOF'
from http.server import BaseHTTPRequestHandler, HTTPServer
class H(BaseHTTPRequestHandler):
    def do_GET(self):
        body = ("host=" + self.headers.get("Host", "") + ";").encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
HTTPServer(("0.0.0.0", 8080), H).serve_forever()
EOF
(nohup python3 /tmp/host.py >/dev/null 2>&1 &)`)

	client := &http.Client{Timeout: 30 * time.Second}
	get := func(host string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", s.BaseURL+"/", nil)
		req.Host = host
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", host, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}

	var code int
	var body string
	if !waitForCond(60, func() bool { code, body = get(name + ".admin." + userDomain); return code == http.StatusOK }) {
		t.Fatalf("the per-user host = %d %q", code, body)
	}
	for _, host := range []string{
		name + ".admin." + userDomain,
		name + "--8080.admin." + userDomain + ":8443",
		name + ".Admin.UserDomain.test",
		"admin--" + name + "." + wildcard,
		"admin--" + name + "--8080." + wildcard,
	} {
		if code, body := get(host); code != http.StatusOK || !strings.Contains(body, "host="+host+";") {
			t.Errorf("%s = %d %q", host, code, body)
		}
	}
	for _, host := range []string{
		name + ".admin." + wildcard,
		name + "--8080.admin." + wildcard,
		"admin--" + name + "." + userDomain,
		"admin--" + name + "--8080." + userDomain,
		name + "--vnc.admin." + userDomain,
		name + "--code.admin." + userDomain,
		"x." + name + ".admin." + userDomain,
		name + ".nobody." + userDomain,
		name + ".knot." + userDomain,
		"admin." + userDomain,
		"uptime." + userDomain,
		userDomain,
	} {
		if code, body := get(host); code != http.StatusNotFound || strings.Contains(body, "host=") {
			t.Errorf("%s = %d %q, want 404", host, code, body)
		}
	}

	def, _, err := admin.Client.GetSpace(context.Background(), space)
	if err != nil {
		t.Fatal(err)
	}
	if want := ".admin.UserDomain.test:8443"; !def.UserSubdomains || def.DefaultURL != "https://"+name+want || def.HttpURLs["8080"] != "https://"+name+"--8080"+want {
		t.Errorf("space web links: user_subdomains %v, default_url %q, http_urls %v", def.UserSubdomains, def.DefaultURL, def.HttpURLs)
	}
	info, _, err := admin.Client.GetServerInfo(context.Background())
	if err != nil || info.UserDomain != "*.UserDomain.test:8443" || info.WildcardDomain != "*."+wildcard {
		t.Errorf("server info: %+v, %v", info, err)
	}
}
