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

func (db *RedisDbDriver) SaveVolume(volume *model.Volume, updateFields []string) error {

	// Apply changes from new to existing existing if doing partial update
	if len(updateFields) > 0 {
		// Load the existing
		existing, _ := db.GetVolume(volume.Id)
		if existing != nil {
			util.CopyFields(volume, existing, updateFields)
			volume = existing
		}
	}

	data, err := json.Marshal(volume)
	if err != nil {
		return err
	}

	return db.set(context.Background(), fmt.Sprintf("%sVolumes:%s", db.prefix, volume.Id), data, 0)
}

func (db *RedisDbDriver) DeleteVolume(volume *model.Volume) error {
	return db.del(context.Background(), fmt.Sprintf("%sVolumes:%s", db.prefix, volume.Id))
}

func (db *RedisDbDriver) GetVolume(id string) (*model.Volume, error) {
	var volume = &model.Volume{}

	v, err := db.get(context.Background(), fmt.Sprintf("%sVolumes:%s", db.prefix, id))
	if err != nil {
		return nil, notFoundError(err, "volume")
	}

	err = json.Unmarshal([]byte(v), &volume)
	if err != nil {
		return nil, err
	}

	return volume, nil
}

func (db *RedisDbDriver) GetVolumes() ([]*model.Volume, error) {
	var volumes []*model.Volume

	iter := db.scan(context.Background(), fmt.Sprintf("%sVolumes:*", db.prefix))
	for iter.Next(context.Background()) {
		volume, err := db.GetVolume(iter.Val()[len(fmt.Sprintf("%sVolumes:", db.prefix)):])
		if errors.Is(err, errNotFound) {
			continue // deleted or expired since the scan
		}
		if err != nil {
			return nil, err
		}

		volumes = append(volumes, volume)
	}
	if err := iter.Err(); err != nil {
		return nil, err
	}

	// Sort the volumes by name
	sort.Slice(volumes, func(i, j int) bool {
		return volumes[i].Name < volumes[j].Name
	})

	return volumes, nil
}

func (db *RedisDbDriver) GetVolumeByName(name string) (*model.Volume, error) {
	volumes, err := db.GetVolumes()
	if err != nil {
		return nil, err
	}

	for _, volume := range volumes {
		if volume.Name == name {
			return volume, nil
		}
	}

	return nil, fmt.Errorf("volume not found")
}
