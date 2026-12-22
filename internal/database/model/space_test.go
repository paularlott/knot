package model

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/shamaton/msgpack/v3"
	"go.yaml.in/yaml/v4"
)

func TestNewSpace(t *testing.T) {
	altNames := []AltNameEntry{{Name: "alt1", Port: 80}, {Name: "alt2", Port: 8080}}
	customFields := []SpaceCustomField{
		{Name: "field1", Value: "value1"},
	}

	space := NewSpace("test-space", "test description", "user-123", "template-456", "/bin/bash", &altNames, "zone1", "icon.png", customFields)

	if space.Id == "" {
		t.Error("Space ID should not be empty")
	}
	if space.Name != "test-space" {
		t.Errorf("Expected name 'test-space', got '%s'", space.Name)
	}
	if space.UserId != "user-123" {
		t.Errorf("Expected userId 'user-123', got '%s'", space.UserId)
	}
	if space.TemplateId != "template-456" {
		t.Errorf("Expected templateId 'template-456', got '%s'", space.TemplateId)
	}
	if space.Shell != "/bin/bash" {
		t.Errorf("Expected shell '/bin/bash', got '%s'", space.Shell)
	}
	if len(space.AltNames) != 2 {
		t.Errorf("Expected 2 alt names, got %d", len(space.AltNames))
	}
	if space.Zone != "zone1" {
		t.Errorf("Expected zone 'zone1', got '%s'", space.Zone)
	}
	if space.IconURL != "icon.png" {
		t.Errorf("Expected iconURL 'icon.png', got '%s'", space.IconURL)
	}
	if len(space.CustomFields) != 1 {
		t.Errorf("Expected 1 custom field, got %d", len(space.CustomFields))
	}
	if space.IsDeployed {
		t.Error("New space should not be deployed")
	}
	if space.IsPending {
		t.Error("New space should not be pending")
	}
	if space.IsDeleting {
		t.Error("New space should not be deleting")
	}
	if space.SSHHostSigner == "" {
		t.Error("SSH host signer should be generated")
	}
	if space.VolumeData == nil {
		t.Error("VolumeData should be initialized")
	}
	if len(space.DependsOn) != 0 {
		t.Errorf("Expected no dependencies, got %d", len(space.DependsOn))
	}
}

func TestMaxUptimeReached(t *testing.T) {
	tests := []struct {
		name           string
		maxUptime      uint32
		maxUptimeUnit  string
		startedAt      time.Time
		expectedResult bool
	}{
		{
			name:           "disabled uptime",
			maxUptime:      10,
			maxUptimeUnit:  "disabled",
			startedAt:      time.Now().UTC().Add(-1 * time.Hour),
			expectedResult: false,
		},
		{
			name:           "zero uptime",
			maxUptime:      0,
			maxUptimeUnit:  "hour",
			startedAt:      time.Now().UTC(),
			expectedResult: true,
		},
		{
			name:           "uptime not reached - minutes",
			maxUptime:      30,
			maxUptimeUnit:  "minute",
			startedAt:      time.Now().UTC().Add(-10 * time.Minute),
			expectedResult: false,
		},
		{
			name:           "uptime reached - minutes",
			maxUptime:      10,
			maxUptimeUnit:  "minute",
			startedAt:      time.Now().UTC().Add(-15 * time.Minute),
			expectedResult: true,
		},
		{
			name:           "uptime not reached - hours",
			maxUptime:      2,
			maxUptimeUnit:  "hour",
			startedAt:      time.Now().UTC().Add(-1 * time.Hour),
			expectedResult: false,
		},
		{
			name:           "uptime reached - hours",
			maxUptime:      1,
			maxUptimeUnit:  "hour",
			startedAt:      time.Now().UTC().Add(-2 * time.Hour),
			expectedResult: true,
		},
		{
			name:           "uptime not reached - days",
			maxUptime:      2,
			maxUptimeUnit:  "day",
			startedAt:      time.Now().UTC().Add(-24 * time.Hour),
			expectedResult: false,
		},
		{
			name:           "uptime reached - days",
			maxUptime:      1,
			maxUptimeUnit:  "day",
			startedAt:      time.Now().UTC().Add(-25 * time.Hour),
			expectedResult: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			space := &Space{
				StartedAt: tt.startedAt,
			}
			template := &Template{
				MaxUptime:     tt.maxUptime,
				MaxUptimeUnit: tt.maxUptimeUnit,
			}

			result := space.MaxUptimeReached(template)
			if result != tt.expectedResult {
				t.Errorf("Expected %v, got %v", tt.expectedResult, result)
			}
		})
	}
}

func TestIdleTimeoutReached(t *testing.T) {
	tests := []struct {
		name               string
		idleTimeout        uint32
		idleTimeoutUnit    string
		lastActivityAtUnix int64
		expectedResult     bool
	}{
		{
			name:               "disabled unit",
			idleTimeout:        30,
			idleTimeoutUnit:    "disabled",
			lastActivityAtUnix: time.Now().UTC().Add(-24 * time.Hour).Unix(),
			expectedResult:     false,
		},
		{
			name:               "zero value is disabled, unlike max uptime",
			idleTimeout:        0,
			idleTimeoutUnit:    "hour",
			lastActivityAtUnix: time.Now().UTC().Add(-24 * time.Hour).Unix(),
			expectedResult:     false,
		},
		{
			name:               "agent not reporting activity is never idle",
			idleTimeout:        1,
			idleTimeoutUnit:    "hour",
			lastActivityAtUnix: 0,
			expectedResult:     false,
		},
		{
			name:               "not idle - minutes",
			idleTimeout:        30,
			idleTimeoutUnit:    "minute",
			lastActivityAtUnix: time.Now().UTC().Add(-10 * time.Minute).Unix(),
			expectedResult:     false,
		},
		{
			name:               "idle - minutes",
			idleTimeout:        10,
			idleTimeoutUnit:    "minute",
			lastActivityAtUnix: time.Now().UTC().Add(-15 * time.Minute).Unix(),
			expectedResult:     true,
		},
		{
			name:               "not idle - hours",
			idleTimeout:        2,
			idleTimeoutUnit:    "hour",
			lastActivityAtUnix: time.Now().UTC().Add(-1 * time.Hour).Unix(),
			expectedResult:     false,
		},
		{
			name:               "idle - hours",
			idleTimeout:        1,
			idleTimeoutUnit:    "hour",
			lastActivityAtUnix: time.Now().UTC().Add(-2 * time.Hour).Unix(),
			expectedResult:     true,
		},
		{
			name:               "not idle - days",
			idleTimeout:        2,
			idleTimeoutUnit:    "day",
			lastActivityAtUnix: time.Now().UTC().Add(-24 * time.Hour).Unix(),
			expectedResult:     false,
		},
		{
			name:               "idle - days",
			idleTimeout:        1,
			idleTimeoutUnit:    "day",
			lastActivityAtUnix: time.Now().UTC().Add(-25 * time.Hour).Unix(),
			expectedResult:     true,
		},
		{
			name:               "unknown unit falls back to hours",
			idleTimeout:        1,
			idleTimeoutUnit:    "fortnight",
			lastActivityAtUnix: time.Now().UTC().Add(-2 * time.Hour).Unix(),
			expectedResult:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			space := &Space{}
			template := &Template{
				IdleTimeout:     tt.idleTimeout,
				IdleTimeoutUnit: tt.idleTimeoutUnit,
			}

			result := space.IdleTimeoutReached(template, tt.lastActivityAtUnix)
			if result != tt.expectedResult {
				t.Errorf("Expected %v, got %v", tt.expectedResult, result)
			}
		})
	}
}

func TestVolumeDataMapValueScan(t *testing.T) {
	volumeData := VolumeDataMap{
		"vol1": SpaceVolume{
			Id:        "volume-123",
			Namespace: "default",
			Type:      "csi",
		},
	}

	value, err := volumeData.Value()
	if err != nil {
		t.Fatalf("Value() failed: %v", err)
	}

	var scanned VolumeDataMap
	err = scanned.Scan(value)
	if err != nil {
		t.Fatalf("Scan() failed: %v", err)
	}

	if len(scanned) != 1 {
		t.Errorf("Expected 1 volume, got %d", len(scanned))
	}
	if scanned["vol1"].Id != "volume-123" {
		t.Errorf("Expected volume ID 'volume-123', got '%s'", scanned["vol1"].Id)
	}
}

func TestNormalizeDependsOn(t *testing.T) {
	space := &Space{
		DependsOn: []string{"dep-1", "", "dep-2", "dep-1", "dep-2"},
	}

	space.NormalizeDependsOn()

	if len(space.DependsOn) != 2 {
		t.Fatalf("Expected 2 dependencies, got %d", len(space.DependsOn))
	}
	if space.DependsOn[0] != "dep-1" || space.DependsOn[1] != "dep-2" {
		t.Fatalf("Unexpected dependencies: %#v", space.DependsOn)
	}
}

// A temporary forward keeps its mark through the stored JSON (every driver)
// and msgpack (gossip), is left out when not set, and never reaches
// template YAML.
func TestPortForwardEntryTemporaryRoundTrip(t *testing.T) {
	space := Space{Id: "s", PortForwards: []PortForwardEntry{
		{LocalPort: 9000, Space: "a", RemotePort: 80},
		{LocalPort: 9001, Space: "b", RemotePort: 81, Temporary: true},
	}}

	j, err := json.Marshal(space.PortForwards)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(j), `"temporary":true`) != 1 || strings.Contains(string(j), `"temporary":false`) {
		t.Errorf("json %s", j)
	}
	var fromJSON []PortForwardEntry
	if err := json.Unmarshal(j, &fromJSON); err != nil || len(fromJSON) != 2 || fromJSON[0].Temporary || !fromJSON[1].Temporary {
		t.Errorf("json round trip %+v %v", fromJSON, err)
	}

	m, err := msgpack.Marshal(&space)
	if err != nil {
		t.Fatal(err)
	}
	var fromMsgpack Space
	if err := msgpack.Unmarshal(m, &fromMsgpack); err != nil || len(fromMsgpack.PortForwards) != 2 || fromMsgpack.PortForwards[0].Temporary || !fromMsgpack.PortForwards[1].Temporary {
		t.Errorf("msgpack round trip %+v %v", fromMsgpack.PortForwards, err)
	}

	y, err := yaml.Marshal(space.PortForwards)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(y), "temporary") {
		t.Errorf("yaml carries the mark: %s", y)
	}
}

func TestDropTemporaryForwards(t *testing.T) {
	space := Space{PortForwards: []PortForwardEntry{
		{LocalPort: 9000}, {LocalPort: 9001, Temporary: true}, {LocalPort: 9002},
	}}
	if !space.DropTemporaryForwards() {
		t.Fatal("reported nothing dropped")
	}
	if len(space.PortForwards) != 2 || space.PortForwards[0].LocalPort != 9000 || space.PortForwards[1].LocalPort != 9002 {
		t.Errorf("left %+v", space.PortForwards)
	}
	if space.DropTemporaryForwards() {
		t.Error("reported a drop with none temporary")
	}
}
