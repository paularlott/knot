package filestore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// zoneCluster is a memCluster whose servers are in zones by the first letter
// of their ids: a0, a1, b0... It counts the content that crosses.
type zoneCluster struct {
	*memCluster
	t *testing.T

	zmu     sync.Mutex
	crossed map[string]map[string]int // zone it went to, content: times sent
	peak    map[string]int            // most fetches of one content from another zone at once by one server
	now     map[string]int

	// before, when set, runs ahead of every request for content.
	before func(ctx context.Context, from, to string, shas []string) error
	// stream, when set, runs ahead of every 8 KB of a reply, told how much
	// has been sent; an error breaks the reply off.
	stream func(ctx context.Context, from, to string, sent int) error
	// mangle, when set, reports whether replies arrive corrupt.
	mangle func(from, to string) bool
	// old servers know only that content is held or not.
	old    map[string]bool
	hidden map[string][]string // server: those it doesn't see
}

type zoneReplicator struct {
	memReplicator
	z *zoneCluster
}

func (r *zoneReplicator) SameZone(id string) bool { return id[0] == r.self[0] }
func (r *zoneReplicator) ZoneOf(id string) string { return id[:1] }

func (r *zoneReplicator) FileNodes() []string {
	r.z.zmu.Lock()
	hidden := r.z.hidden[r.self]
	r.z.zmu.Unlock()
	var out []string
	for _, id := range r.memReplicator.FileNodes() {
		if !strings.Contains(strings.Join(hidden, " "), id) {
			out = append(out, id)
		}
	}
	return out
}

// ask checks that a server can be reached and notes the request.
func (r *zoneReplicator) ask(ctx context.Context, to string, shas []string) error {
	r.c.mu.Lock()
	down := r.c.down[to] || r.c.down[r.self]
	r.c.mu.Unlock()
	if down {
		return errors.New("connection refused")
	}
	r.z.zmu.Lock()
	before := r.z.before
	r.z.zmu.Unlock()
	if before != nil {
		if err := before(ctx, r.self, to, shas); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (r *zoneReplicator) note(to string, shas ...string) {
	r.z.zmu.Lock()
	defer r.z.zmu.Unlock()
	if to[0] == r.self[0] {
		return
	}
	zone := r.self[:1]
	if r.z.crossed[zone] == nil {
		r.z.crossed[zone] = map[string]int{}
	}
	for _, sha := range shas {
		r.z.crossed[zone][sha]++
	}
}

func (r *zoneReplicator) OpenContent(ctx context.Context, to, sha string, offset int64) (io.ReadCloser, error) {
	if err := r.ask(ctx, to, []string{sha}); err != nil {
		return nil, err
	}
	c, err := r.memReplicator.OpenContent(ctx, to, sha, offset)
	if err != nil {
		return nil, err
	}
	r.note(to, sha)
	return r.reply(ctx, to, c, sha), nil
}

// reply sends c a piece at a time, noting the contents under way meanwhile.
func (r *zoneReplicator) reply(ctx context.Context, to string, c io.ReadCloser, shas ...string) io.ReadCloser {
	out := &zoneReply{ReadCloser: c, ctx: ctx, r: r, to: to}
	if to[0] != r.self[0] {
		out.shas = shas
	}
	r.z.set(func() {
		out.stream = r.z.stream
		out.mangle = r.z.mangle != nil && r.z.mangle(r.self, to)
		for _, sha := range out.shas {
			key := r.self + sha
			r.z.now[key]++
			r.z.peak[key] = max(r.z.peak[key], r.z.now[key])
		}
	})
	return out
}

type zoneReply struct {
	io.ReadCloser
	ctx    context.Context
	r      *zoneReplicator
	to     string
	shas   []string
	sent   int
	stream func(ctx context.Context, from, to string, sent int) error
	mangle bool
}

func (c *zoneReply) Read(p []byte) (int, error) {
	if c.stream != nil {
		if err := c.stream(c.ctx, c.r.self, c.to, c.sent); err != nil {
			return 0, err
		}
	}
	n, err := c.ReadCloser.Read(p[:min(len(p), 8<<10)])
	c.sent += n
	if c.mangle && n > 0 {
		p[n-1] ^= 1
	}
	return n, err
}

func (c *zoneReply) Close() error {
	c.r.z.set(func() {
		for _, sha := range c.shas {
			c.r.z.now[c.r.self+sha]--
		}
		c.shas = nil
	})
	return c.ReadCloser.Close()
}

func (r *zoneReplicator) OpenContentBatch(ctx context.Context, to string, shas []string) (io.ReadCloser, error) {
	if err := r.ask(ctx, to, shas); err != nil {
		return nil, err
	}
	c, err := r.memReplicator.OpenContentBatch(ctx, to, shas)
	if err != nil {
		return nil, err
	}
	data, _ := io.ReadAll(c)
	r.z.zmu.Lock()
	old := r.z.old[to]
	r.z.zmu.Unlock()
	for at := 0; at < len(data); {
		size := int64(binary.BigEndian.Uint64(data[at+64:]))
		if size >= 0 {
			r.note(to, string(data[at:at+64]))
		} else if old {
			binary.BigEndian.PutUint64(data[at+64:], ^uint64(0))
		}
		at += 72 + int(max(size, 0))
	}
	return r.reply(ctx, to, io.NopCloser(bytes.NewReader(data)), shas...), nil
}

func (z *zoneCluster) open(id string) *Store {
	z.t.Helper()
	s, err := Open(Config{Dir: z.t.TempDir(), NodeId: id, NoSync: true})
	if err != nil {
		z.t.Fatal(err)
	}
	z.t.Cleanup(s.Close)
	s.bcNow = true
	z.mu.Lock()
	z.stores[id] = s
	z.mu.Unlock()
	s.SetReplicator(&zoneReplicator{memReplicator{c: z.memCluster, self: id}, z})
	return s
}

func (z *zoneCluster) set(change func()) {
	z.zmu.Lock()
	defer z.zmu.Unlock()
	change()
}

func (z *zoneCluster) crossings(zone, sha string) int {
	z.zmu.Lock()
	defer z.zmu.Unlock()
	return z.crossed[zone][sha]
}

// newZones opens the servers named, with waits short enough for a test.
func newZones(t *testing.T, ids ...string) *zoneCluster {
	t.Helper()
	for v, short := range map[*time.Duration]time.Duration{
		&zoneGrace: 500 * time.Millisecond, &zoneDueWait: time.Second, &zoneStall: 2 * time.Second, &zoneQuiet: 500 * time.Millisecond,
		&zonePollMin: 50 * time.Millisecond, &zonePollMax: 500 * time.Millisecond, &zoneFailedFor: 2 * time.Second, &zoneSilentFor: 2 * time.Second,
	} {
		was := *v
		t.Cleanup(func() { *v = was })
		*v = short
	}
	z := &zoneCluster{
		memCluster: &memCluster{stores: map[string]*Store{}, down: map[string]bool{}},
		t:          t, crossed: map[string]map[string]int{}, old: map[string]bool{}, hidden: map[string][]string{},
		peak: map[string]int{}, now: map[string]int{},
	}
	for _, id := range ids {
		z.open(id)
	}
	return z
}

var sixServers = []string{"a0", "a1", "a2", "b0", "b1", "b2"}

// chosen returns the servers of zone b in the order they are to fetch sha.
func (z *zoneCluster) chosen(sha string) []string {
	return zoneView{self: "b0", zone: []string{"b1", "b2"}}.order(sha)
}

func (z *zoneCluster) waitHeld(limit time.Duration, sha string, ids ...string) {
	z.t.Helper()
	for end := time.Now().Add(limit); ; time.Sleep(5 * time.Millisecond) {
		var lacking []string
		for _, id := range ids {
			if !z.stores[id].holds(sha) {
				lacking = append(lacking, id)
			}
		}
		if len(lacking) == 0 {
			return
		}
		if time.Now().After(end) {
			z.t.Fatalf("%v don't have %s after %v", lacking, sha[:8], limit)
		}
	}
}

func sized(i, size int) string {
	content := fmt.Sprintf("content %d ", i)
	return content + strings.Repeat("x", max(size-len(content), 0))
}

const largeSize = inlineMax + 1000

// Every server gets every file, and each content is sent to the other zone
// once: files written one by one, small and large, and a backlog of them.
func TestZonesFetchOnce(t *testing.T) {
	for _, backlog := range []bool{false, true} {
		t.Run(fmt.Sprintf("backlog %v", backlog), func(t *testing.T) {
			z := newZones(t, sixServers...)
			// Waiting for each other's backlog doesn't run out here.
			zoneDueWait, zoneStall, zoneGrace = 20*time.Second, 20*time.Second, 3*time.Second
			a := z.stores["a0"]
			mustCreate(t, a, alice, "docs")
			if backlog {
				for _, id := range sixServers[3:] {
					z.setDown(id, true)
				}
			}
			var shas []string
			for i := range 300 {
				size := i * 10
				if i%10 == 0 {
					size = largeSize + i
				}
				shas = append(shas, put(t, a, alice, "docs", fmt.Sprintf("f%d", i), sized(i, size)).SHA256)
			}
			shas = append(shas, put(t, a, alice, "docs", "empty", "").SHA256)
			if backlog {
				for _, id := range sixServers[3:] {
					z.setDown(id, false)
				}
				var wg sync.WaitGroup
				for _, id := range sixServers[3:] {
					wg.Go(func() { antiEntropy(z.stores[id], a) })
				}
				wg.Wait()
			}
			for _, sha := range shas {
				z.waitHeld(20*time.Second, sha, sixServers...)
			}
			for _, sha := range shas {
				if n := z.crossings("b", sha); n != 1 {
					t.Errorf("%s crossed %d times", sha[:8], n)
				}
				if n := z.crossings("a", sha); n != 0 {
					t.Errorf("%s went back to its own zone %d times", sha[:8], n)
				}
			}
			for _, id := range sixServers {
				quiesce(t, z.stores[id])
				clean(t, z.stores[id], id)
			}
		})
	}
}

// each runs a test with small and with large content.
func each(t *testing.T, test func(t *testing.T, content string)) {
	for _, size := range []int{100, largeSize} {
		t.Run(fmt.Sprintf("size %d", size), func(t *testing.T) { test(t, sized(1, size)) })
	}
}

// The writer goes before the other zone hears of the file: that zone gets it
// from another server of the writer's, still once.
func TestZonesWriterDown(t *testing.T) {
	each(t, func(t *testing.T, content string) {
		z := newZones(t, sixServers...)
		mustCreate(t, z.stores["a0"], alice, "docs")
		for _, id := range sixServers[3:] {
			z.setDown(id, true)
		}
		sha := put(t, z.stores["a0"], alice, "docs", "f", content).SHA256
		z.waitHeld(5*time.Second, sha, "a1", "a2")
		z.setDown("a0", true)
		for _, id := range sixServers[3:] {
			z.setDown(id, false)
		}
		for _, id := range sixServers[3:] {
			antiEntropy(z.stores[id], z.stores["a1"])
		}
		z.waitHeld(5*time.Second, sha, "b0", "b1", "b2")
		if n := z.crossings("b", sha); n != 1 {
			t.Errorf("crossed %d times", n)
		}
	})
}

// Whatever is wrong with the chosen server, the others get the file, the next
// in line fetching it for the last.
func TestZonesChosenServerFails(t *testing.T) {
	refuse := errors.New("refused")
	hang := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	for name, c := range map[string]struct {
		before func(ctx context.Context, first, from, to string) error
		gone   bool // known to be down
	}{
		"down": {gone: true},
		"unreachable": {before: func(_ context.Context, first, from, to string) error {
			return errIf(from == first || to == first, refuse)
		}},
		"silent": {before: func(ctx context.Context, first, from, to string) error {
			if from == first || to == first {
				return hang(ctx)
			}
			return nil
		}},
		"cannot reach the other zone": {before: func(_ context.Context, first, from, to string) error {
			return errIf(from == first && to[0] == 'a', refuse)
		}},
		"gets nothing from the other zone": {before: func(ctx context.Context, first, from, to string) error {
			if from == first && to[0] == 'a' {
				return hang(ctx)
			}
			return nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, content string) {
				z := newZones(t, sixServers...)
				order := z.chosen(contentSHA(content))
				if c.before != nil {
					z.set(func() {
						z.before = func(ctx context.Context, from, to string, _ []string) error { return c.before(ctx, order[0], from, to) }
					})
				}
				mustCreate(t, z.stores["a0"], alice, "docs")
				if c.gone {
					z.setDown(order[0], true)
				}
				sha := put(t, z.stores["a0"], alice, "docs", "f", content).SHA256
				z.waitHeld(8*time.Second, sha, order[1], order[2])
				if n := z.crossings("b", sha); n != 1 {
					t.Errorf("crossed %d times", n)
				}
			})
		})
	}
}

func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func errIf(cond bool, err error) error {
	if cond {
		return err
	}
	return nil
}

// A large file that takes a while to cross is waited for, without a worker
// held; and a server that hasn't heard of the file yet is given a moment.
func TestZonesWaitForTheChosenServer(t *testing.T) {
	z := newZones(t, sixServers...)
	z.set(func() {
		z.stream = func(ctx context.Context, from, to string, sent int) error {
			if from[0] != to[0] && sent == 0 {
				return pause(ctx, 1200*time.Millisecond)
			}
			return nil
		}
	})
	content := sized(2, largeSize)
	order := z.chosen(contentSHA(content))
	mustCreate(t, z.stores["a0"], alice, "docs")
	sha := put(t, z.stores["a0"], alice, "docs", "f", content).SHA256
	last := z.stores[order[2]].fetcher
	waitFor(t, "the last in line to wait", func() bool {
		last.mu.Lock()
		defer last.mu.Unlock()
		return len(last.parked) == 1
	})
	z.waitHeld(6*time.Second, sha, sixServers...)
	if n := z.crossings("b", sha); n != 1 {
		t.Errorf("crossed %d times", n)
	}

	late := sized(3, 200)
	order = z.chosen(contentSHA(late))
	// Alive to the others, it says it knows nothing of the file.
	z.stores[order[0]].SetReplicator(nil)
	sha = put(t, z.stores["a0"], alice, "docs", "late", late).SHA256
	z.waitHeld(6*time.Second, sha, order[1], order[2])
	if n := z.crossings("b", sha); n != 1 {
		t.Errorf("late: crossed %d times", n)
	}
}

// Servers that see their zone differently still get the file, and none waits
// for one that waits for it.
func TestZonesDifferingViews(t *testing.T) {
	each(t, func(t *testing.T, content string) {
		order := (&zoneCluster{}).chosen(contentSHA(content))
		for name, hidden := range map[string]map[string][]string{
			"each alone":            {"b0": {"b1", "b2"}, "b1": {"b0", "b2"}, "b2": {"b0", "b1"}},
			"two chosen":            {order[1]: {order[0]}},
			"the others apart":      {order[1]: {order[2]}, order[2]: {order[1]}},
			"the last sees nobody":  {order[2]: {order[0], order[1]}},
			"the first sees nobody": {order[0]: {order[1], order[2]}},
		} {
			t.Run(name, func(t *testing.T) {
				z := newZones(t, sixServers...)
				z.set(func() { z.hidden = hidden })
				mustCreate(t, z.stores["a0"], alice, "docs")
				sha := put(t, z.stores["a0"], alice, "docs", "f", content).SHA256
				z.waitHeld(5*time.Second, sha, sixServers...)
			})
		}
	})
}

// A reader doesn't wait for the chosen server, even when a fetch for the same
// content is waiting for it, and there is one fetch of it on a server.
func TestZonesReaderDoesNotWait(t *testing.T) {
	each(t, func(t *testing.T, content string) {
		z := newZones(t, sixServers...)
		zoneDueWait, zoneStall, zoneGrace = time.Minute, time.Minute, time.Minute
		sha := contentSHA(content)
		order := z.chosen(sha)
		release := make(chan struct{})
		z.set(func() {
			z.before = func(ctx context.Context, from, to string, _ []string) error {
				if from == order[0] && to[0] == 'a' {
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return nil
			}
		})
		mustCreate(t, z.stores["a0"], alice, "docs")
		put(t, z.stores["a0"], alice, "docs", "f", content)
		s := z.stores[order[1]]
		waitFor(t, "the background fetch to wait", func() bool {
			s.fetcher.mu.Lock()
			defer s.fetcher.mu.Unlock()
			return len(s.fetcher.parked) == 1
		})
		began := time.Now()
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				if got := read(t, s, alice, "docs", "f"); got != content {
					t.Errorf("read %d bytes", len(got))
				}
			})
		}
		wg.Wait()
		if took := time.Since(began); took > time.Second {
			t.Errorf("a read took %v", took)
		}
		if n := z.crossings("b", sha); n != 1 {
			t.Errorf("crossed %d times for the reads", n)
		}
		// The last in line gets it from the one that was read from.
		z.waitHeld(5*time.Second, sha, order[2])
		close(release)
		z.waitHeld(5*time.Second, sha, order[0])
		z.set(func() {
			for key, n := range z.peak {
				if n > 1 {
					t.Errorf("%d fetches at once: %s", n, key[:10])
				}
			}
		})
	})
}

// A reader is as prompt when a server of its zone doesn't answer.
func TestZonesReaderWithASilentServer(t *testing.T) {
	z := newZones(t, sixServers...)
	zoneQuiet = time.Minute
	mustCreate(t, z.stores["a0"], alice, "docs")
	z.setDown("b1", true)
	content := sized(4, 100)
	put(t, z.stores["a0"], alice, "docs", "f", content)
	z.set(func() {
		z.before = func(ctx context.Context, from, to string, _ []string) error {
			if from[0] == 'b' && to[0] == 'b' {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}
	})
	z.setDown("b1", false)
	s := z.stores["b1"]
	s.SetReplicator(nil) // so that only the read fetches
	antiEntropy(s, z.stores["a0"])
	waitFor(t, "no fetch under way", func() bool { return !s.fetcher.known(contentSHA(content)) })
	repl := &zoneReplicator{memReplicator{c: z.memCluster, self: "b1"}, z}
	s.replMu.Lock()
	s.repl = repl
	s.replMu.Unlock()
	began := time.Now()
	if got := read(t, s, alice, "docs", "f"); got != content {
		t.Errorf("read %q", got)
	}
	if took := time.Since(began); took > zoneReaderAsk+time.Second {
		t.Errorf("the read took %v", took)
	}
}

// A server with nothing catches up from its own zone.
func TestZonesCatchUpInZone(t *testing.T) {
	z := newZones(t, sixServers[:5]...)
	mustCreate(t, z.stores["a0"], alice, "docs")
	var shas []string
	for i := range 200 {
		size := i
		if i%20 == 0 {
			size = largeSize + i
		}
		shas = append(shas, put(t, z.stores["a0"], alice, "docs", fmt.Sprintf("f%d", i), sized(i, size)).SHA256)
	}
	for _, sha := range shas {
		z.waitHeld(10*time.Second, sha, sixServers[:5]...)
	}
	z.set(func() { z.crossed = map[string]map[string]int{} })
	empty := z.open("b2")
	antiEntropy(empty, z.stores["a0"])
	for _, sha := range shas {
		z.waitHeld(10*time.Second, sha, "b2")
		if n := z.crossings("b", sha); n != 0 {
			t.Errorf("%s crossed %d times", sha[:8], n)
		}
	}
	quiesce(t, empty)
	clean(t, empty, "after catching up")
}

// With one zone a file is asked for of its writer alone, once.
func TestOneZoneAsksTheWriter(t *testing.T) {
	z := newZones(t, "a0", "a1", "a2")
	var mu sync.Mutex
	asked := map[string]int{}
	z.set(func() {
		z.before = func(_ context.Context, from, to string, shas []string) error {
			mu.Lock()
			defer mu.Unlock()
			for _, sha := range shas {
				asked[from+" "+to+" "+sha]++
			}
			return nil
		}
	})
	mustCreate(t, z.stores["a0"], alice, "docs")
	var shas []string
	for i := range 40 {
		shas = append(shas, put(t, z.stores["a0"], alice, "docs", fmt.Sprintf("f%d", i), sized(i, (i%2)*largeSize)).SHA256)
	}
	for _, sha := range shas {
		z.waitHeld(5*time.Second, sha, "a1", "a2")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 2*len(shas) {
		t.Errorf("%d requests, want %d", len(asked), 2*len(shas))
	}
	for what, n := range asked {
		if n != 1 || !strings.Contains(what, " a0 ") {
			t.Errorf("asked %d times: %s", n, what)
		}
	}
}

// A corrupt copy is replaced by a good one from any server: from the zone if
// it has one, and from the other if the zone's copies are corrupt too, though
// nothing has found that they are.
func TestZonesRepairCorrupt(t *testing.T) {
	z := newZones(t, sixServers...)
	mustCreate(t, z.stores["a0"], alice, "docs")
	d := makeDamage(t, z.stores["a0"], "docs", func(sha string) { z.waitHeld(5*time.Second, sha, sixServers...) })
	z.set(func() { z.crossed = map[string]map[string]int{} })
	repair := func(what, id string) {
		t.Helper()
		if r := fsck(t, z.stores[id], FsckOptions{Deep: true, Repair: true}); r.Unresolved() != 0 {
			t.Errorf("%s: found %v repaired %v", what, r.Found, r.Repaired)
		}
		d.whole(t, z.stores[id], "docs", what)
	}
	d.apply(t, z.stores["b1"])
	repair("one corrupt", "b1")
	z.set(func() {
		if len(z.crossed) != 0 {
			t.Errorf("a repair the zone could make crossed: %v", z.crossed)
		}
	})
	for _, id := range sixServers[3:] {
		d.apply(t, z.stores[id])
	}
	repair("all of the zone corrupt", "b1")
	repair("all of the zone corrupt", "b0")
}

// Servers that don't know of zones, answering only that content isn't held,
// are fetched from, and don't keep the others from getting files.
func TestZonesOldServers(t *testing.T) {
	each(t, func(t *testing.T, content string) {
		z := newZones(t, sixServers...)
		order := z.chosen(contentSHA(content))
		z.set(func() { z.old["a0"], z.old[order[0]] = true, true })
		mustCreate(t, z.stores["a0"], alice, "docs")
		sha := put(t, z.stores["a0"], alice, "docs", "f", content).SHA256
		z.waitHeld(5*time.Second, sha, sixServers...)
	})
}

// A file deleted while a server waits for it is no longer waited for.
func TestZonesDeletedWhileWaiting(t *testing.T) {
	z := newZones(t, sixServers...)
	z.set(func() {
		z.before = func(_ context.Context, from, to string, _ []string) error {
			return errIf(from[0] != to[0], errors.New("refused"))
		}
	})
	zoneGrace = 2 * time.Second
	mustCreate(t, z.stores["a0"], alice, "docs")
	put(t, z.stores["a0"], alice, "docs", "f", "gone soon")
	if err := z.stores["a0"].DeleteObject(alice, "docs", "f"); err != nil {
		t.Fatal(err)
	}
	for _, id := range sixServers[3:] {
		s := z.stores[id]
		waitFor(t, id+" to give up", func() bool {
			s.fetcher.mu.Lock()
			defer s.fetcher.mu.Unlock()
			return len(s.fetcher.inflight)+len(s.fetcher.parked) == 0
		})
	}
}

// A store closes at once while content waits, and leaves nothing running.
func TestZonesCloseWhileWaiting(t *testing.T) {
	before := runtime.NumGoroutine()
	t.Run("close", func(t *testing.T) {
		done := make(chan struct{})
		var began time.Time
		t.Cleanup(func() { // runs once the stores are closed
			if took := time.Since(began); took > 5*time.Second {
				t.Errorf("closing took %v", took)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("the reader is still waiting")
			}
		})
		z := newZones(t, sixServers...)
		zoneDueWait, zoneStall, zoneGrace = time.Minute, time.Minute, time.Minute
		z.set(func() {
			z.before = func(ctx context.Context, from, to string, _ []string) error {
				if from[0] != to[0] {
					<-ctx.Done()
				}
				return ctx.Err()
			}
		})
		mustCreate(t, z.stores["a0"], alice, "docs")
		for i := range 60 {
			put(t, z.stores["a0"], alice, "docs", fmt.Sprintf("f%d", i), sized(i, (i%2)*largeSize))
		}
		waitFor(t, "content to wait", func() bool {
			f := z.stores["b1"].fetcher
			f.mu.Lock()
			defer f.mu.Unlock()
			return len(f.parked) > 0
		})
		go func() { // a reader too
			defer close(done)
			if _, c, err := z.stores["b1"].OpenObject(context.Background(), alice, "docs", "f0"); err == nil {
				c.Close()
			}
		}()
		time.Sleep(50 * time.Millisecond)
		began = time.Now()
	})
	waitFor(t, "every goroutine to end", func() bool { return runtime.NumGoroutine() <= before+1 })
}

// A server that holds content it can't read says so: others don't wait for it.
func TestZonesUnreadableHolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads anything")
	}
	z := newZones(t, "a0", "b0")
	mustCreate(t, z.stores["a0"], alice, "docs")
	sha := put(t, z.stores["a0"], alice, "docs", "f", sized(1, largeSize)).SHA256
	z.waitHeld(5*time.Second, sha, "b0")
	path := z.stores["b0"].blobs.path(sha)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(path, 0o600)
	var reply bytes.Buffer
	if err := z.stores["b0"].WriteContentBatch(&reply, []string{sha}); err != nil {
		t.Fatal(err)
	}
	if got := int64(binary.BigEndian.Uint64(reply.Bytes()[64:])); got != replyNotHeld {
		t.Errorf("answered %d", got)
	}
	antiEntropy(z.open("b1"), z.stores["a0"])
	z.waitHeld(5*time.Second, sha, "b1")
}

// A reader that comes while a worker asks a zone whose servers say nothing
// doesn't wait with it, and those servers are left alone from then on.
func TestZonesReaderJoinsRunningAsk(t *testing.T) {
	each(t, func(t *testing.T, content string) {
		z := newZones(t, sixServers...)
		zoneQuiet, zoneSilentFor = 10*time.Second, time.Minute
		var mu sync.Mutex
		asked := map[string]int{}
		z.set(func() {
			z.before = func(ctx context.Context, from, to string, _ []string) error {
				if from[0] != 'b' || to[0] != 'b' {
					return nil
				}
				if from == "b1" {
					mu.Lock()
					asked[to]++
					mu.Unlock()
				}
				<-ctx.Done()
				return ctx.Err()
			}
		})
		mustCreate(t, z.stores["a0"], alice, "docs")
		put(t, z.stores["a0"], alice, "docs", "f", content)
		s := z.stores["b1"]
		waitFor(t, "the zone to be asked", func() bool {
			s.fetcher.mu.Lock()
			defer s.fetcher.mu.Unlock()
			j := s.fetcher.inflight[contentSHA(content)]
			return j != nil && j.asking
		})
		began := time.Now()
		if got := read(t, s, alice, "docs", "f"); got != content {
			t.Errorf("read %d bytes", len(got))
		}
		if took := time.Since(began); took > zoneReaderAsk+3*time.Second {
			t.Errorf("the read took %v", took)
		}
		// Once each has been found silent, by readers, none is asked again.
		for i := range 6 {
			o := put(t, z.stores["a0"], alice, "docs", fmt.Sprint(i), sized(10+i, len(content)))
			if _, err := s.openBlob(context.Background(), o); err != nil {
				t.Error(err)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		for _, to := range []string{"b0", "b2"} {
			if !s.fetcher.isSilent(to) {
				t.Errorf("%s isn't known to be silent", to)
			}
			// Asked at first by the worker and a reader, and by those of
			// the first files after it that were already being fetched.
			if asked[to] > 6 {
				t.Errorf("%s was asked %d times", to, asked[to])
			}
		}
	})
}

// A server that goes silent partway through its answer is given up on, and
// the rest comes from another of the zone.
func TestZonesSilentMidReply(t *testing.T) {
	z := newZones(t, sixServers[:5]...)
	zoneQuiet, zoneSilentFor, zoneGrace = time.Second, time.Minute, 10*time.Second
	mustCreate(t, z.stores["a0"], alice, "docs")
	var shas []string
	for i := range 200 {
		shas = append(shas, put(t, z.stores["a0"], alice, "docs", fmt.Sprintf("f%d", i), sized(i, 20<<10)).SHA256)
	}
	for _, sha := range shas {
		z.waitHeld(20*time.Second, sha, "b0", "b1")
	}
	z.set(func() {
		z.crossed = map[string]map[string]int{}
		z.stream = func(ctx context.Context, from, to string, sent int) error {
			if from == "b2" && to == "b0" && sent > 8<<10 {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}
	})
	b2 := z.open("b2")
	antiEntropy(b2, z.stores["a0"])
	for _, sha := range shas {
		z.waitHeld(20*time.Second, sha, "b2")
		if n := z.crossings("b", sha); n != 0 {
			t.Errorf("%s crossed %d times", sha[:8], n)
		}
	}
	if !b2.fetcher.isSilent("b0") || b2.fetcher.isSilent("b1") {
		t.Error("the wrong server is taken to be silent")
	}
}

// Content that comes slowly is waited for as long as it comes, many times
// over the time nothing at all may come for.
func TestZonesWaitWhileContentComes(t *testing.T) {
	z := newZones(t, sixServers...)
	zoneDueWait, zoneGrace = 100*time.Millisecond, 100*time.Millisecond
	content := sized(5, 2*largeSize)
	order := z.chosen(contentSHA(content))
	z.set(func() {
		z.stream = func(ctx context.Context, from, to string, _ int) error {
			if from == order[0] && to[0] == 'a' {
				return pause(ctx, 500*time.Millisecond)
			}
			return nil
		}
	})
	mustCreate(t, z.stores["a0"], alice, "docs")
	began := time.Now()
	sha := put(t, z.stores["a0"], alice, "docs", "f", content).SHA256
	z.waitHeld(60*time.Second, sha, sixServers...)
	if took := time.Since(began); took < 3*zoneStall {
		t.Errorf("came after %v, too soon to show anything", took)
	}
	if n := z.crossings("b", sha); n != 1 {
		t.Errorf("crossed %d times", n)
	}
}

// Content that starts to come and stops, or keeps coming corrupt, holds
// nobody up for ever.
func TestZonesGiveUpOnContent(t *testing.T) {
	content := sized(6, 2*largeSize)
	for name, corrupt := range map[string]bool{"stalled": false, "corrupt": true} {
		t.Run(name, func(t *testing.T) {
			z := newZones(t, sixServers...)
			order := z.chosen(contentSHA(content))
			z.set(func() {
				if corrupt {
					z.mangle = func(from, to string) bool { return from == order[0] && to[0] == 'a' }
					return
				}
				z.stream = func(ctx context.Context, from, to string, sent int) error {
					if from == order[0] && to[0] == 'a' && sent >= 16<<10 {
						<-ctx.Done()
						return ctx.Err()
					}
					return nil
				}
			})
			mustCreate(t, z.stores["a0"], alice, "docs")
			sha := put(t, z.stores["a0"], alice, "docs", "f", content).SHA256
			z.waitHeld(20*time.Second, sha, order[1], order[2])
			if corrupt {
				z.waitHeld(20*time.Second, sha, order[0]) // from its zone, in the end
			}
		})
	}
}

// A new zone fills up with more large content than the queue holds, for longer
// than small content is waited for: nearly all of it crosses once.
func TestZonesLargeBacklog(t *testing.T) {
	was := fetchQueue
	fetchQueue = 32
	t.Cleanup(func() { fetchQueue = was })
	z := newZones(t, "a0", "b0", "b1", "b2")
	zoneDueWait, zoneStall, zoneGrace = 200*time.Millisecond, 20*time.Second, time.Second
	ids := []string{"b0", "b1", "b2"}
	mustCreate(t, z.stores["a0"], alice, "docs")
	for _, id := range ids {
		z.setDown(id, true)
	}
	const files = 500
	var shas []string
	for i := range files {
		shas = append(shas, put(t, z.stores["a0"], alice, "docs", fmt.Sprintf("f%d", i), sized(i, largeSize)).SHA256)
	}
	z.set(func() {
		z.stream = func(ctx context.Context, from, to string, sent int) error {
			if from[0] != to[0] && sent == 0 {
				return pause(ctx, 500*time.Millisecond)
			}
			return nil
		}
	})
	for _, id := range ids {
		z.setDown(id, false)
	}
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() {
			s := z.stores[id]
			antiEntropy(s, z.stores["a0"])
			s.queueMissing(true) // as the store does every few seconds
		})
	}
	wg.Wait()
	total := 0
	for _, sha := range shas {
		z.waitHeld(60*time.Second, sha, ids...)
		total += z.crossings("b", sha)
	}
	t.Logf("%d files crossed %d times", files, total)
	if total > files*11/10 {
		t.Errorf("%d files crossed %d times", files, total)
	}
}

// A server that failed to fetch content doesn't say it is on its way, whatever
// else it is getting, until some time later.
func TestZonesFailedExpires(t *testing.T) {
	z := newZones(t, sixServers...)
	content := sized(7, 100)
	sha := contentSHA(content)
	z.set(func() {
		z.before = func(_ context.Context, from, to string, _ []string) error {
			return errIf(from[0] != to[0], errors.New("refused"))
		}
	})
	mustCreate(t, z.stores["a0"], alice, "docs")
	put(t, z.stores["a0"], alice, "docs", "f", content)
	s := z.stores[z.chosen(sha)[0]]
	f := s.fetcher
	waitFor(t, "the chosen server to fail", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return !f.failed[sha].IsZero()
	})
	v := f.view(s.replicator())
	f.came.Store(time.Now().Add(time.Hour).UnixNano())
	now := time.Now()
	set := func(at time.Time) {
		f.mu.Lock()
		f.failed[sha] = at
		f.mu.Unlock()
	}
	set(now)
	f.wakeParked(now)
	if got := f.standing(v, sha); got != replyNotHeld {
		t.Errorf("just failed: %d", got)
	}
	set(now.Add(-zoneFailedFor))
	f.wakeParked(now)
	f.mu.Lock()
	left := len(f.failed)
	f.mu.Unlock()
	if left != 0 {
		t.Errorf("%d failures are kept", left)
	}
	// Promising it, the server has a job for it though a full queue had it dropped.
	waitFor(t, "no job for it", func() bool { return !f.known(sha) })
	set(now.Add(-zoneFailedFor))
	if got := f.standing(v, sha); got != replyDue {
		t.Errorf("once that has passed: %d", got)
	}
	if !f.known(sha) {
		t.Error("promised with nothing to fetch it")
	}
}

// The chosen server gets small files across but can't store a large one: the
// others don't wait for it.
func TestZonesChosenServerCannotStore(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes anywhere")
	}
	z := newZones(t, sixServers...)
	a := z.stores["a0"]
	mustCreate(t, a, alice, "docs")
	content := sized(1, largeSize)
	order := z.chosen(contentSHA(content))
	tmp := z.stores[order[0]].blobs.tmpDir
	if err := os.Chmod(tmp, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(tmp, 0o700)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
			}
			if _, err := a.PutObject(alice, "docs", fmt.Sprintf("s%d", i), strings.NewReader(sized(1000+i, 300)), PutOptions{Size: 300}); err != nil {
				t.Error(err)
			}
		}
	})
	defer wg.Wait()
	defer close(stop)
	waitFor(t, "small files to cross", func() bool { return moving(&z.stores[order[0]].fetcher.came) })
	sha := put(t, a, alice, "docs", "big", content).SHA256
	z.waitHeld(15*time.Second, sha, order[1], order[2])
}

// Content that took long to come is copied within the zone soon after.
func TestZonesCopiedSoonAfterItComes(t *testing.T) {
	z := newZones(t, sixServers...)
	was := zonePollComing
	t.Cleanup(func() { zonePollComing = was })
	zonePollMax, zonePollComing, zoneStall = time.Minute, 200*time.Millisecond, time.Minute
	content := sized(8, largeSize)
	sha := contentSHA(content)
	order := z.chosen(sha)
	z.set(func() {
		z.stream = func(ctx context.Context, from, to string, sent int) error {
			if from == order[0] && to[0] == 'a' && sent == 0 {
				return pause(ctx, 7*time.Second) // uncapped, asked for after 6.4 and 12.8
			}
			return nil
		}
	})
	mustCreate(t, z.stores["a0"], alice, "docs")
	put(t, z.stores["a0"], alice, "docs", "f", content)
	z.waitHeld(30*time.Second, sha, order[0])
	z.waitHeld(3*time.Second, sha, order[1], order[2])
	if n := z.crossings("b", sha); n != 1 {
		t.Errorf("crossed %d times", n)
	}
}

// Only small content stops being waited for while a server is busy with
// others, and the chosen server waits for no other that takes itself for it.
func TestZonesWhatIsWaitedFor(t *testing.T) {
	long := time.Now().Add(-time.Hour)
	for _, c := range []struct {
		reply, size int64
		asked       time.Time
		chosen      bool
		want        bool
	}{
		{reply: replyDue, size: 10, asked: time.Now(), want: true},
		{reply: replyDue, size: 10, asked: long},
		{reply: replyDue, size: largeSize, asked: long, want: true},
		{reply: replyDue, size: largeSize, asked: long, chosen: true},
		{reply: replyComing, size: 10, asked: long, chosen: true, want: true},
		{reply: replyNotHeld, size: largeSize, asked: time.Now()},
	} {
		j := &fetchJob{reply: c.reply, size: c.size, asked: c.asked}
		if got := j.onItsWay(c.chosen); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

// Woken content gets to the workers though the queue is kept full.
func TestZonesWakeWithAFullQueue(t *testing.T) {
	j := &fetchJob{sha: "x"}
	f := &fetcher{queue: make(chan *fetchJob), woken: make(chan *fetchJob, 1), parked: map[*fetchJob]struct{}{j: {}}}
	f.wakeParked(time.Now())
	if len(f.woken) != 1 || len(f.parked) != 0 {
		t.Error("the job still waits")
	}
}

// Servers come and go, see each other or not, and files are written, replaced,
// deleted and read meanwhile. Once that ends every server gets every file, and
// nothing is left waiting.
func TestZonesChaos(t *testing.T) {
	z := newZones(t, sixServers...)
	a := z.stores["a0"]
	mustCreate(t, a, alice, "docs")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Duration(20+rand.IntN(80)) * time.Millisecond):
			}
			id, other := sixServers[3+rand.IntN(3)], sixServers[3+rand.IntN(3)]
			switch rand.IntN(4) {
			case 0:
				z.setDown(id, true)
			case 1:
				z.setDown(id, false)
			case 2:
				z.set(func() { z.hidden = map[string][]string{id: {other}} })
			case 3:
				z.set(func() { z.hidden = map[string][]string{} })
			}
		}
	})
	live := map[string]string{}
	for i := range 300 {
		size := i * 7
		if i%7 == 0 {
			size = largeSize + i
		}
		key := fmt.Sprintf("f%d", i%200)
		live[key] = put(t, a, alice, "docs", key, sized(i, size)).SHA256
		if gone := fmt.Sprintf("f%d", rand.IntN(200)); i%11 == 0 && live[gone] != "" {
			delete(live, gone)
			if err := a.DeleteObject(alice, "docs", gone); err != nil {
				t.Error(err)
			}
		}
		if i%5 == 0 {
			s := z.stores[sixServers[3+rand.IntN(3)]]
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(rand.IntN(300))*time.Millisecond)
				defer cancel()
				if _, c, err := s.OpenObject(ctx, alice, "docs", key); err == nil {
					c.Close()
				}
			})
		}
	}
	close(stop)
	wg.Wait()
	z.set(func() { z.hidden = map[string][]string{} })
	for _, id := range sixServers {
		z.setDown(id, false)
	}
	for _, id := range sixServers[1:] {
		antiEntropy(z.stores[id], a)
	}
	for _, sha := range live {
		z.waitHeld(60*time.Second, sha, sixServers...)
	}
	for _, id := range sixServers {
		f := z.stores[id].fetcher
		for end := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			f.mu.Lock()
			left := len(f.inflight) + len(f.parked)
			f.mu.Unlock()
			if left == 0 {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("%s has %d fetches left", id, left)
			}
		}
		clean(t, z.stores[id], id)
	}
}
