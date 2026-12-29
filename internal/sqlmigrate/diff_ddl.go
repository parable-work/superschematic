package sqlmigrate

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The CHECK constraints and the raw SQL a schema declares (D83).

// diffChecks matches the checks of a table both models have by their
// column, renamed, since a column has at most one. A check that loosens
// what the column takes goes in expand, where the servers of either
// version write within it: a dropped one, and an enum's that every
// previous member stays in. One that tightens it goes in contract, after
// the servers that may write outside it are gone, and fails when a row is
// outside it (data-dependent): a new one over a column the previous
// version has, and an enum's that drops a member. Any other change drops
// the old check in expand and adds the new one in contract. A check over a
// column the plan adds goes in expand; one over a column contract drops
// goes with the column.
//
// A @check declaration's check is matched by the declaration's name. It
// reads several columns, which the servers of the previous version write
// without it, so a new or another one always goes in contract, also over
// columns the plan adds.
func (d *differ) diffChecks(ft, tt *Table) {
	first := len(d.changes)
	from := map[string]*Check{} // place, as the new model names its column -> check
	for _, fc := range ft.Checks {
		from[d.renamedCheck(ft.Name, fc, fc.Name).place()] = fc
	}
	for _, tc := range tt.Checks {
		fc := from[tc.place()]
		delete(from, tc.place())
		subject := constraintSubject(tt.Name, tc.Name)
		what := checkWhat(tt, tc)
		switch {
		case fc == nil:
			newColumn := tc.Row == nil && columnNamed(ft, d.renames.prevColumn(tt.Name, tc.Column)) == nil
			c := d.add(&change{
				op: opAddCheck, phase: Contract, subject: subject,
				table: tt.Name, check: tc, tableDef: tt, newColumn: newColumn,
			})
			if newColumn {
				c.phase = Expand
				continue
			}
			c.addHazard(HazardDataDependent, "", checkAddReason(tt, tc))
		case sameRule(d.renamedCheck(ft.Name, fc, fc.Name), tc):
			switch {
			case fc.Name == tc.Name:
			case tc.Row != nil && d.dialect.name() == SQLite:
				// SQLite says this name when the check refuses a row, and a
				// route finds the declaration by it. No ALTER TABLE of
				// SQLite's renames a check.
				d.add(&change{
					op: opReplaceCheck, phase: Expand, subject: subject,
					table: tt.Name, check: tc, oldCheck: fc, tableDef: tt,
				})
			default:
				d.renameConstraint(tt.Name, fc.Name, tc.Name).check = tc
			}
		default:
			if fc.Name != tc.Name {
				d.renameConstraint(tt.Name, fc.Name, tc.Name).check = tc
			}
			c := &change{
				op: opReplaceCheck, phase: Expand, subject: subject,
				table: tt.Name, check: tc, oldCheck: fc, tableDef: tt,
			}
			if fc.Row != nil && tc.Row != nil {
				// The servers of both versions write between the phases. Each
				// holds a new row to its own rule, but only the database judges
				// a write that changes some of the fields alone. So it takes
				// what either rule takes meanwhile, as the guard of a changed
				// @stateMachine does.
				before := d.renamedCheck(ft.Name, fc, tc.Name)
				if between := d.checkBetween(ft, tt, before, tc); between != nil {
					if !sameRule(between, before) || fc.Name != tc.Name && d.dialect.name() == SQLite {
						c.check = between
						d.add(c)
					}
					if !sameRule(between, tc) {
						d.add(&change{
							op: opReplaceCheck, phase: Contract, subject: subject,
							table: tt.Name, check: tc, oldCheck: between, tableDef: tt,
						}).addHazard(HazardDataDependent, "", checkAddReason(tt, tc))
					}
					continue
				}
			}
			switch {
			case len(fc.In) > 0 && len(tc.In) > 0 && subsetOf(fc.In, tc.In):
				// Every value the previous check took, the new one takes.
				d.add(c)
			case len(fc.In) > 0 && len(tc.In) > 0 && subsetOf(tc.In, fc.In):
				c.phase, c.oldCheck = Contract, d.renamedCheck(ft.Name, fc, tc.Name)
				d.add(c).addHazard(HazardDataDependent, "", fmt.Sprintf(
					"%s takes fewer values: validating %s fails when a row of %s holds %s.", what, tc.Name, tt.Name, strings.Join(quoted(missing(fc.In, tc.In)), " or ")))
			case sameListBounds(fc, tc) && len(fc.ElementsIn) > 0 && len(tc.ElementsIn) > 0 && subsetOf(fc.ElementsIn, tc.ElementsIn):
				// Every enum list the previous check took, the new one takes.
				d.add(c)
			case sameListBounds(fc, tc) && len(fc.ElementsIn) > 0 && len(tc.ElementsIn) > 0 && subsetOf(tc.ElementsIn, fc.ElementsIn):
				c.phase, c.oldCheck = Contract, d.renamedCheck(ft.Name, fc, tc.Name)
				d.add(c).addHazard(HazardDataDependent, "", fmt.Sprintf(
					"%s takes fewer values: validating %s fails when a row of %s holds %s.", what, tc.Name, tt.Name, strings.Join(quoted(missing(fc.ElementsIn, tc.ElementsIn)), " or ")))
			default:
				d.add(&change{
					op: opDropCheck, phase: Expand, subject: subject,
					table: tt.Name, oldCheck: d.renamedCheck(ft.Name, fc, tc.Name),
				})
				d.add(&change{
					op: opAddCheck, phase: Contract, subject: subject,
					table: tt.Name, check: tc, oldCheck: fc, tableDef: tt,
				}).addHazard(HazardDataDependent, "", checkAddReason(tt, tc))
			}
		}
	}
	for _, fc := range sortedChecks(from) {
		if fc.Row == nil && columnNamed(tt, d.renames.column(ft.Name, fc.Column)) == nil {
			// The column goes in contract, and its check with it.
			continue
		}
		d.add(&change{
			op: opDropCheck, phase: Expand, subject: constraintSubject(tt.Name, fc.Name),
			table: tt.Name, oldCheck: d.renamedCheck(ft.Name, fc, fc.Name),
		})
	}
	for _, c := range d.changes[first:] {
		c.hidden = ft.RLS || tt.RLS
	}
}

// checkBetween is what the database holds a row to between the phases, while a
// @check changes from before to after: what either of them takes. Nil when
// before reads a column whose type the plan changes, and it alone: it says
// nothing of the new type, so it goes before the type changes, and after comes
// in contract.
func (d *differ) checkBetween(ft, tt *Table, before, after *Check) *Check {
	for _, column := range before.Row.ColumnNames() {
		from, to := columnNamed(ft, d.renames.prevColumn(tt.Name, column)), columnNamed(tt, column)
		if _, both := after.Row.Columns[column]; !both && from != nil && to != nil && d.dialect.convert(from, to).kind != convertSame {
			return nil
		}
	}
	either := before.Row.Or(after.Row, func(column string) bool { return d.nullBetween(ft, tt, column) })
	if either == nil {
		return nil
	}
	return &Check{Name: after.Name, Row: either}
}

// nullBetween reports whether a column of tt, or one that contract drops, may
// hold no value between the phases, as betweenPhases leaves it.
func (d *differ) nullBetween(ft, tt *Table, column string) bool {
	from, to := columnNamed(ft, d.renames.prevColumn(tt.Name, column)), columnNamed(tt, column)
	switch {
	case from != nil && to != nil:
		return from.Nullable || to.Nullable
	case from != nil:
		return from.Nullable || from.Default == "" && from.Generated == ""
	}
	return to != nil && to.Nullable
}

// renamedCheck is a check of the previous model's table prevTable as
// expand leaves it: over its column's new name, under name.
func (d *differ) renamedCheck(prevTable string, c *Check, name string) *Check {
	out := *c
	if c.Row != nil {
		out.Row = c.Row.Rename(func(column string) string { return d.renames.column(prevTable, column) })
	} else {
		out.Column = d.renames.column(prevTable, c.Column)
	}
	out.Name = name
	return &out
}

func sortedChecks(m map[string]*Check) []*Check {
	out := make([]*Check, 0, len(m))
	for _, c := range m {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b *Check) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// checkAddReason is the data-dependent hazard of adding check c in
// contract, whether the column had another check before or none, so the
// plan from the model between the phases says the same.
func checkAddReason(t *Table, c *Check) string {
	return fmt.Sprintf("%s gets a CHECK in the database: validating %s fails when a row of %s holds %s.%s",
		checkWhat(t, c), c.Name, t.Name, checkBreach(c), jsonNullRepair(t, c))
}

// jsonNullRepair is what checkAddReason says of the check of a column's kind
// of JSON over rows the generated code wrote: a required list or map without
// a value was JSON's null, which the check refuses. The plan does not run the
// statement by itself, since a @versioned or a @fenced table has rules of its
// own for every write. "" for any other check.
func jsonNullRepair(t *Table, c *Check) string {
	col := columnNamed(t, c.Column)
	if c.JSON == "" || col == nil || col.Nullable {
		return ""
	}
	const wrote = " The generated code of earlier versions wrote JSON's null for one without a value: "
	if c.ListMin != nil && *c.ListMin > 0 {
		return wrote + "give those rows a list first."
	}
	name := sqlutil.QuoteIdentifier(c.Column)
	text := name
	if col.Type == "JSON" {
		// Postgres compares no two values of this type.
		text += "::text"
	}
	run := fmt.Sprintf("run UPDATE %s SET %s = '%s' WHERE %s = 'null' first", sqlutil.QuoteIdentifier(t.Name), name, c.JSON.Empty(), text)
	if c.JSON == sqlutil.JSONObject {
		return wrote + run + ", with the members that its type requires in place of {}."
	}
	return wrote + run + "."
}

// checkWhat names the field a check holds to its rule, or the @check
// declaration it is.
func checkWhat(t *Table, c *Check) string {
	if c.Row != nil {
		return "The @check " + c.Row.Name + " of " + t.Name
	}
	if col := columnNamed(t, c.Column); col != nil {
		return fieldOf(t, col)
	}
	return t.Name + "." + c.Column
}

// checkBreach says what a row that fails the check holds, ending a
// sentence.
func checkBreach(c *Check) string {
	if breach := c.spec().Breach(); breach != "" {
		return breach
	}
	if len(c.In) > 0 {
		return "a value other than " + strings.Join(quoted(c.In), ", ")
	}
	switch {
	case c.JSON == sqlutil.JSONObject:
		return "anything but a JSON object"
	case c.JSON == sqlutil.JSONArray && c.ListMin != nil && c.ListMax != nil:
		return fmt.Sprintf("anything but a JSON list of %d to %d elements", *c.ListMin, *c.ListMax)
	case c.JSON == sqlutil.JSONArray && c.ListMin != nil:
		return fmt.Sprintf("anything but a JSON list of %d or more elements", *c.ListMin)
	case c.JSON == sqlutil.JSONArray && c.ListMax != nil:
		return fmt.Sprintf("anything but a JSON list of at most %d elements", *c.ListMax)
	case c.JSON == sqlutil.JSONArray:
		return "anything but a JSON list"
	}
	if c.ListMin != nil || c.ListMax != nil || len(c.ElementsIn) > 0 {
		var parts []string
		if c.ListMin != nil {
			parts = append(parts, fmt.Sprintf("fewer than %d elements", *c.ListMin))
		}
		if c.ListMax != nil {
			parts = append(parts, fmt.Sprintf("more than %d elements", *c.ListMax))
		}
		if len(c.ElementsIn) > 0 {
			parts = append(parts, "an element other than "+strings.Join(quoted(c.ElementsIn), ", "))
		}
		return "a list with " + strings.Join(parts, " or ")
	}
	var parts []string
	number := func(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }
	if c.Min != nil {
		parts = append(parts, "below "+number(*c.Min))
	}
	if c.Max != nil {
		parts = append(parts, "above "+number(*c.Max))
	}
	if c.MinLength != nil {
		parts = append(parts, fmt.Sprintf("shorter than %d characters", *c.MinLength))
	}
	if c.MaxLength != nil {
		parts = append(parts, fmt.Sprintf("longer than %d characters", *c.MaxLength))
	}
	if c.Pattern != "" {
		parts = append(parts, fmt.Sprintf("not matching %s", c.Pattern))
	}
	return "a value " + strings.Join(parts, " or ")
}

func sameListBounds(a, b *Check) bool {
	eqI := func(x, y *int) bool { return (x == nil) == (y == nil) && (x == nil || *x == *y) }
	return eqI(a.ListMin, b.ListMin) && eqI(a.ListMax, b.ListMax)
}

func quoted(values []string) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = "'" + v + "'"
	}
	return out
}

// subsetOf reports whether every value of a is in b.
func subsetOf(a, b []string) bool {
	for _, v := range a {
		if !slices.Contains(b, v) {
			return false
		}
	}
	return true
}

// missing lists the values of a that b lacks.
func missing(a, b []string) []string {
	var out []string
	for _, v := range a {
		if !slices.Contains(b, v) {
			out = append(out, v)
		}
	}
	return out
}

// diffRawSQL matches the pieces of raw SQL by id (D83). A new piece, and
// one whose checksum changes, runs in expand, at its place among the
// objects the plan creates; one the new model no longer declares runs its
// down in contract, before anything is dropped, the last to run first.
// Each step is raw-sql, since the planner cannot judge what the SQL does,
// except in a plan from an empty database, which create.sql is.
func (d *differ) diffRawSQL(wrappedDrops, wrappedRuns map[string]bool) {
	from := map[string]*RawSQL{}
	for _, p := range d.from.RawSQL {
		from[p.ID] = p
	}
	to := map[string]bool{}
	for i, p := range d.to.RawSQL {
		to[p.ID] = true
		if wrappedRuns[p.ID] {
			continue
		}
		fp := from[p.ID]
		if fp != nil && fp.Checksum == p.Checksum && !wrappedDrops[p.ID] {
			continue
		}
		c := d.add(&change{op: opRunRawSQL, phase: Expand, subject: rawSQLSubject(p.ID), raw: p, oldRaw: fp, order: i})
		switch {
		case d.empty:
		case fp == nil:
			c.addHazard(HazardRawSQL, "", fmt.Sprintf(
				"The raw SQL %s (%s) runs for the first time; the planner cannot judge what it does.", p.ID, p.Origin))
		default:
			c.addHazard(HazardRawSQL, "", fmt.Sprintf(
				"The raw SQL %s (%s) changed: the step runs its statements again, over what the previous ones made; the planner cannot judge what they do.", p.ID, p.Origin))
		}
	}
	for i, p := range d.from.RawSQL {
		if to[p.ID] || wrappedDrops[p.ID] {
			continue
		}
		c := d.add(&change{op: opUndoRawSQL, phase: Contract, subject: rawSQLSubject(p.ID), oldRaw: p, order: -i})
		if len(p.Down) == 0 {
			c.addHazard(HazardRawSQL, "", fmt.Sprintf(
				"The raw SQL %s is no longer declared and has no down: nothing undoes what it made; drop that by hand.", p.ID))
			continue
		}
		c.addHazard(HazardRawSQL, "", fmt.Sprintf(
			"The raw SQL %s is no longer declared: the step runs its down; the planner cannot judge what it does.", p.ID))
	}
}

// diffRLS compares PostgreSQL Row-Level Security flags and policies on a
// table present in both models (#923).
//
// Phase ordering:
//   - Creating or replacing a policy runs in Expand so the policy is in place
//     before RLS is enabled and policy updates take effect cleanly.
//   - Enabling RLS on an existing table runs in Contract (after new servers
//     roll out setting app.tenant_id and existing rows are backfilled) with
//     data-dependent and compat hazards on rls:<table>.
//   - Disabling RLS and dropping policies run in Contract (before any column
//     drop of tenant_id) with destructive and compat hazards on rls:<table>.
func (d *differ) diffRLS(ft, tt *Table) {
	fromPolicies := map[string]*Policy{}
	for _, p := range ft.Policies {
		fromPolicies[p.Name] = p
	}
	matched := map[string]bool{}
	for _, tp := range tt.Policies {
		fp := fromPolicies[tp.Name]
		if fp == nil {
			d.add(&change{
				op: opCreatePolicy, phase: Expand, subject: policySubject(tt.Name, tp.Name),
				table: tt.Name, policy: tp,
			})
			continue
		}
		matched[fp.Name] = true
		if fp.Using != tp.Using || fp.WithCheck != tp.WithCheck {
			c := d.add(&change{
				op: opReplacePolicy, phase: Expand, subject: policySubject(tt.Name, tp.Name),
				table: tt.Name, policy: tp, oldPolicy: fp,
			})
			c.addHazard(HazardCompat, "", fmt.Sprintf(
				"Policy %s on %s changed: row visibility and write checks change immediately for running servers.",
				tp.Name, tt.Name))
		}
	}
	for _, fp := range ft.Policies {
		if matched[fp.Name] {
			continue
		}
		c := d.add(&change{
			op: opDropPolicy, phase: Contract, subject: policySubject(tt.Name, fp.Name),
			table: tt.Name, oldPolicy: fp,
		})
		if tt.RLS {
			c.hazards = append(c.hazards,
				&Hazard{
					ID:      HazardID(HazardDestructive, rlsSubject(tt.Name), ""),
					Class:   HazardDestructive,
					Subject: rlsSubject(tt.Name),
					Reason:  fmt.Sprintf("Dropping RLS policy %s on %s alters or removes database-enforced tenant isolation.", fp.Name, tt.Name),
				},
				&Hazard{
					ID:      HazardID(HazardCompat, rlsSubject(tt.Name), ""),
					Class:   HazardCompat,
					Subject: rlsSubject(tt.Name),
					Reason:  fmt.Sprintf("Dropping RLS policy %s on %s changes row visibility guarantees for servers built from the previous version.", fp.Name, tt.Name),
				},
			)
		}
	}

	switch {
	case !ft.RLS && tt.RLS:
		c := d.add(&change{
			op: opEnableRLS, phase: Contract, subject: rlsSubject(tt.Name),
			table: tt.Name, tableDef: tt,
		})
		c.addHazard(HazardDataDependent, "", fmt.Sprintf(
			"Enabling Row-Level Security on existing table %s requires existing rows to have %s backfilled and sessions to set app.tenant_id or app.tenant_bypass.",
			tt.Name, ir.TenantIDColumn))
		c.addHazard(HazardCompat, "", fmt.Sprintf(
			"Enabling Row-Level Security on %s blocks queries from servers built from the previous version that do not set app.tenant_id.",
			tt.Name))
	case ft.RLS && !tt.RLS:
		c := d.add(&change{
			op: opDisableRLS, phase: Contract, subject: rlsSubject(tt.Name),
			table: tt.Name, tableDef: tt, hadForce: ft.ForceRLS,
		})
		c.addHazard(HazardDestructive, "", fmt.Sprintf(
			"Disabling Row-Level Security on %s removes database-enforced tenant isolation.",
			tt.Name))
		c.addHazard(HazardCompat, "", fmt.Sprintf(
			"Disabling Row-Level Security on %s removes row visibility isolation expected by servers built from the previous version.",
			tt.Name))
	case ft.RLS && tt.RLS && !ft.ForceRLS && tt.ForceRLS:
		c := d.add(&change{
			op: opEnableRLS, phase: Contract, subject: rlsSubject(tt.Name),
			table: tt.Name, tableDef: tt, forceOnly: true,
		})
		c.addHazard(HazardDataDependent, "", fmt.Sprintf(
			"Forcing Row-Level Security on %s applies tenant isolation policies to table owners and requires sessions to set app.tenant_id or app.tenant_bypass.",
			tt.Name))
		c.addHazard(HazardCompat, "", fmt.Sprintf(
			"Forcing Row-Level Security on %s blocks table-owner queries from servers built from the previous version that do not set app.tenant_id.",
			tt.Name))
	case ft.RLS && tt.RLS && ft.ForceRLS && !tt.ForceRLS:
		c := d.add(&change{
			op: opDisableRLS, phase: Contract, subject: rlsSubject(tt.Name),
			table: tt.Name, tableDef: tt, forceOnly: true, hadForce: true,
		})
		c.addHazard(HazardDestructive, "", fmt.Sprintf(
			"Removing FORCE ROW LEVEL SECURITY on %s allows table owners to bypass tenant isolation.",
			tt.Name))
		c.addHazard(HazardCompat, "", fmt.Sprintf(
			"Removing FORCE ROW LEVEL SECURITY on %s weakens row visibility isolation expected by servers built from the previous version.",
			tt.Name))
	}
}
