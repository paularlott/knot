package cluster

import (
	"errors"
	"slices"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// A leaf belongs to one user, and is sent only what that user may see. The
// functions here turn a record into the copy for a leaf: the record itself, or
// when it is deleted or not for this user a tombstone, holding just what the
// leaf needs to remove it. None of them changes the record it is given.

// leafPayload returns the copies of a list of records to send to user's leaf,
// or nil if there is nothing to send. A type it doesn't know is never sent.
// systemScripts are the ids of the scripts the user's templates run.
func leafPayload(user *model.User, systemScripts map[string]bool, payload interface{}) interface{} {
	switch records := payload.(type) {
	case *[]*model.Group:
		return leafRecords(user, *records, leafGroup)
	case *[]*model.Role:
		return leafRecords(user, *records, leafRole)
	case *[]*model.Template:
		return leafRecords(user, *records, leafTemplate)
	case *[]*model.TemplateVar:
		return leafRecords(user, *records, leafTemplateVar)
	case *[]*model.Script:
		return leafRecords(user, *records, func(user *model.User, script *model.Script) *model.Script {
			return leafScript(user, systemScripts, script)
		})
	case *[]*model.Skill:
		return leafRecords(user, *records, leafSkill)
	case *[]*model.Command:
		return leafRecords(user, *records, leafCommand)
	case *[]*model.StackDefinition:
		return leafRecords(user, *records, leafStackDefinition)
	case *[]*model.EventSink:
		return leafRecords(user, *records, leafEventSink)
	case *[]*model.Response:
		return leafRecords(user, *records, leafResponse)
	}
	return nil
}

func leafRecords[T any](user *model.User, records []*T, view func(*model.User, *T) *T) interface{} {
	out := make([]*T, 0, len(records))
	for _, record := range records {
		if v := view(user, record); v != nil {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return &out
}

// leafVisible reports whether user sees a record on a leaf: their own, or a
// global one open to everyone or to one of their groups. ownerId is "" for a
// global record. Zones, which decide where a record is used, are the caller's.
func leafVisible(user *model.User, ownerId string, groups []string) bool {
	if ownerId != "" {
		return ownerId == user.Id
	}
	return len(groups) == 0 || user.HasAnyGroup(&groups)
}

// leafGroup: every signed in user can list the groups, but not see the names
// an identity provider gives them.
func leafGroup(_ *model.User, group *model.Group) *model.Group {
	if group.IsDeleted {
		return &model.Group{Id: group.Id, Name: group.Id, IsDeleted: true, CreatedAt: group.CreatedAt, UpdatedAt: group.UpdatedAt}
	}
	view := *group
	view.ExternalName = ""
	return &view
}

// leafRole: a user sees the permissions of the roles they hold, no others.
func leafRole(user *model.User, role *model.Role) *model.Role {
	if role.IsDeleted || !slices.Contains(user.Roles, role.Id) {
		return &model.Role{Id: role.Id, Name: role.Id, IsDeleted: true, CreatedAt: role.CreatedAt, UpdatedAt: role.UpdatedAt}
	}
	view := *role
	view.ExternalName = ""
	return &view
}

// leafUser: the leaf signs its user in, so it gets their whole record until
// they are deleted.
func leafUser(user *model.User) *model.User {
	if user.IsDeleted {
		return &model.User{Id: user.Id, Username: user.Username, Email: user.Email, IsDeleted: true, CreatedAt: user.CreatedAt, UpdatedAt: user.UpdatedAt}
	}
	return user
}

func leafTemplate(user *model.User, template *model.Template) *model.Template {
	if !template.IsDeleted && template.IsValidForZone(model.LeafNodeZone) && leafVisible(user, "", template.Groups) {
		return template
	}
	return &model.Template{Id: template.Id, Name: template.Id, IsDeleted: true, CreatedAt: template.CreatedAt, UpdatedAt: template.UpdatedAt}
}

// leafSystemScripts returns the ids of the scripts run by the templates that
// user's leaf is sent.
func leafSystemScripts(user *model.User, templates []*model.Template) map[string]bool {
	ids := map[string]bool{}
	for _, template := range templates {
		if leafTemplate(user, template).IsDeleted {
			continue
		}
		for _, id := range []string{template.StartupScriptId, template.ShutdownScriptId} {
			if id != "" {
				ids[id] = true
			}
		}
	}
	return ids
}

// leafTemplateVar: variables have no groups. Protected ones are sent in clear,
// as the leaf needs them to start spaces.
func leafTemplateVar(_ *model.User, templateVar *model.TemplateVar) *model.TemplateVar {
	inZone := len(templateVar.Zones) == 0 || slices.Contains(templateVar.Zones, model.LeafNodeZone)
	if !templateVar.IsDeleted && !templateVar.Restricted && !templateVar.Local && inZone {
		return templateVar
	}
	return &model.TemplateVar{Id: templateVar.Id, Name: templateVar.Id, IsDeleted: true, CreatedAt: templateVar.CreatedAt, UpdatedAt: templateVar.UpdatedAt}
}

// leafScript: a script the user can't see is still sent if one of their
// templates runs it, as knot runs those whoever the space belongs to. It goes
// without its name, description and type, so it isn't found as a script, library
// or tool, and with its owner, groups and zones, so it stays refused by id.
func leafScript(user *model.User, systemScripts map[string]bool, script *model.Script) *model.Script {
	if !script.IsDeleted && script.IsValidForZone(model.LeafNodeZone) && leafVisible(user, script.UserId, script.Groups) {
		return script
	}
	if !script.IsDeleted && systemScripts[script.Id] {
		return &model.Script{
			Id: script.Id, Name: script.Id, UserId: script.UserId, Groups: script.Groups, Zones: script.Zones,
			Content: script.Content, Active: script.Active, ScriptType: "script",
			CreatedAt: script.CreatedAt, UpdatedAt: script.UpdatedAt,
		}
	}
	return &model.Script{Id: script.Id, Name: script.Id, IsDeleted: true, CreatedAt: script.CreatedAt, UpdatedAt: script.UpdatedAt}
}

func leafSkill(user *model.User, skill *model.Skill) *model.Skill {
	if !skill.IsDeleted && skill.IsValidForZone(model.LeafNodeZone) && leafVisible(user, skill.UserId, skill.Groups) {
		return skill
	}
	return &model.Skill{Id: skill.Id, Name: skill.Id, IsDeleted: true, CreatedAt: skill.CreatedAt, UpdatedAt: skill.UpdatedAt}
}

func leafCommand(user *model.User, command *model.Command) *model.Command {
	if !command.IsDeleted && command.IsValidForZone(model.LeafNodeZone) && leafVisible(user, command.UserId, command.Groups) {
		return command
	}
	return &model.Command{Id: command.Id, Name: command.Id, IsDeleted: true, CreatedAt: command.CreatedAt, UpdatedAt: command.UpdatedAt}
}

func leafStackDefinition(user *model.User, def *model.StackDefinition) *model.StackDefinition {
	if !def.IsDeleted && def.IsValidForZone(model.LeafNodeZone) && leafVisible(user, def.UserId, def.Groups) {
		return def
	}
	return &model.StackDefinition{Id: def.Id, Name: def.Id, IsDeleted: true, CreatedAt: def.CreatedAt, UpdatedAt: def.UpdatedAt}
}

// leafSeesGlobalSinks reports whether user may see the global event sinks,
// whose webhook secrets only their managers can read.
func leafSeesGlobalSinks(user *model.User) bool {
	return user.HasPermission(model.PermissionManageGlobalEvents)
}

func leafEventSink(user *model.User, sink *model.EventSink) *model.EventSink {
	if !sink.IsDeleted && (sink.UserId == user.Id || (sink.IsGlobalSink() && leafSeesGlobalSinks(user))) {
		return sink
	}
	return &model.EventSink{Id: sink.Id, Name: sink.Id, IsDeleted: true, CreatedAt: sink.CreatedAt, UpdatedAt: sink.UpdatedAt}
}

// leafResponse: a leaf doesn't store responses, so there is nothing to remove
// when one isn't its user's.
func leafResponse(user *model.User, response *model.Response) *model.Response {
	if response.UserId != user.Id {
		return nil
	}
	if response.IsDeleted {
		return &model.Response{Id: response.Id, UserId: response.UserId, IsDeleted: true, CreatedAt: response.CreatedAt, UpdatedAt: response.UpdatedAt}
	}
	return response
}

// supersedes reports whether a received copy of a record replaces the local
// one: when it is newer or, on a leaf, when the origin withholds or gives back
// a record that didn't itself change, as when its user joins or leaves a group.
func supersedes(at, localAt hlc.Timestamp, deleted, localDeleted bool) bool {
	return at.After(localAt) || (at == localAt && deleted != localDeleted && config.GetServerConfig().LeafNode)
}

// mergeFailed logs that a received record wasn't stored. That a later version
// had been by then is no fault.
func (c *Cluster) mergeFailed(err error, message string, keysAndValues ...any) {
	logger := c.logger.WithError(err)
	if errors.Is(err, database.ErrNewerHeld) {
		logger.Debug(message, keysAndValues...)
	} else {
		logger.Error(message, keysAndValues...)
	}
}
