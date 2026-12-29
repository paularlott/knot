package cluster

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// A restore of a deleted Nomad space is asked for after its deletion: it is
// there again, as stopped, also on a server that has it as deleted. One that is
// not deleted, or not on Nomad, is restored just as it was.
func TestRestoreSpace(t *testing.T) {
	c := responsesCluster(t)
	db := database.GetInstance()
	old, later := hlc.FromTime(time.Now().Add(-time.Hour)), hlc.FromTime(time.Now().Add(-time.Minute))
	for name, tt := range map[string]struct {
		edit    func(backup, held *model.Space)
		renewed bool
	}{
		"deleted, on Nomad": {func(backup, held *model.Space) {
			backup.NomadNamespace, backup.AskedAt, backup.AskedToRun = "default", old, true
			held.IsDeleted, held.NomadNamespace, held.AskedAt = true, "default", later
		}, true},
		"deleted before requests were recorded": {func(backup, held *model.Space) {
			backup.NomadNamespace, held.NomadNamespace, held.IsDeleted = "default", "default", true
		}, true},
		"deleted, never started": {func(backup, held *model.Space) {
			backup.IsDeployed, backup.IsPending = false, false
			held.IsDeleted, held.AskedAt = true, later
		}, true},
		"not deleted": {func(backup, held *model.Space) {
			backup.NomadNamespace, backup.AskedAt, backup.AskedToRun = "default", old, true
			held.NomadNamespace, held.AskedAt = "default", later
		}, false},
		"deleted, on Docker": {func(backup, held *model.Space) {
			held.IsDeleted = true
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			id := newId()
			backup := &model.Space{Id: id, Name: "app-" + id, UserId: "owner", TemplateId: "t", ContainerId: "job", IsDeployed: true, IsPending: true, StartedAt: old.Time(), UpdatedAt: old}
			held := *backup
			held.UpdatedAt, held.IsPending, held.IsDeployed = later, false, false
			tt.edit(backup, &held)
			if held.IsDeleted {
				held.Name = id
			}
			hold := func() {
				t.Helper()
				if err := database.GetAsIsInstance().SaveSpace(&held, nil); err != nil {
					t.Fatal(err)
				}
			}
			stored := func() *model.Space {
				t.Helper()
				space, err := db.GetSpace(id)
				if err != nil {
					t.Fatal(err)
				}
				return space
			}

			hold()
			body, _ := json.Marshal(backup)
			r := httptest.NewRequest("POST", "/api/restore/spaces", bytes.NewReader(body))
			r.SetPathValue("kind", "spaces")
			w := httptest.NewRecorder()
			api.HandleRestoreKind(w, r)
			if w.Code != http.StatusOK {
				t.Fatal(w.Code, w.Body)
			}
			restored := stored()
			if restored.IsDeleted || restored.Name != backup.Name {
				t.Fatalf("restored as deleted %v, called %q", restored.IsDeleted, restored.Name)
			}
			if !tt.renewed {
				if restored.UpdatedAt != backup.UpdatedAt || restored.AskedAt != backup.AskedAt || restored.AskedToRun != backup.AskedToRun || !restored.IsDeployed || !restored.IsPending {
					t.Errorf("not as it was: %+v", restored)
				}
				return
			}

			// The record of the deletion gets here again, and the restored one
			// to a server that has that
			for _, sent := range []*model.Space{&held, restored} {
				if sent == restored {
					hold()
				}
				copied := *sent
				if err := c.mergeSpaces([]*model.Space{&copied}); err != nil {
					t.Fatal(err)
				}
				if now := stored(); now.IsDeleted || now.Name != backup.Name || now.IsDeployed || now.IsPending || now.StopIgnored() {
					t.Errorf("now deleted %v, called %q, deployed %v, pending %v", now.IsDeleted, now.Name, now.IsDeployed, now.IsPending)
				}
			}
		})
	}
}
