package database

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	gomysql "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
)

type nodeIDDB struct {
	value            string
	readErr, saveErr error
	loses            bool // a save that says it worked and didn't
	saves            int
}

func (d *nodeIDDB) GetCfgValue(name string) (*model.CfgValue, error) {
	if d.readErr != nil {
		return nil, d.readErr
	}
	if d.value == "" {
		return nil, errors.New("config not found") // as the SQL drivers say it
	}
	return &model.CfgValue{Name: name, Value: d.value}, nil
}

func (d *nodeIDDB) SaveCfgValue(v *model.CfgValue) error {
	d.saves++
	if d.saveErr == nil && !d.loses {
		d.value = v.Value
	}
	return d.saveErr
}

func TestEnsureNodeID(t *testing.T) {
	t.Run("the first start generates one", func(t *testing.T) {
		db := &nodeIDDB{}
		id, created, err := ensureNodeID(db)
		if err != nil || !created || id == "" || db.value != id {
			t.Fatalf("got %q, created %v, %v; the database has %q", id, created, err, db.value)
		}
		again, created, err := ensureNodeID(db)
		if err != nil || created || again != id {
			t.Fatalf("the next start: got %q, created %v, %v", again, created, err)
		}
	})
	t.Run("an error is not a missing ID", func(t *testing.T) {
		db := &nodeIDDB{value: "mine", readErr: errors.New("connection refused")}
		if _, created, err := ensureNodeID(db); err == nil || created {
			t.Fatalf("created %v, %v", created, err)
		}
		if db.saves != 0 || db.value != "mine" {
			t.Fatalf("the ID was replaced by %q", db.value)
		}
	})
	t.Run("a failed save is an error", func(t *testing.T) {
		for _, db := range []*nodeIDDB{{saveErr: errors.New("read-only")}, {loses: true}} {
			if _, created, err := ensureNodeID(db); err == nil || created {
				t.Fatalf("created %v, %v", created, err)
			}
		}
	})
}

func TestNodeIDIsNew(t *testing.T) {
	prev := newNodeID
	defer func() { newNodeID = prev }()
	newNodeID = ""
	if NodeIDIsNew("") || NodeIDIsNew("a") {
		t.Fatal("new without having been generated")
	}
	newNodeID = "a"
	if !NodeIDIsNew("a") || NodeIDIsNew("b") {
		t.Fatal("only the one that was generated is new")
	}
}

// Every driver has to tell a database without a node_id from one that has it. Those of
// MySQL and PostgreSQL need the servers that the drivers' live tests use.
func TestNodeIDOnEveryDriver(t *testing.T) {
	name := fmt.Sprintf("knot_live_%d", time.Now().UnixNano())
	for driver, setUp := range map[string]func(t *testing.T) *config.ServerConfig{
		"badgerdb": func(t *testing.T) *config.ServerConfig {
			return &config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}}
		},
		"redis": func(t *testing.T) *config.ServerConfig {
			return &config.ServerConfig{Redis: config.RedisConfig{Enabled: true, Hosts: []string{miniredis.RunT(t).Addr()}}}
		},
		"mysql": func(t *testing.T) *config.ServerConfig {
			dsn := os.Getenv("KNOT_MYSQL_LIVE_DSN")
			if dsn == "" {
				t.Skip("KNOT_MYSQL_LIVE_DSN not set")
			}
			c, err := gomysql.ParseDSN(dsn)
			if err != nil {
				t.Fatal(err)
			}
			host, port := hostPort(t, c.Addr)
			liveDatabase(t, "mysql", dsn, "CREATE DATABASE "+name, "DROP DATABASE "+name)
			return &config.ServerConfig{MySQL: config.MySQLConfig{Enabled: true, Host: host, Port: port, User: c.User, Password: c.Passwd, Database: name, ConnectionMaxOpen: 5, ConnectionMaxIdle: 5, ConnectionMaxLifetime: 5}}
		},
		"postgres": func(t *testing.T) *config.ServerConfig {
			dsn := os.Getenv("KNOT_POSTGRES_LIVE_DSN")
			if dsn == "" {
				t.Skip("KNOT_POSTGRES_LIVE_DSN not set")
			}
			u, err := url.Parse(dsn)
			if err != nil {
				t.Fatal(err)
			}
			host, port := hostPort(t, u.Host)
			password, _ := u.User.Password()
			liveDatabase(t, "pgx", dsn, "CREATE DATABASE "+name, "DROP DATABASE "+name+" WITH (FORCE)")
			return &config.ServerConfig{Postgres: config.PostgresConfig{Enabled: true, Host: host, Port: port, User: u.User.Username(), Password: password, Database: name, SSLMode: "disable", ConnectionMaxOpen: 5, ConnectionMaxIdle: 5, ConnectionMaxLifetime: 5}}
		},
	} {
		t.Run(driver, func(t *testing.T) {
			prev := newNodeID
			t.Cleanup(func() { newNodeID = prev })
			newNodeID = ""

			openTestDatabase(t, setUp(t))
			db := GetInstance()
			first, err := db.GetCfgValue("node_id")
			if err != nil || uuid.Validate(first.Value) != nil {
				t.Fatalf("an empty database got the node_id %+v, %v", first, err)
			}
			if !NodeIDIsNew(first.Value) || serverId != first.Value {
				t.Errorf("node_id %s of an empty database isn't new, or not the server's, which is %s", first.Value, serverId)
			}

			// The next start, also when the first got no further than saving it.
			if id, created, err := ensureNodeID(db); err != nil || created || id != first.Value {
				t.Errorf("the next start: %s, created %v, %v; want %s", id, created, err, first.Value)
			}

			// One that came with the database, as from a copy of it.
			restored := uuid.NewString()
			if err := db.SaveCfgValue(&model.CfgValue{Name: "node_id", Value: restored}); err != nil {
				t.Fatal(err)
			}
			if id, created, err := ensureNodeID(db); err != nil || created || id != restored || NodeIDIsNew(id) {
				t.Errorf("a restored database: %s, created %v, %v; want %s", id, created, err, restored)
			}
		})
	}
}

func hostPort(t *testing.T, addr string) (string, int) {
	t.Helper()
	u, err := url.Parse("tcp://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return u.Hostname(), port
}

func liveDatabase(t *testing.T, driver, dsn, create, drop string) {
	t.Helper()
	admin, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(drop); err != nil {
			t.Errorf("drop the test's database: %v", err)
		}
		admin.Close()
	})
	if _, err := admin.Exec(create); err != nil {
		t.Fatal(err)
	}
}
