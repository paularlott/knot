package driver_badgerdb

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
)

// A deleted record is remembered for 10 days, so that a server away for 7 hears
// of it, and is then removed.
func TestDeletedRecordsExpire(t *testing.T) {
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	t.Cleanup(func() { config.SetServerConfig(prev) })
	db := &BadgerDbDriver{}
	if err := db.Connect(); err != nil {
		t.Fatal(err)
	}
	for id, r := range map[string]struct {
		deleted bool
		days    int
	}{"nine": {true, 9}, "eleven": {true, 11}, "live": {false, 11}} {
		at := hlc.FromTime(time.Now().Add(-time.Duration(r.days) * 24 * time.Hour))
		if err := db.SaveGroup(&model.Group{Id: id, Name: id, IsDeleted: r.deleted, UpdatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	db.cleanupObjectType("Groups", time.Now().UTC().Add(-garbageMaxAge), func(data []byte) (bool, time.Time, error) {
		var obj model.Group
		err := json.Unmarshal(data, &obj)
		return obj.IsDeleted, obj.UpdatedAt.Time(), err
	})
	for id, kept := range map[string]bool{"nine": true, "eleven": false, "live": true} {
		if _, err := db.GetGroup(id); (err == nil) != kept {
			t.Errorf("%s: kept %v, want %v (%v)", id, err == nil, kept, err)
		}
	}
}
