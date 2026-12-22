package driver_redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util"
)

func (db *RedisDbDriver) SaveTemplate(template *model.Template, updateFields []string) error {
	// Load the existing template
	existingTemplate, _ := db.GetTemplate(template.Id)

	// Apply changes from new to existing if doing partial update
	if existingTemplate != nil && len(updateFields) > 0 {
		util.CopyFields(template, existingTemplate, updateFields)
		template = existingTemplate
	}

	data, err := json.Marshal(template)
	if err != nil {
		return err
	}

	return db.set(context.Background(), fmt.Sprintf("%sTemplates:%s", db.prefix, template.Id), data, 0)
}

func (db *RedisDbDriver) DeleteTemplate(template *model.Template) error {
	// Test if the space in in use
	spaces, err := db.GetSpacesByTemplateId(template.Id)
	if err != nil {
		return err
	}

	if len(spaces) > 0 {
		// Check if any of the spaces are not marked for deletion
		for _, space := range spaces {
			if !space.IsDeleted {
				return fmt.Errorf("template in use")
			}
		}
	}

	return db.del(context.Background(), fmt.Sprintf("%sTemplates:%s", db.prefix, template.Id))
}

func (db *RedisDbDriver) GetTemplate(id string) (*model.Template, error) {
	var template = &model.Template{}

	v, err := db.get(context.Background(), fmt.Sprintf("%sTemplates:%s", db.prefix, id))
	if err != nil {
		return nil, notFoundError(err, "template")
	}

	err = json.Unmarshal([]byte(v), &template)
	if err != nil {
		return nil, err
	}

	return template, nil
}

func (db *RedisDbDriver) GetTemplates() ([]*model.Template, error) {
	var templates []*model.Template

	iter := db.scan(context.Background(), fmt.Sprintf("%sTemplates:*", db.prefix))
	for iter.Next(context.Background()) {
		template, err := db.GetTemplate(iter.Val()[len(fmt.Sprintf("%sTemplates:", db.prefix)):])
		if errors.Is(err, errNotFound) {
			continue // deleted or expired since the scan
		}
		if err != nil {
			return nil, err
		}

		templates = append(templates, template)
	}
	if err := iter.Err(); err != nil {
		return nil, err
	}

	// Sort the templates by name
	sort.Slice(templates, func(i, j int) bool {
		return templates[i].Name < templates[j].Name
	})

	return templates, nil
}

func (db *RedisDbDriver) GetTemplateByName(name string) (*model.Template, error) {
	templates, err := db.GetTemplates()
	if err != nil {
		return nil, err
	}

	for _, template := range templates {
		if template.Name == name {
			return template, nil
		}
	}

	return nil, fmt.Errorf("template not found")
}
