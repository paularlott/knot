package database

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/paularlott/knot/internal/database/model"
)

// pausedDriver holds up the first of its reads made once hold is set, between
// reading the data and returning it, and counts them all.
type pausedDriver struct {
	*countingDriver // which passes tokens and groups to a tokenDriver
	users           map[string]*model.User

	hold       bool
	read, goOn chan struct{}
	reads      int
}

func newPausedDriver() *pausedDriver {
	d := &pausedDriver{countingDriver: newCountingDriver(), users: map[string]*model.User{}, read: make(chan struct{}), goOn: make(chan struct{})}
	d.DbDriver = &tokenDriver{
		tokens: map[string][]*model.Token{"u1": {{Id: "k1", UserId: "u1", Name: "old"}}},
		groups: []*model.Group{{Id: "g1", Name: "old"}},
	}
	d.templates["t1"] = testTemplate("t1", "old")
	d.spaces["s1"] = &model.Space{Id: "s1", PoolId: "p1", Name: "old"}
	d.poolsByName["u1/pool"] = &model.PoolDefinition{Id: "p1", CreatedUserId: "u1", Name: "pool", TemplateId: "old"}
	d.users["u1"] = &model.User{Id: "u1", Username: "ann", Active: true}
	return d
}

// after returns what a read got, once it may.
func after[T any](d *pausedDriver, v T, err error) (T, error) {
	d.reads++
	if d.hold {
		d.hold = false
		close(d.read)
		<-d.goOn
	}
	return v, err
}

func (d *pausedDriver) GetTemplate(id string) (*model.Template, error) {
	v, err := d.countingDriver.GetTemplate(id)
	return after(d, v, err)
}

func (d *pausedDriver) GetTemplateByName(name string) (*model.Template, error) {
	v, err := d.countingDriver.GetTemplateByName(name)
	return after(d, v, err)
}

func (d *pausedDriver) GetTemplates() ([]*model.Template, error) {
	var v []*model.Template
	for _, t := range d.templates {
		v = append(v, t)
	}
	return after(d, v, nil)
}

func (d *pausedDriver) GetSpacesByPoolId(poolId string) ([]*model.Space, error) {
	v, err := d.countingDriver.GetSpacesByPoolId(poolId)
	return after(d, v, err)
}

func (d *pausedDriver) GetPoolDefinitionByName(userId, name string) (*model.PoolDefinition, error) {
	v, err := d.countingDriver.GetPoolDefinitionByName(userId, name)
	return after(d, v, err)
}

func (d *pausedDriver) GetUser(id string) (*model.User, error) {
	return after(d, d.users[id], nil)
}

func (d *pausedDriver) GetUserByUsername(username string) (*model.User, error) {
	for _, u := range d.users {
		if u.Username == username {
			return after(d, u, nil)
		}
	}
	return after[*model.User](d, nil, nil)
}

var errAfterWrite = errors.New("failed once it was written")

func (d *pausedDriver) SaveUser(user *model.User, updateFields []string) error {
	d.users[user.Id] = copyUser(user)
	if user.Email == "fails" {
		return errAfterWrite
	}
	return nil
}

func (d *pausedDriver) DeleteUser(user *model.User) error {
	delete(d.users, user.Id)
	return nil
}

func (d *pausedDriver) GetTokensForUser(userId string) ([]*model.Token, error) {
	v, err := d.DbDriver.GetTokensForUser(userId)
	return after(d, v, err)
}

func (d *pausedDriver) GetToken(id string) (*model.Token, error) {
	v, err := d.DbDriver.GetToken(id)
	return after(d, v, err)
}

func (d *pausedDriver) GetGroups() ([]*model.Group, error) {
	v, err := d.DbDriver.GetGroups()
	return after(d, v, err)
}

// during makes a read which, having read the database, waits for the writes.
func during(d *cachingDriver, inner *pausedDriver, read func(*cachingDriver) string, writes ...func(*cachingDriver)) {
	inner.hold = true
	done := make(chan struct{})
	go func() {
		defer close(done)
		read(d)
	}()
	<-inner.read
	for _, write := range writes {
		write(d)
	}
	close(inner.goOn)
	<-done
}

// one and many describe what a read got.
func one[T any](v *T, err error, describe func(*T) string) string {
	if err != nil || v == nil {
		return "none"
	}
	return describe(v)
}

func many[T any](v []*T, err error, describe func(*T) string) string {
	if err != nil {
		return "none"
	}
	out := []string{}
	for _, e := range v {
		out = append(out, describe(e))
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

func describeTemplate(t *model.Template) string { return t.Id + " " + t.Name }
func describeSpace(s *model.Space) string       { return s.Id + " " + s.Name }
func describeUser(u *model.User) string {
	return fmt.Sprint(u.Id, " ", u.Username, " active ", u.Active)
}
func describeToken(k *model.Token) string { return k.Id + " " + k.Name }
func describeGroup(g *model.Group) string { return g.Id + " " + g.Name }

// cachedKinds holds each kind of record's cached reads, which report what they
// got, and what changes the records.
var cachedKinds = []struct {
	name   string
	reads  map[string]func(*cachingDriver) string
	writes map[string]func(*cachingDriver)
}{
	{
		"templates",
		map[string]func(*cachingDriver) string{
			"by id": func(d *cachingDriver) string { t, err := d.GetTemplate("t1"); return one(t, err, describeTemplate) },
			"by old name": func(d *cachingDriver) string {
				t, err := d.GetTemplateByName("old")
				return one(t, err, describeTemplate)
			},
			"all": func(d *cachingDriver) string { t, err := d.GetTemplates(); return many(t, err, describeTemplate) },
		},
		map[string]func(*cachingDriver){
			"renamed": func(d *cachingDriver) { d.SaveTemplate(testTemplate("t1", "new"), nil) },
			"added":   func(d *cachingDriver) { d.SaveTemplate(testTemplate("t2", "other"), nil) },
			"deleted": func(d *cachingDriver) { d.DeleteTemplate(testTemplate("t1", "old")) },
		},
	},
	{
		"pool members",
		map[string]func(*cachingDriver) string{
			"by pool": func(d *cachingDriver) string { s, err := d.GetSpacesByPoolId("p1"); return many(s, err, describeSpace) },
		},
		map[string]func(*cachingDriver){
			"changed": func(d *cachingDriver) { d.SaveSpace(&model.Space{Id: "s1", PoolId: "p1", Name: "new"}, nil) },
			"added":   func(d *cachingDriver) { d.SaveSpace(&model.Space{Id: "s2", PoolId: "p1", Name: "other"}, nil) },
			"moved":   func(d *cachingDriver) { d.SaveSpace(&model.Space{Id: "s1", PoolId: "p2", Name: "old"}, nil) },
			"deleted": func(d *cachingDriver) { d.DeleteSpace(&model.Space{Id: "s1"}) },
		},
	},
	{
		"pool definitions",
		map[string]func(*cachingDriver) string{
			"by name": func(d *cachingDriver) string {
				p, err := d.GetPoolDefinitionByName("u1", "pool")
				return one(p, err, func(p *model.PoolDefinition) string { return p.Id + " " + p.TemplateId })
			},
		},
		map[string]func(*cachingDriver){
			"changed": func(d *cachingDriver) {
				d.SavePoolDefinition(&model.PoolDefinition{Id: "p1", CreatedUserId: "u1", Name: "pool", TemplateId: "new"}, nil)
			},
			"deleted": func(d *cachingDriver) {
				d.DeletePoolDefinition(&model.PoolDefinition{Id: "p1", CreatedUserId: "u1", Name: "pool"})
			},
		},
	},
	{
		"users",
		map[string]func(*cachingDriver) string{
			"by id":           func(d *cachingDriver) string { u, err := d.GetUser("u1"); return one(u, err, describeUser) },
			"by old username": func(d *cachingDriver) string { u, err := d.GetUserByUsername("ann"); return one(u, err, describeUser) },
		},
		map[string]func(*cachingDriver){
			"disabled": func(d *cachingDriver) { d.SaveUser(&model.User{Id: "u1", Username: "ann"}, nil) },
			"disabled, with an error": func(d *cachingDriver) {
				d.SaveUser(&model.User{Id: "u1", Username: "ann", Email: "fails"}, nil)
			},
			"renamed": func(d *cachingDriver) { d.SaveUser(&model.User{Id: "u1", Username: "bob", Active: true}, nil) },
			"deleted": func(d *cachingDriver) { d.DeleteUser(&model.User{Id: "u1"}) },
		},
	},
	{
		"tokens",
		map[string]func(*cachingDriver) string{
			"by id":   func(d *cachingDriver) string { k, err := d.GetToken("k1"); return one(k, err, describeToken) },
			"by user": func(d *cachingDriver) string { k, err := d.GetTokensForUser("u1"); return many(k, err, describeToken) },
		},
		map[string]func(*cachingDriver){
			"changed": func(d *cachingDriver) { d.SaveToken(&model.Token{Id: "k1", UserId: "u1", Name: "new"}) },
			"deleted": func(d *cachingDriver) { d.DeleteToken(&model.Token{Id: "k1", UserId: "u1"}) },
			"deleted by another server": func(d *cachingDriver) {
				d.DbDriver.DeleteToken(&model.Token{Id: "k1", UserId: "u1"})
				d.InvalidateTokens("u1")
			},
		},
	},
	{
		"groups",
		map[string]func(*cachingDriver) string{
			"all": func(d *cachingDriver) string { g, err := d.GetGroups(); return many(g, err, describeGroup) },
		},
		map[string]func(*cachingDriver){
			"changed": func(d *cachingDriver) { d.SaveGroup(&model.Group{Id: "g1", Name: "new"}) },
			"deleted": func(d *cachingDriver) { d.DeleteGroup(&model.Group{Id: "g1"}) },
			"deleted by another server": func(d *cachingDriver) {
				d.DbDriver.DeleteGroup(&model.Group{Id: "g1"})
				d.InvalidateGroups()
			},
		},
	},
}

// What a read got from the database before a change is not kept after it.
func TestCachingReadDuringWrite(t *testing.T) {
	for _, kind := range cachedKinds {
		for readName, read := range kind.reads {
			for writeName, write := range kind.writes {
				t.Run(kind.name+" "+readName+"/"+writeName, func(t *testing.T) {
					inner := newPausedDriver()
					d := newCachingDriver(inner)
					during(d, inner, read, write)
					for name, again := range kind.reads {
						if got, want := again(d), again(newCachingDriver(inner)); got != want {
							t.Errorf("%s: got %q, want %q", name, got, want)
						}
					}
				})
			}
		}
	}
}

// Nor is a space's old pool, when the change doesn't say which pool it is in,
// or a pool's members once the pool is deleted.
func TestCachingPoolMembersReadDuringWrite(t *testing.T) {
	members := cachedKinds[1].reads["by pool"]
	for name, write := range map[string]func(*cachingDriver){
		"space no longer in a pool": func(d *cachingDriver) { d.SaveSpace(&model.Space{Id: "s1", Name: "old"}, nil) },
		"pool changed": func(d *cachingDriver) {
			delete(d.DbDriver.(*pausedDriver).spaces, "s1")
			d.SavePoolDefinition(&model.PoolDefinition{Id: "p1", CreatedUserId: "u1", Name: "pool"}, nil)
		},
		"pool deleted": func(d *cachingDriver) {
			delete(d.DbDriver.(*pausedDriver).spaces, "s1")
			d.DeletePoolDefinition(&model.PoolDefinition{Id: "p1", CreatedUserId: "u1", Name: "pool"})
		},
	} {
		inner := newPausedDriver()
		d := newCachingDriver(inner)
		during(d, inner, members, write)
		if got := members(d); got != "" {
			t.Errorf("%s: still has %q", name, got)
		}
	}
}

// A change to one kind of record doesn't stop another kind from being cached.
func TestCachingReadDuringOtherWrites(t *testing.T) {
	for _, kind := range cachedKinds {
		var others []func(*cachingDriver)
		for _, other := range cachedKinds {
			// A pool's members are dropped with its definition
			if other.name == kind.name || kind.name == "pool members" && other.name == "pool definitions" {
				continue
			}
			for _, write := range other.writes {
				others = append(others, write)
			}
		}
		for name, read := range kind.reads {
			inner := newPausedDriver()
			d := newCachingDriver(inner)
			during(d, inner, read, others...)
			reads := inner.reads
			if got := read(d); got == "" || got == "none" || inner.reads != reads {
				t.Errorf("%s %s: got %q, reading the database %d times more", kind.name, name, got, inner.reads-reads)
			}
		}
	}
}
