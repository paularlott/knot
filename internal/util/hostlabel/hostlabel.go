// Package hostlabel makes the first label of a space's web hostnames,
// <user>--<name>--<port>, <user>--<name> for its default web port, or
// <name>--<port> and <name> under a per-user subdomain, fit the 63
// characters DNS allows a label: a longer label is never resolved, so the
// space could not be reached.
//
// A label that fits is the names as they are, lowercased. One that does
// not keeps as much of the space's, alt name's or pool's name as fits,
// then a hyphen and a hash of the whole name, which the proxy matches the
// name by. A username with a dot, which would add a label, is replaced by a
// form without one, see UserPart.
package hostlabel

import (
	"fmt"
	"hash/fnv"
	"strings"
)

// MaxLen is the most characters DNS allows in one label.
const MaxLen = 63

// hashLen is the length of the hash that ends a shortened name.
const hashLen = 8

// A username with a dot is written as dottedMark, up to maxDotted characters
// of it, a hyphen and its hash. Usernames start with a letter, so no one can
// have a username that is taken for another's written this way.
const (
	dottedMark = "0-"
	maxDotted  = 24
)

// UserPart is a username as a host's label holds it: lowercased, and one
// with a dot as a form that has none, john.smith as
// 0-john-smith-f10b01a9.
func UserPart(user string) string {
	user = strings.ToLower(user)
	if !strings.Contains(user, ".") {
		return user
	}
	// Runs of dots and hyphens become one hyphen, as "--" separates the
	// label's parts.
	name := strings.Join(strings.FieldsFunc(user, func(r rune) bool { return r == '.' || r == '-' }), "-")
	if len(name) > maxDotted {
		name = strings.TrimRight(name[:maxDotted], "-")
	}
	return dottedMark + name + "-" + Hash(user)
}

// DottedUser says whether part, the username in a host's label, stands for
// a username with a dot.
func DottedUser(part string) bool {
	return strings.HasPrefix(part, dottedMark) && Shortened(part)
}

// Label is the label of the host for a user's space, alt name or pool and
// a port, a number, "vnc" or "code".
func Label(user, name, port string) string {
	user, name, port = UserPart(user), strings.ToLower(name), strings.ToLower(port)
	full := user + "--" + name + "--" + port
	if len(full) <= MaxLen {
		return full
	}
	return user + "--" + short(name, MaxLen-len(user)-len(port)-4) + "--" + port
}

// DefaultLabel is the label of the host for the default web port of a
// user's space, alt name or pool: <user>--<name>.
func DefaultLabel(user, name string) string {
	user, name = UserPart(user), strings.ToLower(name)
	full := user + "--" + name
	if len(full) <= MaxLen {
		return full
	}
	return user + "--" + short(name, MaxLen-len(user)-2)
}

// UserLabel is the first label of a host under a user's own subdomain,
// <name>--<port>.<user>.<domain>, or just <name> for the default web port
// when port is empty.
func UserLabel(name, port string) string {
	name, port = strings.ToLower(name), strings.ToLower(port)
	if port == "" {
		if len(name) <= MaxLen {
			return name
		}
		return short(name, MaxLen)
	}
	full := name + "--" + port
	if len(full) <= MaxLen {
		return full
	}
	return short(name, MaxLen-len(port)-2) + "--" + port
}

// UserSubdomain says whether a username can be a DNS label of its own, as
// the per-user hosts <name>.<user>.<domain> need: no dot and at most 63
// characters.
func UserSubdomain(user string) bool {
	return user != "" && len(user) <= MaxLen && !strings.Contains(user, ".")
}

// short is name in at most max characters: as much of it as fits, then a
// hyphen and the hash of all of it. It keeps at least the first character,
// so a very long username can still leave a label too long.
func short(name string, max int) string {
	keep := min(max-hashLen-1, len(name))
	if keep < 1 {
		keep = 1
	}
	// The prefix never ends in a hyphen, so the label never holds "--"
	// inside the name, which separates its parts.
	return strings.TrimRight(name[:keep], "-") + "-" + Hash(name)
}

// Hash is the hash that ends name shortened: FNV-1a, 32 bits, of the name
// lowercased, in hex. The web interface and the MCP tools work it out the
// same way.
func Hash(name string) string {
	h := fnv.New32a()
	h.Write([]byte(strings.ToLower(name)))
	return fmt.Sprintf("%08x", h.Sum32())
}

// Shortened says whether part, the name in a host's label, has the shape
// of a shortened name: a prefix, a hyphen and a hash.
func Shortened(part string) bool {
	i := strings.LastIndexByte(part, '-')
	if i < 1 || len(part)-i-1 != hashLen {
		return false
	}
	for _, c := range part[i+1:] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Matches says whether part, the name in a host's label, is name
// shortened.
func Matches(part, name string) bool {
	part, name = strings.ToLower(part), strings.ToLower(name)
	if !Shortened(part) {
		return false
	}
	i := strings.LastIndexByte(part, '-')
	return part[i+1:] == Hash(name) && strings.HasPrefix(name, part[:i])
}

// CheckTunnel refuses a web tunnel whose host label, <user>--<name>, would
// be longer than DNS allows, so no one could reach it.
func CheckTunnel(user, name string) error {
	label := strings.ToLower(user + "--" + name)
	if len(label) <= MaxLen {
		return nil
	}
	return fmt.Errorf("tunnel name %s is too long: its address starts %s, %d characters, and DNS allows %d before the first dot; use a name of at most %d characters", name, label, len(label), MaxLen, max(MaxLen-len(user)-2, 0))
}
