package model

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// renameField is something a volume spec can name volumes after which changes
// without the template or the space's custom fields changing.
type renameField struct {
	get func(space *Space, user *User) string
	set func(space *Space, user *User, value string)
}

var renameFields = []renameField{
	{func(s *Space, _ *User) string { return s.Name }, func(s *Space, _ *User, v string) { s.Name = v }},
	{func(_ *Space, u *User) string { return u.Username }, func(_ *Space, u *User, v string) { u.Username = v }},
	{func(_ *Space, u *User) string { return u.Email }, func(_ *Space, u *User, v string) { u.Email = v }},
	{func(_ *Space, u *User) string { return u.Id }, func(_ *Space, u *User, v string) { u.Id = v }},
	{func(_ *Space, u *User) string { return u.Timezone }, func(_ *Space, u *User, v string) { u.Timezone = v }},
	{func(_ *Space, u *User) string { return u.ServicePassword }, func(_ *Space, u *User, v string) { u.ServicePassword = v }},
}

// A marker stands in for a value in a spec, to show where it ends up in the
// names: one for each rename field, and one for custom fields and variables.
const otherMarker = "kn0tq9z"

var markers = regexp.MustCompile(`(?i)kn0tq([0-9])z`)

func fieldMarker(field int) string { return fmt.Sprintf("kn0tq%dz", field) }

// specIdents returns what identifies each volume and path a resolved spec
// names, as volumeIdent does for a space's, in order when ordered is true.
func specIdents(yamlData string) (idents []string, ordered bool, err error) {
	volumes, paths, ordered, err := specVolumes(yamlData)
	if err != nil {
		return nil, false, err
	}
	for _, volume := range volumes {
		idents = append(idents, "volume\x00"+volume.key+"\x00"+volume.namespace)
	}
	for _, path := range paths {
		idents = append(idents, "path\x00"+path.key+"\x00")
	}
	return idents, ordered, nil
}

// volumeIdent identifies a volume or path in a space's volume data.
func volumeIdent(key string, data SpaceVolume) string {
	if data.Type == "path" {
		return "path\x00" + key + "\x00"
	}
	if strings.HasPrefix(data.Namespace, "_") {
		return "volume\x00" + key + "\x00" // a local runtime, which has none
	}
	return "volume\x00" + key + "\x00" + data.Namespace
}

// solveMarker returns the value the markers in pattern stand for, if giving
// them all that value makes pattern into ident. Case may differ, as a template
// can change it.
func solveMarker(pattern, ident string) (string, bool) {
	places := markers.FindAllStringIndex(pattern, -1)
	literal := len(pattern)
	for _, place := range places {
		literal -= place[1] - place[0]
	}
	if len(places) == 0 || len(ident) <= literal || (len(ident)-literal)%len(places) != 0 {
		return "", false
	}
	size := (len(ident) - literal) / len(places)

	value, exact, from, at := "", false, 0, 0
	for _, place := range places {
		text := pattern[from:place[0]]
		if ident[at:at+len(text)] != text {
			return "", false
		}
		at += len(text)
		found := ident[at : at+size]
		if value != "" && !strings.EqualFold(value, found) {
			return "", false
		}
		if marker := pattern[place[0]:place[1]]; value == "" || (!exact && marker == strings.ToLower(marker)) {
			value, exact = found, marker == strings.ToLower(marker)
		}
		at += size
		from = place[1]
	}
	return value, ident[at:] == pattern[from:] && !strings.Contains(value, "\x00")
}

// markedNames matches the names a pattern with markers can give.
func markedNames(pattern string) *regexp.Regexp {
	expr, from := "(?s)^", 0
	for _, place := range markers.FindAllStringIndex(pattern, -1) {
		expr += regexp.QuoteMeta(pattern[from:place[0]])
		if strings.EqualFold(pattern[place[0]:place[1]], otherMarker) {
			expr += "[^\x00]*"
		} else {
			expr += "[^\x00]+"
		}
		from = place[1]
	}
	return regexp.MustCompile(expr + regexp.QuoteMeta(pattern[from:]) + "$")
}

// VolumeRecovery is what RecoverVolumeData found.
type VolumeRecovery struct {
	// Unmatched has the keys of the volumes and paths the space has but its
	// template no longer names, when that is, or may be, due to a rename. It is
	// empty when they are for the start to delete.
	Unmatched []string
	// Unnamed has the keys of all those the template doesn't name, renamed or not.
	Unnamed []string
	// OldSpace and OldUser are the space and its owner as they were when the
	// volumes were named, for RenameVolumeData, and nil when that isn't certain.
	// OldSpace has the space's own volume data map, not a copy.
	OldSpace *Space
	OldUser  *User
}

// RecoverVolumeData finds the volumes a space has under names from before it,
// or its owner, was renamed without its volume data following. It is certain
// only when one former value of one field, put in the template's spec, names
// every volume that is now unmatched and none the space hasn't got.
//
// Otherwise they may still be from a rename, and are taken to be when the
// template could name them for another space or owner, isn't short of a volume it
// names that way for the present one, and is not otherwise how they got their
// names. With the template unchanged since the space last started they also are
// unless a change to a custom field or variable explains them. Kept volumes
// (IsKept) are left out.
func (template *Template) RecoverVolumeData(space *Space, user *User, variables map[string]interface{}) (*VolumeRecovery, error) {
	recovery := &VolumeRecovery{}
	if len(space.VolumeData) == 0 {
		return recovery, nil
	}

	resolve := func(space *Space, user *User, variables map[string]interface{}) ([]string, bool, error) {
		yamlData, err := ResolveVariables(template.Volumes, template, space, user, variables)
		if err != nil {
			return nil, false, err
		}
		return specIdents(yamlData)
	}
	with := func(field int, value string) (*Space, *User) {
		otherSpace, otherUser := *space, *user
		renameFields[field].set(&otherSpace, &otherUser, value)
		return &otherSpace, &otherUser
	}

	current, ordered, err := resolve(space, user, variables)
	if err != nil {
		return nil, err
	}
	has := map[string]bool{}
	var keys, unmatched []string
	for key, data := range space.VolumeData {
		if IsKept(key) {
			continue
		}
		ident := volumeIdent(key, data)
		has[ident] = true
		if !slices.Contains(current, ident) {
			keys = append(keys, key)
			unmatched = append(unmatched, ident)
		}
	}
	if len(unmatched) == 0 {
		return recovery, nil
	}
	slices.Sort(keys)
	recovery.Unnamed = keys

	// Look for the former value.
	type former struct {
		space *Space
		user  *User
		data  VolumeDataMap
	}
	var found []former
	for field := range renameFields {
		markedSpace, markedUser := with(field, fieldMarker(field))
		names, _, err := resolve(markedSpace, markedUser, variables)
		if err != nil {
			continue
		}
		tried := map[string]bool{"": true, renameFields[field].get(space, user): true}
		for _, pattern := range names {
			for _, ident := range unmatched {
				value, ok := solveMarker(pattern, ident)
				if !ok || tried[value] {
					continue
				}
				tried[value] = true

				oldSpace, oldUser := with(field, value)
				old, _, err := resolve(oldSpace, oldUser, variables)
				if err != nil || slices.ContainsFunc(unmatched, func(ident string) bool { return !slices.Contains(old, ident) }) {
					continue
				}
				if slices.ContainsFunc(old, func(ident string) bool { return !has[ident] }) {
					continue
				}
				data, err := template.RenameVolumeData(oldSpace, space, oldUser, user, variables)
				if err != nil {
					// It was this, but they can't be matched.
					data = nil
				}
				if !slices.ContainsFunc(found, func(other former) bool {
					return (other.data == nil) == (data == nil) && maps.Equal(other.data, data)
				}) {
					found = append(found, former{oldSpace, oldUser, data})
				}
			}
		}
	}
	if len(found) > 0 {
		recovery.Unmatched = keys
		if len(found) == 1 && found[0].data != nil {
			recovery.OldSpace, recovery.OldUser = found[0].space, found[0].user
		}
		return recovery, nil
	}

	// Custom fields and variables may have changed too.
	marked := *space
	marked.CustomFields = nil
	for _, field := range template.CustomFields {
		marked.CustomFields = append(marked.CustomFields, SpaceCustomField{Name: field.Name, Value: otherMarker})
	}
	for _, field := range space.CustomFields {
		marked.CustomFields = append(marked.CustomFields, SpaceCustomField{Name: field.Name, Value: otherMarker})
	}
	markedVariables := make(map[string]interface{}, len(variables))
	for name := range variables {
		markedVariables[name] = otherMarker
	}

	// Could the template name it for another space or owner? Not one that has the
	// volume the template names there for the present ones.
	markedUser := *user
	markedSpace := marked
	for field := range renameFields {
		renameFields[field].set(&markedSpace, &markedUser, fieldMarker(field))
	}
	names, namesOrdered, namesErr := resolve(&markedSpace, &markedUser, markedVariables)
	aligned := ordered && namesOrdered && len(names) == len(current)
	namedForAnother := func(ident string) bool {
		if namesErr != nil {
			return true
		}
		for i, pattern := range names {
			if (aligned && has[current[i]]) || !markedNames(pattern).MatchString(ident) {
				continue
			}
			for field := range renameFields {
				value := strings.ToLower(renameFields[field].get(space, user))
				if strings.Contains(strings.ToLower(pattern), fieldMarker(field)) && (value == "" || !strings.Contains(strings.ToLower(ident), value)) {
					return true
				}
			}
		}
		return false
	}

	// With the same template, could another custom field or variable explain it?
	unexplained := func(string) bool { return false }
	if template.Hash != "" && template.Hash == space.TemplateHash {
		names, _, err := resolve(&marked, user, markedVariables)
		unexplained = func(ident string) bool {
			return err != nil || !slices.ContainsFunc(names, func(pattern string) bool { return markedNames(pattern).MatchString(ident) })
		}
	}

	if slices.ContainsFunc(unmatched, func(ident string) bool { return namedForAnother(ident) || unexplained(ident) }) {
		recovery.Unmatched = keys
	}
	return recovery, nil
}
