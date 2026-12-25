package commands_admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/backupfile"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/filestore"
)

// restoreServer is a server to restore files and content into, over HTTP/2
// or 1.1, with alice's bucket docs. It counts the contents sent to it.
func restoreServer(t *testing.T, http2 bool) (*apiclient.ApiClient, *filestore.Store, *atomic.Int32) {
	t.Helper()
	store, err := filestore.Open(filestore.Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	filestore.SetInstance(store)
	model.SetRoleCache(nil)
	user := &model.User{Id: "u1", Username: "alice", Active: true, Roles: []string{model.RoleAdminUUID}}
	p, _ := filestore.PrincipalFor(user)
	if _, err := store.CreateBucket(p, "alice--docs"); err != nil {
		t.Fatal(err)
	}
	sent := &atomic.Int32{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/restore/content/missing", api.HandleRestoreContentMissing)
	mux.HandleFunc("PUT /api/restore/content/{sha}", func(w http.ResponseWriter, r *http.Request) {
		sent.Add(1)
		api.HandleRestoreContent(w, r)
	})
	mux.HandleFunc("PUT /api/files/objects/{bucket}/{key...}", api.HandlePutFileObject)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(build.VersionHeader, build.Version)
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), "user", user)))
	}))
	if srv.EnableHTTP2 = http2; http2 {
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(func() {
		srv.Close()
		filestore.SetInstance(nil)
		store.Close()
	})
	client, err := apiclient.NewClient(srv.URL, "tk_test", true)
	if err != nil {
		t.Fatal(err)
	}
	return client, store, sent
}

// contentIn puts content in a backup folder and returns its checksum and
// where it is kept.
func contentIn(t *testing.T, dir, key, data string) (sha, path string) {
	t.Helper()
	sum := sha256.Sum256([]byte(data))
	sha = hex.EncodeToString(sum[:])
	content, err := backupfile.NewContent(dir, key, key != "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := content.Download(sha, func(int64) (io.ReadCloser, bool, error) {
		return io.NopCloser(strings.NewReader(data)), false, nil
	}); err != nil {
		t.Fatal(err)
	}
	return sha, backupfile.ContentPath(dir, content.Name(sha))
}

func damage(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/2] ^= 1
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

// What is wrong with the backup's own files stays wrong: it isn't retried.
func TestBackupFileErrorsNotRetried(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	tries := func(fn func() error) (n int, err error) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		retry(ctx, func() error {
			if n++; n == 1 {
				err = fn()
			} else {
				cancel() // twice is enough to tell
			}
			return err
		})
		return n, err
	}
	for _, http2 := range []bool{false, true} {
		client, _, _ := restoreServer(t, http2)
		for _, key := range []string{"", key} {
			t.Run(fmt.Sprintf("http2=%v encrypted=%v", http2, key != ""), func(t *testing.T) {
				dir := t.TempDir()
				content, _ := backupfile.NewContent(dir, key, key != "")
				// Large enough to be damaged once some of it is sent.
				bad, badPath := contentIn(t, dir, key, strings.Repeat("damaged content ", 100000))
				damage(t, badPath)
				gone, gonePath := contentIn(t, dir, key, "missing")
				os.Remove(gonePath)
				folder, folderPath := contentIn(t, dir, key, "can't be read")
				os.Remove(folderPath)
				os.Mkdir(folderPath, 0700)
				for sha, want := range map[string]string{bad: contentDamaged, gone: contentMissing, folder: ""} {
					n, err := tries(func() error { return uploadContentOnce(context.Background(), client, content, sha) })
					if err == nil || n != 1 {
						t.Errorf("%s: tried %d times: %v", want, n, err)
					} else if got := contentFailure(err); want != "" && got != want {
						t.Errorf("reported as %q, want %q", got, want)
					}
				}
			})
		}

		// A record file that isn't one, is cut short of its key, or is gone.
		dir := backupWith(t, key, "a.txt")
		for kind, spoil := range map[string]func(path string){
			"file-buckets": func(path string) { os.WriteFile(path, []byte("not a record file\n"), 0600) },
			"file-objects": func(path string) {
				data, _ := os.ReadFile(path)
				os.WriteFile(path, append(data[:len(data)-30], '\n'), 0600)
			},
			"users": func(string) {},
		} {
			spoil(backupfile.RecordPath(dir, kind))
			if n, err := tries(func() error { _, _, err := restoreKind(context.Background(), client, dir, kind, key); return err }); err == nil || n != 1 {
				t.Errorf("spoilt %s: tried %d times: %v", kind, n, err)
			}
		}
	}
	for _, err := range []error{errors.New("connection reset by peer"), io.ErrUnexpectedEOF, &apiclient.HTTPError{StatusCode: 503}} {
		if !retryable(err) {
			t.Errorf("%v is not retried", err)
		}
	}
}

// The restore names the files whose content it can't restore, saying apart
// what is missing and what is damaged, and restores the rest.
func TestRestoreContentReport(t *testing.T) {
	for _, key := range []string{"", "0123456789abcdef0123456789abcdef"} {
		client, _, sent := restoreServer(t, false)
		dir := t.TempDir()
		good, _ := contentIn(t, dir, key, "good")
		bad, badPath := contentIn(t, dir, key, "damaged")
		damage(t, badPath)
		gone, gonePath := contentIn(t, dir, key, "missing")
		os.Remove(gonePath)

		b, err := backupfile.Create(dir, "file-buckets", key)
		if err != nil {
			t.Fatal(err)
		}
		b.Add([]byte(`{"id":"` + testBucket + `","name":"alice--docs"}`))
		b.Close()
		o, _ := backupfile.Create(dir, "file-objects", key)
		add := func(name, sha string) {
			line, _ := json.Marshal(backupObject{BucketId: testBucket, Key: name, SHA256: sha})
			o.Add(line)
		}
		add("good.txt", good)
		add("dir/bad.txt", bad)
		for i := range 5 {
			add(fmt.Sprintf("shared %d.txt", i), gone)
		}
		o.Close()
		if err := backupfile.WriteManifest(dir, &backupfile.Manifest{Encrypted: key != "", ContentEncrypted: key != "", Content: true}); err != nil {
			t.Fatal(err)
		}

		c := restoreContent(context.Background(), client, dir, key)
		if c.uploaded != 1 || c.held != 0 || c.failures() != ", 1 missing from the backup, 1 damaged in the backup" {
			t.Errorf("%d uploaded, %d held%s", c.uploaded, c.held, c.failures())
		}
		want := []string{
			"alice--docs:dir/bad.txt: damaged in the backup",
			"alice--docs:shared 0.txt, alice--docs:shared 1.txt, alice--docs:shared 2.txt and 2 more: missing from the backup",
		}
		if got := c.report(dir, key); !slices.Equal(got, want) {
			t.Errorf("reported %q, want %q", got, want)
		}
		if n := sent.Load(); n > 2 {
			t.Errorf("content was sent %d times", n)
		}
	}
}

// A file restored from a backup has its metadata back, a folder's marker the
// folder's mode. An inode number isn't restored, and metadata that can't be
// sent doesn't keep the file from being.
func TestRestoreFileMetadata(t *testing.T) {
	client, store, _ := restoreServer(t, false)
	dir := t.TempDir()
	sha, _ := contentIn(t, dir, "", "hello")
	content, _ := backupfile.NewContent(dir, "", false)
	p := &filestore.Principal{UserId: "u1", Username: "alice", IsAdmin: true}
	for _, tc := range []struct {
		key        string
		meta, want map[string]string
		left       []string
	}{
		{"file.txt",
			map[string]string{"mode": "100750", "mtime": "1000000000.250000000", "uid": "501", "colour": "dark blue é", "nfs-ino": "1f"},
			map[string]string{"mode": "100750", "mtime": "1000000000.250000000", "uid": "501", "colour": "dark blue é"}, nil},
		{"folder/",
			map[string]string{"mode": "40700", "mtime": "1000000000.000000000"},
			map[string]string{"mode": "40700", "mtime": "1000000000.000000000"}, nil},
		{"old mode.sh", // decimal, as before 0.42, for fsck --repair to rewrite
			map[string]string{"mode": "33261", "mtime": "1000000000.000000000"},
			map[string]string{"mode": "33261", "mtime": "1000000000.000000000"}, nil},
		{"unsendable.txt",
			map[string]string{"mode": "100644", "mtime": "1000000000.000000000", "note": "two\nlines", "a key": "x"},
			map[string]string{"mode": "100644", "mtime": "1000000000.000000000"}, []string{`"a key"`, `"note"`}},
	} {
		o := &backupObject{Key: tc.key, Size: 5, SHA256: sha, Meta: tc.meta}
		if _, left := o.restoreMeta(); !slices.Equal(left, tc.left) {
			t.Errorf("%s: left out %v, want %v", tc.key, left, tc.left)
		}
		for _, overwrite := range []bool{false, true} {
			if outcome, err := restoreFile(context.Background(), client, content, "alice--docs", tc.key, o, overwrite); outcome != "restored" {
				t.Errorf("%s: %s: %v", tc.key, outcome, err)
			}
			got, err := store.HeadObject(p, "alice--docs", tc.key)
			if err != nil {
				t.Errorf("%s: %v", tc.key, err)
			} else if fmt.Sprint(got.Meta) != fmt.Sprint(tc.want) {
				t.Errorf("%s has metadata %v, want %v", tc.key, got.Meta, tc.want)
			}
		}
		if outcome, _ := restoreFile(context.Background(), client, content, "alice--docs", tc.key, o, false); outcome != "exists" {
			t.Errorf("%s: a restore over the file without overwrite: %s", tc.key, outcome)
		}
	}
}
