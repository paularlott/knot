//go:build integration

package suites

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
	"github.com/paularlott/knot/internal/container"
)

// lostZone is a zone of servers, each with its own database and file storage.
type lostZone struct {
	t     *testing.T
	ctx   context.Context
	store string
}

func newLostZone(t *testing.T) *lostZone {
	ctx, cancel := testCtx(1200)
	t.Cleanup(cancel)
	return &lostZone{t: t, ctx: ctx, store: t.TempDir()}
}

// boot starts a clustered server that has another at the port peer, or no peers
// when that is 0.
func (z *lostZone) boot(name string, bind, peer int, args ...string) *harness.Server {
	z.t.Helper()
	if peer != 0 {
		args = append([]string{"--cluster-peer", fmt.Sprintf("127.0.0.1:%d", peer)}, args...)
	}
	s, err := harness.StartServer(cfg, bins, name, append([]string{
		"--cluster-key", "0123456789abcdef0123456789abcdef",
		"--cluster-bind-addr", fmt.Sprintf("127.0.0.1:%d", bind),
		"--cluster-advertise-addr", fmt.Sprintf("127.0.0.1:%d", bind),
		"--files-path", filepath.Join(z.store, name),
	}, args...)...)
	if err != nil {
		z.t.Fatalf("boot %s: %v", name, err)
	}
	z.t.Cleanup(s.Stop)
	return s
}

func (z *lostZone) login(s *harness.Server) *harness.User {
	z.t.Helper()
	var u *harness.User
	var err error
	if !waitForCond(60, func() bool { u, err = harness.LoginUser(s, "admin", "AdminPassw0rd!"); return err == nil }) {
		z.t.Fatalf("log in to %s: %v", s.Name, err)
	}
	return u
}

// nodeId waits for u's server to see the one at a cluster port alive and
// ready for spaces, and returns its id.
func (z *lostZone) nodeId(u *harness.User, port int) string {
	z.t.Helper()
	id := ""
	if !waitForCond(60, func() bool {
		nodes, _, err := u.Client.GetClusterInfo(z.ctx)
		if err != nil {
			return false
		}
		for _, n := range *nodes {
			if strings.HasSuffix(n.Address, fmt.Sprintf(":%d", port)) && strings.EqualFold(n.State, "alive") && n.Metadata["runtimes"] != "" {
				id = n.Id
			}
		}
		return id != ""
	}) {
		z.t.Fatalf("no server alive at cluster port %d", port)
	}
	return id
}

// space starts a space on a server and waits for it to answer.
func (z *lostZone) space(s *harness.Server, u *harness.User, name, template, node string) string {
	z.t.Helper()
	id, code, err := u.Client.CreateSpace(z.ctx, &apiclient.SpaceRequest{Name: name, TemplateId: template, UserId: u.Id, Shell: "bash", SelectedNodeId: node})
	if err != nil {
		z.t.Fatalf("create %s: %v (status %d)", name, err, code)
	}
	if code, err := u.Client.StartSpace(z.ctx, id); err != nil {
		z.t.Fatalf("start %s: %v (status %d)", name, err, code)
	}
	harness.WaitForSpaceReady(z.t, s, u.Client, id)
	return id
}

// noLocks reports whether a start was refused, as it must be then, because the
// zone gives no locks just now: with status 503, saying so.
func noLocks(code int, err error) bool {
	return err != nil && code == http.StatusServiceUnavailable && strings.Contains(err.Error(), "the zone can't start spaces just now: ")
}

// locksRunOut is for how long a zone may give no locks once it has lost a server:
// 6 minutes, and what the last try takes.
const locksRunOut = 6*time.Minute + 30*time.Second

// startOnceLocked starts a space, asking again for so long while the zone gives
// no locks. Another refusal is an error at once.
func (z *lostZone) startOnceLocked(u *harness.User, space string, within time.Duration) error {
	for began, refused := time.Now(), 0; ; refused++ {
		code, err := u.Client.StartSpace(z.ctx, space)
		took := time.Since(began).Round(time.Second)
		if err == nil {
			z.t.Logf("the zone gave the lock for a start after %v and %d refusals", took, refused)
			return nil
		}
		if !noLocks(code, err) {
			return fmt.Errorf("start refused after %v, not for want of locks: %w (status %d)", took, err, code)
		}
		if took > within {
			return fmt.Errorf("no lock after %v: %w", took, err)
		}
		time.Sleep(5 * time.Second)
	}
}

// waitServerLost waits for u's server to say that the space's is offline.
func (z *lostZone) waitServerLost(u *harness.User, space string) error {
	if !waitForCond(60, func() bool {
		s, _, err := u.Client.GetSpace(z.ctx, space)
		return err == nil && s.NodeOffline
	}) {
		return errors.New("the space's server never showed as offline")
	}
	return nil
}

func (z *lostZone) move(u *harness.User, space, name, template, node string) error {
	code, err := u.Client.UpdateSpace(z.ctx, space, &apiclient.SpaceRequest{Name: name, TemplateId: template, UserId: u.Id, Shell: "bash", SelectedNodeId: node})
	if err != nil {
		return fmt.Errorf("move %s: %w (status %d)", name, err, code)
	}
	s, _, err := u.Client.GetSpace(z.ctx, space)
	if err != nil {
		return err
	}
	if s.NodeId != node || s.NodeOffline || s.IsDeployed || s.IsPending {
		return fmt.Errorf("moved %s: on %s (offline %v), running %v, pending %v; want it stopped on %s", name, s.NodeId, s.NodeOffline, s.IsDeployed, s.IsPending, node)
	}
	return nil
}

func answers(u *harness.User, space string) bool {
	out, err := harness.TryRunCommand(u.Client, space, 20, "echo", "up")
	return err == nil && strings.TrimSpace(out) == "up"
}

// TestClusterLostServer loses one of a zone's two servers with its disk and
// puts a blank one in its place. The new server takes everything from the one
// left: records, and files with their content, which it then serves by itself.
// The space that was on the lost server says why it doesn't start and can be
// moved to the new one, though its template doesn't allow migration. It starts
// there once the zone gives locks again, and until then a start says that it doesn't.
func TestClusterLostServer(t *testing.T) {
	harness.Feature(t, "cluster-gossip")
	const lost, kept = "lostserver", "keptserver"
	t.Cleanup(func() { // after the servers have stopped
		harness.RemoveSpaceContainer(cfg, "admin-"+lost)
		harness.RemoveSpaceContainer(cfg, "admin-"+kept)
	})
	z := newLostZone(t)
	bindA, bindB := freePorts(t, 2)
	A := z.boot("losta", bindA, bindB)
	a, err := harness.ProvisionAdmin(A, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}
	B := z.boot("lostb", bindB, bindA)
	b := z.login(B)
	idA, idB := z.nodeId(a, bindA), z.nodeId(a, bindB)

	template, err := harness.CreateTemplate(A, a.Client, uniqueName("it_lost"), harness.TemplateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	lostSpace, keptSpace := z.space(A, a, lost, template, idB), z.space(A, a, kept, template, idA)
	harness.RunCommand(t, a.Client, keptSpace, 20, "sh", "-c", "echo mine > /tmp/kept")

	const bucket = "lostdocs"
	if _, err := a.Client.CreateFileBucket(z.ctx, bucket); err != nil {
		t.Fatal(err)
	}
	if !waitForCond(30, func() bool { _, err := b.Client.ListFileObjects(z.ctx, bucket, "", "", "", 1); return err == nil }) {
		t.Fatal("the bucket never reached the second server")
	}
	want := map[string][32]byte{}
	put := func(u *harness.User, key string, data []byte) {
		t.Helper()
		if _, err := u.Client.PutFileObject(z.ctx, bucket, key, bytes.NewReader(data), int64(len(data)), "", apiclient.FileAttrs{}); err != nil {
			t.Fatalf("write %s: %v", key, err)
		}
		want[key] = sha256.Sum256(data)
	}
	small := func(i int) string { return fmt.Sprintf("small/%d/f%d.txt", i%20, i) }
	for i := range 300 {
		put([]*harness.User{a, b}[i%2], small(i), bytes.Repeat(fmt.Appendf(nil, "file %d\n", i), 1+i*30))
	}
	big := make([]byte, 40<<20)
	for i := range big {
		big[i] = byte(i ^ i>>8 ^ i>>16)
	}
	put(b, "big.bin", big)

	list := func(u *harness.User) (map[string]bool, error) {
		keys, after := map[string]bool{}, ""
		for {
			page, err := u.Client.ListFileObjects(z.ctx, bucket, "", "", after, 200)
			if err != nil {
				return nil, err
			}
			for _, o := range page.Objects {
				keys[o.Key], after = true, o.Key
			}
			if len(page.Objects) < 200 {
				return keys, nil
			}
		}
	}
	// holds waits for a server to list just the files wanted and to hold the
	// content of them all itself.
	holds := func(when string, u *harness.User) {
		t.Helper()
		state := ""
		if !waitForCond(120, func() bool {
			keys, err := list(u)
			same := maps.EqualFunc(keys, want, func(bool, [32]byte) bool { return true })
			var report struct {
				Found map[string]int `json:"found"`
			}
			if err == nil {
				err = u.Client.FilesFsck(z.ctx, map[string]bool{}, &report)
			}
			state = fmt.Sprintf("lists %d of %d files, the same %v; fsck %v; %v", len(keys), len(want), same, report.Found, err)
			return err == nil && same && len(report.Found) == 0
		}) {
			t.Fatalf("%s: %s", when, state)
		}
	}
	// serves reads every file and compares its content.
	serves := func(when string, u *harness.User) {
		t.Helper()
		var wg sync.WaitGroup
		slots := make(chan struct{}, 16)
		for key, sum := range want {
			slots <- struct{}{}
			wg.Go(func() {
				defer func() { <-slots }()
				hash := sha256.New()
				r, err := u.Client.GetFileObject(z.ctx, bucket, key)
				if err == nil {
					_, err = io.Copy(hash, r.Body)
					r.Body.Close()
				}
				if err != nil || [32]byte(hash.Sum(nil)) != sum {
					t.Errorf("%s: %s is not as written: %v", when, key, err)
				}
			})
		}
		wg.Wait()
	}
	holds("before the loss, first server", a)

	// The server, its disk and its containers are gone for good.
	B.Kill()
	harness.RemoveSpaceContainer(cfg, "admin-"+lost)
	if err := os.RemoveAll(filepath.Join(z.store, "lostb")); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		if err := a.Client.DeleteFileObject(z.ctx, bucket, small(i)); err != nil {
			t.Fatal(err)
		}
		delete(want, small(i))
		put(a, fmt.Sprintf("while-gone/%d", i), fmt.Appendf(nil, "new %d", i))
	}
	if err := z.waitServerLost(a, lostSpace); err != nil {
		t.Fatal(err)
	}
	refused := func(when string) {
		t.Helper()
		for what, ask := range map[string]func(context.Context, string) (int, error){"start": a.Client.StartSpace, "restart": a.Client.RestartSpace} {
			code, err := ask(z.ctx, lostSpace)
			if code != http.StatusLocked || err == nil || !strings.Contains(err.Error(), "which is offline: wait for it to come back, or edit the space to choose another server") {
				t.Errorf("%s: %s of the lost server's space: status %d, %v", when, what, code, err)
			}
		}
	}
	refused("server lost")

	// A blank server takes its place, at the same cluster address.
	B2 := z.boot("lostb2", bindB, bindA)
	b2 := z.login(B2)
	idB2 := z.nodeId(a, bindB)
	if idB2 == idB {
		t.Fatalf("the blank server has the lost one's id %s", idB)
	}
	holds("new server", b2)
	serves("new server", b2)
	if _, _, err := b2.Client.GetTemplate(z.ctx, template); err != nil {
		t.Errorf("the template on the new server: %v", err)
	}
	for space, node := range map[string]string{lostSpace: idB, keptSpace: idA} {
		if s, _, err := b2.Client.GetSpace(z.ctx, space); err != nil || s.NodeId != node || !s.IsDeployed || s.NodeOffline != (node == idB) {
			t.Errorf("space %s on the new server: %+v, %v", space, s, err)
		}
	}
	refused("replaced")

	if err := z.move(a, lostSpace, lost, template, idB2); err != nil {
		t.Fatal(err)
	}
	if err := z.startOnceLocked(a, lostSpace, locksRunOut); err != nil {
		t.Fatalf("the moved space: %v", err)
	}
	harness.WaitForSpaceReady(t, B2, b2.Client, lostSpace)
	if !waitForCond(60, func() bool { return answers(b2, lostSpace) && answers(a, lostSpace) }) {
		t.Error("the moved space doesn't answer from both servers")
	}
	if out := harness.RunCommand(t, a.Client, keptSpace, 20, "cat", "/tmp/kept"); strings.TrimSpace(out) != "mine" {
		t.Errorf("the first server's own space was not left alone: %q", out)
	}

	// The new server needs nothing more from the first.
	holds("new server at the end", b2)
	A.Kill()
	serves("new server alone", b2)
}

// TestClusterLostServerReturns moves two spaces from a server that is down, which
// is refused while their containers run, and starts them on the other; then the
// first is back, with its host and so the spaces' containers. Each space ends up
// running once, where it was moved to, and the first server removes the volumes it
// had of them: the one that is then moved back starts there anew.
func TestClusterLostServerReturns(t *testing.T) {
	harness.Feature(t, "cluster-gossip")
	if cfg.Runtime != "docker" {
		t.Skip("needs docker")
	}
	const stays, back = "returned", "goesback"
	names := []string{stays, back}
	docker := func(args ...string) (string, error) {
		out, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			err = fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out)), err
	}
	// Both servers use one Docker, so each has its own names for the volumes:
	// a template can tell servers of a zone apart by a setting of theirs.
	prefix := uniqueName("it-lost")
	volume := func(name, server string) string { return prefix + "-" + name + "-" + server }
	exists := func(name, server string) bool {
		_, err := docker("volume", "inspect", volume(name, server))
		return err == nil
	}
	t.Cleanup(func() { // after the servers have stopped
		for _, name := range names {
			harness.RemoveContainer("admin-" + name)
			harness.RemoveContainer("admin-" + name + "-old")
			docker("volume", "rm", "-f", volume(name, "a"), volume(name, "b"))
		}
	})
	z := newLostZone(t)
	bindA, bindB := freePorts(t, 2)
	A := z.boot("returna", bindA, bindB, "--nomad-dc", "a")
	a, err := harness.ProvisionAdmin(A, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}
	B := z.boot("returnb", bindB, bindA, "--nomad-dc", "b")
	b := z.login(B)
	idA, idB := z.nodeId(a, bindA), z.nodeId(a, bindB)
	source := prefix + "-${{ .space.name }}-${{ .nomad.dc }}"
	template, err := harness.CreateTemplate(A, a.Client, uniqueName("it_return"), harness.TemplateOptions{
		Volumes: "volumes:\n  " + source + ":\n", Mounts: []string{source + ":/home"}, AllowMove: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	spaces, oldIds := map[string]string{}, map[string]string{}
	write := func(u *harness.User, name, text string) error {
		_, err := harness.TryRunCommand(u.Client, spaces[name], 20, "sh", "-c", "echo "+text+" > ~/kept && sync")
		return err
	}
	read := func(u *harness.User, name string) string {
		out, _ := harness.TryRunCommand(u.Client, spaces[name], 20, "sh", "-c", "cat ~/kept 2>/dev/null || echo none")
		lines := strings.Fields(out)
		if len(lines) == 0 {
			return ""
		}
		return lines[len(lines)-1]
	}
	for _, name := range names {
		spaces[name] = z.space(A, a, name, template, idB)
		if err := write(a, name, "before"); err != nil {
			t.Fatal(err)
		}
		if !exists(name, "b") {
			t.Fatalf("%s has no volume %s", name, volume(name, "b"))
		}
	}

	var failed error
	if err := B.CrashWith(func() {
		failed = func() (err error) {
			for _, name := range names {
				space := spaces[name]
				// Both servers use one Docker, where the host of the first would
				// have its own: its container goes by another name meanwhile.
				oldId, err := docker("inspect", "-f", "{{.Id}}", "admin-"+name)
				if err != nil {
					return err
				}
				oldIds[name] = oldId
				// With only knot down there, the space is still in use.
				if err = z.waitServerLost(a, space); err != nil {
					return err
				}
				code, err := a.Client.UpdateSpace(z.ctx, space, &apiclient.SpaceRequest{Name: name, TemplateId: template, UserId: a.Id, Shell: "bash", SelectedNodeId: idA})
				if code != http.StatusLocked || err == nil || !strings.Contains(err.Error(), "the space is still running on server ") {
					return fmt.Errorf("move of a space that still runs: status %d, %v", code, err)
				}
				if s, _, err := a.Client.GetSpace(z.ctx, space); err != nil || s.NodeId != idB || !s.IsDeployed {
					return fmt.Errorf("the space after its move was refused: %+v, %v", s, err)
				}
				if !answers(a, space) {
					return errors.New("the space that still runs doesn't answer")
				}
				if _, err = docker("stop", "-t", "1", oldId); err != nil {
					return err
				}
				if _, err = docker("rename", oldId, "admin-"+name+"-old"); err != nil {
					return err
				}
				if err = z.move(a, space, name, template, idA); err != nil {
					return err
				}
				if err := z.startOnceLocked(a, space, locksRunOut); err != nil {
					return fmt.Errorf("the moved space: %w", err)
				}
				if !waitForCond(90, func() bool { return answers(a, space) }) {
					return errors.New("the moved space never answered")
				}
				if got := read(a, name); got != "none" {
					return fmt.Errorf("the moved space has %q, want an empty volume", got)
				}
				if err = write(a, name, "after"); err != nil {
					return err
				}
			}
			for _, id := range oldIds { // as Docker does when the host is back
				if _, err = docker("start", id); err != nil {
					return err
				}
			}
			return nil
		}()
	}); err != nil {
		t.Fatal(err)
	}
	if failed != nil {
		t.Fatal(failed)
	}
	newIds := map[string]string{}
	for _, name := range names {
		if newIds[name], err = docker("inspect", "-f", "{{.Id}}", "admin-"+name); err != nil {
			t.Fatal(err)
		}
	}

	for _, name := range names {
		if !waitForCond(90, func() bool { _, err := docker("inspect", oldIds[name]); return err != nil }) {
			t.Error("the returned server keeps its copy of the moved space's container")
		}
	}
	z.nodeId(a, bindB)
	time.Sleep(15 * time.Second) // past where the server starts what it takes to be its own
	for _, name := range names {
		if out, err := docker("ps", "-a", "--no-trunc", "--filter", "name=admin-"+name, "--format", "{{.ID}} {{.State}}"); err != nil || out != newIds[name]+" running" {
			t.Errorf("containers of the space: %q, %v; want %s alone, running", out, err, newIds[name])
		}
		for _, u := range []*harness.User{a, b} {
			if s, _, err := u.Client.GetSpace(z.ctx, spaces[name]); err != nil || s.NodeId != idA || !s.IsDeployed || s.IsPending {
				t.Errorf("the space's record: %+v, %v", s, err)
			}
			if !waitForCond(30, func() bool { return answers(u, spaces[name]) }) {
				t.Error("the moved space doesn't answer")
			}
		}
		if !exists(name, "a") {
			t.Fatalf("the volume of %s is gone from the server it is on", name)
		}
		if exists(name, "b") {
			t.Errorf("the returned server keeps its volume of %s", name)
		}
		if got := read(a, name); got != "after" {
			t.Errorf("%s has %q in its volume, want what was written there", name, got)
		}
	}

	for _, name := range names {
		harness.StopSpaceAndWait(t, a.Client, spaces[name])
	}
	harness.DeleteSpaceAndWaitGone(t, a.Client, spaces[stays])
	if exists(stays, "a") {
		t.Error("the volume of the deleted space is left")
	}

	if err := z.move(a, spaces[back], back, template, idB); err != nil {
		t.Fatal(err)
	}
	if err := z.startOnceLocked(a, spaces[back], locksRunOut); err != nil {
		t.Fatalf("the space moved back: %v", err)
	}
	harness.WaitForSpaceReady(t, A, a.Client, spaces[back])
	if got := read(a, back); got != "none" {
		t.Errorf("moved back, the space has %q in its volume, want it empty", got)
	}
	if !waitForCond(60, func() bool { return !exists(back, "a") }) {
		t.Error("the volume on the server the space was moved from is left")
	}
	harness.StopSpaceAndWait(t, a.Client, spaces[back])
	harness.DeleteSpaceAndWaitGone(t, a.Client, spaces[back])
	if exists(back, "b") {
		t.Error("the volume of the space that was moved back is left")
	}
}

// TestClusterMove moves a stopped space between two servers that are up. The old
// one removes its volume and its folder on a local disk with what is in them, and
// of its NFS volume just the link: the files are there on the new server.
func TestClusterMove(t *testing.T) {
	harness.Feature(t, "cluster-gossip")
	if cfg.Runtime != "docker" {
		t.Skip("needs docker")
	}
	const name = "movesover"
	// Both servers use one Docker and one disk, so each has its own names.
	prefix := uniqueName("it-move")
	volume := func(kind, server string) string { return prefix + "-" + kind + "-" + server }
	exists := func(volume string) bool { return exec.Command("docker", "volume", "inspect", volume).Run() == nil }
	t.Cleanup(func() { // after the servers have stopped
		harness.RemoveContainer("admin-" + name)
		exec.Command("docker", "volume", "rm", "-f", volume("home", "a"), volume("home", "b"), volume("nfs", "a"), volume("nfs", "b")).Run()
	})
	z := newLostZone(t)
	bindA, bindB := freePorts(t, 2)
	A := z.boot("movea", bindA, bindB, "--nomad-dc", "a")
	a, err := harness.ProvisionAdmin(A, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}
	B := z.boot("moveb", bindB, bindA, "--nomad-dc", "b")
	z.login(B)
	idA, idB := z.nodeId(a, bindA), z.nodeId(a, bindB)
	const bucket = "nfsdocs"
	if _, err := a.Client.CreateFileBucket(z.ctx, bucket); err != nil {
		t.Fatal(err)
	}
	port := startNFS(t, A, a, "--uid", "1000", "--gid", "1000")
	folder := func(server string) string { return filepath.Join(z.store, "folder-"+server) }
	const server = "${{ .nomad.dc }}"
	host := "host.docker.internal" // this machine, for Docker Desktop and OrbStack
	if runtime.GOOS == "linux" {
		host = "127.0.0.1"
	}
	template, err := harness.CreateTemplate(A, a.Client, uniqueName("it_move"), harness.TemplateOptions{
		Volumes: fmt.Sprintf(`volumes:
  %s:
  %s:
    driver: local
    driver_opts:
      type: nfs
      o: addr=%s,port=%d,vers=4.0
      device: ":/%s"
paths:
  - %s
`, volume("home", server), volume("nfs", server), host, port, bucket, folder(server)),
		Mounts:    []string{volume("home", server) + ":/home", volume("nfs", server) + ":/nfs", folder(server) + ":/folder"},
		AllowMove: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	space := z.space(A, a, name, template, idB)
	t.Cleanup(func() { harness.DeleteSpaceAndWait(t, a.Client, space) }) // so the mount goes before the NFS server
	harness.RunCommand(t, a.Client, space, 30, "sh", "-c", "echo home > ~/file && echo nfs > /nfs/file && sync")
	if err := os.WriteFile(filepath.Join(folder("b"), "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	local, err := container.LocalDisk(folder("b"))
	if err != nil {
		t.Fatal(err)
	}

	harness.StopSpaceAndWait(t, a.Client, space)
	if err := z.move(a, space, name, template, idA); err != nil {
		t.Fatal(err)
	}
	if code, err := a.Client.StartSpace(z.ctx, space); err != nil {
		t.Fatalf("start the moved space: %v (status %d)", err, code)
	}
	harness.WaitForSpaceReady(t, A, a.Client, space)
	if !waitForCond(60, func() bool { return !exists(volume("home", "b")) && !exists(volume("nfs", "b")) }) {
		t.Errorf("volumes left on the old server: its own %v, NFS %v", exists(volume("home", "b")), exists(volume("nfs", "b")))
	}
	if gone := waitForCond(20, func() bool { _, err := os.Stat(folder("b")); return os.IsNotExist(err) }); gone != local {
		t.Errorf("the old server's folder, on a local disk %v, was removed: %v", local, gone)
	}
	for _, kind := range []string{"home", "nfs"} {
		if !exists(volume(kind, "a")) {
			t.Errorf("no %s volume on the new server", kind)
		}
	}
	if out := harness.RunCommand(t, a.Client, space, 30, "sh", "-c", "cat /nfs/file; ls -A /folder; [ ! -e ~/file ] || echo home"); strings.TrimSpace(out) != "nfs" {
		t.Errorf("on the new server the space has %q, want its file on NFS alone", out)
	}
}
