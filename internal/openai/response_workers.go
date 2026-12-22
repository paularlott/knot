package openai

import (
	"context"
	"errors"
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
	recovered  chan *model.Response // unbuffered: recovery waits for a free worker, and leaves the queue to requests
	incomplete []*model.Response    // what recovery is to process, as found at start-up
	ctx        context.Context
	cancel     context.CancelFunc
	cancelReqs map[string]context.CancelFunc
	cancelMux  sync.Mutex
	wg         sync.WaitGroup
	gossipFunc GossipCallback
}

// storedMux makes a change to a stored response that depends on what is
// stored atomic within this process: saveUnlessEnded's by whatever processes
// the response, those of the delete and cancel handlers, and the merge of what
// other nodes send.
var storedMux sync.Mutex

// LockStored takes storedMux and returns its release, which may be called
// more than once. Don't hold it over a model call or a network send.
func LockStored() (unlock func()) {
	storedMux.Lock()
	return sync.OnceFunc(storedMux.Unlock)
}

// saveUnlessEnded saves response as its processing has it, unless the stored
// one has been deleted or cancelled meanwhile: that is final, so then it saves
// nothing and reports ended. A stored response that can't be read, or is gone,
// is an error, and nothing is saved.
func saveUnlessEnded(response *model.Response) (ended bool, err error) {
	defer LockStored()()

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
		recovered:  make(chan *model.Response),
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

// Enqueue adds a response to the processing queue, in the background when that
// is full, so the request that created it needn't wait. Without a pool, or with one
// that has stopped, the response stays as stored, for recovery at the next start.
func (p *ResponseWorkerPool) Enqueue(response *model.Response) {
	if p == nil {
		return
	}
	select {
	case p.queue <- response:
		log.Debug("Response enqueued for processing", "id", response.Id)
	default:
		log.Debug("Response queue full, waiting for room", "id", response.Id)
		go func() {
			select {
			case p.queue <- response:
			case <-p.ctx.Done():
			}
		}()
	}
}

// recoverIncomplete hands the incomplete responses found at start-up to the workers, as
// they become free, until the pool stops.
func (p *ResponseWorkerPool) recoverIncomplete() {
	for _, response := range p.incomplete {
		log.Info("Recovering incomplete response", "id", response.Id, "status", response.Status)
		select {
		case p.recovered <- response:
		case <-p.ctx.Done():
			return
		}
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
		var response *model.Response
		select {
		case <-p.ctx.Done():
			return
		case response = <-p.queue:
		case response = <-p.recovered:
		}
		if p.ctx.Err() != nil {
			return // stopped: what is queued stays pending for recovery
		}

		log.Debug("Worker processing response", "worker", id, "id", response.Id)

		// Check if already deleted, cancelled, or finished by another node
		db := database.GetInstance()
		current, err := db.GetResponse(response.Id)
		if err != nil || current.IsDeleted || !incomplete(current) {
			continue
		}

		// Process the stored response, not the queued one, which its
		// creator may still be reading
		p.processResponse(current)
	}
}

// processResponse processes a single response
func (p *ResponseWorkerPool) processResponse(response *model.Response) {
	// Create cancelable context for this response
	reqCtx, done := p.track(p.ctx, response.Id)
	defer done()

	// Update status to in_progress, and make it this node's to recover
	response.Status = model.StatusInProgress
	if nodeId := localNodeId(); nodeId != "" {
		response.SetNodeId(nodeId)
	}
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

	// Interrupted by the pool stopping: it stays in progress for recovery at
	// the next start
	if p.ctx.Err() != nil && errors.Is(err, context.Canceled) {
		log.Info("Response interrupted by shutdown", "id", response.Id)
		return
	}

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
