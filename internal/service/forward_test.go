package service

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/internal/config"
)

type forwardTransport struct {
	Transport
	nodes []*gossip.Node
}

func (f forwardTransport) Nodes() []*gossip.Node { return f.nodes }

// forwardCluster has this server, at ownURL, know one other, which advertises
// what metadata holds. It returns that server's node ID.
func forwardCluster(t *testing.T, ownURL string, metadata map[string]string) string {
	t.Helper()
	prevCfg, prevTransport := config.GetServerConfig(), GetTransport()
	t.Cleanup(func() { config.SetServerConfig(prevCfg); SetTransport(prevTransport) })
	config.SetServerConfig(&config.ServerConfig{URL: ownURL, Hostname: "sakura", Cluster: config.ClusterConfig{Key: "cluster-key"}})
	id, m := uuid.New(), gossip.NewMetadata()
	for k, v := range metadata {
		m.SetString(k, v)
	}
	SetTransport(forwardTransport{nodes: []*gossip.Node{{ID: gossip.NodeID(id), Metadata: m}}})
	return id.String()
}

// Two servers behind one URL, whose proxy always sends to the first: a
// request for something on the second reaches it, once.
func TestForwardToNodeSharedURL(t *testing.T) {
	var idB string
	hitsA := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hitsA++; hitsA > 5 {
			http.Error(w, "looping", http.StatusLoopDetected)
			return
		}
		if err := ForwardToNode(w, r, idB); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}))
	defer proxy.Close()
	var got []*http.Request
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = append(got, r) }))
	defer b.Close()
	idB = forwardCluster(t, proxy.URL, map[string]string{"api_endpoint": proxy.URL + "/", "direct_url": b.URL})

	req, _ := http.NewRequest("POST", proxy.URL+"/api/spaces/x/start?a=b%20c", nil)
	req.Header.Set(ForwardedHeader, "a client's own")
	req.Header.Set("X-Cluster-Key", "a client's own")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || hitsA != 1 || len(got) != 1 {
		t.Fatalf("status %d, the first server was asked %d times and the second %d", resp.StatusCode, hitsA, len(got))
	}
	if r := got[0]; "http://"+r.Host != proxy.URL || r.URL.String() != "/api/spaces/x/start?a=b%20c" || !IsForwarded(r) || len(r.Header.Values(ForwardedHeader)) != 1 || r.Header.Get(ForwardedHeader) != idB+forwardedFinal {
		t.Errorf("the second server got %s for host %s, forwarded %v", r.URL, r.Host, r.Header.Values(ForwardedHeader))
	}
}

func TestNodeAPIEndpoint(t *testing.T) {
	const shared = "https://knot.example.com"
	for name, tc := range map[string]struct {
		own, api, direct string
		url, host        string
		refused          bool
	}{
		"own URL":                      {shared, "https://asgard.example.com/", "https://10.0.0.6:3000", "https://asgard.example.com", "", false},
		"own port":                     {shared, shared + ":8443", "https://10.0.0.6:3000", shared + ":8443", "", false},
		"shared URL":                   {shared, shared, "https://10.0.0.6:3000", "https://10.0.0.6:3000", "knot.example.com", false},
		"shared URL written otherwise": {shared, "HTTPS://Knot.example.com:443/", "https://[fd00::6]:3000", "https://[fd00::6]:3000", "Knot.example.com:443", false},
		"shared, no direct address":    {shared, shared, "", "", "", true},
		"shared, direct is shared too": {shared, shared, shared + ":443", "", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			id := forwardCluster(t, tc.own, map[string]string{"hostname": "asgard", "api_endpoint": tc.api, "direct_url": tc.direct})
			got, err := NodeAPIEndpoint(id)
			var refused *NodeForwardError
			if errors.As(err, &refused) != tc.refused || got.URL != tc.url || got.Host != tc.host {
				t.Errorf("got %+v (%v)", got, err)
			}
			if tc.refused && (!strings.Contains(err.Error(), "asgard") || !strings.Contains(err.Error(), "server.cluster.direct_url")) {
				t.Errorf("the error doesn't say what to set, or where: %v", err)
			}
		})
	}
	id := forwardCluster(t, shared, nil)
	if _, err := NodeAPIEndpoint(uuid.NewString()); err == nil || errors.As(err, new(*NodeForwardError)) {
		t.Errorf("unknown node: %v", err)
	}
	if _, err := NodeAPIEndpoint(id); err == nil {
		t.Error("a node with no address was given one")
	}
}

// A request another server forwarded goes no further, whichever URL the next
// server has; a client can't have one refused by claiming it was forwarded.
func TestForwardToNodeOnce(t *testing.T) {
	hits, mark := 0, ""
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		hits++
		mark = r.Header.Get(ForwardedHeader)
	}))
	defer other.Close()
	id := forwardCluster(t, "https://knot.example.com", map[string]string{"hostname": "asgard", "api_endpoint": other.URL})

	for key, want := range map[string]int{"cluster-key": 0, "wrong": 1, "": 1} {
		hits = 0
		r := httptest.NewRequest("POST", "/api/spaces/x/start", nil)
		r.Header.Set(ForwardedHeader, "1")
		r.Header.Set("X-Cluster-Key", key)
		err := ForwardToNode(httptest.NewRecorder(), r, id)
		var refused *NodeForwardError
		if hits != want || errors.As(err, &refused) != (want == 0) {
			t.Errorf("key %q: forwarded %d times, want %d (%v)", key, hits, want, err)
		}
		if want == 1 && mark != id {
			t.Errorf("key %q: marked %q, want the node with no more", key, mark)
		}
		if refused != nil && (refused.Status != http.StatusConflict || !strings.Contains(refused.Message, "asgard")) {
			t.Errorf("refused with %d %s", refused.Status, refused.Message)
		}
	}
	config.GetServerConfig().Cluster.Key = ""
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set(ForwardedHeader, "1")
	if IsForwarded(r) {
		t.Error("the marker counted on a server with no cluster key")
	}
}

// When a server doesn't answer, the user is told which and, for a direct
// address, what to check.
func TestForwardToNodeUnreachable(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	for _, shared := range []bool{true, false} {
		metadata := map[string]string{"hostname": "asgard", "api_endpoint": gone.URL}
		if shared {
			metadata = map[string]string{"hostname": "asgard", "api_endpoint": "https://knot.example.com", "direct_url": gone.URL}
		}
		id := forwardCluster(t, "https://knot.example.com", metadata)
		err := ForwardToNode(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/spaces/x/start", nil), id)
		if !errors.As(err, new(*NodeForwardError)) || !strings.Contains(err.Error(), "asgard") {
			t.Errorf("shared URL %v: %v", shared, err)
		}
		if shared && (!strings.Contains(err.Error(), "server.cluster.direct_url") || strings.Contains(err.Error(), gone.URL)) {
			t.Errorf("message: %v", err)
		}
	}
}
