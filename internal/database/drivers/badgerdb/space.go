package driver_badgerdb

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util"

	badger "github.com/dgraph-io/badger/v4"
)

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
func (db *BadgerDbDriver) nameIndexEntry(userId, name string) (string, error) {
	var id string
	err := db.connection.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(fmt.Sprintf("SpacesByUserIdByName:%s:%s", userId, strings.ToLower(name))))
		if err != nil {
			return err
		}
		return item.Value(func(val []byte) error {
			id = string(val)
			return nil
		})
	})
	if errors.Is(err, badger.ErrKeyNotFound) {
		return "", nil
	}
	return id, err
}

// nameTaken says whether another space has the name in the index. An entry for
// a space that is gone, or no longer has the name, is stale and doesn't count.
func (db *BadgerDbDriver) nameTaken(userId, name, spaceId string) (bool, error) {
	id, err := db.nameIndexEntry(userId, name)
	if err != nil || id == "" || id == spaceId {
		return false, err
	}

	space, err := db.GetSpace(id)
	if errors.Is(err, badger.ErrKeyNotFound) {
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
func (db *BadgerDbDriver) spaceNameChanges(space, existingSpace *model.Space, saveAltNames bool) (add, remove []string, err error) {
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

func (db *BadgerDbDriver) SaveSpace(space *model.Space, updateFields []string) error {
	space.NormalizeShares()
	space.NormalizeDependsOn()

	err := db.connection.Update(func(txn *badger.Txn) error {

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
			// If existing and shared but changed then delete the old shared information
			for _, sharedUserId := range existingSpace.SharedUserIds() {
				if !space.IsSharedWith(sharedUserId) && (len(updateFields) == 0 || util.InArray(updateFields, "Shares") || util.InArray(updateFields, "SharedWithUserId")) {
					err := txn.Delete([]byte(fmt.Sprintf("SpacesByUserId:%s:%s", sharedUserId, space.Id)))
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

		e := badger.NewEntry([]byte(fmt.Sprintf("Spaces:%s", space.Id)), data)
		if err = txn.SetEntry(e); err != nil {
			return err
		}

		e = badger.NewEntry([]byte(fmt.Sprintf("SpacesByUserId:%s:%s", space.UserId, space.Id)), []byte(space.Id))
		if err = txn.SetEntry(e); err != nil {
			return err
		}

		// If shared with then add space under shared user
		for _, sharedUserId := range space.SharedUserIds() {
			e = badger.NewEntry([]byte(fmt.Sprintf("SpacesByUserId:%s:%s", sharedUserId, space.Id)), []byte(space.Id))
			if err = txn.SetEntry(e); err != nil {
				return err
			}
		}

		// Update the name index, for the space's name and alt names
		for _, name := range removeNames {
			if err = txn.Delete([]byte(fmt.Sprintf("SpacesByUserIdByName:%s:%s", space.UserId, strings.ToLower(name)))); err != nil {
				return err
			}
		}
		for _, name := range addNames {
			e = badger.NewEntry([]byte(fmt.Sprintf("SpacesByUserIdByName:%s:%s", space.UserId, strings.ToLower(name))), []byte(space.Id))
			if err = txn.SetEntry(e); err != nil {
				return err
			}
		}

		e = badger.NewEntry([]byte(fmt.Sprintf("SpacesByTemplateId:%s:%s", space.TemplateId, space.Id)), []byte(space.Id))
		if err = txn.SetEntry(e); err != nil {
			return err
		}

		return nil
	})

	return err
}

func (db *BadgerDbDriver) DeleteSpace(space *model.Space) error {
	err := db.connection.Update(func(txn *badger.Txn) error {
		err := txn.Delete([]byte(fmt.Sprintf("Spaces:%s", space.Id)))
		if err != nil {
			return err
		}

		err = txn.Delete([]byte(fmt.Sprintf("SpacesByUserId:%s:%s", space.UserId, space.Id)))
		if err != nil {
			return err
		}

		// If shared with a user then delete
		for _, sharedUserId := range space.SharedUserIds() {
			err := txn.Delete([]byte(fmt.Sprintf("SpacesByUserId:%s:%s", sharedUserId, space.Id)))
			if err != nil {
				return err
			}
		}

		err = txn.Delete([]byte(fmt.Sprintf("SpacesByTemplateId:%s:%s", space.TemplateId, space.Id)))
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
			err = txn.Delete([]byte(fmt.Sprintf("SpacesByUserIdByName:%s:%s", space.UserId, strings.ToLower(name))))
			if err != nil {
				return err
			}
		}

		return nil
	})

	return err
}

func (db *BadgerDbDriver) GetSpace(id string) (*model.Space, error) {
	var space = &model.Space{}

	err := db.connection.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(fmt.Sprintf("Spaces:%s", id)))
		if err != nil {
			return err
		}

		return item.Value(func(val []byte) error {
			return json.Unmarshal(val, space)
		})
	})

	if err != nil {
		return nil, err
	}
	space.NormalizeShares()
	space.NormalizeDependsOn()

	return space, err
}

func (db *BadgerDbDriver) GetSpacesForUser(userId string) ([]*model.Space, error) {
	var spaces []*model.Space

	err := db.connection.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()

		prefix := []byte(fmt.Sprintf("SpacesByUserId:%s:", userId))
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			item := it.Item()

			var spaceId string
			err := item.Value(func(val []byte) error {
				spaceId = string(val)
				return nil
			})
			if err != nil {
				return err
			}

			space, err := db.GetSpace(spaceId)
			if errors.Is(err, badger.ErrKeyNotFound) {
				continue // deleted and since cleaned up
			}
			if err != nil {
				return err
			}

			spaces = append(spaces, space)
		}

		return nil
	})

	// Sort the agents by name
	sort.Slice(spaces, func(i, j int) bool {
		return spaces[i].Name < spaces[j].Name
	})

	return spaces, err
}

func (db *BadgerDbDriver) GetSpaceByName(userId string, spaceName string) (*model.Space, error) {
	id, err := db.nameIndexEntry(userId, spaceName)
	if err != nil {
		return nil, err
	}
	if id != "" {
		space, err := db.GetSpace(id)
		if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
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

func (db *BadgerDbDriver) GetSpacesByTemplateId(templateId string) ([]*model.Space, error) {
	var spaces []*model.Space

	err := db.connection.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()

		prefix := []byte(fmt.Sprintf("SpacesByTemplateId:%s:", templateId))
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			item := it.Item()

			var spaceId string
			err := item.Value(func(val []byte) error {
				spaceId = string(val)
				return nil
			})
			if err != nil {
				return err
			}

			space, err := db.GetSpace(spaceId)
			if errors.Is(err, badger.ErrKeyNotFound) {
				continue // deleted and since cleaned up
			}
			if err != nil {
				return err
			}

			spaces = append(spaces, space)
		}

		return nil
	})

	// Sort the agents by name
	sort.Slice(spaces, func(i, j int) bool {
		return spaces[i].Name < spaces[j].Name
	})

	return spaces, err
}

func (db *BadgerDbDriver) GetSpacesByPoolId(poolId string) ([]*model.Space, error) {
	var spaces []*model.Space

	err := db.connection.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()

		prefix := []byte("Spaces:")
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			item := it.Item()

			var space = &model.Space{}
			err := item.Value(func(val []byte) error {
				return json.Unmarshal(val, space)
			})
			if err != nil {
				return err
			}
			if space.PoolId != poolId {
				continue
			}
			space.NormalizeShares()
			space.NormalizeDependsOn()

			spaces = append(spaces, space)
		}

		return nil
	})

	// Sort the agents by name
	sort.Slice(spaces, func(i, j int) bool {
		return spaces[i].Name < spaces[j].Name
	})

	return spaces, err
}

func (db *BadgerDbDriver) GetSpaces() ([]*model.Space, error) {
	var spaces []*model.Space

	err := db.connection.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()

		prefix := []byte("Spaces:")
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			item := it.Item()

			var space = &model.Space{}
			err := item.Value(func(val []byte) error {
				return json.Unmarshal(val, space)
			})
			if err != nil {
				return err
			}
			space.NormalizeShares()
			space.NormalizeDependsOn()

			spaces = append(spaces, space)
		}

		return nil
	})

	// Sort the agents by name
	sort.Slice(spaces, func(i, j int) bool {
		return spaces[i].Name < spaces[j].Name
	})

	return spaces, err
}
