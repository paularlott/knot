package scriptling

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/util/rest"
	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/extlibs/filesystem"
	"github.com/paularlott/scriptling/extlibs/netsecurity"
	"github.com/paularlott/scriptling/extlibs/requests"
	"github.com/paularlott/scriptling/libloader"
	"github.com/paularlott/scriptling/object"
	"github.com/paularlott/scriptling/stdlib"
)

// TestKnotSpaceRestrictionsWithoutName pins how knot.space.restrict() and
// restrictions() find the space they run in: from whoami or, where the server
// refuses it (a space whose template restricts it), from the space's agent;
// both over the Go knot.apiclient transport and the Python one.
func TestKnotSpaceRestrictionsWithoutName(t *testing.T) {
	const refusal = "this space is restricted: the knot API is not available from inside it"
	const whoami = "GET /api/users/whoami"
	refused := map[string]int{whoami: 403, "POST /api/spaces/" + spaceID + "/restrict": 403}

	for _, tc := range []struct {
		name   string
		whoami string
		status map[string]int
		agent  bool
		noOS   bool // as in a server-side script
		call   string
		want   string // the space's name, or part of the error
	}{
		{name: "whoami refused, agent answers", whoami: `{"error":"` + refusal + `"}`, status: refused, agent: true, call: "restrictions()", want: "box"},
		{name: "restrict refused by the server", whoami: `{"error":"` + refusal + `"}`, status: refused, agent: true, call: "restrict(lock=True)", want: refusal},
		{name: "whoami refused, no agent", whoami: `{"error":"` + refusal + `"}`, status: refused, call: "restrictions()", want: refusal},
		{name: "whoami refused, no os module", whoami: `{"error":"` + refusal + `"}`, status: refused, agent: true, noOS: true, call: "restrictions()", want: refusal},
		{name: "whoami answers", whoami: `{"user_id":"u1","space_id":"` + spaceID + `"}`, call: "restrictions()", want: "box"},
		{name: "whoami answers, restrict", whoami: `{"user_id":"u1","space_id":"` + spaceID + `"}`, call: "restrict(lock=True)", want: "box"},
		{name: "outside a space", whoami: `{"user_id":"u1"}`, call: "restrictions()", want: "not running inside a space"},
	} {
		for _, transport := range []string{"go", "python"} {
			t.Run(tc.name+", "+transport, func(t *testing.T) {
				fake := &fakeAPI{status: tc.status, responses: map[string]string{
					whoami: tc.whoami,
					"GET /api/spaces/" + spaceID + "/restrictions": `{"space_name":"box"}`,
					"POST /api/spaces/" + spaceID + "/restrict":    `{"space_name":"box","error":"` + refusal + `"}`,
				}}
				srv := httptest.NewServer(fake)
				t.Cleanup(srv.Close)

				asked := 0
				agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					asked++
					if r.URL.Path != "/connect" {
						http.NotFound(w, r)
						return
					}
					w.Write([]byte(`{"server":"","token":"","space_id":"` + spaceID + `"}`))
				}))
				t.Cleanup(agent.Close)
				t.Setenv("HOME", t.TempDir())
				t.Setenv("KNOT_API_PORT", "")
				os.Unsetenv("KNOT_API_PORT")
				if tc.agent {
					u, _ := url.Parse(agent.URL)
					os.Setenv("KNOT_API_PORT", u.Port())
				}

				env := scriptling.New()
				stdlib.RegisterAll(env)
				if !tc.noOS {
					filesystem.RegisterOS(env, nil)
				}
				requests.Register(env, &netsecurity.Config{AllowAll: true})
				script := "import knot.space\n"
				if transport == "go" {
					client, err := rest.NewClient(srv.URL, "token", true)
					if err != nil {
						t.Fatal(err)
					}
					env.RegisterLibrary(GetApiClientLibrary(client, "u1"))
				} else {
					script = "import knot.apiclient\nknot.apiclient.configure(\"" + srv.URL + "\", \"token\")\n" + script
				}
				env.SetLibraryLoader(libloader.NewFuncLoader(func(name string) (string, bool, error) {
					data, err := EmbeddedLibs.ReadFile("lib/knot/" + strings.TrimPrefix(name, "knot.") + ".py")
					return string(data), err == nil, nil
				}, "test-embedded"))

				got := ""
				res, err := env.EvalWithContext(context.Background(), script+"result = knot.space."+tc.call+"[\"space_name\"]\n")
				if e, ok := res.(*object.Error); ok {
					got = e.Message
				} else if err != nil {
					got = err.Error()
				} else if v, errObj := env.GetVar("result"); errObj == nil {
					got, _ = v.(string)
				}
				if got != tc.want && (tc.want == "box" || !strings.Contains(got, tc.want)) {
					t.Errorf("got %q, want %q", got, tc.want)
				}
				if want := tc.agent && !tc.noOS; (asked > 0) != want {
					t.Errorf("the agent was asked %d times, want asked %v", asked, want)
				}
				if tc.name == "restrict refused by the server" && len(fake.find("POST /api/spaces/"+spaceID+"/restrict")) != 1 {
					t.Error("restrict() did not reach the server")
				}
			})
		}
	}
}

// TestKnotSpacePortThrottleRaises pins that port_throttle() raises with the
// reason when the agent has no such forward.
func TestKnotSpacePortThrottleRaises(t *testing.T) {
	_, run := libEnv(t, map[string]string{
		"GET /api/spaces/web":                          `{"space_id":"` + spaceID + `","name":"web"}`,
		"POST /space-io/" + spaceID + "/port/throttle": `{"success":false,"error":"Port forward not found"}`,
	}, map[string]int{"POST /space-io/" + spaceID + "/port/throttle": 500})
	if _, err := run("import knot.space\nresult = knot.space.port_throttle(\"web\", 9999, latency_ms=10)\n"); err == nil || !strings.Contains(err.Error(), "Port forward not found") {
		t.Fatalf("got %v, want the reason", err)
	}
}
