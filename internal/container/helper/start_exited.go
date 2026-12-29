package helper

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceutil"
	"github.com/paularlott/knot/internal/startlog"
)

// exitedStarter starts the spaces that were running before this server's
// host restarted, and that nothing else has started since.
type exitedStarter struct {
	client func(template *model.Template) (container.ContainerManager, error)

	// settle is how long a runtime must be seen stopped before it is
	// started: Docker, and libvirt where it is set up to, start their own
	// after a restart of the host.
	settle time.Duration
	// verify is how long after its start a runtime is looked at again.
	verify time.Duration
	// retry is the first wait after a failure; it doubles up to maxRetry.
	retry, maxRetry time.Duration
	// giveUp is how long a runtime that doesn't answer is waited for. Waiting
	// for the space's lock doesn't count: a zone may be long without a leader.
	giveUp time.Duration
	// began is when it started, and otherRuntime how long after that a
	// container missing from the detected runtime may still be another's,
	// one that isn't up yet.
	began        time.Time
	otherRuntime time.Duration
	// maxStarts is how many times a space's start is tried.
	maxStarts int
	// parallel is how many spaces are looked at or started at once.
	parallel int

	nodeId string // this server's
}

func newExitedStarter(h *Helper) *exitedStarter {
	return &exitedStarter{
		client:       h.createClientFor,
		settle:       10 * time.Second,
		verify:       3 * time.Second,
		retry:        5 * time.Second,
		maxRetry:     30 * time.Second,
		giveUp:       10 * time.Minute,
		otherRuntime: time.Minute,
		maxStarts:    8,
		parallel:     3,
	}
}

// startsExited reports whether StartExitedSpaces handles the template's spaces.
// Nomad places its own jobs again, and Apple containers are not covered.
func startsExited(template *model.Template) bool {
	switch template.Platform {
	case model.PlatformDocker, model.PlatformPodman, model.PlatformContainer, model.PlatformKvm:
		return true
	}
	return false
}

// StartExitedSpaces starts again the spaces of this server that are recorded
// as running but whose container or VM is stopped, as after a restart of the
// host: Podman, unlike Docker, doesn't start its containers again. The
// existing container is started, so what was written in it is kept. Call it
// once the space records are as up to date with the cluster as they can be.
// They may still be old, so nothing it writes beats a change made elsewhere.
// It returns when every space is dealt with, or ctx ends.
func (h *Helper) StartExitedSpaces(ctx context.Context) {
	newExitedStarter(h).run(ctx)
}

func (s *exitedStarter) run(ctx context.Context) {
	logger := log.WithGroup("server")

	db := database.GetInstance()
	node, err := db.GetCfgValue("node_id")
	if err != nil || node == nil || node.Value == "" {
		logger.WithError(err).Error("this server's node_id is not known, not starting any space again")
		return
	}
	s.nodeId = node.Value

	spaces, err := db.GetSpaces()
	if err != nil {
		logger.WithError(err).Error("failed to get the spaces to start again")
		return
	}

	// Closed when the space is dealt with, for those that depend on it.
	done := make(map[string]chan struct{})
	var mine []*model.Space
	for _, space := range spaces {
		if s.runsHere(space) {
			mine = append(mine, space)
			done[space.Id] = make(chan struct{})
		}
	}

	slots := make(chan struct{}, s.parallel)
	s.began = time.Now()
	var wg sync.WaitGroup
	for _, space := range mine {
		wg.Go(func() {
			defer close(done[space.Id])
			// A dependency that can't be started doesn't keep the space
			// down: it was running when the host stopped too.
			for _, id := range space.DependsOn {
				if dependency, ok := done[id]; ok {
					select {
					case <-dependency:
					case <-time.After(2 * s.giveUp): // records that depend on each other
					case <-ctx.Done():
						return
					}
				}
			}
			s.start(ctx, space.Id, slots)
		})
	}
	wg.Wait()
}

// runsHere reports whether the record says the space is running on this
// server, with nothing under way.
func (s *exitedStarter) runsHere(space *model.Space) bool {
	return space.IsDeployed && !space.IsPending && !space.IsDeleting && !space.IsDeleted &&
		space.ContainerId != "" &&
		space.Zone == config.GetServerConfig().Zone && (space.NodeId == "" || space.NodeId == s.nodeId)
}

var errSpaceBusy = errors.New("the space can't be locked")

// start deals with one space: it waits for the runtime, and starts what is
// stopped until it stays up or maxStarts is reached.
func (s *exitedStarter) start(ctx context.Context, spaceId string, slots chan struct{}) {
	logger := log.WithGroup("server")
	db := database.GetInstance()
	wait := s.retry
	starts := 0
	settled := false // seen stopped for long enough
	started := false // by the last step, to be looked at before another try
	since := s.began // what giveUp counts from

	for {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		space, state, tried, err := s.step(ctx, spaceId, settled && !started && starts < s.maxStarts)
		<-slots

		if ctx.Err() != nil || space == nil {
			return
		}
		if tried {
			starts++
		}
		started = tried && err == nil

		pause := wait
		switch {
		case started:
			pause = s.verify

		case err != nil && !tried:
			// The state isn't known, so neither is it recorded as stopped.
			if errors.Is(err, errSpaceBusy) {
				since = time.Now()
			}
			if time.Since(since) > s.giveUp {
				logger.WithError(err).Error("giving up on starting a space again after the restart", "space_id", space.Id, "space_name", space.Name)
				queueReconcile(space.Id)
				return
			}
			if wait == s.retry { // said once
				logger.WithError(err).Warn("can't check on a space that was running before the restart, trying again", "space_id", space.Id, "space_name", space.Name, "for_up_to", s.giveUp)
			}
			wait = min(2*wait, s.maxRetry)

		case err == nil && state == container.RuntimeOther:
			// Docker, for one, goes on trying itself after a failed start, so
			// the space may still come up: it is left recorded as it was,
			// unhealthy until its agent connects.
			logger.Warn("space was running before the restart and is neither running nor stopped, leaving it to its runtime", "space_id", space.Id, "space_name", space.Name)
			queueReconcile(space.Id)
			return

		case err == nil && state == container.RuntimeRunning:
			if starts > 0 {
				logger.Info("space is running again after the restart", "space_id", space.Id, "space_name", space.Name)
				startlog.Info(space.Id, "Started")
			}
			queueReconcile(space.Id)
			return

		case err == nil && state == container.RuntimeMissing:
			logger.Warn("space was running before the restart but its container or VM is gone, not starting it", "space_id", space.Id, "space_name", space.Name)
			queueReconcile(space.Id)
			return

		case !settled:
			settled = true
			pause = s.settle

		case starts >= s.maxStarts:
			// The last try failed, or it is stopped again since.
			if err == nil {
				err = errors.New("it doesn't stay up once started")
			}
			logger.WithError(err).Error("couldn't start a space again after the restart, marking it stopped", "space_id", space.Id, "space_name", space.Name, "tries", starts)
			startlog.Error(space.Id, "Couldn't start the space again: %s", container.UserError(err))
			if current, dbErr := db.GetSpace(space.Id); dbErr == nil && s.runsHere(current) {
				if err := spaceutil.MarkOldSpaceStartFailed(current); err != nil {
					logger.WithError(err).Error("failed to mark space stopped", "space_id", space.Id)
				}
			}
			return

		default:
			if err != nil {
				logger.WithError(err).Warn("couldn't start a space again after the restart, trying again", "space_id", space.Id, "space_name", space.Name, "wait", wait)
				startlog.Info(space.Id, "Couldn't start it, trying again: %s", container.UserError(err))
			}
			wait = min(2*wait, s.maxRetry)
		}

		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return
		}
	}
}

// step looks at the space's runtime and, when start is set and it is stopped,
// starts it. The space is nil when it is no longer for this server to start.
func (s *exitedStarter) step(ctx context.Context, spaceId string, start bool) (space *model.Space, state container.RuntimeState, tried bool, err error) {
	db := database.GetInstance()

	// Nothing else may start the space meanwhile.
	if transport := service.GetTransport(); start && transport != nil {
		token, lockErr := transport.LockResource(spaceId)
		if lockErr != nil {
			err = fmt.Errorf("%w: %w", errSpaceBusy, lockErr)
		} else {
			defer transport.UnlockResource(spaceId, token)
		}
	}

	// Read again each time: the user may have stopped or deleted the space.
	space, dbErr := db.GetSpace(spaceId)
	if dbErr != nil || space == nil || !s.runsHere(space) {
		return nil, state, false, nil
	}
	if err != nil {
		return space, state, false, err
	}

	// A leaf gets its templates from its origin server after it starts.
	template, err := db.GetTemplate(space.TemplateId)
	if err != nil {
		return space, state, false, fmt.Errorf("getting the space's template: %w", err)
	}
	if !startsExited(template) {
		return nil, state, false, nil
	}

	client, err := s.client(template)
	if err != nil {
		return space, state, false, err
	}
	runtime, ok := client.(container.RuntimeStarter)
	if !ok {
		// "container" is Apple's here.
		queueReconcile(space.Id)
		return nil, state, false, nil
	}

	lookCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	state, err = runtime.SpaceRuntimeState(lookCtx, space)
	if err == nil && state == container.RuntimeMissing && template.Platform == model.PlatformContainer && time.Since(s.began) < s.otherRuntime {
		err = errors.New("the container is not in the runtime detected so far")
	}
	if err != nil || state != container.RuntimeStopped || !start {
		return space, state, false, err
	}

	if err := service.CheckStartOwner(space.UserId); err != nil {
		var refused *service.StartRuleError
		if !errors.As(err, &refused) {
			return space, state, false, fmt.Errorf("getting the space's owner: %w", err)
		}
		log.WithGroup("server").Info("space was running before the restart but its owner is disabled, marking it stopped", "space_id", space.Id, "space_name", space.Name)
		if err := spaceutil.MarkOldSpaceStopped(space); err != nil {
			log.WithGroup("server").WithError(err).Error("failed to mark space stopped", "space_id", space.Id)
		}
		return nil, state, false, nil
	}

	log.WithGroup("server").Info("starting a space that was running before the restart", "space_id", space.Id, "space_name", space.Name)
	startlog.Begin(space.Id, "Starting %s again after a restart of the server", space.Name)
	startCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return space, state, true, runtime.StartSpaceRuntime(startCtx, space, template)
}

// queueReconcile hands the space to the agent monitoring, unless its agent is
// already connected.
func queueReconcile(spaceId string) {
	if agent_server.GetSession(spaceId) == nil {
		agent_server.QueueSpaceReconcile(spaceId)
	}
}
