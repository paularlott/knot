package sshd

import (
	"context"
	"net"
	"sync"

	"github.com/paularlott/knot/internal/util"

	"github.com/gliderlabs/ssh"
	"github.com/paularlott/knot/internal/log"
	gossh "golang.org/x/crypto/ssh"
)

var (
	authorizedKeysMutex = sync.RWMutex{}
	authorizedKeys      = []string{}

	// connections holds the open connections and the key each signed in with,
	// guarded by authorizedKeysMutex.
	connections = map[ssh.Context]*connection{}
)

type connection struct {
	conn net.Conn
	key  ssh.PublicKey // nil until signed in
}

// trackConnection records a connection until it ends.
func trackConnection(ctx ssh.Context, conn net.Conn) net.Conn {
	authorizedKeysMutex.Lock()
	connections[ctx] = &connection{conn: conn}
	authorizedKeysMutex.Unlock()
	context.AfterFunc(ctx, func() {
		authorizedKeysMutex.Lock()
		delete(connections, ctx)
		authorizedKeysMutex.Unlock()
	})
	return conn
}

func UpdateAuthorizedKeys(keys []string, githubUsernames []string) error {
	var authKeys = []string{}
	allKeys := true

	// If the github username is not empty, then download the keys from github
	if len(githubUsernames) > 0 {
		log.Debug("Downloading keys from GitHub")
		for _, githubUsername := range githubUsernames {
			githubKeys, err := util.GetGitHubKeysArray(githubUsername)
			if err != nil {
				// The rest still apply, so those no longer given are dropped
				log.WithError(err).Error("downloading keys from GitHub", "username", githubUsername)
				allKeys = false
				continue
			}

			authKeys = append(authKeys, githubKeys...)
		}
	}

	if len(keys) > 0 {
		log.Debug("Adding key")
		for _, key := range keys {
			authKeys = append(authKeys, util.SplitSSHPublicKeys(key)...)
		}
	}

	authorizedKeysMutex.Lock()
	defer authorizedKeysMutex.Unlock()
	authorizedKeys = authKeys

	// Close the connections of keys no longer given, unless they may be among
	// those that couldn't be downloaded.
	if allKeys {
		for _, c := range connections {
			if c.key != nil && !keyAuthorized(c.key) {
				log.Info("closing SSH connection, its key is no longer authorized", "remote", c.conn.RemoteAddr().String())
				go c.conn.Close()
			}
		}
	}

	return nil
}

// AuthResultFunc, when set, is called with the outcome of every public-key
// authentication attempt, the key's SHA256 fingerprint and the client
// address. The agent wires it to report attempts to the knot servers; a
// client offering several keys produces one call per key.
var AuthResultFunc func(success bool, fingerprint, remoteAddr string)

func publicKeyHandler(ctx ssh.Context, key ssh.PublicKey) bool {
	log.Debug("testing public key")

	ok := authorizeKey(ctx, key)
	if AuthResultFunc != nil {
		AuthResultFunc(ok, gossh.FingerprintSHA256(key), ctx.RemoteAddr().String())
	}
	return ok
}

// authorizeKey checks a key, and records it as the connection's: a client
// offering several signs in with the last one accepted.
func authorizeKey(ctx ssh.Context, key ssh.PublicKey) bool {
	authorizedKeysMutex.Lock()
	defer authorizedKeysMutex.Unlock()

	if !keyAuthorized(key) {
		return false
	}
	if c, ok := connections[ctx]; ok {
		c.key = key
	}
	return true
}

// keyAuthorized reports whether a key is authorized. The caller holds
// authorizedKeysMutex.
func keyAuthorized(key ssh.PublicKey) bool {
	for _, authorizedKey := range authorizedKeys {
		parsedKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(authorizedKey))
		if err == nil && ssh.KeysEqual(key, parsedKey) {
			log.Debug("key found in authorized keys")
			return true
		}
	}

	log.Debug("key not found in authorized keys")

	return false
}
