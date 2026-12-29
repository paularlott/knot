package agent_client

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/internal/agentapi/agentproxy"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/agentapi/relay"
	"github.com/paularlott/knot/internal/agentpackages"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/dns"
	"github.com/paularlott/knot/internal/portforward"
	"github.com/paularlott/knot/internal/spacejobs"
	"github.com/paularlott/knot/internal/sshd"
	"github.com/paularlott/knot/internal/util"
	"github.com/paularlott/knot/internal/util/crypt"

	"github.com/hashicorp/yamux"
	"github.com/paularlott/knot/internal/log"
)

// syncFlushFor is how long the agent's sync projects are given to send their
// local changes when the server asks, as the space is about to stop; the
// server waits a little longer (agent_server's agentReplyTimeout).
const syncFlushFor = 25 * time.Second

// connectRetryDelay is the delay before retrying connection. A variable so
// that tests can shorten it.
var connectRetryDelay = 1 * time.Second

type agentServer struct {
	agentClient        *AgentClient
	connectionAttempts int // Number of connection attempts
	spaceId            string
	address            string
	conn               net.Conn
	muxSession         *yamux.Session
	ctx                context.Context
	cancel             context.CancelFunc
	reportingConn      net.Conn // Connection for reporting state
	logConn            net.Conn // Connection for logging messages
	logChannel         chan *msg.LogMessage
	authChannel        chan *msg.SSHAuthResultMessage // SSH auth results, sent on logConn by logWorker
	hadLog             atomic.Bool                    // a log line was sent to the server

	// aliases is the set of addresses this server contributed to the client's
	// knownServerAddresses set: its dial address plus any canonical endpoint it
	// advertised at registration (response.AgentEndpoint). When the agent gives
	// up on this server these are cleared so the server can be rediscovered if
	// it comes back online. Guarded by agentClient.serverListMutex.
	aliases map[string]bool
}

// NewAgentServer returns a server to connect to. The caller must hold
// agentClient.serverListMutex for writing until it is in the serverList, so
// that the server gets each line of the space's log once: those so far from the
// history, the rest from initLogMessages.
//
// A server that had lines before is not given the history again. The agent
// can't tell which of them were forwarded, and Knot Pro's zone leader would
// forward them a second time.
func NewAgentServer(address, spaceId string, agentClient *AgentClient) *agentServer {
	ctx, cancel := context.WithCancel(context.Background())
	s := &agentServer{
		agentClient:        agentClient,
		connectionAttempts: 0,
		spaceId:            spaceId,
		address:            address,
		ctx:                ctx,
		cancel:             cancel,
		muxSession:         nil,
		logChannel:         make(chan *msg.LogMessage, logChannelBufferSize),
		authChannel:        make(chan *msg.SSHAuthResultMessage, 64),
		aliases:            map[string]bool{address: true},
	}
	var backlog []func(net.Conn) error
	if !agentClient.hadLog[address] {
		for _, logMsg := range agentClient.logHistory {
			backlog = append(backlog, s.sendLog(logMsg))
		}
	}
	go s.logWorker(backlog)
	return s
}

// abandonLocked removes this server from the client's serverList and clears
// every address it contributed to knownServerAddresses. This lets the server
// be rediscovered from another peer's advertised endpoints if it comes back
// online — without it a server that's been given up on stays permanently in
// knownServerAddresses and the discovery filter in reportState() never
// re-adds it. The caller must hold agentClient.serverListMutex.
func (s *agentServer) abandonLocked() {
	s.cancel() // ends logWorker
	delete(s.agentClient.serverList, s.address)
	aliases := make([]string, 0, len(s.aliases))
	for alias := range s.aliases {
		delete(s.agentClient.knownServerAddresses, alias)
		if s.hadLog.Load() {
			s.agentClient.hadLog[alias] = true
		}
		aliases = append(aliases, alias)
	}
	// Hold a rediscovery cooldown for every address this server answered to so
	// the discovery loop doesn't immediately re-dial a server we just gave up on.
	s.agentClient.markRediscoverCooldownLocked(aliases...)
}

// setConn publishes the freshly dialled connection under serverListMutex so
// the reader goroutines observe it consistently.
func (s *agentServer) setConn(conn net.Conn) {
	s.agentClient.serverListMutex.Lock()
	s.conn = conn
	s.agentClient.serverListMutex.Unlock()
}

// setMux publishes a newly established mux session under serverListMutex.
// Reader goroutines (reportState, the method server, space ops, ...) read
// s.muxSession while holding serverListMutex. Writing it here without taking
// the write lock is a data race: after a reconnect those readers can keep
// observing the previous, closed session and never resume sending state,
// which presents as "mux ping succeeds but agent state is stale".
func (s *agentServer) setMux(mux *yamux.Session) {
	s.agentClient.serverListMutex.Lock()
	s.muxSession = mux
	s.agentClient.serverListMutex.Unlock()

	// A new server session means any previous server (and its knot.zip
	// package) may be gone — drop the cached package so it is fetched fresh.
	agentpackages.Invalidate("knot.zip")
}

// openStream opens a stream to the server, failing if it isn't connected. The
// caller must not hold serverListMutex, which isn't held while it opens.
func (s *agentServer) openStream() (net.Conn, error) {
	s.agentClient.serverListMutex.RLock()
	mux := s.muxSession
	s.agentClient.serverListMutex.RUnlock()

	if mux == nil {
		return nil, fmt.Errorf("not connected to the server")
	}
	return mux.Open()
}

// teardownConnectionsLocked closes and clears all per-connection state. The
// caller must hold serverListMutex.
func (s *agentServer) teardownConnectionsLocked() {
	if s.reportingConn != nil {
		s.reportingConn.Close()
		s.reportingConn = nil
	}
	if s.logConn != nil {
		s.logConn.Close()
		s.logConn = nil
	}
	if s.muxSession != nil {
		s.muxSession.Close()
		s.muxSession = nil
	}
	if s.conn != nil {
		s.conn.Close()
		s.conn = nil
	}
}

// teardownConnections closes and clears all per-connection state under
// serverListMutex so readers don't race with the teardown and the next
// reconnect starts from a clean slate.
func (s *agentServer) teardownConnections() {
	s.agentClient.serverListMutex.Lock()
	s.teardownConnectionsLocked()
	s.agentClient.serverListMutex.Unlock()
}

func (s *agentServer) ConnectAndServe() {
	go func() {
		for {

		StartConnectionLoop:

			// The agent may have shut down since the last attempt
			if s.ctx.Err() != nil {
				log.Info("context cancelled, not connecting to server:", "server", s.address)
				return
			}

			// Check if the max connection attempts have been reached
			if s.connectionAttempts >= maxConnectionAttempts {
				log.Error("maximum connection attempts reached for server , giving up", "server", s.address)

				// Remove the server from the list of servers and clear the addresses
				// it contributed to knownServerAddresses so it can be rediscovered if
				// it comes back online.
				s.agentClient.serverListMutex.Lock()
				s.abandonLocked()

				// If there's no more servers in the list then inject the default server
				if len(s.agentClient.serverList) == 0 {
					log.Info("no more servers available, restarting with server", "server", s.agentClient.defaultServerAddress)

					connection := NewAgentServer(s.agentClient.defaultServerAddress, s.spaceId, s.agentClient)
					s.agentClient.serverList[s.agentClient.defaultServerAddress] = connection
					s.agentClient.knownServerAddresses[s.agentClient.defaultServerAddress] = true
					connection.ConnectAndServe()
				}
				s.agentClient.serverListMutex.Unlock()

				return
			}

			// If the server address starts srv+ then resolve the SRV record
			serverAddr := s.address
			// Over the local channel the relay resolves SRV names itself:
			// a restricted space has no DNS.
			localChannel, chanErr := relay.DialSpecFromEnv()
			if chanErr != nil {
				log.WithError(chanErr).Fatal("invalid agent dial setting")
			}
			if strings.HasPrefix(s.address, "srv+") && localChannel == nil {
				hostIPs, err := dns.LookupSRV(s.address[4:])
				if err != nil || len(hostIPs) == 0 {
					log.WithError(err).Error("resolving SRV record:")
					time.Sleep(connectRetryDelay)
					s.connectionAttempts++
					continue
				}

				serverAddr = hostIPs[0].String()
			}
			log.Info("connecting to server:", "serverAddr", serverAddr)

			var err error

			// Open the connection. The server's agent listener is TLS-only,
			// so the agent connection is always TLS; the server is
			// authenticated by pinning the certificate fingerprint the agent
			// was provisioned with (all servers in a zone share one
			// certificate, so one pin covers them).
			cfg := config.GetAgentConfig()
			var conn net.Conn
			tlsConfig := &tls.Config{
				InsecureSkipVerify:    true,
				MinVersion:            tls.VersionTLS12,
				VerifyPeerCertificate: pinnedCertVerifier(cfg.ServerCertFingerprint),
			}
			if cfg.ServerCertFingerprint == "" {
				log.Warn("no server certificate fingerprint: agent connection is encrypted but the server is not verified")
			}
			dialer := &tls.Dialer{
				NetDialer: &net.Dialer{
					Timeout: 3 * time.Second,
				},
				Config: tlsConfig,
			}
			if localChannel != nil {
				// Restricted space: reach the server through the relay
				// socket, then run the same TLS handshake through it.
				conn, err = dialViaRelay(localChannel, serverAddr, tlsConfig)
			} else {
				conn, err = dialer.Dial("tcp", serverAddr)
			}
			if err != nil {
				log.WithError(err).Error("connecting to server:")
				time.Sleep(connectRetryDelay)
				s.connectionAttempts++
				continue
			}
			s.setConn(conn)
			// Shutdown clears s.conn, so conn is used from here. One that came
			// before setConn didn't close it.
			if s.ctx.Err() != nil {
				conn.Close()
				continue
			}

			// Registration proves possession of the space's registration
			// key via a challenge-response: offer a nonce when we hold a
			// key, answer the server's nonce with an HMAC proof that never
			// reveals the key itself.
			register := msg.Register{
				SpaceId:       s.spaceId,
				Version:       build.Version,
				LogSinkPort:   s.agentClient.GetLogSinkPort(),
				LogSinkFormat: s.agentClient.GetLogSinkFormat(),
			}
			s.agentClient.firstRegistrationMutex.Lock()
			register.FirstRegistration = s.agentClient.firstRegistration
			s.agentClient.firstRegistrationMutex.Unlock()
			if cfg.RegistrationKey != "" {
				register.Nonce, err = crypt.NewAgentNonce()
				if err != nil {
					log.WithError(err).Error("generating registration nonce:")
					conn.Close()
					time.Sleep(connectRetryDelay)
					s.connectionAttempts++
					continue
				}
			}

			err = msg.WriteMessage(conn, &register)
			if err != nil {
				s.logRegistrationError(err, "sending register message:")
				conn.Close()
				time.Sleep(connectRetryDelay)
				s.connectionAttempts++
				continue
			}

			// The reply is either the challenge, or the final response
			// (from a pre-handshake server).
			challenge, response, err := msg.ReadRegistrationReply(conn)
			if err != nil {
				s.logRegistrationError(err, "decoding registration reply:")
				conn.Close()
				time.Sleep(connectRetryDelay)
				s.connectionAttempts++
				continue
			}
			if challenge != nil {
				register.Proof = crypt.AgentRegistrationProof(cfg.RegistrationKey, s.spaceId, register.Nonce, challenge.ServerNonce)
				if err := msg.WriteMessage(conn, &register); err != nil {
					s.logRegistrationError(err, "sending registration proof:")
					conn.Close()
					time.Sleep(connectRetryDelay)
					s.connectionAttempts++
					continue
				}

				response = &msg.RegisterResponse{}
				if err := msg.ReadMessageWithTimeout(conn, response, msg.RegistrationReplyTimeout); err != nil {
					s.logRegistrationError(err, "decoding register response:")
					conn.Close()
					time.Sleep(connectRetryDelay)
					s.connectionAttempts++
					continue
				}
			}

			// If get a freeze then spin here as server going to reboot
			if response.Freeze {
				log.Info("server is going to reboot, waiting for it to start...")
				conn.Close()
				time.Sleep(40 * time.Second)
				continue
			}

			// If registration rejected, log and exit
			if !response.Success {
				if response.Error != "" {
					log.Error("registration rejected", "reason", response.Error)
				} else {
					log.Error("registration rejected")
				}
				conn.Close()
				time.Sleep(connectRetryDelay)
				s.connectionAttempts++
				continue
			}

			log.Info("registered with server", "server", serverAddr, "version", response.Version)
			if response.AgentEndpoint != "" {
				s.agentClient.serverListMutex.Lock()
				s.agentClient.knownServerAddresses[response.AgentEndpoint] = true
				s.aliases[response.AgentEndpoint] = true
				s.agentClient.serverListMutex.Unlock()
			}

			// Store the agent token and server URL at AgentClient level
			// Note: All servers in the zone generate identical tokens (deterministic HMAC),
			// new ones once the space is transferred to another user
			s.agentClient.locked.Store(response.Locked)

			s.agentClient.credentialsMutex.Lock()
			if s.agentClient.agentToken == "" {
				s.agentClient.serverURL = response.ServerURL
			} else if s.agentClient.agentToken != response.AgentToken {
				agentpackages.Invalidate("libs.zip") // the old owner's
			}
			s.agentClient.agentToken = response.AgentToken
			s.agentClient.agentCliToken = response.AgentCliToken
			s.agentClient.credentialsMutex.Unlock()

			// If 1st registration then start the ssh server if required
			s.agentClient.firstRegistrationMutex.Lock()
			if s.agentClient.firstRegistration {
				s.agentClient.firstRegistration = false

				// Remember the feature flags
				s.agentClient.withTerminal = response.WithTerminal && !cfg.DisableTerminal
				s.agentClient.withVSCodeTunnel = response.WithVSCodeTunnel && cfg.VSCodeTunnel != ""
				s.agentClient.withCodeServer = response.WithCodeServer && cfg.Port.CodeServer > 0
				s.agentClient.withSSH = response.WithSSH && s.agentClient.sshPort > 0
				s.agentClient.withRunCommand = response.WithRunCommand && !cfg.DisableSpaceIO

				// If ssh port given then test if to start the ssh server
				if s.agentClient.withSSH {
					// Add the ssh port to the map
					s.agentClient.tcpPortMap[fmt.Sprintf("%d", s.agentClient.sshPort)] = "SSH"

					// Test if the ssh port is open
					conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", s.agentClient.sshPort))
					if err != nil {
						// Report public-key auth attempts to the servers for
						// audit; only the agent-managed sshd can see them —
						// templates running their own sshd are not covered.
						sshd.AuthResultFunc = func(success bool, fingerprint, remoteAddr string) {
							s.agentClient.SendSSHAuthResult(success, fingerprint, remoteAddr)
						}
						sshd.ListenAndServe(s.agentClient.sshPort, response.SSHHostSigner)
						s.agentClient.usingInternalSSH = true
					} else {
						log.Info("using external ssh server on port", "port", s.agentClient.sshPort)
						conn.Close()
					}
				}

				// Fetch and start code server
				if s.agentClient.withCodeServer {
					go startCodeServer(cfg.Port.CodeServer)
				}

				// Fetch and start vscode tunnel
				if s.agentClient.withVSCodeTunnel {
					go startVSCodeTunnel(cfg.VSCodeTunnel)
				}

				// Restore persistent port forwards from server
				if len(response.PortForwards) > 0 {
					go s.restorePortForwards(response.PortForwards)
				}
			}
			s.agentClient.firstRegistrationMutex.Unlock()

			// Apply the space's job definitions on every registration so a
			// reconnect picks up changes made while the agent was offline.
			spacejobs.Update(response.Jobs, response.JobsEnabled)

			// And the template's sync project, as it is now.
			s.agentClient.setTemplateSyncProject(response.SyncProject)

			// Update health check config on every registration (template may have changed)
			s.agentClient.UpdateHealthCheckConfig(msg.HealthConfig{
				HealthCheckType:          response.HealthCheckType,
				HealthCheckConfig:        response.HealthCheckConfig,
				HealthCheckSkipSSLVerify: response.HealthCheckSkipSSLVerify,
				HealthCheckTimeout:       response.HealthCheckTimeout,
				HealthCheckInterval:      response.HealthCheckInterval,
				HealthCheckMaxFailures:   response.HealthCheckMaxFailures,
				HealthCheckAutoRestart:   response.HealthCheckAutoRestart,
			})

			// Save the keys and github usernames
			s.agentClient.lastPublicSSHKeys = response.SSHKeys
			s.agentClient.lastPrivateSSHKey = response.SSHPrivateKey
			s.agentClient.lastGitHubUsernames = response.GitHubUsernames

			// Update the authorized keys file, private key & shell
			if s.agentClient.usingInternalSSH {
				if err := sshd.UpdateAuthorizedKeys(response.SSHKeys, response.GitHubUsernames); err != nil {
					log.WithError(err).Error("updating internal SSH server keys:")
				}
				sshd.SetShell(response.Shell)
			} else if cfg.UpdateAuthorizedKeys && s.agentClient.withSSH {
				if err := util.UpdateAuthorizedKeys(response.SSHKeys, response.GitHubUsernames); err != nil {
					log.WithError(err).Error("updating authorized keys:")
				}
			}
			if s.agentClient.withSSH {
				if err := util.UpdateSSHPrivateKey(response.SSHPrivateKey); err != nil {
					log.WithError(err).Error("updating SSH private key:")
				}
			}

			// Open the mux session
			mux, err := yamux.Client(conn, &yamux.Config{
				AcceptBacklog:          256,
				EnableKeepAlive:        true,
				KeepAliveInterval:      30 * time.Second,
				ConnectionWriteTimeout: 30 * time.Second,
				MaxStreamWindowSize:    4 * 1024 * 1024, // 4MB — 256KB default is too small for file transfers
				StreamCloseTimeout:     6 * time.Minute,
				StreamOpenTimeout:      3 * time.Second,
				LogOutput:              io.Discard,
				//Logger:                 logger.NewMuxLogger(),
			})
			if err != nil {
				log.WithError(err).Error("creating mux session:")
				s.teardownConnections()
				time.Sleep(connectRetryDelay)
				s.connectionAttempts++
				continue
			}
			s.setMux(mux)

			s.connectionAttempts = 0

			// Re-publish methods in case the knot server restarted and lost the
			// in-memory registry. No-op on first connect (nothing published yet)
			// and harmless to call repeatedly — the registry treats it as a
			// replace. Runs in a goroutine so a slow server doesn't block the
			// Accept loop.
			go s.agentClient.republishMethods()

			// Loop forever waiting for connections on the mux session
			for {
				select {
				case <-s.ctx.Done():
					log.Info("context cancelled, shutting down connection to server:", "server", s.address)
					s.teardownConnections()
					return
				default:
					// Accept a new connection
					stream, err := mux.Accept()
					if err != nil {
						// Shutdown closed the session: the context's case ends the loop
						if s.ctx.Err() != nil {
							continue
						}

						log.WithError(err).Error("accepting connection:")

						// In the case of errors, destroy the session and start over
						s.teardownConnections()

						time.Sleep(connectRetryDelay)
						goto StartConnectionLoop
					}

					// Handle the connection
					go s.handleAgentClientStream(stream)
				}
			}
		}
	}()
}

// logRegistrationError logs a failure while registering, which is not an error
// when it is Shutdown that closed the connection.
func (s *agentServer) logRegistrationError(err error, text string) {
	if s.ctx.Err() != nil {
		log.WithError(err).Debug(text)
		return
	}
	log.WithError(err).Error(text)
}

func (s *agentServer) Shutdown() {
	s.cancel() // Cancel the context to stop the connection loop

	// Close and clear the connections. Shutdown is called by AgentClient.Shutdown
	// while it already holds serverListMutex, so use the locked variant.
	s.teardownConnectionsLocked()
}

// logBacklogLimit is how many messages a server's log worker holds while it
// has no connection to the server, such as while the agent first registers
// or reconnects, so a space's start-up logs aren't lost. Past it the oldest
// are dropped.
const logBacklogLimit = 1000

// logRetryInterval is how often a log worker with a backlog tries the
// server again.
const logRetryInterval = 250 * time.Millisecond

// logWorker sends the server the space's log lines and SSH auth results,
// starting with backlog.
func (s *agentServer) logWorker(backlog []func(net.Conn) error) {
	add := func(send func(net.Conn) error) {
		backlog = append(backlog, send)
		if len(backlog) > logBacklogLimit {
			backlog = backlog[len(backlog)-logBacklogLimit:]
		}
	}
	addLog := func(logMsg *msg.LogMessage) {
		if logMsg != nil {
			add(s.sendLog(logMsg))
		}
	}
	addAuth := func(authResult *msg.SSHAuthResultMessage) {
		if authResult != nil {
			add(func(conn net.Conn) error { return msg.SendSSHAuthResult(conn, authResult) })
		}
	}

	retry := time.NewTicker(logRetryInterval)
	defer retry.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case logMsg := <-s.logChannel:
			addLog(logMsg)
		case authResult := <-s.authChannel:
			addAuth(authResult)
		case <-retry.C:
		}

		// In order, until one can't be sent yet. The queues are emptied
		// meanwhile, so that they don't fill up behind a long backlog.
		for len(backlog) > 0 && s.sendOnLogConn(backlog[0]) {
			backlog = backlog[1:]
			for queued := true; queued; {
				select {
				case logMsg := <-s.logChannel:
					addLog(logMsg)
				case authResult := <-s.authChannel:
					addAuth(authResult)
				default:
					queued = false
				}
			}
		}
		if len(backlog) == 0 {
			backlog = nil // frees what was sent
		}
	}
}

// sendLog returns what sends a log line on the log stream.
func (s *agentServer) sendLog(logMsg *msg.LogMessage) func(net.Conn) error {
	return func(conn net.Conn) error {
		err := msg.SendLogMessage(conn, logMsg)
		if err == nil {
			s.hadLog.Store(true)
		}
		return err
	}
}

// sendOnLogConn delivers a message on this server's log stream, opening the
// stream lazily. logWorker is the only writer, so frames never interleave;
// muxSession/logConn are mutated by the connection goroutine under
// serverListMutex, so they are read under the same lock to observe
// reconnects and not race the teardown. The lock isn't held while opening the
// stream or sending: a server that has stopped reading would hold up the
// agent and the log for the others. The teardown closes the stream, which
// ends a send.
//
// It reports whether the message is done with: sent, or dropped as too
// large to send. One that wasn't, because the agent isn't connected to the
// server yet or the stream failed, is kept by logWorker and sent once the
// connection is back.
func (s *agentServer) sendOnLogConn(send func(net.Conn) error) bool {
	s.agentClient.serverListMutex.RLock()
	mux, conn := s.muxSession, s.logConn
	s.agentClient.serverListMutex.RUnlock()

	if mux == nil || mux.IsClosed() {
		return false
	}
	if conn == nil {
		// Logged locally only: copied to the space's log, a failure here
		// would queue another record to send, and another, without end.
		log.Local().Debug("opening logging connection to", "agent", s.address)

		var err error
		conn, err = mux.Open()
		if err != nil {
			log.Local().Error("failed to open mux session for server", "server", s.address)
			return false
		}
		s.agentClient.serverListMutex.Lock()
		current := s.muxSession == mux
		if current {
			s.logConn = conn
		}
		s.agentClient.serverListMutex.Unlock()
		if !current { // torn down meanwhile
			conn.Close()
			return false
		}
	}

	if err := send(conn); err != nil {
		// A message too large to send was not written, so the stream is
		// still good; drop the message rather than keep it at the head of
		// the backlog, where it would hold back everything after it.
		if errors.Is(err, msg.ErrMessageTooLarge) {
			log.Local().Warn("dropped a message too large to send to server", "server", s.address, "error", err)
			return true
		}
		log.Local().Error("failed to send message to server", "server", s.address)
		conn.Close()
		s.agentClient.serverListMutex.Lock()
		if s.logConn == conn {
			s.logConn = nil
		}
		s.agentClient.serverListMutex.Unlock()
		return false
	}
	return true
}

func (s *agentServer) handleAgentClientStream(stream net.Conn) {
	defer stream.Close()

	cfg := config.GetAgentConfig()

	// Read the command
	cmd, err := msg.ReadCommand(stream)
	if err != nil {
		if errors.Is(err, io.EOF) {
			// Closed without a command
			log.WithError(err).Debug("stream closed before its command:")
			return
		}
		log.WithError(err).Error("reading command:")
		return
	}

	switch cmd {
	case byte(msg.CmdPing):
		err := msg.WriteMessage(stream, &msg.Pong{
			Payload: "pong",
		})
		if err != nil {
			log.WithError(err).Error("sending pong:")
		}

	case byte(msg.CmdScriptLibsChanged):
		// A lib-type script changed on the server — drop the cached libs.zip
		// package; the next request rebuilds it from the server.
		agentpackages.Invalidate("libs.zip")
		log.Info("script libraries changed on server; libs.zip cache dropped")

	case byte(msg.CmdUpdateHealthConfig):
		var healthConfig msg.HealthConfig
		if err := msg.ReadMessage(stream, &healthConfig); err != nil {
			log.WithError(err).Error("reading health config message:")
			return
		}
		s.agentClient.UpdateHealthCheckConfig(healthConfig)
		log.Info("updated health check config", "type", healthConfig.HealthCheckType)

	case byte(msg.CmdUpdateAuthorizedKeys):
		var updateAuthorizedKeys msg.UpdateAuthorizedKeys
		if err := msg.ReadMessage(stream, &updateAuthorizedKeys); err != nil {
			log.WithError(err).Error("reading update authorized keys message:")
			return
		}

		// Test if the keys have changed
		s.agentClient.keysMutex.Lock()

		authKeysChanged := !reflect.DeepEqual(updateAuthorizedKeys.SSHKeys, s.agentClient.lastPublicSSHKeys) || !reflect.DeepEqual(updateAuthorizedKeys.GitHubUsernames, s.agentClient.lastGitHubUsernames)
		privateKeyChanged := strings.TrimSpace(updateAuthorizedKeys.SSHPrivateKey) != strings.TrimSpace(s.agentClient.lastPrivateSSHKey)

		if authKeysChanged || privateKeyChanged {
			s.agentClient.lastPublicSSHKeys = updateAuthorizedKeys.SSHKeys
			s.agentClient.lastPrivateSSHKey = updateAuthorizedKeys.SSHPrivateKey
			s.agentClient.lastGitHubUsernames = updateAuthorizedKeys.GitHubUsernames

			if authKeysChanged {
				if s.agentClient.usingInternalSSH {
					if err := sshd.UpdateAuthorizedKeys(updateAuthorizedKeys.SSHKeys, updateAuthorizedKeys.GitHubUsernames); err != nil {
						log.WithError(err).Error("updating internal SSH server keys:")
					}
				} else if cfg.UpdateAuthorizedKeys && s.agentClient.withSSH {
					if err := util.UpdateAuthorizedKeys(updateAuthorizedKeys.SSHKeys, updateAuthorizedKeys.GitHubUsernames); err != nil {
						log.WithError(err).Error("updating authorized keys:")
					}
				}
			}

			if privateKeyChanged && s.agentClient.withSSH {
				if err := util.UpdateSSHPrivateKey(updateAuthorizedKeys.SSHPrivateKey); err != nil {
					log.WithError(err).Error("updating SSH private key:")
				}
			}
		}
		s.agentClient.keysMutex.Unlock()

	case byte(msg.CmdUpdateShell):
		var updateShell msg.UpdateShell
		if err := msg.ReadMessage(stream, &updateShell); err != nil {
			log.WithError(err).Error("reading update shell message:")
			return
		}

		if s.agentClient.usingInternalSSH {
			sshd.SetShell(updateShell.Shell)
		}

	case byte(msg.CmdTerminal):
		var terminal msg.Terminal
		if err := msg.ReadMessage(stream, &terminal); err != nil {
			log.WithError(err).Error("reading terminal message:")
			return
		}

		if s.agentClient.withTerminal {
			startTerminal(stream, terminal.Shell, s.agentClient)
		}

	case byte(msg.CmdVSCodeTunnelTerminal):
		if s.agentClient.withVSCodeTunnel {
			startVSCodeTunnelTerminal(stream, s.agentClient)
		}

	case byte(msg.CmdCodeServer):
		if s.agentClient.withCodeServer {
			agentproxy.ProxyTcp(stream, fmt.Sprintf("%d", cfg.Port.CodeServer), s.agentClient.MarkActivity)
		}

	case byte(msg.CmdProxyTCPPort):
		var tcpPort msg.TcpPort
		if err := msg.ReadMessage(stream, &tcpPort); err != nil {
			log.WithError(err).Error("reading tcp port message:")
			return
		}

		/* 		// Check if the port is allowed
		   		_, okTcp := tcpPortMap[fmt.Sprintf("%d", tcpPort.Port)]
		   		_, okHttp := httpPortMap[fmt.Sprintf("%d", tcpPort.Port)]
		   		if !okTcp && !okHttp {
		   			log.Error("tcp port  is not allowed", "port", tcpPort.Port)
		   			return
		   		} */

		s.agentClient.tcpConnectionsTotal.Add(1)
		agentproxy.ProxyTcp(stream, fmt.Sprintf("%d", tcpPort.Port), s.agentClient.MarkActivity)

	case byte(msg.CmdProxyVNC):
		if cfg.Port.VNCHttp > 0 {
			agentproxy.ProxyTcpTls(stream, fmt.Sprintf("%d", cfg.Port.VNCHttp), "127.0.0.1", true, s.agentClient.MarkActivity)
		}

	case byte(msg.CmdProxyHTTP):
		var httpPort msg.HttpPort
		if err := msg.ReadMessage(stream, &httpPort); err != nil {
			log.WithError(err).Error("reading tcp port message:")
			return
		}

		// Check if the port is allowed in the http map
		if _, ok := s.agentClient.httpPortMap[fmt.Sprintf("%d", httpPort.Port)]; ok {
			s.agentClient.httpRequestsTotal.Add(1)
			agentproxy.ProxyTcp(stream, fmt.Sprintf("%d", httpPort.Port), s.agentClient.MarkActivity)
		} else if _, ok := s.agentClient.httpsPortMap[fmt.Sprintf("%d", httpPort.Port)]; ok {
			s.agentClient.httpRequestsTotal.Add(1)
			agentproxy.ProxyTcpTls(stream, fmt.Sprintf("%d", httpPort.Port), httpPort.ServerName, true, s.agentClient.MarkActivity)
		} else {
			log.Error("http port  is not allowed", "port", httpPort.Port)
		}

	case byte(msg.CmdTunnelPort):
		var reversePort msg.TcpPort
		if err := msg.ReadMessage(stream, &reversePort); err != nil {
			log.WithError(err).Error("reading reverse port message:")
			return
		}

		s.agentPortListenAndServe(stream, reversePort.Port)

	case byte(msg.CmdRunCommand):
		var runCmd msg.RunCommandMessage
		if err := msg.ReadMessage(stream, &runCmd); err != nil {
			log.WithError(err).Error("reading run command message:")
			return
		}

		if s.agentClient.withRunCommand {
			s.agentClient.MarkActivity()
			handleRunCommandExecution(stream, runCmd)
		}

	case byte(msg.CmdMirrorLog):
		var batch msg.MirrorLogMessage
		if err := msg.ReadMessage(stream, &batch); err != nil {
			log.WithError(err).Error("reading mirror log message:")
			return
		}

		// Delivery runs off the read loop; the yamux stream delivers
		// batches in order and the server only sends the next one after
		// this read, so at most one delivery goroutine is in flight per
		// sink regardless of how slow the local log service is.
		go handleMirrorLog(s.agentClient, &batch)

	case byte(msg.CmdCopyFile):
		var copyCmd msg.CopyFileMessage
		if err := msg.ReadMessage(stream, &copyCmd); err != nil {
			log.WithError(err).Error("reading copy file message:")
			return
		}

		if s.agentClient.withRunCommand {
			handleCopyFileExecution(stream, copyCmd)
		}

	case byte(msg.CmdGrep):
		var g msg.GrepMessage
		if err := msg.ReadMessage(stream, &g); err != nil {
			log.WithError(err).Error("reading grep message:")
			return
		}
		if s.agentClient.withRunCommand {
			handleGrepExecution(stream, g)
		}

	case byte(msg.CmdFind):
		var f msg.FindMessage
		if err := msg.ReadMessage(stream, &f); err != nil {
			log.WithError(err).Error("reading find message:")
			return
		}
		if s.agentClient.withRunCommand {
			handleFindExecution(stream, f)
		}

	case byte(msg.CmdSed):
		var sd msg.SedMessage
		if err := msg.ReadMessage(stream, &sd); err != nil {
			log.WithError(err).Error("reading sed message:")
			return
		}
		if s.agentClient.withRunCommand {
			handleSedExecution(stream, sd)
		}

	case byte(msg.CmdEditFile):
		var e msg.EditFileMessage
		if err := msg.ReadMessage(stream, &e); err != nil {
			log.WithError(err).Error("reading edit message:")
			return
		}
		if s.agentClient.withRunCommand {
			handleEditFileExecution(stream, e)
		}

	case byte(msg.CmdDeleteFile):
		var d msg.DeleteFileMessage
		if err := msg.ReadMessage(stream, &d); err != nil {
			log.WithError(err).Error("reading delete file message:")
			return
		}
		if s.agentClient.withRunCommand {
			handleDeleteFileExecution(stream, d)
		}

	case byte(msg.CmdPortForward):
		var portCmd msg.PortForwardRequest
		if err := msg.ReadMessage(stream, &portCmd); err != nil {
			log.WithError(err).Error("reading port forward message:")
			return
		}

		handlePortForwardExecution(stream, portCmd, s.agentClient)

	case byte(msg.CmdPortList):
		handlePortListExecution(stream, s.agentClient)

	case byte(msg.CmdPortStop):
		var portCmd msg.PortStopRequest
		if err := msg.ReadMessage(stream, &portCmd); err != nil {
			log.WithError(err).Error("reading port stop message:")
			return
		}

		handlePortStopExecution(stream, portCmd, s.agentClient)

	case byte(msg.CmdThrottlePort):
		var throttleCmd msg.ThrottlePortRequest
		if err := msg.ReadMessage(stream, &throttleCmd); err != nil {
			log.WithError(err).Error("reading throttle port message:")
			return
		}

		handleThrottlePortExecution(stream, throttleCmd)

	case byte(msg.CmdExecuteScript):
		var execMsg msg.ExecuteScriptMessage
		if err := msg.ReadMessage(stream, &execMsg); err != nil {
			log.WithError(err).Error("reading execute script message:")
			return
		}

		handleExecuteScript(stream, execMsg)

	case byte(msg.CmdExecuteScriptStream):
		var execMsg msg.ExecuteScriptStreamMessage
		if err := msg.ReadMessage(stream, &execMsg); err != nil {
			log.WithError(err).Error("reading execute script stream message:")
			return
		}

		handleExecuteScriptStream(stream, execMsg)

	case byte(msg.CmdCallMethod):
		var callMsg msg.CallMethodRequest
		if err := msg.ReadMessage(stream, &callMsg); err != nil {
			log.WithError(err).Error("reading call method message:")
			return
		}

		handleCallMethodExecution(stream, s.agentClient, callMsg)

	case byte(msg.CmdCallMethodBatch):
		var batchMsg msg.CallMethodBatchRequest
		if err := msg.ReadMessage(stream, &batchMsg); err != nil {
			log.WithError(err).Error("reading call method batch message:")
			return
		}

		handleCallMethodBatchExecution(stream, s.agentClient, batchMsg)

	case byte(msg.CmdTunnelStart):
		var tunnelCmd msg.TunnelStartRequest
		if err := msg.ReadMessage(stream, &tunnelCmd); err != nil {
			log.WithError(err).Error("reading tunnel start message:")
			return
		}

		handleTunnelStartExecution(stream, tunnelCmd, s.agentClient)

	case byte(msg.CmdTunnelStop):
		var tunnelCmd msg.TunnelStopRequest
		if err := msg.ReadMessage(stream, &tunnelCmd); err != nil {
			log.WithError(err).Error("reading tunnel stop message:")
			return
		}

		handleTunnelStopExecution(stream, tunnelCmd)

	case byte(msg.CmdTunnelList):
		handleTunnelListExecution(stream)

	case byte(msg.CmdJobsList):
		handleJobsListExecution(stream)

	case byte(msg.CmdJobsRun):
		var runMsg msg.JobsRunMessage
		if err := msg.ReadMessage(stream, &runMsg); err != nil {
			log.WithError(err).Error("reading jobs run message:")
			return
		}
		handleJobsRunExecution(stream, runMsg)

	case byte(msg.CmdUpdateRestrictions):
		var updateMsg msg.UpdateRestrictionsMessage
		if err := msg.ReadMessage(stream, &updateMsg); err != nil {
			log.WithError(err).Error("reading update restrictions message:")
			return
		}
		s.agentClient.locked.Store(updateMsg.Locked)

	case byte(msg.CmdSyncFlush):
		ctx, cancel := context.WithTimeout(context.Background(), syncFlushFor)
		var response msg.SyncFlushResponse
		if err := s.agentClient.syncFlush(ctx); err != nil {
			response.Error = err.Error()
		}
		cancel()
		if err := msg.WriteMessage(stream, &response); err != nil {
			log.WithError(err).Error("writing sync flush response:")
		}

	case byte(msg.CmdUpdateJobs):
		var updateMsg msg.UpdateJobsMessage
		if err := msg.ReadMessage(stream, &updateMsg); err != nil {
			log.WithError(err).Error("reading update jobs message:")
			return
		}
		handleUpdateJobsExecution(updateMsg)

	default:
		log.Error("unknown command:", "cmd", cmd)
	}
}

func (s *agentServer) restorePortForwards(forwards []model.PortForwardEntry) {
	for _, entry := range forwards {
		server := s.agentClient.GetServerURL()
		token := s.agentClient.GetAgentToken()
		if server == "" || token == "" {
			log.Error("cannot restore port forwards: missing credentials")
			return
		}

		cfg := config.GetAgentConfig()

		if portforward.IsPortForwarded(entry.LocalPort) {
			log.Warn("skipping port forward restore, port already forwarded", "local_port", entry.LocalPort)
			continue
		}

		forwardCtx, cancel := context.WithCancel(context.Background())
		info := portforward.StartForward(entry.LocalPort, entry.RemotePort, entry.Space, cancel)
		portforward.MarkPersistent(entry.LocalPort)

		go func(e model.PortForwardEntry) {
			listener := portforward.RunTCPForwarderViaAgentWithContext(
				forwardCtx,
				server,
				fmt.Sprintf("127.0.0.1:%d", e.LocalPort),
				e.Space,
				int(e.RemotePort),
				token,
				cfg.TLS.SkipVerify,
			)
			if listener != nil {
				portforward.StoreListener(e.LocalPort, listener)
			}

			<-forwardCtx.Done()
			portforward.StopForwardIfMatch(e.LocalPort, info)
		}(entry)

		log.Info("restored persistent port forward", "local_port", entry.LocalPort, "space", entry.Space, "remote_port", entry.RemotePort)
	}
}

// pinnedCertVerifier returns a TLS VerifyPeerCertificate callback that
// accepts the certificate whose public key hashes to the pinned sha256
// fingerprint (hex). An empty pin verifies nothing beyond TLS itself —
// used by agents provisioned before pinning, where the registration proof
// remains the real gate.
func pinnedCertVerifier(fingerprint string) func([][]byte, [][]*x509.Certificate) error {
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if fingerprint == "" {
			return nil
		}
		for _, raw := range rawCerts {
			cert, err := x509.ParseCertificate(raw)
			if err != nil {
				continue
			}
			spki, err := x509.MarshalPKIXPublicKey(cert.PublicKey)
			if err != nil {
				continue
			}
			sum := sha256.Sum256(spki)
			if hex.EncodeToString(sum[:]) == strings.ToLower(fingerprint) {
				return nil
			}
		}
		return fmt.Errorf("server certificate does not match the pinned fingerprint")
	}
}

// dialViaRelay opens the agent connection to serverAddr through the local
// relay channel, with the same TLS configuration (and so the same pinned
// certificate check) as a direct dial.
func dialViaRelay(spec *relay.DialSpec, serverAddr string, tlsConfig *tls.Config) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	raw, err := spec.Dial(ctx, serverAddr)
	if err != nil {
		return nil, err
	}
	tlsConn := tls.Client(raw, tlsConfig)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	return tlsConn, nil
}
