package filestore

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// clock is a store's clock for tests, with the runs it has made.
type clock struct {
	t    time.Time
	made map[[2]string]time.Time
}

func newClock(stores ...*Store) *clock {
	c := &clock{t: time.Date(2026, 12, 23, 14, 30, 0, 0, time.UTC), made: map[[2]string]time.Time{}} // a Wednesday
	for _, s := range stores {
		s.now = func() time.Time { return c.t }
	}
	return c
}

func (c *clock) run(s *Store, forward time.Duration) {
	c.t = c.t.Add(forward)
	s.runSchedules(c.made)
}

func schedule(t *testing.T, s *Store, bucket string) SnapshotSchedule {
	t.Helper()
	list, err := s.SnapshotSchedules(admin, bucket)
	if err != nil || len(list) != 1 {
		t.Fatalf("schedules %+v, %v", list, err)
	}
	return list[0]
}

func TestScheduleTimes(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse("2006-01-02T15:04", s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	now := at("2026-12-24T14:30") // a Thursday
	for every, want := range map[string][2]string{
		EveryHour: {"2026-12-24T14:00", "2026-12-24T15:00"},
		EveryDay:  {"2026-12-24T00:00", "2026-12-25T00:00"},
		EveryWeek: {"2026-12-21T00:00", "2026-12-28T00:00"},
	} {
		c := SnapshotSchedule{Every: every, SetAt: now}
		if got := c.slot(now.In(time.FixedZone("x", 9*3600))); !got.Equal(at(want[0])) {
			t.Errorf("%s: slot %v", every, got)
		}
		if got := c.NextRun(now); !got.Equal(at(want[1])) {
			t.Errorf("%s: next %v", every, got)
		}
		c.SetAt = now.AddDate(0, -1, 0)
		if got := c.NextRun(now); !got.Equal(now) {
			t.Errorf("%s: one missed is next %v", every, got)
		}
	}
	sunday := SnapshotSchedule{Every: EveryWeek}
	if got := sunday.slot(at("2026-12-27T23:59")); !got.Equal(at("2026-12-21T00:00")) {
		t.Errorf("Sunday's week began %v", got)
	}
}

func TestSetSchedule(t *testing.T) {
	s := newStore(t)
	mustCreate(t, s, alice, "src")
	got, err := s.SetSnapshotSchedule(alice, "src", "/app/", "", 0)
	if err != nil || got.Path != "app" || got.Every != EveryDay || got.Keep != 7 || got.SetBy != "alice" {
		t.Fatalf("defaults: %+v, %v", got, err)
	}
	for _, c := range []struct {
		path, every string
		keep        int
		want        error
	}{{"a", "yearly", 1, ErrInvalidSchedule}, {"a", EveryDay, -1, ErrInvalidSchedule}, {"a", EveryDay, 169, ErrInvalidSchedule}, {".snapshots", EveryDay, 1, ErrSnapshotPath}} {
		if _, err := s.SetSnapshotSchedule(alice, "src", c.path, c.every, c.keep); !errors.Is(err, c.want) {
			t.Errorf("%+v: %v", c, err)
		}
	}
	if got, err := s.SetSnapshotSchedule(alice, "src", "app", EveryHour, 3); err != nil || got.Keep != 3 || schedule(t, s, "src").Every != EveryHour {
		t.Errorf("set again: %+v, %v", got, err)
	}
	for i := range MaxSchedules - 1 {
		if _, err := s.SetSnapshotSchedule(alice, "src", fmt.Sprint("p", i), EveryDay, 1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SetSnapshotSchedule(alice, "src", "more", EveryDay, 1); !errors.Is(err, ErrTooManySchedules) {
		t.Errorf("one too many: %v", err)
	}
	if err := s.RemoveSnapshotSchedule(alice, "src", "app/"); err != nil {
		t.Error(err)
	}
	if err := s.RemoveSnapshotSchedule(alice, "src", "app"); !errors.Is(err, ErrNoSuchSchedule) {
		t.Errorf("removing it again: %v", err)
	}
}

func TestScheduledSnapshots(t *testing.T) {
	s := newStore(t)
	c := newClock(s)
	mustCreate(t, s, alice, "src")
	put(t, s, alice, "src", "app/a", "0")
	s.SetSnapshotSchedule(alice, "src", "app", EveryDay, 2)

	c.run(s, 0) // not before the next time
	if n := len(listSnaps(t, s, "src", "")); n != 0 {
		t.Fatalf("%d snapshots at once", n)
	}
	c.run(s, 12*time.Hour)
	c.run(s, time.Minute)
	list := listSnaps(t, s, "src", "")
	sch := schedule(t, s, "src")
	if len(list) != 1 || list[0].Kind != SnapshotScheduled || list[0].By != "" || sch.LastResult != RunTaken || sch.LastSnapshot != list[0].Id {
		t.Fatalf("first run: %+v, %+v", list, sch)
	}

	// Nothing changed: skipped, and noted. Several missed: one is made.
	c.run(s, 24*time.Hour)
	if sch := schedule(t, s, "src"); sch.LastResult != RunUnchanged || sch.LastSnapshot != list[0].Id || len(listSnaps(t, s, "src", "")) != 1 {
		t.Errorf("unchanged: %+v", sch)
	}
	put(t, s, alice, "src", "app/a", "1")
	c.run(s, 5*24*time.Hour)
	c.run(s, time.Minute)
	if n := len(listSnaps(t, s, "src", "")); n != 2 {
		t.Errorf("%d snapshots after a week down", n)
	}

	// Only scheduled ones past the number kept go, and only this folder's.
	put(t, s, alice, "src", "app/sub/b", "b")
	user := take(t, s, "src", "app")
	put(t, s, alice, "src", "app/a", "2")
	restored, err := s.RestoreSnapshot(alice, "src", user.Id)
	if err != nil {
		t.Fatal(err)
	}
	below := take(t, s, "src", "app/sub")
	for i := range 5 {
		put(t, s, alice, "src", "app/a", fmt.Sprint("later ", i))
		c.run(s, 24*time.Hour)
	}
	var scheduled []string
	others := map[string]bool{}
	for _, i := range listSnaps(t, s, "src", "") {
		if i.Kind == SnapshotScheduled {
			scheduled = append(scheduled, read(t, s, alice, "src", i.Folder()+"a"))
		} else {
			others[i.Id] = true
		}
	}
	if !reflect.DeepEqual(scheduled, []string{"later 4", "later 3"}) {
		t.Errorf("scheduled snapshots kept: %v", scheduled)
	}
	if len(others) != 3 || !others[user.Id] || !others[below.Id] || !others[restored.Before.Id] {
		t.Errorf("others kept: %v", others)
	}

	// One left unfinished goes in time; a fresh one may be being made.
	name := func(age time.Duration) string {
		return SnapshotRoot + "app/" + c.t.Add(-age).Format(snapshotTimeFormat) + "-s00000"
	}
	old, fresh := name(48*time.Hour)+"1", name(-23*time.Hour)+"2"
	for _, to := range []string{old, fresh} {
		if _, _, _, err := s.snapshotOnce(alice, "src", "app", "src", to, 0, &Snapshot{Kind: SnapshotScheduled}); err != nil {
			t.Fatal(err)
		}
	}
	c.run(s, 24*time.Hour)
	if len(contents(t, s, "src", old)) != 0 || len(contents(t, s, "src", fresh)) == 0 {
		t.Error("the wrong unfinished snapshot was deleted")
	}

	// An empty folder is not a failure.
	for k := range contents(t, s, "src", "app/") {
		s.DeleteObject(alice, "src", k)
	}
	c.run(s, 24*time.Hour)
	if sch := schedule(t, s, "src"); sch.LastResult != RunEmpty || sch.LastError != "" {
		t.Errorf("empty: %+v", sch)
	}
}

func TestScheduledRunFails(t *testing.T) {
	var limit atomic.Int64
	dir := t.TempDir()
	quota := func(string) (int64, error) { return limit.Load(), nil }
	s := openStore(t, dir, quota)
	c := newClock(s)
	mustCreate(t, s, alice, "src")
	put(t, s, alice, "src", "a", "a")
	s.SetSnapshotSchedule(alice, "src", "", EveryHour, 2)
	limit.Store(1)
	c.run(s, time.Hour)
	sch := schedule(t, s, "src")
	if sch.LastResult != RunFailed || !strings.Contains(sch.LastError, "quota") || sch.LastRun.IsZero() {
		t.Fatalf("failed run: %+v", sch)
	}
	// Not tried again until its next time, by this server or after a restart.
	limit.Store(0)
	c.run(s, time.Minute)
	s.Close()
	s = openStore(t, dir, quota)
	defer s.Close()
	c = &clock{t: c.t, made: map[[2]string]time.Time{}}
	s.now = func() time.Time { return c.t }
	c.run(s, time.Minute)
	if len(listSnaps(t, s, "src", "")) != 0 {
		t.Error("tried again at once")
	}
	c.run(s, time.Hour)
	if sch := schedule(t, s, "src"); sch.LastResult != RunTaken || sch.LastError != "" || len(listSnaps(t, s, "src", "")) != 1 {
		t.Errorf("next time: %+v", sch)
	}
}

// Servers agree which of them makes the runs. When they can't see each other
// both do, and one of the two snapshots is dropped later.
func TestScheduleInACluster(t *testing.T) {
	cl, stores := newCluster(t, 2)
	a, b := stores[0], stores[1]
	c := newClock(a, b)
	mustCreate(t, a, alice, "src")
	put(t, a, alice, "src", "app/a", "0")
	a.SetSnapshotSchedule(alice, "src", "app", EveryDay, 5)
	other := &clock{made: map[[2]string]time.Time{}}
	both := func(forward time.Duration) {
		c.t = c.t.Add(forward)
		b.runSchedules(other.made)
		a.runSchedules(c.made)
	}

	both(24 * time.Hour)
	if la, lb := listSnaps(t, a, "src", ""), listSnaps(t, b, "src", ""); len(la) != 1 || !reflect.DeepEqual(snapIds(la), snapIds(lb)) {
		t.Fatalf("snapshots %v and %v", snapIds(la), snapIds(lb))
	}
	if sch := schedule(t, b, "src"); sch.LastResult != RunTaken {
		t.Errorf("status on the other server: %+v", sch)
	}

	// Apart, with different files in the folder.
	cl.setDown("node1", true)
	put(t, a, alice, "src", "app/a", "on a")
	put(t, b, alice, "src", "app/b", "on b")
	a.SetReplicator(nil)
	b.SetReplicator(nil)
	both(24 * time.Hour)
	a.SetReplicator(&memReplicator{c: cl, self: "node0"})
	b.SetReplicator(&memReplicator{c: cl, self: "node1"})
	cl.setDown("node1", false)
	antiEntropy(a, b)
	antiEntropy(a, b)
	list := listSnaps(t, a, "src", "")
	if len(list) != 3 || !list[0].Slot.Equal(list[1].Slot) {
		t.Fatalf("after a split: %+v", list)
	}
	for _, i := range list[:2] {
		if n := len(contents(t, a, "src", i.Folder())); n != i.Files+1 {
			t.Errorf("snapshot %s holds %d files, should be %d and a manifest", i.Id, n, i.Files)
		}
	}
	if sa, sb := schedule(t, a, "src"), schedule(t, b, "src"); !reflect.DeepEqual(sa, sb) {
		t.Errorf("status differs: %+v and %+v", sa, sb)
	}

	both(24 * time.Hour)
	slots := map[int64]int{}
	for _, i := range listSnaps(t, a, "src", "") {
		slots[i.Slot.Unix()]++
	}
	if len(slots) != 3 {
		t.Errorf("runs with snapshots: %v", slots)
	}
	for slot, n := range slots {
		if n != 1 {
			t.Errorf("%d snapshots for run %d", n, slot)
		}
	}

	// A run another server made already is not made again.
	put(t, a, alice, "src", "app/a", "more")
	last := schedule(t, a, "src")
	n := len(listSnaps(t, a, "src", ""))
	if result, id, err := b.runSchedule(bid(b, "src"), last, last.LastSlot); err != nil || result != RunTaken || id != last.LastSnapshot || len(listSnaps(t, a, "src", "")) != n {
		t.Errorf("a run made already: %s %s %v", result, id, err)
	}
}

// The status a server notes never undoes a change made to the bucket.
func TestScheduleStatusLosesToChanges(t *testing.T) {
	_, stores := newCluster(t, 2)
	a, b := stores[0], stores[1]
	c := newClock(a, b)
	mustCreate(t, a, alice, "src")
	put(t, a, alice, "src", "a", "a")
	a.SetSnapshotSchedule(alice, "src", "", EveryDay, 5)
	a.SetGrant(alice, "src", Grant{Type: GrantUser, Id: "bob", Access: GrantRead})
	a.SetReplicator(nil)
	b.SetReplicator(nil)
	held := func(s *Store) *Bucket {
		i, err := s.GetBucket(admin, "src")
		if err != nil {
			t.Fatal(err)
		}
		return &i.Bucket
	}

	if _, err := b.RemoveGrant(alice, "src", GrantUser, "bob"); err != nil {
		t.Fatal(err)
	}
	c.run(a, 24*time.Hour)
	c.run(a, 24*time.Hour)
	antiEntropy(a, b)
	for i, s := range stores {
		if g := held(s).Grants; len(g) != 0 {
			t.Errorf("server %d: the share is back: %v", i, g)
		}
	}

	// Two changes servers derive from one version settle the same everywhere.
	a.SetGrant(alice, "src", Grant{Type: GrantUser, Id: "bob", Access: GrantRead})
	antiEntropy(a, b)
	c.run(a, 24*time.Hour)
	b.DeleteUser("bob")
	antiEntropy(a, b)
	antiEntropy(b, a)
	x, y := held(a), held(b)
	if len(x.Grants) != 0 || !reflect.DeepEqual(encodeRecord(x), encodeRecord(y)) {
		t.Errorf("servers differ:\n%+v\n%+v", x, y)
	}
}

// Schedules go with their bucket: renamed, transferred, restarted, backed up
// and deleted.
func TestSchedulesFollowBucket(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, nil)
	c := newClock(s)
	mustCreate(t, s, alice, "alice--src")
	put(t, s, alice, "alice--src", "a", "a")
	s.SetSnapshotSchedule(alice, "alice--src", "", EveryDay, 5)
	c.run(s, 24*time.Hour)
	want := schedule(t, s, "alice--src")

	if _, err := s.RenameOwnerBuckets("alice", "alicia"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TransferBucket(admin, "alicia--src", "bob", "bob", true); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = openStore(t, dir, nil)
	defer s.Close()
	c = newClock(s)
	same := func(s *Store) {
		t.Helper()
		if got := schedule(t, s, "bob--src"); !reflect.DeepEqual(encodeRecord(got), encodeRecord(want)) {
			t.Errorf("schedule is now %+v, was %+v", got, want)
		}
	}
	same(s)
	put(t, s, bob, "bob--src", "a", "b")
	usage := s.Usage("bob")
	c.run(s, 72*time.Hour)
	if u := s.Usage("bob"); u.Objects != usage.Objects+2 {
		t.Errorf("the new owner is charged %+v, was %+v", u, usage)
	}
	want = schedule(t, s, "bob--src")

	// A backup carries them, as JSON, and snapshots, into another store.
	to := newStore(t)
	s.StreamBuckets(nil, func(b *Bucket) error {
		data, _ := json.Marshal(b)
		var back Bucket
		json.Unmarshal(data, &back)
		_, err := to.RestoreBuckets([]*Bucket{&back})
		return err
	})
	s.StreamObjects(nil, func(o *Object) error {
		data, _ := json.Marshal(o)
		var back Object
		json.Unmarshal(data, &back)
		_, err := to.RestoreObjects([]*Object{&back})
		return err
	})
	same(to)
	if a, b := listAs(t, s, bob, "bob--src"), listAs(t, to, bob, "bob--src"); len(a) != 2 || !reflect.DeepEqual(a, b) {
		t.Errorf("snapshots backed up %v, restored %v", a, b)
	}
	if rep, err := s.Fsck(t.Context(), FsckOptions{Repair: true}); err != nil || len(rep.Found) != 0 {
		t.Errorf("fsck: %+v, %v", rep, err)
	}
	same(s)

	if err := s.DeleteBucket(bob, "bob--src", true); err != nil {
		t.Fatal(err)
	}
	c.run(s, 72*time.Hour) // nothing to do
}

func listAs(t *testing.T, s *Store, p *Principal, bucket string) []string {
	t.Helper()
	list, _, _, err := s.ListSnapshots(p, bucket, "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	return snapIds(list)
}
