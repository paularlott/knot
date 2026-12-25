package harness

import (
	"slices"
	"testing"
)

func TestMarkedContainers(t *testing.T) {
	for name, tt := range map[string]struct {
		json string
		want []string
	}{
		"docker and podman inspect": {`[
			{"Id":"space","Name":"/admin-it-x","Config":{"Env":["KNOT_USER=admin","KNOT_INTEGRATION_TEST=1","PATH=/bin"]}},
			{"Id":"own","Name":"/user1-it-wh","Config":{"Env":["KNOT_USER=user1","KNOT_SPACEID=1"],"Image":"paularlott/knot-ubuntu:26.04"}},
			{"Id":"other-value","Name":"/a","Config":{"Env":["KNOT_INTEGRATION_TEST=10","X=KNOT_INTEGRATION_TEST=1"]}},
			{"Id":"label","Name":"/b","Config":{"Env":null,"Labels":{"KNOT_INTEGRATION_TEST":"1"}}},
			{"Id":"helper","Name":"/it-vault","Config":{"Env":["KNOT_INTEGRATION_TEST=1"]}}]`,
			[]string{"space", "helper"}},
		"apple list": {`[
			{"id":"admin-it-x","configuration":{"id":"admin-it-x","initProcess":{"environment":["PATH=/bin","KNOT_INTEGRATION_TEST=1"]}},"status":{"state":"running"}},
			{"id":"audit-db","configuration":{"id":"audit-db","initProcess":{"environment":["PATH=/bin"]}},"status":{"state":"running"}},
			{"configuration":{"id":"user1-it-wh"},"status":"stopped"}]`,
			[]string{"admin-it-x"}},
		"none":      {`[]`, nil},
		"no output": {``, nil},
	} {
		if got := markedContainers([]byte(tt.json)); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %v, want %v", name, got, tt.want)
		}
	}
}
