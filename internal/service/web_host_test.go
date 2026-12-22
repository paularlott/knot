package service

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util/hostlabel"
	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/stdlib"
)

// namePart is the name in the host label for user, name and port.
func namePart(user, name, port string) string {
	return strings.Split(hostlabel.Label(user, name, port), "--")[1]
}

// A host too long for DNS gets a shortened name, which reaches the space,
// alt name or pool it stands for, for its owner and those it is shared
// with, and no one else.
func TestResolveWebHostName(t *testing.T) {
	f := newForwardFixture(t, "webhost")
	refreshPoolService()

	long := "Ticket123456-review-the-quarterly-report-and-sign-off-the-plan"
	space := f.space(t, f.owner, long)
	if got := ResolveWebHostName(f.owner.Id, long); got == nil || got.Id != space.Id {
		t.Fatalf("the full name did not resolve: %v", got)
	}
	part := namePart(f.owner.Username, long, "8080")
	if part == strings.ToLower(long) {
		t.Fatalf("the label was not shortened: %s", part)
	}
	if got := ResolveWebHostName(f.owner.Id, part); got == nil || got.Id != space.Id {
		t.Errorf("the shortened name %s did not resolve to the space", part)
	}
	if got := ResolveWebHostName(f.owner.Id, strings.ToUpper(part)); got == nil || got.Id != space.Id {
		t.Errorf("the shortened name in capitals did not resolve")
	}

	// Another space with the same start is told apart by the hash.
	twin := f.space(t, f.owner, long+"2")
	if got := ResolveWebHostName(f.owner.Id, namePart(f.owner.Username, long+"2", "8080")); got == nil || got.Id != twin.Id {
		t.Errorf("the second space's shortened name did not resolve to it: %v", got)
	}

	// Someone else's space is not reached, until it is shared with them.
	if got := ResolveWebHostName(f.client.Id, part); got != nil {
		t.Errorf("another user reached the space: %s", got.Name)
	}
	space.Shares = []string{f.client.Id}
	if err := database.GetInstance().SaveSpace(space, []string{"Shares"}); err != nil {
		t.Fatal(err)
	}
	if got := ResolveWebHostName(f.client.Id, part); got == nil || got.Id != space.Id {
		t.Errorf("the space shared with the user was not reached")
	}

	// An alt name.
	altName := "Another-very-long-alternative-name-for-the-service-in-the-space"
	alt := model.NewSpace("short", "", f.owner.Id, f.template.Id, "bash", &[]model.AltNameEntry{{Name: altName, Port: 8080}}, "fwd", "", nil)
	alt.IsDeployed = true
	if err := database.GetInstance().SaveSpace(alt, nil); err != nil {
		t.Fatal(err)
	}
	if got := ResolveWebHostName(f.owner.Id, namePart(f.owner.Username, altName, "8080")); got == nil || got.Id != alt.Id {
		t.Errorf("the shortened alt name did not resolve: %v", got)
	}

	// A pool's member.
	poolName := "Pool-of-workers-for-the-quarterly-report-and-sign-off-plan"
	f.pool(t, f.owner, poolName, 1)
	if got := ResolveWebHostName(f.owner.Id, namePart(f.owner.Username, poolName, "8080")); got == nil || !strings.HasPrefix(got.Name, poolName) {
		t.Errorf("the shortened pool name did not reach a member: %v", got)
	}

	// Names of the right shape that stand for nothing.
	for _, p := range []string{"ticket123456-00000000", "nothing", namePart(f.owner.Username, "Some-other-name-that-is-long-enough-to-be-shortened-in-a-host", "8080")} {
		if got := ResolveWebHostName(f.owner.Id, p); got != nil {
			t.Errorf("%s resolved to %s", p, got.Name)
		}
	}
}

// knot.server.host_label, which the MCP tools build URLs with, makes the
// labels the server does.
func TestHostLabelScript(t *testing.T) {
	env := scriptling.New()
	stdlib.RegisterAll(env)
	env.SetLibraryLoader(newKnotLibsLoader())
	cases := [][3]string{
		{"Alice", "Web-App", "8080"},
		{"bob", "Ticket123456-review-the-quarterly-report-and-sign-off-the-plan", "8080"},
		{"bob", "Ticket123456-review-the-quarterly-report-and-sign-off-the-plan", "vnc"},
		{"bob", "Ticket123456-review-the-quarterly-report-and-sign-off-the-plan", "code"},
		{strings.Repeat("u", 30), "A-name-of-sixty-four-characters-which-is-the-most-a-name-may-be", "65535"},
		{"carol", strings.Repeat("x", 39) + "-" + strings.Repeat("y", 24), "80"},
		{"John.Smith", "Web-App", "8080"},
		{"john.-smith", "Ticket123456-review-the-quarterly-report-and-sign-off-the-plan", "code"},
		{strings.Repeat("a", 23) + "." + strings.Repeat("b", 40), "Ticket123456-review-the-quarterly-report-and-sign-off-the-plan", "vnc"},
	}
	for _, c := range cases {
		if _, err := env.Eval(fmt.Sprintf("import knot.server as server\nresult = server.host_label(%q, %q, %q)", c[0], c[1], c[2])); err != nil {
			t.Fatal(err)
		}
		v, _ := env.GetVar("result")
		if want := hostlabel.Label(c[0], c[1], c[2]); fmt.Sprint(v) != want {
			t.Errorf("host_label(%v) = %v, want %s", c, v, want)
		}
	}

	// The web interface's, where there is a node to run it.
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node to check popup.js with")
	}
	source, err := os.ReadFile("../../web/src/js/popup.js")
	if err != nil {
		t.Fatal(err)
	}
	in, _ := json.Marshal(cases)
	cmd := exec.Command(node, "--input-type=module", "-")
	cmd.Stdin = strings.NewReader(string(source) + "\nconsole.log(JSON.stringify(" + string(in) + ".map(([u, n, p]) => [hostLabel(u, n, p), defaultHostLabel(u, n)])));\n")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("popup.js: %v", err)
	}
	var got [][2]string
	if err := json.Unmarshal(out, &got); err != nil || len(got) != len(cases) {
		t.Fatalf("popup.js printed %s", out)
	}
	for i, c := range cases {
		if want := [2]string{hostlabel.Label(c[0], c[1], c[2]), hostlabel.DefaultLabel(c[0], c[1])}; got[i] != want {
			t.Errorf("popup.js: %v = %v, want %v", c, got[i], want)
		}
	}
}

// An owner is found by the form their username takes in a host, and only
// they are.
func TestResolveWebHostUser(t *testing.T) {
	newForwardFixture(t, "webhostuser")
	db := database.GetInstance()
	forget := func() {
		dottedUsers.mu.Lock()
		dottedUsers.read = time.Time{}
		dottedUsers.mu.Unlock()
	}
	forget()
	base := "john" + uuid.NewString()[:8]
	add := func(username string) *model.User {
		user := newPoolTestUser(uuid.NewString())
		user.Username, user.Email = username, user.Id+"@test.local"
		if err := db.SaveUser(user, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteUser(user) })
		return user
	}
	dotted, hyphen := add(base+".Smith"), add(base+"-smith")
	part := hostlabel.UserPart(dotted.Username)
	named := add(strings.TrimPrefix(part, "0-"))

	for in, want := range map[string]*model.User{
		part:                            dotted,
		strings.ToUpper(part):           dotted,
		base + "-smith":                 hyphen,
		named.Username:                  named,
		"0-" + base + "-smith-00000000": nil,
		"0-nobody":                      nil,
		"nobody" + base:                 nil,
	} {
		got := ResolveWebHostUser(in)
		if (got == nil) != (want == nil) || (got != nil && got.Id != want.Id) {
			t.Errorf("%s = %v, want %v", in, got, want)
		}
	}

	// A renamed user's old host stops at once.
	dotted.Username = base + ".jones"
	if err := db.SaveUser(dotted, nil); err != nil {
		t.Fatal(err)
	}
	if got := ResolveWebHostUser(part); got != nil {
		t.Errorf("the old name still found %s", got.Username)
	}

	// Unknown users cause no more than one read of all the users.
	forget()
	ResolveWebHostUser("0-nobody-00000000")
	dottedUsers.mu.Lock()
	read := dottedUsers.read
	dottedUsers.mu.Unlock()
	ResolveWebHostUser("0-nobody-00000001")
	if !dottedUsers.read.Equal(read) {
		t.Error("the users were read again")
	}
}

// A space reports its VS Code tunnel's name, which must not lead its visitor
// to another page of vscode.dev.
func TestPopupOpensOnlyATunnelName(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node to check popup.js with")
	}
	source, err := os.ReadFile("../../web/src/js/popup.js")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, "--input-type=module", "-")
	cmd.Stdin = strings.NewReader(string(source) + `
const got = [];
globalThis.window = { innerWidth: 1, innerHeight: 1, open: (url) => got.push(url), knotToast: () => got.push("refused") };
for (const name of ["my-Space_1", "../github/a/b", "..", ".", "a/b", "a?b", "a#b", "%2e%2e", "a\n", "a b", ""]) popup.openVSCodeDev(name);
console.log(JSON.stringify(got));
`)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("popup.js: %v", err)
	}
	var got []string
	if err := json.Unmarshal(out, &got); err != nil || len(got) != 11 {
		t.Fatalf("popup.js printed %s", out)
	}
	for i, url := range got {
		want := "refused"
		if i == 0 {
			want = "https://vscode.dev/tunnel/my-Space_1"
		}
		if url != want {
			t.Errorf("name %d opened %s, want %s", i, url, want)
		}
	}
}

// The web interface opens a space's hosts at the wildcard domain's port, as
// the server's own URLs do, and at its page's only when that has none.
func TestPopupHostPorts(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node to check popup.js with")
	}
	source, err := os.ReadFile("../../web/src/js/popup.js")
	if err != nil {
		t.Fatal(err)
	}
	prev := config.GetServerConfig()
	t.Cleanup(func() { config.SetServerConfig(prev) })

	cases := []struct {
		Page, Domain string
		pagePort     string // added to the server's own URLs, which don't know it
	}{
		{"https://knot.example.com", "*.knot.example.com", ""}, // also behind a proxy on 443
		{"https://knot.example.com", "*.knot.example.com:8443", ""},
		{"https://knot.example.com:3000", "*.knot.example.com:3000", ""},
		{"https://knot.example.com:3000", "*.knot.example.com:8443", ""},
		{"https://knot.example.com:3000", "*.knot.example.com", ":3000"},
		{"https://knot.example.com:3000", "knot.example.com:8443", ""},
		{"https://knot.example.com", ".knot.example.com", ""},
	}
	in, _ := json.Marshal(cases)
	cmd := exec.Command(node, "--input-type=module", "-")
	cmd.Stdin = strings.NewReader(string(source) + `
const got = ` + string(in) + `.map(({ Page, Domain }) => {
  const opened = [];
  globalThis.window = { innerWidth: 1, innerHeight: 1, location: new URL(Page), open: (url) => opened.push(url) };
  popup.openCodeServer("id", Domain, "John.Smith", "Web");
  popup.openVNC("id", Domain, "John.Smith", "Web");
  popup.openPortWindow("id", Domain, "John.Smith", "Web", "8080", false);
  popup.openPortWindow("id", Domain, "John.Smith", "Web", "", false);
  popup.openPortWindow("id", Domain, "Alice", "Web", "8080", true);
  popup.openPortWindow("id", Domain, "Alice", "Web", "", true);
  return opened;
});
console.log(JSON.stringify(got));
`)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("popup.js: %v", err)
	}
	var got [][]string
	if err := json.Unmarshal(out, &got); err != nil || len(got) != len(cases) {
		t.Fatalf("popup.js printed %s", out)
	}
	for i, c := range cases {
		config.SetServerConfig(&config.ServerConfig{WildcardDomain: c.Domain})
		flat := NewWebLinks(&model.User{Username: "John.Smith"})
		perUser := NewWebLinks(&model.User{Username: "Alice"})
		perUser.PerUser = true
		want := []string{flat.URL("Web", "code"), flat.URL("Web", "vnc"), flat.URL("Web", "8080"), flat.URL("Web", ""), perUser.URL("Web", "8080"), perUser.URL("Web", "")}
		for j := range want {
			want[j] += c.pagePort
		}
		if !slices.Equal(got[i], want) {
			t.Errorf("%s on %s opened\n%q, want\n%q", c.Domain, c.Page, got[i], want)
		}
	}
}
