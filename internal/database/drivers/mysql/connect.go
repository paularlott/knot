package driver_mysql

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/dns"
	"github.com/paularlott/logger"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/log"
)

const (
	healthCheckInterval = 10 * time.Second
	gcInterval          = 1 * time.Hour
	garbageMaxAge       = model.DeletedRecordMaxAge
)

type MySQLDriver struct {
	connection *sql.DB
	logger     logger.Logger
}

// Performs the real connection to the database, we use this to reconnect if the database moves to a new server etc.
func (db *MySQLDriver) realConnect() error {
	db.logger.Debug("connecting to MySQL")

	cfg := config.GetServerConfig()
	host := cfg.MySQL.Host
	port := cfg.MySQL.Port

	// If the host starts with srv+ then lookup the SRV record
	if host[:4] == "srv+" {
		for i := 0; i < 10; i++ {
			hostPort, err := dns.LookupSRV(host[4:])
			if err != nil {
				if i == 9 {
					db.logger.Fatal("failed to lookup SRV record for MySQL database aborting after 10 attempts", "error", err)
				} else {
					db.logger.WithError(err).Error("failed to lookup SRV record for MySQL database")
				}
				time.Sleep(3 * time.Second)
				continue
			}

			host = hostPort[0].IP.String()
			port = hostPort[0].Port

			break
		}
	}

	var err error
	dsn := gomysql.Config{
		User:                 cfg.MySQL.User,
		Passwd:               cfg.MySQL.Password,
		Net:                  "tcp",
		Addr:                 fmt.Sprintf("%s:%d", host, port),
		DBName:               cfg.MySQL.Database,
		ParseTime:            true,
		Loc:                  time.UTC,
		AllowNativePasswords: true,
		Params: map[string]string{
			"time_zone": "'+00:00'",
		},
	}

	db.connection, err = sql.Open("mysql", dsn.FormatDSN())
	if err == nil {
		db.connection.SetConnMaxLifetime(time.Minute * time.Duration(cfg.MySQL.ConnectionMaxLifetime))
		db.connection.SetMaxOpenConns(cfg.MySQL.ConnectionMaxOpen)
		db.connection.SetMaxIdleConns(cfg.MySQL.ConnectionMaxIdle)

		db.logger.Debug("connected to MySQL")
	} else {
		db.logger.WithError(err).Error("failed to connect to MySQL")
	}

	return err
}

// mysqlLogger routes MySQL driver messages through our logger.
type mysqlLogger struct{ l logger.Logger }

func (m *mysqlLogger) Print(v ...any) {
	m.l.Info(fmt.Sprint(v...))
}

func (db *MySQLDriver) Connect() error {
	db.logger = log.WithGroup("db")
	gomysql.SetLogger(&mysqlLogger{l: db.logger}) //nolint:errcheck
	err := db.realConnect()
	if err == nil {
		err := db.initialize()
		if err != nil {
			db.logger.Fatal("failed to initialize MySQL database", "error", err)
		}
	}

	// Start a go routine to monitor the database
	go func() {
		internal := time.NewTicker(healthCheckInterval)
		defer internal.Stop()

		for range internal.C {
			db.logger.Debug("testing MySQL connection")

			// Ping the database
			err := db.connection.Ping()
			if err != nil {
				db.logger.WithError(err).Error("failed to ping MySQL database")
				db.connection.Close()

				// Attempt to reconnect
				db.realConnect()
			}
		}
	}()

	// Start a go routine to clear deleted items from the database
	go func() {
		intervalTimer := time.NewTicker(gcInterval)
		defer intervalTimer.Stop()

		for range intervalTimer.C {
			db.logger.Debug("running garbage collector")

			before := time.Now().UTC().Add(-garbageMaxAge)
			beforeHLC := hlc.FromTime(before).Uint64()

			// Remove old groups
			_, err := db.connection.Exec("DELETE FROM `groups` WHERE is_deleted > 0 AND updated_at < ?", beforeHLC)
			if err != nil {
				db.logger.WithError(err).Error("failed to delete old groups")
			}

			// Remove old roles
			_, err = db.connection.Exec("DELETE FROM roles WHERE is_deleted > 0 AND updated_at < ?", beforeHLC)
			if err != nil {
				db.logger.WithError(err).Error("failed to delete old roles")
			}

			// Remove old spaces
			_, err = db.connection.Exec("DELETE FROM spaces WHERE is_deleted > 0 AND updated_at < ?", beforeHLC)
			if err != nil {
				db.logger.WithError(err).Error("failed to delete old spaces")
			}
			db.removeDeadAltNames()

			// Remove old templates
			_, err = db.connection.Exec("DELETE FROM templates WHERE is_deleted > 0 AND updated_at < ?", beforeHLC)
			if err != nil {
				db.logger.WithError(err).Error("failed to delete old templates")
			}

			// Remove old template vars
			_, err = db.connection.Exec("DELETE FROM templatevars WHERE is_deleted > 0 AND updated_at < ?", beforeHLC)
			if err != nil {
				db.logger.WithError(err).Error("failed to delete old template vars")
			}

			// Remove old users
			_, err = db.connection.Exec("DELETE FROM users WHERE is_deleted > 0 AND updated_at < ?", beforeHLC)
			if err != nil {
				db.logger.WithError(err).Error("failed to delete old users")
			}

			// Remove old tokens
			_, err = db.connection.Exec("DELETE FROM tokens WHERE is_deleted > 0 AND updated_at < ?", beforeHLC)
			if err != nil {
				db.logger.WithError(err).Error("failed to delete old tokens")
			}

			// Remove old volumes
			_, err = db.connection.Exec("DELETE FROM volumes WHERE is_deleted > 0 AND updated_at < ?", beforeHLC)
			if err != nil {
				db.logger.WithError(err).Error("failed to delete old volumes")
			}

			// Remove old scripts
			_, err = db.connection.Exec("DELETE FROM scripts WHERE is_deleted > 0 AND updated_at < ?", beforeHLC)
			if err != nil {
				db.logger.WithError(err).Error("failed to delete old scripts")
			}

			// Remove old responses
			_, err = db.connection.Exec("DELETE FROM responses WHERE is_deleted > 0 AND updated_at < ?", beforeHLC)
			if err != nil {
				db.logger.WithError(err).Error("failed to delete old responses")
			}
		}
	}()

	return err
}
