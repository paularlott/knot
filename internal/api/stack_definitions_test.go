package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/database/model"
)

// TestStackDefToInfoSendsEmptyLists pins that a definition's unset lists go
// out as [] and not null.
func TestStackDefToInfoSendsEmptyLists(t *testing.T) {
	data, err := json.Marshal(stackDefToInfo(&model.StackDefinition{
		Id:         "d1",
		Components: []model.StackComponent{{Name: "db"}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "null") {
		t.Fatalf("null in %s", data)
	}
}
