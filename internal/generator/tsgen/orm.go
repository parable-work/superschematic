package tsgen

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/ormdef"
	"github.com/parable-work/superschematic/internal/generator/sharedesc"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The repositories of a DB schema in TypeScript (D79): orm.ts, which
// package.json exports as "./orm", holds a typed repository per table, the
// row, create, update and filter types of each, and each table as data,
// its columns, what each holds, and its statements on Postgres, which
// sqlutil writes for the Go ORM too (sqlutil.TablesOf,
// sqlutil.TableStatementsOf). The HTTP runtime's ./postgres entry runs
// them (ormOf), so the two languages run the same SQL. The file imports
// the runtime, so the package depends on it.

// ORMFile is the file of a types package that holds its repositories.
const ORMFile = "orm.ts"

// ORMEntry is the entry of a types package that exports its repositories,
// as an import names it after the package's name.
const ORMEntry = "/orm"

// ORMPGPeerRange is the pg a package with orm.ts peers on, the HTTP
// runtime's ./postgres entry's range, and ORMPGTypesVersion the @types/pg
// it type-checks against: tsrestgen's PGPeerRange and PGTypesVersion,
// which an API package whose Deps holds a pool takes.
const (
	ORMPGPeerRange    = ">=8.11.0"
	ORMPGTypesVersion = "8.23.1"
)

// ORMTypeName is the prefix of the names orm.ts exports for the database
// service: ShopDb for shop-db, whose ORM is ShopDbOrm and transaction
// ShopDbTx. An API's Deps names its orm by it.
func ORMTypeName(service string) string {
	return codegen.ToPascalCase(service)
}

// ORMConst is the OrmDefinition constant orm.ts exports for service:
// shopDbOrm for shop-db.
func ORMConst(service string) string {
	return codegen.LowerFirst(ORMTypeName(service)) + "Orm"
}

// ORMInfo is what orm.ts writes.
type ORMInfo struct {
	// Name is ORMTypeName of the service, Const the name of the ORM's
	// definition, shopDbOrm, and Database the DB service name, for keying
	// QUEUE_WAKES by "<database>/<queue>" (D145).
	Name     string
	Const    string
	Database string

	Tables []ORMTable

	// Views are the projections with a key, each read through a read-only
	// repository (D90).
	Views []ORMTable

	// Clauses are sqlutil.PostgresClauses by name, DefaultLimit the rows a
	// find reads unless told, and HistoryActorCTE and ClearHistoryActor the
	// statements a versioned table's hard delete runs around it.
	Clauses      []sqlutil.NamedStatement
	DefaultLimit int
	// ManyLimit is the rows a one-to-many include reads of a relation
	// (sqlutil.ManyLimit, D90).
	ManyLimit int

	// NearestMetrics are the metrics nearest orders by, and DefaultNearestK
	// the rows it reads unless told, on a database with a vector column
	// (D84); none on another.
	NearestMetrics    []sqlutil.NearestMetric
	DefaultNearestK   int
	HistoryActorCTE   string
	ClearHistoryActor string

	// NearestSettings are the settings of a vector index's scan nearest's
	// options set, and NearestSettingsStatement the statement that sets
	// them, beside NearestMetrics (D89).
	NearestSettings          []sqlutil.NearestSetting
	NearestSettingsStatement string

	// Queries are the database's declared queries (D86), which orm.queries
	// runs; none on a database that declares none.
	Queries []ORMQuery

	// SystemActor is the DB service's system actor when it names one, which
	// asSystem() acts as (D87), and nil for the runtime's default.
	// RequireUpdatedBy is outputs.sql.requireUpdatedBy, and
	// ImportPermission outputs.sql.importPermission (#1044): the
	// definition carries it only when the DB service sets it, and a create
	// that gives a row its times needs its caller to hold it.
	SystemActor      *ORMSystemActor
	RequireUpdatedBy bool
	ImportPermission string

	// Rules is the layout document of the database's tables whose fields
	// are behaviors (D103), which orm.ts embeds as RulesConst and the
	// HTTP runtime's adapter reads; nil for a database with none.
	Rules      *behaviorlayout.Layout
	RulesConst string

	// References and Attachments are the database's references and
	// attachments documents (D154, rowrefs.go), as JSON, which orm.ts
	// embeds as the definition's references and attachments and the
	// runtime's orm.references and orm.attachments read; "" for a database
	// with none.
	References  string
	Attachments string

	// Share is the database's share descriptor (#1360, sharedesc), as
	// JSON, which orm.ts embeds as the definition's share; "" for a
	// database with no share links, no invitations and no @mentions.
	Share string
	// People is where the repositories read whether a person other than the
	// caller is a member and a guest (#1360, peopleJSON); empty for a
	// database that tells nobody apart.
	People string

	// EnvironmentSearch is the environment's search index the database
	// holds (outputs.sql.search.environmentIndex, #740), as JSON, which
	// orm.ts exports as environmentSearch for the runtime's
	// searchEnvironment and indexEnvironmentSearch; "" for a database
	// without it.
	EnvironmentSearch string

	// Postgres is whether the DB service lists the postgres dialect: orm.ts
	// then holds the definitions on Postgres and createOrm over a pool;
	// without it, its types alone (D182).
	Postgres bool
	// SQLite is the definitions on SQLite, which orm-sqlite.ts writes, for a
	// DB service that lists the sqlite dialect (D182); nil otherwise.
	SQLite *ORMSQLite

	// HasTenancy reports whether the schema declares row-level multi-tenancy
	// (#923) or has any @tenantScoped table.
	HasTenancy bool
}

// RowFeatureMembers is the type of the members the database's ORM and
// every transaction it opens hold beside its repositories (D154):
// ReferencesMembers, AttachmentsMembers or both, joined by &, which orm.ts
// passes as Orm's and OrmTx's second type argument; "" for a database
// with neither.
func (o *ORMInfo) RowFeatureMembers() string {
	var members []string
	if o.References != "" {
		members = append(members, "ReferencesMembers")
	}
	if o.Attachments != "" {
		members = append(members, "AttachmentsMembers")
	}
	return strings.Join(members, " & ")
}

// HearsChanges reports whether a table of the layout keeps a change queue
// (D103), which orm.ts's comment then describes.
func (o *ORMInfo) HearsChanges() bool {
	if o == nil || o.Rules == nil {
		return false
	}
	for _, table := range o.Rules.Types {
		if table != nil && table.Changes != nil {
			return true
		}
	}
	return false
}

// EmitsEvents reports whether a table of the layout keeps an event queue
// (D104), which orm.ts's comment then describes.
func (o *ORMInfo) EmitsEvents() bool {
	if o == nil || o.Rules == nil {
		return false
	}
	for _, table := range o.Rules.Types {
		if table != nil && table.Events != nil {
			return true
		}
	}
	return false
}

// ORMSystemActor is outputs.sql.systemActor as orm.ts writes it.
type ORMSystemActor struct {
	ID   string
	Name string
}

// ORMTable is a table as orm.ts writes it.
type ORMTable struct {
	// Type is the table type, Member the ORM's member that holds its
	// repository (orderLine), Const its definition (orderLineTable), and
	// Table the table, quoted where it must be.
	Type   string
	Member string
	Const  string
	Table  string
	Doc    string

	// SQLite is true on definitions emitted in orm-sqlite.ts.
	SQLite bool

	// Key is the key's member, KeyType its TypeScript type.
	Key     string
	KeyType string

	Columns []ORMColumn

	// Statements are the statements the runtime runs (sqlutil's, by name).
	Statements []sqlutil.NamedStatement

	// Encrypted is a table with an Encrypted<T> column (D85), whose
	// repository can reencrypt.
	Encrypted bool

	SoftDelete   bool
	HasVersion   bool
	HistoryActor bool
	// TableOrder is the order a person sets the rows of a table that
	// composes Ordered in (#1316, sqlutil.TableModel.TableOrder), in the
	// definition's dialect: the terms a findPage that names no sort orders
	// by, before the key. Empty for every other table.
	TableOrder []sqlutil.OrderTermSQL
	// History is the @versioned table's history table layout (D17, D79);
	// nil for a table that is not @versioned.
	History *sqlutil.HistoryModel
	// Merge is what mergeInto of a table that implements Mergeable runs
	// (D147), sqlutil's plan with each statement's actor as the runtime
	// binds it; nil for any other table.
	Merge *ORMMerge
	// Fences are the table's @fenced fields (D119), sqlutil's FenceModel,
	// which the runtime's repositories advance in an update, an updateMany
	// and an upsert's update; a soft delete and a reseal carry the bump in
	// their statements.
	Fences []sqlutil.FenceModel
	// Checks are the table's @check declarations, as a route answers the
	// database's refusal of a row one does not allow.
	Checks []sqlutil.CheckModel
	// Linked are the members that a link of another row holds the value of
	// (sqlutil.LinkedMembers).
	Linked []string
	// Search is the search column, qualified, of a table with search
	// fields, or of a view's source with them; empty otherwise. On a view,
	// SearchProbe is the condition the words' conditions sit in, the
	// view's key in the keys of the source's rows they keep, and
	// SearchSource the source's type (D99).
	Search       string
	SearchProbe  string
	SearchSource string

	UniqueKeys   []ORMUniqueKey
	ReferencedBy []ORMReference

	// Audience is an @audience table's resolved columns, or on a
	// projection of one its source's and the probe that holds the view to
	// them (D156); nil for a table or view no audience holds.
	Audience *sqlutil.AudienceModel
	// Access is what the table is to the runtime's per-record access
	// (sqlutil.TableModel.Access, D156): grants, log, roles or teamMembers.
	Access string
	// Moderation is what the table is to the composable moderation runtime
	// (#931): reports, restrictions, audit or escalations.
	Moderation string
	// Teams is the @teamMembers table's statement that reads the teams
	// ids are members of, through every nesting (#735, sqlutil.TeamsSQL);
	// empty for every other table.
	Teams string

	// Calendar are the table's @calendarSource declarations (D152), which
	// the runtime's calendar read and feed merge; nil for a table with none.
	Calendar []ORMCalendarSource

	// Searchable is a @searchable table's SearchableDefinition (D155), as
	// JSON, which the runtime's search and indexing read; empty for a
	// table that is not @searchable.
	Searchable string
	// SearchQueue is the search indexing queue woken when rows of a
	// non-@searchable table trigger search indexing (the @accessGrants table
	// of a database with outputs.sql.search.environment: true, #604).
	SearchQueue string

	// Notifier is the part of the notifier the table is (D153): inbox,
	// deliveries, routes, preferences, subscriptions, channelTrust or
	// replies, or channelIdentities for the table of channel identities;
	// empty for any other table.
	Notifier string

	// Agents is the part of the agent orchestration the table is (D158):
	// definitions, runs, policies, approvals or controls; empty for any
	// other table.
	Agents string

	// Events are the table's @event declarations (D153), which the
	// notifier raises and routes; nil for a table with none.
	TableEvents []ORMEvent

	// Party marks a @party table (D157), whose rows are principals of kind
	// party; PartyTitle is the field a party is named by, or "".
	Party      bool
	PartyTitle string

	// Conversations is the part of the conversations the table is (D157):
	// conversations or messages; empty for any other table.
	Conversations string

	// VectorFields are the members of the table's vector(n) columns, which
	// nearest orders rows by (D84).
	VectorFields []string

	// Relations are the table's to-one relations to the tables of its
	// schema, which a read includes and a filter reaches through, and Many
	// its one-to-many relations, which a read includes (D90, sqlutil's
	// ToOne and ToMany).
	Relations []ORMRelation
	Many      []ORMMany

	// View is a projection's view, read through a read-only repository
	// (D90), whose row is named Type, and Relation the view as a reader
	// names it. Materialized is true for a PostgreSQL MATERIALIZED VIEW (#664).
	View         bool
	Materialized bool
	Relation     string

	// ReadOnly is the table of a graph member's released rows (D139),
	// ir.TypeDef.ReleasedOf, and ReleasedOf that member: the graph's
	// release owns the rows, so the table's repository is a read-only one,
	// a table's reads and none of its writes, and orm.ts declares no
	// create, update or unique key type for it.
	ReadOnly   bool
	ReleasedOf string
	// LiveRoot is such a table whose graph's root is soft-deletable
	// (sqlutil.TableModel.LiveRoot, D139): its definition says softDelete,
	// so the runtime's reads hold it to its statements' live condition,
	// which leaves out the rows of a soft-deleted root; a restore of the
	// root sees them again.
	LiveRoot bool

	// Uses are the table's behaviors (D103), each one it implements and
	// each field that is one, each one's operations a member of its
	// repository under its member; none for a table with none.
	Uses []ORMUse

	// Seats is the table's Seats behavior metadata for row-rule filtering
	// (D104, D108); nil for tables that do not implement Seats.
	Seats *sqlutil.SeatsModel

	// Deadlines is a table whose behaviors arm deadlines (D103), whose
	// repository runs a due one (runDeadline). NoUpserts is a table whose
	// behaviors keep sub-tables or arm deadlines, whose repository has no
	// upserts: an upsert's insert applies no change set, and the core's
	// create of such a row writes more than the row.
	Deadlines bool
	NoUpserts bool

	// Changes is a table whose writes its behaviors hear (D103), whose
	// repository runs a change its trigger wrote (runChange).
	Changes bool

	// Events is a table whose behaviors emit events (D104), whose
	// repository hands one of its event queue to a handler in the
	// transaction that spends its claim (runEvent).
	Events bool

	// Preconditions are the preconditions the table's uses take (D16,
	// D104), in the uses' order, which orm.ts types as <Type>Preconditions
	// and updateOne, deleteOne and each operation take in their options;
	// none for a table whose uses take none.
	Preconditions []ORMPrecondition

	// CreateBehaviors are the create parameters the table's uses take
	// (#729), in the uses' order, which orm.ts types as
	// <Type>CreateBehaviors, each by its use's member, and createOne takes in
	// its options ({ behaviors }); none for a table whose uses take none.
	CreateBehaviors []ORMCreateBehavior

	// TenantScoped reports whether the table is @tenantScoped (#923), and
	// TenantColumn is the tenant column name ("tenant_id") when set.
	TenantScoped bool
	TenantColumn string
	// StateMachines lists schema field names governed by @stateMachine when
	// outputs.sql.conformanceTrace is enabled (#928).
	StateMachines []string

	// AuditChain is set on @auditChain and chained @accessLog tables (#925).
	AuditChain *sqlutil.AuditChainModel
}

// ORMRelation is a to-one relation as orm.ts writes it: Field, the
// member a read includes the target's row under and a filter reaches
// through, Column, the row's member that holds the foreign key, the
// Target type and the ORM's member of its repository, TargetMember, the
// filter's Probe, and Kind, "one", or "optional" for a relation an
// include may find no row of.
type ORMRelation struct {
	Field        string
	Column       string
	Target       string
	TargetMember string
	Probe        string
	Kind         string
	// Nullable is a relation whose foreign key may be null, and
	// TargetSoftDelete one whose target keeps deleted rows, which a filter
	// through it leaves out.
	Nullable         bool
	TargetSoftDelete bool
}

// ORMJoin describes the join table backing a @manyToMany relation in orm.ts.
type ORMJoin struct {
	Table        string
	OwnerColumn  string
	TargetColumn string
	TenantScoped bool
	Pairs        string
	Probe        string
}

// ORMMany is a one-to-many or many-to-many relation as orm.ts writes it:
// Name, the member a read includes the rows under, the Source type and the
// ORM's member of its repository, and Column (for one-to-many) or Join (for
// @manyToMany).
type ORMMany struct {
	Name         string
	Source       string
	SourceMember string
	Column       string
	Join         *ORMJoin
}

// ORMColumn is a column of a table as orm.ts writes it.
type ORMColumn struct {
	// RichText is the spec, of validators/richtext.ts, a write of a
	// RichText field's document is held to (#1348), or "".
	RichText string

	// Member is the row's member: the field, or <field>Id for a to-one
	// relation's foreign key. Field is the schema field, Column the column
	// quoted where it must be, and Qualified with its table.
	Member    string
	Field     string
	Column    string
	Qualified string

	// What the column holds, for the value codec (./pgcodec's RowField).
	// JSON is a JSON or JSONB column, JSONText a TEXT one that holds JSON;
	// Vector a vector(n) column of Dimensions numbers (D84); LocalDateTime
	// a TIMESTAMP, a wall date-time, its text in the row.
	JSON, JSONText, List, UUID, Timestamp, Date, LocalDateTime, Int64, Numeric, Point, Interval, Boolean, Binary, Vector bool
	Dimensions                                                                                                           int

	Key, Auto, Required, Internal bool
	// UUIDVersion is 7 for a key whose new values are version 7 UUIDs.
	UUIDVersion int
	// Encrypted is an Encrypted<T> field's column (D85, #661), which a row holds
	// as a SecretValue and a write takes as a value or a SecretValue.
	Encrypted           bool
	EncryptedTag        string
	BlindIndexColumn    string
	BlindIndexQualified string
	// Owned is a column of a field a behavior owns (D103), which a row
	// holds and only the behavior's operations change: a create, an
	// update and an upsert leave it out.
	Owned bool
	// Given is an owned column a create gives (D147: Aliased's name),
	// which the create input holds and the core hands the behavior.
	Given    bool
	Audit    string
	Relation string
	// Link is the foreign key of a plain ID, and of a relation that holds
	// fields equal on both rows (sqlutil.LinkMembersOf); nil for any other.
	Link *sqlutil.LinkMembers
	// JSONKind is the one kind of JSON value a JSON column holds, "array" or
	// "object", and "" for any (sqlutil.JSONKindOf).
	JSONKind string
	// Default is the JSON of the schema's default, which a create that
	// leaves the member unset writes; empty without one.
	Default string
	// Filter are the operations of the column's filter (sqlutil.FilterOps);
	// none for a column the filter holds no condition on.
	Filter   []string
	Sortable bool

	// Type is the member's TypeScript type, and FilterType its filter's;
	// empty for a column the filter does not hold. Nullable is a column
	// that may hold null.
	Type       string
	FilterType string
	Nullable   bool

	// Compare is the format an upsert only if changed compares the column's
	// values as, when not the value itself (sqlutil.ColumnModel.CompareAs,
	// D89).
	Compare string
}

// ORMUniqueKey is a unique key an upsert is keyed by: Fields its schema
// fields, Name them joined by ",". Rows reads the rows that hold keys
// (D89), and Expression is a key over an expression, which has none, and
// Held its read of the row that holds one input's value of it.
type ORMUniqueKey struct {
	Name       string
	Fields     []string
	Conflict   string
	Keep       string
	Rows       string
	Held       string
	Expression bool
	// Batch is what an upsertMany asks of a key of several parts
	// (sqlutil.UniqueKeyBatch); nil for any other.
	Batch *sqlutil.UniqueKeyBatch
}

// Tuple is the key's TypeScript type, a readonly tuple of its fields.
func (k ORMUniqueKey) Tuple() string {
	quoted := make([]string, len(k.Fields))
	for i, f := range k.Fields {
		quoted[i] = jsonQuote(f)
	}
	return "readonly [" + strings.Join(quoted, ", ") + "]"
}

// ORMReference is a to-one relation of another table that points at the
// table: Member is the filter's member, Probe and Live its subquery.
type ORMReference struct {
	Member string
	Source string
	Field  string
	Probe  string
	Live   string
}

// ormStatements are the statements of sqlutil.TableStatements the
// TypeScript runtime runs, by the names its TableStatements declares.
var ormStatements = []string{
	"columns", "qualifiedColumns", "selectColumn", "getOne", "getOneFields", "getMany", "live", "liveWhere", "liveCondition",
	"findOne", "findMany", "count", "page", "pageAfterKey", "pageAfter", "pageAfterNulls", "pageOrder", "pageOrderNulls", "pageTiebreak", "pageKeyExists",
	"insert", "insertMany", "update", "returning", "updateMany", "updatedAt", "updatedBy", "upsert",
	"softDelete", "softDeleteMany", "delete", "deleteMany",
}

// encryptedStatements are the statements a table with an Encrypted<T>
// column adds (D85), which the runtime's TableStatements declares optional.
var encryptedStatements = []string{"stale", "reseal"}

// tenantStatements are the statements a @tenantScoped table adds (#923),
// emitted only when non-empty.
var tenantStatements = []string{"tenantColumn", "tenantCondition", "tenantAnd", "tenantSetLocal", "tenantBypassLocal"}

// versionStatements are the statements a @versioned or @optimistic table adds
// for _version-fenced updates and deletes (#679), emitted only when non-empty.
var versionStatements = []string{"version", "versionFence", "softDeleteIfVersion", "deleteIfVersion"}

// softDeleteStatements are the statements a soft-deletable table adds beside
// its soft delete's, which a restore and a list of deleted rows read
// (#1042, #1360), emitted only when non-empty, so a table without
// deletedAt keeps its definition as it was.
var softDeleteStatements = []string{"deleted", "deletedCondition"}

// materializedStatements are the statements a materialized projection view adds
// (#664), emitted only when non-empty.
var materializedStatements = []string{"refresh", "refreshConcurrently"}

// ORMMerge is a Mergeable table's merge as orm.ts writes it (D147).
type ORMMerge struct {
	Lock         string
	HistoryActor bool
	RequiresUser bool
	// Parts, Defer and Settle are the plan's (sqlutil.MergePlan).
	Parts         []sqlutil.MergePart
	Defer, Settle string
	Steps         []ORMMergeStep
}

// ORMMergeStep is one relation that references a Mergeable table.
type ORMMergeStep struct {
	Source        string
	Field         string
	SelfReference string
	Before        []ORMMergeStatement
	// Documents are the rows whose documents Collaborative keeps, and the
	// operation that writes them (#1348); nil for any other step.
	Documents  *sqlutil.MergeDocuments
	Collisions []ORMMergeStatement
	Repoint    ORMMergeStatement
	// Reach is the rows the step writes as per-record access holds them
	// (D156, sqlutil.MergeStep.Reach); nil for the merged rows' own.
	Reach *sqlutil.MergeReach
}

// ORMMergeStatement is a statement of a merge: its SQL, and how it takes
// the acting user as $3, "uuid" for a uuid column, "text" for any other,
// "" when it takes none.
type ORMMergeStatement struct {
	SQL   string
	Actor string
}

// ormMerge writes the merge of the Mergeable table of type name: sqlutil's
// plan, each statement that stamps an audit field of its table taking the
// acting user in the form that field's column holds, which tables, the
// ORM's tables so far, give.
func ormMerge(schema *ir.Schema, models []sqlutil.TableModel, tables []ORMTable, name string) (*ORMMerge, error) {
	plan, err := sqlutil.MergePlanOf(schema, models, name)
	if err != nil {
		return nil, err
	}
	return ormMergeOf(plan, tables), nil
}

// ormMergeOf turns a sqlutil MergePlan (Postgres or SQLite) into an ORMMerge,
// resolving each statement's actor column format from tables.
func ormMergeOf(plan *sqlutil.MergePlan, tables []ORMTable) *ORMMerge {
	statement := func(table string, st sqlutil.MergeStatement) ORMMergeStatement {
		out := ORMMergeStatement{SQL: st.SQL}
		if st.Actor == "" {
			return out
		}
		out.Actor = "text"
		for _, t := range tables {
			if t.Type != table {
				continue
			}
			for _, c := range t.Columns {
				if c.Field == st.Actor && c.UUID {
					out.Actor = "uuid"
				}
			}
		}
		return out
	}
	out := &ORMMerge{Lock: plan.Lock, HistoryActor: plan.HistoryActor, RequiresUser: plan.RequiresUser, Parts: plan.Parts, Defer: plan.Defer, Settle: plan.Settle}
	for _, step := range plan.Steps {
		s := ORMMergeStep{Source: step.Source, Field: step.Field, SelfReference: step.SelfReference, Documents: step.Documents, Repoint: statement(step.Source, step.Repoint), Reach: step.Reach}
		for _, before := range step.Before {
			s.Before = append(s.Before, statement(step.Source, before))
		}
		for _, collision := range step.Collisions {
			s.Collisions = append(s.Collisions, statement(step.Source, collision))
		}
		out.Steps = append(out.Steps, s)
	}
	return out
}

// RepositoryMember is the member of a database's repositories that holds
// the repository of the table type typeName: the type's name with its
// first letter in lower case (orm.ticket for Ticket).
func RepositoryMember(typeName string) string { return codegen.LowerFirst(typeName) }

// ormMembers are the members of an ORM a table's repository may not take
// (the HTTP runtime's ORM_MEMBERS).
var ormMembers = []string{"actingUser", "withUser", "as", "asSystem", "inTenant", "withBehaviorCaller", "transaction", "query", "exec", "queries", "references", "attachments"}

// typeScriptORM is what orm.ts writes for schema, or nil for a schema with
// no table. output holds the types the rows' members take theirs from, and
// projections the projections' (D90).
func typeScriptORM(schema *ir.Schema, opts Options, output *ModuleOutput, projections []TypeInfo) (*ORMInfo, error) {
	tables, err := sqlutil.TablesOf(schema, opts.Dependencies)
	if err != nil {
		return nil, err
	}
	if len(tables) == 0 && len(schema.Queries()) == 0 {
		return nil, nil
	}
	types := map[string]*TypeInfo{}
	for i := range output.Types {
		types[output.Types[i].Name] = &output.Types[i]
	}
	known := knownTypeNames(output)
	uuidType := ""
	for _, s := range output.Scalars {
		if s.Name == "Identity.UUID" {
			uuidType = "T." + s.Symbol()
		}
	}
	keyTypes := map[string]string{}
	definitions := ormdef.NewModel(schema, tables, ormdef.TypeScript)
	for i := range tables {
		t := &tables[i]
		info := types[t.Type]
		key := t.KeyColumn()
		switch {
		case key.Def == nil && uuidType == "":
			return nil, fmt.Errorf("tsgen: table %s has no key field, and schema %s has no Identity.UUID scalar for the key the generator adds", t.Type, schema.Name)
		case key.Def == nil:
			keyTypes[t.Type] = uuidType
		default:
			keyTypes[t.Type] = qualifyTypes(fieldType(info, key.Field), known)
		}
	}
	rules, err := typeScriptRules(schema, opts.Registry, tables)
	if err != nil {
		return nil, err
	}
	dbName := opts.SchemaName
	if dbName == "" {
		dbName = schema.Name
	}
	clauses := sqlutil.PostgresClauses()
	out := &ORMInfo{
		Name:              ORMTypeName(opts.SchemaName),
		Database:          dbName,
		Clauses:           clauses.AllClauses(),
		DefaultLimit:      sqlutil.DefaultLimit,
		ManyLimit:         sqlutil.ManyLimit,
		HistoryActorCTE:   sqlutil.HistoryActorCTE(opts.Naming.HistoryActorSetting),
		ClearHistoryActor: sqlutil.ClearHistoryActor(opts.Naming.HistoryActorSetting),
		RequireUpdatedBy:  opts.Actor.RequireUpdatedBy,
		ImportPermission:  opts.Actor.ImportPermission,
		Postgres:          !opts.NoPostgres,
		HasTenancy:        schema.HasTenancy(),
	}
	if opts.SQLite {
		out.SQLite = &ORMSQLite{Clauses: sqlutil.SQLiteClauses().AllClauses(), JSONClauses: sqlutil.SQLiteJSONClauses().AllJSONClauses()}
	}
	out.Const = codegen.LowerFirst(out.Name) + "Orm"
	if rules != nil {
		out.Rules, out.RulesConst = rules.layout, codegen.LowerFirst(out.Name)+"Rules"
	}
	if opts.Actor.SystemSet {
		out.SystemActor = &ORMSystemActor{ID: opts.Actor.SystemID, Name: opts.Actor.SystemName}
	}
	// A behavior's sub-table has no definition or repository (D103): only
	// the behavior's operations write it, and no read of its rows is
	// generated, so no relation reaches it either.
	owned := map[string]bool{}
	for _, t := range tables {
		if td := schema.Types[t.Type]; td != nil && (td.BehaviorTable != nil || td.RowTable != nil || td.SearchIndex) {
			owned[t.Type] = true
		}
	}
	for i := range tables {
		t := &tables[i]
		if owned[t.Type] {
			continue
		}
		info := types[t.Type]
		member := RepositoryMember(t.Type)
		if slices.Contains(ormMembers, member) {
			return nil, fmt.Errorf("tsgen: the repository of table %s would be the ORM's member %s, which the ORM holds itself; rename the table", t.Type, member)
		}
		table := ORMTable{
			Type:         t.Type,
			Member:       member,
			Const:        member + "Table",
			Table:        t.Quoted,
			Key:          t.KeyField,
			KeyType:      keyTypes[t.Type],
			SoftDelete:   t.SoftDelete,
			HasVersion:   t.HasVersion,
			TableOrder:   t.TableOrderSQL(),
			LiveRoot:     t.LiveRoot != "",
			HistoryActor: t.HistoryActor != "",
			History:      sqlutil.HistoryModelOf(t, schema.Types[t.Type]),
			Fences:       t.Fences,
			Checks:       t.Checks,
			Linked:       sqlutil.LinkedMembers(tables, t),
			Audience:     t.Audience,
			Access:       t.Access,
			TenantScoped: t.TenantScoped,
			TenantColumn: t.TenantColumn,
			AuditChain:   t.AuditChain,
			Moderation:   t.Moderation,
		}
		if t.TenantScoped {
			out.HasTenancy = true
		}
		if td := schema.Types[t.Type]; td != nil {
			table.Doc = codegen.DocText(td.Description, td.Comment)
			table.ReadOnly, table.ReleasedOf = td.ReleasedOf != "", td.ReleasedOf
			if opts.ConformanceTrace && len(td.StateMachines) > 0 {
				for _, sm := range td.StateMachines {
					if sm != nil && sm.Field != "" {
						table.StateMachines = append(table.StateMachines, sm.Field)
					}
				}
			}
			calendar, err := definitions.CalendarSources(td)
			if err != nil {
				return nil, err
			}
			table.Calendar = calendar
			if table.Searchable, err = ormdef.JSON(definitions.Searchable(td)); err != nil {
				return nil, err
			}
			if schema.SearchesEnvironment() && td == schema.AccessGrantsTable() {
				if searchables := schema.SearchableTables(); len(searchables) > 0 && searchables[0].Searchable != nil {
					table.SearchQueue = searchables[0].Searchable.Queue
				}
			}
			table.Notifier = notifierPartOf(td)
			if td.Agents != nil {
				table.Agents = td.Agents.Part
			}
			table.TableEvents = eventsOf(td)
			if td.Party != nil {
				table.Party, table.PartyTitle = true, td.Party.Title
			}
			if td.Conversations != nil {
				table.Conversations = td.Conversations.Part
			}
			if td.TeamMembers != nil {
				if table.Teams, err = sqlutil.TeamsSQL(*t); err != nil {
					return nil, err
				}
			}
			table.Seats = sqlutil.SeatsOf(schema, td)
		}
		if t.Search {
			table.Search = t.SearchColumn
		}
		statements := map[string]string{}
		for _, st := range sqlutil.TableStatementsOf(t).AllStatements() {
			statements[st.Name] = st.SQL
		}
		for _, name := range ormStatements {
			table.Statements = append(table.Statements, sqlutil.NamedStatement{Name: name, SQL: statements[name]})
		}
		if len(t.EncryptedColumns()) > 0 {
			table.Encrypted = true
			for _, name := range encryptedStatements {
				table.Statements = append(table.Statements, sqlutil.NamedStatement{Name: name, SQL: statements[name]})
			}
		}
		if rules != nil {
			table.Uses = rules.uses[t.Type]
			table.Preconditions = rules.preconditions[t.Type]
			table.CreateBehaviors = rules.createBehaviors[t.Type]
			if layout := rules.layout.Types[t.Type]; layout != nil {
				table.Deadlines = layout.Deadlines != nil
				table.Changes = layout.Changes != nil
				table.Events = layout.Events != nil
				table.NoUpserts = table.Deadlines
				for _, use := range layout.Uses {
					// A create that writes a sub-table's or a shared
					// table's rows (Numbering's counts, D103's step 4), or
					// another table's (Blueprint's children, D149), is no
					// upsert's insert.
					if len(use.Tables) > 0 || len(use.Shared) > 0 || registry.TableCreatesRows(use.Behavior) {
						table.NoUpserts = true
					}
				}
			}
		}
		if statements["nearest"] != "" {
			table.Statements = append(table.Statements, sqlutil.NamedStatement{Name: "nearest", SQL: statements["nearest"]})
			out.NearestMetrics, out.DefaultNearestK = sqlutil.NearestMetrics(), sqlutil.DefaultNearestK
			out.NearestSettings, out.NearestSettingsStatement = sqlutil.NearestSettingsOf(), sqlutil.NearestSettings
		}
		for _, name := range tenantStatements {
			if sql := statements[name]; sql != "" {
				table.Statements = append(table.Statements, sqlutil.NamedStatement{Name: name, SQL: sql})
			}
		}
		if t.HasVersion {
			for _, name := range versionStatements {
				if sql := statements[name]; sql != "" {
					table.Statements = append(table.Statements, sqlutil.NamedStatement{Name: name, SQL: sql})
				}
			}
		}
		for _, name := range softDeleteStatements {
			if sql := statements[name]; sql != "" {
				table.Statements = append(table.Statements, sqlutil.NamedStatement{Name: name, SQL: sql})
			}
		}
		for _, c := range t.VectorColumns() {
			table.VectorFields = append(table.VectorFields, c.Field)
		}
		for _, c := range t.Columns {
			column, err := ormColumn(c, info, known, uuidType, keyTypes)
			if err != nil {
				return nil, fmt.Errorf("tsgen: table %s: %w", t.Type, err)
			}
			column.Link = sqlutil.LinkMembersOf(tables, t, &c)
			// An owned field's type is its declaration's, which its use's
			// config may narrow: a state machine's states.
			if rules != nil && column.Owned {
				if narrowed := rules.types[t.Type][column.Field]; narrowed != "" {
					column.Type = narrowed
					column.FilterType = filterType(c.Filter, narrowed)
					if column.FilterType != "" && column.Nullable {
						column.FilterType += " & NullFilter"
					}
				}
			}
			table.Columns = append(table.Columns, column)
		}
		for _, k := range t.UniqueKeys {
			table.UniqueKeys = append(table.UniqueKeys, ORMUniqueKey{Name: k.Name, Fields: k.Fields, Conflict: k.Conflict, Keep: k.Keep, Rows: k.Rows, Held: k.Held, Expression: k.Expression, Batch: k.Batch()})
		}
		if err := ormRelations(&table, t, owned); err != nil {
			return nil, err
		}
		for _, ref := range t.ReferencedBy {
			if owned[ref.Source] {
				continue
			}
			probe := sqlutil.ReferenceProbeOf(t, ref)
			table.ReferencedBy = append(table.ReferencedBy, ORMReference{
				Member: codegen.LowerFirst(ref.Filter),
				Source: ref.Source,
				Field:  ref.Field,
				Probe:  probe.Probe,
				Live:   probe.Live,
			})
		}
		out.Tables = append(out.Tables, table)
	}
	// A table that implements Mergeable merges through the statements
	// sqlutil writes from every table's relations and unique keys (D147).
	for i := range out.Tables {
		table := &out.Tables[i]
		if td := schema.Types[table.Type]; td == nil || !td.Mergeable {
			continue
		}
		if table.Merge, err = ormMerge(schema, tables, out.Tables, table.Type); err != nil {
			return nil, err
		}
	}
	if out.SQLite != nil {
		for _, table := range out.Tables {
			onSQLite, reason, err := sqliteORMTable(schema, tables, definitions.Tables[table.Type], out.Tables, table)
			if err != nil {
				return nil, err
			}
			if reason != "" {
				out.SQLite.LeftOut = append(out.SQLite.LeftOut, ORMRefusal{Type: table.Type, Reason: reason})
			} else {
				out.SQLite.Tables = append(out.SQLite.Tables, onSQLite)
			}
		}
	}
	views, err := ormViews(schema, opts, out, projections, known)
	if err != nil {
		return nil, err
	}
	out.Views = views
	if out.Queries, err = typeScriptQueries(schema, opts, types, known); err != nil {
		return nil, err
	}
	if out.SQLite != nil && len(out.Queries) > 0 {
		out.SQLite.Queries = sqliteORMQueries(out.Queries)
	}
	members := map[string]string{}
	for _, table := range out.Tables {
		members[table.Type] = table.Member
	}
	if out.References, out.Attachments, err = rowFeaturesOf(definitions, members); err != nil {
		return nil, err
	}
	if out.Share, err = sharedesc.JSON(schema); err != nil {
		return nil, err
	}
	if out.People, err = peopleJSON(schema); err != nil {
		return nil, err
	}
	if out.EnvironmentSearch, err = ormdef.JSON(definitions.EnvironmentSearch()); err != nil {
		return nil, err
	}
	return out, nil
}

// ormViews are the projections of schema with a key as orm.ts writes them
// (D90): each its view as sqlutil.ViewsOf models it, its columns typed as
// projections types them, and a read-only repository. A view's row is the
// projection's name, which no table's types may take.
func ormViews(schema *ir.Schema, opts Options, out *ORMInfo, projections []TypeInfo, known map[string]bool) ([]ORMTable, error) {
	models, err := sqlutil.ViewsOf(schema, opts.Dependencies)
	if err != nil {
		return nil, err
	}
	infos := map[string]*TypeInfo{}
	for i := range projections {
		infos[projections[i].Name] = &projections[i]
	}
	taken := map[string]string{}
	for _, t := range out.Tables {
		for _, suffix := range []string{"Row", "Create", "Update", "Filter", "OrderField", "SortField", "UniqueKey", "PageKey", "Relations", "Repository", "VectorField", "Uses", "Preconditions", "CreateBehaviors"} {
			taken[t.Type+suffix] = t.Type
		}
		taken[t.Member] = t.Type
	}
	var views []ORMTable
	for i := range models {
		v := &models[i]
		member := codegen.LowerFirst(v.Type)
		for _, name := range []string{v.Type, v.Type + "Filter", v.Type + "OrderField", v.Type + "SortField", v.Type + "PageKey", v.Type + "Repository", member} {
			if table, ok := taken[name]; ok {
				return nil, fmt.Errorf("tsgen: the projection %s would declare %s, which the table %s's repository declares; rename the projection", v.Type, name, table)
			}
		}
		if slices.Contains(ormMembers, member) {
			return nil, fmt.Errorf("tsgen: the repository of projection %s would be the ORM's member %s, which the ORM holds itself; rename the projection", v.Type, member)
		}
		info := infos[v.Type]
		view := ORMTable{
			Type:         v.Type,
			Member:       member,
			Const:        member + "View",
			Table:        v.Quoted,
			Key:          v.KeyField,
			View:         true,
			Materialized: v.Materialized,
			TenantScoped: v.TenantScoped,
			TenantColumn: v.TenantColumn,
		}
		if td := schema.Types[v.Type]; td != nil {
			view.Doc = codegen.DocText(td.Description, td.Comment)
			view.Relation = td.Projection.Relation()
			if v.Search {
				view.Search, view.SearchProbe, view.SearchSource = v.SearchColumn, v.SearchProbe, td.Projection.Source
			}
			view.Audience = v.Audience
		}
		statements := map[string]string{}
		for _, st := range sqlutil.TableStatementsOf(v).AllStatements() {
			statements[st.Name] = st.SQL
		}
		for _, name := range ormStatements {
			view.Statements = append(view.Statements, sqlutil.NamedStatement{Name: name, SQL: statements[name]})
		}
		for _, name := range tenantStatements {
			if sql := statements[name]; sql != "" {
				view.Statements = append(view.Statements, sqlutil.NamedStatement{Name: name, SQL: sql})
			}
		}
		for _, name := range materializedStatements {
			if sql := statements[name]; sql != "" {
				view.Statements = append(view.Statements, sqlutil.NamedStatement{Name: name, SQL: sql})
			}
		}
		for _, c := range v.Columns {
			column, err := ormColumn(c, info, known, "", nil)
			if err != nil {
				return nil, fmt.Errorf("tsgen: projection %s: %w", v.Type, err)
			}
			if c.Key {
				view.KeyType = column.Type
			}
			view.Columns = append(view.Columns, column)
		}
		views = append(views, view)
	}
	return views, nil
}

// ormRelations gives table, as orm.ts writes it, the relations t, as
// sqlutil models it, includes and filters through (D90), but those to a
// behavior's sub-table, owned, which orm.ts does not define (D103). An
// include's member is a member of the row it loads into, so one that a
// column already holds is refused.
func ormRelations(table *ORMTable, t *sqlutil.TableModel, owned map[string]bool) error {
	members := map[string]bool{}
	for _, c := range table.Columns {
		members[c.Member] = true
	}
	for _, rel := range t.ToOne {
		if members[rel.Field] {
			return fmt.Errorf("tsgen: table %s: the relation %s would include its row as the member %s, which a column holds", t.Type, rel.Field, rel.Field)
		}
		kind := "one"
		if rel.Optional {
			kind = "optional"
		}
		table.Relations = append(table.Relations, ORMRelation{
			Field:            rel.Field,
			Column:           rel.Field + "Id",
			Target:           rel.Target,
			TargetMember:     codegen.LowerFirst(rel.Target),
			Probe:            rel.Probe,
			Kind:             kind,
			Nullable:         rel.Nullable,
			TargetSoftDelete: rel.TargetLive != "",
		})
	}
	for _, many := range t.ToMany {
		if owned[many.Source] {
			continue
		}
		if members[many.Name] {
			return fmt.Errorf("tsgen: table %s: the relation %s would include its rows as the member %s, which a column holds", t.Type, many.Name, many.Name)
		}
		entry := ORMMany{
			Name:         many.Name,
			Source:       many.Source,
			SourceMember: codegen.LowerFirst(many.Source),
		}
		if many.Join != nil {
			entry.Join = &ORMJoin{
				Table:        many.Join.QuotedTable,
				OwnerColumn:  many.Join.OwnerColumn,
				TargetColumn: many.Join.TargetColumn,
				TenantScoped: many.Join.TenantScoped,
				Pairs:        many.Join.Pairs,
				Probe:        many.Join.Probe,
			}
		} else {
			entry.Column = many.Field + "Id"
		}
		table.Many = append(table.Many, entry)
	}
	return nil
}

// ormColumn is the column c as orm.ts writes it, its type from the table
// type's info.
func ormColumn(c sqlutil.ColumnModel, info *TypeInfo, known map[string]bool, uuidType string, keyTypes map[string]string) (ORMColumn, error) {
	cl := c.Class
	column := ORMColumn{
		Member:              c.Field,
		Field:               c.Field,
		Column:              c.Quoted,
		Qualified:           c.Qualified,
		JSON:                cl.JSON,
		List:                cl.List || (cl.AnyJSON && c.IsArray() && !cl.JSON),
		UUID:                cl.UUIDLike && !cl.JSON,
		Timestamp:           cl.DateTimeLike && !cl.JSON,
		Date:                cl.DateLike && !cl.DateTimeLike && !cl.JSON,
		LocalDateTime:       cl.LocalDateTimeLike && !cl.JSON,
		Int64:               cl.IntLike && !cl.JSON,
		Numeric:             strings.HasPrefix(strings.ToUpper(cl.SQLType), "NUMERIC") || strings.HasPrefix(strings.ToUpper(cl.SQLType), "DECIMAL"),
		Point:               cl.Point,
		Interval:            cl.Interval,
		Vector:              cl.Vector,
		Boolean:             cl.BoolLike && !cl.JSON,
		Binary:              cl.Binary || sqlutil.IsBinaryType(c.SQLType()),
		Key:                 c.Key,
		Auto:                c.AutoGenerated || c.DefaultsToNow(),
		UUIDVersion:         c.UUIDVersion,
		Required:            c.Required,
		Internal:            c.Internal,
		Encrypted:           c.Encrypted,
		EncryptedTag:        c.EncryptedTypeTag,
		BlindIndexColumn:    c.BlindIndexQuoted,
		BlindIndexQualified: c.BlindIndexQualified,
		Owned:               c.Def.Owned(),
		Given:               c.Def.GivenAtCreate(),
		Audit:               c.Audit,
		Relation:            c.Relation,
		Filter:              sqlutil.FilterOps(c.Filter),
		Sortable:            c.Sortable,
		Nullable:            !c.Required && !c.Key && !c.AutoGenerated,
	}
	if compare := c.CompareAs(); compare != "%s" {
		column.Compare = compare
	}
	if cl.Vector && !c.IsArray() {
		column.Dimensions = sqlutil.VectorDimensions(c.Type)
	}
	// An Encrypted<T> column is always stored as a TEXT envelope (D85, #661),
	// so the DB-layer column codec reads it as plain text before fieldcrypt
	// opens (and, for v2 typed envelopes, JSON-decodes) it.
	if column.Encrypted {
		column.JSON = false
		column.JSONText = false
		column.List = false
		column.UUID = false
		column.Timestamp = false
		column.Date = false
		column.LocalDateTime = false
		column.Int64 = false
		column.Numeric = false
		column.Point = false
		column.Interval = false
		column.Vector = false
		column.Boolean = false
	}
	// A list of a JSON scalar is a native JSONB[]: each element JSON.
	if !column.Encrypted && cl.AnyJSON && c.IsArray() && !cl.JSON {
		column.JSON = true
	}
	// A JSON value in a TEXT column is its text, which the codec parses;
	// pg parses a JSON or JSONB column itself. On Postgres every JSON
	// column is JSONB (D83); the flag follows the DDL's type wherever a
	// dialect keeps JSON as TEXT.
	if column.JSON && strings.EqualFold(c.Type, "TEXT") {
		column.JSON, column.JSONText = false, true
	}
	if column.JSON || column.JSONText {
		column.JSONKind = string(c.JSONKind)
	}
	// The codec reads a column one way: an Encrypted<T> envelope (D85), a
	// vector's text, a NUMERIC's canonical text (D84), JSON text or a JSON
	// value. Two would decode it twice, so a column that would take two is
	// refused here, though the loader refuses each such field first.
	if paths := codecPaths(column); len(paths) > 1 {
		return column, fmt.Errorf("column %s would decode as %s, and the codec reads a column one way", c.Name, strings.Join(paths, " and as "))
	}
	switch {
	case c.Relation != "":
		column.Member = c.Field + "Id"
		column.Type = keyTypes[c.Relation]
		if column.Type == "" {
			column.Type = uuidType
		}
	case c.Def == nil && c.Key:
		column.Type = uuidType
	case c.Def == nil:
		column.Type = "number"
	case c.Def.IsRichText():
		column.Type = "T." + info.Name + "[" + jsonQuote(c.Field) + "]"
		if !c.Required {
			column.Type = "NonNullable<" + column.Type + ">"
		}
		column.RichText = richTextConst(info.Name, c.Field)
	default:
		column.Type = qualifyTypes(fieldType(info, c.Field), known)
		if f := fieldInfo(info, c.Field); f != nil && f.HasDefault && f.DefaultLiteral != "" {
			// The literal without its cast, which follows the value: a
			// JSON default may hold " as " itself.
			literal := f.DefaultLiteral
			if i := strings.LastIndex(literal, " as "); i >= 0 && !json.Valid([]byte(literal)) {
				literal = literal[:i]
			}
			if json.Valid([]byte(literal)) {
				column.Default = literal
			}
		}
		// The decoders know the empty default of a list or a map alone, and
		// a JSON column's DEFAULT holds any.
		if column.Default == "" && c.JSONKind != "" && c.Default != nil && (c.IsArray() || c.Def.TypeRef.IsMap) {
			// Verification refuses a default that is no JSON of the kind.
			text, _ := sqlutil.JSONKindDefault(*c.Default, c.JSONKind, c.Def.ValidateListMin, c.Def.ValidateListMax)
			column.Default = jsonExpression(text)
		}
	}
	if column.Type == "" {
		return column, fmt.Errorf("column %s has no TypeScript type", c.Name)
	}
	column.FilterType = filterType(c.Filter, column.Type)
	if column.FilterType != "" && column.Nullable {
		column.FilterType += " & NullFilter"
	}
	return column, nil
}

// jsonExpression is text, a JSON value, as a TypeScript expression: the text
// itself, but for one with a member __proto__, which an object literal takes
// for the object's prototype.
func jsonExpression(text string) string {
	if strings.Contains(text, `"__proto__"`) {
		return "JSON.parse(" + jsonQuote(text) + ")"
	}
	return text
}

// codecPaths are the codec's own decode paths a column takes (pgcodec's
// RowField): at most one.
func codecPaths(c ORMColumn) []string {
	var paths []string
	for _, p := range []struct {
		on   bool
		name string
	}{{c.Encrypted, "an envelope"}, {c.Vector, "a vector"}, {c.Numeric, "a decimal"}, {c.JSONText, "JSON text"}, {c.JSON, "JSON"}} {
		if p.on {
			paths = append(paths, p.name)
		}
	}
	return paths
}

// filterType is the TypeScript filter of a column of kind whose values are
// of type t, or "" for a column the filter does not hold.
func filterType(kind sqlutil.FilterKind, t string) string {
	switch kind {
	case sqlutil.FilterUUID:
		return "UuidFilter<" + t + ">"
	case sqlutil.FilterString:
		return "StringFilter<" + t + ">"
	case sqlutil.FilterJSON:
		return "JsonFilter<" + t + ">"
	case sqlutil.FilterInt, sqlutil.FilterFloat, sqlutil.FilterDecimal:
		return "NumberFilter<" + t + ">"
	case sqlutil.FilterDateTime:
		return "DateTimeFilter<" + t + ">"
	case sqlutil.FilterDate, sqlutil.FilterLocalDateTime:
		// A wall date-time's filter is a date's: its values are the
		// column's text, which Postgres reads as its type.
		return "DateFilter<" + t + ">"
	case sqlutil.FilterDuration:
		return "DurationFilter<" + t + ">"
	case sqlutil.FilterBool:
		return "BoolFilter"
	case sqlutil.FilterPoint:
		return "PointFilter"
	case sqlutil.FilterBlindIndex:
		return "BlindIndexFilter<" + t + ">"
	}
	if kind.IsList() {
		return "ListFilter<" + strings.TrimSuffix(t, "[]") + ">"
	}
	return ""
}

// fieldInfo is the field name of the type info, or nil.
func fieldInfo(info *TypeInfo, name string) *FieldInfo {
	if info == nil {
		return nil
	}
	for i := range info.Fields {
		if info.Fields[i].Name == name {
			return &info.Fields[i]
		}
	}
	return nil
}

// fieldType is the TypeScript type types.ts gives the field name of the
// type info, or "".
func fieldType(info *TypeInfo, name string) string {
	if f := fieldInfo(info, name); f != nil {
		return f.TSType
	}
	return ""
}

// knownTypeNames are the names the package's ./types entry exports, which
// orm.ts refers to through its namespace import, T.
func knownTypeNames(output *ModuleOutput) map[string]bool {
	known := map[string]bool{}
	for _, s := range output.Scalars {
		known[s.Symbol()] = true
	}
	for _, e := range output.Enums {
		known[e.Name] = true
	}
	for _, u := range output.Unions {
		known[u.Name] = true
	}
	for _, t := range output.Types {
		known[t.Name] = true
	}
	for _, t := range output.ImportedTypes {
		known[t.Name] = true
	}
	return known
}

var typeIdentifier = regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]*\b`)

// qualifyTypes is the type expression t with each name the types entry
// exports prefixed by T., orm.ts's namespace import of it; a property name
// or a builtin stays as it is.
func qualifyTypes(t string, known map[string]bool) string {
	return typeIdentifier.ReplaceAllStringFunc(t, func(name string) string {
		if known[name] {
			return "T." + name
		}
		return name
	})
}

// RuntimeTypes are the types orm.ts imports from the HTTP runtime's
// ./postgres entry, sorted: those its declarations use, each once.
func (o *ORMInfo) RuntimeTypes() []string {
	used := map[string]bool{"Orm": true, "OrmDefinition": true, "OrmOptions": true, "OrmPool": true, "OrmTx": true, "TableDefinition": true}
	if len(o.Queries) > 0 {
		used["QueryDefinition"] = true
	}
	if o.Rules != nil {
		used["RulesLayout"] = true
	}
	if o.References != "" {
		used["ReferencesMembers"] = true
	}
	if o.Attachments != "" {
		used["AttachmentsMembers"] = true
	}
	for _, q := range o.Queries {
		if q.Page != nil {
			used["QueryPageOptions"] = true
			used["RowPage"] = true
		}
	}
	for _, t := range append(slices.Clone(o.Tables), o.Views...) {
		if len(t.Relations) > 0 || len(t.Many) > 0 {
			used["Related"] = true
		}
		if t.Materialized {
			used["MaterializedViewRepository"] = true
		}
		if t.Encrypted {
			// reencrypt reseals rows, a write a read-only repository has
			// not (D139); its rows hold a SecretValue all the same.
			if !t.ReadOnly {
				used["EncryptedRepository"] = true
			}
			used["SecretValue"] = true
		}
		switch {
		case t.View, t.ReadOnly:
			used["ReadRepository"] = true
		case t.AuditChain != nil:
			used["AuditChainRepository"] = true
		case t.SoftDelete:
			used["SoftDeleteRepository"] = true
		default:
			used["Repository"] = true
		}
		if len(t.ReferencedBy) > 0 {
			used["ReferencedByFilter"] = true
		}
		if len(t.VectorFields) > 0 {
			used["VectorRepository"] = true
		}
		if t.HasVersion && !t.ReadOnly && !t.View && t.AuditChain == nil {
			used["OptimisticRepository"] = true
		}
		if t.History != nil {
			used["VersionedRepository"] = true
		}
		if t.Merge != nil {
			used["MergeableRepository"] = true
		}
		for _, use := range t.Uses {
			if len(use.Operations) > 0 {
				used["UseOperations"] = true
			}
			if len(use.TableOperations) > 0 {
				used["TableOperations"] = true
			}
			if len(use.View) > 0 {
				used["UseView"] = true
			}
		}
		if t.Deadlines {
			used["BehaviorDeadlines"] = true
		}
		if t.Changes {
			used["BehaviorChanges"] = true
		}
		if t.Events {
			used["BehaviorEvents"] = true
		}
		if t.NoUpserts {
			used["WithoutUpserts"] = true
		}
		if !t.View && !t.ReadOnly {
			for _, c := range t.UpdateColumns() {
				if c.IsIDList() {
					used["IdListUpdate"] = true
					break
				}
			}
		}
		for _, c := range t.Columns {
			if c.FilterType == "" {
				continue
			}
			// A filter without a type argument, PointFilter, ends where its
			// NullFilter begins.
			name, rest, _ := strings.Cut(c.FilterType, "<")
			name, _, _ = strings.Cut(name, " & ")
			used[name] = true
			if strings.Contains(rest, "NullFilter") || strings.HasSuffix(c.FilterType, "NullFilter") {
				used["NullFilter"] = true
			}
		}
	}
	out := make([]string, 0, len(used))
	for name := range used {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// ReadOnlyTables are the tables of orm.ts whose repositories only read:
// those of graph members' released rows (D139), which orm.ts's comment and
// the README then describe.
func (o *ORMInfo) ReadOnlyTables() []ORMTable {
	if o == nil {
		return nil
	}
	var out []ORMTable
	for _, t := range o.Tables {
		if t.ReadOnly {
			out = append(out, t)
		}
	}
	return out
}

// HasPreconditions reports whether a table of orm.ts has a use that takes
// a precondition (D16, D104), which its <Type>Preconditions types.
func (o *ORMInfo) HasPreconditions() bool {
	for _, t := range o.Tables {
		if len(t.Preconditions) > 0 {
			return true
		}
	}
	return false
}

// HasTableOperations reports whether a table's use has an operation of
// the table as a whole (D104), which its repository's member takes with no
// key.
func (o *ORMInfo) HasTableOperations() bool {
	for _, t := range o.Tables {
		if t.TableOperations() {
			return true
		}
	}
	return false
}

// UsesTypes reports whether a declaration of orm.ts refers to the
// package's ./types entry.
func (o *ORMInfo) UsesTypes() bool {
	if len(o.Queries) > 0 {
		return true
	}
	for _, t := range append(slices.Clone(o.Tables), o.Views...) {
		if strings.Contains(t.KeyType, "T.") {
			return true
		}
		for _, c := range t.Columns {
			if strings.Contains(c.Type, "T.") {
				return true
			}
		}
		for _, u := range t.Uses {
			for _, op := range slices.Concat(u.Operations, u.TableOperations) {
				if strings.Contains(op.Params, "T.") || strings.Contains(op.Result, "T.") {
					return true
				}
			}
		}
		for _, p := range t.Preconditions {
			if strings.Contains(p.Type, "T.") {
				return true
			}
		}
		for _, cb := range t.CreateBehaviors {
			if strings.Contains(cb.Type, "T.") {
				return true
			}
		}
	}
	return false
}

// RowType is the member's type in a row: an encrypted one's value in a
// SecretValue (D85), any other's its type.
func (c ORMColumn) RowType() string {
	if c.Encrypted {
		return "SecretValue<" + c.Type + ">"
	}
	return c.Type
}

// InputType is the member's type in a create or an update: an encrypted
// one's value, or a SecretValue of it, as a read holds it.
func (c ORMColumn) InputType() string {
	if c.Encrypted {
		return c.Type + " | SecretValue<" + c.Type + ">"
	}
	return c.Type
}

// IsIDList reports whether the column is a native UUID[] ID-list column that
// accepts concurrent-safe IdListUpdate deltas in updateOne (#814).
func (c ORMColumn) IsIDList() bool {
	return c.List && c.UUID && !c.JSON && !c.JSONText
}

// UpdateType is the member's type in an update: for a native UUID[] ID-list
// column (#814), either a full replacement list or an IdListUpdate delta;
// otherwise InputType.
func (c ORMColumn) UpdateType() string {
	if c.IsIDList() {
		elem := strings.TrimSuffix(c.Type, "[]")
		return "readonly " + elem + "[] | IdListUpdate<" + elem + ">"
	}
	return c.InputType()
}

// HasORM reports whether the package writes orm.ts.
func (o *ModuleOutput) HasORM() bool {
	return o.ORM != nil
}

// TableOperations reports whether a use of the table has an operation of
// the table as a whole (D104), which its repository's member takes with
// no key.
func (t ORMTable) TableOperations() bool {
	for _, use := range t.Uses {
		if len(use.TableOperations) > 0 {
			return true
		}
	}
	return false
}

// CreateColumns are the columns a create may set: every column but the
// audit fields, which the repository stamps, internal metadata, and the
// fields a behavior owns, which its core sets (D103), but for one a create
// gives (D147), which the core hands the behavior.
func (t ORMTable) CreateColumns() []ORMColumn {
	var out []ORMColumn
	for _, c := range t.Columns {
		if c.Internal || c.Audit != "" || (c.Owned && !c.Given) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// CreateOptional reports whether a create may leave the column unset: the
// database or the schema gives it a value, or it may be null.
func (c ORMColumn) CreateOptional() bool {
	return c.Auto || c.Default != "" || !c.Required || (c.Key && c.UUID)
}

// UpdateColumns are the columns an update may set: every column but the
// key, the audit fields, internal metadata and the fields a behavior owns,
// which only its operations change (D103).
func (t ORMTable) UpdateColumns() []ORMColumn {
	var out []ORMColumn
	for _, c := range t.Columns {
		if c.Key || c.Internal || c.Audit != "" || c.Owned {
			continue
		}
		out = append(out, c)
	}
	return out
}

// UpdatedBy returns the updatedBy column, which an update may name itself,
// or nil.
func (t ORMTable) UpdatedBy() *ORMColumn {
	for i := range t.Columns {
		if t.Columns[i].Audit == sqlutil.AuditUpdatedBy {
			return &t.Columns[i]
		}
	}
	return nil
}

// FilterColumns are the columns the filter holds conditions on.
func (t ORMTable) FilterColumns() []ORMColumn {
	var out []ORMColumn
	for _, c := range t.Columns {
		if c.FilterType != "" {
			out = append(out, c)
		}
	}
	return out
}

// OrderFields are the members findOne and findMany order by: every column
// but a relation's and an encrypted one's, whose envelopes have no order
// (D85).
func (t ORMTable) OrderFields() []string {
	var out []string
	for _, c := range t.Columns {
		if c.Relation == "" && !c.Encrypted {
			out = append(out, c.Member)
		}
	}
	return out
}

// SortFields are the members findPage orders by: the key, then each
// sortable column.
func (t ORMTable) SortFields() []string {
	out := []string{t.Key}
	for _, c := range t.Columns {
		if c.Sortable && !c.Key {
			out = append(out, c.Member)
		}
	}
	return out
}

// tsUnion is values as a TypeScript union of string literals.
func tsUnion(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = jsonQuote(v)
	}
	return strings.Join(quoted, " | ")
}

// Flags are the codec's and the repository's flags of the column, as
// orm.ts writes them: ", json: true" and the like.
func (c ORMColumn) Flags() string {
	var b strings.Builder
	flag := func(on bool, name string) {
		if on {
			b.WriteString(", " + name + ": true")
		}
	}
	flag(c.JSON, "json")
	flag(c.JSONText, "jsonText")
	if c.JSONKind != "" {
		b.WriteString(", jsonKind: " + jsonQuote(c.JSONKind))
	}
	flag(c.List, "list")
	flag(c.UUID, "uuid")
	flag(c.Timestamp, "timestamp")
	flag(c.Date, "date")
	flag(c.LocalDateTime, "localDateTime")
	flag(c.Int64, "int64")
	flag(c.Numeric, "numeric")
	flag(c.Point, "point")
	flag(c.Interval, "interval")
	flag(c.Vector, "vector")
	flag(c.Boolean, "boolean")
	flag(c.Binary, "binary")
	flag(c.Key, "key")
	flag(c.Auto, "auto")
	if c.Key && c.UUIDVersion != 0 {
		fmt.Fprintf(&b, ", uuidVersion: %d", c.UUIDVersion)
	}
	flag(c.Required, "required")
	flag(c.Internal, "internal")
	flag(c.Encrypted, "encrypted")
	if c.EncryptedTag != "" {
		b.WriteString(", encryptedTag: " + jsonQuote(c.EncryptedTag))
	}
	if c.BlindIndexColumn != "" {
		b.WriteString(", blindIndexColumn: " + jsonQuote(c.BlindIndexColumn))
		b.WriteString(", blindIndexQualified: " + jsonQuote(c.BlindIndexQualified))
	}
	if c.Audit != "" {
		b.WriteString(", audit: " + jsonQuote(c.Audit))
	}
	if c.Relation != "" {
		b.WriteString(", relation: " + jsonQuote(c.Relation))
	}
	if c.Link != nil {
		b.WriteString(", link: " + linkLiteral(c.Link))
	}
	if c.Default != "" {
		b.WriteString(", default: " + c.Default)
	}
	if len(c.Filter) > 0 {
		quoted := make([]string, len(c.Filter))
		for i, op := range c.Filter {
			quoted[i] = jsonQuote(op)
		}
		b.WriteString(", filter: [" + strings.Join(quoted, ", ") + "]")
	}
	flag(c.Sortable, "sortable")
	if c.RichText != "" {
		b.WriteString(", refuse: value => richTextProblems(value, " + c.RichText + ")")
	}
	if c.Dimensions > 0 {
		fmt.Fprintf(&b, ", dimensions: %d", c.Dimensions)
	}
	if c.Compare != "" {
		b.WriteString(", compare: " + jsonQuote(c.Compare))
	}
	return b.String()
}

// linkLiteral is a column's link as orm.ts writes it, the runtime's
// ColumnLink.
func linkLiteral(link *sqlutil.LinkMembers) string {
	out := "{ type: " + jsonQuote(link.Type)
	if link.Value != "" {
		out += ", value: " + jsonQuote(link.Value)
	}
	if len(link.Within) > 0 {
		pairs := make([]string, 0, len(link.Within))
		for _, mine := range slices.Sorted(maps.Keys(link.Within)) {
			pairs = append(pairs, mine+": "+jsonQuote(link.Within[mine]))
		}
		out += ", within: { " + strings.Join(pairs, ", ") + " }"
	}
	if link.Constraint != "" {
		out += ", constraint: " + jsonQuote(link.Constraint)
	}
	return out + " }"
}

// Definition is the key as orm.ts writes it in its table's uniqueKeys:
// its conflict target, the assignment of the update an upsert that sets
// nothing names, and the read of the rows that hold keys, or that it is a
// key over an expression and its read of the row that holds one (D89).
func (k ORMUniqueKey) Definition() string {
	out := "{ conflict: " + jsonQuote(k.Conflict) + ", keep: " + jsonQuote(k.Keep)
	if k.Rows != "" {
		out += ", rows: " + jsonQuote(k.Rows)
	}
	if k.Held != "" {
		out += ", held: " + jsonQuote(k.Held)
	}
	if k.Expression {
		out += ", expression: true"
	}
	if k.Batch != nil {
		out += ", batch: { key: " + jsonQuote(k.Batch.Key) + ", eval: " + jsonQuote(k.Batch.Eval) + ", rows: " + jsonQuote(k.Batch.Rows)
		if len(k.Batch.Types) > 0 {
			types := make([]string, len(k.Batch.Types))
			for i, typ := range k.Batch.Types {
				types[i] = jsonQuote(typ)
			}
			out += ", types: [" + strings.Join(types, ", ") + "]"
		}
		out += " }"
	}
	return out + " }"
}

// NearestSettingDefinitions are the settings of a vector index's scan as
// orm.ts writes them in the ORM's nearest settings (D89): each one's
// option, its call, and the values it takes or the range of an integer.
func (o *ORMInfo) NearestSettingDefinitions() []string {
	out := make([]string, len(o.NearestSettings))
	for i, setting := range o.NearestSettings {
		def := "{ option: " + jsonQuote(setting.Option) + ", sql: " + jsonQuote(setting.SQL)
		if len(setting.Values) > 0 {
			quoted := make([]string, len(setting.Values))
			for j, v := range setting.Values {
				quoted[j] = jsonQuote(v)
			}
			def += ", values: [" + strings.Join(quoted, ", ") + "]"
		} else {
			def += fmt.Sprintf(", min: %d, max: %d", setting.Min, setting.Max)
		}
		out[i] = def + " }"
	}
	return out
}

// ORMEvent is one @event of a table as the generated repository's
// definition carries it (D153): its kind, the members its payload carries,
// the member a notice is titled by, and its default urgency.
type ORMEvent struct {
	Kind    string
	Payload []string
	Title   string
	Urgency string
}

// eventsOf is td's events, each with its default urgency.
func eventsOf(td *ir.TypeDef) []ORMEvent {
	var out []ORMEvent
	for _, event := range td.Events {
		if event == nil {
			continue
		}
		urgency := event.Urgency
		if urgency == "" {
			urgency = ir.UrgencyNormal
		}
		out = append(out, ORMEvent{Kind: event.Kind, Payload: event.Payload, Title: event.Title, Urgency: urgency})
	}
	return out
}

// notifierPartOf is what td is to the notifier (D153), or "".
func notifierPartOf(td *ir.TypeDef) string {
	switch {
	case td.ChannelIdentities != nil:
		return "channelIdentities"
	case td.Notifier != nil:
		return td.Notifier.Part
	}
	return ""
}
