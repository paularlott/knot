package proxy

import (
	"net/http"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/middleware"
)

func Routes(router *http.ServeMux, cfg *config.ServerConfig) {
	router.HandleFunc("GET /proxy/spaces/{space_id}/code-server/", middleware.ApiAuth(HandleSpacesCodeServerProxy))
	router.HandleFunc("GET /proxy/spaces/{space_id}/terminal/{shell}", middleware.ApiAuth(HandleSpacesTerminalProxy))
	router.HandleFunc("GET /proxy/spaces/{space_id}/console", middleware.ApiAuth(HandleSpacesConsoleProxy))
	router.HandleFunc("GET /proxy/spaces/{space_id}/vnc", middleware.ApiAuth(HandleSpacesVNCProxy))
	router.HandleFunc("GET /proxy/vnc-login", middleware.WebAuth(HandleVNCLogin))

	router.HandleFunc("GET /proxy/spaces/{space_name}/port/{port}", middleware.ApiAuth(HandleSpacesPortProxy))
	router.HandleFunc("GET /proxy/spaces/{space_name}/ssh/", middleware.ApiAuth(HandleSpacesSSHProxy))

	router.HandleFunc("GET /tunnel/spaces/{space_name}/{port}", middleware.ApiAuth(handlePortTunnel))
}

// Setup proxying of URLs to ports within spaces
func PortRoutes() *http.ServeMux {
	router := http.NewServeMux()
	router.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// VNC subdomains require an authenticated session (same as the SSH and
		// terminal proxies), carried by their own cookie. Regular web ports
		// remain reachable by URL.
		if isVNCSubdomain(r.Host) {
			handleVNCHost(w, r)
			return
		}
		HandleSpacesWebPortProxy(w, r)
	})
	return router
}

// isVNCSubdomain reports whether the wildcard host targets web VNC, i.e. the
// host is "<owner>--<space>--vnc" directly under the wildcard domain.
func isVNCSubdomain(host string) bool {
	h, ok := parseWebHost(host, config.GetServerConfig().WildcardHostDomain(), false)
	return ok && h.Port == "vnc"
}
