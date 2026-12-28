package web

import (
	"crypto/md5"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/paularlott/knot/internal/filestore"
	"hash/fnv"
	"html/template"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/configwizard"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/oauth2"
	"github.com/paularlott/knot/internal/passkey"
	"github.com/paularlott/knot/internal/plugins"

	"github.com/paularlott/knot/internal/log"
)

var (
	//go:embed public_html/api-docs public_html/assets/css public_html/assets/js public_html/assets/openapi.json public_html/images public_html/icons public_html/index.html
	//go:embed public_html/site.webmanifest public_html/favicon.ico public_html/*.png
	publicHTML embed.FS

	//go:embed templates/*.tmpl templates/partials/*.tmpl templates/layouts/*.tmpl
	tmplFiles embed.FS

	//go:embed agents/*.zip
	agentFiles embed.FS

	//go:embed packages/*.zip packages/*.sha256
	packageFiles embed.FS
)

// assetVersionKey keys version-stamped asset URLs (?_v=): a hash over
// every embedded asset (path + bytes), so the key changes if and only if
// any served byte does. Content addressing makes one cache policy correct
// for every build kind - no dev/release distinction, no stamping
// discipline.
var assetVersionKey = sync.OnceValue(func() string {
	assets, err := fs.Sub(publicHTML, "public_html/assets")
	if err != nil {
		return build.Version
	}
	h := fnv.New64a()
	err = fs.WalkDir(assets, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		f, err := assets.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		h.Write([]byte(p))
		if _, err := io.Copy(h, f); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return build.Version
	}
	return fmt.Sprintf("%s.x%016x", build.Version, h.Sum64())
})

func HandlePageNotFound(next *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pattern := next.Handler(r)
		if pattern == "" {
			showPageNotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func Routes(router *http.ServeMux, cfg *config.ServerConfig) {
	logger := log.WithGroup("server")
	logger.Info("adding routes")

	router.HandleFunc("GET /health", HandleHealthPage)

	// Serve static content
	router.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		// Serve index.html if path is empty
		fileName := strings.TrimPrefix(r.URL.Path, "/")
		if strings.HasSuffix(fileName, "/") || fileName == "" {
			fileName = fileName + "index.html"
		}

		if strings.Contains(fileName, "..") {
			http.Error(w, "Invalid file name", http.StatusBadRequest)
			return
		}

		// If server.html_path is given then serve the files from that path otherwise serve the embedded files
		htmlPath := cfg.HTMLPath
		if htmlPath != "" {
			// If the file does exist then return a 404
			info, err := os.Stat(filepath.Join(htmlPath, fileName))
			if os.IsNotExist(err) || info.IsDir() {
				// Deliberately no cache headers: a miss must not be
				// cacheable — a 404 here cached for hours would keep
				// answering for an API route registered later.
				showPageNotFound(w, r)
				return
			}

			// Add headers to allow caching for 4 hours
			w.Header().Set("Cache-Control", "public, max-age=14400")

			// Calculate the ETag and set it
			etag := fmt.Sprintf("%x", info.ModTime().Unix())
			w.Header().Set("ETag", etag)

			// Check if the ETag matches and return 304 if it does
			if match := r.Header.Get("If-None-Match"); match == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}

			// Serve the file
			fs := http.FileServer(http.Dir(htmlPath))
			fs.ServeHTTP(w, r)
		} else {
			fsys := fs.FS(publicHTML)
			contentStatic, _ := fs.Sub(fsys, "public_html")

			// Check if the file exists in the embedded files
			_, err := fs.Stat(contentStatic, fileName)
			if err != nil {
				showPageNotFound(w, r)
				return
			}

			// Content-addressed keys are safe to cache hard for every
			// build kind: the URL changes exactly when any served byte
			// does, and an unchanged asset answers 304.
			w.Header().Set("ETag", assetVersionKey())
			if strings.Contains(r.URL.RawQuery, "_v=") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				w.Header().Set("Cache-Control", "no-cache")
			}
			if match := r.Header.Get("If-None-Match"); match == assetVersionKey() {
				w.WriteHeader(http.StatusNotModified)
				return
			}

			fs := http.FileServer(http.FS(contentStatic))
			fs.ServeHTTP(w, r)
		}
	})

	// If serving user files then add the handler
	privateFilesPath := cfg.PrivateFilesPath
	if privateFilesPath != "" {
		router.HandleFunc("GET /private-files/", middleware.WebAuth(func(w http.ResponseWriter, r *http.Request) {
			serveFiles(w, r, "/private-files/", privateFilesPath)
		}))
	}

	publicFilesPath := cfg.PublicFilesPath
	if publicFilesPath != "" {
		router.HandleFunc("GET /public-files/", func(w http.ResponseWriter, r *http.Request) {
			serveFiles(w, r, "/public-files/", publicFilesPath)
		})
	}

	// Serve agent files
	router.HandleFunc("GET /agents/{agent_file}", func(w http.ResponseWriter, r *http.Request) {
		fileName := r.PathValue("agent_file")

		if strings.Contains(fileName, "..") {
			http.Error(w, "Invalid file name", http.StatusBadRequest)
			return
		}

		agentPath := cfg.AgentPath
		if agentPath != "" {
			// If the file does exist then return a 404
			info, err := os.Stat(filepath.Join(agentPath, fileName))
			if os.IsNotExist(err) || info.IsDir() {
				showPageNotFound(w, r)
				return
			}

			// Serve the file
			fs := http.StripPrefix("/agents", http.FileServer(http.Dir(agentPath)))
			fs.ServeHTTP(w, r)
		} else {
			// Check if the file exists in the embedded files
			fsys := fs.FS(agentFiles)
			contentStatic, _ := fs.Sub(fsys, "agents")
			_, err := fs.Stat(agentFiles, "agents/"+fileName)
			if err != nil {
				showPageNotFound(w, r)
				return
			}

			// Serve the file
			fs := http.StripPrefix("/agents", http.FileServer(http.FS(contentStatic)))
			fs.ServeHTTP(w, r)
		}
	})

	// Pre-compute ETags for embedded package files at startup from their SHA-256
	// content hash. This ensures the ETag changes when content changes and prevents
	// http.FileServer from overwriting our headers with static embedded-file values.
	embeddedPackageEtags := func() map[string]string {
		etags := map[string]string{}
		fsys, _ := fs.Sub(fs.FS(packageFiles), "packages")
		entries, err := fs.ReadDir(fsys, ".")
		if err != nil {
			return etags
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			data, err := fs.ReadFile(fsys, e.Name())
			if err != nil {
				continue
			}
			h := sha256.Sum256(data)
			etags[e.Name()] = `"` + hex.EncodeToString(h[:]) + `"`
		}
		return etags
	}()

	// Serve package files
	router.HandleFunc("GET /packages/{package_file}", func(w http.ResponseWriter, r *http.Request) {
		fileName := r.PathValue("package_file")

		if strings.Contains(fileName, "..") {
			http.Error(w, "Invalid file name", http.StatusBadRequest)
			return
		}

		packagePath := cfg.PackagePath
		if packagePath != "" {
			filePath := filepath.Join(packagePath, fileName)
			data, err := os.ReadFile(filePath)
			if err != nil {
				showPageNotFound(w, r)
				return
			}

			h := sha256.Sum256(data)
			etag := `"` + hex.EncodeToString(h[:]) + `"`
			w.Header().Set("ETag", etag)
			w.Header().Set("Cache-Control", "public, max-age=14400")

			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}

			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			w.Write(data) //nolint:errcheck
		} else {
			etag, ok := embeddedPackageEtags[fileName]
			if !ok {
				showPageNotFound(w, r)
				return
			}

			w.Header().Set("ETag", etag)
			w.Header().Set("Cache-Control", "public, max-age=14400")

			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}

			// Serve bytes directly — http.FileServer would overwrite our ETag header
			fsys, _ := fs.Sub(fs.FS(packageFiles), "packages")
			data, err := fs.ReadFile(fsys, fileName)
			if err != nil {
				showPageNotFound(w, r)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			w.Write(data) //nolint:errcheck
		}
	})

	// Group routes that require authentication
	router.HandleFunc("GET /clients", middleware.WebAuth(HandleClientsPage))
	router.HandleFunc("GET /sessions", middleware.WebAuth(HandleSimplePage))
	router.HandleFunc("GET /space-quota-reached", middleware.WebAuth(HandleSimplePage))
	router.HandleFunc("GET /profile", middleware.WebAuth(HandleUserProfilePage))
	router.HandleFunc("GET /logout", middleware.WebAuth(HandleLogoutPage))
	router.HandleFunc("POST /switch-user/{user_id}", middleware.WebAuth(HandleSwitchUserPage))
	router.HandleFunc("GET /usage", middleware.WebAuth(HandleSimplePage))
	router.HandleFunc("GET /terminal/{space_id}", middleware.WebAuth(HandleTerminalPage))
	router.HandleFunc("GET /terminal/{space_id}/{vsc}", middleware.WebAuth(HandleTerminalPage))
	router.HandleFunc("GET /vnc/{space_id}", middleware.WebAuth(HandleVNCPage))

	router.HandleFunc("GET /api-tokens", middleware.WebAuth(HandleSimplePage))

	router.HandleFunc("GET /spaces", middleware.WebAuth(HandleListSpaces))
	router.HandleFunc("GET /spaces/{user_id}", middleware.WebAuth(checkPermissionUseManageSpaces(HandleListSpaces)))
	router.HandleFunc("GET /spaces/create/{template_id}", middleware.WebAuth(checkPermissionUseManageSpaces(HandleSpacesCreate)))
	router.HandleFunc("GET /spaces/create/{template_id}/{user_id}", middleware.WebAuth(checkPermissionUseManageSpaces(HandleSpacesCreate)))
	router.HandleFunc("GET /spaces/edit/{space_id}", middleware.WebAuth(checkPermissionUseManageSpaces(HandleSpacesEdit)))

	router.HandleFunc("GET /templates", middleware.WebAuth(HandleSimplePage))

	router.HandleFunc("GET /variables", middleware.WebAuth(checkPermissionManageVariables(HandleSimplePage)))

	router.HandleFunc("GET /scripts", middleware.WebAuth(checkPermissionManageScripts(HandleSimplePage)))

	router.HandleFunc("GET /events", middleware.WebAuth(checkPermissionManageEvents(HandleSimplePage)))

	router.HandleFunc("GET /skills", middleware.WebAuth(checkPermissionManageSkills(HandleSimplePage)))

	router.HandleFunc("GET /commands", middleware.WebAuth(checkPermissionManageSlashCommands(HandleSimplePage)))

	router.HandleFunc("GET /mcp-servers", middleware.WebAuth(HandleSimplePage))

	router.HandleFunc("GET /stacks", middleware.WebAuth(checkPermissionStacks(HandleSimplePage)))

	router.HandleFunc("GET /users", middleware.WebAuth(checkPermissionManageUsers(HandleSimplePage)))

	router.HandleFunc("GET /groups", middleware.WebAuth(checkPermissionManageGroups(HandleSimplePage)))

	router.HandleFunc("GET /roles", middleware.WebAuth(checkPermissionManageRoles(HandleSimplePage)))

	// Plugin inventory (admin) and declared-plugin assets (logos). The whole
	// surface exists only when the plugins path produced anything — with no
	// plugins there is no page, no route, no trace. Assets are served
	// unauthenticated: a logo may replace the main page logo, which shows on
	// the login page before any session exists, and logos are admin-installed
	// branding. Only files a plugin declared at load are reachable.
	if plugins.GetRegistry().Present() {
		router.HandleFunc("GET /plugins", middleware.WebAuth(checkPermission(HandleSimplePage, model.PermissionViewPlugins)))
	}
	if plugins.GetRegistry() != nil {
		router.HandleFunc("GET /plugins/{plugin_name}/assets/{asset_path...}", HandlePluginAsset)
		router.HandleFunc("GET /plugins/{plugin_name}/{path...}", middleware.WebAuth(HandlePluginPage))
		// Actions POST to the same handler: the body's params drive the
		// plugin's logic and the JSON block document comes back for the
		// client to reconcile.
		router.HandleFunc("POST /plugins/{plugin_name}/{path...}", middleware.WebAuth(HandlePluginPage))
	}

	router.HandleFunc("GET /volumes", middleware.WebAuth(checkPermissionManageVolumes(HandleSimplePage)))

	// File storage browser, for users who can own buckets or have one
	// shared with them.
	if filestore.Get() != nil {
		router.HandleFunc("GET /files", middleware.WebAuth(checkFilesPage(HandleSimplePage)))
	}

	router.HandleFunc("GET /logs/{space_id}", middleware.WebAuth(HandleLogsPage))

	if cfg.ListenTunnel != "" {
		router.HandleFunc("GET /tunnels", middleware.WebAuth(checkPermissionUseTunnels(HandleSimplePage)))
	}

	if database.GetInstance().HasAuditLog() && cfg.Audit.Routing != "external" {
		router.HandleFunc("GET /audit-logs", middleware.WebAuth(checkPermissionViewAuditLogs(HandleSimplePage)))
	}

	router.HandleFunc("GET /logs/{space_id}/stream", middleware.ApiAuth(HandleLogsStream))
	router.HandleFunc("GET /space-io/{space_id}/run", middleware.ApiAuth(middleware.ApiPermissionRunCommands(HandleRunCommandStream)))
	router.HandleFunc("GET /space-io/{space_id}/copy", middleware.ApiAuth(middleware.ApiPermissionCopyFiles(HandleCopyFileStream)))
	router.HandleFunc("POST /space-io/{space_id}/port/forward", middleware.ApiAuth(HandlePortForward))
	router.HandleFunc("GET /space-io/{space_id}/port/list", middleware.ApiAuth(HandlePortList))
	router.HandleFunc("POST /space-io/{space_id}/port/stop", middleware.ApiAuth(HandlePortStop))
	router.HandleFunc("POST /space-io/{space_id}/port/throttle", middleware.ApiAuth(HandlePortThrottle))
	router.HandleFunc("POST /space-io/{space_id}/port/apply", middleware.ApiAuth(HandlePortApply))
	router.HandleFunc("POST /space-io/{space_id}/tunnel/start", middleware.ApiAuth(middleware.ApiPermissionUseTunnels(HandleTunnelStart)))
	router.HandleFunc("GET /space-io/{space_id}/tunnel/list", middleware.ApiAuth(middleware.ApiPermissionUseTunnels(HandleTunnelList)))
	router.HandleFunc("POST /space-io/{space_id}/tunnel/stop", middleware.ApiAuth(middleware.ApiPermissionUseTunnels(HandleTunnelStop)))
	router.HandleFunc("GET /space-io/{space_id}/jobs/list", middleware.ApiAuth(HandleJobsList))
	router.HandleFunc("POST /space-io/{space_id}/jobs/run", middleware.ApiAuth(middleware.ApiPermissionRunCommands(HandleJobsRun)))

	router.HandleFunc("GET /cluster-info", middleware.WebAuth(checkPermissionViewClusterInfo(HandleSimplePage)))

	// Routes without authentication
	if !middleware.HasUsers && cfg.Origin.Server == "" && cfg.Origin.Token == "" {
		router.HandleFunc("GET /initial-system-setup", HandleInitialSystemSetupPage)
	}
	router.HandleFunc("GET /login", HandleLoginPage)
	router.HandleFunc("GET /oauth/grant", middleware.WebAuth(HandleOAuth2GrantPage))
	router.HandleFunc("POST /oauth/grant", middleware.WebAuth(oauth2.HandleGrant))
	router.HandleFunc("GET /device", middleware.WebAuth(HandleDevicePage))
	router.HandleFunc("POST /device", middleware.WebAuth(HandleDeviceDecision))

	// If download path set then enable serving of the download folder
	downloadPath := cfg.DownloadPath
	if downloadPath != "" {
		logger.Info("enabling download endpoint, source folder", "downloadPath", downloadPath)

		router.HandleFunc("GET /download/", func(w http.ResponseWriter, r *http.Request) {
			filePath := r.URL.Path[len("/download/"):]

			if strings.Contains(filePath, "..") {
				http.Error(w, "Invalid file name", http.StatusBadRequest)
				return
			}

			http.ServeFile(w, r, filepath.Join(downloadPath, filePath))
		})
	}

	if cfg.TOTP.Enabled {
		router.HandleFunc("GET /qrcode/{code}", middleware.WebAuth(HandleCreateQRCode))
	}

	// Desktop mode: mount the setup wizard on the running server so an
	// admin can re-run it against the live config. Saving updates the
	// config file; a restart applies it.
	if cfg.DesktopMode {
		target := cfg.ConfigPath
		if target == "" {
			if home, err := os.UserHomeDir(); err == nil {
				target = filepath.Join(home, "."+config.CONFIG_DIR, config.CONFIG_FILE)
			}
		}
		opts := configwizard.Options{
			TargetPath:        target,
			AllowOverwrite:    true,
			Desktop:           true,
			BasePath:          "/setup/",
			AuditConfigWrites: true,
		}
		router.HandleFunc("GET /setup", middleware.WebAuth(checkAdmin(configwizard.PageHandler(opts))))
		router.HandleFunc("POST /setup/preview", middleware.WebAuth(checkAdmin(configwizard.PreviewHandler(opts))))
		router.HandleFunc("POST /setup/save", middleware.WebAuth(checkAdmin(configwizard.SaveHandler(opts))))
		router.Handle("GET /setup/static/", middleware.WebAuth(checkAdmin(func(w http.ResponseWriter, r *http.Request) {
			configwizard.StaticHandler().ServeHTTP(w, r)
		})))
	}
}

func serveFiles(w http.ResponseWriter, r *http.Request, urlBase string, filesPath string) {
	// Serve index.html if path is empty
	fileName := strings.TrimPrefix(r.URL.Path, urlBase)
	if strings.HasSuffix(fileName, "/") || fileName == "" {
		fileName = fileName + "index.html"
	}

	if strings.Contains(fileName, "..") {
		http.Error(w, "Invalid file name", http.StatusBadRequest)
		return
	}

	// Add headers to allow caching for 4 hours
	w.Header().Set("Cache-Control", "public, max-age=14400")

	// If the file does exist then return a 404
	info, err := os.Stat(filepath.Join(filesPath, fileName))
	if os.IsNotExist(err) || info.IsDir() {
		showPageNotFound(w, r)
		return
	}

	// Calculate the ETag and set it
	etag := fmt.Sprintf("%x", info.ModTime().Unix())
	w.Header().Set("ETag", etag)

	// Check if the ETag matches and return 304 if it does
	if match := r.Header.Get("If-None-Match"); match == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	// Serve the file
	fs := http.StripPrefix(urlBase, http.FileServer(http.Dir(filesPath)))
	fs.ServeHTTP(w, r)
}

func showPageNotFound(w http.ResponseWriter, r *http.Request) {
	tmpl, err := newTemplate("page-404.tmpl")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusNotFound)
	err = tmpl.Execute(w, map[string]interface{}{
		"version":      build.Version,
		"assetVersion": assetVersionKey(),
	})
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
}

func showPageForbidden(w http.ResponseWriter, r *http.Request) {
	tmpl, err := newTemplate("page-403.tmpl")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	user := r.Context().Value("user").(*model.User)
	canUseSpaces := user != nil && (user.HasPermission(model.PermissionUseSpaces) || user.HasPermission(model.PermissionManageSpaces))

	w.WriteHeader(http.StatusForbidden)
	err = tmpl.Execute(w, map[string]interface{}{
		"version":             build.Version,
		"assetVersion":        assetVersionKey(),
		"permissionUseSpaces": canUseSpaces,
	})
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
}

// Initialize a new template
func newTemplate(name string) (*template.Template, error) {
	cfg := config.GetServerConfig()

	if strings.Contains(name, "..") {
		return nil, errors.New("invalid template name")
	}

	// Add a function to allow passing of KV pairs to templates
	funcs := map[string]any{
		"map": func(pairs ...any) (map[string]any, error) {
			if len(pairs)%2 != 0 {
				return nil, errors.New("map requires key value pairs")
			}

			m := make(map[string]any, len(pairs)/2)

			for i := 0; i < len(pairs); i += 2 {
				key, ok := pairs[i].(string)

				if !ok {
					return nil, fmt.Errorf("type %T is not usable as map key", pairs[i])
				}
				m[key] = pairs[i+1]
			}
			return m, nil
		},
		"quote": func(s string) string {
			return strings.ReplaceAll(s, `"`, `\"`)
		},
	}

	// If server.template_path is given then serve the files from that path otherwise serve the embedded files
	templatePath := cfg.TemplatePath
	if templatePath != "" {
		// Check if template exists in the given template_path
		filePath := filepath.Join(templatePath, name)
		if _, err := os.Stat(filePath); os.IsNotExist(err) {
			return nil, errors.New("template not found")
		}

		// Create the template from the given template_path
		tmpl, err := template.New(name).Funcs(funcs).ParseGlob(filepath.Join(templatePath, "layouts", "*.tmpl"))
		if err != nil {
			return nil, err
		}
		tmpl, err = tmpl.ParseGlob(filepath.Join(templatePath, "partials", "*.tmpl"))
		if err != nil {
			return nil, err
		}
		tmpl, err = tmpl.ParseFiles(filePath)
		if err != nil {
			return nil, err
		}
		return tmpl, nil
	}

	// Embedded templates are immutable, so the parsed result is cached and
	// every render skips re-parsing the partials and layouts. The
	// server.template_path override above stays uncached — it exists for
	// live editing during development. The funcs are pure, so sharing the
	// parsed template across requests is safe.
	templateCacheMu.RLock()
	cached, ok := templateCache[name]
	templateCacheMu.RUnlock()
	if ok {
		return cached, nil
	}

	// Check if template exists
	file, err := tmplFiles.Open(fmt.Sprintf("templates/%s", name))
	if err != nil {
		return nil, errors.New("template not found")
	}
	file.Close()

	// Create the template
	tmpl, err := template.New(name).Funcs(funcs).ParseFS(tmplFiles, "templates/partials/*.tmpl", "templates/layouts/*.tmpl", fmt.Sprintf("templates/%s", name))
	if err != nil {
		return nil, err
	}

	templateCacheMu.Lock()
	templateCache[name] = tmpl
	templateCacheMu.Unlock()

	return tmpl, err
}

// templateCache memoizes newTemplate's embedded path: parsed templates are
// immutable and the funcs they carry are pure.
var (
	templateCacheMu sync.RWMutex
	templateCache   = map[string]*template.Template{}
)

func getCommonTemplateData(r *http.Request) (*model.User, map[string]interface{}) {
	user := r.Context().Value("user").(*model.User)
	cfg := config.GetServerConfig()

	withDownloads := false
	downloadPath := cfg.DownloadPath
	if downloadPath != "" {
		withDownloads = true
	}

	pluginLogoLight, pluginLogoDark := pluginLogoURLs(cfg)

	// JSON-encoded so Go templates can drop it straight into Alpine state.
	// template.JS is essential: html/template would otherwise JS-escape the
	// value inside the <script> tag, turning [] into the two-character
	// string "[]" — truthy, never "empty means all".
	enabledBackendsJSON, _ := json.Marshal(cfg.EnabledBackends)
	if cfg.EnabledBackends == nil {
		enabledBackendsJSON = []byte("[]")
	}
	enabledBackendsJS := template.JS(enabledBackendsJSON)

	data := map[string]interface{}{
		"enabledBackendsJSON": enabledBackendsJS,
		"username":            user.Username,
		"user_id":             user.Id, "user_email": user.Email,
		"preferredShell":                      user.PreferredShell,
		"user_email_md5":                      fmt.Sprintf("%x", md5.Sum([]byte(user.Email))),
		"withDownloads":                       withDownloads,
		"hideSupportLinks":                    cfg.UI.HideSupportLinks,
		"hideAPITokens":                       cfg.UI.HideAPITokens,
		"useGravatar":                         cfg.UI.EnableGravatar,
		"adminSectionActive":                  isAdminPath(r.URL.Path, cfg.LeafNode),
		"permissionBackup":                    user.HasPermission(model.PermissionBackup),
		"permissionManageUsers":               user.HasPermission(model.PermissionManageUsers),
		"permissionManageGroups":              user.HasPermission(model.PermissionManageGroups),
		"permissionManageRoles":               user.HasPermission(model.PermissionManageRoles),
		"permissionManageTemplates":           user.HasPermission(model.PermissionManageTemplates),
		"permissionManageVariables":           user.HasPermission(model.PermissionManageVariables),
		"permissionManageScripts":             user.HasPermission(model.PermissionManageScripts),
		"permissionManageEvents":              user.HasPermission(model.PermissionManageEvents),
		"permissionManageGlobalEvents":        user.HasPermission(model.PermissionManageGlobalEvents),
		"permissionExecuteScripts":            user.HasPermission(model.PermissionExecuteScripts),
		"permissionManageOwnScripts":          user.HasPermission(model.PermissionManageOwnScripts),
		"permissionExecuteOwnScripts":         user.HasPermission(model.PermissionExecuteOwnScripts),
		"permissionManageSkills":              user.HasPermission(model.PermissionManageGlobalSkills),
		"permissionManageOwnSkills":           user.HasPermission(model.PermissionManageOwnSkills),
		"permissionManageSlashCommands":       user.HasPermission(model.PermissionManageGlobalSlashCommands),
		"permissionManageOwnSlashCommands":    user.HasPermission(model.PermissionManageOwnSlashCommands),
		"canRunMCPCommands":                   cfg.LeafNode || user.IsAdmin(),
		"canForgetServers":                    user.IsAdmin(),
		"permissionManageStackDefinitions":    user.HasPermission(model.PermissionManageStackDefinitions),
		"permissionManageOwnStackDefinitions": user.HasPermission(model.PermissionManageOwnStackDefinitions) || cfg.LeafNode,
		"permissionUseStackDefinitions":       user.HasPermission(model.PermissionUseStackDefinitions) || cfg.LeafNode,
		"permissionManageSpaces":              user.HasPermission(model.PermissionManageSpaces),
		"permissionUsePools":                  user.HasPermission(model.PermissionUsePools),
		"permissionManageVolumes":             user.HasPermission(model.PermissionManageVolumes),
		"permissionUseSpaces":                 user.HasPermission(model.PermissionUseSpaces) || user.HasPermission(model.PermissionManageSpaces),
		"permissionSetSpaceDependencies":      user.HasPermission(model.PermissionSetSpaceDependencies),
		"permissionEditSpaceJobs":             user.HasPermission(model.PermissionEditSpaceJobs) || cfg.LeafNode,
		"permissionUseSpaceStartupScript":     user.HasPermission(model.PermissionUseSpaceStartupScript),
		"permissionUseTunnels":                user.HasPermission(model.PermissionUseTunnels) && cfg.ListenTunnel != "",
		"permissionViewAuditLogs":             user.HasPermission(model.PermissionViewAuditLogs) && database.GetInstance().HasAuditLog() && cfg.Audit.Routing != "external",
		"permissionDownloadAuditLogs":         user.HasPermission(model.PermissionDownloadAuditLogs) && database.GetInstance().HasAuditLog() && cfg.Audit.Routing != "external",
		"permissionTransferSpaces":            user.HasPermission(model.PermissionTransferSpaces),
		"permissionShareSpaces":               user.HasPermission(model.PermissionShareSpaces),
		"permissionViewClusterInfo":           user.HasPermission(model.PermissionClusterInfo) && cfg.Cluster.AdvertiseAddr != "",
		"permissionUseVNC":                    user.HasPermission(model.PermissionUseVNC) || cfg.LeafNode,
		"permissionUseWebTerminal":            user.HasPermission(model.PermissionUseWebTerminal) || cfg.LeafNode,
		"permissionUseSSH":                    user.HasPermission(model.PermissionUseSSH) || cfg.LeafNode,
		"permissionUseCodeServer":             user.HasPermission(model.PermissionUseCodeServer) || cfg.LeafNode,
		"permissionUseVSCodeTunnel":           user.HasPermission(model.PermissionUseVSCodeTunnel) || cfg.LeafNode,
		"permissionUseLogs":                   user.HasPermission(model.PermissionUseLogs) || cfg.LeafNode,
		"permissionRunCommands":               user.HasPermission(model.PermissionRunCommands) || cfg.LeafNode,
		"permissionCopyFiles":                 user.HasPermission(model.PermissionCopyFiles) || cfg.LeafNode,
		"permissionUseMCPServer":              user.HasPermission(model.PermissionUseMCPServer),
		"permissionUseWebAssistant":           user.HasPermission(model.PermissionUseWebAssistant),
		"version":                             build.Version,
		"assetVersion":                        assetVersionKey(),
		"buildDate":                           build.Date,
		"zone":                                cfg.Zone,
		"timezone":                            cfg.Timezone,
		"disableSpaceCreate":                  cfg.DisableSpaceCreate,
		"totpEnabled":                         cfg.TOTP.Enabled,
		"passkeysEnabled":                     passkey.Enabled(),
		"passkeyOrigin":                       passkey.Origin(),
		"clusterMode":                         cfg.Cluster.AdvertiseAddr != "",
		"isLeafNode":                          cfg.LeafNode,
		"logoURL":                             cfg.UI.LogoURL,
		"logoInvert":                          cfg.UI.LogoInvert,
		"pluginLogoLight":                     pluginLogoLight,
		"pluginLogoDark":                      pluginLogoDark,
		"aiChatEnabled":                       cfg.Chat.Enabled,
		"aiChatStyle":                         cfg.Chat.UIStyle,
		"requestHost":                         r.Host,
	}

	applyNav(user, cfg, r.URL.Path, data)

	// The profile menu's switch list: the accounts this user may become,
	// filtered to ones a session can actually switch to (deleted or
	// inactive users stay out — the switch endpoint would refuse them
	// anyway).
	if len(user.LinkedUsers) > 0 {
		db := database.GetInstance()
		linked := make([]map[string]string, 0, len(user.LinkedUsers))
		for _, id := range user.LinkedUsers {
			member, err := db.GetUser(id)
			if err != nil || member == nil || member.IsDeleted || !member.Active {
				continue
			}
			linked = append(linked, map[string]string{"Id": member.Id, "Username": member.Username})
		}
		data["linkedUsers"] = linked
	}
	// Fast user switching's way back: when the session has become another
	// user, the menu offers returning to the account that authenticated —
	// the origin grants nothing, the session simply remembers it.
	if session, ok := r.Context().Value("session").(*model.Session); ok && session != nil {
		if session.OriginalUserId != "" && session.OriginalUserId != user.Id {
			if origin, err := database.GetInstance().GetUser(session.OriginalUserId); err == nil && origin != nil && !origin.IsDeleted {
				data["switchBackUser"] = map[string]string{"Id": origin.Id, "Username": origin.Username}
			}
		}
	}
	data["permissionLinkUsers"] = user.HasPermission(model.PermissionLinkUsers)

	// File storage: every user may reach buckets shared with them; owning
	// buckets takes a permission.
	data["filesEnabled"] = filestore.Get() != nil
	// File storage rights as the files API applies them (leaf nodes included).
	fp, _ := filestore.PrincipalFor(user)
	if fp == nil {
		fp = &filestore.Principal{}
	}
	data["permissionManageFiles"] = fp.IsAdmin
	data["permissionUseFiles"] = fp.CanOwn
	data["permissionShareBuckets"] = fp.CanShare
	data["permissionTransferBuckets"] = fp.CanTransfer

	return user, data
}

// isAdminPath reports whether the given request path belongs to one of the
// administration pages. It is used to auto-expand the "Administration" group in
// the sidebar so users don't lose their place when navigating between admin
// pages. Templates and Variables live in the Administration group only on
// non-leaf deployments; on a leaf node they remain top-level entries, so they
// are only treated as admin paths when leafNode is false.
func isAdminPath(path string, leafNode bool) bool {
	paths := []string{"/users", "/groups", "/roles", "/audit-logs", "/cluster-info", "/plugins"}
	if !leafNode {
		paths = append(paths, "/templates", "/variables")
	}
	for _, p := range paths {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}
