package service

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/util"
	"github.com/paularlott/knot/internal/util/rest"
)

// forwardTimeout is how long another server has to answer. Stopping a space
// takes it up to 90 seconds: 60 for the shutdown script and 30 for the sync
// projects to send their changes.
const forwardTimeout = 2 * time.Minute

// forwardClient makes the calls to other servers.
var forwardClient = &http.Client{Transport: relayTransport}

// ForwardedHeader marks a request one server forwarded to another with the ID
// of the node it is for. Only when it reaches another server at a URL they
// share is it passed on, once: see RelayForwarded. It then ends in
// forwardedFinal, as it does when sent to a direct address to begin with. It
// counts only with the cluster key: see IsForwarded.
const (
	ForwardedHeader = "X-Cluster-Forwarded"
	forwardedFinal  = " final"
)

// IsForwarded reports whether another server of the cluster forwarded r.
func IsForwarded(r *http.Request) bool {
	cfg := config.GetServerConfig()
	return r.Header.Get(ForwardedHeader) != "" && cfg != nil && cfg.Cluster.Key != "" &&
		subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Cluster-Key")), []byte(cfg.Cluster.Key)) == 1
}

// forwardedTo returns the node a forwarded request is for, or "" when r isn't
// one, and whether it may not be passed on.
func forwardedTo(r *http.Request) (nodeId string, final bool) {
	if !IsForwarded(r) {
		return "", false
	}
	return strings.CutSuffix(r.Header.Get(ForwardedHeader), forwardedFinal)
}

// NodeForwardError is a request that can't be forwarded to the node it is
// for, though that node is in the cluster. The message is for the user.
type NodeForwardError struct {
	Status  int
	Message string
}

func (e *NodeForwardError) Error() string { return e.Message }

// NodeEndpoint is where to call another node of the cluster.
type NodeEndpoint struct {
	URL string // scheme and host
	// Host is the Host header to send, set when URL is the node's direct
	// address: its host routing only knows its server.url.
	Host string
	id   string
	name string
}

// SetHeaders marks h as forwarded to the node, with the cluster key.
func (e NodeEndpoint) SetHeaders(h http.Header) {
	mark := e.id
	if e.Host != "" {
		mark += forwardedFinal
	}
	h.Set("X-Cluster-Key", config.GetServerConfig().Cluster.Key)
	h.Set(ForwardedHeader, mark)
}

// CallError is the error to give the user when calling the node failed with
// err: for a direct address, what to check.
func (e NodeEndpoint) CallError(err error) error {
	// Not when it was the connection that timed out
	if op := (*net.OpError)(nil); errors.Is(err, context.DeadlineExceeded) && !(errors.As(err, &op) && op.Op == "dial") {
		return &NodeForwardError{http.StatusGatewayTimeout, fmt.Sprintf("server %s took too long to answer; it may still do as asked", e.name)}
	}
	if e.Host == "" {
		return &NodeForwardError{http.StatusInternalServerError, fmt.Sprintf("server %s did not answer at %s", e.name, e.URL)}
	}
	return &NodeForwardError{http.StatusInternalServerError, fmt.Sprintf("server %s did not answer at its direct address: its web port must be reachable from the other servers with the same URL, or server.cluster.direct_url set on it", e.name)}
}

// DialError is the error to give the user when a websocket to the node could
// not be opened: what the node answered, in resp, if it did.
func (e NodeEndpoint) DialError(resp *http.Response, err error) error {
	if resp == nil {
		return e.CallError(err)
	}
	body, _ := io.ReadAll(resp.Body) // the dialler keeps the start of it
	return errors.New(rest.NewHTTPError(resp.StatusCode, "", "", body).Message())
}

// ForwardEndpoint is NodeAPIEndpoint for forwarding r, which is refused when
// another server already forwarded it here.
func ForwardEndpoint(r *http.Request, nodeId string) (NodeEndpoint, error) {
	endpoint, err := NodeAPIEndpoint(nodeId)
	var refused *NodeForwardError
	if err != nil && !errors.As(err, &refused) {
		return endpoint, err
	}
	if IsForwarded(r) {
		return NodeEndpoint{}, &NodeForwardError{http.StatusConflict, fmt.Sprintf("this was forwarded to server %s, but belongs to server %s; if it has just moved, try again shortly", config.GetServerConfig().Hostname, endpoint.name)}
	}
	return endpoint, err
}

// NodeAPIEndpoint resolves where to call a cluster node from its gossip
// metadata: its public API base URL (e.g. "https://knot-node-2:8443"), falling
// back to the advertised gossip address, or its direct address when that URL
// is this server's too, as it may lead back here. Returns an error when the
// node is unknown or advertises nothing usable.
func NodeAPIEndpoint(nodeId string) (NodeEndpoint, error) {
	transport := GetTransport()
	if transport == nil {
		return NodeEndpoint{}, errors.New("cluster not available")
	}

	// Get the node from gossip
	nodes := transport.Nodes()
	if nodes == nil {
		return NodeEndpoint{}, errors.New("cluster not available")
	}

	var targetNode, name string
	for _, node := range nodes {
		if node.ID.String() == nodeId {
			// The node's own public URL, advertised in metadata, is the
			// authoritative API endpoint and works for any gossip transport.
			targetNode = node.Metadata.GetString("api_endpoint")
			if name = node.Metadata.GetString("hostname"); name == "" {
				name = nodeId
			}

			if ownURL := config.GetServerConfig().URL; util.SameServerURL(targetNode, ownURL) {
				direct := node.Metadata.GetString("direct_url")
				if direct == "" || util.SameServerURL(direct, ownURL) {
					return NodeEndpoint{id: nodeId, name: name}, &NodeForwardError{http.StatusInternalServerError, fmt.Sprintf("server %s has the same URL as this one, %s, and no other address to call it at: set server.cluster.direct_url on it", name, ownURL)}
				}
				u, err := url.Parse(targetNode)
				if err != nil {
					return NodeEndpoint{}, err
				}
				return NodeEndpoint{URL: direct, Host: u.Host, id: nodeId, name: name}, nil
			}

			// Fall back to the gossip advertise address, which doubles as the
			// API endpoint when the cluster uses the HTTP transport. Beware
			// that url.Parse on a scheme-less "host:port" treats the host as
			// the scheme, so require a parsed host before using it.
			if targetNode == "" {
				if addr := node.AdvertisedAddr(); addr != "" {
					if u, err := url.Parse(addr); err == nil && u.Host != "" {
						switch u.Scheme {
						case "http", "https":
							targetNode = u.Scheme + "://" + u.Host
						case "ws", "wss":
							targetNode = "http" + strings.TrimPrefix(u.Scheme, "w") + "://" + u.Host
						}
					}
				}
			}
			break
		}
	}

	if targetNode == "" {
		return NodeEndpoint{}, errors.New("target node not found in cluster or does not advertise an API endpoint (set server.url on it)")
	}

	// Normalise: scheme and host only, no trailing slash or path.
	if u, err := url.Parse(targetNode); err == nil && u.Host != "" {
		targetNode = u.Scheme + "://" + u.Host
	}

	return NodeEndpoint{URL: targetNode, id: nodeId, name: name}, nil
}

// ForwardToNode forwards an HTTP request to another node in the cluster
func ForwardToNode(w http.ResponseWriter, r *http.Request, nodeId string) error {
	endpoint, err := ForwardEndpoint(r, nodeId)
	if err != nil {
		return err
	}

	// Read request body
	var bodyBytes []byte
	if r.Body != nil {
		bodyBytes, _ = io.ReadAll(r.Body)
		r.Body.Close()
	}

	// Create forwarded request using shared REST client
	ctx, cancel := context.WithTimeout(context.Background(), forwardTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, r.Method, endpoint.URL+r.URL.RequestURI(), bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}

	req.Host = endpoint.Host // empty for the URL's own

	// Forward all headers from original request, replacing auth with cluster credentials
	for key, values := range r.Header {
		if strings.EqualFold(key, "Authorization") || strings.EqualFold(key, "Cookie") {
			continue
		}
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	endpoint.SetHeaders(req.Header)
	req.Header.Del("X-Cluster-Space-Id")
	req.Header.Del("X-Cluster-Space-Cli")
	req.Header.Del("X-Cluster-Space-Restricted")
	if user, ok := r.Context().Value("user").(*model.User); ok && user != nil {
		req.Header.Set("X-Cluster-User-Id", user.Id)
		setClusterSpaceHeaders(req.Header, r)
	}

	// Forward request using shared HTTP client
	resp, err := forwardClient.Do(req)
	if err != nil {
		log.WithError(err).Error("failed to forward request to node")
		return endpoint.CallError(err)
	}
	defer resp.Body.Close()

	// Copy response headers
	for key, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}

	// Copy status code
	w.WriteHeader(resp.StatusCode)

	// Copy response body
	io.Copy(w, resp.Body)

	return nil
}

// CallNode posts body to path on another node, for this server rather than a
// user, and reads the answer into reply. An answer other than 200 is an error.
func CallNode(nodeId, path string, body, reply any) error {
	endpoint, err := NodeAPIEndpoint(nodeId)
	if err != nil {
		return err
	}
	var data bytes.Buffer
	if err := rest.EncodeMsgPack(&data, body); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), forwardTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.URL+path, &data)
	if err != nil {
		return err
	}
	req.Host = endpoint.Host
	req.Header.Set("Content-Type", rest.ContentTypeMsgPack)
	req.Header.Set("Accept", rest.ContentTypeMsgPack)
	endpoint.SetHeaders(req.Header)

	resp, err := forwardClient.Do(req)
	if err != nil {
		log.WithError(err).Error("failed to call node", "node", nodeId)
		return endpoint.CallError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		said, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var refused struct {
			Error string `msgpack:"error"`
		}
		if rest.DecodeMsgPack(bytes.NewReader(said), &refused) != nil || refused.Error == "" {
			refused.Error = rest.NewHTTPError(resp.StatusCode, "", "", said).Message()
		}
		return &NodeForwardError{resp.StatusCode, fmt.Sprintf("server %s: %s", endpoint.name, refused.Error)}
	}
	return rest.DecodeMsgPack(resp.Body, reply)
}

// NodeOffline reports whether a node is out of the cluster, or not answering
// it.
func NodeOffline(nodeId string) bool {
	transport := GetTransport()
	if transport == nil {
		return true
	}

	node := transport.GetNodeByIDString(nodeId)
	return node == nil || node.GetObservedState() != gossip.NodeAlive
}

// SpaceServerLost reports whether a space is on another server that is offline
// or out of the cluster.
func SpaceServerLost(space *model.Space) bool {
	elsewhere, nodeId := ShouldForwardToNode(space.NodeId)
	return elsewhere && NodeOffline(nodeId)
}

// SpaceServerLostError is the error to give the user when a space can't be
// started as SpaceServerLost.
func SpaceServerLostError(nodeId string) error {
	return &NodeForwardError{http.StatusLocked, fmt.Sprintf("the space is on %s: wait for it to come back, or edit the space to choose another server, where it starts without what was on its volumes", lostServer(nodeId))}
}

// VolumeServerLostError is SpaceServerLostError for a volume.
func VolumeServerLostError(nodeId string) error {
	return &NodeForwardError{http.StatusLocked, fmt.Sprintf("the volume is on %s: wait for it to come back, or edit the volume to choose another server, where it starts empty", lostServer(nodeId))}
}

// SpaceStillRunningError is the error to give the user when a space can't be
// moved from a lost server as its agent still answers: it would run twice, and
// what is done in it there would be left behind.
func SpaceStillRunningError(nodeId string) error {
	name, _ := lostServerName(nodeId)
	return &NodeForwardError{http.StatusLocked, fmt.Sprintf("the space is still running on server %s, though knot there is offline: start knot on it again, or shut that machine down before choosing another server", name)}
}

func lostServer(nodeId string) string {
	name, known := lostServerName(nodeId)
	if known {
		return fmt.Sprintf("server %s, which is offline", name)
	}
	return fmt.Sprintf("server %s, which is no longer in the cluster", name)
}

// lostServerName returns a server's name, or its ID when it has none or has
// left the cluster, and whether it is in the cluster.
func lostServerName(nodeId string) (name string, known bool) {
	if transport := GetTransport(); transport != nil {
		if node := transport.GetNodeByIDString(nodeId); node != nil {
			if name := node.Metadata.GetString("hostname"); name != "" {
				return name, true
			}
			return nodeId, true
		}
	}
	return nodeId, false
}

// ShouldForwardToNode checks if a request should be forwarded to another node
func ShouldForwardToNode(nodeId string) (bool, string) {
	if nodeId == "" {
		return false, ""
	}

	// Get local node ID from database
	db := database.GetInstance()
	nodeIdCfg, err := db.GetCfgValue("node_id")
	if err != nil || nodeIdCfg == nil {
		return false, ""
	}

	if nodeIdCfg.Value == nodeId {
		return false, ""
	}

	return true, nodeId
}

// setClusterSpaceHeaders marks a request forwarded for a space's own
// credential with that space, so it keeps its limits on the other node,
// and with whether this node treats it as restricted: the other node may
// not know (the request came through the space's channel here, and its
// template may have dropped the block while it runs), so it takes this
// node's word, which the cluster key vouches for.
func setClusterSpaceHeaders(h http.Header, r *http.Request) {
	spaceId, _ := r.Context().Value("space_id").(string)
	if spaceId == "" {
		return
	}
	h.Set("X-Cluster-Space-Id", spaceId)
	if cli, _ := r.Context().Value("space_cli").(bool); cli {
		h.Set("X-Cluster-Space-Cli", "1")
	}
	if restricted, _ := r.Context().Value("space_restricted").(bool); restricted {
		h.Set("X-Cluster-Space-Restricted", "1")
	}
}
