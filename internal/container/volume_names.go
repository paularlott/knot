package container

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// isRenamed reports whether an entry's real volume or path isn't the one its
// key names.
func isRenamed(key string, data model.SpaceVolume) bool {
	if data.Id == "" || data.Id == key {
		return false
	}
	if data.Type == ManagedPathType {
		resolved, err := ResolveManagedPath(key)
		return err != nil || resolved != data.Id
	}
	return true
}

// AdoptVolume moves the entry holding the volume like describes to key, and
// reports whether there was one: a space may still have, under another key, the
// volume its template now names. Entries whose keys are wanted are left alone.
func AdoptVolume[T any](space *model.Space, key string, like model.SpaceVolume, wanted map[string]T) bool {
	for other, data := range space.VolumeData {
		if _, ok := wanted[other]; ok || data.Type != like.Type || data.Namespace != like.Namespace || data.RealName(other) != like.Id {
			continue
		}
		delete(space.VolumeData, other)
		data.Id = like.Id
		space.VolumeData[key] = data
		return true
	}
	return false
}

// heldNames returns the real volumes, or paths, that other spaces have kept from
// before they were renamed. The names are free for space's template to use, but
// not what they name. Spaces whose templates name the same volume the same way,
// key for name, do share it.
func heldNames(space *model.Space, key, name string, paths bool) ([]string, error) {
	spaces, err := database.GetInstance().GetSpaces()
	if err != nil {
		return nil, fmt.Errorf("failed to check the volumes of other spaces: %w", err)
	}

	var held []string
	for _, other := range spaces {
		if other.Id == space.Id {
			continue
		}
		for otherKey, data := range other.VolumeData {
			if (data.Type == ManagedPathType) != paths {
				continue
			}
			if isRenamed(otherKey, data) && (otherKey != key || data.Id != name) {
				held = append(held, data.Id)
			} else if otherKey == key && !other.IsDeleted && namedBeforeRename(other, key) {
				held = append(held, name)
			}
		}
	}
	return held, nil
}

// namedBeforeRename reports whether space's entry key seems to be from before a
// rename its volume data didn't follow, and space hasn't started since.
func namedBeforeRename(space *model.Space, key string) bool {
	db := database.GetInstance()
	template, err := db.GetTemplate(space.TemplateId)
	if err != nil {
		return false
	}
	user, err := db.GetUser(space.UserId)
	if err != nil {
		return false
	}
	variables, err := db.GetTemplateVars()
	if err != nil {
		return false
	}
	recovery, err := template.RecoverVolumeData(space, user, model.FilterVars(variables))
	return err == nil && slices.Contains(recovery.Unmatched, key)
}

// freeName returns name, or name with space's ID added when it is taken.
func freeName(space *model.Space, name string, taken func(string) bool) string {
	free := name
	for n := 1; taken(free); n++ {
		free = name + "-" + space.Id
		if n > 1 {
			free = fmt.Sprintf("%s-%d", free, n)
		}
	}
	return free
}

// NewVolumeName returns the name to create the volume with that space's
// template calls name, and its volume data key: name, unless that is a volume
// a renamed space has kept, when the space's ID is added. Runtimes answer a
// create for a volume that exists with that volume, which would share it.
func NewVolumeName(space *model.Space, key, name string) (string, error) {
	held, err := heldNames(space, key, name, false)
	if err != nil {
		return "", err
	}
	for own, data := range space.VolumeData {
		if data.Type != ManagedPathType {
			held = append(held, data.RealName(own))
		}
	}
	return freeName(space, name, func(name string) bool {
		return slices.ContainsFunc(held, func(other string) bool { return strings.EqualFold(other, name) })
	}), nil
}

// newManagedPath returns the folder to create for path: the one it names,
// unless a renamed space has kept that folder or one it is in, when the space's
// ID is added to the name of the kept folder.
func newManagedPath(space *model.Space, path string) (string, error) {
	resolved, err := ResolveManagedPath(path)
	if err != nil {
		return "", err
	}
	held, err := heldNames(space, path, resolved, true)
	if err != nil {
		return "", err
	}

	// The outermost, so that folders inside one another stay so.
	outer := ""
	for _, other := range held {
		if pathCovers(other, resolved) && (outer == "" || len(other) < len(outer)) {
			outer = other
		}
	}
	if outer != "" {
		resolved = freeName(space, resolved[:len(outer)], func(name string) bool {
			return slices.ContainsFunc(held, func(other string) bool { return pathCovers(other, name) })
		}) + resolved[len(outer):]
	}

	// Never one the space has under another of its paths.
	return freeName(space, resolved, func(name string) bool {
		for own, data := range space.VolumeData {
			if data.Type == ManagedPathType && isRenamed(own, data) && strings.EqualFold(data.Id, name) {
				return true
			}
		}
		return false
	}), nil
}

// pathCovers reports whether path is dir or inside it. Case is ignored, as some
// file systems do.
func pathCovers(dir, path string) bool {
	return len(path) >= len(dir) && strings.EqualFold(dir, path[:len(dir)]) &&
		(len(path) == len(dir) || path[len(dir)] == filepath.Separator)
}

// EnsureManagedPath makes the folder for one of the paths of space's template
// if it isn't there, and records it. wanted has all of the template's paths.
func EnsureManagedPath(space *model.Space, path string, wanted map[string]bool) error {
	resolved, err := ResolveManagedPath(path)
	if err != nil {
		return err
	}

	data, ok := space.VolumeData[path]
	if ok && NotHere(space, path) {
		delete(space.VolumeData, path)
		ok = false
	}
	if !ok || data.Type != ManagedPathType {
		like := model.SpaceVolume{Id: resolved, Namespace: "_path", Type: ManagedPathType}
		if !AdoptVolume(space, path, like, wanted) {
			if like.Id, err = newManagedPath(space, path); err != nil {
				return err
			}
			if like.Id, err = CreateManagedPath(like.Id); err != nil {
				return err
			}
			resolved = like.Id
			space.VolumeData[path] = like
		}
	} else if isRenamed(path, data) {
		resolved = data.Id
	}

	if _, err := os.Stat(resolved); os.IsNotExist(err) {
		if err := os.MkdirAll(resolved, 0755); err != nil {
			return err
		}
	}
	data = space.VolumeData[path]
	data.Shared = !OnLocalDisk(resolved)[resolved]
	space.VolumeData[path] = data
	return nil
}
