package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

type groupTransport struct{ nopTransport }

func (groupTransport) GossipGroup(*model.Group) {}

// TestGroupNamesTrimmed pins that create and update store a group's name
// without the spaces around it, and refuse one that is only spaces.
func TestGroupNamesTrimmed(t *testing.T) {
	setupDataAccessAudit(t)
	service.SetTransport(groupTransport{}) // put back by setupDataAccessAudit
	user := &model.User{Id: uuid.NewString(), Username: "groups", Active: true}

	create := func(name string) int {
		rr := httptest.NewRecorder()
		HandleCreateGroup(rr, filesRequest("POST", "/api/groups", `{"name":"`+name+`"}`, user))
		return rr.Code
	}
	if code := create("  "); code != http.StatusBadRequest {
		t.Errorf("blank create = %d, want 400", code)
	}
	if code := create(" trimmed-ops "); code != http.StatusCreated {
		t.Fatalf("create = %d", code)
	}
	group, err := lookupGroup("trimmed-ops")
	if err != nil {
		t.Fatal(err)
	}

	update := func(name string) int {
		req := filesRequest("PUT", "/api/groups/"+group.Id, `{"name":"`+name+`"}`, user)
		req.SetPathValue("group_id", group.Id)
		rr := httptest.NewRecorder()
		HandleUpdateGroup(rr, req)
		return rr.Code
	}
	if code := update("  "); code != http.StatusBadRequest {
		t.Errorf("blank update = %d, want 400", code)
	}
	if code := update(" trimmed-dev "); code != http.StatusOK {
		t.Fatalf("update = %d", code)
	}
	if got, err := database.GetInstance().GetGroup(group.Id); err != nil || got.Name != "trimmed-dev" {
		t.Errorf("stored %+v (%v)", got, err)
	}
}

// TestGroupNamesUnique pins that a group can't be given another live group's
// name, in any case and with spaces around it, that one keeping its own name
// is saved even when another has it too, and that a restore takes any name.
func TestGroupNamesUnique(t *testing.T) {
	setupDataAccessAudit(t)
	service.SetTransport(groupTransport{}) // put back by setupDataAccessAudit
	user := &model.User{Id: uuid.NewString(), Username: "groups", Active: true}
	db := database.GetInstance()
	add := func(name string) *model.Group {
		t.Helper()
		g := model.NewGroup(name, user.Id, 0, 0, 0, 0)
		if err := db.SaveGroup(g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	add("Unique-Ops")
	other := add("unique-other")
	dup := add("unique-dup")
	add("Unique-Dup")
	padded := add(" unique-padded ")
	gone := add("unique-gone")
	gone.IsDeleted = true
	if err := db.SaveGroup(gone); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		what  string
		group *model.Group // nil to create
		name  string
		code  int
	}{
		{"create, same case", nil, "Unique-Ops", 409},
		{"create, other case", nil, "unique-OPS", 409},
		{"create, extra spaces", nil, "  Unique-Ops ", 409},
		{"create, stored with spaces", nil, "unique-padded", 409},
		{"rename, same case", other, "Unique-Ops", 409},
		{"rename, other case", other, "unique-ops", 409},
		{"rename, extra spaces", other, " unique-ops ", 409},
		{"own name", other, "unique-other", 200},
		{"own name, other case and spaces", other, " Unique-Other ", 200},
		{"own name, stored with spaces", padded, "unique-padded", 200},
		{"own name, shared", dup, "unique-dup", 200},
		{"own name, shared, other case", dup, "Unique-Dup", 200},
		{"rename, free name", dup, "unique-free", 200},
		{"create, deleted group's name", nil, "unique-gone", 201},
	} {
		body := `{"name":"` + tt.name + `","max_spaces":7}`
		rr := httptest.NewRecorder()
		if tt.group == nil {
			HandleCreateGroup(rr, filesRequest("POST", "/api/groups", body, user))
		} else {
			req := filesRequest("PUT", "/api/groups/"+tt.group.Id, body, user)
			req.SetPathValue("group_id", tt.group.Id)
			HandleUpdateGroup(rr, req)
		}
		if rr.Code != tt.code || (tt.code == 409 && !strings.Contains(rr.Body.String(), "already exists")) {
			t.Errorf("%s: got %d %s, want %d", tt.what, rr.Code, rr.Body.String(), tt.code)
		}
		if tt.group != nil && tt.code == 200 {
			if got, err := db.GetGroup(tt.group.Id); err != nil || got.MaxSpaces != 7 || got.Name != strings.TrimSpace(tt.name) {
				t.Errorf("%s: stored %+v (%v)", tt.what, got, err)
			}
		}
	}

	restored := uuid.NewString()
	req := filesRequest("POST", "/api/restore/groups", `{"group_id":"`+restored+`","name":"Unique-Ops"}`, user)
	req.SetPathValue("kind", "groups")
	rr := httptest.NewRecorder()
	HandleRestoreKind(rr, req)
	if got, err := db.GetGroup(restored); rr.Code != 200 || err != nil || got.Name != "Unique-Ops" {
		t.Errorf("restore: got %d %s, stored %+v (%v)", rr.Code, rr.Body.String(), got, err)
	}
}
