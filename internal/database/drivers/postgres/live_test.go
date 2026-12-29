package driver_postgres

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
)

// newLiveDriver returns a driver on a fresh database, created on the server
// named by KNOT_POSTGRES_LIVE_DSN, e.g.
// postgres://postgres:secret@127.0.0.1:5432/postgres?sslmode=disable.
// Without it the live tests are skipped.
func newLiveDriver(t *testing.T) *PostgresDriver {
	t.Helper()
	dsn := os.Getenv("KNOT_POSTGRES_LIVE_DSN")
	if dsn == "" {
		t.Skip("KNOT_POSTGRES_LIVE_DSN not set")
	}

	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { admin.Close() })

	name := fmt.Sprintf("knot_live_%d", time.Now().UnixNano())
	if _, err := admin.Exec(`CREATE DATABASE "` + name + `"`); err != nil {
		t.Fatalf("create database: %v", err)
	}

	u, _ := url.Parse(dsn)
	u.Path = "/" + name
	conn, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(func() {
		conn.Close()
		admin.Exec(`DROP DATABASE IF EXISTS "` + name + `" WITH (FORCE)`)
	})

	db := &PostgresDriver{connection: &pgConn{DB: conn}, logger: log.WithGroup("db")}
	if err := db.initialize(); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	// A second run must be a no-op, as on every server restart.
	if err := db.initialize(); err != nil {
		t.Fatalf("initialize again: %v", err)
	}
	return db
}

func TestLiveUserFlow(t *testing.T) {
	db := newLiveDriver(t)

	login := time.Date(2026, 5, 22, 22, 29, 56, 123456000, time.FixedZone("AWST", 8*60*60))
	user := &model.User{
		Id:       "u1",
		Username: "Alice",
		Email:    "Alice@Example.com",
		Roles:    []string{"r1"},
		Groups:   []string{"g1"},
		ExternalAuthProviders: map[string]model.ExternalProvider{
			"github": {ProviderUID: "42", Username: "alice"},
		},
		Active:      true,
		MaxSpaces:   4000000000,
		LastLoginAt: &login,
		UpdatedAt:   hlc.Now(),
		CreatedAt:   time.Now(),
	}
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatalf("SaveUser: %v", err)
	}

	got, err := db.GetUserByEmail("alice@example.com")
	if err != nil {
		t.Fatalf("GetUserByEmail: %v", err)
	}
	if got.Id != "u1" || !got.Active || got.MaxSpaces != 4000000000 || len(got.Roles) != 1 || got.Groups[0] != "g1" {
		t.Fatalf("round-trip mismatch: %+v", got)
	}
	if got.LastLoginAt == nil || !got.LastLoginAt.Equal(login) || got.LastLoginAt.Location() != time.UTC {
		t.Fatalf("last login: %v", got.LastLoginAt)
	}
	if got.UpdatedAt != user.UpdatedAt {
		t.Fatalf("updated at: %v != %v", got.UpdatedAt, user.UpdatedAt)
	}
	if _, err := db.GetUserByUsername("alice"); err != nil {
		t.Fatalf("GetUserByUsername: %v", err)
	}
	if p, err := db.GetUserByProviderUID("github", "42"); err != nil || p.Id != "u1" {
		t.Fatalf("GetUserByProviderUID: %v %v", p, err)
	}

	// Partial update, then a provider change re-points the index.
	user.Active = false
	user.LastLoginAt = nil
	user.ExternalAuthProviders = map[string]model.ExternalProvider{"github": {ProviderUID: "43"}}
	if err := db.SaveUser(user, []string{"Active", "LastLoginAt", "ExternalAuthProviders"}); err != nil {
		t.Fatalf("SaveUser update: %v", err)
	}
	got, _ = db.GetUser("u1")
	if got.Active || got.LastLoginAt != nil {
		t.Fatalf("update not applied: %+v", got)
	}
	if _, err := db.GetUserByProviderUID("github", "42"); err == nil {
		t.Fatal("stale provider index row remains")
	}
	if _, err := db.GetUserByProviderUID("github", "43"); err != nil {
		t.Fatalf("new provider index: %v", err)
	}

	if has, err := db.HasUsers(); err != nil || !has {
		t.Fatalf("HasUsers: %v %v", has, err)
	}
	if users, err := db.GetUsers(); err != nil || len(users) != 1 {
		t.Fatalf("GetUsers: %d %v", len(users), err)
	}
	if err := db.DeleteUser(user); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if _, err := db.GetUser("u1"); err == nil {
		t.Fatal("user not deleted")
	}
}

func TestLiveSpaceFlow(t *testing.T) {
	db := newLiveDriver(t)

	space := &model.Space{
		Id:        "s1",
		UserId:    "u1",
		Name:      "dev",
		Shares:    []string{"u2"},
		AltNames:  []model.AltNameEntry{{Name: "web", Port: 8080}},
		CreatedAt: time.Now(),
		UpdatedAt: hlc.Now(),
	}
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatalf("SaveSpace: %v", err)
	}

	got, err := db.GetSpace("s1")
	if err != nil {
		t.Fatalf("GetSpace: %v", err)
	}
	if len(got.AltNames) != 1 || got.AltNames[0].Port != 8080 {
		t.Fatalf("alt names: %+v", got.AltNames)
	}

	// The share makes the space visible to u2 by name and in their list.
	if s, err := db.GetSpaceByName("u2", "dev"); err != nil || s.Id != "s1" {
		t.Fatalf("GetSpaceByName shared: %v %v", s, err)
	}
	if spaces, err := db.GetSpacesForUser("u2"); err != nil || len(spaces) != 1 {
		t.Fatalf("GetSpacesForUser shared: %d %v", len(spaces), err)
	}
	if spaces, err := db.GetSpacesForUser("u3"); err != nil || len(spaces) != 0 {
		t.Fatalf("GetSpacesForUser other: %d %v", len(spaces), err)
	}

	// A second space with the same name for the same user is refused.
	dup := &model.Space{Id: "s2", UserId: "u1", Name: "dev", CreatedAt: time.Now()}
	if err := db.SaveSpace(dup, nil); err == nil {
		t.Fatal("duplicate space name accepted")
	}

	space.AltNames = []model.AltNameEntry{{Name: "api", Port: 9000}}
	space.IsDeployed = true
	if err := db.SaveSpace(space, []string{"AltNames", "IsDeployed"}); err != nil {
		t.Fatalf("SaveSpace update: %v", err)
	}
	got, _ = db.GetSpace("s1")
	if !got.IsDeployed || len(got.AltNames) != 1 || got.AltNames[0].Name != "api" {
		t.Fatalf("update not applied: %+v", got)
	}

	if spaces, err := db.GetSpaces(); err != nil || len(spaces) != 1 {
		t.Fatalf("GetSpaces: %d %v", len(spaces), err)
	}
	if err := db.DeleteSpace(space); err != nil {
		t.Fatalf("DeleteSpace: %v", err)
	}
	if spaces, _ := db.GetSpaces(); len(spaces) != 0 {
		t.Fatalf("space not deleted: %d", len(spaces))
	}
}

// Names ignore case, as in the other drivers: browsers lower-case hosts.
func TestLiveSpaceNameCase(t *testing.T) {
	db := newLiveDriver(t)

	save := func(id, userId, name string, shares []string, altNames ...string) error {
		space := &model.Space{Id: id, UserId: userId, Name: name, Shares: shares, CreatedAt: time.Now(), UpdatedAt: hlc.Now()}
		for _, alt := range altNames {
			space.AltNames = append(space.AltNames, model.AltNameEntry{Name: alt, Port: 8080})
		}
		return db.SaveSpace(space, nil)
	}
	mustSave := func(id, userId, name string, shares []string, altNames ...string) {
		t.Helper()
		if err := save(id, userId, name, shares, altNames...); err != nil {
			t.Fatalf("SaveSpace %s %s: %v", id, name, err)
		}
	}
	wantSpace := func(userId, name, id string) {
		t.Helper()
		if s, err := db.GetSpaceByName(userId, name); err != nil || s.Id != id {
			t.Fatalf("GetSpaceByName %s %s: %+v %v, want %s", userId, name, s, err, id)
		}
	}

	mustSave("s1", "u1", "MyApp", nil, "MyWeb")
	wantSpace("u1", "myapp", "s1")
	wantSpace("u1", "MYWEB", "s1")

	// The user's own space comes before a shared one, even one whose name
	// matches exactly.
	mustSave("s2", "u2", "myapp", []string{"u1"})
	mustSave("s3", "u2", "Shared", []string{"u1"})
	wantSpace("u1", "myapp", "s1")
	wantSpace("u1", "shared", "s3")

	// Names differing only by case are refused, and nothing is saved.
	for _, names := range [][]string{{"myapp"}, {"myweb"}, {"other", "myapp"}, {"other", "myweb"}, {"other", "Other"}, {"other", "alt", "Alt"}} {
		if err := save("s4", "u1", names[0], nil, names[1:]...); err == nil {
			t.Fatalf("names %v accepted", names)
		}
		if _, err := db.GetSpace("s4"); err == nil {
			t.Fatalf("space with refused names %v saved", names)
		}
	}

	// The case alone of a space's own names can be changed.
	mustSave("s1", "u1", "myapp", nil, "myweb")
	got, err := db.GetSpace("s1")
	if err != nil || got.Name != "myapp" || len(got.AltNames) != 1 || got.AltNames[0].Name != "myweb" {
		t.Fatalf("case-only rename: %+v %v", got, err)
	}

	// A database from before may hold names differing only by case: an exact
	// match comes first, then the lowest ID, and both can still be saved.
	for _, row := range [][]string{{"s0", "", "MYAPP"}, {"s5", "s1", "MyWeb"}} {
		if _, err := db.connection.Exec(`INSERT INTO spaces (space_id, parent_space_id, user_id, name, description, zone, created_at) VALUES (?, ?, 'u1', ?, '8080', '', now())`, row[0], row[1], row[2]); err != nil {
			t.Fatal(err)
		}
	}
	wantSpace("u1", "myapp", "s1")
	wantSpace("u1", "MYAPP", "s0")
	wantSpace("u1", "MyApp", "s0")
	mustSave("s0", "u1", "MYAPP", nil)
	mustSave("s1", "u1", "myapp", nil, "myweb", "MyWeb")
	if got, err := db.GetSpace("s1"); err != nil || len(got.AltNames) != 2 {
		t.Fatalf("legacy alt names: %+v %v", got, err)
	}
	// Dropping one of the pair keeps the other.
	mustSave("s1", "u1", "myapp", nil, "MyWeb")
	if got, err := db.GetSpace("s1"); err != nil || len(got.AltNames) != 1 || got.AltNames[0].Name != "MyWeb" {
		t.Fatalf("legacy alt name dropped: %+v %v", got, err)
	}
}

func TestLiveSessionFlow(t *testing.T) {
	db := newLiveDriver(t)

	session := &model.Session{Id: "sess-1", UserId: "u1", Ip: "127.0.0.1", ExpiresAfter: time.Now().Add(time.Hour), UpdatedAt: hlc.Now()}
	if err := db.SaveSession(session); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	got, err := db.GetSession("sess-1")
	if err != nil || got == nil || got.UserId != "u1" {
		t.Fatalf("GetSession: %v %v", got, err)
	}

	// A user switch moves the session to the new user.
	session.OriginalUserId = "u1"
	session.UserId = "u2"
	if err := db.SaveSession(session); err != nil {
		t.Fatalf("SaveSession switch: %v", err)
	}
	if s, _ := db.GetSessionsForUser("u1"); len(s) != 0 {
		t.Fatalf("session still listed under the old user: %d", len(s))
	}
	if s, _ := db.GetSessionsForUser("u2"); len(s) != 1 || s[0].OriginalUserId != "u1" {
		t.Fatalf("GetSessionsForUser: %+v", s)
	}

	expired := &model.Session{Id: "sess-2", UserId: "u1", ExpiresAfter: time.Now().Add(-time.Minute)}
	if err := db.SaveSession(expired); err != nil {
		t.Fatalf("SaveSession expired: %v", err)
	}
	if s, err := db.GetSession("sess-2"); err != nil || s != nil {
		t.Fatalf("expired session returned: %v %v", s, err)
	}
	if all, _ := db.GetSessions(); len(all) != 1 {
		t.Fatalf("GetSessions: %d", len(all))
	}

	if s, err := db.GetSession("missing"); err != nil || s != nil {
		t.Fatalf("missing session: %v %v", s, err)
	}
	if err := db.DeleteSession(session); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if s, _ := db.GetSession("sess-1"); s != nil {
		t.Fatal("session not deleted")
	}
}

func TestLiveMiscFlow(t *testing.T) {
	db := newLiveDriver(t)

	// Groups is a reserved word.
	if err := db.SaveGroup(&model.Group{Id: "g1", Name: "devs", MaxSpaces: 3}); err != nil {
		t.Fatalf("SaveGroup: %v", err)
	}
	if err := db.SaveGroup(&model.Group{Id: "g1", Name: "developers", MaxSpaces: 3}); err != nil {
		t.Fatalf("SaveGroup update: %v", err)
	}
	if groups, err := db.GetGroups(); err != nil || len(groups) != 1 || groups[0].Name != "developers" {
		t.Fatalf("GetGroups: %+v %v", groups, err)
	}

	if err := db.SaveCfgValue(&model.CfgValue{Name: "node_id", Value: "abc"}); err != nil {
		t.Fatalf("SaveCfgValue: %v", err)
	}
	if v, err := db.GetCfgValue("node_id"); err != nil || v.Value != "abc" {
		t.Fatalf("GetCfgValue: %v %v", v, err)
	}

	conv := &model.Conversation{Id: "c1", UserId: "u1", Title: "one", Data: "{}", CreatedAt: time.Now(), UpdatedAt: hlc.Now()}
	if err := db.SaveConversation(conv); err != nil {
		t.Fatalf("SaveConversation: %v", err)
	}
	conv.Title = "two"
	if err := db.SaveConversation(conv); err != nil {
		t.Fatalf("SaveConversation upsert: %v", err)
	}
	if c, err := db.GetConversation("u1", "c1"); err != nil || c.Title != "two" {
		t.Fatalf("GetConversation: %v %v", c, err)
	}

	sample := &model.SpaceUsageSample{Id: "su1", SpaceId: "s1", UserId: "u1", BucketKind: model.SpaceUsageBucketMinute, BucketStart: time.Now().Truncate(time.Minute), CPUPercent: 12.5, MemoryUsedBytes: 1 << 40, CreatedAt: time.Now()}
	for i := 0; i < 2; i++ {
		if err := db.SaveSpaceUsageSample(sample); err != nil {
			t.Fatalf("SaveSpaceUsageSample %d: %v", i, err)
		}
		sample.CPUPercent = 50
	}
	samples, err := db.GetSpaceUsageSamples("s1", model.SpaceUsageBucketMinute, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if err != nil || len(samples) != 1 || samples[0].CPUPercent != 50 || samples[0].MemoryUsedBytes != 1<<40 {
		t.Fatalf("GetSpaceUsageSamples: %+v %v", samples, err)
	}

	for _, zones := range [][]string{nil, {"core"}} {
		skill := &model.Skill{Id: fmt.Sprintf("sk%d", len(zones)), Name: "review", Zones: zones, Active: true, CreatedAt: time.Now()}
		if err := db.SaveSkill(skill, nil); err != nil {
			t.Fatalf("SaveSkill: %v", err)
		}
	}
	if skills, err := db.GetSkillsByName("review"); err != nil || len(skills) != 2 || len(skills[0].Zones) != 1 {
		t.Fatalf("GetSkillsByName zone order: %+v %v", skills, err)
	}

	token := &model.Token{Id: "t1", UserId: "u1", Name: "ci", ExpiresAfter: time.Now().Add(time.Hour), Scopes: []string{"mcp"}, Audience: "https://knot.example.com/mcp"}
	if err := db.SaveToken(token); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
	if tk, err := db.GetToken("t1"); err != nil || len(tk.Scopes) != 1 || tk.Audience != "https://knot.example.com/mcp" {
		t.Fatalf("GetToken: %v %v", tk, err)
	}
}

func TestLivePoolFlow(t *testing.T) {
	db := newLiveDriver(t)

	// The migrations ran on the fresh database too, and only once.
	var applied int
	if err := db.connection.QueryRow("SELECT COUNT(*) FROM schema_migrations").Scan(&applied); err != nil || applied != len(migrations) {
		t.Fatalf("schema_migrations rows = %d (%v), want %d", applied, err, len(migrations))
	}

	pool := model.NewPoolDefinition("agents", "t1", "", 3, "u1")
	pool.LeaseMaxTime = -1
	pool.LeaseMaxExtensions = -1
	pool.CustomFields = []model.SpaceCustomField{{Name: "anthropic_api_key", Value: "sk-test"}, {Name: "region", Value: "eu"}}
	if err := db.SavePoolDefinition(pool, nil); err != nil {
		t.Fatalf("SavePoolDefinition: %v", err)
	}
	got, err := db.GetPoolDefinition(pool.Id)
	if err != nil || len(got.CustomFields) != 2 || got.CustomFields[1].Value != "eu" || got.LeaseMaxTime != -1 {
		t.Fatalf("GetPoolDefinition: %+v %v", got, err)
	}

	// An update of just the custom fields, as SaveCustomFields does through
	// savePool (all fields), then clearing them.
	got.CustomFields = []model.SpaceCustomField{{Name: "region", Value: "us"}}
	if err := db.SavePoolDefinition(got, nil); err != nil {
		t.Fatalf("SavePoolDefinition update: %v", err)
	}
	byName, err := db.GetPoolDefinitionByName("u1", "agents")
	if err != nil || len(byName.CustomFields) != 1 || byName.CustomFields[0].Value != "us" {
		t.Fatalf("GetPoolDefinitionByName: %+v %v", byName, err)
	}
	byName.CustomFields = nil
	if err := db.SavePoolDefinition(byName, []string{"CustomFields"}); err != nil {
		t.Fatalf("SavePoolDefinition clear: %v", err)
	}
	pools, err := db.GetPoolDefinitions()
	if err != nil || len(pools) != 1 || len(pools[0].CustomFields) != 0 {
		t.Fatalf("GetPoolDefinitions: %+v %v", pools, err)
	}
}

func TestLivePoolNameCase(t *testing.T) {
	db := newLiveDriver(t)

	pool := model.NewPoolDefinition("Agents", "t1", "", 1, "u1")
	if err := db.SavePoolDefinition(pool, nil); err != nil {
		t.Fatalf("SavePoolDefinition: %v", err)
	}
	if p, err := db.GetPoolDefinitionByName("u1", "agents"); err != nil || p.Id != pool.Id {
		t.Fatalf("GetPoolDefinitionByName ignoring case: %+v %v", p, err)
	}

	// With names differing only by case an exact match comes first.
	other := model.NewPoolDefinition("agents", "t1", "", 1, "u1")
	if err := db.SavePoolDefinition(other, nil); err != nil {
		t.Fatalf("SavePoolDefinition: %v", err)
	}
	for _, want := range []*model.PoolDefinition{pool, other} {
		if p, err := db.GetPoolDefinitionByName("u1", want.Name); err != nil || p.Id != want.Id {
			t.Fatalf("GetPoolDefinitionByName %s: %+v %v", want.Name, p, err)
		}
	}
}

// A deleted session stays deleted: a server that read it before a logout
// elsewhere saving a live copy afterwards must not revive it.
func TestLiveSessionKeepsDeletion(t *testing.T) {
	db := newLiveDriver(t)

	live := model.Session{Id: "sess-del", UserId: "u1", ExpiresAfter: time.Now().Add(time.Hour), UpdatedAt: hlc.Now()}
	if err := db.SaveSession(&live); err != nil {
		t.Fatal(err)
	}
	deleted := live
	deleted.IsDeleted = true
	deleted.UpdatedAt = hlc.Now()
	if err := db.SaveSession(&deleted); err != nil {
		t.Fatal(err)
	}
	late := live
	late.ExpiresAfter = time.Now().Add(2 * time.Hour)
	late.UpdatedAt = hlc.Now()
	if err := db.SaveSession(&late); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetSession("sess-del")
	if err != nil || got == nil || !got.IsDeleted {
		t.Fatalf("session after a late refresh = %+v, %v, want it still deleted", got, err)
	}
}

// The refresh_token column goes, and provider tokens earlier versions kept
// in a user's external_auth_providers go when the user is saved again, as
// the drop_provider_tokens data migration does.
func TestLiveDropProviderTokens(t *testing.T) {
	db := newLiveDriver(t)

	// A database from before: the column is back, with a token in it.
	if _, err := db.connection.Exec(`ALTER TABLE user_providers ADD COLUMN refresh_token TEXT`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.connection.Exec(migrations[5]); err != nil {
		t.Fatalf("migration 6: %v", err)
	}
	var cols int
	if err := db.connection.QueryRow(`SELECT COUNT(*) FROM information_schema.columns WHERE table_name = 'user_providers' AND column_name = 'refresh_token'`).Scan(&cols); err != nil || cols != 0 {
		t.Fatalf("refresh_token column still there: %d, %v", cols, err)
	}

	user := &model.User{Id: "u-tok", Username: "owner", Email: "owner@example.com", Active: true, UpdatedAt: hlc.Now(),
		ExternalAuthProviders: map[string]model.ExternalProvider{"google": {ProviderUID: "g1", Username: "o"}}}
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.connection.Exec(`UPDATE users SET external_auth_providers = ? WHERE user_id = ?`,
		`{"google":{"provider_uid":"g1","username":"o","token":"enc-access","refresh_token":"enc-refresh"}}`, user.Id); err != nil {
		t.Fatal(err)
	}

	loaded, err := db.GetUser(user.Id)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveUser(loaded, []string{"ExternalAuthProviders"}); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := db.connection.QueryRow(`SELECT external_auth_providers::text FROM users WHERE user_id = ?`, user.Id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "enc-") || !strings.Contains(stored, `"g1"`) {
		t.Errorf("external_auth_providers after rewrite = %s", stored)
	}
	if u, err := db.GetUserByProviderUID("google", "g1"); err != nil || u == nil || u.Id != user.Id {
		t.Errorf("provider lookup after rewrite: %v, %v", u, err)
	}
}

func TestLiveSessionKeepsNewerProviderToken(t *testing.T) {
	db := newLiveDriver(t)

	read := model.Session{Id: "sess-grant", UserId: "u1", ExpiresAfter: time.Now().Add(time.Hour), UpdatedAt: hlc.Now(),
		AuthProvider: "corp", ProviderToken: "old", ProviderTokenAt: hlc.Now()}
	if err := db.SaveSession(&read); err != nil {
		t.Fatal(err)
	}
	replaced := read
	replaced.ProviderToken = "new"
	replaced.ProviderTokenAt = hlc.Now()
	if err := db.SaveSession(&replaced); err != nil {
		t.Fatal(err)
	}
	late := read
	late.ExpiresAfter = time.Now().Add(2 * time.Hour)
	late.UpdatedAt = hlc.Now()
	if err := db.SaveSession(&late); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetSession("sess-grant")
	if err != nil || got == nil {
		t.Fatalf("session: %v, %v", got, err)
	}
	if got.ProviderToken != "new" || got.ProviderTokenAt != replaced.ProviderTokenAt || got.AuthProvider != "corp" {
		t.Errorf("session = %+v, want the newer grant kept", got)
	}
}

// liveSpaceRows returns every row of the spaces table, to see what changed.
func liveSpaceRows(t *testing.T, db *PostgresDriver) string {
	t.Helper()
	var rows string
	if err := db.connection.QueryRow("SELECT COALESCE(string_agg(s::text, E'\n' ORDER BY space_id), '') FROM spaces s").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

// saveOldSpace saves a space and then gives it its names directly, as earlier
// versions allowed names differing only by case.
func saveOldSpace(t *testing.T, db *PostgresDriver, space *model.Space, name string, altNames ...string) {
	t.Helper()
	space.Name = "tmp-" + space.Id
	space.CreatedAt = time.Now()
	space.UpdatedAt = hlc.FromTime(time.Now().Add(-time.Hour))
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatalf("SaveSpace: %v", err)
	}
	if _, err := db.connection.Exec("UPDATE spaces SET name = ? WHERE space_id = ?", name, space.Id); err != nil {
		t.Fatal(err)
	}
	for i, alt := range altNames {
		if _, err := db.connection.Exec("INSERT INTO spaces (space_id, parent_space_id, user_id, name, description, zone, created_at, updated_at) VALUES (?, ?, ?, ?, '8080', '', now(), 0)", fmt.Sprintf("%s-alt%d", space.Id, i), space.Id, space.UserId, alt); err != nil {
			t.Fatal(err)
		}
	}
}

// Of a user's names differing only by case, each is left with one space when
// the server starts.
func TestLiveRepairSpaceNames(t *testing.T) {
	type want struct {
		changed  bool
		name     string
		altNames []string
	}
	long := strings.Repeat("x", 61) + "-yz"
	tests := []struct {
		name   string
		spaces map[string][]string // ID to name and alt names
		edit   func(id string, space *model.Space)
		sql    string
		want   map[string]want
		lookup map[string]string
	}{
		{
			name:   "lower case keeps the name",
			spaces: map[string][]string{"s1": {"App"}, "s2": {"app"}, "s3": {"other", "App-1"}},
			want:   map[string]want{"s1": {true, "App-2", nil}, "s2": {false, "app", nil}, "s3": {false, "other", []string{"App-1"}}},
			lookup: map[string]string{"app": "s2", "app-1": "s3", "app-2": "s1"},
		},
		{
			name:   "no lower case one",
			spaces: map[string][]string{"s1": {"App"}, "s2": {"APP"}, "s3": {"aPP"}},
			want:   map[string]want{"s1": {false, "App", nil}, "s2": {true, "APP-1", nil}, "s3": {true, "aPP-2", nil}},
			lookup: map[string]string{"app": "s1", "app-1": "s2", "app-2": "s3"},
		},
		{
			name:   "length limit",
			spaces: map[string][]string{"s1": {long}, "s2": {strings.ToUpper(long)}},
			want:   map[string]want{"s1": {false, long, nil}, "s2": {true, strings.Repeat("X", 61) + "-1", nil}},
		},
		{
			name:   "name before alt name",
			spaces: map[string][]string{"s1": {"other", "app", "web"}, "s2": {"App"}},
			want:   map[string]want{"s1": {true, "other", []string{"web"}}, "s2": {false, "App", nil}},
			lookup: map[string]string{"app": "s2", "web": "s1"},
		},
		{
			name:   "two alt names",
			spaces: map[string][]string{"s1": {"one", "Web", "api"}, "s2": {"two", "web"}},
			want:   map[string]want{"s1": {true, "one", []string{"api"}}, "s2": {false, "two", []string{"web"}}},
			lookup: map[string]string{"web": "s2", "api": "s1"},
		},
		{
			name:   "within one space",
			spaces: map[string][]string{"s1": {"App", "app", "Web", "web"}},
			want:   map[string]want{"s1": {true, "App", []string{"web"}}},
			lookup: map[string]string{"app": "s1", "web": "s1"},
		},
		{
			name:   "deleted spaces and their alt names",
			spaces: map[string][]string{"s1": {"App", "Web"}, "s2": {"app", "web"}, "s3": {"gone", "APP"}},
			sql:    "UPDATE spaces SET is_deleted = TRUE WHERE space_id = 's2'; DELETE FROM spaces WHERE space_id = 's3'",
			want:   map[string]want{"s1": {false, "App", []string{"Web"}}},
		},
		{
			name:   "other users",
			spaces: map[string][]string{"s1": {"App"}, "s2": {"app"}},
			edit: func(id string, space *model.Space) {
				if id == "s2" {
					space.UserId = "u2"
					space.Shares = []string{"u1"}
				}
			},
			want: map[string]want{"s1": {false, "App", nil}, "s2": {false, "app", nil}},
		},
		{
			name:   "rename blocked",
			spaces: map[string][]string{"s1": {"app"}, "s2": {"App"}, "s3": {"APP"}, "s4": {"aPp"}, "s5": {"apP"}},
			edit: func(id string, space *model.Space) {
				switch id {
				case "s2":
					space.PoolId = "p1"
				case "s3":
					space.Stack, space.StackPrefix = "st", "app"
				case "s4":
					space.TemplateId, space.TemplateHash = "named", "h"
				case "s5":
					space.TemplateId, space.TemplateHash = "plain", "h"
				}
			},
			want: map[string]want{"s1": {false, "app", nil}, "s2": {false, "App", nil}, "s3": {false, "APP", nil}, "s4": {false, "aPp", nil}, "s5": {true, "apP-1", nil}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newLiveDriver(t)
			for _, template := range []*model.Template{{Id: "plain", Name: "plain"}, {Id: "named", Name: "named", Volumes: "volumes:\n  ${{ .space.name }}-home:"}} {
				if err := db.SaveTemplate(template, nil); err != nil {
					t.Fatal(err)
				}
			}
			for id, names := range tt.spaces {
				space := &model.Space{Id: id, UserId: "u1"}
				if tt.edit != nil {
					tt.edit(id, space)
				}
				saveOldSpace(t, db, space, names[0], names[1:]...)
			}
			for _, stmt := range strings.Split(tt.sql, ";") {
				if _, err := db.connection.Exec(stmt); err != nil {
					t.Fatal(err)
				}
			}
			before := map[string]*model.Space{}
			for id := range tt.want {
				before[id], _ = db.GetSpace(id)
			}
			db.removeDeadAltNames() // which a start does too
			rows := liveSpaceRows(t, db)

			if err := db.initialize(); err != nil {
				t.Fatalf("initialize: %v", err)
			}
			repaired := liveSpaceRows(t, db)
			anyChanged := false
			for id, want := range tt.want {
				got, err := db.GetSpace(id)
				if err != nil {
					t.Fatal(err)
				}
				var altNames []string
				for _, alt := range got.AltNames {
					altNames = append(altNames, alt.Name)
				}
				if got.Name != want.name || !slices.Equal(altNames, want.altNames) {
					t.Errorf("%s = %s %v, want %s %v", id, got.Name, altNames, want.name, want.altNames)
				}
				if changed := got.UpdatedAt.After(before[id].UpdatedAt); changed != want.changed {
					t.Errorf("%s UpdatedAt changed = %v, want %v", id, changed, want.changed)
				}
				anyChanged = anyChanged || want.changed
			}
			if !anyChanged && repaired != rows {
				t.Errorf("rows changed:\n%s\n%s", rows, repaired)
			}
			for name, id := range tt.lookup {
				if s, err := db.GetSpaceByName("u1", name); err != nil || s.Id != id {
					t.Errorf("GetSpaceByName(%s) = %+v %v, want %s", name, s, err, id)
				}
			}

			// The next start has nothing to do, and the spaces can be saved.
			if err := db.initialize(); err != nil {
				t.Fatalf("initialize again: %v", err)
			}
			if again := liveSpaceRows(t, db); again != repaired {
				t.Errorf("a second repair made changes:\n%s\n%s", repaired, again)
			}
			for id := range tt.want {
				space, _ := db.GetSpace(id)
				if err := db.SaveSpace(space, nil); err != nil {
					t.Errorf("SaveSpace %s after the repair: %v", id, err)
				}
			}
		})
	}
}

// Servers sharing the database can start together: each clash is put right
// once.
func TestLiveRepairSpaceNamesTogether(t *testing.T) {
	db := newLiveDriver(t)
	const users = 10
	for i := range users {
		userId := fmt.Sprintf("u%d", i)
		saveOldSpace(t, db, &model.Space{Id: userId + "-a", UserId: userId}, "App", "Web")
		saveOldSpace(t, db, &model.Space{Id: userId + "-b", UserId: userId}, "app", "web")
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			<-start
			db.repairSpaceNames()
		})
	}
	close(start)
	wg.Wait()
	for i := range users {
		a, errA := db.GetSpace(fmt.Sprintf("u%d-a", i))
		b, errB := db.GetSpace(fmt.Sprintf("u%d-b", i))
		if errA != nil || errB != nil {
			t.Fatal(errA, errB)
		}
		if a.Name != "App-1" || len(a.AltNames) != 0 || b.Name != "app" || len(b.AltNames) != 1 {
			t.Errorf("after repairs together: %s %v and %s %v", a.Name, a.AltNames, b.Name, b.AltNames)
		}
	}
}

// deletedSpace returns the space as it is saved when deleted, still with its
// alt names, as other servers may send it.
func deletedSpace(id string, altNames ...string) *model.Space {
	space := &model.Space{Id: id, UserId: "u1", Name: id, IsDeleted: true, StartedAt: time.Now(), CreatedAt: time.Now(), UpdatedAt: hlc.Now()}
	for _, alt := range altNames {
		space.AltNames = append(space.AltNames, model.AltNameEntry{Name: alt, Port: 8080})
	}
	return space
}

// However a space is deleted its alt names are free at once, and stay so when
// its deleted record is saved again.
func TestLiveDeletedSpaceFreesAltNames(t *testing.T) {
	tests := map[string]func(db *PostgresDriver) error{
		"marked deleted": func(db *PostgresDriver) error {
			return db.SaveSpace(deletedSpace("s1", "web", "api"), []string{"IsDeleted", "Name", "DependsOn", "UpdatedAt"})
		},
		"full save": func(db *PostgresDriver) error {
			return db.SaveSpace(deletedSpace("s1", "web", "api"), nil)
		},
		"removed": func(db *PostgresDriver) error {
			return db.DeleteSpace(deletedSpace("s1"))
		},
	}
	for name, deleteSpace := range tests {
		t.Run(name, func(t *testing.T) {
			db := newLiveDriver(t)
			if err := saveLiveSpace(db, "s1", "app", "web", "api"); err != nil {
				t.Fatalf("SaveSpace: %v", err)
			}
			if err := deleteSpace(db); err != nil {
				t.Fatalf("delete: %v", err)
			}
			if s, err := db.GetSpaceByName("u1", "web"); err == nil {
				t.Errorf("alt name still leads to %s", s.Id)
			}
			if err := saveLiveSpace(db, "s2", "web", "api"); err != nil {
				t.Fatalf("names of the deleted space refused: %v", err)
			}

			// The deleted record arrives from another server, then a save made
			// from a copy of the space read before it was deleted
			if err := db.SaveSpace(deletedSpace("s1", "web", "other"), nil); err != nil {
				t.Fatalf("full save of the deleted space: %v", err)
			}
			late := deletedSpace("s1", "other")
			late.IsDeleted = false
			if err := db.SaveSpace(late, []string{"AltNames", "UpdatedAt"}); err != nil {
				t.Fatalf("late save: %v", err)
			}
			if s, err := db.GetSpace("s1"); err != nil || !s.IsDeleted || len(s.AltNames) != 0 {
				t.Errorf("deleted space: %+v %v", s, err)
			}
			if err := saveLiveSpace(db, "s3", "other"); err != nil {
				t.Errorf("name of the deleted space refused: %v", err)
			}
			for _, name := range []string{"web", "api"} {
				if s, err := db.GetSpaceByName("u1", name); err != nil || s.Id != "s2" {
					t.Errorf("GetSpaceByName %s: %+v %v", name, s, err)
				}
			}
		})
	}
}

// Alt name rows earlier versions left, for deleted spaces and those since
// cleaned up, are removed at start. Other spaces keep theirs.
func TestLiveStartFreesDeadAltNames(t *testing.T) {
	db := newLiveDriver(t)
	for id, names := range map[string][]string{"s1": {"app", "web"}, "s2": {"app2", "api"}, "s3": {"app3", "live"}} {
		if err := saveLiveSpace(db, id, names[0], names[1:]...); err != nil {
			t.Fatalf("SaveSpace: %v", err)
		}
	}
	for _, stmt := range []string{"UPDATE spaces SET is_deleted = TRUE, name = 's1' WHERE space_id = 's1'", "DELETE FROM spaces WHERE space_id = 's2'"} {
		if _, err := db.connection.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}

	if err := db.initialize(); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if s, err := db.GetSpaceByName("u1", "live"); err != nil || s.Id != "s3" {
		t.Errorf("live space lost its alt name: %+v %v", s, err)
	}
	if err := saveLiveSpace(db, "s4", "web", "api"); err != nil {
		t.Errorf("names left by deleted spaces refused: %v", err)
	}
}

func saveLiveSpace(db *PostgresDriver, id, name string, altNames ...string) error {
	space := deletedSpace(id, altNames...)
	space.Name, space.IsDeleted = name, false
	return db.SaveSpace(space, nil)
}

// A deleted variable isn't found by its name, nor hides a new one of that name.
func TestLiveTemplateVarByName(t *testing.T) {
	db := newLiveDriver(t)
	old := model.NewTemplateVar("NAME", nil, false, "old", false, false, "u1")
	old.IsDeleted = true
	if err := db.SaveTemplateVar(old); err != nil {
		t.Fatal(err)
	}
	if got, err := db.GetTemplateVarByName("NAME"); err == nil {
		t.Errorf("the deleted variable was found: %v", got.Id)
	}
	now := model.NewTemplateVar("NAME", nil, false, "new", false, false, "u1")
	if err := db.SaveTemplateVar(now); err != nil {
		t.Fatal(err)
	}
	if got, err := db.GetTemplateVarByName("NAME"); err != nil || got.Id != now.Id {
		t.Errorf("found %v, %v, want the new variable", got, err)
	}
}

// A database from before gets the start_failed column, false for the spaces it
// has, and it is saved with the rest or by itself.
func TestLiveSpaceStartFailed(t *testing.T) {
	db := newLiveDriver(t)

	space := &model.Space{Id: "s-failed", UserId: "u1", Name: "app", StartedAt: time.Now(), CreatedAt: time.Now(), UpdatedAt: hlc.Now()}
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.connection.Exec("ALTER TABLE spaces DROP COLUMN start_failed"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.connection.Exec("DELETE FROM schema_migrations WHERE version >= 14"); err != nil {
		t.Fatal(err)
	}
	if err := db.initialize(); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if got, err := db.GetSpace(space.Id); err != nil || got.StartFailed {
		t.Fatalf("after the upgrade: %+v %v", got, err)
	}

	for _, fields := range [][]string{{"StartFailed"}, nil} {
		for _, failed := range []bool{true, false} {
			space.StartFailed = failed
			if err := db.SaveSpace(space, fields); err != nil {
				t.Fatal(err)
			}
			if got, err := db.GetSpace(space.Id); err != nil || got.StartFailed != failed {
				t.Errorf("saved %v by %v: %+v %v", failed, fields, got, err)
			}
		}
	}
}

// A database from before gets the columns of what was last asked of a space,
// empty for the spaces it has, and they are saved with the rest or by themselves.
func TestLiveSpaceAsked(t *testing.T) {
	db := newLiveDriver(t)

	space := &model.Space{Id: "s-asked", UserId: "u1", Name: "app", StartedAt: time.Now(), CreatedAt: time.Now(), UpdatedAt: hlc.Now()}
	if err := db.SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{"ALTER TABLE spaces DROP COLUMN asked_at", "ALTER TABLE spaces DROP COLUMN asked_to_run", "DELETE FROM schema_migrations WHERE version >= 15"} {
		if _, err := db.connection.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.initialize(); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if got, err := db.GetSpace(space.Id); err != nil || got.AskedAt != 0 || got.AskedToRun {
		t.Fatalf("after the upgrade: %+v %v", got, err)
	}

	for _, fields := range [][]string{{"AskedAt", "AskedToRun"}, nil} {
		for _, toRun := range []bool{true, false} {
			space.AskedAt, space.AskedToRun = hlc.Now(), toRun
			if err := db.SaveSpace(space, fields); err != nil {
				t.Fatal(err)
			}
			if got, err := db.GetSpace(space.Id); err != nil || got.AskedAt != space.AskedAt || got.AskedToRun != toRun {
				t.Errorf("saved %v by %v: %+v %v", toRun, fields, got, err)
			}
		}
	}
}
