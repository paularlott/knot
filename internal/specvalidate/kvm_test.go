package specvalidate

import (
	"strings"
	"testing"
)

func TestValidateKvmJob(t *testing.T) {
	issues := ValidateTemplateSpec("kvm", `
image: https://cloud.example.com/base.qcow2
cpus: 2
memory: 4G
disk: 20G
network:
  cidr: 192.168.50.0/24
  bridge: br0
  ip_range_start: 192.168.50.10
  ip_range_end: 192.168.50.100
  gateway: 192.168.50.1
environment:
  - KEY=value
`, "")
	if len(issues) != 0 {
		t.Fatalf("expected no issues, got %+v", issues)
	}
}

func TestValidateKvmJobErrors(t *testing.T) {
	// image + network required
	issues := ValidateTemplateSpec("kvm", "cpus: 2\n", "")
	if !containsIssue(issues, 0, "image must be set") {
		t.Fatalf("expected image-required issue, got %+v", issues)
	}
	if !containsIssue(issues, 0, "network must be configured") {
		t.Fatalf("expected network-required issue, got %+v", issues)
	}

	// inconsistent network values are reported with the block's line
	issues = ValidateTemplateSpec("kvm", `image: /tmp/base.qcow2
network:
  cidr: 192.168.50.0/24
  ip_range_start: 10.0.0.10
  ip_range_end: 192.168.50.100
`, "")
	if !containsIssue(issues, 3, "outside the network") {
		t.Fatalf("expected network range issue on line 3 (the mapping body), got %+v", issues)
	}

	// unknown network sub-fields surface
	issues = ValidateTemplateSpec("kvm", `image: /tmp/base.qcow2
network:
  cidr: 192.168.50.0/24
  ip_range_start: 192.168.50.10
  ip_range_end: 192.168.50.100
  dns: 1.1.1.1
`, "")
	if !containsIssue(issues, 6, "unknown network field", "dns") {
		t.Fatalf("expected unknown network field issue, got %+v", issues)
	}

	// empty spec
	issues = ValidateTemplateSpec("kvm", "  \n", "")
	if !containsIssue(issues, 0, "virtual machine specification is required") {
		t.Fatalf("expected required issue, got %+v", issues)
	}

	// bad values and unknown fields carry lines
	issues = ValidateTemplateSpec("kvm", `image: /tmp/base.qcow2
memory: lots
cpus: -1
disk: big
ports:
  - "80:80"
network:
  cidr: 192.168.50.0/24
  ip_range_start: 192.168.50.10
  ip_range_end: 192.168.50.100
`, "")
	if !containsIssue(issues, 2, "invalid memory") {
		t.Fatalf("expected memory issue on line 2, got %+v", issues)
	}
	if !containsIssue(issues, 3, "invalid cpus") {
		t.Fatalf("expected cpus issue on line 3, got %+v", issues)
	}
	if !containsIssue(issues, 4, "invalid disk") {
		t.Fatalf("expected disk issue on line 4, got %+v", issues)
	}
	if !containsIssue(issues, 5, "unknown field", "ports") {
		t.Fatalf("expected unknown-field issue for ports, got %+v", issues)
	}
}

func TestValidateKvmNetworkModes(t *testing.T) {
	// NAT: no static addressing fields allowed, nothing else required.
	issues := ValidateTemplateSpec("kvm", `image: base
network:
  mode: nat
  bridge: default
`, "")
	if len(issues) != 0 {
		t.Fatalf("expected nat spec valid, got %+v", issues)
	}

	// NAT with static fields rejected.
	issues = ValidateTemplateSpec("kvm", `image: base
network:
  mode: nat
  cidr: 192.168.50.0/24
  ip_range_start: 192.168.50.10
  ip_range_end: 192.168.50.100
`, "")
	if !containsIssue(issues, 3, "must not be set in nat mode") {
		t.Fatalf("expected nat cidr rejection, got %+v", issues)
	}

	// Unknown mode rejected.
	issues = ValidateTemplateSpec("kvm", `image: base
network:
  mode: switched
  cidr: 192.168.50.0/24
  ip_range_start: 192.168.50.10
  ip_range_end: 192.168.50.100
`, "")
	if !containsIssue(issues, 3, "invalid network mode") {
		t.Fatalf("expected mode rejection, got %+v", issues)
	}
}

func TestValidateKvmDevices(t *testing.T) {
	valid := `image: base
devices:
  - pci_0000_01_00_0
  - usb_1_1
  - usb_1_1_1_0
  - usb_usb1
  - 1.2
  - 002.003
  - 0x8086:0x1234
  - 10de:2684
network:
  mode: nat
`
	if issues := ValidateTemplateSpec("kvm", valid, ""); len(issues) != 0 {
		t.Fatalf("expected valid device spec, got %+v", issues)
	}

	invalid := `image: base
devices:
  - pci_0000_01
  - usb_002_003
  - usb_
  - usb_1-1
  - 1.2345
  - not-a-device
network:
  mode: nat
`
	issues := ValidateTemplateSpec("kvm", invalid, "")
	if !containsIssue(issues, 3, "PCI address") {
		t.Fatalf("expected PCI format issue, got %+v", issues)
	}
	// virt-install cannot resolve usb_002_003 ("Unknown hostdev address
	// string format"): refused, pointing at the forms that work.
	for _, line := range []int{4, 5, 6} {
		if !containsIssue(issues, line, "not a USB node device name") {
			t.Fatalf("expected USB node device issue on line %d, got %+v", line, issues)
		}
	}
	if !containsIssue(issues, 7, "USB bus.device") {
		t.Fatalf("expected USB bus.device issue, got %+v", issues)
	}
	if !containsIssue(issues, 8, "vendor:product") {
		t.Fatalf("expected vendor:product issue, got %+v", issues)
	}
}

func TestValidateKvmOptionalIPRange(t *testing.T) {
	issues := ValidateTemplateSpec("kvm", `image: base
network:
  mode: bridged
  cidr: 192.0.2.0/24
  bridge: br0
`, "")
	if len(issues) != 0 {
		t.Fatalf("bridged network without an IP range should be valid (whole-subnet default), got %+v", issues)
	}

	// Half a range is still rejected.
	issues = ValidateTemplateSpec("kvm", `image: base
network:
  mode: bridged
  cidr: 192.0.2.0/24
  ip_range_start: 192.0.2.10
`, "")
	if !containsIssue(issues, 3, "needs both start and end") {
		t.Fatalf("expected half-range rejection, got %+v", issues)
	}
}

func TestValidateKvmVolumesRejected(t *testing.T) {
	issues := ValidateTemplateSpec("kvm", "image: /tmp/base.qcow2\nnetwork:\n  cidr: 192.168.50.0/24\n  ip_range_start: 192.168.50.10\n  ip_range_end: 192.168.50.100\n", "volumes:\n  data: {}\n")
	if len(issues) != 1 || !strings.Contains(issues[0].Message, "cannot define volumes") {
		t.Fatalf("expected volumes rejection, got %+v", issues)
	}
}

// Node device names are matched exactly, in lower case as libvirt lists
// them; vendor:product hex may be either case.
func TestValidateKvmDeviceCase(t *testing.T) {
	for _, bad := range []string{"USB_1_1", "Usb_1_1", "PCI_0000_01_00_0", "pci_0000_0A_00_0"} {
		if err := validateKvmDevice(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, good := range []string{"usb_1_1", "pci_0000_0a_00_0", "0X8086:0X1234", "0x8086:0xABCD"} {
		if err := validateKvmDevice(good); err != nil {
			t.Errorf("%q refused: %v", good, err)
		}
	}
}

// A PCI address written lspci-style is refused with a message naming the
// node device form, not the USB bus.device one.
func TestValidateKvmDevicePCIAddress(t *testing.T) {
	for in, want := range map[string]string{
		"01:00.0":      "(pci_0000_01_00_0)",
		"0000:01:00.0": "(pci_0000_01_00_0)",
		"0000:0A:1f.3": "(pci_0000_0a_1f_3)",
		"1:0.0":        "e.g. pci_0000_01_00_0",
	} {
		err := validateKvmDevice(in)
		if err == nil || !strings.Contains(err.Error(), "looks like a PCI address") || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "USB") {
			t.Errorf("%q: %v, want the PCI message with %q", in, err, want)
		}
	}
	// The USB forms keep their message.
	if err := validateKvmDevice("1.1.1"); err == nil || !strings.Contains(err.Error(), "bus.device") {
		t.Errorf("1.1.1: %v", err)
	}
}

// ValidateKvmDevices, for saves, checks only KVM devices entries, leaving template
// expressions, unreadable YAML and other platforms alone.
func TestValidateKvmDevicesOnSave(t *testing.T) {
	issues := ValidateKvmDevices("kvm", "image: x\ncolour: red\ndevices:\n  - usb_1_1\n  - usb_002_003\n  - \"${{ .var.dev }}\"\n  - 1.1.1\n")
	if len(issues) != 2 || issues[0].Line != 5 || issues[1].Line != 7 {
		t.Fatalf("issues: %+v", issues)
	}
	for _, c := range []struct{ platform, job string }{
		{"docker", "image: x\ndevices: [usb_002_003]\n"},
		{"kvm", "image: x\ndevices: \"${{ .var.devices }}\"\n"},
		{"kvm", "image: [x\ndevices: [usb_002_003]\n"},
		{"kvm", "image: x\n"},
	} {
		if issues := ValidateKvmDevices(c.platform, c.job); len(issues) != 0 {
			t.Errorf("%s %q: %+v", c.platform, c.job, issues)
		}
	}
}

// A save may change a restrictions block but not add or remove it.
func TestRestrictedChanged(t *testing.T) {
	for _, c := range []struct {
		old, new string
		want     bool
	}{
		{"image: x\n", "image: y\n", false},
		{"image: x\nrestrictions: {}\n", "image: x\nrestrictions:\n  events: true\n", false},
		{"image: x\n", "image: x\nrestrictions: {}\n", true},
		{"image: x\nrestrictions: {}\n", "image: x\n", true},
		// Read as ValidateRestrictions reads it: a key starting a line,
		// whether or not the YAML parses.
		{"image: [x\nrestrictions: {}\n", "image: x\nrestrictions: {}\n", false},
		{"image: x\n  restrictions: {}\n", "image: x\n", false},
	} {
		if got := RestrictedChanged(c.old, c.new); got != c.want {
			t.Errorf("RestrictedChanged(%q, %q) = %v", c.old, c.new, got)
		}
	}
}
