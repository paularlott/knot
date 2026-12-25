package docker

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/util/rest"
)

// emptyAsRoot runs knot's program, and nothing of the image, in a container with
// the folder alone, without what is mounted in it, no network and no more rights
// than it needs. It never pulls, and leaves no container behind.
func TestEmptyAsRoot(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "knot-empty")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", dir+"/d.sock")
	if err != nil {
		t.Fatal(err)
	}
	var images []string
	var exists bool
	var asked []string
	var body map[string]any
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v1.41")
		asked = append(asked, r.Method+" "+path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case path == "/images/json":
			list := []map[string]string{}
			for _, image := range images {
				list = append(list, map[string]string{"Id": image})
			}
			json.NewEncoder(w).Encode(list)
		case r.Method == "DELETE":
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			exists = false
			w.WriteHeader(http.StatusNoContent)
		case path == "/containers/create":
			body = nil
			json.NewDecoder(r.Body).Decode(&body)
			if body["Image"] == "bad" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			exists = true
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"Id":"c1"}`))
		case strings.HasSuffix(path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Write([]byte(`{"State":{"Running":false}}`))
		}
	}))
	srv.Listener = ln
	srv.Start()
	defer srv.Close()
	hc, err := rest.NewUnixSocketClient("unix://" + dir + "/d.sock")
	if err != nil {
		t.Fatal(err)
	}
	c := &DockerClient{httpClient: hc, Logger: log.WithGroup("docker")}
	run := func() error {
		asked = nil
		return c.emptyAsRoot(&model.Space{Id: "s1"})("/data/p", "/usr/bin/knot", []string{"arg", "1:2"})
	}

	if err := run(); err == nil || errors.Is(err, container.ErrNoRuntime) {
		t.Errorf("with no image: %v", err)
	}

	images, exists = []string{"bad", "good"}, true // one left by a knot that was stopped
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Error("the container is left")
	}
	if first, create := slices.Index(asked, "DELETE /containers/knot-delete-s1"), slices.Index(asked, "POST /containers/create"); first < 0 || first > create {
		t.Errorf("asked %v, want the old container removed first", asked)
	}
	if slices.Contains(asked, "POST /images/create") {
		t.Error("an image was pulled")
	}
	got, _ := json.Marshal(body)
	const want = `{"Cmd":["arg","1:2"],"Entrypoint":["/.knot-empty/knot"],"Healthcheck":{"Test":["NONE"]},"HostConfig":{"AutoRemove":true,"CapAdd":["DAC_OVERRIDE","FOWNER"],"CapDrop":["ALL"],"Mounts":[{"BindOptions":{"NonRecursive":true},"Source":"/data/p","Target":"/.knot-empty/folder","Type":"bind"},{"ReadOnly":true,"Source":"/usr/bin/knot","Target":"/.knot-empty/knot","Type":"bind"}],"NetworkMode":"none","ReadonlyRootfs":true,"RestartPolicy":{"Name":""}},"Hostname":"","Image":"good","User":"0:0","WorkingDir":"/"}`
	if string(got) != want {
		t.Errorf("created\n%s, want\n%s", got, want)
	}

	srv.Close()
	if err := run(); !errors.Is(err, container.ErrNoRuntime) {
		t.Errorf("with no runtime: %v", err)
	}
}
