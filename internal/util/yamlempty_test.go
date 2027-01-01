package util

import "testing"

func TestYAMLIsEmpty(t *testing.T) {
	for text, want := range map[string]bool{
		"":                              true,
		" \n\t\n":                       true,
		"# a":                           true,
		"# a\r\n\r\n  # b\r\n":          true,
		"\t# a\n":                       true,
		"---\n# a\n...\n":               true,
		"--- # a\n":                     true,
		"---":                           true,
		"# a\nvolumes:\n":               false,
		"# a\rvolumes:\r":               false,
		"volumes: {}":                   false,
		"{}":                            false,
		"null":                          false,
		"--- null":                      false,
		"---# a":                        false,
		" ---":                          false,
		"# a\n---\n---\nvolumes:\n":     false,
		"# a\nvolumes: [\n":             false,
		"volumes:\n  a: # a\n# b\n":     false,
		"\u00a0# not a comment to YAML": false,
	} {
		if got := YAMLIsEmpty(text); got != want {
			t.Errorf("YAMLIsEmpty(%q) = %v, want %v", text, got, want)
		}
	}
}
