package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/toolsurface"
	"github.com/paularlott/knot/internal/util/rest"
	"github.com/paularlott/knot/internal/util/validate"
	mcpopenai "github.com/paularlott/mcp/ai/openai"
)

const (
	// DefaultResponseWorkerPoolSize is the default size of the response worker pool
	DefaultResponseWorkerPoolSize = 10
	// DefaultResponseTTL is the default TTL for responses
	DefaultResponseTTL = 30 * 24 * time.Hour // 30 days
)

var (
	// globalResponseWorkerPool holds nil before start-up and once shut down;
	// the pool's Enqueue, Cancel and track work on a nil pool.
	globalResponseWorkerPool atomic.Pointer[ResponseWorkerPool]
	globalGossipFunc         GossipCallback
)

// InitResponseWorker initializes the global response worker pool
func InitResponseWorker(client AIClient, poolSize int, gossipFunc GossipCallback) {
	if globalResponseWorkerPool.Load() != nil {
		return
	}
	globalGossipFunc = gossipFunc
	pool := NewResponseWorkerPool(client, poolSize, gossipFunc)
	// Found now, before any request, as those that requests create meanwhile
	// are not for recovery.
	pool.incomplete = incompleteResponses()
	globalResponseWorkerPool.Store(pool)
	pool.Start()
}

// RecoverResponses processes the responses this node left incomplete when it
// last stopped. Call it once the cluster has started, as it gossips them.
func RecoverResponses() {
	if pool := globalResponseWorkerPool.Load(); pool != nil {
		go pool.recoverIncomplete()
	}
}

// ShutdownResponseWorker gracefully shuts down the response worker pool
func ShutdownResponseWorker() {
	if pool := globalResponseWorkerPool.Swap(nil); pool != nil {
		pool.Stop()
	}
}

// StopResponse stops any work here on a response that another node has deleted
// or cancelled. Call it after storing that, without the lock of LockStored.
func StopResponse(responseId string) {
	globalResponseWorkerPool.Load().Cancel(responseId)
}

// localNodeId returns this node's id, or empty if it can't be read.
func localNodeId() string {
	nodeId, err := database.GetInstance().GetCfgValue("node_id")
	if err != nil || nodeId == nil {
		log.Error("Failed to get the node id for responses", "error", err)
		return ""
	}
	return nodeId.Value
}

// incomplete reports whether a response is still to be processed to its end.
func incomplete(response *model.Response) bool {
	return response.Status == model.StatusPending || response.Status == model.StatusInProgress
}

// incompleteResponses finds the responses to recover: the database also holds
// other nodes', which those nodes process. One without a node was stored by an
// older version, and may be this node's.
func incompleteResponses() []*model.Response {
	db := database.GetInstance()

	// Get in_progress and pending responses
	inProgressResponses, err := db.GetResponsesByStatus(model.StatusInProgress)
	if err != nil {
		log.WithError(err).Error("Failed to get in_progress responses for recovery")
		return nil
	}

	pendingResponses, err := db.GetResponsesByStatus(model.StatusPending)
	if err != nil {
		log.WithError(err).Error("Failed to get pending responses for recovery")
		return nil
	}

	nodeId := localNodeId()
	now := time.Now().UTC()
	all := append(inProgressResponses, pendingResponses...)
	return slices.DeleteFunc(all, func(r *model.Response) bool {
		return r.IsDeleted ||
			(r.NodeId() != "" && r.NodeId() != nodeId) ||
			(r.ExpiresAt != nil && !r.ExpiresAt.After(now))
	})
}

// Handles POST /v1/responses
func (s *Service) HandleCreateResponse(w http.ResponseWriter, r *http.Request) {
	// Tools run here with no one to ask: no approval, even one inherited
	// from an in-process caller, may reach them.
	var ctx context.Context = toolsurface.Strip(r.Context())

	var req CreateResponseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		log.WithError(err).Error("OpenAI: Failed to decode response request")
		rest.WriteResponse(http.StatusBadRequest, w, r, map[string]string{
			"error": "Invalid request body",
		})
		return
	}

	// Get user from context
	userI := ctx.Value("user")
	if userI == nil {
		rest.WriteResponse(http.StatusUnauthorized, w, r, map[string]string{
			"error": "Unauthorized",
		})
		return
	}
	user := userI.(*model.User)

	// Always use the system-configured model, ignoring any client-provided model
	req.Model = s.model

	// Create response object
	response := model.NewResponse(user.Id, "", DefaultResponseTTL)
	response.Status = model.StatusPending

	// Store the request
	if err := response.SetRequest(req); err != nil {
		log.WithError(err).Error("OpenAI: Failed to store request")
		rest.WriteResponse(http.StatusInternalServerError, w, r, map[string]string{
			"error": "Failed to store request",
		})
		return
	}
	response.SetNodeId(localNodeId())

	// Save to database
	db := database.GetInstance()
	if err := db.SaveResponse(response); err != nil {
		log.WithError(err).Error("OpenAI: Failed to save response")
		rest.WriteResponse(http.StatusInternalServerError, w, r, map[string]string{
			"error": "Failed to save response",
		})
		return
	}

	// Check if background processing is requested (default is false = synchronous)
	background := req.Background

	if background {
		// Asynchronous: gossip, enqueue, and return immediately with pending status
		if globalGossipFunc != nil {
			globalGossipFunc(response)
		}
		globalResponseWorkerPool.Load().Enqueue(response)

		rest.WriteResponse(http.StatusAccepted, w, r, ResponseObject{
			ID:        response.Id,
			Object:    "response",
			Status:    string(response.Status),
			CreatedAt: response.CreatedAt.Unix(),
			Output:    []interface{}{}, // Always initialize as empty array for N8N compatibility
			Tools:     []Tool{},        // Always initialize as empty array
		})
		return
	}

	// Synchronous: process directly in this HTTP handler (bypass queue)
	log.Info("Processing response synchronously", "id", response.Id)

	// Note: Response processing uses whatever tools are in the context from middleware

	// Update status to in_progress
	ctx, done := globalResponseWorkerPool.Load().track(ctx, response.Id)
	defer done()
	response.Status = model.StatusInProgress
	if ended, err := saveUnlessEnded(response); err != nil {
		log.WithError(err).Error("Failed to update response status to in_progress", "id", response.Id)
		rest.WriteResponse(http.StatusInternalServerError, w, r, map[string]string{
			"error": "Failed to update response status",
		})
		return
	} else if ended {
		s.writeEndedResponse(w, r, response.Id)
		return
	}

	// Gossip the in_progress status
	if globalGossipFunc != nil {
		globalGossipFunc(response)
	}

	// Process the response directly
	processor := &responseProcessor{client: s.client}
	result, err := processor.Process(ctx, response)

	// Update response with result
	if err != nil {
		response.Status = model.StatusFailed
		response.Error = err.Error()
		log.WithError(err).Error("Response processing failed", "id", response.Id)
	} else {
		response.Status = model.StatusCompleted
		if err := response.SetResponse(result); err != nil {
			log.WithError(err).Error("Failed to store response result", "id", response.Id)
		}
	}

	if ended, saveErr := saveUnlessEnded(response); saveErr != nil {
		log.WithError(saveErr).Error("Failed to save final response status", "id", response.Id)
	} else if ended {
		s.writeEndedResponse(w, r, response.Id)
		return
	} else if globalGossipFunc != nil {
		// Gossip the final result
		globalGossipFunc(response)
	}

	// Return the completed response
	responseObj := s.convertToResponseObject(response)
	rest.WriteResponse(http.StatusOK, w, r, responseObj)
}

// writeEndedResponse answers a synchronous create whose response was deleted
// or cancelled meanwhile as a get of it now would be: not found once deleted,
// else the cancelled response, without a result.
func (s *Service) writeEndedResponse(w http.ResponseWriter, r *http.Request, responseId string) {
	response, err := database.GetInstance().GetResponse(responseId)
	if err != nil || !ownResponse(r, response) {
		rest.WriteResponse(http.StatusNotFound, w, r, map[string]string{
			"error": "Response not found",
		})
		return
	}
	rest.WriteResponse(http.StatusOK, w, r, s.convertToResponseObject(response))
}

// ownResponse reports whether response belongs to the caller: a stored
// response is only ever its creator's, until it is deleted.
func ownResponse(r *http.Request, response *model.Response) bool {
	user, _ := r.Context().Value("user").(*model.User)
	return response != nil && !response.IsDeleted && user != nil && response.UserId == user.Id
}

// Handles GET /v1/responses/{response_id}
func (s *Service) HandleGetResponse(w http.ResponseWriter, r *http.Request) {
	responseId := r.PathValue("response_id")
	if !validate.UUID(responseId) {
		rest.WriteResponse(http.StatusBadRequest, w, r, map[string]string{
			"error": "Invalid response ID",
		})
		return
	}

	db := database.GetInstance()
	response, err := db.GetResponse(responseId)
	if err != nil || !ownResponse(r, response) {
		rest.WriteResponse(http.StatusNotFound, w, r, map[string]string{
			"error": "Response not found",
		})
		return
	}

	// Convert to ResponseObject format
	responseObj := s.convertToResponseObject(response)
	rest.WriteResponse(http.StatusOK, w, r, responseObj)
}

// Handles DELETE /v1/responses/{response_id}
func (s *Service) HandleDeleteResponse(w http.ResponseWriter, r *http.Request) {
	responseId := r.PathValue("response_id")
	if !validate.UUID(responseId) {
		rest.WriteResponse(http.StatusBadRequest, w, r, map[string]string{
			"error": "Invalid response ID",
		})
		return
	}

	db := database.GetInstance()
	unlock := LockStored()
	defer unlock()
	response, err := db.GetResponse(responseId)
	if err != nil || !ownResponse(r, response) {
		rest.WriteResponse(http.StatusNotFound, w, r, map[string]string{
			"error": "Response not found",
		})
		return
	}

	// Soft delete with 7-day grace period before final deletion
	response.IsDeleted = true
	response.UpdatedAt = hlc.Now()
	// Set ExpiresAt to 7 days from now for grace period
	gracePeriod := 7 * 24 * time.Hour
	expiresAt := time.Now().UTC().Add(gracePeriod)
	response.ExpiresAt = &expiresAt

	if err := db.SaveResponse(response); err != nil {
		log.WithError(err).Error("OpenAI: Failed to delete response")
		rest.WriteResponse(http.StatusInternalServerError, w, r, map[string]string{
			"error": "Failed to delete response",
		})
		return
	}

	unlock()

	// Stop the work on it
	globalResponseWorkerPool.Load().Cancel(responseId)

	// Gossip the deletion
	if globalGossipFunc != nil {
		globalGossipFunc(response)
	}

	// Per the Responses API spec, delete returns 200 with {id, object, deleted}.
	rest.WriteResponse(mcpopenai.DeleteStatusCode, w, r, mcpopenai.NewResponseDeleted(responseId))
}

// Handles POST /v1/responses/{response_id}/cancel
func (s *Service) HandleCancelResponse(w http.ResponseWriter, r *http.Request) {
	responseId := r.PathValue("response_id")
	if !validate.UUID(responseId) {
		rest.WriteResponse(http.StatusBadRequest, w, r, map[string]string{
			"error": "Invalid response ID",
		})
		return
	}

	db := database.GetInstance()
	unlock := LockStored()
	defer unlock()
	response, err := db.GetResponse(responseId)
	if err != nil || !ownResponse(r, response) {
		rest.WriteResponse(http.StatusNotFound, w, r, map[string]string{
			"error": "Response not found",
		})
		return
	}

	// Can only cancel pending or in_progress responses
	if response.Status != model.StatusPending && response.Status != model.StatusInProgress {
		rest.WriteResponse(http.StatusBadRequest, w, r, map[string]string{
			"error": fmt.Sprintf("Cannot cancel response with status %s", response.Status),
		})
		return
	}

	// Update status to cancelled
	response.Status = model.StatusCancelled
	response.UpdatedAt = hlc.Now()
	if err := db.SaveResponse(response); err != nil {
		log.WithError(err).Error("OpenAI: Failed to cancel response")
		rest.WriteResponse(http.StatusInternalServerError, w, r, map[string]string{
			"error": "Failed to cancel response",
		})
		return
	}

	unlock()

	// Stop the work on it
	globalResponseWorkerPool.Load().Cancel(responseId)

	// Gossip the cancellation
	if globalGossipFunc != nil {
		globalGossipFunc(response)
	}

	// Return the updated response
	responseObj := s.convertToResponseObject(response)
	rest.WriteResponse(http.StatusOK, w, r, responseObj)
}

// convertToResponseObject converts a database Response to OpenAI ResponseObject format
func (s *Service) convertToResponseObject(response *model.Response) ResponseObject {
	obj := ResponseObject{
		ID:        response.Id,
		Object:    "response",
		CreatedAt: response.CreatedAt.Unix(),
		Status:    string(response.Status),
		Output:    []interface{}{}, // Always initialize as empty array for N8N compatibility
		Tools:     []Tool{},        // Always initialize as empty array
	}

	// Add error if failed
	if response.Status == model.StatusFailed && response.Error != "" {
		obj.Error = &ResponseError{
			APIError: &APIError{
				Message: response.Error,
			},
		}
	}

	// Add request data
	var req CreateResponseRequest
	if err := response.GetRequest(&req); err == nil {
		obj.Model = req.Model
		obj.PreviousResponseID = req.PreviousResponseID
		if len(req.Tools) > 0 {
			obj.Tools = req.Tools
		}
		obj.Metadata = req.Metadata
		// Add other fields as needed
	}

	// Add response data if completed
	if response.Status == model.StatusCompleted {
		var respData struct {
			Output []interface{} `json:"output" msgpack:"output"`
			Usage  *Usage        `json:"usage" msgpack:"usage"`
		}
		if err := response.GetResponse(&respData); err == nil {
			// Extract output, usage, etc.
			if respData.Output != nil {
				obj.Output = respData.Output
			}
			if usage := respData.Usage; usage != nil {
				// Convert Usage to ResponseUsage
				obj.Usage = &ResponseUsage{
					InputTokens:  usage.PromptTokens,
					OutputTokens: usage.CompletionTokens,
					TotalTokens:  usage.TotalTokens,
				}
				if d := usage.PromptTokensDetails; d != nil {
					obj.Usage.InputTokensDetails = &mcpopenai.ResponseInputTokensDetails{CachedTokens: d.CachedTokens}
				}
				if d := usage.CompletionTokensDetails; d != nil {
					obj.Usage.OutputTokensDetails = &mcpopenai.ResponseOutputTokensDetails{ReasoningTokens: d.ReasoningTokens}
				}
			}
		}
	}

	return obj
}
