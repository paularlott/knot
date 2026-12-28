package cluster

import (
	"context"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paularlott/gossip"
	"github.com/paularlott/gossip/codec/shamaton"
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/log"
)

const announceTestOtherMsg = gossip.UserMsg + 100

// announceNet is a gossip cluster in one process: node 0 is a Cluster that
// announces, the rest record what reaches them.
type announceNet struct {
	writer *Cluster
	nodes  []*gossip.Cluster

	mu    sync.Mutex
	got   []map[string]bool
	other []int

	// hung is the address the writer's connections go nowhere for.
	hung atomic.Pointer[string]
	// drop has a connection to it time out rather than be accepted and
	// never read.
	drop bool
}

func newAnnounceNet(t testing.TB, size int) *announceNet {
	t.Helper()
	n := &announceNet{got: make([]map[string]bool, size), other: make([]int, size)}
	for i := range size {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		l.Close()

		cfg := gossip.DefaultConfig()
		cfg.BindAddr, cfg.AdvertiseAddr = addr, addr
		cfg.ForceReliableTransport = true
		cfg.MsgCodec = shamaton.New()
		cfg.HealthCheckInterval = time.Hour // a hung node stays in the cluster
		if i == 0 {
			cfg.DialFunc = n.dial
		}
		cfg.Transport = gossip.NewSocketTransport(cfg)
		node, err := gossip.NewCluster(cfg)
		if err != nil {
			t.Fatal(err)
		}
		n.got[i] = map[string]bool{}
		record := func(packet *gossip.Packet, page *filesPage) error {
			if err := packet.Unmarshal(page); err != nil {
				return err
			}
			n.mu.Lock()
			defer n.mu.Unlock()
			for _, o := range page.Objects {
				n.got[i][o.Key] = true
			}
			return nil
		}
		// What gossiped announcements arrive as, so that they count too.
		node.HandleFunc(FilesUpdateMsg, func(_ *gossip.Node, p *gossip.Packet) error {
			var u filesUpdate
			if err := p.Unmarshal(&u); err != nil {
				return err
			}
			n.mu.Lock()
			defer n.mu.Unlock()
			for _, o := range u.Objects {
				n.got[i][o.Key] = true
			}
			return nil
		})
		node.HandleFuncWithReply(FilesPushMsg, func(_ *gossip.Node, p *gossip.Packet) (interface{}, error) {
			return &filesAck{}, record(p, &filesPage{})
		})
		node.HandleFunc(announceTestOtherMsg, func(*gossip.Node, *gossip.Packet) error {
			n.mu.Lock()
			defer n.mu.Unlock()
			n.other[i]++
			return nil
		})
		node.Start()
		node.LocalMetadata().SetString(filesMetadataKey, filesDomainOrigin)
		t.Cleanup(node.Stop)
		if i > 0 {
			if err := node.Join([]string{n.nodes[0].LocalNode().AdvertisedAddr()}); err != nil {
				t.Fatal(err)
			}
		}
		n.nodes = append(n.nodes, node)
	}
	n.writer = &Cluster{gossipCluster: n.nodes[0], logger: log.WithGroup("test")}
	n.wait(t, 10*time.Second, "every node to know every other", func() bool {
		for _, node := range n.nodes {
			if len(node.AliveNodes()) != size {
				return false
			}
			for _, peer := range node.AliveNodes() {
				if peer.Metadata.GetString(filesMetadataKey) != filesDomainOrigin {
					return false
				}
			}
		}
		return true
	})
	return n
}

func (n *announceNet) isHung(addr string) bool {
	hung := n.hung.Load()
	return hung != nil && *hung == addr
}

func (n *announceNet) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	if n.drop && n.isHung(addr) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return &hangConn{TCPConn: conn.(*net.TCPConn), net: n, addr: addr}, nil
}

// hangConn is a connection of the writer's. To the hung server a write waits
// out its deadline, as one does when nothing is read at the other end and the
// buffers are full. It is pooled like any other connection.
type hangConn struct {
	*net.TCPConn
	net      *announceNet
	addr     string
	deadline atomic.Int64
}

func (c *hangConn) SetDeadline(t time.Time) error {
	c.deadline.Store(t.UnixNano())
	return c.TCPConn.SetDeadline(t)
}

func (c *hangConn) SetWriteDeadline(t time.Time) error {
	c.deadline.Store(t.UnixNano())
	return c.TCPConn.SetWriteDeadline(t)
}

func (c *hangConn) Write(p []byte) (int, error) {
	if c.net.isHung(c.addr) {
		time.Sleep(time.Until(time.Unix(0, c.deadline.Load())))
		return 0, os.ErrDeadlineExceeded
	}
	return c.TCPConn.Write(p)
}

func (n *announceNet) wait(t testing.TB, limit time.Duration, what string, done func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for !done() {
		if time.Since(start) > limit {
			t.Fatalf("timed out after %v waiting for %s", limit, what)
		}
		time.Sleep(2 * time.Millisecond)
	}
	return time.Since(start)
}

// missing is how many of want announcements have not reached the nodes.
func (n *announceNet) missing(want int, skip int) (total int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for i := 1; i < len(n.nodes); i++ {
		if i != skip {
			total += want - len(n.got[i])
		}
	}
	return total
}

func (n *announceNet) announce(from, count int) {
	for i := from; i < from+count; i++ {
		n.writer.BroadcastFiles(nil, []*filestore.Object{{Key: fmt.Sprintf("file-%05d", i)}})
		if i%20 == 19 {
			time.Sleep(5 * time.Millisecond)
		}
	}
}

// Every announcement reaches every file server without the reconcile, which
// this cluster doesn't run. Flooding it, a few in a hundred missed one.
func TestBroadcastFilesReachesEveryServer(t *testing.T) {
	for _, size := range []int{1, 2, 4, 8, 20} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			n := newAnnounceNet(t, size)
			const updates = 500
			start := time.Now()
			n.announce(0, updates)
			sent := time.Since(start)
			start = time.Now()
			for n.missing(updates, -1) > 0 && time.Since(start) < 5*time.Second {
				time.Sleep(5 * time.Millisecond)
			}
			if m := n.missing(updates, -1); m > 0 {
				t.Errorf("%d of %d deliveries never happened", m, updates*(size-1))
			}
			t.Logf("announced in %v, the last arrived %v later", sent, time.Since(start))
		})
	}
}

// A server that takes nothing holds up neither the writer, nor announcements
// to the others, nor the rest of the cluster's messages.
func TestBroadcastFilesWithAHungServer(t *testing.T) {
	for _, drop := range []bool{false, true} {
		t.Run(map[bool]string{false: "never-reads", true: "drops"}[drop], func(t *testing.T) {
			n := newAnnounceNet(t, 6)
			n.drop = drop
			const hung = 2
			addr := n.nodes[hung].LocalNode().AdvertisedAddr()
			n.hung.Store(&addr)

			const updates = 1000
			start := time.Now()
			n.announce(0, updates)
			sent := time.Since(start)
			arrived := n.wait(t, 30*time.Second, "the healthy servers to get every announcement", func() bool {
				return n.missing(updates, hung) == 0
			})

			// Another kind of message, to a healthy server.
			peer := n.nodes[0].GetNode(n.nodes[1].LocalNode().ID)
			if err := n.nodes[0].SendToReliable(peer, announceTestOtherMsg, &filesAck{}); err != nil {
				t.Fatal(err)
			}
			other := n.wait(t, 30*time.Second, "another message to arrive", func() bool {
				n.mu.Lock()
				defer n.mu.Unlock()
				return n.other[1] > 0
			})

			t.Logf("announced in %v, the healthy servers had all %v later, another message took %v", sent, arrived, other)
			if sent > 2*time.Second || arrived > time.Second || other > time.Second {
				t.Errorf("held up by the hung server: writer %v, healthy servers %v, other traffic %v", sent, arrived, other)
			}

			// What was waiting for it is given up, and the senders with it.
			n.wait(t, 30*time.Second, "the senders to finish", func() bool {
				n.writer.announcer.mu.Lock()
				defer n.writer.announcer.mu.Unlock()
				return len(n.writer.announcer.queues) == 0
			})
		})
	}
}
