package service

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/util/rest"
)

// relayTransport carries what one server sends another, over HTTP/1.1 so
// websockets can use it too. TLS isn't verified. The calls are few and may take
// minutes, so none is sent on an old connection that may have died.
var relayTransport = &http.Transport{
	DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
	TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
	TLSHandshakeTimeout: 10 * time.Second,
	DisableKeepAlives:   true,
}

// RelayForwarded deals with a request that another server forwarded for a
// node other than this one, and reports whether r was one. Servers of another
// zone only have the URL this zone's share, so its balancer may give this
// server a request for another: that one is called at its direct address, and
// can't pass it on again. The node is the one the request names, whatever this
// server's own records say.
func RelayForwarded(w http.ResponseWriter, r *http.Request) bool {
	nodeId, final := forwardedTo(r)
	if nodeId == "" || nodeId == localNodeId() {
		return false
	}

	endpoint, err := NodeAPIEndpoint(nodeId)
	var refused *NodeForwardError
	if final || (err != nil && !errors.As(err, &refused)) || (err == nil && endpoint.Host == "") {
		name := endpoint.name
		if name == "" {
			name = nodeId
		}
		err = &NodeForwardError{http.StatusConflict, fmt.Sprintf("this was forwarded for server %s, but reached server %s: check server.cluster.direct_url and server.url on both", name, config.GetServerConfig().Hostname)}
	}
	if err == nil {
		var target *url.URL
		if target, err = url.Parse(endpoint.URL); err == nil {
			relayTo(w, r, endpoint, target)
			return true
		}
	}
	log.WithError(err).Error("failed to pass on a forwarded request", "node", nodeId)
	WriteForwardError(w, r, err)
	return true
}

func relayTo(w http.ResponseWriter, r *http.Request, endpoint NodeEndpoint, target *url.URL) {
	proxy := &httputil.ReverseProxy{
		Transport:     relayTransport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = endpoint.Host
			// The client's address, for the audit log
			for _, key := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if values := pr.In.Header.Values(key); len(values) > 0 {
					pr.Out.Header[key] = values
				}
			}
			endpoint.SetHeaders(pr.Out.Header)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.WithError(err).Error("failed to pass on a forwarded request", "node", endpoint.id)
			WriteForwardError(w, r, endpoint.CallError(err))
		},
	}
	proxy.ServeHTTP(w, r)
}

// WriteForwardError answers a request that could not be forwarded to the node
// it is for.
func WriteForwardError(w http.ResponseWriter, r *http.Request, err error) {
	status, message := http.StatusInternalServerError, "Failed to forward request"
	var refused *NodeForwardError
	if errors.As(err, &refused) {
		status, message = refused.Status, refused.Message
	}
	rest.WriteResponse(status, w, r, struct {
		Error string `json:"error" msgpack:"error"`
	}{message})
}
