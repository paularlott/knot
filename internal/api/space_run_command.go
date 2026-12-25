package api

import (
	"fmt"
	"net/http"

	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/spaceconn"
	"github.com/paularlott/knot/internal/util/rest"
	"github.com/paularlott/knot/internal/util/validate"
)

type RunCommandRequest struct {
	Command string   `json:"command" msgpack:"command"`
	Args    []string `json:"args,omitempty" msgpack:"args,omitempty"`
	Timeout int      `json:"timeout" msgpack:"timeout"`
	Workdir string   `json:"workdir,omitempty" msgpack:"workdir,omitempty"`
}

type RunCommandResponse struct {
	Success  bool   `json:"success" msgpack:"success"`
	Output   string `json:"output,omitempty" msgpack:"output,omitempty"`
	Error    string `json:"error,omitempty" msgpack:"error,omitempty"`
	ExitCode int    `json:"exit_code" msgpack:"exit_code"`
}

func HandleRunCommand(w http.ResponseWriter, r *http.Request) {
	// The command may run as long as its timeout, past the server's usual
	// write deadline.
	rest.NoDeadlines(w)
	spaceId := r.PathValue("space_id")

	var req RunCommandRequest
	if err := rest.DecodeRequestBody(w, r, &req); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid request body"})
		return
	}

	// Validate command
	if req.Command == "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "command is required"})
		return
	}

	user := r.Context().Value("user").(*model.User)
	db := database.GetInstance()

	// Support lookup by both ID and name
	var space *model.Space
	var err error
	if validate.UUID(spaceId) {
		space, err = db.GetSpace(spaceId)
	} else {
		space, err = db.GetSpaceByName(user.Id, spaceId)
	}
	if err != nil || space.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Space not found"})
		return
	}

	// Check permissions
	r, release, ok := spaceconn.Open(r, user, space, func(user *model.User, space *model.Space) bool {
		return spaceconn.OwnerOrShared(user, space) || user.HasPermission(model.PermissionManageSpaces)
	})
	if !ok {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to run commands in this space"})
		return
	}
	defer release()

	// Check if space is running
	if !space.IsDeployed {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Space is not running"})
		return
	}

	// Get agent session
	session, _ := agent_server.WaitForSession(r.Context(), space)
	if session == nil {
		rest.WriteResponse(http.StatusServiceUnavailable, w, r, ErrorResponse{Error: "Agent session not found for space"})
		return
	}

	// Send run command message
	runCmd := &msg.RunCommandMessage{
		Command: req.Command,
		Args:    req.Args,
		Timeout: req.Timeout,
		Workdir: req.Workdir,
	}

	responseChannel, err := session.SendRunCommand(runCmd)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: fmt.Sprintf("Failed to send run command to agent: %v", err)})
		return
	}

	// Wait for the agent, but no longer than the request: an in-process
	// caller (an AI-written script) cancels it at its time limit, and an
	// HTTP client that has gone away has no one to answer.
	response, err := awaitAgent(r.Context(), responseChannel)
	if err != nil {
		rest.WriteResponse(http.StatusGatewayTimeout, w, r, ErrorResponse{Error: "the request ended before the command finished; it may still be running in the space"})
		return
	}
	if response == nil {
		rest.WriteResponse(http.StatusServiceUnavailable, w, r, ErrorResponse{Error: "No response from agent"})
		return
	}

	// A failed command's output is returned too: it usually says why
	result := RunCommandResponse{
		Success:  response.Success,
		Output:   string(response.Output),
		ExitCode: response.ExitCode,
	}
	if !response.Success {
		result.Error = response.Error
	}

	rest.WriteResponse(http.StatusOK, w, r, result)
}
