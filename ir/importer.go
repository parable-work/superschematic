package ir

import (
	"maps"
	"slices"
)

// A declared importer (#820).
//
// @importer<Contact>({ key, fields }) on a class with no methods of an API
// takes a file of rows (CSV or NDJSON) and has a worker create or update a
// row of the table for each line, through the table's own one-row path, as
// the person who started the import. The loader adds the routes that start
// an import, read it, list its lines' results and cancel it.
//
// An import, its lines' results and its work are kept in three DB classes,
// @imports("runs"), @imports("lines") and @queue() @imports("work"), which
// the loader fills with OriginImports. One set of them serves every importer
// over the database.

const (
	// ImportsPartRuns is the table of imports: one row a file.
	ImportsPartRuns = "runs"
	// ImportsPartLines is the table of results: one row a settled line.
	ImportsPartLines = "lines"
	// ImportsPartWork is the queue whose messages each name a part of an
	// import to settle.
	ImportsPartWork = "work"

	// OriginImports marks the fields and the indexes the loader adds to an
	// @imports class.
	OriginImports = "imports"
	// OriginImporter marks the operations and the types the loader adds for
	// an @importer class.
	OriginImporter = "importer"
)

// ImportsParts lists every @imports("<part>").
var ImportsParts = []string{ImportsPartRuns, ImportsPartLines, ImportsPartWork}

// IsImportsPart reports whether part is one of [ImportsParts].
func IsImportsPart(part string) bool { return slices.Contains(ImportsParts, part) }

// ImportsDef marks a DB class as one of the tables importers keep.
type ImportsDef struct {
	// Part is one of [ImportsParts].
	Part string `json:"part" yaml:"part" jsonschema:"enum=runs,enum=lines,enum=work"`
}

// ImportsPart returns the DB class declaring @imports(part), or nil.
func (s *Schema) ImportsPart(part string) *TypeDef {
	if s == nil {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(s.Types)) {
		if td := s.Types[name]; td != nil && td.Imports != nil && td.Imports.Part == part {
			return td
		}
	}
	return nil
}

// UsesImports reports whether a class of the schema is marked @imports.
func (s *Schema) UsesImports() bool {
	return slices.ContainsFunc(ImportsParts, func(part string) bool { return s.ImportsPart(part) != nil })
}

// The states of an import (its state member).
const (
	// ImportStateUploading is an import whose file is still being read.
	ImportStateUploading = "uploading"
	// ImportStateQueued is an import whose file is kept, and whose first line
	// is not settled yet.
	ImportStateQueued = "queued"
	// ImportStateRunning is an import some of whose lines are settled.
	ImportStateRunning = "running"
	// ImportStateDone is an import whose every line is settled.
	ImportStateDone = "done"
	// ImportStateCancelled is an import someone stopped: the lines settled
	// before it stay as they are.
	ImportStateCancelled = "cancelled"
	// ImportStateFailed is an import that stopped, for the reason its problem
	// says.
	ImportStateFailed = "failed"
)

// The outcomes of a line (its outcome member).
const (
	ImportOutcomeCreated = "created"
	ImportOutcomeUpdated = "updated"
	ImportOutcomeSkipped = "skipped"
	ImportOutcomeRefused = "refused"
)

// What an import does to a row that exists (its existing member).
const (
	ImportExistingUpdate = "update"
	ImportExistingSkip   = "skip"
	// ImportExistingType is the enum of the two, which the loader adds.
	ImportExistingType = "ImportExisting"
)

// The limits of an importer that names none, and the largest each may be.
const (
	DefaultImportMaxBytes         = 100 << 20
	MaxImportMaxBytes             = 5 << 30
	DefaultImportMaxLines         = 100_000
	MaxImportMaxLines             = 10_000_000
	DefaultImportMaxLineBytes     = 1 << 20
	MaxImportMaxLineBytes         = 8 << 20
	DefaultImportRetentionSeconds = 30 * 24 * 3600
)

// ImporterConfig is @importer<Table>({ ... }) on an API class with no
// methods.
type ImporterConfig struct {
	// Type is the table whose rows the file holds, by its class name in the
	// API's database.
	Type string `json:"type" yaml:"type"`

	// Key are the members that say which row a line is of: a unique field of
	// the table, or the members of one of its unique keys. A to-one
	// relation's is its key (teamId).
	Key []string `json:"key" yaml:"key"`

	// Fields are the members a file may set, the key's among them, each as a
	// view of the table names it.
	Fields []string `json:"fields" yaml:"fields"`

	// Path is where the routes are, below /api. The loader fills it with the
	// table's name (contact-imports) when the class names none.
	Path string `json:"path,omitempty" yaml:"path,omitempty"`

	// Bucket is the Bucket service the file is kept in until its lines are
	// settled. The loader fills it with the API's one bucket.
	Bucket string `json:"bucket,omitempty" yaml:"bucket,omitempty"`

	// MaxBytes, MaxLines and MaxLineBytes are the largest file, the most
	// lines and the longest line an import takes. Zero is the default.
	MaxBytes     int64 `json:"maxBytes,omitempty" yaml:"maxBytes,omitempty"`
	MaxLines     int   `json:"maxLines,omitempty" yaml:"maxLines,omitempty"`
	MaxLineBytes int   `json:"maxLineBytes,omitempty" yaml:"maxLineBytes,omitempty"`

	// RetentionSeconds is how long an import and its results are kept after
	// it ends. Zero is the default.
	RetentionSeconds int `json:"retentionSeconds,omitempty" yaml:"retentionSeconds,omitempty"`

	// ReadPermission is the permission whose holder reads and cancels every
	// import of this importer. Without one, only the person who started an
	// import does.
	ReadPermission string `json:"readPermission,omitempty" yaml:"readPermission,omitempty"`

	// By and OverridePermission are the row rule of an update of a row that
	// exists, as [TableOperation]'s: the rows a line may change are those one
	// of the members names the importing person in, unless they hold the
	// permission.
	By                 []string `json:"by,omitempty" yaml:"by,omitempty"`
	OverridePermission string   `json:"overridePermission,omitempty" yaml:"overridePermission,omitempty"`

	// Rows are the one-row operations the worker runs for a line, which no
	// route serves. The loader fills them; the data forms have no key for
	// them.
	Rows *ImportRows `json:"rows,omitempty" yaml:"rows,omitempty" jsonschema:"-"`
}

// ImportRows are the @tableOperations an importer's worker runs for a line,
// each checked and filled as an authored one, and served by no route.
type ImportRows struct {
	// Read reads a row by its table's key, as the importing person: it finds
	// nothing where they may not read the row a line's key names.
	Read *FieldDef `json:"read" yaml:"read"`
	// Find is what the worker decodes a line's key with: a body of the
	// importer's key members. It is no table operation: the worker reads the
	// row Read would, by these members in place of the table's key.
	Find *FieldDef `json:"find" yaml:"find"`
	// Create makes a row of a line.
	Create *FieldDef `json:"create" yaml:"create"`
	// Update changes the row a line's key names. Nil for an importer whose
	// fields an update may set none of.
	Update *FieldDef `json:"update,omitempty" yaml:"update,omitempty"`
}

// Each are the operations of r, in order.
func (r *ImportRows) Each() []*FieldDef {
	if r == nil {
		return nil
	}
	return append(r.Tables(), r.Find)
}

// Tables are the operations of r that are the table's: all but Find.
func (r *ImportRows) Tables() []*FieldDef {
	if r == nil {
		return nil
	}
	out := []*FieldDef{r.Read, r.Create}
	if r.Update != nil {
		out = append(out, r.Update)
	}
	return out
}

// EffectiveMaxBytes is MaxBytes, or its default.
func (c *ImporterConfig) EffectiveMaxBytes() int64 {
	if c.MaxBytes > 0 {
		return c.MaxBytes
	}
	return DefaultImportMaxBytes
}

// EffectiveMaxLines is MaxLines, or its default.
func (c *ImporterConfig) EffectiveMaxLines() int {
	if c.MaxLines > 0 {
		return c.MaxLines
	}
	return DefaultImportMaxLines
}

// EffectiveMaxLineBytes is MaxLineBytes, or its default.
func (c *ImporterConfig) EffectiveMaxLineBytes() int {
	if c.MaxLineBytes > 0 {
		return c.MaxLineBytes
	}
	return DefaultImportMaxLineBytes
}

// EffectiveRetentionSeconds is RetentionSeconds, or its default.
func (c *ImporterConfig) EffectiveRetentionSeconds() int {
	if c.RetentionSeconds > 0 {
		return c.RetentionSeconds
	}
	return DefaultImportRetentionSeconds
}

// IsImporter reports whether the set is an @importer class.
func (s *OperationSet) IsImporter() bool { return s != nil && s.Importer != nil }

// The kinds of [ImportOperation].
const (
	// ImportOperationStart takes a file and starts an import of it.
	ImportOperationStart = "start"
	// ImportOperationCancel stops an import at the line it is at.
	ImportOperationCancel = "cancel"
)

// ImportOperation marks an operation the loader added for an @importer class
// that no table operation serves: a server routes it to the runtime's
// importer.
type ImportOperation struct {
	// Kind is [ImportOperationStart] or [ImportOperationCancel].
	Kind string `json:"kind" yaml:"kind"`
	// Read is the set's operation that reads one import, whose view the
	// operation answers.
	Read string `json:"read" yaml:"read"`
}

// Importers are the API's @importer sets, in declaration order.
func (s *Schema) Importers() []*OperationSet {
	var out []*OperationSet
	if s == nil {
		return nil
	}
	for _, set := range s.OperationSets {
		if set.IsImporter() {
			out = append(out, set)
		}
	}
	return out
}
