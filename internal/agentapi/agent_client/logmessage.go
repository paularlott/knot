package agent_client

import (
	"strings"
	"time"

	"github.com/paularlott/knot/internal/agentapi/msg"

	"github.com/paularlott/knot/internal/log"
)

func (c *AgentClient) initLogMessages() {
	log.Local().Debug("initializing log message transport")

	for {
		logMsg := <-c.logChannel
		if logMsg == nil {
			continue
		}

		c.serverListMutex.RLock()
		for _, server := range c.serverList {
			select {
			case server.logChannel <- logMsg:
			default:
				// Queue full, drop message
			}
		}
		c.serverListMutex.RUnlock()
	}
}

func (c *AgentClient) SendLogMessage(service string, level msg.LogLevel, message string) error {
	return c.SendStructuredLogMessage(service, level, message, nil)
}

func (c *AgentClient) SendStructuredLogMessage(service string, level msg.LogLevel, message string, fields map[string]string) error {
	// replace all \n without a \r with \r\n
	message = strings.ReplaceAll(message, "\n", "\r\n")

	// Strip any trailing \r\n
	message = strings.TrimRight(message, "\r\n")

	logMsg := &msg.LogMessage{
		Service: service,
		Level:   level,
		Message: message,
		Date:    time.Now(),
		Fields:  fields,
	}
	// Any process in the space can post a log record, of any size; cut it
	// down so the server never refuses it.
	msg.TrimLogMessage(logMsg)

	select {
	case c.logChannel <- logMsg:
	default:
		// Queue full, drop message
	}

	return nil
}
