package specvalidate

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/container/nomad"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
	"github.com/paularlott/knot/internal/syncproject"
	"github.com/paularlott/knot/internal/util"
	"gopkg.in/yaml.v3"
)

// Issue is a single validation problem. Line is the 1-based source line of the
// offending content when known (0 means the whole document / unknown).
type Issue struct {
	Field   string
	Message string
	Line    int
}

type NomadJobParser func(string) error

func ValidateTemplateSpec(platform, job, volumes string) []Issue {
	return ValidateTemplateSpecWithNomadParser(platform, job, volumes, defaultNomadJobParser)
}

func ValidateTemplateSpecWithNomadParser(platform, job, volumes string, parseNomadJob NomadJobParser) []Issue {
	switch platform {
	case model.PlatformManual:
		return nil
	case model.PlatformDocker, model.PlatformPodman, model.PlatformApple, model.PlatformContainer:
		issues := validateLocalContainerJob(job)
		issues = append(issues, restrictedVolumeIssuesIn(platform, job)...)
		issues = append(issues, validateLocalVolumeDefinitions(platform, "volumes", volumes, false)...)
		return issues
	case model.PlatformNomad:
		issues := validateNomadJob(job, parseNomadJob)
		issues = append(issues, validateNomadVolumes("volumes", volumes, false)...)
		return issues
	case model.PlatformKvm:
		issues := validateKvmJob(job)
		issues = append(issues, validateKvmVolumes("volumes", volumes)...)
		return issues
	default:
		return []Issue{{Field: "platform", Message: "unsupported platform"}}
	}
}

func ValidateVolumeSpec(platform, definition string) []Issue {
	switch platform {
	case model.PlatformDocker, model.PlatformPodman, model.PlatformApple, model.PlatformContainer:
		return validateLocalVolumeDefinitions(platform, "definition", definition, true)
	case model.PlatformNomad:
		return validateNomadVolumes("definition", definition, true)
	default:
		return []Issue{{Field: "platform", Message: "unsupported platform"}}
	}
}

func defaultNomadJobParser(job string) error {
	client, err := nomad.NewClient()
	if err != nil {
		return err
	}

	_, err = client.ParseJobHCL(job)
	return err
}

func validateNomadJob(job string, parseNomadJob NomadJobParser) []Issue {
	if strings.TrimSpace(job) == "" {
		return []Issue{{Field: "job", Message: "job is required"}}
	}

	if parseNomadJob == nil {
		return []Issue{{Field: "job", Message: "no Nomad validator is configured"}}
	}
	if issues := ValidateRestrictions(model.PlatformNomad, job); len(issues) > 0 {
		return issues
	}

	// Resolve template variables before sending to Nomad, so ${{ .user.username }}
	// (or {% .user.username %}) etc. become placeholder values.
	// If resolution panics or fails (e.g. config not initialised), fall back to raw job.
	resolved := job
	func() {
		defer func() { recover() }()
		if r, err := model.ResolveVariables(job, &model.Template{}, nil, nil, nil); err == nil {
			resolved = r
		}
	}()

	if err := parseNomadJob(resolved); err != nil {
		return []Issue{{Field: "job", Line: lineFromError(err), Message: cleanYAMLError(err.Error())}}
	}

	return nil
}

// validateLocalContainerJob validates a local container (docker/podman/apple)
// spec by walking the decoded YAML node tree so every issue can carry the line
// of the offending content.
func validateLocalContainerJob(job string) []Issue {
	if strings.TrimSpace(job) == "" {
		return []Issue{{Field: "job", Message: "container specification is required"}}
	}

	var root yaml.Node
	if err := yaml.Unmarshal([]byte(job), &root); err != nil {
		return []Issue{{Field: "job", Line: lineFromError(err), Message: cleanYAMLError(err.Error())}}
	}
	mapping := docMapping(&root)
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		line := 1
		if mapping != nil {
			line = mapping.Line
		}
		return []Issue{{Field: "job", Line: line, Message: "container specification must be a YAML mapping"}}
	}

	var issues []Issue
	hasImage := false

	for i := 0; i+1 < len(mapping.Content); i += 2 {
		keyNode, valNode := mapping.Content[i], mapping.Content[i+1]
		switch keyNode.Value {
		case "image":
			hasImage = true
			if strings.TrimSpace(scalarValue(valNode)) == "" {
				issues = append(issues, Issue{Field: "job", Line: valNode.Line, Message: "image must be set"})
			}
		case egress.BlockName:
			// Template expressions are checked at start, as on save.
			issues = append(issues, checkRestrictions(valNode, true)...)
		case "ports":
			issues = append(issues, validateStringList(valNode, "ports", validatePortMapping)...)
		case "volumes":
			issues = append(issues, validateStringList(valNode, "volumes", validateVolumeBind)...)
		case "devices":
			issues = append(issues, validateStringList(valNode, "devices", func(v string) error {
				return validateHostContainerPair(v, "device")
			})...)
		case "environment":
			issues = append(issues, validateStringList(valNode, "environment", validateEnvEntry)...)
		case "add_host":
			issues = append(issues, validateStringList(valNode, "add_host", validateAddHostEntry)...)
		case "dns":
			issues = append(issues, validateStringList(valNode, "dns", func(v string) error {
				return validateIPEntry(v, "dns")
			})...)
		case "dns_search":
			issues = append(issues, validateStringList(valNode, "dns_search", func(v string) error {
				if strings.TrimSpace(v) == "" {
					return fmt.Errorf("dns_search entry is empty")
				}
				return nil
			})...)
		case "cap_add":
			issues = append(issues, validateStringList(valNode, "cap_add", validateCapability)...)
		case "cap_drop":
			issues = append(issues, validateStringList(valNode, "cap_drop", validateCapability)...)
		case "memory":
			if v := strings.TrimSpace(scalarValue(valNode)); v != "" {
				if _, err := util.ConvertToBytes(v); err != nil {
					issues = append(issues, Issue{Field: "job", Line: valNode.Line, Message: fmt.Sprintf("invalid memory value %q (expected e.g. 512M, 4G)", v)})
				}
			}
		case "cpus":
			if v := strings.TrimSpace(scalarValue(valNode)); v != "" {
				if cpus, err := strconv.ParseFloat(v, 64); err != nil || cpus <= 0 {
					issues = append(issues, Issue{Field: "job", Line: valNode.Line, Message: fmt.Sprintf("invalid cpu value %q (expected a positive number, e.g. 1.5)", v)})
				}
			}
		case "command":
			if valNode.Kind != yaml.SequenceNode {
				issues = append(issues, Issue{Field: "job", Line: valNode.Line, Message: "command must be a list"})
			}
		case "privileged":
			if scalarValue(valNode) != "" {
				if _, err := strconv.ParseBool(scalarValue(valNode)); err != nil {
					issues = append(issues, Issue{Field: "job", Line: valNode.Line, Message: "privileged must be true or false"})
				}
			}
		case "container_name", "hostname", "network", "shell", "auth":
			// accepted, not validated
		default:
			issues = append(issues, Issue{Field: "job", Line: keyNode.Line, Message: fmt.Sprintf("unknown field %q", keyNode.Value)})
		}
	}

	if !hasImage {
		issues = append(issues, Issue{Field: "job", Line: mapping.Line, Message: "image must be set"})
	}
	issues = append(issues, containerRestrictionConflicts(mapping)...)

	return issues
}

// ValidateRestrictions checks only what a template's restrictions block
// decides, for template saves: a platform that can't be restricted must not
// have the block, and on one that can, the block must be well formed and the
// spec must not have the keys a restricted space can't use. A spec without
// the block, or whose YAML can't be read before its template variables are
// resolved, has no issues here, and values in the block written as template
// expressions are left to the start of a space, which checks the resolved
// block; ValidateTemplateSpec reports the rest.
func ValidateRestrictions(platform, job string) []Issue {
	if !egress.SpecRestricted(job) {
		return nil
	}
	if !egress.PlatformSupportsNetRestriction(platform) {
		name := fmt.Sprintf("platform %q", platform)
		switch platform {
		case model.PlatformNomad:
			name = "Nomad"
		case model.PlatformManual:
			name = "manual templates"
		}
		return []Issue{{Field: "job", Message: fmt.Sprintf("restrictions are not supported on %s", name)}}
	}

	var root yaml.Node
	if err := yaml.Unmarshal([]byte(job), &root); err != nil {
		return nil
	}
	mapping := docMapping(&root)
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	block := restrictionsBlock(mapping)
	if block == nil {
		return nil
	}

	issues := checkRestrictions(block, true)
	if platform == model.PlatformKvm {
		return append(issues, kvmRestrictionConflicts(mapping)...)
	}
	issues = append(issues, containerRestrictionConflicts(mapping)...)
	return append(issues, restrictedVolumeIssues(platform, mapping)...)
}

// RestrictedFixedMessage refuses a save that would turn an existing template
// restricted or ordinary.
const RestrictedFixedMessage = "a template's restricted setting is fixed when it is created: to change it, create a new template"

// RestrictedChanged reports whether saving job over a template whose spec
// is existingJob would add or remove the restrictions block: a template is
// restricted or ordinary from its creation, and only the block's contents
// may change. Both specs are read as ValidateRestrictions reads them
// (egress.SpecRestricted, a top-level restrictions key at the start of a
// line), so a spec whose YAML can't be read is restricted when it has that
// line.
func RestrictedChanged(existingJob, job string) bool {
	return egress.SpecRestricted(existingJob) != egress.SpecRestricted(job)
}

// ValidateKvmDevices checks only the devices entries of a KVM spec, for
// template saves: forms virt-install's --hostdev can never resolve are
// refused, as the validate endpoint reports them. Other platforms, a spec
// whose YAML can't be read before its template variables are resolved, and
// entries written as template expressions (${{ ... }}) have no issues here;
// ValidateTemplateSpec reports the rest.
func ValidateKvmDevices(platform, job string) []Issue {
	if platform != model.PlatformKvm {
		return nil
	}
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(job), &root); err != nil {
		return nil
	}
	mapping := docMapping(&root)
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value != "devices" {
			continue
		}
		node := mapping.Content[i+1]
		if node.Kind == yaml.ScalarNode && strings.Contains(node.Value, "${{") {
			return nil
		}
		return validateStringList(node, "devices", func(v string) error {
			if strings.Contains(v, "${{") {
				return nil
			}
			return validateKvmDevice(v)
		})
	}
	return nil
}

// restrictionsBlock returns the value of a spec's top-level restrictions
// key, nil when it has none.
func restrictionsBlock(mapping *yaml.Node) *yaml.Node {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == egress.BlockName {
			return mapping.Content[i+1]
		}
	}
	return nil
}

// containerRestrictionConflicts reports the keys of a restricted container
// spec that a restricted space can't have: it has no network.
func containerRestrictionConflicts(mapping *yaml.Node) []Issue {
	if restrictionsBlock(mapping) == nil {
		return nil
	}
	conflicts := map[string]int{} // keys with a value, by line
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if notEmpty(mapping.Content[i+1]) {
			conflicts[mapping.Content[i].Value] = mapping.Content[i].Line
		}
	}
	var issues []Issue
	for _, key := range []string{"network", "ports", "dns", "add_host"} {
		if line, ok := conflicts[key]; ok {
			issues = append(issues, Issue{Field: "job", Line: line, Message: fmt.Sprintf("%s cannot be used in a restricted space, which has no network", key)})
		}
	}
	return issues
}

// restrictedVolumeIssuesIn is restrictedVolumeIssues for a spec not yet
// read; a spec whose YAML can't be read has none (validateLocalContainerJob
// reports it).
func restrictedVolumeIssuesIn(platform, job string) []Issue {
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(job), &root); err != nil {
		return nil
	}
	mapping := docMapping(&root)
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	return restrictedVolumeIssues(platform, mapping)
}

// restrictedVolumeIssues reports the volumes of a restricted container spec
// that its space's start would refuse (container.RestrictedVolumeRefusal):
// over the agent binary, its socket or its resolv.conf, by the rules of the
// platform, both runtimes' for the generic container platform. Entries
// written as template expressions are left to the start, which checks the
// resolved spec.
func restrictedVolumeIssues(platform string, mapping *yaml.Node) []Issue {
	if restrictionsBlock(mapping) == nil {
		return nil
	}
	var issues []Issue
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value != "volumes" {
			continue
		}
		list := mapping.Content[i+1]
		if list.Kind != yaml.SequenceNode {
			continue
		}
		for _, item := range list.Content {
			if item.Kind != yaml.ScalarNode || strings.Contains(item.Value, "${{") || strings.TrimSpace(item.Value) == "" {
				continue
			}
			if reason := container.RestrictedVolumeRefusal(platform, strings.TrimSpace(item.Value)); reason != "" {
				issues = append(issues, Issue{Field: "job", Line: item.Line, Message: reason})
			}
		}
	}
	return issues
}

// kvmRestrictionConflicts reports the keys of a restricted KVM spec that a
// restricted virtual machine can't have: it has no network device. Host
// devices are the template author's to pass through.
func kvmRestrictionConflicts(mapping *yaml.Node) []Issue {
	if restrictionsBlock(mapping) == nil {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if keyNode := mapping.Content[i]; keyNode.Value == "network" {
			return []Issue{{Field: "job", Line: keyNode.Line, Message: "network cannot be used in a restricted virtual machine, which has no network device"}}
		}
	}
	return nil
}

// notEmpty reports whether a spec value says anything: not null, an empty
// string or an empty list.
func notEmpty(node *yaml.Node) bool {
	switch node.Kind {
	case yaml.SequenceNode, yaml.MappingNode:
		return len(node.Content) > 0
	case yaml.ScalarNode:
		return node.Tag != "!!null" && strings.TrimSpace(node.Value) != ""
	}
	return true
}

// checkRestrictions checks a restrictions block: an optional network entry
// with an allow list of host:port entries, optional user_secrets, ssh_key
// and events booleans, and an optional update_custom_fields list of field
// names. With allowTemplated set, a value written as a template expression
// (${{ ... }}) is left to the start of a space, which checks the block after
// the space's variables and custom fields are resolved into it.
func checkRestrictions(node *yaml.Node, allowTemplated bool) []Issue {
	skip := func(n *yaml.Node) bool {
		return allowTemplated && n.Kind == yaml.ScalarNode && strings.Contains(n.Value, "${{")
	}
	list := func(n *yaml.Node, field string, validate func(string) error) []Issue {
		if skip(n) {
			return nil
		}
		return validateStringList(n, field, func(s string) error {
			if allowTemplated && strings.Contains(s, "${{") {
				return nil
			}
			return validate(s)
		})
	}

	if node.Tag == "!!null" || skip(node) {
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return []Issue{{Field: "job", Line: node.Line, Message: "restrictions must be a mapping"}}
	}
	var issues []Issue
	for i := 0; i+1 < len(node.Content); i += 2 {
		k, v := node.Content[i], node.Content[i+1]
		switch k.Value {
		case "network":
			if v.Tag == "!!null" || skip(v) {
				continue
			}
			if v.Kind != yaml.MappingNode {
				issues = append(issues, Issue{Field: "job", Line: v.Line, Message: "restrictions network must be a mapping"})
				continue
			}
			for j := 0; j+1 < len(v.Content); j += 2 {
				nk, nv := v.Content[j], v.Content[j+1]
				if nk.Value != "allow" {
					issues = append(issues, Issue{Field: "job", Line: nk.Line, Message: fmt.Sprintf("unknown restrictions network field %q", nk.Value)})
					continue
				}
				issues = append(issues, list(nv, "allow", func(s string) error {
					_, err := egress.ParseEntry(s)
					return err
				})...)
			}
		case "user_secrets", "ssh_key", "events":
			if skip(v) {
				continue
			}
			if v.Kind != yaml.ScalarNode || v.Tag != "!!bool" {
				issues = append(issues, Issue{Field: "job", Line: v.Line, Message: fmt.Sprintf("restrictions %s must be true or false", k.Value)})
			}
		case "update_custom_fields":
			issues = append(issues, list(v, "update_custom_fields", func(s string) error {
				if strings.TrimSpace(s) == "" {
					return fmt.Errorf("update_custom_fields entry is empty")
				}
				return nil
			})...)
		default:
			issues = append(issues, Issue{Field: "job", Line: k.Line, Message: fmt.Sprintf("unknown restrictions field %q", k.Value)})
		}
	}
	return issues
}

// validateKvmJob validates a KVM virtual machine spec by walking the decoded
// YAML node tree so every issue can carry the line of the offending content.
func validateKvmJob(job string) []Issue {
	if strings.TrimSpace(job) == "" {
		return []Issue{{Field: "job", Message: "virtual machine specification is required"}}
	}

	var root yaml.Node
	if err := yaml.Unmarshal([]byte(job), &root); err != nil {
		return []Issue{{Field: "job", Line: lineFromError(err), Message: cleanYAMLError(err.Error())}}
	}
	mapping := docMapping(&root)
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		line := 1
		if mapping != nil {
			line = mapping.Line
		}
		return []Issue{{Field: "job", Line: line, Message: "virtual machine specification must be a YAML mapping"}}
	}

	var issues []Issue
	hasImage := false
	hasNetwork := false
	restricted := false

	for i := 0; i+1 < len(mapping.Content); i += 2 {
		keyNode, valNode := mapping.Content[i], mapping.Content[i+1]
		switch keyNode.Value {
		case "image":
			hasImage = true
			if strings.TrimSpace(scalarValue(valNode)) == "" {
				issues = append(issues, Issue{Field: "job", Line: valNode.Line, Message: "image must be set"})
			}
		case "environment":
			issues = append(issues, validateStringList(valNode, "environment", validateEnvEntry)...)
		case "memory":
			if v := strings.TrimSpace(scalarValue(valNode)); v != "" {
				if _, err := util.ConvertToBytes(v); err != nil {
					issues = append(issues, Issue{Field: "job", Line: valNode.Line, Message: fmt.Sprintf("invalid memory value %q (expected e.g. 512M, 4G)", v)})
				}
			}
		case "cpus":
			if v := strings.TrimSpace(scalarValue(valNode)); v != "" {
				if cpus, err := strconv.ParseFloat(v, 64); err != nil || cpus <= 0 {
					issues = append(issues, Issue{Field: "job", Line: valNode.Line, Message: fmt.Sprintf("invalid cpus value %q (expected a positive number, e.g. 2)", v)})
				}
			}
		case "disk":
			if v := strings.TrimSpace(scalarValue(valNode)); v != "" {
				if _, err := util.ConvertToBytes(v); err != nil {
					issues = append(issues, Issue{Field: "job", Line: valNode.Line, Message: fmt.Sprintf("invalid disk value %q (expected e.g. 20G)", v)})
				}
			}
		case "network":
			issues = append(issues, validateKvmNetwork(valNode)...)
			hasNetwork = true
		case "devices":
			issues = append(issues, validateStringList(valNode, "devices", validateKvmDevice)...)
		case egress.BlockName:
			restricted = true
			// Template expressions are checked at start, as on save.
			issues = append(issues, checkRestrictions(valNode, true)...)
		case "name", "hostname":
			// accepted, not validated
		default:
			issues = append(issues, Issue{Field: "job", Line: keyNode.Line, Message: fmt.Sprintf("unknown field %q", keyNode.Value)})
		}
	}

	if !hasImage {
		issues = append(issues, Issue{Field: "job", Line: mapping.Line, Message: "image must be set"})
	}
	switch {
	case restricted:
		issues = append(issues, kvmRestrictionConflicts(mapping)...)
	case !hasNetwork:
		issues = append(issues, Issue{Field: "job", Line: mapping.Line, Message: "network must be configured (mode, cidr, bridge, ip_range_start, ip_range_end)"})
	}

	return issues
}

// validateKvmNetwork checks the spec's `network:` block: the mapping shape
// plus the CIDR/range/gateway consistency reused from the model layer. Values
// must be literal — template variables are rejected as invalid addresses.
func validateKvmNetwork(node *yaml.Node) []Issue {
	line := node.Line
	if node.Kind != yaml.MappingNode {
		if node.Kind == yaml.ScalarNode && node.Value == "" {
			return []Issue{{Field: "job", Line: line, Message: "network must be a mapping (cidr, bridge, ip_range_start, ip_range_end)"}}
		}
		return []Issue{{Field: "job", Line: line, Message: "network must be a mapping (cidr, bridge, ip_range_start, ip_range_end)"}}
	}

	var block struct {
		Mode         string `yaml:"mode"`
		Cidr         string `yaml:"cidr"`
		Bridge       string `yaml:"bridge"`
		IPRangeStart string `yaml:"ip_range_start"`
		IPRangeEnd   string `yaml:"ip_range_end"`
		Gateway      string `yaml:"gateway"`
	}
	if err := node.Decode(&block); err != nil {
		return []Issue{{Field: "job", Line: line, Message: "network block parse failed: " + cleanYAMLError(err.Error())}}
	}

	// Known sub-keys only, so typos surface instead of being dropped.
	known := map[string]bool{"mode": true, "cidr": true, "bridge": true, "ip_range_start": true, "ip_range_end": true, "gateway": true}
	var issues []Issue
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i]
		if key.Kind == yaml.ScalarNode && !known[key.Value] {
			issues = append(issues, Issue{Field: "job", Line: key.Line, Message: fmt.Sprintf("unknown network field %q", key.Value)})
		}
	}

	if mode := strings.TrimSpace(block.Mode); mode != "" && mode != model.KvmNetworkModeNat && mode != model.KvmNetworkModeBridged {
		return append(issues, Issue{Field: "job", Line: line, Message: fmt.Sprintf("invalid network mode %q (expected nat or bridged)", block.Mode)})
	}

	if strings.TrimSpace(block.Mode) == model.KvmNetworkModeNat {
		// NAT mode: the VM DHCPs from the libvirt network — static
		// addressing fields must not be set.
		for _, pair := range []struct{ key, value string }{
			{"cidr", block.Cidr},
			{"ip_range_start", block.IPRangeStart},
			{"ip_range_end", block.IPRangeEnd},
			{"gateway", block.Gateway},
		} {
			if strings.TrimSpace(pair.value) != "" {
				issues = append(issues, Issue{Field: "job", Line: line, Message: fmt.Sprintf("network field %q must not be set in nat mode — the VM gets its address from the libvirt network", pair.key)})
			}
		}
		return issues
	}

	stub := &model.Template{
		Platform:        model.PlatformKvm,
		KvmNetworkCidr:  block.Cidr,
		KvmIPRangeStart: block.IPRangeStart,
		KvmIPRangeEnd:   block.IPRangeEnd,
		KvmGateway:      block.Gateway,
	}
	if _, err := model.ParseKvmNetwork(stub); err != nil {
		issues = append(issues, Issue{Field: "job", Line: line, Message: err.Error()})
	}

	return issues
}

// validateKvmDevice checks a host device passthrough entry in the forms
// virt-install's --hostdev resolves: a libvirt node device name as listed by
// `virsh nodedev-list` (pci_0000_01_00_0, usb_1_1), a USB bus.device pair
// (1.2 or 001.002) or a vendor:product hex pair (0x8086:0x1234). virt-install
// answers "Unknown hostdev address string format" for usb_002_003, which is
// neither a node device name nor bus.device, so that shape is refused.
func validateKvmDevice(v string) error {
	v = strings.TrimSpace(v)
	if v == "" {
		return fmt.Errorf("device entry is empty")
	}

	lower := strings.ToLower(v)
	// Node device names are matched exactly, and libvirt names them in
	// lower case (pci_0000_00_1f_2, usb_1_1): USB_1_1 names no device.
	if (strings.HasPrefix(lower, "pci_") || strings.HasPrefix(lower, "usb_")) && v != lower {
		return fmt.Errorf("device %q must be written in lower case, as `virsh nodedev-list` lists it (e.g. %s)", v, lower)
	}
	switch {
	case strings.HasPrefix(lower, "pci_"):
		parts := strings.Split(strings.TrimPrefix(lower, "pci_"), "_")
		if len(parts) != 4 {
			return fmt.Errorf("device %q must be a PCI address like pci_0000_01_00_0", v)
		}
		for i, p := range parts {
			// domain/bus/device are 2-4 hex digits, function 1-2.
			min := 2
			if i == 3 {
				min = 1
			}
			if len(p) < min || len(p) > 4 {
				return fmt.Errorf("device %q must be a PCI address like pci_0000_01_00_0", v)
			}
			for _, r := range p {
				if !strings.ContainsRune("0123456789abcdef", r) {
					return fmt.Errorf("device %q must be a PCI address like pci_0000_01_00_0", v)
				}
			}
		}
		return nil
	case strings.HasPrefix(lower, "usb_"):
		// A libvirt USB node device name: usb_ and the sysfs name with
		// separators turned into underscores (usb_1_1, usb_1_1_1_0,
		// usb_usb1). sysfs numbers carry no leading zeros, so a padded
		// component (usb_002_003) is not a node device name.
		usbErr := fmt.Errorf("device %q is not a USB node device name: use the USB bus.device (e.g. 2.3 or 002.003), the node device name from `virsh nodedev-list --cap usb_device` (e.g. usb_1_1) or vendor:product (e.g. 0x8086:0x1234)", v)
		rest := strings.TrimPrefix(lower, "usb_")
		if rest == "" {
			return usbErr
		}
		for _, p := range strings.Split(rest, "_") {
			if p == "" {
				return usbErr
			}
			numeric := true
			for _, r := range p {
				switch {
				case r >= '0' && r <= '9':
				case r >= 'a' && r <= 'z':
					numeric = false
				default:
					return usbErr
				}
			}
			if numeric && len(p) > 1 && p[0] == '0' {
				return usbErr
			}
		}
		return nil
	}

	// A PCI address as lspci writes it (01:00.0, 0000:01:00.0) is not a
	// form --hostdev resolves: point to the node device name.
	if strings.Contains(lower, ":") && strings.Contains(lower, ".") && strings.Trim(lower, "0123456789abcdef:.") == "" {
		if name := pciNodeDeviceName(lower); name != "" {
			return fmt.Errorf("device %q looks like a PCI address: write it as the node device name `virsh nodedev-list --cap pci` lists (%s)", v, name)
		}
		return fmt.Errorf("device %q looks like a PCI address: write it as the node device name `virsh nodedev-list --cap pci` lists (e.g. pci_0000_01_00_0 for 0000:01:00.0)", v)
	}

	// USB bus.device, decimal, 1-3 digits each (1.2 or 001.002).
	if bus, dev, found := strings.Cut(lower, "."); found {
		decOk := func(s string) bool {
			if len(s) == 0 || len(s) > 3 {
				return false
			}
			for _, r := range s {
				if r < '0' || r > '9' {
					return false
				}
			}
			return true
		}
		if decOk(bus) && decOk(dev) {
			return nil
		}
		return fmt.Errorf("device %q must be a USB bus.device pair like 2.3 or 002.003", v)
	}

	// vendor:product hex pair, 0x prefix optional.
	vp := strings.TrimPrefix(lower, "0x")
	if left, right, found := strings.Cut(vp, ":"); found {
		if strings.HasPrefix(right, "0x") {
			right = strings.TrimPrefix(right, "0x")
		}
		hexOk := func(s string) bool {
			if len(s) == 0 || len(s) > 4 {
				return false
			}
			for _, r := range s {
				if !strings.ContainsRune("0123456789abcdef", r) {
					return false
				}
			}
			return true
		}
		if hexOk(left) && hexOk(right) {
			return nil
		}
	}

	return fmt.Errorf("device %q must be a PCI node device (pci_0000_01_00_0), a USB bus.device (2.3 or 002.003), a USB node device from `virsh nodedev-list --cap usb_device` (usb_1_1) or a vendor:product pair (0x8086:0x1234)", v)
}

// pciNodeDeviceName names the libvirt node device for a PCI address
// written lspci-style ([domain:]bus:device.function, e.g. 01:00.0 is
// pci_0000_01_00_0), or "" when addr is not one.
func pciNodeDeviceName(addr string) string {
	slot, fn, ok := strings.Cut(addr, ".")
	if !ok || len(fn) != 1 || fn[0] < '0' || fn[0] > '7' {
		return ""
	}
	parts := strings.Split(slot, ":")
	if len(parts) == 2 {
		parts = append([]string{"0000"}, parts...)
	}
	if len(parts) != 3 || len(parts[0]) != 4 || len(parts[1]) != 2 || len(parts[2]) != 2 {
		return ""
	}
	return "pci_" + strings.Join(parts, "_") + "_" + fn
}

// validateKvmVolumes rejects any volume definition: KVM spaces carry no
// managed volumes, the VM's disk is created with the job. A sync block,
// which the space's agent runs, is allowed.
func validateKvmVolumes(field, volumes string) []Issue {
	if strings.TrimSpace(volumes) == "" {
		return nil
	}
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(volumes), &root); err != nil {
		return []Issue{{Field: field, Line: lineFromError(err), Message: cleanYAMLError(err.Error())}}
	}
	if doc := docMapping(&root); doc != nil {
		for i := 0; i < len(doc.Content); i += 2 {
			if doc.Content[i].Value != "sync" {
				return []Issue{{Field: field, Line: doc.Content[i].Line, Message: "KVM templates cannot define volumes, only sync"}}
			}
		}
	}
	issues, _ := validateSyncBlock(field, volumes)
	return issues
}

// validateSyncBlock checks a template's sync block, the sync project its
// spaces' agents run, and reports whether there is one. Values made from
// variables (${{ }}) are checked once resolved, when the agent starts it.
func validateSyncBlock(field, volumes string) ([]Issue, bool) {
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(volumes), &root); err != nil {
		return nil, false
	}
	doc := docMapping(&root)
	if doc == nil {
		return nil, false
	}
	var node *yaml.Node
	for i := 0; i+1 < len(doc.Content); i += 2 {
		if doc.Content[i].Value == "sync" {
			node = doc.Content[i+1]
		}
	}
	if node == nil {
		return nil, false
	}
	if node.Kind != yaml.SequenceNode {
		return []Issue{{Field: field, Line: node.Line, Message: "sync must be a list of sync jobs"}}, true
	}
	if len(node.Content) == 0 {
		return []Issue{{Field: field, Line: node.Line, Message: "sync has no sync jobs"}}, true
	}
	var issues []Issue
	for _, item := range node.Content {
		raw, err := yaml.Marshal(item)
		if err != nil {
			continue
		}
		var job syncproject.Job
		if err := decodeYAMLStrict(string(raw), &job); err != nil {
			issues = append(issues, Issue{Field: field, Line: item.Line, Message: "sync: " + err.Error()})
			continue
		}
		if strings.Contains(string(raw), "${{") {
			// Checked when resolved.
			if strings.TrimSpace(job.Local) == "" || strings.TrimSpace(job.Remote) == "" {
				issues = append(issues, Issue{Field: field, Line: item.Line, Message: "sync: each job needs local and remote"})
			}
			continue
		}
		p := syncproject.Project{Name: syncproject.TemplateProject, Sync: []syncproject.Job{job}}
		if err := p.Validate(); err != nil {
			issues = append(issues, Issue{Field: field, Line: item.Line, Message: "sync: " + err.Error()})
		}
	}
	return issues, true
}

func validateLocalVolumeDefinitions(platform, field, volumes string, requireSingle bool) []Issue {
	if strings.TrimSpace(volumes) == "" {
		if requireSingle {
			return []Issue{{Field: field, Message: "volume definition is required"}}
		}
		return nil
	}

	var spec model.LocalStorageSpec
	if err := decodeYAMLStrict(volumes, &spec); err != nil {
		return []Issue{{Field: field, Line: lineFromError(err), Message: cleanYAMLError(err.Error())}}
	}

	syncIssues, hasSync := validateSyncBlock(field, volumes)
	if hasSync && !requireSingle {
		if spec.Volumes == nil && len(spec.Paths) == 0 {
			return syncIssues
		}
	}
	if spec.Volumes == nil && len(spec.Paths) == 0 {
		return []Issue{{Field: field, Message: "definition must contain a top-level volumes map or paths list"}}
	}
	if requireSingle && len(spec.Volumes) != 1 {
		return []Issue{{Field: field, Message: "volume definition must contain exactly 1 volume"}}
	}
	if requireSingle && len(spec.Paths) > 0 {
		return []Issue{{Field: field, Message: "volume definition cannot contain paths"}}
	}
	if len(spec.Volumes) == 0 && len(spec.Paths) == 0 {
		return []Issue{{Field: field, Message: "definition must contain at least 1 volume or path"}}
	}

	// A volume driver (driver, driver_opts), as for an NFS volume, is
	// Docker's and Podman's; Apple has none. A "container" template may run
	// on either, so it is checked when the volume is made.
	issues := syncIssues
	if requireSingle && hasSync {
		issues = append(issues, Issue{Field: field, Message: "a volume definition cannot contain sync: it belongs in a template's volumes"})
	}
	for name, v := range spec.Volumes {
		if !v.HasDriver() {
			continue
		}
		if platform == model.PlatformApple {
			issues = append(issues, Issue{Field: field, Message: fmt.Sprintf("volume %q: driver and driver_opts are only supported on Docker and Podman", name)})
			continue
		}
		if v.DriverOpts["type"] == "nfs" && v.DriverOpts["device"] == "" {
			issues = append(issues, Issue{Field: field, Message: fmt.Sprintf("volume %q: an nfs volume needs driver_opts device, the export, e.g. \":/\" or \":/mybucket\"", name)})
		}
	}
	return issues
}

func validateNomadVolumes(field, volumes string, requireSingle bool) []Issue {
	if strings.TrimSpace(volumes) == "" {
		if requireSingle {
			return []Issue{{Field: field, Message: "volume definition is required"}}
		}
		return nil
	}

	definitions, err := model.LoadVolumesFromYaml(volumes, nil, nil, nil, nil)
	if err != nil {
		return []Issue{{Field: field, Line: lineFromError(err), Message: cleanYAMLError(err.Error())}}
	}
	storage, err := model.LoadManagedPathsFromYaml(volumes, nil, nil, nil, nil)
	if err != nil {
		return []Issue{{Field: field, Line: lineFromError(err), Message: cleanYAMLError(err.Error())}}
	}

	if requireSingle && len(definitions.Volumes) != 1 {
		return []Issue{{Field: field, Message: "volume definition must contain exactly 1 volume"}}
	}
	if requireSingle && len(storage.Paths) > 0 {
		return []Issue{{Field: field, Message: "volume definition cannot contain paths"}}
	}
	syncIssues, hasSync := validateSyncBlock(field, volumes)
	if requireSingle && hasSync {
		return []Issue{{Field: field, Message: "a volume definition cannot contain sync: it belongs in a template's volumes"}}
	}
	if len(definitions.Volumes) == 0 && len(storage.Paths) == 0 && !hasSync {
		return []Issue{{Field: field, Message: "definition must contain at least 1 volume or path"}}
	}

	issues := syncIssues
	for _, volume := range definitions.Volumes {
		if strings.TrimSpace(volume.Name) == "" {
			issues = append(issues, Issue{Field: field, Message: "volume name must be set"})
		}
		if strings.TrimSpace(volume.PuluginId) == "" {
			issues = append(issues, Issue{Field: field, Message: fmt.Sprintf("volume %q must set plugin_id", volume.Name)})
		}
		if volume.Type != "csi" && volume.Type != "host" {
			issues = append(issues, Issue{Field: field, Message: fmt.Sprintf("volume %q has unsupported type %q (expected csi or host)", volume.Name, volume.Type)})
		}
	}

	return issues
}

func decodeYAMLStrict(data string, target interface{}) error {
	decoder := yaml.NewDecoder(strings.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("%s", cleanYAMLError(err.Error()))
	}
	return nil
}

// cleanYAMLError strips verbose yaml.v3 internals from error messages while
// preserving any leading "line N:" location information.
func cleanYAMLError(msg string) string {
	msg = strings.TrimPrefix(msg, "yaml: ")
	msg = strings.TrimPrefix(msg, "unmarshal errors:\n  ")

	// Simplify type mismatch errors, e.g.
	//   "line 2: cannot unmarshal !!str `paul-te...` into map[string]interface {}"
	// becomes "line 2: unexpected value type"
	if before, _, found := strings.Cut(msg, ": cannot unmarshal"); found {
		return before + ": unexpected value type"
	}

	return msg
}

// --- yaml.Node helpers ---

// docMapping returns the root mapping node of a decoded YAML document, or nil.
func docMapping(root *yaml.Node) *yaml.Node {
	if root == nil || root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return nil
	}
	return root.Content[0]
}

func scalarValue(n *yaml.Node) string {
	if n != nil && n.Kind == yaml.ScalarNode {
		return n.Value
	}
	return ""
}

// validateStringList validates each scalar item of a sequence node with the
// supplied function, attaching the item's line to any issue. Non-sequence nodes
// and non-scalar items produce structural issues with the relevant line.
func validateStringList(node *yaml.Node, field string, validate func(string) error) []Issue {
	if node == nil {
		return nil
	}
	if node.Kind == yaml.ScalarNode && node.Value == "" {
		return nil // null / omitted list
	}
	if node.Kind != yaml.SequenceNode {
		return []Issue{{Field: "job", Line: node.Line, Message: fmt.Sprintf("%s must be a list", field)}}
	}
	var issues []Issue
	for _, item := range node.Content {
		if item.Kind != yaml.ScalarNode {
			issues = append(issues, Issue{Field: "job", Line: item.Line, Message: fmt.Sprintf("%s entries must be strings", field)})
			continue
		}
		if err := validate(item.Value); err != nil {
			issues = append(issues, Issue{Field: "job", Line: item.Line, Message: err.Error()})
		}
	}
	return issues
}

// lineFromError extracts a leading "line N" location from an error message, e.g.
// "yaml: line 5: ..." -> 5. Returns 0 when no line is present.
func lineFromError(err error) int {
	if err == nil {
		return 0
	}
	s := err.Error()
	const marker = "line "
	idx := strings.Index(s, marker)
	if idx < 0 {
		return 0
	}
	rest := s[idx+len(marker):]
	var n int
	for _, c := range rest {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// --- field validators ---

func validatePortMapping(port string) error {
	parts := strings.Split(port, ":")
	if len(parts) != 2 {
		return fmt.Errorf("port %q must be in the format hostPort:containerPort[/protocol]", port)
	}

	if err := validatePortNumber(parts[0], "host"); err != nil {
		return fmt.Errorf("port %q: %w", port, err)
	}

	containerPort := parts[1]
	if strings.Contains(containerPort, "/") {
		subParts := strings.Split(containerPort, "/")
		if len(subParts) != 2 {
			return fmt.Errorf("port %q must be in the format hostPort:containerPort[/protocol]", port)
		}
		containerPort = subParts[0]
		protocol := strings.ToLower(subParts[1])
		if protocol != "tcp" && protocol != "udp" {
			return fmt.Errorf("port %q must use the tcp or udp protocol", port)
		}
	}

	if err := validatePortNumber(containerPort, "container"); err != nil {
		return fmt.Errorf("port %q: %w", port, err)
	}

	return nil
}

func validatePortNumber(value, side string) error {
	number, err := strconv.Atoi(value)
	if err != nil || number < 1 || number > 65535 {
		return fmt.Errorf("invalid %s port %q (expected 1-65535)", side, value)
	}
	return nil
}

func validateHostContainerPair(value, kind string) error {
	parts := strings.Split(value, ":")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return fmt.Errorf("%s %q must be in the format hostPath:containerPath", kind, value)
	}
	return nil
}

// volumeModes are the bind mount options accepted as the optional third field
// of a volume entry (hostPath:containerPath:ro). The runtimes pass the whole
// string through to Docker/Podman/container, all of which understand these.
var volumeModes = map[string]bool{
	"ro": true, "rw": true,
	"z": true, "Z": true,
	"nocopy": true,
}

// validateVolumeBind accepts hostPath:containerPath with an optional mount mode
// suffix, e.g. /etc/hosts:/etc/hosts:ro or data:/data:rw,z.
func validateVolumeBind(value string) error {
	parts := strings.Split(value, ":")
	if len(parts) < 2 || len(parts) > 3 ||
		strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return fmt.Errorf("volume %q must be in the format hostPath:containerPath[:mode]", value)
	}
	if len(parts) == 2 {
		return nil
	}
	mode := strings.TrimSpace(parts[2])
	if mode == "" {
		return fmt.Errorf("volume %q has an empty mount mode (expected e.g. ro)", value)
	}
	for _, flag := range strings.Split(mode, ",") {
		flag = strings.TrimSpace(flag)
		if !volumeModes[flag] {
			return fmt.Errorf("volume %q has an unknown mount mode %q (expected ro, rw, z, Z or nocopy)", value, flag)
		}
	}
	return nil
}

func validateEnvEntry(value string) error {
	if !strings.Contains(value, "=") {
		return fmt.Errorf("environment entry %q must be in the format KEY=value", value)
	}
	key := strings.SplitN(value, "=", 2)[0]
	if strings.TrimSpace(key) == "" {
		return fmt.Errorf("environment entry %q must set a variable name", value)
	}
	return nil
}

func validateAddHostEntry(value string) error {
	parts := strings.Split(value, ":")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
		return fmt.Errorf("add_host entry %q must be in the format hostname:ip", value)
	}
	if net.ParseIP(parts[1]) == nil {
		return fmt.Errorf("add_host entry %q must use a valid IP address", value)
	}
	return nil
}

func validateIPEntry(value, field string) error {
	if net.ParseIP(value) == nil {
		return fmt.Errorf("%s entry %q must be a valid IP address", field, value)
	}
	return nil
}

// validateCapability checks a Linux capability name, e.g. CAP_NET_ADMIN.
func validateCapability(v string) error {
	v = strings.TrimSpace(v)
	if v == "" {
		return fmt.Errorf("capability is empty")
	}
	if !strings.HasPrefix(v, "CAP_") {
		return fmt.Errorf("capability %q must start with CAP_ (e.g. CAP_NET_ADMIN)", v)
	}
	name := v[len("CAP_"):]
	if name == "" {
		return fmt.Errorf("capability %q is missing the name after CAP_", v)
	}
	for _, r := range name {
		if !((r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_') {
			return fmt.Errorf("capability %q must be uppercase letters, digits and underscores after CAP_", v)
		}
	}
	return nil
}
