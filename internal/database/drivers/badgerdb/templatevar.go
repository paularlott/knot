package driver_badgerdb

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/paularlott/knot/internal/database/model"

	badger "github.com/dgraph-io/badger/v4"
)

func (db *BadgerDbDriver) SaveTemplateVar(templateVar *model.TemplateVar) error {
	// Clone the templateVar to avoid modifying the original
	templateVarClone := *templateVar
	templateVarClone.Value = templateVar.GetValueEncrypted()

	err := db.connection.Update(func(txn *badger.Txn) error {
		data, err := json.Marshal(&templateVarClone)
		if err != nil {
			return err
		}

		e := badger.NewEntry([]byte(fmt.Sprintf("TemplateVars:%s", templateVar.Id)), data)
		if err = txn.SetEntry(e); err != nil {
			return err
		}

		return nil
	})

	return err
}

func (db *BadgerDbDriver) DeleteTemplateVar(templateVar *model.TemplateVar) error {
	err := db.connection.Update(func(txn *badger.Txn) error {
		err := txn.Delete([]byte(fmt.Sprintf("TemplateVars:%s", templateVar.Id)))
		if err != nil {
			return err
		}

		return nil
	})

	return err
}

func (db *BadgerDbDriver) GetTemplateVar(id string) (*model.TemplateVar, error) {
	var templateVar = &model.TemplateVar{}

	err := db.connection.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(fmt.Sprintf("TemplateVars:%s", id)))
		if err != nil {
			return err
		}

		return item.Value(func(val []byte) error {
			return json.Unmarshal(val, templateVar)
		})
	})

	if err != nil {
		return nil, err
	}

	templateVar.DecryptSetValue(templateVar.Value)
	return templateVar, err
}

func (db *BadgerDbDriver) GetTemplateVars() ([]*model.TemplateVar, error) {
	var templateVars []*model.TemplateVar

	err := db.connection.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()

		prefix := []byte("TemplateVars:")

		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			item := it.Item()
			var templateVar = &model.TemplateVar{}

			err := item.Value(func(val []byte) error {
				return json.Unmarshal(val, templateVar)
			})
			if err != nil {
				return err
			}

			templateVar.DecryptSetValue(templateVar.Value)
			templateVars = append(templateVars, templateVar)
		}

		return nil
	})

	// Sort the template vars by name
	sort.Slice(templateVars, func(i, j int) bool {
		return templateVars[i].Name < templateVars[j].Name
	})

	return templateVars, err
}

func (db *BadgerDbDriver) GetTemplateVarByName(name string) (*model.TemplateVar, error) {
	templateVars, err := db.GetTemplateVars()
	if err != nil {
		return nil, err
	}

	for _, templateVar := range templateVars {
		if templateVar.Name == name && !templateVar.IsDeleted {
			return templateVar, nil
		}
	}

	return nil, fmt.Errorf("template value not found")
}
