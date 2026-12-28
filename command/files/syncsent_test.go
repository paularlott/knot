package command_files

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/build"
)

// lossyRig is a two-way sync, its passes made by the test, whose way to the
// server can lose the answer to a change.
type lossyRig struct {
	t     *testing.T
	s     *syncer
	opt   syncOptions
	dir   string
	dirty map[string]string
	other *apiclient.ApiClient // someone else, straight to the server
	mine  *apiclient.ApiClient

	lose   atomic.Bool                        // changes are made and their answers lost
	refuse atomic.Bool                        // nothing reaches the server
	before atomic.Pointer[func()]             // run once as a change arrives, before it is made
	hold   atomic.Pointer[chan *http.Request] // changes are kept, to be made late
	lost   atomic.Int64
	// copying, when set, takes the copies asked for (see copies).
	copying atomic.Pointer[func(http.ResponseWriter, *http.Request)]
	random  func() bool // when set, says whether an answer is lost
	// over, when set, is told of the content of f that what is here replaced in
	// the bucket, when it was what both sides last agreed on.
	over  func(content string)
	front http.Handler
}

func newLossyRig(t *testing.T) *lossyRig {
	t.Helper()
	r := &lossyRig{t: t, dir: mustReal(t, t.TempDir()), dirty: map[string]string{}}
	r.other, _ = newFilesServer(t)
	origin, _ := url.Parse(r.other.GetBaseURL())
	proxy := httputil.NewSingleHostReverseProxy(origin)
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) { panic(http.ErrAbortHandler) }
	r.front = proxy
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r.refuse.Load() {
			panic(http.ErrAbortHandler)
		}
		if req.Method == http.MethodGet {
			proxy.ServeHTTP(w, req)
			return
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		if held := r.hold.Load(); held != nil {
			*held <- req.Clone(context.Background())
			panic(http.ErrAbortHandler)
		}
		if f := r.before.Swap(nil); f != nil {
			(*f)()
		}
		if h := r.copying.Load(); h != nil && req.URL.Path == "/api/files/copy" {
			(*h)(w, req)
			return
		}
		if r.lose.Load() || r.random != nil && r.random() {
			r.lost.Add(1)
			proxy.ServeHTTP(httptest.NewRecorder(), req)
			panic(http.ErrAbortHandler)
		}
		proxy.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	var err error
	if r.mine, err = apiclient.NewClient(srv.URL, "token", true); err != nil {
		t.Fatal(err)
	}
	r.opt = syncOptions{mode: modeTwoWay, dir: r.dir, bucket: "sync-test", prefix: "l/", del: true, watching: true, statePath: filepath.Join(t.TempDir(), "state"), log: (&logBuf{}).logger()}
	// Others here, so that the directory is never empty.
	writeFile(t, filepath.Join(r.dir, "stay1"), "1")
	writeFile(t, filepath.Join(r.dir, "stay2"), "2")
	return r
}

// start starts the sync, afresh as one killed is, and makes its first pass.
func (r *lossyRig) start() {
	r.t.Helper()
	defer r.watchOver()()
	ctx := context.Background()
	r.s, r.dirty = newSyncer(r.mine, r.opt), map[string]string{}
	if err := r.s.prepare(ctx); err != nil {
		r.t.Fatal(err)
	}
	if err := r.s.loadRemote(ctx, true); err != nil {
		r.t.Fatal(err)
	}
	if err := r.s.scanLocal(); err != nil {
		r.t.Fatal(err)
	}
	r.s.pass(ctx, nil)
}

// pass makes a pass as watch does, looking at the bucket first with look.
func (r *lossyRig) pass(look bool) {
	r.t.Helper()
	defer r.watchOver()()
	ctx := context.Background()
	ids, full, err := r.s.gather(ctx, r.dirty, false, look)
	if err != nil {
		r.t.Fatal(err)
	}
	if full {
		ids = nil
	}
	r.dirty = map[string]string{}
	if err := r.s.pass(ctx, ids); err != nil {
		for _, id := range ids {
			r.dirty[id] = r.s.relFor(id)
		}
	}
}

// watchOver looks at f before a pass, and what it returns after it, for over.
func (r *lossyRig) watchOver() func() {
	if r.over == nil || r.s == nil {
		return func() {}
	}
	was, _ := remoteContent(r.t, r.other, "sync-test", "l/f")
	agreed := r.s.base["f"]
	return func() {
		here, err := os.ReadFile(filepath.Join(r.dir, "f"))
		now, _ := remoteContent(r.t, r.other, "sync-test", "l/f")
		if agreed != nil && agreed.SHA == contentSum(was) && err == nil && now == string(here) && now != was {
			r.over(was)
		}
	}
}

func contentSum(content string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(content))) }

// settle has the sync go on until there is nothing left to do.
func (r *lossyRig) settle() {
	r.t.Helper()
	for range 4 {
		r.pass(true)
	}
}

func (r *lossyRig) write(rel, content string) {
	r.t.Helper()
	writeFile(r.t, filepath.Join(r.dir, rel), content)
	r.dirty[rel] = rel
}

func (r *lossyRig) remove(rel string) {
	r.t.Helper()
	if err := os.Remove(filepath.Join(r.dir, rel)); err != nil {
		r.t.Fatal(err)
	}
	r.dirty[rel] = rel
}

func (r *lossyRig) put(rel, content string) { putRemote(r.t, r.other, "sync-test", "l/"+rel, content) }

// losing runs f with the answer to every change lost.
func (r *lossyRig) losing(f func()) {
	r.lose.Store(true)
	f()
	r.lose.Store(false)
}

// want checks that both sides hold the content given for f, "" for no file,
// and as many conflict copies as given, holding the content given.
func (r *lossyRig) want(content string, copies ...string) {
	r.t.Helper()
	got, ok := remoteContent(r.t, r.other, "sync-test", "l/f")
	if got != content || ok != (content != "") {
		r.t.Errorf("the bucket has %q (%v), want %q", got, ok, content)
	}
	data, _ := os.ReadFile(filepath.Join(r.dir, "f"))
	if string(data) != content {
		r.t.Errorf("the directory has %q, want %q", data, content)
	}
	var here []string
	for _, f := range localFiles(r.t, r.dir) {
		if strings.Contains(f, ".conflict-") {
			here = append(here, readLocal(r.t, filepath.Join(r.dir, f)))
		}
	}
	there := 0
	for _, k := range bucketKeys(r.t, r.other, "sync-test") {
		if strings.Contains(k, ".conflict-") {
			there++
		}
	}
	if fmt.Sprint(here) != fmt.Sprint(copies) || there != len(copies) {
		r.t.Errorf("copies here %q and %d in the bucket, want %q", here, there, copies)
	}
}

// eachWay runs a test with the sync carrying on after the answer is lost,
// carrying on without looking at the bucket first, and killed there.
func eachWay(t *testing.T, f func(t *testing.T, r *lossyRig, next func())) {
	for _, way := range []string{"looks", "retries", "killed"} {
		t.Run(way, func(t *testing.T) {
			r := newLossyRig(t)
			f(t, r, func() {
				switch way {
				case "retries":
					r.pass(false)
				case "killed":
					r.start()
				}
				r.settle()
			})
		})
	}
}

func TestLostAnswerNewFile(t *testing.T) {
	eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
		r.start()
		r.write("f", "one")
		r.losing(func() { r.pass(false) })
		r.write("f", "two!")
		next()
		r.want("two!")
	})
}

func TestLostAnswerFirstPass(t *testing.T) {
	r := newLossyRig(t)
	writeFile(t, filepath.Join(r.dir, "f"), "one")
	r.losing(r.start)
	r.write("f", "two!")
	r.start()
	r.settle()
	r.want("two!")
}

func TestLostAnswerChangedFile(t *testing.T) {
	eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
		r.write("f", "zero")
		r.start()
		// Several, of which only the first can be stored.
		for _, c := range []string{"one", "two!", "three"} {
			r.write("f", c)
			r.losing(func() { r.pass(false) })
		}
		r.write("f", "four")
		next()
		r.want("four")
	})
}

// A server gone for long is tried many times; what it stored is still known.
func TestLostAnswerThenDown(t *testing.T) {
	eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
		r.write("f", "zero")
		r.start()
		r.write("f", "one")
		r.losing(func() { r.pass(false) })
		r.refuse.Store(true)
		for i := range 3 * sentMax {
			r.write("f", fmt.Sprint("down ", i))
			r.pass(false)
		}
		r.refuse.Store(false)
		r.write("f", "last")
		next()
		r.want("last")
	})
}

// The change is undone here after it was sent: the undoing is the later one.
func TestLostAnswerUndone(t *testing.T) {
	eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
		r.write("f", "zero")
		r.start()
		r.write("f", "one")
		r.losing(func() { r.pass(false) })
		r.write("f", "zero")
		next()
		r.want("zero")
	})
}

func TestLostAnswerThenDeletedHere(t *testing.T) {
	for _, had := range []bool{false, true} {
		eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
			if had {
				r.write("f", "zero")
			}
			r.start()
			r.write("f", "one")
			r.losing(func() { r.pass(false) })
			r.remove("f")
			next()
			r.want("")
		})
	}
}

func TestLostAnswerDelete(t *testing.T) {
	for _, again := range []string{"", "zero", "one"} {
		eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
			r.write("f", "zero")
			r.start()
			r.remove("f")
			r.losing(func() { r.pass(false) })
			if again != "" {
				r.write("f", again) // with the content it had, too
			}
			next()
			r.want(again)
		})
	}
}

// The content sent is not what was read for its checksum: the file was
// written to in between, as one rewritten in place all the time is.
func TestLostAnswerWrittenMeanwhile(t *testing.T) {
	r := newLossyRig(t)
	r.write("f", "zero")
	r.start()
	r.write("f", "one")
	ctx := context.Background()
	ids, _, err := r.s.gather(ctx, r.dirty, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.localSHA(r.s.local["f"]); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.dir, "f"), "two")
	r.losing(func() { r.s.pass(ctx, ids) })
	r.write("f", "three")
	r.settle()
	r.want("three")
}

// A large file goes in parts; the answer to the last request is what is lost.
func TestLostAnswerInParts(t *testing.T) {
	defer func(p, a int64) { partSize, partedAt = p, a }(partSize, partedAt)
	partSize, partedAt = 1000, 2000
	eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
		r.write("f", "zero")
		r.start()
		r.write("f", strings.Repeat("one", 1000))
		afterPart = func(n int) { r.lose.Store(n == 3) }
		r.pass(false)
		afterPart = nil
		r.lose.Store(false)
		if r.lost.Load() != 1 {
			t.Fatalf("%d answers lost", r.lost.Load())
		}
		two := strings.Repeat("two", 1100)
		r.write("f", two)
		next()
		r.want(two)
	})
}

// A copy in the bucket is sent as any change is.
func TestLostAnswerCopied(t *testing.T) {
	eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
		r.write("g", "one")
		r.write("f", "zero")
		r.start()
		r.write("f", "one")
		r.losing(func() { r.pass(false) })
		r.write("f", "two!")
		next()
		r.want("two!")
	})
}

// The file copied in the bucket is changed by someone else as the copy is made:
// what they saved is not left under the name of the file sent.
func TestCopySourceChanged(t *testing.T) {
	eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
		r.write("g", "one")
		r.write("f", "zero")
		r.start()
		r.write("f", "one")
		put := func() { r.put("g", "theirs") }
		r.before.Store(&put)
		r.pass(false)
		if got, _ := remoteContent(t, r.other, "sync-test", "l/f"); got != "one" {
			t.Errorf("sent as %q", got)
		}
		next()
		r.want("one")
		if got := readLocal(t, filepath.Join(r.dir, "g")); got != "theirs" {
			t.Errorf("theirs is %q here", got)
		}
	})
}

// copies has f take every copy asked of the server, given what makes it. The
// copy is refused with a 500 when f says so, else its answer is lost.
func (r *lossyRig) copies(f func(copy func()) bool) {
	h := func(w http.ResponseWriter, req *http.Request) {
		if f(func() { r.front.ServeHTTP(httptest.NewRecorder(), req) }) {
			w.Header().Set(build.VersionHeader, build.Version)
			http.Error(w, "cannot copy", http.StatusInternalServerError)
			return
		}
		panic(http.ErrAbortHandler)
	}
	r.copying.Store(&h)
}

// A server that cannot copy is sent the content, on every pass.
func TestCopyRefused(t *testing.T) {
	eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
		var tried atomic.Int64 // several are sent at once
		r.copies(func(func()) bool { tried.Add(1); return true })
		r.write("g", "one")
		r.write("f", "zero")
		r.start()
		r.write("f", "one")
		r.write("new", "one")
		r.pass(false)
		if tried.Load() == 0 {
			t.Fatal("no copy was tried")
		}
		for _, f := range []string{"f", "new"} {
			if got, _ := remoteContent(t, r.other, "sync-test", "l/"+f); got != "one" {
				t.Errorf("%s sent as %q", f, got)
			}
		}
		next()
		r.want("one")
	})
}

// A copy is made and only its answer lost, the server there for what follows:
// with the content meant, or with what someone else had put in the file copied.
func TestCopyAnswerLost(t *testing.T) {
	for _, had := range []bool{false, true} {
		for _, source := range []string{"one", "theirs"} {
			for _, again := range []string{"", "two!"} {
				t.Run(fmt.Sprint(had, source, again), func(t *testing.T) {
					eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
						r.write("g", "one")
						if had {
							r.write("f", "zero")
						}
						r.start()
						tried := 0
						r.copies(func(copy func()) bool {
							if tried++; tried == 1 {
								if source != "one" {
									r.put("g", source)
								}
								copy()
							}
							return false
						})
						r.write("f", "one")
						r.pass(false)
						if got, _ := remoteContent(t, r.other, "sync-test", "l/f"); tried != 1 || got != source {
							t.Fatalf("%d copies tried, the bucket has %q, want %q", tried, got, source)
						}
						if r.dirty["f"] == "" {
							t.Error("the pass took the file for done")
						}
						want := "one"
						if again != "" {
							want = again
							r.write("f", again)
						}
						next()
						r.want(want)
						if got := readLocal(t, filepath.Join(r.dir, "g")); got != source {
							t.Errorf("the file copied is %q here, want %q", got, source)
						}
					})
				})
			}
		}
	}
}

// What someone else saves is theirs whenever it comes: both are kept.
func TestLostAnswerConflicts(t *testing.T) {
	for _, had := range []bool{false, true} {
		for _, when := range []string{"after", "before", "same content after"} {
			t.Run(fmt.Sprint(when, " ", had), func(t *testing.T) {
				eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
					if had {
						r.write("f", "zero")
					}
					r.start()
					r.write("f", "one")
					theirs := "theirs"
					if when == "same content after" {
						theirs = "one"
					}
					put := func() { r.put("f", theirs) }
					if when == "before" {
						r.before.Store(&put)
					}
					r.losing(func() { r.pass(false) })
					if when != "before" {
						put()
					}
					r.write("f", "two!")
					next()
					r.want(theirs, "two!")
				})
			})
		}
	}
	t.Run("deleted", func(t *testing.T) {
		eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
			r.write("f", "zero")
			r.start()
			r.remove("f")
			r.losing(func() { r.pass(false) })
			r.put("f", "theirs")
			r.write("f", "two!")
			next()
			r.want("theirs", "two!")
		})
	})
	t.Run("deleted here since", func(t *testing.T) {
		eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
			r.start()
			r.write("f", "one")
			r.losing(func() { r.pass(false) })
			r.put("f", "one") // the same content, but theirs
			r.remove("f")
			next()
			r.want("one")
		})
	})
	t.Run("mode", func(t *testing.T) {
		eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
			r.write("f", "zero")
			r.start()
			os.Chmod(filepath.Join(r.dir, "f"), 0o600)
			r.dirty["f"] = "f"
			r.losing(func() { r.pass(false) })
			r.put("f", "theirs")
			r.write("f", "two!")
			next()
			r.want("theirs", "two!")
		})
	})
}

// A version once seen to be replaced, then put back by someone else, is their
// change: the note of its sending is gone.
func TestLostAnswerPutBack(t *testing.T) {
	r := newLossyRig(t)
	r.write("f", "zero")
	r.start()
	r.write("f", "one")
	r.losing(func() { r.pass(false) })
	var kept *apiclient.FileObjectInfo
	kept, err := r.other.CopyFileObject(context.Background(), apiclient.FileCopyRequest{SourceBucket: "sync-test", SourceKey: "l/f", DestBucket: "sync-test", DestKey: "kept"})
	if err != nil {
		t.Fatal(err)
	}
	r.put("f", "theirs")
	r.settle()
	r.want("theirs", "one")
	if _, err := r.other.CopyFileObject(context.Background(), apiclient.FileCopyRequest{SourceBucket: "sync-test", SourceKey: kept.Key, DestBucket: "sync-test", DestKey: "l/f"}); err != nil {
		t.Fatal(err)
	}
	r.write("f", "two!")
	r.settle()
	r.want("one", "one", "two!")
}

// A request that arrives late cannot replace what was sent after it, nor is
// it taken for someone else's when it is what the bucket ends up with.
func TestLateRequest(t *testing.T) {
	for _, had := range []bool{false, true} {
		for _, stored := range []bool{false, true} {
			t.Run(fmt.Sprint(had, stored), func(t *testing.T) {
				r := newLossyRig(t)
				if had {
					r.write("f", "zero")
				}
				r.start()
				late := make(chan *http.Request, 10)
				r.hold.Store(&late)
				r.write("f", "one")
				r.pass(false)
				if !stored {
					r.write("f", "two!")
					r.pass(true)
				}
				r.hold.Store(nil)
				if stored {
					r.write("f", "two!")
					r.pass(true)
				}
				r.front.ServeHTTP(httptest.NewRecorder(), <-late)
				want := "one"
				if stored {
					want = "two!"
				}
				if got, _ := remoteContent(t, r.other, "sync-test", "l/f"); got != want {
					t.Fatalf("the bucket has %q, want %q", got, want)
				}
				r.write("f", "three")
				r.settle()
				r.want("three")
			})
		}
	}
}

// A directory that starts empty, its disk away, deletes nothing for what was
// being sent.
func TestLostAnswerDirectoryEmpty(t *testing.T) {
	for _, files := range [][]string{{"f"}, {"f", "stay1", "stay2"}} {
		r := newLossyRig(t)
		if len(files) == 1 {
			r.remove("stay1")
			r.remove("stay2")
		}
		r.start()
		r.write("f", "one")
		r.losing(func() { r.pass(false) })
		for _, f := range files {
			r.remove(f)
		}
		r.start()
		r.settle()
		for _, f := range files {
			if _, ok := remoteContent(t, r.other, "sync-test", "l/"+f); !ok {
				t.Errorf("%s of %v deleted from the bucket", f, files)
			}
		}
	}
}

// The notes do not outlive the state they were made with, are gone once
// nothing is being sent, and are not themselves synced.
func TestSentNotes(t *testing.T) {
	r := newLossyRig(t)
	r.opt.statePath = filepath.Join(r.dir, "state")
	r.write("f", "zero")
	r.start()
	r.write("f", "one")
	r.losing(func() { r.pass(false) })
	r.start()
	if len(r.s.sent) != 0 || len(r.s.sentFile.held) != 0 {
		t.Errorf("notes left: %v", r.s.sent)
	}
	for _, k := range bucketKeys(t, r.other, "sync-test") {
		if strings.Contains(k, "state") {
			t.Errorf("%s synced", k)
		}
	}
	// As an earlier knot leaves them: the state moved on without them.
	r.s.sent["f"] = &sentChanges{on: "another", changes: []sentChange{{key: "l/f", sha: "x"}}}
	r.s.saveSent()
	r.start()
	if len(r.s.sent) != 0 {
		t.Errorf("notes of another state kept: %v", r.s.sent)
	}
	// Nothing of them read, the sync goes on without.
	if err := os.WriteFile(r.opt.statePath+sentSuffix, []byte("not one of ours"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.start()
	r.write("f", "two!")
	r.settle()
	r.want("two!")
}

// One writer rewriting its files, answers lost at random and the sync killed
// now and then: no copy is made, and the last version wins.
func TestLostAnswersStress(t *testing.T) {
	rounds := 3000
	if testing.Short() {
		rounds = 300
	}
	rnd := rand.New(rand.NewSource(1))
	r := newLossyRig(t)
	var mu sync.Mutex
	r.random = func() bool { mu.Lock(); defer mu.Unlock(); return rnd.Intn(3) == 0 }
	chance := func(n int) bool { mu.Lock(); defer mu.Unlock(); return rnd.Intn(n) == 0 }
	r.start()
	last := map[string]string{}
	for i := range rounds {
		f := fmt.Sprint("w", i%3)
		if _, ok := last[f]; ok && chance(8) {
			r.remove(f)
			delete(last, f)
		} else {
			last[f] = fmt.Sprint("version ", i)
			if chance(10) {
				last[f] = "again" // content that comes back
			}
			r.write(f, last[f])
		}
		if chance(40) {
			r.start()
		} else {
			r.pass(chance(2))
		}
	}
	if r.lost.Load() < int64(rounds)/10 {
		t.Fatalf("only %d answers lost", r.lost.Load())
	}
	r.random = nil
	r.start()
	r.settle()
	for _, f := range localFiles(t, r.dir) {
		if strings.Contains(f, ".conflict-") {
			t.Fatalf("a copy was made: %s", f)
		}
	}
	for i := range 3 {
		f := fmt.Sprint("w", i)
		got, ok := remoteContent(t, r.other, "sync-test", "l/"+f)
		if want, has := last[f]; got != want || ok != has {
			t.Errorf("%s in the bucket is %q (%v), want %q (%v)", f, got, ok, want, has)
		}
	}
}

// With a second writer on the same file, straight to the bucket, that saves,
// deletes and puts back what it had saved before, no version either was told is
// stored is lost: each is replaced or deleted by one who had seen it, or is
// there.
func TestLostAnswersTwoWriters(t *testing.T) {
	rounds := 1500
	if testing.Short() {
		rounds = 200
	}
	ctx := context.Background()
	rnd := rand.New(rand.NewSource(2))
	r := newLossyRig(t)
	r.random = func() bool { return rnd.Intn(3) == 0 }

	// Each version is on a line of its own below those its writer had seen.
	// due are the lines that are to be somewhere.
	due := map[string]bool{}
	mark := func(content string, is bool) {
		for _, l := range strings.SplitAfter(content, "\n") {
			if is && l != "" {
				due[l] = true
			} else {
				delete(due, l)
			}
		}
	}
	mine := func() string {
		have, _ := os.ReadFile(filepath.Join(r.dir, "f"))
		return string(have)
	}
	// What both sides last agreed on, put back by the second writer, gives way
	// to a change made here to it.
	r.over = func(content string) {
		for l := range strings.SplitAfterSeq(content, "\n") {
			if !strings.Contains(mine(), l) {
				delete(due, l)
			}
		}
	}
	r.start()
	kept := "" // what the second writer can put back, kept outside the folder
	theirs := func(i int) {
		have, there := remoteContent(t, r.other, "sync-test", "l/f")
		switch n := rnd.Intn(6); {
		case n == 0 && there:
			if err := r.other.DeleteFileObject(ctx, "sync-test", "l/f"); err != nil {
				t.Error(err)
			}
			mark(have, false)
		case n == 1 && there:
			if _, err := r.other.CopyFileObject(ctx, apiclient.FileCopyRequest{SourceBucket: "sync-test", SourceKey: "l/f", DestBucket: "sync-test", DestKey: "kept"}); err != nil {
				t.Error(err)
			}
			kept = have
		case n <= 3 && kept != "":
			// Left out: a copy of what this sync sent, put back with its time
			// and mode before the sync has learnt that it was stored. It is
			// then taken for what was sent.
			r.s.mu.Lock()
			e, sum := r.s.sent["f"], contentSum(kept)
			unknown := e != nil && slices.ContainsFunc(e.changes, func(c sentChange) bool { return c.sha == sum })
			r.s.mu.Unlock()
			if n == 3 && unknown {
				return
			}
			mark(have, false)
			mark(kept, true)
			if n == 2 {
				r.put("f", kept) // saved again
			} else if _, err := r.other.CopyFileObject(ctx, apiclient.FileCopyRequest{SourceBucket: "sync-test", SourceKey: "kept", DestBucket: "sync-test", DestKey: "l/f"}); err != nil {
				t.Error(err) // as a snapshot is restored, its time and mode kept
			}
		default:
			line := fmt.Sprintf("theirs %d\n", i)
			r.put("f", have+line)
			mark(line, true)
		}
	}
	for i := range rounds {
		if mine() != "" && rnd.Intn(6) == 0 {
			mark(mine(), false)
			r.remove("f")
		} else {
			line := fmt.Sprintf("mine %d\n", i)
			r.write("f", mine()+line)
			mark(line, true)
		}
		if rnd.Intn(3) == 0 {
			// Before, after or in the place of what is being sent.
			put := func() { theirs(i) }
			if rnd.Intn(2) == 0 {
				r.before.Store(&put)
				r.pass(rnd.Intn(2) == 0)
				if f := r.before.Swap(nil); f != nil {
					(*f)()
				}
			} else {
				r.pass(false)
				put()
			}
		}
		if rnd.Intn(40) == 0 {
			r.start()
		} else {
			r.pass(rnd.Intn(2) == 0)
		}
		if i%50 == 49 {
			// Start the file again, once every line so far is accounted for.
			lose := r.random
			r.random = nil
			r.settle()
			all := ""
			for _, f := range localFiles(t, r.dir) {
				all += readLocal(t, filepath.Join(r.dir, f))
			}
			for _, k := range bucketKeys(t, r.other, "sync-test") {
				if strings.HasPrefix(k, "l/") {
					c, _ := remoteContent(t, r.other, "sync-test", k)
					all += c
				}
			}
			for l := range due {
				if !strings.Contains(all, l) {
					t.Fatalf("round %d: %q lost", i, l)
				}
			}
			clear(due)
			for _, f := range localFiles(t, r.dir) {
				if !strings.HasPrefix(f, "stay") {
					r.remove(f)
				}
			}
			r.settle()
			r.random = lose
		}
	}
}
