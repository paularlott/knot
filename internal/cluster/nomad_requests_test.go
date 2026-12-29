package cluster

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container/helper"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/service"
)

const (
	nomadServerEnv = "KNOT_TEST_NOMAD_SERVER" // the address of the stand-in Nomad
	nomadServerDir = "KNOT_TEST_NOMAD_DIR"    // where the server's database is
)

// fakeNomad runs jobs as Nomad does: one runs a while after it is made, and is
// dead a while after it is stopped.
type fakeNomad struct {
	*httptest.Server
	mu       sync.Mutex
	job      map[string]any
	runs     time.Time // when the job runs
	dies     time.Time // when it is dead, once stopped
	stopped  bool
	made     int
	stops    int
	runAfter time.Duration
	dieAfter time.Duration
	parsing  chan struct{} // told of each start, which goes on once release is closed
	release  chan struct{}
}

func newFakeNomad(t *testing.T) *fakeNomad {
	f := &fakeNomad{runAfter: 300 * time.Millisecond, dieAfter: 1500 * time.Millisecond, parsing: make(chan struct{}, 100)}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/jobs/parse" {
			f.mu.Lock()
			release := f.release
			f.mu.Unlock()
			f.parsing <- struct{}{}
			if release != nil {
				<-release
			}
			fmt.Fprint(w, `{"ID":"job","Namespace":"default","TaskGroups":[{"Tasks":[{"Name":"t","Driver":"docker"}]}]}`)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == http.MethodPost:
			var body struct{ Job map[string]any }
			json.NewDecoder(r.Body).Decode(&body)
			f.job, f.stopped, f.runs = body.Job, false, time.Now().Add(f.runAfter)
			f.made++
			fmt.Fprint(w, `{}`)
		case f.job == nil || !strings.HasSuffix(r.URL.Path, "/v1/job/job") && r.URL.Path != "/v1/jobs":
			w.WriteHeader(404)
		case r.Method == http.MethodDelete:
			if !f.stopped {
				f.stopped, f.dies = true, time.Now().Add(f.dieAfter)
			}
			f.stops++
			fmt.Fprint(w, `{}`)
		default:
			f.job["Stop"], f.job["Status"] = f.stopped, f.status()
			if r.URL.Path == "/v1/jobs" {
				json.NewEncoder(w).Encode([]any{f.job})
			} else {
				json.NewEncoder(w).Encode(f.job)
			}
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeNomad) status() string {
	switch {
	case f.stopped && time.Now().After(f.dies):
		return "dead"
	case !f.stopped && time.Now().Before(f.runs):
		return "pending"
	}
	return "running"
}

func (f *fakeNomad) counts() (made, stops int, left bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.made, f.stops, f.job != nil && !f.stopped
}

// peerTransport sends spaces to the zone's other server, or holds them back.
type peerTransport struct {
	*nodesTransport
	mu   sync.Mutex
	peer string
	hold bool
	held []*model.Space
}

func (p *peerTransport) GossipSpace(space *model.Space) {
	sent := *space
	p.mu.Lock()
	defer p.mu.Unlock()
	p.held = append(p.held, &sent)
	p.send()
}

func (p *peerTransport) send() { // with p.mu held, so in order
	if p.hold || p.peer == "" {
		return
	}
	for _, space := range p.held {
		if data, err := json.Marshal([]*model.Space{space}); err == nil {
			if resp, err := http.Post(p.peer+"/merge", "", bytes.NewReader(data)); err == nil {
				resp.Body.Close()
			}
		}
	}
	p.held = nil
}

// TestNomadServer is a server of the tests below, in a process of its own as it
// has its own database. Asked for by itself it does nothing.
func TestNomadServer(t *testing.T) {
	if os.Getenv(nomadServerEnv) == "" {
		return
	}
	config.SetServerConfig(&config.ServerConfig{
		BadgerDB: config.BadgerDBConfig{Enabled: true, Path: os.Getenv(nomadServerDir)}, Zone: "here", EncryptionKey: "12345678901234567890123456789012",
		Nomad: config.NomadConfig{Host: os.Getenv(nomadServerEnv)},
	})
	db := database.GetInstance()
	if err := db.SaveCfgValue(&model.CfgValue{Name: "node_id", Value: newId()}); err != nil {
		t.Fatal(err)
	}
	transport := &peerTransport{nodesTransport: &nodesTransport{raised: map[string]string{}, done: map[string]int{}}}
	service.SetTransport(transport)
	c := &Cluster{logger: log.WithGroup("cluster")}
	h := helper.NewContainerHelper()

	answer := func(w http.ResponseWriter, err error) {
		if err != nil {
			http.Error(w, err.Error(), 500)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/merge", func(w http.ResponseWriter, r *http.Request) {
		var spaces []*model.Space
		err := json.NewDecoder(r.Body).Decode(&spaces)
		if err == nil {
			err = c.mergeSpaces(spaces)
		}
		answer(w, err)
	})
	mux.HandleFunc("/peer", func(w http.ResponseWriter, r *http.Request) {
		transport.mu.Lock()
		defer transport.mu.Unlock()
		if peer := r.URL.Query().Get("url"); peer != "" {
			transport.peer = peer
		}
		transport.hold = r.URL.Query().Get("hold") != ""
		transport.send()
	})
	mux.HandleFunc("/space", func(w http.ResponseWriter, r *http.Request) {
		space, err := db.GetSpace("s")
		if err != nil {
			answer(w, err)
			return
		}
		json.NewEncoder(w).Encode(space)
	})
	mux.HandleFunc("/seed", func(w http.ResponseWriter, r *http.Request) {
		if err := db.SaveUser(&model.User{Id: "u", Username: "u", Email: "u@test.local", Active: true}, nil); err != nil {
			t.Error(err)
		}
		answer(w, db.SaveTemplate(&model.Template{Id: "t", Name: "t", Platform: model.PlatformNomad, Job: `job "job" {}`}, nil))
	})
	mux.HandleFunc("/ask/{action}", func(w http.ResponseWriter, r *http.Request) {
		space, err := db.GetSpace("s")
		if err != nil {
			answer(w, err)
			return
		}
		switch r.PathValue("action") {
		case "start":
			template, err1 := db.GetTemplate("t")
			user, err2 := db.GetUser("u")
			if err1 != nil || err2 != nil {
				t.Error(err1, err2)
				return
			}
			err = h.StartSpace(space, template, user)
		case "stop":
			err = h.StopSpace(space)
		case "restart":
			err = h.RestartSpace(space)
		case "delete": // as DeleteUser does
			h.DeleteSpace(space)
			gone := *space
			gone.IsDeleted, gone.Name, gone.UpdatedAt = true, gone.Id, hlc.Now()
			if err = db.SaveSpace(&gone, []string{"IsDeleted", "Name", "UpdatedAt"}); err == nil {
				transport.GossipSpace(&gone)
			}
		}
		answer(w, err)
	})
	srv := httptest.NewServer(mux)
	fmt.Println("SERVER " + srv.URL)
	io.Copy(io.Discard, os.Stdin) // until the test is over
	os.Exit(0)
}

type nomadServer struct {
	t   *testing.T
	url string
	cmd *exec.Cmd
}

func startNomadServer(t *testing.T, nomad string) *nomadServer {
	t.Helper()
	dir, err := os.MkdirTemp("", "knot-nomad")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestNomadServer$")
	cmd.Env = append(os.Environ(), nomadServerEnv+"="+nomad, nomadServerDir+"="+dir, "PATH=/usr/bin:/bin")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stdin.Close()
		cmd.Process.Kill()
		cmd.Wait()
		os.RemoveAll(dir)
	})
	s := &nomadServer{t: t, cmd: cmd}
	lines := bufio.NewScanner(stdout)
	for s.url == "" && lines.Scan() {
		if _, url, ok := strings.Cut(lines.Text(), "SERVER "); ok {
			s.url = url
		}
	}
	if s.url == "" {
		t.Fatal("the server didn't start")
	}
	go io.Copy(io.Discard, stdout)
	return s
}

func (s *nomadServer) call(path string, body any) []byte {
	s.t.Helper()
	data, _ := json.Marshal(body)
	resp, err := http.Post(s.url+path, "application/json", bytes.NewReader(data))
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		s.t.Fatalf("%s: %d %s", path, resp.StatusCode, answer)
	}
	return answer
}

func (s *nomadServer) space() *model.Space {
	s.t.Helper()
	space := &model.Space{}
	if err := json.Unmarshal(s.call("/space", nil), space); err != nil {
		s.t.Fatal(err)
	}
	return space
}

// nomadZone is two servers of a zone, a and b, that run spaces on one Nomad.
type nomadZone struct {
	t     *testing.T
	nomad *fakeNomad
	a, b  *nomadServer
}

func newNomadZone(t *testing.T) *nomadZone {
	t.Helper()
	z := &nomadZone{t: t, nomad: newFakeNomad(t)}
	z.a, z.b = startNomadServer(t, z.nomad.URL), startNomadServer(t, z.nomad.URL)
	return z
}

func (z *nomadZone) wait(what string, is func() bool) {
	z.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if is() {
			return
		}
	}
	a, b := z.a.space(), z.b.space()
	made, stops, left := z.nomad.counts()
	z.t.Fatalf("waited in vain for %s\na: pending %v, deployed %v, deleted %v\nb: pending %v, deployed %v, deleted %v\njob made %d times, stopped %d times, left to run %v",
		what, a.IsPending, a.IsDeployed, a.IsDeleted, b.IsPending, b.IsDeployed, b.IsDeleted, made, stops, left)
}

// Any server may be asked to act on a Nomad space, and whichever is, the last
// thing asked for is what comes of it, also if the others hear of it late.
func TestLastRequestOfAnyServerWins(t *testing.T) {
	type step = func(z *nomadZone)
	ask := func(server, action string) step {
		return func(z *nomadZone) {
			s := z.a
			if server == "b" {
				s = z.b
			}
			s.call("/ask/"+action, nil)
		}
	}
	begin := func(server, action string) step { // of a start, which takes until the job is made
		return func(z *nomadZone) {
			go ask(server, action)(z)
			<-z.nomad.parsing
		}
	}
	stopping := func(z *nomadZone) {
		z.wait("the job's stop", func() bool { _, stops, _ := z.nomad.counts(); return stops > 0 })
	}
	made := func(z *nomadZone) {
		z.wait("the job to be made again", func() bool { n, _, _ := z.nomad.counts(); return n > 1 })
	}
	runsAgain := func(z *nomadZone) {
		made(z)
		z.wait("the space to run again", func() bool { s := z.a.space(); return s.IsDeployed && !s.IsPending })
	}
	stoppedAgain := func(z *nomadZone) {
		z.wait("the job to be stopped again", func() bool { _, _, left := z.nomad.counts(); return !left })
	}
	bUnheard := func(z *nomadZone) { z.b.call("/peer?hold=1", nil) }
	bHeard := func(z *nomadZone) { z.b.call("/peer", nil) }
	hold := func(z *nomadZone) {
		z.nomad.mu.Lock()
		z.nomad.release = make(chan struct{})
		z.nomad.mu.Unlock()
	}
	release := func(z *nomadZone) { close(z.nomad.release) }
	slow := func(z *nomadZone) { z.nomad.runAfter = 2 * time.Second }
	aDies := func(z *nomadZone) { z.a.cmd.Process.Kill(); z.a.cmd.Wait(); z.a = z.b }

	for name, tt := range map[string]struct {
		stopped bool // the space at first, whose job was never made
		had     bool // that it had a job before
		steps   []step
		runs    bool
		deleted bool
		left    bool // the job runs until CheckNomadJobs stops it
	}{
		"restart, stop at the other":                 {steps: []step{ask("a", "restart"), stopping, ask("b", "stop")}},
		"restart, stop heard of as the job starts":   {steps: []step{slow, ask("a", "restart"), stopping, bUnheard, ask("b", "stop"), made, bHeard}},
		"restart, stop heard of once it runs again":  {steps: []step{ask("a", "restart"), stopping, bUnheard, ask("b", "stop"), runsAgain, bHeard}},
		"restart, stop never heard of by its server": {steps: []step{ask("a", "restart"), stopping, bUnheard, ask("b", "stop"), runsAgain, stoppedAgain, bHeard}},
		"restart, stop at the other, restart":        {steps: []step{ask("a", "restart"), stopping, ask("b", "stop"), ask("a", "restart")}, runs: true},
		"stop, restart at the other":                 {steps: []step{ask("a", "stop"), stopping, ask("b", "restart")}, runs: true},
		"stop, restart at the other heard of late":   {steps: []step{ask("a", "stop"), stopping, bUnheard, ask("b", "restart"), made, func(*nomadZone) { time.Sleep(time.Second) }, bHeard}, runs: true},
		"stop, restart and stop at the other":        {steps: []step{ask("a", "stop"), stopping, ask("b", "restart"), ask("b", "stop")}},
		"first start, stop at the other":             {stopped: true, steps: []step{hold, begin("a", "start"), ask("b", "stop"), release}},
		"start, stop at the other":                   {stopped: true, had: true, steps: []step{hold, begin("a", "start"), ask("b", "stop"), release}},
		"start, stop at the other heard of late": {stopped: true, steps: []step{hold, begin("a", "start"), bUnheard, ask("b", "stop"), release, func(z *nomadZone) {
			z.wait("a to run it, or b to stop it", func() bool { _, stops, _ := z.nomad.counts(); return z.a.space().IsDeployed || stops > 0 })
		}, bHeard}},
		"first start, restart at the other":             {stopped: true, steps: []step{hold, begin("a", "start"), ask("b", "restart"), release}, runs: true},
		"restart, deleted at the other":                 {steps: []step{ask("a", "restart"), stopping, ask("b", "delete")}, deleted: true},
		"restart, deletion heard of as the job starts":  {steps: []step{slow, ask("a", "restart"), stopping, bUnheard, ask("b", "delete"), made, bHeard}, deleted: true},
		"restart, deletion heard of once it runs again": {steps: []step{ask("a", "restart"), stopping, bUnheard, ask("b", "delete"), runsAgain, bHeard}, deleted: true, left: true},
		"restart, stop at the other, its server lost":   {steps: []step{ask("a", "restart"), stopping, ask("b", "stop"), aDies}},
		"restart at the other, first asked server lost": {steps: []step{ask("a", "stop"), stopping, ask("b", "restart"), aDies}, runs: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			z := newNomadZone(t)
			space := &model.Space{Id: "s", Name: "app", UserId: "u", TemplateId: "t", Zone: "here", IsDeployed: true, NomadNamespace: "default", ContainerId: "job", UpdatedAt: hlc.Now(), CreatedAt: time.Now(), StartedAt: time.Now()}
			if tt.stopped {
				space.IsDeployed = false
				if !tt.had {
					space.NomadNamespace, space.ContainerId = "", ""
				}
			} else {
				z.nomad.job, z.nomad.made = map[string]any{"ID": "job"}, 1
			}
			for _, s := range []*nomadServer{z.a, z.b} {
				s.call("/merge", []*model.Space{space})
				s.call("/seed", nil)
			}
			z.a.call("/peer?url="+z.b.url, nil)
			z.b.call("/peer?url="+z.a.url, nil)
			for _, step := range tt.steps {
				step(z)
			}

			settled := func() bool {
				_, _, left := z.nomad.counts()
				if left != (tt.runs || tt.left) {
					return false
				}
				for _, s := range []*nomadServer{z.a, z.b} {
					now := s.space()
					if now.IsDeleted != tt.deleted || !tt.deleted && (now.IsPending || now.StartFailed || now.IsDeployed != tt.runs) {
						return false
					}
				}
				return true
			}
			z.wait("both servers to agree with what was asked", settled)
			// and stay so
			time.Sleep(3 * time.Second)
			z.wait("both servers to agree again", settled)
			if name := z.b.space().Name; !tt.deleted && name != "app" {
				t.Errorf("the space is called %q", name)
			}
		})
	}
}
