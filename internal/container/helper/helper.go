package helper

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/agentapi/agent_server"
	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/container/apple"
	"github.com/paularlott/knot/internal/container/docker"
	"github.com/paularlott/knot/internal/container/kvm"
	"github.com/paularlott/knot/internal/container/nomad"
	"github.com/paularlott/knot/internal/container/podman"
	"github.com/paularlott/knot/internal/container/runtime"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceconn"
	"github.com/paularlott/knot/internal/spaceutil"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/startlog"

	"github.com/paularlott/knot/internal/log"
)

type Helper struct {
}

func NewContainerHelper() *Helper {
	return &Helper{}
}

func (h *Helper) createClient(platform string) (container.ContainerManager, error) {
	// Map "container" to detected runtime
	if platform == model.PlatformContainer {
		platform = runtime.DetectLocalContainerRuntime()
		if platform == "" {
			return nil, fmt.Errorf("no local container runtime detected")
		}
	}

	switch platform {
	case model.PlatformDocker:
		client := docker.NewClient()
		if client == nil {
			return nil, fmt.Errorf("failed to create docker client")
		}
		return client, nil
	case model.PlatformPodman:
		client := podman.NewClient()
		if client == nil {
			return nil, fmt.Errorf("failed to create podman client")
		}
		return client, nil
	case model.PlatformNomad:
		return nomad.NewClient()
	case model.PlatformApple:
		client := apple.NewClient()
		if client == nil {
			return nil, fmt.Errorf("failed to create apple client")
		}
		return client, nil
	case model.PlatformKvm:
		return kvm.NewClient(), nil
	default:
		return nil, fmt.Errorf("unsupported platform: %s", platform)
	}
}

// createClientFor returns the client for the runtime that runs spaces of
// template on this node (see spaceutil.ResolvePlatform).
func (h *Helper) createClientFor(template *model.Template) (container.ContainerManager, error) {
	platform := spaceutil.ResolvePlatform(template)
	if platform == "" {
		return nil, spaceutil.NoRuntimeError(template)
	}
	return h.createClient(platform)
}

// spaceMuxes has a mutex for each space, held while it is marked as starting
// and while what it left here when it moved is removed.
var spaceMuxes sync.Map

func lockSpace(id string) (unlock func()) {
	mux, _ := spaceMuxes.LoadOrStore(id, &sync.Mutex{})
	mux.(*sync.Mutex).Lock()
	return mux.(*sync.Mutex).Unlock
}

// CleanupMigratedSpaceArtifacts removes what space, as it was here, left on this
// server when it moved. A start here waits for it to end. If the space is back,
// and has something here again, nothing is removed.
func (h *Helper) CleanupMigratedSpaceArtifacts(space *model.Space, template *model.Template) error {
	if template == nil || !template.IsNodeRuntime() {
		return nil
	}

	defer lockSpace(space.Id)()
	now, err := database.GetInstance().GetSpace(space.Id)
	if err != nil {
		return err
	}
	if !now.IsDeleted && now.NodeId == space.NodeId && (now.IsPending || now.IsDeployed || now.ContainerId != "" || len(now.VolumeData) > 0) {
		return nil
	}

	containerClient, err := h.createClientFor(template)
	if err != nil {
		log.WithError(err).Error("CleanupMigratedSpaceArtifacts: failed to create container client")
		return err
	}

	own, err := service.OwnVolumes(space)
	if err != nil {
		return err
	}
	had := maps.Clone(own.VolumeData)
	err = containerClient.CleanupSpaceArtifacts(own)
	for key := range had { // when tried again, what is done with isn't
		if _, left := own.VolumeData[key]; !left {
			delete(space.VolumeData, key)
		}
	}
	return err
}

func (h *Helper) ListRunningSpaceRuntimeRefs(template *model.Template, spaces []*model.Space) (map[string]bool, error) {
	return spaceutil.ListRunningRuntimeRefs(template, spaces)
}

func (h *Helper) CreateVolume(volume *model.Volume) error {
	db := database.GetInstance()
	cfg := config.GetServerConfig()

	variables, err := db.GetTemplateVars()
	if err != nil {
		return err
	}

	vars := model.FilterVars(variables)

	// Mark volume as started
	volume.Zone = cfg.Zone
	volume.Active = true

	containerClient, err := h.createClient(volume.Platform)
	if err != nil {
		log.WithError(err).Error("CreateVolume: failed to create container client")
		return err
	}

	// Create volumes
	err = containerClient.CreateVolume(volume, vars)
	if err != nil {
		return err
	}

	return nil
}

func (h *Helper) DeleteVolume(volume *model.Volume) error {
	db := database.GetInstance()

	variables, err := db.GetTemplateVars()
	if err != nil {
		return err
	}

	vars := model.FilterVars(variables)

	// Record the volume as not deployed
	volume.Zone = ""
	volume.Active = false

	containerClient, err := h.createClient(volume.Platform)
	if err != nil {
		log.WithError(err).Error("DeleteVolume: failed to create container client")
		return err
	}

	// Delete the volume
	err = containerClient.DeleteVolume(volume, vars)
	if err != nil && !strings.Contains(err.Error(), "volume not found") {
		return err
	}

	return nil
}

func (h *Helper) StartSpace(space *model.Space, template *model.Template, user *model.User) error {
	return h.startSpace(space, template, user, nil)
}

// startSpace is StartSpace with the start, if it has been begun already.
func (h *Helper) startSpace(space *model.Space, template *model.Template, user *model.User, start *container.Start) error {
	// A restrictions block the space can't run with refuses the start,
	// rather than running it as an ordinary space or failing in the
	// platform. So does an owner who is disabled, and a bridged KVM space
	// with no IP: the address is baked into the VM's cloud-init network
	// configuration. Blank IPs are creatable (stacks, pools) and startable
	// only after being set via edit. NAT spaces DHCP and need no IP.
	if err := service.CheckStart(space, template, user); err != nil {
		startlog.Begin(space.Id, "Starting %s", space.Name)
		startlog.Error(space.Id, "Couldn't start the space: %v", err)
		clearPendingAfterRefusal(space)
		if start != nil {
			start.End()
		}
		return err
	}
	if start == nil {
		start = container.BeginStart(space.Id)
	}

	db := database.GetInstance()

	// Mark the space as pending and save it, which also ends what is said of
	// the start before. Its restrictions stay: they hold across restarts until
	// lifted from outside the space.
	unlock := lockSpace(space.Id)
	space.IsPending = true
	space.StartFailed = false
	space.UpdatedAt = hlc.Now()
	err := db.SaveSpace(space, []string{"IsPending", "StartFailed", "UpdatedAt"})
	unlock()
	if err != nil {
		start.End()
		log.WithError(err).Error("StartSpace")
		return err
	}

	if transport := service.GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)
	startlog.Begin(space.Id, "Starting %s", space.Name)

	// Revert the pending status if the deploy fails
	var deployFailed = true
	defer func() {
		// Otherwise the runtime ends it. Nomad goes on by itself.
		if deployFailed || !template.IsNodeRuntime() {
			defer start.End()
		}
		if deployFailed {
			// If the deploy failed then revert the space to not pending
			space.IsPending = false
			space.StartFailed = service.StartUnderWay(space.Id)
			space.UpdatedAt = hlc.Now()
			db.SaveSpace(space, []string{"IsPending", "StartFailed", "UpdatedAt"})
			if transport := service.GetTransport(); transport != nil {
				transport.GossipSpace(space)
			}
			sse.PublishSpaceChanged(space.Id, space.UserId)
		}
	}()

	// Get the variables
	variables, err := db.GetTemplateVars()
	if err != nil {
		log.WithError(err).Error("StartSpace")
		return err
	}

	vars := model.FilterVars(variables)

	containerClient, err := h.createClientFor(template)
	if err != nil {
		log.WithError(err).Error("StartSpace: failed to create container client")
		startlog.Error(space.Id, "Couldn't connect to the %s runtime: %v", template.Platform, err)
		return err
	}

	// Create volumes
	startlog.Info(space.Id, "Preparing volumes")
	err = containerClient.CreateSpaceVolumes(user, template, space, vars)
	if err != nil {
		log.WithError(err).Error("StartSpace")
		startlog.Error(space.Id, "Couldn't prepare the volumes: %v", err)
		return err
	}

	// Start the job
	startlog.Info(space.Id, "Deploying the space")
	err = containerClient.CreateSpaceJob(user, template, space, vars)
	if err != nil {
		log.WithError(err).Error("StartSpace")
		startlog.Error(space.Id, "Couldn't deploy the space: %v", err)
		return err
	}

	// Don't revert the space on success
	deployFailed = false

	// Execute startup script if defined (non-blocking)
	go func() {
		// Execute system startup script (no timeout — runs in the background)
		if err := executeSpaceScript(space, template, user, template.StartupScriptId, true, 0); err != nil {
			log.WithError(err).Warn("system startup script failed", "space_id", space.Id)
		}
		// Execute user startup script from space definition
		if !ownerMayRunStartupScript(space, user) {
			log.Warn("startup script skipped: the space's owner may not run it", "script_id", space.StartupScriptId, "space_id", space.Id)
		} else if space.StartupScriptId != "" {
			if err := executeSpaceScript(space, template, user, space.StartupScriptId, true, 0); err != nil {
				log.WithError(err).Warn("user startup script failed", "space_id", space.Id)
			}
		}
	}()

	return nil
}

// clearPendingAfterRefusal clears a space's pending flag when StartSpace
// refuses it before deploying anything: a caller that marked it pending
// for this start (a restart, whose stop has finished) would otherwise leave
// it pending with nothing happening.
func clearPendingAfterRefusal(space *model.Space) {
	if !space.IsPending {
		return
	}
	space.IsPending = false
	space.UpdatedAt = hlc.Now()
	if err := database.GetInstance().SaveSpace(space, []string{"IsPending", "UpdatedAt"}); err != nil {
		log.WithError(err).Error("StartSpace: clearing pending after a refused start", "space_id", space.Id)
	}
	if transport := service.GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)
}

// afterStart leaves a stop or restart of a space that is being started here to
// when that has ended: act then gets the space as it is by then. A start that is
// still fetching its image is given up. It reports false if there is no start to
// wait for, with space brought up to date if it was read during one.
func afterStart(space *model.Space, restart bool, act func(space *model.Space, next *container.Start, gaveUp bool) error) bool {
	if space.IsDeployed && !space.IsPending {
		container.WaitStart(space.Id)
	}
	own := *space
	current := func(space *model.Space) {
		if now, err := database.GetInstance().GetSpace(space.Id); err == nil {
			*space = *now
		}
	}
	if container.AfterStart(space.Id, restart, func(next *container.Start, gaveUp bool) {
		current(&own)
		if err := act(&own, next, gaveUp); err != nil {
			log.WithError(err).Error("failed to stop or restart a space that was starting", "space_id", own.Id, "restart", restart)
		}
	}) {
		return true
	}
	if space.IsPending && !space.IsDeployed {
		current(space)
	}
	return false
}

func (h *Helper) StopSpace(space *model.Space) error {
	if afterStart(space, false, func(space *model.Space, _ *container.Start, gaveUp bool) error {
		if gaveUp { // there is nothing to stop
			return spaceutil.MarkSpaceStopped(space)
		}
		return h.stopSpace(space)
	}) {
		return nil
	}
	return h.stopSpace(space)
}

func (h *Helper) stopSpace(space *model.Space) error {
	db := database.GetInstance()

	// Get the template
	template, err := db.GetTemplate(space.TemplateId)
	if err != nil {
		log.WithError(err).Error("StopSpace: failed to get template")
		return err
	}

	// Get the user
	user, err := db.GetUser(space.UserId)
	if err != nil {
		log.WithError(err).Error("StopSpace: failed to get user")
		return err
	}

	containerClient, err := h.createClientFor(template)
	if err != nil {
		log.WithError(err).Error("StopSpace: failed to create container client")
		return err
	}

	// Mark the space as pending and save it
	space.IsPending = true
	space.StartFailed = false
	space.UpdatedAt = hlc.Now()
	if err = db.SaveSpace(space, []string{"IsPending", "StartFailed", "UpdatedAt"}); err != nil {
		log.WithError(err).Error("StopSpace: failed to save space")
		return err
	}
	if transport := service.GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)

	// Run the shutdown script (bounded by ShutdownScriptTimeout so a hung agent
	// script can't block the stop) while the agent is still alive, then tear down
	// the job.
	if err := executeSpaceScript(space, template, user, template.ShutdownScriptId, false, ShutdownScriptTimeout); err != nil {
		log.WithError(err).Warn("system shutdown script failed", "space_id", space.Id)
	}
	flushSpaceSyncs(space)

	if err := containerClient.DeleteSpaceJob(space, nil); err != nil {
		space.IsPending = false
		space.UpdatedAt = hlc.Now()
		db.SaveSpace(space, []string{"IsPending", "StartFailed", "UpdatedAt"})
		if transport := service.GetTransport(); transport != nil {
			transport.GossipSpace(space)
		}
		sse.PublishSpaceChanged(space.Id, space.UserId)

		log.WithError(err).Error("StopSpace: failed to delete space")
		return err
	}

	return nil
}

func (h *Helper) RestartSpace(space *model.Space) error {
	db := database.GetInstance()

	// Get the template
	template, err := db.GetTemplate(space.TemplateId)
	if err != nil {
		log.WithError(err).Error("RestartSpace: failed to get template")
		return err
	}

	// Get the user from the space
	user, err := db.GetUser(space.UserId)
	if err != nil {
		log.WithError(err).Error("RestartSpace: failed to get user")
		return err
	}

	// A start StartSpace would refuse refuses the restart before anything
	// is stopped, rather than leaving the space stopped.
	if err := service.CheckStart(space, template, user); err != nil {
		startlog.Begin(space.Id, "Restarting %s", space.Name)
		startlog.Error(space.Id, "Couldn't restart the space: %v", err)
		return err
	}

	if afterStart(space, true, func(space *model.Space, next *container.Start, gaveUp bool) error {
		if gaveUp {
			return h.startSpace(space, template, user, next)
		}
		return h.restartSpace(space, template, user)
	}) {
		return nil
	}
	return h.restartSpace(space, template, user)
}

func (h *Helper) restartSpace(space *model.Space, template *model.Template, user *model.User) error {
	db := database.GetInstance()

	containerClient, err := h.createClientFor(template)
	if err != nil {
		log.WithError(err).Error("RestartSpace: failed to create container client")
		return err
	}

	// Mark the space as pending and save it
	space.IsPending = true
	space.StartFailed = false
	space.UpdatedAt = hlc.Now()
	if err = db.SaveSpace(space, []string{"IsPending", "StartFailed", "UpdatedAt"}); err != nil {
		log.WithError(err).Error("RestartSpace: failed to save space")
		return err
	}
	if transport := service.GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)

	// Run the shutdown script (bounded by ShutdownScriptTimeout) while the agent
	// is still alive, then tear down the job; DeleteSpaceJob's callback starts the
	// container again.
	if err := executeSpaceScript(space, template, user, template.ShutdownScriptId, false, ShutdownScriptTimeout); err != nil {
		log.WithError(err).Warn("system shutdown script failed", "space_id", space.Id)
	}
	flushSpaceSyncs(space)

	if err := containerClient.DeleteSpaceJob(space, func() {
		// Start the container again. Nothing waits on this, so a
		// failure is logged; StartSpace leaves the space not pending
		// whether it refused or failed.
		if err := h.StartSpace(space, template, user); err != nil {
			log.WithError(err).Warn("RestartSpace: the space was stopped but could not be started again", "space_id", space.Id, "space_name", space.Name)
		}
	}); err != nil {
		space.IsPending = false
		space.UpdatedAt = hlc.Now()
		db.SaveSpace(space, []string{"IsPending", "StartFailed", "UpdatedAt"})
		if transport := service.GetTransport(); transport != nil {
			transport.GossipSpace(space)
		}
		sse.PublishSpaceChanged(space.Id, space.UserId)

		log.WithError(err).Error("RestartSpace: failed to delete space")
		return err
	}

	return nil
}

func (h *Helper) DeleteSpace(space *model.Space) {
	go func() {
		logger := log.WithGroup("server")
		logger.Info("deleting space", "space_id", space.Id)

		db := database.GetInstance()

		template, err := db.GetTemplate(space.TemplateId)
		if err != nil {
			logger.WithError(err).Error("load template")

			space.IsDeleting = false
			space.UpdatedAt = hlc.Now()
			db.SaveSpace(space, []string{"IsDeleting", "UpdatedAt"})
			if transport := service.GetTransport(); transport != nil {
				transport.GossipSpace(space)
			}
			sse.PublishSpaceChanged(space.Id, space.UserId)
			return
		}

		// If not a manual space then we have to do additional checks and clean up.
		// What is on another server, asked of this one only when that is
		// offline or gone, can't be removed here, where the same names are
		// something else's: that server does it if it is back.
		elsewhere, _ := service.ShouldForwardToNode(space.NodeId)
		if !template.IsManual() && !elsewhere {
			containerClient, err := h.createClientFor(template)
			if err != nil {
				logger.WithError(err).Error("failed to create container client")

				space.IsDeleting = false
				space.UpdatedAt = hlc.Now()
				db.SaveSpace(space, []string{"IsDeleting", "UpdatedAt"})
				if transport := service.GetTransport(); transport != nil {
					transport.GossipSpace(space)
				}
				sse.PublishSpaceChanged(space.Id, space.UserId)
				return
			}

			// Its owner may be deleted while it starts
			if underWay, gaveUp := container.GiveUpStart(space.Id); underWay {
				if now, err := db.GetSpace(space.Id); err == nil {
					space.IsPending, space.IsDeployed = now.IsPending && !gaveUp, now.IsDeployed
					space.ContainerId, space.NomadNamespace = now.ContainerId, now.NomadNamespace
					db.SaveSpace(space, []string{"IsPending"})
				}
			}

			// If the space is deployed, stop the job. So may Nomad have one to
			// run for a space that is starting, whose owner was deleted.
			if space.IsDeployed || space.IsPending && !template.IsNodeRuntime() && space.ContainerId != "" {
				// Get user for script execution
				user, err := db.GetUser(space.UserId)
				if err != nil {
					logger.WithError(err).Warn("failed to get user for shutdown scripts")
				} else {
					// Execute shutdown script (bounded by ShutdownScriptTimeout)
					if err := executeSpaceScript(space, template, user, template.ShutdownScriptId, false, ShutdownScriptTimeout); err != nil {
						logger.WithError(err).Warn("system shutdown script failed", "space_id", space.Id)
					}
				}
				flushSpaceSyncs(space)

				if template.IsNodeRuntime() {
					// Stopped before going on: the runtime doesn't remove
					// volumes that are in use.
					if err = containerClient.StopSpaceRuntime(space); err == nil {
						oldSpace := *space
						space.IsPending = false
						space.IsDeployed = false
						space.UpdatedAt = hlc.Now()
						db.SaveSpace(space, []string{"IsPending", "IsDeployed", "UpdatedAt"})
						service.CheckSpaceLifecycleEvents(&oldSpace, space)
					}
				} else {
					err = containerClient.DeleteSpaceJob(space, nil)
				}
				if err != nil {
					logger.WithError(err).Error("delete space job")
					space.IsDeleting = false
					space.UpdatedAt = hlc.Now()
					db.SaveSpace(space, []string{"IsDeleting", "UpdatedAt"})
					if transport := service.GetTransport(); transport != nil {
						transport.GossipSpace(space)
					}
					sse.PublishSpaceChanged(space.Id, space.UserId)
					return
				}
			}

			// Delete volumes. If this fails, clear IsDeleting so the user
			// can retry — orphaning volumes in Nomad is worse than leaving
			// the space around for another attempt.
			err = containerClient.DeleteSpaceVolumes(space)
			if err != nil {
				logger.WithError(err).Error("delete space volumes")
				space.IsDeleting = false
				space.UpdatedAt = hlc.Now()
				db.SaveSpace(space, []string{"IsDeleting", "UpdatedAt"})
				if transport := service.GetTransport(); transport != nil {
					transport.GossipSpace(space)
				}
				sse.PublishSpaceChanged(space.Id, space.UserId)
				return
			}
		}

		// Delete the space
		oldSpace := *space
		space.IsDeleted = true
		space.Name = space.Id
		space.DependsOn = []string{}
		space.UpdatedAt = hlc.Now()
		err = db.SaveSpace(space, []string{"IsDeleted", "UpdatedAt", "Name", "DependsOn"})
		if err != nil {
			logger.WithError(err).Error("delete space")
			return
		}

		service.CheckSpaceLifecycleEvents(&oldSpace, space)

		if err := service.GetSpaceService().RemoveDependencyReferences(space.Id, space.UserId); err != nil {
			logger.WithError(err).Error("delete space dependencies")
			return
		}

		if transport := service.GetTransport(); transport != nil {
			transport.GossipSpace(space)
		}
		spaceconn.SpaceChanged(space.Id)
		sse.PublishSpaceDeleted(space.Id, space.UserId)

		// Delete the agent state if present
		agent_server.RemoveSession(space.Id)

		logger.Info("deleted space", "space_id", space.Id)
	}()
}

// Clean up spaces in broken states during boot.
// Runs before joining the cluster so only stops orphaned runtimes and
// handles definitive state transitions (IsDeleting, IsPending).
// Does NOT start stopped spaces: StartExitedSpaces does, after the sync.
func (h *Helper) CleanupOnBoot() {
	logger := log.WithGroup("server")
	logger.Info("cleaning spaces...")

	db := database.GetInstance()
	cfg := config.GetServerConfig()

	var localNodeId string
	if nodeIdCfg, err := db.GetCfgValue("node_id"); err == nil && nodeIdCfg != nil {
		localNodeId = nodeIdCfg.Value
	}

	spaces, err := db.GetSpaces()
	if err != nil {
		logger.WithError(err).Fatal("failed to get spaces")
		return
	}

	templateCache := make(map[string]*model.Template)
	runtimeRefCache := make(map[string]map[string]bool)

	for _, space := range spaces {
		if space.IsDeleted || space.Zone != cfg.Zone {
			continue
		}
		// What is on another server is that one's to clean up
		if space.NodeId != "" && space.NodeId != localNodeId {
			continue
		}

		template, ok := templateCache[space.TemplateId]
		if !ok {
			template, err = db.GetTemplate(space.TemplateId)
			if err != nil {
				logger.WithError(err).Error("failed to get template from space")
				continue
			}
			templateCache[space.TemplateId] = template
		}

		if space.IsDeleting {
			logger.Info("found space pending delete, restarting delete...", "space_name", space.Name)
			h.DeleteSpace(space)
			continue
		}

		if template.IsManual() {
			continue
		}

		if template.IsNodeRuntime() {
			resolved := spaceutil.ResolvePlatform(template)
			if resolved == "" {
				continue
			}
			available := runtime.DetectAllAvailableRuntimesWithKVM()
			found := false
			for _, rt := range available {
				if rt == resolved {
					found = true
					break
				}
			}
			if !found {
				if space.IsDeployed && !space.IsPending && startsExited(template) {
					service.SetSpaceHealth(space.Id, false, 0)
				}
				continue
			}
		}

		containerClient, err := h.createClientFor(template)
		if err != nil {
			logger.WithError(err).Error("failed to create container client for boot cleanup", "space_name", space.Name)
			continue
		}

		runtimeKey := spaceutil.ResolvePlatform(template)
		if template.Platform == model.PlatformNomad {
			runtimeKey = template.Platform + ":" + spaceutil.NormalizeNomadNamespace(space.NomadNamespace)
		}

		refs, ok := runtimeRefCache[runtimeKey]
		if !ok {
			refs, err = h.ListRunningSpaceRuntimeRefs(template, []*model.Space{space})
			if err != nil {
				logger.WithError(err).Error("failed to list running runtimes for boot cleanup", "space_name", space.Name)
				continue
			}
			runtimeRefCache[runtimeKey] = refs
		}

		running := spaceutil.RuntimeRefRunning(space, template, refs)

		// Nomad goes on with its jobs by itself: WatchPendingJobs sees to them
		if space.IsPending && !space.IsDeployed && !template.IsNodeRuntime() {
			continue
		}

		// The start ended with the server that was making it
		if space.IsPending && !space.IsDeployed {
			logger.Info("found space pending start, marking it as failed to start...", "space_name", space.Name)
			if err := finishPendingStart(containerClient, space, running); err != nil {
				logger.WithError(err).Error("failed to stop space pending start", "space_name", space.Name)
			}
			continue
		}

		if running && !space.IsDeployed {
			logger.Info("found orphaned runtime for stopped space, stopping runtime...", "space_name", space.Name)
			if err := containerClient.StopSpaceRuntime(space); err != nil {
				logger.WithError(err).Error("failed to stop orphaned runtime for space", "space_name", space.Name)
			}
			continue
		}

		if space.IsPending && space.IsDeployed && template.IsNodeRuntime() {
			logger.Info("found space pending stop, stopping...", "space_name", space.Name)
			if err := finishPendingStop(containerClient, space, running); err != nil {
				logger.WithError(err).Error("failed to stop space pending stop", "space_name", space.Name)
			}
			continue
		}

		if space.IsPending && space.IsDeployed && running {
			logger.Info("found space  pending stop with live runtime, stopping...", "space_name", space.Name)
			h.StopSpace(space)
			continue
		}

		if space.IsDeployed && !space.IsPending && !running && startsExited(template) {
			// StartExitedSpaces queues the reconcile once it has dealt with the
			// space: a reconcile may recreate the runtime, which would lose
			// what was written in it.
			service.SetSpaceHealth(space.Id, false, 0)
			continue
		}

		if space.IsDeployed && !space.IsPending {
			logger.Info("queuing reconcile for deployed space", "space_name", space.Name)
			agent_server.QueueSpaceReconcile(space.Id)
		}
	}

	logger.Info("finished cleaning spaces...")
}

// jobMadeWithin is how long a server may take from a start to its Nomad job.
var jobMadeWithin = 5 * time.Minute

// WatchPendingJobs watches the Nomad jobs of the spaces that are starting or
// stopping, as the server that did may be this one before it was restarted.
// More than one server may watch the same job. Call it once the space records
// are as up to date with the cluster as they can be.
func (h *Helper) WatchPendingJobs() {
	logger := log.WithGroup("server")
	db := database.GetInstance()
	spaces, err := db.GetSpaces()
	if err != nil {
		logger.WithError(err).Error("failed to get the spaces with a Nomad job to watch")
		return
	}
	for _, space := range spaces {
		if space.IsDeleted || space.IsDeleting || !space.IsPending || space.Zone != config.GetServerConfig().Zone {
			continue
		}
		template, err := db.GetTemplate(space.TemplateId)
		if err != nil || template.Platform != model.PlatformNomad {
			continue
		}
		client, err := h.createClientFor(template)
		if err != nil {
			logger.WithError(err).Error("failed to create container client to watch a job", "space_name", space.Name)
			continue
		}
		if nomad, ok := client.(nomadJobs); ok {
			go watchPendingJob(nomad, space.Id)
		}
	}
}

// nomadJobs is what watchPendingJob needs of the Nomad client.
type nomadJobs interface {
	ReadJob(ctx context.Context, jobId string, namespace string) (int, map[string]interface{}, error)
	MonitorJobState(space *model.Space, onDone func())
}

// watchPendingJob watches the job of a pending space. If it is starting and has
// no job, or an ended one that may be of the start before, another server may be
// about to make it, so that says nothing until jobMadeWithin has passed.
func watchPendingJob(client nomadJobs, spaceId string) {
	for {
		space, err := database.GetInstance().GetSpace(spaceId)
		if err != nil || space.IsDeleted || !space.IsPending {
			return
		}
		if space.IsDeployed {
			client.MonitorJobState(space, nil)
			return
		}
		overdue := time.Since(space.UpdatedAt.Time()) > jobMadeWithin
		if space.ContainerId != "" {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			code, job, _ := client.ReadJob(ctx, space.ContainerId, space.NomadNamespace)
			cancel()
			if overdue || code == 200 && job["Status"] != "dead" {
				client.MonitorJobState(space, nil)
				return
			}
		} else if overdue {
			if err := spaceutil.MarkOldSpaceStartFailed(space); err != nil {
				log.WithError(err).Error("failed to mark a space as failed to start", "space_name", space.Name)
			}
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// finishPendingStop stops a space that this server was stopping when it went
// down. The space may have been moved to another server since, which what is
// recorded here must not beat.
func finishPendingStop(client container.ContainerManager, space *model.Space, running bool) error {
	if running {
		if err := client.StopSpaceRuntime(space); err != nil {
			return err
		}
	}
	return spaceutil.MarkOldSpaceStopped(space)
}

// finishPendingStart is finishPendingStop for a space that this server was
// starting: what runs of it isn't recorded, so it is stopped.
func finishPendingStart(client container.ContainerManager, space *model.Space, running bool) error {
	if running {
		if err := client.StopSpaceRuntime(space); err != nil {
			return err
		}
	}
	return spaceutil.MarkOldSpaceStartFailed(space)
}

// ShutdownScriptTimeout bounds how long StopSpace/RestartSpace wait for a
// space's shutdown script to finish before proceeding with teardown, so a hung
// agent script cannot block the stop indefinitely. Startup scripts pass a zero
// timeout (they run in the background and may take as long as they need).
var ShutdownScriptTimeout = 60 * time.Second

// ownerMayRunStartupScript reports whether the owner of a space may still run
// its startup script: they may have lost the permission, or the script may
// have been restricted, since it was set.
func ownerMayRunStartupScript(space *model.Space, user *model.User) bool {
	if space.StartupScriptId == "" {
		return true
	}
	if user.Id != space.UserId {
		owner, err := database.GetInstance().GetUser(space.UserId)
		if err != nil || owner == nil {
			return false
		}
		user = owner
	}
	return service.CanUserUseScriptId(user, space.StartupScriptId)
}

func executeSpaceScript(space *model.Space, template *model.Template, user *model.User, scriptId string, waitForAgent bool, timeout time.Duration) error {
	if scriptId == "" || template.IsManual() {
		return nil
	}

	db := database.GetInstance()
	script, err := db.GetScript(scriptId)
	if err != nil {
		log.WithError(err).Error("failed to get script", "script_id", scriptId, "space_id", space.Id)
		return err
	}

	if script == nil || script.IsDeleted || !script.Active {
		log.Debug("script not found or inactive", "script_id", scriptId, "space_id", space.Id)
		return nil
	}

	return executeScript(space, script, waitForAgent, timeout)
}

// executeScript sends a script to the space's agent and waits for the result.
// A timeout of 0 means wait indefinitely; a positive timeout returns an error
// if the agent does not respond in time (the agent goroutine's response is
// absorbed by the buffered response channel, so no goroutine leaks).
func executeScript(space *model.Space, script *model.Script, waitForAgent bool, timeout time.Duration) error {
	var session *agent_server.Session
	if waitForAgent {
		for i := 0; i < 60; i++ {
			session = agent_server.GetSession(space.Id)
			if session != nil {
				break
			}
			time.Sleep(5 * time.Second)
		}
	} else {
		session = agent_server.GetSession(space.Id)
	}

	if session == nil {
		log.Warn("agent not connected, skipping script", "space_id", space.Id)
		return nil
	}

	log.Trace("executing script", "script_id", script.Id, "space_id", space.Id)

	// Startup and system scripts run without timeout
	execMsg := &msg.ExecuteScriptMessage{
		Content:      script.Content,
		Arguments:    []string{},
		IsSystemCall: true,
	}

	respChan, err := session.SendExecuteScript(execMsg)
	if err != nil {
		log.WithError(err).Error("failed to send script to agent", "script_id", script.Id, "space_id", space.Id)
		return err
	}

	var resp *msg.ExecuteScriptResponse
	if timeout > 0 {
		select {
		case resp = <-respChan:
		case <-time.After(timeout):
			log.Warn("script execution timed out", "script_id", script.Id, "space_id", space.Id, "timeout", timeout)
			return fmt.Errorf("script execution timed out after %s", timeout)
		}
	} else {
		resp = <-respChan
	}

	if !resp.Success {
		err := fmt.Errorf("%s", resp.Error)
		log.WithError(err).Error("script execution failed", "script_id", script.Id, "space_id", space.Id)
		return err
	}

	log.Trace("script completed", "script_id", script.Id, "space_id", space.Id)
	return nil
}

// flushSpaceSyncs has the space's agent send the local changes its sync
// projects have not sent yet, before the space stops: a space is stopped
// with a moment's grace, too short for them, and its agent is not told.
// It waits up to the agent's reply timeout.
func flushSpaceSyncs(space *model.Space) {
	session := agent_server.GetSession(space.Id)
	if session == nil {
		return
	}
	if err := session.SendSyncFlush(syncFlushWait); err != nil {
		log.WithError(err).Warn("the space's sync projects may not have sent every local change before it stopped", "space_id", space.Id)
	}
}

// syncFlushWait is how long a space stopping waits for its agent's sync
// projects to send their local changes; the agent gives them a little less.
const syncFlushWait = 30 * time.Second
