package helper

import (
	"errors"
	"time"

	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceutil"
)

// orphanStopper stops the runtime of a space of this server that is recorded
// as stopped.
type orphanStopper struct {
	client  func(template *model.Template) (container.ContainerManager, error)
	running func(template *model.Template, space *model.Space) (bool, error)

	// retry is the wait between tries, and giveUp how long they go on, not
	// counting the wait for the space's lock.
	retry, giveUp time.Duration
}

// StopOrphanedSpace stops, in the background, what still runs of a space of
// this server that another server has recorded as stopped while the two were
// apart. It is what CleanupOnBoot does at the next start, with the shutdown
// script and the sync projects seen to as by any stop. The record is right
// already, so it isn't written.
func (h *Helper) StopOrphanedSpace(space *model.Space) {
	o := &orphanStopper{
		client: func(template *model.Template) (container.ContainerManager, error) {
			return h.createClient(template.Platform)
		},
		running: func(template *model.Template, space *model.Space) (bool, error) {
			refs, err := h.ListRunningSpaceRuntimeRefs(template, []*model.Space{space})
			return err == nil && spaceutil.RuntimeRefRunning(space, template, refs), err
		},
		retry:  5 * time.Second,
		giveUp: 10 * time.Minute,
	}
	go o.run(space.Id)
}

func (o *orphanStopper) run(spaceId string) {
	for began := time.Now(); ; time.Sleep(o.retry) {
		err := o.step(spaceId)
		if err == nil {
			return
		}
		if errors.Is(err, errSpaceBusy) {
			began = time.Now()
		}
		if time.Since(began) > o.giveUp {
			log.WithGroup("server").WithError(err).Error("couldn't stop a space that was stopped from another server, it is stopped when this server next starts", "space_id", spaceId)
			return
		}
	}
}

func (o *orphanStopper) step(spaceId string) error {
	// StartExitedSpaces, or the user, may be starting it.
	if transport := service.GetTransport(); transport != nil {
		token := transport.LockResource(spaceId)
		if token == "" {
			return errSpaceBusy
		}
		defer transport.UnlockResource(spaceId, token)
	}

	db := database.GetInstance()
	space, err := db.GetSpace(spaceId)
	if err != nil {
		return err
	}
	node, err := db.GetCfgValue("node_id")
	if err != nil {
		return err
	}
	if space.IsDeployed || space.IsDeleted || space.Zone != config.GetServerConfig().Zone || space.NodeId == "" || space.NodeId != node.Value {
		return nil
	}
	if space.IsPending {
		return errors.New("the space is starting or stopping")
	}
	template, err := db.GetTemplate(space.TemplateId)
	if err != nil {
		return err
	}
	if !template.IsNodeRuntime() {
		return nil
	}
	if running, err := o.running(template, space); err != nil || !running {
		return err
	}

	log.WithGroup("server").Info("stopping a space that was stopped from another server", "space_id", space.Id, "space_name", space.Name)
	client, err := o.client(template)
	if err != nil {
		return err
	}
	if err := executeSpaceScript(space, template, nil, template.ShutdownScriptId, false, ShutdownScriptTimeout); err != nil {
		log.WithError(err).Warn("system shutdown script failed", "space_id", space.Id)
	}
	flushSpaceSyncs(space)
	return client.StopSpaceRuntime(space)
}
