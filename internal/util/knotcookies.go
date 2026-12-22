package util

import (
	"net/http"
	"strings"
)

// KnotCookiePrefix starts the name of every cookie knot sets, after the
// "__Host-" prefix an https server adds.
const KnotCookiePrefix = "__KNOT_"

// StripKnotCookies removes knot's own cookies from a request headed for a
// space or tunnel. What runs there is the user's code: given the session
// cookie of whoever opened the page, it could act as them. The space's own
// cookies pass through unchanged.
func StripKnotCookies(h http.Header) {
	lines := h.Values("Cookie")
	if len(lines) == 0 {
		return
	}

	var kept []string
	for _, line := range lines {
		for _, part := range strings.Split(line, ";") {
			part = strings.TrimSpace(part)
			name, _, _ := strings.Cut(part, "=")
			name = strings.TrimPrefix(strings.TrimSpace(name), "__Host-")
			if part == "" || strings.HasPrefix(name, KnotCookiePrefix) {
				continue
			}
			kept = append(kept, part)
		}
	}

	h.Del("Cookie")
	if len(kept) > 0 {
		h.Set("Cookie", strings.Join(kept, "; "))
	}
}

// StripKnotSetCookies removes cookies with knot's names from a space's
// response. On an http server, where the names have no "__Host-" prefix, one
// set for the parent domain would be sent to knot as its own.
func StripKnotSetCookies(h http.Header) {
	lines := h.Values("Set-Cookie")
	if len(lines) == 0 {
		return
	}

	var kept []string
	for _, line := range lines {
		// A browser sends a cookie with an empty name as its value alone, so
		// "=__KNOT_X=1" comes back as one of knot's.
		name := strings.TrimPrefix(strings.TrimLeft(line, "= \t"), "__Host-")
		if !strings.HasPrefix(name, KnotCookiePrefix) {
			kept = append(kept, line)
		}
	}

	h.Del("Set-Cookie")
	for _, line := range kept {
		h.Add("Set-Cookie", line)
	}
}
