package sqlmigrate

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	ir "github.com/parable-work/superschematic/ir"
)

// dialect is what one database contributes to a plan (D27). The diff is
// shared: it matches two models, finds the changes, puts each in its phase
// and order, and computes the hazards every dialect shares (destructive,
// compat, data-dependent, api-breaking, history, raw-sql). A dialect
// supplies the rest:
//
//   - the model: what its create.sql creates, with types in its spelling
//     and the definitions of the derived objects;
//   - how one of its types converts to another;
//   - which changes its ALTER TABLE makes in place;
//   - the SQL of each step, and the hazards only it knows: blocking, and
//     copy-table for a table it rebuilds.
//
// The planner calls canAlter on every change to a table the previous
// version has. A change the dialect can make goes to render on its own.
// When the dialect cannot make one of a phase's changes to a table, the
// table is rebuilt by copying it, together with every table that
// references it, directly or through another table: dropping the old table
// would otherwise run the ON DELETE actions of the tables that reference
// it. Every change the phase makes to those tables but the renames of the
// tables and their columns goes to rebuild together (tableRebuild), so a
// dialect whose ALTER TABLE is narrow (SQLite) copies a table at most once
// per phase however many of its columns change.
type dialect interface {
	// name is the dialect's name in models and plans.
	name() Dialect

	// model resolves a DB service's schema to its model: exactly what the
	// dialect's create.sql creates for opts.
	model(schema *ir.Schema, opts sqlgen.Options, out *sqlgen.DDLOutput) (*Model, error)

	// convert classifies changing a column from one type to another, both
	// in the dialect's spelling, with what each holds (Column.Holds).
	convert(from, to *Column) conversion

	// canAlter reports whether the dialect changes a table that already
	// exists by c in place. It is only asked about changes to such a table,
	// including dropping the foreign key that closes a reference cycle
	// among the tables the plan drops: a dialect that cannot drops the
	// cycle's tables in one step instead.
	canAlter(c *change) bool

	// render turns one change into its steps, in order. Every step has its
	// SQL, its transactional flag and recovery, and the dialect's own
	// hazards; the planner adds the change's shared hazards to the step
	// rendered.main names and sets each step's phase and index.
	render(c *change) (rendered, error)

	// rebuild turns a tableRebuild into the steps that rebuild its tables by
	// copying them. The planner adds every change's shared hazards to the
	// step rendered.main names.
	rebuild(rb *tableRebuild) (rendered, error)
}

// tableRebuild is the tables one step of a phase rebuilds by copying them:
// each table with a change the dialect cannot make in place, and every
// table that references one of them, directly or through another table.
type tableRebuild struct {
	// at is the change whose place in the plan the step takes: the first
	// change of the phase the dialect cannot make in place to one of the
	// tables. The step's subject is its table.
	at *change
	// tables are the tables the step rebuilds, by name.
	tables []*rebuiltTable
	// changes are every change of the phase the step makes, in plan order:
	// each change to one of the tables but the renames of the tables and
	// their columns, which run first and in place.
	changes []*change
	// triggers are the triggers the phase leaves on each table the step
	// keeps, by table, which a dialect whose drop of a table drops its
	// triggers creates again (D80).
	triggers map[string][]*Trigger
	// dropRawSQL are the dependent raw SQL pieces whose Down statements must
	// run before dropping and renaming the rebuilt tables, in reverse run
	// order (D83).
	dropRawSQL []*RawSQL
	// takeDown are the triggers on other tables that name one of these: the
	// step drops them before it copies, and creates bringBack after
	// (takeDownTriggers).
	takeDown, bringBack []*Trigger
}

// rebuiltTable is one table of a tableRebuild.
type rebuiltTable struct {
	name string
	// before is the table as the phase finds it, with the renames applied.
	// after is the table as the phase leaves it, or nil when the phase
	// drops it: the step drops it with the tables it references.
	before, after *Table
}

// rendered is a change, or a table's rebuild, as steps.
type rendered struct {
	steps []*Step
	// main indexes the step that carries the shared hazards: the one that
	// fails when the data does not allow the change, where there is one.
	main int
}

// one is a change rendered as a single step.
func one(step *Step) rendered {
	return rendered{steps: []*Step{step}}
}

// noSQL is a change that changes nothing in the database, rendered as a
// step with no statements, in every dialect: the step carries the change's
// hazards, and the runner logs it like any other.
func noSQL(c *change) rendered {
	return one(&Step{Op: string(c.op), Subject: c.subject, Statements: []string{}, Transactional: true})
}

// conversionKind classifies a column type change (D27).
type conversionKind int

const (
	// convertSame: the types are the same.
	convertSame conversionKind = iota
	// convertCoercible: the stored values are already valid in the new
	// type, so the table and its indexes are kept as they are.
	convertCoercible
	// convertRewrite: every value converts, but the table is rewritten.
	convertRewrite
	// convertMayFail: the cast fails on values the new type cannot hold.
	convertMayFail
	// convertImpossible: there is no cast, so the change cannot be planned.
	convertImpossible
)

// conversion is how a dialect converts one column type to another.
type conversion struct {
	kind conversionKind
	// lossy is set when the cast keeps a different value than it was given:
	// a narrowing cast that truncates or rounds.
	lossy bool
	// loss says what a lossy cast loses, ending the destructive hazard's
	// sentence. Empty gives the hazard its usual reason.
	loss string
}

// dialects are the dialects the planner knows, by name.
var dialects = map[Dialect]dialect{
	Postgres: postgresDialect{},
	SQLite:   sqliteDialect{},
}

// dialectFor returns the dialect named d.
func dialectFor(d Dialect) (dialect, error) {
	if impl, ok := dialects[d]; ok {
		return impl, nil
	}
	return nil, fmt.Errorf("sqlmigrate: unknown dialect %q", d)
}

// BuildModel resolves a DB service's schema to its model in dialect. opts
// are the sqlgen options a build passes (service name, dependencies, view
// owner, naming); the model holds exactly what sqlgen.Generate and
// create.sql produce for them. A schema with no tables gives a model with
// no objects. A schema that uses a feature the dialect does not support
// fails, with the feature and the dialect named. The model of a schema that
// borrows another service's types holds none of their tables (#1325).
func BuildModel(schema *ir.Schema, opts sqlgen.Options, dialect Dialect) (*Model, error) {
	model, _, err := buildModel(schema, opts, dialect)
	return model, err
}

// BuildModelWithBorrowed resolves both the service's model and the tables
// it borrows from the same DDL. The dialect models only lower owned tables.
func BuildModelWithBorrowed(schema *ir.Schema, opts sqlgen.Options, dialect Dialect) (*Model, []*Table, error) {
	model, out, err := buildModel(schema, opts, dialect)
	if err != nil || out == nil {
		return model, nil, err
	}
	tables, err := borrowedTables(schema, out, dialect)
	return model, tables, err
}

func buildModel(schema *ir.Schema, opts sqlgen.Options, dialect Dialect) (*Model, *sqlgen.DDLOutput, error) {
	impl, err := dialectFor(dialect)
	if err != nil {
		return nil, nil, err
	}
	out, err := sqlgen.Generate(schema, opts)
	if err != nil {
		return nil, nil, err
	}
	model, err := impl.model(schema, opts, out)
	if err != nil {
		return nil, nil, err
	}
	markDocuments(schema, model)
	return model, out, checkBorrowed(schema, model)
}

// markDocuments marks the columns that store a RichText field (#1348), by
// the field each column records as its origin.
func markDocuments(schema *ir.Schema, model *Model) {
	fields := map[string]bool{}
	for _, td := range schema.Types {
		for _, field := range td.Fields {
			if field.IsRichText() {
				fields[td.Name+"."+field.Name] = true
			}
		}
	}
	if len(fields) == 0 {
		return
	}
	for _, table := range model.Tables {
		for _, column := range table.Columns {
			column.document = fields[column.Origin]
		}
	}
}

// dialectTitles name each dialect in the header of CreateSQL's script.
var dialectTitles = map[Dialect]string{Postgres: "PostgreSQL", SQLite: "SQLite"}

// CreateSQL renders the plan from an empty database to model as one SQL
// script: SQLite's create.sql (D27). A header comment names the service and
// the model's hash; then come the statements of each step in order, each
// ending with a semicolon, with a blank line between steps.
func CreateSQL(model *Model) (string, error) {
	plan, err := Diff(nil, model, Options{})
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "-- Generated %s DDL for schema: %s\n", dialectTitles[model.Dialect], model.Service)
	b.WriteString("-- This file is auto-generated. Do not edit manually.\n")
	fmt.Fprintf(&b, "-- It is the migration plan from an empty database to model %s.\n", plan.To)
	for _, step := range plan.Steps {
		b.WriteString("\n")
		for _, statement := range step.Statements {
			b.WriteString(statement)
			b.WriteString(";\n")
		}
	}
	return b.String(), nil
}
