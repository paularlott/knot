package model

import (
	"fmt"
	"strings"

	"go.yaml.in/yaml/v4"
)

// RealName returns the name in the runtime, or the path, of the volume or path
// that is key in a space's volume data. It differs from the key once the space
// or its owner is renamed: the key follows the template, the volume stays.
func (sv SpaceVolume) RealName(key string) string {
	if sv.Id != "" {
		return sv.Id
	}
	return key
}

// keptPrefix starts the keys of volumes and paths kept although the template
// doesn't name them. No runtime takes it in a volume's name.
const keptPrefix = "kept:"

// IsKept reports whether key is of a volume or path kept until its space is
// deleted, or its template names it again.
func IsKept(key string) bool { return strings.HasPrefix(key, keptPrefix) }

// KeptName returns the key a kept volume or path had.
func KeptName(key string) string {
	for IsKept(key) {
		key = key[len(keptPrefix):]
	}
	return key
}

// Keep moves the entry key to one no template names, with Id the real volume
// or path, which also stops other spaces from being given it.
func (v VolumeDataMap) Keep(key string) {
	data := v[key]
	data.Id = data.RealName(key)
	delete(v, key)
	for key = keptPrefix + key; ; key = keptPrefix + key {
		if _, ok := v[key]; !ok {
			v[key] = data
			return
		}
	}
}

// keptOnPrefix starts the keys that say, each with a node's ID, that what the
// space had there was left when it was moved off that node because it was
// offline or gone, and is kept on it. They name no volume of the space's.
const keptOnPrefix = keptPrefix + "node:"

// IsKeptOn reports whether key is one that says a node keeps what is there.
func IsKeptOn(key string) bool { return strings.HasPrefix(key, keptOnPrefix) }

// KeptOn reports whether the node keeps what the space had there.
func (v VolumeDataMap) KeptOn(nodeId string) bool {
	_, ok := v[keptOnPrefix+nodeId]
	return ok
}

// Moved returns the volume data of a space that leaves a node: none, but for
// which nodes keep what it had there. With lost this node does too.
func (v VolumeDataMap) Moved(nodeId string, lost bool) VolumeDataMap {
	moved := VolumeDataMap{}
	for key, data := range v {
		if IsKeptOn(key) {
			moved[key] = data
		}
	}
	if lost {
		moved[keptOnPrefix+nodeId] = SpaceVolume{Id: nodeId, Namespace: "_node", Type: "node"}
	}
	return moved
}

// UsedAgain removes the entry that says the node keeps what is there.
func (v VolumeDataMap) UsedAgain(nodeId string) { delete(v, keptOnPrefix+nodeId) }

// specVolume is a volume or path a template's volume spec names.
type specVolume struct {
	key       string // its key in a space's volume data
	name      string // what a Nomad host volume is called, else the key
	namespace string // Nomad only
}

// specVolumes returns the volumes and paths a resolved volume spec names, in
// the order it lists them unless ordered is false. Docker's and Apple's volumes
// are a map, Nomad's a list.
func specVolumes(yamlData string) (volumes, paths []specVolume, ordered bool, err error) {
	var spec struct {
		Volumes yaml.Node `yaml:"volumes"`
		Paths   PathList  `yaml:"paths"`
	}
	if err := yaml.Unmarshal([]byte(yamlData), &spec); err != nil {
		return nil, nil, false, err
	}

	for _, path := range spec.Paths {
		paths = append(paths, specVolume{key: path, name: path})
	}

	switch {
	case spec.Volumes.IsZero() || spec.Volumes.Tag == "!!null":
	case spec.Volumes.Kind == yaml.MappingNode:
		// Decoding refuses names given twice, and adds any merged in with <<,
		// which have no place in the order.
		var names map[string]any
		if err := spec.Volumes.Decode(&names); err != nil {
			return nil, nil, false, err
		}
		for i := 0; i < len(spec.Volumes.Content); i += 2 {
			key := spec.Volumes.Content[i].Value
			if _, ok := names[key]; ok {
				volumes = append(volumes, specVolume{key: key, name: key})
			}
		}
		if len(names) != len(volumes) || len(names) != len(spec.Volumes.Content)/2 {
			volumes = nil
			for key := range names {
				volumes = append(volumes, specVolume{key: key, name: key})
			}
			return volumes, paths, false, nil
		}
	default:
		var list []struct{ Id, Name, Namespace string }
		if err := spec.Volumes.Decode(&list); err != nil {
			return nil, nil, false, err
		}
		for _, volume := range list {
			key := volume.Id
			if key == "" {
				key = volume.Name
			}
			namespace := volume.Namespace
			if namespace == "" {
				namespace = "default"
			}
			volumes = append(volumes, specVolume{key: key, name: volume.Name, namespace: namespace})
		}
	}

	return volumes, paths, true, nil
}

// RenameVolumeData returns the volume data of space for when it becomes
// renamed, the same space with a new name or owner, and its owner renamedUser:
// each volume and path the template's spec now names differently moves to its
// new key, with Id still the real volume or path. Entries the spec doesn't name are left as they are.
// It fails when it can't tell which new name belongs to a volume the space has,
// as the next start would then delete that volume.
func (template *Template) RenameVolumeData(space, renamed *Space, user, renamedUser *User, variables map[string]interface{}) (VolumeDataMap, error) {
	resolve := func(space *Space, user *User) (volumes, paths []specVolume, ordered bool, err error) {
		data, err := ResolveVariables(template.Volumes, template, space, user, variables)
		if err != nil {
			return nil, nil, false, err
		}
		return specVolumes(data)
	}

	// Only the name and the owner differ: any other change, such as to a
	// custom field, is for the next start to act on.
	after := *space
	after.Name = renamed.Name
	after.UserId = renamed.UserId

	oldVolumes, oldPaths, oldOrdered, err := resolve(space, user)
	if err != nil {
		return nil, err
	}
	newVolumes, newPaths, newOrdered, err := resolve(&after, renamedUser)
	if err != nil {
		return nil, err
	}

	result := make(VolumeDataMap, len(space.VolumeData))
	for key, data := range space.VolumeData {
		result[key] = data
	}

	moved := VolumeDataMap{}
	pair := func(before, after []specVolume, ordered bool) error {
		kept := map[string]bool{}
		for _, volume := range after {
			kept[volume.key] = true
		}
		for i, volume := range before {
			data, ok := result[volume.key]
			if !ok {
				continue
			}
			if len(before) != len(after) || !ordered {
				if kept[volume.key] {
					continue
				}
				if !ordered {
					return fmt.Errorf("the template's volumes can't be read in order")
				}
				return fmt.Errorf("the template has a different number of volumes for the new name")
			}
			if volume.namespace != after[i].namespace {
				return fmt.Errorf("volume %q would be in another namespace", volume.key)
			}
			if kept[volume.key] {
				continue
			}

			if data.Id == "" {
				data.Id = volume.key
			}
			// Nomad finds a host volume by its name, not the ID in the spec.
			if data.Type == "host" && data.Id == volume.key {
				data.Id = volume.name
			}
			delete(result, volume.key)
			if _, ok := moved[after[i].key]; ok {
				return fmt.Errorf("two volumes would be named %q", after[i].key)
			}
			moved[after[i].key] = data
		}
		return nil
	}
	if err := pair(oldVolumes, newVolumes, oldOrdered && newOrdered); err != nil {
		return nil, err
	}
	if err := pair(oldPaths, newPaths, true); err != nil {
		return nil, err
	}

	for key, data := range moved {
		if _, ok := result[key]; ok {
			return nil, fmt.Errorf("it already has a volume named %q", key)
		}
		result[key] = data
	}

	return result, nil
}
