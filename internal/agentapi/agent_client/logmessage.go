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

		// Under one lock, so that a server being added gets the line either
		// with the history or in its queue.
		c.serverListMutex.RLock()
		c.keepLogMessage(logMsg)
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

// The history is what the server keeps for a space's log, its
// AGENT_SESSION_LOG_HISTORY, but bounded in size too, as a line can take 2 MiB
// and a space can be small. The newest line is kept whatever its size.
const (
	logHistoryLimit    = 1000
	logHistoryMaxBytes = 1 << 20
)

// keepLogMessage adds a line to the history that NewAgentServer gives to a
// server the agent finds later. Only initLogMessages calls it, holding
// serverListMutex for reading: the history is read with it held for writing.
func (c *AgentClient) keepLogMessage(logMsg *msg.LogMessage) {
	c.logHistory = append(c.logHistory, logMsg)
	c.logHistoryBytes += logMessageBytes(logMsg)
	for len(c.logHistory) > logHistoryLimit || (c.logHistoryBytes > logHistoryMaxBytes && len(c.logHistory) > 1) {
		c.logHistoryBytes -= logMessageBytes(c.logHistory[0])
		c.logHistory[0] = nil
		c.logHistory = c.logHistory[1:]
	}
}

// logMessageBytes is about how much memory a line takes.
func logMessageBytes(logMsg *msg.LogMessage) int {
	size := 128 + len(logMsg.Service) + len(logMsg.Message)
	for k, v := range logMsg.Fields {
		size += 64 + len(k) + len(v)
	}
	return size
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
