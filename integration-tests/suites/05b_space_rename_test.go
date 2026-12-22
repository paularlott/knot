//go:build integration

package suites

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
)

// runtimeVolumes lists the container runtime's volumes with part in their name.
func runtimeVolumes(t *testing.T, part string) []string {
	t.Helper()
	command := cfg.Runtime
	if command == "apple" {
		command = "container"
	}
	out, err := exec.Command(command, "volume", "ls", "-q").CombinedOutput()
	if err != nil {
		t.Fatalf("list volumes: %v: %s", err, out)
	}
	var names []string
	for _, name := range strings.Fields(string(out)) {
		if strings.Contains(name, part) {
			names = append(names, name)
		}
	}
	return names
}

// A renamed space keeps the volume and folder its template names after it, and
// a new space with its old name gets its own.
func TestSpaceRenameKeepsVolumes(t *testing.T) {
	harness.Feature(t, "space-lifecycle")
	ctx, cancel := testCtx(900)
	defer cancel()

	folders := t.TempDir()
	tmpl, err := harness.CreateTemplate(server, admin.Client, uniqueName("it_rename"), harness.TemplateOptions{
		Volumes: "volumes:\n  ${{ .space.name }}-configs:\npaths:\n  - " + folders + "/${{ .space.name }}\n",
		Mounts:  []string{"${{ .space.name }}-configs:/configs", folders + "/${{ .space.name }}:/work"},
	})
	if err != nil {
		t.Fatal(err)
	}

	oldName, newName := uniqueName("it-ren"), uniqueName("it-ren-new")
	first := harness.CreateSpace(t, admin.Client, oldName, tmpl, admin.Id)
	harness.DeleteSpaceAsync(t, admin.Client, first)
	harness.WaitForSpaceReady(t, server, admin.Client, first)

	// The space's user isn't the server's, so may not own the folder.
	if err := os.Chmod(filepath.Join(folders, oldName), 0777); err != nil {
		t.Fatal(err)
	}
	harness.RunCommand(t, admin.Client, first, 60, "sh", "-c",
		"sudo -n chmod 777 /configs && echo volume-data > /configs/file && echo folder-data > /work/file && sync")

	// Rename it while it runs, then restart it.
	space, _, err := admin.Client.GetSpace(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if code, err := admin.Client.UpdateSpace(ctx, first, &apiclient.SpaceRequest{
		Name:           newName,
		Description:    space.Description,
		TemplateId:     space.TemplateId,
		Shell:          space.Shell,
		SelectedNodeId: space.NodeId,
	}); err != nil {
		t.Fatalf("rename space: %v (status %d)", err, code)
	}
	harness.StopSpaceAndWait(t, admin.Client, first)
	if code, err := admin.Client.StartSpace(ctx, first); err != nil {
		t.Fatalf("start renamed space: %v (status %d)", err, code)
	}
	harness.WaitForSpaceReady(t, server, admin.Client, first)
	const readBoth = "cat /configs/file /work/file 2>&1"
	mustEqual(t, "files after the rename", harness.RunCommand(t, admin.Client, first, 60, "sh", "-c", readBoth), "volume-data\nfolder-data\n")

	// A new space with the old name doesn't see them.
	second := harness.CreateSpace(t, admin.Client, oldName, tmpl, admin.Id)
	harness.DeleteSpaceAsync(t, admin.Client, second)
	harness.WaitForSpaceReady(t, server, admin.Client, second)
	mustEqual(t, "files in the new space", harness.RunCommand(t, admin.Client, second, 60, "sh", "-c", "ls -A /configs /work | grep file || echo none"), "none\n")
	if got := runtimeVolumes(t, oldName); len(got) != 2 {
		t.Errorf("volumes = %v, want one for each space", got)
	}

	// Deleting one leaves the other's, and deleting both leaves nothing.
	harness.DeleteSpaceAndWait(t, admin.Client, second)
	waitFor(t, 120, func() bool { return len(runtimeVolumes(t, oldName)) == 1 })
	mustEqual(t, "files after deleting the new space", harness.RunCommand(t, admin.Client, first, 60, "sh", "-c", readBoth), "volume-data\nfolder-data\n")
	harness.DeleteSpaceAndWait(t, admin.Client, first)
	left := func() []string {
		names := append(runtimeVolumes(t, oldName), runtimeVolumes(t, newName)...)
		entries, _ := os.ReadDir(folders)
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		return names
	}
	if !waitForCond(120, func() bool { return len(left()) == 0 }) {
		t.Errorf("left after deleting both spaces: %v", left())
	}
}
