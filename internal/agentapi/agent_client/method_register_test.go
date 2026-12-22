package agent_client

import (
	"net"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/methods"
)

// fakeKnotServer answers the agent's method registration commands over a
// yamux session: it refuses registrations containing a method named "bad"
// and counts unregister commands.
type fakeKnotServer struct {
	mu          sync.Mutex
	registered  []string // method names of the last accepted registration
	unregisters int

	// As a slow server: asked is sent to when it is asked to register
	// methods, and it answers once answer is received from.
	asked, answer chan struct{}
}

func (f *fakeKnotServer) serve(session *yamux.Session) {
	for {
		stream, err := session.Accept()
		if err != nil {
			return
		}
		go f.handle(stream)
	}
}

func (f *fakeKnotServer) handle(stream net.Conn) {
	defer stream.Close()
	cmd, err := msg.ReadCommand(stream)
	if err != nil {
		return
	}
	switch msg.CmdType(cmd) {
	case msg.CmdRegisterMethods:
		var req msg.RegisterMethodsRequest
		if err := msg.ReadMessage(stream, &req); err != nil {
			return
		}
		if f.asked != nil {
			f.asked <- struct{}{}
			<-f.answer
		}
		var names []string
		for _, m := range req.Registration.Methods {
			if m.Name == "bad" {
				_ = msg.WriteMessage(stream, &msg.RegisterMethodsResponse{Error: "refused"})
				return
			}
			names = append(names, m.Name)
		}
		f.mu.Lock()
		f.registered = names
		f.mu.Unlock()
		_ = msg.WriteMessage(stream, &msg.RegisterMethodsResponse{Success: true})
	case msg.CmdUnregisterMethods:
		f.mu.Lock()
		f.unregisters++
		f.registered = nil
		f.mu.Unlock()
	}
}

func (f *fakeKnotServer) state() ([]string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.registered, f.unregisters
}

// newRegisterTestClient returns an agent client connected to a fake knot
// server.
func newRegisterTestClient(t *testing.T) (*AgentClient, *fakeKnotServer) {
	t.Helper()
	c := NewAgentClient("default.example.com:443", "space-1")
	t.Cleanup(c.stopMethodServer)
	fake := &fakeKnotServer{}
	connectFakeServer(t, c, "default.example.com:443", fake)
	return c, fake
}

// connectFakeServer adds a fake knot server to the client's, connected.
func connectFakeServer(t *testing.T, c *AgentClient, address string, fake *fakeKnotServer) {
	t.Helper()
	c1, c2 := net.Pipe()
	serverSession, err := yamux.Server(c2, nil)
	if err != nil {
		t.Fatalf("yamux.Server: %v", err)
	}
	clientSession, err := yamux.Client(c1, nil)
	if err != nil {
		t.Fatalf("yamux.Client: %v", err)
	}
	go fake.serve(serverSession)

	s := NewAgentServer(address, "space-1", c)
	c.serverListMutex.Lock()
	c.serverList[s.address] = s
	c.serverListMutex.Unlock()
	s.setMux(clientSession)

	t.Cleanup(func() {
		serverSession.Close()
		clientSession.Close()
		c1.Close()
		c2.Close()
	})
}

func catRegistration(names ...string) *methods.Registration {
	reg := &methods.Registration{Server: methods.ServerConfig{Type: "stdio", Command: "cat"}}
	for _, name := range names {
		reg.Methods = append(reg.Methods, methods.MethodDefinition{Name: name, Description: name})
	}
	return reg
}

func TestRefusedRegistrationKeepsRunningMethods(t *testing.T) {
	c, fake := newRegisterTestClient(t)

	good := catRegistration("good")
	if err := c.RegisterMethods(good); err != nil {
		t.Fatalf("register good: %v", err)
	}
	c.methodMu.RLock()
	running := c.methodServer
	c.methodMu.RUnlock()

	if err := c.RegisterMethods(catRegistration("bad")); err == nil {
		t.Fatal("refused registration returned no error")
	}

	// Give the refused server's process time to exit.
	time.Sleep(200 * time.Millisecond)

	c.methodMu.RLock()
	current := c.methodServer
	c.methodMu.RUnlock()
	if current != running {
		t.Fatal("refused registration replaced the running method server")
	}
	select {
	case <-running.closed:
		t.Fatal("refused registration stopped the running method server")
	default:
	}
	c.lastRegMu.RLock()
	lastReg := c.lastReg
	c.lastRegMu.RUnlock()
	if lastReg != good {
		t.Fatal("refused registration replaced the stashed registration")
	}
	if registered, unregisters := fake.state(); unregisters != 0 || len(registered) != 1 || registered[0] != "good" {
		t.Fatalf("knot server has %v after %d unregisters, want [good] and none", registered, unregisters)
	}
}

func TestReplacedServerExitKeepsNewMethods(t *testing.T) {
	c, fake := newRegisterTestClient(t)

	if err := c.RegisterMethods(catRegistration("first")); err != nil {
		t.Fatalf("register first: %v", err)
	}
	c.methodMu.RLock()
	first := c.methodServer
	c.methodMu.RUnlock()

	if err := c.RegisterMethods(catRegistration("second")); err != nil {
		t.Fatalf("register second: %v", err)
	}

	select {
	case <-first.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("replaced method server was not stopped")
	}
	// Give the replaced process's exit hook time to run.
	time.Sleep(200 * time.Millisecond)

	if registered, unregisters := fake.state(); unregisters != 0 || len(registered) != 1 || registered[0] != "second" {
		t.Fatalf("knot server has %v after %d unregisters, want [second] and none", registered, unregisters)
	}
	c.lastRegMu.RLock()
	lastReg := c.lastReg
	c.lastRegMu.RUnlock()
	if lastReg == nil || lastReg.Methods[0].Name != "second" {
		t.Fatal("replaced server's exit cleared the new registration")
	}
}

func TestRunningServerExitUnregistersMethods(t *testing.T) {
	c, fake := newRegisterTestClient(t)

	if err := c.RegisterMethods(catRegistration("only")); err != nil {
		t.Fatalf("register: %v", err)
	}
	c.methodMu.RLock()
	running := c.methodServer
	c.methodMu.RUnlock()

	// The process exits while it is still the running server, as on a crash.
	running.shutdown()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, unregisters := fake.state(); unregisters == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("running server's exit did not unregister its methods")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// registerSlowly registers methods with a server that has yet to answer, and
// returns what has it answer and gives the result.
func registerSlowly(t *testing.T, c *AgentClient, slow *fakeKnotServer, reg *methods.Registration) (finish func() error) {
	t.Helper()
	slow.asked, slow.answer = make(chan struct{}, 10), make(chan struct{})
	result := make(chan error, 1)
	go func() { result <- c.RegisterMethods(reg) }()
	select {
	case <-slow.asked:
	case <-time.After(5 * time.Second):
		t.Fatal("the server was not asked")
	}
	return func() error {
		close(slow.answer)
		return <-result
	}
}

func waitRegistered(t *testing.T, fake *fakeKnotServer, want string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		registered, _ := fake.state()
		if len(registered) == 1 && registered[0] == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("knot server has %v, want [%s]", registered, want)
		}
	}
}

// A server that connects while methods are being registered with a slow one
// isn't held up, and is sent them, not those they replace.
func TestServerConnectsDuringRegistration(t *testing.T) {
	for name, before := range map[string]*methods.Registration{"first": nil, "replacing": catRegistration("old")} {
		t.Run(name, func(t *testing.T) {
			c, slow := newRegisterTestClient(t)
			if before != nil {
				if err := c.RegisterMethods(before); err != nil {
					t.Fatal(err)
				}
			}
			finish := registerSlowly(t, c, slow, catRegistration("new"))

			added := &fakeKnotServer{}
			connected, republished := make(chan struct{}), make(chan struct{})
			go func() {
				connectFakeServer(t, c, "added.example.com:443", added)
				close(connected)
				c.republishMethods() // as ConnectAndServe does
				close(republished)
			}()
			select {
			case <-connected:
			case <-time.After(2 * time.Second):
				t.Error("serverListMutex is held while a server registers methods")
			}
			time.Sleep(50 * time.Millisecond) // for a republish that doesn't wait

			if err := finish(); err != nil {
				t.Errorf("register: %v", err)
			}
			<-republished
			waitRegistered(t, added, "new")
			waitRegistered(t, slow, "new")
		})
	}
}

// A server removed while methods are being registered with it doesn't stop
// them being registered with the others.
func TestServerRemovedDuringRegistration(t *testing.T) {
	c, slow := newRegisterTestClient(t)
	other := &fakeKnotServer{}
	connectFakeServer(t, c, "other.example.com:443", other)
	finish := registerSlowly(t, c, slow, catRegistration("new"))

	removed := make(chan struct{})
	go func() {
		c.serverListMutex.Lock()
		s := c.serverList["default.example.com:443"]
		s.teardownConnectionsLocked()
		s.abandonLocked()
		c.serverListMutex.Unlock()
		close(removed)
	}()
	select {
	case <-removed:
	case <-time.After(2 * time.Second):
		t.Error("serverListMutex is held while a server registers methods")
	}
	if err := finish(); err != nil {
		t.Errorf("register: %v", err)
	}
	<-removed
	waitRegistered(t, other, "new")
}

// The running server exiting while its replacement is being registered leaves
// the replacement's methods registered.
func TestServerExitsDuringRegistration(t *testing.T) {
	c, slow := newRegisterTestClient(t)
	if err := c.RegisterMethods(catRegistration("old")); err != nil {
		t.Fatal(err)
	}
	c.methodMu.RLock()
	running := c.methodServer
	c.methodMu.RUnlock()

	finish := registerSlowly(t, c, slow, catRegistration("new"))
	running.shutdown()
	time.Sleep(200 * time.Millisecond) // for its exit hook
	if err := finish(); err != nil {
		t.Fatalf("register: %v", err)
	}
	time.Sleep(200 * time.Millisecond)

	waitRegistered(t, slow, "new")
	if _, unregisters := slow.state(); unregisters != 0 {
		t.Errorf("unregistered %d times, want none", unregisters)
	}
	c.lastRegMu.RLock()
	defer c.lastRegMu.RUnlock()
	if c.lastReg == nil || c.lastReg.Methods[0].Name != "new" {
		t.Error("the replaced server's exit cleared the new registration")
	}
}
