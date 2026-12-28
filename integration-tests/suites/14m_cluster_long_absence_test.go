//go:build integration

package suites

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	badger "github.com/dgraph-io/badger/v4"

	"github.com/paularlott/knot/integration-tests/harness"
	"github.com/paularlott/knot/internal/database/model"
)

// TestClusterLongAbsence has one of two servers off for longer than a server may
// be out of its cluster. It refuses to start, as often as it is tried, and starts
// when forced; from then on it starts without being forced.
func TestClusterLongAbsence(t *testing.T) {
	harness.Feature(t, "cluster-gossip")
	if cfg.PostgresDSN != "" || cfg.MySQLDSN != "" || cfg.RedisDSN != "" {
		t.Skip("edits the server's BadgerDB")
	}
	z := newLostZone(t)
	bindA, bindB := freePorts(t, 2)
	A := z.boot("absencea", bindA, bindB)
	a, err := harness.ProvisionAdmin(A, "admin", "AdminPassw0rd!")
	if err != nil {
		t.Fatal(err)
	}
	B := z.boot("absenceb", bindB, bindA)
	z.login(B)
	idB := z.nodeId(a, bindB)
	// The server joins, and records that it runs, just after it first answers.
	from := 0
	joined := func() {
		t.Helper()
		if !waitForCond(60, func() bool { return strings.Contains(serverLog(B, from), "full state sync complete") }) {
			t.Fatalf("the server never synced:\n%s", B.LogTail(30))
		}
	}
	joined()

	// On the server's database, while it is down.
	key := []byte("Configs:" + model.HeartbeatCfgName)
	database := func(change func(txn *badger.Txn) error) error {
		db, err := badger.Open(badger.DefaultOptions(filepath.Join(B.DataDir, "badger")).WithLogger(nil))
		if err != nil {
			return err
		}
		defer db.Close()
		return db.Update(change)
	}
	forced := filepath.Join(B.DataDir, "knot.toml") // where the server looks for its settings
	aged := time.Now().UTC().Add(-8 * 24 * time.Hour).Format(time.RFC3339)

	from = len(serverLog(B, 0))
	// Nothing here may end the test: the server starts again after it.
	err = B.CrashWith(func() {
		if err := database(func(txn *badger.Txn) error {
			item, err := txn.Get(key)
			if err != nil {
				return err
			}
			if err := item.Value(func(v []byte) error {
				if at, err := time.Parse(time.RFC3339, string(v)); err != nil || time.Since(at) > 10*time.Minute {
					t.Errorf("the running server's heartbeat was %q", v)
				}
				return nil
			}); err != nil {
				return err
			}
			return txn.Set(key, []byte(aged))
		}); err != nil {
			t.Errorf("age the heartbeat: %v", err)
		}

		for try := range 2 {
			out, code, err := B.RunRefused(time.Minute)
			if err != nil || code != 1 {
				t.Errorf("try %d: exit code %d, %v\n%s", try, code, err, out)
				continue
			}
			if strings.Count(out, "Error: not starting: this server last ran in its cluster at "+aged+", 8 days before") != 1 || !strings.Contains(out, "--cluster-force-start") || strings.Contains(out, "goroutine ") {
				t.Errorf("try %d said:\n%s", try, out)
			}
		}
		if err := os.WriteFile(forced, []byte("[server.cluster]\nforce_start = true\n"), 0o600); err != nil {
			t.Errorf("force the start: %v", err)
		}
	})
	if err != nil {
		t.Fatalf("the forced start: %v", err)
	}
	const warning = "cluster-force-start is set"
	if !strings.Contains(serverLog(B, from), warning) {
		t.Errorf("no warning that the start is forced:\n%s", B.LogTail(30))
	}
	z.login(B)
	if id := z.nodeId(a, bindB); id != idB {
		t.Errorf("the server came back as %s, was %s", id, idB)
	}
	joined()

	if err := os.Remove(forced); err != nil {
		t.Fatal(err)
	}
	from = len(serverLog(B, 0))
	if err := B.Restart(); err != nil {
		t.Fatalf("a start that isn't forced, after one that was: %v", err)
	}
	if strings.Contains(serverLog(B, from), warning) {
		t.Error("still warns that the start is forced")
	}
	z.nodeId(a, bindB)
}
