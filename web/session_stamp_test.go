package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/middleware"
)

// A session last used on a server whose clock is ahead: its use here, and its
// switch to another user, are later than the version they replace, or the next
// copy of that would switch it back.
func TestSessionFromAheadIsChangedLater(t *testing.T) {
	user, cookie := signedIn(t)
	target := &model.User{Id: uuid.NewString(), Active: true}
	target.Username, target.Email = target.Id, target.Id+"@t.local"
	user.LinkedUsers = []string{target.Id}
	for _, u := range []*model.User{user, target} {
		if err := database.GetInstance().SaveUser(u, nil); err != nil {
			t.Fatal(err)
		}
	}
	store := database.GetSessionStorage()

	for name, use := range map[string]struct {
		handler http.HandlerFunc
		userId  string
	}{
		"a page":   {middleware.WebAuth(func(http.ResponseWriter, *http.Request) {}), user.Id},
		"the API":  {middleware.ApiAuth(func(http.ResponseWriter, *http.Request) {}), user.Id},
		"the menu": {middleware.WebAuth(HandleSwitchUserPage), target.Id},
	} {
		t.Run(name, func(t *testing.T) {
			ahead := hlc.FromTime(time.Now().Add(time.Hour))
			err := store.SaveSession(&model.Session{Id: cookie.Value, UserId: user.Id, UpdatedAt: ahead, ExpiresAfter: time.Now().Add(time.Hour).UTC()})
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest("GET", "http://knot.example.com/", nil)
			r.SetPathValue("user_id", target.Id)
			r.AddCookie(cookie)
			w := httptest.NewRecorder()
			use.handler(w, r)

			session, err := store.GetSession(cookie.Value)
			if err != nil || session.UserId != use.userId || !session.UpdatedAt.After(ahead) {
				t.Errorf("answered %d, %v: session of %s, want %s, stamped later: %v", w.Code, err, session.UserId, use.userId, session.UpdatedAt.After(ahead))
			}
		})
	}
}
