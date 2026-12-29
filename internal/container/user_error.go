package container

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// CommandError is a command that failed, with its whole command line.
type CommandError struct {
	Name   string
	Args   []string
	Err    error
	Output string // what it printed about it
}

func (e *CommandError) Error() string {
	return fmt.Sprintf("%s %s: %v: %s", e.Name, strings.Join(e.Args, " "), e.Err, e.Output)
}

func (e *CommandError) Unwrap() error { return e.Err }

var (
	urlPattern = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*:/+)([^\s"'\\<>]+)`)
	// The options of a mount that failed, as of a volume on a file server.
	loginPattern = regexp.MustCompile(`(?i)\b(user|username|pass|password)=[^\s"',\\]+`)
)

// UserError is the text of err for the start-up log. The space's user reads
// that, who may not be allowed to see its template, so what the template can
// hold is left out: the arguments of a command, the user info and query of a
// URL, the login of a mount, and the values in env, as NAME=value.
func UserError(err error, env ...string) string {
	text := err.Error()

	var command *CommandError
	if errors.As(err, &command) {
		said := command.Output
		if said == "" {
			said = command.Err.Error()
		}
		text = strings.ReplaceAll(text, command.Error(), command.Name+": "+said)
	}

	// Longest first, as one can be part of another. A short value is only
	// looked for with its name: it can be part of any word.
	values := []string{}
	for _, entry := range env {
		if name, value, ok := strings.Cut(entry, "="); ok && value != "" {
			text = strings.ReplaceAll(text, entry, name+"=***")
			if len(value) >= 8 {
				values = append(values, value)
			}
		}
	}
	slices.SortFunc(values, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	for _, value := range values {
		text = strings.ReplaceAll(text, value, "***")
	}

	text = urlPattern.ReplaceAllStringFunc(text, func(match string) string {
		parts := urlPattern.FindStringSubmatch(match)
		rest := parts[2]
		if end := strings.IndexAny(rest, "?#"); end >= 0 {
			after := ""
			if strings.HasSuffix(rest, ":") { // of the text, not the URL
				after = ":"
			}
			rest = rest[:end] + after
		}
		host, path, slash := strings.Cut(rest, "/")
		host = host[strings.LastIndex(host, "@")+1:]
		if slash {
			host += "/"
		}
		return parts[1] + host + path
	})
	return loginPattern.ReplaceAllString(text, "$1=***")
}
