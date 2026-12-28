package model

import (
	"errors"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
)

func TestStampAfter(t *testing.T) {
	ahead := hlc.Now() + hlc.Timestamp(time.Hour.Microseconds())<<hlc.CounterBits
	last := ^hlc.Timestamp(0)
	for name, held := range map[string]hlc.Timestamp{
		"none":                       0,
		"past":                       hlc.Now(),
		"ahead":                      ahead,
		"ahead, with a full counter": ahead | (1<<hlc.CounterBits - 1),
		"nearly the end of time":     last - 2000<<hlc.CounterBits,
	} {
		for range 100 {
			at, err := StampAfter("server", held)
			if err != nil || !at.After(held) {
				t.Fatalf("%s: got %d after %d, %v", name, at, held, err)
			}
		}
	}

	// No later stamp is left
	for range 100 {
		if at, err := StampAfter("server", last); !errors.Is(err, ErrStampLimit) {
			t.Fatalf("at the end of time: got %d, %v", at, err)
		}
	}

	// Two servers changing the same version never give one stamp
	for range 5000 {
		a, _ := StampAfter("server a", ahead)
		if b, _ := StampAfter("server b", ahead); a == b {
			t.Fatal("two servers gave the same stamp")
		}
	}
}
