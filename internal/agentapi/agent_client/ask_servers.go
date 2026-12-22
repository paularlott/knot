package agent_client

import (
	"errors"
	"fmt"
	"net"

	"github.com/hashicorp/yamux"
)

// AskServers opens a stream to each connected server in turn and passes it
// to ask, until ask has an answer: done, with the answer's error if it's a
// refusal, which is final rather than retried on another server. A server
// ask couldn't get an answer from is skipped, and if none answers, the
// errors are returned together.
func (c *AgentClient) AskServers(ask func(stream net.Conn) (done bool, err error)) error {
	type target struct {
		address string
		session *yamux.Session
	}

	// ask may wait over a minute for its reply, so the lock is only held to
	// list the servers: a writer waiting for it would block every reader.
	var targets []target
	c.serverListMutex.RLock()
	for _, server := range c.serverList {
		if server.muxSession == nil || server.muxSession.IsClosed() {
			continue
		}
		targets = append(targets, target{server.address, server.muxSession})
	}
	c.serverListMutex.RUnlock()

	var errs []error
	for _, server := range targets {
		stream, err := server.session.Open()
		if err != nil {
			errs = append(errs, fmt.Errorf("open stream to %s: %w", server.address, err))
			continue
		}
		done, err := ask(stream)
		stream.Close()
		if done {
			return err
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("request to %s: %w", server.address, err))
		}
	}

	if len(errs) == 0 {
		return errors.New("not connected to a knot server")
	}
	return errors.Join(errs...)
}
