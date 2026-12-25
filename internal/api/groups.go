package api

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/util/audit"
	"github.com/paularlott/knot/internal/util/rest"
	"github.com/paularlott/knot/internal/util/validate"
)

func HandleGetGroups(w http.ResponseWriter, r *http.Request) {
	groups, err := database.GetInstance().GetGroups()
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Build a json array of data to return to the client
	data := apiclient.GroupInfoList{
		Count:  0,
		Groups: []apiclient.GroupInfo{},
	}

	for _, group := range groups {
		if group.IsDeleted {
			continue
		}

		g := apiclient.GroupInfo{
			Id:            group.Id,
			Name:          group.Name,
			MaxSpaces:     group.MaxSpaces,
			ComputeUnits:  group.ComputeUnits,
			StorageUnits:  group.StorageUnits,
			MaxTunnels:    group.MaxTunnels,
			FileStorageMB: group.FileStorageMB,
			MaxBuckets:    group.MaxBuckets,
		}
		data.Groups = append(data.Groups, g)
		data.Count++
	}

	rest.WriteResponse(http.StatusOK, w, r, data)
}

// refuseTakenGroupName answers the request and returns true if name, in any
// case, is another live group's. current is the group being updated, nil for
// a new one: it may keep its own name, even one another group shares.
func refuseTakenGroupName(w http.ResponseWriter, r *http.Request, name string, current *model.Group) bool {
	if current != nil && strings.EqualFold(strings.TrimSpace(current.Name), name) {
		return false
	}
	groups, err := database.GetInstance().GetGroups()
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return true
	}
	for _, g := range groups {
		if !g.IsDeleted && (current == nil || g.Id != current.Id) && strings.EqualFold(strings.TrimSpace(g.Name), name) {
			rest.WriteResponse(http.StatusConflict, w, r, ErrorResponse{Error: fmt.Sprintf("Group with name %q already exists", name)})
			return true
		}
	}
	return false
}

func HandleUpdateGroup(w http.ResponseWriter, r *http.Request) {
	groupId := r.PathValue("group_id")

	if !validate.UUID(groupId) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid group ID"})
		return
	}

	request := apiclient.GroupRequest{}
	err := rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	request.Name = strings.TrimSpace(request.Name)
	if !validate.Required(request.Name) || !validate.MaxLength(request.Name, 64) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid user group name"})
		return
	}
	if !validate.IsNumber(int(request.MaxSpaces), 0, 10000) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid max spaces"})
		return
	}
	if !validate.IsPositiveNumber(int(request.ComputeUnits)) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid compute units"})
		return
	}
	if !validate.IsPositiveNumber(int(request.StorageUnits)) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid storage units"})
		return
	}
	if !validate.IsPositiveNumber(int(request.MaxTunnels)) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid tunnel limit"})
		return
	}

	db := database.GetInstance()
	user := r.Context().Value("user").(*model.User)

	group, err := db.GetGroup(groupId)
	if err != nil || group.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Group not found"})
		return
	}

	if refuseTakenGroupName(w, r, request.Name, group) {
		return
	}

	group.Name = request.Name
	group.UpdatedUserId = user.Id
	group.MaxSpaces = request.MaxSpaces
	group.ComputeUnits = request.ComputeUnits
	group.StorageUnits = request.StorageUnits
	group.MaxTunnels = request.MaxTunnels
	group.FileStorageMB = request.FileStorageMB
	group.MaxBuckets = request.MaxBuckets
	group.UpdatedAt = hlc.Now()
	group.UpdatedUserId = user.Id

	err = db.SaveGroup(group)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	service.GetTransport().GossipGroup(group)
	sse.PublishGroupsChanged(group.Id)

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventGroupUpdate,
		fmt.Sprintf("Updated group %s", group.Name),
		&map[string]interface{}{
			"group_id":   group.Id,
			"group_name": group.Name,
		},
	)

	w.WriteHeader(http.StatusOK)
}

func HandleCreateGroup(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)

	request := apiclient.GroupRequest{}
	err := rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	request.Name = strings.TrimSpace(request.Name)
	if !validate.Required(request.Name) || !validate.MaxLength(request.Name, 64) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid user group name"})
		return
	}
	if !validate.IsNumber(int(request.MaxSpaces), 0, 10000) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid max spaces"})
		return
	}
	if !validate.IsPositiveNumber(int(request.ComputeUnits)) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid compute units"})
		return
	}
	if !validate.IsPositiveNumber(int(request.StorageUnits)) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid storage units"})
		return
	}
	if !validate.IsPositiveNumber(int(request.MaxTunnels)) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid tunnel limit"})
		return
	}

	if refuseTakenGroupName(w, r, request.Name, nil) {
		return
	}

	group := model.NewGroup(request.Name, user.Id, request.MaxSpaces, request.ComputeUnits, request.StorageUnits, request.MaxTunnels)
	group.FileStorageMB = request.FileStorageMB
	group.MaxBuckets = request.MaxBuckets

	err = database.GetInstance().SaveGroup(group)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	service.GetTransport().GossipGroup(group)
	sse.PublishGroupsChanged(group.Id)

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventGroupCreate,
		fmt.Sprintf("Created group %s", group.Name),
		&map[string]interface{}{
			"group_id":   group.Id,
			"group_name": group.Name,
		},
	)

	// Return the ID
	rest.WriteResponse(http.StatusCreated, w, r, apiclient.GroupResponse{
		Status: true,
		Id:     group.Id,
	})
}

func HandleDeleteGroup(w http.ResponseWriter, r *http.Request) {
	groupId := r.PathValue("group_id")

	if !validate.UUID(groupId) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid group ID"})
		return
	}

	db := database.GetInstance()
	group, err := db.GetGroup(groupId)
	if err != nil || group.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Group not found"})
		return
	}

	user := r.Context().Value("user").(*model.User)

	// Delete the group
	group.IsDeleted = true
	group.UpdatedAt = hlc.Now()
	group.UpdatedUserId = user.Id
	err = db.SaveGroup(group)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	service.GetTransport().GossipGroup(group)
	sse.PublishGroupsDeleted(group.Id)

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventGroupDelete,
		fmt.Sprintf("Deleted group %s", group.Name),
		&map[string]interface{}{
			"group_id":   group.Id,
			"group_name": group.Name,
		},
	)

	w.WriteHeader(http.StatusOK)
}

func HandleGetGroup(w http.ResponseWriter, r *http.Request) {
	groupId := r.PathValue("group_id")

	if !validate.UUID(groupId) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid group ID"})
		return
	}

	db := database.GetInstance()
	group, err := db.GetGroup(groupId)
	if err != nil {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	if group == nil {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Group not found"})
		return
	}

	data := apiclient.GroupInfo{
		Id:            group.Id,
		Name:          group.Name,
		MaxSpaces:     group.MaxSpaces,
		ComputeUnits:  group.ComputeUnits,
		StorageUnits:  group.StorageUnits,
		MaxTunnels:    group.MaxTunnels,
		FileStorageMB: group.FileStorageMB,
		MaxBuckets:    group.MaxBuckets,
	}

	rest.WriteResponse(http.StatusOK, w, r, data)
}
