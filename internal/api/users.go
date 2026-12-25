package api

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/api/api_utils"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/filestore"
	"github.com/paularlott/knot/internal/middleware"
	"github.com/paularlott/knot/internal/plugins"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/tunnel_server"
	"github.com/paularlott/knot/internal/util"
	"github.com/paularlott/knot/internal/util/audit"
	"github.com/paularlott/knot/internal/util/crypt"
	"github.com/paularlott/knot/internal/util/rest"
	"github.com/paularlott/knot/internal/util/validate"
)

func encryptSSHPrivateKey(privateKey string) (string, error) {
	privateKey = strings.TrimSpace(privateKey)
	if privateKey == "" {
		return "", nil
	}

	cfg := config.GetServerConfig()
	encrypted := crypt.EncryptB64Safe(cfg.EncryptionKey, privateKey)
	if encrypted == "" {
		return "", fmt.Errorf("invalid encryption key")
	}

	return encrypted, nil
}

func decryptSSHPrivateKey(privateKey string) string {
	privateKey = crypt.DecryptB64Safe(config.GetServerConfig().EncryptionKey, privateKey)
	if !validate.SSHPrivateKey(privateKey) {
		return ""
	}

	return strings.TrimSpace(privateKey)
}

type createUserRequest struct {
	apiclient.CreateUserRequest
	ServicePassword string `json:"service_password" msgpack:"service_password"`
	SSHPrivateKey   string `json:"ssh_private_key" msgpack:"ssh_private_key"`
}

type updateUserRequest struct {
	apiclient.UpdateUserRequest
	SSHPrivateKey string `json:"ssh_private_key" msgpack:"ssh_private_key"`
}

func HandleCreateUser(w http.ResponseWriter, r *http.Request) {
	newUserId := ""

	db := database.GetInstance()
	request := createUserRequest{}

	err := rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Validate
	if !validate.NewUsername(request.Username) ||
		!validate.Password(request.Password) ||
		!validate.Email(request.Email) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid username, password, or email given for new user"})
		return
	}
	if !validate.OneOf(request.PreferredShell, []string{"bash", "zsh", "fish", "sh"}) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid shell"})
		return
	}
	if !validate.MaxLength(request.SSHPublicKey, 16*1024) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "SSH public key too long"})
		return
	}
	if !validate.SSHPublicKeys(request.SSHPublicKey) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid SSH public key format"})
		return
	}
	if request.SSHPrivateKey != "" || request.ServicePassword != "" {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "SSH private key and service password can only be set by the owning user"})
		return
	}
	if !validate.OneOf(request.Timezone, util.Timezones) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid timezone"})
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
	if !validate.MaxLength(request.GitHubUsername, 255) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "GitHub username too long"})
		return
	}

	// Check roles give are present in the system, if not drop them
	userRoles := []string{}
	for _, role := range request.Roles {
		if model.RoleExists(role) {
			userRoles = append(userRoles, role)
		}
	}

	// The first user of a new server runs it, and is the one to take
	// backups: they are given the Admin role and a Backup User role made
	// for the purpose, an ordinary role that can be edited or removed.
	if !middleware.HasUsers {
		backupRole, err := ensureBackupRole(db)
		if err != nil {
			rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: "Failed to create the backup role: " + err.Error()})
			return
		}
		for _, role := range []string{model.RoleAdminUUID, backupRole.Id} {
			if !slices.Contains(userRoles, role) {
				userRoles = append(userRoles, role)
			}
		}
	} else if err := checkRoleGrant(r.Context().Value("user").(*model.User), userRoles); err != nil {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Check the groups are present in the system
	for _, groupId := range request.Groups {
		_, err := db.GetGroup(groupId)
		if err != nil {
			rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: fmt.Sprintf("Group %s does not exist", groupId)})
			return
		}
	}

	// Create the user
	userNew := model.NewUser(request.Username, request.Email, request.Password, userRoles, request.Groups, request.SSHPublicKey, request.PreferredShell, request.Timezone, request.MaxSpaces, request.GitHubUsername, request.ComputeUnits, request.StorageUnits, request.MaxTunnels)
	userNew.FileStorageMB = request.FileStorageMB
	userNew.MaxBuckets = request.MaxBuckets
	err = db.SaveUser(userNew, nil)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	service.GetTransport().GossipUser(userNew)
	sse.PublishUsersChanged(userNew.Id)

	newUserId = userNew.Id

	// Don't log the initial setup
	if middleware.HasUsers {
		user := r.Context().Value("user").(*model.User)
		audit.LogWithRequest(r,
			user.Username,
			model.AuditActorTypeUser,
			model.AuditEventUserCreate,
			fmt.Sprintf("Created user %s (%s)", userNew.Username, userNew.Email),
			&map[string]interface{}{
				"user_id":       userNew.Id,
				"user_name":     userNew.Username,
				"user_email":    userNew.Email,
				"roles":         model.RoleNames(userRoles),
				"granted_admin": userNew.IsAdmin(),
			},
		)
	}

	// Tell the middleware that users are present
	middleware.HasUsers = true

	// Return the user ID
	rest.WriteResponse(http.StatusCreated, w, r, &apiclient.CreateUserResponse{
		Status: true,
		UserId: newUserId,
	})
}

// totpSecretMask stands in for a TOTP secret the caller may not read: it shows
// one is set. Sent back in an update it leaves the secret as it is.
const totpSecretMask = "********"

func HandleGetUser(w http.ResponseWriter, r *http.Request) {
	var user *model.User
	var activeUser *model.User = nil
	var err error

	db := database.GetInstance()

	if r.Context().Value("user") != nil {
		activeUser = r.Context().Value("user").(*model.User)
	}

	userId := r.PathValue("user_id")

	// Support lookup by both ID and username
	if validate.UUID(userId) {
		user, err = db.GetUser(userId)
	} else {
		user, err = db.GetUserByUsername(userId)
	}

	if err != nil || user.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "user not found"})
		return
	}

	// Get the users usage
	cfg := config.GetServerConfig()
	usage, err := database.GetUserUsage(user.Id, cfg.Zone)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Build a json array of data to return to the client
	current := activeUser != nil && user.Id == activeUser.Id
	userData := apiclient.UserResponse{
		Id:                         user.Id,
		Username:                   user.Username,
		Email:                      user.Email,
		Roles:                      user.Roles,
		Groups:                     user.Groups,
		LinkedUsers:                linkedUserInfos(db, user),
		Active:                     user.Active,
		MaxSpaces:                  user.MaxSpaces,
		ComputeUnits:               user.ComputeUnits,
		StorageUnits:               user.StorageUnits,
		MaxTunnels:                 user.MaxTunnels,
		FileStorageMB:              user.FileStorageMB,
		MaxBuckets:                 user.MaxBuckets,
		SSHPublicKey:               user.SSHPublicKey,
		GitHubUsername:             user.GitHubUsername,
		PreferredShell:             user.PreferredShell,
		TOTPSecret:                 user.TOTPSecret,
		Timezone:                   user.Timezone,
		Current:                    current,
		LastLoginAt:                nil,
		CreatedAt:                  user.CreatedAt.UTC(),
		UpdatedAt:                  user.UpdatedAt.Time().UTC(),
		NumberSpaces:               usage.NumberSpaces,
		NumberSpacesDeployed:       usage.NumberSpacesDeployed,
		NumberSpacesDeployedInZone: usage.NumberSpacesDeployedInZone,
		UsedComputeUnits:           usage.ComputeUnits,
		UsedStorageUnits:           usage.StorageUnits,
		UsedTunnels:                tunnel_server.CountUserTunnels(user.Id),
	}

	// Only the user gets it, and not through a space's own credential, which
	// has no use for their second sign-in factor.
	if spaceId, _ := r.Context().Value("space_id").(string); user.TOTPSecret != "" && (!current || spaceId != "") {
		userData.TOTPSecret = totpSecretMask
	}
	if current {
		userData.ServicePassword = user.ServicePassword
		userData.SSHPrivateKey = decryptSSHPrivateKey(user.SSHPrivateKey)
	}

	// A restricted space doesn't get its owner's credentials either, as with
	// whoami. Blank ones sent back in an update are left as they are.
	if spaceId, _ := r.Context().Value("space_id").(string); spaceId != "" {
		if space := api_utils.RequestSpace(r); space == nil || space.Restrictions.Active {
			userData.ServicePassword = ""
			userData.SSHPrivateKey = ""
		}
	}

	if user.LastLoginAt != nil {
		t := user.LastLoginAt.UTC()
		userData.LastLoginAt = &t
	}

	rest.WriteResponse(http.StatusOK, w, r, &userData)
}

// linkedUserInfos resolves a user's become-list ids to id/username pairs
// for API responses. Unresolvable ids (deleted users) are skipped.
func linkedUserInfos(db database.DbDriver, user *model.User) []apiclient.LinkedUserInfo {
	if len(user.LinkedUsers) == 0 {
		return []apiclient.LinkedUserInfo{}
	}
	out := make([]apiclient.LinkedUserInfo, 0, len(user.LinkedUsers))
	for _, id := range user.LinkedUsers {
		member, err := db.GetUser(id)
		if err != nil || member == nil {
			continue
		}
		out = append(out, apiclient.LinkedUserInfo{Id: member.Id, Username: member.Username})
	}
	return out
}

// HandleLinkUser grants one user the ability to become another: the linked
// user joins target's become-list, so target's profile menu offers it. The
// grant is one way — the linked user cannot become target.
func HandleLinkUser(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	db := database.GetInstance()

	target, err := db.GetUser(r.PathValue("user_id"))
	if err != nil || target == nil || target.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "user not found"})
		return
	}
	linked, err := db.GetUser(r.PathValue("linked_user_id"))
	if err != nil || linked == nil || linked.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "linked user not found"})
		return
	}
	if target.Id == linked.Id {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "cannot link a user to itself"})
		return
	}

	model.LinkUsers(target, linked)
	if err := db.SaveUser(target, []string{"LinkedUsers", "UpdatedAt"}); err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	service.GetTransport().GossipUser(target)

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventUserLink,
		fmt.Sprintf("Granted %s become access to %s", target.Username, linked.Username),
		&map[string]interface{}{
			"user_id":        target.Id,
			"linked_user":    linked.Username,
			"linked_user_id": linked.Id,
		},
	)

	rest.WriteResponse(http.StatusOK, w, r, &apiclient.CreateUserResponse{Status: true})
}

// HandleUnlinkUser removes one user from another's become-list. The
// unlinked user's own list is untouched — links were only ever one way.
func HandleUnlinkUser(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	db := database.GetInstance()

	target, err := db.GetUser(r.PathValue("user_id"))
	if err != nil || target == nil || target.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "user not found"})
		return
	}
	linked, err := db.GetUser(r.PathValue("linked_user_id"))
	if err != nil || linked == nil || linked.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "linked user not found"})
		return
	}

	model.UnlinkUser(target, linked)
	if err := db.SaveUser(target, []string{"LinkedUsers", "UpdatedAt"}); err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	service.GetTransport().GossipUser(target)

	// Deliberately no session revocation: a session the linking user
	// already has switched into the unlinked account keeps running until
	// it switches back or expires — kicking an admin's live session out
	// proved worse than the short overlap. The link is still gone, so it
	// cannot switch in again.

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventUserUnlink,
		fmt.Sprintf("Revoked %s become access to %s", target.Username, linked.Username),
		&map[string]interface{}{
			"user_id":        target.Id,
			"linked_user":    linked.Username,
			"linked_user_id": linked.Id,
		},
	)

	rest.WriteResponse(http.StatusOK, w, r, &apiclient.CreateUserResponse{Status: true})
}

func HandleWhoAmI(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)

	// Build a json array of data to return to the client
	userData := apiclient.UserResponse{
		Id:              user.Id,
		Username:        user.Username,
		Email:           user.Email,
		ServicePassword: user.ServicePassword,
		Roles:           user.Roles,
		Groups:          user.Groups,
		Active:          user.Active,
		MaxSpaces:       user.MaxSpaces,
		ComputeUnits:    user.ComputeUnits,
		StorageUnits:    user.StorageUnits,
		MaxTunnels:      user.MaxTunnels,
		FileStorageMB:   user.FileStorageMB,
		MaxBuckets:      user.MaxBuckets,
		SSHPublicKey:    user.SSHPublicKey,
		SSHPrivateKey:   decryptSSHPrivateKey(user.SSHPrivateKey),
		GitHubUsername:  user.GitHubUsername,
		PreferredShell:  user.PreferredShell,
		Timezone:        user.Timezone,
		Current:         true,
		LastLoginAt:     nil,
		CreatedAt:       user.CreatedAt.UTC(),
		UpdatedAt:       user.UpdatedAt.Time().UTC(),
	}

	if user.LastLoginAt != nil {
		t := user.LastLoginAt.UTC()
		userData.LastLoginAt = &t
	}

	// Scoped API tokens learn only their owner's identity, not their owner's
	// credentials: a tunnels-only key needs the username to build tunnel
	// URLs, not the SSH keys or service password.
	if token, _ := r.Context().Value("access_token").(*model.Token); token != nil && len(token.Scopes) > 0 {
		userData.ServicePassword = ""
		userData.SSHPublicKey = ""
		userData.SSHPrivateKey = ""
	}

	// A space's own credential learns which space it is. A restricted space
	// doesn't get its owner's credentials either: with them it could sign in
	// to the owner's other spaces and step around its restrictions.
	if space := api_utils.RequestSpace(r); space != nil {
		userData.SpaceId = space.Id
		if space.Restrictions.Active {
			userData.ServicePassword = ""
			userData.SSHPrivateKey = ""
		}
	}

	rest.WriteResponse(http.StatusOK, w, r, &userData)
}

func HandleUpdateOwnSSHPublicKey(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	request := apiclient.UpdateOwnSSHPublicKeyRequest{}

	if err := rest.DecodeRequestBody(w, r, &request); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	if !validate.MaxLength(request.SSHPublicKey, 16*1024) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "SSH public key too long"})
		return
	}
	if !validate.SSHPublicKeys(request.SSHPublicKey) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid SSH public key format"})
		return
	}
	if !validate.MaxLength(request.GitHubUsername, 255) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "GitHub username too long"})
		return
	}

	db := database.GetInstance()
	user.SSHPublicKey = request.SSHPublicKey
	user.GitHubUsername = request.GitHubUsername
	user.UpdatedAt = hlc.Now()

	if err := db.SaveUser(user, []string{"SSHPublicKey", "GitHubUsername", "UpdatedAt"}); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	service.GetTransport().GossipUser(user)
	sse.PublishUsersChanged(user.Id)
	go service.GetUserService().UpdateUserSpaces(user)

	w.WriteHeader(http.StatusOK)
}

func HandleUpdateOwnSSHPrivateKey(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	request := apiclient.UpdateOwnSSHPrivateKeyRequest{}

	if err := rest.DecodeRequestBody(w, r, &request); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	if !validate.MaxLength(request.SSHPrivateKey, 64*1024) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "SSH private key too long"})
		return
	}
	if !validate.SSHPrivateKey(request.SSHPrivateKey) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid SSH private key format"})
		return
	}

	db := database.GetInstance()
	sshPrivateKey, err := encryptSSHPrivateKey(request.SSHPrivateKey)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: "Invalid encryption key"})
		return
	}
	user.SSHPrivateKey = sshPrivateKey
	user.UpdatedAt = hlc.Now()

	if err := db.SaveUser(user, []string{"SSHPrivateKey", "UpdatedAt"}); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	service.GetTransport().GossipUser(user)
	sse.PublishUsersChanged(user.Id)
	go service.GetUserService().UpdateUserSpaces(user)

	w.WriteHeader(http.StatusOK)
}

// HandleGetOwnNavPreferences returns the current user's pinned (starred)
// sidebar URLs in their stored display order.
func HandleGetOwnNavPreferences(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	rest.WriteResponse(http.StatusOK, w, r, &apiclient.NavPreferences{Starred: user.GetNavStarred()})
}

// HandleUpdateOwnNavPreferences replaces the current user's pinned sidebar
// ordering. Core URLs are validated against apiclient.ValidNavURLs; plugin
// menu URLs against the plugin menus this user can currently see (the same
// gate the sidebar renders by), so an item is pinnable exactly when it is
// visible and arbitrary strings still can't enter the preferences blob.
// Entries are de-duplicated preserving order; an empty slice clears the
// preference, returning the sidebar to its default layout.
func HandleUpdateOwnNavPreferences(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	request := apiclient.UpdateOwnNavPreferencesRequest{}

	if err := rest.DecodeRequestBody(w, r, &request); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	var pluginMenuURLs map[string]bool
	if registry := plugins.GetRegistry(); registry != nil {
		pluginMenuURLs = registry.VisibleMenuURLs(user)
	}

	seen := make(map[string]bool, len(request.Starred))
	cleaned := make([]string, 0, len(request.Starred))
	for _, u := range request.Starred {
		if (apiclient.ValidNavURLs[u] || pluginMenuURLs[u]) && !seen[u] {
			seen[u] = true
			cleaned = append(cleaned, u)
		}
	}

	user.SetNavStarred(cleaned)
	user.UpdatedAt = hlc.Now()

	if err := database.GetInstance().SaveUser(user, []string{"Preferences", "UpdatedAt"}); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	service.GetTransport().GossipUser(user)
	sse.PublishUsersChanged(user.Id)

	rest.WriteResponse(http.StatusOK, w, r, &apiclient.NavPreferences{Starred: user.GetNavStarred()})
}

func HandleGetUsers(w http.ResponseWriter, r *http.Request) {
	activeUser := r.Context().Value("user").(*model.User)
	requiredState := r.URL.Query().Get("state")
	inZone := r.URL.Query().Get("zone")

	if requiredState == "" {
		requiredState = "all"
	}

	// If no zone given then use the servers
	cfg := config.GetServerConfig()
	if inZone == "" {
		inZone = cfg.Zone
	}

	var userData = &apiclient.UserInfoList{
		Count: 0,
		Users: []apiclient.UserInfo{},
	}

	db := database.GetInstance()
	users, err := db.GetUsers()
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	for _, user := range users {
		if user.IsDeleted {
			continue
		}

		if requiredState == "all" || (requiredState == "active" && user.Active) || (requiredState == "inactive" && !user.Active) {
			data := apiclient.UserInfo{}

			data.Id = user.Id
			data.Username = user.Username
			data.Email = user.Email
			data.Roles = user.Roles
			data.Groups = user.Groups
			data.Active = user.Active
			data.MaxSpaces = user.MaxSpaces
			data.ComputeUnits = user.ComputeUnits
			data.StorageUnits = user.StorageUnits
			data.MaxTunnels = user.MaxTunnels
			data.FileStorageMB = user.FileStorageMB
			data.MaxBuckets = user.MaxBuckets
			data.Current = user.Id == activeUser.Id
			// Marks accounts with linked subaccounts on the users list.
			data.HasLinkedUsers = len(user.LinkedUsers) > 0

			// Get the users quota
			quota, err := database.GetUserQuota(user)
			if err != nil {
				rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
				return
			}

			data.MaxSpaces = quota.MaxSpaces
			data.ComputeUnits = quota.ComputeUnits
			data.StorageUnits = quota.StorageUnits
			data.MaxTunnels = quota.MaxTunnels
			data.FileStorageMB = quota.FileStorageMB
			data.MaxBuckets = quota.MaxBuckets
			// File storage use, with the effective limits including the
			// server defaults.
			if store := filestore.Get(); store != nil {
				data.UsedFileStorageMB, data.UsedBuckets, data.FileStorageMB, data.MaxBuckets = fileUsage(store, user.Id, quota)
			}

			if user.LastLoginAt != nil {
				t := user.LastLoginAt.UTC()
				data.LastLoginAt = &t
			} else {
				data.LastLoginAt = nil
			}

			// Get the users usage
			usage, err := database.GetUserUsage(user.Id, inZone)
			if err != nil {
				rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
				return
			}

			data.NumberSpaces = usage.NumberSpaces
			data.NumberSpacesDeployed = usage.NumberSpacesDeployed
			data.NumberSpacesDeployedInZone = usage.NumberSpacesDeployedInZone
			data.UsedComputeUnits = usage.ComputeUnits
			data.UsedStorageUnits = usage.StorageUnits
			data.UsedTunnels = tunnel_server.CountUserTunnels(user.Id)

			userData.Users = append(userData.Users, data)
			userData.Count++
		}
	}

	rest.WriteResponse(http.StatusOK, w, r, userData)
}

func HandleUpdateUser(w http.ResponseWriter, r *http.Request) {
	activeUser := r.Context().Value("user").(*model.User)
	userId := r.PathValue("user_id")

	// Set when this update grants the target user the admin role; recorded on
	// the audit entry so privilege escalation is visible without diffing.
	grantedAdmin := false

	request := updateUserRequest{}
	db := database.GetInstance()

	err := rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Validate
	if len(request.Password) > 0 && !validate.Password(request.Password) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid password given"})
		return
	}
	if !validate.Email(request.Email) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid email"})
		return
	}
	if !validate.OneOf(request.PreferredShell, []string{"bash", "zsh", "fish", "sh"}) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid shell"})
		return
	}
	if !validate.MaxLength(request.SSHPublicKey, 16*1024) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "SSH public key too long"})
		return
	}
	if !validate.SSHPublicKeys(request.SSHPublicKey) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid SSH public key format"})
		return
	}
	if !validate.OneOf(request.Timezone, util.Timezones) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid timezone"})
		return
	}
	if !validate.MaxLength(request.GitHubUsername, 255) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "GitHub username too long"})
		return
	}

	// Support lookup by both ID and username
	var user *model.User
	if validate.UUID(userId) {
		user, err = db.GetUser(userId)
	} else {
		user, err = db.GetUserByUsername(userId)
	}
	if err != nil || user.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "user not found"})
		return
	}
	userId = user.Id // Use the resolved ID for subsequent operations
	oldUser := *user

	// The mask given in place of the secret means unchanged.
	if request.TOTPSecret == totpSecretMask {
		request.TOTPSecret = user.TOTPSecret
	}

	// Check roles give are present in the system, if not drop them
	userRoles := existingRoles(request.Roles)
	oldRoles := existingRoles(user.Roles)

	// What gives a way into the account, or shuts its user out, can't be
	// changed by someone with fewer permissions than its user.
	if !canControlAccount(activeUser, user) &&
		(request.Username != user.Username ||
			request.Email != user.Email ||
			request.Password != "" ||
			request.TOTPSecret != user.TOTPSecret ||
			request.SSHPublicKey != user.SSHPublicKey ||
			request.GitHubUsername != user.GitHubUsername ||
			request.Active != user.Active ||
			len(addedTo(oldRoles, userRoles)) > 0 || len(addedTo(userRoles, oldRoles)) > 0) {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: accountControlDenied})
		return
	}

	user.Email = request.Email
	user.SSHPublicKey = request.SSHPublicKey
	user.GitHubUsername = request.GitHubUsername
	user.PreferredShell = request.PreferredShell
	user.Timezone = request.Timezone
	user.TOTPSecret = request.TOTPSecret

	oldUsername := user.Username

	saveFields := []string{"Email", "SSHPublicKey", "GitHubUsername", "PreferredShell", "Timezone", "TOTPSecret", "Active", "Roles", "Groups", "MaxSpaces", "ComputeUnits", "StorageUnits", "MaxTunnels", "FileStorageMB", "MaxBuckets", "UpdatedAt"}

	if activeUser.Id == user.Id {
		if request.SSHPrivateKey != "" {
			if !validate.MaxLength(request.SSHPrivateKey, 64*1024) {
				rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "SSH private key too long"})
				return
			}
			if !validate.SSHPrivateKey(request.SSHPrivateKey) {
				rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid SSH private key format"})
				return
			}

			sshPrivateKey, err := encryptSSHPrivateKey(request.SSHPrivateKey)
			if err != nil {
				rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: "Invalid encryption key"})
				return
			}
			user.SSHPrivateKey = sshPrivateKey
			saveFields = append(saveFields, "SSHPrivateKey")
		}

		if request.ServicePassword != "" {
			user.ServicePassword = request.ServicePassword
			saveFields = append(saveFields, "ServicePassword")
		}
	} else if request.SSHPrivateKey != "" || request.ServicePassword != "" {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "SSH private key and service password can only be updated by the owning user"})
		return
	}

	if activeUser.HasPermission(model.PermissionManageUsers) {
		// A changed name is held to the rules of a new one: buckets are named from it.
		if request.Username != user.Username && !validate.NewUsername(request.Username) {
			rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid username"})
			return
		}
		user.Username = request.Username
		saveFields = append(saveFields, "Username")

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

		// Roles the user already has may stay.
		if err := checkRoleGrant(activeUser, addedTo(oldRoles, userRoles)); err != nil {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: err.Error()})
			return
		}

		if activeUser.Id != user.Id {
			user.Active = request.Active
		}

		hadAdmin := user.IsAdmin()
		user.Roles = userRoles
		grantedAdmin = !hadAdmin && user.IsAdmin()
		user.Groups = request.Groups
		user.MaxSpaces = request.MaxSpaces
		user.ComputeUnits = request.ComputeUnits
		user.StorageUnits = request.StorageUnits
		user.MaxTunnels = request.MaxTunnels
		user.FileStorageMB = request.FileStorageMB
		user.MaxBuckets = request.MaxBuckets
	}

	user.UpdatedAt = hlc.Now()

	// Update the user password
	if len(request.Password) > 0 {
		user.SetPassword(request.Password)
		saveFields = append(saveFields, "Password")
	}

	// Check the groups are present in the system
	for _, groupId := range request.Groups {
		_, err := db.GetGroup(groupId)
		if err != nil {
			rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: fmt.Sprintf("Group %s does not exist", groupId)})
			return
		}
	}

	audit.LogWithRequest(r,
		activeUser.Username,
		model.AuditActorTypeUser,
		model.AuditEventUserUpdate,
		fmt.Sprintf("Updated user %s (%s)", user.Username, user.Email),
		&map[string]interface{}{
			"user_id":       user.Id,
			"user_name":     user.Username,
			"user_email":    user.Email,
			"roles":         model.RoleNames(user.Roles),
			"granted_admin": grantedAdmin,
		},
	)

	// Save, the user's spaces keeping their volumes
	user.UpdatedAt = hlc.Now()
	err = service.SaveRenamedUser(&oldUser, user, func() error { return db.SaveUser(user, saveFields) })
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	service.GetTransport().GossipUser(user)
	sse.PublishUsersChanged(user.Id)

	// Their file storage buckets are named after them.
	if user.Username != oldUsername {
		RenameUserBuckets(r, activeUser, user, oldUsername)
	}

	// Update the user's spaces, ssh keys or stop spaces
	go service.GetUserService().UpdateUserSpaces(user)

	w.WriteHeader(http.StatusOK)
}

func HandleDeleteUser(w http.ResponseWriter, r *http.Request) {
	db := database.GetInstance()
	user := r.Context().Value("user").(*model.User)
	userId := r.PathValue("user_id")

	// Support lookup by both ID and username
	var toDelete *model.User
	var err error
	if validate.UUID(userId) {
		toDelete, err = db.GetUser(userId)
	} else {
		toDelete, err = db.GetUserByUsername(userId)
	}
	if err != nil || toDelete.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: fmt.Sprintf("user %s not found", userId)})
		return
	}

	// If trying to delete self then fail
	if user.Id == toDelete.Id {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Cannot delete self"})
		return
	}

	if !canControlAccount(user, toDelete) {
		rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: accountControlDenied})
		return
	}

	if toDelete != nil {
		if err := service.GetUserService().DeleteUser(toDelete); err != nil {
			rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
			return
		}
	}

	if toDelete != nil {
		audit.LogWithRequest(r,
			user.Username,
			model.AuditActorTypeUser,
			model.AuditEventUserDelete,
			fmt.Sprintf("Deleted user %s (%s)", toDelete.Username, toDelete.Email),
			&map[string]interface{}{
				"user_id":    toDelete.Id,
				"user_name":  toDelete.Username,
				"user_email": toDelete.Email,
			},
		)
	}

	w.WriteHeader(http.StatusOK)
}

func HandleGetUserQuota(w http.ResponseWriter, r *http.Request) {
	db := database.GetInstance()
	userId := r.PathValue("user_id")

	// Support lookup by both ID and username
	var user *model.User
	var err error
	if validate.UUID(userId) {
		user, err = db.GetUser(userId)
	} else {
		user, err = db.GetUserByUsername(userId)
	}

	if err != nil || user == nil {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "user not found"})
		return
	}

	usage, err := database.GetUserUsage(user.Id, "")
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	userQuota, err := database.GetUserQuota(user)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	quota := apiclient.UserQuota{
		MaxSpaces:     userQuota.MaxSpaces,
		ComputeUnits:  userQuota.ComputeUnits,
		StorageUnits:  userQuota.StorageUnits,
		MaxTunnels:    userQuota.MaxTunnels,
		FileStorageMB: userQuota.FileStorageMB,
		MaxBuckets:    userQuota.MaxBuckets,

		NumberSpaces:         usage.NumberSpaces,
		NumberSpacesDeployed: usage.NumberSpacesDeployed,
		UsedComputeUnits:     usage.ComputeUnits,
		UsedStorageUnits:     usage.StorageUnits,
		UsedTunnels:          tunnel_server.CountUserTunnels(user.Id),
	}
	if store := filestore.Get(); store != nil {
		quota.UsedFileStorageMB, quota.UsedBuckets, quota.FileStorageMB, quota.MaxBuckets = fileUsage(store, user.Id, userQuota)
	}

	rest.WriteResponse(http.StatusOK, w, r, quota)
}

func HandleGetUserPermissions(w http.ResponseWriter, r *http.Request) {
	db := database.GetInstance()
	userId := r.PathValue("user_id")

	// Support lookup by both ID and username
	var user *model.User
	var err error
	if validate.UUID(userId) {
		user, err = db.GetUser(userId)
	} else {
		user, err = db.GetUserByUsername(userId)
	}

	if err != nil || user == nil {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "user not found"})
		return
	}

	// Get all permissions for the user (resolved from roles): built-in
	// ids plus the qualified plugin grants their roles carry.
	permissions := model.GetUserPermissions(user)

	rest.WriteResponse(http.StatusOK, w, r, map[string]interface{}{
		"permissions":        permissions,
		"plugin_permissions": user.GrantedPluginPermissions(),
	})
}

func HandleGetUserHasPermission(w http.ResponseWriter, r *http.Request) {
	db := database.GetInstance()
	userId := r.PathValue("user_id")
	permissionID := r.URL.Query().Get("permission")

	if permissionID == "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "permission query parameter is required"})
		return
	}

	// Parse permission ID as integer
	var permission uint16
	if _, err := fmt.Sscanf(permissionID, "%d", &permission); err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "invalid permission ID, must be an integer"})
		return
	}

	// Support lookup by both ID and username
	var user *model.User
	var err error
	if validate.UUID(userId) {
		user, err = db.GetUser(userId)
	} else {
		user, err = db.GetUserByUsername(userId)
	}

	if err != nil || user == nil {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "user not found"})
		return
	}

	// Check if user has the permission
	hasPermission := user.HasPermission(permission)

	rest.WriteResponse(http.StatusOK, w, r, map[string]interface{}{
		"has_permission": hasPermission,
	})
}

// ensureBackupRole returns the Backup User role of a new server, creating it
// in the database if there isn't one: a role with the Backup Server
// permission, which administrators don't otherwise have.
func ensureBackupRole(db database.DbDriver) (*model.Role, error) {
	roles, err := db.GetRoles()
	if err != nil {
		return nil, err
	}
	for _, role := range roles {
		if !role.IsDeleted && role.Name == model.BackupRoleName {
			return role, nil
		}
	}

	role := model.NewRole(model.BackupRoleName, []uint16{model.PermissionBackup}, "")
	if err := db.SaveRole(role); err != nil {
		return nil, err
	}
	model.SaveRoleToCache(role)
	service.GetTransport().GossipRole(role)
	return role, nil
}
