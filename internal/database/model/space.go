package model

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"

	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/internal/sshd"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/log"
)

type SpaceCustomField struct {
	Name  string `json:"name" msgpack:"name"`
	Value string `json:"value" msgpack:"value"`
}

type AltNameEntry struct {
	Name string `json:"name" msgpack:"name"`
	Port uint16 `json:"port" msgpack:"port"`
}

// Value implements the driver.Valuer interface.
func (a AltNameEntry) Value() (driver.Value, error) {
	return json.Marshal(a)
}

// Scan implements the sql.Scanner interface.
func (a *AltNameEntry) Scan(value interface{}) error {
	b, ok := value.([]byte)
	if !ok {
		return nil
	}
	return json.Unmarshal(b, a)
}

type PortForwardEntry struct {
	LocalPort  uint16 `json:"local_port" yaml:"local_port" msgpack:"local_port"`
	Space      string `json:"space" yaml:"space" msgpack:"space"`
	RemotePort uint16 `json:"remote_port" yaml:"remote_port" msgpack:"remote_port"`
	// Temporary marks a forward from a restricted space asked for without
	// persistent: the server records it only as the grant while it runs,
	// and drops it when the space stops or its agent restarts.
	Temporary bool `json:"temporary,omitempty" yaml:"-" msgpack:"temporary,omitempty"`
}

// Value implements the driver.Valuer interface.
func (pf PortForwardEntry) Value() (driver.Value, error) {
	return json.Marshal(pf)
}

// Scan implements the sql.Scanner interface.
func (pf *PortForwardEntry) Scan(value interface{}) error {
	b, ok := value.([]byte)
	if !ok {
		return nil
	}
	return json.Unmarshal(b, pf)
}

type SpaceVolume struct {
	Id        string `json:"id" msgpack:"id"`
	Namespace string `json:"Namespace" msgpack:"Namespace"`
	Type      string `json:"type,omitempty" msgpack:"type,omitempty"`
	// Shared is set on a path that, when the space last started, wasn't known to
	// be on a disk of its server alone. Servers from before 0.49 drop it.
	Shared bool `json:"shared,omitempty" msgpack:"shared,omitempty"`
}

// Value implements the driver.Valuer interface.
func (sv SpaceVolume) Value() (driver.Value, error) {
	return json.Marshal(sv)
}

// Scan implements the sql.Scanner interface.
func (sv *SpaceVolume) Scan(value interface{}) error {
	log.Warn("Scan")
	b, ok := value.([]byte)
	if !ok {
		return nil
	}

	return json.Unmarshal(b, &sv)
}

// VolumeDataMap is a custom type that implements the sql.Scanner and driver.Valuer interfaces
type VolumeDataMap map[string]SpaceVolume

// Moved returns what a space still has once it is moved to another server, which
// is its paths on storage they share.
func (v VolumeDataMap) Moved() VolumeDataMap {
	moved := VolumeDataMap{}
	for key, data := range v {
		if data.Shared {
			moved[key] = data
		}
	}
	return moved
}

// Value implements the driver.Valuer interface.
func (v VolumeDataMap) Value() (driver.Value, error) {
	j, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return driver.Value([]byte(j)), nil
}

// Scan implements the sql.Scanner interface.
func (v *VolumeDataMap) Scan(value interface{}) error {
	// MySQL hands TEXT columns over as []byte, PostgreSQL as string.
	switch data := value.(type) {
	case []byte:
		return json.Unmarshal(data, v)
	case string:
		return json.Unmarshal([]byte(data), v)
	case nil:
		*v = VolumeDataMap{}
		return nil
	}
	return fmt.Errorf("failed to unmarshal JSONB value: %v", value)
}

// SpaceJob is one job definition stored on the space and pushed to the agent,
// which holds it in memory only — the space record is the source of truth.
type SpaceJob struct {
	Name     string `json:"name" msgpack:"name"`
	Command  string `json:"command" msgpack:"command"`
	Schedule string `json:"schedule,omitempty" msgpack:"schedule,omitempty"` // 5-field cron expression, empty = manual only
	Enabled  bool   `json:"enabled" msgpack:"enabled"`                       // gates automatic firing only, manual runs always work
}

// Space object
type Space struct {
	Id               string             `json:"space_id" db:"space_id,pk" msgpack:"space_id"`
	ParentSpaceId    string             `json:"parent_space_id" db:"parent_space_id" msgpack:"parent_space_id"`
	PoolId           string             `json:"pool_id" db:"pool_id" msgpack:"pool_id"`
	UserId           string             `json:"user_id" db:"user_id" msgpack:"user_id"`
	TemplateId       string             `json:"template_id" db:"template_id" msgpack:"template_id"`
	Shares           []string           `json:"shares" db:"shares,json" msgpack:"shares"`
	DependsOn        []string           `json:"depends_on" db:"depends_on,json" msgpack:"depends_on"`
	SharedWithUserId string             `json:"-" msgpack:"-"`
	Name             string             `json:"name" db:"name" msgpack:"name"`
	Description      string             `json:"description" db:"description" msgpack:"description"`
	Note             string             `json:"note" db:"note" msgpack:"note"`
	Stack            string             `json:"stack" db:"stack" msgpack:"stack"`
	StackPrefix      string             `json:"stack_prefix" db:"stack_prefix" msgpack:"stack_prefix"`
	Zone             string             `json:"zone" db:"zone" msgpack:"zone"`
	NodeId           string             `json:"node_id,omitempty" db:"node_id" msgpack:"node_id,omitempty"`
	Shell            string             `json:"shell" db:"shell" msgpack:"shell"`
	StartupScriptId  string             `json:"startup_script_id" db:"startup_script_id" msgpack:"startup_script_id"`
	TemplateHash     string             `json:"template_hash" db:"template_hash" msgpack:"template_hash"`
	NomadNamespace   string             `json:"nomad_namespace" db:"nomad_namespace" msgpack:"nomad_namespace"`
	ContainerId      string             `json:"container_id" db:"container_id" msgpack:"container_id"`
	IPAddress        string             `json:"ip_address,omitempty" db:"ip_address" msgpack:"ip_address,omitempty"` // KVM spaces: the VM's static IP, chosen at create time
	IconURL          string             `json:"icon_url" db:"icon_url" msgpack:"icon_url"`
	VolumeData       VolumeDataMap      `json:"volume_data" db:"volume_data" msgpack:"volume_data"`
	SSHHostSigner    string             `json:"ssh_host_signer" db:"ssh_host_signer" msgpack:"ssh_host_signer"`
	IsDeployed       bool               `json:"is_deployed" db:"is_deployed" msgpack:"is_deployed"`
	IsPending        bool               `json:"is_pending" db:"is_pending" msgpack:"is_pending"`       // Flags if the space is pending a state change, starting or stopping
	StartFailed      bool               `json:"start_failed" db:"start_failed" msgpack:"start_failed"` // Flags if the latest start ended without the space running, its start-up log says why
	AskedAt          hlc.Timestamp      `json:"asked_at" db:"asked_at" msgpack:"asked_at"`             // When the last start, stop, restart or delete was asked for. Nomad spaces only, as any server may be asked
	AskedToRun       bool               `json:"asked_to_run" db:"asked_to_run" msgpack:"asked_to_run"` // Flags if that was a start or restart
	IsDeleting       bool               `json:"is_deleting" db:"is_deleting" msgpack:"is_deleting"`
	IsDeleted        bool               `json:"is_deleted" db:"is_deleted" msgpack:"is_deleted"`
	AltNames         []AltNameEntry     `json:"alt_names" msgpack:"alt_names"`
	CustomFields     []SpaceCustomField `json:"custom_fields" db:"custom_fields,json" msgpack:"custom_fields"`
	PortForwards     []PortForwardEntry `json:"port_forwards" db:"port_forwards,json" msgpack:"port_forwards"`
	Jobs             []SpaceJob         `json:"jobs" db:"jobs,json" msgpack:"jobs"`
	JobsEnabled      bool               `json:"jobs_enabled" db:"jobs_enabled" msgpack:"jobs_enabled"`
	Restrictions     SpaceRestrictions  `json:"restrictions" db:"restrictions,json" msgpack:"restrictions"` // held until lifted from outside the space
	StartedAt        time.Time          `json:"started_at" db:"started_at" msgpack:"started_at"`
	CreatedAt        time.Time          `json:"created_at" db:"created_at" msgpack:"created_at"`
	UpdatedAt        hlc.Timestamp      `json:"updated_at" db:"updated_at" msgpack:"updated_at"`

	// Exclusive pool-member lease. Set on pool spaces only, while a lease
	// granted from the pool is held (or has ended but in-flight work has
	// not drained yet — the pool sweep clears all four fields once the
	// member returns to the shared pool). A nil LeaseExpiresAt means the
	// lease never expires (NULL column; the MySQL driver cannot round-trip
	// a zero time.Time).
	LeaseId         string     `json:"lease_id" db:"lease_id" msgpack:"lease_id"`
	LeaseUserId     string     `json:"lease_user_id" db:"lease_user_id" msgpack:"lease_user_id"`
	LeaseExpiresAt  *time.Time `json:"lease_expires_at" db:"lease_expires_at" msgpack:"lease_expires_at"`
	LeaseExtensions int        `json:"lease_extensions" db:"lease_extensions" msgpack:"lease_extensions"`
}

// LeaseActive reports whether the space currently holds an unexpired
// exclusive lease. A nil LeaseExpiresAt means the lease never expires.
func (s *Space) LeaseActive() bool {
	return s.LeaseId != "" && (s.LeaseExpiresAt == nil || time.Now().UTC().Before(*s.LeaseExpiresAt))
}

// LeasePastExpiry reports whether the space holds a lease whose time is up
// (or that was released early) but which has not been reclaimed yet.
func (s *Space) LeasePastExpiry() bool {
	return s.LeaseId != "" && s.LeaseExpiresAt != nil && !time.Now().UTC().Before(*s.LeaseExpiresAt)
}

// LeaseClear removes all lease fields, returning the space to the shared pool.
func (s *Space) LeaseClear() {
	s.LeaseId = ""
	s.LeaseUserId = ""
	s.LeaseExpiresAt = nil
	s.LeaseExtensions = 0
}

// StopAsked reports whether the last thing asked of a Nomad space, on any
// server, was to stop it or delete it.
func (s *Space) StopAsked() bool {
	return s.AskedAt != 0 && !s.AskedToRun
}

// StopIgnored reports whether a Nomad space runs, and isn't being stopped, though
// the last thing asked was a stop: a server started it before it heard of that.
func (s *Space) StopIgnored() bool {
	return s.StopAsked() && s.IsDeployed && !s.IsPending && !s.IsDeleting && !s.IsDeleted
}

// WithdrawStop records that a stop couldn't be made, so that the space may run
// on. What was asked for since, here or on another server, still counts.
func (s *Space) WithdrawStop() {
	if s.StopAsked() && s.IsDeployed {
		s.AskedAt, s.AskedToRun = s.AskedAt+1, true
	}
}

// TakeAsked takes from another version of the record of a Nomad space, be it
// the older one, what must not be lost to the later: the last thing asked for,
// with the deletion that it may be, and the name of the job, which only the
// server that made it knows at first. It reports whether there was any.
func (s *Space) TakeAsked(other *Space) bool {
	took := false
	if other.AskedAt.After(s.AskedAt) {
		s.AskedAt, s.AskedToRun = other.AskedAt, other.AskedToRun
		if other.IsDeleted {
			s.IsDeleted, s.Name = true, other.Name
		}
		took = true
	}
	if s.NomadNamespace == "" && other.NomadNamespace != "" {
		s.NomadNamespace, s.ContainerId = other.NomadNamespace, other.ContainerId
		took = true
	}
	return took
}

// DropTemporaryForwards removes the temporary forwards from the space's
// recorded forwards, reporting whether it held any.
func (s *Space) DropTemporaryForwards() bool {
	kept := make([]PortForwardEntry, 0, len(s.PortForwards))
	for _, pf := range s.PortForwards {
		if !pf.Temporary {
			kept = append(kept, pf)
		}
	}
	if len(kept) == len(s.PortForwards) {
		return false
	}
	s.PortForwards = kept
	return true
}

func NewSpace(name string, description string, userId string, templateId string, shell string, altNames *[]AltNameEntry, zone string, iconURL string, customFields []SpaceCustomField) *Space {
	id, err := uuid.NewV7()
	if err != nil {
		log.Fatal(err.Error())
	}

	// Create a host key for the space
	ed25519, err := sshd.GenerateEd25519PrivateKey()
	if err != nil {
		log.Fatal(err.Error())
	}

	now := time.Now().UTC()

	space := &Space{
		Id:               id.String(),
		PoolId:           "",
		UserId:           userId,
		TemplateId:       templateId,
		Name:             name,
		Description:      description,
		AltNames:         *altNames,
		Shell:            shell,
		StartupScriptId:  "",
		TemplateHash:     "",
		IsDeployed:       false,
		IsPending:        false,
		IsDeleting:       false,
		VolumeData:       make(map[string]SpaceVolume),
		Jobs:             []SpaceJob{},
		JobsEnabled:      true,
		StartedAt:        now,
		CreatedAt:        now,
		UpdatedAt:        hlc.Now(),
		Zone:             zone,
		SSHHostSigner:    ed25519,
		Shares:           []string{},
		DependsOn:        []string{},
		SharedWithUserId: "",
		IconURL:          iconURL,
		CustomFields:     customFields,
		PortForwards:     []PortForwardEntry{},
	}

	return space
}

// HasEverStarted returns if the space has been started since it was created.
// StartedAt alone doesn't say so, as a new space has the time it was created.
// Nothing deploys a manual space, but its agent's connecting sets that.
func (s *Space) HasEverStarted(template *Template) bool {
	return s.TemplateHash != "" || template != nil && template.IsManual() && s.StartedAt.After(s.CreatedAt)
}

func (s *Space) MaxUptimeReached(template *Template) bool {
	if template.MaxUptimeUnit == "disabled" {
		return false
	}

	if template.MaxUptime == 0 {
		return true
	}

	var maxUptime time.Duration
	switch template.MaxUptimeUnit {
	case "minute":
		maxUptime = time.Duration(template.MaxUptime) * time.Minute
	case "hour":
		maxUptime = time.Duration(template.MaxUptime) * time.Hour
	case "day":
		maxUptime = time.Duration(template.MaxUptime) * 24 * time.Hour
	default:
		maxUptime = time.Duration(template.MaxUptime) * time.Hour // fallback to hour
	}

	if s.StartedAt.Add(maxUptime).Before(time.Now().UTC()) {
		return true
	}

	return false
}

// IdleTimeoutReached reports whether the space has gone longer than the
// template's idle timeout without user activity. lastActivityAtUnix is the
// agent-reported time of the most recent activity — terminal input, proxied
// connections, method calls, sustained CPU, or (on pro) filesystem writes.
// 0 means the agent does not report activity at all, in which case the space
// is never idle-stopped.
func (s *Space) IdleTimeoutReached(template *Template, lastActivityAtUnix int64) bool {
	idleTimeout := template.IdleTimeoutDuration()
	if idleTimeout == 0 || lastActivityAtUnix <= 0 {
		return false
	}

	return time.Now().UTC().Unix()-lastActivityAtUnix > int64(idleTimeout/time.Second)
}

func (s *Space) NormalizeShares() {
	seen := map[string]bool{}
	normalized := make([]string, 0, len(s.Shares))

	for _, shareUserId := range s.Shares {
		if shareUserId == "" || seen[shareUserId] {
			continue
		}
		seen[shareUserId] = true
		normalized = append(normalized, shareUserId)
	}

	if len(normalized) == 0 && s.SharedWithUserId != "" {
		normalized = append(normalized, s.SharedWithUserId)
	}

	s.Shares = normalized
	if len(s.Shares) > 0 {
		s.SharedWithUserId = s.Shares[0]
	} else {
		s.SharedWithUserId = ""
	}
}

func (s *Space) NormalizeDependsOn() {
	seen := map[string]bool{}
	normalized := make([]string, 0, len(s.DependsOn))

	for _, dependencyId := range s.DependsOn {
		if dependencyId == "" || seen[dependencyId] {
			continue
		}
		seen[dependencyId] = true
		normalized = append(normalized, dependencyId)
	}

	s.DependsOn = normalized
}

func (s *Space) SharedUserIds() []string {
	s.NormalizeShares()

	userIds := make([]string, 0, len(s.Shares))
	userIds = append(userIds, s.Shares...)

	return userIds
}

func (s *Space) IsSharedWith(userId string) bool {
	if userId == "" {
		return false
	}

	for _, sharedUserId := range s.SharedUserIds() {
		if sharedUserId == userId {
			return true
		}
	}

	return false
}

func (s *Space) SetSingleShare(userId string) {
	if userId == "" {
		s.Shares = []string{}
		s.SharedWithUserId = ""
		return
	}

	s.Shares = []string{userId}
	s.SharedWithUserId = userId
}
