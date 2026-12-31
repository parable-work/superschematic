package sqlmigrate

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// postgresDialect plans for Postgres. Its ALTER TABLE makes every change
// in place, so it never rebuilds a table. On a table the previous version
// has, it uses the online forms: an index built concurrently outside a
// transaction, a foreign key or a NOT NULL added through a NOT VALID
// constraint validated in a later transaction, a unique constraint added
// over an index built concurrently. A table the plan creates is empty and
// gets the plain forms. Statements set no lock_timeout: the runner sets it.
type postgresDialect struct{}

func (postgresDialect) name() Dialect { return Postgres }

func (postgresDialect) canAlter(*change) bool { return true }

func (postgresDialect) rebuild(*tableRebuild) (rendered, error) {
	return rendered{}, errors.New("sqlmigrate: postgres alters every table in place")
}

var q = sqlutil.QuoteIdentifier

// literal renders a SQL string literal.
var literal = sqlutil.QuoteLiteral

// quoteList quotes each name and joins them with commas.
func quoteList(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = q(name)
	}
	return strings.Join(quoted, ", ")
}

// stepFor starts a transactional step of c with statements.
func stepFor(c *change, statements ...string) *Step {
	return &Step{Op: string(c.op), Subject: c.subject, Statements: statements, Transactional: true}
}

// blocking adds the blocking hazard to a step.
func blocking(step *Step, reason string) {
	step.Hazards = append(step.Hazards, &Hazard{
		ID:      HazardID(HazardBlocking, step.Subject, ""),
		Class:   HazardBlocking,
		Subject: step.Subject,
		Reason:  reason,
	})
}

func (p postgresDialect) render(c *change) (rendered, error) {
	switch c.op {
	case opCreateExtension:
		return one(stepFor(c, "CREATE EXTENSION IF NOT EXISTS "+q(c.name))), nil
	case opCreateSchema:
		return one(stepFor(c, "CREATE SCHEMA IF NOT EXISTS "+q(c.name))), nil
	case opRenameTable:
		return one(stepFor(c, "ALTER TABLE "+q(c.oldName)+" RENAME TO "+q(c.name))), nil
	case opRenameColumn:
		return one(stepFor(c, "ALTER TABLE "+q(c.table)+" RENAME COLUMN "+q(c.oldName)+" TO "+q(c.name))), nil
	case opRenameConstraint:
		return one(stepFor(c, "ALTER TABLE "+q(c.table)+" RENAME CONSTRAINT "+q(c.oldName)+" TO "+q(c.name))), nil
	case opRenameIndex:
		return one(stepFor(c, "ALTER INDEX "+q(c.oldName)+" RENAME TO "+q(c.name))), nil
	case opRenameFunction:
		return one(stepFor(c, "ALTER FUNCTION "+q(c.oldName)+"("+c.oldFunc.Arguments+") RENAME TO "+q(c.name))), nil
	case opRenameTrigger:
		return one(stepFor(c, "ALTER TRIGGER "+q(c.oldName)+" ON "+q(c.table)+" RENAME TO "+q(c.name))), nil
	case opCreateTable:
		return one(stepFor(c, createTableSQL(c.tableDef)...)), nil
	case opAddColumn:
		return one(p.addColumn(c)), nil
	case opDropNotNull:
		return one(stepFor(c, "ALTER TABLE "+q(c.table)+" ALTER COLUMN "+q(c.column.Name)+" DROP NOT NULL")), nil
	case opSetDefault:
		return one(stepFor(c, "ALTER TABLE "+q(c.table)+" ALTER COLUMN "+q(c.column.Name)+" SET DEFAULT "+c.column.Default)), nil
	case opDropDefault:
		return one(stepFor(c, "ALTER TABLE "+q(c.table)+" ALTER COLUMN "+q(c.column.Name)+" DROP DEFAULT")), nil
	case opAlterColumnType, opRegenerateColumn:
		return one(p.alter(c)), nil
	case opCreateIndex, opReplaceIndex:
		return one(p.index(c)), nil
	case opAddUnique:
		return p.addUnique(c), nil
	case opAddForeignKey, opReplaceFK:
		return p.foreignKey(c), nil
	case opAddCheck, opReplaceCheck:
		return p.check(c), nil
	case opDropCheck:
		return one(stepFor(c, "ALTER TABLE "+q(c.table)+" DROP CONSTRAINT "+q(c.oldCheck.Name))), nil
	case opRunRawSQL:
		return one(stepFor(c, c.raw.Statements...)), nil
	case opUndoRawSQL:
		if len(c.oldRaw.Down) == 0 {
			return noSQL(c), nil
		}
		return one(stepFor(c, c.oldRaw.Down...)), nil
	case opCreateFunction:
		return one(stepFor(c, c.function.Definition)), nil
	case opReplaceFunction:
		var statements []string
		locks := c.locks
		if c.backfill {
			locks = c.trigger.Table
		}
		if locks != "" {
			statements = append(statements, "LOCK TABLE "+q(locks)+" IN SHARE ROW EXCLUSIVE MODE")
		}
		if c.oldFunc.Arguments != c.function.Arguments {
			statements = append(statements, "DROP FUNCTION "+q(c.function.Name)+"("+c.oldFunc.Arguments+")")
		}
		statements = append(statements, c.function.Definition)
		if c.backfill {
			statements = append(statements, c.backfillStatements()...)
			return one(backfillStep(stepFor(c, statements...), c)), nil
		}
		return one(stepFor(c, statements...)), nil
	case opCreateTrigger:
		if c.backfill {
			return one(backfillStep(stepFor(c, append([]string{c.trigger.Definition}, c.backfillStatements()...)...), c)), nil
		}
		return one(stepFor(c, c.trigger.Definition)), nil
	case opReplaceTrigger:
		if c.backfill {
			return one(backfillStep(stepFor(c, append([]string{"DROP TRIGGER " + q(c.trigger.Name) + " ON " + q(c.table), c.trigger.Definition}, c.backfillStatements()...)...), c)), nil
		}
		return one(stepFor(c, "DROP TRIGGER "+q(c.trigger.Name)+" ON "+q(c.table), c.trigger.Definition)), nil
	case opSeedHistory:
		return one(p.seedHistory(c)), nil
	case opCreatePolicy:
		return one(stepFor(c, createPolicySQL(c.table, c.policy))), nil
	case opReplacePolicy:
		return one(stepFor(c,
			"DROP POLICY "+q(c.oldPolicy.Name)+" ON "+q(c.table),
			createPolicySQL(c.table, c.policy),
		)), nil
	case opEnableRLS:
		var statements []string
		if !c.forceOnly {
			statements = append(statements, "ALTER TABLE "+q(c.table)+" ENABLE ROW LEVEL SECURITY")
		}
		if c.forceOnly || (c.tableDef != nil && c.tableDef.ForceRLS) {
			statements = append(statements, "ALTER TABLE "+q(c.table)+" FORCE ROW LEVEL SECURITY")
		}
		return one(stepFor(c, statements...)), nil
	case opDisableRLS:
		var statements []string
		if c.forceOnly || c.hadForce {
			statements = append(statements, "ALTER TABLE "+q(c.table)+" NO FORCE ROW LEVEL SECURITY")
		}
		if !c.forceOnly {
			statements = append(statements, "ALTER TABLE "+q(c.table)+" DISABLE ROW LEVEL SECURITY")
		}
		return one(stepFor(c, statements...)), nil
	case opDropPolicy:
		return one(stepFor(c, "DROP POLICY "+q(c.oldPolicy.Name)+" ON "+q(c.table))), nil
	case opSeedRole:
		return one(stepFor(c, c.role.Insert)), nil
	case opUpdateRole:
		return one(stepFor(c, c.role.Update)), nil
	case opSeedRow:
		return one(stepFor(c, c.row.Insert)), nil
	case opCreateView, opCreateMaterializedView:
		return one(stepFor(c, createViewSQL(c.view)...)), nil
	case opReplaceView, opReplaceMaterializedView:
		return one(stepFor(c, append([]string{dropViewSQL(c.oldView)}, createViewSQL(c.view)...)...)), nil
	case opCommentOnTable:
		return one(stepFor(c, "COMMENT ON TABLE "+q(c.table)+" IS "+literal(c.tableDef.Comment))), nil
	case opGraphContent, opEnumContract:
		return noSQL(c), nil
	case opSetNotNull:
		return p.setNotNull(c), nil
	case opDropView, opDropMaterializedView:
		return one(stepFor(c, dropViewSQL(c.oldView))), nil
	case opDropTrigger:
		return one(stepFor(c, append([]string{"DROP TRIGGER " + q(c.oldTrigger.Name) + " ON " + q(c.table)}, c.cleanupStatements()...)...)), nil
	case opDropFunction:
		return one(stepFor(c, "DROP FUNCTION "+q(c.oldFunc.Name)+"("+c.oldFunc.Arguments+")")), nil
	case opDropForeignKey:
		return one(stepFor(c, "ALTER TABLE "+q(c.table)+" DROP CONSTRAINT "+q(c.foreignKey.Name))), nil
	case opDropUnique:
		return one(stepFor(c, "ALTER TABLE "+q(c.table)+" DROP CONSTRAINT "+q(c.constraint.Name))), nil
	case opDropIndex:
		return one(stepFor(c, "DROP INDEX "+q(c.index.Name))), nil
	case opDropColumn:
		return one(stepFor(c, "ALTER TABLE "+q(c.table)+" DROP COLUMN "+q(c.column.Name))), nil
	case opDropTable:
		return one(stepFor(c, "DROP TABLE "+q(c.table))), nil
	}
	return rendered{}, fmt.Errorf("sqlmigrate: postgres cannot render %s", c.op)
}

// columnSQL is a column's definition in CREATE TABLE and ADD COLUMN.
func columnSQL(col *Column) string {
	if col.Generated != "" {
		return q(col.Name) + " " + col.Type + " GENERATED ALWAYS AS (" + col.Generated + ") STORED"
	}
	def := q(col.Name) + " " + col.Type
	if col.Default != "" {
		def += " DEFAULT " + col.Default
	}
	if !col.Nullable {
		def += " NOT NULL"
	}
	return def
}

// createTableSQL creates a table with its primary key and unique
// constraints, under the names the model gives them, its partitions and
// its comment.
func createTableSQL(t *Table) []string {
	var lines []string
	for _, col := range t.Columns {
		lines = append(lines, "  "+columnSQL(col))
	}
	if t.PrimaryKey != nil {
		lines = append(lines, "  CONSTRAINT "+q(t.PrimaryKey.Name)+" PRIMARY KEY ("+quoteList(t.PrimaryKey.Columns)+")")
	}
	for _, u := range t.Uniques {
		lines = append(lines, "  CONSTRAINT "+q(u.Name)+" UNIQUE ("+quoteList(u.Columns)+")")
	}
	for _, c := range t.Checks {
		lines = append(lines, "  CONSTRAINT "+q(c.Name)+" CHECK ("+c.spec().Expression(q)+")")
	}
	create := "CREATE TABLE " + q(t.Name) + " (\n" + strings.Join(lines, ",\n") + "\n)"
	if t.PartitionBy != "" {
		create += " PARTITION BY " + t.PartitionBy
	}
	statements := []string{create}
	for _, part := range t.Partitions {
		bound := part.Bound
		if bound != "DEFAULT" {
			bound = "FOR VALUES " + bound
		}
		statements = append(statements, "CREATE TABLE "+q(part.Name)+" PARTITION OF "+q(t.Name)+" "+bound)
	}
	if t.Comment != "" {
		statements = append(statements, "COMMENT ON TABLE "+q(t.Name)+" IS "+literal(t.Comment))
	}
	return statements
}

// volatileDefaults are the defaults Postgres evaluates per row, so adding a
// column with one rewrites the table.
var volatileDefaults = []string{"gen_random_uuid()", "clock_timestamp()", "random()", "uuid_generate_v4()", "timeofday()"}

func (postgresDialect) addColumn(c *change) *Step {
	step := stepFor(c, "ALTER TABLE "+q(c.table)+" ADD COLUMN "+columnSQL(c.column))
	switch {
	case c.column.Generated != "":
		blocking(step, fmt.Sprintf("Adding a stored generated column rewrites %s under an ACCESS EXCLUSIVE lock.", c.table))
	default:
		for _, fn := range volatileDefaults {
			if strings.Contains(strings.ToLower(c.column.Default), fn) {
				blocking(step, fmt.Sprintf("The default %s is volatile, so adding the column rewrites %s under an ACCESS EXCLUSIVE lock.",
					c.column.Default, c.table))
				break
			}
		}
	}
	return step
}

// alter renders column type changes and generated column changes, with the
// views that read them dropped first and created again last. Each table's
// changes are one ALTER TABLE, so the table is rewritten once: Postgres
// drops, then changes types, then adds.
func (postgresDialect) alter(c *change) *Step {
	a := c.alter
	var statements []string
	for _, p := range a.dropRawSQL {
		statements = append(statements, p.Down...)
	}
	for _, v := range a.dropViews {
		statements = append(statements, dropViewSQL(v))
	}
	var tables []string
	actions := map[string][]string{}
	act := func(table, action string) {
		if _, ok := actions[table]; !ok {
			tables = append(tables, table)
		}
		actions[table] = append(actions[table], action)
	}
	rewrites := false
	for _, g := range a.regenerate {
		act(g.table, "DROP COLUMN "+q(g.before.Name))
		rewrites = true
	}
	for _, r := range a.retypes {
		col := q(r.after.Name)
		if r.before.Default != "" {
			act(r.table, "ALTER COLUMN "+col+" DROP DEFAULT")
		}
		alterType := "ALTER COLUMN " + col + " TYPE " + r.after.Type
		if r.conv.kind != convertCoercible {
			alterType += " USING " + col + "::" + r.after.Type
			rewrites = true
		}
		act(r.table, alterType)
		if r.after.Default != "" {
			act(r.table, "ALTER COLUMN "+col+" SET DEFAULT "+r.after.Default)
		}
	}
	for _, g := range a.regenerate {
		act(g.table, "ADD COLUMN "+columnSQL(g.after))
	}
	for _, table := range tables {
		statements = append(statements, "ALTER TABLE "+q(table)+"\n  "+strings.Join(actions[table], ",\n  "))
	}
	for _, v := range a.createViews {
		statements = append(statements, createViewSQL(v)...)
	}
	for _, p := range a.runRawSQL {
		statements = append(statements, p.Statements...)
	}
	step := stepFor(c, statements...)
	if rewrites {
		blocking(step, fmt.Sprintf("The change rewrites %s and rebuilds its indexes under an ACCESS EXCLUSIVE lock.",
			strings.Join(tables, ", ")))
	}
	return step
}

// indexSQL creates an index, concurrently or not.
func indexSQL(table string, idx *Index, concurrently bool) string {
	var b strings.Builder
	b.WriteString("CREATE ")
	if idx.Unique {
		b.WriteString("UNIQUE ")
	}
	b.WriteString("INDEX ")
	if concurrently {
		b.WriteString("CONCURRENTLY ")
	}
	method := idx.Method
	if method == "" {
		method = "BTREE"
	}
	fmt.Fprintf(&b, "%s ON %s USING %s (%s)", q(idx.Name), q(table), method, idx.keysSQL(q))
	if len(idx.Include) > 0 {
		b.WriteString(" INCLUDE (" + quoteList(idx.Include) + ")")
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
	return b.String()
}

// index creates or replaces an index. On a table the previous version has
// it is built concurrently, outside a transaction, except on a partitioned
// table, where Postgres cannot, and for an index that declares
// concurrently: false (D83). One that replaces another is built under a name
// of its own. Once it stands the two change names in one statement, and then
// the old one goes. So whatever stops the step, an index of the name is there,
// and what it holds unique stays so.
func (postgresDialect) index(c *change) *Step {
	name := q(c.index.Name)
	if c.created || c.partitioned || c.index.InTransaction {
		var statements []string
		if c.op == opReplaceIndex {
			statements = append(statements, "DROP INDEX "+name)
		}
		step := stepFor(c, append(statements, indexSQL(c.table, c.index, false))...)
		switch {
		case c.created:
		case c.partitioned:
			blocking(step, fmt.Sprintf("%s is partitioned, so the index is built without CONCURRENTLY and blocks writes to it for the length of the build.", c.table))
		default:
			blocking(step, fmt.Sprintf("The index declares concurrently: false, so it is built inside the step's transaction and blocks writes to %s for the length of the build.", c.table))
		}
		return step
	}
	var statements, recovery []string
	if c.dedupe != nil {
		statements = append(statements, dedupeSQL(c.table, c.dedupe, "now()", q))
	}
	built := *c.index
	if c.op == opReplaceIndex {
		built.Name = c.building
	}
	statements = append(statements, indexSQL(c.table, &built, true))
	recovery = append(recovery, "DROP INDEX CONCURRENTLY IF EXISTS "+q(built.Name))
	if c.op == opReplaceIndex {
		dropOld := "DROP INDEX CONCURRENTLY IF EXISTS " + q(c.leaving)
		statements = append(statements,
			doSQL("BEGIN ALTER INDEX IF EXISTS "+name+" RENAME TO "+q(c.leaving)+"; ALTER INDEX "+q(built.Name)+" RENAME TO "+name+"; END"),
			dropOld)
		recovery = append(recovery, dropOld)
	}
	step := stepFor(c, statements...)
	step.Transactional = false
	step.Recovery = recovery
	return step
}

// addUnique adds a unique constraint to a table the previous version has:
// its index is built concurrently, then the constraint takes it over.
func (postgresDialect) addUnique(c *change) rendered {
	u := c.constraint
	build := &Step{
		Op:      "buildUniqueIndex",
		Subject: c.subject,
		Statements: []string{
			"CREATE UNIQUE INDEX CONCURRENTLY " + q(u.Name) + " ON " + q(c.table) + " USING BTREE (" + quoteList(u.Columns) + ")",
		},
		Recovery: []string{"DROP INDEX CONCURRENTLY IF EXISTS " + q(u.Name)},
	}
	attach := stepFor(c, "ALTER TABLE "+q(c.table)+" ADD CONSTRAINT "+q(u.Name)+" UNIQUE USING INDEX "+q(u.Name))
	return rendered{steps: []*Step{build, attach}, main: 0}
}

// foreignKeySQL adds a foreign key, NOT VALID when it is validated later.
func foreignKeySQL(table string, fk *ForeignKey, notValid bool) string {
	s := "ALTER TABLE " + q(table) + " ADD CONSTRAINT " + q(fk.Name) +
		" FOREIGN KEY (" + quoteList(fk.Columns) + ") REFERENCES " + q(fk.RefTable) + " (" + quoteList(fk.RefColumns) + ")" +
		" ON DELETE " + fk.OnDelete
	if fk.OnDelete == "SET NULL" && len(fk.SetNullColumns) > 0 {
		s += " (" + quoteList(fk.SetNullColumns) + ")"
	}
	if fk.Deferrable {
		s += " DEFERRABLE INITIALLY IMMEDIATE"
	}
	if notValid {
		s += " NOT VALID"
	}
	return s
}

func createPolicySQL(table string, p *Policy) string {
	return "CREATE POLICY " + q(p.Name) + " ON " + q(table) +
		"\n  USING (" + p.Using + ")\n  WITH CHECK (" + p.WithCheck + ")"
}

// foreignKey adds or replaces a foreign key. On a table the previous
// version has, it is added NOT VALID, which takes its locks only briefly,
// and validated in a step of its own, which reads the table without
// blocking writes.
func (postgresDialect) foreignKey(c *change) rendered {
	fk := c.foreignKey
	if c.created {
		return one(stepFor(c, foreignKeySQL(c.table, fk, false)))
	}
	var statements []string
	if c.op == opReplaceFK {
		// The key being replaced already has the new key's name: the diff
		// matched it by name, or by its columns and expand renamed it.
		statements = append(statements, "ALTER TABLE "+q(c.table)+" DROP CONSTRAINT "+q(fk.Name))
	}
	add := stepFor(c, append(statements, foreignKeySQL(c.table, fk, true))...)
	validate := stepFor(c, "ALTER TABLE "+q(c.table)+" VALIDATE CONSTRAINT "+q(fk.Name))
	validate.Op = "validateForeignKey"
	return rendered{steps: []*Step{add, validate}, main: 1}
}

// check adds or replaces a CHECK constraint (D83). On a table the plan
// creates, CREATE TABLE declares it. On a table the previous version has,
// it is added NOT VALID, which takes its lock only briefly, and validated in
// a step of its own, which reads the table without blocking writes.
//
// Until somebody repairs it, a row that breaks it can change in no column. So
// one that comes in contract, over rows of the previous version, looks for such
// a row first: the plan stops, and the table is as it was. A server may write
// one between the look and the constraint. The validation finds it, and leaves
// the table without the constraint, or with the one that was there: hence it
// ends its transaction itself, and its recovery adds the constraint again.
func (postgresDialect) check(c *change) rendered {
	ck := c.check
	if c.created {
		return rendered{}
	}
	table, name := q(c.table), q(ck.Name)
	var statements []string
	if c.phase == Contract {
		statements = append(statements, refuseRowsSQL(c))
	}
	constraint := func(ck *Check) string {
		return "ADD CONSTRAINT " + name + " CHECK (" + ck.spec().Expression(q) + ") NOT VALID"
	}
	put, undo := constraint(ck), "DROP CONSTRAINT IF EXISTS "+name
	if c.op == opReplaceCheck {
		put, undo = "DROP CONSTRAINT "+name+", "+put, undo+", "+constraint(c.oldCheck)
	}
	add := stepFor(c, append(statements, "ALTER TABLE "+table+" "+put)...)
	validate := stepFor(c, "ALTER TABLE "+table+" VALIDATE CONSTRAINT "+name)
	validate.Op = "validateCheck"
	if c.phase == Contract {
		whole := validate.Statements[0]
		back := []string{"ALTER TABLE " + table + " " + undo}
		if c.op == opReplaceCheck {
			back = append(back, whole)
		}
		validate.Transactional = false
		validate.Recovery = slices.Concat(back, add.Statements)
		validate.Statements = []string{doSQL("BEGIN BEGIN " + whole + "; RETURN; EXCEPTION WHEN check_violation THEN NULL; END; " +
			strings.Join(append(back, brokenSQL(c)), "; COMMIT; ") + "; END")}
	}
	return rendered{steps: []*Step{add, validate}, main: 1}
}

// refuseRowsSQL fails, as VALIDATE CONSTRAINT would, when a row of the check's
// table breaks it. The validation sees every row, and a query only those that
// the table's row-level security shows it, so this one asks across tenants.
func refuseRowsSQL(c *change) string {
	ck, across := c.check, ""
	if c.hidden {
		across = "PERFORM set_config('app.tenant_bypass', 'on', true); "
	}
	return doSQL("BEGIN " + across + "IF EXISTS (SELECT FROM " + q(c.table) + " WHERE (" + ck.spec().Expression(q) + ") IS FALSE) THEN " + brokenSQL(c) + "; END IF; END")
}

// brokenSQL says of a row what VALIDATE CONSTRAINT says of it.
func brokenSQL(c *change) string {
	return "RAISE check_violation USING MESSAGE = " + sqlutil.QuoteLiteral("check constraint "+c.check.Name+" of "+c.table+" is violated by some row") +
		", TABLE = " + sqlutil.QuoteLiteral(c.table) + ", CONSTRAINT = " + sqlutil.QuoteLiteral(c.check.Name)
}

// doSQL runs a block of PL/pgSQL, between dollar quotes that it does not hold.
func doSQL(block string) string {
	quote := "$$"
	for n := 1; strings.Contains(block, quote); n++ {
		quote = fmt.Sprintf("$do%d$", n)
	}
	return "DO " + quote + " " + block + " " + quote
}

// setNotNull makes a column of a table the previous version has NOT NULL
// without holding an exclusive lock for a scan: a CHECK constraint is
// added NOT VALID and validated, and SET NOT NULL then uses it instead of
// scanning the table.
func (postgresDialect) setNotNull(c *change) rendered {
	check := q(makeObjectName(c.table, c.column.Name, "not_null_check"))
	table, col := q(c.table), q(c.column.Name)
	add := stepFor(c, "ALTER TABLE "+table+" ADD CONSTRAINT "+check+" CHECK ("+col+" IS NOT NULL) NOT VALID")
	add.Op = "addNotNullCheck"
	validate := stepFor(c, "ALTER TABLE "+table+" VALIDATE CONSTRAINT "+check)
	validate.Op = "validateNotNullCheck"
	set := stepFor(c,
		"ALTER TABLE "+table+" ALTER COLUMN "+col+" SET NOT NULL",
		"ALTER TABLE "+table+" DROP CONSTRAINT "+check)
	return rendered{steps: []*Step{add, validate, set}, main: 1}
}

// seedHistory creates the history triggers of a table that becomes
// versioned and, in the same transaction, records one image of every row
// it holds, at the row's version. The triggers' lock keeps every write out
// until the transaction commits, so no write is missed or recorded twice.
func (postgresDialect) seedHistory(c *change) *Step {
	s := c.seed
	var statements []string
	for _, t := range s.triggers {
		if s.replaced[t.Name] {
			statements = append(statements, "DROP TRIGGER "+q(t.Name)+" ON "+q(t.Table))
		}
		statements = append(statements, t.Definition)
	}
	key := q(s.source.PrimaryKey.Columns[0])
	image := "to_jsonb(src)"
	if len(s.source.HistoryExclude) > 0 {
		excluded := make([]string, len(s.source.HistoryExclude))
		for i, col := range s.source.HistoryExclude {
			excluded[i] = literal(col)
		}
		image += " - ARRAY[" + strings.Join(excluded, ", ") + "]"
	}
	if columnNamed(s.history, ir.TenantIDColumn) != nil {
		tenantCol := q(ir.TenantIDColumn)
		statements = append(statements, fmt.Sprintf(
			"INSERT INTO %s (%s, %s, _version, operation, data)\nSELECT src.%s, src.%s, src._version, 'INSERT', %s\nFROM %s AS src",
			q(s.history.Name), tenantCol, key, tenantCol, key, image, q(s.source.Name)))
	} else {
		statements = append(statements, fmt.Sprintf(
			"INSERT INTO %s (%s, _version, operation, data)\nSELECT src.%s, src._version, 'INSERT', %s\nFROM %s AS src",
			q(s.history.Name), key, key, image, q(s.source.Name)))
	}
	step := stepFor(c, statements...)
	blocking(step, fmt.Sprintf("Seeding %s writes one image of every row of %s while the new triggers' lock blocks writes to it.",
		s.history.Name, s.source.Name))
	return step
}

// backfillStep marks step, which creates c's @enqueueOnChange trigger and
// then enqueues a message for each row of its table that meets the
// trigger's conditions (D88), blocking: the trigger's lock keeps every
// write out until the transaction commits, so no row is missed or
// enqueued twice, and the insert takes time that grows with the table.
// On SQLite the step holds the database's write lock as long.
func backfillStep(step *Step, c *change) *Step {
	if c.trigger.BackfillNote != "" {
		blocking(step, c.trigger.BackfillNote)
		return step
	}
	table := c.table
	if table == "" {
		table = c.trigger.Table
	}
	if !c.whenBackfill {
		blocking(step, fmt.Sprintf(
			"Backfilling %s enqueues a message for every row of %s that meets its conditions while the new trigger's lock blocks writes to %s; for a large table, add the trigger without backfill and run stack queue backfill.",
			c.trigger.Name, table, table))
		return step
	}
	blocking(step, fmt.Sprintf(
		"Backfilling %s after its when conditions changed enqueues a message for every row of %s that meets the new conditions while the step's lock blocks writes to %s; for a large table, change when without backfillOnWhenChange and run stack queue backfill.",
		c.trigger.Name, table, table))
	return step
}

// qualifiedView is a view's schema-qualified name, or its name alone for a
// view beside the tables in the search_path's schema (D90).
func qualifiedView(v *View) string {
	if v.Schema == "" {
		return q(v.Name)
	}
	return q(v.Schema) + "." + q(v.Name)
}

// dropViewSQL renders DROP VIEW or DROP MATERIALIZED VIEW for v (#664).
func dropViewSQL(v *View) string {
	if v.Materialized {
		return "DROP MATERIALIZED VIEW " + qualifiedView(v)
	}
	return "DROP VIEW " + qualifiedView(v)
}

// createViewSQL creates a view and its comments, as its owner when it has
// one: SET LOCAL ROLE lasts until the transaction ends, and RESET ROLE
// gives the runner its own role back for the rest of it.
func createViewSQL(v *View) []string {
	var statements []string
	if v.Owner != "" {
		statements = append(statements, "SET LOCAL ROLE "+q(v.Owner))
	}
	statements = append(statements, v.Definition...)
	if v.Owner != "" {
		statements = append(statements, "RESET ROLE")
	}
	return statements
}
