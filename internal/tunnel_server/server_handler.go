package tunnel_server

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	agentlogger "github.com/paularlott/knot/internal/agentapi/logger"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/util"
	"github.com/paularlott/knot/internal/util/audit"
	"github.com/paularlott/knot/internal/util/hostlabel"
	"github.com/paularlott/knot/internal/util/validate"
	"github.com/paularlott/knot/internal/wsconn"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
	"github.com/paularlott/knot/internal/log"
)

type tunnelSession struct {
	tunnelType TunnelType
	user       *model.User
	tunnelName string
	muxSession *yamux.Session
	ws         *websocket.Conn
}

var (
	tunnelMutex = sync.RWMutex{}
	tunnels     = make(map[string]*tunnelSession)
)

func HandleTunnel(w http.ResponseWriter, r *http.Request) {
	logger := log.WithGroup("tunnel")
	var err error

	user := r.Context().Value("user").(*model.User)

	// Check the user has permission to create a tunnel
	if !user.HasPermission(model.PermissionUseTunnels) {
		logger.Error("user  does not have permission to create tunnels", "username", user.Username)
		w.WriteHeader(http.StatusForbidden)
		return
	}

	// Calculate the number of tunnels allowed
	db := database.GetInstance()

	// Get the groups and build a map
	groups, err := db.GetGroups()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	groupMap := make(map[string]*model.Group)
	for _, group := range groups {
		groupMap[group.Id] = group
	}

	maxTunnels := user.MaxTunnels
	for _, group := range user.Groups {
		if g, ok := groupMap[group]; ok {
			maxTunnels += g.MaxTunnels
		}
	}

	// It a tunnel limit is set then check user has not exceeded it
	if maxTunnels > 0 && CountUserTunnels(user.Id) >= maxTunnels {
		logger.Error("user  has exceeded the maximum number of tunnels", "username", user.Username)
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}

	tunnelName := r.PathValue("tunnel_name")
	if !validate.Subdomain(tunnelName) {
		logger.Error("invalid tunnel name", "tunnelName", tunnelName)
		http.Error(w, "invalid tunnel name "+tunnelName+": use letters, digits and hyphens", http.StatusBadRequest)
		return
	}
	if err := hostlabel.CheckTunnel(user.Username, tunnelName); err != nil {
		logger.Error("tunnel name too long", "tunnelName", tunnelName)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	tunnelName = strings.ToLower(tunnelName)
	webName := strings.ToLower(fmt.Sprintf("%s--%s", user.Username, tunnelName))

	// Upgrade to a websocket
	ws := util.UpgradeToWS(w, r)
	if ws == nil {
		logger.Error("error while upgrading to websocket")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	// Create a new tunnel session
	session := &tunnelSession{
		tunnelType: WebTunnel,
		user:       user,
		tunnelName: tunnelName,
		ws:         ws,
	}

	localConn := wsconn.New(ws)

	session.muxSession, err = yamux.Server(localConn, &yamux.Config{
		AcceptBacklog:          256,
		EnableKeepAlive:        true,
		KeepAliveInterval:      30 * time.Second,
		ConnectionWriteTimeout: 10 * time.Second,
		MaxStreamWindowSize:    256 * 1024,
		StreamCloseTimeout:     3 * time.Minute,
		StreamOpenTimeout:      3 * time.Second,
		LogOutput:              nil,
		Logger:                 agentlogger.NewMuxLogger(),
	})
	if err != nil {
		logger.WithError(err).Error("creating mux session")
		w.WriteHeader(http.StatusInternalServerError)
		ws.Close()
		return
	}

	// Track the connection closing
	go func() {
		<-session.muxSession.CloseChan()

		logger.Debug("detected connection closing", "webName", webName)

		session.muxSession.Close()
		session.ws.Close()

		// Only clean up if this session still owns the name: a client that
		// reconnected after a restart replaces the map entry, and this stale
		// session's cleanup must not evict (or announce the death of) the
		// live one.
		tunnelMutex.Lock()
		if tunnels[webName] != session {
			tunnelMutex.Unlock()
			return
		}
		delete(tunnels, webName)
		tunnelMutex.Unlock()
		audit.Log(session.user.Username,
			model.AuditActorTypeUser,
			model.AuditEventTunnelDelete,
			fmt.Sprintf("Closed tunnel %s", webName),
			&map[string]interface{}{
				"tunnel":      webName,
				"tunnel_type": "web",
			},
		)
		if TunnelLifecycleLogHook != nil {
			TunnelLifecycleLogHook(session.user.Id, session.user.Username, webName, false)
		}

		// Notify clients the tunnel is gone.
		sse.PublishTunnelsDeleted(webName, session.user.Id)
	}()

	// Add the tunnel to the map so that traffic can route to it
	tunnelMutex.Lock()
	tunnels[webName] = session
	tunnelMutex.Unlock()

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventTunnelCreate,
		fmt.Sprintf("Opened tunnel %s", webName),
		&map[string]interface{}{
			"tunnel":      webName,
			"tunnel_name": tunnelName,
			"tunnel_type": "web",
		},
	)
	if TunnelLifecycleLogHook != nil {
		TunnelLifecycleLogHook(user.Id, user.Username, webName, true)
	}

	// Notify clients (the owning user's browser) that the tunnel list changed.
	sse.PublishTunnelsChanged(user.Id)

	// Disabled or deleted since the request began, but before it was in the map
	if now, err := db.GetUser(user.Id); err == nil && now != nil && (!now.Active || now.IsDeleted) {
		CloseUserTunnels(user.Id)
	}
}

// CloseUserTunnels closes a user's tunnels on this server, as when they are
// disabled. It doesn't wait.
func CloseUserTunnels(userId string) {
	tunnelMutex.RLock()
	defer tunnelMutex.RUnlock()

	for _, t := range tunnels {
		if t.user.Id == userId {
			go func() {
				sendCloseRequest(t.muxSession)
				t.muxSession.Close() // what tracks the closing does the rest
				t.ws.Close()
			}()
		}
	}
}

func CountUserTunnels(userId string) uint32 {
	var count uint32

	tunnelMutex.RLock()
	defer tunnelMutex.RUnlock()

	for _, t := range tunnels {
		if t.user.Id == userId {
			count++
		}
	}

	return count
}

func GetTunnelsForUser(userId string) []string {
	var userTunnels []string

	tunnelMutex.RLock()
	defer tunnelMutex.RUnlock()

	for _, t := range tunnels {
		if t.user.Id == userId {
			userTunnels = append(userTunnels, t.tunnelName)
		}
	}

	return userTunnels
}

func DeleteTunnel(userId, tunnelName string) error {

	// Split on -- and take the last part
	parts := strings.Split(tunnelName, "--")
	if len(parts) != 2 {
		return fmt.Errorf("invalid tunnel name format")
	}
	tunnelName = parts[1]

	tunnelMutex.Lock()
	defer tunnelMutex.Unlock()

	for key, t := range tunnels {
		if t.user.Id == userId && t.tunnelName == tunnelName {
			sendCloseRequest(t.muxSession)
			t.muxSession.Close()
			t.ws.Close()
			delete(tunnels, key)

			// Notify clients the tunnel was removed.
			sse.PublishTunnelsDeleted(key, userId)
			return nil
		}
	}

	return fmt.Errorf("tunnel not found")
}

// closeRequestTimeout bounds how long the server waits for a client to
// acknowledge a close request.
const closeRequestTimeout = 5 * time.Second

// sendCloseRequest tells a tunnel client to stop, by a stream carrying a
// single 0 byte, and waits for the client to close that stream. The client
// stops before closing it, so once it has, closing the session cannot be
// mistaken for a dropped connection, which the client would reconnect after.
func sendCloseRequest(session *yamux.Session) {
	stream, err := session.Open()
	if err != nil {
		return
	}
	defer stream.Close()
	if _, err := stream.Write([]byte{0}); err != nil {
		return
	}
	stream.SetReadDeadline(time.Now().Add(closeRequestTimeout))
	io.Copy(io.Discard, stream)
}
