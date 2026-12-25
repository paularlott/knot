package helper

import (
	"sync"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/service"
)

const (
	keptRetry  = 5 * time.Second
	keptGiveUp = 10 * time.Minute
)

// keptMux is held while what is kept of a space is stopped, removed or taken up
// again, so that a stop doesn't reach the space once it has started again.
var keptMux sync.Mutex

func findKept(spaceId string) (*model.Space, error) {
	kept, err := container.KeptSpaces()
	if err != nil {
		return nil, err
	}
	for _, space := range kept {
		if space.Id == spaceId {
			return space, nil
		}
	}
	return nil, nil
}

// SettleKept sees, in the background, to what this server keeps of a space that
// was moved off it while it was offline: its container or VM is stopped, and
// once the space is deleted all of it goes. The runtime may not be up yet, so
// it is tried for some time, and again when the server next starts.
func (h *Helper) SettleKept(spaceId string) {
	go func() {
		for began := time.Now(); ; time.Sleep(keptRetry) {
			err := h.settleKept(spaceId)
			if err == nil {
				return
			}
			if time.Since(began) > keptGiveUp {
				log.WithGroup("server").WithError(err).Error("couldn't deal with what is kept of a moved space, it is tried again when this server next starts", "space_id", spaceId)
				return
			}
		}
	}()
}

func (h *Helper) settleKept(spaceId string) error {
	keptMux.Lock()
	defer keptMux.Unlock()

	kept, err := findKept(spaceId)
	if err != nil || kept == nil {
		return err
	}
	template, err := database.GetInstance().GetTemplate(kept.TemplateId)
	if err != nil {
		return err
	}
	if kept.IsDeleted {
		if err := h.CleanupMigratedSpaceArtifacts(kept, template); err != nil {
			return err
		}
		log.WithGroup("server").Info("removed what was kept of a deleted space", "space_id", spaceId)
		return container.ForgetKept(spaceId)
	}
	if kept.ContainerId == "" {
		return nil
	}

	client, err := h.createClient(template.Platform)
	if err != nil {
		return err
	}
	if err := client.StopSpaceRuntime(kept); err != nil {
		return err
	}
	if template.Platform == model.PlatformKvm {
		return nil // the VM is shut down, and has the disk
	}
	// Removed; another space's may have its name from now on
	kept.ContainerId = ""
	return container.KeepSpace(kept)
}

// useKept gives a space that starts on this server again what was kept of it
// here. Volumes its template doesn't name now stay kept.
func useKept(client container.ContainerManager, space *model.Space, template *model.Template, user *model.User, variables map[string]interface{}) error {
	db := database.GetInstance()
	node, err := db.GetCfgValue("node_id")
	if err != nil {
		return err
	}
	if space.NodeId != node.Value || !space.VolumeData.KeptOn(node.Value) {
		return nil
	}

	keptMux.Lock()
	defer keptMux.Unlock()

	kept, err := findKept(space.Id)
	if err != nil {
		return err
	}
	if kept != nil {
		if err := client.StopSpaceRuntime(kept); err != nil {
			return err
		}
		had := *space
		had.VolumeData = kept.VolumeData
		found, err := template.RecoverVolumeData(&had, user, variables)
		if err != nil {
			return err
		}
		for _, key := range found.Unnamed {
			kept.VolumeData.Keep(key)
		}
		for key, data := range kept.VolumeData {
			space.VolumeData[key] = data
		}
		if template.Platform == model.PlatformKvm {
			// With the hash it had here, the VM is defined again if the
			// template has changed since.
			space.ContainerId, space.TemplateHash = kept.ContainerId, kept.TemplateHash
			space.UpdatedAt = hlc.Now()
			if err := db.SaveSpace(space, []string{"ContainerId", "TemplateHash", "UpdatedAt"}); err != nil {
				return err
			}
		}
	}
	space.VolumeData.UsedAgain(node.Value)
	if err := service.SaveSpaceVolumes(space); err != nil {
		return err
	}
	return container.ForgetKept(space.Id)
}
