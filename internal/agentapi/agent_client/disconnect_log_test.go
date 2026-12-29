package agent_client

import (
	"bytes"
	"crypto/tls"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/util/crypt"
	logslog "github.com/paularlott/logger/slog"
)

// logCopy holds a copy of what is logged.
type logCopy struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logCopy) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(b)
}

func (l *logCopy) has(s string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Contains(l.buf.String(), s)
}

func (l *logCopy) waitFor(t *testing.T, s string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !l.has(s); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%q was not logged", s)
		}
	}
}

func copyLog(t *testing.T) *logCopy {
	l := &logCopy{}
	log.Tee(logslog.New(logslog.Config{Level: "trace", Format: "json", Writer: l}))
	t.Cleanup(func() { log.Tee(nil) })
	return l
}

// connectTo starts an agent's connection to the server at address.
func connectTo(address string) *AgentClient {
	c := NewAgentClient(address, "space")
	s := NewAgentServer(address, "space", c)
	c.serverList[address] = s
	s.ConnectAndServe()
	return c
}

func waitConnected(t *testing.T, c *AgentClient) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !c.HasLiveServerConnection(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the agent did not connect")
		}
	}
}

func withAgentConfig(t *testing.T) {
	prev := config.GetAgentConfig()
	config.SetAgentConfig(&config.AgentConfig{})
	t.Cleanup(func() { config.SetAgentConfig(prev) })
}

// An agent shutting down ends its connection without an error, and doesn't
// connect again.
func TestShutdownEndsConnection(t *testing.T) {
	withAgentConfig(t)
	logged := copyLog(t)
	server := startAwayServer(t)
	c := connectTo(server.address)
	waitConnected(t, c)
	time.Sleep(50 * time.Millisecond) // for it to wait in Accept

	c.Shutdown()
	logged.waitFor(t, "context cancelled")
	if logged.has("accepting connection:") {
		t.Error("its own shutdown was logged as an error")
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if server.dials != 1 {
		t.Errorf("connected %d times, want once", server.dials)
	}
}

// Losing the server is an error, and an agent shut down before it connects again
// doesn't.
func TestShutdownWhileServerAway(t *testing.T) {
	withAgentConfig(t)
	logged := copyLog(t)
	server := startAwayServer(t)
	c := connectTo(server.address)
	waitConnected(t, c)

	server.leave()
	logged.waitFor(t, "accepting connection:")
	c.Shutdown()
	logged.waitFor(t, "context cancelled")
	server.mu.Lock()
	defer server.mu.Unlock()
	if server.dials != 0 { // since it left
		t.Errorf("connected %d times after the shutdown", server.dials)
	}
}

// An agent shut down while it dials a server, or waits for the answer to its
// register message, closes the connection and stops, without an error.
func TestShutdownWhileRegistering(t *testing.T) {
	for _, dialling := range []bool{true, false} {
		name := "waiting for the answer"
		if dialling {
			name = "dialling"
		}
		t.Run(name, func(t *testing.T) {
			withAgentConfig(t)
			logged := copyLog(t)
			cert, err := crypt.AgentTLSCert("key")
			if err != nil {
				t.Fatal(err)
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()

			reached := make(chan struct{})  // the agent is where it is to be shut down
			shutDown := make(chan struct{}) // it has been
			closed := make(chan error, 1)   // what the server read last
			go func() {
				raw, err := listener.Accept()
				if err != nil {
					return
				}
				defer raw.Close()
				conn := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{cert}})
				conn.SetDeadline(time.Now().Add(10 * time.Second))
				if dialling {
					close(reached)
					<-shutDown // the handshake, so the dial, waits
				} else {
					var register msg.Register
					if err := msg.ReadMessage(conn, &register); err != nil {
						closed <- err
						return
					}
					conn.SetDeadline(time.Now().Add(10 * time.Second))
					close(reached)
				}
				_, err = conn.Read(make([]byte, 1)) // never answered
				closed <- err
			}()

			c := connectTo(listener.Addr().String())
			select {
			case <-reached:
			case <-time.After(10 * time.Second):
				t.Fatal("the agent did not connect")
			}
			time.Sleep(20 * time.Millisecond) // for it to wait
			c.Shutdown()
			close(shutDown)

			select {
			case err := <-closed:
				if err != io.EOF {
					t.Errorf("the server read %v, want its connection closed", err)
				}
			case <-time.After(11 * time.Second):
				t.Error("the agent's connection is still open")
			}
			logged.waitFor(t, "context cancelled") // the last thing it does
			for _, s := range []string{"registration reply:", "register message:"} {
				if logged.has(s) {
					t.Errorf("%q was logged as an error", s)
				}
			}
		})
	}
}

// failingStream is a server's stream whose reads fail.
type failingStream struct {
	net.Conn
	err error
}

func (s failingStream) Read([]byte) (int, error) { return 0, s.err }
func (s failingStream) Close() error             { return nil }

func TestStreamWithoutCommandLog(t *testing.T) {
	for _, tc := range []struct {
		err   error
		isErr bool
	}{
		{io.EOF, false},
		{yamux.ErrConnectionReset, true},
	} {
		logged := copyLog(t)
		(&agentServer{}).handleAgentClientStream(failingStream{err: tc.err})
		if got := logged.has("reading command:"); got != tc.isErr {
			t.Errorf("%v: logged as an error: %v", tc.err, got)
		}
	}
}

// What the server's end of a real stream closed without a command gives.
func TestStreamClosedWithoutCommand(t *testing.T) {
	a, b := net.Pipe()
	server, err := yamux.Server(a, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	agent, err := yamux.Client(b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()
	opened, err := server.Open()
	if err != nil {
		t.Fatal(err)
	}
	opened.Close()
	stream, err := agent.Accept()
	if err != nil {
		t.Fatal(err)
	}
	logged := copyLog(t)
	(&agentServer{}).handleAgentClientStream(stream)
	if logged.has("reading command:") {
		t.Error("logged as an error")
	}
}
