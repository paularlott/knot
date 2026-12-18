//go:build linux

package relay

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The relay identifies a unix peer by the cgroup of the process that
// connected: here, this test process.
func TestPeerSourceKeyLinux(t *testing.T) {
	dir, err := os.MkdirTemp("", "kr")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, err := net.Dial("unix", filepath.Join(dir, "s"))
		if err == nil {
			defer c.Close()
			c.Read(make([]byte, 1))
		}
	}()
	c, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	got := defaultSourceKey(c)
	self, _ := os.ReadFile("/proc/self/cgroup")
	want := containerKeyFromCgroup(string(self))
	if got != want || !(strings.HasPrefix(got, "ctr:") || strings.HasPrefix(got, "cgroup:")) {
		t.Fatalf("source key %q, want %q", got, want)
	}
	t.Logf("source key for this process: %s", got)

	if k := sourceKeyForPid(1 << 30); k != sourceUnidentified {
		t.Fatalf("a missing process should be unidentified, got %q", k)
	}
}
