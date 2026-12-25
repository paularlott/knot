package driver_redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/paularlott/knot/internal/database/model"
)

func (db *RedisDbDriver) SaveTemplateVar(templateVar *model.TemplateVar) error {
	// Clone the templateVar to avoid modifying the original
	templateVarClone := *templateVar
	templateVarClone.Value = templateVar.GetValueEncrypted()

	data, err := json.Marshal(&templateVarClone)
	if err != nil {
		return err
	}

	return db.set(context.Background(), fmt.Sprintf("%sTemplateVars:%s", db.prefix, templateVar.Id), data, 0)
}

func (db *RedisDbDriver) DeleteTemplateVar(templateVar *model.TemplateVar) error {
	return db.del(context.Background(), fmt.Sprintf("%sTemplateVars:%s", db.prefix, templateVar.Id))
}

func (db *RedisDbDriver) GetTemplateVar(id string) (*model.TemplateVar, error) {
	var templateVar = &model.TemplateVar{}

	v, err := db.get(context.Background(), fmt.Sprintf("%sTemplateVars:%s", db.prefix, id))
	if err != nil {
		return nil, notFoundError(err, "template value")
	}

	err = json.Unmarshal([]byte(v), &templateVar)
	if err != nil {
		return nil, err
	}

	templateVar.DecryptSetValue(templateVar.Value)

	return templateVar, nil
}

func (db *RedisDbDriver) GetTemplateVars() ([]*model.TemplateVar, error) {
	var templateVars []*model.TemplateVar

	iter := db.scan(context.Background(), fmt.Sprintf("%sTemplateVars:*", db.prefix))
	for iter.Next(context.Background()) {
		templateVar, err := db.GetTemplateVar(iter.Val()[len(fmt.Sprintf("%sTemplateVars:", db.prefix)):])
		if errors.Is(err, errNotFound) {
			continue // deleted or expired since the scan
		}
		if err != nil {
			return nil, err
		}

		templateVars = append(templateVars, templateVar)
	}
	if err := iter.Err(); err != nil {
		return nil, err
	}

	// Sort the template vars by name
	sort.Slice(templateVars, func(i, j int) bool {
		return templateVars[i].Name < templateVars[j].Name
	})

	return templateVars, nil
}

func (db *RedisDbDriver) GetTemplateVarByName(name string) (*model.TemplateVar, error) {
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
