package driver_mysql

import (
	"fmt"
	"regexp"
	"strings"
)

// migrations is an ordered list of SQL statements to apply to existing databases.
// Each entry is applied exactly once, tracked by its index (1-based) in the configs table.
// Never remove or reorder entries — only append new ones.
var migrations = []string{
	// 1: add node_id to volumes
	`ALTER TABLE volumes ADD COLUMN IF NOT EXISTS node_id VARCHAR(36) NOT NULL DEFAULT ''`,
	// 2: add external_auth_providers to users
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS external_auth_providers JSON DEFAULT NULL`,
	// 3: add multi-share storage to spaces
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS shares JSON NOT NULL DEFAULT ('[]')`,
	// 4: migrate legacy single-share values into shares json
	`UPDATE spaces SET shares = JSON_ARRAY(shared_with_user_id) WHERE shared_with_user_id <> '' AND JSON_LENGTH(shares) = 0`,
	// 5: drop legacy single-share index
	`ALTER TABLE spaces DROP INDEX IF EXISTS shared_with_user_id`,
	// 6: drop legacy single-share column
	`ALTER TABLE spaces DROP COLUMN IF EXISTS shared_with_user_id`,
	// 7: add space dependency storage
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS depends_on JSON NOT NULL DEFAULT ('[]')`,
	// 8: add health check fields to templates
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS health_check_type VARCHAR(16) NOT NULL DEFAULT 'none'`,
	// 9
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS health_check_config TEXT NOT NULL DEFAULT ('')`,
	// 10
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS health_check_skip_ssl_verify TINYINT(1) NOT NULL DEFAULT 0`,
	// 11
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS health_check_timeout INT UNSIGNED NOT NULL DEFAULT 10`,
	// 12
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS health_check_interval INT UNSIGNED NOT NULL DEFAULT 30`,
	// 13
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS health_check_max_failures INT UNSIGNED NOT NULL DEFAULT 3`,
	// 14
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS health_check_auto_restart TINYINT(1) NOT NULL DEFAULT 0`,
	// 15: add stack field to spaces
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS stack VARCHAR(255) DEFAULT ''`,
	// 16: add port_forwards to spaces
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS port_forwards JSON NOT NULL DEFAULT ('[]')`,
	// 17: add disable_user_activity to templates
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS disable_user_activity TINYINT(1) NOT NULL DEFAULT 0`,
	// 18: remove disable_user_activity from spaces (was added in pro pre-release)
	`ALTER TABLE spaces DROP COLUMN IF EXISTS disable_user_activity`,
	// 19: reconcile legacy spaces schema with current model
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS parent_space_id CHAR(36) DEFAULT ''`,
	// 20
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS startup_script_id CHAR(36) DEFAULT ''`,
	// 21
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS node_id VARCHAR(36) DEFAULT ''`,
	// 22
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS shell VARCHAR(8) DEFAULT ''`,
	// 23
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS template_hash VARCHAR(32) DEFAULT ''`,
	// 24
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS nomad_namespace VARCHAR(255) DEFAULT ''`,
	// 25
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS container_id VARCHAR(255) DEFAULT ''`,
	// 26
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS icon_url VARCHAR(255) NOT NULL DEFAULT ''`,
	// 27
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS volume_data TEXT DEFAULT ('{}')`,
	// 28
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS ssh_host_signer TEXT DEFAULT ('')`,
	// 29
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS note TEXT DEFAULT ('')`,
	// 30
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS custom_fields JSON NOT NULL DEFAULT ('[]')`,
	// 31: reconcile legacy templates schema with current model
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS icon_url VARCHAR(255) NOT NULL DEFAULT ''`,
	// 32
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS description TEXT DEFAULT ('')`,
	// 33
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS job MEDIUMTEXT`,
	// 34
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS volumes MEDIUMTEXT`,
	// 35
	"ALTER TABLE templates ADD COLUMN IF NOT EXISTS `groups` JSON NOT NULL DEFAULT ('[]')",
	// 36
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS schedule JSON DEFAULT NULL`,
	// 37
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS zones JSON NOT NULL DEFAULT ('[]')`,
	// 38
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS custom_fields JSON NOT NULL DEFAULT ('[]')`,
	// 39
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS with_vscode_tunnel TINYINT(1) NOT NULL DEFAULT 0`,
	// 40
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS startup_script_id CHAR(36) DEFAULT ''`,
	// 41
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS shutdown_script_id CHAR(36) DEFAULT ''`,
	// 42
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS user_startup_script VARCHAR(64) DEFAULT ''`,
	// 43
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS user_shutdown_script VARCHAR(64) DEFAULT ''`,
	// 44
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS schedule_enabled TINYINT(1) NOT NULL DEFAULT 0`,
	// 45
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS auto_start TINYINT(1) NOT NULL DEFAULT 0`,
	// 46
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS compute_units INT UNSIGNED NOT NULL DEFAULT 0`,
	// 47
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS storage_units INT UNSIGNED NOT NULL DEFAULT 0`,
	// 48
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS max_uptime INT UNSIGNED NOT NULL DEFAULT 0`,
	// 49
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS max_uptime_unit VARCHAR(16) DEFAULT 'disabled'`,
	// 50
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS allow_node_migration TINYINT(1) NOT NULL DEFAULT 0`,
	// 51: add SSH private key storage to users
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS ssh_private_key TEXT DEFAULT ('')`,
	// 52: add ports to templates
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS ports JSON NOT NULL DEFAULT ('[]')`,
	// 53: add stack_prefix to spaces
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS stack_prefix VARCHAR(255) DEFAULT ''`,
	// 54: add scopes to tokens (NULL = unrestricted / pre-scopes behaviour)
	`ALTER TABLE tokens ADD COLUMN IF NOT EXISTS scopes JSON DEFAULT NULL`,
	// 55: add pool membership to spaces
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS pool_id CHAR(36) DEFAULT ''`,
	// 56: add pool_id index to spaces
	`ALTER TABLE spaces ADD INDEX IF NOT EXISTS pool_id (pool_id)`,
	// 57: add icon_url to stack definitions
	`ALTER TABLE stack_definitions ADD COLUMN IF NOT EXISTS icon_url VARCHAR(255) NOT NULL DEFAULT ''`,
	// 58: add env to mcp_servers (stdio server environment variables)
	`ALTER TABLE mcp_servers ADD COLUMN IF NOT EXISTS env JSON NOT NULL DEFAULT ('[]')`,
	// 59: add generic preferences JSON column to users (UI prefs, e.g. pinned nav items)
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS preferences JSON DEFAULT NULL`,
	// 60: mark tokens issued via the OAuth2 flow (refreshable via /token)
	`ALTER TABLE tokens ADD COLUMN IF NOT EXISTS refresh_token TINYINT(1) NOT NULL DEFAULT 0`,
	// 61: add space jobs (definitions stored on the space, pushed to the agent)
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS jobs JSON NOT NULL DEFAULT ('[]')`,
	// 62: add space jobs runner state
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS jobs_enabled TINYINT(1) NOT NULL DEFAULT 1`,
	// 63: add template jobs (copied into new spaces)
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS jobs JSON NOT NULL DEFAULT ('[]')`,
	// 64: add plugin permissions (text grants, plugin.<name>.<id>) to roles
	`ALTER TABLE roles ADD COLUMN IF NOT EXISTS plugin_permissions JSON DEFAULT NULL`,
	// 65: add linked users (the accounts a user may become) to users
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS linked_users JSON NOT NULL DEFAULT ('[]')`,
	// 66-70: add KVM network configuration to templates
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS kvm_network_cidr VARCHAR(64) NOT NULL DEFAULT ''`,
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS kvm_ip_range_start VARCHAR(64) NOT NULL DEFAULT ''`,
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS kvm_ip_range_end VARCHAR(64) NOT NULL DEFAULT ''`,
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS kvm_gateway VARCHAR(64) NOT NULL DEFAULT ''`,
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS kvm_bridge VARCHAR(64) NOT NULL DEFAULT ''`,
	// 71: add the KVM space's static IP address to spaces
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS ip_address VARCHAR(64) DEFAULT ''`,
	// 72: add KVM network mode (bridged or nat) to templates
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS kvm_network_mode VARCHAR(16) NOT NULL DEFAULT ''`,
	// 73: expose the VM's built-in QEMU VNC display via a knot bridge
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS with_vnc TINYINT(1) NOT NULL DEFAULT 0`,
	// 74: add encrypted OAuth refresh token to user_providers (was only in CREATE TABLE)
	`ALTER TABLE user_providers ADD COLUMN IF NOT EXISTS refresh_token TEXT`,
	// 75-78: add exclusive member lease storage to spaces (pool leases)
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS lease_id CHAR(36) DEFAULT ''`,
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS lease_user_id CHAR(36) DEFAULT ''`,
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS lease_expires_at DATETIME(6) NULL`,
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS lease_extensions INT NOT NULL DEFAULT 0`,
	// 79-80: add lease options to pools (INT, not UNSIGNED: -1 means no limit)
	`ALTER TABLE pools ADD COLUMN IF NOT EXISTS lease_max_time INT NOT NULL DEFAULT 0`,
	`ALTER TABLE pools ADD COLUMN IF NOT EXISTS lease_max_extensions INT NOT NULL DEFAULT 0`,
	// 81: add idle shutdown timeout to templates
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS idle_timeout INT UNSIGNED NOT NULL DEFAULT 0`,
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS idle_timeout_unit VARCHAR(16) DEFAULT 'disabled'`,
	// 82: template port forward wiring, seeded into new spaces
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS port_forwards JSON NOT NULL DEFAULT ('[]')`,
	// 84-85: file storage quota (MB) on users and groups
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS file_storage_mb INT UNSIGNED NOT NULL DEFAULT 0`,
	"ALTER TABLE `groups` ADD COLUMN IF NOT EXISTS file_storage_mb INT UNSIGNED NOT NULL DEFAULT 0",
	// 86-87: maximum number of file storage buckets on users and groups
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS max_buckets INT UNSIGNED NOT NULL DEFAULT 0`,
	"ALTER TABLE `groups` ADD COLUMN IF NOT EXISTS max_buckets INT UNSIGNED NOT NULL DEFAULT 0",
	// 88: custom field values given to pool members
	`ALTER TABLE pools ADD COLUMN IF NOT EXISTS custom_fields JSON NOT NULL DEFAULT ('[]')`,
	// 89: encrypted 1Password service account token on users
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS onepassword_token TEXT DEFAULT ('')`,
	// 90-91: switch off file storage and personal secrets for a template's spaces
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS disable_file_storage TINYINT(1) NOT NULL DEFAULT 0`,
	`ALTER TABLE templates ADD COLUMN IF NOT EXISTS disable_user_secrets TINYINT(1) NOT NULL DEFAULT 0`,
	// 92: restrictions a space has applied to its own credential
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS restrictions JSON NOT NULL DEFAULT ('{}')`,
	// 93: providers' refresh tokens are no longer stored
	`ALTER TABLE user_providers DROP COLUMN IF EXISTS refresh_token`,
	// 94-95: the names an identity provider gives roles and groups
	`ALTER TABLE roles ADD COLUMN IF NOT EXISTS external_name VARCHAR(255) NOT NULL DEFAULT ''`,
	"ALTER TABLE `groups` ADD COLUMN IF NOT EXISTS external_name VARCHAR(255) NOT NULL DEFAULT ''",
	// 96: users' passkeys
	`ALTER TABLE users ADD COLUMN IF NOT EXISTS passkeys JSON DEFAULT NULL`,
	// 97: the resource (RFC 8707) an OAuth2 token was issued for ('' = not recorded)
	`ALTER TABLE tokens ADD COLUMN IF NOT EXISTS audience VARCHAR(2048) NOT NULL DEFAULT ''`,
	// 98: whether a space's latest start failed
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS start_failed TINYINT(1) NOT NULL DEFAULT 0`,
	// 99: when the last start, stop, restart or delete of a Nomad space was asked for, and whether it was to run
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS asked_at BIGINT UNSIGNED NOT NULL DEFAULT 0`,
	`ALTER TABLE spaces ADD COLUMN IF NOT EXISTS asked_to_run TINYINT(1) NOT NULL DEFAULT 0`,
}

func (db *MySQLDriver) runMigrations() error {
	_, err := db.connection.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
version INT UNSIGNED NOT NULL PRIMARY KEY
)`)
	if err != nil {
		return err
	}

	var current int
	db.connection.QueryRow("SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&current)

	for i, sql := range migrations {
		version := i + 1
		if version <= current {
			continue
		}

		if version == 4 {
			exists, err := db.columnExists("spaces", "shared_with_user_id")
			if err != nil {
				return err
			}
			if !exists {
				db.logger.Debug("skipping migration", "version", version, "reason", "legacy shared_with_user_id column does not exist")
				if _, err := db.connection.Exec("INSERT INTO schema_migrations (version) VALUES (?)", version); err != nil {
					return err
				}
				continue
			}
		}

		db.logger.Debug("applying migration", "version", version)
		if err := db.execMigration(sql); err != nil {
			return err
		}
		if _, err := db.connection.Exec("INSERT INTO schema_migrations (version) VALUES (?)", version); err != nil {
			return err
		}
	}

	return nil
}

func (db *MySQLDriver) columnExists(tableName, columnName string) (bool, error) {
	var count int
	err := db.connection.QueryRow(
		`SELECT COUNT(*)
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = ?`,
		tableName,
		columnName,
	).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("check column %s.%s: %w", tableName, columnName, err)
	}

	return count > 0, nil
}

// MySQL, unlike MariaDB, has no IF [NOT] EXISTS for adding or dropping
// columns and indexes, so execMigration checks the condition itself and runs
// the statement without it, giving the same result on both.
var (
	addColumnRe  = regexp.MustCompile("(?is)^ALTER TABLE (`?\\w+`?) ADD COLUMN IF NOT EXISTS (`?\\w+`?)(.*)$")
	dropColumnRe = regexp.MustCompile("(?is)^ALTER TABLE (`?\\w+`?) DROP COLUMN IF EXISTS (`?\\w+`?)$")
	addIndexRe   = regexp.MustCompile("(?is)^ALTER TABLE (`?\\w+`?) ADD INDEX IF NOT EXISTS (`?\\w+`?)(.*)$")
	dropIndexRe  = regexp.MustCompile("(?is)^ALTER TABLE (`?\\w+`?) DROP INDEX IF EXISTS (`?\\w+`?)$")
)

func (db *MySQLDriver) execMigration(sql string) error {
	sql = strings.TrimSpace(sql)
	unquote := func(s string) string { return strings.Trim(s, "`") }

	var run string
	switch {
	case addColumnRe.MatchString(sql):
		m := addColumnRe.FindStringSubmatch(sql)
		exists, err := db.columnExists(unquote(m[1]), unquote(m[2]))
		if err != nil || exists {
			return err
		}
		run = "ALTER TABLE " + m[1] + " ADD COLUMN " + m[2] + m[3]
	case dropColumnRe.MatchString(sql):
		m := dropColumnRe.FindStringSubmatch(sql)
		exists, err := db.columnExists(unquote(m[1]), unquote(m[2]))
		if err != nil || !exists {
			return err
		}
		run = "ALTER TABLE " + m[1] + " DROP COLUMN " + m[2]
	case addIndexRe.MatchString(sql):
		m := addIndexRe.FindStringSubmatch(sql)
		exists, err := db.indexExists(unquote(m[1]), unquote(m[2]))
		if err != nil || exists {
			return err
		}
		run = "ALTER TABLE " + m[1] + " ADD INDEX " + m[2] + m[3]
	case dropIndexRe.MatchString(sql):
		m := dropIndexRe.FindStringSubmatch(sql)
		exists, err := db.indexExists(unquote(m[1]), unquote(m[2]))
		if err != nil || !exists {
			return err
		}
		run = "ALTER TABLE " + m[1] + " DROP INDEX " + m[2]
	default:
		run = sql
	}
	_, err := db.connection.Exec(run)
	return err
}

func (db *MySQLDriver) indexExists(tableName, indexName string) (bool, error) {
	var count int
	err := db.connection.QueryRow(
		`SELECT COUNT(*)
		FROM information_schema.STATISTICS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND INDEX_NAME = ?`,
		tableName,
		indexName,
	).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("check index %s.%s: %w", tableName, indexName, err)
	}

	return count > 0, nil
}
