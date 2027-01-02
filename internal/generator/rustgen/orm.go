package rustgen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/ormdef"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/generator/sharedesc"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The repositories of a DB schema in Rust (D79, D116). The types crate
// carries each table as data, in src/orm.rs, as the TypeScript types carry
// it in orm.ts: the database's definition as JSON, once for each dialect
// the DB service lists, with each table's columns, what each holds, and its
// statements, which sqlutil writes for the Go ORM and the TypeScript
// repositories too. The HTTP runtime's orm module parses it
// (Definition::parse) and fills and runs the statements in the order the Go
// ORM fills them. Beside the data, orm.rs types each table: its row, what a
// create and an update set, and its filter, over which the runtime's typed
// repository reads and writes.
//
// The module, and the crate's dependency on the HTTP runtime, are behind
// the crate's postgres and sqlite features, so a crate built with neither
// is the types alone, as D65 has it carry a queue's descriptor.

// ORMFile is the file of a types crate that holds its repositories.
const ORMFile = "orm.rs"

// ORMInfo is what orm.rs writes.
type ORMInfo struct {
	// Tables are the tables with a repository, in the schema's order.
	Tables []ORMTable

	// Queries are the declared queries (@query, D86), in query name order.
	Queries []ORMQuery

	// Postgres and SQLite are the database's definition in each dialect as
	// the Rust raw string literal a constant holds. SQLite is empty for a
	// DB service that lists no sqlite dialect.
	Postgres string
	SQLite   string

	// SQLiteRefused are the tables with no repository on SQLite, each with
	// why (sqlutil.SQLiteTableRefusal).
	SQLiteRefused []ORMRefusal

	// Rules is whether a table composes behaviors (D103), whose writes go
	// through the core, RulesTables those tables, and RulesLayout the
	// layout document of them (behaviorlayout), as the Rust raw string
	// literal a constant holds: where the core's names live, which the
	// behaviors' adapter reads.
	Rules       bool
	RulesTables []string
	RulesLayout string

	// OperationStructs and OperationEnums are the types the operations of
	// the tables' behaviors name (behaviortypes.Operations): each
	// operation's parameters and result and what they hold, which orm.rs
	// writes beside the tables' own.
	OperationStructs []behaviortypes.Struct
	OperationEnums   []behaviortypes.Enum

	// References and Attachments are whether the database keeps references
	// (a @references table, or a table whose Comments ref blocks reach
	// rows) and files (an @attachments table), which the Postgres and
	// the SQLite repositories read through references() and attachments()
	// (D154, D185, #611).
	References  bool
	Attachments bool

	// Calendar and Searchable are whether a table of the database is a
	// calendar source (D152) or @searchable (D155), which the runtime's
	// orm::calendar and orm::search_tables read on Postgres (D188) and on
	// SQLite (#615). EnvironmentSearch is whether the database holds the
	// environment's search index (#740), on Postgres alone.
	Calendar          bool
	Searchable        bool
	EnvironmentSearch bool

	// Notifications is whether a table of the database declares an @event
	// or is one of the notifier's (D153), which the runtime's notify module
	// reads on Postgres (D191).
	Notifications bool

	// Parties is whether a table of the database is a @party table or one
	// of the conversations (D157), and Agents whether one is of the agent
	// orchestration (D158), which the runtime's parties, inbound and
	// agents modules read on Postgres (D193).
	Parties bool
	Agents  bool

	// Mergeable is whether a table of the database implements Mergeable
	// (D147), whose merge_into answers the runtime's MergeResult, which
	// orm.rs names beside the repositories' other types.
	Mergeable bool

	// HasVariants is true when any table or projection row holds a variant
	// field (D149), whose TryFrom calls variant_by to read the discriminator.
	HasVariants bool

	// HasTenancy is true when the schema enables multi-tenancy or declares any
	// @tenantScoped table, projection, query mark, or queue (#923).
	HasTenancy bool
}

// HasOptionalNullableOperationMembers reports whether any behavior operation
// struct has an optional, nullable member using Option<Option<T>> and
// deserialize_optional_nullable (D104).
func (o *ORMInfo) HasOptionalNullableOperationMembers() bool {
	if o == nil {
		return false
	}
	for _, s := range o.OperationStructs {
		for _, m := range s.Members {
			if !m.Required && m.Shape.Nullable {
				return true
			}
		}
	}
	return false
}

// UsesHashMap reports whether any ORM table, filter, or query page key type
// references HashMap.
func (o *ORMInfo) UsesHashMap() bool {
	return o.usesTypeToken("HashMap<")
}

// UsesBTreeMap reports whether any ORM table, filter, or query page key type
// references BTreeMap.
func (o *ORMInfo) UsesBTreeMap() bool {
	return o.usesTypeToken("BTreeMap<")
}

func (o *ORMInfo) usesTypeToken(needle string) bool {
	if o == nil {
		return false
	}
	has := func(members []ORMMember) bool {
		for _, m := range members {
			if strings.Contains(m.Type, needle) {
				return true
			}
		}
		return false
	}
	for _, t := range o.Tables {
		if has(t.Row) || has(t.RowWire) || has(t.Create) || has(t.Update) || has(t.Filter) {
			return true
		}
	}
	for _, q := range o.Queries {
		if q.Page != nil && has(q.Page.Key) {
			return true
		}
	}
	return false
}

// ORMUse is a use of a behavior on a table that has operations (D103), as
// orm.rs types them: a struct of a method per operation, which each
// dialect's repositories open, as the Go ORM's db.Order.Status() and the
// TypeScript repositories' orm.order.status are.
type ORMUse struct {
	// Struct is the operations' type (OrderStatusOperations), Fn the
	// repositories' method that opens it (order_status), Member the member
	// the use's operations sit under (status), and Doc its doc.
	Struct string
	Fn     string
	Member string
	Doc    string

	Operations []ORMOperation
	// View is a use with fields the core's read computes (Comments'
	// unread, Rollups' values), which its `view` reads through the core as
	// the caller (#713, #812), and ViewFields those fields, as its doc
	// names them.
	View       bool
	ViewFields string
}

// ORMOperation is one operation of a use as orm.rs types it.
type ORMOperation struct {
	// Name is the operation as the behavior declares it (fireTimer), Fn
	// its method (fire_timer) and Doc the method's doc.
	Name string
	Fn   string
	Doc  string
	// Params and Result are the Rust types of its parameters and its
	// result.
	Params string
	Result string
	// Table is an operation of the table as a whole (D104), whose method
	// takes no key and no preconditions.
	Table bool
}

// ORMRefusal is a table with no repository in a dialect, and why.
type ORMRefusal struct {
	Type   string
	Reason string
}

// ORMTable is a table as orm.rs types it.
type ORMTable struct {
	// Type is the table type, Fn the function that opens its repository
	// (order_line), and KeyType the Rust type of its key.
	Type    string
	Fn      string
	KeyType string
	Doc     string

	// Row, Create, Update and Filter are the members of each of the
	// table's types.
	Row    []ORMMember
	Create []ORMMember
	Update []ORMMember
	Filter []ORMMember

	// Behaviors is whether the table composes behaviors (D103), Deadlines
	// is whether any of its behaviors arm deadlines (#622), and Uses its
	// uses that have operations, each typed.
	Behaviors bool
	Deadlines bool
	Uses      []ORMUse

	// ReadOnly is a table or projection the repositories only read (D90, D139):
	// either a projection view (Projection is true, Relation is the view's
	// relation name), or a table holding a graph member's released rows
	// (ir.TypeDef.ReleasedOf), which the graph's release owns. Its repository
	// has the reads and no write, and orm.rs writes no Create and no Update of
	// it.
	ReadOnly     bool
	Projection   bool
	Materialized bool
	Relation     string
	ReleasedOf   string
	// LiveRoot is such a table whose graph's root is soft-deletable
	// (sqlutil.TableModel.LiveRoot): its reads leave out the rows of a
	// soft-deleted root, which the table's definition reads as a
	// soft-deletable table's.
	LiveRoot bool

	// RowVariants are the row's variant fields (D149). When non-empty,
	// orm.rs emits RowWireName with RowWire and deserializes <Type>Row
	// through TryFrom so each variant column decodes as the member named
	// by its discriminator sibling instead of serde untagged shape order.
	RowVariants []RustVariant
	RowWireName string
	RowWire     []ORMMember

	// TenantScoped reports whether the table or projection is row-level
	// tenant-scoped (#923).
	TenantScoped bool

	// AuditChain is set on @auditChain and chained @accessLog tables (#925).
	AuditChain *sqlutil.AuditChainModel
	TableName  string
}

// IsRowVariant reports whether field is one of the row's variant fields.
func (t ORMTable) IsRowVariant(field string) bool {
	for _, v := range t.RowVariants {
		if v.Field == field {
			return true
		}
	}
	return false
}

// ORMMember is a member of one of a table's types.
type ORMMember struct {
	// Name is the Rust field, Rename the member as JSON holds it when it
	// is not Name, and Type the field's type.
	Name   string
	Rename string
	Type   string
	Doc    string

	// Optional is a member a value may leave out, which is then not
	// serialized, and Default one a row may leave out, which then reads as
	// its type's default.
	Optional bool
	Default  bool

	// EmptyList is a list member that is not serialized when empty.
	EmptyList bool

	// ListDeltaAdd, ListDeltaRemove and ListDeltaMax are the sibling Rust
	// field names (<base>_add, <base>_remove, <base>_max) on <Type>Update
	// for an IsIDList() column (#814); ListDeltaSibling marks those sibling
	// fields so emitORMUpdateSerialize serializes them under the primary
	// column's JSON key.
	ListDeltaAdd     string
	ListDeltaRemove  string
	ListDeltaMax     string
	ListDeltaSibling bool
}

// ormDefinition is a database's definition in one dialect, the HTTP
// runtime's orm::Definition: the members of the TypeScript OrmDefinition
// the Rust repositories read.
type ormDefinition struct {
	Dialect  string         `json:"dialect"`
	Database string         `json:"database,omitempty"`
	Clauses  orderedStrings `json:"clauses"`
	// JSONClauses are the conditions of a Generic.JSON column's filter
	// where they are not Clauses' (sqlutil.SQLiteJSONClauses); absent on
	// Postgres, whose JSONB column compares its values itself.
	JSONClauses  orderedStrings `json:"jsonClauses,omitempty"`
	DefaultLimit int            `json:"defaultLimit"`
	ManyLimit    int            `json:"manyLimit,omitempty"`
	// MaxParameters is the most parameters one statement binds in the
	// dialect, by which an upsert of many rows batches them (D89):
	// sqlutil.MaxParameters on Postgres, SQLiteMaxParameters on SQLite.
	MaxParameters    int       `json:"maxParameters"`
	SystemActor      *ormActor `json:"systemActor,omitempty"`
	RequireUpdatedBy bool      `json:"requireUpdatedBy,omitempty"`
	// HistoryActorCTE and ClearHistoryActor are the statements a versioned
	// table's hard delete runs around it, on Postgres (D17, D32).
	HistoryActorCTE   string     `json:"historyActorCTE,omitempty"`
	ClearHistoryActor string     `json:"clearHistoryActor,omitempty"`
	Tables            []ormTable `json:"tables"`
	Queries           []ormQuery `json:"queries,omitempty"`
	// References and Attachments are the database's references and files
	// (D154), in each dialect (#611).
	References  *rustRowReferences `json:"references,omitempty"`
	Attachments *rustAttachments   `json:"attachments,omitempty"`
	// Share is the database's share descriptor (#1360), nil for one with
	// no share links, no invitations and no @mentions.
	Share *sharedesc.Descriptor `json:"share,omitempty"`
	// People says which tables tell what a person is (#1360), who may be
	// another than the caller: nil where nobody is a guest, no row is
	// shared with everyone by an id and nobody is mentioned, and in a
	// database with no users.
	People *ormPeople `json:"people,omitempty"`
	// EnvironmentSearch is the environment's search index held by a search
	// database (#740); Postgres alone, omitted on SQLite.
	EnvironmentSearch *ormdef.EnvironmentSearch `json:"environmentSearch,omitempty"`
}

// ormPeople are the types that hold a database's people: the User table
// with the field that marks a guest, the table that says who is disabled,
// and the @tenantMembers table with its own field of guests.
type ormPeople struct {
	Type        string `json:"type"`
	Guest       string `json:"guest,omitempty"`
	Credential  string `json:"credential"`
	Members     string `json:"members,omitempty"`
	MemberGuest string `json:"memberGuest,omitempty"`
}

// peopleOf is schema's people, nil where no read asks what one of them is.
func peopleOf(schema *ir.Schema, shares bool) *ormPeople {
	user := schema.UserTable()
	everyone := slices.ContainsFunc(schema.AudienceTables(), func(td *ir.TypeDef) bool { return td.Audience.Members() })
	members := schema.TenantMembersTable()
	if user == nil {
		return nil
	}
	guests := user.User.Guest != "" || members != nil && members.TenantMembers.Guests
	if !shares && !everyone && !guests {
		return nil
	}
	people := &ormPeople{Type: user.Name, Guest: user.User.Guest, Credential: ir.IdentityCredentialTable}
	if members != nil {
		people.Members = members.Name
		if members.TenantMembers.Guests {
			people.MemberGuest = ir.TenantMemberGuestField
		}
	}
	return people
}

type ormActor struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type ormTable struct {
	Name          string         `json:"name"`
	Table         string         `json:"table"`
	Key           string         `json:"key"`
	Columns       []ormColumn    `json:"columns"`
	Statements    orderedStrings `json:"statements"`
	SoftDelete    bool           `json:"softDelete,omitempty"`
	Materialized  bool           `json:"materialized,omitempty"`
	HistoryActor  bool           `json:"historyActor,omitempty"`
	TenantScoped  bool           `json:"tenantScoped,omitempty"`
	TenantColumn  string         `json:"tenantColumn,omitempty"`
	StateMachines []string       `json:"stateMachines,omitempty"`
	Fences        []ormFence     `json:"fences,omitempty"`
	Checks        []ormRowCheck  `json:"checks,omitempty"`
	// Linked are the members that a link of another row holds the value of
	// (sqlutil.LinkedMembers).
	Linked []string `json:"linked,omitempty"`
	// TableOrder is the order a person sets the rows of a table that
	// composes Ordered in (#1316, sqlutil.TableModel.TableOrder), in the
	// definition's dialect: the terms a find_page that names no sort
	// orders by, before the key. Empty for every other table.
	TableOrder   []ormOrderTerm          `json:"tableOrder,omitempty"`
	Search       string                  `json:"search,omitempty"`
	SearchProbe  string                  `json:"searchProbe,omitempty"`
	UniqueKeys   map[string]ormUniqueKey `json:"uniqueKeys,omitempty"`
	ReferencedBy []ormReference          `json:"referencedBy,omitempty"`
	Relations    []ormRelation           `json:"relations,omitempty"`
	Unsupported  string                  `json:"unsupported,omitempty"`
	Behaviors    *ormBehaviors           `json:"behaviors,omitempty"`
	Merge        *ormMerge               `json:"merge,omitempty"`
	// Many are the table's one-to-many relations, which a filter reaches
	// through, as a row rule's path and a grant's do (D156).
	Many []ormMany `json:"many,omitempty"`
	// Audience is an @audience table's resolved columns, and Access what
	// the table is to per-record access: grants, log or roles (D156).
	Audience *ormAudience `json:"audience,omitempty"`
	Access   string       `json:"access,omitempty"`
	// Teams is the @teamMembers table's statement that reads the teams ids
	// are members of, through every nesting (#735, sqlutil.TeamsSQL), in
	// the definition's dialect.
	Teams string `json:"teams,omitempty"`
	// Calendar are the table's @calendarSource declarations (D152), and
	// Searchable its search index (D155), which the runtime's calendar and
	// search read on Postgres (D188) and on SQLite (#615).
	Calendar   []ormdef.CalendarSource `json:"calendar,omitempty"`
	Searchable *ormdef.Searchable      `json:"searchable,omitempty"`
	// SearchQueue is the indexing queue woken on writes to @accessGrants
	// when the database exports its search index to the environment
	// (D155, #604).
	SearchQueue string `json:"searchQueue,omitempty"`
	// Events are the table's @event declarations, and Notifier what the
	// table is to the notifier (D153), which the runtime's notify module
	// reads (D191); on Postgres alone.
	Events   []rustEvent `json:"events,omitempty"`
	Notifier string      `json:"notifier,omitempty"`
	// Party marks a @party table (D157) with the field a party is named
	// by, Conversations what the table is to the conversations, and
	// Agents what it is to the agent orchestration (D158), which the
	// runtime's parties, inbound and agents modules read (D193); on
	// Postgres alone.
	Party         *rustParty `json:"party,omitempty"`
	Conversations string     `json:"conversations,omitempty"`
	Agents        string     `json:"agents,omitempty"`
	// Seats is the table's Seats behavior metadata for row-rule filtering
	// (D104, D108).
	Seats *ormSeats `json:"seats,omitempty"`
}

// ormOrderTerm is a term of a table's own order, the runtime's
// orm::OrderTerm (sqlutil.OrderTermSQL).
type ormOrderTerm struct {
	SQL     string `json:"sql"`
	PageKey string `json:"pageKey"`
	Nulls   bool   `json:"nulls,omitempty"`
}

// ormOrderTerms are terms as a definition carries them.
func ormOrderTerms(terms []sqlutil.OrderTermSQL) []ormOrderTerm {
	var out []ormOrderTerm
	for _, term := range terms {
		out = append(out, ormOrderTerm{SQL: term.SQL, PageKey: term.PageKey, Nulls: term.Nulls})
	}
	return out
}

type ormSeats struct {
	Table         string             `json:"table"`
	RowColumn     string             `json:"rowColumn"`
	SeatColumn    string             `json:"seatColumn"`
	SubjectColumn string             `json:"subjectColumn"`
	Seats         map[string]ormSeat `json:"seats"`
}

type ormSeat struct {
	FromField string `json:"fromField,omitempty"`
}

// ormMerge is what merge_into of a table that implements Mergeable runs
// (D147), the runtime's orm::Merge: sqlutil's plan in the definition's
// dialect, each statement that takes the acting user saying how its column
// holds one.
type ormMerge struct {
	Lock         string `json:"lock"`
	HistoryActor bool   `json:"historyActor,omitempty"`
	RequiresUser bool   `json:"requiresUser,omitempty"`
	// Parts, Defer and Settle are the plan's, the runtime's orm::MergePart
	// among them.
	Parts  []ormMergePart `json:"parts,omitempty"`
	Defer  string         `json:"defer,omitempty"`
	Settle string         `json:"settle,omitempty"`
	Steps  []ormMergeStep `json:"steps"`
}

// ormMergePart is sqlutil.MergePart as the runtime reads it.
type ormMergePart struct {
	Parted string `json:"parted"`
	Why    string `json:"why"`
}

type ormMergeStep struct {
	Source        string              `json:"source"`
	Field         string              `json:"field"`
	SelfReference string              `json:"selfReference,omitempty"`
	Before        []ormMergeStatement `json:"before,omitempty"`
	// Documents is sqlutil.MergeStep.Documents, the runtime's
	// orm::MergeDocuments: its rows' documents written through the core.
	Documents  *ormMergeDocuments  `json:"documents,omitempty"`
	Collisions []ormMergeStatement `json:"collisions,omitempty"`
	Repoint    ormMergeStatement   `json:"repoint"`
	// Reach is the rows the step writes as per-record access holds them
	// (D156, sqlutil.MergeStep.Reach), the runtime's orm::MergeReach; nil
	// for the merged rows' own.
	Reach *ormMergeReach `json:"reach,omitempty"`
}

// ormMergeDocuments is sqlutil.MergeDocuments as the runtime reads it, the
// use named by the member its operations sit under.
type ormMergeDocuments struct {
	Type      string `json:"type"`
	Member    string `json:"member"`
	Operation string `json:"operation"`
	Table     string `json:"table"`
	Rows      string `json:"rows"`
}

// ormMergeReach is sqlutil.MergeReach as the runtime reads it.
type ormMergeReach struct {
	Type string `json:"type"`
	Rows string `json:"rows"`
	// Into reports that Rows takes the key of the row that stays too.
	Into bool `json:"into,omitempty"`
}

// ormMergeStatement is a merge's statement, its actor "uuid" for a
// statement that takes the acting user as $3 into a uuid column, "text"
// for another column, "" for none.
type ormMergeStatement struct {
	SQL   string `json:"sql"`
	Actor string `json:"actor,omitempty"`
}

// ormMergeOf is the plan as the runtime reads it, each statement's actor
// in the form its table's column of the audit field holds one, and the
// member layout puts the operations of a step's Collaborative rows under.
func ormMergeOf(plan *sqlutil.MergePlan, tables []sqlutil.TableModel, layout *behaviorlayout.Layout) *ormMerge {
	statement := func(source string, st sqlutil.MergeStatement) ormMergeStatement {
		out := ormMergeStatement{SQL: st.SQL}
		if st.Actor == "" {
			return out
		}
		out.Actor = "text"
		for i := range tables {
			if tables[i].Type != source {
				continue
			}
			if c := tables[i].AuditColumn(st.Actor); c != nil && c.Class.UUIDLike {
				out.Actor = "uuid"
			}
		}
		return out
	}
	out := &ormMerge{Lock: plan.Lock, HistoryActor: plan.HistoryActor, RequiresUser: plan.RequiresUser, Defer: plan.Defer, Settle: plan.Settle, Steps: []ormMergeStep{}}
	for _, part := range plan.Parts {
		out.Parts = append(out.Parts, ormMergePart{Parted: part.Parted, Why: part.Why})
	}
	for _, step := range plan.Steps {
		s := ormMergeStep{Source: step.Source, Field: step.Field, SelfReference: step.SelfReference, Repoint: statement(step.Source, step.Repoint)}
		if step.Reach != nil {
			s.Reach = &ormMergeReach{Type: step.Reach.Type, Rows: step.Reach.Rows, Into: step.Reach.Into}
		}
		if documents := step.Documents; documents != nil {
			s.Documents = &ormMergeDocuments{Type: documents.Type, Member: documents.Use, Operation: documents.Operation, Table: documents.Table, Rows: documents.Rows}
			for _, use := range layout.Types[documents.Type].Uses {
				if use.ID == documents.Use && use.Member != "" {
					s.Documents.Member = use.Member
				}
			}
		}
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

// ormFence is a fence of a table, a @fenced field (D119), the runtime's
// orm::Fence: sqlutil's FenceModel, whose bump an update, an update_many
// and an upsert's update add to their assignments.
// ormManyJoin describes the join table backing a @manyToMany relation
// (orm::ManyJoin, D107).
type ormManyJoin struct {
	Table        string `json:"table"`
	OwnerColumn  string `json:"ownerColumn"`
	TargetColumn string `json:"targetColumn"`
	TenantScoped bool   `json:"tenantScoped,omitempty"`
	Pairs        string `json:"pairs"`
	Probe        string `json:"probe"`
}

// ormMany is a one-to-many or many-to-many relation as the runtime's
// orm::Many reads it: the relation's member, the other table's type, and its
// FK member (one-to-many) or join-table metadata (@manyToMany) (D107, D156).
type ormMany struct {
	Name   string       `json:"name"`
	Target string       `json:"target"`
	Column string       `json:"column,omitempty"`
	Join   *ormManyJoin `json:"join,omitempty"`
}

// ormAudience is an @audience table's resolved columns as the runtime's
// orm::Audience reads them (D156).
type ormAudience struct {
	Effective string `json:"effective"`
	Agents    string `json:"agents"`
	Probe     string `json:"probe,omitempty"`
	// Members, Public and Links are the table's (sqlutil.AudienceModel,
	// #1360).
	Members bool `json:"members,omitempty"`
	Public  bool `json:"public,omitempty"`
	Links   bool `json:"links,omitempty"`
	// Resolve is the statement that resolves a batch of the table's rows
	// that inherit from one parent, on a table whose @audience names a
	// queue (#734): orm::resolve_audience runs it.
	Resolve string `json:"resolve,omitempty"`
	// Parent is the to-one relation a table's audience is inherited
	// through, whose row a create and a move under it write to
	// (orm::AudienceParent). Nil without one, and for a projection, which
	// nothing writes.
	Parent *ormAudienceParent `json:"parent,omitempty"`
	// Levels are the levels of a table whose @audience lists some (#1324),
	// each with its resolved column, and Sharing who may change whom its
	// rows are shared with.
	Levels  []ormAudienceLevel  `json:"levels,omitempty"`
	Sharing *ormAudienceSharing `json:"sharing,omitempty"`
}

// ormAudienceParent is orm::AudienceParent: the member that holds the
// parent's key, and the parent's type.
type ormAudienceParent struct {
	Member string `json:"member"`
	Type   string `json:"type"`
}

// ormAudienceLevel is one of orm::Audience's levels (#1324).
type ormAudienceLevel struct {
	Level     string `json:"level"`
	Effective string `json:"effective"`
}

// ormAudienceSharing is orm::AudienceSharing (#1324): the column of the
// row's owner, the permission a caller who is not may hold, and the members
// that say whom a row is shared with.
type ormAudienceSharing struct {
	Owner      string   `json:"owner"`
	Permission string   `json:"permission,omitempty"`
	Members    []string `json:"members"`
}

// ormAudienceOf is a's as the runtime reads it; nil for none.
func ormAudienceOf(a *sqlutil.AudienceModel) *ormAudience {
	if a == nil {
		return nil
	}
	audience := &ormAudience{Effective: a.Effective, Agents: a.Agents, Probe: a.Probe, Members: a.Members, Public: a.Public, Links: a.Links, Resolve: a.Resolve}
	if a.Parent != nil {
		audience.Parent = &ormAudienceParent{Member: a.Parent.Member, Type: a.Parent.Type}
	}
	for _, level := range a.Levels {
		audience.Levels = append(audience.Levels, ormAudienceLevel{Level: level.Name, Effective: level.Effective})
	}
	if a.Sharing != nil {
		audience.Sharing = &ormAudienceSharing{Owner: a.Sharing.Owner, Permission: a.Sharing.Permission, Members: a.Sharing.Members}
	}
	return audience
}

type ormFence struct {
	Field      string   `json:"field,omitempty"`
	Column     string   `json:"column"`
	Covers     []string `json:"covers,omitempty"`
	Bump       string   `json:"bump"`
	Constraint string   `json:"constraint,omitempty"`
}

// ormRowCheck is a @check of a table's type, the runtime's orm::RowCheck:
// sqlutil's CheckModel, with which a route answers the database's refusal
// of a row the check does not allow.
type ormRowCheck struct {
	Constraint string   `json:"constraint"`
	Name       string   `json:"name"`
	Message    string   `json:"message"`
	Under      []string `json:"under"`
}

type ormBehaviors struct {
	Owned    []string `json:"owned"`
	NoUpsert bool     `json:"noUpsert,omitempty"`
	// Reads are the operations on a row that write nothing or ask only to
	// read it, by the member they sit under, which a caller who sees the
	// row may run (D156, #1360).
	Reads map[string][]string `json:"reads,omitempty"`
	// Answers are the table's operations of the table as a whole whose
	// answer names one of its rows (the layout's answersRow), which the
	// runtime keeps to the caller (D156).
	Answers []ormAnsweredRow `json:"answers,omitempty"`
	// Creates are the uses whose behavior takes create parameters (#729),
	// by the member a create's behaviors name them by: their use ids.
	Creates map[string]string `json:"creates,omitempty"`
	// Levels are, on a table whose @audience lists levels (#1324), the
	// level each operation on a row needs, by the member it sits under.
	Levels map[string]map[string]string `json:"levels,omitempty"`
	// Proposals is, on a table whose @audience holds a write of some of its
	// members to more than writing the row (a parent to inherit from, or
	// sharing), the member its Revisions use's operations sit under: a
	// change it proposes is held as an update that makes it.
	Proposals string `json:"proposals,omitempty"`
}

// ormAnsweredRow is an operation of the table as a whole whose answer
// names one of the table's rows, the runtime's orm::AnsweredRow: the member
// its use's operations sit under, the operation, and the member of its
// answer that holds the row, {key, ...} or null (Aliased's resolve's row).
type ormAnsweredRow struct {
	Member    string `json:"member"`
	Operation string `json:"operation"`
	Row       string `json:"row"`
}

type ormColumn struct {
	Name                string          `json:"name"`
	Column              string          `json:"column"`
	Field               string          `json:"field"`
	Qualified           string          `json:"qualified"`
	JSON                bool            `json:"json,omitempty"`
	JSONKind            string          `json:"jsonKind,omitempty"`
	RichText            json.RawMessage `json:"richText,omitempty"`
	List                bool            `json:"list,omitempty"`
	UUID                bool            `json:"uuid,omitempty"`
	Timestamp           bool            `json:"timestamp,omitempty"`
	Date                bool            `json:"date,omitempty"`
	Numeric             bool            `json:"numeric,omitempty"`
	Point               bool            `json:"point,omitempty"`
	Interval            bool            `json:"interval,omitempty"`
	Boolean             bool            `json:"boolean,omitempty"`
	Binary              bool            `json:"binary,omitempty"`
	Key                 bool            `json:"key,omitempty"`
	Auto                bool            `json:"auto,omitempty"`
	UUIDVersion         int             `json:"uuidVersion,omitempty"`
	Required            bool            `json:"required,omitempty"`
	Internal            bool            `json:"internal,omitempty"`
	Encrypted           bool            `json:"encrypted,omitempty"`
	EncryptedTag        string          `json:"encryptedTag,omitempty"`
	BlindIndexColumn    string          `json:"blindIndexColumn,omitempty"`
	BlindIndexQualified string          `json:"blindIndexQualified,omitempty"`
	Audit               string          `json:"audit,omitempty"`
	Relation            string          `json:"relation,omitempty"`
	// Link is the foreign key of a plain ID, and of a relation that holds
	// fields equal on both rows, the runtime's orm::ColumnLink; nil for any
	// other.
	Link     *sqlutil.LinkMembers `json:"link,omitempty"`
	Default  json.RawMessage      `json:"default,omitempty"`
	Filter   []string             `json:"filter,omitempty"`
	Sortable bool                 `json:"sortable,omitempty"`
}

type ormUniqueKey struct {
	Conflict   string `json:"conflict"`
	Keep       string `json:"keep"`
	Rows       string `json:"rows,omitempty"`
	Held       string `json:"held,omitempty"`
	Expression bool   `json:"expression,omitempty"`
	// Batch is what an upsert_many asks of a key of several parts, the
	// runtime's orm::UniqueKeyBatch; nil for any other.
	Batch *sqlutil.UniqueKeyBatch `json:"batch,omitempty"`
}

type ormReference struct {
	Filter string `json:"filter"`
	Probe  string `json:"probe"`
	Live   string `json:"live,omitempty"`
}

type ormRelation struct {
	Field  string `json:"field"`
	Target string `json:"target"`
	Probe  string `json:"probe"`
}

// orderedStrings is a JSON object of strings whose members keep their
// order: a table's statements and the clauses, in the order sqlutil names
// them, so a definition reads as its Go source does.
type orderedStrings []sqlutil.NamedStatement

func (o orderedStrings) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, member := range o {
		if i > 0 {
			buf.WriteByte(',')
		}
		for _, text := range []string{member.Name, member.SQL} {
			var quoted bytes.Buffer
			enc := json.NewEncoder(&quoted)
			enc.SetEscapeHTML(false)
			if err := enc.Encode(text); err != nil {
				return nil, err
			}
			buf.Write(bytes.TrimSuffix(quoted.Bytes(), []byte("\n")))
			if text == member.Name {
				buf.WriteByte(':')
			}
		}
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// ormStatements are the statements of sqlutil.TableStatements the Rust
// runtime runs, by the names its orm::Statements declares.
var ormStatements = []string{
	"columns", "qualifiedColumns", "getOne", "live", "liveWhere", "liveCondition",
	"findOne", "findMany", "count", "page", "pageAfterKey", "pageAfter", "pageAfterNulls",
	"pageOrder", "pageOrderNulls", "pageTiebreak", "pageKeyExists",
	"insert", "insertMany", "update", "versionFence", "returning", "updateMany", "updatedAt", "updatedBy", "upsert",
	"softDelete", "softDeleteIfVersion", "delete", "deleteIfVersion", "version",
}

// ormEncryptedStatements are the statements of a table with an
// Encrypted<T> column the Rust runtime runs too (D85): its reencrypt's read
// of the rows another key sealed and their reseal, which a table without
// one has none of, and its definition leaves out.
var ormEncryptedStatements = []string{"stale", "reseal"}

// ormSoftDeleteStatements are the statements of a soft-deletable table the
// Rust runtime restores its rows and lists its deleted ones with (#1360),
// left out of any other table, which has none.
var ormSoftDeleteStatements = []string{"deleted", "deletedCondition"}

// ormTenantStatements are the statements of a @tenantScoped table the Rust
// runtime runs (#923), left out of non-tenant tables so their definitions stay
// byte-identical.
var ormTenantStatements = []string{
	"tenantColumn", "tenantCondition", "tenantAnd", "tenantSetLocal", "tenantBypassLocal",
}

// ormMaterializedStatements are the statements of a materialized projection
// view (#664), left out of plain views and tables so their definitions stay
// byte-identical.
var ormMaterializedStatements = []string{"refresh", "refreshConcurrently"}

// tableStatements are a table's statements the Rust runtime runs, by the
// names its orm::Statements declares: ormStatements, then each of
// ormSoftDeleteStatements, ormEncryptedStatements, ormTenantStatements and
// ormMaterializedStatements the table has.
func tableStatements(all []sqlutil.NamedStatement) orderedStrings {
	out := named(all, ormStatements)
	for _, st := range named(all, ormSoftDeleteStatements) {
		if st.SQL != "" {
			out = append(out, st)
		}
	}
	for _, st := range named(all, ormEncryptedStatements) {
		if st.SQL != "" {
			out = append(out, st)
		}
	}
	for _, st := range named(all, ormTenantStatements) {
		if st.SQL != "" {
			out = append(out, st)
		}
	}
	for _, st := range named(all, ormMaterializedStatements) {
		if st.SQL != "" {
			out = append(out, st)
		}
	}
	return out
}

// ormClauses are the clauses the Rust runtime writes, by the names its
// orm::Clauses declares.
var ormClauses = []string{
	"eq", "ne", "gt", "gte", "lt", "lte", "ilike", "in", "noneOf", "listContains", "listOverlaps", "listEq", "isNull", "isNotNull", "search",
	"exists", "notExists", "set", "setNull", "pageKey", "placeholder", "default", "or", "group",
	"where", "and", "orderBy", "orderTerm", "limit", "offset", "changed", "never", "null",
	"setExcluded", "excluded",
	"listAddSet", "listAddChanged", "listAddWithinMax", "listRemoveSet", "listRemoveChanged", "listPatchSet", "listPatchWithinMax",
}

// named are the members of all that names lists, in its order.
func named(all []sqlutil.NamedStatement, names []string) orderedStrings {
	byName := make(map[string]string, len(all))
	for _, st := range all {
		byName[st.Name] = st.SQL
	}
	out := make(orderedStrings, 0, len(names))
	for _, name := range names {
		out = append(out, sqlutil.NamedStatement{Name: name, SQL: byName[name]})
	}
	return out
}

// rustORM reads the repositories of schema, or nil for a schema with no
// table or keyed projection. sqlite is whether the DB service lists the sqlite
// dialect, whose definition orm.rs then carries beside Postgres's.
func rustORM(schema *ir.Schema, opts Options, output *ModuleOutput, projections []TypeInfo) (*ORMInfo, error) {
	tables, err := sqlutil.TablesOf(schema, opts.Dependencies)
	if err != nil {
		return nil, err
	}
	layout, err := behaviorlayout.OfTables(schema, opts.Registry, tables)
	if err != nil {
		return nil, err
	}
	definitions := ormdef.NewModel(schema, tables, ormdef.Rust)
	operations := map[string]behaviortypes.TableOperations{}
	var fieldEnums map[string]map[string]behaviortypes.Enum
	if layout != nil {
		all, err := behaviortypes.OperationsOf(schema, opts.Registry, layout)
		if err != nil {
			return nil, fmt.Errorf("rustgen: the operations of %s's behaviors: %w", schema.Name, err)
		}
		for _, table := range all {
			operations[table.Type] = table
		}
		if fieldEnums, err = behaviortypes.FieldEnumsOf(schema, opts.Registry, layout); err != nil {
			return nil, fmt.Errorf("rustgen: the states of %s's behaviors' fields: %w", schema.Name, err)
		}
	}
	types := map[string]*TypeInfo{}
	for i := range output.Types {
		types[output.Types[i].Name] = &output.Types[i]
	}
	uuidType := ""
	for _, s := range output.Scalars {
		if s.CanonicalName == "Identity.UUID" {
			uuidType = s.Name
		}
	}
	// A behavior's sub-table has no repository (D103): only the behavior's
	// operations write it.
	owned := map[string]bool{}
	for _, t := range tables {
		if td := schema.Types[t.Type]; td != nil && (td.BehaviorTable != nil || td.RowTable != nil || td.SearchIndex) {
			owned[t.Type] = true
		}
	}
	keyTypes := map[string]string{}
	for i := range tables {
		t := &tables[i]
		key := t.KeyColumn()
		switch {
		case key.Def == nil && uuidType == "":
			// The key the generator adds is a UUID, which a schema that
			// names no Identity.UUID has no type of: its repository takes
			// the key as the text a row carries it in.
			keyTypes[t.Type] = "String"
		case key.Def == nil:
			keyTypes[t.Type] = uuidType
		default:
			keyTypes[t.Type] = baseType(fieldInfoOf(types[t.Type], key.Field))
		}
	}
	info := &ORMInfo{HasTenancy: schema.HasTenancy()}
	database := opts.SchemaName
	if database == "" {
		database = schema.Name
	}
	postgres := ormDefinition{Dialect: "postgres", Database: database, Clauses: named(sqlutil.PostgresClauses().AllClauses(), ormClauses), DefaultLimit: sqlutil.DefaultLimit, MaxParameters: sqlutil.MaxParameters, RequireUpdatedBy: opts.Actor.RequireUpdatedBy}
	sqlite := ormDefinition{Dialect: "sqlite", Database: database, Clauses: named(sqlutil.SQLiteClauses().AllClauses(), ormClauses), JSONClauses: sqlutil.SQLiteJSONClauses().AllJSONClauses(), DefaultLimit: sqlutil.DefaultLimit, MaxParameters: sqlutil.SQLiteMaxParameters, RequireUpdatedBy: opts.Actor.RequireUpdatedBy}
	if opts.Actor.SystemSet {
		actor := &ormActor{ID: opts.Actor.SystemID, Name: opts.Actor.SystemName}
		postgres.SystemActor, sqlite.SystemActor = actor, actor
	}
	for i := range tables {
		t := &tables[i]
		if owned[t.Type] {
			continue
		}
		typed := ORMTable{
			Type:         t.Type,
			Fn:           rustutil.EscapeKeyword(codegen.ToSnakeCase(t.Type)),
			KeyType:      keyTypes[t.Type],
			TenantScoped: t.TenantScoped,
			AuditChain:   t.AuditChain,
			TableName:    t.Name,
		}
		if t.TenantScoped {
			info.HasTenancy = true
		}
		var tableStateMachines []string
		if td := schema.Types[t.Type]; td != nil {
			typed.Doc = codegen.DocText(td.Description, td.Comment)
			typed.ReadOnly, typed.ReleasedOf = td.ReleasedOf != "", td.ReleasedOf
			typed.LiveRoot = t.LiveRoot != ""
			if opts.ConformanceTrace && len(td.StateMachines) > 0 {
				for _, sm := range td.StateMachines {
					if sm != nil && sm.Field != "" {
						tableStateMachines = append(tableStateMachines, sm.Field)
					}
				}
			}
		}
		table := ormTable{
			Name:  t.Type,
			Table: t.Quoted,
			Key:   t.KeyField,
			// The released rows of a soft-deletable root (D139) read as a
			// soft-deletable table's: the runtime holds each read to the
			// statements' live condition, which leaves out the rows of a
			// soft-deleted root, and the repository writes nothing.
			SoftDelete:    t.SoftDelete || t.LiveRoot != "",
			TenantScoped:  t.TenantScoped,
			TenantColumn:  t.TenantColumn,
			StateMachines: tableStateMachines,
			UniqueKeys:    map[string]ormUniqueKey{},
			Access:        t.Access,
		}
		table.Audience = ormAudienceOf(t.Audience)
		if t.Search {
			table.Search = t.SearchColumn
		}
		if schema.SearchesEnvironment() && schema.Types[t.Type] == schema.AccessGrantsTable() {
			if searchables := schema.SearchableTables(); len(searchables) > 0 && searchables[0].Searchable != nil {
				table.SearchQueue = searchables[0].Searchable.Queue
			}
		}
		for _, fence := range t.Fences {
			table.Fences = append(table.Fences, ormFence{
				Field:      fence.Field,
				Column:     fence.Column,
				Covers:     fence.Covers,
				Bump:       fence.Bump,
				Constraint: fence.Constraint,
			})
		}
		for _, check := range t.Checks {
			table.Checks = append(table.Checks, ormRowCheck(check))
		}
		table.Linked = sqlutil.LinkedMembers(tables, t)
		var behaviors *ormBehaviors
		// The owned fields a behavior narrows to an enum (a Workflow's
		// state, a Reconcile's observed state, a Pool member's
		// availability, Payments' and Holds' state) are that enum on the row
		// and its filter (D104), as TypeScript's repositories type them as
		// its literals.
		stateFields := map[string]string{}
		if layout != nil && layout.Types[t.Type] != nil {
			l := layout.Types[t.Type]
			behaviors = &ormBehaviors{Owned: []string{}, NoUpsert: l.Deadlines != nil}
			for _, use := range l.Uses {
				// A create that writes a sub-table's or a shared table's
				// rows (Numbering's counts, D103's step 4), or another
				// table's (Blueprint's children, D149), is no upsert's
				// insert.
				if len(use.Tables) > 0 || len(use.Shared) > 0 || registry.TableCreatesRows(use.Behavior) {
					behaviors.NoUpsert = true
				}
				if declaration, ok := registryBehavior(opts.Registry, use.Behavior); ok && len(declaration.CreateParamsSchema) > 0 {
					member := use.Member
					if member == "" {
						member = use.ID
					}
					if behaviors.Creates == nil {
						behaviors.Creates = map[string]string{}
					}
					behaviors.Creates[member] = use.ID
				}
				if use.Behavior == "Revisions" && t.Audience != nil && (t.Audience.Parent != nil || t.Audience.Sharing != nil) {
					behaviors.Proposals = use.Member
					if behaviors.Proposals == "" {
						behaviors.Proposals = use.ID
					}
				}
				for _, op := range use.Operations {
					if op.Level != "" {
						member := use.Member
						if member == "" {
							member = use.ID
						}
						if behaviors.Levels == nil {
							behaviors.Levels = map[string]map[string]string{}
						}
						if behaviors.Levels[member] == nil {
							behaviors.Levels[member] = map[string]string{}
						}
						behaviors.Levels[member][op.Name] = op.Level
					}
					if op.AnswersRow != "" {
						behaviors.Answers = append(behaviors.Answers, ormAnsweredRow{Member: use.Member, Operation: op.Name, Row: op.AnswersRow})
					}
					// An operation that asks to read the row may write beside
					// it (Comments' markRead, Tree's copy, #1360).
					if op.Table || op.Writes && op.Asks != "read" {
						continue
					}
					member := use.Member
					if member == "" {
						member = use.ID
					}
					if behaviors.Reads == nil {
						behaviors.Reads = map[string][]string{}
					}
					behaviors.Reads[member] = append(behaviors.Reads[member], op.Name)
				}
			}
			typed.Behaviors, typed.Deadlines, info.Rules = true, l.Deadlines != nil, true
			info.RulesTables = append(info.RulesTables, t.Type)
			if ops, ok := operations[t.Type]; ok {
				typed.Uses = ormUses(typed, ops)
				info.OperationStructs = append(info.OperationStructs, ops.Structs...)
				info.OperationEnums = append(info.OperationEnums, ops.Enums...)
				// An enum the narrowing writes in place (Payments' and
				// Holds' state) is no operation's, so orm.rs declares it
				// beside them.
				for _, field := range behaviortypes.SortedKeys(fieldEnums[t.Type]) {
					enum := fieldEnums[t.Type][field]
					if !slices.ContainsFunc(info.OperationEnums, func(e behaviortypes.Enum) bool { return e.Name == enum.Name }) {
						info.OperationEnums = append(info.OperationEnums, enum)
					}
					stateFields[field] = enum.Name
				}
			}
		}
		table.Behaviors = behaviors
		if seats := sqlutil.SeatsOf(schema, schema.Types[t.Type]); seats != nil {
			byName := make(map[string]ormSeat, len(seats.Seats))
			for _, s := range seats.Seats {
				byName[s.Name] = ormSeat{FromField: s.FromField}
			}
			table.Seats = &ormSeats{
				Table:         seats.Table,
				RowColumn:     seats.RowColumn,
				SeatColumn:    seats.SeatColumn,
				SubjectColumn: seats.SubjectColumn,
				Seats:         byName,
			}
		}
		for _, c := range t.Columns {
			column, member, err := rustORMColumn(c, types[t.Type], uuidType, keyTypes, sqlutil.DDLPolicyOf(opts.Naming.OrDefault()))
			if err != nil {
				return nil, fmt.Errorf("rustgen: table %s: %w", t.Type, err)
			}
			column.Link = sqlutil.LinkMembersOf(tables, t, &c)
			if c.Def != nil && c.Def.Owned() && !c.IsArray() {
				if stateEnum := stateFields[c.Field]; stateEnum != "" {
					member.Type = stateEnum
				}
			}
			table.Columns = append(table.Columns, column)
			if behaviors != nil && c.Def.Owned() {
				behaviors.Owned = append(behaviors.Owned, column.Name)
			}
			typed.add(c, column, member)
		}
		for _, rel := range t.ToOne {
			if owned[rel.Target] {
				continue
			}
			table.Relations = append(table.Relations, ormRelation{Field: rel.Field, Target: rel.Target, Probe: rel.Probe})
			typed.Filter = append(typed.Filter, ORMMember{
				Name:     toRustFieldName(rel.Field),
				Rename:   renameOf(rel.Field),
				Type:     "Box<" + rel.Target + "Filter>",
				Doc:      fmt.Sprintf("The rows whose %s is among the %s rows the filter finds (D90).", rel.Field, rel.Target),
				Optional: true,
			})
		}
		for _, many := range t.ToMany {
			if owned[many.Source] {
				continue
			}
			entry := ormMany{Name: many.Name, Target: many.Source}
			if many.Join != nil {
				entry.Join = &ormManyJoin{
					Table:        many.Join.QuotedTable,
					OwnerColumn:  many.Join.OwnerColumn,
					TargetColumn: many.Join.TargetColumn,
					TenantScoped: many.Join.TenantScoped,
					Pairs:        many.Join.Pairs,
					Probe:        many.Join.Probe,
				}
				typed.Filter = append(typed.Filter, ORMMember{
					Name:     toRustFieldName(many.Name),
					Rename:   renameOf(many.Name),
					Type:     "Box<" + many.Source + "Filter>",
					Doc:      fmt.Sprintf("The rows linked through %s to any live %s row the filter finds (D107).", many.Join.QuotedTable, many.Source),
					Optional: true,
				})
				postgres.ManyLimit = sqlutil.ManyLimit
				sqlite.ManyLimit = sqlutil.ManyLimit
			} else {
				entry.Column = many.Field + "Id"
			}
			table.Many = append(table.Many, entry)
		}
		for _, ref := range t.ReferencedBy {
			if owned[ref.Source] {
				continue
			}
			probe := sqlutil.ReferenceProbeOf(t, ref)
			member := strings.ToLower(ref.Filter[:1]) + ref.Filter[1:]
			table.ReferencedBy = append(table.ReferencedBy, ormReference{Filter: member, Probe: probe.Probe, Live: probe.Live})
			typed.Filter = append(typed.Filter, ORMMember{
				Name:     toRustFieldName(member),
				Rename:   renameOf(member),
				Type:     "orm::ReferencedBy",
				Doc:      fmt.Sprintf("The rows some %s row's %s points at, or those none does.", ref.Source, ref.Field),
				Optional: true,
			})
		}
		if t.Search {
			typed.Filter = append(typed.Filter, ORMMember{Name: "search_text", Rename: "searchText", Type: "String", Doc: "The rows whose search fields hold each word of the text, in any case (D62).", Optional: true})
		}
		typed.Filter = append(typed.Filter,
			ORMMember{Name: "all_of", Rename: "allOf", Type: "Vec<" + t.Type + "Filter>", Doc: "The rows every one of the filters finds, beside the other members (D99).", EmptyList: true},
			ORMMember{Name: "any_of", Rename: "anyOf", Type: "Vec<" + t.Type + "Filter>", Doc: "The rows any of the filters finds, beside the other members (D90); a filter of no member keeps every row.", EmptyList: true},
			ORMMember{Name: "not", Type: "Box<" + t.Type + "Filter>", Doc: "The rows the filter does not find, beside the other members (#811), a row on which it compares a null among them; a filter of no member keeps no row.", Optional: true},
		)
		// The key's members, for an update that names who made it.
		if c := t.AuditColumn(sqlutil.AuditUpdatedBy); c != nil && !typed.ReadOnly {
			typed.Update = append(typed.Update, ORMMember{Name: toRustFieldName(c.Field), Rename: renameOf(c.Field), Type: uuidType, Doc: "Who made the update, the acting user unless set.", Optional: true})
		}

		onPostgres, onSQLite := table, table
		if t.HistoryActor != "" {
			onPostgres.HistoryActor = true
			postgres.HistoryActorCTE = sqlutil.HistoryActorCTE(opts.Naming.HistoryActorSetting)
			postgres.ClearHistoryActor = sqlutil.ClearHistoryActor(opts.Naming.HistoryActorSetting)
		}
		onPostgres.Statements = tableStatements(sqlutil.TableStatementsOf(t).AllStatements())
		onPostgres.TableOrder = ormOrderTerms(t.TableOrderSQL())
		if t.Access == sqlutil.AccessTeamMembers {
			if onPostgres.Teams, err = sqlutil.TeamsSQL(*t); err != nil {
				return nil, err
			}
			if onSQLite.Teams, err = sqlutil.SQLiteTeamsSQL(*t); err != nil {
				return nil, err
			}
		}
		mergeable := false
		if td := schema.Types[t.Type]; td != nil && td.Mergeable {
			mergeable = true
			info.Mergeable = true
			plan, err := sqlutil.MergePlanOf(schema, tables, t.Type)
			if err != nil {
				return nil, err
			}
			onPostgres.Merge = ormMergeOf(plan, tables, layout)
		}
		if onPostgres.Calendar, err = definitions.CalendarSources(schema.Types[t.Type]); err != nil {
			return nil, err
		}
		if onPostgres.Searchable, err = definitions.Searchable(schema.Types[t.Type]); err != nil {
			return nil, err
		}
		info.Calendar = info.Calendar || len(onPostgres.Calendar) > 0
		info.Searchable = info.Searchable || onPostgres.Searchable != nil
		onPostgres.Events = eventsOfTable(schema.Types[t.Type])
		onPostgres.Notifier = notifierOfTable(schema.Types[t.Type])
		info.Notifications = info.Notifications || len(onPostgres.Events) > 0 || onPostgres.Notifier != ""
		onPostgres.Party, onPostgres.Conversations, onPostgres.Agents = partiesOfTable(schema.Types[t.Type])
		info.Parties = info.Parties || onPostgres.Party != nil || onPostgres.Conversations != ""
		info.Agents = info.Agents || onPostgres.Agents != ""
		for _, k := range t.UniqueKeys {
			onPostgres.UniqueKeys[k.Name] = ormUniqueKey{Conflict: k.Conflict, Keep: k.Keep, Rows: k.Rows, Held: k.Held, Expression: k.Expression, Batch: k.Batch()}
		}
		postgres.Tables = append(postgres.Tables, onPostgres)
		if opts.SQLite {
			onSQLite.UniqueKeys = map[string]ormUniqueKey{}
			if reason := sqlutil.SQLiteTableRefusal(t); reason != "" {
				onSQLite.Unsupported = reason
				onSQLite.Statements = orderedStrings{}
				info.SQLiteRefused = append(info.SQLiteRefused, ORMRefusal{Type: t.Type, Reason: reason})
			} else {
				onSQLite.Statements = tableStatements(sqlutil.SQLiteTableStatementsOf(t).AllStatements())
				onSQLite.TableOrder = ormOrderTerms(t.SQLiteTableOrderSQL())
				// A vector, or a list of them, is the JSON text of its
				// numbers on SQLite (#662): the column's JSON, on this
				// dialect's copy of the columns alone.
				vectors := map[string]bool{}
				for _, c := range t.Columns {
					if c.Class.Vector && !c.Encrypted {
						vectors[c.Field] = true
					}
				}
				if len(vectors) > 0 {
					onSQLite.Columns = slices.Clone(onSQLite.Columns)
					for i := range onSQLite.Columns {
						if vectors[onSQLite.Columns[i].Name] {
							onSQLite.Columns[i].JSON, onSQLite.Columns[i].List = true, false
						}
					}
				}
				// resolve_audience runs the statement in SQLite's words
				// (#734).
				if a := onSQLite.Audience; a != nil && a.Resolve != "" {
					audience := *a
					audience.Resolve = t.Audience.SQLiteResolve
					onSQLite.Audience = &audience
				}
				if mergeable {
					plan, err := sqlutil.SQLiteMergePlanOf(schema, tables, t.Type)
					if err != nil {
						return nil, err
					}
					onSQLite.Merge = ormMergeOf(plan, tables, layout)
				}
				for _, k := range t.UniqueKeys {
					k = k.SQLite()
					onSQLite.UniqueKeys[k.Name] = ormUniqueKey{Conflict: k.Conflict, Keep: k.Keep, Rows: k.Rows, Held: k.Held, Expression: k.Expression, Batch: k.Batch()}
				}
				// The calendar and search read the same tables on SQLite
				// (#615), the search's words in the FTS5 table beside the
				// index (D186).
				onSQLite.Calendar = onPostgres.Calendar
				body, err := sqlutil.SearchBody(schema.Types[t.Type], t, true)
				if err != nil {
					return nil, err
				}
				onSQLite.Searchable = onPostgres.Searchable.SQLite(body, ormdef.Rust)
				// The notifier (D153), the parties, the inbound path and
				// conversations (D157) and the agent orchestration (D158)
				// read the same tables on SQLite (#618).
				onSQLite.Events = onPostgres.Events
				onSQLite.Notifier = onPostgres.Notifier
				onSQLite.Party, onSQLite.Conversations, onSQLite.Agents = onPostgres.Party, onPostgres.Conversations, onPostgres.Agents
			}
			sqlite.Tables = append(sqlite.Tables, onSQLite)
		}
		info.Tables = append(info.Tables, typed)
	}
	if err := rustORMViews(schema, opts, info, &postgres, &sqlite, projections, uuidType, keyTypes); err != nil {
		return nil, err
	}
	if err := annotateORMVariantRows(info, schema, opts.Dependencies); err != nil {
		return nil, err
	}
	if err := rustORMQueries(schema, opts, info, &postgres, &sqlite, types); err != nil {
		return nil, err
	}
	qualifyShadowedORMTypes(info, output)
	if postgres.EnvironmentSearch, err = definitions.EnvironmentSearch(); err != nil {
		return nil, err
	}
	info.EnvironmentSearch = postgres.EnvironmentSearch != nil
	if len(info.Tables) == 0 && len(info.Queries) == 0 && postgres.EnvironmentSearch == nil {
		return nil, nil
	}
	repository := map[string]bool{}
	for _, t := range info.Tables {
		repository[t.Type] = true
	}
	if postgres.Share, err = sharedesc.Of(schema); err != nil {
		return nil, err
	}
	postgres.People = peopleOf(schema, postgres.Share != nil)
	sqlite.Share, sqlite.People = postgres.Share, postgres.People
	if postgres.References, postgres.Attachments, err = rowFeaturesOf(definitions, repository); err != nil {
		return nil, err
	}
	info.References, info.Attachments = postgres.References != nil, postgres.Attachments != nil
	if opts.SQLite {
		// On SQLite too (#611): the sub-tables, columns and triggers are
		// the same, and a reference may point at a table with a
		// repository there.
		onSQLite := map[string]bool{}
		for name := range repository {
			onSQLite[name] = true
		}
		for _, refused := range info.SQLiteRefused {
			delete(onSQLite, refused.Type)
		}
		if sqlite.References, sqlite.Attachments, err = rowFeaturesOf(definitions, onSQLite); err != nil {
			return nil, err
		}
	}
	if info.Rules {
		encoded, err := json.MarshalIndent(layout, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("rustgen: the behaviors' layout of %s: %w", schema.Name, err)
		}
		info.RulesLayout = rustutil.RawString(string(encoded))
	}
	if info.Postgres, err = definitionLiteral(postgres); err != nil {
		return nil, err
	}
	if opts.SQLite {
		if info.SQLite, err = definitionLiteral(sqlite); err != nil {
			return nil, err
		}
	}
	return info, nil
}

// rustORMViews appends each keyed projection of schema as a read-only table
// repository in info and the dialect definitions (D90, D116), mirroring
// tsgen's ormViews.
func rustORMViews(
	schema *ir.Schema,
	opts Options,
	info *ORMInfo,
	postgres, sqlite *ormDefinition,
	projections []TypeInfo,
	uuidType string,
	keyTypes map[string]string,
) error {
	views, err := sqlutil.ViewsOf(schema, opts.Dependencies)
	if err != nil {
		return err
	}
	if len(views) == 0 {
		return nil
	}
	projTypes := make(map[string]*TypeInfo, len(projections))
	for i := range projections {
		projTypes[projections[i].Name] = &projections[i]
	}
	takenTypes := map[string]string{}
	takenFns := map[string]string{}
	for _, t := range info.Tables {
		for _, suffix := range []string{"Row", "Create", "Update", "Filter", "Repository"} {
			takenTypes[t.Type+suffix] = t.Type
		}
		takenFns[t.Fn] = t.Type
	}
	policy := sqlutil.DDLPolicyOf(opts.Naming.OrDefault())
	for i := range views {
		v := &views[i]
		fn := rustutil.EscapeKeyword(codegen.ToSnakeCase(v.Type))
		for _, name := range []string{v.Type + "Row", v.Type + "Filter", v.Type + "Repository"} {
			if owner, ok := takenTypes[name]; ok {
				return fmt.Errorf("rustgen: the projection %s would declare %s, which the table %s's repository declares; rename the projection", v.Type, name, owner)
			}
		}
		if owner, ok := takenFns[fn]; ok {
			return fmt.Errorf("rustgen: the repository of projection %s would open by %s, which %s's repository takes; rename the projection", v.Type, fn, owner)
		}
		if slices.Contains(repositoriesMethods, fn) || (info.HasTenancy && slices.Contains(repositoriesTenantMethods, fn)) {
			return fmt.Errorf("rustgen: the repository of projection %s would open by %s, which the repositories hold themselves; rename the projection", v.Type, fn)
		}
		typed := ORMTable{
			Type:         v.Type,
			Fn:           fn,
			ReadOnly:     true,
			Projection:   true,
			Materialized: v.Materialized,
			TenantScoped: v.TenantScoped,
		}
		if v.TenantScoped {
			info.HasTenancy = true
		}
		var pool string
		if td := schema.Types[v.Type]; td != nil {
			typed.Doc = codegen.DocText(td.Description, td.Comment)
			if td.Projection != nil {
				typed.Relation = td.Projection.Relation()
				pool = td.Projection.Pool
			}
		}
		table := ormTable{
			Name:         v.Type,
			Table:        v.Quoted,
			Key:          v.KeyField,
			Materialized: v.Materialized,
			TenantScoped: v.TenantScoped,
			TenantColumn: v.TenantColumn,
		}
		table.Audience = ormAudienceOf(v.Audience)
		if v.Search {
			table.Search = v.SearchColumn
			table.SearchProbe = v.SearchProbe
		}
		for _, c := range v.Columns {
			column, member, err := rustORMColumn(c, projTypes[v.Type], uuidType, keyTypes, policy)
			if err != nil {
				return fmt.Errorf("rustgen: projection %s: %w", v.Type, err)
			}
			if c.Key {
				typed.KeyType = member.Type
			}
			table.Columns = append(table.Columns, column)
			typed.add(c, column, member)
		}
		if v.Search {
			typed.Filter = append(typed.Filter, ORMMember{
				Name:     "search_text",
				Rename:   "searchText",
				Type:     "String",
				Doc:      "The rows whose search fields hold each word of the text, in any case (D62).",
				Optional: true,
			})
		}
		typed.Filter = append(typed.Filter,
			ORMMember{Name: "all_of", Rename: "allOf", Type: "Vec<" + v.Type + "Filter>", Doc: "The rows every one of the filters finds, beside the other members (D99).", EmptyList: true},
			ORMMember{Name: "any_of", Rename: "anyOf", Type: "Vec<" + v.Type + "Filter>", Doc: "The rows any of the filters finds, beside the other members (D90); a filter of no member keeps every row.", EmptyList: true},
		)

		onPostgres, onSQLite := table, table
		onPostgres.Statements = tableStatements(sqlutil.TableStatementsOf(v).AllStatements())
		postgres.Tables = append(postgres.Tables, onPostgres)
		if opts.SQLite {
			var reason string
			if v.Materialized {
				reason = fmt.Sprintf("its view %s is materialized, which SQLite does not hold", typed.Relation)
			} else if pool != "" {
				reason = fmt.Sprintf("its view %s sits in schema %s, which SQLite does not hold", typed.Relation, pool)
			} else {
				reason = sqlutil.SQLiteTableRefusal(v)
			}
			if reason != "" {
				onSQLite.Unsupported = reason
				onSQLite.Statements = orderedStrings{}
				info.SQLiteRefused = append(info.SQLiteRefused, ORMRefusal{Type: v.Type, Reason: reason})
			} else {
				onSQLite.Statements = tableStatements(sqlutil.SQLiteTableStatementsOf(v).AllStatements())
			}
			sqlite.Tables = append(sqlite.Tables, onSQLite)
		}
		for _, suffix := range []string{"Row", "Filter", "Repository"} {
			takenTypes[v.Type+suffix] = v.Type
		}
		takenFns[fn] = v.Type
		info.Tables = append(info.Tables, typed)
	}
	return nil
}

// annotateORMVariantRows gives each table or projection row that holds a
// variant field (D149) a wire struct and TryFrom conversion, mirroring
// annotateVariantTypes in types.rs so <Type>Row decodes each variant column
// through <Union>::from_variant using its discriminator sibling.
func annotateORMVariantRows(info *ORMInfo, schema *ir.Schema, dependencies map[string]*ir.Schema) error {
	for i := range info.Tables {
		t := &info.Tables[i]
		td := schema.Types[t.Type]
		if td == nil {
			continue
		}
		variants, err := codegen.VariantFieldsOf(td, schema, dependencies)
		if err != nil {
			return fmt.Errorf("rustgen: %w", err)
		}
		if len(variants) == 0 {
			continue
		}
		byWireName := make(map[string]ORMMember, len(t.Row))
		for _, m := range t.Row {
			wire := m.Rename
			if wire == "" {
				wire = strings.TrimPrefix(m.Name, "r#")
			}
			byWireName[wire] = m
		}
		byField := make(map[string]RustVariant, len(variants))
		for _, v := range variants {
			fieldMember, okField := byWireName[v.Field.Name]
			byMember, okBy := byWireName[v.By.Name]
			if !okField || !okBy {
				continue
			}
			rv := RustVariant{
				Field:    fieldMember.Name,
				By:       byMember.Name,
				Union:    v.Union.Name,
				Required: !strings.HasPrefix(fieldMember.Type, "Option<"),
			}
			t.RowVariants = append(t.RowVariants, rv)
			byField[fieldMember.Name] = rv
		}
		if len(t.RowVariants) == 0 {
			continue
		}
		info.HasVariants = true
		t.RowWireName = t.Type + "RowWire"
		t.RowWire = make([]ORMMember, 0, len(t.Row))
		for _, m := range t.Row {
			wireMember := m
			if rv, ok := byField[m.Name]; ok {
				if rv.Required {
					wireMember.Type = "serde_json::Value"
				} else {
					wireMember.Type = "Option<serde_json::Value>"
				}
			}
			t.RowWire = append(t.RowWire, wireMember)
		}
	}
	return nil
}

// definitionLiteral is a definition as the Rust raw string literal a
// constant of orm.rs holds: indented, with no HTML escapes, since its
// statements compare with `<` and `>`.
func definitionLiteral(d ormDefinition) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(d); err != nil {
		return "", fmt.Errorf("rustgen: encode the ORM's definition on %s: %w", d.Dialect, err)
	}
	return rustutil.RawString(strings.TrimSuffix(buf.String(), "\n")), nil
}

// fieldInfoOf is the field of info named name, or nil.
func fieldInfoOf(info *TypeInfo, name string) *FieldInfo {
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

// baseType is the Rust type of a field's value: its type without the
// Option a field that may be absent wraps it in.
func baseType(f *FieldInfo) string {
	if f == nil {
		return ""
	}
	if !f.Required {
		if inner, ok := strings.CutPrefix(f.RustType, "Option<"); ok {
			return strings.TrimSuffix(inner, ">")
		}
	}
	return f.RustType
}

// writtenDefault is the JSON of the schema default a create writes for
// column c because the DDL leaves it out under policy: a Default<T, V>
// whose column the core's DDL would give V (sqlutil.ColumnDefault) and
// the policy does not. ok is false for every other column.
func writtenDefault(c sqlutil.ColumnModel, policy sqlutil.DDLPolicy) (json.RawMessage, bool) {
	if c.Def == nil || c.Default == nil || c.DefaultsToNow() {
		return nil, false
	}
	if _, core := sqlutil.ColumnDefault(c.Def, c.Type, c.Scalar, c.JSONKind); !core {
		return nil, false
	}
	if _, carried := policy.ColumnDefault(c.Def, c.Type, c.Scalar, c.JSONKind); carried {
		return nil, false
	}
	if sqlutil.IsTextType(c.Type) {
		text, err := json.Marshal(*c.Default)
		return text, err == nil
	}
	// A boolean, a number, a list or a map, which ColumnDefault takes only as
	// JSON writes it.
	literal := json.RawMessage(*c.Default)
	return literal, json.Valid(literal)
}

// renameOf is the serde rename of the member name, or "" when its Rust
// field is the member already.
func renameOf(member string) string {
	if strings.TrimPrefix(toRustFieldName(member), "r#") == member {
		return ""
	}
	return member
}

// rustORMColumn is the column c as the definition describes it, and the
// member of its row's type: its Rust field, its JSON member and its type.
// policy is the naming file's [sql] table, which says whether the column
// carries its schema default.
func rustORMColumn(c sqlutil.ColumnModel, info *TypeInfo, uuidType string, keyTypes map[string]string, policy sqlutil.DDLPolicy) (ormColumn, ORMMember, error) {
	cl := c.Class
	column := ormColumn{
		Name:      c.Field,
		Column:    c.Quoted,
		Field:     c.Field,
		Qualified: c.Qualified,
		JSON:      cl.JSON,
		List:      cl.List || (cl.AnyJSON && c.IsArray() && !cl.JSON),
		UUID:      cl.UUIDLike && !cl.JSON,
		Timestamp: cl.DateTimeLike && !cl.JSON,
		Date:      cl.DateLike && !cl.DateTimeLike && !cl.JSON,
		Numeric:   strings.HasPrefix(strings.ToUpper(cl.SQLType), "NUMERIC") || strings.HasPrefix(strings.ToUpper(cl.SQLType), "DECIMAL"),
		Point:     cl.Point,
		Interval:  cl.Interval,
		Boolean:   cl.BoolLike && !cl.JSON,
		Binary:    cl.Binary || sqlutil.IsBinaryType(c.SQLType()),
		Key:       c.Key,
		// A field with a schema default is one the database fills too: its
		// column carries the default, which an insert that leaves the
		// member unset takes, as the Go ORM's does.
		Auto:                c.AutoGenerated || c.DefaultsToNow() || c.Default != nil,
		UUIDVersion:         c.UUIDVersion,
		Required:            c.Required,
		Internal:            c.Internal,
		Encrypted:           c.Encrypted,
		EncryptedTag:        c.EncryptedTypeTag,
		BlindIndexColumn:    c.BlindIndexQuoted,
		BlindIndexQualified: c.BlindIndexQualified,
		Audit:               c.Audit,
		Relation:            c.Relation,
		Filter:              sqlutil.FilterOps(c.Filter),
		Sortable:            c.Sortable,
	}
	// An Encrypted<T> column is always stored as a TEXT envelope (D85, #661),
	// so the DB-layer column codec reads it as plain text before fieldcrypt
	// opens (and, for v2 typed envelopes, JSON-decodes) it.
	if column.Encrypted {
		column.JSON = false
		column.List = false
		column.UUID = false
		column.Timestamp = false
		column.Date = false
		column.Numeric = false
		column.Point = false
		column.Interval = false
		column.Boolean = false
	}
	// A list of a JSON scalar is a list each element of which is JSON.
	if !column.Encrypted && cl.AnyJSON && c.IsArray() && !cl.JSON {
		column.JSON = true
	}
	if column.JSON {
		column.JSONKind = string(c.JSONKind)
	}
	// An unset enum's default is written by the insert, as the Go ORM
	// writes it; any other default is the column's own.
	if c.EnumDefault != "" {
		text, err := json.Marshal(c.EnumDefault)
		if err != nil {
			return column, ORMMember{}, err
		}
		column.Default = text
	} else if literal, ok := writtenDefault(c, policy); ok {
		// The naming file's column_defaults is "off": the column carries
		// no DEFAULT, so the create writes the schema's, as an enum's.
		column.Auto = c.AutoGenerated
		column.Default = literal
	}
	// A write of a document is held to the field's JSON Schema (#1348).
	if c.Def.IsRichText() {
		column.RichText = json.RawMessage(c.Def.RichTextSpecJSON())
	}
	member := ORMMember{Doc: ""}
	switch {
	case c.Relation != "":
		column.Name = c.Field + "Id"
		member.Type = keyTypes[c.Relation]
		if member.Type == "" {
			member.Type = uuidType
		}
		if member.Type == "" {
			member.Type = "String"
		}
	case c.Def == nil && c.Key:
		// The key the generator adds: the schema's UUID, or its text in
		// a schema that names none.
		member.Type = uuidType
		if member.Type == "" {
			member.Type = "String"
		}
	case c.Def == nil:
		member.Type = "i64"
	default:
		f := fieldInfoOf(info, c.Field)
		member.Type = baseType(f)
		if f != nil {
			member.Doc = f.Doc
		}
	}
	if member.Type == "" {
		return column, member, fmt.Errorf("column %s has no Rust type", c.Name)
	}
	member.Name = toRustFieldName(column.Name)
	member.Rename = renameOf(column.Name)
	return column, member, nil
}

// add gives the table's types the member of column c.
func (t *ORMTable) add(c sqlutil.ColumnModel, column ormColumn, member ORMMember) {
	nullable := !c.Required && !c.Key && !c.AutoGenerated
	row := member
	if nullable {
		row.Type = "Option<" + member.Type + ">"
		row.Default = true
	}
	// _version reads as 0 from a row that holds none.
	if c.Internal {
		row.Default = true
	}
	t.Row = append(t.Row, row)

	// A table the repositories only read has no create and no update
	// (D139).
	owned := c.Def.Owned()
	// A value a create gives (D147: Aliased's name) is the create's, which
	// the core hands the behavior; no update sets it.
	insertable := !c.Internal && c.Audit == "" && (!owned || c.Def.GivenAtCreate()) && !t.ReadOnly
	if insertable {
		create := member
		create.Optional = !c.Required || column.Auto || c.Key || len(column.Default) > 0
		t.Create = append(t.Create, create)
	}
	if !c.Key && c.Audit == "" && !c.Internal && !owned && !t.ReadOnly {
		update := member
		update.Optional = true
		if nullable {
			update.Type = "Option<" + member.Type + ">"
			update.Doc = strings.TrimSpace(member.Doc + " `Some(None)` sets the column NULL.")
		}
		idList := c.IsIDList()
		base := strings.TrimPrefix(member.Name, "r#")
		if idList {
			update.ListDeltaAdd = base + "_add"
			update.ListDeltaRemove = base + "_remove"
			update.ListDeltaMax = base + "_max"
		}
		t.Update = append(t.Update, update)
		if idList {
			t.Update = append(t.Update,
				ORMMember{
					Name:             base + "_add",
					Type:             member.Type,
					Doc:              fmt.Sprintf("Entries to append to `%s` if not already present, preserving order (#814). Cannot be set alongside `%s`.", c.Name, member.Name),
					Optional:         true,
					ListDeltaSibling: true,
				},
				ORMMember{
					Name:             base + "_remove",
					Type:             member.Type,
					Doc:              fmt.Sprintf("Entries to remove from `%s` if present (#814). Cannot be set alongside `%s`.", c.Name, member.Name),
					Optional:         true,
					ListDeltaSibling: true,
				},
				ORMMember{
					Name:             base + "_max",
					Type:             "usize",
					Doc:              fmt.Sprintf("Maximum resulting length of `%s` when adding new entries via `%s_add` (#814).", c.Name, base),
					Optional:         true,
					ListDeltaSibling: true,
				},
			)
		}
	}
	if filter := rustFilterType(c.Filter, member.Type); filter != "" {
		t.Filter = append(t.Filter, ORMMember{Name: member.Name, Rename: member.Rename, Type: filter, Optional: true})
	}
}

// rustFilterType is the runtime's filter of a column of kind whose values
// are of type t, or "" for a column the filter does not hold.
func rustFilterType(kind sqlutil.FilterKind, t string) string {
	switch kind {
	case sqlutil.FilterUUID, sqlutil.FilterJSON, sqlutil.FilterBool, sqlutil.FilterPoint:
		return "orm::Equals<" + t + ">"
	case sqlutil.FilterString:
		return "orm::Text<" + t + ">"
	case sqlutil.FilterInt, sqlutil.FilterFloat, sqlutil.FilterDecimal, sqlutil.FilterDateTime, sqlutil.FilterDate, sqlutil.FilterLocalDateTime, sqlutil.FilterDuration:
		return "orm::Ordered<" + t + ">"
	case sqlutil.FilterBlindIndex:
		return "orm::BlindIndex<" + t + ">"
	}
	if kind.IsList() {
		if elem, ok := strings.CutPrefix(t, "Vec<"); ok && strings.HasSuffix(elem, ">") {
			return "orm::List<" + strings.TrimSuffix(elem, ">") + ">"
		}
		return "orm::List<" + t + ">"
	}
	return ""
}

// ormUses are the uses of table's behaviors that have operations, as
// orm.rs types them from ops: a struct per use, opened by the
// repositories' method <table>_<member>, with a method per operation.
func ormUses(table ORMTable, ops behaviortypes.TableOperations) []ORMUse {
	var out []ORMUse
	for _, use := range ops.Uses {
		member := strings.TrimPrefix(toRustFieldName(use.Member), "r#")
		u := ORMUse{
			Struct: use.Base + "Operations",
			Fn:     codegen.ToSnakeCase(table.Type) + "_" + member,
			Member: use.Member,
			Doc: fmt.Sprintf("The operations of `%s`'s `%s`, %s (D103), each run through the behaviors' core in the transaction the repositories were opened over: on the row whose key it takes, or on the table as a whole (D104).",
				table.Type, use.Member, behaviortypes.An(use.Behavior)),
		}
		if !use.Anchored {
			u.Doc = fmt.Sprintf("The operations of the %s `%s` implements, under `%s` (D103), each run through the behaviors' core in the transaction the repositories were opened over: on the row whose key it takes, or on the table as a whole (D104).",
				use.Behavior, table.Type, use.Member)
		}
		for _, op := range use.Operations {
			doc := strings.Join(strings.Fields(op.Doc), " ")
			switch {
			case doc != "":
			case op.Table:
				doc = fmt.Sprintf("Runs the operation %s on the table as a whole, as a command without a row (D104).", op.Name)
			default:
				doc = fmt.Sprintf("Runs the operation %s on the row whose key is `key`.", op.Name)
			}
			u.Operations = append(u.Operations, ORMOperation{
				Name:   op.Name,
				Fn:     toRustFieldName(op.Name),
				Doc:    doc,
				Params: rustOperationType(op.Params, true),
				Result: rustOperationType(op.Result, true),
				Table:  op.Table,
			})
		}
		if len(use.View) > 0 {
			u.View, u.ViewFields = true, "`"+strings.Join(use.View, "`, `")+"`"
		}
		out = append(out, u)
	}
	return out
}

// ORMDeadlines reports whether a table of the crate composes behaviors that
// arm deadlines (#622), so the core's binding runs deadlines through the core.
func (o *ModuleOutput) ORMDeadlines() bool {
	if o.ORM == nil {
		return false
	}
	for _, table := range o.ORM.Tables {
		if table.Deadlines {
			return true
		}
	}
	return false
}

// ORMViews reports whether a table of the crate has a use with a view
// (#713), so the core's binding reads rows through the core as the caller.
func (o *ModuleOutput) ORMViews() bool {
	if o.ORM == nil {
		return false
	}
	for _, table := range o.ORM.Tables {
		for _, use := range table.Uses {
			if use.View {
				return true
			}
		}
	}
	return false
}

// ORMOperationExample is a call of the first operation on a row of the
// first use of the first table with one, as orm.rs's doc shows one:
// orm.order_status()?.transition(&key, &params, &options); "" for a crate
// with none.
func (o *ModuleOutput) ORMOperationExample() string {
	if o.ORM == nil {
		return ""
	}
	for _, table := range o.ORM.Tables {
		for _, use := range table.Uses {
			for _, op := range use.Operations {
				if !op.Table {
					return fmt.Sprintf("orm.%s()?.%s(&key, &params, &options)", use.Fn, op.Fn)
				}
			}
		}
	}
	return ""
}

// repositoriesMethods are the methods a dialect's generated Repositories
// holds whatever its tables, which a use's method may not take.
var repositoriesMethods = []string{"new", "acting", "as_system", "with_keys", "with_rules", "with_caller", "with_trace", "untyped"}

// repositoriesTenantMethods are the additional methods emitted on Repositories
// when multi-tenancy is enabled (#923).
var repositoriesTenantMethods = []string{"with_tenant", "in_tenant", "enqueue", "enqueue_in_tenant"}

// checkOperationNames refuses a name the operations of a table's behaviors
// would give in orm.rs that another of the crate's already names: a type
// (a use's struct, an operation's parameters, result or what they hold, or
// an enum their narrowing names) that the schema, its behaviors' fields or
// the repositories name, and a method of a dialect's Repositories that
// opens a table's repository or another use.
func checkOperationNames(output *ModuleOutput) error {
	if output.ORM == nil {
		return nil
	}
	types := map[string]string{}
	claim := func(name, owner string) error {
		if prev, taken := types[name]; taken {
			return fmt.Errorf("rustgen: %s would name a type %s, which %s already names", owner, name, prev)
		}
		types[name] = owner
		return nil
	}
	for _, t := range output.Types {
		types[t.Name] = "the schema's type " + t.Name
	}
	for _, t := range output.ImportedTypes {
		types[t.Name] = "the import " + t.Name
	}
	for _, e := range output.Enums {
		types[e.Name] = "the schema's enum " + e.Name
	}
	for _, u := range output.Unions {
		types[u.Name] = "the schema's union " + u.Name
	}
	for _, s := range output.Scalars {
		types[s.Name] = "the scalar " + s.Name
	}
	for _, b := range output.Behaviors {
		for _, s := range b.Structs {
			types[s.Name] = "the behaviors of " + b.Name
		}
		for _, e := range b.Enums {
			types[e.Name] = "the behaviors of " + b.Name
		}
	}
	methods := map[string]string{}
	for _, name := range repositoriesMethods {
		methods[name] = "the repositories"
	}
	if output.ORM.HasTenancy {
		for _, name := range repositoriesTenantMethods {
			methods[name] = "the repositories"
		}
	}
	for _, table := range output.ORM.Tables {
		suffixes := []string{"Row", "Create", "Update", "Filter", "Repository"}
		if table.ReadOnly {
			// A table that is only read has no Create and no Update (D139).
			suffixes = []string{"Row", "Filter", "Repository"}
		}
		for _, suffix := range suffixes {
			types[table.Type+suffix] = "the repository of " + table.Type
		}
		methods[table.Fn] = "the repository of " + table.Type
	}
	for _, s := range output.ORM.OperationStructs {
		if err := claim(s.Name, "an operation of a table's behaviors"); err != nil {
			return err
		}
	}
	for _, e := range output.ORM.OperationEnums {
		if err := claim(e.Name, "an operation of a table's behaviors"); err != nil {
			return err
		}
	}
	for _, table := range output.ORM.Tables {
		for _, use := range table.Uses {
			owner := fmt.Sprintf("the operations of %s's %s", table.Type, use.Member)
			if err := claim(use.Struct, owner); err != nil {
				return err
			}
			if prev, taken := methods[use.Fn]; taken {
				return fmt.Errorf("rustgen: %s would open by the repositories' method %s, which %s already takes", owner, use.Fn, prev)
			}
			methods[use.Fn] = owner
		}
	}
	return nil
}

// registryBehavior is the declaration reg registers as name; false with no
// registry or no such behavior.
func registryBehavior(reg *registry.Registry, name string) (registry.Behavior, bool) {
	if reg == nil {
		return registry.Behavior{}, false
	}
	return reg.Behavior(name)
}

// qualifyShadowedORMTypes qualifies schema types referenced by ORM table or
// query members when an ORM-local type in orm.rs (such as <Table>Filter) has
// the same name and would shadow the glob-imported schema type.
func qualifyShadowedORMTypes(info *ORMInfo, output *ModuleOutput) {
	if info == nil || output == nil {
		return
	}
	localTypes := map[string]bool{}
	for _, t := range info.Tables {
		localTypes[t.Type+"Row"] = true
		localTypes[t.Type+"Filter"] = true
		if !t.ReadOnly {
			localTypes[t.Type+"Create"] = true
			localTypes[t.Type+"Update"] = true
		}
		if t.RowWireName != "" {
			localTypes[t.RowWireName] = true
		}
	}
	for _, q := range info.Queries {
		if q.Page != nil && q.Page.KeyType != "" {
			localTypes[q.Page.KeyType] = true
		}
	}
	for _, s := range info.OperationStructs {
		localTypes[s.Name] = true
	}
	for _, e := range info.OperationEnums {
		localTypes[e.Name] = true
	}

	shadowed := map[string]string{}
	add := func(name, module string) {
		if localTypes[name] {
			shadowed[name] = module + "::" + name
		}
	}
	for _, s := range output.Scalars {
		add(s.Name, "crate::scalars")
	}
	for _, e := range output.Enums {
		add(e.Name, "crate::enums")
	}
	for _, u := range output.Unions {
		add(u.Name, "crate::unions")
	}
	for _, t := range output.Types {
		add(t.Name, "crate::types")
	}
	for _, t := range output.ImportedTypes {
		add(t.Name, "crate::types")
	}
	if len(shadowed) == 0 {
		return
	}

	qualifyMembers := func(members []ORMMember) {
		for i := range members {
			members[i].Type = qualifyRustTypeIdents(members[i].Type, shadowed)
		}
	}
	for i := range info.Tables {
		t := &info.Tables[i]
		t.KeyType = qualifyRustTypeIdents(t.KeyType, shadowed)
		qualifyMembers(t.Row)
		qualifyMembers(t.RowWire)
		qualifyMembers(t.Create)
		qualifyMembers(t.Update)
		for j := range t.Filter {
			// Relation and boolean filter members (Box<*Filter>, Vec<*Filter>)
			// intentionally reference ORM-local filter structs; only column
			// filter wrappers (orm::Equals<T>, orm::Text<T>, etc.) wrap schema types.
			if strings.HasPrefix(t.Filter[j].Type, "orm::") {
				t.Filter[j].Type = qualifyRustTypeIdents(t.Filter[j].Type, shadowed)
			}
		}
		for j := range t.RowVariants {
			if repl, ok := shadowed[t.RowVariants[j].Union]; ok {
				t.RowVariants[j].Union = repl
			}
		}
	}
	for i := range info.Queries {
		q := &info.Queries[i]
		q.ParamsType = qualifyRustTypeIdents(q.ParamsType, shadowed)
		q.RowType = qualifyRustTypeIdents(q.RowType, shadowed)
		if q.Page != nil {
			qualifyMembers(q.Page.Key)
		}
	}
}

// qualifyRustTypeIdents replaces unqualified identifier tokens in rustType
// found in shadowed with their module-qualified paths.
func qualifyRustTypeIdents(rustType string, shadowed map[string]string) string {
	isIdentStart := func(b byte) bool {
		return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '_'
	}
	isIdentCont := func(b byte) bool {
		return isIdentStart(b) || (b >= '0' && b <= '9')
	}
	var b strings.Builder
	b.Grow(len(rustType))
	for i := 0; i < len(rustType); {
		if isIdentStart(rustType[i]) {
			start := i
			i++
			for i < len(rustType) && isIdentCont(rustType[i]) {
				i++
			}
			ident := rustType[start:i]
			alreadyQualified := start >= 2 && rustType[start-2:start] == "::"
			if !alreadyQualified {
				if repl, ok := shadowed[ident]; ok {
					b.WriteString(repl)
					continue
				}
			}
			b.WriteString(ident)
			continue
		}
		b.WriteByte(rustType[i])
		i++
	}
	return b.String()
}
