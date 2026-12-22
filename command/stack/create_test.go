package command_stack

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"

	"github.com/paularlott/cli"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/build"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util/rest"
)

// TestCreateSetsDependencies pins that the update setting a new space's
// dependencies keeps the settings the space was created with: the update
// replaces them all, and is refused without the template.
func TestCreateSetsDependencies(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // no agent's command socket
	created := apiclient.SpaceDefinition{
		SpaceId: "id-web", Name: "prod-web", Description: "front", TemplateId: "t1", Shell: "zsh", NodeId: "n1",
		AltNames: []model.AltNameEntry{}, CustomFields: []apiclient.CustomFieldValue{{Name: "size", Value: "small"}},
		StartupScriptId: "sc1", Stack: "prod",
	}
	var update *apiclient.SpaceRequest

	mux := http.NewServeMux()
	reply := func(status int, v any) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { rest.WriteResponse(status, w, r, v) }
	}
	mux.HandleFunc("GET /api/stack-definitions", reply(200, apiclient.StackDefinitionList{Definitions: []apiclient.StackDefinitionInfo{{
		Name: "app", Spaces: []apiclient.StackDefSpace{{Name: "db", TemplateId: "t1"}, {Name: "web", TemplateId: "t1", DependsOn: []string{"db"}}},
	}}}))
	mux.HandleFunc("GET /api/stacks/prod/exists", reply(200, map[string]bool{"exists": false}))
	mux.HandleFunc("POST /api/spaces", func(w http.ResponseWriter, r *http.Request) {
		var req apiclient.SpaceRequest
		rest.DecodeRequestBody(w, r, &req)
		rest.WriteResponse(201, w, r, apiclient.CreateSpaceResponse{Status: true, SpaceID: "id-" + req.Name[len("prod-"):]})
	})
	mux.HandleFunc("GET /api/spaces/id-web", reply(200, created))
	mux.HandleFunc("PUT /api/spaces/id-web", func(w http.ResponseWriter, r *http.Request) {
		update = &apiclient.SpaceRequest{}
		rest.DecodeRequestBody(w, r, update)
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(build.VersionHeader, build.Version)
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()

	root := &cli.Command{
		Name:        "knot",
		Description: "test root",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "server", Global: true},
			&cli.StringFlag{Name: "token", Global: true},
			&cli.StringFlag{Name: "alias", Global: true, DefaultValue: "default"},
			&cli.BoolFlag{Name: "tls-skip-verify", Global: true, DefaultValue: true},
		},
		Commands: []*cli.Command{CreateCmd},
	}
	oldArgs := os.Args
	os.Args = []string{"knot", "--server", srv.URL, "--token", "tok", "create", "app", "prod"}
	defer func() { os.Args = oldArgs }()
	if err := root.Execute(context.Background()); err != nil {
		t.Fatal(err)
	}

	if update == nil {
		t.Fatal("the dependencies were not set")
	}
	if !slices.Equal(update.DependsOn, []string{"id-db"}) || update.Name != created.Name || update.TemplateId != "t1" ||
		update.Description != "front" || update.Shell != "zsh" || update.SelectedNodeId != "n1" || update.StartupScriptId != "sc1" ||
		update.Stack != "prod" || !slices.Equal(update.CustomFields, created.CustomFields) {
		got, _ := json.Marshal(update)
		t.Fatalf("update = %s", got)
	}
}
