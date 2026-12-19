package agent_server

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/egress"
)

func TestDecideEgress(t *testing.T) {
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{URL: "https://knot.internal.example:8443"})
	defer config.SetServerConfig(prev)

	policy, err := egress.ParsePolicy([]string{"api.example.com:443", "*.cdn.example.com:443", "10.1.2.3:5432", "internal.example.com:443"})
	if err != nil {
		t.Fatal(err)
	}

	lookup := func(_ context.Context, host string) ([]net.IP, error) {
		switch host {
		case "api.example.com":
			return []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("10.0.0.1")}, nil
		case "img.cdn.example.com":
			return []net.IP{net.ParseIP("2606:2800:220:1::1")}, nil
		case "internal.example.com":
			// A public name that points inside: DNS rebinding.
			return []net.IP{net.ParseIP("192.168.1.10"), net.ParseIP("::ffff:127.0.0.1"), net.ParseIP("64:ff9b::a00:1")}, nil
		}
		return nil, errors.New("no such host")
	}
	noLookup := func(context.Context, string) ([]net.IP, error) {
		t.Fatal("lookup must not be called")
		return nil, nil
	}

	// The knot server's URL is always allowed, unresolved, even though it
	// is not on the list.
	target, reason, _ := decideEgress(context.Background(), policy, "knot.internal.example", 8443, noLookup)
	if target == nil || reason != "" || !target.inProcess || len(target.addrs) != 0 {
		t.Fatalf("server URL: target=%+v reason=%q", target, reason)
	}
	// Same host, another port: not allowed.
	if target, reason, _ := decideEgress(context.Background(), policy, "knot.internal.example", 22, noLookup); target != nil || reason != denyNotListed {
		t.Fatalf("server host on another port: target=%+v reason=%q", target, reason)
	}

	// Allowed name: only its public addresses are dialled.
	target, reason, _ = decideEgress(context.Background(), policy, "api.example.com", 443, lookup)
	if target == nil || len(target.addrs) != 1 || target.addrs[0] != "93.184.216.34:443" {
		t.Fatalf("api: target=%+v reason=%q", target, reason)
	}

	// Wildcard.
	target, _, _ = decideEgress(context.Background(), policy, "img.cdn.example.com", 443, lookup)
	if target == nil || target.addrs[0] != "[2606:2800:220:1::1]:443" {
		t.Fatalf("wildcard: target=%+v", target)
	}

	// Not listed, wrong port.
	if target, reason, _ := decideEgress(context.Background(), policy, "evil.example.org", 443, noLookup); target != nil || reason != denyNotListed {
		t.Fatalf("unlisted: target=%+v reason=%q", target, reason)
	}
	if target, reason, _ := decideEgress(context.Background(), policy, "api.example.com", 80, noLookup); target != nil || reason != denyNotListed {
		t.Fatalf("wrong port: target=%+v reason=%q", target, reason)
	}

	// Listed name resolving only to restricted addresses: refused, and the
	// space gets the generic reason while the detail names the addresses.
	target, reason, detail := decideEgress(context.Background(), policy, "internal.example.com", 443, lookup)
	if target != nil || reason != denyRestricted || !strings.Contains(detail, "192.168.1.10") {
		t.Fatalf("restricted: target=%+v reason=%q detail=%q", target, reason, detail)
	}
	if strings.Contains(reason, "192.168") {
		t.Fatal("the reason sent to the space must not carry the detail")
	}

	// An address entry allows exactly that (private) address, unresolved.
	target, _, _ = decideEgress(context.Background(), policy, "10.1.2.3", 5432, noLookup)
	if target == nil || target.addrs[0] != "10.1.2.3:5432" {
		t.Fatalf("address entry: target=%+v", target)
	}

	// Resolution failure: generic reason, detail kept.
	pol2, _ := egress.ParsePolicy([]string{"missing.example.com:443"})
	target, reason, detail = decideEgress(context.Background(), pol2, "missing.example.com", 443, lookup)
	if target != nil || reason != denyResolve || detail == "" {
		t.Fatalf("resolve failure: target=%+v reason=%q detail=%q", target, reason, detail)
	}
}

func TestDenyReasonsAreGeneric(t *testing.T) {
	for _, r := range []string{denyInvalid, denyNotRestricted, denyPolicy, denyNotListed, denyRestricted, denyResolve, denyConnect, denyTooMany} {
		if r == "" || strings.ContainsAny(r, "0123456789") {
			t.Errorf("deny reason %q should be a fixed, general message", r)
		}
	}
}

func TestEgressSlots(t *testing.T) {
	for i := 0; i < maxEgressPerSpace; i++ {
		if !acquireEgressSlot("slot-space") {
			t.Fatalf("slot %d refused", i)
		}
	}
	if acquireEgressSlot("slot-space") {
		t.Fatal("per-space cap not enforced")
	}
	if !acquireEgressSlot("slot-other") {
		t.Fatal("another space has its own slots")
	}
	releaseEgressSlot("slot-other")
	for i := 0; i < maxEgressPerSpace; i++ {
		releaseEgressSlot("slot-space")
	}
	if !acquireEgressSlot("slot-space") {
		t.Fatal("released slots should be reusable")
	}
	releaseEgressSlot("slot-space")
}

// A space's KNOT_SERVER is the URL of the server that started it, but its
// egress can be served by any server its agent is connected to: the URLs of
// the zone's members are served in process too, other ports on their
// addresses are not.
func TestDecideEgressClusterMemberURL(t *testing.T) {
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{URL: "http://10.0.0.2:3000"})
	defer config.SetServerConfig(prev)
	prevMembers := clusterAPIEndpoints
	clusterAPIEndpoints = func() []string { return []string{"http://10.0.0.1:3000", "https://knot.example.com"} }
	defer func() { clusterAPIEndpoints = prevMembers }()

	policy, _ := egress.ParsePolicy(nil)
	noLookup := func(context.Context, string) ([]net.IP, error) { return nil, errors.New("no lookup") }
	for _, c := range []struct {
		host string
		port uint16
		want bool
	}{
		{"10.0.0.2", 3000, true},
		{"10.0.0.1", 3000, true},
		{"knot.example.com", 443, true},
		{"10.0.0.1", 3010, false},
		{"knot.example.com", 80, false},
	} {
		target, _, _ := decideEgress(context.Background(), policy, c.host, c.port, noLookup)
		if got := target != nil && target.inProcess; got != c.want {
			t.Errorf("%s:%d in process = %v, want %v", c.host, c.port, got, c.want)
		}
	}
}

// The allowlist naming the knot server by address, or by another name for
// it, must not reach the server's public listener, where only the
// credential is judged: those connections are served in process like the
// URL. An agent listener reached by address is refused.
func TestDecideEgressKnotServerByAddress(t *testing.T) {
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{
		URL:           "https://knot.example.com",
		Listen:        ":3000",
		ListenAgent:   "0.0.0.0:3010",
		AgentEndpoint: "knot-agent.example.com:3010",
	})
	defer config.SetServerConfig(prev)
	prevOwn, prevMembers, prevAgents := ownInterfaceIPs, clusterAPIEndpoints, agentEndpoints
	ownInterfaceIPs = func() []net.IP { return []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("192.0.2.10")} }
	clusterAPIEndpoints = func() []string { return []string{"http://knot-2.example.com:3000"} }
	agentEndpoints = func() []string { return []string{config.GetServerConfig().AgentEndpoint} }
	defer func() { ownInterfaceIPs, clusterAPIEndpoints, agentEndpoints = prevOwn, prevMembers, prevAgents }()

	policy, err := egress.ParsePolicy([]string{
		"192.0.2.10:3000", "127.0.0.1:3000", "192.0.2.10:443", "192.0.2.10:8080",
		"sibling.example.com:443", "member-alias.example.com:3000", "api.example.com:443",
		"192.0.2.10:3010", "agent-alias.example.com:3010", "api.example.com:3010",
	})
	if err != nil {
		t.Fatal(err)
	}
	lookup := func(_ context.Context, host string) ([]net.IP, error) {
		switch host {
		case "knot.example.com", "sibling.example.com":
			return []net.IP{net.ParseIP("34.120.0.5")}, nil
		case "knot-2.example.com", "member-alias.example.com":
			return []net.IP{net.ParseIP("34.120.0.6")}, nil
		case "knot-agent.example.com", "agent-alias.example.com":
			return []net.IP{net.ParseIP("34.120.0.7")}, nil
		case "api.example.com":
			return []net.IP{net.ParseIP("93.184.216.34")}, nil
		}
		return nil, errors.New("no such host")
	}

	for _, c := range []struct {
		host      string
		port      uint16
		inProcess bool
		dial      string // the address dialled, when not in process or denied
		deny      bool
	}{
		{host: "192.0.2.10", port: 3000, inProcess: true},               // own address, listen port
		{host: "127.0.0.1", port: 3000, inProcess: true},                // loopback, listen port
		{host: "192.0.2.10", port: 443, inProcess: true},                // own address, the URL's port
		{host: "sibling.example.com", port: 443, inProcess: true},       // resolves to the server URL's address
		{host: "member-alias.example.com", port: 3000, inProcess: true}, // resolves to a zone member's address
		{host: "192.0.2.10", port: 8080, dial: "192.0.2.10:8080"},       // own address, another port
		{host: "api.example.com", port: 443, dial: "93.184.216.34:443"},
		{host: "192.0.2.10", port: 3010, deny: true},              // own address, agent listen port
		{host: "agent-alias.example.com", port: 3010, deny: true}, // resolves to an agent endpoint
		{host: "api.example.com", port: 3010, dial: "93.184.216.34:3010"},
	} {
		target, reason, detail := decideEgress(context.Background(), policy, c.host, c.port, lookup)
		switch {
		case c.deny:
			if target != nil || reason != denyRestricted || detail != agentListenerDetail {
				t.Errorf("%s:%d: want agent listener refused, got target=%+v reason=%q detail=%q", c.host, c.port, target, reason, detail)
			}
		case c.inProcess:
			if target == nil || !target.inProcess || len(target.addrs) != 0 {
				t.Errorf("%s:%d: want in process, got target=%+v reason=%q", c.host, c.port, target, reason)
			}
		default:
			if target == nil || target.inProcess || len(target.addrs) != 1 || target.addrs[0] != c.dial {
				t.Errorf("%s:%d: want dial %s, got target=%+v reason=%q", c.host, c.port, c.dial, target, reason)
			}
		}
	}
}

func TestListenPort(t *testing.T) {
	for in, want := range map[string]uint16{":3000": 3000, "0.0.0.0:3010": 3010, "[::]:8443": 8443, "3000": 3000, "": 0, "host:x": 0} {
		if got := listenPort(in); got != want {
			t.Errorf("listenPort(%q) = %d, want %d", in, got, want)
		}
	}
}
