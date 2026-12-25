package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/paularlott/knot/agent/cmd/agentcmd"
	command_mcp "github.com/paularlott/knot/agent/cmd/mcpserver"
	command_scriptling "github.com/paularlott/knot/agent/cmd/scriptlingserver"
	command_skills "github.com/paularlott/knot/agent/cmd/skills"
	command_tunnel "github.com/paularlott/knot/agent/cmd/tunnel"
	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/command"
	commands_admin "github.com/paularlott/knot/command/admin"
	"github.com/paularlott/knot/command/cmdutil"
	command_files "github.com/paularlott/knot/command/files"
	commands_forward "github.com/paularlott/knot/command/forward"
	command_method "github.com/paularlott/knot/command/method"
	command_pool "github.com/paularlott/knot/command/pool"
	commands_port "github.com/paularlott/knot/command/port"
	command_scripts "github.com/paularlott/knot/command/scripts"
	command_spaces "github.com/paularlott/knot/command/spaces"
	command_ssh_config "github.com/paularlott/knot/command/ssh-config"
	command_stack "github.com/paularlott/knot/command/stack"
	command_templates "github.com/paularlott/knot/command/templates"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/log"

	"github.com/paularlott/cli"
	cli_toml "github.com/paularlott/cli/toml"
	"github.com/paularlott/scriptling/extlibs/provision/become"
)

func main() {
	// Started through sudo as the root helper for an agent script's
	// become=True provisioning steps: serve it and exit, before anything else.
	become.ServeIfHelper()

	// Started in a container to empty a deleted space's folder.
	container.ServeIfEmptyingFolder()

	// A process spawned by scriptling as a plugin peer runs the plugin
	// server instead of the CLI or the desktop.
	if command_scriptling.ShouldAutoStart() {
		if err := command_scriptling.AutoStartCmd().Execute(context.Background()); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// Logger will be configured with proper level in PreRun
	log.Configure("info", "console", os.Stderr)

	var configFile = config.CONFIG_FILE

	cmd := &cli.Command{
		Name:  "knot",
		Usage: "knot simplifies the deployment of development environments",
		Description: `knot is a management tool for developer environments running within a Nomad cluster.

It offers both a user-friendly web interface and a command line interface to streamline the deployment process and simplify access.`,
		Version: build.Version,
		// Suggest close matches for a mistyped command.
		Suggestions: true,
		ConfigFile: cli_toml.NewConfigFile(&configFile, func() []string {
			paths := []string{"."}

			if home, err := os.UserHomeDir(); err == nil {
				paths = append(paths, home)
				// ~/.knot/knot.toml (the wizard's target) takes precedence
				// over ~/.config/knot/knot.toml, which `knot connect` uses
				// for client connection data.
				paths = append(paths, filepath.Join(home, "."+config.CONFIG_DIR))
				paths = append(paths, filepath.Join(home, ".config", config.CONFIG_DIR))
			}

			// /etc is not a meaningful location on Windows
			if runtime.GOOS != "windows" {
				paths = append(paths, filepath.Join("/etc", config.CONFIG_DIR))
			}

			return paths
		}),
		Flags: append([]cli.Flag{
			&cli.StringFlag{
				Name:        "config",
				Aliases:     []string{"c"},
				Usage:       "Name and path to the configuration file to use.",
				DefaultText: config.CONFIG_FILE + " in the current directory, $HOME/, $HOME/.config/" + config.CONFIG_DIR + "/ or $HOME/." + config.CONFIG_DIR + "/" + config.CONFIG_FILE,
				EnvVars:     []string{config.CONFIG_ENV_PREFIX + "_CONFIG"},
				AssignTo:    &configFile,
				Global:      true,
			},
			&cli.StringFlag{
				Name:         "log-level",
				Usage:        "Log level one of trace, debug, info, warn, error, fatal, panic.",
				ConfigPath:   []string{"log.level"},
				EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_LOGLEVEL"},
				DefaultValue: "info",
				Global:       true,
			},
			&cli.StringFlag{
				Name:         "log-output-url",
				Usage:        "HTTP URL to send log output to (e.g. http://localhost:9428/insert/jsonline).",
				ConfigPath:   []string{"log.output.url"},
				EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_LOG_OUTPUT_URL"},
				DefaultValue: "",
				Global:       true,
			},
			&cli.StringFlag{
				Name:         "log-output-format",
				Usage:        "Log output format: ndjson, loki, elasticsearch, or gelf.",
				ConfigPath:   []string{"log.output.format"},
				EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_LOG_OUTPUT_FORMAT"},
				DefaultValue: "ndjson",
				Global:       true,
			},
			&cli.StringFlag{
				Name:         "log-output-stream",
				Usage:        "Log stream name / identifier sent with each log record.",
				ConfigPath:   []string{"log.output.stream"},
				EnvVars:      []string{config.CONFIG_ENV_PREFIX + "_LOG_OUTPUT_STREAM"},
				DefaultValue: "knot",
				Global:       true,
			},
			&cli.StringFlag{
				Name:       "log-output-username",
				Usage:      "Optional username for HTTP basic auth to the log output endpoint.",
				ConfigPath: []string{"log.output.username"},
				EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_LOG_OUTPUT_USERNAME"},
				Global:     true,
			},
			&cli.StringFlag{
				Name:       "log-output-password",
				Usage:      "Optional password for HTTP basic auth to the log output endpoint.",
				ConfigPath: []string{"log.output.password"},
				EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_LOG_OUTPUT_PASSWORD"},
				Global:     true,
			},
			&cli.StringFlag{
				Name:       "log-output-token",
				Usage:      "Optional bearer token sent as Authorization: Bearer to the log output endpoint. Takes precedence over basic auth.",
				ConfigPath: []string{"log.output.token"},
				EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_LOG_OUTPUT_TOKEN"},
				Global:     true,
			},
			&cli.StringSliceFlag{
				Name:       "nameservers",
				Usage:      "Nameservers to use for DNS resolution, maybe given multiple times.",
				ConfigPath: []string{"resolver.nameservers"},
				EnvVars:    []string{config.CONFIG_ENV_PREFIX + "_NAMESERVERS"},
				Global:     true,
			},
		}, command.ServerFlags()...),
		Commands: []*cli.Command{
			agentcmd.AgentCmd,
			command.ConnectCmd,
			command_mcp.McpCmd,
			command_method.MethodCmd,
			commands_forward.ForwardCmd,
			commands_port.PortCmd,
			command_pool.PoolCmd,
			command_scripts.ScriptsCmd,
			command_files.FilesCmd,
			command_skills.SkillsCmd,
			command_spaces.SpacesCmd,
			command_stack.StackCmd,
			command_ssh_config.SshConfigCmd,
			command_templates.TemplatesCmd,
			commands_admin.AdminCmd,
			command_tunnel.DesktopTunnelCmd,
			command.ServerCmd,
			command.PingCmd,
			command.ScaffoldCmd,
			command.GenkeyCmd,
			command.LegalCmd,
			cli.GenerateCompletionCommand(),
		},
		PreRun: func(ctx context.Context, cmd *cli.Command) (context.Context, error) {
			config.InitCommonConfig(cmd)
			return ctx, nil
		},
	}

	// Desktop mode: bare `knot` (no subcommand) runs the server with a system
	// tray icon. No-op in -tags server builds, where bare `knot` shows help.
	applyDesktopMode(cmd)

	err := cmd.Execute(context.Background())
	if err != nil {
		// stderr, not stdout: commands that emit structured output (e.g.
		// --json modes) must keep stdout parseable on failure paths too.
		fmt.Fprintln(os.Stderr, cmdutil.FormatError(err))
		var exitErr *cmdutil.ExitCodeError
		if errors.As(err, &exitErr) && exitErr.Code > 0 {
			os.Exit(exitErr.Code)
		}
		os.Exit(1)
	}

	os.Exit(0)
}
