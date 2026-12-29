package api

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/api/api_utils"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"

	"github.com/google/uuid"
	"github.com/paularlott/gossip"
)

// Non-admin space listing: an omitted user_id means the requester — the CLI
// and scriptling libraries call /api/spaces with no filter — while another
// user's id still returns nothing. Admins keep the unfiltered view.
func TestHandleGetSpacesImplicitSelfForNonAdmin(t *testing.T) {
	config.SetServerConfig(&config.ServerConfig{
		BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()},
		Zone:     "z-api-list",
	})

	limited := &model.Role{Id: "role-limited", Name: "limited"}
	manager := &model.Role{Id: "role-manager", Name: "manager", Permissions: []uint16{model.PermissionManageSpaces}}
	model.SetRoleCache([]*model.Role{limited, manager})
	t.Cleanup(func() { model.SetRoleCache(nil) })

	db := database.GetInstance()
	owner := &model.User{Id: "u-owner", Username: "owner", Email: "owner@test.local", Roles: []string{limited.Id}}
	managerUser := &model.User{Id: "u-manager", Username: "manager", Email: "manager@test.local", Roles: []string{manager.Id}}
	for _, u := range []*model.User{owner, managerUser} {
		if err := db.SaveUser(u, nil); err != nil {
			t.Fatalf("SaveUser %s: %v", u.Username, err)
		}
	}

	space := model.NewSpace("web", "", owner.Id, "tmpl", "bash", &[]model.AltNameEntry{}, "z-api-list", "", nil)
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatalf("SaveSpace: %v", err)
	}
	// The database is opened once per test process: leave it as found, so
	// the test can run again in it (go test -count).
	t.Cleanup(func() { db.DeleteSpace(space) })

	list := func(t *testing.T, user *model.User, query string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/spaces"+query, nil)
		req = req.WithContext(context.WithValue(req.Context(), "user", user))
		rec := httptest.NewRecorder()

		HandleGetSpaces(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET %q as %s: status %d: %s", query, user.Username, rec.Code, rec.Body.String())
		}
		var out apiclient.SpaceInfoList
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		return out.Count
	}

	// The regression: non-admin with no filter used to get an empty list.
	if n := list(t, owner, ""); n != 1 {
		t.Errorf("non-admin, no user_id: %d spaces, want 1 (own spaces)", n)
	}
	// Non-admin asking for someone else still gets nothing.
	if n := list(t, owner, "?user_id="+managerUser.Id); n != 0 {
		t.Errorf("non-admin, other user's id: %d spaces, want 0", n)
	}
	// Non-admin asking for themselves explicitly is unchanged.
	if n := list(t, owner, "?user_id="+owner.Id); n != 1 {
		t.Errorf("non-admin, own id: %d spaces, want 1", n)
	}
	// Admins keep listing any user's spaces with an explicit filter. (The
	// unfiltered admin view isn't asserted here: other tests in this
	// package share the database and leave spaces whose users don't
	// resolve, which the response builder treats as an error.)
	if n := list(t, managerUser, "?user_id="+owner.Id); n != 1 {
		t.Errorf("admin, explicit user_id: %d spaces, want 1", n)
	}
}

// peerTransport knows one node of a cluster, or none without a cluster.
type peerTransport struct {
	nopTransport
	node *gossip.Node
}

func (t peerTransport) GetNodeByIDString(id string) *gossip.Node {
	if t.node != nil && t.node.ID.String() == id {
		return t.node
	}
	return nil
}

// A server without a cluster finds no nodes, not even itself: its own spaces
// are on its hostname, while a node that can't be found is offline. The list
// and the single get agree, for spaces and volumes.
func TestNodeHostname(t *testing.T) {
	setupDataAccessAudit(t)
	config.GetServerConfig().Hostname = "this-host"

	db := database.GetInstance()
	prevNodeId, _ := db.GetCfgValue("node_id")
	if err := db.SaveCfgValue(&model.CfgValue{Name: "node_id", Value: "local-node"}); err != nil {
		t.Fatalf("SaveCfgValue: %v", err)
	}
	t.Cleanup(func() {
		if prevNodeId != nil {
			db.SaveCfgValue(prevNodeId)
		}
	})

	role := &model.Role{Id: "role-nodes", Name: "nodes", Permissions: []uint16{model.PermissionUseSpaces}}
	model.SetRoleCache([]*model.Role{role})
	t.Cleanup(func() { model.SetRoleCache(nil) })
	owner := &model.User{Id: "u-nodes", Username: "nodes", Email: "nodes@test.local", Roles: []string{role.Id}}
	if err := db.SaveUser(owner, nil); err != nil {
		t.Fatalf("SaveUser: %v", err)
	}
	t.Cleanup(func() { db.DeleteUser(owner) })
	template := &model.Template{Id: "tmpl-nodes", Name: "nodes", Platform: model.PlatformManual}
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatalf("SaveTemplate: %v", err)
	}
	t.Cleanup(func() { db.DeleteTemplate(template) })
	space := model.NewSpace("nodes", "", owner.Id, template.Id, "bash", &[]model.AltNameEntry{}, "", "", nil)
	t.Cleanup(func() { db.DeleteSpace(space) })
	volume := model.NewVolume("nodes", "", owner.Id, model.PlatformDocker)
	t.Cleanup(func() { db.DeleteVolume(volume) })

	peer := &gossip.Node{ID: gossip.NodeID(uuid.New())}
	peer.Metadata = gossip.NewMetadata().SetString("hostname", "peer-host")

	tests := []struct {
		name   string
		node   *gossip.Node
		nodeId string
		want   string
	}{
		{"own node without a cluster", nil, "local-node", "this-host"},
		{"unknown node without a cluster", nil, "other-node", "Offline Remote Node"},
		{"peer in the cluster", peer, peer.ID.String(), "peer-host"},
		{"offline node in the cluster", peer, "other-node", "Offline Remote Node"},
		{"no node", nil, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service.SetTransport(peerTransport{node: tt.node}) // put back by setupDataAccessAudit
			space.NodeId = tt.nodeId
			if err := db.SaveSpace(space, nil); err != nil {
				t.Fatalf("SaveSpace: %v", err)
			}

			req := httptest.NewRequest(http.MethodGet, "/api/spaces", nil)
			req = req.WithContext(context.WithValue(req.Context(), "user", owner))
			rec := httptest.NewRecorder()
			HandleGetSpaces(rec, req)

			var out apiclient.SpaceInfoList
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Spaces) != 1 {
				t.Fatalf("status %d, %d spaces, %v", rec.Code, len(out.Spaces), err)
			}
			if got := out.Spaces[0].NodeHostname; got != tt.want {
				t.Errorf("list: node_hostname = %q, want %q", got, tt.want)
			}

			single, err := api_utils.GetSpaceDetails(space.Id, owner)
			if err != nil {
				t.Fatalf("GetSpaceDetails: %v", err)
			}
			if single.NodeHostname != tt.want {
				t.Errorf("single: node_hostname = %q, want %q", single.NodeHostname, tt.want)
			}

			volume.NodeId = tt.nodeId
			if err := db.SaveVolume(volume, nil); err != nil {
				t.Fatalf("SaveVolume: %v", err)
			}

			rec = httptest.NewRecorder()
			HandleGetVolumes(rec, httptest.NewRequest(http.MethodGet, "/api/volumes", nil))
			var volumes apiclient.VolumeInfoList
			if err := json.Unmarshal(rec.Body.Bytes(), &volumes); err != nil {
				t.Fatalf("volumes: status %d, %v", rec.Code, err)
			}
			found := false
			for _, v := range volumes.Volumes {
				if v.Id != volume.Id {
					continue
				}
				found = true
				if v.NodeHostname != tt.want {
					t.Errorf("volume list: node_hostname = %q, want %q", v.NodeHostname, tt.want)
				}
			}
			if !found {
				t.Error("volume not listed")
			}

			req = httptest.NewRequest(http.MethodGet, "/api/volumes/"+volume.Id, nil)
			req.SetPathValue("volume_id", volume.Id)
			rec = httptest.NewRecorder()
			HandleGetVolume(rec, req)
			var singleVolume apiclient.VolumeDefinition
			if err := json.Unmarshal(rec.Body.Bytes(), &singleVolume); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("volume: status %d, %v", rec.Code, err)
			}
			if singleVolume.NodeHostname != tt.want {
				t.Errorf("volume single: node_hostname = %q, want %q", singleVolume.NodeHostname, tt.want)
			}
		})
	}
}

// The spaces page says when a stopped space was last started, but not of one
// that never was, whose start time is that of its creation.
func TestLastStartedText(t *testing.T) {
	setupDataAccessAudit(t)
	db := database.GetInstance()
	role := &model.Role{Id: "role-started", Name: "started", Permissions: []uint16{model.PermissionUseSpaces}}
	model.SetRoleCache([]*model.Role{role})
	t.Cleanup(func() { model.SetRoleCache(nil) })
	owner := &model.User{Id: "u-started", Username: "started", Email: "started@test.local", Roles: []string{role.Id}}
	if err := db.SaveUser(owner, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DeleteUser(owner) })

	want := map[string]string{}
	for name, tt := range map[string]struct {
		platform, hash string
		started        time.Duration // after it was created, 3 hours ago
		text           string
	}{
		"new":         {model.PlatformDocker, "", 0, ""},
		"has-run":     {model.PlatformDocker, "hash", time.Hour, "2h ago"},
		"manual-new":  {model.PlatformManual, "", 0, ""},
		"manual-seen": {model.PlatformManual, "", time.Hour, "2h ago"},
	} {
		template := &model.Template{Id: "tmpl-" + name, Name: name, Platform: tt.platform}
		if err := db.SaveTemplate(template, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteTemplate(template) })
		space := model.NewSpace(name, "", owner.Id, template.Id, "bash", &[]model.AltNameEntry{}, "", "", nil)
		space.CreatedAt = space.CreatedAt.Add(-3*time.Hour - time.Minute)
		space.StartedAt, space.TemplateHash = space.CreatedAt.Add(tt.started), tt.hash
		if err := db.SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteSpace(space) })
		single, err := api_utils.GetSpaceDetails(space.Id, owner)
		if err != nil {
			t.Fatal(err)
		}
		if single.HasEverStarted != (tt.text != "") {
			t.Errorf("%s: has_ever_started %v", name, single.HasEverStarted)
		}
		want[name] = tt.text
	}

	req := httptest.NewRequest(http.MethodGet, "/api/spaces", nil)
	req = req.WithContext(context.WithValue(req.Context(), "user", owner))
	rec := httptest.NewRecorder()
	HandleGetSpaces(rec, req)

	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node to run spacesListComponent.js with")
	}
	source, err := os.ReadFile("../../web/src/js/pages/spacesListComponent.js")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, "--input-type=module", "-")
	cmd.Stdin = strings.NewReader("globalThis.window = {}; globalThis.sessionStorage = {};\n" +
		"const sortable = () => ({}), kept = { as: () => kept, using: () => kept }, Alpine = { $persist: () => kept };\n" +
		regexp.MustCompile(`(?m)^import .*$`).ReplaceAllString(string(source), "") + `
const page = window.spacesListComponent();
page.imageExists = () => false;
const text = {};
for (const listed of (` + rec.Body.String() + `).spaces) {
  const row = {};
  page.applySpaceState(row, listed);
  text[listed.name] = page.lastStartedText(row);
}
console.log(JSON.stringify(text));
`)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	got := map[string]string{}
	if err := json.Unmarshal(out, &got); err != nil || !maps.Equal(got, want) {
		t.Errorf("last started %s, want %v", out, want)
	}
}
