package cluster

import (
	"strings"
	"sync"
	"testing"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/sse"
)

// fakeUserService calls onUpdate for a merged change to a user.
type fakeUserService struct {
	service.UserService
	onUpdate func()
}

func (s *fakeUserService) UpdateUserSpaces(*model.User) { s.onUpdate() }

func setUserService(t *testing.T, onUpdate func()) {
	t.Helper()
	prev := service.GetUserService()
	service.SetUserService(&fakeUserService{onUpdate: onUpdate})
	t.Cleanup(func() { service.SetUserService(prev) })
}

func testUser(id string, at hlc.Timestamp) *model.User {
	return &model.User{Id: id, Username: id, Email: id + "@knot.test", Active: true, UpdatedAt: at}
}

// A record can arrive several times at once, by gossip and by full sync: it is
// added once, and the newest copy is the one kept.
func TestMergeTogether(t *testing.T) {
	c := responsesCluster(t)
	setUserService(t, func() {})
	db := database.GetInstance()
	hub := sse.GetHub()
	hub.Start()
	t.Cleanup(hub.Shutdown)
	client := hub.NewClient("u", "s")

	const rounds, copies = 10, 8
	for name, record := range map[string]struct {
		merge  func(id string, at hlc.Timestamp) error
		stored func(id string) (hlc.Timestamp, error)
		remove func(id string) error
	}{
		"users": {
			func(id string, at hlc.Timestamp) error { return c.mergeUsers([]*model.User{testUser(id, at)}) },
			func(id string) (hlc.Timestamp, error) {
				user, err := db.GetUser(id)
				if err != nil {
					return 0, err
				}
				return user.UpdatedAt, nil
			},
			func(id string) error { return db.DeleteUser(testUser(id, 0)) },
		},
		"groups": {
			func(id string, at hlc.Timestamp) error {
				return c.mergeGroups([]*model.Group{{Id: id, Name: id, UpdatedAt: at}})
			},
			func(id string) (hlc.Timestamp, error) {
				group, err := db.GetGroup(id)
				if err != nil {
					return 0, err
				}
				return group.UpdatedAt, nil
			},
			func(id string) error { return db.DeleteGroup(&model.Group{Id: id}) },
		},
	} {
		// together merges a copy of a new record for each time, all at once.
		together := func(t *testing.T, times [copies]hlc.Timestamp) (id string) {
			t.Helper()
			id = model.NewResponse("", "", 0).Id
			start := make(chan struct{})
			var wg sync.WaitGroup
			for _, at := range times {
				wg.Go(func() {
					<-start
					if err := record.merge(id, at); err != nil {
						t.Error(err)
					}
				})
			}
			close(start)
			wg.Wait()
			return id
		}

		t.Run(name+", same copy", func(t *testing.T) {
			for range rounds {
				var times [copies]hlc.Timestamp
				at := hlc.Now()
				for i := range times {
					times[i] = at
				}
				id := together(t, times)

				// Each merge that adds the record tells the browsers
				hub.Broadcast(&sse.Event{Type: "end"})
				added := 0
				for msg := range client.Send() {
					if strings.Contains(string(msg), `"end"`) {
						break
					}
					if strings.Contains(string(msg), id) {
						added++
					}
				}
				if added != 1 {
					t.Fatalf("added %d times, want once", added)
				}
				record.remove(id) // merging reads them all
			}
		})

		t.Run(name+", older and newer copies", func(t *testing.T) {
			for range rounds {
				var times [copies]hlc.Timestamp
				for i := range times {
					times[i] = hlc.Now()
				}
				id := together(t, times)
				if at, err := record.stored(id); err != nil || at != times[copies-1] {
					t.Fatalf("stored the copy of %v, %v, want the newest, of %v", at, err, times[copies-1])
				}
				record.remove(id)
			}
		})
	}
}

// Updating a user's spaces can wait on their agents, so other merges of users
// must not wait for it.
func TestMergeUsersUpdatesSpacesUnlocked(t *testing.T) {
	c := responsesCluster(t)
	updates := 0
	setUserService(t, func() {
		updates++
		if !c.userMergeMux.TryLock() {
			t.Error("spaces updated with the lock held")
			return
		}
		c.userMergeMux.Unlock()
	})
	id := model.NewResponse("", "", 0).Id
	for range 2 {
		if err := c.mergeUsers([]*model.User{testUser(id, hlc.Now())}); err != nil {
			t.Fatal(err)
		}
	}
	if updates != 1 {
		t.Errorf("spaces updated %d times, want once", updates)
	}
}
