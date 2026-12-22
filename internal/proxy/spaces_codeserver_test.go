package proxy

import (
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	_ "unsafe" // for go:linkname

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"

	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/agentapi/agentproxy"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util/crypt"
	"github.com/paularlott/knot/internal/util/hostlabel"
)

// The agents' sessions, which only a registered agent is otherwise added to.
//
//go:linkname agentSessions github.com/paularlott/knot/internal/agentapi/agent_server.sessions
var agentSessions map[string]*agent_server.Session

type quietTransport struct{ service.Transport }

func (quietTransport) GossipSession(*model.Session) {}
func (quietTransport) GossipToken(*model.Token)     {}

type codeServerFixture struct {
	t                       *testing.T
	owner, shared, stranger *model.User
	noPermission            *model.User
	space                   *model.Space
	knot                    *httptest.Server // answers for every host
	served                  atomic.Int32     // requests that reached the space
	seen                    atomic.Pointer[http.Request]
}

// newCodeServerFixture is a server with a wildcard domain and a space whose
// agent has a stand-in code-server, which checks Origin as the real one does.
func newCodeServerFixture(t *testing.T, change ...func(owner *model.User)) *codeServerFixture {
	t.Helper()
	cfg := withVNCConfig(t)
	cfg.URL, cfg.Zone = "http://knot.example.com", "zone"
	cfg.BadgerDB = config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}
	prevTransport, prevUsers := service.GetTransport(), middleware.HasUsers
	service.SetTransport(quietTransport{})
	middleware.HasUsers = true
	t.Cleanup(func() {
		service.SetTransport(prevTransport)
		middleware.HasUsers = prevUsers
	})

	f := &codeServerFixture{t: t}
	role := &model.Role{Id: uuid.NewString(), Permissions: []uint16{model.PermissionUseCodeServer, model.PermissionUseVNC}}
	model.SaveRoleToCache(role)
	t.Cleanup(func() { model.DeleteRoleFromCache(role.Id) })
	db := database.GetInstance()
	newUser := func(roles ...string) *model.User {
		id := uuid.NewString()
		user := &model.User{Id: id, Username: "u" + id[:12], Email: id + "@t.local", Active: true, Roles: roles}
		if err := db.SaveUser(user, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteUser(user) })
		return user
	}
	f.owner, f.shared, f.stranger, f.noPermission = newUser(role.Id), newUser(role.Id), newUser(role.Id), newUser()
	for _, fn := range change {
		fn(f.owner)
		if err := db.SaveUser(f.owner, nil); err != nil {
			t.Fatal(err)
		}
	}

	// Long enough that its host must be shortened.
	f.space = model.NewSpace("Ticket123456-review-the-quarterly-report-and-sign-off-the-plan", "", f.owner.Id, "", "/bin/sh", &[]model.AltNameEntry{}, "", "", nil)
	f.share(f.shared, f.noPermission)

	codeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.served.Add(1)
		f.seen.Store(r.Clone(r.Context()))
		w.Header().Add("Set-Cookie", "__KNOT_WEBUI_SESSION=planted; Domain=example.com; Path=/api")
		w.Header().Add("Set-Cookie", "vscode=1; Path=/")
		if websocket.IsWebSocketUpgrade(r) {
			// As code-server does: the forwarded host, else Host.
			host := r.Header.Get("X-Forwarded-Host")
			if host == "" {
				host = r.Host
			}
			if o, _ := url.Parse(r.Header.Get("Origin")); o.Host != host {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			if conn, err := up.Upgrade(w, r, nil); err == nil {
				conn.WriteMessage(websocket.TextMessage, []byte("hello"))
				conn.Close()
			}
			return
		}
		io.WriteString(w, "code-server "+r.URL.RequestURI())
	}))
	t.Cleanup(codeServer.Close)
	_, port, _ := net.SplitHostPort(codeServer.Listener.Addr().String())

	serverEnd, agentEnd := net.Pipe()
	session := agent_server.NewSession(f.space.Id, "")
	session.HasCodeServer = true
	session.VNCHttpPort = 1
	session.HttpPorts = map[string]string{"8080": "8080"}
	session.MuxSession, _ = yamux.Server(serverEnd, nil)
	agent, _ := yamux.Client(agentEnd, nil)
	go func() {
		for {
			stream, err := agent.Accept()
			if err != nil {
				return
			}
			go func() {
				defer stream.Close()
				cmd, err := msg.ReadCommand(stream)
				if err == nil && cmd == byte(msg.CmdProxyHTTP) {
					err = msg.ReadMessage(stream, &msg.HttpPort{})
				}
				if err == nil {
					agentproxy.ProxyTcp(stream, port, nil)
				}
			}()
		}
	}()
	agentSessions[f.space.Id] = session
	t.Cleanup(func() {
		delete(agentSessions, f.space.Id)
		session.MuxSession.Close()
		agent.Close()
	})

	app := http.NewServeMux()
	Routes(app, cfg)
	wildcard := PortRoutes()
	f.knot = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "knot.example.com" {
			app.ServeHTTP(w, r)
			return
		}
		wildcard.ServeHTTP(w, r)
	}))
	t.Cleanup(f.knot.Close)
	return f
}

func (f *codeServerFixture) share(users ...*model.User) {
	f.t.Helper()
	f.space.Shares, f.space.SharedWithUserId = nil, ""
	for _, u := range users {
		f.space.Shares = append(f.space.Shares, u.Id)
	}
	if err := database.GetInstance().SaveSpace(f.space, nil); err != nil {
		f.t.Fatal(err)
	}
}

func (f *codeServerFixture) host(port string) string {
	return hostlabel.Label(f.owner.Username, f.space.Name, port) + ".knot.example.com"
}

func (f *codeServerFixture) oldURL() string {
	return "http://knot.example.com/proxy/spaces/" + f.space.Id + "/code-server/"
}

func (f *codeServerFixture) dial(string, string) (net.Conn, error) {
	return net.Dial("tcp", f.knot.Listener.Addr().String())
}

// browser is one signed in to knot as user, that keeps cookies by host.
func (f *codeServerFixture) browser(user *model.User) (*http.Client, *model.Session) {
	f.t.Helper()
	session := model.NewSession(httptest.NewRequest("GET", "/", nil), user.Id)
	if err := database.GetSessionStorage().SaveSession(session); err != nil {
		f.t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	jar.SetCookies(&url.URL{Scheme: "http", Host: "knot.example.com"}, []*http.Cookie{{Name: model.WebSessionCookie, Value: session.Id, Path: "/"}})
	return &http.Client{Jar: jar, Transport: &http.Transport{Dial: f.dial, DisableKeepAlives: true}}, session
}

func (f *codeServerFixture) get(c *http.Client, u string) (int, string, *http.Response) {
	f.t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), resp
}

// An old address ends, through the handoff, at the space's own host, and
// nothing from the space is served on knot's.
func TestCodeServerOldAddress(t *testing.T) {
	f := newCodeServerFixture(t)
	browser, _ := f.browser(f.owner)

	noFollow := *browser
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for path, want := range map[string]string{
		"":                    "/",
		"?folder=/home/x":     "/?folder=/home/x",
		"static/a.js":         "/static/a.js",
		"/evil.example.com":   "/",
		"%2Fevil.example.com": "/",
		"@evil.example.com":   "/@evil.example.com",
	} {
		code, body, resp := f.get(&noFollow, f.oldURL()+path)
		loc, _ := url.Parse(resp.Header.Get("Location"))
		if path == "/evil.example.com" && resp.Header.Get("Location") == "/proxy/spaces/"+f.space.Id+"/code-server/evil.example.com" {
			continue // the mux cleans the path first, on knot's own host
		}
		if code != http.StatusSeeOther || loc.Host != f.host("code") || loc.RequestURI() != want {
			t.Errorf("%q = %d to %s, want %s on %s", path, code, loc, want, f.host("code"))
		}
		if strings.Contains(body, "code-server /") {
			t.Errorf("%q served the space's page: %s", path, body)
		}
	}
	if n := f.served.Load(); n != 0 {
		t.Fatalf("the old address reached the space %d times", n)
	}

	code, body, resp := f.get(browser, f.oldURL()+"?folder=/home/x")
	if code != http.StatusOK || body != "code-server /?folder=/home/x" || resp.Request.URL.Host != f.host("code") {
		t.Fatalf("followed = %d %q at %s", code, body, resp.Request.URL)
	}

	// Someone it isn't shared with learns nothing of the space.
	stranger, _ := f.browser(f.stranger)
	if code, _, _ := f.get(stranger, f.oldURL()); code != http.StatusNotFound {
		t.Errorf("stranger = %d, want 404", code)
	}

	config.GetServerConfig().WildcardDomain = ""
	if code, body, _ := f.get(browser, f.oldURL()); code != http.StatusNotFound || !strings.Contains(body, "needs a wildcard domain") {
		t.Errorf("without a wildcard domain = %d %q", code, body)
	}
}

func TestCodeServerHost(t *testing.T) {
	f := newCodeServerFixture(t)
	page := "http://" + f.host("code") + "/"

	owner, session := f.browser(f.owner)
	code, body, resp := f.get(owner, page)
	if code != http.StatusOK || body != "code-server /" {
		t.Fatalf("owner = %d %q", code, body)
	}

	// The space can't set a cookie knot reads, nor see knot's.
	if got := resp.Header.Values("Set-Cookie"); len(got) != 1 || got[0] != "vscode=1; Path=/" {
		t.Errorf("Set-Cookie = %q", got)
	}
	f.get(owner, page)
	if got := f.seen.Load(); got.Header.Get("Cookie") != "vscode=1" || got.Host != f.host("code") {
		t.Errorf("the space got Cookie %q, Host %q", got.Header.Get("Cookie"), got.Host)
	}

	// A websocket from its own page passes code-server's origin check, even
	// behind a proxy that names another host, and one from elsewhere doesn't
	// reach it.
	pageURL, _ := url.Parse(page)
	dialer := websocket.Dialer{NetDial: f.dial, Jar: owner.Jar}
	conn, _, err := dialer.Dial("ws://"+f.host("code")+"/ws", http.Header{"Origin": {"http://" + f.host("code")}, "X-Forwarded-Host": {"proxy.internal"}})
	if err != nil {
		t.Fatalf("websocket: %v", err)
	}
	if _, m, err := conn.ReadMessage(); err != nil || string(m) != "hello" {
		t.Errorf("websocket said %q, %v", m, err)
	}
	conn.Close()
	before := f.served.Load()
	if _, resp, err := dialer.Dial("ws://"+f.host("code")+"/ws", http.Header{"Origin": {"http://mallory--web.knot.example.com"}}); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden || f.served.Load() != before {
		t.Errorf("websocket from another page: %v %v", resp, err)
	}

	// The two sign-in hosts of a space don't take each other's grants.
	key := config.GetServerConfig().EncryptionKey
	for _, h := range [][2]string{{"vnc", "code"}, {"code", "vnc"}} {
		for _, kind := range []string{crypt.VNCGrantCookie, crypt.VNCGrantHandoff} {
			sealed, _ := crypt.SealVNCGrant(key, f.host(h[0]), crypt.VNCGrant{Kind: kind, SessionId: session.Id, Expires: 1 << 40})
			r := httptest.NewRequest("GET", "http://"+f.host(h[1])+vncAuthPath+"?"+url.Values{"code": {sealed}}.Encode(), nil)
			want := http.StatusBadRequest
			if kind == crypt.VNCGrantCookie {
				r = httptest.NewRequest("GET", "http://"+f.host(h[1])+"/", nil)
				r.AddCookie(&http.Cookie{Name: vncGrantCookie, Value: sealed})
				want = http.StatusSeeOther // to sign in
			}
			w := httptest.NewRecorder()
			PortRoutes().ServeHTTP(w, r)
			if w.Code != want {
				t.Errorf("%s's %s on the %s host = %d, want %d", h[0], kind, h[1], w.Code, want)
			}
		}
	}

	// Who may use it, on every request.
	shared, _ := f.browser(f.shared)
	stranger, _ := f.browser(f.stranger)
	noPermission, _ := f.browser(f.noPermission)
	for name, tc := range map[string]struct {
		browser *http.Client
		want    int
	}{"shared with": {shared, 200}, "stranger": {stranger, 404}, "no permission": {noPermission, 403}} {
		if code, _, _ := f.get(tc.browser, page); code != tc.want {
			t.Errorf("%s = %d, want %d", name, code, tc.want)
		}
	}
	f.share()
	if code, _, _ := f.get(shared, page); code != http.StatusNotFound {
		t.Errorf("after the share is removed = %d, want 404", code)
	}

	// Signing out ends it.
	if len(owner.Jar.Cookies(pageURL)) == 0 {
		t.Fatal("the browser holds no grant")
	}
	session.IsDeleted = true
	if err := database.GetSessionStorage().SaveSession(session); err != nil {
		t.Fatal(err)
	}
	before = f.served.Load()
	if code, _, _ := f.get(owner, page); code == http.StatusOK || f.served.Load() != before {
		t.Errorf("signed out = %d, reached the space: %v", code, f.served.Load() != before)
	}
}

// A space of the viewer's own with the same name doesn't take the place of
// the one the host names.
func TestCodeServerHostNamesTheOwner(t *testing.T) {
	f := newCodeServerFixture(t)
	f.space.Name = "box"
	f.share(f.shared)
	own := model.NewSpace(f.space.Name, "", f.shared.Id, "", "/bin/sh", &[]model.AltNameEntry{}, "", "", nil)
	if err := database.GetInstance().SaveSpace(own, nil); err != nil {
		t.Fatal(err)
	}
	browser, _ := f.browser(f.shared)
	if code, body, _ := f.get(browser, "http://"+f.host("code")+"/"); code != http.StatusOK {
		t.Errorf("= %d %q, want the shared space's", code, body)
	}
}

// An unscoped token works on the sign-in hosts, but never reaches the space.
// Credentials that ApiAuth limits by path are refused, whatever the path.
func TestSignInHostTokens(t *testing.T) {
	f := newCodeServerFixture(t)
	db := database.GetInstance()
	cfg := config.GetServerConfig()

	restricted := model.NewSpace("restricted", "", f.owner.Id, "", "/bin/sh", &[]model.AltNameEntry{}, "", "", nil)
	restricted.Restrictions.Active = true
	if err := db.SaveSpace(restricted, nil); err != nil {
		t.Fatal(err)
	}
	agentToken, err := crypt.GenerateAgentToken(restricted.Id, f.owner.Id, cfg.Zone, cfg.EncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	token := func(scopes ...string) string {
		tok := model.NewToken("t", f.owner.Id)
		tok.Scopes = scopes
		if err := db.SaveToken(tok); err != nil {
			t.Fatal(err)
		}
		return tok.Id
	}

	for name, tc := range map[string]struct {
		token string
		want  int
	}{
		"API token":                {token(), http.StatusOK},
		"scoped token":             {token(model.ScopeFiles), http.StatusForbidden},
		"restricted space's agent": {agentToken, http.StatusForbidden},
	} {
		for _, kind := range []string{"code", "vnc"} {
			before := f.served.Load()
			r, _ := http.NewRequest("GET", "http://"+f.host(kind)+"/api/files/x", nil)
			r.Header.Set("Authorization", "Bearer "+tc.token)
			resp, err := (&http.Client{Transport: &http.Transport{Dial: f.dial}}).Do(r)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.want || (f.served.Load() != before) != (tc.want == http.StatusOK) {
				t.Errorf("%s on the %s host = %d, want %d", name, kind, resp.StatusCode, tc.want)
			}
			if tc.want == http.StatusOK && strings.Contains(f.seen.Load().Header.Get("Authorization"), tc.token) {
				t.Errorf("the space got the token on the %s host", kind)
			}
		}
	}
}

func TestCodeServerHostPort(t *testing.T) {
	for _, tc := range []struct{ url, wildcard, want string }{
		{"https://knot.example.com", "*.knot.example.com", "alice--box--code.knot.example.com"},
		{"https://knot.example.com:3000", "*.knot.example.com", "alice--box--code.knot.example.com:3000"},
		{"https://knot.example.com:3000", "*.knot.example.com:8443", "alice--box--code.knot.example.com:8443"},
	} {
		cfg := withVNCConfig(t)
		cfg.URL, cfg.WildcardDomain = tc.url, tc.wildcard
		got := codeServerHost(cfg, "Alice", "Box")
		if got != tc.want || !isSignInHost(cfg, got) {
			t.Errorf("%s, %s: %s, want %s", tc.url, tc.wildcard, got, tc.want)
		}
	}
}

// The hosts of an owner whose username has a dot work, for them and those
// they share with, and no kind of host can set a cookie knot reads.
func TestDottedUsernameHosts(t *testing.T) {
	f := newCodeServerFixture(t, func(owner *model.User) { owner.Username = owner.Username[:9] + ".Smith" })

	// The owner may have been added just after the users were last read.
	for i := 0; service.ResolveWebHostUser(hostlabel.UserPart(f.owner.Username)) == nil; i++ {
		if i > 100 {
			t.Fatal("the owner is never found")
		}
		time.Sleep(100 * time.Millisecond)
	}

	owner, _ := f.browser(f.owner)
	shared, _ := f.browser(f.shared)
	for name, browser := range map[string]*http.Client{"owner": owner, "shared with": shared} {
		for _, u := range []string{
			"http://" + f.host("8080") + "/",
			"http://" + f.host("vnc") + "/",
			"http://" + f.host("code") + "/",
			"http://" + hostlabel.DefaultLabel(f.owner.Username, f.space.Name) + ".knot.example.com/",
			f.oldURL(),
		} {
			code, body, resp := f.get(browser, u)
			if code != http.StatusOK || body != "code-server /" {
				t.Errorf("%s: %s = %d %q", name, u, code, body)
			}
			if got := resp.Header.Values("Set-Cookie"); len(got) != 1 || got[0] != "vscode=1; Path=/" {
				t.Errorf("%s: Set-Cookie = %q", u, got)
			}
		}
	}
	stranger, _ := f.browser(f.stranger)
	if code, _, _ := f.get(stranger, "http://"+f.host("code")+"/"); code != http.StatusNotFound {
		t.Errorf("stranger = %d, want 404", code)
	}
}
