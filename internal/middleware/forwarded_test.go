package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// A request another server forwards for a space or volume just made there
// waits for the record to reach this server.
func TestApiAuthAwaitsForwardedRecord(t *testing.T) {
	prevCfg := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{
		BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()},
		Cluster:  config.ClusterConfig{Key: "cluster-key"},
	})
	t.Cleanup(func() { config.SetServerConfig(prevCfg) })

	db := database.GetInstance()
	user := &model.User{Id: "fwd-user", Username: "fwd", Email: "fwd@example.com", Active: true}
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}

	space := func(id string) *model.Space {
		return &model.Space{Id: id, UserId: user.Id, Name: id + "-name", TemplateId: id + "-template"}
	}
	saveSpace := func(id string) error {
		if err := db.SaveSpace(space(id), nil); err != nil {
			return err
		}
		time.Sleep(100 * time.Millisecond) // the template can come after its space
		return db.SaveTemplate(&model.Template{Id: id + "-template", Name: id}, nil)
	}
	hasSpace := func(id string) bool {
		_, spaceErr := db.GetSpace(id)
		_, templateErr := db.GetTemplate(id + "-template")
		return spaceErr == nil && templateErr == nil
	}
	tests := map[string]struct {
		path   string
		arrive func() error
		has    func() bool
	}{
		"space by ID": {
			"/api/spaces/fwd-1/start",
			func() error { return saveSpace("fwd-1") },
			func() bool { return hasSpace("fwd-1") },
		},
		"space by name": {
			"/api/spaces/fwd-2-name/start",
			func() error { return saveSpace("fwd-2") },
			func() bool { return hasSpace("fwd-2") },
		},
		"volume": {
			"/api/volumes/fwd-3/start",
			func() error { return db.SaveVolume(&model.Volume{Id: "fwd-3", Name: "fwd-vol"}, nil) },
			func() bool { _, err := db.GetVolume("fwd-3"); return err == nil },
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			reached, had := false, false
			mux := http.NewServeMux()
			handler := ApiAuth(func(w http.ResponseWriter, r *http.Request) { reached, had = true, tt.has() })
			mux.HandleFunc("POST /api/spaces/{space_id}/start", handler)
			mux.HandleFunc("POST /api/volumes/{volume_id}/start", handler)

			req := httptest.NewRequest("POST", tt.path, nil)
			req.Header.Set("X-Cluster-Key", "cluster-key")
			req.Header.Set("X-Cluster-User-Id", user.Id)
			saved := make(chan error, 1)
			go func() {
				time.Sleep(200 * time.Millisecond)
				saved <- tt.arrive()
			}()
			mux.ServeHTTP(httptest.NewRecorder(), req)
			if err := <-saved; err != nil {
				t.Fatal(err)
			}
			if !reached || !had {
				t.Errorf("handler reached = %v, with the record = %v", reached, had)
			}
		})
	}
}
