package agent_server

import (
	"os"
	"testing"

	"github.com/paularlott/knot/internal/egress"
)

func TestMain(m *testing.M) {
	// The auditor made at init flushes every minute, in the middle of whichever
	// test runs then. This one isn't started, and writes what is recorded the
	// same way.
	egressAuditor = &egress.Auditor{Sink: auditEgress}
	os.Exit(m.Run())
}
