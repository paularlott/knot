package hostlabel

import (
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/util/validate"
)

func TestLabel(t *testing.T) {
	// A label that fits is the names as they are, lowercased.
	if got := Label("Alice", "Web-App", "8080"); got != "alice--web-app--8080" {
		t.Errorf("short label: %q", got)
	}
	exact := strings.Repeat("a", MaxLen-len("bob----80"))
	if got := Label("bob", exact, "80"); got != "bob--"+exact+"--80" || len(got) != MaxLen {
		t.Errorf("a label of exactly %d characters was changed: %q", MaxLen, got)
	}

	long := "Ticket123456-review-the-quarterly-report-and-sign-off-the-plan"
	for _, c := range []struct{ user, port string }{{"bob", "80"}, {"bob", "65535"}, {"bob", "vnc"}, {strings.Repeat("u", 30), "8080"}} {
		got := Label(c.user, long, c.port)
		if len(got) > MaxLen {
			t.Errorf("%s/%s: %d characters: %q", c.user, c.port, len(got), got)
		}
		parts := strings.Split(got, "--")
		if len(parts) != 3 || parts[0] != c.user || parts[2] != c.port {
			t.Errorf("%s/%s: the label does not split into user, name and port: %q", c.user, c.port, got)
			continue
		}
		if !Matches(parts[1], long) {
			t.Errorf("%s/%s: %q does not match the name it was made from", c.user, c.port, parts[1])
		}
		if !strings.HasPrefix(strings.ToLower(long), strings.TrimSuffix(parts[1], "-"+Hash(long))) {
			t.Errorf("%s/%s: %q does not start with the name", c.user, c.port, parts[1])
		}
	}
}

// A prefix cut at a hyphen loses the hyphen, so the label holds "--" only
// between its parts.
func TestLabelNoDoubleHyphen(t *testing.T) {
	user, port := "bob", "80"
	// The cut falls just after the hyphen in "x-".
	keep := MaxLen - len(user) - len(port) - 4 - hashLen - 1
	name := strings.Repeat("x", keep-1) + "-" + strings.Repeat("y", 40)
	got := Label(user, name, port)
	if strings.Count(got, "--") != 2 {
		t.Errorf("the label holds another --: %q", got)
	}
	if !Matches(strings.Split(got, "--")[1], name) {
		t.Errorf("%q does not match its name", got)
	}
}

func TestMatches(t *testing.T) {
	name := "Ticket123456-review-the-quarterly-report-and-sign-off-the-plan"
	other := "Ticket123456-review-the-quarterly-report-and-sign-off-the-plan2"
	part := strings.Split(Label("bob", name, "80"), "--")[1]
	if !Matches(part, name) || !Matches(strings.ToUpper(part), name) {
		t.Errorf("%q should match %q", part, name)
	}
	if Matches(part, other) {
		t.Errorf("%q matched another name with the same start", part)
	}
	for _, p := range []string{"web-app", "web-app-1234567", "web-app-1234567g", "-12345678", ""} {
		if Matches(p, name) || (p != "" && p != "-12345678" && Shortened(p)) {
			t.Errorf("%q taken for a shortened name", p)
		}
	}
	// Pinned: the web interface and the MCP tools make the same.
	for in, want := range map[string]string{"a": "e40c292c", "web-app": "ccb053a7", "WEB-APP": "ccb053a7", name: "35171436"} {
		if h := Hash(in); h != want {
			t.Errorf("Hash(%q) = %s, want %s", in, h, want)
		}
	}
	if got := Label("bob", name, "8080"); got != "bob--ticket123456-review-the-quarterly-report-an-35171436--8080" {
		t.Errorf("pinned label %q", got)
	}
}

func TestCheckTunnel(t *testing.T) {
	if err := CheckTunnel("Alice", "demo"); err != nil {
		t.Errorf("a short tunnel refused: %v", err)
	}
	user := strings.Repeat("u", 24)
	fits := strings.Repeat("n", MaxLen-len(user)-2)
	if err := CheckTunnel(user, fits); err != nil {
		t.Errorf("a tunnel of exactly %d characters refused: %v", MaxLen, err)
	}
	err := CheckTunnel(user, fits+"x")
	if err == nil || !strings.Contains(err.Error(), "at most 37 characters") {
		t.Errorf("a tunnel one character too long: %v", err)
	}
}

func TestDefaultLabel(t *testing.T) {
	if got := DefaultLabel("Alice", "Web-App"); got != "alice--web-app" {
		t.Errorf("short label: %q", got)
	}
	long := "Ticket123456-review-the-quarterly-report-and-sign-off-the-plan"
	for _, user := range []string{"bob", strings.Repeat("u", 30)} {
		got := DefaultLabel(user, long)
		if len(got) > MaxLen {
			t.Errorf("%s: %d characters: %q", user, len(got), got)
		}
		parts := strings.Split(got, "--")
		if len(parts) != 2 || parts[0] != user || !Matches(parts[1], long) {
			t.Errorf("%s: the label does not split into user and the shortened name: %q", user, got)
		}
	}
	exact := strings.Repeat("a", MaxLen-len("bob--"))
	if got := DefaultLabel("bob", exact); got != "bob--"+exact {
		t.Errorf("a label of exactly %d characters was changed: %q", MaxLen, got)
	}
}

func TestUserLabel(t *testing.T) {
	if got := UserLabel("Web-App", ""); got != "web-app" {
		t.Errorf("default port label: %q", got)
	}
	if got := UserLabel("Web-App", "8080"); got != "web-app--8080" {
		t.Errorf("port label: %q", got)
	}
	// A name of 64 characters, the most a name may be, does not fit alone.
	long := "A-name-of-sixty-four-characters-which-is-the-most-a-name-may-be"
	long += "x"
	if got := UserLabel(long, ""); len(got) > MaxLen || !Matches(got, long) {
		t.Errorf("long name, default port: %q", got)
	}
	got := UserLabel(long, "65535")
	parts := strings.Split(got, "--")
	if len(got) > MaxLen || len(parts) != 2 || parts[1] != "65535" || !Matches(parts[0], long) {
		t.Errorf("long name with a port: %q", got)
	}
}

func TestUserSubdomain(t *testing.T) {
	for user, want := range map[string]bool{
		"alice":                 true,
		"Alice-2":               true,
		"alice.smith":           false,
		"":                      false,
		strings.Repeat("u", 63): true,
		strings.Repeat("u", 64): false,
	} {
		if got := UserSubdomain(user); got != want {
			t.Errorf("UserSubdomain(%q) = %v, want %v", user, got, want)
		}
	}
}

// A username with a dot is written without one, in a form no username has.
func TestUserPart(t *testing.T) {
	// Pinned: the web interface and the MCP tools make the same.
	for in, want := range map[string]string{
		"john-smith":          "john-smith",
		"John.Smith":          "0-john-smith-f10b01a9",
		"0-john-smith-000000": "0-john-smith-000000",
	} {
		if got := UserPart(in); got != want {
			t.Errorf("UserPart(%q) = %q, want %q", in, got, want)
		}
	}

	long := "Ticket123456-review-the-quarterly-report-and-sign-off-the-plan"
	seen := map[string]string{}
	for _, user := range []string{"john.smith", "john-.smith", "john.-smith", "john.smith.", "j.o.h.n", "a.b", strings.Repeat("a", 23) + "." + strings.Repeat("b", 40), strings.Repeat("a", 64)[:62] + ".c"} {
		part := UserPart(user)
		if other, ok := seen[part]; ok {
			t.Errorf("%s and %s are both %s", user, other, part)
		}
		seen[part] = user
		if strings.ContainsAny(part, ".") || !DottedUser(part) {
			t.Errorf("%s is %s", user, part)
		}
		for _, port := range []string{"65535", "vnc", "code"} {
			got := Label(user, long, port)
			parts := strings.Split(got, "--")
			if len(got) > MaxLen || len(parts) != 3 || parts[0] != part || !Matches(parts[1], long) || parts[2] != port {
				t.Errorf("%s, %s: label %s", user, port, got)
			}
		}
		if got := DefaultLabel(user, long); len(got) > MaxLen || len(strings.Split(got, "--")) != 2 {
			t.Errorf("%s: default label %s", user, got)
		}
	}

	// What a username can be never has the form of one written this way.
	for _, user := range []string{"john-smith", "john-smith-f10b01a9", "o-john-smith-f10b01a9"} {
		if DottedUser(user) || UserPart(user) != user {
			t.Errorf("%s was taken for a username with a dot", user)
		}
	}
	if validate.Username("0-john-smith-f10b01a9") {
		t.Error("a username can start with 0-, so one could be taken for another's")
	}
}
