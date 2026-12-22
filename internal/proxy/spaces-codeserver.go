package proxy

import (
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceconn"
	"github.com/paularlott/knot/internal/util"
	"github.com/paularlott/knot/internal/util/hostlabel"
	"github.com/paularlott/knot/internal/util/validate"
)

// handleCodeServerProxy proxies a request to a space's code-server host,
// "<owner>--<space>--code.<wildcard domain>", which PortRoutes signs in as
// it does web VNC's.
func handleCodeServerProxy(w http.ResponseWriter, r *http.Request, host webHost) {
	user, ok := r.Context().Value("user").(*model.User)
	if !ok || user == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if !user.HasPermission(model.PermissionUseCodeServer) || limitedCredential(r) {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	// Load the space, by its owner's name for it
	db := database.GetInstance()
	owner, err := db.GetUserByUsername(host.User)
	if err != nil || owner == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	space := service.ResolveWebHostName(owner.Id, host.Name)
	if space == nil {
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

	// Get the space session
	agentSession := agent_server.GetSession(space.Id)
	if agentSession == nil || !agentSession.HasCodeServer {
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

	// Write the code-server command
	err = msg.WriteCommand(stream, msg.CmdCodeServer)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	targetURL, err := url.Parse("http://127.0.0.1/")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	// An API token is for knot, not for what runs in the space.
	r.Header.Del("Authorization")

	// code-server takes a websocket only when its Origin is the host it was
	// asked for, which it reads from these before Host.
	r.Header.Del("Forwarded")
	r.Header.Del("X-Forwarded-Host")

	proxy := CreateAgentReverseProxy(targetURL, stream, nil, r.Host)
	proxy.ModifyResponse = func(resp *http.Response) error {
		util.StripKnotSetCookies(resp.Header)
		return nil
	}
	proxy.ServeHTTP(w, r)
}

// limitedCredential reports whether the request is made with a scoped token
// or a space's own credential. ApiAuth limits those by path, but the paths
// here are code-server's own, so they are refused.
func limitedCredential(r *http.Request) bool {
	if token, _ := r.Context().Value("access_token").(*model.Token); token != nil && len(token.Scopes) > 0 {
		return true
	}
	spaceId, _ := r.Context().Value("space_id").(string)
	return spaceId != ""
}

// HandleSpacesCodeServerRedirect sends the address code-server had on knot's
// own host to its own host, with the rest of the path and the query. Nothing
// from the space is served here: it would share knot's origin.
func HandleSpacesCodeServerRedirect(w http.ResponseWriter, r *http.Request) {
	spaceId := r.PathValue("space_id")
	if !validate.UUID(spaceId) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	user := r.Context().Value("user").(*model.User)
	if !user.HasPermission(model.PermissionUseCodeServer) {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	db := database.GetInstance()
	space, err := db.GetSpace(spaceId)
	if err != nil || space == nil || space.IsDeleted || (space.UserId != user.Id && !space.IsSharedWith(user.Id)) {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	cfg := config.GetServerConfig()
	if cfg.WildcardHostDomain() == "" {
		http.Error(w, "Code-server needs a wildcard domain, and this server doesn't have one set.", http.StatusNotFound)
		return
	}
	owner, err := db.GetUser(space.UserId)
	if err != nil || owner == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	host := codeServerHost(cfg, owner.Username, space.Name)
	if !isSignInHost(cfg, host) {
		http.Error(w, "Code-server isn't available for this space: its owner's username can't be used in a web address.", http.StatusNotFound)
		return
	}

	back := util.LocalRedirect(strings.TrimPrefix(r.URL.RequestURI(), "/proxy/spaces/"+spaceId+"/code-server"))
	if !strings.HasPrefix(back, "/") {
		back = "/"
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, serverScheme(cfg)+"://"+host+back, http.StatusSeeOther)
}

// codeServerHost is the host of a space's code-server, with the wildcard
// domain's port or else that of the server's URL.
func codeServerHost(cfg *config.ServerConfig, username, spaceName string) string {
	host := hostlabel.Label(username, spaceName, "code") + "." + cfg.WildcardHostDomain()
	_, port, _ := net.SplitHostPort(cfg.WildcardDomain)
	if u, err := url.Parse(cfg.URL); port == "" && err == nil {
		port = u.Port()
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	}
	return host
}
