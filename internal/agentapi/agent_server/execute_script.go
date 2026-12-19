package agent_server

import (
	"time"

	"github.com/paularlott/knot/internal/agentapi/msg"
)

func (s *Session) SendExecuteScript(execMsg *msg.ExecuteScriptMessage) (chan *msg.ExecuteScriptResponse, error) {
	conn, err := s.MuxSession.Open()
	if err != nil {
		return nil, err
	}

	responseChannel := make(chan *msg.ExecuteScriptResponse, 1)

	go func() {
		defer conn.Close()
		defer close(responseChannel)

		err = msg.WriteCommand(conn, msg.CmdExecuteScript)
		if err != nil {
			s.logger.WithError(err).Error("writing execute script command:")
			responseChannel <- &msg.ExecuteScriptResponse{
				Success: false,
				Error:   "Failed to send command to agent",
			}
			return
		}

		err = msg.WriteMessage(conn, execMsg)
		if err != nil {
			s.logger.WithError(err).Error("writing execute script message:")
			responseChannel <- &msg.ExecuteScriptResponse{
				Success: false,
				Error:   "Failed to send script to agent",
			}
			return
		}

		var response msg.ExecuteScriptResponse
		limit := s.replyLimit()
		err = msg.ReadMessageLimit(conn, &response, 6*time.Minute, limit)
		if err != nil {
			s.logger.WithError(err).Error("reading execute script response:")
			responseChannel <- &msg.ExecuteScriptResponse{
				Success: false,
				Error:   replyReadError(err, limit),
			}
			return
		}

		responseChannel <- &response
	}()

	return responseChannel, nil
}
