package agent_client

import (
	"errors"
	"fmt"
	"time"

	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/database/model"
)

func (c *AgentClient) SendSpaceNote(note string) error {
	c.serverListMutex.RLock()
	defer c.serverListMutex.RUnlock()

	var errs []error

	for _, server := range c.serverList {
		if server.muxSession != nil && !server.muxSession.IsClosed() {
			conn, err := server.muxSession.Open()
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to open mux session for server %v: %w", server, err))
				continue
			}

			err = msg.SendSpaceNote(conn, note)
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to send space note to server %v: %w", server, err))
			}

			conn.Close()

			// If we've sent to one server then we can stop
			if err == nil {
				break
			}
		}
	}

	return errors.Join(errs...)
}

func (c *AgentClient) SendSpaceVar(name, value string) error {
	c.serverListMutex.RLock()
	defer c.serverListMutex.RUnlock()

	var errs []error

	for _, server := range c.serverList {
		if server.muxSession != nil && !server.muxSession.IsClosed() {
			conn, err := server.muxSession.Open()
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to open mux session for server %v: %w", server, err))
				continue
			}

			err = msg.SendSpaceVar(conn, name, value)
			conn.Close()
			// A refusal is the answer: say it as it is, and don't ask
			// another server.
			var refusal *msg.ServerRefusal
			if errors.As(err, &refusal) {
				return refusal
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to send space var to server %v: %w", server, err))
			}

			// If we've sent to one server then we can stop
			if err == nil {
				break
			}
		}
	}

	return errors.Join(errs...)
}

func (c *AgentClient) SendSpaceGetVar(name string) (string, error) {
	c.serverListMutex.RLock()
	defer c.serverListMutex.RUnlock()

	var errs []error

	for _, server := range c.serverList {
		if server.muxSession != nil && !server.muxSession.IsClosed() {
			conn, err := server.muxSession.Open()
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to open mux session for server %v: %w", server, err))
				continue
			}
			defer conn.Close()

			value, err := msg.SendSpaceGetVar(conn, name)
			// A refusal is the answer: don't ask another server.
			var refusal *msg.ServerRefusal
			if errors.As(err, &refusal) {
				return "", refusal
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to get space var from server %v: %w", server, err))
				continue
			}

			return value, nil
		}
	}

	return "", errors.Join(errs...)
}

func (c *AgentClient) SendSpaceStop() error {
	c.serverListMutex.RLock()
	defer c.serverListMutex.RUnlock()

	var errs []error

	for _, server := range c.serverList {
		if server.muxSession != nil && !server.muxSession.IsClosed() {
			conn, err := server.muxSession.Open()
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to open mux session for server %v: %w", server, err))
				continue
			}

			err = msg.SendSpaceStop(conn)
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to send space stop to server %v: %w", server, err))
			}

			conn.Close()

			// If we've sent to one server then we can stop
			if err == nil {
				break
			}
		}
	}

	return errors.Join(errs...)
}

func (c *AgentClient) SendSpaceRestart() error {
	c.serverListMutex.RLock()
	defer c.serverListMutex.RUnlock()

	var errs []error

	for _, server := range c.serverList {
		if server.muxSession != nil && !server.muxSession.IsClosed() {
			conn, err := server.muxSession.Open()
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to open mux session for server %v: %w", server, err))
				continue
			}

			err = msg.SendSpaceRestart(conn)
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to send space restart to server %v: %w", server, err))
			}

			conn.Close()

			// If we've sent to one server then we can stop
			if err == nil {
				break
			}
		}
	}

	return errors.Join(errs...)
}

func (c *AgentClient) AddPortForward(entry model.PortForwardEntry) error {
	c.serverListMutex.RLock()
	defer c.serverListMutex.RUnlock()

	var errs []error

	for _, server := range c.serverList {
		if server.muxSession != nil && !server.muxSession.IsClosed() {
			conn, err := server.muxSession.Open()
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to open mux session for server %v: %w", server, err))
				continue
			}

			err = msg.SendAddPortForward(conn, entry)
			conn.Close()

			if err != nil {
				errs = append(errs, fmt.Errorf("failed to send add port forward to server %v: %w", server, err))
				continue
			}

			// Sent to one server, that's enough
			return nil
		}
	}

	return errors.Join(errs...)
}

func (c *AgentClient) RemovePortForward(localPort uint16) error {
	c.serverListMutex.RLock()
	defer c.serverListMutex.RUnlock()

	var errs []error

	for _, server := range c.serverList {
		if server.muxSession != nil && !server.muxSession.IsClosed() {
			conn, err := server.muxSession.Open()
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to open mux session for server %v: %w", server, err))
				continue
			}

			err = msg.SendRemovePortForward(conn, localPort)
			if err != nil {
				conn.Close()
				errs = append(errs, fmt.Errorf("failed to send remove port forward to server %v: %w", server, err))
				continue
			}

			// Wait for the server to finish processing (stream closes when
			// the handler returns) so the DB removal is committed before we
			// report success to the caller.
			conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			oneBuf := make([]byte, 1)
			conn.Read(oneBuf) // EOF on server close
			conn.Close()
			return nil
		}
	}

	return errors.Join(errs...)
}

// NotifyPortForwardChanged sends a fire-and-forget notification to the server
// via the mux session, so the server can publish an SSE event to connected
// web UIs. Used by agentlink handlers when port forwards change locally.
func (c *AgentClient) NotifyPortForwardChanged() {
	c.serverListMutex.RLock()
	defer c.serverListMutex.RUnlock()

	for _, server := range c.serverList {
		if server.muxSession != nil && !server.muxSession.IsClosed() {
			conn, err := server.muxSession.Open()
			if err != nil {
				continue
			}
			msg.WriteCommand(conn, msg.CmdPortForwardNotify)
			conn.Close()
			return
		}
	}
}
