package agent_server

import (
	"context"
	"errors"
	"fmt"
	"github.com/paularlott/gossip"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/agentapi/relay"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/util/audit"
)

// Egress for restricted spaces. The agent in a restricted space runs an HTTP
// and SOCKS5 proxy on 127.0.0.1 and asks for each outbound connection over
// its link with CmdEgressConnect. Every decision is made here: the agent is
// inside the space being contained and is not trusted.

const (
	// maxEgressPerSpace caps a space's concurrent egress connections.
	maxEgressPerSpace = 64
	// maxEgressTotal caps this server's egress connections, all spaces.
	maxEgressTotal = 4096
	// egressIdleTimeout closes an egress connection nothing has moved over
	// for this long.
	egressIdleTimeout = 15 * time.Minute
	// egressDialTimeout bounds resolving and connecting.
	egressDialTimeout = 10 * time.Second
)

// Reasons sent back into the space. They are deliberately general: the
// detail (resolved addresses, dial errors) goes to the server log and the
// audit log only, so the proxy cannot be used to map the network.
const (
	denyInvalid       = "invalid destination"
	denyNotRestricted = "space is not restricted"
	denyPolicy        = "egress policy unavailable"
	denyNotListed     = "not on the template's network allow list"
	denyRestricted    = "destination not allowed"
	denyResolve       = "cannot resolve host"
	denyConnect       = "cannot connect to destination"
	denyTooMany       = "too many concurrent egress connections"
)

var (
	egressActiveMu    sync.Mutex
	egressActive      = map[string]int{} // by space id
	egressActiveTotal int

	egressAuditor = &egress.Auditor{Sink: auditEgress}
)

func init() {
	RegisterStreamHandler(byte(msg.CmdEgressConnect), handleEgressConnect)
	egressAuditor.Start()
}

// egressPolicyForSpace returns the egress policy of a relayed session's
// space, or nil for a session that did not come through the relay: only a
// restricted space's agent does, and for any other space the proxy would
// be a route through the server into its networks. The allowlist is read
// from the space's resolved spec on every connection, so a template or
// custom field edit applies at once; a space whose template no longer
// restricts it gets nothing but the knot server until it restarts.
func egressPolicyForSpace(session *Session) (*egress.Policy, error) {
	if !session.ViaRelay {
		return nil, nil
	}
	space, err := database.GetInstance().GetSpace(session.Id)
	if err != nil || space == nil {
		return nil, fmt.Errorf("unknown space")
	}
	return service.RestrictedOrNone(space).Policy()
}

// agentListenerDetail is the log and audit detail when a space asks for an
// agent listener, by name or by address.
const agentListenerDetail = "an agent listener is reached through the relay, not the proxy"

// hostPort is a lower-case host (name or IP literal) and a port.
type hostPort struct {
	host string
	port uint16
}

// agentEndpoints returns the agent endpoints of this server and of the
// cluster's members, as configured ("host:port", or "srv+name" for an SRV
// lookup). A variable so tests can replace it.
var agentEndpoints = func() []string {
	endpoints := []string{}
	if cfg := config.GetServerConfig(); cfg != nil {
		endpoints = append(endpoints, cfg.AgentEndpoint)
	}
	if t := service.GetTransport(); t != nil {
		endpoints = append(endpoints, t.GetAgentEndpoints()...)
	}
	return endpoints
}

// agentEndpointHostPorts returns agentEndpoints as hosts and ports. SRV
// endpoints carry no port and are skipped; this server's own listener is
// still recognised by address (see isAgentListenerAddress).
func agentEndpointHostPorts() []hostPort {
	var out []hostPort
	for _, ep := range agentEndpoints() {
		h, p, err := net.SplitHostPort(strings.TrimPrefix(strings.ToLower(ep), "srv+"))
		if err != nil {
			continue
		}
		port, err := strconv.ParseUint(p, 10, 16)
		if err != nil {
			continue
		}
		out = append(out, hostPort{host: strings.TrimSuffix(h, "."), port: uint16(port)})
	}
	return out
}

// isAgentEndpoint reports whether host:port names the agent listener of
// this server or of a cluster member. A restricted space must reach those
// only through the relay, which marks its connections as restricted;
// reaching one through the proxy (when it shares the server URL's host and
// port, or is on the allowlist) would register an unmarked session. This
// matches by name; decideEgress also refuses an allowed name or address
// that turns out to be an agent listener's address (isAgentListenerAddress).
func isAgentEndpoint(host string, port uint16) bool {
	for _, ep := range agentEndpointHostPorts() {
		if ep.host == host && ep.port == port {
			return true
		}
	}
	return false
}

// ownInterfaceIPs returns this host's interface addresses, loopback
// included. A variable so tests can replace it.
var ownInterfaceIPs = func() []net.IP {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		switch v := a.(type) {
		case *net.IPNet:
			ips = append(ips, v.IP)
		case *net.IPAddr:
			ips = append(ips, v.IP)
		}
	}
	return ips
}

// isOwnIP reports whether a connection to ip would reach this host: a
// loopback or unspecified address (0.0.0.0 and :: connect to the local
// host), or one of its interface addresses.
func isOwnIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsUnspecified() {
		return true
	}
	for _, own := range ownInterfaceIPs() {
		if own.Equal(ip) {
			return true
		}
	}
	return false
}

// listenPort returns the port of a listen address (":3000",
// "0.0.0.0:3000", "[::]:3000" or a bare "3000"), or 0.
func listenPort(addr string) uint16 {
	addr = strings.TrimSpace(addr)
	if _, p, err := net.SplitHostPort(addr); err == nil {
		addr = p
	}
	p, err := strconv.ParseUint(addr, 10, 16)
	if err != nil {
		return 0
	}
	return uint16(p)
}

// anyIPIn reports whether any of ips is one of set.
func anyIPIn(ips, set []net.IP) bool {
	for _, ip := range ips {
		for _, s := range set {
			if ip.Equal(s) {
				return true
			}
		}
	}
	return false
}

// endpointsResolveTo reports whether one of endpoints whose port is port
// names, or resolves to, any of ips. Endpoints on other ports are not
// looked up. A lookup that fails counts as no match: this only adds
// protection on top of the allowlist, which already allowed the address.
func endpointsResolveTo(ctx context.Context, endpoints []hostPort, ips []net.IP, port uint16, lookup func(ctx context.Context, host string) ([]net.IP, error)) bool {
	for _, ep := range endpoints {
		if ep.host == "" || ep.port != port {
			continue
		}
		if ip := net.ParseIP(ep.host); ip != nil {
			if anyIPIn(ips, []net.IP{ip}) {
				return true
			}
			continue
		}
		if resolved, err := lookup(ctx, ep.host); err == nil && anyIPIn(ips, resolved) {
			return true
		}
	}
	return false
}

// isKnotServerAddress reports whether connecting to any of ips on port
// would reach a knot server's HTTP listener: this server's (one of this
// host's own addresses on the port it listens on, or the port of its URL,
// which a reverse proxy on this host may forward to it), or the address
// this server's URL or a zone member's URL resolves to, on that URL's port.
// isKnotServerURL matches by name only; without this, an allowlist entry
// naming the server's address (127.0.0.1:3000, the host's IP, or another
// name for it) would be dialled to the public listener, where a request is
// judged by its credential alone and not as the restricted space's.
//
// The check is by address, so it errs towards serving knot in process: an
// unrelated service on the same port of another of this host's addresses
// is unreachable from a restricted space. A sibling site behind a shared
// ingress (same address and port, picked by SNI or Host) cannot be told
// apart by address and is not detected.
func isKnotServerAddress(ctx context.Context, ips []net.IP, port uint16, lookup func(ctx context.Context, host string) ([]net.IP, error)) bool {
	cfg := config.GetServerConfig()
	if cfg == nil {
		return false
	}
	urlHost, urlPort := urlHostPort(cfg.URL)
	if port == listenPort(cfg.Listen) || port == urlPort {
		for _, ip := range ips {
			if isOwnIP(ip) {
				return true
			}
		}
	}
	endpoints := []hostPort{{host: urlHost, port: urlPort}}
	for _, ep := range clusterAPIEndpoints() {
		h, p := urlHostPort(ep)
		endpoints = append(endpoints, hostPort{host: h, port: p})
	}
	return endpointsResolveTo(ctx, endpoints, ips, port, lookup)
}

// isAgentListenerAddress reports whether connecting to any of ips on port
// would reach an agent listener: this server's (one of this host's own
// addresses on its agent listen port), or the address an agent endpoint of
// this server or a cluster member resolves to, on that endpoint's port.
// isAgentEndpoint is the by-name check.
func isAgentListenerAddress(ctx context.Context, ips []net.IP, port uint16, lookup func(ctx context.Context, host string) ([]net.IP, error)) bool {
	if cfg := config.GetServerConfig(); cfg != nil && port == listenPort(cfg.ListenAgent) {
		for _, ip := range ips {
			if isOwnIP(ip) {
				return true
			}
		}
	}
	return endpointsResolveTo(ctx, agentEndpointHostPorts(), ips, port, lookup)
}

// validEgressHost reports whether host is a DNS name (letters, digits,
// '-', '_' and dots) or an IP literal. Anything else is refused before it
// reaches the policy or a resolver.
func validEgressHost(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	if net.ParseIP(host) != nil {
		return true
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		for _, c := range label {
			switch {
			case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
			default:
				return false
			}
		}
	}
	return true
}

// serverURLHostPort is the knot server's own URL as host and port; it is
// always reachable from a restricted space, so file storage, MCP and
// scripts can call the API.
func serverURLHostPort() (string, uint16) {
	cfg := config.GetServerConfig()
	if cfg == nil {
		return "", 0
	}
	return urlHostPort(cfg.URL)
}

// urlHostPort returns a URL's lower-case host and its port (the scheme's
// default when none is given), or "", 0.
func urlHostPort(raw string) (string, uint16) {
	if raw == "" {
		return "", 0
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", 0
	}
	port := u.Port()
	if port == "" {
		if strings.EqualFold(u.Scheme, "https") {
			port = "443"
		} else {
			port = "80"
		}
	}
	p, err := strconv.Atoi(port)
	if err != nil {
		return "", 0
	}
	return strings.ToLower(u.Hostname()), uint16(p)
}

// clusterAPIEndpoints returns the URLs of the alive members of this
// server's zone (their api_endpoint gossip metadata). A space's KNOT_SERVER
// is the URL of the server that started it, but its agent's egress may be
// served by any server it is connected to.
var clusterAPIEndpoints = func() []string {
	t := service.GetTransport()
	cfg := config.GetServerConfig()
	if t == nil || cfg == nil {
		return nil
	}
	var out []string
	for _, n := range t.Nodes() {
		if n.GetObservedState() != gossip.NodeAlive || n.Metadata.GetString("zone") != cfg.Zone {
			continue
		}
		if ep := n.Metadata.GetString("api_endpoint"); ep != "" {
			out = append(out, ep)
		}
	}
	return out
}

// isKnotServerURL reports whether host:port is this server's URL or that
// of a member of its zone. Such connections are served in process by this
// server's API, which answers as any server of the cluster would; they are
// never dialled.
func isKnotServerURL(host string, port uint16) bool {
	if h, p := serverURLHostPort(); h != "" && host == h && port == p {
		return true
	}
	for _, ep := range clusterAPIEndpoints() {
		if h, p := urlHostPort(ep); h != "" && host == h && port == p {
			return true
		}
	}
	return false
}

func acquireEgressSlot(spaceId string) bool {
	egressActiveMu.Lock()
	defer egressActiveMu.Unlock()
	if egressActive[spaceId] >= maxEgressPerSpace || egressActiveTotal >= maxEgressTotal {
		return false
	}
	egressActive[spaceId]++
	egressActiveTotal++
	return true
}

func releaseEgressSlot(spaceId string) {
	egressActiveMu.Lock()
	defer egressActiveMu.Unlock()
	egressActive[spaceId]--
	egressActiveTotal--
	if egressActive[spaceId] <= 0 {
		delete(egressActive, spaceId)
	}
}

// auditEgress writes an aggregated egress decision to the audit log. It
// is recorded by the server that made the decision, so needs no leader
// gating.
func auditEgress(e egress.AuditEntry) {
	props := map[string]interface{}{
		"space_id":   e.SpaceId,
		"space_name": e.SpaceName,
		"allowed":    e.Allowed,
		"count":      e.Count,
	}
	if !e.Overflow {
		props["host"] = e.Host
		props["port"] = e.Port
	}
	if e.Reason != "" {
		props["reason"] = e.Reason
	}
	if e.Summary {
		props["window_seconds"] = int(e.Window.Seconds())
	}
	actor := e.User
	if actor == "" {
		actor = e.SpaceName
	}
	if err := audit.Log(actor, model.AuditActorTypeUser, model.AuditEventSpaceEgress, e.Details(), &props); err != nil {
		log.WithGroup("egress").WithError(err).Debug("recording egress audit entry")
	}
}

// egressTarget is where an allowed connection goes.
type egressTarget struct {
	addrs     []string // host:port to try in order
	rule      string   // what allowed it
	inProcess bool     // the knot server URL: served by this server's own HTTP handler, never dialled
}

// decideEgress applies the policy to host:port: the knot server's own URL
// is always allowed and served in process (egress_server.go), never
// dialled; anything else must match an allowlist entry and, once resolved
// here, be a public address unless the entry names the address. An allowed
// address that is an agent listener is refused, and one that is a knot
// server's HTTP listener is served in process like the URL. It returns the
// addresses to dial, or the reason for the space and the detail for the log.
func decideEgress(ctx context.Context, policy *egress.Policy, host string, port uint16, lookup func(ctx context.Context, host string) ([]net.IP, error)) (*egressTarget, string, string) {
	portStr := strconv.Itoa(int(port))
	if isKnotServerURL(host, port) {
		return &egressTarget{inProcess: true, rule: "knot server URL (served in process)"}, "", ""
	}

	entry, ok := policy.Match(host, port)
	if !ok {
		return nil, denyNotListed, ""
	}

	var ips []net.IP
	if entry.IP != nil {
		ips = []net.IP{entry.IP}
	} else {
		var err error
		ips, err = lookup(ctx, host)
		if err != nil || len(ips) == 0 {
			detail := "no addresses"
			if err != nil {
				detail = err.Error()
			}
			return nil, denyResolve, detail
		}
	}

	var allowed []net.IP
	var addrs []string
	var refused []string
	for _, ip := range ips {
		if egress.AllowedAddress(entry, ip) {
			allowed = append(allowed, ip)
			addrs = append(addrs, net.JoinHostPort(ip.String(), portStr))
		} else {
			refused = append(refused, ip.String())
		}
	}
	if len(addrs) == 0 {
		return nil, denyRestricted, "resolves only to restricted addresses: " + strings.Join(refused, ", ")
	}

	// The name checks (isAgentEndpoint, isKnotServerURL) are repeated on the
	// addresses that would be dialled, so another name or the address
	// itself on the allowlist is no way round them. An agent listener is
	// refused; a knot server's HTTP listener is served in process, as its
	// URL is, rather than dialled to where only the credential is judged.
	if isAgentListenerAddress(ctx, allowed, port, lookup) {
		return nil, denyRestricted, agentListenerDetail
	}
	if isKnotServerAddress(ctx, allowed, port, lookup) {
		return &egressTarget{inProcess: true, rule: "knot server address (served in process)"}, "", ""
	}
	return &egressTarget{addrs: addrs, rule: entry.String()}, "", ""
}

func lookupIPs(ctx context.Context, host string) ([]net.IP, error) {
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		ips = append(ips, a.IP)
	}
	return ips, nil
}

func handleEgressConnect(stream net.Conn, session *Session) {
	logger := log.WithGroup("egress")

	stream.SetReadDeadline(time.Now().Add(30 * time.Second))
	var req msg.EgressConnect
	if err := msg.ReadMessageLimit(stream, &req, 5*time.Second, msg.MaxSmallMessageSize); err != nil {
		oversizedLimit.Log(logger.WithError(err).Warn, "unreadable egress request", session.Id,
			"reading egress request", "space_id", session.Id)
		return
	}
	stream.SetReadDeadline(time.Time{})
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(req.Host), "."))

	decision := egress.Decision{SpaceId: session.Id, SpaceName: session.SpaceName, User: session.Username, Host: host, Port: req.Port}

	// deny answers the space with a general reason and keeps the detail
	// for the log and audit.
	deny := func(reason, detail string) {
		// The audit records every refusal; the log is rate limited, as
		// a space can ask as fast as it likes.
		oversizedLimit.Log(logger.Warn, "egress denied", session.Id, "egress denied", "space_id", session.Id, "space", session.SpaceName, "user", session.Username,
			"host", host, "port", req.Port, "reason", reason, "detail", detail)
		decision.Reason = reason
		if detail != "" {
			decision.Reason = reason + ": " + detail
		}
		egressAuditor.Record(decision)
		msg.WriteMessage(stream, &msg.EgressConnectResponse{Allowed: false, Error: reason})
	}

	if req.Port == 0 || !validEgressHost(host) {
		deny(denyInvalid, "")
		return
	}

	policy, err := egressPolicyForSpace(session)
	if err != nil {
		deny(denyPolicy, err.Error())
		return
	}
	if policy == nil {
		deny(denyNotRestricted, "")
		return
	}

	if !acquireEgressSlot(session.Id) {
		deny(denyTooMany, "")
		return
	}
	defer releaseEgressSlot(session.Id)

	ctx, cancel := context.WithTimeout(context.Background(), egressDialTimeout)
	defer cancel()

	if isAgentEndpoint(host, req.Port) {
		deny(denyRestricted, agentListenerDetail)
		return
	}

	target, reason, detail := decideEgress(ctx, policy, host, req.Port, lookupIPs)
	if target == nil {
		deny(reason, detail)
		return
	}

	if target.inProcess {
		api := getInProcessAPI()
		if api == nil {
			deny(denyConnect, "the in-process API server is not running")
			return
		}
		logger.Debug("egress to the knot server URL, served in process", "space_id", session.Id, "space", session.SpaceName, "user", session.Username)
		// Not recorded as Space Egress: this is the knot server itself
		// (API calls, and port forwards set up from outside the space), not
		// network access; what it does is audited where it is done.
		if err := msg.WriteMessage(stream, &msg.EgressConnectResponse{Allowed: true}); err != nil {
			return
		}
		if err := api.serve(stream, session.Id); err != nil {
			logger.WithError(err).Debug("in-process API connection", "space_id", session.Id)
		}
		return
	}

	// Dial the checked addresses themselves, so the name cannot be
	// re-resolved to somewhere else.
	var upstream net.Conn
	var dialErrs []error
	for _, addr := range target.addrs {
		upstream, err = (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		if err == nil {
			break
		}
		dialErrs = append(dialErrs, err)
	}
	if upstream == nil {
		deny(denyConnect, errors.Join(dialErrs...).Error())
		return
	}

	// The audit aggregates allowed connections; the log is rate limited per
	// space and host, as a space can open them as fast as it likes.
	oversizedLimit.Log(logger.Info, "egress allowed", session.Id+"/"+host, "egress allowed", "space_id", session.Id, "space", session.SpaceName, "user", session.Username,
		"host", host, "port", req.Port, "addr", upstream.RemoteAddr().String(), "rule", target.rule)
	decision.Allowed = true
	decision.Reason = target.rule
	egressAuditor.Record(decision)

	if err := msg.WriteMessage(stream, &msg.EgressConnectResponse{Allowed: true}); err != nil {
		upstream.Close()
		return
	}
	relay.Pipe(stream, upstream, egressIdleTimeout)
}
