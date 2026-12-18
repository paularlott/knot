package agentlink

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"

	"github.com/paularlott/knot/internal/agentapi/agent_client"

	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/util/netrestrictenv"
)

const (
	commandSocketPath = ".knot"
	commandSocket     = "agent.sock"
)

var (
	cancelContext       context.Context
	cancelFunc          context.CancelFunc
	agentClient         *agent_client.AgentClient
	methodsScriptRunner func(content string, args []string) error
)

// SetMethodsScriptRunner installs the daemon-side script runner used by
// handleRegisterMethodsScript. The agent daemon calls this at startup with a
// closure that creates a scriptling env, wires knot.methods.SetMethodsRegistrar
// to agentClient.RegisterMethods, and evaluates the supplied script content.
func SetMethodsScriptRunner(fn func(content string, args []string) error) {
	methodsScriptRunner = fn
}

func StartCommandSocket(agentClientObj *agent_client.AgentClient) chan struct{} {
	agentClient = agentClientObj

	log.Info("Starting command socket")

	// Create the folder for the socket in the user's home directory
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatal("Failed to get home directory", "error", err)
	}

	err = os.MkdirAll(home+"/"+commandSocketPath, os.ModePerm)
	if err != nil {
		log.Fatal("Failed to create socket directory", "error", err)
	}

	ready := make(chan struct{})
	cancelContext, cancelFunc = context.WithCancel(context.Background())
	go func() {
		// Listen on the socket
		socketPath := home + "/" + commandSocketPath + "/" + commandSocket
		os.Remove(socketPath) // Remove any existing socket
		listener, err := net.Listen("unix", socketPath)
		if err != nil {
			log.Fatal("Failed to listen on socket", "error", err)
		}
		os.Chmod(socketPath, 0700)
		close(ready) // signal that the socket is ready to accept connections
		defer func() {
			listener.Close()
			os.Remove(socketPath)
			log.Info("Command socket listener stopped")
		}()

		for {
			select {
			case <-cancelContext.Done():
				log.Info("Command socket listener stopped by context")
				return
			default:
				conn, err := listener.Accept()
				if err != nil {
					if ne, ok := err.(net.Error); ok && ne.Timeout() {
						continue // check context again
					}
					log.WithError(err).Error("Failed to accept connection")
					continue
				}

				go handleCommandConnection(conn)
			}
		}
	}()

	return ready
}

func StopCommandSocket() {
	cancelFunc()
}

func handleCommandConnection(conn net.Conn) {
	defer conn.Close()

	msg, err := receiveMsg(conn)
	if err != nil {
		// A client hanging up before sending anything is routine, not a fault
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			log.WithError(err).Debug("Failed to receive message")
		} else {
			log.WithError(err).Error("Failed to receive message")
		}
		return
	}

	// In a restricted space port forwards and tunnels are set up, changed
	// and stopped from outside only: the commands answer with the refusal.
	switch msg.Command {
	case CommandForwardPort, CommandStopPortForward, CommandThrottlePort, CommandStartTunnel, CommandStopTunnel:
		if netrestrictenv.InNetworkRestrictedSpace() {
			sendMsg(conn, CommandLocked, netrestrictenv.ForwardRefusal)
			return
		}
	// The server refuses these from a restricted space without an answer,
	// which would read as done or as a failed connection: give its refusal.
	case CommandSpaceNote, CommandSpaceStop, CommandSpaceRestart,
		CommandRegisterMethods, CommandRegisterMethodsTOML, CommandRegisterMethodsScript, CommandUnregisterMethods:
		if netrestrictenv.InNetworkRestrictedSpace() {
			sendMsg(conn, CommandLocked, netrestrictenv.APIRefusal)
			return
		}
	}

	// A locked space (knot restrict --lock) answers only what it still
	// allows: restarting or shutting the space down, handing out the
	// processes' token (good for file storage and reading the restrictions),
	// logs, and personal secrets, which the server allows unless the space
	// switched them off.
	switch msg.Command {
	case CommandConnect, CommandSpaceStop, CommandSpaceRestart, CommandLog, CommandResolveUserSecret:
	default:
		if agentClient.SpaceLocked() {
			sendMsg(conn, CommandLocked, nil)
			return
		}
	}

	switch msg.Command {
	case CommandConnect:
		handleConnect(conn, msg)

	case CommandSpaceNote:
		handleSpaceNote(conn, msg)

	case CommandSpaceSetField:
		handleSpaceSetField(conn, msg)

	case CommandSpaceGetField:
		handleSpaceGetField(conn, msg)

	case CommandSpaceStop:
		handleSpaceStop(conn, msg)

	case CommandSpaceRestart:
		handleSpaceRestart(conn, msg)

	case CommandForwardPort:
		handleForwardPort(conn, msg)

	case CommandListPortForwards:
		handleListPortForwards(conn, msg)

	case CommandStopPortForward:
		handleStopPortForward(conn, msg)

	case CommandRegisterMethods:
		handleRegisterMethods(conn, msg)

	case CommandRegisterMethodsTOML:
		handleRegisterMethodsTOML(conn, msg)

	case CommandRegisterMethodsScript:
		handleRegisterMethodsScript(conn, msg)

	case CommandUnregisterMethods:
		handleUnregisterMethods(conn, msg)

	case CommandLog:
		handleLog(conn, msg)

	case CommandStartTunnel:
		handleStartTunnel(conn, msg)

	case CommandStopTunnel:
		handleStopTunnel(conn, msg)

	case CommandListTunnels:
		handleListTunnels(conn, msg)

	case CommandThrottlePort:
		handleThrottlePort(conn, msg)

	case CommandJobsList:
		handleJobsList(conn)

	case CommandJobsRun:
		handleJobsRun(conn, msg)

	default:
		if handler := registeredHandler(msg.Command); handler != nil {
			handler(conn, msg)
		}
	}
}

// Commands from processes in the space that a registered handler answers
// rather than one built in here, such as personal secrets in Knot Pro.
var (
	handlersMu sync.RWMutex
	handlers   = map[CommandType]func(conn net.Conn, msg *CommandMsg){}
)

// RegisterHandler answers cmd from processes in the space with handler.
func RegisterHandler(cmd CommandType, handler func(conn net.Conn, msg *CommandMsg)) {
	handlersMu.Lock()
	defer handlersMu.Unlock()
	handlers[cmd] = handler
}

func registeredHandler(cmd CommandType) func(conn net.Conn, msg *CommandMsg) {
	handlersMu.RLock()
	defer handlersMu.RUnlock()
	return handlers[cmd]
}

// Client is the agent the command socket serves, for registered handlers.
func Client() *agent_client.AgentClient {
	return agentClient
}

// Reply sends a registered handler's response to the process that asked.
func Reply(conn net.Conn, response interface{}) error {
	return sendMsg(conn, CommandNil, response)
}
