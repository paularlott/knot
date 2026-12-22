package pluginfetch

import (
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/scriptling"
)

var (
	publicDef   = regexp.MustCompile(`(?ms)^def ([a-zA-Z]\w*)\((.*?)\):`)
	publicConst = regexp.MustCompile(`(?m)^([A-Z][A-Z0-9_]*) = (.+)$`)
)

// publicSurface returns a module's public functions with their arguments,
// and its public constants with their values.
func publicSurface(source []byte) map[string]string {
	surface := map[string]string{}
	for _, m := range publicDef.FindAllStringSubmatch(string(source), -1) {
		surface[m[1]] = "(" + strings.Join(strings.Fields(m[2]), " ") + ")"
	}
	for _, m := range publicConst.FindAllStringSubmatch(string(source), -1) {
		surface[m[1]] = m[2]
	}
	return surface
}

// TestVariantSignatures checks each plugin variant has the public surface of
// the module it replaces, as the other knot.* modules call either.
func TestVariantSignatures(t *testing.T) {
	entries, err := os.ReadDir("lib/knot")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		variant, err := os.ReadFile("lib/knot/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		original, err := scriptling.EmbeddedLibs.ReadFile("lib/knot/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		got, want := publicSurface(variant), publicSurface(original)
		if len(want) == 0 {
			t.Errorf("%s: no public functions found", e.Name())
		}
		for name := range want {
			if got[name] != want[name] {
				t.Errorf("%s: %s is %q in the plugin variant, want %q", e.Name(), name, got[name], want[name])
			}
			delete(got, name)
		}
		if len(got) > 0 {
			t.Errorf("%s: only in the plugin variant: %v", e.Name(), reflect.ValueOf(got).MapKeys())
		}
	}
}
