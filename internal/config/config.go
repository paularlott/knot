package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/paularlott/cli"
	"github.com/paularlott/knot/internal/dns"
	"github.com/paularlott/knot/internal/log"
)

type ServerConfig struct {
	Listen                 string
	ListenAgent            string
	RestrictedSocketDir    string // directory of the relay socket mounted into restricted spaces
	RestrictedRelabel      bool   // add the SELinux relabel option to restricted spaces' socket and resolv.conf mounts
	RestrictedVsockPort    int    // vsock port of the relay restricted KVM spaces' agents dial; 0 disables it
	URL                    string
	AgentEndpoint          string
	WildcardDomain         string
	UserSubdomains         string // off, on or a group name: who gets per-user web hosts <space>.<user>.<user domain>
	UserDomain             string // the domain per-user web hosts are under; empty is the wildcard domain
	HTMLPath               string
	TemplatePath           string
	AgentPath              string
	PackagePath            string
	PrivateFilesPath       string
	FilesPath              string // file storage directory; empty disables file storage
	FilesDefaultQuotaMB    int    // quota for users whose own and group limits are all 0; 0 = unlimited
	FilesDefaultMaxBuckets int    // bucket limit for users whose own and group limits are all 0; 0 = unlimited
	FilesNoSync            bool   // file storage writes are not forced to disk before they are reported done
	PublicFilesPath        string
	DownloadPath           string
	DisableSpaceCreate     bool
	ListenTunnel           string
	TunnelDomain           string
	TunnelServer           string
	EncryptionKey          string
	Zone                   string
	Hostname               string
	Timezone               string
	LeafNode               bool
	// DesktopMode is set when the server was started by bare `knot`
	// (desktop / leaf mode) rather than `knot server`.
	DesktopMode bool
	// ConfigPath is the config file the server was started from, used by
	// the in-server setup wizard to write updates back.
	ConfigPath         string
	AuthIPRateLimiting bool
	// Failed-login rate limiting: block auth after AuthRateLimitAttempts
	// failures within AuthRateLimitWindow seconds, for AuthRateLimitBlock
	// seconds.
	AuthRateLimitAttempts int
	AuthRateLimitWindow   int // seconds
	AuthRateLimitBlock    int // seconds
	DNSEnabled            bool
	DNSListen             string
	Nameservers           []string
	MCPToolTimeout        int
	ScriptFSAllowedPaths  []string
	ScriptNetPolicyFile   string
	Origin                OriginConfig
	TOTP                  TOTPConfig
	UI                    UIConfig
	Cluster               ClusterConfig
	MySQL                 MySQLConfig
	Postgres              PostgresConfig
	BadgerDB              BadgerDBConfig
	Redis                 RedisConfig
	Audit                 AuditConfig
	LogOutput             LogOutputConfig
	Docker                DockerConfig
	Podman                PodmanConfig
	Nomad                 NomadConfig
	KVM                   KVMConfig
	// EnabledBackends is the admin's platform allowlist: which backends the
	// template editor offers and template creation accepts (docker, podman,
	// apple, nomad, kvm). Empty means all. Independent of runtime
	// detection — a listed backend still needs a node that can run it.
	EnabledBackends           []string
	TLS                       TLSConfig
	MCP                       MCPConfig
	Chat                      ChatConfig
	MCPToolsPath              string
	MCPToolsDisabled          []string
	LibDir                    string
	KnotLibPath               string
	PluginsPath               string
	BaseImageRegistry         string
	BaseImagesManifest        string
	BaseImageRegistryUser     string
	BaseImageRegistryPassword string
	BaseImagesUpdateEnabled   bool
	BaseImagesUpdateURL       string
}

// LegacySessionCookieDomain returns the domain earlier versions set on the
// web session cookie to share it with wildcard subdomains, so a cookie left
// from then can be deleted. The session cookie is now host-only: wildcard
// hosts serve users' own code, and web VNC signs in with its own cookie.
// It is derived from WildcardDomain with any leading "*" (and optional ".")
// stripped, and is "" when no wildcard domain is configured or the server
// URL does not live under it.
func (cfg *ServerConfig) LegacySessionCookieDomain() string {
	if cfg.WildcardDomain == "" {
		return ""
	}
	d := strings.TrimPrefix(cfg.WildcardDomain, "*")
	d = strings.TrimPrefix(d, ".")

	if u, err := url.Parse(cfg.URL); err == nil && u.Hostname() != "" {
		host := u.Hostname()
		if host == d || strings.HasSuffix(host, "."+d) {
			return d
		}
	}
	return ""
}

type OriginConfig struct {
	Server string
	Token  string
}

type TOTPConfig struct {
	Enabled bool
	Window  int
	Issuer  string
}

type UIConfig struct {
	HideSupportLinks   bool
	HideAPITokens      bool
	EnableGravatar     bool
	LogoURL            string
	LogoInvert         bool
	EnableBuiltinIcons bool
	Icons              []string
}

type ClusterConfig struct {
	Key           string
	AdvertiseAddr string
	BindAddr      string
	// DirectURL is where servers that share this one's URL can call it.
	DirectURL      string
	Peers          []string
	AllowLeafNodes bool
	Compression    bool
	TCPOnly        bool
	// MinClusterSize is the fewest servers of a zone, this one included, that
	// must see each other for the zone to have a leader, and so to give locks.
	// It must be more than half of the largest number of servers the zone
	// will have, or the two sides of a network split could each have a
	// leader: 2 for up to three servers, 3 for four or five. The default of 1
	// is only for a single server.
	MinClusterSize int
	// ExpectedClusterSize is how many servers the zone has when all are up. It
	// must be the same on each of them. With it a server that has just started
	// knows how many there should be, and with MinClusterSize locks are given
	// again soon after a restart while another server is down. 0 is not set:
	// the servers go by how many they have seen.
	ExpectedClusterSize int
	// ForceStart starts the server though it was out of the cluster for longer
	// than model.MaxServerAbsence.
	ForceStart bool
}

// ValidateLeaf checks that a leaf node isn't given an address in a cluster, as a
// server that has one never connects to its origin server.
func (c *ServerConfig) ValidateLeaf() error {
	if c.LeafNode && c.Cluster.AdvertiseAddr != "" {
		return errors.New("server.origin.server and server.cluster.advertise_addr are both set, but a server is either a leaf of its origin server or a member of a cluster: remove one of them")
	}
	return nil
}

// ValidateSizes checks the numbers of servers.
func (c *ClusterConfig) ValidateSizes() error {
	switch {
	case c.MinClusterSize < 0:
		return fmt.Errorf("server.cluster.min_cluster_size can't be %d, less than 0", c.MinClusterSize)
	case c.ExpectedClusterSize < 0:
		return fmt.Errorf("server.cluster.expected_cluster_size can't be %d, less than 0", c.ExpectedClusterSize)
	case c.ExpectedClusterSize > 0 && c.MinClusterSize > c.ExpectedClusterSize:
		return fmt.Errorf("server.cluster.min_cluster_size is %d, more than the %d servers of server.cluster.expected_cluster_size, so the zone could never have a leader", c.MinClusterSize, c.ExpectedClusterSize)
	}
	return nil
}

type TLSConfig struct {
	CertFile   string
	KeyFile    string
	UseTLS     bool
	SkipVerify bool
}

type MySQLConfig struct {
	Enabled               bool
	Host                  string
	Port                  int
	User                  string
	Password              string
	Database              string
	ConnectionMaxIdle     int
	ConnectionMaxOpen     int
	ConnectionMaxLifetime int
}

type PostgresConfig struct {
	Enabled               bool
	Host                  string
	Port                  int
	User                  string
	Password              string
	Database              string
	SSLMode               string
	ConnectionMaxIdle     int
	ConnectionMaxOpen     int
	ConnectionMaxLifetime int
}

type BadgerDBConfig struct {
	Enabled bool
	Path    string
}

type RedisConfig struct {
	Enabled    bool
	Hosts      []string
	Password   string
	DB         int
	MasterName string
	KeyPrefix  string
}

type AuditConfig struct {
	Retention   int
	Routing     string // "internal" | "external" | "both"
	AuditStream string // stream label for external log driver, defaults to "audit"

	// Data-access auditing for environments holding production data copies.
	// Both default off — noisy for local development.
	FileOperations bool // audit space file read/write/copy operations
	SpaceSessions  bool // audit interactive session opens (terminal, code-server)
}

type LogOutputConfig struct {
	URL      string
	Format   string
	Stream   string
	Headers  map[string]string
	Username string // optional HTTP basic auth username
	Password string // optional HTTP basic auth password
	Token    string // optional bearer token (Authorization: Bearer <token>); takes precedence over basic auth
}

type DockerConfig struct {
	Host string
}

type PodmanConfig struct {
	Host string
}

type NomadConfig struct {
	Host   string
	Token  string
	DC     string // Nomad datacenter, exposed as ${{ .nomad.dc }}. Defaults to NOMAD_DC.
	Region string // Nomad region, exposed as ${{ .nomad.region }}. Defaults to NOMAD_REGION.
}

type KVMConfig struct {
	// ImagesPath is the directory KVM base images are downloaded into and
	// per-space disk overlays + cloud-init seeds live under. It must be
	// writable by knot and readable by the qemu user libvirt runs VMs as —
	// the libvirt images dir (/var/lib/libvirt/images) is the conventional
	// choice when knot runs as root.
	ImagesPath string
	// CloudImagePath is a read-only library of cloud images admins keep on
	// the node. A bare image name in a KVM spec (e.g. "ubuntu-24.04")
	// resolves to <CloudImagePath>/<name> (with ".qcow2" appended when the
	// name has no extension). Empty follows ImagesPath
	// (<ImagesPath>/cloud-images), so relocating the images path moves the
	// library too unless this pins it elsewhere.
	CloudImagePath string
	// BaseImagePath is the cache for base images downloaded from URLs in
	// KVM specs: each file lands under it named after the URL's last path
	// segment and is reused by every later space on the node. Empty follows
	// ImagesPath (<ImagesPath>/base), so relocating the images path moves
	// the cache too unless this pins it elsewhere.
	BaseImagePath string
	// Resolvers are the DNS servers handed to bridged VMs via cloud-init.
	// Defaults to Cloudflare's pair; the gateway is no longer injected
	// implicitly — admins who want the router to answer DNS list it here.
	Resolvers []string
}

type MCPRemoteServerConfig struct {
	Namespace      string   `toml:"namespace"`
	URL            string   `toml:"url"`             // HTTP(S) URL of the remote server (empty for stdio)
	Command        string   `toml:"command"`         // stdio: executable to launch as a subprocess (empty for HTTP)
	Args           []string `toml:"args"`            // stdio: command-line arguments
	Env            []string `toml:"env"`             // stdio: extra KEY=VALUE environment variables (merged on top of the parent environment)
	Token          string   `toml:"token"`           // HTTP bearer token
	ToolVisibility string   `toml:"tool_visibility"` // "native" or "on-demand"
	Notifications  bool     `toml:"notifications"`   // accept listChanged notifications from this server and propagate them
}

type MCPConfig struct {
	Enabled       bool                    `toml:"enabled"`
	RemoteServers []MCPRemoteServerConfig `toml:"remote_servers"`
}

type ChatConfig struct {
	Enabled          bool
	Type             string // API protocol of the endpoint at BaseURL: openai, anthropic, google, ollama, xai. Takes precedence over Provider.
	Provider         string
	APIKey           string
	BaseURL          string
	OpenAIAPIKey     string // Deprecated: use APIKey
	OpenAIBaseURL    string // Deprecated: use BaseURL
	Model            string
	MaxTokens        int
	Temperature      *float32 // nil leaves the provider's default
	SystemPromptFile string
	SystemPrompt     string
	ReasoningEffort  string
	UIStyle          string
}

// Global configuration instance
var (
	serverConfig *ServerConfig
)

// SetServerConfig sets the global server configuration
func SetServerConfig(config *ServerConfig) {
	serverConfig = config
}

// GetServerConfig returns the global server configuration
func GetServerConfig() *ServerConfig {
	return serverConfig
}

const CONFIG_ENV_PREFIX = "KNOT"
const CONFIG_FILE = "knot.toml"
const CONFIG_DIR = "knot"

func InitCommonConfig(cmd *cli.Command) {
	logLevel := cmd.GetString("log-level")

	httpURL := cmd.GetString("log-output-url")
	if httpURL != "" {
		log.ConfigureWithHTTP(
			logLevel, httpURL,
			cmd.GetString("log-output-format"), cmd.GetString("log-output-stream"),
			cmd.GetString("log-output-username"), cmd.GetString("log-output-password"), cmd.GetString("log-output-token"),
		)
	} else {
		log.Configure(logLevel, "console", nil)
	}

	dns.UpdateNameservers(cmd.GetStringSlice("nameservers"))
}
