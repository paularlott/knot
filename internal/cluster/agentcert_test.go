package cluster

import "testing"

func TestAgentCertMismatch(t *testing.T) {
	cases := []struct {
		own, theirs string
		want        bool
	}{
		{"aa", "aa", false},
		{"aa", "AA", false},
		{"aa", "bb", true},
		{"aa", "", false}, // a node that does not send its fingerprint
		{"", "bb", false},
	}
	for _, c := range cases {
		if got := agentCertMismatch(c.own, c.theirs); got != c.want {
			t.Errorf("agentCertMismatch(%q, %q) = %v, want %v", c.own, c.theirs, got, c.want)
		}
	}
}

func TestAgentCertWatchReportsOnce(t *testing.T) {
	var w agentCertWatch
	if w.note("n1", "aa", "aa") {
		t.Fatal("matching certificate reported")
	}
	if !w.note("n1", "aa", "bb") {
		t.Fatal("first mismatch not reported")
	}
	if w.note("n1", "aa", "bb") {
		t.Fatal("same mismatch reported twice")
	}
	if !w.note("n2", "aa", "bb") {
		t.Fatal("mismatch of another node not reported")
	}
	if !w.note("n1", "aa", "cc") {
		t.Fatal("node that changed to another wrong certificate not reported")
	}
	// Fixed, then wrong again: reported again.
	if w.note("n1", "aa", "aa") {
		t.Fatal("fixed node reported")
	}
	if !w.note("n1", "aa", "cc") {
		t.Fatal("node wrong again after a fix not reported")
	}
}
