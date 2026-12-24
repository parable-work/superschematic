package ir

// An operation the build serves from a table (D106). An API marks a method
// of an operation set @tableOperation(), from @superschematic/api:
//
//	@rest(HttpMethod.PATCH, "issues/{id}")
//	@requirePermission(["issues.write"])
//	@tableOperation()
//	updateIssue(id: Identity.UUID, input: UpdateIssueInput): IssueView {
//	  throw new Error("schema declaration only");
//	}
//
// The method stays an ordinary declaration: its route, its guards, its
// arguments and its result are the ones it writes, and the OpenAPI
// document, the SDKs, the permission catalog and the tool documents read
// it as any operation. The reader records the decorator as
// FieldDef.TableOperation, empty but for the row rule its argument writes
// (By, OverridePermission, D108). The loader holds the method's views to one
// table of the API's database, decides what the operation does from its
// HTTP method and shape, and fills the rest. A server whose generator
// writes table handlers routes the operation to one and leaves the method
// out of the implementation's interface and its scaffold; any other keeps
// the method, to be written by hand.

// The kinds of a table operation, which its HTTP method and shape decide.
const (
	// TableOperationRead is a GET whose path holds the table's key and
	// whose result is one view: the row.
	TableOperationRead = "read"
	// TableOperationList is a GET whose result is a list of views: a page
	// of the rows.
	TableOperationList = "list"
	// TableOperationCreate is a POST with one body argument and no key:
	// a new row.
	TableOperationCreate = "create"
	// TableOperationUpdate is a PATCH with the key and one body argument:
	// the members the body sets.
	TableOperationUpdate = "update"
	// TableOperationUpsert is a PUT (without member) with the key and one
	// body argument: inserts a new row with the key or replaces the existing
	// row's members through upsertOne (D106, #679).
	TableOperationUpsert = "upsert"
	// TableOperationDelete is a DELETE with the key: the row, soft-deleted
	// on a table with deletedAt.
	TableOperationDelete = "delete"
	// TableOperationMerge is a POST with the key and the key of another row
	// in the path, {into}, of a table that implements Mergeable (D147):
	// the row folded into the other by the repository's mergeInto, which
	// answers the view of the row that stays.
	TableOperationMerge = "merge"
	// TableOperationRestore is a POST whose path holds the key and ends in
	// /restore (#1360), of a table with deletedAt: the soft-deleted row
	// live again, with the members its body sets when it takes one.
	TableOperationRestore = "restore"
	// TableOperationAdd is a PUT with the key and Member naming an ID-list
	// column (#814): adds the caller (when Of is TableOperationOfCaller) or
	// the {member} path parameter to that column, bounded by EffectiveMax.
	TableOperationAdd = "add"
	// TableOperationRemove is a DELETE with the key and Member naming an
	// ID-list column (#814): removes the caller (when Of is
	// TableOperationOfCaller) or the {member} path parameter from that column.
	TableOperationRemove = "remove"
)

// TableOperationKinds are the kinds of a table operation.
var TableOperationKinds = []string{
	TableOperationRead, TableOperationList, TableOperationCreate, TableOperationUpdate, TableOperationUpsert, TableOperationDelete, TableOperationMerge, TableOperationRestore, TableOperationAdd, TableOperationRemove,
}

// TableOperationInto is the path parameter of a merge that names the row
// that stays (D147).
const TableOperationInto = "into"

// TableOperationRestoreSegment is the last segment of a restore's path
// (#1360): folders/{id}/restore. It is what tells a restore from the other
// POSTs that hold a key.
const TableOperationRestoreSegment = "restore"

// Member-list table operation constants (#814).
const (
	// TableOperationMemberParam is the path parameter naming the ID to add
	// or remove when Of is empty.
	TableOperationMemberParam = "member"
	// TableOperationOfCaller says the add or remove operates on the
	// authenticated caller's subject instead of a {member} path parameter.
	TableOperationOfCaller = "caller"
	// DefaultTableOperationMax is the default maximum list length enforced
	// by an add operation when Max is zero.
	DefaultTableOperationMax = 500
)

// TableOperationBehaviors is the body member the loader adds to a create
// @tableOperation's body view when the table composes behaviors that take
// create parameters (#729): each use's parameters by its use member, typed
// by <Type>CreateBehaviors.
const TableOperationBehaviors = "behaviors"

// TableOperation is @tableOperation on an operation (D106). The decorator's
// argument writes the row rule, By and OverridePermission (D108); every
// other member is the loader's: a data form leaves them out, and one that
// writes a member the loader would fill otherwise is refused.
type TableOperation struct {
	// Kind is what the handler does, one of [TableOperationKinds].
	Kind string `json:"kind,omitempty" yaml:"kind,omitempty"`

	// Database is the DB service the table belongs to: the API's database
	// ([Schema.Database]).
	Database string `json:"database,omitempty" yaml:"database,omitempty"`

	// Type is the table the operation's views are @source views of, by its
	// name in the database: a table, or for a read and a list a projection
	// (D90).
	Type string `json:"type,omitempty" yaml:"type,omitempty"`

	// Projection is true when Type is a projection, which is read through
	// its own repository and never written.
	Projection bool `json:"projection,omitempty" yaml:"projection,omitempty"`

	// Key is the table's key field: the path parameter of a read, an
	// update and a delete, by the same name. Empty for a list and a
	// create.
	Key string `json:"key,omitempty" yaml:"key,omitempty"`

	// Parents are the path parameters beside the key, each named for a
	// relation's key of the table (teams/{teamId}/issues): a create sets
	// the relation from it, and every other kind keeps only rows whose
	// relation is that row.
	Parents []TableOperationParent `json:"parents,omitempty" yaml:"parents,omitempty"`

	// Tenant is the member of a @tenantMembers table's row that holds the
	// membership's tenant (tenantId), for an operation over that table
	// (#1123): the request's tenant, as the tenancy step resolved it, holds
	// it as a parent the path never names. A create writes it, and every
	// other kind keeps only the rows of the request's tenant. Empty for
	// every other table, whose tenant the repositories hold.
	Tenant string `json:"tenant,omitempty" yaml:"tenant,omitempty"`

	// Fixed are members of the row and the value each must hold, for an
	// operation the loader added over a table several uses share (#820): a
	// read and a list reach only the rows that hold them. Each is a member
	// of the table itself that holds text. The
	// loader writes them; empty for every authored operation, and the data
	// forms have no key for them.
	Fixed []TableOperationFixed `json:"fixed,omitempty" yaml:"fixed,omitempty" jsonschema:"-"`

	// Own are members of the view only the caller the row rule names sees
	// (#820): one whom OverridePermission alone lets read the row gets null.
	// By then names one column of the table that holds text. The loader
	// writes them, as it writes Fixed.
	Own []string `json:"own,omitempty" yaml:"own,omitempty" jsonschema:"-"`

	// Input is the body argument of a create, an update, an upsert and a
	// restore that takes one, by its name; its type is a @source view of
	// the table.
	Input string `json:"input,omitempty" yaml:"input,omitempty"`

	// By is the row rule (D108): the members of the row that name who may
	// reach it, each as a view names it, an own field that holds a subject
	// (userId, owner), a to-one relation's key (assigneeId) or createdBy.
	// A read, a list, an update and a delete reach only the rows one of
	// them names the caller in, and a create sets each but createdBy to
	// the caller. Empty reaches every row the route admits.
	By []string `json:"by,omitempty" yaml:"by,omitempty"`

	// OverridePermission is the permission whose holder By does not hold
	// back: they reach every row, as an operation without By does.
	OverridePermission string `json:"overridePermission,omitempty" yaml:"overridePermission,omitempty"`
	// Starts are the members of a create's body that name the state the
	// row starts in (D109), each the field of a Workflow of the table, in
	// the body view's order: the handler creates the row in the Workflow's
	// initial state and makes the transition to the state the body names,
	// in the create's transaction and as its caller. The loader fills
	// them; none for any other kind.
	Starts []string `json:"starts,omitempty" yaml:"starts,omitempty"`

	// Behaviors are the use members of the table whose behaviors take
	// create parameters (#729), in the table's use order: the loader adds
	// an optional behaviors member of type <Type>CreateBehaviors to the
	// create's body view, and the handler passes each non-absent entry to
	// the repository's create under that use member. The loader fills
	// them; none for any other kind or a table whose behaviors take none.
	Behaviors []string `json:"behaviors,omitempty" yaml:"behaviors,omitempty"`

	// Member is the ID-list column mutated by an add or remove operation
	// (#814), by its field name on the table. Author-supplied; empty for
	// all other kinds.
	Member string `json:"member,omitempty" yaml:"member,omitempty"`

	// Of names whose ID is added or removed when not supplied as a {member}
	// path parameter (#814): TableOperationOfCaller ("caller") uses the
	// authenticated caller's subject. Empty reads {member} from the path.
	Of string `json:"of,omitempty" yaml:"of,omitempty"`

	// Max caps the length of Member's list on an add operation (#814). Zero
	// uses DefaultTableOperationMax; refused on remove.
	Max int `json:"max,omitempty" yaml:"max,omitempty"`

	// Batch adds a second route beside an update's or a delete's, which
	// runs it once for each id of a request in one transaction (#819).
	// Author-supplied; nil for every other kind.
	Batch *BatchConfig `json:"batch,omitempty" yaml:"batch,omitempty"`

	// Export adds a second route beside a list's, which streams every row
	// the list's pages hold (#820). Author-supplied; false for every other
	// kind.
	Export bool `json:"export,omitempty" yaml:"export,omitempty"`

	// Deleted makes a list a list of the soft-deleted rows alone (#1360),
	// the last deleted first, and on a table that composes Tree only the
	// ones somebody deleted. Author-supplied; false for every other kind.
	Deleted bool `json:"deleted,omitempty" yaml:"deleted,omitempty"`

	// Include are the nested views the result view loads through the table's
	// relations (D90, D106, #679), in the result view's field order. The
	// loader fills them from result view fields whose type is a @source view
	// of a to-one or one-to-many relation's target table.
	Include []TableOperationInclude `json:"include,omitempty" yaml:"include,omitempty"`

	// Tombstone configures tombstone masking on a read or list whose @source
	// table implements Moderation (#931).
	Tombstone *ModerationTombstone `json:"tombstone,omitempty" yaml:"tombstone,omitempty" jsonschema:"-"`
}

// TableOperationInclude is one relation a table operation's result view loads
// nested rows through (D90, D106, #679).
type TableOperationInclude struct {
	// Field is the result view's field name and the relation's name on the
	// table (a to-one field or a one-to-many relation name).
	Field string `json:"field" yaml:"field"`

	// Type is the target table's name in the database.
	Type string `json:"type" yaml:"type"`

	// View is the nested @source view's type name in the API schema.
	View string `json:"view" yaml:"view"`

	// Many is true for a one-to-many relation (a list of views).
	Many bool `json:"many,omitempty" yaml:"many,omitempty"`

	// Include are nested relations loaded inside View, recursively.
	Include []TableOperationInclude `json:"include,omitempty" yaml:"include,omitempty"`
}

// EffectiveMax returns the maximum list length enforced by an add operation:
// Max when positive, otherwise DefaultTableOperationMax (#814).
func (t *TableOperation) EffectiveMax() int {
	if t != nil && t.Max > 0 {
		return t.Max
	}
	return DefaultTableOperationMax
}

// TableOperationParent is one path parameter that holds a table
// operation's row to a related row.
type TableOperationParent struct {
	// Param is the path parameter, the relation's key (teamId).
	Param string `json:"param" yaml:"param"`

	// Relation is the table's to-one relation the parameter is the key of
	// (team).
	Relation string `json:"relation" yaml:"relation"`
}

// TakesPatch reports whether the operation's body holds members it writes
// on a row that is there, each optional: an update's, and a restore's when
// it takes one (#1360).
func (t *TableOperation) TakesPatch() bool {
	return t != nil && (t.Kind == TableOperationUpdate || (t.Kind == TableOperationRestore && t.Input != ""))
}

// Writes reports whether the operation changes the table: a create, an
// update, an upsert, a delete, a merge, a restore, an add or a remove.
func (t *TableOperation) Writes() bool {
	if t == nil {
		return false
	}
	switch t.Kind {
	case TableOperationCreate, TableOperationUpdate, TableOperationUpsert, TableOperationDelete, TableOperationMerge, TableOperationRestore, TableOperationAdd, TableOperationRemove:
		return true
	}
	return false
}

// Parent finds the parent a path parameter names, and whether it names
// one.
func (t *TableOperation) Parent(param string) (TableOperationParent, bool) {
	if t == nil {
		return TableOperationParent{}, false
	}
	for _, parent := range t.Parents {
		if parent.Param == param {
			return parent, true
		}
	}
	return TableOperationParent{}, false
}

// HasTableOperations reports whether any operation of the schema is a
// @tableOperation.
func (s *Schema) HasTableOperations() bool {
	if s == nil {
		return false
	}
	for _, set := range s.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op != nil && op.TableOperation != nil {
				return true
			}
		}
	}
	return false
}

// TableOperationFixed is a member of the row and the text it must hold.
type TableOperationFixed struct {
	Member string `json:"member" yaml:"member"`
	Value  string `json:"value" yaml:"value"`
}
