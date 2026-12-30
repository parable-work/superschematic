package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

/*
Types published beside a build's tables (D117, #1325). A runtime
environment may publish a DB service into a compiled service's database,
its types with relations to the compiled ones. The published tables then
hold foreign keys and triggers on tables that another service's plans
change, and neither service's model says so. The published service's
record does: its layout's `borrowed` member names the compiled service, the
tables the layout reads and, of each, the columns the database itself needs
for what the publish made (its pinned columns).

So apply checks both ways, before any step: a plan of the compiled service
against the records of what is published beside it, and a publish's plan
against the model the compiled service is at.

The two services share the database's one namespace of tables, views and
indexes, and a build knows nothing of what is published. So apply also
refuses a plan, on either side, whose model holds a name that the other
service's recorded model holds, whether the publish borrows or not: its
CREATE would fail with "already exists" and leave the plan part way. Two
services with no record of either are two builds', which may share a table
on purpose, and are not compared.

runtime/migrate/README.md, "Beside a build's tables", is the contract.
*/

// borrowed is what a record's layout reads of a compiled service's tables,
// the part of the member the runner checks.
type borrowed struct {
	// Service is the compiled service.
	Service string                   `json:"service"`
	Tables  map[string]borrowedTable `json:"tables"`
}

// borrowedTable is one table of the compiled service.
type borrowedTable struct {
	// Columns are the table's columns, each with the SQL type the model
	// the publish was planned against spells.
	Columns map[string]string `json:"columns"`
	// Pinned are the columns the published service's foreign keys and
	// triggers name. A table the layout reads only through another
	// borrowed type has none, and may change or go.
	Pinned []string `json:"pinned"`
	// By are the published members that point at the table, `Type.member`.
	By []string `json:"by"`
}

// readBorrowed reads what the layout of service's record borrows, nil for a
// layout that borrows nothing.
func readBorrowed(service string, layout []byte) (*borrowed, error) {
	var doc struct {
		Borrowed *borrowed `json:"borrowed"`
	}
	if err := json.Unmarshal(layout, &doc); err != nil {
		return nil, fmt.Errorf("read what the record of service %s borrows: %w", service, err)
	}
	return doc.Borrowed, nil
}

// pinned returns the names of the tables that hold pinned columns, sorted.
func (b *borrowed) pinned() []string {
	var tables []string
	for _, name := range slices.Sorted(maps.Keys(b.Tables)) {
		if len(b.Tables[name].Pinned) > 0 {
			tables = append(tables, name)
		}
	}
	return tables
}

// broken is what a model or a plan takes from a publish: each reason, and
// the published members that need what it takes.
type broken struct {
	reasons []string
	members map[string]bool
}

func (b *broken) add(by []string, format string, args ...any) {
	b.reasons = append(b.reasons, fmt.Sprintf(format, args...))
	if b.members == nil {
		b.members = map[string]bool{}
	}
	for _, member := range by {
		b.members[member] = true
	}
}

// heldTable is a table as a model holds it: the SQL type of each column, and
// whether its rows are tenants' (@tenantScoped, a Postgres model's rls).
type heldTable struct {
	columns map[string]string
	tenants bool
}

// modelTables returns the tables a model holds.
func modelTables(canonical []byte) (map[string]heldTable, error) {
	var m struct {
		Tables []struct {
			Name    string `json:"name"`
			RLS     bool   `json:"rls"`
			Columns []struct {
				Name string `json:"name"`
				Type string `json:"type"`
			} `json:"columns"`
		} `json:"tables"`
	}
	if err := json.Unmarshal(canonical, &m); err != nil {
		return nil, fmt.Errorf("read the model's tables: %w", err)
	}
	tables := map[string]heldTable{}
	for _, t := range m.Tables {
		columns := map[string]string{}
		for _, c := range t.Columns {
			columns[c.Name] = c.Type
		}
		tables[t.Name] = heldTable{columns: columns, tenants: t.RLS}
	}
	return tables, nil
}

// against adds to found what a model that holds tables, which the reasons
// call holder, no longer has of b's pinned columns, and each pinned table it
// gives to tenants: a caller of a published type names none, so no publish
// points at such a table. On SQLite that builds the table again, which
// dropped finds.
func (b *borrowed) against(tables map[string]heldTable, holder string, dialect Dialect, found *broken) {
	for _, name := range b.pinned() {
		t := b.Tables[name]
		held, ok := tables[name]
		if !ok {
			found.add(t.By, "%s has no table %s, which %s", holder, name, needed(t.By))
			continue
		}
		columns := held.columns
		if held.tenants {
			found.add(t.By, "%s has table %s @tenantScoped, which %s, and a caller of a published type names no tenant", holder, name, needed(t.By))
		}
		for _, column := range slices.Sorted(slices.Values(t.Pinned)) {
			typ, ok := columns[column]
			want, typed := t.Columns[column]
			switch {
			case !ok:
				found.add(t.By, "%s has no column %s.%s, which %s", holder, name, column, needed(t.By))
			case typed && !sameType(want, typ, dialect):
				found.add(t.By, "%s has column %s.%s as %s, which %s as %s", holder, name, column, typ, needed(t.By), want)
			}
		}
	}
}

// needed is the end of a reason: which members need what is gone.
func needed(by []string) string {
	switch len(by) {
	case 0:
		return "the publish needs"
	case 1:
		return by[0] + " needs"
	}
	return listed(by) + " need"
}

// listed joins names as a sentence does: a, b and c.
func listed(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	last := len(names) - 1
	return strings.Join(names[:last], ", ") + " and " + names[last]
}

// dropTable is a statement that drops a table, with the table's name quoted,
// as a SQLite plan's copy of a table writes it, or bare.
var dropTable = regexp.MustCompile(`(?i)^\s*DROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?(?:"((?:[^"]|"")*)"|(\w+))`)

// droppedTable is the table a statement drops, or empty.
func droppedTable(statement string) string {
	m := dropTable.FindStringSubmatch(statement)
	if m == nil {
		return ""
	}
	return strings.ReplaceAll(m[1], `""`, `"`) + m[2]
}

// dropped adds to found each step that has not finished and that drops a
// pinned table the model it ends at still holds. SQLite changes most of a
// table by building it again under its name, and the published tables that
// reference it are no part of the plan: the drop deletes its rows first,
// which runs the ON DELETE actions of the published rows, and takes the
// published triggers on the table with it.
func (b *borrowed) dropped(plan *Plan, tables map[string]heldTable, finished map[int]bool, published string, found *broken) {
	for _, name := range b.pinned() {
		if _, ok := tables[name]; !ok {
			continue
		}
		t := b.Tables[name]
		for _, step := range plan.Steps {
			if finished[step.Index] || !slices.ContainsFunc(step.Statements, func(s string) bool {
				return strings.EqualFold(droppedTable(s), name)
			}) {
				continue
			}
			found.add(t.By, "its step %d (%s) drops table %s, which %s, to build it again, and the drop would run the ON DELETE actions of %s's rows and remove its triggers",
				step.Index, step.Subject, name, needed(t.By), published)
		}
	}
}

// tableAccess is what the connection may do with one of the runner's
// tables.
type tableAccess int

const (
	// tableMissing: the database does not hold it.
	tableMissing tableAccess = iota
	// tableUnreadable: the connection's role may not read it.
	tableUnreadable
	tableReadable
)

// tableAccessSQL reads what the connection may do with the table named
// name: no row when it is missing, else 1 when the role may read it. A
// Postgres role asks first, since a query it may not make ends its
// transaction.
var tableAccessSQL = map[Dialect]func(name string) string{
	Postgres: func(name string) string {
		return `SELECT CASE WHEN has_table_privilege(oid, 'SELECT') THEN 1 ELSE 0 END FROM pg_class WHERE oid = to_regclass('` + name + `')`
	},
	SQLite: func(name string) string {
		return `SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = '` + name + `'`
	},
}

// accessTo reads what the connection may do with the runner's table name.
func accessTo(ctx context.Context, conn Conn, dialect Dialect, name string) (tableAccess, error) {
	access := tableMissing
	err := conn.Query(ctx, tableAccessSQL[dialect](table(conn, name)), nil, func(scan func(dest ...any) error) error {
		var readable int64
		if err := scan(&readable); err != nil {
			return err
		}
		access = tableUnreadable
		if readable == 1 {
			access = tableReadable
		}
		return nil
	})
	if err != nil {
		return tableMissing, fmt.Errorf("look for %s: %w", name, err)
	}
	return access, nil
}

// searchIndex is the table of a service's @searchable types, which comes
// from no type that could take another name. Types published beside a
// compiled service's documents have published_search_index instead.
const searchIndex = "search_index"

// takenName is a name of the namespace a dialect's tables, views and
// indexes share: how a refusal calls what has it, and whether that is an
// index.
type takenName struct {
	is    string
	index bool
}

// namesOf returns the names a model takes in that namespace, each folded as
// the dialect compares it: SQLite ignores the case of ASCII letters.
func namesOf(canonical []byte, dialect Dialect) (map[string]takenName, error) {
	type named struct{ Name string }
	var m struct {
		Tables []struct {
			Name       string
			Partitions []named
			// A unique constraint is an index of its name.
			Uniques, Indexes []named
		}
		Views []struct{ Schema, Name string }
	}
	if err := json.Unmarshal(canonical, &m); err != nil {
		return nil, fmt.Errorf("read the model's names: %w", err)
	}
	names := map[string]takenName{}
	take := func(kind, name string) {
		key := name
		if dialect == SQLite {
			key = asciiLower(name)
		}
		if _, ok := names[key]; !ok {
			names[key] = takenName{is: kind + " " + name, index: kind == "index"}
		}
	}
	for _, t := range m.Tables {
		take("table", t.Name)
		for _, p := range t.Partitions {
			take("table", p.Name)
		}
	}
	for _, v := range m.Views {
		take("view", strings.TrimPrefix(v.Schema+"."+v.Name, "."))
	}
	for _, t := range m.Tables {
		for _, ix := range slices.Concat(t.Uniques, t.Indexes) {
			take("index", ix.Name)
		}
	}
	return names, nil
}

func asciiLower(s string) string {
	return strings.Map(func(c rune) rune {
		if 'A' <= c && c <= 'Z' {
			return c + ('a' - 'A')
		}
		return c
	}, s)
}

// checkNames refuses a plan whose model holds a name that another service's
// recorded model holds. publish says that the plan is the publish of the
// two, else the other service is published.
func checkNames(plan *Plan, other recordedModel, publish bool) error {
	ours, err := namesOf(plan.model.Canonical, plan.Dialect)
	if err != nil {
		return err
	}
	theirs, err := namesOf([]byte(other.model), plan.Dialect)
	if err != nil {
		return fmt.Errorf("service %s: %w", other.service, err)
	}
	// A table that clashes takes its indexes with it, so an index is named
	// only when nothing else is.
	var clashes, indexes []string
	rename, search := false, false
	for _, name := range slices.Sorted(maps.Keys(ours)) {
		their, ok := theirs[name]
		if !ok {
			continue
		}
		clash := fmt.Sprintf("its %s has the name of %s's %s", ours[name].is, other.service, their.is)
		if ours[name].index {
			indexes = append(indexes, clash)
			continue
		}
		clashes = append(clashes, clash)
		if name == searchIndex {
			search = true
		} else {
			rename = true
		}
	}
	if len(clashes) == 0 {
		clashes, rename = indexes, true
	}
	if len(clashes) == 0 {
		return nil
	}
	var ways []string
	if rename {
		ways = append(ways, "give one of the two types another name")
	}
	if search {
		published, compiled := other.service, plan.Service
		if publish {
			published, compiled = compiled, published
		}
		ways = append(ways, fmt.Sprintf("publish %s's types without @searchable, then again with %s's documents beside them, which gives their search index a table of its own", published, compiled))
	}
	where := "which is published in this database"
	if publish {
		where = "whose tables are in this database"
	}
	return refusef("plan %s of service %s cannot run beside service %s, %s: %s; %s",
		plan.Hash, plan.Service, other.service, where, strings.Join(clashes, "; "), strings.Join(ways, ", and "))
}

// checkPublished refuses a plan of a compiled service that would break a
// service published beside it: one that ends at a model without a pinned
// column, or, on SQLite, with a step left to run that drops a pinned table.
// It refuses one too whose model holds a name of the published service's
// (named), unless the plan's service has a record of its own: a publish's
// names are checked against every service's, and a build that took over the
// database of a runtime environment holds the names itself. finished holds
// the plan's steps that have run.
func (r *Runner) checkPublished(ctx context.Context, conn Conn, plan *Plan, finished map[int]bool, named bool) error {
	access, err := accessTo(ctx, conn, plan.Dialect, RecordTable)
	if err != nil {
		return err
	}
	switch access {
	case tableMissing:
		return nil
	case tableUnreadable:
		r.logf("the runner's role may not read %s, so it did not check plan %s against what is published beside service %s; grant the role SELECT on the table to have it checked",
			RecordTable, plan.Hash, plan.Service)
		return nil
	}
	type published struct{ service, layout string }
	var records []published
	if err := conn.Query(ctx, `SELECT service, layout FROM `+table(conn, RecordTable)+` ORDER BY service`, nil,
		func(scan func(dest ...any) error) error {
			var p published
			if err := scan(&p.service, &p.layout); err != nil {
				return err
			}
			if p.service == plan.Service {
				named = false
				return nil
			}
			records = append(records, p)
			return nil
		}); err != nil {
		return fmt.Errorf("read what is published beside service %s: %w", plan.Service, err)
	}
	for _, p := range records {
		b, err := readBorrowed(p.service, []byte(p.layout))
		if err != nil {
			return err
		}
		if b == nil || b.Service != plan.Service {
			continue
		}
		tables, err := modelTables(plan.model.Canonical)
		if err != nil {
			return err
		}
		var found broken
		b.against(tables, "its model", plan.Dialect, &found)
		if plan.Dialect == SQLite {
			b.dropped(plan, tables, finished, p.service, &found)
		}
		if len(found.reasons) == 0 {
			continue
		}
		without := "the relation"
		if members := slices.Sorted(maps.Keys(found.members)); len(members) > 0 {
			without = listed(members)
		}
		return refusef("plan %s would break service %s, which is published beside service %s: %s; publish %s's types without %s, then deploy %s",
			plan.Hash, p.service, plan.Service, strings.Join(found.reasons, "; "), p.service, without, plan.Service)
	}
	if !named || len(records) == 0 {
		return nil
	}
	models, err := recordedModels(ctx, conn, plan.Service)
	if err != nil {
		return err
	}
	for _, other := range models {
		if !slices.ContainsFunc(records, func(p published) bool { return p.service == other.service }) {
			continue
		}
		if err := checkNames(plan, other, false); err != nil {
			return err
		}
	}
	return nil
}

// checkCompiled refuses a publish's plan whose record borrows tables of a
// compiled service when the database is not at a model of that service that
// holds them as the publish was planned against: the service may have moved
// between the two.
func checkCompiled(ctx context.Context, conn Conn, sql dialectSQL, plan *Plan, b *borrowed) error {
	st, err := readState(ctx, conn, sql, b.Service)
	if err != nil {
		return err
	}
	if st.planHash != "" {
		// Between a plan's phases the database holds the model recorded;
		// while either phase runs it holds none.
		progress := describePhase(st.planPhase)
		if st.planPhase == PlanPhaseExpanded {
			started, err := contractStarted(ctx, conn, st.planHash)
			if err != nil {
				return err
			}
			if !started {
				progress = ""
			} else {
				progress = "its contract has started"
			}
		}
		if progress != "" {
			return refusef("service %s points at tables of service %s, which has plan %s in progress (%s); publish once that plan has finished",
				plan.Service, b.Service, st.planHash, progress)
		}
	}
	if st.model == "" {
		return refusef("service %s points at tables of service %s, and the database records no applied model of it; migrate service %s first, or record the model the database holds with superschematic-migrate adopt",
			plan.Service, b.Service, b.Service)
	}
	tables, err := modelTables([]byte(st.model))
	if err != nil {
		return err
	}
	var found broken
	b.against(tables, "its model "+st.modelHash, plan.Dialect, &found)
	if len(found.reasons) == 0 {
		return nil
	}
	return refusef("service %s points at tables of service %s, which has changed since plan %s was made: %s; plan the publish again",
		plan.Service, b.Service, plan.Hash, strings.Join(found.reasons, "; "))
}

// checkBeside checks a plan both ways: as a compiled service's, and, when
// Record says that it is a publish, as that: borrows is what the record
// borrows, nil for one that borrows nothing.
func (r *Runner) checkBeside(ctx context.Context, conn Conn, sql dialectSQL, plan *Plan, borrows *borrowed, finished map[int]bool) error {
	if borrows != nil {
		if err := checkCompiled(ctx, conn, sql, plan, borrows); err != nil {
			return err
		}
	}
	publish := r.Record != nil
	if publish {
		models, err := recordedModels(ctx, conn, plan.Service)
		if err != nil {
			return err
		}
		for _, other := range models {
			if err := checkNames(plan, other, true); err != nil {
				return err
			}
		}
	}
	return r.checkPublished(ctx, conn, plan, finished, !publish)
}

// holdCompiled takes the lock of the compiled service a publish borrows
// from, on Postgres, so no plan of that service runs from the check to the
// record. It checks first, so a publish is refused while one runs rather
// than waiting for it with the environment's requests held off. It takes
// nothing for a plan that is already applied. SQLite needs no lock: each
// step's transaction makes the check again.
func (r *Runner) holdCompiled(ctx context.Context, sql dialectSQL, plan *Plan, borrows *borrowed) (func(context.Context) error, error) {
	release := func(context.Context) error { return nil }
	if borrows == nil || plan.Dialect != Postgres {
		return release, nil
	}
	applied := false
	if err := r.Driver.Transact(ctx, TxOptions{ReadOnly: true}, func(ctx context.Context, conn Conn) error {
		st, err := readState(ctx, conn, sql, plan.Service)
		if err != nil {
			return err
		}
		if applied = st.planHash == "" && st.modelHash == plan.To && plan.To != plan.From; applied {
			return nil
		}
		return checkCompiled(ctx, conn, sql, plan, borrows)
	}); err != nil || applied {
		return release, err
	}
	release, err := r.Driver.Lock(ctx, borrows.Service)
	if err != nil {
		return nil, fmt.Errorf("take the lock of service %s: %w", borrows.Service, err)
	}
	return release, nil
}
