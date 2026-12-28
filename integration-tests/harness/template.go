package harness

import (
	"context"
	"fmt"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/database/model"
)

// TemplateOptions customises the docker job spec generated for test templates.
type TemplateOptions struct {
	// ExtraEnv entries are appended as KEY=VALUE strings.
	ExtraEnv []string
	// Port, if > 0, declares a named http port on the template.
	PortName string
	Port     uint16
	// Image, when set, overrides the container image for the template
	// (fully qualified reference). Defaults to the harness base image.
	Image string
	// ContainerName, when set, is used in place of <user>-<space>.
	ContainerName string

	// Volumes is the volume definition YAML attached to the template.
	Volumes string
	// Mounts are the container's volume mounts, as name:/path.
	Mounts []string
	// AllowMigration enables failed-node migration for the template
	// (AllowNodeMigration + HealthCheckAutoRestart).
	AllowMigration bool
	// AllowMove only lets a stopped space be moved to another node.
	AllowMove bool
	// Jobs declares space jobs on the template; spaces created from it
	// inherit them.
	Jobs []model.SpaceJob
	// DisableFileStorage and DisableUserSecrets switch those features off
	// for spaces created from the template.
	DisableFileStorage bool
	DisableUserSecrets bool
	// Restricted gives the spec a restrictions block, allowing Allow
	// (host:port entries) through knot's egress proxy, letting the space
	// update UpdateCustomFields and, with Events, raise events.
	Restricted         bool
	Allow              []string
	UpdateCustomFields []string
	Events             bool
	// CustomFields are added to the template's "env" field.
	CustomFields []apiclient.CustomFieldDef
	// PortForwards are the template's port forwards.
	PortForwards []model.PortForwardEntry
}

// imageRef resolves the template image: an explicit override or the harness
// base image.
func (o TemplateOptions) imageRef(cfg *Config) string {
	if o.Image != "" {
		return o.Image
	}
	return cfg.ImageRef()
}

// TemplateJobYAML renders the docker container spec for a knot-ubuntu space.
// The knot env block mirrors what the spec wizard injects so the in-container
// entrypoint can fetch the agent from the server under test. ContainerMarker
// has PruneTestContainers remove the space's container if it is left behind.
func TemplateJobYAML(cfg *Config, opts TemplateOptions) string {
	job := fmt.Sprintf(`image: %s
environment:
  - KNOT_SERVER=${{ .server.url }}
  - KNOT_AGENT_ENDPOINT=${{ .server.agent_endpoint }}
  - KNOT_SPACEID=${{ .space.id }}
  - KNOT_USER=${{ .user.username }}
  - KNOT_LOGLEVEL=info
  - KNOT_USE_TLS=false
  - TZ=${{ .user.timezone }}
  - %s
`, opts.imageRef(cfg), ContainerMarker)

	for _, e := range opts.ExtraEnv {
		job += "  - " + e + "\n"
	}

	if opts.Port > 0 {
		// host port 0 = docker assigns an ephemeral port, avoiding
		// collisions when several spaces use the same template.
		job += fmt.Sprintf("ports:\n  - 0:%d\n", opts.Port)
	}
	if opts.ContainerName != "" {
		job += "container_name: " + opts.ContainerName + "\n"
	}
	if len(opts.Mounts) > 0 {
		job += "volumes:\n"
		for _, m := range opts.Mounts {
			job += "  - " + m + "\n"
		}
	}
	if opts.Restricted {
		job += "restrictions:"
		if len(opts.Allow) == 0 && len(opts.UpdateCustomFields) == 0 && !opts.Events {
			job += " {}"
		}
		job += "\n"
		if len(opts.Allow) > 0 {
			job += "  network:\n    allow:\n"
			for _, e := range opts.Allow {
				job += fmt.Sprintf("      - %q\n", e)
			}
		}
		if opts.Events {
			job += "  events: true\n"
		}
		if len(opts.UpdateCustomFields) > 0 {
			job += "  update_custom_fields:\n"
			for _, f := range opts.UpdateCustomFields {
				job += fmt.Sprintf("    - %q\n", f)
			}
		}
	}
	return job
}

// CreateTemplate creates an active docker-platform template.
func CreateTemplate(s *Server, client *apiclient.ApiClient, name string, opts TemplateOptions) (string, error) {
	ports := []model.TemplatePort{}
	if opts.Port > 0 {
		portName := opts.PortName
		if portName == "" {
			portName = "web"
		}
		ports = append(ports, model.TemplatePort{Name: portName, Port: opts.Port, Protocol: "http"})
	}

	req := &apiclient.TemplateCreateRequest{
		Name:  name,
		Job:   TemplateJobYAML(s.Config, opts),
		Ports: ports,
		CustomFields: append([]apiclient.CustomFieldDef{
			{Name: "env", Description: "integration test custom field"},
		}, opts.CustomFields...),
		PortForwards:           opts.PortForwards,
		Volumes:                opts.Volumes,
		Description:            "integration test template",
		Platform:               "container",
		Active:                 true,
		WithTerminal:           true,
		WithSSH:                true,
		WithRunCommand:         true,
		ComputeUnits:           2,
		StorageUnits:           2,
		MaxUptime:              0,
		MaxUptimeUnit:          "disabled",
		HealthCheckType:        "none",
		AllowNodeMigration:     opts.AllowMigration || opts.AllowMove,
		HealthCheckAutoRestart: opts.AllowMigration,
		Jobs:                   opts.Jobs,
		DisableFileStorage:     opts.DisableFileStorage,
		DisableUserSecrets:     opts.DisableUserSecrets,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	id, code, err := client.CreateTemplate(ctx, req)
	if err != nil {
		return "", fmt.Errorf("create template %s: %w (status %d)\njob:\n%s", name, err, code, req.Job)
	}
	return id, nil
}
