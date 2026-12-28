package agent_server_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/proxy"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/web"
)

// connTransport has one other node, that serves KVM consoles and displays.
type connTransport struct {
	keysTransport
	node *gossip.Node
}

func (c connTransport) Nodes() []*gossip.Node             { return []*gossip.Node{c.node} }
func (connTransport) GossipAuditLog(*model.AuditLogEntry) {}
func (connTransport) LockResource(string) (string, error) { return "lock", nil }
func (connTransport) UnlockResource(string, string)       {}

// connFixture is a space with an agent, shared with ann and ben, and a server
// people connect to it through.
type connFixture struct {
	*keysFixture
	server *httptest.Server
}

func newConnFixture(t *testing.T) *connFixture {
	t.Helper()
	f := &connFixture{keysFixture: newKeysFixture(t)}
	cfg := config.GetServerConfig()
	cfg.WildcardDomain, cfg.URL, cfg.EncryptionKey = "*.apps.test", "http://knot.test", transferKey
	prevHasUsers := middleware.HasUsers
	middleware.HasUsers = true
	t.Cleanup(func() { middleware.HasUsers = prevHasUsers })
	db := database.GetInstance()

	// Everything but Manage Spaces
	role := model.NewRole("connections", []uint16{
		model.PermissionUseSSH, model.PermissionUseWebTerminal, model.PermissionUseCodeServer, model.PermissionUseVNC,
		model.PermissionUseLogs, model.PermissionRunCommands, model.PermissionCopyFiles, model.PermissionUseTunnels,
		model.PermissionExecuteScripts, model.PermissionExecuteOwnScripts, model.PermissionUseSpaces, model.PermissionTransferSpaces,
	}, "")
	model.SaveRoleToCache(role)
	for _, user := range []*model.User{f.owner, f.ann, f.ben} {
		user.Roles = []string{role.Id}
		if err := db.SaveUser(user, nil); err != nil {
			t.Fatal(err)
		}
	}

	hold := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { holdWebsocket(w, r) }))
	t.Cleanup(hold.Close)
	node := &gossip.Node{ID: gossip.NodeID(uuid.New())}
	node.Metadata = gossip.NewMetadata().SetString("api_endpoint", hold.URL)
	service.SetTransport(connTransport{node: node})
	if err := db.SaveCfgValue(&model.CfgValue{Name: "node_id", Value: "here"}); err != nil {
		t.Fatal(err)
	}

	template, err := db.GetTemplate(f.space.TemplateId)
	if err != nil {
		t.Fatal(err)
	}
	template.WithTerminal, template.WithVNC, template.WithRunCommand = true, true, true
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	f.space.Shares = []string{f.ann.Id, f.ben.Id}
	f.space.ContainerId, f.space.NodeId, f.space.IsDeployed = "vm", node.ID.String(), true
	f.saveSpace(t)

	f.connectAgent(t, f.space)

	router := http.NewServeMux()
	proxy.Routes(router, cfg)
	router.HandleFunc("GET /logs/{space_id}/stream", web.HandleLogsStream)
	router.HandleFunc("GET /space-io/{space_id}/run", web.HandleRunCommandStream)
	router.HandleFunc("GET /space-io/{space_id}/copy", web.HandleCopyFileStream)
	router.HandleFunc("GET /script/{space_id}", api.HandleExecuteScriptStream)
	router.HandleFunc("POST /run/{space_id}", api.HandleRunCommand)
	router.HandleFunc("POST /script/{space_id}", api.HandleExecuteScript)
	router.HandleFunc("DELETE /share/{space_id}", api.HandleSpaceRemoveShare)
	router.HandleFunc("POST /transfer/{space_id}", api.HandleSpaceTransfer)
	hosts := proxy.PortRoutes()
	var handlers sync.WaitGroup
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		// A browser has none, and is signed in by its cookies
		if id := r.Header.Get("X-Test-User"); id != "" {
			user, err := db.GetUser(id)
			if err != nil {
				t.Error(err)
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), "user", user))
		}
		if strings.HasSuffix(r.Host, ".apps.test") {
			hosts.ServeHTTP(w, r)
			return
		}
		router.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { // the clients' ends of the websockets are closed by now
		f.server.CloseClientConnections()
		handlers.Wait()
		f.server.Close()
	})
	return f
}

// connectAgent connects an agent that holds every stream it is sent open.
func (f *connFixture) connectAgent(t *testing.T, space *model.Space) {
	t.Helper()
	c1, c2 := net.Pipe()
	agent, err := yamux.Client(c2, nil)
	if err != nil {
		t.Fatal(err)
	}
	server, err := yamux.Server(c1, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server.Close()
		agent.Close()
	})
	session := agent_server.NewSession(space.Id, "")
	session.MuxSession, session.UserId = server, space.UserId
	session.SSHPort, session.VNCHttpPort, session.HasCodeServer, session.HasTerminal = 22, 5900, true, true
	session.HttpPorts = map[string]string{"8080": "web"}
	agent_server.AddSession(t, session)

	go func() {
		for {
			stream, err := agent.Accept()
			if err != nil {
				return
			}
			go func() {
				defer stream.Close()
				cmd, err := msg.ReadCommand(stream)
				if err != nil {
					return
				}
				switch cmd {
				case byte(msg.CmdCodeServer), byte(msg.CmdProxyVNC):
					http.Serve(&oneConn{conn: stream, done: make(chan struct{})}, http.HandlerFunc(holdHTTP))
				case byte(msg.CmdProxyHTTP):
					var port msg.HttpPort
					if msg.ReadMessage(stream, &port) == nil {
						http.Serve(&oneConn{conn: stream, done: make(chan struct{})}, http.HandlerFunc(holdHTTP))
					}
				case byte(msg.CmdUpdateAuthorizedKeys):
				default:
					io.Copy(io.Discard, stream)
				}
			}()
		}
	}()
}

// oneConn is a listener of a single connection.
type oneConn struct {
	conn net.Conn
	done chan struct{}
	used bool
}

func (l *oneConn) Accept() (net.Conn, error) {
	if l.used {
		<-l.done
		return nil, io.EOF
	}
	l.used = true
	return l.conn, nil
}
func (l *oneConn) Close() error   { return nil }
func (l *oneConn) Addr() net.Addr { return l.conn.LocalAddr() }

func holdWebsocket(w http.ResponseWriter, r *http.Request) {
	ws, err := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	for {
		if _, _, err := ws.ReadMessage(); err != nil {
			return
		}
	}
}

// holdHTTP answers a websocket, or a request it never finishes.
func holdHTTP(w http.ResponseWriter, r *http.Request) {
	if websocket.IsWebSocketUpgrade(r) {
		holdWebsocket(w, r)
		return
	}
	fmt.Fprintln(w, "started")
	w.(http.Flusher).Flush()
	<-r.Context().Done()
}

// conn is a connection someone has open; closed is closed when it ends.
type conn struct {
	name   string
	closed chan struct{}
}

func (f *connFixture) request(t *testing.T, user *model.User, method, path, host, body string) *http.Request {
	t.Helper()
	r, err := http.NewRequest(method, f.server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("X-Test-User", user.Id)
	r.Header.Set("Content-Type", "application/json")
	if host != "" {
		r.Host = host
		r.Header.Set("Authorization", "Bearer x")
	}
	return r
}

// do makes a request and returns its status.
func (f *connFixture) do(t *testing.T, user *model.User, method, path, body string) int {
	t.Helper()
	res, err := http.DefaultClient.Do(f.request(t, user, method, path, "", body))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

// dial opens a websocket, sending first if it isn't empty.
func (f *connFixture) dial(t *testing.T, user *model.User, name, path, host, first string) *conn {
	t.Helper()
	header := http.Header{"X-Test-User": {user.Id}}
	if host != "" {
		header.Set("Host", host)
		header.Set("Authorization", "Bearer x")
	}
	ws, res, err := websocket.DefaultDialer.Dial(strings.Replace(f.server.URL, "http", "ws", 1)+path, header)
	if err != nil {
		t.Fatalf("%s: %s: %v (%v)", user.Username, name, err, res)
	}
	if first != "" {
		if err := ws.WriteMessage(websocket.TextMessage, []byte(first)); err != nil {
			t.Fatal(err)
		}
	}
	return watch(t, user.Username+": "+name, ws)
}

// watch notes when a websocket is closed.
func watch(t *testing.T, name string, ws *websocket.Conn) *conn {
	t.Cleanup(func() { ws.Close() })
	c := &conn{name: name, closed: make(chan struct{})}
	go func() {
		defer close(c.closed)
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}()
	return c
}

// hold makes a request that doesn't finish by itself.
func (f *connFixture) hold(t *testing.T, user *model.User, name, method, path, host, body string) *conn {
	c := &conn{name: user.Username + ": " + name, closed: make(chan struct{})}
	r := f.request(t, user, method, path, host, body)
	go func() {
		defer close(c.closed)
		if res, err := http.DefaultClient.Do(r); err == nil {
			io.Copy(io.Discard, bufio.NewReader(res.Body))
			res.Body.Close()
		}
	}()
	return c
}

const codeHost = "owner--web--code.apps.test"

// browser is one signed in to knot as the user, that keeps cookies by host.
func (f *connFixture) browser(t *testing.T, user *model.User) *http.Client {
	t.Helper()
	session := model.NewSession(httptest.NewRequest(http.MethodGet, "/", nil), user.Id)
	if err := database.GetSessionStorage().SaveSession(session); err != nil {
		t.Fatal(err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	jar.SetCookies(&url.URL{Scheme: "http", Host: "knot.test"}, []*http.Cookie{{Name: model.WebSessionCookie, Value: session.Id, Path: "/"}})
	return &http.Client{Jar: jar, Transport: &http.Transport{Dial: f.dialServer, DisableKeepAlives: true}}
}

func (f *connFixture) dialServer(string, string) (net.Conn, error) {
	return net.Dial("tcp", f.server.Listener.Addr().String())
}

// openCodeServer opens code-server on its own host in a browser, which signs
// it in there: a page that never finishes loading, then a websocket.
func (f *connFixture) openCodeServer(t *testing.T, user *model.User) []*conn {
	t.Helper()
	browser := f.browser(t, user)
	page, err := browser.Get("http://" + codeHost + "/")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { page.Body.Close() })
	if page.StatusCode != http.StatusOK || page.Request.URL.Host != codeHost {
		t.Fatalf("%s: code-server: status %d at %s", user.Username, page.StatusCode, page.Request.URL)
	}
	request := &conn{name: user.Username + ": code-server request", closed: make(chan struct{})}
	go func() {
		defer close(request.closed)
		io.Copy(io.Discard, page.Body)
	}()

	dialer := websocket.Dialer{NetDial: f.dialServer, Jar: browser.Jar}
	ws, res, err := dialer.Dial("ws://"+codeHost+"/ws", http.Header{"Origin": {"http://" + codeHost}})
	if err != nil {
		t.Fatalf("%s: code-server websocket: %v (%v)", user.Username, err, res)
	}
	return []*conn{request, watch(t, user.Username+": code-server websocket", ws)}
}

const runForever = `{"command":"sleep","args":["600"],"timeout":600}`

// open opens every kind of connection that someone a space is shared with can.
func (f *connFixture) open(t *testing.T, user *model.User) []*conn {
	t.Helper()
	id := f.space.Id
	vnc := f.owner.Username + "--web--vnc.apps.test"
	// The port, as a server holds one tunnel for each of a space's ports
	port := map[*model.User]string{f.owner: "8001", f.ann: "8002", f.ben: "8003"}[user]
	conns := []*conn{
		f.dial(t, user, "terminal", "/proxy/spaces/"+id+"/terminal/bash", "", ""),
		f.dial(t, user, "web VNC", "/websockify", vnc, ""),
		f.dial(t, user, "ssh", "/proxy/spaces/web/ssh/", "", ""),
		f.dial(t, user, "port tunnel", "/tunnel/spaces/web/"+port, "", ""),
		f.dial(t, user, "logs", "/logs/"+id+"/stream", "", ""),
		f.dial(t, user, "run", "/space-io/"+id+"/run", "", runForever),
		f.dial(t, user, "copy", "/space-io/"+id+"/copy", "", `{"direction":"from_space","source_path":"/x"}`),
		f.hold(t, user, "run request", http.MethodPost, "/run/"+id, "", runForever),
	}
	return append(conns, f.openCodeServer(t, user)...)
}

// openKVM opens the console and display of a virtual machine, which are
// reached through its node rather than its agent.
func (f *connFixture) openKVM(t *testing.T, user *model.User) []*conn {
	t.Helper()
	db := database.GetInstance()
	template, err := db.GetTemplate(f.space.TemplateId)
	if err != nil {
		t.Fatal(err)
	}
	template.Platform = model.PlatformKvm
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	return []*conn{
		f.dial(t, user, "console", "/proxy/spaces/"+f.space.Id+"/console", "", ""),
		f.dial(t, user, "display", "/proxy/spaces/"+f.space.Id+"/vnc", "", ""),
	}
}

func wantOpen(t *testing.T, conns ...*conn) {
	t.Helper()
	time.Sleep(300 * time.Millisecond)
	for _, c := range conns {
		select {
		case <-c.closed:
			t.Errorf("%s was closed", c.name)
		default:
		}
	}
}

func wantClosed(t *testing.T, conns ...*conn) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for _, c := range conns {
		select {
		case <-c.closed:
		case <-time.After(max(time.Until(deadline), 10*time.Millisecond)):
			t.Errorf("%s is still open", c.name)
		}
	}
}

// Removing someone's share closes all they have open to the space, and nothing
// else: not of its owner, of someone still sharing it, or theirs to another.
func TestRemovedShareClosesConnections(t *testing.T) {
	f := newConnFixture(t)

	other := &model.Space{Id: model.NewResponse("", "", 0).Id, Name: "other", UserId: f.ann.Id, TemplateId: f.space.TemplateId}
	if err := database.GetInstance().SaveSpace(other, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.GetInstance().DeleteSpace(other) })
	f.connectAgent(t, other)

	kept := append(f.open(t, f.owner), f.open(t, f.ben)...)
	kept = append(kept, f.dial(t, f.ann, "own space", "/proxy/spaces/other/ssh/", "", ""))
	removed := f.open(t, f.ann)
	kept = append(kept, f.openKVM(t, f.ben)...)
	removed = append(removed, f.openKVM(t, f.ann)...)
	wantOpen(t, append(kept, removed...)...)

	if status := f.do(t, f.owner, http.MethodDelete, "/share/"+f.space.Id+"?user_id="+f.ann.Id, ""); status != http.StatusOK {
		t.Fatalf("removing the share: status %d", status)
	}
	wantClosed(t, removed...)
	wantOpen(t, kept...)

	for _, path := range []string{"/proxy/spaces/web/ssh/", "/proxy/spaces/" + f.space.Id + "/terminal/bash"} {
		if status := f.do(t, f.ann, http.MethodGet, path, ""); status != http.StatusNotFound {
			t.Errorf("connecting again to %s: status %d, want 404", path, status)
		}
	}

	res, err := f.browser(t, f.ann).Get("http://" + codeHost + "/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound || res.Request.URL.Host != codeHost {
		t.Errorf("opening code-server again: status %d at %s, want 404", res.StatusCode, res.Request.URL)
	}

	// Ben leaves by himself
	if status := f.do(t, f.ben, http.MethodDelete, "/share/"+f.space.Id, ""); status != http.StatusOK {
		t.Fatalf("leaving the share: status %d", status)
	}
	conns := kept[:0:0]
	for _, c := range kept {
		if strings.HasPrefix(c.name, "ben") {
			conns = append(conns, c)
		}
	}
	wantClosed(t, conns...)
	wantOpen(t, kept[0])
}

// Someone with Manage Spaces keeps what that lets them open, and only that.
func TestRemovedShareKeepsManagersConnections(t *testing.T) {
	f := newConnFixture(t)
	manager := model.NewRole("manager", []uint16{model.PermissionManageSpaces}, "")
	model.SaveRoleToCache(manager)
	f.ann.Roles = append(f.ann.Roles, manager.Id)
	if err := database.GetInstance().SaveUser(f.ann, nil); err != nil {
		t.Fatal(err)
	}

	id := f.space.Id
	run := f.hold(t, f.ann, "run request", http.MethodPost, "/run/"+id, "", runForever)
	script := f.dial(t, f.ann, "script", "/script/"+id+"?content=true", "", "x")
	terminal := f.dial(t, f.ann, "terminal", "/proxy/spaces/"+id+"/terminal/bash", "", "")
	wantOpen(t, run, script, terminal)

	f.do(t, f.owner, http.MethodDelete, "/share/"+id+"?user_id="+f.ann.Id, "")
	wantClosed(t, terminal)
	wantOpen(t, run, script)
}

// A transfer closes what the old owner has open, unless they still share the
// space, and what only its owner may have open either way.
func TestTransferClosesOldOwnersConnections(t *testing.T) {
	for _, sharedBack := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared back %t", sharedBack), func(t *testing.T) {
			f := newConnFixture(t)
			if sharedBack {
				f.space.Shares = append(f.space.Shares, f.owner.Id)
				f.saveSpace(t)
			}
			newOwner := model.NewUser("cat", "cat@example.com", "password", f.owner.Roles, nil, "", "bash", "UTC", 0, "", 0, 0, 0)
			if err := database.GetInstance().SaveUser(newOwner, nil); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { database.GetInstance().DeleteUser(newOwner) })

			shared := f.open(t, f.owner)
			owners := []*conn{
				f.dial(t, f.owner, "port forward", "/proxy/spaces/web/port/8080", "", ""),
				f.dial(t, f.owner, "script", "/script/"+f.space.Id+"?content=true", "", "x"),
				f.hold(t, f.owner, "script request", http.MethodPost, "/script/"+f.space.Id, "", `{"content":"x"}`),
			}
			ben := f.open(t, f.ben)
			wantOpen(t, append(append(shared, owners...), ben...)...)

			f.space.IsDeployed = false // or it can't be transferred
			f.saveSpace(t)
			if status := f.do(t, f.owner, http.MethodPost, "/transfer/"+f.space.Id, `{"user_id":"`+newOwner.Id+`"}`); status != http.StatusOK {
				t.Fatalf("transferring: status %d", status)
			}
			wantClosed(t, owners...)
			if sharedBack {
				wantOpen(t, shared...)
			} else {
				wantClosed(t, shared...)
			}
			wantOpen(t, ben...)
		})
	}
}

// Deactivating or deleting someone closes all they have open.
func TestInactiveUserClosesConnections(t *testing.T) {
	for name, stop := range map[string]func(*connFixture) error{
		"deactivated": func(f *connFixture) error {
			f.ann.Active = false
			err := database.GetInstance().SaveUser(f.ann, nil)
			f.users.UpdateUserSpaces(f.ann)
			return err
		},
		"deleted": func(f *connFixture) error { return f.users.DeleteUser(f.ann) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newConnFixture(t)
			ann, ben := f.open(t, f.ann), f.open(t, f.ben)
			wantOpen(t, append(ann, ben...)...)
			if err := stop(f); err != nil {
				t.Fatal(err)
			}
			wantClosed(t, ann...)
			wantOpen(t, ben...)
		})
	}
}

// A change this server wasn't sent is caught when the agent next reports.
func TestAgentReportClosesConnections(t *testing.T) {
	f := newConnFixture(t)
	agent := newKeysAgent(t, f.space)
	ann, ben := f.dial(t, f.ann, "logs", "/logs/"+f.space.Id+"/stream", "", ""), f.dial(t, f.ben, "logs", "/logs/"+f.space.Id+"/stream", "", "")
	agent.report(0)
	wantOpen(t, ann, ben)

	f.space.Shares = []string{f.ben.Id}
	f.saveSpace(t)
	agent.report(0)
	wantClosed(t, ann)
	wantOpen(t, ben)
}
