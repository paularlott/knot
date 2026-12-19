package database

import (
	"errors"
	"strings"

	badger "github.com/dgraph-io/badger/v4"
	"github.com/valkey-io/valkey-go"
)

// IsNotFound reports whether an error from a single-record lookup (GetSpace,
// GetTemplate and the like) means there is no such record, as opposed to
// the database failing. The drivers say it differently: BadgerDB's missing
// key, Redis's nil reply, and "<record> not found" from the SQL and Redis
// drivers. Some lookups return neither a record nor an error for a missing
// one, so callers check the record for nil as well.
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, badger.ErrKeyNotFound) || errors.Is(err, valkey.Nil) || strings.HasSuffix(err.Error(), " not found")
}
