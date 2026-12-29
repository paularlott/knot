package helper

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container/nomad"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceutil"
	"github.com/paularlott/knot/internal/sse"
)

var (
	// nomadCheckInterval is how often CheckNomadJobs looks.
	nomadCheckInterval = 5 * time.Minute
	// nomadJobLeft is how long a space must have been deleted before its job is
	// taken to be left behind: a shutdown script may run until then.
	nomadJobLeft = 5 * time.Minute
	// nomadPendingLeft is how long a space must have been starting or stopping
	// before another server sees to it, as the one that did may be gone. It is
	// more than that one takes to give up a start.
	nomadPendingLeft = 40 * time.Minute
	// stopAsAskedRetry is the wait for a space's lock to be free.
	stopAsAskedRetry = 5 * time.Second
)

// CheckNomadJobs sees, until ctx ends, to what no server is seeing to any more:
// the jobs of deleted spaces that couldn't be stopped, and spaces left starting
// or stopping. Every server does, as the one that began it may not come back.
func (h *Helper) CheckNomadJobs(ctx context.Context) {
	for {
		h.stopDeletedJobs()
		select {
		case <-ctx.Done():
			return
		case <-time.After(nomadCheckInterval):
		}
		h.watchPendingJobs(nomadPendingLeft)
	}
}

func (h *Helper) stopDeletedJobs() {
	logger := log.WithGroup("server")
	spaces, err := database.GetInstance().GetSpaces()
	if err != nil {
		logger.WithError(err).Error("failed to get the deleted spaces")
		return
	}
	var deleted []*model.Space
	for _, space := range spaces {
		// Only a space on Nomad has a namespace
		if space.IsDeleted && space.NomadNamespace != "" && space.ContainerId != "" && space.Zone == config.GetServerConfig().Zone &&
			time.Since(space.UpdatedAt.Time()) >= nomadJobLeft {
			deleted = append(deleted, space)
		}
	}
	if len(deleted) == 0 {
		return
	}
	client, err := nomad.NewClient()
	if err != nil {
		logger.WithError(err).Error("failed to create the Nomad client to stop the jobs of deleted spaces")
		return
	}
	client.StopDeletedJobs(deleted)
}

// stopsAsAsked has the spaces, by ID, that StopAsAsked is at work on.
var stopsAsAsked sync.Map

// StopAsAsked stops a Nomad space that runs though it was asked to stop, as the
// server that started it hadn't heard of that: see model.Space.StopIgnored. Each
// server that finds one may call it, and the first to lock the space does it.
func (h *Helper) StopAsAsked(spaceId string) {
	if _, busy := stopsAsAsked.LoadOrStore(spaceId, true); busy {
		return
	}
	defer stopsAsAsked.Delete(spaceId)

	client, err := nomad.NewClient()
	if err != nil {
		log.WithError(err).Error("failed to create the Nomad client to stop a space", "space_id", spaceId)
		return
	}
	space, template, err := markStoppingAsAsked(client, spaceId)
	for errors.Is(err, errSpaceBusy) {
		time.Sleep(stopAsAskedRetry)
		space, template, err = markStoppingAsAsked(client, spaceId)
	}
	if err != nil {
		log.WithError(err).Error("failed to stop a space that was asked to stop", "space_id", spaceId)
	}
	if err != nil || space == nil {
		return
	}
	log.Info("stopping a space that was started by a server that hadn't heard it was to stop", "space_id", space.Id, "space_name", space.Name)

	if err := executeSpaceScript(space, template, nil, template.ShutdownScriptId, false, ShutdownScriptTimeout); err != nil {
		log.WithError(err).Warn("system shutdown script failed", "space_id", space.Id)
	}
	flushSpaceSyncs(space)

	if err := client.DeleteSpaceJob(space, nil); err != nil {
		log.WithError(err).Error("failed to stop the job of a space that was asked to stop, trying again", "space_id", space.Id)
		client.MonitorJobState(space, nil)
	}
}

// markStoppingAsAsked marks a space as stopping and returns it, if it ignores a
// stop still and its job says so too. If not it returns nil, with the record put
// right by what the job says. Nothing is changed if Nomad doesn't answer:
// CheckNomadJobs tries again.
func markStoppingAsAsked(client *nomad.NomadClient, spaceId string) (*model.Space, *model.Template, error) {
	db := database.GetInstance()
	if space, err := db.GetSpace(spaceId); err != nil || !space.StopIgnored() {
		return nil, nil, err
	}
	transport := service.GetTransport()
	if transport != nil {
		token, err := transport.LockResource(spaceId)
		if err != nil {
			return nil, nil, errSpaceBusy
		}
		defer transport.UnlockResource(spaceId, token)
	}
	space, err := db.GetSpace(spaceId)
	if err != nil || !space.StopIgnored() {
		return nil, nil, err
	}
	template, err := db.GetTemplate(space.TemplateId)
	if err != nil {
		return nil, nil, err
	}
	job, err := client.RunningJob(space)
	if err != nil {
		return nil, nil, err
	}

	defer lockSpace(spaceId)()
	if now, err := db.GetSpace(spaceId); err != nil || now.UpdatedAt != space.UpdatedAt || now.AskedAt != space.AskedAt {
		return nil, nil, err // asked for something else meanwhile
	}
	fields := []string{"UpdatedAt"}
	switch job {
	case nomad.JobWanted: // the record that says so is on its way
		return nil, nil, nil
	case nomad.JobGone:
		return nil, nil, spaceutil.MarkSpaceStopped(space)
	case nomad.JobUntold: // started since, for all that is known
		space.WithdrawStop()
		fields = append(fields, "AskedAt", "AskedToRun")
	default:
		space.IsPending = true
		fields = append(fields, "IsPending")
	}
	space.UpdatedAt = hlc.Now()
	if err := db.SaveSpace(space, fields); err != nil {
		return nil, nil, err
	}
	if transport != nil {
		transport.GossipSpace(space)
	}
	if job == nomad.JobUntold {
		return nil, nil, nil
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)
	return space, template, nil
}
