package service

import (
	"errors"
	"fmt"
	"slices"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/health"
	"github.com/paularlott/knot/internal/spaceconn"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/util/validate"
)

type SpaceService struct{}

type SpaceListOptions struct {
	User           *model.User
	UserId         string // Filter by specific user ID
	IncludeDeleted bool
	CheckZone      bool
}

var spaceService *SpaceService

// PruneTemporaryForwards drops the space's temporary forwards, the grants of
// forwards from a restricted space that end with its agent, and saves and
// gossips the space when it held any.
func PruneTemporaryForwards(space *model.Space) error {
	if !space.DropTemporaryForwards() {
		return nil
	}
	space.UpdatedAt = hlc.Now()
	if err := database.GetInstance().SaveSpace(space, []string{"PortForwards", "UpdatedAt"}); err != nil {
		return err
	}
	if transport := GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	return nil
}

func GetSpaceService() *SpaceService {
	if spaceService == nil {
		spaceService = &SpaceService{}
	}
	return spaceService
}

// ListSpaces returns a filtered list of spaces based on the provided options
func (s *SpaceService) ListSpaces(opts SpaceListOptions) ([]*model.Space, error) {
	db := database.GetInstance()

	var spaces []*model.Space
	var err error

	if opts.UserId != "" {
		spaces, err = db.GetSpacesForUser(opts.UserId)
	} else {
		spaces, err = db.GetSpaces()
	}

	if err != nil {
		return nil, fmt.Errorf("failed to get spaces: %v", err)
	}

	cfg := config.GetServerConfig()
	var result []*model.Space

	for _, space := range spaces {
		// Skip deleted spaces unless explicitly requested
		if space.IsDeleted && !opts.IncludeDeleted {
			continue
		}

		// Check zone restrictions if required
		if opts.CheckZone && space.Zone != "" && space.Zone != cfg.Zone {
			continue
		}

		result = append(result, space)
	}

	return result, nil
}

// GetSpace retrieves a single space by ID with permission checks
func (s *SpaceService) GetSpace(spaceId string, user *model.User) (*model.Space, error) {
	if !validate.UUID(spaceId) {
		return nil, fmt.Errorf("invalid space ID")
	}

	db := database.GetInstance()
	space, err := db.GetSpace(spaceId)
	if err != nil {
		return nil, fmt.Errorf("space not found: %v", err)
	}

	// Check permissions - user can access their own spaces or if they have manage permission
	if space.UserId != user.Id && !user.HasPermission(model.PermissionManageSpaces) {
		return nil, fmt.Errorf("space not found")
	}

	return space, nil
}

// CreateSpace creates a new space with validation and quota checks
func (s *SpaceService) CreateSpace(space *model.Space, user *model.User) error {
	// Validate permissions
	if !user.HasPermission(model.PermissionUseSpaces) && !user.HasPermission(model.PermissionManageSpaces) {
		return fmt.Errorf("no permission to manage or use spaces")
	}

	// Validate input
	if err := s.validateSpaceInput(space.Name, space.Description, space.Shell, space.AltNames); err != nil {
		return err
	}
	if err := CustomFieldsTooLarge(space.CustomFields); err != nil {
		return err
	}

	db := database.GetInstance()
	cfg := config.GetServerConfig()

	// Validate template
	template, err := db.GetTemplate(space.TemplateId)
	if err != nil || template == nil || template.IsDeleted || !template.Active {
		return fmt.Errorf("invalid template given for new space")
	}

	// Check template group permissions
	if !user.HasPermission(model.PermissionManageTemplates) && len(template.Groups) > 0 && !user.HasAnyGroup(&template.Groups) {
		return fmt.Errorf("no permission to use this template")
	}

	// Check if space creation is disabled
	if cfg.DisableSpaceCreate {
		return fmt.Errorf("space creation is disabled")
	}

	// Check quotas if not on leaf node
	if !cfg.LeafNode {
		if err := s.CheckUserQuotas(user, template); err != nil {
			return err
		}
	}

	// Set user ID and zone
	space.UserId = user.Id
	space.Zone = cfg.Zone
	space.NormalizeDependsOn()

	// KVM spaces may be created without an IP (stacks and pools in
	// particular) — bridged ones simply cannot start until one is set,
	// NAT ones never use IPs. A provided IP is validated against the
	// template's network and the addresses already handed out.
	if template.IsKvmBridged() {
		if space.IPAddress != "" {
			if err := ValidateKvmSpaceAddress(template, space.IPAddress, ""); err != nil {
				return err
			}
		}
	} else {
		space.IPAddress = ""
	}

	// Copy the template's job definitions so the space owns an editable
	// copy; later template changes do not propagate to existing spaces.
	if len(template.Jobs) > 0 {
		space.Jobs = append([]model.SpaceJob{}, template.Jobs...)
	}

	// Seed the template's port forward wiring the same way: the space owns
	// its copy from creation, and the agent's restore-on-start replay
	// connects each entry when the space boots.
	if len(template.PortForwards) > 0 {
		space.PortForwards = append([]model.PortForwardEntry{}, template.PortForwards...)
	}

	if err := s.ValidateDependencies(space); err != nil {
		return err
	}

	// Save to database
	if err := db.SaveSpace(space, nil); err != nil {
		return fmt.Errorf("failed to save space: %v", err)
	}

	CheckSpaceLifecycleEvents(nil, space)

	// Gossip the space and notify SSE clients
	if transport := GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)

	return nil
}

// SpaceTemplateFixedMessage refuses a change to an existing space's
// template. Switching a space between a restricted and an ordinary template,
// or between platforms, would leave it half converted; templates are edited
// in place instead.
const SpaceTemplateFixedMessage = "a space's template is fixed when it is created: to use another template, create a new space"

// ErrSpaceTemplateFixed is UpdateSpace's refusal of a template change.
var ErrSpaceTemplateFixed = errors.New(SpaceTemplateFixedMessage)

// UpdateSpace updates an existing space with validation. Its template is
// fixed: a blank TemplateId keeps the space's own, any other is refused
// with ErrSpaceTemplateFixed.
func (s *SpaceService) UpdateSpace(space *model.Space, user *model.User) error {
	// Validate permissions
	if !user.HasPermission(model.PermissionUseSpaces) && !user.HasPermission(model.PermissionManageSpaces) {
		return fmt.Errorf("no permission to manage or use spaces")
	}

	spaceVolumesMux.Lock()
	defer spaceVolumesMux.Unlock()

	// Get existing space to check ownership and zone
	existing, err := s.GetSpace(space.Id, user)
	if err != nil {
		return err
	}

	cfg := config.GetServerConfig()
	if existing.Zone != "" && existing.Zone != cfg.Zone {
		return fmt.Errorf("space not on this server")
	}

	// Validate input
	if err := s.validateSpaceInput(space.Name, space.Description, space.Shell, space.AltNames); err != nil {
		return err
	}
	if err := CustomFieldsTooLarge(space.CustomFields); err != nil {
		return err
	}

	// A space's template is fixed when it is created: a blank one means
	// unchanged, any other must be the space's own.
	if space.TemplateId == "" {
		space.TemplateId = existing.TemplateId
	} else if space.TemplateId != existing.TemplateId {
		return ErrSpaceTemplateFixed
	}

	// Update metadata
	space.NormalizeDependsOn()
	space.UpdatedAt = hlc.Now()

	if err := s.ValidateDependencies(space); err != nil {
		return err
	}

	// The volumes are the ones stored, as a start may have made some since
	// space was read, unless it moves to another node. They follow its name.
	before := *existing
	if space.NodeId != existing.NodeId {
		existing.VolumeData = space.VolumeData
	}
	if space.VolumeData, err = RenamedVolumeData(existing, space); err != nil {
		return err
	}

	// Moved from a server that is offline or gone, which can't say it stopped
	fields := []string{"Name", "Description", "NodeId", "Shell", "IconURL", "AltNames", "CustomFields", "StartupScriptId", "DependsOn", "Stack", "StackPrefix", "ContainerId", "VolumeData", "UpdatedAt"}
	serverLost := space.NodeId != before.NodeId && SpaceServerLost(&before)
	if serverLost {
		space.IsDeployed, space.IsPending = false, false
		fields = append(fields, "IsDeployed", "IsPending")
	}

	// Save to database
	db := database.GetInstance()
	if err := db.SaveSpace(space, fields); err != nil {
		return fmt.Errorf("failed to save space: %v", err)
	}
	if serverLost {
		health.Delete(space.Id)
		CheckSpaceLifecycleEvents(&before, space)
	}

	// Gossip the space and notify SSE clients
	if transport := GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)

	return nil
}

// GetSpaceCustomField retrieves a single custom field value from a space
func (s *SpaceService) GetSpaceCustomField(spaceId string, fieldName string, user *model.User) (string, error) {
	// Validate permissions
	if !user.HasPermission(model.PermissionUseSpaces) && !user.HasPermission(model.PermissionManageSpaces) {
		return "", fmt.Errorf("no permission to manage or use spaces")
	}

	// Get existing space to check ownership and zone
	space, err := s.GetSpace(spaceId, user)
	if err != nil {
		return "", err
	}

	cfg := config.GetServerConfig()
	if space.Zone != "" && space.Zone != cfg.Zone {
		return "", fmt.Errorf("space not on this server")
	}

	// Get the template to check if field is defined
	db := database.GetInstance()
	template, err := db.GetTemplate(space.TemplateId)
	if err != nil {
		return "", fmt.Errorf("failed to get template: %v", err)
	}

	// Check if field is defined in template
	fieldDefined := false
	for _, field := range template.CustomFields {
		if field.Name == fieldName {
			fieldDefined = true
			break
		}
	}

	if !fieldDefined {
		return "", fmt.Errorf("custom field '%s' not defined in template", fieldName)
	}

	// Find and return the custom field value from space (return empty string if not set)
	for _, field := range space.CustomFields {
		if field.Name == fieldName {
			return field.Value, nil
		}
	}

	// Field is defined in template but not set in space - return empty string
	return "", nil
}

// MaxCustomFieldValueSize caps a custom field value wherever a space's
// values are set: creating or updating a space (CreateSpace, UpdateSpace),
// the custom-field API, a space's agent (knot agent set-field), pools and
// stack definitions. A value is stored with the space and gossiped to every
// server, and a restricted space may update the fields its template lists,
// so it is bounded. Fields hold names, tokens and, in textarea fields, short
// YAML, JSON or scripts; 1 MiB leaves ample room for those.
const MaxCustomFieldValueSize = 1 << 20

// CustomFieldValueTooLarge returns the refusal for a value over
// MaxCustomFieldValueSize, or "" when it fits.
func CustomFieldValueTooLarge(fieldName, fieldValue string) string {
	if len(fieldValue) <= MaxCustomFieldValueSize {
		return ""
	}
	return fmt.Sprintf("custom field %q value is %d bytes, the limit is %d", fieldName, len(fieldValue), MaxCustomFieldValueSize)
}

// CustomFieldsTooLarge returns the refusal for the first value over
// MaxCustomFieldValueSize, or nil when they all fit.
func CustomFieldsTooLarge(fields []model.SpaceCustomField) error {
	for _, field := range fields {
		if refusal := CustomFieldValueTooLarge(field.Name, field.Value); refusal != "" {
			return errors.New(refusal)
		}
	}
	return nil
}

// SetSpaceCustomField sets or updates a single custom field on a space
func (s *SpaceService) SetSpaceCustomField(spaceId string, fieldName string, fieldValue string, user *model.User) error {
	// Validate permissions
	if !user.HasPermission(model.PermissionUseSpaces) && !user.HasPermission(model.PermissionManageSpaces) {
		return fmt.Errorf("no permission to manage or use spaces")
	}

	if refusal := CustomFieldValueTooLarge(fieldName, fieldValue); refusal != "" {
		return errors.New(refusal)
	}

	// Get existing space to check ownership and zone
	space, err := s.GetSpace(spaceId, user)
	if err != nil {
		return err
	}

	cfg := config.GetServerConfig()
	if space.Zone != "" && space.Zone != cfg.Zone {
		return fmt.Errorf("space not on this server")
	}

	// Get the template to check if field is defined
	db := database.GetInstance()
	template, err := db.GetTemplate(space.TemplateId)
	if err != nil {
		return fmt.Errorf("failed to get template: %v", err)
	}

	// Check if field is defined in template
	fieldDefined := false
	for _, field := range template.CustomFields {
		if field.Name == fieldName {
			fieldDefined = true
			break
		}
	}

	if !fieldDefined {
		return fmt.Errorf("custom field '%s' not defined in template", fieldName)
	}

	// Update or add the custom field
	fieldFound := false
	for i, field := range space.CustomFields {
		if field.Name == fieldName {
			space.CustomFields[i].Value = fieldValue
			fieldFound = true
			break
		}
	}

	if !fieldFound {
		space.CustomFields = append(space.CustomFields, model.SpaceCustomField{
			Name:  fieldName,
			Value: fieldValue,
		})
	}

	// Update metadata
	space.UpdatedAt = hlc.Now()

	// Save to database
	if err := db.SaveSpace(space, []string{"CustomFields", "UpdatedAt"}); err != nil {
		return fmt.Errorf("failed to save space: %v", err)
	}

	// Gossip the space and notify SSE clients
	if transport := GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)

	return nil
}

// SetSpaceJobs replaces the space's job definitions and runner state. The
// definitions are validated before the call; the caller is responsible for
// pushing them to a connected agent.
func (s *SpaceService) SetSpaceJobs(spaceId string, jobs []model.SpaceJob, jobsEnabled bool, user *model.User) error {
	// Validate permissions
	if !user.HasPermission(model.PermissionUseSpaces) && !user.HasPermission(model.PermissionManageSpaces) {
		return fmt.Errorf("no permission to manage or use spaces")
	}

	// Load the space directly rather than via GetSpace: shared users may
	// edit jobs (the API handler authorized them), and GetSpace only admits
	// owners and space managers.
	db := database.GetInstance()
	space, err := db.GetSpace(spaceId)
	if err != nil || space == nil {
		return fmt.Errorf("space not found")
	}
	if space.UserId != user.Id && !space.IsSharedWith(user.Id) && !user.HasPermission(model.PermissionManageSpaces) {
		return fmt.Errorf("space not found")
	}

	cfg := config.GetServerConfig()
	if space.Zone != "" && space.Zone != cfg.Zone {
		return fmt.Errorf("space not on this server")
	}

	space.Jobs = jobs
	space.JobsEnabled = jobsEnabled
	space.UpdatedAt = hlc.Now()

	// Save to database
	if err := db.SaveSpace(space, []string{"Jobs", "JobsEnabled", "UpdatedAt"}); err != nil {
		return fmt.Errorf("failed to save space: %v", err)
	}

	// Gossip the space and notify SSE clients
	if transport := GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)

	return nil
}

// DeleteSpace marks a space as deleted with validation
func (s *SpaceService) DeleteSpace(spaceId string, user *model.User) error {
	// Validate permissions
	if !user.HasPermission(model.PermissionUseSpaces) && !user.HasPermission(model.PermissionManageSpaces) {
		return fmt.Errorf("no permission to manage or use spaces")
	}

	// Get space
	space, err := s.GetSpace(spaceId, user)
	if err != nil {
		return err
	}

	cfg := config.GetServerConfig()
	if space.Zone != "" && space.Zone != cfg.Zone {
		return fmt.Errorf("space not on this server")
	}

	// Mark as deleted
	oldSpace := *space
	space.IsDeleted = true
	space.Name = space.Id
	space.DependsOn = []string{}
	space.UpdatedAt = hlc.Now()

	// Save to database
	db := database.GetInstance()
	if err := db.SaveSpace(space, []string{"IsDeleted", "Name", "DependsOn", "UpdatedAt"}); err != nil {
		return fmt.Errorf("failed to delete space: %v", err)
	}

	CheckSpaceLifecycleEvents(&oldSpace, space)

	if err := s.RemoveDependencyReferences(space.Id, space.UserId); err != nil {
		return fmt.Errorf("failed to clean dependency references: %v", err)
	}

	// Gossip the space and notify SSE clients
	if transport := GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	spaceconn.SpaceChanged(space.Id)
	sse.PublishSpaceDeleted(space.Id, space.UserId)

	return nil
}

// validateSpaceInput validates common space input fields
func (s *SpaceService) validateSpaceInput(name, description, shell string, altNames []model.AltNameEntry) error {
	if !validate.Name(name) {
		return fmt.Errorf("invalid name given for space")
	}

	if !validate.MaxLength(description, 1024) {
		return fmt.Errorf("description too long")
	}

	if !validate.OneOf(shell, []string{"bash", "zsh", "fish", "sh"}) {
		return fmt.Errorf("invalid shell given for space")
	}

	for _, altName := range altNames {
		if !validate.Name(altName.Name) {
			return fmt.Errorf("invalid alt name given for space")
		}
	}

	return nil
}

func (s *SpaceService) ValidateDependencies(space *model.Space) error {
	if space == nil {
		return fmt.Errorf("space is required")
	}

	space.NormalizeDependsOn()

	db := database.GetInstance()
	spaces, err := db.GetSpaces()
	if err != nil {
		return fmt.Errorf("failed to load spaces: %v", err)
	}

	ownedSpaces := map[string]*model.Space{}
	for _, otherSpace := range spaces {
		if otherSpace.UserId != space.UserId || otherSpace.IsDeleted {
			continue
		}
		ownedSpaces[otherSpace.Id] = otherSpace
	}
	ownedSpaces[space.Id] = space

	for _, dependencyId := range space.DependsOn {
		if dependencyId == space.Id {
			return fmt.Errorf("space cannot depend on itself")
		}

		dependency, ok := ownedSpaces[dependencyId]
		if !ok {
			return fmt.Errorf("dependency %s not found", dependencyId)
		}
		if dependency.UserId != space.UserId {
			return fmt.Errorf("dependency %s must be owned by the same user", dependencyId)
		}
	}

	visited := map[string]bool{}
	inStack := map[string]bool{}
	var walk func(string) error
	walk = func(spaceId string) error {
		if inStack[spaceId] {
			return fmt.Errorf("dependency cycle detected")
		}
		if visited[spaceId] {
			return nil
		}

		current, ok := ownedSpaces[spaceId]
		if !ok {
			return nil
		}

		visited[spaceId] = true
		inStack[spaceId] = true
		current.NormalizeDependsOn()

		for _, dependencyId := range current.DependsOn {
			if dependencyId == space.Id {
				return fmt.Errorf("dependency cycle detected")
			}
			if _, ok := ownedSpaces[dependencyId]; !ok {
				continue
			}
			if err := walk(dependencyId); err != nil {
				return err
			}
		}

		inStack[spaceId] = false
		return nil
	}

	if err := walk(space.Id); err != nil {
		return err
	}

	return nil
}

func (s *SpaceService) ValidateDependenciesRunning(space *model.Space) error {
	if space == nil {
		return fmt.Errorf("space is required")
	}

	space.NormalizeDependsOn()
	if len(space.DependsOn) == 0 {
		return nil
	}

	db := database.GetInstance()
	for _, dependencyId := range space.DependsOn {
		dependency, err := db.GetSpace(dependencyId)
		if err != nil {
			return fmt.Errorf("dependency %s not found", dependencyId)
		}

		if dependency.IsDeleted || dependency.IsDeleting || dependency.IsPending || !dependency.IsDeployed {
			return fmt.Errorf("dependency %s must be started first", dependency.Name)
		}
	}

	return nil
}

func (s *SpaceService) RemoveDependencyReferences(spaceId string, ownerUserId string) error {
	db := database.GetInstance()
	spaces, err := db.GetSpaces()
	if err != nil {
		return err
	}

	for _, space := range spaces {
		if space.UserId != ownerUserId || space.IsDeleted || space.Id == spaceId {
			continue
		}

		if !slices.Contains(space.DependsOn, spaceId) {
			continue
		}

		filtered := make([]string, 0, len(space.DependsOn))
		for _, dependencyId := range space.DependsOn {
			if dependencyId != spaceId {
				filtered = append(filtered, dependencyId)
			}
		}

		space.DependsOn = filtered
		space.NormalizeDependsOn()
		space.UpdatedAt = hlc.Now()

		if err := db.SaveSpace(space, []string{"DependsOn", "UpdatedAt"}); err != nil {
			return err
		}

		if transport := GetTransport(); transport != nil {
			transport.GossipSpace(space)
		}
		sse.PublishSpaceChanged(space.Id, space.UserId)
	}

	return nil
}

// checkUserQuotas validates user quotas for space creation
func (s *SpaceService) CheckUserQuotas(user *model.User, template *model.Template) error {
	usage, err := database.GetUserUsage(user.Id, "")
	if err != nil {
		return fmt.Errorf("failed to check user usage: %v", err)
	}

	userQuota, err := database.GetUserQuota(user)
	if err != nil {
		return fmt.Errorf("failed to check user quota: %v", err)
	}

	if userQuota.MaxSpaces > 0 && uint32(usage.NumberSpaces+1) > userQuota.MaxSpaces {
		return fmt.Errorf("space quota exceeded")
	}

	if userQuota.StorageUnits > 0 && uint32(usage.StorageUnits+template.StorageUnits) > userQuota.StorageUnits {
		return fmt.Errorf("storage unit quota exceeded")
	}

	return nil
}
