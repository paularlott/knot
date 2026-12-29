package driver_badgerdb

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/dgraph-io/badger/v4"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
)

func newNameTestDriver(t *testing.T) *BadgerDbDriver {
	t.Helper()
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}, Zone: "test"})
	t.Cleanup(func() { config.SetServerConfig(prev) })

	db := &BadgerDbDriver{}
	if err := db.Connect(); err != nil {
		t.Fatal(err)
	}
	return db
}

// setNameEntry points a name in the index at a space, or removes it for "",
// to leave the index as earlier versions could.
func setNameEntry(t *testing.T, db *BadgerDbDriver, userId, name, id string) {
	t.Helper()
	key := []byte(fmt.Sprintf("SpacesByUserIdByName:%s:%s", userId, strings.ToLower(name)))
	if err := db.connection.Update(func(txn *badger.Txn) error {
		if id == "" {
			return txn.Delete(key)
		}
		return txn.Set(key, []byte(id))
	}); err != nil {
		t.Fatal(err)
	}
}

func saveNamed(db *BadgerDbDriver, id, userId, name string, fields []string, altNames ...string) error {
	space := &model.Space{Id: id, UserId: userId, Name: name}
	for _, alt := range altNames {
		space.AltNames = append(space.AltNames, model.AltNameEntry{Name: alt, Port: 8080})
	}
	return db.SaveSpace(space, fields)
}

func mustSaveNamed(t *testing.T, db *BadgerDbDriver, id, userId, name string, fields []string, altNames ...string) {
	t.Helper()
	if err := saveNamed(db, id, userId, name, fields, altNames...); err != nil {
		t.Fatalf("SaveSpace %s %s %v: %v", id, name, altNames, err)
	}
}

// wantNamed checks the space a name leads to, "" for none.
func wantNamed(t *testing.T, db *BadgerDbDriver, userId, name, id string) {
	t.Helper()
	got := ""
	space, err := db.GetSpaceByName(userId, name)
	if err == nil {
		got = space.Id
	}
	if got != id {
		t.Fatalf("GetSpaceByName(%s, %s) = %q (%v), want %q", userId, name, got, err, id)
	}
}

// A partial save that includes the alt names keeps the name index in step.
func TestSpaceAltNamesPartialSave(t *testing.T) {
	db := newNameTestDriver(t)
	fields := []string{"Name", "AltNames"}
	mustSaveNamed(t, db, "s1", "u1", "app", nil, "old", "keep")

	mustSaveNamed(t, db, "s1", "u1", "app", fields, "new", "keep")
	wantNamed(t, db, "u1", "new", "s1")
	wantNamed(t, db, "u1", "keep", "s1")
	wantNamed(t, db, "u1", "old", "")
	mustSaveNamed(t, db, "s2", "u1", "old", nil)

	// Names in use are refused, whatever their case, and nothing changes.
	for _, names := range [][]string{{"app", "OLD"}, {"Old", "new"}} {
		if err := saveNamed(db, "s1", "u1", names[0], fields, names[1:]...); err == nil {
			t.Fatalf("names %v accepted", names)
		}
	}
	if err := saveNamed(db, "s2", "u1", "old", fields, "New"); err == nil {
		t.Fatal("alt name of another space accepted")
	}
	wantNamed(t, db, "u1", "new", "s1")
	wantNamed(t, db, "u1", "old", "s2")

	// Without AltNames in the fields they are left alone.
	mustSaveNamed(t, db, "s1", "u1", "app2", []string{"Name"})
	wantNamed(t, db, "u1", "new", "s1")
	wantNamed(t, db, "u1", "keep", "s1")
	wantNamed(t, db, "u1", "app", "")
	if space, err := db.GetSpace("s1"); err != nil || len(space.AltNames) != 2 {
		t.Fatalf("alt names after a save without them: %+v %v", space, err)
	}
}

// The case alone of a name can change, and a name can move between the
// space's own name and its alt names in one save.
func TestSpaceNameCaseAndMoves(t *testing.T) {
	for _, fields := range [][]string{nil, {"Name", "AltNames"}} {
		db := newNameTestDriver(t)
		mustSaveNamed(t, db, "s1", "u1", "app", nil, "web")

		mustSaveNamed(t, db, "s1", "u1", "App", fields, "WEB")
		wantNamed(t, db, "u1", "app", "s1")
		wantNamed(t, db, "u1", "web", "s1")
		if space, err := db.GetSpace("s1"); err != nil || space.Name != "App" || space.AltNames[0].Name != "WEB" {
			t.Fatalf("case-only rename: %+v %v", space, err)
		}

		// Swapped, moved to an alt name, then back.
		mustSaveNamed(t, db, "s1", "u1", "web", fields, "app")
		wantNamed(t, db, "u1", "app", "s1")
		wantNamed(t, db, "u1", "web", "s1")
		mustSaveNamed(t, db, "s1", "u1", "main", fields, "web", "app")
		wantNamed(t, db, "u1", "main", "s1")
		wantNamed(t, db, "u1", "web", "s1")
		mustSaveNamed(t, db, "s1", "u1", "web", fields)
		wantNamed(t, db, "u1", "web", "s1")
		wantNamed(t, db, "u1", "main", "")
		wantNamed(t, db, "u1", "app", "")
	}
}

// An alt name an earlier version left out of the index is added by the next
// save with the alt names, unless another space has taken it since.
func TestSpaceMissingAltNameIndexed(t *testing.T) {
	for _, fields := range [][]string{nil, {"Name", "AltNames"}} {
		db := newNameTestDriver(t)
		mustSaveNamed(t, db, "s1", "u1", "app", nil, "web")
		setNameEntry(t, db, "u1", "web", "")
		wantNamed(t, db, "u1", "web", "")
		mustSaveNamed(t, db, "s1", "u1", "app", fields, "web")
		wantNamed(t, db, "u1", "web", "s1")

		// Taken since: s1 can still be saved, but loses the name to s2.
		setNameEntry(t, db, "u1", "web", "")
		mustSaveNamed(t, db, "s2", "u1", "web", nil)
		mustSaveNamed(t, db, "s1", "u1", "app", fields, "web", "extra")
		wantNamed(t, db, "u1", "web", "s2")
		wantNamed(t, db, "u1", "extra", "s1")
		if space, err := db.GetSpace("s1"); err != nil || len(space.AltNames) != 1 || space.AltNames[0].Name != "extra" {
			t.Fatalf("alt names after losing one: %+v %v", space, err)
		}

		// Nor does deleting a space still listing it take it from s2.
		if err := db.DeleteSpace(&model.Space{Id: "s1", UserId: "u1", Name: "app", AltNames: []model.AltNameEntry{{Name: "web"}}}); err != nil {
			t.Fatal(err)
		}
		wantNamed(t, db, "u1", "web", "s2")
	}
}

// An index entry for a space that is gone, deleted, or no longer has the name
// leads nowhere and doesn't keep the name from another space.
func TestSpaceStaleNameEntry(t *testing.T) {
	db := newNameTestDriver(t)
	mustSaveNamed(t, db, "s1", "u1", "app", nil)
	mustSaveNamed(t, db, "s2", "u1", "other", nil, "alt")
	for i, target := range []string{"gone", "s1"} {
		name, alt := fmt.Sprintf("name%d", i), fmt.Sprintf("alt%d", i)
		setNameEntry(t, db, "u1", name, target)
		setNameEntry(t, db, "u1", alt, target)
		wantNamed(t, db, "u1", name, "")
		mustSaveNamed(t, db, "s2", "u1", name, []string{"Name", "AltNames"}, alt)
		wantNamed(t, db, "u1", name, "s2")
		wantNamed(t, db, "u1", alt, "s2")
	}

	// A deleted space gives up its alt names, though its record keeps them.
	if err := db.SaveSpace(&model.Space{Id: "s2", UserId: "u1", Name: "s2", IsDeleted: true}, []string{"IsDeleted", "Name"}); err != nil {
		t.Fatal(err)
	}
	wantNamed(t, db, "u1", "alt1", "")
	mustSaveNamed(t, db, "s3", "u1", "alt1", nil)
	wantNamed(t, db, "u1", "alt1", "s3")
}

// A move to a user who has one of the names is refused, and the space stays.
func TestSpaceOwnerChange(t *testing.T) {
	db := newNameTestDriver(t)
	mustSaveNamed(t, db, "s1", "u1", "app", nil, "web")
	mustSaveNamed(t, db, "s2", "u2", "Web", nil)
	if err := saveNamed(db, "s1", "u2", "app", nil, "web"); err == nil {
		t.Fatal("alt name in use by the new owner accepted")
	}
	wantNamed(t, db, "u1", "app", "s1")
	mustSaveNamed(t, db, "s1", "u3", "app", nil, "web")
	wantNamed(t, db, "u3", "web", "s1")
	wantNamed(t, db, "u1", "app", "")
	wantNamed(t, db, "u1", "web", "")
}

// A shared space is found ignoring case, after the user's own spaces and with
// an exact match first. Its alt names are only for its owner.
func TestSharedSpaceByName(t *testing.T) {
	db := newNameTestDriver(t)
	for _, s := range [][]string{{"s1", "u2", "MyApp"}, {"s2", "u3", "MYAPP"}, {"s3", "u2", "Gone"}} {
		space := &model.Space{Id: s[0], UserId: s[1], Name: s[2], Shares: []string{"u1"}, AltNames: []model.AltNameEntry{{Name: "alt-" + s[0]}}}
		if err := db.SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
	}
	// A shared space whose record has been cleaned up doesn't get in the way.
	if err := db.connection.Update(func(txn *badger.Txn) error { return txn.Delete([]byte("Spaces:s3")) }); err != nil {
		t.Fatal(err)
	}
	wantNamed(t, db, "u1", "myapp", "s1")
	wantNamed(t, db, "u1", "MyApp", "s1")
	wantNamed(t, db, "u1", "MYAPP", "s2")
	wantNamed(t, db, "u1", "alt-s1", "")
	wantNamed(t, db, "u2", "ALT-s1", "s1")
	mustSaveNamed(t, db, "s4", "u1", "myApp", nil)
	wantNamed(t, db, "u1", "MYAPP", "s4")
}

// Cleanup removes a deleted space's record but not its index entries, which
// must not get in the way of the template's or the user's other spaces.
func TestSpaceListsSkipCleanedUp(t *testing.T) {
	db := newNameTestDriver(t)
	template := &model.Template{Id: "t1", Name: "base"}
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"s1", "s2"} {
		if err := db.SaveSpace(&model.Space{Id: id, UserId: "u1", TemplateId: "t1", Name: "app-" + id}, nil); err != nil {
			t.Fatal(err)
		}
	}
	markDeleted := func(id string) {
		t.Helper()
		if err := db.SaveSpace(&model.Space{Id: id, UserId: "u1", Name: id, IsDeleted: true}, []string{"IsDeleted", "Name"}); err != nil {
			t.Fatal(err)
		}
	}
	markDeleted("s1")
	if err := db.connection.Update(func(txn *badger.Txn) error { return txn.Delete([]byte("Spaces:s1")) }); err != nil {
		t.Fatal(err)
	}

	if spaces, err := db.GetSpacesByTemplateId("t1"); err != nil || len(spaces) != 1 || spaces[0].Id != "s2" {
		t.Errorf("GetSpacesByTemplateId = %+v, %v, want s2", spaces, err)
	}
	if spaces, err := db.GetSpacesForUser("u1"); err != nil || len(spaces) != 1 || spaces[0].Id != "s2" {
		t.Errorf("GetSpacesForUser = %+v, %v, want s2", spaces, err)
	}

	if err := db.DeleteTemplate(template); err == nil {
		t.Error("template in use deleted")
	}
	markDeleted("s2")
	if err := db.DeleteTemplate(template); err != nil {
		t.Errorf("DeleteTemplate: %v", err)
	}
}

func TestPoolByNameIgnoresCase(t *testing.T) {
	db := newNameTestDriver(t)
	if pool, err := db.GetPoolDefinitionByName("u1", "agents"); err == nil {
		t.Fatalf("missing pool: %+v, want an error", pool)
	}
	want := func(name, id string) {
		t.Helper()
		if pool, err := db.GetPoolDefinitionByName("u1", name); err != nil || pool == nil || pool.Id != id {
			t.Fatalf("GetPoolDefinitionByName(%s) = %+v %v, want %s", name, pool, err, id)
		}
	}
	upper := &model.PoolDefinition{Id: "p1", Name: "Agents", CreatedUserId: "u1"}
	lower := &model.PoolDefinition{Id: "p2", Name: "agents", CreatedUserId: "u1"}
	if err := db.SavePoolDefinition(upper, nil); err != nil {
		t.Fatal(err)
	}
	want("agents", "p1")
	if err := db.SavePoolDefinition(lower, nil); err != nil {
		t.Fatal(err)
	}
	want("Agents", "p1")
	want("agents", "p2")
	want("AGENTS", "p1")

	// Deleted pools are skipped.
	upper.IsDeleted = true
	if err := db.SavePoolDefinition(upper, nil); err != nil {
		t.Fatal(err)
	}
	want("Agents", "p2")
	lower.IsDeleted = true
	if err := db.SavePoolDefinition(lower, nil); err != nil {
		t.Fatal(err)
	}
	if pool, err := db.GetPoolDefinitionByName("u1", "agents"); err == nil {
		t.Fatalf("deleted pool: %+v, want an error", pool)
	}
}

// Of spaces saved at the same moment only one gets a name, whether as its own
// name or an alt name.
func TestSpaceNameSavedTogether(t *testing.T) {
	db := newNameTestDriver(t)
	const savers = 8
	for round := range 50 {
		name := fmt.Sprintf("app%d", round)
		start := make(chan struct{})
		errs := make([]error, savers)
		var wg sync.WaitGroup
		for i := range savers {
			wg.Go(func() {
				id := fmt.Sprintf("s%d-%d", round, i)
				<-start
				if i%2 == 0 {
					errs[i] = saveNamed(db, id, "u1", name, nil)
				} else {
					errs[i] = saveNamed(db, id, "u1", id, nil, name)
				}
			})
		}
		close(start)
		wg.Wait()

		saved := 0
		for _, err := range errs {
			if err == nil {
				saved++
			}
		}
		if saved != 1 {
			t.Fatalf("%d spaces saved with the name %s, want 1", saved, name)
		}
	}
}

// Saves, owner changes, which delete within a save, and deletes at the same
// time all finish, and leave each name with the space that has it.
func TestSpaceSavesAndDeletesTogether(t *testing.T) {
	db := newNameTestDriver(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			id := fmt.Sprintf("s%d", i)
			for range 50 {
				saveNamed(db, id, "u0", "app", nil)
				saveNamed(db, id, "u1", "app", nil)
				if space, err := db.GetSpace(id); err == nil {
					db.DeleteSpace(space)
				}
			}
			saveNamed(db, id, "u1", "app", nil)
		})
	}
	wg.Wait()

	spaces, err := db.GetSpaces()
	if err != nil || len(spaces) != 1 {
		t.Fatalf("%d spaces with the same name, want 1 (%v)", len(spaces), err)
	}
	wantNamed(t, db, "u1", "app", spaces[0].Id)
}

func TestSpaceStartFailedSaved(t *testing.T) {
	db := newNameTestDriver(t)
	mustSaveNamed(t, db, "s1", "u1", "app", nil)
	for _, failed := range []bool{false, true, false} {
		if err := db.SaveSpace(&model.Space{Id: "s1", UserId: "u1", StartFailed: failed}, []string{"IsPending", "StartFailed"}); err != nil {
			t.Fatal(err)
		}
		if space, err := db.GetSpace("s1"); err != nil || space.StartFailed != failed || space.Name != "app" {
			t.Errorf("saved %v: %+v %v", failed, space, err)
		}
	}
}

func TestSpaceAskedSaved(t *testing.T) {
	db := newNameTestDriver(t)
	mustSaveNamed(t, db, "s1", "u1", "app", nil)
	for i, toRun := range []bool{true, false} {
		at := hlc.Now()
		fields := [][]string{{"AskedAt", "AskedToRun"}, nil}[i]
		if err := db.SaveSpace(&model.Space{Id: "s1", UserId: "u1", Name: "app", AskedAt: at, AskedToRun: toRun}, fields); err != nil {
			t.Fatal(err)
		}
		if space, err := db.GetSpace("s1"); err != nil || space.AskedAt != at || space.AskedToRun != toRun {
			t.Errorf("saved %v: %+v %v", toRun, space, err)
		}
	}
}
