package command

import (
	"context"
	"crypto/tls"
	"fmt"
	"github.com/paularlott/knot/internal/filestore"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"strings"
	"syscall"
	"time"

	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/agentapi/relay"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/api/api_utils"
	"github.com/paularlott/knot/internal/chat"
	"github.com/paularlott/knot/internal/cluster"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	containerHelper "github.com/paularlott/knot/internal/container/helper"
	"github.com/paularlott/knot/internal/container/kvm"
	"github.com/paularlott/knot/internal/container/runtime"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/diskspace"
	"github.com/paularlott/knot/internal/dns"
	"github.com/paularlott/knot/internal/httpstop"
	knotlmchatkit "github.com/paularlott/knot/internal/lmchatkit"
	internal_mcp "github.com/paularlott/knot/internal/mcp"
	"github.com/paularlott/knot/internal/methods"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/openai"
	"github.com/paularlott/knot/internal/proxy"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/specwizard"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/systemprompt"
	"github.com/paularlott/knot/internal/tunnel_server"
	"github.com/paularlott/knot/internal/util"
	"github.com/paularlott/knot/internal/util/audit"
	"github.com/paularlott/knot/internal/util/crypt"
	"github.com/paularlott/knot/internal/util/rest"
	"github.com/paularlott/knot/web"

	"github.com/paularlott/cli"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/mcptools"
	"github.com/paularlott/knot/internal/plugins"
	"github.com/paularlott/lmchatkit"
	"github.com/paularlott/mcp"
	ai "github.com/paularlott/mcp/ai"
)

var ServerCmd = &cli.Command{
	Name:        "server",
	Usage:       "Start the knot server",
	Description: "Start the knot server and listen for incoming connections.",
	MaxArgs:     cli.NoArgs,
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:         "listen",
			Aliases:      []string{"l"},
			Usage:        "The address to listen on.",
			ConfigPath:   []string{"server.listen"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_LISTEN"},
			DefaultValue: ":3000",
		},
		&cli.StringFlag{
			Name:         "listen-agent",
			Usage:        "The address to listen on for agent connections.",
			ConfigPath:   []string{"server.listen_agent"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_LISTEN_AGENT"},
			DefaultValue: "127.0.0.1:3010",
		},
		&cli.BoolFlag{
			Name:       "restricted-selinux-relabel",
			Usage:      "Add the SELinux relabel option (:z) to the relay socket and resolv.conf mounts of restricted spaces. Needed on SELinux hosts; leave off elsewhere.",
			ConfigPath: []string{"server.restricted.selinux_relabel"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_RESTRICTED_SELINUX_RELABEL"},
		},
		&cli.StringFlag{
			Name:       "restricted-socket-dir",
			Usage:      "The directory holding the relay socket restricted spaces' agents reach the server through; it is mounted into those spaces (default ~/.knot/relay). On macOS, restricted Apple containers publish their sockets under its apple/ subdirectory instead.",
			ConfigPath: []string{"server.restricted.socket_dir"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_RESTRICTED_SOCKET_DIR"},
		},
		&cli.IntFlag{
			Name:         "restricted-vsock-port",
			Usage:        "The vsock port the relay listens on for the agents of restricted KVM spaces, which have no network device. 0 disables restricted KVM spaces on this server.",
			ConfigPath:   []string{"server.restricted.vsock_port"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_RESTRICTED_VSOCK_PORT"},
			DefaultValue: relay.DefaultVsockPort,
		},
		&cli.StringFlag{
			Name:         "listen-tunnel",
			Usage:        "The address to listen on for tunnel connections.",
			ConfigPath:   []string{"server.listen_tunnel"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_LISTEN_TUNNEL"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "url",
			Aliases:      []string{"u"},
			Usage:        "The URL to use for the server.",
			ConfigPath:   []string{"server.url"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_URL"},
			DefaultValue: "http://127.0.0.1:3000",
		},
		&cli.StringFlag{
			Name:         "tunnel-server",
			Usage:        "The URL for the tunnel client to connect to the individual server.",
			ConfigPath:   []string{"server.tunnel_server"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_TUNNEL_SERVER"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "download-path",
			Usage:        "The path to serve download files from if set.",
			ConfigPath:   []string{"server.download_path"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_DOWNLOAD_PATH"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "wildcard-domain",
			Usage:        "The wildcard domain to use for proxying to spaces.",
			ConfigPath:   []string{"server.wildcard_domain"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_WILDCARD_DOMAIN"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "user-subdomains",
			Usage:        "Serve spaces' web ports at per-user hosts, <space>.<user>.<user domain>: off, on (all users) or the name of a group (its members).",
			ConfigPath:   []string{"server.user_subdomains"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_USER_SUBDOMAINS"},
			DefaultValue: "off",
		},
		&cli.StringFlag{
			Name:         "user-domain",
			Usage:        "The domain for per-user hosts, <space>.<user>.<user domain>; the wildcard domain if not given.",
			ConfigPath:   []string{"server.user_domain"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_USER_DOMAIN"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "encrypt",
			Usage:        "The encryption key to use for encrypting stored variables.",
			ConfigPath:   []string{"server.encrypt"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_ENCRYPT"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "agent-endpoint",
			Usage:        "The address agents should use to talk to the server.",
			ConfigPath:   []string{"server.agent_endpoint"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_AGENT_ENDPOINT"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:       "zone",
			Usage:      "The zone of the server.",
			ConfigPath: []string{"server.zone"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_ZONE"},
		},
		&cli.StringFlag{
			Name:       "hostname",
			Usage:      "The hostname to advertise to other servers (defaults to system hostname).",
			ConfigPath: []string{"server.hostname"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_HOSTNAME"},
		},
		&cli.StringFlag{
			Name:         "html-path",
			Usage:        "The optional path to the html files to serve.",
			ConfigPath:   []string{"server.html_path"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_HTML_PATH"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "template-path",
			Usage:        "The optional path to the template files to serve.",
			ConfigPath:   []string{"server.template_path"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_TEMPLATE_PATH"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "agent-path",
			Usage:        "The optional path to the agent files to serve.",
			ConfigPath:   []string{"server.agent_path"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_AGENT_PATH"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "package-path",
			Usage:        "The optional path to the scriptling packages to serve.",
			ConfigPath:   []string{"server.package_path"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_PACKAGE_PATH"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "timezone",
			Usage:        "The timezone to use for the server.",
			ConfigPath:   []string{"server.timezone"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_TIMEZONE"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "tunnel-domain",
			Usage:        "The domain to use for tunnel connections.",
			ConfigPath:   []string{"server.tunnel_domain"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_TUNNEL_DOMAIN"},
			DefaultValue: "",
		},
		&cli.IntFlag{
			Name:         "audit-retention",
			Usage:        "The number of days to keep audit logs.",
			ConfigPath:   []string{"server.audit_retention", "server.audit.retention"}, // flat key kept as fallback
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_AUDIT_RETENTION"},
			DefaultValue: 90,
		},
		&cli.StringFlag{
			Name:         "audit-routing",
			Usage:        "Audit log routing: internal, external, or both.",
			ConfigPath:   []string{"server.audit_routing", "server.audit.routing"}, // flat key kept as fallback
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_AUDIT_ROUTING"},
			DefaultValue: "internal",
		},
		&cli.BoolFlag{
			Name:         "audit-file-operations",
			Usage:        "Audit space file read, write and copy operations (path and byte count only, never content). Off by default — noisy for local development.",
			ConfigPath:   []string{"server.audit_file_operations", "server.audit.file_operations"}, // flat key kept as fallback
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_AUDIT_FILE_OPERATIONS"},
			DefaultValue: false,
		},
		&cli.BoolFlag{
			Name:         "audit-space-sessions",
			Usage:        "Audit interactive space session opens (web terminal, SSH, VS Code tunnel). Off by default — noisy for local development.",
			ConfigPath:   []string{"server.audit_space_sessions", "server.audit.space_sessions"}, // flat key kept as fallback
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_AUDIT_SPACE_SESSIONS"},
			DefaultValue: false,
		},
		&cli.StringFlag{
			Name:         "audit-stream",
			Usage:        "Stream label used when routing audit logs to the external log driver.",
			ConfigPath:   []string{"server.audit_stream", "server.audit.stream"}, // flat key kept as fallback
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_AUDIT_STREAM"},
			DefaultValue: "knot_audit",
		},
		&cli.IntFlag{
			Name:         "mcp-tool-timeout",
			Usage:        "The maximum execution time in seconds for MCP tool calls (allows for LLM operations with tool calling).",
			ConfigPath:   []string{"server.mcp_tool_timeout"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_MCP_TOOL_TIMEOUT"},
			DefaultValue: 180,
		},
		&cli.StringSliceFlag{
			Name:       "script-fs-allowed-paths",
			Usage:      "Comma-separated list of directory paths server-side scripts (MCP tools, event sinks) may access via the fs library. The fs library is not registered on the server unless this is set.",
			ConfigPath: []string{"server.script_fs_allowed_paths"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_SCRIPT_FS_ALLOWED_PATHS"},
		},
		&cli.StringFlag{
			Name:       "script-net-policy",
			Usage:      "Path to a scriptling network policy TOML file (same schema as the scriptling CLI's --network-policy) restricting outbound access for server-side scripts (MCP tools, event sinks) via requests, wait_for, scriptling.ai and scriptling.mcp — https_only, allow_ip_literals, allow_loopback, allow_private_ips, allow_hosts, deny_hosts, allow_cidrs, deny_cidrs, dns_servers, client_timeout. Unset leaves outbound network access unrestricted.",
			ConfigPath: []string{"server.script_net_policy"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_SCRIPT_NET_POLICY"},
		},
		&cli.BoolFlag{
			Name:         "disable-space-create",
			Usage:        "Disable the ability to create spaces.",
			ConfigPath:   []string{"server.disable_space_create"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_DISABLE_SPACE_CREATE"},
			DefaultValue: false,
		},
		&cli.BoolFlag{
			Name:         "auth-ip-rate-limiting",
			Usage:        "Enable IP rate limiting of authentication.",
			ConfigPath:   []string{"server.auth_ip_rate_limiting"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_AUTH_IP_RATE_LIMITING"},
			DefaultValue: true,
		},
		&cli.IntFlag{
			Name:         "auth-rate-limit-attempts",
			Usage:        "Failed login attempts per IP/email before auth is blocked.",
			ConfigPath:   []string{"server.auth_rate_limit_attempts"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_AUTH_RATE_LIMIT_ATTEMPTS"},
			DefaultValue: 10,
		},
		&cli.IntFlag{
			Name:         "auth-rate-limit-window",
			Usage:        "Window in seconds over which failed login attempts are counted.",
			ConfigPath:   []string{"server.auth_rate_limit_window"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_AUTH_RATE_LIMIT_WINDOW"},
			DefaultValue: 60,
		},
		&cli.IntFlag{
			Name:         "auth-rate-limit-block",
			Usage:        "How long in seconds auth stays blocked after the failed login limit trips.",
			ConfigPath:   []string{"server.auth_rate_limit_block"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_AUTH_RATE_LIMIT_BLOCK"},
			DefaultValue: 300,
		},
		&cli.StringFlag{
			Name:         "public-files-path",
			Usage:        "The path to the a directory to serve as /public-files.",
			ConfigPath:   []string{"server.public_files_path"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_PUBLIC_FILES_PATH"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "private-files-path",
			Usage:        "The path to the a directory to serve as /private-files.",
			ConfigPath:   []string{"server.private_files_path"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_PRIVATE_FILES_PATH"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "files-path",
			Usage:        "The directory for replicated file storage (buckets and the knot file commands; Knot Pro adds an S3 endpoint). File storage is disabled when not set.",
			ConfigPath:   []string{"server.files.path"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_FILES_PATH"},
			DefaultValue: "",
		},
		&cli.IntFlag{
			Name:         "files-default-quota-mb",
			Usage:        "File storage quota in MB for users whose own and group limits are all 0 (0 = unlimited).",
			ConfigPath:   []string{"server.files.default_quota_mb"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_FILES_DEFAULT_QUOTA_MB"},
			DefaultValue: 0,
		},
		&cli.IntFlag{
			Name:         "files-default-max-buckets",
			Usage:        "Maximum number of file storage buckets a user can own when their own and group limits are all 0 (0 = unlimited).",
			ConfigPath:   []string{"server.files.default_max_buckets"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_FILES_DEFAULT_MAX_BUCKETS"},
			DefaultValue: 0,
		},
		&cli.BoolFlag{
			Name:         "files-no-sync",
			Usage:        "Report file storage writes done without forcing them to disk first: faster on drives without power-loss protection, but a power cut or system crash can lose the last writes reported done.",
			ConfigPath:   []string{"server.files.no_sync"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_FILES_NO_SYNC"},
			DefaultValue: false,
		},
		&cli.StringFlag{
			Name:         "mcp-tools-path",
			Usage:        "Path to mcp-tools directory (overrides embedded tools).",
			ConfigPath:   []string{"server.mcp_tools_path"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_MCP_TOOLS_PATH"},
			DefaultValue: "",
		},
		&cli.StringSliceFlag{
			Name:       "mcp-disable-builtin-tools",
			Usage:      "Comma-separated list of built-in tool names to disable.",
			ConfigPath: []string{"server.mcp.disable_builtin_tools"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_MCP_DISABLE_BUILTIN_TOOLS"},
		},
		&cli.StringFlag{
			Name:         "plugins-path",
			Usage:        "Path to a directory of knot plugins (single .py files or folders with main.py).",
			ConfigPath:   []string{"server.plugins_path"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_PLUGINS_PATH"},
			DefaultValue: "",
		},

		// UI flags
		&cli.BoolFlag{
			Name:         "hide-support-links",
			Usage:        "Hide the support links in the UI.",
			ConfigPath:   []string{"server.ui.hide_support_links"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_HIDE_SUPPORT_LINKS"},
			DefaultValue: false,
		},
		&cli.BoolFlag{
			Name:         "hide-api-tokens",
			Usage:        "Hide the API tokens menu item in the UI.",
			ConfigPath:   []string{"server.ui.hide_api_tokens"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_HIDE_API_TOKENS"},
			DefaultValue: false,
		},
		&cli.BoolFlag{
			Name:         "enable-gravatar",
			Usage:        "Enable Gravatar support in the UI.",
			ConfigPath:   []string{"server.ui.enable_gravatar"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_ENABLE_GRAVATAR"},
			DefaultValue: true,
		},
		&cli.StringSliceFlag{
			Name:       "icons",
			Usage:      "File defining icons for use with templates and spaces, can be given multiple times.",
			ConfigPath: []string{"server.ui.icons"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_ICONS"},
		},
		&cli.BoolFlag{
			Name:         "enable-builtin-icons",
			Usage:        "Enable the use of the built-in icons.",
			ConfigPath:   []string{"server.ui.enable_builtin_icons"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_ENABLE_BUILTIN_ICONS"},
			DefaultValue: true,
		},
		&cli.StringFlag{
			Name:         "logo-url",
			Usage:        "The URL to the logo to use in the UI.",
			ConfigPath:   []string{"server.ui.logo_url"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_LOGO_URL"},
			DefaultValue: "",
		},
		&cli.BoolFlag{
			Name:         "logo-invert",
			Usage:        "Invert the logo colors in the UI for dark mode.",
			ConfigPath:   []string{"server.ui.logo_invert"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_LOGO_INVERT"},
			DefaultValue: false,
		},

		// Cluster flags
		&cli.StringFlag{
			Name:         "cluster-key",
			Usage:        "The shared cluster key.",
			ConfigPath:   []string{"server.cluster.key"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CLUSTER_KEY"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "cluster-advertise-addr",
			Usage:        "The address to advertise to other servers.",
			ConfigPath:   []string{"server.cluster.advertise_addr"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CLUSTER_ADVERTISE_ADDR"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "cluster-bind-addr",
			Usage:        "The address to bind to for cluster communication.",
			ConfigPath:   []string{"server.cluster.bind_addr"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CLUSTER_BIND_ADDR"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "cluster-direct-url",
			Usage:        "The URL servers that share this one's server.url can call it at directly (defaults to the host of cluster-advertise-addr and the port of listen).",
			ConfigPath:   []string{"server.cluster.direct_url"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CLUSTER_DIRECT_URL"},
			DefaultValue: "",
		},
		&cli.StringSliceFlag{
			Name:       "cluster-peer",
			Usage:      "The addresses of the other servers in the cluster, can be given multiple times.",
			ConfigPath: []string{"server.cluster.peers"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_CLUSTER_PEERS"},
		},
		&cli.BoolFlag{
			Name:         "allow-leaf-nodes",
			Usage:        "Allow leaf nodes to connect to the cluster.",
			ConfigPath:   []string{"server.cluster.allow_leaf_nodes"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_ALLOW_LEAF_NODES"},
			DefaultValue: true,
		},
		&cli.IntFlag{
			Name:         "min-cluster-size",
			Usage:        "The fewest servers of the zone that must be up and see each other for it to have a leader and start spaces. It must be more than half of the largest number of servers the zone will have: 2 for up to three, 3 for four or five; 1 only for a single server.",
			ConfigPath:   []string{"server.cluster.min_cluster_size"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CLUSTER_MIN_CLUSTER_SIZE"},
			DefaultValue: 1,
		},
		&cli.IntFlag{
			Name:         "expected-cluster-size",
			Usage:        "The number of servers the zone has when all are up, the same on every one of them; 0 to go by the servers seen.",
			ConfigPath:   []string{"server.cluster.expected_cluster_size"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CLUSTER_EXPECTED_CLUSTER_SIZE"},
			DefaultValue: 0,
		},
		&cli.BoolFlag{
			Name:         "cluster-compression",
			Usage:        "Enable compression for cluster communication.",
			ConfigPath:   []string{"server.cluster.compression"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CLUSTER_COMPRESSION"},
			DefaultValue: true,
		},
		&cli.BoolFlag{
			Name:       "cluster-tcp-only",
			Usage:      "Disable UDP and use TCP only for cluster communication.",
			ConfigPath: []string{"server.cluster.tcp_only"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_CLUSTER_TCP_ONLY"},
		},
		&cli.BoolFlag{
			Name:       "cluster-force-start",
			Usage:      "Start in the cluster even if this server was off for more than 7 days, which is refused otherwise as it can bring back what was deleted meanwhile. Right for every server when the whole cluster was off. For one start only: remove it afterwards.",
			ConfigPath: []string{"server.cluster.force_start"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_CLUSTER_FORCE_START"},
		},

		// Origin / Leaf server flags
		&cli.StringFlag{
			Name:         "origin-server",
			Usage:        "The address of the origin server.",
			ConfigPath:   []string{"server.origin.server"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_ORIGIN_SERVER"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "origin-token",
			Usage:        "The token to use for the origin server.",
			ConfigPath:   []string{"server.origin.token"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_ORIGIN_TOKEN"},
			DefaultValue: "",
		},

		// TOTP flags
		&cli.BoolFlag{
			Name:         "enable-totp",
			Usage:        "Enable TOTP for users.",
			ConfigPath:   []string{"server.totp.enabled"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_ENABLE_TOTP"},
			DefaultValue: false,
		},
		&cli.IntFlag{
			Name:         "totp-window",
			Usage:        "The number of time steps (30 seconds) to check for TOTP codes.",
			ConfigPath:   []string{"server.totp.window"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_TOTP_WINDOW"},
			DefaultValue: 1,
		},
		&cli.StringFlag{
			Name:         "totp-issuer",
			Usage:        "The issuer to use for TOTP codes.",
			ConfigPath:   []string{"server.totp.issuer"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_TOTP_ISSUER"},
			DefaultValue: "Knot",
		},

		// TLS flags
		&cli.StringFlag{
			Name:         "cert-file",
			Usage:        "The file with the PEM encoded certificate to use for the server.",
			ConfigPath:   []string{"server.tls.cert_file"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CERT_FILE"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "key-file",
			Usage:        "The file with the PEM encoded key to use for the server.",
			ConfigPath:   []string{"server.tls.key_file"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_KEY_FILE"},
			DefaultValue: "",
		},
		&cli.BoolFlag{
			Name:         "use-tls",
			Usage:        "Enable TLS.",
			ConfigPath:   []string{"server.tls.use_tls"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_USE_TLS"},
			DefaultValue: true,
		},
		&cli.BoolFlag{
			Name:         "tls-skip-verify",
			Usage:        "Skip TLS verification when talking to agents.",
			ConfigPath:   []string{"tls.skip_verify"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_TLS_SKIP_VERIFY"},
			DefaultValue: true,
		},

		// Nomad flags
		&cli.StringFlag{
			Name:         "nomad-addr",
			Usage:        "The address of the Nomad server.",
			ConfigPath:   []string{"server.nomad.addr"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_NOMAD_ADDR"},
			DefaultValue: "http://127.0.0.1:4646",
		},
		&cli.StringFlag{
			Name:         "nomad-token",
			Usage:        "The token to use for Nomad API requests.",
			ConfigPath:   []string{"server.nomad.token"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_NOMAD_TOKEN"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "nomad-dc",
			Usage:        "The Nomad datacenter to expose as ${{ .nomad.dc }} in templates and to pre-fill in new Nomad jobs. Defaults to the NOMAD_DC environment variable (set automatically when knot runs as a Nomad job).",
			ConfigPath:   []string{"server.nomad.dc"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_NOMAD_DC"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "nomad-region",
			Usage:        "The Nomad region to expose as ${{ .nomad.region }} in templates and to pre-fill in new Nomad jobs. Defaults to the NOMAD_REGION environment variable (set automatically when knot runs as a Nomad job).",
			ConfigPath:   []string{"server.nomad.region"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_NOMAD_REGION"},
			DefaultValue: "",
		},

		// KVM flags
		&cli.StringFlag{
			Name:         "kvm-images-path",
			Usage:        "Working storage for KVM spaces: per-space disk overlays and cloud-init seeds, one directory per space. The base-image cache and cloud image library default to subdirectories of it unless pinned by their own flags. Must be writable by knot and readable by the qemu user libvirt runs VMs as.",
			ConfigPath:   []string{"server.kvm.images_path"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_KVM_IMAGES_PATH"},
			DefaultValue: "/var/lib/libvirt/images/knot",
		},
		&cli.StringSliceFlag{
			Name:         "kvm-resolvers",
			Usage:        "DNS servers handed to bridged KVM virtual machines via cloud-init.",
			ConfigPath:   []string{"server.kvm.resolvers"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_KVM_RESOLVERS"},
			DefaultValue: []string{"1.1.1.1", "1.0.0.1"},
		},
		&cli.StringFlag{
			Name:       "kvm-cloud-image-path",
			Usage:      "Directory holding the node's cloud images. A bare image name in a KVM spec (e.g. ubuntu-24.04) resolves to <dir>/<name>.qcow2. Empty follows the images path (<kvm-images-path>/cloud-images).",
			ConfigPath: []string{"server.kvm.cloud_image_path"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_KVM_CLOUD_IMAGE_PATH"},
		},
		&cli.StringFlag{
			Name:       "kvm-base-image-path",
			Usage:      "Cache directory for base images downloaded from URLs in KVM specs; each file is named after the URL's last path segment and reused by later spaces. Empty follows the images path (<kvm-images-path>/base).",
			ConfigPath: []string{"server.kvm.base_image_path"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_KVM_BASE_IMAGE_PATH"},
		},

		// MySQL flags
		&cli.BoolFlag{
			Name:         "mysql-enabled",
			Usage:        "Enable MySQL database backend.",
			ConfigPath:   []string{"server.mysql.enabled"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_MYSQL_ENABLED"},
			DefaultValue: false,
		},
		&cli.StringFlag{
			Name:         "mysql-host",
			Usage:        "The MySQL host to connect to.",
			ConfigPath:   []string{"server.mysql.host"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_MYSQL_HOST"},
			DefaultValue: "localhost",
		},
		&cli.IntFlag{
			Name:         "mysql-port",
			Usage:        "The MySQL port to connect to.",
			ConfigPath:   []string{"server.mysql.port"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_MYSQL_PORT"},
			DefaultValue: 3306,
		},
		&cli.StringFlag{
			Name:         "mysql-user",
			Usage:        "The MySQL user to connect as.",
			ConfigPath:   []string{"server.mysql.user"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_MYSQL_USER"},
			DefaultValue: "root",
		},
		&cli.StringFlag{
			Name:         "mysql-password",
			Usage:        "The MySQL password to use.",
			ConfigPath:   []string{"server.mysql.password"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_MYSQL_PASSWORD"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "mysql-database",
			Usage:        "The MySQL database to use.",
			ConfigPath:   []string{"server.mysql.database"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_MYSQL_DATABASE"},
			DefaultValue: "knot",
		},
		&cli.IntFlag{
			Name:         "mysql-connection-max-idle",
			Usage:        "The maximum number of idle connections in the connection pool.",
			ConfigPath:   []string{"server.mysql.connection_max_idle"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_MYSQL_CONNECTION_MAX_IDLE"},
			DefaultValue: 10,
		},
		&cli.IntFlag{
			Name:         "mysql-connection-max-open",
			Usage:        "The maximum number of open connections to the database.",
			ConfigPath:   []string{"server.mysql.connection_max_open"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_MYSQL_CONNECTION_MAX_OPEN"},
			DefaultValue: 100,
		},
		&cli.IntFlag{
			Name:         "mysql-connection-max-lifetime",
			Usage:        "The maximum amount of time in minutes a connection may be reused.",
			ConfigPath:   []string{"server.mysql.connection_max_lifetime"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_MYSQL_CONNECTION_MAX_LIFETIME"},
			DefaultValue: 5,
		},

		// PostgreSQL flags
		&cli.BoolFlag{
			Name:         "postgres-enabled",
			Usage:        "Enable PostgreSQL database backend.",
			ConfigPath:   []string{"server.postgres.enabled"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_POSTGRES_ENABLED"},
			DefaultValue: false,
		},
		&cli.StringFlag{
			Name:         "postgres-host",
			Usage:        "The PostgreSQL host to connect to.",
			ConfigPath:   []string{"server.postgres.host"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_POSTGRES_HOST"},
			DefaultValue: "localhost",
		},
		&cli.IntFlag{
			Name:         "postgres-port",
			Usage:        "The PostgreSQL port to connect to.",
			ConfigPath:   []string{"server.postgres.port"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_POSTGRES_PORT"},
			DefaultValue: 5432,
		},
		&cli.StringFlag{
			Name:         "postgres-user",
			Usage:        "The PostgreSQL user to connect as.",
			ConfigPath:   []string{"server.postgres.user"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_POSTGRES_USER"},
			DefaultValue: "postgres",
		},
		&cli.StringFlag{
			Name:         "postgres-password",
			Usage:        "The PostgreSQL password to use.",
			ConfigPath:   []string{"server.postgres.password"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_POSTGRES_PASSWORD"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "postgres-database",
			Usage:        "The PostgreSQL database to use.",
			ConfigPath:   []string{"server.postgres.database"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_POSTGRES_DATABASE"},
			DefaultValue: "knot",
		},
		&cli.StringFlag{
			Name:         "postgres-sslmode",
			Usage:        "The PostgreSQL SSL mode: disable, allow, prefer, require, verify-ca or verify-full.",
			ConfigPath:   []string{"server.postgres.sslmode"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_POSTGRES_SSLMODE"},
			DefaultValue: "prefer",
		},
		&cli.IntFlag{
			Name:         "postgres-connection-max-idle",
			Usage:        "The maximum number of idle connections in the connection pool.",
			ConfigPath:   []string{"server.postgres.connection_max_idle"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_POSTGRES_CONNECTION_MAX_IDLE"},
			DefaultValue: 10,
		},
		&cli.IntFlag{
			Name:         "postgres-connection-max-open",
			Usage:        "The maximum number of open connections to the database.",
			ConfigPath:   []string{"server.postgres.connection_max_open"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_POSTGRES_CONNECTION_MAX_OPEN"},
			DefaultValue: 100,
		},
		&cli.IntFlag{
			Name:         "postgres-connection-max-lifetime",
			Usage:        "The maximum amount of time in minutes a connection may be reused.",
			ConfigPath:   []string{"server.postgres.connection_max_lifetime"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_POSTGRES_CONNECTION_MAX_LIFETIME"},
			DefaultValue: 5,
		},

		// BadgerDB flags
		&cli.BoolFlag{
			Name:         "badgerdb-enabled",
			Usage:        "Enable BadgerDB database backend.",
			ConfigPath:   []string{"server.badgerdb.enabled"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_BADGERDB_ENABLED"},
			DefaultValue: false,
		},
		&cli.StringFlag{
			Name:         "badgerdb-path",
			Usage:        "The path to the BadgerDB database.",
			ConfigPath:   []string{"server.badgerdb.path"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_BADGERDB_PATH"},
			DefaultValue: "./badger",
		},

		// Redis flags
		&cli.BoolFlag{
			Name:         "redis-enabled",
			Usage:        "Enable Redis database backend.",
			ConfigPath:   []string{"server.redis.enabled"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_REDIS_ENABLED"},
			DefaultValue: false,
		},
		&cli.StringSliceFlag{
			Name:         "redis-hosts",
			Usage:        "The redis server(s), can be specified multiple times.",
			ConfigPath:   []string{"server.redis.hosts"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_REDIS_HOSTS"},
			DefaultValue: []string{"localhost:6379"},
		},
		&cli.StringFlag{
			Name:         "redis-password",
			Usage:        "The password to use for the redis server.",
			ConfigPath:   []string{"server.redis.password"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_REDIS_PASSWORD"},
			DefaultValue: "",
		},
		&cli.IntFlag{
			Name:         "redis-db",
			Usage:        "The redis database to use.",
			ConfigPath:   []string{"server.redis.db"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_REDIS_DB"},
			DefaultValue: 0,
		},
		&cli.StringFlag{
			Name:         "redis-master-name",
			Usage:        "The name of the master to use for failover clients.",
			ConfigPath:   []string{"server.redis.master_name"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_REDIS_MASTER_NAME"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "redis-key-prefix",
			Usage:        "The prefix to use for all keys in the redis database.",
			ConfigPath:   []string{"server.redis.key_prefix"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_REDIS_KEY_PREFIX"},
			DefaultValue: "",
		},

		// Docker flags
		&cli.StringFlag{
			Name:         "docker-host",
			Usage:        "The Docker host to connect to.",
			ConfigPath:   []string{"server.docker.host"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_DOCKER_HOST"},
			DefaultValue: "unix:///var/run/docker.sock",
		},

		// Podman flags
		&cli.StringFlag{
			Name:         "podman-host",
			Usage:        "The Podman host to connect to.",
			ConfigPath:   []string{"server.podman.host"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_PODMAN_HOST"},
			DefaultValue: "unix:///var/run/podman.sock",
		},

		// Enabled backends (platform allowlist for templates)
		&cli.StringSliceFlag{
			Name:         "enabled-backends",
			Usage:        "Backends templates may use: manual, docker, podman, apple, nomad, kvm. Empty means all are offered (manual included). Container backends are auto-detected in the listed order.",
			ConfigPath:   []string{"server.enabled_backends"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_ENABLED_BACKENDS"},
			DefaultValue: []string{},
		},

		// Template spec wizard flags
		&cli.StringFlag{
			Name:         "base-image-registry",
			Usage:        "Default registry prefix for base images referenced by the template spec wizard. Exposed to specs as ${{ .server.base_image_registry }}.",
			ConfigPath:   []string{"server.base_image.registry_url"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_BASE_IMAGE_REGISTRY"},
			DefaultValue: "registry-1.docker.io/paularlott",
		},
		&cli.StringFlag{
			Name:       "base-images-manifest",
			Usage:      "Path to a TOML manifest of base images for the template spec wizard. Defaults to the bundled manifest.",
			ConfigPath: []string{"server.base_image.manifest"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_BASE_IMAGES_MANIFEST"},
		},
		&cli.StringFlag{
			Name:       "base-image-registry-user",
			Usage:      "Username for the base image registry. Exposed to specs as ${{ .server.base_image_registry_user }}.",
			ConfigPath: []string{"server.base_image.registry_user"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_BASE_IMAGE_REGISTRY_USER"},
		},
		&cli.StringFlag{
			Name:       "base-image-registry-password",
			Usage:      "Password for the base image registry. Exposed to specs as ${{ .server.base_image_registry_password }}.",
			ConfigPath: []string{"server.base_image.registry_password"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_BASE_IMAGE_REGISTRY_PASSWORD"},
		},
		&cli.BoolFlag{
			Name:         "base-images-update-enabled",
			Usage:        "Master gate for fetching the base image manifest from --base-images-update-url. When set together with --base-images-update-url, the server fetches once on startup (background) and the admin refresh command is permitted; otherwise no remote fetch happens and `knot admin refresh-base-images` will fail. With --base-images-manifest set, the file is the baseline and a fetched copy overlays it only when newer.",
			ConfigPath:   []string{"server.base_image.update_enabled"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_BASE_IMAGES_UPDATE_ENABLED"},
			DefaultValue: false,
		},
		&cli.StringFlag{
			Name:       "base-images-update-url",
			Usage:      "URL to fetch the base image manifest from. No default: a fetch only happens when this is set and --base-images-update-enabled is on. For example, point it at https://raw.githubusercontent.com/paularlott/knot/main/internal/specwizard/manifest.toml to track the catalog shipped with knot releases.",
			ConfigPath: []string{"server.base_image.update_url"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_BASE_IMAGES_UPDATE_URL"},
		},

		// MCP flags
		&cli.BoolFlag{
			Name:         "mcp-enabled",
			Usage:        "Enable MCP (Model Context Protocol) server functionality.",
			ConfigPath:   []string{"server.mcp.enabled"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_MCP_ENABLED"},
			DefaultValue: false,
		},

		// Chat flags
		&cli.BoolFlag{
			Name:         "chat-enabled",
			Usage:        "Enable AI chat functionality.",
			ConfigPath:   []string{"server.chat.enabled"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CHAT_ENABLED"},
			DefaultValue: false,
		},
		&cli.BoolFlag{
			Name:         "chat-openai-endpoints",
			Usage:        "Enable OpenAI-compatible endpoints for external clients.",
			ConfigPath:   []string{"server.chat.openai_endpoints"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CHAT_OPENAI_ENDPOINTS"},
			DefaultValue: false,
		},
		&cli.StringFlag{
			Name:         "chat-provider",
			Usage:        "LLM provider for chat (openai, claude, gemini, ollama, mistral, zai, grok); base_url defaults to the provider's API. Ignored when chat-type is set.",
			ConfigPath:   []string{"server.chat.provider"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CHAT_PROVIDER"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "chat-api-key",
			Usage:        "API key for chat functionality.",
			ConfigPath:   []string{"server.chat.api_key"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CHAT_API_KEY"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "chat-base-url",
			Usage:        "Base URL for chat functionality.",
			ConfigPath:   []string{"server.chat.base_url"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CHAT_BASE_URL"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "chat-type",
			Usage:        "AI API protocol (openai, anthropic, google, ollama, xai) for the endpoint at chat-base-url. Takes precedence over chat-provider.",
			ConfigPath:   []string{"server.chat.type"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CHAT_TYPE"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "chat-openai-api-key",
			Usage:        "Deprecated: use chat-api-key instead.",
			ConfigPath:   []string{"server.chat.openai_api_key"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CHAT_OPENAI_API_KEY"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "chat-openai-base-url",
			Usage:        "Deprecated: use chat-base-url instead.",
			ConfigPath:   []string{"server.chat.openai_base_url"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CHAT_OPENAI_BASE_URL"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "chat-model",
			Usage:        "OpenAI model to use for chat.",
			ConfigPath:   []string{"server.chat.model"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CHAT_MODEL"},
			DefaultValue: "qwen2.5-coder:14b",
		},
		&cli.IntFlag{
			Name:         "chat-max-tokens",
			Usage:        "Maximum tokens for chat responses.",
			ConfigPath:   []string{"server.chat.max_tokens"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CHAT_MAX_TOKENS"},
			DefaultValue: 0,
		},
		&cli.Float32Flag{
			Name:       "chat-temperature",
			Usage:      "Temperature for chat responses (unset uses the provider's default).",
			ConfigPath: []string{"server.chat.temperature"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_CHAT_TEMPERATURE"},
		},
		&cli.StringFlag{
			Name:         "chat-system-prompt-file",
			Usage:        "Optional file path for system prompt. If not provided, uses default embedded prompt.",
			ConfigPath:   []string{"server.chat.system_prompt_file"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CHAT_SYSTEM_PROMPT_FILE"},
			DefaultValue: "",
		},
		&cli.StringFlag{
			Name:         "chat-reasoning-effort",
			Usage:        "Reasoning effort level for chat responses (low, medium, high).",
			ConfigPath:   []string{"server.chat.reasoning_effort"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CHAT_REASONING_EFFORT"},
			DefaultValue: "",
			ValidateFlag: func(c *cli.Command) error {
				value := c.GetString("chat-reasoning-effort")
				if value != "" && value != "none" && value != "low" && value != "medium" && value != "high" {
					return fmt.Errorf("--chat-reasoning-effort must be one of: none, low, medium, high (got %q)", value)
				}
				return nil
			},
		},
		&cli.StringFlag{
			Name:         "chat-ui-style",
			Usage:        "UI style for assistant button (icon or avatar).",
			ConfigPath:   []string{"server.chat.ui_style"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CHAT_UI_STYLE"},
			DefaultValue: "icon",
			ValidateFlag: func(c *cli.Command) error {
				value := c.GetString("chat-ui-style")
				if value != "" && value != "icon" && value != "avatar" {
					return fmt.Errorf("--chat-ui-style must be one of: icon, avatar (got %q)", value)
				}
				return nil
			},
		},

		// DNS flags
		&cli.BoolFlag{
			Name:         "dns-enabled",
			Usage:        "Enable DNS server.",
			ConfigPath:   []string{"server.dns.enabled"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_DNS_ENABLED"},
			DefaultValue: false,
		},
		&cli.StringFlag{
			Name:         "dns-listen",
			Usage:        "The address and port to listen on for DNS queries.",
			ConfigPath:   []string{"server.dns.listen"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_DNS_LISTEN"},
			DefaultValue: ":3053",
		},
		&cli.StringSliceFlag{
			Name:       "dns-records",
			Usage:      "The DNS records to add, can be specified multiple times.",
			ConfigPath: []string{"server.dns.records"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_DNS_RECORDS"},
		},
		&cli.IntFlag{
			Name:         "dns-default-ttl",
			Usage:        "Default TTL for records if a TTL isn't explicitly set.",
			ConfigPath:   []string{"server.dns.default_ttl"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_DNS_DEFAULT_TTL"},
			DefaultValue: 300,
		},
	},
	Commands: []*cli.Command{
		ConfigWizardCmd,
	},
	Run: func(ctx context.Context, cmd *cli.Command) error {
		return RunServer(cmd, nil)
	},
}

// ServerFlags returns the flags accepted by the server command. They are also
// attached to the root command so bare `knot` (desktop mode) accepts them.
func ServerFlags() []cli.Flag {
	return ServerCmd.Flags
}

// RunServer runs the knot server, blocking until a termination signal is
// received or the quit channel is closed (used by desktop mode to stop the
// server from the tray). A nil quit channel is valid and blocks forever.
func RunServer(cmd *cli.Command, quit <-chan struct{}) error {
	logger := log.WithGroup("server")
	cfg := buildServerConfig(cmd)

	listen := util.FixListenAddress(cfg.Listen)

	// If agent address not given then don't start
	if cfg.AgentEndpoint == "" {
		logger.Fatal("agent endpoint not given")
	}

	// Fail fast on a broken script-net-policy file rather than only on the
	// first MCP tool call or event sink run.
	if err := service.ValidateServerNetPolicy(); err != nil {
		logger.Fatal("invalid script-net-policy", "error", err)
	}

	logger.Info("starting knot version", "version", build.Version)
	logger.Info("starting on", "listen", listen)

	// Before anything reads or changes the records. Returned rather than logged,
	// so that it is on stderr whatever the log settings.
	if err := cluster.CheckAbsence(); err != nil {
		return err
	}

	// Initialize the API helpers
	service.SetUserService(api_utils.NewApiUtilsUsers())
	service.SetContainerService(containerHelper.NewContainerHelper())

	// Initialize the middleware, test if users are present
	middleware.Initialize()

	// Start the SSE hub for real-time updates
	sse.GetHub().Start()

	// Open file storage when a storage directory is configured
	if cfg.FilesPath != "" {
		store, err := filestore.Open(filestore.Config{
			NoSync:      cfg.FilesNoSync,
			Dir:         cfg.FilesPath,
			Quota:       filestore.DatabaseQuota,
			BucketLimit: filestore.DatabaseBucketLimit,
			OwnerState:  filestore.DatabaseOwnerState,
			Changed:     api.NotifyFilesChanged,
		})
		if err != nil {
			logger.WithError(err).Fatal("failed to open file storage", "path", cfg.FilesPath)
		}
		filestore.SetInstance(store)
		defer store.Close()
		logger.Info("file storage enabled", "path", cfg.FilesPath)
		if cfg.FilesNoSync {
			logger.Warn("file storage writes are not forced to disk (files.no_sync): a power cut or system crash can lose the last writes")
		}
	}

	// Sweep stale chat conversations (retention). Only on full cluster
	// members — leaf nodes keep chat history in the browser.
	if !cfg.LeafNode {
		service.StartConversationRetentionSweep()
	}

	// Load roles into memory cache
	roles, err := database.GetInstance().GetRoles()
	if err != nil {
		log.WithError(err).Fatal("failed to get roles:")
	}
	model.SetRoleCache(roles)

	// A group user_subdomains names may be created later, or arrive from
	// another node, so one that is not there is only worth a warning.
	if group := cfg.UserSubdomainsGroup(); group != "" {
		if exists, err := service.GroupNameExists(group); err != nil {
			logger.WithError(err).Warn("could not check that the group user_subdomains names exists", "group", group)
		} else if !exists {
			logger.Warn("user_subdomains names a group that does not exist: nobody gets per-user hosts until it does", "group", group)
		}
	}

	if cfg.UserDomain != "" && !cfg.UserSubdomainsEnabled() {
		logger.Warn("user_domain does nothing: per-user hosts need both wildcard_domain and user_subdomains set", "user_domain", cfg.UserDomain)
	}

	// Load MCP tools
	if err := mcptools.LoadTools(cfg.MCPToolsPath, cfg.MCPToolsDisabled); err != nil {
		logger.Error("Failed to load mcp-tools", "error", err)
	}

	// Load plugins: scan PluginsPath, parse declarations from metadata, load
	// binary peers. Loading is pure parsing — no plugin code runs at boot —
	// and per-plugin failures are recorded for the admin page, never fatal.
	// Each plugin's [plugins.<name>] table rides along: validated at load
	// (declared keys present, size capped) and delivered to handlers as
	// request["config"].
	pluginConfigs, configWarnings := config.PluginConfigs(cmd)
	for _, warning := range configWarnings {
		logger.Warn(warning)
	}
	pluginRegistry, err := plugins.LoadWithConfigs(cfg.PluginsPath, pluginConfigs)
	if err != nil {
		logger.Error("Failed to load plugins", "error", err)
	}
	if pluginRegistry != nil {
		defer pluginRegistry.Close()
	}

	// Start the DNS server if enabled. It is the single DNS point for
	// spaces (their agents forward every query here), so always wire up
	// upstream forwarding — it serves the wildcard zone from dns-records and
	// forwards the rest using the configured nameservers, or the system
	// default when none are set.
	if cmd.GetBool("dns-enabled") {
		// DNS record values may use the ${{ host_ip }} template (e.g. the
		// desktop preset's knot.internal records); resolve before parsing.
		records := cmd.GetStringSlice("dns-records")
		for i, record := range records {
			records[i] = util.ResolveHostIP(record)
		}
		dnsServerCfg := dns.DNSServerConfig{
			ListenAddr: util.ResolveHostIP(cmd.GetString("dns-listen")),
			Records:    records,
			DefaultTTL: cmd.GetInt("dns-default-ttl"),
			Resolver:   dns.GetDefaultResolver(),
		}
		dnsServerCfg.Resolver.SetConfig(dns.ResolverConfig{
			QueryTimeout: 2 * time.Second,
			EnableCache:  true,
			MaxCacheTTL:  30,
		})

		dnsServer, err := dns.NewDNSServer(dnsServerCfg)
		if err != nil {
			log.Fatal("Failed to create DNS server", "error", err)
		}

		if err = dnsServer.Start(); err != nil {
			log.Fatal("Failed to start DNS server", "error", err)
		}
		defer dnsServer.Stop()
	}

	var router http.Handler

	// Get the main host domain & wildcard domain
	wildcardDomain := cfg.WildcardDomain
	serverURL := cfg.URL
	u, err := url.Parse(serverURL)
	if err != nil {
		log.Fatal(err.Error())
	}

	logger.Debug("Host", "host", u.Host)

	var tunnelServerUrl *url.URL = nil
	if cfg.TunnelServer != "" && cfg.ListenTunnel != "" {
		tunnelServerUrl, err = url.Parse(cfg.TunnelServer)
		if err != nil {
			logger.WithError(err).Fatal("error parsing tunnel server URL:")
		}
		logger.Debug("tunnel Server URL", "tunnel", tunnelServerUrl.Host)
	}

	// Create the application routes & et for MuxClient / direct API calls
	routes := http.NewServeMux()
	rest.SetAPIMux(routes)

	api.ApiRoutes(routes)

	// Extra file storage endpoints registered by other packages
	if store := filestore.Get(); store != nil {
		filestore.MountRoutes(routes, store)
	}
	proxy.Routes(routes, cfg)
	web.Routes(routes, cfg)

	// MCP - Create server if either MCP or chat is enabled
	var mcpServer *mcp.Server = nil
	mcpEnabled := cmd.GetBool("mcp-enabled")
	chatEnabled := cmd.GetBool("chat-enabled")
	openaiEndpointEnabled := cmd.GetBool("chat-openai-endpoints")

	if mcpEnabled || chatEnabled || openaiEndpointEnabled {
		// InitializeMCPServer also records both its servers (the public /mcp
		// endpoint's and this internal one) for the notification helpers, so
		// script CRUD handlers reach clients of either with list_changed.
		mcpServer = internal_mcp.InitializeMCPServer(routes, mcpEnabled, &cfg.MCP)
		if !mcpEnabled {
			logger.Debug("MCP chat-only mode")
		} else {
			logger.Info("MCP server enabled")
		}
	}

	// Per-user tool providers for every consumer of the internal (chat) MCP
	// server: the OpenAI endpoints, the web chat, and scriptling's knot.mcp
	// transport below. Returned as a slice, not merged via
	// mcp.NewMultiProvider: StandardHost's SourceScopedHost support needs to
	// type-assert the remote server provider individually
	// (mcp.GetToolProviders(ctx)), which a MultiProvider wrapper would hide
	// behind its own GetTools/ExecuteTool.
	scriptToolsProvider := func(ctx context.Context, user *model.User) []mcp.ToolProvider {
		if user == nil {
			return nil
		}
		providers := make([]mcp.ToolProvider, 0, 3)
		if user.HasPermission(model.PermissionExecuteScripts) || user.HasPermission(model.PermissionExecuteOwnScripts) {
			providers = append(providers, internal_mcp.NewScriptToolsProvider(user))
		}
		providers = append(providers, internal_mcp.NewMethodToolsProvider(user), internal_mcp.NewRemoteServerProvider(user))
		return providers
	}

	// Per-user skills for the same consumers: knot's database-backed skills
	// served over the skills extension (skills/list, skills/get) with their
	// SKILL.md files readable as skill:// resources. One provider fills both
	// roles, so the entries and the reads stay ACL-identical.
	skillProviders := func(ctx context.Context, user *model.User) (mcp.SkillProvider, mcp.ResourceProvider) {
		if user == nil {
			return nil, nil
		}
		provider := internal_mcp.NewSkillsProvider(user)
		return provider, provider
	}

	// Scriptling's knot.mcp library calls these (api/chat/tools,
	// api/chat/tools/call) through the in-process mux client. They resolve
	// tools through the same internal server + per-user providers as the web
	// chat, so scripts see the same MCP servers the chat can access —
	// including the user's remote servers. Registered whenever the MCP
	// server exists, not just when chat is enabled, because MCP tool scripts
	// can call knot.mcp regardless.
	if mcpServer != nil {
		routes.Handle("GET /api/chat/tools", middleware.ApiAuth(middleware.ApiPermissionUseWebAssistant(middleware.HandlerToHandlerFunc(middleware.MCPServerContext(mcpServer, scriptToolsProvider, skillProviders)(http.HandlerFunc(api.HandleListTools))))))
		routes.Handle("POST /api/chat/tools/call", middleware.ApiAuth(middleware.ApiPermissionUseWebAssistant(middleware.HandlerToHandlerFunc(middleware.MCPServerContext(mcpServer, scriptToolsProvider, skillProviders)(http.HandlerFunc(api.HandleCallTool))))))
	}

	// If AI chat enabled then initialize chat service
	// Note: ChatEnabled now implies OpenAI endpoints are also enabled for web chat
	var openAIClient ai.Client
	if chatEnabled || openaiEndpointEnabled {
		logger.Info("AI chat enabled")

		// Load system prompt (from file or embedded default)
		cfg.Chat.SystemPrompt = systemprompt.GetSystemPrompt(cfg.Chat.SystemPromptFile)
		if cfg.Chat.SystemPromptFile != "" {
			logger.Info("loaded system prompt from file", "file", cfg.Chat.SystemPromptFile, "length", len(cfg.Chat.SystemPrompt))
		} else {
			logger.Info("using embedded system prompt", "length", len(cfg.Chat.SystemPrompt))
		}

		// Initialize chat service with main MCP server
		// The OpenAI client will use forced on-demand mode via context
		chatService, err := chat.NewService(cfg.Chat, mcpServer)
		if err != nil {
			logger.WithError(err).Fatal("failed to create chat service:")
		}
		openAIClient = chatService.GetAIClient()

		// Initialize response worker pool for Responses API
		if openaiEndpointEnabled || chatEnabled {
			logger.Info("Initializing response worker pool")
			// Create gossip callback for response updates
			gossipFunc := func(response *model.Response) {
				service.GetTransport().GossipResponse(response)
			}
			openai.InitResponseWorker(openAIClient, openai.DefaultResponseWorkerPoolSize, gossipFunc)
		}
	}

	// If OpenAI chat enabled then initialize OpenAI service
	// Note: This is now enabled when either openaiEndpointEnabled or chatEnabled is true
	if openaiEndpointEnabled || chatEnabled {
		if openaiEndpointEnabled {
			logger.Info("OpenAI endpoints enabled")
		} else {
			logger.Info("OpenAI endpoints enabled for web chat")
		}

		openaiService := openai.NewService(openAIClient, cfg.Chat.SystemPrompt, cfg.Chat.Model)
		// Apply MCP server context middleware AFTER auth middleware (so user is available in context)
		routes.Handle("GET /v1/models", middleware.ApiAuth(middleware.ApiPermissionUseWebAssistant(middleware.HandlerToHandlerFunc(middleware.MCPServerContext(mcpServer, scriptToolsProvider, skillProviders)(http.HandlerFunc(openaiService.HandleGetModels))))))
		routes.Handle("POST /v1/chat/completions", middleware.ApiAuth(middleware.ApiPermissionUseWebAssistant(middleware.HandlerToHandlerFunc(middleware.MCPServerContext(mcpServer, scriptToolsProvider, skillProviders)(http.HandlerFunc(openaiService.HandleChatCompletions))))))
		routes.Handle("POST /v1/responses", middleware.ApiAuth(middleware.ApiPermissionUseWebAssistant(middleware.HandlerToHandlerFunc(middleware.MCPServerContext(mcpServer, scriptToolsProvider, skillProviders)(http.HandlerFunc(openaiService.HandleCreateResponse))))))
		routes.Handle("GET /v1/responses/{response_id}", middleware.ApiAuth(middleware.ApiPermissionUseWebAssistant(middleware.HandlerToHandlerFunc(middleware.MCPServerContext(mcpServer, scriptToolsProvider, skillProviders)(http.HandlerFunc(openaiService.HandleGetResponse))))))
		routes.Handle("DELETE /v1/responses/{response_id}", middleware.ApiAuth(middleware.ApiPermissionUseWebAssistant(middleware.HandlerToHandlerFunc(middleware.MCPServerContext(mcpServer, scriptToolsProvider, skillProviders)(http.HandlerFunc(openaiService.HandleDeleteResponse))))))
		routes.Handle("POST /v1/responses/{response_id}/cancel", middleware.ApiAuth(middleware.ApiPermissionUseWebAssistant(middleware.HandlerToHandlerFunc(middleware.MCPServerContext(mcpServer, scriptToolsProvider, skillProviders)(http.HandlerFunc(openaiService.HandleCancelResponse))))))

		// Mount lmchatkit UI — uses lmchatkit.StandardHost (same as
		// llmrouter) with the LLM endpoint configured in [server.chat].
		// StandardHost streams the raw OpenAI response via
		// TranslateOpenAIStream, which is required because the MCP AI
		// client suppresses tool-call delta chunks when MCP servers are
		// present. Per-user tools are injected by AuthMiddleware.
		chatHost := knotlmchatkit.NewHost(cfg.Chat, mcpServer, scriptToolsProvider)
		chatAuthMiddleware := knotlmchatkit.AuthMiddleware(
			func(next http.Handler) http.Handler {
				return middleware.ApiAuth(middleware.ApiPermissionUseWebAssistant(middleware.HandlerToHandlerFunc(next)))
			},
			mcpServer,
			scriptToolsProvider,
		)
		chatEvents := lmchatkit.NewEventBroadcaster()
		knotlmchatkit.SetEventBroadcaster(chatEvents)

		// Server-side chat history is only enabled on full cluster members,
		// where it replicates over gossip. Leaf nodes connect to an origin
		// via the leaf protocol (not gossip) and chat history is not carried
		// over that link, so on a leaf History is nil — the chat UI then
		// probes /api/conversations, gets a 404, and falls back to browser
		// sessionStorage for that session.
		var historyStore lmchatkit.HistoryStore
		if !cfg.LeafNode {
			historyStore = knotlmchatkit.NewHistoryStore()
		}

		chatServer, err := lmchatkit.New(lmchatkit.Config{
			Prefix:         "/chat",
			PersonaSource:  knotlmchatkit.PersonaSource(),
			CommandSource:  knotlmchatkit.NewCommandSource(),
			Host:           chatHost,
			AuthMiddleware: chatAuthMiddleware,
			History:        historyStore,
			Events:         chatEvents,
			// Tools may ask the person questions (MCP elicitation); the chat
			// shows them as a form. The chat host is a plain StandardHost.
			ToolInput: true,
		})
		if err != nil {
			logger.Warn("failed to initialize lmchatkit UI", "error", err)
		} else {
			chatServer.Mount(routes)
			logger.Info("lmchatkit UI enabled at /chat")
		}
	}

	// Add support for page not found
	appRoutes := web.HandlePageNotFound(routes)

	if cfg.ListenTunnel != "" {
		tunnel_server.Routes(routes)
	}

	// A tunnel is reached at <user>--<name> under the tunnel domain, the
	// same shape as a space's default web port host under the wildcard
	// domain, so when the two domains are one, a tunnel and a space with the
	// same name clash and the tunnel wins.
	if cfg.TunnelDomain != "" && cfg.WildcardDomain != "" && strings.EqualFold(strings.TrimPrefix(cfg.TunnelDomain, "."), cfg.WildcardHostDomain()) {
		logger.Warn("the tunnel domain is the wildcard domain: a space's default web port host <user>--<space> has the shape of a tunnel's host <user>--<name>, and tunnels take precedence", "domain", cfg.WildcardHostDomain())
	}

	// Check if listen and tunnel addresses are the same
	listenAddr := util.FixListenAddress(cfg.Listen)
	tunnelAddr := util.FixListenAddress(cfg.ListenTunnel)
	sameAddress := cfg.ListenTunnel != "" && listenAddr == tunnelAddr

	// Get tunnel domain for routing
	var tunnelDomainMatch *regexp.Regexp = nil
	if cfg.TunnelDomain != "" {
		// Create regex to match tunnel domain (always wildcard)
		tunnelDomainPattern := "^[a-zA-Z0-9-]+" + strings.TrimLeft(strings.Replace(cfg.TunnelDomain, ".", "\\.", -1), "*") + "$"
		tunnelDomainMatch = regexp.MustCompile(tunnelDomainPattern)
		logger.Debug("tunnel domain pattern", "tunnelDomainPattern", tunnelDomainPattern)
	}

	// If have a wildcard domain or need tunnel routing, build domain-based routes
	if wildcardDomain != "" || sameAddress {
		if wildcardDomain != "" {
			logger.Debug("wildcard domain", "wildcardDomain", wildcardDomain)
		}
		if sameAddress {
			logger.Debug("using domain routing for tunnel traffic (same listen address)")
		}

		// Remove the port from the wildcard domain
		var wildcardMatch *regexp.Regexp = nil
		if wildcardDomain != "" {
			if host, _, err := net.SplitHostPort(wildcardDomain); err == nil {
				wildcardDomain = host
			}
			// Create a regex to match the wildcard domain; with per-user
			// subdomains under it a host may also hold the username as a
			// second label, <space>.<user>.<domain>.
			labels := "[a-zA-Z0-9-]+"
			if cfg.UserSubdomainsEnabled() && cfg.SeparateUserDomain() == "" {
				labels = "[a-zA-Z0-9-]+(\\.[a-zA-Z0-9-]+)?"
			}
			wildcardMatch = regexp.MustCompile("^" + labels + strings.TrimLeft(strings.Replace(wildcardDomain, ".", "\\.", -1), "*") + "$")
		}

		// Get our hostname without port if present
		hostname := u.Host
		if host, _, err := net.SplitHostPort(hostname); err == nil {
			hostname = host
		}

		// Get the routes for the wildcard domain and tunnel server
		wildcardRoutes := proxy.PortRoutes()
		tunnelRoutes := http.NewServeMux()
		tunnel_server.Routes(tunnelRoutes)

		domainMux := http.NewServeMux()
		domainMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			// Extract hostname without port if present
			requestHost := r.Host
			if host, _, err := net.SplitHostPort(requestHost); err == nil {
				requestHost = host
			}

			// Check if this is tunnel domain traffic
			if sameAddress && tunnelDomainMatch != nil && tunnelDomainMatch.MatchString(requestHost) {
				// Route tunnel domain traffic to tunnel handlers
				tunnelRoutes.ServeHTTP(w, r)
			} else if isClusterGossip(r, cfg.Cluster.AdvertiseAddr) {
				appRoutes.ServeHTTP(w, r)
			} else if requestHost == hostname || (tunnelServerUrl != nil && requestHost == tunnelServerUrl.Hostname()) {
				appRoutes.ServeHTTP(w, r)
			} else if (wildcardMatch != nil && wildcardMatch.MatchString(requestHost)) || cfg.IsUserDomainHost(requestHost) {
				wildcardRoutes.ServeHTTP(w, r)
			} else {
				if r.URL.Path == "/health" {
					web.HandleHealthPage(w, r)
				} else {
					http.NotFound(w, r)
				}
			}
		})

		router = domainMux
	} else {
		// No wildcard domain and different addresses, just use the app routes
		router = appRoutes
	}

	// Every reply says which version answered, and a knot command from
	// another minor version is turned away.
	router = httpstop.Handler(middleware.KnotVersion(router))

	var tlsConfig *tls.Config = nil

	// If server should use TLS
	if cfg.TLS.UseTLS {
		logger.Debug("using TLS")

		// If have both a cert and key file, use them
		certFile := cfg.TLS.CertFile
		keyFile := cfg.TLS.KeyFile
		if certFile != "" && keyFile != "" {
			logger.Info("using cert file", "certFile", certFile)
			logger.Info("using key file", "keyFile", keyFile)

			serverTLSCert, err := tls.LoadX509KeyPair(certFile, keyFile)
			if err != nil {
				logger.WithError(err).Fatal("Error loading certificate and key file")
			}

			tlsConfig = &tls.Config{
				Certificates: []tls.Certificate{serverTLSCert},
			}
		} else {
			// Otherwise generate a self-signed cert
			logger.Info("generating self-signed certificate")

			// Build the list of domains to include in the cert
			var sslDomains []string

			serverURL := cfg.URL
			u, err := url.Parse(serverURL)
			if err != nil {
				logger.Fatal(err.Error())
			}
			hostname := u.Host
			if host, _, err := net.SplitHostPort(hostname); err == nil {
				hostname = host
			}

			sslDomains = append(sslDomains, hostname)
			if hostname != "localhost" {
				sslDomains = append(sslDomains, "localhost")
			}

			if tunnelServerUrl != nil {
				sslDomains = append(sslDomains, tunnelServerUrl.Hostname())
			}

			// If wildcard domain given add it
			wildcardDomain := cfg.WildcardDomain
			if wildcardDomain != "" {
				if host, _, err := net.SplitHostPort(wildcardDomain); err == nil {
					wildcardDomain = host
				}

				sslDomains = append(sslDomains, wildcardDomain)
			}

			cert, key, err := util.GenerateCertificate(sslDomains, []net.IP{net.ParseIP("127.0.0.1")})
			if err != nil {
				logger.WithError(err).Fatal("error generating certificate and key")
			}

			serverTLSCert, err := tls.X509KeyPair([]byte(cert), []byte(key))
			if err != nil {
				logger.WithError(err).Fatal("error generating server TLS cert")
			}

			tlsConfig = &tls.Config{
				Certificates: []tls.Certificate{serverTLSCert},
			}
		}
	}

	// Start the gossip server
	cluster := cluster.NewCluster(
		cfg.Cluster.Key,
		cfg.Cluster.AdvertiseAddr,
		cfg.Cluster.BindAddr,
		routes,
		cfg.Cluster.Compression,
		cfg.Cluster.AllowLeafNodes,
		cfg.Cluster.TCPOnly,
	)
	service.SetTransport(cluster)
	service.SetContainerService(cluster.ContainerService(service.GetContainerService(), routes))

	// serverCtx ends as the server begins to stop, and with it the background work
	// and the connections that would never end by themselves; requestCtx once
	// the other requests have had time to finish.
	serverCtx, serverCancel := context.WithCancel(context.Background())
	requestCtx, requestCancel := httpstop.Context(serverCtx)

	// Warn when a disk holding a BadgerDB database runs low on space
	go diskspace.Watch(serverCtx, logger, badgerDirs(cfg)...)

	// Run the http server
	server := &http.Server{
		Addr:              listen,
		Handler:           router,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      5 * time.Minute, // Extended to support AI thinking time
		IdleTimeout:       120 * time.Second,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig:         tlsConfig,
		BaseContext: func(l net.Listener) context.Context {
			return requestCtx
		},
	}
	// Restricted spaces reach the server URL through their egress proxy;
	// those connections are served by this handler in process, behind the
	// restricted spaces' allowlist.
	inProcessServer := agent_server.SetInProcessAPI(server, middleware.RestrictedChannel)

	// No agent can connect before agent_server.ListenAndServe, which says how
	// long they are expected for from then on
	service.ExpectAgents(time.Hour)

	go func() {
		for {
			var err error
			if cfg.TLS.UseTLS {
				err = server.ListenAndServeTLS("", "")
			} else {
				err = server.ListenAndServe()
			}
			if err == http.ErrServerClosed {
				return
			}
			logger.WithError(err).Error("web server")
		}
	}()

	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)

	// Load event sink cache before boot cleanup can fire lifecycle events
	service.GetEventDispatcher().ReloadSinks()

	// Inject the .stack.* variable resolver so templates can reference sibling
	// spaces within a stack (registered after the database is ready).
	model.SetStackResolver(service.BuildStackVariableData)

	// Start background runtime availability tracking — probing runtimes
	// (docker info, virsh …) has multi-second timeouts, and everything from
	// the template list to boot cleanup reads the result. The first probe
	// is synchronous so boot-time consumers start with data.
	runtime.StartBackgroundRefresh()

	// Stop orphaned runtimes and clean up broken space states before joining the cluster
	service.GetContainerService().CleanupOnBoot()

	// Start the cluster and join the peers
	if err := cluster.Start(
		cfg.Cluster.Peers,
		cfg.Origin.Server,
		cfg.Origin.Token,
	); err != nil {
		log.Fatal("Failed to start cluster", "error", err)
	}

	// Recovered responses are gossiped, so not before the cluster has started
	openai.RecoverResponses()

	// Kick off a one-shot background fetch of the base image manifest from
	// the update URL (no periodic loop; the catalog only changes on startup
	// or via an explicit admin refresh). Does nothing unless both
	// --base-images-update-enabled and --base-images-update-url are set.
	specwizard.FetchOnStartup()

	service.GetPoolService().StartSweep()
	service.GetPoolService().StartReaper()
	service.GetPoolService().InitLeases()
	methods.DefaultRegistry().SetDrainChecker(func(spaceID string) bool {
		return service.GetPoolService().IsDrained(spaceID)
	})
	methods.DefaultRegistry().SetLeaseChecker(func(spaceID string) bool {
		return service.GetPoolService().IsLeased(spaceID)
	})

	// Start the agent server
	// The agent listener is TLS-only, with the zone's deterministic
	// certificate: every server in the zone derives the same key pair from
	// the shared encryption key, so one pinned fingerprint authenticates
	// whichever server an agent connects to.
	agentCert, err := crypt.AgentTLSCert(cfg.EncryptionKey)
	if err != nil {
		logger.WithError(err).Fatal("failed to build agent TLS certificate")
	}
	agentListen := util.FixListenAddress(cfg.ListenAgent)
	agent_server.ListenAndServe(agentListen, &tls.Config{
		Certificates: []tls.Certificate{agentCert},
		MinVersion:   tls.VersionTLS12,
	})

	// Start the relay restricted spaces' agents reach the agent listeners
	// through: they have no network device, only this socket's directory
	// mounted in.
	container.SetAgentZipSource(web.AgentZip)
	netRestrictionRelay := &relay.Server{
		Dir:              cfg.RestrictedSocketDir,
		OwnEndpoint:      cfg.AgentEndpoint,
		OwnListen:        agentListen,
		ClusterEndpoints: cluster.GetAgentEndpoints,
	}
	// Only a Linux server can share a socket with its containers; elsewhere
	// they run in a VM the socket can't reach, and placement keeps restricted
	// spaces off this node.
	if goruntime.GOOS == "linux" {
		if err := netRestrictionRelay.Start(); err != nil {
			logger.WithError(err).Warn("restricted spaces unavailable: relay socket not started")
		} else {
			runtime.SetNetRestrictionRelayReady(true)
			if !cfg.RestrictedRelabel && selinuxEnforcing() {
				logger.Warn("SELinux is enforcing: restricted spaces' agents may be denied the relay socket; set server.restricted.selinux_relabel")
			}
		}
		// Restricted KVM spaces have no NIC either: their agent reaches the
		// same relay over vsock.
		// A host without vsock support only matters if it runs KVM.
		if cfg.RestrictedVsockPort > 0 {
			netRestrictionRelay.VsockPeerName = kvm.DomainForCID
			if err := netRestrictionRelay.StartVsock(uint32(cfg.RestrictedVsockPort)); err != nil {
				if runtime.DetectKVMAvailable() {
					logger.WithError(err).Warn("restricted KVM spaces unavailable: relay vsock listener not started")
				} else {
					logger.WithError(err).Debug("relay vsock listener not started")
				}
			} else {
				runtime.SetKVMNetRestrictionRelayReady(true)
			}
		}
		defer netRestrictionRelay.Close()
	}
	// Apple containers each run in their own VM, out of the socket's
	// reach; the agent of a restricted one listens on a socket Apple
	// publishes on the host, and the relay dials it.
	if goruntime.GOOS == "darwin" {
		if _, err := netRestrictionRelay.StartReverse(); err != nil {
			logger.WithError(err).Warn("restricted Apple container spaces unavailable: relay not started")
		} else {
			runtime.SetAppleNetRestrictionRelayReady(true)
		}
		defer netRestrictionRelay.Close()
	}

	// Advertise the runtimes the relay made available for restricted spaces now, not at the
	// next metadata refresh.
	cluster.RefreshRuntimeMetadata()

	// Start the spaces that were running when the host went down and whose
	// runtime doesn't start them itself, as Podman doesn't. The cluster may
	// know that a space was stopped, deleted or moved since, so its records
	// are waited for, though not for ever. Must stay after everything a space needs from
	// this server is up.
	go func() {
		if cluster.WaitSpacesSynced(serverCtx) {
			containerHelper.NewContainerHelper().WatchPendingJobs()
			go containerHelper.NewContainerHelper().CheckNomadJobs(serverCtx)
			containerHelper.NewContainerHelper().StartExitedSpaces(serverCtx)
		}
	}()

	// Start a tunnel server only if using different addresses
	if cfg.ListenTunnel != "" && !sameAddress {
		tunnel_server.ListenAndServe(tunnelAddr, tlsConfig)
	}

	audit.Log(
		model.AuditActorSystem,
		model.AuditActorTypeSystem,
		model.AuditEventSystemStart,
		"",
		&map[string]interface{}{
			"build": build.Version,
		},
	)

	// Block until we receive our signal or a programmatic quit.
	select {
	case <-c:
	case <-quit:
	}

	// Stop the background work, and close the event streams and websockets
	serverCancel()

	// Shutdown response worker pool
	openai.ShutdownResponseWorker()

	// Shutdown the HTTP server, giving the requests under way a short time to
	// finish. All they use, the cluster included, must still be up.
	httpstop.Shutdown(5*time.Second, requestCancel, server, inProcessServer)

	// Not before the event streams have ended: they leave the hub as they do
	sse.GetHub().Shutdown()

	// Then shutdown the server cluster
	cluster.Stop()

	fmt.Print("\r")
	logger.Info("shutdown")
	return nil
}

// selinuxEnforcing reports whether SELinux is enforcing on this host.
func selinuxEnforcing() bool {
	b, err := os.ReadFile("/sys/fs/selinux/enforce")
	return err == nil && strings.TrimSpace(string(b)) == "1"
}

// netRestrictionSocketDir returns the relay socket directory: the configured
// one, else ~/.knot/relay.
func netRestrictionSocketDir(dir string) string {
	if dir != "" {
		return absPath(dir)
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".knot", "relay")
	}
	return filepath.Join(os.TempDir(), "knot-relay")
}

// badgerDirs returns the directories of the BadgerDB databases in use. MySQL and
// PostgreSQL are used before BadgerDB when several databases are enabled.
func badgerDirs(cfg *config.ServerConfig) []string {
	var dirs []string
	if cfg.BadgerDB.Enabled && !cfg.MySQL.Enabled && !cfg.Postgres.Enabled {
		dirs = append(dirs, cfg.BadgerDB.Path)
	}
	if cfg.FilesPath != "" {
		dirs = append(dirs, filepath.Join(cfg.FilesPath, "db"))
	}
	return dirs
}

// envFallback returns v when non-empty, otherwise the named environment
// variable. Used so server.nomad.dc / .region default to NOMAD_DC /
// NOMAD_REGION (set automatically when knot runs as a Nomad job) while still
// allowing an explicit flag/config/KNOT_* to override.
func envFallback(v, env string) string {
	if v != "" {
		return v
	}
	return os.Getenv(env)
}

// absPath resolves a filesystem path against the directory knot was started
// from, so relative KVM paths (e.g. a cloud image path of ".") keep that
// meaning regardless of what later code does. Empty stays empty — it means
// "use the default".
func absPath(v string) string {
	if v == "" {
		return ""
	}
	if abs, err := filepath.Abs(v); err == nil {
		return abs
	}
	return v
}

// chatProviderForType maps the user-facing chat API type to the MCP
// package's provider name; unknown types are OpenAI-compatible.
func chatProviderForType(chatType string) string {
	switch chatType {
	case "anthropic":
		return string(ai.ProviderClaude)
	case "google":
		return string(ai.ProviderGemini)
	case "ollama":
		return string(ai.ProviderOllama)
	case "xai", "grok":
		return string(ai.ProviderGrok)
	default:
		return string(ai.ProviderOpenAI)
	}
}

// chatProviderBaseURLs are the default base URLs for chat providers, used
// when only a provider is configured.
var chatProviderBaseURLs = map[string]string{
	string(ai.ProviderOpenAI):  "https://api.openai.com/v1",
	string(ai.ProviderClaude):  "https://api.anthropic.com/v1",
	string(ai.ProviderGemini):  "https://generativelanguage.googleapis.com/v1beta",
	string(ai.ProviderOllama):  "http://127.0.0.1:11434/v1",
	string(ai.ProviderMistral): "https://api.mistral.ai/v1",
	string(ai.ProviderZAi):     "https://api.z.ai/api/paas/v4",
	string(ai.ProviderGrok):    "https://api.x.ai/v1",
}

// localChatBaseURL is where an OpenAI-compatible chat endpoint is assumed to
// be when neither a provider nor a base URL is configured.
const localChatBaseURL = "http://127.0.0.1:11434/v1"

// resolveChatEndpoint works out the chat provider and base URL from the
// config:
//   - type: the API protocol of the endpoint at base_url (precedence over
//     provider). Without a base_url, the OpenAI and Ollama protocols assume a
//     local server, as before; others use their provider's default.
//   - provider alone: that provider, at its default base URL unless base_url
//     overrides it.
//   - neither: an OpenAI-compatible server on localhost.
func resolveChatEndpoint(chatType, provider, baseURL string) (string, string) {
	switch {
	case chatType != "":
		provider = chatProviderForType(chatType)
		if baseURL == "" {
			if provider == string(ai.ProviderOpenAI) || provider == string(ai.ProviderOllama) {
				baseURL = localChatBaseURL
			} else {
				baseURL = chatProviderBaseURLs[provider]
			}
		}
	case provider != "":
		if baseURL == "" {
			baseURL = chatProviderBaseURLs[provider]
		}
	default:
		provider = string(ai.ProviderOpenAI)
		if baseURL == "" {
			baseURL = localChatBaseURL
		}
	}
	return provider, baseURL
}

func buildServerConfig(cmd *cli.Command) *config.ServerConfig {
	logger := log.WithGroup("server")

	// Get the hostname with fallback logic
	hostname := cmd.GetString("hostname")
	if hostname == "" {
		hostname = os.Getenv("NOMAD_DC")
		if hostname == "" {
			var err error
			hostname, err = os.Hostname()
			if err != nil {
				log.Fatal("Error getting hostname:", "err", err)
			}
			hostname = strings.Split(hostname, ".")[0]
		}
	}

	// Use hostname as default for zone if not set
	zone := cmd.GetString("zone")
	if zone == "" {
		zone = hostname
	}

	serverCfg := &config.ServerConfig{
		DesktopMode:            cmd.Name == "knot",
		Listen:                 cmd.GetString("listen"),
		ListenAgent:            cmd.GetString("listen-agent"),
		RestrictedSocketDir:    netRestrictionSocketDir(cmd.GetString("restricted-socket-dir")),
		RestrictedRelabel:      cmd.GetBool("restricted-selinux-relabel"),
		RestrictedVsockPort:    cmd.GetInt("restricted-vsock-port"),
		URL:                    cmd.GetString("url"),
		AgentEndpoint:          cmd.GetString("agent-endpoint"),
		WildcardDomain:         cmd.GetString("wildcard-domain"),
		UserSubdomains:         config.NormalizeUserSubdomains(cmd.GetString("user-subdomains")),
		UserDomain:             cmd.GetString("user-domain"),
		HTMLPath:               cmd.GetString("html-path"),
		TemplatePath:           cmd.GetString("template-path"),
		AgentPath:              cmd.GetString("agent-path"),
		PackagePath:            cmd.GetString("package-path"),
		PrivateFilesPath:       cmd.GetString("private-files-path"),
		FilesPath:              absPath(cmd.GetString("files-path")),
		FilesDefaultQuotaMB:    cmd.GetInt("files-default-quota-mb"),
		FilesDefaultMaxBuckets: cmd.GetInt("files-default-max-buckets"),
		FilesNoSync:            cmd.GetBool("files-no-sync"),
		PublicFilesPath:        cmd.GetString("public-files-path"),
		MCPToolsPath:           cmd.GetString("mcp-tools-path"),
		MCPToolsDisabled:       cmd.GetStringSlice("mcp-disable-builtin-tools"),
		PluginsPath:            cmd.GetString("plugins-path"),
		DownloadPath:           cmd.GetString("download-path"),
		DisableSpaceCreate:     cmd.GetBool("disable-space-create"),
		ListenTunnel:           cmd.GetString("listen-tunnel"),
		TunnelDomain:           cmd.GetString("tunnel-domain"),
		TunnelServer:           cmd.GetString("tunnel-server"),
		EncryptionKey:          cmd.GetString("encrypt"),
		Zone:                   zone,
		Hostname:               hostname,
		Timezone:               cmd.GetString("timezone"),
		LeafNode:               cmd.GetString("origin-server") != "" && cmd.GetString("origin-token") != "",
		AuthIPRateLimiting:     cmd.GetBool("auth-ip-rate-limiting"),
		DNSEnabled:             cmd.GetBool("dns-enabled"),
		DNSListen:              cmd.GetString("dns-listen"),
		Nameservers:            cmd.GetStringSlice("nameservers"),
		MCPToolTimeout:         cmd.GetInt("mcp-tool-timeout"),
		ScriptFSAllowedPaths:   cmd.GetStringSlice("script-fs-allowed-paths"),
		ScriptNetPolicyFile:    cmd.GetString("script-net-policy"),
		Origin: config.OriginConfig{
			Server: cmd.GetString("origin-server"),
			Token:  cmd.GetString("origin-token"),
		},
		TOTP: config.TOTPConfig{
			Enabled: cmd.GetBool("enable-totp"),
			Window:  cmd.GetInt("totp-window"),
			Issuer:  cmd.GetString("totp-issuer"),
		},
		UI: config.UIConfig{
			HideSupportLinks:   cmd.GetBool("hide-support-links"),
			HideAPITokens:      cmd.GetBool("hide-api-tokens"),
			EnableGravatar:     cmd.GetBool("enable-gravatar"),
			LogoURL:            cmd.GetString("logo-url"),
			LogoInvert:         cmd.GetBool("logo-invert"),
			EnableBuiltinIcons: cmd.GetBool("enable-builtin-icons"),
			Icons:              cmd.GetStringSlice("icons"),
		},
		Cluster: config.ClusterConfig{
			Key:                 cmd.GetString("cluster-key"),
			AdvertiseAddr:       cmd.GetString("cluster-advertise-addr"),
			BindAddr:            cmd.GetString("cluster-bind-addr"),
			DirectURL:           cmd.GetString("cluster-direct-url"),
			Peers:               cmd.GetStringSlice("cluster-peer"),
			AllowLeafNodes:      cmd.GetBool("allow-leaf-nodes"),
			MinClusterSize:      cmd.GetInt("min-cluster-size"),
			ExpectedClusterSize: cmd.GetInt("expected-cluster-size"),
			ForceStart:          cmd.GetBool("cluster-force-start"),
			Compression:         cmd.GetBool("cluster-compression"),
			TCPOnly:             cmd.GetBool("cluster-tcp-only"),
		},
		MySQL: config.MySQLConfig{
			Enabled:               cmd.GetBool("mysql-enabled"),
			Host:                  cmd.GetString("mysql-host"),
			Port:                  cmd.GetInt("mysql-port"),
			User:                  cmd.GetString("mysql-user"),
			Password:              cmd.GetString("mysql-password"),
			Database:              cmd.GetString("mysql-database"),
			ConnectionMaxIdle:     cmd.GetInt("mysql-connection-max-idle"),
			ConnectionMaxOpen:     cmd.GetInt("mysql-connection-max-open"),
			ConnectionMaxLifetime: cmd.GetInt("mysql-connection-max-lifetime"),
		},
		Postgres: config.PostgresConfig{
			Enabled:               cmd.GetBool("postgres-enabled"),
			Host:                  cmd.GetString("postgres-host"),
			Port:                  cmd.GetInt("postgres-port"),
			User:                  cmd.GetString("postgres-user"),
			Password:              cmd.GetString("postgres-password"),
			Database:              cmd.GetString("postgres-database"),
			SSLMode:               cmd.GetString("postgres-sslmode"),
			ConnectionMaxIdle:     cmd.GetInt("postgres-connection-max-idle"),
			ConnectionMaxOpen:     cmd.GetInt("postgres-connection-max-open"),
			ConnectionMaxLifetime: cmd.GetInt("postgres-connection-max-lifetime"),
		},
		BadgerDB: config.BadgerDBConfig{
			Enabled: cmd.GetBool("badgerdb-enabled"),
			Path:    cmd.GetString("badgerdb-path"),
		},
		Redis: config.RedisConfig{
			Enabled:    cmd.GetBool("redis-enabled"),
			Hosts:      cmd.GetStringSlice("redis-hosts"),
			Password:   cmd.GetString("redis-password"),
			DB:         cmd.GetInt("redis-db"),
			MasterName: cmd.GetString("redis-master-name"),
			KeyPrefix:  cmd.GetString("redis-key-prefix"),
		},
		AuthRateLimitAttempts: cmd.GetInt("auth-rate-limit-attempts"),
		AuthRateLimitWindow:   cmd.GetInt("auth-rate-limit-window"),
		AuthRateLimitBlock:    cmd.GetInt("auth-rate-limit-block"),
		Audit: config.AuditConfig{
			Retention:      cmd.GetInt("audit-retention"),
			Routing:        cmd.GetString("audit-routing"),
			AuditStream:    cmd.GetString("audit-stream"),
			FileOperations: cmd.GetBool("audit-file-operations"),
			SpaceSessions:  cmd.GetBool("audit-space-sessions"),
		},
		Docker: config.DockerConfig{
			Host: cmd.GetString("docker-host"),
		},
		Podman: config.PodmanConfig{
			Host: cmd.GetString("podman-host"),
		},
		Nomad: config.NomadConfig{
			Host:  cmd.GetString("nomad-addr"),
			Token: cmd.GetString("nomad-token"),
			// Fall back to the NOMAD_DC / NOMAD_REGION env vars (set automatically
			// when knot itself runs as a Nomad job) so existing deployments keep
			// working without explicit config; the flags/config/KNOT_* override.
			DC:     envFallback(cmd.GetString("nomad-dc"), "NOMAD_DC"),
			Region: envFallback(cmd.GetString("nomad-region"), "NOMAD_REGION"),
		},
		KVM: config.KVMConfig{
			ImagesPath:     absPath(cmd.GetString("kvm-images-path")),
			CloudImagePath: absPath(cmd.GetString("kvm-cloud-image-path")),
			BaseImagePath:  absPath(cmd.GetString("kvm-base-image-path")),
			Resolvers:      cmd.GetStringSlice("kvm-resolvers"),
		},
		EnabledBackends: cmd.GetStringSlice("enabled-backends"),
		TLS: config.TLSConfig{
			CertFile:   cmd.GetString("cert-file"),
			KeyFile:    cmd.GetString("key-file"),
			UseTLS:     cmd.GetBool("use-tls"),
			SkipVerify: cmd.GetBool("tls-skip-verify"),
		},
		MCP: func() config.MCPConfig {
			mcpConfig := config.MCPConfig{
				Enabled: cmd.GetBool("mcp-enabled"),
			}

			// Load remote servers from TOML configuration
			if cmd.ConfigFile.FileUsed() != "" {
				typedConfig := cli.NewTypedConfigFile(cmd.ConfigFile)
				if remoteServers := typedConfig.GetObjectSlice("server.mcp.remote_servers"); remoteServers != nil {
					for _, server := range remoteServers {
						if server, ok := server.(interface {
							GetString(string) string
							GetBool(string) bool
							GetStringSlice(string) []string
						}); ok {
							remoteServer := config.MCPRemoteServerConfig{}
							if ns := server.GetString("namespace"); ns != "" {
								remoteServer.Namespace = ns
							}
							if url := server.GetString("url"); url != "" {
								remoteServer.URL = url
							}
							if token := server.GetString("token"); token != "" {
								remoteServer.Token = token
							}
							if visibility := server.GetString("tool_visibility"); visibility != "" {
								remoteServer.ToolVisibility = visibility
							}
							if command := server.GetString("command"); command != "" {
								remoteServer.Command = command
							}
							if args := server.GetStringSlice("args"); len(args) > 0 {
								remoteServer.Args = args
							}
							if env := server.GetStringSlice("env"); len(env) > 0 {
								remoteServer.Env = env
							}
							remoteServer.Notifications = server.GetBool("notifications")
							mcpConfig.RemoteServers = append(mcpConfig.RemoteServers, remoteServer)
						}
					}
				}
			}

			return mcpConfig
		}(),
		Chat: func() config.ChatConfig {
			chatCfg := config.ChatConfig{
				Enabled:          cmd.GetBool("chat-enabled"),
				Type:             cmd.GetString("chat-type"),
				Provider:         cmd.GetString("chat-provider"),
				APIKey:           cmd.GetString("chat-api-key"),
				BaseURL:          cmd.GetString("chat-base-url"),
				OpenAIAPIKey:     cmd.GetString("chat-openai-api-key"),
				OpenAIBaseURL:    cmd.GetString("chat-openai-base-url"),
				Model:            cmd.GetString("chat-model"),
				MaxTokens:        cmd.GetInt("chat-max-tokens"),
				Temperature:      chatTemperature(cmd),
				SystemPromptFile: cmd.GetString("chat-system-prompt-file"),
				ReasoningEffort:  cmd.GetString("chat-reasoning-effort"),
				UIStyle:          cmd.GetString("chat-ui-style"),
			}

			// Fallback to deprecated openai_* keys if new keys are not set
			if chatCfg.APIKey == "" && chatCfg.OpenAIAPIKey != "" {
				chatCfg.APIKey = chatCfg.OpenAIAPIKey
			}
			if chatCfg.BaseURL == "" && chatCfg.OpenAIBaseURL != "" {
				chatCfg.BaseURL = chatCfg.OpenAIBaseURL
			}

			chatCfg.Provider, chatCfg.BaseURL = resolveChatEndpoint(chatCfg.Type, chatCfg.Provider, chatCfg.BaseURL)

			return chatCfg
		}(),
		BaseImageRegistry:         cmd.GetString("base-image-registry"),
		BaseImagesManifest:        cmd.GetString("base-images-manifest"),
		BaseImageRegistryUser:     cmd.GetString("base-image-registry-user"),
		BaseImageRegistryPassword: cmd.GetString("base-image-registry-password"),
		BaseImagesUpdateEnabled:   cmd.GetBool("base-images-update-enabled"),
		BaseImagesUpdateURL:       cmd.GetString("base-images-update-url"),
	}

	// If tunnel domain doesn't start with a . then prefix it, strip leading * if present
	if serverCfg.TunnelDomain != "" {
		serverCfg.TunnelDomain = strings.TrimPrefix(serverCfg.TunnelDomain, "*")

		if !strings.HasPrefix(serverCfg.TunnelDomain, ".") {
			serverCfg.TunnelDomain = "." + serverCfg.TunnelDomain
		}
	}

	// If tunnel server not given then use the instances url as the tunnel server
	if serverCfg.TunnelServer == "" {
		serverCfg.TunnelServer = serverCfg.URL
	}

	// Force the zone for leaf nodes
	if serverCfg.LeafNode {
		serverCfg.Zone = model.LeafNodeZone
	}

	if serverCfg.Timezone == "" {
		serverCfg.Timezone, _ = time.Now().Zone()
	}
	logger.Info("timezone", "timezone", serverCfg.Timezone)

	// Desktop mode (bare `knot`, typically launched by double-clicking the
	// macOS app where no config file is found): apply local-first defaults
	// so the server starts with zero configuration. Only fills in values
	// that were not set via flag, config file or environment; `knot server`
	// keeps its explicit-configuration requirements.
	if cmd.Name == "knot" {
		if serverCfg.AgentEndpoint == "" {
			// Agents connect from containers and cannot reach 127.0.0.1, so
			// default to the host's IP on the agent listener port.
			port := "3010"
			if _, p, err := net.SplitHostPort(serverCfg.ListenAgent); err == nil && p != "" {
				port = p
			}
			serverCfg.AgentEndpoint = util.HostIPToken + ":" + port
		}

		// Bind the agent listener on the host IP too — a loopback bind is
		// unreachable from the containers the agents run in.
		if serverCfg.ListenAgent == "127.0.0.1:3010" {
			serverCfg.ListenAgent = util.HostIPToken + ":3010"
		}

		// Local wildcard zone, served by the DNS server when enabled.
		if serverCfg.WildcardDomain == "" {
			serverCfg.WildcardDomain = "*.knot.internal"
		}

		if !serverCfg.MySQL.Enabled && !serverCfg.Postgres.Enabled && !serverCfg.BadgerDB.Enabled && !serverCfg.Redis.Enabled {
			if home, err := os.UserHomeDir(); err == nil {
				serverCfg.BadgerDB.Enabled = true
				if serverCfg.BadgerDB.Path == "" || serverCfg.BadgerDB.Path == "./badger" {
					serverCfg.BadgerDB.Path = filepath.Join(home, ".knot", "data")
				}
				logger.Info("desktop mode: no database configured, using embedded BadgerDB", "path", serverCfg.BadgerDB.Path)
			}
		}

		// Align the listener with the default URL: a desktop app serves the
		// UI over plain HTTP (no self-signed certificate warnings) and binds
		// loopback only, since without TLS an all-interfaces bind would
		// expose the UI unencrypted to the network. Only applies when both
		// the URL and listen address are still at their defaults.
		if serverCfg.URL == "http://127.0.0.1:3000" && serverCfg.TLS.UseTLS {
			serverCfg.TLS.UseTLS = false
			if serverCfg.Listen == ":3000" {
				serverCfg.Listen = "127.0.0.1:3000"
			}
			logger.Info("desktop mode: serving plain HTTP on loopback (set server.url to https:// or configure server.tls.use_tls to override)")
		}
	}

	// Resolve the host IP token in any address so agents in containers get
	// an endpoint they can actually reach. Applies to desktop and server
	// modes alike; the token may appear in user configuration.
	serverCfg.AgentEndpoint = util.ResolveHostIP(serverCfg.AgentEndpoint)
	serverCfg.ListenAgent = util.ResolveHostIP(serverCfg.ListenAgent)
	serverCfg.DNSListen = util.ResolveHostIP(serverCfg.DNSListen)
	// The advertised URL reaches spaces too (it renders into KNOT_SERVER),
	// so the token is valid there as well — and in the tunnel server URL,
	// which defaults from it.
	serverCfg.URL = util.ResolveHostIP(serverCfg.URL)
	serverCfg.TunnelServer = util.ResolveHostIP(serverCfg.TunnelServer)
	serverCfg.Cluster.DirectURL = util.ResolveHostIP(serverCfg.Cluster.DirectURL)

	// Record which config file the server started from; the in-server
	// setup wizard writes updates back to it.
	if cmd.ConfigFile != nil {
		serverCfg.ConfigPath = cmd.ConfigFile.FileUsed()
	}

	config.SetServerConfig(serverCfg)

	// The encryption key underpins agent registration keys, agent tokens
	// and the zone's agent TLS certificate. Every member of a zone must run
	// with the same key.
	if serverCfg.EncryptionKey == "" {
		log.Fatal("an encryption key is required (server.encrypt / --encrypt); all members of a zone must use the same encryption key")
	}

	if err := serverCfg.Cluster.ValidateSizes(); err != nil {
		log.Fatal(err.Error())
	}
	if err := serverCfg.ValidateLeaf(); err != nil {
		log.Fatal(err.Error())
	}

	return serverCfg
}

// isClusterGossip reports whether a request is HTTP gossip sent to the host
// this server advertises for it, which isn't server.url's when servers share
// that.
func isClusterGossip(r *http.Request, advertiseAddr string) bool {
	if r.URL.Path != "/cluster" || (!strings.HasPrefix(advertiseAddr, "http://") && !strings.HasPrefix(advertiseAddr, "https://")) {
		return false
	}
	u, err := url.Parse(advertiseAddr)
	return err == nil && strings.EqualFold((&url.URL{Host: r.Host}).Hostname(), u.Hostname())
}

// chatTemperature returns the configured chat temperature, or nil when it isn't
// set so the provider's default applies; reasoning models reject a temperature.
func chatTemperature(cmd *cli.Command) *float32 {
	if !cmd.HasFlag("chat-temperature") {
		return nil
	}
	t := cmd.GetFloat32("chat-temperature")
	return &t
}
