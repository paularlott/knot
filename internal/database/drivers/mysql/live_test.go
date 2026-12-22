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
