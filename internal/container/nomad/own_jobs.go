package nomad

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/database/model"
)

// askedMeta is the key of a job's metadata that has when the start was asked for
// that made it. A server that has yet to hear of that request can tell by it
// that the job isn't the one it is to stop.
const askedMeta = "knot_asked_at"

// jobStopWait is how long whoever stops a space may take until it stops the job:
// its shutdown script and its sync projects are seen to first.
var jobStopWait = 2 * time.Minute

func setJobAsked(jobJSON map[string]interface{}, at hlc.Timestamp) {
	meta, _ := jobJSON["Meta"].(map[string]interface{})
	if meta == nil {
		meta = map[string]interface{}{}
		jobJSON["Meta"] = meta
	}
	meta[askedMeta] = strconv.FormatUint(uint64(at), 10)
}

func jobAsked(job map[string]interface{}) hlc.Timestamp {
	meta, _ := job["Meta"].(map[string]interface{})
	value, _ := meta[askedMeta].(string)
	at, _ := strconv.ParseUint(value, 10, 64)
	return hlc.Timestamp(at)
}

// jobWanted reports whether a job is there because of the last thing asked of
// its space, or of something later that this server hasn't heard of.
func jobWanted(job map[string]interface{}, space *model.Space) bool {
	asked := jobAsked(job)
	return asked.After(space.AskedAt) || asked != 0 && asked == space.AskedAt && space.AskedToRun
}

// jobToStop reports whether a job runs, or may yet, that nobody else is going to
// stop: a stop was asked for as another server was making it, or whoever was to
// stop it hasn't for a while. now is the space as recorded.
func jobToStop(job map[string]interface{}, now *model.Space) bool {
	if stopped, _ := job["Stop"].(bool); stopped || job["Status"] == "dead" || jobAsked(job).After(now.AskedAt) {
		return false
	}
	// Whatever was asked, and be it of a server that doesn't record that
	if now.IsDeployed {
		return now.IsPending && time.Since(now.UpdatedAt.Time()) > jobStopWait
	}
	// One that doesn't tell what it was made for may be from after the stop
	return now.StopAsked() && jobAsked(job) != 0
}

// ownsJob reports whether a job is of a space. Its ID doesn't say so: it comes
// from the template, often from the names of the user and the space, so a new
// space may have that of one deleted. The agent's registration key does.
func ownsJob(job map[string]interface{}, space *model.Space) bool {
	name, key, _ := strings.Cut(container.AgentRegistrationEnv(config.GetServerConfig(), space.Id)[0], "=")
	groups, _ := job["TaskGroups"].([]interface{})
	for _, g := range groups {
		group, _ := g.(map[string]interface{})
		tasks, _ := group["Tasks"].([]interface{})
		for _, t := range tasks {
			task, _ := t.(map[string]interface{})
			env, _ := task["Env"].(map[string]interface{})
			if env[name] == key {
				return true
			}
		}
	}
	return false
}

// RunningJob is what runs on Nomad of a space.
type RunningJob int

const (
	JobGone     RunningJob = iota // nothing, or the job of another space
	JobUnwanted                   // the job, made before the last thing asked
	JobWanted                     // the job, made for that or for something later
	JobUntold                     // the job, by a server that doesn't record what is asked
)

// RunningJob says what runs of a space. An error is that Nomad doesn't say.
func (client *NomadClient) RunningJob(space *model.Space) (RunningJob, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	code, job, err := client.ReadJob(ctx, space.ContainerId, space.NomadNamespace)
	switch {
	case code == http.StatusNotFound:
		return JobGone, nil
	case err != nil:
		return JobGone, err
	case job["Status"] == "dead" || !ownsJob(job, space):
		return JobGone, nil
	case jobAsked(job) == 0:
		return JobUntold, nil
	case jobWanted(job, space):
		return JobWanted, nil
	}
	return JobUnwanted, nil
}

func jobNamespace(space *model.Space) string {
	if space.NomadNamespace == "" {
		return "default"
	}
	return space.NomadNamespace
}

// stopJobOf stops the job recorded for spaces, all of which have the same one,
// if it is of any of them. That of a space not deleted is left if it was made for
// a request that this server has yet to hear of. It is no error that there is
// nothing to stop.
func (client *NomadClient) stopJobOf(spaces ...*model.Space) error {
	id, namespace := spaces[0].ContainerId, spaces[0].NomadNamespace
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	code, job, err := client.ReadJob(ctx, id, namespace)
	if code == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	if stopped, _ := job["Stop"].(bool); stopped || job["Status"] == "dead" {
		return nil
	}
	for _, space := range spaces {
		if ownsJob(job, space) && (space.IsDeleted || !jobAsked(job).After(space.AskedAt)) {
			client.logger.Info("stopping a job left running", "space_id", space.Id, "nomad_job", id)
			_, err := client.DeleteJob(id, namespace)
			return err
		}
	}
	return nil
}

// StopDeletedJobs stops the jobs that still run of deleted spaces, as Nomad may
// have refused to when they were deleted. Nomad is asked once for what runs in
// each namespace, and only then for the few jobs that a deleted space had.
func (client *NomadClient) StopDeletedJobs(spaces []*model.Space) {
	deleted := map[string]map[string][]*model.Space{} // by namespace and job
	for _, space := range spaces {
		namespace := jobNamespace(space)
		if deleted[namespace] == nil {
			deleted[namespace] = map[string][]*model.Space{}
		}
		deleted[namespace][space.ContainerId] = append(deleted[namespace][space.ContainerId], space)
	}
	for namespace, had := range deleted {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		jobs, err := client.ListJobs(ctx, namespace)
		cancel()
		if err != nil {
			client.logger.WithError(err).Warn("looking for the jobs of deleted spaces", "namespace", namespace)
			continue
		}
		for _, job := range jobs {
			id, _ := job["ID"].(string)
			if stopped, _ := job["Stop"].(bool); stopped || job["Status"] == "dead" || len(had[id]) == 0 {
				continue
			}
			if err := client.stopJobOf(had[id]...); err != nil {
				client.logger.WithError(err).Error("stopping the job of a deleted space", "nomad_job", id)
			}
		}
	}
}
