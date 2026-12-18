package service

import (
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/database/model"
)

// TemplateRuntimeAvailableIn is a pure membership check — manual/Nomad
// always true, "container" matches any container runtime but never KVM
// alone, named platforms need exact membership.
func TestTemplateRuntimeAvailableIn(t *testing.T) {
	available := map[string]bool{"docker": true, model.PlatformKvm: true}

	cases := []struct {
		platform string
		want     bool
	}{
		{model.PlatformManual, true},
		{model.PlatformNomad, true},
		{model.PlatformDocker, true},
		{model.PlatformKvm, true},
		{model.PlatformPodman, false},
		{model.PlatformContainer, true}, // docker present
	}
	for _, tc := range cases {
		template := &model.Template{Platform: tc.platform}
		if got := TemplateRuntimeAvailableIn(template, available); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.platform, got, tc.want)
		}
	}

	// KVM alone does not satisfy "container".
	kvmOnly := map[string]bool{model.PlatformKvm: true}
	if TemplateRuntimeAvailableIn(&model.Template{Platform: model.PlatformContainer}, kvmOnly) {
		t.Error("container platform must not be satisfied by KVM alone")
	}
}

// Restricted spaces only go to nodes advertising the runtime in their
// restriction metadata.
func TestNodeRuntimesNetRestriction(t *testing.T) {
	meta := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	docker := &model.Template{Platform: model.PlatformDocker}
	container := &model.Template{Platform: model.PlatformContainer}

	capable := meta(map[string]string{"runtimes": "docker,podman", "restricted": "podman"})
	missing := meta(map[string]string{"runtimes": "docker,podman"})
	none := meta(map[string]string{"runtimes": "docker", "restricted": ""})

	if !hasRequiredRuntime(docker, nodeRuntimes(missing, false)) {
		t.Error("a normal space can use any node with the runtime")
	}
	if hasRequiredRuntime(docker, nodeRuntimes(capable, true)) {
		t.Error("node restricts only on podman, not docker")
	}
	if !hasRequiredRuntime(&model.Template{Platform: model.PlatformPodman}, nodeRuntimes(capable, true)) {
		t.Error("podman restriction should be accepted")
	}
	if !hasRequiredRuntime(container, nodeRuntimes(capable, true)) {
		t.Error("container platform with an restricting runtime should be accepted")
	}
	for name, m := range map[string]func(string) string{"missing": missing, "none": none} {
		if hasRequiredRuntime(docker, nodeRuntimes(m, true)) || hasRequiredRuntime(container, nodeRuntimes(m, true)) {
			t.Errorf("%s node must not take restricted spaces", name)
		}
	}
}

// A restricted KVM template only goes to a node listing kvm in its
// restriction metadata (Linux, /dev/vhost-vsock, relay vsock listener up); a
// node that runs KVM but cannot restrict it is refused.
func TestNodeRuntimesNetRestrictionKVM(t *testing.T) {
	meta := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	kvm := &model.Template{Platform: model.PlatformKvm, Job: "image: x\nrestrictions:\n  network:\n"}
	container := &model.Template{Platform: model.PlatformContainer}

	capable := meta(map[string]string{"runtimes": "docker,kvm", "restricted": "docker,kvm"})
	noVsock := meta(map[string]string{"runtimes": "docker,kvm", "restricted": "docker"})

	if !hasRequiredRuntime(kvm, nodeRuntimes(capable, true)) {
		t.Error("a node restricting kvm takes restricted KVM spaces")
	}
	if hasRequiredRuntime(kvm, nodeRuntimes(noVsock, true)) {
		t.Error("a node running KVM without vsock restriction must not take restricted KVM spaces")
	}
	if !hasRequiredRuntime(kvm, nodeRuntimes(noVsock, false)) {
		t.Error("the same node takes normal KVM spaces")
	}
	// kvm in the restriction list never satisfies a container template.
	if hasRequiredRuntime(container, nodeRuntimes(meta(map[string]string{"restricted": "kvm"}), true)) {
		t.Error("kvm restriction must not satisfy the container platform")
	}

	if msg := noNetRestrictionNodeMessage(kvm); !strings.HasPrefix(msg, "no node can run restricted kvm spaces") {
		t.Errorf("refusal must name the runtime: %q", msg)
	}
}
