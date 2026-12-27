package cluster

import (
	"time"

	"github.com/paularlott/gossip/hlc"
)

const (
	// ResourceLockTTL is how long a resource lock is held before it expires.
	// In cluster mode it is the TTL given to the distributed lock (generous,
	// so container operations that pull images comfortably fit inside it). It
	// also bounds how long an abandoned local lock can wedge its resource.
	ResourceLockTTL        = 5 * time.Minute
	ResourceLockGCInterval = 30 * time.Second

	// resourceLockRetry is the wait between tries for a lock that is held.
	resourceLockRetry = 100 * time.Millisecond
)

// ResourceLock is the local, single-process lock record. Leaf nodes and servers
// without clustering use nothing else. In cluster mode it keeps this server's
// own operations apart, and the distributed lock pool in the gossip lock
// package those of different servers; see Cluster.LockResource.
type ResourceLock struct {
	Id           string
	UnlockToken  string
	IsDeleted    bool
	ExpiresAfter time.Time
	UpdatedAt    hlc.Timestamp
}
