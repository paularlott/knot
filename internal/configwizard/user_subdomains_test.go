package configwizard

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The one user_subdomains value, a string or a boolean, prefills the list
// and the group box.
func TestPrefillUserSubdomains(t *testing.T) {
	for _, c := range []struct{ line, choice, group string }{
		{"", "off", ""},
		{`user_subdomains = "off"`, "off", ""},
		{`user_subdomains = " On "`, "on", ""},
		{`user_subdomains = true`, "on", ""},
		{`user_subdomains = false`, "off", ""},
		{`user_subdomains = "Web Devs"`, "group", "Web Devs"},
		{`user_subdomains = "a \"b\" \\c"`, "group", `a "b" \c`},
	} {
		path := filepath.Join(t.TempDir(), "knot.toml")
		if err := os.WriteFile(path, []byte("[server]\nlisten = \"1.2.3.4:3000\"\n"+c.line+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		form := FormFromConfig(DefaultForm(), path)
		if form.Listen != "1.2.3.4:3000" {
			t.Errorf("%s: the config was not read", c.line)
		}
		if choice, group := form.UserSubdomainsChoice(), form.UserSubdomainsGroupName(); choice != c.choice || group != c.group {
			t.Errorf("%s: choice %q group %q, want %q %q", c.line, choice, group, c.choice, c.group)
		}
	}
}

func TestRenderUserSubdomainsGroup(t *testing.T) {
	form := DefaultForm()
	form.UserSubdomains = `Web "Devs"`
	rec := httptest.NewRecorder()
	renderWizard(rec, form, "knot.toml", true, Options{})
	for _, want := range []string{`id="user_subdomains_group" value="Web &#34;Devs&#34;"`, `$("user_subdomains").value = "group"`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("the page does not hold %s", want)
		}
	}
}

func TestPrefillUserDomain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "knot.toml")
	if err := os.WriteFile(path, []byte("[server]\nuser_domain = \"*.example.com\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	form := FormFromConfig(DefaultForm(), path)
	if form.UserDomain != "*.example.com" {
		t.Errorf("user domain %q", form.UserDomain)
	}
	rec := httptest.NewRecorder()
	renderWizard(rec, form, "knot.toml", true, Options{})
	if want := `id="user_domain" value="*.example.com"`; !strings.Contains(rec.Body.String(), want) {
		t.Errorf("the page does not hold %s", want)
	}
}
