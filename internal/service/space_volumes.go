package service

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/container"
	"github.com/paularlott/knot/internal/container/runtime"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/util/validate"
)

// spaceVolumesMux is held while a space's name or volume data is read, matched
// to the other and saved, so a rename during a start loses neither.
var spaceVolumesMux sync.Mutex

// RenamedVolumeData returns the volume data for space once it has the name and
// owner of renamed, under which it keeps the volumes and folders it has. The
// rename is to be refused when it fails.
func RenamedVolumeData(space, renamed *model.Space) (model.VolumeDataMap, error) {
	if len(space.VolumeData) == 0 || (space.Name == renamed.Name && space.UserId == renamed.UserId) {
		return space.VolumeData, nil
	}

	fail := func(err error) (model.VolumeDataMap, error) {
		return nil, fmt.Errorf("the space can't be renamed or transferred without losing its volumes: %w", err)
	}

	db := database.GetInstance()
	template, err := db.GetTemplate(space.TemplateId)
	if err != nil {
		return fail(err)
	}
	user, err := db.GetUser(space.UserId)
	if err != nil {
		return fail(err)
	}
	renamedUser := user
	if renamed.UserId != space.UserId {
		if renamedUser, err = db.GetUser(renamed.UserId); err != nil {
			return fail(err)
		}
	}
	variables, err := db.GetTemplateVars()
	if err != nil {
		return fail(err)
	}

	data, err := template.RenameVolumeData(space, renamed, user, renamedUser, model.FilterVars(variables))
	if err != nil {
		return fail(err)
	}
	return data, nil
}

// SaveSpaceVolumes saves the volume data of a space being started or deleted.
// If the space was renamed since it was read, space takes the new name and its
// volumes are matched to that. A deleted space's name is its ID, and is left.
func SaveSpaceVolumes(space *model.Space) error {
	spaceVolumesMux.Lock()
	defer spaceVolumesMux.Unlock()

	db := database.GetInstance()
	var renameErr error
	if stored, err := db.GetSpace(space.Id); err == nil && stored != nil && !stored.IsDeleted && stored.Name != space.Name {
		renamed := *space
		renamed.Name = stored.Name
		var data model.VolumeDataMap
		if data, renameErr = RenamedVolumeData(space, &renamed); renameErr == nil {
			space.Name = stored.Name
			space.VolumeData = data
		}
	}

	space.UpdatedAt = hlc.Now()
	if err := db.SaveSpace(space, []string{"VolumeData", "UpdatedAt"}); err != nil {
		return err
	}
	return renameErr
}

// SaveRenamedUser calls save to save user, whose details were those in old, and
// matches the volumes of the user's spaces to the new ones: a template can name
// volumes after them. Nothing is saved when that would lose a volume.
func SaveRenamedUser(old, user *model.User, save func() error) error {
	if old.Username == user.Username && old.Email == user.Email && old.Timezone == user.Timezone && old.ServicePassword == user.ServicePassword {
		return save()
	}

	spaceVolumesMux.Lock()
	defer spaceVolumesMux.Unlock()

	db := database.GetInstance()
	spaces, err := db.GetSpacesForUser(user.Id)
	if err != nil {
		return err
	}
	variables, err := db.GetTemplateVars()
	if err != nil {
		return err
	}
	type change struct {
		space *model.Space
		data  model.VolumeDataMap
	}
	var changes []change
	for _, space := range spaces {
		if space.UserId != user.Id || space.IsDeleted || len(space.VolumeData) == 0 {
			continue
		}
		// A space whose template can't be read here can't start here either.
		// Where it can, its start finds the volumes (RecoverSpaceVolumes).
		template, err := db.GetTemplate(space.TemplateId)
		if err == nil {
			_, err = template.RenameVolumeData(space, space, old, old, model.FilterVars(variables))
		}
		if err != nil {
			log.WithError(err).Warn("volumes not matched to the changed user, left for the space's next start", "space_id", space.Id, "space_name", space.Name)
			continue
		}
		data, err := template.RenameVolumeData(space, space, old, user, model.FilterVars(variables))
		if err != nil {
			return fmt.Errorf("the user can't be changed without space %q losing its volumes: %w", space.Name, err)
		}
		if !maps.Equal(data, space.VolumeData) {
			changes = append(changes, change{space, data})
		}
	}

	if err := save(); err != nil {
		return err
	}
	for _, change := range changes {
		space := change.space
		space.VolumeData = change.data
		space.UpdatedAt = hlc.Now()
		if err := db.SaveSpace(space, []string{"VolumeData", "UpdatedAt"}); err != nil {
			// Its next start finds them.
			log.WithError(err).Error("saving the volumes of a renamed user's space", "space_id", space.Id)
			continue
		}
		if transport := GetTransport(); transport != nil {
			transport.GossipSpace(space)
		}
		sse.PublishSpaceChanged(space.Id, space.UserId)
	}
	return nil
}

// ClaimVolume is called before deleting the volume or path of space's entry key.
// mine is false when another space has it as well: the entry is dropped, saved
// so, and the last space to have it deletes it. Otherwise inside lists folders
// in the path that are to stay, being other spaces'. When not all of space's
// volumes are being deleted, stays reports whether the entry of a key isn't, and
// those count as another space's.
//
// A path may be on storage that servers share, so spaces on other servers count
// too, unless it is known to be on a disk of this one.
func ClaimVolume(space *model.Space, key string, stays func(key string) bool) (mine bool, inside []string, err error) {
	// Before taking the lock, as a file system may not answer
	notHere := container.NotHere(space, key)
	local, err := localPaths(space, key)
	if err != nil {
		return false, nil, err
	}

	// Two spaces deleted together mustn't each leave it to the other.
	spaceVolumesMux.Lock()
	defer spaceVolumesMux.Unlock()

	db := database.GetInstance()
	spaces, err := db.GetSpaces()
	if err != nil {
		return false, nil, fmt.Errorf("failed to check the volumes of other spaces: %w", err)
	}

	data := space.VolumeData[key]
	var stored, holder *model.Space
	for _, other := range spaces {
		if other.Id == space.Id {
			stored = other
			continue
		}
		if other.IsDeleted {
			continue
		}
		elsewhere := volumesElsewhere(space, other, data)
		for otherKey, otherData := range other.VolumeData {
			if elsewhere && (otherData.Type != container.ManagedPathType || local[realPath(otherKey, otherData)]) {
				continue
			}
			if sameVolume(key, data, otherKey, otherData) {
				holder = other
			} else if insideVolume(key, data, otherKey, otherData) {
				inside = append(inside, realPath(otherKey, otherData))
			}
		}
	}
	if stays != nil {
		for otherKey, otherData := range space.VolumeData {
			if otherKey == key || !stays(otherKey) {
				continue
			}
			if sameVolume(key, data, otherKey, otherData) {
				holder = space
			} else if insideVolume(key, data, otherKey, otherData) {
				inside = append(inside, realPath(otherKey, otherData))
			}
		}
	}
	if holder == nil && !notHere {
		return true, inside, nil
	}

	if stored != nil && holder != space {
		dropped := false
		for storedKey, storedData := range stored.VolumeData {
			if sameVolume(key, data, storedKey, storedData) {
				delete(stored.VolumeData, storedKey)
				dropped = true
			}
		}
		if dropped {
			stored.UpdatedAt = hlc.Now()
			if err := db.SaveSpace(stored, []string{"VolumeData", "UpdatedAt"}); err != nil {
				return false, nil, err
			}
		}
	}
	delete(space.VolumeData, key)
	if holder == nil {
		log.Info("path not deleted, the space was moved here and this server doesn't have the storage it is on", "space_id", space.Id, "space_name", space.Name, "path", data.RealName(key))
		return false, nil, nil
	}
	log.Info("volume not deleted, it is also in use by another space", "space_id", space.Id, "space_name", space.Name, "volume", data.RealName(key), "used_by", holder.Name, "used_by_id", holder.Id)
	return false, nil, nil
}

// localPaths returns which of the paths that spaces on other servers have, and
// that are the path of space's entry key or inside it, are on this server's own
// disks, where they are other folders than those spaces'.
func localPaths(space *model.Space, key string) (map[string]bool, error) {
	data := space.VolumeData[key]
	if data.Type != container.ManagedPathType {
		return nil, nil
	}
	spaces, err := database.GetInstance().GetSpaces()
	if err != nil {
		return nil, fmt.Errorf("failed to check the volumes of other spaces: %w", err)
	}
	var paths []string
	for _, other := range spaces {
		if other.Id == space.Id || other.IsDeleted || !volumesElsewhere(space, other, data) {
			continue
		}
		for otherKey, otherData := range other.VolumeData {
			if sameVolume(key, data, otherKey, otherData) || insideVolume(key, data, otherKey, otherData) {
				paths = append(paths, realPath(otherKey, otherData))
			}
		}
	}
	return container.OnLocalDisk(paths...), nil
}

// OwnVolumes returns a copy of space, which has left this server, with only what
// no other space here has any part of: its container or VM, volumes and paths.
func OwnVolumes(space *model.Space) (*model.Space, error) {
	spaces, err := database.GetInstance().GetSpaces()
	if err != nil {
		return nil, err
	}

	own := *space
	own.VolumeData = maps.Clone(space.VolumeData)
	for _, other := range spaces {
		if other.Id == space.Id || other.IsDeleted {
			continue
		}
		if other.NodeId == space.NodeId && other.ContainerId == space.ContainerId {
			own.ContainerId = ""
		}
		for key, data := range space.VolumeData {
			if volumesElsewhere(space, other, data) {
				continue
			}
			for otherKey, otherData := range other.VolumeData {
				if sameVolume(key, data, otherKey, otherData) || insideVolume(key, data, otherKey, otherData) || insideVolume(otherKey, otherData, key, data) {
					log.Info("volume not deleted, it is also in use by another space", "space_id", space.Id, "space_name", space.Name, "volume", data.RealName(key), "used_by", other.Name, "used_by_id", other.Id)
					delete(own.VolumeData, key)
				}
			}
		}
	}
	return &own, nil
}

// volumesElsewhere reports whether data's volume can't be one other has, being
// on another node, in another zone or in another container runtime.
func volumesElsewhere(space, other *model.Space, data model.SpaceVolume) bool {
	differ := func(a, b string) bool { return a != "" && b != "" && a != b }
	if differ(space.NodeId, other.NodeId) || differ(space.Zone, other.Zone) {
		return true
	}
	if data.Namespace != "_docker" || space.TemplateId == other.TemplateId {
		return false
	}
	// Podman's volumes are recorded as Docker's are.
	platform := func(space *model.Space) string {
		template, err := database.GetInstance().GetTemplate(space.TemplateId)
		if err != nil {
			return ""
		}
		if template.Platform == model.PlatformContainer {
			return runtime.DetectLocalContainerRuntime()
		}
		return template.Platform
	}
	return differ(platform(space), platform(other))
}

// sameVolume reports whether two entries have the same real volume or path.
func sameVolume(key string, data model.SpaceVolume, otherKey string, other model.SpaceVolume) bool {
	if data.Type != other.Type || data.Namespace != other.Namespace {
		return false
	}
	if data.Type == container.ManagedPathType {
		return container.SamePath(realPath(key, data), realPath(otherKey, other))
	}
	if data.RealName(key) == other.RealName(otherKey) {
		return true
	}
	// Earlier versions recorded a Nomad host volume by its ID in the spec, not
	// the name it has. One with the same key is taken to be the same, unless it
	// was given a name of its own (container.NewVolumeName).
	key, otherKey = model.KeptName(key), model.KeptName(otherKey)
	legacy := func(key string, data model.SpaceVolume) bool { return data.RealName(key) == key }
	return data.Type == "host" && key == otherKey && (legacy(key, data) && !ownName(other.Id) || legacy(otherKey, other) && !ownName(data.Id))
}

// ownName reports whether a volume's name ends with the ID of a space.
func ownName(name string) bool {
	const size = len("00000000-0000-0000-0000-000000000000")
	return len(name) > size && name[len(name)-size-1] == '-' && validate.UUID(name[len(name)-size:])
}

// insideVolume reports whether other is a path inside data's.
func insideVolume(key string, data model.SpaceVolume, otherKey string, other model.SpaceVolume) bool {
	return data.Type == container.ManagedPathType && other.Type == container.ManagedPathType &&
		container.PathInside(realPath(key, data), realPath(otherKey, other))
}

func realPath(key string, data model.SpaceVolume) string {
	path := data.RealName(key)
	if resolved, err := container.ResolveManagedPath(path); err == nil {
		return resolved
	}
	return path
}

// RecoverSpaceVolumes matches the volumes of a space being started to its name
// and owner, if either was changed without that being done, as versions before
// 0.49 did. When it can't be sure which volumes are which it keeps them, under
// keys the start leaves alone (model.IsKept), and looks at those again each time.
func RecoverSpaceVolumes(space *model.Space, template *model.Template, user *model.User, variables map[string]interface{}) error {
	var kept []string
	for key := range space.VolumeData {
		if model.IsKept(key) {
			kept = append(kept, key)
		}
	}
	slices.Sort(kept)

	recovery, err := template.RecoverVolumeData(space, user, variables)
	if err != nil {
		return err
	}
	unnamed := recovery.Unnamed
	if len(recovery.Unmatched) > 0 {
		// A space made since with the old name was given the same volumes, and
		// has them now: they are left to it.
		var mine, names []string
		for _, key := range recovery.Unmatched {
			name := space.VolumeData[key].RealName(key)
			ok, _, err := ClaimVolume(space, key, nil)
			if err != nil {
				return err
			}
			if ok {
				mine = append(mine, key)
				names = append(names, name)
			}
		}
		unnamed = nil
		if recovery.OldSpace != nil {
			if space.VolumeData, err = template.RenameVolumeData(recovery.OldSpace, space, recovery.OldUser, user, variables); err != nil {
				return err
			}
			if len(names) > 0 {
				log.Info("matched the volumes of a renamed space to its new name", "space_id", space.Id, "space_name", space.Name, "volumes", strings.Join(names, ", "))
			}
		} else if len(mine) > 0 {
			for _, key := range mine {
				space.VolumeData.Keep(key)
			}
			log.Warn("the space may have been renamed: volumes its template doesn't name are kept, not used", "space_id", space.Id, "space_name", space.Name, "volumes", strings.Join(names, ", "))
		}
	}

	// See if those kept at an earlier start can be matched now. The template may
	// name them again, or a custom field have been changed back.
	if len(kept) == 0 {
		return nil
	}
	again := *space
	again.VolumeData = maps.Clone(space.VolumeData)
	for _, key := range unnamed {
		delete(again.VolumeData, key)
	}
	from := map[string]string{}
	for _, key := range kept {
		name := model.KeptName(key)
		if _, ok := space.VolumeData[name]; ok {
			continue
		}
		if _, ok := from[name]; !ok {
			from[name] = key
			again.VolumeData[name] = space.VolumeData[key]
			delete(again.VolumeData, key)
		}
	}
	if recovery, err = template.RecoverVolumeData(&again, user, variables); err != nil {
		return err
	}
	if recovery.OldSpace != nil {
		data, err := template.RenameVolumeData(recovery.OldSpace, space, recovery.OldUser, user, variables)
		if err != nil {
			return err
		}
		for _, key := range unnamed {
			data[key] = space.VolumeData[key]
		}
		space.VolumeData = data
		log.Info("volumes kept from before the space was renamed are matched to its new name", "space_id", space.Id, "space_name", space.Name)
		return nil
	}
	for name, key := range from {
		if !slices.Contains(recovery.Unnamed, name) {
			space.VolumeData[name] = space.VolumeData[key]
			delete(space.VolumeData, key)
		}
	}
	return nil
}
