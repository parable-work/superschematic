package sqlmigrate

import (
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// op names an operation. It is the Op of the step a change renders to; a
// dialect that renders a change as several steps names the others itself.
type op string

const (
	opCreateExtension         op = "createExtension"
	opCreateSchema            op = "createSchema"
	opRenameTable             op = "renameTable"
	opRenameColumn            op = "renameColumn"
	opRenameConstraint        op = "renameConstraint"
	opRenameIndex             op = "renameIndex"
	opRenameFunction          op = "renameFunction"
	opRenameTrigger           op = "renameTrigger"
	opCreateTable             op = "createTable"
	opAddColumn               op = "addColumn"
	opDropNotNull             op = "dropNotNull"
	opSetDefault              op = "setDefault"
	opAlterColumnType         op = "alterColumnType"
	opRegenerateColumn        op = "regenerateColumn"
	opDropUnmodeled           op = "dropUnmodeled"
	opCreateIndex             op = "createIndex"
	opReplaceIndex            op = "replaceIndex"
	opAddUnique               op = "addUnique"
	opAddForeignKey           op = "addForeignKey"
	opReplaceFK               op = "replaceForeignKey"
	opAddCheck                op = "addCheck"
	opReplaceCheck            op = "replaceCheck"
	opRunRawSQL               op = "runRawSQL"
	opCreateFunction          op = "createFunction"
	opReplaceFunction         op = "replaceFunction"
	opCreateTrigger           op = "createTrigger"
	opReplaceTrigger          op = "replaceTrigger"
	opSeedHistory             op = "seedHistory"
	opCreateView              op = "createView"
	opReplaceView             op = "replaceView"
	opCreateMaterializedView  op = "createMaterializedView"
	opReplaceMaterializedView op = "replaceMaterializedView"
	opCommentOnTable          op = "commentOnTable"
	opGraphContent            op = "changeGraphContent"
	opEnumContract            op = "changeEnumContract"
	opSetNotNull              op = "setNotNull"
	opDropDefault             op = "dropDefault"
	opDropCheck               op = "dropCheck"
	opUndoRawSQL              op = "undoRawSQL"
	opDropView                op = "dropView"
	opDropMaterializedView    op = "dropMaterializedView"
	opDropTrigger             op = "dropTrigger"
	opDropFunction            op = "dropFunction"
	opDropForeignKey          op = "dropForeignKey"
	opDropUnique              op = "dropUnique"
	opDropIndex               op = "dropIndex"
	opDropColumn              op = "dropColumn"
	opDropTable               op = "dropTable"

	// Row-Level Security and policies on tenant-scoped tables (#923).
	opCreatePolicy  op = "createPolicy"
	opReplacePolicy op = "replacePolicy"
	opEnableRLS     op = "enableRLS"
	opDisableRLS    op = "disableRLS"
	opDropPolicy    op = "dropPolicy"

	// The roles @seedRoles keeps in a UserRole table (D88).
	opSeedRole   op = "seedRole"
	opUpdateRole op = "updateRole"

	// The rows @seedRows seeds a table with (#625).
	opSeedRow op = "seedRow"
)

// rank is a change's place in its phase. Expand runs renames, then creates
// and adds, then alterations, then indexes, constraints, functions,
// triggers, RLS policies, views and comments, then the changes of a version
// graph's content that change no table. Contract runs tightenings, then drops
// in reverse dependency order (D27). rankOf places the raw SQL between them
// (D83).
var rank = map[op]int{
	opCreateExtension:         0,
	opCreateSchema:            1,
	opRenameTable:             2,
	opRenameColumn:            3,
	opRenameConstraint:        4,
	opRenameIndex:             4,
	opRenameFunction:          5,
	opRenameTrigger:           6,
	opCreateTable:             7,
	opAddColumn:               8,
	opDropNotNull:             9,
	opSetDefault:              9,
	opDropCheck:               9,
	opAlterColumnType:         10,
	opRegenerateColumn:        10,
	opDropUnmodeled:           10,
	opCreateIndex:             11,
	opReplaceIndex:            11,
	opAddUnique:               12,
	opAddCheck:                12,
	opReplaceCheck:            12,
	opAddForeignKey:           13,
	opReplaceFK:               13,
	opCreateFunction:          14,
	opReplaceFunction:         14,
	opCreateTrigger:           15,
	opReplaceTrigger:          15,
	opSeedHistory:             15,
	opCreatePolicy:            16,
	opReplacePolicy:           16,
	opEnableRLS:               17,
	opCreateView:              18,
	opReplaceView:             18,
	opCreateMaterializedView:  18,
	opReplaceMaterializedView: 18,
	opCommentOnTable:          19,
	opRunRawSQL:               19,
	opGraphContent:            20,
	opEnumContract:            21,

	opSetNotNull:           25,
	opDropDefault:          25,
	opUndoRawSQL:           25,
	opDisableRLS:           28,
	opDropPolicy:           29,
	opDropView:             30,
	opDropMaterializedView: 30,
	opDropTrigger:          31,
	opDropFunction:         32,
	opDropForeignKey:       33,
	opDropUnique:           34,
	opDropIndex:            35,
	opDropColumn:           36,
	opDropTable:            37,

	// A role is seeded, or updated, once its table and the unique name
	// its insert's conflict reads exist; in contract, before any drop.
	opSeedRole:   19,
	opUpdateRole: 19,
	// A row is seeded once its table, its columns and every constraint
	// and trigger of the table exist, after the roles.
	opSeedRow: 19,
}

// rankOf is c's place in its phase: its op's rank, scaled so the raw SQL
// sits between ranks. A piece that runs after the tables runs after the
// alterations and before the indexes; one that runs after every object,
// after the comments; and a removed piece's down after the tightenings,
// before any drop (D83). A trigger expand drops is one that refuses a
// write (D118): it goes after the renames, by the names they leave, and
// before the functions, so its function is never replaced under it. What
// resolves the rows of an @audience table whose new parent gains its own in
// the plan goes after the parent's triggers. The history of a table that
// becomes versioned is seeded after all of these: a trigger's backfill may
// write the table's rows, or those of one that inherits from it, and each
// row's one image is of the row as they leave it, at its version.
func rankOf(c *change) int {
	switch {
	case c.op == opSeedHistory:
		return rank[opCreateTrigger]*10 + 7
	case c.afterTriggers:
		return rank[opCreateTrigger]*10 + 5
	case c.op == opDropTrigger && c.phase == Expand:
		return rank[opRenameTrigger]*10 + 5
	case c.op == opDropIndex && c.phase == Expand:
		// A vector index whose column changes type goes before the
		// change (#662).
		return rank[opAlterColumnType]*10 - 5
	case c.op == opEnableRLS && c.phase == Contract:
		return rank[opSetNotNull]*10 + 10
	case c.op == opRunRawSQL && c.raw.Position == ir.RawSQLAfterTables:
		return rank[opAlterColumnType]*10 + 5
	case c.op == opRunRawSQL, c.op == opUndoRawSQL:
		return rank[c.op]*10 + 5
	}
	return rank[c.op] * 10
}

// change is one difference between two models, in terms every dialect
// shares. Which fields are set depends on op; names are the database's at
// the time the change runs, so a table renamed in expand goes by its new
// name in every later change.
type change struct {
	op      op
	phase   Phase
	subject string
	// order breaks ties between changes of one rank: dropped tables go in
	// reverse dependency order, a generated column is added after the
	// plain columns and dropped before them, since its expression reads
	// them, an audience's cascade goes before what it comes to pass on
	// (passFirst), and everything else goes by subject.
	order int

	// table is the name of the table the change is on; created is set when
	// the plan creates it, so it is empty and takes the plain forms.
	table   string
	created bool

	// name and oldName are the object's names for a rename, a schema or an
	// extension.
	name, oldName string

	tableDef *Table
	// dropsWith are the other tables of a reference cycle a dropTable
	// change drops with tableDef, for a dialect that cannot drop the
	// foreign key that closes the cycle first.
	dropsWith []*Table

	column     *Column
	constraint *Constraint
	foreignKey *ForeignKey
	oldFK      *ForeignKey
	// check is a check the change adds or replaces, oldCheck the one it
	// replaces or drops; newColumn is set when the check's column is one the
	// plan adds, which a dialect's ADD COLUMN may declare it on.
	check     *Check
	oldCheck  *Check
	newColumn bool
	// hidden says that row-level security shows the rows of the check's table
	// to one tenant alone, in the previous version or in the new one.
	hidden bool
	// raw is a piece of raw SQL the change runs, oldRaw one it undoes.
	raw        *RawSQL
	oldRaw     *RawSQL
	index      *Index
	function   *Function
	oldFunc    *Function
	trigger    *Trigger
	oldTrigger *Trigger
	view       *View
	oldView    *View

	// alter is a column type or generated column change, with what it has
	// to take down and put back in the same step.
	alter *alteration

	// seed is a history table to fill from its source table, with the
	// triggers that record every later write.
	seed *historySeed

	// partitioned is set when the change's table is partitioned.
	partitioned bool

	// dedupe is set on the index that keeps a queue's table to one ready
	// message per key when the table exists (D80): the index's step first
	// marks done the ready messages of a key but the one the queue's
	// onDuplicate keeps, so the build finds none it refuses.
	dedupe *QueueKey

	// building and leaving are the names that a replaced index's successor and
	// the index itself have on their way.
	building, leaving string

	// backfill is set on the creation of an @enqueueOnChange trigger with
	// backfill on a table the previous model has (D88), or on a trigger or
	// trigger-function replacement whose When predicate changed with
	// backfillOnWhenChange (#667): the step runs c.backfillStatements().
	// whenBackfill distinguishes a when-change backfill from a creation
	// backfill.
	backfill     bool
	whenBackfill bool
	// resolve is run in place of the trigger's backfill, of an @audience
	// table whose inheritFrom the plan takes off (takeParent).
	resolve string
	// locks is the table whose writers the replacement of a function waits
	// for, when the change has no backfill, which locks its own (passFirst).
	locks string
	// passesTo are the tables a cascade comes to pass its own's audience on
	// to (passFirst), and within the rebuild of one of them that writes the
	// cascade with it (passWithin).
	passesTo []string
	within   *tableRebuild
	// afterTriggers has the replacement of what resolves an audience go
	// after every trigger the phase creates (resolveAudiences).
	afterTriggers bool

	// cleanup is the dropped trigger's Cleanup, when the change runs it.
	cleanup string

	// unmodeled is what a table read from a database holds that the model
	// has no form of, which the change drops by rebuilding the table (D116).
	unmodeled []string

	// role is a @seedRoles role the change inserts or updates, oldRole the
	// previous model's (D88).
	role    *RoleSeed
	oldRole *RoleSeed

	// row is a @seedRows row the change inserts (#625).
	row *SeedRow

	// policy and oldPolicy are RLS policies the change creates, replaces, or
	// drops (#923). forceOnly and hadForce track FORCE ROW LEVEL SECURITY
	// transitions on opEnableRLS / opDisableRLS.
	policy    *Policy
	oldPolicy *Policy
	forceOnly bool
	hadForce  bool

	hazards []*Hazard
}

// alteration is one or more column changes that run in one step because
// Postgres refuses each while a view, raw SQL object or generated column
// depends on the column: the dependent raw SQL pieces and views are taken
// down first and put back last, and the generated columns that read them
// are dropped and added again around the type changes.
type alteration struct {
	retypes     []*retype
	regenerate  []*regeneration
	dropViews   []*View   // as the previous model has them
	createViews []*View   // as the new model has them
	dropRawSQL  []*RawSQL // as the previous model has them, in reverse run order
	runRawSQL   []*RawSQL // as the new model has them, in run order
}

// retype changes one column's type.
type retype struct {
	table  string
	before *Column
	after  *Column
	conv   conversion
}

// regeneration drops a generated column and adds it again, with its new
// expression.
type regeneration struct {
	table  string
	before *Column
	after  *Column
}

// historySeed fills a new history table with one image per existing row of
// a table that becomes versioned, in the transaction that creates the
// table's history triggers.
type historySeed struct {
	source  *Table // as the new model has it
	history *Table
	// triggers are the source table's history triggers, and no other of its
	// triggers (seedOf); replaced are those of them a trigger of the same
	// name already holds (the bump trigger of a table that was @optimistic).
	triggers []*Trigger
	replaced map[string]bool
}

// subjects build Step.Subject paths.
func tableSubject(table string) string { return "table/" + table }

func columnSubject(table, column string) string {
	return "table/" + table + "/column/" + column
}

func indexSubject(table, index string) string {
	return "table/" + table + "/index/" + index
}

func constraintSubject(table, constraint string) string {
	return "table/" + table + "/constraint/" + constraint
}

func functionSubject(name string) string { return "function/" + name }

func triggerSubject(table, name string) string {
	return "trigger/" + table + "/" + name
}

func viewSubject(v *View) string { return "view/" + viewRelation(v) }

// viewRelation is the view as a reader names it: schema.name, or its name
// alone in the search_path's schema (D90).
func viewRelation(v *View) string {
	if v.Schema == "" {
		return v.Name
	}
	return v.Schema + "." + v.Name
}

func rawSQLSubject(id string) string { return "rawSql/" + id }

func roleSubject(table, name string) string { return "role/" + table + "/" + name }

func seedRowSubject(table, key string) string { return "row/" + table + "/" + key }

func enumSubject(name string) string { return "enum/" + name }

func rlsSubject(table string) string { return "rls:" + table }

func policySubject(table, policy string) string {
	return "table/" + table + "/policy/" + policy
}

// backfillStatements are what c runs when c.backfill is set: c.resolve when
// it has one, the trigger's when-change backfill when whenBackfill is set,
// after the statement that deletes what it no longer keeps, else its creation
// backfill.
func (c *change) backfillStatements() []string {
	switch {
	case c.resolve != "":
		return []string{c.resolve}
	case !c.whenBackfill:
		return []string{c.trigger.Backfill}
	case c.trigger.StaleOnWhenChange != "":
		return []string{c.trigger.StaleOnWhenChange, c.trigger.BackfillOnWhenChange}
	}
	return []string{c.trigger.BackfillOnWhenChange}
}

// cleanupStatements deletes the rows the trigger c drops kept, when c.cleanup
// is set.
func (c *change) cleanupStatements() []string {
	if c.cleanup == "" {
		return nil
	}
	return []string{c.cleanup}
}

// addHazard adds a hazard of class to c, or appends reason to the one c
// already has of that class and reader.
func (c *change) addHazard(class HazardClass, reader, reason string) {
	for _, h := range c.hazards {
		if h.Class == class && h.Reader == reader {
			if !strings.Contains(h.Reason, reason) {
				h.Reason += " " + reason
			}
			return
		}
	}
	c.hazards = append(c.hazards, &Hazard{
		ID:      HazardID(class, c.subject, reader),
		Class:   class,
		Subject: c.subject,
		Reader:  reader,
		Reason:  reason,
	})
}

// mayFail adds the data-dependent hazard of a step that a row of table, as
// the previous version names it, may fail.
func (c *change) mayFail(table, reason string) {
	c.addHazard(HazardDataDependent, "", reason)
	for _, h := range c.hazards {
		if h.Class == HazardDataDependent {
			h.Rows = table
		}
	}
}
