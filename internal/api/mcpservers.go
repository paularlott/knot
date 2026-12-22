package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	internalmcp "github.com/paularlott/knot/internal/mcp"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/util/audit"
	"github.com/paularlott/knot/internal/util/rest"
	"github.com/paularlott/knot/internal/util/validate"
	"github.com/paularlott/mcp"
)

func HandleGetMCPServers(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	filterUserId := user.Id

	// Those who manage them can list other users' servers, without secrets
	if user.HasPermission(model.PermissionManageMCPServers) {
		if q := r.URL.Query().Get("user_id"); q != "" {
			filterUserId = q
		}
	}

	db := database.GetInstance()
	servers, err := db.GetMCPServers()
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	var result []apiclient.MCPServerInfo
	for _, s := range servers {
		if s.IsDeleted {
			continue
		}
		if filterUserId != "" && s.UserId != filterUserId {
			continue
		}
		if s.UserId != user.Id {
			s = withoutMCPServerSecrets(s)
		}
		result = append(result, toMCPServerInfo(s))
	}

	if result == nil {
		result = []apiclient.MCPServerInfo{}
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].Namespace < result[j].Namespace
	})

	rest.WriteResponse(http.StatusOK, w, r, &apiclient.MCPServerList{Count: len(result), Servers: result})
}

func HandleGetMCPServer(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	serverId := r.PathValue("mcp_server_id")

	if !validate.UUID(serverId) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid MCP server ID"})
		return
	}

	db := database.GetInstance()
	server, err := db.GetMCPServer(serverId)
	if err != nil || server.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "MCP server not found"})
		return
	}

	if server.UserId != user.Id {
		if !user.HasPermission(model.PermissionManageMCPServers) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to view this MCP server"})
			return
		}
		server = withoutMCPServerSecrets(server)
	}

	rest.WriteResponse(http.StatusOK, w, r, toMCPServerDetails(server))
}

// withoutMCPServerSecrets returns a copy of another user's MCP server with
// everything that may hold a credential removed, for someone who manages them to look at.
func withoutMCPServerSecrets(s *model.MCPServer) *model.MCPServer {
	c := *s
	c.Args = nil
	c.Env = nil
	c.Token = ""
	c.OAuthClientID = ""
	c.OAuthTokenURL = ""
	c.OAuthAccessToken = ""
	c.OAuthRefreshToken = ""
	c.URL = urlOrigin(s.URL)
	return &c
}

// urlOrigin returns a URL's scheme and host: the rest can carry a key.
func urlOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// validateMCPServerNamespace checks a user MCP server's namespace: required,
// and valid. Every remote tool name carries it, which keeps remote tools
// apart from knot's own.
func validateMCPServerNamespace(namespace string) error {
	if strings.TrimSpace(namespace) == "" {
		return errors.New("Namespace is required")
	}
	// The MCP client trims a namespace, so one with spaces around it would
	// not be the namespace its tools carry.
	if strings.TrimSpace(namespace) != namespace {
		return errors.New("Namespace must not start or end with spaces")
	}
	return mcp.ValidateNamespace(namespace)
}

const commandNeedsAdmin = "Only an admin can set the command of an MCP server, as it runs on the knot server"

// mayUseCommands reports whether a user may have MCP servers that run a
// command: an admin, or anyone on a leaf node, their own machine. The same
// is checked of the server's owner whenever it runs.
func mayUseCommands(user *model.User) bool {
	return config.GetServerConfig().LeafNode || user.IsAdmin()
}

func HandleCreateMCPServer(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)

	request := apiclient.MCPServerCreateRequest{}
	err := rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	if err := validateMCPServerNamespace(request.Namespace); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	if request.Command == "" && request.URL == "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Either URL or Command must be set"})
		return
	}

	// MCP servers are always per-user — assign to the current user.
	ownerUserId := user.Id

	if request.Command != "" && !mayUseCommands(user) {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: commandNeedsAdmin})
		return
	}

	// Check namespace uniqueness per user
	db := database.GetInstance()
	existing, _ := db.GetMCPServers()
	for _, s := range existing {
		if !s.IsDeleted && s.UserId == ownerUserId && s.Namespace == request.Namespace {
			rest.WriteResponse(http.StatusConflict, w, r, ErrorResponse{Error: fmt.Sprintf("MCP server with namespace %q already exists", request.Namespace)})
			return
		}
	}

	server := model.NewMCPServer(request.Namespace, ownerUserId, user.Id)
	server.URL = strings.TrimSuffix(request.URL, "/")
	server.Command = request.Command
	server.Args = request.Args
	server.Env = request.Env
	server.AuthType = request.AuthType
	server.Token = request.Token
	server.OAuthClientID = request.OAuthClientID
	server.OAuthTokenURL = request.OAuthTokenURL
	server.OAuthAccessToken = request.OAuthAccessToken
	server.OAuthRefreshToken = request.OAuthRefreshToken
	server.Enabled = request.Enabled
	server.RemoteSearch = request.RemoteSearch
	if request.ToolVisibility != "" {
		server.ToolVisibility = request.ToolVisibility
	}

	err = db.SaveMCPServer(server, nil)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	service.GetTransport().GossipMCPServer(server)
	sse.PublishMCPServersChanged(server.Id)

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventMCPServerCreate,
		fmt.Sprintf("Created MCP server %s", server.Namespace),
		&map[string]interface{}{
			"mcp_server_id": server.Id,
			"namespace":     server.Namespace,
			"user_id":       server.UserId,
		},
	)

	rest.WriteResponse(http.StatusCreated, w, r, &apiclient.MCPServerCreateResponse{
		Status: true,
		Id:     server.Id,
	})
}

func HandleUpdateMCPServer(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	serverId := r.PathValue("mcp_server_id")

	if !validate.UUID(serverId) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid MCP server ID"})
		return
	}

	db := database.GetInstance()
	server, err := db.GetMCPServer(serverId)
	if err != nil || server.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "MCP server not found"})
		return
	}

	if server.UserId != user.Id && !user.HasPermission(model.PermissionManageMCPServers) {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to edit this MCP server"})
		return
	}

	request := apiclient.MCPServerUpdateRequest{}
	err = rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Another user's server can be switched off, and nothing else changed.
	if server.UserId != user.Id {
		if request.Enabled {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "Only its owner can change this MCP server: you can disable or delete it"})
			return
		}
		server.Enabled = false
		saveMCPServerUpdate(w, r, user, server)
		return
	}

	// The namespace is required on update as on create: a server without
	// one would answer knot's own tool names.
	if err := validateMCPServerNamespace(request.Namespace); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Check namespace uniqueness if changing
	if request.Namespace != server.Namespace {
		all, _ := db.GetMCPServers()
		for _, s := range all {
			if !s.IsDeleted && s.Id != server.Id && s.UserId == server.UserId && s.Namespace == request.Namespace {
				rest.WriteResponse(http.StatusConflict, w, r, ErrorResponse{Error: fmt.Sprintf("MCP server with namespace %q already exists", request.Namespace)})
				return
			}
		}
	}

	// Someone who may not use commands can still edit the rest of a server
	// that has one.
	if request.Command != "" && !mayUseCommands(user) &&
		(request.Command != server.Command || !slices.Equal(request.Args, server.Args) || !slices.Equal(request.Env, server.Env)) {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: commandNeedsAdmin})
		return
	}

	server.Namespace = request.Namespace
	server.URL = strings.TrimSuffix(request.URL, "/")
	server.Command = request.Command
	server.Args = request.Args
	server.Env = request.Env
	server.AuthType = request.AuthType
	server.Token = request.Token
	server.OAuthClientID = request.OAuthClientID
	server.OAuthTokenURL = request.OAuthTokenURL
	server.OAuthAccessToken = request.OAuthAccessToken
	server.OAuthRefreshToken = request.OAuthRefreshToken
	server.Enabled = request.Enabled
	server.ToolVisibility = request.ToolVisibility
	if server.ToolVisibility == "" {
		server.ToolVisibility = "native"
	}
	server.RemoteSearch = request.RemoteSearch
	saveMCPServerUpdate(w, r, user, server)
}

// saveMCPServerUpdate saves a changed MCP server, tells the cluster and the
// clients, audits it and answers the request.
func saveMCPServerUpdate(w http.ResponseWriter, r *http.Request, user *model.User, server *model.MCPServer) {
	server.UpdatedUserId = user.Id
	server.UpdatedAt = hlc.Now()

	if err := database.GetInstance().SaveMCPServer(server, nil); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	service.GetTransport().GossipMCPServer(server)
	sse.PublishMCPServersChanged(server.Id)

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventMCPServerUpdate,
		fmt.Sprintf("Updated MCP server %s", server.Namespace),
		&map[string]interface{}{
			"mcp_server_id": server.Id,
			"namespace":     server.Namespace,
		},
	)

	w.WriteHeader(http.StatusOK)
}

func HandleDeleteMCPServer(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	serverId := r.PathValue("mcp_server_id")

	if !validate.UUID(serverId) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid MCP server ID"})
		return
	}

	db := database.GetInstance()
	server, err := db.GetMCPServer(serverId)
	if err != nil || server.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "MCP server not found"})
		return
	}

	if server.UserId != user.Id && !user.HasPermission(model.PermissionManageMCPServers) {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to delete this MCP server"})
		return
	}

	namespace := server.Namespace
	server.Namespace = server.Id
	server.IsDeleted = true
	server.UpdatedUserId = user.Id
	server.UpdatedAt = hlc.Now()

	err = db.SaveMCPServer(server, nil)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	service.GetTransport().GossipMCPServer(server)
	sse.PublishMCPServersDeleted(server.Id)

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventMCPServerDelete,
		fmt.Sprintf("Deleted MCP server %s", namespace),
		&map[string]interface{}{
			"mcp_server_id": server.Id,
			"namespace":     namespace,
		},
	)

	w.WriteHeader(http.StatusOK)
}

func HandleToggleMCPServerTool(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	serverId := r.PathValue("mcp_server_id")

	if !validate.UUID(serverId) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid MCP server ID"})
		return
	}

	db := database.GetInstance()
	server, err := db.GetMCPServer(serverId)
	if err != nil || server.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "MCP server not found"})
		return
	}

	if server.UserId != user.Id {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to modify this MCP server"})
		return
	}

	request := apiclient.MCPServerToggleToolRequest{}
	if err := rest.DecodeRequestBody(w, r, &request); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "invalid request body"})
		return
	}

	if request.ToolName == "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "tool_name is required"})
		return
	}

	// Update disabled tools list
	disabledSet := make(map[string]bool)
	for _, t := range server.DisabledTools {
		disabledSet[t] = true
	}

	if request.Enabled {
		delete(disabledSet, request.ToolName)
		delete(disabledSet, server.Namespace+mcp.DefaultNamespaceSeparator+request.ToolName)
	} else {
		disabledSet[request.ToolName] = true
	}

	server.DisabledTools = make([]string, 0, len(disabledSet))
	for t := range disabledSet {
		server.DisabledTools = append(server.DisabledTools, t)
	}
	server.UpdatedUserId = user.Id
	server.UpdatedAt = hlc.Now()

	err = db.SaveMCPServer(server, nil)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	service.GetTransport().GossipMCPServer(server)
	sse.PublishMCPServersChanged(server.Id)

	w.WriteHeader(http.StatusOK)
}

func HandleListMCPServerTools(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	serverId := r.PathValue("mcp_server_id")

	if !validate.UUID(serverId) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid MCP server ID"})
		return
	}

	db := database.GetInstance()
	server, err := db.GetMCPServer(serverId)
	if err != nil || server.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "MCP server not found"})
		return
	}

	// Asking the server connects to it with its owner's credentials.
	if server.UserId != user.Id {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to view this MCP server"})
		return
	}

	tools, err := internalmcp.ListRemoteServerTools(server)
	if err != nil {
		rest.WriteResponse(http.StatusOK, w, r, map[string]interface{}{"tools": []interface{}{}, "error": err.Error()})
		return
	}

	result := make([]map[string]interface{}, 0, len(tools))
	for _, tool := range tools {
		toolName := tool.Name
		if server.Namespace != "" {
			toolName = strings.TrimPrefix(tool.Name, server.Namespace+mcp.DefaultNamespaceSeparator)
		}
		entry := map[string]interface{}{
			"name":        toolName,
			"description": tool.Description,
			"enabled":     server.IsToolEnabled(toolName),
		}
		if len(tool.Icons) > 0 {
			entry["icons"] = tool.Icons
		}
		if isMCPAppTool(tool) {
			entry["is_app"] = true
		}
		result = append(result, entry)
	}

	rest.WriteResponse(http.StatusOK, w, r, map[string]interface{}{"tools": result})
}

// isMCPAppTool reports whether a tool declares a linked ui:// resource (MCP
// Apps extension, SEP-1865, _meta.ui.resourceUri) — used to badge it as an
// "app" rather than a plain tool in the server management UI.
func isMCPAppTool(tool mcp.MCPTool) bool {
	return mcp.ToolIsApp(tool)
}

// HandleGetMCPServerProtocol returns the MCP protocol version actually
// negotiated with a remote server (e.g. "2025-06-18" for a Legacy server, or
// the Modern era's fixed revision). This isn't known until a client
// connects, so it's fetched on demand rather than eagerly for every server
// in the list — a connection failure here returns an empty version, not an
// error, so the UI can treat it as "unavailable" instead of a hard failure.
func HandleGetMCPServerProtocol(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	serverId := r.PathValue("mcp_server_id")

	if !validate.UUID(serverId) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid MCP server ID"})
		return
	}

	db := database.GetInstance()
	server, err := db.GetMCPServer(serverId)
	if err != nil || server.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "MCP server not found"})
		return
	}

	// Asking the server connects to it with its owner's credentials.
	if server.UserId != user.Id {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to view this MCP server"})
		return
	}

	version, err := internalmcp.GetRemoteServerProtocolVersion(server)
	if err != nil {
		rest.WriteResponse(http.StatusOK, w, r, map[string]interface{}{"protocol_version": ""})
		return
	}

	rest.WriteResponse(http.StatusOK, w, r, map[string]interface{}{"protocol_version": version})
}

func toMCPServerInfo(s *model.MCPServer) apiclient.MCPServerInfo {
	return apiclient.MCPServerInfo{
		Id:             s.Id,
		UserId:         s.UserId,
		Namespace:      s.Namespace,
		URL:            s.URL,
		Command:        s.Command,
		Args:           s.Args,
		Env:            s.Env,
		Enabled:        s.Enabled,
		ToolVisibility: s.ToolVisibility,
		DisabledTools:  s.DisabledTools,
		RemoteSearch:   s.RemoteSearch,
	}
}

func toMCPServerDetails(s *model.MCPServer) apiclient.MCPServerDetails {
	return apiclient.MCPServerDetails{
		Id:                s.Id,
		UserId:            s.UserId,
		Namespace:         s.Namespace,
		URL:               s.URL,
		Command:           s.Command,
		Args:              s.Args,
		Env:               s.Env,
		AuthType:          s.AuthType,
		Token:             s.Token,
		OAuthClientID:     s.OAuthClientID,
		OAuthTokenURL:     s.OAuthTokenURL,
		OAuthAccessToken:  s.OAuthAccessToken,
		OAuthRefreshToken: s.OAuthRefreshToken,
		Enabled:           s.Enabled,
		ToolVisibility:    s.ToolVisibility,
		DisabledTools:     s.DisabledTools,
		RemoteSearch:      s.RemoteSearch,
	}
}
