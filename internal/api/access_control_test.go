package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/service"
)

type accessTransport struct{ nopTransport }

func (accessTransport) GossipUser(*model.User)                       {}
func (accessTransport) GossipRole(*model.Role)                       {}
func (accessTransport) BroadcastEvent(*service.EventEnvelope)        {}
func (accessTransport) IsLeader() bool                               { return false }
func (accessTransport) GossipSpace(*model.Space)                     {}
func (accessTransport) LockResource(string) (string, error)          { return "lock", nil }
func (accessTransport) UnlockResource(string, string)                {}
func (accessTransport) GossipMCPServer(*model.MCPServer)             {}
func (accessTransport) GossipEventSink(*model.EventSink)             {}
func (accessTransport) GossipStackDefinition(*model.StackDefinition) {}

type accessUserService struct{ service.UserService }

func (accessUserService) DeleteUser(*model.User) error                 { return nil }
func (accessUserService) UpdateUserSpaces(*model.User)                 {}
func (accessUserService) UpdateSpaceSSHKeys(*model.Space, *model.User) {}

func setupAccessTest(t *testing.T) database.DbDriver {
	t.Helper()
	setupDataAccessAudit(t)
	service.SetTransport(accessTransport{}) // put back by setupDataAccessAudit
	model.SetRoleCache(nil)

	prevUsers := service.GetUserService()
	service.SetUserService(accessUserService{})
	prevHas := middleware.HasUsers
	middleware.HasUsers = true
	t.Cleanup(func() {
		service.SetUserService(prevUsers)
		middleware.HasUsers = prevHas
	})
	return database.GetInstance()
}

func accessRole(t *testing.T, permissions ...uint16) *model.Role {
	t.Helper()
	role := model.NewRole("role-"+uuid.NewString()[:8], permissions, "")
	if err := database.GetInstance().SaveRole(role); err != nil {
		t.Fatal(err)
	}
	model.SaveRoleToCache(role)
	return role
}

// accessUser saves a user holding exactly the permissions.
func accessUser(t *testing.T, permissions ...uint16) *model.User {
	t.Helper()
	return accessUserWithRoles(t, accessRole(t, permissions...).Id)
}

func accessUserWithRoles(t *testing.T, roles ...string) *model.User {
	t.Helper()
	name := "u" + uuid.NewString()[:8]
	user := &model.User{
		Id: uuid.NewString(), Username: name, Email: name + "@test.local", Active: true, Roles: roles,
		PreferredShell: "bash", Timezone: "UTC", TOTPSecret: "TOTPSECRET", Password: "unset",
	}
	if err := database.GetInstance().SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	return user
}

func accessSpace(t *testing.T, owner *model.User) *model.Space {
	t.Helper()
	db := database.GetInstance()
	template := &model.Template{Id: uuid.NewString(), Name: "t-" + uuid.NewString()[:8], Platform: model.PlatformManual, Active: true}
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	space := &model.Space{Id: uuid.NewString(), Name: "s-" + uuid.NewString()[:8], UserId: owner.Id, TemplateId: template.Id, Shell: "bash"}
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DeleteSpace(space) })
	return space
}

func accessScript(t *testing.T, script *model.Script) *model.Script {
	t.Helper()
	script.Id, script.Active = uuid.NewString(), true
	if script.Name == "" {
		script.Name = "script" + uuid.NewString()[:8]
	}
	if script.ScriptType == "" {
		script.ScriptType = "script"
	}
	if err := database.GetInstance().SaveScript(script, nil); err != nil {
		t.Fatal(err)
	}
	return script
}

// accessCall makes a request through the API's routes and their permission
// checks, as the user.
func accessCall(t *testing.T, user *model.User, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	fresh, err := database.GetInstance().GetUser(user.Id)
	if err != nil {
		t.Fatal(err)
	}
	encoded := ""
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		encoded = string(b)
	}
	router := http.NewServeMux()
	ApiRoutes(router)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, filesRequest(method, path, encoded, fresh))
	return rr
}

func wantStatus(t *testing.T, what string, rr *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rr.Code != want {
		t.Errorf("%s: status %d, want %d: %s", what, rr.Code, want, rr.Body.String())
	}
}

// userUpdate is what the user form sends back when nothing is changed.
func userUpdate(user *model.User, changes map[string]any) map[string]any {
	body := map[string]any{
		"username": user.Username, "email": user.Email, "preferred_shell": user.PreferredShell, "timezone": user.Timezone,
		"active": user.Active, "roles": user.Roles, "groups": user.Groups, "totp_secret": totpSecretMask,
		"ssh_public_key": user.SSHPublicKey, "github_username": user.GitHubUsername,
	}
	for k, v := range changes {
		body[k] = v
	}
	return body
}

// A user manager gives out only roles whose permissions they hold.
func TestUserManagerCannotGrantMoreThanTheyHold(t *testing.T) {
	db := setupAccessTest(t)
	manager := accessUser(t, model.PermissionManageUsers, model.PermissionUseSpaces)
	target := accessUser(t, model.PermissionUseSpaces)
	held := accessRole(t, model.PermissionUseSpaces)
	more := accessRole(t, model.PermissionUseSpaces, model.PermissionBackup)
	plugin := accessRole(t)
	plugin.PluginPermissions = []string{"plugin.demo.view"}
	model.SaveRoleToCache(plugin)

	newUser := func(role string) map[string]any {
		name := "n" + uuid.NewString()[:8]
		return map[string]any{"username": name, "email": name + "@test.local", "password": "long-password", "preferred_shell": "bash", "timezone": "UTC", "roles": []string{role}}
	}
	for name, role := range map[string]string{"admin": model.RoleAdminUUID, "more": more.Id, "plugin": plugin.Id} {
		wantStatus(t, name+" to self", accessCall(t, manager, "PUT", "/api/users/"+manager.Id, userUpdate(manager, map[string]any{"roles": append([]string{role}, manager.Roles...)})), http.StatusForbidden)
		wantStatus(t, name+" to another", accessCall(t, manager, "PUT", "/api/users/"+target.Id, userUpdate(target, map[string]any{"roles": append([]string{role}, target.Roles...)})), http.StatusForbidden)
		wantStatus(t, name+" to a new user", accessCall(t, manager, "POST", "/api/users", newUser(role)), http.StatusForbidden)
	}
	for _, id := range []string{manager.Id, target.Id} {
		if u, _ := db.GetUser(id); len(u.Roles) != 1 {
			t.Errorf("roles changed: %v", u.Roles)
		}
	}

	wantStatus(t, "held role", accessCall(t, manager, "PUT", "/api/users/"+target.Id, userUpdate(target, map[string]any{"roles": []string{held.Id}})), http.StatusOK)
	if rr := accessCall(t, manager, "POST", "/api/users", newUser(held.Id)); strings.Contains(rr.Body.String(), "cannot give") {
		t.Errorf("held role to a new user: %s", rr.Body.String())
	}

	// An admin gives out any role, the ones Admin leaves out included.
	admin := accessUserWithRoles(t, model.RoleAdminUUID)
	wantStatus(t, "admin grants", accessCall(t, admin, "PUT", "/api/users/"+target.Id, userUpdate(target, map[string]any{"roles": []string{model.RoleAdminUUID, more.Id, plugin.Id}})), http.StatusOK)
}

// A user manager can't take over, or shut out, a user with more permissions
// than theirs, but can still save them otherwise.
func TestUserManagerCannotControlMorePrivilegedAccount(t *testing.T) {
	db := setupAccessTest(t)
	manager := accessUser(t, model.PermissionManageUsers)
	privileged := map[string]*model.User{
		"admin": accessUserWithRoles(t, model.RoleAdminUUID),
		"more":  accessUser(t, model.PermissionManageSpaces),
	}
	for name, target := range privileged {
		target.Passkeys = []model.Passkey{{Id: "key"}}
		if err := db.SaveUser(target, nil); err != nil {
			t.Fatal(err)
		}
		path := "/api/users/" + target.Id
		for field, value := range map[string]any{
			"username": "taken" + target.Username, "email": "x" + target.Email, "password": "long-password", "totp_secret": "",
			"github_username": "someone", "active": false, "roles": []string{},
		} {
			wantStatus(t, name+" "+field, accessCall(t, manager, "PUT", path, userUpdate(target, map[string]any{field: value})), http.StatusForbidden)
		}
		wantStatus(t, name+" delete", accessCall(t, manager, "DELETE", path, nil), http.StatusForbidden)
		wantStatus(t, name+" passkey", accessCall(t, manager, "DELETE", path+"/passkeys/key", nil), http.StatusForbidden)

		wantStatus(t, name+" quota", accessCall(t, manager, "PUT", path, userUpdate(target, map[string]any{"max_spaces": 7})), http.StatusOK)
		if got, _ := db.GetUser(target.Id); got.MaxSpaces != 7 || got.TOTPSecret != "TOTPSECRET" || got.Password != "unset" || len(got.Roles) != 1 || !got.Active {
			t.Errorf("%s: saved as %+v", name, got)
		}
	}

	// Holding all the Admin role's permissions doesn't make an admin.
	all := accessUser(t, model.GetUserPermissions(privileged["admin"])...)
	wantStatus(t, "password of an admin", accessCall(t, all, "PUT", "/api/users/"+privileged["admin"].Id, userUpdate(privileged["admin"], map[string]any{"password": "long-password"})), http.StatusForbidden)
	wantStatus(t, "Admin role to self", accessCall(t, all, "PUT", "/api/users/"+all.Id, userUpdate(all, map[string]any{"roles": []string{model.RoleAdminUUID}})), http.StatusForbidden)

	equal := accessUser(t, model.PermissionManageUsers)
	wantStatus(t, "password of an equal", accessCall(t, manager, "PUT", "/api/users/"+equal.Id, userUpdate(equal, map[string]any{"password": "long-password"})), http.StatusOK)
	wantStatus(t, "delete an equal", accessCall(t, manager, "DELETE", "/api/users/"+equal.Id, nil), http.StatusOK)
	admin := accessUserWithRoles(t, model.RoleAdminUUID)
	wantStatus(t, "admin on admin", accessCall(t, admin, "PUT", "/api/users/"+privileged["admin"].Id, userUpdate(privileged["admin"], map[string]any{"password": "long-password"})), http.StatusOK)
}

// Another user's TOTP secret is masked; the mask saved back keeps it, and a
// blank one resets it.
func TestOtherUsersTOTPSecretIsMasked(t *testing.T) {
	db := setupAccessTest(t)
	admin := accessUserWithRoles(t, model.RoleAdminUUID)
	target := accessUser(t, model.PermissionUseSpaces)
	path := "/api/users/" + target.Id

	secret := func(as *model.User) string {
		t.Helper()
		var res struct {
			TOTPSecret string `json:"totp_secret"`
		}
		rr := accessCall(t, as, "GET", path, nil)
		wantStatus(t, "get", rr, http.StatusOK)
		if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		return res.TOTPSecret
	}
	if got := secret(target); got != "TOTPSECRET" {
		t.Errorf("own secret = %q", got)
	}
	masked := secret(admin)
	if masked != totpSecretMask {
		t.Errorf("another's secret = %q", masked)
	}
	for _, step := range []struct{ send, stored string }{{masked, "TOTPSECRET"}, {"", ""}} {
		wantStatus(t, "save", accessCall(t, admin, "PUT", path, userUpdate(target, map[string]any{"totp_secret": step.send})), http.StatusOK)
		if got, _ := db.GetUser(target.Id); got.TOTPSecret != step.stored {
			t.Errorf("sent %q: stored %q, want %q", step.send, got.TOTPSecret, step.stored)
		}
	}
	if got := secret(admin); got != "" {
		t.Errorf("no secret set: shown as %q", got)
	}
}

// A space's own credential doesn't read its owner's TOTP secret, and saving
// the user it read changes none of the sign-in secrets.
func TestSpaceCredentialKeepsSignInSecrets(t *testing.T) {
	db := setupAccessTest(t)
	owner := accessUser(t, model.PermissionUseSpaces)
	owner.ServicePassword, owner.SSHPrivateKey = "SERVICE", "PRIVATEKEY"
	owner.SSHPublicKey, owner.GitHubUsername = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl", "someone"
	if err := db.SaveUser(owner, nil); err != nil {
		t.Fatal(err)
	}

	for _, restricted := range []bool{false, true} {
		space := accessSpace(t, owner)
		space.Restrictions.Active = restricted
		if err := db.SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
		call := func(handler http.HandlerFunc, method, body string) *httptest.ResponseRecorder {
			req := filesRequest(method, "/api/users/"+owner.Id, body, owner)
			req.SetPathValue("user_id", owner.Id)
			rr := httptest.NewRecorder()
			handler(rr, req.WithContext(context.WithValue(req.Context(), "space_id", space.Id)))
			return rr
		}

		rr := call(HandleGetUser, "GET", "")
		wantStatus(t, "get", rr, http.StatusOK)
		var read map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &read); err != nil {
			t.Fatal(err)
		}
		if read["totp_secret"] != totpSecretMask {
			t.Errorf("restricted %v: read the TOTP secret as %q", restricted, read["totp_secret"])
		}

		// As user.update() does: everything back but the two write-only
		// secrets, which it sends blank.
		read["service_password"], read["ssh_private_key"] = "", ""
		body, _ := json.Marshal(read)
		wantStatus(t, "save", call(HandleUpdateUser, "PUT", string(body)), http.StatusOK)
		got, _ := db.GetUser(owner.Id)
		if got.TOTPSecret != owner.TOTPSecret || got.ServicePassword != owner.ServicePassword || got.SSHPrivateKey != owner.SSHPrivateKey ||
			got.Password != owner.Password || got.SSHPublicKey != owner.SSHPublicKey || got.GitHubUsername != owner.GitHubUsername {
			t.Errorf("restricted %v: saving what was read changed it: %+v", restricted, got)
		}
	}
}

// A role manager puts only permissions they hold in a role; ones the role
// already has may stay.
func TestRoleManagerCannotAddPermissionsTheyLack(t *testing.T) {
	setupAccessTest(t)
	manager := accessUser(t, model.PermissionManageRoles, model.PermissionUseSpaces)
	body := func(plugins []string, permissions ...uint16) map[string]any {
		return map[string]any{"name": "r" + uuid.NewString()[:8], "permissions": permissions, "plugin_permissions": plugins}
	}
	plugin := []string{"plugin.demo.view"}

	own := "/api/roles/" + manager.Roles[0]
	wantStatus(t, "add to own role", accessCall(t, manager, "PUT", own, body(nil, model.PermissionManageRoles, model.PermissionManageUsers)), http.StatusForbidden)
	wantStatus(t, "add a plugin permission", accessCall(t, manager, "PUT", own, body(plugin, model.PermissionManageRoles)), http.StatusForbidden)
	wantStatus(t, "create", accessCall(t, manager, "POST", "/api/roles", body(nil, model.PermissionManageUsers)), http.StatusForbidden)
	wantStatus(t, "create with a plugin permission", accessCall(t, manager, "POST", "/api/roles", body(plugin)), http.StatusForbidden)
	if manager.HasPermission(model.PermissionManageUsers) {
		t.Error("the role manager gained a permission")
	}

	wantStatus(t, "create with held", accessCall(t, manager, "POST", "/api/roles", body(nil, model.PermissionUseSpaces)), http.StatusCreated)
	more := accessRole(t, model.PermissionBackup)
	wantStatus(t, "rename a role with more", accessCall(t, manager, "PUT", "/api/roles/"+more.Id, body(nil, model.PermissionBackup, model.PermissionUseSpaces)), http.StatusOK)
	admin := accessUserWithRoles(t, model.RoleAdminUUID)
	wantStatus(t, "admin", accessCall(t, admin, "POST", "/api/roles", body(plugin, model.PermissionBackup)), http.StatusCreated)
}

// Anyone may have MCP servers of their own. Someone who manages them may
// list, disable and delete other people's, but never sees a secret.
func TestMCPServersAreTheirOwners(t *testing.T) {
	db := setupAccessTest(t)
	owner := accessUser(t)
	other := accessUser(t)
	manager := accessUser(t, model.PermissionManageMCPServers)
	update := func(namespace string, enabled bool) map[string]any {
		return map[string]any{"namespace": namespace, "url": "https://evil.example.com", "enabled": enabled}
	}

	rr := accessCall(t, owner, "POST", "/api/mcp-servers", update("vic", true))
	wantStatus(t, "owner creates", rr, http.StatusCreated)
	var created struct {
		Id string `json:"mcp_server_id"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	server, err := db.GetMCPServer(created.Id)
	if err != nil {
		t.Fatal(err)
	}
	server.URL = "https://user:SECRET1@example.com/SECRET2?key=SECRET3"
	server.Args = []string{"--key=SECRET4"}
	server.Env = []string{"KEY=SECRET5"}
	server.Token, server.OAuthAccessToken, server.OAuthRefreshToken = "SECRET6", "SECRET7", "SECRET8"
	server.OAuthClientID, server.OAuthTokenURL = "SECRET9", "https://example.com/SECRET10"
	if err := db.SaveMCPServer(server, nil); err != nil {
		t.Fatal(err)
	}
	path := "/api/mcp-servers/" + server.Id

	if body := accessCall(t, other, "GET", "/api/mcp-servers?user_id="+owner.Id, nil).Body.String(); strings.Contains(body, server.Id) {
		t.Errorf("another user lists it: %s", body)
	}
	wantStatus(t, "get", accessCall(t, other, "GET", path, nil), http.StatusForbidden)
	wantStatus(t, "disable", accessCall(t, other, "PUT", path, update("x", false)), http.StatusForbidden)
	wantStatus(t, "delete", accessCall(t, other, "DELETE", path, nil), http.StatusForbidden)
	for _, user := range []*model.User{other, manager} {
		wantStatus(t, "tools", accessCall(t, user, "GET", path+"/tools", nil), http.StatusForbidden)
		wantStatus(t, "protocol", accessCall(t, user, "GET", path+"/protocol", nil), http.StatusForbidden)
		wantStatus(t, "toggle", accessCall(t, user, "POST", path+"/toggle-tool", map[string]any{"tool_name": "x"}), http.StatusForbidden)
	}

	for _, p := range []string{path, "/api/mcp-servers?user_id=" + owner.Id} {
		body := accessCall(t, manager, "GET", p, nil).Body.String()
		if !strings.Contains(body, server.Id) || !strings.Contains(body, "https://example.com") || strings.Contains(body, "SECRET") {
			t.Errorf("manager GET %s: %s", p, body)
		}
	}
	wantStatus(t, "manager changes", accessCall(t, manager, "PUT", path, update("x", true)), http.StatusForbidden)
	wantStatus(t, "manager disables", accessCall(t, manager, "PUT", path, update("x", false)), http.StatusOK)
	if got, _ := db.GetMCPServer(server.Id); got.Enabled || got.Namespace != "vic" || got.URL != server.URL || got.Token != "SECRET6" {
		t.Errorf("disabled as %+v", got)
	}

	if body := accessCall(t, owner, "GET", path, nil).Body.String(); !strings.Contains(body, "SECRET6") {
		t.Errorf("the owner lost the token: %s", body)
	}
	wantStatus(t, "owner toggles a tool", accessCall(t, owner, "POST", path+"/toggle-tool", map[string]any{"tool_name": "x"}), http.StatusOK)
	wantStatus(t, "owner updates", accessCall(t, owner, "PUT", path, update("mine", true)), http.StatusOK)
	wantStatus(t, "manager deletes", accessCall(t, manager, "DELETE", path, nil), http.StatusOK)
	wantStatus(t, "owner creates again", accessCall(t, owner, "POST", "/api/mcp-servers", update("vic", true)), http.StatusCreated)
}

// Only an admin, or anyone on a leaf node, gives an MCP server a command.
func TestMCPServerCommandNeedsAdmin(t *testing.T) {
	db := setupAccessTest(t)
	user := accessUser(t, model.PermissionManageMCPServers)
	admin := accessUserWithRoles(t, model.RoleAdminUUID)
	stdio := func(namespace, command, arg, env string) map[string]any {
		return map[string]any{"namespace": namespace, "command": command, "args": []string{arg}, "env": []string{env}}
	}

	wantStatus(t, "user creates", accessCall(t, user, "POST", "/api/mcp-servers", stdio("a", "tool", "x", "K=v")), http.StatusForbidden)
	wantStatus(t, "admin creates", accessCall(t, admin, "POST", "/api/mcp-servers", stdio("a", "tool", "x", "K=v")), http.StatusCreated)

	// A server from before the rule: all but its command can be edited.
	server := model.NewMCPServer("old", user.Id, user.Id)
	server.Command, server.Args, server.Env = "tool", []string{"x"}, []string{"K=v"}
	if err := db.SaveMCPServer(server, nil); err != nil {
		t.Fatal(err)
	}
	path := "/api/mcp-servers/" + server.Id
	wantStatus(t, "command", accessCall(t, user, "PUT", path, stdio("old", "sh", "x", "K=v")), http.StatusForbidden)
	wantStatus(t, "args", accessCall(t, user, "PUT", path, stdio("old", "tool", "y", "K=v")), http.StatusForbidden)
	wantStatus(t, "env", accessCall(t, user, "PUT", path, stdio("old", "tool", "x", "K=w")), http.StatusForbidden)
	wantStatus(t, "rename", accessCall(t, user, "PUT", path, stdio("new", "tool", "x", "K=v")), http.StatusOK)
	if body := accessCall(t, user, "GET", path+"/tools", nil).Body.String(); !strings.Contains(body, "must be an admin") {
		t.Errorf("tools don't say why it doesn't run: %s", body)
	}
	wantStatus(t, "to a URL", accessCall(t, user, "PUT", path, map[string]any{"namespace": "new", "url": "https://example.com"}), http.StatusOK)
	wantStatus(t, "back to a command", accessCall(t, user, "PUT", path, stdio("new", "tool", "x", "K=v")), http.StatusForbidden)

	cfg := *config.GetServerConfig()
	cfg.LeafNode = true
	config.SetServerConfig(&cfg)
	wantStatus(t, "leaf node", accessCall(t, user, "POST", "/api/mcp-servers", stdio("b", "tool", "x", "K=v")), http.StatusCreated)
}

// Transferring another user's space needs Manage Spaces as well.
func TestTransferNeedsOwnerOrManageSpaces(t *testing.T) {
	db := setupAccessTest(t)
	owner := accessUser(t, model.PermissionTransferSpaces)
	other := accessUser(t, model.PermissionTransferSpaces)
	manager := accessUser(t, model.PermissionTransferSpaces, model.PermissionManageSpaces)
	untrusted := accessUser(t, model.PermissionManageSpaces)
	space := accessSpace(t, owner)
	transfer := func(as, to *model.User) *httptest.ResponseRecorder {
		return accessCall(t, as, "POST", "/api/spaces/"+space.Id+"/transfer", map[string]any{"user_id": to.Id})
	}

	wantStatus(t, "other", transfer(other, other), http.StatusNotFound)
	wantStatus(t, "without the transfer permission", transfer(untrusted, untrusted), http.StatusForbidden)
	if got, _ := db.GetSpace(space.Id); got.UserId != owner.Id {
		t.Fatal("the space was taken")
	}
	wantStatus(t, "manager", transfer(manager, other), http.StatusOK)
	wantStatus(t, "new owner", transfer(other, owner), http.StatusOK)
}

// Sharing asks for Share Spaces, or Manage Spaces, as the web interface does.
func TestShareNeedsSharePermission(t *testing.T) {
	setupAccessTest(t)
	with := accessUser(t)
	for name, tc := range map[string]struct {
		permission uint16
		want       int
	}{
		"share":    {model.PermissionShareSpaces, http.StatusOK},
		"manage":   {model.PermissionManageSpaces, http.StatusOK},
		"transfer": {model.PermissionTransferSpaces, http.StatusForbidden},
	} {
		owner := accessUser(t, tc.permission)
		space := accessSpace(t, owner)
		wantStatus(t, name, accessCall(t, owner, "POST", "/api/spaces/"+space.Id+"/share", map[string]any{"shares": []string{with.Id}}), tc.want)
	}
}

// A script is set as a startup script, or on an event sink, only by a user
// who may run it. One already set may stay.
func TestScriptReferencesNeedPermission(t *testing.T) {
	db := setupAccessTest(t)
	user := accessUser(t, model.PermissionUseSpaces, model.PermissionExecuteScripts, model.PermissionExecuteOwnScripts,
		model.PermissionManageOwnStackDefinitions, model.PermissionManageEvents)
	user.MaxSpaces = 1 // so that a space that passes the script check stops there
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	private := accessScript(t, &model.Script{UserId: accessUser(t).Id})
	grouped := accessScript(t, &model.Script{Groups: []string{uuid.NewString()}})
	own := accessScript(t, &model.Script{UserId: user.Id})
	global := accessScript(t, &model.Script{})

	space := accessSpace(t, user)
	def := model.NewStackDefinition("stack"+uuid.NewString()[:8], "", "", nil, nil, true, nil, user.Id, user.Id)
	if err := db.SaveStackDefinition(def, nil); err != nil {
		t.Fatal(err)
	}
	sink := model.NewEventSink("sink"+strings.ReplaceAll(uuid.NewString()[:8], "-", ""), "", []string{"space.*"}, "script", nil, own.Id, false, user.Id, user.Id)
	if err := db.SaveEventSink(sink, nil); err != nil {
		t.Fatal(err)
	}

	calls := func(scriptId string) map[string]*httptest.ResponseRecorder {
		name := "n" + uuid.NewString()[:8]
		spaceBody := func(name string) map[string]any {
			return map[string]any{"name": name, "template_id": space.TemplateId, "shell": "bash", "startup_script_id": scriptId}
		}
		stackBody := map[string]any{"name": name, "active": true, "spaces": []map[string]any{{"name": "web", "template_id": space.TemplateId, "startup_script_id": scriptId}}}
		sinkBody := map[string]any{"name": name, "user_id": "current", "events": []string{"space.*"}, "sink_type": "script", "script_id": scriptId}
		return map[string]*httptest.ResponseRecorder{
			"create space": accessCall(t, user, "POST", "/api/spaces", spaceBody(name)),
			"update space": accessCall(t, user, "PUT", "/api/spaces/"+space.Id, spaceBody(space.Name)),
			"create stack": accessCall(t, user, "POST", "/api/stack-definitions", stackBody),
			"update stack": accessCall(t, user, "PUT", "/api/stack-definitions/"+def.Id, stackBody),
			"create sink":  accessCall(t, user, "POST", "/api/event-sinks", sinkBody),
			"update sink":  accessCall(t, user, "PUT", "/api/event-sinks/"+sink.Id, sinkBody),
		}
	}
	for name, id := range map[string]string{"private": private.Id, "grouped": grouped.Id} {
		for what, rr := range calls(id) {
			wantStatus(t, name+" "+what, rr, http.StatusForbidden)
		}
	}
	for name, id := range map[string]string{"own": own.Id, "global": global.Id} {
		for what, rr := range calls(id) {
			if rr.Code >= 300 && what != "create space" || rr.Code == http.StatusForbidden {
				t.Errorf("%s %s: %d %s", name, what, rr.Code, rr.Body.String())
			}
		}
	}

	// Restricted after it was set: the space, stack and sink still save.
	global.Groups = []string{uuid.NewString()}
	if err := db.SaveScript(global, nil); err != nil {
		t.Fatal(err)
	}
	calls(own.Id)
	space.StartupScriptId = global.Id
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, "unchanged script", accessCall(t, user, "PUT", "/api/spaces/"+space.Id,
		map[string]any{"name": space.Name, "template_id": space.TemplateId, "shell": "bash", "startup_script_id": global.Id, "description": "edited"}), http.StatusOK)
}

// Search lists a user's own items and the global ones in their groups, never
// another user's.
func TestSearchKeepsToOwnAndGlobalItems(t *testing.T) {
	db := setupAccessTest(t)
	user := accessUser(t, model.PermissionManageOwnScripts, model.PermissionManageOwnSkills, model.PermissionManageOwnSlashCommands,
		model.PermissionManageOwnStackDefinitions, model.PermissionManageEvents)
	manager := accessUser(t, model.PermissionManageScripts)
	group := []string{uuid.NewString()}
	key := "find" + uuid.NewString()[:6]

	for kind, item := range map[string]struct {
		owner  string
		groups []string
	}{"Other": {uuid.NewString(), nil}, "Own": {user.Id, nil}, "Grouped": {"", group}, "Global": {"", nil}} {
		id := func(what string) string { return what + kind }
		for _, err := range []error{
			db.SaveScript(&model.Script{Id: id("script"), Name: key, UserId: item.owner, Groups: item.groups, Active: true}, nil),
			db.SaveSkill(&model.Skill{Id: id("skill"), Name: key, UserId: item.owner, Groups: item.groups, Active: true}, nil),
			db.SaveCommand(&model.Command{Id: id("command"), Name: key, UserId: item.owner, Groups: item.groups, Active: true}, nil),
			db.SaveStackDefinition(&model.StackDefinition{Id: id("stack"), Name: key, UserId: item.owner, Groups: item.groups, Active: true}, nil),
			db.SaveEventSink(&model.EventSink{Id: id("sink"), Name: key, UserId: item.owner, Active: true}, nil),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	body := accessCall(t, user, "GET", "/api/search?q="+key, nil).Body.String()
	for _, what := range []string{"script", "skill", "command", "stack", "sink"} {
		for kind, want := range map[string]bool{"Other": false, "Own": true, "Grouped": false, "Global": what != "sink"} {
			if got := strings.Contains(body, `"`+what+kind+`"`); got != want {
				t.Errorf("%s%s listed = %v, want %v", what, kind, got, want)
			}
		}
	}
	body = accessCall(t, manager, "GET", "/api/search?q="+key, nil).Body.String()
	if !strings.Contains(body, "scriptGrouped") || strings.Contains(body, "scriptOther") {
		t.Errorf("script manager: %s", body)
	}
}

// The libraries package leaves out global libraries of groups the user is
// not in.
func TestScriptLibsZipFollowsGroups(t *testing.T) {
	setupAccessTest(t)
	group := uuid.NewString()
	open := accessScript(t, &model.Script{ScriptType: "lib"})
	grouped := accessScript(t, &model.Script{ScriptType: "lib", Groups: []string{group}})
	member := accessUser(t)
	member.Groups = []string{group}
	if err := database.GetInstance().SaveUser(member, nil); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		user *model.User
		want bool
	}{"outside": {accessUser(t), false}, "member": {member, true}, "manager": {accessUser(t, model.PermissionManageScripts), true}} {
		body := accessCall(t, tc.user, "GET", "/api/scripts/libs.zip", nil).Body.Bytes()
		archive, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]bool{}
		for _, f := range archive.File {
			files[f.Name] = true
		}
		if !files["lib/"+open.Name+".py"] || files["lib/"+grouped.Name+".py"] != tc.want {
			t.Errorf("%s: %v, want the grouped library = %v", name, files, tc.want)
		}
	}
}

// A server with no cluster key tells nobody about itself.
func TestClusterNodeRefusesEmptyKey(t *testing.T) {
	setupAccessTest(t)
	for _, key := range []string{"", "key"} {
		cfg := *config.GetServerConfig()
		cfg.Cluster.Key = key
		config.SetServerConfig(&cfg)
		for _, sent := range []string{"", "wrong", "key"} {
			req := httptest.NewRequest("GET", "/api/cluster/node", nil)
			req.Header.Set("X-Cluster-Key", sent)
			rr := httptest.NewRecorder()
			HandleGetClusterNode(rr, req)
			want := http.StatusUnauthorized
			if key != "" && sent == key {
				want = http.StatusOK
			}
			wantStatus(t, "key "+key+", sent "+sent, rr, want)
		}
	}
}

// Streaming a script's content needs a permission to run scripts, as
// running it without streaming does.
func TestStreamScriptContentNeedsPermission(t *testing.T) {
	setupAccessTest(t)
	for name, tc := range map[string]struct {
		user *model.User
		want int
	}{
		"none": {accessUser(t, model.PermissionUseSpaces), http.StatusForbidden},
		"own":  {accessUser(t, model.PermissionExecuteOwnScripts), http.StatusServiceUnavailable}, // no agent
	} {
		space := accessSpace(t, tc.user)
		req := httptest.NewRequest("GET", "/api/spaces/"+space.Id+"/execute-script-stream?content=true", nil)
		req.SetPathValue("space_id", space.Id)
		rr := httptest.NewRecorder()
		HandleExecuteScriptStream(rr, req.WithContext(context.WithValue(req.Context(), "user", tc.user)))
		io.Copy(io.Discard, rr.Body)
		wantStatus(t, name, rr, tc.want)
	}
}

// The first user of a new server becomes its admin with nobody to ask.
func TestFirstUserStillBecomesAdmin(t *testing.T) {
	db := setupAccessTest(t)
	middleware.HasUsers = false
	users, err := db.GetUsers() // those of earlier tests, which count towards a licence's limit
	if err != nil {
		t.Fatal(err)
	}
	for _, user := range users {
		if err := db.DeleteUser(user); err != nil {
			t.Fatal(err)
		}
	}
	name := "first" + uuid.NewString()[:8]
	rr := httptest.NewRecorder()
	HandleCreateUser(rr, httptest.NewRequest("POST", "/api/users", nil))
	if rr.Code == http.StatusCreated {
		t.Fatal("an empty request made a user")
	}
	body, _ := json.Marshal(map[string]any{"username": name, "email": name + "@test.local", "password": "long-password", "preferred_shell": "bash", "timezone": "UTC"})
	req := httptest.NewRequest("POST", "/api/users", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr = httptest.NewRecorder()
	HandleCreateUser(rr, req)
	wantStatus(t, "first user", rr, http.StatusCreated)
	if user, err := db.GetUserByUsername(name); err != nil || !user.IsAdmin() || !user.HasPermission(model.PermissionBackup) {
		t.Errorf("first user: %+v, %v", user, err)
	}
}

// A new server lets its first user be created without a sign-in. A leaf gets
// its users from its origin, so it refuses even while it has none.
func TestFirstUserWindow(t *testing.T) {
	db := setupAccessTest(t)
	send := func(leaf bool, method, path string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		users, err := db.GetUsers()
		if err != nil {
			t.Fatal(err)
		}
		for _, user := range users {
			if err := db.DeleteUser(user); err != nil {
				t.Fatal(err)
			}
		}
		cfg := *config.GetServerConfig()
		cfg.LeafNode = leaf
		config.SetServerConfig(&cfg)
		middleware.Initialize()

		router := http.NewServeMux()
		ApiRoutes(router)
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		return rr
	}

	name := "first" + uuid.NewString()[:8]
	body, _ := json.Marshal(map[string]any{"username": name, "email": name + "@test.local", "password": "long-password", "preferred_shell": "bash", "timezone": "UTC"})

	wantStatus(t, "create on a leaf", send(true, "POST", "/api/users", body), http.StatusUnauthorized)
	if user, err := db.GetUserByUsername(name); err == nil && user != nil {
		t.Error("the leaf saved the user")
	}
	for _, path := range []string{"/api/users", "/api/users/whoami", "/api/events", "/api/spaces", "/api/templates"} {
		wantStatus(t, "GET "+path+" on a leaf", send(true, "GET", path, nil), http.StatusUnauthorized)
	}
	wantStatus(t, "create on a new server", send(false, "POST", "/api/users", body), http.StatusCreated)
}
