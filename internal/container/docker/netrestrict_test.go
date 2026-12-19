package docker

import (
	"context"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util/rest"
)

func testClient(t *testing.T, host string) *DockerClient {
	t.Helper()
	hc, err := rest.NewUnixSocketClient(host)
	if err != nil {
		t.Fatal(err)
	}
	return &DockerClient{httpClient: hc, Runtime: "docker"}
}

var restrictedTemplate = &model.Template{Platform: model.PlatformDocker, Job: "image: x\nrestrictions: {}\n"}

func TestApplyRestrictionNotRestricted(t *testing.T) {
	c := testClient(t, "tcp://127.0.0.1:1")
	spec := &jobSpec{Image: "x", Network: "bridge"}
	plain := &model.Template{Platform: model.PlatformDocker, Job: "image: x\nnetwork: bridge\n"}
	restricted, err := c.applyRestriction(context.Background(), plain, plain.Job, spec)
	if err != nil || restricted {
		t.Fatalf("plain job: restricted=%v err=%v", restricted, err)
	}
	if spec.Network != "bridge" {
		t.Fatal("plain job spec must be untouched")
	}
}

func TestApplyRestrictionConflicts(t *testing.T) {
	c := testClient(t, "unix:///nonexistent.sock")
	cases := map[string]struct {
		spec jobSpec
		want string
	}{
		"network":                      {spec: jobSpec{Network: "host"}, want: "cannot set network"},
		"network of another container": {spec: jobSpec{Network: "container:other"}, want: "cannot set network"},
		"ports":                        {spec: jobSpec{Ports: []string{"80:80"}}, want: "cannot publish ports"},
		"dns":                          {spec: jobSpec{DNS: []string{"1.1.1.1"}}, want: "dns or add_host"},
		"add_host":                     {spec: jobSpec{AddHost: []string{"h:1.2.3.4"}}, want: "dns or add_host"},
		"volume on the agent binary":   {spec: jobSpec{Volumes: []string{"/srv/knot:/usr/local/bin/knot"}}, want: "where its agent is put"},
		"volume above the agent":       {spec: jobSpec{Volumes: []string{"bin:/usr/local/bin/"}}, want: "where its agent is put"},
		"volume on /usr":               {spec: jobSpec{Volumes: []string{"usr:/usr:ro"}}, want: "where its agent is put"},
		"volume on the socket dir":     {spec: jobSpec{Volumes: []string{"/srv/x:/run/knot"}}, want: "agent's socket"},
		"volume on resolv.conf":        {spec: jobSpec{Volumes: []string{"/srv/r:/etc/resolv.conf:ro"}}, want: "resolv.conf"},
	}
	for name, tc := range cases {
		spec := tc.spec
		restricted, err := c.applyRestriction(context.Background(), restrictedTemplate, restrictedTemplate.Job, &spec)
		if !restricted || err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: restricted=%v err=%v, want refusal with %q", name, restricted, err, tc.want)
		}
	}
	// A template that is restricted is restricted even when its resolved
	// spec lost the block.
	spec := jobSpec{Network: "bridge"}
	if restricted, err := c.applyRestriction(context.Background(), restrictedTemplate, "image: x\n", &spec); !restricted || err == nil {
		t.Errorf("resolved spec without the block: restricted=%v err=%v", restricted, err)
	}
	// A broken block is refused at start.
	spec = jobSpec{}
	if _, err := c.applyRestriction(context.Background(), restrictedTemplate, "image: x\nrestrictions:\n  network:\n    allow:\n      - nope\n", &spec); err == nil {
		t.Error("bad allow entry accepted")
	}
}

func TestApplyRestrictionRefusesRemoteRuntime(t *testing.T) {
	c := testClient(t, "tcp://10.0.0.5:2375")
	spec := jobSpec{}
	restricted, err := c.applyRestriction(context.Background(), restrictedTemplate, restrictedTemplate.Job, &spec)
	if !restricted || err == nil || !strings.Contains(err.Error(), "local unix socket") {
		t.Fatalf("remote runtime: restricted=%v err=%v", restricted, err)
	}
	if spec.Network != "" {
		t.Fatal("refused spec must not be changed")
	}
}

func TestNetRestrictionEnv(t *testing.T) {
	env := netRestrictionEnv(3128)
	want := map[string]bool{
		"KNOT_AGENT_DIAL=unix:/run/knot/agent.sock": true,
		"KNOT_EGRESS_PROXY_PORT=3128":               true,
		"HTTPS_PROXY=http://127.0.0.1:3128":         true,
		"https_proxy=http://127.0.0.1:3128":         true,
		"NO_PROXY=localhost,127.0.0.1,::1":          true,
		"KNOT_PEER_PORT=0":                          true, // Knot Pro's peer mesh off
	}
	for _, e := range env {
		delete(want, e)
		if strings.HasPrefix(e, "ALL_PROXY") || strings.HasPrefix(e, "all_proxy") {
			t.Errorf("ALL_PROXY must not be set: %s", e)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing %v in %v", want, env)
	}
	// Spec-set values are replaced, not duplicated.
	got := removeEnv([]string{"HTTPS_PROXY=http://elsewhere", "KNOT_EGRESS_PROXY_PORT=1", "KNOT_PEER_PORT=12202", "TZ=UTC"}, container.NetRestrictionEnvNames...)
	if len(got) != 1 || got[0] != "TZ=UTC" {
		t.Fatalf("removeEnv: %v", got)
	}
}

// A volume refusal is the template's: a service.StartRefusedError, which
// the API answers with 400.
func TestApplyRestrictionVolumeRefusalIsStartRefused(t *testing.T) {
	c := testClient(t, "unix:///nonexistent.sock")
	for _, v := range []string{"/srv/knot:/usr/local/bin/knot", "/srv/x:/run/knot", "/srv/r:/etc/resolv.conf"} {
		spec := jobSpec{Volumes: []string{v}}
		_, err := c.applyRestriction(context.Background(), restrictedTemplate, restrictedTemplate.Job, &spec)
		if err == nil || !service.IsStartRefused(err) {
			t.Errorf("%s: %v, want a start refusal", v, err)
		}
	}
}

// Volumes above the socket directory or resolv.conf are left alone: the
// runtime mounts the deeper path over them.
func TestCheckRestrictedVolumesAllows(t *testing.T) {
	if err := checkRestrictedVolumes([]string{"home:/home", "etc:/etc", "run:/run", "lib:/usr/local/lib", "/srv/data"}); err != nil {
		t.Fatalf("refused: %v", err)
	}
}
