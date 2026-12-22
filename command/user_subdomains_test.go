package command

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/paularlott/cli"
	cli_toml "github.com/paularlott/cli/toml"
	"github.com/paularlott/knot/internal/config"
)

// user_subdomains is one value: a keyword, a group's name, or a toml
// boolean, which the cli library gives as its text.
func TestUserSubdomainsFlag(t *testing.T) {
	var flag cli.Flag
	for _, f := range ServerCmd.Flags {
		if s, ok := f.(*cli.StringFlag); ok && s.Name == "user-subdomains" {
			flag = s
		}
	}
	if flag == nil {
		t.Fatal("no user-subdomains flag")
	}
	t.Setenv("KNOT_USER_SUBDOMAINS", "") // restored after the test
	os.Unsetenv("KNOT_USER_SUBDOMAINS")

	for toml, want := range map[string]string{
		``:                                "off",
		`user_subdomains = true`:          "on",
		`user_subdomains = false`:         "off",
		`user_subdomains = "ON"`:          "on",
		`user_subdomains = " Web, Devs "`: "Web, Devs",
	} {
		path := filepath.Join(t.TempDir(), "knot.toml")
		if err := os.WriteFile(path, []byte("[server]\n"+toml+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		got := ""
		cmd := &cli.Command{
			Name:       "test",
			ConfigFile: cli_toml.NewConfigFile(&path, nil),
			Flags:      []cli.Flag{flag},
			Run: func(ctx context.Context, cmd *cli.Command) error {
				got = config.NormalizeUserSubdomains(cmd.GetString("user-subdomains"))
				return nil
			},
		}
		args := os.Args
		os.Args = []string{"test"}
		err := cmd.Execute(context.Background())
		os.Args = args
		if err != nil {
			t.Fatalf("%s: %v", toml, err)
		}
		if got != want {
			t.Errorf("%s: %q, want %q", toml, got, want)
		}
	}
}
