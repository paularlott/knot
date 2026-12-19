package database

import (
	"errors"
	"fmt"
	"testing"

	badger "github.com/dgraph-io/badger/v4"
	"github.com/valkey-io/valkey-go"
)

func TestIsNotFound(t *testing.T) {
	for _, err := range []error{badger.ErrKeyNotFound, fmt.Errorf("get: %w", badger.ErrKeyNotFound), valkey.Nil, errors.New("space not found"), errors.New("template not found")} {
		if !IsNotFound(err) {
			t.Errorf("IsNotFound(%v) = false", err)
		}
	}
	for _, err := range []error{nil, errors.New("connection refused"), errors.New("not found in cache: timeout")} {
		if IsNotFound(err) {
			t.Errorf("IsNotFound(%v) = true", err)
		}
	}
}
