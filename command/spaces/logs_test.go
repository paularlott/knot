package command_spaces

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/paularlott/cli"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/internal/util/rest"
	"github.com/paularlott/knot/internal/util/validate"
)

const logsTestSpaceId = "0b9e5f2a-3c4d-4e5f-8a6b-7c8d9e0f1a2b"

// fakeLogsServer lists one space and serves its log stream only by ID, as
// the server does, recording the stream paths asked for.
func fakeLogsServer(t *testing.T) (*httptest.Server, func() []string) {
	var mu sync.Mutex
	var streams []string
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(build.VersionHeader, build.Version)
		switch {
		case r.URL.Path == "/api/spaces":
			rest.WriteResponse(http.StatusOK, w, r, apiclient.SpaceInfoList{
				Count:  1,
				Spaces: []apiclient.SpaceInfo{{Id: logsTestSpaceId, Name: "myspace"}},
			})
		case strings.HasPrefix(r.URL.Path, "/logs/") && strings.HasSuffix(r.URL.Path, "/stream"):
			mu.Lock()
			streams = append(streams, r.URL.Path)
			mu.Unlock()
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/logs/"), "/stream")
			if !validate.UUID(id) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Errorf("upgrade: %v", err)
				return
			}
			defer ws.Close()
			ws.WriteMessage(websocket.TextMessage, []byte("log line\n"))
			ws.WriteMessage(websocket.BinaryMessage, []byte{0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), streams...)
	}
}

func runLogsCmd(t *testing.T, server, space string) error {
	t.Helper()
	logs := *LogsCmd // a fresh copy: a command keeps what it parsed
	root := &cli.Command{
		Name:        "knot",
		Description: "test root",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "server", Global: true},
			&cli.StringFlag{Name: "token", Global: true},
			&cli.StringFlag{Name: "alias", Global: true, DefaultValue: "default"},
		},
		Commands: []*cli.Command{
			{Name: "space", Usage: "Manage spaces", Description: "test space", Commands: []*cli.Command{&logs}},
		},
	}

	oldArgs, oldStdout := os.Args, os.Stdout
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	os.Args = []string{"knot", "--server", server, "--token", "tok", "space", "logs", space}
	os.Stdout = devNull
	defer func() { os.Args, os.Stdout = oldArgs, oldStdout }()

	return root.Execute(context.Background())
}

func TestLogsResolvesSpaceName(t *testing.T) {
	for _, space := range []string{"myspace", logsTestSpaceId} {
		t.Run(space, func(t *testing.T) {
			srv, streams := fakeLogsServer(t)
			if err := runLogsCmd(t, srv.URL, space); err != nil {
				t.Fatalf("knot space logs %s: %v", space, err)
			}
			want := "/logs/" + logsTestSpaceId + "/stream"
			if got := streams(); len(got) != 1 || got[0] != want {
				t.Fatalf("stream paths = %v, want [%s]", got, want)
			}
		})
	}
}

func TestLogsUnknownSpace(t *testing.T) {
	srv, streams := fakeLogsServer(t)
	err := runLogsCmd(t, srv.URL, "nosuchspace")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("err = %v, want space not found", err)
	}
	if got := streams(); len(got) != 0 {
		t.Fatalf("stream opened for an unknown space: %v", got)
	}
}
