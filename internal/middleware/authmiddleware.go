package middleware

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
	"github.com/paularlott/knot/internal/oauth2"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util"
	"github.com/paularlott/knot/internal/util/crypt"
	"github.com/paularlott/knot/internal/util/rest"
	"github.com/paularlott/knot/internal/util/validate"

	"github.com/gorilla/websocket"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/mcp"
	"golang.org/x/net/context"
)

var (
	HasUsers bool
)

func Initialize() {
	// Test if there's users present in the system
	db := database.GetInstance()
	hasUsers, err := db.HasUsers()
	if err != nil {
		log.WithError(err).Fatal("failed to get user count:")
	}

	// A leaf gets its users from its origin, so it has no first-run window.
	if hasUsers || err != nil || config.GetServerConfig().LeafNode {
		HasUsers = true
	} else {
		HasUsers = false
	}
}

// isMCPRequest reports whether r is for the MCP endpoint, whose refusals are
// the OAuth protected resource challenges MCP clients act on.
func isMCPRequest(r *http.Request) bool {
	return r.URL.Path == "/mcp"
}

func returnUnauthorized(w http.ResponseWriter, r *http.Request) {
	// Clear any stale session cookies so a leftover domain-wide cookie (from
	// an earlier version) can't shadow a fresh login attempt.
	DeleteSessionCookie(w, r)

	// Tell MCP clients where to authorize (RFC 9728, MCP authorization), so
	// clients such as Claude's custom connectors can start the OAuth flow: a
	// 401 with a Bearer challenge naming the resource metadata, and
	// error="invalid_token" when a bearer token was presented but refused.
	if isMCPRequest(r) {
		err := mcp.ErrNoToken
		if GetBearerToken(r) != "" {
			err = mcp.ErrInvalidToken
		}
		oauth2.ResourceServer.Reject(w, r, err)
		return
	}

	rest.WriteResponse(http.StatusUnauthorized, w, r, struct {
		Error string `json:"error" msgpack:"error"`
	}{
		Error: "Authentication token is not valid",
	})
}

// returnScopeDenied answers a request whose token's scopes don't cover the
// endpoint: for /mcp a 403 insufficient_scope challenge naming the mcp scope
// (so the client can step up), otherwise a JSON error.
func returnScopeDenied(w http.ResponseWriter, r *http.Request) {
	if isMCPRequest(r) {
		oauth2.ResourceServer.RejectScope(w, r, []string{model.ScopeMCP})
		return
	}
	rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{
		Error: "token scopes do not permit this endpoint",
	})
}

// GetBearerToken returns the token of an "Authorization: Bearer ..." header,
// or "" when there is none. It writes nothing: the caller answers the refusal.
func GetBearerToken(r *http.Request) string {
	var bearer string
	fmt.Sscanf(r.Header.Get("Authorization"), "Bearer %s", &bearer)
	return bearer
}

// forwardedRecordWait is how long a forwarded request waits for its space or
// volume to arrive.
const forwardedRecordWait = 10 * time.Second

// awaitForwardedRecord waits for the space, with its template, or the volume
// that a request forwarded by another server is for. That server has it, but
// one just made there may still be on its way here by gossip. When it doesn't
// come the handler answers as it would have. The same goes for word that the
// space or volume has moved here.
func awaitForwardedRecord(r *http.Request, user *model.User) {
	db := database.GetInstance()
	here := func(nodeId string) bool {
		if !service.IsForwarded(r) {
			return true
		}
		elsewhere, _ := service.ShouldForwardToNode(nodeId)
		return !elsewhere
	}
	arrived := func() bool {
		if id := r.PathValue("volume_id"); id != "" {
			volume, err := db.GetVolume(id)
			if err != nil {
				volume, err = db.GetVolumeByName(id)
			}
			return err == nil && here(volume.NodeId)
		}
		if id := r.PathValue("space_id"); id != "" {
			space, err := db.GetSpace(id)
			if err != nil {
				space, err = db.GetSpaceByName(user.Id, id)
			}
			if err != nil {
				return false
			}
			if space.TemplateId != "" {
				_, err = db.GetTemplate(space.TemplateId)
			}
			return err == nil && here(space.NodeId)
		}
		return true
	}

	for deadline := time.Now().Add(forwardedRecordWait); !arrived() && time.Now().Before(deadline); {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func ApiAuth(next http.HandlerFunc) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger := log.WithGroup("auth")
		ctx := r.Context()

		// Only another server may say it forwarded a request
		if !service.IsForwarded(r) {
			r.Header.Del(service.ForwardedHeader)
		} else if service.RelayForwarded(w, r) {
			return
		}

		// Check if user already in context (from MuxClient)
		if userVal := ctx.Value("user"); userVal != nil {
			if user, ok := userVal.(*model.User); ok && user != nil {
				logger.Trace("context user authenticated", "user_id", user.Id)
				next.ServeHTTP(w, r)
				return
			}
		}

		// Check if this is an internal cluster forwarded request
		cfgCheck := config.GetServerConfig()
		if clusterKey := r.Header.Get("X-Cluster-Key"); clusterKey != "" && clusterKey == cfgCheck.Cluster.Key {
			// Authenticated as cluster-internal, look up the forwarded user
			forwardedUserId := r.Header.Get("X-Cluster-User-Id")
			if forwardedUserId != "" {
				db := database.GetInstance()
				user, err := db.GetUser(forwardedUserId)
				if err == nil && user != nil && user.Active && !user.IsDeleted {
					// A request a space's own credential made on another
					// node keeps that space's limits here, and is restricted
					// when that node treated it so (see
					// service.ForwardToNode).
					if spaceId := r.Header.Get("X-Cluster-Space-Id"); spaceId != "" {
						ctx = context.WithValue(ctx, "space_id", spaceId)
						if r.Header.Get("X-Cluster-Space-Cli") == "1" {
							ctx = context.WithValue(ctx, "space_cli", true)
						}
						allowed, ok := spaceCredentialAllowed(w, r.WithContext(ctx), spaceId, r.Header.Get("X-Cluster-Space-Restricted") == "1")
						if !ok {
							return
						}
						ctx = allowed.Context()
					}
					ctx = context.WithValue(ctx, "user", user)
					apiVersion := r.Header.Get("X-Knot-Api-Version")
					if apiVersion == "" {
						apiVersion = "2025-03-10"
					}
					ctx = context.WithValue(ctx, "api_version", apiVersion)
					awaitForwardedRecord(r, user)
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
			}
			returnUnauthorized(w, r)
			return
		}

		// If there's no users in the system then we don't check for authentication
		if HasUsers {
			var userId string = ""

			// An Authorization header that isn't a bearer token is refused,
			// once, before anything is looked up.
			authorization := r.Header.Get("Authorization")
			bearer := GetBearerToken(r)
			if authorization != "" && bearer == "" {
				returnUnauthorized(w, r)
				return
			}

			db := database.GetInstance()
			store := database.GetSessionStorage()

			// If have an Authorization header then we use that for authentication
			if authorization != "" {
				// Check if this is an agent token
				if crypt.IsAgentToken(bearer) {
					cfg := config.GetServerConfig()

					// Extract space ID from token
					spaceId := crypt.ExtractSpaceIdFromToken(bearer)
					if spaceId == "" {
						logger.Debug("invalid agent token format")
						returnUnauthorized(w, r)
						return
					}

					// Look up space to get userId
					space, err := db.GetSpace(spaceId)
					if err != nil {
						// As for API tokens below: a database that cannot
						// answer is not a bad token.
						if !tokenNotFound(err) {
							logger.Error("failed to look up space", "error", err)
							rest.WriteResponse(http.StatusServiceUnavailable, w, r, ErrorResponse{Error: "Authentication is temporarily unavailable"})
							return
						}
						returnUnauthorized(w, r)
						return
					}

					// Validate token signature
					if !crypt.ValidateAgentToken(bearer, spaceId, space.UserId, cfg.Zone, cfg.EncryptionKey) {
						logger.Debug("invalid agent token signature")
						returnUnauthorized(w, r)
						return
					}

					userId = space.UserId

					// Add space ID to context, and whether the token is the
					// one the agent hands to processes in the space
					ctx = context.WithValue(ctx, "space_id", spaceId)
					if crypt.IsAgentCliToken(bearer) {
						ctx = context.WithValue(ctx, "space_cli", true)
					}
				} else {
					// Regular API token
					token, err := db.GetToken(bearer)
					if token == nil || token.IsDeleted {
						// A database that cannot answer is not a bad token: say so,
						// so clients retry rather than give up their credentials.
						if err != nil && !tokenNotFound(err) {
							logger.Error("failed to look up token", "error", err)
							rest.WriteResponse(http.StatusServiceUnavailable, w, r, ErrorResponse{Error: "Authentication is temporarily unavailable"})
							return
						}
						returnUnauthorized(w, r)
						return
					}

					// Token audience binding (RFC 8707, MCP authorization): a
					// token issued for a resource other than this server's
					// MCP endpoint is refused there. Tokens with no recorded
					// audience - API tokens, and OAuth tokens issued before
					// audiences were recorded - are still accepted, so nothing
					// breaks on upgrade (an OAuth token gains its audience on
					// its next refresh). See oauth2.MatchesMCPResource for how
					// the scheme is treated when server.url isn't set.
					if isMCPRequest(r) && token.Audience != "" && !oauth2.MatchesMCPResource(r, token.Audience) {
						logger.Debug("token audience is not this MCP endpoint", "audience", token.Audience)
						oauth2.ResourceServer.Reject(w, r, mcp.ErrWrongAudience)
						return
					}

					userId = token.UserId

					// Extend the token's life. A busy client makes thousands of
					// requests a second, so it is saved, and gossiped, only when
					// the expiry is an hour behind where it would be.
					if tokenNeedsExtending(token, time.Now()) {
						token.ExpiresAfter = time.Now().Add(model.MaxTokenAge).UTC()
						token.UpdatedAt = hlc.Now()
						db.SaveToken(token)
						service.GetTransport().GossipToken(token)
					}

					// Add the token to the context
					ctx = context.WithValue(r.Context(), "access_token", token)
				}
			} else {
				// Get the session
				session, err := GetSessionFromCookie(r)
				if session == nil && (err == nil || tokenNotFound(err)) {
					logger.Debug("session not found", "path", r.URL.Path, "user_agent", r.Header.Get("User-Agent"))
					returnUnauthorized(w, r)
					return
				}
				if err != nil {
					logger.Error("failed to get session", "error", err)
					rest.WriteResponse(http.StatusServiceUnavailable, w, r, struct {
						Error string `json:"error" msgpack:"error"`
					}{
						Error: "Session storage temporarily unavailable",
					})
					return
				}
				if session.ExpiresAfter.Before(time.Now().UTC()) {
					logger.Debug("session expired", "session_id", session.Id, "expires", session.ExpiresAfter)
					returnUnauthorized(w, r)
					return
				}
				if session.IsDeleted {
					logger.Debug("session deleted", "session_id", session.Id)
					returnUnauthorized(w, r)
					return
				}

				if !cookieRequestAllowed(r) {
					logger.Warn("cross-origin request refused", "path", r.URL.Path, "origin", r.Header.Get("Origin"))
					rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "cross-origin request refused"})
					return
				}

				userId = session.UserId

				// Save the session to extend its life
				session.UpdatedAt = database.StampAfter(session.UpdatedAt)
				session.ExpiresAfter = time.Now().Add(model.SessionExpiryDuration).UTC()
				if err := store.SaveSession(session); err != nil {
					logger.Error("failed to save session", "error", err, "session_id", session.Id)
				} else {
					service.GetTransport().GossipSession(session)
				}

				// Add the session to the context
				ctx = context.WithValue(r.Context(), "session", session)
			}

			// Get the user. A load error means the backing store is unreachable,
			// not that the request is unauthenticated — return 503 (as the session
			// lookup above does) so the client retries rather than being logged
			// out on a transient database hiccup. Genuinely deactivated/deleted
			// users are signed out via session invalidation (RemoveUsersSessions),
			// which the session.IsDeleted check already enforces.
			user, err := db.GetUser(userId)
			if err != nil {
				logger.Error("failed to load user, treating as transient", "error", err, "user_id", userId)
				rest.WriteResponse(http.StatusServiceUnavailable, w, r, struct {
					Error string `json:"error" msgpack:"error"`
				}{
					Error: "User store temporarily unavailable",
				})
				return
			}
			if !user.Active || user.IsDeleted {
				logger.Debug("user inactive or deleted", "user_id", userId)
				returnUnauthorized(w, r)
				return
			}

			// Add the user to the context
			ctx = context.WithValue(ctx, "user", user)

			// Get the API version
			apiVersion := r.Header.Get("X-Knot-Api-Version")
			if apiVersion == "" {
				apiVersion = "2025-03-10"
			}
			ctx = context.WithValue(ctx, "api_version", apiVersion)
		}

		// Enforce token scopes. A token with a non-empty Scopes slice may
		// only reach endpoints covered by one of its scopes. Session cookies,
		// agent tokens, and unscoped API tokens bypass this — only scoped
		// user-issued API tokens are restricted.
		if token, _ := ctx.Value("access_token").(*model.Token); token != nil && len(token.Scopes) > 0 {
			if !tokenScopeAllows(token.Scopes, r.URL.Path) {
				returnScopeDenied(w, r.WithContext(ctx))
				return
			}
		}

		// A request through a restricted space's channel is the space's,
		// whatever token it carries (see RestrictedChannel); it must still
		// authenticate, as the space's owner.
		channel, _ := r.Context().Value("space_channel").(string)
		if channel != "" {
			user, _ := ctx.Value("user").(*model.User)
			space, err := database.GetInstance().GetSpace(channel)
			if user == nil || err != nil || space == nil || space.UserId != user.Id {
				writeRestrictedRefusal(w, r)
				return
			}
			ctx = context.WithValue(ctx, "space_id", channel)
			ctx = context.WithValue(ctx, "space_cli", true)
		}

		// Confine a space's own credential.
		if spaceId, _ := ctx.Value("space_id").(string); spaceId != "" {
			allowed, ok := spaceCredentialAllowed(w, r.WithContext(ctx), spaceId, channel != "")
			if !ok {
				return
			}
			ctx = allowed.Context()
		}

		// If authenticated, continue
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

type ErrorResponse struct {
	Error string `json:"error" msgpack:"error"`
}

// spaceCredentialAllowed applies the limits of a space's own credential to
// a request: the space's lock and run-time restrictions (space_confine.go),
// and for a restricted space the allowlist (space_restricted.go). A space
// that can't be read now is refused rather than trusted. restricted is set
// when the request is known to come from inside a restricted space (its
// channel, or another node's word), whatever its template says now. The
// request returned carries the restrictions ("space_restrictions") for
// the handlers that narrow further.
func spaceCredentialAllowed(w http.ResponseWriter, r *http.Request, spaceId string, restricted bool) (*http.Request, bool) {
	space, err := database.GetInstance().GetSpace(spaceId)
	if err != nil || space == nil {
		rest.WriteResponse(http.StatusServiceUnavailable, w, r, ErrorResponse{Error: "Authentication is temporarily unavailable"})
		return r, false
	}
	// A restricted space's allowlist is checked first, so whatever else
	// limits the space, a request off the list gets the one refusal.
	res := service.SpaceRestrictions(space)
	if res == nil && restricted {
		res = &egress.Restrictions{}
	}
	if res != nil && !restrictedAllows(r, space, res) {
		writeRestrictedRefusal(w, r)
		return r, false
	}
	if cli, _ := r.Context().Value("space_cli").(bool); cli && space.Restrictions.Locked && !spaceLockAllows(space, r.Method, r.URL.Path) {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "this space is locked"})
		return r, false
	}
	if space.Restrictions.Active && !spaceConfinementAllows(space, r.Method, r.URL.Path) {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "this space is restricted and its credential can't be used for this"})
		return r, false
	}
	if res == nil {
		return r, true
	}
	ctx := context.WithValue(r.Context(), "space_restricted", true)
	return r.WithContext(context.WithValue(ctx, "space_restrictions", res)), true
}

func checkPermission(next http.HandlerFunc, permission uint16, msg string) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Context().Value("user").(*model.User)
		if !user.HasPermission(permission) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: msg})
			return
		}

		next.ServeHTTP(w, r)
	})
}

func ApiPermissionManageTemplates(next http.HandlerFunc) http.HandlerFunc {
	cfg := config.GetServerConfig()
	if cfg.LeafNode {
		return next
	}

	return checkPermission(next, model.PermissionManageTemplates, "No permission to manage templates")
}

func ApiPermissionManageVolumes(next http.HandlerFunc) http.HandlerFunc {
	cfg := config.GetServerConfig()
	if cfg.LeafNode {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Context().Value("user").(*model.User)
		if !user.HasPermission(model.PermissionManageVolumes) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to manage volumes"})
			return
		}

		next.ServeHTTP(w, r)
	})
}

func ApiPermissionUsePools(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionUsePools, "No permission to use pools")
}

func ApiPermissionManageVariables(next http.HandlerFunc) http.HandlerFunc {
	cfg := config.GetServerConfig()
	if cfg.LeafNode {
		return next
	}

	return checkPermission(next, model.PermissionManageVariables, "No permission to manage variables")
}

func ApiPermissionUseTunnels(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionUseTunnels, "No permission to use tunnels")
}

func ApiPermissionViewAuditLogs(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionViewAuditLogs, "No permission to view audit logs")
}

func ApiPermissionDownloadAuditLogs(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionDownloadAuditLogs, "No permission to download audit logs")
}

func ApiPermissionViewClusterInfo(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionClusterInfo, "No permission to view cluster info")
}

func ApiPermissionManageUsers(next http.HandlerFunc) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if HasUsers {
			user := r.Context().Value("user").(*model.User)
			if HasUsers && !user.HasPermission(model.PermissionManageUsers) {
				rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to manage users"})
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

func ApiPermissionLinkUsers(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionLinkUsers, "No permission to link users")
}

func ApiPermissionManageUsersOrSpaces(next http.HandlerFunc) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if HasUsers {
			user := r.Context().Value("user").(*model.User)
			// The user list backs the spaces page share/transfer pickers, so
			// share permission also grants read access to it.
			if HasUsers && !user.HasPermission(model.PermissionManageUsers) && !user.HasPermission(model.PermissionManageSpaces) && !user.HasPermission(model.PermissionTransferSpaces) && !user.HasPermission(model.PermissionShareSpaces) {
				rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to manage users"})
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

// ApiPermissionManageUsersOrSelf guards the /api/users/{user_id} routes, where
// user_id is a user's ID or username: a caller who manages users may name
// anyone, others only themselves. The next handler always gets the user's ID,
// so its own rules about acting on yourself hold however the user was named.
func ApiPermissionManageUsersOrSelf(next http.HandlerFunc) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userId := r.PathValue("user_id")
		isId := validate.UUID(userId) // checked first, as a UUID can also be a valid username

		// "whoami" is never a username here: tokenScopeBaselinePaths opens
		// that path to every scoped token, whatever the method.
		if !isId && (!validate.Username(userId) || strings.EqualFold(userId, "whoami")) {
			rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid user ID"})
			return
		}

		// Usernames are unique, and looked up, regardless of case.
		user := r.Context().Value("user").(*model.User)
		self := userId == user.Id || (!isId && strings.EqualFold(userId, user.Username))

		// Refused before any lookup, so the answer doesn't tell whether the
		// user exists.
		if !self && !user.HasPermission(model.PermissionManageUsers) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to manage users"})
			return
		}

		if self {
			r.SetPathValue("user_id", user.Id)
		} else if !isId {
			target, err := database.GetInstance().GetUserByUsername(userId)
			if err != nil || target == nil {
				rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "user not found"})
				return
			}
			r.SetPathValue("user_id", target.Id)
		}

		next.ServeHTTP(w, r)
	})
}

func ApiPermissionUseSpaces(next http.HandlerFunc) http.HandlerFunc {
	cfg := config.GetServerConfig()
	if cfg.LeafNode {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Context().Value("user").(*model.User)
		if !user.HasPermission(model.PermissionManageSpaces) && !user.HasPermission(model.PermissionUseSpaces) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to manage or use spaces"})
			return
		}

		next.ServeHTTP(w, r)
	})
}

func ApiPermissionTransferSpaces(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionTransferSpaces, "No permission to transfer spaces")
}

func ApiPermissionManageGroups(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionManageGroups, "No permission to manage groups")
}

func ApiPermissionManageRoles(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionManageRoles, "No permission to manage roles")
}

func ApiPermissionRunCommands(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionRunCommands, "No permission to run commands")
}

func ApiPermissionCopyFiles(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionCopyFiles, "No permission to copy files")
}

func ApiPermissionUseMCPServer(next http.HandlerFunc) http.HandlerFunc {
	cfg := config.GetServerConfig()
	if cfg.LeafNode {
		return next
	}

	return checkPermission(next, model.PermissionUseMCPServer, "No permission to use the MCP server")
}

func ApiPermissionUseWebAssistant(next http.HandlerFunc) http.HandlerFunc {
	return checkPermission(next, model.PermissionUseWebAssistant, "No permission to use web assistant")
}

func ApiPermissionManageScripts(next http.HandlerFunc) http.HandlerFunc {
	cfg := config.GetServerConfig()
	if cfg.LeafNode {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Context().Value("user").(*model.User)
		if !user.HasPermission(model.PermissionManageScripts) && !user.HasPermission(model.PermissionManageOwnScripts) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to manage scripts"})
			return
		}

		next.ServeHTTP(w, r)
	})
}

// tokenNotFound reports whether an error from looking one up means there
// is no such token, space or session, as opposed to the database failing.
func tokenNotFound(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "no rows") ||
		msg == "nil" || strings.HasSuffix(msg, ": nil") || strings.Contains(msg, "nil message")
}

// tokenExtendInterval is how far a token's expiry may fall behind before a
// request extends it again.
const tokenExtendInterval = time.Hour

// tokenNeedsExtending reports whether a request using token should push its
// expiry out again: not on every request, which would write to the database and
// gossip to the cluster for each one.
func tokenNeedsExtending(token *model.Token, now time.Time) bool {
	return token.ExpiresAfter.Before(now.Add(model.MaxTokenAge - tokenExtendInterval))
}

// ApiPermissionBackup requires the Backup Server permission. A server with no
// users has no one to hold it: its first user is created first, and takes the
// Backup User role, so backing up and restoring both start from a token.
func ApiPermissionBackup(next http.HandlerFunc) http.HandlerFunc {
	return backupPermission(next, "No permission to back up the server")
}

// ApiPermissionRestore requires the Backup Server permission, as a backup does.
// There is no open window for a server with no users: restoring into a new
// server starts by creating its first user, whose token does the restore.
func ApiPermissionRestore(next http.HandlerFunc) http.HandlerFunc {
	return backupPermission(next, "No permission to restore the server")
}

func backupPermission(next http.HandlerFunc, denied string) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !HasUsers {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "The server has no users: create the first user, then use its token"})
			return
		}
		user, _ := r.Context().Value("user").(*model.User)
		if user == nil || !user.HasPermission(model.PermissionBackup) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: denied})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// TokenScopesRequired wraps a handler with token-scope enforcement. If the
// request was authenticated via a scoped API token (i.e. the token in context
// has a non-empty Scopes slice), the request path must be covered by at least
// one of the token's scopes. Tokens with no scopes (nil/empty — the default
// for all pre-scopes tokens) are unrestricted. Session cookies and agent
// tokens bypass this check entirely.
func TokenScopesRequired(next http.HandlerFunc) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token, _ := r.Context().Value("access_token").(*model.Token); token != nil && len(token.Scopes) > 0 {
			if !tokenScopeAllows(token.Scopes, r.URL.Path) {
				returnScopeDenied(w, r)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// tokenScopeAllowedPaths maps each known scope to the URL prefix(es) it
// covers. Add entries here as new scopes are introduced.
var tokenScopeAllowedPaths = map[string][]string{
	model.ScopeMethods: {"/api/methods"},
	model.ScopeMCP:     {"/mcp"},
	model.ScopeTunnels: {"/tunnel/", "/api/tunnels"},
	model.ScopeFiles:   {"/api/files"},
	model.ScopeBackup:  {"/api/backup", "/api/restore"},
}

// tokenScopeExactPaths maps scopes to single endpoints they also cover, not
// the paths below them.
var tokenScopeExactPaths = map[string][]string{
	model.ScopeFiles: {"/api/events"}, // file storage events only, see api.HandleSSE
}

// tokenScopeBaselinePaths are the endpoints every scoped token can reach
// regardless of its scopes: the token's own identity, which scoped clients
// need to operate (e.g. the tunnel client reads the username to build its
// tunnel URLs). Exact matches only — "/api/users/whoami" must not open the
// whoami/ssh-*-key write endpoints beneath it. Handlers are expected to
// withhold credential fields from scoped-token callers (see HandleWhoAmI).
var tokenScopeBaselinePaths = []string{"/api/users/whoami"}

func tokenScopeAllows(scopes []string, path string) bool {
	for _, allowed := range tokenScopeBaselinePaths {
		if path == allowed {
			return true
		}
	}
	for _, scope := range scopes {
		if slices.Contains(tokenScopeExactPaths[scope], path) {
			return true
		}
		for _, prefix := range tokenScopeAllowedPaths[scope] {
			if path == prefix {
				return true
			}
			// A prefix covers the paths below it, but only across a path
			// boundary: "/api/tunnels" must not cover "/api/tunnels-extra".
			if strings.HasPrefix(path, prefix) &&
				(prefix[len(prefix)-1] == '/' || (len(path) > len(prefix) && path[len(prefix)] == '/')) {
				return true
			}
		}
	}
	return false
}

// OptionalWebAuth injects the authenticated user into the context if a valid
// session cookie is present, but never redirects — unauthenticated requests
// pass through with no user in context.
func OptionalWebAuth(next http.HandlerFunc) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, err := GetSessionFromCookie(r)
		if err == nil && session != nil && !session.IsDeleted && session.ExpiresAfter.After(time.Now().UTC()) {
			db := database.GetInstance()
			user, err := db.GetUser(session.UserId)
			if err == nil && user.Active && !user.IsDeleted {
				ctx := context.WithValue(r.Context(), "user", user)
				r = r.WithContext(ctx)
			}
		}
		next.ServeHTTP(w, r)
	})
}

// cookieRequestAllowed reports whether a request may use the session cookie. A
// browser sends the cookie whatever page asked, so one that can change
// something, or open a websocket, must come from knot's own pages.
func cookieRequestAllowed(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		if !websocket.IsWebSocketUpgrade(r) {
			return true
		}
	}
	return util.SameOrigin(r)
}

func WebAuth(next http.HandlerFunc) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger := log.WithGroup("auth")

		// In-process callers — the loopback transport MCP tools use —
		// arrive with the user already in context and no session cookie
		// to validate. Context values cannot arrive over the wire, so
		// this fast path is knot's own callers only; the same pattern
		// ApiAuth uses for the MuxClient.
		if userVal := r.Context().Value("user"); userVal != nil {
			if user, ok := userVal.(*model.User); ok && user != nil && user.Active && !user.IsDeleted {
				logger.Trace("context user authenticated", "user_id", user.Id)
				next.ServeHTTP(w, r)
				return
			}
		}

		// If no session then redirect to login
		session, err := GetSessionFromCookie(r)
		if session == nil {
			logger.Debug("session not found", "path", r.URL.Path, "error", err, "user_agent", r.Header.Get("User-Agent"))
			DeleteSessionCookie(w, r)
			http.Redirect(w, r, "/login?redirect="+url.QueryEscape(r.URL.String()), http.StatusSeeOther)
			return
		}
		if err != nil {
			logger.Error("failed to get session", "error", err, "path", r.URL.Path)
			http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
			return
		}
		if session.ExpiresAfter.Before(time.Now().UTC()) {
			logger.Debug("session expired", "session_id", session.Id, "path", r.URL.Path, "expires", session.ExpiresAfter)
			DeleteSessionCookie(w, r)
			http.Redirect(w, r, "/login?redirect="+url.QueryEscape(r.URL.String()), http.StatusSeeOther)
			return
		}
		if session.IsDeleted {
			logger.Debug("session deleted", "session_id", session.Id, "path", r.URL.Path)
			DeleteSessionCookie(w, r)
			http.Redirect(w, r, "/login?redirect="+url.QueryEscape(r.URL.String()), http.StatusSeeOther)
			return
		}

		if !cookieRequestAllowed(r) {
			logger.Warn("cross-origin request refused", "path", r.URL.Path, "origin", r.Header.Get("Origin"))
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}

		// Get the user from the session. A load error means the store is
		// unreachable, not that the user is unauthenticated — return 503 and
		// keep the session/cookie so a retry works, rather than logging the user
		// out (and losing in-progress work) on a transient database hiccup.
		// Deactivated/deleted users are signed out via session invalidation.
		db := database.GetInstance()
		user, err := db.GetUser(session.UserId)
		if err != nil {
			logger.Error("failed to load user, treating as transient", "error", err, "session_id", session.Id, "path", r.URL.Path)
			http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
			return
		}
		if !user.Active || user.IsDeleted {
			logger.Debug("user inactive or deleted", "session_id", session.Id, "user_id", session.UserId, "path", r.URL.Path)
			DeleteSessionCookie(w, r)
			http.Redirect(w, r, "/login?redirect="+url.QueryEscape(r.URL.String()), http.StatusSeeOther)
			return
		}

		// Save the session to update its life
		session.UpdatedAt = database.StampAfter(session.UpdatedAt)
		session.ExpiresAfter = time.Now().Add(model.SessionExpiryDuration).UTC()
		if err := database.GetSessionStorage().SaveSession(session); err != nil {
			logger.Error("failed to save session", "error", err, "session_id", session.Id)
		} else {
			service.GetTransport().GossipSession(session)
		}

		ctx := context.WithValue(r.Context(), "user", user)
		ctx = context.WithValue(ctx, "session", session)

		// If authenticated, continue
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
