package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/util/rest"
)

var (
	forwardClient     *rest.HTTPClient
	forwardClientOnce sync.Once
)

// getForwardClient returns a shared HTTP client for forwarding requests
func getForwardClient() *rest.HTTPClient {
	forwardClientOnce.Do(func() {
		// Create client with insecureSkipVerify=true for internal cluster communication
		client, err := rest.NewClient("http://localhost", "", true)
		if err != nil {
			log.Fatal("failed to create forward client: ", err)
		}
		client.SetTimeout(30 * time.Second)
		forwardClient = client
	})
	return forwardClient
}

// NodeAPIEndpoint resolves a cluster node's public API base URL (e.g.
// "https://knot-node-2:8443") from its gossip metadata, falling back to the
// advertised gossip address. Returns an error when the node is unknown or
// advertises nothing usable.
func NodeAPIEndpoint(nodeId string) (string, error) {
	transport := GetTransport()
	if transport == nil {
		return "", errors.New("cluster not available")
	}

	// Get the node from gossip
	nodes := transport.Nodes()
	if nodes == nil {
		return "", errors.New("cluster not available")
	}

	var targetNode string
	for _, node := range nodes {
		if node.ID.String() == nodeId {
			// The node's own public URL, advertised in metadata, is the
			// authoritative API endpoint and works for any gossip transport.
			targetNode = node.Metadata.GetString("api_endpoint")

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
		return "", errors.New("target node not found in cluster or does not advertise an API endpoint (set server.url on it)")
	}

	// Normalise: scheme and host only, no trailing slash or path.
	if u, err := url.Parse(targetNode); err == nil && u.Host != "" {
		targetNode = u.Scheme + "://" + u.Host
	}

	return targetNode, nil
}

// ForwardToNode forwards an HTTP request to another node in the cluster
func ForwardToNode(w http.ResponseWriter, r *http.Request, nodeId string) error {
	targetNode, err := NodeAPIEndpoint(nodeId)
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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, r.Method, targetNode+r.URL.Path, bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}

	// Forward all headers from original request, replacing auth with cluster credentials
	for key, values := range r.Header {
		if strings.EqualFold(key, "Authorization") || strings.EqualFold(key, "Cookie") {
			continue
		}
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	cfg := config.GetServerConfig()
	req.Header.Set("X-Cluster-Key", cfg.Cluster.Key)
	req.Header.Del("X-Cluster-Space-Id")
	req.Header.Del("X-Cluster-Space-Cli")
	req.Header.Del("X-Cluster-Space-Restricted")
	if user, ok := r.Context().Value("user").(*model.User); ok && user != nil {
		req.Header.Set("X-Cluster-User-Id", user.Id)
		setClusterSpaceHeaders(req.Header, r)
	}

	// Forward request using shared HTTP client
	client := getForwardClient()
	resp, err := client.HTTPClient.Do(req)
	if err != nil {
		log.WithError(err).Error("failed to forward request to node")
		return err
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
