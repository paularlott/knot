//go:build integration

package suites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/integration-tests/harness"
	"github.com/paularlott/knot/internal/backupfile"
	"github.com/paularlott/knot/internal/database/model"
)

// TestBackupAllUsersBuckets proves that a lost server's file storage comes
// back whole. Five users own buckets of every sort, private, shared and
// empty, one of the users disabled and one no longer allowed file storage,
// and an account with only the Backup Server permission backs them up. The
// server is changed, the backup refreshed, and the server and its data
// removed. Everything the API says of the users, buckets and files of the
// server restored from the backup, and every byte of every file, must then
// be what the old server said: nothing missing, nothing extra. It also
// checks restoring twice, restoring a bucket and a folder into the running
// server, and a restore from a backup with a file's content lost and
// another's damaged.
func TestBackupAllUsersBuckets(t *testing.T) {
	harness.Feature(t, "admin")
	ctx, cancel := testCtx(300)
	defer cancel()
	const key = "0123456789abcdef0123456789abcdef"
	start := time.Now()
	stage := func(name string) { t.Logf("%5.1fs %s", time.Since(start).Seconds(), name) }

	// The knot command runs from a folder of its own, which outlives the
	// first server's.
	root := t.TempDir()
	cli, backupDir, oldFiles := filepath.Join(root, "cli"), filepath.Join(root, "backup"), filepath.Join(root, "old-files")
	if err := os.MkdirAll(cli, 0755); err != nil {
		t.Fatal(err)
	}
	knot := func(s *harness.Server, token string, args ...string) (string, error) {
		return runBin(bins.Server, cli, append(args, "--server", s.BaseURL, "--token", token, "--encrypt-key", key)...)
	}

	s, err := harness.StartServer(cfg, bins, "bakall", "--files-path", oldFiles)
	if err != nil {
		t.Fatalf("boot the server: %v", err)
	}
	t.Cleanup(s.Stop)
	admin, err := harness.ProvisionAdmin(s, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}

	// Two groups, one adding to its members' quotas, and the users.
	groups := map[string]string{}
	for _, g := range []apiclient.GroupRequest{{Name: "team", FileStorageMB: 300, MaxBuckets: 3}, {Name: "readers"}} {
		id, code, err := admin.Client.CreateGroup(ctx, &g)
		if err != nil {
			t.Fatalf("create group %s: %v (status %d)", g.Name, err, code)
		}
		groups[g.Name] = id
	}
	ownBuckets := []uint16{model.PermissionUseFiles, model.PermissionShareBuckets, model.PermissionTransferBuckets}
	users, roles := map[string]*harness.User{"admin": admin}, map[string]string{}
	for _, u := range []struct {
		name        string
		permissions []uint16
		groups      []string
		quotaMB     uint32
	}{
		{"alice", ownBuckets, []string{groups["readers"]}, 500},
		{"bob", ownBuckets, nil, 700},
		{"carol", ownBuckets, []string{groups["team"]}, 0},
		{"dave", ownBuckets, []string{groups["team"]}, 50},
		{"erin", ownBuckets, []string{groups["team"], groups["readers"]}, 0},
		{"backups", []uint16{model.PermissionBackup}, nil, 0},
	} {
		roleId, code, err := admin.Client.CreateRole(ctx, &apiclient.RoleRequest{Name: "role-" + u.name, Permissions: u.permissions})
		if err != nil {
			t.Fatalf("create role for %s: %v (status %d)", u.name, err, code)
		}
		roles[u.name] = roleId
		if _, code, err := admin.Client.CreateUser(ctx, &apiclient.CreateUserRequest{
			Username: u.name, Password: "Passw0rd!" + u.name, Email: u.name + "@knot.test", Roles: []string{roleId}, Groups: u.groups, Active: true,
			MaxSpaces: 1, FileStorageMB: u.quotaMB, MaxBuckets: 20, PreferredShell: "bash", Timezone: "UTC",
		}); err != nil {
			t.Fatalf("create user %s: %v (status %d)", u.name, err, code)
		}
		if users[u.name], err = harness.LoginUser(s, u.name, "Passw0rd!"+u.name); err != nil {
			t.Fatal(err)
		}
	}
	// The backups are taken as the docs advise, with a token that can do
	// nothing else.
	backupToken, code, err := users["backups"].Client.CreateToken(ctx, "backups", []string{model.ScopeBackup})
	if err != nil {
		t.Fatalf("create the backup token: %v (status %d)", err, code)
	}

	files := &bakFiles{t: t, ctx: ctx, users: users, want: map[string]map[string]bakFile{}}
	bakPopulate(files)
	share := func(bucket, kind, name, access string) {
		t.Helper()
		owner, _, _ := strings.Cut(bucket, "--")
		if _, err := users[owner].Client.ShareFileBucket(ctx, bucket, apiclient.FileShareRequest{Type: kind, Name: name, Access: access}); err != nil {
			t.Fatalf("share %s with %s %s: %v", bucket, kind, name, err)
		}
	}
	share("alice--docs", "user", "bob", "read")
	share("alice--docs", "user", "backups", "read") // ended before the refresh
	share("alice--shared", "group", "team", "write")
	share("bob--docs", "user", "alice", "read") // to write before the refresh
	share("bob--media", "group", "readers", "read")
	share("carol--notes", "all", "", "read")
	share("dave--plans", "user", "bob", "write")
	bakSchedule(t, s, users["alice"], "alice--docs", "", "daily", 5)
	bakSchedule(t, s, users["alice"], "alice--docs", "projects", "weekly", 3)
	bakSchedule(t, s, users["bob"], "bob--media", "", "weekly", 2)

	// A snapshot of a bucket and one of a folder, then changes to the files
	// they are of, so the older content is only in the snapshots.
	bucketSnapshot, err := users["alice"].Client.TakeFileSnapshot(ctx, "alice--docs", "")
	if err != nil {
		t.Fatalf("snapshot of a bucket: %v", err)
	}
	folderSnapshot, err := users["bob"].Client.TakeFileSnapshot(ctx, "bob--docs", "projects")
	if err != nil {
		t.Fatalf("snapshot of a folder: %v", err)
	}
	inSnapshots := map[string]string{ // bucket:key to the content the snapshot holds
		"alice--docs:" + bucketSnapshot.Folder + "projects/site/index.html": string(files.want["alice--docs"]["projects/site/index.html"].data),
		"bob--docs:" + folderSnapshot.Folder + "site/index.html":            string(files.want["bob--docs"]["projects/site/index.html"].data),
		"bob--docs:" + folderSnapshot.Folder + "site/js/app-01.js":          string(files.want["bob--docs"]["projects/site/js/app-01.js"].data),
	}
	files.put("alice--docs", "projects/site/index.html", bakFile{data: []byte("alice's page since the snapshot")})
	files.put("bob--docs", "projects/site/index.html", bakFile{data: []byte("bob's page since the snapshot")})
	files.delete("bob--docs", "projects/site/js/app-01.js")
	stage("filled the server")

	// The first backup, then changes of every kind, and a refresh.
	if out, err := knot(s, backupToken, "admin", "backup", backupDir); err != nil {
		t.Fatalf("knot admin backup: %v\n%s", err, out)
	}
	content, err := backupfile.NewContent(backupDir, key, true)
	if err != nil {
		t.Fatal(err)
	}
	doomed := sha256Hex(files.want["bob--docs"]["doomed.txt"].data)
	if !content.Has(doomed) {
		t.Error("the first backup lacks the content of bob--docs:doomed.txt")
	}
	before := bakContentNames(t, backupDir)
	stage("first backup")

	files.put("alice--docs", "after/added é.txt", bakFile{data: []byte("added after the first backup"), attrs: apiclient.FileAttrs{Mode: 0640, Mtime: bakTimes[1]}})
	files.put("alice--docs", "overwritten.txt", bakFile{data: []byte("version 3, after the first backup")})
	files.delete("alice--docs", "doomed.txt") // which a snapshot still holds
	files.delete("bob--docs", "doomed.txt")
	script := files.want["alice--docs"]["projects/site/build.sh"]
	script.attrs.Mode = 0700
	files.put("alice--docs", "projects/site/build.sh", script) // only its mode changes
	files.bucket("alice--late")
	for i := range 5 {
		files.put("alice--late", fmt.Sprintf("late/%d.txt", i), bakFile{data: fmt.Appendf(nil, "late file %d", i)})
	}
	if _, err := users["alice"].Client.TakeFileSnapshot(ctx, "alice--late", "late"); err != nil {
		t.Fatal(err)
	}
	files.deleteBucket("bob--scrap")
	share("bob--docs", "user", "alice", "write")
	if _, err := users["alice"].Client.UnshareFileBucket(ctx, "alice--docs", apiclient.FileUnshareRequest{Type: "user", Name: "backups"}); err != nil {
		t.Fatal(err)
	}
	// carol may no longer use file storage, dave is disabled, and bob has
	// less room than his files take.
	if code, err := admin.Client.UpdateRole(ctx, roles["carol"], &apiclient.RoleRequest{Name: "role-carol", Permissions: []uint16{model.PermissionUseSpaces}}); err != nil {
		t.Fatalf("take carol's permission away: %v (status %d)", err, code)
	}
	bakUpdateUser(t, ctx, admin, users["dave"], func(u *apiclient.UpdateUserRequest) { u.Active = false })
	bakUpdateUser(t, ctx, admin, users["bob"], func(u *apiclient.UpdateUserRequest) { u.FileStorageMB = 1 })

	out, err := knot(s, backupToken, "admin", "backup", "--prune", backupDir)
	if err != nil {
		t.Fatalf("refresh the backup: %v\n%s", err, out)
	}
	stage("refreshed the backup")

	// What the old server holds, checked against what was written to it.
	old := bakCapture(t, s, admin.Token, users, nil)
	files.check(old)
	bakCheckAccess(t, old)
	if n := len(files.want["alice--archive"]); n <= 1000 {
		t.Errorf("alice--archive has %d files, which one page of a listing holds", n)
	}
	for at, want := range inSnapshots {
		if got := old.files[at]; got.sha != sha256Hex([]byte(want)) {
			t.Errorf("the snapshot file %s doesn't hold the content from before the change: %+v", at, got)
		}
	}
	stage(fmt.Sprintf("read the old server: %d files, %d facts", len(old.files), len(old.facts)))

	// The refresh copied what was new and no more, and the folder now holds
	// the content of the server's files and no other.
	names := map[string]bool{}
	added := 0
	for _, f := range old.files {
		if name := content.Name(f.sha); !names[name] {
			names[name] = true
			if !before[name] {
				added++
			}
		}
	}
	if m := regexp.MustCompile(`file content +(\d+) copied`).FindStringSubmatch(out); m == nil || m[1] != strconv.Itoa(added) || added == 0 {
		t.Errorf("the refresh should have copied %d contents:\n%s", added, out)
	}
	held := bakContentNames(t, backupDir)
	for name := range names {
		if !held[name] {
			t.Errorf("content %s is not in the backup", name)
		}
	}
	if len(held) != len(names) {
		t.Errorf("the backup holds %d contents, the server's files have %d", len(held), len(names))
	}
	if content.Has(doomed) {
		t.Error("--prune left the content of a deleted file")
	}

	// The server is lost, with its database and its files.
	s.Stop()
	for _, dir := range []string{s.DataDir, oldFiles} {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	if resp, err := http.Get(s.BaseURL + "/health"); err == nil {
		resp.Body.Close()
		t.Fatal("the old server still answers")
	}

	stage("lost the server")

	// A copy of the backup with the content of one file lost and another's
	// damaged is restored into a server of its own meanwhile.
	const lost, damaged = "bob--docs:sizes/65535.bin", "bob--docs:sizes/200000.bin"
	badDir := filepath.Join(root, "bad-backup")
	if err := os.CopyFS(badDir, os.DirFS(backupDir)); err != nil {
		t.Fatal(err)
	}
	badPath := func(at string) string { return backupfile.ContentPath(badDir, content.Name(old.files[at].sha)) }
	if err := os.Remove(badPath(lost)); err != nil {
		t.Fatal(err)
	}
	sealed, err := os.ReadFile(badPath(damaged))
	if err != nil {
		t.Fatal(err)
	}
	sealed[len(sealed)/2] ^= 1
	if err := os.WriteFile(badPath(damaged), sealed, 0600); err != nil {
		t.Fatal(err)
	}
	var bad struct {
		s    *harness.Server
		boot *harness.User
		own  map[string]bool
		out  string
		err  error // of the server
		cmd  error // of the restore
	}
	badDone := make(chan struct{})
	go func() {
		defer close(badDone)
		if bad.s, bad.err = harness.StartServer(cfg, bins, "bakall-bad", "--files-path", filepath.Join(root, "bad-files")); bad.err != nil {
			return
		}
		if bad.boot, bad.err = harness.ProvisionAdmin(bad.s, "bootstrap", "BootPassw0rd!"); bad.err != nil {
			return
		}
		if bad.own, bad.err = bakRoleIds(bad.boot); bad.err != nil {
			return
		}
		bad.out, bad.cmd = knot(bad.s, bad.boot.Token, "admin", "restore", badDir)
	}()
	t.Cleanup(func() {
		<-badDone
		if bad.s != nil {
			bad.s.Stop()
		}
	})

	// The whole backup, restored into a new server. The first user made to
	// do it is deleted after, as the docs say.
	s2, err := harness.StartServer(cfg, bins, "bakall-new", "--files-path", filepath.Join(root, "new-files"))
	if err != nil {
		t.Fatalf("boot the new server: %v", err)
	}
	t.Cleanup(s2.Stop)
	boot, err := harness.ProvisionAdmin(s2, "bootstrap", "BootPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}
	own, err := bakRoleIds(boot)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := knot(s2, boot.Token, "admin", "restore", backupDir); err != nil || !strings.Contains(out, "Restore completed successfully.") {
		t.Fatalf("knot admin restore: %v\n%s", err, out)
	}
	stage("restored")
	newAdmin := harness.NewClient(s2, admin.Token)
	if err := newAdmin.DeleteUser(ctx, boot.Id); err != nil {
		t.Fatalf("delete the first user: %v", err)
	}
	// Read with the tokens the users had on the old server.
	restored := bakCapture(t, s2, admin.Token, users, own)
	bakSame(t, "the restored server", old, restored)
	stage("compared the restored server")

	for name, u := range users {
		again, err := harness.LoginUser(s2, name, u.Password)
		if name == "dave" {
			if err == nil {
				t.Error("dave, who is disabled, can log in to the restored server")
			}
			continue
		}
		if err != nil {
			t.Errorf("log in to the restored server: %v", err)
		} else if again.Id != u.Id {
			t.Errorf("%s has id %s on the restored server, had %s", name, again.Id, u.Id)
		}
	}
	if out, err := knot(s2, admin.Token, "admin", "file", "fsck", "--deep"); err != nil || !strings.Contains(out, "No problems found") {
		t.Errorf("fsck --deep of the restored server: %v\n%s", err, out)
	}
	stage("logged in and checked the files")

	// Sharing works: erin and bob write where they may, and the owner
	// reads it; bob has no more room. A file is deleted too, so there are changes newer than the
	// backup, which restoring it again must leave alone.
	files.users = map[string]*harness.User{}
	for name, u := range users {
		c := *u
		c.Client = harness.NewClient(s2, u.Token)
		files.users[name] = &c
	}
	files.putAs("erin", "alice--shared", "from erin.txt", bakFile{data: []byte("erin was here")})
	files.putAs("bob", "dave--plans", "common.txt", bakFile{data: []byte("bob changed this")})
	if err := files.send(files.users["alice"].Client, "bob--docs", "too much.txt", bakFile{data: []byte("over bob's quota")}); apiclient.StatusCode(err) != http.StatusRequestEntityTooLarge {
		t.Errorf("a write over bob's quota: %v", err)
	}
	if got := fetchFile(t, files.users["alice"].Client, "alice--shared", "from erin.txt"); string(got) != "erin was here" {
		t.Errorf("alice reads %q in the file erin wrote", got)
	}
	files.delete("alice--docs", "overwritten.txt")
	changed := bakCapture(t, s2, admin.Token, users, own)
	files.check(changed)
	if out, err := knot(s2, backupToken, "admin", "restore", backupDir); err != nil || !strings.Contains(out, "Restore completed successfully.") {
		t.Errorf("restore a second time: %v\n%s", err, out)
	}
	bakSame(t, "the server after a second restore", changed, bakCapture(t, s2, admin.Token, users, own))
	stage("restored a second time")

	// One folder, and all of a bucket, from the backup into the running
	// server. alice's bucket has the names hardest to carry.
	alice := files.users["alice"].Client
	for name := range files.want["alice--docs"] {
		if strings.HasPrefix(name, "projects/") {
			files.delete("alice--docs", name)
		}
	}
	if out, err := knot(s2, admin.Token, "admin", "file", "restore", "-r", backupDir, "alice--docs:projects/"); err != nil {
		t.Errorf("restore a folder: %v\n%s", err, out)
	}
	bakSameFiles(t, "the restored folder", "alice--docs", "projects/", old, bakReadBucket(t, alice, "alice--docs"))

	if err := alice.DeleteFileBucket(ctx, "alice--docs", true); err != nil {
		t.Fatal(err)
	}
	if out, err := knot(s2, admin.Token, "admin", "file", "restore", "-r", backupDir, "alice--docs:/"); err == nil || !strings.Contains(out, "no longer exists") {
		t.Errorf("restore into a deleted bucket: %v\n%s", err, out)
	}
	if _, err := alice.CreateFileBucket(ctx, "docs"); err != nil {
		t.Fatal(err)
	}
	if out, err := knot(s2, admin.Token, "admin", "file", "restore", "-r", backupDir, "alice--docs:/"); err != nil || !strings.Contains(out, "files in .snapshots left out") {
		t.Errorf("restore a whole bucket: %v\n%s", err, out)
	}
	bakSameFiles(t, "the restored bucket", "alice--docs", "", old, bakReadBucket(t, alice, "alice--docs"))
	if out, err := knot(s2, admin.Token, "admin", "file", "fsck", "--deep"); err != nil || !strings.Contains(out, "No problems found") {
		t.Errorf("fsck --deep after restoring files: %v\n%s", err, out)
	}
	stage("restored a folder and a bucket")

	// The damaged backup: the restore says what is wrong and fails, and all
	// but the two files is there. The good backup then puts them right.
	<-badDone
	if bad.err != nil {
		t.Fatalf("the server for the damaged backup: %v", bad.err)
	}
	stage("restored the damaged backup")
	if bad.cmd == nil {
		t.Error("the restore of a damaged backup succeeded")
	}
	for _, says := range []string{
		"already held, 1 missing from the backup, 1 damaged in the backup\n",
		"    " + lost + ": missing from the backup\n",
		"    " + damaged + ": damaged in the backup\n",
		"the restore finished with 2 problems",
	} {
		if !strings.Contains(bad.out, says) {
			t.Errorf("the restore of a damaged backup doesn't say %q:\n%s", says, bad.out)
		}
	}
	badAdmin := harness.NewClient(bad.s, admin.Token)
	if err := badAdmin.DeleteUser(ctx, bad.boot.Id); err != nil {
		t.Fatal(err)
	}
	partial := bakCapture(t, bad.s, admin.Token, users, bad.own)
	for _, at := range []string{lost, damaged} {
		if partial.files[at].failed == "" {
			t.Errorf("%s reads back, though the backup had no good copy of it", at)
		}
		delete(partial.files, at)
	}
	rest := bakState{facts: old.facts, files: map[string]bakRead{}}
	for at, f := range old.files {
		if at != lost && at != damaged {
			rest.files[at] = f
		}
	}
	bakSame(t, "the server restored from the damaged backup", rest, partial)
	if out, err := knot(bad.s, admin.Token, "admin", "file", "fsck", "--repair", "--from-backup", backupDir); err != nil {
		t.Errorf("fsck --repair --from-backup: %v\n%s", err, out)
	}
	bakSame(t, "the server repaired from the good backup", old, bakCapture(t, bad.s, admin.Token, users, bad.own))
	stage("repaired it from the good one")
}

// bakTimes are modification times given to files: long ago, to the
// nanosecond, and yet to come.
var bakTimes = []time.Time{
	time.Date(1985, 10, 26, 1, 21, 0, 0, time.UTC),
	time.Date(2001, 9, 9, 1, 46, 40, 123456789, time.UTC),
	time.Date(2040, 2, 29, 12, 0, 0, 500000000, time.UTC),
}

// bakFile is a file as it is written.
type bakFile struct {
	data        []byte
	attrs       apiclient.FileAttrs
	contentType string
	meta        map[string]string // in place of attrs
}

// bakFiles writes files, as their buckets' owners, and keeps what each
// bucket should then hold.
type bakFiles struct {
	t     *testing.T
	ctx   context.Context
	users map[string]*harness.User
	want  map[string]map[string]bakFile
}

func (f *bakFiles) owner(bucket string) *apiclient.ApiClient {
	name, _, _ := strings.Cut(bucket, "--")
	return f.users[name].Client
}

func (f *bakFiles) bucket(name string) {
	f.t.Helper()
	_, short, _ := strings.Cut(name, "--")
	if _, err := f.owner(name).CreateFileBucket(f.ctx, short); err != nil {
		f.t.Fatalf("create %s: %v", name, err)
	}
	f.want[name] = map[string]bakFile{}
}

func (f *bakFiles) deleteBucket(name string) {
	f.t.Helper()
	if err := f.owner(name).DeleteFileBucket(f.ctx, name, true); err != nil {
		f.t.Fatalf("delete %s: %v", name, err)
	}
	delete(f.want, name)
}

func (f *bakFiles) send(c *apiclient.ApiClient, bucket, key string, file bakFile) error {
	var err error
	if file.meta != nil {
		_, err = c.PutFileObjectMeta(f.ctx, bucket, key, bytes.NewReader(file.data), int64(len(file.data)), file.contentType, file.meta)
	} else {
		_, err = c.PutFileObject(f.ctx, bucket, key, bytes.NewReader(file.data), int64(len(file.data)), file.contentType, file.attrs)
	}
	if err != nil {
		return fmt.Errorf("write %s:%q: %w", bucket, key, err)
	}
	return nil
}

func (f *bakFiles) putAs(user, bucket, key string, file bakFile) {
	f.t.Helper()
	if err := f.send(f.users[user].Client, bucket, key, file); err != nil {
		f.t.Fatalf("as %s: %v", user, err)
	}
	if file.attrs.Mode == 0 && file.meta == nil {
		file.attrs.Mode = f.want[bucket][key].attrs.Mode // a write without a mode keeps the file's
	}
	f.want[bucket][key] = file
}

func (f *bakFiles) put(bucket, key string, file bakFile) {
	f.t.Helper()
	owner, _, _ := strings.Cut(bucket, "--")
	f.putAs(owner, bucket, key, file)
}

// putAll writes many files at once.
func (f *bakFiles) putAll(bucket string, files map[string]bakFile) {
	f.t.Helper()
	keys := make([]string, 0, len(files))
	for key, file := range files {
		keys = append(keys, key)
		f.want[bucket][key] = file
	}
	bakParallel(f.t, keys, func(key string) error { return f.send(f.owner(bucket), bucket, key, files[key]) })
}

func (f *bakFiles) delete(bucket, key string) {
	f.t.Helper()
	if err := f.owner(bucket).DeleteFileObject(f.ctx, bucket, key); err != nil {
		f.t.Fatalf("delete %s:%q: %v", bucket, key, err)
	}
	delete(f.want[bucket], key)
}

// check reports where a server's files, leaving out its snapshots, are not
// those written: so the server compared with is itself right.
func (f *bakFiles) check(got bakState) {
	f.t.Helper()
	left := map[string]bool{}
	for at := range got.files {
		if _, key, _ := strings.Cut(at, ":"); !apiclient.InFileSnapshots(key) {
			left[at] = true
		}
	}
	for bucket, files := range f.want {
		if _, ok := got.facts["bucket "+bucket]; !ok {
			f.t.Errorf("there is no bucket %s", bucket)
		}
		for key, want := range files {
			at := bucket + ":" + key
			read, ok := got.files[at]
			if !ok {
				f.t.Errorf("%q was written and is not there", at)
				continue
			}
			delete(left, at)
			if sum := sha256Hex(want.data); read.sha != sum || read.info.SHA256 != sum || read.info.Size != int64(len(want.data)) {
				f.t.Errorf("%q doesn't hold what was written: %+v", at, read)
			}
			meta := want.meta
			if meta == nil {
				meta = map[string]string{}
				if want.attrs.Mode != 0 {
					meta[apiclient.FileModeMeta] = apiclient.FormatFileMode(want.attrs.Mode)
				}
				if !want.attrs.Mtime.IsZero() {
					meta["mtime"] = apiclient.FormatMtime(want.attrs.Mtime)
				}
			}
			for k, v := range meta {
				if read.info.Meta[k] != v {
					f.t.Errorf("%q has %s %q, was written with %q", at, k, read.info.Meta[k], v)
				}
			}
			if want.contentType != "" && read.info.ContentType != want.contentType {
				f.t.Errorf("%q has content type %q, was written with %q", at, read.info.ContentType, want.contentType)
			}
		}
	}
	for at := range left {
		f.t.Errorf("%q was never written, or was deleted, and is there", at)
	}
}

// bakPopulate makes the users' buckets and fills them.
func bakPopulate(f *bakFiles) {
	f.t.Helper()
	for _, name := range []string{
		"alice--docs", "alice--shared", "alice--archive", "alice--gone",
		"bob--docs", "bob--media", "bob--scrap",
		"carol--notes", "carol--private",
		"dave--plans", "dave--docs",
		"erin--work", "erin--empty",
	} {
		f.bucket(name)
	}

	// Names that are hard to carry in a URL, a JSON line or a listing. The
	// two é differ: one character, and a letter and its accent.
	hard := []string{
		"read me.txt", " spaces  around .txt", "r\u00e9sum\u00e9.txt", "re\u0301sume\u0301.txt",
		"日本語/資料 一覧.md", "party 🎉.txt", "100% sure?.txt", "a+b&c=d;e,f.txt", "hash#tag.txt",
		"per%20cent%2Fslash.txt", `quote"s 'n <tags>.txt`, `back\slash.txt`, "colon:at@dollar$.txt",
		"[brackets]{braces}|pipe^~`.txt", ".env", ".config/.hidden/..deep", "line\nbreak.txt", "tab\there.txt",
		"Case.txt", "case.txt", "line\u2028separator.txt", strings.Repeat("long-name/", 90) + "end.txt",
	}
	modes := []os.FileMode{0, 0644, 0755, 0600, 0444, 0777}
	common := bytes.Repeat([]byte("the same in many buckets\n"), 4000) // over 64 KiB, so kept as a file

	// Both alice's and bob's bucket called docs, with the same names and
	// other content, bar the files that are the same everywhere.
	for _, owner := range []string{"alice", "bob"} {
		files := map[string]bakFile{
			"empty.txt":                        {attrs: apiclient.FileAttrs{Mode: 0644}},
			"another empty.txt":                {},
			"empty folder/":                    {attrs: apiclient.FileAttrs{Mode: os.ModeDir | 0750, Mtime: bakTimes[0]}},
			"common.txt":                       {data: common},
			"deep/down/in/a/folder/common.txt": {data: common, attrs: apiclient.FileAttrs{Mode: 0600}},
			"links/readme":                     {data: []byte("../read me.txt"), attrs: apiclient.FileAttrs{Mode: os.ModeSymlink | 0777, Mtime: bakTimes[1]}},
			"links/dangling":                   {data: []byte("/nowhere/at all é"), attrs: apiclient.FileAttrs{Mode: os.ModeSymlink | 0777}},
			"projects/site/index.html":         {data: []byte("<h1>" + owner + "</h1>"), contentType: "text/html; charset=utf-8"},
			"projects/site/build.sh":           {data: []byte("#!/bin/sh\n# " + owner), attrs: apiclient.FileAttrs{Mode: 0755, Mtime: bakTimes[1]}},
			"overwritten.txt":                  {data: []byte("version 1")},
			"doomed.txt":                       {data: []byte("deleted after the first backup, " + owner)},
			"deleted.txt":                      {data: []byte("deleted before any backup")},
			"with metadata.png":                {data: []byte("not really a png"), contentType: "image/png", meta: map[string]string{"mode": "100640", "mtime": "1000000000.250000000", "colour": "dark blue"}},
		}
		for i, name := range hard {
			files[name] = bakFile{data: fmt.Appendf(nil, "%s's file %d", owner, i), attrs: apiclient.FileAttrs{Mode: modes[i%len(modes)]}}
			if i%4 > 0 {
				file := files[name]
				file.attrs.Mtime = bakTimes[i%4-1]
				files[name] = file
			}
		}
		for i := range 20 {
			files[fmt.Sprintf("projects/site/js/app-%02d.js", i)] = bakFile{data: fmt.Appendf(nil, "// %s %d", owner, i), attrs: apiclient.FileAttrs{Mode: 0644, Mtime: bakTimes[1].Add(time.Duration(i) * time.Hour)}}
		}
		f.putAll(owner+"--docs", files)
		f.put(owner+"--docs", "overwritten.txt", bakFile{data: []byte("version 2")})
		f.delete(owner+"--docs", "deleted.txt")
	}

	// Sizes around the 64 KiB at which content is kept as a file and the
	// backup starts a new chunk, and a large file.
	random := rand.NewChaCha8([32]byte{17})
	sizes := map[string]bakFile{}
	for _, size := range []int{1, 65535, 65536, 65537, 131072, 200000, 24 << 20} {
		data := make([]byte, size)
		random.Read(data)
		sizes[fmt.Sprintf("sizes/%d.bin", size)] = bakFile{data: data}
	}
	f.putAll("bob--docs", sizes)

	// More files than one page of a listing, or a batch of a restore, holds.
	archive := map[string]bakFile{}
	for i := range 1050 {
		archive[fmt.Sprintf("2026/%02d/note %04d.txt", i%12+1, i)] = bakFile{data: fmt.Appendf(nil, "note %d", i)}
	}
	f.putAll("alice--archive", archive)

	for i, bucket := range []string{"alice--shared", "alice--gone", "bob--media", "bob--scrap", "carol--notes", "carol--private", "dave--plans", "dave--docs", "erin--work"} {
		files := map[string]bakFile{"common.txt": {data: common, attrs: apiclient.FileAttrs{Mode: modes[i%len(modes)]}}, "empty": {}}
		for n := range 15 {
			files[fmt.Sprintf("folder %d/file-%d.txt", n%3, n)] = bakFile{data: fmt.Appendf(nil, "%s %d", bucket, n), attrs: apiclient.FileAttrs{Mode: modes[n%len(modes)], Mtime: bakTimes[n%3]}}
		}
		f.putAll(bucket, files)
	}
	f.deleteBucket("alice--gone")
}

// bakCheckAccess checks who may read and write each bucket on the first
// server: the restored one is then compared with it. Whoever isn't named
// gets nothing, the owners carol and dave included.
func bakCheckAccess(t *testing.T, state bakState) {
	t.Helper()
	may := map[string]map[string]string{
		"alice--docs":    {"alice": "write", "bob": "read"},
		"alice--shared":  {"alice": "write", "carol": "write", "erin": "write"},
		"alice--archive": {"alice": "write"},
		"alice--late":    {"alice": "write"},
		"bob--docs":      {"bob": "write", "alice": "write"},
		"bob--media":     {"bob": "write", "alice": "read", "erin": "read"},
		"carol--notes":   {"alice": "read", "bob": "read", "carol": "read", "erin": "read", "backups": "read"},
		"carol--private": {},
		"dave--plans":    {"bob": "write"},
		"dave--docs":     {},
		"erin--work":     {"erin": "write"},
		"erin--empty":    {"erin": "write"},
	}
	for bucket, access := range may {
		for _, user := range []string{"alice", "bob", "carol", "dave", "erin", "backups"} {
			fact := state.facts["access of "+user+" to "+bucket]
			read, write := strings.Contains(fact, "read 200"), strings.Contains(fact, "write 412")
			if read != (access[user] != "") || write != (access[user] == "write") {
				t.Errorf("%s has %q to %s, want %q", user, fact, bucket, access[user])
			}
		}
	}
}

// bakState is all a server says of its users, buckets and files.
type bakState struct {
	facts map[string]string  // what it is about to what is said of it
	files map[string]bakRead // by bucket:key
}

// bakRead is a file as listed and as read.
type bakRead struct {
	info   apiclient.FileObjectInfo
	sha    string // of the content read
	target string // of a link
	failed string // why it couldn't be read
}

func (r bakRead) String() string {
	info, _ := json.Marshal(r.info)
	return fmt.Sprintf("read sha256=%s target=%q failed=%q, listed %s", r.sha, r.target, r.failed, info)
}

// bakSame reports everything that differs between two servers, by name.
func bakSame(t *testing.T, what string, want, got bakState) {
	t.Helper()
	a, b := map[string]string{}, map[string]string{}
	for i, state := range []bakState{want, got} {
		into := []map[string]string{a, b}[i]
		for name, fact := range state.facts {
			into[name] = fact
		}
		for at, file := range state.files {
			into["file "+strconv.Quote(at)] = file.String()
		}
	}
	bakDiff(t, what, a, b)
}

func bakDiff(t *testing.T, what string, want, got map[string]string) {
	t.Helper()
	var diffs []string
	for name, fact := range want {
		if other, ok := got[name]; !ok {
			diffs = append(diffs, fmt.Sprintf("missing: %s: %s", name, fact))
		} else if other != fact {
			diffs = append(diffs, fmt.Sprintf("differs: %s:\n      was %s\n      now %s", name, fact, other))
		}
	}
	for name, fact := range got {
		if _, ok := want[name]; !ok {
			diffs = append(diffs, fmt.Sprintf("extra: %s: %s", name, fact))
		}
	}
	if len(diffs) == 0 {
		return
	}
	sort.Strings(diffs)
	n := len(diffs)
	if n > 40 {
		diffs = append(diffs[:40], fmt.Sprintf("and %d more", n-40))
	}
	t.Errorf("%s has %d differences:\n    %s", what, n, strings.Join(diffs, "\n    "))
}

// bakSameFiles checks the files below prefix that knot admin file restore
// put back against those backed up. They are new files, so they have their
// own times of change; content, type, modification time, mode and other
// metadata, and link target come from the backup. Snapshots are not put back.
func bakSameFiles(t *testing.T, what, bucket, prefix string, backed bakState, got map[string]bakRead) {
	t.Helper()
	kept := func(r bakRead) string {
		mtime := r.info.ModifiedAt
		if at, ok := apiclient.ParseMtime(r.info.Meta["mtime"]); ok {
			mtime = at
		}
		meta := maps.Clone(r.info.Meta)
		delete(meta, "mtime") // in modified, as a file without one is given it
		return fmt.Sprintf("sha256=%s size=%d type=%q modified=%s metadata=%q target=%q failed=%q",
			r.sha, r.info.Size, r.info.ContentType, apiclient.FormatMtime(mtime), meta, r.target, r.failed)
	}
	a, b := map[string]string{}, map[string]string{}
	for at, file := range backed.files {
		if in, key, _ := strings.Cut(at, ":"); in == bucket && strings.HasPrefix(key, prefix) && !apiclient.InFileSnapshots(key) {
			a[strconv.Quote(key)] = kept(file)
		}
	}
	for key, file := range got {
		if strings.HasPrefix(key, prefix) && (prefix == "" || !apiclient.InFileSnapshots(key)) {
			b[strconv.Quote(key)] = kept(file)
		}
	}
	if len(a) == 0 {
		t.Errorf("%s: the backup has no files to compare", what)
	}
	bakDiff(t, what, a, b)
}

// bakCapture reads everything a server says of its users, groups, roles,
// buckets, shares, schedules, snapshots and files, and every file in full:
// as an administrator, with each user's own view beside it, all with the
// API tokens given. Roles in skip, the server's own, are left out.
func bakCapture(t *testing.T, s *harness.Server, adminToken string, users map[string]*harness.User, skip map[string]bool) bakState {
	t.Helper()
	ctx, cancel := testCtx(120)
	defer cancel()
	admin := harness.NewClient(s, adminToken)
	state := bakState{facts: map[string]string{}, files: map[string]bakRead{}}
	var mu sync.Mutex
	say := func(name string, fact any) {
		text, ok := fact.(string)
		if !ok {
			data, err := json.Marshal(fact)
			if err != nil {
				panic(err)
			}
			text = string(data)
		}
		mu.Lock()
		defer mu.Unlock()
		if _, ok := state.facts[name]; ok {
			t.Errorf("the server says twice: %s", name)
		}
		state.facts[name] = text
	}

	list, err := admin.GetUsers(ctx, "", "")
	if err != nil {
		t.Fatalf("list users: %v", err)
	}
	for _, u := range list.Users {
		u.LastLoginAt = nil
		slices.Sort(u.Roles)
		slices.Sort(u.Groups)
		say("user "+u.Username, u)
	}
	groups, _, err := admin.GetGroups(ctx)
	if err != nil {
		t.Fatalf("list groups: %v", err)
	}
	for _, g := range groups.Groups {
		say("group "+g.Name, g)
	}
	roles, _, err := admin.GetRoles(ctx)
	if err != nil {
		t.Fatalf("list roles: %v", err)
	}
	for _, r := range roles.Roles {
		if skip[r.Id] {
			continue
		}
		detail, _, err := admin.GetRole(ctx, r.Id)
		if err != nil {
			t.Fatalf("get role %s: %v", r.Name, err)
		}
		slices.Sort(detail.Permissions)
		say("role "+r.Name, detail)
	}

	all, err := admin.GetFileBuckets(ctx, true)
	if err != nil {
		t.Fatalf("list buckets: %v", err)
	}
	clients := map[string]*apiclient.ApiClient{}
	for name, u := range users {
		clients[name] = harness.NewClient(s, u.Token)
	}
	sortGrants := func(b *apiclient.FileBucketInfo) {
		sort.Slice(b.Grants, func(i, j int) bool {
			return b.Grants[i].Type+b.Grants[i].Id < b.Grants[j].Type+b.Grants[j].Id
		})
	}

	// Each user's own view: the buckets listed for them, their usage and
	// quota, and what comes of reading and writing in every bucket. The
	// write asks for a version no file has: it is refused with a 412 once
	// the user is found to be allowed it, and changes nothing.
	owns := map[string]bool{}
	bakParallel(t, bakKeys(users), func(name string) error {
		client := clients[name]
		seen, err := client.GetFileBuckets(ctx, false)
		if err != nil {
			say("buckets of "+name, fmt.Sprintf("refused: %d", apiclient.StatusCode(err)))
		} else {
			for _, b := range seen.Buckets {
				sortGrants(&b)
				say("bucket "+b.Name+" as "+name+" sees it", b)
				if b.Access == "owner" && b.OwnerName == name {
					mu.Lock()
					owns[b.Name] = true
					mu.Unlock()
				}
			}
		}
		if usage, err := client.GetFileUsage(ctx); err != nil {
			say("usage of "+name, fmt.Sprintf("refused: %d", apiclient.StatusCode(err)))
		} else {
			say("usage of "+name, usage)
		}
		for _, b := range all.Buckets {
			resp, err := rawGet(s.BaseURL+"/api/files/list/"+url.PathEscape(b.Name)+"?limit=1", users[name].Token)
			if err != nil {
				return err
			}
			resp.Body.Close()
			_, err = client.PutFileObjectIfMatch(ctx, b.Name, "not to be written", strings.NewReader(""), 0, "", apiclient.FileAttrs{}, "no-such-version")
			if err == nil {
				return fmt.Errorf("%s wrote to %s over a version that isn't there", name, b.Name)
			}
			say("access of "+name+" to "+b.Name, fmt.Sprintf("read %d, write %d", resp.StatusCode, apiclient.StatusCode(err)))
		}
		return nil
	})

	type place struct {
		client *apiclient.ApiClient
		bucket string
		info   apiclient.FileObjectInfo
	}
	var places []place
	for _, b := range all.Buckets {
		sortGrants(&b)
		say("bucket "+b.Name, b)

		// Its schedules, but for when they next run, which the clock moves.
		var schedules apiclient.FileSnapshotScheduleList
		bakCall(t, s, http.MethodGet, "/api/files/snapshot-schedules/"+b.Name, adminToken, nil, &schedules)
		for _, c := range schedules.Schedules {
			c.NextRun = time.Time{}
			say(fmt.Sprintf("schedule of %s:%s", b.Name, c.Path), c)
		}
		snapshots, err := admin.ListFileSnapshots(ctx, b.Name, "", "", 0)
		if err != nil {
			t.Fatalf("list the snapshots of %s: %v", b.Name, err)
		}
		for _, i := range snapshots.Snapshots {
			say(fmt.Sprintf("snapshot %s:%s", b.Name, i.Id), i)
		}

		// Its files, as its owner where the owner can.
		client := admin
		if owns[b.Name] {
			client = clients[b.OwnerName]
		}
		for _, info := range bakList(t, client, b.Name) {
			places = append(places, place{client, b.Name, info})
		}
	}
	bakParallel(t, places, func(p place) error {
		read := bakReadFile(ctx, p.client, p.bucket, p.info)
		mu.Lock()
		defer mu.Unlock()
		at := p.bucket + ":" + p.info.Key
		if _, ok := state.files[at]; ok {
			return fmt.Errorf("%q is listed twice", at)
		}
		state.files[at] = read
		return nil
	})
	return state
}

// bakReadBucket lists a bucket and reads every file of it, by key.
func bakReadBucket(t *testing.T, client *apiclient.ApiClient, bucket string) map[string]bakRead {
	t.Helper()
	ctx, cancel := testCtx(120)
	defer cancel()
	out := map[string]bakRead{}
	var mu sync.Mutex
	bakParallel(t, bakList(t, client, bucket), func(info apiclient.FileObjectInfo) error {
		read := bakReadFile(ctx, client, bucket, info)
		mu.Lock()
		defer mu.Unlock()
		out[info.Key] = read
		return nil
	})
	return out
}

// bakList lists all of a bucket's files, a page at a time.
func bakList(t *testing.T, client *apiclient.ApiClient, bucket string) []apiclient.FileObjectInfo {
	t.Helper()
	ctx, cancel := testCtx(60)
	defer cancel()
	var out []apiclient.FileObjectInfo
	for after := ""; ; {
		page, err := client.ListFileObjects(ctx, bucket, "", "", after, 0)
		if err != nil {
			t.Fatalf("list %s: %v", bucket, err)
		}
		out = append(out, page.Objects...)
		if !page.IsTruncated {
			return out
		}
		after = page.Next
	}
}

func bakReadFile(ctx context.Context, client *apiclient.ApiClient, bucket string, info apiclient.FileObjectInfo) bakRead {
	read := bakRead{info: info}
	resp, err := client.GetFileObject(ctx, bucket, info.Key)
	if err != nil {
		read.failed = err.Error()
		return read
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		read.failed = err.Error()
		return read
	}
	read.sha = sha256Hex(data)
	if mode, ok := apiclient.ParseFileMode(info.Meta); ok && mode&os.ModeSymlink != 0 {
		read.target = string(data)
	}
	return read
}

// bakParallel calls fn with each item, several at a time, and fails the test
// with the errors.
func bakParallel[T any](t *testing.T, items []T, fn func(T) error) {
	t.Helper()
	errs := make([]error, len(items))
	next := make(chan int)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for i := range next {
				errs[i] = fn(items[i])
			}
		})
	}
	for i := range items {
		next <- i
	}
	close(next)
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

func bakKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// bakCall makes an API request that apiclient has no function for.
func bakCall(t *testing.T, s *harness.Server, method, path, token string, body, into any) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(method, s.BaseURL+path, bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reply := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s %s: status %d: %s", method, path, resp.StatusCode, reply)
	}
	if into != nil {
		if err := json.Unmarshal([]byte(reply), into); err != nil {
			t.Fatalf("%s %s: %v: %s", method, path, err, reply)
		}
	}
}

func bakSchedule(t *testing.T, s *harness.Server, as *harness.User, bucket, path, every string, keep int) {
	t.Helper()
	bakCall(t, s, http.MethodPut, "/api/files/snapshot-schedules/"+bucket, as.Token, &apiclient.FileSnapshotScheduleRequest{Path: path, Every: every, Keep: keep}, nil)
}

// bakUpdateUser changes a user as an administrator does, sending back all
// the rest as it is.
func bakUpdateUser(t *testing.T, ctx context.Context, admin, user *harness.User, change func(*apiclient.UpdateUserRequest)) {
	t.Helper()
	u, err := admin.Client.GetUser(ctx, user.Id)
	if err != nil {
		t.Fatalf("get %s: %v", user.Username, err)
	}
	req := &apiclient.UpdateUserRequest{
		Username: u.Username, Email: u.Email, Roles: u.Roles, Groups: u.Groups, Active: u.Active, MaxSpaces: u.MaxSpaces,
		ComputeUnits: u.ComputeUnits, StorageUnits: u.StorageUnits, MaxTunnels: u.MaxTunnels, FileStorageMB: u.FileStorageMB, MaxBuckets: u.MaxBuckets,
		SSHPublicKey: u.SSHPublicKey, GitHubUsername: u.GitHubUsername, PreferredShell: u.PreferredShell, Timezone: u.Timezone, TOTPSecret: u.TOTPSecret,
	}
	change(req)
	if err := admin.Client.UpdateUser(ctx, user.Id, req); err != nil {
		t.Fatalf("update %s: %v", user.Username, err)
	}
}

// bakRoleIds are the roles a server has.
func bakRoleIds(admin *harness.User) (map[string]bool, error) {
	ctx, cancel := testCtx(30)
	defer cancel()
	list, _, err := admin.Client.GetRoles(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, r := range list.Roles {
		if !model.IsBuiltinRole(r.Id) {
			out[r.Id] = true
		}
	}
	return out, nil
}

// bakContentNames are the names of the content files in a backup folder.
func bakContentNames(t *testing.T, dir string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	err := filepath.WalkDir(filepath.Join(dir, "content"), func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out[d.Name()] = true
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
