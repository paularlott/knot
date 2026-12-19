package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/service"
)

func poolFieldsTemplate() *model.Template {
	return &model.Template{CustomFields: []model.TemplateCustomField{
		{Name: "region", Type: "select", Options: []string{"eu", "us"}, Required: true},
		{Name: "size", Type: "text", Default: "small"},
	}}
}

func TestValidatePoolCustomFieldsStoresValuesWithoutDefaults(t *testing.T) {
	fields, status, err := validatePoolCustomFields(context.Background(), &model.User{}, poolFieldsTemplate(), []apiclient.CustomFieldValue{
		{Name: " region ", Value: "us"},
		{Name: "", Value: "ignored"},
		{Name: "region", Value: "eu"}, // last value wins
	}, nil, (&fakeFetchKeys{}).fetch)
	if err != nil {
		t.Fatalf("unexpected error (%d): %v", status, err)
	}
	want := []model.SpaceCustomField{{Name: "region", Value: "eu"}}
	if !slices.Equal(fields, want) {
		t.Fatalf("fields = %v, want %v", fields, want)
	}
}

func TestValidatePoolCustomFieldsRejects(t *testing.T) {
	tests := []struct {
		name   string
		values []apiclient.CustomFieldValue
		want   string
	}{
		{"unknown field", []apiclient.CustomFieldValue{{Name: "region", Value: "eu"}, {Name: "colour", Value: "red"}}, "no custom field(s): colour"},
		{"missing required", []apiclient.CustomFieldValue{{Name: "size", Value: "large"}}, "missing required custom field(s): region"},
		{"invalid option", []apiclient.CustomFieldValue{{Name: "region", Value: "mars"}}, "invalid value for custom field(s): region"},
		{"too large", []apiclient.CustomFieldValue{{Name: "region", Value: "eu"}, {Name: "size", Value: strings.Repeat("x", service.MaxCustomFieldValueSize+1)}}, "the limit is"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, status, err := validatePoolCustomFields(context.Background(), &model.User{}, poolFieldsTemplate(), tt.values, nil, (&fakeFetchKeys{}).fetch)
			if err == nil || status != http.StatusBadRequest || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got (%d, %v), want 400 containing %q", status, err, tt.want)
			}
		})
	}
}

// A value the pool already has is kept even if the option list has moved on.
func TestValidatePoolCustomFieldsKeepsUnchangedValue(t *testing.T) {
	previous := []model.SpaceCustomField{{Name: "region", Value: "ap"}}
	_, _, err := validatePoolCustomFields(context.Background(), &model.User{}, poolFieldsTemplate(), []apiclient.CustomFieldValue{{Name: "region", Value: "ap"}}, previous, (&fakeFetchKeys{}).fetch)
	if err != nil {
		t.Fatalf("unchanged value rejected: %v", err)
	}
}

// PUT /api/spaces/{id} refuses a custom field value over the cap with 400
// and stores nothing.
func TestUpdateSpaceCustomFieldCapped(t *testing.T) {
	owner, space, _ := restrictedFilesFixture(t)
	body, _ := json.Marshal(map[string]any{"name": space.Name, "template_id": space.TemplateId, "shell": "bash",
		"custom_fields": []map[string]any{{"name": "f", "value": strings.Repeat("x", 2<<20)}}})
	req := filesRequest("PUT", "/api/spaces/"+space.Id, string(body), owner)
	req.SetPathValue("space_id", space.Id)
	rr := httptest.NewRecorder()
	HandleUpdateSpace(rr, req)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "the limit is") {
		t.Fatalf("got %d %s, want 400 with the size refusal", rr.Code, rr.Body.String())
	}
	saved, err := database.GetInstance().GetSpace(space.Id)
	if err != nil || len(saved.CustomFields) != 0 {
		t.Fatalf("the oversized value was stored (%v)", err)
	}
}

// A stack definition with an oversized custom field value is refused.
func TestStackCustomFieldTooLarge(t *testing.T) {
	req := &apiclient.StackDefinitionRequest{Spaces: []apiclient.StackDefSpace{{Name: "a"}}}
	req.Spaces[0].CustomFields = []apiclient.StackDefCustomField{{Name: "f", Value: strings.Repeat("x", service.MaxCustomFieldValueSize)}}
	if refusal := stackCustomFieldTooLarge(req); refusal != "" {
		t.Fatalf("a value at the limit was refused: %s", refusal)
	}
	req.Spaces[0].CustomFields[0].Value += "x"
	if refusal := stackCustomFieldTooLarge(req); !strings.Contains(refusal, "the limit is") {
		t.Fatalf("refusal = %q", refusal)
	}
}
