package service

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util/hostlabel"
	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/stdlib"
)

func TestDefaultWebPort(t *testing.T) {
	tmpl := func(ports ...model.TemplatePort) *model.Template { return &model.Template{Ports: ports} }
	web := map[string]string{"3000": "3000", "8080": "web"}
	cases := []struct {
		name         string
		tmpl         *model.Template
		agentDefault string
		httpPorts    map[string]string
		want         string
	}{
		{"marked default", tmpl(model.TemplatePort{Name: "a", Port: 3000, Protocol: "http"}, model.TemplatePort{Name: "b", Port: 8080, Protocol: "https", Default: true}), "3000", web, "8080"},
		{"first web port", tmpl(model.TemplatePort{Name: "db", Port: 5432, Protocol: "tcp"}, model.TemplatePort{Name: "a", Port: 3000, Protocol: "http"}, model.TemplatePort{Name: "b", Port: 8080, Protocol: "http"}), "8080", web, "3000"},
		{"no web ports: the agent's first", tmpl(model.TemplatePort{Name: "db", Port: 5432, Protocol: "tcp"}), "8080", web, "8080"},
		{"no template: the agent's first", nil, "3000", web, "3000"},
		{"older agent, one port", tmpl(), "", map[string]string{"8080": "web"}, "8080"},
		{"older agent, several ports", tmpl(), "", web, ""},
		{"nothing", nil, "", nil, ""},
	}
	for _, c := range cases {
		if got := DefaultWebPort(c.tmpl, c.agentDefault, c.httpPorts); got != c.want {
			t.Errorf("%s: DefaultWebPort = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestValidateTemplatePorts(t *testing.T) {
	ok := [][]model.TemplatePort{
		nil,
		{{Name: "web", Port: 80, Protocol: "http"}, {Name: "api", Port: 8080, Protocol: "https", Default: true}, {Name: "db", Port: 5432, Protocol: "tcp"}},
		{{Name: "web", Port: 80, Protocol: "http"}, {Name: "api", Port: 8080, Protocol: "http"}},
	}
	for _, ports := range ok {
		if err := ValidateTemplatePorts(ports); err != nil {
			t.Errorf("%v refused: %v", ports, err)
		}
	}
	bad := map[string][]model.TemplatePort{
		"only one port can be the default": {{Name: "web", Port: 80, Protocol: "http", Default: true}, {Name: "api", Port: 8080, Protocol: "https", Default: true}},
		"only an http or https port":       {{Name: "db", Port: 5432, Protocol: "tcp", Default: true}},
		"port protocol must be":            {{Name: "x", Port: 1, Protocol: "udp"}},
	}
	for want, ports := range bad {
		err := ValidateTemplatePorts(ports)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: error %v, want one saying %q", ports, err, want)
		}
	}
}

// Per-user hosts apply by the setting and, when it names a group, by membership as
// it is when asked.
func TestUserSubdomainsFor(t *testing.T) {
	f := newForwardFixture(t, "usersubs")
	cfg := config.GetServerConfig()
	cfg.WildcardDomain = "*.knot.example.com"
	db := database.GetInstance()

	group := model.NewGroup("Web-Hosts", f.owner.Id, 0, 0, 0, 0)
	if err := db.SaveGroup(group); err != nil {
		t.Fatal(err)
	}

	cfg.UserSubdomains = config.UserSubdomainsOff
	if UserSubdomainsFor(f.owner) {
		t.Error("off: applies")
	}

	cfg.UserSubdomains = config.UserSubdomainsOn
	if !UserSubdomainsFor(f.owner) {
		t.Error("on: does not apply")
	}
	dotted := *f.owner
	dotted.Username = "alice.smith"
	if UserSubdomainsFor(&dotted) {
		t.Error("on: applies to a username with a dot")
	}

	cfg.UserSubdomains = "web-hosts"
	if ok, err := GroupNameExists("web-hosts"); err != nil || !ok {
		t.Errorf("GroupNameExists = %v, %v for a group there is", ok, err)
	}
	if ok, err := GroupNameExists("no-such-group"); err != nil || ok {
		t.Errorf("GroupNameExists = %v, %v for a group there is not", ok, err)
	}
	if UserSubdomainsFor(f.owner) {
		t.Error("group: applies to a user outside the group")
	}
	f.owner.Groups = []string{group.Id}
	if !UserSubdomainsFor(f.owner) {
		t.Error("group: does not apply to a member")
	}
	group.IsDeleted = true
	if err := db.SaveGroup(group); err != nil {
		t.Fatal(err)
	}
	if UserSubdomainsFor(f.owner) {
		t.Error("group: applies through a deleted group")
	}
	if ok, err := GroupNameExists("web-hosts"); err != nil || ok {
		t.Errorf("GroupNameExists = %v, %v for a deleted group", ok, err)
	}

	cfg.WildcardDomain = ""
	cfg.UserSubdomains = config.UserSubdomainsOn
	if UserSubdomainsFor(f.owner) {
		t.Error("applies without a wildcard domain")
	}
}

func TestWebLinks(t *testing.T) {
	prev := config.GetServerConfig()
	t.Cleanup(func() { config.SetServerConfig(prev) })
	config.SetServerConfig(&config.ServerConfig{WildcardDomain: "*.knot.example.com:8443"})

	alice := &model.User{Username: "Alice"}
	l := NewWebLinks(alice)
	for _, c := range []struct{ name, port, want string }{
		{"Web", "8080", "https://alice--web--8080.knot.example.com:8443"},
		{"Web", "", "https://alice--web.knot.example.com:8443"},
	} {
		if got := l.URL(c.name, c.port); got != c.want {
			t.Errorf("flat URL(%q, %q) = %s, want %s", c.name, c.port, got, c.want)
		}
	}

	config.SetServerConfig(&config.ServerConfig{WildcardDomain: "*.knot.example.com", UserSubdomains: config.UserSubdomainsOn})
	l = NewWebLinks(alice)
	if !l.PerUser {
		t.Fatal("per-user hosts do not apply")
	}
	for _, c := range []struct{ name, port, want string }{
		{"Web", "8080", "https://web--8080.alice.knot.example.com"},
		{"Web", "", "https://web.alice.knot.example.com"},
	} {
		if got := l.URL(c.name, c.port); got != c.want {
			t.Errorf("per-user URL(%q, %q) = %s, want %s", c.name, c.port, got, c.want)
		}
	}

	// A user_domain has its own port, and a user it can't serve keeps the
	// flat form under the wildcard domain.
	config.SetServerConfig(&config.ServerConfig{URL: "https://knot.example.com", WildcardDomain: "*.knot.example.com:8443", UserDomain: "Example.com:9443", UserSubdomains: config.UserSubdomainsOn})
	for _, c := range []struct{ user, port, want string }{
		{"Alice", "8080", "https://web--8080.alice.Example.com:9443"},
		{"Alice", "", "https://web.alice.Example.com:9443"},
		{"Knot", "8080", "https://knot--web--8080.knot.example.com:8443"},
		{"Knot", "", "https://knot--web.knot.example.com:8443"},
		{"John.Smith", "", "https://" + hostlabel.DefaultLabel("John.Smith", "web") + ".knot.example.com:8443"},
	} {
		if got := NewWebLinks(&model.User{Username: c.user}).URL("Web", c.port); got != c.want {
			t.Errorf("user_domain: %s's URL(%q) = %s, want %s", c.user, c.port, got, c.want)
		}
	}
	config.GetServerConfig().UserDomain = "*.example.com" // no port: none, not the wildcard domain's
	if got := NewWebLinks(alice).URL("Web", ""); got != "https://web.alice.example.com" {
		t.Errorf("user_domain without a port: %s", got)
	}
	config.GetServerConfig().UserDomain = "knot.example.com" // the wildcard domain
	if got := NewWebLinks(alice).URL("Web", ""); got != "https://web.alice.knot.example.com:8443" {
		t.Errorf("user_domain the wildcard domain: %s", got)
	}

	config.SetServerConfig(&config.ServerConfig{})
	if got := NewWebLinks(alice).URL("web", "80"); got != "" {
		t.Errorf("URL without a wildcard domain: %s", got)
	}
}

// Only the http and https ports a template declares have URLs: the proxy
// answers no others.
func TestSpaceTemplateURLsWebPortsOnly(t *testing.T) {
	f := newForwardFixture(t, "urls")
	cfg := config.GetServerConfig()
	cfg.WildcardDomain = "*.knot.example.com"
	f.template.Ports = []model.TemplatePort{
		{Name: "db", Port: 5432, Protocol: "tcp"},
		{Name: "cache", Port: 6379, Protocol: "shared"},
		{Name: "web", Port: 3000, Protocol: "http"},
		{Name: "admin", Port: 8443, Protocol: "https"},
	}
	if err := database.GetInstance().SaveTemplate(f.template, nil); err != nil {
		t.Fatal(err)
	}

	urls, defaultURL := SpaceTemplateURLs(f.space(t, f.owner, "app"))
	host := "https://" + f.owner.Username + "--app"
	want := map[string]string{
		"web":   host + "--3000.knot.example.com",
		"admin": host + "--8443.knot.example.com",
	}
	if !maps.Equal(urls, want) {
		t.Errorf("urls = %v, want %v", urls, want)
	}
	if want := host + ".knot.example.com"; defaultURL != want {
		t.Errorf("default URL = %s, want %s", defaultURL, want)
	}
}

// knot.server.default_host_label and user_host_label, which the MCP tools
// build URLs with, make the labels the server does.
func TestHostLabelScriptForms(t *testing.T) {
	env := scriptling.New()
	stdlib.RegisterAll(env)
	env.SetLibraryLoader(newKnotLibsLoader())
	names := [][2]string{
		{"Alice", "Web-App"},
		{"bob", "Ticket123456-review-the-quarterly-report-and-sign-off-the-plan"},
		{strings.Repeat("u", 30), "A-name-of-sixty-four-characters-which-is-the-most-a-name-may-be"},
		{"carol", strings.Repeat("x", 39) + "-" + strings.Repeat("y", 30)},
		{"John.Smith", "Web-App"},
		{"john.-smith", "Ticket123456-review-the-quarterly-report-and-sign-off-the-plan"},
	}
	eval := func(code string) string {
		t.Helper()
		if _, err := env.Eval("import knot.server as server\nresult = " + code); err != nil {
			t.Fatal(err)
		}
		v, _ := env.GetVar("result")
		return fmt.Sprint(v)
	}
	for _, c := range names {
		if got, want := eval(fmt.Sprintf("server.default_host_label(%q, %q)", c[0], c[1])), hostlabel.DefaultLabel(c[0], c[1]); got != want {
			t.Errorf("default_host_label(%v) = %s, want %s", c, got, want)
		}
		if got, want := eval(fmt.Sprintf("server.user_host_label(%q)", c[1])), hostlabel.UserLabel(c[1], ""); got != want {
			t.Errorf("user_host_label(%s) = %s, want %s", c[1], got, want)
		}
		if got, want := eval(fmt.Sprintf("server.user_host_label(%q, 65535)", c[1])), hostlabel.UserLabel(c[1], "65535"); got != want {
			t.Errorf("user_host_label(%s, 65535) = %s, want %s", c[1], got, want)
		}
	}
}
