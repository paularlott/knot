package agent_client

import (
	"crypto/tls"
	"net"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/util/crypt"
)

// returnScale is how many times faster than real the agent runs in these
// tests.
const returnScale = 20

// TestReturnAgent isn't a test but the agent of TestServerInUseSoonAfterReturn,
// which runs it as a process of its own, as an agent never quite stops.
func TestReturnAgent(t *testing.T) {
	address := os.Getenv("KNOT_TEST_RETURN_SERVER")
	if address == "" {
		t.Skip("run by TestServerInUseSoonAfterReturn")
	}
	agentStatePingInterval /= returnScale
	connectRetryDelay /= returnScale
	rediscoverCooldown /= returnScale
	config.SetAgentConfig(&config.AgentConfig{})
	NewAgentClient(address, "space").ConnectAndServe()
	select {}
}

func startReturnAgent(t *testing.T, address string) {
	t.Helper()
	agent := exec.Command(os.Args[0], "-test.run=^TestReturnAgent$")
	agent.Dir = t.TempDir()
	agent.Env = append(os.Environ(), "KNOT_TEST_RETURN_SERVER="+address, "HOME="+agent.Dir)
	if err := agent.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		agent.Process.Kill()
		agent.Wait()
	})
}

// awayServer is a server for one agent, that can go away: it then closes each
// connection at once, and counts them.
type awayServer struct {
	address    string
	advertises []string      // the servers it tells the agent of
	reported   chan struct{} // sent to as each connection of the agent's first reports its state

	mu    sync.Mutex
	away  bool
	dials int
	mux   *yamux.Session
}

func startAwayServer(t *testing.T, advertises ...string) *awayServer {
	t.Helper()
	cert, err := crypt.AgentTLSCert("key")
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &awayServer{address: listener.Addr().String(), advertises: advertises, reported: make(chan struct{}, 100)}
	t.Cleanup(func() {
		listener.Close()
		s.leave()
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.dials++
			away := s.away
			s.mu.Unlock()
			if away {
				conn.Close()
				continue
			}
			go s.serve(tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}}))
		}
	}()
	return s
}

func (s *awayServer) serve(conn net.Conn) {
	defer conn.Close()
	var register msg.Register
	if msg.ReadMessage(conn, &register) != nil {
		return
	}
	if msg.WriteMessage(conn, &msg.RegisterResponse{Version: build.Version, Success: true, AgentEndpoint: s.address}) != nil {
		return
	}
	mux, err := yamux.Server(conn, nil)
	if err != nil {
		return
	}
	defer mux.Close()
	s.mu.Lock()
	s.mux = mux
	s.mu.Unlock()

	var first sync.Once
	for {
		stream, err := mux.Accept()
		if err != nil {
			return
		}
		go func() {
			defer stream.Close()
			for {
				cmd, err := msg.ReadCommand(stream)
				if err != nil || cmd != byte(msg.CmdUpdateState) {
					return
				}
				var state msg.AgentState
				if msg.ReadMessage(stream, &state) != nil || msg.WriteMessage(stream, &msg.AgentStateReply{Endpoints: s.advertises}) != nil {
					return
				}
				first.Do(func() { s.reported <- struct{}{} })
			}
		}()
	}
}

func (s *awayServer) leave() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.away, s.dials = true, 0
	if s.mux != nil {
		s.mux.Close()
	}
}

// comeBack returns how many times the agent dialled while the server was away.
func (s *awayServer) comeBack() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.away = false
	return s.dials
}

func (s *awayServer) wantInUse(t *testing.T, within time.Duration) {
	t.Helper()
	select {
	case <-s.reported:
	case <-time.After(within):
		t.Fatalf("the agent isn't using the server after %s (%s in real time)", within, within*returnScale)
	}
}

// A server that was away is in use again within seconds of its return, however
// long it was away, and isn't dialled over and over meanwhile, though another
// server goes on advertising it.
func TestServerInUseSoonAfterReturn(t *testing.T) {
	for _, onlyServer := range []bool{true, false} {
		for _, away := range []time.Duration{2 * time.Second, 8 * time.Second, 20 * time.Second, 45 * time.Second} {
			name := "another server up, away " + away.String()
			if onlyServer {
				name = "only server, away " + away.String()
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				server := startAwayServer(t)
				first := server
				if !onlyServer {
					first = startAwayServer(t, server.address)
				}
				startReturnAgent(t, first.address)
				server.wantInUse(t, 10*time.Second)

				server.leave()
				time.Sleep(away / returnScale)
				dials := server.comeBack()
				server.wantInUse(t, 12*time.Second/returnScale)

				// The only server is dialled each second. Otherwise 5 times,
				// then once every 4 seconds at most.
				most := int(away/time.Second) + 1
				if !onlyServer {
					most = min(most, 6+int(away/time.Second)/4)
				}
				if dials > most {
					t.Errorf("dialled %d times while it was away, want at most %d", dials, most)
				}
			})
		}
	}
}

func TestGivenUpServerStopsItsLogWorker(t *testing.T) {
	c := NewAgentClient("default.example.com:443", "space")
	s := NewAgentServer("peer.example.com:443", "space", c)
	c.serverListMutex.Lock()
	s.abandonLocked()
	c.serverListMutex.Unlock()
	if s.ctx.Err() == nil {
		t.Error("the log worker of a server given up on is still running")
	}
}
