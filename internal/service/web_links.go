package service

import (
	"strconv"
	"strings"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util/hostlabel"
)

// UserSubdomainsFor says whether the per-user web hosts,
// <space>.<user>.<user domain>, apply to a user: the server serves them
// to everyone, or to members of the configured group, and the username is
// a DNS label of its own that does not clash with another of the server's
// domains. Group membership is read on each call, so a change applies at
// once.
func UserSubdomainsFor(user *model.User) bool {
	cfg := config.GetServerConfig()
	if user == nil || !cfg.UserSubdomainsEnabled() || !hostlabel.UserSubdomain(user.Username) || cfg.UserDomainClash(user.Username) {
		return false
	}
	if cfg.UserSubdomains == config.UserSubdomainsOn {
		return true
	}
	return userInGroupNamed(user, cfg.UserSubdomains)
}

// userInGroupNamed says whether a user is a member of the group with the
// given name.
func userInGroupNamed(user *model.User, name string) bool {
	if name == "" || len(user.Groups) == 0 {
		return false
	}
	groups, err := database.GetInstance().GetGroups()
	if err != nil {
		return false
	}
	for _, g := range groups {
		if g == nil || g.IsDeleted || !strings.EqualFold(g.Name, name) {
			continue
		}
		for _, id := range user.Groups {
			if id == g.Id {
				return true
			}
		}
	}
	return false
}

// GroupNameExists says whether there is a group with the given name, in any
// case.
func GroupNameExists(name string) (bool, error) {
	groups, err := database.GetInstance().GetGroups()
	if err != nil {
		return false, err
	}
	for _, g := range groups {
		if g != nil && !g.IsDeleted && strings.EqualFold(g.Name, name) {
			return true, nil
		}
	}
	return false, nil
}

// DefaultWebPort is the port a space's default web host, <user>--<space>,
// serves: the template's web port marked default, else its first web port.
// A template that declares no web ports leaves it to the agent: the first
// http port it was started with, or, from an agent that does not report
// one, its only web port. Empty when there is none. Callers check the port
// is one the agent serves.
func DefaultWebPort(tmpl *model.Template, agentDefault string, httpPorts map[string]string) string {
	if tmpl != nil {
		if port, ok := tmpl.DefaultWebPort(); ok {
			return strconv.Itoa(int(port))
		}
	}
	if agentDefault != "" {
		return agentDefault
	}
	if len(httpPorts) == 1 {
		for port := range httpPorts {
			return port
		}
	}
	return ""
}

// WebLinks builds the URLs of a user's spaces' web ports under the wildcard
// domain, or in the per-user form when it applies to the user.
type WebLinks struct {
	user    string
	suffix  string // the domain from its first dot, with any port
	PerUser bool
}

// NewWebLinks returns the builder for the spaces of owner. Its Enabled is
// false when no wildcard domain is set.
func NewWebLinks(owner *model.User) WebLinks {
	cfg := config.GetServerConfig()
	if owner == nil || cfg == nil || cfg.WildcardDomain == "" {
		return WebLinks{}
	}
	perUser := UserSubdomainsFor(owner)
	domain := cfg.WildcardDomain
	if perUser {
		domain = cfg.PerUserDomain()
	}
	suffix := strings.TrimPrefix(domain, "*")
	if !strings.HasPrefix(suffix, ".") {
		suffix = "." + suffix
	}
	return WebLinks{user: owner.Username, suffix: suffix, PerUser: perUser}
}

// Enabled says whether the builder makes URLs at all.
func (l WebLinks) Enabled() bool {
	return l.user != "" && l.suffix != ""
}

// Host is the first labels of the host for a space, alt name or pool and a
// port, or its default web port when port is empty.
func (l WebLinks) Host(name, port string) string {
	if l.PerUser {
		return hostlabel.UserLabel(name, port) + "." + strings.ToLower(l.user)
	}
	if port == "" {
		return hostlabel.DefaultLabel(l.user, name)
	}
	return hostlabel.Label(l.user, name, port)
}

// URL is the https URL of a space's web port, or of its default web port
// when port is empty. Empty when the builder is not enabled.
func (l WebLinks) URL(name, port string) string {
	if !l.Enabled() {
		return ""
	}
	return "https://" + l.Host(name, port) + l.suffix
}

// SpaceRoutingName is the name a space's web hosts carry: its pool's name
// for a pool member, else its own.
func SpaceRoutingName(space *model.Space) string {
	if name := PoolNameForSpace(space); name != "" {
		return name
	}
	return space.Name
}

// SpaceTemplateURLs is the URLs of the http and https ports a space's
// template declares, by port name, and the URL of its default web port, in the form
// that applies to its owner. Both are empty without a wildcard domain.
func SpaceTemplateURLs(space *model.Space) (map[string]string, string) {
	urls := map[string]string{}
	db := database.GetInstance()
	owner, err := db.GetUser(space.UserId)
	if err != nil || owner == nil {
		return urls, ""
	}
	links := NewWebLinks(owner)
	if !links.Enabled() || space.TemplateId == "" {
		return urls, ""
	}
	tmpl, err := db.GetTemplate(space.TemplateId)
	if err != nil || tmpl == nil {
		return urls, ""
	}
	name := SpaceRoutingName(space)
	for _, port := range tmpl.Ports {
		if port.IsWeb() {
			urls[port.Name] = links.URL(name, strconv.Itoa(int(port.Port)))
		}
	}
	defaultURL := ""
	if _, ok := tmpl.DefaultWebPort(); ok {
		defaultURL = links.URL(name, "")
	}
	return urls, defaultURL
}

// SpaceWebLinks is what a space's API answer says of its web hosts: the
// default web port and its URL, and the URL of each web port the agent
// serves, keyed by port number. A running space's default port must be one
// its agent serves; a stopped one's comes from its template. agentDefault
// and running describe the agent's session.
func SpaceWebLinks(space *model.Space, owner *model.User, tmpl *model.Template, running bool, agentDefault string, httpPorts map[string]string) (links WebLinks, defaultPort, defaultURL string, urls map[string]string) {
	urls = map[string]string{}
	links = NewWebLinks(owner)
	if !links.Enabled() {
		return links, "", "", urls
	}
	name := SpaceRoutingName(space)
	if running {
		defaultPort = DefaultWebPort(tmpl, agentDefault, httpPorts)
		if _, ok := httpPorts[defaultPort]; !ok {
			defaultPort = ""
		}
	} else if tmpl != nil {
		if port, ok := tmpl.DefaultWebPort(); ok {
			defaultPort = strconv.Itoa(int(port))
		}
	}
	if defaultPort != "" {
		defaultURL = links.URL(name, "")
	}
	for port := range httpPorts {
		urls[port] = links.URL(name, port)
	}
	return links, defaultPort, defaultURL, urls
}
