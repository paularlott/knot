package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/filestore"
)

// downServer is a cluster of one other server, which can't be reached.
type downServer struct{}

var errDown = errors.New("dial tcp 10.0.0.2:3000: connect: connection refused")

func (downServer) BroadcastFiles([]*filestore.Bucket, []*filestore.Object) {}
func (downServer) FileNodes() []string                                     { return []string{"other"} }
func (downServer) SameZone(string) bool                                    { return true }
func (downServer) ZoneOf(string) string                                    { return "" }
func (downServer) OpenContent(context.Context, string, string, int64) (io.ReadCloser, error) {
	return nil, errDown
}
func (downServer) OpenContentBatch(context.Context, string, []string) (io.ReadCloser, error) {
	return nil, errDown
}

// A file whose content only a server that is down has is unavailable for now, and
// the answer doesn't say how that server failed.
func TestFileOnServerThatIsDown(t *testing.T) {
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	t.Cleanup(func() { config.SetServerConfig(prev) })
	model.SetRoleCache(nil)
	store, err := filestore.Open(filestore.Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	filestore.SetInstance(store)
	t.Cleanup(func() {
		filestore.SetInstance(nil)
		store.Close()
	})
	store.SetReplicator(downServer{})

	admin := &model.User{Id: "admin-1", Username: "admin", Active: true, Roles: []string{model.RoleAdminUUID}}
	b, err := store.CreateBucket(&filestore.Principal{UserId: admin.Id, Username: admin.Username, CanOwn: true}, "admin--docs")
	if err != nil {
		t.Fatal(err)
	}
	store.Merge(nil, []*filestore.Object{{BucketId: b.Id, Key: "f", Size: 3, SHA256: strings.Repeat("ab", 32), ETag: "e", ModifiedAt: time.Now(), SourceNode: "other", UpdatedAt: hlc.Now()}})

	req := filesRequest("GET", "/api/files/objects/docs/f", "", admin)
	req.SetPathValue("bucket", "docs")
	req.SetPathValue("key", "f")
	rr := httptest.NewRecorder()
	HandleGetFileObject(rr, req)
	if rr.Code != http.StatusServiceUnavailable || strings.Contains(rr.Body.String(), "refused") {
		t.Errorf("get: %d %s", rr.Code, rr.Body.String())
	}
}
