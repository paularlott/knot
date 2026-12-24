package command_files

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
)

// gated is a client whose requests to the server fail while gate says so.
func gated(t *testing.T, client *apiclient.ApiClient, gate func(r *http.Request) bool) *apiclient.ApiClient {
	t.Helper()
	to, err := url.Parse(client.GetBaseURL())
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(to)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gate(r) {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	c, err := apiclient.NewClient(srv.URL, "token", true)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// statusRig is a sync project watching r's directory, through a server that
// can be down.
type statusRig struct {
	*deleteRig
	down atomic.Bool  // every request fails
	puts atomic.Bool  // uploads fail
	bad  atomic.Int32 // requests failed
	m    *ProjectManager
	ev   *fakeEvents
}

func newStatusRig(t *testing.T, r *deleteRig, mode string) *statusRig {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("APPDATA", home)
	s := &statusRig{deleteRig: r, ev: &fakeEvents{}}
	client := gated(t, r.client, func(q *http.Request) bool {
		if s.down.Load() || (s.puts.Load() && q.Method == http.MethodPut) {
			s.bad.Add(1)
			return true
		}
		return false
	})
	s.m = NewProjectManager(context.Background(), t.TempDir(), fixedClient(client), (&logBuf{}).logger())
	s.m.follow = s.ev.follow
	if _, err := s.m.Start("name = \"p\"\n[[sync]]\nname = \"a\"\nmode = \""+mode+"\"\nlocal = \""+filepath.ToSlash(r.dir)+"\"\nremote = \"sync-test:md/\"\n", ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.m.StopAll)
	waitUntil(t, "watching", func() bool { return jobState(s.m, "p", "a").State == "watching" })
	return s
}

func (s *statusRig) errorHas(what string) func() bool {
	return func() bool {
		e := jobState(s.m, "p", "a").Error
		return (what == "" && e == "") || (what != "" && strings.Contains(e, what))
	}
}

// fail has the server down until a look at the bucket has failed.
func (s *statusRig) fail() {
	s.t.Helper()
	s.down.Store(true)
	s.ev.filesChanged()
	waitUntil(s.t, "a look failing", s.errorHas("unavailable"))
}

// A look that works after one failed clears the error, with nothing to do;
// looks after it with nothing to do are not reported.
func TestStatusClearsWhenServerIsBack(t *testing.T) {
	s := newStatusRig(t, newDeleteRig(t, 3, modeTwoWay), "two-way")
	s.fail()
	s.down.Store(false)
	waitUntil(t, "the error cleared", s.errorHas(""))
	was := jobState(s.m, "p", "a")
	if was.State != "watching" {
		t.Errorf("state %q", was.State)
	}
	for range 2 {
		s.ev.filesChanged()
		time.Sleep(2 * settleTime)
	}
	if now := jobState(s.m, "p", "a"); now != was {
		t.Errorf("a look with nothing to do was reported: %+v, was %+v", now, was)
	}
}

// Deletions refused are still reported once the server is back.
func TestStatusKeepsRefusalAfterFailedLook(t *testing.T) {
	for _, mode := range []string{"two-way", "upload"} {
		t.Run(mode, func(t *testing.T) {
			r := newDeleteRig(t, 5, map[string]syncMode{"two-way": modeTwoWay, "upload": modeUp}[mode])
			s := newStatusRig(t, r, mode)
			s.m.StopAll()
			r.remove(true, 0, 5)
			if _, err := s.m.Start("name = \"p\"\n[[sync]]\nname = \"a\"\nmode = \""+mode+"\"\nlocal = \""+filepath.ToSlash(r.dir)+"\"\nremote = \"sync-test:md/\"\n", ""); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, "the refusal", s.errorHas("refusing to delete 5 files"))
			s.down.Store(true)
			if mode == "two-way" {
				s.fail()
				s.down.Store(false)
			} else {
				// A sync up does not look at the bucket: an upload fails.
				writeFile(t, filepath.Join(r.dir, "new.txt"), "n")
				waitUntil(t, "an upload failing", s.errorHas("unavailable"))
				s.down.Store(false)
				waitUntil(t, "the upload", func() bool { _, ok := remoteContent(t, r.client, "sync-test", "md/new.txt"); return ok })
			}
			waitUntil(t, "the refusal again", func() bool {
				e := jobState(s.m, "p", "a").Error
				return strings.Contains(e, "refusing to delete 5 files") && !strings.Contains(e, "unavailable")
			})
			time.Sleep(3 * settleTime)
			if !s.errorHas("refusing to delete 5 files")() {
				t.Errorf("status %+v", jobState(s.m, "p", "a"))
			}
		})
	}
}

// A pass that failed is still an error, a look failing after it or not, until
// what it could not do is done.
func TestStatusKeepsFailedPass(t *testing.T) {
	s := newStatusRig(t, newDeleteRig(t, 3, modeTwoWay), "two-way")
	s.puts.Store(true)
	writeFile(t, filepath.Join(s.dir, "new.txt"), "n")
	waitUntil(t, "the upload failing", s.errorHas("new.txt"))
	s.fail()
	s.down.Store(false)
	waitUntil(t, "the upload failing again", s.errorHas("new.txt"))
	s.ev.filesChanged()
	time.Sleep(3 * settleTime)
	if !s.errorHas("new.txt")() {
		t.Errorf("status %+v", jobState(s.m, "p", "a"))
	}
	// Nothing is left to do once the file has gone.
	os.Remove(filepath.Join(s.dir, "new.txt"))
	waitUntil(t, "the error cleared", s.errorHas(""))
}

// Changes read before the change feed failed part way are not forgotten.
func TestFailedLookKeepsChanges(t *testing.T) {
	r := newDeleteRig(t, 3, modeTwoWay)
	fail, pages := false, 0
	r.s.client = gated(t, r.client, func(q *http.Request) bool {
		if !strings.HasPrefix(q.URL.Path, "/api/files/changes/") {
			return false
		}
		v := q.URL.Query()
		v.Set("limit", "1") // a page for each change
		q.URL.RawQuery = v.Encode()
		pages++
		return fail && pages > 1
	})
	r.put(false, 3, 5)
	fail = true
	if _, _, err := r.s.gather(context.Background(), map[string]string{}, false, true); err == nil || pages < 2 {
		t.Fatalf("the second page did not fail: %v after %d", err, pages)
	}
	fail = false
	ids, full, err := r.s.gather(context.Background(), map[string]string{}, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if full {
		ids = nil
	}
	if err := r.s.pass(context.Background(), ids); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	r.want(5, 5)
}

// With the next try some way off, the event stream opening again brings it
// forward. One that keeps opening does so once: the tries stay as far apart
// as they were, whether looks or uploads fail.
func TestRetryWhenStreamIsBack(t *testing.T) {
	for _, c := range []struct {
		name          string
		uploads, back bool
	}{{"back", false, true}, {"flapping", false, false}, {"uploads failing", true, false}} {
		t.Run(c.name, func(t *testing.T) {
			s := newStatusRig(t, newDeleteRig(t, 3, modeTwoWay), "two-way")
			if c.uploads {
				s.puts.Store(true)
				writeFile(t, filepath.Join(s.dir, "new.txt"), "n")
			} else {
				s.down.Store(true)
				s.ev.filesChanged()
			}
			// Tried after 0, 2 and 6 s, and next after 14 s.
			waitUntil(t, "three tries", func() bool { return s.bad.Load() == 3 })
			time.Sleep(settleTime)
			if c.back {
				s.down.Store(false)
				s.ev.reconnect()
				from := time.Now()
				waitUntil(t, "the error cleared", s.errorHas(""))
				if took := time.Since(from); took > retrySpread+2*time.Second {
					t.Errorf("tried again after %v", took)
				}
				return
			}
			for range 50 {
				s.ev.reconnect()
				time.Sleep(100 * time.Millisecond)
			}
			if n := s.bad.Load(); n != 4 {
				t.Errorf("%d tries, want 4", n)
			}
		})
	}
}
