package docker

import (
	"errors"
	"net"
	"reflect"
	"testing"
)

func TestPlanServerReach(t *testing.T) {
	own := func(ip net.IP) bool {
		return ip.Equal(net.ParseIP("192.168.8.18")) || ip.Equal(net.ParseIP("fd00::18"))
	}
	lookup := func(host string) ([]string, error) {
		switch host {
		case "knot.lan":
			return []string{"192.168.8.18"}, nil
		case "proxy.example.com":
			return []string{"203.0.113.7"}, nil
		}
		return nil, errors.New("no such host")
	}

	tests := map[string]struct {
		env      []string
		url, ep  string
		wantHost []string
		wantEnv  []string
	}{
		"own IP default": {
			env: []string{
				"KNOT_SERVER=http://192.168.8.18:3000",
				"KNOT_AGENT_ENDPOINT=192.168.8.18:3010",
				"OTHER=192.168.8.18",
				"DOWNLOAD=http://192.168.8.18:3000/agents/x.zip",
			},
			url: "http://192.168.8.18:3000/", ep: "192.168.8.18:3010",
			wantEnv: []string{
				"KNOT_SERVER=http://host.containers.internal:3000",
				"KNOT_AGENT_ENDPOINT=host.containers.internal:3010",
				"OTHER=192.168.8.18",
				"DOWNLOAD=http://host.containers.internal:3000/agents/x.zip",
				"KNOT_SPACE_HOST_MAP=192.168.8.18=host.containers.internal",
			},
		},
		"own IPv6 https without port": {
			env: []string{"KNOT_SERVER=https://[fd00::18]", "KNOT_AGENT_ENDPOINT=[fd00::18]:3010"},
			url: "https://[fd00::18]", ep: "[fd00::18]:3010",
			wantEnv: []string{"KNOT_SERVER=https://host.containers.internal", "KNOT_AGENT_ENDPOINT=host.containers.internal:3010", "KNOT_SPACE_HOST_MAP=fd00::18=host.containers.internal"},
		},
		"own hostname keeps name, gets host entry": {
			env: []string{
				"KNOT_SERVER=https://knot.lan:3000",
				"KNOT_AGENT_ENDPOINT=knot.lan:3010",
				"KNOT_SERVER_RESOLVE=knot.lan:3000:192.168.8.18",
				"KNOT_SERVER_DNS=192.168.8.18:3053",
			},
			url: "https://knot.lan:3000", ep: "knot.lan:3010",
			wantHost: []string{"knot.lan:host-gateway"},
			wantEnv: []string{
				"KNOT_SERVER=https://knot.lan:3000",
				"KNOT_AGENT_ENDPOINT=knot.lan:3010",
				"KNOT_SERVER_DNS=host.containers.internal:3053",
			},
		},
		"other machine left alone": {
			env: []string{"KNOT_SERVER=https://proxy.example.com", "KNOT_AGENT_ENDPOINT=10.0.0.5:3010", "KNOT_SERVER_RESOLVE=proxy.example.com:443:203.0.113.7"},
			url: "https://proxy.example.com", ep: "10.0.0.5:3010",
			wantEnv: []string{"KNOT_SERVER=https://proxy.example.com", "KNOT_AGENT_ENDPOINT=10.0.0.5:3010", "KNOT_SERVER_RESOLVE=proxy.example.com:443:203.0.113.7"},
		},
		"mixed: proxy URL, own endpoint": {
			env: []string{"KNOT_SERVER=https://proxy.example.com", "KNOT_AGENT_ENDPOINT=192.168.8.18:3010"},
			url: "https://proxy.example.com", ep: "192.168.8.18:3010",
			wantEnv: []string{"KNOT_SERVER=https://proxy.example.com", "KNOT_AGENT_ENDPOINT=host.containers.internal:3010", "KNOT_SPACE_HOST_MAP=192.168.8.18=host.containers.internal"},
		},
		"srv endpoint and unresolvable name untouched": {
			env: []string{"KNOT_SERVER=http://nowhere.invalid:3000", "KNOT_AGENT_ENDPOINT=srv+knot-agent.service.consul"},
			url: "http://nowhere.invalid:3000", ep: "srv+knot-agent.service.consul",
			wantEnv: []string{"KNOT_SERVER=http://nowhere.invalid:3000", "KNOT_AGENT_ENDPOINT=srv+knot-agent.service.consul"},
		},
		"loopback is not the host from a container": {
			env: []string{"KNOT_SERVER=http://127.0.0.1:3000"},
			url: "http://127.0.0.1:3000", ep: "127.0.0.1:3010",
			wantEnv: []string{"KNOT_SERVER=http://127.0.0.1:3000"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			hosts, env := planServerReach(tc.env, tc.url, tc.ep, own, lookup)
			if !reflect.DeepEqual(hosts, tc.wantHost) {
				t.Errorf("hosts = %q, want %q", hosts, tc.wantHost)
			}
			if !reflect.DeepEqual(env, tc.wantEnv) {
				t.Errorf("env = %q, want %q", env, tc.wantEnv)
			}
		})
	}
}

func TestMergeHosts(t *testing.T) {
	got := mergeHosts([]string{"Knot.LAN:10.1.1.1", "db:10.0.0.2"}, []string{"knot.lan:host-gateway", "api.lan:host-gateway"})
	want := []string{"Knot.LAN:10.1.1.1", "db:10.0.0.2", "api.lan:host-gateway"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("mergeHosts = %q, want %q", got, want)
	}
	if got := mergeHosts(nil, nil); len(got) != 0 {
		t.Errorf("mergeHosts(nil, nil) = %q", got)
	}
}

func TestVersionAtLeast(t *testing.T) {
	min := [3]int{5, 3, 0}
	for v, want := range map[string]bool{
		"5.7.0": true, "5.3.0": true, "5.3.0-rc1": true, "6.0": true, "5.10.1": true,
		"5.2.5": false, "4.9.4": false, "5": false, "": false, "dev": false,
	} {
		if got := versionAtLeast(v, min); got != want {
			t.Errorf("versionAtLeast(%q) = %v, want %v", v, got, want)
		}
	}
}
