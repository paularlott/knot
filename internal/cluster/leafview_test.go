package cluster

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/cluster/leafmsg"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/shamaton/msgpack/v3"
)

// leafFixture is an origin with one leaf connected, whose messages collect in
// the session's queue.
func leafFixture(t *testing.T) (*Cluster, *leafSession, *model.User) {
	t.Helper()
	c := responsesCluster(t)
	config.GetServerConfig().EncryptionKey = "0123456789abcdef0123456789abcdef"
	user := &model.User{Id: uuid.NewString(), Username: uuid.NewString(), Email: uuid.NewString() + "@t.local", Active: true, Groups: []string{"mine"}, Roles: []string{"held"}, UpdatedAt: hlc.Now()}
	if err := database.GetInstance().SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	owner := *user
	session := &leafSession{Id: uuid.New(), user: &owner, ch: make(chan *leafSessionMsg, leafSessionQueueSize)}
	c.leafSessions = map[uuid.UUID]*leafSession{session.Id: session}
	return c, session, user
}

// sent is what a leaf was sent: every byte, and the last state of each record.
type sent struct {
	raw     string
	deleted map[string]bool
	records map[string]map[string]interface{}
}

func (s *sent) add(t *testing.T, msg *leafSessionMsg) {
	t.Helper()
	if msg.Payload == nil {
		return
	}
	data, err := msgpack.Marshal(msg.Payload)
	if err != nil {
		t.Fatal(err)
	}
	s.raw += string(data)
	var records []map[string]interface{}
	if err := msgpack.Unmarshal(data, &records); err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		// Each type names its id its own way: id, script_id, ...
		for key, id := range r {
			if key == "startup_script_id" || key == "shutdown_script_id" {
				continue
			}
			if key == "id" || strings.HasSuffix(key, "_id") && !strings.HasSuffix(key, "user_id") {
				s.records[fmt.Sprint(id)] = r
				s.deleted[fmt.Sprint(id)] = r["is_deleted"] == true
			}
		}
	}
}

func newSent() *sent {
	return &sent{deleted: map[string]bool{}, records: map[string]map[string]interface{}{}}
}

func drain(t *testing.T, session *leafSession) *sent {
	t.Helper()
	s := newSent()
	for {
		select {
		case msg := <-session.ch:
			s.add(t, msg)
		default:
			return s
		}
	}
}

// untilSyncEnd collects a full sync started in the background.
func untilSyncEnd(t *testing.T, session *leafSession) *sent {
	t.Helper()
	s := newSent()
	for {
		select {
		case msg := <-session.ch:
			if msg.Type == leafmsg.MessageFullSyncEnd {
				return s
			}
			s.add(t, msg)
		case <-time.After(30 * time.Second):
			t.Fatal("the leaf wasn't sent everything again")
		}
	}
}

// leafRecordsUnderTest returns records of every type, by whether the leaf's
// user may see them. Those they may not hold the text WITHHELD throughout.
func leafRecordsUnderTest(user *model.User) (visible, withheld []interface{}) {
	const secret = "WITHHELD"
	now := hlc.Now()
	leafOnly, elsewhere := []string{model.LeafNodeZone}, []string{"elsewhere"}
	mine, theirs := []string{"mine"}, []string{"theirs"}

	script := func(id, userId string, groups, zones []string, deleted bool, text string) *model.Script {
		return &model.Script{Id: id, UserId: userId, Name: text + id, Description: text, Content: text, Groups: groups, Zones: zones, IsDeleted: deleted, Active: true, UpdatedAt: now}
	}
	skill := func(id, userId string, groups, zones []string, deleted bool, text string) *model.Skill {
		return &model.Skill{Id: id, UserId: userId, Name: text + id, Description: text, Content: text, Groups: groups, Zones: zones, IsDeleted: deleted, Active: true, UpdatedAt: now}
	}
	command := func(id, userId string, groups, zones []string, deleted bool, text string) *model.Command {
		return &model.Command{Id: id, UserId: userId, Name: text + id, Description: text, Body: text, Groups: groups, Zones: zones, IsDeleted: deleted, Active: true, UpdatedAt: now}
	}
	stack := func(id, userId string, groups, zones []string, deleted bool, text string) *model.StackDefinition {
		return &model.StackDefinition{Id: id, UserId: userId, Name: text + id, Description: text, Groups: groups, Zones: zones, IsDeleted: deleted, Active: true, UpdatedAt: now}
	}
	owned := func(userId string, groups, zones []string, deleted bool, name, text string) []interface{} {
		return []interface{}{
			script("script-"+name, userId, groups, zones, deleted, text),
			skill("skill-"+name, userId, groups, zones, deleted, text),
			command("command-"+name, userId, groups, zones, deleted, text),
			stack("stack-"+name, userId, groups, zones, deleted, text),
		}
	}
	template := func(id string, groups, zones []string, deleted bool, text string) *model.Template {
		return &model.Template{Id: "template-" + id, Name: text + id, Job: text, Volumes: text, Groups: groups, Zones: zones, IsDeleted: deleted, Active: true, UpdatedAt: now}
	}
	sink := func(id, userId string, deleted bool, text string) *model.EventSink {
		return &model.EventSink{Id: "sink-" + id, UserId: userId, Name: text + id, Webhook: &model.WebhookConfig{URL: "https://" + text, Secret: text}, IsDeleted: deleted, Active: true, UpdatedAt: now}
	}

	visible = append(visible, owned(user.Id, theirs, nil, false, "own", "")...)
	visible = append(visible, owned("", nil, nil, false, "open", "")...)
	visible = append(visible, owned("", mine, leafOnly, false, "group", "")...)
	visible = append(visible,
		template("open", nil, nil, false, ""),
		template("group", mine, leafOnly, false, ""),
		&model.TemplateVar{Id: "var-open", Name: "open", Value: "v", Protected: true, UpdatedAt: now},
		&model.TemplateVar{Id: "var-leaf", Name: "leaf", Value: "v", Zones: leafOnly, UpdatedAt: now},
		&model.Role{Id: "held", Name: "held", Permissions: []uint16{1}, UpdatedAt: now},
		&model.Group{Id: "mine", Name: "mine", UpdatedAt: now},
		sink("own", user.Id, false, ""),
	)

	withheld = append(withheld, owned("someone", nil, nil, false, "private", secret)...)
	withheld = append(withheld, owned("", theirs, nil, false, "othergroup", secret)...)
	withheld = append(withheld, owned("", nil, elsewhere, false, "otherzone", secret)...)
	withheld = append(withheld, owned(user.Id, nil, nil, true, "deleted", secret)...)
	withheld = append(withheld,
		template("othergroup", theirs, nil, false, secret),
		template("otherzone", nil, []string{"!" + model.LeafNodeZone}, false, secret),
		template("deleted", nil, nil, true, secret),
		&model.TemplateVar{Id: "var-restricted", Name: secret, Value: secret, Restricted: true, UpdatedAt: now},
		&model.TemplateVar{Id: "var-local", Name: secret + "2", Value: secret, Local: true, UpdatedAt: now},
		&model.TemplateVar{Id: "var-otherzone", Name: secret + "3", Value: secret, Zones: elsewhere, UpdatedAt: now},
		&model.TemplateVar{Id: "var-deleted", Name: secret + "4", Value: secret, Restricted: true, IsDeleted: true, UpdatedAt: now},
		&model.Role{Id: "role-other", Name: secret, Permissions: []uint16{1}, UpdatedAt: now},
		&model.Group{Id: "group-deleted", Name: secret, ExternalName: secret, IsDeleted: true, UpdatedAt: now},
		sink("other", "someone", false, secret),
		sink("global", "", false, secret),
		sink("deleted", user.Id, true, secret),
	)
	return visible, withheld
}

func recordId(record interface{}) string {
	switch r := record.(type) {
	case *model.Script:
		return r.Id
	case *model.Skill:
		return r.Id
	case *model.Command:
		return r.Id
	case *model.StackDefinition:
		return r.Id
	case *model.Template:
		return r.Id
	case *model.TemplateVar:
		return r.Id
	case *model.Role:
		return r.Id
	case *model.Group:
		return r.Id
	case *model.EventSink:
		return r.Id
	}
	return ""
}

func checkSent(t *testing.T, s *sent, visible, withheld []interface{}) {
	t.Helper()
	if strings.Contains(s.raw, "WITHHELD") {
		for id, r := range s.records {
			if strings.Contains(fmt.Sprint(r), "WITHHELD") {
				t.Errorf("%s was sent with its content", id)
			}
		}
		t.Error("the leaf was sent content its user may not see")
	}
	for _, r := range visible {
		if deleted, ok := s.deleted[recordId(r)]; !ok || deleted {
			t.Errorf("%s: sent=%v deleted=%v, want it sent", recordId(r), ok, deleted)
		}
	}
	for _, r := range withheld {
		if deleted, ok := s.deleted[recordId(r)]; !ok || !deleted {
			t.Errorf("%s: sent=%v deleted=%v, want its removal sent", recordId(r), ok, deleted)
		}
	}
}

func saveRecord(t *testing.T, record interface{}) {
	t.Helper()
	db := database.GetInstance()
	var err error
	switch r := record.(type) {
	case *model.Script:
		err = db.SaveScript(r, nil)
	case *model.Skill:
		err = db.SaveSkill(r, nil)
	case *model.Command:
		err = db.SaveCommand(r, nil)
	case *model.StackDefinition:
		err = db.SaveStackDefinition(r, nil)
	case *model.Template:
		err = db.SaveTemplate(r, nil)
	case *model.TemplateVar:
		err = db.SaveTemplateVar(r)
	case *model.Role:
		err = db.SaveRole(r)
	case *model.Group:
		err = db.SaveGroup(r)
	case *model.EventSink:
		err = db.SaveEventSink(r, nil)
	}
	if err != nil {
		t.Fatalf("%s: %v", recordId(record), err)
	}
}

func TestLeafFullSyncSendsOnlyWhatUserSees(t *testing.T) {
	c, session, user := leafFixture(t)
	visible, withheld := leafRecordsUnderTest(user)
	for _, r := range append(visible, withheld...) {
		saveRecord(t, r)
	}
	c.handleLeafFullSync(session)
	checkSent(t, drain(t, session), visible, withheld)
}

func TestLeafLiveUpdatesSendOnlyWhatUserSees(t *testing.T) {
	c, session, user := leafFixture(t)
	visible, withheld := leafRecordsUnderTest(user)
	for _, record := range append(visible, withheld...) {
		before := fmt.Sprintf("%+v", record)
		switch r := record.(type) {
		case *model.Script:
			c.GossipScript(r)
		case *model.Skill:
			c.GossipSkill(r)
		case *model.Command:
			c.GossipCommand(r)
		case *model.StackDefinition:
			c.GossipStackDefinition(r)
		case *model.Template:
			c.GossipTemplate(r)
		case *model.TemplateVar:
			c.GossipTemplateVar(r)
		case *model.Role:
			c.GossipRole(r)
		case *model.Group:
			c.GossipGroup(r)
		case *model.EventSink:
			c.GossipEventSink(r)
		}
		if after := fmt.Sprintf("%+v", record); after != before {
			t.Errorf("sending changed the record:\n%s\n%s", before, after)
		}
	}
	checkSent(t, drain(t, session), visible, withheld)

	c.GossipResponse(&model.Response{Id: "r1", UserId: "someone", Response: map[string]interface{}{"text": "WITHHELD"}})
	c.GossipUser(&model.User{Id: "someone", Username: "WITHHELD"})
	if s := drain(t, session); s.raw != "" {
		t.Errorf("the leaf was sent another user's response or record: %q", s.raw)
	}
	c.GossipResponse(&model.Response{Id: "r2", UserId: user.Id})
	if s := drain(t, session); s.raw == "" {
		t.Error("the leaf wasn't sent its user's own response")
	}
}

// The periodic sends hide variables in copies too, never in the records the
// database cache shares.
func TestLeafForwardedVarsMaskedInCopies(t *testing.T) {
	c, session, _ := leafFixture(t)
	vars := []*model.TemplateVar{
		{Id: "r", Name: "r", Value: "WITHHELD", Restricted: true},
		{Id: "z", Name: "z", Value: "WITHHELD", Zones: []string{"elsewhere"}},
	}
	c.sendToLeafNodes(leafmsg.MessageGossipTemplateVar, &vars)
	if s := drain(t, session); strings.Contains(s.raw, "WITHHELD") || !s.deleted["r"] || !s.deleted["z"] {
		t.Errorf("sent %q", s.raw)
	}
	for _, v := range vars {
		if v.IsDeleted || v.Value != "WITHHELD" || v.Name != v.Id {
			t.Errorf("the record itself was changed: %+v", v)
		}
	}
}

// A user who joins or leaves a group has their leaf brought up to date.
func TestLeafFollowsUsersGroups(t *testing.T) {
	c, session, user := leafFixture(t)
	saveRecord(t, &model.Script{Id: "s-mine", Name: "a", Content: "c", Groups: []string{"mine"}, Active: true, UpdatedAt: hlc.Now()})
	saveRecord(t, &model.Script{Id: "s-theirs", Name: "b", Content: "c", Groups: []string{"theirs"}, Active: true, UpdatedAt: hlc.Now()})

	change := func(edit func(*model.User)) *sent {
		t.Helper()
		// The API edits the record the database cache holds
		edit(user)
		user.UpdatedAt = hlc.Now()
		if err := database.GetInstance().SaveUser(user, nil); err != nil {
			t.Fatal(err)
		}
		c.GossipUser(user)
		return untilSyncEnd(t, session)
	}
	s := change(func(u *model.User) { u.Groups = []string{"theirs"} })
	if !s.deleted["s-mine"] || s.deleted["s-theirs"] || s.records["s-theirs"] == nil {
		t.Errorf("after changing group: %v", s.deleted)
	}
	s = change(func(u *model.User) { u.Groups = []string{"mine"} })
	if s.deleted["s-mine"] || !s.deleted["s-theirs"] {
		t.Errorf("after changing back: %v", s.deleted)
	}

	// A disabled user's leaf gets nothing more
	user.Active, user.UpdatedAt = false, hlc.Now()
	if err := database.GetInstance().SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	c.GossipUser(user)
	time.Sleep(100 * time.Millisecond)
	drain(t, session)
	c.GossipScript(&model.Script{Id: "s-open", Name: "c"})
	if s := drain(t, session); s.raw != "" {
		t.Errorf("a disabled user's leaf was sent %q", s.raw)
	}
}

// A sync asked for by a leaf that has since gone is dropped.
func TestLeafFullSyncAfterDisconnect(t *testing.T) {
	c, session, _ := leafFixture(t)
	c.unregisterLeaf(session)
	c.handleLeafFullSync(session) // must not send on the closed queue
}

// What a user may see can change when a record doesn't, so a leaf takes a
// removal, or a return, that has the time of the copy it holds.
func TestLeafMergeAtSameTime(t *testing.T) {
	c, _, user := leafFixture(t)
	config.GetServerConfig().LeafNode = true
	db := database.GetInstance()
	visible, _ := leafRecordsUnderTest(user)
	for _, record := range visible {
		saveRecord(t, record)
	}
	nobody := &model.User{Id: "nobody"}

	at := hlc.Now()
	script := &model.Script{Id: "s", Name: "s", Content: "content", Groups: []string{"mine"}, Active: true, UpdatedAt: at}
	for _, to := range []*model.User{user, nobody, user} {
		if err := c.mergeScripts([]*model.Script{leafScript(to, nil, script)}); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetScript("s")
		gone := err != nil || got.IsDeleted
		if gone != (to == nobody) {
			t.Fatalf("sent to %s: gone=%v", to.Id, gone)
		}
		if !gone && got.Content != "content" {
			t.Errorf("content = %q", got.Content)
		}
	}

	// Not on a server, where the same time means the same record
	config.GetServerConfig().LeafNode = false
	if supersedes(at, at, true, false) {
		t.Error("a server took a removal with the time of its own copy")
	}
	config.GetServerConfig().LeafNode = true

	// A template spaces use is kept, whole
	template := &model.Template{Id: "t", Name: "t", Job: "the job", Active: true, UpdatedAt: at}
	saveRecord(t, template)
	if err := db.SaveSpace(&model.Space{Id: uuid.NewString(), UserId: user.Id, Name: "sp", TemplateId: "t", UpdatedAt: at}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.mergeTemplates([]*model.Template{{Id: "t", Name: "t", IsDeleted: true, UpdatedAt: hlc.Now()}}); err != nil {
		t.Fatal(err)
	}
	if got, err := db.GetTemplate("t"); err != nil || got.IsDeleted || got.Job != "the job" {
		t.Errorf("template in use: %+v, %v", got, err)
	}
}

// The scripts a leaf's templates run reach it whoever may see them, in time
// for the template that starts to run one, and go with the last that did.
func TestLeafGetsItsTemplatesScripts(t *testing.T) {
	c, session, _ := leafFixture(t)
	db := database.GetInstance()
	script := func(id, content string) *model.Script {
		return &model.Script{Id: id, Name: "name-" + id, Description: "name-" + id, Content: content, Groups: []string{"theirs"}, Active: true, ScriptType: "lib", UpdatedAt: hlc.Now()}
	}
	for _, id := range []string{"sys-a", "sys-b", "sys-c", "sys-unused"} {
		saveRecord(t, script(id, "content"))
	}
	template := &model.Template{Id: "sys-t", Name: "sys-t", StartupScriptId: "sys-a", ShutdownScriptId: "sys-b", Active: true, UpdatedAt: hlc.Now()}
	saveRecord(t, template)

	sentScripts := func(s *sent, want map[string]bool) {
		t.Helper()
		for _, id := range []string{"sys-a", "sys-b", "sys-c", "sys-unused"} {
			deleted, ok := s.deleted[id]
			if present, expected := want[id]; ok != expected || ok && deleted == present {
				t.Errorf("%s: sent=%v deleted=%v, want sent=%v present=%v", id, ok, deleted, expected, present)
			}
		}
		if strings.Contains(s.raw, "name-") {
			t.Error("a script its user can't see was sent with its name")
		}
	}
	change := func() *sent {
		t.Helper()
		template.UpdatedAt = hlc.Now()
		if err := db.SaveTemplate(template, nil); err != nil {
			t.Fatal(err)
		}
		c.GossipTemplate(template)
		return drain(t, session)
	}

	c.handleLeafFullSync(session)
	s := drain(t, session)
	sentScripts(s, map[string]bool{"sys-a": true, "sys-b": true, "sys-c": false, "sys-unused": false})
	if s.records["sys-a"]["content"] != "content" || s.records["sys-a"]["script_type"] != "script" {
		t.Errorf("sent %v", s.records["sys-a"])
	}

	// The template runs another script
	template.StartupScriptId = "sys-c"
	sentScripts(change(), map[string]bool{"sys-a": false, "sys-c": true})

	// The script changes, and one no template runs
	c.GossipScript(script("sys-c", "new content"))
	c.GossipScript(script("sys-a", "new content"))
	s = drain(t, session)
	sentScripts(s, map[string]bool{"sys-a": false, "sys-c": true})
	if s.records["sys-c"]["content"] != "new content" {
		t.Errorf("sent %v", s.records["sys-c"])
	}

	// The template goes from the leaf, then comes back, then is deleted
	template.Groups = []string{"theirs"}
	sentScripts(change(), map[string]bool{"sys-b": false, "sys-c": false})
	template.Groups = nil
	sentScripts(change(), map[string]bool{"sys-b": true, "sys-c": true})
	template.IsDeleted = true
	sentScripts(change(), map[string]bool{"sys-b": false, "sys-c": false})
}

// On the leaf such a script runs with its template, but its user can't list
// it, find it by name or run it.
func TestLeafSystemScriptStaysHidden(t *testing.T) {
	c, _, user := leafFixture(t)
	config.GetServerConfig().LeafNode = true
	config.GetServerConfig().Zone = model.LeafNodeZone
	model.SetRoleCache([]*model.Role{{Id: "held", Permissions: []uint16{model.PermissionExecuteScripts, model.PermissionExecuteOwnScripts, model.PermissionManageOwnScripts}}})
	t.Cleanup(func() { model.SetRoleCache(nil) })

	at := hlc.Now()
	ids := map[string]bool{"hid-group": true, "hid-user": true, "hid-zone": true}
	originals := []*model.Script{
		{Id: "hid-group", Name: "hidden1", Content: "x", Groups: []string{"theirs"}, Active: true, ScriptType: "script", UpdatedAt: at},
		{Id: "hid-user", Name: "hidden2", Content: "x", UserId: "someone", Active: true, ScriptType: "script", UpdatedAt: at},
		{Id: "hid-zone", Name: "hidden3", Content: "x", Zones: []string{"elsewhere"}, Active: true, ScriptType: "script", UpdatedAt: at},
	}
	for _, script := range originals {
		if err := c.mergeScripts([]*model.Script{leafScript(user, ids, script)}); err != nil {
			t.Fatal(err)
		}
		got, err := database.GetInstance().GetScript(script.Id)
		if err != nil || got.IsDeleted || got.Content != "x" || !got.Active {
			t.Fatalf("the leaf can't run %s: %+v, %v", script.Id, got, err)
		}
		if script.Zones == nil && service.CanUserExecuteScript(user, got) {
			t.Errorf("the user can run %s", script.Id)
		}
		for _, name := range []string{script.Name, script.Id} {
			if found, err := service.ResolveScriptByName(name, user.Id); err == nil && service.CanUserExecuteScript(user, found) {
				t.Errorf("the user can run %s as %s", script.Id, name)
			}
		}
		for _, owner := range []string{"", user.Id} {
			list, err := service.GetScriptService().ListScripts(service.ScriptListOptions{FilterUserId: owner, User: user, CheckZoneRestriction: true})
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range list {
				if s.Id == script.Id {
					t.Errorf("%s is in the user's list", script.Id)
				}
			}
		}
	}

	// The user joins the group: the same script, unchanged, now has its name
	user.Groups = append(user.Groups, "theirs")
	if err := c.mergeScripts([]*model.Script{leafScript(user, ids, originals[0])}); err != nil {
		t.Fatal(err)
	}
	if got, _ := database.GetInstance().GetScript("hid-group"); got == nil || got.Name != "hidden1" {
		t.Errorf("after joining the group: %+v", got)
	}
}

// Saving a variable another server sent doesn't change what is passed on.
func TestLeafForwardedProtectedVarInClear(t *testing.T) {
	c, session, _ := leafFixture(t)
	v := &model.TemplateVar{Id: "clear", Name: "clear", Value: "the value", Protected: true, UpdatedAt: hlc.Now()}
	if err := c.mergeTemplateVars([]*model.TemplateVar{v}); err != nil {
		t.Fatal(err)
	}
	c.sendToLeafNodes(leafmsg.MessageGossipTemplateVar, &[]*model.TemplateVar{v})
	if s := drain(t, session); s.records["clear"]["value"] != "the value" {
		t.Errorf("sent %v", s.records["clear"])
	}
}

// A server that still has a stack definition others deleted doesn't bring it
// back.
func TestMergeKeepsStackDefinitionDeleted(t *testing.T) {
	c := responsesCluster(t)
	stale := &model.StackDefinition{Id: "sd", Name: "sd", Active: true, UpdatedAt: hlc.Now()}
	saveRecord(t, &model.StackDefinition{Id: "sd", Name: "sd", IsDeleted: true, UpdatedAt: hlc.Now()})
	if err := c.mergeStackDefinitions([]*model.StackDefinition{stale}); err != nil {
		t.Fatal(err)
	}
	if def, err := database.GetInstance().GetStackDefinition("sd"); err != nil || !def.IsDeleted {
		t.Errorf("the deleted definition came back: %+v, %v", def, err)
	}
}
