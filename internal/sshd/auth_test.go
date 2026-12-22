package sshd

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// With GitHub out of reach, a person no longer sent still loses access, and
// those who stay keep the keys last downloaded.
func TestUpdateAuthorizedKeysGitHubDown(t *testing.T) {
	down := false
	prev := http.DefaultTransport
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if down {
			return nil, errors.New("no route to host")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ssh-ed25519 github" + r.URL.Path + "\n")), Request: r}, nil
	})
	t.Cleanup(func() {
		http.DefaultTransport = prev
		UpdateAuthorizedKeys(nil, nil)
	})

	want := func(keys ...string) {
		t.Helper()
		if !slices.Equal(authorizedKeys, keys) {
			t.Errorf("authorized keys %q, want %q", authorizedKeys, keys)
		}
	}
	UpdateAuthorizedKeys([]string{"ssh-ed25519 owner", "ssh-ed25519 ann"}, []string{"owner"})
	want("ssh-ed25519 github/owner.keys", "ssh-ed25519 owner", "ssh-ed25519 ann")

	down = true
	UpdateAuthorizedKeys([]string{"ssh-ed25519 owner"}, []string{"owner", "never-downloaded"})
	want("ssh-ed25519 github/owner.keys", "ssh-ed25519 owner")
}
