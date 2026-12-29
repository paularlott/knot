package database

import (
	"errors"
	"fmt"
	"hash/fnv"
	"reflect"
	"slices"
	"sync"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/database/model"
)

// serverId is this server's node ID.
var serverId string

// ErrNewerHeld is a record not merged as the version held by now is later: one
// saved since the merge read those it goes by.
var ErrNewerHeld = errors.New("a later version is held")

// StampAfter is the stamp of a change made here to a record stamped held, for
// what isn't saved through GetInstance, which sees to it itself: see
// model.StampAfter.
func StampAfter(held hlc.Timestamp) hlc.Timestamp {
	at, err := model.StampAfter(serverId, held)
	if err != nil {
		return hlc.Now()
	}
	return at
}

// stampingDriver has every change made on this server stamped later than the
// version it replaces. Servers keep the later of two versions, so one stamped
// by this server's clock alone would be undone, here and everywhere, if the
// version it replaces came from a server whose clock is ahead.
//
// It is done as a record is saved, the one place all changes pass, against the
// version held then. The caller's record is given the stamp, as it is what the
// caller goes on to gossip. TestEverySaveIsStamped fails if a kind of record
// is added and missed.
type stampingDriver struct {
	*cachingDriver
	locks *recordLocks
	mode  saveMode
}

type saveMode int

const (
	saveChange saveMode = iota // a change made here: see GetInstance
	saveMerged                 // see GetMergeInstance
	saveAsIs                   // see GetAsIsInstance
)

// recordLocks are held, by a record's ID, from reading the version held until
// the one replacing it is saved: a merge between the two could store a later
// version than the one read.
type recordLocks [64]sync.Mutex

func (l *recordLocks) of(id string) *sync.Mutex {
	h := fnv.New32a()
	h.Write([]byte(id))
	return &l[h.Sum32()%uint32(len(l))]
}

func updatedAt(record any) *hlc.Timestamp {
	return reflect.ValueOf(record).Elem().FieldByName("UpdatedAt").Addr().Interface().(*hlc.Timestamp)
}

// saveStamped saves a record, stamped later than the version get returns. A
// save of some fields that leaves out UpdatedAt isn't a change to tell other
// servers of, and the record isn't given a stamp; MySQL and PostgreSQL still
// store the one a space comes with. A merged record isn't saved over a later
// version.
func saveStamped[T any](d *stampingDriver, record *T, id string, updateFields []string, get func(id string) (*T, error), save func() error) error {
	lock := d.locks.of(id)
	lock.Lock()
	defer lock.Unlock()

	if d.mode != saveAsIs && (len(updateFields) == 0 || slices.Contains(updateFields, "UpdatedAt")) {
		held, err := get(id)
		if err != nil && !IsNotFound(err) {
			return fmt.Errorf("reading the version to replace: %w", err)
		}
		if err == nil && held != nil {
			if d.mode == saveMerged {
				if laterThan(held, record) {
					return ErrNewerHeld
				}
			} else if at, heldAt := updatedAt(record), *updatedAt(held); !at.After(heldAt) {
				if *at, err = model.StampAfter(serverId, heldAt); err != nil {
					return err
				}
			}
		}
	}
	return save()
}

// laterThan reports whether the version held stands against a merged one. One
// with its stamp doesn't: that a merge saves only when it means to, as what a
// leaf is sent can change without the stamp.
func laterThan(held, merged any) bool {
	if response, ok := held.(*model.Response); ok { // cancelled or deleted wins whatever the stamps
		return response.Supersedes(merged.(*model.Response))
	}
	return updatedAt(held).After(*updatedAt(merged))
}

func (d *stampingDriver) SaveUser(user *model.User, updateFields []string) error {
	return saveStamped(d, user, user.Id, updateFields, d.cachingDriver.GetUser, func() error { return d.cachingDriver.SaveUser(user, updateFields) })
}

func (d *stampingDriver) SaveToken(token *model.Token) error {
	return saveStamped(d, token, token.Id, nil, d.cachingDriver.GetToken, func() error { return d.cachingDriver.SaveToken(token) })
}

// SaveSpace has what was last asked of a Nomad space outlive the save of a copy
// read before that: see model.Space.TakeAsked. The caller's copy is given it
// too, which would otherwise undo it on the servers it is gossiped to.
func (d *stampingDriver) SaveSpace(space *model.Space, updateFields []string) error {
	get := func(id string) (*model.Space, error) {
		held, err := d.cachingDriver.GetSpace(id)
		if err == nil && held != nil {
			space.TakeAsked(held)
		}
		return held, err
	}
	return saveStamped(d, space, space.Id, updateFields, get, func() error { return d.cachingDriver.SaveSpace(space, updateFields) })
}

func (d *stampingDriver) SaveSpaceUsageSample(sample *model.SpaceUsageSample) error {
	return saveStamped(d, sample, sample.Id, nil, d.cachingDriver.GetSpaceUsageSample, func() error { return d.cachingDriver.SaveSpaceUsageSample(sample) })
}

func (d *stampingDriver) SavePoolDefinition(pool *model.PoolDefinition, updateFields []string) error {
	return saveStamped(d, pool, pool.Id, updateFields, d.cachingDriver.GetPoolDefinition, func() error { return d.cachingDriver.SavePoolDefinition(pool, updateFields) })
}

func (d *stampingDriver) SaveTemplate(template *model.Template, updateFields []string) error {
	return saveStamped(d, template, template.Id, updateFields, d.cachingDriver.GetTemplate, func() error { return d.cachingDriver.SaveTemplate(template, updateFields) })
}

func (d *stampingDriver) SaveScript(script *model.Script, updateFields []string) error {
	return saveStamped(d, script, script.Id, updateFields, d.cachingDriver.GetScript, func() error { return d.cachingDriver.SaveScript(script, updateFields) })
}

func (d *stampingDriver) SaveEventSink(sink *model.EventSink, updateFields []string) error {
	return saveStamped(d, sink, sink.Id, updateFields, d.cachingDriver.GetEventSink, func() error { return d.cachingDriver.SaveEventSink(sink, updateFields) })
}

func (d *stampingDriver) SaveSkill(skill *model.Skill, updateFields []string) error {
	return saveStamped(d, skill, skill.Id, updateFields, d.cachingDriver.GetSkill, func() error { return d.cachingDriver.SaveSkill(skill, updateFields) })
}

func (d *stampingDriver) SaveCommand(command *model.Command, updateFields []string) error {
	return saveStamped(d, command, command.Id, updateFields, d.cachingDriver.GetCommand, func() error { return d.cachingDriver.SaveCommand(command, updateFields) })
}

func (d *stampingDriver) SaveMCPServer(server *model.MCPServer, updateFields []string) error {
	return saveStamped(d, server, server.Id, updateFields, d.cachingDriver.GetMCPServer, func() error { return d.cachingDriver.SaveMCPServer(server, updateFields) })
}

func (d *stampingDriver) SaveConversation(conv *model.Conversation) error {
	get := func(id string) (*model.Conversation, error) { return d.cachingDriver.GetConversation(conv.UserId, id) }
	return saveStamped(d, conv, conv.Id, nil, get, func() error { return d.cachingDriver.SaveConversation(conv) })
}

func (d *stampingDriver) SaveGroup(group *model.Group) error {
	return saveStamped(d, group, group.Id, nil, d.cachingDriver.GetGroup, func() error { return d.cachingDriver.SaveGroup(group) })
}

func (d *stampingDriver) SaveResponse(response *model.Response) error {
	return saveStamped(d, response, response.Id, nil, d.cachingDriver.GetResponse, func() error { return d.cachingDriver.SaveResponse(response) })
}

func (d *stampingDriver) SaveTemplateVar(variable *model.TemplateVar) error {
	return saveStamped(d, variable, variable.Id, nil, d.cachingDriver.GetTemplateVar, func() error { return d.cachingDriver.SaveTemplateVar(variable) })
}

func (d *stampingDriver) SaveVolume(volume *model.Volume, updateFields []string) error {
	return saveStamped(d, volume, volume.Id, updateFields, d.cachingDriver.GetVolume, func() error { return d.cachingDriver.SaveVolume(volume, updateFields) })
}

func (d *stampingDriver) SaveRole(role *model.Role) error {
	return saveStamped(d, role, role.Id, nil, d.cachingDriver.GetRole, func() error { return d.cachingDriver.SaveRole(role) })
}

func (d *stampingDriver) SaveStackDefinition(def *model.StackDefinition, updateFields []string) error {
	return saveStamped(d, def, def.Id, updateFields, d.cachingDriver.GetStackDefinition, func() error { return d.cachingDriver.SaveStackDefinition(def, updateFields) })
}
