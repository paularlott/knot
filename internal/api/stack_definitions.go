package api

import (
	"fmt"
	"net/http"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/util/audit"
	"github.com/paularlott/knot/internal/util/rest"
	"github.com/paularlott/knot/internal/util/validate"
)

func HandleGetStackDefinitions(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	cfg := config.GetServerConfig()
	db := database.GetInstance()

	filterUserId := r.URL.Query().Get("user_id")
	includeInactive := r.URL.Query().Get("include_inactive") == "true"

	canManageGlobal := user.HasPermission(model.PermissionManageStackDefinitions)
	canManageOwn := user.HasPermission(model.PermissionManageOwnStackDefinitions) || cfg.LeafNode
	canUseSpaces := user.HasPermission(model.PermissionUseSpaces)

	if !canManageGlobal && !canManageOwn && !canUseSpaces {
		rest.WriteResponse(http.StatusOK, w, r, apiclient.StackDefinitionList{Count: 0, Definitions: []apiclient.StackDefinitionInfo{}})
		return
	}

	response := apiclient.StackDefinitionList{
		Count:       0,
		Definitions: []apiclient.StackDefinitionInfo{},
	}

	seen := make(map[string]bool)

	// Fetch global definitions
	if (canManageGlobal || canUseSpaces) && filterUserId == "" {
		defs, err := db.GetStackDefinitions()
		if err == nil {
			for _, def := range defs {
				if def.IsDeleted || (!includeInactive && !def.Active) {
					continue
				}
				// For users without global manage permission, filter by group membership
				if !canManageGlobal && len(def.Groups) > 0 && !user.HasAnyGroup(&def.Groups) {
					continue
				}
				response.Definitions = append(response.Definitions, stackDefToInfo(def))
				seen[def.Id] = true
				response.Count++
			}
		}
	}

	// Fetch user definitions
	if (canManageOwn || canUseSpaces) && (filterUserId == "" || filterUserId == user.Id) {
		defs, err := db.GetStackDefinitionsByUserId(user.Id)
		if err == nil {
			for _, def := range defs {
				if def.IsDeleted || seen[def.Id] || (!includeInactive && !def.Active) {
					continue
				}
				response.Definitions = append(response.Definitions, stackDefToInfo(def))
				seen[def.Id] = true
				response.Count++
			}
		}
	}

	rest.WriteResponse(http.StatusOK, w, r, response)
}

func HandleGetStackDefinition(w http.ResponseWriter, r *http.Request) {
	user := r.Context().Value("user").(*model.User)
	cfg := config.GetServerConfig()
	db := database.GetInstance()

	defIdOrName := r.PathValue("stack_definition_id")

	var def *model.StackDefinition
	var err error

	if validate.UUID(defIdOrName) {
		def, err = db.GetStackDefinition(defIdOrName)
	} else {
		def, err = db.GetStackDefinitionByName(defIdOrName, user.Id)
		if def == nil && (user.HasPermission(model.PermissionManageStackDefinitions) || user.HasPermission(model.PermissionUseSpaces) || cfg.LeafNode) {
			def, err = db.GetStackDefinitionByName(defIdOrName, "")
		}
	}

	if err != nil || def == nil || def.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Stack definition not found"})
		return
	}

	if !cfg.LeafNode {
		canManageGlobal := user.HasPermission(model.PermissionManageStackDefinitions)
		canManageOwn := user.HasPermission(model.PermissionManageOwnStackDefinitions)
		canUseSpaces := user.HasPermission(model.PermissionUseSpaces)

		if def.UserId != "" && def.UserId != user.Id && !canManageGlobal {
			rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Stack definition not found"})
			return
		}
		if def.UserId != "" && def.UserId == user.Id && !canManageOwn && !canUseSpaces {
			rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Stack definition not found"})
			return
		}
		if def.UserId == "" && !canManageGlobal && !canUseSpaces {
			rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Stack definition not found"})
			return
		}
		// For global defs, only global manage bypasses group check; user defs always visible to their owner
		if def.UserId == "" && !canManageGlobal && len(def.Groups) > 0 && !user.HasAnyGroup(&def.Groups) {
			rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Stack definition not found"})
			return
		}
	}

	rest.WriteResponse(http.StatusOK, w, r, stackDefToInfo(def))
}

func HandleCreateStackDefinition(w http.ResponseWriter, r *http.Request) {
	request := apiclient.StackDefinitionRequest{}
	err := rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	if request.Name == "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Name is required"})
		return
	}
	if refusal := stackCustomFieldTooLarge(&request); refusal != "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: refusal})
		return
	}

	user := r.Context().Value("user").(*model.User)
	cfg := config.GetServerConfig()

	var ownerUserId string
	isPersonal := request.Scope != "global"

	if !cfg.LeafNode {
		if isPersonal {
			if !user.HasPermission(model.PermissionManageOwnStackDefinitions) {
				rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to create personal stack definitions"})
				return
			}
			ownerUserId = user.Id
		} else {
			if !user.HasPermission(model.PermissionManageStackDefinitions) {
				rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to create global stack definitions"})
				return
			}
		}
	} else {
		ownerUserId = user.Id
	}

	// Convert request spaces to model components
	components := make([]model.StackComponent, 0, len(request.Spaces))
	for _, s := range request.Spaces {
		comp := model.StackComponent{
			Name:            s.Name,
			TemplateId:      s.TemplateId,
			Description:     s.Description,
			Shell:           s.Shell,
			StartupScriptId: s.StartupScript,
			DependsOn:       s.DependsOn,
		}
		if !service.CanUserUseScriptId(user, s.StartupScript) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: service.ErrStartupScriptDenied.Error()})
			return
		}
		for _, cf := range s.CustomFields {
			comp.CustomFields = append(comp.CustomFields, model.StackCustomField{Name: cf.Name, Value: cf.Value})
		}
		for _, pf := range s.PortForwards {
			comp.PortForwards = append(comp.PortForwards, model.StackPortForward{ToSpace: pf.ToSpace, LocalPort: int(pf.LocalPort), RemotePort: int(pf.RemotePort)})
		}
		components = append(components, comp)
	}

	def := model.NewStackDefinition(
		request.Name,
		request.Description,
		request.IconURL,
		request.Groups,
		request.Zones,
		true,
		components,
		ownerUserId,
		user.Id,
	)

	db := database.GetInstance()
	err = db.SaveStackDefinition(def, nil)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	sse.PublishStackDefinitionsChanged(def.Id)

	if !cfg.LeafNode {
		if transport := service.GetTransport(); transport != nil {
			transport.GossipStackDefinition(def)
		}
	}

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventStackDefCreate,
		fmt.Sprintf("Created stack definition %s", def.Name),
		&map[string]interface{}{
			"stack_definition_id":   def.Id,
			"stack_definition_name": def.Name,
		},
	)

	rest.WriteResponse(http.StatusCreated, w, r, &apiclient.StackDefinitionCreateResponse{
		Status: true,
		Id:     def.Id,
	})
}

func HandleUpdateStackDefinition(w http.ResponseWriter, r *http.Request) {
	defIdOrName := r.PathValue("stack_definition_id")
	user := r.Context().Value("user").(*model.User)
	cfg := config.GetServerConfig()
	db := database.GetInstance()

	var def *model.StackDefinition
	var err error

	if validate.UUID(defIdOrName) {
		def, err = db.GetStackDefinition(defIdOrName)
	} else {
		def, err = db.GetStackDefinitionByName(defIdOrName, user.Id)
		if def == nil {
			def, err = db.GetStackDefinitionByName(defIdOrName, "")
		}
	}

	if err != nil || def == nil || def.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Stack definition not found"})
		return
	}

	if cfg.LeafNode {
		if def.IsManaged || def.UserId == "" || def.UserId != user.Id {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to edit this stack definition"})
			return
		}
	} else {
		if def.UserId != "" && def.UserId != user.Id && !user.HasPermission(model.PermissionManageStackDefinitions) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to edit this stack definition"})
			return
		}
		if def.UserId != "" && def.UserId == user.Id && !user.HasPermission(model.PermissionManageOwnStackDefinitions) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to edit own stack definitions"})
			return
		}
		if def.UserId == "" && !user.HasPermission(model.PermissionManageStackDefinitions) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to edit global stack definitions"})
			return
		}
	}

	request := apiclient.StackDefinitionRequest{}
	err = rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	if refusal := stackCustomFieldTooLarge(&request); refusal != "" {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: refusal})
		return
	}

	// Startup scripts the definition already has may stay.
	existingScripts := make(map[string]bool, len(def.Components))
	for _, comp := range def.Components {
		existingScripts[comp.StartupScriptId] = true
	}

	// Convert request spaces to model components
	components := make([]model.StackComponent, 0, len(request.Spaces))
	for _, s := range request.Spaces {
		comp := model.StackComponent{
			Name:            s.Name,
			TemplateId:      s.TemplateId,
			Description:     s.Description,
			Shell:           s.Shell,
			StartupScriptId: s.StartupScript,
			DependsOn:       s.DependsOn,
		}
		if !existingScripts[s.StartupScript] && !service.CanUserUseScriptId(user, s.StartupScript) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: service.ErrStartupScriptDenied.Error()})
			return
		}
		for _, cf := range s.CustomFields {
			comp.CustomFields = append(comp.CustomFields, model.StackCustomField{Name: cf.Name, Value: cf.Value})
		}
		for _, pf := range s.PortForwards {
			comp.PortForwards = append(comp.PortForwards, model.StackPortForward{ToSpace: pf.ToSpace, LocalPort: int(pf.LocalPort), RemotePort: int(pf.RemotePort)})
		}
		components = append(components, comp)
	}

	def.Name = request.Name
	def.Description = request.Description
	def.IconURL = request.IconURL
	def.Active = request.Active
	def.Groups = request.Groups
	def.Zones = request.Zones
	def.Components = components
	def.UpdatedUserId = user.Id
	def.UpdatedAt = hlc.Now()

	err = db.SaveStackDefinition(def, nil)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	sse.PublishStackDefinitionsChanged(def.Id)

	if !cfg.LeafNode {
		if transport := service.GetTransport(); transport != nil {
			transport.GossipStackDefinition(def)
		}
	}

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventStackDefUpdate,
		fmt.Sprintf("Updated stack definition %s", def.Name),
		&map[string]interface{}{
			"stack_definition_id":   def.Id,
			"stack_definition_name": def.Name,
		},
	)

	w.WriteHeader(http.StatusOK)
}

func HandleDeleteStackDefinition(w http.ResponseWriter, r *http.Request) {
	defIdOrName := r.PathValue("stack_definition_id")
	user := r.Context().Value("user").(*model.User)
	cfg := config.GetServerConfig()
	db := database.GetInstance()

	var def *model.StackDefinition
	var err error

	if validate.UUID(defIdOrName) {
		def, err = db.GetStackDefinition(defIdOrName)
	} else {
		def, err = db.GetStackDefinitionByName(defIdOrName, user.Id)
		if def == nil {
			def, err = db.GetStackDefinitionByName(defIdOrName, "")
		}
	}

	if err != nil || def == nil || def.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Stack definition not found"})
		return
	}

	if cfg.LeafNode {
		if def.IsManaged || def.UserId == "" || def.UserId != user.Id {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to delete this stack definition"})
			return
		}
	} else {
		if def.UserId != "" && def.UserId != user.Id && !user.HasPermission(model.PermissionManageStackDefinitions) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to delete this stack definition"})
			return
		}
		if def.UserId != "" && def.UserId == user.Id && !user.HasPermission(model.PermissionManageOwnStackDefinitions) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to delete own stack definitions"})
			return
		}
		if def.UserId == "" && !user.HasPermission(model.PermissionManageStackDefinitions) {
			rest.WriteResponse(http.StatusForbidden, w, r, ErrorResponse{Error: "No permission to delete global stack definitions"})
			return
		}
	}

	defName := def.Name
	defId := def.Id
	def.IsDeleted = true
	def.Name = def.Id
	def.UpdatedUserId = user.Id
	def.UpdatedAt = hlc.Now()

	err = db.SaveStackDefinition(def, nil)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	sse.PublishStackDefinitionsDeleted(def.Id)

	if !cfg.LeafNode {
		if transport := service.GetTransport(); transport != nil {
			transport.GossipStackDefinition(def)
		}
	}

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventStackDefDelete,
		fmt.Sprintf("Deleted stack definition %s", defName),
		&map[string]interface{}{
			"stack_definition_id":   defId,
			"stack_definition_name": defName,
		},
	)

	w.WriteHeader(http.StatusOK)
}

func HandleValidateStackDefinition(w http.ResponseWriter, r *http.Request) {
	request := apiclient.StackDefinitionRequest{}
	err := rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	errors := validate.ValidateStackDefinition(&request)
	for i, space := range request.Spaces {
		for _, cf := range space.CustomFields {
			if refusal := service.CustomFieldValueTooLarge(cf.Name, cf.Value); refusal != "" {
				errors = append(errors, apiclient.ValidationError{
					Field:   fmt.Sprintf("spaces[%d].custom_fields", i),
					Message: refusal,
					Space:   space.Name,
				})
			}
		}
	}

	rest.WriteResponse(http.StatusOK, w, r, apiclient.StackDefinitionValidationResponse{
		Valid:  len(errors) == 0,
		Errors: errors,
	})
}

// emptyIfNil returns list, or an empty list for nil, so the JSON holds [] and
// not null.
func emptyIfNil(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

func stackDefToInfo(def *model.StackDefinition) apiclient.StackDefinitionInfo {
	spaces := make([]apiclient.StackDefSpace, 0, len(def.Components))
	for _, comp := range def.Components {
		s := apiclient.StackDefSpace{
			Name:          comp.Name,
			TemplateId:    comp.TemplateId,
			Description:   comp.Description,
			Shell:         comp.Shell,
			StartupScript: comp.StartupScriptId,
			DependsOn:     emptyIfNil(comp.DependsOn),
			CustomFields:  make([]apiclient.StackDefCustomField, 0, len(comp.CustomFields)),
			PortForwards:  make([]apiclient.StackDefPortForward, 0, len(comp.PortForwards)),
		}
		for _, cf := range comp.CustomFields {
			s.CustomFields = append(s.CustomFields, apiclient.StackDefCustomField{Name: cf.Name, Value: cf.Value})
		}
		for _, pf := range comp.PortForwards {
			s.PortForwards = append(s.PortForwards, apiclient.StackDefPortForward{ToSpace: pf.ToSpace, LocalPort: uint16(pf.LocalPort), RemotePort: uint16(pf.RemotePort)})
		}
		spaces = append(spaces, s)
	}

	scope := "global"
	if def.UserId != "" {
		scope = "user"
	}

	return apiclient.StackDefinitionInfo{
		Id:          def.Id,
		UserId:      def.UserId,
		Name:        def.Name,
		Description: def.Description,
		IconURL:     def.IconURL,
		Active:      def.Active,
		Scope:       scope,
		Groups:      emptyIfNil(def.Groups),
		Zones:       emptyIfNil(def.Zones),
		Spaces:      spaces,
		IsManaged:   def.IsManaged,
	}
}

// stackCustomFieldTooLarge returns the refusal for the first custom field
// value in the definition over service.MaxCustomFieldValueSize, or "": the
// values are given to the spaces made from it.
func stackCustomFieldTooLarge(request *apiclient.StackDefinitionRequest) string {
	for _, space := range request.Spaces {
		for _, cf := range space.CustomFields {
			if refusal := service.CustomFieldValueTooLarge(cf.Name, cf.Value); refusal != "" {
				return refusal
			}
		}
	}
	return ""
}
