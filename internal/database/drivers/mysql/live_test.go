package driver_mysql

import (
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/paularlott/gossip/hlc"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
)

// newLiveDriver returns a driver on a fresh database, created on the server
// named by KNOT_MYSQL_LIVE_DSN, e.g. root:secret@tcp(127.0.0.1:3306)/.
// Without it the live tests are skipped.
func newLiveDriver(t *testing.T) *MySQLDriver {
	t.Helper()
	dsn := os.Getenv("KNOT_MYSQL_LIVE_DSN")
	if dsn == "" {
		t.Skip("KNOT_MYSQL_LIVE_DSN not set")
	}
	cfg, err := gomysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	// As realConnect sets them.
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.Params = map[string]string{"time_zone": "'+00:00'"}

	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { admin.Close() })

	name := fmt.Sprintf("knot_live_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE IF EXISTS " + name); err != nil {
			t.Errorf("drop database: %v", err)
		}
	})

	cfg.DBName = name
	conn, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(func() { conn.Close() })

	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{MySQL: config.MySQLConfig{Enabled: true, Database: name}, Zone: "test"})
	t.Cleanup(func() { config.SetServerConfig(prev) })

	db := &MySQLDriver{connection: conn, logger: log.WithGroup("db")}
	if err := db.initialize(); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	return db
}

func saveLiveSpace(db *MySQLDriver, id, name string, altNames ...string) error {
	space := &model.Space{Id: id, UserId: "u1", Name: name, StartedAt: time.Now(), CreatedAt: time.Now(), UpdatedAt: hlc.Now()}
	for _, alt := range altNames {
		space.AltNames = append(space.AltNames, model.AltNameEntry{Name: alt, Port: 8080})
	}
	return db.SaveSpace(space, nil)
}

// The case alone of a space's own names can be changed, and it is found by
// them whatever case they are given in.
func TestLiveSpaceCaseRename(t *testing.T) {
	db := newLiveDriver(t)

	if err := saveLiveSpace(db, "s1", "app", "web"); err != nil {
		t.Fatalf("SaveSpace: %v", err)
	}
	if err := saveLiveSpace(db, "s1", "App", "Web"); err != nil {
		t.Fatalf("case-only rename: %v", err)
	}
	got, err := db.GetSpace("s1")
	if err != nil || got.Name != "App" || len(got.AltNames) != 1 || got.AltNames[0].Name != "Web" {
		t.Fatalf("after the rename: %+v %v", got, err)
	}
	for _, name := range []string{"app", "App", "APP", "web", "WEB"} {
		if s, err := db.GetSpaceByName("u1", name); err != nil || s.Id != "s1" {
			t.Fatalf("GetSpaceByName %s: %+v %v", name, s, err)
		}
	}

	// Its own alt name is still in use.
	if err := saveLiveSpace(db, "s1", "WEB", "Web"); err == nil {
		t.Fatal("rename to its own alt name accepted")
	}
	if got, err := db.GetSpace("s1"); err != nil || got.Name != "App" {
		t.Fatalf("after the refused rename: %+v %v", got, err)
	}
}

// Names differing only by case from another space's are refused, and nothing
// is saved.
func TestLiveSpaceNameInUse(t *testing.T) {
	db := newLiveDriver(t)

	if err := saveLiveSpace(db, "s1", "App", "Web"); err != nil {
		t.Fatalf("SaveSpace: %v", err)
	}
	for _, names := range [][]string{{"app"}, {"web"}, {"other", "app"}, {"other", "web"}} {
		if err := saveLiveSpace(db, "s2", names[0], names[1:]...); err == nil {
			t.Fatalf("names %v accepted", names)
		}
		if _, err := db.GetSpace("s2"); err == nil {
			t.Fatalf("space with refused names %v saved", names)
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
	tests := map[string]func(db *MySQLDriver) error{
		"marked deleted": func(db *MySQLDriver) error {
			return db.SaveSpace(deletedSpace("s1", "web", "api"), []string{"IsDeleted", "Name", "DependsOn", "UpdatedAt"})
		},
		"full save": func(db *MySQLDriver) error {
			return db.SaveSpace(deletedSpace("s1", "web", "api"), nil)
		},
		"removed": func(db *MySQLDriver) error {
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
	for _, stmt := range []string{"UPDATE spaces SET is_deleted = 1, name = 's1' WHERE space_id = 's1'", "DELETE FROM spaces WHERE space_id = 's2'"} {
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
	if _, err := db.connection.Exec("DELETE FROM schema_migrations WHERE version >= 98"); err != nil {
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
	for _, sql := range []string{"ALTER TABLE spaces DROP COLUMN asked_at", "ALTER TABLE spaces DROP COLUMN asked_to_run", "DELETE FROM schema_migrations WHERE version >= 99"} {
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
