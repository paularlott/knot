package nomad

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util/rest"
)

func TestRenamedSpaceKeepsItsVolumes(t *testing.T) {
	// The volumes Nomad has: CSI ones by ID, host ones by name.
	csi, host := map[string]string{}, map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body struct {
			Volume  struct{ Name string }
			Volumes []struct{ ID, Name string }
		}
		json.NewDecoder(r.Body).Decode(&body)
		part := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
		switch {
		case r.URL.Path == "/v1/volumes":
			list := []map[string]string{}
			for name := range host {
				list = append(list, map[string]string{"Name": name, "ID": "id-" + name})
			}
			json.NewEncoder(w).Encode(list)
			return
		case r.URL.Path == "/v1/volume/host/create":
			host[body.Volume.Name] = true
		case r.Method == http.MethodDelete && part[1] == "host":
			delete(host, strings.TrimPrefix(part[2], "id-"))
		case r.Method == http.MethodDelete && part[1] == "csi":
			delete(csi, part[2])
		case part[1] == "csi":
			csi[part[2]] = body.Volumes[0].Name
		}
		fmt.Fprint(w, "{}")
	}))
	defer srv.Close()

	dbDir, err := os.MkdirTemp("", "knot-nomad-test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dbDir) })
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: dbDir}})
	model.SetRoleCache(nil)
	db := database.GetInstance()
	hc, err := rest.NewClient(srv.URL, "", false)
	if err != nil {
		t.Fatal(err)
	}
	client := &NomadClient{httpClient: hc, logger: log.WithGroup("nomad")}

	paths := t.TempDir()
	user := &model.User{Id: "user-admin", Username: "admin", Email: "a@example.com", Active: true, Roles: []string{model.RoleAdminUUID}}
	template := &model.Template{Id: "tmpl", Name: "t", Platform: model.PlatformNomad, Active: true, Volumes: `volumes:
  - {id: "${{ .space.name }}-csi", name: "${{ .space.name }}-disk", plugin_id: p, type: csi}
  - {id: "${{ .space.name }}-hid", name: "${{ .space.name }}-host", plugin_id: p, type: host}
paths:
  - ` + paths + "/${{ .space.name }}\n"}
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}

	create := func(name string) string {
		space := model.NewSpace(name, "", user.Id, template.Id, "bash", &[]model.AltNameEntry{}, "", "", nil)
		if err := db.SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteSpace(space) })
		return space.Id
	}
	get := func(id string) *model.Space {
		space, err := db.GetSpace(id)
		if err != nil {
			t.Fatal(err)
		}
		return space
	}
	// start makes the volumes and returns the sources in the space's job.
	start := func(id string) []string {
		t.Helper()
		if err := client.CreateSpaceVolumes(user, template, get(id), nil); err != nil {
			t.Fatal(err)
		}
		space := get(id)
		var job map[string]interface{}
		if err := json.Unmarshal([]byte(strings.ReplaceAll(`{"TaskGroups": [{
			"Volumes": {"a": {"Type": "csi", "Source": "NAME-csi"}, "b": {"Type": "host", "Source": "NAME-host"}, "c": {"Type": "csi", "Source": "NAME-external"}},
			"Tasks": [{"Config": {"volumes": ["`+paths+`/NAME:/x", "local/f:/f"], "mount": [{"type": "bind", "source": "`+paths+`/NAME/sub"}]}}, {}]
		}, {}]}`, "NAME", space.Name)), &job); err != nil {
			t.Fatal(err)
		}
		if err := resolveNomadVolumes(job, template, space, user, nil); err != nil {
			t.Fatal(err)
		}
		group := job["TaskGroups"].([]interface{})[0].(map[string]interface{})
		volumes := group["Volumes"].(map[string]interface{})
		task := group["Tasks"].([]interface{})[0].(map[string]interface{})["Config"].(map[string]interface{})
		var sources []string
		for _, name := range []string{"a", "b", "c"} {
			sources = append(sources, volumes[name].(map[string]interface{})["Source"].(string))
		}
		for _, bind := range task["volumes"].([]interface{}) {
			sources = append(sources, bind.(string))
		}
		return append(sources, task["mount"].([]interface{})[0].(map[string]interface{})["source"].(string))
	}
	want := func(got []string, csi, host, external, folder string) {
		t.Helper()
		folder = filepath.Join(paths, folder)
		if want := []string{csi, host, external, folder + ":/x", "local/f:/f", folder + "/sub"}; !slices.Equal(got, want) {
			t.Errorf("sources = %v, want %v", got, want)
		}
	}

	first := create("old")
	want(start(first), "old-csi", "old-host", "old-external", "old")
	space := get(first)
	space.Name = "new"
	if err := service.GetSpaceService().UpdateSpace(space, user); err != nil {
		t.Fatal(err)
	}
	want(start(first), "old-csi", "old-host", "new-external", "old")
	if len(csi) != 1 || len(host) != 1 {
		t.Errorf("volumes = %v %v", csi, host)
	}

	second := create("old")
	want(start(second), "old-csi-"+second, "old-host-"+second, "old-external", "old-"+second)
	if got := csi["old-csi-"+second]; got != "old-disk-"+second {
		t.Errorf("the second CSI volume is called %q", got)
	}
	if err := client.DeleteSpaceVolumes(get(second)); err != nil {
		t.Fatal(err)
	}
	if csi["old-csi"] != "old-disk" || !host["old-host"] || len(csi) != 1 || len(host) != 1 {
		t.Errorf("volumes = %v %v", csi, host)
	}
	if err := client.DeleteSpaceVolumes(get(first)); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(paths); len(csi)+len(host)+len(left) != 0 {
		t.Errorf("left: %v %v %v", csi, host, left)
	}

	// Renamed by a version that didn't match the volumes to the name, and
	// recorded a host volume by the ID in the spec.
	legacy := create("before")
	start(legacy)
	space = get(legacy)
	space.Name = "after"
	data := space.VolumeData["before-hid"]
	data.Id = "before-hid"
	space.VolumeData["before-hid"] = data
	if err := db.SaveSpace(space, []string{"Name", "VolumeData"}); err != nil {
		t.Fatal(err)
	}
	want(start(legacy), "before-csi", "before-host", "after-external", "before")
	if len(csi) != 1 || len(host) != 1 {
		t.Errorf("volumes = %v %v", csi, host)
	}

	// Volumes another space has as well go with the last of them. It recorded
	// the host volume as earlier versions did.
	other := create("other")
	space = get(other)
	space.VolumeData = get(legacy).VolumeData
	space.VolumeData["after-hid"] = model.SpaceVolume{Id: "after-hid", Namespace: space.VolumeData["after-hid"].Namespace, Type: "host"}
	if err := db.SaveSpace(space, []string{"VolumeData"}); err != nil {
		t.Fatal(err)
	}
	if err := client.DeleteSpaceVolumes(get(legacy)); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(paths); len(csi) != 1 || len(host) != 1 || len(left) != 1 {
		t.Errorf("deleted another space's: %v %v %v", csi, host, left)
	}
	space = get(other)
	space.VolumeData["after-hid"] = model.SpaceVolume{Id: "before-host", Namespace: space.VolumeData["after-hid"].Namespace, Type: "host"}
	if err := client.DeleteSpaceVolumes(space); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(paths); len(csi)+len(host)+len(left) != 0 {
		t.Errorf("left: %v %v %v", csi, host, left)
	}
}
