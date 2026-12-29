package filestore

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// fetchQueue is a variable so that tests can fill it.
var fetchQueue = 4096

const (
	fetchWorkers = 16

	// fetchAttempts is how many times in a row a fetch may fail against a
	// server without making progress; each attempt resumes where the last
	// one broke off.
	fetchAttempts = 3

	// fetchMaxResumes bounds how often one fetch may resume, so a peer that
	// keeps breaking off after a few bytes cannot hold a worker for ever.
	fetchMaxResumes = 1000
)

var errQueueFull = errors.New("fetch queue full")

type fetchJob struct {
	sha    string
	size   int64
	source string
	zone   string // the other zone that keeps it, for a reader
	done   chan struct{}
	err    error

	// Guarded by fetcher.mu. running is set while a goroutine works on the
	// job: until then a reader may take it over, wherever it is queued.
	running  bool
	reader   bool          // a reader is waiting
	asking   bool          // its zone is being asked for it (see zones.go)
	crossing *atomic.Int64 // set while fetched from another zone: when any last came, or it began
	wake     time.Time     // when to try a parked job again

	// Used only by whoever is running the job.
	reply    int64         // what the last server asked said, when it sent nothing
	holder   string        // a server of this zone that holds it, too large for a batch
	asked    time.Time     // when this zone was first asked
	alone    time.Time     // since when no server of this zone is known to be getting it
	promised bool          // the last time, one was
	delay    time.Duration // how long it was last parked for
}

// fetcher pulls content this server is missing from other servers, each
// blob streamed directly from one peer.
type fetcher struct {
	s     *Store
	queue chan *fetchJob

	mu       sync.Mutex
	inflight map[string]*fetchJob
	parked   map[*fetchJob]struct{} // in flight, waiting for another server of the zone
	woken    chan *fetchJob         // parked jobs whose time has come, apart from queue as that may stay full
	failed   map[string]time.Time   // content that could not be fetched or stored, and when
	silent   map[string]time.Time   // servers that left this one waiting, and when
	came     atomic.Int64           // when any content last came from another zone

	ctx    context.Context // cancelled when the store closes
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newFetcher(s *Store) *fetcher {
	ctx, cancel := context.WithCancel(context.Background())
	f := &fetcher{
		s:        s,
		queue:    make(chan *fetchJob, fetchQueue),
		inflight: make(map[string]*fetchJob),
		parked:   make(map[*fetchJob]struct{}),
		woken:    make(chan *fetchJob, fetchQueue),
		failed:   make(map[string]time.Time),
		silent:   make(map[string]time.Time),
		ctx:      ctx,
		cancel:   cancel,
	}
	for i := 0; i < fetchWorkers; i++ {
		f.wg.Add(1)
		go f.worker()
	}
	f.wg.Add(1)
	go f.waker()
	return f
}

func (f *fetcher) close() {
	f.cancel()
	f.wg.Wait()
}

// claim takes a job to run it, reporting false if it is running or has run.
func (f *fetcher) claim(j *fetchJob) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.claimLocked(j)
}

func (f *fetcher) claimLocked(j *fetchJob) bool {
	if j.running {
		return false
	}
	j.running = true
	delete(f.parked, j)
	return true
}

// job returns the in-flight job for sha, starting one if needed.
func (f *fetcher) job(sha string, size int64, source, zone string, block bool) *fetchJob {
	f.mu.Lock()
	if j := f.inflight[sha]; j != nil && !(block && j.asking && !j.reader) {
		if block {
			// Nor does a reader wait for a job that is only waiting itself.
			j.reader = true
			if f.claimLocked(j) {
				go f.run(j)
			}
		}
		f.mu.Unlock()
		return j
	}
	// A reader replaces a job whose zone is being asked, along with other
	// files, by servers that may be slow to answer.
	j := &fetchJob{sha: sha, size: size, source: source, zone: zone, done: make(chan struct{}), running: block, reader: block}
	f.inflight[sha] = j
	f.mu.Unlock()

	if block {
		// A reader is waiting; don't queue behind background work.
		go f.run(j)
		return j
	}

	select {
	case f.queue <- j:
	default:
		// Queue full: drop it, the maintenance sweep queues it again.
		if f.claim(j) {
			f.finish(j, errQueueFull)
		}
	}
	return j
}

// enqueue schedules a background fetch; it never blocks.
func (f *fetcher) enqueue(sha string, size int64, source string) {
	if f.s.replicator() == nil {
		return
	}
	f.job(sha, size, source, "", false)
}

// busy reports whether the queue is more than half full, so there is no need
// to feed it.
func (f *fetcher) busy() bool { return len(f.queue) > cap(f.queue)/2 }

// enqueueWait schedules a background fetch, waiting for room in the queue
// rather than dropping it; the caller is a background task that can wait.
func (f *fetcher) enqueueWait(sha string, size int64, source string) {
	if f.s.replicator() == nil {
		return
	}
	f.mu.Lock()
	if _, busy := f.inflight[sha]; busy {
		f.mu.Unlock()
		return
	}
	j := &fetchJob{sha: sha, size: size, source: source, done: make(chan struct{})}
	f.inflight[sha] = j
	f.mu.Unlock()

	select {
	case f.queue <- j:
	case <-f.ctx.Done():
		if f.claim(j) {
			f.finish(j, f.ctx.Err())
		}
	}
}

// known reports whether sha is already being fetched, or waiting to be.
func (f *fetcher) known(sha string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inflight[sha] != nil
}

// wait fetches sha, returning once it is stored locally. zone is the zone that
// keeps it, if it is another than this server's.
func (f *fetcher) wait(ctx context.Context, sha string, size int64, source, zone string) error {
	if f.s.replicator() == nil {
		return ErrUnavailable
	}
	j := f.job(sha, size, source, zone, true)
	select {
	case <-j.done:
		return j.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fetcher) worker() {
	defer f.wg.Done()
	for {
		var j *fetchJob
		select {
		case <-f.ctx.Done():
			return
		case j = <-f.queue:
		case j = <-f.woken:
		}
		if j.size > inlineMax {
			if f.claim(j) {
				f.run(j)
			}
			continue
		}

		// Small content is fetched many files to a connection: a
		// connection for each would be far slower, and a server catching
		// up on a large backlog would run out of ports.
		var batch []*fetchJob
		if f.claim(j) {
			batch = append(batch, j)
		}
		var large []*fetchJob
	collect:
		for len(batch) < fetchBatch {
			var k *fetchJob
			select {
			case k = <-f.queue:
			case k = <-f.woken:
			default:
				break collect
			}
			if k.size > inlineMax {
				large = append(large, k)
			} else if f.claim(k) {
				batch = append(batch, k)
			}
		}
		f.runBatch(batch)
		for _, k := range large {
			if f.claim(k) {
				f.run(k)
			}
		}
	}
}

// arrived finishes a job whose content is held by now, having come another
// way, or that waited and is no longer wanted.
func (f *fetcher) arrived(j *fetchJob) bool {
	if !f.s.holdsGood(j.sha) && (j.asked.IsZero() || f.hasReader(j) || f.s.settleMissing(j.sha)) {
		return false
	}
	f.s.settleMissing(j.sha)
	f.finish(j, nil)
	return true
}

// runBatch fetches small content, a server at a time. What a server did not
// send is fetched one at a time, which also tries the other servers.
func (f *fetcher) runBatch(jobs []*fetchJob) {
	repl := f.s.replicator()
	var v zoneView
	if repl != nil {
		v = f.view(repl)
	}
	var fallback, todo, far []*fetchJob
	for _, j := range jobs {
		switch {
		case f.arrived(j):
		case repl == nil:
			f.finish(j, ErrUnavailable)
		case v.far(j.source):
			far = append(far, j)
		default:
			todo = append(todo, j)
		}
	}
	if len(far) > 0 {
		todo = append(todo, f.askZone(repl, v, far)...)
	}

	bySource := make(map[string][]*fetchJob)
	for _, j := range todo {
		if j.holder != "" {
			fallback = append(fallback, j) // larger than its record says
			continue
		}
		bySource[j.source] = append(bySource[j.source], j)
	}
	others := v.away // this zone was asked
	if len(others) == 0 {
		others = v.zone
	}
	for source, group := range bySource {
		node := source
		if !slices.Contains(v.zone, node) && !slices.Contains(v.away, node) {
			// The writer is not reachable, or is this server: ask any other.
			if len(others) == 0 {
				fallback = append(fallback, group...)
				continue
			}
			node = others[rand.Intn(len(others))]
		}
		if v.far(source) {
			f.setCrossing(group...)
		}
		rest, _ := f.fetchBatch(f.ctx, repl, node, group, 0)
		fallback = append(fallback, rest...)
	}

	// Until its turn comes a reader may take any of these over.
	f.mu.Lock()
	for _, j := range fallback {
		j.running = false
		j.crossing = nil
	}
	f.mu.Unlock()
	for _, j := range fallback {
		if f.claim(j) {
			f.fetch(repl, v, j)
		}
	}
}

// fetchBatch fetches the content of jobs from one server, finishing those it
// stores and returning the rest, with what the server said of each in
// j.reply. The server is given up on if it sends nothing for quiet, if set.
func (f *fetcher) fetchBatch(ctx context.Context, repl Replicator, node string, jobs []*fetchJob, quiet time.Duration) ([]*fetchJob, error) {
	shas := make([]string, len(jobs))
	for i, j := range jobs {
		shas[i] = j.sha
		j.reply = replyNotHeld
	}
	listen, failed := func(bool) {}, func() {}
	if quiet > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		timer := time.AfterFunc(quiet, cancel)
		defer timer.Stop()
		since := time.Now()
		listen = func(on bool) {
			if !on {
				timer.Stop() // storing what came isn't the server's doing
				return
			}
			timer.Reset(quiet)
			since = time.Now()
		}
		// Refusing at once costs nothing, and a server asked with no time left
		// is not to blame.
		failed = func() {
			if time.Since(since) >= zoneReaderAsk/2 {
				f.setSilent(node, true)
			}
		}
	}
	r, err := repl.OpenContentBatch(ctx, node, shas)
	if err != nil {
		failed()
		return jobs, err
	}
	defer r.Close()
	if at := jobs[0].crossing; at != nil {
		r = &crossingReader{ReadCloser: r, f: f, at: at}
	}

	var rest []*fetchJob
	for i, j := range jobs {
		listen(true)
		data, reply, err := readBatchFrame(r, j.sha)
		listen(false)
		if err != nil && !errors.Is(err, ErrContentMismatch) {
			failed()
			return append(rest, jobs[i:]...), err // the rest is fetched another way
		}
		if data == nil { // not held there, or a corrupt copy
			j.reply = reply
			rest = append(rest, j)
			continue
		}
		if j.crossing != nil {
			f.crossed(j, node)
		}
		f.finish(j, f.s.storeContent(j.sha, int64(len(data)), data, "", false))
	}
	if quiet > 0 {
		f.setSilent(node, false)
	}
	return rest, nil
}

// fetchBatch is how many small blobs are fetched over one connection.
const fetchBatch = 64

// readBatchFrame reads one blob of a batch, checked against the checksum it
// was asked for; nil, and the sender's reason, if it did not send it.
func readBatchFrame(r io.Reader, sha string) ([]byte, int64, error) {
	var head [72]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, 0, err
	}
	if string(head[:64]) != sha {
		return nil, 0, errors.New("content out of order")
	}
	size := int64(binary.BigEndian.Uint64(head[64:]))
	if size < 0 {
		return nil, size, nil
	}
	if size > inlineMax {
		return nil, 0, errors.New("content larger than a batch carries")
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, 0, err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != sha {
		return nil, replyNotHeld, ErrContentMismatch
	}
	return data, size, nil
}

// WriteContentBatch writes the content of each of shas that this server
// holds, in order, each as its checksum, its size as 8 bytes (negative when
// not sent: see replyNotHeld) and its bytes. It is how a server catching up
// fetches small files, and asks its zone for any.
func (s *Store) WriteContentBatch(w io.Writer, shas []string) error {
	var v zoneView
	if repl := s.replicator(); repl != nil {
		v = s.fetcher.view(repl)
	}
	for _, sha := range shas {
		if !validSHA(sha) {
			return ErrContentMismatch
		}
		var head [72]byte
		copy(head[:64], sha)
		c, err := s.openGood(sha)
		if err != nil && s.holdsGood(sha) {
			c, err = s.openGood(sha) // it has only just come, or can't be opened
		}
		var data []byte
		if err == nil {
			data, err = io.ReadAll(io.LimitReader(c, inlineMax+1))
			c.Close()
		}
		if err != nil || len(data) > inlineMax {
			reply := int64(replyLarge)
			if err != nil {
				reply = s.fetcher.standing(v, sha)
			}
			binary.BigEndian.PutUint64(head[64:], uint64(reply))
			if _, werr := w.Write(head[:]); werr != nil {
				return werr
			}
			continue
		}
		binary.BigEndian.PutUint64(head[64:], uint64(len(data)))
		if _, err := w.Write(append(head[:], data...)); err != nil {
			return err
		}
	}
	return nil
}

func (f *fetcher) finish(j *fetchJob, err error) {
	f.mu.Lock()
	if f.inflight[j.sha] == j { // not replaced by a reader's
		delete(f.inflight, j.sha)
	}
	if err != nil && err != errQueueFull && f.ctx.Err() == nil {
		f.failed[j.sha] = time.Now() // others aren't to wait for this server
	}
	f.mu.Unlock()
	j.err = err
	close(j.done)
}

func (f *fetcher) run(j *fetchJob) {
	if f.arrived(j) {
		return
	}
	repl := f.s.replicator()
	if repl == nil {
		f.finish(j, ErrUnavailable)
		return
	}
	v := f.view(repl)
	if v.far(j.source) && len(f.askZone(repl, v, []*fetchJob{j})) == 0 {
		return // it came, or waits
	}
	f.fetch(repl, v, j)
}

// fetch fetches the content of one job from the servers in turn.
func (f *fetcher) fetch(repl Replicator, v zoneView, j *fetchJob) {
	// Try the server that wrote the content first, then the rest in random
	// order: those of this zone first, unless they were asked already.
	near, away := slices.Clone(v.zone), slices.Clone(v.away)
	for _, nodes := range [][]string{near, away} {
		rand.Shuffle(len(nodes), func(a, b int) { nodes[a], nodes[b] = nodes[b], nodes[a] })
	}
	nodes := slices.Concat(near, away)
	if v.far(j.source) {
		nodes = slices.Concat(away, near)
	}
	if j.zone != "" {
		// Its other servers have it if the writer is gone.
		var kept, rest []string
		for _, n := range nodes {
			if repl.ZoneOf(n) == j.zone {
				kept = append(kept, n)
			} else {
				rest = append(rest, n)
			}
		}
		nodes = append(kept, rest...)
	}
	for _, first := range []string{j.source, j.holder} {
		if i := slices.Index(nodes, first); i > 0 {
			nodes = slices.Insert(slices.Delete(nodes, i, i+1), 0, first)
		}
	}

	sink, err := f.newSink(j)
	if err != nil {
		f.finish(j, err)
		return
	}
	err = ErrUnavailable
	var fromPeer *peerError
	var local error // what failed here, whatever the servers asked after that do
	for _, node := range nodes {
		away := slices.Contains(v.away, node)
		if away {
			f.setCrossing(j)
		}
		if err = f.fetchFrom(f.ctx, repl, node, j, sink, away); err == nil {
			if err = f.install(j, sink); err == nil && away {
				f.crossed(j, node)
			}
			if !errors.Is(err, ErrContentMismatch) {
				sink = nil
				break
			}
			// A corrupt copy: another server may have a good one.
			var serr error
			if sink, serr = f.newSink(j); serr != nil {
				err = serr
				break
			}
		} else if !errors.As(err, &fromPeer) {
			local = err
		}
		if f.ctx.Err() != nil {
			break
		}
		f.s.logger.Debug("fetch from peer failed", "sha", j.sha, "node", node, "error", err)
	}
	if sink != nil {
		sink.discard()
	}
	if err != nil && local != nil {
		err = local
	}
	if err != nil && f.ctx.Err() == nil {
		if j.zone != "" {
			f.s.logger.Warn("unable to fetch a file kept in another zone", "zone", j.zone, "sha", j.sha, "error", err)
		} else {
			f.s.logger.Warn("unable to fetch object content", "sha", j.sha, "error", err)
		}
		if errors.As(err, &fromPeer) {
			err = ErrUnavailable // a reader can do nothing with the cause
		}
	}
	f.finish(j, err)
}

// peerError is a failure of another server to send content, or to be reached.
type peerError struct{ cause error }

func (e *peerError) Error() string { return e.cause.Error() }
func (e *peerError) Unwrap() error { return e.cause }

// peerReader reads what another server sends, noting that it is what failed.
type peerReader struct{ io.Reader }

func (r peerReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && err != io.EOF {
		err = &peerError{err}
	}
	return n, err
}

// newSink returns where to put the content of j as it is fetched: small
// content into memory, as it is stored in the database.
func (f *fetcher) newSink(j *fetchJob) (fetchSink, error) {
	if j.size <= inlineMax {
		return &memSink{sha: sha256.New()}, nil
	}
	tw, err := f.s.blobs.newTemp()
	if err != nil {
		return nil, err
	}
	return tw, nil
}

// fetchFrom streams the rest of a blob from node into tw: content is
// identical on every server, so an attempt resumes from what any earlier
// attempt, on this server or another, already wrote. What is not a peerError
// failed here.
func (f *fetcher) fetchFrom(ctx context.Context, repl Replicator, node string, j *fetchJob, tw fetchSink, away bool) error {
	var err error
	for failures, opens := 0, 0; failures < fetchAttempts; opens++ {
		if opens == fetchMaxResumes {
			return &peerError{errors.New("too many interrupted transfers")}
		}
		if failures > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(failures) * 200 * time.Millisecond):
			}
		}
		var r io.ReadCloser
		if r, err = repl.OpenContent(ctx, node, j.sha, tw.Size()); err != nil {
			err = &peerError{err}
			failures++
			continue
		}
		if away {
			r = &crossingReader{ReadCloser: r, f: f, at: j.crossing}
		}
		var n int64
		n, err = io.Copy(tw, peerReader{r})
		r.Close()
		if err == nil {
			return nil
		}
		if n > 0 {
			failures = 0 // progress: keep resuming
		} else {
			failures++
		}
	}
	return err
}

// fetchSink receives fetched content: in memory when it is small, else a
// temporary file.
type fetchSink interface {
	io.Writer
	Size() int64
	SHA256() string
	discard()
}

// memSink holds small content in memory while it is fetched.
type memSink struct {
	buf []byte
	sha hash.Hash
}

func (m *memSink) Write(p []byte) (int, error) {
	if len(m.buf)+len(p) > inlineMax {
		return 0, errors.New("content is larger than its record says")
	}
	m.buf = append(m.buf, p...)
	m.sha.Write(p)
	return len(p), nil
}

func (m *memSink) Size() int64    { return int64(len(m.buf)) }
func (m *memSink) SHA256() string { return hex.EncodeToString(m.sha.Sum(nil)) }
func (m *memSink) discard()       {}

// install verifies and stores fetched content.
func (f *fetcher) install(j *fetchJob, sink fetchSink) error {
	if sink.SHA256() != j.sha {
		sink.discard()
		return ErrContentMismatch
	}
	if m, ok := sink.(*memSink); ok {
		return f.s.storeContent(j.sha, m.Size(), m.buf, "", false)
	}
	tw := sink.(*tempWriter)
	if err := tw.finish(); err != nil {
		tw.discard()
		return err
	}
	// Small content goes into the database, larger content into a file.
	return f.s.storeContent(j.sha, tw.size, nil, tw.Path(), false)
}

// WriteContent streams a blob to another server, from offset to its end.
func (s *Store) WriteContent(w io.Writer, sha string, offset int64) error {
	f, err := s.openGood(sha)
	if err != nil {
		return ErrUnavailable
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return err
		}
	}
	_, err = io.Copy(w, f)
	return err
}
