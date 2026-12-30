package sqlgen

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// An @audience table's triggers (D156). The table holds, on each row, its
// audience (audience, audienceNamed, agentAccess) and the audience
// resolved (effectiveAudience, effectiveAgents), which the reads compare
// the caller with. The triggers keep the resolved columns, whatever writes
// the row, so a read stays one filter on the row:
//
//   - Audience, on every @audience table, before each insert and update,
//     refuses an audience or an agent access that is none of the known
//     values and sets the resolved columns: everyone is null, private the
//     owner alone, named the owner and audienceNamed, and inherit what the
//     parent row resolves to through the table's inheritFrom, or the owner
//     alone for a row with no parent, so a row a deleted parent leaves
//     behind is not shown to everyone. An inherited agent access is the
//     least open of the row's own and the parent's.
//     On a table whose @audience lists levels (#1324) each level has its
//     own resolved column, the principals who hold it or a later one:
//     everyone is null up to the level audienceEveryone gives, and beyond it
//     and on a named row the owner and the lists of the level and the later
//     ones; private is the owner alone at each, and inherit the parent's
//     column of the same level.
//     On a table with public or links (#1360) everyone is
//     ir.MembersPrincipal beside the owner and the lists, up to the level
//     audienceEveryone gives, so the principals a row names are there to
//     find though everyone may see it; a list or an owner that names that
//     principal is refused. With public: true a row may be public, which is
//     null for read, the one null left, and as everyone above it. With links
//     a row that inherits adds its own lists to its parent's at each level,
//     a null staying null, and one with no parent to the owner.
//   - AudienceCascade, on a table another inherits from, after each update
//     that changes the row's resolved columns, updates each child row that
//     inherits, so its own Audience trigger resolves it again from the
//     parent's new columns, and a grandchild's in turn.
//
// On Postgres each is a trigger function and the trigger that runs it. A
// cycle of parents is the database's to refuse, by the depth of the
// triggers' recursion. SQLite's forms (D182) are in audience_sqlite.go.

// audienceSuffix ends the name of an @audience table's function, after its
// table, and cascadeSuffix that of its cascade's; each trigger's is that
// name after trg_.
const (
	audienceSuffix = "_audience"
	cascadeSuffix  = "_audience_cascade"
)

// AudienceTrigger is the Audience trigger of one @audience table.
type AudienceTrigger struct {
	// Origin is the table's type.
	Origin string

	Table, QuotedTable string
	// Key is the table's key's quoted column, which the SQLite triggers
	// find the row they resolve by.
	Key string

	FunctionName string
	TriggerName  string

	// The quoted columns of the table's audience and of its owner.
	Audience, Named, Agents, Effective, EffectiveAgents, Owner string

	// Everyone is the level everyone holds, and Levels the levels after
	// read, in order, on a table whose @audience lists some (#1324). Read's
	// columns are Named and Effective.
	Everyone string
	Levels   []AudienceLevel

	// Public is whether a row may be public (#1360), so that a null means
	// anyone. Links is whether a row that inherits adds its own lists to its
	// parent's. With either, everyone is ir.MembersPrincipal (members).
	Public, Links bool

	// Parent is the table inheritFrom names, with its key's quoted column,
	// and ParentColumn the row's foreign key to it; empty for a table that
	// inherits from none.
	Parent, ParentKey, ParentColumn string

	// TenantScoped and ParentTenantScoped record whether the table and its
	// inheritFrom parent carry tenant_id (#923).
	TenantScoped       bool
	ParentTenantScoped bool
}

// AudienceLevel is one level after read of an @audience table (#1324): its
// name and the quoted columns of the principals a row names at it and of
// the resolved ones. The parent a row inherits from has the same levels,
// so its columns have the same names.
type AudienceLevel struct {
	Name, Named, Effective string
}

// AudienceCascade is the cascade trigger of a table others inherit from:
// each child table, with the child's foreign key to the row.
type AudienceCascade struct {
	Origin string

	Table, QuotedTable string
	// Key is the table's key's quoted column, and Effective and
	// EffectiveAgents its resolved columns'.
	Key, Effective, EffectiveAgents string
	// Levels are the resolved columns of the levels after read (#1324).
	Levels []string

	FunctionName string
	TriggerName  string

	TenantScoped bool

	// Published is set on the cascade a published service writes on a table
	// it borrows (#1325): its children are the service's own tables alone,
	// and the table's own cascade is its build's.
	Published bool

	Children []AudienceChild
}

// AudienceChild is a table that inherits from a cascade's table: its type
// and name, quoted name, its audience column and its foreign key to the
// parent. Queue is the queue its @audience names (#734), on which the
// cascade enqueues the parent instead of resolving the child's rows; nil
// resolves them in the writer's transaction.
type AudienceChild struct {
	Origin, Table                       string
	QuotedTable, Audience, ParentColumn string
	TenantScoped                        bool
	Queue                               *SearchQueue
}

// buildAudience builds the triggers of the schema's @audience tables from
// the tables as sqlgen built them, sorted by table.
func buildAudience(schema *ir.Schema, tableTypes []*ir.TypeDef, tables []Table) ([]AudienceTrigger, []AudienceCascade, error) {
	byType := map[string]*Table{}
	for i := range tables {
		// A type's own table: a join or a history table names its type
		// too, under another name.
		if td := typeNamed(tableTypes, tables[i].OriginalName); td != nil && tables[i].Name == sqlutil.TableName(td) {
			byType[tables[i].OriginalName] = &tables[i]
		}
	}
	var triggers []AudienceTrigger
	cascades := map[string]*AudienceCascade{}
	for _, td := range tableTypes {
		if td.Audience == nil {
			continue
		}
		table := byType[td.Name]
		if table == nil {
			return nil, nil, fmt.Errorf("sqlgen: @audience on %s: %s has no table", td.Name, td.Name)
		}
		column := func(field string) (string, error) {
			for i := range table.Columns {
				if table.Columns[i].Origin == td.Name+"."+field {
					return table.Columns[i].QuotedName, nil
				}
			}
			return "", fmt.Errorf("sqlgen: @audience on %s: table %s has no column of field %s", td.Name, table.Name, field)
		}
		t := AudienceTrigger{
			Origin:       td.Name,
			Table:        table.Name,
			QuotedTable:  table.QuotedName,
			Key:          table.PrimaryKey,
			FunctionName: table.Name + audienceSuffix,
			TriggerName:  "trg_" + table.Name + audienceSuffix,
			TenantScoped: table.TenantScoped,
			Public:       td.Audience.Public,
			Links:        td.Audience.Links != "",
		}
		var err error
		for _, c := range []struct {
			field string
			into  *string
		}{
			{ir.AudienceField, &t.Audience},
			{ir.AudienceNamedField, &t.Named},
			{ir.AgentAccessField, &t.Agents},
			{ir.EffectiveAudienceField, &t.Effective},
			{ir.EffectiveAgentsField, &t.EffectiveAgents},
			{ownerField(td), &t.Owner},
		} {
			if *c.into, err = column(c.field); err != nil {
				return nil, nil, err
			}
		}
		if levels := td.Audience.Levels; len(levels) > 0 {
			if t.Everyone, err = column(ir.AudienceEveryoneField); err != nil {
				return nil, nil, err
			}
			for _, name := range levels[1:] {
				level := AudienceLevel{Name: name}
				if level.Named, err = column(ir.NamedField(name)); err != nil {
					return nil, nil, err
				}
				if level.Effective, err = column(ir.EffectiveField(name)); err != nil {
					return nil, nil, err
				}
				t.Levels = append(t.Levels, level)
			}
		}
		if from := td.Audience.InheritFrom; from != "" {
			fd := fieldOf(td, from)
			if fd == nil || fd.Relation == nil {
				return nil, nil, fmt.Errorf("sqlgen: @audience on %s: inheritFrom %s is no relation", td.Name, from)
			}
			parentType := typeNamed(tableTypes, fd.Relation.Type)
			parent := byType[fd.Relation.Type]
			if parent == nil || parentType == nil || parentType.Audience == nil {
				return nil, nil, fmt.Errorf("sqlgen: @audience on %s: inheritFrom %s names %s, which is no @audience table", td.Name, from, fd.Relation.Type)
			}
			if t.ParentColumn, err = column(from); err != nil {
				return nil, nil, err
			}
			t.Parent, t.ParentKey = parent.QuotedName, parent.PrimaryKey
			t.ParentTenantScoped = parent.TenantScoped
			suffix, published := cascadeSuffix, parentType.Borrowed != "" && td.Borrowed == ""
			if published {
				suffix = publishedInfix + cascadeSuffix
			}
			name := parent.Name + suffix
			cascade := cascades[name]
			if cascade == nil {
				cascade = &AudienceCascade{
					Origin:       parentType.Name,
					Table:        parent.Name,
					QuotedTable:  parent.QuotedName,
					Key:          t.ParentKey,
					FunctionName: name,
					TriggerName:  "trg_" + name,
					TenantScoped: parent.TenantScoped,
					Published:    published,
				}
				if published {
					if err := publishedNameFits(parentType, parent.Name, cascade.TriggerName, "that passes its audience to "+td.Name); err != nil {
						return nil, nil, err
					}
				}
				cascades[name] = cascade
			}
			child := AudienceChild{Origin: td.Name, Table: t.Table, QuotedTable: t.QuotedTable, Audience: t.Audience, ParentColumn: t.ParentColumn, TenantScoped: t.TenantScoped}
			if name := td.Audience.Queue; name != "" {
				queue, err := messageQueueOf(schema, name, ir.AudienceResolveFields)
				if err != nil {
					return nil, nil, fmt.Errorf("sqlgen: @audience on %s: %w", td.Name, err)
				}
				child.Queue = &queue
			}
			cascade.Children = append(cascade.Children, child)
		}
		for _, name := range []string{t.TriggerName, "trg_" + table.Name + cascadeSuffix} {
			if len(name) > sqlutil.PostgresIdentifierLimit {
				return nil, nil, fmt.Errorf("sqlgen: @audience on %s: its trigger on table %s is %s, %d bytes, over PostgreSQL's %d-byte limit; give the table a shorter name (D156)",
					td.Name, table.Name, name, len(name), sqlutil.PostgresIdentifierLimit)
			}
		}
		triggers = append(triggers, t)
	}
	// A cascade's resolved columns are its table's, which is @audience.
	var out []AudienceCascade
	for _, cascade := range cascades {
		for _, t := range triggers {
			if t.Table == cascade.Table {
				cascade.Effective, cascade.EffectiveAgents = t.Effective, t.EffectiveAgents
				for _, level := range t.Levels {
					cascade.Levels = append(cascade.Levels, level.Effective)
				}
			}
		}
		out = append(out, *cascade)
	}
	slices.SortStableFunc(triggers, func(a, b AudienceTrigger) int { return strings.Compare(a.Table, b.Table) })
	slices.SortFunc(out, func(a, b AudienceCascade) int {
		return cmp.Or(strings.Compare(a.Table, b.Table), strings.Compare(a.TriggerName, b.TriggerName))
	})
	return triggers, out, nil
}

// publishedInfix sets apart, in the name of a function and its trigger, what
// a published service writes on a table it borrows (#1325) from what the
// table's own build writes there: page_published_audience_cascade beside
// page_audience_cascade.
const publishedInfix = "_published"

// publishedNameFits refuses a borrowed table whose name leaves no room for
// that of the trigger a published service writes on it.
func publishedNameFits(td *ir.TypeDef, table, trigger, what string) error {
	if len(trigger) <= sqlutil.PostgresIdentifierLimit {
		return nil
	}
	return fmt.Errorf("sqlgen: the trigger on %s, the table of %s's %s, %s is %s, %d bytes, over PostgreSQL's %d-byte limit; publish the type without it, or give %s's table a shorter name (#1325)",
		table, td.Borrowed, td.Name, what, trigger, len(trigger), sqlutil.PostgresIdentifierLimit, td.Name)
}

// ownerField is the field that holds an @audience table's owner: the one
// its owner names, a relation's by the relation's name, else createdBy.
func ownerField(td *ir.TypeDef) string {
	owner := td.Audience.Owner
	if owner == "" {
		return sqlutil.AuditCreatedBy
	}
	if fd := fieldOf(td, strings.TrimSuffix(owner, "Id")); fd != nil && fd.Relation != nil {
		return fd.Name
	}
	return owner
}

func fieldOf(td *ir.TypeDef, name string) *ir.FieldDef {
	for _, fd := range td.Fields {
		if fd != nil && fd.Name == name {
			return fd
		}
	}
	return nil
}

func typeNamed(types []*ir.TypeDef, name string) *ir.TypeDef {
	for _, td := range types {
		if td.Name == name {
			return td
		}
	}
	return nil
}

// Trigger is the Postgres trigger that executes the function before each
// insert and update of a row. It refuses an audience it does not know, so
// the planner places it as a refusing trigger is; a server of the
// previous version writes no audience and takes the column's default.
func (t AudienceTrigger) Trigger() Trigger {
	return Trigger{
		Name:        t.TriggerName,
		Timing:      "BEFORE INSERT OR UPDATE",
		Table:       t.Table,
		QuotedTable: t.QuotedTable,
		Function:    t.FunctionName,
	}
}

// BackfillSQL resolves every row's audience once, when the trigger is
// created on a table that holds rows: an update that sets nothing, which
// the trigger turns into the resolved columns.
func (t AudienceTrigger) BackfillSQL() string {
	return fmt.Sprintf("UPDATE %s SET %s = %s", t.QuotedTable, t.Audience, t.Audience)
}

// LevelsKey says what the resolved lists of a table with levels (#1324)
// hold: its levels, its owner and its parent, and whether its rows may be
// public and add to what they inherit (#1360), written as one predicate. A
// plan that changes it resolves every row again. Empty without levels.
func (t AudienceTrigger) LevelsKey() string {
	if len(t.Levels) == 0 {
		return ""
	}
	key := strings.Join(t.levelNames(), ",") + " of " + t.Owner + " in " + t.Parent + "." + t.ParentColumn
	if t.Public {
		key += " public"
	}
	if t.Links {
		key += " links"
	}
	return "audience_levels = " + sqlutil.QuoteLiteral(key)
}

// FunctionSQL renders the Postgres trigger function of the table's
// audience: it refuses an unknown audience or agent access with
// check_violation (23514) under the function's name, and sets the
// resolved columns.
func (t AudienceTrigger) FunctionSQL() string {
	var b strings.Builder
	using := fmt.Sprintf("USING ERRCODE = 'check_violation', CONSTRAINT = %s;", sqlutil.QuoteLiteral(t.FunctionName))
	audiences := t.values()
	b.WriteString("DECLARE\n  parent_audience UUID[];\n")
	for _, level := range t.Levels {
		fmt.Fprintf(&b, "  parent_%s UUID[];\n", level.Name)
	}
	b.WriteString("  parent_agents TEXT;\n  has_parent BOOLEAN := FALSE;\n  own UUID[];\n")
	fmt.Fprintf(&b, "BEGIN\n  -- The @audience of %s (D156): the row's audience resolved into\n  -- %s and %s, whatever writes the row.\n", t.Origin, t.Effective, t.EffectiveAgents)
	fmt.Fprintf(&b, "  IF NEW.%s IS NULL OR NEW.%s NOT IN (%s) THEN\n    RAISE EXCEPTION '%s.%s is none of %s: %%', NEW.%s\n      %s\n  END IF;\n",
		t.Audience, t.Audience, literals(audiences), raiseFormat(t.Table), raiseFormat(sqlutil.Unquote(t.Audience)), raiseFormat(strings.Join(audiences, ", ")), t.Audience, using)
	fmt.Fprintf(&b, "  IF NEW.%s IS NULL OR NEW.%s NOT IN (%s) THEN\n    RAISE EXCEPTION '%s.%s is none of %s: %%', NEW.%s\n      %s\n  END IF;\n",
		t.Agents, t.Agents, literals(ir.AgentAccesses), raiseFormat(t.Table), raiseFormat(sqlutil.Unquote(t.Agents)), raiseFormat(strings.Join(ir.AgentAccesses, ", ")), t.Agents, using)
	if len(t.Levels) > 0 {
		fmt.Fprintf(&b, "  IF NEW.%s IS NULL OR NEW.%s NOT IN (%s) THEN\n    RAISE EXCEPTION '%s.%s is none of %s: %%', NEW.%s\n      %s\n  END IF;\n",
			t.Everyone, t.Everyone, literals(t.levelNames()), raiseFormat(t.Table), raiseFormat(sqlutil.Unquote(t.Everyone)), raiseFormat(strings.Join(t.levelNames(), ", ")), t.Everyone, using)
	}
	fmt.Fprintf(&b, "  own := array_remove(ARRAY[NEW.%s]::UUID[], NULL);\n", t.Owner)
	if t.members() {
		fmt.Fprintf(&b, "  -- The principal that stands for every signed-in caller is in no list (#1360).\n  IF %s = ANY (%s) THEN\n    RAISE EXCEPTION '%s'\n      %s\n  END IF;\n",
			membersLiteral, t.namedFrom(0), raiseFormat(t.membersRefused()), using)
	}
	if t.Parent != "" {
		fmt.Fprintf(&b, "  IF NEW.%s = 'inherit' AND NEW.%s IS NOT NULL THEN\n", t.Audience, t.ParentColumn)
		parentWhere := fmt.Sprintf("p.%s = NEW.%s", t.ParentKey, t.ParentColumn)
		if t.TenantScoped && t.ParentTenantScoped {
			parentWhere = fmt.Sprintf("p.%s = NEW.%s AND %s", tenantIDQuoted, tenantIDQuoted, parentWhere)
		}
		var columns, into strings.Builder
		for _, level := range t.Levels {
			fmt.Fprintf(&columns, " p.%s,", level.Effective)
			fmt.Fprintf(&into, " parent_%s,", level.Name)
		}
		fmt.Fprintf(&b, "    SELECT p.%s,%s p.%s INTO parent_audience,%s parent_agents\n      FROM %s p WHERE %s;\n    has_parent := FOUND;\n  END IF;\n",
			t.Effective, columns.String(), t.EffectiveAgents, into.String(), t.Parent, parentWhere)
	}
	fmt.Fprintf(&b, "  NEW.%s := CASE NEW.%s\n", t.Effective, t.Audience)
	// Runtime mode reads this arm, and the one of links below, back out of
	// the database's trigger to know what a list with no value says of a
	// table whose service was deployed since the types that point at it were
	// published (#1325; rules-runtime's beside.rs): both are written so on
	// each dialect, and TestRuntimeReadsWhatAnAudienceResolves holds them.
	if t.Public {
		b.WriteString("    -- Null is anyone, signed in or not (#1360).\n    WHEN 'public' THEN NULL\n")
	}
	if t.members() {
		fmt.Fprintf(&b, "    WHEN 'everyone' THEN %s\n", t.membersFrom(0))
	} else {
		fmt.Fprintf(&b, "    WHEN 'everyone' THEN NULL\n")
	}
	fmt.Fprintf(&b, "    WHEN 'private' THEN own\n")
	fmt.Fprintf(&b, "    WHEN 'named' THEN %s\n", t.namedFrom(0))
	if t.Links {
		b.WriteString("    -- inherit: the parent's, or the owner's with no parent, and the row's\n    -- own lists beside them (#1360).\n")
		fmt.Fprintf(&b, "    ELSE CASE WHEN has_parent THEN %s ELSE %s END\n  END;\n", t.inheritedWith("parent_audience", 0), t.namedFrom(0))
	} else {
		b.WriteString("    -- inherit: the parent's, or the owner's alone with no parent.\n")
		b.WriteString("    ELSE CASE WHEN has_parent THEN parent_audience ELSE own END\n  END;\n")
	}
	for i, level := range t.Levels {
		// Everyone holds the levels up to the one audienceEveryone gives.
		fmt.Fprintf(&b, "  -- %s: whoever holds it, or a later level.\n  NEW.%s := CASE\n", level.Name, level.Effective)
		open, everyone := []string{ir.AudienceEveryone}, "NULL"
		if t.members() {
			everyone = t.membersFrom(i + 1)
		}
		if t.Public {
			open = append(open, ir.AudiencePublic)
		}
		listed, inherited := append(slices.Clone(open), ir.AudienceNamed), "parent_"+level.Name
		if t.Links {
			inherited = t.inheritedWith(inherited, i+1)
		}
		if t.Public {
			fmt.Fprintf(&b, "    WHEN NEW.%s IN (%s) AND NEW.%s IN (%s) THEN %s\n", t.Audience, literals(open), t.Everyone, literals(t.levelNames()[i+1:]), everyone)
		} else {
			fmt.Fprintf(&b, "    WHEN NEW.%s = 'everyone' AND NEW.%s IN (%s) THEN %s\n", t.Audience, t.Everyone, literals(t.levelNames()[i+1:]), everyone)
		}
		fmt.Fprintf(&b, "    WHEN NEW.%s IN (%s) THEN %s\n", t.Audience, literals(listed), t.namedFrom(i+1))
		fmt.Fprintf(&b, "    WHEN NEW.%s = 'inherit' AND has_parent THEN %s\n", t.Audience, inherited)
		if t.Links {
			fmt.Fprintf(&b, "    WHEN NEW.%s = 'inherit' THEN %s\n", t.Audience, t.namedFrom(i+1))
		}
		b.WriteString("    ELSE own\n  END;\n")
	}
	fmt.Fprintf(&b, "  NEW.%s := NEW.%s;\n", t.EffectiveAgents, t.Agents)
	b.WriteString("  -- An inherited agent access is the least open of the two.\n")
	fmt.Fprintf(&b, "  IF has_parent AND array_position(ARRAY[%s], parent_agents) > array_position(ARRAY[%s], NEW.%s) THEN\n    NEW.%s := parent_agents;\n  END IF;\n",
		literals(ir.AgentAccesses), literals(ir.AgentAccesses), t.Agents, t.EffectiveAgents)
	b.WriteString("  RETURN NEW;\nEND;\n")
	body := b.String()
	tag := dollarQuote(body)
	return fmt.Sprintf("CREATE OR REPLACE FUNCTION %s() RETURNS trigger AS %s\n%s%s LANGUAGE plpgsql", sqlutil.QuoteIdentifier(t.FunctionName), tag, body, tag)
}

// members is whether everyone is ir.MembersPrincipal on the table, as
// ir.AudienceDef.Members says (#1360).
func (t AudienceTrigger) members() bool { return t.Public || t.Links }

// membersLiteral is ir.MembersPrincipal as Postgres writes it.
const membersLiteral = "'" + ir.MembersPrincipal + "'::UUID"

// values are the audiences a row of the table may have.
func (t AudienceTrigger) values() []string {
	audiences := []string{ir.AudienceEveryone, ir.AudiencePrivate, ir.AudienceNamed}
	if t.Parent != "" {
		audiences = append(audiences, ir.AudienceInherit)
	}
	if t.Public {
		audiences = append(audiences, ir.AudiencePublic)
	}
	return audiences
}

// membersRefused is what the trigger says of a row whose lists or owner
// name ir.MembersPrincipal.
func (t AudienceTrigger) membersRefused() string {
	return fmt.Sprintf("%s names %s in a list or as its owner, which stands for every signed-in caller; set %s to everyone",
		t.Table, ir.MembersPrincipal, sqlutil.Unquote(t.Audience))
}

// membersFrom is every signed-in caller, the owner and the principals NEW
// names at the i-th level or a later one (#1360).
func (t AudienceTrigger) membersFrom(i int) string {
	return "ARRAY[" + membersLiteral + "] || " + t.namedFrom(i)
}

// inheritedWith is a parent's resolved column, the variable parent, and
// the principals NEW names at the i-th level or a later one (#1360): null
// for a parent's null, since everyone holds it already. Each is there once,
// in order, so rows that inherit from one another settle.
func (t AudienceTrigger) inheritedWith(parent string, i int) string {
	return fmt.Sprintf("CASE WHEN %s IS NOT NULL THEN ARRAY(SELECT DISTINCT member FROM unnest(%s%s) AS member ORDER BY member) END",
		parent, parent, t.listsFrom(i))
}

// levelNames are the table's levels, in order, read first.
func (t AudienceTrigger) levelNames() []string {
	names := []string{ir.LevelRead}
	for _, level := range t.Levels {
		names = append(names, level.Name)
	}
	return names
}

// namedLists are the columns of the principals a row names at each level,
// in order, read's first.
func (t AudienceTrigger) namedLists() []string {
	lists := []string{t.Named}
	for _, level := range t.Levels {
		lists = append(lists, level.Named)
	}
	return lists
}

// namedFrom is the owner and the principals NEW names at the i-th level
// or a later one, a level's holders on a named row.
func (t AudienceTrigger) namedFrom(i int) string {
	return "own" + t.listsFrom(i)
}

// listsFrom appends the principals NEW names at the i-th level or a later
// one to an array.
func (t AudienceTrigger) listsFrom(i int) string {
	var b strings.Builder
	for _, list := range t.namedLists()[i:] {
		fmt.Fprintf(&b, " || array_remove(COALESCE(NEW.%s, '{}'::UUID[]), NULL)", list)
	}
	return b.String()
}

// Trigger is the Postgres trigger that executes the cascade after each
// update of a parent row.
func (c AudienceCascade) Trigger() Trigger {
	return Trigger{
		Name:        c.TriggerName,
		Timing:      "AFTER UPDATE",
		Table:       c.Table,
		QuotedTable: c.QuotedTable,
		Function:    c.FunctionName,
	}
}

// BackfillSQL resolves every child row that inherits, once, when the
// cascade is created or replaced: a child resolved before its parent was
// read the parent's columns as they stood then. One statement, a DO block
// for several children.
func (c AudienceCascade) BackfillSQL() string {
	updates := make([]string, len(c.Children))
	for i, child := range c.Children {
		updates[i] = fmt.Sprintf("UPDATE %s SET %s = %s WHERE %s = 'inherit'", child.QuotedTable, child.Audience, child.Audience, child.Audience)
	}
	if len(updates) == 1 {
		return updates[0]
	}
	body := "BEGIN\n  " + strings.Join(updates, ";\n  ") + ";\nEND"
	tag := dollarQuote(body)
	return "DO " + tag + "\n" + body + "\n" + tag
}

// FunctionSQL renders the cascade: when an update changes the row's
// resolved columns, each child row that inherits is updated with no
// change, so its own trigger resolves it again; or, for a child table
// whose @audience names a queue, the parent is enqueued on it, whose
// worker resolves them after the commit (#734).
func (c AudienceCascade) FunctionSQL() string {
	var b strings.Builder
	fmt.Fprintf(&b, "BEGIN\n  -- The children that inherit the audience of %s (D156), resolved\n  -- again when its own resolved audience changes.\n", c.Origin)
	b.WriteString("  IF ")
	for _, column := range slices.Concat([]string{c.Effective}, c.Levels) {
		fmt.Fprintf(&b, "NEW.%s IS DISTINCT FROM OLD.%s OR ", column, column)
	}
	fmt.Fprintf(&b, "NEW.%s IS DISTINCT FROM OLD.%s THEN\n", c.EffectiveAgents, c.EffectiveAgents)
	for _, child := range c.Children {
		if child.Queue != nil {
			fmt.Fprintf(&b, "    -- %s's rows are resolved by its queue's worker, after the commit.\n", child.Origin)
			tenantExpr := ""
			if c.TenantScoped && child.Queue.TenantScoped {
				tenantExpr = "NEW." + tenantIDQuoted
			}
			b.WriteString(child.Queue.enqueue(child.Origin, "NEW."+c.Key, tenantExpr, "    "))
			continue
		}
		where := fmt.Sprintf("%s = NEW.%s AND %s = 'inherit'", child.ParentColumn, c.Key, child.Audience)
		if c.TenantScoped && child.TenantScoped {
			where = fmt.Sprintf("%s = NEW.%s AND %s", tenantIDQuoted, tenantIDQuoted, where)
		}
		fmt.Fprintf(&b, "    UPDATE %s SET %s = %s WHERE %s;\n",
			child.QuotedTable, child.Audience, child.Audience, where)
	}
	b.WriteString("  END IF;\n  RETURN NULL;\nEND;\n")
	body := b.String()
	tag := dollarQuote(body)
	return fmt.Sprintf("CREATE OR REPLACE FUNCTION %s() RETURNS trigger AS %s\n%s%s LANGUAGE plpgsql", sqlutil.QuoteIdentifier(c.FunctionName), tag, body, tag)
}

// literals is values as a list of SQL string literals.
func literals(values []string) string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = sqlutil.QuoteLiteral(v)
	}
	return strings.Join(out, ", ")
}
