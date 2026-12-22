package scriptlingserver

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/middleware"
	knotscriptling "github.com/paularlott/knot/internal/scriptling"
	"github.com/paularlott/knot/internal/scriptling/pluginfetch"
	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/extlibs/netsecurity"
	"github.com/paularlott/scriptling/extlibs/requests"
	"github.com/paularlott/scriptling/plugin"
	"github.com/paularlott/scriptling/scriptling-cli/pack"
	"github.com/paularlott/scriptling/scriptling-cli/pluginpack"
	"github.com/paularlott/scriptling/stdlib"
)

// newPluginEnv returns an interpreter that loads knot.* from the real
// fetcher and calls the API through the plugin, as the scriptling CLI does.
// clientTimeout, when set, replaces the API client's own timeout.
func newPluginEnv(t *testing.T, api http.HandlerFunc, clientTimeout time.Duration) *scriptling.Scriptling {
	t.Helper()
	apiServer := httptest.NewServer(middleware.KnotVersion(api))
	t.Cleanup(apiServer.Close)

	client, err := apiclient.NewClient(apiServer.URL, "test-token", true)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if clientTimeout > 0 {
		client.SetTimeout(clientTimeout)
	}

	server := plugin.NewServer("knot", "test", "transport test")
	server.RegisterFetcher("knot", fetcherAdapter{pluginfetch.NewFetcher(client)})
	registerAPIFunctions(server, client.GetRESTClient())
	pluginHTTP := httptest.NewServer(server)
	t.Cleanup(pluginHTTP.Close)

	manager := plugin.NewManager(nil)
	t.Cleanup(func() { manager.Close() })
	if _, err := manager.LoadURL(context.Background(), "knot", pluginHTTP.URL, true, false); err != nil {
		t.Fatalf("LoadURL: %v", err)
	}
	bridge := pluginpack.New(pluginpack.Options{Manager: manager, Context: context.Background()})
	if err := bridge.Register(); err != nil {
		t.Fatalf("Bridge.Register: %v", err)
	}
	t.Cleanup(func() { bridge.Close() })
	bundles, err := bridge.Bundles()
	if err != nil {
		t.Fatalf("Bundles: %v", err)
	}

	p := scriptling.New()
	stdlib.RegisterAll(p)
	plugin.RegisterLibraries(p, manager)
	loader := pack.NewLoader()
	for _, b := range bundles {
		if err := loader.AddBundle(b); err != nil {
			t.Fatalf("AddBundle: %v", err)
		}
	}
	loader.SetFallback(p.GetLibraryLoader())
	p.SetLibraryLoader(loader)
	return p
}

// TestWrappersThroughPlugin calls the knot.* wrappers that give a request its
// own timeout or headers.
func TestWrappersThroughPlugin(t *testing.T) {
	const id = "01234567-89ab-7def-8123-456789abcdef"
	var uploadType string
	p := newPluginEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/scripts":
			io.WriteString(w, `{"count":0,"scripts":[]}`)
		case strings.HasPrefix(r.URL.Path, "/api/files/uploads/"):
			uploadType = r.Header.Get("Content-Type")
			io.WriteString(w, `{"upload_id":"up1"}`)
		default:
			io.WriteString(w, `{"space_id":"`+id+`","success":true,"output":"out","content":"text","paths":["a"],`+
				`"matches":[{"file":"a","line":1,"text":"b"}],"moved":2,"tools":[{"name":"t"}],"protocol_version":"v1"}`)
		}
	}, 0)

	for _, tc := range []struct{ script, want string }{
		{`import knot.space; knot.space.run("s", "ls")`, "out"},
		{`import knot.space; knot.space.run_script("s", "x")["output"]`, "out"},
		{`import knot.space; knot.space.read_file("s", "/f")`, "text"},
		{`import knot.space; knot.space.write_file("s", "/f", "x")`, "True"},
		{`import knot.space; len(knot.space.grep("s", "b", "/"))`, "1"},
		{`import knot.space; len(knot.space.find("s", "/"))`, "1"},
		{`import knot.script; knot.script.execute("s", script_name="x")["output"]`, "out"},
		{`import knot.jobs; knot.jobs.run("s", "j")`, "True"},
		{`import knot.files; knot.files.move("b", "x", "y")`, "2"},
		{`import knot.files; knot.files.start_upload("b", "k", "text/csv")`, "up1"},
		{`import knot.mcp_server; len(knot.mcp_server.tools("` + id + `"))`, "1"},
		{`import knot.mcp_server; knot.mcp_server.protocol_version("` + id + `")`, "v1"},
	} {
		result, err := p.Eval(strings.ReplaceAll(tc.script, "; ", "\n"))
		if err != nil {
			t.Errorf("%s: %v", tc.script, err)
		} else if result.Inspect() != tc.want {
			t.Errorf("%s = %s, want %s", tc.script, result.Inspect(), tc.want)
		}
	}
	if uploadType != "text/csv" {
		t.Errorf("start_upload sent Content-Type %q, want text/csv", uploadType)
	}
}

// TestPluginTimeout checks a call's timeout bounds its request, and outlasts
// the API client's own when longer.
func TestPluginTimeout(t *testing.T) {
	const delay = 500 * time.Millisecond
	p := newPluginEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			io.Copy(io.Discard, r.Body)
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{}`)
	}, delay/5)

	for _, call := range []string{
		`get("/slow", `,
		`post("/slow", {"a": 1}, `,
		`post("/slow", {"a": 1}, headers={"X-Test": "1"}, `,
		`put("/slow", {"a": 1}, `,
		`delete("/slow", `,
		`delete("/slow", headers={"X-Test": "1"}, `,
		`get_bytes("/slow", `,
		`put_bytes("/slow", "data", `,
	} {
		call = "import knot.apiclient\nknot.apiclient." + call
		if _, err := p.Eval(call + "timeout=30)"); err != nil {
			t.Errorf("%stimeout=30): %v", call, err)
		}
		if _, err := p.Eval(call + "timeout=0.1)"); err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
			t.Errorf("%stimeout=0.1): got %v, want a timeout", call, err)
		}
	}
}

// TestPluginPostHeaders checks post sends its extra headers, which may
// replace Content-Type, with the body still JSON.
func TestPluginPostHeaders(t *testing.T) {
	var header http.Header
	var body string
	p := newPluginEnv(t, func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		header, body = r.Header, string(data)
		w.WriteHeader(http.StatusOK)
	}, 0)

	for _, tc := range []struct{ headers, contentType string }{
		{`{"X-Test": "yes"}`, "application/json"},
		{`{"X-Test": "yes", "content-type": "text/csv"}`, "text/csv"},
	} {
		if _, err := p.Eval("import knot.apiclient\nknot.apiclient.post('/x', {'a': 1}, headers=" + tc.headers + ")"); err != nil {
			t.Fatalf("post with headers %s: %v", tc.headers, err)
		}
		if header.Get("X-Test") != "yes" || header.Get("Content-Type") != tc.contentType || body != `{"a":1}` {
			t.Errorf("headers %s sent %v with body %q", tc.headers, header, body)
		}
	}
}

// TestPluginQueryMatchesHTTP checks the plugin and HTTP versions of
// knot.apiclient send the same query for the same parameters.
func TestPluginQueryMatchesHTTP(t *testing.T) {
	var uri string
	api := func(w http.ResponseWriter, r *http.Request) {
		uri = r.RequestURI
		w.WriteHeader(http.StatusOK)
	}
	viaPlugin := newPluginEnv(t, api, 0)

	apiServer := httptest.NewServer(http.HandlerFunc(api))
	defer apiServer.Close()
	source, err := knotscriptling.EmbeddedLibs.ReadFile("lib/knot/apiclient.py")
	if err != nil {
		t.Fatal(err)
	}
	viaHTTP := scriptling.New()
	stdlib.RegisterAll(viaHTTP)
	requests.Register(viaHTTP, &netsecurity.Config{AllowAll: true})
	viaHTTP.RegisterScriptLibrary("knot.apiclient", string(source))
	if _, err := viaHTTP.Eval("import knot.apiclient\nknot.apiclient.configure('" + apiServer.URL + "', 'test-token')"); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ args, want string }{
		{`"/x"`, "/x"},
		{`"/x", {}`, "/x"},
		{`"/x", None`, "/x"},
		{`"/x", {"q": "a b&c=d#e+f/g?%é"}`, "/x?q=a%20b%26c%3Dd%23e%2Bf%2Fg%3F%25%C3%A9"},
		{`"/x", {"a b&": "1"}`, "/x?a%20b%26=1"},
		{`"/x", {"z": 1, "a": 2.0, "m": -3.5}`, "/x?z=1&a=2.0&m=-3.5"},
		{`"/x", {"on": True, "off": False, "empty": "", "zero": 0}`, "/x?on=True&off=False&empty=&zero=0"},
		{`"/x", {"none": None, "q": "1"}`, "/x?q=1"},
		{`"/x", {"none": None}`, "/x"},
		{`"/x", {"list": ["a", 1, None], "tuple": (1, 2)}`, "/x?list=%5B%27a%27%2C%201%2C%20None%5D&tuple=%281%2C%202%29"},
		{`"/x?p=1", {"q": "a b"}`, "/x?p=1&q=a%20b"},
		{`"/x?p=1", {"q": None}`, "/x?p=1"},
		{`"/x?p=1"`, "/x?p=1"},
	} {
		for name, env := range map[string]*scriptling.Scriptling{"plugin": viaPlugin, "HTTP": viaHTTP} {
			uri = ""
			if _, err := env.Eval("import knot.apiclient\nknot.apiclient.get(" + tc.args + ")"); err != nil {
				t.Errorf("%s get(%s): %v", name, tc.args, err)
			} else if uri != tc.want {
				t.Errorf("%s get(%s) sent %s, want %s", name, tc.args, uri, tc.want)
			}
		}
	}
}
