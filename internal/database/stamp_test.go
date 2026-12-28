package database

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/paularlott/gossip/hlc"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
)

// openTestDatabase makes a new database the one GetInstance returns.
func openTestDatabase(t *testing.T, cfg *config.ServerConfig) {
	t.Helper()
	prevCfg, prevDb, prevMerge, prevAsIs, prevSession, prevShared, prevId := config.GetServerConfig(), dbInstance, dbMergeInstance, dbAsIsInstance, dbSessionInstance, dbSessionShared, serverId
	once, dbInstance, dbMergeInstance, dbSessionInstance, dbSessionShared = sync.Once{}, nil, nil, nil, false
	config.SetServerConfig(cfg)
	t.Cleanup(func() {
		config.SetServerConfig(prevCfg)
		once, dbInstance, dbMergeInstance, dbAsIsInstance, dbSessionInstance, dbSessionShared, serverId = sync.Once{}, prevDb, prevMerge, prevAsIs, prevSession, prevShared, prevId
	})
	GetInstance()
}

// stampedSaves are the DbDriver methods that save a kind of record servers
// tell each other of, found by its UpdatedAt.
func stampedSaves() (names []string) {
	driver := reflect.TypeFor[DbDriver]()
	for i := range driver.NumMethod() {
		m := driver.Method(i)
		if !strings.HasPrefix(m.Name, "Save") || m.Type.In(0).Kind() != reflect.Pointer {
			continue
		}
		if f, ok := m.Type.In(0).Elem().FieldByName("UpdatedAt"); ok && f.Type == reflect.TypeFor[hlc.Timestamp]() {
			names = append(names, m.Name)
		}
	}
	return names
}

func newRecord(save string) reflect.Value {
	m, _ := reflect.TypeFor[DbDriver]().MethodByName(save)
	record := reflect.New(m.Type.In(0).Elem())
	for _, name := range []string{"Id", "UserId", "Name", "Username", "Email", "Namespace"} {
		if f := record.Elem().FieldByName(name); f.IsValid() && f.Kind() == reflect.String {
			f.SetString(uuid.NewString())
		}
	}
	return record
}

// saveRecord saves a copy of the record stamped at, and returns its stamp as
// the caller is left with it and as stored.
func saveRecord(t *testing.T, db DbDriver, save string, record reflect.Value, at hlc.Timestamp, fields []string) (given, stored hlc.Timestamp, err error) {
	t.Helper()
	copied := reflect.New(record.Type().Elem())
	copied.Elem().Set(record.Elem())
	*updatedAt(copied.Interface()) = at

	method := reflect.ValueOf(db).MethodByName(save)
	args := []reflect.Value{copied}
	if method.Type().NumIn() == 2 {
		args = append(args, reflect.ValueOf(fields))
	}
	err, _ = method.Call(args)[0].Interface().(error)

	get := reflect.ValueOf(GetInstance()).MethodByName("Get" + strings.TrimPrefix(save, "Save"))
	args = []reflect.Value{record.Elem().FieldByName("Id")}
	if get.Type().NumIn() == 2 { // a conversation is found by its user too
		args = append([]reflect.Value{record.Elem().FieldByName("UserId")}, args...)
	}
	got := get.Call(args)
	if e, _ := got[1].Interface().(error); e != nil {
		t.Fatal(e)
	}
	return *updatedAt(copied.Interface()), *updatedAt(got[0].Interface()), err
}

func ahead(d time.Duration) hlc.Timestamp {
	return hlc.Now() + hlc.Timestamp(d.Microseconds())<<hlc.CounterBits
}

// Every kind of record: a change made here to a version stamped ahead of this
// server's clock is the later one, and the caller, who goes on to gossip the
// record, has the stamp that was stored. What is merged keeps its stamp.
func TestEverySaveIsStamped(t *testing.T) {
	saves := stampedSaves()
	if len(saves) < 18 {
		t.Fatalf("found only %d kinds of record: %v", len(saves), saves)
	}
	for name, cfg := range map[string]*config.ServerConfig{
		"badger": {BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}},
		"redis":  {Redis: config.RedisConfig{Enabled: true, Hosts: []string{miniredis.RunT(t).Addr()}}},
	} {
		t.Run(name, func(t *testing.T) {
			openTestDatabase(t, cfg)
			for _, save := range saves {
				t.Run(save, func(t *testing.T) {
					record := newRecord(save)
					must := func(given, stored hlc.Timestamp, err error) hlc.Timestamp {
						t.Helper()
						if err != nil {
							t.Fatal(err)
						}
						if given != stored {
							t.Fatalf("the caller has stamp %d, stored is %d", given, stored)
						}
						return stored
					}

					now := hlc.Now()
					if got := must(saveRecord(t, GetInstance(), save, record, now, nil)); got != now {
						t.Errorf("a new record's stamp became %d, want %d", got, now)
					}
					now = hlc.Now()
					if got := must(saveRecord(t, GetInstance(), save, record, now, nil)); got != now {
						t.Errorf("a later change's stamp became %d, want %d", got, now)
					}

					for _, d := range []time.Duration{time.Minute, 10 * 365 * 24 * time.Hour} {
						for _, fields := range [][]string{nil, {"UpdatedAt"}} {
							held := ahead(d)
							must(saveRecord(t, GetAsIsInstance(), save, record, held, nil))
							got := must(saveRecord(t, GetInstance(), save, record, hlc.Now(), fields))
							if !got.After(held) {
								t.Errorf("fields %v: a change to a version stamped %v ahead isn't later than it", fields, d)
							}
							if got.Time().Sub(held.Time()) > 2*time.Millisecond {
								t.Errorf("fields %v: the change is %v later", fields, got.Time().Sub(held.Time()))
							}
							// Saved twice under one stamp, the second is a change too.
							if again := must(saveRecord(t, GetInstance(), save, record, got, fields)); !again.After(got) {
								t.Errorf("fields %v: a second change with the first's stamp isn't later", fields)
							}
						}
					}

					// One merged after a later change isn't stored, but one
					// saved as it is replaces whatever there is.
					older, held := ahead(-time.Hour), must(saveRecord(t, GetInstance(), save, record, hlc.Now(), nil))
					if _, stored, err := saveRecord(t, GetMergeInstance(), save, record, older, nil); !errors.Is(err, ErrNewerHeld) || stored != held {
						t.Errorf("merging an older version: %v, stored %d, want %d", err, stored, held)
					}
					if got := must(saveRecord(t, GetAsIsInstance(), save, record, older, nil)); got != older {
						t.Errorf("a record saved as it is got stamp %d, want %d", got, older)
					}
					newer := ahead(time.Minute)
					if got := must(saveRecord(t, GetMergeInstance(), save, record, newer, nil)); got != newer {
						t.Errorf("a merged record's stamp became %d, want %d", got, newer)
					}

					end := ^hlc.Timestamp(0)
					must(saveRecord(t, GetMergeInstance(), save, record, end, nil))
					if _, stored, err := saveRecord(t, GetInstance(), save, record, hlc.Now(), nil); !errors.Is(err, model.ErrStampLimit) || stored != end {
						t.Errorf("a change at the end of time: %v, stored %d", err, stored)
					}
				})
			}
		})
	}
}

// Fields saved without UpdatedAt aren't a change to tell others of.
func TestSaveWithoutStamp(t *testing.T) {
	openTestDatabase(t, &config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	record, held := newRecord("SaveSpace"), ahead(time.Minute)
	if _, _, err := saveRecord(t, GetMergeInstance(), "SaveSpace", record, held, nil); err != nil {
		t.Fatal(err)
	}
	now := hlc.Now()
	given, stored, err := saveRecord(t, GetInstance(), "SaveSpace", record, now, []string{"Description"})
	if err != nil || given != now || stored != held {
		t.Errorf("err %v, given %d want %d, stored %d want %d", err, given, now, stored, held)
	}
}

// Changes made together to one record are each later than the one before.
func TestStampedTogether(t *testing.T) {
	openTestDatabase(t, &config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	db, group := GetInstance(), model.Group{Id: uuid.NewString(), Name: "g", UpdatedAt: ahead(time.Minute)}
	if err := GetMergeInstance().SaveGroup(&group); err != nil {
		t.Fatal(err)
	}

	const changes = 50
	stamps := make([]hlc.Timestamp, changes)
	var wg sync.WaitGroup
	for i := range changes {
		wg.Go(func() {
			changed := group
			changed.UpdatedAt = hlc.Now()
			if err := db.SaveGroup(&changed); err != nil {
				t.Error(err)
			}
			stamps[i] = changed.UpdatedAt
		})
	}
	wg.Wait()

	stored, err := db.GetGroup(group.Id)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[hlc.Timestamp]bool{group.UpdatedAt: true}
	for _, at := range stamps {
		if seen[at] || at.After(stored.UpdatedAt) {
			t.Errorf("stamp %d given twice, or later than the one stored, %d", at, stored.UpdatedAt)
		}
		seen[at] = true
	}
}

// Whatever order merges and changes made here are saved in, the latest is what
// is left.
func TestMergedAndChangedTogether(t *testing.T) {
	openTestDatabase(t, &config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	id := uuid.NewString()
	for range 50 {
		var mu sync.Mutex
		var latest hlc.Timestamp
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				db, group := GetInstance(), &model.Group{Id: id, Name: "g", UpdatedAt: hlc.Now()}
				if i%2 == 0 {
					db = GetMergeInstance()
				}
				if err := db.SaveGroup(group); errors.Is(err, ErrNewerHeld) {
					return
				} else if err != nil {
					t.Error(err)
				}
				mu.Lock()
				defer mu.Unlock()
				latest = max(latest, group.UpdatedAt)
			})
		}
		wg.Wait()
		if group, err := GetInstance().GetGroup(id); err != nil || group.UpdatedAt != latest {
			t.Fatalf("stored %v, %v, want stamp %d", group, err, latest)
		}
	}
}
