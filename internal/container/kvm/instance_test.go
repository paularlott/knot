package kvm

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

// The seed's hash is the same for an unchanged space, though the password's
// bcrypt hash isn't, and changes with everything the VM is given.
func TestSeedHash(t *testing.T) {
	config.SetServerConfig(&config.ServerConfig{URL: "https://knot.example.com", EncryptionKey: "key"})
	template := &model.Template{Platform: model.PlatformKvm, KvmNetworkMode: model.KvmNetworkModeNat}
	seed := func(name, password string, env []string, plan *networkPlan) *cloudInitData {
		return buildCloudInit(template, &model.Space{Id: "s", Name: name}, &model.User{Username: "u", ServicePassword: password}, &jobSpec{Image: "base", Environment: env}, plan)
	}
	first, again := seed("vm", "secret", nil, nil), seed("vm", "secret", nil, nil)
	if first.UserData == again.UserData {
		t.Fatal("the password's hash should have a new salt")
	}
	if first.SeedHash != again.SeedHash {
		t.Fatal("an unchanged space's seed hash changed")
	}
	if !strings.Contains(first.UserData, "hashed_passwd: $2a$") {
		t.Fatalf("a changed password must reach an existing account: %s", first.UserData)
	}
	if strings.Contains(first.UserData+first.MetaData, first.SeedHash) {
		t.Fatal("the seed hash is given to the VM")
	}
	for what, changed := range map[string]*cloudInitData{
		"hostname":         seed("vm2", "secret", nil, nil),
		"service password": seed("vm", "other", nil, nil),
		"environment":      seed("vm", "secret", []string{"A=b"}, nil),
		"network":          seed("vm", "secret", nil, &networkPlan{PrefixLen: 24}),
	} {
		if changed.SeedHash == first.SeedHash {
			t.Errorf("a changed %s kept the seed hash", what)
		}
	}
}

// A VM keeps its instance-id while its seed is unchanged and its agent
// connected after the last start.
func TestInstanceID(t *testing.T) {
	tools := t.TempDir()
	tool := "#!/bin/sh\nwhile [ \"$1\" != -output ]; do shift; done\n: > \"$2\"\n"
	if err := os.WriteFile(filepath.Join(tools, "genisoimage"), []byte(tool), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tools+":"+os.Getenv("PATH"))
	connected := false
	service.SetPoolSessionProvider(func(string) *service.PoolSessionState {
		if connected {
			return &service.PoolSessionState{}
		}
		return nil
	})
	defer service.SetPoolSessionProvider(nil)

	spaceDir := t.TempDir()
	dir := filepath.Join(spaceDir, "cloud-init")
	start := func(hash string) string {
		t.Helper()
		if _, err := NewClient().writeCloudInitSeed(context.Background(), dir, &cloudInitData{MetaData: "local-hostname: vm\n", SeedHash: hash}); err != nil {
			t.Fatal(err)
		}
		meta, err := os.ReadFile(filepath.Join(dir, "meta-data"))
		if err != nil {
			t.Fatal(err)
		}
		id, rest, _ := strings.Cut(string(meta), "\n")
		if !strings.HasPrefix(id, "instance-id: knot-") || rest != "local-hostname: vm\n" {
			t.Fatalf("meta-data = %q", meta)
		}
		return id
	}

	first := start("a")
	second := start("a")
	if second == first {
		t.Fatal("kept the id of a start whose agent never connected")
	}
	connected = true
	keepInstanceID("s", spaceDir)
	if start("a") != second {
		t.Fatal("an unchanged seed got a new id")
	}
	keepInstanceID("s", spaceDir)
	changed := start("b")
	if changed == second {
		t.Fatal("a changed seed kept its id")
	}
	keepInstanceID("s", spaceDir)
	if start("b") != changed {
		t.Fatal("the changed seed's id wasn't kept")
	}
	keepInstanceID("s", spaceDir)

	// Only the seed's own files go to the VM.
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.Name() != "user-data" && f.Name() != "meta-data" {
			t.Errorf("%s is on the seed", f.Name())
		}
	}
	os.RemoveAll(spaceDir)
	keepInstanceID("s", spaceDir) // returns: the space is gone
}

// The agent, and so what it starts, finds /usr/local/bin whatever sudo's
// secure_path is, with the rest of the PATH as it was.
func TestAgentPath(t *testing.T) {
	bin := t.TempDir()
	sudo := "#!/bin/sh\nwhile [ \"$1\" != /bin/sh ]; do shift; done\nexec \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "sudo"), []byte(sudo), 0755); err != nil {
		t.Fatal(err)
	}
	script := strings.Replace(agentRunScript("u", []string{"A='b'"}), "exec /usr/local/bin/knot agent start", `echo "$PATH"`, 1)
	for path, want := range map[string]string{
		bin + ":/bin:/usr/bin":                bin + ":/bin:/usr/bin:/usr/local/bin",
		bin + ":/usr/local/bin:/bin:/usr/bin": bin + ":/usr/local/bin:/bin:/usr/bin",
	} {
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.Env = []string{"PATH=" + path, "HOME=/"}
		out, err := cmd.CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != want {
			t.Errorf("PATH %s became %s, %v, want %s", path, out, err, want)
		}
	}
}
