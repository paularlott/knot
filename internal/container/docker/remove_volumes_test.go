package docker

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/paularlott/knot/internal/util/rest"
)

// containerRemove asks the runtime to remove the container with v=true and
// nothing else: the API removes only the container's anonymous volumes with
// it, never a named volume, and knot sends no volume removal of its own.
func TestContainerRemoveAnonymousVolumesOnly(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "knot-rm")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := dir + "/d.sock"
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.Listener = ln
	srv.Start()
	defer srv.Close()

	hc, err := rest.NewUnixSocketClient("unix://" + sock)
	if err != nil {
		t.Fatal(err)
	}
	c := &DockerClient{httpClient: hc}
	if err := c.containerRemove(context.Background(), "abc123"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0] != "DELETE /v1.41/containers/abc123?v=true" {
		t.Fatalf("requests: %v", seen)
	}
	for _, s := range seen {
		if strings.Contains(s, "/volumes") || strings.Contains(s, "force=") {
			t.Fatalf("unexpected request %q", s)
		}
	}
}
