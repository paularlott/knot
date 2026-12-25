//go:build integration

package suites

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paularlott/knot/integration-tests/harness"
	"github.com/paularlott/knot/internal/container"
)

// A space's folder goes with it when the space's root made what is in it, which
// knot, as a user of its own, may not delete: both when the space is deleted and
// when it is moved. What a link in the folder leads to stays. On Docker Desktop
// and the like the files belong to whoever runs knot, so the test only shows the
// difference on a Linux server.
func TestSpaceRootFiles(t *testing.T) {
	harness.Feature(t, "space-lifecycle")
	if cfg.Runtime != "docker" {
		t.Skip("needs docker")
	}
	z := newLostZone(t)
	outside := filepath.Join(z.store, "outside")
	precious := filepath.Join(outside, "precious")
	if err := os.Mkdir(outside, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(precious, []byte("keep"), 0o666); err != nil {
		t.Fatal(err)
	}
	rootFiles := func(u *harness.User, space, folder string) {
		t.Helper()
		harness.RunCommand(t, u.Client, space, 60, "sudo", "-n", "sh", "-c",
			"mkdir -p /work/sub/deep && echo x > /work/sub/deep/file && ln -s "+outside+" /work/out && ln -s "+outside+" /work/sub/out && chmod 700 /work/sub && sync")
		_, err := os.ReadDir(filepath.Join(folder, "sub"))
		t.Logf("knot's user may read what root made: %v", err == nil)
	}
	gone := func(folder string) bool { _, err := os.Lstat(folder); return os.IsNotExist(err) }
	check := func(server *harness.Server) {
		t.Helper()
		if got, err := os.ReadFile(precious); err != nil || string(got) != "keep" {
			t.Errorf("the file a link led to: %q, %v", got, err)
		}
		if out, err := exec.Command("docker", "ps", "-a", "--format", "{{.Names}}").Output(); err != nil || strings.Contains(string(out), "knot-delete-") {
			t.Errorf("containers left: %s, %v", out, err)
		}
		if t.Failed() {
			t.Logf("server log:\n%s", server.LogTail(40))
		}
	}

	t.Run("delete", func(t *testing.T) {
		name := uniqueName("it-rootdel")
		folder := filepath.Join(z.store, name)
		template, err := harness.CreateTemplate(server, admin.Client, uniqueName("it_rootdel"), harness.TemplateOptions{
			Volumes: "paths:\n  - " + folder + "\n",
			Mounts:  []string{folder + ":/work"},
		})
		if err != nil {
			t.Fatal(err)
		}
		space := harness.CreateSpace(t, admin.Client, name, template, admin.Id)
		harness.WaitForSpaceReady(t, server, admin.Client, space)
		rootFiles(admin, space, folder)
		harness.StopSpaceAndWait(t, admin.Client, space)
		code, err := admin.Client.DeleteSpace(z.ctx, space)
		t.Logf("delete the space: status %d, %v", code, err)
		if !waitForCond(60, func() bool { _, code, _ := admin.Client.GetSpace(z.ctx, space); return code == 404 }) {
			t.Error("the deleted space is still listed")
		}
		if code, err := admin.Client.DeleteTemplate(z.ctx, template); err != nil {
			t.Errorf("delete the template: %v (status %d)", err, code)
		}
		if !gone(folder) {
			t.Error("the deleted space's folder is left")
		}
		check(server)
	})

	t.Run("move", func(t *testing.T) {
		name := "rootmove"
		t.Cleanup(func() { harness.RemoveContainer("admin-" + name) })
		bindA, bindB := freePorts(t, 2)
		A := z.boot("rootmovea", bindA, bindB, "--nomad-dc", "a")
		a, err := harness.ProvisionAdmin(A, "admin", "AdminPassw0rd!")
		if err != nil {
			t.Fatal(err)
		}
		B := z.boot("rootmoveb", bindB, bindA, "--nomad-dc", "b")
		z.login(B)
		idA, idB := z.nodeId(a, bindA), z.nodeId(a, bindB)
		folder := func(server string) string { return filepath.Join(z.store, "folder-"+server) }
		const dc = "${{ .nomad.dc }}"
		template, err := harness.CreateTemplate(A, a.Client, uniqueName("it_rootmove"), harness.TemplateOptions{
			Volumes:   "paths:\n  - " + folder(dc) + "\n",
			Mounts:    []string{folder(dc) + ":/work"},
			AllowMove: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		space := z.space(A, a, name, template, idB)
		t.Cleanup(func() { harness.DeleteSpaceAndWait(t, a.Client, space) })
		rootFiles(a, space, folder("b"))
		local, err := container.LocalDisk(folder("b"))
		if err != nil {
			t.Fatal(err)
		}
		harness.StopSpaceAndWait(t, a.Client, space)
		if err := z.move(a, space, name, template, idA); err != nil {
			t.Fatal(err)
		}
		if went := waitForCond(20, func() bool { return gone(folder("b")) }); went != local {
			t.Errorf("the old server's folder, on a local disk %v, was removed: %v", local, went)
		}
		check(B)
	})
}
