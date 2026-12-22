package driver_badgerdb

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/util"

	badger "github.com/dgraph-io/badger/v4"
)

func (db *BadgerDbDriver) SaveUser(user *model.User, updateFields []string) error {
	db.userMux.Lock()
	defer db.userMux.Unlock()

	var err error

	err = db.connection.Update(func(txn *badger.Txn) error {
		var newUser bool = true

		// Load the existing user
		existingUser, _ := db.GetUser(user.Id)
		if existingUser != nil {
			newUser = false
		}

		var oldProviders map[string]model.ExternalProvider
		if existingUser != nil {
			oldProviders = existingUser.ExternalAuthProviders
		}

		// If email address changed, check if the new email address is unique
		if newUser || (user.Email != existingUser.Email && (len(updateFields) == 0 || util.InArray(updateFields, "Email"))) {
			exists, err := db.keyExists(fmt.Sprintf("UsersByEmail:%s", user.Email))
			if err != nil {
				return err
			} else if exists {
				return fmt.Errorf("duplicate email address")
			}

			if !newUser {
				// Delete the old email address
				err = txn.Delete([]byte(fmt.Sprintf("UsersByEmail:%s", existingUser.Email)))
				if err != nil {
					return err
				}
			}
		}

		// A changed username must be unique; the old one is released below
		renamed := !newUser && !strings.EqualFold(existingUser.Username, user.Username) && (len(updateFields) == 0 || util.InArray(updateFields, "Username"))
		if newUser || renamed {
			exists, err := db.keyExists(fmt.Sprintf("UsersByUsername:%s", strings.ToLower(user.Username)))
			if err != nil {
				return err
			} else if exists {
				return fmt.Errorf("duplicate username")
			}
		}

		if existingUser != nil {
			if existingUser.Email != user.Email && (len(updateFields) == 0 || util.InArray(updateFields, "Email")) {
				// Delete the old email address
				err = txn.Delete([]byte(fmt.Sprintf("UsersByEmail:%s", existingUser.Email)))
				if err != nil {
					return err
				}
			}
			if existingUser.Username != user.Username && (len(updateFields) == 0 || util.InArray(updateFields, "Username")) {
				// Delete the old username
				err = txn.Delete([]byte(fmt.Sprintf("UsersByUsername:%s", strings.ToLower(existingUser.Username))))
				if err != nil {
					return err
				}
			}
		}

		// Apply changes from new to existing existing if doing partial update
		if existingUser != nil && len(updateFields) > 0 {
			util.CopyFields(user, existingUser, updateFields)
			user = existingUser
		}

		data, err := json.Marshal(user)
		if err != nil {
			return err
		}

		// Save the new user
		err = txn.Set([]byte(fmt.Sprintf("Users:%s", user.Id)), data)
		if err != nil {
			return err
		}

		err = txn.Set([]byte(fmt.Sprintf("UsersByEmail:%s", user.Email)), []byte(user.Id))
		if err != nil {
			return err
		}

		err = txn.Set([]byte(fmt.Sprintf("UsersByUsername:%s", strings.ToLower(user.Username))), []byte(user.Id))
		if err != nil {
			return err
		}

		// Maintain provider index
		if len(updateFields) == 0 || util.InArray(updateFields, "ExternalAuthProviders") {
			// Remove stale index keys
			for providerID, ep := range oldProviders {
				if newEp, ok := user.ExternalAuthProviders[providerID]; !ok || newEp.ProviderUID != ep.ProviderUID {
					_ = txn.Delete([]byte(fmt.Sprintf("UsersByProvider:%s:%s", providerID, ep.ProviderUID)))
				}
			}
			// Write current index keys
			for providerID, ep := range user.ExternalAuthProviders {
				if ep.ProviderUID == "" {
					continue
				}
				err = txn.Set([]byte(fmt.Sprintf("UsersByProvider:%s:%s", providerID, ep.ProviderUID)), []byte(user.Id))
				if err != nil {
					return err
				}
			}
		}

		return nil
	})

	return err
}

func (db *BadgerDbDriver) DeleteUser(user *model.User) error {
	db.userMux.Lock()
	defer db.userMux.Unlock()

	err := db.connection.Update(func(txn *badger.Txn) error {
		// Cascade delete user scripts
		scripts, err := db.GetScripts()
		if err == nil {
			for _, script := range scripts {
				if script.UserId == user.Id {
					err = txn.Delete([]byte(fmt.Sprintf("Scripts:%s", script.Id)))
					if err != nil {
						return err
					}
					err = txn.Delete([]byte(fmt.Sprintf("ScriptsByName:%s:%s", script.UserId, script.Name)))
					if err != nil {
						return err
					}
				}
			}
		}

		err = txn.Delete([]byte(fmt.Sprintf("Users:%s", user.Id)))
		if err != nil {
			return err
		}

		err = txn.Delete([]byte(fmt.Sprintf("UsersByEmail:%s", user.Email)))
		if err != nil {
			return err
		}

		err = txn.Delete([]byte(fmt.Sprintf("UsersByUsername:%s", strings.ToLower(user.Username))))
		if err != nil {
			return err
		}

		for providerID, ep := range user.ExternalAuthProviders {
			_ = txn.Delete([]byte(fmt.Sprintf("UsersByProvider:%s:%s", providerID, ep.ProviderUID)))
		}

		return nil
	})

	return err
}

func (db *BadgerDbDriver) GetUser(id string) (*model.User, error) {
	var user = &model.User{}

	err := db.connection.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(fmt.Sprintf("Users:%s", id)))
		if err != nil {
			return err
		}

		return item.Value(func(val []byte) error {
			return json.Unmarshal(val, user)
		})
	})

	if err != nil {
		// if not found then change error to "user not found"
		if err == badger.ErrKeyNotFound {
			err = fmt.Errorf("user not found")
		}
		return nil, err
	}

	return user, err
}

func (db *BadgerDbDriver) GetUserByEmail(email string) (*model.User, error) {
	var user *model.User = nil

	err := db.connection.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(fmt.Sprintf("UsersByEmail:%s", email)))
		if err != nil {
			return err
		}

		return item.Value(func(val []byte) error {
			var err error
			user, err = db.GetUser(string(val))
			return err
		})
	})

	return user, err
}

func (db *BadgerDbDriver) GetUserByUsername(name string) (*model.User, error) {
	var user *model.User = nil

	err := db.connection.View(func(txn *badger.Txn) error {
		// The index is keyed by the lowercased username, as usernames are unique regardless of case.
		item, err := txn.Get([]byte(fmt.Sprintf("UsersByUsername:%s", strings.ToLower(name))))
		if err != nil {
			return err
		}

		return item.Value(func(val []byte) error {
			var err error
			user, err = db.GetUser(string(val))
			return err
		})
	})

	return user, err
}

func (db *BadgerDbDriver) GetUserByProviderUID(providerID, providerUID string) (*model.User, error) {
	var user *model.User

	err := db.connection.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(fmt.Sprintf("UsersByProvider:%s:%s", providerID, providerUID)))
		if err != nil {
			return err
		}
		return item.Value(func(val []byte) error {
			user, err = db.GetUser(string(val))
			return err
		})
	})

	if err != nil {
		return nil, fmt.Errorf("user not found")
	}
	return user, nil
}

func (db *BadgerDbDriver) GetUsers() ([]*model.User, error) {
	var users []*model.User

	err := db.connection.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()

		prefix := []byte("Users:")
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			item := it.Item()

			var user = &model.User{}
			err := item.Value(func(val []byte) error {
				return json.Unmarshal(val, user)
			})
			if err != nil {
				return err
			}

			users = append(users, user)
		}

		return nil
	})

	// Sort the users by username
	sort.Slice(users, func(i, j int) bool {
		return users[i].Username < users[j].Username
	})

	return users, err
}

func (db *BadgerDbDriver) HasUsers() (bool, error) {
	var count int = 0

	err := db.connection.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()

		prefix := []byte("Users:")
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			item := it.Item()

			var user model.User
			err := item.Value(func(val []byte) error {
				return json.Unmarshal(val, &user)
			})
			if err != nil {
				return err
			}

			if user.Active {
				count++
			}
		}

		return nil
	})

	return count > 0, err
}
