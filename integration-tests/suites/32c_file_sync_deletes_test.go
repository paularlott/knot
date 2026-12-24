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

// TestFileSyncDeletesInSpace deletes every file of a folder a template's
// sync block keeps in step both ways, over a few seconds: in the space, then
// in the bucket. Every deletion passes to the other side. A bucket folder
// emptied while the space is stopped is refused instead when it starts, as
// nothing says that it was meant: the space, its home on a volume, keeps its
// files and the project's status says why, until the bucket has them again.
func TestFileSyncDeletesInSpace(t *testing.T) {
	harness.Feature(t, "file-storage")
	s, adminUser := bootDedicated(t, "syncdeletes", "--files-path", t.TempDir())
	ctx, cancel := testCtx(900)
	defer cancel()
	if _, err := adminUser.Client.CreateFileBucket(ctx, "code"); err != nil {
		t.Fatalf("create bucket: %v", err)
	}

	const (
		files   = 1500
		folders = 15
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
	remove := func(i int) error { return adminUser.Client.DeleteFileObject(ctx, "code", "src/"+rel(i)) }
	each("put", 0, files, put)

	tmpl, err := harness.CreateTemplate(s, adminUser.Client, uniqueName("it_sync_deletes"), harness.TemplateOptions{
		Mounts: []string{"${{ .space.id }}-it-home:/home"},
		Volumes: `volumes:
  ${{ .space.id }}-it-home:
sync:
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
	space := harness.CreateSpace(t, adminUser.Client, "it-sync-deletes", tmpl, adminUser.Id)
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
	// status is the job's, as knot file sync-project status gives it, empty
	// while the agent does not run it yet.
	status := func() syncproject.JobStatus {
		out, _ := harness.TryRunCommand(adminUser.Client, space, 60, "sh", "-c", "/usr/local/bin/knot file sync-project status template --json 2>/dev/null")
		var st []syncproject.ProjectStatus
		if err := json.Unmarshal([]byte(out), &st); err != nil || len(st) != 1 || len(st[0].Jobs) != 1 {
			return syncproject.JobStatus{}
		}
		return st[0].Jobs[0]
	}
	// both waits until each side has its number of files and the status
	// reports no error.
	both := func(what string, want int) {
		t.Helper()
		if !waitForCond(120, func() bool {
			st := status()
			return st.State == "watching" && st.Error == "" && inSpace() == fmt.Sprint(want) && inBucket() == want
		}) {
			t.Fatalf("%s: the space has %s files and the bucket %d, want %d; status %+v", what, inSpace(), inBucket(), want, status())
		}
	}
	both("the first sync", files)

	// Everything deleted in the space, a folder at a time over about 3 s.
	run("for d in ~/src/*/; do rm -f \"$d\"*; sleep 0.2; done")
	both("deleted in the space", 0)

	// Everything deleted in the bucket, over a few seconds.
	each("put", 0, files, put)
	both("filled again", files)
	for i := 0; i < files; i += files / folders {
		each("delete", i, i+files/folders, remove)
		time.Sleep(200 * time.Millisecond)
	}
	both("deleted in the bucket", 0)

	// The bucket folder emptied while the space is stopped.
	each("put", 0, files, put)
	both("filled once more", files)
	harness.StopSpaceAndWait(t, adminUser.Client, space)
	each("delete", 0, files, remove)
	if code, err := adminUser.Client.StartSpace(ctx, space); err != nil {
		t.Fatalf("start the space: %v (status %d)", err, code)
	}
	harness.WaitForSpaceReady(t, s, adminUser.Client, space)
	const refusal = "is empty: refusing to delete 1500 files"
	if !waitForCond(60, func() bool { return strings.Contains(status().Error, refusal) }) {
		t.Fatalf("the status reports %q, want %q", status().Error, refusal)
	}
	time.Sleep(5 * time.Second)
	if got, n := inSpace(), inBucket(); got != fmt.Sprint(files) || n != 0 {
		t.Errorf("with the bucket emptied the space has %s files and the bucket %d, want %d and 0", got, n, files)
	}
	each("put", 0, files, put)
	both("put back", files)
}
