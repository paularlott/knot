package agentcmd

import (
	"net"
	"strconv"
	"testing"
	"time"

	mdns "github.com/miekg/dns"
)

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

func TestNetworkRestrictedResolverRecords(t *testing.T) {
	recs := netRestrictedResolverRecords("myspace")
	want := map[string]bool{"A|localhost|127.0.0.1": true, "AAAA|localhost|::1": true, "A|myspace|127.0.0.1": true}
	found := 0
	for _, r := range recs {
		if want[r] {
			found++
		}
	}
	if found != len(want) {
		t.Fatalf("records %v", recs)
	}
	// A hostname that would break the record format is left out.
	for _, r := range netRestrictedResolverRecords("bad|name") {
		if r == "A|bad|name|127.0.0.1" {
			t.Fatal("unsafe hostname added")
		}
	}
}

func TestNetworkRestrictedResolverAnswers(t *testing.T) {
	addr := "127.0.0.1:" + strconv.Itoa(freeUDPPort(t))
	server, stop := startNetworkRestrictedResolverOn(addr, "myspace")
	if server == nil {
		t.Fatal("resolver did not start")
	}
	defer stop()

	client := &mdns.Client{Timeout: 2 * time.Second}
	query := func(name string, qtype uint16) *mdns.Msg {
		m := new(mdns.Msg)
		m.SetQuestion(mdns.Fqdn(name), qtype)
		var resp *mdns.Msg
		var err error
		for i := 0; i < 20; i++ { // the server starts asynchronously
			resp, _, err = client.Exchange(m, addr)
			if err == nil {
				return resp
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("query %s: %v", name, err)
		return nil
	}

	for _, name := range []string{"localhost", "myspace"} {
		resp := query(name, mdns.TypeA)
		if resp.Rcode != mdns.RcodeSuccess || len(resp.Answer) == 0 {
			t.Fatalf("%s: rcode %d answers %v", name, resp.Rcode, resp.Answer)
		}
		if a, ok := resp.Answer[0].(*mdns.A); !ok || !a.A.Equal(net.ParseIP("127.0.0.1")) {
			t.Fatalf("%s: answer %v", name, resp.Answer[0])
		}
	}

	// Everything else gets an immediate negative answer, never a forward.
	start := time.Now()
	resp := query("api.example.com", mdns.TypeA)
	if resp.Rcode != mdns.RcodeNameError || len(resp.Answer) != 0 {
		t.Fatalf("external name: rcode %d answers %v", resp.Rcode, resp.Answer)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("negative answer took %s", time.Since(start))
	}
}
