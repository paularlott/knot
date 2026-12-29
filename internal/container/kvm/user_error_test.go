package kvm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/container"
)

// What the start-up log shows of a failed command or download has neither the
// command line nor the key of a signed URL. The error itself has them.
func TestUserErrorHidesTheTemplate(t *testing.T) {
	c := NewClient()
	_, err := c.runCommand(context.Background(), "sh", "-c", "echo no such network >&2; exit 1 # secret")
	if err == nil || !strings.Contains(err.Error(), "secret") {
		t.Errorf("command: %v", err)
	} else if got := container.UserError(err); got != "sh: no such network" {
		t.Errorf("command: %s", got)
	}

	srv := httptest.NewServer(http.NotFoundHandler())
	url := strings.Replace(srv.URL, "://", "://bob:secret@", 1) + "/base.qcow2?sig=secret"
	for _, down := range []bool{false, true} {
		if down {
			srv.Close()
		}
		err := c.downloadFile(context.Background(), url, filepath.Join(t.TempDir(), "base.qcow2"))
		if err == nil || !strings.Contains(err.Error(), "secret") {
			t.Errorf("download, server down %v: %v", down, err)
		} else if got := container.UserError(err); strings.Contains(got, "secret") || strings.Contains(got, "bob") || !strings.Contains(got, srv.URL+"/base.qcow2") {
			t.Errorf("download, server down %v: %s", down, got)
		}
	}
}
