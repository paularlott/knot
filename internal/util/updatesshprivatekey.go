package util

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/paularlott/knot/internal/log"
)

// sshPrivateKeyRecord is the file, in ~/.ssh, where the agent records which
// private key file it installed and the SHA-256 of what it wrote. The agent
// only ever replaces or removes a key file that still matches this record, so
// a key the user made, or a knot key the user has since changed, is left alone.
//
// Each line is "<file name> <sha256> [<sha256>...]": the file is knot's while
// it holds content with any of the listed hashes. A record written by an
// earlier agent is a single line with one hash, and reads the same way.
//
// Replacing a key is made crash-safe by writing the record twice, each write
// whole or not at all (temporary file and rename):
//
//  1. The record lists every key file knot owns now, with the hash of what is
//     in it, plus the new key's file and hash. Before and after the key is
//     written, every knot key on disk matches the record.
//  2. The key is written (also whole or not at all).
//  3. Knot's key under another name, if any, is removed.
//  4. The record is rewritten to name only the new key and its hash.
//
// A crash at any point leaves a record that still matches every key file knot
// wrote, so the next delivery recognises them as knot's and carries on; the
// extra entries left by a crash are dropped by that delivery.
const sshPrivateKeyRecord = ".knot-private-key"

func sshPrivateKeyFilename(privateKey string) string {
	if strings.Contains(privateKey, "BEGIN OPENSSH PRIVATE KEY") {
		return "id_ed25519"
	}
	if strings.Contains(privateKey, "BEGIN RSA PRIVATE KEY") {
		return "id_rsa"
	}
	if strings.Contains(privateKey, "BEGIN EC PRIVATE KEY") {
		return "id_ecdsa"
	}
	return "id_ed25519"
}

func sshPrivateKeyHash(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// sshKeyRecordEntry is one line of the record: a key file name and the hashes
// of content knot wrote, or was about to write, to it.
type sshKeyRecordEntry struct {
	name   string
	hashes []string
}

// sshKeyRecord is the parsed record; empty when there is no usable record.
type sshKeyRecord []sshKeyRecordEntry

// readSSHPrivateKeyRecord returns the key files and hashes knot recorded, or
// nil when there is no usable record.
func readSSHPrivateKeyRecord(sshDir string) sshKeyRecord {
	data, err := os.ReadFile(filepath.Join(sshDir, sshPrivateKeyRecord))
	if err != nil {
		return nil
	}
	var rec sshKeyRecord
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) < 2 {
			return nil
		}
		switch fields[0] {
		case "id_ed25519", "id_rsa", "id_ecdsa":
			rec = append(rec, sshKeyRecordEntry{name: fields[0], hashes: fields[1:]})
		default:
			return nil
		}
	}
	return rec
}

func (rec sshKeyRecord) String() string {
	var b strings.Builder
	for _, e := range rec {
		b.WriteString(e.name + " " + strings.Join(e.hashes, " ") + "\n")
	}
	return b.String()
}

// names returns the key file names in the record, each once.
func (rec sshKeyRecord) names() []string {
	var names []string
	seen := map[string]bool{}
	for _, e := range rec {
		if !seen[e.name] {
			seen[e.name] = true
			names = append(names, e.name)
		}
	}
	return names
}

// owns reports whether content, read from the key file name, is something
// knot recorded writing there.
func (rec sshKeyRecord) owns(name string, content []byte) bool {
	h := sshPrivateKeyHash(content)
	for _, e := range rec {
		if e.name != name {
			continue
		}
		for _, eh := range e.hashes {
			if eh == h {
				return true
			}
		}
	}
	return false
}

// knotInstalledSSHPrivateKey reports whether sshDir/name is a file knot
// recorded installing and still holds exactly what knot wrote.
func knotInstalledSSHPrivateKey(sshDir string, rec sshKeyRecord, name string) bool {
	content, err := os.ReadFile(filepath.Join(sshDir, name))
	if err != nil {
		return false
	}
	return rec.owns(name, content)
}

// writeSSHPrivateKeyRecord replaces the record, whole or not at all; an empty
// record removes it.
func writeSSHPrivateKeyRecord(sshDir string, rec sshKeyRecord) error {
	recordPath := filepath.Join(sshDir, sshPrivateKeyRecord)
	if len(rec) == 0 {
		err := os.Remove(recordPath)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return writeFileAtomic(recordPath, []byte(rec.String()), 0600)
}

// removeKnotSSHPrivateKeyFile removes sshDir/name if knot installed it and it
// is unchanged; any other file is left in place.
func removeKnotSSHPrivateKeyFile(sshDir string, rec sshKeyRecord, name string) {
	if knotInstalledSSHPrivateKey(sshDir, rec, name) {
		log.Debug("Removing SSH private key installed by knot", "path", filepath.Join(sshDir, name))
		os.Remove(filepath.Join(sshDir, name))
	} else if _, err := os.Stat(filepath.Join(sshDir, name)); err == nil {
		log.Info("Leaving SSH private key in place: it was changed after knot installed it", "path", filepath.Join(sshDir, name))
	}
}

// removeKnotSSHPrivateKey removes the key files knot installed, if they are
// still unchanged, and the record. Any other key file is left in place.
func removeKnotSSHPrivateKey(sshDir string, rec sshKeyRecord) {
	if len(rec) == 0 {
		return
	}
	for _, name := range rec.names() {
		removeKnotSSHPrivateKeyFile(sshDir, rec, name)
	}
	os.Remove(filepath.Join(sshDir, sshPrivateKeyRecord))
}

// UpdateSSHPrivateKey installs the space owner's SSH private key in ~/.ssh, or,
// when privateKey is empty, removes the one knot installed earlier. Only a key
// file knot wrote, and that is unchanged since, is ever replaced or removed;
// a key file the user made is never touched.
func UpdateSSHPrivateKey(privateKey string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	return updateSSHPrivateKeyIn(filepath.Join(home, ".ssh"), privateKey)
}

func updateSSHPrivateKeyIn(sshDir, privateKey string) error {
	privateKey = strings.TrimSpace(privateKey)
	rec := readSSHPrivateKeyRecord(sshDir)

	if privateKey == "" {
		removeKnotSSHPrivateKey(sshDir, rec)
		return nil
	}

	filename := sshPrivateKeyFilename(privateKey)
	keyPath := filepath.Join(sshDir, filename)
	content := []byte(privateKey + "\n")
	newHash := sshPrivateKeyHash(content)

	log.Debug("Updating SSH private key", "path", keyPath)
	if err := os.MkdirAll(sshDir, 0700); err != nil {
		return err
	}
	if err := os.Chmod(sshDir, 0700); err != nil {
		return err
	}

	// A file at the target name that knot didn't install, or that was changed
	// since, belongs to the user: keep it and don't install the owner's key.
	existing, err := os.ReadFile(keyPath)
	if err == nil && !bytes.Equal(existing, content) && !rec.owns(filename, existing) {
		log.Warn("Not installing the owner's SSH private key: a key the user made is already at its path", "path", keyPath)
		// A key knot installed under another name is no longer current.
		var kept sshKeyRecord
		for _, e := range rec {
			if e.name == filename {
				kept = append(kept, e)
			}
		}
		if len(kept) != len(rec) {
			for _, name := range rec.names() {
				if name != filename {
					removeKnotSSHPrivateKeyFile(sshDir, rec, name)
				}
			}
			writeSSHPrivateKeyRecord(sshDir, kept)
		}
		return nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	// The key files knot owns now, by what is in them; a recorded file that
	// is gone or was changed is no longer knot's.
	var owned sshKeyRecord
	var oldNames []string
	for _, name := range rec.names() {
		data, err := os.ReadFile(filepath.Join(sshDir, name))
		if err != nil || !rec.owns(name, data) {
			continue
		}
		owned = append(owned, sshKeyRecordEntry{name: name, hashes: []string{sshPrivateKeyHash(data)}})
		if name != filename {
			oldNames = append(oldNames, name)
		}
	}

	// Step 1: record the new key beside what knot owns now, so whether or
	// not the key write below happens, every knot key on disk matches.
	transition := sshKeyRecord{}
	added := false
	for _, e := range owned {
		if e.name == filename {
			if e.hashes[0] != newHash {
				e.hashes = append(e.hashes, newHash)
			}
			added = true
		}
		transition = append(transition, e)
	}
	if !added {
		transition = append(transition, sshKeyRecordEntry{name: filename, hashes: []string{newHash}})
	}
	if err := writeSSHPrivateKeyRecord(sshDir, transition); err != nil {
		return err
	}

	// Step 2: the key is written whole or not at all, so a failed write can't
	// leave a partial file that matches neither the key nor the record, and
	// that every later delivery would take for one the user made. On failure
	// the record still matches what is on disk, so it is left as it is.
	if err := writeFileAtomic(keyPath, content, 0600); err != nil {
		return err
	}

	// Step 3: knot's key under another name is no longer current.
	for _, name := range oldNames {
		removeKnotSSHPrivateKeyFile(sshDir, transition, name)
	}

	// Step 4: only the new key is knot's now.
	return writeSSHPrivateKeyRecord(sshDir, sshKeyRecord{{name: filename, hashes: []string{newHash}}})
}

// writeKeyContent writes the key, or the record, to the temporary file; a
// variable so a test can fail it part way or stop there as a crash would.
var writeKeyContent = func(f *os.File, content []byte) (int, error) { return f.Write(content) }

// writeFileAtomic writes content to path with mode perm by writing a
// temporary file in the same directory and renaming it over path, so path
// holds either its old content or all of the new. The temporary file is
// removed on failure.
func writeFileAtomic(path string, content []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()

	if err := f.Chmod(perm); err != nil {
		return err
	}
	if _, err := writeKeyContent(f, content); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	return nil
}
