package driver_redis

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/paularlott/gossip/hlc"
	"github.com/valkey-io/valkey-go"

	"github.com/paularlott/knot/internal/database/model"
)

// maxSpaceNameLen is the longest name validate.Name allows.
const maxSpaceNameLen = 64

// numberedSpaceName returns name with -n added, cut short to fit the limit.
func numberedSpaceName(name string, n int) string {
	suffix := fmt.Sprintf("-%d", n)
	if len(name) > maxSpaceNameLen-len(suffix) {
		name = name[:maxSpaceNameLen-len(suffix)]
	}
	return strings.TrimRight(name, "-") + suffix
}

// nextUpdatedAt returns the current time for a changed record, or just after
// the time it has should that be ahead of this server's clock, and unlike what
// another server repairing the same record gives it: see model.StampAfter.
func (db *RedisDbDriver) nextUpdatedAt(updatedAt hlc.Timestamp) hlc.Timestamp {
	serverId := ""
	if nodeId, err := db.GetCfgValue("node_id"); err == nil {
		serverId = nodeId.Value
	}
	at, err := model.StampAfter(serverId, updatedAt)
	if err != nil {
		return hlc.Now()
	}
	return at
}

// spaceRenameBlocked returns why a space can't be renamed without its user, ""
// when it can. Stacks and pools go by their members' names. A space that has
// been started may keep its data under its name: at the next start one with a
// new name would get new volumes, and those with the old name be deleted.
func (db *RedisDbDriver) spaceRenameBlocked(space *model.Space) string {
	if space.PoolId != "" {
		return "it is a member of a pool"
	}
	if space.StackPrefix != "" && space.Stack != "" {
		return "it belongs to a stack"
	}
	if space.TemplateHash == "" {
		return ""
	}

	template, err := db.GetTemplate(space.TemplateId)
	if err != nil || template == nil {
		return "its template can't be read"
	}
	if template.IsKvmBridged() || template.IsKvmNat() {
		return "its virtual machine is named after it"
	}
	if strings.Contains(template.Volumes, "space.name") || strings.Contains(template.Job, "space.name") {
		return "its template uses the space's name"
	}
	return ""
}

// spaceNameKey is a user's name for a space in lower case, as in the index.
type spaceNameKey struct {
	userId, name string
}

// spaceNameRepairs is what has to change for each name to lead to one space.
type spaceNameRepairs struct {
	index   []spaceNameKey          // names with no index entry, or the wrong one
	holders map[spaceNameKey]string // the space each name is to lead to
	losers  []string                // spaces with a name that leads to another
}

// planSpaceNameRepairs works out the repairs from the live spaces and the name
// index. A main name comes before an alt name, then the space the index has,
// then the oldest. Names the index gives to an unreadable space are left alone.
func planSpaceNameRepairs(spaces []*model.Space, index map[spaceNameKey]string, unreadable map[string]bool) *spaceNameRepairs {
	slices.SortFunc(spaces, func(a, b *model.Space) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), strings.Compare(a.Id, b.Id))
	})

	var keys []spaceNameKey
	names, altNames := map[spaceNameKey][]string{}, map[spaceNameKey][]string{}
	for _, space := range spaces {
		key := spaceNameKey{space.UserId, strings.ToLower(space.Name)}
		names[key] = append(names[key], space.Id)
		keys = append(keys, key)
		for _, altName := range space.AltNames {
			altKey := spaceNameKey{space.UserId, strings.ToLower(altName.Name)}
			altNames[altKey] = append(altNames[altKey], space.Id)
			keys = append(keys, altKey)
		}
	}

	repairs := &spaceNameRepairs{holders: map[spaceNameKey]string{}}
	lost := map[string]bool{}
	for _, key := range keys {
		if _, done := repairs.holders[key]; done || unreadable[index[key]] {
			continue
		}

		claims := names[key]
		if len(claims) == 0 {
			claims = altNames[key]
		}
		holder := claims[0]
		if slices.Contains(claims, index[key]) {
			holder = index[key]
		}
		repairs.holders[key] = holder
		if index[key] != holder {
			repairs.index = append(repairs.index, key)
		}

		for _, id := range slices.Concat(names[key], altNames[key]) {
			if id != holder && !lost[id] {
				lost[id] = true
				repairs.losers = append(repairs.losers, id)
			}
		}
	}

	return repairs
}

// repairSpaceNames puts right what earlier versions left behind: names missing
// from the index are added, and of the spaces with the same name all but one
// lose it. Anything that fails is logged and left for the next start.
func (db *RedisDbDriver) repairSpaceNames() {
	spaces, index, unreadable, err := db.readSpaceNames()
	if err != nil {
		db.logger.WithError(err).Error("failed to read the space names to check")
		return
	}

	repairs := planSpaceNameRepairs(spaces, index, unreadable)
	indexed := 0
	for _, key := range repairs.index {
		done, err := db.repairNameEntry(key, repairs.holders[key])
		if err != nil {
			db.logger.WithError(err).Error("failed to repair space name", "name", key.name, "space_id", repairs.holders[key])
		} else if done {
			indexed++
		}
	}
	if indexed > 0 {
		db.logger.Info("repaired the index of space names", "names", indexed)
	}

	for _, id := range repairs.losers {
		if err := db.repairSpace(id, repairs.holders); err != nil {
			db.logger.WithError(err).Error("failed to repair the names of space", "space_id", id)
		}
	}
}

// repairNameEntry points a name in the index at a space, if that still has it
// and no other space has a better claim.
func (db *RedisDbDriver) repairNameEntry(key spaceNameKey, id string) (bool, error) {
	if err := db.mutexLock(); err != nil {
		return false, err
	}
	defer db.mutexUnlock()

	space, err := db.GetSpace(id)
	if errors.Is(err, errSpaceNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if space.UserId != key.userId || !spaceHasName(space, key.name) {
		return false, nil
	}

	holder, err := db.nameHolder(key.userId, key.name, id)
	if err != nil {
		return false, err
	}
	if holder != nil && (!strings.EqualFold(space.Name, key.name) || strings.EqualFold(holder.Name, key.name)) {
		return false, nil
	}

	err = db.set(context.Background(), fmt.Sprintf("%sSpacesByUserIdByName:%s:%s", db.prefix, key.userId, key.name), id, 0)
	return err == nil, err
}

// repairSpace drops a space's alt names that lead to another space, and gives
// it a new name if its own does. used holds the names already in use.
func (db *RedisDbDriver) repairSpace(id string, used map[spaceNameKey]string) error {
	if err := db.mutexLock(); err != nil {
		return err
	}
	defer db.mutexUnlock()

	space, err := db.GetSpace(id)
	if errors.Is(err, errSpaceNotFound) || (err == nil && space.IsDeleted) {
		return nil
	}
	if err != nil {
		return err
	}

	oldName := space.Name
	nameHolder, err := db.nameHolder(space.UserId, oldName, id)
	if err != nil {
		return err
	}
	if nameHolder != nil {
		if reason := db.spaceRenameBlocked(space); reason != "" {
			db.logger.Warn("space has the same name as another and must be renamed by hand, as "+reason, "name", oldName, "space_id", id, "used_by", nameHolder.Name, "used_by_id", nameHolder.Id)
			nameHolder = nil
		}
	}
	for n := 1; nameHolder != nil; n++ {
		name := numberedSpaceName(oldName, n)
		key := spaceNameKey{space.UserId, strings.ToLower(name)}
		if _, ok := used[key]; ok {
			continue
		}
		holder, err := db.nameHolder(space.UserId, name, id)
		if err != nil {
			return err
		}
		if holder == nil {
			used[key] = id
			space.Name = name
			break
		}
	}

	kept := make([]model.AltNameEntry, 0, len(space.AltNames))
	var lost []lostAltName
	for _, altName := range space.AltNames {
		holder, err := db.nameHolder(space.UserId, altName.Name, id)
		if err != nil {
			return err
		}
		if holder == nil {
			kept = append(kept, altName)
		} else {
			lost = append(lost, lostAltName{name: altName.Name, holder: holder})
		}
	}

	if nameHolder == nil && len(lost) == 0 {
		return nil
	}

	space.AltNames = kept
	space.UpdatedAt = db.nextUpdatedAt(space.UpdatedAt)
	if err := db.saveSpaceLocked(space, []string{"Name", "AltNames", "UpdatedAt"}); err != nil {
		return err
	}

	if nameHolder != nil {
		db.logger.Warn("renamed space with the same name as another", "name", oldName, "new_name", space.Name, "space_id", id, "used_by", nameHolder.Name, "used_by_id", nameHolder.Id)
	}
	for _, l := range lost {
		db.logger.Warn("removed alternative name in use by another space", "name", l.name, "space", space.Name, "space_id", id, "used_by", l.holder.Name, "used_by_id", l.holder.Id)
	}
	return nil
}

// readSpaceNames returns the live spaces, the name index and the IDs of any
// spaces that can't be read. Other servers may be changing them, so what it
// returns is only a guide to what to look at under the lock.
func (db *RedisDbDriver) readSpaceNames() ([]*model.Space, map[spaceNameKey]string, map[string]bool, error) {
	var spaces []*model.Space
	index := map[spaceNameKey]string{}
	unreadable := map[string]bool{}

	err := db.scanValues(db.prefix+"Spaces:", func(id, value string) error {
		space := &model.Space{}
		if err := json.Unmarshal([]byte(value), space); err != nil {
			unreadable[id] = true
			db.logger.WithError(err).Error("failed to read space to check its names", "space_id", id)
		} else if !space.IsDeleted {
			spaces = append(spaces, space)
		}
		return nil
	})
	if err != nil {
		return nil, nil, nil, err
	}

	err = db.scanValues(db.prefix+"SpacesByUserIdByName:", func(key, value string) error {
		userId, name, _ := strings.Cut(key, ":")
		index[spaceNameKey{userId, name}] = value
		return nil
	})
	return spaces, index, unreadable, err
}

// scanValues calls fn with each key that has the prefix, less the prefix, and
// its value, reading the values in batches.
func (db *RedisDbDriver) scanValues(prefix string, fn func(key, value string) error) error {
	ctx := context.Background()
	iter := db.scan(ctx, prefix+"*")
	if err := iter.Err(); err != nil {
		return err
	}

	// A scan can return a key more than once
	keys := slices.Clone(iter.keys)
	slices.Sort(keys)
	for batch := range slices.Chunk(slices.Compact(keys), 500) {
		cmds := make([]valkey.Completed, 0, len(batch))
		for _, key := range batch {
			cmds = append(cmds, db.connection.B().Get().Key(key).Build())
		}
		for i, resp := range db.connection.DoMulti(ctx, cmds...) {
			value, err := resp.ToString()
			if errors.Is(err, valkey.Nil) {
				continue // deleted since the scan
			}
			if err != nil {
				return err
			}
			if err := fn(strings.TrimPrefix(batch[i], prefix), value); err != nil {
				return err
			}
		}
	}
	return nil
}
