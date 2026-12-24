//go:build integration

package suites

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
)

// TestFileSyncLiveInSpace runs knot file sync --watch in a space, whose
// credential follows the server's live updates: a file changed from outside
// arrives at once, not when the bucket is next asked for its changes, also
// when the space is restricted to the bucket and locked.
func TestFileSyncLiveInSpace(t *testing.T) {
	harness.Feature(t, "file-storage")
	s, adminUser := bootDedicated(t, "synclive", "--files-path", t.TempDir())
	ctx, cancel := testCtx(600)
	defer cancel()
	if _, err := adminUser.Client.CreateFileBucket(ctx, "code"); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	put := func(key, content string) {
		t.Helper()
		if _, err := adminUser.Client.PutFileObject(ctx, "code", key, strings.NewReader(content), int64(len(content)), "", apiclient.FileAttrs{}); err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
	}
	put("live/first.txt", "first")

	tmpl, err := harness.CreateTemplate(s, adminUser.Client, uniqueName("it_sync_live"), harness.TemplateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	space := harness.CreateSpace(t, adminUser.Client, "it-sync-live", tmpl, adminUser.Id)
	harness.DeleteSpaceAsync(t, adminUser.Client, space)
	harness.WaitForSpaceReady(t, s, adminUser.Client, space)
	run := func(script string) string {
		t.Helper()
		return harness.RunCommand(t, adminUser.Client, space, 60, "sh", "-c", script)
	}

	// follow syncs the folder down to dir, then times changes made outside.
	follow := func(dir string) {
		t.Helper()
		arrives := func(name string) string {
			return fmt.Sprintf("for i in $(seq 300); do [ -f %s/%s ] && echo ARRIVED && exit; sleep 0.1; done; cat %s.log", dir, name, dir)
		}
		run(fmt.Sprintf("nohup /usr/local/bin/knot file sync code:live/ %s --watch > %s.log 2>&1 &", dir, dir))
		if out := run(arrives("first.txt")); !strings.Contains(out, "ARRIVED") {
			t.Fatalf("the first pass did not finish: %s", out)
		}
		time.Sleep(2 * time.Second) // for the live updates to open
		for i := range 3 {
			name := fmt.Sprintf("%s-%d.txt", strings.TrimPrefix(dir, "/tmp/"), i)
			start := time.Now()
			put("live/"+name, "changed outside")
			out := run(arrives(name))
			took := time.Since(start)
			t.Logf("%s arrived after %s", name, took.Round(10*time.Millisecond))
			if !strings.Contains(out, "ARRIVED") {
				t.Fatalf("%s did not arrive: %s", name, out)
			}
			if took > 8*time.Second {
				t.Errorf("%s took %s to arrive, want under 8s", name, took)
			}
		}
		if log := run("cat " + dir + ".log"); strings.Contains(log, "refused live updates") {
			t.Errorf("the server refused live updates:\n%s", log)
		}
	}

	follow("/tmp/live")
	if out := run("/usr/local/bin/knot restrict --bucket code:ro --lock 2>&1; echo EXIT=$?"); !strings.Contains(out, "EXIT=0") {
		t.Fatalf("restrict: %s", out)
	}
	follow("/tmp/locked")
}
