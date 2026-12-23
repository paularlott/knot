//go:build integration

package suites

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
	"github.com/paularlott/knot/internal/database/model"
	"golang.org/x/crypto/ssh"
)

// restrictedImage is the image restricted test spaces run: one whose
// entrypoint starts the agent provided by knot when KNOT_AGENT_DIAL is set
// rather than downloading it (a restricted space has no network). Set
// KNOT_TEST_RESTRICTED_IMAGE until the knot base images do this. Restricted
// spaces run on docker or podman with a Linux host, or on Apple containers with a
// macOS host (KNOT_TEST_RUNTIME=apple).
func restrictedImage(t *testing.T) string {
	t.Helper()
	switch {
	case cfg.Runtime == "apple":
		if runtime.GOOS != "darwin" {
			t.Skip("restricted Apple container spaces need a macOS host")
		}
		if exec.Command("container", "system", "status").Run() != nil {
			t.Skip("Apple's container CLI is not available or not running")
		}
	case runtime.GOOS != "linux":
		t.Skip("restricted docker and podman spaces need a Linux host (containers elsewhere run in a VM the relay socket can't reach); on macOS run with KNOT_TEST_RUNTIME=apple")
	case cfg.Runtime != "docker" && cfg.Runtime != "podman":
		t.Skip("restricted spaces test runs on docker, podman or apple")
	case cfg.DockerHost != "" && !strings.HasPrefix(cfg.DockerHost, "unix://"):
		t.Skip("restricted spaces need docker on a local unix socket, not " + cfg.DockerHost)
	}
	img := os.Getenv("KNOT_TEST_RESTRICTED_IMAGE")
	if img == "" {
		t.Skip("set KNOT_TEST_RESTRICTED_IMAGE to an image whose entrypoint honours KNOT_AGENT_DIAL")
	}
	return img
}

// restrictedMounts bind KNOT_TEST_RESTRICTED_ENTRYPOINT, when set, over the
// image's entrypoint: for a local image that predates the entrypoint's
// KNOT_AGENT_DIAL handling (the knot-base-images entrypoint is the one to
// use).
func restrictedMounts() []string {
	if ep := os.Getenv("KNOT_TEST_RESTRICTED_ENTRYPOINT"); ep != "" {
		return []string{ep + ":/usr/local/bin/knot-entrypoint:ro"}
	}
	return nil
}

// restrictedRefusal is the knot API's answer to a request from inside a
// restricted space that is not on its short list.
const restrictedRefusal = "this space is restricted: the knot API is not available from inside it"

// forwardRefusal is what the knot CLI in a restricted space is told for
// port forward and tunnel commands.
const forwardRefusal = "this space is restricted: port forwards and tunnels are set up from outside it"

// eventRefusal is the server's answer to an event from a restricted space
// whose template does not set events: true.
const eventRefusal = "this space is restricted: events are not enabled for it (events: true in its template's restrictions)"

// eventSink is a webhook event sink for the admin's custom.it.restricted.*
// events, recording the types it receives.
type eventSink struct {
	mu    sync.Mutex
	types []string
}

func (s *eventSink) received() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.types...)
}

func newEventSink(t *testing.T, client *apiclient.ApiClient, userId string) *eventSink {
	t.Helper()
	sink := &eventSink{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sink.mu.Lock()
		sink.types = append(sink.types, r.Header.Get("X-Knot-Event-Type"))
		sink.mu.Unlock()
		w.WriteHeader(200)
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := testCtx(30)
	defer cancel()
	resp, err := client.CreateEventSink(ctx, apiclient.EventSinkCreateRequest{
		UserId: userId, Name: uniqueVarName("it_iso_sink"), Events: []string{"custom.it.restricted.*"},
		SinkType: "webhook", Webhook: &apiclient.WebhookConfig{URL: srv.URL}, Active: true,
	})
	if err != nil {
		t.Fatalf("create event sink: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := testCtx(15)
		defer cancel()
		client.DeleteEventSink(ctx, resp.Id)
	})
	return sink
}

// emitEventPy is a script for knot run-script that raises an event with
// knot.event.
const emitEventPy = `cat > /tmp/emit.py <<'PY'
import sys
import knot.event
knot.event.emit(sys.argv[1], {"from": "script"})
print("emitted")
PY
`

// spaceCredentialPy is the head of a python script, run in a space, that
// reads the space's own credential from the agent's command socket and
// defines call(method, path, body, extra), which prints the method, path,
// status and the start of the answer. Append calls and a closing PY line.
const spaceCredentialPy = `python3 - <<'PY'
import socket, struct, re, glob, os, json, urllib.request
s = socket.socket(socket.AF_UNIX); s.connect(glob.glob(os.path.expanduser("~/.knot/*.sock"))[0])
body = b"\x82\xa1c\x01\xa1p\xc4\x01\xc0"
s.sendall(struct.pack(">I", len(body)) + body)
n = struct.unpack(">I", s.recv(4))[0]; data = b""
while len(data) < n: data += s.recv(n - len(data))
tok = [x.decode() for x in re.findall(rb"agc_[\x21-\x7e]+", data)][0]
me = os.environ["KNOT_SPACEID"]
def call(method, path, body=None, extra=None):
    h = {"Authorization": "Bearer " + tok, "Content-Type": "application/json", "Accept": "application/json"}
    h.update(extra or {})
    req = urllib.request.Request(os.environ["KNOT_SERVER"] + path, data=None if body is None else json.dumps(body).encode(), method=method, headers=h)
    try:
        r = urllib.request.urlopen(req, timeout=20); print(method, path, r.status, r.read().decode()[:200].replace("\n", " "))
    except urllib.error.HTTPError as e:
        print(method, path, e.code, e.read().decode().strip()[:300])
`

// newTLSSite serves body over HTTPS on a free port of ip, with a self-signed
// certificate for that address, and counts the connections it accepts.
func newTLSSite(t *testing.T, ip, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "knot test site"}, IPAddresses: []net.IP{net.ParseIP(ip)},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	conns := &atomic.Int32{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body)
	}))
	srv.Listener.Close()
	srv.Listener = ln
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, conns
}

// allowedSite is a public site the restricted test templates allow.
const allowedSite = "getknot.dev"

// checkAllowedSite checks that plain curl in a restricted space whose
// template allows allowedSite, on the space's own proxy settings and CA
// certificates, fetches it, and is refused a site that is not allowed.
func checkAllowedSite(t *testing.T, client *apiclient.ApiClient, spaceId string) {
	t.Helper()
	out := harness.RunCommand(t, client, spaceId, 60,
		"curl -sS --max-time 40 -o /tmp/allowed.html -w 'status=%{http_code}\n' https://"+allowedSite+"/ 2>&1 || true; "+
			"grep -iqE '<title>[^<]*knot' /tmp/allowed.html && echo title-ok || head -c 500 /tmp/allowed.html")
	mustContain(t, "allowed public site", out, "status=200")
	mustContain(t, "allowed public site", out, "title-ok")
	out = harness.RunCommand(t, client, spaceId, 30,
		"curl -s -o /dev/null --max-time 20 -w '%{http_connect}' https://example.com/ || true")
	if strings.TrimSpace(out) != "403" {
		t.Fatalf("unlisted destination: CONNECT status %q, want 403", out)
	}
}

func TestRestrictedSpaces(t *testing.T) {
	harness.Feature(t, "restricted-spaces")
	img := restrictedImage(t)

	// File storage on, for the bucket grant checks below.
	s, admin := bootDedicated(t, "restricted", "--files-path", t.TempDir())

	// Two HTTPS sites on this host, of which the template allows the first.
	// They use the LAN address: a loopback one is in the space's NO_PROXY,
	// so curl there would not use the proxy.
	lan := harness.LanIP()
	if net.ParseIP(lan).IsLoopback() {
		t.Fatal("the allowed site check needs a host address other than loopback")
	}
	localSite, _ := newTLSSite(t, lan, "allowed-site-body")
	unlistedSite, unlistedConns := newTLSSite(t, lan, "unlisted-site-body")

	// The template allows that site, a public one and a made-up one, and
	// lets the space update one of its custom fields.
	isoTpl, err := harness.CreateTemplate(s, admin.Client, uniqueName("it_iso_tpl"), harness.TemplateOptions{
		Image: img, Restricted: true, UpdateCustomFields: []string{"status"},
		Allow:        []string{"allowed.invalid:443", allowedSite + ":443", localSite.Listener.Addr().String()},
		Mounts:       restrictedMounts(),
		CustomFields: []apiclient.CustomFieldDef{{Name: "status"}, {Name: "note", Default: "unchanged"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	isoName := "it-iso"
	id := harness.CreateSpace(t, admin.Client, isoName, isoTpl, admin.Id)
	// Delete before the dedicated server stops (cleanups run in reverse).
	t.Cleanup(func() { harness.DeleteSpaceAndWait(t, admin.Client, id) })
	// The agent registers through the relay socket: no network needed.
	harness.WaitForSpaceReady(t, s, admin.Client, id)

	// Only the loopback device.
	links := harness.RunCommand(t, admin.Client, id, 30, "ls /sys/class/net")
	if strings.TrimSpace(links) != "lo" {
		t.Fatalf("restricted space has network devices: %q", links)
	}

	// The egress proxy allows only what is on the allow list...
	checkAllowedSite(t, admin.Client, id)
	// ...which may name a private address...
	sitePEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: localSite.Certificate().Raw})
	out := harness.RunCommand(t, admin.Client, id, 60, "cat > /tmp/site.pem <<'PEM'\n"+string(sitePEM)+"PEM\n"+
		"curl -sS --max-time 20 --cacert /tmp/site.pem -w '\nconnect=%{http_connect}\n' "+localSite.URL+"/ 2>&1 || true")
	mustContain(t, "allowed local site", out, "allowed-site-body")
	mustContain(t, "allowed local site", out, "connect=200")
	// ...but not another port of the same address...
	out = harness.RunCommand(t, admin.Client, id, 30,
		"curl -s -o /dev/null --max-time 20 -w '%{http_connect}' "+unlistedSite.URL+"/ || true")
	if strings.TrimSpace(out) != "403" {
		t.Fatalf("unlisted port of an allowed address: CONNECT status %q, want 403", out)
	}
	if n := unlistedConns.Load(); n != 0 {
		t.Fatalf("the unlisted site got %d connections, want none", n)
	}
	// ...and always reaches the knot server.
	out = harness.RunCommand(t, admin.Client, id, 30,
		"curl -s -o /dev/null -w '%{http_code}' -x http://127.0.0.1:3128 \"$KNOT_SERVER/health\" || true")
	if strings.TrimSpace(out) != "200" {
		t.Fatalf("knot server through the proxy: status %q, want 200", out)
	}

	// External names get a fast negative answer; localhost resolves.
	out = harness.RunCommand(t, admin.Client, id, 30,
		"getent hosts localhost >/dev/null && echo local-ok; getent hosts example.com || echo external-none")
	mustContain(t, "dns", out, "local-ok")
	mustContain(t, "dns", out, "external-none")

	if cfg.Runtime == "apple" {
		// The agent listens on the socket Apple publishes to the host, and
		// the server dialled in, keyed by the space for the relay limits.
		out = harness.RunCommand(t, admin.Client, id, 30,
			"echo dial=$KNOT_AGENT_DIAL; stat -c '%F %a' /tmp/.knot-agent.sock; echo port=$KNOT_EGRESS_PROXY_PORT")
		mustContain(t, "agent socket", out, "dial=listen:/tmp/.knot-agent.sock")
		mustContain(t, "agent socket", out, "socket 600")
		mustContain(t, "proxy port", out, "port=3128")
		mustContain(t, "reverse relay", s.LogTail(400), "Apple container agent connected")
		mustContain(t, "relay source", s.LogTail(400), "space:"+id)
	} else {
		// The relay socket's directory is read-only in the space (spaces
		// share it), and the proxy port is passed in.
		out = harness.RunCommand(t, admin.Client, id, 30,
			"touch /run/knot/x 2>&1 || true; echo port=$KNOT_EGRESS_PROXY_PORT")
		mustContain(t, "relay directory", out, "Read-only file system")
		mustContain(t, "proxy port", out, "port=3128")
	}

	// knot restrictions explains the space's limits from inside.
	out = harness.RunCommand(t, admin.Client, id, 30, "knot restrictions 2>&1")
	mustContain(t, "knot restrictions", out, "restricted, no knot API from inside")
	mustContain(t, "knot restrictions", out, "allowed.invalid:443")

	// knot agent set-field and get-field work for a listed field...
	out = harness.RunCommand(t, admin.Client, id, 30, "knot agent set-field status from-inside 2>&1; echo rc=$?")
	mustContain(t, "set-field status", out, "Custom field set.")
	mustContain(t, "set-field status", out, "rc=0")
	ctxF, cancelF := testCtx(30)
	defer cancelF()
	if field, _, err := admin.Client.GetSpaceCustomField(ctxF, id, "status"); err != nil || field.Value != "from-inside" {
		t.Fatalf("status after set-field: %+v, %v", field, err)
	}
	out = harness.RunCommand(t, admin.Client, id, 30, "knot agent get-field status 2>&1")
	mustContain(t, "get-field status", out, "from-inside")
	// ...but not for one that is not listed: the CLI fails and the value
	// is unchanged.
	out = harness.RunCommand(t, admin.Client, id, 30, "knot agent set-field note changed 2>&1; echo rc=$?")
	if strings.Contains(out, "rc=0") || strings.Contains(out, "Custom field set.") {
		t.Fatalf("set-field reported success for an unlisted field: %s", out)
	}
	if field, _, err := admin.Client.GetSpaceCustomField(ctxF, id, "note"); err != nil || field.Value != "unchanged" {
		t.Fatalf("note after a refused set-field: %+v, %v", field, err)
	}
	out = harness.RunCommand(t, admin.Client, id, 30, "knot agent get-field note 2>&1; echo rc=$?")
	if strings.Contains(out, "unchanged") {
		t.Fatalf("get-field read an unlisted field: %s", out)
	}
	// The owner sets any field from outside.
	if _, err := admin.Client.SetSpaceCustomField(ctxF, id, "note", "from-outside"); err != nil {
		t.Fatalf("owner set note: %v", err)
	}

	// Port forwards and tunnels cannot be set up from inside.
	out = harness.RunCommand(t, admin.Client, id, 30, "knot port forward 9001 other 8080 2>&1; echo rc=$?")
	mustContain(t, "in-space port forward", out, forwardRefusal)
	out = harness.RunCommand(t, admin.Client, id, 30, "knot tunnel http 8080 it-iso 2>&1; echo rc=$?")
	mustContain(t, "in-space tunnel", out, forwardRefusal)

	// Events are refused when the template does not enable them: the agent
	// forwards the event and passes on the server's refusal, which knot
	// event and knot.event report. Nothing reaches the owner's sinks.
	sink := newEventSink(t, admin.Client, admin.Id)
	out = harness.RunCommand(t, admin.Client, id, 30, "knot event it.restricted.off '{}' 2>&1; echo rc=$?")
	mustContain(t, "in-space event", out, eventRefusal)
	mustContain(t, "in-space event", out, "rc=1")
	out = harness.RunCommand(t, admin.Client, id, 60, emitEventPy+"knot run-script /tmp/emit.py it.restricted.off.script 2>&1; echo rc=$?")
	mustContain(t, "in-space knot.event", out, eventRefusal)
	if strings.Contains(out, "rc=0") || strings.Contains(out, "emitted") {
		t.Fatalf("knot.event reported a refused event as emitted: %s", out)
	}

	// With events: true the same event is raised, as from an ordinary space.
	evTpl, err := harness.CreateTemplate(s, admin.Client, uniqueName("it_iso_ev_tpl"), harness.TemplateOptions{
		Image: img, Restricted: true, Events: true, Mounts: restrictedMounts(),
	})
	if err != nil {
		t.Fatal(err)
	}
	evId := harness.CreateSpace(t, admin.Client, "it-iso-ev", evTpl, admin.Id)
	t.Cleanup(func() { harness.DeleteSpaceAndWait(t, admin.Client, evId) })
	harness.WaitForSpaceReady(t, s, admin.Client, evId)
	out = harness.RunCommand(t, admin.Client, evId, 30, "knot event it.restricted.on '{}' 2>&1; echo rc=$?")
	mustContain(t, "in-space event with events: true", out, "Event 'custom.it.restricted.on' emitted.")
	mustContain(t, "in-space event with events: true", out, "rc=0")
	out = harness.RunCommand(t, admin.Client, evId, 60, emitEventPy+"knot run-script /tmp/emit.py it.restricted.on.script 2>&1; echo rc=$?")
	mustContain(t, "in-space knot.event with events: true", out, "emitted")
	mustContain(t, "in-space knot.event with events: true", out, "rc=0")
	if !waitForCond(30, func() bool {
		got := sink.received()
		return slices.Contains(got, "custom.it.restricted.on") && slices.Contains(got, "custom.it.restricted.on.script")
	}) {
		t.Fatalf("the sink did not receive the events: %v", sink.received())
	}
	for _, typ := range sink.received() {
		if strings.HasPrefix(typ, "custom.it.restricted.off") {
			t.Fatalf("a refused event reached the sink: %v", sink.received())
		}
	}
	harness.DeleteSpaceAndWait(t, admin.Client, evId)

	// MCP and the space note are refused from inside with the API refusal;
	// knot mcp says so on stderr, leaving its protocol stream empty.
	out = harness.RunCommand(t, admin.Client, id, 30, "knot mcp </dev/null 2>&1 >/tmp/mcp.out; echo rc=$?; echo stdout=$(wc -c </tmp/mcp.out)")
	mustContain(t, "in-space mcp", out, restrictedRefusal)
	mustContain(t, "in-space mcp", out, "rc=1")
	mustContain(t, "in-space mcp", out, "stdout=0")
	out = harness.RunCommand(t, admin.Client, id, 30, "knot agent set-note x 2>&1; echo rc=$?")
	mustContain(t, "in-space set-note", out, restrictedRefusal)
	mustContain(t, "in-space set-note", out, "rc=1")

	// A normal space with web services, and one in the restricted space.
	normalTpl, err := harness.CreateTemplate(s, admin.Client, uniqueName("it_iso_normal"), harness.TemplateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	bName := "it-iso-b"
	bId := harness.CreateSpace(t, admin.Client, bName, normalTpl, admin.Id)
	t.Cleanup(func() { harness.DeleteSpaceAndWait(t, admin.Client, bId) })
	harness.WaitForSpaceReady(t, s, admin.Client, bId)
	serve := func(spaceId, port, text string) {
		harness.RunCommand(t, admin.Client, spaceId, 30, "sh", "-c", "mkdir -p /tmp/www"+port+" && echo "+text+" > /tmp/www"+port+"/index.html && "+
			"cd /tmp/www"+port+" && (nohup python3 -m http.server "+port+" >/dev/null 2>&1 &)")
	}
	serve(bId, "8080", "service-b")
	serve(bId, "8081", "service-b-private")
	serve(id, "8080", "service-iso")

	// Code in the space can read the space's own credential from the
	// agent's command socket. With it, or with the owner's personal token
	// pasted into the space (the request still arrives through the space's
	// channel), the knot API is refused but for the space's short list.
	personal := `{"Authorization": "Bearer ` + admin.Token + `"}`
	pyAttack := spaceCredentialPy
	out = harness.RunCommand(t, admin.Client, id, 90, pyAttack+`
call("POST", "/api/tokens", {"name": "x"})
call("GET", "/api/tokens", None, `+personal+`)
call("GET", "/api/users/whoami", None, `+personal+`)
call("GET", "/api/spaces/" + me)
call("PUT", "/api/spaces/" + me, {"name": "it-iso", "template_id": "`+normalTpl+`"})
call("POST", "/api/spaces", {"name": "it-iso-escape", "template_id": "`+normalTpl+`"})
call("POST", "/api/spaces/`+bId+`/run-command", {"command": "id", "timeout": 10})
call("POST", "/space-io/" + me + "/port/forward", {"local_port": 9300, "space": "`+bName+`", "remote_port": 8080})
call("GET", "/proxy/spaces/`+bName+`/port/8081")
call("POST", "/mcp", {"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, {"Accept": "application/json, text/event-stream"})
call("PUT", "/api/spaces/" + me + "/custom-field", {"name": "note", "value": "x"})
call("PUT", "/api/spaces/" + me + "/custom-field", {"name": "status", "value": "via-api"})
call("GET", "/api/spaces/" + me + "/restrictions", None, `+personal+`)
PY`)
	refused := " 403 {\"error\":\"" + restrictedRefusal
	for _, want := range []string{
		"POST /api/tokens" + refused,
		"GET /api/tokens" + refused,
		"GET /api/users/whoami" + refused,
		"GET /api/spaces/" + id + refused,
		"PUT /api/spaces/" + id + refused,
		"POST /api/spaces" + refused,
		"POST /api/spaces/" + bId + "/run-command" + refused,
		"/port/forward" + refused,
		"GET /proxy/spaces/" + bName + "/port/8081" + refused,
		"POST /mcp" + refused,
		"/custom-field 403 {\"error\":\"this space is restricted: custom field \\\"note\\\" is not one it may update",
		"/custom-field 200",
		"/restrictions 200",
	} {
		mustContain(t, "from inside", out, want)
	}

	// knot.space finds this space without a name, though whoami is refused:
	// restrictions() reads it and restrict() gets the server's refusal. Run
	// from a shell the agent started (which has KNOT_API_PORT) and as from
	// one it did not.
	out = harness.RunCommand(t, admin.Client, id, 90, `cat > /tmp/restrict.py <<'PY'
import knot.space
def show():
    r = knot.space.restrictions()
    print("space=" + r["space_id"], "locked=" + str(r["locked"]), "allow=" + str("allowed.invalid:443" in r["template_restrictions"]["allow"]))
show()
try:
    knot.space.restrict(lock=True)
    print("restricted")
except Exception as e:
    print("refused: " + str(e))
show()
PY
echo port=$KNOT_API_PORT
knot run-script /tmp/restrict.py 2>&1; echo rc=$?
env -u KNOT_API_PORT knot run-script /tmp/restrict.py 2>&1; echo rc=$?
`)
	mustContain(t, "agent's environment", out, "port=12201")
	// Two runs, each reading the restrictions before and after the refusal.
	for want, n := range map[string]int{"space=" + id + " locked=False allow=True": 4, "refused: ": 2, restrictedRefusal: 2, "rc=0": 2} {
		if strings.Count(out, want) != n {
			t.Fatalf("knot.space without a name: want %d of %q in: %s", n, want, out)
		}
	}

	// The server URL is served in process, never dialled: whatever Host or
	// TLS server name the space sends, it gets this server's API. The
	// server here listens without TLS, so a TLS client reaching it at all
	// shows the connection was not piped to the listener.
	out = harness.RunCommand(t, admin.Client, id, 30,
		`curl -s -o /dev/null -w 'plain=%{http_code}\n' -x http://127.0.0.1:3128 -H 'Host: space--8080.iso-wild.invalid' "$KNOT_SERVER/health"; `+
			`hp=${KNOT_SERVER#http://}; curl -sk -o /dev/null -w 'tls=%{http_code}\n' -x http://127.0.0.1:3128 --connect-to "space--8080.iso-wild.invalid:443:$hp" https://space--8080.iso-wild.invalid/health || true`)
	mustContain(t, "virtual host over plain HTTP", out, "plain=200")
	mustContain(t, "virtual host over TLS", out, "tls=200")

	// File storage: a restricted space reaches no bucket until the owner
	// grants it one, read-only here.
	bucket := strings.ReplaceAll(strings.ToLower(uniqueName("itiso")), "_", "-")
	ctxB, cancelB := testCtx(60)
	defer cancelB()
	if _, err := admin.Client.CreateFileBucket(ctxB, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	out = harness.RunCommand(t, admin.Client, id, 60, "knot file ls "+bucket+": 2>&1; echo rc=$?")
	if strings.Contains(out, "rc=0") {
		t.Fatalf("restricted space listed a bucket it was not granted: %s", out)
	}
	out = harness.RunCommand(t, admin.Client, id, 60, "knot file bucket create it-iso-own 2>&1; echo rc=$?")
	if strings.Contains(out, "rc=0") {
		t.Fatalf("restricted space created a bucket: %s", out)
	}
	if _, _, err := admin.Client.RestrictSpace(ctxB, id, &apiclient.SpaceRestrictRequest{
		SetBuckets: true, Buckets: []apiclient.SpaceRestrictBucket{{Name: bucket}},
	}); err != nil {
		t.Fatalf("grant the bucket: %v", err)
	}
	out = harness.RunCommand(t, admin.Client, id, 60,
		"cd /tmp && echo hello > h.txt && knot file cp h.txt "+bucket+":/h.txt 2>&1 && knot file ls "+bucket+": 2>&1 && knot file cat "+bucket+":/h.txt 2>&1")
	mustContain(t, "knot file on a granted bucket", out, "hello")

	// Only the owner sets the bucket list: a user the space is shared with
	// is refused and the grant stays as it was.
	sharedUser, err := harness.CreateUser(s, admin, uniqueName("it-iso-shared"), harness.TesterPermissions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Client.AddShare(ctxB, id, sharedUser.Id); err != nil {
		t.Fatalf("share the space: %v", err)
	}
	if _, code, err := sharedUser.Client.RestrictSpace(ctxB, id, &apiclient.SpaceRestrictRequest{SetBuckets: true}); err == nil || code != 403 {
		t.Fatalf("shared user set the bucket list: %d %v", code, err)
	}
	if res, _, err := admin.Client.GetSpaceRestrictions(ctxB, id); err != nil || !res.LimitBuckets || len(res.Buckets) != 1 {
		t.Fatalf("grants after a shared user's refused set_buckets: %+v %v", res, err)
	}
	// Nor may it lift the restrictions, which takes the grants with them.
	if _, code, err := sharedUser.Client.ClearSpaceRestrictions(ctxB, id); err == nil || code != 403 {
		t.Fatalf("shared user lifted the restrictions: %d %v", code, err)
	}
	if res, _, err := admin.Client.GetSpaceRestrictions(ctxB, id); err != nil || !res.LimitBuckets || len(res.Buckets) != 1 {
		t.Fatalf("grants after a shared user's refused lift: %+v %v", res, err)
	}

	// Access into the space from outside works as for any space: the web
	// terminal and the log stream over websockets, and SSH through the
	// server's SSH proxy (as knot forward ssh uses), with a command, a
	// local port forward (ssh -L) and the egress limits unchanged.
	wsBase := admin.Client.GetWebSocketURL()
	// The terminal is offered once the agent has reported it, which can
	// come a moment after it first answers commands.
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		ctx, cancel := testCtx(10)
		sp, _, err := admin.Client.GetSpace(ctx, id)
		cancel()
		if err == nil && sp != nil && sp.HasTerminal {
			break
		}
	}
	ctxW, cancelW := testCtx(60)
	defer cancelW()
	term, _, err := wsDial(ctxW, admin.Token, wsBase+"/proxy/spaces/"+id+"/terminal/bash")
	if err != nil {
		t.Fatalf("web terminal into the restricted space: %v", err)
	}
	term.WriteMessage(websocket.TextMessage, []byte("echo TERM-$((6*7))\n"))
	termOut := ""
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline) && !strings.Contains(termOut, "TERM-42"); {
		term.SetReadDeadline(deadline)
		_, data, err := term.ReadMessage()
		if err != nil {
			break
		}
		termOut += string(data)
	}
	term.Close()
	mustContain(t, "web terminal into the restricted space", termOut, "TERM-42")
	logs, _, err := wsDial(ctxW, admin.Token, wsBase+"/logs/"+id+"/stream")
	if err != nil {
		t.Fatalf("log stream of the restricted space: %v", err)
	}
	logs.SetReadDeadline(time.Now().Add(20 * time.Second))
	if _, _, err := logs.ReadMessage(); err != nil {
		t.Fatalf("log stream of the restricted space sent nothing: %v", err)
	}
	logs.Close()

	_, sshKey, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := ssh.NewSignerFromKey(sshKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.Client.UpdateOwnSSHPublicKey(ctxW, &apiclient.UpdateOwnSSHPublicKeyRequest{
		SSHPublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))),
	}); err != nil {
		t.Fatalf("set SSH key: %v", err)
	}
	sshAddr := wsTCPListener(t, admin.Token, wsBase+"/proxy/spaces/"+isoName+"/ssh/")
	var sshClient *ssh.Client
	if !waitForCond(60, func() bool {
		sshClient, err = ssh.Dial("tcp", sshAddr, &ssh.ClientConfig{
			User:            admin.Username,
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
			HostKeyCallback: ssh.InsecureIgnoreHostKey(),
			Timeout:         10 * time.Second,
		})
		return err == nil
	}) {
		t.Fatalf("SSH into the restricted space: %v", err)
	}
	defer sshClient.Close()
	sess, err := sshClient.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	sshOut, _ := sess.CombinedOutput("ls /sys/class/net; curl -s -o /dev/null -w 'connect=%{http_connect}\\n' https://example.com/ || true")
	sess.Close()
	mustContain(t, "SSH command in the restricted space", string(sshOut), "lo")
	mustContain(t, "SSH session keeps the egress limits", string(sshOut), "connect=403")
	if strings.Contains(string(sshOut), "eth0") {
		t.Fatalf("SSH session sees a network device: %s", sshOut)
	}
	if fwd, err := sshClient.Dial("tcp", "127.0.0.1:8080"); err != nil {
		t.Fatalf("ssh -L into the restricted space: %v", err)
	} else {
		fwd.SetDeadline(time.Now().Add(10 * time.Second))
		fmt.Fprintf(fwd, "GET / HTTP/1.0\r\nHost: localhost\r\n\r\n")
		body, _ := io.ReadAll(fwd)
		fwd.Close()
		mustContain(t, "ssh -L into the restricted space", string(body), "service-iso")
	}

	// Port forwards set up from outside, with the user's credential: the
	// restricted space to the normal one, and the reverse. The server
	// records the restricted space's forward, asked for without persistent
	// as temporary.
	ctxP, cancelP := testCtx(60)
	defer cancelP()
	if _, err := admin.Client.ForwardPort(ctxP, id, &apiclient.PortForwardRequest{LocalPort: 9100, Space: bName, RemotePort: 8080}); err != nil {
		t.Fatalf("forward from the restricted space: %v", err)
	}
	if _, err := admin.Client.ForwardPort(ctxP, bId, &apiclient.PortForwardRequest{LocalPort: 9200, Space: isoName, RemotePort: 8080}); err != nil {
		t.Fatalf("forward into the restricted space: %v", err)
	}
	fetch := func(spaceId, port string) string {
		out, _ := harness.TryRunCommand(admin.Client, spaceId, 20, "curl -s --max-time 5 http://127.0.0.1:"+port+"/ || echo fetch-failed")
		return out
	}
	if !waitForCond(30, func() bool { return strings.Contains(fetch(id, "9100"), "service-b") }) {
		t.Fatalf("restricted -> normal forward carried no traffic: %s", fetch(id, "9100"))
	}
	if !waitForCond(30, func() bool { return strings.Contains(fetch(bId, "9200"), "service-iso") }) {
		t.Fatalf("normal -> restricted forward carried no traffic: %s", fetch(bId, "9200"))
	}
	if list, _, err := admin.Client.ListPorts(ctxP, id); err != nil || len(list.Forwards) != 1 || list.Forwards[0].Persistent {
		t.Fatalf("list of the restricted space's forwards, want one temporary: %+v, %v", list, err)
	}
	// The restricted space reaches only the forwarded port of the other
	// space.
	out = harness.RunCommand(t, admin.Client, id, 30, pyAttack+`
call("GET", "/proxy/spaces/`+bName+`/port/8080")
call("GET", "/proxy/spaces/`+bName+`/port/8081")
call("GET", "/proxy/spaces/`+bName+`/port/22")
PY`)
	if strings.Contains(out, "/port/8080 403") {
		t.Fatalf("the forwarded port was refused: %s", out)
	}
	mustContain(t, "unforwarded port", out, "/port/8081"+refused)
	mustContain(t, "unforwarded port", out, "/port/22"+refused)

	// A template forward into a restricted space works.
	fwdTpl, err := harness.CreateTemplate(s, admin.Client, uniqueName("it_iso_fwdtpl"), harness.TemplateOptions{
		PortForwards: []model.PortForwardEntry{{LocalPort: 9101, Space: isoName, RemotePort: 8080}},
	})
	if err != nil {
		t.Fatalf("template with a forward into a restricted space: %v", err)
	}
	normalId := harness.CreateSpace(t, admin.Client, "it-iso-fwd-src", fwdTpl, admin.Id)
	t.Cleanup(func() { harness.DeleteSpaceAndWait(t, admin.Client, normalId) })
	harness.WaitForSpaceReady(t, s, admin.Client, normalId)
	if !waitForCond(30, func() bool { return strings.Contains(fetch(normalId, "9101"), "service-iso") }) {
		t.Fatalf("template forward into the restricted space carried no traffic: %s", fetch(normalId, "9101"))
	}

	// One space holding many silent relay connections must not keep
	// another space's agent from registering (relay limits are per
	// source). The abuser keeps 200 connections open, reopening them as
	// the relay drops them after its preamble timeout. Apple containers
	// cannot open relay connections (the server dials in, at most 64 per
	// space; unit tested), so there the second space just registers.
	laterId := harness.CreateSpace(t, admin.Client, "it-iso-later", isoTpl, admin.Id)
	t.Cleanup(func() { harness.DeleteSpaceAndWait(t, admin.Client, laterId) })
	if cfg.Runtime != "apple" {
		harness.RunCommand(t, admin.Client, id, 30, `cat > /tmp/hog.py <<'PY'
import socket, time
socks = []
end = time.time() + 240
while time.time() < end:
    socks = [s for s in socks if s.fileno() >= 0]
    while len(socks) < 200:
        try:
            s = socket.socket(socket.AF_UNIX); s.connect("/run/knot/agent.sock"); socks.append(s)
        except OSError:
            time.sleep(0.05); break
    for s in list(socks):
        s.setblocking(False)
        try:
            if s.recv(64) == b"":
                s.close(); socks.remove(s)
        except BlockingIOError:
            pass
        except OSError:
            s.close(); socks.remove(s)
    time.sleep(0.2)
PY
nohup python3 /tmp/hog.py >/dev/null 2>&1 &
echo started`)
		t.Cleanup(func() { harness.TryRunCommand(admin.Client, id, 10, "pkill -f /tmp/hog.py || true") })
	}
	harness.WaitForSpaceReady(t, s, admin.Client, laterId)
	if cfg.Runtime != "apple" && !strings.Contains(s.LogTail(400), "too many connections from this source") {
		t.Log("note: the relay log shows no per-source refusal yet")
	}

	// After a server restart the restricted space reconnects (while the
	// abuser still holds its connections), its custom field is kept, and
	// the forwards set up from outside still work: the agent kept running
	// them, so even the temporary one keeps its grant.
	if err := s.Restart(); err != nil {
		t.Fatal(err)
	}
	reconnected := waitForCond(120, func() bool {
		out, err := harness.TryRunCommand(admin.Client, laterId, 10, "echo reconnected")
		return err == nil && strings.Contains(out, "reconnected")
	})
	if !reconnected {
		t.Fatalf("restricted space did not reconnect while another space hogged the relay\n%s", s.LogTail(80))
	}
	if !waitForCond(90, func() bool { return strings.Contains(fetch(id, "9100"), "service-b") }) {
		t.Fatalf("restricted -> normal forward did not come back after a restart: %s", fetch(id, "9100"))
	}
	if !waitForCond(60, func() bool { return strings.Contains(fetch(bId, "9200"), "service-iso") }) {
		t.Fatalf("normal -> restricted forward did not come back after a restart: %s", fetch(bId, "9200"))
	}
	ctxR, cancelR := testCtx(30)
	defer cancelR()
	if field, _, err := admin.Client.GetSpaceCustomField(ctxR, id, "status"); err != nil || field.Value != "via-api" {
		t.Fatalf("status after a restart: %+v, %v", field, err)
	}
	// The restart does not lift the rule: still refused from inside.
	out = harness.RunCommand(t, admin.Client, id, 30, pyAttack+`
call("GET", "/api/spaces/" + me)
PY`)
	mustContain(t, "after a restart", out, "GET /api/spaces/"+id+refused)

	// Stopping it from inside is refused, and it keeps running.
	out = harness.RunCommand(t, admin.Client, id, 30, "knot port stop 9100 2>&1; echo rc=$?")
	mustContain(t, "in-space port stop", out, forwardRefusal)
	if !strings.Contains(fetch(id, "9100"), "service-b") {
		t.Fatalf("the forward stopped after a refused in-space stop")
	}

	// Stopping the forward from outside removes the grant.
	if _, err := admin.Client.StopPort(ctxR, id, &apiclient.PortStopRequest{LocalPort: 9100}); err != nil {
		t.Fatalf("stop the forward from outside: %v", err)
	}
	out = harness.RunCommand(t, admin.Client, id, 30, pyAttack+`
call("GET", "/proxy/spaces/`+bName+`/port/8080")
PY`)
	mustContain(t, "stopped forward", out, "/port/8080"+refused)

	// Forwards applied from outside are recorded by the server and grant
	// their port.
	ctxA, cancelA := testCtx(60)
	defer cancelA()
	applied, _, err := admin.Client.ApplyPorts(ctxA, id, &apiclient.PortApplyRequest{Forwards: []apiclient.PortForwardRequest{
		{LocalPort: 9300, Space: bName, RemotePort: 8080},
	}})
	if err != nil || len(applied.Errors) != 0 {
		t.Fatalf("apply forwards: %+v, %v", applied, err)
	}
	if !waitForCond(30, func() bool { return strings.Contains(fetch(id, "9300"), "service-b") }) {
		t.Fatalf("applied forward carried no traffic: %s", fetch(id, "9300"))
	}
	if list, _, err := admin.Client.ListPorts(ctxA, id); err != nil || len(list.Forwards) != 1 || list.Forwards[0].Persistent {
		t.Fatalf("forwards after apply, want one temporary: %+v, %v", list, err)
	}
	admin.Client.StopPort(ctxA, id, &apiclient.PortStopRequest{LocalPort: 9300})

	// A temporary forward lasts while it runs: it grants its port, and is
	// gone, grant and all, after the space restarts; a persistent one is
	// kept and restored.
	ctxT, cancelT := testCtx(600)
	defer cancelT()
	if _, err := admin.Client.ForwardPort(ctxT, id, &apiclient.PortForwardRequest{LocalPort: 9400, Space: bName, RemotePort: 8080, Persistent: true}); err != nil {
		t.Fatalf("persistent forward from the restricted space: %v", err)
	}
	if _, err := admin.Client.ForwardPort(ctxT, id, &apiclient.PortForwardRequest{LocalPort: 9500, Space: bName, RemotePort: 8081}); err != nil {
		t.Fatalf("temporary forward from the restricted space: %v", err)
	}
	if !waitForCond(30, func() bool {
		return strings.Contains(fetch(id, "9400"), "service-b") && strings.Contains(fetch(id, "9500"), "service-b-private")
	}) {
		t.Fatalf("forwards carried no traffic: %s / %s", fetch(id, "9400"), fetch(id, "9500"))
	}
	persistence := func() map[uint16]bool {
		list, _, err := admin.Client.ListPorts(ctxT, id)
		if err != nil {
			t.Fatalf("list forwards: %v", err)
		}
		m := map[uint16]bool{}
		for _, f := range list.Forwards {
			m[f.LocalPort] = f.Persistent
		}
		return m
	}
	if got := persistence(); len(got) != 2 || !got[9400] || got[9500] {
		t.Fatalf("forwards before the restart, want 9400 persistent and 9500 temporary: %v", got)
	}
	out = harness.RunCommand(t, admin.Client, id, 30, pyAttack+`
call("GET", "/proxy/spaces/`+bName+`/port/8081")
PY`)
	if strings.Contains(out, "/port/8081 403") {
		t.Fatalf("the temporary forward's port was refused: %s", out)
	}
	harness.RunCommand(t, admin.Client, id, 30, "touch /tmp/before-restart")
	if code, err := admin.Client.RestartSpace(ctxT, id); err != nil {
		t.Fatalf("restart the restricted space: %v (status %d)", err, code)
	}
	if !waitForCond(180, func() bool {
		out, err := harness.TryRunCommand(admin.Client, id, 10, "test -e /tmp/before-restart || echo restarted")
		return err == nil && strings.Contains(out, "restarted")
	}) {
		t.Fatalf("the restricted space did not restart\n%s", s.LogTail(80))
	}
	harness.WaitForSpaceReady(t, s, admin.Client, id)
	if !waitForCond(60, func() bool { return strings.Contains(fetch(id, "9400"), "service-b") }) {
		t.Fatalf("persistent forward did not come back after the space restarted: %s", fetch(id, "9400"))
	}
	if got := persistence(); len(got) != 1 || !got[9400] {
		t.Fatalf("forwards after the restart, want only 9400, persistent: %v", got)
	}
	if out := fetch(id, "9500"); strings.Contains(out, "service-b-private") {
		t.Fatalf("temporary forward still runs after the space restarted: %s", out)
	}
	out = harness.RunCommand(t, admin.Client, id, 30, pyAttack+`
call("GET", "/proxy/spaces/`+bName+`/port/8081")
call("GET", "/proxy/spaces/`+bName+`/port/8080")
PY`)
	mustContain(t, "temporary forward after a restart", out, "/port/8081"+refused)
	if strings.Contains(out, "/port/8080 403") {
		t.Fatalf("the persistent forward's port was refused after the restart: %s", out)
	}
	admin.Client.StopPort(ctxT, id, &apiclient.PortStopRequest{LocalPort: 9400})

	if cfg.Runtime == "apple" {
		appleRestrictedChecks(t, s, admin, img, laterId)
	}
}

// appleRestrictedChecks covers what is particular to restricted Apple
// containers: the container's own stop and start (the published socket
// comes back and the server dials it again), knot stopping and starting the
// space (the container is removed and recreated, the host files with it),
// and a template that allows nothing.
func appleRestrictedChecks(t *testing.T, s *harness.Server, admin *harness.User, img, laterId string) {
	t.Helper()
	ctx, cancel := testCtx(60)
	defer cancel()
	space, _, err := admin.Client.GetSpace(ctx, laterId)
	if err != nil {
		t.Fatal(err)
	}
	name := admin.Username + "-" + space.Name
	if out, err := exec.Command("container", "stop", name).CombinedOutput(); err != nil {
		t.Fatalf("container stop %s: %v %s", name, err, out)
	}
	if out, err := exec.Command("container", "start", name).CombinedOutput(); err != nil {
		t.Fatalf("container start %s: %v %s", name, err, out)
	}
	if !waitForCond(120, func() bool {
		out, err := harness.TryRunCommand(admin.Client, laterId, 10, "echo back")
		return err == nil && strings.Contains(out, "back")
	}) {
		t.Fatalf("restricted Apple space did not reconnect after container stop and start\n%s", s.LogTail(60))
	}

	harness.StopSpaceAndWait(t, admin.Client, laterId)
	if out, _ := exec.Command("container", "inspect", name).CombinedOutput(); !strings.Contains(strings.ToLower(string(out)), "not found") {
		t.Fatalf("container %s left after the space stopped: %s", name, out)
	}
	ctxS, cancelS := testCtx(60)
	defer cancelS()
	if _, err := admin.Client.StartSpace(ctxS, laterId); err != nil {
		t.Fatalf("start again: %v", err)
	}
	harness.WaitForSpaceReady(t, s, admin.Client, laterId)
	out := harness.RunCommand(t, admin.Client, laterId, 30, "ls /sys/class/net")
	if strings.TrimSpace(out) != "lo" {
		t.Fatalf("restarted restricted Apple space has network devices: %q", out)
	}

	// restrictions: {} reaches nothing but the knot server.
	noneTpl, err := harness.CreateTemplate(s, admin.Client, uniqueName("it_iso_none"), harness.TemplateOptions{
		Image: img, Restricted: true, Mounts: restrictedMounts(),
	})
	if err != nil {
		t.Fatal(err)
	}
	noneId := harness.CreateSpace(t, admin.Client, "it-iso-none", noneTpl, admin.Id)
	t.Cleanup(func() { harness.DeleteSpaceAndWait(t, admin.Client, noneId) })
	harness.WaitForSpaceReady(t, s, admin.Client, noneId)
	out = harness.RunCommand(t, admin.Client, noneId, 60,
		"curl -s -o /dev/null -w 'example=%{http_connect}\n' https://example.com/ || true; "+
			"curl -s -o /dev/null -w 'direct=%{http_code}\n' --noproxy '*' --max-time 5 https://1.1.1.1/ || true; "+
			"curl -s -o /dev/null -w 'knot=%{http_code}\n' \"$KNOT_SERVER/health\" || true")
	mustContain(t, "restrictions: {} refuses", out, "example=403")
	mustContain(t, "restrictions: {} has no direct route", out, "direct=000")
	mustContain(t, "restrictions: {} still reaches knot", out, "knot=200")
}
