package web

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Toasts name jobs, which a space's agent reports, and other things users
// choose, so they are shown as text. Only the chat window renders HTML.
func TestTemplatesShowText(t *testing.T) {
	err := filepath.WalkDir("templates", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() == "chat.tmpl" {
			return err
		}
		content, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(content), "x-html") {
			t.Errorf("%s renders HTML with x-html", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
