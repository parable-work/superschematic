package sqlutil

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// The merge of two rows of a Mergeable table (D147): mergeInto folds the
// row `from` into the row `into`. Its statements are written here, once,
// from the relations and the unique keys the build knows, and both ORMs run
// them as they are, in one transaction, on Postgres. They are no rule of
// the behaviors' core: a merge moves foreign keys, which the build
// enumerates and the core does not see.
//
// Every statement takes the key of `from` as $1 and the key of `into` as
// $2, and one whose Actor names an audit field the acting user as $3, null
// for none.

// MergePlan is what mergeInto of a Mergeable table runs.
type MergePlan struct {
	// Type is the table type whose rows merge.
	Type string

	// Lock reads the two rows, each locked for the transaction, live rows
	// alone on a soft-deletable table, in key order: a row per one it
	// finds, true for `from` and false for `into`. The merge refuses a row
	// it does not return.
	Lock string

	// Parts read what the merge would part, before it writes: one per link
	// that holds pairs of fields equal on both rows (within) and of which the
	// merge would move one row or one field alone.
	Parts []MergePart

	// Defer and Settle run around the steps of a merge that moves both
	// fields of a pair, or a row and the field it shares, one statement after
	// another: the database holds the links' constraints once the last step
	// is done. SQLite holds them at the transaction's commit, and has no
	// Settle. Both are empty for any other merge.
	Defer, Settle string

	// Steps are the foreign keys of the schema that reference the table,
	// by source and then field: one per to-one relation of a table and per
	// plain ID that a foreign key holds (ForeignKey); one
	// per @hasMany of the table whose target declares no relation back,
	// whose column the build adds to the target; and one per @manyToMany
	// that names the table or that the table declares, whose rows are a
	// join table's. A behavior's sub-table is left out: its rows are the
	// behavior's state of `from`, and go with it, but for an Aliased use's
	// (D147): its aliases move to `into`, `from`'s name among them, and its
	// rows of the names table name `into` as their holder, so no name of
	// either row is freed or taken by the merge.
	Steps []MergeStep

	// RequiresUser reports that the merge stamps a row deleted, the row
	// merged away on a soft-deletable table or a refused row of one, which
	// needs an acting user as the repository's own soft delete does: the
	// merge refuses to start without one.
	RequiresUser bool

	// HistoryActor reports that a step deletes rows of a @versioned table
	// whose tombstone records its actor, which the repository sets for the
	// merge's transaction before the steps run and clears after.
	HistoryActor bool
}

// MergePart reads whether a merge would part a pair of fields that a link
// holds equal on both rows (within): the merge refuses, before it writes, when
// Parted finds a row.
type MergePart struct {
	// Source and Field are the link: the type of the table that holds it and
	// its field.
	Source, Field string
	// Parted finds a row whose pair the merge would part, taking the key of
	// `from` as $1 and the key of `into` as $2, both of which it names.
	Parted string
	// Why says what the merge would part, a clause of its own.
	Why string
}

// MergeStep is one relation that references the merged table.
type MergeStep struct {
	// Source is what the counts name the step's rows by, and Field what
	// holds the reference: the referencing table's type and its relation;
	// for a @hasMany's back-reference the target's type and the column
	// the build adds; and for a join table the declaring type with its
	// @manyToMany field, dotted (Board.labels), and the join table's
	// column.
	Source string
	Field  string

	// SelfReference reads whether the row `into` sits under `from` through
	// this relation, on a relation of the table to itself: whether `from`
	// is the row `into` references, or the row that one references, and so
	// on up. Repointing it would make `into` reference itself, or close a
	// cycle through the rows between, so the merge refuses. The walk
	// visits each row once, so a cycle the rows already hold ends it.
	// Empty for a relation of another table.
	SelfReference string

	// Collisions each delete the rows that reference `from` and that one
	// unique key of the source would refuse once they referenced `into`: a
	// row that references `into` already holds the key's other values. One
	// per unique key that holds the relation's column. A unique index that
	// holds deleted rows too (IndexDef.IncludeDeleted) has two before it: one
	// for the rows that a live row of `into` refuses, and one that removes the
	// deleted rows of `into` that a live row of `from` meets, so that no live
	// row goes for a deleted one. mergeStep says in which order they go.
	Collisions []MergeStatement

	// Before are statements the step runs before its collisions and its
	// repoint, which the counts leave out: an Aliased use's insert of
	// `from`'s name as an alias of `into` (D147), which reads `from`'s rows
	// of the names table and its aliases before the steps move them.
	Before []MergeStatement

	// Documents is the behavior operation the step runs, after Before, for
	// each row whose Collaborative documents name `from` (#1348); nil for
	// every other step.
	Documents *MergeDocuments

	// Repoint moves every row that references `from` to `into`, deleted
	// rows among them, stamping updatedAt and updatedBy where the source
	// keeps them. A row a collision stamped deleted is repointed by that
	// statement, so no row is counted by both.
	Repoint MergeStatement

	// Reach is the rows the step writes as per-record access holds them
	// (D156): a merge for a caller held to it refuses, before it writes,
	// when one of them is a row the caller may not write. Nil for a step
	// whose rows are the merged rows' own: an Aliased use's aliases and
	// names (D147), and the pairs of a @manyToMany the merged table
	// declares, which are `from`'s, which the caller may write. Nil too for
	// a table's documents, whose rows its references' step reads (#1348).
	Reach *MergeReach
}

// MergeReach is the rows of a merge's step as per-record access holds them
// (D156): the rows of Type that the step's statements repoint or delete, a
// row that references `from`, deleted rows among them; and for a join
// table's step, the rows of the declaring type whose pairs name `from`,
// since a pair is its declaring row's.
type MergeReach struct {
	// Type is the table type whose access holds the rows.
	Type string

	// Rows reads them: SELECT 1 FROM Type's table, unaliased, WHERE a
	// condition that takes the key of `from` as $1, to which an ORM adds
	// AND and the condition that keeps a write of Type's rows to its
	// caller, numbering that condition's values from $2.
	Rows string

	// Into reports that Rows takes the key of `into` too, as $2, so the
	// condition's values are numbered from $3: the step removes deleted rows
	// that reference `into` (MergeStep.Collisions).
	Into bool
}

// MergeStatement is one statement of a merge.
type MergeStatement struct {
	SQL string
	// Actor is the audit field of the statement's table whose column
	// takes the acting user as $3, updatedBy or deletedBy; "" for a
	// statement that takes none.
	Actor string
}

// MergePlanOf writes the merge of the Mergeable table of type name among
// tables, the tables of schema (TablesOf).
func MergePlanOf(schema *ir.Schema, tables []TableModel, name string) (*MergePlan, error) {
	return mergePlanOf(schema, tables, name, false)
}

// mergePlanOf writes the merge, its statements Postgres's, but for the row
// an expression's collision reads, which on SQLite is a SELECT of named
// values, since SQLite names no VALUES list's columns.
func mergePlanOf(schema *ir.Schema, tables []TableModel, name string, sqlite bool) (*MergePlan, error) {
	var target *TableModel
	for i := range tables {
		if tables[i].Type == name {
			target = &tables[i]
		}
	}
	if target == nil {
		return nil, fmt.Errorf("sqlutil: the Mergeable type %s is no table of %s", name, schema.Name)
	}
	key := QuoteIdentifier(target.Key)
	plan := &MergePlan{Type: name}
	plan.Lock = "SELECT (" + key + " = $1) FROM " + target.Quoted + " WHERE " + key + " IN ($1, $2)"
	if target.SoftDelete {
		plan.Lock += " AND " + target.AuditQuoted(AuditDeletedAt) + " IS NULL"
	}
	plan.Lock += " ORDER BY " + key + " FOR UPDATE"
	plan.RequiresUser = target.SoftDelete

	for i := range tables {
		source := &tables[i]
		td := schema.Types[source.Type]
		if td == nil || td.BehaviorTable != nil || td.RowTable != nil || td.SearchIndex {
			continue
		}
		for c := range source.Columns {
			column := &source.Columns[c]
			if column.Link == nil || column.Link.Type != name {
				continue
			}
			if td.GraphMember != nil || td.VersionGraph != nil {
				// A commit holds the rows of a graph's tables as they
				// were: one made before the merge would bring back a
				// reference to the row merged away.
				return nil, fmt.Errorf("sqlutil: %s.%s references %s, which implements Mergeable, and %s is a version graph's table, whose rows a commit versions: a merge writes rows in place, so a commit made before it would still reference the row merged away; keep the reference in a table outside the graph, or leave Mergeable off %s (D147)", source.Type, column.Field, name, source.Type, name)
			}
			step, err := mergeStep(td, source, target, column, sqlite)
			if err != nil {
				return nil, err
			}
			for _, collision := range step.Collisions {
				// A delete of a @versioned table's row writes a tombstone
				// that records the actor the transaction names.
				if source.HistoryActor != "" && strings.Contains(collision.SQL, " DELETE FROM ") {
					plan.HistoryActor = true
				}
				// A stamp of a soft-deletable table's row needs a user, as
				// that table's own delete does.
				if strings.Contains(collision.SQL, " UPDATE ") {
					plan.RequiresUser = true
				}
			}
			plan.Steps = append(plan.Steps, step)
		}
	}
	if err := plan.addParts(tables, target, sqlite); err != nil {
		return nil, err
	}
	plan.Steps = append(plan.Steps, mergeHiddenSteps(schema, tables, target)...)
	aliased, err := mergeAliasedSteps(schema, tables, target)
	if err != nil {
		return nil, err
	}
	plan.Steps = append(plan.Steps, aliased...)
	rowRefs, err := mergeRowReferencesSteps(schema, tables, target, sqlite)
	if err != nil {
		return nil, err
	}
	plan.Steps = append(plan.Steps, rowRefs...)
	sort.SliceStable(plan.Steps, func(a, b int) bool {
		if plan.Steps[a].Source != plan.Steps[b].Source {
			return plan.Steps[a].Source < plan.Steps[b].Source
		}
		return plan.Steps[a].Field < plan.Steps[b].Field
	})
	return plan, nil
}

// mergedValue is what a column linked to the merged table holds of the row
// whose key is param: the key itself, or the value of the field a ForeignKey
// refers to, read from the row.
func mergedValue(target *TableModel, link *Link, param string) string {
	if link.Field == "" {
		return param
	}
	return "(SELECT " + target.Referred(link).Qualified + " FROM " + target.Quoted + " WHERE " + Qualify(target.Name, target.Key) + " = " + param + ")"
}

// Referred is the column of the table that a link to it holds the value of.
func (t *TableModel) Referred(link *Link) *ColumnModel {
	if link.Field != "" {
		if column := t.columnOfField(link.Field); column != nil {
			return column
		}
	}
	return t.KeyColumn()
}

// mergeStep writes the step of the column of source, whose type is td, that
// references the merged table target.
func mergeStep(td *ir.TypeDef, source, target *TableModel, column *ColumnModel, sqlite bool) (MergeStep, error) {
	t := source.Quoted
	pk := Qualify(source.Name, source.Key)
	ref := column.Qualified
	name := target.Type
	from, stays := mergedValue(target, column.Link, "$1"), mergedValue(target, column.Link, "$2")
	step := MergeStep{Source: source.Type, Field: column.Field}
	if source.Type == name {
		// UNION, not UNION ALL: a row the walk reached once is not walked
		// again, on Postgres and on SQLite alike.
		step.SelfReference = "WITH RECURSIVE merge_above(id) AS (SELECT " + ref + " FROM " + t + " WHERE " + pk + " = $2" +
			" UNION SELECT " + ref + " FROM " + t + " JOIN merge_above ON " + target.Referred(column.Link).Qualified + " = merge_above.id)" +
			" SELECT 1 FROM merge_above WHERE merge_above.id = " + from + " LIMIT 1"
	}

	// The keys that hold the relation's column: the primary key, a @unique
	// field and each unique @index, as uniqueKeys lists them.
	seen := map[string]bool{}
	reached := ref + " = " + from
	into := false
	// The collisions go in four turns, each over every key, so the rows that
	// stay are the same whichever key the schema names first. The rows of `from`
	// that a live row of `into` refuses go for good. Then go the deleted rows of
	// `into` that meet a live row of `from`, which stays, and then the rows of
	// `from` that a deleted one still meets. A row that is stamped deleted is
	// moved too, so it comes last: a key that holds deleted rows would refuse it
	// beside a row that has not gone yet.
	var refused, graves, rest, stamps []MergeStatement
	add := func(fields []string, idx *ir.IndexDef) error {
		keyName := strings.Join(fields, ",")
		// Two unique indexes over the same fields, apart in their where,
		// their expressions or whether they hold deleted rows, each hold rows
		// of their own.
		seenAs := keyName
		if idx != nil {
			seenAs = fmt.Sprintf("%s|%s|%s|%t|%t", keyName, idx.Where, strings.Join(source.indexElements(idx), ","), idx.NullsNotDistinct, idx.IncludeDeleted)
		}
		if seen[seenAs] {
			return nil
		}
		seen[seenAs] = true
		columns := map[string]*ColumnModel{}
		holds := false
		deletedAt := false
		for _, field := range fields {
			keyColumn := source.columnOfKey(field)
			if keyColumn == nil {
				return fmt.Errorf("sqlutil: unique key %q names no column of table %s", keyName, source.Name)
			}
			columns[field] = keyColumn
			holds = holds || keyColumn.Name == column.Name
			deletedAt = deletedAt || keyColumn.Audit == AuditDeletedAt
		}
		if !holds {
			return nil
		}
		predicate := ""
		live := false
		if idx != nil {
			liveCondition := ""
			if source.SoftDelete && !deletedAt && !idx.IncludeDeleted {
				liveCondition = source.AuditQuoted(AuditDeletedAt) + " IS NULL"
				live = true
			}
			predicate = IndexPredicate(idx.Where, liveCondition)
		}
		where := func(param string) string {
			out := " WHERE " + ref + " = " + param
			if predicate != "" {
				out += " AND (" + predicate + ")"
			}
			return out
		}
		equal := " = "
		if idx != nil && idx.NullsNotDistinct {
			equal = " IS NOT DISTINCT FROM "
		}
		keys := ir.IndexKeys(fields...)
		if idx != nil {
			keys = idx.Keys
		}
		var moved, held, match []string
		for _, key := range keys {
			movedValue, heldValue := "", ""
			switch {
			case key.Expression != "":
				movedValue, heldValue = "("+key.Expression+")", "("+key.Expression+")"
				if slices.ContainsFunc(key.Fields, func(field string) bool { return columns[field].Name == column.Name }) {
					movedValue = "(SELECT (" + key.Expression + ") FROM " + repointedRow(source, column, stays, key, columns, sqlite) + ")"
				}
			case columns[key.Field].Name == column.Name:
				continue
			default:
				movedValue, heldValue = columns[key.Field].Qualified, columns[key.Field].Qualified
			}
			alias := fmt.Sprintf("k%d", len(match)+1)
			moved = append(moved, movedValue+" AS "+alias)
			held = append(held, heldValue+" AS "+alias)
			match = append(match, "moved."+alias+equal+"held."+alias)
		}
		on := ""
		if len(match) > 0 {
			on = " WHERE " + strings.Join(match, " AND ")
		}
		if idx != nil && idx.IncludeDeleted && source.SoftDelete {
			// The deleted rows of `into` that a live row of `from` meets.
			deletedAtColumn := source.AuditQuoted(AuditDeletedAt)
			pair := "WITH moved AS (SELECT " + strings.Join(append([]string{pk + " AS merge_key"}, moved...), ", ") + " FROM " + t + where(from) + " AND " + deletedAtColumn + " IS NULL), " +
				"held AS (SELECT " + strings.Join(append([]string{pk + " AS merge_key"}, held...), ", ") + " FROM " + t + where(stays) + " AND " + deletedAtColumn + " IS NOT NULL)"
			rows := "SELECT held.merge_key FROM held WHERE EXISTS (SELECT 1 FROM moved" + on + ")"
			graves = append(graves, MergeStatement{SQL: pair + " DELETE FROM " + t + " WHERE " + pk + " IN (" + rows + ")"})
			reached += " OR " + pk + " IN (" + pair + " " + rows + ")"
			into = true
		}
		heldList := "1 AS k0"
		if len(held) > 0 {
			heldList = strings.Join(held, ", ")
		}
		// collide is the rows of `from` that meet one of `into`, of those that
		// among leaves.
		rows := " WHERE " + pk + " IN (SELECT moved.merge_key FROM moved WHERE EXISTS (SELECT 1 FROM held" + on + "))"
		collide := func(among string) string {
			return "WITH moved AS (SELECT " + strings.Join(append([]string{pk + " AS merge_key"}, moved...), ", ") + " FROM " + t + where(from) + "), " +
				"held AS (SELECT " + heldList + " FROM " + t + where(stays) + among + ")"
		}
		statement := MergeStatement{}
		if live {
			// The key holds live rows alone, so the stamp lifts the
			// collision, as the source's own delete would.
			deletedAtColumn, deletedByColumn := source.AuditQuoted(AuditDeletedAt), ""
			sets := deletedAtColumn + " = now()"
			written := []string{deletedAtColumn}
			if source.DeletedBy {
				deletedByColumn = source.AuditQuoted(AuditDeletedBy)
				sets += ", " + deletedByColumn + " = $3"
				written = append(written, deletedByColumn)
				statement.Actor = AuditDeletedBy
			}
			// The stamped row is repointed here too: it is no live row, so
			// the index no longer holds it, and Repoint, which no longer
			// finds it, counts only the rows that stay.
			sets += ", " + column.Quoted + " = " + stays
			written = append(written, column.Quoted)
			statement.SQL = collide("") + " UPDATE " + t + " SET " + sets + source.fenced(written...) + rows
			stamps = append(stamps, statement)
			return nil
		}
		statement.SQL = collide("") + " DELETE FROM " + t + rows
		if idx == nil || !idx.IncludeDeleted || !source.SoftDelete {
			refused = append(refused, statement)
			return nil
		}
		rest = append(rest, statement)
		refused = append(refused, MergeStatement{SQL: collide(" AND "+source.AuditQuoted(AuditDeletedAt)+" IS NULL") + " DELETE FROM " + t + rows})
		return nil
	}
	if err := add([]string{source.KeyField}, nil); err != nil {
		return MergeStep{}, err
	}
	for _, f := range td.Fields {
		if f.Unique && !f.Key {
			if err := add([]string{f.Name}, nil); err != nil {
				return MergeStep{}, err
			}
		}
	}
	for i := range td.Indexes {
		idx := &td.Indexes[i]
		if !idx.Unique {
			continue
		}
		if len(idx.Keys) == 0 {
			// Verification refuses it. A merge could not tell whether it
			// holds the relation's column.
			return MergeStep{}, fmt.Errorf("sqlutil: %s has a unique @index with no keys, and %s.%s references %s, which implements Mergeable (D147)", source.Type, source.Type, column.Field, name)
		}
		if err := add(idx.Reads(), idx); err != nil {
			return MergeStep{}, err
		}
	}
	step.Collisions = slices.Concat(refused, graves, rest, stamps)
	step.Repoint = repointOf(source, column.Quoted, ref, from, stays)
	if into {
		reached = "(" + reached + ")"
	}
	step.Reach = &MergeReach{Type: source.Type, Rows: "SELECT 1 FROM " + t + " WHERE " + reached, Into: into}
	return step, nil
}

// repointedRow is a row of the columns that an expression of an index reads,
// under the table's name and theirs, with the values of the row a merge
// moves and, for the relation's column, `into`: the expression over it is the
// key the row would hold once repointed.
func repointedRow(source *TableModel, relation *ColumnModel, stays string, key ir.IndexKey, columns map[string]*ColumnModel, sqlite bool) string {
	values := make([]string, len(key.Fields))
	names := make([]string, len(key.Fields))
	for i, field := range key.Fields {
		keyColumn := columns[field]
		names[i] = keyColumn.Quoted
		values[i] = keyColumn.Qualified
		if keyColumn.Name == relation.Name {
			values[i] = stays
			if relation.Link.Field == "" {
				values[i] = "CAST(" + stays + " AS " + keyColumn.SQLType() + ")"
			}
		}
	}
	if !sqlite {
		return "(VALUES (" + strings.Join(values, ", ") + ")) AS " + source.Quoted + " (" + strings.Join(names, ", ") + ")"
	}
	for i := range values {
		values[i] += " AS " + names[i]
	}
	return "(SELECT " + strings.Join(values, ", ") + ") AS " + source.Quoted
}

// repointOf writes the statement that moves every row of source whose
// column holds from, what `from` is named by, to stays, what `into` is,
// stamping updatedAt and updatedBy where source keeps them and advancing
// each fence the write covers.
func repointOf(source *TableModel, quoted, qualified, from, stays string) MergeStatement {
	stamps, actor := source.stampedUpdate([]string{quoted})
	return MergeStatement{SQL: "UPDATE " + source.Quoted + " SET " + quoted + " = " + stays + stamps + " WHERE " + qualified + " = " + from, Actor: actor}
}

// stampedUpdate is what a merge's update of t that sets the columns written,
// each quoted, sets beside them: updatedAt, updatedBy and each fence the
// write covers, each after ", ". actor is the audit field that takes $3, or
// "".
func (t *TableModel) stampedUpdate(written []string) (stamps, actor string) {
	written = slices.Clone(written)
	if updatedAt := t.AuditQuoted(AuditUpdatedAt); t.AuditColumn(AuditUpdatedAt) != nil {
		stamps += ", " + updatedAt + " = now()"
		written = append(written, updatedAt)
	}
	if updatedBy := t.AuditQuoted(AuditUpdatedBy); t.AuditColumn(AuditUpdatedBy) != nil {
		// With no acting user, the row keeps who updated it last, as an
		// update of the repository's does.
		stamps += ", " + updatedBy + " = COALESCE($3, " + updatedBy + ")"
		written = append(written, updatedBy)
		actor = AuditUpdatedBy
	}
	return stamps + t.fenced(written...), actor
}

// SQLiteMergePlanOf writes the merge of the Mergeable table of type name in
// SQLite's dialect (D147's merges on SQLite): MergePlanOf's statements,
// each placeholder ?N where Postgres writes $N; the lock a read that takes
// none, since SQLite's one writer holds the database from a write
// transaction's first statement; the clock strftime's, as the queues' times
// hold it; a value compared with nulls alike by IS; and a key read into an
// expression's row as it is bound, since SQLite's columns are typed by
// affinity and a cast to Postgres's type would change it. A merge whose
// steps delete a @versioned table's rows, whose tombstones record their
// actor on Postgres alone, is refused.
func SQLiteMergePlanOf(schema *ir.Schema, tables []TableModel, name string) (*MergePlan, error) {
	plan, err := mergePlanOf(schema, tables, name, true)
	if err != nil {
		return nil, err
	}
	if plan.HistoryActor {
		return nil, fmt.Errorf("sqlutil: a merge of %s deletes rows of a @versioned table, whose tombstones record their actor on Postgres alone; it has no merge on SQLite (D147)", name)
	}
	out := *plan
	out.Lock = sqliteMergeSQL(strings.TrimSuffix(plan.Lock, " FOR UPDATE"))
	out.Parts = slices.Clone(plan.Parts)
	for i := range out.Parts {
		out.Parts[i].Parted = sqliteMergeSQL(out.Parts[i].Parted)
	}
	out.Steps = make([]MergeStep, len(plan.Steps))
	for i, step := range plan.Steps {
		s := step
		s.SelfReference = sqliteMergeSQL(step.SelfReference)
		s.Before = sqliteMergeStatements(step.Before)
		if step.Documents != nil {
			documents := *step.Documents
			documents.Rows = sqliteMergeSQL(documents.Rows)
			s.Documents = &documents
		}
		s.Collisions = sqliteMergeStatements(step.Collisions)
		s.Repoint.SQL = sqliteMergeSQL(step.Repoint.SQL)
		if step.Reach != nil {
			s.Reach = &MergeReach{Type: step.Reach.Type, Rows: sqliteMergeSQL(step.Reach.Rows), Into: step.Reach.Into}
		}
		out.Steps[i] = s
	}
	return &out, nil
}

// sqliteMergeStatements are statements in SQLite's dialect.
func sqliteMergeStatements(in []MergeStatement) []MergeStatement {
	if in == nil {
		return nil
	}
	out := make([]MergeStatement, len(in))
	for i, statement := range in {
		out[i] = MergeStatement{SQL: sqliteMergeSQL(statement.SQL), Actor: statement.Actor}
	}
	return out
}

var (
	mergePlaceholder = regexp.MustCompile(`\$([0-9]+)`)
	mergeCast        = regexp.MustCompile(`CAST\((\?[0-9]+) AS [^()]+(?:\([^()]*\))?\)`)
)

// sqliteMergeSQL is one of a merge's statements in SQLite's dialect. A text
// in single quotes, which an index's expression may hold, stays as it is.
func sqliteMergeSQL(text string) string {
	if text == "" {
		return ""
	}
	parts := strings.Split(text, "'")
	for i := 0; i < len(parts); i += 2 {
		part := mergePlaceholder.ReplaceAllString(parts[i], "?$1")
		for cast := ""; cast != part; {
			// A cast of a cast, a key read as text, is one inside the other.
			cast, part = part, mergeCast.ReplaceAllString(part, "$1")
		}
		part = strings.ReplaceAll(part, " IS NOT DISTINCT FROM ", " IS ")
		parts[i] = strings.ReplaceAll(part, "now()", sqliteNow)
	}
	return strings.Join(parts, "'")
}

// The behavior and the tables of an Aliased use whose rows a merge moves
// (D147), as its declaration names them.
const (
	aliasedBehavior = "Aliased"
	aliasedAliases  = "aliases"
	aliasedNames    = "names"
)

// mergeAliasedSteps are the steps of each Aliased use of target (D147): its
// aliases sub-table's, whose Before inserts `from`'s name as an alias of
// `into`, read from `from`'s rows of the names table that are no alias of
// `from`'s, and whose repoint moves `from`'s aliases to `into`; and its
// names table's, whose repoint names `into` the holder of `from`'s names,
// moving each row's version on, as the core's writes of it do. A name is
// one row's, so `from`'s names and `into`'s are apart, and no collision is
// possible. The aliases' step sorts before the names' (<Row><Member>Aliases
// before <Row><Member>Names), so the insert reads both as they were.
func mergeAliasedSteps(schema *ir.Schema, tables []TableModel, target *TableModel) ([]MergeStep, error) {
	byType := map[string]*TableModel{}
	for i := range tables {
		byType[tables[i].Type] = &tables[i]
	}
	td := schema.Types[target.Type]
	if td == nil {
		return nil, nil
	}
	var steps []MergeStep
	for _, use := range td.FieldBehaviors() {
		if use.Name != aliasedBehavior {
			continue
		}
		var aliases, names *TableModel
		var aliasesType *ir.TypeDef
		for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
			sub := schema.Types[name]
			if sub == nil || sub.BehaviorTable == nil || sub.BehaviorTable.Row != target.Type || sub.BehaviorTable.Use != use.UseID() || sub.BehaviorTable.Behavior != aliasedBehavior {
				continue
			}
			switch sub.BehaviorTable.Table {
			case aliasedAliases:
				aliases, aliasesType = byType[name], sub
			case aliasedNames:
				names = byType[name]
			}
		}
		var value *ir.FieldDef
		for _, fd := range td.Fields {
			if fd != nil && fd.Name == use.Field {
				value = fd
			}
		}
		if aliases == nil || names == nil || aliasesType == nil || value == nil {
			return nil, fmt.Errorf("sqlutil: %s.%s is an Aliased use, and the schema holds no table of its aliases or its names, or no column of the name (D147)", target.Type, use.Field)
		}
		row := aliases.columnOfField(aliasesType.BehaviorTable.RowField)
		normalized := aliases.columnOfField(aliasesType.BehaviorTable.Key)
		alias := aliases.columnOfField("alias")
		key := names.columnOfField("normalized")
		holder := names.columnOfField("holder")
		name := target.columnOfField(value.Name)
		if row == nil || normalized == nil || alias == nil || key == nil || holder == nil || name == nil {
			return nil, fmt.Errorf("sqlutil: %s.%s is an Aliased use whose tables lack a column its merge moves (D147)", target.Type, use.Field)
		}
		insert := "INSERT INTO " + aliases.Quoted + " (" + row.Quoted + ", " + normalized.Quoted + ", " + alias.Quoted + ")" +
			" SELECT $2, held." + key.Quoted + ", merged." + name.Quoted +
			" FROM " + names.Quoted + " AS held, " + target.Quoted + " AS merged" +
			" WHERE merged." + QuoteIdentifier(target.Key) + " = $1 AND held." + holder.Quoted + " = $1" +
			" AND NOT EXISTS (SELECT 1 FROM " + aliases.Quoted + " AS kept WHERE kept." + row.Quoted + " = $1 AND kept." + normalized.Quoted + " = held." + key.Quoted + ")"
		steps = append(steps,
			MergeStep{
				Source:  aliases.Type,
				Field:   row.Field,
				Before:  []MergeStatement{{SQL: insert}},
				Repoint: MergeStatement{SQL: "UPDATE " + aliases.Quoted + " SET " + row.Quoted + " = $2 WHERE " + row.Quoted + " = $1"},
			},
			MergeStep{
				Source:  names.Type,
				Field:   holder.Field,
				Repoint: MergeStatement{SQL: "UPDATE " + names.Quoted + " SET " + holder.Quoted + " = $2, " + QuoteIdentifier(VersionColumn) + " = " + QuoteIdentifier(VersionColumn) + " + 1 WHERE " + holder.Quoted + " = $1"},
			},
		)
	}
	return steps, nil
}

// mergeRowReferencesSteps are the steps of every @references table whose
// sub-table may hold incoming references to target, plus a step clearing
// target's own outgoing references when target itself declares @references
// (D154, #603). Running incoming repoints before mergeInto deletes `from`
// ensures delete triggers on hard-delete tables do not emit spurious cleared
// queue messages for references that were repointed to `into`.
func mergeRowReferencesSteps(schema *ir.Schema, tables []TableModel, target *TableModel, sqlite bool) ([]MergeStep, error) {
	byType := map[string]*TableModel{}
	for i := range tables {
		byType[tables[i].Type] = &tables[i]
	}
	targetTD := schema.Types[target.Type]
	if targetTD == nil {
		return nil, nil
	}
	targetKey := target.KeyColumn()
	if targetKey == nil {
		return nil, fmt.Errorf("sqlutil: table %s has no key a reference could name (D154)", target.Name)
	}
	// A reference holds the key as text, and on the merged table's own
	// references one statement reads it as a key too.
	fromText, intoText := mergeKeyText("$1", targetKey), mergeKeyText("$2", targetKey)
	targetLiteral := QuoteLiteral(target.Type)
	var steps []MergeStep
	for _, holderTD := range schema.RowReferencesTables() {
		subName := ir.RowReferencesTypeName(holderTD.Name)
		holder := byType[holderTD.Name]
		sub := byType[subName]
		subTD := schema.Types[subName]
		if holder == nil || sub == nil || subTD == nil || subTD.RowTable == nil {
			return nil, fmt.Errorf("sqlutil: @references on %s has no references sub-table %s (D154)", holderTD.Name, subName)
		}
		rowCol := sub.columnOfField(subTD.RowTable.RowField)
		targetTableCol := sub.columnOfField(ir.RefTargetTableField)
		targetKeyCol := sub.columnOfField(ir.RefTargetKeyField)
		roleCol := sub.columnOfField(ir.RefRoleField)
		if rowCol == nil || targetTableCol == nil || targetKeyCol == nil || roleCol == nil {
			return nil, fmt.Errorf("sqlutil: @references sub-table %s lacks a column its merge needs (D154)", subName)
		}

		// Incoming references pointing at target.
		allowsTarget := false
		if len(holderTD.RowReferences.Tables) > 0 {
			allowsTarget = slices.Contains(holderTD.RowReferences.Tables, target.Type)
		} else {
			allowsTarget = targetTD.IsReferenceTarget()
		}
		if allowsTarget {
			collisionExists := "EXISTS (SELECT 1 FROM " + sub.Quoted + " AS held" +
				" WHERE held." + rowCol.Quoted + " = moved." + rowCol.Quoted +
				" AND held." + targetTableCol.Quoted + " = " + targetLiteral +
				" AND held." + targetKeyCol.Quoted + " = " + intoText +
				" AND held." + roleCol.Quoted + " = moved." + roleCol.Quoted + ")"
			var collisionCond, repointExtra string
			if holderTD.Name == target.Type {
				// Avoid turning `into -> from` into a self-reference `into -> into`,
				// and leave `from -> from` to the outgoing delete step.
				collisionCond = "moved." + rowCol.Quoted + " <> $1 AND (moved." + rowCol.Quoted + " = $2 OR " + collisionExists + ")"
				repointExtra = " AND " + rowCol.Quoted + " <> $1"
			} else {
				collisionCond = collisionExists
			}
			collisionSQL := "DELETE FROM " + sub.Quoted + " AS moved" +
				" WHERE moved." + targetTableCol.Quoted + " = " + targetLiteral +
				" AND moved." + targetKeyCol.Quoted + " = " + fromText +
				" AND " + collisionCond
			repointSQL := "UPDATE " + sub.Quoted +
				" SET " + targetKeyCol.Quoted + " = " + intoText +
				" WHERE " + targetTableCol.Quoted + " = " + targetLiteral +
				" AND " + targetKeyCol.Quoted + " = " + fromText + repointExtra
			reachRows := "SELECT 1 FROM " + holder.Quoted +
				" WHERE " + Qualify(holder.Name, holder.Key) +
				" IN (SELECT " + rowCol.Quoted + " FROM " + sub.Quoted +
				" WHERE " + targetTableCol.Quoted + " = " + targetLiteral +
				" AND " + targetKeyCol.Quoted + " = " + fromText + ")"
			steps = append(steps, MergeStep{
				Source:     sub.Type,
				Field:      ir.RefTargetKeyField,
				Collisions: []MergeStatement{{SQL: collisionSQL}},
				Repoint:    MergeStatement{SQL: repointSQL},
				Reach:      &MergeReach{Type: holder.Type, Rows: reachRows},
			})
			documents, err := mergeDocumentsStep(schema, byType, documentsHolder{
				td:  holderTD,
				row: holder,
				holds: "SELECT " + rowCol.Quoted + " FROM " + sub.Quoted +
					" WHERE " + targetTableCol.Quoted + " = " + targetLiteral +
					" AND " + targetKeyCol.Quoted + " = " + fromText +
					" AND " + roleCol.Quoted + " = " + QuoteLiteral(ir.RefDocumentRole),
			}, target, sqlite)
			if err != nil {
				return nil, err
			}
			if documents != nil {
				steps = append(steps, *documents)
			}
		}

		// Outgoing references held by `from` when target itself declares @references.
		if holderTD.Name == target.Type {
			// Reference both $1 and $2 (mergeInto rejects from == into) so every
			// MergeStatement binds its two parameters identically across ORMs.
			outgoingDeleteSQL := "DELETE FROM " + sub.Quoted +
				" WHERE " + rowCol.Quoted + " = $1 AND " + rowCol.Quoted + " <> $2"
			steps = append(steps, MergeStep{
				Source:     sub.Type,
				Field:      rowCol.Field,
				Collisions: []MergeStatement{{SQL: outgoingDeleteSQL}},
			})
		}
	}
	return steps, nil
}

// mergeHiddenSteps are the steps of the foreign keys that reference target
// and that no table's columns model (D147), as sqlgen writes them: the
// column a @hasMany of target adds to a table that declares no relation
// back, <target's table>_id, and the two columns of a @manyToMany's join
// table, <declaring table>_<named table>, each <table>_id. A row of a join
// table is its pair, so a pair that would repeat is deleted and the rest
// repointed.
func mergeHiddenSteps(schema *ir.Schema, tables []TableModel, target *TableModel) []MergeStep {
	byType := map[string]*TableModel{}
	for i := range tables {
		byType[tables[i].Type] = &tables[i]
	}
	var steps []MergeStep
	for i := range tables {
		owner := &tables[i]
		td := schema.Types[owner.Type]
		if td == nil || td.BehaviorTable != nil || td.RowTable != nil || td.SearchIndex {
			continue
		}
		for _, f := range td.Fields {
			other := byType[f.TypeRef.Name]
			if other == nil || f.JsonField || f.TypeRef.IsMap || !f.TypeRef.IsArray {
				continue
			}
			switch {
			case f.ManyToMany:
				join := QuoteIdentifier(owner.Name + "_" + other.Name)
				left, right := QuoteIdentifier(owner.Name+"_id"), QuoteIdentifier(other.Name+"_id")
				if left == right {
					// A table's @manyToMany to itself names both columns
					// alike, which no DDL can hold.
					continue
				}
				side := func(moved, kept string) MergeStep {
					return MergeStep{
						Source:     owner.Type + "." + f.Name,
						Field:      Unquote(moved),
						Collisions: []MergeStatement{{SQL: "DELETE FROM " + join + " AS moved WHERE moved." + moved + " = $1 AND EXISTS (SELECT 1 FROM " + join + " AS held WHERE held." + moved + " = $2 AND held." + kept + " = moved." + kept + ")"}},
						Repoint:    MergeStatement{SQL: "UPDATE " + join + " SET " + moved + " = $2 WHERE " + moved + " = $1"},
					}
				}
				if other.Type == target.Type {
					// A pair is its declaring row's: the rows of owner
					// whose pairs name `from` are the rows it writes.
					step := side(right, left)
					step.Reach = &MergeReach{
						Type: owner.Type,
						Rows: "SELECT 1 FROM " + owner.Quoted + " WHERE " + Qualify(owner.Name, owner.Key) + " IN (SELECT " + left + " FROM " + join + " WHERE " + right + " = $1)",
					}
					steps = append(steps, step)
				}
				if owner.Type == target.Type {
					// The pairs `from` declares are its own.
					steps = append(steps, side(left, right))
				}
			case f.HasMany && owner.Type == target.Type:
				column := owner.Name + "_id"
				if other.Column(column) != nil {
					// The target declares the relation: its column is a
					// step of its own.
					continue
				}
				quoted := QuoteIdentifier(column)
				qualified := Qualify(other.Name, column)
				steps = append(steps, MergeStep{
					Source:  other.Type,
					Field:   column,
					Repoint: repointOf(other, quoted, qualified, "$1", "$2"),
					Reach:   &MergeReach{Type: other.Type, Rows: "SELECT 1 FROM " + other.Quoted + " WHERE " + qualified + " = $1"},
				})
			}
		}
	}
	return steps
}
