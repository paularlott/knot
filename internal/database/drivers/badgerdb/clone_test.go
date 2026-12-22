package driver_badgerdb

import (
	"testing"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
)

func testDriver(t *testing.T) *BadgerDbDriver {
	t.Helper()
	prev := config.GetServerConfig()
	config.SetServerConfig(&config.ServerConfig{EncryptionKey: "0123456789abcdef0123456789abcdef", BadgerDB: config.BadgerDBConfig{Enabled: true, Path: t.TempDir()}})
	t.Cleanup(func() { config.SetServerConfig(prev) })
	db := &BadgerDbDriver{}
	if err := db.Connect(); err != nil {
		t.Fatal(err)
	}
	return db
}

// The record saved is the one then sent to other servers, so its value must
// stay as it was: encrypted, the others would store that as the value.
func TestSaveTemplateVarKeepsCallersValue(t *testing.T) {
	db := testDriver(t)
	v := &model.TemplateVar{Id: "v", Name: "v", Value: "secret", Protected: true, UpdatedAt: hlc.Now()}
	if err := db.SaveTemplateVar(v); err != nil {
		t.Fatal(err)
	}
	if v.Value != "secret" {
		t.Errorf("the caller's value became %q", v.Value)
	}
	if got, err := db.GetTemplateVar("v"); err != nil || got.Value != "secret" {
		t.Errorf("read back %+v, %v", got, err)
	}
}

func TestDeletedStackDefinitionsOnlyForSync(t *testing.T) {
	db := testDriver(t)
	for _, def := range []*model.StackDefinition{{Id: "kept", Name: "kept", UserId: "u"}, {Id: "gone", Name: "gone", UserId: "u", IsDeleted: true}} {
		if err := db.SaveStackDefinition(def, nil); err != nil {
			t.Fatal(err)
		}
	}
	if all, err := db.GetStackDefinitionsWithDeleted(); err != nil || len(all) != 2 {
		t.Errorf("for syncing: %d, %v", len(all), err)
	}
	list, err := db.GetStackDefinitions()
	if err != nil || len(list) != 1 || list[0].Id != "kept" {
		t.Errorf("list: %v, %v", list, err)
	}
	if list, _ := db.GetStackDefinitionsByUserId("u"); len(list) != 1 {
		t.Errorf("user's list: %v", list)
	}
	if _, err := db.GetStackDefinitionByName("gone", "u"); err == nil {
		t.Error("a deleted definition was found by name")
	}
}
