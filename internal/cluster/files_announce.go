package cluster

import (
	"sync"

	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/internal/filestore"
)

// Changes to file records are sent by the server that made them straight to
// every other file server. Flooding them, as other gossip is, misses a server
// now and then once a cluster has more than a few, which then waits for the
// reconcile.
//
// They aren't queued with the rest of the cluster's messages, as its few senders
// would all be held up by one server that takes nothing. Each server has a queue
// of its own here, emptied by senders that run only while there is something to
// send, and what can't be sent is left to the reconcile.

const (
	announceSenders = 4   // messages in flight to one server
	announceRecords = 500 // object records in one message
	announceBuckets = 100 // bucket records in one message
	// announceBacklog is the most records that wait for one server.
	announceBacklog = 20000
)

// announceQueue is what waits to be sent to one server.
type announceQueue struct {
	buckets []*filestore.Bucket
	objects []*filestore.Object
	senders int
}

type announcer struct {
	mu     sync.Mutex
	queues map[gossip.NodeID]*announceQueue
}

// announceFiles queues changed records for node, and never waits.
func (c *Cluster) announceFiles(node *gossip.Node, buckets []*filestore.Bucket, objects []*filestore.Object) {
	a := &c.announcer
	a.mu.Lock()
	defer a.mu.Unlock()
	q := a.queues[node.ID]
	if q == nil {
		if a.queues == nil {
			a.queues = make(map[gossip.NodeID]*announceQueue)
		}
		q = &announceQueue{}
		a.queues[node.ID] = q
	}
	if len(q.buckets)+len(q.objects)+len(buckets)+len(objects) > announceBacklog {
		return
	}
	q.buckets = append(q.buckets, buckets...)
	q.objects = append(q.objects, objects...)
	if q.senders < announceSenders {
		q.senders++
		go c.sendAnnouncements(node, q)
	}
}

// nextAnnouncement takes the next message's worth from q, buckets before
// objects. With nothing left the sender is counted out.
func (c *Cluster) nextAnnouncement(node *gossip.Node, q *announceQueue) (*filesPage, bool) {
	a := &c.announcer
	a.mu.Lock()
	defer a.mu.Unlock()
	if !node.Routable() {
		q.buckets, q.objects = nil, nil // gone: it reconciles when it is back
	}
	nb := min(len(q.buckets), announceBuckets)
	no := 0
	if nb == len(q.buckets) {
		no = min(len(q.objects), announceRecords)
	}
	if nb == 0 && no == 0 {
		if q.senders--; q.senders == 0 {
			delete(a.queues, node.ID)
		}
		return nil, false
	}
	page := &filesPage{Buckets: q.buckets[:nb:nb], Objects: q.objects[:no:no]}
	q.buckets, q.objects = q.buckets[nb:], q.objects[no:]
	return page, true
}

// sendAnnouncements sends what waits in q to node. The message is the one the
// reconcile pushes records with, which every server with file storage answers,
// so a sender knows when the server has it and how many are on their way.
func (c *Cluster) sendAnnouncements(node *gossip.Node, q *announceQueue) {
	for {
		page, ok := c.nextAnnouncement(node, q)
		if !ok {
			return
		}
		// The transport's own timeouts bound this.
		if err := c.gossipCluster.SendToWithResponse(node, FilesPushMsg, page, &filesAck{}); err != nil {
			c.logger.WithError(err).Debug("failed to send file update", "node", node.ID.String())
		}
	}
}
