// Package ormgen generates the Go ORM module (pgx repositories, typed
// filters, transaction plumbing) for a schema's database tables.
//
// This is the v2 port of the v1 ormgen generator onto the refactored Schema
// IR: tables are selected by TypeDef.Role == DBTable (instead of treating
// every object type in a DB-kind schema as a table), base classes are
// skipped because their fields arrive pre-flattened on the subclasses,
// table iteration is deterministic (sorted by type name), Go types come
// from the same scalar-symbol mapping typegen uses, and v1's builtin-scalar
// special cases are gone: the UUID and user-id types used for primary-key
// and foreign-key plumbing are resolved from the schema's own scalars
// instead of hardcoding types.UUID / types.UserID.
package ormgen

import (
	"embed"
	"fmt"
	"maps"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/goutil"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sharedesc"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

// ORMOutput contains all generated ORM code.
type ORMOutput struct {
	SchemaName string
	// WakeDatabase is the DB service name prefixed onto queue wake keys
	// ("<database>/<queue>", D145): SchemaName, or schema.Name when unset.
	WakeDatabase             string
	ModulePath               string
	TypesModule              string
	ModuleDependencyReplaces []ModuleDependencyReplace
	// IndirectModules are the Go types modules the ORM reaches through its
	// types module (Options.ModuleClosure), required as indirect.
	IndirectModules []string
	Repositories    []Repository
	// Checks are the @check declarations of the tables, which CheckViolation
	// finds by their constraints.
	Checks                   []CheckRule
	HasSoftDeletes           bool
	HasVersionedRepositories bool
	HasGenericJSON           bool
	Timestamp                string

	// HasVersionFences is true when a repository has the _version column
	// (@versioned or @optimistic); it emits ErrVersionConflict.
	HasVersionFences bool

	// HasOptimisticTables is true when a repository is @optimistic:
	// it has the fenced methods and no history. The README says so.
	HasOptimisticTables bool

	// HasFences is true when a repository's table has a @fenced field
	// (D119); it writes fences.go, each such table's fences and the rule by
	// which a write advances them, which reads an assignment's column as
	// the text before FenceAssignmentInfix (sqlutil.AssignmentInfix).
	HasFences            bool
	FenceAssignmentInfix string

	// HasJSONContainers is true when a column holds the JSON of a list or a
	// map alone, a list of lists aside: a write stores a nil one as empty, and
	// the module carries marshalJSONContainerFieldValue.
	HasJSONContainers bool

	// HasArraysOfArrays is true when a column is an array of arrays (T[][]);
	// it emits the encoder those columns write through.
	HasArraysOfArrays bool

	// HasJSONListFields is true when a JSONB column holds a list or a list
	// of lists of a non-union type, or a history row holds a native list; it
	// emits the decoder that refuses a null element in one
	// (Field.JSONListDepth, Field.NativeList).
	HasJSONListFields bool

	// HasElementPointerLists is true when a native array column is scanned
	// through pointer elements (Field.ScansElementPointers); it emits the
	// copy that refuses a nil one.
	HasElementPointerLists bool

	// HasGenericJSONLists is true when a column holds a Generic.JSON list
	// (Field.IsGenericJSONList); it emits the check that refuses a null
	// element in one before a write and after a native array is scanned.
	HasGenericJSONLists bool

	// GeoPointListTypes are the element types of the POINT[] list columns
	// (Field.IsGeoPointList), one per Go type and sorted; utils.go emits the
	// helpers that convert a list of each to and from []pgtype.Point.
	GeoPointListTypes []GeoPointListType

	// HasIntervalLists is true when a table has an INTERVAL[] list column
	// (Field.IsIntervalList); utils.go emits the helpers that convert a list
	// of durations to and from []time.Duration.
	HasIntervalLists bool

	// HasVectors is true when a table, queue or projection has a vector(n) or
	// vector(n)[] column (D84); it writes nearest.go, the vector's text form
	// and, when HasNearest is true (a table has a single vector(n) column),
	// each such repository's Nearest. HasVectorLists is true when any table,
	// queue or projection has a vector(n)[] column. HasVectorHistory and
	// HasDecimalHistory are true when a versioned table has a vector or a
	// NUMERIC column, whose to_jsonb text and number utils.go's history
	// helpers read. HasDecimalFilters is true when a table has a single
	// NUMERIC column, whose filter is a DecimalFilter. NearestMetrics are the
	// metrics Nearest orders by, sqlutil's, and DefaultNearestK the rows it
	// reads unless told.
	HasVectors        bool
	HasNearest        bool
	HasVectorLists    bool
	HasVectorHistory  bool
	HasDecimalHistory bool
	HasDecimalFilters bool
	// OmitFindPage is go.orm_find_page = "off": no repository or projection
	// has FindPage (Repository.OmitFindPage).
	OmitFindPage       bool
	HasUUIDListFilters bool
	// HasUUIDArrayIn is true when a UUID filter's In and NotIn bind one
	// uuid[] parameter (go.orm_uuid_in = "array"): query.go then declares
	// uuidArrayText.
	HasUUIDArrayIn bool
	// HasSeats is true when a repository's table implements Seats (D104,
	// D108): query.go then emits the internal seatOccupantFilter and
	// seatCanonicalSubject helpers used by <Type>SeatedIn.
	HasSeats        bool
	NearestMetrics  []sqlutil.NearestMetric
	DefaultNearestK int

	// HasIntervalHistory is true when a versioned table has an INTERVAL or
	// INTERVAL[] column; utils.go emits the helpers that read the interval
	// text to_jsonb writes in a history row.
	HasIntervalHistory bool

	// UUIDGoType is the Go type used for primary-key / foreign-key plumbing
	// (e.g. "types.IdentityUUID"). Resolved from the schema's UUID-like
	// scalar; all UUID-like superscalar aliases share one underlying type, so
	// a single plumbing type interoperates across tables.
	UUIDGoType string

	// UserIDGoType is the Go type carried in the ORM user context and
	// assigned to createdBy/updatedBy audit fields. Resolved from the audit
	// fields' own scalar, falling back to UUIDGoType.
	UserIDGoType string

	// Actor is the system actor AsSystem acts as and whether an update
	// needs an acting user (D87), and the DB service's import permission
	// (#1043), which each version graph's facade makes its engine with.
	// The repositories have no import path of their own (#1044).
	Actor sqlutil.Actor

	// Naming supplies the scalar and schema-ir module paths go.mod requires.
	Naming naming.Naming

	// HasHistoryActor is true when a versioned repository has a history
	// actor column (Repository.HistoryActorCol); it emits the helpers its
	// hard deletes set and clear Naming.HistoryActorSetting through.
	HasHistoryActor bool

	// ScalarLibReplacePath is the go.mod replace target for superscalar,
	// relative to the output directory. Empty omits the directive.
	ScalarLibReplacePath string

	// SchemaIRReplacePath is the go.mod replace target for schema-ir (a
	// transitive dependency via superscalar), relative to the output
	// directory. Empty omits the directive.
	SchemaIRReplacePath string

	// VersionGraphs are the schema's version graphs (D17, D19). Each gets a
	// versiongraph_<name>.go facade over the version-graph engine, and any
	// gets the declarations the facades share in database.go and a
	// requirement on the version-graph runtime's Go module.
	VersionGraphs []VersionGraph

	// VersionGraphReplacePath is the go.mod replace target for the
	// version-graph binding, relative to the output directory. Empty omits
	// the directive; it is only written when the schema has a graph.
	VersionGraphReplacePath string

	// Pins are the runtime modules go.mod takes from the module proxy, at
	// the release that generates it (SetReleasePins).
	Pins naming.Pins

	// Queues are the schema's queues, sorted by name (D53). Any writes
	// queues.go, which enqueues and claims their messages.
	Queues []Queue

	// HasSearch is true when a repository's table has search fields
	// (Repository.HasSearch), or a projection's view searches its source's
	// (D99); it writes search.go, the words of a search text and each
	// word's LIKE pattern, which the filters' SearchText conditions take
	// (D62, amended).
	HasSearch bool

	// HistoryActorCTE and ClearHistoryActor are the statements a hard
	// delete of a versioned table with an actor column runs
	// (sqlutil.HistoryActorCTE), over Naming.HistoryActorSetting.
	HistoryActorCTE   string
	ClearHistoryActor string

	// HasEncryptedFields is a schema with an Encrypted<T> field (D85): it
	// writes encrypted.go, the Database takes Options (WithFieldKeys), and
	// go.mod requires the schema runtime, whose fieldcrypt package seals
	// and opens the envelopes. SchemaRuntimeReplacePath is that module's
	// replace target, relative to the output directory; empty omits it.
	HasEncryptedFields      bool
	HasTypedEncryptedFields bool
	// QueryPackage is go.orm_query_package = "on": query.go
	// and search.go go to the package query/, with exports.go, and the
	// ORM's package gets query_aliases.go.
	QueryPackage        bool
	HasBlindIndexFields bool

	// HasMergeable is true when a table implements Mergeable (D147):
	// merge.go then holds each one's MergeInto.
	HasMergeable             bool
	SchemaRuntimeReplacePath string

	// DefaultLimit is the rows a read or a Reencrypt batch takes unless
	// told (sqlutil.DefaultLimit).
	DefaultLimit int

	// Clauses are the clauses upsert.go writes an upsert's WHERE and a
	// read of the rows that hold keys with (D89), TxStatements the
	// statements transaction.go begins a transaction of options and nests
	// a savepoint with, and NearestSettings the settings of a vector
	// index's scan Nearest's options set, NearestSettingsStatement the
	// statement that sets them.
	Clauses                  sqlutil.Clauses
	TxStatements             TxStatements
	NearestSettings          []sqlutil.NearestSetting
	NearestSettingsStatement string

	// Projections are the schema's projections with a key, which
	// projections.go reads through read-only repositories (D90).
	Projections []ProjectionRepository

	// Queries are the database's declared queries (D86), which queries.go
	// runs; none for a database that declares none.
	Queries []Query

	// Rules are the schema's tables whose fields are behaviors (D103), nil
	// for a schema with none: rules.go embeds their layout document, go.mod
	// requires the rules Go module (Naming.RulesGoModule), and each such
	// repository runs its writes and its uses' operations through the core.
	Rules *Rules

	// RulesReplacePath is the go.mod replace target for the rules Go module,
	// relative to the output directory; empty omits the directive. It is only
	// written when Rules is set.
	RulesReplacePath string

	// SQLite is a database whose DB service lists the sqlite dialect
	// (Options.SQLite): sqlite.go then holds the SQLite database, and each
	// repository has a table on SQLite (Repository.SQLite) whose
	// repository sqlite_<table>.go writes (D116).
	SQLite bool

	// FindWithTotal is go.orm_find_total = "with_total": database.go
	// exports DefaultFindLimit and ErrDefaultLimitExceeded, each
	// <Type>FindOptions of a table and a projection has WithTotal, and a
	// FindMany counts only when it is set (Repository.FindWithTotal).
	FindWithTotal bool

	// Access is the database's per-record access (D156, D180), nil for a
	// database with no @audience, @accessGrants or @accessLog table: it
	// writes access.go, and go.mod requires the schema runtime, whose
	// access package holds the principal.
	Access *AccessModel

	// RowFeatures are the database's references and attachments (D154,
	// D184), nil for a database with no @references or @attachments table
	// and no Comments: it writes rowrefs.go, and go.mod requires the
	// schema runtime, whose rowrefs package runs them.
	RowFeatures *RowFeaturesModel

	// Share is the database's share descriptor (#1360, sharedesc), as JSON;
	// "" for a database with no share links, no invitations and no
	// @mentions: it writes share.go, and go.mod requires the schema
	// runtime, whose share package reads it.
	Share string

	// Sharing is what makes, lists and ends those, and reads another person
	// as they would call (#1360), nil for a database whose rows open to
	// nobody but the signed-in and that has no guests: it writes sharing.go.
	Sharing *SharingModel

	// CrossTables are the database's calendar sources and search index
	// (D152, D155, D187), nil for a database with neither: it writes
	// crosstable.go, and go.mod requires the schema runtime, whose
	// crosstable package reads them.
	CrossTables *CrossTablesModel

	// Notifications is the database's notifier (D153, D190), nil for a
	// database that does not use it: it writes notifications.go, and
	// go.mod requires the schema runtime, whose notifications package
	// holds the host.
	Notifications *NotificationsModel

	// Orchestration is the database's parties, inbound path and agent
	// dispatcher (D157, D158, D192), nil for a database with none or with
	// no notifier: it writes orchestration.go, and go.mod requires the
	// schema runtime, whose orchestration package holds the host.
	Orchestration *OrchestrationModel

	// HasTenancy reports whether the DB schema uses first-class row-level
	// multi-tenancy (#923): go.mod requires the HTTP runtime (for tenancy)
	// and generated database/repository files enforce tenant scoping.
	HasTenancy bool

	// ConformanceTrace arms the repositories' runtime conformance seams (#928).
	ConformanceTrace bool

	// HTTPRuntimeReplacePath is the go.mod replace target for the HTTP
	// runtime Go module, relative to the output directory. Empty omits it;
	// needed by tenancy, conformance tracing and audit chains.
	HTTPRuntimeReplacePath string

	// AuditChains lists the @auditChain and chained @accessLog repositories (#925).
	AuditChains []AuditChainRepo
}

// SearchQueueOf returns the SearchQueue of the repository for typeName, or ""
// if none. Used by merge.tmpl to wake searchable tables whose rows a merge
// repointed or deleted.
func (o *ORMOutput) SearchQueueOf(typeName string) string {
	for _, repo := range o.Repositories {
		if repo.TypeName == typeName {
			return repo.SearchQueue
		}
	}
	return ""
}

// HasMergeSearchWakes reports whether any merge step in the schema targets a
// table with a SearchQueue.
func (o *ORMOutput) HasMergeSearchWakes() bool {
	for _, repo := range o.Repositories {
		if o.HasMergeSearchWakesFor(repo) {
			return true
		}
	}
	return false
}

// MergesReachInto reports whether a merge step of the schema removes deleted
// rows that reference the row that stays (sqlutil.MergeReach.Into).
func (o *ORMOutput) MergesReachInto() bool {
	return slices.ContainsFunc(o.Repositories, func(r Repository) bool { return mergeReachesInto(r.Merge) })
}

func mergeReachesInto(plan *sqlutil.MergePlan) bool {
	return plan != nil && slices.ContainsFunc(plan.Steps, func(step sqlutil.MergeStep) bool { return step.Reach != nil && step.Reach.Into })
}

// HasLinkPairs reports whether a link of the schema holds fields equal on both
// of its rows (within).
func (o *ORMOutput) HasLinkPairs() bool {
	return slices.ContainsFunc(o.Repositories, func(r Repository) bool {
		return r.Table != nil && sqlutil.HasPairs([]sqlutil.TableModel{*r.Table})
	})
}

// MergesPart reports whether a merge of the schema could part the fields a
// link holds equal on both rows (sqlutil.MergePlan.Parts).
func (o *ORMOutput) MergesPart() bool {
	return slices.ContainsFunc(o.Repositories, func(r Repository) bool { return r.Merge != nil && len(r.Merge.Parts) > 0 })
}

// HasMergeSearchWakesFor reports whether any merge step of repo targets a
// table with a SearchQueue.
func (o *ORMOutput) HasMergeSearchWakesFor(repo Repository) bool {
	if repo.Merge == nil {
		return false
	}
	for _, step := range repo.Merge.Steps {
		if o.SearchQueueOf(step.Source) != "" {
			return true
		}
	}
	return false
}

// HasMergeDocuments reports whether a merge writes the documents of a table
// that Collaborative keeps, through the behaviors' core (#1348).
func (o *ORMOutput) HasMergeDocuments() bool {
	for _, repo := range o.Repositories {
		if repo.Merge != nil && slices.ContainsFunc(repo.Merge.Steps, func(step sqlutil.MergeStep) bool { return step.Documents != nil }) {
			return true
		}
	}
	return false
}

// MergeDocumentsHolder is the repository of the table whose documents a step
// of a merge writes through the core.
func (o *ORMOutput) MergeDocumentsHolder(documents *sqlutil.MergeDocuments) (Repository, error) {
	for _, repo := range o.Repositories {
		if repo.TypeName == documents.Type {
			return repo, nil
		}
	}
	return Repository{}, fmt.Errorf("ormgen: a merge writes the documents of %s, which has no repository", documents.Type)
}

// TxStatements are sqlutil's statements of a transaction of options and a
// nested one (D89), as transaction.go writes them.
type TxStatements struct {
	IsolationLevels                                 []IsolationLevel
	Begin, Isolation, ReadOnly                      string
	Savepoint, Release, RollbackTo, SavepointPrefix string
}

// IsolationLevel is an isolation level as transaction.go writes it: its
// constant's name, ReadCommitted, and sqlutil's.
type IsolationLevel struct {
	sqlutil.IsolationLevel
	GoName string
}

// txStatements are sqlutil's.
func txStatements() TxStatements {
	var levels []IsolationLevel
	for _, level := range sqlutil.IsolationLevels() {
		levels = append(levels, IsolationLevel{IsolationLevel: level, GoName: codegen.ToPascalCase(strings.ReplaceAll(level.Name, " ", "_"))})
	}
	return TxStatements{
		IsolationLevels: levels,
		Begin:           sqlutil.Begin,
		Isolation:       sqlutil.Isolation,
		ReadOnly:        sqlutil.ReadOnly,
		Savepoint:       sqlutil.Savepoint,
		Release:         sqlutil.ReleaseSavepoint,
		RollbackTo:      sqlutil.RollbackToSavepoint,
		SavepointPrefix: sqlutil.SavepointPrefix,
	}
}

// ModuleDependencyReplace keeps local generated type dependencies resolvable
// when the ORM module is the main Go module; dependency replace directives are
// not inherited from the generated types module.
type ModuleDependencyReplace struct {
	Module  string
	RelPath string
}

// GeoPointListType is the element type of a POINT[] list column. utils.go
// names its helpers after Symbol (Field.GeoPointListValue,
// Field.GeoPointListCopy, Field.GeoPointListDecodeCall).
type GeoPointListType struct {
	GoType string // e.g. "types.GeoLocation"
	Symbol string // e.g. "GeoLocation"
}

// Repository represents a generated repository for a table.
type Repository struct {
	// OwnSelection is go.orm_default_selection = "own" (D164): the type's
	// Fields has Own, and a relation selected without a nested selection
	// hydrates with the target's Own, not its All.
	OwnSelection bool

	// FindWithTotal is go.orm_find_total = "with_total": FindMany counts
	// only when its options set WithTotal, and a read with no Limit and no
	// WithTotal, or a history list read with no Limit, refuses more than
	// DefaultFindLimit rows with ErrDefaultLimitExceeded.
	FindWithTotal bool

	Name                   string // e.g. "OrderRepository"
	TypeName               string // e.g. "Order"
	TableName              string // e.g. "order"
	QuotedTableName        string // e.g. "order" or "\"user\""
	PrimaryKeyType         string // e.g. "types.IdentityUUID"
	PrimaryKeyCol          string // e.g. "id"
	QuotedPrimaryKey       string // e.g. "id" or "\"order\""
	PrimaryKeyIsUUID       bool   // gates id.ToUUID() coercion in SQL arguments
	PrimaryKeySQLType      string // the key column's SQL type as sqlgen writes it, e.g. "UUID", which GetVersions casts its key array to (D166)
	PrimaryKeyField        string // schema field name, e.g. "id" or "orderId"
	LookupKeyType          string // GetManyByIDs key: UUIDGoType for a UUID key, else PrimaryKeyType
	HasSoftDelete          bool   // deletedAt field present
	DeletedAtCol           string // deletedAt's column, as @column names it (D85), which a history image keys
	HasDeletedBy           bool   // deletedBy field present (soft deletes stamp it)
	Versioned              bool   // history table/read methods should be generated
	HasVersion             bool   // _version column and the fenced UpdateOneIfVersion/DeleteOneIfVersion (@versioned or @optimistic)
	HasPruneHistory        bool   // @versioned retentionDays declared; PruneHistory method generated
	PruneFunctionName      string // generated SQL prune function name (e.g. "order_prune_history")
	HistoryTableName       string
	QuotedHistoryTableName string
	HistoryOperationCol    string
	HistoryDataCol         string
	HistoryRecordedAtCol   string
	Fields                 []Field
	Relationships          []Relationship
	AudienceWrites         *AudienceWrites // what holds a write of the rows beside their own audience (#1324); nil without
	AudienceParent         bool            // another table's rows inherit an audience from this one's
	ReferencedBy           []InboundReference
	OrderedMembers         []ColumnMember // fields + to-one FKs in schema order (matches DDL column order)

	// Released is the table of a graph member's released rows (D139,
	// ir.TypeDef.ReleasedOf), and ReleasedOf that member's type. The
	// graph's Release owns the rows, so the repository reads them and has
	// no create, upsert, update or delete, its interface and its no-op
	// have none either, and query.go leaves out <Type>Update and
	// <Type>UniqueKey, which only writes take. False and "" for any other
	// table. It is not D150's read-only scope, the
	// ReadOnly<T>RepositoryInterface every repository has.
	Released   bool
	ReleasedOf string
	// LiveRoot is a released rows' table whose graph's root is
	// soft-deletable (sqlutil.TableModel.LiveRoot, D139): its reads leave
	// out the rows of a soft-deleted root, as a soft-deleted row's, by the
	// statements' Live condition, unless IncludeDeleted asks for them, and a
	// restore of the root sees them again.
	LiveRoot bool

	// Merge is what MergeInto of a table that implements Mergeable runs
	// (D147): the statements sqlutil writes from the relations and the
	// unique indexes of the schema. Nil for any other table.
	Merge *sqlutil.MergePlan

	// HistoryActorCol is, on a versioned table, the column a delete
	// tombstone records its actor in: deleted_by when the table has one,
	// else updated_by, else empty. When it is set, generated hard deletes set
	// the history actor setting from the context user for the statement.
	HistoryActorCol string

	// HasSearch is true when a column of the table is a search field
	// (@searchField), as sqlgen's Table.SearchFields counts them, so the
	// table has the generated search_text column. Its filter then has
	// SearchText, whose words are each a condition on QuotedSearchColumn
	// (D62, amended).
	HasSearch bool

	// QuotedSearchColumn is the search_text column as SQL names it, quoted
	// when it must be; empty when the table has no search fields.
	QuotedSearchColumn string

	// SortFields are the fields FindPage orders the table's rows by (D60,
	// amended): the primary key first, then each Sortable field in schema
	// order. <Type>SortField names one of them, and the generated
	// <type>SortColumns, which maps each to its column, is the only text of
	// a sort that FindPage writes into SQL.
	SortFields []Field

	// Table is the table as sqlutil models it for both ORMs (D79), and SQL
	// its statements, which the repository runs as the TypeScript
	// repositories run them.
	Table *sqlutil.TableModel
	SQL   sqlutil.TableStatements

	// Fences are the table's @fenced fields (D119), sqlutil's FenceModel:
	// an update, an UpdateMany and an upsert's update add the bump of each
	// fence their assignments advance (fences.go), and a soft delete and a
	// reseal carry it in SQL's statements.
	Fences []sqlutil.FenceModel

	// FenceCAS holds the per-fence compare-and-set metadata for emitting
	// UpdateOneIf<Field> on non-released tables (D119). FenceExistsSQL checks
	// whether a live row holds the key when a fenced update matches no row.
	FenceCAS       []FenceCAS
	FenceExistsSQL string

	// UniqueKeys are the keys UpsertOne may be keyed by (D79), each with
	// the name of its <Type>UniqueKey constant.
	UniqueKeys []UniqueKey

	// SearchCondition is the condition of one word of the filter's
	// SearchText, sqlutil.SearchConditionOf; empty without search fields.
	SearchCondition string

	// Clauses are sqlutil.PostgresClauses, which an upsert's update writes
	// a NULL it compares with (D89), and BatchRows the most rows one
	// statement of UpsertMany or CreateMany writes
	// (sqlutil.TableModel.BatchRows).
	// QualifiedKey is the primary key's column qualified by the table, which
	// Nearest's ExcludeIDs leaves out the keys of.
	Clauses      sqlutil.Clauses
	BatchRows    int
	QualifiedKey string

	// PathRelations are the to-one relations a filter reaches through
	// (D90), sqlutil's ToOne: the filter's <Field> keeps the rows whose
	// relation points at a live row its target's filter finds.
	PathRelations []PathRelation

	// IDLists are the table's lists of ids a row rule may name (#735): the
	// filter's unexported condition of the rows whose list holds an id,
	// which <Type>Holding<Field> sets and no request's filter names.
	IDLists []IDList

	// Seats is the table's Seats behavior metadata for row-rule filtering
	// (D104, D108): query.go emits <Type>SeatedIn(seat, subject) which sets
	// the unexported seatOccupant filter and, for a seat with fromField, ORs
	// the fromField column condition. Nil for tables that do not implement
	// Seats.
	Seats *ORMSeats

	// ManyRelations are the one-to-many relations a filter reaches through
	// (D108, D180): the filter's <Name> keeps the rows some row of the
	// relation's source points at, among those its source's filter finds.
	ManyRelations []ManyRelation

	// EncryptedFields are the table's Encrypted<T> fields (D85), which
	// encrypted.go seals and opens; GeneratesKey is a table whose create
	// generates a UUID key the input leaves unset, since each envelope is
	// bound to its row's key (sqlutil.TableModel.GeneratesKey); and
	// PrimaryKeyIsPointer a key the Go type holds as a pointer.
	EncryptedFields         []Field
	HasTypedEncryptedFields bool
	HasBlindIndexFields     bool
	GeneratesKey            bool
	// NewRowKey is the fieldcrypt function that makes such a key: NewRowKey,
	// or NewRowKeyV7 for a key of AutoGenerate<T, { version: 7 }>.
	NewRowKey           string
	PrimaryKeyIsPointer bool

	// VectorFields are the table's vector(n) fields (D84), which Nearest
	// orders its rows by; a table with one gets Nearest, and findRows
	// collects the distance Nearest selects.
	VectorFields []Field

	// HasBehaviors is a table that composes behaviors as a table, on its
	// fields or by implements (D103): its repository reads the owned
	// fields, leaves them out of <Type>Create, its create and upsert input,
	// and of <Type>Update, and runs its creates, updates, deletes and each
	// use's operations through the core in a transaction. Uses are its
	// uses, in the type's list order, each of whose operations hang under
	// a method named for its member, its field or its behavior;
	// OwnedFields the fields they own, which an upsert fills from the
	// core's create; and CoreOwn its own columns as the core reads them,
	// in the layout's order, an encrypted one left out. All are empty for
	// any other table.
	HasBehaviors bool
	Uses         []RepositoryUse
	StateEnums   []GoEnum
	OwnedFields  []RepositoryOwnedField
	CoreOwn      []CoreOwnColumn

	// Preconditions is a table that composes behaviors in a database one of
	// whose uses takes a command's preconditions (Rules.Preconditions,
	// D104): each command its repository runs through the core presents
	// the preconditions WithPreconditions names. False for any other table.
	Preconditions bool
	// CreatesRows is a table one of whose uses' operations makes rows of it
	// (registry.BehaviorOperation.Creates, Tree's copy, #1360): what an
	// operation stamps then names the created rows' audit columns too.
	CreatesRows bool

	// CreateBehaviors are the uses of a table that composes behaviors whose
	// behavior takes create parameters (#729), in the uses' order: its
	// CreateOne takes CreateOptions, whose Behaviors name each by its
	// member. None for any other table.
	CreateBehaviors []RepositoryCreateBehavior

	// DeadlineQueue is the deadline queue of a table whose behaviors arm
	// deadlines (D103), its message's type (TicketDeadline), whose
	// RunDeadline runs one; "" for any other table. NoUpsert is a table
	// whose behaviors keep sub-tables or arm deadlines, which has no
	// upsert: an upsert inserts the row the core's create gives it and
	// applies no change set, and such a create writes sub-table rows or
	// arms a deadline (D103, Left for later).
	DeadlineQueue string
	NoUpsert      bool

	// OmitUpserts leaves the table's upserts out under go.orm_upserts =
	// "off": UpsertOne, UpsertOneResult and UpsertMany and the code only
	// they run. It sets NoUpsert too, which leaves them out of the
	// interface and the no-op repository.
	OmitUpserts bool

	// OmitFindPage leaves FindPage out under go.orm_find_page = "off": the
	// method, its interface's and its no-op repository's, and the code only
	// it runs, the sort parser and the page key's argument among them.
	OmitFindPage bool

	// TableOrder is the order a person sets the rows of a table that
	// composes Ordered in (#1316, sqlutil.TableModel.TableOrder): the
	// terms a FindPage that names no sort orders by, before the key, and
	// TableOrderBy them as an ORDER BY's, the key last, which a read of a
	// relation's rows under a limit per parent orders by when it names no
	// order. Empty for every other table, whose default order is the
	// key's.
	TableOrder   []sqlutil.OrderTermSQL
	TableOrderBy string

	// Deadline is how RunDeadline reads a message of DeadlineQueue; nil
	// for a table without one.
	Deadline *DeadlineMessage

	// ChangeQueue is the change queue of a table whose writes behaviors
	// hear (D103), its message's type (TicketChange), whose RunChange runs
	// one; "" for any other table. Change is how RunChange reads a message
	// of it; nil for a table without one.
	ChangeQueue string
	Change      *ChangeMessage

	// EventQueue is the event queue of a table whose behaviors emit events
	// (D104), its message's type (ProblemEvent), whose RunEvent spends a
	// claimed message and runs the project's handler in one transaction;
	// "" for any other table.
	EventQueue string

	// SearchQueue is the indexing queue of a @searchable table (D155), or of
	// an @accessGrants table in a database with environment search (#604),
	// woken after writes that affect at least one row; "" for any other table.
	SearchQueue string

	// SQLite is the table on SQLite, for a database whose DB service lists
	// the sqlite dialect (D116); nil for any other. sqliteTargets are the
	// tables of the database by type, whose keys a relation's column
	// holds.
	SQLite        *SQLiteTable
	sqliteTargets map[string]sqliteTarget

	// TenantScoped reports whether this table carries a tenant_id column
	// and enforces row-level tenant isolation (#923). TenantColumn is the
	// quoted column name ("tenant_id") when TenantScoped is true.
	TenantScoped     bool
	TenantColumn     string
	AuditChained     bool
	AuditScopeColumn string // Qualified SQL identifier for a per-scope chain.

	// ConformanceTrace, HasAudience, and StateMachineFields arm repository
	// conformance hooks when outputs.sql.conformanceTrace is enabled (#928).
	ConformanceTrace   bool
	HasAudience        bool
	StateMachineFields []StateMachineFieldInfo

	// Import requirements computed from the field/relationship shapes so the
	// repository template emits exactly the imports it uses.
	NeedsTime               bool
	NeedsSQLNull            bool
	NeedsReflect            bool
	NeedsPgtype             bool
	HasJSONUnionCollections bool
}

// PathRelation is a to-one relation a filter reaches through (D90):
// sqlutil's, with its member of the filter, GoField: the relation's field
// in PascalCase, then go.orm_relation_filter_suffix (D163).
type PathRelation struct {
	sqlutil.ToOne
	GoField      string
	OrderGoField string
}

// ManyRelation is a one-to-many relation a filter reaches through (D108,
// D180): sqlutil's, with its member of the filter, GoField, its name in
// PascalCase then go.orm_relation_filter_suffix (D163); Probe, the
// table's key in the foreign keys of the source's rows of the WHERE %s;
// and SourceLive, the source's live condition, empty for a source with no
// deletedAt.
type ManyRelation struct {
	sqlutil.ToMany
	GoField    string
	Probe      string
	SourceLive string
	// Internal marks an unexported internal sub-table filter (Seats
	// occupants) that is not a declared schema relation.
	Internal bool
}

// ORMSeats describes a table's Seats behavior for row-rule filtering (D104, D108).
type ORMSeats struct {
	Table         string
	FKEq          string
	SeatColumn    string
	SubjectColumn string
	Seats         []ORMSeat
}

// ORMSeat is one declared seat of a table's Seats config.
type ORMSeat struct {
	Name        string
	FromGoField string
	FromIsUUID  bool
}

// HasFromFields reports whether any seat of s is backed by a table column.
func (s *ORMSeats) HasFromFields() bool {
	if s == nil {
		return false
	}
	for _, seat := range s.Seats {
		if seat.FromGoField != "" {
			return true
		}
	}
	return false
}

// FenceCAS describes one @fenced field for emitting UpdateOneIf<Field> (D119).
type FenceCAS struct {
	Field           string
	GoField         string
	GoType          string
	Column          string // quoted SQL column name, matching tableFence.column
	ColumnName      string // unquoted column name, for behavior OwnColumns
	Bump            string
	PostgresWhere   string
	SQLiteWhere     string
	PostgresLockSQL string
	SQLiteReadSQL   string
	SQLiteColumn    int
}

// UniqueKey is a key UpsertOne may be keyed by: sqlutil's, with the Go
// constant that names it, <Type>UniqueBy<Fields>. QuotedColumns are its
// columns as a batch insert's cells name them, and KeyParts the Go
// expressions of a row's values of it, row a *types.<Type>, which UpsertMany
// matches the rows a statement returns to its inputs by (D89).
type UniqueKey struct {
	sqlutil.UniqueKey
	Const         string
	QuotedColumns []string
	KeyParts      []string
}

// ReadsLive reports whether the repository's reads leave rows out by the
// statements' Live condition, unless IncludeDeleted asks for them: a
// soft-deletable table's deleted rows, or the released rows of a
// soft-deleted root (LiveRoot, D139).
func (r Repository) ReadsLive() bool {
	return r.HasSoftDelete || r.LiveRoot
}

// KeepsDeleted reports whether a delete leaves the table's rows deleted in
// place, so that a read lists them (DeletedOnly) and Restore brings one
// back (#1360). The released rows of a graph member are written by no
// repository, so theirs has neither.
func (r Repository) KeepsDeleted() bool {
	return r.HasSoftDelete && !r.Released
}

// RestoresRow reports whether the repository's own statement restores a
// row, rather than the core of the behaviors the table composes.
func (r Repository) RestoresRow() bool {
	return r.KeepsDeleted() && !r.HasBehaviors
}

// DeletedAtSQL is deletedAt's column qualified by the table, which a list
// of the deleted rows reads the newest of first (#1360).
func (r Repository) DeletedAtSQL() string {
	return r.Table.Quoted + "." + r.Table.AuditQuoted(sqlutil.AuditDeletedAt)
}

// DeletedAtPageKey is deletedAt's column of the row a page's key names, as
// a statement's PageAfter reads it.
func (r Repository) DeletedAtPageKey() string {
	return "page_key." + r.Table.AuditQuoted(sqlutil.AuditDeletedAt)
}

// DeletedOrder is the order a read of the deleted rows that names none
// reads them in: the last deleted first, then by the key.
func (r Repository) DeletedOrder() string {
	return " ORDER BY " + r.DeletedAtSQL() + " DESC, " + r.Table.Quoted + "." + r.Table.KeyColumn().Quoted + " DESC"
}

// IsDeleted is the condition that a row the statement names no table of is
// deleted.
func (r Repository) IsDeleted() string {
	return strings.TrimPrefix(r.SQL.Deleted, " AND ")
}

// DeletedVersion is the statement that reads the _version of a deleted row
// by its key, as SQL.Version reads a live one's.
func (r Repository) DeletedVersion() string {
	return strings.TrimSuffix(r.SQL.Version, r.SQL.Live) + r.SQL.Deleted
}

// KeepsDeleted reports whether a repository's table keeps its deleted rows
// (Repository.KeepsDeleted).
func (o *ORMOutput) KeepsDeleted() bool {
	return slices.ContainsFunc(o.Repositories, Repository.KeepsDeleted)
}

// RestoresRows reports whether a repository's own statement restores a row
// (Repository.RestoresRow).
func (o *ORMOutput) RestoresRows() bool {
	return slices.ContainsFunc(o.Repositories, Repository.RestoresRow)
}

// ReleasedRepositories are the repositories that only read, those of a
// graph member's released rows (Repository.Released, D139), in the
// output's order, which the README names.
func (o *ORMOutput) ReleasedRepositories() []Repository {
	var out []Repository
	for _, repo := range o.Repositories {
		if repo.Released {
			out = append(out, repo)
		}
	}
	return out
}

// HasArrayRelationships reports whether any relationship is a hasMany or
// manyToMany.
func (r Repository) HasArrayRelationships() bool {
	for _, rel := range r.Relationships {
		if rel.IsArray {
			return true
		}
	}
	return false
}

// HasHasManyRelationships reports whether any relationship is a one-to-many
// @hasMany relation (not a @manyToMany join table).
func (r Repository) HasHasManyRelationships() bool {
	for _, rel := range r.Relationships {
		if rel.IsArray && !rel.IsManyToMany {
			return true
		}
	}
	return false
}

// HasManyToManyRelationships reports whether any relationship is a
// join-table @manyToMany relation.
func (r Repository) HasManyToManyRelationships() bool {
	for _, rel := range r.Relationships {
		if rel.IsManyToMany && rel.Join != nil {
			return true
		}
	}
	return false
}

// HasExpressionKeys reports whether any unique key of the repository is over a
// SQL expression (D83, D105).
func (r Repository) HasExpressionKeys() bool {
	for _, key := range r.UniqueKeys {
		if key.Expression {
			return true
		}
	}
	return false
}

// UseSealedValues reports whether the repository carries sealed encrypted
// ciphertexts and/or blind-index tokens outside types.<Type> (typed v2
// envelopes or @blindIndex columns, #661).
func (r Repository) UseSealedValues() bool {
	return r.HasTypedEncryptedFields || r.HasBlindIndexFields
}

// BlindIndexFields returns the repository's @blindIndex Encrypted<T> fields.
func (r Repository) BlindIndexFields() []Field {
	var out []Field
	for _, f := range r.EncryptedFields {
		if f.HasBlindIndex {
			out = append(out, f)
		}
	}
	return out
}

// NeedsEncryptedReflect reports whether encrypted.go uses reflect.ValueOf for
// any optional non-pointer typed Encrypted<T> field (#661).
func (o *ORMOutput) NeedsEncryptedReflect() bool {
	for _, repo := range o.Repositories {
		if repo.Released || !repo.UseSealedValues() {
			continue
		}
		for _, f := range repo.EncryptedFields {
			if f.IsTypedEncrypted && !f.DerefValue && !f.IsRequired && !f.OptionalNilCheck {
				return true
			}
		}
	}
	return false
}

// Field represents a database column backed by a schema field.
type Field struct {
	Name               string // schema field name (e.g. "displayName")
	DBName             string // column name (e.g. "display_name")
	QuotedDBName       string // quoted column name
	IRType             string // schema type name (e.g. "Identity.UUID")
	GoType             string // base Go type matching typegen output (e.g. "types.IdentityUUID")
	IsRequired         bool
	IsArray            bool
	IsArrayOfArrays    bool // T[][] (IsArray is set too): a JSONB column, see IsJSONField
	IsMap              bool
	NullableMapValues  bool // optional non-union map: typegen emits map[string]*T (map[string][]*T for lists)
	IsUnion            bool // closed union; JSON decoding dispatches through types.<IRType>Wrapper
	IsPrimaryKey       bool
	IsAuditField       bool // createdAt/createdBy/updatedAt/updatedBy/deletedAt/deletedBy
	IsAuditTimestamp   bool // createdAt/updatedAt
	IsAuditUser        bool // createdBy/updatedBy: filtered by, as the timestamps are (D108)
	IsAuditDeletedAt   bool // deletedAt: filtered by, which a read that includes deleted rows tells them by (#1049)
	IsInternalMetadata bool // superschematic-managed metadata column such as _version
	IsAutoGenerated    bool
	HasDefault         bool
	DeclaredDefault    string // the @default as the schema writes it, "" without one (HasDefault)
	DefaultsToNow      bool   // Default<T, "now"> (D88): a create that leaves it zero leaves it to the database
	IsJSONField        bool   // stored as JSONB (maps, @jsonField, T[][]); scanned via []byte + JSON codec
	// JSONKind is the one kind of JSON value the field's JSON column holds,
	// "" for any (sqlutil.JSONKindOf).
	JSONKind         sqlutil.JSONKind
	IsScalarType     bool   // scalar or enum (value type in typegen output)
	JSONUnionDecoder string // generated per-repository decoder for a closed-union JSON field
	// VariantByFunc names the generated function that reads a variant
	// field's sibling from the row (D149), whose value JSONUnionDecoder
	// then decodes the member it names by; VariantByBody is its body, over
	// entity. Empty for every other field.
	VariantByFunc    string
	VariantByBody    string
	VariantByDBName  string
	IsNullableEnum   bool // optional enum: typegen emits *Enum
	IsNullableScalar bool // optional scalar typegen emits as *Scalar (an integer-like one only without a default, or DistinctNull)
	IsNullableBool   bool // optional boolean, number or string typegen emits as a pointer (codegen.GoOptionalShapes): *bool for a boolean without a default
	IsUUIDScalar     bool // non-array UUID-like scalar: values coerce via .ToUUID()
	IsIDList         bool // native UUID[] list column (sqlutil.ColumnModel.IsIDList), supporting concurrent-safe Add/Remove list ops (#814)
	IsDateTimeScalar bool // non-array datetime-like scalar: values coerce via time.Time()
	IsGeoPoint       bool // single scalar stored as POINT (Geo.Location): values convert through pgtype.Point, x = Lon, y = Lat
	IsGeoPointList   bool // list of a scalar stored as POINT, a native POINT[] column: values convert through []pgtype.Point
	IsInterval       bool // single scalar stored as INTERVAL (Temporal.Duration): values convert through time.Duration, whole microseconds
	IsIntervalList   bool // list of a scalar stored as INTERVAL, a native INTERVAL[] column: values convert through []time.Duration
	IsVector         bool // an Embedding.Vector stored as vector(n) (D84): values cross as pgvector's text, [1,2,3], which pgx sends and reads for a type it does not know
	IsVectorList     bool // a list of Embedding.Vector stored as vector(n)[] (D84): values cross as a Postgres text array of pgvector texts, {"[1,2]","[3,4]"}
	IsDecimal        bool // a scalar stored as NUMERIC (Generic.Decimal, D84), or each element of a NUMERIC[]: superscalar's GenericDecimal binds and scans its canonical text
	Dimensions       int  // a vector's dimensions, from its vector(n) column; 0 for any other field
	IsUUIDLike       bool
	IsStringLike     bool
	IsIntLike        bool
	IsFloatLike      bool
	IsBoolLike       bool
	IsDateTimeLike   bool
	// IsDateLike is a calendar value the row holds as text: a date
	// (Temporal.Date, a DATE column) or a wall date-time
	// (Temporal.LocalDateTime, a TIMESTAMP column), which
	// IsLocalDateTimeLike tells apart. Both bind as their text, scan
	// through a pgtype value (CalendarScanType) and filter as DateFilter.
	IsDateLike          bool
	IsLocalDateTimeLike bool
	IsJSONLike          bool
	IsEnum              bool // the field's type is an enum, local or imported
	IsSecret            bool // @secret: never sent to a client
	// IsEncrypted is an Encrypted<T> field (D85), whose column holds its
	// envelope: a write seals it and a read opens it (encrypted.go).
	// EncryptedTypeTag is the v2 envelope type tag for non-string Encrypted<T>
	// fields (empty for v1 string envelopes, #661). HasBlindIndex marks an
	// @blindIndex Encrypted<T> field with a companion <col>_bidx column.
	IsEncrypted               bool
	EncryptedTypeTag          string
	IsTypedEncrypted          bool
	HasBlindIndex             bool
	BlindIndexDBName          string
	QuotedBlindIndexDBName    string
	QualifiedBlindIndexDBName string
	// IsOwned is a field a behavior owns (D103, ir.FieldDef.Owned): its row
	// and its filter hold it, and <Type>Create and <Type>Update leave it
	// out, since only the behavior's operations change it.
	IsOwned bool
	// IsGivenAtCreate is an owned field a create gives (D147,
	// ir.FieldDef.GivenAtCreate: Aliased's name): <Type>Create holds it,
	// which the core hands the behavior, and <Type>Update does not.
	IsGivenAtCreate bool
	// StateEnum is the Go enum type name (e.g. OrderStatusState) when the
	// field is a field-anchored Workflow state column narrowed to its states
	// on types.<Type> and <Type>Filter (D104).
	StateEnum string

	// Sortable is true when FindPage can order the table's rows by the
	// field's column (D60, amended), as sqlutil's column says
	// (sqlutil.ColumnModel.Sortable): the primary key, or a column of one
	// value of text, times and UUIDs among it, or a number, as ir.SortValue
	// says of an API's sort field. A column that is an enum, a boolean,
	// JSON, a map, a list, a union or a point is not, and neither is
	// internal metadata or an audit field other than createdAt and
	// updatedAt. A @secret column is not either: a page's order would show
	// it. SortNulls is a sortable column that may be null (D112), whose
	// nulls FindPage orders last in either direction.
	Sortable  bool
	SortNulls bool

	// PreservesExplicitJSONNull is true only for a direct Generic.JSON scalar.
	// Its four-byte JSON `null` token is a value, distinct from SQL NULL.
	PreservesExplicitJSONNull bool
	// IsRichText marks a document's column (#1348): its value is a
	// types.RichText, which every write checks.
	IsRichText bool

	// IsGenericJSONList is true for a list (T[]) or a list of lists (T[][])
	// of a scalar that holds any JSON value (Generic.JSON). Its elements are
	// never null (D12, amended), but its Go element type can hold one: a nil
	// value, which is SQL NULL, or the JSON null token. The repository
	// refuses a null element before a write, and after it scans a native
	// JSONB[] column, where pgx reads one without an error.
	IsGenericJSONList bool

	// KeepsNullJSONElements is set on a Generic.JSON list under
	// go.json_list_null_elements = "keep": the repository keeps a null
	// element as the JSON null token, on a read of the row or of its
	// history and on a write, as the generated types do. Without it a
	// stored list that holds a null fails every read of its row.
	KeepsNullJSONElements bool

	// OptionalNilCheck is true when the optional/auto-generated insert path
	// detects a set value with `input.X != nil` (pointer, slice, or map Go
	// representations); false means reflect.ValueOf(...).IsZero() is used.
	OptionalNilCheck bool

	// DerefValue is true when the field's Go representation is a pointer
	// that must be dereferenced before being passed as a SQL argument.
	DerefValue bool

	// AutoGeneratedValue is true for an auto-generated field whose Go
	// representation is a value all the same: a string or a number, which
	// typegen makes no pointer when it is optional.
	AutoGeneratedValue bool

	// EnumDefault is the declared @default of a required, non-array enum
	// field, and of an @audience table's audience and agentAccess, whose
	// trigger refuses any value but its few too (accessChoice, D156).
	// CreateOne and CreateMany insert it when the caller leaves the field
	// at its Go zero value, the empty string, which is never one of them,
	// and a create through the behaviors' core hands the core it, as it
	// binds it; without it a struct literal that omits the field inserts ''.
	EnumDefault string

	// FilterKind is the kind of the field's filter (sqlutil.FilterKind),
	// whose operations the filter writes conditions for, in the order
	// sqlutil.FilterOps gives; empty for a field it holds no condition on.
	FilterKind sqlutil.FilterKind

	// SQL is the column's parts of the table's statements (D79).
	SQL sqlutil.ColumnStatements

	// UUIDArrayIn binds a UUID filter's In and NotIn as one uuid[]
	// parameter (go.orm_uuid_in = "array").
	UUIDArrayIn bool
}

// FilterCondition is one operation of a filter as query.go writes its
// condition (D79): Field is the filter's member of the <Type>Filter, f.Rating
// or f.CustomerID, Member the operation's member of it, SQL its condition
// and SQL2 the second one, Between's <= and IsNull's IS NOT NULL. Value is
// the Go expression of the value it binds, of the element Loop names for In,
// and Min and Max are Between's bounds.
type FilterCondition struct {
	Op       string
	Field    string
	Member   string
	SQL      string
	SQL2     string
	Value    string
	Loop     string
	Min, Max string
}

// ValueIsDeref reports whether the condition binds the operation's member
// as it is, *f.X.Member, which appendFilterValue binds when it is set.
func (c FilterCondition) ValueIsDeref() bool {
	return c.Value == "*"+c.Field+"."+c.Member
}

// ValueIsText reports whether an In's condition binds each element as its
// text, string(value), which appendFilterInText binds: a state enum's.
func (c FilterCondition) ValueIsText() bool {
	return c.Op == sqlutil.FilterIn && c.Loop != "" && c.Value == "string("+c.Loop+")"
}

// ValueIsElement reports whether an In's condition binds each element as it
// is, which appendFilterIn binds.
func (c FilterCondition) ValueIsElement() bool {
	return c.Op == sqlutil.FilterIn && c.Loop != "" && c.Value == c.Loop
}

// FilterConditions are the conditions of the field's filter, in the order
// sqlutil.FilterOps gives its kind's operations.
func (f Field) FilterConditions() []FilterCondition {
	conditions := filterConditions("f."+codegen.ToPascalCase(f.Name), f.FilterKind, f.SQL.Filter, f.StateEnum != "")
	if f.UUIDArrayIn {
		uuidArrayIn(conditions, f.SQL.Qualified)
	}
	return conditions
}

// FilterConditions are the conditions of the relationship's foreign key
// filter, f.<Field>ID, selected from the target table's key FilterKind (#679).
func (r Relationship) FilterConditions() []FilterCondition {
	kind := r.FilterKind
	if kind == "" {
		kind = sqlutil.FilterUUID
	}
	conditions := filterConditions("f."+codegen.ToPascalCase(r.FieldName)+"ID", kind, r.SQL.Filter, false)
	if r.UUIDArrayIn && kind == sqlutil.FilterUUID {
		uuidArrayIn(conditions, r.SQL.Qualified)
	}
	return conditions
}

// FilterType is the Go ORM filter struct name for the relationship's foreign
// key filter, f.<Field>ID, selected from the target table's key FilterKind
// (#679). Defaults to UUIDFilter.
func (r Relationship) FilterType() string {
	kind := r.FilterKind
	if kind == "" {
		kind = sqlutil.FilterUUID
	}
	if ft := (Field{FilterKind: kind}).FilterType(); ft != "" {
		return ft
	}
	return "UUIDFilter"
}

// filterUUIDArray is the operation of a UUID filter's In or NotIn under
// go.orm_uuid_in = "array", whose ids bind as one uuid[] parameter: as In,
// an empty or nil list adds no condition.
const filterUUIDArray = "uuidArray"

// uuidArrayIn rewrites a UUID filter's In and NotIn on the column
// qualified to bind their ids as one uuid[] parameter.
func uuidArrayIn(conditions []FilterCondition, qualified string) {
	for i, c := range conditions {
		if c.Op != sqlutil.FilterIn {
			continue
		}
		in := qualified + " = ANY($%d::uuid[])"
		if c.Member == "NotIn" {
			in = "(" + in + ") IS NOT TRUE"
		}
		conditions[i].Op, conditions[i].SQL, conditions[i].Loop = filterUUIDArray, in, ""
		conditions[i].Value = "uuidArrayText(" + c.Field + "." + c.Member + ")"
	}
}

// goFilterKind is the Go ORM's filter of a column of kind: kind, but for a
// Generic.JSON column (sqlutil.FilterJSON), whose StringFilter predates D79
// and stays the Go API: its Eq and In bind JSON text, which pgx sends as
// such, so they compare JSONB values as the TypeScript filter's eq and in
// do, and its ILike, which Postgres has no operator for on JSONB, fails.
//
// A wall date-time's (sqlutil.FilterLocalDateTime) is a date's: DateFilter,
// whose values are the column's text, which Postgres reads as its type.
func goFilterKind(kind sqlutil.FilterKind) sqlutil.FilterKind {
	switch kind {
	case sqlutil.FilterJSON:
		return sqlutil.FilterString
	case sqlutil.FilterLocalDateTime:
		return sqlutil.FilterDate
	case sqlutil.FilterLocalDateTimeList:
		return sqlutil.FilterDateList
	}
	return kind
}

// The layouts a calendar value's text is written in: a date's, and a wall
// date-time's canonical form, its seconds always and a fraction only when
// it is not zero (Temporal.LocalDateTime).
const (
	dateLayout          = "2006-01-02"
	localDateTimeLayout = "2006-01-02T15:04:05.999999999"
)

// ScansCalendar reports whether a Postgres read scans the field through a
// CalendarScanType, which it then copies as text: a column of one date or
// wall date-time, a table's key among them.
func (f Field) ScansCalendar() bool {
	return f.IsDateLike && !f.IsArray && !f.IsJSONField && !f.IsTypedEncrypted && !f.IsAuditField
}

// CalendarScanType is the pgtype value a calendar column (IsDateLike)
// scans into, which pgx reads no text from: pgtype.Date for a DATE and
// pgtype.Timestamp for a TIMESTAMP, each a time.Time and whether it is
// set.
func (f Field) CalendarScanType() string {
	if f.IsLocalDateTimeLike {
		return "pgtype.Timestamp"
	}
	return "pgtype.Date"
}

// CalendarLayout is the Go layout that writes a calendar column's scanned
// time as the field's text, quoted.
func (f Field) CalendarLayout() string {
	if f.IsLocalDateTimeLike {
		return strconv.Quote(localDateTimeLayout)
	}
	return strconv.Quote(dateLayout)
}

// filterConditions are the conditions of a filter of kind on the member
// field, over its column's conditions sql. asString converts named ~string
// enum values (Workflow state filters) to string when binding SQL args.
func filterConditions(field string, kind sqlutil.FilterKind, sql sqlutil.FilterConditions, asString bool) []FilterCondition {
	uuid := kind == sqlutil.FilterUUID
	uuidList := kind == sqlutil.FilterUUIDList
	min, max := "Min", "Max"
	if kind == sqlutil.FilterDateTime || kind == sqlutil.FilterDate {
		min, max = "Start", "End"
	}
	listValue := func(member string) string {
		expr := field + "." + member
		if uuidList {
			return "uuidListArgs(" + expr + ")"
		}
		return expr
	}
	var out []FilterCondition
	for _, op := range sqlutil.FilterOps(kind) {
		c := FilterCondition{Op: op, Field: field}
		switch op {
		case sqlutil.FilterEq:
			if kind.IsList() {
				c.Member, c.SQL, c.Value = "Eq", sql.ListEq, listValue("Eq")
			} else {
				c.Member, c.SQL, c.Value = "Eq", sql.Eq, "*"+field+".Eq"
				if uuid {
					c.Value = field + ".Eq.ToUUID()"
				} else if asString {
					c.Value = "string(*" + field + ".Eq)"
				}
			}
		case sqlutil.FilterContains:
			c.Member, c.SQL, c.Value = "Contains", sql.Contains, listValue("Contains")
		case sqlutil.FilterOverlaps:
			c.Member, c.SQL, c.Value = "Overlaps", sql.Overlaps, listValue("Overlaps")
		case sqlutil.FilterNe:
			c.Member, c.SQL, c.Value = "Ne", sql.Ne, "*"+field+".Ne"
			if uuid {
				c.Value = field + ".Ne.ToUUID()"
			} else if asString {
				c.Value = "string(*" + field + ".Ne)"
			}
		case sqlutil.FilterGt:
			c.Member, c.SQL, c.Value = "Gt", sql.Gt, "*"+field+".Gt"
		case sqlutil.FilterGte:
			c.Member, c.SQL, c.Value = "Gte", sql.Gte, "*"+field+".Gte"
		case sqlutil.FilterLt:
			c.Member, c.SQL, c.Value = "Lt", sql.Lt, "*"+field+".Lt"
		case sqlutil.FilterLte:
			c.Member, c.SQL, c.Value = "Lte", sql.Lte, "*"+field+".Lte"
		case sqlutil.FilterILike:
			c.Member, c.SQL, c.Value = "ILike", sql.ILike, `"%"+*`+field+`.ILike+"%"`
		case sqlutil.FilterIn:
			c.Member, c.SQL, c.Loop, c.Value = "In", sql.In, "value", "value"
			if uuid {
				c.Loop, c.Value = "id", "id.ToUUID()"
			} else if asString {
				c.Value = "string(value)"
			}
		case sqlutil.FilterNotIn:
			// The template's list form, over NotIn.
			c.Op, c.Member, c.SQL, c.Loop, c.Value = sqlutil.FilterIn, "NotIn", sql.NotIn, "value", "value"
			if uuid {
				c.Loop, c.Value = "id", "id.ToUUID()"
			} else if asString {
				c.Value = "string(value)"
			}
		case sqlutil.FilterBetween:
			c.Member, c.SQL, c.SQL2, c.Min, c.Max = "Between", sql.Gte, sql.Lte, min, max
		case sqlutil.FilterIsNull:
			c.Member, c.SQL, c.SQL2 = "IsNull", sql.IsNull, sql.IsNotNull
		}
		out = append(out, c)
	}
	return out
}

// ArrayDepth is 0 for T, 1 for T[] and 2 for T[][], as ir.TypeRef reports it.
func (f Field) ArrayDepth() int {
	return ir.TypeRef{IsArray: f.IsArray, IsArrayOfArrays: f.IsArrayOfArrays}.ArrayDepth()
}

// JSONListDepth is 1 for a JSONB column that holds a list (T[]) and 2 for
// one that holds a list of lists (T[][]), and 0 for any other column. A
// list of every element type counts, Generic.JSON included: a list element
// is never null (D12, amended). A union list is left out; its decoder reads
// each element through the union's wrapper, which refuses a null element
// itself.
func (f Field) JSONListDepth() int {
	if !f.IsJSONField || f.IsMap || f.IsUnion {
		return 0
	}
	return f.ArrayDepth()
}

// NativeList reports whether the field is a list stored in a native
// Postgres array column: a T[] without @jsonField. A T[][] is always a JSONB
// column. A history row is to_jsonb(row), where the column is a JSON list
// whose NULL element is null; the history decoder refuses one.
func (f Field) NativeList() bool {
	return f.IsArray && !f.IsJSONField && !f.IsTypedEncrypted
}

// NativeGenericJSONList reports whether the field is a Generic.JSON list
// stored in a native JSONB[] column.
func (f Field) NativeGenericJSONList() bool {
	return f.IsGenericJSONList && f.NativeList() && !f.KeepsNullJSONElements
}

// ScansElementPointers reports whether the repository scans the field's
// native array into a list of pointers ([]*T) and copies it into the
// entity's []T, refusing a nil element: every native list but a
// Generic.JSON one and a POINT[] one. A list element is never null (D12,
// amended). pgx reads a SQL NULL element into a pointer as nil. Scanned into
// T itself, a NULL element of a type whose Scan method takes a nil source (a
// UUID, a timestamp, a string scalar such as Identity.Name) reads as T's zero
// value with no error, and one of a string, an enum or a number fails with
// pgx's own message. A Generic.JSON element's Go type holds a null itself, so
// the repository checks that scanned list instead (NativeGenericJSONList). A
// POINT[] is scanned into []pgtype.Point, whose NULL element is invalid
// (GeoPointListCopy). An INTERVAL[] is scanned into []*time.Duration
// (ListElementScanType).
func (f Field) ScansElementPointers() bool {
	return f.NativeList() && !f.IsGenericJSONList && !f.IsGeoPointList && !f.IsVectorList
}

// ListElementScanType is the Go type of the element pointers a native list
// is scanned through (ScansElementPointers): time.Duration for an INTERVAL[],
// which pgx reads as microseconds, a day 24 hours and a month 30 days, and
// the element's own Go type for any other.
func (f Field) ListElementScanType() string {
	if f.IsIntervalList {
		return "time.Duration"
	}
	return f.GoType
}

// ListCopyCall is the call that sets dst, a pointer to the field's list,
// from values, the element pointers scanned from its native array
// (ListElementScanType). It returns an error that names the first NULL
// element.
func (f Field) ListCopyCall(values, dst string) string {
	if f.IsIntervalList {
		return fmt.Sprintf("copyIntervalElements(%q, %s, %s)", f.Name, values, dst)
	}
	return fmt.Sprintf("copyListElements(%q, %s, %s)", f.Name, values, dst)
}

// GeoPointListSymbol is the Go type of a POINT[] list's element without its
// package, GeoLocation for types.GeoLocation. It names the helpers utils.go
// converts a list of that type with (ORMOutput.GeoPointListTypes).
func (f Field) GeoPointListSymbol() string {
	return strings.TrimPrefix(f.GoType, "types.")
}

// GeoPointListValue is the call that converts value, a Go expression of the
// POINT[] list's type, to the []pgtype.Point pgx writes: x is the longitude
// and y the latitude. A nil list stays nil, which pgx writes as NULL.
func (f Field) GeoPointListValue(value string) string {
	symbol := f.GeoPointListSymbol()
	return fmt.Sprintf("%s%sPoints(%s)", strings.ToLower(symbol[:1]), symbol[1:], value)
}

// GeoPointListCopy is the call that sets dst, a pointer to the field's list,
// from points, the []pgtype.Point scanned from its POINT[] column. It
// returns an error that names the first NULL element.
func (f Field) GeoPointListCopy(points, dst string) string {
	return fmt.Sprintf("copy%sPoints(%q, %s, %s)", f.GeoPointListSymbol(), f.Name, points, dst)
}

// GeoPointListDecodeCall is the call that decodes the field's POINT[] column
// from a history row, src, into dst. to_jsonb writes the column as a JSON
// list of "(x,y)" texts; the decoder refuses a null element.
func (f Field) GeoPointListDecodeCall(src, dst string) string {
	return fmt.Sprintf("unmarshal%sPoints(%s, %s, %q)", f.GeoPointListSymbol(), src, dst, f.Name)
}

// GenericJSONNullCheck is the call that returns an error naming the first
// null element of the Generic.JSON list value, a Go expression of the
// field's list type.
func (f Field) GenericJSONNullCheck(value string) string {
	if f.IsArrayOfArrays {
		return fmt.Sprintf("refuseNullGenericJSONGridElements(%q, %s)", f.Name, value)
	}
	return fmt.Sprintf("refuseNullGenericJSONElements(%q, %s)", f.Name, value)
}

// GenericJSONListFields returns the repository's Generic.JSON list fields,
// which CreateOne, CreateMany, UpdateOne and UpdateMany check for a null
// element before they write.
func (r Repository) GenericJSONListFields() []Field {
	var fields []Field
	for _, field := range r.Fields {
		if field.IsGenericJSONList && !field.KeepsNullJSONElements {
			fields = append(fields, field)
		}
	}
	return fields
}

// RichTextFields returns the repository's document fields (#1348), which
// every create and update checks before it writes.
func (r Repository) RichTextFields() []Field {
	var fields []Field
	for _, field := range r.Fields {
		if field.IsRichText {
			fields = append(fields, field)
		}
	}
	return fields
}

// HasRichText reports whether a table holds a document (#1348).
func (o *ORMOutput) HasRichText() bool {
	return slices.ContainsFunc(o.Repositories, func(r Repository) bool { return len(r.RichTextFields()) > 0 })
}

// RichTextVar is the types package's variable that checks a document field.
func (r Repository) RichTextVar(field Field) string {
	return "types." + codegen.GoRichTextVar(r.TypeName, field.Name)
}

// UpdatableIDListFields returns the repository's mutable ID-list fields that
// appear on <Type>Update and support concurrent-safe Add/Remove list ops (#814).
func (r Repository) UpdatableIDListFields() []Field {
	var fields []Field
	for _, field := range r.Fields {
		if field.IsIDList && !field.IsPrimaryKey && !field.IsAuditField && !field.IsInternalMetadata && !field.IsOwned {
			fields = append(fields, field)
		}
	}
	return fields
}

// HasUpdatableIDLists reports whether the repository has any mutable ID-list
// fields (#814).
func (r Repository) HasUpdatableIDLists() bool {
	return len(r.UpdatableIDListFields()) > 0
}

// HasPlainUpdatableIDLists reports whether any non-released, non-behavior
// repository has a mutable ID-list field (#814).
func (o *ORMOutput) HasPlainUpdatableIDLists() bool {
	for _, repo := range o.Repositories {
		if !repo.Released && !repo.HasBehaviors && repo.HasUpdatableIDLists() {
			return true
		}
	}
	return false
}

// CheckRule is a @check of a table, as database.go lists it.
type CheckRule struct {
	Type string
	sqlutil.CheckModel
}

// checkRules lists the @check declarations of tables, in the tables' order.
func checkRules(tables []sqlutil.TableModel) []CheckRule {
	var rules []CheckRule
	for _, table := range tables {
		for _, check := range table.Checks {
			rules = append(rules, CheckRule{Type: table.Type, CheckModel: check})
		}
	}
	return rules
}

// HasBehaviorCoreIDLists reports whether any non-released, behavior-composed
// repository has a mutable ID-list own column in the behaviors' layout (#814).
func (o *ORMOutput) HasBehaviorCoreIDLists() bool {
	for _, repo := range o.Repositories {
		if !repo.Released && repo.HasBehaviors && repo.HasCoreIDLists() {
			return true
		}
	}
	return false
}

// HasUpdatableIDLists reports whether any non-released repository uses list-op
// deduplication helpers (#814).
func (o *ORMOutput) HasUpdatableIDLists() bool {
	return o.HasPlainUpdatableIDLists() || o.HasBehaviorCoreIDLists()
}

// JSONDecodeCall is the call that decodes the field's JSONB column payload,
// src, into dst. A list column's decoder refuses a null element, as the
// generated types' UnmarshalJSON does for a list field (D12, amended); a
// single Generic.JSON column's keeps the JSON null token as a value.
func (f Field) JSONDecodeCall(src, dst string) string {
	switch {
	case f.PreservesExplicitJSONNull:
		return "unmarshalGenericJSONFieldValue(" + src + ", " + dst + ")"
	case f.JSONListDepth() > 0 && !f.KeepsNullJSONElements:
		return fmt.Sprintf("unmarshalJSONListFieldValue(%s, %s, %q, %d)", src, dst, f.Name, f.JSONListDepth())
	default:
		return "unmarshalJSONFieldValue(" + src + ", " + dst + ")"
	}
}

// JSONContainer reports whether the field is a list, a map or a scalar that is
// one (Generic.StringMap), whose JSON column holds that kind of JSON value
// alone.
func (f Field) JSONContainer() bool {
	return f.IsJSONField && f.JSONKind != "" && (f.IsArray || f.IsMap || f.IsScalarType)
}

// JSONDefault is the declared default, as JSON, of a required list or map in a
// JSON column, which a create stores for a nil one; "" without one, and for an
// empty one, which is what a nil one is stored as anyway.
func (f Field) JSONDefault() string {
	if !f.JSONContainer() || !f.IsRequired || !f.HasDefault {
		return ""
	}
	// Verification refuses a default that is no JSON of the kind.
	text, err := sqlutil.JSONKindDefault(f.DeclaredDefault, f.JSONKind, nil, nil)
	if err != nil || text == f.JSONKind.Empty() {
		return ""
	}
	return text
}

// HasJSONDefaults reports whether a list or a map of the table has a default
// that a create fills in (Field.JSONDefault).
func (r Repository) HasJSONDefaults() bool { return anyJSONDefault(r.Fields) }

func anyJSONDefault(fields []Field) bool {
	return slices.ContainsFunc(fields, func(f Field) bool { return f.JSONDefault() != "" })
}

// JSONEncodeCall is the call that encodes src, the field's value, for its
// JSON column. The JSON of a nil list or map is null, which the column does
// not hold, so one is stored as empty, as the API sends it. SetNull is how an
// update sets an optional one to null.
func (f Field) JSONEncodeCall(src string) string {
	switch {
	case f.IsArrayOfArrays:
		return "marshalArrayOfArraysFieldValue(" + src + ")"
	case f.JSONContainer():
		return fmt.Sprintf("marshalJSONContainerFieldValue(%s, %q)", src, f.JSONKind.Empty())
	}
	return "marshalJSONFieldValue(" + src + ")"
}

// ValueGoType is the Go type typegen emits for the field's value: GoType
// wrapped in its lists and map, without the pointer a nullable scalar adds.
// An optional non-union map's values are pointers (NullableMapValues).
func (f Field) ValueGoType() string {
	elem := f.GoType
	if f.NullableMapValues {
		elem = "*" + elem
	}
	value := codegen.WrapArray(elem, f.ArrayDepth(), func(elem string) string { return "[]" + elem })
	if f.IsMap {
		return "map[string]" + value
	}
	return value
}

// scansSQLNullString reports whether a read scans the field through a
// sql.NullString: an optional string column that is no JSON, no envelope
// and no list. One a behavior narrows to an enum of states (D104) scans
// through a pointer to the enum instead.
func (f Field) scansSQLNullString() bool {
	return !f.IsJSONField && !f.IsTypedEncrypted && !f.IsRequired && !f.IsPrimaryKey && !f.IsAuditField && !f.IsArray && f.GoType == "string" && !f.IsNullableBool
}

// GoPointer reports whether the field's Go representation in the types
// package is a pointer: an auto-generated field's, but for a string's or a
// number's (AutoGeneratedValue), or a nullable one's (DerefValue).
func (f Field) GoPointer() bool {
	return f.DerefValue || (f.IsAutoGenerated && !f.AutoGeneratedValue)
}

// KeyArg is the Go expression a FindPage keyset passes for value, a Go
// expression of the primary key's type, as the repository writes the
// column: a UUID through ToUUID and a time as a time.Time.
func (f Field) KeyArg(value string) string {
	switch {
	case f.IsUUIDScalar:
		return value + ".ToUUID()"
	case f.IsDateTimeScalar:
		return "time.Time(" + value + ")"
	default:
		return value
	}
}

// SortExample is the sort field a doc comment shows: the first after the
// primary key, or the primary key when there is none.
func (r Repository) SortExample() string {
	if len(r.SortFields) > 1 {
		return r.SortFields[1].Name
	}
	return r.SortFields[0].Name
}

// SortFieldList names the repository's sort fields by their schema names,
// as Parse<Type>Sort's error lists them: "id, createdAt and name".
func (r Repository) SortFieldList() string {
	names := make([]string, len(r.SortFields))
	for i, field := range r.SortFields {
		names[i] = field.Name
	}
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// PrimaryKeySortField is the repository's primary key field among its sort
// fields, which every key of a page holds.
func (r Repository) PrimaryKeySortField() Field {
	return r.SortFields[0]
}

// sortFields are the fields FindPage orders a table's rows by
// (Repository.SortFields): the primary key first, then each sortable
// field in schema order.
func sortFields(fields []Field) []Field {
	var sorted []Field
	for _, field := range fields {
		if field.IsPrimaryKey {
			sorted = append([]Field{field}, sorted...)
		} else if field.Sortable {
			sorted = append(sorted, field)
		}
	}
	return sorted
}

// Relationship represents a foreign key relationship.
type Relationship struct {
	FieldName                 string // schema field name (e.g. "order")
	DBColumnName              string // FK column (e.g. "order_id")
	QuotedDBColumn            string
	TargetType                string // target type name (e.g. "Order")
	TargetTable               string // target table name (e.g. "order")
	QuotedTargetTable         string
	IsRequired                bool
	IsArray                   bool // true for hasMany and manyToMany relationships
	IsManyToMany              bool // true for @manyToMany join-table relationships
	TargetPrimaryKeyIsPointer bool
	// FilterKind is the foreign key filter kind from the target table's key
	// column (sqlutil.FilterKind, #679). Defaults to sqlutil.FilterUUID.
	FilterKind sqlutil.FilterKind

	// NestedByPointer makes a to-one relationship's Nested field selection
	// a pointer: the target's field selection holds this type's, directly
	// (a self-relation) or through a cycle of to-one relationships, so a
	// value would give the selection struct no finite size.
	NestedByPointer bool

	// Back is how a hasMany relationship's rows point at this table's
	// (attachHasManyBacks), nil when the target has no to-one relation
	// back, which a read selecting the relationship refuses.
	Back *HasManyBack

	// Join is how a @manyToMany relationship loads its target rows through
	// its join table (attachHasManyBacks), nil for non-manyToMany relations
	// or self-joins whose join-table columns collide.
	Join *ManyToManyJoin

	// SQL is the foreign key column's parts of the table's statements
	// (D79), for a to-one relationship.
	SQL sqlutil.ColumnStatements

	// UUIDArrayIn binds the foreign key filter's In and NotIn as one uuid[]
	// parameter (go.orm_uuid_in = "array").
	UUIDArrayIn bool
}

// InboundReference is a to-one relationship on another table that points at
// this one. It backs the generated existence filter: "rows that some other
// table does (or does not) reference". Without it a caller has to fetch a page
// of rows and drop the referenced ones in application code, which cannot page
// past rows it always drops.
type InboundReference struct {
	// FilterField is the generated filter field name, e.g.
	// "ReferencedByProposalSourceRef".
	FilterField string

	// SourceTypeName is the referencing type, for documentation.
	SourceTypeName string

	// FieldName is the referencing type's relation field.
	FieldName string

	QuotedSourceTable  string
	QuotedSourceColumn string

	// SourceHasSoftDelete gates the IncludeDeleted knob on the probe.
	SourceHasSoftDelete bool

	// Probe is the filter's subquery (sqlutil.ReferenceProbeOf).
	Probe sqlutil.ReferenceProbe
}

// ColumnMember is either a Field or a to-one Relationship in schema order.
// The interleaved order matches the DDL column order, which the generated
// scan code depends on.
type ColumnMember struct {
	IsRelationship bool
	Field          *Field
	Relationship   *Relationship
}

// Options configures ORM generation.
type Options struct {
	// SchemaName is the service name (e.g. "web-db").
	SchemaName string

	// ModulePath is the Go module path for the generated ORM module.
	ModulePath string

	// TypesModule is the Go module path of the generated types module the
	// ORM compiles against.
	TypesModule string

	// Naming supplies the scalar and schema-ir module paths go.mod requires.
	// Empty fields fall back to naming.Default().
	Naming naming.Naming

	// Dependencies maps declared service dependencies to loaded schemas. ORM
	// generation uses it to identify imported closed unions in JSONB fields.
	Dependencies map[string]*ir.Schema

	// ModuleClosure lists the Go types modules the types module imports,
	// directly or through one another (the dispatch layer walks the
	// dependency schemas for it). go.mod requires and replaces each: Go
	// takes neither from the types module's go.mod.
	ModuleClosure []string

	// SQLite is whether the DB service lists the sqlite dialect: the ORM
	// then writes queues_sqlite.go, each queue's claims on SQLite over
	// database/sql (D53, amended).
	SQLite bool

	// Actor is the DB service's system actor and whether an update needs
	// an acting user (D87). A zero Actor acts as
	// registry.DefaultSystemActorID.
	Actor sqlutil.Actor

	// Registry declares the behaviors the schema's tables compose on their
	// fields (D103): their operations, owned fields and layout. It is
	// required when a table's fields are behaviors.
	Registry *registry.Registry

	// Clock stamps the generated output.
	Clock codegen.Clock

	// ConformanceTrace arms the repositories' runtime conformance seams (#928).
	ConformanceTrace bool
}

// StateMachineFieldInfo describes one @stateMachine field on a repository for
// conformance tracing (#928).
type StateMachineFieldInfo struct {
	Field    string
	GoField  string
	Nullable bool
}

// HasConformanceHooks reports whether this repository emits runtime conformance
// hooks and therefore imports the http runtime's conformance package (#928).
func (r Repository) HasConformanceHooks() bool {
	return r.ConformanceTrace && !r.Released && (r.TenantScoped || r.HasAudience || len(r.Fences) > 0 || len(r.StateMachineFields) > 0)
}

// Generate generates the Go ORM from a v2 IR schema. Returns nil when the
// schema declares no database tables and no queues.
func Generate(schema *ir.Schema, opts Options) (*ORMOutput, error) {
	if opts.Clock == nil {
		opts.Clock = codegen.DefaultClock()
	}
	opts.Naming = opts.Naming.OrDefault()

	tableTypes := tableTypeDefs(schema)
	if len(tableTypes) == 0 && len(schema.Queues()) == 0 && len(schema.Queries()) == 0 {
		return nil, nil
	}

	scalarMap := buildScalarLookup(schema)
	shapes := codegen.GoOptionalShapes{
		KeepZero:                 opts.Naming.Go.KeepsOptionalZero(),
		KeepNullJSONListElements: opts.Naming.Go.KeepsNullJSONListElements(),
	}
	unionNames := sqlutil.UnionNames(schema, opts.Dependencies)
	enumNames := sqlutil.EnumNames(schema, opts.Dependencies)
	uuidGoType, err := resolveUUIDGoType(schema, tableTypes, scalarMap)
	if err != nil {
		return nil, err
	}
	// The tables as sqlutil models them, and their statements, which the
	// TypeScript repositories run too (D79).
	tables, err := sqlutil.TablesOf(schema, opts.Dependencies)
	if err != nil {
		return nil, err
	}

	repositories := make([]Repository, 0, len(tableTypes))
	for i, typeDef := range tableTypes {
		if typeDef.BehaviorTable != nil || typeDef.RowTable != nil || typeDef.SearchIndex {
			// A behavior's sub-table, and a @references or an @attachments
			// table's (D154), has no repository: only its behavior's
			// operations write it, through the core (D103).
			continue
		}
		repo, err := extractRepository(typeDef, schema, scalarMap, unionNames, enumNames, uuidGoType, shapes)
		if err != nil {
			return nil, fmt.Errorf("failed to extract table from type %s: %w", typeDef.Name, err)
		}
		if err := attachTable(&repo, &tables[i]); err != nil {
			return nil, err
		}
		if typeDef.Mergeable {
			if repo.Merge, err = sqlutil.MergePlanOf(schema, tables, typeDef.Name); err != nil {
				return nil, err
			}
		}
		// go.orm_relation_filter_suffix names the member of each to-one
		// relation the filter reaches through (D163).
		for j := range repo.PathRelations {
			repo.PathRelations[j].GoField += opts.Naming.Go.ORMRelationFilterSuffix
		}
		repo.OwnSelection = opts.Naming.Go.ReadsOwnByDefault()
		repo.FindWithTotal = opts.Naming.Go.CountsOnlyWithTotal()
		if opts.Naming.Go.OmitsUpserts() {
			repo.NoUpsert, repo.OmitUpserts = true, true
		}
		repo.OmitFindPage = opts.Naming.Go.OmitsFindPage()
		repo.ConformanceTrace = opts.ConformanceTrace
		repo.HasAudience = typeDef.Audience != nil
		if opts.ConformanceTrace && len(typeDef.StateMachines) > 0 {
			for _, sm := range typeDef.StateMachines {
				if sm == nil || sm.Field == "" {
					continue
				}
				nullable := false
				for _, f := range repo.Fields {
					if f.Name == sm.Field {
						nullable = !f.IsRequired
						break
					}
				}
				repo.StateMachineFields = append(repo.StateMachineFields, StateMachineFieldInfo{
					Field:    sm.Field,
					GoField:  codegen.ToPascalCase(sm.Field),
					Nullable: nullable,
				})
			}
		}
		var searchQueue string
		if typeDef.Searchable != nil && typeDef.Searchable.Queue != "" {
			searchQueue = typeDef.Searchable.Queue
		} else if schema.SearchesEnvironment() && typeDef == schema.AccessGrantsTable() {
			if searchables := schema.SearchableTables(); len(searchables) > 0 && searchables[0].Searchable != nil {
				searchQueue = searchables[0].Searchable.Queue
			}
		}
		if searchQueue != "" && schema.Types[searchQueue] != nil && schema.Types[searchQueue].Queue != nil {
			repo.SearchQueue = searchQueue
		}
		repositories = append(repositories, repo)
	}

	attachManyRelations(repositories, tables, opts.Naming.Go.ORMRelationFilterSuffix)
	attachSeats(schema, repositories)
	attachHasManyBacks(repositories)
	attachInboundReferences(repositories)
	if err := attachAudiences(repositories); err != nil {
		return nil, err
	}
	markNestedCycles(repositories)
	rules, err := attachRules(schema, repositories, opts.Registry, tables)
	if err != nil {
		return nil, err
	}

	graphs, err := versionGraphs(schema, repositories, opts.Actor.ImportPermission)
	if err != nil {
		return nil, err
	}
	queues, err := queuesOf(schema, scalarMap, unionNames, enumNames, opts.SQLite, shapes)
	if err != nil {
		return nil, err
	}
	if err := attachDeadlines(repositories, queues); err != nil {
		return nil, err
	}
	if err := attachChanges(repositories, queues); err != nil {
		return nil, err
	}
	queries, err := queriesOf(schema, scalarMap, unionNames, opts.Dependencies, shapes)
	if err != nil {
		return nil, err
	}
	// A queue's field reads and writes its column as a table's does, with
	// the same helpers.
	queueRepositories := make([]Repository, len(queues))
	for i, q := range queues {
		queueRepositories[i] = Repository{Fields: q.Fields}
	}
	// So does a projection's column, which it reads (D90).
	projections, err := projectionRepositories(schema, opts.Dependencies, scalarMap, unionNames, shapes)
	if err != nil {
		return nil, err
	}
	for _, p := range projections {
		queueRepositories = append(queueRepositories, Repository{Fields: p.Fields})
	}
	hasUUIDArrayIn := false
	if opts.Naming.Go.BindsUUIDSetsAsArray() {
		mark := func(fields []Field) {
			for i := range fields {
				if fields[i].FilterKind == sqlutil.FilterUUID {
					fields[i].UUIDArrayIn, hasUUIDArrayIn = true, true
				}
			}
		}
		for i := range repositories {
			mark(repositories[i].Fields)
			for j := range repositories[i].Relationships {
				rel := &repositories[i].Relationships[j]
				if !rel.IsArray && (rel.FilterKind == "" || rel.FilterKind == sqlutil.FilterUUID) {
					rel.UUIDArrayIn, hasUUIDArrayIn = true, true
				}
			}
		}
		for i := range projections {
			mark(projections[i].Fields)
		}
	}
	access, err := accessOf(schema, tables, repositories, projections)
	if err != nil {
		return nil, err
	}
	auditChains := auditChainsOf(schema, tables, repositories)
	rowFeatures, err := rowFeaturesOf(schema, tables, repositories)
	if err != nil {
		return nil, err
	}
	shared, err := sharedesc.JSON(schema)
	if err != nil {
		return nil, err
	}
	sharing, err := sharingOf(schema, repositories, access)
	if err != nil {
		return nil, err
	}
	crossTables, err := crossTablesOf(schema, tables, opts.SQLite)
	if err != nil {
		return nil, err
	}
	notifier, err := notificationsOf(schema, tables, repositories, opts.SQLite)
	if err != nil {
		return nil, err
	}

	hasSoftDeletes := false
	hasVersionedRepositories := false
	hasVersionFences := false
	hasOptimisticTables := false
	hasHistoryActor := false
	hasGenericJSON := false
	hasJSONContainers := false
	hasArraysOfArrays := false
	hasJSONListFields := false
	hasGenericJSONLists := false
	hasElementPointerLists := false
	hasIntervalLists := false
	hasIntervalHistory := false
	hasVectors, hasNearest, hasVectorLists, hasVectorHistory, hasDecimalHistory, hasDecimalFilters, hasUUIDListFilters := false, false, false, false, false, false, false
	hasSearch := false
	hasEncryptedFields := false
	hasTypedEncryptedFields := false
	hasBlindIndexFields := false
	for _, p := range projections {
		// A view searches its source's search column (D99).
		if p.SearchProbe != "" {
			hasSearch = true
		}
	}
	hasFences := false
	for _, repo := range repositories {
		if repo.HasSearch {
			hasSearch = true
		}
		if len(repo.Fences) > 0 {
			hasFences = true
		}
		if len(repo.EncryptedFields) > 0 {
			hasEncryptedFields = true
		}
		if repo.HasTypedEncryptedFields {
			hasTypedEncryptedFields = true
		}
		if repo.HasBlindIndexFields {
			hasBlindIndexFields = true
		}
		for _, field := range repo.Fields {
			if field.FilterKind == sqlutil.FilterUUIDList {
				hasUUIDListFilters = true
			}
		}
	}
	geoPointListGoTypes := make(map[string]string)
	for _, repo := range append(slices.Clone(repositories), queueRepositories...) {
		if repo.HasSoftDelete {
			hasSoftDeletes = true
		}
		if repo.Versioned {
			hasVersionedRepositories = true
		}
		if repo.HasVersion {
			hasVersionFences = true
		}
		if repo.HasVersion && !repo.Versioned {
			hasOptimisticTables = true
		}
		if repo.HistoryActorCol != "" {
			hasHistoryActor = true
		}
		for _, field := range repo.Fields {
			if field.PreservesExplicitJSONNull {
				hasGenericJSON = true
			}
			if field.JSONContainer() && !field.IsArrayOfArrays {
				hasJSONContainers = true
			}
			if field.IsArrayOfArrays && !field.IsTypedEncrypted {
				hasArraysOfArrays = true
			}
			if (field.JSONListDepth() > 0 || (field.NativeList() && !field.IsGeoPointList && !field.IsIntervalList && repo.Versioned)) && !field.KeepsNullJSONElements {
				hasJSONListFields = true
			}
			if field.ScansElementPointers() && !field.IsIntervalList {
				hasElementPointerLists = true
			}
			if field.IsIntervalList {
				hasIntervalLists = true
			}
			if (field.IsInterval || field.IsIntervalList) && repo.Versioned {
				hasIntervalHistory = true
			}
			if field.IsGenericJSONList && !field.KeepsNullJSONElements {
				hasGenericJSONLists = true
			}
			if field.IsGeoPointList {
				geoPointListGoTypes[field.GeoPointListSymbol()] = field.GoType
			}
			if field.IsDecimal && !field.IsArray {
				hasDecimalFilters = true
			}
			if field.IsVector || field.IsVectorList {
				hasVectors = true
			}
			if field.IsVectorList {
				hasVectorLists = true
			}
			if (field.IsVector || field.IsVectorList) && repo.Versioned {
				hasVectorHistory = true
			}
			if field.IsDecimal && repo.Versioned {
				hasDecimalHistory = true
			}
		}
		if len(repo.VectorFields) > 0 {
			hasNearest = true
			hasVectors = true
		}
	}
	for _, p := range projections {
		for _, field := range p.Fields {
			if field.FilterKind == sqlutil.FilterDecimal {
				hasDecimalFilters = true
			}
			if field.FilterKind == sqlutil.FilterUUIDList {
				hasUUIDListFilters = true
			}
			if field.IsVector || field.IsVectorList {
				hasVectors = true
			}
			if field.IsVectorList {
				hasVectorLists = true
			}
		}
	}
	geoPointListTypes := make([]GeoPointListType, 0, len(geoPointListGoTypes))
	for symbol, goType := range geoPointListGoTypes {
		geoPointListTypes = append(geoPointListTypes, GeoPointListType{GoType: goType, Symbol: symbol})
	}
	sort.Slice(geoPointListTypes, func(i, j int) bool { return geoPointListTypes[i].Symbol < geoPointListTypes[j].Symbol })

	wakeDatabase := opts.SchemaName
	if wakeDatabase == "" && schema != nil {
		wakeDatabase = schema.Name
	}
	output := &ORMOutput{
		SchemaName:               opts.SchemaName,
		WakeDatabase:             wakeDatabase,
		ModulePath:               opts.ModulePath,
		TypesModule:              opts.TypesModule,
		ModuleDependencyReplaces: dependencyTypeModuleReplaces(opts.Naming, opts.Dependencies, opts.ModuleClosure),
		IndirectModules:          goutil.UniqueModules([]string{opts.TypesModule}, opts.ModuleClosure),
		Naming:                   opts.Naming,
		Repositories:             repositories,
		Checks:                   checkRules(tables),
		HasSoftDeletes:           hasSoftDeletes,
		HasVersionedRepositories: hasVersionedRepositories,
		HasVersionFences:         hasVersionFences,
		HasOptimisticTables:      hasOptimisticTables,
		HasFences:                hasFences,
		FenceAssignmentInfix:     sqlutil.AssignmentInfix,
		HasHistoryActor:          hasHistoryActor,
		HasGenericJSON:           hasGenericJSON,
		HasJSONContainers:        hasJSONContainers,
		HasArraysOfArrays:        hasArraysOfArrays,
		HasJSONListFields:        hasJSONListFields,
		HasGenericJSONLists:      hasGenericJSONLists,
		HasElementPointerLists:   hasElementPointerLists,
		GeoPointListTypes:        geoPointListTypes,
		HasIntervalLists:         hasIntervalLists,
		HasIntervalHistory:       hasIntervalHistory,
		Timestamp:                opts.Clock.RFC3339(),
		UUIDGoType:               uuidGoType,
		UserIDGoType:             resolveUserIDGoType(tableTypes, scalarMap, uuidGoType),
		Actor:                    actorOf(opts.Actor),
		VersionGraphs:            graphs,
		Queues:                   queues,
		HasSearch:                hasSearch,
		HasVectors:               hasVectors,
		HasNearest:               hasNearest,
		HasVectorLists:           hasVectorLists,
		HasVectorHistory:         hasVectorHistory,
		HasDecimalHistory:        hasDecimalHistory,
		HasDecimalFilters:        hasDecimalFilters,
		HasUUIDListFilters:       hasUUIDListFilters,
		HasUUIDArrayIn:           hasUUIDArrayIn,
		OmitFindPage:             opts.Naming.Go.OmitsFindPage(),
		HasSeats:                 slices.ContainsFunc(repositories, func(repo Repository) bool { return repo.Seats != nil }),
		NearestMetrics:           sqlutil.NearestMetrics(),
		DefaultNearestK:          sqlutil.DefaultNearestK,
		HistoryActorCTE:          sqlutil.HistoryActorCTE(opts.Naming.HistoryActorSetting),
		ClearHistoryActor:        sqlutil.ClearHistoryActor(opts.Naming.HistoryActorSetting),
		HasEncryptedFields:       hasEncryptedFields,
		HasTypedEncryptedFields:  hasTypedEncryptedFields,
		HasBlindIndexFields:      hasBlindIndexFields,
		HasMergeable:             slices.ContainsFunc(repositories, func(repo Repository) bool { return repo.Merge != nil }),
		DefaultLimit:             sqlutil.DefaultLimit,
		Clauses:                  sqlutil.PostgresClauses(),
		TxStatements:             txStatements(),
		NearestSettings:          sqlutil.NearestSettingsOf(),
		NearestSettingsStatement: sqlutil.NearestSettings,
		Projections:              projections,
		Queries:                  queries,
		Rules:                    rules,
		Access:                   access,
		RowFeatures:              rowFeatures,
		Share:                    shared,
		Sharing:                  sharing,
		CrossTables:              crossTables,
		Notifications:            notifier,
		SQLite:                   opts.SQLite,
		FindWithTotal:            opts.Naming.Go.CountsOnlyWithTotal(),
		HasTenancy:               schema.HasTenancy(),
		ConformanceTrace:         opts.ConformanceTrace,
		AuditChains:              auditChains,
	}
	if opts.SQLite {
		// Each table's repository on SQLite (D116), whose relations name
		// their targets' keys by the members of their rows, and read
		// whether a target row holds a key.
		targets := make(map[string]sqliteTarget, len(output.Repositories))
		for _, repo := range output.Repositories {
			targets[repo.TypeName] = sqliteTarget{member: repo.PrimaryKeyField, table: repo.TableName, quoted: repo.QuotedTableName, key: repo.QuotedPrimaryKey, tenantScoped: repo.TenantScoped, model: repo.Table}
		}
		for i := range output.Repositories {
			repo := &output.Repositories[i]
			repo.sqliteTargets = targets
			if repo.SQLite, err = sqliteTableOf(schema, tables, repo); err != nil {
				return nil, err
			}
		}
	}
	// The inbound path and the dispatcher (D192), on SQLite too for a
	// database that lists sqlite (#618): orchestration_sqlite.go.
	if output.Orchestration, err = orchestrationOf(schema, tables, repositories, output); err != nil {
		return nil, err
	}
	if err := checkNotifierQueuesOnSQLite(output); err != nil {
		return nil, err
	}
	if opts.Naming.Go.WritesQueryPackage() {
		output.QueryPackage = len(queryPackageRefusals(output)) == 0
	}

	return output, nil
}

// queryPackageRefusals are the reasons a database keeps its filters in the
// ORM's package under go.orm_query_package = "on": the ORM's
// package must reach inside them. A filter of a
// database held by access carries the caller's access scope, and one with
// encrypted fields carries the keys: in the package query/ the ORM could set
// them only through exported fields that every caller could also set. The
// SQLite repositories declare a method on each filter, FindPage builds its
// terms from query.go's unexported page types, and the seat filters of a
// Seats table call the ORM's package's ParseUserID; none is split yet.
func queryPackageRefusals(output *ORMOutput) []string {
	var refused []string
	if output.HeldByAccess() {
		refused = append(refused, "its reads keep to an access scope")
	}
	if output.HasEncryptedFields {
		refused = append(refused, "it has encrypted fields")
	}
	if output.SQLite {
		refused = append(refused, "it lists the sqlite dialect")
	}
	if !output.OmitFindPage {
		refused = append(refused, `its go.orm_find_page is "on"`)
	}
	if output.HasSeats {
		refused = append(refused, "a table implements Seats")
	}
	return refused
}

// actorOf is actor with the system actor defaulted: the ID the generated
// Go APIs export as SystemUserID, named "system".
func actorOf(actor sqlutil.Actor) sqlutil.Actor {
	if actor.SystemID == "" {
		actor.SystemID = "00000000-0000-4000-8000-000000000000"
	}
	if actor.SystemName == "" {
		actor.SystemName = "system"
	}
	return actor
}

// dependencyTypeModuleReplaces returns a replace line per declared
// dependency's Go types module and per module of closure, sorted by module.
// The ORM module is built as the main module, and replace directives are not
// inherited from the types module it requires, so every module the types
// module imports, directly or not, must be replaced here too.
func dependencyTypeModuleReplaces(n naming.Naming, dependencies map[string]*ir.Schema, closure []string) []ModuleDependencyReplace {
	n = n.OrDefault()
	relPaths := make(map[string]string, len(dependencies)+len(closure))
	for name := range dependencies {
		relPaths[n.GoTypesModule(name)] = "../../types/go/" + name
	}
	for _, modulePath := range closure {
		relPaths[modulePath] = "../../types/go/" + path.Base(modulePath)
	}
	if len(relPaths) == 0 {
		return nil
	}
	modules := slices.Sorted(maps.Keys(relPaths))
	replaces := make([]ModuleDependencyReplace, 0, len(modules))
	for _, modulePath := range modules {
		replaces = append(replaces, ModuleDependencyReplace{Module: modulePath, RelPath: relPaths[modulePath]})
	}
	return replaces
}

// SetReplacePaths sets the go.mod replace directive paths for the scalar
// library and the schema IR relative to the output directory. An unset path
// emits no directive.
func SetReplacePaths(output *ORMOutput, paths naming.LocalPaths, outputDir string) error {
	var err error
	if output.ScalarLibReplacePath, err = naming.RelPath(outputDir, paths.ScalarGo); err != nil {
		return fmt.Errorf("scalar library replace path: %w", err)
	}
	if output.SchemaIRReplacePath, err = naming.RelPath(outputDir, paths.SchemaIR); err != nil {
		return fmt.Errorf("schema-ir replace path: %w", err)
	}
	if len(output.VersionGraphs) > 0 {
		if output.VersionGraphReplacePath, err = naming.RelPath(outputDir, paths.VersionGraphGo); err != nil {
			return fmt.Errorf("version-graph binding replace path: %w", err)
		}
	}
	if output.RequiresSchemaRuntime() || output.HasTenancy {
		if output.SchemaRuntimeReplacePath, err = naming.RelPath(outputDir, paths.SchemaRuntimeGo); err != nil {
			return fmt.Errorf("schema runtime replace path: %w", err)
		}
	}
	if output.HasTenancy || output.ConformanceTrace || output.HasAuditChains() {
		if output.HTTPRuntimeReplacePath, err = naming.RelPath(outputDir, paths.HTTPRuntimeGo); err != nil {
			return fmt.Errorf("http runtime replace path: %w", err)
		}
	}
	if output.Rules != nil {
		if output.RulesReplacePath, err = naming.RelPath(outputDir, paths.RulesGo); err != nil {
			return fmt.Errorf("rules module replace path: %w", err)
		}
	}
	return nil
}

// SetReleasePins keeps the pins (naming.Naming.ReleasePins) of the runtime
// modules the ORM reaches: the scalar library, the schema IR and, when the
// schema has a version graph, the version-graph binding, when it has an
// encrypted field, the schema runtime, and when a table's fields are
// behaviors, the rules module. go.mod requires each pinned module at its
// pin and replaces every version of it with that pin.
func SetReleasePins(output *ORMOutput, pins naming.Pins) {
	modules := []string{output.Naming.ScalarGoModule, output.Naming.SchemaIRGoModule}
	if len(output.VersionGraphs) > 0 {
		modules = append(modules, output.Naming.VersionGraphGoModule)
	}
	if output.RequiresSchemaRuntime() || output.HasTenancy {
		modules = append(modules, output.Naming.SchemaRuntimeGoModule)
	}
	if output.HasTenancy || output.ConformanceTrace || output.HasAuditChains() {
		modules = append(modules, output.Naming.HTTPRuntimeGoModule)
	}
	if output.Rules != nil {
		modules = append(modules, output.Naming.RulesGoModule)
	}
	output.Pins = pins.Of(modules...)
}

// scalarLookup carries per-scalar naming and trait info for field mapping.
type scalarLookup struct {
	symbol string
	traits codegen.ScalarTraits
	// sqlType is the scalar's sql type mapping, the column type sqlgen
	// stores a single value of it as (POINT for Geo.Location).
	sqlType string
}

func buildScalarLookup(schema *ir.Schema) map[string]scalarLookup {
	lookup := make(map[string]scalarLookup, len(schema.Scalars))
	for name, scalarDef := range schema.Scalars {
		tokens := codegen.BuildScalarTokens(name)
		symbol := strings.TrimSpace(tokens.Symbol)
		if symbol == "" {
			symbol = name
		}
		lookup[name] = scalarLookup{
			symbol:  symbol,
			traits:  codegen.BuildScalarTraits(scalarDef, tokens, ""),
			sqlType: scalarDef.TypeMappings["sql"],
		}
	}
	return lookup
}

// tableTypeDefs returns the schema's table-backed type definitions sorted by
// name: Role == DBTable, not a @jsonField payload, and not a base class
// (base-class fields arrive pre-flattened on the subclasses).
func tableTypeDefs(schema *ir.Schema) []*ir.TypeDef {
	baseTypes := codegen.BaseTypeNames(schema)

	var defs []*ir.TypeDef
	for _, typeDef := range schema.Types {
		if typeDef.Role != ir.RoleDBTable || typeDef.JsonField || baseTypes[typeDef.Name] {
			continue
		}
		if len(typeDef.Fields) == 0 {
			continue
		}
		defs = append(defs, typeDef)
	}

	sort.Slice(defs, func(i, j int) bool { return defs[i].Name < defs[j].Name })
	return defs
}

// resolveUUIDGoType picks the Go type used for PK/FK plumbing: the scalar
// type of the first declared primary key that is UUID-like, then any
// UUID-like scalar in the schema, by the name the types package declares
// for it. The ORM's UUID filter, id lookups and user context use that type
// in every schema, and the types package declares only the scalars the
// schema has, so a schema without a UUID-like scalar is an error.
func resolveUUIDGoType(schema *ir.Schema, tableTypes []*ir.TypeDef, scalars map[string]scalarLookup) (string, error) {
	for _, typeDef := range tableTypes {
		for _, field := range typeDef.Fields {
			if !field.Key {
				continue
			}
			if s, ok := scalars[field.TypeRef.Name]; ok && s.traits.IsUUIDLike {
				return "types." + s.symbol, nil
			}
		}
	}

	names := slices.Sorted(maps.Keys(scalars))
	for _, name := range names {
		if scalars[name].traits.IsUUIDLike {
			return "types." + scalars[name].symbol, nil
		}
	}

	return "", fmt.Errorf("ormgen: schema %s has tables but no UUID scalar: the ORM keys its id lookups, UUID filters and user context by one; give a table a key field of a UUID scalar such as Identity.UUID", schema.Name)
}

// resolveUserIDGoType picks the Go type for the ORM user context from the
// createdBy/updatedBy/deletedBy audit fields, falling back to the UUID
// plumbing type.
func resolveUserIDGoType(tableTypes []*ir.TypeDef, scalars map[string]scalarLookup, uuidGoType string) string {
	for _, typeDef := range tableTypes {
		for _, field := range typeDef.Fields {
			switch field.Name {
			case "createdBy", "updatedBy", "deletedBy":
				if s, ok := scalars[field.TypeRef.Name]; ok {
					return "types." + s.symbol
				}
			}
		}
	}
	return uuidGoType
}

// isRelationalTarget reports whether typeName names a table-backed type in
// this schema.
func isRelationalTarget(typeName string, schema *ir.Schema) bool {
	targetTypeDef := schema.Types[typeName]
	return targetTypeDef != nil && targetTypeDef.Role == ir.RoleDBTable && !targetTypeDef.JsonField
}

// extractRepository extracts repository information from an IR TypeDef.
func extractRepository(typeDef *ir.TypeDef, schema *ir.Schema, scalars map[string]scalarLookup, unionNames, enumNames map[string]bool, uuidGoType string, shapes codegen.GoOptionalShapes) (Repository, error) {
	tableName := sqlutil.TableName(typeDef)
	repo := Repository{
		Name:            typeDef.Name + "Repository",
		TypeName:        typeDef.Name,
		TableName:       tableName,
		QuotedTableName: sqlutil.QuoteIdentifier(tableName),
		Versioned:       typeDef.Versioned,
		HasVersion:      typeDef.Versioned || typeDef.Optimistic,
		Released:        typeDef.ReleasedOf != "",
		ReleasedOf:      typeDef.ReleasedOf,
		Fields:          []Field{},
		Relationships:   []Relationship{},
		OrderedMembers:  []ColumnMember{},
	}
	if typeDef.Versioned {
		repo.HistoryTableName = tableName + "_history"
		repo.QuotedHistoryTableName = sqlutil.QuoteIdentifier(repo.HistoryTableName)
		repo.HistoryOperationCol = "operation"
		repo.HistoryDataCol = "data"
		repo.HistoryRecordedAtCol = "recorded_at"
		if cfg := typeDef.VersionedConfig; cfg != nil && cfg.RetentionDays != nil {
			repo.HasPruneHistory = true
			repo.PruneFunctionName = tableName + "_prune_history"
		}
	}

	for _, field := range typeDef.Fields {
		if field.Name == "deletedAt" {
			repo.HasSoftDelete = true
			repo.DeletedAtCol = sqlutil.ColumnName(field)
		}
		if field.Name == "deletedBy" {
			repo.HasDeletedBy = true
		}
	}

	for _, fieldDef := range typeDef.Fields {
		relationalTarget := !fieldDef.JsonField && !fieldDef.TypeRef.IsMap &&
			isRelationalTarget(fieldDef.TypeRef.Name, schema)

		if relationalTarget {
			// A relation cannot nest, so an array of arrays of a table type
			// has no column to become.
			if fieldDef.TypeRef.IsArrayOfArrays {
				return repo, fmt.Errorf(
					"field %s.%s is an array of arrays of table type %s, which cannot be a relation; store a list of lists of its keys or of a @jsonField type",
					typeDef.Name, fieldDef.Name, fieldDef.TypeRef.Name,
				)
			}
			// Skip self-join @manyToMany where both join-table columns
			// (<owner>_id and <target>_id) collide (matching sqlutil).
			if fieldDef.TypeRef.IsArray && fieldDef.ManyToMany && sqlutil.TableNameOf(schema, fieldDef.TypeRef.Name) == sqlutil.TableName(typeDef) {
				continue
			}
			if fieldDef.TypeRef.IsArray && !fieldDef.HasMany && !fieldDef.ManyToMany {
				return repo, fmt.Errorf(
					"field %s.%s is a list of table type %s but lacks @hasMany or @manyToMany",
					typeDef.Name, fieldDef.Name, fieldDef.TypeRef.Name,
				)
			}

			rel := extractRelationship(fieldDef, schema, scalars, unionNames, shapes)
			repo.Relationships = append(repo.Relationships, rel)
			// Only to-one relationships are local FK columns; hasMany
			// relationships are hydrated separately and do not participate
			// in column selection / scan order.
			if !rel.IsArray {
				relIdx := len(repo.Relationships) - 1
				repo.OrderedMembers = append(repo.OrderedMembers, ColumnMember{
					IsRelationship: true,
					Relationship:   &repo.Relationships[relIdx],
				})
			}
			continue
		}

		field := extractField(fieldDef, schema, scalars, unionNames, shapes)
		if enumNames[field.IRType] && !field.IsEnum {
			field.IsEnum = true
			// An enum the schema imports is an enum to sqlutil's table,
			// which filters a list of one as a list of text. The field's
			// filter is the column's, as attachTable checks.
			field.FilterKind = fieldFilterKind(fieldDef, columnClass(fieldDef, schema, scalars, unionNames, true))
		}
		if fieldDef.SearchField {
			repo.HasSearch = true
			repo.QuotedSearchColumn = sqlutil.QuoteIdentifier(sqlgen.SearchTextColumn)
		}
		if (enumNames[field.IRType] || accessChoice(fieldDef)) && field.IsRequired && !field.IsArray && fieldDef.Default != nil {
			field.EnumDefault = *fieldDef.Default
		}
		if field.IsJSONField && field.IsUnion {
			field.JSONUnionDecoder = "decode" + typeDef.Name + codegen.ToPascalCase(field.Name) + "JSONUnion"
			if v := codegen.VariantFieldOf(typeDef, fieldDef, schema, nil); v != nil {
				field.VariantByFunc = codegen.ToCamelCase(typeDef.Name) + codegen.ToPascalCase(field.Name) + "VariantBy"
			}
		}
		if field.IsTypedEncrypted {
			repo.HasTypedEncryptedFields = true
		}
		if field.HasBlindIndex {
			repo.HasBlindIndexFields = true
		}
		repo.Fields = append(repo.Fields, field)
		fieldIdx := len(repo.Fields) - 1
		repo.OrderedMembers = append(repo.OrderedMembers, ColumnMember{
			IsRelationship: false,
			Field:          &repo.Fields[fieldIdx],
		})

		if field.IsPrimaryKey {
			repo.PrimaryKeyField = field.Name
			repo.PrimaryKeyCol = field.DBName
			repo.QuotedPrimaryKey = field.QuotedDBName
			repo.PrimaryKeyType = field.GoType
			repo.PrimaryKeyIsUUID = field.IsUUIDScalar
			repo.PrimaryKeySQLType = sqlutil.ColumnType(schema, fieldDef, sqlutil.ScalarSQLTypes(schema))
			repo.PrimaryKeyIsPointer = field.GoPointer()
		}
	}

	// A variant field's sibling (D149) may come after it, so its reader is
	// written once every field is known.
	for i := range repo.Fields {
		field := &repo.Fields[i]
		if field.VariantByFunc == "" {
			continue
		}
		var fieldDef *ir.FieldDef
		for _, fd := range typeDef.Fields {
			if fd.Name == field.Name {
				fieldDef = fd
			}
		}
		v := codegen.VariantFieldOf(typeDef, fieldDef, schema, nil)
		for _, by := range repo.Fields {
			if v == nil || by.Name != v.By.Name {
				continue
			}
			ref := "entity." + codegen.ToPascalCase(by.Name)
			if by.IsNullableEnum || by.IsNullableBool || by.IsNullableScalar {
				field.VariantByBody = "if " + ref + " == nil {\n\t\treturn \"\"\n\t}\n\treturn string(*" + ref + ")"
			} else {
				field.VariantByBody = "return string(" + ref + ")"
			}
		}
		if field.VariantByBody == "" {
			return repo, fmt.Errorf("field %s.%s is a variant field whose sibling is no column of the table", typeDef.Name, field.Name)
		}
	}

	if repo.PrimaryKeyCol == "" {
		idField := Field{
			Name:            "id",
			DBName:          "id",
			QuotedDBName:    sqlutil.QuoteIdentifier("id"),
			IRType:          "id",
			GoType:          uuidGoType,
			IsRequired:      true,
			IsPrimaryKey:    true,
			IsAutoGenerated: true,
			IsScalarType:    true,
			IsUUIDScalar:    true,
			IsUUIDLike:      true,
			Sortable:        true,
			FilterKind:      sqlutil.FilterUUID,
		}

		repo.Fields = append([]Field{idField}, repo.Fields...)
		// Re-anchor OrderedMembers field pointers after the prepend.
		members := make([]ColumnMember, 0, len(repo.OrderedMembers)+1)
		members = append(members, ColumnMember{Field: &repo.Fields[0]})
		fieldIdx := 1
		for _, member := range repo.OrderedMembers {
			if member.IsRelationship {
				members = append(members, member)
				continue
			}
			members = append(members, ColumnMember{Field: &repo.Fields[fieldIdx]})
			fieldIdx++
		}
		repo.OrderedMembers = members
		repo.PrimaryKeyField = "id"
		repo.PrimaryKeyCol = "id"
		repo.QuotedPrimaryKey = sqlutil.QuoteIdentifier("id")
		repo.PrimaryKeyType = uuidGoType
		repo.PrimaryKeyIsUUID = true
		repo.PrimaryKeySQLType = "UUID"
		repo.PrimaryKeyIsPointer = true
	}
	repo.LookupKeyType = uuidGoType
	if !repo.PrimaryKeyIsUUID {
		repo.LookupKeyType = repo.PrimaryKeyType
	}
	if repo.HasVersion {
		appendVersionField(&repo)
	}
	if repo.Versioned {
		repo.HistoryActorCol = historyActorColumn(repo.Fields, typeDef)
	}

	repo.SortFields = sortFields(repo.Fields)

	reanchorOrderedMembers(&repo)
	computeImportNeeds(&repo)
	return repo, nil
}

func appendVersionField(repo *Repository) {
	for _, field := range repo.Fields {
		if field.DBName == "_version" {
			return
		}
	}
	versionField := Field{
		Name:               "_version",
		DBName:             "_version",
		QuotedDBName:       sqlutil.QuoteIdentifier("_version"),
		IRType:             codegen.PrimitiveNumber,
		GoType:             "int64",
		IsRequired:         true,
		IsInternalMetadata: true,
		IsAutoGenerated:    true,
		IsScalarType:       true,
		IsIntLike:          true,
		FilterKind:         sqlutil.FilterInt,
	}
	repo.Fields = append(repo.Fields, versionField)
	repo.OrderedMembers = append(repo.OrderedMembers, ColumnMember{
		IsRelationship: false,
		Field:          &repo.Fields[len(repo.Fields)-1],
	})
}

func reanchorOrderedMembers(repo *Repository) {
	fieldByDBName := make(map[string]*Field, len(repo.Fields))
	for i := range repo.Fields {
		fieldByDBName[repo.Fields[i].DBName] = &repo.Fields[i]
	}
	relationshipByDBName := make(map[string]*Relationship, len(repo.Relationships))
	for i := range repo.Relationships {
		relationshipByDBName[repo.Relationships[i].DBColumnName] = &repo.Relationships[i]
	}
	for i := range repo.OrderedMembers {
		member := &repo.OrderedMembers[i]
		if member.IsRelationship {
			if member.Relationship != nil {
				member.Relationship = relationshipByDBName[member.Relationship.DBColumnName]
			}
			continue
		}
		if member.Field != nil {
			member.Field = fieldByDBName[member.Field.DBName]
		}
	}
}

// columnClass is what a field's column holds, as sqlutil's table classifies
// it. isEnum says whether the field's type is an enum: one of the schema's
// own, or one it imports.
func columnClass(fieldDef *ir.FieldDef, schema *ir.Schema, scalars map[string]scalarLookup, unionNames map[string]bool, isEnum bool) sqlutil.ColumnClass {
	irType := fieldDef.TypeRef.Name
	scalar, isScalar := scalars[irType]
	return sqlutil.ClassifyColumn(fieldDef, schema, sqlutil.ScalarClass{Traits: scalar.traits, SQLType: scalar.sqlType}, isScalar, isEnum, unionNames[irType])
}

// fieldFilterKind is the kind of a field's filter, from its column's class.
// As sqlutil's tableOf: deletedBy and an encrypted column keep no filter,
// deletedAt is filtered by as any time that may be null is (#1049), which
// IncludeDeleted lets a read tell deleted rows by, and who created a row and
// who last wrote it are filtered by as any id is (D108).
func fieldFilterKind(fieldDef *ir.FieldDef, class sqlutil.ColumnClass) sqlutil.FilterKind {
	if fieldDef.Name == sqlutil.AuditDeletedBy {
		return sqlutil.FilterNone
	}
	if fieldDef.EncryptedAtRest {
		if fieldDef.BlindIndex {
			return sqlutil.FilterBlindIndex
		}
		return sqlutil.FilterNone
	}
	return goFilterKind(class.FilterKind(fieldDef.TypeRef.IsArray))
}

// extractField extracts column information from an IR FieldDef. It knows
// the schema's own enums alone: extractRepository completes the field of an
// enum the schema imports.
func extractField(fieldDef *ir.FieldDef, schema *ir.Schema, scalars map[string]scalarLookup, unionNames map[string]bool, shapes codegen.GoOptionalShapes) Field {
	irType := fieldDef.TypeRef.Name
	isArray := fieldDef.TypeRef.IsArray
	isRequired := fieldDef.Required
	dbName := sqlutil.ColumnName(fieldDef)

	scalar, isScalar := scalars[irType]
	isUnion := unionNames[irType]
	_, isEnum := schema.Enums[irType]
	// What the column holds, as the TypeScript repositories classify it too
	// (D79): its traits, and whether it is JSONB, a POINT or an INTERVAL.
	// sqlgen stores a scalar mapped to POINT as POINT, and a list of it as
	// POINT[]; a list of lists, a map and @jsonField are JSONB. Likewise a
	// scalar mapped to INTERVAL (Temporal.Duration), whose Go type is a
	// time.Duration. Its Valuer and Scanner write and read Go's duration
	// text, which Postgres reads wrongly or refuses and does not write, so
	// its values cross as time.Duration, which pgx writes as an interval of
	// microseconds (D53, amended).
	class := columnClass(fieldDef, schema, scalars, unionNames, isEnum)
	traits := scalar.traits
	if !isScalar {
		traits = codegen.GuessScalarTraits(irType)
	}

	// Arrays and maps are nilable in typegen output ([]T, map[string]T; an
	// optional non-union map holds *T values), so neither is a *T even when
	// the field itself is nullable. An optional integer-like scalar with a
	// declared default is a value type, as typegen declares it, unless its
	// null is distinct (ir.FieldDef.DistinctNull) or go.optional_zero is
	// "keep"; other optional scalars and enums use pointers. A boolean,
	// number or string is a pointer where typegen makes it one
	// (codegen.GoOptionalShapes).
	isMap := fieldDef.TypeRef.IsMap
	isNullableEnum := !isRequired && !isArray && !isMap && isEnum
	isNullableScalar := !isRequired && !isArray && !isMap && isScalar &&
		(!traits.IsIntegerLike || shapes.IntegerScalarIsPointer(isRequired, isArray, isMap, fieldDef.Default, fieldDef.DistinctNull))
	isNullableBool := shapes.PrimitiveIsPointer(irType, isRequired, isArray, isMap, fieldDef.Default, false)
	// A document's JSON null is no document (#1348), so its column is SQL
	// NULL and its decoder keeps no null token.
	isRichText := fieldDef.IsRichText()
	preservesExplicitJSONNull := isScalar && irType == "Generic.JSON" && !isArray && !isMap && !isRichText
	columnType := sqlutil.ColumnType(schema, fieldDef, sqlutil.ScalarSQLTypes(schema))
	jsonKind := sqlutil.JSONKindOf(fieldDef, columnType, traits.StructuredJSON, isScalar, isEnum || isUnion)

	field := Field{
		Name:                      fieldDef.Name,
		DBName:                    dbName,
		QuotedDBName:              sqlutil.QuoteIdentifier(dbName),
		IRType:                    irType,
		GoType:                    mapIRToGoType(irType, scalars),
		IsRequired:                isRequired,
		IsArray:                   isArray,
		IsArrayOfArrays:           fieldDef.TypeRef.IsArrayOfArrays,
		IsMap:                     isMap,
		NullableMapValues:         isMap && !isRequired && !isUnion,
		IsUnion:                   isUnion,
		IsPrimaryKey:              fieldDef.Key,
		IsAuditField:              isAuditField(fieldDef.Name),
		IsAuditTimestamp:          fieldDef.Name == "createdAt" || fieldDef.Name == "updatedAt",
		IsAuditUser:               fieldDef.Name == "createdBy" || fieldDef.Name == "updatedBy",
		IsAuditDeletedAt:          fieldDef.Name == sqlutil.AuditDeletedAt,
		IsInternalMetadata:        fieldDef.InternalMetadata,
		IsAutoGenerated:           fieldDef.AutoGenerated,
		HasDefault:                fieldDef.Default != nil,
		DeclaredDefault:           declaredDefault(fieldDef.Default),
		IsJSONField:               class.JSON,
		JSONKind:                  jsonKind,
		IsScalarType:              isScalar || isEnum,
		IsNullableEnum:            isNullableEnum,
		IsNullableScalar:          isNullableScalar,
		IsNullableBool:            isNullableBool,
		IsUUIDScalar:              isScalar && !isArray && class.UUIDLike,
		IsIDList:                  isArray && !fieldDef.TypeRef.IsArrayOfArrays && !isMap && class.UUIDLike && !class.JSON,
		IsDateTimeScalar:          isScalar && !isArray && class.DateTimeLike,
		IsGeoPoint:                class.Point && !isArray,
		IsGeoPointList:            class.Point && isArray,
		IsInterval:                class.Interval && !isArray,
		IsIntervalList:            class.Interval && isArray,
		IsVector:                  class.Vector && !isArray,
		IsVectorList:              class.Vector && isArray,
		IsDecimal:                 class.Decimal,
		Dimensions:                sqlutil.VectorDimensions(columnType),
		IsUUIDLike:                class.UUIDLike,
		IsStringLike:              class.StringLike,
		IsIntLike:                 class.IntLike,
		IsFloatLike:               class.FloatLike,
		IsBoolLike:                class.BoolLike,
		IsDateTimeLike:            class.DateTimeLike,
		IsDateLike:                class.DateLike || class.LocalDateTimeLike,
		IsLocalDateTimeLike:       class.LocalDateTimeLike,
		IsJSONLike:                class.JSONLike,
		IsEnum:                    isEnum,
		IsSecret:                  fieldDef.Secret || fieldDef.EncryptedAtRest,
		IsEncrypted:               fieldDef.EncryptedAtRest,
		IsOwned:                   fieldDef.Owned(),
		IsGivenAtCreate:           fieldDef.GivenAtCreate(),
		PreservesExplicitJSONNull: preservesExplicitJSONNull,
		IsGenericJSONList:         class.AnyJSON && isArray && !isMap,
		KeepsNullJSONElements:     shapes.KeepNullJSONListElements && class.AnyJSON && isArray && !isMap,
		IsRichText:                isRichText,
	}
	if isRichText {
		field.GoType = codegen.RichTextTargetType(field.GoType, "RichText")
	}
	field.FilterKind = fieldFilterKind(fieldDef, class)
	// Default<T, "now"> (D88): the database fills the column in when a
	// create leaves it unset, its zero value.
	field.DefaultsToNow = isRequired && !isArray && !isMap && codegen.IsDefaultNow(irType, fieldDef.Default)

	nilCheckedJSONScalar := field.IsScalarType && field.IsJSONLike && !field.IsArray
	nullableComplex := !field.IsRequired && !field.IsArray && !field.IsMap && !field.IsUnion &&
		strings.HasPrefix(field.GoType, "types.") && !field.IsScalarType
	field.OptionalNilCheck = nilCheckedJSONScalar || nullableComplex || field.IsUnion || field.IsMap ||
		field.IsNullableEnum || field.IsNullableScalar || field.IsNullableBool
	field.DerefValue = nullableComplex || field.IsNullableEnum || field.IsNullableScalar || field.IsNullableBool
	// typegen declares an auto-generated field as an optional one.
	field.AutoGeneratedValue = fieldDef.AutoGenerated && codegen.IsLanguagePrimitive(irType) &&
		!shapes.PrimitiveIsPointer(irType, false, isArray, isMap, fieldDef.Default, false)

	if fieldDef.EncryptedAtRest {
		field.EncryptedTypeTag = sqlutil.EncryptedTypeTag(fieldDef.TypeRef)
		field.IsTypedEncrypted = field.EncryptedTypeTag != ""
		if fieldDef.BlindIndex {
			field.HasBlindIndex = true
			field.BlindIndexDBName = sqlutil.BlindIndexColumn(dbName)
			field.QuotedBlindIndexDBName = sqlutil.QuoteIdentifier(field.BlindIndexDBName)
		}
		if field.IsTypedEncrypted {
			// The SQL column holds a TEXT v2 ciphertext envelope; clear
			// DB-layer codec flags so SQL scanning and binding treat it as TEXT
			// while keeping Go struct shape flags intact (#661).
			field.IsJSONField = false
			field.IsUUIDScalar = false
			field.IsIDList = false
			field.IsDateTimeScalar = false
			field.IsGeoPoint = false
			field.IsGeoPointList = false
			field.IsInterval = false
			field.IsIntervalList = false
			field.IsVector = false
			field.IsVectorList = false
			field.IsDecimal = false
			field.IsDateLike = false
			field.IsLocalDateTimeLike = false
			field.PreservesExplicitJSONNull = false
			field.IsGenericJSONList = false
			field.KeepsNullJSONElements = false
		}
	}

	return field
}

// extractRelationship extracts relationship information from an IR FieldDef.
func extractRelationship(fieldDef *ir.FieldDef, schema *ir.Schema, scalars map[string]scalarLookup, unionNames map[string]bool, shapes codegen.GoOptionalShapes) Relationship {
	targetType := fieldDef.TypeRef.Name
	dbColumnName := sqlutil.ForeignKeyColumn(fieldDef)
	targetTableName := sqlutil.TableNameOf(schema, targetType)
	return Relationship{
		FieldName:                 fieldDef.Name,
		DBColumnName:              dbColumnName,
		QuotedDBColumn:            sqlutil.QuoteIdentifier(dbColumnName),
		TargetType:                targetType,
		TargetTable:               targetTableName,
		QuotedTargetTable:         sqlutil.QuoteIdentifier(targetTableName),
		IsRequired:                fieldDef.Required,
		IsArray:                   fieldDef.TypeRef.IsArray,
		IsManyToMany:              fieldDef.TypeRef.IsArray && fieldDef.ManyToMany,
		TargetPrimaryKeyIsPointer: targetPrimaryKeyIsPointer(targetType, schema, scalars, unionNames, shapes),
	}
}

func targetPrimaryKeyIsPointer(targetType string, schema *ir.Schema, scalars map[string]scalarLookup, unionNames map[string]bool, shapes codegen.GoOptionalShapes) bool {
	typeDef := schema.Types[targetType]
	if typeDef == nil {
		return false
	}
	for _, fieldDef := range typeDef.Fields {
		if fieldDef == nil || !fieldDef.Key {
			continue
		}
		field := extractField(fieldDef, schema, scalars, unionNames, shapes)
		return field.GoPointer()
	}
	return false
}

// HasManyBack is the to-one relation of a hasMany relationship's target
// that points back at the relationship's table: the one sqlutil.ToMany
// names, which the TypeScript repositories' include reads by too (D90).
// GoField is its member of the target's struct and field selection,
// FilterField the filter of its foreign key, and Pointer marks an optional
// relation, a pointer on the target's struct.
type HasManyBack struct {
	GoField         string
	FilterField     string
	QualifiedColumn string
	Pointer         bool
}

// attachSeats gives each repository whose table implements Seats the seat
// metadata and internal occupants filter condition used by row rules (D104,
// D108).
func attachSeats(schema *ir.Schema, repositories []Repository) {
	for i := range repositories {
		repo := &repositories[i]
		td := schema.Types[repo.TypeName]
		seats := sqlutil.SeatsOf(schema, td)
		if seats == nil || repo.Table == nil || repo.Table.KeyColumn() == nil {
			continue
		}
		ormSeats := &ORMSeats{
			Table:         seats.Table,
			FKEq:          seats.RowColumn + " = " + repo.Table.KeyColumn().Qualified,
			SeatColumn:    seats.SeatColumn,
			SubjectColumn: seats.SubjectColumn,
			Seats:         make([]ORMSeat, 0, len(seats.Seats)),
		}
		for _, s := range seats.Seats {
			entry := ORMSeat{Name: s.Name}
			if s.FromField != "" {
				for _, f := range repo.Fields {
					if f.Name == s.FromField {
						entry.FromGoField = codegen.ToPascalCase(f.Name)
						entry.FromIsUUID = f.FilterKind == sqlutil.FilterUUID
						break
					}
				}
			}
			ormSeats.Seats = append(ormSeats.Seats, entry)
		}
		repo.Seats = ormSeats
		repo.ManyRelations = append(repo.ManyRelations, ManyRelation{
			ToMany:   sqlutil.ToMany{Source: "seatOccupant"},
			GoField:  "seatOccupant",
			Probe:    "EXISTS (SELECT 1 FROM " + seats.Table + "%s)",
			Internal: true,
		})
	}
}

// ManyToManyJoin describes how a @manyToMany relationship loads its related
// target rows through its join table (sqlutil.JoinTable, D107).
type ManyToManyJoin struct {
	PairsSQL             string
	TenantScoped         bool
	OwnerTenantScoped    bool
	TargetTenantScoped   bool
	TenantColumn         string
	OwnerKeyGoField      string
	OwnerKeyGoType       string
	OwnerKeyIsUUID       bool
	OwnerKeyIsPointer    bool
	TargetKeyGoField     string
	TargetKeyFilterField string
	TargetKeyFilterType  string
	TargetKeyGoType      string
	TargetKeyIsUUID      bool
	TargetKeyIsPointer   bool
}

// attachHasManyBacks gives each hasMany relationship the relation of its
// target that points back (Relationship.Back) and each @manyToMany
// relationship its join-table metadata (Relationship.Join), which the
// repository's hydrateHasMany / hydrateManyToMany use to load and group
// related rows.
func attachHasManyBacks(repositories []Repository) {
	byType := make(map[string]*Repository, len(repositories))
	for i := range repositories {
		byType[repositories[i].TypeName] = &repositories[i]
	}
	for i := range repositories {
		repo := &repositories[i]
		for j := range repo.Relationships {
			rel := &repo.Relationships[j]
			if !rel.IsArray || repo.Table == nil {
				continue
			}
			many := repo.Table.ToManyNamed(rel.FieldName)
			target := byType[rel.TargetType]
			if many == nil || target == nil || many.Source != rel.TargetType {
				continue
			}
			if many.ManyToMany && many.Join != nil {
				targetKeyFilterType := "StringFilter"
				targetKeyGoType := target.LookupKeyType
				if target.PrimaryKeyIsUUID {
					targetKeyFilterType = "UUIDFilter"
				} else {
					for _, f := range target.Fields {
						if f.IsPrimaryKey {
							if f.IsIntLike {
								targetKeyFilterType = "Int64Filter"
							}
							break
						}
					}
				}
				rel.Join = &ManyToManyJoin{
					PairsSQL:             many.Join.Pairs,
					TenantScoped:         many.Join.TenantScoped,
					OwnerTenantScoped:    repo.TenantScoped,
					TargetTenantScoped:   target.TenantScoped,
					TenantColumn:         sqlutil.Qualify(many.Join.Table, ir.TenantIDColumn),
					OwnerKeyGoField:      codegen.ToPascalCase(repo.PrimaryKeyField),
					OwnerKeyGoType:       repo.LookupKeyType,
					OwnerKeyIsUUID:       repo.PrimaryKeyIsUUID,
					OwnerKeyIsPointer:    repo.PrimaryKeyIsPointer,
					TargetKeyGoField:     codegen.ToPascalCase(target.PrimaryKeyField),
					TargetKeyFilterField: codegen.ToPascalCase(target.PrimaryKeyField),
					TargetKeyFilterType:  targetKeyFilterType,
					TargetKeyGoType:      targetKeyGoType,
					TargetKeyIsUUID:      target.PrimaryKeyIsUUID,
					TargetKeyIsPointer:   target.PrimaryKeyIsPointer,
				}
				continue
			}
			if !many.HasMany {
				continue
			}
			for _, back := range target.Relationships {
				if back.IsArray || back.FieldName != many.Field {
					continue
				}
				goField := codegen.ToPascalCase(back.FieldName)
				rel.Back = &HasManyBack{
					GoField:         goField,
					FilterField:     goField + "ID",
					QualifiedColumn: sqlutil.Qualify(target.TableName, back.DBColumnName),
					Pointer:         !back.IsRequired,
				}
				break
			}
		}
	}
}

// attachTable gives repo the table sqlutil models for it (D79): its
// statements, each column's parts of them, its filter kinds, its sort
// fields and its unique keys, which the TypeScript repositories take from
// the same model. The repository and the model must list the same columns in
// the same order, which every statement selects them in; a difference is a
// generator's bug, and fails the build rather than writing SQL the other
// language would not run.
func attachTable(repo *Repository, table *sqlutil.TableModel) error {
	if table.Type != repo.TypeName {
		return fmt.Errorf("ormgen: the repository of %s was given the table of %s", repo.TypeName, table.Type)
	}
	members := make([]string, 0, len(repo.OrderedMembers))
	for _, m := range repo.OrderedMembers {
		if m.IsRelationship {
			members = append(members, m.Relationship.DBColumnName)
		} else {
			members = append(members, m.Field.DBName)
		}
	}
	columns := make([]string, 0, len(table.Columns))
	for _, c := range table.Columns {
		columns = append(columns, c.Name)
	}
	if !slices.Equal(members, columns) {
		return fmt.Errorf("ormgen: the repository of %s lists the columns %v, and sqlutil's table %v", repo.TypeName, members, columns)
	}
	repo.Table = table
	repo.Fences = table.Fences
	repo.SQL = sqlutil.TableStatementsOf(table)
	repo.TableOrder = table.TableOrderSQL()
	repo.TableOrderBy = table.TableOrderBy(repo.TableOrder)
	repo.LiveRoot = table.LiveRoot != ""
	if err := repo.SQL.CheckFormats(); err != nil {
		return err
	}
	if len(table.Fences) > 0 && !repo.Released {
		repo.FenceExistsSQL = "SELECT 1 FROM " + table.Quoted + " WHERE " + repo.QuotedPrimaryKey + " = $1" + repo.SQL.Live
		sqliteLive := sqlutil.SQLiteTableStatementsOf(table).Live
		for _, f := range table.Fences {
			var goType string
			for _, field := range repo.Fields {
				if field.Name == f.Field {
					goType = field.GoType
					break
				}
			}
			if goType == "" {
				return fmt.Errorf("ormgen: fence %s.%s has no matching field", repo.TypeName, f.Field)
			}
			colIdx := -1
			for idx, member := range repo.OrderedMembers {
				if !member.IsRelationship && member.Field != nil && member.Field.Name == f.Field {
					colIdx = idx
					break
				}
			}
			if colIdx < 0 {
				return fmt.Errorf("ormgen: fence %s.%s has no matching column", repo.TypeName, f.Field)
			}
			repo.FenceCAS = append(repo.FenceCAS, FenceCAS{
				Field:           f.Field,
				GoField:         codegen.ToPascalCase(f.Field),
				GoType:          goType,
				Column:          f.Column,
				ColumnName:      f.ColumnName,
				Bump:            f.Bump,
				PostgresWhere:   " AND " + f.Column + " = $%d",
				SQLiteWhere:     " AND " + f.Column + " = ?%d",
				PostgresLockSQL: "SELECT " + f.Column + " FROM " + table.Quoted + " WHERE " + repo.QuotedPrimaryKey + " = $1" + repo.SQL.Live + " FOR UPDATE",
				SQLiteReadSQL:   "SELECT " + f.Column + " FROM " + table.Quoted + " WHERE " + repo.QuotedPrimaryKey + " = ?1" + sqliteLive,
				SQLiteColumn:    colIdx,
			})
		}
	}
	for i := range repo.Fields {
		field := &repo.Fields[i]
		column := table.Column(field.DBName)
		if field.FilterKind != goFilterKind(column.Filter) {
			return fmt.Errorf("ormgen: %s.%s filters as %q, and sqlutil's column as %q", repo.TypeName, field.Name, field.FilterKind, column.Filter)
		}
		field.SQL = sqlutil.ColumnStatementsOf(column)
		field.QualifiedBlindIndexDBName = column.BlindIndexQualified
		field.IsIDList = column.IsIDList()
		field.Sortable = column.Sortable
		field.SortNulls = column.Sortable && !column.Required
	}
	for i := range repo.Relationships {
		if rel := &repo.Relationships[i]; !rel.IsArray {
			col := table.Column(rel.DBColumnName)
			rel.SQL = sqlutil.ColumnStatementsOf(col)
			if col != nil && col.Filter != "" {
				rel.FilterKind = goFilterKind(col.Filter)
			}
		}
	}
	repo.SortFields = sortFields(repo.Fields)
	repo.SearchCondition = sqlutil.SearchConditionOf(table)
	for _, rel := range table.ToOne {
		goField := codegen.ToPascalCase(rel.Field)
		orderGoField := goField
		if orderGoField == "Field" || orderGoField == "Desc" {
			orderGoField += "Relation"
		}
		repo.PathRelations = append(repo.PathRelations, PathRelation{
			ToOne:        rel,
			GoField:      goField,
			OrderGoField: orderGoField,
		})
	}
	for _, c := range table.Columns {
		if c.IsIDList() {
			repo.IDLists = append(repo.IDLists, IDList{Field: c.Field, GoField: codegen.ToPascalCase(c.Field), Qualified: c.Qualified})
		}
	}
	for _, field := range repo.Fields {
		if field.IsEncrypted {
			repo.EncryptedFields = append(repo.EncryptedFields, field)
		}
		if field.IsVector {
			repo.VectorFields = append(repo.VectorFields, field)
		}
	}
	repo.TenantScoped = table.TenantScoped
	repo.AuditChained = table.AuditChain != nil
	if repo.AuditChained && table.AuditChain.ScopeColumn != "" {
		repo.AuditScopeColumn = repo.QuotedTableName + "." + sqlutil.QuoteIdentifier(table.AuditChain.ScopeColumn)
	}
	repo.TenantColumn = table.TenantColumn
	repo.GeneratesKey = table.GeneratesKey()
	repo.NewRowKey = "NewRowKey"
	if key := table.KeyColumn(); key != nil && key.UUIDVersion == 7 {
		repo.NewRowKey = "NewRowKeyV7"
	}
	repo.Clauses = sqlutil.PostgresClauses()
	repo.BatchRows = table.BatchRows()
	repo.QualifiedKey = table.KeyColumn().Qualified
	for _, key := range table.UniqueKeys {
		name := repo.TypeName + "UniqueBy"
		for _, field := range key.Fields {
			name += codegen.ToPascalCase(field)
		}
		unique := UniqueKey{UniqueKey: key, Const: name}
		for _, field := range key.Fields {
			part, err := keyPart(repo, field)
			if err != nil {
				return err
			}
			unique.KeyParts = append(unique.KeyParts, part)
		}
		// For @tenantScoped tables, sqlutil prepends "tenant_id" to key.Columns
		// and key.ColumnTypes. Non-expression keys match batch cells against
		// all key.Columns (including "tenant_id"); expression keys pass only
		// the declared expression field columns to ExprEval/ExprRows/Held while
		// scoping by "tenant_id" separately.
		cols := key.Columns
		colTypes := key.ColumnTypes
		if key.Expression && table.TenantScoped && len(cols) == len(key.Fields)+1 && cols[0] == ir.TenantIDColumn {
			cols = cols[1:]
			if len(colTypes) == len(key.Fields)+1 {
				colTypes = colTypes[1:]
			}
			unique.Columns = cols
			unique.ColumnTypes = colTypes
		}
		for _, col := range cols {
			unique.QuotedColumns = append(unique.QuotedColumns, sqlutil.QuoteIdentifier(col))
		}
		repo.UniqueKeys = append(repo.UniqueKeys, unique)
	}
	return nil
}

// keyPart is the Go expression of a row's value of field, a field of a
// unique key of repo, as UpsertMany matches rows to inputs by it (D89):
// upsertKeyValue of the field, or of a to-one relation's key, which leaves
// a value the insert leaves to the database unset, as an optional field's
// zero value, which the insert does not write, and a Default<T, "now">
// field's (D88).
func keyPart(repo *Repository, field string) (string, error) {
	for _, f := range repo.Fields {
		if f.Name == field {
			optional := (!f.IsRequired && !f.IsPrimaryKey) || f.DefaultsToNow
			return fmt.Sprintf("upsertKeyValue(row.%s, %t)", codegen.ToPascalCase(f.Name), optional), nil
		}
	}
	for _, rel := range repo.Relationships {
		if rel.FieldName != field || rel.IsArray {
			continue
		}
		member := codegen.ToPascalCase(rel.FieldName)
		if rel.IsRequired {
			return fmt.Sprintf("upsertKeyValue(row.%s.Id, false)", member), nil
		}
		return fmt.Sprintf("upsertKeyValue(func() any { if row.%[1]s == nil { return nil }; return row.%[1]s.Id }(), false)", member), nil
	}
	return "", fmt.Errorf("ormgen: the unique key of %s names %s, which is no field of it", repo.TypeName, field)
}

// attachInboundReferences indexes every to-one foreign key by the table it
// points at, so each repository knows who references it. The edges already
// exist in the schema; this only makes them visible from the other side.
func attachInboundReferences(repositories []Repository) {
	byTable := make(map[string]int, len(repositories))
	for i := range repositories {
		byTable[repositories[i].TableName] = i
	}

	for i := range repositories {
		source := &repositories[i]
		for _, rel := range source.Relationships {
			if rel.IsArray {
				continue
			}
			target, ok := byTable[rel.TargetTable]
			if !ok {
				continue
			}
			repositories[target].ReferencedBy = append(repositories[target].ReferencedBy, InboundReference{
				FilterField:         "ReferencedBy" + source.TypeName + codegen.ToPascalCase(rel.FieldName),
				SourceTypeName:      source.TypeName,
				FieldName:           rel.FieldName,
				QuotedSourceTable:   source.QuotedTableName,
				QuotedSourceColumn:  rel.QuotedDBColumn,
				SourceHasSoftDelete: source.HasSoftDelete,
				Probe: sqlutil.ReferenceProbeOf(repositories[target].Table, sqlutil.Reference{
					SourceTable:      source.QuotedTableName,
					SourceColumn:     rel.QuotedDBColumn,
					SourceSoftDelete: source.HasSoftDelete,
					SourceDeletedAt:  source.Table.AuditQuoted(sqlutil.AuditDeletedAt),
				}),
			})
		}
	}

	for i := range repositories {
		sort.Slice(repositories[i].ReferencedBy, func(a, b int) bool {
			return repositories[i].ReferencedBy[a].FilterField < repositories[i].ReferencedBy[b].FilterField
		})
	}
}

// markNestedCycles sets NestedByPointer on every to-one relationship whose
// target's field selection reaches back to the owner's.
func markNestedCycles(repositories []Repository) {
	toOne := make(map[string][]string, len(repositories))
	for _, repo := range repositories {
		for _, rel := range repo.Relationships {
			if !rel.IsArray {
				toOne[repo.TypeName] = append(toOne[repo.TypeName], rel.TargetType)
			}
		}
	}
	reaches := func(from, to string) bool {
		seen := map[string]bool{}
		stack := []string{from}
		for len(stack) > 0 {
			name := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if name == to {
				return true
			}
			if seen[name] {
				continue
			}
			seen[name] = true
			stack = append(stack, toOne[name]...)
		}
		return false
	}
	for i := range repositories {
		for j := range repositories[i].Relationships {
			rel := &repositories[i].Relationships[j]
			rel.NestedByPointer = !rel.IsArray && reaches(rel.TargetType, repositories[i].TypeName)
		}
	}
}

// isAuditField reports whether name is one of the audit columns.
func isAuditField(name string) bool {
	switch name {
	case "createdAt", "createdBy", "updatedAt", "updatedBy", "deletedAt", "deletedBy":
		return true
	}
	return false
}

// mapIRToGoType maps a schema type name to the base Go type typegen emits
// for it (without array/pointer wrapping, qualified with the types package).
func mapIRToGoType(irType string, scalars map[string]scalarLookup) string {
	return goutil.QualifiedType("types", irType, func(name string) bool {
		_, ok := scalars[name]
		return ok
	})
}

// historyActorColumn returns the column a versioned table's delete
// tombstone records its actor in, as sqlgen's history trigger picks it
// (sqlutil.VersionedHistory): deletedBy's column when the table has one,
// else updatedBy's, else "". An actor column @versioned({ exclude }) leaves
// out of history records none.
func historyActorColumn(fields []Field, td *ir.TypeDef) string {
	return sqlutil.VersionedHistory(td, func(column string) bool {
		return slices.ContainsFunc(fields, func(field Field) bool { return field.DBName == column })
	}).Actor
}

// computeImportNeeds derives the repository file's conditional imports from
// the shapes of its fields and relationships. A released rows' repository
// (Repository.Released) has no write, so it imports only what a read uses.
func computeImportNeeds(repo *Repository) {
	if repo.Versioned {
		repo.NeedsTime = true
	}
	if repo.HasSoftDelete && !repo.Released {
		repo.NeedsTime = true
	}
	for i := range repo.Fields {
		field := &repo.Fields[i]
		if field.IsJSONField && field.IsUnion && (field.IsArray || field.IsMap) {
			repo.HasJSONUnionCollections = true
		}
		// time.Time() conversions apply to non-audit, non-PK datetime
		// scalars in the insert/update paths; updated_at takes the
		// database's clock.
		if field.IsDateTimeScalar && !field.IsAuditField && !field.IsPrimaryKey && !repo.Released {
			repo.NeedsTime = true
		}
		// A duration is written and read as a time.Duration.
		if field.IsInterval || field.IsIntervalList {
			repo.NeedsTime = true
		}
		if field.ScansCalendar() {
			repo.NeedsPgtype = true
		}
		if field.IsGeoPoint || field.IsGeoPointList {
			repo.NeedsPgtype = true
		}
		// A JSON column (a map among them) scans through []byte, never
		// sql.NullString.
		if field.scansSQLNullString() {
			repo.NeedsSQLNull = true
		}

		if insertNeedsReflect(repo, field) {
			repo.NeedsReflect = true
		}
	}
}

// ImportsTime reports whether the repository file imports time: for what
// computeImportNeeds found, or for a DateTime key, which the inserts write
// as a time.Time. A behavior table's core writes its key.
func (r Repository) ImportsTime() bool {
	return r.NeedsTime || (!r.Released && !r.HasBehaviors && slices.ContainsFunc(r.Fields, func(f Field) bool {
		return f.IsPrimaryKey && f.IsDateTimeScalar
	}))
}

// insertNeedsReflect reports whether field's optional/auto-generated insert
// path falls back to reflect.ValueOf(...).IsZero(), which it does when no
// nil check applies. This must match the template's reflect-emission guard
// exactly (CreateOne and CreateMany in repository.tmpl, and a behavior
// table's upsertUpdate), which also excludes IsInternalMetadata columns
// (e.g. `_version`) -- otherwise an entity whose only optional insert field
// is internal metadata sets NeedsReflect=true while the template emits no
// reflect.* call, yielding an unused import (was papered over by a `var _ =
// reflect.ValueOf` band-aid). A sealed encrypted field takes it only on a
// table that composes behaviors, which attachTableRules marks after
// computeImportNeeds ran, and asks again. A UUID key has an insert path of
// its own, as a behavior table's key has; any other key is written as a
// field is.
func insertNeedsReflect(repo *Repository, field *Field) bool {
	ownInsert := field.IsPrimaryKey && (repo.PrimaryKeyIsUUID || repo.HasBehaviors)
	optionalInsert := !ownInsert && !field.IsInternalMetadata &&
		field.Name != "createdAt" && field.Name != "updatedAt" &&
		(!field.IsRequired || field.IsAutoGenerated || field.DefaultsToNow) &&
		(!field.IsEncrypted || !repo.UseSealedValues() || repo.HasBehaviors)
	return optionalInsert && !field.OptionalNilCheck && !repo.Released
}

// MergeKeysAreTypes reports whether a table that implements Mergeable is
// keyed by a type of the types module, which merge.go then imports.
func (o *ORMOutput) MergeKeysAreTypes() bool {
	return slices.ContainsFunc(o.Repositories, func(repo Repository) bool {
		return repo.Merge != nil && strings.HasPrefix(repo.PrimaryKeyType, "types.")
	})
}
