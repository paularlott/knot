package web

import (
	"errors"
	"sort"
	"testing"

	"github.com/paularlott/knot/internal/agentapi/msg"
	"github.com/paularlott/knot/internal/database/model"
)

// An apply records, for a restricted space, only the forwards the agent is
// running afterwards: one it already ran as asked and one it started, never
// one that failed to start.
func TestStartForwardsRunningOnly(t *testing.T) {
	desired := map[uint16]agentForward{
		9100: {LocalPort: 9100, TargetRef: "b", RemotePort: 8080}, // already running
		9200: {LocalPort: 9200, TargetRef: "b", RemotePort: 8081}, // starts
		9300: {LocalPort: 9300, TargetRef: "b", RemotePort: 8082}, // agent refuses
		9400: {LocalPort: 9400, TargetRef: "b", RemotePort: 8083}, // link error
	}
	current := map[uint16]*msg.PortForwardInfo{9100: {LocalPort: 9100, Space: "b", RemotePort: 8080}}
	var sent []uint16
	send := func(req *msg.PortForwardRequest) (*msg.PortForwardResponse, error) {
		sent = append(sent, req.LocalPort)
		switch req.LocalPort {
		case 9300:
			return &msg.PortForwardResponse{Error: "port in use"}, nil
		case 9400:
			return nil, errors.New("link down")
		}
		return &msg.PortForwardResponse{Success: true}, nil
	}

	started, running, errs := startForwards(desired, current, send)
	if len(sent) != 3 {
		t.Errorf("sent %v, want the three not already running", sent)
	}
	if len(started) != 1 || started[0].LocalPort != 9200 {
		t.Errorf("started %+v", started)
	}
	var ports []int
	for _, r := range running {
		ports = append(ports, int(r.LocalPort))
	}
	sort.Ints(ports)
	if len(ports) != 2 || ports[0] != 9100 || ports[1] != 9200 {
		t.Errorf("running %v, want [9100 9200]", ports)
	}
	if len(errs) != 2 {
		t.Errorf("errors %v, want two", errs)
	}
}

// A forward asked for without persistent is recorded as temporary, and
// reported as not persistent, whether the agent already ran it or just
// started it; one asked for with persistent is kept.
func TestStartForwardsTemporary(t *testing.T) {
	desired := map[uint16]agentForward{
		9100: {LocalPort: 9100, TargetRef: "b", RemotePort: 8080, Temporary: true},  // already running
		9200: {LocalPort: 9200, TargetRef: "b", RemotePort: 8081, Temporary: true},  // starts
		9300: {LocalPort: 9300, TargetRef: "b", RemotePort: 8082, Temporary: false}, // starts, persistent
	}
	current := map[uint16]*msg.PortForwardInfo{9100: {LocalPort: 9100, Space: "b", RemotePort: 8080}}
	send := func(req *msg.PortForwardRequest) (*msg.PortForwardResponse, error) {
		return &msg.PortForwardResponse{Success: true}, nil
	}
	started, running, errs := startForwards(desired, current, send)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	for _, r := range running {
		if want := r.LocalPort != 9300; r.Temporary != want {
			t.Errorf("recorded %d temporary=%v, want %v", r.LocalPort, r.Temporary, want)
		}
	}
	for _, s := range started {
		if want := s.LocalPort == 9300; s.Persistent != want {
			t.Errorf("reported %d persistent=%v, want %v", s.LocalPort, s.Persistent, want)
		}
	}
}

// A restricted space's forward is listed as persistent only when its
// record is kept, not temporary.
func TestKeptForward(t *testing.T) {
	space := &model.Space{PortForwards: []model.PortForwardEntry{
		{LocalPort: 9000, Space: "a", RemotePort: 80},
		{LocalPort: 9001, Space: "b", RemotePort: 81, Temporary: true},
	}}
	if !keptForward(space, 9000) || keptForward(space, 9001) || keptForward(space, 9002) {
		t.Error("want only 9000 kept")
	}
}
