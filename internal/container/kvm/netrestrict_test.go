package kvm

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
	"go.yaml.in/yaml/v4"
)

func TestBuildCloudInitNetworkRestricted(t *testing.T) {
	config.SetServerConfig(&config.ServerConfig{
		URL:                 "https://knot.example.com",
		AgentEndpoint:       "knot.example.com:17001",
		RestrictedVsockPort: 3011,
	})

	template := &model.Template{Platform: model.PlatformKvm, KvmNetworkMode: model.KvmNetworkModeNone}
	space := &model.Space{Id: "iso-space", Name: "isovm"}
	user := &model.User{Username: "paul"}
	spec := &jobSpec{Image: "base", netRestricted: true, Environment: []string{"KNOT_AGENT_DIAL=unix:/tmp/x", "HTTPS_PROXY=http://evil:1", "KEEP=1"}}

	data := buildCloudInit(template, space, user, spec, nil)
	if data.NetworkConfig != "" {
		t.Fatalf("restricted seed must not carry network-config: %q", data.NetworkConfig)
	}

	var doc struct {
		Packages   []string                 `yaml:"packages"`
		WriteFiles []map[string]interface{} `yaml:"write_files"`
		RunCmd     []string                 `yaml:"runcmd"`
		BootCmd    []string                 `yaml:"bootcmd"`
		Mounts     interface{}              `yaml:"mounts"`
	}
	if err := yaml.Unmarshal([]byte(data.UserData), &doc); err != nil {
		t.Fatalf("user-data is not valid YAML: %v", err)
	}
	if len(doc.Packages) != 0 {
		t.Fatalf("restricted VM must install no packages (no mirror): %v", doc.Packages)
	}
	files := map[string]string{}
	for _, f := range doc.WriteFiles {
		files[f["path"].(string)], _ = f["content"].(string)
	}
	env := files["/etc/knot/agent.env"]
	for _, want := range []string{"KNOT_AGENT_DIAL='vsock:2:3011'", "HTTPS_PROXY='http://127.0.0.1:3128'", "NO_PROXY='localhost,127.0.0.1,::1'", "KEEP='1'"} {
		if !strings.Contains(env, want) {
			t.Errorf("agent.env missing %s:\n%s", want, env)
		}
	}
	if strings.Contains(env, "unix:/tmp/x") || strings.Contains(env, "evil") {
		t.Errorf("the spec must not override the dial or proxy variables:\n%s", env)
	}
	if files["/usr/local/sbin/knot-agent-install.sh"] != agentInstallScriptNetworkRestricted {
		t.Error("restricted VM must install the agent from the seed")
	}
	if strings.Contains(files["/usr/local/sbin/knot-agent-install.sh"], "curl") {
		t.Error("restricted installer must not download")
	}
	if !strings.Contains(files["/usr/local/sbin/knot-agent-install.sh"], agentArchiveName) {
		t.Error("restricted installer must read the archive from the seed")
	}
	if unit := files["/etc/systemd/system/knot-agent.service"]; unit != agentUnitNetworkRestricted || strings.Contains(unit, "network-online") {
		t.Errorf("restricted unit must not wait for the network: %q", unit)
	}
	if !strings.Contains(files["/etc/knot/resolv.conf"], "nameserver 127.0.0.1") {
		t.Error("restricted VM resolv.conf must name the agent's resolver")
	}
	if _, ok := files["/etc/knot/restricted"]; !ok {
		t.Error("restricted VM must carry the restriction marker")
	}
	if p := files["/etc/profile.d/knot-restricted.sh"]; !strings.Contains(p, "export HTTPS_PROXY='http://127.0.0.1:3128'") || strings.Contains(p, "KNOT_AGENT_DIAL") {
		t.Errorf("login shells get the proxy variables only: %q", p)
	}
	if e := files["/etc/knot/environment"]; !strings.Contains(e, "HTTPS_PROXY=http://127.0.0.1:3128\n") || strings.Contains(e, "KNOT_AGENT_DIAL") || strings.Contains(e, "export") {
		t.Errorf("every session, SSH commands included, gets the proxy variables only: %q", e)
	}
	if len(doc.RunCmd) == 0 || !strings.Contains(doc.RunCmd[0], "/etc/knot/resolv.conf /etc/resolv.conf") {
		t.Errorf("resolv.conf must be replaced before the agent starts: %v", doc.RunCmd)
	}
	// A new instance on the same disk leaves one copy in /etc/environment.
	etc := t.TempDir()
	os.WriteFile(filepath.Join(etc, "own"), []byte(files["/etc/knot/environment"]), 0644)
	system := filepath.Join(etc, "system")
	os.WriteFile(system, []byte("PATH=\"/bin\"\nHTTPS_PROXY=http://old\n"+files["/etc/knot/environment"]), 0644)
	add := strings.NewReplacer("/etc/knot/environment", etc+"/own", "/etc/environment", system, "/run/knot-environment", etc+"/run").Replace(doc.RunCmd[1])
	for range 2 {
		if out, err := exec.Command("sh", "-c", add).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", add, err, out)
		}
	}
	if got, _ := os.ReadFile(system); string(got) != "PATH=\"/bin\"\n"+files["/etc/knot/environment"] {
		t.Errorf("/etc/environment = %q", got)
	}
	// bootcmd and mounts make cloud-init wait for the network first,
	// which a restricted VM never gets.
	if len(doc.BootCmd) != 0 || doc.Mounts != nil {
		t.Errorf("restricted user-data must not make cloud-init wait for the network: %v %v", doc.BootCmd, doc.Mounts)
	}
	if !strings.Contains(files["/usr/local/sbin/knot-agent-run.sh"], "KNOT_AGENT_DIAL='vsock:2:3011'") {
		t.Error("run script must pass the dial variable to the agent")
	}
}

func TestNetworkArgs(t *testing.T) {
	iso := strings.Join(networkArgs(nil), " ")
	if !strings.HasPrefix(iso, "--network none --vsock cid.auto=yes --sysinfo oemStrings.entry0=io.systemd.credential.binary:systemd.unit-dropin.systemd-networkd-wait-online.service=") {
		t.Fatalf("restricted network args = %q", iso)
	}
	b64 := iso[strings.LastIndex(iso, "=")+1:]
	if strings.Contains(b64, ",") {
		t.Fatal("virt-install option values cannot contain commas")
	}
	nat := strings.Join(networkArgs(&attachment{Mode: "network", Name: "default"}), " ")
	if !strings.Contains(nat, "--network network=default,model=virtio") || !strings.Contains(nat, "guest_agent") || strings.Contains(nat, "vsock") {
		t.Fatalf("NAT network args = %q", nat)
	}
}

func TestParseVsockCID(t *testing.T) {
	xml := `<domain><devices><vsock model='virtio'><cid auto='yes' address='42'/><alias name='vsock0'/></vsock></devices></domain>`
	if cid, err := parseVsockCID(xml); err != nil || cid != 42 {
		t.Fatalf("cid = %d, %v", cid, err)
	}
	if _, err := parseVsockCID(`<domain><devices/></domain>`); err == nil {
		t.Fatal("a domain without vsock has no CID")
	}
}

func TestCheckRestriction(t *testing.T) {
	const job = "image: x\nrestrictions: {}\n"
	isoT := &model.Template{Platform: model.PlatformKvm, KvmNetworkMode: model.KvmNetworkModeNone, Job: job}
	// Host devices are the template author's choice: only the node's
	// reason (no vsock listener on this test machine) refuses it.
	spec := &jobSpec{Image: "x", Devices: []string{"pci_0000_01_00_0"}}
	if err := checkRestriction(job, isoT, spec); !spec.netRestricted || err == nil || strings.Contains(err.Error(), "device") || !strings.Contains(err.Error(), "KVM spaces") {
		t.Fatalf("devices must not be refused: %v (restricted=%v)", err, spec.netRestricted)
	}
	if err := checkRestriction("image: x\nrestrictions:\n  network:\n    allow: [nohost]\n", isoT, &jobSpec{}); err == nil {
		t.Fatal("a broken allow list must be refused")
	}
	natT := &model.Template{Platform: model.PlatformKvm, KvmNetworkMode: model.KvmNetworkModeNat, Job: job}
	if err := checkRestriction(job, natT, &jobSpec{}); err == nil || !strings.Contains(err.Error(), "network") {
		t.Fatalf("a restricted VM with a network must be refused: %v", err)
	}
	plainNone := &model.Template{Platform: model.PlatformKvm, KvmNetworkMode: model.KvmNetworkModeNone, Job: "image: x\n"}
	if err := checkRestriction("image: x\n", plainNone, &jobSpec{}); err == nil {
		t.Fatal("a no-network template that is not restricted must be refused")
	}
	plainNat := &model.Template{Platform: model.PlatformKvm, KvmNetworkMode: model.KvmNetworkModeNat, Job: "image: x\n"}
	s := &jobSpec{}
	if err := checkRestriction("image: x\nnetwork:\n  mode: nat\n", plainNat, s); err != nil || s.netRestricted {
		t.Fatalf("plain NAT: %v restricted=%v", err, s.netRestricted)
	}
	// Where the node can't restrict KVM, the reason is returned (on this
	// test machine the relay's vsock listener is not running).
	s = &jobSpec{}
	err := checkRestriction(job, isoT, s)
	if !s.netRestricted || err == nil || !strings.Contains(err.Error(), "KVM spaces") {
		t.Fatalf("expected the node's reason, got %v (restricted=%v)", err, s.netRestricted)
	}
}

func TestWriteCloudInitSeedAgentArchive(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cloud-init")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, agentArchiveName)
	os.WriteFile(stale, []byte("old"), 0o600)
	c := NewClient()
	// No ISO tool needed to check the file handling: the error comes after.
	c.writeCloudInitSeed(t.Context(), dir, &cloudInitData{UserData: "#cloud-config\n", MetaData: "x"})
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("a seed without an agent archive must drop a stale one")
	}
	c.writeCloudInitSeed(t.Context(), dir, &cloudInitData{UserData: "#cloud-config\n", MetaData: "x", AgentArchive: []byte("zip")})
	if b, err := os.ReadFile(stale); err != nil || string(b) != "zip" {
		t.Fatalf("agent archive on the seed: %q %v", b, err)
	}
}
