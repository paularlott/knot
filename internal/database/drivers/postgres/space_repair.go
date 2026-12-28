package driver_postgres

import (
	"fmt"
	"strings"

	"github.com/paularlott/gossip/hlc"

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
func (db *PostgresDriver) nextUpdatedAt(updatedAt hlc.Timestamp) hlc.Timestamp {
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
func (db *PostgresDriver) spaceRenameBlocked(space *model.Space) string {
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

// spaceNameRepairLock is the advisory lock servers sharing the database take
// so that one at a time repairs names.
const spaceNameRepairLock = 0x6b6e6f74 // "knot"

// liveSpaceName matches the rows, as s, of live spaces and their alt names. The
// alt name rows earlier versions left for deleted spaces aren't marked.
const liveSpaceName = `NOT s.is_deleted AND (s.parent_space_id = '' OR EXISTS (SELECT 1 FROM spaces p WHERE p.space_id = s.parent_space_id AND NOT p.is_deleted))`

// repairSpaceNames finds names of a user that differ only by case, which
// earlier versions allowed, and leaves each with one space. Anything that
// fails is logged and left for the next start.
func (db *PostgresDriver) repairSpaceNames() {
	rows, err := db.connection.Query("SELECT s.user_id, lower(s.name) FROM spaces s WHERE " + liveSpaceName + " GROUP BY s.user_id, lower(s.name) HAVING COUNT(*) > 1 ORDER BY 1, 2")
	if err != nil {
		db.logger.WithError(err).Error("failed to check the space names")
		return
	}
	defer rows.Close()

	var clashes [][2]string
	for rows.Next() {
		var clash [2]string
		if err := rows.Scan(&clash[0], &clash[1]); err != nil {
			db.logger.WithError(err).Error("failed to check the space names")
			return
		}
		clashes = append(clashes, clash)
	}
	if err := rows.Err(); err != nil {
		db.logger.WithError(err).Error("failed to check the space names")
		return
	}

	for _, clash := range clashes {
		if err := db.repairSpaceName(clash[0], clash[1]); err != nil {
			db.logger.WithError(err).Error("failed to repair space name", "user_id", clash[0], "name", clash[1])
		}
	}
}

// repairSpaceName leaves a user's name, given in lower case, with the space it
// leads to, a space's own name coming before an alt name. Other spaces of that
// name are renamed, and the name is removed from those with it as an alt name.
func (db *PostgresDriver) repairSpaceName(userId, name string) error {
	tx, err := db.connection.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Lock out other servers' repairs, then the spaces themselves, whose rows
	// SaveSpace writes before their alt names, and read the names again.
	if _, err := tx.Exec("SELECT pg_advisory_xact_lock(?)", spaceNameRepairLock); err != nil {
		return err
	}
	if _, err := tx.Exec("SELECT space_id FROM spaces WHERE space_id IN (SELECT CASE WHEN parent_space_id = '' THEN space_id ELSE parent_space_id END FROM spaces WHERE user_id = ? AND lower(name) = ?) ORDER BY space_id FOR UPDATE", userId, name); err != nil {
		return err
	}
	rows, err := tx.Query("SELECT s.space_id, s.parent_space_id, s.name FROM spaces s WHERE s.user_id = ? AND lower(s.name) = ? AND "+liveSpaceName+" ORDER BY CASE WHEN s.parent_space_id = '' THEN 0 ELSE 1 END, CASE WHEN s.name = ? THEN 0 ELSE 1 END, s.space_id", userId, name, name)
	if err != nil {
		return err
	}
	defer rows.Close()

	var found []model.Space
	for rows.Next() {
		var row model.Space
		if err := rows.Scan(&row.Id, &row.ParentSpaceId, &row.Name); err != nil {
			return err
		}
		found = append(found, row)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(found) < 2 {
		return nil // already repaired
	}

	holderId := found[0].Id
	if found[0].ParentSpaceId != "" {
		holderId = found[0].ParentSpaceId
	}

	var logs []func()
	for _, row := range found[1:] {
		if row.ParentSpaceId != "" {
			space, err := db.GetSpace(row.ParentSpaceId)
			if err != nil {
				return err
			}
			if _, err := tx.Exec("DELETE FROM spaces WHERE space_id = ?", row.Id); err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE spaces SET updated_at = ? WHERE space_id = ?", db.nextUpdatedAt(space.UpdatedAt), space.Id); err != nil {
				return err
			}
			logs = append(logs, func() {
				db.logger.Warn("removed alternative name already in use", "name", row.Name, "space", space.Name, "space_id", space.Id, "used_by", found[0].Name, "used_by_id", holderId)
			})
			continue
		}

		space, err := db.GetSpace(row.Id)
		if err != nil {
			return err
		}
		if reason := db.spaceRenameBlocked(space); reason != "" {
			logs = append(logs, func() {
				db.logger.Warn("space has the same name as another and must be renamed by hand, as "+reason, "name", row.Name, "space_id", row.Id, "used_by", found[0].Name, "used_by_id", holderId)
			})
			continue
		}

		// Any row with the name counts here, as it does for SaveSpace
		newName := ""
		for n, exists := 1, true; exists; n++ {
			newName = numberedSpaceName(row.Name, n)
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM spaces WHERE user_id=? AND lower(name)=lower(?))", userId, newName).Scan(&exists); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("UPDATE spaces SET name = ?, updated_at = ? WHERE space_id = ?", newName, db.nextUpdatedAt(space.UpdatedAt), row.Id); err != nil {
			return err
		}
		logs = append(logs, func() {
			db.logger.Warn("renamed space with the same name as another", "name", row.Name, "new_name", newName, "space_id", row.Id, "used_by", found[0].Name, "used_by_id", holderId)
		})
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	for _, log := range logs {
		log()
	}
	return nil
}
