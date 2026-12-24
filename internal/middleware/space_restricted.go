package middleware

import (
	"net/http"
	"path"
	"strings"

	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util/netrestrictenv"
	"github.com/paularlott/knot/internal/util/rest"
	"github.com/paularlott/knot/internal/util/validate"
)

// A restricted space may use the knot API from inside only for what is
// below; everything else, including any route added later, is refused
// with netrestrictenv.APIRefusal. A request is from inside when it carries
// the space's own credential, or arrives through the space's channel (the
// server URL served in process to its egress proxy, whatever token it
// carries; see RestrictedChannel).

// restrictedFileRoutes are the file storage routes a restricted space may
// use, by method and the path segment after /api/files/. Bucket access is
// narrowed further to the buckets granted to the space (see
// api.limitToSpace). Creating, deleting, sharing and transferring buckets
// are not here, nor deleting snapshots and setting what schedules take them.
var restrictedFileRoutes = map[string]map[string]bool{
	http.MethodGet:    {"buckets": true, "list": true, "changes": true, "objects": true, "stat": true, "uploads": true, "snapshots": true, "snapshot-schedules": true},
	http.MethodHead:   {"buckets": true, "list": true, "changes": true, "objects": true, "stat": true, "uploads": true, "snapshots": true, "snapshot-schedules": true},
	http.MethodPut:    {"objects": true, "uploads": true},
	http.MethodPatch:  {"objects": true},
	http.MethodDelete: {"objects": true, "uploads": true},
	http.MethodPost:   {"uploads": true, "copy": true, "move": true, "snapshot": true, "snapshots": true},
}

// restrictedAllows reports whether a restricted space may make the request
// from inside.
func restrictedAllows(r *http.Request, space *model.Space, res *egress.Restrictions) bool {
	p := r.URL.Path
	if path.Clean(p) != p {
		return false
	}
	// Handlers resolve a reference that is a UUID (validate.UUID) as an
	// id, and anything else as a name; match the same way, so a space
	// named like another's id cannot pass for it.
	own := func(ref string) bool {
		if validate.UUID(ref) {
			return ref == space.Id
		}
		return ref != "" && ref == space.Name
	}

	// Plumbing: the liveness checks, which say nothing about the user.
	if (p == "/health" || p == "/api/ping") && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		return true
	}

	if rest, ok := strings.CutPrefix(p, "/api/files/"); ok {
		parts := strings.Split(rest, "/")
		if !restrictedFileRoutes[r.Method][parts[0]] {
			return false
		}
		// Only reading a bucket's details, not deleting or sharing it.
		return parts[0] != "buckets" || len(parts) <= 2
	}

	if rest, ok := strings.CutPrefix(p, "/api/spaces/"); ok {
		parts := strings.Split(rest, "/")
		if !own(parts[0]) {
			return false
		}
		switch {
		case len(parts) == 2 && parts[1] == "restrictions":
			return r.Method == http.MethodGet || r.Method == http.MethodHead
		case len(parts) == 2 && parts[1] == "custom-field":
			// The handler allows only fields in update_custom_fields.
			return r.Method == http.MethodPut
		case len(parts) == 3 && parts[1] == "custom-field":
			return r.Method == http.MethodGet && res.FieldListed(parts[2])
		}
		return false
	}

	// A port of another space, through a forward set up from outside.
	if rest, ok := strings.CutPrefix(p, "/proxy/spaces/"); ok && r.Method == http.MethodGet {
		parts := strings.Split(rest, "/")
		return len(parts) == 3 && parts[1] == "port" && !own(parts[0]) && service.ForwardGranted(space, parts[2], parts[0])
	}
	return false
}

// writeRestrictedRefusal answers a request a restricted space may not make.
// The refusal is knot's own answer, so it carries the version as every
// reply does: the channel's gate runs before KnotVersion, and the knot
// command rejects a 4xx reply without it, hiding the refusal.
func writeRestrictedRefusal(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(build.VersionHeader, build.Version)
	rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: netrestrictenv.APIRefusal})
}

// RestrictedChannel guards the server URL as served in process to
// restricted spaces' egress proxies: the agent server puts the space in
// the request's context ("space_channel"). Every such request is the
// space's, whatever token it carries, so it is held to the allowlist here,
// before any route or authentication runs; ApiAuth then treats it as the
// space's own credential.
func RestrictedChannel(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		spaceId, _ := r.Context().Value("space_channel").(string)
		if spaceId == "" {
			writeRestrictedRefusal(w, r)
			return
		}
		space, err := database.GetInstance().GetSpace(spaceId)
		if err != nil || space == nil {
			writeRestrictedRefusal(w, r)
			return
		}
		if !restrictedAllows(r, space, service.RestrictedOrNone(space)) {
			writeRestrictedRefusal(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
