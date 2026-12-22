package scriptling

import (
	"context"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/paularlott/scriptling"
	"github.com/paularlott/scriptling/extlibs/netsecurity"
	"github.com/paularlott/scriptling/extlibs/requests"
	"github.com/paularlott/scriptling/libloader"
	"github.com/paularlott/scriptling/object"
	"github.com/paularlott/scriptling/stdlib"
)

// TestKnotLibsNullLists pins that a list or dict the server sends as null (a
// nil Go slice or map) reads as an empty one.
func TestKnotLibsNullLists(t *testing.T) {
	_, run := libEnv(t, map[string]string{
		"GET /api/templates/bare":        `{"template_id":"t1","name":"bare","groups":null,"zones":null,"schedule":null,"custom_fields":null,"ports":null}`,
		"GET /api/spaces/web":            `{"space_id":"s1","name":"web","shares":null,"depends_on":null,"tcp_ports":null,"http_ports":null,"http_urls":null,"alt_names":null,"custom_fields":null}`,
		"GET /api/stack-definitions/app": `{"stack_definition_id":"d1","name":"app","groups":null,"zones":null,"spaces":null}`,
		"GET /api/users/whoami":          `{"user_id":"u1","roles":null,"groups":null,"linked_users":null}`,
		"GET /api/roles":                 `{"count":0,"roles":null}`,
		"GET /api/command":               `{"count":1,"commands":[{"command_id":"c1","name":"x","allowed_tools":null,"groups":null,"zones":null}]}`,
	}, nil)

	r := mustRun(t, run, `
import knot.role as role
import knot.slash_command as command
import knot.space as space
import knot.stack as stack
import knot.template as template
import knot.user as user

def nulls(where, d, keys):
    return [where + "." + k for k in keys if d[k] is None]

found = nulls("template", template.get("bare"), ["groups", "zones", "schedule", "custom_fields", "ports"])
found += nulls("space", space.get("web"), ["shares", "depends_on", "tcp_ports", "http_ports", "http_urls", "alt_names", "custom_fields"])
found += nulls("stack", stack.get_def("app"), ["groups", "zones", "spaces"])
found += nulls("user", user.get_me(), ["roles", "groups", "linked_users"])
found += nulls("command", command.list()[0], ["allowed_tools", "groups", "zones"])
result = {"nulls": found, "roles": len(role.list())}
`)
	if nulls := r["nulls"].([]interface{}); len(nulls) != 0 {
		t.Fatalf("null read as None: %v", nulls)
	}
	if r["roles"] != int64(0) {
		t.Fatalf("roles = %v", r["roles"])
	}
}

// TestKnotStackCreateRequests pins what stack.create sends: a component whose
// lists are null is created, and every space carries the stack's prefix.
func TestKnotStackCreateRequests(t *testing.T) {
	fake, run := libEnv(t, map[string]string{
		"GET /api/stack-definitions/app": `{"stack_definition_id":"d1","name":"app","spaces":[{"name":"db","template_id":"t1","startup_script_id":"sc1","depends_on":null,"custom_fields":null,"port_forwards":null}]}`,
		"GET /api/stacks/shop/exists":    `{"exists":false}`,
		"GET /api/templates/t1":          `{"template_id":"t1","name":"db"}`,
		"POST /api/spaces":               `{"status":true,"space_id":"s1"}`,
	}, map[string]int{"POST /api/spaces": 201})

	r := mustRun(t, run, `
import knot.space as space
import knot.stack as stack
result = stack.create("app", "prod", stack_name="shop")
space.create("alone", "t1")
`)
	if r["spaces"].(map[string]interface{})["db"] != "s1" {
		t.Fatalf("stack.create = %v", r)
	}
	posts := fake.find("POST /api/spaces")
	if len(posts) != 2 {
		t.Fatalf("creates = %v", posts)
	}
	b := jsonBody(t, posts[0])
	if b["name"] != "prod-db" || b["stack"] != "shop" || b["stack_prefix"] != "prod" || b["startup_script_id"] != "sc1" {
		t.Fatalf("stack space body = %v", b)
	}
	if b := jsonBody(t, posts[1]); b["stack"] != "" || b["stack_prefix"] != "" {
		t.Fatalf("plain space body = %v", b)
	}
}

// TestKnotStackCreateCleansUp pins that a failure in any step of
// stack.create deletes the spaces that call created, by ID and last first,
// and raises the original error, naming any space it could not delete.
func TestKnotStackCreateCleansUp(t *testing.T) {
	const refused = `{"error":"refused"}`
	tests := []struct {
		name    string
		fail    map[string]int // request -> which one of them to refuse
		deleted []string
		want    []string // also in the raised error
	}{
		{"first create", map[string]int{"POST /api/spaces": 1}, nil, nil},
		{"second create", map[string]int{"POST /api/spaces": 2}, []string{"s1"}, nil},
		{"dependencies", map[string]int{"PUT /api/spaces/s2": 1}, []string{"s3", "s2", "s1"}, nil},
		{"port forwards", map[string]int{"POST /space-io/s3/port/apply": 1}, []string{"s3", "s2", "s1"}, nil},
		{
			"cleanup delete", map[string]int{"POST /space-io/s3/port/apply": 1, "DELETE /api/spaces/s2": 1},
			[]string{"s3", "s2", "s1"},
			[]string{"could not delete the spaces already created: prod-web (s2): ", "in use"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake, run := libEnv(t, map[string]string{
				"GET /api/stack-definitions/app": `{"stack_definition_id":"d1","name":"app","spaces":[
					{"name":"db","template_id":"t1"},
					{"name":"web","template_id":"t1","depends_on":["db"]},
					{"name":"proxy","template_id":"t1","port_forwards":[{"to_space":"web","local_port":80,"remote_port":8080}]}]}`,
				"GET /api/stacks/shop/exists":  `{"exists":false}`,
				"GET /api/templates/t1":        `{"template_id":"t1","name":"t"}`,
				"GET /api/spaces/s2":           `{"space_id":"s2","name":"prod-web","template_id":"t1","stack":"shop"}`,
				"PUT /api/spaces/s2":           ``,
				"POST /space-io/s3/port/apply": `{"applied":[],"stopped":[]}`,
				"DELETE /api/spaces/s1":        ``,
				"DELETE /api/spaces/s2":        ``,
				"DELETE /api/spaces/s3":        ``,
			}, nil)
			fake.answer = func(key string, n int) (int, string) {
				if tt.fail[key] == n {
					if strings.HasPrefix(key, "DELETE") {
						return 423, `{"error":"in use"}`
					}
					return 400, refused
				}
				if key == "POST /api/spaces" {
					return 201, fmt.Sprintf(`{"status":true,"space_id":"s%d"}`, n)
				}
				return 0, ""
			}

			r := mustRun(t, run, `
import knot.stack as stack
result = {"error": ""}
try:
    stack.create("app", "prod", stack_name="shop")
except Exception as e:
    result = {"error": str(e)}
`)
			msg := r["error"].(string)
			if !strings.Contains(msg, "refused") {
				t.Errorf("error = %q, want the original one", msg)
			}
			for _, w := range tt.want {
				if !strings.Contains(msg, w) {
					t.Errorf("error = %q, want %q in it", msg, w)
				}
			}
			if len(tt.want) == 0 && strings.Contains(msg, "could not delete") {
				t.Errorf("error = %q, but every space was deleted", msg)
			}
			var deleted []string
			for _, c := range fake.find("DELETE ") {
				deleted = append(deleted, strings.TrimPrefix(c.URI, "/api/spaces/"))
			}
			if !slices.Equal(deleted, tt.deleted) {
				t.Errorf("deleted %v, want %v", deleted, tt.deleted)
			}

			// Uncaught, it ends the script with the same error.
			fake.seen = nil
			if _, err := run("import knot.stack as stack\nstack.create(\"app\", \"prod\", stack_name=\"shop\")\nresult = {}"); err == nil || !strings.Contains(err.Error(), "refused") {
				t.Errorf("uncaught error = %v", err)
			}
		})
	}
}

// TestKnotUserCreateRequest pins that user.create sends the shell and
// timezone the API requires, and the roles and groups given.
func TestKnotUserCreateRequest(t *testing.T) {
	fake, run := libEnv(t, map[string]string{
		"POST /api/users": `{"status":true,"user_id":"u2"}`,
	}, map[string]int{"POST /api/users": 201})

	mustRun(t, run, `
import knot.user as user
result = {"id": user.create("alice", "a@example.com", "password1")}
user.create("bob", "b@example.com", "password1", preferred_shell="zsh", timezone="Europe/London", roles=["r1"], groups=["g1"])
`)
	posts := fake.find("POST /api/users")
	b := jsonBody(t, posts[0])
	if b["preferred_shell"] != "bash" || b["timezone"] != "UTC" || len(b["roles"].([]interface{})) != 0 || len(b["groups"].([]interface{})) != 0 {
		t.Fatalf("default body = %v", b)
	}
	b = jsonBody(t, posts[1])
	if b["preferred_shell"] != "zsh" || b["timezone"] != "Europe/London" || b["roles"].([]interface{})[0] != "r1" || b["groups"].([]interface{})[0] != "g1" {
		t.Fatalf("body = %v", b)
	}
}

// TestKnotTemplateSchedule pins that create and update send a schedule of the
// seven days the API requires, the given one or a default, and that update
// keeps the current one.
func TestKnotTemplateSchedule(t *testing.T) {
	fake, run := libEnv(t, map[string]string{
		"POST /api/templates":  `{"status":true,"template_id":"t1"}`,
		"GET /api/templates/a": `{"template_id":"t1","name":"a","schedule_enabled":true,"schedule":[{"enabled":true,"from":"1:00am","to":"2:00am"}]}`,
		"PUT /api/templates/a": ``,
	}, map[string]int{"POST /api/templates": 201})

	mustRun(t, run, `
import knot.template as template
week = [{"enabled": True, "from": "9:00am", "to": "5:00pm"} for _ in range(7)]
template.create("a", platform="manual", schedule_enabled=True)
template.create("a", platform="manual", schedule_enabled=True, schedule=week)
template.update("a", description="d")
template.update("a", schedule=week)
result = {}
`)
	day := func(c apiCall, days int) map[string]interface{} {
		t.Helper()
		s, _ := jsonBody(t, c)["schedule"].([]interface{})
		if len(s) != days {
			t.Fatalf("schedule = %v, want %d days", s, days)
		}
		return s[0].(map[string]interface{})
	}
	posts, puts := fake.find("POST /api/templates"), fake.find("PUT /api/templates/a")
	if d := day(posts[0], 7); d["enabled"] != false || d["from"] != "12:00am" || d["to"] != "11:59pm" {
		t.Fatalf("default day = %v", d)
	}
	if d := day(posts[1], 7); d["enabled"] != true || d["from"] != "9:00am" {
		t.Fatalf("given day = %v", d)
	}
	if d := day(puts[0], 1); d["from"] != "1:00am" {
		t.Fatalf("kept day = %v", d)
	}
	if d := day(puts[1], 7); d["from"] != "9:00am" {
		t.Fatalf("updated day = %v", d)
	}
}

// TestKnotTemplateFieldLanguage pins that get() keeps a textarea field's
// language, so a read, edit and update of the fields does not drop it.
func TestKnotTemplateFieldLanguage(t *testing.T) {
	fake, run := libEnv(t, map[string]string{
		"GET /api/templates/a": `{"template_id":"t1","name":"a","custom_fields":[{"name":"cfg","type":"textarea","language":"yaml"},{"name":"b"}]}`,
		"PUT /api/templates/a": ``,
	}, nil)

	mustRun(t, run, `
import knot.template as template
fields = template.get("a")["custom_fields"]
template.update("a", custom_fields=fields)
result = {}
`)
	fields := jsonBody(t, fake.find("PUT /api/templates/a")[0])["custom_fields"].([]interface{})
	if l := fields[0].(map[string]interface{})["language"]; l != "yaml" {
		t.Fatalf("language = %v, want yaml", l)
	}
}

// TestKnotSlashCommandListEncodesOwner pins that list URL-encodes owner.
func TestKnotSlashCommandListEncodesOwner(t *testing.T) {
	fake, run := libEnv(t, map[string]string{
		"GET /api/command": `{"count":0,"commands":[]}`,
	}, nil)

	mustRun(t, run, `
import knot.slash_command as command
result = {"n": len(command.list(owner="a b&all_zones=true"))}
`)
	calls := fake.find("GET /api/command")
	if len(calls) != 1 || !strings.HasSuffix(calls[0].URI, "?user_id=a%20b%26all_zones%3Dtrue") {
		t.Fatalf("requests = %v", calls)
	}
}

// TestPythonApiClientEncodesParams pins that the standalone (Python)
// knot.apiclient URL-encodes get()'s params, as the Go transport does.
func TestPythonApiClientEncodesParams(t *testing.T) {
	fake := &fakeAPI{responses: map[string]string{"GET /api/x": `{}`}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	env := scriptling.New()
	stdlib.RegisterAll(env)
	requests.Register(env, &netsecurity.Config{AllowAll: true})
	env.SetLibraryLoader(libloader.NewFuncLoader(func(name string) (string, bool, error) {
		data, err := EmbeddedLibs.ReadFile("lib/knot/" + strings.TrimPrefix(name, "knot.") + ".py")
		return string(data), err == nil, nil
	}, "test-embedded"))
	res, err := env.EvalWithContext(context.Background(), `
import knot.apiclient as api
api.configure("`+srv.URL+`", "token")
api.get("/api/x", {"q": "a b&c=d", "n": 1, "none": None})
`)
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := res.(*object.Error); ok {
		t.Fatal(e.Message)
	}
	if calls := fake.find("GET /api/x"); len(calls) != 1 || calls[0].URI != "/api/x?q=a%20b%26c%3Dd&n=1" {
		t.Fatalf("requests = %v", calls)
	}
}

// TestKnotStackCreateRefusesExisting pins that stack.create refuses a stack
// name already in use, given or taken from the prefix, before it creates
// anything.
func TestKnotStackCreateRefusesExisting(t *testing.T) {
	for args, name := range map[string]string{`"prod"`: "prod", `"prod", stack_name="my shop"`: "my shop"} {
		fake, run := libEnv(t, map[string]string{
			"GET /api/stack-definitions/app":   `{"stack_definition_id":"d1","name":"app","spaces":[{"name":"db","template_id":"t1"}]}`,
			"GET /api/stacks/prod/exists":      `{"exists":true}`,
			"GET /api/stacks/my%20shop/exists": `{"exists":true}`,
			"GET /api/templates/t1":            `{"template_id":"t1","name":"db"}`,
			"POST /api/spaces":                 `{"status":true,"space_id":"s1"}`,
		}, map[string]int{"POST /api/spaces": 201})

		_, err := run("import knot.stack as stack\nstack.create(\"app\", " + args + ")\nresult = {}")
		if err == nil || !strings.Contains(err.Error(), "Stack '"+name+"' already exists") {
			t.Errorf("%s: error = %v", args, err)
		}
		if posts := fake.find("POST "); len(posts) != 0 {
			t.Errorf("%s: created %v", args, posts)
		}
	}
}

// TestKnotSpaceRunScriptError pins that run_script returns the script's
// error, as eval does.
func TestKnotSpaceRunScriptError(t *testing.T) {
	_, run := libEnv(t, map[string]string{
		"POST /api/spaces/web/execute-script": `{"output":"half","error":"boom on line 2","exit_code":1}`,
	}, nil)
	r := mustRun(t, run, `
import knot.space as space
result = space.run_script("web", "job")
`)
	if r["output"] != "half" || r["error"] != "boom on line 2" || r["exit_code"] != int64(1) {
		t.Fatalf("run_script = %v", r)
	}
}

// TestKnotSpaceRestricted pins that get and list say whether a space is
// restricted.
func TestKnotSpaceRestricted(t *testing.T) {
	_, run := libEnv(t, map[string]string{
		"GET /api/users/whoami": `{"user_id":"u1"}`,
		"GET /api/spaces":       `{"spaces":[{"space_id":"s1","name":"web","restricted":true},{"space_id":"s2","name":"db"}]}`,
		"GET /api/spaces/web":   `{"space_id":"s1","name":"web","restricted":true}`,
	}, nil)
	r := mustRun(t, run, `
import knot.space as space
result = {"get": space.get("web")["restricted"], "list": [s["restricted"] for s in space.list()]}
`)
	if l, ok := r["list"].([]interface{}); r["get"] != true || !ok || len(l) != 2 || l[0] != true || l[1] != false {
		t.Fatalf("restricted = %v", r)
	}
}

// TestKnotTemplateRestricted pins that get says whether a template's spaces
// are restricted; the API leaves the field out when they are not.
func TestKnotTemplateRestricted(t *testing.T) {
	_, run := libEnv(t, map[string]string{
		"GET /api/templates/agent": `{"template_id":"t1","name":"agent","restricted":true}`,
		"GET /api/templates/plain": `{"template_id":"t2","name":"plain"}`,
	}, nil)
	r := mustRun(t, run, `
import knot.template as template
result = {"agent": template.get("agent")["restricted"], "plain": template.get("plain")["restricted"]}
`)
	if r["agent"] != true || r["plain"] != false {
		t.Fatalf("restricted = %v", r)
	}
}

// TestKnotSpaceCreateBuckets pins that create sends the buckets it is given
// as restrict does, leaves them out when it is given none, and creates
// nothing when one is malformed.
func TestKnotSpaceCreateBuckets(t *testing.T) {
	fake, run := libEnv(t, map[string]string{
		"GET /api/templates/t1":        `{"template_id":"t1","name":"agent"}`,
		"POST /api/spaces":             `{"status":true,"space_id":"s1"}`,
		"POST /api/spaces/s1/restrict": `{"restricted":true}`,
	}, map[string]int{"POST /api/spaces": 201})

	mustRun(t, run, `
import knot.space as space
names = ["data", "models:ro", "out:rw"]
space.create("plain", "t1")
space.create("agent", "t1", buckets=names)
space.restrict("s1", buckets=names)
result = {}
`)
	posts := fake.find("POST /api/spaces")
	if len(posts) != 3 {
		t.Fatalf("requests = %v", posts)
	}
	if b, ok := jsonBody(t, posts[0])["buckets"]; ok {
		t.Errorf("buckets sent when not given: %v", b)
	}
	const want = "[map[name:data read_only:false] map[name:models read_only:true] map[name:out read_only:false]]"
	for i, what := range map[int]string{1: "create", 2: "restrict"} {
		if got := fmt.Sprint(jsonBody(t, posts[i])["buckets"]); got != want {
			t.Errorf("%s buckets = %s, want %s", what, got, want)
		}
	}

	_, err := run("import knot.space as space\nspace.create(\"bad\", \"t1\", buckets=[\"data:x\"])\nresult = {}")
	if err == nil || !strings.Contains(err.Error(), "bucket data:x: add :ro") {
		t.Errorf("malformed bucket error = %v", err)
	}
	if n := len(fake.find("POST /api/spaces")); n != 3 {
		t.Errorf("a malformed bucket still sent a create (%d requests)", n)
	}
}
