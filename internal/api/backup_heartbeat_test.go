package api

import (
	"testing"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// A backup is restored into a server that is running: with the heartbeat it was
// made with, an old one would have that server refuse its next start.
func TestBackupLeavesOutHeartbeat(t *testing.T) {
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	t.Cleanup(func() { config.SetServerConfig(prev) })
	for _, name := range []string{model.HeartbeatCfgName, "kept"} {
		if err := database.GetInstance().SaveCfgValue(&model.CfgValue{Name: name, Value: "x"}); err != nil {
			t.Fatal(err)
		}
	}

	names := map[string]bool{}
	if err := streamKind(t.Context(), "cfg-values", "", "", "", func(v any) error {
		names[v.(*model.CfgValue).Name] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if names[model.HeartbeatCfgName] || !names["kept"] {
		t.Errorf("backed up %v", names)
	}
}
