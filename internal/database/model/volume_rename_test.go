package model

import (
	"maps"
	"testing"

	"github.com/paularlott/knot/internal/config"
)

func TestRenameVolumeData(t *testing.T) {
	config.SetServerConfig(&config.ServerConfig{})
	user := &User{Id: "u1", Username: "paul"}
	csi := func(id string) SpaceVolume { return SpaceVolume{Id: id, Namespace: "default", Type: "csi"} }

	tests := []struct {
		name    string
		volumes string
		data    VolumeDataMap
		want    VolumeDataMap // nil when the rename is refused
	}{
		{"map", "volumes:\n  b-${{.space.name}}:\n    size: 1G\n  fixed:\n  a-${{.space.name}}:\npaths:\n  - /d/${{.space.name}}\n",
			VolumeDataMap{"b-old": {Id: "b-old"}, "a-old": {Id: "earlier"}, "fixed": {Id: "fixed"}, "/d/old": {Id: "/d/old", Type: "path"}},
			VolumeDataMap{"b-new": {Id: "b-old"}, "a-new": {Id: "earlier"}, "fixed": {Id: "fixed"}, "/d/new": {Id: "/d/old", Type: "path"}}},
		{"no ID", "volumes: {\"${{.space.name}}\": }", VolumeDataMap{"old": {}}, VolumeDataMap{"new": {Id: "old"}}},
		{"not in the spec", "volumes: {\"${{.space.name}}\": }", VolumeDataMap{"gone": {Id: "gone"}}, VolumeDataMap{"gone": {Id: "gone"}}},
		{"no spec", "", VolumeDataMap{"gone": {Id: "gone"}}, VolumeDataMap{"gone": {Id: "gone"}}},
		{"key in use", "volumes: {\"${{.space.name}}\": }", VolumeDataMap{"old": {Id: "old"}, "new": {Id: "new"}}, nil},
		{"merged in", "x: &x {\"${{.space.name}}\": }\nvolumes: {<<: *x}", VolumeDataMap{"old": {Id: "old"}}, nil},
		{"nomad CSI", "volumes:\n  - {id: \"${{.space.name}}-id\", name: \"${{.space.name}}-name\", plugin_id: p, type: csi}\n",
			VolumeDataMap{"old-id": csi("old-id")}, VolumeDataMap{"new-id": csi("old-id")}},
		{"nomad host with an ID", "volumes:\n  - {id: \"${{.space.name}}-id\", name: \"${{.space.name}}-name\", plugin_id: p, type: host}\n",
			VolumeDataMap{"old-id": {Id: "old-id", Type: "host"}}, VolumeDataMap{"new-id": {Id: "old-name", Type: "host"}}},
		{"nomad namespace", "volumes:\n  - {name: data, namespace: \"${{.space.name}}\", plugin_id: p}\n", VolumeDataMap{"data": {Id: "data", Namespace: "old", Type: "csi"}}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			template := &Template{Volumes: tt.volumes}
			before := maps.Clone(tt.data)
			got, err := template.RenameVolumeData(&Space{Name: "old", VolumeData: tt.data}, &Space{Name: "new"}, user, user, nil)
			if (err != nil) != (tt.want == nil) {
				t.Fatalf("err = %v", err)
			}
			if tt.want != nil && !maps.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
			if !maps.Equal(tt.data, before) {
				t.Errorf("the space's own data was changed: %v", tt.data)
			}
		})
	}
}
