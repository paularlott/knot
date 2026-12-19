package mcptools

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/specvalidate"
	"github.com/paularlott/knot/internal/specwizard"
	"gopkg.in/yaml.v3"
)

// createTemplateServer mocks the two calls create_template makes: the spec
// build, done with the real wizard builder, and the template create, whose
// body is captured.
func createTemplateServer(t *testing.T) (string, *capturedRequest, func()) {
	t.Helper()
	createHandler, createReq := capturingHandler(map[string]interface{}{"status": true, "template_id": "tpl-new"})
	server := mockAPIServer(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"POST /api/spec/build": func(w http.ResponseWriter, r *http.Request) {
			var req apiclient.SpecBuildRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			job, volumes, err := specwizard.Build(req.Platform, req.Spec, req.OriginalJob, req.OriginalVolumes)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			json.NewEncoder(w).Encode(apiclient.SpecBuildResponse{Job: job, Volumes: volumes})
		},
		"POST /api/templates": createHandler,
	})
	return server.URL, createReq, server.Close
}

// kvmNetwork decodes the network block of a KVM job; nil when it has none.
func kvmNetwork(t *testing.T, job string) map[string]string {
	t.Helper()
	var js struct {
		Network map[string]string `yaml:"network"`
	}
	if err := yaml.Unmarshal([]byte(job), &js); err != nil {
		t.Fatalf("job is not YAML: %v\n%s", err, job)
	}
	return js.Network
}

func TestCreateTemplateToolKvm(t *testing.T) {
	mustLoadTools(t)

	tests := []struct {
		name        string
		params      map[string]interface{}
		wantNetwork map[string]string
		wantInJob   []string
	}{
		{
			name: "nat by default",
			params: map[string]interface{}{
				"name": "vm", "platform": "kvm", "image": "ubuntu-26.04",
				"disk": "20G", "memory": "2G", "cpus": "2",
				"devices": []interface{}{"pci_0000_01_00_0"},
			},
			wantNetwork: map[string]string{"mode": "nat", "bridge": "default"},
			wantInJob:   []string{"disk: 20G", "pci_0000_01_00_0", "image: ubuntu-26.04"},
		},
		{
			name: "nat on a named libvirt network",
			params: map[string]interface{}{
				"name": "vm", "platform": "kvm", "image": "ubuntu-26.04",
				"kvm_network_mode": "nat", "kvm_bridge": "vms",
			},
			wantNetwork: map[string]string{"mode": "nat", "bridge": "vms"},
		},
		{
			name: "bridged",
			params: map[string]interface{}{
				"name": "vm", "platform": "kvm", "image": "https://example.com/img.qcow2",
				"kvm_network_mode": "bridged", "kvm_bridge": "br1",
				"kvm_network_cidr": "192.168.50.0/24", "kvm_ip_range_start": "192.168.50.100",
				"kvm_ip_range_end": "192.168.50.200", "kvm_gateway": "192.168.50.1",
			},
			wantNetwork: map[string]string{
				"mode": "bridged", "bridge": "br1", "cidr": "192.168.50.0/24",
				"ip_range_start": "192.168.50.100", "ip_range_end": "192.168.50.200", "gateway": "192.168.50.1",
			},
		},
		{
			name: "restricted has no network",
			params: map[string]interface{}{
				"name": "vm", "platform": "kvm", "image": "ubuntu-26.04",
				"allow": []interface{}{"github.com:443"},
			},
			wantNetwork: nil,
			wantInJob:   []string{"restrictions:", "github.com:443"},
		},
		{
			name: "restricted with host devices",
			params: map[string]interface{}{
				"name": "vm", "platform": "kvm", "image": "ubuntu-26.04", "restricted": true,
				"devices": []interface{}{"pci_0000_01_00_0", "usb_002_003"},
			},
			wantNetwork: nil,
			wantInJob:   []string{"restrictions:", "pci_0000_01_00_0", "usb_002_003"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url, createReq, closeServer := createTemplateServer(t)
			defer closeServer()

			response, err := runTool(t, "create_template", url, tt.params)
			if err != nil {
				t.Fatalf("RunToolScript failed: %v", err)
			}
			if !strings.Contains(response, "tpl-new") {
				t.Fatalf("response = %s, want the new template ID", response)
			}
			if createReq.Body["platform"] != "kvm" {
				t.Fatalf("platform = %v, want kvm", createReq.Body["platform"])
			}
			job, _ := createReq.Body["job"].(string)

			got := kvmNetwork(t, job)
			if len(got) != len(tt.wantNetwork) {
				t.Fatalf("network = %v, want %v\n%s", got, tt.wantNetwork, job)
			}
			for k, v := range tt.wantNetwork {
				if got[k] != v {
					t.Errorf("network[%s] = %q, want %q\n%s", k, got[k], v, job)
				}
			}
			for _, want := range tt.wantInJob {
				if !strings.Contains(job, want) {
					t.Errorf("job lacks %q:\n%s", want, job)
				}
			}
			if issues := specvalidate.ValidateTemplateSpec("kvm", job, ""); len(issues) > 0 {
				t.Errorf("job does not validate: %v\n%s", issues, job)
			}
		})
	}
}

func TestCreateTemplateToolOtherPlatforms(t *testing.T) {
	mustLoadTools(t)

	for _, platform := range []string{"nomad", "container", "docker", "podman", "apple", "manual"} {
		t.Run(platform, func(t *testing.T) {
			url, createReq, closeServer := createTemplateServer(t)
			defer closeServer()

			params := map[string]interface{}{"name": "t", "platform": platform, "memory": "1G", "cpus": "1"}
			if platform != "manual" {
				params["image"] = "nginx:latest"
				params["command"] = []interface{}{"nginx", "-g", "daemon off;"}
			}
			response, err := runTool(t, "create_template", url, params)
			if err != nil {
				t.Fatalf("RunToolScript failed: %v", err)
			}
			if !strings.Contains(response, "tpl-new") {
				t.Fatalf("response = %s, want the new template ID", response)
			}
			if createReq.Body["platform"] != platform {
				t.Fatalf("platform = %v, want %s", createReq.Body["platform"], platform)
			}
			job, _ := createReq.Body["job"].(string)
			if platform == "manual" {
				if job != "" {
					t.Errorf("manual template has a job: %s", job)
				}
				return
			}
			if !strings.Contains(job, "nginx:latest") {
				t.Errorf("job lacks the image:\n%s", job)
			}
		})
	}
}

func TestCreateTemplateToolRefusals(t *testing.T) {
	mustLoadTools(t)

	tests := []struct {
		name    string
		params  map[string]interface{}
		wantErr string
	}{
		{
			name: "network params with restricted",
			params: map[string]interface{}{
				"name": "vm", "platform": "kvm", "image": "ubuntu-26.04", "restricted": true,
				"kvm_network_mode": "nat",
			},
			wantErr: "cannot be used with restricted",
		},
		{
			name: "bridge with restricted",
			params: map[string]interface{}{
				"name": "vm", "platform": "kvm", "image": "ubuntu-26.04",
				"allow": []interface{}{"github.com:443"}, "kvm_bridge": "br0",
			},
			wantErr: "cannot be used with restricted",
		},
		{
			name: "static addressing in nat mode",
			params: map[string]interface{}{
				"name": "vm", "platform": "kvm", "image": "ubuntu-26.04",
				"kvm_network_cidr": "192.168.50.0/24",
			},
			wantErr: "is for bridged mode",
		},
		{
			name: "bridged without a cidr",
			params: map[string]interface{}{
				"name": "vm", "platform": "kvm", "image": "ubuntu-26.04", "kvm_network_mode": "bridged",
			},
			wantErr: "needs kvm_network_cidr",
		},
		{
			name: "kvm params on another platform",
			params: map[string]interface{}{
				"name": "c", "platform": "docker", "image": "nginx", "disk": "20G",
			},
			wantErr: "kvm platform only",
		},
		{
			name: "command on kvm",
			params: map[string]interface{}{
				"name": "vm", "platform": "kvm", "image": "ubuntu-26.04", "command": []interface{}{"bash"},
			},
			wantErr: "has no command",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url, createReq, closeServer := createTemplateServer(t)
			defer closeServer()

			response, err := runTool(t, "create_template", url, tt.params)
			msg := response
			if err != nil {
				msg += err.Error()
			}
			if !strings.Contains(msg, tt.wantErr) {
				t.Errorf("result = %q, want an error containing %q", msg, tt.wantErr)
			}
			if createReq.Body != nil {
				t.Errorf("template was created: %v", createReq.Body)
			}
		})
	}
}
