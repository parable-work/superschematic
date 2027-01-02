package sqlmigrate

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// diffFunctions matches functions by name, following the renames of the
// tables they are named after. A function whose definition changes is
// replaced in place, so the triggers that execute it stay, but a trigger
// that refuses a write, which diffTriggers drops before the replacement.
func (d *differ) diffFunctions() {
	from := map[string]*Function{}
	for _, f := range d.from.Functions {
		from[f.Name] = f
	}
	to := map[string]bool{}
	for _, f := range d.to.Functions {
		to[f.Name] = true
	}
	matched := map[string]bool{}
	for _, tf := range d.to.Functions {
		prev := d.prevFunction(tf, from, to)
		ff := from[prev]
		if ff == nil {
			c := d.add(&change{op: opCreateFunction, phase: Expand, subject: functionSubject(tf.Name), function: tf})
			d.createFunctionChange[tf.Name] = c
			continue
		}
		matched[prev] = true
		d.functionTo[prev] = tf.Name
		if prev != tf.Name {
			d.add(&change{
				op: opRenameFunction, phase: Expand, subject: functionSubject(tf.Name),
				name: tf.Name, oldName: prev, oldFunc: ff,
			})
		}
		if ff.Definition != tf.Definition || ff.Arguments != tf.Arguments {
			c := d.add(&change{
				op: opReplaceFunction, phase: Expand, subject: functionSubject(tf.Name),
				function: tf, oldFunc: ff,
			})
			d.excludeHazard(c, tf)
			d.replacedFunctions[tf.Name] = true
			d.replaceFunctionChange[tf.Name] = c
		}
	}
	for _, ff := range d.from.Functions {
		if !matched[ff.Name] {
			d.droppedFunctions[ff.Name] = true
			d.add(&change{op: opDropFunction, phase: Contract, subject: functionSubject(ff.Name), oldFunc: ff})
		}
	}
}

// prevFunction returns the previous name of a function of the new model:
// for a function named after a renamed table ("order_capture_history"),
// the same function of the old table, and for an @enqueueOnChange's
// function, named after its table and its queue's
// ("order_enqueue_order_shipped", D80), the one of the old names of
// either (D85), when the previous model has it.
func (d *differ) prevFunction(tf *Function, from map[string]*Function, to map[string]bool) string {
	names := []string{tf.Name}
	for _, prev := range slices.Sorted(maps.Keys(d.renames.tableTo)) {
		name := d.renames.tableTo[prev]
		tt := d.toTables[name]
		if tt == nil || tt.Origin != tf.Origin || !strings.HasPrefix(tf.Name, name+"_") {
			continue
		}
		names = append(names, prev+strings.TrimPrefix(tf.Name, name))
	}
	for _, name := range names {
		for _, candidate := range append([]string{name}, d.prevEnqueueNames(name)...) {
			if candidate != tf.Name && from[candidate] != nil && !to[candidate] {
				return candidate
			}
		}
	}
	return tf.Name
}

// prevEnqueueNames are the names an @enqueueOnChange's function or
// trigger, named after its queue's table with no _queue, had before that
// table's rename: name with the old table's in place of the new one's.
func (d *differ) prevEnqueueNames(name string) []string {
	var out []string
	for prev, renamed := range d.renames.tableTo {
		base, prevBase := strings.TrimSuffix(renamed, ir.QueueTableSuffix), strings.TrimSuffix(prev, ir.QueueTableSuffix)
		if i := strings.LastIndex(name, "_enqueue_"+base); i >= 0 {
			rest := name[i+len("_enqueue_"+base):]
			if rest == "" || strings.HasPrefix(rest, "_") {
				out = append(out, name[:i]+"_enqueue_"+prevBase+rest)
			}
		}
	}
	sort.Strings(out)
	return out
}

// excludeHazard adds a history hazard to the replacement of a capture
// function whose table's @versioned({ exclude }) changes.
func (d *differ) excludeHazard(c *change, tf *Function) {
	for _, tt := range d.to.Tables {
		ft := d.fromTables[d.renames.prevTable(tt.Name)]
		if ft == nil || ft.History == "" || tt.History == "" || strings.Join(ft.HistoryExclude, ",") == strings.Join(tt.HistoryExclude, ",") {
			continue
		}
		if !d.executes(tt.Name, tf.Name) {
			continue
		}
		var changes []string
		if added := minus(tt.HistoryExclude, ft.HistoryExclude); len(added) > 0 {
			changes = append(changes, "leaves out "+strings.Join(added, ", "))
		}
		if removed := minus(ft.HistoryExclude, tt.HistoryExclude); len(removed) > 0 {
			changes = append(changes, "records "+strings.Join(removed, ", ")+" again")
		}
		c.addHazard(HazardHistory, "", fmt.Sprintf(
			"The history of %s now %s: images recorded before this change keep their old shape, and the plan does not scrub them.",
			tt.Name, strings.Join(changes, " and ")))
	}
}

// minus lists the names of a that b does not hold, in a's order.
func minus(a, b []string) []string {
	var out []string
	for _, name := range a {
		found := false
		for _, other := range b {
			if other == name {
				found = true
			}
		}
		if !found {
			out = append(out, name)
		}
	}
	return out
}

// executes reports whether a trigger of the new model on table executes
// function.
func (d *differ) executes(table, function string) bool {
	for _, t := range d.to.Triggers {
		if t.Table == table {
			if _, fn, ok := parseTrigger(t); ok && fn == function {
				return true
			}
		}
	}
	return false
}

// triggerPattern matches the CREATE TRIGGER statements sqlgen writes.
var triggerPattern = regexp.MustCompile(`^CREATE TRIGGER \S+\n  (.+) ON \S+\n  FOR EACH ROW EXECUTE FUNCTION (\S+)\(\)$`)

// parseTrigger returns when a trigger fires and the function it executes,
// by its name unquoted, as a Function names it: a name in mixed case, from
// @table (D85), is quoted in the statement.
func parseTrigger(t *Trigger) (timing, function string, ok bool) {
	m := triggerPattern.FindStringSubmatch(t.Definition)
	if m == nil {
		return "", "", false
	}
	return m[1], sqlutil.Unquote(m[2]), true
}

// prevColumnNames are the names a trigger named after a column of its
// table (trg_<table>_<column>_...), as the guard of a @stateMachine (D118)
// and the trigger of a @fenced counter (D119) are, had before that
// column's rename, for each of names: the name with the old column's in
// place of the new one's.
func (d *differ) prevColumnNames(table, prevTable string, names []string) []string {
	var out []string
	for column, prev := range d.renames.colFrom[table] {
		for _, name := range names {
			for _, named := range []string{table, prevTable} {
				if rest, ok := strings.CutPrefix(name, "trg_"+named+"_"+column+"_"); ok {
					out = append(out, "trg_"+named+"_"+prev+"_"+rest)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// diffTriggers matches triggers by table and name, following renames. The
// triggers that keep the history of a table that becomes versioned are
// created with the history seed (seedOf). A trigger that refuses a write is
// placed by a rule of its own (placeRefusing).
func (d *differ) diffTriggers() {
	d.readAudiences()
	from := map[string]*Trigger{}
	for _, t := range d.from.Triggers {
		from[t.Table+"/"+t.Name] = t
	}
	matched := map[string]bool{}
	for _, tt := range d.to.Triggers {
		prevTable := d.renames.prevTable(tt.Table)
		names := []string{tt.Name}
		if prefix := "trg_" + tt.Table + "_"; prevTable != tt.Table && strings.HasPrefix(tt.Name, prefix) {
			names = append([]string{"trg_" + prevTable + "_" + strings.TrimPrefix(tt.Name, prefix)}, names...)
		}
		// An @enqueueOnChange's trigger is named after its queue's table
		// too, which a rename may change (D85).
		for _, name := range names {
			names = append(names, d.prevEnqueueNames(name)...)
		}
		// A trigger that refuses a write is named after its column too.
		if tt.Refuses {
			names = append(names, d.prevColumnNames(tt.Table, prevTable, names)...)
		}
		prevName := tt.Name
		var ft *Trigger
		for _, name := range names {
			if ft = from[prevTable+"/"+name]; ft != nil {
				prevName = name
				break
			}
		}
		if tt.Refuses || ft != nil && ft.Refuses {
			if ft != nil {
				matched[ft.Table+"/"+ft.Name] = true
			}
			d.placeRefusing(ft, tt)
			continue
		}
		if ft != nil && prevName != tt.Name && d.linkTriggerPhase(ft, tt) == Contract {
			// The link changes in contract, and until then its previous
			// trigger, which has another name, empties it.
			ft, prevName = nil, tt.Name
		}
		seed := d.seedOf(tt)
		if ft == nil {
			if seed != nil {
				seed.seed.triggers = append(seed.seed.triggers, tt)
				continue
			}
			c := d.add(&change{
				op: opCreateTrigger, phase: d.linkTriggerPhase(nil, tt), subject: triggerSubject(tt.Table, tt.Name),
				table: tt.Table, trigger: tt,
			})
			// A new table has no rows to backfill (D88). On SQLite, if a
			// sibling event trigger already existed for the same
			// @enqueueOnChange (e.g., adding insert to an existing update-only
			// trigger), treat it as an existing declaration: backfill only
			// when backfillOnWhenChange is set and When changed (#667).
			if prev := d.prevEnqueueSibling(tt, prevTable, from); prev != nil {
				if tt.BackfillOnWhenChange != "" && d.whenChanged(prev, tt) && d.existing(c) {
					c.backfill = true
					c.whenBackfill = true
				}
			} else {
				c.backfill = tt.Backfill != "" && (d.existing(c) || d.borrows(c.table))
			}
			continue
		}
		matched[ft.Table+"/"+ft.Name] = true
		if prevName != tt.Name {
			d.add(&change{
				op: opRenameTrigger, phase: Expand, subject: triggerSubject(tt.Table, tt.Name),
				table: tt.Table, name: tt.Name, oldName: prevName,
			})
		}
		if d.sameTrigger(ft, tt) {
			// On Postgres, an @enqueueOnChange trigger's When predicate lives
			// in its plpgsql function rather than in CREATE TRIGGER, so a When
			// change leaves sameTrigger true and emits opReplaceFunction.
			// Attach the backfill to that step so the lock, function update,
			// and backfill execute atomically (#667).
			if tt.BackfillOnWhenChange != "" && d.whenChanged(ft, tt) && (d.existing(&change{table: tt.Table}) || d.borrows(tt.Table)) {
				if _, fn, ok := parseTrigger(tt); ok {
					if fc := d.replaceFunctionChange[fn]; fc != nil {
						fc.backfill = true
						fc.whenBackfill = true
						fc.trigger = tt
						if d.unheld(tt.Table) {
							// The rows it resolves are resolved by their
							// own tables' functions, which the phase may
							// replace too: those go first (#1325).
							fc.order = 1
						}
						d.audienceHazards(fc, ft, tt)
					}
				}
			}
			continue
		}
		if seed != nil {
			seed.seed.triggers = append(seed.seed.triggers, tt)
			seed.seed.replaced[tt.Name] = true
			continue
		}
		// A trigger whose old function the plan drops stops doing what the
		// previous version's servers rely on: contract.
		phase := d.linkTriggerPhase(ft, tt)
		if _, fn, ok := parseTrigger(ft); ok && d.droppedFunctions[fn] {
			phase = Contract
		}
		c := d.add(&change{
			op: opReplaceTrigger, phase: phase, subject: triggerSubject(tt.Table, tt.Name),
			table: tt.Table, trigger: tt, oldTrigger: ft,
		})
		if tt.BackfillOnWhenChange != "" && d.whenChanged(ft, tt) && (d.existing(c) || d.borrows(c.table)) {
			c.backfill = true
			c.whenBackfill = true
			d.audienceHazards(c, ft, tt)
		}
	}
	for _, ft := range d.from.Triggers {
		if matched[ft.Table+"/"+ft.Name] {
			continue
		}
		table := d.renames.table(ft.Table)
		c := &change{
			op: opDropTrigger, phase: Contract, subject: triggerSubject(table, ft.Name),
			table: table, oldTrigger: ft,
		}
		// The rows go with the table that held them when the plan drops it.
		if d.fromTables[ft.CleanupTable] != nil && d.toTables[ft.CleanupTable] != nil {
			c.cleanup = ft.Cleanup
		}
		d.add(c)
	}
	d.resolveAudiences()
	for _, seed := range d.seeds {
		sort.Slice(seed.seed.triggers, func(i, j int) bool {
			return triggerOrder(seed.seed.triggers[i]) < triggerOrder(seed.seed.triggers[j])
		})
	}
}

// linkTriggerPhase is the phase in which a plan creates tt, or replaces ft
// with it: expand, but for a trigger of SQLite's that empties a link when the
// row it names goes (sqliteSetNullTriggers), which comes with the link's
// foreign key. A foreign key over columns that the previous version has comes
// in contract, and until then its servers may hold the emptied column to a
// value. Renames alone, which SQLite makes in a trigger itself, change no link.
func (d *differ) linkTriggerPhase(ft, tt *Trigger) Phase {
	table, fk := linkOfTrigger(d.to, tt)
	if fk == nil {
		return Expand
	}
	prev := d.fromTables[d.renames.prevTable(table.Name)]
	if prev == nil {
		return Expand
	}
	if d.emptyInOldRows(prev, table, fk) {
		return Expand
	}
	if ft != nil {
		if _, before := linkOfTrigger(d.from, ft); before != nil && d.renames.table(before.RefTable) == fk.RefTable {
			renamed := func(table string, columns []string) []string {
				out := make([]string, len(columns))
				for i, column := range columns {
					out[i] = d.renames.column(table, column)
				}
				return out
			}
			if slices.Equal(renamed(prev.Name, before.Columns), fk.Columns) && slices.Equal(renamed(before.RefTable, before.RefColumns), fk.RefColumns) {
				return Expand
			}
		}
	}
	return Contract
}

// linkOfTrigger is the foreign key that t empties when the row it names goes,
// with the table that holds it, or nil for any other trigger. A plan that
// renames the table or the link's column leaves t its name until contract, so
// its statement tells it too.
func linkOfTrigger(m *Model, t *Trigger) (*Table, *ForeignKey) {
	for _, table := range m.Tables {
		for _, fk := range table.ForeignKeys {
			if fk.RefTable != t.Table || len(fk.Columns) < 2 || fk.OnDelete != "NO ACTION" {
				continue
			}
			if t.Name == sqliteSetNullName(table.Name, fk.Columns[len(fk.Columns)-1]) ||
				t.Definition == sqliteSetNullTrigger(t.Name, table.Name, fk).Definition {
				return table, fk
			}
		}
	}
	return nil, nil
}

// renamedLinkTrigger is t, a trigger of the previous model that empties a link
// (linkOfTrigger), as the plan's renames leave it: SQLite follows each of them
// in the trigger's statement. It is nil for any other trigger.
func (d *differ) renamedLinkTrigger(t *Trigger) *Trigger {
	table, fk := linkOfTrigger(d.from, t)
	if fk == nil {
		return nil
	}
	renamed := sqliteSetNullTrigger(t.Name, d.renames.table(table.Name), d.renamedFK(table.Name, fk))
	out := *t
	out.Table, out.Definition = renamed.Table, renamed.Definition
	return &out
}

// seedOf is the history seed that creates t, one of the triggers that keep
// the history of a table that becomes versioned, or nil. Every other trigger
// the table gains has a step of its own, as on any table, which runs its
// backfill: with the seed it would be created without one, and an @audience
// would leave each row's lists null, which is everyone. The seed goes after
// all of those (rankOf).
func (d *differ) seedOf(t *Trigger) *change {
	seed := d.seeds[t.Table]
	if seed == nil || !isHistoryTrigger(t) {
		return nil
	}
	return seed
}

// isHistoryTrigger reports whether t keeps its table's history.
func isHistoryTrigger(t *Trigger) bool {
	name := t.Name
	for _, event := range sqliteWriteEvents {
		name = strings.TrimSuffix(name, event)
	}
	return slices.Contains(sqlgen.HistoryTriggers(t.Table), name)
}

// placeRefusing places tt, a trigger of the new model that refuses a write
// (Trigger.Refuses), or whose previous one ft did (D118). A server of the
// previous version runs until the contract phase and may make a write the
// new trigger refuses, and a server of the new version runs from the end
// of expand and may make one the previous trigger refuses. So a new
// trigger is created in the contract phase, and a changed one is dropped
// in expand, before its function is replaced, and created in contract:
// between the phases neither version's servers are refused. A trigger is
// changed when its statement changes or the plan replaces the function it
// executes, as it does after a rename of the trigger's table or of the
// column it is named after: the drop goes by the old name. The exceptions
// refuse no server: a trigger on a table the plan creates is created with
// it, since no server of the previous version writes the table, and one
// that no longer refuses is created in expand. An audience's trigger is
// placed by a rule of its own (placeAudience). A trigger the new model
// does not have is dropped in contract, as every trigger is.
func (d *differ) placeRefusing(ft, tt *Trigger) {
	if tt.Audience != nil || ft != nil && ft.Audience != nil {
		d.placeAudience(ft, tt)
		return
	}
	create := &change{
		op: opCreateTrigger, phase: Expand, subject: triggerSubject(tt.Table, tt.Name),
		table: tt.Table, trigger: tt,
	}
	if tt.Refuses && d.existing(create) {
		create.phase = Contract
	}
	create.backfill = tt.Backfill != "" && d.existing(create)
	if ft == nil {
		d.add(create)
		return
	}
	if ft.Refuses && tt.Refuses && ft.StateGuard != nil && tt.StateGuard != nil && d.existing(create) {
		d.placeStateGuard(ft, tt)
		return
	}
	replaced := false
	if _, fn, ok := parseTrigger(tt); ok {
		replaced = d.replacedFunctions[fn]
	}
	if ft.Refuses == tt.Refuses && !replaced && d.sameTrigger(ft, tt) {
		if ft.Name != tt.Name {
			d.add(&change{
				op: opRenameTrigger, phase: Expand, subject: triggerSubject(tt.Table, tt.Name),
				table: tt.Table, name: tt.Name, oldName: ft.Name,
			})
		}
		return
	}
	d.add(&change{
		op: opDropTrigger, phase: Expand, subject: triggerSubject(tt.Table, ft.Name),
		table: tt.Table, oldTrigger: ft,
	})
	d.add(create)
}

// placeAudience places a trigger of SQLite's that keeps the audience of an
// @audience table. It is created, or replaced in one step, in expand: with
// no trigger between the phases a row written then would keep a null
// resolved audience, which everyone may read, whatever the row says
// (#1360). It refuses no write a server of the previous version makes, for
// which every column it checks has a default, but the values that go with an
// option, as public does with public, which audienceHazards says.
func (d *differ) placeAudience(ft, tt *Trigger) {
	if ft == nil {
		create := &change{
			op: opCreateTrigger, phase: Expand, subject: triggerSubject(tt.Table, tt.Name),
			table: tt.Table, trigger: tt,
		}
		create.backfill = tt.Backfill != "" && d.existing(create)
		d.add(create)
		return
	}
	if ft.Name == tt.Name && d.sameTrigger(ft, tt) {
		return
	}
	c := d.add(&change{
		op: opReplaceTrigger, phase: Expand, subject: triggerSubject(tt.Table, tt.Name),
		table: tt.Table, trigger: tt, oldTrigger: ft,
	})
	if ft.Name != tt.Name {
		c.oldName = ft.Name // of the table's old name
	}
	c.backfill = tt.Backfill != "" && d.existing(c)
	if c.backfill {
		d.audienceHazards(c, ft, tt)
	}
}

// audienceHazards says whose access c changes when it turns public or links
// of a table that had an @audience on or off (#1360): the step resolves
// every row again, and what a row's own columns say then means more or less
// than it did. ft and tt are the trigger's two versions.
func (d *differ) audienceHazards(c *change, ft, tt *Trigger) {
	var was, is AudienceOpening
	if ft.Audience != nil {
		was = *ft.Audience
	}
	if tt.Audience != nil {
		is = *tt.Audience
	}
	key := is.Key
	if key == "" {
		key = was.Key
	}
	if key != "" {
		key = sqlutil.QuoteIdentifier(key)
	} else {
		key = "*"
	}
	rows := func(where string) string {
		return fmt.Sprintf("SELECT %s FROM %s WHERE %s", key, sqlutil.QuoteIdentifier(tt.Table), where)
	}
	if is.members() && !was.members() {
		option, until := "links", ""
		if is.Public {
			option, until = "public", ", until it is made public"
		}
		c.addHazard(HazardDataDependent, "", fmt.Sprintf(
			"Turning on %s hides the rows of %s that are for everyone from requests with no caller, from guests and from share links: after the step such a row is for every signed-in caller who is no guest, and for whom it names%s. The rows: %s.",
			option, tt.Origin, until, rows("effective_audience IS NULL")))
		c.addHazard(HazardCompat, "", fmt.Sprintf(
			"Servers built from the previous version show the rows of %s that are for everyone to nobody but their owners and whom they name, until the rollout replaces them.", tt.Origin))
	}
	if was.Public && !is.Public {
		c.addHazard(HazardDataDependent, "", fmt.Sprintf(
			"Taking public off %s fails while a row is public. The rows: %s.", tt.Origin, rows("audience = 'public'")))
		c.addHazard(HazardCompat, "", fmt.Sprintf(
			"Servers built from the previous version cannot make a row of %s public once the step is done.", tt.Origin))
	}
	if was.members() && !is.members() {
		option := "links"
		if was.Public {
			option = "public"
		}
		c.addHazard(HazardDataDependent, "", fmt.Sprintf(
			"Taking %s off %s opens its rows that are for everyone to requests with no caller. The rows: %s.", option, tt.Origin, rows("audience = 'everyone'")))
	}
	if is.Links != was.Links && (is.Inherits || was.Inherits) {
		had := d.fromTables[d.renames.prevTable(tt.Table)]
		lists := is.Lists
		if len(lists) == 0 {
			lists = was.Lists
		}
		var named []string
		for _, list := range lists {
			// A list the plan adds with links names nobody yet.
			if had == nil || columnNamed(had, list) == nil {
				continue
			}
			if d.to.Dialect == SQLite {
				named = append(named, fmt.Sprintf("json_array_length(COALESCE(%s, '[]')) > 0", list))
			} else {
				named = append(named, fmt.Sprintf("cardinality(%s) > 0", list))
			}
		}
		if len(named) > 0 {
			text := "Turning on links opens the rows of %s that inherit their audience to the principals their own lists already name, which such a row ignored. The rows: %s."
			if was.Links {
				text = "Taking links off %s closes its rows that inherit their audience to the principals their own lists name, which such a row then ignores. The rows: %s."
			}
			c.addHazard(HazardDataDependent, "", fmt.Sprintf(text, tt.Origin, rows("audience = 'inherit' AND ("+strings.Join(named, " OR ")+")")))
		}
	}
}

// placeStateGuard places an existing @stateMachine guard whose structured rule
// is present on both ft and tt (D118): instead of dropping the guard in expand
// and leaving the column unguarded until contract, it installs the union of
// both versions' guards in expand (accepting moves listed by either version
// and still refusing unlisted moves) and tightens to tt's final guard in
// contract when the union is strictly wider than tt.
func (d *differ) placeStateGuard(ft, tt *Trigger) {
	unionGuard := sqlgen.UnionStateGuards(ft.sqlgenStateGuard(d.to.Dialect), tt.sqlgenStateGuard(d.to.Dialect))
	if d.to.Dialect == SQLite {
		ut := unionGuard.SQLiteTrigger(qs)
		unionTrigger := &Trigger{
			Name:       ut.Name,
			Table:      ut.Table,
			Definition: ut.Definition,
			Origin:     tt.Origin,
			Refuses:    true,
			StateGuard: modelStateGuard(unionGuard),
		}
		if ft.Name == tt.Name && ft.Table == tt.Table {
			if unionTrigger.Definition != ft.Definition {
				d.add(&change{
					op: opReplaceTrigger, phase: Expand, subject: triggerSubject(tt.Table, tt.Name),
					table: tt.Table, trigger: unionTrigger, oldTrigger: ft,
				})
			}
			if unionTrigger.Definition != tt.Definition {
				d.add(&change{
					op: opReplaceTrigger, phase: Contract, subject: triggerSubject(tt.Table, tt.Name),
					table: tt.Table, trigger: tt, oldTrigger: unionTrigger,
				})
			}
			return
		}
		// Table or column renamed: SQLite cannot rename a trigger, so drop the
		// old one and install the union guard under the new name in expand,
		// then tighten to the final guard in contract if needed.
		d.add(&change{
			op: opDropTrigger, phase: Expand, subject: triggerSubject(tt.Table, ft.Name),
			table: tt.Table, oldTrigger: ft,
		})
		d.add(&change{
			op: opCreateTrigger, phase: Expand, subject: triggerSubject(tt.Table, tt.Name),
			table: tt.Table, trigger: unionTrigger,
		})
		if unionTrigger.Definition != tt.Definition {
			d.add(&change{
				op: opReplaceTrigger, phase: Contract, subject: triggerSubject(tt.Table, tt.Name),
				table: tt.Table, trigger: tt, oldTrigger: unionTrigger,
			})
		}
		return
	}

	// Postgres: the guard rule lives in its plpgsql function.
	_, toFnName, ok := parseTrigger(tt)
	if !ok {
		return
	}
	var tf *Function
	for _, fn := range d.to.Functions {
		if fn.Name == toFnName {
			tf = fn
			break
		}
	}
	if tf == nil {
		return
	}
	unionFn := &Function{
		Name:       tf.Name,
		Arguments:  tf.Arguments,
		Definition: unionGuard.FunctionSQL(),
		Origin:     tf.Origin,
	}
	unionTrigger := &Trigger{
		Name:       tt.Name,
		Table:      tt.Table,
		Definition: tt.Definition,
		Origin:     tt.Origin,
		Refuses:    true,
		StateGuard: modelStateGuard(unionGuard),
	}

	if fc := d.replaceFunctionChange[toFnName]; fc != nil {
		if ft.Name != tt.Name {
			d.add(&change{
				op: opRenameTrigger, phase: Expand, subject: triggerSubject(tt.Table, tt.Name),
				table: tt.Table, name: tt.Name, oldName: ft.Name,
			})
		}
		switch {
		case unionFn.Definition == fc.oldFunc.Definition:
			// Pure narrowing: the previous function already allows the union.
			// Keep it through expand and tighten in contract.
			fc.phase = Contract
			fc.oldFunc = unionFn
			d.expandedTriggers[tt.Table+"/"+tt.Name] = unionTrigger
		case unionFn.Definition != tf.Definition:
			// Mixed widen + narrow: install the union function in expand and
			// tighten to the final function in contract.
			fc.function = unionFn
			d.add(&change{
				op: opReplaceFunction, phase: Contract, subject: functionSubject(tf.Name),
				function: tf, oldFunc: unionFn,
			})
			d.expandedTriggers[tt.Table+"/"+tt.Name] = unionTrigger
		}
		// Otherwise unionFn == tf (pure widening or rename without narrowing):
		// fc stays in expand with tf, and no contract step is needed.
		return
	}

	if cf := d.createFunctionChange[toFnName]; cf != nil {
		// Column renamed (with or without table rename): diffFunctions created
		// a new function under the new column name and scheduled the old one
		// to drop in contract. Swap to the new trigger with the union function
		// in expand, and tighten in contract if needed.
		if unionFn.Definition != tf.Definition {
			cf.function = unionFn
			d.add(&change{
				op: opReplaceFunction, phase: Contract, subject: functionSubject(tf.Name),
				function: tf, oldFunc: unionFn,
			})
			d.expandedTriggers[tt.Table+"/"+tt.Name] = unionTrigger
		}
		d.add(&change{
			op: opDropTrigger, phase: Expand, subject: triggerSubject(tt.Table, ft.Name),
			table: tt.Table, oldTrigger: ft,
		})
		d.add(&change{
			op: opCreateTrigger, phase: Expand, subject: triggerSubject(tt.Table, tt.Name),
			table: tt.Table, trigger: unionTrigger,
		})
		return
	}

	// Unchanged function (neither replaced nor newly created).
	if ft.Name != tt.Name {
		d.add(&change{
			op: opRenameTrigger, phase: Expand, subject: triggerSubject(tt.Table, tt.Name),
			table: tt.Table, name: tt.Name, oldName: ft.Name,
		})
	}
}

// triggerOrder puts a table's history triggers in create.sql's order.
func triggerOrder(t *Trigger) string {
	timing, _, _ := parseTrigger(t)
	switch timing {
	case "BEFORE UPDATE":
		return "0" + t.Name
	case "AFTER INSERT OR UPDATE":
		return "1" + t.Name
	}
	return "2" + t.Name
}

// sameTrigger reports whether a trigger of the previous model does what
// one of the new model does once renames are applied: it fires at the same
// time and executes the same function.
func (d *differ) sameTrigger(ft, tt *Trigger) bool {
	fromTiming, fromFn, ok1 := parseTrigger(ft)
	toTiming, toFn, ok2 := parseTrigger(tt)
	if !ok1 || !ok2 {
		return ft.Definition == tt.Definition
	}
	if name, ok := d.functionTo[fromFn]; ok {
		fromFn = name
	}
	return fromTiming == toTiming && fromFn == toFn
}

// whenChanged reports whether an @enqueueOnChange trigger's When predicate
// changed from ft to tt, after applying column renames on ft's table
// (D88, #667), or the levels' key of an @audience's, after applying those of
// the table and column names it holds (#1324).
func (d *differ) whenChanged(ft, tt *Trigger) bool {
	when := renameInWhen(ft.When, ft.Table, d.renames)
	if a := d.audiences[tt.Table]; a != nil && a.was != nil {
		when = sqlgen.LevelsKeyFrom(when, *a.was, *a.renamed)
	}
	return when != tt.When
}

// prevEnqueueSibling returns a previous model's sibling event trigger for a
// newly added SQLite @enqueueOnChange trigger (e.g., an existing _update or
// _delete trigger when insert is added to on).
func (d *differ) prevEnqueueSibling(tt *Trigger, prevTable string, from map[string]*Trigger) *Trigger {
	var base, own string
	for _, ev := range []string{ir.EnqueueOnInsert, ir.EnqueueOnUpdate, ir.EnqueueOnDelete} {
		if b, ok := strings.CutSuffix(tt.Name, "_"+ev); ok {
			base, own = b, ev
			break
		}
	}
	if base == "" {
		return nil
	}
	for _, ev := range []string{ir.EnqueueOnInsert, ir.EnqueueOnUpdate, ir.EnqueueOnDelete} {
		if ev == own {
			continue
		}
		sibling := base + "_" + ev
		candidates := []string{sibling}
		if prefix := "trg_" + tt.Table + "_"; prevTable != tt.Table && strings.HasPrefix(sibling, prefix) {
			candidates = append([]string{"trg_" + prevTable + "_" + strings.TrimPrefix(sibling, prefix)}, candidates...)
		}
		for _, name := range candidates {
			candidates = append(candidates, d.prevEnqueueNames(name)...)
		}
		for _, name := range candidates {
			if ft := from[prevTable+"/"+name]; ft != nil {
				return ft
			}
		}
	}
	return nil
}

// renameInWhen applies column renames on prevTable to a canonical
// Trigger.When predicate (column IS NULL / IS NOT NULL / = literal, joined
// with AND).
func renameInWhen(when, prevTable string, r *renames) string {
	if when == "" {
		return ""
	}
	cols := r.columnTo[prevTable]
	if len(cols) == 0 {
		return when
	}
	tokens := tokenizeSQL(when)
	expectColumn := true
	var b strings.Builder
	for _, tok := range tokens {
		if tok.kind == tokSpace || tok.kind == tokComment {
			b.WriteString(tok.text)
			continue
		}
		if expectColumn && tok.kind == tokIdent {
			name := tok.value
			if !strings.HasPrefix(tok.text, `"`) {
				name = strings.ToLower(name)
			}
			if renamed, ok := cols[name]; ok {
				b.WriteString(q(renamed))
			} else {
				b.WriteString(tok.text)
			}
			expectColumn = false
			continue
		}
		if tok.kind == tokIdent && !strings.HasPrefix(tok.text, `"`) && strings.EqualFold(tok.text, "AND") {
			expectColumn = true
		}
		b.WriteString(tok.text)
	}
	return b.String()
}

// pendingAlteration is a column type change or a generated column change
// before it is grouped with the others that share a view or a generated
// column.
type pendingAlteration struct {
	prevTable  string
	retype     *retype
	regenerate *regeneration
}

func (a *pendingAlteration) table() string {
	if a.retype != nil {
		return a.retype.table
	}
	return a.regenerate.table
}

func (a *pendingAlteration) before() *Column {
	if a.retype != nil {
		return a.retype.before
	}
	return a.regenerate.before
}

func (a *pendingAlteration) after() *Column {
	if a.retype != nil {
		return a.retype.after
	}
	return a.regenerate.after
}

func (a *pendingAlteration) subject() string {
	return columnSubject(a.table(), a.after().Name)
}

// groupAlterations turns the pending alterations into changes. Postgres
// refuses to change a column's type while a view, raw SQL object or
// generated column reads it, so each dependent view and raw SQL piece is
// taken down and recreated in the step, and alterations that share a view,
// raw SQL piece or generated column share a step. It returns the views
// (by schema and name) and raw SQL pieces (by id) those steps take down
// and recreate, so diffViews and diffRawSQL leave them.
func (d *differ) groupAlterations() (droppedViews, createdViews, droppedRaw, ranRaw map[string]bool, err error) {
	droppedViews, createdViews = map[string]bool{}, map[string]bool{}
	droppedRaw, ranRaw = map[string]bool{}, map[string]bool{}
	sort.SliceStable(d.alterations, func(i, j int) bool {
		return d.alterations[i].subject() < d.alterations[j].subject()
	})
	parent := make([]int, len(d.alterations))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		if parent[i] != i {
			parent[i] = find(parent[i])
		}
		return parent[i]
	}

	fromRawIdx := make(map[string]int, len(d.from.RawSQL))
	fromRawByID := make(map[string]*RawSQL, len(d.from.RawSQL))
	fromRawChildren := map[string][]*RawSQL{}
	for idx, p := range d.from.RawSQL {
		fromRawIdx[p.ID] = idx
		fromRawByID[p.ID] = p
		if p.After != "" {
			fromRawChildren[p.After] = append(fromRawChildren[p.After], p)
		}
	}
	toRawIdx := make(map[string]int, len(d.to.RawSQL))
	toRawByID := make(map[string]*RawSQL, len(d.to.RawSQL))
	toRawChildren := map[string][]*RawSQL{}
	for idx, p := range d.to.RawSQL {
		toRawIdx[p.ID] = idx
		toRawByID[p.ID] = p
		if p.After != "" {
			toRawChildren[p.After] = append(toRawChildren[p.After], p)
		}
	}

	owner := map[string]int{}
	views := make([][]*View, len(d.alterations))
	rawDeps := make([][]*RawSQL, len(d.alterations))
	for i, a := range d.alterations {
		var resources []string
		for _, v := range d.from.Views {
			if readsColumn(v, a.prevTable, a.before().Name) {
				views[i] = append(views[i], v)
				resources = append(resources, "view:"+v.Schema+"."+v.Name)
			}
		}
		seenRaw := map[string]bool{}
		for _, fp := range d.from.RawSQL {
			if !rawSQLReadsColumn(fp, d.from.Tables, a.prevTable, a.before().Name) {
				continue
			}
			if len(fp.Down) == 0 {
				return nil, nil, nil, nil, fmt.Errorf(
					"sqlmigrate: cannot alter %s.%s: raw SQL %s (%s) depends on it and has no down; add down to @rawSql %q so the plan can take it down around the alteration",
					a.table(), a.after().Name, fp.ID, fp.Origin, fp.ID,
				)
			}
			for _, dep := range append([]*RawSQL{fp}, rawSQLDescendants(fp.ID, fromRawChildren)...) {
				if seenRaw[dep.ID] {
					continue
				}
				seenRaw[dep.ID] = true
				rawDeps[i] = append(rawDeps[i], dep)
				resources = append(resources, "rawSql:"+dep.ID)
			}
		}
		if a.regenerate != nil {
			resources = append(resources, "generated:"+a.table()+"."+a.after().Name)
		}
		if a.retype != nil {
			ft := d.fromTables[a.prevTable]
			for _, g := range ft.Columns {
				if g.Generated == "" {
					continue
				}
				for _, name := range identifiers(g.Generated) {
					if name == a.before().Name {
						resources = append(resources, "generated:"+a.table()+"."+d.renames.column(a.prevTable, g.Name))
					}
				}
			}
		}
		for _, r := range resources {
			if j, ok := owner[r]; ok {
				parent[find(i)] = find(j)
			} else {
				owner[r] = i
			}
		}
	}

	groups := map[int][]int{}
	var roots []int
	for i := range d.alterations {
		root := find(i)
		if _, ok := groups[root]; !ok {
			roots = append(roots, root)
		}
		groups[root] = append(groups[root], i)
	}
	sort.Ints(roots)
	toViews := map[string]*View{}
	for _, v := range d.to.Views {
		toViews[v.Schema+"."+v.Name] = v
	}
	for _, root := range roots {
		members := groups[root]
		// The step is named after its first type change, else its first
		// generated column.
		first := d.alterations[members[0]]
		for _, i := range members {
			if d.alterations[i].retype != nil {
				first = d.alterations[i]
				break
			}
		}
		c := &change{op: opRegenerateColumn, phase: Expand, subject: first.subject(), table: first.table(), alter: &alteration{}}
		seenViews := map[string]bool{}
		groupDrops := map[string]*RawSQL{}
		for _, i := range members {
			a := d.alterations[i]
			if a.retype != nil {
				c.op = opAlterColumnType
				c.alter.retypes = append(c.alter.retypes, a.retype)
				sub := &change{subject: a.subject(), phase: Expand}
				d.retypeHazards(sub, a.prevTable, a.retype)
				c.hazards = append(c.hazards, sub.hazards...)
			} else {
				c.alter.regenerate = append(c.alter.regenerate, a.regenerate)
			}
			for _, v := range views[i] {
				key := v.Schema + "." + v.Name
				if seenViews[key] {
					continue
				}
				seenViews[key] = true
				c.alter.dropViews = append(c.alter.dropViews, v)
				droppedViews[key] = true
				if tv := toViews[key]; tv != nil {
					c.alter.createViews = append(c.alter.createViews, tv)
					createdViews[key] = true
					viewHazard(c, v, tv)
				} else {
					viewHazard(c, v, nil)
				}
			}
			for _, fp := range rawDeps[i] {
				groupDrops[fp.ID] = fp
			}
		}
		if len(groupDrops) > 0 {
			drops := make([]*RawSQL, 0, len(groupDrops))
			for _, fp := range groupDrops {
				drops = append(drops, fp)
				droppedRaw[fp.ID] = true
			}
			// Forward order for hazard text, reverse order for Down execution.
			sort.Slice(drops, func(i, j int) bool { return fromRawIdx[drops[i].ID] < fromRawIdx[drops[j].ID] })
			dropIDs := make([]string, len(drops))
			for i, fp := range drops {
				dropIDs[i] = fp.ID
			}
			for i := len(drops) - 1; i >= 0; i-- {
				c.alter.dropRawSQL = append(c.alter.dropRawSQL, drops[i])
			}

			// Collect surviving pieces and their transitive After descendants
			// in the new model, deferring any piece whose After ancestor is
			// new or changed outside this alteration to diffRawSQL.
			runSet := map[string]*RawSQL{}
			for _, fp := range drops {
				if tp := toRawByID[fp.ID]; tp != nil {
					runSet[tp.ID] = tp
					for _, desc := range rawSQLDescendants(tp.ID, toRawChildren) {
						runSet[desc.ID] = desc
					}
				}
			}
			canRunInline := func(tp *RawSQL) bool {
				seen := map[string]bool{tp.ID: true}
				for cur := tp.After; cur != ""; {
					if seen[cur] {
						break
					}
					seen[cur] = true
					if _, inSet := runSet[cur]; !inSet {
						anc := toRawByID[cur]
						if anc == nil {
							break
						}
						prev := fromRawByID[cur]
						if prev == nil || prev.Checksum != anc.Checksum {
							return false
						}
					}
					if anc := toRawByID[cur]; anc != nil {
						cur = anc.After
					} else {
						break
					}
				}
				return true
			}
			var runs []*RawSQL
			for _, tp := range runSet {
				if canRunInline(tp) {
					runs = append(runs, tp)
					ranRaw[tp.ID] = true
				}
			}
			sort.Slice(runs, func(i, j int) bool { return toRawIdx[runs[i].ID] < toRawIdx[runs[j].ID] })
			c.alter.runRawSQL = runs
			if len(runs) > 0 {
				c.addHazard(HazardRawSQL, "", fmt.Sprintf(
					"The alteration takes down and reruns dependent raw SQL: %s; the planner cannot judge what it does.",
					strings.Join(dropIDs, ", ")))
			} else {
				c.addHazard(HazardRawSQL, "", fmt.Sprintf(
					"The alteration takes down dependent raw SQL before changing the column: %s; the planner cannot judge what it does.",
					strings.Join(dropIDs, ", ")))
			}
		}
		d.add(c)
	}
	return droppedViews, createdViews, droppedRaw, ranRaw, nil
}

// rawSQLDescendants returns every piece that runs after rootID directly or
// through other pieces.
func rawSQLDescendants(rootID string, children map[string][]*RawSQL) []*RawSQL {
	var out []*RawSQL
	seen := map[string]bool{rootID: true}
	queue := append([]*RawSQL(nil), children[rootID]...)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if seen[cur.ID] {
			continue
		}
		seen[cur.ID] = true
		out = append(out, cur)
		queue = append(queue, children[cur.ID]...)
	}
	return out
}

// readsColumn reports whether a view reads table.column.
func readsColumn(v *View, table, column string) bool {
	for _, r := range v.Reads {
		if r.Table == table && r.Column == column {
			return true
		}
	}
	return false
}

// diffViews matches projection views (plain and materialized, #664) by schema
// and name. A view whose definition changes beyond what renames explain, or
// whose owner or materialization kind changes, is dropped and created again;
// Postgres follows a renamed table or column in a view on its own.
func (d *differ) diffViews(wrappedDrops, wrappedCreates map[string]bool) {
	from := map[string]*View{}
	for _, v := range d.from.Views {
		from[v.Schema+"."+v.Name] = v
	}
	for _, tv := range d.to.Views {
		key := tv.Schema + "." + tv.Name
		if wrappedCreates[key] {
			continue
		}
		fv := from[key]
		if fv == nil || wrappedDrops[key] {
			createOp := opCreateView
			if tv.Materialized {
				createOp = opCreateMaterializedView
			}
			d.add(&change{op: createOp, phase: Expand, subject: viewSubject(tv), view: tv})
			continue
		}
		if fv.Owner == tv.Owner && d.sameView(fv, tv) {
			continue
		}
		replaceOp := opReplaceView
		if tv.Materialized {
			replaceOp = opReplaceMaterializedView
		}
		c := d.add(&change{op: replaceOp, phase: Expand, subject: viewSubject(tv), view: tv, oldView: fv})
		viewHazard(c, fv, tv)
	}
	to := map[string]bool{}
	for _, v := range d.to.Views {
		to[v.Schema+"."+v.Name] = true
	}
	for _, fv := range d.from.Views {
		key := fv.Schema + "." + fv.Name
		if to[key] || wrappedDrops[key] {
			continue
		}
		dropOp := opDropView
		if fv.Materialized {
			dropOp = opDropMaterializedView
		}
		c := d.add(&change{op: dropOp, phase: Contract, subject: viewSubject(fv), oldView: fv})
		viewHazard(c, fv, nil)
	}
}

// sameView reports whether a view of the previous model, with the renames
// applied, is the view of the new model.
func (d *differ) sameView(fv, tv *View) bool {
	if fv.Materialized != tv.Materialized {
		return false
	}
	if len(fv.Definition) != len(tv.Definition) || len(fv.Definition) == 0 {
		return false
	}
	for i := 1; i < len(fv.Definition); i++ {
		if fv.Definition[i] != tv.Definition[i] {
			return false
		}
	}
	return renameInView(fv.Definition[0], d.renames) == tv.Definition[0]
}

// diffGraphs reports each version graph member whose content columns
// change while the columns stay, as a column does when
// @conflictUnit('excluded') is added or taken off it. The change has no
// SQL: its step carries the history hazard a column change carries
// (D27). A column the plan adds, drops, renames or retypes carries that
// hazard on its own step, so only the columns both models have count.
func (d *differ) diffGraphs() {
	for _, tg := range d.to.Graphs {
		for _, member := range tg.Members {
			tt := d.toTables[member.Table]
			ft := d.fromTables[d.renames.prevTable(member.Table)]
			fromGraph, fromContent := graphOf(d.from, ft)
			if tt == nil || fromGraph == nil {
				continue
			}
			_, toContent := graphOf(d.to, tt)
			var joins, leaves []string
			for _, tc := range tt.Columns {
				fc := columnNamed(ft, d.renames.prevColumn(tt.Name, tc.Name))
				switch {
				case fc == nil || fromContent[fc.Name] == toContent[tc.Name]:
				case toContent[tc.Name]:
					joins = append(joins, fieldOf(tt, tc))
				default:
					leaves = append(leaves, fieldOf(tt, tc))
				}
			}
			if len(joins) == 0 && len(leaves) == 0 {
				continue
			}
			var moves []string
			if len(joins) > 0 {
				moves = append(moves, ir.JoinAnd(joins)+" "+verb(len(joins), "joins", "join"))
			}
			if len(leaves) > 0 {
				moves = append(moves, ir.JoinAnd(leaves)+" "+verb(len(leaves), "leaves", "leave"))
			}
			c := d.add(&change{op: opGraphContent, phase: Expand, subject: tableSubject(tt.Name)})
			c.addHazard(HazardHistory, "", fmt.Sprintf(
				"%s the content of %s in version graph %s: commits made before this change hash and merge rows of the old shape. %s",
				strings.Join(moves, " and "), tt.Name, tg.Name, epochNote(fromGraph, tg)))
		}
	}
}

// verb is one when its subject counts one thing, else many.
func verb(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
