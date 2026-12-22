package sqlgen

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// A table's row-rule view (#1097). A row rule (D108) is an API operation's:
// @tableOperation({ by, overridePermission }) keeps a generated handler to
// the rows that name its caller. A SQL engine that reads the database
// beside the API runs no handler, so a DB service's
// outputs.sql.rowRuleViews gives a table a rule of the same words, and the
// build writes a Postgres view of the table that holds a reader to it:
//
//	CREATE VIEW note_row_rule WITH (security_barrier = true) AS ...
//
// The view publishes the table's columns, but a secret or encrypted one,
// and reads who is asking from transaction-local settings, each through
// NULLIF(current_setting('<name>', true), ''):
//
//   - app.subject, the caller's subject as the API's principal holds it: a
//     user's id, in either form of a UUID, or any other text;
//   - app.permissions, the permissions the caller holds, a JSON array of
//     strings, read only by a rule that names an override permission. JSON
//     has no separator a permission's text could be taken for;
//   - app.tenant_id, the tenant, on a @tenantScoped table, as the table's
//     row-level security reads it.
//
// It fails closed. Its WHERE opens with a guard on every setting it reads:
// one that is unset or empty leaves no row. Below the guard it is the
// TypeScript handler's filter (reachOf in the runtime's table-routes.ts,
// compiled by its repositories' filterConditions), written over the
// repositories' own conditions (sqlutil's relation probes and Seats
// columns) with the settings in place of the bound values: the holder of
// the override permission, as a held permission covers it, reaches every
// row, and every other caller the rows one member of the rule names it in.
// A member that holds a UUID compares with a subject that is one, a list
// of ids holds it, text compares with the subject as it is, a path steps
// through the live rows of each relation's table, and a seat is held by an
// occupant or by the subject its fromField holds. A member the subject
// cannot be compared with is null, which admits no row and hides no other
// member's. Tenancy composes: a @tenantScoped table's rows, and those of
// each @tenantScoped table a path steps through, are the tenant's alone,
// and a soft-deleted row is left out, as a read leaves it out.
//
// It honors no bypass. app.tenant_bypass, which the table's row-level
// security policy reads, widens nothing here: the view's own tenant
// condition holds whatever the policy admits.
//
// What a view cannot say as the handler does it does not approximate: a
// rule over a table with an @audience, or a path through one, whose rows
// the repositories hold to the caller's kind, teams and grants, is refused
// when the DDL is built, as is a table of a version graph's released rows.
// A caller that is no user of the API (a grant's holder, whose reads the
// repositories hold to its grants) is not what the settings describe.

// The settings a row-rule view reads.
const (
	// RowRuleSubjectSetting holds the caller's subject.
	RowRuleSubjectSetting = "app.subject"
	// RowRulePermissionsSetting holds the caller's permissions, a JSON
	// array of strings.
	RowRulePermissionsSetting = "app.permissions"
	// RowRuleTenantSetting holds the tenant, as the tables' row-level
	// security reads it.
	RowRuleTenantSetting = "app.tenant_id"
)

// RowRuleViewSuffix follows a table's name in its row-rule view's.
const RowRuleViewSuffix = "_row_rule"

// The functions a schema with row-rule views keeps.
const (
	// RowRuleSubjectUUIDFunction reads a subject as a UUID, from either of
	// its forms, or as null.
	RowRuleSubjectUUIDFunction = "row_rule_subject_uuid"
	// RowRuleSeatSubjectFunction is a subject as a seat's occupant holds
	// it: a hyphenated UUID in base62, any other text as it is.
	RowRuleSeatSubjectFunction = "row_rule_seat_subject"
	// RowRuleFunctionArguments is either function's argument list, as DROP
	// FUNCTION names it.
	RowRuleFunctionArguments = "TEXT"
)

// rowRuleSeatPrefix opens a member of a rule that names a seat.
const rowRuleSeatPrefix = "seat:"

// RowRule is a row rule as outputs.sql.rowRuleViews writes one: By and
// OverridePermission of a @tableOperation (D108).
type RowRule struct {
	By                 []string
	OverridePermission string
}

// RowRuleView is one table's row-rule view.
type RowRuleView struct {
	// TypeName is the table's type, Table its table and Name the view.
	TypeName   string
	Table      string
	Name       string
	QuotedName string

	Rule RowRule

	// Columns are the columns the view publishes, in the table's order.
	Columns []RowRuleViewColumn
	// Settings are the settings the view reads, each of which its guard
	// holds to a value, in the guard's order.
	Settings []string
	// Guards and Conditions are the WHERE's conjuncts, the guard first.
	Guards     []string
	Conditions []string
	// From is the table as the SELECT names it.
	From string
	// Reads are the table columns the view reads, sorted.
	Reads []ProjectionRead
}

// RowRuleViewColumn is one column a row-rule view publishes.
type RowRuleViewColumn struct {
	Name     string
	Expr     string
	Type     string
	Nullable bool
}

// RowRuleFunction is a function the row-rule views of a schema call.
type RowRuleFunction struct {
	Name string
	sql  string
}

// FunctionSQL is the CREATE OR REPLACE FUNCTION statement, without its
// semicolon.
func (f RowRuleFunction) FunctionSQL() string { return f.sql }

// rowRuleSetting reads a setting as a row-rule view does: null when it is
// unset or empty.
func rowRuleSetting(name string) string {
	return "NULLIF(current_setting(" + sqlutil.QuoteLiteral(name) + ", true), '')"
}

// rowRuleSubjectUUID is the caller's subject as a UUID, read once a query.
func rowRuleSubjectUUID() string {
	return "(SELECT " + sqlutil.QuoteIdentifier(RowRuleSubjectUUIDFunction) + "(" + rowRuleSetting(RowRuleSubjectSetting) + "))"
}

// rowRuleSeatSubject is the caller's subject as a seat holds it, read once
// a query.
func rowRuleSeatSubject() string {
	return "(SELECT " + sqlutil.QuoteIdentifier(RowRuleSeatSubjectFunction) + "(" + rowRuleSetting(RowRuleSubjectSetting) + "))"
}

// rowRuleTenant is the tenant a @tenantScoped table's rows are held to.
func rowRuleTenant() string {
	return rowRuleSetting(RowRuleTenantSetting) + "::uuid"
}

// rowRuleCovering are the permissions that cover required, as the
// runtimes' covers reads one: required itself and each prefix of it that
// ends before a dot.
func rowRuleCovering(required string) []string {
	var out []string
	for i := range len(required) {
		if required[i] == '.' {
			out = append(out, required[:i])
		}
	}
	return append(out, required)
}

// rowRuleBuilder builds the row-rule views of one schema.
type rowRuleBuilder struct {
	schema *ir.Schema
	models map[string]*sqlutil.TableModel
	reads  map[ProjectionRead]bool
	// subjectUUID and seatSubject record which functions the views call.
	subjectUUID bool
	seatSubject bool
}

// buildRowRuleViews builds the view of each table rules names (plus a
// permission-only view for every remaining eligible table when
// defaultPermission is non-empty), sorted by table type, and the functions
// they call. It refuses an explicit rule it cannot hold a reader to as the
// API's handler does.
func buildRowRuleViews(rules map[string]RowRule, defaultPermission string, schema *ir.Schema, deps map[string]*ir.Schema, tables []Table, joinTables []JoinTable, historyTables []HistoryTable, projections []ProjectionView) ([]RowRuleView, []RowRuleFunction, error) {
	if len(rules) == 0 && defaultPermission == "" {
		return nil, nil, nil
	}
	if defaultPermission != "" && (defaultPermission != strings.TrimSpace(defaultPermission) || strings.ContainsAny(defaultPermission, " \t\n\r\x00")) {
		return nil, nil, fmt.Errorf("outputs.sql.defaultRowRulePermission %q must not contain whitespace or control characters", defaultPermission)
	}
	modelled, err := sqlutil.TablesOf(schema, deps)
	if err != nil {
		return nil, nil, fmt.Errorf("outputs.sql.rowRuleViews: %w", err)
	}
	b := &rowRuleBuilder{schema: schema, models: map[string]*sqlutil.TableModel{}}
	for i := range modelled {
		b.models[modelled[i].Type] = &modelled[i]
	}
	ddl := map[string]*Table{}
	taken := map[string]string{}
	for i := range tables {
		ddl[tables[i].OriginalName+"/"+tables[i].Name] = &tables[i]
		taken[tables[i].Name] = "the table of " + tables[i].OriginalName
	}
	for _, jt := range joinTables {
		taken[jt.Name] = "a join table"
	}
	for _, h := range historyTables {
		taken[h.Name] = "the history table of " + h.SourceTableName
	}
	for _, p := range projections {
		if p.Pool == "" {
			taken[p.Name] = "the projection " + p.TypeName
		}
	}

	var views []RowRuleView
	for _, typeName := range slices.Sorted(maps.Keys(rules)) {
		owner := "outputs.sql.rowRuleViews." + typeName
		model := b.models[typeName]
		if model == nil {
			return nil, nil, fmt.Errorf("%s: %s is no table of %s; a row-rule view is a view of one of the service's tables", owner, typeName, schema.Name)
		}
		table := ddl[typeName+"/"+model.Name]
		if table == nil {
			return nil, nil, fmt.Errorf("%s: the table of %s is not in the DDL", owner, typeName)
		}
		view, err := b.view(owner, rules[typeName], model, table)
		if err != nil {
			return nil, nil, err
		}
		if len(view.Name) > sqlutil.PostgresIdentifierLimit {
			return nil, nil, fmt.Errorf("%s: its view %s is %d bytes, over PostgreSQL's %d-byte limit; give the table a shorter name", owner, view.Name, len(view.Name), sqlutil.PostgresIdentifierLimit)
		}
		if what, ok := taken[view.Name]; ok {
			return nil, nil, fmt.Errorf("%s: its view is %s, the name of %s; rename one of them", owner, view.Name, what)
		}
		taken[view.Name] = "the row-rule view of " + typeName
		views = append(views, view)
	}

	if defaultPermission != "" {
		defaultRule := RowRule{OverridePermission: defaultPermission}
		for i := range modelled {
			model := &modelled[i]
			if _, explicit := rules[model.Type]; explicit {
				continue
			}
			td := schema.Types[model.Type]
			if td == nil || td.IdempotencyKeys != nil || td.Queue != nil || td.BehaviorQueue != nil || td.Origin == ir.OriginVersionGraph {
				continue
			}
			if b.refuse(model) != "" {
				continue
			}
			table := ddl[model.Type+"/"+model.Name]
			if table == nil || !hasVisibleRowRuleColumns(model, table) {
				continue
			}
			owner := "outputs.sql.defaultRowRulePermission (" + model.Type + ")"
			view, err := b.view(owner, defaultRule, model, table)
			if err != nil {
				return nil, nil, err
			}
			if len(view.Name) > sqlutil.PostgresIdentifierLimit {
				return nil, nil, fmt.Errorf("%s: its view %s is %d bytes, over PostgreSQL's %d-byte limit; give the table a shorter name", owner, view.Name, len(view.Name), sqlutil.PostgresIdentifierLimit)
			}
			if what, ok := taken[view.Name]; ok {
				return nil, nil, fmt.Errorf("%s: its view is %s, the name of %s; rename one of them", owner, view.Name, what)
			}
			taken[view.Name] = "the row-rule view of " + model.Type
			views = append(views, view)
		}
	}

	slices.SortFunc(views, func(x, y RowRuleView) int {
		return strings.Compare(x.TypeName, y.TypeName)
	})

	var functions []RowRuleFunction
	if b.subjectUUID {
		functions = append(functions, RowRuleFunction{Name: RowRuleSubjectUUIDFunction, sql: rowRuleSubjectUUIDSQL})
	}
	if b.seatSubject {
		functions = append(functions, RowRuleFunction{Name: RowRuleSeatSubjectFunction, sql: rowRuleSeatSubjectSQL})
	}
	return views, functions, nil
}

func hasVisibleRowRuleColumns(model *sqlutil.TableModel, table *Table) bool {
	hidden := map[string]bool{}
	for i := range model.Columns {
		if c := &model.Columns[i]; c.Secret || c.Encrypted {
			hidden[c.Name] = true
			if c.BlindIndex != "" {
				hidden[c.BlindIndex] = true
			}
		}
	}
	for _, col := range table.Columns {
		if !hidden[col.Name] {
			return true
		}
	}
	return false
}

// refuse says why table cannot be read as the API's repositories read it,
// or "".
func (b *rowRuleBuilder) refuse(model *sqlutil.TableModel) string {
	switch {
	case model.Audience != nil:
		return fmt.Sprintf("%s has an @audience, which holds its rows to the caller's kind, teams and grants, and a row-rule view reads none of them", model.Type)
	case model.LiveRoot != "":
		return fmt.Sprintf("%s holds a version graph's released rows, which a read holds to their root, and a row-rule view does not", model.Type)
	case model.Materialized:
		return fmt.Sprintf("%s is a materialized view", model.Type)
	}
	return ""
}

// scope are the conditions every read of table carries beside its filter:
// the tenant's rows of a @tenantScoped table, and the live rows of a
// soft-deletable one.
func (b *rowRuleBuilder) scope(model *sqlutil.TableModel) []string {
	var out []string
	if model.TenantScoped {
		out = append(out, sqlutil.Qualify(model.Name, model.TenantColumn)+" = "+rowRuleTenant())
		b.read(model.Name, model.TenantColumn)
	}
	if model.SoftDelete {
		out = append(out, model.Quoted+"."+model.AuditQuoted(sqlutil.AuditDeletedAt)+" IS NULL")
		if c := model.AuditColumn(sqlutil.AuditDeletedAt); c != nil {
			b.read(model.Name, c.Name)
		}
	}
	return out
}

func (b *rowRuleBuilder) read(table, column string) {
	if b.reads == nil {
		b.reads = map[ProjectionRead]bool{}
	}
	b.reads[ProjectionRead{Table: table, Column: column}] = true
}

// subjectMember reports whether a rule may name the column, as the loader
// holds a @tableOperation's by (D108): it holds one subject, a UUID, a
// to-one relation's key or text, or a list of ids, and is the row's own to
// say: createdBy alone among the audit fields, no field a behavior owns,
// no secret.
func (b *rowRuleBuilder) subjectMember(model *sqlutil.TableModel, c *sqlutil.ColumnModel) bool {
	anchors := false
	if td := b.schema.Types[model.Type]; td != nil {
		_, anchors = td.FieldBehavior(c.Field)
	}
	return (c.Filter == sqlutil.FilterUUID || c.Filter == sqlutil.FilterString || c.IsIDList()) &&
		(c.Audit == "" || c.Audit == sqlutil.AuditCreatedBy) &&
		!c.Secret && !c.Encrypted && !c.Internal && !anchors && (c.Def == nil || !c.Def.Owned())
}

// member finds the column a rule's member names on model, as a view names
// it: a field of its own name, or a to-one relation's key (assigneeId).
func rowRuleMember(model *sqlutil.TableModel, name string) *sqlutil.ColumnModel {
	for i := range model.Columns {
		c := &model.Columns[i]
		if (c.Relation == "" && c.Field == name) || (c.Relation != "" && c.Field+"Id" == name) {
			return c
		}
	}
	return nil
}

// names is the condition that a column holds the caller's subject: a UUID
// compared with the subject as one, a list of ids that holds it, or text
// compared with the subject as it is, cast to the column's type as a bound
// value takes it.
func (b *rowRuleBuilder) names(owner, member string, model *sqlutil.TableModel, c *sqlutil.ColumnModel) (string, error) {
	b.read(model.Name, c.Name)
	// A relation's key has its target's key's type, and a list its
	// element's.
	sqlType := c.Class.SQLType
	switch {
	case c.IsIDList():
		if !strings.EqualFold(sqlType, "UUID") {
			return "", fmt.Errorf("%s: by names %s, a list of %s, and a row-rule view compares a list of UUID alone", owner, member, sqlType)
		}
		b.subjectUUID = true
		return rowRuleSubjectUUID() + " = ANY(" + c.Qualified + ")", nil
	case c.Filter == sqlutil.FilterUUID:
		if !strings.EqualFold(sqlType, "UUID") {
			return "", fmt.Errorf("%s: by names %s, whose column is %s, and a row-rule view compares a UUID column alone as a UUID", owner, member, sqlType)
		}
		b.subjectUUID = true
		return c.Qualified + " = " + rowRuleSubjectUUID(), nil
	default:
		if sqlType == "" {
			return "", fmt.Errorf("%s: by names %s, whose column's type the DDL does not say", owner, member)
		}
		return c.Qualified + " = " + rowRuleSetting(RowRuleSubjectSetting) + "::" + sqlType, nil
	}
}

// path is the condition of a member that is a path (D156): each step a
// probe of the relation's table, as a repository's filter through it is,
// held to that table's scope, and the last a member that holds a subject.
func (b *rowRuleBuilder) path(owner, member string, model *sqlutil.TableModel, steps []string) (string, error) {
	if len(steps) == 1 {
		c := rowRuleMember(model, steps[0])
		switch {
		case c == nil:
			return "", fmt.Errorf("%s: by names %s, which ends at %s, no member of %s; a row rule names a member that holds a subject", owner, member, steps[0], model.Type)
		case !b.subjectMember(model, c):
			return "", fmt.Errorf("%s: by names %s, which holds no subject a row rule compares the caller with: text, a UUID, a list of UUIDs, a to-one relation's key or createdBy, none of them secret or a behavior's", owner, member)
		}
		return b.names(owner, member, model, c)
	}
	step := steps[0]
	for _, rel := range model.ToOne {
		if rel.Field != step {
			continue
		}
		target := b.models[rel.Target]
		if target == nil {
			return "", fmt.Errorf("%s: by names %s, whose step %s reaches %s, which is no table of %s", owner, member, step, rel.Target, b.schema.Name)
		}
		if why := b.refuse(target); why != "" {
			return "", fmt.Errorf("%s: by names %s, and %s", owner, member, why)
		}
		inner, err := b.path(owner, member, target, steps[1:])
		if err != nil {
			return "", err
		}
		b.read(model.Name, rel.Column)
		b.read(target.Name, target.Key)
		return fmt.Sprintf(rel.Probe, rowRuleWhere(append([]string{inner}, b.scope(target)...))), nil
	}
	for _, rel := range model.ToMany {
		if rel.Name != step {
			continue
		}
		source := b.models[rel.Source]
		if source == nil {
			return "", fmt.Errorf("%s: by names %s, whose step %s reaches %s, which is no table of %s", owner, member, step, rel.Source, b.schema.Name)
		}
		if why := b.refuse(source); why != "" {
			return "", fmt.Errorf("%s: by names %s, and %s", owner, member, why)
		}
		inner, err := b.path(owner, member, source, steps[1:])
		if err != nil {
			return "", err
		}
		where := rowRuleWhere(append([]string{inner}, b.scope(source)...))
		b.read(model.Name, model.Key)
		if rel.Join != nil {
			b.read(source.Name, source.Key)
			return fmt.Sprintf(rel.Join.Probe, where), nil
		}
		if rel.Column == "" {
			return "", fmt.Errorf("%s: by names %s, whose step %s reads a relation of %s that has no column", owner, member, step, source.Type)
		}
		b.read(source.Name, rel.Column)
		return sqlutil.Qualify(model.Name, model.Key) + " IN (SELECT " + sqlutil.Qualify(source.Name, rel.Column) + " FROM " + source.Quoted + where + ")", nil
	}
	var known []string
	for _, rel := range model.ToOne {
		known = append(known, rel.Field)
	}
	for _, rel := range model.ToMany {
		known = append(known, rel.Name)
	}
	listed := "it has none"
	if len(known) > 0 {
		listed = strings.Join(known, ", ")
	}
	return "", fmt.Errorf("%s: by names %s, whose step %s is no relation of %s; a path steps through the to-one and one-to-many relations each table declares (%s)", owner, member, step, model.Type, listed)
}

// rowRuleWhere is a subquery's WHERE of conditions, as a probe takes it.
func rowRuleWhere(conditions []string) string {
	return " WHERE " + strings.Join(conditions, " AND ")
}

// seat is the condition of a member that names a seat of the table's Seats
// behavior (#681): an occupant row of the seat that holds the subject, or
// the seat's fromField holding it.
func (b *rowRuleBuilder) seat(owner, member string, model *sqlutil.TableModel, name string) (string, error) {
	td := b.schema.Types[model.Type]
	seats := sqlutil.SeatsOf(b.schema, td)
	if seats == nil {
		return "", fmt.Errorf("%s: by names %q, a seat of Seats, which %s does not implement", owner, member, model.Type)
	}
	var seat *sqlutil.SeatModel
	var listed []string
	for i := range seats.Seats {
		listed = append(listed, seats.Seats[i].Name)
		if seats.Seats[i].Name == name {
			seat = &seats.Seats[i]
		}
	}
	if seat == nil {
		return "", fmt.Errorf("%s: by names %q, which is not a seat of %s's Seats (its seats: %s)", owner, member, model.Type, strings.Join(listed, ", "))
	}
	b.seatSubject = true
	b.read(model.Name, model.Key)
	branches := []string{fmt.Sprintf("EXISTS (SELECT 1 FROM %s WHERE %s = %s AND %s = %s AND %s = %s)",
		seats.Table, seats.RowColumn, sqlutil.Qualify(model.Name, model.Key),
		seats.SeatColumn, sqlutil.QuoteLiteral(name), seats.SubjectColumn, rowRuleSeatSubject())}
	if seat.FromField != "" {
		var from *sqlutil.ColumnModel
		for i := range model.Columns {
			if model.Columns[i].Field == seat.FromField {
				from = &model.Columns[i]
			}
		}
		if from != nil {
			b.read(model.Name, from.Name)
			sqlType := from.Class.SQLType
			switch {
			case from.Class.UUIDLike:
				if !strings.EqualFold(sqlType, "UUID") {
					return "", fmt.Errorf("%s: by names %q, whose fromField %s is %s, and a row-rule view compares a UUID column alone as a UUID", owner, member, seat.FromField, sqlType)
				}
				b.subjectUUID = true
				branches = append(branches, from.Qualified+" = "+rowRuleSubjectUUID())
			case sqlType == "":
				return "", fmt.Errorf("%s: by names %q, whose fromField %s has a column whose type the DDL does not say", owner, member, seat.FromField)
			default:
				branches = append(branches,
					from.Qualified+" = "+rowRuleSeatSubject()+"::"+sqlType,
					from.Qualified+" = "+rowRuleSetting(RowRuleSubjectSetting)+"::"+sqlType)
			}
		}
	}
	if len(branches) == 1 {
		return branches[0], nil
	}
	return "(" + strings.Join(branches, " OR ") + ")", nil
}

// view builds the row-rule view of one table.
func (b *rowRuleBuilder) view(owner string, rule RowRule, model *sqlutil.TableModel, table *Table) (RowRuleView, error) {
	b.reads = nil
	view := RowRuleView{
		TypeName: model.Type,
		Table:    model.Name,
		Name:     model.Name + RowRuleViewSuffix,
		Rule:     RowRule{By: slices.Clone(rule.By), OverridePermission: rule.OverridePermission},
		From:     model.Quoted,
	}
	view.QuotedName = sqlutil.QuoteIdentifier(view.Name)
	if why := b.refuse(model); why != "" {
		return view, fmt.Errorf("%s: %s", owner, why)
	}
	if len(rule.By) == 0 && rule.OverridePermission == "" {
		return view, fmt.Errorf("%s: by or overridePermission must be set", owner)
	}

	// The members, ORed, each as the handler's filter writes it.
	seen := map[string]bool{}
	var members []string
	for _, member := range rule.By {
		if seen[member] {
			return view, fmt.Errorf("%s: by names %s twice", owner, member)
		}
		seen[member] = true
		var condition string
		var err error
		if name, ok := strings.CutPrefix(member, rowRuleSeatPrefix); ok {
			condition, err = b.seat(owner, member, model, name)
		} else {
			condition, err = b.path(owner, member, model, strings.Split(member, "."))
		}
		if err != nil {
			return view, err
		}
		members = append(members, condition)
	}

	// The guard: every setting the view reads holds a value.
	view.Settings = []string{RowRuleSubjectSetting}
	if rule.OverridePermission != "" {
		view.Settings = append(view.Settings, RowRulePermissionsSetting)
	}
	tenant := model.TenantScoped
	for read := range b.reads {
		if read.Column == ir.TenantIDColumn {
			tenant = true
		}
	}
	if tenant {
		view.Settings = append(view.Settings, RowRuleTenantSetting)
	}
	for _, setting := range view.Settings {
		view.Guards = append(view.Guards, rowRuleSetting(setting)+" IS NOT NULL")
	}

	view.Conditions = b.scope(model)
	reach := members
	if rule.OverridePermission != "" {
		covering := rowRuleCovering(rule.OverridePermission)
		for i := range covering {
			covering[i] = sqlutil.QuoteLiteral(covering[i])
		}
		// The caller's permissions, read once a query: an array holds a
		// permission that covers the override, and anything else holds
		// none.
		override := fmt.Sprintf("(SELECT CASE WHEN jsonb_typeof(held.permissions) = 'array' THEN EXISTS (SELECT 1 FROM jsonb_array_elements_text(held.permissions) AS permission(name) WHERE permission.name IN (%s)) ELSE false END FROM (SELECT %s::jsonb AS permissions) AS held)",
			strings.Join(covering, ", "), rowRuleSetting(RowRulePermissionsSetting))
		reach = append([]string{override}, members...)
	}
	view.Conditions = append(view.Conditions, "(\n    "+strings.Join(reach, "\n    OR ")+"\n  )")

	// The columns: the table's, but a secret's and its blind index's.
	hidden := map[string]bool{}
	for i := range model.Columns {
		if c := &model.Columns[i]; c.Secret || c.Encrypted {
			hidden[c.Name] = true
			if c.BlindIndex != "" {
				hidden[c.BlindIndex] = true
			}
		}
	}
	for _, col := range table.Columns {
		if hidden[col.Name] {
			continue
		}
		view.Columns = append(view.Columns, RowRuleViewColumn{
			Name: col.Name, Expr: sqlutil.Qualify(model.Name, col.Name), Type: col.Type, Nullable: col.Nullable,
		})
		b.read(model.Name, col.Name)
	}
	if len(view.Columns) == 0 {
		return view, fmt.Errorf("%s: every column of %s is secret, and a view publishes none", owner, model.Type)
	}

	view.Reads = make([]ProjectionRead, 0, len(b.reads))
	for read := range b.reads {
		view.Reads = append(view.Reads, read)
	}
	slices.SortFunc(view.Reads, func(x, y ProjectionRead) int {
		if c := strings.Compare(x.Table, y.Table); c != 0 {
			return c
		}
		return strings.Compare(x.Column, y.Column)
	})
	return view, nil
}

// RowRuleViewSelectSQL renders the SELECT a row-rule view wraps, without a
// trailing semicolon. Run under the settings the view reads, it returns
// the rows the view serves.
func RowRuleViewSelectSQL(view RowRuleView) string {
	var b strings.Builder
	b.WriteString("SELECT\n")
	for i, col := range view.Columns {
		sep := ","
		if i == len(view.Columns)-1 {
			sep = ""
		}
		fmt.Fprintf(&b, "  %s%s\n", col.Expr, sep)
	}
	fmt.Fprintf(&b, "FROM %s\n", view.From)
	for i, condition := range append(slices.Clone(view.Guards), view.Conditions...) {
		if i == 0 {
			fmt.Fprintf(&b, "WHERE %s", condition)
		} else {
			fmt.Fprintf(&b, "\n  AND %s", condition)
		}
	}
	return b.String()
}

// RowRuleViewStatements renders a row-rule view's CREATE VIEW statement
// and its COMMENT, in order, each without its trailing semicolon.
// security_barrier keeps a function in a reader's query from seeing a row
// the rule excludes. The view names its table by its name alone, so it is
// created over the tables of the schema the DDL is applied in.
func RowRuleViewStatements(view RowRuleView) []string {
	var ruleParts []string
	if len(view.Rule.By) > 0 {
		ruleParts = append(ruleParts, "by "+strings.Join(view.Rule.By, ", "))
	}
	if view.Rule.OverridePermission != "" {
		ruleParts = append(ruleParts, "overridePermission "+view.Rule.OverridePermission)
	}
	rule := strings.Join(ruleParts, ", ")
	return []string{
		fmt.Sprintf("CREATE VIEW %s WITH (security_barrier = true) AS\n-- The rows of %s its row rule reaches for the caller the settings name\n-- (%s): none while a setting is unset or empty.\n%s",
			view.QuotedName, view.Table, strings.Join(view.Settings, ", "), RowRuleViewSelectSQL(view)),
		fmt.Sprintf("COMMENT ON VIEW %s IS %s", view.QuotedName,
			sqlutil.QuoteLiteral(fmt.Sprintf("Rows of %s its row rule reaches (%s); reads %s", view.Table, rule, strings.Join(view.Settings, ", ")))),
	}
}

// rowRuleUUIDPattern is a UUID's hyphenated form, as the runtimes read one.
const rowRuleUUIDPattern = `^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`

// rowRuleBase62 is the alphabet of a UUID's base62 form (D79).
const rowRuleBase62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// rowRuleSubjectUUIDSQL reads a subject as the runtimes' uuidValue does: a
// UUID from its hyphenated form or its base62 form, 1 to 22 characters no
// greater than the greatest UUID, and null for any other text. It names
// its built-ins by pg_catalog and takes its operators from there alone.
const rowRuleSubjectUUIDSQL = `CREATE OR REPLACE FUNCTION ` + RowRuleSubjectUUIDFunction + `(subject pg_catalog.text) RETURNS pg_catalog.uuid AS $$
DECLARE
  n pg_catalog.numeric := 0;
  digit pg_catalog.int4;
  hex pg_catalog.text := '';
BEGIN
  -- A subject as a UUID, from its hyphenated or its base62 form (D79), or
  -- NULL for a subject that is neither (#1097).
  IF subject IS NULL THEN
    RETURN NULL;
  END IF;
  IF subject ~ '` + rowRuleUUIDPattern + `' THEN
    RETURN subject::pg_catalog.uuid;
  END IF;
  IF pg_catalog.length(subject) < 1 OR pg_catalog.length(subject) > 22 THEN
    RETURN NULL;
  END IF;
  FOR i IN 1..pg_catalog.length(subject) LOOP
    digit := pg_catalog.strpos('` + rowRuleBase62 + `', pg_catalog.substr(subject, i, 1));
    IF digit = 0 THEN
      RETURN NULL;
    END IF;
    n := n * 62 + (digit - 1);
  END LOOP;
  IF n > 340282366920938463463374607431768211455 THEN
    RETURN NULL;
  END IF;
  FOR i IN 1..32 LOOP
    hex := pg_catalog.substr('0123456789abcdef', pg_catalog.mod(n, 16)::pg_catalog.int4 + 1, 1) || hex;
    n := pg_catalog.div(n, 16);
  END LOOP;
  RETURN hex::pg_catalog.uuid;
END;
$$ LANGUAGE plpgsql IMMUTABLE SET search_path = pg_catalog, pg_temp`

// rowRuleSeatSubjectSQL is a subject as a seat's occupant row holds it: a
// hyphenated UUID in base62, as the repositories write one, and any other
// text as it is.
const rowRuleSeatSubjectSQL = `CREATE OR REPLACE FUNCTION ` + RowRuleSeatSubjectFunction + `(subject pg_catalog.text) RETURNS pg_catalog.text AS $$
DECLARE
  n pg_catalog.numeric := 0;
  hex pg_catalog.text;
  base62 pg_catalog.text := '';
BEGIN
  -- A subject as a seat holds it: a hyphenated UUID in base62 (D79), any
  -- other text as it is (#1097).
  IF subject IS NULL OR subject !~ '` + rowRuleUUIDPattern + `' THEN
    RETURN subject;
  END IF;
  hex := pg_catalog.lower(pg_catalog.replace(subject, '-', ''));
  FOR i IN 1..32 LOOP
    n := n * 16 + (pg_catalog.strpos('0123456789abcdef', pg_catalog.substr(hex, i, 1)) - 1);
  END LOOP;
  IF n = 0 THEN
    RETURN '0';
  END IF;
  WHILE n > 0 LOOP
    base62 := pg_catalog.substr('` + rowRuleBase62 + `', pg_catalog.mod(n, 62)::pg_catalog.int4 + 1, 1) || base62;
    n := pg_catalog.div(n, 62);
  END LOOP;
  RETURN base62;
END;
$$ LANGUAGE plpgsql IMMUTABLE SET search_path = pg_catalog, pg_temp`
