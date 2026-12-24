package kvm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database/model"
)

// fakeVirsh puts a virsh on the PATH that keeps the domain's state in a file
// and logs its commands.
func fakeVirsh(t *testing.T, state string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	script := `#!/bin/sh
shift 2
echo "$*" >> "` + dir + `/log"
case "$1" in
domstate) s=$(cat "` + dir + `/state"); [ -n "$s" ] || { echo "error: failed to get domain" >&2; exit 1; }; echo "$s";;
start) [ "$(cat "` + dir + `/state")" = "shut off" ] || { echo "error: Domain is already active" >&2; exit 1; }; echo running > "` + dir + `/state";;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "virsh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state"), []byte(state), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return dir
}

func TestSpaceRuntimeStateAndStart(t *testing.T) {
	ctx := context.Background()
	space := &model.Space{ContainerId: "dom"}
	c := NewClient()

	for state, want := range map[string]container.RuntimeState{
		"running":  container.RuntimeRunning,
		"paused":   container.RuntimeOther,
		"shut off": container.RuntimeStopped,
		"":         container.RuntimeMissing,
	} {
		fakeVirsh(t, state)
		if got, err := c.SpaceRuntimeState(ctx, space); got != want || err != nil {
			t.Errorf("%q: %v, %v", state, got, err)
		}
	}

	// The network comes up before the VM, and one libvirt has started
	// itself is no error.
	nat := &model.Template{Platform: model.PlatformKvm, KvmNetworkMode: model.KvmNetworkModeNat}
	for _, state := range []string{"shut off", "running"} {
		dir := fakeVirsh(t, state)
		if err := c.StartSpaceRuntime(ctx, space, nat); err != nil {
			t.Errorf("%s: %v", state, err)
		}
		out, _ := os.ReadFile(filepath.Join(dir, "log"))
		if net, start := strings.Index(string(out), "net-start default"), strings.Index(string(out), "start dom"); net < 0 || net > start {
			t.Errorf("%s: commands %q", state, out)
		}
	}
}
