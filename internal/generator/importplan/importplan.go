// Package importplan plans the importers of an API (#820) once for every
// language that serves them: what each importer takes, and the statements
// that keep an import, its lines' results and its end, on Postgres and on
// SQLite. The TypeScript, Go and Rust servers each hold the plan as the same
// JSON document, which their runtimes read, so the three keep one record of
// an import by construction.
package importplan

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/importops"
	ir "github.com/parable-work/superschematic/ir"
)

// Plan is what the runtimes read of an API's importers.
type Plan struct {
	// Tenant is true when the @imports tables are a tenant's: a statement
	// then takes the tenant's key after its other values, and a sweep runs
	// over every tenant's.
	Tenant bool `json:"tenant"`
	// Postgres and SQLite are the statements of each dialect the database
	// lists.
	Postgres *Statements `json:"postgres,omitempty"`
	SQLite   *Statements `json:"sqlite,omitempty"`
	// Importers are the API's @importer classes, in declaration order.
	Importers []Importer `json:"importers"`

	// Queue is the @queue() @imports("work") class.
	Queue string `json:"-"`
}

// Importer is one @importer class.
type Importer struct {
	Name string `json:"name"`
	// Type is the table, as a refusal names it.
	Type string `json:"type"`
	// Bucket is the Bucket service the file's parts are kept in.
	Bucket string `json:"bucket"`
	// Permissions are what the start route needs, which the person must
	// still hold at each line, and ReadPermission lets its holder read and
	// cancel another person's import.
	Permissions    []string `json:"permissions"`
	ReadPermission string   `json:"readPermission,omitempty"`

	Key    []string `json:"key"`
	Fields []Field  `json:"fields"`

	MaxBytes         int64 `json:"maxBytes"`
	MaxLines         int   `json:"maxLines"`
	MaxLineBytes     int   `json:"maxLineBytes"`
	RetentionSeconds int   `json:"retentionSeconds"`

	// Set is the class.
	Set *ir.OperationSet `json:"-"`
}

// The kinds of a cell: how the text of a CSV cell is read as JSON.
const (
	KindText    = "text"
	KindNumber  = "number"
	KindBoolean = "boolean"
	KindJSON    = "json"
)

// Field is a member a file may set.
type Field struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Nullable is true for a column that may be null, which an empty cell
	// sets.
	Nullable bool `json:"nullable,omitempty"`
	// Default is true for a column that takes a value of its own on a new
	// row whose line gives none.
	Default bool `json:"default,omitempty"`
	// CreateOnly is true for a member only a new row takes.
	CreateOnly bool `json:"createOnly,omitempty"`
}

// Statements are the statements of one dialect. Each takes its values in the
// order its comment lists them, and then the tenant's key on a tenant's
// tables. A time is the database's. A statement that reads answers one
// column, a JSON text.
type Statements struct {
	// Begin writes an import whose file is about to be read, and nothing
	// where the person has one under the same request key: id, importer,
	// existing, dryRun (1 or 0), fileName, startedBy, caller, requestKey.
	Begin string `json:"begin"`
	// Repeat reads the import under a request key: importer, startedBy,
	// requestKey.
	Repeat string `json:"repeat"`
	// Upload records how many parts are about to be kept: partCount, id.
	Upload string `json:"upload"`
	// Queue ends the upload: fileName, existing, dryRun, columns,
	// ignoredColumns, lineCount, requestDigest, id.
	Queue string `json:"queue"`
	// Discard forgets an import whose file was refused: id.
	Discard string `json:"discard"`
	// Load reads an import, and Lock reads it held for the transaction: id.
	Load string `json:"load"`
	Lock string `json:"lock"`
	// Run marks a queued import as running: id.
	Run string `json:"run"`
	// Line records a line's result: id, importId, importer, startedBy, line,
	// outcome, rowId, status, code, detail, errors.
	Line string `json:"line"`
	// Settle counts a line: nextLine, created, updated, skipped, refused, id.
	Settle string `json:"settle"`
	// NextPart moves to the part after one: next, id, part.
	NextPart string `json:"nextPart"`
	// Finish ends an import whose lines are settled: id.
	Finish string `json:"finish"`
	// Fail ends one for a reason: code, detail, id.
	Fail string `json:"fail"`
	// Cancel stops one: id, importer.
	Cancel string `json:"cancel"`
	// Kept records that the bucket holds none of the parts: id.
	Kept string `json:"kept"`

	// The sweeps, which take no tenant.

	// Stalled ends the imports that have not moved for a while: code,
	// detail, seconds.
	Stalled string `json:"stalled"`
	// Ended reads the ended imports whose parts are still kept: limit.
	Ended string `json:"ended"`
	// Forget records that an ended import's parts are gone: id.
	Forget string `json:"forget"`
	// Prune deletes the imports of an importer that ended a while ago, and
	// their lines: importer, seconds, limit.
	Prune string `json:"prune"`
}

// Of plans the importers of api over db, its database. sqlDialects are those
// the DB service lists. It is nil for an API with none.
func Of(api, db *ir.Schema, sqlDialects []string) (*Plan, error) {
	sets := api.Importers()
	if len(sets) == 0 {
		return nil, nil
	}
	if db == nil {
		return nil, fmt.Errorf("importplan: %s has @importer classes, and the build read no database for them", api.Name)
	}
	runs, lines, work := db.ImportsPart(ir.ImportsPartRuns), db.ImportsPart(ir.ImportsPartLines), db.ImportsPart(ir.ImportsPartWork)
	if runs == nil || lines == nil || work == nil {
		return nil, fmt.Errorf("importplan: %s declares no class for a part of @imports; load the schema before generating", db.Name)
	}
	plan := &Plan{Tenant: runs.TenantScoped && db.HasTenancy(), Queue: work.Name}
	for _, dialect := range sqlDialects {
		switch dialect {
		case "postgres":
			plan.Postgres = statements(db, runs, lines, plan.Tenant, postgres{})
		case "sqlite":
			plan.SQLite = statements(db, runs, lines, plan.Tenant, sqlite{})
		}
	}
	for _, set := range sets {
		cfg := set.Importer
		fields, err := importops.FieldsOf(api, db, set)
		if err != nil {
			return nil, fmt.Errorf("importplan: %w", err)
		}
		importer := Importer{
			Name: set.Name, Type: cfg.Type, Bucket: cfg.Bucket,
			Permissions: append([]string{}, set.Permissions...), ReadPermission: cfg.ReadPermission,
			Key: cfg.Key, MaxBytes: cfg.EffectiveMaxBytes(), MaxLines: cfg.EffectiveMaxLines(),
			MaxLineBytes: cfg.EffectiveMaxLineBytes(), RetentionSeconds: cfg.EffectiveRetentionSeconds(),
			Set: set,
		}
		for _, field := range fields {
			importer.Fields = append(importer.Fields, Field{
				Name: field.Name, Kind: kindOf(db, field.Ref), Nullable: field.Nullable,
				Default: !field.Required, CreateOnly: field.CreateOnly,
			})
		}
		plan.Importers = append(plan.Importers, importer)
	}
	return plan, nil
}

// JSON is the document the runtimes read.
func (p *Plan) JSON() (string, error) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(p); err != nil {
		return "", fmt.Errorf("importplan: %w", err)
	}
	return b.String(), nil
}

// Buckets are the Bucket services the importers keep their files in, each
// once.
func (p *Plan) Buckets() []string {
	var out []string
	if p == nil {
		return nil
	}
	for _, importer := range p.Importers {
		if !slices.Contains(out, importer.Bucket) {
			out = append(out, importer.Bucket)
		}
	}
	slices.Sort(out)
	return out
}

func kindOf(db *ir.Schema, ref ir.TypeRef) string {
	if ref.IsArray || ref.IsMap {
		return KindJSON
	}
	switch ref.Name {
	case "number":
		return KindNumber
	case "boolean":
		return KindBoolean
	}
	def := db.Scalars[ref.Name]
	switch {
	case def == nil:
		return KindText
	case def.IsAnyJSON() || def.StructuredJSONType() != "":
		return KindJSON
	case def.LanguagePrimitive == ir.LanguageNumber:
		return KindNumber
	case def.LanguagePrimitive == ir.LanguageBoolean:
		return KindBoolean
	}
	return KindText
}

// dialect writes the parts of a statement the two databases spell apart. A
// value is text or a whole number, whatever its column holds.
type dialect interface {
	text(n int) string
	number(n int) string
	uuid(n int) string
	json(n int) string
	flag(n int) string
	now() string
	ago(n int) string
	object(pairs []pair) string
	lock() string
}

type pair struct{ name, column, kind string }

type postgres struct{}

func (postgres) text(n int) string   { return fmt.Sprintf("$%d::text", n) }
func (postgres) number(n int) string { return fmt.Sprintf("$%d::bigint", n) }
func (postgres) uuid(n int) string   { return fmt.Sprintf("$%d::text::uuid", n) }
func (postgres) json(n int) string   { return fmt.Sprintf("$%d::text::jsonb", n) }
func (postgres) flag(n int) string   { return fmt.Sprintf("($%d::bigint = 1)", n) }
func (postgres) now() string         { return "now()" }
func (postgres) ago(n int) string {
	return fmt.Sprintf("now() - make_interval(secs => $%d::bigint)", n)
}
func (postgres) lock() string { return " FOR UPDATE" }
func (postgres) object(pairs []pair) string {
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = "'" + p.name + "', " + p.column
	}
	return "json_build_object(" + strings.Join(parts, ", ") + ")::text"
}

type sqlite struct{}

func value(n int) string { return fmt.Sprintf("?%d", n) }

func (sqlite) text(n int) string   { return value(n) }
func (sqlite) number(n int) string { return value(n) }
func (sqlite) uuid(n int) string   { return value(n) }
func (sqlite) json(n int) string   { return value(n) }
func (sqlite) flag(n int) string   { return value(n) }
func (sqlite) now() string         { return "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')" }
func (sqlite) ago(n int) string {
	return fmt.Sprintf("strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now', '-' || ?%d || ' seconds')", n)
}
func (sqlite) lock() string { return "" }
func (sqlite) object(pairs []pair) string {
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		column := p.column
		switch p.kind {
		case "json":
			column = "json(" + column + ")"
		case "number":
			// SQLite writes a REAL that is whole with its ".0".
			column = "CAST(" + column + " AS INTEGER)"
		case "flag":
			column = "json(CASE WHEN " + column + " THEN 'true' ELSE 'false' END)"
		}
		parts[i] = "'" + p.name + "', " + column
	}
	return "json_object(" + strings.Join(parts, ", ") + ")"
}

func statements(db *ir.Schema, runs, lines *ir.TypeDef, tenant bool, d dialect) *Statements {
	columns := func(td *ir.TypeDef) func(string) string {
		return func(member string) string {
			if field := sqlutil.FieldNamed(td, member); field != nil {
				return sqlutil.QuoteIdentifier(sqlutil.ColumnNameIn(db, field))
			}
			return sqlutil.QuoteIdentifier(sqlutil.ColumnNameOf(member))
		}
	}
	c, l := columns(runs), columns(lines)
	table, results := sqlutil.QuoteIdentifier(sqlutil.TableName(runs)), sqlutil.QuoteIdentifier(sqlutil.TableName(lines))
	owner := sqlutil.QuoteIdentifier(ir.TenantIDColumn)
	quoted := func(states ...string) string { return "('" + strings.Join(states, "', '") + "')" }
	active := quoted(ir.ImportStateUploading, ir.ImportStateQueued, ir.ImportStateRunning)
	ended := quoted(ir.ImportStateDone, ir.ImportStateCancelled, ir.ImportStateFailed)
	open := quoted(ir.ImportStateQueued, ir.ImportStateRunning)

	// own is the condition that keeps a statement of n values to a tenant.
	own := func(n int) string {
		if !tenant {
			return ""
		}
		return " AND " + owner + " = " + d.uuid(n+1)
	}
	insert := func(table string, names []string, values []string) string {
		if tenant {
			names, values = append(names, owner), append(values, d.uuid(countValues(values)+1))
		}
		return "INSERT INTO " + table + " (" + strings.Join(names, ", ") + ") VALUES (" + strings.Join(values, ", ") + ")"
	}
	one := func(n int) string { return " WHERE " + c("id") + " = " + d.uuid(n) + own(n) }
	run := d.object([]pair{
		{"id", c("id"), ""},
		{"importer", c("importer"), ""},
		{"state", c("state"), ""},
		{"existing", c("existing"), ""},
		{"dryRun", c("dryRun"), "flag"},
		{"columns", c("columns"), "json"},
		{"startedBy", c("startedBy"), ""},
		{"caller", c("caller"), "json"},
		{"partCount", c("partCount"), "number"},
		{"nextPart", c("nextPart"), "number"},
		{"nextLine", c("nextLine"), "number"},
		{"filesKept", c("filesKept"), "flag"},
		{"requestDigest", c("requestDigest"), ""},
	})
	add := func(member string, n int) string { return c(member) + " = " + c(member) + " + " + d.number(n) }

	s := &Statements{
		Begin: insert(table,
			[]string{c("id"), c("importer"), c("existing"), c("dryRun"), c("fileName"), c("startedBy"), c("caller"), c("requestKey"), c("state"), c("filesKept")},
			[]string{d.uuid(1), d.text(2), d.text(3), d.flag(4), d.text(5), d.text(6), d.json(7), d.text(8), "'" + ir.ImportStateUploading + "'", trueOf(d)},
		) + " ON CONFLICT DO NOTHING",
		Repeat: "SELECT " + run + " FROM " + table + " WHERE " + c("importer") + " = " + d.text(1) + " AND " + c("startedBy") + " = " + d.text(2) +
			" AND " + c("requestKey") + " = " + d.text(3) + own(3),
		Upload: "UPDATE " + table + " SET " + c("partCount") + " = " + d.number(1) + ", " + c("movedAt") + " = " + d.now() +
			one(2) + " AND " + c("state") + " = '" + ir.ImportStateUploading + "'",
		Queue: "UPDATE " + table + " SET " + c("fileName") + " = " + d.text(1) + ", " + c("existing") + " = " + d.text(2) + ", " + c("dryRun") + " = " + d.flag(3) +
			", " + c("columns") + " = " + d.json(4) + ", " + c("ignoredColumns") + " = " + d.json(5) + ", " + c("lineCount") + " = " + d.number(6) +
			", " + c("requestDigest") + " = " + d.text(7) + ", " + c("state") + " = '" + ir.ImportStateQueued + "', " + c("movedAt") + " = " + d.now() +
			one(8) + " AND " + c("state") + " = '" + ir.ImportStateUploading + "'",
		Discard: "DELETE FROM " + table + one(1) + " AND " + c("state") + " = '" + ir.ImportStateUploading + "'",
		Load:    "SELECT " + run + " FROM " + table + one(1),
		Lock:    "SELECT " + run + " FROM " + table + one(1) + d.lock(),
		Run: "UPDATE " + table + " SET " + c("state") + " = '" + ir.ImportStateRunning + "', " + c("startedAt") + " = " + d.now() + ", " + c("movedAt") + " = " + d.now() +
			one(1) + " AND " + c("state") + " = '" + ir.ImportStateQueued + "'",
		Line: insert(results,
			[]string{l("id"), l("run"), l("importer"), l("startedBy"), l("line"), l("outcome"), l("rowId"), l("status"), l("code"), l("detail"), l("errors")},
			[]string{d.uuid(1), d.uuid(2), d.text(3), d.text(4), d.number(5), d.text(6), d.text(7), d.number(8), d.text(9), d.text(10), d.json(11)}),
		Settle: "UPDATE " + table + " SET " + c("nextLine") + " = " + d.number(1) + ", " + add("created", 2) + ", " + add("updated", 3) + ", " + add("skipped", 4) + ", " + add("refused", 5) +
			", " + c("movedAt") + " = " + d.now() + one(6),
		NextPart: "UPDATE " + table + " SET " + c("nextPart") + " = " + d.number(1) + ", " + c("movedAt") + " = " + d.now() +
			" WHERE " + c("id") + " = " + d.uuid(2) + " AND " + c("nextPart") + " = " + d.number(3) + own(3) + " AND " + c("state") + " = '" + ir.ImportStateRunning + "'",
		Finish: "UPDATE " + table + " SET " + c("state") + " = '" + ir.ImportStateDone + "', " + c("finishedAt") + " = " + d.now() + ", " + c("movedAt") + " = " + d.now() +
			one(1) + " AND " + c("state") + " = '" + ir.ImportStateRunning + "'",
		Fail: "UPDATE " + table + " SET " + c("state") + " = '" + ir.ImportStateFailed + "', " + c("problemCode") + " = " + d.text(1) + ", " + c("problemDetail") + " = " + d.text(2) +
			", " + c("finishedAt") + " = " + d.now() + ", " + c("movedAt") + " = " + d.now() + one(3) + " AND " + c("state") + " IN " + open,
		Cancel: "UPDATE " + table + " SET " + c("state") + " = '" + ir.ImportStateCancelled + "', " + c("finishedAt") + " = " + d.now() + ", " + c("movedAt") + " = " + d.now() +
			" WHERE " + c("id") + " = " + d.uuid(1) + " AND " + c("importer") + " = " + d.text(2) + own(2) + " AND " + c("state") + " IN " + open,
		Kept: "UPDATE " + table + " SET " + c("filesKept") + " = " + falseOf(d) + one(1),
		Stalled: "UPDATE " + table + " SET " + c("state") + " = '" + ir.ImportStateFailed + "', " + c("problemCode") + " = " + d.text(1) + ", " + c("problemDetail") + " = " + d.text(2) +
			", " + c("finishedAt") + " = " + d.now() + " WHERE " + c("state") + " IN " + active + " AND " + c("movedAt") + " < " + d.ago(3),
		Ended: "SELECT " + d.object([]pair{{"id", c("id"), ""}, {"importer", c("importer"), ""}, {"partCount", c("partCount"), "number"}}) + " FROM " + table +
			" WHERE " + c("state") + " IN " + ended + " AND " + c("filesKept") + " ORDER BY " + c("movedAt") + " LIMIT " + d.number(1),
		Forget: "UPDATE " + table + " SET " + c("filesKept") + " = " + falseOf(d) + " WHERE " + c("id") + " = " + d.uuid(1),
		Prune: "DELETE FROM " + table + " WHERE " + c("id") + " IN (SELECT " + c("id") + " FROM " + table + " WHERE " + c("importer") + " = " + d.text(1) +
			" AND " + c("state") + " IN " + ended + " AND NOT " + c("filesKept") + " AND " + c("finishedAt") + " < " + d.ago(2) + " LIMIT " + d.number(3) + ")",
	}
	return s
}

func countValues(values []string) int {
	n := 0
	for _, v := range values {
		if strings.ContainsAny(v, "$?") {
			n++
		}
	}
	return n
}

func trueOf(d dialect) string {
	if _, ok := d.(postgres); ok {
		return "true"
	}
	return "1"
}

func falseOf(d dialect) string {
	if _, ok := d.(postgres); ok {
		return "false"
	}
	return "0"
}
