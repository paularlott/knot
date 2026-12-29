package cluster

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/internal/filestore"
)

// reconciles records the reconciles that a store is told of.
type reconciles struct {
	filestore.Placement
	nodes  []string
	begans []time.Time
}

func (r *reconciles) Load([]byte)                                         {}
func (r *reconciles) Zone() string                                        { return "" }
func (r *reconciles) ZoneFor(*filestore.Bucket, map[string]string) string { return "" }
func (r *reconciles) Wants(*filestore.Bucket, string) bool                { return true }
func (r *reconciles) ReleaseBefore() time.Time                            { return time.Now() }
func (r *reconciles) Review(map[string]string, func([]byte) error) string { return "all" }
func (r *reconciles) Reconciled(node string, began time.Time) {
	r.nodes, r.begans = append(r.nodes, node), append(r.begans, began)
}

// A reconcile counts only if neither server failed to read or store a record.
func TestReconcileThatFailedDoesNotCount(t *testing.T) {
	n := newAnnounceNet(t, 2)
	peer := n.nodes[1].LocalNode().ID
	open := func(name string, place filestore.Placement) *filestore.Store {
		s, err := filestore.Open(filestore.Config{Dir: t.TempDir(), NodeId: name, NoSync: true, Placement: place})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		p := &filestore.Principal{UserId: name, Username: name, CanOwn: true}
		if _, err := s.CreateBucket(p, name+"--docs"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.PutObject(p, name+"--docs", "f", bytes.NewReader([]byte(name)), filestore.PutOptions{Size: int64(len(name))}); err != nil {
			t.Fatal(err)
		}
		return s
	}

	for _, fault := range []string{"none", "older server", "digests", "slots", "page", "buckets stored", "objects stored", "no answer"} {
		t.Run(fault, func(t *testing.T) {
			got := &reconciles{}
			here, there := open("here", got), open("there", nil)
			// Both have the bucket, with different files.
			d, _ := here.Digests("", 0)
			for _, b := range d {
				there.Merge([]*filestore.Bucket{b.Bucket}, nil)
			}
			filestore.SetInstance(here)
			t.Cleanup(func() { filestore.SetInstance(nil) })

			node := n.nodes[1]
			for _, m := range []gossip.MessageType{FilesDigestMsg, FilesSlotsMsg, FilesPageMsg, FilesPushMsg} {
				node.UnregisterMessageType(m)
			}
			node.HandleFuncWithReply(FilesDigestMsg, func(*gossip.Node, *gossip.Packet) (interface{}, error) {
				buckets, _ := there.Digests("", 0)
				if fault == "digests" {
					buckets = nil
				}
				return &filesDigestPage{Buckets: buckets, Failed: fault == "digests"}, nil
			})
			node.HandleFuncWithReply(FilesSlotsMsg, func(_ *gossip.Node, p *gossip.Packet) (interface{}, error) {
				var req filesSlotsRequest
				if err := p.Unmarshal(&req); err != nil || fault == "slots" {
					return &filesSlots{}, err
				}
				digests, counts := there.SlotDigests(req.Bucket)
				return &filesSlots{Digests: digests, Counts: counts}, nil
			})
			node.HandleFuncWithReply(FilesPageMsg, func(_ *gossip.Node, p *gossip.Packet) (interface{}, error) {
				var req filesPageRequest
				if err := p.Unmarshal(&req); err != nil {
					return nil, err
				}
				objects, next, _ := there.ObjectPage(req.Bucket, req.After, 10, slotsOrAll(req.Slots))
				return &filesPage{Objects: objects, Next: next, Failed: fault == "page"}, nil
			})
			node.HandleFuncWithReply(FilesPushMsg, func(_ *gossip.Node, p *gossip.Packet) (interface{}, error) {
				var page filesPage
				if err := p.Unmarshal(&page); err != nil {
					return nil, err
				}
				if fault == "no answer" && len(page.Objects) > 0 {
					return nil, context.Canceled
				}
				there.Merge(page.Buckets, page.Objects)
				if fault == "older server" {
					return &struct{}{}, nil
				}
				return &filesAck{Failed: (fault == "buckets stored" && len(page.Buckets) > 0) || (fault == "objects stored" && len(page.Objects) > 0)}, nil
			})

			// Something of each kind to push.
			p := &filestore.Principal{UserId: "here", Username: "here", CanOwn: true}
			if _, err := here.CreateBucket(p, "here--more"); err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			n.writer.syncFilesWith(n.nodes[0].GetNode(peer))
			want := 0
			if fault == "none" || fault == "older server" {
				want = 1
			}
			if len(got.nodes) != want {
				t.Fatalf("told of %d reconciles, want %d", len(got.nodes), want)
			}
			if want == 1 && (got.nodes[0] != peer.String() || got.begans[0].Before(began) || time.Since(got.begans[0]) < 0) {
				t.Errorf("told of %v, begun %v", got.nodes, got.begans)
			}
		})
	}
}

// A server without file storage, or that doesn't know yet that the other has
// it, says that it stored nothing.
func TestFilesAnswersOfAServerWithoutStore(t *testing.T) {
	filestore.SetInstance(nil)
	c := &Cluster{}
	if r, _ := c.handleFilesPush(nil, nil); !r.(*filesAck).Failed {
		t.Error("records pushed are said to be stored")
	}
	if r, _ := c.handleFilesDigest(nil, nil); !r.(*filesDigestPage).Failed {
		t.Error("it is said to have no buckets")
	}
	if r, _ := c.handleFilesPage(nil, nil); !r.(*filesPage).Failed {
		t.Error("it is said to have no files")
	}
}
