package api

import (
	"github.com/paularlott/knot/internal/api/api_utils"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/sse"
)

// NotifyFilesChanged tells each connected user what changed in the buckets
// they can see, or could until the change: a user hears nothing of buckets
// that aren't theirs or shared with them. An empty list, when too much
// changed to name, goes to every user able to use file storage. A stream
// opened with a space's own credential hears only of buckets the space can
// read now.
func NotifyFilesChanged(changes []filestore.BucketChanges) {
	store := filestore.Get()
	if store == nil {
		return
	}
	db := database.GetInstance()
	for _, userId := range sse.GetHub().UserIds() {
		user, err := db.GetUser(userId)
		if err != nil || user == nil {
			continue
		}
		p, ok := filestore.PrincipalFor(user)
		if !ok {
			continue
		}
		if visible, files, ok := visibleChanges(changes, p, store.MaySee); ok {
			sse.PublishFilesChanged(userId, visible, files)
		}
	}

	for _, client := range sse.GetHub().FilesClients() {
		p, err := filesClientPrincipal(client)
		if err != nil {
			// What it may hear can't be told now: end its stream, so it opens
			// another and catches up.
			log.WithGroup("sse").Warn("closing event stream, its access can't be checked", "user_id", client.UserId(), "space_id", client.SpaceId(), "error", err)
			sse.GetHub().CloseSession(client.SessionId())
			continue
		}
		if p == nil {
			continue
		}
		sees := store.MaySee
		if client.SpaceId() != "" {
			sees = store.MayRead
		}
		if visible, files, ok := visibleChanges(changes, p, sees); ok {
			sse.PublishFilesChangedTo(client, visible, files)
		}
	}
}

// visibleChanges picks out the changes in the buckets p sees; ok is false
// when there is nothing to tell them.
func visibleChanges(changes []filestore.BucketChanges, p *filestore.Principal, sees func(*filestore.Principal, string) bool) (visible []string, files []sse.FileChange, ok bool) {
	for _, bc := range changes {
		if !sees(p, bc.BucketId) {
			continue
		}
		visible = append(visible, bc.BucketId)
		for _, f := range bc.Files {
			files = append(files, sse.FileChange{BucketId: bc.BucketId, Key: f.Key, Writer: f.Writer})
		}
	}
	return visible, files, len(changes) == 0 || len(visible) > 0
}

// filesClientPrincipal returns who a files-only stream acts as in file
// storage now, by the rules of the file API (FileStorageAllowed and
// filesContext), or nil when it may not use it.
func filesClientPrincipal(client *sse.Client) (*filestore.Principal, error) {
	db := database.GetInstance()
	user, err := db.GetUser(client.UserId())
	if err != nil {
		return nil, err
	}
	p, ok := filestore.PrincipalFor(user)
	if !ok {
		return nil, nil
	}
	if client.SpaceId() == "" {
		return p, nil
	}
	space, err := db.GetSpace(client.SpaceId())
	if err != nil {
		return nil, err
	}
	if !ownsLiveSpace(user, space) {
		return nil, nil
	}
	var template *model.Template
	if space.TemplateId != "" {
		if template, err = db.GetTemplate(space.TemplateId); err != nil {
			return nil, err
		}
	}
	if api_utils.FileStorageRefusal(space, template) != "" {
		return nil, nil
	}
	limitToSpace(p, space, service.SpaceRestrictions(space) != nil)
	return p, nil
}
