package model

import (
	"testing"

	"github.com/paularlott/gossip/hlc"
)

// Whatever order the copies of a response are merged in, each node ends with
// the same one: deleted, else cancelled, else the newest.
func TestResponseSupersedes(t *testing.T) {
	at := hlc.Now()
	// From the one that every other replaces to the one that replaces all
	copies := []*Response{
		{Status: StatusInProgress, UpdatedAt: at + 6},
		{Status: StatusFailed, UpdatedAt: at + 7},
		{Status: StatusCompleted, UpdatedAt: at + 8},
		{Status: StatusCancelled, UpdatedAt: at + 3},
		{Status: StatusCancelled, UpdatedAt: at + 4},
		{Status: StatusCompleted, IsDeleted: true, UpdatedAt: at + 2},
		{Status: StatusCancelled, IsDeleted: true, UpdatedAt: at + 1},
	}
	for i, a := range copies {
		for j, b := range copies {
			if got := a.Supersedes(b); got != (i > j) {
				t.Errorf("copy %d supersedes copy %d: %v", i, j, got)
			}
		}
	}

	var merge func(stored *Response, rest []*Response)
	merge = func(stored *Response, rest []*Response) {
		if len(rest) == 0 && stored != copies[len(copies)-1] {
			t.Fatalf("merged to %+v", stored)
		}
		for i, next := range rest {
			others := append(append([]*Response{}, rest[:i]...), rest[i+1:]...)
			if stored == nil || next.Supersedes(stored) {
				merge(next, others)
			} else {
				merge(stored, others)
			}
		}
	}
	merge(nil, copies)
}
