package container

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// keptConfig starts the names of the config values, which aren't shared with
// other servers, that hold what this one keeps of each space that was moved off
// it while it was offline (model.VolumeDataMap.KeptOn).
const keptConfig = "kept_space:"

type keptSpace struct {
	NodeId, Zone, Name, UserId, TemplateId, TemplateHash, ContainerId string
	VolumeData                                                        model.VolumeDataMap
}

// KeepSpace notes what this server has of a space, whose record is about to be
// replaced by one that says it was moved off it.
func KeepSpace(space *model.Space) error {
	note := keptSpace{space.NodeId, space.Zone, space.Name, space.UserId, space.TemplateId, space.TemplateHash, space.ContainerId, model.VolumeDataMap{}}
	for key, data := range space.VolumeData {
		if !model.IsKeptOn(key) {
			note.VolumeData[key] = data
		}
	}
	value, err := json.Marshal(note)
	if err != nil {
		return err
	}
	return database.GetInstance().SaveCfgValue(&model.CfgValue{Name: keptConfig + space.Id, Value: string(value)})
}

// ForgetKept drops the note of a space of which nothing is kept any more.
func ForgetKept(spaceId string) error {
	return database.GetInstance().SaveCfgValue(&model.CfgValue{Name: keptConfig + spaceId})
}

// KeptSpaces returns what this server keeps of spaces that were moved off it
// while it was offline, each as the space with what it had here. IsDeleted is
// whether the space has been deleted since. A space that was renamed or
// transferred since has its new name and owner, with its volumes matched to them.
func KeptSpaces() ([]*model.Space, error) {
	db := database.GetInstance()
	values, err := db.GetCfgValues()
	if err != nil {
		return nil, err
	}
	node := ""
	notes := map[string]keptSpace{}
	for _, value := range values {
		if value.Name == "node_id" {
			node = value.Value
		}
		if id, ok := strings.CutPrefix(value.Name, keptConfig); ok && value.Value != "" {
			var note keptSpace
			if err := json.Unmarshal([]byte(value.Value), &note); err != nil {
				return nil, fmt.Errorf("reading %s: %w", value.Name, err)
			}
			notes[id] = note
		}
	}
	if len(notes) == 0 {
		return nil, nil
	}

	spaces, err := db.GetSpaces()
	if err != nil {
		return nil, err
	}
	now := map[string]*model.Space{}
	for _, space := range spaces {
		now[space.Id] = space
	}

	var kept []*model.Space
	for id, note := range notes {
		if note.NodeId != node {
			continue // restored from another server's backup
		}
		space := &model.Space{
			Id: id, NodeId: note.NodeId, Zone: note.Zone, Name: note.Name, UserId: note.UserId, TemplateId: note.TemplateId,
			TemplateHash: note.TemplateHash, ContainerId: note.ContainerId, VolumeData: note.VolumeData,
		}
		if current := now[id]; current != nil {
			if !current.VolumeData.KeptOn(node) {
				continue // in use again, or not noted as moved yet
			}
			if space.IsDeleted = current.IsDeleted; !current.IsDeleted {
				matchKept(space, current)
			}
		}
		kept = append(kept, space)
	}
	return kept, nil
}

// matchKept gives kept the name and owner the space has now. Volumes that can't
// be matched to them go under keys no template names.
func matchKept(kept, current *model.Space) {
	if kept.Name == current.Name && kept.UserId == current.UserId {
		return
	}
	data, err := func() (model.VolumeDataMap, error) {
		db := database.GetInstance()
		template, err := db.GetTemplate(kept.TemplateId)
		if err != nil {
			return nil, err
		}
		before, err := db.GetUser(kept.UserId)
		if err != nil {
			return nil, err
		}
		after, err := db.GetUser(current.UserId)
		if err != nil {
			return nil, err
		}
		variables, err := db.GetTemplateVars()
		if err != nil {
			return nil, err
		}
		was := *current
		was.Name, was.UserId, was.VolumeData = kept.Name, kept.UserId, kept.VolumeData
		return template.RenameVolumeData(&was, current, before, after, model.FilterVars(variables))
	}()
	if err == nil {
		kept.VolumeData = data
	} else {
		var keys []string
		for key := range kept.VolumeData {
			if !model.IsKept(key) {
				keys = append(keys, key)
			}
		}
		for _, key := range keys {
			kept.VolumeData.Keep(key)
		}
	}
	kept.Name, kept.UserId = current.Name, current.UserId
}
