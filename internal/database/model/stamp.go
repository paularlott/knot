package model

import (
	"errors"
	"hash/fnv"
	"math/rand/v2"

	"github.com/paularlott/gossip/hlc"
)

// ErrStampLimit is a record stamped at the end of time.
var ErrStampLimit = errors.New("the last change is dated too far ahead for another to be made")

// StampAfter is the stamp of a change made on a server to a record stamped
// held: now, or if held is from a clock ahead of this one, just after it. Who
// makes a change on a server makes it to what that server holds, so it is the
// later one whatever the clocks say; taken for older, it would be undone by
// the next copy of the old version to arrive.
//
// Two servers can each change such a record before hearing of the other's
// change. Were both given one stamp, each would keep its own for good, so just
// after is up to a millisecond, at random, and the stamp's counter is one that
// goes with the server.
func StampAfter(serverId string, held hlc.Timestamp) (hlc.Timestamp, error) {
	now := hlc.Now()
	if now.After(held) {
		return now, nil
	}
	h := fnv.New32a()
	h.Write([]byte(serverId))
	micros := uint64(held)>>hlc.CounterBits + 1 + rand.N(uint64(1024))
	next := hlc.Timestamp(micros<<hlc.CounterBits | uint64(h.Sum32())%(1<<hlc.CounterBits))
	if !next.After(held) {
		return 0, ErrStampLimit
	}
	return next, nil
}
