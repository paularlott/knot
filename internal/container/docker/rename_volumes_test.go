package docker

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util/rest"
)

// fakeDocker is the part of the Docker API a space's start uses. As the real
// one does, creating a volume that exists answers with that volume.
type fakeDocker struct {
	mu      sync.Mutex
	volumes map[string]string // name to the data written to it
	binds   chan []string     // of each container created
}

func (f *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/v1.41")
	reply := func(code int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(body)
	}
	switch {
	case r.Method == http.MethodPost && path == "/volumes/create":
		var req volumeCreateRequest
		json.NewDecoder(r.Body).Decode(&req)
		if _, ok := f.volumes[req.Name]; !ok {
			f.volumes[req.Name] = ""
		}
		reply(http.StatusCreated, volumeCreateResponse{Name: req.Name})
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/volumes/"):
		delete(f.volumes, strings.TrimPrefix(path, "/volumes/"))
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && path == "/containers/create":
		var req containerCreateRequest
		json.NewDecoder(r.Body).Decode(&req)
		f.binds <- req.HostConfig.Binds
		reply(http.StatusInternalServerError, map[string]string{"message": "enough"})
	case r.Method == http.MethodPost && path == "/images/create":
		reply(http.StatusOK, map[string]string{"status": "done"})
	default:
		reply(http.StatusNotFound, map[string]string{"message": "not found"})
	}
}

func (f *fakeDocker) names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	names := []string{}
	for name := range f.volumes {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (f *fakeDocker) write(t *testing.T, name, data string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.volumes[name]; !ok {
		t.Fatalf("no volume %q in %v", name, f.volumes)
	}
	f.volumes[name] = data
}

var testRoot string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "knot-docker-test")
	if err != nil {
		panic(err)
	}
	testRoot = dir
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// renameEnv is a client on a fake Docker, with a database and an owner.
type renameEnv struct {
	*fakeDocker
	t      *testing.T
	client *DockerClient
	db     database.DbDriver
	user   *model.User
	paths  string
}

func newRenameEnv(t *testing.T) *renameEnv {
	t.Helper()
	config.SetServerConfig(&config.ServerConfig{
		BadgerDB: config.BadgerDBConfig{Enabled: true, Path: filepath.Join(testRoot, "db")},
	})
	model.SetRoleCache(nil)

	fake := &fakeDocker{volumes: map[string]string{}, binds: make(chan []string, 10)}
	dir, err := os.MkdirTemp("/tmp", "knot-rn")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", dir+"/d.sock")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(fake)
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	hc, err := rest.NewUnixSocketClient("unix://" + dir + "/d.sock")
	if err != nil {
		t.Fatal(err)
	}

	env := &renameEnv{
		fakeDocker: fake, t: t, db: database.GetInstance(), paths: t.TempDir(),
		client: &DockerClient{httpClient: hc, Logger: log.WithGroup("docker")},
		user:   &model.User{Id: "user-admin", Username: "admin", Email: "admin@example.com", Active: true, Roles: []string{model.RoleAdminUUID}},
	}
	if err := env.db.SaveUser(env.user, nil); err != nil {
		t.Fatal(err)
	}
	return env
}

func (e *renameEnv) template(volumes string) *model.Template {
	e.t.Helper()
	template := &model.Template{Id: "tmpl-" + strings.ReplaceAll(e.t.Name(), "/", "-"), Name: "t", Platform: model.PlatformDocker, Active: true,
		Job: "image: test\nvolumes:\n  - ${{ .space.name }}-configs:/configs\n  - " + e.paths + "/${{ .space.name }}:/work\n", Volumes: volumes}
	template.UpdateHash()
	if err := e.db.SaveTemplate(template, nil); err != nil {
		e.t.Fatal(err)
	}
	return template
}

func (e *renameEnv) space(name string, template *model.Template) string {
	e.t.Helper()
	space := model.NewSpace(name, "", e.user.Id, template.Id, "bash", &[]model.AltNameEntry{}, "", "", nil)
	if err := e.db.SaveSpace(space, nil); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { e.db.DeleteSpace(space) })
	return space.Id
}

func (e *renameEnv) get(id string) *model.Space {
	e.t.Helper()
	space, err := e.db.GetSpace(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return space
}

func (e *renameEnv) rename(id, name string) {
	e.t.Helper()
	space := e.get(id)
	space.Name = name
	if err := service.GetSpaceService().UpdateSpace(space, e.user); err != nil {
		e.t.Fatalf("rename to %s: %v", name, err)
	}
}

// start makes the space's volumes, and returns what its container mounts.
func (e *renameEnv) start(id string, template *model.Template) []string {
	e.t.Helper()
	space := e.get(id)
	if err := e.client.CreateSpaceVolumes(e.user, template, space, nil); err != nil {
		e.t.Fatalf("CreateSpaceVolumes: %v", err)
	}
	if err := e.client.CreateSpaceJob(e.user, template, space, nil); err != nil {
		e.t.Fatalf("CreateSpaceJob: %v", err)
	}
	var binds []string
	select {
	case binds = <-e.binds:
	case <-time.After(10 * time.Second):
		e.t.Fatal("no container was created")
	}
	for deadline := time.Now().Add(10 * time.Second); e.get(id).IsPending; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatal("space is still pending")
		}
	}
	return binds
}

func (e *renameEnv) remove(id string) {
	e.t.Helper()
	if err := e.client.DeleteSpaceVolumes(e.get(id)); err != nil {
		e.t.Fatalf("DeleteSpaceVolumes: %v", err)
	}
}

func (e *renameEnv) spec() string {
	return "volumes:\n  ${{ .space.name }}-configs:\npaths:\n  - " + e.paths + "/${{ .space.name }}\n"
}

// A renamed space keeps its volume and folder, with what is in them.
func TestRenamedSpaceKeepsItsVolumes(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template(e.spec())
	id := e.space("old", template)
	e.start(id, template)
	e.write(t, "old-configs", "precious")
	file := filepath.Join(e.paths, "old", "file")
	if err := os.WriteFile(file, []byte("precious"), 0644); err != nil {
		t.Fatal(err)
	}

	e.rename(id, "new")
	binds := e.start(id, template)

	if got := e.volumes["old-configs"]; got != "precious" {
		t.Errorf("the volume's data is gone: %v", e.volumes)
	}
	if _, err := os.Stat(file); err != nil {
		t.Errorf("the folder's file is gone: %v", err)
	}
	if want := []string{"old-configs:/configs", e.paths + "/old:/work"}; !slices.Equal(binds, want) {
		t.Errorf("binds = %v, want %v", binds, want)
	}
	if got := e.names(); !slices.Equal(got, []string{"old-configs"}) {
		t.Errorf("volumes = %v", got)
	}

	e.remove(id)
	if got := e.names(); len(got) != 0 {
		t.Errorf("volumes left after delete: %v", got)
	}
	if _, err := os.Stat(filepath.Dir(file)); !os.IsNotExist(err) {
		t.Errorf("folder left after delete: %v", err)
	}
}

func (e *renameEnv) wantVolumes(want ...string) {
	e.t.Helper()
	if got := e.names(); !slices.Equal(got, want) {
		e.t.Errorf("volumes = %v, want %v", got, want)
	}
}

func (e *renameEnv) wantBinds(got []string, volume, folder string) {
	e.t.Helper()
	if want := []string{volume + ":/configs", filepath.Join(e.paths, folder) + ":/work"}; !slices.Equal(got, want) {
		e.t.Errorf("binds = %v, want %v", got, want)
	}
}

func TestRenameAgain(t *testing.T) {
	for name, names := range map[string][]string{
		"twice":              {"mid", "new"},
		"back":               {"mid", "old"},
		"case":               {"OLD"},
		"started in between": {"mid", "*", "new"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRenameEnv(t)
			template := e.template(e.spec())
			id := e.space("old", template)
			e.start(id, template)
			e.write(t, "old-configs", "precious")
			for _, name := range names {
				if name == "*" {
					e.start(id, template)
				} else {
					e.rename(id, name)
				}
			}
			e.wantBinds(e.start(id, template), "old-configs", "old")
			e.wantVolumes("old-configs")
			if e.volumes["old-configs"] != "precious" {
				t.Error("the data is gone")
			}
			if got := len(e.get(id).VolumeData); got != 2 {
				t.Errorf("%d entries, want 2: %v", got, e.get(id).VolumeData)
			}
			e.remove(id)
			e.wantVolumes()
		})
	}
}

func TestRenameWithoutVolumes(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template(e.spec())
	id := e.space("old", template)
	e.rename(id, "new")
	e.wantBinds(e.start(id, template), "new-configs", "new")
	e.wantVolumes("new-configs")

	// A spec that can't be read stops no rename of a space with no volumes.
	broken := e.template("volumes: ${{ .nope")
	id = e.space("other", broken)
	e.rename(id, "another")
}

// A space that takes a renamed one's old name gets its own volume and folder.
func TestOldNameTakenByAnotherSpace(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template(e.spec())
	first := e.space("old", template)
	e.start(first, template)
	e.write(t, "old-configs", "precious")
	e.rename(first, "new")

	second := e.space("old", template)
	own := "old-configs-" + second
	e.wantBinds(e.start(second, template), own, "old-"+second)
	e.wantBinds(e.start(second, template), own, "old-"+second)
	e.wantBinds(e.start(first, template), "old-configs", "old")
	e.wantVolumes("old-configs", own)

	// It keeps them when renamed itself, and a third takes the name.
	e.rename(second, "second")
	e.wantBinds(e.start(second, template), own, "old-"+second)
	third := e.space("old", template)
	e.wantBinds(e.start(third, template), "old-configs-"+third, "old-"+third)

	e.remove(second)
	e.remove(third)
	e.wantVolumes("old-configs")
	if e.volumes["old-configs"] != "precious" {
		t.Error("the data is gone")
	}
	if _, err := os.Stat(filepath.Join(e.paths, "old")); err != nil {
		t.Error(err)
	}
	e.remove(first)
	e.wantVolumes()
	if left, _ := os.ReadDir(e.paths); len(left) != 0 {
		t.Errorf("folders left: %v", left)
	}
}

// Spaces whose templates name the same fixed volume still share it.
func TestFixedVolumeNameIsShared(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template("volumes:\n  shared:\n  ${{ .space.name }}-configs:\n")
	a, b := e.space("aa", template), e.space("bb", template)
	e.start(a, template)
	e.rename(a, "cc")
	e.start(b, template)
	e.wantVolumes("aa-configs", "bb-configs", "shared")
}

// Only the name moves entries: what else no longer names a volume still
// deletes it at the next start, by its real name.
func TestTemplateEditedAroundRename(t *testing.T) {
	t.Run("volume dropped", func(t *testing.T) {
		e := newRenameEnv(t)
		id := e.space("old", e.template(e.spec()))
		e.start(id, e.template(e.spec()))
		e.rename(id, "new")
		if err := e.client.CreateSpaceVolumes(e.user, e.template(""), e.get(id), nil); err != nil {
			t.Fatal(err)
		}
		e.wantVolumes()
		if left, _ := os.ReadDir(e.paths); len(left) != 0 {
			t.Errorf("folders left: %v", left)
		}
	})
	t.Run("volume added", func(t *testing.T) {
		e := newRenameEnv(t)
		id := e.space("old", e.template(e.spec()))
		e.start(id, e.template(e.spec()))
		e.rename(id, "new")
		e.start(id, e.template("volumes:\n  ${{ .space.name }}-extra:\n  ${{ .space.name }}-configs:\n"))
		e.wantVolumes("new-extra", "old-configs")
	})
	t.Run("old name written out", func(t *testing.T) {
		e := newRenameEnv(t)
		id := e.space("old", e.template(e.spec()))
		e.start(id, e.template(e.spec()))
		e.write(t, "old-configs", "precious")
		e.rename(id, "new")
		if err := e.client.CreateSpaceVolumes(e.user, e.template("volumes:\n  old-configs:\npaths: ["+e.paths+"/old]\n"), e.get(id), nil); err != nil {
			t.Fatal(err)
		}
		e.wantVolumes("old-configs")
		if e.volumes["old-configs"] != "precious" {
			t.Error("the data is gone")
		}
		if _, err := os.Stat(filepath.Join(e.paths, "old")); err != nil {
			t.Error(err)
		}
	})
	t.Run("old name added", func(t *testing.T) {
		e := newRenameEnv(t)
		id := e.space("old", e.template(e.spec()))
		e.start(id, e.template(e.spec()))
		e.rename(id, "new")
		e.start(id, e.template("volumes:\n  old-configs:\n  ${{ .space.name }}-configs:\n"))
		e.wantVolumes("old-configs", "old-configs-"+id)
	})
	t.Run("custom field changed", func(t *testing.T) {
		e := newRenameEnv(t)
		template := e.template("volumes:\n  ${{ .space.name }}-${{ .custom.f }}-configs:\n  ${{ .space.name }}-configs:\n")
		template.CustomFields = []model.TemplateCustomField{{Name: "f"}}
		if err := e.db.SaveTemplate(template, nil); err != nil {
			t.Fatal(err)
		}
		id := e.space("old", template)
		space := e.get(id)
		space.CustomFields = []model.SpaceCustomField{{Name: "f", Value: "a"}}
		e.db.SaveSpace(space, nil)
		e.start(id, template)
		space = e.get(id)
		space.Name = "new"
		space.CustomFields[0].Value = "b"
		if err := service.GetSpaceService().UpdateSpace(space, e.user); err != nil {
			t.Fatal(err)
		}
		e.start(id, template)
		e.wantVolumes("new-b-configs", "old-configs")
	})
}

// A rename is refused, and nothing changed, when the volumes can't be matched.
func TestRenameRefusedWhenVolumesCannotBeMatched(t *testing.T) {
	for name, volumes := range map[string]string{
		"unreadable":     "volumes:\n  ${{ .space.name }-configs:\n",
		"not YAML":       "volumes: [",
		"new name only":  "volumes:\n  ${{ .space.name }}-configs:\n  new-configs:\n",
		"fewer for name": "volumes:\n${{ if eq .space.name \"old\" }}  old-configs:\n${{ end }}  other:\n",
	} {
		t.Run(name, func(t *testing.T) {
			e := newRenameEnv(t)
			id := e.space("old", e.template(e.spec()))
			e.start(id, e.template(e.spec()))
			e.template(volumes)
			space := e.get(id)
			space.Name = "new"
			if err := service.GetSpaceService().UpdateSpace(space, e.user); err == nil || !strings.Contains(err.Error(), "without losing its volumes") {
				t.Errorf("err = %v", err)
			}
			if got := e.get(id); got.Name != "old" || got.VolumeData["old-configs"].Id != "old-configs" {
				t.Errorf("changed to %s %v", got.Name, got.VolumeData)
			}
		})
	}
}

// A rename while a start makes the volumes loses neither.
func TestRenameDuringStart(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template(e.spec())
	id := e.space("old", template)
	starting := e.get(id)
	editing := e.get(id)
	e.rename(id, "new")
	if err := e.client.CreateSpaceVolumes(e.user, template, starting, nil); err != nil {
		t.Fatal(err)
	}
	if starting.Name != "new" {
		t.Errorf("the start goes on as %q", starting.Name)
	}
	e.write(t, "old-configs", "precious")

	// An edit read before the volumes were made doesn't lose them either.
	editing.Name = "newer"
	if err := service.GetSpaceService().UpdateSpace(editing, e.user); err != nil {
		t.Fatal(err)
	}
	e.wantBinds(e.start(id, template), "old-configs", "old")
	if e.volumes["old-configs"] != "precious" {
		t.Error("the data is gone")
	}
}

// Deleting a space names it after its ID, which must not move its volumes.
func TestDeletedSpaceKeepsItsKeys(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template(e.spec())
	id := e.space("old", template)
	e.start(id, template)
	e.rename(id, "new")
	deleting := e.get(id)
	deleted := e.get(id)
	deleted.IsDeleted, deleted.Name = true, id
	if err := e.db.SaveSpace(deleted, []string{"IsDeleted", "Name", "UpdatedAt"}); err != nil {
		t.Fatal(err)
	}
	if err := service.SaveSpaceVolumes(deleting); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.get(id).VolumeData["new-configs"]; !ok {
		t.Errorf("entries moved: %v", e.get(id).VolumeData)
	}
	if err := e.client.DeleteSpaceVolumes(deleting); err != nil {
		t.Fatal(err)
	}
	e.wantVolumes()
}

func TestCleanupUsesRealNames(t *testing.T) {
	e := newRenameEnv(t)
	e.volumes = map[string]string{"old-configs": "", "legacy": "", "new-configs": "another's"}
	folder := filepath.Join(e.paths, "old")
	os.Mkdir(folder, 0755)
	if err := e.client.CleanupSpaceArtifacts(&model.Space{VolumeData: model.VolumeDataMap{
		"new-configs":                 {Id: "old-configs", Namespace: "_docker"},
		"legacy":                      {Namespace: "_docker"},
		filepath.Join(e.paths, "new"): {Id: folder, Namespace: "_path", Type: "path"},
	}}); err != nil {
		t.Fatal(err)
	}
	e.wantVolumes("new-configs")
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Errorf("folder left: %v", err)
	}
}

// Folders inside one another stay so, and binds to a folder inside a managed
// path follow it.
func TestNestedPathsFollowRename(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template("paths:\n  - " + e.paths + "/${{ .space.name }}/sub\n  - " + e.paths + "/${{ .space.name }}\n")
	template.Job = "image: test\nvolumes:\n  - " + e.paths + "/${{ .space.name }}/sub:/sub\n  - " + e.paths + "/${{ .space.name }}/other/x:/x:ro\n"
	if err := e.db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	want := func(binds []string, folder string) {
		t.Helper()
		if want := []string{e.paths + "/" + folder + "/sub:/sub", e.paths + "/" + folder + "/other/x:/x:ro"}; !slices.Equal(binds, want) {
			t.Errorf("binds = %v, want %v", binds, want)
		}
	}
	first := e.space("old", template)
	want(e.start(first, template), "old")
	e.rename(first, "new")
	want(e.start(first, template), "old")
	second := e.space("old", template)
	want(e.start(second, template), "old-"+second)
	e.remove(second)
	if _, err := os.Stat(e.paths + "/old/sub"); err != nil {
		t.Error(err)
	}
	e.remove(first)
	if left, _ := os.ReadDir(e.paths); len(left) != 0 {
		t.Errorf("folders left: %v", left)
	}
}

// A space renamed by an earlier version, and not started since, still has its
// old keys: giving it its old name back before it starts saves its volumes.
func TestRenamedByEarlierVersion(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template(e.spec())
	id := e.space("old", template)
	e.start(id, template)
	space := e.get(id)
	space.Name = "new"
	if err := e.db.SaveSpace(space, []string{"Name"}); err != nil {
		t.Fatal(err)
	}
	e.rename(id, "old")
	e.rename(id, "new")
	e.wantBinds(e.start(id, template), "old-configs", "old")
	e.wantVolumes("old-configs")
}

// oldRename renames a space as versions before 0.49 did, leaving its volume
// data under the old name.
func (e *renameEnv) oldRename(id, name string) {
	e.t.Helper()
	space := e.get(id)
	space.Name = name
	if err := e.db.SaveSpace(space, []string{"Name"}); err != nil {
		e.t.Fatal(err)
	}
}

// shareVolumes gives second the volumes of first, as versions before 0.49 did
// when it was started with the old name of first.
func (e *renameEnv) shareVolumes(first, second string) {
	e.t.Helper()
	space := e.get(second)
	space.VolumeData = e.get(first).VolumeData
	if err := e.db.SaveSpace(space, []string{"VolumeData"}); err != nil {
		e.t.Fatal(err)
	}
}

func TestStartAfterEarlierVersionRename(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template(e.spec())
	id := e.space("old", template)
	e.start(id, template)
	e.write(t, "old-configs", "precious")
	e.oldRename(id, "new")
	for range 2 {
		e.wantBinds(e.start(id, template), "old-configs", "old")
	}
	e.wantVolumes("old-configs")
	if e.volumes["old-configs"] != "precious" {
		t.Error("the data is gone")
	}
	e.remove(id)
	e.wantVolumes()
}

// With a custom field changed as well the old name can't be proved: nothing is
// deleted until the space is.
func TestUnprovenRenameKeepsVolumes(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template("volumes:\n  ${{ .space.name }}-configs:\n  ${{ .space.name }}-${{ .custom.kind }}:\n")
	id := e.space("old", template)
	set := func(name, kind string) {
		space := e.get(id)
		space.Name, space.CustomFields = name, []model.SpaceCustomField{{Name: "kind", Value: kind}}
		if err := e.db.SaveSpace(space, []string{"Name", "CustomFields"}); err != nil {
			t.Fatal(err)
		}
	}
	set("old", "a")
	e.start(id, template)
	set("new", "b")
	for range 2 {
		e.start(id, template)
		e.wantVolumes("new-b", "new-configs", "old-a", "old-configs")
	}
	e.remove(id)
	e.wantVolumes()
}

// A space made since with the old name has the volume by now, and keeps it.
func TestOldNameTakenBeforeUpgrade(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template(e.spec())
	first := e.space("old", template)
	e.start(first, template)
	e.oldRename(first, "new")
	second := e.space("old", template)
	e.shareVolumes(first, second)
	e.write(t, "old-configs", "second's")

	e.wantBinds(e.start(first, template), "new-configs", "new")
	e.wantBinds(e.start(second, template), "old-configs", "old")
	e.wantVolumes("new-configs", "old-configs")
	e.remove(first)
	e.wantVolumes("old-configs")
	if e.volumes["old-configs"] != "second's" {
		t.Error("the other space's data is gone")
	}
}

// A volume dropped from the template, or named by a custom field that changed,
// is still deleted.
func TestTemplateEditStillDeletesVolumes(t *testing.T) {
	e := newRenameEnv(t)
	const configs = "volumes:\n  ${{ .space.name }}-configs:\n"
	template := e.template(configs + "  ${{ .space.name }}-logs:\n  extra:\n  data-${{ .custom.kind }}:\n")
	id := e.space("web", template)
	set := func(kind string) {
		space := e.get(id)
		space.CustomFields = []model.SpaceCustomField{{Name: "kind", Value: kind}}
		if err := e.db.SaveSpace(space, []string{"CustomFields"}); err != nil {
			t.Fatal(err)
		}
	}
	set("a")
	e.start(id, template)
	e.wantVolumes("data-a", "extra", "web-configs", "web-logs")
	set("b")
	e.start(id, template)
	e.wantVolumes("data-b", "extra", "web-configs", "web-logs")
	template = e.template(configs + "  ${{ .space.name }}-store:\n")
	e.start(id, template)
	e.wantVolumes("web-configs", "web-store")
}

// A merged map has no order to match volumes by, but the space still starts.
func TestMergedVolumesStart(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template("x: &x {\"${{ .space.name }}-configs\": }\nvolumes: {<<: *x}\n")
	id := e.space("old", template)
	e.start(id, template)
	e.start(id, template)
	e.wantVolumes("old-configs")
	e.oldRename(id, "new")
	e.start(id, template)
	e.wantVolumes("new-configs", "old-configs")
}

func (e *renameEnv) exists(path string, want bool) {
	e.t.Helper()
	if _, err := os.Stat(filepath.Join(e.paths, path)); (err == nil) != want {
		e.t.Errorf("%s: %v, want it there: %v", path, err, want)
	}
}

// Two spaces came to share a volume and folder on an earlier version. Deleting
// the renamed one leaves them to the other, whose deletion deletes them.
func TestDeleteLeavesVolumesOfAnotherSpace(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template(e.spec())
	first := e.space("old", template)
	e.start(first, template)
	e.oldRename(first, "new")
	second := e.space("old", template)
	e.shareVolumes(first, second)

	e.remove(first)
	e.wantVolumes("old-configs")
	e.exists("old", true)
	if got := e.get(first).VolumeData; len(got) != 0 {
		t.Errorf("the deleted space still has %v", got)
	}
	e.wantBinds(e.start(second, template), "old-configs", "old")
	e.remove(second)
	e.wantVolumes()
	e.exists("old", false)
}

// Volumes templates share go with the last space to have them, however the
// spaces stop using them, and also when they are deleted together.
func TestLastSpaceDeletesSharedVolumes(t *testing.T) {
	e := newRenameEnv(t)
	own := "volumes:\n  ${{ .space.name }}-configs:\n"
	shared := own + "  shared:\npaths:\n  - " + e.paths + "/shared\n"
	template := e.template(shared)
	first, second := e.space("one", template), e.space("two", template)
	e.start(first, template)
	e.start(second, template)

	edited := e.template(own)
	e.start(first, edited)
	e.wantVolumes("one-configs", "shared", "two-configs")
	e.exists("shared", true)
	e.start(second, edited)
	e.wantVolumes("one-configs", "two-configs")
	e.exists("shared", false)

	template = e.template(shared)
	for range 20 {
		var wg sync.WaitGroup
		for _, id := range []string{first, second} {
			e.start(id, template)
		}
		for _, id := range []string{first, second} {
			space := e.get(id)
			wg.Go(func() {
				if err := e.client.DeleteSpaceVolumes(space); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		e.wantVolumes()
		e.exists("shared", false)
	}

	// A deleted space, or one elsewhere, holds nothing.
	for field, change := range map[string]func(*model.Space){
		"IsDeleted": func(space *model.Space) { space.IsDeleted = true },
		"NodeId":    func(space *model.Space) { space.NodeId = "elsewhere" },
	} {
		e.start(first, template)
		e.start(second, template)
		space := e.get(first)
		space.NodeId = "here"
		if err := e.db.SaveSpace(space, []string{"NodeId"}); err != nil {
			t.Fatal(err)
		}
		space = e.get(second)
		change(space)
		if err := e.db.SaveSpace(space, []string{field}); err != nil {
			t.Fatal(err)
		}
		e.remove(first)
		e.wantVolumes("two-configs")
		e.remove(second)
		space = e.get(second)
		space.IsDeleted, space.NodeId = false, ""
		if err := e.db.SaveSpace(space, []string{"IsDeleted", "NodeId"}); err != nil {
			t.Fatal(err)
		}
	}
}

// Podman's volumes are not Docker's, though they are recorded alike.
func TestSameVolumeInAnotherRuntime(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template("volumes:\n  shared:\n  ${{ .space.name }}-configs:\n")
	first := e.space("one", template)
	e.start(first, template)
	podman := *template
	podman.Id, podman.Platform = template.Id+"-podman", model.PlatformPodman
	if err := e.db.SaveTemplate(&podman, nil); err != nil {
		t.Fatal(err)
	}
	second := e.get(e.space("two", &podman))
	second.VolumeData = model.VolumeDataMap{"shared": {Id: "shared", Namespace: "_docker"}}
	if err := e.db.SaveSpace(second, []string{"VolumeData"}); err != nil {
		t.Fatal(err)
	}
	e.remove(first)
	e.wantVolumes()
}

// Deleting a folder leaves the folder another space has inside it.
func TestDeleteLeavesFolderInside(t *testing.T) {
	e := newRenameEnv(t)
	outer := e.template("volumes:\n  ${{ .space.name }}-configs:\npaths:\n  - " + e.paths + "/old\n")
	first := e.space("one", outer)
	e.start(first, outer)
	second := e.get(e.space("two", outer))
	inner := filepath.Join(e.paths, "old", "a", "inner")
	second.VolumeData = model.VolumeDataMap{inner: {Id: inner, Namespace: "_path", Type: "path"}}
	if err := e.db.SaveSpace(second, []string{"VolumeData"}); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{inner, filepath.Join(e.paths, "old", "b")} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	e.remove(first)
	e.exists("old/a/inner/file", true)
	e.exists("old/b", false)
	e.remove(second.Id)
	e.exists("old/a/inner", false)
}

// A volume kept as it may be from before a rename isn't given to a space that
// takes the name, and is used again once it can be matched.
func TestKeptVolumeIsReserved(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template("volumes:\n  ${{ .space.name }}-${{ .custom.kind }}:\npaths:\n  - " + e.paths + "/${{ .space.name }}-${{ .custom.kind }}\n")
	template.Job = "image: test\nvolumes:\n  - ${{ .space.name }}-${{ .custom.kind }}:/configs\n  - " + e.paths + "/${{ .space.name }}-${{ .custom.kind }}:/work\n"
	template.UpdateHash()
	if err := e.db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	set := func(id, name, kind string) {
		space := e.get(id)
		space.Name, space.CustomFields = name, []model.SpaceCustomField{{Name: "kind", Value: kind}}
		if err := e.db.SaveSpace(space, []string{"Name", "CustomFields"}); err != nil {
			t.Fatal(err)
		}
	}
	first := e.space("old", template)
	set(first, "old", "a")
	e.start(first, template)
	e.write(t, "old-a", "precious")
	set(first, "new", "b")
	for range 2 {
		e.wantBinds(e.start(first, template), "new-b", "new-b")
		e.wantVolumes("new-b", "old-a")
	}

	second := e.space("old", template)
	set(second, "old", "a")
	e.wantBinds(e.start(second, template), "old-a-"+second, "old-a-"+second)
	e.remove(second)
	e.wantVolumes("new-b", "old-a")

	set(first, "new", "a")
	e.wantBinds(e.start(first, template), "old-a", "old-a")
	e.wantVolumes("old-a")
	e.exists("new-b", false)
	if e.volumes["old-a"] != "precious" {
		t.Error("the data is gone")
	}

	// Kept again, and there until the space is deleted, whatever the template.
	set(first, "newer", "b")
	e.start(first, template)
	e.wantVolumes("newer-b", "old-a")
	template = e.template("volumes:\n  ${{ .space.name }}-configs:\n")
	e.start(first, template)
	e.wantVolumes("newer-configs", "old-a")
	e.exists("old-a", true)
	e.remove(first)
	e.wantVolumes()
	e.exists("old-a", false)
}

// Nor is one of a space renamed on an earlier version that hasn't started yet.
func TestOldNameTakenBeforeRecovery(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template(e.spec())
	first := e.space("old", template)
	e.start(first, template)
	e.oldRename(first, "new")
	second := e.space("old", template)
	e.wantBinds(e.start(second, template), "old-configs-"+second, "old-"+second)
	e.wantBinds(e.start(first, template), "old-configs", "old")
}

// A bind of a volume the template doesn't declare is the template's fault, and
// reported as such.
func TestUndeclaredVolumeRefusesStart(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template("volumes:\n  other:\n")
	space := e.get(e.space("web", template))
	err := e.client.CreateSpaceJob(e.user, template, space, nil)
	if !service.IsStartRefused(err) || !strings.Contains(err.Error(), `undeclared named volume "web-configs"`) {
		t.Errorf("err = %v", err)
	}
}

// localDisks has the paths for which local is true be on the server's own disks.
func localDisks(t *testing.T, local func(path string) (bool, error)) {
	t.Helper()
	was := container.LocalDisk
	t.Cleanup(func() { container.LocalDisk = was })
	container.LocalDisk = local
}

// A folder on storage that servers share goes with the last space to have it,
// whichever servers and zones those are on, and however it stops using it. One
// of the same name on another server's own disk is another.
func TestPathOfSpaceOnAnotherServer(t *testing.T) {
	onShared := func(path string) (bool, error) { _, err := os.Stat(path); return false, err }
	onLocal := func(path string) (bool, error) { _, err := os.Stat(path); return true, err }
	for name, tc := range map[string]struct {
		local                func(string) (bool, error)
		other                string // the path of the space elsewhere
		dropped, zone, stays bool
	}{
		"shared":                  {local: onShared, other: "data", stays: true},
		"shared, other zone":      {local: onShared, other: "data", zone: true, stays: true},
		"shared, inside":          {local: onShared, other: "data/a/inner", stays: true},
		"shared, dropped":         {local: onShared, other: "data", dropped: true, stays: true},
		"shared, inside, dropped": {local: onShared, other: "data/a/inner", dropped: true, stays: true},
		"unknown":                 {local: func(string) (bool, error) { return true, errors.New("no answer") }, other: "data", stays: true},
		"local":                   {local: onLocal, other: "data"},
		"local, inside":           {local: onLocal, other: "data/a/inner"},
		"local, dropped":          {local: onLocal, other: "data", dropped: true},
		"shared mounted in local": {
			local: func(path string) (bool, error) { return !strings.HasSuffix(path, "inner"), nil }, other: "data/a/inner", stays: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRenameEnv(t)
			localDisks(t, tc.local)
			own := "volumes:\n  ${{ .space.name }}-configs:\n"
			template := e.template(own + "paths:\n  - " + e.paths + "/data\n")
			id := e.space("one", template)
			e.start(id, template)
			space := e.get(id)
			space.NodeId, space.Zone = "here", "a"
			if err := e.db.SaveSpace(space, nil); err != nil {
				t.Fatal(err)
			}

			path := filepath.Join(e.paths, tc.other)
			other := e.get(e.space("two", template))
			other.NodeId, other.Zone = "there", "a"
			if tc.zone {
				other.NodeId, other.Zone = "", "b"
			}
			other.VolumeData = model.VolumeDataMap{path: {Id: path, Namespace: "_path", Type: "path"}}
			if err := e.db.SaveSpace(other, nil); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(path, "file"), nil, 0o644); err != nil {
				t.Fatal(err)
			}

			if tc.dropped {
				e.start(space.Id, e.template(own))
			} else {
				e.remove(space.Id)
			}
			e.exists(tc.other+"/file", tc.stays)
			for key, data := range e.get(space.Id).VolumeData {
				if data.Type == "path" {
					t.Errorf("still has %s", key)
				}
			}

			// The last to have it, as its own server sees it
			if tc.stays {
				if err := e.db.SaveSpace(&model.Space{Id: space.Id, Name: space.Id, UserId: space.UserId, TemplateId: space.TemplateId, IsDeleted: true}, nil); err != nil {
					t.Fatal(err)
				}
				e.remove(other.Id)
				e.exists(tc.other, false)
			}
		})
	}
}

// Nothing else waits while a file system that doesn't answer is asked about.
func TestPathFileSystemNotAnswering(t *testing.T) {
	e := newRenameEnv(t)
	template := e.template("volumes:\n  ${{ .space.name }}-configs:\npaths:\n  - " + e.paths + "/data\n")
	space, other := e.get(e.space("one", template)), e.get(e.space("two", template))
	path := filepath.Join(e.paths, "data")
	for node, space := range map[string]*model.Space{"here": space, "there": other} {
		space.NodeId = node
		space.VolumeData = model.VolumeDataMap{path: {Id: path, Namespace: "_path", Type: "path"}}
		if err := e.db.SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	asked, answer := make(chan struct{}, 9), make(chan struct{})
	localDisks(t, func(string) (bool, error) { asked <- struct{}{}; <-answer; return true, nil })

	removed := make(chan error, 1)
	go func() { removed <- e.client.DeleteSpaceVolumes(e.get(space.Id)) }()
	<-asked
	began := time.Now()
	e.rename(other.Id, "three")
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("a rename took %s", took)
	}
	if err := <-removed; err != nil {
		t.Error(err)
	}
	close(answer)
	e.exists("data", true)
}
