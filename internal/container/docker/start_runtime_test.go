package docker

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util/rest"
)

func TestSpaceRuntimeStateAndStart(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "knot-st")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", dir+"/d.sock")
	if err != nil {
		t.Fatal(err)
	}
	var body string
	var code int
	var seen string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Method + " " + r.URL.RequestURI()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if body != "" {
			w.Write([]byte(body))
		}
	}))
	srv.Listener = ln
	srv.Start()
	defer srv.Close()
	hc, err := rest.NewUnixSocketClient("unix://" + dir + "/d.sock")
	if err != nil {
		t.Fatal(err)
	}
	c := &DockerClient{httpClient: hc}
	space := &model.Space{ContainerId: "abc"}

	for _, tc := range []struct {
		code  int
		body  string
		want  container.RuntimeState
		fails bool
	}{
		{200, `{"State":{"Running":true,"Status":"running"}}`, container.RuntimeRunning, false},
		{200, `{"State":{"Running":true,"Status":"restarting"}}`, container.RuntimeOther, false},
		{200, `{"State":{"Running":false,"Status":"paused"}}`, container.RuntimeOther, false},
		{200, `{"State":{"Running":false,"Status":"removing"}}`, container.RuntimeOther, false},
		{200, `{"State":{"Running":false,"Status":"exited"}}`, container.RuntimeStopped, false},
		{200, `{"State":{"Running":false,"Status":"created"}}`, container.RuntimeStopped, false},
		{404, `{"message":"no such container"}`, container.RuntimeMissing, false},
		{500, `{"message":"starting up"}`, container.RuntimeOther, true},
		{200, `{}`, container.RuntimeOther, true},
	} {
		code, body = tc.code, tc.body
		got, err := c.SpaceRuntimeState(context.Background(), space)
		if got != tc.want || (err != nil) != tc.fails {
			t.Errorf("%d %s: %v, %v", tc.code, tc.body, got, err)
		}
	}

	body = ""
	for status, fails := range map[int]bool{204: false, 304: false, 404: true, 500: true} {
		code = status
		if err := c.StartSpaceRuntime(context.Background(), space, nil); (err != nil) != fails {
			t.Errorf("start answered %d: %v", status, err)
		}
	}
	if seen != "POST /v1.41/containers/abc/start" {
		t.Errorf("request %q", seen)
	}
}
