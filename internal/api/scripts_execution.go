package api

import (
	"context"
	"fmt"
	"net/http"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceconn"
	"github.com/paularlott/knot/internal/util/audit"
	"github.com/paularlott/knot/internal/util/rest"
	"github.com/paularlott/knot/internal/util/validate"
)

type UnifiedScriptExecuteRequest struct {
	ScriptId   string   `json:"script_id,omitempty" msgpack:"script_id,omitempty"`
	ScriptName string   `json:"script_name,omitempty" msgpack:"script_name,omitempty"`
	Content    string   `json:"content,omitempty" msgpack:"content,omitempty"`
	Arguments  []string `json:"arguments" msgpack:"arguments"`
}

func HandleExecuteScript(w http.ResponseWriter, r *http.Request) {
	// The script may run for minutes, past the server's usual write deadline.
	rest.NoDeadlines(w)
	spaceId := r.PathValue("space_id")

	request := UnifiedScriptExecuteRequest{}
	err := rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	user := r.Context().Value("user").(*model.User)
	db := database.GetInstance()

	// Support lookup by both ID and name
	var space *model.Space
	if validate.UUID(spaceId) {
		space, err = db.GetSpace(spaceId)
	} else {
		space, err = db.GetSpaceByName(user.Id, spaceId)
	}
	if err != nil || space.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Space not found"})
		return
	}
	spaceId = space.Id // Use the resolved ID for subsequent operations

	r, release, ok := spaceconn.Open(r, user, space, func(user *model.User, space *model.Space) bool {
		return user.HasPermission(model.PermissionManageSpaces) || space.UserId == user.Id
	})
	if !ok {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to access this space"})
		return
	}
	defer release()

	var scriptContent string
	var scriptId string
	var scriptName string

	// Determine script source: ID, name, or content
	if request.ScriptId != "" {
		script, err := db.GetScript(request.ScriptId)
		if err != nil || script.IsDeleted || !script.Active {
			rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Script not found"})
			return
		}
		if !service.CanUserExecuteScript(user, script) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to execute this script"})
			return
		}
		scriptContent = script.Content
		scriptId = script.Id
		scriptName = script.Name
	} else if request.ScriptName != "" {
		script, err := service.ResolveScriptByName(request.ScriptName, user.Id)
		if err != nil {
			rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Script not found"})
			return
		}
		if !service.CanUserExecuteScript(user, script) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to execute this script"})
			return
		}
		scriptContent = script.Content
		scriptId = script.Id
		scriptName = script.Name
	} else if request.Content != "" {
		if len(request.Content) > 4*1024*1024 {
			rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Script content exceeds 4MB limit"})
			return
		}
		if !user.HasPermission(model.PermissionExecuteScripts) && !user.HasPermission(model.PermissionExecuteOwnScripts) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to execute scripts"})
			return
		}
		scriptContent = request.Content
		scriptName = "inline"
	} else {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Must provide script_id, script_name, or content"})
		return
	}

	session, _ := agent_server.WaitForSession(r.Context(), space)
	if session == nil {
		rest.WriteResponse(http.StatusServiceUnavailable, w, r, ErrorResponse{Error: "Space agent is not connected"})
		return
	}

	// Unified script execution runs without timeout
	// Prepend script name to arguments (argv[0] convention)
	argv := append([]string{scriptName}, request.Arguments...)
	execMsg := &msg.ExecuteScriptMessage{
		Content:      scriptContent,
		Arguments:    argv,
		IsSystemCall: false,
	}

	respChan, err := session.SendExecuteScript(execMsg)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: fmt.Sprintf("failed to send script to agent: %v", err)})
		return
	}

	// Audited once the script has been handed to the agent, so a run whose
	// request ends early is recorded too.
	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventScriptExecute,
		fmt.Sprintf("Executed script %s in space %s", scriptName, space.Name),
		&map[string]interface{}{
			"script_id":   scriptId,
			"script_name": scriptName,
			"space_id":    space.Id,
			"space_name":  space.Name,
		},
	)

	// Wait for the agent, but no longer than the request: an in-process
	// caller (an AI-written script) cancels it at its time limit, and an
	// HTTP client that has gone away has no one to answer.
	resp, err := awaitAgent(r.Context(), respChan)
	if err != nil {
		rest.WriteResponse(http.StatusGatewayTimeout, w, r, ErrorResponse{Error: "the request ended before the script finished; it may still be running in the space"})
		return
	}
	if resp == nil {
		rest.WriteResponse(http.StatusServiceUnavailable, w, r, ErrorResponse{Error: "No response from the space agent"})
		return
	}

	response := apiclient.ScriptExecuteResponse{
		Output:   resp.Output,
		ExitCode: resp.ExitCode,
	}
	if !resp.Success {
		response.Error = resp.Error
	}

	rest.WriteResponse(http.StatusOK, w, r, response)
}

// awaitAgent waits for a space agent's reply on ch, or for ctx to end:
// handlers that wait on an agent return when their request does, so an
// in-process caller's deadline (an AI-written script's time limit) holds
// and a client that has gone away does not hold a goroutine. The agent
// session's channels are buffered, so an abandoned reply never blocks its
// sender. A closed channel gives nil.
func awaitAgent[T any](ctx context.Context, ch <-chan *T) (*T, error) {
	select {
	case reply := <-ch:
		return reply, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
