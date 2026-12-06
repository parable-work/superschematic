package sqlgen

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// An @audience table's triggers on SQLite (D182), which has no trigger
// functions and cannot set NEW, and whose triggers do not fire a trigger
// already running (recursive_triggers is off unless a connection turns it
// on, and nothing can count on that: D1 sets no pragma for a migration). So
// no trigger counts on another to finish its work:
//
//   - trg_<table>_audience_insert, after each insert, refuses an audience or
//     an agent access that is none of the known values (RAISE(ABORT), the
//     message naming the column and the values) and sets the row's
//     resolved columns, as the Postgres function does: everyone is NULL,
//     private a JSON array of the owner alone, named the owner and the ids
//     of audienceNamed in order, inherit the parent's resolved audience, or
//     the owner's alone for a row with no parent; the agent access, the
//     least open of the row's and an inherited parent's.
//   - trg_<table>_audience_update, after each update whose row's resolved
//     columns are not what its audience resolves to, refuses the same and
//     sets them. Its WHEN is what stops it once they are, so it holds
//     whether or not a connection turns recursive triggers on.
//   - trg_<table>_audience_cascade, on a table another inherits from, after
//     an update that changes a row's resolved columns, sets each inheriting
//     child row's from the parent's, as the parent's row now holds them. A
//     child table's own cascade then fires for its children in turn. A table
//     that inherits from itself (a folder in a folder) cannot count on that,
//     since its cascade is the one running: its cascade sets every inheriting
//     row below the parent at once, through a recursive CTE, each the
//     parent's audience and the least open agent access on its way down,
//     and then each other child table's rows below any of them. A child
//     table whose @audience names a queue (#734) has none of its rows set:
//     the parent is enqueued for it, as on Postgres, and below a table that
//     inherits from itself so is each inheriting row the cascade set, whose
//     own cascade does not fire. The queue's worker resolves the rows after
//     the commit (sqlutil.AudienceModel's SQLiteResolve), each updated with
//     no change, which the update's trigger resolves, and whose own
//     cascade then fires, as it does for a write of the row.
//
// The resolved audience is a JSON array of UUIDs in TEXT, as SQLite holds a
// UUID[] column (sqlmigrate's sqliteType), which a read compares the caller
// with through json_each. Each trigger reads the row it resolves as the
// table holds it, by its key, rather than NEW, which another trigger of the
// same write may have moved past.

// sqliteAudience is a table's audience columns quoted for SQLite.
type sqliteAudience struct {
	table, key, audience, named, agents, effective, effectiveAgents, owner string
	// parent, parentKey and parentColumn are empty for a table that
	// inherits from none.
	parent, parentKey, parentColumn string
	tenantCol                       string
	tenantScoped                    bool
	parentTenantScoped              bool
	values                          []string
}

func (t AudienceTrigger) sqlite(quote func(string) string) sqliteAudience {
	q := func(c string) string {
		if c == "" {
			return ""
		}
		return quote(sqlutil.Unquote(c))
	}
	a := sqliteAudience{
		table: quote(t.Table), key: q(t.Key), audience: q(t.Audience), named: q(t.Named), agents: q(t.Agents),
		effective: q(t.Effective), effectiveAgents: q(t.EffectiveAgents), owner: q(t.Owner),
		parent: q(t.Parent), parentKey: q(t.ParentKey), parentColumn: q(t.ParentColumn),
		tenantCol:          quote(ir.TenantIDColumn),
		tenantScoped:       t.TenantScoped,
		parentTenantScoped: t.ParentTenantScoped,
		values:             []string{ir.AudienceEveryone, ir.AudiencePrivate, ir.AudienceNamed},
	}
	if t.Parent != "" {
		a.values = append(a.values, ir.AudienceInherit)
	}
	return a
}

// own is the owner's alone, a JSON array of one id or none, of row.
func (a sqliteAudience) own(row string) string {
	return fmt.Sprintf("CASE WHEN %s.%s IS NULL THEN '[]' ELSE json_array(%s.%s) END", row, a.owner, row, a.owner)
}

// namedOf is the owner and audienceNamed's ids of row, in order.
func (a sqliteAudience) namedOf(row string) string {
	return fmt.Sprintf("(SELECT json_group_array(audience_member.value) FROM (SELECT %s.%s AS value WHERE %s.%s IS NOT NULL UNION ALL SELECT value FROM json_each(COALESCE(%s.%s, '[]')) WHERE value IS NOT NULL) AS audience_member)",
		row, a.owner, row, a.owner, row, a.named)
}

// parentColumnOf is a column of row's parent, NULL when it has none.
func (a sqliteAudience) parentColumnOf(row, column string) string {
	where := fmt.Sprintf("audience_parent.%s = %s.%s", a.parentKey, row, a.parentColumn)
	if a.tenantScoped && a.parentTenantScoped {
		where = fmt.Sprintf("audience_parent.%s = %s.%s AND %s", a.tenantCol, row, a.tenantCol, where)
	}
	return fmt.Sprintf("(SELECT audience_parent.%s FROM %s AS audience_parent WHERE %s)", column, a.parent, where)
}

// hasParent is whether row names a parent the parent table holds.
func (a sqliteAudience) hasParent(row string) string {
	where := fmt.Sprintf("audience_parent.%s = %s.%s", a.parentKey, row, a.parentColumn)
	if a.tenantScoped && a.parentTenantScoped {
		where = fmt.Sprintf("audience_parent.%s = %s.%s AND %s", a.tenantCol, row, a.tenantCol, where)
	}
	return fmt.Sprintf("%s.%s IS NOT NULL AND EXISTS (SELECT 1 FROM %s AS audience_parent WHERE %s)", row, a.parentColumn, a.parent, where)
}

// resolved is row's effective audience: NULL for everyone, else a JSON
// array of the ids it is visible to.
func (a sqliteAudience) resolved(row string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "CASE %s.%s WHEN 'everyone' THEN NULL WHEN 'private' THEN %s WHEN 'named' THEN %s", row, a.audience, a.own(row), a.namedOf(row))
	if a.parent != "" {
		fmt.Fprintf(&b, " ELSE CASE WHEN %s THEN %s ELSE %s END END", a.hasParent(row), a.parentColumnOf(row, a.effective), a.own(row))
	} else {
		fmt.Fprintf(&b, " ELSE %s END", a.own(row))
	}
	return b.String()
}

// agentRank is an agent access's openness, 0 the most open, as
// ir.AgentAccesses orders them; NULL for none of them.
func agentRank(x string) string {
	var b strings.Builder
	b.WriteString("CASE " + x)
	for i, v := range ir.AgentAccesses {
		fmt.Fprintf(&b, " WHEN %s THEN %d", sqlutil.QuoteLiteral(v), i)
	}
	b.WriteString(" END")
	return b.String()
}

// resolvedAgents is row's effective agent access: its own, or an inherited
// parent's when that is less open.
func (a sqliteAudience) resolvedAgents(row string) string {
	if a.parent == "" {
		return row + "." + a.agents
	}
	parent := a.parentColumnOf(row, a.effectiveAgents)
	return fmt.Sprintf("CASE WHEN %s.%s = 'inherit' AND %s AND %s > %s THEN %s ELSE %s.%s END",
		row, a.audience, a.hasParent(row), agentRank(parent), agentRank(row+"."+a.agents), parent, row, a.agents)
}

// invalid is whether NEW's audience or agent access is none of the values.
func (a sqliteAudience) invalidAudience() string {
	return fmt.Sprintf("NEW.%s IS NULL OR NEW.%s NOT IN (%s)", a.audience, a.audience, literals(a.values))
}

func (a sqliteAudience) invalidAgents() string {
	return fmt.Sprintf("NEW.%s IS NULL OR NEW.%s NOT IN (%s)", a.agents, a.agents, literals(ir.AgentAccesses))
}

// SQLiteTriggers renders the table's audience on SQLite: the insert's and
// the update's triggers, each of which refuses an unknown audience or agent
// access and sets the row's resolved columns. quote quotes an identifier as
// the SQLite dialect does.
func (t AudienceTrigger) SQLiteTriggers(quote func(string) string) []SQLiteTrigger {
	a := t.sqlite(quote)
	refusals := fmt.Sprintf("  SELECT RAISE(ABORT, %s) WHERE %s;\n  SELECT RAISE(ABORT, %s) WHERE %s;\n",
		sqlutil.QuoteLiteral(fmt.Sprintf("%s.%s is none of %s", t.Table, sqlutil.Unquote(t.Audience), strings.Join(a.values, ", "))), a.invalidAudience(),
		sqlutil.QuoteLiteral(fmt.Sprintf("%s.%s is none of %s", t.Table, sqlutil.Unquote(t.Agents), strings.Join(ir.AgentAccesses, ", "))), a.invalidAgents())
	set := fmt.Sprintf("  UPDATE %s SET %s = %s,\n    %s = %s\n    WHERE %s.%s = NEW.%s;\n",
		a.table, a.effective, a.resolved(a.table), a.effectiveAgents, a.resolvedAgents(a.table), a.table, a.key, a.key)
	comment := fmt.Sprintf("  -- The @audience of %s (D156, D182): the row's audience resolved into\n  -- %s and %s, whatever writes the row.\n", t.Origin, sqlutil.Unquote(t.Effective), sqlutil.Unquote(t.EffectiveAgents))
	insert := fmt.Sprintf("CREATE TRIGGER %s AFTER INSERT ON %s FOR EACH ROW\nBEGIN\n%s%s%sEND",
		quote(t.TriggerName+"_insert"), a.table, comment, refusals, set)
	update := fmt.Sprintf("CREATE TRIGGER %s AFTER UPDATE ON %s FOR EACH ROW\nWHEN %s\n  OR %s\n  OR NEW.%s IS NOT %s\n  OR NEW.%s IS NOT %s\nBEGIN\n%s%s%sEND",
		quote(t.TriggerName+"_update"), a.table, a.invalidAudience(), a.invalidAgents(), a.effective, a.resolved("NEW"), a.effectiveAgents, a.resolvedAgents("NEW"), comment, refusals, set)
	return []SQLiteTrigger{
		{Name: t.TriggerName + "_insert", Table: t.Table, Definition: insert, Refuses: true},
		{Name: t.TriggerName + "_update", Table: t.Table, Definition: update, Refuses: true},
	}
}

// SQLiteBackfillSQL resolves every row's audience once, when the trigger is
// created on a table that holds rows: an update that sets nothing, which
// the update's trigger resolves.
func (t AudienceTrigger) SQLiteBackfillSQL(quote func(string) string) string {
	a := t.sqlite(quote)
	return fmt.Sprintf("UPDATE %s SET %s = %s", a.table, a.audience, a.audience)
}

// SQLiteTrigger renders the cascade on SQLite: after an update that changes
// a row's resolved columns, each inheriting child row's resolved again from
// it. triggers are the schema's audience triggers, which hold each child
// table's columns. quote quotes an identifier as the SQLite dialect does.
func (c AudienceCascade) SQLiteTrigger(triggers []AudienceTrigger, quote func(string) string) (SQLiteTrigger, error) {
	byTable := map[string]AudienceTrigger{}
	for _, t := range triggers {
		byTable[t.Table] = t
	}
	parent, ok := byTable[c.Table]
	if !ok {
		return SQLiteTrigger{}, fmt.Errorf("sqlgen: the audience cascade of %s has no audience trigger of its table", c.Table)
	}
	p := parent.sqlite(quote)
	var self *sqliteAudience
	var others []sqliteAudience
	var queued []AudienceChild
	for _, child := range c.Children {
		if child.Queue != nil {
			queued = append(queued, child)
			continue
		}
		t, ok := byTable[child.Table]
		if !ok {
			return SQLiteTrigger{}, fmt.Errorf("sqlgen: the audience cascade of %s names %s, which has no audience trigger", c.Table, child.Table)
		}
		a := t.sqlite(quote)
		if child.Table == c.Table {
			self = &a
			continue
		}
		others = append(others, a)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE TRIGGER %s AFTER UPDATE ON %s FOR EACH ROW\nWHEN NEW.%s IS NOT OLD.%s OR NEW.%s IS NOT OLD.%s\nBEGIN\n",
		quote(c.TriggerName), p.table, p.effective, p.effective, p.effectiveAgents, p.effectiveAgents)
	fmt.Fprintf(&b, "  -- The children that inherit the audience of %s (D156, D182), resolved\n  -- again when its own resolved audience changes.\n", c.Origin)
	// below is the condition on a child table's foreign key column fk: a
	// child of the parent, or of an inheriting row below it; parents are the
	// keys of the parent and of each such row, as the column k.
	below := func(fk string) string { return fmt.Sprintf("%s = NEW.%s", fk, p.key) }
	parents := ""
	if self != nil {
		// Every inheriting row below the parent, with the least open agent
		// access on its way down; UNION stops at a cycle.
		tenantJoin := ""
		tenantChild := ""
		if p.tenantScoped {
			tenantJoin = fmt.Sprintf(" AND audience_root.%s = NEW.%s", p.tenantCol, p.tenantCol)
			tenantChild = fmt.Sprintf(" AND audience_child.%s = NEW.%s", p.tenantCol, p.tenantCol)
		}
		tree := fmt.Sprintf("WITH RECURSIVE audience_tree(k, g) AS (SELECT audience_child.%s, CASE WHEN %s > %s THEN audience_root.%s ELSE audience_child.%s END FROM %s AS audience_child JOIN %s AS audience_root ON audience_root.%s = NEW.%s%s WHERE audience_child.%s = NEW.%s%s AND audience_child.%s = 'inherit' UNION SELECT audience_child.%s, CASE WHEN %s > %s THEN audience_tree.g ELSE audience_child.%s END FROM %s AS audience_child JOIN audience_tree ON audience_child.%s = audience_tree.k WHERE audience_child.%s = 'inherit'%s)",
			p.key, agentRank("audience_root."+p.effectiveAgents), agentRank("audience_child."+p.agents), p.effectiveAgents, p.agents, p.table, p.table, p.key, p.key, tenantJoin, self.parentColumn, p.key, tenantChild, p.audience,
			p.key, agentRank("audience_tree.g"), agentRank("audience_child."+p.agents), p.agents, p.table, self.parentColumn, p.audience, tenantChild)
		fmt.Fprintf(&b, "  UPDATE %s SET %s = (SELECT audience_root.%s FROM %s AS audience_root WHERE audience_root.%s = NEW.%s),\n    %s = (%s SELECT g FROM audience_tree WHERE audience_tree.k = %s.%s ORDER BY %s DESC LIMIT 1)\n    WHERE %s.%s IN (%s SELECT k FROM audience_tree);\n",
			p.table, p.effective, p.effective, p.table, p.key, p.key,
			p.effectiveAgents, tree, p.table, p.key, agentRank("g"),
			p.table, p.key, tree)
		below = func(fk string) string {
			return fmt.Sprintf("(%s = NEW.%s OR %s IN (%s SELECT k FROM audience_tree))", fk, p.key, fk, tree)
		}
		parents = fmt.Sprintf("SELECT NEW.%s AS k UNION SELECT k FROM (%s SELECT k FROM audience_tree)", p.key, tree)
	}
	for _, a := range others {
		tenantWhere := ""
		if p.tenantScoped && a.tenantScoped {
			tenantWhere = fmt.Sprintf("%s.%s = NEW.%s AND ", a.table, a.tenantCol, p.tenantCol)
		}
		fmt.Fprintf(&b, "  UPDATE %s SET %s = %s,\n    %s = %s\n    WHERE %s%s.%s = 'inherit' AND %s;\n",
			a.table, a.effective, a.resolved(a.table), a.effectiveAgents, a.resolvedAgents(a.table), tenantWhere, a.table, a.audience, below(a.table+"."+a.parentColumn))
	}
	// A child table whose @audience names a queue (#734): the parent is
	// enqueued for it, and its rows wait for the queue's worker. Below a
	// table that inherits from itself, each inheriting row this cascade
	// resolved is a parent too, whose own cascade will not fire for it.
	for _, child := range queued {
		fmt.Fprintf(&b, "  -- %s's rows are resolved by its queue's worker, after the commit.\n", child.Origin)
		tenantExpr := ""
		if p.tenantScoped && child.Queue.TenantScoped {
			tenantExpr = "NEW." + p.tenantCol
		}
		if parents == "" {
			b.WriteString(child.Queue.sqliteEnqueue(quote, child.Origin, "NEW."+p.key, tenantExpr, nil))
			continue
		}
		b.WriteString(child.Queue.sqliteEnqueueEach(quote, child.Origin, "audience_parent.k", tenantExpr, "("+parents+") AS audience_parent"))
	}
	b.WriteString("END")
	return SQLiteTrigger{Name: c.TriggerName, Table: c.Table, Definition: b.String()}, nil
}
