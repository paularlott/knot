package agent_client

import (
	"errors"
	"fmt"
	"net"

	"github.com/hashicorp/yamux"
)

// connectedServer is a server the agent has a live session with.
type connectedServer struct {
	address string
	session *yamux.Session
}

// connectedServers lists the servers the agent has a live session with, for
// use without serverListMutex: waiting on a server with that held would have
// a writer wait too, and that blocks every reader.
func (c *AgentClient) connectedServers() []connectedServer {
	c.serverListMutex.RLock()
	defer c.serverListMutex.RUnlock()

	var servers []connectedServer
	for _, server := range c.serverList {
		if server.muxSession == nil || server.muxSession.IsClosed() {
			continue
		}
		servers = append(servers, connectedServer{server.address, server.muxSession})
	}
	return servers
}

// AskServers opens a stream to each connected server in turn and passes it
// to ask, until ask has an answer: done, with the answer's error if it's a
// refusal, which is final rather than retried on another server. A server
// ask couldn't get an answer from is skipped, and if none answers, the
// errors are returned together.
func (c *AgentClient) AskServers(ask func(stream net.Conn) (done bool, err error)) error {
	var errs []error
	for _, server := range c.connectedServers() {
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
