package api_utils

import (
	"net/http"

	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/egress"
	"github.com/paularlott/knot/internal/util/rest"
)

// RequestSpace returns the space a request comes from, or nil when the
// request isn't from a space (only the agent's token carries one) or the
// space can't be found. It is read on every call, so restrictions the space
// applies to itself take effect straight away.
func RequestSpace(r *http.Request) *model.Space {
	spaceId, _ := r.Context().Value("space_id").(string)
	if spaceId == "" {
		return nil
	}
	space, err := database.GetInstance().GetSpace(spaceId)
	if err != nil || space == nil {
		return nil
	}
	return space
}

// RequestRestrictions returns the restrictions of the restricted space a
// request comes from (set by the authentication middleware), or nil when
// the request is not from a restricted space.
func RequestRestrictions(r *http.Request) *egress.Restrictions {
	res, _ := r.Context().Value("space_restrictions").(*egress.Restrictions)
	return res
}

// RequestSpaceTemplate returns the template of the space a request comes
// from, or nil when the request isn't from a space or the template can't be
// found. It is read on every call, so changing a template's settings applies
// to its spaces straight away.
func RequestSpaceTemplate(r *http.Request) *model.Template {
	space := RequestSpace(r)
	if space == nil || space.TemplateId == "" {
		return nil
	}
	template, err := database.GetInstance().GetTemplate(space.TemplateId)
	if err != nil {
		return nil
	}
	return template
}

// FileStorageAllowed refuses file storage requests from spaces whose
// template switches file storage off, or that have switched it off
// themselves.
func FileStorageAllowed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if refusal := FileStorageRefusal(RequestSpace(r), RequestSpaceTemplate(r)); refusal != "" {
			rest.WriteResponse(http.StatusForbidden, w, r, struct {
				Error string `json:"error" msgpack:"error"`
			}{Error: refusal})
			return
		}
		next(w, r)
	}
}

// FileStorageRefusal says why a space made from template may not use file
// storage, or "" when it may. Either may be nil, which refuses nothing.
func FileStorageRefusal(space *model.Space, template *model.Template) string {
	if template != nil && template.DisableFileStorage {
		return "file storage is switched off for spaces made from this template"
	}
	if space != nil && space.Restrictions.Active && space.Restrictions.Files == model.SpaceFilesNone {
		return "file storage is switched off for this space by its restrictions"
	}
	return ""
}
