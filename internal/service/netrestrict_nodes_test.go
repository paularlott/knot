package service

import (
	"reflect"
	"testing"

	"github.com/paularlott/knot/internal/database/model"
)

func netRestrictedTemplate(platform string) *model.Template {
	return &model.Template{Platform: platform, Job: "image: x\nrestrictions: {}\n"}
}

func TestNodeNetRestrictionRefusalIgnoresNonNetworkRestricted(t *testing.T) {
	tmpl := &model.Template{Platform: model.PlatformDocker, Job: "image: x\n"}
	if r := NodeNetRestrictionRefusal(tmpl, "any-node"); r != "" {
		t.Fatalf("non-restricted template refused: %q", r)
	}
	if r := NodeNetRestrictionRefusal(netRestrictedTemplate(model.PlatformDocker), ""); r != "" {
		t.Fatalf("unpinned space refused: %q", r)
	}
}

// TestNetworkRestrictedPlacementTable checks the placement rule for restricted
// templates against simulated Linux and macOS nodes, as each node would
// advertise itself: docker and podman restrict only on Linux, Apple
// containers only on macOS (a Mac with docker installed still advertises
// only apple), KVM only on Linux with vsock.
func TestNetworkRestrictedPlacementTable(t *testing.T) {
	type node struct {
		name       string
		restricted string
	}
	nodes := []node{
		{"linux-docker", "docker"},
		{"linux-podman", "podman"},
		{"linux-kvm", "docker,kvm"},
		// A Mac with docker (OrbStack, Docker Desktop) and Apple
		// containers: docker cannot restrict there, so only apple.
		{"mac", "apple"},
		// A Mac whose relay did not start, and a Linux node that cannot
		// restrict (docker over TCP): both send an empty list.
		{"mac-norelay", ""},
		{"linux-tcp", ""},
	}
	cases := []struct {
		platform string
		want     []string
	}{
		{model.PlatformDocker, []string{"linux-docker", "linux-kvm"}},
		{model.PlatformPodman, []string{"linux-podman"}},
		{model.PlatformApple, []string{"mac"}},
		{model.PlatformContainer, []string{"linux-docker", "linux-podman", "linux-kvm", "mac"}},
		{model.PlatformKvm, []string{"linux-kvm"}},
	}
	for _, c := range cases {
		var got []string
		for _, n := range nodes {
			meta := map[string]string{RestrictedMetadataKey: n.restricted}
			if hasRequiredRuntime(netRestrictedTemplate(c.platform), nodeRuntimes(func(k string) string { return meta[k] }, true)) {
				got = append(got, n.name)
			}
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: eligible %v, want %v", c.platform, got, c.want)
		}
	}
}
