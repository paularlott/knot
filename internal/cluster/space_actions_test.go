package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/api/api_utils"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container/helper"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util/crypt"
	"github.com/paularlott/knot/internal/util/rest"
)

// host is what a server runs spaces on: a Docker daemon, and a directory that
// holds the state of the VMs of fakeVirsh.
type host struct {
	mu         sync.Mutex
	name       string
	docker     *httptest.Server
	virt       string
	containers map[string]string // name to id
	volumes    map[string]bool
	asked      int
	made       int
	down       bool // its Docker answers with a failure
}

func (h *host) fail(down bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.down = down
}

func newHost(t *testing.T, name string) *host {
	h := &host{name: name, virt: t.TempDir(), containers: map[string]string{}, volumes: map[string]bool{}}
	h.docker = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.docker.Close)
	images := filepath.Join(h.virt, "images", "cloud-images")
	if err := os.MkdirAll(images, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(images, "debian.qcow2"), []byte("base"), 0o644); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *host) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.asked++
	answer := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if v != nil {
			json.NewEncoder(w).Encode(v)
		}
	}
	if h.down {
		answer(500, map[string]string{"message": "not up yet"})
		return
	}
	path := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1.41/"), "/")
	switch {
	case path[0] == "images":
		answer(200, struct{}{})
	case path[0] == "volumes" && r.Method == http.MethodDelete:
		if !h.volumes[path[1]] {
			answer(404, nil)
			return
		}
		delete(h.volumes, path[1])
		answer(204, nil)
	case path[0] == "volumes" && r.Method == http.MethodGet:
		if !h.volumes[path[1]] {
			answer(404, nil)
			return
		}
		driver := "local"
		if strings.HasSuffix(path[1], "-other") {
			driver = "other"
		}
		answer(200, map[string]string{"Name": path[1], "Driver": driver})
	case path[0] == "volumes":
		var volume struct{ Name string }
		json.NewDecoder(r.Body).Decode(&volume)
		h.volumes[volume.Name] = true
		answer(201, volume)
	case path[1] == "json":
		list := []map[string]any{}
		for name, id := range h.containers {
			list = append(list, map[string]any{"Id": id, "Names": []string{"/" + name}})
		}
		answer(200, list)
	case path[1] == "create":
		var container struct{ HostConfig struct{ Binds []string } }
		json.NewDecoder(r.Body).Decode(&container)
		for _, bind := range container.HostConfig.Binds { // Docker makes those there aren't
			h.volumes[strings.Split(bind, ":")[0]] = true
		}
		h.made++
		id := fmt.Sprintf("%s-%d", h.name, h.made)
		h.containers[r.URL.Query().Get("name")] = id
		answer(201, map[string]string{"Id": id})
	default:
		name := ""
		for n, id := range h.containers {
			if n == path[1] || id == path[1] {
				name = n
			}
		}
		switch {
		case name == "":
			answer(404, map[string]string{"message": "no such container"})
		case r.Method == http.MethodDelete || path[2] == "stop":
			delete(h.containers, name)
			answer(204, nil)
		case path[2] == "start":
			answer(204, nil)
		default:
			answer(200, map[string]any{"State": map[string]any{"Running": true, "Status": "running"}})
		}
	}
}

// holds lists what the host has: running containers and VMs, volumes and disks.
func (h *host) holds() (running, stored []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	running = slices.Collect(maps.Values(h.containers))
	stored = slices.Collect(maps.Keys(h.volumes))
	states, _ := filepath.Glob(filepath.Join(h.virt, "*.state"))
	for _, file := range states {
		if state, _ := os.ReadFile(file); strings.TrimSpace(string(state)) == "running" {
			running = append(running, strings.TrimSuffix(filepath.Base(file), ".state"))
		}
	}
	disks, _ := filepath.Glob(filepath.Join(h.virt, "images", "*", "disk.qcow2"))
	return running, append(stored, disks...)
}

const fakeVirsh = `#!/bin/sh
d="$FAKE_VIRT"
case "$(basename "$0")" in
virt-install)
	while [ $# -gt 0 ]; do [ "$1" = --name ] && n="$2"; shift; done
	echo running > "$d/$n.state";;
qemu-img)
	for a; do case "$a" in *disk.qcow2) echo disk > "$a";; esac; done;;
virsh)
	shift 2; c="$1"; n="$2"
	case "$c" in
	list) for f in "$d"/*.state; do [ -f "$f" ] && grep -q running "$f" && basename "$f" .state; done; exit 0;;
	net-list) echo default; exit 0;;
	esac
	[ -f "$d/$n.state" ] || { echo "error: failed to get domain '$n'" >&2; exit 1; }
	case "$c" in
	domstate) cat "$d/$n.state";;
	shutdown|destroy) echo "shut off" > "$d/$n.state";;
	start) echo running > "$d/$n.state";;
	undefine) rm "$d/$n.state";;
	esac;;
*)
	for a; do case "$a" in *.iso.new) echo iso > "$a";; esac; done;;
esac
exit 0
`

type nodesTransport struct {
	service.Transport
	node *gossip.Node

	mu     sync.Mutex
	raised map[string]string // event id to its type and space
	done   map[string]int    // events dealt with, by type and space
}

func (n *nodesTransport) Nodes() []*gossip.Node { return []*gossip.Node{n.node} }
func (n *nodesTransport) GetNodeByIDString(id string) *gossip.Node {
	if n.node.ID.String() == id {
		return n.node
	}
	return nil
}
func (*nodesTransport) GossipSpace(*model.Space)                       {}
func (*nodesTransport) GossipUser(*model.User)                         {}
func (*nodesTransport) GossipSpaceUsageSample(*model.SpaceUsageSample) {}
func (*nodesTransport) GossipAuditLog(*model.AuditLogEntry)            {}
func (*nodesTransport) GossipPoolDefinition(*model.PoolDefinition)     {}
func (*nodesTransport) GossipPoolDrain(string)                         {}
func (*nodesTransport) GossipPoolUndrain(string)                       {}
func (n *nodesTransport) BroadcastEvent(e *service.EventEnvelope) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.raised[e.EventId] = e.EventType + " " + e.SpaceId
}
func (n *nodesTransport) NotifyEventDone(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.done[n.raised[id]]++
}
func (n *nodesTransport) count(event, space string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.done[event+" "+space]
}

func (*nodesTransport) GetAgentEndpoints() []string         { return nil }
func (*nodesTransport) IsLeader() bool                      { return true }
func (*nodesTransport) LockResource(string) (string, error) { return "lock", nil }
func (*nodesTransport) UnlockResource(string, string)       {}

// zone is two servers, sakura, which the test is, and asgard. They run in one
// process, on one database as they can with MySQL, so while asgard deals with
// a request the process is asgard.
type zone struct {
	t              *testing.T
	sakura, asgard *host
	asgardId       string
	transport      *nodesTransport
	server         *httptest.Server
	atAsgard       service.Container // asgard's own
	user           *model.User
	template       *model.Template

	mu      sync.Mutex
	actions []string // asked of asgard
}

func newZone(t *testing.T, platform string) *zone {
	t.Helper()
	bin := t.TempDir()
	for _, name := range []string{"virsh", "virt-install", "qemu-img", "cloud-localds", "genisoimage", "mkisofs", "xorriso", "xorrisofs"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(fakeVirsh), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("FAKE_VIRT", "")

	c := responsesCluster(t)
	model.SetRoleCache(nil)
	z := &zone{t: t, sakura: newHost(t, "sakura"), asgard: newHost(t, "asgard"), atAsgard: helper.NewContainerHelper()}
	db := database.GetInstance()
	prevContainers, prevTransport := service.GetContainerService(), service.GetTransport()
	prevNode, _ := db.GetCfgValue("node_id")
	prevUsers := service.GetUserService()
	t.Cleanup(func() {
		service.SetContainerService(prevContainers)
		service.SetTransport(prevTransport)
		service.SetUserService(prevUsers)
		if prevNode != nil {
			db.SaveCfgValue(prevNode)
		}
	})

	mux := http.NewServeMux()
	mux.HandleFunc("POST /cluster/spaces/{space_id}/{action}", func(w http.ResponseWriter, r *http.Request) {
		z.mu.Lock()
		defer z.mu.Unlock()
		z.become(z.asgard)
		defer z.become(z.sakura)
		action, id := r.PathValue("action"), r.PathValue("space_id")
		z.actions = append(z.actions, action)
		event := actionEvents[action]
		before := z.transport.count(event, id)
		answer := httptest.NewRecorder()
		(&nodeSpaces{Container: z.atAsgard, cluster: c}).handleAction(answer, r)
		// The runtime works on after the answer
		if _, real := z.atAsgard.(*helper.Helper); real && answer.Code == http.StatusOK {
			z.wait(action+" at asgard", func() bool { return z.transport.count(event, id) > before })
		}
		maps.Copy(w.Header(), answer.Header())
		w.WriteHeader(answer.Code)
		w.Write(answer.Body.Bytes())
	})
	z.server = httptest.NewServer(mux)
	t.Cleanup(z.server.Close)

	node := gossip.NewTestNode(gossip.NodeID(uuid.New()), "", map[string]string{
		"hostname": "asgard", "zone": "here", "runtimes": "docker,kvm", "api_endpoint": "https://knot.example.com", "direct_url": z.server.URL,
	})
	z.asgardId = node.ID.String()
	z.transport = &nodesTransport{node: node, raised: map[string]string{}, done: map[string]int{}}
	service.SetTransport(z.transport)
	service.SetUserService(api_utils.NewApiUtilsUsers())
	service.SetContainerService(&nodeSpaces{Container: helper.NewContainerHelper(), cluster: c})
	z.become(z.sakura)

	z.user = &model.User{Id: uuid.NewString(), Username: "u" + uuid.NewString()[:8], Email: uuid.NewString() + "@example.com", Active: true, Roles: []string{model.RoleAdminUUID}}
	z.template = &model.Template{Id: uuid.NewString(), Name: "t", Platform: platform, Active: true, Hash: "hash", KvmNetworkMode: model.KvmNetworkModeNat}
	if platform == model.PlatformKvm {
		z.template.Job = "image: debian\nmemory: 512M\n"
	} else {
		z.template.Job = "image: debian:13\nvolumes:\n  - ${{ .space.id }}-home:/home\n"
		z.template.Volumes = "volumes:\n  ${{ .space.id }}-home:\n"
	}
	for _, err := range []error{db.SaveUser(z.user, nil), db.SaveTemplate(z.template, nil)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	return z
}

func (z *zone) become(h *host) {
	id := z.asgardId
	if h == z.sakura {
		id = "sakura"
	}
	config.SetServerConfig(&config.ServerConfig{
		URL: "https://knot.example.com", Hostname: h.name, Zone: "here", EncryptionKey: "0123456789abcdef0123456789abcdef",
		BadgerDB: config.GetServerConfig().BadgerDB,
		Audit:    config.AuditConfig{Routing: "external"},
		Cluster:  config.ClusterConfig{Key: "cluster-key"},
		Docker:   config.DockerConfig{Host: "tcp://" + strings.TrimPrefix(h.docker.URL, "http://")},
		KVM:      config.KVMConfig{ImagesPath: filepath.Join(h.virt, "images")},
	})
	os.Setenv("FAKE_VIRT", h.virt)
	if err := database.GetInstance().SaveCfgValue(&model.CfgValue{Name: "node_id", Value: id}); err != nil {
		z.t.Error(err)
	}
}

// The last a runtime does about each action is to raise its event.
var actionEvents = map[string]string{"start": "space.started", "restart": "space.started", "stop": "space.stopped", "delete": "space.deleted"}

func (z *zone) wait(what string, ok func() bool) {
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			z.t.Errorf("timed out waiting for %s", what)
			return
		}
	}
}

// space makes a stopped space on asgard, never started.
func (z *zone) space() *model.Space {
	z.t.Helper()
	space := model.NewSpace("s"+uuid.NewString()[:8], "", z.user.Id, z.template.Id, "bash", &[]model.AltNameEntry{}, "here", "", nil)
	space.NodeId = z.asgardId
	if err := database.GetInstance().SaveSpace(space, nil); err != nil {
		z.t.Fatal(err)
	}
	return space
}

func (z *zone) stored(id string) *model.Space {
	z.t.Helper()
	space, err := database.GetInstance().GetSpace(id)
	if err != nil {
		z.t.Fatal(err)
	}
	return space
}

// has fails the test unless asgard has just so many running and stored, and
// sakura has nothing and was asked nothing.
func (z *zone) has(when string, running, stored int) {
	z.t.Helper()
	r, s := z.asgard.holds()
	if len(r) != running || len(s) != stored {
		z.t.Errorf("%s: asgard runs %v and stores %v, want %d and %d", when, r, s, running, stored)
	}
	if r, s := z.sakura.holds(); len(r)+len(s)+z.sakura.asked != 0 {
		z.t.Errorf("%s: sakura runs %v and stores %v, its Docker was asked %d times", when, r, s, z.sakura.asked)
	}
}

func (z *zone) asked(when string, want ...string) {
	z.t.Helper()
	z.mu.Lock()
	defer z.mu.Unlock()
	if !slices.Equal(z.actions, want) {
		z.t.Errorf("%s: asgard was asked to %v, want %v", when, z.actions, want)
	}
	z.actions = nil
}

// What sakura is asked to do to a space of asgard is done there, once, with
// the volume or disk the space has there.
func TestSpaceOnAnotherServer(t *testing.T) {
	for _, platform := range []string{model.PlatformDocker, model.PlatformKvm} {
		t.Run(platform, func(t *testing.T) {
			z := newZone(t, platform)
			containers, space := service.GetContainerService(), z.space()

			if err := containers.StartSpace(space, z.template, z.user); err != nil {
				t.Fatal(err)
			}
			z.has("started", 1, 1)
			z.asked("started", "start")
			if !space.IsPending && !space.IsDeployed {
				t.Error("the caller's record is as it was before the start")
			}

			first := z.stored(space.Id)
			if err := containers.RestartSpace(first); err != nil {
				t.Fatal(err)
			}
			z.has("restarted", 1, 1)
			z.asked("restarted", "restart")

			if err := containers.StopSpace(z.stored(space.Id)); err != nil {
				t.Fatal(err)
			}
			z.has("stopped", 0, 1)
			z.asked("stopped", "stop")

			if err := containers.StartSpace(z.stored(space.Id), z.template, z.user); err != nil {
				t.Fatal(err)
			}
			z.has("started again", 1, 1)
			if err := containers.StopSpace(z.stored(space.Id)); err != nil {
				t.Fatal(err)
			}
			z.asked("started and stopped again", "start", "stop")

			gone := z.stored(space.Id)
			gone.IsDeleting, gone.UpdatedAt = true, hlc.Now()
			if err := database.GetInstance().SaveSpace(gone, nil); err != nil {
				t.Fatal(err)
			}
			containers.DeleteSpace(gone)
			z.wait("the space to go", func() bool { return z.stored(space.Id).IsDeleted })
			z.has("deleted", 0, 0)
			z.asked("deleted", "delete")
		})
	}
}

// Everything that acts on several spaces, or on its own, goes the same way.
func TestCallersOnAnotherServer(t *testing.T) {
	z := newZone(t, model.PlatformDocker)
	db := database.GetInstance()
	call := func(handler http.HandlerFunc, key, value string) {
		t.Helper()
		r := httptest.NewRequest("POST", "/", nil)
		r.SetPathValue(key, value)
		w := httptest.NewRecorder()
		handler(w, r.WithContext(context.WithValue(r.Context(), "user", z.user)))
		if w.Code >= 300 {
			t.Errorf("got %d %s", w.Code, w.Body.String())
		}
	}

	space := z.space()
	space.Stack = "dev"
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	call(api.HandleStackStart, "stack_name", "dev")
	z.has("stack start", 1, 1)
	z.asked("stack start", "start")
	call(api.HandleStackStop, "stack_name", "dev")
	z.has("stack stop", 0, 1)
	z.asked("stack stop", "stop")

	call(api.HandleStackStart, "stack_name", "dev")
	call(api.HandleSpaceStopUsersSpaces, "user_id", z.user.Id)
	z.has("stop all", 0, 1)
	z.asked("stop all", "start", "stop")

	// A disabled user's space is stopped by asgard itself when it hears.
	call(api.HandleStackStart, "stack_name", "dev")
	z.asked("start", "start")
	disabled := *z.user
	disabled.Active = false
	if err := database.GetInstance().SaveUser(&disabled, nil); err != nil {
		t.Fatal(err)
	}
	z.mu.Lock() // sakura
	service.GetUserService().UpdateUserSpaces(&disabled)
	z.mu.Unlock()
	z.has("user disabled, at sakura", 1, 1)
	z.asked("user disabled, at sakura")
	z.become(z.asgard)
	stops := z.transport.count("space.stopped", space.Id)
	service.GetUserService().UpdateUserSpaces(&disabled)
	z.wait("the stop", func() bool { return z.transport.count("space.stopped", space.Id) > stops })
	z.become(z.sakura)
	z.has("user disabled, at asgard", 0, 1)
	z.asked("user disabled, at asgard")
	if err := database.GetInstance().SaveUser(z.user, nil); err != nil {
		t.Fatal(err)
	}

	call(api.HandleStackDelete, "stack_name", "dev")
	z.wait("the stack to go", func() bool { return z.stored(space.Id).IsDeleted })
	z.has("stack delete", 0, 0)
	z.asked("stack delete", "delete")

	pools := service.GetPoolService()
	pool := &model.PoolDefinition{Id: uuid.NewString(), Name: "p" + uuid.NewString()[:8], TemplateId: z.template.Id, CreatedUserId: z.user.Id, DesiredCount: 1, Active: true}
	if err := pools.Create(pool, z.user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DeletePoolDefinition(pool) })
	var member *model.Space
	z.wait("the pool's member", func() bool {
		spaces, _ := db.GetSpacesForUser(z.user.Id)
		for _, s := range spaces {
			if s.PoolId == pool.Id && s.IsDeployed && !s.IsPending {
				member = s
			}
		}
		return member != nil
	})
	if member == nil {
		t.FailNow()
	}
	z.wait("sakura to have its answer", func() bool { z.mu.Lock(); defer z.mu.Unlock(); return len(z.actions) == 1 })
	z.has("pool create", 1, 1)
	z.asked("pool create", "start")
	if member.NodeId != z.asgardId {
		t.Errorf("the member is on %s", member.NodeId)
	}
	if err := pools.Stop(pool, z.user); err != nil {
		t.Fatal(err)
	}
	z.has("pool stop", 0, 1)
	z.asked("pool stop", "stop")
	if err := pools.Delete(pool, z.user); err != nil {
		t.Fatal(err)
	}
	if err := pools.SweepOnce(); err != nil {
		t.Fatal(err)
	}
	z.wait("the member to go", func() bool { return z.stored(member.Id).IsDeleted })
	z.has("pool delete", 0, 0)
	z.asked("pool delete", "delete")
}

// recorder is a server's own container service, that does nothing.
type recorder struct {
	service.Container
	mu    sync.Mutex
	calls []string
	err   error
}

func (r *recorder) call(what string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, what)
	return r.err
}

func (r *recorder) StartSpace(*model.Space, *model.Template, *model.User) error {
	return r.call("start")
}
func (r *recorder) StopSpace(*model.Space) error    { return r.call("stop") }
func (r *recorder) RestartSpace(*model.Space) error { return r.call("restart") }
func (r *recorder) DeleteSpace(*model.Space)        { r.call("delete") }

// A start refused at asgard is a refusal at sakura, and a failure a failure.
func TestSpaceOnAnotherServerFails(t *testing.T) {
	z := newZone(t, model.PlatformDocker)
	space := z.space()
	for _, refused := range []bool{true, false} {
		own := &recorder{err: errors.New("no such image")}
		if refused {
			own.err = &service.StartRefusedError{Reason: "not on this platform"}
		}
		z.atAsgard = own
		for action, do := range z.doing(space.Id) {
			if action == "delete" {
				continue
			}
			if err := do(); err == nil || err.Error() != own.err.Error() || service.IsStartRefused(err) != refused {
				t.Errorf("%s: got %v, want %v", action, err, own.err)
			}
		}
		if len(own.calls) != 3 {
			t.Errorf("asgard did %v", own.calls)
		}
	}
}

// A start that a rule refuses at asgard is refused at sakura with the same status and
// words. A server that knows no status reads the words.
func TestRuleRefusalOnAnotherServer(t *testing.T) {
	z := newZone(t, model.PlatformDocker)
	id := z.space().Id
	own := &recorder{err: &service.StartRuleError{Status: http.StatusLocked, Reason: "the owner's account is disabled"}}
	z.atAsgard = own
	for _, action := range []string{"start", "restart"} {
		err := z.doing(id)[action]()
		var rule *service.StartRuleError
		if !errors.As(err, &rule) || rule.Status != http.StatusLocked || err.Error() != own.err.Error() {
			t.Errorf("%s: got %#v", action, err)
		}
	}

	req := httptest.NewRequest("POST", "/", nil)
	req = req.WithContext(context.WithValue(req.Context(), "user", z.user))
	req.SetPathValue("stack_name", "far")
	space := z.stored(id)
	space.Stack = "far"
	if err := database.GetInstance().SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	api.HandleStackStart(rr, req)
	if rr.Code != http.StatusLocked || !strings.Contains(rr.Body.String(), own.err.Error()) {
		t.Errorf("the stack: %d %s", rr.Code, rr.Body.String())
	}

	sent := *space
	var body strings.Builder
	if err := rest.EncodeMsgPack(&body, &sent); err != nil {
		t.Fatal(err)
	}
	r, _ := http.NewRequest("POST", z.server.URL+"/cluster/spaces/"+id+"/start", strings.NewReader(body.String()))
	r.Header.Set("Content-Type", rest.ContentTypeMsgPack)
	r.Header.Set("Accept", rest.ContentTypeMsgPack)
	r.Header.Set("X-Cluster-Key", "cluster-key")
	r.Header.Set(service.ForwardedHeader, z.asgardId)
	answer, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer answer.Body.Close()
	var old struct {
		Space   *model.Space `msgpack:"space"`
		Error   string       `msgpack:"error"`
		Refused bool         `msgpack:"refused"`
	}
	if err := rest.DecodeMsgPack(answer.Body, &old); err != nil || old.Error != own.err.Error() || old.Refused || old.Space == nil {
		t.Errorf("without the status: %+v (%v)", old, err)
	}
}

func (z *zone) doing(id string) map[string]func() error {
	containers := service.GetContainerService()
	return map[string]func() error{
		"start":   func() error { return containers.StartSpace(z.stored(id), z.template, z.user) },
		"stop":    func() error { return containers.StopSpace(z.stored(id)) },
		"restart": func() error { return containers.RestartSpace(z.stored(id)) },
		"delete": func() error {
			space := z.stored(id)
			space.IsDeleting, space.UpdatedAt = true, hlc.Now()
			if err := database.GetInstance().SaveSpace(space, nil); err != nil {
				return err
			}
			containers.DeleteSpace(space)
			return nil
		},
	}
}

func TestSpaceOnAServerNotAnswering(t *testing.T) {
	for _, tc := range []struct {
		name    string
		offline bool
		says    string
	}{
		{"offline", true, "asgard, which is offline"},
		{"alive", false, "server.cluster.direct_url"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			z := newZone(t, model.PlatformDocker)
			own := &recorder{}
			service.GetContainerService().(*nodeSpaces).Container = own
			z.server.Close()
			if tc.offline {
				z.transport.node = &gossip.Node{ID: z.transport.node.ID, Metadata: z.transport.node.Metadata}
			}
			for _, action := range []string{"start", "restart", "stop", "delete"} {
				space := z.space()
				space.IsDeployed = action == "stop" || action == "restart"
				if err := database.GetInstance().SaveSpace(space, nil); err != nil {
					t.Fatal(err)
				}
				err := z.doing(space.Id)[action]()

				if action == "delete" {
					if tc.offline {
						if !slices.Equal(own.calls, []string{"delete"}) {
							t.Errorf("sakura did %v, want only the delete", own.calls)
						}
						continue
					}
					z.wait("the space to be deletable again", func() bool { return !z.stored(space.Id).IsDeleting })
				} else if stops := action == "stop" && tc.offline; stops != (err == nil) || (!stops && !strings.Contains(err.Error(), tc.says)) {
					t.Errorf("%s: got %v", action, err)
				}
				now := z.stored(space.Id)
				want := space.IsDeployed && !(action == "stop" && tc.offline)
				if now.IsDeployed != want || now.IsPending || now.IsDeleted {
					t.Errorf("%s: the space is deployed %v, pending %v, deleted %v", action, now.IsDeployed, now.IsPending, now.IsDeleted)
				}
			}
			if !tc.offline && len(own.calls) != 0 {
				t.Errorf("sakura did %v itself", own.calls)
			}
		})
	}
}

// Only the cluster key opens the endpoint, and only for a space that is there.
func TestSpaceActionEndpoint(t *testing.T) {
	z := newZone(t, model.PlatformDocker)
	own := &recorder{}
	z.atAsgard = own
	db := database.GetInstance()

	token := model.NewToken("t", z.user.Id)
	if err := db.SaveToken(token); err != nil {
		t.Fatal(err)
	}
	prevUsers := middleware.HasUsers
	middleware.HasUsers = true
	t.Cleanup(func() { middleware.HasUsers = prevUsers })
	space, moved, unknown := z.space(), z.space(), z.space()
	agentToken, err := crypt.GenerateAgentToken(space.Id, z.user.Id, "here", config.GetServerConfig().EncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	stale := *moved
	moved.NodeId, moved.UpdatedAt = "sakura", hlc.Now()
	if err := db.SaveSpace(moved, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteSpace(unknown); err != nil {
		t.Fatal(err)
	}
	gone := z.space()
	deleting := *gone
	gone.IsDeleted, gone.UpdatedAt = true, hlc.Now()
	if err := db.SaveSpace(gone, nil); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, key, mark, bearer, action string
		sent                            *model.Space
		status                          int
	}{
		{"another server", "cluster-key", z.asgardId, "", "stop", space, http.StatusOK},
		{"a space not heard of yet", "cluster-key", z.asgardId, "", "stop", unknown, http.StatusOK},
		{"a space that has moved", "cluster-key", z.asgardId, "", "stop", &stale, http.StatusConflict},
		{"a space that is deleted", "cluster-key", z.asgardId, "", "stop", &deleting, http.StatusNotFound},
		{"no such action", "cluster-key", z.asgardId, "", "pause", space, http.StatusNotFound},
		{"for another server, final", "cluster-key", "sakura final", "", "stop", space, http.StatusConflict},
		{"no mark", "cluster-key", "", "", "stop", space, http.StatusUnauthorized},
		{"no key", "", z.asgardId, "", "stop", space, http.StatusUnauthorized},
		{"wrong key", "cluster-kez", z.asgardId, "", "stop", space, http.StatusUnauthorized},
		{"a user's token", "", z.asgardId, token.Id, "stop", space, http.StatusUnauthorized},
		{"a space's token", "", z.asgardId, agentToken, "stop", space, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			own.calls = nil
			var body strings.Builder
			if err := rest.EncodeMsgPack(&body, tc.sent); err != nil {
				t.Fatal(err)
			}
			r, _ := http.NewRequest("POST", z.server.URL+"/cluster/spaces/"+tc.sent.Id+"/"+tc.action, strings.NewReader(body.String()))
			r.Header.Set("Content-Type", rest.ContentTypeMsgPack)
			for name, value := range map[string]string{"X-Cluster-Key": tc.key, service.ForwardedHeader: tc.mark, "X-Cluster-User-Id": z.user.Id} {
				if value != "" {
					r.Header.Set(name, value)
				}
			}
			if tc.bearer != "" {
				r.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			resp, err := http.DefaultClient.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.status || (len(own.calls) == 1) != (tc.status == http.StatusOK) {
				t.Errorf("got %d, want %d; asgard did %v", resp.StatusCode, tc.status, own.calls)
			}
		})
	}

	// To delete what is deleted is no failure, which would bring it back.
	own.calls = nil
	if err := service.GetContainerService().(*nodeSpaces).call(z.asgardId, "delete", &deleting); err != nil {
		t.Error(err)
	}
	if len(own.calls) != 0 || !z.stored(gone.Id).IsDeleted {
		t.Errorf("asgard did %v, deleted %v", own.calls, z.stored(gone.Id).IsDeleted)
	}
}

// A server that starts leaves alone what another was deleting.
func TestStartOfServerLeavesOthersSpaces(t *testing.T) {
	z := newZone(t, model.PlatformDocker)
	space := z.space()
	space.IsDeleting = true
	if err := database.GetInstance().SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	service.GetContainerService().CleanupOnBoot()
	time.Sleep(200 * time.Millisecond)
	if now := z.stored(space.Id); now.IsDeleted || !now.IsDeleting {
		t.Errorf("deleted %v, deleting %v", now.IsDeleted, now.IsDeleting)
	}
	z.has("sakura started", 0, 0)
}

// A pool's member on a server that is down doesn't hold up the others.
func TestPoolMemberOnOfflineServer(t *testing.T) {
	z := newZone(t, model.PlatformDocker)
	own := &recorder{}
	service.GetContainerService().(*nodeSpaces).Container = own
	z.transport.node = &gossip.Node{ID: z.transport.node.ID, Metadata: z.transport.node.Metadata}
	db := database.GetInstance()
	pool := &model.PoolDefinition{Id: uuid.NewString(), Name: "p" + uuid.NewString()[:8], TemplateId: z.template.Id, CreatedUserId: z.user.Id, DesiredCount: 2, Active: true, Zone: "here"}
	if err := db.SavePoolDefinition(pool, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DeletePoolDefinition(pool) })
	for i, node := range []string{z.asgardId, "sakura"} {
		member := z.space()
		member.PoolId, member.NodeId, member.Name = pool.Id, node, fmt.Sprintf("%s-%d", pool.Name, i)
		if err := db.SaveSpace(member, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteSpace(member) })
	}
	if err := service.GetPoolService().SweepOnce(); err != nil {
		t.Fatal(err)
	}
	z.wait("the other member's start", func() bool { own.mu.Lock(); defer own.mu.Unlock(); return slices.Equal(own.calls, []string{"start"}) })
}
