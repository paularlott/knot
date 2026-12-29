package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/paularlott/gossip/hlc"
	"github.com/paularlott/knot/apiclient"
	"github.com/paularlott/knot/internal/config"
	"github.com/paularlott/knot/internal/database"
	"github.com/paularlott/knot/internal/database/model"
	"github.com/paularlott/knot/internal/health"
	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/methods"
	"github.com/paularlott/knot/internal/sse"
	"github.com/paularlott/knot/internal/startlog"
	"github.com/paularlott/knot/internal/util/validate"
)

const (
	PoolSweepInterval = 15 * time.Second
	PoolReapInterval  = 1 * time.Hour
	// PoolLeaseMaxWait bounds the server-side long-poll of Acquire.
	PoolLeaseMaxWait = 300 * time.Second
)

// Lease lifecycle errors. The API layer maps these onto status codes.
var (
	ErrPoolLeasesDisabled = errors.New("pool leases are not enabled — set lease_max_time on the pool first (edit the pool, or PUT /api/pools/{pool})")
	ErrPoolNotActive      = errors.New("pool is not active")
	ErrPoolExhausted      = errors.New("no free pool member available")
	ErrLeaseNotFound      = errors.New("lease not found")
	ErrLeaseNotHolder     = errors.New("lease is held by another user")
	ErrLeaseExtendLimit   = errors.New("lease extension limit reached")
	ErrLeaseDuration      = errors.New("lease duration exceeds the pool maximum")
)

// leaseView is the in-memory routing view of an exclusive member lease. It
// lets method routing and the port proxy exclude leased members without a
// database read on the hot path; the space record is the durable truth and
// both are reconciled by the sweep and gossip.
type leaseView struct {
	userId    string
	expiresAt int64 // unix seconds, 0 = never expires
}

type PoolService struct {
	mu               sync.Mutex
	pendingDeletions map[string]time.Time  // space ID -> first seen as excess stopped
	drained          map[string]bool       // space ID -> currently drained by pool sweep
	leases           map[string]*leaseView // space ID -> held (or draining) lease
	rrCounters       map[string]int        // pool ID -> round-robin cursor
	starting         map[string]bool       // space ID -> start running in the background
	createMu         sync.Mutex            // serializes member ordinal allocation
	refusals         StartRefusals         // members whose start was refused (IsStartRefused)
	ruled            StartRefusals         // members a rule keeps from starting for now (StartRuleError), to log it once
}

// PoolTemplateFixedMessage refuses a change to an existing pool's template:
// its members would be left on the old one, or converted half way.
const PoolTemplateFixedMessage = "a pool's template is fixed when it is created: to use another template, create a new pool"

// PoolNameFixedMessage refuses a change to an existing pool's name.
const PoolNameFixedMessage = "a pool's name is fixed when it is created: to use another name, create a new pool"

type PoolSessionState struct {
	CPUPercent        float64
	MemoryUsedBytes   uint64
	MemoryLimitBytes  uint64
	MethodRPS         float64
	HTTPRPS           float64
	TCPRPS            float64
	ActiveMethodCalls int64
	Reported          bool // the agent has reported its state, its health with it
}

var (
	poolService         *PoolService
	poolSessionProvider func(spaceID string) *PoolSessionState
)

func SetPoolSessionProvider(provider func(spaceID string) *PoolSessionState) {
	poolSessionProvider = provider
}

func getPoolSession(spaceID string) *PoolSessionState {
	if poolSessionProvider == nil {
		return nil
	}
	return poolSessionProvider(spaceID)
}

// HasAgent reports whether a space's agent is connected to this server.
func HasAgent(spaceID string) bool {
	return getPoolSession(spaceID) != nil
}

func GetPoolService() *PoolService {
	if poolService == nil {
		poolService = &PoolService{
			pendingDeletions: make(map[string]time.Time),
			drained:          make(map[string]bool),
			leases:           make(map[string]*leaseView),
			rrCounters:       make(map[string]int),
		}
	}
	return poolService
}

// ---------------------------------------------------------------------------
// Resolve / List / Info
// ---------------------------------------------------------------------------

func (s *PoolService) Resolve(idOrName string) (*model.PoolDefinition, error) {
	db := database.GetInstance()
	if validate.UUID(idOrName) {
		return db.GetPoolDefinition(idOrName)
	}
	return nil, fmt.Errorf("pool not found")
}

func (s *PoolService) ResolveForUser(idOrName string, user *model.User) (*model.PoolDefinition, error) {
	db := database.GetInstance()
	if validate.UUID(idOrName) {
		pool, err := db.GetPoolDefinition(idOrName)
		if err != nil || pool == nil {
			return nil, fmt.Errorf("pool not found")
		}
		if user == nil || pool.CreatedUserId != user.Id {
			return nil, fmt.Errorf("pool not found")
		}
		return pool, nil
	}
	if user == nil {
		return nil, fmt.Errorf("pool not found")
	}
	return db.GetPoolDefinitionByName(user.Id, idOrName)
}

func (s *PoolService) List(user *model.User) ([]apiclient.PoolInfo, error) {
	if user == nil {
		return []apiclient.PoolInfo{}, nil
	}
	db := database.GetInstance()
	// Scoped to the user's pools — the query already excludes deleted pools
	// and pools owned by others.
	pools, err := db.GetPoolDefinitionsByUser(user.Id)
	if err != nil {
		return nil, err
	}
	result := []apiclient.PoolInfo{}
	for _, pool := range pools {
		info, err := s.Info(pool, user)
		if err == nil {
			result = append(result, info)
		}
	}
	return result, nil
}

func (s *PoolService) Info(pool *model.PoolDefinition, user *model.User) (apiclient.PoolInfo, error) {
	// Defensive ownership guard: callers resolve pools user-scoped, but keep
	// this so the public method can't leak another user's pool.
	if pool == nil || pool.IsDeleted || user == nil || pool.CreatedUserId != user.Id {
		return apiclient.PoolInfo{}, fmt.Errorf("pool not found")
	}

	db := database.GetInstance()
	spaces, err := db.GetSpaces()
	if err != nil {
		return apiclient.PoolInfo{}, err
	}

	info := apiclient.PoolInfo{
		Id:                 pool.Id,
		Name:               pool.Name,
		TemplateId:         pool.TemplateId,
		StartupScriptId:    pool.StartupScriptId,
		DesiredCount:       pool.DesiredCount,
		Active:             pool.Active,
		LeaseMaxTime:       pool.LeaseMaxTime,
		LeaseMaxExtensions: pool.LeaseMaxExtensions,
		CustomFields:       make([]apiclient.CustomFieldValue, 0, len(pool.CustomFields)),
		Members:            []apiclient.PoolMemberInfo{},
	}
	for _, field := range pool.CustomFields {
		info.CustomFields = append(info.CustomFields, apiclient.CustomFieldValue{Name: field.Name, Value: field.Value})
	}

	var cpuTotal, memTotal float64
	var resourceCount int
	for _, space := range spaces {
		if space.PoolId != pool.Id || space.IsDeleted {
			continue
		}
		member := s.memberInfo(space)
		info.Members = append(info.Members, member)
		if member.State == "alive" {
			info.AliveMembers++
			info.Utilization.MethodRPS += member.MethodRPS
			info.Utilization.HTTPRPS += member.HTTPRPS
			info.Utilization.TCPRPS += member.TCPRPS
			info.Utilization.MethodInflight += member.MethodInflight
			cpuTotal += member.CPUPercent
			memTotal += member.MemoryPercent
			resourceCount++
		}
	}
	info.Utilization.CombinedRPS = info.Utilization.MethodRPS + info.Utilization.HTTPRPS + info.Utilization.TCPRPS
	if resourceCount > 0 {
		info.Utilization.AvgCPUPercent = cpuTotal / float64(resourceCount)
		info.Utilization.AvgMemoryPercent = memTotal / float64(resourceCount)
	}
	return info, nil
}

func (s *PoolService) memberInfo(space *model.Space) apiclient.PoolMemberInfo {
	member := apiclient.PoolMemberInfo{
		Id:          space.Id,
		Name:        space.Name,
		State:       "dead",
		Healthy:     true,
		IsPending:   space.IsPending,
		StartFailed: space.StartFailed,
		IsDeleting:  space.IsDeleting,
		IsDeployed:  space.IsDeployed,
	}
	if space.LeaseId != "" {
		member.LeaseState = "draining"
		if space.LeaseActive() {
			member.LeaseState = "active"
		}
		member.LeaseExpiresAt = space.LeaseExpiresAt
		if holder, err := database.GetInstance().GetUser(space.LeaseUserId); err == nil && holder != nil {
			member.LeaseHolder = holder.Username
		}
	}
	session := getPoolSession(space.Id)
	if session != nil {
		member.MethodRPS = session.MethodRPS
		member.HTTPRPS = session.HTTPRPS
		member.TCPRPS = session.TCPRPS
		member.CombinedRPS = member.MethodRPS + member.HTTPRPS + member.TCPRPS
		member.MethodInflight = methods.DefaultRegistry().InFlightForSpace(space.Id)
		member.CPUPercent = session.CPUPercent
		if session.MemoryLimitBytes > 0 {
			member.MemoryPercent = float64(session.MemoryUsedBytes) / float64(session.MemoryLimitBytes) * 100
		}
	}
	if h := health.Get(space.Id); h != nil {
		member.Healthy = h.Healthy
	}
	if session != nil && member.Healthy {
		member.State = "alive"
	} else if space.IsPending {
		member.State = "starting"
	} else if space.IsDeleting || space.IsDeleted {
		member.State = "stopping"
	}
	return member
}

// ---------------------------------------------------------------------------
// CRUD
// ---------------------------------------------------------------------------

func (s *PoolService) validate(pool *model.PoolDefinition) error {
	if pool == nil {
		return fmt.Errorf("pool is required")
	}
	if !validate.Name(pool.Name) {
		return fmt.Errorf("invalid pool name")
	}
	if pool.DesiredCount < 1 {
		return fmt.Errorf("desired_count must be at least 1")
	}
	db := database.GetInstance()
	template, err := db.GetTemplate(pool.TemplateId)
	if err != nil || template == nil || template.IsDeleted || !template.Active {
		return fmt.Errorf("template not found")
	}
	// Bridged KVM spaces need an IP address chosen at creation, which pools
	// can't provide; NAT KVM templates work (no addresses to assign).
	if template.IsKvmBridged() {
		return fmt.Errorf("bridged KVM templates cannot back pools — their spaces need an IP address chosen at creation; use a NAT mode KVM template instead")
	}
	if pool.StartupScriptId != "" {
		if _, err := db.GetScript(pool.StartupScriptId); err != nil {
			return fmt.Errorf("startup script not found")
		}
	}
	if pool.LeaseMaxTime < -1 {
		return fmt.Errorf("lease_max_time must be -1 (no timeout), 0 (disabled) or a positive number of seconds")
	}
	if pool.LeaseMaxExtensions < -1 {
		return fmt.Errorf("lease_max_extensions must be -1 (unlimited), 0 (forbidden) or a positive count")
	}
	if pool.LeaseMaxExtensions != 0 && pool.LeaseMaxTime == 0 {
		return fmt.Errorf("lease_max_extensions requires leases to be enabled (lease_max_time)")
	}
	return CustomFieldsTooLarge(pool.CustomFields)
}

func (s *PoolService) Create(pool *model.PoolDefinition, user *model.User) error {
	if err := s.validate(pool); err != nil {
		return err
	}
	if !CanUserUseScriptId(user, pool.StartupScriptId) {
		return ErrStartupScriptDenied
	}
	db := database.GetInstance()
	if _, err := db.GetPoolDefinitionByName(user.Id, pool.Name); err == nil {
		return fmt.Errorf("pool name already exists")
	}
	if _, err := db.GetSpaceByName(user.Id, pool.Name); err == nil {
		return fmt.Errorf("pool name conflicts with an existing space")
	}

	// Stamp the owning zone. Only this zone's leader manages the pool's spaces.
	pool.Zone = config.GetServerConfig().Zone

	requested := pool.DesiredCount
	if requested < 1 {
		requested = 1
	}
	pool.DesiredCount = 0

	if err := db.SavePoolDefinition(pool, nil); err != nil {
		return err
	}
	if transport := GetTransport(); transport != nil {
		transport.GossipPoolDefinition(pool)
	}

	// Members are saved now so quota and naming errors reach the caller;
	// their containers deploy in the background.
	var toStart []*model.Space
	var createErr error
	for i := 0; i < requested; i++ {
		var space *model.Space
		space, createErr = s.newPoolSpace(pool, user)
		if createErr != nil {
			break
		}
		toStart = append(toStart, space)
	}
	created := len(toStart)

	pool.DesiredCount = created
	pool.UpdatedUserId = user.Id
	pool.UpdatedAt = hlc.Now()
	if err := db.SavePoolDefinition(pool, nil); err != nil {
		return err
	}
	if transport := GetTransport(); transport != nil {
		transport.GossipPoolDefinition(pool)
	}

	if pool.Active {
		s.startInBackground(pool, toStart)
	}

	if created < requested {
		if created == 0 {
			pool.IsDeleted = true
			pool.Name = pool.Id
			_ = db.SavePoolDefinition(pool, []string{"IsDeleted", "Name", "UpdatedAt"})
			if transport := GetTransport(); transport != nil {
				transport.GossipPoolDefinition(pool)
			}
			return fmt.Errorf("no spaces could be created: %w", createErr)
		}
		return fmt.Errorf("only %d of %d spaces were created: %w", created, requested, createErr)
	}

	return nil
}

func (s *PoolService) savePool(pool *model.PoolDefinition) error {
	if err := database.GetInstance().SavePoolDefinition(pool, nil); err != nil {
		return err
	}
	if transport := GetTransport(); transport != nil {
		transport.GossipPoolDefinition(pool)
	}
	return nil
}

// SaveCustomFields persists the custom field values given to pool members.
// Running members keep their current values until they next start; new
// members get them on creation.
func (s *PoolService) SaveCustomFields(pool *model.PoolDefinition, fields []model.SpaceCustomField, user *model.User) error {
	if err := CustomFieldsTooLarge(fields); err != nil {
		return err
	}
	pool.CustomFields = fields
	pool.UpdatedUserId = user.Id
	pool.UpdatedAt = hlc.Now()
	return s.savePool(pool)
}

// memberCustomFields returns the custom field values a member of the pool
// carries: the pool's values plus template defaults for fields it leaves out.
func memberCustomFields(pool *model.PoolDefinition, template *model.Template) []model.SpaceCustomField {
	fields := make([]model.SpaceCustomField, len(pool.CustomFields))
	copy(fields, pool.CustomFields)
	return model.ApplyCustomFieldDefaults(template, fields)
}

// syncMemberCustomFields brings a member's custom fields in line with the
// pool's before it starts.
func (s *PoolService) syncMemberCustomFields(pool *model.PoolDefinition, template *model.Template, space *model.Space) {
	fields := memberCustomFields(pool, template)
	if slices.Equal(fields, space.CustomFields) {
		return
	}
	space.CustomFields = fields
	space.UpdatedAt = hlc.Now()
	if err := database.GetInstance().SaveSpace(space, []string{"CustomFields", "UpdatedAt"}); err != nil {
		return
	}
	if transport := GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)
}

// ---------------------------------------------------------------------------
// Exclusive member leases
// ---------------------------------------------------------------------------

// SaveLeaseConfig validates and persists a change to the pool's lease
// options without touching membership.
func (s *PoolService) SaveLeaseConfig(pool *model.PoolDefinition) error {
	if err := s.validate(pool); err != nil {
		return err
	}
	return s.savePool(pool)
}

// InitLeases populates the in-memory lease view from the database. Called
// once at server start so routing exclusion survives restarts; afterwards
// the view is maintained by lease operations, their gossip, and space
// merges (SyncSpaceLease).
func (s *PoolService) InitLeases() {
	spaces, err := database.GetInstance().GetSpaces()
	if err != nil {
		return
	}
	for _, space := range spaces {
		if space.LeaseId != "" {
			s.SyncSpaceLease(space)
		}
	}
}

// SyncSpaceLease updates the in-memory lease view from a space record.
// Called at startup, on lease operations, and when a gossiped space merge
// changes a member's lease fields — that keeps servers that joined late or
// missed a lease gossip push converged with the durable truth.
func (s *PoolService) SyncSpaceLease(space *model.Space) {
	if space == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if space.LeaseId == "" {
		delete(s.leases, space.Id)
		return
	}
	var expiresAt int64
	if space.LeaseExpiresAt != nil {
		expiresAt = space.LeaseExpiresAt.Unix()
	}
	s.leases[space.Id] = &leaseView{userId: space.LeaseUserId, expiresAt: expiresAt}
}

// IsLeased reports whether the space is currently held by an exclusive
// lease — including one past its expiry that is still draining in-flight
// work: the member only returns to shared routing once the sweep reclaims
// the lease. Wired into the methods registry (SetLeaseChecker) so leased
// pool members are excluded from shared method routing.
func (s *PoolService) IsLeased(spaceID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.leases[spaceID] != nil
}

// MarkLeased sets the local lease view without gossiping. Called by the
// cluster handler on peer nodes receiving a lease gossip push.
func (s *PoolService) MarkLeased(spaceID, userId string, expiresAtUnix int64) {
	s.mu.Lock()
	s.leases[spaceID] = &leaseView{userId: userId, expiresAt: expiresAtUnix}
	s.mu.Unlock()
}

// MarkLeaseCleared removes the local lease view without gossiping. Called
// by the cluster handler when the leader reclaims an ended lease.
func (s *PoolService) MarkLeaseCleared(spaceID string) {
	s.mu.Lock()
	delete(s.leases, spaceID)
	s.mu.Unlock()
}

// resolveLeaseDuration turns a requested duration into the effective one,
// honouring the pool's configured maximum. requested: 0 = use the pool
// default, -1 = never-expiring (unlimited pools only), >0 = a concrete
// duration bounded by the pool maximum. Returns never=true for an
// unexpiring lease.
func resolveLeaseDuration(poolMax, requested int) (seconds int, never bool, err error) {
	if requested < -1 {
		return 0, false, ErrLeaseDuration
	}
	if requested == -1 {
		if poolMax != -1 {
			return 0, false, ErrLeaseDuration
		}
		return 0, true, nil
	}
	if requested == 0 {
		if poolMax == -1 {
			return 0, true, nil
		}
		return poolMax, false, nil
	}
	if poolMax > 0 && requested > poolMax {
		return 0, false, ErrLeaseDuration
	}
	return requested, false, nil
}

// Acquire grants the caller an exclusive lease on one free member of the
// pool. durationSeconds follows resolveLeaseDuration; waitSeconds
// optionally long-polls (bounded by PoolLeaseMaxWait) for a member to free
// up before returning ErrPoolExhausted.
func (s *PoolService) Acquire(ctx context.Context, pool *model.PoolDefinition, user *model.User, durationSeconds, waitSeconds int) (*apiclient.LeaseInfo, error) {
	if pool.LeaseMaxTime == 0 {
		return nil, ErrPoolLeasesDisabled
	}
	if !pool.Active {
		return nil, ErrPoolNotActive
	}
	if _, _, err := resolveLeaseDuration(pool.LeaseMaxTime, durationSeconds); err != nil {
		return nil, err
	}
	if waitSeconds < 0 {
		waitSeconds = 0
	}
	if waitSeconds > int(PoolLeaseMaxWait.Seconds()) {
		waitSeconds = int(PoolLeaseMaxWait.Seconds())
	}

	deadline := time.Now().Add(time.Duration(waitSeconds) * time.Second)
	for {
		info, err := s.tryAcquire(pool, user, durationSeconds)
		if err == nil {
			return info, nil
		}
		if !errors.Is(err, ErrPoolExhausted) {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, ErrPoolExhausted
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// tryAcquire is one Acquire attempt: pick a free healthy member
// (round-robin, sharing the routing cursor), take the space's mutation
// lock, re-validate under the lock, then persist and gossip the lease.
func (s *PoolService) tryAcquire(pool *model.PoolDefinition, user *model.User, durationSeconds int) (*apiclient.LeaseInfo, error) {
	db := database.GetInstance()
	spaces, err := db.GetSpaces()
	if err != nil {
		return nil, err
	}

	var candidates []*model.Space
	for _, sp := range poolMembers(pool, spaces) {
		if sp.IsDeleting || sp.IsDeleted || sp.LeaseId != "" {
			continue
		}
		if !sp.IsDeployed || sp.IsPending {
			continue
		}
		if h := health.Get(sp.Id); h != nil && !h.Healthy {
			continue
		}
		candidates = append(candidates, sp)
	}
	if len(candidates) == 0 {
		return nil, ErrPoolExhausted
	}

	// Rotate the candidate order round-robin so repeated acquires spread
	// over the free members like routing does.
	s.mu.Lock()
	idx := s.rrCounters[pool.Id] % len(candidates)
	s.rrCounters[pool.Id] = (idx + 1) % len(candidates)
	s.mu.Unlock()
	ordered := append(candidates[idx:], candidates[:idx]...)

	for _, sp := range ordered {
		transport := GetTransport()
		token := ""
		if transport != nil {
			if token, err = transport.LockResource(sp.Id); LocksUnavailable(err) {
				return nil, leaseLockRefusal(err) // nor is another member's lock to be had
			} else if err != nil {
				continue // contended; try the next member
			}
		}

		// Re-fetch under the lock and re-validate: a concurrent acquire or
		// a sweep decision may have claimed the member meanwhile.
		fresh, err := db.GetSpace(sp.Id)
		if err != nil || fresh == nil || fresh.IsDeleted || fresh.IsDeleting || fresh.LeaseId != "" {
			if transport != nil {
				transport.UnlockResource(sp.Id, token)
			}
			continue
		}

		seconds, never, err := resolveLeaseDuration(pool.LeaseMaxTime, durationSeconds)
		if err != nil {
			if transport != nil {
				transport.UnlockResource(sp.Id, token)
			}
			return nil, err
		}

		now := time.Now().UTC()
		leaseId, err := uuid.NewV7()
		if err != nil {
			if transport != nil {
				transport.UnlockResource(sp.Id, token)
			}
			return nil, err
		}
		fresh.LeaseId = leaseId.String()
		fresh.LeaseUserId = user.Id
		fresh.LeaseExtensions = 0
		if never {
			fresh.LeaseExpiresAt = nil
		} else {
			expiresAt := now.Add(time.Duration(seconds) * time.Second)
			fresh.LeaseExpiresAt = &expiresAt
		}
		fresh.UpdatedAt = hlc.Now()
		fields := []string{"LeaseId", "LeaseUserId", "LeaseExpiresAt", "LeaseExtensions", "UpdatedAt"}
		if err := db.SaveSpace(fresh, fields); err != nil {
			if transport != nil {
				transport.UnlockResource(sp.Id, token)
			}
			return nil, err
		}

		s.SyncSpaceLease(fresh)
		if transport != nil {
			transport.GossipSpace(fresh)
			transport.GossipPoolLease(fresh.Id, fresh.LeaseUserId, leaseExpiryUnix(fresh))
		}
		sse.PublishSpaceChanged(fresh.Id, fresh.UserId)

		if transport != nil {
			transport.UnlockResource(sp.Id, token)
		}
		return s.leaseInfo(pool, fresh)
	}
	return nil, ErrPoolExhausted
}

// leaseLockRefusal words why a member could not be locked for a lease.
func leaseLockRefusal(err error) error {
	return LockRefusal(err, "lease pool members", "member is busy with another operation, retry shortly")
}

// leaseTarget resolves a held lease by its member space — id or
// owner-scoped name — and returns the space plus its pool. The space is the
// lease's identity: a member holds at most one lease, and callers work with
// the space they acquired (its name is what they ssh to), never a lease id.
func (s *PoolService) leaseTarget(user *model.User, spaceIdOrName string) (*model.Space, *model.PoolDefinition, error) {
	db := database.GetInstance()
	var space *model.Space
	var err error
	if validate.UUID(spaceIdOrName) {
		space, err = db.GetSpace(spaceIdOrName)
	} else {
		space, err = db.GetSpaceByName(user.Id, spaceIdOrName)
	}
	if err != nil || space == nil || space.IsDeleted {
		return nil, nil, ErrLeaseNotFound
	}
	if space.PoolId == "" {
		return nil, nil, fmt.Errorf("space %q is not a pool member", spaceIdOrName)
	}
	if space.LeaseId == "" {
		return nil, nil, fmt.Errorf("no lease held on %q", spaceIdOrName)
	}
	pool, err := db.GetPoolDefinition(space.PoolId)
	if err != nil || pool == nil || pool.IsDeleted {
		return nil, nil, fmt.Errorf("pool not found")
	}
	return space, pool, nil
}

// Extend renews the lease held on a member space: the new deadline is
// now + duration (or never, on unlimited pools), bounded by the pool's
// extension-count cap. Allowed until the lease has been reclaimed —
// including while an expired lease is still draining in-flight work, which
// rescues a lease that ran out by accident.
func (s *PoolService) Extend(user *model.User, spaceIdOrName string, durationSeconds int) (*apiclient.LeaseInfo, error) {
	space, pool, err := s.leaseTarget(user, spaceIdOrName)
	if err != nil {
		return nil, err
	}
	if pool.LeaseMaxTime == 0 {
		// Leasing was disabled after this lease was granted: the lease
		// ends naturally (expiry or release), but it can't be renewed.
		return nil, ErrPoolLeasesDisabled
	}
	if pool.LeaseMaxExtensions == 0 {
		return nil, ErrLeaseExtendLimit
	}
	if pool.LeaseMaxExtensions > 0 && space.LeaseExtensions >= pool.LeaseMaxExtensions {
		return nil, ErrLeaseExtendLimit
	}
	seconds, never, err := resolveLeaseDuration(pool.LeaseMaxTime, durationSeconds)
	if err != nil {
		return nil, err
	}

	db := database.GetInstance()
	transport := GetTransport()
	token := ""
	if transport != nil {
		if token, err = transport.LockResource(space.Id); err != nil {
			return nil, leaseLockRefusal(err)
		}
		defer transport.UnlockResource(space.Id, token)
	}

	// Re-fetch under the lock and re-validate: the lease may have been
	// reclaimed, extended past its cap, or (in a cluster) moved on since
	// the pre-lock lookup loaded its copy.
	fresh, err := db.GetSpace(space.Id)
	if err != nil || fresh == nil || fresh.LeaseId == "" {
		return nil, ErrLeaseNotFound
	}
	if fresh.LeaseUserId != user.Id {
		return nil, ErrLeaseNotHolder
	}
	if pool.LeaseMaxExtensions > 0 && fresh.LeaseExtensions >= pool.LeaseMaxExtensions {
		return nil, ErrLeaseExtendLimit
	}

	now := time.Now().UTC()
	if never {
		fresh.LeaseExpiresAt = nil
	} else {
		expiresAt := now.Add(time.Duration(seconds) * time.Second)
		fresh.LeaseExpiresAt = &expiresAt
	}
	fresh.LeaseExtensions++
	fresh.UpdatedAt = hlc.Now()
	fields := []string{"LeaseExpiresAt", "LeaseExtensions", "UpdatedAt"}
	if err := db.SaveSpace(fresh, fields); err != nil {
		return nil, err
	}

	s.SyncSpaceLease(fresh)
	if transport != nil {
		transport.GossipSpace(fresh)
		transport.GossipPoolLease(fresh.Id, fresh.LeaseUserId, leaseExpiryUnix(fresh))
	}
	sse.PublishSpaceChanged(fresh.Id, fresh.UserId)
	return s.leaseInfo(pool, fresh)
}

// Release ends the lease held on a member space early. The member does not
// re-enter shared routing immediately: it stays excluded until in-flight
// method work has drained, then the sweep reclaims it (normally one sweep).
func (s *PoolService) Release(user *model.User, spaceIdOrName string) (*apiclient.LeaseInfo, error) {
	space, pool, err := s.leaseTarget(user, spaceIdOrName)
	if err != nil {
		return nil, err
	}
	if space.LeaseUserId != user.Id {
		return nil, ErrLeaseNotHolder
	}

	db := database.GetInstance()
	transport := GetTransport()
	token := ""
	if transport != nil {
		if token, err = transport.LockResource(space.Id); err != nil {
			return nil, leaseLockRefusal(err)
		}
		defer transport.UnlockResource(space.Id, token)
	}

	fresh, err := db.GetSpace(space.Id)
	if err != nil || fresh == nil || fresh.LeaseId == "" {
		return nil, ErrLeaseNotFound
	}
	if fresh.LeaseUserId != user.Id {
		return nil, ErrLeaseNotHolder
	}

	now := time.Now().UTC()
	fresh.LeaseExpiresAt = &now
	fresh.UpdatedAt = hlc.Now()
	if err := db.SaveSpace(fresh, []string{"LeaseExpiresAt", "UpdatedAt"}); err != nil {
		return nil, err
	}

	s.SyncSpaceLease(fresh)
	if transport != nil {
		transport.GossipSpace(fresh)
		transport.GossipPoolLease(fresh.Id, fresh.LeaseUserId, leaseExpiryUnix(fresh))
	}
	sse.PublishSpaceChanged(fresh.Id, fresh.UserId)
	return s.leaseInfo(pool, fresh)
}

// ReleaseAndDestroy ends the lease held on a member space by destroying it:
// the space goes through the normal drain → two-phase delete, and a fresh
// replacement member is created (and started) immediately so the next
// acquire gets a clean space without waiting for the sweep. The returned
// LeaseInfo carries state "destroying" describing the ended lease.
func (s *PoolService) ReleaseAndDestroy(user *model.User, spaceIdOrName string) (*apiclient.LeaseInfo, error) {
	space, pool, err := s.leaseTarget(user, spaceIdOrName)
	if err != nil {
		return nil, err
	}
	if pool.LeaseMaxTime == 0 {
		return nil, ErrPoolLeasesDisabled
	}
	if space.LeaseUserId != user.Id {
		return nil, ErrLeaseNotHolder
	}

	db := database.GetInstance()
	transport := GetTransport()
	token := ""
	if transport != nil {
		if token, err = transport.LockResource(space.Id); err != nil {
			return nil, leaseLockRefusal(err)
		}
		defer transport.UnlockResource(space.Id, token)
	}

	fresh, err := db.GetSpace(space.Id)
	if err != nil || fresh == nil || fresh.LeaseId == "" {
		return nil, ErrLeaseNotFound
	}
	if fresh.LeaseUserId != user.Id {
		return nil, ErrLeaseNotHolder
	}

	// Snapshot the lease description before the fields are cleared.
	info, err := s.leaseInfo(pool, fresh)
	if err != nil {
		return nil, err
	}
	info.State = "destroying"

	// End the lease and mark the member for deletion in one write; the
	// drain inside stops new routing while the container teardown runs.
	fresh.LeaseClear()
	fresh.IsDeleting = true
	fresh.UpdatedAt = hlc.Now()
	fields := []string{"LeaseId", "LeaseUserId", "LeaseExpiresAt", "LeaseExtensions", "IsDeleting", "UpdatedAt"}
	if err := db.SaveSpace(fresh, fields); err != nil {
		return nil, err
	}

	s.MarkLeaseCleared(fresh.Id)
	if transport != nil {
		transport.GossipSpace(fresh)
		transport.GossipPoolLeaseClear(fresh.Id)
	}
	sse.PublishSpaceChanged(fresh.Id, fresh.UserId)

	s.drain(fresh.Id)
	GetContainerService().DeleteSpace(fresh)

	// Replace the member now rather than leaving it to the next sweep, so a
	// follow-up acquire with a short wait finds a fresh space quickly.
	owner, err := db.GetUser(pool.CreatedUserId)
	if pool.Active && err == nil && owner != nil {
		if replacement, createErr := s.newPoolSpace(pool, owner); createErr != nil {
			// The sweep retries creation; report it but don't fail the
			// release, which already succeeded.
			log.Warn("lease destroy: replacement member creation deferred to sweep", "pool", pool.Name, "error", createErr.Error())
		} else {
			s.startInBackground(pool, []*model.Space{replacement})
		}
	}

	return info, nil
}

// ListLeases returns the pool's held leases — active plus draining.
func (s *PoolService) ListLeases(pool *model.PoolDefinition, user *model.User) ([]apiclient.LeaseInfo, error) {
	db := database.GetInstance()
	spaces, err := db.GetSpaces()
	if err != nil {
		return nil, err
	}
	leases := []apiclient.LeaseInfo{}
	for _, sp := range poolMembers(pool, spaces) {
		if sp.LeaseId == "" {
			continue
		}
		holder, err := db.GetUser(sp.LeaseUserId)
		if err != nil {
			holder = nil
		}
		leases = append(leases, s.leaseInfoFor(pool, sp, holder))
	}
	return leases, nil
}

func leaseExpiryUnix(space *model.Space) int64 {
	if space.LeaseExpiresAt == nil {
		return 0 // never expires
	}
	return space.LeaseExpiresAt.Unix()
}

func (s *PoolService) leaseInfo(pool *model.PoolDefinition, space *model.Space) (*apiclient.LeaseInfo, error) {
	holder, err := database.GetInstance().GetUser(space.LeaseUserId)
	if err != nil {
		holder = nil
	}
	info := s.leaseInfoFor(pool, space, holder)
	return &info, nil
}

func (s *PoolService) leaseInfoFor(pool *model.PoolDefinition, space *model.Space, holder *model.User) apiclient.LeaseInfo {
	state := "active"
	if space.LeasePastExpiry() {
		state = "draining"
	}
	username := ""
	if holder != nil {
		username = holder.Username
	}
	return apiclient.LeaseInfo{
		PoolName:       pool.Name,
		SpaceId:        space.Id,
		SpaceName:      space.Name,
		Username:       username,
		ExpiresAt:      space.LeaseExpiresAt,
		ExtensionsUsed: space.LeaseExtensions,
		MaxExtensions:  pool.LeaseMaxExtensions,
		State:          state,
	}
}

// spaceBusy reports whether the space still has method work in flight —
// either calls forwarded through this server's registry or, authoritatively,
// calls executing in the space's agent regardless of which server forwarded
// them. Agents that predate this reporting show zero.
func (s *PoolService) spaceBusy(spaceID string) bool {
	if methods.DefaultRegistry().InFlightForSpace(spaceID) > 0 {
		return true
	}
	if session := getPoolSession(spaceID); session != nil && session.ActiveMethodCalls > 0 {
		return true
	}
	return false
}

// reclaimLease clears a lease from the space record and the routing view,
// returning the member to the shared pool. Leader-sweep only. Takes the same
// distributed mutation lock as acquire/extend/release and re-validates on a
// fresh read under it — otherwise a concurrent extend on another server (or
// an API goroutine here) could land between the sweep's load and its write,
// and the reclaim would clobber the renewed lease with stale cleared fields.
//
// The error is that of the lock, with which the lease is left for the next
// sweep.
func (s *PoolService) reclaimLease(space *model.Space) error {
	transport := GetTransport()
	token := ""
	if transport != nil {
		var err error
		if token, err = transport.LockResource(space.Id); err != nil {
			return err // contended (an acquire/extend/release holds it), or the zone gives no locks
		}
		defer transport.UnlockResource(space.Id, token)
	}

	fresh, err := database.GetInstance().GetSpace(space.Id)
	if err != nil || fresh == nil {
		return nil // retry next sweep
	}
	if fresh.LeaseId == "" {
		// Already reclaimed elsewhere — just converge the local routing view.
		s.MarkLeaseCleared(space.Id)
		return nil
	}
	if !fresh.LeasePastExpiry() || s.spaceBusy(fresh.Id) {
		return nil // extended since the sweep loaded its copy, or still draining
	}

	// The member goes back to the shared pool: the restrictions the lease
	// holder's work put on it go too, so the next holder starts unrestricted.
	fresh.LeaseClear()
	hadRestrictions := fresh.Restrictions.Active
	fresh.Restrictions = model.SpaceRestrictions{}
	fresh.UpdatedAt = hlc.Now()
	fields := []string{"LeaseId", "LeaseUserId", "LeaseExpiresAt", "LeaseExtensions", "Restrictions", "UpdatedAt"}
	if err := database.GetInstance().SaveSpace(fresh, fields); err != nil {
		return nil
	}
	if hadRestrictions && PushRestrictionsHook != nil {
		PushRestrictionsHook(fresh)
	}
	s.MarkLeaseCleared(fresh.Id)
	if transport != nil {
		transport.GossipSpace(fresh)
		transport.GossipPoolLeaseClear(fresh.Id)
	}
	sse.PublishSpaceChanged(fresh.Id, fresh.UserId)
	return nil
}

// PushRestrictionsHook tells a space's agent its restrictions changed; the
// agent server installs it (it imports this package, not the other way).
var PushRestrictionsHook func(space *model.Space)

// reconcileLeases reclaims ended leases: past expiry (or released early),
// a member returns to the shared pool as soon as in-flight method work has
// drained. Never-expiring leases are only ended by Release, which sets an
// expiry and funnels into this same path.
func (s *PoolService) reconcileLeases(members []*model.Space) {
	for _, space := range members {
		if !space.LeasePastExpiry() {
			continue
		}
		if s.spaceBusy(space.Id) {
			continue
		}
		if LocksUnavailable(s.reclaimLease(space)) {
			return // nor are the others' locks to be had
		}
	}
}

// ---------------------------------------------------------------------------
// Lifecycle operations
// ---------------------------------------------------------------------------

func (s *PoolService) Start(pool *model.PoolDefinition, user *model.User) error {
	pool.Active = true
	pool.UpdatedUserId = user.Id
	pool.UpdatedAt = hlc.Now()
	if err := s.savePool(pool); err != nil {
		return err
	}
	db := database.GetInstance()
	spaces, err := db.GetSpaces()
	if err != nil {
		return err
	}
	members := poolMembers(pool, spaces)

	// Delete excess members beyond DesiredCount (they're stopped since pool was stopped)
	if len(members) > pool.DesiredCount {
		for _, sp := range members[pool.DesiredCount:] {
			_ = s.deletePoolSpace(sp)
		}
	}

	// Undrain and start only the keepers
	keepCount := min(len(members), pool.DesiredCount)
	for _, sp := range members[:keepCount] {
		s.undrain(sp.Id)
		s.clearPending(sp.Id)
	}
	var toStart []*model.Space
	for _, sp := range members[:keepCount] {
		if !sp.IsDeleting && !sp.IsDeployed && !sp.IsPending {
			toStart = append(toStart, sp)
		}
	}

	// Create new spaces if still under DesiredCount
	for keepCount < pool.DesiredCount {
		space, err := s.newPoolSpace(pool, user)
		if err != nil {
			break
		}
		toStart = append(toStart, space)
		keepCount++
	}

	// Deploying containers can take a while (image pulls); don't hold the
	// caller while the members boot.
	s.startInBackground(pool, toStart)
	return nil
}

// StartShortfall says how many of a pool's spaces can't start for now, and why, if
// it is to run the desired number, or "" if all can. It is an estimate for whoever
// asks for them, made before they start in the background.
func (s *PoolService) StartShortfall(pool *model.PoolDefinition, desired int) string {
	db := database.GetInstance()
	owner, err := db.GetUser(pool.CreatedUserId)
	if err != nil {
		return ""
	}
	template, err := db.GetTemplate(pool.TemplateId)
	if err != nil {
		return ""
	}
	spaces, err := db.GetSpaces()
	if err != nil {
		return ""
	}
	members := poolMembers(pool, spaces)
	missing := desired // to be started, some of which are to be created first
	for _, sp := range members {
		if startsAgain(sp) {
			missing--
		}
	}
	create := desired - len(members)

	refused, reason := 0, ""
	refuse := func(n int, why string) {
		if n > refused {
			refused, reason = n, why
		}
	}
	// fits refuses those of n that a quota has no room for
	fits := func(n int, quota, used, each uint32, why string) {
		if quota > 0 && each > 0 {
			refuse(n-int((quota-min(used, quota))/each), why)
		}
	}
	if err := CheckStartOwner(owner.Id); err != nil {
		refuse(missing, err.Error())
	}
	if err := CheckStartRestrictions(nil, template, owner); err != nil {
		refuse(missing, err.Error())
	}
	if !template.AllowedBySchedule() {
		refuse(missing, "outside of schedule")
	}
	if !config.GetServerConfig().LeafNode {
		usage, err := database.GetUserUsage(owner.Id, "")
		if err != nil {
			return ""
		}
		quota, err := database.GetUserQuota(owner)
		if err != nil {
			return ""
		}
		fits(missing, quota.ComputeUnits, usage.ComputeUnits, template.ComputeUnits, "compute unit quota exceeded")
		fits(create, quota.MaxSpaces, uint32(usage.NumberSpaces), 1, "space quota exceeded")
		fits(create, quota.StorageUnits, usage.StorageUnits, template.StorageUnits, "storage unit quota exceeded")
	}
	if refused == 0 {
		return ""
	}
	return fmt.Sprintf("%d of the pool's %d spaces can't start for now: %s", refused, desired, reason)
}

func (s *PoolService) Stop(pool *model.PoolDefinition, user *model.User) error {
	// A stop drains and stops every member, which would yank it from under
	// the lease holder; require leases to be ended first.
	db := database.GetInstance()
	spaces, err := db.GetSpaces()
	if err != nil {
		return err
	}
	for _, space := range poolMembers(pool, spaces) {
		if space.LeaseActive() {
			return fmt.Errorf("pool has active leases — release them before stopping the pool")
		}
	}

	pool.Active = false
	pool.UpdatedUserId = user.Id
	pool.UpdatedAt = hlc.Now()
	if err := s.savePool(pool); err != nil {
		return err
	}
	for _, space := range poolMembers(pool, spaces) {
		if space.IsDeleting {
			continue
		}
		if space.IsDeployed || space.IsPending {
			s.drain(space.Id)
			_ = GetContainerService().StopSpace(space)
		}
	}
	return nil
}

func (s *PoolService) SetSize(pool *model.PoolDefinition, desiredCount int, user *model.User) error {
	if desiredCount < 1 {
		return fmt.Errorf("desired_count must be at least 1")
	}
	pool.DesiredCount = desiredCount
	pool.UpdatedUserId = user.Id
	pool.UpdatedAt = hlc.Now()
	return s.savePool(pool)
}

func (s *PoolService) Delete(pool *model.PoolDefinition, user *model.User) error {
	if pool.Active {
		return fmt.Errorf("stop the pool before deleting it")
	}
	db := database.GetInstance()
	spaces, err := db.GetSpaces()
	if err != nil {
		return err
	}
	// All member spaces must be fully stopped before we can delete the pool
	for _, space := range poolMembers(pool, spaces) {
		if space.IsDeployed || space.IsPending {
			return fmt.Errorf("wait for all spaces to stop before deleting the pool")
		}
	}
	// Mark all member spaces as deleting BEFORE tombstoning the pool, so
	// SSE events fire while the pool is still visible in the UI.
	for _, space := range poolMembers(pool, spaces) {
		_ = s.deletePoolSpace(space)
	}
	pool.IsDeleted = true
	pool.Name = pool.Id
	pool.UpdatedUserId = user.Id
	pool.UpdatedAt = hlc.Now()
	return s.savePool(pool)
}

// UpdateStartupScript changes the pool's startup script and applies it to all
// existing member spaces. The pool must be stopped.
func (s *PoolService) UpdateStartupScript(pool *model.PoolDefinition, scriptId string, user *model.User) error {
	if pool.Active {
		return fmt.Errorf("stop the pool before changing the startup script")
	}
	if !CanUserUseScriptId(user, scriptId) {
		return ErrStartupScriptDenied
	}
	pool.StartupScriptId = scriptId
	pool.UpdatedUserId = user.Id
	pool.UpdatedAt = hlc.Now()
	if err := s.savePool(pool); err != nil {
		return err
	}
	db := database.GetInstance()
	spaces, err := db.GetSpaces()
	if err != nil {
		return err
	}
	for _, space := range poolMembers(pool, spaces) {
		space.StartupScriptId = scriptId
		space.UpdatedAt = hlc.Now()
		if err := db.SaveSpace(space, []string{"StartupScriptId", "UpdatedAt"}); err != nil {
			continue
		}
		if transport := GetTransport(); transport != nil {
			transport.GossipSpace(space)
		}
		sse.PublishSpaceChanged(space.Id, space.UserId)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Sweep loop
// ---------------------------------------------------------------------------

func (s *PoolService) StartSweep() {
	go func() {
		ticker := time.NewTicker(PoolSweepInterval)
		defer ticker.Stop()
		for range ticker.C {
			if transport := GetTransport(); transport != nil && !transport.IsLeader() {
				continue
			}
			_ = s.SweepOnce()
		}
	}()
}

func (s *PoolService) StartReaper() {
	go func() {
		ticker := time.NewTicker(PoolReapInterval)
		defer ticker.Stop()
		for range ticker.C {
			if transport := GetTransport(); transport != nil && !transport.IsLeader() {
				continue
			}
			_ = s.ReapOrphans()
		}
	}()
}

// ReapOrphans finds spaces whose pool has been deleted (or no longer exists)
// and marks them for deletion. This is a safety net for when the normal sweep
// misses spaces — e.g., after a leader crash mid-deletion, or gossip merge
// leaving stale pool_id references.
func (s *PoolService) ReapOrphans() error {
	db := database.GetInstance()
	pools, err := db.GetPoolDefinitions()
	if err != nil {
		return err
	}
	poolMap := make(map[string]*model.PoolDefinition, len(pools))
	for _, pool := range pools {
		poolMap[pool.Id] = pool
	}
	spaces, err := db.GetSpaces()
	if err != nil {
		return err
	}
	cfg := config.GetServerConfig()
	for _, space := range spaces {
		if space.PoolId == "" || space.IsDeleted || space.IsDeleting {
			continue
		}
		// Each zone reaps only its own pool spaces. The owning pool may be
		// gone entirely, so we gate on the space's zone rather than the pool's.
		if space.Zone != "" && space.Zone != cfg.Zone {
			continue
		}
		pool, exists := poolMap[space.PoolId]
		if !exists || pool.IsDeleted {
			_ = s.deletePoolSpace(space)
		}
	}
	return nil
}

func (s *PoolService) SweepOnce() error {
	db := database.GetInstance()
	pools, err := db.GetPoolDefinitions()
	if err != nil {
		return err
	}
	spaces, err := db.GetSpaces()
	if err != nil {
		return err
	}
	cfg := config.GetServerConfig()
	// A refused member start is remembered while the member is stopped; one
	// started some other way, or deleted, is forgotten.
	stopped := make(map[string]bool)
	defer s.refusals.Retain(stopped)
	defer s.ruled.Retain(stopped)
	for _, pool := range pools {
		// A pool's spaces are managed only by the leader of its owning zone.
		// 10 zones => 10 leaders, each reconciling the pools created in its
		// own zone. Empty zone (legacy/unmigrated) is managed everywhere.
		if pool.Zone != "" && pool.Zone != cfg.Zone {
			continue
		}
		members := poolMembers(pool, spaces)
		for _, sp := range members {
			if !sp.IsDeployed {
				stopped[sp.Id] = true
			}
		}
		// Reclaim ended leases first (works for stopped pools too): once a
		// member is back its routing exclusion lifts and it counts as a
		// normal keeper/shrink candidate again.
		s.reconcileLeases(members)
		if pool.IsDeleted {
			s.reconcileDeletedPool(members)
			continue
		}
		if !pool.Active {
			s.reconcileStoppedPool(pool, members)
			continue
		}
		s.reconcile(pool, members)
	}
	return nil
}

func (s *PoolService) reconcileDeletedPool(members []*model.Space) {
	for _, space := range members {
		if space.IsDeleting {
			continue
		}
		s.drain(space.Id)
		if space.IsPending {
			continue
		}
		_ = s.deletePoolSpace(space)
	}
}

// reconcileStoppedPool ensures all spaces are stopped for a stopped pool, and
// deletes excess stopped members to shrink the pool to DesiredCount.
func (s *PoolService) reconcileStoppedPool(pool *model.PoolDefinition, members []*model.Space) {
	// Wait for any pending transitions
	for _, sp := range members {
		if sp.IsPending {
			return
		}
	}

	// Retry stuck deletions
	for _, sp := range members {
		if sp.IsDeleting {
			GetContainerService().DeleteSpace(sp)
			return
		}
	}

	// Stop any still-deployed members (drain first to stop new traffic).
	// Leased members are left alone until their lease drains — normally
	// impossible (Stop refuses with active leases) but kept as a guard
	// against races.
	for _, sp := range members {
		if sp.IsDeployed && sp.LeaseId == "" {
			s.drain(sp.Id)
			_ = GetContainerService().StopSpace(sp)
			return
		}
	}

	// All members stopped — delete excess beyond DesiredCount
	if len(members) > pool.DesiredCount {
		excess := members[pool.DesiredCount:]
		for _, sp := range excess {
			if sp.LeaseId != "" {
				continue // still leased or draining; the sweep retries later
			}
			_ = s.deletePoolSpace(sp)
		}
	}
}

// reconcile brings an active pool to DesiredCount.
//
// State machine (runs every PoolSweepInterval):
//
//  1. If any member is IsPending → skip, wait for the transition.
//  2. If any member is IsDeleting → retry DeleteSpace, wait.
//  3. No transitions in progress:
//     - total > DesiredCount:
//     Excess running → drain (stop new traffic), mark. Next sweep → StopSpace.
//     Excess stopped → grace period (2 passes) → deletePoolSpace.
//     - total <= DesiredCount:
//     Start stopped spaces (undrain first). Create new if still under count.
func (s *PoolService) reconcile(pool *model.PoolDefinition, members []*model.Space) {
	for _, sp := range members {
		// What a lost server was doing never ends
		if (sp.IsPending && !SpaceServerLost(sp)) || s.isStarting(sp.Id) {
			return
		}
	}

	for _, sp := range members {
		if sp.IsDeleting {
			GetContainerService().DeleteSpace(sp)
			return
		}
	}

	user, err := database.GetInstance().GetUser(pool.CreatedUserId)
	if err != nil || user == nil {
		return
	}
	// A disabled user's pool waits as it is until they are enabled again
	if CheckStartOwner(user.Id) != nil {
		return
	}

	if len(members) > pool.DesiredCount {
		s.handleExcess(pool, members)
		return
	}

	// At or below DesiredCount — clear drain/pending state for all members
	for _, sp := range members {
		s.undrain(sp.Id)
		s.clearPending(sp.Id)
	}

	// A member whose start was refused for this version of the template,
	// the member, the pool and the template variables is passed over until
	// one changes, rather than tried and logged every sweep.
	template, err := database.GetInstance().GetTemplate(pool.TemplateId)
	if err != nil {
		template = nil
	}
	version := ""
	for _, sp := range members {
		if sp.IsDeployed || CheckStartOwnedBy(sp, pool.CreatedUserId) != nil {
			continue
		}
		// One on a server that is down waits for it
		if SpaceServerLost(sp) {
			continue
		}
		if template != nil {
			if version == "" {
				version = memberRefusalVersion(pool, TemplateVarsVersion())
			}
			if s.refusals.Skip(sp, template, version) {
				// Its start-up log holds the reason, so it is kept while
				// the member is passed over.
				startlog.Keep(sp.Id)
				continue
			}
		}
		if err := s.startPoolSpace(pool, sp); IsStartRefused(err) {
			continue
		}
		return
	}

	for len(members) < pool.DesiredCount {
		if err := s.createPoolSpace(pool, user); err != nil {
			break
		}
		members = append(members, nil)
	}
}

// handleExcess processes spaces beyond DesiredCount.
//
// Running excess spaces are drained first (stop routing new method calls).
// On the next sweep they are still excess → StopSpace.
//
// Stopped excess spaces get a 2-pass grace period:
//   - First pass: mark the space in pendingDeletions.
//   - Second pass: if still excess and stopped → deletePoolSpace.
//
// This allows a space to be reused (undrained + restarted) if DesiredCount
// goes back up before the grace period expires.
func (s *PoolService) handleExcess(pool *model.PoolDefinition, members []*model.Space) {
	// Leased members are never shrink candidates — the lease outranks the
	// shrink until it ends. Fill the keeper set with leased members first,
	// then free members up to DesiredCount; the rest is the excess.
	keepers := make([]*model.Space, 0, len(members))
	var excess []*model.Space
	for _, sp := range members {
		if sp.LeaseId != "" || len(keepers) < pool.DesiredCount {
			keepers = append(keepers, sp)
		} else {
			excess = append(excess, sp)
		}
	}

	// Clear state for keepers — they're staying
	for _, sp := range keepers {
		s.undrain(sp.Id)
		s.clearPending(sp.Id)
	}

	for _, sp := range excess {
		if sp.IsDeployed {
			// Running excess — drain it now, stop on next sweep if still excess
			if !s.isDrained(sp.Id) {
				s.drain(sp.Id)
			} else {
				_ = GetContainerService().StopSpace(sp)
			}
		} else {
			// Stopped excess — grace period before deletion
			if s.isPending(sp.Id) {
				s.clearPending(sp.Id)
				_ = s.deletePoolSpace(sp)
			} else {
				s.markPending(sp.Id)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Drain / pending helpers
// ---------------------------------------------------------------------------

func (s *PoolService) drain(spaceID string) {
	s.mu.Lock()
	s.drained[spaceID] = true
	s.mu.Unlock()
	if transport := GetTransport(); transport != nil {
		transport.GossipPoolDrain(spaceID)
	} else {
		methods.DefaultRegistry().Drain(spaceID)
	}
}

func (s *PoolService) undrain(spaceID string) {
	s.mu.Lock()
	was := s.drained[spaceID]
	delete(s.drained, spaceID)
	s.mu.Unlock()
	if !was {
		return
	}
	if transport := GetTransport(); transport != nil {
		transport.GossipPoolUndrain(spaceID)
	} else {
		methods.DefaultRegistry().Undrain(spaceID)
	}
}

func (s *PoolService) isDrained(spaceID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.drained[spaceID]
}

func (s *PoolService) markPending(spaceID string) {
	s.mu.Lock()
	if _, exists := s.pendingDeletions[spaceID]; !exists {
		s.pendingDeletions[spaceID] = time.Now()
	}
	s.mu.Unlock()
}

func (s *PoolService) isPending(spaceID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, exists := s.pendingDeletions[spaceID]
	return exists
}

func (s *PoolService) clearPending(spaceID string) {
	s.mu.Lock()
	delete(s.pendingDeletions, spaceID)
	s.mu.Unlock()
}

// ---------------------------------------------------------------------------
// Space helpers
// ---------------------------------------------------------------------------

// memberOrdinal extracts the 0-based member number encoded in a pool member's
// name (poolname-N). Returns false if the name doesn't follow the scheme — e.g.
// a member that was manually renamed. The number lives only in the name; pools
// are small enough that deriving it on demand is cheaper than persisting it.
func memberOrdinal(poolName string, space *model.Space) (int, bool) {
	prefix := poolName + "-"
	if !strings.HasPrefix(space.Name, prefix) {
		return 0, false
	}
	n, err := strconv.Atoi(space.Name[len(prefix):])
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// poolMembers returns the pool's non-deleted spaces sorted by member number
// ascending (un-numbered members last). Ordering is what gives the reconcile
// loop its "keep the lowest numbers, release the highest, restart the lowest
// stopped" behaviour: keepers are members[:n] and excess is members[n:].
func poolMembers(pool *model.PoolDefinition, spaces []*model.Space) []*model.Space {
	var members []*model.Space
	for _, space := range spaces {
		if space.PoolId == pool.Id && !space.IsDeleted {
			members = append(members, space)
		}
	}
	sort.SliceStable(members, func(i, j int) bool {
		oi, oki := memberOrdinal(pool.Name, members[i])
		oj, okj := memberOrdinal(pool.Name, members[j])
		if oki != okj {
			return oki // numbered members sort before un-numbered ones
		}
		return oi < oj
	})
	return members
}

// nextPoolOrdinal returns the lowest non-negative number not currently used by a
// member name. A linear scan is fine: pools never hold enough members to matter.
func nextPoolOrdinal(poolName string, members []*model.Space) int {
	used := make(map[int]bool, len(members))
	for _, m := range members {
		if n, ok := memberOrdinal(poolName, m); ok {
			used[n] = true
		}
	}
	n := 0
	for used[n] {
		n++
	}
	return n
}

// createPoolSpace creates a member and, on an active pool, starts it before
// returning. Used by the sweep, which runs in the background already.
func (s *PoolService) createPoolSpace(pool *model.PoolDefinition, user *model.User) error {
	space, err := s.newPoolSpace(pool, user)
	if err != nil {
		return err
	}
	if pool.Active {
		return s.startPoolSpace(pool, space)
	}
	return nil
}

// newPoolSpace saves a new member of the pool without starting it.
func (s *PoolService) newPoolSpace(pool *model.PoolDefinition, user *model.User) (*model.Space, error) {
	db := database.GetInstance()
	template, err := db.GetTemplate(pool.TemplateId)
	if err != nil {
		return nil, err
	}
	nodeId, err := SelectNodeForSpace(template, "")
	if err != nil {
		return nil, err
	}
	shell := user.PreferredShell
	if shell == "" {
		shell = "zsh"
	}

	// Allocate the lowest free ordinal and persist the new member atomically.
	// createMu serializes allocation so a concurrent Create + sweep on the
	// leader can't hand the same number to two spaces. The ordinal is
	// committed once the space row exists.
	s.createMu.Lock()
	spaces, err := db.GetSpaces()
	if err != nil {
		s.createMu.Unlock()
		return nil, err
	}
	ordinal := nextPoolOrdinal(pool.Name, poolMembers(pool, spaces))
	name := pool.Name + "-" + strconv.Itoa(ordinal)
	customFields := memberCustomFields(pool, template)
	space := model.NewSpace(name, "Pool member for "+pool.Name, user.Id, pool.TemplateId, shell, &[]model.AltNameEntry{}, "", "", customFields)
	space.PoolId = pool.Id
	space.StartupScriptId = pool.StartupScriptId
	space.NodeId = nodeId
	err = GetSpaceService().CreateSpace(space, user)
	s.createMu.Unlock()
	if err != nil {
		return nil, err
	}
	return space, nil
}

// startInBackground starts the members, each in its own goroutine. Until a
// start has marked its space pending, the sweep treats it as starting so it
// doesn't start the same member again.
func (s *PoolService) startInBackground(pool *model.PoolDefinition, spaces []*model.Space) {
	if len(spaces) == 0 {
		return
	}
	snapshot := *pool
	for _, space := range spaces {
		s.setStarting(space.Id, true)
		go func(space *model.Space) {
			defer s.setStarting(space.Id, false)
			// startPoolSpace logs a refused start itself.
			var rule *StartRuleError
			if err := s.startPoolSpace(&snapshot, space); err != nil && !IsStartRefused(err) && !errors.As(err, &rule) {
				log.WithError(err).Warn("pool member start failed", "pool", snapshot.Name, "space", space.Name)
			}
		}(space)
	}
}

func (s *PoolService) setStarting(spaceID string, starting bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !starting {
		delete(s.starting, spaceID)
		return
	}
	if s.starting == nil {
		s.starting = make(map[string]bool)
	}
	s.starting[spaceID] = true
}

func (s *PoolService) isStarting(spaceID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.starting[spaceID]
}

func (s *PoolService) startPoolSpace(pool *model.PoolDefinition, space *model.Space) error {
	db := database.GetInstance()
	user, err := db.GetUser(pool.CreatedUserId)
	if err != nil || user == nil {
		return fmt.Errorf("pool owner not found")
	}
	template, err := db.GetTemplate(pool.TemplateId)
	if err != nil || template == nil {
		return fmt.Errorf("template not found")
	}
	// The sweep may have read it a while ago
	if now, err := db.GetSpace(space.Id); err != nil {
		return err
	} else if err := CheckStartOwnedBy(now, user.Id); err != nil {
		return err
	}
	s.syncMemberCustomFields(pool, template, space)
	release, err := ReserveStart(user, []*model.Space{space})
	if err != nil {
		// The sweep tries again, as the quota or the time may allow it then.
		if s.ruled.Record(space, template, err.Error()) {
			startlog.Begin(space.Id, "Starting %s", space.Name)
			startlog.Error(space.Id, "The pool %s can't start this space for now: %v", pool.Name, err)
			log.WithError(err).Warn("pool member not started for now", "pool", pool.Name, "space", space.Name)
		} else {
			startlog.Keep(space.Id)
		}
		return err
	}
	defer release()
	s.ruled.Forget(space.Id)
	err = GetContainerService().StartSpace(space, template, user)
	if IsStartRefused(err) {
		// The member's start-up log, which its logs page shows, has the
		// reason (the container service writes it); it is told why the
		// pool won't start the member again.
		startlog.Error(space.Id, "The pool %s won't start this space again until its template, the space, the pool or the template variables change", pool.Name)
		// Remembered, and logged once, until the template, the member, the
		// pool or the template variables change; the sweep passes the
		// member over until then.
		if s.refusals.Record(space, template, memberRefusalVersion(pool, TemplateVarsVersion())) {
			log.WithError(err).Warn("pool member start refused; not retried until the template, the space, the pool or the template variables change", "pool", pool.Name, "space", space.Name)
		}
	} else if err == nil {
		s.refusals.Forget(space.Id)
	}
	return err
}

// memberRefusalVersion is what a refused member start is decided on beside
// the template and the member (StartRefusals): the template variables, and
// the pool, whose custom fields the member is given before it starts.
func memberRefusalVersion(pool *model.PoolDefinition, varsVersion string) string {
	return fmt.Sprintf("%s/%v", varsVersion, pool.UpdatedAt)
}

// deletePoolSpace initiates deletion of a STOPPED pool space via the normal
// two-phase flow (IsDeleting → containerService.DeleteSpace → IsDeleted).
func (s *PoolService) deletePoolSpace(space *model.Space) error {
	if space == nil || space.IsDeleted || space.IsDeleting || space.IsPending {
		return nil
	}
	s.drain(space.Id)
	space.IsDeleting = true
	space.UpdatedAt = hlc.Now()
	if err := database.GetInstance().SaveSpace(space, []string{"IsDeleting", "UpdatedAt"}); err != nil {
		return err
	}
	if transport := GetTransport(); transport != nil {
		transport.GossipSpace(space)
	}
	sse.PublishSpaceChanged(space.Id, space.UserId)
	GetContainerService().DeleteSpace(space)
	return nil
}

// ---------------------------------------------------------------------------
// Port routing support
// ---------------------------------------------------------------------------

// IsDrained returns true if the pool sweep has drained the space (stopped
// routing new method calls to it). Used by the HTTP/TCP proxy to skip
// pool members that are being removed.
func (s *PoolService) IsDrained(spaceID string) bool {
	return s.isDrained(spaceID)
}

// MarkDrained sets the local drain flag without re-gossiping. Called by
// the cluster handler on peer nodes when receiving a drain message from
// the leader, so that HTTP/TCP routing also skips the drained member.
func (s *PoolService) MarkDrained(spaceID string) {
	s.mu.Lock()
	s.drained[spaceID] = true
	s.mu.Unlock()
}

// MarkUndrained clears the local drain flag without re-gossiping. Called by
// the cluster handler on peer nodes when receiving an undrain message.
func (s *PoolService) MarkUndrained(spaceID string) {
	s.mu.Lock()
	delete(s.drained, spaceID)
	s.mu.Unlock()
}

// PickMemberForRouting selects a healthy, deployed, non-drained, non-leased
// member of the pool using round-robin. Returns nil if no suitable member
// exists. Exclusively leased members are skipped — the holder reaches its
// member by the member's own name instead.
func (s *PoolService) PickMemberForRouting(poolName, userId string) *model.Space {
	db := database.GetInstance()
	pool, err := db.GetPoolDefinitionByName(userId, poolName)
	if err != nil || pool == nil || pool.IsDeleted {
		return nil
	}
	spaces, err := db.GetSpacesByPoolId(pool.Id)
	if err != nil {
		return nil
	}
	var candidates, returning []*model.Space
	for _, sp := range spaces {
		if sp.IsDeleted || sp.IsDeleting {
			continue
		}
		if !sp.IsDeployed || sp.IsPending {
			continue
		}
		if s.isDrained(sp.Id) {
			continue
		}
		if sp.LeaseId != "" {
			continue // exclusively leased (or draining after the lease ended)
		}
		if h := health.Get(sp.Id); h != nil && !h.Healthy {
			// Running members count as unhealthy from this server's start
			// until their agents are back
			if session := getPoolSession(sp.Id); AgentMayReturn(sp) && (session == nil || !session.Reported) {
				returning = append(returning, sp)
			}
			continue
		}
		candidates = append(candidates, sp)
	}
	if len(candidates) == 0 {
		candidates = returning
	}
	if len(candidates) == 0 {
		return nil
	}
	s.mu.Lock()
	idx := s.rrCounters[pool.Id] % len(candidates)
	s.rrCounters[pool.Id] = (idx + 1) % len(candidates)
	s.mu.Unlock()
	return candidates[idx]
}

// PoolNameForSpace returns the pool name if the space is a pool member, or "".
func PoolNameForSpace(space *model.Space) string {
	if space == nil || space.PoolId == "" {
		return ""
	}
	pool, err := database.GetInstance().GetPoolDefinition(space.PoolId)
	if err != nil || pool == nil || pool.IsDeleted {
		return ""
	}
	return pool.Name
}
