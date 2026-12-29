package container

import (
	"testing"
	"time"
)

// What is asked for while a request that waited for a start is dealt with is
// done after it, and a new start waits for both.
func TestRequestsAfterStart(t *testing.T) {
	const id = "requests"
	did := make(chan string, 10)
	stop := func(name string, hold chan struct{}) func(*Start, bool) {
		return func(*Start, bool) {
			did <- name
			if hold != nil {
				<-hold
			}
		}
	}
	next := func() string {
		t.Helper()
		select {
		case name := <-did:
			return name
		case <-time.After(5 * time.Second):
			t.Fatal("nothing done")
			return ""
		}
	}

	s, hold := BeginStart(id), make(chan struct{})
	AfterStart(id, NewTicket(), false, stop("forgotten", nil))
	AfterStart(id, NewTicket(), false, stop("first", hold))
	if s.GoOn() {
		t.Fatal("not given up")
	}
	s.End()
	if got := next(); got != "first" {
		t.Fatal(got)
	}
	// The first is being dealt with
	restarted := make(chan *Start, 1)
	if !AfterStart(id, NewTicket(), true, func(n *Start, gaveUp bool) { restarted <- n }) {
		t.Fatal("not left to the start that has just ended")
	}
	begun := make(chan *Start)
	go func() { begun <- BeginStart(id) }()
	select {
	case <-begun:
		t.Fatal("began while a request was dealt with")
	case <-time.After(50 * time.Millisecond):
	}
	close(hold)
	again := <-restarted
	last := <-begun
	if again == nil || again.GoOn() {
		t.Fatal("the restart's start goes on beside the later one")
	}
	again.End()
	if !last.GoOn() || CurrentStart(id) != last {
		t.Fatal("the last start doesn't go on")
	}

	// A delete is the end of it
	AfterStart(id, NewTicket(), false, stop("forgotten", nil))
	over := make(chan struct{})
	go func() { GiveUpStart(id); close(over) }()
	time.Sleep(50 * time.Millisecond)
	AfterStart(id, NewTicket(), true, func(*Start, bool) { did <- "restarted a deleted space" })
	last.End()
	<-over
	select {
	case name := <-did:
		t.Fatal(name)
	case <-time.After(50 * time.Millisecond):
	}
	if AfterStart(id, NewTicket(), false, nil) {
		t.Fatal("left something behind")
	}
}
