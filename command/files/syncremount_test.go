package command_files

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// mountRig is a two-way sync of a directory on a disk that can be unmounted,
// leaving its mount point.
type mountRig struct {
	*deleteRig
}

func newMountRig(t *testing.T, files int) *mountRig {
	return &mountRig{newDeleteRig(t, files, modeTwoWay)}
}

func (r *mountRig) swap(away, in string) {
	r.t.Helper()
	if err := os.Rename(r.dir, r.dir+away); err != nil {
		r.t.Fatal(err)
	}
	if err := os.Rename(r.dir+in, r.dir); err != nil {
		r.t.Fatal(err)
	}
	r.dirty = map[string]string{}
}

// unmount and mount change what is at the directory; the sync notices as it
// runs, or is started again as a new one.
func (r *mountRig) unmount(running bool) error {
	r.t.Helper()
	os.Mkdir(r.dir+"-point", 0o755)
	r.swap("-disk", "-point")
	r.opt.replaced = running
	return r.start()
}

func (r *mountRig) mount(running bool) error {
	r.t.Helper()
	r.swap("-point", "-disk")
	r.opt.replaced = running
	return r.start()
}

func (r *mountRig) there(i int, content string) {
	r.t.Helper()
	putRemote(r.t, r.client, "sync-test", "md/"+rigFile(i), content)
}

// is checks a file on both sides, "" for none.
func (r *mountRig) is(rel, want string) {
	r.t.Helper()
	here, _ := os.ReadFile(filepath.Join(r.dir, rel))
	there, _ := remoteContent(r.t, r.client, "sync-test", "md/"+rel)
	if string(here) != want || there != want {
		r.t.Errorf("%s is %q here and %q there, want %q", rel, here, there, want)
	}
}

func (r *mountRig) noConflicts() {
	r.t.Helper()
	for _, f := range localFiles(r.t, r.dir) {
		if strings.Contains(f, ".conflict-") {
			r.t.Errorf("a copy %s", f)
		}
	}
}

// eachRestart runs a test with the sync running through the unmounting and
// mounting, and started again at either.
func eachRestart(t *testing.T, f func(t *testing.T, out, in bool)) {
	for name, c := range map[string][2]bool{"running": {true, true}, "stopped": {false, false}, "stopped to unmount": {false, true}, "stopped to mount": {true, false}} {
		t.Run(name, func(t *testing.T) { f(t, c[0], c[1]) })
	}
}

// What changed in the bucket while the disk was unmounted is brought to the
// disk when it is back, as to one whose sync was stopped: the disk's old
// copies replace nothing, and nothing is written into the mount point.
func TestRemountBringsChanges(t *testing.T) {
	const files = 10
	eachRestart(t, func(t *testing.T, out, in bool) {
		r := newMountRig(t, files)
		for range 2 {
			r.held(r.unmount(out), emptyDir, files)
			for _, v := range []string{"newer", "newest"} {
				r.there(0, v)
				r.there(1, v)
				putRemote(t, r.client, "sync-test", "md/added/a.txt", v)
				putRemote(t, r.client, "sync-test", "md/folder/", "")
				r.step()
			}
			r.remove(false, 2, 3)
			r.step()
			r.start() // and again, still unmounted
			r.quietHere()
			if e, _ := os.ReadDir(r.dir); len(e) > 0 {
				t.Fatalf("the mount point has %v", e)
			}
			writeFile(t, filepath.Join(r.dir+"-disk", rigFile(1)), "edited on the disk")
			r.ok(r.mount(in))
			r.is(rigFile(0), "newest")
			r.is(rigFile(2), "")
			r.is("added/a.txt", "newest")
			r.both(rigFile(1), "newest", "edited on the disk")
			r.want(files+1, files+1)
			if _, err := os.Stat(filepath.Join(r.dir, "folder")); err != nil {
				t.Error(err)
			}
			r.ok(r.start())
			r.want(files+1, files+1)

			// As it was, for the second time round.
			for _, f := range localFiles(t, r.dir) {
				if strings.Contains(f, ".conflict-") || f == "added/a.txt" {
					os.Remove(filepath.Join(r.dir, f))
					r.dirty[f] = f
				}
			}
			r.put(true, 0, 3)
			r.ok(r.step())
			r.want(files, files)
		}
	})
}

// The one file of a folder is brought down at once, when the sync was stopped
// as its disk went, and is kept both ways then.
func TestRemountOneFile(t *testing.T) {
	eachRestart(t, func(t *testing.T, out, in bool) {
		r := newMountRig(t, 1)
		r.there(0, "newer")
		r.unmount(out)
		r.there(0, "newest")
		r.step()
		err := r.mount(in)
		if out {
			r.ok(err)
			r.is(rigFile(0), "newest")
			r.noConflicts()
			return
		}
		r.held(err, again, 1)
		r.ok(r.quietHere())
		r.both(rigFile(0), "0", "newest")
	})
}

// Unmounted and back with nothing changed: nothing is done.
func TestRemountUnchanged(t *testing.T) {
	const files = 10
	eachRestart(t, func(t *testing.T, out, in bool) {
		r := newMountRig(t, files)
		r.held(r.unmount(out), "refus", files)
		r.ok(r.mount(in))
		r.ok(r.step())
		r.want(files, files)
		r.noConflicts()
		// Later changes and deletions are as any.
		r.write(rigFile(0), "edited")
		r.remove(true, 1, 3)
		r.ok(r.step())
		r.opt.replaced = false
		r.is(rigFile(0), "edited")
		r.want(files-2, files-2)
		r.remove(true, 3, 5)
		r.ok(r.start())
		r.want(files-4, files-4)
	})
}

// Files written into the mount point look like the folder being filled. When
// the disk is back, before or after the rest went there too, nothing newer is
// lost: it is on both sides, under its name or beside it.
func TestRemountFilled(t *testing.T) {
	const files = 10
	for _, filled := range []bool{false, true} {
		eachRestart(t, func(t *testing.T, out, in bool) {
			r := newMountRig(t, files)
			r.held(r.unmount(out), emptyDir, files)
			r.there(0, "newer")
			putRemote(t, r.client, "sync-test", "md/added.txt", "a")
			r.write("written.txt", "w")
			r.step()
			if filled {
				r.ok(r.quietHere())
				r.want(files+2, files+2)
				r.opt.replaced = false
				r.ok(r.start())
				// Whatever is written after that is no different.
				r.write("written.txt", "more")
				r.there(7, "newer")
				putRemote(t, r.client, "sync-test", "md/added.txt", "more")
				r.ok(r.step())
				r.ok(r.start())
			}
			if err := r.mount(in); err != nil {
				r.held(err, again, map[bool]int{false: 1, true: 4}[filled])
				r.ok(r.quietHere())
			}
			r.ok(r.start())
			if filled {
				r.both(rigFile(0), "0", "newer")
				r.both(rigFile(7), "7", "newer")
				r.want(files+4, files+4)
			} else {
				r.is(rigFile(0), "newer")
				r.want(files+2, files+2)
				r.noConflicts()
			}
			r.is("added.txt", map[bool]string{false: "a", true: "more"}[filled])
			r.is("written.txt", map[bool]string{false: "w", true: "more"}[filled])
			// Over: changes and deletions are as any.
			r.opt.replaced = false
			r.remove(true, 1, 3)
			r.write(rigFile(4), "edited")
			os.Remove(filepath.Join(r.dir, "added.txt"))
			r.ok(r.start())
			r.is("added.txt", "")
			r.is(rigFile(4), "edited")
			r.is(rigFile(1), "")
		})
	}
}

// So it is with a program that goes on writing its one file there, the rest
// changing only later.
func TestRemountLogWritten(t *testing.T) {
	const files = 10
	r := newMountRig(t, files)
	r.held(r.unmount(true), emptyDir, files)
	r.write("log.txt", "1")
	r.step()
	r.ok(r.quietHere())
	r.opt.replaced = false
	r.write("log.txt", "2")
	r.ok(r.step())
	r.there(7, "newer")
	r.ok(r.step())
	r.ok(r.start())
	r.write("log.txt", "3")
	r.ok(r.step())
	r.held(r.mount(false), again, 2)
	r.ok(r.quietHere())
	r.both(rigFile(7), "7", "newer")
	r.is("log.txt", "3")
	r.want(files+2, files+2)
}

// A different disk mounted there, then the first again: neither's old copies
// replace what is newer in the bucket.
func TestRemountOtherDisk(t *testing.T) {
	const files = 10
	for _, same := range []int{0, 4} { // files of the first disk on the other
		for _, running := range []bool{true, false} {
			r := newMountRig(t, files)
			os.Mkdir(r.dir+"-other", 0o755)
			writeFile(t, filepath.Join(r.dir+"-other", "other.txt"), "o")
			for i := range same {
				writeFile(t, filepath.Join(r.dir+"-other", rigFile(i)), string(rune('0'+i)))
			}
			r.held(r.unmount(true), emptyDir, files)
			r.swap("-point", "-other")
			r.held(r.start(), again, files-same)
			r.there(0, "newer")
			r.there(9, "newer")
			r.step()
			r.ok(r.quietHere())
			r.want(files+1, files+1)
			r.swap("-other", "-point")
			r.start()
			if err := r.mount(running); err != nil {
				r.held(err, again, 3)
				r.ok(r.quietHere())
			}
			r.both(rigFile(0), "0", "newer")
			r.both(rigFile(9), "9", "newer")
			r.is("other.txt", "o")
			r.want(files+3, files+3)
		}
	}
}

// An old copy on another disk is kept beside the bucket's newer version.
func TestRemountOldCopies(t *testing.T) {
	r := newMountRig(t, 10)
	os.Mkdir(r.dir+"-other", 0o755)
	writeFile(t, filepath.Join(r.dir+"-other", rigFile(0)), "older")
	writeFile(t, filepath.Join(r.dir+"-other", rigFile(1)), "1")
	r.swap("-disk", "-other")
	r.opt.replaced = true
	r.held(r.start(), again, 9)
	r.want(2, 10)
	r.ok(r.quietHere())
	r.both(rigFile(0), "older", "0")
	r.want(11, 11)
}

// Without --delete the mount point is filled at once, and the disk's old copies
// are kept beside what is newer when it is back.
func TestRemountWithoutDelete(t *testing.T) {
	const files = 10
	eachRestart(t, func(t *testing.T, out, in bool) {
		r := newMountRig(t, files)
		r.opt.del = false
		r.there(0, "newer")
		putRemote(t, r.client, "sync-test", "md/added.txt", "a")
		for range 2 { // and again, still unmounted
			r.ok(r.unmount(out))
			r.want(files+1, files+1)
			os.RemoveAll(r.dir + "-point")
			r.there(1, "newer")
			r.ok(r.step())
			if err := r.mount(in); err != nil {
				r.held(err, again, 2)
				r.ok(r.quietHere())
				break
			}
			t.Error("nothing kept both ways")
		}
		r.both(rigFile(0), "0", "newer")
		r.both(rigFile(1), "1", "newer")
		r.is("added.txt", "a")
		r.want(files+3, files+3)
		r.opt.replaced = false
		r.ok(r.start())
		r.want(files+3, files+3)
	})
}

// A folder that is empty at every start, the state being kept elsewhere.
// Without --delete it is filled at once each time, and with it held.
func TestStartsEmptyEveryTime(t *testing.T) {
	const files = 10
	for _, del := range []bool{false, true} {
		r := newMountRig(t, files)
		r.opt.del = del
		for i := range 4 {
			v := string(rune('a' + i))
			r.there(0, "bucket "+v)
			putRemote(t, r.client, "sync-test", "md/new-"+v+".txt", v)
			os.RemoveAll(r.dir)
			os.Mkdir(r.dir, 0o755)
			err := r.start()
			if del {
				r.held(err, emptyDir, files-1)
				r.want(0, files+1+i)
				continue
			}
			r.ok(err)
			r.want(files+1+i, files+1+i)
			r.is(rigFile(0), "bucket "+v)
			if i > 0 {
				r.is(rigFile(1), "edited "+string(rune('a'+i-1)))
			}
			r.write(rigFile(1), "edited "+v)
			r.write(rigFile(0), "edited "+v)
			r.ok(r.step())
			r.is(rigFile(0), "edited "+v)
			r.is(rigFile(1), "edited "+v)
		}
		r.noConflicts()
	}
}

// One way, the source has its way: down, the disk is brought up to date; up,
// it is what counts.
func TestRemountOneWay(t *testing.T) {
	const files = 10
	for mode, want := range map[syncMode]string{modeDown: "newer", modeUp: "0"} {
		r := &mountRig{newDeleteRig(t, files, mode)}
		r.unmount(true)
		r.there(0, "newer")
		r.start()
		r.ok(r.mount(true))
		r.is(rigFile(0), want)
		r.want(files, files)
	}
}

// identity gives the directory another one, as a space made again or a restart
// can: the same files in another directory.
func (r *mountRig) identity() {
	r.t.Helper()
	if out, err := exec.Command("cp", "-Rp", r.dir, r.dir+"-copy").CombinedOutput(); err != nil {
		r.t.Fatalf("%v: %s", err, out)
	}
	r.swap("-was", "-copy")
	os.RemoveAll(r.dir + "-was")
	r.opt.replaced = false
}

// eachIdentity runs a test with the directory the same at each start, and
// another.
func eachIdentity(t *testing.T, f func(t *testing.T, restart func(r *mountRig) error)) {
	for name, change := range map[string]bool{"same": false, "another": true} {
		t.Run(name, func(t *testing.T) {
			f(t, func(r *mountRig) error {
				r.t.Helper()
				if change {
					r.identity()
				}
				return r.start()
			})
		})
	}
}

// A folder emptied while the sync was stopped, and started again at every
// stage of being filled: nothing is deleted from the bucket.
func TestEmptiedRestarts(t *testing.T) {
	const files = 10
	eachIdentity(t, func(t *testing.T, restart func(r *mountRig) error) {
		r := newMountRig(t, files)
		r.empty(files)
		r.held(restart(r), emptyDir, files)
		r.held(restart(r), emptyDir, files)
		r.there(0, "newer")
		r.step()
		restart(r)
		r.want(len(localFiles(t, r.dir)), files)
		r.put(true, 3, 5)
		restart(r)
		_, there := r.count()
		if there != files {
			t.Fatalf("%d files in the bucket after files were put back, want %d", there, files)
		}
		r.step()
		restart(r)
		r.ok(r.quietHere())
		r.want(files, files)
		r.ok(restart(r))
		r.want(files, files)
		r.is(rigFile(0), "newer")
		// Filled: deletions and edits are as any, on either side.
		r.remove(true, 5, 7)
		r.write(rigFile(4), "edited")
		r.remove(false, 7, 8)
		r.ok(restart(r))
		r.want(files-3, files-3)
		r.is(rigFile(4), "edited")
		r.noConflicts()
	})
}

// An ordinary volume, with changes made in the bucket and here while the sync
// was stopped: each is passed on, whether the directory is the same or not.
func TestRestartWithFiles(t *testing.T) {
	const files = 10
	eachIdentity(t, func(t *testing.T, restart func(r *mountRig) error) {
		r := newMountRig(t, files)
		r.there(0, "newer")
		r.remove(false, 1, 3)
		putRemote(t, r.client, "sync-test", "md/added.txt", "a")
		r.remove(true, 3, 5)
		r.write(rigFile(5), "edited")
		r.ok(restart(r))
		r.is(rigFile(0), "newer")
		r.is(rigFile(5), "edited")
		r.is("added.txt", "a")
		r.want(files-3, files-3)
		r.noConflicts()
		r.ok(restart(r))
		r.want(files-3, files-3)
	})
}

// A folder with no state is filled at once.
func TestNewFolderIsFilled(t *testing.T) {
	r := newMountRig(t, 10)
	r.empty(10)
	os.Remove(r.opt.statePath)
	r.ok(r.start())
	r.want(10, 10)
}
