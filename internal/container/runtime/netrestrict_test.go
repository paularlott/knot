package runtime

import (
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/database/model"
)

func TestNetRestrictionUnavailableReason(t *testing.T) {
	ok := netRestrictionUnavailableReason(model.PlatformDocker, "linux", "unix:///var/run/docker.sock", true)
	if ok != "" {
		t.Fatalf("linux + local socket + relay: %q", ok)
	}
	if r := netRestrictionUnavailableReason(model.PlatformPodman, "linux", "unix:///run/user/1000/podman/podman.sock", true); r != "" {
		t.Fatalf("rootless podman: %q", r)
	}

	cases := []struct {
		rt, goos, host string
		relay          bool
		want           string
	}{
		{model.PlatformDocker, "darwin", "unix:///var/run/docker.sock", true, "Linux"},
		{model.PlatformDocker, "windows", "unix:///var/run/docker.sock", true, "Linux"},
		{model.PlatformDocker, "linux", "tcp://10.0.0.5:2375", true, "local unix socket"},
		{model.PlatformPodman, "linux", "http://podman:8080", true, "local unix socket"},
		{model.PlatformDocker, "linux", "unix:///home/me/.docker/desktop/docker.sock", true, "Desktop"},
		{model.PlatformDocker, "linux", "unix:///var/run/docker.sock", false, "relay socket"},
		{model.PlatformNomad, "linux", "", true, "docker, podman, apple or kvm"},
	}
	for _, c := range cases {
		r := netRestrictionUnavailableReason(c.rt, c.goos, c.host, c.relay)
		if !strings.Contains(r, c.want) {
			t.Errorf("%s/%s/%s relay=%v: %q, want it to mention %q", c.rt, c.goos, c.host, c.relay, r, c.want)
		}
	}
}

func TestKVMNetRestrictionUnavailableReason(t *testing.T) {
	if r := kvmNetRestrictionUnavailableReason("linux", true, true); r != "" {
		t.Fatalf("linux + vhost-vsock + relay: %q", r)
	}
	cases := []struct {
		goos         string
		vsock, relay bool
		want         string
	}{
		{"darwin", true, true, "Linux"},
		{"windows", true, true, "Linux"},
		{"linux", false, true, "/dev/vhost-vsock"},
		{"linux", true, false, "vsock listener"},
	}
	for _, c := range cases {
		if r := kvmNetRestrictionUnavailableReason(c.goos, c.vsock, c.relay); !strings.Contains(r, c.want) {
			t.Errorf("%s vsock=%v relay=%v: %q, want it to mention %q", c.goos, c.vsock, c.relay, r, c.want)
		}
	}
}

func TestIsDesktopVMSocket(t *testing.T) {
	for _, h := range []string{"unix:///Users/me/.docker/desktop/docker.sock", "unix:///Users/me/.orbstack/run/docker.sock", "unix:///Users/me/.colima/default/docker.sock", "unix:///var/folders/x/podman-machine-default-api.sock"} {
		if !IsDesktopVMSocket(h) {
			t.Errorf("%s should be a desktop VM socket", h)
		}
	}
	for _, h := range []string{"unix:///var/run/docker.sock", "unix:///run/user/1000/podman/podman.sock"} {
		if IsDesktopVMSocket(h) {
			t.Errorf("%s is not a desktop VM socket", h)
		}
	}
}

func TestAppleNetRestrictionUnavailableReason(t *testing.T) {
	if r := appleNetRestrictionUnavailableReason("darwin", "/Users/me/.knot/relay", true); r != "" {
		t.Fatalf("macOS + relay: %q", r)
	}
	long := "/Users/me/" + strings.Repeat("d", 60)
	cases := []struct {
		goos, dir string
		relay     bool
		want      string
	}{
		{"linux", "/home/me/.knot/relay", true, "macOS"},
		{"windows", "C:/knot", true, "macOS"},
		{"darwin", long, true, "server.restricted.socket_dir"},
		{"darwin", "/Users/me/.knot/relay", false, "relay for Apple containers"},
	}
	for _, c := range cases {
		if r := appleNetRestrictionUnavailableReason(c.goos, c.dir, c.relay); !strings.Contains(r, c.want) {
			t.Errorf("%s %s relay=%v: %q, want it to mention %q", c.goos, c.dir, c.relay, r, c.want)
		}
	}
}

func TestNetworkRestrictedContainerRuntime(t *testing.T) {
	none := func(string) string { return "" }
	onlyApple := func(rt string) string {
		if rt == model.PlatformApple {
			return ""
		}
		return "no"
	}
	noDocker := func(rt string) string {
		if rt == model.PlatformDocker {
			return "docker over tcp"
		}
		return ""
	}
	cases := []struct {
		name      string
		goos      string
		available []string
		reason    func(string) string
		want      string
	}{
		// On a Mac a restricted space always runs on Apple containers,
		// even when docker or podman is installed and preferred.
		{"mac docker+apple", "darwin", []string{"docker", "podman", "apple"}, onlyApple, "apple"},
		{"mac docker only", "darwin", []string{"docker"}, none, ""},
		{"mac apple, relay down", "darwin", []string{"docker", "apple"}, func(string) string { return "down" }, "apple"},
		{"linux docker", "linux", []string{"docker", "podman"}, none, "docker"},
		{"linux podman preferred", "linux", []string{"podman", "docker"}, none, "podman"},
		{"linux docker cannot restrict", "linux", []string{"docker", "podman"}, noDocker, "podman"},
		{"linux kvm only", "linux", []string{"kvm"}, none, ""},
		{"linux nothing restricts", "linux", []string{"docker"}, func(string) string { return "x" }, "docker"},
	}
	for _, c := range cases {
		if got := netRestrictedContainerRuntime(c.goos, c.available, c.reason); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
