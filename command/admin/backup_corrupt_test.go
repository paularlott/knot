package commands_admin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/backupfile"
	"github.com/paularlott/knot/internal/filestore"
)

// otherServer is a cluster of one other server, holding content.
type otherServer map[string]string

func (otherServer) BroadcastFiles([]*filestore.Bucket, []*filestore.Object) {}
func (otherServer) FileNodes() []string                                     { return []string{"other"} }
func (otherServer) SameZone(string) bool                                    { return true }
func (otherServer) ZoneOf(string) string                                    { return "" }
func (o otherServer) OpenContent(_ context.Context, _, sha string, offset int64) (io.ReadCloser, error) {
	c, ok := o[sha]
	if !ok {
		return nil, errors.New("not held")
	}
	return io.NopCloser(strings.NewReader(c[offset:])), nil
}
func (otherServer) OpenContentBatch(context.Context, string, []string) (io.ReadCloser, error) {
	return nil, errors.New("not here")
}

// A copy that is corrupt on the server, which no check has found, never gets
// into a backup: a good one comes from another server if there is one, else
// the backup says which files it lacks, and keeps the good copy it may have.
func TestBackupOfCorruptContent(t *testing.T) {
	for _, key := range []string{"", "0123456789abcdef0123456789abcdef"} {
		dir, storeDir := t.TempDir(), t.TempDir()
		store, err := filestore.Open(filestore.Config{Dir: storeDir, NodeId: "me"})
		if err != nil {
			t.Fatal(err)
		}
		filestore.SetInstance(store)
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/backup/content/{sha}", api.HandleBackupContent)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(build.VersionHeader, build.Version)
			mux.ServeHTTP(w, r)
		}))
		client, err := apiclient.NewClient(srv.URL, "tk_test", true)
		if err != nil {
			t.Fatal(err)
		}

		p := &filestore.Principal{UserId: "alice", Username: "alice", CanOwn: true}
		if _, err := store.CreateBucket(p, "docs"); err != nil {
			t.Fatal(err)
		}
		good := strings.Repeat("good content ", 10000)
		sum := sha256.Sum256([]byte(good))
		sha := hex.EncodeToString(sum[:])
		bad := "X" + good[1:]
		os.MkdirAll(stagingDir(dir), 0700)
		b, err := backupfile.Create(stagingDir(dir), "file-buckets", key)
		if err != nil {
			t.Fatal(err)
		}
		o, _ := backupfile.Create(stagingDir(dir), "file-objects", key)
		for _, name := range []string{"a.txt", "b.txt"} {
			obj, err := store.PutObject(p, "docs", name, strings.NewReader(good), filestore.PutOptions{Size: int64(len(good))})
			if err != nil {
				t.Fatal(err)
			}
			line, _ := json.Marshal(obj)
			o.Add(line)
			if name == "a.txt" {
				line, _ = json.Marshal(map[string]string{"id": obj.BucketId, "name": "alice--docs"})
				b.Add(line)
			}
		}
		b.Close()
		o.Close()
		blob := filepath.Join(storeDir, "blobs", sha[:2], sha[2:4], sha)
		if err := os.WriteFile(blob, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		content, err := backupfile.NewContent(dir, key, key != "")
		if err != nil {
			t.Fatal(err)
		}

		// Nowhere to get a good one.
		copied, _, _, problems := backupContent(context.Background(), client, dir, key)
		said := strings.Join(problems, "\n")
		if copied != 0 || len(problems) != 2 || !strings.Contains(said, "alice--docs:a.txt: content does not match its checksum") || !strings.Contains(said, "alice--docs:b.txt: ") {
			t.Errorf("copied %d, problems %v", copied, problems)
		}
		if content.Has(sha) {
			t.Error("a corrupt copy was stored")
		}
		if data, _ := os.ReadFile(blob); string(data) != bad {
			t.Error("the server's copy was touched")
		}

		// Another server has one.
		store.SetReplicator(otherServer{sha: good})
		os.WriteFile(blob, []byte(bad), 0600)
		copied, _, _, problems = backupContent(context.Background(), client, dir, key)
		if copied != 1 || len(problems) != 0 {
			t.Errorf("with a good copy to be had: copied %d, problems %v", copied, problems)
		}
		stored := func() string {
			f, _, err := content.Open(sha)
			if err != nil {
				return err.Error()
			}
			defer f.Close()
			var buf bytes.Buffer
			buf.ReadFrom(f)
			return buf.String()
		}
		if stored() != good {
			t.Error("the backup does not hold the good copy")
		}

		// The server's copy goes bad again: the backup's stays as it is, even
		// asked for again.
		os.WriteFile(blob, []byte(bad), 0600)
		store.SetReplicator(nil)
		if _, held, _, problems := backupContent(context.Background(), client, dir, key); held != 1 || len(problems) != 0 {
			t.Errorf("held %d, problems %v", held, problems)
		}
		if _, err := copyContent(context.Background(), client, content, sha); err == nil {
			t.Error("a corrupt copy was taken")
		}
		if stored() != good {
			t.Error("the backup's good copy was replaced")
		}
		srv.Close()
		filestore.SetInstance(nil)
		store.Close()
	}
}
