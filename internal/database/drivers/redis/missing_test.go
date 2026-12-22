package driver_redis

import (
	"context"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/database/model"
)

// A record that doesn't exist is an error, as with the other drivers, never a
// nil record without one.
func TestMissingRecordIsAnError(t *testing.T) {
	db := newNameTestDriver(t)
	for name, get := range map[string]func() (any, error){
		"command":          func() (any, error) { return db.GetCommand("x") },
		"conversation":     func() (any, error) { return db.GetConversation("u", "x") },
		"event sink":       func() (any, error) { return db.GetEventSink("x") },
		"group":            func() (any, error) { return db.GetGroup("x") },
		"MCP server":       func() (any, error) { return db.GetMCPServer("x") },
		"pool":             func() (any, error) { return db.GetPoolDefinition("x") },
		"response":         func() (any, error) { return db.GetResponse("x") },
		"role":             func() (any, error) { return db.GetRole("x") },
		"script":           func() (any, error) { return db.GetScript("x") },
		"skill":            func() (any, error) { return db.GetSkill("x") },
		"space":            func() (any, error) { return db.GetSpace("x") },
		"stack definition": func() (any, error) { return db.GetStackDefinition("x") },
		"template":         func() (any, error) { return db.GetTemplate("x") },
		"template var":     func() (any, error) { return db.GetTemplateVar("x") },
		"token":            func() (any, error) { return db.GetToken("x") },
		"user":             func() (any, error) { return db.GetUser("x") },
		"volume":           func() (any, error) { return db.GetVolume("x") },
	} {
		// ApiAuth goes by the words to tell a missing token from a failure
		if _, err := get(); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Errorf("missing %s: error %v, want not found", name, err)
		}
	}
}

// A user's pool whose record has gone is left out of their list.
func TestPoolListSkipsMissing(t *testing.T) {
	db := newNameTestDriver(t)
	for _, id := range []string{"p1", "p2"} {
		if err := db.SavePoolDefinition(&model.PoolDefinition{Id: id, Name: id, CreatedUserId: "u1"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.del(context.Background(), db.prefix+"Pools:p1"); err != nil {
		t.Fatal(err)
	}
	if pools, err := db.GetPoolDefinitionsByUser("u1"); err != nil || len(pools) != 1 || pools[0].Id != "p2" {
		t.Errorf("pools = %v %v, want p2", pools, err)
	}
}
