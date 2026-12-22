package model

import (
	"slices"
	"testing"

	"github.com/paularlott/knot/internal/config"
)

func TestRecoverVolumeData(t *testing.T) {
	config.SetServerConfig(&config.ServerConfig{})
	const named = "volumes:\n  ${{.space.name}}-a:\n  ${{.user.username}}-${{.space.name}}-b:\n"
	local := func(keys ...string) VolumeDataMap {
		data := VolumeDataMap{}
		for _, key := range keys {
			data[key] = SpaceVolume{Id: key, Namespace: "_docker"}
		}
		return data
	}

	tests := []struct {
		name     string
		volumes  string
		data     VolumeDataMap
		edited   bool   // the template, since the last start
		oldName  string // proved, "" when not
		oldUser  string
		mayBeOld []string // the keys kept
	}{
		{"nothing to do", named, local("new-a", "bob-new-b"), false, "", "", nil},
		{"name", named, local("old-a", "bob-old-b"), false, "old", "bob", []string{"bob-old-b", "old-a"}},
		{"name, template edited alike", named, local("old-a", "bob-old-b"), true, "old", "bob", []string{"bob-old-b", "old-a"}},
		{"username", named, local("new-a", "al-new-b"), false, "new", "al", []string{"al-new-b"}},
		{"both", named, local("old-a", "al-old-b"), false, "", "", []string{"al-old-b", "old-a"}},
		{"two names", named, local("old-a", "bob-older-b"), false, "", "", []string{"bob-older-b", "old-a"}},
		{"one missing", named, local("old-a"), false, "", "", []string{"old-a"}},
		{"upper case", "volumes: {\"${{.space.name | toUpper}}-${{.space.name}}\": }", local("OLD-old"), false, "old", "bob", []string{"OLD-old"}},
		{"by condition", "volumes: {\"${{if eq .space.name \"new\"}}x${{else}}y${{end}}\": }", local("y"), false, "", "", []string{"y"}},
		{"volume removed", named, local("new-a", "bob-new-b", "extra"), true, "", "", nil},
		{"volume renamed", named, local("new-a", "bob-new-c"), true, "", "", nil},
		{"name no longer used", "volumes: {data: }", local("old-a"), true, "", "", nil},
		{"custom field", "volumes: {\"${{.space.name}}-${{.custom.kind}}\": }", local("new-was"), false, "", "", nil},
		{"variable", "volumes: {\"data-${{.var.kind}}\": }", local("data-was"), false, "", "", nil},
		{"name and custom field", "volumes: {\"${{.space.name}}-${{.custom.kind}}\": }", local("old-was"), false, "", "", []string{"old-was"}},
		{"nomad", "volumes:\n  - {id: \"${{.space.name}}\", name: n}\n", VolumeDataMap{"old": {Id: "old", Namespace: "default", Type: "csi"}}, false, "old", "bob", []string{"old"}},
		{"nomad namespace", "volumes:\n  - {id: v, name: n, namespace: \"${{.user.username}}\"}\n", VolumeDataMap{"v": {Id: "v", Namespace: "al", Type: "csi"}}, false, "", "", []string{"v"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			template := &Template{Volumes: tt.volumes, Hash: "now", CustomFields: []TemplateCustomField{{Name: "kind"}}}
			space := &Space{Name: "new", VolumeData: tt.data, TemplateHash: "now", CustomFields: []SpaceCustomField{{Name: "kind", Value: "is"}}}
			if tt.edited {
				space.TemplateHash = "then"
			}
			got, err := template.RecoverVolumeData(space, &User{Id: "u1", Username: "bob", Email: "bob@example.com"}, map[string]interface{}{"kind": "is"})
			if err != nil {
				t.Fatal(err)
			}
			name, user := "", ""
			if got.OldSpace != nil {
				name, user = got.OldSpace.Name, got.OldUser.Username
			}
			if name != tt.oldName || user != tt.oldUser || !slices.Equal(got.Unmatched, tt.mayBeOld) {
				t.Errorf("got %q %q %v, want %q %q %v", name, user, got.Unmatched, tt.oldName, tt.oldUser, tt.mayBeOld)
			}
		})
	}
}
