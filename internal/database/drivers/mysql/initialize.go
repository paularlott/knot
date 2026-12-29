package driver_mysql

import (
	"time"

	"github.com/paularlott/knot/internal/config"

	_ "github.com/go-sql-driver/mysql"
)

func (db *MySQLDriver) initialize() error {

	db.logger.Debug("ensuring users table exists")
	_, err := db.connection.Exec(`CREATE TABLE IF NOT EXISTS users (
user_id CHAR(36) PRIMARY KEY,
username VARCHAR(64) UNIQUE,
email VARCHAR(255) UNIQUE,
password VARCHAR(255),
totp_secret VARCHAR(16) DEFAULT '',
service_password VARCHAR(255),
preferred_shell VARCHAR(8) DEFAULT 'zsh',
timezone VARCHAR(128) DEFAULT 'UTC',
ssh_public_key TEXT DEFAULT (''),
ssh_private_key TEXT DEFAULT (''),
onepassword_token TEXT DEFAULT (''),
github_username VARCHAR(255) DEFAULT '',
roles JSON DEFAULT NULL,
` + "`groups`" + ` JSON DEFAULT NULL,
linked_users JSON NOT NULL DEFAULT ('[]'),
external_auth_providers JSON DEFAULT NULL,
passkeys JSON DEFAULT NULL,
preferences JSON DEFAULT NULL,
active TINYINT(1) NOT NULL DEFAULT 1,
is_deleted TINYINT(1) NOT NULL DEFAULT 0,
max_spaces INT UNSIGNED NOT NULL DEFAULT 0,
compute_units INT UNSIGNED NOT NULL DEFAULT 0,
storage_units INT UNSIGNED NOT NULL DEFAULT 0,
max_tunnels INT UNSIGNED NOT NULL DEFAULT 0,
file_storage_mb INT UNSIGNED NOT NULL DEFAULT 0,
max_buckets INT UNSIGNED NOT NULL DEFAULT 0,
last_login_at TIMESTAMP(6) DEFAULT NULL,
updated_at BIGINT UNSIGNED DEFAULT 0,
created_at TIMESTAMP(6),
INDEX active (active),
INDEX idx_is_deleted (is_deleted)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring API tokens table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS tokens (
token_id CHAR(64) PRIMARY KEY,
user_id CHAR(36),
name VARCHAR(255),
scopes JSON DEFAULT NULL,
refresh_token TINYINT(1) NOT NULL DEFAULT 0,
audience VARCHAR(2048) NOT NULL DEFAULT '',
expires_after TIMESTAMP(6),
updated_at BIGINT UNSIGNED DEFAULT 0,
is_deleted TINYINT(1) NOT NULL DEFAULT 0,
INDEX expires_after (expires_after),
INDEX user_id (user_id),
INDEX idx_is_deleted (is_deleted)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring spaces table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS spaces (
space_id CHAR(36) PRIMARY KEY,
parent_space_id CHAR(36) DEFAULT '',
pool_id CHAR(36) DEFAULT '',
user_id CHAR(36),
template_id CHAR(36) DEFAULT '',
shares JSON NOT NULL DEFAULT ('[]'),
depends_on JSON NOT NULL DEFAULT ('[]'),
startup_script_id CHAR(36) DEFAULT '',
name VARCHAR(64),
zone VARCHAR(64),
node_id VARCHAR(36) DEFAULT '',
shell VARCHAR(8) DEFAULT '',
template_hash VARCHAR(32) DEFAUlT '',
nomad_namespace VARCHAR(255) DEFAULT '',
container_id VARCHAR(255) DEFAULT '',
ip_address VARCHAR(64) DEFAULT '',
icon_url VARCHAR(255) NOT NULL DEFAULT '',
volume_data TEXT DEFAULT ('{}'),
ssh_host_signer TEXT DEFAULT (''),
description TEXT DEFAULT (''),
note TEXT DEFAULT (''),
stack VARCHAR(255) DEFAULT '',
stack_prefix VARCHAR(255) DEFAULT '',
custom_fields JSON NOT NULL DEFAULT ('[]'),
port_forwards JSON NOT NULL DEFAULT ('[]'),
jobs JSON NOT NULL DEFAULT ('[]'),
jobs_enabled TINYINT(1) NOT NULL DEFAULT 1,
restrictions JSON NOT NULL DEFAULT ('{}'),
lease_id CHAR(36) DEFAULT '',
lease_user_id CHAR(36) DEFAULT '',
lease_expires_at DATETIME(6) NULL,
lease_extensions INT NOT NULL DEFAULT 0,
is_deployed TINYINT(1) NOT NULL DEFAULT 0,
is_pending TINYINT(1) NOT NULL DEFAULT 0,
start_failed TINYINT(1) NOT NULL DEFAULT 0,
asked_at BIGINT UNSIGNED NOT NULL DEFAULT 0,
asked_to_run TINYINT(1) NOT NULL DEFAULT 0,
is_deleting TINYINT(1) NOT NULL DEFAULT 0,
is_deleted TINYINT(1) NOT NULL DEFAULT 0,
started_at TIMESTAMP(6) DEFAULT CURRENT_TIMESTAMP(6),
created_at TIMESTAMP(6),
updated_at BIGINT UNSIGNED DEFAULT 0,
INDEX user_id (user_id),
INDEX pool_id (pool_id),
INDEX template_id (template_id),
UNIQUE INDEX name (user_id, name),
INDEX parent_space_id (parent_space_id),
INDEX idx_is_deleted (is_deleted)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring pools table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS pools (
pool_id CHAR(36) PRIMARY KEY,
name VARCHAR(64) NOT NULL,
template_id CHAR(36) NOT NULL,
startup_script_id CHAR(36) DEFAULT '',
desired_count INT UNSIGNED NOT NULL DEFAULT 1,
active TINYINT(1) NOT NULL DEFAULT 1,
zone VARCHAR(64) DEFAULT '',
is_deleted TINYINT(1) NOT NULL DEFAULT 0,
lease_max_time INT NOT NULL DEFAULT 0,
lease_max_extensions INT NOT NULL DEFAULT 0,
custom_fields JSON NOT NULL DEFAULT ('[]'),
created_user_id CHAR(36),
created_at TIMESTAMP(6),
updated_user_id CHAR(36),
updated_at BIGINT UNSIGNED DEFAULT 0,
UNIQUE INDEX created_user_name (created_user_id, name),
INDEX template_id (template_id),
INDEX idx_active (active),
INDEX idx_is_deleted (is_deleted)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring space usage table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS space_usage (
space_usage_id VARCHAR(64) PRIMARY KEY,
space_id CHAR(36) NOT NULL,
user_id CHAR(36) NOT NULL,
bucket_kind VARCHAR(16) NOT NULL DEFAULT 'minute',
bucket_start TIMESTAMP(6) NOT NULL,
cpu_percent DOUBLE NOT NULL DEFAULT 0,
memory_used_bytes BIGINT UNSIGNED NOT NULL DEFAULT 0,
memory_limit_bytes BIGINT UNSIGNED NOT NULL DEFAULT 0,
disk_used_bytes BIGINT UNSIGNED NOT NULL DEFAULT 0,
disk_limit_bytes BIGINT UNSIGNED NOT NULL DEFAULT 0,
activity_write_count INT UNSIGNED NOT NULL DEFAULT 0,
activity_create_count INT UNSIGNED NOT NULL DEFAULT 0,
activity_delete_count INT UNSIGNED NOT NULL DEFAULT 0,
activity_rename_count INT UNSIGNED NOT NULL DEFAULT 0,
activity_distinct_paths INT UNSIGNED NOT NULL DEFAULT 0,
activity_space_starts INT UNSIGNED NOT NULL DEFAULT 0,
activity_space_stops INT UNSIGNED NOT NULL DEFAULT 0,
activity_space_creates INT UNSIGNED NOT NULL DEFAULT 0,
activity_space_deletes INT UNSIGNED NOT NULL DEFAULT 0,
last_activity_at TIMESTAMP(6) DEFAULT NULL,
created_at TIMESTAMP(6),
updated_at BIGINT UNSIGNED DEFAULT 0,
INDEX idx_space_usage_space_time (space_id, bucket_kind, bucket_start),
INDEX idx_space_usage_user_time (user_id, bucket_kind, bucket_start),
INDEX idx_space_usage_bucket (bucket_kind, bucket_start)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring templates table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS templates (
template_id CHAR(36) PRIMARY KEY,
name VARCHAR(64),
hash VARCHAR(32) DEFAUlT '',
platform VARCHAR(64) DEFAULT '',
icon_url VARCHAR(255) NOT NULL DEFAULT '',
description TEXT DEFAULT (''),
job MEDIUMTEXT,
volumes MEDIUMTEXT,
` + "`groups`" + ` JSON NOT NULL DEFAULT ('[]'),
schedule JSON DEFAULT NULL,
zones JSON NOT NULL DEFAULT ('[]'),
custom_fields JSON NOT NULL DEFAULT ('[]'),
with_terminal TINYINT(1) NOT NULL DEFAULT 1,
with_vscode_tunnel TINYINT(1) NOT NULL DEFAULT 0,
with_code_server TINYINT(1) NOT NULL DEFAULT 0,
with_ssh TINYINT(1) NOT NULL DEFAULT 0,
with_run_command TINYINT(1) NOT NULL DEFAULT 0,
with_vnc TINYINT(1) NOT NULL DEFAULT 0,
allow_node_migration TINYINT(1) NOT NULL DEFAULT 0,
startup_script_id CHAR(36) DEFAULT '',
shutdown_script_id CHAR(36) DEFAULT '',
user_startup_script VARCHAR(64) DEFAULT '',
user_shutdown_script VARCHAR(64) DEFAULT '',
schedule_enabled TINYINT(1) NOT NULL DEFAULT 0,
auto_start TINYINT(1) NOT NULL DEFAULT 0,
is_deleted TINYINT(1) NOT NULL DEFAULT 0,
active TINYINT(1) NOT NULL DEFAULT 1,
is_managed TINYINT(1) NOT NULL DEFAULT 0,
compute_units INT UNSIGNED NOT NULL DEFAULT 0,
storage_units INT UNSIGNED NOT NULL DEFAULT 0,
max_uptime INT UNSIGNED NOT NULL DEFAULT 0,
max_uptime_unit VARCHAR(16) DEFAULT 'disabled',
idle_timeout INT UNSIGNED NOT NULL DEFAULT 0,
idle_timeout_unit VARCHAR(16) DEFAULT 'disabled',
health_check_type VARCHAR(16) NOT NULL DEFAULT 'none',
health_check_config TEXT NOT NULL DEFAULT (''),
health_check_skip_ssl_verify TINYINT(1) NOT NULL DEFAULT 0,
health_check_timeout INT UNSIGNED NOT NULL DEFAULT 10,
health_check_interval INT UNSIGNED NOT NULL DEFAULT 30,
health_check_max_failures INT UNSIGNED NOT NULL DEFAULT 3,
health_check_auto_restart TINYINT(1) NOT NULL DEFAULT 0,
    disable_user_activity TINYINT(1) NOT NULL DEFAULT 0,
    disable_file_storage TINYINT(1) NOT NULL DEFAULT 0,
    disable_user_secrets TINYINT(1) NOT NULL DEFAULT 0,
    ports JSON NOT NULL DEFAULT ('[]'),
    port_forwards JSON NOT NULL DEFAULT ('[]'),
    jobs JSON NOT NULL DEFAULT ('[]'),
    kvm_network_mode VARCHAR(16) NOT NULL DEFAULT '',
    kvm_network_cidr VARCHAR(64) NOT NULL DEFAULT '',
    kvm_ip_range_start VARCHAR(64) NOT NULL DEFAULT '',
    kvm_ip_range_end VARCHAR(64) NOT NULL DEFAULT '',
    kvm_gateway VARCHAR(64) NOT NULL DEFAULT '',
    kvm_bridge VARCHAR(64) NOT NULL DEFAULT '',
    created_user_id CHAR(36),
created_at TIMESTAMP(6),
updated_user_id CHAR(36),
updated_at BIGINT UNSIGNED DEFAULT 0,
INDEX idx_is_deleted (is_deleted)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring groups table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS ` + "`groups`" + ` (
group_id CHAR(36) PRIMARY KEY,
name VARCHAR(64),
max_spaces INT UNSIGNED NOT NULL DEFAULT 0,
compute_units INT UNSIGNED NOT NULL DEFAULT 0,
storage_units INT UNSIGNED NOT NULL DEFAULT 0,
max_tunnels INT UNSIGNED NOT NULL DEFAULT 0,
file_storage_mb INT UNSIGNED NOT NULL DEFAULT 0,
max_buckets INT UNSIGNED NOT NULL DEFAULT 0,
external_name VARCHAR(255) NOT NULL DEFAULT '',
is_deleted TINYINT(1) NOT NULL DEFAULT 0,
created_user_id CHAR(36),
created_at TIMESTAMP(6),
updated_user_id CHAR(36),
updated_at BIGINT UNSIGNED DEFAULT 0,
INDEX idx_is_deleted (is_deleted)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring template variables table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS templatevars (
templatevar_id CHAR(36) PRIMARY KEY,
name VARCHAR(64),
zones JSON NOT NULL DEFAULT ('[]'),
value MEDIUMTEXT,
protected TINYINT(1) NOT NULL DEFAULT 0,
local TINYINT(1) NOT NULL DEFAULT 0,
restricted TINYINT(1) NOT NULL DEFAULT 0,
is_deleted TINYINT(1) NOT NULL DEFAULT 0,
is_managed TINYINT(1) NOT NULL DEFAULT 0,
created_user_id CHAR(36),
created_at TIMESTAMP(6),
updated_user_id CHAR(36),
updated_at BIGINT UNSIGNED DEFAULT 0,
INDEX idx_is_deleted (is_deleted)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring volumes table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS volumes (
volume_id CHAR(36) PRIMARY KEY,
name VARCHAR(64),
zone VARCHAR(64),
node_id VARCHAR(36) DEFAULT '',
platform VARCHAR(64) DEFAULT '',
definition MEDIUMTEXT,
active TINYINT(1) NOT NULL DEFAULT 0,
is_deleted TINYINT(1) NOT NULL DEFAULT 0,
created_user_id CHAR(36),
created_at TIMESTAMP(6),
updated_user_id CHAR(36),
updated_at BIGINT UNSIGNED DEFAULT 0,
INDEX zone (zone),
INDEX idx_is_deleted (is_deleted)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring scripts table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS scripts (
script_id CHAR(36) PRIMARY KEY,
user_id CHAR(36) DEFAULT '',
name VARCHAR(64),
description TEXT DEFAULT (''),
content MEDIUMTEXT,
` + "`groups`" + ` JSON NOT NULL DEFAULT ('[]'),
zones JSON NOT NULL DEFAULT ('[]'),
script_type VARCHAR(16) DEFAULT 'script',
mcp_input_schema_toml TEXT DEFAULT (''),
mcp_keywords JSON NOT NULL DEFAULT ('[]'),
active TINYINT(1) NOT NULL DEFAULT 1,
discoverable TINYINT(1) NOT NULL DEFAULT 0,
is_deleted TINYINT(1) NOT NULL DEFAULT 0,
is_managed TINYINT(1) NOT NULL DEFAULT 0,
created_user_id CHAR(36),
created_at TIMESTAMP(6),
updated_user_id CHAR(36),
updated_at BIGINT UNSIGNED DEFAULT 0,
INDEX user_id (user_id),
INDEX idx_is_deleted (is_deleted),
INDEX script_type (script_type),
INDEX name_user (name, user_id)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring skills table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS skills (
skill_id CHAR(36) PRIMARY KEY,
user_id CHAR(36) DEFAULT '',
name VARCHAR(64),
description VARCHAR(1024) DEFAULT '',
content MEDIUMTEXT,
` + "`groups`" + ` JSON NOT NULL DEFAULT ('[]'),
zones JSON NOT NULL DEFAULT ('[]'),
active TINYINT(1) NOT NULL DEFAULT 1,
is_deleted TINYINT(1) NOT NULL DEFAULT 0,
is_managed TINYINT(1) NOT NULL DEFAULT 0,
created_user_id CHAR(36),
created_at TIMESTAMP(6),
updated_user_id CHAR(36),
updated_at BIGINT UNSIGNED DEFAULT 0,
INDEX user_id (user_id),
INDEX idx_is_deleted (is_deleted),
INDEX active (active),
INDEX name_user (name, user_id)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring commands table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS commands (
command_id CHAR(36) PRIMARY KEY,
user_id CHAR(36) DEFAULT '',
name VARCHAR(64),
description VARCHAR(1024) DEFAULT '',
argument_hint VARCHAR(256) DEFAULT '',
allowed_tools JSON NOT NULL DEFAULT ('[]'),
body MEDIUMTEXT,
` + "`groups`" + ` JSON NOT NULL DEFAULT ('[]'),
zones JSON NOT NULL DEFAULT ('[]'),
active TINYINT(1) NOT NULL DEFAULT 1,
is_deleted TINYINT(1) NOT NULL DEFAULT 0,
is_managed TINYINT(1) NOT NULL DEFAULT 0,
created_user_id CHAR(36),
created_at TIMESTAMP(6),
updated_user_id CHAR(36),
updated_at BIGINT UNSIGNED DEFAULT 0,
	INDEX user_id (user_id),
	INDEX idx_is_deleted (is_deleted),
	INDEX active (active),
	INDEX name_user (name, user_id)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring conversations table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS conversations (
conversation_id CHAR(36) PRIMARY KEY,
user_id CHAR(36) DEFAULT '',
title VARCHAR(256) DEFAULT '',
data MEDIUMTEXT NOT NULL,
created_at TIMESTAMP(6),
updated_at BIGINT UNSIGNED DEFAULT 0,
is_deleted TINYINT(1) NOT NULL DEFAULT 0,
INDEX user_id (user_id),
INDEX user_deleted (user_id, is_deleted),
INDEX idx_is_deleted (is_deleted)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring roles table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS roles (
role_id CHAR(36) PRIMARY KEY,
name VARCHAR(64),
permissions JSON DEFAULT NULL,
plugin_permissions JSON DEFAULT NULL,
external_name VARCHAR(255) NOT NULL DEFAULT '',
is_deleted TINYINT(1) NOT NULL DEFAULT 0,
created_user_id CHAR(36),
created_at TIMESTAMP(6),
updated_user_id CHAR(36),
updated_at BIGINT UNSIGNED DEFAULT 0,
INDEX idx_is_deleted (is_deleted)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring responses table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS responses (
response_id CHAR(36) PRIMARY KEY,
status VARCHAR(32) NOT NULL DEFAULT 'pending',
request JSON DEFAULT NULL,
response JSON DEFAULT NULL,
error_text TEXT DEFAULT (''),
previous_response_id CHAR(36) DEFAULT '',
user_id CHAR(36),
space_id CHAR(36) DEFAULT '',
expires_at TIMESTAMP(6) DEFAULT NULL,
is_deleted TINYINT(1) NOT NULL DEFAULT 0,
created_at TIMESTAMP(6),
updated_at BIGINT UNSIGNED DEFAULT 0,
INDEX user_id (user_id),
INDEX status (status),
INDEX expires_at (expires_at),
INDEX idx_is_deleted (is_deleted)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring audit_logs table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS audit_logs (
audit_log_id bigint(20) NOT NULL AUTO_INCREMENT PRIMARY KEY,
created_at DATETIME(6) DEFAULT CURRENT_TIMESTAMP(6),
zone VARCHAR(64) DEFAULT '',
actor VARCHAR(255),
actor_type VARCHAR(255),
event VARCHAR(255),
details MEDIUMTEXT,
properties JSON DEFAULT NULL,
INDEX actor (actor, actor_type),
INDEX event (event),
INDEX created_at (created_at)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring stack_definitions table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS stack_definitions (
	stack_definition_id CHAR(36) PRIMARY KEY,
	user_id CHAR(36) NOT NULL DEFAULT '',
	name VARCHAR(64) NOT NULL,
	description TEXT DEFAULT (''),
	icon_url VARCHAR(255) NOT NULL DEFAULT '',
	` + "`groups`" + ` JSON NOT NULL DEFAULT ('[]'),
	zones JSON NOT NULL DEFAULT ('[]'),
	active TINYINT(1) NOT NULL DEFAULT 1,
	is_deleted TINYINT(1) NOT NULL DEFAULT 0,
	is_managed TINYINT(1) NOT NULL DEFAULT 0,
	components JSON NOT NULL DEFAULT ('[]'),
	created_user_id CHAR(36) DEFAULT '',
	created_at TIMESTAMP(6),
	updated_user_id CHAR(36) DEFAULT '',
	updated_at BIGINT UNSIGNED DEFAULT 0,
	INDEX user_id (user_id),
	UNIQUE INDEX user_name (user_id, name),
	INDEX idx_active (active),
	INDEX idx_is_deleted (is_deleted)
	)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring configs table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS configs (
name VARCHAR(64) PRIMARY KEY,
value MEDIUMTEXT
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring event_sinks table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS event_sinks (
event_sink_id CHAR(36) PRIMARY KEY,
user_id CHAR(36) DEFAULT '',
name VARCHAR(64),
description TEXT DEFAULT (''),
events JSON NOT NULL DEFAULT ('[]'),
sink_type VARCHAR(16) DEFAULT 'webhook',
webhook JSON DEFAULT NULL,
script_id CHAR(36) DEFAULT '',
active TINYINT(1) NOT NULL DEFAULT 1,
is_deleted TINYINT(1) NOT NULL DEFAULT 0,
created_user_id CHAR(36),
created_at TIMESTAMP(6),
updated_user_id CHAR(36),
updated_at BIGINT UNSIGNED DEFAULT 0,
INDEX user_id (user_id),
INDEX idx_is_deleted (is_deleted),
INDEX sink_type (sink_type)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring user_providers table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS user_providers (
provider_id VARCHAR(64) NOT NULL,
provider_uid VARCHAR(255) NOT NULL,
user_id CHAR(36) NOT NULL,
PRIMARY KEY (provider_id, provider_uid),
INDEX user_id (user_id)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("ensuring mcp_servers table exists")
	_, err = db.connection.Exec(`CREATE TABLE IF NOT EXISTS mcp_servers (
mcp_server_id CHAR(36) PRIMARY KEY,
user_id CHAR(36) DEFAULT '',
namespace VARCHAR(128) NOT NULL DEFAULT '',
url TEXT DEFAULT (''),
command TEXT DEFAULT (''),
args JSON NOT NULL DEFAULT ('[]'),
env JSON NOT NULL DEFAULT ('[]'),
auth_type VARCHAR(16) DEFAULT '',
token TEXT DEFAULT (''),
oauth_client_id VARCHAR(255) DEFAULT '',
oauth_token_url TEXT DEFAULT (''),
oauth_access_token TEXT DEFAULT (''),
oauth_refresh_token TEXT DEFAULT (''),
enabled TINYINT(1) NOT NULL DEFAULT 1,
tool_visibility VARCHAR(16) NOT NULL DEFAULT 'native',
disabled_tools JSON NOT NULL DEFAULT ('[]'),
remote_search TINYINT(1) NOT NULL DEFAULT 0,
is_deleted TINYINT(1) NOT NULL DEFAULT 0,
created_user_id CHAR(36) DEFAULT '',
created_at TIMESTAMP(6),
updated_user_id CHAR(36) DEFAULT '',
updated_at BIGINT UNSIGNED DEFAULT 0,
INDEX user_id (user_id),
INDEX idx_is_deleted (is_deleted),
INDEX enabled (enabled),
INDEX namespace_user (namespace, user_id)
)`)
	if err != nil {
		return err
	}

	db.logger.Debug("MySQL schema ensured")

	// Run schema migrations for existing databases
	if err := db.runMigrations(); err != nil {
		return err
	}

	db.removeDeadAltNames()

	// Add a task to clean up expired data
	db.logger.Debug("starting database garbage collection")
	cfg := config.GetServerConfig()
	go func() {
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
		again:
			db.logger.Debug("running GC")
			now := time.Now().UTC()

			_, err = db.connection.Exec("DELETE FROM tokens WHERE expires_after < ?", now)
			if err != nil {
				goto again
			}

			// Remove old audit logs
			if cfg.Audit.Retention > 0 {
				_, err = db.connection.Exec("DELETE FROM audit_logs WHERE created_at < ?", now.Add(-time.Duration(24*cfg.Audit.Retention)*time.Hour).UTC())
				if err != nil {
					goto again
				}
			}

			err = db.cleanupExpiredSpaceUsageSamples()
			if err != nil {
				goto again
			}
		}
	}()

	return nil
}
