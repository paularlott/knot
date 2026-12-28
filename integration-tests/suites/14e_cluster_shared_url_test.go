//go:build integration

package suites

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
)

// front is a proxy that sends everything to one server, keeping the Host asked
// for, as a load balancer does. It counts the POSTs and DELETEs it is sent.
type front struct {
	*httptest.Server
	port   int
	mu     sync.Mutex
	target *url.URL
	calls  map[string]int
}

func startFront(t *testing.T) *front {
	t.Helper()
	f := &front{calls: map[string]int{}}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			f.mu.Lock()
			defer f.mu.Unlock()
			r.SetURL(f.target)
			r.SetXForwarded()
			r.Out.Host = r.In.Host
		},
		FlushInterval: -1,
	}
	f.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		if r.Method == http.MethodPost || r.Method == http.MethodDelete {
			f.calls[r.Method+" "+r.URL.Path]++
		}
		ready := f.target != nil
		f.mu.Unlock()
		if !ready {
			http.Error(w, "the server has not started", http.StatusBadGateway)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	// On every interface: spaces fetch their agent through it.
	port, err := harness.FreePort()
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	listener, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", port))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f.Listener.Close()
	f.Listener, f.port = listener, port
	f.Start()
	t.Cleanup(f.Close)
	return f
}

func (f *front) sendTo(t *testing.T, s *harness.Server) {
	t.Helper()
	target, err := url.Parse(s.BaseURL)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.target = target
	f.mu.Unlock()
}

// once fails the test unless the request reached the front once since it was
// last asked: more is a loop.
func (f *front) once(t *testing.T, call string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if n := f.calls[call]; n != 1 {
		t.Errorf("%s reached the first server %d times, want once", call, n)
	}
	delete(f.calls, call)
}

// TestClusterSharedURL runs two servers with one server.url, behind a proxy
// that always sends to the first, and works a space and a volume on the second
// through it. The wildcard domain has each server answer only to the host of
// server.url, which their own addresses don't have.
func TestClusterSharedURL(t *testing.T) {
	harness.Feature(t, "cluster-shared-url")
	for _, gossip := range []string{"tcp", "http"} {
		t.Run(gossip, func(t *testing.T) { testClusterSharedURL(t, gossip) })
	}
}

func testClusterSharedURL(t *testing.T, gossip string) {
	frontA, frontB := startFront(t), startFront(t)
	sharedURL := fmt.Sprintf("http://%s:%d", harness.LanIP(), frontA.port)

	// Each server fetches its own copy of the manifest, so the fetches of
	// each can be told apart.
	manifest, err := os.ReadFile("../../internal/specwizard/manifest.toml")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	fetches := map[string]int{}
	images := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		fetches[r.URL.Path]++
		mu.Unlock()
		w.Write(manifest)
	}))
	t.Cleanup(images.Close)
	fetched := func(name string) int {
		mu.Lock()
		defer mu.Unlock()
		return fetches["/"+name]
	}

	bindA, bindB := freePorts(t, 2)
	addrA, addrB := fmt.Sprintf("127.0.0.1:%d", bindA), fmt.Sprintf("127.0.0.1:%d", bindB)
	if gossip == "http" {
		addrA, addrB = fmt.Sprintf("http://127.0.0.1:%d", frontA.port), fmt.Sprintf("http://127.0.0.1:%d", frontB.port)
	}
	boot := func(name, addr, peer string, f *front) *harness.Server {
		t.Helper()
		args := []string{
			"--url", sharedURL,
			"--wildcard-domain", "*.shared.test",
			"--hostname", name,
			"--base-image-registry-user", name, // only for ranBy
			"--cluster-key", "0123456789abcdef0123456789abcdef",
			"--cluster-advertise-addr", addr,
			"--cluster-peer", peer,
			"--base-images-update-enabled",
			"--base-images-update-url", images.URL + "/" + name,
		}
		if gossip == "tcp" {
			args = append(args, "--cluster-bind-addr", addr)
		}
		s, err := harness.StartServer(cfg, bins, "shared"+gossip+name, args...)
		if err != nil {
			t.Fatalf("boot %s: %v", name, err)
		}
		t.Cleanup(s.Stop)
		f.sendTo(t, s)
		return s
	}
	nodeA := boot("sakura", addrA, addrB, frontA)
	boot("asgard", addrB, addrA, frontB)

	// Clients only have the shared URL. Stop knows nothing of spaces made
	// through it, so the test itself waits for them to go.
	shared := &harness.Server{Name: nodeA.Name, Config: cfg, BaseURL: sharedURL, LogPath: nodeA.LogPath}
	admin, err := harness.ProvisionAdmin(shared, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatalf("provision admin: %v", err)
	}
	c := admin.Client

	// The second server, once it has said what it can run.
	idB := ""
	if !waitForCond(90, func() bool {
		ctx, cancel := testCtx(15)
		defer cancel()
		nodes, _, err := c.GetClusterInfo(ctx)
		if err != nil {
			return false
		}
		for _, n := range *nodes {
			if n.Metadata["hostname"] == "asgard" && strings.EqualFold(n.State, "alive") && n.Metadata["runtimes"] != "" {
				idB = n.Id
			}
		}
		return idB != ""
	}) {
		t.Fatalf("the second server never joined\nserver log tail:\n%s", nodeA.LogTail(40))
	}

	template, err := harness.CreateTemplate(shared, c, uniqueName("it-shared-tpl"), harness.TemplateOptions{})
	if err != nil {
		t.Fatalf("create template: %v", err)
	}
	ctx, cancel := testCtx(600)
	defer cancel()
	space, code, err := c.CreateSpace(ctx, &apiclient.SpaceRequest{
		Name: "it-shared-" + gossip, TemplateId: template, UserId: admin.Id, Shell: "bash", SelectedNodeId: idB,
	})
	if err != nil {
		t.Fatalf("create space on the second server: %v (status %d)", err, code)
	}
	t.Cleanup(func() { harness.DeleteSpaceAndWaitGone(t, c, space) })
	path := "/api/spaces/" + space

	if code, err := c.StartSpace(ctx, space); err != nil {
		t.Fatalf("start: %v (status %d)", err, code)
	}
	frontA.once(t, "POST "+path+"/start")
	harness.WaitForSpaceReady(t, shared, c, space)

	// The container is made anew, so the file goes.
	harness.RunCommand(t, c, space, 60, "touch", "/tmp/before-restart")
	if code, err := c.RestartSpace(ctx, space); err != nil {
		t.Fatalf("restart: %v (status %d)", err, code)
	}
	frontA.once(t, "POST "+path+"/restart")
	if !waitForCond(180, func() bool {
		out, err := harness.TryRunCommand(c, space, 30, "sh", "-c", "test -e /tmp/before-restart && echo OLD || echo NEW")
		return err == nil && strings.TrimSpace(out) == "NEW"
	}) {
		t.Fatal("the space did not come back anew from its restart")
	}

	if code, err := c.StopSpace(ctx, space); err != nil {
		t.Fatalf("stop: %v (status %d)", err, code)
	}
	frontA.once(t, "POST "+path+"/stop")
	waitFor(t, 90, func() bool {
		s, _, err := c.GetSpace(ctx, space)
		return err == nil && !s.IsDeployed && !s.IsPending
	})

	if code, err := c.DeleteSpace(ctx, space); err != nil {
		t.Fatalf("delete: %v (status %d)", err, code)
	}
	frontA.once(t, "DELETE "+path)
	waitFor(t, 120, func() bool {
		_, code, _ := c.GetSpace(ctx, space)
		return code == http.StatusNotFound
	})

	t.Run("stack and pool", func(t *testing.T) { testSharedURLStackAndPool(t, shared, admin, idB) })

	name := uniqueName("it-shared-vol")
	volume, code, err := c.CreateVolume(ctx, &apiclient.VolumeCreateRequest{
		Name: name, Definition: "volumes:\n  " + name + ":\n", Platform: "container", NodeId: idB,
	})
	if err != nil {
		t.Fatalf("create volume: %v (status %d)", err, code)
	}
	t.Cleanup(func() {
		ctx, cancel := testCtx(60)
		defer cancel()
		c.StopVolume(ctx, volume.VolumeId)
		c.DeleteVolume(ctx, volume.VolumeId)
	})
	// Each change comes back to the first server by gossip.
	active := func(want bool) func() bool {
		return func() bool {
			v, _, err := c.GetVolume(ctx, volume.VolumeId)
			return err == nil && v.Active == want
		}
	}
	if _, code, err := c.StartVolume(ctx, volume.VolumeId); err != nil {
		t.Fatalf("start volume: %v (status %d)", err, code)
	}
	frontA.once(t, "POST /api/volumes/"+volume.VolumeId+"/start")
	waitFor(t, 60, active(true))
	if v, _, err := c.GetVolume(ctx, volume.VolumeId); err != nil || v.NodeId != idB {
		t.Errorf("the volume started on %+v (%v), want node %s", v, err, idB)
	}
	if code, err := c.StopVolume(ctx, volume.VolumeId); err != nil {
		t.Fatalf("stop volume: %v (status %d)", err, code)
	}
	frontA.once(t, "POST /api/volumes/"+volume.VolumeId+"/stop")
	waitFor(t, 60, active(false))

	// Both have fetched the manifest once, at start.
	waitFor(t, 60, func() bool { return fetched("sakura") > 0 && fetched("asgard") > 0 })
	beforeA, beforeB := fetched("sakura"), fetched("asgard")
	cmd := exec.Command(bins.Server, "admin", "refresh-base-images", "--server", sharedURL, "--token", admin.Token)
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "HOME="+cmd.Dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("refresh-base-images: %v\n%s", err, out)
	}
	if a, b := fetched("sakura")-beforeA, fetched("asgard")-beforeB; a != 1 || b != 1 {
		t.Errorf("the refresh fetched %d and %d times, want once on each server\n%s", a, b, out)
	}
	if !strings.Contains(string(out), "asgard: ") || strings.Contains(string(out), "failed") {
		t.Errorf("refresh-base-images said:\n%s", out)
	}
}

// ranBy lists the servers that made the running containers of a space, one for
// each container. The template has them say so.
func ranBy(t *testing.T, space string) []string {
	t.Helper()
	out, err := exec.Command(cfg.Runtime, "ps", "-q").Output()
	if err != nil {
		t.Fatalf("%s ps: %v", cfg.Runtime, err)
	}
	var servers []string
	for _, id := range strings.Fields(string(out)) {
		env, err := exec.Command(cfg.Runtime, "inspect", "--format", "{{range .Config.Env}}{{println .}}{{end}}", id).Output()
		if err != nil || !strings.Contains(string(env), "KNOT_SPACEID="+space+"\n") {
			continue
		}
		for _, line := range strings.Split(string(env), "\n") {
			if server, ok := strings.CutPrefix(line, "RAN_BY="); ok {
				servers = append(servers, server)
			}
		}
	}
	return servers
}

// testSharedURLStackAndPool works a stack on the second server, and a pool
// with members on both, through the first. The servers share one container
// runtime, where a space's container has the same name whichever of them makes
// it, so a second copy can't start beside the first: what shows a space run by
// the wrong server is who made its container.
func testSharedURLStackAndPool(t *testing.T, s *harness.Server, admin *harness.User, idB string) {
	if cfg.Runtime == "apple" {
		t.Skip("reads the containers with docker or podman")
	}
	c := admin.Client
	ctx, cancel := testCtx(900)
	defer cancel()
	template, err := harness.CreateTemplate(s, c, uniqueName("it-shared-many"), harness.TemplateOptions{
		ExtraEnv: []string{"RAN_BY=${{ .server.base_image_registry_user }}"},
		Volumes:  "volumes:\n  ${{ .space.id }}-shared:\n",
		Mounts:   []string{"${{ .space.id }}-shared:/shared"},
	})
	if err != nil {
		t.Fatalf("create template: %v", err)
	}

	// running waits for the spaces to run, or not, and checks what they have.
	running := func(want bool, spaces map[string]string) {
		t.Helper()
		for id, server := range spaces {
			if !waitForCond(180, func() bool {
				space, _, err := c.GetSpace(ctx, id)
				return err == nil && space.IsDeployed == want && !space.IsPending
			}) {
				t.Fatalf("space %s: never got to running %v\n%s", id, want, s.LogTail(40))
			}
			by := ranBy(t, id)
			if want && (len(by) != 1 || by[0] != server) || !want && len(by) != 0 {
				t.Errorf("space %s of %s: running %v, its containers were made by %v", id, server, want, by)
			}
			if volumes := runtimeVolumes(t, id); len(volumes) != 1 {
				t.Errorf("space %s has the volumes %v, want one", id, volumes)
			}
		}
	}
	gone := func(spaces map[string]string) {
		t.Helper()
		for id := range spaces {
			if !waitForCond(180, func() bool {
				_, code, _ := c.GetSpace(ctx, id)
				return code == http.StatusNotFound && len(ranBy(t, id)) == 0 && len(runtimeVolumes(t, id)) == 0
			}) {
				t.Errorf("space %s: left containers of %v and the volumes %v", id, ranBy(t, id), runtimeVolumes(t, id))
			}
		}
	}
	do := func(what string, call func(context.Context, string) (int, error), name string) {
		t.Helper()
		if code, err := call(ctx, name); err != nil {
			t.Fatalf("%s: %v (status %d)", what, err, code)
		}
	}

	stack := uniqueName("it-shared-stack")
	spaces, db := map[string]string{}, ""
	for _, name := range []string{"db", "web"} {
		request := &apiclient.SpaceRequest{
			Name: uniqueName("it-shared-" + name), TemplateId: template, UserId: admin.Id, Shell: "bash", SelectedNodeId: idB, Stack: stack,
		}
		if name == "web" {
			request.DependsOn = []string{db} // so it is started after
		}
		id, code, err := c.CreateSpace(ctx, request)
		if err != nil {
			t.Fatalf("create %s: %v (status %d)", name, err, code)
		}
		t.Cleanup(func() { harness.DeleteSpaceAndWaitGone(t, c, id) })
		spaces[id], db = "asgard", id
	}
	do("start stack", c.StartStack, stack)
	running(true, spaces)
	for id := range spaces {
		harness.WaitForSpaceReady(t, s, c, id)
		harness.RunCommand(t, c, id, 60, "sh", "-c", "sudo -n chmod 777 /shared && echo kept > /shared/file")
	}
	do("stop stack", c.StopStack, stack)
	running(false, spaces)
	do("start stack again", c.StartStack, stack)
	running(true, spaces)
	for id := range spaces {
		harness.WaitForSpaceReady(t, s, c, id)
		if out := harness.RunCommand(t, c, id, 60, "cat", "/shared/file"); strings.TrimSpace(out) != "kept" {
			t.Errorf("space %s has lost its volume: %q", id, out)
		}
	}
	do("stop stack to delete it", c.StopStack, stack)
	running(false, spaces)
	do("delete stack", c.DeleteStack, stack)
	gone(spaces)

	// Each member goes to the server with fewer spaces.
	pool := uniqueName("it-shared-pool")
	if _, code, err := c.CreatePool(ctx, &apiclient.PoolRequest{Name: pool, TemplateId: template, DesiredCount: 4, Active: true}); err != nil {
		t.Fatalf("create pool: %v (status %d)", err, code)
	}
	t.Cleanup(func() {
		ctx, cancel := testCtx(60)
		defer cancel()
		c.StopPool(ctx, pool)
		c.DeletePool(ctx, pool)
	})
	members, onB := map[string]string{}, 0
	info, code, err := c.GetPool(ctx, pool)
	if err != nil || len(info.Members) != 4 {
		t.Fatalf("get pool: %+v, %v (status %d)", info, err, code)
	}
	for _, m := range info.Members {
		space, code, err := c.GetSpace(ctx, m.Id)
		if err != nil {
			t.Fatalf("get member: %v (status %d)", err, code)
		}
		members[m.Id] = "sakura"
		if space.NodeId == idB {
			members[m.Id] = "asgard"
			onB++
		}
	}
	if onB == 0 {
		t.Fatal("no member is on the second server")
	}
	running(true, members)
	do("stop pool", c.StopPool, pool)
	running(false, members)
	do("start pool", func(ctx context.Context, pool string) (int, error) {
		_, code, err := c.StartPool(ctx, pool)
		return code, err
	}, pool)
	running(true, members)
	do("stop pool to delete it", c.StopPool, pool)
	running(false, members)
	do("delete pool", c.DeletePool, pool)
	gone(members)
}
