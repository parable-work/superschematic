// Package sqlgen generates PostgreSQL DDL (create.sql / drop.sql) for a
// schema's database tables.
//
// This is the v2 port of the v1 sqlgen generator onto the refactored Schema
// IR: tables are selected by TypeDef.Role == DBTable (instead of treating
// every object type in a DB-kind schema as a table), base classes that other
// types extend are skipped because their fields arrive pre-flattened on the
// subclasses, table iteration is deterministic (sorted by type name), scalar
// SQL types come from ir.ScalarDef.TypeMappings via the shared codegen
// mapping, and v1's builtin-scalar special cases (UserID) are gone: foreign
// keys come exclusively from object-type references, @relation, @hasMany,
// and @manyToMany.
package sqlgen

import (
	"embed"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

// postgresTypeExtensions maps PostgreSQL types to the extension they require.
// POINT, Geo.Location's column, is one of Postgres's own geometric types and
// needs none; geography and geometry are PostGIS's.
var postgresTypeExtensions = map[string]string{
	"citext":    "citext",
	"ltree":     "ltree",
	"geography": "postgis",
	"geometry":  "postgis",
	"vector":    "vector",
	"halfvec":   "vector",
}

// opclassExtensions maps an operator class an @index names (ops) to the
// extension that defines it.
var opclassExtensions = map[string]string{
	"gin_trgm_ops":  "pg_trgm",
	"gist_trgm_ops": "pg_trgm",
}

// RLSPolicy describes PostgreSQL Row-Level Security configuration for a
// tenant-scoped table (#923).
type RLSPolicy struct {
	TableName       string
	QuotedTableName string
	PolicyName      string
	UsingExpr       string
	WithCheckExpr   string
}

const (
	tenantIDQuoted     = `"tenant_id"`
	tenantRLSIsolation = `current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid`
)

func buildTenantRLS(tableName string) *RLSPolicy {
	return &RLSPolicy{
		TableName:       tableName,
		QuotedTableName: sqlutil.QuoteIdentifierAlways(tableName),
		PolicyName:      serverConstraintName(tableName + "_tenant_isolation"),
		UsingExpr:       tenantRLSIsolation,
		WithCheckExpr:   tenantRLSIsolation,
	}
}

// Table represents a database table.
type Table struct {
	Name              string
	QuotedName        string
	OriginalName      string
	Doc               string
	Columns           []Column
	PrimaryKey        string
	PrimaryKeyColumns []string
	Unique            [][]string
	ForeignKeys       []ForeignKey
	Indexes           []Index

	// Checks are the CHECK constraints the fields' enums and Validate rules
	// give their columns, in column order (D83), then those of the type's
	// @check declarations, which each read several.
	Checks []Check

	// SearchFields lists column names marked @searchField; they feed the
	// generated search_text column and its trigram index.
	SearchFields []string

	// TenantScoped reports whether the table carries a tenant_id column and
	// row-level tenant isolation (#923). TenantTable is the SQL table name of
	// the schema's @tenant table, and RLS holds the Postgres RLS policy.
	TenantScoped bool
	TenantTable  string
	RLS          *RLSPolicy
}

// Index represents a database index.
type Index struct {
	Name string
	// Columns are the columns the index's keys read, each once, in the keys'
	// order: the keys themselves, unless Keys says more.
	Columns []string
	// Keys are the index's keys, in order, when one of them is an
	// expression or in descending order; nil when each is one of Columns.
	Keys   []IndexKey
	Type   string // BTREE, GIST, GIN, BRIN, HNSW, IVFFLAT
	Unique bool

	// Include are the columns the index keeps beside its keys, which
	// INCLUDE lists.
	Include []string

	// NullsNotDistinct writes NULLS NOT DISTINCT: nulls collide in the
	// unique index (@index's nullsNotDistinct, D125).
	NullsNotDistinct bool

	// Where is an optional partial-index predicate (without the WHERE
	// keyword): @index's where, and "deleted_at IS NULL" for unique indexes
	// on soft-deletable tables that do not count deleted rows.
	Where string

	// Opclass is the operator class each of Columns is indexed with
	// (@index's ops); empty is the method's default. Keys have their own.
	Opclass string
	// InTransaction is set by @index's concurrently: false: a migration plan
	// builds the index inside its step's transaction.
	InTransaction bool
	// With are a vector index's storage parameters (@index's m,
	// efConstruction and lists, D84), "m = 16, ef_construction = 64", or
	// empty for the method's defaults.
	With string

	// Referred is a unique index that a foreign key refers to, which the
	// constraint needs when it is made (markReferred).
	Referred bool
}

// Statement is the CREATE INDEX of the index on table, quoted.
func (idx Index) Statement(table string) string {
	var b strings.Builder
	b.WriteString("CREATE ")
	if idx.Unique {
		b.WriteString("UNIQUE ")
	}
	b.WriteString("INDEX " + sqlutil.QuoteIdentifier(idx.Name) + " ON " + table + " USING " + idx.Type + " (" + idx.Elements() + ")")
	if len(idx.Include) > 0 {
		b.WriteString(" INCLUDE (" + idx.IncludeList() + ")")
	}
	if idx.NullsNotDistinct {
		b.WriteString(" NULLS NOT DISTINCT")
	}
	if idx.With != "" {
		b.WriteString(" WITH (" + idx.With + ")")
	}
	if idx.Where != "" {
		b.WriteString(" WHERE " + idx.Where)
	}
	return b.String() + ";"
}

// IndexKey is one key of an index: a column, or an expression over the
// table's columns.
type IndexKey struct {
	// Column is the key's column, quoted; "" for an expression.
	Column     string
	Expression string
	// Opclass is the key's operator class; "" is the method's default.
	Opclass string
	// Desc orders the key from its highest value to its lowest, and
	// NullsLast puts the rows that have none at the end, where a generated
	// list has them (D112). Postgres begins a descending key with them.
	Desc      bool
	NullsLast bool
}

// KeyList is the index's keys, in order, whether or not one is more than its
// column.
func (idx Index) KeyList() []IndexKey {
	if len(idx.Keys) > 0 {
		return idx.Keys
	}
	keys := make([]IndexKey, len(idx.Columns))
	for i, column := range idx.Columns {
		keys[i] = IndexKey{Column: column, Opclass: idx.Opclass}
	}
	return keys
}

// Elements is the index's element list as CREATE INDEX writes it inside its
// parentheses: each column, or expression in parentheses, followed by its
// operator class when there is one, and by its order when it descends.
func (idx Index) Elements() string {
	keys := idx.KeyList()
	elements := make([]string, len(keys))
	for i, key := range keys {
		elements[i] = sqlutil.IndexElement(key.Column, key.Expression, key.Opclass, key.Desc, key.NullsLast)
	}
	return strings.Join(elements, ", ")
}

// IncludeList is the columns the index keeps beside its keys, as CREATE INDEX
// lists them.
func (idx Index) IncludeList() string { return strings.Join(idx.Include, ", ") }

// Check is a CHECK constraint over one column: the values the field's enum
// allows, or the bounds of its Validate rules (D83).
type Check struct {
	// Name is the identifier Postgres creates (sqlutil.CheckName, cut as a
	// foreign key's is).
	Name string
	// Column is the column the check holds, "" for a @check declaration's.
	Column string
	// Spec is the rule; Expression its predicate as Postgres writes it.
	Spec       sqlutil.Check
	Expression string
}

// Column represents a table column.
type Column struct {
	Name       string
	QuotedName string
	// Origin is the schema field the column stores ("Order.total"): a
	// relation's foreign-key column has the relation field's origin, and the
	// column @hasMany adds to the other table has the @hasMany field's.
	// Empty for a column the generator adds on its own (an added id,
	// _version, a history or join table's columns).
	Origin        string
	Type          string
	Nullable      bool
	Unique        bool
	IsPrimaryKey  bool
	AutoGenerated bool
	DefaultValue  string
}

// ForeignKey represents a foreign key constraint.
type ForeignKey struct {
	// ConstraintName is the identifier PostgreSQL will create, stamped by
	// assignForeignKeyNames once every pass has finished adding foreign keys.
	ConstraintName  string
	Column          string
	QuotedColumn    string
	RefTable        string
	QuotedRefTable  string
	RefColumn       string
	QuotedRefColumn string
	// Columns, QuotedColumns, RefColumns, and QuotedRefColumns hold the full
	// column lists for multi-column foreign keys (such as composite
	// same-tenant foreign keys). Empty falls back to the single-column fields.
	Columns          []string
	QuotedColumns    []string
	RefColumns       []string
	QuotedRefColumns []string
	// OnDelete is the FK ON DELETE action. Empty is treated as CASCADE by the
	// template (the historical default).
	OnDelete string
	// SetNullColumns and QuotedSetNullColumns name the nullable column subset
	// for PostgreSQL 15+ ON DELETE SET NULL ("<col>") on composite FKs (#923).
	SetNullColumns       []string
	QuotedSetNullColumns []string
	// Deferrable is a link that holds pairs of fields too (within): it is
	// checked as every other key, at the end of each statement, and a merge
	// that moves both sides of a pair may have it wait until it is done.
	Deferrable bool
}

// AllColumns returns the unquoted referencing column names.
func (fk ForeignKey) AllColumns() []string {
	if len(fk.Columns) > 0 {
		return fk.Columns
	}
	return []string{fk.Column}
}

// AllQuotedColumns returns the quoted referencing column names.
func (fk ForeignKey) AllQuotedColumns() []string {
	if len(fk.QuotedColumns) > 0 {
		return fk.QuotedColumns
	}
	return []string{fk.QuotedColumn}
}

// AllRefColumns returns the unquoted referenced column names.
func (fk ForeignKey) AllRefColumns() []string {
	if len(fk.RefColumns) > 0 {
		return fk.RefColumns
	}
	return []string{fk.RefColumn}
}

// AllQuotedRefColumns returns the quoted referenced column names.
func (fk ForeignKey) AllQuotedRefColumns() []string {
	if len(fk.QuotedRefColumns) > 0 {
		return fk.QuotedRefColumns
	}
	return []string{fk.QuotedRefColumn}
}

// OnDeleteClause renders the ON DELETE action (without the "ON DELETE "
// prefix), including the column list for composite SET NULL constraints.
func (fk ForeignKey) OnDeleteClause() string {
	action := fk.OnDelete
	if action == "" {
		action = "CASCADE"
	}
	if action == "SET NULL" && len(fk.QuotedSetNullColumns) > 0 {
		return "SET NULL (" + strings.Join(fk.QuotedSetNullColumns, ", ") + ")"
	}
	return action
}

// JoinTable represents a many-to-many join table.
type JoinTable struct {
	Name              string
	QuotedName        string
	LeftTable         string
	QuotedLeftTable   string
	LeftColumn        string
	QuotedLeftColumn  string
	LeftColumnType    string
	RightTable        string
	QuotedRightTable  string
	RightColumn       string
	QuotedRightColumn string
	RightColumnType   string

	// LeftConstraintName and RightConstraintName are the identifiers PostgreSQL
	// will create for the two join-table foreign keys.
	LeftConstraintName  string
	RightConstraintName string

	// OriginalField is the schema field that declared the relationship.
	OriginalField string

	// LeftRef, RightRef, QuotedLeftRef, and QuotedRightRef are the key columns
	// of the two tables the foreign keys reference.
	LeftRef        string
	RightRef       string
	QuotedLeftRef  string
	QuotedRightRef string

	// Multi-tenancy metadata when either joined table is @tenantScoped (#923).
	TenantScoped         bool
	LeftTenantScoped     bool
	RightTenantScoped    bool
	TenantTable          string
	QuotedTenantTable    string
	TenantRef            string
	QuotedTenantRef      string
	TenantConstraintName string
	RLS                  *RLSPolicy
}

// HistoryTable represents the generated append-only history table and capture
// trigger metadata for a versioned source table.
type HistoryTable struct {
	Name                   string
	QuotedName             string
	SourceTableName        string
	QuotedSourceTableName  string
	KeyColumn              string
	QuotedKeyColumn        string
	KeyColumnType          string
	UniqueIndexName        string
	VersionIndexName       string
	RecordedIndexName      string
	RetentionIndexName     string
	FunctionName           string
	PruneFunctionName      string
	VersionTriggerName     string
	WriteTriggerName       string
	DeleteTriggerName      string
	RetentionDays          int
	PartitionBy            string
	DefaultPartitionName   string
	QuotedDefaultPartition string

	// ActorColumn is the column a delete tombstone's image takes its actor
	// in: deleted_by when the table has one, else updated_by, else empty (no
	// actor). ActorColumnType is its SQL type, which the setting's text is
	// cast to. ActorSetting is the transaction-local setting the trigger
	// reads the actor from (Options.HistoryActorSetting).
	ActorColumn       string
	QuotedActorColumn string
	ActorColumnType   string
	ActorSetting      string

	// PruneKeep adds one NOT EXISTS exclusion per entry to the generated prune
	// function, so externally referenced (key, _version) pairs survive.
	PruneKeep []PruneKeepRef

	// ExcludedColumns are the columns @versioned({ exclude }) leaves out of
	// every history image; ExcludeArray is them as a SQL text[] literal the
	// capture function subtracts from each image. Both are empty when
	// nothing is excluded.
	ExcludedColumns []string
	ExcludeArray    string

	// TenantScoped and RLS carry multi-tenancy metadata from the source table (#923).
	TenantScoped bool
	RLS          *RLSPolicy
}

// OptimisticTable is the version bump an @optimistic table gets: the
// _version column and a BEFORE UPDATE trigger, with no history.
type OptimisticTable struct {
	TableName       string
	QuotedTableName string
	FunctionName    string
	TriggerName     string
}

// PruneKeepRef is the quoted referencing-table metadata for one of the prune
// function's pinned-row exclusions.
type PruneKeepRef struct {
	// Alias disambiguates this exclusion's subquery from the others.
	Alias               string
	QuotedTable         string
	QuotedKeyColumn     string
	QuotedVersionColumn string
}

// DDLOutput contains all the generated DDL.
type DDLOutput struct {
	SchemaName    string
	Extensions    []string
	Tables        []Table
	JoinTables    []JoinTable
	HistoryTables []HistoryTable
	// OptimisticTables are the @optimistic tables, in table order.
	OptimisticTables []OptimisticTable
	// EnqueueTriggers are the tables' @enqueueOnChange declarations, by
	// table and queue (enqueue.go, D80).
	EnqueueTriggers []EnqueueTrigger
	// SubscriptionTriggers are the tables' @notifyChanges pg_notify triggers,
	// by table (notify.go, #696).
	SubscriptionTriggers []SubscriptionTrigger
	// ChangeTriggers are the change triggers of the tables whose writes
	// behaviors hear, by table (changes.go, D103).
	ChangeTriggers []ChangeTrigger
	// TargetChangeTriggers are the triggers a relative recurrence's target
	// table keeps, by target and recurring table (relative_changes.go, #626).
	TargetChangeTriggers []TargetChangeTrigger
	// StateGuards are the guards of the tables' @stateMachine declarations,
	// by table and column (state_guard.go, D118).
	StateGuards []StateGuard
	// Fences are the triggers of the tables' @fenced declarations, by table
	// and column (fence.go, D119).
	Fences []Fence
	// ErasureFenceHelper is the Postgres fenced-root check function
	// erasure_is_root_fenced(root_type, root_id), and ErasureFenceTriggers
	// are the triggers that fail writes against fenced roots (#926).
	ErasureFenceHelper   *ErasureFenceHelper
	ErasureFenceTriggers []ErasureFenceTrigger
	// AudienceTriggers resolve each @audience table's effective audience,
	// and AudienceCascades resolve a parent's children's again when it
	// changes, by table (audience.go, D156).
	AudienceTriggers []AudienceTrigger
	AudienceCascades []AudienceCascade
	// TeamMemberChecks refuse self-membership and members that name no user
	// or team, and TeamMemberClears remove memberships of deleted users and
	// teams (team_members.go, #809).
	TeamMemberChecks []TeamMemberCheck
	TeamMemberClears []TeamMemberClear
	// DirectoryGuards refuse a write of a team an issuer's directory keeps,
	// or of its members, that is not the directory sync's (directory.go,
	// #1323).
	DirectoryGuards []DirectoryGuard

	// AuditImmutabilities enforce append-only immutability on @auditChain,
	// chained @accessLog, and decision receipt tables (#925).
	AuditImmutabilities []AuditImmutability
	// ReferencesClears clear the references to a deleted row, by target
	// table, and AttachmentsReleases enqueue the release of a deleted
	// file's object, by attachments table (rowrefs.go, D154).
	ReferencesClears    []ReferencesClear
	AttachmentsReleases []AttachmentsRelease
	// ReferencesDocuments keep the references a table's documents hold, by
	// table (rowrefs_document.go, #1348).
	ReferencesDocuments []ReferencesDocument
	// MentionsTriggers keep whom a table's documents mention and enqueue
	// those a write adds, by table (mentions.go, #1348).
	MentionsTriggers []MentionsTrigger
	// SearchTriggers keep the search index rows of each @searchable
	// table, and SearchChildTriggers enqueue a row whose conversation or
	// files changed (searchable.go, D155).
	SearchTriggers      []SearchTrigger
	SearchChildTriggers []SearchChildTrigger
	Projections         []ProjectionView
	Timestamp           string

	// RawSQL is the schema's raw SQL that runs on Postgres, in the order it
	// runs (sqlutil.OrderRawSQL, D83): the pieces that run after the tables,
	// then those that run after every object the schema declares.
	RawSQL []sqlutil.RawSQL

	// MetadataKeyPrefix prefixes the keys of the projection Arrow schemas'
	// metadata (Options.MetadataKeyPrefix).
	MetadataKeyPrefix string

	// RoleSeeds are the roles a UserRole table's @seedRoles declares, in
	// declaration order (seeds.go, D88).
	RoleSeeds []RoleSeed

	// SeedRows are the rows each table's @seedRows declares, in table
	// order, then declaration order (seed_rows.go, #625).
	SeedRows []SeedRow

	// BehaviorWake is the schema's half of the database's wake table, for
	// a service whose outputs.sql.behaviorWake names its schema (wake.go,
	// #1095); nil for every other.
	BehaviorWake *BehaviorWake

	// RowRuleViews are the tables' row-rule views, by table, and
	// RowRuleFunctions the functions they call (rowrule.go, #1097).
	RowRuleViews     []RowRuleView
	RowRuleFunctions []RowRuleFunction
}

// RLSPolicies returns all non-nil RLS policies across entity/queue tables,
// join tables, and history tables, in deterministic DDL order.
func (d *DDLOutput) RLSPolicies() []*RLSPolicy {
	if d == nil {
		return nil
	}
	var out []*RLSPolicy
	for i := range d.Tables {
		if d.Tables[i].RLS != nil {
			out = append(out, d.Tables[i].RLS)
		}
	}
	for i := range d.JoinTables {
		if d.JoinTables[i].RLS != nil {
			out = append(out, d.JoinTables[i].RLS)
		}
	}
	for i := range d.HistoryTables {
		if d.HistoryTables[i].RLS != nil {
			out = append(out, d.HistoryTables[i].RLS)
		}
	}
	return out
}

// Options configures DDL generation.
type Options struct {
	// SchemaName is the service name (e.g. "web-db").
	SchemaName string

	// Dependencies contains declared service schemas used to resolve
	// platform defaults owned beside imported object types.
	Dependencies map[string]*ir.Schema

	// Clock stamps the generated output.
	Clock codegen.Clock

	// ViewOwner is the Postgres role the generated projection migrations
	// create their views as (SET ROLE around the DDL). Empty creates them as
	// the migration runner. It must be a plain lowercase identifier.
	ViewOwner string

	// ViewOwners maps a projection's pool schema name to the Postgres role
	// its migrations create the view as, overriding ViewOwner for that pool.
	// Pools absent from the map fall back to ViewOwner. Keys and values must
	// be plain lowercase identifiers.
	ViewOwners map[string]string

	// SourceSchema is the Postgres schema that holds the tables the
	// projection views read: the source table and every joined table are
	// selected as schema.table, so a view does not depend on the migration
	// runner's search_path. Empty leaves them unqualified. It must be a
	// plain lowercase identifier.
	SourceSchema string

	// MetadataKeyPrefix prefixes the keys of the projection Arrow schemas'
	// metadata (Naming.MetadataKeyPrefix). Empty means "superschematic.".
	MetadataKeyPrefix string

	// HistoryActorSetting names the transaction-local setting the history
	// trigger reads a hard delete's actor from (Naming.HistoryActorSetting).
	// Empty means DefaultHistoryActorSetting.
	HistoryActorSetting string

	// DDL says which defaults and checks a column takes beyond its type
	// (the naming file's [sql] table). The zero value is the core's DDL.
	DDL sqlutil.DDLPolicy

	// StateGuardTerminal and StateGuardRefused are the messages a
	// @stateMachine's Postgres guard raises (the naming file's
	// state_guard_terminal and state_guard_refused): {column} is the
	// guarded table.column, and the two % signs the old and the new
	// value. Empty means the core's messages.
	StateGuardTerminal string
	StateGuardRefused  string

	// NaiveProjectionTimestamps gives a projection's TIMESTAMPTZ column
	// the Arrow type Timestamp(Microsecond) without a zone (the naming
	// file's sql.projection_timestamptz = "naive"). False gives it the
	// zone "UTC".
	NaiveProjectionTimestamps bool

	// BehaviorWakeSchema is the coordination schema that holds the
	// database's behavior wake table (outputs.sql.behaviorWake.schema,
	// #1095). Empty writes no wake table and no wake trigger.
	BehaviorWakeSchema string

	// RowRuleViews are the row rules of the tables that take a row-rule
	// view, by table type (outputs.sql.rowRuleViews, #1097). Empty writes
	// none unless DefaultRowRulePermission is set.
	RowRuleViews map[string]RowRule

	// DefaultRowRulePermission, when non-empty, generates a permission-only
	// security_barrier row-rule view (<table>_row_rule) for every eligible
	// DB table not already listed in RowRuleViews.
	DefaultRowRulePermission string
}

// plainIdentifierPattern constrains Options.ViewOwner to a plain role name
// and Options.SourceSchema to a plain schema name.
var plainIdentifierPattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// DefaultMetadataKeyPrefix is the metadata key prefix when Options leaves it
// empty; it matches naming.Default().
const DefaultMetadataKeyPrefix = "superschematic."

// DefaultHistoryActorSetting is the history actor setting when Options
// leaves it empty; it matches naming.Default().
const DefaultHistoryActorSetting = "superschematic.history_actor_id"

// Generate generates PostgreSQL DDL from a v2 IR schema. Returns nil when
// the schema declares no database tables and no queues. A queue's table
// follows the tables (queues.go, D53).
func Generate(schema *ir.Schema, opts Options) (*DDLOutput, error) {
	if opts.Clock == nil {
		opts.Clock = codegen.DefaultClock()
	}

	scalarMapping := sqlutil.ScalarSQLTypes(schema)
	compositeDefaults, err := collectCompositeDefaults(schema, opts.Dependencies)
	if err != nil {
		return nil, err
	}
	tableTypes, err := tableTypeDefs(schema)
	if err != nil {
		return nil, err
	}
	queueTypes := schema.Queues()
	if len(tableTypes) == 0 && len(queueTypes) == 0 {
		return nil, nil
	}

	tables := make([]Table, 0, len(tableTypes)+len(queueTypes))
	usedScalars := make(map[string]bool)
	for _, typeDef := range tableTypes {
		table, err := convertTypeToTable(typeDef, schema, opts.Dependencies, scalarMapping, compositeDefaults, opts.DDL)
		if err != nil {
			return nil, fmt.Errorf("failed to convert type %s to table: %w", typeDef.Name, err)
		}
		tables = append(tables, table)
		for _, col := range table.Columns {
			usedScalars[col.Type] = true
		}
	}

	// Second pass: add FK columns on the "many" side of @hasMany.
	tableMap := make(map[string]*Table, len(tables))
	for i := range tables {
		tableMap[tables[i].OriginalName] = &tables[i]
	}

	for _, typeDef := range tableTypes {
		for _, field := range typeDef.Fields {
			if field.JsonField || field.TypeRef.IsMap || !field.TypeRef.IsArray {
				continue
			}
			if !field.HasMany || field.ManyToMany {
				continue
			}

			targetTable := tableMap[field.TypeRef.Name]
			if targetTable == nil {
				continue
			}

			parentTableName := sqlutil.TableName(typeDef)
			fkColumnName := parentTableName + "_id"

			columnExists := false
			for _, col := range targetTable.Columns {
				if col.Name == fkColumnName {
					columnExists = true
					break
				}
			}
			if columnExists {
				continue
			}

			targetTable.Columns = append(targetTable.Columns, Column{
				Name:       fkColumnName,
				QuotedName: sqlutil.QuoteIdentifier(fkColumnName),
				Origin:     typeDef.Name + "." + field.Name,
				Type:       keyFieldType(schema, typeDef, scalarMapping),
				Nullable:   !field.Required,
			})
			parentKey := sqlutil.KeyColumnOf(typeDef)
			targetTable.ForeignKeys = append(targetTable.ForeignKeys, ForeignKey{
				Column:          fkColumnName,
				QuotedColumn:    sqlutil.QuoteIdentifier(fkColumnName),
				RefTable:        parentTableName,
				QuotedRefTable:  sqlutil.QuoteIdentifier(parentTableName),
				RefColumn:       parentKey,
				QuotedRefColumn: sqlutil.QuoteIdentifier(parentKey),
				// @hasMany back-ref: no RelationDef to read; stays CASCADE.
				OnDelete: "CASCADE",
			})
		}
	}

	// Ensure all tables have a primary key before tenant scoping and FK naming.
	for i := range tables {
		table := &tables[i]
		if table.PrimaryKey != "" {
			continue
		}
		idColumn := Column{
			Name:          "id",
			QuotedName:    sqlutil.QuoteIdentifier("id"),
			Type:          "UUID",
			Nullable:      false,
			IsPrimaryKey:  true,
			AutoGenerated: true,
			DefaultValue:  "gen_random_uuid()",
		}
		table.Columns = append([]Column{idColumn}, table.Columns...)
		table.PrimaryKey = idColumn.QuotedName
	}

	// The pairs of fields a link holds on both rows (within).
	if err := addPartners(tableTypes, tableMap); err != nil {
		return nil, err
	}

	// Apply row-level multi-tenancy DDL transformations (#923) to every
	// @tenantScoped entity table when a @tenant table is present.
	if tenantTable := schema.TenantTable(); tenantTable != nil {
		byTableName := make(map[string]*ir.TypeDef, len(tableTypes))
		for _, td := range tableTypes {
			byTableName[sqlutil.TableName(td)] = td
		}
		for i, typeDef := range tableTypes {
			if typeDef.TenantScoped {
				applyTenantScoping(&tables[i], typeDef, tenantTable, byTableName)
			}
		}
	}

	markReferred(tables)

	// Collect join tables for @manyToMany relationships.
	var joinTables []JoinTable
	for _, typeDef := range tableTypes {
		for _, field := range typeDef.Fields {
			if field.JsonField || field.TypeRef.IsMap || !field.TypeRef.IsArray || !field.ManyToMany {
				continue
			}
			if tableMap[field.TypeRef.Name] == nil {
				continue
			}
			joinTables = append(joinTables, buildJoinTable(typeDef.Name, field, field.TypeRef.Name, schema, scalarMapping))
		}
	}

	// Stamp foreign key constraint names now that every pass has finished
	// adding them.
	for i := range tables {
		if err := assignForeignKeyNames(&tables[i]); err != nil {
			return nil, err
		}
		if err := assignCheckNames(&tables[i]); err != nil {
			return nil, err
		}
	}
	for i := range joinTables {
		jt := &joinTables[i]
		jt.LeftConstraintName = serverConstraintName("fk_" + jt.Name + "_" + jt.LeftColumn)
		jt.RightConstraintName = serverConstraintName("fk_" + jt.Name + "_" + jt.RightColumn)
		if jt.LeftConstraintName == jt.RightConstraintName {
			return nil, fmt.Errorf(
				"join table %s: both foreign keys generate the constraint name %q; shorten one of the joined table names",
				jt.Name, jt.LeftConstraintName)
		}
		if jt.TenantScoped {
			jt.TenantConstraintName = serverConstraintName("fk_" + jt.Name + "_" + ir.TenantIDColumn)
			if jt.TenantConstraintName == jt.LeftConstraintName || jt.TenantConstraintName == jt.RightConstraintName {
				return nil, fmt.Errorf(
					"join table %s: tenant foreign key generates colliding constraint name %q; shorten one of the joined table names",
					jt.Name, jt.TenantConstraintName)
			}
		}
	}

	historyActorSetting := opts.HistoryActorSetting
	if historyActorSetting == "" {
		historyActorSetting = DefaultHistoryActorSetting
	}
	var historyTables []HistoryTable
	var optimisticTables []OptimisticTable
	for _, typeDef := range tableTypes {
		if !typeDef.Versioned && !typeDef.Optimistic {
			continue
		}

		table := tableMap[typeDef.Name]
		if table == nil {
			continue
		}
		injectVersionColumn(table)
		if !typeDef.Versioned {
			optimisticTables = append(optimisticTables, OptimisticTable{
				TableName:       table.Name,
				QuotedTableName: table.QuotedName,
				FunctionName:    table.Name + "_bump_version",
				TriggerName:     "trg_" + table.Name + "_bump_version",
			})
			continue
		}
		historyTable, err := buildHistoryTable(*table, typeDef, historyActorSetting)
		if err != nil {
			return nil, fmt.Errorf("failed to build history table for %s: %w", typeDef.Name, err)
		}
		historyTables = append(historyTables, historyTable)
	}

	// Each queue's table, after the tables, whose history and version
	// columns are in place: no table references it, and it references none
	// (D53).
	for _, typeDef := range queueTypes {
		table, err := convertQueueToTable(typeDef, schema, opts.Dependencies, scalarMapping, compositeDefaults, opts.DDL)
		if err != nil {
			return nil, err
		}
		for _, other := range tables {
			if other.Name == table.Name {
				return nil, fmt.Errorf("queue %s's table is %s, the name of the table of %s; rename one of them", typeDef.Name, table.Name, other.OriginalName)
			}
		}
		tables = append(tables, table)
		for _, col := range table.Columns {
			usedScalars[col.Type] = true
		}
	}
	enqueueTriggers, err := buildEnqueueTriggers(tableTypes, tables, schema)
	if err != nil {
		return nil, err
	}
	subscriptionTriggers, err := buildSubscriptionTriggers(tableTypes, tables)
	if err != nil {
		return nil, err
	}
	models := behaviorlayout.NewModels(schema)
	changeTriggers, err := buildChangeTriggers(tableTypes, tables, schema, models)
	if err != nil {
		return nil, err
	}
	targetChangeTriggers, err := buildTargetChangeTriggers(tableTypes, tables, changeTriggers, schema, models)
	if err != nil {
		return nil, err
	}
	stateGuards, err := buildStateGuards(tableTypes, tables, opts)
	if err != nil {
		return nil, err
	}
	fences, err := buildFences(tableTypes, tables)
	if err != nil {
		return nil, err
	}
	erasureFenceHelper, erasureFenceTriggers, err := buildErasureFences(schema, tables)
	if err != nil {
		return nil, err
	}
	audienceTriggers, audienceCascades, err := buildAudience(schema, tableTypes, tables)
	if err != nil {
		return nil, err
	}
	teamMemberChecks, teamMemberClears, err := buildTeamMembers(schema, tableTypes, tables)
	if err != nil {
		return nil, err
	}
	directoryGuards, err := buildDirectoryGuards(schema, tableTypes, tables)
	if err != nil {
		return nil, err
	}
	auditImmutabilities, err := buildAuditImmutabilities(tableTypes, tables)
	if err != nil {
		return nil, err
	}
	referencesClears, referencesDocuments, attachmentsReleases, err := buildRowFeatures(schema, tableTypes, tables)
	if err != nil {
		return nil, err
	}
	mentionsTriggers, err := buildMentions(schema, tableTypes, tables)
	if err != nil {
		return nil, err
	}
	searchTriggers, searchChildTriggers, err := buildSearchables(schema, tableTypes, tables)
	if err != nil {
		return nil, err
	}
	roleSeeds, err := buildRoleSeeds(tableTypes, tables)
	if err != nil {
		return nil, err
	}
	seedRows, err := buildSeedRows(tableTypes, tables)
	if err != nil {
		return nil, err
	}
	behaviorWake, err := buildBehaviorWake(opts.BehaviorWakeSchema, schema, tables)
	if err != nil {
		return nil, err
	}
	projections, err := buildProjections(schema, opts.Dependencies, tableMap, scalarMapping, opts.NaiveProjectionTimestamps)

	if err != nil {
		return nil, err
	}
	if opts.ViewOwner != "" && !plainIdentifierPattern.MatchString(opts.ViewOwner) {
		return nil, fmt.Errorf("outputs.sql.viewOwner %q must be a lowercase Postgres role name", opts.ViewOwner)
	}
	if len(opts.ViewOwners) > 0 {
		for _, pool := range slices.Sorted(maps.Keys(opts.ViewOwners)) {
			if !plainIdentifierPattern.MatchString(pool) {
				return nil, fmt.Errorf("outputs.sql.viewOwners pool %q must be a lowercase Postgres schema name", pool)
			}
			owner := opts.ViewOwners[pool]
			if !plainIdentifierPattern.MatchString(owner) {
				return nil, fmt.Errorf("outputs.sql.viewOwners[%q] %q must be a lowercase Postgres role name", pool, owner)
			}
		}
	}
	if opts.ViewOwner != "" || len(opts.ViewOwners) > 0 {
		for i := range projections {
			viewOwner := opts.ViewOwner
			if projections[i].Pool != "" {
				if poolOwner, ok := opts.ViewOwners[projections[i].Pool]; ok {
					viewOwner = poolOwner
				}
			}
			if viewOwner != "" {
				projections[i].ViewOwner = viewOwner
				projections[i].QuotedViewOwner = sqlutil.QuoteIdentifier(viewOwner)
			}
		}
	}
	if opts.SourceSchema != "" && !plainIdentifierPattern.MatchString(opts.SourceSchema) {
		return nil, fmt.Errorf("outputs.sql.sourceSchema %q must be a lowercase Postgres schema name", opts.SourceSchema)
	}
	// A view's own sourceSchema replaces the service's, so one database can
	// serve views over tables in different schemas (D126).
	for i := range projections {
		sourceSchema := opts.SourceSchema
		if own := projections[i].SourceSchema; own != "" {
			if !plainIdentifierPattern.MatchString(own) {
				return nil, fmt.Errorf("projection %s: sourceSchema %q must be a lowercase Postgres schema name", projections[i].Relation, own)
			}
			sourceSchema = own
		}
		if sourceSchema == "" {
			continue
		}
		qualifier := sqlutil.QuoteIdentifier(sourceSchema) + "."
		if projections[i].Pool == "" {
			// A view without a pool is created beside the tables (D90).
			projections[i].Schema = sourceSchema
			projections[i].QualifiedView = qualifier + projections[i].QuotedName
		}
		projections[i].QuotedBaseTable = qualifier + projections[i].QuotedBaseTable
		for j := range projections[i].Joins {
			projections[i].Joins[j].QuotedTable = qualifier + projections[i].Joins[j].QuotedTable
		}
	}
	metadataKeyPrefix := opts.MetadataKeyPrefix
	if metadataKeyPrefix == "" {
		metadataKeyPrefix = DefaultMetadataKeyPrefix
	}
	rawSQL, err := sqlutil.OrderRawSQL(schema, PostgresDialect)
	if err != nil {
		return nil, err
	}

	output := &DDLOutput{
		SchemaName:           opts.SchemaName,
		Extensions:           collectExtensions(tables, historyTables, usedScalars),
		Tables:               tables,
		JoinTables:           joinTables,
		HistoryTables:        historyTables,
		OptimisticTables:     optimisticTables,
		EnqueueTriggers:      enqueueTriggers,
		SubscriptionTriggers: subscriptionTriggers,
		ChangeTriggers:       changeTriggers,
		StateGuards:          stateGuards,
		Fences:               fences,
		ErasureFenceHelper:   erasureFenceHelper,
		ErasureFenceTriggers: erasureFenceTriggers,
		AudienceTriggers:     audienceTriggers,
		AudienceCascades:     audienceCascades,
		TeamMemberChecks:     teamMemberChecks,
		TeamMemberClears:     teamMemberClears,
		DirectoryGuards:      directoryGuards,
		AuditImmutabilities:  auditImmutabilities,

		ReferencesClears:    referencesClears,
		AttachmentsReleases: attachmentsReleases,
		ReferencesDocuments: referencesDocuments,
		MentionsTriggers:    mentionsTriggers,
		SearchTriggers:      searchTriggers,
		SearchChildTriggers: searchChildTriggers,
		RoleSeeds:           roleSeeds,
		SeedRows:            seedRows,
		Projections:         projections,
		Timestamp:           opts.Clock.RFC3339(),
		RawSQL:              rawSQL,

		MetadataKeyPrefix: metadataKeyPrefix,
	}
	output.TargetChangeTriggers = targetChangeTriggers
	output.BehaviorWake = behaviorWake
	output.RowRuleViews, output.RowRuleFunctions, err = buildRowRuleViews(opts.RowRuleViews, opts.DefaultRowRulePermission, schema, opts.Dependencies, tables, joinTables, historyTables, projections)
	if err != nil {
		return nil, err
	}

	return output, nil
}

// tableTypeDefs returns the schema's table-backed type definitions sorted by
// name: Role == DBTable, not a @jsonField payload, and not a base class
// (base-class fields arrive pre-flattened on the subclasses, and their
// indexes do not). Verification refuses an @index on any other type
// (checkIndexTables); it fails here too, as a backstop, rather than drop
// the index.
func tableTypeDefs(schema *ir.Schema) ([]*ir.TypeDef, error) {
	baseTypes := codegen.BaseTypeNames(schema)

	var defs []*ir.TypeDef
	for _, typeDef := range schema.Types {
		defs = append(defs, typeDef)
	}
	sort.Slice(defs, func(i, j int) bool { return defs[i].Name < defs[j].Name })

	var tables []*ir.TypeDef
	for _, typeDef := range defs {
		if typeDef.Role != ir.RoleDBTable || typeDef.JsonField || baseTypes[typeDef.Name] {
			// A queue gets its queue's table, with the indexes the loader
			// gave it: the deadline queue a table's behaviors keep (D103),
			// and the deliveries of webhook endpoints (#821).
			if len(typeDef.Indexes) > 0 && typeDef.BehaviorQueue == nil && (typeDef.Queue == nil || typeDef.DeclaresIndex()) {
				return nil, fmt.Errorf("type %s declares an @index but gets no table", typeDef.Name)
			}
			continue
		}
		tables = append(tables, typeDef)
	}
	return tables, nil
}

// isRelationalTarget reports whether typeName names a table-backed type in
// this schema.
func isRelationalTarget(typeName string, schema *ir.Schema) bool {
	targetTypeDef := schema.Types[typeName]
	return targetTypeDef != nil && targetTypeDef.Role == ir.RoleDBTable && !targetTypeDef.JsonField
}

// PostgresDialect is the dialect name a raw SQL piece runs on Postgres
// under (ir.RawSQLDef.Dialects).
const PostgresDialect = "postgres"

// convertTypeToTable converts an IR type to a database table.
func convertTypeToTable(
	typeDef *ir.TypeDef,
	schema *ir.Schema,
	deps map[string]*ir.Schema,
	scalarMapping map[string]string,
	compositeDefaults map[string]*ir.CompositeDefaultDef,
	policy sqlutil.DDLPolicy,
) (Table, error) {
	tableName := sqlutil.TableName(typeDef)
	table := Table{
		Name:         tableName,
		QuotedName:   sqlutil.QuoteIdentifier(tableName),
		OriginalName: typeDef.Name,
		Doc:          sqlutil.CommentText(codegen.DocText(typeDef.Description, typeDef.Comment)),
		Columns:      []Column{},
		Unique:       [][]string{},
		ForeignKeys:  []ForeignKey{},
		Indexes:      []Index{},
	}

	for _, field := range typeDef.Fields {
		relationalTarget := isRelationalTarget(field.TypeRef.Name, schema)

		// A relation cannot nest, so an array of arrays of a table type has
		// no column to become.
		if !field.JsonField && field.TypeRef.IsArrayOfArrays && relationalTarget {
			return table, fmt.Errorf(
				"field %s.%s is an array of arrays of table type %s, which cannot be a relation; store a list of lists of its keys or of a @jsonField type",
				typeDef.Name, field.Name, field.TypeRef.Name,
			)
		}

		// List relationship (one-to-many or many-to-many): no column here.
		if !field.JsonField && !field.TypeRef.IsMap && field.TypeRef.IsArray && relationalTarget {
			if !field.HasMany && !field.ManyToMany {
				return table, fmt.Errorf(
					"field %s.%s is a list of table type %s but lacks @hasMany or @manyToMany",
					typeDef.Name, field.Name, field.TypeRef.Name,
				)
			}
			continue
		}

		// Single object reference: FK column on this table.
		if !field.JsonField && !field.TypeRef.IsMap && !field.TypeRef.IsArray && relationalTarget {
			fkColumn, fkConstraint, err := buildForeignKey(typeDef, field, schema, scalarMapping, policy)
			if err != nil {
				return table, err
			}
			fkColumn.Origin = typeDef.Name + "." + field.Name

			if field.Unique && !field.Key {
				fkColumn.Unique = true
				table.Unique = append(table.Unique, []string{fkColumn.QuotedName})
			}

			table.Columns = append(table.Columns, fkColumn)
			table.ForeignKeys = append(table.ForeignKeys, fkConstraint)
			continue
		}

		// Regular column.
		columnName := sqlutil.ColumnName(field)
		irType := field.TypeRef.Name
		column := Column{
			Name:       columnName,
			QuotedName: sqlutil.QuoteIdentifier(columnName),
			Origin:     typeDef.Name + "." + field.Name,
			Type:       sqlutil.ColumnType(schema, field, scalarMapping),
			Nullable:   !field.Required,
		}
		if OrderKeyColumn(schema, typeDef, field) && isTextColumnType(column.Type) {
			column.Type += " " + OrderKeyCollation
		}
		if field.Origin == ir.OriginAudit {
			switch field.Name {
			case ir.AuditChainPrevHashField, ir.AuditChainEntryHashField, ir.DecisionReceiptDigestField:
				column.Type = "CHAR(64)"
			case ir.AuditChainCreatedAtField:
				column.DefaultValue = "statement_timestamp()"
			}
		}

		if field.Key {
			column.IsPrimaryKey = true
			table.PrimaryKey = column.QuotedName
		}

		if field.SearchField {
			table.SearchFields = append(table.SearchFields, columnName)
		}

		if field.Unique && !field.Key {
			column.Unique = true
			table.Unique = append(table.Unique, []string{column.QuotedName})
		}

		// A list, map or @jsonField column is a Postgres array or JSONB, so
		// a scalar default (gen_random_uuid(), CURRENT_TIMESTAMP,
		// CURRENT_DATE, CURRENT_TIME) does not fit it, whatever its
		// element type; Postgres refuses the CREATE TABLE.
		scalarColumn := !field.JsonField && !field.TypeRef.IsArray && !field.TypeRef.IsMap

		if (field.Key || field.AutoGenerated) && scalarColumn {
			if defaultVal := autoGeneratedDefault(column.Type, irType); defaultVal != "" {
				column.AutoGenerated = true
				column.DefaultValue = defaultVal
				if field.UUIDVersion == 7 {
					column.DefaultValue = sqlutil.PostgresNewUUIDv7
				}
			}
		}

		if field.PlatformDefault != "" {
			def := compositeDefaults[field.PlatformDefault]
			if def == nil {
				return table, fmt.Errorf("field %s.%s references missing platform default %q", typeDef.Name, field.Name, field.PlatformDefault)
			}
			if column.Type != "JSONB" {
				return table, fmt.Errorf("field %s.%s uses platform default %q on non-JSONB column %s", typeDef.Name, field.Name, field.PlatformDefault, column.Type)
			}
			column.DefaultValue = sqlutil.QuoteLiteral(def.CanonicalJSON) + "::jsonb"
		}

		// A required date or time takes the time of the insert only where
		// the generated code leaves it to the database: an audit timestamp
		// and the loader's own tables. Any other declares Default<T, "now">,
		// which ColumnDefault reads below (D88), unless the naming file's
		// now_defaults gives the time to every one.
		if !column.Nullable && !column.AutoGenerated && column.DefaultValue == "" && scalarColumn && policy.ImpliedNowDefault(typeDef, field) {
			column.DefaultValue = sqlutil.NowDefault(column.Type, irType)
		}

		if !column.Nullable && !column.AutoGenerated && column.DefaultValue == "" {
			if strings.HasSuffix(column.Type, "[]") {
				column.DefaultValue = "'{}'"
			}
		}

		// A required field's Default<T, V> is its column's DEFAULT, when V
		// has a literal form in the column's type (D83) and the naming
		// file's column_defaults is on.
		jsonKind := jsonKindOf(schema, deps, field, column.Type)
		if !column.AutoGenerated && column.DefaultValue == "" {
			if def, ok := policy.ColumnDefault(field, column.Type, lookupScalar(schema, deps, field.TypeRef.Name).IsAnyJSON(), jsonKind); ok {
				column.DefaultValue = def
			}
		}

		// The field's enum, scalar bounds, pattern, list rules, Validate
		// rules or the kind of JSON its type says are its column's CHECK
		// (D83), when the naming file's column_checks is on.
		if check, ok := policy.ColumnCheck(field, columnName, column.Type, lookupEnum(schema, deps, irType), lookupScalar(schema, deps, irType), jsonKind); ok {
			table.Checks = append(table.Checks, Check{
				Column:     columnName,
				Spec:       check,
				Expression: check.Expression(sqlutil.QuoteIdentifier),
			})
		}
		// A variant field's column holds the member its sibling's column
		// names (D149), under the same policy.
		check, ok, err := variantCheck(typeDef, field, columnName, schema, deps, policy)
		if err != nil {
			return table, err
		}
		if ok {
			table.Checks = append(table.Checks, Check{
				Column:     columnName,
				Spec:       check,
				Expression: check.Expression(sqlutil.QuoteIdentifier),
			})
		}

		// Explicit @relation: FK constraint on this scalar column.
		if !field.JsonField && !field.TypeRef.IsMap && field.Relation != nil {
			refTableName := sqlutil.TableNameOf(schema, field.Relation.Type)
			refKey := referredColumn(schema, field.Relation, field.Relation.Type)
			onDelete := "CASCADE"
			if field.Relation.OnDelete != "" {
				onDelete = field.Relation.OnDelete
			}
			if !column.Nullable && onDelete == "SET DEFAULT" && column.DefaultValue == "" {
				return table, fmt.Errorf("%s.%s relation onDelete \"SET DEFAULT\" on a required relation requires a column DEFAULT on %s (%s)", typeDef.Name, field.Name, column.Name, column.Type)
			}
			table.ForeignKeys = append(table.ForeignKeys, ForeignKey{
				Column:          columnName,
				QuotedColumn:    sqlutil.QuoteIdentifier(columnName),
				RefTable:        refTableName,
				QuotedRefTable:  sqlutil.QuoteIdentifier(refTableName),
				RefColumn:       refKey,
				QuotedRefColumn: sqlutil.QuoteIdentifier(refKey),
				OnDelete:        onDelete,
			})
		}

		table.Columns = append(table.Columns, column)
		if field.EncryptedAtRest && field.BlindIndex {
			bidxCol := sqlutil.BlindIndexColumn(columnName)
			table.Columns = append(table.Columns, Column{
				Name:       bidxCol,
				QuotedName: sqlutil.QuoteIdentifier(bidxCol),
				Origin:     typeDef.Name + "." + field.Name + ".blindIndex",
				Type:       "TEXT",
				Nullable:   true,
			})
		}
	}

	// What a @check declaration asks of a whole row. It is the author's
	// word and no default of a column, so no switch of the naming file
	// leaves it out.
	for _, declared := range typeDef.Checks {
		row, err := sqlutil.RowCheckOf(declared, func(field string) (string, string, bool, bool) {
			column := fieldColumn(&table, field)
			if column == nil {
				return "", "", false, false
			}
			return column.Name, column.Type, column.Nullable, true
		})
		if err != nil {
			return table, fmt.Errorf("type %s: %w", typeDef.Name, err)
		}
		check := sqlutil.Check{Row: row}
		table.Checks = append(table.Checks, Check{Spec: check, Expression: check.Expression(sqlutil.QuoteIdentifier)})
	}

	// Indexes from @index declarations and @blindIndex companion columns (#661).
	var pending []pendingIndex
	for _, field := range typeDef.Fields {
		if field == nil || !field.EncryptedAtRest || !field.BlindIndex {
			continue
		}
		bidxCol := sqlutil.BlindIndexColumn(sqlutil.ColumnName(field))
		pending = append(pending, pendingIndex{
			index: Index{
				Columns: []string{sqlutil.QuoteIdentifier(bidxCol)},
				Type:    "BTREE",
			},
			keys: ir.IndexKeys(bidxCol),
		})
	}
	for _, idx := range typeDef.Indexes {
		index, err := convertIndex(&table, typeDef, idx)
		if err != nil {
			return table, err
		}
		pending = append(pending, pendingIndex{index: index, keys: idx.Keys, name: idx.Name, origin: idx.Origin})
	}
	// A host resolves to one tenant ignoring case. Keep the declared key
	// for exact comparisons and references, and serve LOWER(host) on both
	// Postgres and SQLite. Use the physical column, including any rename.
	if tenant := typeDef.Tenant; tenant != nil && tenant.HostField != "" {
		col := fieldColumn(&table, tenant.HostField)
		if col == nil {
			return table, fmt.Errorf("type %s has no host column for %q", typeDef.Name, tenant.HostField)
		}
		expr := "lower(" + col.QuotedName + ")"
		pending = append(pending, pendingIndex{
			name: "tenant_host_lower", origin: ir.OriginTenancy,
			keys: []ir.IndexKey{{Fields: []string{tenant.HostField}, Expression: expr}},
			index: Index{
				Columns: []string{col.QuotedName}, Type: "BTREE", Unique: true,
				Keys: []IndexKey{{Expression: expr}},
			},
		})
	}
	indexes, err := assignIndexNames(typeDef, pending)
	if err != nil {
		return table, err
	}
	table.Indexes = indexes

	return table, nil
}

// convertIndex builds the index that idx declares on table, typeDef's, but
// for its name.
func convertIndex(table *Table, typeDef *ir.TypeDef, idx ir.IndexDef) (Index, error) {
	if len(idx.Keys) == 0 {
		return Index{}, fmt.Errorf("type %s declares an @index with no keys", typeDef.Name)
	}
	column := func(role, field string) (*Column, error) {
		col := fieldColumn(table, field)
		if col == nil {
			return nil, fmt.Errorf("@index %s %q of type %s names no column of table %s", role, field, typeDef.Name, table.Name)
		}
		return col, nil
	}
	out := Index{
		Unique:           idx.Unique,
		NullsNotDistinct: idx.NullsNotDistinct,
		Opclass:          idx.Ops,
		InTransaction:    idx.Concurrently != nil && !*idx.Concurrently,
		With:             sqlutil.IndexWith(idx),
	}
	var types []string
	more := false
	for _, key := range idx.Keys {
		built := IndexKey{Expression: key.Expression, Opclass: key.Ops, Desc: key.Desc, NullsLast: key.Desc}
		if built.Opclass == "" {
			built.Opclass = idx.Ops
		}
		for _, field := range key.Reads() {
			col, err := column("key", field)
			if err != nil {
				return Index{}, err
			}
			if !slices.Contains(out.Columns, col.QuotedName) {
				out.Columns = append(out.Columns, col.QuotedName)
				types = append(types, col.Type)
			}
			if key.Expression == "" {
				built.Column, built.NullsLast = col.QuotedName, key.Desc && col.Nullable
			}
		}
		more = more || key.Expression != "" || key.Desc
		out.Keys = append(out.Keys, built)
	}
	if more {
		out.Opclass = "" // Each key has its own.
	} else {
		out.Keys = nil
	}
	for _, field := range idx.Include {
		col, err := column("include", field)
		if err != nil {
			return Index{}, err
		}
		out.Include = append(out.Include, col.QuotedName)
	}
	out.Type = sqlutil.IndexMethod(idx, types)
	out.Where = indexPredicate(idx, typeDef, table.Columns, out.Columns)
	return out, nil
}

func collectCompositeDefaults(schema *ir.Schema, dependencies map[string]*ir.Schema) (map[string]*ir.CompositeDefaultDef, error) {
	defaults := make(map[string]*ir.CompositeDefaultDef)
	add := func(owner string, source *ir.Schema) error {
		if source == nil {
			return nil
		}
		for _, name := range slices.Sorted(maps.Keys(source.CompositeDefaults)) {
			def := source.CompositeDefaults[name]
			if existing, found := defaults[name]; found && existing != def {
				return fmt.Errorf("platform default %q is declared by more than one schema, including %s", name, owner)
			}
			defaults[name] = def
		}
		return nil
	}
	if err := add(schema.Name, schema); err != nil {
		return nil, err
	}
	names := slices.Sorted(maps.Keys(dependencies))
	for _, name := range names {
		if err := add(name, dependencies[name]); err != nil {
			return nil, err
		}
	}
	return defaults, nil
}

// indexPredicate returns an index's partial-index predicate: @index's
// where (D83), and for a unique index on a soft-deletable table
// (uniqueIndexPredicate) "deleted_at IS NULL", ANDed with it, as an
// upsert's conflict target names it (sqlutil.IndexPredicate).
func indexPredicate(idx ir.IndexDef, typeDef *ir.TypeDef, columns []Column, indexColumns []string) string {
	return sqlutil.IndexPredicate(idx.Where, uniqueIndexPredicate(idx, typeDef, columns, indexColumns))
}

// uniqueIndexPredicate returns the partial-index predicate for a unique
// index on a soft-deletable table (one with a deletedAt field):
// "deleted_at IS NULL", its column as @column names it (D85), so
// soft-deleted tombstones do not permanently occupy the unique slot.
// Non-unique indexes, tables without deletedAt, and indexes that key on
// deletedAt itself get no predicate, and neither do those that count deleted
// rows (includeDeleted).
func uniqueIndexPredicate(idx ir.IndexDef, typeDef *ir.TypeDef, columns []Column, indexColumns []string) string {
	if !idx.Unique || idx.IncludeDeleted || sqlutil.FieldNamed(typeDef, sqlutil.AuditDeletedAt) == nil {
		return ""
	}
	deletedAt := columnNamed(Table{Columns: columns}, sqlutil.AuditColumnIn(typeDef, sqlutil.AuditDeletedAt))
	if deletedAt == nil {
		return ""
	}
	for _, quotedCol := range indexColumns {
		if quotedCol == deletedAt.QuotedName {
			return ""
		}
	}
	return deletedAt.QuotedName + " IS NULL"
}

func injectVersionColumn(table *Table) {
	for _, col := range table.Columns {
		if col.Name == "_version" {
			return
		}
	}
	table.Columns = append(table.Columns, Column{
		Name:         "_version",
		QuotedName:   sqlutil.QuoteIdentifier("_version"),
		Type:         "BIGINT",
		Nullable:     false,
		DefaultValue: "1",
	})
}

func buildHistoryTable(table Table, typeDef *ir.TypeDef, actorSetting string) (HistoryTable, error) {
	cfg := typeDef.VersionedConfig
	keyColumn := primaryKeyColumn(table)
	if keyColumn == nil {
		return HistoryTable{}, fmt.Errorf("table %s has no primary key", table.Name)
	}

	historyName := table.Name + "_history"
	historyTriggers := HistoryTriggers(table.Name)
	history := HistoryTable{
		Name:                   historyName,
		QuotedName:             sqlutil.QuoteIdentifier(historyName),
		SourceTableName:        table.Name,
		QuotedSourceTableName:  table.QuotedName,
		KeyColumn:              keyColumn.Name,
		QuotedKeyColumn:        keyColumn.QuotedName,
		KeyColumnType:          keyColumn.Type,
		UniqueIndexName:        "uq_" + historyName + "_" + keyColumn.Name + "_version",
		VersionIndexName:       "idx_" + historyName + "_" + keyColumn.Name + "_version",
		RecordedIndexName:      "idx_" + historyName + "_" + keyColumn.Name + "_recorded",
		RetentionIndexName:     "idx_" + historyName + "_recorded",
		FunctionName:           table.Name + "_capture_history",
		PruneFunctionName:      table.Name + "_prune_history",
		VersionTriggerName:     historyTriggers[0],
		WriteTriggerName:       historyTriggers[1],
		DeleteTriggerName:      historyTriggers[2],
		DefaultPartitionName:   historyName + "_default",
		QuotedDefaultPartition: sqlutil.QuoteIdentifier(historyName + "_default"),
	}
	// The retention, the exclusions and the actor column are the ones
	// graphdesc gives a version graph's kind (sqlutil.VersionedHistory).
	kept := sqlutil.VersionedHistory(typeDef, func(column string) bool { return columnNamed(table, column) != nil })
	history.RetentionDays = kept.RetentionDays
	if len(kept.Exclude) > 0 {
		literals := make([]string, 0, len(kept.Exclude))
		for _, column := range kept.Exclude {
			history.ExcludedColumns = append(history.ExcludedColumns, column)
			literals = append(literals, sqlutil.QuoteLiteral(column))
			if bidx := sqlutil.BlindIndexColumn(column); columnNamed(table, bidx) != nil {
				history.ExcludedColumns = append(history.ExcludedColumns, bidx)
				literals = append(literals, sqlutil.QuoteLiteral(bidx))
			}
		}
		history.ExcludeArray = "ARRAY[" + strings.Join(literals, ", ") + "]"
	}
	if actor := columnNamed(table, kept.Actor); actor != nil {
		history.ActorColumn = actor.Name
		history.QuotedActorColumn = actor.QuotedName
		history.ActorColumnType = actor.Type
		history.ActorSetting = actorSetting
	}
	if table.TenantScoped {
		history.TenantScoped = true
		history.RLS = buildTenantRLS(historyName)
	}
	if cfg != nil {
		history.PartitionBy = cfg.PartitionBy
		for i, pin := range cfg.PruneKeepReferencedBy {
			history.PruneKeep = append(history.PruneKeep, PruneKeepRef{
				Alias:               fmt.Sprintf("pin_%d", i+1),
				QuotedTable:         sqlutil.QuoteIdentifier(pin.Table),
				QuotedKeyColumn:     sqlutil.QuoteIdentifier(pin.KeyColumn),
				QuotedVersionColumn: sqlutil.QuoteIdentifier(pin.VersionColumn),
			})
		}
	}
	return history, nil
}

// columnNamed returns the table's column of that name, or nil.
func columnNamed(table Table, name string) *Column {
	for i := range table.Columns {
		if table.Columns[i].Name == name {
			return &table.Columns[i]
		}
	}
	return nil
}

func primaryKeyColumn(table Table) *Column {
	for i := range table.Columns {
		if table.Columns[i].IsPrimaryKey {
			return &table.Columns[i]
		}
	}
	return nil
}

// keyFieldType returns the SQL type of a type's primary key field.
func keyFieldType(schema *ir.Schema, typeDef *ir.TypeDef, scalarMapping map[string]string) string {
	if typeDef == nil {
		return "UUID"
	}
	for _, field := range typeDef.Fields {
		if field.Key {
			return sqlutil.ColumnType(schema, field, scalarMapping)
		}
	}
	for _, field := range typeDef.Fields {
		if field.Name == "id" {
			return sqlutil.ColumnType(schema, field, scalarMapping)
		}
	}
	return "UUID"
}

// buildForeignKey generates a foreign key column and constraint for a field
// referencing another table type.
func buildForeignKey(typeDef *ir.TypeDef, field *ir.FieldDef, schema *ir.Schema, scalarMapping map[string]string, policy sqlutil.DDLPolicy) (Column, ForeignKey, error) {
	typeName := field.TypeRef.Name
	columnName := sqlutil.ForeignKeyColumn(field)
	refTableName := sqlutil.TableNameOf(schema, typeName)

	column := Column{
		Name:       columnName,
		QuotedName: sqlutil.QuoteIdentifier(columnName),
		Type:       keyFieldType(schema, schema.Types[typeName], scalarMapping),
		Nullable:   !field.Required,
	}
	if def, ok := policy.ColumnDefault(field, column.Type, false, ""); ok {
		column.DefaultValue = def
	}

	onDelete := "CASCADE"
	if field.Relation != nil && field.Relation.OnDelete != "" {
		onDelete = field.Relation.OnDelete
	}
	if !column.Nullable && onDelete == "SET DEFAULT" && column.DefaultValue == "" {
		return Column{}, ForeignKey{}, fmt.Errorf("%s.%s relation onDelete \"SET DEFAULT\" on a required relation requires a column DEFAULT on %s (%s)", typeDef.Name, field.Name, column.Name, column.Type)
	}
	refKey := sqlutil.KeyColumnOf(schema.Types[typeName])
	fk := ForeignKey{
		Column:          columnName,
		QuotedColumn:    sqlutil.QuoteIdentifier(columnName),
		RefTable:        refTableName,
		QuotedRefTable:  sqlutil.QuoteIdentifier(refTableName),
		RefColumn:       refKey,
		QuotedRefColumn: sqlutil.QuoteIdentifier(refKey),
		OnDelete:        onDelete,
	}

	return column, fk, nil
}

// applyTenantScoping adds tenant_id, composite same-tenant FKs, tenant-scoped
// uniques/indexes, composite PK (for shared behavior tables), and Postgres RLS
// metadata to a @tenantScoped entity table (#923).
func applyTenantScoping(table *Table, typeDef *ir.TypeDef, tenantTable *ir.TypeDef, byTableName map[string]*ir.TypeDef) {
	tenantTableName := sqlutil.TableName(tenantTable)
	tenantPK := sqlutil.KeyColumnOf(tenantTable)

	table.TenantScoped = true
	table.TenantTable = tenantTableName

	if columnNamed(*table, ir.TenantIDColumn) == nil {
		table.Columns = append([]Column{{
			Name:       ir.TenantIDColumn,
			QuotedName: tenantIDQuoted,
			Type:       "UUID",
			Nullable:   false,
		}}, table.Columns...)
	}

	pkIdx := -1
	for i := range table.Columns {
		if table.Columns[i].IsPrimaryKey {
			pkIdx = i
			break
		}
	}

	// Prepend tenant_id to every existing table-level UNIQUE constraint.
	for i, u := range table.Unique {
		if len(u) == 0 || sqlutil.Unquote(u[0]) != ir.TenantIDColumn {
			table.Unique[i] = append([]string{tenantIDQuoted}, u...)
		}
	}

	if pkIdx >= 0 {
		pkCol := &table.Columns[pkIdx]
		if typeDef.BehaviorTable != nil && typeDef.BehaviorTable.RowField == "" {
			// Shared behavior table (e.g. Numbering counts): composite PK so
			// each tenant has its own namespace for business keys.
			pkCol.IsPrimaryKey = false
			table.PrimaryKeyColumns = []string{tenantIDQuoted, pkCol.QuotedName}
		} else {
			// Normal entity table: keep inline PK and add UNIQUE ("tenant_id", <pk>)
			// so composite same-tenant foreign keys can reference it.
			target := []string{tenantIDQuoted, pkCol.QuotedName}
			already := false
			for _, u := range table.Unique {
				if len(u) == 2 && u[0] == target[0] && u[1] == target[1] {
					already = true
					break
				}
			}
			if !already {
				table.Unique = append([][]string{target}, table.Unique...)
			}
		}
	}

	// A tenant counts its own MCP event sequences, so head, bounds,
	// deduplication and retention must seek within the tenant's log.
	eventLog := typeDef.MCPEvents != nil && typeDef.MCPEvents.Part == ir.MCPEventsPartLog
	for i := range table.Indexes {
		idx := &table.Indexes[i]
		if !idx.Unique && !eventLog {
			continue
		}
		if first := idx.KeyList()[0]; first.Column != "" && sqlutil.Unquote(first.Column) == ir.TenantIDColumn {
			continue
		}
		if len(idx.Keys) > 0 {
			idx.Keys = append([]IndexKey{{Column: tenantIDQuoted}}, idx.Keys...)
		}
		idx.Columns = append([]string{tenantIDQuoted}, idx.Columns...)
	}

	// Upgrade to-one FKs targeting another @tenantScoped table to composite
	// same-tenant foreign keys.
	for i := range table.ForeignKeys {
		fk := &table.ForeignKeys[i]
		if refTD := byTableName[fk.RefTable]; refTD != nil && refTD.TenantScoped {
			fk.Columns = append([]string{ir.TenantIDColumn}, fk.AllColumns()...)
			fk.QuotedColumns = append([]string{tenantIDQuoted}, fk.AllQuotedColumns()...)
			fk.RefColumns = append([]string{ir.TenantIDColumn}, fk.AllRefColumns()...)
			fk.QuotedRefColumns = append([]string{tenantIDQuoted}, fk.AllQuotedRefColumns()...)
			if fk.OnDelete == "SET NULL" {
				fk.SetNullColumns = []string{fk.Column}
				fk.QuotedSetNullColumns = []string{sqlutil.QuoteIdentifierAlways(fk.Column)}
			}
		}
	}

	// Add FK from tenant_id to the @tenant table.
	tenantFK := ForeignKey{
		Column:           ir.TenantIDColumn,
		QuotedColumn:     tenantIDQuoted,
		RefTable:         tenantTableName,
		QuotedRefTable:   sqlutil.QuoteIdentifier(tenantTableName),
		RefColumn:        tenantPK,
		QuotedRefColumn:  sqlutil.QuoteIdentifier(tenantPK),
		Columns:          []string{ir.TenantIDColumn},
		QuotedColumns:    []string{tenantIDQuoted},
		RefColumns:       []string{tenantPK},
		QuotedRefColumns: []string{sqlutil.QuoteIdentifier(tenantPK)},
		OnDelete:         "CASCADE",
	}
	table.ForeignKeys = append([]ForeignKey{tenantFK}, table.ForeignKeys...)

	table.RLS = buildTenantRLS(table.Name)
}

// buildJoinTable generates a join table for a many-to-many relationship.
func buildJoinTable(parentTypeName string, field *ir.FieldDef, targetTypeName string, schema *ir.Schema, scalarMapping map[string]string) JoinTable {
	parentTableName := sqlutil.TableNameOf(schema, parentTypeName)
	targetTableName := sqlutil.TableNameOf(schema, targetTypeName)
	joinTableName := parentTableName + "_" + targetTableName

	leftTD := schema.Types[parentTypeName]
	rightTD := schema.Types[targetTypeName]
	leftKey := sqlutil.KeyColumnOf(leftTD)
	rightKey := sqlutil.KeyColumnOf(rightTD)
	jt := JoinTable{
		Name:              joinTableName,
		QuotedName:        sqlutil.QuoteIdentifier(joinTableName),
		LeftTable:         parentTableName,
		QuotedLeftTable:   sqlutil.QuoteIdentifier(parentTableName),
		LeftRef:           leftKey,
		RightRef:          rightKey,
		QuotedLeftRef:     sqlutil.QuoteIdentifier(leftKey),
		QuotedRightRef:    sqlutil.QuoteIdentifier(rightKey),
		LeftColumn:        parentTableName + "_id",
		QuotedLeftColumn:  sqlutil.QuoteIdentifier(parentTableName + "_id"),
		LeftColumnType:    keyFieldType(schema, leftTD, scalarMapping),
		RightTable:        targetTableName,
		QuotedRightTable:  sqlutil.QuoteIdentifier(targetTableName),
		RightColumn:       targetTableName + "_id",
		QuotedRightColumn: sqlutil.QuoteIdentifier(targetTableName + "_id"),
		RightColumnType:   keyFieldType(schema, rightTD, scalarMapping),
		OriginalField:     field.Name,
	}
	leftScoped := leftTD != nil && leftTD.TenantScoped
	rightScoped := rightTD != nil && rightTD.TenantScoped
	if (leftScoped || rightScoped) && schema.TenantTable() != nil {
		tenantTable := schema.TenantTable()
		tenantTableName := sqlutil.TableName(tenantTable)
		tenantKey := sqlutil.KeyColumnOf(tenantTable)
		jt.TenantScoped = true
		jt.LeftTenantScoped = leftScoped
		jt.RightTenantScoped = rightScoped
		jt.TenantTable = tenantTableName
		jt.QuotedTenantTable = sqlutil.QuoteIdentifier(tenantTableName)
		jt.TenantRef = tenantKey
		jt.QuotedTenantRef = sqlutil.QuoteIdentifier(tenantKey)
		jt.RLS = buildTenantRLS(joinTableName)
	}
	return jt
}

// collectExtensions determines which PostgreSQL extensions the DDL requires.
func collectExtensions(tables []Table, historyTables []HistoryTable, usedScalars map[string]bool) []string {
	var extensions []string
	extensionSet := make(map[string]bool)
	add := func(ext string) {
		if !extensionSet[ext] {
			extensionSet[ext] = true
			extensions = append(extensions, ext)
		}
	}

	for _, table := range tables {
		for _, col := range table.Columns {
			if col.DefaultValue == "gen_random_uuid()" || col.DefaultValue == sqlutil.PostgresNewUUIDv7 {
				add("pgcrypto")
				break
			}
		}
		if extensionSet["pgcrypto"] {
			break
		}
	}
	if len(historyTables) > 0 {
		add("pgcrypto")
	}

	scalarTypes := slices.Sorted(maps.Keys(usedScalars))
	for _, pgType := range scalarTypes {
		baseType := strings.ToLower(strings.TrimSuffix(pgType, "[]"))
		// A type's modifiers, vector(1024)'s dimensions, name no extension.
		baseType, _, _ = strings.Cut(baseType, "(")
		if ext, ok := postgresTypeExtensions[baseType]; ok {
			add(ext)
		}
	}

	for _, table := range tables {
		if len(table.SearchFields) > 0 {
			add("pg_trgm")
			break
		}
	}
	for _, table := range tables {
		for _, idx := range table.Indexes {
			for _, key := range idx.KeyList() {
				if ext, ok := opclassExtensions[strings.ToLower(key.Opclass)]; ok {
					add(ext)
				}
			}
		}
	}

	// btree_gist is needed when a GIST index includes a column whose type
	// has no default GIST operator class (uuid, integer, text, timestamp,
	// ...). The index type picks GIST as soon as one column is ltree/etc.,
	// so a composite GIST index that mixes a GIST-native column with a
	// btree-only column would otherwise fail at DDL time.
	for _, table := range tables {
		colTypeByQuoted := make(map[string]string, len(table.Columns))
		for _, col := range table.Columns {
			colTypeByQuoted[col.QuotedName] = col.Type
		}
		for _, idx := range table.Indexes {
			if idx.Type != "GIST" {
				continue
			}
			for _, quotedCol := range idx.Columns {
				if needsBtreeGist(colTypeByQuoted[quotedCol]) {
					add("btree_gist")
					break
				}
			}
			if extensionSet["btree_gist"] {
				break
			}
		}
		if extensionSet["btree_gist"] {
			break
		}
	}

	return extensions
}

// gistNativeTypes lists Postgres types that have a default GIST operator
// class without requiring the btree_gist extension. ltree comes from the
// ltree extension; the geometric and tsvector types are built-in. Anything
// else (uuid, text, integer, timestamps, ...) needs btree_gist to
// participate in a GIST index.
var gistNativeTypes = map[string]bool{
	"ltree":     true,
	"tsvector":  true,
	"box":       true,
	"circle":    true,
	"point":     true,
	"polygon":   true,
	"line":      true,
	"lseg":      true,
	"path":      true,
	"daterange": true,
	"int4range": true,
	"int8range": true,
	"numrange":  true,
	"tsrange":   true,
	"tstzrange": true,
	"geometry":  true,
	"geography": true,
}

// needsBtreeGist reports whether a column of the given SQL type requires the
// btree_gist extension to participate in a GIST index.
func needsBtreeGist(sqlType string) bool {
	if sqlType == "" {
		return false
	}
	base := strings.ToLower(strings.TrimSuffix(sqlType, "[]"))
	return !gistNativeTypes[base]
}

// fieldColumn returns table's column that stores its type's field, by the
// column's origin, which @column does not change (D85); else the column a
// field of that name has without @column (sqlutil.IndexKeyMatches); else
// nil.
func fieldColumn(table *Table, field string) *Column {
	origin := table.OriginalName + "." + field
	for i := range table.Columns {
		if table.Columns[i].Origin == origin {
			return &table.Columns[i]
		}
	}
	for i := range table.Columns {
		if sqlutil.IndexKeyMatches(field, table.Columns[i].Name) {
			return &table.Columns[i]
		}
	}
	return nil
}

const postgresIdentifierLimit = sqlutil.PostgresIdentifierLimit

type pendingIndex struct {
	index Index
	keys  []ir.IndexKey
	name  string
	// origin is the expansion that added the index (ir.IndexDef.Origin),
	// "" for the author's own.
	origin string
}

// indexName builds the identifier for one declared index of typeDef
// (sqlutil.IndexNameIn); an index an expansion added, which no author can
// name, is shortened to fit instead of refused (sqlutil.GeneratedIndexNameIn).
func indexName(typeDef *ir.TypeDef, p pendingIndex) (string, error) {
	if p.origin != "" {
		return sqlutil.GeneratedIndexNameIn(typeDef, p.keys, p.name, p.index.Unique)
	}
	return sqlutil.IndexNameIn(typeDef, p.keys, p.name, p.index.Unique)
}

// serverConstraintName is sqlutil.ServerConstraintName.
func serverConstraintName(name string) string { return sqlutil.ServerConstraintName(name) }

func assignForeignKeyNames(table *Table) error {
	seen := make(map[string]string, len(table.ForeignKeys))
	for i := range table.ForeignKeys {
		fk := &table.ForeignKeys[i]
		fk.ConstraintName = serverConstraintName("fk_" + table.Name + "_" + fk.Column)
		if prev, dup := seen[fk.ConstraintName]; dup {
			return fmt.Errorf(
				"foreign keys on %s over %s and %s both generate the constraint name %q; PostgreSQL truncates identifiers to %d bytes, so shorten one of the column names",
				table.Name, prev, fk.Column, fk.ConstraintName, postgresIdentifierLimit)
		}
		seen[fk.ConstraintName] = fk.Column
	}
	return nil
}

// assignCheckNames names each check of table (sqlutil.CheckName), cut as
// Postgres cuts it, and fails when two collapse into one name.
func assignCheckNames(table *Table) error {
	seen := make(map[string]string, len(table.Checks))
	for i := range table.Checks {
		check := &table.Checks[i]
		over, shorten := check.Column, "shorten one of the column names"
		check.Name = serverConstraintName(sqlutil.CheckName(table.Name, check.Column))
		if row := check.Spec.Row; row != nil {
			over, shorten = "the @check "+row.Name, "give the @check another name"
			check.Name = serverConstraintName(sqlutil.CheckName(table.Name, row.Name))
		}
		if prev, dup := seen[check.Name]; dup {
			return fmt.Errorf(
				"checks on %s over %s and %s both generate the constraint name %q; PostgreSQL truncates identifiers to %d bytes, so %s",
				table.Name, prev, over, check.Name, postgresIdentifierLimit, shorten)
		}
		seen[check.Name] = over
	}
	return nil
}

func assignIndexNames(typeDef *ir.TypeDef, pending []pendingIndex) ([]Index, error) {
	if len(pending) == 0 {
		return nil, nil
	}
	tableName := sqlutil.TableName(typeDef)
	out := make([]Index, len(pending))
	seen := make(map[string]int, len(pending))
	for i, p := range pending {
		name, err := indexName(typeDef, p)
		if err != nil {
			return nil, err
		}
		if prev, dup := seen[name]; dup {
			return nil, fmt.Errorf(
				"indexes on %s over (%s) and (%s) both generate the name %q; give one a purpose name: @index([...], { name: 'purpose' })",
				tableName, sqlutil.IndexKeyList(pending[prev].keys), sqlutil.IndexKeyList(p.keys), name)
		}
		seen[name] = i
		p.index.Name = name
		out[i] = p.index
	}
	return out, nil
}

// autoGeneratedDefault returns the DEFAULT clause for auto-generated fields,
// or "" when the type cannot be auto-generated.
func autoGeneratedDefault(sqlType, irType string) string {
	traits := codegen.GuessScalarTraits(irType)

	if sqlType == "UUID" || traits.IsUUIDLike || traits.IsIDLike {
		return "gen_random_uuid()"
	}
	if sqlType == "TIMESTAMPTZ" || traits.IsDateTimeLike {
		return "CURRENT_TIMESTAMP"
	}
	if sqlType == "DATE" || traits.IsDateLike {
		return "CURRENT_DATE"
	}
	if sqlType == "TIME" || traits.IsTimeLike {
		return "CURRENT_TIME"
	}
	return ""
}

// OrderKeyCollation is the collation of a string order column (D137):
// bytewise, as the version-graph core compares order keys, so ORDER BY
// over the column, its indexes and a keyset page over it agree with the
// order the core makes keys in. The database's default collation would
// sort "k" before "V" under en_US.UTF-8.
const OrderKeyCollation = `COLLATE "C"`

// OrderKeyColumn reports whether field is a graph member's string or
// integer order field, or its copy in the member's released table (D137,
// D139), or the position of an Ordered use (#1316), whose order keys the
// behaviors' core makes and compares the same way.
func OrderKeyColumn(schema *ir.Schema, typeDef *ir.TypeDef, field *ir.FieldDef) bool {
	if owner := field.Behavior; owner != nil && owner.Behavior == "Ordered" && owner.Value {
		return true
	}
	member := typeDef
	if typeDef.ReleasedOf != "" {
		member = schema.Types[typeDef.ReleasedOf]
	}
	return member != nil && member.GraphMember != nil && member.GraphMember.Order != "" && member.GraphMember.Order == field.Name
}

// isTextColumnType reports whether a column type is a string's, which a
// collation applies to.
func isTextColumnType(t string) bool {
	upper := strings.ToUpper(t)
	return upper == "TEXT" || strings.HasPrefix(upper, "VARCHAR")
}

// jsonKindOf is the one kind of JSON value the column of field holds, of type
// columnType (sqlutil.JSONKindOf).
func jsonKindOf(schema *ir.Schema, deps map[string]*ir.Schema, field *ir.FieldDef, columnType string) sqlutil.JSONKind {
	name := field.TypeRef.Name
	scalar := lookupScalar(schema, deps, name)
	other := lookupEnum(schema, deps, name) != nil || codegen.LookupUnion(schema, deps, name) != nil
	return sqlutil.JSONKindOf(field, columnType, scalar.StructuredJSONType(), scalar != nil, other)
}

// variantCheck is the CHECK of a variant field's column (D149,
// sqlutil.VariantColumnCheck), named column, under the policy: ok is false
// for any other field, and with the naming file's column_checks off.
func variantCheck(typeDef *ir.TypeDef, field *ir.FieldDef, column string, schema *ir.Schema, deps map[string]*ir.Schema, policy sqlutil.DDLPolicy) (sqlutil.Check, bool, error) {
	if policy.NoColumnChecks {
		return sqlutil.Check{}, false, nil
	}
	v, err := codegen.ResolveVariant(typeDef, field,
		func(name string) *ir.UnionDef { return codegen.LookupUnion(schema, deps, name) },
		func(name string) *ir.EnumDef { return codegen.LookupEnum(schema, deps, name) })
	if err != nil || v == nil {
		return sqlutil.Check{}, false, err
	}
	model, err := codegen.BuildReadModel(schema, deps)
	if err != nil {
		return sqlutil.Check{}, false, err
	}
	return sqlutil.VariantColumnCheck(v, column, sqlutil.ColumnName(v.By), model)
}
