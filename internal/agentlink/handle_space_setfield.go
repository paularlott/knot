package agentlink

import (
	"net"

	"github.com/paularlott/knot/internal/log"
)

// handleSpaceSetField passes a custom field update to the server and tells
// the CLI the outcome, the server's refusal included.
func handleSpaceSetField(conn net.Conn, msg *CommandMsg) error {
	var varReq SpaceFieldRequest
	err := msg.Unmarshal(&varReq)
	if err != nil {
		log.WithError(err).Error("Failed to unmarshal space field")
		sendMsg(conn, CommandNil, RunCommandResponse{Success: false, Error: err.Error()})
		return err
	}

	err = agentClient.SendSpaceVar(varReq.Name, varReq.Value)
	if err != nil {
		log.WithError(err).Error("Failed to send space field")
		sendMsg(conn, CommandNil, RunCommandResponse{Success: false, Error: err.Error()})
		return err
	}

	sendMsg(conn, CommandNil, RunCommandResponse{Success: true})
	return nil
}
