package filestore

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"slices"
	"sort"
	"sync/atomic"
	"time"
)

// Content crosses between zones once for each zone, not once for each server:
// when a file's writer is in another zone, or can't be reached, a server first
// asks those of its own zone for the content. If none has it, one of them,
// chosen by the content's checksum so that all agree without a message,
// fetches it across, and the others wait and take it from there.
//
// Nothing depends on the choice being agreed or on the chosen server working:
// a server says content is on its way only while it is seen to come, or while
// others it fetches before it do, and the rest fetch across too once nobody
// says so. With every server in one zone none of this happens.

// What a server answers in a batch in place of the size of content it does
// not send. Servers that know only the first take any negative as that.
const (
	replyNotHeld = -1
	replyLarge   = -2 // held, but larger than a batch carries
	replyComing  = -3 // being fetched from another zone at this moment
	replyDue     = -4 // this server is to fetch it, and is busy fetching others
)

// Variables so that tests needn't wait as long.
var (
	// zoneGrace is how long after the chosen server the next in line fetches
	// content across itself, when nobody says it is on its way: the chosen
	// server may not have heard of the file yet. The one after that waits as
	// long again, up to zoneGraceSteps times, so they don't all do it at once.
	zoneGrace      = 3 * time.Second
	zoneGraceSteps = 3

	// zoneDueWait is how long a server waits for small content another is
	// busy before fetching. It is cheap to fetch twice, and shouldn't sit
	// behind large files; those are waited for as long as content comes.
	zoneDueWait = 30 * time.Second

	// zoneStall is how long nothing may come from another zone before a
	// server no longer tells others to wait.
	zoneStall = 30 * time.Second

	// zonePollMin and zonePollMax are how long content waits before it is
	// asked for again, doubling from one to the other. Content that is being
	// fetched is asked for at least every zonePollComing.
	zonePollMin    = 250 * time.Millisecond
	zonePollMax    = 30 * time.Second
	zonePollComing = 2 * time.Second

	// zoneQuiet is how long a server of the zone may say nothing before the
	// next is asked, and zoneReaderAsk how long asking may take in all when a
	// reader is waiting. One that says nothing isn't asked again for
	// zoneSilentFor.
	zoneQuiet     = 3 * time.Second
	zoneReaderAsk = time.Second
	zoneSilentFor = 30 * time.Second

	// zoneFailedFor is how long after failing to fetch or store content a
	// server doesn't tell others to wait for it, though it may be trying again.
	// It is longer than zonePollMax, so those waiting get to hear of it.
	zoneFailedFor = time.Minute

	// zoneWake is how often content waiting is looked over.
	zoneWake = 100 * time.Millisecond
)

// zoneView is the other file servers that are alive, by whether they are in
// this server's zone.
type zoneView struct {
	self string
	zone []string
	away []string
}

func (f *fetcher) view(repl Replicator) zoneView {
	v := zoneView{self: f.s.nodeId}
	for _, n := range repl.FileNodes() {
		if repl.SameZone(n) {
			v.zone = append(v.zone, n)
		} else {
			v.away = append(v.away, n)
		}
	}
	return v
}

// far reports whether content written by source may have to come from another
// zone, as its writer isn't one of the other servers of this one.
func (v zoneView) far(source string) bool {
	return len(v.away) > 0 && !slices.Contains(v.zone, source)
}

// order returns the servers of this zone, this one included, in the order
// they are to fetch the content of sha from another (rendezvous hashing).
func (v zoneView) order(sha string) []string {
	nodes := append([]string{v.self}, v.zone...)
	score := make(map[string]uint64, len(nodes))
	for _, n := range nodes {
		sum := sha256.Sum256([]byte(n + sha))
		score[n] = binary.BigEndian.Uint64(sum[:])
	}
	sort.Slice(nodes, func(a, b int) bool {
		if score[nodes[a]] != score[nodes[b]] {
			return score[nodes[a]] > score[nodes[b]]
		}
		return nodes[a] < nodes[b]
	})
	return nodes
}

// askZone asks the servers of this zone for the content of jobs, finishing
// those that get it and setting aside those to wait for. It returns the ones
// to fetch now: from another zone, or from j.holder when that is set.
func (f *fetcher) askZone(repl Replicator, v zoneView, jobs []*fetchJob) []*fetchJob {
	ctx := f.ctx
	if len(jobs) == 1 && f.hasReader(jobs[0]) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, zoneReaderAsk)
		defer cancel()
	}

	f.mu.Lock()
	for _, j := range jobs {
		j.crossing = nil
		j.asking = true
	}
	f.mu.Unlock()

	var ready []*fetchJob
	order := make(map[*fetchJob][]string, len(jobs))
	for _, j := range jobs {
		if j.asked.IsZero() {
			j.asked = time.Now()
			j.alone = j.asked
		}
		j.holder = ""
		order[j] = v.order(j.sha)
	}

	coming := map[*fetchJob]time.Duration{} // some server says it is getting it: how long to wait at most
	open := jobs
	for i := 0; i <= len(v.zone) && len(open) > 0; i++ {
		var next []*fetchJob
		byNode := make(map[string][]*fetchJob)
		for _, j := range open {
			if n := order[j][i]; n != v.self && !f.isSilent(n) {
				byNode[n] = append(byNode[n], j)
			} else {
				next = append(next, j)
			}
		}
		for n, group := range byNode {
			rest, err := f.fetchBatch(ctx, repl, n, group, zoneQuiet)
			if err != nil {
				f.s.logger.Debug("asking a server of this zone for content failed", "node", n, "error", err)
			}
			for _, j := range rest {
				if j.reply == replyLarge {
					j.holder = n
					ready = append(ready, j)
					continue
				}
				// The rest are asked all the same: one may have it already.
				if j.onItsWay(order[j][0] == v.self) {
					if j.reply == replyComing {
						coming[j] = zonePollComing
					} else if coming[j] == 0 {
						coming[j] = zonePollMax
					}
				}
				next = append(next, j)
			}
		}
		open = next
	}

	// A job a reader didn't wait for is the reader's now.
	f.mu.Lock()
	for _, j := range jobs {
		j.asking = false
	}
	taken := func(j *fetchJob) bool { return f.inflight[j.sha] != j }
	ready = slices.DeleteFunc(ready, taken)
	open = slices.DeleteFunc(slices.Clone(open), taken)
	f.mu.Unlock()

	// Nobody has these. Once parked a job is no longer this goroutine's.
	for _, j := range open {
		most, promised := coming[j]
		if j.promised && !promised {
			// The wait for the server that was to get it came to nothing.
			j.alone = time.Now()
			j.delay = 0
		}
		j.promised = promised
		wait := promised
		if !promised {
			turn := slices.Index(order[j], v.self)
			at := j.alone.Add(time.Duration(min(turn, zoneGraceSteps)) * zoneGrace)
			most = time.Until(at)
			wait = most > 0
		}
		if wait && f.park(j, most) {
			continue
		}
		f.setCrossing(j)
		ready = append(ready, j)
	}
	return ready
}

// onItsWay reports whether to wait for the server that gave the last answer
// about j to get its content. The chosen server waits only for one already
// fetching it: were two each to take themselves for the chosen one, they would
// otherwise wait for each other.
func (j *fetchJob) onItsWay(chosen bool) bool {
	if j.reply == replyDue {
		return !chosen && (j.size > inlineMax || time.Since(j.asked) < zoneDueWait)
	}
	return j.reply == replyComing
}

// standing is what to tell another server about content not held here.
func (f *fetcher) standing(v zoneView, sha string) int64 {
	if len(v.away) == 0 {
		return replyNotHeld
	}
	f.mu.Lock()
	var crossing *atomic.Int64
	if j := f.inflight[sha]; j != nil {
		crossing = j.crossing
	}
	at, failed := f.failed[sha]
	f.mu.Unlock()
	if failed && time.Since(at) < zoneFailedFor {
		return replyNotHeld
	}
	if crossing != nil && moving(crossing) {
		return replyComing
	}
	f.s.missingMu.Lock()
	o := f.s.missing[sha]
	f.s.missingMu.Unlock()
	if o != nil && moving(&f.came) && v.far(o.SourceNode) && v.order(sha)[0] == v.self {
		f.promise(o)
		return replyDue
	}
	return replyNotHeld
}

// promise makes sure that content others are told to wait for has a job. The
// maintenance sweeps make one too, but drop it while the queue is full, which
// a parked job never waits on.
func (f *fetcher) promise(o *Object) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inflight[o.SHA256] == nil {
		j := &fetchJob{sha: o.SHA256, size: o.Size, source: o.SourceNode, done: make(chan struct{})}
		f.inflight[j.sha] = j
		f.parked[j] = struct{}{}
	}
}

// moving reports whether a time content last came at is recent.
func moving(at *atomic.Int64) bool {
	return time.Since(time.Unix(0, at.Load())) < zoneStall
}

// park sets a job aside to be tried again, each time after longer, but after
// most at the latest. It holds no worker meanwhile, and stays the one
// fetch of its content. It reports false if a reader wants the content, which
// is not to wait.
func (f *fetcher) park(j *fetchJob, most time.Duration) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if j.reader {
		return false
	}
	j.delay = min(max(j.delay*2, zonePollMin), zonePollMax)
	j.wake = time.Now().Add(min(j.delay, most))
	j.running = false
	f.parked[j] = struct{}{}
	return true
}

// waker queues parked jobs again as they fall due.
func (f *fetcher) waker() {
	defer f.wg.Done()
	ticker := time.NewTicker(zoneWake)
	defer ticker.Stop()
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-ticker.C:
		}
		f.wakeParked(time.Now())
	}
}

func (f *fetcher) wakeParked(now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for sha, at := range f.failed {
		if now.Sub(at) >= zoneFailedFor {
			delete(f.failed, sha)
		}
	}
	for j := range f.parked {
		if j.wake.After(now) {
			continue
		}
		select {
		case f.woken <- j:
			delete(f.parked, j)
		default:
			return // full: next time
		}
	}
}

func (f *fetcher) hasReader(j *fetchJob) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return j.reader
}

// setCrossing notes that jobs are now being fetched from another zone, together.
func (f *fetcher) setCrossing(jobs ...*fetchJob) {
	at := new(atomic.Int64)
	at.Store(time.Now().UnixNano())
	f.mu.Lock()
	for _, j := range jobs {
		j.crossing = at
	}
	f.mu.Unlock()
}

// isSilent reports whether a server lately left this one waiting.
func (f *fetcher) isSilent(node string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	at, ok := f.silent[node]
	return ok && time.Since(at) < zoneSilentFor
}

func (f *fetcher) setSilent(node string, silent bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if silent {
		f.silent[node] = time.Now()
	} else {
		delete(f.silent, node)
	}
}

// crossed logs content that came from another zone.
func (f *fetcher) crossed(j *fetchJob, node string) {
	f.s.logger.Debug("content fetched from another zone", "sha", j.sha, "node", node)
}

// crossingReader notes when content comes from another zone.
type crossingReader struct {
	io.ReadCloser
	f  *fetcher
	at *atomic.Int64 // the jobs' crossing
}

func (r *crossingReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		now := time.Now().UnixNano()
		r.at.Store(now)
		r.f.came.Store(now)
	}
	return n, err
}
