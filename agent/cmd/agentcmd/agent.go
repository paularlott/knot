package agentcmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/paularlott/knot/agent/cmd/agentcmd/space"
	"github.com/paularlott/knot/internal/agent_service_api"
	"github.com/paularlott/knot/internal/agentapi/agent_client"
	"github.com/paularlott/knot/internal/agentlink"
	"github.com/paularlott/knot/internal/agentpackages"
	"github.com/paularlott/knot/internal/agenttunnel"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/methods"
	knotscriptling "github.com/paularlott/knot/internal/scriptling"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spacejobs"
	"github.com/paularlott/knot/internal/syslogd"
	"github.com/paularlott/knot/internal/util/netrestrictenv"

	"github.com/paularlott/cli"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/scriptling/object"
)

var agentServerCmd = &cli.Command{
	Name:        "start",
	Usage:       "Start the knot agent",
	Description: `Start the knot agent and connect to the host server.`,
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:       "endpoint",
			Usage:      "The address of the server to connect to.",
			ConfigPath: []string{"agent.endpoint"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_AGENT_ENDPOINT"},
		},
		&cli.StringFlag{
			Name:       "space-id",
			Usage:      "The ID of the space the agent is providing.",
			ConfigPath: []string{"agent.space_id"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_SPACEID"},
		},
		&cli.IntFlag{
			Name:         "code-server-port",
			Usage:        "The port to run code-server on, set to 0 to disable.",
			ConfigPath:   []string{"agent.port.code_server"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_CODE_SERVER_PORT"},
			DefaultValue: 0xc0de,
		},
		&cli.IntFlag{
			Name:         "ssh-port",
			Usage:        "The port sshd is running on, set to 0 to disable ssh access.",
			ConfigPath:   []string{"agent.port.ssh"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_SSH_PORT"},
			DefaultValue: 22,
		},
		&cli.BoolFlag{
			Name:         "disable-terminal",
			Usage:        "Disable terminal access.",
			ConfigPath:   []string{"agent.disable_terminal"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_DISABLE_TERMINAL"},
			DefaultValue: false,
		},
		&cli.BoolFlag{
			Name:         "disable-space-io",
			Usage:        "Disable space I/O operations (commands and file copy).",
			ConfigPath:   []string{"agent.disable_space_io"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_DISABLE_SPACE_IO"},
			DefaultValue: false,
		},
		&cli.StringFlag{
			Name:       "methods-file",
			Usage:      "Path to a .toml or .py file used to register JSON-RPC methods when the agent starts (same as 'knot methods register').",
			ConfigPath: []string{"agent.methods_file"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_METHODS_FILE"},
		},
		&cli.StringSliceFlag{
			Name:       "plugin",
			Usage:      "Scriptling plugin executable to load into space scripts (can be repeated); same mechanism as the scriptling CLI.",
			ConfigPath: []string{"agent.plugins"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_PLUGIN"},
		},
		&cli.StringSliceFlag{
			Name:       "plugin-dir",
			Usage:      "Directory of scriptling plugin executables to load into space scripts (can be repeated).",
			ConfigPath: []string{"agent.plugin_dirs"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_PLUGIN_DIR"},
		},
		&cli.StringSliceFlag{
			Name:       "tcp-port",
			Usage:      "Can be specified multiple times to give the list of TCP ports to be exposed to the client.",
			ConfigPath: []string{"agent.port.tcp_port"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_TCP_PORT"},
		},
		&cli.StringSliceFlag{
			Name:       "http-port",
			Usage:      "Can be specified multiple times to give the list of http ports to be exposed via the web interface.",
			ConfigPath: []string{"agent.port.http_port"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_HTTP_PORT"},
		},
		&cli.StringSliceFlag{
			Name:       "https-port",
			Usage:      "Can be specified multiple times to give the list of https ports to be exposed via the web interface.",
			ConfigPath: []string{"agent.port.https_port"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_HTTPS_PORT"},
		},
		&cli.BoolFlag{
			Name:         "update-authorized-keys",
			Usage:        "If given then the agent will update the authorized_keys file with the SSH public key of the user.",
			ConfigPath:   []string{"agent.update_authorized_keys"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_UPDATE_AUTHORIZED_KEYS"},
			DefaultValue: true,
		},
		&cli.IntFlag{
			Name:         "vnc-http-port",
			Usage:        "The port to use for VNC over HTTP.",
			ConfigPath:   []string{"agent.port.vnc_http"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_VNC_HTTP_PORT"},
			DefaultValue: 0,
		},
		&cli.StringFlag{
			Name:       "service-password",
			Usage:      "The password to use for the agent.",
			ConfigPath: []string{"agent.service_password"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_SERVICE_PASSWORD"},
		},
		&cli.StringFlag{
			Name:         "vscode-tunnel",
			Usage:        "The name of the screen running the Visual Studio Code tunnel, blank to disable.",
			ConfigPath:   []string{"agent.vscode_tunnel"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_VSCODE_TUNNEL"},
			DefaultValue: "vscodetunnel",
		},
		&cli.IntFlag{
			Name:         "syslog-port",
			Usage:        "The port to listen on for syslog messages, syslog is disabled if set to 0.",
			ConfigPath:   []string{"agent.syslog_port"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_SYSLOG_PORT"},
			DefaultValue: 1514,
		},
		&cli.IntFlag{
			Name:         "api-port",
			Usage:        "The port to listen on for API requests and logs, disabled if set to 0.",
			ConfigPath:   []string{"agent.api_port"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_API_PORT"},
			DefaultValue: 12201,
		},
		&cli.BoolFlag{
			Name:         "dns-resolver",
			Usage:        "Run a resident DNS resolver on 127.0.0.1:53 that forwards queries to the knot server's DNS (KNOT_SERVER_DNS).",
			ConfigPath:   []string{"agent.dns.resolver"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_AGENT_DNS"},
			DefaultValue: false,
		},
		// TLS flags
		&cli.StringFlag{
			Name:       "cert-file",
			Usage:      "The file with the PEM encoded certificate to use for the agent.",
			ConfigPath: []string{"agent.tls.cert_file"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_CERT_FILE"},
		},
		&cli.StringFlag{
			Name:       "key-file",
			Usage:      "The file with the PEM encoded key to use for the agent.",
			ConfigPath: []string{"agent.tls.key_file"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_KEY_FILE"},
		},
		&cli.StringFlag{
			Name:       "registration-key",
			Usage:      "The space's registration key, required to register with the server (shown in the web UI next to the space ID).",
			ConfigPath: []string{"agent.registration_key"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_REGISTRATION_KEY"},
		},
		&cli.StringFlag{
			Name:       "server-cert-fingerprint",
			Usage:      "The sha256 fingerprint of the server's agent certificate public key, to verify the TLS connection.",
			ConfigPath: []string{"agent.server_cert_fingerprint"},
			EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_SERVER_CERT_FINGERPRINT"},
		},
		&cli.BoolFlag{
			Name:         "use-tls",
			Usage:        "Enable TLS.",
			ConfigPath:   []string{"agent.tls.use_tls"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_USE_TLS"},
			DefaultValue: true,
		},
		&cli.BoolFlag{
			Name:         "tls-skip-verify",
			Usage:        "Skip TLS verification when talking to server.",
			ConfigPath:   []string{"tls.skip_verify"},
			EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_TLS_SKIP_VERIFY"},
			DefaultValue: true,
		},
	},
	Run: func(ctx context.Context, cmd *cli.Command) error {
		logger := log.WithGroup("agent")
		cfg := buildAgentConfig(cmd)

		// Check if agent is already running by pinging it
		if agentlink.IsAgentRunning() {
			fmt.Println("Agent is already running")
			return nil
		}

		// Check address given and valid URL
		if cfg.Endpoint == "" {
			log.Fatal("server address is required")
		}

		// Check the key is given
		if len(cfg.SpaceID) != 36 {
			log.Fatal("space-id is required and must be a valid space ID")
		}

		// Everything the agent runs or starts (its scripts, terminals, SSH
		// sessions, commands) inherits KNOT_API_PORT, the port of the local
		// API below, which is how knot event and knot.event tell they are in
		// a space and where to deliver.
		if cfg.APIPort > 0 {
			os.Setenv(config.CONFIG_ENV_PREFIX+"_API_PORT", fmt.Sprint(cfg.APIPort))
		} else {
			os.Unsetenv(config.CONFIG_ENV_PREFIX + "_API_PORT")
		}

		// Start the resident DNS resolver first (if enabled) so the
		// entrypoint's wait for :53 resolves quickly and the space has DNS as
		// soon as the agent is up.
		// A restricted space has no network to forward queries to: its
		// resolver answers local names only.
		var stopResolver func()
		if netrestrictenv.InNetworkRestrictedSpace() {
			if _, stop := startNetworkRestrictedResolver(); stop != nil {
				stopResolver = stop
			}
		} else if cfg.DNSResolver {
			if _, stop := startResidentResolver(); stop != nil {
				stopResolver = stop
			}
		}

		// Open agent connection to the server
		agentClient := agent_client.NewAgentClient(cfg.Endpoint, cfg.SpaceID)
		agent_client.SetAgentClient(agentClient)
		// The agent's records go to its output, the container's log, and to
		// the space's log too.
		log.Tee(agent_client.NewSpaceLogCopy(agentClient, "knot_agent"))
		// Startup scripts can run as the agent connects, before its sync
		// projects start: knot.files.sync waits for them.
		knotscriptling.ExpectSyncProjectAgent()
		agentClient.ConnectAndServe()

		// In a restricted space, outbound traffic goes through the egress
		// proxy, which carries it to the server over the agent link.
		agentClient.StartEgressProxyIfNetworkRestricted()

		// Start the syslog server if enabled
		if cfg.SyslogPort > 0 {
			go syslogd.StartSyslogd(agentClient, cfg.SyslogPort)
		}

		// Clear the scriptling package cache (~/.knot/cache) so every run
		// starts fresh — spaces always serve the latest knot.zip/libs.zip
		// fetched from the server after an agent restart.
		if home, err := os.UserHomeDir(); err == nil {
			agentpackages.Init(filepath.Join(home, ".knot", "cache"))
		}

		// Load any scriptling plugins the agent was configured with
		// (--plugin / --plugin-dir), so space scripts can import them (e.g.
		// the scriptling database drivers) without them being compiled into
		// the agent. A load failure is fatal: a space that asked for a driver
		// should not start pretending it is present.
		if err := service.LoadAgentPlugins(ctx, cfg.Plugins, cfg.PluginDirs); err != nil {
			log.Fatal("failed to load agent scriptling plugins: " + err.Error())
		}
		defer service.CloseAgentPlugins()

		// Start the http rest and log sink if enabled
		if cfg.APIPort > 0 {
			go agent_service_api.ListenAndServe(agentClient)
		}

		// Start the command socket and wait for it to be ready
		agentlink.StartCommandSocket(agentClient)
		methodsRunner := buildMethodsScriptRunner(agentClient)
		agentlink.SetMethodsScriptRunner(methodsRunner)

		// Start the scheduled jobs service (fires due jobs while the space
		// is running; definitions are pushed by the server on registration
		// and on change, manual trigger via RPC). Run activity and output go
		// to the space's log window via the agent client's log channel, like
		// scripts.
		spacejobs.SetLogger(agent_client.NewAgentClientLogger(agentClient, "knot_jobs"))
		spacejobs.Start()

		// Run sync projects: the template's sync block, and those started
		// with knot file sync-project start, which are started again here.
		syncProjects := startSyncProjects(ctx, agentClient)
		knotscriptling.SetSyncProjectAgent(syncProjectAgent{syncProjects})

		// Install the methods registrar globally for the lifetime of the daemon.
		// Any script that runs in the agent (startup scripts, `knot methods
		// register file.py`) can call knot.methods Server.register(); the call
		// lands here, in-process, with no further IPC. CLI-side scripts (`knot
		// run-script`) register via the agentlink command socket instead —
		// wireMethodsRegistrar in the CLI — so they never hit this in-process hook.
		knotscriptling.SetMethodsRegistrar(agentClient.RegisterMethods)
		knotscriptling.SetMethodsUnregisterAll(agentClient.UnregisterAllMethods)

		// If a methods file was provided, register it on startup the same way
		// `knot methods register <file>` does. Run it in the background so a
		// long-running .py registration script doesn't delay the daemon from
		// reaching the signal wait below, and so a failure here never stops the
		// agent from serving the space.
		if cfg.MethodsFile != "" {
			methodsFile := cfg.MethodsFile
			go func() {
				// Wait for a live server connection before registering — the
				// initial connect runs asynchronously and publishing fails
				// (without retry) until a session exists.
				deadline := time.Now().Add(60 * time.Second)
				for !agentClient.HasLiveServerConnection() {
					if time.Now().After(deadline) {
						logger.Error("timed out waiting for server connection to register methods file", "file", methodsFile)
						return
					}
					time.Sleep(250 * time.Millisecond)
				}

				if err := registerMethodsFile(agentClient, methodsRunner, methodsFile); err != nil {
					logger.WithError(err).Error("failed to register methods from file", "file", methodsFile)
				} else {
					logger.Info("registered methods from file", "file", methodsFile)
				}
			}()
		}

		c := make(chan os.Signal, 1)
		signal.Notify(c, os.Interrupt, syscall.SIGTERM)

		// Block until we receive our signal.
		<-c

		agenttunnel.StopAll()
		spacejobs.Stop()
		knotscriptling.SetSyncProjectAgent(nil)
		syncProjects.StopAll()
		agentlink.StopCommandSocket()
		agentlink.SetMethodsScriptRunner(nil)
		agentClient.Shutdown()
		if stopResolver != nil {
			stopResolver()
		}
		fmt.Println("\r")
		logger.Info("shutdown")

		return nil
	},
}

// buildMethodsScriptRunner returns the function the agent daemon uses to
// evaluate a knot.methods registration script sent over the agentlink socket
// by `knot methods register file.py`. The script runs in the daemon process
// so server.register() can call agentClient.RegisterMethods directly without
// any further IPC. The methods registrar itself is installed once at daemon
// startup; this function only needs to expose the knot.methods libraries on
// the per-call env.
func buildMethodsScriptRunner(agentClient *agent_client.AgentClient) func(content string, args []string) error {
	return func(content string, args []string) error {
		if agentClient == nil {
			return errors.New("agent is not connected")
		}
		env, cleanup, err := service.NewAgentScriptlingEnv(nil, "", service.AgentScriptlingOptions{Argv: args, Output: io.Discard})
		if err != nil {
			return fmt.Errorf("failed to create script environment: %w", err)
		}
		defer cleanup()

		result, err := env.EvalWithContext(context.Background(), content)
		if err != nil {
			return err
		}
		if ex, ok := object.AsException(result); ok && ex.IsSystemExit() {
			return fmt.Errorf("script exited with code %d", ex.GetExitCode())
		}
		if obj, ok := result.(*object.Error); ok {
			return errors.New(obj.Message)
		}
		return nil
	}
}

// registerMethodsFile loads a JSON-RPC method registration from a .toml or .py
// file and registers it with the knot server, mirroring `knot methods register
// <file>` but running in-process at agent startup. A .toml file is parsed into a
// Registration and published via agentClient.RegisterMethods; a .py file is run
// through the daemon's methods script runner so server.register() inside the
// script publishes directly.
func registerMethodsFile(agentClient *agent_client.AgentClient, runScript func(content string, args []string) error, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("failed to read methods file: %w", err)
	}

	switch ext := filepath.Ext(path); ext {
	case ".toml":
		reg, err := methods.LoadRawTOML(data)
		if err != nil {
			return err
		}
		return agentClient.RegisterMethods(reg)
	case ".py":
		return runScript(string(data), nil)
	default:
		return fmt.Errorf("unsupported methods file extension %q (expected .toml or .py)", ext)
	}
}

func buildAgentConfig(cmd *cli.Command) *config.AgentConfig {
	agentCfg := &config.AgentConfig{
		Endpoint:             cmd.GetString("endpoint"),
		SpaceID:              cmd.GetString("space-id"),
		UpdateAuthorizedKeys: cmd.GetBool("update-authorized-keys"),
		ServicePassword:      cmd.GetString("service-password"),
		VSCodeTunnel:         cmd.GetString("vscode-tunnel"),
		SyslogPort:           cmd.GetInt("syslog-port"),
		APIPort:              cmd.GetInt("api-port"),
		DisableTerminal:      cmd.GetBool("disable-terminal"),
		DisableSpaceIO:       cmd.GetBool("disable-space-io"),
		MethodsFile:          cmd.GetString("methods-file"),
		DNSResolver:          cmd.GetBool("dns-resolver"),
		Plugins:              cmd.GetStringSlice("plugin"),
		PluginDirs:           cmd.GetStringSlice("plugin-dir"),
		Port: config.PortConfig{
			CodeServer: cmd.GetInt("code-server-port"),
			VNCHttp:    cmd.GetInt("vnc-http-port"),
			SSH:        cmd.GetInt("ssh-port"),
			TCPPorts:   cmd.GetStringSlice("tcp-port"),
			HTTPPorts:  cmd.GetStringSlice("http-port"),
			HTTPSPorts: cmd.GetStringSlice("https-port"),
		},
		TLS: config.TLSConfig{
			CertFile:   cmd.GetString("cert-file"),
			KeyFile:    cmd.GetString("key-file"),
			UseTLS:     cmd.GetBool("use-tls"),
			SkipVerify: cmd.GetBool("tls-skip-verify"),
		},
		RegistrationKey:       cmd.GetString("registration-key"),
		ServerCertFingerprint: cmd.GetString("server-cert-fingerprint"),
	}
	config.SetAgentConfig(agentCfg)

	return agentCfg
}

var AgentCmd = &cli.Command{
	Name:        "agent",
	Usage:       "Knot agent",
	Description: `Knot agent commands.`,
	Commands: []*cli.Command{
		agentServerCmd,
		agentWaitCmd,
		space.SpaceNoteCmd,
		space.SpaceSetFieldCmd,
		space.SpaceGetFieldCmd,
		space.SpaceShutdownCmd,
		space.SpaceRestartCmd,
	},
}
