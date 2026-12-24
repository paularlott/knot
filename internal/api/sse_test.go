package api

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/api/api_utils"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/util/crypt"
)

type sseTransport struct{ accessTransport }

func (sseTransport) GossipSession(*model.Session) {}

type sseEnv struct {
	t     *testing.T
	db    database.DbDriver
	store *filestore.Store
	url   string
	owner *model.User
	space *model.Space
	ids   []string // of the owner's two buckets
}

// setupSSE serves the API's routes, with file storage, a space and two
// buckets of its owner's.
func setupSSE(t *testing.T) *sseEnv {
	t.Helper()
	db := setupAccessTest(t)
	service.SetTransport(sseTransport{})
	cfg := *config.GetServerConfig()
	cfg.Zone, cfg.EncryptionKey = "z-sse", "0123456789abcdef0123456789abcdef"
	config.SetServerConfig(&cfg)
	sse.GetHub().Start()

	store, err := filestore.Open(filestore.Config{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	filestore.SetInstance(store)
	t.Cleanup(func() { filestore.SetInstance(nil); store.Close() })

	router := http.NewServeMux()
	ApiRoutes(router)
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	e := &sseEnv{t: t, db: db, store: store, url: srv.URL}
	e.owner = accessUser(t, model.PermissionUseSpaces, model.PermissionUseFiles, model.PermissionTransferSpaces)
	e.space = accessSpace(t, e.owner)
	p, _ := filestore.PrincipalFor(e.owner)
	for _, name := range []string{"--one", "--two"} {
		b, err := store.CreateBucket(p, e.owner.Username+name)
		if err != nil {
			t.Fatal(err)
		}
		e.ids = append(e.ids, b.Id)
	}
	return e
}

// credential returns the space's credential signed for a user, the agent's
// or the one it hands to the space's processes.
func (e *sseEnv) credential(userId string, cli bool) string {
	e.t.Helper()
	generate := crypt.GenerateAgentToken
	if cli {
		generate = crypt.GenerateAgentCliToken
	}
	cfg := config.GetServerConfig()
	token, err := generate(e.space.Id, userId, cfg.Zone, cfg.EncryptionKey)
	if err != nil {
		e.t.Fatal(err)
	}
	return token
}

func (e *sseEnv) apiToken(scopes ...string) string {
	e.t.Helper()
	token := model.NewToken("sse", e.owner.Id)
	token.Scopes = scopes
	if err := e.db.SaveToken(token); err != nil {
		e.t.Fatal(err)
	}
	return token.Id
}

func (e *sseEnv) restrict(r model.SpaceRestrictions) {
	e.t.Helper()
	e.space.Restrictions = r
	if err := e.db.SaveSpace(e.space, nil); err != nil {
		e.t.Fatal(err)
	}
}

type sseStream struct {
	t      *testing.T
	events chan string // the data of each message; closed as the stream ends
}

func (e *sseEnv) request(bearer, cookie string) *http.Response {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, e.url+"/api/events", nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: model.WebSessionCookie, Value: cookie})
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (e *sseEnv) refused(what, bearer string, status int) {
	e.t.Helper()
	resp := e.request(bearer, "")
	if resp.StatusCode != status {
		e.t.Errorf("%s: status %d, want %d", what, resp.StatusCode, status)
	}
	resp.Body.Close()
}

func (e *sseEnv) open(bearer, cookie string) *sseStream {
	e.t.Helper()
	resp := e.request(bearer, cookie)
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("stream: status %d", resp.StatusCode)
	}
	s := &sseStream{t: e.t, events: make(chan string, 100)}
	connected := make(chan struct{})
	go func() {
		defer close(s.events)
		name := ""
		for sc := bufio.NewScanner(resp.Body); sc.Scan(); {
			if v, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
				name = v
				if name == "connected" {
					close(connected)
				}
			} else if v, ok := strings.CutPrefix(sc.Text(), "data: "); ok && name == "message" {
				s.events <- v
			}
		}
	}()
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		e.t.Fatal("no connected event")
	}
	// The hub records a client just after taking it from register
	time.Sleep(20 * time.Millisecond)
	return s
}

// next returns the next event, "" when none comes.
func (s *sseStream) next() string {
	select {
	case data := <-s.events:
		return data
	case <-time.After(300 * time.Millisecond):
		return ""
	}
}

func (s *sseStream) wantFiles(what string, ids ...string) {
	s.t.Helper()
	data := s.next()
	var ev struct {
		Type    string
		Payload sse.FilesPayload
	}
	json.Unmarshal([]byte(data), &ev)
	var changed []string
	for _, c := range ev.Payload.Changes {
		changed = append(changed, c.BucketId)
	}
	if ev.Type != "files:changed" || !slices.Equal(ev.Payload.BucketIds, ids) || !slices.Equal(changed, ids) {
		s.t.Errorf("%s: got %q, want files:changed for %v", what, data, ids)
	}
}

func (s *sseStream) wantNothing(what string) {
	s.t.Helper()
	if data := s.next(); data != "" {
		s.t.Errorf("%s: got %q", what, data)
	}
}

func (s *sseStream) wantEnd(what string) {
	s.t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case _, ok := <-s.events:
			if !ok {
				return
			}
		case <-timeout:
			s.t.Errorf("%s: the stream is still open", what)
			return
		}
	}
}

func (e *sseEnv) change(ids ...string) {
	var changes []filestore.BucketChanges
	for _, id := range ids {
		changes = append(changes, filestore.BucketChanges{BucketId: id, Files: []filestore.FileChange{{Key: "a.txt"}}})
	}
	NotifyFilesChanged(changes)
}

// publishOthers sends events of other kinds, one of a type not known yet.
func (e *sseEnv) publishOthers() {
	sse.PublishUsersChanged(e.owner.Id)
	sse.PublishSpaceChanged(e.space.Id, e.owner.Id)
	sse.PublishTemplatesChanged(e.space.TemplateId)
	sse.GetHub().Broadcast(&sse.Event{Type: "future:changed"})
	sse.GetHub().Broadcast(&sse.Event{Type: sse.EventFilesChanged, Payload: sse.FilesPayload{BucketIds: []string{"unchecked"}}})
	sse.GetHub().SendToUser(e.owner.Id, &sse.Event{Type: "future:changed"})
}

// A space's own credential follows file storage, and hears of nothing else.
func TestSSESpaceCredential(t *testing.T) {
	e := setupSSE(t)
	stranger := accessUser(t, model.PermissionUseFiles)
	p, _ := filestore.PrincipalFor(stranger)
	theirs, err := e.store.CreateBucket(p, stranger.Username+"--theirs")
	if err != nil {
		t.Fatal(err)
	}

	for _, cli := range []bool{false, true} {
		s := e.open(e.credential(e.owner.Id, cli), "")
		e.publishOthers()
		s.wantNothing("other events")
		e.change(e.ids[0], theirs.Id)
		s.wantFiles("a change of its owner's and another's", e.ids[0])
		e.change(theirs.Id)
		s.wantNothing("another user's change")
		NotifyFilesChanged(nil)
		if got := s.next(); got != `{"type":"files:changed","payload":{}}` {
			t.Errorf("a change of any bucket: got %q", got)
		}
	}

	good := e.credential(e.owner.Id, false)
	e.refused("a bad signature", good[:len(good)-4]+"AAAA", http.StatusUnauthorized)
	e.refused("signed for another user", e.credential(stranger.Id, false), http.StatusUnauthorized)
	e.refused("no such space", strings.Replace(good, e.space.Id, uuid.NewString(), 1), http.StatusUnauthorized)
	e.space.IsDeleted = true
	e.restrict(model.SpaceRestrictions{})
	e.refused("a deleted space", good, http.StatusUnauthorized)
}

// The space's restrictions hold for each event as they are then.
func TestSSESpaceRestrictions(t *testing.T) {
	e := setupSSE(t)
	limited := model.SpaceRestrictions{Active: true, LimitBuckets: true, Buckets: []model.SpaceBucketGrant{{Id: e.ids[0], ReadOnly: true}}}
	none := model.SpaceRestrictions{Active: true, Files: model.SpaceFilesNone}

	s := e.open(e.credential(e.owner.Id, true), "")
	e.change(e.ids...)
	s.wantFiles("unrestricted", e.ids...)
	e.restrict(limited)
	e.change(e.ids...)
	s.wantFiles("limited to a bucket", e.ids[0])
	e.change(e.ids[1])
	s.wantNothing("a bucket it's not granted")
	e.restrict(none)
	e.change(e.ids...)
	NotifyFilesChanged(nil)
	s.wantNothing("file storage switched off by its restrictions")
	e.restrict(model.SpaceRestrictions{Active: true, Files: model.SpaceFilesReadOnly, Locked: true})
	e.change(e.ids...)
	s.wantFiles("locked and read-only", e.ids...)

	// It opens as the file API does.
	for _, cli := range []bool{false, true} {
		credential := e.credential(e.owner.Id, cli)
		e.open(credential, "")
		e.restrict(limited)
		e.open(credential, "")
		e.restrict(none)
		e.refused("file storage switched off by its restrictions", credential, http.StatusForbidden)
		e.restrict(model.SpaceRestrictions{Active: true, Locked: true})
	}

	// A bucket deleted or no longer shared isn't one it can read.
	e.restrict(model.SpaceRestrictions{})
	s = e.open(e.credential(e.owner.Id, true), "")
	p, _ := filestore.PrincipalFor(e.owner)
	if err := e.store.DeleteBucket(p, e.owner.Username+"--two", true); err != nil {
		t.Fatal(err)
	}
	e.change(e.ids[1])
	s.wantNothing("a deleted bucket")

	// The template's setting, too.
	template, err := e.db.GetTemplate(e.space.TemplateId)
	if err != nil {
		t.Fatal(err)
	}
	template.DisableFileStorage = true
	if err := e.db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	e.change(e.ids[0])
	NotifyFilesChanged(nil)
	s.wantNothing("file storage switched off by the template")
	e.refused("file storage switched off by the template", e.credential(e.owner.Id, true), http.StatusForbidden)
}

func TestSSESpaceStreamEnds(t *testing.T) {
	for what, end := range map[string]func(e *sseEnv) error{
		"deleted": func(e *sseEnv) error { return service.GetSpaceService().DeleteSpace(e.space.Id, e.owner) },
		"transferred": func(e *sseEnv) error {
			to := accessUser(e.t, model.PermissionUseSpaces)
			req, _ := http.NewRequest(http.MethodPost, e.url+"/api/spaces/"+e.space.Id+"/transfer", strings.NewReader(`{"user_id":"`+to.Id+`"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+e.apiToken())
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					e.t.Errorf("transfer: status %d", resp.StatusCode)
				}
			}
			return err
		},
		"owner deactivated": func(e *sseEnv) error {
			e.owner.Active = false
			err := e.db.SaveUser(e.owner, nil)
			api_utils.NewApiUtilsUsers().UpdateUserSpaces(e.owner)
			return err
		},
		"owner deleted": func(e *sseEnv) error {
			e.space.NodeId = "elsewhere" // nothing here to remove
			e.restrict(model.SpaceRestrictions{})
			return api_utils.NewApiUtilsUsers().DeleteUser(e.owner)
		},
	} {
		t.Run(what, func(t *testing.T) {
			e := setupSSE(t)
			credential := e.credential(e.owner.Id, true)
			s := e.open(credential, "")
			if err := end(e); err != nil {
				t.Fatal(err)
			}
			s.wantEnd(what)
			e.refused(what, credential, http.StatusUnauthorized)
		})
	}
}

// API tokens follow their scopes; one without any, and a web session, hear
// everything.
func TestSSETokensAndSessions(t *testing.T) {
	e := setupSSE(t)

	s := e.open(e.apiToken(model.ScopeFiles, model.ScopeTunnels), "")
	e.publishOthers()
	s.wantNothing("other events, with the files scope")
	e.change(e.ids...)
	s.wantFiles("the files scope", e.ids...)
	// As for its user, a bucket just deleted is told of once more.
	p, _ := filestore.PrincipalFor(e.owner)
	if err := e.store.DeleteBucket(p, e.owner.Username+"--two", true); err != nil {
		t.Fatal(err)
	}
	e.change(e.ids[1])
	s.wantFiles("a bucket just deleted", e.ids[1])

	for _, scope := range []string{model.ScopeTunnels, model.ScopeMethods, model.ScopeMCP, model.ScopeBackup} {
		e.refused("only the "+scope+" scope", e.apiToken(scope), http.StatusForbidden)
	}
	e.refused("an unknown token", "nonsense", http.StatusUnauthorized)

	session := model.NewSession(&http.Request{Header: http.Header{}}, e.owner.Id)
	if err := database.GetSessionStorage().SaveSession(session); err != nil {
		t.Fatal(err)
	}
	for what, s := range map[string]*sseStream{"an unscoped token": e.open(e.apiToken(), ""), "a session": e.open("", session.Id)} {
		sse.PublishTemplatesChanged("t1")
		if got := s.next(); got != `{"type":"templates:changed","payload":{"id":"t1"}}` {
			t.Errorf("%s: got %q", what, got)
		}
		e.change(e.ids[0])
		s.wantFiles(what, e.ids[0])
	}

	s = e.open("", session.Id)
	sse.GetHub().InvalidateSession(session.Id)
	if got := s.next(); got != `{"type":"auth:required"}` {
		t.Errorf("a session logged out: got %q", got)
	}
	sse.GetHub().CloseSession(session.Id)
	s.wantEnd("a session closed")

	// A server without users, where ApiAuth lets requests through.
	middleware.HasUsers = false
	e.refused("no users", "", http.StatusUnauthorized)
	e.refused("no users, with a token", e.apiToken(), http.StatusUnauthorized)
	middleware.HasUsers = true

	// Nor may a call from inside the server hold a stream open.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/events", nil)
	HandleSSE(rr, req.WithContext(context.WithValue(req.Context(), "user", e.owner)))
	wantStatus(t, "in-process", rr, http.StatusUnauthorized)
}
