package configwizard

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An explicit restricted vsock port of 0 (restricted KVM off) survives the
// prefill into the form, so the generated TOML keeps it; an absent one stays
// blank for the default.
func TestPrefillRestrictedVsockPortZero(t *testing.T) {
	render := func(content string) (Form, string) {
		path := filepath.Join(t.TempDir(), "knot.toml")
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		form := FormFromConfig(DefaultForm(), path)
		rec := httptest.NewRecorder()
		renderWizard(rec, form, path, true, Options{})
		return form, rec.Body.String()
	}

	form, html := render("[server.restricted]\nvsock_port = 0\n")
	if form.RestrictedVsockPort == nil || *form.RestrictedVsockPort != 0 {
		t.Fatalf("explicit 0 lost in prefill: %v", form.RestrictedVsockPort)
	}
	if !strings.Contains(html, `id="restricted_vsock_port" min="0" value="0"`) {
		t.Error("explicit 0 not rendered into the form")
	}

	form, html = render("[server]\nlisten = \":3000\"\n")
	if form.RestrictedVsockPort != nil {
		t.Fatalf("absent port prefilled as %d", *form.RestrictedVsockPort)
	}
	if !strings.Contains(html, `id="restricted_vsock_port" min="0" value=""`) {
		t.Error("absent port not rendered blank")
	}
}
