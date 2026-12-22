package harness

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/valkey-io/valkey-go"
)

var nonIdentChars = regexp.MustCompile(`[^a-z0-9_]`)

// testDatabase is a server's own database on an external database server.
type testDatabase struct {
	driver string // "pgx", "mysql" or "redis"
	dsn    string // admin connection, for creating and dropping it
	name   string // the key prefix, less its colon, on Redis
}

// newDatabaseName returns a unique database name for a server.
func newDatabaseName(serverName string) (string, error) {
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return "", err
	}
	return "knot_it_" + nonIdentChars.ReplaceAllString(strings.ToLower(serverName), "_") + "_" + hex.EncodeToString(suffix), nil
}

// createPostgresDatabase makes a fresh, empty database for one server on the
// PostgreSQL server at dsn, a postgres:// URL, and returns it with the server
// flags that point knot at it.
func createPostgresDatabase(dsn, serverName string) (*testDatabase, []string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return nil, nil, fmt.Errorf("parse KNOT_TEST_POSTGRES: %w", err)
	}
	name, err := newDatabaseName(serverName)
	if err != nil {
		return nil, nil, err
	}

	tdb := &testDatabase{driver: "pgx", dsn: dsn, name: name}
	if err := tdb.exec(`CREATE DATABASE "` + name + `"`); err != nil {
		return nil, nil, fmt.Errorf("create database %s: %w", name, err)
	}

	password, _ := u.User.Password()
	args := []string{
		"--postgres-enabled",
		"--postgres-host", u.Hostname(),
		"--postgres-port", u.Port(),
		"--postgres-user", u.User.Username(),
		"--postgres-password", password,
		"--postgres-database", name,
	}
	if mode := u.Query().Get("sslmode"); mode != "" {
		args = append(args, "--postgres-sslmode", mode)
	}
	return tdb, args, nil
}

// createMySQLDatabase is createPostgresDatabase for a MySQL or MariaDB server
// at dsn, a mysql://user:password@host:port URL.
func createMySQLDatabase(dsn, serverName string) (*testDatabase, []string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return nil, nil, fmt.Errorf("parse KNOT_TEST_MYSQL: %w", err)
	}
	name, err := newDatabaseName(serverName)
	if err != nil {
		return nil, nil, err
	}

	password, _ := u.User.Password()
	port := u.Port()
	if port == "" {
		port = "3306"
	}
	cfg := gomysql.NewConfig()
	cfg.User = u.User.Username()
	cfg.Passwd = password
	cfg.Net = "tcp"
	cfg.Addr = u.Hostname() + ":" + port

	tdb := &testDatabase{driver: "mysql", dsn: cfg.FormatDSN(), name: name}
	if err := tdb.exec("CREATE DATABASE `" + name + "`"); err != nil {
		return nil, nil, fmt.Errorf("create database %s: %w", name, err)
	}

	args := []string{
		"--mysql-enabled",
		"--mysql-host", u.Hostname(),
		"--mysql-port", port,
		"--mysql-user", u.User.Username(),
		"--mysql-password", password,
		"--mysql-database", name,
	}
	return tdb, args, nil
}

// createRedisDatabase is createPostgresDatabase for a Redis or Valkey server at
// dsn, a redis://:password@host:port/db URL. The server gets a key prefix of
// its own, as Redis has only a few databases, which can't be created.
func createRedisDatabase(dsn, serverName string) (*testDatabase, []string, error) {
	opt, err := valkey.ParseURL(dsn)
	if err != nil {
		return nil, nil, fmt.Errorf("parse KNOT_TEST_REDIS: %w", err)
	}
	if opt.Username != "" || opt.TLSConfig != nil {
		return nil, nil, fmt.Errorf("parse KNOT_TEST_REDIS: knot connects to Redis without a username or TLS")
	}
	name, err := newDatabaseName(serverName)
	if err != nil {
		return nil, nil, err
	}

	// A knot server waits for Redis for ever, so check it can be reached
	client, err := connectRedis(dsn)
	if err != nil {
		return nil, nil, fmt.Errorf("connect to KNOT_TEST_REDIS: %w", err)
	}
	client.Close()

	args := []string{
		"--redis-enabled",
		"--redis-hosts", opt.InitAddress[0],
		"--redis-password", opt.Password,
		"--redis-db", strconv.Itoa(opt.SelectDB),
		"--redis-key-prefix", name,
	}
	return &testDatabase{driver: "redis", dsn: dsn, name: name}, args, nil
}

func connectRedis(dsn string) (valkey.Client, error) {
	opt, err := valkey.ParseURL(dsn)
	if err != nil {
		return nil, err
	}
	opt.DisableCache = true // as knot does, for older servers
	return valkey.NewClient(opt)
}

// dropRedisKeys deletes the keys with the server's prefix, and no others.
func (d *testDatabase) dropRedisKeys() error {
	client, err := connectRedis(d.dsn)
	if err != nil {
		return err
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	var cursor uint64
	for {
		// The name has no characters special to a pattern, see newDatabaseName
		page, err := client.Do(ctx, client.B().Scan().Cursor(cursor).Match(d.name+":*").Count(1000).Build()).AsScanEntry()
		if err != nil {
			return err
		}
		for _, key := range page.Elements {
			if err := client.Do(ctx, client.B().Del().Key(key).Build()).Error(); err != nil {
				return err
			}
		}
		if cursor = page.Cursor; cursor == 0 {
			return nil
		}
	}
}

func (d *testDatabase) exec(stmt string) error {
	db, err := sql.Open(d.driver, d.dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec(stmt)
	return err
}

// drop removes the database.
func (d *testDatabase) drop() {
	switch d.driver {
	case "mysql":
		d.exec("DROP DATABASE IF EXISTS `" + d.name + "`")
	case "redis":
		if err := d.dropRedisKeys(); err != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to remove the Redis keys %s:*: %v\n", d.name, err)
		}
	default:
		d.exec(`DROP DATABASE IF EXISTS "` + d.name + `" WITH (FORCE)`)
	}
}
