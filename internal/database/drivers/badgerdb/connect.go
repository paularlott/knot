package driver_badgerdb

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/diskspace"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/logger"

	badger "github.com/dgraph-io/badger/v4"
)

const (
	gcInterval    = 1 * time.Hour
	garbageMaxAge = model.DeletedRecordMaxAge
)

type BadgerDbDriver struct {
	connection *badger.DB
	logger     logger.Logger

	// spaceMux is held while a space is saved or deleted, as the name index is
	// read before it is written.
	spaceMux sync.Mutex

	// userMux is the same for users, with their usernames and emails.
	userMux sync.Mutex
}

type legacySpaceRecord struct {
	model.Space
	SharedWithUserId string `json:"shared_with_user_id" msgpack:"shared_with_user_id"`
}

func (db *BadgerDbDriver) keyExists(key string) (bool, error) {
	var exists = false

	err := db.connection.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(key))
		if err == badger.ErrKeyNotFound {
			return nil
		}
		if err != nil {
			return err
		}

		exists = item != nil
		return nil
	})

	return exists, err
}

// badgerOptions keeps the files small, as the database is. MemTableSize must stay
// at its default: BadgerDB can't open a write log left by a larger setting, and
// there always is one as the database isn't closed on stop.
func badgerOptions(path string) badger.Options {
	options := badger.DefaultOptions(path)
	options.Logger = badgerdbLogger()
	options.IndexCacheSize = 100 << 20   // 100MB
	options.ValueLogFileSize = 256 << 20 // 256MB, also the largest value; files are reserved at twice this
	options.NumLevelZeroTables = 2       // Clear old versions of records sooner
	return options
}

func (db *BadgerDbDriver) Connect() error {
	db.logger = log.WithGroup("db")
	db.logger.Debug("connecting to BadgerDB")

	var err error
	cfg := config.GetServerConfig()
	if err := diskspace.Check(cfg.BadgerDB.Path); err != nil {
		return err
	}
	db.connection, err = badger.Open(badgerOptions(cfg.BadgerDB.Path))
	if err == nil {
		if err := db.migrateSpaceShares(); err != nil {
			return err
		}
		db.repairSpaceNames()

		// Start the garbage collector
		go func() {
			ticker := time.NewTicker(5 * time.Minute)
			defer ticker.Stop()
			for range ticker.C {
			again:
				db.logger.Debug("running GC")
				err := db.connection.RunValueLogGC(0.5)
				if err == nil {
					goto again
				}
			}
		}()
	}

	// Start a go routine to clear deleted items from the database
	go func() {
		intervalTimer := time.NewTicker(gcInterval)
		defer intervalTimer.Stop()

		for range intervalTimer.C {
			db.logger.Debug("running garbage collector")

			// Clear old audit logs
			db.deleteAuditLogs()

			before := time.Now().UTC()
			before = before.Add(-garbageMaxAge)

			// Remove old groups
			db.cleanupObjectType("Groups", before, func(data []byte) (bool, time.Time, error) {
				var obj model.Group
				if err := json.Unmarshal(data, &obj); err != nil {
					return false, time.Time{}, err
				}
				return obj.IsDeleted, obj.UpdatedAt.Time(), nil
			})

			// Remove old roles
			db.cleanupObjectType("Roles", before, func(data []byte) (bool, time.Time, error) {
				var obj model.Role
				if err := json.Unmarshal(data, &obj); err != nil {
					return false, time.Time{}, err
				}
				return obj.IsDeleted, obj.UpdatedAt.Time(), nil
			})

			// Remove old spaces
			db.cleanupObjectType("Spaces", before, func(data []byte) (bool, time.Time, error) {
				var obj model.Space
				if err := json.Unmarshal(data, &obj); err != nil {
					return false, time.Time{}, err
				}
				return obj.IsDeleted, obj.UpdatedAt.Time(), nil
			})

			// Remove old templates
			db.cleanupObjectType("Templates", before, func(data []byte) (bool, time.Time, error) {
				var obj model.Template
				if err := json.Unmarshal(data, &obj); err != nil {
					return false, time.Time{}, err
				}
				return obj.IsDeleted, obj.UpdatedAt.Time(), nil
			})

			// Remove old template vars
			db.cleanupObjectType("TemplateVars", before, func(data []byte) (bool, time.Time, error) {
				var obj model.TemplateVar
				if err := json.Unmarshal(data, &obj); err != nil {
					return false, time.Time{}, err
				}
				return obj.IsDeleted, obj.UpdatedAt.Time(), nil
			})

			// Remove old users
			db.cleanupObjectType("Users", before, func(data []byte) (bool, time.Time, error) {
				var obj model.User
				if err := json.Unmarshal(data, &obj); err != nil {
					return false, time.Time{}, err
				}
				return obj.IsDeleted, obj.UpdatedAt.Time(), nil
			})

			// Remove old tokens
			db.cleanupObjectType("Tokens", before, func(data []byte) (bool, time.Time, error) {
				var obj model.Token
				if err := json.Unmarshal(data, &obj); err != nil {
					return false, time.Time{}, err
				}
				return obj.IsDeleted, obj.UpdatedAt.Time(), nil
			})

			// Remove old volumes
			db.cleanupObjectType("Volumes", before, func(data []byte) (bool, time.Time, error) {
				var obj model.Volume
				if err := json.Unmarshal(data, &obj); err != nil {
					return false, time.Time{}, err
				}
				return obj.IsDeleted, obj.UpdatedAt.Time(), nil
			})

			// Remove old scripts
			db.cleanupObjectType("Scripts", before, func(data []byte) (bool, time.Time, error) {
				var obj model.Script
				if err := json.Unmarshal(data, &obj); err != nil {
					return false, time.Time{}, err
				}
				return obj.IsDeleted, obj.UpdatedAt.Time(), nil
			})

			// Remove old MCP servers
			db.cleanupObjectType("MCPServers", before, func(data []byte) (bool, time.Time, error) {
				var obj model.MCPServer
				if err := json.Unmarshal(data, &obj); err != nil {
					return false, time.Time{}, err
				}
				return obj.IsDeleted, obj.UpdatedAt.Time(), nil
			})

			// Remove old responses
			db.cleanupObjectType("Responses", before, func(data []byte) (bool, time.Time, error) {
				var obj model.Response
				if err := json.Unmarshal(data, &obj); err != nil {
					return false, time.Time{}, err
				}
				return obj.IsDeleted, obj.UpdatedAt.Time(), nil
			})

			// Remove old chat conversations (soft-delete tombstones)
			db.cleanupObjectType("Conversations", before, func(data []byte) (bool, time.Time, error) {
				var obj model.Conversation
				if err := json.Unmarshal(data, &obj); err != nil {
					return false, time.Time{}, err
				}
				return obj.IsDeleted, obj.UpdatedAt.Time(), nil
			})

			db.cleanupObjectType("SpaceUsage", time.Now().UTC().Add(-model.SpaceUsageDayRetention), func(data []byte) (bool, time.Time, error) {
				var obj model.SpaceUsageSample
				if err := json.Unmarshal(data, &obj); err != nil {
					return false, time.Time{}, err
				}
				return obj.BucketStart.Before(time.Now().UTC().Add(-model.SpaceUsageRetentionForKind(obj.BucketKind))), obj.UpdatedAt.Time(), nil
			})
		}
	}()

	return err
}

func (db *BadgerDbDriver) migrateSpaceShares() error {
	db.logger.Debug("migrating badger space shares")

	var spaces []*model.Space

	err := db.connection.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()

		prefix := []byte("Spaces:")
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			item := it.Item()

			err := item.Value(func(val []byte) error {
				var legacy legacySpaceRecord
				if err := json.Unmarshal(val, &legacy); err != nil {
					return err
				}

				space := legacy.Space
				space.SharedWithUserId = legacy.SharedWithUserId
				needsMigration := legacy.SharedWithUserId != ""
				if !needsMigration {
					space.NormalizeShares()
					normalized, err := json.Marshal(space)
					if err != nil {
						return err
					}
					needsMigration = string(val) != string(normalized)
				} else {
					space.NormalizeShares()
				}

				if needsMigration {
					spaces = append(spaces, &space)
				}

				return nil
			})
			if err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	for _, space := range spaces {
		if err := db.SaveSpace(space, []string{}); err != nil {
			return err
		}
	}

	return nil
}

// cleanupObjectType iterates through keys of a given object type and deletes old soft-deleted entries
func (db *BadgerDbDriver) cleanupObjectType(objectType string, before time.Time, checkFunc func([]byte) (bool, time.Time, error)) {
	err := db.connection.Update(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()

		prefix := []byte(objectType + ":")
		var keysToDelete [][]byte

		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			item := it.Item()
			key := item.Key()

			err := item.Value(func(val []byte) error {
				isDeleted, updatedAt, err := checkFunc(val)
				if err != nil {
					db.logger.WithError(err).Error("failed to unmarshal object for cleanup", "object_type", objectType, "key", string(key))
					return nil // Continue processing other items
				}

				if isDeleted && updatedAt.Before(before) {
					// Save key for deletion (can't delete during iteration)
					keyCopy := make([]byte, len(key))
					copy(keyCopy, key)
					keysToDelete = append(keysToDelete, keyCopy)
				}
				return nil
			})
			if err != nil {
				db.logger.WithError(err).Error("failed to read item value during cleanup", "object_type", objectType, "key", string(key))
			}
		}

		// Delete the collected keys
		for _, key := range keysToDelete {
			if err := txn.Delete(key); err != nil {
				db.logger.Error("failed to delete expired object", "error", err, "object_type", objectType, "key", string(key))
			}
		}

		return nil
	})

	if err != nil {
		db.logger.WithError(err).Error("failed to run cleanup transaction", "object_type", objectType)
	}
}
