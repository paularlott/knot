//go:build integration

package suites

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
	"github.com/paularlott/knot/internal/syncproject"
)

// TestFileSyncMassDeleteInSpace deletes every file of a folder a template's
// sync block keeps in step both ways, over a few seconds so that the sync
// sees it in slices: first in the space, then in the bucket. The other side
// keeps every file and the project's status says why, until they are put
// back. With most of them back, as from an older snapshot, the rest go too.
func TestFileSyncMassDeleteInSpace(t *testing.T) {
	harness.Feature(t, "file-storage")
	s, adminUser := bootDedicated(t, "syncmassdel", "--files-path", t.TempDir())
	ctx, cancel := testCtx(900)
	defer cancel()
	if _, err := adminUser.Client.CreateFileBucket(ctx, "code"); err != nil {
		t.Fatalf("create bucket: %v", err)
	}

	const (
		files    = 1500
		folders  = 15
		removed  = 3    // deleted for good, one at a time as people do
		refilled = 1275 // 85%: what the older snapshot has
	)
	rel := func(i int) string { return fmt.Sprintf("d%02d/f%04d.txt", i/(files/folders), i) }
	// each does something for the files from to to, several at a time.
	each := func(what string, from, to int, f func(i int) error) {
		t.Helper()
		next := make(chan int)
		errs := make(chan error, to-from)
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range next {
					if err := f(i); err != nil {
						errs <- fmt.Errorf("%s %s: %w", what, rel(i), err)
					}
				}
			}()
		}
		for i := from; i < to; i++ {
			next <- i
		}
		close(next)
		wg.Wait()
		close(errs)
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	put := func(i int) error {
		content := fmt.Sprintf("file %d\n", i)
		_, err := adminUser.Client.PutFileObject(ctx, "code", "src/"+rel(i), strings.NewReader(content), int64(len(content)), "", apiclient.FileAttrs{})
		return err
	}
	each("put", 0, files, put)

	tmpl, err := harness.CreateTemplate(s, adminUser.Client, uniqueName("it_sync_mass_delete"), harness.TemplateOptions{
		Volumes: `sync:
  - name: src
    local: ~/src
    remote: code:src/
    mode: two-way
    delete: true
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	space := harness.CreateSpace(t, adminUser.Client, "it-sync-mass-delete", tmpl, adminUser.Id)
	harness.DeleteSpaceAsync(t, adminUser.Client, space)
	harness.WaitForSpaceReady(t, s, adminUser.Client, space)

	run := func(script string) string {
		t.Helper()
		return harness.RunCommand(t, adminUser.Client, space, 60, "sh", "-c", script)
	}
	inSpace := func() string {
		t.Helper()
		return strings.TrimSpace(run("find ~/src -type f | wc -l"))
	}
	inBucket := func() int {
		t.Helper()
		n, after := 0, ""
		for {
			list, err := adminUser.Client.ListFileObjects(ctx, "code", "src/", "", after, 1000)
			if err != nil {
				t.Fatalf("list the bucket: %v", err)
			}
			for _, o := range list.Objects {
				if !strings.HasSuffix(o.Key, "/") {
					n++
				}
			}
			if !list.IsTruncated {
				return n
			}
			after = list.Next
		}
	}
	// status is the job's, as knot file sync-project status gives it.
	status := func() syncproject.JobStatus {
		t.Helper()
		out := run("/usr/local/bin/knot file sync-project status template --json 2>/dev/null")
		var st []syncproject.ProjectStatus
		if err := json.Unmarshal([]byte(out), &st); err != nil || len(st) != 1 || len(st[0].Jobs) != 1 {
			t.Fatalf("sync-project status: %v\n%s", err, out)
		}
		return st[0].Jobs[0]
	}
	reports := func(what, want string) {
		t.Helper()
		if !waitForCond(60, func() bool { return strings.Contains(status().Error, want) }) {
			t.Fatalf("%s: the status reports %q, want %q", what, status().Error, want)
		}
	}
	released := func(what string) {
		t.Helper()
		if !waitForCond(60, func() bool { return status().Error == "" }) {
			t.Fatalf("%s: the status still reports %q", what, status().Error)
		}
	}
	keep := func(what string, space, bucket int) {
		t.Helper()
		if got := inSpace(); got != fmt.Sprint(space) {
			t.Errorf("%s: the space has %s files, want %d", what, got, space)
		}
		if got := inBucket(); got != bucket {
			t.Errorf("%s: the bucket has %d files, want %d", what, got, bucket)
		}
	}

	if !waitForCond(120, func() bool { return status().State == "watching" && inSpace() == fmt.Sprint(files) }) {
		t.Fatalf("the files did not come down: %s of %d", inSpace(), files)
	}

	// Everything deleted in the space, a folder at a time over about 3 s.
	run("cp -a ~/src ~/kept")
	run("for d in ~/src/*/; do rm -f \"$d\"*; sleep 0.2; done")
	reports("deleted in the space", fmt.Sprintf("refusing to delete %d of the %d files", files, files))
	keep("deleted in the space", 0, files)

	// Put back, the hold is released, and a few deletions go through.
	run("cp -a ~/kept/. ~/src/")
	released("the files put back")
	keep("the files put back", files, files)
	for i := range removed {
		run("rm ~/src/" + rel(i))
	}
	const left = files - removed
	if !waitForCond(60, func() bool { return inBucket() == left }) {
		t.Fatalf("%d files deleted in the space: the bucket has %d, want %d", removed, inBucket(), left)
	}

	// Everything deleted in the bucket, over a few seconds.
	for i := removed; i < files; i += files / folders {
		each("delete", i, min(i+files/folders, files), func(i int) error {
			return adminUser.Client.DeleteFileObject(ctx, "code", "src/"+rel(i))
		})
		time.Sleep(200 * time.Millisecond)
	}
	reports("deleted in the bucket", fmt.Sprintf("refusing to delete %d of the %d files", left, left))
	keep("deleted in the bucket", left, 0)

	// Most of them put back, as from an older snapshot: the rest are few
	// enough to be deleted from the space too, and nothing is reported.
	each("put back", removed, refilled, put)
	released("most put back")
	keep("most put back", refilled-removed, refilled-removed)
}
