package agent_service_api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/log"
)

type eventRequest struct {
	Type    string                 `json:"type" msgpack:"type"`
	Payload map[string]interface{} `json:"payload" msgpack:"payload"`
}

func handleEvent(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	var req eventRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	if req.Type == "" {
		http.Error(w, "type is required", http.StatusBadRequest)
		return
	}

	eventId, err := uuid.NewV7()
	if err != nil {
		http.Error(w, "failed to generate event id", http.StatusInternalServerError)
		return
	}

	payloadBytes, err := encodeEventPayload(req.Payload)
	if err != nil {
		http.Error(w, "invalid payload", http.StatusBadRequest)
		return
	}

	event := &msg.Event{
		EventId:   eventId.String(),
		EventType: req.Type,
		Payload:   payloadBytes,
	}

	// Re-encoding can make the payload larger than the body it came in
	// (numbers written out in full, invalid UTF-8 replaced), so check the
	// event against the server's limit here rather than have the server
	// refuse it.
	if size, err := msg.EventSize(event); err != nil || size > msg.MaxEventMessageSize {
		http.Error(w, fmt.Sprintf("the event is too large, the limit is %d bytes", msg.MaxEventMessageSize), http.StatusRequestEntityTooLarge)
		return
	}

	if agentClient == nil {
		log.Warn("agent client not initialized, event dropped")
		http.Error(w, "agent client not available", http.StatusServiceUnavailable)
		return
	}
	writeEventOutcome(w, agentClient.ReportEvent(event))
}

// writeEventOutcome answers with the delivery outcome; a server's refusal (a
// restricted space without restrictions events: true) is passed on.
func writeEventOutcome(w http.ResponseWriter, err error) {
	var refused *msg.ServerRefusal
	switch {
	case err == nil:
		w.WriteHeader(http.StatusAccepted)
	case errors.As(err, &refused):
		http.Error(w, refused.Message, http.StatusForbidden)
	default:
		log.Error("failed to deliver event to any server", "error", err)
		http.Error(w, "failed to deliver event: "+err.Error(), http.StatusBadGateway)
	}
}

// encodeEventPayload encodes an event's payload as JSON without escaping
// &, < and > (json.Marshal writes each as a six byte \u escape, so a payload
// of them would grow six times over).
func encodeEventPayload(payload map[string]interface{}) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
