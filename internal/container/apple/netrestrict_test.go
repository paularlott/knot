package apple

import (
	"reflect"
	"strings"
	"testing"
)

func TestCheckRestrictedSpec(t *testing.T) {
	ok := &jobSpec{Image: "x", DNSSearch: []string{"example.com"}, Volumes: []string{"home:/home", "/Users/me/src:/src"}}
	if err := checkRestrictedSpec(ok); err != nil {
		t.Fatalf("plain restricted spec refused: %v", err)
	}
	if ok.DNSSearch != nil {
		t.Error("dns_search kept on a restricted space")
	}
	cases := map[string]*jobSpec{
		"network":        {Network: "default"},
		"publish":        {Ports: []string{"8080:80"}},
		"dns":            {DNS: []string{"1.1.1.1"}},
		"add_host":       {AddHost: []string{"a:1.2.3.4"}},
		"volume on /tmp": {Volumes: []string{"scratch:/tmp/"}},
	}
	for name, spec := range cases {
		if err := checkRestrictedSpec(spec); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestNetworkRestrictedSpecArgs(t *testing.T) {
	iso := &netRestrictedSpec{hostSocket: "/Users/me/.knot/relay/apple/s1.sock", agentFile: "/Users/me/.knot/relay/apple/s1.knot", resolvConf: "/Users/me/.knot/relay-etc/resolv.conf"}
	want := []string{
		"--no-dns",
		"--publish-socket", "/Users/me/.knot/relay/apple/s1.sock:/tmp/.knot-agent.sock",
		"-v", "/Users/me/.knot/relay/apple/s1.knot:/usr/local/bin/knot",
		"-v", "/Users/me/.knot/relay-etc/resolv.conf:/etc/resolv.conf:ro",
	}
	if got := iso.args(); !reflect.DeepEqual(got, want) {
		t.Errorf("args = %v", got)
	}
	if !strings.HasSuffix(agentFilePath("/d", "s1"), "/d/apple/s1.knot") {
		t.Errorf("agent file path %q", agentFilePath("/d", "s1"))
	}
}

func TestArchFromInspect(t *testing.T) {
	multi := []byte(`[{"variants":[{"config":{"architecture":"amd64"}},{"config":{"architecture":"arm64"}}]}]`)
	if got := archFromInspect(multi, "arm64"); got != "arm64" {
		t.Errorf("multi-arch on arm64 host: %s", got)
	}
	amdOnly := []byte(`[{"variants":[{"config":{"architecture":"amd64"}}]}]`)
	if got := archFromInspect(amdOnly, "arm64"); got != "amd64" {
		t.Errorf("amd64-only image: %s", got)
	}
	if got := archFromInspect([]byte("not json"), "arm64"); got != "arm64" {
		t.Errorf("unparseable: %s", got)
	}
}
