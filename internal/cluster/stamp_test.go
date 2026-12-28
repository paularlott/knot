package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/paularlott/gossip"
	"github.com/paularlott/gossip/hlc"
	chatkit "github.com/paularlott/lmchatkit"

	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/api"
	"github.com/paularlott/knot/internal/api/api_utils"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/lmchatkit"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/openai"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceusage"
	"github.com/paularlott/knot/internal/spaceutil"
)

// sentTransport keeps the last copy sent of each record.
type sentTransport struct {
	service.Transport
	mu   sync.Mutex
	sent map[string]any
}

func (s *sentTransport) add(id string, record any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent[id] = record
}

func (s *sentTransport) take(id string) any {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer delete(s.sent, id)
	return s.sent[id]
}

func (s *sentTransport) GossipGroup(r *model.Group)                       { s.add(r.Id, *r) }
func (s *sentTransport) GossipRole(r *model.Role)                         { s.add(r.Id, *r) }
func (s *sentTransport) GossipSpace(r *model.Space)                       { s.add(r.Id, *r) }
func (s *sentTransport) GossipTemplate(r *model.Template)                 { s.add(r.Id, *r) }
func (s *sentTransport) GossipTemplateVar(r *model.TemplateVar)           { s.add(r.Id, *r) }
func (s *sentTransport) GossipUser(r *model.User)                         { s.add(r.Id, *r) }
func (s *sentTransport) GossipToken(r *model.Token)                       { s.add(r.Id, *r) }
func (s *sentTransport) GossipVolume(r *model.Volume)                     { s.add(r.Id, *r) }
func (s *sentTransport) GossipSpaceUsageSample(r *model.SpaceUsageSample) { s.add(r.Id, *r) }
func (s *sentTransport) GossipScript(r *model.Script)                     { s.add(r.Id, *r) }
func (s *sentTransport) GossipSkill(r *model.Skill)                       { s.add(r.Id, *r) }
func (s *sentTransport) GossipCommand(r *model.Command)                   { s.add(r.Id, *r) }
func (s *sentTransport) GossipEventSink(r *model.EventSink)               { s.add(r.Id, *r) }
func (s *sentTransport) GossipStackDefinition(r *model.StackDefinition)   { s.add(r.Id, *r) }
func (s *sentTransport) GossipConversation(r *model.Conversation)         { s.add(r.Id, *r) }
func (s *sentTransport) GossipMCPServer(r *model.MCPServer)               { s.add(r.Id, *r) }
func (s *sentTransport) GossipPoolDefinition(r *model.PoolDefinition)     { s.add(r.Id, *r) }
func (s *sentTransport) GossipSession(*model.Session)                     {}
func (s *sentTransport) GossipAuditLog(*model.AuditLogEntry)              {}
func (s *sentTransport) BroadcastEvent(*service.EventEnvelope)            {}
func (s *sentTransport) NotifyEventDone(string)                           {}
func (s *sentTransport) Nodes() []*gossip.Node                            { return nil }
func (s *sentTransport) GetNodeByIDString(string) *gossip.Node            { return nil }
func (s *sentTransport) IsLeader() bool                                   { return true }

// stampServer is a server to make changes on, by the paths requests take.
type stampServer struct {
	*Cluster
	sent *sentTransport
	user *model.User // who asks
}

func newStampServer(t *testing.T) *stampServer {
	t.Helper()
	s := &stampServer{Cluster: responsesCluster(t), sent: &sentTransport{sent: map[string]any{}}}
	model.SetRoleCache(nil)
	config.GetServerConfig().EncryptionKey = "0123456789abcdef0123456789abcdef" // for variables other tests leave

	prevTransport, prevUsers, prevContainers := service.GetTransport(), service.GetUserService(), service.GetContainerService()
	service.SetTransport(s.sent)
	service.SetUserService(api_utils.NewApiUtilsUsers())
	service.SetContainerService(&removedContainers{})
	openai.InitResponseWorker(nil, 1, func(r *model.Response) { s.sent.add(r.Id, *r) })
	t.Cleanup(func() {
		openai.ShutdownResponseWorker()
		service.SetTransport(prevTransport)
		service.SetUserService(prevUsers)
		service.SetContainerService(prevContainers)
	})

	s.user = testUser(newId(), hlc.Now())
	s.user.Roles = []string{model.RoleAdminUUID}
	if err := database.GetInstance().SaveUser(s.user, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.GetInstance().DeleteUser(s.user) })
	return s
}

// ask makes a request of a handler, body given as name, value pairs.
func (s *stampServer) ask(handler http.HandlerFunc, param, id string, body ...any) error {
	fields := map[string]any{}
	for i := 0; i < len(body); i += 2 {
		fields[body[i].(string)] = body[i+1]
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(data))
	r.Header.Set("Content-Type", "application/json")
	r.SetPathValue(param, id)
	w := httptest.NewRecorder()
	handler(w, r.WithContext(s.ctx()))
	if w.Code >= 300 {
		return fmt.Errorf("answered %d: %s", w.Code, w.Body)
	}
	return nil
}

func (s *stampServer) ctx() context.Context {
	return context.WithValue(context.Background(), "user", s.user)
}

// stampCase is a kind of record, with the ways it is changed and deleted.
type stampCase struct {
	name  string
	isNew func(id string) any
	merge func(records ...any) error
	get   func(id string) (any, error)

	change func(id string, i int) error // the i'th time, to something new
	remove func(id string) error        // nil if there is no such thing
}

func stampOf(record any) *hlc.Timestamp {
	return reflect.ValueOf(record).Elem().FieldByName("UpdatedAt").Addr().Interface().(*hlc.Timestamp)
}

// kind makes a stampCase of functions for one type.
func kind[T any](name string, isNew func(id string) *T, merge func([]*T) error, get func(string) (*T, error), change func(id string, i int) error, remove func(id string) error) stampCase {
	return stampCase{
		name:  name,
		isNew: func(id string) any { return isNew(id) },
		merge: func(records ...any) error {
			var copies []*T
			for _, record := range records {
				c := *record.(*T)
				copies = append(copies, &c)
			}
			return merge(copies)
		},
		get:    func(id string) (any, error) { return get(id) },
		change: change,
		remove: remove,
	}
}

func (s *stampServer) cases() []stampCase {
	db, me := database.GetInstance(), s.user.Id
	name := func(i int) string { return fmt.Sprintf("c%s%d", newId()[24:], i) } // some must be unique
	frontmatter := func(i int) string { return "---\nname: " + name(i) + "\ndescription: d\n---\nbody" }
	del := func(handler http.HandlerFunc, param string) func(string) error {
		return func(id string) error { return s.ask(handler, param, id) }
	}
	usageState := func(i int) *msg.AgentState { return &msg.AgentState{CPUPercent: float64(i + 1)} }

	return []stampCase{
		kind("group", func(id string) *model.Group { return &model.Group{Id: id, Name: id} }, s.mergeGroups, db.GetGroup,
			func(id string, i int) error { return s.ask(api.HandleUpdateGroup, "group_id", id, "name", name(i)) },
			del(api.HandleDeleteGroup, "group_id")),
		kind("role", func(id string) *model.Role { return &model.Role{Id: id, Name: id} }, s.mergeRoles, db.GetRole,
			func(id string, i int) error { return s.ask(api.HandleUpdateRole, "role_id", id, "name", name(i)) },
			del(api.HandleDeleteRole, "role_id")),
		kind("user", func(id string) *model.User { return testUser(id, 0) }, s.mergeUsers, db.GetUser,
			func(id string, i int) error {
				return s.ask(api.HandleUpdateUser, "user_id", id, "username", name(i), "email", id+"@knot.test", "preferred_shell", "bash", "timezone", "UTC", "active", true)
			},
			del(api.HandleDeleteUser, "user_id")),
		kind("token", func(id string) *model.Token { return &model.Token{Id: id, UserId: me, Name: id} }, s.mergeTokens, db.GetToken,
			func(id string, i int) error { return s.ask(api.HandleUpdateToken, "token_id", id, "name", name(i)) },
			del(api.HandleDeleteToken, "token_id")),
		kind("template", func(id string) *model.Template {
			return &model.Template{Id: id, Name: id, Platform: model.PlatformManual}
		}, s.mergeTemplates, db.GetTemplate,
			func(id string, i int) error {
				return s.ask(api.HandleUpdateTemplate, "template_id", id, "name", name(i), "platform", model.PlatformManual, "active", true)
			},
			del(api.HandleDeleteTemplate, "template_id")),
		kind("template variable", func(id string) *model.TemplateVar { return &model.TemplateVar{Id: id, Name: "v" + id[24:]} }, s.mergeTemplateVars, db.GetTemplateVar,
			func(id string, i int) error {
				return s.ask(api.HandleUpdateTemplateVar, "templatevar_id", id, "name", name(i), "value", "v")
			},
			del(api.HandleDeleteTemplateVar, "templatevar_id")),
		kind("volume", func(id string) *model.Volume {
			return &model.Volume{Id: id, Name: id, Platform: model.PlatformDocker}
		}, s.mergeVolumes, db.GetVolume,
			func(id string, i int) error {
				return s.ask(api.HandleUpdateVolume, "volume_id", id, "name", name(i), "platform", model.PlatformDocker)
			},
			del(api.HandleDeleteVolume, "volume_id")),
		kind("script", func(id string) *model.Script { return &model.Script{Id: id, Name: "s" + id[24:]} }, s.mergeScripts, db.GetScript,
			func(id string, i int) error { return s.ask(api.HandleUpdateScript, "script_id", id, "name", name(i)) },
			del(api.HandleDeleteScript, "script_id")),
		kind("skill", func(id string) *model.Skill { return &model.Skill{Id: id, Name: "s" + id[24:]} }, s.mergeSkills, db.GetSkill,
			func(id string, i int) error {
				return s.ask(api.HandleUpdateSkill, "skill_id", id, "content", frontmatter(i))
			},
			del(api.HandleDeleteSkill, "skill_id")),
		kind("command", func(id string) *model.Command { return &model.Command{Id: id, Name: "s" + id[24:]} }, s.mergeCommands, db.GetCommand,
			func(id string, i int) error {
				return s.ask(api.HandleUpdateCommand, "command_id", id, "content", frontmatter(i))
			},
			del(api.HandleDeleteCommand, "command_id")),
		kind("event sink", func(id string) *model.EventSink { return &model.EventSink{Id: id, Name: "s" + id[24:]} }, s.mergeEventSinks, db.GetEventSink,
			func(id string, i int) error {
				return s.ask(api.HandleUpdateEventSink, "event_sink_id", id, "name", name(i))
			},
			del(api.HandleDeleteEventSink, "event_sink_id")),
		kind("MCP server", func(id string) *model.MCPServer {
			return &model.MCPServer{Id: id, UserId: me, Namespace: "n" + id[24:], URL: "https://a.test"}
		}, s.mergeMCPServers, db.GetMCPServer,
			func(id string, i int) error {
				return s.ask(api.HandleUpdateMCPServer, "mcp_server_id", id, "namespace", name(i), "url", "https://b.test")
			},
			del(api.HandleDeleteMCPServer, "mcp_server_id")),
		kind("stack definition", func(id string) *model.StackDefinition { return &model.StackDefinition{Id: id, Name: id} }, s.mergeStackDefinitions, db.GetStackDefinition,
			func(id string, i int) error {
				return s.ask(api.HandleUpdateStackDefinition, "stack_definition_id", id, "name", name(i))
			},
			del(api.HandleDeleteStackDefinition, "stack_definition_id")),
		kind("pool", func(id string) *model.PoolDefinition {
			return &model.PoolDefinition{Id: id, Name: id, CreatedUserId: me, DesiredCount: 100}
		}, s.mergePoolDefinitions, db.GetPoolDefinition,
			func(id string, i int) error {
				return s.ask(api.HandleUpdatePool, "id_or_name", id, "desired_count", i+1)
			},
			del(api.HandleDeletePool, "id_or_name")),
		kind("space", func(id string) *model.Space {
			return &model.Space{Id: id, Name: "s" + id[24:], UserId: me, TemplateId: "none", Shell: "bash"}
		}, s.mergeSpaces, db.GetSpace,
			func(id string, i int) error {
				space, err := db.GetSpace(id)
				if err != nil {
					return err
				}
				space.Description = name(i)
				return service.GetSpaceService().UpdateSpace(space, s.user)
			},
			del(api.HandleDeleteSpace, "space_id")),
		// Cancelled or deleted wins whatever the stamps
		kind("response", func(id string) *model.Response {
			r := model.NewResponse(me, "", time.Hour)
			r.Id = id
			return r
		}, s.mergeResponses, db.GetResponse,
			func(id string, _ int) error {
				r, err := db.GetResponse(id)
				if err != nil {
					return err
				}
				if r.Status == model.StatusCancelled { // it can't be again
					r.UpdatedAt = hlc.Now()
					err := db.SaveResponse(r)
					s.sent.add(id, *r)
					return err
				}
				return s.ask(openai.NewService(nil, "", "").HandleCancelResponse, "response_id", id)
			},
			del(openai.NewService(nil, "", "").HandleDeleteResponse, "response_id")),
		kind("conversation", func(id string) *model.Conversation { return &model.Conversation{Id: id, UserId: me} }, s.mergeConversations,
			func(id string) (*model.Conversation, error) { return db.GetConversation(me, id) },
			func(id string, i int) error {
				return lmchatkit.NewHistoryStore().Save(s.ctx(), &chatkit.StoredConversation{ConversationSummary: chatkit.ConversationSummary{ID: id, Title: name(i), CreatedAt: 1}})
			},
			func(id string) error { return lmchatkit.NewHistoryStore().Delete(s.ctx(), id) }),
		kind("space usage", func(id string) *model.SpaceUsageSample {
			return model.NewSpaceUsageSample(strings.Split(id, ":")[0], me, model.SpaceUsageBucketMinute, time.Now())
		}, s.mergeSpaceUsageSamples, db.GetSpaceUsageSample,
			func(id string, i int) error {
				spaceId := strings.Split(id, ":")[0]
				spaceusage.ForgetSpace(spaceId) // or it is too soon to save another
				spaceusage.RecordFromAgentState(spaceId, me, usageState(i))
				return nil
			}, nil),
	}
}

func aheadStamp(d time.Duration) hlc.Timestamp {
	return hlc.Now() + hlc.Timestamp(d.Microseconds())<<hlc.CounterBits
}

func asJSON(t *testing.T, record any) string {
	t.Helper()
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (s *stampServer) stored(t *testing.T, c stampCase, id string) any {
	t.Helper()
	record, err := c.get(id)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// changed makes a change and returns the record as sent to the other servers,
// which must be as it is stored.
func (s *stampServer) changed(t *testing.T, c stampCase, id string, change func() error) any {
	t.Helper()
	s.sent.take(id)
	if err := change(); err != nil {
		t.Fatal(err)
	}
	sent := s.sent.take(id)
	if sent == nil {
		t.Fatal("the change wasn't sent to the other servers")
	}
	record := reflect.New(reflect.TypeOf(sent))
	record.Elem().Set(reflect.ValueOf(sent))
	if at := *stampOf(s.stored(t, c, id)); at != *stampOf(record.Interface()) {
		t.Fatalf("sent with stamp %d, stored with %d", *stampOf(record.Interface()), at)
	}
	return record.Interface()
}

// newVersion returns a new record and its ID.
func (c *stampCase) newVersion(at hlc.Timestamp) (string, any) {
	if c.name == "space usage" { // its ID has the minute, which mustn't pass meanwhile
		if left := 60 - time.Now().Second(); left < 5 {
			time.Sleep(time.Duration(left) * time.Second)
		}
	}
	record := c.isNew(newId())
	*stampOf(record) = at
	return reflect.ValueOf(record).Elem().FieldByName("Id").String(), record
}

// Every kind of record: one last changed on a server whose clock is ahead is
// changed and deleted here, as a request does it. The version it replaces
// arriving again, by gossip or a full sync, undoes neither.
func TestChangeToVersionFromAhead(t *testing.T) {
	s := newStampServer(t)
	kinds := map[reflect.Type]bool{}
	for _, c := range s.cases() {
		kinds[reflect.TypeOf(c.isNew(newId()))] = true
	}
	driver := reflect.TypeFor[database.DbDriver]()
	for i := range driver.NumMethod() {
		m := driver.Method(i)
		if !strings.HasPrefix(m.Name, "Save") || m.Type.In(0).Kind() != reflect.Pointer {
			continue
		}
		if _, ok := m.Type.In(0).Elem().FieldByName("UpdatedAt"); ok && !kinds[m.Type.In(0)] {
			t.Errorf("%s saves a kind of record that isn't tested here", m.Name)
		}
	}

	for _, c := range s.cases() {
		for _, ahead := range []time.Duration{time.Minute, 20 * 365 * 24 * time.Hour} {
			t.Run(fmt.Sprintf("%s, %v", c.name, ahead), func(t *testing.T) {
				id, old := c.newVersion(aheadStamp(ahead))
				if err := c.merge(old); err != nil {
					t.Fatal(err)
				}
				if at := *stampOf(s.stored(t, c, id)); at != *stampOf(old) {
					t.Fatalf("merged with stamp %d, stored with %d", *stampOf(old), at)
				}

				stands := func(what string, change func() error) {
					t.Helper()
					before := asJSON(t, s.stored(t, c, id))
					sent := s.changed(t, c, id, change)
					if !stampOf(sent).After(*stampOf(old)) {
						t.Errorf("%s: other servers won't take it over the version it replaces", what)
					}
					want := asJSON(t, s.stored(t, c, id))
					if want == before {
						t.Fatalf("%s: nothing changed", what)
					}
					if err := c.merge(old); err != nil {
						t.Fatal(err)
					}
					if got := asJSON(t, s.stored(t, c, id)); got != want {
						t.Errorf("%s: undone by the old version:\n got %s\nwant %s", what, got, want)
					}
				}
				stands("changed", func() error { return c.change(id, 0) })
				if c.remove != nil {
					stands("deleted", func() error { return c.remove(id) })
				}
			})
		}
	}
}

// Every kind of record: this server and one whose clock is ahead change it by
// turns, then both at once, and end with the same version, the last one.
func TestTurnsWithServerAhead(t *testing.T) {
	const ahead = time.Minute
	s := newStampServer(t)
	for _, c := range s.cases() {
		t.Run(c.name, func(t *testing.T) {
			// theirs changes the record on the other server
			theirs := func(record any) any {
				changed := reflect.New(reflect.TypeOf(record).Elem())
				changed.Elem().Set(reflect.ValueOf(record).Elem())
				at := stampOf(changed.Interface())
				if clock := aheadStamp(ahead); clock.After(*at) {
					*at = clock
				} else if next, err := model.StampAfter("ahead", *at); err != nil {
					t.Fatal(err)
				} else {
					*at = next
				}
				return changed.Interface()
			}

			id, held := c.newVersion(aheadStamp(ahead)) // as the other server has it
			if err := c.merge(held); err != nil {
				t.Fatal(err)
			}
			for i := range 3 {
				sent := s.changed(t, c, id, func() error { return c.change(id, i) })
				if !stampOf(sent).After(*stampOf(held)) {
					t.Fatalf("turn %d: the other server doesn't take the change made here", i)
				}
				held = theirs(sent)
				if err := c.merge(held); err != nil {
					t.Fatal(err)
				}
				if at := *stampOf(s.stored(t, c, id)); at != *stampOf(held) {
					t.Fatalf("turn %d: the other server's change isn't taken here", i)
				}
			}

			sent := s.changed(t, c, id, func() error { return c.change(id, 3) })
			held = theirs(held)
			if err := c.merge(held); err != nil {
				t.Fatal(err)
			}
			if stampOf(sent).After(*stampOf(held)) {
				held = sent
			}
			if at := *stampOf(s.stored(t, c, id)); at != *stampOf(held) {
				t.Errorf("changed on both: stamped %d here and %d there", at, *stampOf(held))
			}
		})
	}
}

// Every kind of record: while a merge is at work a later version than the one
// it goes by is stored, here an earlier one of the same batch. It isn't
// replaced by what is older.
func TestMergeKeepsLaterVersionStoredMeanwhile(t *testing.T) {
	s := newStampServer(t)
	for _, c := range s.cases() {
		for _, known := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, known %v", c.name, known), func(t *testing.T) {
				id, first := c.newVersion(aheadStamp(-time.Minute))
				version := func() any {
					next := reflect.New(reflect.TypeOf(first).Elem())
					next.Elem().Set(reflect.ValueOf(first).Elem())
					*stampOf(next.Interface()) = hlc.Now()
					return next.Interface()
				}
				if known {
					if err := c.merge(first); err != nil {
						t.Fatal(err)
					}
				}
				older, newer := version(), version()
				if err := c.merge(newer, older); err != nil {
					t.Fatal(err)
				}
				if at := *stampOf(s.stored(t, c, id)); at != *stampOf(newer) {
					t.Errorf("stored with stamp %d, want the later %d", at, *stampOf(newer))
				}
			})
		}
	}
}

// A user's deletion that isn't stored, as there is a later version, doesn't
// take what the user has with it.
func TestMergeUserDeletionTooLate(t *testing.T) {
	s := newStampServer(t)
	id, space := newId(), newId()
	if err := s.mergeUsers([]*model.User{testUser(id, aheadStamp(-time.Minute))}); err != nil {
		t.Fatal(err)
	}
	if err := s.mergeSpaces([]*model.Space{{Id: space, Name: "s", UserId: id, TemplateId: "none", UpdatedAt: hlc.Now()}}); err != nil {
		t.Fatal(err)
	}
	deleted, changed := testUser(id, hlc.Now()), testUser(id, hlc.Now())
	deleted.IsDeleted = true
	if err := s.mergeUsers([]*model.User{changed, deleted}); err != nil {
		t.Fatal(err)
	}
	user, err := database.GetInstance().GetUser(id)
	if err != nil || user.IsDeleted {
		t.Errorf("the user is deleted: %v, %v", user, err)
	}
	if sp, err := database.GetInstance().GetSpace(space); err != nil || sp.IsDeleted {
		t.Errorf("the space is deleted: %v", err)
	}
}

// A template deleted elsewhere while spaces here use it is kept, and the other
// servers take it back: they would otherwise hold it deleted for good.
func TestRefusedTemplateDeletionWins(t *testing.T) {
	s := newStampServer(t)
	for name, at := range map[string]hlc.Timestamp{"now": hlc.Now(), "ahead": aheadStamp(time.Hour)} {
		id := newId()
		template := &model.Template{Id: id, Name: id, Platform: model.PlatformManual, Description: "d", UpdatedAt: aheadStamp(-time.Minute)}
		if err := s.mergeTemplates([]*model.Template{template}); err != nil {
			t.Fatal(err)
		}
		if err := s.mergeSpaces([]*model.Space{{Id: newId(), Name: name, UserId: s.user.Id, TemplateId: id, UpdatedAt: hlc.Now()}}); err != nil {
			t.Fatal(err)
		}
		deleted := *template
		deleted.IsDeleted, deleted.UpdatedAt = true, at
		if err := s.mergeTemplates([]*model.Template{&deleted}); err != nil {
			t.Fatal(err)
		}
		stored, err := database.GetInstance().GetTemplate(id)
		if err != nil {
			t.Fatal(err)
		}
		if stored.IsDeleted || stored.Description != "d" || !stored.UpdatedAt.After(at) {
			t.Errorf("%s: deleted %v, description %q, later than the deletion: %v", name, stored.IsDeleted, stored.Description, stored.UpdatedAt.After(at))
		}
	}
}

// What goes with a user who is deleted stays deleted too.
func TestDeleteUserWithRecordsFromAhead(t *testing.T) {
	s := newStampServer(t)
	owner := testUser(newId(), aheadStamp(time.Minute))
	if err := s.mergeUsers([]*model.User{owner}); err != nil {
		t.Fatal(err)
	}
	asker := s.user
	s.user = owner // whose the records are
	cases := s.cases()
	s.user = asker

	type held struct {
		c   stampCase
		id  string
		old any
	}
	var records []held
	for _, c := range cases {
		switch c.name {
		case "space", "pool", "conversation", "MCP server":
			id, old := c.newVersion(aheadStamp(time.Minute))
			if err := c.merge(old); err != nil {
				t.Fatal(err)
			}
			records = append(records, held{c, id, old})
		}
	}
	if err := s.ask(api.HandleDeleteUser, "user_id", owner.Id); err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		sent := s.sent.take(r.id)
		if err := r.c.merge(r.old); err != nil {
			t.Fatal(err)
		}
		stored := reflect.ValueOf(s.stored(t, r.c, r.id)).Elem()
		if sent == nil || !stored.FieldByName("IsDeleted").Bool() {
			t.Errorf("%s: sent %v, or its deletion was undone", r.c.name, sent)
		}
	}
}

// A space put right to match a server that is back is stamped only just after
// the version held, so that what that server says of it wins: it isn't to be
// taken for a change made here.
func TestOldSpaceStoppedKeepsStamp(t *testing.T) {
	newStampServer(t)
	db := database.GetInstance()
	for name, at := range map[string]hlc.Timestamp{"past": aheadStamp(-time.Hour), "ahead": aheadStamp(time.Hour)} {
		space := &model.Space{Id: newId(), Name: name, UserId: "u", IsDeployed: true, UpdatedAt: at}
		if err := database.GetMergeInstance().SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.DeleteSpace(space) })
		if err := spaceutil.MarkOldSpaceStopped(space); err != nil {
			t.Fatal(err)
		}
		stored, err := db.GetSpace(space.Id)
		if err != nil || stored.IsDeployed || stored.UpdatedAt != at+1 {
			t.Errorf("%s: %v, deployed %v, stamped %d after", name, err, stored.IsDeployed, stored.UpdatedAt-at)
		}
	}
}

// A deleted user's token goes without a marker, so a server that hasn't heard
// gives it back: it is refused all the same, as its user is.
func TestDeletedUsersTokenComesBack(t *testing.T) {
	s := newStampServer(t)
	prev := middleware.HasUsers
	middleware.HasUsers = true
	t.Cleanup(func() { middleware.HasUsers = prev })
	user := testUser(newId(), hlc.Now())
	if err := s.mergeUsers([]*model.User{user}); err != nil {
		t.Fatal(err)
	}
	token := model.NewToken("t", user.Id)
	use := func() int {
		if err := s.mergeTokens([]*model.Token{token}); err != nil {
			t.Fatal(err)
		}
		if _, err := database.GetInstance().GetToken(token.Id); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodGet, "/api/spaces", nil)
		r.Header.Set("Authorization", "Bearer "+token.Id)
		w := httptest.NewRecorder()
		middleware.ApiAuth(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })(w, r)
		return w.Code
	}
	if code := use(); code != http.StatusTeapot {
		t.Fatalf("before the deletion: answered %d", code)
	}
	if err := s.ask(api.HandleDeleteUser, "user_id", user.Id); err != nil {
		t.Fatal(err)
	}
	if token, _ := database.GetInstance().GetToken(token.Id); token != nil {
		t.Error("the token is still held")
	}
	if code := use(); code != http.StatusUnauthorized {
		t.Errorf("back from another server: answered %d", code)
	}
}
