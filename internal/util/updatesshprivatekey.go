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

// readSSHPrivateKeyRecord returns the key file name and hash knot recorded, or
// empty strings when there is no usable record.
func readSSHPrivateKeyRecord(sshDir string) (string, string) {
	data, err := os.ReadFile(filepath.Join(sshDir, sshPrivateKeyRecord))
	if err != nil {
		return "", ""
	}
	fields := strings.Fields(string(data))
	if len(fields) != 2 {
		return "", ""
	}
	switch fields[0] {
	case "id_ed25519", "id_rsa", "id_ecdsa":
		return fields[0], fields[1]
	}
	return "", ""
}

// knotInstalledSSHPrivateKey reports whether sshDir/name is the file knot
// recorded installing and still holds exactly what knot wrote.
func knotInstalledSSHPrivateKey(sshDir, recName, recHash, name string) bool {
	if recName == "" || recName != name {
		return false
	}
	content, err := os.ReadFile(filepath.Join(sshDir, name))
	if err != nil {
		return false
	}
	return sshPrivateKeyHash(content) == recHash
}

// removeKnotSSHPrivateKey removes the key file knot installed, if it is still
// unchanged, and the record. Any other key file is left in place.
func removeKnotSSHPrivateKey(sshDir, recName, recHash string) {
	if recName == "" {
		return
	}
	if knotInstalledSSHPrivateKey(sshDir, recName, recHash, recName) {
		log.Debug("Removing SSH private key installed by knot", "path", filepath.Join(sshDir, recName))
		os.Remove(filepath.Join(sshDir, recName))
	} else if _, err := os.Stat(filepath.Join(sshDir, recName)); err == nil {
		log.Info("Leaving SSH private key in place: it was changed after knot installed it", "path", filepath.Join(sshDir, recName))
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
	recName, recHash := readSSHPrivateKeyRecord(sshDir)

	if privateKey == "" {
		removeKnotSSHPrivateKey(sshDir, recName, recHash)
		return nil
	}

	filename := sshPrivateKeyFilename(privateKey)
	keyPath := filepath.Join(sshDir, filename)
	content := []byte(privateKey + "\n")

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
	if err == nil && !bytes.Equal(existing, content) && !knotInstalledSSHPrivateKey(sshDir, recName, recHash, filename) {
		log.Warn("Not installing the owner's SSH private key: a key the user made is already at its path", "path", keyPath)
		// A key knot installed under another name is no longer current.
		if recName != filename {
			removeKnotSSHPrivateKey(sshDir, recName, recHash)
		}
		return nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	oldIsKnots := recName != "" && recName != filename && knotInstalledSSHPrivateKey(sshDir, recName, recHash, recName)

	// Record before writing, so a key knot wrote is always one it can find.
	// The key is written whole or not at all, so a failed write can't leave
	// a partial file that matches neither the key nor the record, and that
	// every later delivery would take for one the user made.
	recordPath := filepath.Join(sshDir, sshPrivateKeyRecord)
	prevRecord, prevErr := os.ReadFile(recordPath)
	if err := os.WriteFile(recordPath, []byte(filename+" "+sshPrivateKeyHash(content)+"\n"), 0600); err != nil {
		return err
	}
	if err := writeFileAtomic(keyPath, content, 0600); err != nil {
		// The key file is as it was, so put back the record that matches it.
		if prevErr == nil {
			os.WriteFile(recordPath, prevRecord, 0600)
		} else {
			os.Remove(recordPath)
		}
		return err
	}

	if oldIsKnots {
		os.Remove(filepath.Join(sshDir, recName))
	}

	return nil
}

// writeKeyContent writes the key to the temporary file; a variable so a test
// can fail it part way.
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
