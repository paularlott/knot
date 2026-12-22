package kvm

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
	"go.yaml.in/yaml/v4"
)

// An owner whose name is already a group in the image (Ubuntu's "admin")
// or an account in it must still get a working account: the primary group
// is named so useradd joins an existing group instead of failing, and an
// existing account is given /home/<user> and a login shell.
func TestCloudInitUserCollidingWithImageGroup(t *testing.T) {
	config.SetServerConfig(&config.ServerConfig{URL: "https://knot.example.com", AgentEndpoint: "knot.example.com:17001"})
	for _, netRestricted := range []bool{false, true} {
		template := &model.Template{Platform: model.PlatformKvm, KvmNetworkMode: model.KvmNetworkModeNat}
		data := buildCloudInit(template, &model.Space{Id: "s", Name: "vm"}, &model.User{Username: "admin"}, &jobSpec{Image: "base", netRestricted: netRestricted}, nil)

		var ud struct {
			Users  []map[string]interface{} `yaml:"users"`
			RunCmd []string                 `yaml:"runcmd"`
		}
		if err := yaml.Unmarshal([]byte(data.UserData), &ud); err != nil {
			t.Fatal(err)
		}
		if len(ud.Users) != 1 || ud.Users[0]["name"] != "admin" || ud.Users[0]["primary_group"] != "admin" {
			t.Fatalf("users = %v", ud.Users)
		}
		// cloud-init creates a missing primary group only when
		// supplementary groups are listed.
		if g, _ := ud.Users[0]["groups"].([]interface{}); len(g) == 0 {
			t.Fatalf("users entry needs supplementary groups: %v", ud.Users[0])
		}
		var normalise, home int = -1, -1
		for i, c := range ud.RunCmd {
			if strings.Contains(c, "usermod -d /home/admin admin") {
				normalise = i
			}
			if strings.HasPrefix(c, "install -d -o admin") {
				home = i
			}
			if strings.Contains(c, "enable --now knot-agent") && (normalise < 0 || home < 0) {
				t.Fatalf("account must be normalised before the agent starts: %v", ud.RunCmd)
			}
		}
		if normalise < 0 || home < 0 || normalise > home {
			t.Fatalf("runcmd = %v", ud.RunCmd)
		}
		if sh, err := exec.LookPath("sh"); err == nil {
			for _, c := range []string{ud.RunCmd[normalise], ud.RunCmd[home]} {
				if out, err := exec.Command(sh, "-n", "-c", c).CombinedOutput(); err != nil {
					t.Fatalf("runcmd %q is not valid sh: %v %s", c, err, out)
				}
			}
		}
	}
}
