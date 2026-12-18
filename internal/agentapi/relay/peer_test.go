package relay

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestContainerKeyFromCgroup(t *testing.T) {
	id := strings.Repeat("ab12", 16)
	other := strings.Repeat("cd34", 16)
	cases := map[string]string{
		// docker, systemd cgroup driver
		"0::/system.slice/docker-" + id + ".scope\n": "ctr:" + id,
		// docker, cgroupfs driver
		"0::/docker/" + id + "\n": "ctr:" + id,
		// rootless podman (systemd)
		"0::/user.slice/user-1000.slice/user@1000.service/user.slice/libpod-" + id + ".scope/container\n": "ctr:" + id,
		// CRI-O
		"0::/kubepods.slice/kubepods-besteffort.slice/kubepods-besteffort-pod1.slice/crio-" + id + ".scope\n": "ctr:" + id,
		// a cgroup the space made beneath its own, named like another
		// container: the outermost id wins
		"0::/system.slice/docker-" + id + ".scope/" + other + "\n":              "ctr:" + id,
		"0::/system.slice/docker-" + id + ".scope/libpod-" + other + ".scope\n": "ctr:" + id,
		// cgroup v1: no unified line, the first hierarchy is used
		"12:pids:/docker/" + id + "\n11:memory:/docker/" + id + "\n": "ctr:" + id,
		// a host process
		"0::/user.slice/user-1000.slice/session-3.scope\n": "cgroup:/user.slice/user-1000.slice/session-3.scope",
		"": "",
	}
	for in, want := range cases {
		if got := containerKeyFromCgroup(in); got != want {
			t.Errorf("containerKeyFromCgroup(%q) = %q, want %q", in, got, want)
		}
	}
}

// taggedConn carries the source a test listener assigns.
type taggedConn struct {
	net.Conn
	src string
}

type taggedListener struct {
	net.Listener
	src string
}

func (l *taggedListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &taggedConn{Conn: c, src: l.src}, nil
}

// One space holding more silent connections than the old global pending
// limit (64) must not stop another space's agent from connecting.
func TestRelayAbusiveSourceDoesNotStarveOthers(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if readMarker(c) {
					io.Copy(c, c)
				}
			}()
		}
	}()

	dir, err := os.MkdirTemp("", "kr")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	srv := &Server{
		OwnEndpoint:     echo.Addr().String(),
		PreambleTimeout: 3 * time.Second,
		SourceKey:       func(c net.Conn) string { return c.(*taggedConn).src },
	}
	listen := func(name, src string) string {
		path := filepath.Join(dir, name)
		l, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		go srv.Serve(&taggedListener{Listener: l, src: src})
		return path
	}
	abuserPath := listen("a.sock", "ctr:abuser")
	victimPath := listen("v.sock", "ctr:victim")
	defer srv.Close()

	// The abuser opens 100 connections and says nothing.
	var silent []net.Conn
	for i := 0; i < 100; i++ {
		c, err := net.Dial("unix", abuserPath)
		if err != nil {
			t.Fatal(err)
		}
		silent = append(silent, c)
	}
	defer func() {
		for _, c := range silent {
			c.Close()
		}
	}()
	time.Sleep(100 * time.Millisecond)

	srv.mu.Lock()
	held := srv.srcPending["ctr:abuser"]
	srv.mu.Unlock()
	if held != DefaultMaxPendingPerSource {
		t.Fatalf("abuser holds %d pending slots, want the per-source cap %d", held, DefaultMaxPendingPerSource)
	}

	// The victim's agent still gets through, well within the abuser's
	// preamble timeout.
	spec := &DialSpec{Network: "unix", Address: victimPath}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, err := spec.Dial(ctx, echo.Addr().String())
	if err != nil {
		t.Fatalf("victim could not connect while the abuser held its slots: %v", err)
	}
	defer conn.Close()
	conn.Write([]byte("ping"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("victim echo = %q, %v", buf, err)
	}
}

func TestRelayPerSourceConnLimit(t *testing.T) {
	srv := &Server{MaxConnsPerSource: 2, MaxPendingPerSource: 10}
	if r := srv.admit("a"); r != "" {
		t.Fatal(r)
	}
	srv.preambleDone("a")
	if r := srv.admit("a"); r != "" {
		t.Fatal(r)
	}
	srv.preambleDone("a")
	if r := srv.admit("a"); r == "" {
		t.Fatal("third connection from one source admitted over its limit of 2")
	}
	if r := srv.admit("b"); r != "" {
		t.Fatalf("another source refused: %s", r)
	}
	// Unidentified ("" key) connections only meet the global limits.
	for i := 0; i < 5; i++ {
		if r := srv.admit(""); r != "" {
			t.Fatalf("unkeyed connection refused: %s", r)
		}
	}
	srv.connDone("a")
	if r := srv.admit("a"); r != "" {
		t.Fatalf("slot not freed: %s", r)
	}
}
