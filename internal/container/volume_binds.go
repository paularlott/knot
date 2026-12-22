package container

import (
	"fmt"
	"strings"

	"github.com/paularlott/knot/internal/database/model"
)

func ValidateManagedVolumeBinds(binds []string, volumeData model.VolumeDataMap) error {
	for _, bind := range binds {
		parts := strings.SplitN(bind, ":", 2)
		if len(parts) != 2 {
			continue
		}

		source := strings.TrimSpace(parts[0])
		if source == "" || strings.HasPrefix(source, "/") || strings.HasPrefix(source, ".") || strings.HasPrefix(source, "~") {
			continue
		}
		if _, ok := volumeData[source]; ok {
			continue
		}

		return fmt.Errorf("volume bind %q references undeclared named volume %q; add it to template volumes or use a host path", bind, source)
	}

	return nil
}

// ResolveManagedPathBinds gives the binds their real sources: a managed path or
// a volume the template names becomes the one the space has under that name.
func ResolveManagedPathBinds(binds []string, volumeData model.VolumeDataMap) []string {
	resolved := make([]string, 0, len(binds))
	for _, bind := range binds {
		parts := strings.SplitN(bind, ":", 2)
		if len(parts) != 2 {
			resolved = append(resolved, bind)
			continue
		}

		source := strings.TrimSpace(parts[0])
		if data, ok := volumeData[source]; ok && data.Type != ManagedPathType {
			if real := data.RealName(source); real != source {
				bind = real + ":" + parts[1]
			}
		} else if path, ok := ResolveManagedPathSource(source, volumeData); ok {
			bind = path + ":" + parts[1]
		}

		resolved = append(resolved, bind)
	}

	return resolved
}

// ResolveManagedPathSource returns the real path of a managed path, or of a
// path inside one a renamed space has kept, and whether source is either.
func ResolveManagedPathSource(source string, volumeData model.VolumeDataMap) (string, bool) {
	if data, ok := volumeData[source]; ok && data.Type == ManagedPathType {
		return data.RealName(source), true
	}

	inside, path := "", ""
	for key, data := range volumeData {
		if data.Type == ManagedPathType && isRenamed(key, data) && len(key) > len(inside) && strings.HasPrefix(source, strings.TrimSuffix(key, "/")+"/") {
			inside, path = key, data.Id+source[len(strings.TrimSuffix(key, "/")):]
		}
	}
	return path, inside != ""
}
