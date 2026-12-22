package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/totp"
)

// A space's own credential never gets its owner's TOTP secret; the user's
// own session does (the web user form needs it). A space restricted with
// knot restrict gets no service password or private key from the user's
// record, as from whoami.
func TestSpaceCredentialSignInSecrets(t *testing.T) {
	setupDataAccessAudit(t)
	db := database.GetInstance()
	user := &model.User{
		Id: uuid.NewString(), Username: "totpowner" + uuid.NewString()[:6], Email: "totp@test.local",
		TOTPSecret: totp.GenerateSecret(), ServicePassword: "svcpass",
	}
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}

	get := func(ctx context.Context) (totpSecret, servicePassword string) {
		req := httptest.NewRequest("GET", "/api/users/"+user.Id, nil)
		req.SetPathValue("user_id", user.Id)
		rr := httptest.NewRecorder()
		HandleGetUser(rr, req.WithContext(ctx))
		if rr.Code != 200 {
			t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
		}
		var resp struct {
			TOTPSecret      string `json:"totp_secret"`
			ServicePassword string `json:"service_password"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.TOTPSecret, resp.ServicePassword
	}

	if secret, _ := get(context.WithValue(context.Background(), "user", user)); secret != user.TOTPSecret {
		t.Errorf("the user's own session lost the TOTP secret")
	}

	for i, tc := range []struct {
		name       string
		restricted bool
	}{
		{"not restricted", false},
		{"restricted", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tpl := &model.Template{Id: uuid.NewString(), Name: "t", Platform: model.PlatformDocker, Job: "image: x\n"}
			if err := db.SaveTemplate(tpl, nil); err != nil {
				t.Fatal(err)
			}
			space := &model.Space{Id: uuid.NewString(), Name: "totp" + string(rune('a'+i)), UserId: user.Id, TemplateId: tpl.Id}
			space.Restrictions.Active = tc.restricted
			if err := db.SaveSpace(space, nil); err != nil {
				t.Fatal(err)
			}

			secret, svc := get(context.WithValue(context.WithValue(context.Background(), "user", user), "space_id", space.Id))
			if secret != totpSecretMask {
				t.Errorf("TOTP secret returned to a space credential as %q", secret)
			}
			if (svc != "") != !tc.restricted {
				t.Errorf("service password returned = %v, restricted %v", svc != "", tc.restricted)
			}
		})
	}
}
