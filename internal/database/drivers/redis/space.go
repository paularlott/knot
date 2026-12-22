package driver_redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util"

	"github.com/valkey-io/valkey-go"
)

var errSpaceNotFound = errors.New("space not found")

// Function to take a mutex lock on the redis database so we can do save operations without overwrites
func (db *RedisDbDriver) mutexLock() error {

	for i := 0; i < 10; i++ {
		set, err := db.setNX(context.Background(), fmt.Sprintf("%sSpacesWriteLock", db.prefix), "1", 10*time.Second)
		if err == nil && set {
			return nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return fmt.Errorf("failed to lock")
}

// Function to release the mutex lock on the redis database
func (db *RedisDbDriver) mutexUnlock() error {
	err := db.del(context.Background(), fmt.Sprintf("%sSpacesWriteLock", db.prefix))
	return err
}

// spaceHasName says whether name is the space's name or one of its alt names,
// ignoring case. A deleted space has no names.
func spaceHasName(space *model.Space, name string) bool {
	if space.IsDeleted {
		return false
	}
	if strings.EqualFold(space.Name, name) {
		return true
	}
	return slices.ContainsFunc(space.AltNames, func(altName model.AltNameEntry) bool {
		return strings.EqualFold(altName.Name, name)
	})
}

// nameIndexEntry returns the ID of the space the name index holds for a user's
// name, or "" when there is none.
func (db *RedisDbDriver) nameIndexEntry(userId, name string) (string, error) {
	id, err := db.get(context.Background(), fmt.Sprintf("%sSpacesByUserIdByName:%s:%s", db.prefix, userId, strings.ToLower(name)))
	return id, convertRedisError(err)
}

// nameTaken says whether another space has the name in the index. An entry for
// a space that is gone, or no longer has the name, is stale and doesn't count.
func (db *RedisDbDriver) nameTaken(userId, name, spaceId string) (bool, error) {
	id, err := db.nameIndexEntry(userId, name)
	if err != nil || id == "" || id == spaceId {
		return false, err
	}

	space, err := db.GetSpace(id)
	if errors.Is(err, errSpaceNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return space.UserId == userId && spaceHasName(space, name), nil
}

// spaceNameChanges returns the names to add to and remove from the name index
// when existingSpace, nil if new to the user, is saved as space. A name the
// space gains must be free. One it already had but which has since gone to
// another space stays on the record, and the entry stays with the other space,
// so that saving something else doesn't fail.
func (db *RedisDbDriver) spaceNameChanges(space, existingSpace *model.Space, saveAltNames bool) (add, remove []string, err error) {
	addName := func(name string, had bool) error {
		taken, err := db.nameTaken(space.UserId, name, space.Id)
		if err != nil {
			return err
		}
		if !taken {
			add = append(add, name)
		} else if !had {
			return fmt.Errorf("space name already used")
		}
		return nil
	}

	if !space.IsDeleted {
		if err := addName(space.Name, existingSpace != nil && strings.EqualFold(existingSpace.Name, space.Name)); err != nil {
			return nil, nil, err
		}

		if saveAltNames {
			for _, name := range space.AltNames {
				had := existingSpace != nil && slices.ContainsFunc(existingSpace.AltNames, func(altName model.AltNameEntry) bool {
					return strings.EqualFold(altName.Name, name.Name)
				})
				if err := addName(name.Name, had); err != nil {
					return nil, nil, err
				}
			}
		}
	}

	// Remove the names the space no longer has
	if existingSpace != nil {
		oldNames := []string{existingSpace.Name}
		for _, altName := range existingSpace.AltNames {
			oldNames = append(oldNames, altName.Name)
		}
		for _, name := range oldNames {
			if spaceHasName(space, name) {
				continue
			}
			id, err := db.nameIndexEntry(space.UserId, name)
			if err != nil {
				return nil, nil, err
			}
			if id == space.Id {
				remove = append(remove, name)
			}
		}
	}

	return add, remove, nil
}

func (db *RedisDbDriver) SaveSpace(space *model.Space, updateFields []string) error {
	space.NormalizeShares()
	space.NormalizeDependsOn()

	// Grab a mutex lock on the redis database, automatically release on function exit
	err := db.mutexLock()
	if err != nil {
		return err
	}
	defer db.mutexUnlock()

	// Load the existing space
	existingSpace, _ := db.GetSpace(space.Id)
	if existingSpace != nil {
		existingSpace.NormalizeShares()
	}
	ownerChanged := existingSpace != nil && existingSpace.UserId != space.UserId

	// Check the names, as they will be stored, before changing anything
	stored, previous := *space, existingSpace
	if ownerChanged {
		previous = nil
	} else if existingSpace != nil && len(updateFields) > 0 {
		stored = *existingSpace
		util.CopyFields(space, &stored, updateFields)
	}
	saveAltNames := previous == nil || len(updateFields) == 0 || util.InArray(updateFields, "AltNames")
	addNames, removeNames, err := db.spaceNameChanges(&stored, previous, saveAltNames)
	if err != nil {
		return err
	}

	// If user changed then delete the space and add back in with new user
	if ownerChanged {
		db.DeleteSpace(existingSpace)
		existingSpace = nil
	}

	if existingSpace != nil {
		for _, sharedUserId := range existingSpace.SharedUserIds() {
			if !space.IsSharedWith(sharedUserId) {
				err = db.del(context.Background(), fmt.Sprintf("%sSpacesByUserId:%s:%s", db.prefix, sharedUserId, space.Id))
				if err != nil {
					return err
				}
			}
		}
	}

	// Apply changes from space to existing space if doing partial update
	if existingSpace != nil && len(updateFields) > 0 {
		util.CopyFields(space, existingSpace, updateFields)
		space = existingSpace
		space.NormalizeShares()
		space.NormalizeDependsOn()
	}

	data, err := json.Marshal(space)
	if err != nil {
		return err
	}

	err = db.set(context.Background(), fmt.Sprintf("%sSpaces:%s", db.prefix, space.Id), data, 0)
	if err != nil {
		return err
	}

	err = db.set(context.Background(), fmt.Sprintf("%sSpacesByUserId:%s:%s", db.prefix, space.UserId, space.Id), space.Id, 0)
	if err != nil {
		return err
	}

	// If shared with then add space under shared user
	for _, sharedUserId := range space.SharedUserIds() {
		err = db.set(context.Background(), fmt.Sprintf("%sSpacesByUserId:%s:%s", db.prefix, sharedUserId, space.Id), space.Id, 0)
		if err != nil {
			return err
		}
	}

	// Update the name index, for the space's name and alt names
	for _, name := range removeNames {
		err = db.del(context.Background(), fmt.Sprintf("%sSpacesByUserIdByName:%s:%s", db.prefix, space.UserId, strings.ToLower(name)))
		if err != nil {
			return err
		}
	}
	for _, name := range addNames {
		err = db.set(context.Background(), fmt.Sprintf("%sSpacesByUserIdByName:%s:%s", db.prefix, space.UserId, strings.ToLower(name)), space.Id, 0)
		if err != nil {
			return err
		}
	}

	err = db.set(context.Background(), fmt.Sprintf("%sSpacesByTemplateId:%s:%s", db.prefix, space.TemplateId, space.Id), space.Id, 0)
	if err != nil {
		return err
	}

	return nil
}

func (db *RedisDbDriver) DeleteSpace(space *model.Space) error {
	err := db.del(context.Background(), fmt.Sprintf("%sSpaces:%s", db.prefix, space.Id))
	if err != nil {
		return err
	}

	err = db.del(context.Background(), fmt.Sprintf("%sSpacesByUserId:%s:%s", db.prefix, space.UserId, space.Id))
	if err != nil {
		return err
	}

	// If shared with a user then delete space under shared user
	for _, sharedUserId := range space.SharedUserIds() {
		err = db.del(context.Background(), fmt.Sprintf("%sSpacesByUserId:%s:%s", db.prefix, sharedUserId, space.Id))
		if err != nil {
			return err
		}
	}

	err = db.del(context.Background(), fmt.Sprintf("%sSpacesByTemplateId:%s:%s", db.prefix, space.TemplateId, space.Id))
	if err != nil {
		return err
	}

	// Delete the name and alternate names, leaving any that are now another space's
	names := []string{space.Name}
	for _, altName := range space.AltNames {
		names = append(names, altName.Name)
	}
	for _, name := range names {
		id, err := db.nameIndexEntry(space.UserId, name)
		if err != nil {
			return err
		}
		if id != space.Id {
			continue
		}
		err = db.del(context.Background(), fmt.Sprintf("%sSpacesByUserIdByName:%s:%s", db.prefix, space.UserId, strings.ToLower(name)))
		if err != nil {
			return err
		}
	}

	return nil
}

func (db *RedisDbDriver) GetSpace(id string) (*model.Space, error) {
	var space = &model.Space{}

	v, err := db.get(context.Background(), fmt.Sprintf("%sSpaces:%s", db.prefix, id))
	if err != nil {
		if errors.Is(err, valkey.Nil) {
			return nil, errSpaceNotFound
		}
		return nil, convertRedisError(err)
	}

	err = json.Unmarshal([]byte(v), &space)
	if err != nil {
		return nil, err
	}
	space.NormalizeShares()
	space.NormalizeDependsOn()

	return space, nil
}

func (db *RedisDbDriver) GetSpacesForUser(userId string) ([]*model.Space, error) {
	var spaces []*model.Space

	prefix := fmt.Sprintf("%sSpacesByUserId:%s:", db.prefix, userId)
	iter := db.scan(context.Background(), prefix+"*")
	for iter.Next(context.Background()) {
		space, err := db.GetSpace(strings.TrimPrefix(iter.Val(), prefix))
		if errors.Is(err, errSpaceNotFound) {
			continue // deleted and since cleaned up
		}
		if err != nil {
			return nil, err
		}

		spaces = append(spaces, space)
	}
	if err := iter.Err(); err != nil {
		return nil, err
	}

	// Sort the agents by name
	sort.Slice(spaces, func(i, j int) bool {
		return spaces[i].Name < spaces[j].Name
	})

	return spaces, nil
}

func (db *RedisDbDriver) GetSpaceByName(userId string, spaceName string) (*model.Space, error) {
	id, err := db.nameIndexEntry(userId, spaceName)
	if err != nil {
		return nil, err
	}
	if id != "" {
		space, err := db.GetSpace(id)
		if err != nil && !errors.Is(err, errSpaceNotFound) {
			return nil, err
		}

		// Skip a stale entry, the space is gone or no longer has the name
		if err == nil && space.UserId == userId && spaceHasName(space, spaceName) {
			return space, nil
		}
	}

	// Try getting all the spaces and see if it's a shared space, ignoring case
	// with an exact match first. Alt names are only the owner's, as in the SQL
	// drivers.
	spaces, err := db.GetSpacesForUser(userId)
	if err != nil {
		return nil, err
	}

	var found *model.Space
	for _, s := range spaces {
		if s.IsDeleted || !s.IsSharedWith(userId) || !strings.EqualFold(s.Name, spaceName) {
			continue
		}
		exact := s.Name == spaceName
		if found == nil || (exact && found.Name != spaceName) || (exact == (found.Name == spaceName) && s.Id < found.Id) {
			found = s
		}
	}
	if found == nil {
		return nil, fmt.Errorf("space not found")
	}

	return found, nil
}

func (db *RedisDbDriver) GetSpacesByTemplateId(templateId string) ([]*model.Space, error) {
	var spaces []*model.Space

	prefix := fmt.Sprintf("%sSpacesByTemplateId:%s:", db.prefix, templateId)
	iter := db.scan(context.Background(), prefix+"*")
	for iter.Next(context.Background()) {
		space, err := db.GetSpace(strings.TrimPrefix(iter.Val(), prefix))
		if errors.Is(err, errSpaceNotFound) {
			continue // deleted and since cleaned up
		}
		if err != nil {
			return nil, err
		}

		spaces = append(spaces, space)
	}
	if err := iter.Err(); err != nil {
		return nil, err
	}

	// Sort the agents by name
	sort.Slice(spaces, func(i, j int) bool {
		return spaces[i].Name < spaces[j].Name
	})

	return spaces, nil
}

func (db *RedisDbDriver) GetSpacesByPoolId(poolId string) ([]*model.Space, error) {
	var spaces []*model.Space

	iter := db.scan(context.Background(), fmt.Sprintf("%sSpaces:*", db.prefix))
	for iter.Next(context.Background()) {
		space, err := db.GetSpace(iter.Val()[len(fmt.Sprintf("%sSpaces:", db.prefix)):])
		if err != nil {
			return nil, err
		}
		if space.PoolId != poolId {
			continue
		}

		spaces = append(spaces, space)
	}
	if err := iter.Err(); err != nil {
		return nil, err
	}

	// Sort the agents by name
	sort.Slice(spaces, func(i, j int) bool {
		return spaces[i].Name < spaces[j].Name
	})

	return spaces, nil
}

func (db *RedisDbDriver) GetSpaces() ([]*model.Space, error) {
	var spaces []*model.Space

	iter := db.scan(context.Background(), fmt.Sprintf("%sSpaces:*", db.prefix))
	for iter.Next(context.Background()) {
		space, err := db.GetSpace(iter.Val()[len(fmt.Sprintf("%sSpaces:", db.prefix)):])
		if err != nil {
			return nil, err
		}

		spaces = append(spaces, space)
	}
	if err := iter.Err(); err != nil {
		return nil, err
	}

	// Sort the agents by name
	sort.Slice(spaces, func(i, j int) bool {
		return spaces[i].Name < spaces[j].Name
	})

	return spaces, nil
}
