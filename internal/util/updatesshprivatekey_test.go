package util

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestUpdateSSHPrivateKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	privateKey := "-----BEGIN OPENSSH PRIVATE KEY-----\ntest\n-----END OPENSSH PRIVATE KEY-----"
	if err := UpdateSSHPrivateKey(privateKey); err != nil {
		t.Fatalf("UpdateSSHPrivateKey() error = %v", err)
	}

	keyPath := filepath.Join(home, ".ssh", "id_ed25519")
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("expected private key to be written: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("private key mode = %o, want 0600", info.Mode().Perm())
	}

	got, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("failed reading private key: %v", err)
	}
	if string(got) != privateKey+"\n" {
		t.Fatalf("private key content = %q, want %q", string(got), privateKey+"\n")
	}

	if err := UpdateSSHPrivateKey(""); err != nil {
		t.Fatalf("UpdateSSHPrivateKey(\"\") error = %v", err)
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatalf("expected private key to be removed, stat error = %v", err)
	}
}

func TestUpdateSSHPrivateKeyRSA(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	rsaKey := "-----BEGIN RSA PRIVATE KEY-----\ntest\n-----END RSA PRIVATE KEY-----"
	if err := UpdateSSHPrivateKey(rsaKey); err != nil {
		t.Fatalf("UpdateSSHPrivateKey() error = %v", err)
	}

	keyPath := filepath.Join(home, ".ssh", "id_rsa")
	if _, err := os.Stat(keyPath); err != nil {
		t.Fatalf("expected RSA private key at id_rsa: %v", err)
	}

	ed25519Path := filepath.Join(home, ".ssh", "id_ed25519")
	if _, err := os.Stat(ed25519Path); !os.IsNotExist(err) {
		t.Fatalf("expected id_ed25519 to not exist")
	}
}

func TestUpdateSSHPrivateKeyCleansOldKeyOnTypeChange(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	ed25519Key := "-----BEGIN OPENSSH PRIVATE KEY-----\ntest\n-----END OPENSSH PRIVATE KEY-----"
	if err := UpdateSSHPrivateKey(ed25519Key); err != nil {
		t.Fatalf("UpdateSSHPrivateKey() error = %v", err)
	}

	rsaKey := "-----BEGIN RSA PRIVATE KEY-----\ntest\n-----END RSA PRIVATE KEY-----"
	if err := UpdateSSHPrivateKey(rsaKey); err != nil {
		t.Fatalf("UpdateSSHPrivateKey() error = %v", err)
	}

	ed25519Path := filepath.Join(home, ".ssh", "id_ed25519")
	if _, err := os.Stat(ed25519Path); !os.IsNotExist(err) {
		t.Fatalf("expected old id_ed25519 to be removed after switching to RSA")
	}

	rsaPath := filepath.Join(home, ".ssh", "id_rsa")
	if _, err := os.Stat(rsaPath); err != nil {
		t.Fatalf("expected RSA key to exist: %v", err)
	}
}

// testSSHKeys returns, for each key file name, a real key of that type as
// OpenSSH PEM (plain and passphrase-protected) and as the legacy PEM knot
// writes under that name.
// Two sets are made once per test run, as RSA generation is slow under -race.
var testSSHKeySets [2]map[string]map[string]string

func testSSHKeys(t *testing.T) map[string]map[string]string {
	return testSSHKeySet(t, 0)
}

func testSSHKeySet(t *testing.T, n int) map[string]map[string]string {
	t.Helper()
	if testSSHKeySets[n] == nil {
		testSSHKeySets[n] = makeTestSSHKeys(t)
	}
	return testSSHKeySets[n]
}

func makeTestSSHKeys(t *testing.T) map[string]map[string]string {
	t.Helper()
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecDER, err := x509.MarshalECPrivateKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	openssh := func(k any, pass string) string {
		var b *pem.Block
		var err error
		if pass == "" {
			b, err = ssh.MarshalPrivateKey(k, "user@space")
		} else {
			b, err = ssh.MarshalPrivateKeyWithPassphrase(k, "user@space", []byte(pass))
		}
		if err != nil {
			t.Fatal(err)
		}
		return string(pem.EncodeToMemory(b))
	}
	return map[string]map[string]string{
		"id_ed25519": {
			"plain":     openssh(edKey, ""),
			"encrypted": openssh(edKey, "secret"),
			"knot":      openssh(edKey, ""),
		},
		"id_rsa": {
			"plain":     openssh(rsaKey, ""),
			"encrypted": openssh(rsaKey, "secret"),
			"knot":      string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)})),
		},
		"id_ecdsa": {
			"plain":     openssh(ecKey, ""),
			"encrypted": openssh(ecKey, "secret"),
			"knot":      string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: ecDER})),
		},
	}
}

func readOrEmpty(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		t.Fatal(err)
	}
	return string(b)
}

func TestUpdateSSHPrivateKeyRemovesOnlyKnotInstalledKey(t *testing.T) {
	keys := testSSHKeys(t)
	for name, k := range keys {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := updateSSHPrivateKeyIn(dir, k["knot"]); err != nil {
				t.Fatal(err)
			}
			if got := readOrEmpty(t, filepath.Join(dir, name)); got != strings.TrimSpace(k["knot"])+"\n" {
				t.Fatalf("%s not installed, got %q", name, got)
			}
			// Delivery stops (the owner cleared the key).
			if err := updateSSHPrivateKeyIn(dir, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
				t.Fatalf("knot-installed %s not removed: %v", name, err)
			}
			if _, err := os.Stat(filepath.Join(dir, sshPrivateKeyRecord)); !os.IsNotExist(err) {
				t.Fatalf("record not removed: %v", err)
			}
		})
	}
}

func TestUpdateSSHPrivateKeyLeavesUserKeys(t *testing.T) {
	keys := testSSHKeys(t)
	for _, variant := range []string{"plain", "encrypted"} {
		for name := range keys {
			t.Run(variant+"/"+name, func(t *testing.T) {
				dir := t.TempDir()
				userKey := keys[name][variant]
				if err := os.WriteFile(filepath.Join(dir, name), []byte(userKey), 0600); err != nil {
					t.Fatal(err)
				}

				// No key delivered, repeatedly (each registration).
				for i := 0; i < 2; i++ {
					if err := updateSSHPrivateKeyIn(dir, ""); err != nil {
						t.Fatal(err)
					}
				}
				if got := readOrEmpty(t, filepath.Join(dir, name)); got != userKey {
					t.Fatalf("user %s %s changed or removed with no key delivered", variant, name)
				}

				// The owner's key of the same type delivered: the user's file is kept.
				other := testSSHKeySet(t, 1)[name]["knot"]
				if err := updateSSHPrivateKeyIn(dir, other); err != nil {
					t.Fatal(err)
				}
				if got := readOrEmpty(t, filepath.Join(dir, name)); got != userKey {
					t.Fatalf("user %s %s overwritten by the owner's key", variant, name)
				}

				// The owner's key of another type delivered then withdrawn:
				// knot's own file comes and goes, the user's stays.
				otherName := "id_rsa"
				if name == "id_rsa" {
					otherName = "id_ed25519"
				}
				if err := updateSSHPrivateKeyIn(dir, keys[otherName]["knot"]); err != nil {
					t.Fatal(err)
				}
				if readOrEmpty(t, filepath.Join(dir, otherName)) == "" {
					t.Fatalf("owner's %s not installed beside the user's key", otherName)
				}
				if err := updateSSHPrivateKeyIn(dir, ""); err != nil {
					t.Fatal(err)
				}
				if readOrEmpty(t, filepath.Join(dir, otherName)) != "" {
					t.Fatalf("owner's %s not removed", otherName)
				}
				if got := readOrEmpty(t, filepath.Join(dir, name)); got != userKey {
					t.Fatalf("user %s %s changed or removed", variant, name)
				}
			})
		}
	}
}

func TestUpdateSSHPrivateKeyReplacedWhenOwnerKeyChanges(t *testing.T) {
	first := testSSHKeys(t)
	second := testSSHKeySet(t, 1)
	dir := t.TempDir()

	if err := updateSSHPrivateKeyIn(dir, first["id_ed25519"]["knot"]); err != nil {
		t.Fatal(err)
	}
	// Same type, new key.
	if err := updateSSHPrivateKeyIn(dir, second["id_ed25519"]["knot"]); err != nil {
		t.Fatal(err)
	}
	if got := readOrEmpty(t, filepath.Join(dir, "id_ed25519")); got != strings.TrimSpace(second["id_ed25519"]["knot"])+"\n" {
		t.Fatalf("id_ed25519 not replaced by the owner's new key")
	}
	// Another type: the old knot file goes.
	if err := updateSSHPrivateKeyIn(dir, second["id_ecdsa"]["knot"]); err != nil {
		t.Fatal(err)
	}
	if readOrEmpty(t, filepath.Join(dir, "id_ed25519")) != "" {
		t.Fatalf("old knot id_ed25519 not removed on type change")
	}
	if got := readOrEmpty(t, filepath.Join(dir, "id_ecdsa")); got != strings.TrimSpace(second["id_ecdsa"]["knot"])+"\n" {
		t.Fatalf("id_ecdsa not installed")
	}
}

func TestUpdateSSHPrivateKeyLeavesKnotKeyTheUserChanged(t *testing.T) {
	keys := testSSHKeys(t)
	dir := t.TempDir()
	if err := updateSSHPrivateKeyIn(dir, keys["id_ed25519"]["knot"]); err != nil {
		t.Fatal(err)
	}
	userKey := keys["id_ed25519"]["encrypted"]
	if err := os.WriteFile(filepath.Join(dir, "id_ed25519"), []byte(userKey), 0600); err != nil {
		t.Fatal(err)
	}
	if err := updateSSHPrivateKeyIn(dir, ""); err != nil {
		t.Fatal(err)
	}
	if got := readOrEmpty(t, filepath.Join(dir, "id_ed25519")); got != userKey {
		t.Fatalf("key the user replaced was removed")
	}
}

func TestUpdateSSHPrivateKeyAdoptsIdenticalUnrecordedKey(t *testing.T) {
	// A key an earlier agent wrote has no record; if it is exactly the key
	// delivered now, it is knot's and is recorded, so it can later be removed.
	keys := testSSHKeys(t)
	dir := t.TempDir()
	content := strings.TrimSpace(keys["id_rsa"]["knot"]) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "id_rsa"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if err := updateSSHPrivateKeyIn(dir, keys["id_rsa"]["knot"]); err != nil {
		t.Fatal(err)
	}
	if err := updateSSHPrivateKeyIn(dir, ""); err != nil {
		t.Fatal(err)
	}
	if readOrEmpty(t, filepath.Join(dir, "id_rsa")) != "" {
		t.Fatalf("adopted knot key not removed")
	}
}

// A key write that fails part way leaves the key file as it was and no
// temporary file, and the next delivery still installs the owner's key
// rather than taking a partial file for one the user made.
func TestUpdateSSHPrivateKeyFailedWriteLeavesNoPartialKey(t *testing.T) {
	first := testSSHKeys(t)
	second := testSSHKeySet(t, 1)
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "id_ed25519")

	failWrites := func() {
		prev := writeKeyContent
		writeKeyContent = func(f *os.File, content []byte) (int, error) {
			n, _ := f.Write(content[:len(content)/2])
			return n, errors.New("disk full")
		}
		t.Cleanup(func() { writeKeyContent = prev })
	}
	restore := func() { writeKeyContent = func(f *os.File, c []byte) (int, error) { return f.Write(c) } }
	noTemp := func() {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp-") {
				t.Fatalf("temporary file left behind: %s", e.Name())
			}
		}
	}

	// No key yet: a failed write leaves none.
	failWrites()
	if err := updateSSHPrivateKeyIn(dir, first["id_ed25519"]["knot"]); err == nil {
		t.Fatal("expected the failed write to be reported")
	}
	if _, err := os.Stat(keyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial key file left at %s: %v", keyPath, err)
	}
	noTemp()
	restore()
	if err := updateSSHPrivateKeyIn(dir, first["id_ed25519"]["knot"]); err != nil {
		t.Fatal(err)
	}
	firstContent := strings.TrimSpace(first["id_ed25519"]["knot"]) + "\n"
	if got := readOrEmpty(t, keyPath); got != firstContent {
		t.Fatal("owner's key not installed after a failed write")
	}

	// Replacing knot's key: a failed write keeps the old key, still knot's,
	// so the next delivery replaces it.
	failWrites()
	if err := updateSSHPrivateKeyIn(dir, second["id_ed25519"]["knot"]); err == nil {
		t.Fatal("expected the failed write to be reported")
	}
	if got := readOrEmpty(t, keyPath); got != firstContent {
		t.Fatal("failed write changed the existing key")
	}
	noTemp()
	restore()
	if err := updateSSHPrivateKeyIn(dir, second["id_ed25519"]["knot"]); err != nil {
		t.Fatal(err)
	}
	if got := readOrEmpty(t, keyPath); got != strings.TrimSpace(second["id_ed25519"]["knot"])+"\n" {
		t.Fatal("owner's new key not installed after a failed write")
	}
	if info, err := os.Stat(keyPath); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("key mode: %v, %v", info, err)
	}
}
