package sse

import (
	"encoding/json"
	"sync"
)

// EventType represents the type of SSE event
type EventType string

// Resource change events - *:changed for creates/updates, *:deleted for deletions
const (
	EventGroupsChanged           EventType = "groups:changed"
	EventGroupsDeleted           EventType = "groups:deleted"
	EventRolesChanged            EventType = "roles:changed"
	EventRolesDeleted            EventType = "roles:deleted"
	EventTemplatesChanged        EventType = "templates:changed"
	EventTemplatesDeleted        EventType = "templates:deleted"
	EventTemplateVarsChanged     EventType = "templatevars:changed"
	EventTemplateVarsDeleted     EventType = "templatevars:deleted"
	EventUsersChanged            EventType = "users:changed"
	EventUsersDeleted            EventType = "users:deleted"
	EventTokensChanged           EventType = "tokens:changed"
	EventTokensDeleted           EventType = "tokens:deleted"
	EventVolumesChanged          EventType = "volumes:changed"
	EventVolumesDeleted          EventType = "volumes:deleted"
	EventSessionsChanged         EventType = "sessions:changed"
	EventSessionsDeleted         EventType = "sessions:deleted"
	EventScriptsChanged          EventType = "scripts:changed"
	EventScriptsDeleted          EventType = "scripts:deleted"
	EventSkillsChanged           EventType = "skills:changed"
	EventSkillsDeleted           EventType = "skills:deleted"
	EventSlashCommandsChanged    EventType = "slashcommands:changed"
	EventSlashCommandsDeleted    EventType = "slashcommands:deleted"
	EventStackDefinitionsChanged EventType = "stack-definitions:changed"
	EventStackDefinitionsDeleted EventType = "stack-definitions:deleted"
	EventMCPServersChanged       EventType = "mcp-servers:changed"
	EventMCPServersDeleted       EventType = "mcp-servers:deleted"
	EventTunnelsChanged          EventType = "tunnels:changed"
	EventTunnelsDeleted          EventType = "tunnels:deleted"
	EventAuditLogsChanged        EventType = "auditlogs:changed"
	EventEventSinksChanged       EventType = "eventsinks:changed"
	EventEventSinksDeleted       EventType = "eventsinks:deleted"

	// Space events for frequently changing data
	EventSpaceChanged EventType = "space:changed"
	EventSpaceDeleted EventType = "space:deleted"

	// Port forward events
	EventPortForwardChanged EventType = "port-forward:changed"

	// Pool events
	EventPoolChanged EventType = "pool:changed"
	EventPoolDeleted EventType = "pool:deleted"

	// File storage: files or buckets changed, here or on another server
	EventFilesChanged EventType = "files:changed"

	// Authentication events
	EventAuthRequired EventType = "auth:required"
)

// Event represents an SSE event to be sent to clients
type Event struct {
	Type    EventType   `json:"type" msgpack:"type"`
	Payload interface{} `json:"payload,omitempty" msgpack:"payload,omitempty"`

	toUser   string  // set for an event for one user's clients only
	toClient *Client // set for an event for one files-only client
}

// ResourcePayload contains data for resource-specific events
type ResourcePayload struct {
	Id                string   `json:"id" msgpack:"id"`
	UserId            string   `json:"user_id,omitempty" msgpack:"user_id,omitempty"`
	SharedWithUserIds []string `json:"shared_with_user_ids,omitempty" msgpack:"shared_with_user_ids,omitempty"`
	PreviousUserIds   []string `json:"previous_user_ids,omitempty" msgpack:"previous_user_ids,omitempty"`
}

// FilesPayload names the buckets whose files or settings changed. It is
// empty when too many changed to name, meaning any of them might have.
// Changes names the files that changed, for the buckets where they can be
// named; a bucket in BucketIds without changes here changed as a whole.
type FilesPayload struct {
	BucketIds []string     `json:"bucket_ids,omitempty" msgpack:"bucket_ids,omitempty"`
	Changes   []FileChange `json:"changes,omitempty" msgpack:"changes,omitempty"`
}

// FileChange is a file that changed, and the client that changed it when it
// said (the X-Knot-Writer header), so that client can pass over its own.
type FileChange struct {
	BucketId string `json:"bucket_id" msgpack:"bucket_id"`
	Key      string `json:"key" msgpack:"key"`
	Writer   string `json:"writer,omitempty" msgpack:"writer,omitempty"`
}

// Client represents a connected SSE client
type Client struct {
	userId    string
	sessionId string
	send      chan []byte
	hub       *Hub

	// A files-only client is sent nothing that is broadcast, whatever its
	// type: only the events addressed to it by PublishFilesChangedTo.
	filesOnly bool
	spaceId   string // the space whose credential it uses, if any
}

// Hub manages all SSE client connections and event broadcasting
type Hub struct {
	// Registered clients by user ID for targeted events
	clients map[*Client]bool
	// Channel for broadcasting events to all clients
	broadcast chan *Event
	// Channel for registering new clients
	register chan *Client
	// Channel for unregistering clients
	unregister chan *Client
	// Channel for shutdown signal
	shutdown chan struct{}
	// Mutex for thread-safe operations
	mu sync.RWMutex
}

var (
	globalHub  *Hub
	hubOnce    sync.Once
	hubStarted bool
)

// GetHub returns the singleton SSE hub instance
func GetHub() *Hub {
	hubOnce.Do(func() {
		globalHub = &Hub{
			clients:    make(map[*Client]bool),
			broadcast:  make(chan *Event, 256),
			register:   make(chan *Client),
			unregister: make(chan *Client),
			shutdown:   make(chan struct{}),
		}
	})
	return globalHub
}

// Start begins the hub's event processing loop
func (h *Hub) Start() {
	if hubStarted {
		return
	}
	hubStarted = true
	// A hub shut down before has its shutdown channel closed: started again,
	// it needs a fresh one, or its loop would end at once and leave clients
	// waiting to register forever.
	h.shutdown = make(chan struct{})
	go h.run(h.shutdown)
}

// run is the main event loop for the hub, until stop is closed. It takes
// the channel rather than reading the field, which a later Start replaces.
func (h *Hub) run(stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			// Close all client connections
			h.mu.Lock()
			for client := range h.clients {
				delete(h.clients, client)
				close(client.send)
			}
			h.mu.Unlock()
			return
		case client := <-h.register:
			h.mu.Lock()
			h.clients[client] = true
			h.mu.Unlock()
		case client := <-h.unregister:
			h.mu.Lock()
			if _, ok := h.clients[client]; ok {
				delete(h.clients, client)
				close(client.send)
			}
			h.mu.Unlock()
		case event := <-h.broadcast:
			h.mu.RLock()
			data, err := json.Marshal(event)
			if err != nil {
				h.mu.RUnlock()
				continue
			}
			for client := range h.clients {
				if (client.filesOnly || event.toClient != nil) && client != event.toClient {
					continue
				}
				if event.toUser != "" && client.userId != event.toUser {
					continue
				}
				select {
				case client.send <- data:
				default:
					// Client buffer is full, skip this client for this event
					// Don't disconnect them - they'll catch up on the next event
				}
			}
			h.mu.RUnlock()
		}
	}
}

// NewClient creates a new SSE client and registers it with the hub
func (h *Hub) NewClient(userId, sessionId string) *Client {
	return h.addClient(&Client{userId: userId, sessionId: sessionId})
}

// NewFilesClient registers a client for a credential that may only follow
// file storage: a space's own (spaceId), or an API token with the files
// scope (spaceId empty).
func (h *Hub) NewFilesClient(userId, sessionId, spaceId string) *Client {
	return h.addClient(&Client{userId: userId, sessionId: sessionId, filesOnly: true, spaceId: spaceId})
}

func (h *Hub) addClient(client *Client) *Client {
	client.send = make(chan []byte, 500)
	client.hub = h
	h.register <- client
	return client
}

// UserId returns the user the client acts as.
func (c *Client) UserId() string { return c.userId }

// SessionId returns the session or credential the client was opened with.
func (c *Client) SessionId() string { return c.sessionId }

// SpaceId returns the space whose own credential the client uses, or "".
func (c *Client) SpaceId() string { return c.spaceId }

// Close unregisters a client from the hub
func (c *Client) Close() {
	c.hub.unregister <- c
}

// Send returns the channel for receiving events
func (c *Client) Send() <-chan []byte {
	return c.send
}

// FilesClients returns the clients that may only follow file storage.
func (h *Hub) FilesClients() []*Client {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []*Client
	for client := range h.clients {
		if client.filesOnly {
			out = append(out, client)
		}
	}
	return out
}

// UserIds returns the users with a stream open, other than files-only ones.
func (h *Hub) UserIds() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	seen := make(map[string]bool)
	var out []string
	for client := range h.clients {
		if !client.filesOnly && !seen[client.userId] {
			seen[client.userId] = true
			out = append(out, client.userId)
		}
	}
	return out
}

// SendToUser sends an event to one user's connected clients.
func (h *Hub) SendToUser(userId string, event *Event) {
	e := *event
	e.toUser = userId
	h.Broadcast(&e)
}

// Broadcast sends an event to all connected clients but the files-only ones
func (h *Hub) Broadcast(event *Event) {
	select {
	case h.broadcast <- event:
	default:
		// Broadcast channel is full, drop the event
	}
}

// CloseSession drops every SSE stream of a session without the logout
// signal: the clients' send channels close, their streams end, and the
// browsers reconnect as the session's current user. Fast user switching
// uses this — the session stays valid, only the identity it carries
// changed, so the clients must not receive auth:required (the client
// answers that by navigating to /logout, which would delete the
// just-switched session from any tab that lost the navigation race).
func (h *Hub) CloseSession(sessionId string) {
	h.mu.Lock()
	for client := range h.clients {
		if client.sessionId == sessionId {
			delete(h.clients, client)
			close(client.send)
		}
	}
	h.mu.Unlock()
}

// InvalidateSession sends an auth required event to all clients with a specific session
func (h *Hub) InvalidateSession(sessionId string) {
	event := &Event{
		Type: EventAuthRequired,
	}
	data, err := json.Marshal(event)
	if err != nil {
		return
	}
	h.mu.RLock()
	for client := range h.clients {
		if client.sessionId == sessionId {
			select {
			case client.send <- data:
			default:
			}
		}
	}
	h.mu.RUnlock()
}

// Shutdown closes all client connections and stops the hub
func (h *Hub) Shutdown() {
	if hubStarted {
		close(h.shutdown)
		hubStarted = false
	}
}
