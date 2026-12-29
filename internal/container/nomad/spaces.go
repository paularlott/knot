package nomad

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/startlog"
)

// jobMonitorTimeout is how long Nomad may take to run a job before it is given
// up. A job that must be watched for longer is looked at every jobSlowPoll.
var (
	jobMonitorTimeout = 30 * time.Minute
	jobSlowPoll       = 30 * time.Second
)

// volumeDeleteJobWaitTimeout is the maximum time to wait for a Nomad job to
// reach a terminal state before attempting volume deletion. Nomad will not
// release volume claims until all allocations have terminated.
const volumeDeleteJobWaitTimeout = 5 * time.Minute

func (client *NomadClient) CreateSpaceVolumes(user *model.User, template *model.Template, space *model.Space, variables map[string]interface{}) error {
	volumes, err := template.GetVolumes(space, user, variables)
	if err != nil {
		return err
	}
	storage, err := model.LoadManagedPathsFromYaml(template.Volumes, template, space, user, variables)
	if err != nil {
		return err
	}

	if len(volumes.Volumes) == 0 && len(storage.Paths) == 0 && len(space.VolumeData) == 0 {
		client.logger.Debug("no volumes to create")
		return nil
	}

	// Store initial volume data to detect changes
	initialVolumeData := make(map[string]model.SpaceVolume)
	for k, v := range space.VolumeData {
		initialVolumeData[k] = v
	}

	defer func() {
		// Only save and publish if volumes actually changed
		volumesChanged := false
		if len(initialVolumeData) != len(space.VolumeData) {
			volumesChanged = true
		} else {
			for k, v := range space.VolumeData {
				if initialV, ok := initialVolumeData[k]; !ok || v != initialV {
					volumesChanged = true
					break
				}
			}
		}

		if volumesChanged {
			if err := service.SaveSpaceVolumes(space); err != nil {
				client.logger.WithError(err).Error("saving the volumes of space", "space_id", space.Id)
			}
			if transport := service.GetTransport(); transport != nil {
				transport.GossipSpace(space)
			}
			sse.PublishSpaceChanged(space.Id, space.UserId)
		}
	}()

	if err := service.RecoverSpaceVolumes(space, template, user, variables); err != nil {
		return err
	}

	client.logger.Debug("checking for required volumes")

	// Find the volumes that are defined but not yet created in the space and create them
	wanted := make(map[string]bool)
	for i := range volumes.Volumes {
		if volumes.Volumes[i].Id == "" {
			volumes.Volumes[i].Id = volumes.Volumes[i].Name
		}
		wanted[volumes.Volumes[i].Id] = true
	}
	for _, volume := range volumes.Volumes {
		// Nomad finds a CSI volume by its ID, a host volume by its name
		realName := volume.Id
		if volume.Type == "host" {
			realName = volume.Name
		}
		if _, ok := space.VolumeData[volume.Id]; !ok {
			container.AdoptVolume(space, volume.Id, model.SpaceVolume{Id: realName, Namespace: volume.Namespace, Type: volume.Type}, wanted)
		}

		// Check if the volume is already created for the space
		if data, ok := space.VolumeData[volume.Id]; !ok || data.Namespace != volume.Namespace {
			// Existing volume then destroy it as in wrong namespace, unless
			// another space has it too
			mine := false
			if ok {
				if mine, _, err = service.ClaimVolume(space, volume.Id, nil); err != nil {
					return err
				}
			}
			if mine {
				data.Id = data.RealName(volume.Id)
				client.logger.Debug("deleting volume  due to wrong namespace", "volume_id", volume.Id)
				if volume.Type == "host" {
					id, lookupErr := client.GetIdHostVolume(data.Id, data.Namespace)
					if lookupErr != nil {
						client.logger.WithError(lookupErr).Warn("failed to find volume for namespace cleanup", "volume_id", volume.Id)
					} else if delErr := client.DeleteHostVolume(id, data.Namespace); delErr != nil {
						client.logger.WithError(delErr).Warn("failed to delete volume for namespace cleanup", "volume_id", volume.Id)
					}
				} else {
					if delErr := client.DeleteCSIVolume(data.Id, data.Namespace); delErr != nil {
						client.logger.WithError(delErr).Warn("failed to delete volume for namespace cleanup", "volume_id", volume.Id)
					}
				}
				delete(space.VolumeData, volume.Id)
			}

			// Create the volume, called something else if a renamed space has
			// kept the one of that name
			key := volume.Id
			name, err := container.NewVolumeName(space, key, realName)
			if err != nil {
				return err
			}
			if name != realName {
				if volume.Type == "host" || volume.Name == realName {
					volume.Name = name
				} else {
					volume.Name += "-" + space.Id
				}
				volume.Id = name
			}
			switch volume.Type {
			case "csi":
				err = client.CreateCSIVolume(&volume)
			case "host":
				_, err = client.CreateHostVolume(&volume)
			default:
				err = fmt.Errorf("unsupported volume type: %s", volume.Type)
			}
			if err != nil {
				return err
			}

			// Remember the volume
			space.VolumeData[key] = model.SpaceVolume{
				Id:        name,
				Namespace: volume.Namespace,
				Type:      volume.Type,
			}
		}
	}

	requiredPaths := make(map[string]bool)
	for _, path := range storage.Paths {
		requiredPaths[path] = true
	}
	for _, path := range storage.Paths {
		client.logger.Debug("checking path", "path", path)
		if err := container.EnsureManagedPath(space, path, requiredPaths); err != nil {
			return err
		}
	}

	// Find the volumes deployed in the space but no longer in the template definition and remove them
	var cleanupErr error
	stays := func(key string) bool {
		if space.VolumeData[key].Type == container.ManagedPathType {
			return requiredPaths[key] || model.IsKept(key)
		}
		_, ok := wanted[key]
		return ok || model.IsKept(key)
	}
	for key, volume := range space.VolumeData {
		if stays(key) {
			continue
		}
		mine, inside, err := service.ClaimVolume(space, key, stays)
		if err != nil {
			client.logger.WithError(err).Error("checking for other users of volume", "name", key)
			if cleanupErr == nil {
				cleanupErr = err
			}
			continue
		}
		if !mine {
			continue
		}
		volume.Id = volume.RealName(key)
		if volume.Type == container.ManagedPathType {
			client.logger.Debug("deleting path", "path", key)
			if err := container.DeleteManagedPath(volume.Id, nil, inside...); err != nil {
				client.logger.WithError(err).Error("deleting managed path", "path", key)
				if cleanupErr == nil {
					cleanupErr = err
				}
				continue
			}
			delete(space.VolumeData, key)
			continue
		}

		// Check if the volume is defined in the template
		if !wanted[key] {
			var delErr error
			if volume.Type == "host" {
				id, lookupErr := client.GetIdHostVolume(volume.Id, volume.Namespace)
				if lookupErr != nil {
					if strings.Contains(lookupErr.Error(), "not found") {
						client.logger.Debug("host volume already gone", "volume_id", volume.Id)
						delete(space.VolumeData, key)
						continue
					}
					delErr = lookupErr
				} else {
					delErr = client.DeleteHostVolume(id, volume.Namespace)
				}
			} else {
				delErr = client.DeleteCSIVolume(volume.Id, volume.Namespace)
			}

			if delErr != nil {
				client.logger.WithError(delErr).Error("deleting volume", "volume_id", volume.Id)
				if cleanupErr == nil {
					cleanupErr = delErr
				}
				continue
			}

			delete(space.VolumeData, key)
		}
	}

	client.logger.Debug("volumes checked")

	return cleanupErr
}

// waitForJobStopped polls the Nomad job until it reaches a terminal state
// (dead or not found) or the timeout expires. Nomad does not release volume
// claims until all allocations have terminated, so callers must wait before
// attempting volume deletion.
func (client *NomadClient) waitForJobStopped(jobId, namespace string) {
	client.logger.Debug("waiting for job to stop before volume deletion", "job_id", jobId)

	ctx, cancel := context.WithTimeout(context.Background(), volumeDeleteJobWaitTimeout)
	defer cancel()

	for {
		select {
		case <-ctx.Done():
			client.logger.Warn("timed out waiting for job to stop before volume deletion", "job_id", jobId)
			return
		default:
		}

		code, data, err := client.ReadJob(ctx, jobId, namespace)
		if code == 404 || (err == nil && data["Status"] == "dead") {
			client.logger.Debug("job stopped, proceeding with volume deletion", "job_id", jobId)
			return
		}
		if err != nil {
			client.logger.WithError(err).Warn("error checking job status before volume deletion", "job_id", jobId)
		}

		time.Sleep(500 * time.Millisecond)
	}
}

func (client *NomadClient) DeleteSpaceVolumes(space *model.Space) error {
	client.logger.Debug("deleting volumes")

	if len(space.VolumeData) == 0 {
		client.logger.Debug("no volumes to delete")
		return nil
	}

	// Wait for the Nomad job to reach a terminal state before deleting volumes.
	// Nomad holds volume claims open until allocations terminate, so deleting
	// while the job is still shutting down will fail.
	if space.ContainerId != "" {
		client.waitForJobStopped(space.ContainerId, space.NomadNamespace)
	}

	defer func() {
		if err := service.SaveSpaceVolumes(space); err != nil {
			client.logger.WithError(err).Error("saving the volumes of space", "space_id", space.Id)
		}
		if transport := service.GetTransport(); transport != nil {
			transport.GossipSpace(space)
		}
		sse.PublishSpaceChanged(space.Id, space.UserId)
	}()

	// Delete all volumes. Continue past errors so one failure doesn't prevent
	// the remaining volumes from being cleaned up. Entries are only removed
	// from VolumeData when the volume is actually gone (or already gone), so
	// that failed deletions can be retried later.
	var firstErr error
	for key, volume := range space.VolumeData {
		mine, inside, err := service.ClaimVolume(space, key, nil)
		if err != nil {
			client.logger.WithError(err).Error("checking for other users of volume", "name", key)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !mine {
			continue
		}
		volume.Id = volume.RealName(key)
		if volume.Type == container.ManagedPathType {
			client.logger.Debug("deleting path", "path", key)
			if err := container.DeleteManagedPath(volume.Id, nil, inside...); err != nil {
				client.logger.WithError(err).Error("deleting managed path", "path", key)
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			delete(space.VolumeData, key)
			continue
		}

		if volume.Type == "host" {
			var id string
			id, err = client.GetIdHostVolume(volume.Id, volume.Namespace)
			if err != nil {
				// Volume not found in Nomad — already deleted, remove from tracking.
				if strings.Contains(err.Error(), "not found") {
					client.logger.Debug("host volume already gone", "volume_id", volume.Id)
					delete(space.VolumeData, key)
					continue
				}
			} else {
				err = client.DeleteHostVolume(id, volume.Namespace)
			}
		} else {
			err = client.DeleteCSIVolume(volume.Id, volume.Namespace)
		}

		if err != nil {
			client.logger.WithError(err).Error("deleting volume", "volume_id", volume.Id)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}

		delete(space.VolumeData, key)
	}

	client.logger.Debug("volumes deleted")

	return firstErr
}

func (client *NomadClient) CreateSpaceJob(user *model.User, template *model.Template, space *model.Space, variables map[string]interface{}) error {
	db := database.GetInstance()
	cfg := config.GetServerConfig()

	client.logger.Debug("creating space job", "space_id", space.Id)

	// Pre-parse the job to fill out the knot variables
	jobHCL, err := model.ResolveVariables(template.Job, template, space, user, variables)
	if err != nil {
		return err
	}

	// Convert job to JSON
	jobJSON, err := client.ParseJobHCL(jobHCL)
	if err != nil {
		client.logger.Error("creating space job , parse error:", "space_id", space.Id)
		return err
	}

	// Mount the volumes a renamed space has kept
	if err := resolveNomadVolumes(jobJSON, template, space, user, variables); err != nil {
		return err
	}

	// Inject port env vars from template into all task groups
	portEnvs := container.BuildPortEnvVars(template)
	if len(portEnvs) > 0 {
		injectNomadEnvVars(jobJSON, portEnvs)
	}

	// Provision the agent's registration credentials, and refuse proof-less
	// registration for this space from now on.
	injectNomadEnvVars(jobJSON, container.AgentRegistrationEnv(cfg, space.Id))

	// When agent DNS is enabled, signal the in-container agent to run its
	// resolver, hand it the upstream nameservers, expose KNOT_SERVER_RESOLVE
	// for the agent fetch, and route each docker-driver task's DNS at the
	// agent resolver via the driver's dns_servers config (the Nomad equivalent
	// of docker's --dns). Refuse the space if the server can't resolve its own
	// hostname (the fetch would fail too).
	agentDNS, err := container.BuildAgentDNSInjection()
	if err != nil {
		return err
	}
	if len(agentDNS.Env) > 0 {
		injectNomadEnvVars(jobJSON, agentDNS.Env)
	}
	if len(agentDNS.DNS) > 0 {
		injectNomadDNSServers(jobJSON, agentDNS.DNS)
	}

	// Save the namespace and job ID to the space
	namespace, ok := jobJSON["Namespace"].(string)
	if !ok {
		namespace = "default"
	}
	space.NomadNamespace = namespace
	space.ContainerId = jobJSON["ID"].(string)

	if space.AskedAt != 0 {
		setJobAsked(jobJSON, space.AskedAt)
	}

	// Launch the job
	_, err = client.CreateJob(&jobJSON)
	if err != nil {
		client.logger.Error("creating space job , error:", "space_id", space.Id)
		return err
	}

	// Record deploying
	space.IsPending = true
	space.IsDeployed = false
	space.IsDeleting = false
	space.TemplateHash = template.Hash
	space.Zone = cfg.Zone
	space.StartedAt = time.Now().UTC()
	space.UpdatedAt = hlc.Now()
	err = db.SaveSpace(space, []string{"NomadNamespace", "ContainerId", "IsPending", "IsDeployed", "StartFailed", "IsDeleting", "TemplateHash", "Zone", "UpdatedAt", "StartedAt"})
	if err != nil {
		client.logger.Error("creating space job  error", "space_id", space.Id)
		return err
	}

	if transport := service.GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)
	client.MonitorJobState(space, nil)

	return nil
}

func (client *NomadClient) DeleteSpaceJob(space *model.Space, onStopped func()) error {
	client.logger.Debug("deleting space job ,", "space_id", space.Id, "space", space.ContainerId)

	_, err := client.DeleteJob(space.ContainerId, space.NomadNamespace)
	if err != nil {
		client.logger.Debug("deleting space job , error:", "space_id", space.Id)
		return err
	}

	// Record stopping
	space.IsPending = true
	space.StartFailed = false
	space.UpdatedAt = hlc.Now()

	db := database.GetInstance()
	err = db.SaveSpace(space, []string{"IsPending", "StartFailed", "UpdatedAt"})
	if err != nil {
		client.logger.Debug("deleting space job  error", "space_id", space.Id)
		return err
	}

	if transport := service.GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)
	client.MonitorJobState(space, onStopped)

	return nil
}

func (client *NomadClient) CleanupSpaceArtifacts(space *model.Space) error {
	for key, volume := range space.VolumeData {
		if volume.Type != container.ManagedPathType {
			continue
		}
		client.logger.Debug("cleaning migrated space path", "space_id", space.Id, "path", key)
		if err := container.DeleteManagedPath(volume.Id, nil); err != nil {
			return err
		}
	}

	return nil
}

func (client *NomadClient) StopSpaceRuntime(space *model.Space) error {
	if space.ContainerId == "" {
		return nil
	}

	return client.stopJobOf(space)
}

func (client *NomadClient) ListRunningSpaceRuntimeRefs(namespaces []string) (map[string]bool, error) {
	refs := make(map[string]bool)
	seenNamespaces := make(map[string]bool)

	for _, namespace := range namespaces {
		if namespace == "" {
			namespace = "default"
		}
		if seenNamespaces[namespace] {
			continue
		}
		seenNamespaces[namespace] = true

		jobs, err := client.ListJobs(context.Background(), namespace)
		if err != nil {
			return nil, err
		}

		for _, job := range jobs {
			id, _ := job["ID"].(string)
			status, _ := job["Status"].(string)
			if id == "" || status != "running" {
				continue
			}
			refs[namespace+"\x00"+id] = true
		}
	}

	return refs, nil
}

// MonitorJobState watches the job of a space that is starting or stopping, and
// records what comes of it. One that doesn't run within jobMonitorTimeout, as
// Nomad has nowhere to place it, is stopped: Nomad would otherwise run it
// whenever it can, with the space recorded as failed. So is one that a stop was
// asked for, of any server, as it was being made.
func (client *NomadClient) MonitorJobState(space *model.Space, onDone func()) {
	go func() {
		client.logger.Info("watching job  status for change", "nomad", space.ContainerId)

		oldSpace := *space
		since := time.Now()
		if !space.IsDeployed && !space.StartedAt.IsZero() {
			since = space.StartedAt // another server, or this one before a restart, began it
		}

		for {
			// Its owner may be deleted while it starts, on any server, and no
			// job may outlive it. The others may have been sent the space as
			// this one had it, so they are told again.
			now, dbErr := database.GetInstance().GetSpace(space.Id)
			if dbErr == nil && now.IsDeleted && !oldSpace.IsDeployed {
				had := *space // by the job's name, which now may lack
				had.IsDeleted = true
				if err := client.stopJobOf(&had); err != nil {
					client.logger.WithError(err).Error("stopping the job of a deleted space", "space_id", space.Id, "nomad_job", space.ContainerId)
					time.Sleep(jobSlowPoll)
					continue
				}
				now.UpdatedAt = hlc.Now()
				if err := database.GetInstance().SaveSpace(now, []string{"UpdatedAt"}); err != nil {
					client.logger.WithError(err).Error("saving a deleted space", "space_id", space.Id)
				}
				if transport := service.GetTransport(); transport != nil {
					transport.GossipSpace(now)
				}
				return
			}

			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			code, data, err := client.ReadJob(ctx, space.ContainerId, space.NomadNamespace)
			cancel()
			stopped, _ := data["Stop"].(bool)
			if err == nil && code == 200 && dbErr == nil {
				if jobToStop(data, now) && ownsJob(data, space) {
					wait := 500 * time.Millisecond
					if _, err := client.DeleteJob(space.ContainerId, space.NomadNamespace); err != nil {
						client.logger.WithError(err).Error("stopping the job of a space that is to stop", "space_id", space.Id, "nomad_job", space.ContainerId)
						wait = jobSlowPoll
					}
					time.Sleep(wait)
					continue
				}
				if oldSpace.IsDeployed && !(now.IsPending && now.IsDeployed) && data["Status"] == "running" && !stopped && jobWanted(data, now) {
					return // stopped, and started again since, which the server that did sees to
				}
			}
			if err != nil && code != 404 {
				client.logger.WithError(err).Error("reading space job error", "space", space.ContainerId)
			} else {
				if code == 404 {
					client.logger.Debug("reading space job status", "space", space.ContainerId, "reading", "404")
				} else {
					client.logger.Debug("reading space job status", "space", space.ContainerId)
				}

				if code == 200 && data["Status"] == "running" && !stopped {
					// If waiting for job to start then done
					if space.IsPending && !space.IsDeployed {
						client.logger.Info("space job  is running", "space", space.ContainerId)

						space.IsPending = false
						space.IsDeployed = true
						space.StartFailed = false
						break
					}
				} else if code == 404 || data["Status"] == "dead" {
					client.logger.Info("space job is dead", "space", space.ContainerId)

					// A job that was to start and ended by itself failed to.
					// One that somebody stopped, on any server, or removed
					// didn't.
					space.StartFailed = !space.IsDeployed && code == 200 && !stopped
					space.IsPending = false
					space.IsDeployed = false
					break
				}
			}

			if time.Since(since) > jobMonitorTimeout {
				// Somebody else may have dealt with the space by now. A database
				// may keep no more of the time than its seconds.
				now, dbErr := database.GetInstance().GetSpace(space.Id)
				if dbErr == nil && (now.IsDeleted || !now.IsPending || now.StartedAt.After(space.StartedAt.Add(time.Second))) {
					return
				}
				if err == nil && code == 200 && !space.IsDeployed && !stopped {
					var err error
					if ownsJob(data, space) {
						_, err = client.DeleteJob(space.ContainerId, space.NomadNamespace)
					}
					if err == nil {
						client.logger.Warn("space job didn't run in time, stopped it", "space_id", space.Id, "nomad_job", space.ContainerId, "timeout", jobMonitorTimeout)
						startlog.Error(space.Id, "Gave up: Nomad didn't run the job within %s", jobMonitorTimeout)
						space.StartFailed = true
						space.IsPending = false
						break
					}
					client.logger.WithError(err).Error("stopping a space job that didn't run in time", "space_id", space.Id, "nomad_job", space.ContainerId)
				}
				time.Sleep(jobSlowPoll)
				continue
			}

			// Sleep for a bit
			time.Sleep(500 * time.Millisecond)
		}

		client.logger.Info("update space job  status", "space", space.ContainerId)
		// The others are sent the space as it is now: it may have been deleted
		// since it was first watched
		saved := space
		if now, err := database.GetInstance().GetSpace(space.Id); err == nil {
			now.IsPending, now.IsDeployed, now.StartFailed = space.IsPending, space.IsDeployed, space.StartFailed
			saved = now
		}
		saved.UpdatedAt = hlc.Now()
		err := database.GetInstance().SaveSpace(saved, []string{"IsPending", "IsDeployed", "StartFailed", "UpdatedAt"})
		if err != nil {
			client.logger.Error("updating space job  error", "space", space.ContainerId)
		}
		space.UpdatedAt = saved.UpdatedAt
		if transport := service.GetTransport(); transport != nil {
			transport.GossipSpace(saved)
		}
		sse.PublishSpaceChanged(space.Id, space.UserId)
		service.CheckSpaceLifecycleEvents(&oldSpace, space)

		if onDone != nil {
			onDone()
		}
	}()
}

// resolveNomadVolumes gives the job's volumes and binds their real sources, for
// those of the space's volumes and managed paths not called what its template
// names them.
func resolveNomadVolumes(jobJSON map[string]interface{}, template *model.Template, space *model.Space, user *model.User, variables map[string]interface{}) error {
	if len(space.VolumeData) == 0 {
		return nil
	}
	volumes, err := template.GetVolumes(space, user, variables)
	if err != nil {
		return err
	}
	sources := map[string]string{}
	for _, volume := range volumes.Volumes {
		key, source := volume.Id, volume.Id
		if key == "" {
			key, source = volume.Name, volume.Name
		}
		if volume.Type == "host" {
			source = volume.Name
		}
		// A host volume's Id was once the spec's ID, which isn't its name.
		if data, ok := space.VolumeData[key]; ok && data.Id != "" && data.Id != key {
			sources[source] = data.Id
		}
	}
	paths := model.VolumeDataMap{}
	for key, data := range space.VolumeData {
		if data.Type == container.ManagedPathType {
			paths[key] = data
		}
	}

	taskGroups, _ := jobJSON["TaskGroups"].([]interface{})
	for _, tg := range taskGroups {
		group, _ := tg.(map[string]interface{})
		groupVolumes, _ := group["Volumes"].(map[string]interface{})
		for _, v := range groupVolumes {
			volume, _ := v.(map[string]interface{})
			if source, _ := volume["Source"].(string); sources[source] != "" {
				volume["Source"] = sources[source]
			}
		}

		tasks, _ := group["Tasks"].([]interface{})
		for _, t := range tasks {
			task, _ := t.(map[string]interface{})
			config, _ := task["Config"].(map[string]interface{})
			binds, _ := config["volumes"].([]interface{})
			for i := range binds {
				if bind, ok := binds[i].(string); ok {
					binds[i] = container.ResolveManagedPathBinds([]string{bind}, paths)[0]
				}
			}
			for _, name := range []string{"mount", "mounts"} {
				mounts, _ := config[name].([]interface{})
				for _, m := range mounts {
					mount, _ := m.(map[string]interface{})
					source, _ := mount["source"].(string)
					if path, ok := container.ResolveManagedPathSource(source, paths); ok {
						mount["source"] = path
					}
				}
			}
		}
	}
	return nil
}

func injectNomadEnvVars(jobJSON map[string]interface{}, envVars []string) {
	taskGroups, ok := jobJSON["TaskGroups"].([]interface{})
	if !ok {
		return
	}
	for _, tg := range taskGroups {
		tgMap, ok := tg.(map[string]interface{})
		if !ok {
			continue
		}
		tasks, ok := tgMap["Tasks"].([]interface{})
		if !ok {
			continue
		}
		for _, t := range tasks {
			taskMap, ok := t.(map[string]interface{})
			if !ok {
				continue
			}
			env, ok := taskMap["Env"].(map[string]interface{})
			if !ok {
				env = make(map[string]interface{})
			}
			for _, ev := range container.ParseEnvStrings(envVars) {
				env[ev.Key] = ev.Value
			}
			taskMap["Env"] = env
		}
	}
}

// injectNomadDNSServers sets the dns_servers list on every docker- or podman-
// driver task's Config — both drivers pass these through to the container as
// --dns (podman's driver is config-compatible with docker's). Other drivers
// are skipped. Any dns_servers the template already set are preserved and the
// given servers appended.
func injectNomadDNSServers(jobJSON map[string]interface{}, servers []string) {
	if len(servers) == 0 {
		return
	}
	taskGroups, ok := jobJSON["TaskGroups"].([]interface{})
	if !ok {
		return
	}
	for _, tg := range taskGroups {
		tgMap, ok := tg.(map[string]interface{})
		if !ok {
			continue
		}
		tasks, ok := tgMap["Tasks"].([]interface{})
		if !ok {
			continue
		}
		for _, t := range tasks {
			taskMap, ok := t.(map[string]interface{})
			if !ok {
				continue
			}
			driver, _ := taskMap["Driver"].(string)
			if driver != "docker" && driver != "podman" {
				continue
			}
			config, ok := taskMap["Config"].(map[string]interface{})
			if !ok {
				config = make(map[string]interface{})
				taskMap["Config"] = config
			}
			merged, _ := config["dns_servers"].([]interface{})
			for _, s := range servers {
				merged = append(merged, s)
			}
			config["dns_servers"] = merged
		}
	}
}
