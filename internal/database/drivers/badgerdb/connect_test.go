package driver_badgerdb

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	badger "github.com/dgraph-io/badger/v4"
)

// copyOpenDB copies the files of an open database, as a server that stops
// without closing it leaves them. Empty parts stay unwritten, as the files are
// mostly reserved space.
func copyOpenDB(t *testing.T, from string) string {
	t.Helper()
	to := t.TempDir()
	files, err := os.ReadDir(from)
	if err != nil {
		t.Fatal(err)
	}
	buf, empty := make([]byte, 1<<20), make([]byte, 1<<20)
	for _, file := range files {
		if file.Name() == "LOCK" {
			continue
		}
		src, err := os.Open(filepath.Join(from, file.Name()))
		if err != nil {
			t.Fatal(err)
		}
		defer src.Close()
		dst, err := os.Create(filepath.Join(to, file.Name()))
		if err != nil {
			t.Fatal(err)
		}
		defer dst.Close()

		size := int64(0)
		for {
			n, err := io.ReadFull(src, buf)
			if !bytes.Equal(buf[:n], empty[:n]) {
				if _, err := dst.WriteAt(buf[:n], size); err != nil {
					t.Fatal(err)
				}
			}
			size += int64(n)
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := dst.Truncate(size); err != nil {
			t.Fatal(err)
		}
	}
	return to
}

// A database that was not closed opens after an upgrade from the default
// options to ours, and after a downgrade back to them.
func TestOptionsOpenUncleanDatabase(t *testing.T) {
	const small, large = 1000, 33
	value := func(key string, size int) []byte {
		return bytes.Repeat([]byte(key+"."), size/(len(key)+1)+1)
	}
	open := func(options badger.Options) *badger.DB {
		t.Helper()
		db, err := badger.Open(options)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	// The large records are over the 1MB at which values go to the value log.
	each := func(set string, fn func(key string, value []byte)) {
		for i := range small {
			key := fmt.Sprintf("%s:small:%d", set, i)
			fn(key, value(key, 200))
		}
		for i := range large {
			key := fmt.Sprintf("%s:large:%d", set, i)
			fn(key, value(key, 2<<20))
		}
	}
	write := func(db *badger.DB, set string) {
		t.Helper()
		each(set, func(key string, value []byte) {
			if err := db.Update(func(txn *badger.Txn) error { return txn.Set([]byte(key), value) }); err != nil {
				t.Fatal(err)
			}
		})
	}
	check := func(db *badger.DB, set string) {
		t.Helper()
		each(set, func(key string, value []byte) {
			if err := db.View(func(txn *badger.Txn) error {
				item, err := txn.Get([]byte(key))
				if err != nil {
					return err
				}
				return item.Value(func(got []byte) error {
					if !bytes.Equal(got, value) {
						return fmt.Errorf("wrong value")
					}
					return nil
				})
			}); err != nil {
				t.Fatalf("%s: %v", key, err)
			}
		})
	}
	defaults := func(path string) badger.Options {
		options := badger.DefaultOptions(path)
		options.Logger = nil
		options.IndexCacheSize = 100 << 20
		return options
	}

	before := t.TempDir()
	db := open(defaults(before))
	write(db, "before")

	upgraded := copyOpenDB(t, before)
	db = open(badgerOptions(upgraded))
	check(db, "before")

	// The write log left behind becomes a table in the background; copying the
	// files while that happens would mix two states.
	for deadline := time.Now().Add(10 * time.Second); len(db.Tables()) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the write log left behind was not stored")
		}
	}
	write(db, "after")
	check(db, "after")

	db = open(defaults(copyOpenDB(t, upgraded)))
	check(db, "before")
	check(db, "after")
}

// A saved chat can hold images, so one record can be large. ValueLogFileSize is
// the most a record can be: this fails if it is lowered too far.
func TestOptionsAllowLargeRecord(t *testing.T) {
	db, err := badger.Open(badgerOptions(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	key, value := []byte("large"), bytes.Repeat([]byte("knot"), 70<<20/4)
	if err := db.Update(func(txn *badger.Txn) error { return txn.Set(key, value) }); err != nil {
		t.Fatalf("not saved: %.100s", err.Error())
	}
	if err := db.View(func(txn *badger.Txn) error {
		item, err := txn.Get(key)
		if err != nil {
			return err
		}
		return item.Value(func(got []byte) error {
			if !bytes.Equal(got, value) {
				t.Error("read back a different value")
			}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
}
