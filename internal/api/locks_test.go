package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/service"
)

// Every request that needs a lock says with 503 that the zone can't give any
// just now, and otherwise, with a status that isn't a server error, what holds
// the lock.
func TestLockRefused(t *testing.T) {
	user, space, store := restrictedFilesFixture(t)
	db := database.GetInstance()
	lock := &lockTransport{}
	service.SetTransport(lock) // put back by the fixture

	save := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	other := &model.User{Id: uuid.NewString(), Username: "other" + uuid.NewString()[:6], Email: uuid.NewString() + "@test.local", Active: true}
	save(db.SaveUser(other, nil))
	space.Stack = "shop"
	save(db.SaveSpace(space, nil))
	stopped := model.NewVolume("stopped", "volumes:\n  a:\n", user.Id, model.PlatformNomad)
	running := model.NewVolume("running", "volumes:\n  b:\n", user.Id, model.PlatformNomad)
	running.Active = true
	save(db.SaveVolume(stopped, nil))
	save(db.SaveVolume(running, nil))
	pool := model.NewPoolDefinition("workers", space.TemplateId, "", 2, user.Id)
	pool.Active, pool.LeaseMaxTime, pool.LeaseMaxExtensions = true, 600, 1
	save(db.SavePoolDefinition(pool, nil))
	free := &model.Space{Id: uuid.NewString(), Name: "free", UserId: user.Id, TemplateId: space.TemplateId, PoolId: pool.Id, IsDeployed: true}
	leased := &model.Space{Id: uuid.NewString(), Name: "leased", UserId: user.Id, TemplateId: space.TemplateId, PoolId: pool.Id, IsDeployed: true, LeaseId: uuid.NewString(), LeaseUserId: user.Id}
	save(db.SaveSpace(free, nil))
	save(db.SaveSpace(leased, nil))
	p, _ := filestore.PrincipalFor(user)
	snapshot, err := store.TakeSnapshot(p, user.Username+"--a", "")
	save(err)
	restore, _ := json.Marshal(apiclient.FileRestoreSnapshotRequest{Id: snapshot.Id})

	const (
		spaceHeld  = "the space is being started or changed by something else, try again shortly"
		volumeHeld = "the volume is being started or stopped by something else, try again shortly"
		memberHeld = "member is busy with another operation, retry shortly"
	)
	for _, tt := range []struct {
		name      string
		handler   http.HandlerFunc
		param, id string
		body      string
		what      string // the zone can't do
		status    int    // when something has the lock
		held      string
	}{
		{"start a space", HandleSpaceStart, "space_id", space.Id, "", "start spaces", 423, spaceHeld},
		{"start a stack", HandleStackStart, "stack_name", "shop", "", "start spaces", 423, "space \"" + space.Name + "\" is being started or changed by something else, try again shortly"},
		{"restart a stack", HandleStackRestart, "stack_name", "shop", "", "start spaces", 423, "space \"" + space.Name + "\" is being started or changed by something else, try again shortly"},
		{"restrict a space", HandleRestrictSpace, "space_id", space.Id, `{"files":"ro"}`, "change a space's restrictions", 423, spaceHeld},
		{"lift restrictions", HandleClearSpaceRestrictions, "space_id", space.Id, "", "change a space's restrictions", 423, spaceHeld},
		{"transfer a space", HandleSpaceTransfer, "space_id", space.Id, `{"user_id":"` + other.Id + `"}`, "transfer spaces", 423, spaceHeld},
		{"start a volume", HandleVolumeStart, "volume_id", stopped.Id, "", "start volumes", 423, volumeHeld},
		{"stop a volume", HandleVolumeStop, "volume_id", running.Id, "", "stop volumes", 423, volumeHeld},
		{"restore a snapshot", HandleRestoreFileSnapshot, "bucket", "a", string(restore), "restore snapshots", 409, "another restore in this bucket is running: try again"},
		{"lease a member", HandlePoolAcquire, "id_or_name", pool.Id, "{}", "lease pool members", 409, "no free pool member available"},
		{"extend a lease", HandleSpaceLeaseExtend, "space_id_or_name", leased.Id, "{}", "lease pool members", 400, memberHeld},
		{"release a lease", HandleSpaceLeaseRelease, "space_id_or_name", leased.Id, "", "lease pool members", 400, memberHeld},
		{"release and destroy", HandleSpaceLeaseRelease, "space_id_or_name", leased.Id + "?destroy=true", "", "lease pool members", 400, memberHeld},
	} {
		id, query, _ := strings.Cut(tt.id, "?")
		ask := func(refusal error) (int, string) {
			lock.refuse = refusal
			req := filesRequest("POST", "/?"+query, tt.body, user)
			req.SetPathValue(tt.param, id)
			rr := httptest.NewRecorder()
			tt.handler(rr, req)
			var res ErrorResponse
			json.Unmarshal(rr.Body.Bytes(), &res)
			return rr.Code, res.Error
		}
		if code, text := ask(service.ErrLockHeld); code != tt.status || text != tt.held {
			t.Errorf("%s, held: %d %q, want %d %q", tt.name, code, text, tt.status, tt.held)
		}
		for _, why := range []string{service.LocksRecovering, service.LocksNoLeader, service.LocksUnknown} {
			want := "the zone can't " + tt.what + " just now: " + why
			if code, text := ask(&service.LocksUnavailableError{Why: why}); code != http.StatusServiceUnavailable || text != want {
				t.Errorf("%s, no locks: %d %q, want 503 %q", tt.name, code, text, want)
			}
		}
	}
	if len(lock.locked) != 0 {
		t.Errorf("locked %v", lock.locked)
	}
}

// losingTransport gives a number of locks, and then none.
type losingTransport struct {
	lockTransport
	mu   sync.Mutex
	give int
	then error
}

func (l *losingTransport) LockResource(id string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.give--; l.give < 0 {
		return "", l.then
	}
	return "lock", nil
}

// refused is how many locks were asked for after the last it gave.
func (l *losingTransport) refused() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return max(0, -l.give)
}

func (*losingTransport) UnlockResource(string, string) {}

func (*losingTransport) GossipSpaceUsageSample(*model.SpaceUsageSample) {}

// stoppingContainer counts the spaces it is asked to stop, which do.
type stoppingContainer struct {
	service.Container
	stops *atomic.Int32
}

func (c stoppingContainer) StartSpace(*model.Space, *model.Template, *model.User) error { return nil }
func (c stoppingContainer) StopSpace(s *model.Space) error {
	c.stops.Add(1)
	s.IsDeployed = false
	return database.GetInstance().SaveSpace(s, []string{"IsDeployed"})
}

// A stack whose spaces can't all be locked is left running by a restart. If the
// locks go after that was seen to, the answer says that the stack is stopped.
func TestStackRestartWithoutLocks(t *testing.T) {
	setupDataAccessAudit(t)
	model.SetRoleCache(nil)
	db := database.GetInstance()
	user := &model.User{Id: uuid.NewString(), Username: "locks" + uuid.NewString()[:6], Roles: []string{model.RoleAdminUUID}, Active: true}
	user.Email = user.Username + "@test.local"
	if err := db.SaveUser(user, nil); err != nil {
		t.Fatal(err)
	}
	template := &model.Template{Id: uuid.NewString(), Name: "ok", Platform: model.PlatformDocker, Job: "image: x\n", Active: true}
	if err := db.SaveTemplate(template, nil); err != nil {
		t.Fatal(err)
	}
	prev := service.GetContainerService()
	t.Cleanup(func() { service.SetContainerService(prev) })

	none := &service.LocksUnavailableError{Why: service.LocksRecovering}
	for name, tt := range map[string]struct {
		give    int
		then    error
		status  int
		text    string
		stopped bool
	}{
		"no locks":             {0, none, 503, "the zone can't start spaces just now: ", false},
		"none for the second":  {1, none, 503, "the zone can't start spaces just now: ", false},
		"the second held":      {1, service.ErrLockHeld, 423, " is being started or changed by something else", false},
		"lost while it stops":  {2, none, 503, "the stack was stopped, but not all of it was started again: the zone can't start spaces just now: ", true},
		"held while it starts": {2, service.ErrLockHeld, 423, "the stack was stopped, but not all of it was started again: space ", true},
	} {
		t.Run(name, func(t *testing.T) {
			stack := "st" + uuid.NewString()[:6]
			for _, name := range []string{"web", "db"} {
				space := &model.Space{Id: uuid.NewString(), Name: stack + "-" + name, UserId: user.Id, TemplateId: template.Id, Stack: stack, IsDeployed: true}
				if err := db.SaveSpace(space, nil); err != nil {
					t.Fatal(err)
				}
			}
			locks := &losingTransport{give: tt.give, then: tt.then}
			service.SetTransport(locks) // put back by setupDataAccessAudit
			var stops atomic.Int32
			service.SetContainerService(stoppingContainer{stops: &stops})
			req := filesRequest("POST", "/restart", "", user)
			req.SetPathValue("stack_name", stack)
			rr := httptest.NewRecorder()
			HandleStackRestart(rr, req)
			var res ErrorResponse
			json.Unmarshal(rr.Body.Bytes(), &res)
			if rr.Code != tt.status || !strings.Contains(res.Error, tt.text) {
				t.Errorf("got %d %q, want %d %q", rr.Code, res.Error, tt.status, tt.text)
			}
			if got := stops.Load() != 0; got != tt.stopped {
				t.Errorf("stopped %v, want %v", got, tt.stopped)
			}
			// The answer comes with the first start refused: see the other one off
			// too, before what it uses is put back.
			for deadline := time.Now().Add(5 * time.Second); tt.stopped && locks.refused() < 2; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the other space's start wasn't tried")
				}
			}
		})
	}
}

// awayTransport gives locks in a cluster without the server spaces are on.
type awayTransport struct{ *losingTransport }

func (awayTransport) GetNodeByIDString(string) *gossip.Node { return nil }

// A restart of a stack that its start would refuse gives the start's answer and
// stops nothing.
func TestStackRestartRefusedAsStart(t *testing.T) {
	user, space, _ := restrictedFilesFixture(t)
	service.SetTransport(awayTransport{&losingTransport{give: 1000}}) // put back by the fixture
	db := database.GetInstance()
	if err := db.SaveCfgValue(&model.CfgValue{Name: "node_id", Value: "here"}); err != nil {
		t.Fatal(err)
	}
	prev := service.GetContainerService()
	t.Cleanup(func() { service.SetContainerService(prev) })
	bridged := &model.Template{Id: uuid.NewString(), Name: "bridged", Platform: model.PlatformKvm, Job: "network: br0\n", Active: true}
	restricted := &model.Template{Id: uuid.NewString(), Name: "restricted", Platform: model.PlatformNomad, Job: "job \"x\" {}\nrestrictions: {}\n", Active: true}
	for _, template := range []*model.Template{bridged, restricted} {
		if err := db.SaveTemplate(template, nil); err != nil {
			t.Fatal(err)
		}
	}
	if !bridged.IsKvmBridged() {
		t.Fatal("the template is not bridged")
	}

	for name, tt := range map[string]struct {
		edit   func(first, second *model.Space)
		status int
		text   string
	}{
		"server gone":         {func(_, s *model.Space) { s.NodeId = "gone" }, 423, "which is no longer in the cluster"},
		"no template":         {func(_, s *model.Space) { s.TemplateId = uuid.NewString() }, 500, "template not found"},
		"restrictions":        {func(_, s *model.Space) { s.TemplateId = restricted.Id }, 400, "cannot be started"},
		"no address":          {func(_, s *model.Space) { s.TemplateId = bridged.Id }, 423, "no IP address"},
		"being deleted":       {func(_, s *model.Space) { s.IsDeleting = true }, 500, "has been deleted"},
		"outside dependency":  {func(_, s *model.Space) { s.DependsOn = []string{uuid.NewString()} }, 500, "external dependency"},
		"circular dependency": {func(f, s *model.Space) { f.DependsOn, s.DependsOn = []string{s.Id}, []string{f.Id} }, 500, "possible dependency cycle"},
		"none":                {func(f, s *model.Space) { s.DependsOn = []string{f.Id} }, 202, ""},
	} {
		t.Run(name, func(t *testing.T) {
			stack := "st" + uuid.NewString()[:6]
			first := &model.Space{Id: uuid.NewString(), Name: stack + "-a", UserId: user.Id, TemplateId: space.TemplateId, Stack: stack}
			second := &model.Space{Id: uuid.NewString(), Name: stack + "-b", UserId: user.Id, TemplateId: space.TemplateId, Stack: stack}
			tt.edit(first, second)
			ask := func(handler http.HandlerFunc, running bool) (int, string, int32) {
				for _, s := range []*model.Space{first, second} {
					// For a start the first runs already, unless it can't by itself
					s.IsDeployed = running || (s == first && len(first.DependsOn) == 0)
					if err := db.SaveSpace(s, nil); err != nil {
						t.Fatal(err)
					}
				}
				var stops atomic.Int32
				service.SetContainerService(startingContainer{stoppingContainer{stops: &stops}})
				req := filesRequest("POST", "/", "", user)
				req.SetPathValue("stack_name", stack)
				rr := httptest.NewRecorder()
				handler(rr, req)
				var res ErrorResponse
				json.Unmarshal(rr.Body.Bytes(), &res)
				return rr.Code, res.Error, stops.Load()
			}
			code, text, stops := ask(HandleStackRestart, true)
			if code != tt.status || !strings.Contains(text, tt.text) {
				t.Errorf("restart: %d %q, want %d %q", code, text, tt.status, tt.text)
			}
			if (stops != 0) != (tt.status == http.StatusAccepted) {
				t.Errorf("the restart stopped %d spaces", stops)
			}
			if startCode, startText, _ := ask(HandleStackStart, false); startCode != code || startText != text {
				t.Errorf("start: %d %q, restart: %d %q", startCode, startText, code, text)
			}
		})
	}
}

// startingContainer is a stoppingContainer whose spaces start too.
type startingContainer struct{ stoppingContainer }

func (startingContainer) StartSpace(s *model.Space, _ *model.Template, _ *model.User) error {
	s.IsDeployed = true
	return database.GetInstance().SaveSpace(s, []string{"IsDeployed"})
}
