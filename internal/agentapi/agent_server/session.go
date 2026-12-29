package agent_server

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spacejobs"

	"github.com/hashicorp/yamux"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/logger"
)

// How long the server waits for an agent's answer. 5 seconds, the default
// for a message, is too short for anything the agent does work for first.
const (
	// agentReplyTimeout is for requests the agent acts on at once, such as
	// starting a port forward or a tunnel: long enough for an agent on a
	// busy host, or one dialling a tunnel server.
	agentReplyTimeout = 30 * time.Second
	// agentWorkTimeout is for file work, which can take minutes on large
	// files or trees: copies, writes, finds, greps and deletes.
	agentWorkTimeout = 10 * time.Minute
)

// The most the server reads of an agent's reply. The agent is untrusted, so
// none is read with the general 1 GiB cap unless its size is the user's
// to choose.
const (
	// maxListReplySize caps a list the agent returns: port forwards,
	// tunnels, scheduled jobs. Each entry is a few names and numbers.
	maxListReplySize = 1 << 20

	// maxRestrictedReplySize caps the large replies (command output,
	// script, method and file operation results) from a restricted
	// space's agent. A command's output is sent twice, interleaved and
	// as stdout and stderr apart, so this leaves 32 MiB of output. An
	// ordinary space's agent keeps msg.MaxMessageSize, as the API puts no
	// limit on these; whole-file copies keep it for every space, as their
	// size is the file's.
	maxRestrictedReplySize = 64 << 20
)

// replyLimit is the cap on a large reply from the session's agent: see
// maxRestrictedReplySize.
func (s *Session) replyLimit() uint32 {
	if s.Restricted || s.ViaRelay {
		return maxRestrictedReplySize
	}
	return msg.MaxMessageSize
}

// replyReadError is the error answered for a reply that could not be read.
func replyReadError(err error, limit uint32) string {
	if errors.Is(err, msg.ErrMessageTooLarge) {
		return fmt.Sprintf("the agent's reply is over the %d byte limit", limit)
	}
	return "Failed to read response from agent"
}

// runCommandWait is how long to wait for a command's result: the agent
// answers when the command ends, which may take as long as its timeout, 30
// seconds when none is given.
func runCommandWait(timeoutSeconds int) time.Duration {
	timeout := time.Duration(timeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return timeout + agentReplyTimeout
}

// Struct holding the state / registration information of an agent
type Session struct {
	Id                    string
	Version               string
	PeerPort              uint16
	UserId                string // owner of the space, used for log sink scoping
	Username              string // owner's username, attached to mirrored/forwarded logs
	SpaceName             string // space name, attached to mirrored/forwarded logs
	ViaRelay              bool   // the agent connected through the relay: the space runs restricted
	Restricted            bool   // the space was restricted when its agent registered: its replies are capped (replyLimit)
	HasCodeServer         bool
	SSHPort               int
	VNCHttpPort           int
	HasTerminal           bool
	TcpPorts              map[string]string
	HttpPorts             map[string]string
	DefaultHttpPort       string // the agent's first web port, as it reports it; empty from older agents
	HasVSCodeTunnel       bool
	VSCodeTunnelName      string
	CPUPercent            float64
	CPUCores              float64
	MemoryUsedBytes       uint64
	MemoryLimitBytes      uint64
	DiskUsedBytes         uint64
	DiskLimitBytes        uint64
	ActivityWriteCount    uint32
	ActivityCreateCount   uint32
	ActivityDeleteCount   uint32
	ActivityRenameCount   uint32
	ActivityDistinctPaths uint32
	LastActivityAtUnix    int64
	MethodCallsTotal      uint64
	HTTPRequestsTotal     uint64
	TCPConnectionsTotal   uint64
	ActiveMethodCalls     int64
	MethodRPS             float64
	HTTPRPS               float64
	TCPRPS                float64
	LastStateAt           time.Time
	lastStateAtMu         sync.Mutex
	LastPingAt            time.Time
	lastPingAtMu          sync.Mutex
	MuxSession            *yamux.Session // nil until the agent has its register response: see setConnected
	libsChanged           bool           // script libraries changed before MuxSession was set; guarded by sessionMutex
	reported              bool           // the agent has reported its state: see setReported
	logger                logger.Logger

	// SSHKeysMux is held while sending the agent its SSH keys, and guards
	// SSHKeySources, what those it was last sent were made from.
	SSHKeysMux    sync.Mutex
	SSHKeySources []string

	// The log history
	LogHistoryMutex *sync.RWMutex
	LogHistory      []*msg.LogMessage

	// The list of listeners for log messages
	LogListenersMutex *sync.RWMutex
	LogListeners      map[string]chan *msg.LogMessage
}

// creates a new agent session
func NewSession(spaceId string, version string) *Session {
	return &Session{
		Id:                spaceId,
		Version:           version,
		logger:            log.WithGroup("agent"),
		HasCodeServer:     false,
		SSHPort:           0,
		VNCHttpPort:       0,
		HasTerminal:       false,
		TcpPorts:          make(map[string]string, 0),
		HttpPorts:         make(map[string]string, 0),
		LastStateAt:       time.Now().UTC(),
		LastPingAt:        time.Now().UTC(),
		MuxSession:        nil,
		LogHistoryMutex:   &sync.RWMutex{},
		LogHistory:        make([]*msg.LogMessage, 0),
		LogListenersMutex: &sync.RWMutex{},
		LogListeners:      make(map[string]chan *msg.LogMessage),
	}
}

// GetLastStateAt returns the time of the last state report. LastStateAt is
// written by the agent state handler and the stale-session checker from
// different goroutines, so all access goes through these helpers.
func (s *Session) GetLastStateAt() time.Time {
	s.lastStateAtMu.Lock()
	defer s.lastStateAtMu.Unlock()
	return s.LastStateAt
}

// SetLastStateAt records the time of the last state report.
func (s *Session) SetLastStateAt(t time.Time) {
	s.lastStateAtMu.Lock()
	defer s.lastStateAtMu.Unlock()
	s.LastStateAt = t
}

// GetLastPingAt returns the time of the last successful mux ping.
func (s *Session) GetLastPingAt() time.Time {
	s.lastPingAtMu.Lock()
	defer s.lastPingAtMu.Unlock()
	return s.LastPingAt
}

// SetLastPingAt records the time of the last successful mux ping.
func (s *Session) SetLastPingAt(t time.Time) {
	s.lastPingAtMu.Lock()
	defer s.lastPingAtMu.Unlock()
	s.LastPingAt = t
}

// TelemetryLive reports whether a real agent state report (CmdUpdateState) has
// been received within the agent liveness window. A successful mux ping does
// NOT count: the state-reporting loop and the ping responder are independent
// goroutines, so a wedged state loop can leave a ping-alive session holding a
// frozen last reading. Callers that want to present data as "current" (e.g. the
// usage gauge) must check this rather than just session presence.
func (s *Session) TelemetryLive() bool {
	last := s.GetLastStateAt()
	if last.IsZero() {
		return false
	}
	return time.Since(last) <= AGENT_LIVENESS_TIMEOUT
}

// RegisterLogListener returns a channel that gets each log line from now on.
// For the history up to there, neither missing a line nor having one twice,
// read LogHistory in the same hold of LogHistoryMutex. An agent sends a server
// that is new to it the whole log at once, so the channel has room for that.
func (s *Session) RegisterLogListener() (string, chan *msg.LogMessage) {
	id, err := uuid.NewV7()
	if err != nil {
		s.logger.Error(err.Error())
		return "", nil
	}

	s.LogListenersMutex.Lock()
	defer s.LogListenersMutex.Unlock()

	s.LogListeners[id.String()] = make(chan *msg.LogMessage, AGENT_SESSION_LOG_HISTORY)

	return id.String(), s.LogListeners[id.String()]
}

func (s *Session) UnregisterLogListener(listenerId string) {
	s.LogListenersMutex.Lock()
	defer s.LogListenersMutex.Unlock()

	if c, ok := s.LogListeners[listenerId]; ok {
		close(c)
	}

	delete(s.LogListeners, listenerId)
}

// CloseLogListeners closes and removes every registered log listener. Called
// when the session is torn down (e.g. the space terminated) so that streaming
// log readers unblock on their channel and close the client WebSocket — the
// same way the terminal closes when the mux session ends. Entries are deleted
// as they're closed so a concurrent UnregisterLogListener won't double-close.
func (s *Session) CloseLogListeners() {
	s.LogListenersMutex.Lock()
	defer s.LogListenersMutex.Unlock()

	for id, c := range s.LogListeners {
		close(c)
		delete(s.LogListeners, id)
	}
}

func (s *Session) Ping() bool {
	// Open a connections over the mux session and write a ping command
	conn, err := s.MuxSession.Open()
	if err != nil {
		return false
	}
	defer conn.Close()

	// Write the ping command
	err = msg.WriteCommand(conn, msg.CmdPing)
	if err != nil {
		return false
	}

	// Wait for the ping response
	var pong msg.Pong
	err = msg.ReadMessageLimit(conn, &pong, 5*time.Second, msg.MaxSmallMessageSize)
	if err != nil || pong.Payload != "pong" {
		return false
	}

	return true
}

func (s *Session) SendUpdateAuthorizedKeys(sshKeys []string, sshPrivateKey string, githubUsernames []string) error {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return err
	}
	defer conn.Close()

	// Write the update authorized keys command
	err = msg.WriteCommand(conn, msg.CmdUpdateAuthorizedKeys)
	if err != nil {
		s.logger.WithError(err).Error("writing update authorized keys command:")
		return err
	}

	// Write the update authorized keys message
	err = msg.WriteMessage(conn, &msg.UpdateAuthorizedKeys{
		SSHKeys:         sshKeys,
		SSHPrivateKey:   sshPrivateKey,
		GitHubUsernames: githubUsernames,
	})
	if err != nil {
		s.logger.WithError(err).Error("writing update authorized keys message:")
		return err
	}

	return nil
}

func (s *Session) SendUpdateShell(shell string) error {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return err
	}
	defer conn.Close()

	// Write the update shell command
	err = msg.WriteCommand(conn, msg.CmdUpdateShell)
	if err != nil {
		s.logger.WithError(err).Error("writing update shell command:")
		return err
	}

	// Write the update shell message
	err = msg.WriteMessage(conn, &msg.UpdateShell{
		Shell: shell,
	})
	if err != nil {
		s.logger.WithError(err).Error("writing update shell message:")
		return err
	}

	return nil
}

func (s *Session) SendUpdateHealthConfig(config *msg.HealthConfig) error {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return err
	}
	defer conn.Close()

	err = msg.WriteCommand(conn, msg.CmdUpdateHealthConfig)
	if err != nil {
		s.logger.WithError(err).Error("writing update health config command:")
		return err
	}

	err = msg.WriteMessage(conn, config)
	if err != nil {
		s.logger.WithError(err).Error("writing update health config message:")
		return err
	}

	return nil
}

func (s *Session) SendRunCommand(runCmd *msg.RunCommandMessage) (chan *msg.RunCommandResponse, error) {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return nil, err
	}

	// Create a response channel
	responseChannel := make(chan *msg.RunCommandResponse, 1)

	// Handle the command in a goroutine
	go func() {
		defer conn.Close()
		defer close(responseChannel)

		// Write the run command
		err = msg.WriteCommand(conn, msg.CmdRunCommand)
		if err != nil {
			s.logger.WithError(err).Error("writing run command:")
			responseChannel <- &msg.RunCommandResponse{
				Success: false,
				Error:   "Failed to send command to agent",
			}
			return
		}

		// Write the run command message
		err = msg.WriteMessage(conn, runCmd)
		if err != nil {
			s.logger.WithError(err).Error("writing run command message:")
			responseChannel <- &msg.RunCommandResponse{
				Success: false,
				Error:   "Failed to send command message to agent",
			}
			return
		}

		var response msg.RunCommandResponse
		limit := s.replyLimit()
		err = msg.ReadMessageLimit(conn, &response, runCommandWait(runCmd.Timeout), limit)
		if err != nil {
			s.logger.WithError(err).Error("reading run command response:")
			responseChannel <- &msg.RunCommandResponse{
				Success: false,
				Error:   replyReadError(err, limit),
			}
			return
		}

		responseChannel <- &response
	}()

	return responseChannel, nil
}

func (s *Session) SendCopyFile(copyCmd *msg.CopyFileMessage) (chan *msg.CopyFileResponse, error) {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return nil, err
	}

	// Create a response channel
	responseChannel := make(chan *msg.CopyFileResponse, 1)

	// Handle the command in a goroutine
	go func() {
		defer conn.Close()
		defer close(responseChannel)

		// Write the copy file command
		err = msg.WriteCommand(conn, msg.CmdCopyFile)
		if err != nil {
			s.logger.WithError(err).Error("writing copy file command:")
			responseChannel <- &msg.CopyFileResponse{
				Success: false,
				Error:   "Failed to send command to agent",
			}
			return
		}

		// Write the copy file message
		err = msg.WriteMessage(conn, copyCmd)
		if err != nil {
			s.logger.WithError(err).Error("writing copy file message:")
			responseChannel <- &msg.CopyFileResponse{
				Success: false,
				Error:   "Failed to send command message to agent",
			}
			return
		}

		// Read the response
		var response msg.CopyFileResponse
		err = msg.ReadMessageWithTimeout(conn, &response, agentWorkTimeout)
		if err != nil {
			s.logger.WithError(err).Error("reading copy file response:")
			responseChannel <- &msg.CopyFileResponse{
				Success: false,
				Error:   "Failed to read response from agent",
			}
			return
		}

		responseChannel <- &response
	}()

	return responseChannel, nil
}

// sendSingleShot is the generic send-receive loop shared by every single-shot
// file-ops session method. It opens a muxed stream, writes the command byte +
// message, reads the typed response into a channel, and returns. On failure
// the goroutine returns without sending; the deferred close causes the
// receiver to read nil, which the API handlers translate into a 503 error.
func sendSingleShot[Msg any, Resp any](s *Session, cmd msg.CmdType, cmdName string, msgData *Msg) (chan *Resp, error) {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return nil, err
	}

	responseChannel := make(chan *Resp, 1)

	go func() {
		defer conn.Close()
		defer close(responseChannel)

		if err = msg.WriteCommand(conn, cmd); err != nil {
			s.logger.WithError(err).Error("writing " + cmdName + " command:")
			return
		}

		if err = msg.WriteMessage(conn, msgData); err != nil {
			s.logger.WithError(err).Error("writing " + cmdName + " message:")
			return
		}

		var response Resp
		// File operations (find with hash, large writes, recursive deletes)
		// can take minutes on big trees.
		if err = msg.ReadMessageLimit(conn, &response, agentWorkTimeout, s.replyLimit()); err != nil {
			s.logger.WithError(err).Error("reading " + cmdName + " response:")
			return
		}

		responseChannel <- &response
	}()

	return responseChannel, nil
}

// SendGrep sends a GrepMessage to the agent and returns the response.
func (s *Session) SendGrep(g *msg.GrepMessage) (chan *msg.GrepResponse, error) {
	return sendSingleShot[msg.GrepMessage, msg.GrepResponse](s, msg.CmdGrep, "grep", g)
}

// SendFind sends a FindMessage to the agent and returns the response.
func (s *Session) SendFind(f *msg.FindMessage) (chan *msg.FindResponse, error) {
	return sendSingleShot[msg.FindMessage, msg.FindResponse](s, msg.CmdFind, "find", f)
}

// SendSed sends a SedMessage to the agent and returns the response.
func (s *Session) SendSed(sd *msg.SedMessage) (chan *msg.SedResponse, error) {
	return sendSingleShot[msg.SedMessage, msg.SedResponse](s, msg.CmdSed, "sed", sd)
}

// SendEditFile sends an EditFileMessage to the agent and returns the response.
func (s *Session) SendEditFile(e *msg.EditFileMessage) (chan *msg.EditFileResponse, error) {
	return sendSingleShot[msg.EditFileMessage, msg.EditFileResponse](s, msg.CmdEditFile, "edit", e)
}

// SendDeleteFile sends a DeleteFileMessage to the agent and returns the response.
func (s *Session) SendDeleteFile(d *msg.DeleteFileMessage) (chan *msg.DeleteFileResponse, error) {
	return sendSingleShot[msg.DeleteFileMessage, msg.DeleteFileResponse](s, msg.CmdDeleteFile, "delete file", d)
}

func (s *Session) SendPortForward(portCmd *msg.PortForwardRequest) (*msg.PortForwardResponse, error) {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	// Write the port forward command
	err = msg.WriteCommand(conn, msg.CmdPortForward)
	if err != nil {
		s.logger.WithError(err).Error("writing port forward command:")
		return &msg.PortForwardResponse{Success: false, Error: "Failed to send command to agent"}, nil
	}

	// Write the port forward message
	err = msg.WriteMessage(conn, portCmd)
	if err != nil {
		s.logger.WithError(err).Error("writing port forward message:")
		return &msg.PortForwardResponse{Success: false, Error: "Failed to send command message to agent"}, nil
	}

	// Read the response
	var response msg.PortForwardResponse
	err = msg.ReadMessageLimit(conn, &response, agentReplyTimeout, msg.MaxSmallMessageSize)
	if err != nil {
		s.logger.WithError(err).Error("reading port forward response:")
		return &msg.PortForwardResponse{Success: false, Error: "Failed to read response from agent"}, nil
	}

	return &response, nil
}

func (s *Session) SendPortList() (*msg.PortListResponse, error) {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	// Write the port list command
	err = msg.WriteCommand(conn, msg.CmdPortList)
	if err != nil {
		s.logger.WithError(err).Error("writing port list command:")
		return nil, err
	}

	// Read the response
	var response msg.PortListResponse
	err = msg.ReadMessageLimit(conn, &response, agentReplyTimeout, maxListReplySize)
	if err != nil {
		s.logger.WithError(err).Error("reading port list response:")
		return nil, err
	}

	return &response, nil
}

func (s *Session) SendPortStop(portCmd *msg.PortStopRequest) (*msg.PortStopResponse, error) {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	// Write the port stop command
	err = msg.WriteCommand(conn, msg.CmdPortStop)
	if err != nil {
		s.logger.WithError(err).Error("writing port stop command:")
		return &msg.PortStopResponse{Success: false, Error: "Failed to send command to agent"}, nil
	}

	// Write the port stop message
	err = msg.WriteMessage(conn, portCmd)
	if err != nil {
		s.logger.WithError(err).Error("writing port stop message:")
		return &msg.PortStopResponse{Success: false, Error: "Failed to send command message to agent"}, nil
	}

	// Read the response
	var response msg.PortStopResponse
	err = msg.ReadMessageLimit(conn, &response, agentReplyTimeout, msg.MaxSmallMessageSize)
	if err != nil {
		s.logger.WithError(err).Error("reading port stop response:")
		return &msg.PortStopResponse{Success: false, Error: "Failed to read response from agent"}, nil
	}

	return &response, nil
}

func (s *Session) SendThrottle(req *msg.ThrottlePortRequest) (*msg.ThrottlePortResponse, error) {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	if err := msg.WriteCommand(conn, msg.CmdThrottlePort); err != nil {
		s.logger.WithError(err).Error("writing throttle command:")
		return &msg.ThrottlePortResponse{Success: false, Error: "Failed to send command to agent"}, nil
	}

	if err := msg.WriteMessage(conn, req); err != nil {
		s.logger.WithError(err).Error("writing throttle message:")
		return &msg.ThrottlePortResponse{Success: false, Error: "Failed to send message to agent"}, nil
	}

	var response msg.ThrottlePortResponse
	if err := msg.ReadMessageLimit(conn, &response, agentReplyTimeout, msg.MaxSmallMessageSize); err != nil {
		s.logger.WithError(err).Error("reading throttle response:")
		return &msg.ThrottlePortResponse{Success: false, Error: "Failed to read response from agent"}, nil
	}

	return &response, nil
}
func (s *Session) SendTunnelStart(req *msg.TunnelStartRequest) (*msg.TunnelStartResponse, error) {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	if err := msg.WriteCommand(conn, msg.CmdTunnelStart); err != nil {
		s.logger.WithError(err).Error("writing tunnel start command:")
		return &msg.TunnelStartResponse{Success: false, Error: "Failed to send command to agent"}, nil
	}
	if err := msg.WriteMessage(conn, req); err != nil {
		s.logger.WithError(err).Error("writing tunnel start message:")
		return &msg.TunnelStartResponse{Success: false, Error: "Failed to send command message to agent"}, nil
	}

	var response msg.TunnelStartResponse
	if err := msg.ReadMessageLimit(conn, &response, agentReplyTimeout, msg.MaxSmallMessageSize); err != nil {
		s.logger.WithError(err).Error("reading tunnel start response:")
		return &msg.TunnelStartResponse{Success: false, Error: "Failed to read response from agent"}, nil
	}
	return &response, nil
}

func (s *Session) SendTunnelStop(req *msg.TunnelStopRequest) (*msg.TunnelStopResponse, error) {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	if err := msg.WriteCommand(conn, msg.CmdTunnelStop); err != nil {
		s.logger.WithError(err).Error("writing tunnel stop command:")
		return &msg.TunnelStopResponse{Success: false, Error: "Failed to send command to agent"}, nil
	}
	if err := msg.WriteMessage(conn, req); err != nil {
		s.logger.WithError(err).Error("writing tunnel stop message:")
		return &msg.TunnelStopResponse{Success: false, Error: "Failed to send command message to agent"}, nil
	}

	var response msg.TunnelStopResponse
	if err := msg.ReadMessageLimit(conn, &response, agentReplyTimeout, msg.MaxSmallMessageSize); err != nil {
		s.logger.WithError(err).Error("reading tunnel stop response:")
		return &msg.TunnelStopResponse{Success: false, Error: "Failed to read response from agent"}, nil
	}
	return &response, nil
}

func (s *Session) SendTunnelList() (*msg.TunnelListResponse, error) {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	if err := msg.WriteCommand(conn, msg.CmdTunnelList); err != nil {
		s.logger.WithError(err).Error("writing tunnel list command:")
		return nil, err
	}

	var response msg.TunnelListResponse
	if err := msg.ReadMessageLimit(conn, &response, agentReplyTimeout, maxListReplySize); err != nil {
		s.logger.WithError(err).Error("reading tunnel list response:")
		return nil, err
	}
	return &response, nil
}

// SendMirrorLog pushes a batch of mirrored log records to the space's agent
// (fire and forget — the agent writes them to its local log service).
func (s *Session) SendMirrorLog(batch *msg.MirrorLogMessage) error {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return err
	}
	defer conn.Close()

	if err := msg.WriteCommand(conn, msg.CmdMirrorLog); err != nil {
		return err
	}
	return msg.WriteMessage(conn, batch)
}

// SendSyncFlush asks the space's agent to have its sync projects send the
// local changes they have not sent yet, as the space is about to stop,
// waiting up to timeout.
func (s *Session) SendSyncFlush(timeout time.Duration) error {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := msg.WriteCommand(conn, msg.CmdSyncFlush); err != nil {
		return err
	}
	var response msg.SyncFlushResponse
	if err := msg.ReadMessageLimit(conn, &response, timeout, msg.MaxSmallMessageSize); err != nil {
		return err
	}
	if response.Error != "" {
		return errors.New(response.Error)
	}
	return nil
}

// SendJobsList asks the space's agent for its scheduled jobs snapshot.
func (s *Session) SendJobsList() (*spacejobs.JobsSnapshot, error) {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	if err := msg.WriteCommand(conn, msg.CmdJobsList); err != nil {
		s.logger.WithError(err).Error("writing jobs list command:")
		return nil, err
	}

	var response spacejobs.JobsSnapshot
	if err := msg.ReadMessageLimit(conn, &response, agentReplyTimeout, maxListReplySize); err != nil {
		s.logger.WithError(err).Error("reading jobs list response:")
		return nil, err
	}
	return &response, nil
}

// SendJobsRun asks the space's agent to start a job immediately.
func (s *Session) SendJobsRun(name string) (*msg.JobsResponse, error) {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	if err := msg.WriteCommand(conn, msg.CmdJobsRun); err != nil {
		s.logger.WithError(err).Error("writing jobs run command:")
		return &msg.JobsResponse{Success: false, Error: "Failed to send command to agent"}, nil
	}
	if err := msg.WriteMessage(conn, &msg.JobsRunMessage{Name: name}); err != nil {
		s.logger.WithError(err).Error("writing jobs run message:")
		return &msg.JobsResponse{Success: false, Error: "Failed to send message to agent"}, nil
	}

	var response msg.JobsResponse
	if err := msg.ReadMessageLimit(conn, &response, agentReplyTimeout, msg.MaxSmallMessageSize); err != nil {
		s.logger.WithError(err).Error("reading jobs run response:")
		return &msg.JobsResponse{Success: false, Error: "Failed to read response from agent"}, nil
	}
	return &response, nil
}

// SendUpdateJobs pushes the space's persisted job definitions and runner
// state to the agent. Fire-and-forget: if the agent is unreachable the push
// is skipped and the definitions re-arrive in its next registration response.
// SendUpdateRestrictions tells the agent whether the space has locked its
// processes out of knot.
func (s *Session) SendUpdateRestrictions(locked bool) error {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return err
	}
	defer conn.Close()

	return msg.SendUpdateRestrictions(conn, locked)
}

func (s *Session) SendUpdateJobs(jobs []model.SpaceJob, enabled bool) error {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return err
	}
	defer conn.Close()

	return msg.SendUpdateJobs(conn, jobs, enabled)
}

func init() { service.PushRestrictionsHook = PushRestrictions }

// PushRestrictions tells the space's agent, if it's connected to this
// server, whether the space has locked its processes out of knot.
func PushRestrictions(space *model.Space) {
	if session := GetSession(space.Id); session != nil {
		if err := session.SendUpdateRestrictions(space.Restrictions.Active && space.Restrictions.Locked); err != nil {
			log.WithError(err).Warn("couldn't push the restrictions to the agent", "space_id", space.Id)
		}
	}
}
