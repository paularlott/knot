package database

import (
	"errors"
	"sync"
	"time"

	"github.com/paularlott/knot/internal/config"
	driver_badgerdb "github.com/paularlott/knot/internal/database/drivers/badgerdb"
	driver_memory "github.com/paularlott/knot/internal/database/drivers/memory"
	driver_mysql "github.com/paularlott/knot/internal/database/drivers/mysql"
	driver_postgres "github.com/paularlott/knot/internal/database/drivers/postgres"
	driver_redis "github.com/paularlott/knot/internal/database/drivers/redis"
	"github.com/paularlott/knot/internal/database/model"

	"github.com/google/uuid"
	"github.com/paularlott/knot/internal/log"
)

var (
	once              sync.Once
	dbInstance        DbDriver
	dbMergeInstance   DbDriver
	dbAsIsInstance    DbDriver
	dbSessionInstance SessionStorage
	dbSessionShared   bool
	ErrTemplateInUse  = errors.New("template in use")
)

// DbDriver is the interface for the database drivers
type DbDriver interface {
	Connect() error

	// Users
	SaveUser(user *model.User, updateFields []string) error
	DeleteUser(user *model.User) error
	GetUser(id string) (*model.User, error)
	GetUserByEmail(email string) (*model.User, error)
	GetUserByUsername(email string) (*model.User, error)
	GetUserByProviderUID(providerID, providerUID string) (*model.User, error)
	GetUsers() ([]*model.User, error)
	HasUsers() (bool, error)

	// Tokens
	SaveToken(token *model.Token) error
	DeleteToken(token *model.Token) error
	GetToken(id string) (*model.Token, error)
	GetTokensForUser(userId string) ([]*model.Token, error)
	GetTokens() ([]*model.Token, error)

	// Space
	SaveSpace(space *model.Space, updateFields []string) error
	DeleteSpace(space *model.Space) error
	GetSpace(id string) (*model.Space, error)
	GetSpacesForUser(userId string) ([]*model.Space, error)
	GetSpaceByName(userId string, spaceName string) (*model.Space, error)
	GetSpacesByTemplateId(templateId string) ([]*model.Space, error)
	GetSpacesByPoolId(poolId string) ([]*model.Space, error)
	GetSpaces() ([]*model.Space, error)
	SaveSpaceUsageSample(sample *model.SpaceUsageSample) error
	GetSpaceUsageSample(id string) (*model.SpaceUsageSample, error)
	GetSpaceUsageSamples(spaceId string, bucketKind string, from time.Time, to time.Time) ([]*model.SpaceUsageSample, error)

	// Pools
	SavePoolDefinition(pool *model.PoolDefinition, updateFields []string) error
	DeletePoolDefinition(pool *model.PoolDefinition) error
	GetPoolDefinition(id string) (*model.PoolDefinition, error)
	GetPoolDefinitionByName(userId, name string) (*model.PoolDefinition, error)
	GetPoolDefinitions() ([]*model.PoolDefinition, error)
	GetPoolDefinitionsByUser(userId string) ([]*model.PoolDefinition, error)

	// Templates
	SaveTemplate(template *model.Template, updateFields []string) error
	DeleteTemplate(template *model.Template) error
	GetTemplate(id string) (*model.Template, error)
	GetTemplateByName(name string) (*model.Template, error)
	GetTemplates() ([]*model.Template, error)

	// Scripts
	SaveScript(script *model.Script, updateFields []string) error
	DeleteScript(script *model.Script) error
	GetScript(id string) (*model.Script, error)
	GetScripts() ([]*model.Script, error)
	GetScriptByName(name string) (*model.Script, error)
	GetScriptsByName(name string) ([]*model.Script, error)
	GetScriptByNameAndUser(name string, userId string) (*model.Script, error)
	GetScriptsByNameAndUser(name string, userId string) ([]*model.Script, error)

	// Event Sinks
	SaveEventSink(sink *model.EventSink, updateFields []string) error
	DeleteEventSink(sink *model.EventSink) error
	GetEventSink(id string) (*model.EventSink, error)
	GetEventSinks() ([]*model.EventSink, error)

	// Skills
	SaveSkill(skill *model.Skill, updateFields []string) error
	DeleteSkill(skill *model.Skill) error
	GetSkill(id string) (*model.Skill, error)
	GetSkills() ([]*model.Skill, error)
	GetSkillsByName(name string) ([]*model.Skill, error)
	GetSkillsByNameAndUser(name string, userId string) ([]*model.Skill, error)

	// Slash Commands
	SaveCommand(command *model.Command, updateFields []string) error
	DeleteCommand(command *model.Command) error
	GetCommand(id string) (*model.Command, error)
	GetCommands() ([]*model.Command, error)
	GetCommandsByName(name string) ([]*model.Command, error)
	GetCommandsByNameAndUser(name string, userId string) ([]*model.Command, error)

	// MCP Servers
	SaveMCPServer(server *model.MCPServer, updateFields []string) error
	DeleteMCPServer(server *model.MCPServer) error
	GetMCPServer(id string) (*model.MCPServer, error)
	GetMCPServers() ([]*model.MCPServer, error)
	GetMCPServersByUser(userId string) ([]*model.MCPServer, error)

	// Chat Conversations (server-side chat history, per-user)
	SaveConversation(conv *model.Conversation) error
	DeleteConversation(conv *model.Conversation) error
	GetConversation(userId string, id string) (*model.Conversation, error)
	GetConversationsByUser(userId string) ([]*model.Conversation, error)
	GetConversations() ([]*model.Conversation, error)
	// GetStaleConversations returns live (non-deleted) conversations whose
	// HLC UpdatedAt precedes the cutoff — candidates for retention tombstoning.
	GetStaleConversations(before time.Time) ([]*model.Conversation, error)
	// DeleteTombstonedConversationsBefore hard-deletes conversations that are
	// BOTH soft-deleted (tombstoned) AND older than the cutoff. This is the
	// reaper — the only place conversations are physically removed. It runs
	// only after tombstones have had time to gossip-propagate, so a tombstone
	// (newest HLC) always wins over any late-arriving live copy.
	DeleteTombstonedConversationsBefore(before time.Time) error

	// Groups
	SaveGroup(group *model.Group) error
	DeleteGroup(group *model.Group) error
	GetGroup(id string) (*model.Group, error)
	GetGroups() ([]*model.Group, error)

	// Responses
	SaveResponse(response *model.Response) error
	DeleteResponse(response *model.Response) error
	GetResponse(id string) (*model.Response, error)
	GetResponses() ([]*model.Response, error)
	GetResponsesByUser(userId string) ([]*model.Response, error)
	GetResponsesByStatus(status model.ResponseStatus) ([]*model.Response, error)

	// Template Variables
	SaveTemplateVar(variable *model.TemplateVar) error
	DeleteTemplateVar(variable *model.TemplateVar) error
	GetTemplateVar(id string) (*model.TemplateVar, error)
	GetTemplateVarByName(name string) (*model.TemplateVar, error)
	GetTemplateVars() ([]*model.TemplateVar, error)

	// Volumes
	SaveVolume(volume *model.Volume, updateFields []string) error
	DeleteVolume(volume *model.Volume) error
	GetVolume(id string) (*model.Volume, error)
	GetVolumeByName(name string) (*model.Volume, error)
	GetVolumes() ([]*model.Volume, error)

	// Roles
	SaveRole(role *model.Role) error
	DeleteRole(role *model.Role) error
	GetRole(id string) (*model.Role, error)
	GetRoles() ([]*model.Role, error)

	// Audit Logs
	HasAuditLog() bool
	SaveAuditLog(auditLog *model.AuditLogEntry) error
	GetAuditLogs(filter *model.AuditLogFilter, offset int, limit int) ([]*model.AuditLogEntry, int, error)
	GetAuditLogsForExport(filter *model.AuditLogFilter) ([]*model.AuditLogEntry, error)

	// Stack Definitions
	SaveStackDefinition(def *model.StackDefinition, updateFields []string) error
	DeleteStackDefinition(def *model.StackDefinition) error
	GetStackDefinition(id string) (*model.StackDefinition, error)
	GetStackDefinitions() ([]*model.StackDefinition, error)
	GetStackDefinitionsWithDeleted() ([]*model.StackDefinition, error) // for syncing with other servers, never for a list
	GetStackDefinitionsByUserId(userId string) ([]*model.StackDefinition, error)
	GetStackDefinitionByName(name string, userId string) (*model.StackDefinition, error)

	// Config Values
	GetCfgValues() ([]*model.CfgValue, error)
	GetCfgValue(name string) (*model.CfgValue, error)
	SaveCfgValue(cfgValue *model.CfgValue) error
}

type SessionStorage interface {
	SaveSession(session *model.Session) error
	DeleteSession(session *model.Session) error
	GetSession(id string) (*model.Session, error)
	GetSessionsForUser(userId string) ([]*model.Session, error)
	GetSessions() ([]*model.Session, error)
}

// Initialize the database drivers
func initDrivers() {
	logger := log.WithGroup("db")
	once.Do(func() {
		cfg := config.GetServerConfig()

		// Initialize the main driver
		if cfg.MySQL.Enabled {
			// Connect to and use MySQL
			logger.Debug("MySQL enabled")

			dbInstance = &driver_mysql.MySQLDriver{}

		} else if cfg.Postgres.Enabled {
			// Connect to and use PostgreSQL
			logger.Debug("PostgreSQL enabled")

			dbInstance = &driver_postgres.PostgresDriver{}

		} else if cfg.BadgerDB.Enabled {
			// Connect to and use BadgerDB
			logger.Debug("BadgerDB enabled")

			dbInstance = &driver_badgerdb.BadgerDbDriver{}

		} else if cfg.Redis.Enabled {
			// Connect to and use Redis
			logger.Debug("Redis enabled")

			dbInstance = &driver_redis.RedisDbDriver{}
		} else {
			// Fail with no database
			logger.Fatal("no database enabled")
		}

		// Initialize the database
		err := dbInstance.Connect()
		if err != nil {
			logger.Fatal("failed to connect to database", "error", err)
		} else {
			logger.Debug("connected to database")
		}

		// Sessions go to Redis when it's configured, even when the main
		// database could hold them, so an existing Redis setup keeps working.
		// Otherwise they use the main database if it implements session
		// storage (PostgreSQL, which keeps them over a restart), and failing
		// that memory. Both of those are per server, as is Redis when it's the
		// main database, so sessions are gossiped between servers (see
		// IsSessionDriverShared).
		//
		// The capability check runs against the raw driver — before the
		// caching wrapper below — because the wrapper satisfies the
		// interface by delegation and would otherwise claim support the
		// wrapped driver doesn't have (e.g. MySQL), leaving sessions with a
		// nil backend.
		if driver, ok := dbInstance.(*driver_redis.RedisDbDriver); ok {
			logger.Debug("session storage using main database driver")
			dbSessionInstance = driver
		} else if cfg.Redis.Enabled {
			// Connect to and use Redis
			driver := &driver_redis.RedisDbDriver{}
			err := driver.Connect()
			if err != nil {
				logger.Debug("failed to connect to redis")
			} else {
				logger.Debug("Using redis for session storage")

				dbSessionInstance = driver
				dbSessionShared = true
			}
		}

		if dbSessionInstance == nil {
			if driver, ok := dbInstance.(SessionStorage); ok {
				logger.Debug("session storage using main database driver")
				dbSessionInstance = driver
			} else {
				// No driver so use memory
				logger.Debug("Using memory for session storage")

				driver := &driver_memory.MemoryDbDriver{}
				driver.Connect()
				dbSessionInstance = driver
			}
		}

		// Wrap the driver with the in-memory caches for the hot read paths
		// (templates, pool membership, pool definitions). Invalidation rides
		// the driver seam, so gossip-applied writes stay coherent too.
		cached := newCachingDriver(dbInstance)
		dbInstance = cached

		// Generate a node ID if it doesn't exist
		nodeId, err := dbInstance.GetCfgValue("node_id")
		if err != nil || nodeId == nil {
			logger.Debug("node_id not found, generating a new one")

			u, err := uuid.NewV7()
			if err != nil {
				logger.Fatal("failed to generate node_id", "error", err)
			}

			dbInstance.SaveCfgValue(&model.CfgValue{
				Name:  "node_id",
				Value: u.String(),
			})
			if err != nil {
				logger.Fatal("failed to save node_id", "error", err)
			}
			serverId = u.String()
		} else {
			serverId = nodeId.Value
		}

		// Changes made here are stamped later than what they replace, those
		// from elsewhere keep their stamp.
		locks := &recordLocks{}
		dbInstance = &stampingDriver{cachingDriver: cached, locks: locks}
		dbMergeInstance = &stampingDriver{cachingDriver: cached, locks: locks, mode: saveMerged}
		dbAsIsInstance = &stampingDriver{cachingDriver: cached, locks: locks, mode: saveAsIs}

		runDataMigrations(dbInstance)
	})
}

// Returns the database driver and on first call initializes it
func GetInstance() DbDriver {
	initDrivers()
	return dbInstance
}

// GetMergeInstance returns the database for merging records received from
// another server: they keep the stamp they came with, and one older than the
// version held by the time it is saved isn't saved, which is ErrNewerHeld. A
// change made here is saved through GetInstance.
func GetMergeInstance() DbDriver {
	initDrivers()
	return dbMergeInstance
}

// GetAsIsInstance returns the database for saving records just as they are,
// whatever version is held: those restored from a backup, for one.
func GetAsIsInstance() DbDriver {
	initDrivers()
	return dbAsIsInstance
}

// Returns the caching database driver and on first call initializes it
func GetSessionStorage() SessionStorage {
	initDrivers()
	return dbSessionInstance
}

// IsSessionDriverShared returns true if the servers of a zone share the session
// storage, as they do a Redis enabled for the sessions alone. A main database,
// Redis included, is each server's own: it holds the server's node ID.
func IsSessionDriverShared() bool {
	initDrivers()
	return dbSessionShared
}

func GetUserUsage(userId string, inZone string) (*model.Usage, error) {
	return GetUserUsageWith(userId, inZone, nil)
}

// GetUserUsageWith is GetUserUsage as if the spaces in starting, by ID, ran too.
func GetUserUsageWith(userId string, inZone string, starting map[string]bool) (*model.Usage, error) {
	db := GetInstance()

	// Load the spaces for the user and calculate the quota
	spaces, err := db.GetSpacesForUser(userId)
	if err != nil {
		return nil, err
	}

	usage := &model.Usage{
		ComputeUnits:               0,
		StorageUnits:               0,
		NumberSpaces:               0,
		NumberSpacesDeployed:       0,
		NumberSpacesDeployedInZone: 0,
	}

	for _, space := range spaces {
		// If space is shared with this user then ignore it
		if space.UserId != userId || space.IsDeleted {
			continue
		}

		usage.NumberSpaces++

		if space.IsDeployed {
			usage.NumberSpacesDeployed++

			if inZone != "" && space.Zone == inZone {
				usage.NumberSpacesDeployedInZone++
			}
		}

		// Get the template
		template, err := db.GetTemplate(space.TemplateId)
		if err == nil {
			if space.IsDeployed || space.IsPending || starting[space.Id] {
				usage.ComputeUnits += template.ComputeUnits
			}

			usage.StorageUnits += template.StorageUnits
		}
	}

	return usage, nil
}

func GetUserQuota(user *model.User) (*model.Quota, error) {
	db := GetInstance()

	quota := &model.Quota{
		ComputeUnits:  user.ComputeUnits,
		StorageUnits:  user.StorageUnits,
		MaxSpaces:     user.MaxSpaces,
		MaxTunnels:    user.MaxTunnels,
		FileStorageMB: user.FileStorageMB,
		MaxBuckets:    user.MaxBuckets,
	}

	if len(user.Groups) == 0 {
		return quota, nil
	}

	// Get the groups and build a map
	groups, err := db.GetGroups()
	if err != nil {
		return nil, err
	}
	groupMap := make(map[string]*model.Group)
	for _, group := range groups {
		groupMap[group.Id] = group
	}

	// Sum the compute and storage units from groups
	for _, groupId := range user.Groups {
		group, ok := groupMap[groupId]
		if ok {
			quota.MaxSpaces += group.MaxSpaces
			quota.ComputeUnits += group.ComputeUnits
			quota.StorageUnits += group.StorageUnits
			quota.MaxTunnels += group.MaxTunnels
			quota.FileStorageMB += group.FileStorageMB
			quota.MaxBuckets += group.MaxBuckets
		}
	}

	return quota, nil
}
