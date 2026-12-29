//go:build integration

package suites

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
)

// startLog is a log window: what it is sent, and "\x00" where history ends.
func startLog(t *testing.T, ctx context.Context, u *harness.User, space string) <-chan string {
	t.Helper()
	ws, _, err := wsDial(ctx, u.Token, u.Client.GetWebSocketURL()+"/logs/"+space+"/stream")
	if err != nil {
		t.Fatalf("open the log: %v", err)
	}
	t.Cleanup(func() { ws.Close() })
	lines := make(chan string, 1000)
	go func() {
		defer close(lines)
		for {
			_, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			lines <- string(data)
		}
	}()
	return lines
}

// readUntil collects lines up to one that holds text.
func readUntil(t *testing.T, lines <-chan string, text string, within time.Duration) []string {
	t.Helper()
	var got []string
	for timeout := time.After(within); ; {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatalf("the log closed before %q, after:\n%s", text, strings.Join(got, ""))
			}
			got = append(got, line)
			if strings.Contains(line, text) {
				return got
			}
		case <-timeout:
			t.Fatalf("no %q within %v, only:\n%s", text, within, strings.Join(got, ""))
		}
	}
}

// inOrder checks that each text is in the lines once, after the one before.
func inOrder(t *testing.T, what string, lines []string, texts ...string) {
	t.Helper()
	log, last := strings.Join(lines, ""), -1
	for _, text := range texts {
		at := strings.Index(log, text)
		if strings.Count(log, text) != 1 || at < last {
			t.Fatalf("%s: %q isn't there once and in its place:\n%s", what, text, log)
		}
		last = at
	}
}

// startLogServer is one of the two servers, with an admin logged in to it.
type startLogServer struct {
	*harness.Server
	u  *harness.User
	id string
}

// startLogServers boots two servers of one zone that gossip over TCP or HTTP.
func startLogServers(t *testing.T, z *lostZone, gossip string) (a, b *startLogServer) {
	t.Helper()
	bindA, bindB := freePorts(t, 2)
	addrA, addrB := fmt.Sprintf("127.0.0.1:%d", bindA), fmt.Sprintf("127.0.0.1:%d", bindB)
	var frontA, frontB *front
	if gossip == "http" {
		// Over HTTP the address is that of the web port, known once it is up
		frontA, frontB = startFront(t), startFront(t)
		addrA, addrB = fmt.Sprintf("http://127.0.0.1:%d", frontA.port), fmt.Sprintf("http://127.0.0.1:%d", frontB.port)
	}
	boot := func(name, addr, peer string, f *front) *startLogServer {
		t.Helper()
		name = "startlog" + gossip + name
		args := []string{
			"--hostname", name,
			"--cluster-key", "0123456789abcdef0123456789abcdef",
			"--cluster-advertise-addr", addr,
			"--cluster-peer", peer,
			"--files-path", filepath.Join(z.store, name),
		}
		if f == nil {
			args = append(args, "--cluster-bind-addr", addr)
		}
		s, err := harness.StartServer(cfg, bins, name, args...)
		if err != nil {
			t.Fatalf("boot %s: %v", name, err)
		}
		t.Cleanup(s.Stop)
		if f != nil {
			f.sendTo(t, s)
		}
		return &startLogServer{Server: s}
	}
	a = boot("a", addrA, addrB, frontA)
	var err error
	if a.u, err = harness.ProvisionAdmin(a.Server, "admin", "AdminPassw0rd!"); err != nil {
		t.Fatal(err)
	}
	b = boot("b", addrB, addrA, frontB)
	b.u = z.login(b.Server)

	// Each has to see both alive and ready for spaces
	for _, s := range []*startLogServer{a, b} {
		if !waitForCond(90, func() bool {
			nodes, _, err := s.u.Client.GetClusterInfo(z.ctx)
			if err != nil {
				return false
			}
			ids := map[string]string{}
			for _, n := range *nodes {
				if strings.EqualFold(n.State, "alive") && n.Metadata["runtimes"] != "" {
					ids[n.Metadata["hostname"]] = n.Id
				}
			}
			a.id, b.id = ids[a.Name], ids[b.Name]
			return a.id != "" && b.id != ""
		}) {
			t.Fatalf("%s never saw both servers", s.Name)
		}
	}
	return a, b
}

// startLogSpace makes a stopped space on a server that the other knows too.
func startLogSpace(t *testing.T, z *lostZone, on, other *startLogServer, image string) (space, name string) {
	t.Helper()
	template, err := harness.CreateTemplate(on.Server, on.u.Client, uniqueName("it_startlog"), harness.TemplateOptions{Image: image})
	if err != nil {
		t.Fatal(err)
	}
	name = uniqueName("it-startlog")
	space, code, err := on.u.Client.CreateSpace(z.ctx, &apiclient.SpaceRequest{Name: name, TemplateId: template, UserId: on.u.Id, Shell: "bash", SelectedNodeId: on.id})
	if err != nil {
		t.Fatalf("create: %v (status %d)", err, code)
	}
	t.Cleanup(func() { harness.DeleteSpaceAndWaitGone(t, on.u.Client, space) })
	if !waitForCond(60, func() bool { _, _, err := other.u.Client.GetSpace(z.ctx, space); return err == nil }) {
		t.Fatal("the space never reached the second server")
	}
	return space, name
}

// TestClusterStartLog reads the start-up logs of spaces on one server of a zone
// through the other, over both ways servers can gossip.
func TestClusterStartLog(t *testing.T) {
	harness.Feature(t, "cluster-gossip")
	if cfg.Runtime == "apple" {
		t.Skip("reads the lines that docker and podman starts write")
	}
	for _, gossip := range []string{"tcp", "http"} {
		t.Run(gossip, func(t *testing.T) {
			z := newLostZone(t)
			a, b := startLogServers(t, z, gossip)
			t.Run("failed start", func(t *testing.T) { testStartLogFailed(t, z, a, b) })
			t.Run("start", func(t *testing.T) { testStartLogRunning(t, z, a, b) })
		})
	}
}

// testStartLogFailed starts a space twice whose image can't be had.
func testStartLogFailed(t *testing.T, z *lostZone, a, b *startLogServer) {
	// A registry that takes a second to hang up
	registry, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { registry.Close() })
	go func() {
		for {
			conn, err := registry.Accept()
			if err != nil {
				return
			}
			time.AfterFunc(time.Second, func() { conn.Close() })
		}
	}()
	image := fmt.Sprintf("%s:%d/none:latest", harness.LanIP(), registry.Addr().(*net.TCPAddr).Port)
	space, name := startLogSpace(t, z, a, b, image)

	steps := []string{"Starting " + name, "Preparing volumes", "Deploying the space", "Pulling image " + image, "Couldn't pull image " + image}
	live := startLog(t, z.ctx, b.u, space)
	inOrder(t, "before the start", readUntil(t, live, "isn't running", 10*time.Second), "\x00", name+" isn't running")

	for start := 1; start <= 2; start++ {
		if code, err := a.u.Client.StartSpace(z.ctx, space); err != nil {
			t.Fatalf("start %d: %v (status %d)", start, err, code)
		}
		// Seen while the pull goes on, and by whoever watches B's list, which
		// calls a space that goes from pending to stopped failed.
		got := readUntil(t, live, "Pulling image", 10*time.Second)
		if s, _, err := b.u.Client.GetSpace(z.ctx, space); err != nil || !s.IsPending || s.IsDeployed {
			t.Errorf("start %d: the second server shows the space as %+v (%v) while it starts", start, s, err)
		}
		got = append(got, readUntil(t, live, "stopped before its agent connected", time.Minute)...)
		inOrder(t, fmt.Sprintf("live, start %d", start), got, steps...)
		if strings.Contains(strings.Join(got, ""), "\x00") {
			t.Errorf("start %d: the end of the history came again", start)
		}
		if err := z.waitState(b.u, space, false); err != nil {
			t.Error(err)
		}

		// Opened after it failed, on either server
		for _, u := range []*harness.User{a.u, b.u} {
			opened := time.Now()
			history := readUntil(t, startLog(t, z.ctx, u, space), "\x00", 5*time.Second)
			if took := time.Since(opened); took > time.Second {
				t.Errorf("start %d: the log took %v to open", start, took)
			} else {
				t.Logf("the log opened in %v", took)
			}
			inOrder(t, fmt.Sprintf("history, start %d", start), history, append(steps, "\x00")...)
			if len(history) != len(steps)+1 {
				t.Errorf("start %d: a history of %d lines, want %d:\n%s", start, len(history)-1, len(steps), strings.Join(history, ""))
			}
		}
	}

	cmd := exec.Command(bins.Server, "space", "logs", name, "--server", b.BaseURL, "--token", b.u.Token)
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "HOME="+cmd.Dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("knot space logs: %v\n%s", err, out)
	}
	inOrder(t, "knot space logs", []string{string(out)}, steps...)
}

// testStartLogRunning has a space start and its agent take over the log, for
// watchers on both servers.
func testStartLogRunning(t *testing.T, z *lostZone, a, b *startLogServer) {
	space, name := startLogSpace(t, z, a, b, "")
	users := map[string]*harness.User{"a": a.u, "b": b.u}
	live := map[string]<-chan string{}
	for on, u := range users {
		live[on] = startLog(t, z.ctx, u, space)
		readUntil(t, live[on], "isn't running", 10*time.Second)
	}
	if code, err := a.u.Client.StartSpace(z.ctx, space); err != nil {
		t.Fatalf("start: %v (status %d)", err, code)
	}
	steps := []string{"Starting " + name, "Preparing volumes", "Deploying the space", "Pulling image ", "Creating container ", "Container started", "Agent connected"}
	agents := map[string][]string{}
	for on := range users {
		inOrder(t, "on "+on, readUntil(t, live[on], "Agent connected", 5*time.Minute), steps...)
		agents[on] = readUntil(t, live[on], "\x00", 10*time.Second)
	}

	// The agent's log goes on, with what a log opened now has, up to a line
	// written in the space.
	harness.WaitForSpaceReady(t, a.Server, a.u.Client, space)
	last := uniqueName("it-startlog-line")
	harness.RunCommand(t, a.u.Client, space, 60, "logger", last)
	own := func(lines []string) string { return strings.ReplaceAll(strings.Join(lines, ""), "\x00", "") }
	for on, u := range users {
		got := own(append(agents[on], readUntil(t, live[on], last, 30*time.Second)...))
		if want := own(readUntil(t, startLog(t, z.ctx, u, space), last, 10*time.Second)); got != want {
			t.Errorf("on %s the agent's log was\n%s\nwant\n%s", on, got, want)
		}
		for _, step := range steps {
			if strings.Contains(got, step) {
				t.Errorf("on %s %q came again after the agent connected:\n%s", on, step, got)
			}
		}
	}
}
