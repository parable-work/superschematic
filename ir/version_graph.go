package ir

// OriginVersionGraph marks a type, field, enum, index or prune pin the
// loader added when it expanded a version graph (@versionGraph and
// @graphMember). Such definitions are loader output, never authored: the
// data forms have no key for Origin, and the schema writer skips them and
// writes the declarations that produce them instead.
const OriginVersionGraph = "versionGraph"

// Conflict unit strategies of @conflictUnit, the merge unit of a graph
// member's field. An empty FieldDef.ConflictUnit means ConflictUnitAtomic.
const (
	// ConflictUnitAtomic merges the whole field as one unit.
	ConflictUnitAtomic = "atomic"

	// ConflictUnitKeyed merges each top-level key of a JSON object.
	ConflictUnitKeyed = "keyed"

	// ConflictUnitJSONSchema merges a JSON Schema object by its entries:
	// each entry of properties, recursively; each name's membership in
	// required; and every other keyword.
	ConflictUnitJSONSchema = "jsonSchema"

	// ConflictUnitExcluded marks a field that is not content: it never
	// conflicts and is not hashed.
	ConflictUnitExcluded = "excluded"
)

// ConflictUnitMember is the conflict unit of a graph member
// (GraphMemberConfig.ConflictUnit) whose whole row is one unit: two
// different edits of one entity are one conflict, settled by taking a
// side.
const ConflictUnitMember = "member"

// VersionGraphConfig is the @versionGraph declaration of a graph root: the
// stable identity every member row and every generated graph table
// references. The root itself is never overlaid and is in no commit.
type VersionGraphConfig struct {
	// Name prefixes the generated graph tables (snake_case) and types
	// (PascalCase). Empty means the root type's name; see
	// [TypeDef.VersionGraphName].
	Name string `json:"name,omitempty" yaml:"name,omitempty"`

	// SchemaEpoch is recorded on every commit of the graph. It changes when
	// the member types change in a way a stored commit must be transformed
	// across. Zero is the first epoch.
	SchemaEpoch int64 `json:"schemaEpoch,omitempty" yaml:"schemaEpoch,omitempty"`

	// Epochs says how a row a commit of an older epoch pinned reads at a
	// newer one: the graph's epoch steps, in rising epoch order, as the
	// version-graph core's upgrade reads them (runtime/versiongraph/README.md,
	// Schema epochs). Its JSON is the document the generated facades hand
	// their engines.
	Epochs []GraphEpochStep `json:"epochs,omitempty" yaml:"epochs,omitempty"`

	// SnapshotEvery is how many commits past the nearest snapshot on its
	// chain a commit is snapshotted at: its full pin set is stored, so
	// reading its tree stops there. Nil means DefaultSnapshotEvery; a set
	// value is positive. Verification enforces that, not the data form's
	// JSON Schema, whose subset has no numeric bounds.
	SnapshotEvery *int64 `json:"snapshotEvery,omitempty" yaml:"snapshotEvery,omitempty"`

	// EnqueueOnCommit names a `@queue` class of the schema: a commit
	// written to the graph's commit table enqueues its message, by a
	// trigger, in the transaction that wrote it (D138). The message's
	// root and commit fields take the commit's root and id, and its ref
	// and sequence fields, when it declares them, the commit's.
	EnqueueOnCommit string `json:"enqueueOnCommit,omitempty" yaml:"enqueueOnCommit,omitempty"`

	// EnqueueOnRelease names a `@queue` class of the schema: a root's
	// release pointer written or moved to another commit enqueues its
	// message, by a trigger, in the transaction that moved it (D138). The
	// message's root and commit fields take the pointer's.
	EnqueueOnRelease string `json:"enqueueOnRelease,omitempty" yaml:"enqueueOnRelease,omitempty"`

	// Receipts configures signed, offline-verifiable decision receipts emitted
	// for releases of this version graph (#925, D138).
	Receipts *DecisionReceiptsConfig `json:"receipts,omitempty" yaml:"receipts,omitempty"`
}

// GraphEpochStep is how the rows of each kind it names, written before
// Epoch, read at it.
type GraphEpochStep struct {
	// Epoch is from 1 to the graph's SchemaEpoch.
	Epoch int64 `json:"epoch" yaml:"epoch"`

	// Kinds holds each changed kind's transforms, in the order they run, by
	// the kind's name in the graph's descriptor: the member type's name in
	// snake_case.
	Kinds map[string][]GraphEpochTransform `json:"kinds" yaml:"kinds"`
}

// GraphEpochTransform is one change to every row of a kind: exactly one of
// its members is set. A column is a database column's name as the row has
// it when the transform runs, which may be one the schema no longer has.
type GraphEpochTransform struct {
	Rename *GraphEpochRename `json:"rename,omitempty" yaml:"rename,omitempty"`
	Drop   *GraphEpochDrop   `json:"drop,omitempty" yaml:"drop,omitempty"`
	Fill   *GraphEpochFill   `json:"fill,omitempty" yaml:"fill,omitempty"`
	Map    *GraphEpochMap    `json:"map,omitempty" yaml:"map,omitempty"`
}

// GraphEpochRename gives column From's value to column To.
type GraphEpochRename struct {
	From string `json:"from" yaml:"from"`
	To   string `json:"to" yaml:"to"`
}

// GraphEpochDrop takes a column off the row.
type GraphEpochDrop struct {
	Column string `json:"column" yaml:"column"`
}

// GraphEpochFill gives a column that is absent or null a value.
type GraphEpochFill struct {
	Column string `json:"column" yaml:"column"`

	// Value is the JSON value, which is not null: a row that lacks the
	// column already reads as null.
	Value any `json:"value" yaml:"value"`
}

// GraphEpochMap replaces a column's value with another.
type GraphEpochMap struct {
	Column string `json:"column" yaml:"column"`

	// Values lists [old, new] pairs of JSON values, each old one once.
	Values [][]any `json:"values" yaml:"values"`
}

// DefaultSnapshotEvery is a version graph's snapshot interval when
// @versionGraph does not set snapshotEvery.
const DefaultSnapshotEvery = 64

// SnapshotInterval returns the graph's snapshot interval: SnapshotEvery, or
// DefaultSnapshotEvery when it is unset.
func (c *VersionGraphConfig) SnapshotInterval() int64 {
	if c == nil || c.SnapshotEvery == nil {
		return DefaultSnapshotEvery
	}
	return *c.SnapshotEvery
}

// GraphMemberConfig is the @graphMember declaration of one entity kind of a
// version graph.
type GraphMemberConfig struct {
	// Graph names the root type (the @versionGraph type) of the graph.
	Graph string `json:"graph" yaml:"graph"`

	// Parent declares containment: a field of this type holds the parent
	// row's entityKey. Nil means the kind has no parent.
	Parent *GraphParent `json:"parent,omitempty" yaml:"parent,omitempty"`

	// Order names the field that orders siblings: a Generic.Int64, or a
	// string that holds an order key (D137). Empty means the kind is
	// unordered.
	Order string `json:"order,omitempty" yaml:"order,omitempty"`

	// Singleton allows at most one live row of the kind per ref.
	Singleton bool `json:"singleton,omitempty" yaml:"singleton,omitempty"`

	// Released keeps the rows of each root's released tree of the kind in
	// a table of their own, <Member>Released, which a release rewrites
	// (D139). The loader adds the table; see [TypeDef.ReleasedOf].
	Released bool `json:"released,omitempty" yaml:"released,omitempty"`

	// ConflictUnit is [ConflictUnitMember] when the member's whole row is
	// one conflict unit. Empty means each field, or each group of
	// ConflictGroups, is a unit of its own.
	ConflictUnit string `json:"conflictUnit,omitempty" yaml:"conflictUnit,omitempty"`

	// ConflictGroups names groups of the member's content fields that
	// merge as one unit each: two sides that change a group differently,
	// in whichever of its fields, are one conflict, at the path /<group>.
	// A group's name is no field of the member, and a field is in at most
	// one group.
	ConflictGroups map[string][]string `json:"conflictGroups,omitempty" yaml:"conflictGroups,omitempty"`
}

// GraphParent is the containment edge of a graph member: the field Key
// holds the entityKey of a row of Of, a member type of the same graph (the
// member itself included). Deleting a parent removes its descendants.
type GraphParent struct {
	// Key names the field of the member that holds the parent's entityKey.
	Key string `json:"key" yaml:"key"`

	// Of names the parent's member type.
	Of string `json:"of" yaml:"of"`
}

// VersionGraphName returns the name the graph rooted at td prefixes its
// generated types with: VersionGraph.Name, or the root's own name when that
// is empty. It returns "" when td is not a graph root.
func (td *TypeDef) VersionGraphName() string {
	if td == nil || td.VersionGraph == nil {
		return ""
	}
	if td.VersionGraph.Name != "" {
		return td.VersionGraph.Name
	}
	return td.Name
}
