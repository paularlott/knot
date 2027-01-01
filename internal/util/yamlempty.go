package util

import "strings"

// YAMLIsEmpty reports whether text holds no YAML content: only blank lines,
// comments and bare document markers (--- and ...). Broken YAML is content.
func YAMLIsEmpty(text string) bool {
	for _, line := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' }) {
		// A marker counts only at the start of its line, with a space after it.
		if rest, ok := strings.CutPrefix(line, "---"); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
			line = rest
		} else if rest, ok := strings.CutPrefix(line, "..."); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
			line = rest
		}
		if strings.TrimSpace(line) != "" && !strings.HasPrefix(strings.TrimLeft(line, " \t"), "#") {
			return false
		}
	}
	return true
}
