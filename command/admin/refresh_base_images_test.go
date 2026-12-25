package commands_admin

import (
	"slices"
	"testing"

	"github.com/paularlott/knot/apiclient"
)

// Each server is refreshed once: with its own URL directly, with a shared one
// by its ID.
func TestRefreshTargets(t *testing.T) {
	const own, shared, zone2 = "https://a.example.com", "https://knot.example.com", "https://zone2.example.com"
	peers := func(endpoints ...string) (list []apiclient.ClusterNodeInfo) {
		for i, ep := range endpoints {
			list = append(list, apiclient.ClusterNodeInfo{Id: string(rune('1' + i)), Metadata: map[string]string{"api_endpoint": ep}})
		}
		return list
	}
	for name, tc := range map[string]struct {
		peers     []apiclient.ClusterNodeInfo
		baseURL   string
		connected string
		want      []string // ID, + when named by it, * when through the connected server
	}{
		"own URLs":                         {peers(own, "https://b.example.com/"), own + "/", "1", []string{"2"}},
		"own URLs, connected failed":       {peers(own, "https://b.example.com"), own, "", []string{"2"}},
		"shared URL":                       {peers(shared, shared+":443/", shared), shared, "2", []string{"1+*", "3+*"}},
		"shared URL, connected failed":     {peers(shared, shared), shared, "", []string{"1+*", "2+*"}},
		"shared URL, connected by address": {peers(shared, shared), "https://10.0.0.5:3000", "1", []string{"2+*"}},
		"another zone sharing its own":     {peers(shared, shared, zone2, zone2), shared, "1", []string{"2+*", "3+", "4+"}},
		"no URL":                           {peers(own, ""), own, "1", nil},
	} {
		var got []string
		for _, target := range refreshTargets(tc.peers, tc.baseURL, tc.connected) {
			id := target.peer.Id
			if target.shared {
				id += "+"
			}
			if target.viaConnected {
				id += "*"
			}
			got = append(got, id)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}
