package model

import (
	"maps"
	"testing"

	"github.com/paularlott/knot/internal/config"
)

// A template whose volumes hold only comments has none, when its spaces are
// started, renamed and deleted.
func TestCommentsOnlyVolumes(t *testing.T) {
	config.SetServerConfig(&config.ServerConfig{})
	space, user := &Space{Name: "old"}, &User{Id: "u1", Username: "paul"}
	for _, volumes := range []string{"", "# none", "# none\n\n# at all\n", "---\n# none\n", "# none\n---\n...\n"} {
		template := &Template{Volumes: volumes}
		if got, err := LoadVolumesFromYaml(volumes, template, space, user, nil); err != nil || len(got.Volumes) != 0 {
			t.Errorf("%q: LoadVolumesFromYaml: %v, %v", volumes, got, err)
		}
		if got, err := LoadLocalStorageFromYaml(volumes, template, space, user, nil); err != nil || len(got.Volumes) != 0 || len(got.Paths) != 0 {
			t.Errorf("%q: LoadLocalStorageFromYaml: %v, %v", volumes, got, err)
		}
		if got, err := LoadManagedPathsFromYaml(volumes, template, space, user, nil); err != nil || len(got.Paths) != 0 {
			t.Errorf("%q: LoadManagedPathsFromYaml: %v, %v", volumes, got, err)
		}

		data := VolumeDataMap{"gone": {Id: "gone"}}
		got, err := template.RenameVolumeData(&Space{Name: "old", VolumeData: data}, &Space{Name: "new"}, user, user, nil)
		if err != nil || !maps.Equal(got, data) {
			t.Errorf("%q: RenameVolumeData: %v, %v", volumes, got, err)
		}
		if _, err := template.RecoverVolumeData(&Space{Name: "old", VolumeData: data}, user, nil); err != nil {
			t.Errorf("%q: RecoverVolumeData: %v", volumes, err)
		}
	}
}
