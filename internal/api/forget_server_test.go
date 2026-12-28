package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

type forgetTransport struct {
	nodesTransport
	lost   []service.LostServer
	err    error
	forgot *[]string
}

func (f forgetTransport) GetNodeByIDString(string) *gossip.Node { return nil }
func (f forgetTransport) ZoneLeaders() map[string]string        { return nil }
func (f forgetTransport) LostServers() []service.LostServer     { return f.lost }
func (f forgetTransport) ForgetServer(id string) error {
	*f.forgot = append(*f.forgot, id)
	return f.err
}

// Only an admin forgets a server: every permission there is doesn't do.
func TestForgetServer(t *testing.T) {
	sharedSpacesFixture(t)
	model.SetRoleCache([]*model.Role{{Id: "all", Name: "all", Permissions: allPermissions()}})
	t.Cleanup(func() { model.SetRoleCache(nil) })
	admin := &model.User{Id: uuid.NewString(), Username: "admin", Roles: []string{model.RoleAdminUUID}}
	most := &model.User{Id: uuid.NewString(), Username: "most", Roles: []string{"all"}}
	if !most.HasPermission(model.PermissionClusterInfo) || most.IsAdmin() {
		t.Fatal("the second user should have the permissions, and not be an admin")
	}

	id := uuid.NewString()
	for _, tt := range []struct {
		name   string
		user   *model.User
		id     string
		err    error
		status int
		asked  bool
	}{
		{"admin", admin, id, nil, http.StatusOK, true},
		{"all permissions, not an admin", most, id, nil, http.StatusForbidden, false},
		{"no roles", &model.User{Id: uuid.NewString()}, id, nil, http.StatusForbidden, false},
		{"not an id", admin, "x", nil, http.StatusBadRequest, false},
		{"unknown", admin, id, service.ErrServerUnknown, http.StatusNotFound, true},
		{"still there", admin, id, service.ErrServerNotOffline, http.StatusConflict, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var forgot []string
			service.SetTransport(forgetTransport{err: tt.err, forgot: &forgot})
			r := httptest.NewRequest(http.MethodDelete, "/api/cluster-info/"+tt.id, nil)
			r.SetPathValue("node_id", tt.id)
			rr := httptest.NewRecorder()
			HandleForgetServer(rr, r.WithContext(context.WithValue(r.Context(), "user", tt.user)))
			if rr.Code != tt.status || (len(forgot) == 1) != tt.asked {
				t.Errorf("status %d, forgot %v; want %d, %v: %s", rr.Code, forgot, tt.status, tt.asked, rr.Body)
			}
		})
	}
}

func allPermissions() (all []uint16) {
	for _, p := range model.PermissionNames {
		all = append(all, uint16(p.Id))
	}
	return all
}
