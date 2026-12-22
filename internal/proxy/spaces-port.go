package proxy

import (
	"encoding/base64"
	"net/http"
	"net/url"
	"strconv"

	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceconn"
	"github.com/paularlott/knot/internal/util/validate"

	"github.com/paularlott/knot/internal/log"
)

func HandleSpacesPortProxy(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)

	// Target reference: a bare space or pool name (requester's own), a
	// qualified user--name, or a space UUID from stored forward entries.
	ref := r.PathValue("space_name")
	if !service.ValidForwardRef(ref) {
		log.Debug("Invalid forward target reference", "ref", ref)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	port := r.PathValue("port")
	portUInt, err := strconv.ParseUint(port, 10, 16)
	if err != nil || !validate.IsNumber(int(portUInt), 0, 65535) {
		log.Debug("Invalid port", "port", port)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// Resolve (own space → own pool, or another user's space/pool gated by
	// the template's public ports) and authorize in one step — per
	// connection, so template edits apply immediately.
	target, ferr := service.ResolveForwardTarget(user, ref, uint16(portUInt))
	if ferr != nil {
		log.Debug("Forward target resolution failed", "ref", ref, "status", ferr.Status, "error", ferr.Message)
		http.Error(w, ferr.Message, ferr.Status)
		return
	}

	r, release, ok := spaceconn.Open(r, user, target.Space, func(user *model.User, space *model.Space) bool {
		return service.MayForwardPort(user, space, uint16(portUInt))
	})
	if !ok {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	defer release()

	agentSession := agent_server.GetSession(target.Space.Id)
	if agentSession == nil {
		log.Debug("Space session not found", "space", target.Ref)
		w.WriteHeader(http.StatusNotFound)
		return
	}

	proxyAgentPort(w, r, agentSession, uint16(portUInt))
}

// Proxy a web port for a space or pool, the transport is http and the agent
// works out the http / https connection.
func HandleSpacesWebPortProxy(w http.ResponseWriter, r *http.Request) {
	var token *string = nil

	cfg := config.GetServerConfig()
	host, ok := parseWebHost(r.Host, cfg.WildcardHostDomain(), cfg.UserSubdomainsEnabled())
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// VNC and code-server subdomains are auth-gated by PortRoutes; VNC's are
	// resolved against the authenticated viewer so that shared spaces work.
	// Web ports stay open.
	switch host.Port {
	case "vnc":
		handleVNCProxy(w, r, host.Name)
		return
	case "code":
		handleCodeServerProxy(w, r, host)
		return
	}

	db := database.GetInstance()

	user, err := db.GetUserByUsername(host.User)
	if err != nil || user == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// A per-user host only serves a user the server gives one, by the
	// setting and group membership as they are now.
	if host.PerUser && !service.UserSubdomainsFor(user) {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// The space, its alt name or the pool to pick a member of, by name or
	// by the shortened name a host too long for DNS gets.
	space := service.ResolveWebHostName(user.Id, host.Name)
	if space == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	agentSession := agent_server.GetSession(space.Id)
	if agentSession == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// A host without a port serves the space's default web port.
	portStr := host.Port
	if portStr == "" {
		var tmpl *model.Template
		if space.TemplateId != "" {
			tmpl, _ = db.GetTemplate(space.TemplateId)
		}
		portStr = service.DefaultWebPort(tmpl, agentSession.DefaultHttpPort, agentSession.HttpPorts)
	}

	if _, ok := agentSession.HttpPorts[portStr]; !ok || portStr == "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	stream, err := agentSession.MuxSession.Open()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	defer stream.Close()

	if err := msg.WriteCommand(stream, msg.CmdProxyHTTP); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if err := msg.WriteMessage(stream, &msg.HttpPort{
		Port:       uint16(port),
		ServerName: r.Host,
	}); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	targetURL, err := url.Parse("http://127.0.0.1/")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	proxy := CreateAgentReverseProxy(targetURL, stream, token, r.Host)
	proxy.ServeHTTP(w, r)
}

// handleVNCProxy authenticates the viewer (PortRoutes gates the VNC subdomain
// behind ApiAuth) and proxies the request to the space's web VNC port. Access
// is granted to the space owner and any user the space is shared with, matching
// the SSH and terminal proxies. The VNC server inside the space authenticates
// against the space owner's service password.
func handleVNCProxy(w http.ResponseWriter, r *http.Request, name string) {
	viewer, ok := r.Context().Value("user").(*model.User)
	if !ok || viewer == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	if !viewer.HasPermission(model.PermissionUseVNC) {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	db := database.GetInstance()

	// Resolve the space by name for the viewer, among spaces they own and
	// spaces shared with them.
	space := service.ResolveWebHostName(viewer.Id, name)
	if space == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// Explicit access check, matching the terminal proxy.
	r, release, ok := spaceconn.Open(r, viewer, space, spaceconn.OwnerOrShared)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	defer release()

	agentSession := agent_server.GetSession(space.Id)
	if agentSession == nil || agentSession.VNCHttpPort == 0 {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	stream, err := agentSession.MuxSession.Open()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	defer stream.Close()

	if err := msg.WriteCommand(stream, msg.CmdProxyVNC); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	// The VNC server authenticates against the space owner's service password,
	// so resolve the owner (not the viewer) for the auth token.
	owner, err := db.GetUser(space.UserId)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	tokenStr := "Basic " + base64.StdEncoding.EncodeToString([]byte("knot:"+owner.ServicePassword))

	targetURL, err := url.Parse("http://127.0.0.1/")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	proxy := CreateAgentReverseProxy(targetURL, stream, &tokenStr, r.Host)
	proxy.ServeHTTP(w, r)
}
