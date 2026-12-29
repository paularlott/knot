package startlog

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/agentapi/msg"
)

const (
	// askTimeout is how long a server has to answer, and askRetry how long one
	// that didn't is left alone, so that it doesn't hold up the others' lines.
	askTimeout = 2 * time.Second
	askRetry   = 5 * time.Second

	// maxReplyText bounds the text in one Reply; what is left is in the next.
	maxReplyText = 1 << 20
)

// Entry is a line of a start-up log. Stamp is unique on the server that wrote
// it, and higher than those of the lines before it.
type Entry struct {
	Stamp hlc.Timestamp   `msgpack:"stamp"`
	Log   *msg.LogMessage `msgpack:"log"`
}

// Reply is what a server has of a space's start-up log. All stamps are by its
// own clock.
type Reply struct {
	Now     hlc.Timestamp `msgpack:"now"`   // when it answered
	Begun   hlc.Timestamp `msgpack:"begun"` // when the latest start there began, 0 if none did
	Last    hlc.Timestamp `msgpack:"last"`  // what to ask for the lines after next
	Entries []Entry       `msgpack:"entries"`
}

// Ask gets the lines after a stamp from a server, or with 0 those of the
// latest start there.
type Ask func(ctx context.Context, spaceId string, after hlc.Timestamp) (*Reply, error)

// zoneServers lists how to ask each live server of the zone, this one
// included, by node id. It is nil outside a cluster.
var zoneServers func() map[string]Ask

// SetZone has start-up logs followed on all servers of the zone.
func SetZone(servers func() map[string]Ask) {
	mu.Lock()
	defer mu.Unlock()
	zoneServers = servers
}

// Since answers an Ask from this server's own logs. It neither makes a log nor
// keeps one from being dropped. old reports that nobody has written to the log
// for so long that it could have been dropped.
func Since(spaceId string, after hlc.Timestamp) (reply *Reply, old bool) {
	mu.Lock()
	defer mu.Unlock()
	now := hlc.Now() // lines added from here on have a higher stamp
	reply = &Reply{Now: now, Last: now}
	l := logs[spaceId]
	if l == nil {
		return reply, false
	}

	reply.Begun = l.begun
	size := 0
	for _, e := range l.entries {
		if e.Stamp <= after || (after == 0 && e.Stamp < l.begun) {
			continue
		}
		size += len(e.Log.Message)
		if size > maxReplyText {
			if len(reply.Entries) > 0 {
				reply.Last = reply.Entries[len(reply.Entries)-1].Stamp
				break
			}
			cut := *e.Log
			cut.Message = msg.TruncateLogText(cut.Message, maxReplyText)
			e.Log = &cut
		}
		reply.Entries = append(reply.Entries, e)
	}
	return reply, time.Since(l.updated) > maxAge
}

// Follower gathers a space's start-up log from the servers of the zone. Most
// of it is on the server that the space is on, but a pool's leader writes to it
// too, and the space may have been started elsewhere before.
type Follower struct {
	spaceId string
	servers func() map[string]Ask
	after   map[string]hlc.Timestamp // by node id, for those that have answered
	retry   map[string]time.Time     // by node id, for those that didn't
	begun   time.Time                // when the latest start seen began
}

// FollowZone returns a Follower for the space, or nil outside a cluster, where
// Subscribe has all there is.
func FollowZone(spaceId string) *Follower {
	mu.Lock()
	defer mu.Unlock()
	if zoneServers == nil {
		return nil
	}
	return &Follower{spaceId: spaceId, servers: zoneServers, after: map[string]hlc.Timestamp{}, retry: map[string]time.Time{}}
}

// Next returns the lines added since the last call, in order; the first time,
// those of the latest start. It takes askTimeout at most. A server that doesn't
// answer is asked again later for what it still has to tell.
func (f *Follower) Next() []*msg.LogMessage {
	type answer struct {
		id    string
		reply *Reply        // nil if it didn't
		ahead time.Duration // of this server's clock to that one's
	}
	ctx, cancel := context.WithTimeout(context.Background(), askTimeout)
	defer cancel()

	var wg sync.WaitGroup
	servers := f.servers()
	results := make(chan answer, len(servers))
	for id, ask := range servers {
		if time.Now().Before(f.retry[id]) {
			continue
		}
		after := f.after[id]
		wg.Go(func() {
			asked := time.Now()
			reply, err := ask(ctx, f.spaceId, after)
			if err != nil {
				results <- answer{id: id}
				return
			}
			results <- answer{id, reply, asked.Add(time.Since(asked) / 2).Sub(reply.Now.Time())}
		})
	}
	wg.Wait()
	close(results)

	var answers []answer
	for a := range results {
		if a.reply == nil {
			f.retry[a.id] = time.Now().Add(askRetry)
			continue
		}
		answers = append(answers, a)
		if a.reply.Begun != 0 {
			if begun := a.reply.Begun.Time().Add(a.ahead); begun.After(f.begun) {
				f.begun = begun
			}
		}
	}

	type line struct {
		at  time.Time
		log *msg.LogMessage
	}
	var lines []line
	for _, a := range answers {
		first := f.after[a.id] == 0
		f.after[a.id] = a.reply.Last
		for _, e := range a.reply.Entries {
			// What a server had before it was first asked may be of a start
			// that isn't the latest.
			if at := e.Stamp.Time().Add(a.ahead); !first || !at.Before(f.begun) {
				lines = append(lines, line{at, e.Log})
			}
		}
	}
	slices.SortStableFunc(lines, func(a, b line) int { return a.at.Compare(b.at) })
	messages := make([]*msg.LogMessage, len(lines))
	for i, l := range lines {
		messages[i] = l.log
	}
	return messages
}
