package nomad

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// A job that ends by itself while the space is starting is a failed start; one
// that was stopped or removed, or that ran, isn't.
func TestMonitorRecordsFailedStart(t *testing.T) {
	for name, tt := range map[string]struct {
		code            int
		job             string
		wasDeployed     bool
		deployed, fails bool
	}{
		"ended by itself":         {200, `{"Status":"dead","Stop":false}`, false, false, true},
		"stopped while starting":  {200, `{"Status":"dead","Stop":true}`, false, false, false},
		"removed while starting":  {404, `{}`, false, false, false},
		"runs":                    {200, `{"Status":"running","Stop":false}`, false, true, false},
		"stopped once it ran":     {200, `{"Status":"dead","Stop":true}`, true, false, false},
		"ended as it was stopped": {200, `{"Status":"dead","Stop":false}`, true, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.code)
				fmt.Fprint(w, tt.job)
			}))
			defer srv.Close()
			prev := config.GetServerConfig()
			config.SetServerConfig(&config.ServerConfig{BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}, Nomad: config.NomadConfig{Host: srv.URL}})
			defer config.SetServerConfig(prev)

			id := uuid.NewString()
			space := &model.Space{Id: id, Name: id, UserId: "u", ContainerId: "job", IsPending: true, IsDeployed: tt.wasDeployed}
			db := database.GetInstance()
			if err := db.SaveSpace(space, nil); err != nil {
				t.Fatal(err)
			}
			client, err := NewClient()
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			client.MonitorJobState(space, func() { close(done) })
			<-done
			now, err := db.GetSpace(id)
			if err != nil || now.IsPending || now.IsDeployed != tt.deployed || now.StartFailed != tt.fails {
				t.Errorf("pending %v, deployed %v, start failed %v, %v", now.IsPending, now.IsDeployed, now.StartFailed, err)
			}
		})
	}
}
