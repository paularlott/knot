package service

import (
	"testing"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
)

// A restricted space may reach a port of another space or pool only through
// a forward set up from outside to exactly that target and port: recorded
// on the space, or in its template.
func TestForwardGranted(t *testing.T) {
	f := newForwardFixture(t, "granted")
	src := f.space(t, f.owner, "src"+uuid.NewString()[:6])
	svc := f.space(t, f.owner, "svc"+uuid.NewString()[:6])
	other := f.space(t, f.owner, "oth"+uuid.NewString()[:6])
	tmplTarget := f.space(t, f.owner, "tpl"+uuid.NewString()[:6])
	shared := f.space(t, f.client, "shr"+uuid.NewString()[:6])
	temp := f.space(t, f.owner, "tmp"+uuid.NewString()[:6])
	pool := f.pool(t, f.owner, "pool"+uuid.NewString()[:6], 1)

	tmpl, err := database.GetInstance().GetTemplate(src.TemplateId)
	if err != nil || tmpl == nil {
		t.Fatalf("template: %v", err)
	}
	tmpl.PortForwards = []model.PortForwardEntry{{LocalPort: 7000, Space: tmplTarget.Name, RemotePort: 7000}}
	if err := database.GetInstance().SaveTemplate(tmpl, nil); err != nil {
		t.Fatal(err)
	}
	src.PortForwards = []model.PortForwardEntry{
		{LocalPort: 9000, Space: svc.Name, RemotePort: 8080},
		{LocalPort: 9001, Space: f.client.Username + "--" + shared.Name, RemotePort: 5432},
		{LocalPort: 9002, Space: pool.Name, RemotePort: 5432},
		{LocalPort: 9003, Space: temp.Name, RemotePort: 8080, Temporary: true},
	}

	tests := []struct {
		name, ref, port string
		want            bool
	}{
		{"granted by name", svc.Name, "8080", true},
		{"granted by id", svc.Id, "8080", true},
		{"another port of the same space", svc.Name, "5432", false},
		{"a space with no forward", other.Name, "8080", false},
		{"another user's space, qualified", f.client.Username + "--" + shared.Name, "5432", true},
		{"pool", pool.Name, "5432", true},
		{"pool, other port", pool.Name, "8080", false},
		{"the template's forward", tmplTarget.Name, "7000", true},
		{"a temporary forward, while it exists", temp.Name, "8080", true},
		{"the template's target, other port", tmplTarget.Name, "7001", false},
		{"bad port", svc.Name, "x", false},
		{"unknown target", "nope", "8080", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ForwardGranted(src, tt.port, tt.ref); got != tt.want {
				t.Errorf("ForwardGranted(%q, %q) = %v, want %v", tt.ref, tt.port, got, tt.want)
			}
		})
	}
	if ForwardGranted(nil, "8080", svc.Name) {
		t.Error("nil source granted")
	}
}

// Dropping a space's temporary forwards saves it with only its kept ones,
// and so ends their grants.
func TestPruneTemporaryForwards(t *testing.T) {
	f := newForwardFixture(t, "prune")
	src := f.space(t, f.owner, "src"+uuid.NewString()[:6])
	kept := f.space(t, f.owner, "kpt"+uuid.NewString()[:6])
	temp := f.space(t, f.owner, "tmp"+uuid.NewString()[:6])
	src.PortForwards = []model.PortForwardEntry{
		{LocalPort: 9000, Space: kept.Name, RemotePort: 8080},
		{LocalPort: 9001, Space: temp.Name, RemotePort: 8080, Temporary: true},
	}
	if err := database.GetInstance().SaveSpace(src, nil); err != nil {
		t.Fatal(err)
	}

	if err := PruneTemporaryForwards(src); err != nil {
		t.Fatal(err)
	}
	stored, err := database.GetInstance().GetSpace(src.Id)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.PortForwards) != 1 || stored.PortForwards[0].LocalPort != 9000 {
		t.Errorf("stored %+v, want only the kept forward", stored.PortForwards)
	}
	if !ForwardGranted(stored, "8080", kept.Name) || ForwardGranted(stored, "8080", temp.Name) {
		t.Error("grants after the prune: want the kept forward's only")
	}
}
