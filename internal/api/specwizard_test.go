package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/middleware"
)

// TestHandleGetCapabilities checks the shape the wizard's capability picker
// consumes: a capabilities array of {name, description} with canonical names.
func TestHandleGetCapabilities(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/capabilities", nil)
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()

	HandleGetCapabilities(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var resp apiclient.CapabilitiesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v (body %s)", err, rec.Body.String())
	}
	if len(resp.Capabilities) == 0 {
		t.Fatal("no capabilities returned")
	}
	found := false
	for _, c := range resp.Capabilities {
		if !strings.HasPrefix(c.Name, "CAP_") {
			t.Errorf("capability %q is not in canonical form", c.Name)
		}
		if strings.TrimSpace(c.Description) == "" {
			t.Errorf("capability %q has no description", c.Name)
		}
		if c.Name == "CAP_NET_ADMIN" {
			found = true
		}
	}
	if !found {
		t.Error("CAP_NET_ADMIN missing from the catalog response")
	}
}

// TestHandleGetCloudImages covers GET /api/cloud-images behind the permission
// its route uses: names only for those who may manage templates, and an empty
// list, never an error or a path, when there is nothing to offer.
func TestHandleGetCloudImages(t *testing.T) {
	prev := config.GetServerConfig()
	t.Cleanup(func() { config.SetServerConfig(prev) })
	model.SetRoleCache(nil)

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ubuntu-26.04.qcow2"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	admin := &model.User{Id: "admin", Roles: []string{model.RoleAdminUUID}}

	tests := []struct {
		name     string
		user     *model.User
		dir      string
		backends []string
		status   int
		want     []string
	}{
		{"template manager", admin, dir, nil, http.StatusOK, []string{"ubuntu-26.04"}},
		{"KVM enabled", admin, dir, []string{"kvm"}, http.StatusOK, []string{"ubuntu-26.04"}},
		{"no permission", &model.User{Id: "user"}, dir, nil, http.StatusForbidden, nil},
		{"empty library", admin, t.TempDir(), nil, http.StatusOK, []string{}},
		{"missing library", admin, filepath.Join(dir, "missing"), nil, http.StatusOK, []string{}},
		{"KVM not enabled", admin, dir, []string{"docker"}, http.StatusOK, []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config.SetServerConfig(&config.ServerConfig{
				KVM:             config.KVMConfig{CloudImagePath: tt.dir},
				EnabledBackends: tt.backends,
			})
			req := httptest.NewRequest(http.MethodGet, "/api/cloud-images", nil)
			req.Header.Set("Accept", "application/json")
			req = req.WithContext(context.WithValue(req.Context(), "user", tt.user))
			rec := httptest.NewRecorder()

			middleware.ApiPermissionManageTemplates(HandleGetCloudImages)(rec, req)

			body := rec.Body.String()
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d, body = %s", rec.Code, tt.status, body)
			}
			if strings.Contains(body, dir) || strings.Contains(body, tt.dir) {
				t.Errorf("the library's path is in the answer: %s", body)
			}
			if tt.status != http.StatusOK {
				return
			}
			var resp apiclient.CloudImagesResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v (body %s)", err, body)
			}
			if resp.Images == nil || !slices.Equal(resp.Images, tt.want) {
				t.Errorf("images = %#v, want %#v", resp.Images, tt.want)
			}
		})
	}
}
