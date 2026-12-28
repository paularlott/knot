package cluster

import (
	"fmt"
	"time"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
)

const heartbeatInterval = time.Hour

// CheckAbsence returns why this server must not start: it was out of its
// cluster for so long that the others may have forgotten what was deleted
// meanwhile, and would take it all back from this one. Call it before anything
// uses the records.
//
// Having an address in a cluster is what counts, not having peers: a server may
// list none and be listed by the others. A leaf has no such address, and needs
// no check: it sends its origin server no records.
func CheckAbsence() error {
	cfg := config.GetServerConfig()
	logger := log.WithGroup("cluster")

	if cfg.Cluster.ForceStart {
		logger.Warn("cluster-force-start is set: this server starts however long it was off, and can bring deleted files, spaces and users back to the other servers. Remove it once the server is up")
	}
	if cfg.Cluster.AdvertiseAddr == "" {
		return nil
	}

	last, err := lastHeartbeat(database.GetInstance())
	if err != nil {
		return fmt.Errorf("reading when this server last ran: %w", err)
	}
	now := time.Now().UTC()
	if last.After(now) {
		logger.Warn("this server last ran at a time that is still to come: its clock is wrong, or was", "last_ran", last.Format(time.RFC3339), "now", now.Format(time.RFC3339))
	}
	if cfg.Cluster.ForceStart {
		return nil
	}
	return checkAbsence(last, now)
}

// checkAbsence is CheckAbsence for a server that last ran at last, zero when
// that isn't known, as on a new server.
func checkAbsence(last, now time.Time) error {
	away := now.Sub(last)
	if last.IsZero() || away <= model.MaxServerAbsence {
		return nil
	}
	const day = 24 * time.Hour
	return fmt.Errorf("not starting: this server last ran in its cluster at %s, %d days before the time on its clock now, %s. "+
		"After more than %d days away it can bring deleted files, spaces and users back to the other servers. "+
		"If a time is wrong, correct the clock. If the whole cluster was off, start every server once with --cluster-force-start. "+
		"Otherwise read https://getknot.dev/docs/configuration/cluster-mode/replacing-a-server/#a-server-that-was-off-for-more-than-7-days first",
		last.Format(time.RFC3339), away/day, now.Format(time.RFC3339), model.MaxServerAbsence/day)
}

// startHeartbeat records now and every hour that this server runs in a cluster.
// A server on its own doesn't: its records go stale against a cluster it was in,
// or is put back into.
func (c *Cluster) startHeartbeat() {
	db := database.GetInstance()

	// One from the future stays until the hourly one replaces it: if it is the
	// clock now that is behind, until it is set, a restart after that would find
	// this server to have been off for years.
	if last, err := lastHeartbeat(db); err != nil || !last.After(time.Now()) {
		c.saveHeartbeat(db, time.Now())
	}

	go func() {
		ticker := time.NewTicker(heartbeatInterval)
		defer ticker.Stop()
		for range ticker.C {
			c.saveHeartbeat(db, time.Now())
		}
	}()
}

func (c *Cluster) saveHeartbeat(db database.DbDriver, now time.Time) {
	if err := db.SaveCfgValue(&model.CfgValue{Name: model.HeartbeatCfgName, Value: now.UTC().Format(time.RFC3339)}); err != nil {
		c.logger.WithError(err).Error("failed to record that this server is running")
	}
}

// lastHeartbeat returns when this server last ran in a cluster, zero when that
// was never recorded.
func lastHeartbeat(db database.DbDriver) (time.Time, error) {
	v, err := db.GetCfgValue(model.HeartbeatCfgName)
	if database.IsNotFound(err) || err == nil && (v == nil || v.Value == "") {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	last, err := time.Parse(time.RFC3339, v.Value)
	if err != nil {
		// Not one this server wrote, so it says nothing
		log.WithGroup("cluster").Warn("ignoring an unreadable record of when this server last ran", "value", v.Value)
		return time.Time{}, nil
	}
	return last, nil
}
