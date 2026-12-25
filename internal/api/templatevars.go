package api

import (
	"fmt"
	"net/http"
	"slices"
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

func HandleGetTemplateVars(w http.ResponseWriter, r *http.Request) {
	templateVars, err := database.GetInstance().GetTemplateVars()
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	// Build a json array of data to return to the client
	data := apiclient.TemplateVarList{
		Count:       0,
		TemplateVar: []apiclient.TemplateVar{},
	}

	for _, variable := range templateVars {
		if variable.IsDeleted {
			continue
		}

		v := apiclient.TemplateVar{
			Id:         variable.Id,
			Name:       variable.Name,
			Zones:      variable.Zones,
			Local:      variable.Local,
			Protected:  variable.Protected,
			Restricted: variable.Restricted,
			IsManaged:  variable.IsManaged,
		}
		data.TemplateVar = append(data.TemplateVar, v)
		data.Count++
	}

	rest.WriteResponse(http.StatusOK, w, r, data)
}

// updateTemplateVarRequest is apiclient.TemplateVarValue with an optional
// value: a request that omits "value" keeps the stored one. Reads blank a
// protected variable's value, so read-modify-write clients must be able to
// leave it out rather than send the blank back.
type updateTemplateVarRequest struct {
	Name       string   `json:"name" msgpack:"name"`
	Zones      []string `json:"zones" msgpack:"zones"`
	Local      bool     `json:"local" msgpack:"local"`
	Value      *string  `json:"value" msgpack:"value"`
	Protected  bool     `json:"protected" msgpack:"protected"`
	Restricted bool     `json:"restricted" msgpack:"restricted"`
}

func HandleUpdateTemplateVar(w http.ResponseWriter, r *http.Request) {
	templateVarId := r.PathValue("templatevar_id")

	request := updateTemplateVarRequest{}
	err := rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	if !validate.Required(request.Name) || !validate.VarName(request.Name) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid template variable name given"})
		return
	}
	if request.Value != nil && !validate.MaxLength(*request.Value, 10*1024*1024) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Value must be less than 10MB"})
		return
	}

	request.Zones, err = cleanZones(request.Zones)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	db := database.GetInstance()
	user := r.Context().Value("user").(*model.User)

	var templateVar *model.TemplateVar
	if validate.UUID(templateVarId) {
		// Lookup by ID
		templateVar, err = db.GetTemplateVar(templateVarId)
	} else {
		// Lookup by name
		templateVar, err = db.GetTemplateVarByName(templateVarId)
	}
	if err != nil || templateVar.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "template variable not found"})
		return
	}

	templateVar.Name = request.Name
	templateVar.Zones = request.Zones
	templateVar.Local = request.Local
	applyTemplateVarValue(templateVar, &request)
	templateVar.Restricted = request.Restricted
	templateVar.UpdatedUserId = user.Id
	templateVar.UpdatedAt = hlc.Now()

	err = db.SaveTemplateVar(templateVar)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	service.GetTransport().GossipTemplateVar(templateVar)
	sse.PublishTemplateVarsChanged(templateVar.Id)

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventVarUpdate,
		fmt.Sprintf("Updated variable %s", templateVar.Name),
		&map[string]interface{}{
			"var_id":   templateVar.Id,
			"var_name": templateVar.Name,
		},
	)

	w.WriteHeader(http.StatusOK)
}

// applyTemplateVarValue sets a variable's value and protection from an
// update. A request that leaves out the value keeps the stored one only
// where no read could show it that it could not show before: the variable
// stays protected (reads blank its value), or it was not protected (reads
// show it already). Un-protecting a variable without a new value clears the
// value, as an update without a value always did: otherwise the next read
// would reveal what protection hid, to anyone who may edit variables.
func applyTemplateVarValue(templateVar *model.TemplateVar, request *updateTemplateVarRequest) {
	switch {
	case request.Value != nil:
		templateVar.Value = *request.Value
	case templateVar.Protected && !request.Protected:
		templateVar.Value = ""
	}
	templateVar.Protected = request.Protected
}

func cleanZones(zones []string) ([]string, error) {
	// Check the zones (max len 64) and remove duplicates and blanks
	zoneSet := make(map[string]struct{})
	cleanZones := make([]string, 0, len(zones))
	for _, zone := range zones {
		zone = strings.Trim(zone, " \r\n")
		if zone == "" {
			continue
		}
		if len(zone) > 64 {
			return nil, fmt.Errorf("zone '%s' exceeds maximum length of 64", zone)
		}
		if _, exists := zoneSet[zone]; !exists {
			zoneSet[zone] = struct{}{}
			cleanZones = append(cleanZones, zone)
		}
	}
	cleanZones = slices.Clip(cleanZones)
	return cleanZones, nil
}

func HandleCreateTemplateVar(w http.ResponseWriter, r *http.Request) {
	var id string

	db := database.GetInstance()
	user := r.Context().Value("user").(*model.User)

	request := apiclient.TemplateVarValue{}
	err := rest.DecodeRequestBody(w, r, &request)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	if !validate.Required(request.Name) || !validate.VarName(request.Name) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Invalid template variable name given"})
		return
	}
	if !validate.MaxLength(request.Value, 10*1024*1024) {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: "Value must be less than 10MB"})
		return
	}

	request.Zones, err = cleanZones(request.Zones)
	if err != nil {
		rest.WriteResponse(http.StatusBadRequest, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	templateVar := model.NewTemplateVar(request.Name, request.Zones, request.Local, request.Value, request.Protected, request.Restricted, user.Id)

	err = db.SaveTemplateVar(templateVar)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	service.GetTransport().GossipTemplateVar(templateVar)

	id = templateVar.Id
	sse.PublishTemplateVarsChanged(id)

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventVarCreate,
		fmt.Sprintf("Created variable %s", templateVar.Name),
		&map[string]interface{}{
			"var_id":   templateVar.Id,
			"var_name": templateVar.Name,
		},
	)

	// Return the ID
	rest.WriteResponse(http.StatusCreated, w, r, &apiclient.TemplateVarCreateResponse{
		Status: true,
		Id:     id,
	})
}

func HandleDeleteTemplateVar(w http.ResponseWriter, r *http.Request) {
	templateVarId := r.PathValue("templatevar_id")

	// Support lookup by both ID and name
	db := database.GetInstance()
	var templateVar *model.TemplateVar
	var err error
	if validate.UUID(templateVarId) {
		// Lookup by ID
		templateVar, err = db.GetTemplateVar(templateVarId)
	} else {
		// Lookup by name
		templateVar, err = db.GetTemplateVarByName(templateVarId)
	}
	if err != nil || templateVar.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "template variable not found"})
		return
	}

	user := r.Context().Value("user").(*model.User)

	// Delete the template variable
	templateVar.IsDeleted = true
	templateVar.Value = "" // the record is kept for days
	templateVar.UpdatedAt = hlc.Now()
	templateVar.UpdatedUserId = user.Id
	err = db.SaveTemplateVar(templateVar)
	if err != nil {
		rest.WriteResponse(http.StatusInternalServerError, w, r, ErrorResponse{Error: err.Error()})
		return
	}

	service.GetTransport().GossipTemplateVar(templateVar)
	sse.PublishTemplateVarsDeleted(templateVar.Id)

	audit.LogWithRequest(r,
		user.Username,
		model.AuditActorTypeUser,
		model.AuditEventVarDelete,
		fmt.Sprintf("Deleted variable %s", templateVar.Name),
		&map[string]interface{}{
			"var_id":   templateVar.Id,
			"var_name": templateVar.Name,
		},
	)

	w.WriteHeader(http.StatusOK)
}

func HandleGetTemplateVar(w http.ResponseWriter, r *http.Request) {
	templateVarId := r.PathValue("templatevar_id")

	// Support lookup by both ID and name
	var templateVar *model.TemplateVar
	var err error
	db := database.GetInstance()

	if validate.UUID(templateVarId) {
		// Lookup by ID
		templateVar, err = db.GetTemplateVar(templateVarId)
	} else {
		// Lookup by name
		templateVar, err = db.GetTemplateVarByName(templateVarId)
	}
	if err != nil {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: err.Error()})
		return
	}
	if templateVar == nil || templateVar.IsDeleted {
		rest.WriteResponse(http.StatusNotFound, w, r, ErrorResponse{Error: "Template variable not found"})
		return
	}

	var val string

	if templateVar.Protected {
		val = ""
	} else {
		val = templateVar.Value
	}

	data := &apiclient.TemplateVarValue{
		Id:         templateVar.Id,
		Name:       templateVar.Name,
		Value:      val,
		Zones:      templateVar.Zones,
		Local:      templateVar.Local,
		Protected:  templateVar.Protected,
		Restricted: templateVar.Restricted,
		IsManaged:  templateVar.IsManaged,
	}

	rest.WriteResponse(http.StatusOK, w, r, data)
}
