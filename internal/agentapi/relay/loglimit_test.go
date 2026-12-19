package relay

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

type logLine struct {
	msg string
	kv  []any
}

func TestLogLimiterBoundsFloodAndReportsSuppressed(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := &logLimiter{now: func() time.Time { return now }}
	var lines []logLine
	emit := func(msg string, kv ...any) { lines = append(lines, logLine{msg, kv}) }

	// 100,000 failures, one per 250µs: 25 seconds of a flood from one
	// source.
	const failures = 100_000
	for i := 0; i < failures; i++ {
		l.log(emit, "preamble", "src-a", "relay: bad preamble")
		now = now.Add(250 * time.Microsecond)
	}

	// The first at once, then one per 10s: at 0s, 10s and 20s.
	if len(lines) != 3 {
		t.Fatalf("logged %d lines for %d failures, want 3: %v", len(lines), failures, lines)
	}
	if lines[0].msg != "relay: bad preamble" || len(lines[0].kv) != 0 {
		t.Errorf("first line = %q %v, want it unchanged", lines[0].msg, lines[0].kv)
	}
	// 10s at one per 250µs is 40,000 failures: one logged, the rest
	// suppressed.
	want := "relay: bad preamble (39999 more in the last 10s)"
	for _, line := range lines[1:] {
		if line.msg != want {
			t.Errorf("summary line = %q, want %q", line.msg, want)
		}
		if fmt.Sprint(line.kv) != "[suppressed 39999]" {
			t.Errorf("summary fields = %v, want [suppressed 39999]", line.kv)
		}
	}
}

func TestLogLimiterSeparatesKindsAndSources(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := &logLimiter{now: func() time.Time { return now }}
	var lines []string
	emit := func(msg string, kv ...any) { lines = append(lines, msg) }

	for i := 0; i < 50; i++ {
		l.log(emit, "preamble", "src-a", "a preamble")
		l.log(emit, "preamble", "src-b", "b preamble")
		l.log(emit, "dial", "src-a", "a dial", "target", "x")
	}
	if got := strings.Join(lines, ","); got != "a preamble,b preamble,a dial" {
		t.Fatalf("lines = %s, want one per kind and source", got)
	}

	// After a quiet spell longer than the interval, the next line says
	// how long it covers.
	now = now.Add(time.Minute)
	l.log(emit, "preamble", "src-a", "a preamble")
	if got := lines[len(lines)-1]; got != "a preamble (49 more in the last 1m0s)" {
		t.Errorf("line after a quiet spell = %q", got)
	}
	// Nothing suppressed since: no summary.
	now = now.Add(time.Minute)
	l.log(emit, "preamble", "src-a", "a preamble")
	if got := lines[len(lines)-1]; got != "a preamble" {
		t.Errorf("line with nothing suppressed = %q", got)
	}
}

func TestLogLimiterBoundsState(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := &logLimiter{now: func() time.Time { return now }}
	logged := 0
	emit := func(string, ...any) { logged++ }

	// Many sources at once: past the cap they share the kind's limit.
	for i := 0; i < 3*logLimitMaxKeys; i++ {
		l.log(emit, "preamble", fmt.Sprint("src-", i), "bad preamble")
	}
	if len(l.seen) > logLimitMaxKeys+1 {
		t.Errorf("limiter holds %d keys, want at most %d", len(l.seen), logLimitMaxKeys+1)
	}
	if logged > logLimitMaxKeys+1 {
		t.Errorf("logged %d lines, want at most %d", logged, logLimitMaxKeys+1)
	}

	// Once their interval passed, old entries make room again.
	now = now.Add(logLimitInterval)
	l.log(emit, "preamble", "fresh", "bad preamble")
	if _, ok := l.seen["preamble\x00fresh"]; !ok {
		t.Error("a new source after the interval did not get its own limit")
	}
}
