package agent_server

import (
	"net"
	"reflect"
	"testing"
	"time"
)

var HandleAgentSession = handleAgentSession

// HandleAgentConnection serves an agent's connection, with any parameters
// after it left at zero.
func HandleAgentConnection(conn net.Conn) {
	handle := reflect.ValueOf(handleAgentConnection)
	args := []reflect.Value{reflect.ValueOf(conn)}
	for i := 1; i < handle.Type().NumIn(); i++ {
		args = append(args, reflect.Zero(handle.Type().In(i)))
	}
	handle.Call(args)
}

// AddSession registers a session for the length of a test.
func AddSession(t *testing.T, session *Session) {
	sessionMutex.Lock()
	sessions[session.Id] = session
	sessionMutex.Unlock()
	t.Cleanup(func() {
		sessionMutex.Lock()
		delete(sessions, session.Id)
		sessionMutex.Unlock()
	})
}

var CheckSchedules = checkSchedules

// SetReported has the space's agent report its state.
func SetReported(spaceId string) { GetSession(spaceId).setReported() }

// SetSessionWait changes how long a request waits for an agent, for the length
// of a test.
func SetSessionWait(t *testing.T, d time.Duration) {
	prev := sessionWait
	sessionWait = d
	t.Cleanup(func() { sessionWait = prev })
}

// SetAgentAnswerWait changes how long AgentAnswers waits, for the length of a
// test.
func SetAgentAnswerWait(t *testing.T, d time.Duration) {
	prev := agentAnswerWait
	agentAnswerWait = d
	t.Cleanup(func() { agentAnswerWait = prev })
}
