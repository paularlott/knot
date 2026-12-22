package database

import (
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2"

	"github.com/paularlott/knot/internal/config"
)

// Servers gossip sessions unless they share the storage. A Redis enabled for
// the sessions alone is shared; as the main database it is the server's own.
func TestIsSessionDriverShared(t *testing.T) {
	redis := config.RedisConfig{Enabled: true, Hosts: []string{miniredis.RunT(t).Addr()}}
	for name, tt := range map[string]struct {
		redis  config.RedisConfig
		badger bool
		want   bool
	}{
		"Redis is the database":        {redis: redis, want: false},
		"Redis holds the sessions":     {redis: redis, badger: true, want: true},
		"no Redis, sessions in memory": {badger: true, want: false},
	} {
		t.Run(name, func(t *testing.T) {
			prevCfg, prevDb, prevSession, prevShared := config.GetServerConfig(), dbInstance, dbSessionInstance, dbSessionShared
			once, dbInstance, dbSessionInstance, dbSessionShared = sync.Once{}, nil, nil, false
			config.SetServerConfig(&config.ServerConfig{
				Redis:    tt.redis,
				BadgerDB: config.BadgerDBConfig{Enabled: tt.badger, Path: t.TempDir()},
			})
			t.Cleanup(func() {
				config.SetServerConfig(prevCfg)
				once, dbInstance, dbSessionInstance, dbSessionShared = sync.Once{}, prevDb, prevSession, prevShared
			})

			if got := IsSessionDriverShared(); got != tt.want {
				t.Errorf("shared = %v, want %v", got, tt.want)
			}
		})
	}
}
