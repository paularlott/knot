package cluster

import (
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
)

// heartbeatServer has the test's server in a cluster, or not when addr is empty.
func heartbeatServer(t *testing.T, addr string) (*Cluster, database.DbDriver) {
	t.Helper()
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	config.GetServerConfig().Cluster.AdvertiseAddr = addr
	db := database.GetInstance()
	t.Cleanup(func() {
		setHeartbeat(t, db, "")
		config.SetServerConfig(prev)
	})
	return &Cluster{logger: log.WithGroup("cluster")}, db
}

func setHeartbeat(t *testing.T, db database.DbDriver, value string) {
	t.Helper()
	if err := db.SaveCfgValue(&model.CfgValue{Name: model.HeartbeatCfgName, Value: value}); err != nil {
		t.Fatal(err)
	}
}

func TestCheckAbsence(t *testing.T) {
	const addr, day = "127.0.0.1:1", 24 * time.Hour
	ago := func(d time.Duration) string { return time.Now().UTC().Add(-d).Format(time.RFC3339) }
	for _, c := range []struct {
		name    string
		addr    string // none for a server on its own
		leaf    bool
		last    string
		force   bool
		refused bool
	}{
		{name: "no heartbeat", addr: addr},
		{name: "fresh", addr: addr, last: ago(time.Minute)},
		{name: "6.9 days", addr: addr, last: ago(69 * day / 10)},
		{name: "7.1 days", addr: addr, last: ago(71 * day / 10), refused: true},
		{name: "years", addr: addr, last: "1970-01-01T00:00:00Z", refused: true},
		{name: "future", addr: addr, last: ago(-400 * day)},
		{name: "not a time", addr: addr, last: "yesterday"},
		{name: "forced", addr: addr, last: ago(30 * day), force: true},
		{name: "solo", last: ago(30 * day)},
		{name: "leaf", leaf: true, last: ago(30 * day)},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, db := heartbeatServer(t, c.addr)
			config.GetServerConfig().LeafNode = c.leaf
			config.GetServerConfig().Cluster.ForceStart = c.force
			setHeartbeat(t, db, c.last)

			err := CheckAbsence()
			if (err != nil) != c.refused {
				t.Fatalf("refused %v, want %v: %v", err != nil, c.refused, err)
			}
			if err != nil {
				for _, want := range []string{c.last, time.Now().UTC().Format("2006-01-02T"), "--cluster-force-start", "more than 7 days", "/replacing-a-server/#a-server-that-was-off-for-more-than-7-days"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("%q doesn't say %q", err, want)
					}
				}
			}
			// Asking changes nothing, so a server restarted over and over is
			// refused each time.
			if v, err := db.GetCfgValue(model.HeartbeatCfgName); err != nil || v.Value != c.last {
				t.Errorf("the heartbeat became %v, %v", v, err)
			}
		})
	}
}

// A server that was never in a cluster has no heartbeat at all, not an empty one.
func TestLastHeartbeatMissing(t *testing.T) {
	db := missingCfg{}
	if last, err := lastHeartbeat(db); err != nil || !last.IsZero() {
		t.Errorf("%v, %v", last, err)
	}
}

type missingCfg struct{ database.DbDriver }

func (missingCfg) GetCfgValue(string) (*model.CfgValue, error) { return nil, errMissingCfg{} }

type errMissingCfg struct{}

func (errMissingCfg) Error() string { return "config not found" } // as the SQL drivers say

func TestHeartbeatIsWritten(t *testing.T) {
	c, db := heartbeatServer(t, "127.0.0.1:1")
	last := func() time.Time {
		t.Helper()
		last, err := lastHeartbeat(db)
		if err != nil {
			t.Fatal(err)
		}
		return last
	}

	setHeartbeat(t, db, time.Now().UTC().Add(-time.Hour).Format(time.RFC3339))
	c.startHeartbeat()
	if since := time.Since(last()); since < 0 || since > time.Minute {
		t.Errorf("the heartbeat is %v old once started", since)
	}

	// The clock may be the one that is wrong, until it is set.
	ahead := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	setHeartbeat(t, db, ahead.Format(time.RFC3339))
	c.startHeartbeat()
	if got := last(); !got.Equal(ahead) {
		t.Errorf("a start replaced the later heartbeat %v with %v", ahead, got)
	}
	c.saveHeartbeat(db, time.Now())
	if since := time.Since(last()); since < 0 || since > time.Minute {
		t.Errorf("the hourly heartbeat left one %v old", since)
	}
}
