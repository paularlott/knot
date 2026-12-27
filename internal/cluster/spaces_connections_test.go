package cluster

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/api/api_utils"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/spaceconn"
)

// openConnection returns the context of a connection of the user's.
func openConnection(t *testing.T, userId, spaceId string) context.Context {
	t.Helper()
	db := database.GetInstance()
	user, err := db.GetUser(userId)
	if err != nil {
		t.Fatal(err)
	}
	space, err := db.GetSpace(spaceId)
	if err != nil {
		t.Fatal(err)
	}
	r, release, ok := spaceconn.Open(httptest.NewRequest(http.MethodGet, "/", nil), user, space, spaceconn.OwnerOrShared)
	if !ok {
		t.Fatalf("user %s is refused", userId)
	}
	t.Cleanup(release)
	return r.Context()
}

func wantEnded(t *testing.T, what string, ctx context.Context) {
	t.Helper()
	select {
	case <-ctx.Done():
	case <-time.After(30 * time.Second):
		t.Errorf("%s is still open", what)
	}
}

func wantOpen(t *testing.T, what string, ctx context.Context) {
	t.Helper()
	select {
	case <-ctx.Done():
		t.Errorf("%s was closed", what)
	case <-time.After(100 * time.Millisecond):
	}
}

// A share removed, or a space transferred, on another server closes the
// connections held here, without waiting for the space's agent.
func TestMergeSpacesClosesConnections(t *testing.T) {
	c := responsesCluster(t)
	ids, users := mergedSpaces(t, c, "", 2)
	answer := make(chan struct{})
	setKeysService(t, func(*model.Space) { <-answer })
	merged := make(chan struct{}, 10)
	merge := func(space *model.Space) {
		go func() {
			defer func() { merged <- struct{}{} }()
			if err := c.mergeSpaces([]*model.Space{space}); err != nil {
				t.Error(err)
			}
		}()
	}
	stored := func(space *model.Space) {
		t.Helper()
		if err := database.GetInstance().SaveSpace(space, nil); err != nil {
			t.Fatal(err)
		}
	}
	both := func(id string) *model.Space {
		space := sharedSpace(id, "", "")
		space.Shares = users
		return space
	}
	stored(both(ids[0]))
	stored(both(ids[1]))

	owner := openConnection(t, "owner", ids[0])
	removed := openConnection(t, users[0], ids[0])
	stays := openConnection(t, users[1], ids[0])
	elsewhere := openConnection(t, users[0], ids[1])

	merge(sharedSpace(ids[0], "", users[1]))
	wantEnded(t, "the connection of the person removed", removed)
	for what, ctx := range map[string]context.Context{"the owner's connection": owner, "that of someone still sharing": stays, "their connection to another space": elsewhere} {
		wantOpen(t, what, ctx)
	}

	transferred := sharedSpace(ids[0], "", users[1])
	transferred.UserId = users[0]
	merge(transferred)
	wantEnded(t, "the old owner's connection", owner)
	wantOpen(t, "that of someone still sharing", stays)

	close(answer)
	<-merged
	<-merged
}

// So does deactivating someone.
func TestMergeUsersClosesConnections(t *testing.T) {
	c := responsesCluster(t)
	ids, users := mergedSpaces(t, c, "", 1)
	prev := service.GetUserService()
	service.SetUserService(api_utils.NewApiUtilsUsers())
	t.Cleanup(func() { service.SetUserService(prev) })
	space := sharedSpace(ids[0], "", "")
	space.Shares = users
	if err := database.GetInstance().SaveSpace(space, nil); err != nil {
		t.Fatal(err)
	}

	gone, stays := openConnection(t, users[0], ids[0]), openConnection(t, users[1], ids[0])
	inactive := testUser(users[0], hlc.Now())
	inactive.Active = false
	if err := c.mergeUsers([]*model.User{inactive}); err != nil {
		t.Fatal(err)
	}
	wantEnded(t, "the connection of the person deactivated", gone)
	wantOpen(t, "that of someone else", stays)
}

// Deleting a space closes the connections whose check refuses a deleted one,
// as that of an event stream opened with the space's credential does.
func TestMergeDeletedSpaceClosesConnections(t *testing.T) {
	c := responsesCluster(t)
	ids, _ := mergedSpaces(t, c, "", 1)
	space, err := database.GetInstance().GetSpace(ids[0])
	if err != nil {
		t.Fatal(err)
	}
	r, release, ok := spaceconn.Open(httptest.NewRequest(http.MethodGet, "/", nil), &model.User{Id: "owner"}, space, func(_ *model.User, space *model.Space) bool {
		return !space.IsDeleted
	})
	if !ok {
		t.Fatal("refused")
	}
	t.Cleanup(release)
	other := openConnection(t, "owner", ids[0])

	deleted := sharedSpace(ids[0], "", "")
	deleted.IsDeleted = true
	if err := c.mergeSpaces([]*model.Space{deleted}); err != nil {
		t.Fatal(err)
	}
	wantEnded(t, "the connection that needs the space", r.Context())
	wantOpen(t, "the owner's other connection", other)
}
