package kvm

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/service"
)

// instanceFile, in the space's directory, holds the cloud-init instance-id the
// VM's agent last connected with and the hash of its seed. The .new file is the
// one the VM was last started with.
const instanceFile = "instance-id"

// nextInstanceID returns the instance-id to start the VM with. cloud-init
// applies the network configuration and most of the user-data once per
// instance-id, and makes new SSH host keys for a new one, so an unchanged seed
// keeps its id. A changed one gets a new id, as does a VM whose agent didn't
// connect after its last start: cloud-init may have been cut short.
func nextInstanceID(spaceDir, seedHash string) (string, error) {
	path := filepath.Join(spaceDir, instanceFile)
	saved, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	id, hash, _ := strings.Cut(string(saved), " ")
	if id == "" || hash != seedHash {
		id = "knot-" + uuid.NewString()
	}
	if err := os.WriteFile(path+".new", []byte(id+" "+seedHash), 0600); err != nil {
		return "", err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	return id, nil
}

// keepInstanceID keeps the instance-id the VM was started with for its next
// start once its agent, which cloud-init enables last, connects.
func keepInstanceID(spaceId, spaceDir string) {
	path := filepath.Join(spaceDir, instanceFile)
	for end := time.Now().Add(spaceStartupTimeout); time.Now().Before(end); time.Sleep(pollInterval) {
		if _, err := os.Stat(path + ".new"); err != nil {
			return // kept already, or the space is gone
		}
		if service.HasAgent(spaceId) {
			if err := os.Rename(path+".new", path); err != nil && !os.IsNotExist(err) {
				log.WithError(err).Error("keeping cloud-init instance-id error", "dir", spaceDir)
			}
			return
		}
	}
}
