package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/service"
)

type userTransport struct{ nopTransport }

func (userTransport) GossipUser(*model.User) {}

type fakeUserService struct {
	service.UserService
	deleted []string
}

func (s *fakeUserService) DeleteUser(u *model.User) error {
	s.deleted = append(s.deleted, u.Username)
	return nil
}
func (*fakeUserService) UpdateUserSpaces(*model.User) {}

// TestUserRoutesByUsername pins that the /api/users/{user_id} routes take a
// username as well as an ID, with the same access and the same rules about
// acting on yourself.
func TestUserRoutesByUsername(t *testing.T) {
	setupDataAccessAudit(t)
	service.SetTransport(userTransport{}) // put back by setupDataAccessAudit
	users := &fakeUserService{}
	prevUsers := service.GetUserService()
	service.SetUserService(users)
	t.Cleanup(func() { service.SetUserService(prevUsers) })
	model.SetRoleCache(nil)

	db := database.GetInstance()
	add := func(name string, roles ...string) *model.User {
		t.Helper()
		u := model.NewUser(name, name+"@example.com", "password", roles, nil, "", "bash", "UTC", 0, "", 0, 0, 0)
		u.Passkeys = []model.Passkey{{Id: "pk-" + name, Name: name}}
		if err := db.SaveUser(u, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteUser(u) })
		return u
	}
	manager := add("ByName-Manager", model.RoleAdminUUID)
	alice := add("ByName-Alice")
	bob := add("byname-bob")
	whoami := add("whoami")

	mux := http.NewServeMux()
	ApiRoutes(mux)
	send := func(as *model.User, method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), "user", as)))
		return w
	}

	reads := []string{"", "/quota", "/permissions", "/has-permission?permission=1", "/passkeys"}

	t.Run("read", func(t *testing.T) {
		for _, suffix := range reads {
			for _, c := range []struct {
				desc string
				as   *model.User
				who  string
				code int
			}{
				{"manager by username", manager, alice.Username, 200},
				{"manager by username, other case", manager, strings.ToUpper(alice.Username), 200},
				{"manager by id", manager, alice.Id, 200},
				{"manager, no such user", manager, "nobody", 404},
				{"self by id", alice, alice.Id, 200},
				{"self by username", alice, alice.Username, 200},
				{"self by username, other case", alice, strings.ToLower(alice.Username), 200},
				{"other by username", alice, bob.Username, 403},
				{"other by id", alice, bob.Id, 403},
				{"other, no such user", alice, "nobody", 403},
				{"garbage", alice, "not_a_user!", 400},
				{"garbage as manager", manager, "not_a_user!", 400},
			} {
				w := send(c.as, http.MethodGet, "/api/users/"+c.who+suffix, "")
				if w.Code != c.code {
					t.Errorf("%s %q: %d %s, want %d", c.desc, suffix, w.Code, w.Body, c.code)
				}
			}

			// The refusal doesn't tell whether the user exists.
			exists := send(alice, http.MethodGet, "/api/users/"+bob.Username+suffix, "")
			missing := send(alice, http.MethodGet, "/api/users/nobody"+suffix, "")
			if exists.Body.String() != missing.Body.String() {
				t.Errorf("%q: refusals differ: %s and %s", suffix, exists.Body, missing.Body)
			}
		}
	})

	t.Run("names the right user", func(t *testing.T) {
		for _, c := range []struct {
			as, target *model.User
		}{{manager, alice}, {manager, manager}, {alice, alice}} {
			w := send(c.as, http.MethodGet, "/api/users/"+strings.ToLower(c.target.Username), "")
			var got apiclient.UserResponse
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Id != c.target.Id || got.Current != (c.as == c.target) {
				t.Errorf("%s reading %s: got %s, current %v", c.as.Username, c.target.Username, got.Username, got.Current)
			}
		}
	})

	update := func(u *model.User, active bool, extra map[string]any) string {
		m := map[string]any{"username": u.Username, "email": u.Email, "preferred_shell": "bash", "timezone": "UTC",
			"active": active, "roles": u.Roles, "groups": []string{}}
		for k, v := range extra {
			m[k] = v
		}
		body, _ := json.Marshal(m)
		return string(body)
	}
	stored := func(u *model.User) *model.User {
		t.Helper()
		got, err := db.GetUser(u.Id)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	t.Run("update", func(t *testing.T) {
		// Yourself by username: active is ignored.
		if w := send(manager, http.MethodPut, "/api/users/"+manager.Username, update(manager, false, nil)); w.Code != 200 {
			t.Fatalf("self: %d %s", w.Code, w.Body)
		}
		if !stored(manager).Active {
			t.Error("a user deactivated themselves by username")
		}

		// Yourself by username, without the permission: roles are ignored, and
		// your own service password can be set.
		w := send(alice, http.MethodPut, "/api/users/"+strings.ToLower(alice.Username),
			update(alice, true, map[string]any{"roles": []string{model.RoleAdminUUID}, "service_password": "mine"}))
		if w.Code != 200 {
			t.Fatalf("self without permission: %d %s", w.Code, w.Body)
		}
		if got := stored(alice); len(got.Roles) != 0 || got.ServicePassword != "mine" {
			t.Errorf("self without permission: roles %v, service password %q", got.Roles, got.ServicePassword)
		}

		// Someone else by username: not their service password, but active is
		// honoured.
		w = send(manager, http.MethodPut, "/api/users/"+bob.Username, update(bob, true, map[string]any{"service_password": "theirs"}))
		if w.Code != 403 {
			t.Errorf("another user's service password: %d %s, want 403", w.Code, w.Body)
		}
		if w := send(manager, http.MethodPut, "/api/users/"+bob.Username, update(bob, false, nil)); w.Code != 200 || stored(bob).Active {
			t.Errorf("deactivating another user: %d %s", w.Code, w.Body)
		}
		if w := send(alice, http.MethodPut, "/api/users/"+bob.Username, update(bob, true, nil)); w.Code != 403 || stored(bob).Active {
			t.Errorf("updating another user without permission: %d %s, want 403", w.Code, w.Body)
		}
	})

	t.Run("passkeys", func(t *testing.T) {
		if w := send(alice, http.MethodDelete, "/api/users/"+bob.Username+"/passkeys/pk-"+bob.Username, ""); w.Code != 403 {
			t.Errorf("another user's passkey: %d %s, want 403", w.Code, w.Body)
		}
		if w := send(alice, http.MethodDelete, "/api/users/"+alice.Username+"/passkeys/pk-"+alice.Username, ""); w.Code != 200 {
			t.Errorf("own passkey: %d %s", w.Code, w.Body)
		}
		if len(stored(alice).Passkeys) != 0 || len(stored(bob).Passkeys) != 1 {
			t.Error("the wrong passkey was removed")
		}
	})

	t.Run("delete", func(t *testing.T) {
		for _, name := range []string{manager.Username, strings.ToLower(manager.Username)} {
			if w := send(manager, http.MethodDelete, "/api/users/"+name, ""); w.Code != 400 || !strings.Contains(w.Body.String(), "Cannot delete self") {
				t.Errorf("self as %s: %d %s", name, w.Code, w.Body)
			}
		}
		if w := send(alice, http.MethodDelete, "/api/users/"+bob.Username, ""); w.Code != 403 {
			t.Errorf("other without permission: %d %s, want 403", w.Code, w.Body)
		}
		if len(users.deleted) != 0 {
			t.Fatalf("deleted %v", users.deleted)
		}
		if w := send(manager, http.MethodDelete, "/api/users/"+bob.Username, ""); w.Code != 200 || len(users.deleted) != 1 || users.deleted[0] != bob.Username {
			t.Errorf("other: %d %s, deleted %v", w.Code, w.Body, users.deleted)
		}
	})

	// Every scoped token may reach /api/users/whoami. A user of that name
	// must not turn that into updating or deleting them.
	t.Run("scoped token", func(t *testing.T) {
		prev := middleware.HasUsers
		middleware.HasUsers = true
		t.Cleanup(func() { middleware.HasUsers = prev })

		users.deleted = nil
		for _, owner := range []*model.User{whoami, manager} {
			token := model.NewToken("scoped", owner.Id)
			token.Scopes = []string{model.ScopeTunnels}
			if err := db.SaveToken(token); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.DeleteToken(token) })

			scoped := func(method, path, body string) int {
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Authorization", "Bearer "+token.Id)
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, r)
				return w.Code
			}
			if code := scoped(http.MethodGet, "/api/users/whoami", ""); code != 200 {
				t.Errorf("%s: GET whoami: %d, want 200", owner.Username, code)
			}
			if code := scoped(http.MethodPut, "/api/users/whoami", update(whoami, true, map[string]any{"email": "taken@example.com"})); code != 400 {
				t.Errorf("%s: PUT whoami: %d, want 400", owner.Username, code)
			}
			if code := scoped(http.MethodDelete, "/api/users/whoami", ""); code != 400 {
				t.Errorf("%s: DELETE whoami: %d, want 400", owner.Username, code)
			}
			if code := scoped(http.MethodGet, "/api/users/"+owner.Username+"/quota", ""); code != 403 {
				t.Errorf("%s: GET own quota: %d, want 403", owner.Username, code)
			}
		}
		if got := stored(whoami); got.Email != whoami.Email || len(users.deleted) != 0 {
			t.Errorf("a scoped token changed a user: email %s, deleted %v", got.Email, users.deleted)
		}
	})
}
