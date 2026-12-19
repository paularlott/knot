package apple

import (
	"context"
	"errors"
	"reflect"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/service"
)

func TestCheckRestrictedSpec(t *testing.T) {
	ok := &jobSpec{Image: "x", DNSSearch: []string{"example.com"}, Volumes: []string{"home:/home", "/Users/me/src:/src", "lib:/usr/local/lib", "conf:/etc/app", "t:/tmp/other"}}
	if err := checkRestrictedSpec(ok); err != nil {
		t.Fatalf("plain restricted spec refused: %v", err)
	}
	if ok.DNSSearch != nil {
		t.Error("dns_search kept on a restricted space")
	}
	cases := map[string]*jobSpec{
		"network":                         {Network: "default"},
		"publish":                         {Ports: []string{"8080:80"}},
		"dns":                             {DNS: []string{"1.1.1.1"}},
		"add_host":                        {AddHost: []string{"a:1.2.3.4"}},
		"volume on /tmp":                  {Volumes: []string{"scratch:/tmp/"}},
		"volume on the agent socket":      {Volumes: []string{"/Users/me/sock:/tmp/.knot-agent.sock"}},
		"volume on the agent socket, ro":  {Volumes: []string{"scratch:/tmp//.knot-agent.sock:ro"}},
		"sourceless volume on the socket": {Volumes: []string{"/tmp/.knot-agent.sock"}},
		"sourceless volume on /tmp":       {Volumes: []string{"/tmp"}},
		"volume on the agent binary":      {Volumes: []string{"/Users/me/knot:/usr/local/bin/knot"}},
		"volume above the agent binary":   {Volumes: []string{"bin:/usr/local/bin"}},
		"volume on /usr":                  {Volumes: []string{"usr:/usr/"}},
		"volume on resolv.conf":           {Volumes: []string{"/Users/me/resolv:/etc/resolv.conf:ro"}},
		"volume on /etc":                  {Volumes: []string{"etc:/etc"}},
		"volume on /":                     {Volumes: []string{"root:/"}},
	}
	for name, spec := range cases {
		err := checkRestrictedSpec(spec)
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.HasPrefix(name, "volume") || strings.HasPrefix(name, "sourceless") {
			// The template's fault: the API answers 400.
			if !service.IsStartRefused(err) {
				t.Errorf("%s: %v is not a start refusal", name, err)
			}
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

// An image not yet on the host is pulled before its architecture is read, so
// the first start of an image with no variant for the host gets the agent
// for the image's architecture.
func TestImageArchitecturePullsFirst(t *testing.T) {
	other := "amd64"
	if goruntime.GOARCH == "amd64" {
		other = "arm64"
	}
	otherOnly := []byte(`[{"variants":[{"config":{"architecture":"` + other + `"}}]}]`)

	prev := appleImageCommand
	t.Cleanup(func() { appleImageCommand = prev })
	fake := func(present, pullFails bool) *[]string {
		var calls []string
		appleImageCommand = func(_ context.Context, args ...string) ([]byte, error) {
			calls = append(calls, args[0])
			switch args[0] {
			case "inspect":
				if !present {
					return nil, errors.New("image not found")
				}
				return otherOnly, nil
			case "pull":
				if pullFails {
					return nil, errors.New("pull failed")
				}
				present = true
				return nil, nil
			}
			t.Fatalf("unexpected command %v", args)
			return nil, nil
		}
		return &calls
	}

	calls := fake(false, false)
	if got := imageArchitecture(context.Background(), "img"); got != other {
		t.Errorf("image not yet pulled: arch %s, want %s", got, other)
	}
	if want := []string{"inspect", "pull", "inspect"}; !reflect.DeepEqual(*calls, want) {
		t.Errorf("commands %v, want %v", *calls, want)
	}

	calls = fake(true, false)
	if got := imageArchitecture(context.Background(), "img"); got != other {
		t.Errorf("image present: arch %s, want %s", got, other)
	}
	if want := []string{"inspect"}; !reflect.DeepEqual(*calls, want) {
		t.Errorf("present image: commands %v, want %v", *calls, want)
	}

	fake(false, true)
	if got := imageArchitecture(context.Background(), "img"); got != goruntime.GOARCH {
		t.Errorf("pull failed: arch %s, want the host's", got)
	}
}
