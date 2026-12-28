package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/service"
)

// The restrictions response reports what a restricted space's template
// allows it, apart from what is set on the space.
func TestRestrictionsResponseTemplate(t *testing.T) {
	setupDataAccessAudit(t)
	db := database.GetInstance()
	user := &model.User{Id: uuid.NewString(), Username: "restrresp", Email: "restrresp@test.local"}
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	save := func(job string) *model.Space {
		tpl := &model.Template{Id: uuid.NewString(), Name: "t", Platform: model.PlatformDocker, Job: job}
		if err := db.SaveTemplate(tpl, nil); err != nil {
			t.Fatal(err)
		}
		space := &model.Space{Id: uuid.NewString(), Name: "s-" + uuid.NewString()[:8], UserId: user.Id, TemplateId: tpl.Id}
		if err := db.SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
		return space
	}

	if res := restrictionsResponse(save("image: x\n")); res.TemplateRestrictions != nil {
		t.Errorf("ordinary space: %+v", res.TemplateRestrictions)
	}
	off := restrictionsResponse(save("image: x\nrestrictions: {}\n")).TemplateRestrictions
	if off == nil || off.Allow == nil || len(off.Allow) != 0 || off.SSHKey || off.UserSecrets || off.Events || off.UpdateCustomFields == nil {
		t.Errorf("everything off: %+v", off)
	}
	full := restrictionsResponse(save("image: x\nrestrictions:\n  network:\n    allow: [github.com:443]\n  ssh_key: true\n  user_secrets: true\n  events: true\n  update_custom_fields: [status]\n")).TemplateRestrictions
	if full == nil || !slices.Equal(full.Allow, []string{"github.com:443"}) || !full.SSHKey || !full.UserSecrets || !full.Events || !slices.Equal(full.UpdateCustomFields, []string{"status"}) {
		t.Errorf("everything given: %+v", full)
	}
}

// Personal secrets are off by the template when it disables them or
// restricts the space without giving them.
func TestRestrictionsResponseTemplateNoSecrets(t *testing.T) {
	setupDataAccessAudit(t)
	db := database.GetInstance()
	user := &model.User{Id: uuid.NewString(), Username: "nosecrets", Email: "nosecrets@test.local"}
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, job string
		disabled  bool
		want      bool
	}{
		{"restricted, withheld", "image: x\nrestrictions: {}\n", false, true},
		{"restricted, allowed", "image: x\nrestrictions:\n  user_secrets: true\n", false, false},
		{"restricted, allowed but disabled", "image: x\nrestrictions:\n  user_secrets: true\n", true, true},
		{"unrestricted", "image: x\n", false, false},
		{"unrestricted, disabled", "image: x\n", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tpl := &model.Template{Id: uuid.NewString(), Name: "t", Platform: model.PlatformDocker, Job: tc.job, DisableUserSecrets: tc.disabled}
			if err := db.SaveTemplate(tpl, nil); err != nil {
				t.Fatal(err)
			}
			space := &model.Space{Id: uuid.NewString(), Name: "s-" + uuid.NewString()[:8], UserId: user.Id, TemplateId: tpl.Id}
			if got := restrictionsResponse(space).TemplateNoSecrets; got != tc.want {
				t.Errorf("TemplateNoSecrets = %v, want %v", got, tc.want)
			}
		})
	}
}

// A restricted space reaches no bucket it is not granted, granted ones as
// granted, and never manages buckets. An ordinary space is not limited
// until it is restricted at run time.
func TestLimitToSpaceRestricted(t *testing.T) {
	access := func(space *model.Space, restricted bool) (map[string]int, *filestore.Principal) {
		p := &filestore.Principal{IsAdmin: true, CanShare: true, CanTransfer: true}
		limitToSpace(p, space, restricted)
		out := map[string]int{}
		for _, b := range []string{"granted", "readonly", "other"} {
			out[b] = filestore.AccessWrite
			if p.Limit != nil {
				out[b] = p.Limit(b)
			}
		}
		return out, p
	}
	grants := model.SpaceRestrictions{Active: true, LimitBuckets: true, Buckets: []model.SpaceBucketGrant{{Id: "granted"}, {Id: "readonly", ReadOnly: true}}}

	got, p := access(&model.Space{}, true)
	if got["granted"] != filestore.AccessNone || got["other"] != filestore.AccessNone || p.IsAdmin || p.CanShare || p.CanTransfer {
		t.Errorf("restricted, nothing granted: %v %+v", got, p)
	}
	got, _ = access(&model.Space{Restrictions: grants}, true)
	if got["granted"] != filestore.AccessWrite || got["readonly"] != filestore.AccessRead || got["other"] != filestore.AccessNone {
		t.Errorf("restricted, granted: %v", got)
	}
	// Run-time restrictions without a bucket list still give a restricted
	// space no buckets.
	got, _ = access(&model.Space{Restrictions: model.SpaceRestrictions{Active: true}}, true)
	if got["granted"] != filestore.AccessNone {
		t.Errorf("restricted, run-time restrictions without buckets: %v", got)
	}
	got, p = access(&model.Space{}, false)
	if got["other"] != filestore.AccessWrite || p.Limit != nil || !p.IsAdmin {
		t.Errorf("ordinary space: %v", got)
	}
	got, _ = access(&model.Space{Restrictions: grants}, false)
	if got["other"] != filestore.AccessNone || got["readonly"] != filestore.AccessRead {
		t.Errorf("ordinary space restricted at run time: %v", got)
	}
}

// lockingTransport lets handlers lock spaces and gossip them in tests.
type lockingTransport struct{ nopTransport }

func (lockingTransport) LockResource(string) (string, error) { return "token", nil }
func (lockingTransport) UnlockResource(string, string)       {}
func (lockingTransport) GossipSpace(*model.Space)            {}

// restrictedFilesFixture opens a file store with buckets a, b and c for an
// owner of a space made from a restricted template.
func restrictedFilesFixture(t *testing.T) (*model.User, *model.Space, *filestore.Store) {
	t.Helper()
	setupDataAccessAudit(t)
	prevT := service.GetTransport()
	service.SetTransport(lockingTransport{})
	t.Cleanup(func() { service.SetTransport(prevT) })
	model.SetRoleCache(nil)
	store, err := filestore.Open(filestore.Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	filestore.SetInstance(store)
	t.Cleanup(func() {
		filestore.SetInstance(nil)
		store.Close()
	})
	role := model.NewRole("restricted-files-"+t.Name(), []uint16{model.PermissionUseFiles, model.PermissionUseSpaces}, "")
	model.SaveRoleToCache(role)
	db := database.GetInstance()
	user := &model.User{Id: uuid.NewString(), Username: "rf" + uuid.NewString()[:6], Active: true, Roles: []string{role.Id}}
	user.Email = user.Username + "@test.local"
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	p, _ := filestore.PrincipalFor(user)
	for _, b := range []string{"a", "b", "c"} {
		if _, err := store.CreateBucket(p, user.Username+"--"+b); err != nil {
			t.Fatal(err)
		}
		if _, err := store.PutObject(p, user.Username+"--"+b, "f.txt", strings.NewReader("x"), filestore.PutOptions{Size: 1}); err != nil {
			t.Fatal(err)
		}
	}
	tpl := &model.Template{Id: uuid.NewString(), Name: "t", Platform: model.PlatformDocker, Job: "image: x\nrestrictions: {}\n"}
	if err := db.SaveTemplate(tpl, nil); err != nil {
		t.Fatal(err)
	}
	space := &model.Space{Id: uuid.NewString(), Name: "s-" + uuid.NewString()[:8], UserId: user.Id, TemplateId: tpl.Id}
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	return user, space, store
}

// The owner sets a restricted space's bucket list from outside, adding,
// removing and flipping read-only directly; the space cannot. Clearing the
// restrictions leaves it no buckets and its template's restrictions.
func TestSetSpaceBuckets(t *testing.T) {
	user, space, _ := restrictedFilesFixture(t)
	restrict := func(body string, fromSpace bool) (int, apiclient.SpaceRestrictions) {
		req := filesRequest("POST", "/api/spaces/"+space.Id+"/restrict", body, user)
		req.SetPathValue("space_id", space.Id)
		if fromSpace {
			req = req.WithContext(context.WithValue(req.Context(), "space_id", space.Id))
		}
		rr := httptest.NewRecorder()
		HandleRestrictSpace(rr, req)
		var out apiclient.SpaceRestrictions
		json.Unmarshal(rr.Body.Bytes(), &out)
		return rr.Code, out
	}
	grants := func(res apiclient.SpaceRestrictions) string {
		var out []string
		for _, b := range res.Buckets {
			name := strings.TrimPrefix(b.Name, user.Username+"--")
			if b.ReadOnly {
				name += ":ro"
			}
			out = append(out, name)
		}
		slices.Sort(out)
		return strings.Join(out, ",")
	}

	steps := []struct{ body, want string }{
		{`{"set_buckets":true,"buckets":[{"name":"a"},{"name":"b","read_only":true}]}`, "a,b:ro"},
		{`{"set_buckets":true,"buckets":[{"name":"b"},{"name":"c"}]}`, "b,c"}, // a removed, b read-write, c added
		{`{"buckets":[{"name":"b"}]}`, "b"},                                   // narrowing still narrows
		{`{"set_buckets":true,"buckets":[{"name":"a","read_only":true},{"name":"c"}]}`, "a:ro,c"},
		{`{"set_buckets":true}`, ""}, // no buckets
	}
	for _, s := range steps {
		code, res := restrict(s.body, false)
		if code != 200 || !res.LimitBuckets || grants(res) != s.want {
			t.Fatalf("%s: %d limit=%v %q, want %q", s.body, code, res.LimitBuckets, grants(res), s.want)
		}
	}
	if code, _ := restrict(`{"set_buckets":true,"buckets":[{"name":"a"}]}`, true); code != 403 {
		t.Errorf("set_buckets from inside the space: %d", code)
	}

	// Clearing: no run-time restrictions, so a restricted space reaches no
	// bucket, and the template's restrictions remain.
	restrict(`{"set_buckets":true,"buckets":[{"name":"a"}]}`, false)
	req := filesRequest("DELETE", "/api/spaces/"+space.Id+"/restrictions", "", user)
	req.SetPathValue("space_id", space.Id)
	rr := httptest.NewRecorder()
	HandleClearSpaceRestrictions(rr, req)
	var cleared apiclient.SpaceRestrictions
	json.Unmarshal(rr.Body.Bytes(), &cleared)
	if rr.Code != 200 || cleared.Restricted || cleared.TemplateRestrictions == nil {
		t.Fatalf("clear: %d %+v", rr.Code, cleared)
	}
	saved, _ := database.GetInstance().GetSpace(space.Id)
	p, _ := filestore.PrincipalFor(user)
	limitToSpace(p, saved, true)
	if p.Limit == nil || p.Limit("anything") != filestore.AccessNone {
		t.Error("a cleared restricted space reaches buckets")
	}
}

// Only the owner sets a restricted space's bucket list: a user the space is
// shared with and a manager of spaces are refused and the grants stay as
// they were. Both still narrow as before, and narrowing never grants a
// bucket the space does not have.
func TestSetSpaceBucketsOwnerOnly(t *testing.T) {
	owner, space, _ := restrictedFilesFixture(t)
	db := database.GetInstance()
	newUser := func(perms []uint16) *model.User {
		role := model.NewRole("restricted-files-"+uuid.NewString(), perms, "")
		model.SaveRoleToCache(role)
		u := &model.User{Id: uuid.NewString(), Username: "rf" + uuid.NewString()[:6], Active: true, Roles: []string{role.Id}}
		u.Email = u.Username + "@test.local"
		if err := db.SaveUser(u, nil); err != nil {
			t.Fatal(err)
		}
		return u
	}
	shared := newUser([]uint16{model.PermissionUseFiles, model.PermissionUseSpaces})
	manager := newUser([]uint16{model.PermissionUseFiles, model.PermissionUseSpaces, model.PermissionManageSpaces})
	space.Shares = []string{shared.Id}
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	// A second restricted space of the owner's, shared too, granted nothing.
	bare := &model.Space{Id: uuid.NewString(), Name: "s-" + uuid.NewString()[:8], UserId: owner.Id, TemplateId: space.TemplateId, Shares: []string{shared.Id}}
	if err := db.SaveSpace(bare, nil); err != nil {
		t.Fatal(err)
	}

	restrict := func(as *model.User, sp *model.Space, body string) (int, string) {
		req := filesRequest("POST", "/api/spaces/"+sp.Id+"/restrict", body, as)
		req.SetPathValue("space_id", sp.Id)
		rr := httptest.NewRecorder()
		HandleRestrictSpace(rr, req)
		return rr.Code, rr.Body.String()
	}
	grants := func(sp *model.Space) string {
		saved, err := db.GetSpace(sp.Id)
		if err != nil {
			t.Fatal(err)
		}
		res := restrictionsResponse(saved)
		if !res.LimitBuckets {
			return "(unlimited)"
		}
		var out []string
		for _, b := range res.Buckets {
			name := strings.TrimPrefix(b.Name, owner.Username+"--")
			if b.ReadOnly {
				name += ":ro"
			}
			out = append(out, name)
		}
		slices.Sort(out)
		return strings.Join(out, ",")
	}

	if code, body := restrict(owner, space, `{"set_buckets":true,"buckets":[{"name":"a"},{"name":"b","read_only":true}]}`); code != 200 {
		t.Fatalf("owner sets buckets: %d %s", code, body)
	}
	if got := grants(space); got != "a,b:ro" {
		t.Fatalf("owner's grants: %q", got)
	}

	for _, c := range []struct {
		name string
		as   *model.User
	}{{"shared user", shared}, {"manager", manager}} {
		for _, body := range []string{
			`{"set_buckets":true,"buckets":[{"name":"a"},{"name":"b"},{"name":"c"}]}`,
			`{"set_buckets":true}`,
		} {
			code, resp := restrict(c.as, space, body)
			if code != 403 || !strings.Contains(resp, "only the space's owner can set its bucket list") {
				t.Errorf("%s %s: %d %s", c.name, body, code, resp)
			}
			if got := grants(space); got != "a,b:ro" {
				t.Fatalf("%s %s changed the grants: %q", c.name, body, got)
			}
		}
	}

	// Narrowing works for both as before.
	if code, body := restrict(shared, space, `{"buckets":[{"name":"a"},{"name":"b"}]}`); code != 200 || grants(space) != "a,b:ro" {
		t.Fatalf("shared user narrows to what it has: %d %s %q", code, body, grants(space))
	}
	if code, body := restrict(manager, space, `{"buckets":[{"name":"a","read_only":true},{"name":"b"}]}`); code != 200 || grants(space) != "a:ro,b:ro" {
		t.Fatalf("manager narrows: %d %s %q", code, body, grants(space))
	}
	if code, body := restrict(shared, space, `{"buckets":[{"name":"a"}]}`); code != 200 || grants(space) != "a:ro" {
		t.Fatalf("shared user narrows: %d %s %q", code, body, grants(space))
	}
	// Naming a bucket the space doesn't have grants nothing.
	if code, _ := restrict(shared, space, `{"buckets":[{"name":"c"}]}`); code != 400 || grants(space) != "a:ro" {
		t.Fatalf("shared user named an ungranted bucket: %d %q", code, grants(space))
	}
	for _, as := range []*model.User{shared, manager} {
		if code, _ := restrict(as, bare, `{"buckets":[{"name":"a"}]}`); code != 400 {
			t.Errorf("%s narrowed a space granted nothing to a bucket: %d", as.Username, code)
		}
		saved, _ := db.GetSpace(bare.Id)
		p, _ := filestore.PrincipalFor(owner)
		limitToSpace(p, saved, true)
		if p.Limit == nil || p.Limit("anything") != filestore.AccessNone || len(saved.Restrictions.Buckets) != 0 {
			t.Errorf("%s: the space granted nothing now reaches buckets: %+v", as.Username, saved.Restrictions)
		}
	}
}

// Only the owner lifts a space's restrictions, which gives an ordinary space
// back all of the owner's buckets: a user the space is shared with and a
// manager of spaces are refused and the restrictions stay. Both still narrow.
func TestClearSpaceRestrictionsOwnerOnly(t *testing.T) {
	owner, _, _ := restrictedFilesFixture(t)
	db := database.GetInstance()
	newUser := func(perms []uint16) *model.User {
		role := model.NewRole("restricted-files-"+uuid.NewString(), perms, "")
		model.SaveRoleToCache(role)
		u := &model.User{Id: uuid.NewString(), Username: "rf" + uuid.NewString()[:6], Active: true, Roles: []string{role.Id}}
		u.Email = u.Username + "@test.local"
		if err := db.SaveUser(u, nil); err != nil {
			t.Fatal(err)
		}
		return u
	}
	shared := newUser([]uint16{model.PermissionUseFiles, model.PermissionUseSpaces})
	manager := newUser([]uint16{model.PermissionUseFiles, model.PermissionUseSpaces, model.PermissionManageSpaces})
	tpl := &model.Template{Id: uuid.NewString(), Name: "t", Platform: model.PlatformDocker, Job: "image: x\n"}
	if err := db.SaveTemplate(tpl, nil); err != nil {
		t.Fatal(err)
	}
	space := &model.Space{Id: uuid.NewString(), Name: "s-" + uuid.NewString()[:8], UserId: owner.Id, TemplateId: tpl.Id, Shares: []string{shared.Id}}
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}

	restrict := func(as *model.User, body string) int {
		req := filesRequest("POST", "/api/spaces/"+space.Id+"/restrict", body, as)
		req.SetPathValue("space_id", space.Id)
		rr := httptest.NewRecorder()
		HandleRestrictSpace(rr, req)
		return rr.Code
	}
	lift := func(as *model.User) (int, string) {
		req := filesRequest("DELETE", "/api/spaces/"+space.Id+"/restrictions", "", as)
		req.SetPathValue("space_id", space.Id)
		rr := httptest.NewRecorder()
		HandleClearSpaceRestrictions(rr, req)
		return rr.Code, rr.Body.String()
	}
	saved := func() model.SpaceRestrictions {
		s, err := db.GetSpace(space.Id)
		if err != nil {
			t.Fatal(err)
		}
		return s.Restrictions
	}

	// Both may narrow, as before.
	if code := restrict(shared, `{"buckets":[{"name":"a"},{"name":"b"}],"files":"ro"}`); code != 200 {
		t.Fatalf("shared user narrows: %d", code)
	}
	if code := restrict(manager, `{"buckets":[{"name":"a"}],"lock":true}`); code != 200 {
		t.Fatalf("manager narrows: %d", code)
	}
	for _, as := range []*model.User{shared, manager} {
		code, body := lift(as)
		if code != 403 || !strings.Contains(body, "only the space's owner can lift its restrictions") {
			t.Errorf("%s lifted the restrictions: %d %s", as.Username, code, body)
		}
		if res := saved(); !res.Active || !res.Locked || res.Files != "ro" || !res.LimitBuckets || len(res.Buckets) != 1 {
			t.Fatalf("%s changed the restrictions: %+v", as.Username, res)
		}
	}
	if code, body := lift(owner); code != 200 {
		t.Fatalf("owner lifts: %d %s", code, body)
	}
	if res := saved(); res.Active || res.LimitBuckets {
		t.Errorf("owner's lift left restrictions: %+v", res)
	}
}

// From inside a restricted space, file storage works on granted buckets as
// granted: a read-only grant refuses every write into the bucket, and no
// grant lets the space manage buckets.
func TestRestrictedSpaceFileAccess(t *testing.T) {
	user, space, _ := restrictedFilesFixture(t)
	a, b := user.Username+"--a", user.Username+"--b"
	space.Restrictions = model.SpaceRestrictions{Active: true, LimitBuckets: true}
	for _, name := range []string{a, b} {
		info, err := filestore.Get().GetBucket(spaceOwnerPrincipal(space, false), name)
		if err != nil {
			t.Fatal(err)
		}
		space.Restrictions.Buckets = append(space.Restrictions.Buckets, model.SpaceBucketGrant{Id: info.Id, Name: name, ReadOnly: name == b})
	}
	if err := database.GetInstance().SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}

	call := func(h http.HandlerFunc, method, target, body string, path map[string]string) int {
		req := filesRequest(method, target, body, user)
		for k, v := range path {
			req.SetPathValue(k, v)
		}
		ctx := context.WithValue(req.Context(), "space_id", space.Id)
		ctx = context.WithValue(ctx, "space_restrictions", &egress.Restrictions{})
		rr := httptest.NewRecorder()
		h(rr, req.WithContext(ctx))
		return rr.Code
	}
	obj := func(bucket, key string) map[string]string { return map[string]string{"bucket": bucket, "key": key} }
	ok := func(code int) bool { return code >= 200 && code < 300 }

	for _, c := range []struct {
		name    string
		code    int
		allowed bool
	}{
		{"read granted rw", call(HandleGetFileObject, "GET", "/x", "", obj(a, "f.txt")), true},
		{"read granted ro", call(HandleGetFileObject, "GET", "/x", "", obj(b, "f.txt")), true},
		{"read ungranted", call(HandleGetFileObject, "GET", "/x", "", obj(user.Username+"--c", "f.txt")), false},
		{"put into rw", call(HandlePutFileObject, "PUT", "/x", "y", obj(a, "g.txt")), true},
		{"put into ro", call(HandlePutFileObject, "PUT", "/x", "y", obj(b, "g.txt")), false},
		{"delete from ro", call(HandleDeleteFileObject, "DELETE", "/x", "", obj(b, "f.txt")), false},
		{"copy into ro", call(HandleCopyFileObject, "POST", "/x", `{"source_bucket":"`+a+`","source_key":"f.txt","dest_bucket":"`+b+`","dest_key":"c.txt"}`, nil), false},
		{"copy ro into rw", call(HandleCopyFileObject, "POST", "/x", `{"source_bucket":"`+b+`","source_key":"f.txt","dest_bucket":"`+a+`","dest_key":"c.txt"}`, nil), true},
		{"move within ro", call(HandleMoveFileObjects, "POST", "/x", `{"bucket":"`+b+`","from":"f.txt","to":"m.txt"}`, nil), false},
		{"upload into ro", call(HandleStartFileUpload, "POST", "/x", "", obj(b, "u.bin")), false},
		{"snapshot into ro", call(HandleSnapshotFileFolder, "POST", "/x", `{"source_bucket":"`+a+`","source":"","dest_bucket":"`+b+`","dest":"snap/"}`, nil), false},
		{"create bucket", call(HandleCreateFileBucket, "POST", "/x", `{"name":"new"}`, nil), false},
		{"delete bucket", call(HandleDeleteFileBucket, "DELETE", "/x", "", map[string]string{"bucket": a}), false},
		{"share bucket", call(HandleShareFileBucket, "POST", "/x", `{"type":"user","name":"x","access":"read"}`, map[string]string{"bucket": a}), false},
	} {
		if ok(c.code) != c.allowed {
			t.Errorf("%s: %d, want allowed=%v", c.name, c.code, c.allowed)
		}
	}
}

// A restricted template's space is granted its buckets as part of the
// create, by its owner only; any refusal creates no space at all.
func TestCreateSpaceBuckets(t *testing.T) {
	owner, restricted, store := restrictedFilesFixture(t)
	// No transport: creating a space reaches parts of it no test stub has.
	service.SetTransport(nil)
	prevSelect := selectNodeForSpace
	selectNodeForSpace = func(*model.Template, string) (string, error) { return "", nil }
	t.Cleanup(func() { selectNodeForSpace = prevSelect })
	db := database.GetInstance()
	tpl, _ := db.GetTemplate(restricted.TemplateId)
	tpl.Active = true
	if err := db.SaveTemplate(tpl, nil); err != nil {
		t.Fatal(err)
	}
	ordinary := &model.Template{Id: uuid.NewString(), Name: "o", Platform: model.PlatformDocker, Job: "image: x\n", Active: true}
	if err := db.SaveTemplate(ordinary, nil); err != nil {
		t.Fatal(err)
	}
	newUser := func(perms []uint16) *model.User {
		role := model.NewRole("restricted-files-"+uuid.NewString(), perms, "")
		model.SaveRoleToCache(role)
		u := &model.User{Id: uuid.NewString(), Username: "rf" + uuid.NewString()[:6], Active: true, Roles: []string{role.Id}}
		u.Email = u.Username + "@test.local"
		if err := db.SaveUser(u, nil); err != nil {
			t.Fatal(err)
		}
		return u
	}
	manager := newUser([]uint16{model.PermissionUseFiles, model.PermissionUseSpaces, model.PermissionManageSpaces})
	// Another user's bucket, not shared with the owner.
	other := newUser([]uint16{model.PermissionUseFiles, model.PermissionUseSpaces})
	op, _ := filestore.PrincipalFor(other)
	if _, err := store.CreateBucket(op, other.Username+"--x"); err != nil {
		t.Fatal(err)
	}

	create := func(as *model.User, body map[string]any) (int, string) {
		body["shell"] = "bash"
		b, _ := json.Marshal(body)
		rr := httptest.NewRecorder()
		HandleCreateSpace(rr, filesRequest("POST", "/api/spaces", string(b), as))
		return rr.Code, rr.Body.String()
	}
	exists := func(name string) bool {
		s, err := db.GetSpaceByName(owner.Id, name)
		return err == nil && s != nil
	}

	name := "s-" + uuid.NewString()[:8]
	code, body := create(owner, map[string]any{"name": name, "template_id": tpl.Id,
		"buckets": []map[string]any{{"name": "a"}, {"name": "b", "read_only": true}}})
	if code != http.StatusCreated {
		t.Fatalf("owner creates with buckets: %d %s", code, body)
	}
	saved, err := db.GetSpaceByName(owner.Id, name)
	if err != nil {
		t.Fatal(err)
	}
	res := restrictionsResponse(saved)
	var got []string
	for _, b := range res.Buckets {
		n := strings.TrimPrefix(b.Name, owner.Username+"--")
		if b.ReadOnly {
			n += ":ro"
		}
		got = append(got, n)
	}
	slices.Sort(got)
	if !res.LimitBuckets || strings.Join(got, ",") != "a,b:ro" {
		t.Fatalf("grants after create: limit=%v %v", res.LimitBuckets, got)
	}

	for _, c := range []struct {
		what string
		as   *model.User
		body map[string]any
		code int
		want string
	}{
		{"unknown bucket", owner, map[string]any{"template_id": tpl.Id, "buckets": []map[string]any{{"name": "a"}, {"name": "nope"}}}, 400, "no bucket named"},
		{"bucket not the owner's", owner, map[string]any{"template_id": tpl.Id, "buckets": []map[string]any{{"name": other.Username + "--x"}}}, 400, "no bucket named"},
		{"for another user", manager, map[string]any{"template_id": tpl.Id, "user_id": owner.Id, "buckets": []map[string]any{{"name": "a"}}}, 403, "only the space's owner can set its bucket list"},
		{"ordinary template", owner, map[string]any{"template_id": ordinary.Id, "buckets": []map[string]any{{"name": "a"}}}, 400, "restricted template"},
	} {
		name := "s-" + uuid.NewString()[:8]
		c.body["name"] = name
		if code, body := create(c.as, c.body); code != c.code || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s, want %d", c.what, code, body, c.code)
		}
		if exists(name) {
			t.Errorf("%s: the space was created", c.what)
		}
	}
}
