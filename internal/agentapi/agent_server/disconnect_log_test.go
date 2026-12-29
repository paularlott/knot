package agent_server_test

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/hashicorp/yamux"
	"github.com/paularlott/knot/internal/agentapi/agent_server"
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

func copyLog(t *testing.T) *logCopy {
	l := &logCopy{}
	log.Tee(logslog.New(logslog.Config{Level: "trace", Format: "json", Writer: l}))
	t.Cleanup(func() { log.Tee(nil) })
	return l
}

func TestConnectionClosed(t *testing.T) {
	for _, tc := range []struct {
		err    error
		closed bool
	}{
		{io.EOF, true},
		{yamux.ErrSessionShutdown, true},
		{&net.OpError{Op: "read", Err: net.ErrClosed}, true},
		{io.ErrUnexpectedEOF, false},
		{yamux.ErrConnectionReset, false},
		{yamux.ErrKeepAliveTimeout, false},
		{yamux.ErrConnectionWriteTimeout, false},
		{yamux.ErrInvalidVersion, false},
		{&net.OpError{Op: "read", Err: syscall.ECONNRESET}, false},
		{fmt.Errorf("write: %w", syscall.EPIPE), false},
		{errors.New("other"), false},
	} {
		if got := agent_server.ConnectionClosed(tc.err); got != tc.closed {
			t.Errorf("%v: got %v", tc.err, got)
		}
	}
}

// An agent whose connection closes, as when its space stops, is not an error; one
// whose connection breaks off part way through a frame is.
func TestAgentDisconnectLog(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sent  []byte
		isErr bool
	}{
		{"closed", nil, false},
		{"broken off", []byte{0, 0, 0}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRegisteringFixture(t)
			logged := copyLog(t)
			a := startRegistering(t, f.space)
			a.finish(t)
			if _, err := a.Write(tc.sent); err != nil {
				t.Fatal(err)
			}
			a.Close()
			agent_server.WaitDone(t, "the agent's connection", a.served)
			if got := logged.has("accepting connection:"); got != tc.isErr {
				t.Errorf("logged as an error: %v", got)
			}
			if got := logged.has("agent disconnected:"); got == tc.isErr {
				t.Errorf("logged as disconnected: %v", got)
			}
		})
	}
}

// failingStream is an agent's stream whose reads fail.
type failingStream struct {
	net.Conn
	err error
}

func (s failingStream) Read([]byte) (int, error) { return 0, s.err }
func (s failingStream) Close() error             { return nil }

func TestStreamEndLog(t *testing.T) {
	for _, tc := range []struct {
		err   error
		isErr bool
	}{
		{io.EOF, false},
		{yamux.ErrConnectionReset, true},
	} {
		logged := copyLog(t)
		agent_server.HandleAgentSession(failingStream{err: tc.err}, agent_server.NewSession("stream-end", ""))
		if got := logged.has("session reading command:"); got != tc.isErr {
			t.Errorf("%v: logged as an error: %v", tc.err, got)
		}
	}
}

// A peer that closes its connection before it sends any of the register message
// is not an error; a message cut short or refused is.
func TestRegisterReadLog(t *testing.T) {
	cert, err := crypt.AgentTLSCert("key")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		sent  []byte
		isErr bool
	}{
		{"nothing", nil, false},
		{"part of the length", []byte{0, 0}, true},
		{"the length only", []byte{0, 0, 0, 9}, true},
		{"part of the body", []byte{0, 0, 0, 9, 1, 2}, true},
		{"an empty message", []byte{0, 0, 0, 0}, true},
		{"a malformed message", []byte{0, 0, 0, 1, 0xc1}, true},
		{"too large a message", []byte{255, 0, 0, 0}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged := copyLog(t)
			server, client := net.Pipe()
			done := make(chan struct{})
			go func() {
				defer close(done)
				agent_server.HandleAgentConnection(tls.Server(server, &tls.Config{Certificates: []tls.Certificate{cert}}))
			}()
			peer := tls.Client(client, &tls.Config{InsecureSkipVerify: true})
			if err := peer.Handshake(); err != nil {
				t.Fatal(err)
			}
			if len(tc.sent) > 0 {
				if _, err := peer.Write(tc.sent); err != nil {
					t.Fatal(err)
				}
			}
			client.Close()
			agent_server.WaitDone(t, "the connection", done)
			if got := logged.has("Error reading register message:"); got != tc.isErr {
				t.Errorf("logged as an error: %v", got)
			}
		})
	}
}
