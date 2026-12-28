package driver_badgerdb

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/paularlott/gossip/hlc"

	"github.com/paularlott/knot/internal/database/model"
)

// runRepair starts again on the same database, as after an upgrade.
func runRepair(t *testing.T, db *BadgerDbDriver) *BadgerDbDriver {
	t.Helper()
	if err := db.connection.Close(); err != nil {
		t.Fatal(err)
	}
	db = &BadgerDbDriver{}
	if err := db.Connect(); err != nil {
		t.Fatal(err)
	}
	return db
}

func putValue(t *testing.T, db *BadgerDbDriver, key, value string) {
	t.Helper()
	if err := db.connection.Update(func(txn *badger.Txn) error { return txn.Set([]byte(key), []byte(value)) }); err != nil {
		t.Fatal(err)
	}
}

// storeValues returns everything in the database.
func storeValues(t *testing.T, db *BadgerDbDriver) map[string]string {
	t.Helper()
	values := map[string]string{}
	if err := db.connection.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			value, err := it.Item().ValueCopy(nil)
			if err != nil {
				return err
			}
			values[string(it.Item().Key())] = string(value)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return values
}

// oldSpace is a space as an earlier version could have left it: day orders
// spaces by when they were created.
func oldSpace(id, userId, name string, day int, altNames ...string) *model.Space {
	at := time.Date(2026, 1, day, 0, 0, 0, 0, time.UTC)
	space := &model.Space{Id: id, UserId: userId, Name: name, CreatedAt: at, UpdatedAt: hlc.FromTime(at), AltNames: []model.AltNameEntry{}}
	for i, alt := range altNames {
		space.AltNames = append(space.AltNames, model.AltNameEntry{Name: alt, Port: uint16(8000 + i)})
	}
	return space
}

// wantRecord checks a space's names, and that its UpdatedAt changed or, when
// it isn't meant to have changed, that its record is as it was put.
func wantRecord(t *testing.T, db *BadgerDbDriver, was *model.Space, changed bool, name string, altNames ...string) {
	t.Helper()
	got, err := db.GetSpace(was.Id)
	if err != nil {
		t.Fatal(err)
	}
	var alts []string
	for _, alt := range got.AltNames {
		alts = append(alts, alt.Name)
		if !slices.Contains(was.AltNames, alt) {
			t.Errorf("%s: alt name %v changed", was.Id, alt)
		}
	}
	if got.Name != name || !slices.Equal(alts, altNames) {
		t.Errorf("%s = %s %v, want %s %v", was.Id, got.Name, alts, name, altNames)
	}
	if changed && !got.UpdatedAt.After(was.UpdatedAt) {
		t.Errorf("%s changed without a newer UpdatedAt", was.Id)
	}
	if raw := storeValues(t, db)["Spaces:"+was.Id]; !changed && raw != spaceJSON(t, was) {
		t.Errorf("%s was saved: %s", was.Id, raw)
	}
}

func spaceJSON(t *testing.T, space *model.Space) string {
	t.Helper()
	space.NormalizeShares()
	space.NormalizeDependsOn()
	data, err := json.Marshal(space)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func putSpaces(t *testing.T, db *BadgerDbDriver, spaces ...*model.Space) {
	t.Helper()
	for _, space := range spaces {
		putValue(t, db, "Spaces:"+space.Id, spaceJSON(t, space))
		putValue(t, db, "SpacesByUserId:"+space.UserId+":"+space.Id, space.Id)
		for _, userId := range space.Shares {
			putValue(t, db, "SpacesByUserId:"+userId+":"+space.Id, space.Id)
		}
	}
}

// repairNames runs the repair, and again to check that changes nothing.
func repairNames(t *testing.T, db *BadgerDbDriver) *BadgerDbDriver {
	t.Helper()
	db = runRepair(t, db)
	before := storeValues(t, db)
	db = runRepair(t, db)
	if after := storeValues(t, db); !maps.Equal(before, after) {
		t.Errorf("a second repair made changes:\n%v\n%v", before, after)
	}
	return db
}

// Names with no index entry, or a stale one, are indexed without the spaces
// being saved.
func TestRepairIndexesNames(t *testing.T) {
	db := newNameTestDriver(t)
	s1 := oldSpace("s1", "u1", "App", 1, "Web", "api")
	s2 := oldSpace("s2", "u1", "other", 2)
	putSpaces(t, db, s1, s2)
	setNameEntry(t, db, "u1", "web", "gone")
	setNameEntry(t, db, "u1", "api", "s2")
	db = repairNames(t, db)
	for _, name := range []string{"app", "web", "api"} {
		wantNamed(t, db, "u1", name, "s1")
	}
	wantNamed(t, db, "u1", "other", "s2")
	wantRecord(t, db, s1, false, "App", "Web", "api")
	wantRecord(t, db, s2, false, "other")
}

// An alt name goes from the spaces it doesn't lead to, and with no valid
// index entry the oldest space has it.
func TestRepairSharedAltName(t *testing.T) {
	db := newNameTestDriver(t)
	s1 := oldSpace("s1", "u1", "one", 1, "a", "web", "b")
	s2 := oldSpace("s2", "u1", "two", 2, "Web")
	s5 := oldSpace("s5", "u1", "five", 3, "api")
	s4 := oldSpace("s4", "u1", "four", 3, "API")
	s3 := oldSpace("s3", "u1", "three", 4, "api")
	putSpaces(t, db, s1, s2, s3, s4, s5)
	setNameEntry(t, db, "u1", "web", "s2")
	db = repairNames(t, db)
	wantNamed(t, db, "u1", "web", "s2")
	wantNamed(t, db, "u1", "b", "s1")
	wantNamed(t, db, "u1", "api", "s4")
	wantRecord(t, db, s1, true, "one", "a", "b")
	wantRecord(t, db, s2, false, "two", "Web")
	wantRecord(t, db, s3, true, "three")
	wantRecord(t, db, s4, false, "four", "API")
	wantRecord(t, db, s5, true, "five")
}

// A space's own name comes before another's alt name.
func TestRepairNameBeforeAltName(t *testing.T) {
	db := newNameTestDriver(t)
	s1 := oldSpace("s1", "u1", "other", 1, "app", "web")
	s2 := oldSpace("s2", "u1", "App", 2)
	// Ahead of this server's clock, so the change must still be newer.
	s1.UpdatedAt = hlc.FromTime(time.Now().Add(24 * time.Hour))
	putSpaces(t, db, s1, s2)
	setNameEntry(t, db, "u1", "app", "s1")
	db = repairNames(t, db)
	wantNamed(t, db, "u1", "app", "s2")
	wantRecord(t, db, s1, true, "other", "web")
	wantRecord(t, db, s2, false, "App")
}

// Of spaces with the same name the one it leads to keeps it, else the oldest,
// and the others are numbered.
func TestRepairSameName(t *testing.T) {
	db := newNameTestDriver(t)
	long := strings.Repeat("x", 61) + "-yz"
	s1 := oldSpace("s1", "u1", "app", 1, "APP", "web")
	s2 := oldSpace("s2", "u1", "App", 2)
	s3 := oldSpace("s3", "u1", "aPP", 3)
	s4 := oldSpace("s4", "u1", "four", 4, "App-1")
	s6 := oldSpace("s6", "u1", long, 5)
	s5 := oldSpace("s5", "u1", long, 5)
	putSpaces(t, db, s1, s2, s3, s4, s5, s6)
	setNameEntry(t, db, "u1", "app", "s2")
	db = repairNames(t, db)
	wantNamed(t, db, "u1", "app", "s2")
	wantNamed(t, db, "u1", "app-1", "s4")
	wantNamed(t, db, "u1", "app-2", "s1")
	wantNamed(t, db, "u1", "app-3", "s3")
	wantRecord(t, db, s1, true, "app-2", "web")
	wantRecord(t, db, s2, false, "App")
	wantRecord(t, db, s3, true, "aPP-3")
	wantRecord(t, db, s4, false, "four", "App-1")
	wantRecord(t, db, s5, false, long)
	wantRecord(t, db, s6, true, strings.Repeat("x", 61)+"-1")
}

// A space isn't renamed when something goes by its name.
func TestRepairRenameBlocked(t *testing.T) {
	db := newNameTestDriver(t)
	for _, template := range []*model.Template{{Id: "t1", Name: "plain"}, {Id: "t2", Name: "named", Volumes: "volumes:\n  ${{ .space.name }}-home:"}} {
		if err := db.SaveTemplate(template, nil); err != nil {
			t.Fatal(err)
		}
	}
	s1 := oldSpace("s1", "u1", "app", 1)
	started := oldSpace("s2", "u1", "app", 2)
	started.TemplateId, started.TemplateHash = "t1", "h"
	named := oldSpace("s3", "u1", "app", 3, "web")
	named.TemplateId, named.TemplateHash = "t2", "h"
	pool := oldSpace("s4", "u1", "app", 4)
	pool.PoolId = "p1"
	stack := oldSpace("s5", "u1", "app", 5)
	stack.Stack, stack.StackPrefix = "st", "app"
	missing := oldSpace("s6", "u1", "app", 6)
	missing.TemplateId, missing.TemplateHash = "gone", "h"
	putSpaces(t, db, s1, started, named, pool, stack, missing)
	db = repairNames(t, db)
	wantNamed(t, db, "u1", "app", "s1")
	wantNamed(t, db, "u1", "web", "s3")
	wantRecord(t, db, started, true, "app-1")
	wantRecord(t, db, named, false, "app", "web")
	wantRecord(t, db, pool, false, "app")
	wantRecord(t, db, stack, false, "app")
	wantRecord(t, db, missing, false, "app")
}

// Deleted spaces, other users' and shared spaces are no part of a clash.
func TestRepairLeavesOthers(t *testing.T) {
	db := newNameTestDriver(t)
	s1 := oldSpace("s1", "u1", "app", 5, "web")
	deleted := oldSpace("s2", "u1", "app", 1, "web")
	deleted.IsDeleted = true
	other := oldSpace("s3", "u2", "app", 2, "web")
	shared := oldSpace("s4", "u3", "App", 3, "Web")
	shared.Shares = []string{"u1"}
	putSpaces(t, db, s1, deleted, other, shared)
	setNameEntry(t, db, "u1", "app", "s2")
	setNameEntry(t, db, "u1", "web", "s2")
	db = repairNames(t, db)
	wantNamed(t, db, "u1", "app", "s1")
	wantNamed(t, db, "u1", "web", "s1")
	wantNamed(t, db, "u2", "web", "s3")
	wantNamed(t, db, "u3", "web", "s4")
	wantRecord(t, db, s1, false, "app", "web")
	wantRecord(t, db, deleted, false, "app", "web")
	wantRecord(t, db, other, false, "app", "web")
	wantRecord(t, db, shared, false, "App", "Web")
}

// A record that can't be read keeps its names, and the rest are repaired.
func TestRepairUnreadableSpace(t *testing.T) {
	db := newNameTestDriver(t)
	s1 := oldSpace("s1", "u1", "app", 1, "web")
	putSpaces(t, db, s1)
	putValue(t, db, "Spaces:bad", "{")
	setNameEntry(t, db, "u1", "web", "bad")
	db.repairSpaceNames()
	wantNamed(t, db, "u1", "app", "s1")
	values := storeValues(t, db)
	if values["Spaces:bad"] != "{" || values["SpacesByUserIdByName:u1:web"] != "bad" {
		t.Errorf("unreadable space's values changed: %v", values)
	}
	wantRecord(t, db, s1, false, "app", "web")
}

// Saving the alt names drops one that has gone to another space, from the
// record and from the space the caller goes on to use.
func TestSaveSpaceDropsLostAltName(t *testing.T) {
	for _, fields := range [][]string{nil, {"Name", "AltNames"}} {
		db := newNameTestDriver(t)
		s1 := oldSpace("s1", "u1", "app", 1, "web", "api")
		putSpaces(t, db, s1, oldSpace("s2", "u1", "Web", 2))
		setNameEntry(t, db, "u1", "web", "s2")

		// Not when the alt names aren't being saved.
		if err := db.SaveSpace(oldSpace("s1", "u1", "app", 1, "web", "api"), []string{"Description"}); err != nil {
			t.Fatal(err)
		}
		wantRecord(t, db, s1, false, "app", "web", "api")

		caller := oldSpace("s1", "u1", "app", 1, "web", "api")
		given := caller.AltNames
		if err := db.SaveSpace(caller, fields); err != nil {
			t.Fatal(err)
		}
		wantRecord(t, db, s1, true, "app", "api")
		wantNamed(t, db, "u1", "web", "s2")
		wantNamed(t, db, "u1", "api", "s1")
		if len(caller.AltNames) != 1 || caller.AltNames[0].Name != "api" || !caller.UpdatedAt.After(s1.UpdatedAt) {
			t.Errorf("caller's space = %v at %v", caller.AltNames, caller.UpdatedAt)
		}
		if given[0].Name != "web" || given[1].Name != "api" {
			t.Errorf("the caller's list was changed in place: %v", given)
		}
	}
}

// Two servers repairing the same record from a clock ahead of both don't give
// it one stamp: with different names, each would keep its own for good.
func TestRepairOnTwoServersStampsApart(t *testing.T) {
	ahead := hlc.FromTime(time.Now().Add(24 * time.Hour))
	var stamps []hlc.Timestamp
	for _, nodeId := range []string{"node a", "node b"} {
		db := newNameTestDriver(t)
		if err := db.SaveCfgValue(&model.CfgValue{Name: "node_id", Value: nodeId}); err != nil {
			t.Fatal(err)
		}
		s1, s2 := oldSpace("s1", "u1", "app", 1), oldSpace("s2", "u1", "App", 2)
		s2.UpdatedAt = ahead
		putSpaces(t, db, s1, s2)
		db = runRepair(t, db)
		space, err := db.GetSpace("s2")
		if err != nil || !space.UpdatedAt.After(ahead) {
			t.Fatalf("not repaired: %+v, %v", space, err)
		}
		stamps = append(stamps, space.UpdatedAt)
	}
	if stamps[0] == stamps[1] {
		t.Error("both gave it the same stamp")
	}
}
