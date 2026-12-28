//go:build !windows

package command_files

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
)

// drop deletes a file from the bucket as someone else.
func (r *lossyRig) drop(rel string) {
	r.t.Helper()
	if err := r.other.DeleteFileObject(context.Background(), "sync-test", "l/"+rel); err != nil {
		r.t.Error(err)
	}
}

func (r *lossyRig) copy(from, to string) {
	r.t.Helper()
	if _, err := r.other.CopyFileObject(context.Background(), apiclient.FileCopyRequest{SourceBucket: "sync-test", SourceKey: from, DestBucket: "sync-test", DestKey: to}); err != nil {
		r.t.Error(err)
	}
}

func (r *lossyRig) move(from, to string) {
	r.t.Helper()
	if _, err := r.other.MoveFileObjects(context.Background(), apiclient.FileMoveRequest{Bucket: "sync-test", From: from, To: to}); err != nil {
		r.t.Error(err)
	}
}

// putBack are the ways the content of f, in the bucket, is replaced by someone
// else and put back.
var putBack = map[string]func(r *lossyRig, content string){
	"deleted and saved": func(r *lossyRig, content string) {
		r.drop("f")
		r.put("f", content)
	},
	"replaced and saved": func(r *lossyRig, content string) {
		r.put("f", "between")
		r.put("f", content)
	},
	// As a snapshot is restored: its time and mode kept, and its changed_at.
	"copied": func(r *lossyRig, _ string) {
		r.copy("l/f", "kept")
		r.drop("f")
		r.copy("kept", "l/f")
	},
	"moved": func(r *lossyRig, _ string) {
		r.move("l/f", "away")
		r.move("away", "l/f")
	},
	"folder moved": func(r *lossyRig, _ string) {
		r.move("l", "away")
		r.move("away", "l")
	},
}

// What each change to the bucket's file gives with each change here, however
// the sync comes to see them: it looks at the bucket, or tries first with what
// it knew, or was stopped.
func TestTwoWayTable(t *testing.T) {
	type outcome struct {
		f      string
		copies []string
	}
	there := map[string]func(r *lossyRig){
		"same": func(*lossyRig) {},
		"chmod": func(r *lossyRig) {
			chmodRemote(t, r.other, "sync-test", "l/f", 0o755)
		},
		"other": func(r *lossyRig) { r.put("f", "theirs") },
		"gone":  func(r *lossyRig) { r.drop("f") },
	}
	want := map[string]map[string]outcome{
		"same":    {"same": {"agreed", nil}, "chmod": {"agreed", nil}, "other": {"theirs", nil}, "gone": {}, "put back": {"agreed", nil}},
		"changed": {"same": {"mine", nil}, "chmod": {"mine", nil}, "other": {"theirs", []string{"mine"}}, "gone": {"mine", nil}, "put back": {"mine", nil}},
		"deleted": {"same": {}, "chmod": {}, "other": {"theirs", nil}, "gone": {}, "put back": {"agreed", nil}},
	}
	for name, f := range putBack {
		there["put back: "+name] = func(r *lossyRig) { f(r, "agreed") }
	}
	for here, row := range want {
		for name, change := range there {
			t.Run(here+"/"+name, func(t *testing.T) {
				eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
					writeMode(t, filepath.Join(r.dir, "f"), "agreed", 0o644)
					r.start()
					change(r)
					switch here {
					case "changed":
						r.write("f", "mine")
					case "deleted":
						r.remove("f")
					}
					next()
					kind, _, _ := strings.Cut(name, ":")
					if here == "deleted" && name == "chmod" && strings.HasSuffix(t.Name(), "/retries") {
						// Refused, as the version is another: with a deletion
						// sent it is not sure that only the mode changed.
						r.want("agreed")
						return
					}
					r.want(row[kind].f, row[kind].copies...)
				})
			})
		}
	}
}

// The same with the answer to this sync's own change lost, and the file then
// put back by someone else as it was before.
func TestLostAnswerThenPutBack(t *testing.T) {
	for _, here := range []string{"changed", "deleted"} {
		for _, way := range []string{"saved", "copied", "with another mode"} {
			t.Run(here+"/"+way, func(t *testing.T) {
				eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
					r.write("f", "agreed")
					r.start()
					r.copy("l/f", "kept")
					want := "agreed"
					if here == "changed" {
						want = "mine" // the later change to what both sides had
						r.write("f", want)
					} else {
						r.remove("f")
					}
					r.losing(func() { r.pass(false) })
					if got, _ := remoteContent(t, r.other, "sync-test", "l/f"); got == "agreed" {
						t.Fatal("the change was not made")
					}
					switch way {
					case "saved":
						r.put("f", "agreed")
					case "copied":
						r.copy("kept", "l/f")
					default: // which alone would be a change of its mode
						r.copy("kept", "l/f")
						chmodRemote(t, r.other, "sync-test", "l/f", 0o755)
					}
					next()
					r.want(want)
				})
			})
		}
	}
}

// Put back as this sync's change is on its way: the server refuses it, and it
// is looked at first.
func TestPutBackMeanwhile(t *testing.T) {
	defer func(p, a int64) { partSize, partedAt = p, a }(partSize, partedAt)
	partSize, partedAt = 1000, 2000
	for name, mine := range map[string]string{"deleted": "", "sent": "mine", "copied": "source", "in parts": strings.Repeat("mine", 1000)} {
		t.Run(name, func(t *testing.T) {
			r := newLossyRig(t)
			r.write("g", "source")
			r.write("f", "agreed")
			r.start()
			put := func() { putBack["copied"](r, "agreed") }
			r.before.Store(&put)
			if mine == "" {
				r.remove("f")
			} else {
				r.write("f", mine)
			}
			r.pass(false)
			if r.before.Load() != nil {
				t.Fatal("nothing was sent")
			}
			if got, _ := remoteContent(t, r.other, "sync-test", "l/f"); got != "agreed" {
				t.Fatalf("what was put back is replaced by %q", got)
			}
			r.settle()
			if mine == "" {
				r.want("agreed")
			} else {
				r.want(mine)
			}
		})
	}
}

// This sync's own change of mode, its answer lost, brings back nothing deleted
// here since.
func TestLostAnswerModeThenDeleted(t *testing.T) {
	eachWay(t, func(t *testing.T, r *lossyRig, next func()) {
		r.write("f", "agreed")
		r.start()
		os.Chmod(filepath.Join(r.dir, "f"), 0o600)
		r.dirty["f"] = "f"
		r.losing(func() { r.pass(false) })
		r.remove("f")
		next()
		r.want("")
	})
}

// A file replaced in the bucket between a pass's look and its download: what
// came is what is known of it.
func TestReplacedBeforeDownload(t *testing.T) {
	for _, then := range []string{"left", "put back", "edited", "deleted"} {
		t.Run(then, func(t *testing.T) {
			r := newLossyRig(t)
			r.start()
			r.put("f", "first")
			ctx := context.Background()
			ids, _, err := r.s.gather(ctx, r.dirty, false, true)
			if err != nil {
				t.Fatal(err)
			}
			r.put("f", "later") // of the same size
			if err := r.s.pass(ctx, ids); err != nil {
				t.Fatal(err)
			}
			if got := readLocal(t, filepath.Join(r.dir, "f")); got != "later" {
				t.Fatalf("%q came", got)
			}
			if b, h := r.s.base["f"], r.s.hashes["f"]; b.SHA != contentSum("later") || h.sha != b.SHA {
				t.Errorf("known as %s and %s", b.SHA, h.sha)
			}
			r.s.report()
			want := "later"
			switch then {
			case "put back":
				want = "first"
				r.put("f", want)
			case "edited":
				want = "mine"
				r.write("f", want)
			case "deleted":
				want = ""
				r.remove("f")
			}
			r.settle()
			r.want(want)
			if c := r.s.report(); then == "left" && c.downloaded > 0 {
				t.Error("downloaded again")
			}
		})
	}
}

// With a state from before versions were kept, nothing is sent, fetched or
// deleted for not knowing them, a change is as it was, and they are known from
// then on.
func TestStateWithoutVersions(t *testing.T) {
	r := newLossyRig(t)
	for _, f := range []string{"f", "gone", "edited"} {
		r.write(f, "agreed")
	}
	r.start()
	for _, b := range r.s.base {
		if b.Version == 0 {
			t.Fatalf("%s has no version", b.Key)
		}
		b.Version = 0
	}
	r.s.baseDirt = true
	if err := r.s.saveBase(); err != nil {
		t.Fatal(err)
	}
	r.put("f", "agreed") // put back since, which cannot be told
	r.remove("gone")
	r.write("edited", "mine")
	r.start()
	if c := r.s.report(); c.uploaded != 1 || c.deleted != 1 || c.unchanged != 3 || c.downloaded+c.conflicts+c.modes != 0 {
		t.Errorf("the first pass did %+v", c)
	}
	for id, b := range r.s.base {
		if b.Version == 0 {
			t.Errorf("%s has no version", id)
		}
	}
	r.start()
	if c := r.s.report(); c.any() || len(r.s.baseFile.held) != 4 {
		t.Errorf("the second pass did %+v, the state has %d files", c, len(r.s.baseFile.held))
	}
}

func TestSavedAgain(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	for _, c := range []struct {
		name string
		b    baseEntry
		r    remoteFile
		want bool
	}{
		{"the same version", baseEntry{Version: 5}, remoteFile{version: 5}, false},
		{"a later one", baseEntry{Version: 5}, remoteFile{version: 6}, true},
		{"one of a server behind", baseEntry{Version: 5}, remoteFile{version: 4}, false},
		{"a state without", baseEntry{}, remoteFile{version: 6}, false},
		{"a server without", baseEntry{Version: 5}, remoteFile{}, false},
		{"held back", baseEntry{Version: 5, Held: true}, remoteFile{version: 6}, false},
		{"its mode changed", baseEntry{Version: 5, Mode: 0o644}, remoteFile{version: 6, mode: 0o755}, false},
		{"with another time too", baseEntry{Version: 5, Mode: 0o644}, remoteFile{version: 6, mode: 0o755, modified: at.Add(time.Second)}, true},
		{"put back without its mode", baseEntry{Version: 5, Mode: 0o755}, remoteFile{version: 6, mode: 0o644}, true},
	} {
		c.b.LocalMtime = at.UnixNano()
		if c.r.modified.IsZero() {
			c.r.modified = at
		}
		if got := newSyncer(nil, syncOptions{}).savedAgain(&c.r, &c.b); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// Every way to change a file gives it a greater version, which every answer
// has, and by which a change can be refused though the content is the same.
func TestFileVersions(t *testing.T) {
	r := newLossyRig(t)
	ctx := context.Background()
	look := func() apiclient.FileObjectInfo {
		t.Helper()
		listed, err := listFiles(ctx, r.other, "sync-test", "l/f")
		if err != nil || len(listed) != 1 {
			t.Fatal(listed, err)
		}
		page, err := r.other.ListFileChanges(ctx, "sync-test", "l/f", "", 0)
		if err != nil || len(page.Changes) != 1 || page.Changes[0].Version != listed[0].Version {
			t.Fatal(page, err)
		}
		return listed[0]
	}
	r.put("f", "content")
	was := look()
	saved := was.ChangedAt
	for _, name := range []string{"saved again", "chmod", "copied", "moved", "folder moved"} {
		switch name {
		case "saved again":
			r.put("f", "content")
		case "chmod":
			chmodRemote(t, r.other, "sync-test", "l/f", 0o755)
			saved = look().ChangedAt
		default:
			putBack[name](r, "")
		}
		now := look()
		if now.Version <= was.Version || now.ETag != was.ETag {
			t.Errorf("%s: version %d after %d, ETag %s after %s", name, now.Version, was.Version, now.ETag, was.ETag)
		}
		// Why it is not changed_at that tells: a restore or a move keeps it.
		if name != "saved again" && !now.ChangedAt.Equal(saved) {
			t.Errorf("%s: changed_at %v, was %v", name, now.ChangedAt, saved)
		}
		if err := r.other.DeleteFileObjectIfMatch(ctx, "sync-test", "l/f", was.VersionTag()); !apiclient.IsPreconditionFailed(err) {
			t.Errorf("%s: an earlier version deleted: %v", name, err)
		}
		was = now
	}
	for _, tag := range []string{was.VersionTag(), was.ETag} {
		info, err := r.other.PutFileObjectIfMatch(ctx, "sync-test", "l/f", strings.NewReader("content"), 7, "", apiclient.FileAttrs{}, tag)
		if err != nil || info.Version <= was.Version {
			t.Errorf("%s: %+v, %v", tag, info, err)
		}
	}
}

// A file in conflict twice within the second has a copy of each version at
// once, and none takes the name of one only the bucket has.
func TestConflictTwiceInASecond(t *testing.T) {
	r := newLossyRig(t)
	r.write("f", "agreed")
	r.start()
	for at := range 3 { // whatever the second it is by then
		r.put(conflictName("f", time.Now().Add(time.Duration(at)*time.Second)), "there")
	}
	for i := range 3 {
		r.put("f", fmt.Sprint("theirs ", i))
		r.write("f", fmt.Sprint("mine ", i))
		r.pass(true)
	}
	r.settle()
	r.want("theirs 2", "there", "there", "there", "mine 0", "mine 1", "mine 2")
}

// A fuzz of one file: this side writes, deletes and restores; another writes
// straight to the bucket, deletes and puts back what it had; answers are lost,
// the server cannot be reached, the sync is killed. At the end every content
// last written, and not since replaced or deleted by a writer who held it, is
// somewhere. Two are let go: what both sides last agreed on, put back in the
// bucket, gives way to a change made here to it, the later one, and put back
// here, is no change to keep from what happened in the bucket.
func TestPutBackFuzz(t *testing.T) {
	seeds := 250
	if testing.Short() {
		seeds = 40
	}
	for seed := range seeds {
		if log := putBackRun(t, int64(seed)); log != "" {
			t.Errorf("seed %d:\n%s", seed, log)
		}
	}
}

func putBackRun(t *testing.T, seed int64) (out string) {
	rnd := rand.New(rand.NewSource(seed))
	r := newLossyRig(t)
	loseNow := false
	r.random = func() bool { return loseNow }
	r.start()
	var log []string
	say := func(f string, a ...any) { log = append(log, fmt.Sprintf(f, a...)) }
	alive := map[string]bool{} // content whose last event is a write
	r.over = func(c string) { delete(alive, c) }
	local := func() (string, bool) {
		d, err := os.ReadFile(filepath.Join(r.dir, "f"))
		return string(d), err == nil
	}
	remote := func() (string, bool) { return remoteContent(t, r.other, "sync-test", "l/f") }
	n := 0
	old := []string{}
	mt := map[string]time.Time{}
	steps := 6 + rnd.Intn(10)
	for i := 0; i < steps; i++ {
		switch rnd.Intn(11) {
		case 0, 1: // write here
			if c, ok := local(); ok {
				delete(alive, c)
			}
			n++
			c := fmt.Sprint("here ", n)
			r.write("f", c)
			at := time.Now().Add(-time.Duration(1000-n) * time.Minute).Truncate(time.Second)
			os.Chtimes(filepath.Join(r.dir, "f"), at, at)
			mt[c] = at
			alive[c], old = true, append(old, c)
			say("L write %q", c)
		case 2: // delete here
			if c, ok := local(); ok {
				delete(alive, c)
				r.remove("f")
				say("L delete (had %q)", c)
			}
		case 3: // restore here an earlier content with its time
			if len(old) > 0 {
				if c, ok := local(); ok {
					delete(alive, c)
				}
				c := old[rnd.Intn(len(old))]
				if have, ok := local(); ok && have == c {
					continue // no change
				}
				r.write("f", c)
				if at, ok := mt[c]; ok {
					os.Chtimes(filepath.Join(r.dir, "f"), at, at)
				}
				if b := r.s.base["f"]; b == nil || b.SHA != contentSum(c) {
					alive[c] = true
				}
				say("L restore %q", c)
			}
		case 4: // another writes
			if c, ok := remote(); ok {
				delete(alive, c)
			}
			n++
			c := fmt.Sprint("there ", n)
			r.put("f", c)
			alive[c], old = true, append(old, c)
			say("O write %q", c)
		case 5: // another deletes
			if c, ok := remote(); ok {
				delete(alive, c)
				r.drop("f")
				say("O delete (had %q)", c)
			}
		case 6: // another puts an earlier content back
			if len(old) > 0 {
				c := old[rnd.Intn(len(old))]
				if have, ok := remote(); ok && have == c {
					continue // no change
				} else if ok {
					delete(alive, have)
				}
				r.put("f", c)
				alive[c] = true
				say("O restore %q", c)
			}
		case 7:
			loseNow = true
			r.pass(rnd.Intn(2) == 0)
			loseNow = false
			say("pass, answers lost")
		case 8:
			look := rnd.Intn(2) == 0
			r.pass(look)
			say("pass look=%v", look)
		case 9:
			r.refuse.Store(true)
			r.pass(false)
			r.refuse.Store(false)
			say("pass, server unreachable")
		case 10:
			r.start()
			say("killed and started")
		}
	}
	if rnd.Intn(2) == 0 {
		r.start()
		say("killed and started")
	}
	r.settle()
	all := map[string]bool{}
	for _, f := range localFiles(t, r.dir) {
		all[readLocal(t, filepath.Join(r.dir, f))] = true
	}
	for _, k := range bucketKeys(t, r.other, "sync-test") {
		c, _ := remoteContent(t, r.other, "sync-test", k)
		all[c] = true
	}
	for c := range alive {
		if !all[c] {
			l, lok := local()
			b, bok := remote()
			return strings.Join(log, "\n") + fmt.Sprintf("\nLOST %q; here %q(%v) bucket %q(%v)", c, l, lok, b, bok)
		}
	}
	return ""
}

// Two syncs of two directories on one bucket folder, one losing answers, each
// user adding lines to the file or deleting it: no line is lost but with a file
// deleted by a user who had it.
func TestTwoSyncsOneFile(t *testing.T) {
	seeds := 30
	if testing.Short() {
		seeds = 5
	}
	for seed := 0; seed < seeds; seed++ {
		rnd := rand.New(rand.NewSource(int64(seed)))
		r := newLossyRig(t)
		lose := false
		r.random = func() bool { return lose }
		r.start()
		dir2 := mustReal(t, t.TempDir())
		writeFile(t, filepath.Join(dir2, "stay1"), "1")
		writeFile(t, filepath.Join(dir2, "stay2"), "2")
		opt2 := r.opt
		opt2.dir, opt2.statePath = dir2, filepath.Join(t.TempDir(), "state2")
		var s2 *syncer
		start2 := func() {
			ctx := context.Background()
			s2 = newSyncer(r.other, opt2)
			if err := s2.prepare(ctx); err != nil {
				t.Fatal(err)
			}
			if err := s2.loadRemote(ctx, true); err != nil {
				t.Fatal(err)
			}
			if err := s2.scanLocal(); err != nil {
				t.Fatal(err)
			}
			s2.pass(ctx, nil)
		}
		start2()
		var lines []string
		var log []string
		killed := map[string]bool{}
		edit := func(dir, who string, i int) {
			p := filepath.Join(dir, "f")
			have, err := os.ReadFile(p)
			switch {
			case err == nil && rnd.Intn(6) == 0:
				os.Remove(p)
				for _, l := range strings.SplitAfter(string(have), "\n") {
					killed[l] = true
				}
				log = append(log, who+" deletes")
			default:
				l := fmt.Sprintf("%s %d\n", who, i)
				writeFile(t, p, string(have)+l)
				lines = append(lines, l)
				log = append(log, who+" adds "+strings.TrimSpace(l))
			}
		}
		for i := 0; i < 14; i++ {
			switch rnd.Intn(7) {
			case 0, 1:
				edit(r.dir, "one", i)
				r.dirty["f"] = "f"
			case 2, 3:
				edit(dir2, "two", i)
			case 4:
				lose = rnd.Intn(2) == 0
				look := rnd.Intn(2) == 0
				r.pass(look)
				log = append(log, fmt.Sprintf("one passes look=%v lose=%v", look, lose))
				lose = false
			case 5:
				start2()
				log = append(log, "two passes (afresh)")
			case 6:
				r.start()
				log = append(log, "one killed and started")
			}
		}
		for range 4 {
			r.settle()
			start2()
		}
		all := ""
		for _, d := range []string{r.dir, dir2} {
			for _, f := range localFiles(t, d) {
				all += readLocal(t, filepath.Join(d, f))
			}
		}
		for _, k := range bucketKeys(t, r.other, "sync-test") {
			c, _ := remoteContent(t, r.other, "sync-test", k)
			all += c
		}
		for _, l := range lines {
			if !killed[l] && !strings.Contains(all, l) {
				t.Errorf("seed %d: %q lost\n%s", seed, l, strings.Join(log, "\n"))
				break
			}
		}
	}
}
