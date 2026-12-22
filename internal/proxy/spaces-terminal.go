package proxy

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/spaceconn"
	"github.com/paularlott/knot/internal/util"
	"github.com/paularlott/knot/internal/util/validate"

	"github.com/gorilla/websocket"
	"github.com/paularlott/knot/internal/log"
)

func HandleSpacesTerminalProxy(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)

	spaceId := r.PathValue("space_id")
	if !validate.UUID(spaceId) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	shell := r.PathValue("shell")
	if !validate.Subdomain(shell) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// Load the space
	db := database.GetInstance()
	space, err := db.GetSpace(spaceId)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// Check user access to the space
	r, release, ok := spaceconn.Open(r, user, space, spaceconn.OwnerOrShared)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	defer release()

	// Get the agent session, fail if no session or terminal is not enabled
	agentSession := agent_server.GetSession(space.Id)
	if agentSession == nil || (shell == "vscode-terminal" && !agentSession.HasCodeServer) || (shell != "vscode-terminal" && !agentSession.HasTerminal) {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// Open a new stream to the agent
	stream, err := agentSession.MuxSession.Open()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	defer stream.Close()

	if shell == "vscode-tunnel" {
		if !user.HasPermission(model.PermissionUseVSCodeTunnel) {
			w.WriteHeader(http.StatusForbidden)
			return
		}

		// Write the terminal command
		err = msg.WriteCommand(stream, msg.CmdVSCodeTunnelTerminal)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	} else {
		if !user.HasPermission(model.PermissionUseWebTerminal) {
			w.WriteHeader(http.StatusForbidden)
			return
		}

		// Write the terminal command
		err = msg.WriteCommand(stream, msg.CmdTerminal)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		// Write the terminal request
		err = msg.WriteMessage(stream, &msg.Terminal{
			Shell: shell,
		})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}

	// Upgrade the connection to a websocket
	conn := util.UpgradeToWS(w, r)
	if conn == nil {
		log.Error("error while upgrading to websocket")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	defer context.AfterFunc(r.Context(), func() { conn.Close() })()

	// stream to websocket
	go func() {
		for {
			buffer := make([]byte, 2048)
			readLength, err := stream.Read(buffer)
			if err != nil {
				// Stream (shell) has ended: close the websocket so the client is
				// notified and its terminal can close, then let the handler exit.
				conn.Close()
				return
			}
			if err := conn.WriteMessage(websocket.BinaryMessage, buffer[:readLength]); err != nil {
				log.Error("failed to send bytes to terminal", "readLength", readLength)
				continue
			}
		}
	}()

	// websocket to stream
	for {
		mt, r, err := conn.NextReader()
		if err != nil {
			unwrappedErr := errors.Unwrap(err)
			if unwrappedErr != nil && unwrappedErr.Error() != "use of closed network connection" {
				log.WithError(err).Error("error reading from websocket:")
			}
			return
		}

		// handle resizing
		if mt == websocket.BinaryMessage {
			// Read the whole frame: a single Read can return a partial frame
			// when it straddles a TCP segment boundary, which would drop part
			// of a resize or keystroke payload and leave the terminal and the
			// pty with different sizes.
			data, err := io.ReadAll(r)
			if err != nil {
				log.WithError(err).Error("failed to read binary message from websocket:")
				return
			}

			if len(data) > 0 {
				if data[0] == 1 {
					ttySize := &msg.TerminalWindowSize{}
					if err := json.Unmarshal(data[1:], ttySize); err != nil {
						log.Error("failed to unmarshal resize message", "failed", string(data[1:]), "error", err)
						continue
					}
					log.Trace("resizing tty", "rows", ttySize.Rows, "cols", ttySize.Cols)

					if err := msg.WriteCommand(stream, msg.MSG_TERMINAL_RESIZE); err != nil {
						log.WithError(err).Error("error writing command to stream:")
						return
					}

					if err := msg.WriteMessage(stream, ttySize); err != nil {
						log.WithError(err).Error("error writing message to stream:")
						return
					}
				} else {
					// Forward as terminal data
					if err := msg.WriteCommand(stream, msg.MSG_TERMINAL_DATA); err != nil {
						log.WithError(err).Error("error writing command to stream:")
						return
					}
					payloadSize := uint32(len(data))
					sizeBytes := make([]byte, 4)
					binary.BigEndian.PutUint32(sizeBytes, payloadSize)
					if _, err := stream.Write(sizeBytes); err != nil {
						log.WithError(err).Error("error writing size to stream:")
						return
					}
					if _, err := stream.Write(data); err != nil {
						log.WithError(err).Error("error writing buffer to stream:")
						return
					}
				}
			}
		} else if mt == websocket.TextMessage {
			buffer := make([]byte, 2048)
			for {
				n, err := r.Read(buffer)
				if err != nil && err != io.EOF {
					log.WithError(err).Error("error reading from websocket:")
					return
				}

				if n > 0 {
					if err := msg.WriteCommand(stream, msg.MSG_TERMINAL_DATA); err != nil {
						log.WithError(err).Error("error writing command to stream:")
						return
					}

					// Write the size of the payload using binary.BigEndian
					payloadSize := uint32(n)
					sizeBytes := make([]byte, 4)
					binary.BigEndian.PutUint32(sizeBytes, payloadSize)
					if _, err := stream.Write(sizeBytes); err != nil {
						log.WithError(err).Error("error writing size to stream:")
						return
					}

					// Write the buffer to the stream
					if _, err := stream.Write(buffer[:n]); err != nil {
						log.WithError(err).Error("error writing buffer to stream:")
						return
					}
				}

				if err == io.EOF {
					break
				}
			}
		}
	}
}
