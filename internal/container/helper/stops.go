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
	"github.com/paularlott/knot/internal/spaceutil"
	"github.com/paularlott/knot/internal/sse"
)

// deleteStopWait is how long a delete waits for the stop under way.
const deleteStopWait = 10 * time.Minute

// spaceStop is the stop of a space under way on this server, alone or for a
// restart. What is asked for meanwhile doesn't stop the space a second time, but
// changes what becomes of it once it has stopped: the last request wins.
type spaceStop struct {
	ticket   uint64    // of the last request
	restart  *startFor // how to start it again, nil if it is to stay stopped
	deleting bool
}

type startFor struct {
	template *model.Template
	user     *model.User
}

// spaceStops has the stop under way of each space, by ID. It is used with the
// space locked. One whose stop failed stays there until the next: the space's
// record then says that it isn't stopping.
var spaceStops sync.Map

// onNomad reports whether a space is run by Nomad. Any server of its zone may
// act on such a space, so what is asked of one is recorded for the others.
func onNomad(space *model.Space) bool {
	template, err := database.GetInstance().GetTemplate(space.TemplateId)
	return err == nil && template.Platform == model.PlatformNomad
}

// newTicket is container.NewTicket for a request made of this server now, which
// is later than what it holds as last asked whatever the servers' clocks say.
func newTicket(space *model.Space) uint64 {
	return uint64(database.StampAfter(space.AskedAt))
}

// beginStop marks a space as pending and returns its stop, with space brought up
// to date. It returns nil if there is nothing more to do: the space is being
// stopped already, or is starting, and what was asked for follows that. restart
// is nil for a stop. What was asked is recorded for a Nomad space, as any server
// may be asked next.
func (h *Helper) beginStop(space *model.Space, ticket uint64, restart *startFor) (*spaceStop, error) {
	if space.IsDeployed && !space.IsPending {
		container.WaitStart(space.Id)
	}

	defer lockSpace(space.Id)()
	db := database.GetInstance()
	if now, err := db.GetSpace(space.Id); err == nil {
		*space = *now
	}
	nomad, lastAsked := onNomad(space), uint64(space.AskedAt)
	if nomad {
		if lastAsked > ticket {
			return nil, nil // the server that was asked since sees to it
		}
		space.AskedAt, space.AskedToRun = hlc.Timestamp(ticket), restart != nil
	}
	record := func(fields ...string) error {
		space.UpdatedAt = hlc.Now()
		if err := db.SaveSpace(space, append(fields, "AskedAt", "AskedToRun", "UpdatedAt")); err != nil {
			return err
		}
		if transport := service.GetTransport(); transport != nil {
			transport.GossipSpace(space)
		}
		return nil
	}

	if v, ok := spaceStops.Load(space.Id); ok {
		stop := v.(*spaceStop)
		if stop.deleting || stop.ticket > ticket {
			return nil, nil
		}
		// On Nomad it may be another server's by now
		if space.IsPending && space.IsDeployed && (!nomad || lastAsked == stop.ticket) {
			stop.ticket, stop.restart = ticket, restart
			if nomad {
				return nil, record()
			}
			return nil, nil
		}
	}

	// A start that is still fetching its image is given up
	own := *space
	if container.AfterStart(space.Id, ticket, restart != nil, func(next *container.Start, gaveUp bool) {
		var err error
		nothing := !gaveUp && startMadeNothing(&own)
		switch {
		case nothing && restart != nil:
			if next = container.BeginStartFor(own.Id, ticket); next != nil {
				err = h.startSpace(&own, restart.template, restart.user, next)
			}
		case gaveUp && restart != nil:
			err = h.startSpace(&own, restart.template, restart.user, next)
		case gaveUp || nothing: // there is nothing to stop
			err = spaceutil.MarkSpaceStopped(&own)
		case restart != nil:
			err = h.restartSpace(&own, restart, ticket)
		default:
			err = h.stopSpace(&own, ticket)
		}
		if err != nil {
			log.WithError(err).Error("failed to stop or restart a space that was starting", "space_id", own.Id, "restart", restart != nil)
		}
	}) {
		if nomad {
			return nil, record()
		}
		return nil, nil
	}

	space.IsPending = true
	space.StartFailed = false
	if err := record("IsPending", "StartFailed"); err != nil {
		return nil, err
	}
	stop := &spaceStop{ticket: ticket, restart: restart}
	spaceStops.Store(space.Id, stop)
	sse.PublishSpaceChanged(space.Id, space.UserId)
	return stop, nil
}

// startMadeNothing reports whether a Nomad space, whose start on this server has
// ended, has no job to stop, and brings space up to date if so.
func startMadeNothing(space *model.Space) bool {
	defer lockSpace(space.Id)()
	now, err := database.GetInstance().GetSpace(space.Id)
	if err != nil || !onNomad(now) || now.IsPending || now.IsDeployed || now.ContainerId != "" || now.IsDeleted {
		return false
	}
	*space = *now
	return true
}

// stopEnded is called once a space has stopped, and starts it again if that is
// what was asked for last.
func (h *Helper) stopEnded(space *model.Space, stop *spaceStop) {
	unlock := lockSpace(space.Id)
	if !spaceStops.CompareAndDelete(space.Id, stop) || stop.restart == nil {
		unlock()
		return
	}
	// Its owner may have been deleted through another server, or something else
	// have been asked of one for a Nomad space, which that server then sees to
	if now, err := database.GetInstance().GetSpace(space.Id); err == nil && (now.IsDeleted || now.IsDeleting || uint64(now.AskedAt) > stop.ticket) {
		unlock()
		return
	}
	// Begun with the space locked, so that what is asked for next finds either
	// the stop or the start
	start := container.BeginStartFor(space.Id, stop.ticket)
	unlock()
	if start == nil {
		return // somebody has started it since
	}
	// Nothing waits on this, so a failure is logged; startSpace leaves the space
	// not pending whether it refused or failed.
	if err := h.startSpace(space, stop.restart.template, stop.restart.user, start); err != nil {
		log.WithError(err).Warn("RestartSpace: the space was stopped but could not be started again", "space_id", space.Id, "space_name", space.Name)
	}
}

// endForDelete waits for the stop or start under way of a space that is being
// deleted, which nothing follows, and has space say what came of it. Its owner
// may be deleted at any time.
func endForDelete(space *model.Space) {
	db := database.GetInstance()

	unlock := lockSpace(space.Id)
	v, stopping := spaceStops.Load(space.Id)
	if stopping {
		stop := v.(*spaceStop)
		stop.deleting, stop.restart = true, nil
	}
	unlock()
	for end := time.Now().Add(deleteStopWait); stopping && time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if now, ok := spaceStops.Load(space.Id); !ok || now != v {
			break
		}
		if now, err := db.GetSpace(space.Id); err != nil || !now.IsPending || !now.IsDeployed {
			break // stopped, or it couldn't be
		}
	}
	if stopping {
		spaceStops.CompareAndDelete(space.Id, v)
	}

	starting, gaveUp := container.GiveUpStart(space.Id)
	if !stopping && !starting {
		return
	}
	if now, err := db.GetSpace(space.Id); err == nil {
		space.IsPending, space.IsDeployed = now.IsPending && !gaveUp, now.IsDeployed
		space.ContainerId, space.NomadNamespace = now.ContainerId, now.NomadNamespace
		db.SaveSpace(space, []string{"IsPending"})
	}
}
