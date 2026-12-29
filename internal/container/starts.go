package container

import (
	"context"
	"sync"

	"github.com/paularlott/gossip/hlc"
)

// starts has the start under way of each space on this server, by space ID. It
// stays there until what was asked for meanwhile is dealt with.
var (
	startsMux sync.Mutex
	starts    = map[string]*Start{}
)

// NewTicket gives a request to start, stop or restart a space its place in the
// order they are made in: one that comes too late to a newer one is dropped. It
// is a time, as the requests for a Nomad space may be made on several servers.
func NewTicket() uint64 {
	return uint64(hlc.Now())
}

// Start is a space's start, which a stop gives up while the image is fetched.
// Once the container or VM is being made the start runs its course, and what
// it made is stopped as ever. Of what is asked for during a start only the
// last is done, once it has ended.
type Start struct {
	spaceId string
	ticket  uint64
	given   chan struct{} // closed once the start is to be given up
	over    chan struct{} // closed once it has ended
	done    chan struct{} // closed once nothing waits for that any more

	// Under startsMux:
	toGiveUp bool
	gaveUp   bool
	ended    bool
	deleting bool
	request  *startRequest
}

// startRequest is a stop or restart asked for during a start.
type startRequest struct {
	ticket  uint64
	restart bool
	act     func(next *Start, gaveUp bool)
}

func newStart(spaceId string, ticket uint64) *Start {
	s := &Start{spaceId: spaceId, ticket: ticket, given: make(chan struct{}), over: make(chan struct{}), done: make(chan struct{})}
	starts[spaceId] = s
	return s
}

// Ticket returns that of the request the start is for.
func (s *Start) Ticket() uint64 { return s.ticket }

func (s *Start) giveUp() {
	if !s.toGiveUp {
		s.toGiveUp = true
		close(s.given)
	}
}

// BeginStart records that a space is being started. End must be called. What
// was asked for as the start before ended is done first; one that is somehow
// still under way is given up, and what was asked for during it is forgotten.
func BeginStart(spaceId string) *Start {
	return BeginStartFor(spaceId, NewTicket())
}

// BeginStartFor is BeginStart for the request with ticket. It returns nil if the
// space is being started for a newer one.
func BeginStartFor(spaceId string, ticket uint64) *Start {
	startsMux.Lock()
	defer startsMux.Unlock()
	for {
		s := starts[spaceId]
		if s == nil {
			break
		}
		if !s.ended {
			if s.ticket > ticket {
				return nil
			}
			s.request = nil
			s.giveUp()
			break
		}
		startsMux.Unlock()
		<-s.done
		startsMux.Lock()
	}
	return newStart(spaceId, ticket)
}

// CurrentStart returns the start under way of a space, or a new one.
func CurrentStart(spaceId string) *Start {
	startsMux.Lock()
	defer startsMux.Unlock()
	if s := starts[spaceId]; s != nil {
		return s
	}
	return newStart(spaceId, NewTicket())
}

// FetchContext is ctx for fetching the image: it ends when the start is given up.
func (s *Start) FetchContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-s.given:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// GoOn reports whether to go on once the image is there. If not, whoever gave
// the start up records what becomes of the space, and the start must not.
func (s *Start) GoOn() bool {
	startsMux.Lock()
	defer startsMux.Unlock()
	s.gaveUp = s.toGiveUp
	return !s.gaveUp
}

// End records that the start has ended, whatever came of it, and has what was
// asked for last during it done.
func (s *Start) End() {
	startsMux.Lock()
	defer startsMux.Unlock()
	if s.ended {
		return
	}
	s.ended = true
	close(s.over)
	if s.request == nil {
		s.finish()
		return
	}
	go s.doRequests()
}

// finish is called with startsMux held.
func (s *Start) finish() {
	if starts[s.spaceId] == s {
		delete(starts, s.spaceId)
	}
	close(s.done)
}

func (s *Start) doRequests() {
	for {
		startsMux.Lock()
		request := s.request
		s.request = nil
		if request == nil {
			s.finish()
			startsMux.Unlock()
			return
		}
		if request.restart && s.gaveUp {
			// In place at once, so that what is asked for next is of this start
			s.finish()
			next := newStart(s.spaceId, request.ticket)
			startsMux.Unlock()
			request.act(next, true)
			return
		}
		if !s.gaveUp {
			// An ordinary stop or restart from here on
			s.finish()
			startsMux.Unlock()
			request.act(nil, false)
			return
		}
		startsMux.Unlock()
		request.act(nil, true)
	}
}

// AfterStart gives up the start under way of a space, and has act called once
// it has ended, instead of what was asked for before. It reports false, and act
// isn't called, if the space isn't being started. gaveUp says that the start
// made nothing and left the space's record as it was; a restart then gets next,
// already begun, for the start it makes. A request older than the start, or than
// the last one, is dropped.
func AfterStart(spaceId string, ticket uint64, restart bool, act func(next *Start, gaveUp bool)) bool {
	startsMux.Lock()
	defer startsMux.Unlock()
	s := starts[spaceId]
	if s == nil {
		return false
	}
	if !s.deleting && ticket > s.ticket && (s.request == nil || ticket > s.request.ticket) {
		s.request = &startRequest{ticket: ticket, restart: restart, act: act}
		s.giveUp()
	}
	return true
}

// WaitStart waits for the start under way of a space, if any, to end. It is for
// one that is recorded as running already, and so as good as ended.
func WaitStart(spaceId string) {
	startsMux.Lock()
	s := starts[spaceId]
	startsMux.Unlock()
	if s != nil {
		<-s.over
	}
}

// GiveUpStart gives up the start under way of a space that is deleted, if any,
// with what was asked for during it, and waits for it to end. It reports
// whether there was one, and whether it was given up before it made anything.
func GiveUpStart(spaceId string) (underWay, gaveUp bool) {
	startsMux.Lock()
	s := starts[spaceId]
	if s != nil {
		s.deleting, s.request = true, nil
		s.giveUp()
	}
	startsMux.Unlock()
	if s == nil {
		return false, false
	}
	<-s.done
	return true, s.gaveUp
}
