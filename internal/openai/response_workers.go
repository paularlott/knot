package openai

import (
	"context"
	"sync"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
)

// GossipCallback is a function type for gossiping response updates
type GossipCallback func(response *model.Response)

// ResponseWorkerPool handles async response processing
type ResponseWorkerPool struct {
	client     AIClient
	queue      chan *model.Response
	ctx        context.Context
	cancel     context.CancelFunc
	cancelReqs map[string]context.CancelFunc
	cancelMux  sync.Mutex
	wg         sync.WaitGroup
	gossipFunc GossipCallback
}

// storedMux makes a change to a stored response that depends on what is
// stored atomic within this process: saveUnlessEnded's by whatever processes
// the response, and those of the delete and cancel handlers.
var storedMux sync.Mutex

// lockStored takes storedMux and returns its release, which may be called
// more than once.
func lockStored() (unlock func()) {
	storedMux.Lock()
	return sync.OnceFunc(storedMux.Unlock)
}

// saveUnlessEnded saves response as its processing has it, unless the stored
// one has been deleted or cancelled meanwhile: that is final, so then it saves
// nothing and reports ended. A stored response that can't be read, or is gone,
// is an error, and nothing is saved.
func saveUnlessEnded(response *model.Response) (ended bool, err error) {
	defer lockStored()()

	db := database.GetInstance()
	current, err := db.GetResponse(response.Id)
	if err != nil {
		return false, err
	}
	if current.IsDeleted || current.Status == model.StatusCancelled {
		return true, nil
	}
	response.UpdatedAt = hlc.Now()
	return false, db.SaveResponse(response)
}

// NewResponseWorkerPool creates a new response worker pool
func NewResponseWorkerPool(client AIClient, size int, gossipFunc GossipCallback) *ResponseWorkerPool {
	if size <= 0 {
		size = DefaultResponseWorkerPoolSize
	}

	ctx, cancel := context.WithCancel(context.Background())

	return &ResponseWorkerPool{
		client:     client,
		queue:      make(chan *model.Response, size*2), // Buffer for queued responses
		ctx:        ctx,
		cancel:     cancel,
		cancelReqs: make(map[string]context.CancelFunc),
		gossipFunc: gossipFunc,
	}
}

// Start starts the worker pool
func (p *ResponseWorkerPool) Start() {
	for i := 0; i < DefaultResponseWorkerPoolSize; i++ {
		p.wg.Add(1)
		go p.worker(i)
	}
	log.Info("Response worker pool started", "workers", DefaultResponseWorkerPoolSize)
}

// Stop stops the worker pool gracefully
func (p *ResponseWorkerPool) Stop() {
	log.Info("Stopping response worker pool...")
	// Cancel all in-flight requests. The queue stays open, as a handler may
	// still be adding to it.
	p.cancel()
	p.wg.Wait()
	log.Info("Response worker pool stopped")
}

// Enqueue adds a response to the processing queue. Without a pool, or with one
// that has stopped, the response stays as stored, for recovery at the next start.
func (p *ResponseWorkerPool) Enqueue(response *model.Response) {
	if p == nil {
		return
	}
	select {
	case p.queue <- response:
		log.Debug("Response enqueued for processing", "id", response.Id)
	default:
		log.Error("Response queue full, dropping response", "id", response.Id)
	}
}

// track returns a context for processing a response that Cancel can stop, and
// the function to call once the processing ends. Call it before saving the
// response as in progress: a delete or cancel is then either seen by that save
// or reaches the context. Without a pool there is nothing to stop it by.
func (p *ResponseWorkerPool) track(ctx context.Context, responseId string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	if p == nil {
		return ctx, cancel
	}
	p.cancelMux.Lock()
	p.cancelReqs[responseId] = cancel
	p.cancelMux.Unlock()
	return ctx, func() {
		p.cancelMux.Lock()
		delete(p.cancelReqs, responseId)
		p.cancelMux.Unlock()
		cancel()
	}
}

// Cancel cancels an in-progress response
func (p *ResponseWorkerPool) Cancel(responseId string) {
	if p == nil {
		return
	}
	p.cancelMux.Lock()
	defer p.cancelMux.Unlock()

	if cancel, ok := p.cancelReqs[responseId]; ok {
		cancel()
		delete(p.cancelReqs, responseId)
		log.Debug("Cancelled response", "id", responseId)
	}
}

// worker processes responses from the queue
func (p *ResponseWorkerPool) worker(id int) {
	defer p.wg.Done()

	for {
		select {
		case <-p.ctx.Done():
			return
		case response := <-p.queue:
			if p.ctx.Err() != nil {
				return // stopped: what is queued stays pending for recovery
			}

			log.Debug("Worker processing response", "worker", id, "id", response.Id)

			// Check if already deleted or cancelled
			db := database.GetInstance()
			current, err := db.GetResponse(response.Id)
			if err != nil || current.IsDeleted || current.Status == model.StatusCancelled {
				continue
			}

			// Process the stored response, not the queued one, which its
			// creator may still be reading
			p.processResponse(current)
		}
	}
}

// processResponse processes a single response
func (p *ResponseWorkerPool) processResponse(response *model.Response) {
	// Create cancelable context for this response
	reqCtx, done := p.track(p.ctx, response.Id)
	defer done()

	// Update status to in_progress
	response.Status = model.StatusInProgress
	if ended, err := saveUnlessEnded(response); err != nil {
		log.WithError(err).Error("Failed to update response status to in_progress", "id", response.Id)
		return
	} else if ended {
		return
	}

	// Gossip the status update
	if p.gossipFunc != nil {
		p.gossipFunc(response)
	}

	// Process the response
	processor := &responseProcessor{client: p.client}
	result, err := processor.Process(reqCtx, response)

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
		return
	} else if ended {
		log.Debug("Response deleted or cancelled while processing, result dropped", "id", response.Id)
		return
	}

	// Gossip the final result
	if p.gossipFunc != nil {
		p.gossipFunc(response)
	}

	log.Debug("Response processing complete", "id", response.Id, "status", response.Status)
}
