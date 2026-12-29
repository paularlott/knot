package api

import (
	"fmt"
	"net/http"
	"time"

	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/httpstop"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceconn"
	"github.com/paularlott/knot/internal/sse"
)

// HandleSSE handles Server-Sent Events connections for real-time updates.
//
// ApiAuth has authenticated the request. A space's own credential and a
// scoped API token, which reaches here with the files scope only, are sent
// files:changed events and nothing else (see sse.NewFilesClient).
func HandleSSE(w http.ResponseWriter, r *http.Request) {
	logger := log.WithGroup("sse")

	user, _ := r.Context().Value("user").(*model.User)
	// For cookie-authenticated streams, hold the session so the open stream
	// can act as a presence heartbeat and keep it from expiring while the
	// tab is open (see the refresh ticker in the event loop below).
	refreshSession, _ := r.Context().Value("session").(*model.Session)
	token, _ := r.Context().Value("access_token").(*model.Token)
	spaceId, _ := r.Context().Value("space_id").(string)

	var sessionId string
	filesOnly := false
	switch {
	case spaceId != "":
		space, err := database.GetInstance().GetSpace(spaceId)
		if err != nil || space == nil {
			logger.Error("failed to load space for SSE, treating as transient", "error", err, "space_id", spaceId)
			http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
			return
		}
		// Ends the stream when the space is deleted or transferred, or its
		// owner deactivated or deleted
		tracked, release, ok := spaceconn.Open(r, user, space, ownsLiveSpace)
		if !ok {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		defer release()
		r, sessionId, filesOnly = tracked, spaceId, true
	case token != nil:
		sessionId, filesOnly = token.Id, len(token.Scopes) > 0
	case refreshSession != nil:
		sessionId = refreshSession.Id
	default:
		// ApiAuth lets a request through without a credential when there are
		// no users in the system, or it comes from inside the server or from
		// another one: none of those may stream
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	// Set SSE headers. Note: do NOT set "Connection: keep-alive" — it's a
	// hop-by-hop header that is forbidden under HTTP/2 (RFC 7540 §8.1.2.2)
	// and can trigger ERR_HTTP2_PROTOCOL_ERROR; it's also redundant on
	// HTTP/1.1 where keep-alive is already the default.
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no") // Disable nginx buffering

	// Flush headers immediately
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming not supported", http.StatusInternalServerError)
		return
	}
	flusher.Flush()

	// Register client with hub
	hub := sse.GetHub()
	var client *sse.Client
	if filesOnly {
		client = hub.NewFilesClient(user.Id, sessionId, spaceId)
	} else {
		client = hub.NewClient(user.Id, sessionId)
	}
	defer client.Close()

	logger.Debug("SSE client connected", "user_id", user.Id, "session_id", sessionId)

	// Send initial connected event
	fmt.Fprintf(w, "event: connected\ndata: {\"status\":\"ok\"}\n\n")
	flusher.Flush()

	// Create a context that cancels when the client disconnects, or a space
	// loses the use of its credential, or the server begins to stop
	ctx, cancel := httpstop.UntilStop(r.Context())
	defer cancel()

	// Main event loop. Session validity is enforced by:
	//   - The API middleware on every polling/API call (returns 401 → client
	//     redirects to /logout).
	//   - sse.InvalidateSession when a user explicitly logs out or a cluster
	//     node deletes the session (sends auth:required via the hub).
	//   - spaceconn, for a space's own credential (see above).
	// A periodic in-SSE session checker was removed because it was a second
	// source of truth that caused false logouts on transient store issues.
	keepAlive := time.NewTicker(5 * time.Second)
	defer keepAlive.Stop()

	// An open stream means the user is present, so periodically extend the
	// cookie session well within its expiry window. Without this, a user
	// who reads/edits a page without triggering API calls (e.g. a long
	// template edit) would have their session lapse and be logged out —
	// losing in-progress work — on their next request.
	sessionRefresh := time.NewTicker(model.SessionExpiryDuration / 4)
	defer sessionRefresh.Stop()

	for {
		select {
		case <-ctx.Done():
			return

		case <-sessionRefresh.C:
			if refreshSession != nil {
				// Re-read so we don't resurrect a session that was logged out
				// or deleted in another tab, and so we extend the latest copy.
				store := database.GetSessionStorage()
				current, err := store.GetSession(refreshSession.Id)
				if err == nil && current != nil && !current.IsDeleted {
					current.UpdatedAt = database.StampAfter(current.UpdatedAt)
					current.ExpiresAfter = time.Now().Add(model.SessionExpiryDuration).UTC()
					if err := store.SaveSession(current); err != nil {
						logger.Error("failed to refresh session", "error", err, "session_id", current.Id)
					} else if transport := service.GetTransport(); transport != nil {
						transport.GossipSession(current)
					}
				}
			}

		case <-keepAlive.C:
			_, err := fmt.Fprintf(w, ": keep-alive\n\n")
			if err != nil {
				return
			}
			flusher.Flush()

		case data, ok := <-client.Send():
			if !ok {
				return
			}

			_, err := fmt.Fprintf(w, "event: message\ndata: %s\n\n", data)
			if err != nil {
				logger.Warn("SSE write error", "error", err)
				return
			}
			flusher.Flush()
		}
	}
}

// ownsLiveSpace is what a space's own credential stands on: it is signed for
// the space's owner, and the space isn't deleted.
func ownsLiveSpace(user *model.User, space *model.Space) bool {
	return space.UserId == user.Id && !space.IsDeleted
}
