package container

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/paularlott/knot/internal/util/netrestrictenv"
)

// Restricted spaces have no network device: their agent cannot download
// itself, and has no DNS server to ask. The drivers copy the agent in
// before the space starts and mount a resolv.conf naming only 127.0.0.1.

var (
	agentZipSourceMu sync.RWMutex
	agentZipSource   func(name string) ([]byte, error)
)

// SetAgentZipSource sets where agent archives are read from: the same
// source the server's /agents/ route serves.
func SetAgentZipSource(src func(name string) ([]byte, error)) {
	agentZipSourceMu.Lock()
	defer agentZipSourceMu.Unlock()
	agentZipSource = src
}

// AgentArchive returns the linux agent archive (a zip holding the agent
// binary) for goarch (amd64, arm64), as the server's /agents/ route serves
// it.
func AgentArchive(goarch string) ([]byte, error) {
	agentZipSourceMu.RLock()
	src := agentZipSource
	agentZipSourceMu.RUnlock()
	if src == nil {
		return nil, fmt.Errorf("no agent binary source configured")
	}
	name := "knot_agent_linux_" + goarch + ".zip"
	data, err := src(name)
	if err != nil {
		return nil, fmt.Errorf("agent archive %s: %w", name, err)
	}
	return data, nil
}

// AgentBinary returns the linux agent binary for goarch (amd64, arm64).
func AgentBinary(goarch string) ([]byte, error) {
	data, err := AgentArchive(goarch)
	if err != nil {
		return nil, err
	}
	name := "knot_agent_linux_" + goarch + ".zip"
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("agent archive %s: %w", name, err)
	}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		return io.ReadAll(rc)
	}
	return nil, fmt.Errorf("agent archive %s is empty", name)
}

// NetRestrictionEnvNames are the variables knot sets in a restricted space; any
// the spec sets itself are replaced.
var NetRestrictionEnvNames = []string{netrestrictenv.DialEnvVar, netrestrictenv.EgressProxyPortEnvVar, peerPortEnvVar, "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"}

// peerPortEnvVar is Knot Pro's agent peer port: 0 in a restricted space,
// which has no network for a direct peer path, so the agent listens on no
// peer port and Pro's drivers publish none.
const peerPortEnvVar = "KNOT_PEER_PORT"

// NetRestrictionEnv tells the agent which local channel to dial (dial, a
// KNOT_AGENT_DIAL value) and which port to run its egress proxy on
// (KNOT_EGRESS_PROXY_PORT, the server's own setting, so the agent listens
// where HTTP_PROXY points), and proxy-aware software to use that proxy. ALL_PROXY is deliberately not set: SOCKS is available on the same
// port, but some HTTP clients (httpx, used by several AI SDKs) refuse to
// start when ALL_PROXY names a SOCKS proxy and their SOCKS extra isn't
// installed.
func NetRestrictionEnv(dial string, proxyPort int) []string {
	proxy := "http://127.0.0.1:" + strconv.Itoa(proxyPort)
	noProxy := "localhost,127.0.0.1,::1"
	return []string{
		netrestrictenv.DialEnvVar + "=" + dial,
		netrestrictenv.EgressProxyPortEnvVar + "=" + strconv.Itoa(proxyPort),
		peerPortEnvVar + "=0",
		"HTTP_PROXY=" + proxy, "HTTPS_PROXY=" + proxy, "NO_PROXY=" + noProxy,
		"http_proxy=" + proxy, "https_proxy=" + proxy, "no_proxy=" + noProxy,
	}
}

// RemoveEnv returns env without the entries named.
func RemoveEnv(env []string, names ...string) []string {
	out := env[:0:0]
	for _, e := range env {
		name, _, _ := strings.Cut(e, "=")
		drop := false
		for _, n := range names {
			if name == n {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, e)
		}
	}
	return out
}

// NetRestrictionResolvConfContent is the resolv.conf of a restricted space.
const NetRestrictionResolvConfContent = "# written by knot for restricted spaces\nnameserver 127.0.0.1\noptions timeout:1 attempts:1\n"

// NetRestrictionResolvConf writes the resolv.conf mounted into restricted spaces
// and returns its path. It names only 127.0.0.1, so lookups fail at once
// instead of waiting on a server that cannot be reached; proxy-aware
// clients hand names to the proxy and never need it.
func NetRestrictionResolvConf(socketDir string) (string, error) {
	dir := filepath.Join(filepath.Dir(socketDir), filepath.Base(socketDir)+"-etc")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "resolv.conf")
	content := []byte(NetRestrictionResolvConfContent)
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, content) {
		return path, nil
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		return "", err
	}
	return path, nil
}
