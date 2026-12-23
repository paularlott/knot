package apiclient

import "context"

// ServerInfoResponse exposes server-wide configuration that clients (such as
// the VS Code extension) need but that is not user-specific.
type ServerInfoResponse struct {
	// FilesEnabled is whether this server has file storage turned on.
	FilesEnabled bool `json:"files_enabled" msgpack:"files_enabled"`
	// Version is the knot server version string.
	Version string `json:"version" msgpack:"version"`
	// WildcardDomain is the server's wildcard domain used to build space
	// web-port dev URLs (e.g. "*.knot.example.com"). Empty when not configured.
	WildcardDomain string `json:"wildcard_domain" msgpack:"wildcard_domain"`
	// UserDomain is the domain of per-user web hosts,
	// <space>.<user>.<user domain>, in the form of WildcardDomain, which it
	// is unless the server sets another. Empty when there are no such hosts.
	UserDomain string `json:"user_domain" msgpack:"user_domain"`
	// TunnelDomain is the server's tunnel domain as it is stored on the
	// running config — a dot-prefixed suffix (".tunnel.example.com") that
	// appends straight after a tunnel name. Empty when not configured.
	TunnelDomain string `json:"tunnel_domain" msgpack:"tunnel_domain"`
	// Clustered reports whether this server is running a gossip cluster (i.e.
	// a cluster advertise address is configured). Clients use it to decide
	// whether cluster-wide fan-out operations make sense.
	Clustered bool `json:"clustered" msgpack:"clustered"`
}

// GetServerInfo returns server-wide information.
func (c *ApiClient) GetServerInfo(ctx context.Context) (*ServerInfoResponse, int, error) {
	response := &ServerInfoResponse{}
	code, err := c.httpClient.Get(ctx, "/api/server-info", response)
	if err != nil {
		return nil, code, err
	}
	return response, code, nil
}
