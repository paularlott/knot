package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/devicegrant"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/oauth2"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util"
)

type quietTransport struct{ service.Transport }

func (quietTransport) GossipToken(*model.Token)             {}
func (quietTransport) GossipSession(*model.Session)         {}
func (quietTransport) GossipAuditLog(*model.AuditLogEntry)  {}
func (quietTransport) GossipDeviceGrant(*devicegrant.Grant) {}

const spacePage = "http://mallory--web--80.knot.example.com"

// signedIn sets up a server with a user signed in, returning them and their
// session's cookie.
func signedIn(t *testing.T) (*model.User, *http.Cookie) {
	t.Helper()
	prev, prevTransport, prevHook, prevUsers := config.GetServerConfig(), service.GetTransport(), model.AuditHook, middleware.HasUsers
	t.Cleanup(func() {
		config.SetServerConfig(prev)
		service.SetTransport(prevTransport)
		model.AuditHook = prevHook
		middleware.HasUsers = prevUsers
	})
	config.SetServerConfig(&config.ServerConfig{URL: "http://knot.example.com", Audit: config.AuditConfig{Routing: "external"}, BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	model.AuditHook = func(*model.AuditLogEntry) {}
	service.SetTransport(quietTransport{})
	middleware.HasUsers = true

	id := uuid.NewString()
	user := &model.User{Id: id, Username: id, Email: id + "@t.local", Active: true}
	if err := database.GetInstance().SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	return user, newSessionCookie(t, user)
}

func newSessionCookie(t *testing.T, user *model.User) *http.Cookie {
	t.Helper()
	session := model.NewSession(httptest.NewRequest("GET", "/", nil), user.Id)
	if err := database.GetSessionStorage().SaveSession(session); err != nil {
		t.Fatal(err)
	}
	return &http.Cookie{Name: middleware.CookieName(model.WebSessionCookie), Value: session.Id}
}

// A page in someone's space can't approve a device or an app sign-in with the
// visitor's cookie, by either header, and knot's own page still can.
func TestSpacePageCantApproveSignIns(t *testing.T) {
	user, cookie := signedIn(t)
	send := func(path string, form url.Values, handler http.HandlerFunc, headers map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "http://knot.example.com"+path, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		middleware.WebAuth(handler)(w, r)
		return w
	}
	tokens := func() int {
		list, _ := database.GetInstance().GetTokensForUser(user.Id)
		return len(list)
	}

	for _, headers := range []map[string]string{
		{"Sec-Fetch-Site": "same-site", "Origin": spacePage},
		{"Origin": spacePage},
	} {
		grant, err := devicegrant.New("laptop")
		if err != nil {
			t.Fatal(err)
		}
		devicegrant.Apply(grant)
		form := url.Values{"user_code": {grant.UserCode}, "action": {"approve"}}
		if w := send("/device", form, HandleDeviceDecision, headers); w.Code != http.StatusForbidden || tokens() != 0 {
			t.Errorf("%v: device status %d, %d tokens", headers, w.Code, tokens())
		}
		if w := send("/oauth/grant", url.Values{"action": {"approve"}}, oauth2.HandleGrant, headers); w.Code != http.StatusForbidden {
			t.Errorf("%v: oauth grant status %d", headers, w.Code)
		}
	}

	grant, _ := devicegrant.New("laptop")
	devicegrant.Apply(grant)
	form := url.Values{"user_code": {grant.UserCode}, "action": {"approve"}}
	send("/device", form, HandleDeviceDecision, map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "http://knot.example.com"})
	if tokens() != 1 {
		t.Errorf("approved from knot's own page: %d tokens, want 1", tokens())
	}
}

func TestSpacePageCantUseCookie(t *testing.T) {
	user, cookie := signedIn(t)
	token := model.NewToken("cli", user.Id)
	if err := database.GetInstance().SaveToken(token); err != nil {
		t.Fatal(err)
	}
	bearer := "Bearer " + token.Id

	for name, tc := range map[string]struct {
		method, site, origin, auth string
		want                       int
	}{
		"space page posts":         {"POST", "same-site", spacePage, "", 403},
		"space page posts, old":    {"POST", "", spacePage, "", 403},
		"space page deletes":       {"DELETE", "same-site", spacePage, "", 403},
		"link from another site":   {"GET", "cross-site", "", "", 200},
		"knot's own page":          {"POST", "same-origin", "http://knot.example.com", "", 200},
		"no browser":               {"POST", "", "", "", 200},
		"bearer token, any page":   {"POST", "cross-site", "https://app.test", bearer, 200},
		"bearer token, no headers": {"DELETE", "", "", bearer, 200},
	} {
		r := httptest.NewRequest(tc.method, "http://knot.example.com/api/x", nil)
		if tc.site != "" {
			r.Header.Set("Sec-Fetch-Site", tc.site)
		}
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if tc.auth != "" {
			r.Header.Set("Authorization", tc.auth)
		} else {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		middleware.ApiAuth(func(w http.ResponseWriter, r *http.Request) {})(w, r)
		if w.Code != tc.want {
			t.Errorf("%s: status %d, want %d", name, w.Code, tc.want)
		}
	}
}

func TestSpacePageCantOpenWebsocket(t *testing.T) {
	user, cookie := signedIn(t)
	token := model.NewToken("vscode", user.Id)
	if err := database.GetInstance().SaveToken(token); err != nil {
		t.Fatal(err)
	}
	upgrade := func(w http.ResponseWriter, r *http.Request) {
		if ws := util.UpgradeToWS(w, r); ws != nil {
			ws.Close()
		}
	}
	srv := httptest.NewServer(middleware.ApiAuth(upgrade))
	defer srv.Close()
	bare := httptest.NewServer(http.HandlerFunc(upgrade)) // the upgrade's own check
	defer bare.Close()

	session := cookie.Name + "=" + cookie.Value
	for name, tc := range map[string]struct {
		url    string
		header http.Header
		opens  bool
	}{
		"space page":           {srv.URL, http.Header{"Cookie": {session}, "Origin": {spacePage}}, false},
		"space page, upgrade":  {bare.URL, http.Header{"Origin": {spacePage}}, false},
		"knot's own page":      {srv.URL, http.Header{"Cookie": {session}, "Origin": {srv.URL}}, true},
		"by server.url":        {srv.URL, http.Header{"Cookie": {session}, "Origin": {"http://knot.example.com"}}, true},
		"CLI":                  {srv.URL, http.Header{"Authorization": {"Bearer " + token.Id}}, true},
		"bearer, other origin": {srv.URL, http.Header{"Authorization": {"Bearer " + token.Id}, "Origin": {"vscode-webview://x"}}, true},
	} {
		ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(tc.url, "http"), tc.header)
		if (err == nil) != tc.opens {
			t.Errorf("%s: opened = %v, %v", name, err == nil, err)
		}
		if ws != nil {
			ws.Close()
		}
	}
}

func TestSpacePageCantSignOut(t *testing.T) {
	user, _ := signedIn(t)
	for site, signedOut := range map[string]bool{"same-site": false, "cross-site": false, "same-origin": true, "none": true} {
		cookie := newSessionCookie(t, user)
		r := httptest.NewRequest("GET", "http://knot.example.com/logout", nil)
		r.Header.Set("Sec-Fetch-Site", site)
		r.AddCookie(cookie)
		middleware.WebAuth(HandleLogoutPage)(httptest.NewRecorder(), r)
		session, err := database.GetSessionStorage().GetSession(cookie.Value)
		if gone := err != nil || session == nil || session.IsDeleted; gone != signedOut {
			t.Errorf("%s: signed out = %v", site, gone)
		}
	}
}

// Approval pages can't be put in a frame and clicked through.
func TestApprovalPagesCantBeFramed(t *testing.T) {
	_, cookie := signedIn(t)
	for path, handler := range map[string]http.HandlerFunc{"/device": HandleDevicePage, "/oauth/grant": HandleOAuth2GrantPage} {
		r := httptest.NewRequest("GET", "http://knot.example.com"+path, nil)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		middleware.WebAuth(handler)(w, r)
		if w.Header().Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s can be framed", path)
		}
	}
}

// A plugin's handler may act on a GET, so a space's page can't send one.
func TestSpacePageCantCallPluginHandlers(t *testing.T) {
	model.SetRoleCache(nil)
	handlerURLFixture(t)
	admin := &model.User{Username: "admin", Roles: []string{model.RoleAdminUUID}}
	for site, want := range map[string]int{"same-site": http.StatusForbidden, "same-origin": http.StatusOK} {
		r := httptest.NewRequest("GET", "/plugins/hooked/echo_word", nil)
		r.SetPathValue("plugin_name", "hooked")
		r.SetPathValue("path", "echo_word")
		r.Header.Set("Sec-Fetch-Site", site)
		w := httptest.NewRecorder()
		HandlePluginPage(w, r.WithContext(context.WithValue(r.Context(), "user", admin)))
		if w.Code != want {
			t.Errorf("%s: status %d, want %d", site, w.Code, want)
		}
	}
}
