package ir

import (
	"encoding/json"
	"maps"
	"slices"
)

// Role classifies what a type definition is for. It replaces the v1
// Object/Input TypeKind split with a richer classification; generators key
// off Role instead of inferring from context.
//
// The role set is provisional until the flip: hand-migration PRs may add or
// rename roles as edge cases surface, with a single owner approving changes.
// The enum freezes at the flip.
type Role string

const (
	// RoleDBTable marks a type materialized as a relational table.
	RoleDBTable Role = "DBTable"

	// RoleAPIView marks a type returned by API operations.
	RoleAPIView Role = "APIView"

	// RoleAPIInput marks a type accepted as an API operation input.
	RoleAPIInput Role = "APIInput"

	// RoleEmbeddedStruct marks a type embedded in other types (no table, no route).
	RoleEmbeddedStruct Role = "EmbeddedStruct"

	// RoleAPIOperationSet marks a class declaring a set of API operations.
	RoleAPIOperationSet Role = "APIOperationSet"

	// RoleTrait marks a trait declaration (marker or configurable).
	RoleTrait Role = "Trait"
)

// String returns the string representation of a Role.
func (r Role) String() string {
	return string(r)
}

// TypeKind is retained for legacy runtime schema payloads.
type TypeKind = Role

const (
	// TypeKindObject is retained for legacy runtime schema payloads.
	TypeKindObject TypeKind = RoleAPIView
	// TypeKindInput is retained for legacy runtime schema payloads.
	TypeKindInput TypeKind = RoleAPIInput
)

// TypeDef is a format-agnostic representation of a named type.
//
// In TypeScript: an exported, decorated class declaration.
// In JSON/YAML: an object using these field names verbatim.
type TypeDef struct {
	// Name is the type name.
	Name string `json:"name" yaml:"name"`

	// Owner is the source schema file path this type was defined in.
	Owner string `json:"owner,omitempty" yaml:"owner,omitempty"`

	// Description is the human-readable description.
	Description string `json:"description,omitempty" yaml:"description,omitempty"`

	// Comment stores the node-attached comment for the type declaration.
	Comment string `json:"comment,omitempty" yaml:"comment,omitempty"`

	// Role classifies what this type is for. Generators key off Role.
	Role Role `json:"role" yaml:"role"`

	// Kind is retained for legacy runtime schema payloads.
	Kind TypeKind `json:"kind,omitempty" yaml:"kind,omitempty"`

	// Extends is the single base-class name this type inherits fields from.
	// Inheritance is pre-flattened: Fields already includes inherited entries
	// with [FieldDef.InheritedFrom] set. Empty means no base class.
	Extends string `json:"extends,omitempty" yaml:"extends,omitempty"`

	// Implements lists the marker and configurable traits implemented by this type.
	Implements []TraitRef `json:"implements,omitempty" yaml:"implements,omitempty"`

	// Behaviors lists the behaviors this type composes, in the order their
	// checks run. A trait's fields are copied onto a type when it is read;
	// a type-anchored behavior adds fields, operations, checks and storage
	// when an engine runs the schema, and a field-anchored one adds its
	// fields as columns the loader appends to Fields (D103). See
	// [BehaviorRef].
	Behaviors []BehaviorRef `json:"behaviors,omitempty" yaml:"behaviors,omitempty"`

	// Bundles lists the bundles this table implements, in the order its
	// schema names them (D103, step 5): each presets the wiring of existing
	// behaviors, which the loader adds to Behaviors after the table's own
	// uses, each marked with the bundle ([BehaviorRef.Bundle]). See
	// [BundleRef].
	Bundles []BundleRef `json:"bundles,omitempty" yaml:"bundles,omitempty"`

	// Display is what a UI reads to render the type's instances, declared
	// with @display: what to call one and many, the title field, the
	// summary fields and the labels of its Workflow's states and
	// transitions. Nil when the type declares none. See [TypeDisplay].
	Display *TypeDisplay `json:"display,omitempty" yaml:"display,omitempty"`

	// RawHeritage records the heritage clauses as written, before flattening.
	// Every reader records this unconditionally: recording is cheap at walk
	// time and unrecoverable later. Flattened Fields remain the canonical
	// surface generators consume; structure-preserving generators (Go
	// interfaces from traits, TS class hierarchies) read RawHeritage.
	RawHeritage *RawHeritage `json:"rawHeritage,omitempty" yaml:"rawHeritage,omitempty"`

	// IsTrait is true if this type is itself a trait declaration.
	IsTrait bool `json:"isTrait,omitempty" yaml:"isTrait,omitempty"`

	// TraitConfig is the configurable-trait Config schema, when the trait is
	// generic. Nil for marker traits and non-trait types.
	TraitConfig *TraitConfigSchema `json:"traitConfig,omitempty" yaml:"traitConfig,omitempty"`

	// Source is the @source(...) cross-layer linkage for verified projections.
	// Nil when the type is not a projection of another service's type.
	Source *SourceRef `json:"source,omitempty" yaml:"source,omitempty"`

	// Fields lists all fields in declaration order, including pre-flattened
	// inherited fields.
	Fields []*FieldDef `json:"fields,omitempty" yaml:"fields,omitempty"`

	// Indexes lists database indexes defined on this type.
	Indexes []IndexDef `json:"indexes,omitempty" yaml:"indexes,omitempty"`

	// RawSQL lists the raw SQL the DB service declares on this type
	// (@rawSql, D83). A piece belongs to the service, not the table: the
	// type is only where it is written.
	RawSQL []RawSQLDef `json:"rawSql,omitempty" yaml:"rawSql,omitempty"`

	// JsonField marks this type as a JSON-only payload that should not be
	// materialized as a relational table.
	JsonField bool `json:"jsonField,omitempty" yaml:"jsonField,omitempty"`

	// Block marks a DB service's class as a block a RichText field may hold,
	// from @block({ content }) (#1348): the class's fields are the block's
	// attributes. The loader makes the class a JSON shape. Nil for every
	// other type. See [BlockDef].
	Block *BlockDef `json:"block,omitempty" yaml:"block,omitempty"`

	// SQLName is the table a DB table type is stored in, from
	// @table("name") (D85). Empty means the type's name in snake case.
	SQLName string `json:"sqlName,omitempty" yaml:"sqlName,omitempty"`

	// StrictJSON (@strictJSON) makes every generated decoder of this type,
	// in Go, TypeScript, Python and Rust, reject a key the type does not
	// declare and a required field that is absent or null. It applies to
	// this object only; a nested object type opts in on its own.
	StrictJSON bool `json:"strictJSON,omitempty" yaml:"strictJSON,omitempty"`

	// AllowUnknownFields (@allowUnknownFields) makes every decoder of this
	// type, in Go, TypeScript, Python and Rust, the servers' input decoding
	// and the schema runtimes' strict parse, accept a key the type does not
	// declare and drop it, wherever the type is decoded: as an operation's
	// input or nested in another type. The declared keys are checked as
	// before. A type is never both this and StrictJSON or
	// DenyUnknownFields (D87).
	AllowUnknownFields bool `json:"allowUnknownFields,omitempty" yaml:"allowUnknownFields,omitempty"`

	// Versioned marks a DB table for generated history tracking.
	Versioned bool `json:"versioned,omitempty" yaml:"versioned,omitempty"`

	// VersionedConfig carries optional history table lifecycle controls.
	// Nil means @versioned was used with the default append-only behavior.
	VersionedConfig *VersionedConfig `json:"versionedConfig,omitempty" yaml:"versionedConfig,omitempty"`

	// Optimistic (@optimistic) gives a DB table the _version column, the
	// BEFORE UPDATE trigger that bumps it and the fenced writes
	// UpdateOneIfVersion and DeleteOneIfVersion, with no history. Versioned
	// implies it, so a type never carries both. The loader sets it on a
	// table that composes a field-anchored behavior and is not Versioned:
	// _version is the version the core's change sets hold each row to
	// (D103).
	Optimistic bool `json:"optimistic,omitempty" yaml:"optimistic,omitempty"`

	// EnvVars indicates this type provides environment variable configuration.
	EnvVars bool `json:"envVars,omitempty" yaml:"envVars,omitempty"`

	// ProviderSlots are the @providers declaration of an API's @envVars
	// class (D159): each config field whose value, per environment, names
	// the runtime provider that serves it, by field, with the runtime
	// interface the provider implements (RuntimeChannel, ...). The
	// provider reads its own settings from the fields named after the slot
	// (ProviderConfigField). Nil for every other type.
	ProviderSlots map[string]string `json:"providerSlots,omitempty" yaml:"providerSlots,omitempty"`

	// DenyUnknownFields (@denyUnknownFields) makes the generated Rust serde
	// deserializer reject a payload key the type does not declare instead of
	// dropping it. Opt-in per type: a strict decoder suits a closed wire
	// contract and breaks a payload that must survive a newer producer.
	DenyUnknownFields bool `json:"denyUnknownFields,omitempty" yaml:"denyUnknownFields,omitempty"`

	// VersionGraph marks the root of a version graph (@versionGraph). Nil
	// for every other type. See [VersionGraphConfig].
	VersionGraph *VersionGraphConfig `json:"versionGraph,omitempty" yaml:"versionGraph,omitempty"`

	// GraphMember marks an entity kind of a version graph (@graphMember).
	// Nil for every other type. See [GraphMemberConfig].
	GraphMember *GraphMemberConfig `json:"graphMember,omitempty" yaml:"graphMember,omitempty"`

	// ReleasedOf names the graph member whose released rows this table
	// holds (D139): the table the loader adds for a member with
	// @graphMember({ released: true }). The graph's Release owns its rows,
	// so the ORMs read it and write nothing to it. Empty for every other
	// type. It is not part of the data forms: the expansion adds it.
	ReleasedOf string `json:"releasedOf,omitempty" yaml:"releasedOf,omitempty" jsonschema:"-"`

	// User marks the DB table whose rows are the project's users, the core
	// User trait (D50). Nil for every other type. See [UserTrait].
	User *UserTrait `json:"user,omitempty" yaml:"user,omitempty"`

	// UserRole marks the DB table whose rows are roles, the core UserRole
	// trait (D50). Nil for every other type. See [UserRoleTrait].
	UserRole *UserRoleTrait `json:"userRole,omitempty" yaml:"userRole,omitempty"`

	// IdempotencyKeys marks the DB table that keeps the keys of the
	// @idempotent operations of the APIs over the database (D140): the one
	// reserved class, `implements IdempotencyKeys`, whose key and fields
	// the loader adds. Nil for every other type. See
	// [IdempotencyKeysTrait].
	IdempotencyKeys *IdempotencyKeysTrait `json:"idempotencyKeys,omitempty" yaml:"idempotencyKeys,omitempty"`

	// SeedRoles are the roles a UserRole table's @seedRoles declares (D88),
	// which create.sql inserts and a migration plan keeps in step. Empty
	// for every other type. See [RoleSeed].
	SeedRoles []*RoleSeed `json:"seedRoles,omitempty" yaml:"seedRoles,omitempty"`

	// SeedRows are the rows a DB table's @seedRows declares (#625, #667),
	// which create.sql inserts and a migration plan inserts when new. Nil
	// for every other type. See [SeedRows].
	SeedRows *SeedRows `json:"seedRows,omitempty" yaml:"seedRows,omitempty"`

	// Mergeable marks a DB table whose repository folds one row into
	// another, the core Mergeable trait (D147): mergeInto repoints every
	// relation of the schema that references the row merged away, deletes
	// the rows a unique index would refuse, and deletes that row. False for
	// every other type.
	Mergeable bool `json:"mergeable,omitempty" yaml:"mergeable,omitempty"`

	// Origin names the declaration the loader expanded this type from:
	// [OriginVersionGraph] for the graph tables a version graph adds, and
	// [OriginBehavior] for the sub-tables and queues a table's behaviors
	// add (D103). Empty for every authored type. The data forms have no
	// key for it.
	Origin string `json:"origin,omitempty" yaml:"origin,omitempty" jsonschema:"-"`

	// BehaviorTable marks a sub-table the loader adds for a use's declared
	// table (D103): a child table of the row, which only the behavior's
	// operations write, and for which no repository is generated. Nil for
	// every other type. See [BehaviorTable].
	BehaviorTable *BehaviorTable `json:"behaviorTable,omitempty" yaml:"behaviorTable,omitempty" jsonschema:"-"`

	// BehaviorQueue marks the queue the loader adds for a table whose
	// behaviors arm deadlines (D103). Nil for every other type. See
	// [BehaviorQueue].
	BehaviorQueue *BehaviorQueue `json:"behaviorQueue,omitempty" yaml:"behaviorQueue,omitempty" jsonschema:"-"`

	// Projection is the @projection declaration of a RoleProjection type: the
	// view's address, the table it reads and the tables it joins, its row
	// rules and its collapse. Fields are the view's columns. Nil for every
	// other role. See [ProjectionDef].
	Projection *ProjectionDef `json:"projection,omitempty" yaml:"projection,omitempty"`

	// Queue is the @queue declaration of a DB schema's message class: the
	// class is the queue's message, and sqlgen writes the queue's table
	// (D53). Its role is RoleEmbeddedStruct. Nil for every other type. See
	// [QueueDef].
	Queue *QueueDef `json:"queue,omitempty" yaml:"queue,omitempty"`

	// EnqueueOnChange are the @enqueueOnChange declarations of a DB table:
	// each a trigger that enqueues a message of a queue of the schema after
	// a write to the table's rows (D80), at most one per queue. Empty for
	// every other type. See [EnqueueOnChange].
	EnqueueOnChange []*EnqueueOnChange `json:"enqueueOnChange,omitempty" yaml:"enqueueOnChange,omitempty"`

	// NotifyChanges is the @notifyChanges declaration of a DB table (#696):
	// a Postgres trigger that emits a pg_notify change notice after each
	// insert, update, or delete so @subscribable API read operations wake up.
	// Nil for every other type. See [NotifyChangesDef].
	NotifyChanges *NotifyChangesDef `json:"notifyChanges,omitempty" yaml:"notifyChanges,omitempty"`

	// Checks are the @check declarations of the type: each what must be
	// true of one whole value, across its fields. The loader adds those of
	// a class the type extends, and of the class a @source view or input is
	// made of when it holds every field a check reads. Empty for every
	// other type. See [CheckDef].
	Checks []*CheckDef `json:"checks,omitempty" yaml:"checks,omitempty"`

	// StateMachines are the @stateMachine declarations of the type (D118):
	// each the moves one enum field may make, at most one per field. A
	// type of any schema kind may declare them; a DB table also gets a
	// guard that refuses every other move. Empty for every other type.
	// See [StateMachine].
	StateMachines []*StateMachine `json:"stateMachines,omitempty" yaml:"stateMachines,omitempty"`

	// Fences are the @fenced declarations of a DB table (D119): each an
	// integer field every write the fence covers advances by one, which a
	// trigger holds every writer to and the generated repositories do
	// themselves. A table has several only when each lists the fields it
	// covers. Empty for every other type. See [Fence].
	Fences []*Fence `json:"fences,omitempty" yaml:"fences,omitempty"`

	// Audience is the @audience declaration of a DB table (D156): who may
	// see each row, and what an agent run may do with it. Nil for every
	// other type. See [AudienceDef].
	Audience *AudienceDef `json:"audience,omitempty" yaml:"audience,omitempty"`

	// Classification is the @classification declaration of a DB table (#924):
	// an ordered confidentiality policy level attached to each row for agent
	// information-flow control. Nil for every other type. See [ClassificationDef].
	Classification *ClassificationDef `json:"classification,omitempty" yaml:"classification,omitempty"`

	// AccessGrants marks the DB class that is the table of grants (D156),
	// and AccessLog the one that is the access log; the loader fills
	// their fields. Nil for every other type.
	AccessGrants *AccessGrantsDef `json:"accessGrants,omitempty" yaml:"accessGrants,omitempty"`
	AccessLog    *AccessLogDef    `json:"accessLog,omitempty" yaml:"accessLog,omitempty"`

	// AuditChain marks a DB table as a tamper-evident, append-only hash-chained
	// audit log (#925). Nil for every other type.
	AuditChain *AuditChainDef `json:"auditChain,omitempty" yaml:"auditChain,omitempty"`

	// DecisionReceipt marks an append-only decision receipt table expanded for
	// Approvals or @versionGraph releases (#925). Set by the loader.
	DecisionReceipt *DecisionReceiptDef `json:"decisionReceipt,omitempty" yaml:"decisionReceipt,omitempty" jsonschema:"-"`

	// Team marks the DB table whose rows are teams an audience may name
	// (#735), and TeamMembers the class that is their membership, whose
	// fields the loader fills. Nil for every other type.
	Team        *TeamDef        `json:"team,omitempty" yaml:"team,omitempty"`
	TeamMembers *TeamMembersDef `json:"teamMembers,omitempty" yaml:"teamMembers,omitempty"`

	// Tenant marks the DB table whose rows are tenants (#923), TenantMembers
	// marks their membership table, TenantScoped marks a row-level
	// tenant-scoped table, and TenantGlobal marks an explicitly global table.
	Tenant        *TenantDef        `json:"tenant,omitempty" yaml:"tenant,omitempty"`
	TenantMembers *TenantMembersDef `json:"tenantMembers,omitempty" yaml:"tenantMembers,omitempty"`
	TenantScoped  bool              `json:"tenantScoped,omitempty" yaml:"tenantScoped,omitempty"`
	TenantGlobal  bool              `json:"tenantGlobal,omitempty" yaml:"tenantGlobal,omitempty"`

	// ErasureRoot is the @erasureRoot declaration of a DB table (#926):
	// the table's rows are roots an erasure request deletes with every
	// row, object, search entry and memory-store key they reach. Nil for
	// every other type. See [ErasureRootDef].
	ErasureRoot *ErasureRootDef `json:"erasureRoot,omitempty" yaml:"erasureRoot,omitempty"`

	// Erasure marks a DB class that is one of the erasure pipeline's
	// tables (#926), whose fields the loader fills. Nil for every other
	// type. See [ErasureDef].
	Erasure *ErasureDef `json:"erasure,omitempty" yaml:"erasure,omitempty"`

	// RowReferences is the @references declaration of a DB table (D154):
	// the rows each row points at, in a sub-table the loader adds. Nil for
	// every other type. See [RowReferencesDef].
	RowReferences *RowReferencesDef `json:"rowReferences,omitempty" yaml:"rowReferences,omitempty"`

	// Attachments is the @attachments declaration of a DB table (D154):
	// the files each row holds in a bucket, in a sub-table the loader
	// adds. Nil for every other type. See [AttachmentsDef].
	Attachments *AttachmentsDef `json:"attachments,omitempty" yaml:"attachments,omitempty"`

	// RowTable marks the sub-table the loader adds for a @references or an
	// @attachments table (D154). Nil for every other type. See [RowTable].
	RowTable *RowTable `json:"rowTable,omitempty" yaml:"rowTable,omitempty" jsonschema:"-"`

	// Events are the @event declarations of a DB table (D153): the events
	// its rows raise, which the notifier routes. See [EventDef].
	Events []*EventDef `json:"events,omitempty" yaml:"events,omitempty"`

	// Notifier marks a DB class that is one of the notifier's tables
	// (D153), and ChannelIdentities the one that is the table of channel
	// identities; the loader fills their fields. Nil for every other type.
	Notifier          *NotifierDef          `json:"notifier,omitempty" yaml:"notifier,omitempty"`
	ChannelIdentities *ChannelIdentitiesDef `json:"channelIdentities,omitempty" yaml:"channelIdentities,omitempty"`

	// ShareLinks marks the DB class that is the table of share links, and
	// Invitations the one of invitations (#1360); the loader fills their
	// fields. Nil for every other type. See [ShareLinksDef] and
	// [InvitationsDef].
	ShareLinks  *ShareLinksDef  `json:"shareLinks,omitempty" yaml:"shareLinks,omitempty"`
	Invitations *InvitationsDef `json:"invitations,omitempty" yaml:"invitations,omitempty"`

	// Mentions is the @mentions declaration of a DB table with a RichText
	// field (#1348): whom its documents mention is told, once. Nil for
	// every other type. See [MentionsDef].
	Mentions *MentionsDef `json:"mentions,omitempty" yaml:"mentions,omitempty"`

	// Moderation marks a DB class that is one of the moderation system's
	// structural tables (#931); the loader fills its fields and indexes.
	// Nil for every other type. See [ModerationDef].
	Moderation *ModerationDef `json:"moderation,omitempty" yaml:"moderation,omitempty"`

	// Agents marks a DB class that is one of the agent orchestration's
	// tables (D158); the loader adds the fields of its part the class does
	// not declare. Nil for every other type. See [AgentsDef].
	Agents *AgentsDef `json:"agents,omitempty" yaml:"agents,omitempty"`

	// Imports marks a DB class that is one of the tables importers keep
	// (@imports("runs"), @imports("lines") or @queue() @imports("work"),
	// #820). The loader fills its fields and indexes. Nil for every other
	// type. See [ImportsDef].
	Imports *ImportsDef `json:"imports,omitempty" yaml:"imports,omitempty"`

	// MCPTasks marks a DB class that is one of the MCP Tasks extension's
	// backing tables (@mcpTasks("tasks") or @queue() @mcpTasks("work"),
	// SEP-2663). The loader fills its fields and indexes. Nil for every other type.
	MCPTasks *MCPTasksDef `json:"mcpTasks,omitempty" yaml:"mcpTasks,omitempty"`

	// MCPEvents marks a DB class that is one of the MCP Events extension's
	// backing tables (@mcpEvents("log"), @mcpEvents("subscriptions"), or
	// @queue() @mcpEvents("deliveries"), SEP-3415). The loader fills its
	// fields and indexes. Nil for every other type.
	MCPEvents *MCPEventsDef `json:"mcpEvents,omitempty" yaml:"mcpEvents,omitempty"`
	// Party marks a DB table whose rows are parties (D157): principals of
	// kind party, outside the User table, that act through grants alone.
	// Nil for every other type. See [PartyDef].
	Party *PartyDef `json:"party,omitempty" yaml:"party,omitempty"`

	// Conversations marks a DB class that is one of the conversations'
	// tables (D157), and RunRequests the @queue class that is the queue of
	// run requests; the loader fills their fields. Nil for every other
	// type.
	Conversations *ConversationsDef `json:"conversations,omitempty" yaml:"conversations,omitempty"`
	RunRequests   *RunRequestsDef   `json:"runRequests,omitempty" yaml:"runRequests,omitempty"`

	// CalendarSources are the @calendarSource declarations of a DB table
	// (D152): the dates of its rows, or the occurrences of its Recurrence,
	// that the calendar read and feed merge across tables. See
	// [CalendarSourceDef].
	CalendarSources []CalendarSourceDef `json:"calendarSources,omitempty" yaml:"calendarSources,omitempty"`

	// Searchable is the @searchable declaration of a DB table (D155): the
	// fields that title its rows and hold their body, which the database's
	// search index holds. Nil for every other type. See [SearchableDef].
	Searchable *SearchableDef `json:"searchable,omitempty" yaml:"searchable,omitempty"`

	// SearchIndex marks the index table the loader adds to a database with
	// a @searchable table (D155), [SearchIndexTypeName], which only the
	// triggers and the runtime's indexing write, and for which no
	// repository is generated.
	SearchIndex bool `json:"searchIndex,omitempty" yaml:"searchIndex,omitempty" jsonschema:"-"`

	// SearchFolds marks a search index whose words fold diacritics
	// (outputs.sql.search.foldDiacritics, #740): on Postgres its GIN
	// expression and a search's query are in [SearchFoldedConfig], and on
	// SQLite its FTS5 table removes diacritics.
	SearchFolds bool `json:"searchFolds,omitempty" yaml:"searchFolds,omitempty" jsonschema:"-"`

	// SearchEnvironment marks a search index whose rows are copied into
	// the environment's index (outputs.sql.search.environment, #740): its
	// tables' triggers enqueue every write of a row, its grants table's
	// trigger enqueues every write of a grant, and its raw SQL makes
	// [SearchEnvironmentSequence].
	SearchEnvironment bool `json:"searchEnvironment,omitempty" yaml:"searchEnvironment,omitempty" jsonschema:"-"`

	// Query is the @query declaration of a RoleQuery type: a named SQL
	// statement of the DB service, with its params and row types (D86).
	// Nil for every other type. See [QueryDef].
	Query *QueryDef `json:"query,omitempty" yaml:"query,omitempty"`

	// Stack, Server, Database, Network and Environment are the declarations of a
	// Stack schema's classes: @stack, @server, @database, @network and @environment
	// (docs/stack-model.md, section 4.1). A class has one of them, and every
	// other type none. [StackOf] assembles them into the schema's [Stack].
	Stack       *StackDecl       `json:"stack,omitempty" yaml:"stack,omitempty"`
	Server      *ServerDecl      `json:"server,omitempty" yaml:"server,omitempty"`
	Database    *DatabaseDecl    `json:"database,omitempty" yaml:"database,omitempty"`
	Network     *NetworkDecl     `json:"network,omitempty" yaml:"network,omitempty"`
	Environment *EnvironmentDecl `json:"environment,omitempty" yaml:"environment,omitempty"`

	// Tasks, Task and TaskFamily are the declarations of a Tasks schema's
	// classes: @tasks, the defaults of the schema's tasks; @task, one unit of
	// work; and @taskFamily, one template expanded over discovered units
	// (D203, amended). Every other type has none. [TasksOf] assembles them
	// into the schema's [Tasks].
	Tasks      *TasksDecl      `json:"tasks,omitempty" yaml:"tasks,omitempty"`
	Task       *TaskDecl       `json:"task,omitempty" yaml:"task,omitempty"`
	TaskFamily *TaskFamilyDecl `json:"taskFamily,omitempty" yaml:"taskFamily,omitempty"`

	// Borrowed names the DB service a type is of when it is another
	// service's than the schema's (#1325): a type a build made, whose table
	// stands in the database a runtime environment publishes types to, and
	// which one of those points at. The type is reduced to what a read of its
	// table needs, and a plan of the schema makes nothing of it. Empty for
	// every other type. It is no part of any form of a schema.
	Borrowed string `json:"-" yaml:"-"`

	// Extensions holds extension decorator data keyed by extension name; see
	// [Schema.Extensions].
	Extensions map[string]json.RawMessage `json:"extensions,omitempty" yaml:"extensions,omitempty"`
}

// VersionedConfig describes optional controls for @versioned history storage.
type VersionedConfig struct {
	// RetentionDays asks generators to emit manual pruning helpers for history
	// rows older than this many days. Nil means no generated retention helper.
	RetentionDays *int `json:"retentionDays,omitempty" yaml:"retentionDays,omitempty"`

	// PartitionBy controls optional history table partitioning. Empty means the
	// default non-partitioned table. "month" means RANGE(recorded_at) partitions.
	PartitionBy string `json:"partitionBy,omitempty" yaml:"partitionBy,omitempty"`

	// PruneKeepReferencedBy excludes history rows whose (key, _version) pair is
	// referenced by another table from the generated prune function, so
	// externally pinned row images survive retention. Empty means the prune
	// function keeps only the latest row per key. Requires RetentionDays.
	//
	// A versioned table can have several independent readers of its historical
	// rows, so this is a list: each entry adds its own exclusion, and declaring
	// a second pin never displaces the first. The TypeScript DSL accepts one
	// reference or an array of them; both land here as a list.
	PruneKeepReferencedBy []*PruneReference `json:"pruneKeepReferencedBy,omitempty" yaml:"pruneKeepReferencedBy,omitempty"`

	// Exclude names fields (schema field names) left out of every history
	// image: the row an INSERT or UPDATE records and a delete's tombstone.
	// The history readers return their zero value. The key cannot be
	// excluded.
	Exclude []string `json:"exclude,omitempty" yaml:"exclude,omitempty"`
}

// PruneReference names the table and columns that pin history rows against
// pruning: a history row is kept while a row exists in Table whose KeyColumn
// equals the history row's key and whose VersionColumn equals its _version.
type PruneReference struct {
	// Table is the referencing table name (snake_case, as in DDL).
	Table string `json:"table" yaml:"table"`

	// KeyColumn is the referencing table's column holding the versioned row key.
	KeyColumn string `json:"keyColumn" yaml:"keyColumn"`

	// VersionColumn is the referencing table's column holding the pinned _version.
	VersionColumn string `json:"versionColumn" yaml:"versionColumn"`

	// Origin is [OriginVersionGraph] for the pin a version graph adds to
	// each member with retentionDays; empty for an authored pin.
	Origin string `json:"origin,omitempty" yaml:"origin,omitempty" jsonschema:"-"`
}

// TraitRef references a trait implemented by a type, with any resolved
// configuration arguments for configurable traits.
type TraitRef struct {
	// Name is the trait name.
	Name string `json:"name" yaml:"name"`

	// ConfigArgs holds the resolved configuration arguments for configurable
	// traits. Nil for marker traits.
	ConfigArgs map[string]any `json:"configArgs,omitempty" yaml:"configArgs,omitempty"`
}

// TraitConfigSchema describes the Config shape a configurable trait declares
// via its `<Config extends TraitConfig>` generic parameter.
type TraitConfigSchema struct {
	// Fields lists the Config schema fields in declaration order.
	Fields []*FieldDef `json:"fields,omitempty" yaml:"fields,omitempty"`
}

// RawHeritage records the heritage clauses as the author wrote them, before
// flattening. Informational for most generators; canonical input for
// structure-preserving ones.
type RawHeritage struct {
	// Extends is the base-class expression with type arguments, as written.
	Extends string `json:"extends,omitempty" yaml:"extends,omitempty"`

	// Implements lists implements clauses in declaration order, with type arguments.
	Implements []string `json:"implements,omitempty" yaml:"implements,omitempty"`
}

// SourceRef is the @source(...) cross-layer linkage: it names the source type
// this type is a verified projection of.
type SourceRef struct {
	// Target is the service-qualified source type name (e.g., "web-db.User").
	Target string `json:"target" yaml:"target"`

	// Virtual lists field names added by the projection that do not exist on
	// the source type.
	Virtual []string `json:"virtual,omitempty" yaml:"virtual,omitempty"`

	// OmittedFromSource lists field names present on the source type but not
	// on this projection.
	OmittedFromSource []string `json:"omittedFromSource,omitempty" yaml:"omittedFromSource,omitempty"`
}

// FieldDef is a format-agnostic representation of a field within a type or
// operation. It captures all decorator metadata: DB decorators (@key,
// @unique, @relation, ...), API decorators (@auth, @requirePermission, ...),
// and general decorators (@secret, @default, ...).
//
// The field name is the JSON name; custom JSON tags are not a feature of the
// schema language.
type FieldDef struct {
	// Name is the field name as declared in the schema.
	Name string `json:"name" yaml:"name"`

	// JSONTag is retained for legacy runtime schema payloads.
	JSONTag string `json:"jsonTag,omitempty" yaml:"jsonTag,omitempty"`

	// Description is the human-readable field description.
	Description string `json:"description,omitempty" yaml:"description,omitempty"`

	// Title is the human-facing label for form rendering (JSON Schema
	// standard `title` key in the legacy form), declared with
	// @docs({ title }). Empty means derive from Name.
	Title string `json:"title,omitempty" yaml:"title,omitempty"`

	// Purpose is longer-form Markdown explaining what the field is for,
	// declared with @purpose (`x-purpose` in the legacy form). Empty means
	// none.
	Purpose string `json:"purpose,omitempty" yaml:"purpose,omitempty"`

	// Placeholder is the input placeholder hint for form rendering
	// (`x-placeholder` in the legacy form). Empty means no hint.
	Placeholder string `json:"placeholder,omitempty" yaml:"placeholder,omitempty"`

	// Comment stores the node-attached comment for the field declaration.
	Comment string `json:"comment,omitempty" yaml:"comment,omitempty"`

	// Docs is the reader-facing documentation of an operation, declared with
	// @docs. Nil on data fields and on operations without @docs.
	Docs *OperationDocs `json:"docs,omitempty" yaml:"docs,omitempty"`

	// MCP is an operation's MCP classification, declared with @mcp. Nil on
	// data fields and on operations without @mcp.
	MCP *OperationMCP `json:"mcp,omitempty" yaml:"mcp,omitempty"`

	// Autonomy is the operation's @autonomy (D158): the class of operation
	// it is to an agent's autonomy policy, and the autonomy an agent has
	// over it when no policy row names it. Nil for an operation that
	// declares none, which an agent's policy reads as an internal write.
	Autonomy *OperationAutonomy `json:"autonomy,omitempty" yaml:"autonomy,omitempty"`

	// Icon names the glyph a UI shows for the field or operation, declared
	// with @icon (`x-icon` in the legacy form). On an operation it is the
	// MCP tool's icon. The core accepts any name; an icon set is an
	// extension's check. Empty means none.
	Icon string `json:"icon,omitempty" yaml:"icon,omitempty"`

	// Display is how a UI renders the field's control, declared with
	// @display on the field (D48, amended): whether its text takes one line
	// or several. Nil on operations, on arguments and on fields without
	// one. See [FieldDisplay].
	Display *FieldDisplay `json:"display,omitempty" yaml:"display,omitempty"`

	// TypeRef references the field's type (scalar, enum, object, etc.).
	TypeRef TypeRef `json:"typeRef" yaml:"typeRef"`

	// Required indicates the field is non-nullable.
	// Fields with AutoGenerated=true are typically not required for input validation.
	Required bool `json:"required,omitempty" yaml:"required,omitempty"`

	// InheritedFrom names the base class or trait that contributed this field.
	// Empty for fields declared directly on the type.
	InheritedFrom string `json:"inheritedFrom,omitempty" yaml:"inheritedFrom,omitempty"`

	// Virtual marks a field added by a @source-decorated projection that does
	// not exist in the source type.
	Virtual bool `json:"virtual,omitempty" yaml:"virtual,omitempty"`

	// SourceMustProject marks a source-side (DB) field that @source
	// projections are expected to carry; a projection omitting it draws a
	// verification warning (@sourceMustProject).
	SourceMustProject bool `json:"sourceMustProject,omitempty" yaml:"sourceMustProject,omitempty"`

	// ProjectedFrom is the alias.field a projection column reads (@column).
	// Empty on a projection column means base.<field name>; meaningless on
	// every other role. See [FieldDef.ProjectionSource].
	ProjectedFrom string `json:"projectedFrom,omitempty" yaml:"projectedFrom,omitempty"`

	// ProjectedFunction is the computed form of @column: the column is the
	// result of a named SQL function over alias.field arguments. Exclusive
	// with ProjectedFrom and valid only on projection columns.
	ProjectedFunction *ProjectionFunctionCall `json:"projectedFunction,omitempty" yaml:"projectedFunction,omitempty"`

	// Default is the default value from @default (nil means no default).
	Default *string `json:"default,omitempty" yaml:"default,omitempty"`

	// PlatformDefault names the composite default attached to this field.
	// The name is the target object type and resolves in this schema or a
	// declared dependency.
	PlatformDefault string `json:"platformDefault,omitempty" yaml:"platformDefault,omitempty"`

	// ValueRules are the field's Validate rules: min, max, minLength,
	// maxLength, listMin, listMax, pattern, precision, scale and dimensions.
	ValueRules `yaml:",inline"`

	// ValidateUploadMaxBytes is the largest multipart upload, in bytes, the
	// generated API accepts for this field (Validate<T, { uploadMaxBytes }>).
	// Only valid on a single file-upload scalar field. Nil keeps the
	// scalar's own upload limit.
	ValidateUploadMaxBytes *int64 `json:"validateUploadMaxBytes,omitempty" yaml:"validateUploadMaxBytes,omitempty"`

	// FileUpload is FileUpload<C> (D81): the field is a file the request
	// sends as a multipart part of its own, named as the field, under the
	// constraints C names. Its TypeRef is string, which every language's
	// types hold it as. Only on a single field of an operation's input
	// type; nil for every other field. A field of a file-upload scalar
	// takes the scalar's FileUpload instead.
	FileUpload *FileUploadConfig `json:"fileUpload,omitempty" yaml:"fileUpload,omitempty"`

	// Arguments lists field arguments (primarily used for operation fields).
	Arguments []*ArgumentDef `json:"arguments,omitempty" yaml:"arguments,omitempty"`

	// Key indicates this field is the primary key (@key).
	Key bool `json:"key,omitempty" yaml:"key,omitempty"`

	// Unique indicates this field has a uniqueness constraint (@unique).
	Unique bool `json:"unique,omitempty" yaml:"unique,omitempty"`

	// AutoGenerated indicates the value is auto-generated by the database
	// (@autoGenerated).
	AutoGenerated bool `json:"autoGenerated,omitempty" yaml:"autoGenerated,omitempty"`

	// UUIDVersion is 7 on an autoGenerated UUID whose new values begin with
	// the time they are made (RFC 9562), so rows made one after the other
	// lie side by side in the key's index. Zero is version 4, all random. It
	// says how a value is made, not what one looks like: a field holds
	// values of any version, and it promises no order.
	//
	// In TypeScript: AutoGenerate<Identity.UUID, { version: 7 }>.
	UUIDVersion int `json:"uuidVersion,omitempty" yaml:"uuidVersion,omitempty" jsonschema:"minimum=7,maximum=7"`

	// SearchField marks this field for inclusion in full-text trigram search
	// (@searchField).
	SearchField bool `json:"searchField,omitempty" yaml:"searchField,omitempty"`

	// JsonField marks object/list payloads to be stored in a single JSON
	// column (@jsonField).
	JsonField bool `json:"jsonField,omitempty" yaml:"jsonField,omitempty"`

	// RichText marks a field that holds a document (RichText<{ blocks }>,
	// #1348): a tree of blocks as ProseMirror writes it in JSON. Its TypeRef
	// is a single [RichTextScalarName]. Nil for every other field. See
	// [RichTextDef].
	RichText *RichTextDef `json:"richText,omitempty" yaml:"richText,omitempty"`

	// Relation defines a foreign key relation to another type (@relation).
	// Nil if the field has no relation.
	Relation *RelationDef `json:"relation,omitempty" yaml:"relation,omitempty"`

	// References is RefersTo (D61): the type whose items the value names,
	// and the operation that lists them. Nil for every other field. See
	// [ReferenceDef] and [ResolveReference].
	References *ReferenceDef `json:"references,omitempty" yaml:"references,omitempty"`

	// HasMany indicates a one-to-many relationship (@hasMany).
	HasMany bool `json:"hasMany,omitempty" yaml:"hasMany,omitempty"`

	// ManyToMany indicates a many-to-many relationship requiring a join table
	// (@manyToMany).
	ManyToMany bool `json:"manyToMany,omitempty" yaml:"manyToMany,omitempty"`

	// Secret marks this field as sensitive data that should not be transmitted
	// to clients (@secret).
	Secret bool `json:"secret,omitempty" yaml:"secret,omitempty"`

	// RequiredNull marks a field that must be present with the JSON null
	// value and no other (RequiredNull). It has no value type: TypeRef is
	// empty, and no wrapper, default or rule applies (D130).
	RequiredNull bool `json:"requiredNull,omitempty" yaml:"requiredNull,omitempty"`

	// WriteNull, OmitEmpty and OrderedKeys are the field's wire rules. Each
	// changes what a generated writer writes for the field and nothing a
	// reader reads. Validate refuses one on a field that cannot carry it.

	// WriteNull marks an optional field that a writer writes as null when
	// it has no value, in place of leaving the key out (@writeNull). A
	// reader reads an absent key and a null the same. Only on an optional
	// field with no default.
	WriteNull bool `json:"writeNull,omitempty" yaml:"writeNull,omitempty"`

	// OmitEmpty marks a list or map field that a writer leaves out when it
	// is empty (@omitEmpty). The field declares the empty default, `[]` or
	// `{}`, so a reader reads the absent key as empty. Only on a required
	// list or map with that default.
	OmitEmpty bool `json:"omitEmpty,omitempty" yaml:"omitEmpty,omitempty"`

	// OrderedKeys marks a map field that a writer writes in key order
	// (@orderedKeys), so the same map always has the same bytes. The Rust
	// type holds it in a BTreeMap. Only on a map.
	OrderedKeys bool `json:"orderedKeys,omitempty" yaml:"orderedKeys,omitempty"`

	// Runtime marks an @envVars field the service reads again while it runs
	// (Runtime<T>): the env loaders hold it in a Live handle whose apply
	// takes a new value with no restart (D129).
	Runtime bool `json:"runtime,omitempty" yaml:"runtime,omitempty"`

	// TemporalFormat declares the wire encoding of a Temporal.DateTime field
	// whose source sends a bare epoch count instead of ISO text
	// (@temporalFormat / x-temporal-format). Values are the epoch units unix,
	// unix_millis, unix_micros and unix_nanos. Empty means ISO text.
	TemporalFormat string `json:"temporalFormat,omitempty" yaml:"temporalFormat,omitempty"`

	// UIHidden marks this field as hidden in UI schema renderers (@uiHidden).
	UIHidden bool `json:"uiHidden,omitempty" yaml:"uiHidden,omitempty"`

	// UIControl names the control a schema form draws for the field in place
	// of the one it picks (@uiControl). Empty means the form picks. One of
	// UIControls.
	UIControl string `json:"uiControl,omitempty" yaml:"uiControl,omitempty"`

	// InternalMetadata marks this field as internal codegen/dispatch metadata
	// (for example, a discriminator on a union variant) rather than
	// user-facing data (@internalMetadata).
	InternalMetadata bool `json:"internalMetadata,omitempty" yaml:"internalMetadata,omitempty"`

	// Auth indicates basic authentication is required to access this
	// field/operation (@auth).
	Auth bool `json:"auth,omitempty" yaml:"auth,omitempty"`

	// Public marks this field/operation as intentionally unauthenticated
	// (@public). Operations with @public are allowed in publicAPIRoutes
	// without @auth or @requirePermission.
	Public bool `json:"public,omitempty" yaml:"public,omitempty"`

	// PublicAllowTenantGlobalDB marks a @publicRoute operation that may open
	// the tenant database outside a tenant scope (#923).
	PublicAllowTenantGlobalDB bool `json:"publicAllowTenantGlobalDb,omitempty" yaml:"publicAllowTenantGlobalDb,omitempty"`

	// LinkAccess is @linkAccess() on a hand-written operation (#1360): a
	// request that carries a share link and no other credential may reach
	// it, as the link.
	LinkAccess bool `json:"linkAccess,omitempty" yaml:"linkAccess,omitempty"`

	// OpenToLinks reports whether such a request may reach the operation
	// though it is no public route (#1360): one with LinkAccess, or one the
	// loader added or serves over a table whose @audience has Links, that
	// writes no row and needs no permission. The loader sets it; the data
	// forms have no key for it. See [FieldDef.AdmitsLink].
	OpenToLinks bool `json:"openToLinks,omitempty" yaml:"openToLinks,omitempty" jsonschema:"-"`

	// Webhook marks an operation a third party calls, not the service's
	// clients (@webhook): a provider such as Stripe or GitHub posts to it
	// from its own servers. No SDK generates a method for it (D28). The
	// servers serve it as any other route; @hmacVerified adds the
	// provider's signature check.
	Webhook bool `json:"webhook,omitempty" yaml:"webhook,omitempty"`

	// HMACVerifiedProvider is the WebhookProviderEnum name from
	// @hmacVerified(provider: ...), or empty.
	HMACVerifiedProvider string `json:"hmacVerifiedProvider,omitempty" yaml:"hmacVerifiedProvider,omitempty"`

	// Encrypted marks this field/operation as requiring encrypted payload
	// transport (@encrypted).
	Encrypted bool `json:"encrypted,omitempty" yaml:"encrypted,omitempty"`

	// EncryptedAtRest marks a DB table field whose column holds ciphertext
	// (Encrypted<T>, D85, #661): the ORMs encrypt it on write and decrypt it on
	// read with the DB service's field keys. It implies Secret. Unrelated
	// to Encrypted, which is a request body's envelope (D20).
	EncryptedAtRest bool `json:"encryptedAtRest,omitempty" yaml:"encryptedAtRest,omitempty"`

	// BlindIndex marks an Encrypted<T> field that keeps a deterministic keyed
	// HMAC-SHA256 digest in a companion `<column>_bidx` indexed column for
	// equality lookups (eq, in, isNull) across key rotations (#661).
	BlindIndex bool `json:"blindIndex,omitempty" yaml:"blindIndex,omitempty"`

	// Decrypted marks a field of a @source view that carries the plaintext
	// of its source's Encrypted<T> field (@decrypted, D85), an opt-in a view
	// needs to hold such a field at all.
	Decrypted bool `json:"decrypted,omitempty" yaml:"decrypted,omitempty"`

	// RevealPermission, on a @decrypted field, is the permission a caller
	// holds to see its value (D156): `@decrypted({ permission })`. A
	// generated operation answers the field masked to a caller without it,
	// and records each value it opens in the access log. Empty, every
	// caller the route admits sees it, as before.
	RevealPermission string `json:"revealPermission,omitempty" yaml:"revealPermission,omitempty"`

	// Computed, on a field of a @source view, names a field of one of its
	// table's behavior uses that the behaviors' core computes at a read
	// (@computed("<use>.<field>"), #812): the use's member, its anchor
	// field or the behavior's storage key for a use the table implements,
	// and the behavior's field, as "rollups.values" or "comments.unread".
	// No column holds it: a generated read and list fill it from the
	// use's view, read through the core as the caller, so a count leaves
	// out the rows the caller may not read. It takes no filter and no
	// sort. Empty for every other field.
	Computed string `json:"computed,omitempty" yaml:"computed,omitempty"`

	// SQLName is the column a DB table field is stored in, from
	// @column("name") (D85): a to-one relation's foreign key column itself.
	// Empty means the field's name in snake case (with _id for a relation).
	SQLName string `json:"sqlName,omitempty" yaml:"sqlName,omitempty"`

	// Halfvec stores a DB table's or queue's Embedding.Vector field with
	// dimensions in pgvector's halfvec(n), half-precision floats, in place
	// of vector(n) (@halfvec, #662): half the storage, and a vector index
	// over it takes up to 4000 dimensions, with the halfvec_*_ops operator
	// classes. A list of such vectors is halfvec(n)[].
	Halfvec bool `json:"halfvec,omitempty" yaml:"halfvec,omitempty"`

	// Filter is FilterBy (D106): the filters the operation's list takes,
	// its argument's name and the fields a caller may filter by. Nil for
	// every other operation and for data fields. See [OperationFilter].
	Filter *OperationFilter `json:"filter,omitempty" yaml:"filter,omitempty"`

	// Page is @paginated (D60): the operation's list result pages by an
	// opaque cursor. Nil for every other operation and for data fields.
	Page *OperationPage `json:"page,omitempty" yaml:"page,omitempty"`

	// RequireOwnership indicates the user can only access their own data
	// (@requireOwnership).
	RequireOwnership bool `json:"requireOwnership,omitempty" yaml:"requireOwnership,omitempty"`

	// Permissions lists required permissions for accessing this
	// field/operation (@requirePermission).
	Permissions []string `json:"permissions,omitempty" yaml:"permissions,omitempty"`

	// ServiceCallers is the operation's own service clause (@requireService
	// or @allowService): which calling services it admits beside the end
	// user. It replaces the operation set's; nil means the operation takes
	// the set's (see [EffectiveServiceCallers]).
	ServiceCallers *ServiceCallers `json:"serviceCallers,omitempty" yaml:"serviceCallers,omitempty"`

	// IdentityOperation names the user model's operation (D50) the loader
	// expanded this operation from, one of the IdentityOp constants: a
	// server routes it to its runtime's identity package. Empty for every
	// authored operation. The data forms have no key for it.
	IdentityOperation string `json:"identityOperation,omitempty" yaml:"identityOperation,omitempty" jsonschema:"-"`

	// BehaviorOperation marks an operation the loader added for a
	// @behaviorOperations set (D103): a server routes it to a generated
	// handler that runs it through the behaviors' core. Nil for every
	// authored operation. The data forms have no key for it. See
	// [BehaviorOperation].
	BehaviorOperation *BehaviorOperation `json:"behaviorOperation,omitempty" yaml:"behaviorOperation,omitempty" jsonschema:"-"`

	// GraphOperation marks an operation the loader added for a
	// @graphOperations set (D138): a server whose generator writes graph
	// handlers routes it to one that runs it through the graph's facade.
	// Nil for every authored operation. The data forms have no key for
	// it. See [GraphOperation].
	GraphOperation *GraphOperation `json:"graphOperation,omitempty" yaml:"graphOperation,omitempty" jsonschema:"-"`

	// RowFeatureOperation marks an operation the loader added for a
	// @rowFeatureOperations set (#723, D154): a server routes it to a
	// generated handler that runs it through the database's references
	// and attachments. Nil for every authored operation. The data forms
	// have no key for it. See [RowFeatureOperation].
	RowFeatureOperation *RowFeatureOperation `json:"rowFeatureOperation,omitempty" yaml:"rowFeatureOperation,omitempty" jsonschema:"-"`

	// TriageOperation marks an operation the loader added for a
	// @triageOperations set (#746, D157): a TypeScript server routes it to
	// a generated handler that runs it through the inbound path. Nil for
	// every authored operation. The data forms have no key for it. See
	// [TriageOperation].
	TriageOperation *TriageOperation `json:"triageOperation,omitempty" yaml:"triageOperation,omitempty" jsonschema:"-"`

	// AccessGrantsOperation marks the operation the loader added for an
	// @accessGrantsOperations set (#735): a server routes it to a
	// generated handler that lists the active grants the caller may see.
	// Nil for every authored operation. The data forms have no key for it.
	// See [AccessGrantsOperation].
	AccessGrantsOperation *AccessGrantsOperation `json:"accessGrantsOperation,omitempty" yaml:"accessGrantsOperation,omitempty" jsonschema:"-"`

	// ShareLinkOperation marks an operation the loader added for a
	// @shareLinkOperations set, and InvitationOperation one it added for an
	// @invitationOperations set (#1360): a server routes it to a generated
	// handler. Nil for every authored operation. The data forms have no key
	// for them. See [ShareLinkOperation] and [InvitationOperation].
	ShareLinkOperation  *ShareLinkOperation  `json:"shareLinkOperation,omitempty" yaml:"shareLinkOperation,omitempty" jsonschema:"-"`
	InvitationOperation *InvitationOperation `json:"invitationOperation,omitempty" yaml:"invitationOperation,omitempty" jsonschema:"-"`

	// ErasureOperation marks an operation the loader added for an
	// @erasureOperations set (#926): a server routes it to the runtime's
	// erasure engine. Nil for every authored operation. The data forms
	// have no key for it. See [ErasureOperation].
	ErasureOperation *ErasureOperation `json:"erasureOperation,omitempty" yaml:"erasureOperation,omitempty" jsonschema:"-"`

	// ModerationOperation marks an operation the loader added for a
	// @moderationOperations set (#931): a server routes it to a generated
	// handler that runs it through the moderation runtime. Nil for every
	// authored operation. The data forms have no key for it. See
	// [ModerationOperation].
	ModerationOperation *ModerationOperation `json:"moderationOperation,omitempty" yaml:"moderationOperation,omitempty" jsonschema:"-"`

	// WebhookEndpointOperation marks an operation the loader added for a
	// @webhookEndpointOperations set (#821): a server routes it to the
	// runtime's webhook endpoints. Nil for every authored operation. The data
	// forms have no key for it. See [WebhookEndpointOperation].
	WebhookEndpointOperation *WebhookEndpointOperation `json:"webhookEndpointOperation,omitempty" yaml:"webhookEndpointOperation,omitempty" jsonschema:"-"`

	// TableOperation is @tableOperation (D106): the operation reads or
	// writes one table through its @source views, with a handler the build
	// writes and no implementation method. Nil for every other operation.
	// See [TableOperation].
	TableOperation *TableOperation `json:"tableOperation,omitempty" yaml:"tableOperation,omitempty"`

	// BatchOperation marks an operation the loader added for the batch
	// option of a @tableOperation or a @behaviorOperations set (#819): a
	// server routes it to a generated handler that runs the operation it
	// names once for each id, in one transaction. Nil for every authored
	// operation. The data forms have no key for it. See [BatchOperation].
	BatchOperation *BatchOperation `json:"batchOperation,omitempty" yaml:"batchOperation,omitempty" jsonschema:"-"`

	// ExportOperation marks an operation the loader added for the export
	// option of a list's @tableOperation (#820): a server routes it to a
	// generated handler that streams the list's rows. Nil for every
	// authored operation. The data forms have no key for it. See
	// [ExportOperation].
	ExportOperation *ExportOperation `json:"exportOperation,omitempty" yaml:"exportOperation,omitempty" jsonschema:"-"`

	// ImportOperation marks an operation the loader added for an @importer
	// class (#820) that no table operation serves: a server routes it to the
	// runtime's importer. Nil for every authored operation. The data forms
	// have no key for it. See [ImportOperation].
	ImportOperation *ImportOperation `json:"importOperation,omitempty" yaml:"importOperation,omitempty" jsonschema:"-"`

	// HTTPMethod is the explicit HTTP method for operation fields
	// ("GET", "POST", "PUT", "PATCH", "DELETE"). There is no
	// Queries-versus-Mutations default inference in v2: every operation
	// carries its method. Empty for non-operation fields.
	HTTPMethod string `json:"httpMethod,omitempty" yaml:"httpMethod,omitempty"`

	// RestMethod is retained for legacy runtime schema payloads.
	RestMethod string `json:"restMethod,omitempty" yaml:"restMethod,omitempty"`

	// RestPath overrides the auto-generated REST path segment for this
	// operation (@restPath).
	RestPath string `json:"restPath,omitempty" yaml:"restPath,omitempty"`

	// ParamType controls how arguments are mapped to REST parameters.
	// Value "query" means URL query string instead of path parameter (@query).
	ParamType string `json:"paramType,omitempty" yaml:"paramType,omitempty"`

	// HTTPBinaryStream configures an HTTP response as a binary stream with
	// explicit content type and optional response headers that must be
	// available at stream start (@httpBinaryStream).
	HTTPBinaryStream *HTTPBinaryStreamDef `json:"httpBinaryStream,omitempty" yaml:"httpBinaryStream,omitempty"`

	// FileDownload is a FileDownload<C> result (D81): the operation answers
	// a file, not the JSON envelope, of the media type C names, offered
	// under a filename in Content-Disposition. Its TypeRef names no type.
	// Nil for every other operation and for data fields.
	FileDownload *FileDownloadDef `json:"fileDownload,omitempty" yaml:"fileDownload,omitempty"`

	// ManualRouteRegistration marks an operation that should be registered
	// manually instead of the generated route registration chain
	// (@manualRouteRegistration).
	ManualRouteRegistration bool `json:"manualRouteRegistration,omitempty" yaml:"manualRouteRegistration,omitempty"`

	// Middleware holds field-level middleware overrides (nil means inherit
	// from the OperationSet).
	Middleware *MiddlewareConfig `json:"middleware,omitempty" yaml:"middleware,omitempty"`

	// Idempotent is an operation's @idempotent (D140): a call that sends
	// an Idempotency-Key runs once per key, and a repeat is answered what
	// the first one was. Nil for every other operation and for data
	// fields.
	Idempotent *IdempotentConfig `json:"idempotent,omitempty" yaml:"idempotent,omitempty"`

	// Subscribable is @subscribable on an API GET read operation (#696):
	// when a caller sends Accept: text/event-stream, the server opens an SSE
	// stream and pushes updated results when watched tables notify of changes.
	// Nil for every other operation and for data fields.
	Subscribable *SubscribableConfig `json:"subscribable,omitempty" yaml:"subscribable,omitempty"`

	// MCPEvent is @mcpEvent({...}) on a method of an @mcpEvents API operation
	// set (SEP-3415): projects a DB @event into an MCP event feed with typed
	// filter inputSchema and view payloadSchema.
	MCPEvent *MCPEventConfig `json:"mcpEvent,omitempty" yaml:"mcpEvent,omitempty"`

	// ConflictUnit is the merge unit of a graph member's field
	// (@conflictUnit): one of the ConflictUnit* strategies. Empty means
	// [ConflictUnitAtomic].
	ConflictUnit string `json:"conflictUnit,omitempty" yaml:"conflictUnit,omitempty"`

	// Origin is [OriginVersionGraph] for a field a version graph adds to a
	// member type; empty for every authored field.
	Origin string `json:"origin,omitempty" yaml:"origin,omitempty" jsonschema:"-"`

	// Behavior marks a field a behavior owns (D103): a column the loader
	// adds for a field-anchored use's declared field, which only the
	// behavior's operations change. Nil for every other field, and for
	// every field a reader writes; the data forms have no key for it. See
	// [FieldBehavior].
	Behavior *FieldBehavior `json:"behavior,omitempty" yaml:"behavior,omitempty" jsonschema:"-"`

	// DistinctNull marks an optional field whose null is a state of its own,
	// not its type's zero value. The Go generators, which render an optional
	// integer scalar with a declared default as a plain value that reads null
	// back as zero, give it a pointer: nil is null and zero is zero. An
	// optional integer scalar without a default is a pointer anyway. Only the
	// version-graph expansion sets it; no authoring form declares it.
	DistinctNull bool `json:"distinctNull,omitempty" yaml:"distinctNull,omitempty" jsonschema:"-"`

	// TakesNull marks an optional member of a request's body whose null is
	// a value of its own, apart from absent (#1260): a parameter of a
	// behavior operation whose schema admits null, and a member of an
	// update's or a restore's body whose column may be null, which null
	// clears and absent leaves as it is. The generated types hold the three
	// apart, so an SDK sends a null it is given. A class that an operation
	// also answers is not marked, since a reader of an answer has no use for
	// three states. The loader sets it; the data forms have no key for it.
	TakesNull bool `json:"takesNull,omitempty" yaml:"takesNull,omitempty" jsonschema:"-"`

	// Extensions holds extension decorator data keyed by extension name; see
	// [Schema.Extensions]. Operations are FieldDefs, so this is also the
	// slot for operation-level extension decorators.
	Extensions map[string]json.RawMessage `json:"extensions,omitempty" yaml:"extensions,omitempty"`
}

// HTTPBinaryStreamDef describes binary HTTP streaming response metadata for operations.
type HTTPBinaryStreamDef struct {
	// ContentType is the response Content-Type header value (for example,
	// "application/vnd.apache.arrow.stream").
	ContentType string `json:"contentType" yaml:"contentType"`

	// ResponseHeaders lists additional response headers that should be emitted
	// when the stream starts (for example, "X-Query-Id").
	ResponseHeaders []string `json:"responseHeaders,omitempty" yaml:"responseHeaders,omitempty"`
}

// TypeRef represents a reference to a named type with array and map metadata.
//
// Element nullability is expressed at the type level via Nullable<T> in the
// authoring formats; the IR does not carry a separate element-non-null flag.
type TypeRef struct {
	// Name is the base type name (scalar, enum, object type, union, etc.).
	Name string `json:"name" yaml:"name"`

	// IsArray indicates this is a list/array type.
	IsArray bool `json:"isArray,omitempty" yaml:"isArray,omitempty"`

	// IsArrayOfArrays marks T[][]: each element of the outer list is a list
	// of Name. It requires IsArray and is not valid with IsMap; nesting stops
	// at two levels. An inner list is never null and may be empty. List
	// bounds (ValidateListMin, ValidateListMax) apply to the outer list;
	// every other constraint applies to each innermost element.
	IsArrayOfArrays bool `json:"isArrayOfArrays,omitempty" yaml:"isArrayOfArrays,omitempty"`

	// ElemNonNull is retained for legacy runtime schema payloads.
	ElemNonNull bool `json:"elemNonNull,omitempty" yaml:"elemNonNull,omitempty"`

	// IsMap indicates this is a map/dictionary type with string keys.
	// When true, Name is the map value type and IsArray applies to that value.
	// IsMap and IsArray can both be true to represent Map<string, ValueType[]>.
	IsMap bool `json:"isMap,omitempty" yaml:"isMap,omitempty"`
}

// ArrayDepth is the list nesting of the reference: 0 for T, 1 for T[] and 2
// for T[][]. For a map it is the nesting of the value type.
func (t TypeRef) ArrayDepth() int {
	switch {
	case t.IsArrayOfArrays:
		return 2
	case t.IsArray:
		return 1
	}
	return 0
}

// IndexDef represents a database index on a type.
type IndexDef struct {
	// Keys are the index's keys, in its order: each a field, in ascending
	// or descending order, or an expression over the table's columns.
	Keys []IndexKey `json:"keys" yaml:"keys"`

	// Unique controls whether the index is unique.
	Unique bool `json:"unique,omitempty" yaml:"unique,omitempty"`

	// NullsNotDistinct makes nulls collide in a unique index: two rows whose
	// keys are both null conflict, as Postgres's NULLS NOT DISTINCT does. It
	// needs Unique, and the sqlite dialect refuses it (D125).
	NullsNotDistinct bool `json:"nullsNotDistinct,omitempty" yaml:"nullsNotDistinct,omitempty"`

	// Name is an optional purpose token used to build {idx|uq}_{table}_{name}.
	Name string `json:"name,omitempty" yaml:"name,omitempty"`

	// Method is the index's access method (D83): btree, gin, gist, brin,
	// hnsw or ivfflat. Empty picks one from the key columns' types: GIST for
	// ltree and geometric types, GIN for JSONB, arrays and tsvector, else
	// BTREE.
	Method string `json:"method,omitempty" yaml:"method,omitempty"`

	// Ops is the operator class every key is indexed with ("gin_trgm_ops",
	// "text_pattern_ops"). Empty is the method's default for each column. An
	// expression's key may name one of its own instead (IndexKey.Ops).
	Ops string `json:"ops,omitempty" yaml:"ops,omitempty"`

	// Where makes the index partial: a raw SQL predicate, without WHERE, over
	// the table's column names.
	Where string `json:"where,omitempty" yaml:"where,omitempty"`

	// Include lists fields whose values the index keeps beside its keys, so
	// that a read of these alone takes them from the index. They take no
	// part in its order, or in what a unique index holds apart.
	Include []string `json:"include,omitempty" yaml:"include,omitempty" jsonschema:"minItems=1,uniqueItems=true"`

	// IncludeDeleted makes a unique index of a table with deletedAt hold the
	// deleted rows too, so that no other row takes the value of one. Without
	// it the index holds the live rows alone.
	IncludeDeleted bool `json:"includeDeleted,omitempty" yaml:"includeDeleted,omitempty"`

	// Concurrently false builds the index, on a table a migration plan does
	// not create, inside the plan step's transaction, which blocks writes to
	// the table while it builds. Nil or true builds it concurrently.
	Concurrently *bool `json:"concurrently,omitempty" yaml:"concurrently,omitempty"`

	// M and EFConstruction are an hnsw index's build parameters (D84),
	// pgvector's m and ef_construction: the links each vector keeps to its
	// neighbours, and the candidates a build weighs for them. Lists is an
	// ivfflat index's, the lists it divides the vectors into. Nil keeps
	// pgvector's default.
	M              *int `json:"m,omitempty" yaml:"m,omitempty"`
	EFConstruction *int `json:"efConstruction,omitempty" yaml:"efConstruction,omitempty"`
	Lists          *int `json:"lists,omitempty" yaml:"lists,omitempty"`

	// Origin is [OriginVersionGraph] for an index a version graph adds;
	// empty for an authored index.
	Origin string `json:"origin,omitempty" yaml:"origin,omitempty" jsonschema:"-"`
}

// Index access methods (IndexDef.Method).
const (
	IndexMethodBTree   = "btree"
	IndexMethodGIN     = "gin"
	IndexMethodGIST    = "gist"
	IndexMethodBRIN    = "brin"
	IndexMethodHNSW    = "hnsw"
	IndexMethodIVFFlat = "ivfflat"
)

// IndexMethods lists every IndexDef.Method value.
var IndexMethods = []string{IndexMethodBTree, IndexMethodGIN, IndexMethodGIST, IndexMethodBRIN, IndexMethodHNSW, IndexMethodIVFFlat}

// RawSQLDef is a piece of raw SQL a DB service declares (@rawSql, D83):
// statements its create.sql runs after the objects the schema declares,
// which a migration plan records by id and checksum and runs again when
// they change.
type RawSQLDef struct {
	// ID names the piece in the migration model: a lowercase identifier,
	// unique in the service.
	ID string `json:"id" yaml:"id"`

	// Up is the SQL: one or more statements separated by semicolons, each of
	// which can run again over what it made (CREATE ... IF NOT EXISTS,
	// CREATE OR REPLACE, DROP ... IF EXISTS, ...), since a plan runs the
	// piece again when it changes.
	Up string `json:"up" yaml:"up"`

	// Down is the SQL a plan runs when the piece is removed, under the same
	// rules as Up. Empty runs nothing.
	Down string `json:"down,omitempty" yaml:"down,omitempty"`

	// After places the piece: RawSQLAfterTables runs it after the tables,
	// before the indexes; RawSQLAfterIndexes, the default, after every object
	// the schema declares; the id of another piece, right after that piece.
	After string `json:"after,omitempty" yaml:"after,omitempty"`

	// Dialects lists the dialects the piece runs on ("postgres", "sqlite").
	// Empty runs it on every dialect the service is built for.
	Dialects []string `json:"dialects,omitempty" yaml:"dialects,omitempty"`

	// Reads lists table columns the piece depends on, each as "table.column".
	// A migration plan unions these with the references it finds by scanning
	// Up so dependent objects can be taken down around a column retype (D83).
	Reads []string `json:"reads,omitempty" yaml:"reads,omitempty"`
}

// The positions of RawSQLDef.After that name no other piece.
const (
	RawSQLAfterTables  = "tables"
	RawSQLAfterIndexes = "indexes"
)

// RunsOn reports whether the piece runs on dialect.
func (r RawSQLDef) RunsOn(dialect string) bool {
	if len(r.Dialects) == 0 {
		return true
	}
	for _, d := range r.Dialects {
		if d == dialect {
			return true
		}
	}
	return false
}

// RelationDef represents a foreign key relation to another type.
type RelationDef struct {
	// Type is the related type name. If empty, it is inferred from the field
	// name (e.g., "orderId" infers relation to "Order").
	Type string `json:"type,omitempty" yaml:"type,omitempty"`

	// Field is the foreign key field name. If empty, it is inferred by the generator.
	Field string `json:"field,omitempty" yaml:"field,omitempty"`

	// OnDelete is the FK ON DELETE action (CASCADE|RESTRICT|NO ACTION|SET
	// NULL|SET DEFAULT; SET NULL only on a relation that is not required;
	// SET DEFAULT on a required relation needs a Default). Empty means
	// the generator default (CASCADE), and is refused on a plain ID
	// (FieldDef.IsForeignKey), which has to say it.
	OnDelete string `json:"onDelete,omitempty" yaml:"onDelete,omitempty"`

	// Value is the field of the related type whose value a plain ID holds
	// (ForeignKey<T, Target, { value }>). Empty means its key.
	Value string `json:"value,omitempty" yaml:"value,omitempty"`

	// Within are pairs of fields that hold the same value on both rows, each
	// a field of this type by its name with the related type's: {problem:
	// problem} keeps a reaction's message in the reaction's own problem. A
	// relation goes by its own name. The foreign key holds the pairs beside
	// the reference.
	Within map[string]string `json:"within,omitempty" yaml:"within,omitempty"`
}

// Partners are the fields of the pairs of Within on this side, in the order
// the foreign key holds them: by name.
func (r *RelationDef) Partners() []string {
	return slices.Sorted(maps.Keys(r.Within))
}

// IsForeignKey reports whether the field is a plain ID that a foreign key
// holds to a row of another table: ForeignKey<T, Target, { onDelete }>. Its
// value is the ID, and nothing reads the row through it. A relation's type
// is the related type itself.
func (f *FieldDef) IsForeignKey() bool {
	return f.Relation != nil && !f.HasMany && !f.ManyToMany && f.Relation.Type != "" && f.TypeRef.Name != f.Relation.Type
}

// IsRelation reports whether the field is a relation: one whose value is the
// related row, not a plain ID that a foreign key holds (IsForeignKey).
func (f *FieldDef) IsRelation() bool {
	return f.Relation != nil && !f.IsForeignKey()
}

// ArgumentDef represents an argument on a field or operation.
type ArgumentDef struct {
	// Name is the argument name.
	Name string `json:"name" yaml:"name"`

	// Description is the human-readable description.
	Description string `json:"description,omitempty" yaml:"description,omitempty"`

	// Comment stores the node-attached comment for the argument declaration.
	Comment string `json:"comment,omitempty" yaml:"comment,omitempty"`

	// TypeRef references the argument's type.
	TypeRef TypeRef `json:"typeRef" yaml:"typeRef"`

	// Required indicates the argument is non-nullable.
	Required bool `json:"required,omitempty" yaml:"required,omitempty"`

	// Default is the default value (nil means no default).
	Default *string `json:"default,omitempty" yaml:"default,omitempty"`

	// ValueRules are the argument's Validate rules: min, max, minLength,
	// maxLength, listMin, listMax, pattern, precision, scale and dimensions.
	ValueRules `yaml:",inline"`

	// IsQuery indicates this argument should be a URL query parameter instead
	// of a path parameter (@query).
	IsQuery bool `json:"isQuery,omitempty" yaml:"isQuery,omitempty"`

	// Encrypted marks an argument declared EncryptedField<T>. It makes its
	// operation encrypted, as an Encrypted operation set, @encrypted and an
	// EncryptedField<T> result do: the client sends the whole request body
	// as one encrypted envelope and the server decrypts it before decoding
	// any argument. Only an argument of a POST, PUT or PATCH request body
	// may carry it; a path or query parameter travels outside the envelope.
	Encrypted bool `json:"encrypted,omitempty" yaml:"encrypted,omitempty"`

	// References is RefersTo (D61), as on a field: the type whose items the
	// argument's value names. Nil for every other argument.
	References *ReferenceDef `json:"references,omitempty" yaml:"references,omitempty"`

	// Search is SearchQuery (D62): the argument is its operation's search
	// text, an optional query parameter whose words each item's searchable
	// text must contain. An operation has at most one.
	Search bool `json:"search,omitempty" yaml:"search,omitempty"`

	// Sort is SortBy (D60, amended): the argument is its paged operation's
	// order, an optional query parameter whose value is one of these fields
	// of the item type, by their JSON names, ascending, or after a "-",
	// descending. Nil for every other argument. An operation has at most one.
	Sort []string `json:"sort,omitempty" yaml:"sort,omitempty"`
}
