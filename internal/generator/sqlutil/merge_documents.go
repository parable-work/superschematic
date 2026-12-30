package sqlutil

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// A merge and the documents that name the row merged away (#1348). A
// document names a row by its key inside its JSON: a rowLink mark, a mention,
// a Relation attribute of a project's block. Repointing the @document
// reference alone would leave the key in the text, and the document's next
// write, whose trigger reads the text again, would drop the reference. So a
// merge writes the documents too, before the references move.
//
// It writes those whose rows hold a @document reference to `from`, and looks
// at no other: a table with no @references keeps nothing that says which of
// its documents name a row, and a merge reads no table through for it.
//
// A field a Collaborative use names has a draft beside the row, which the
// next commit writes over it, so the core changes both (MergeDocuments). Any
// other is one UPDATE of the holder's rows, written here, past the behaviors'
// core as a merge's other statements are.

// mergeDocumentsField is the Field of the step that writes a table's
// documents: the role of the references it goes by.
const mergeDocumentsField = ir.RefDocumentRole

// The behavior that keeps a table's drafts, and the operation of it that
// moves the links of one row's documents.
const (
	collaborativeBehavior = "Collaborative"
	repointLinksOperation = "repointLinks"
)

// MergeDocuments is the behavior operation a merge asks for each row whose
// Collaborative documents name `from`: an ORM reads the rows' keys, and runs
// the operation on each in the merge's transaction, as the merge's caller,
// with the params table, from and into. A row whose operation is refused
// keeps its documents as they were, and the merge goes on.
type MergeDocuments struct {
	// Type is the table type that holds the documents, whose rows the
	// operation is of and whose rows the count is of.
	Type string

	// Use is the id of the use, and Operation the operation's name.
	Use       string
	Operation string

	// Table is the merged table's type, by which a document names it.
	Table string

	// Rows reads the keys of the rows as text, one a row, in key order. It
	// takes the key of `from` as $1, and reads live rows alone: the core
	// loads no other.
	Rows string
}

// WritesDocuments reports whether a step of the merge writes documents that
// Collaborative keeps, by its operation.
func (p *MergePlan) WritesDocuments() bool {
	return slices.ContainsFunc(p.Steps, func(step MergeStep) bool { return step.Documents != nil })
}

// documentsHolder is a table whose documents a merge writes, as
// mergeRowReferencesSteps has its references.
type documentsHolder struct {
	td  *ir.TypeDef
	row *TableModel
	// holds selects the keys of the rows with a @document reference to
	// `from`, which $1 names.
	holds string
}

// mergeDocumentsStep is the step that writes the documents of holder that
// name `from`, nil for a table with none and for an append-only one. It
// sorts before the step of the table's references, <Type>References, so the
// trigger that reads the documents again finds the reference to `from` still
// there and moves it, and that step moves what no document's write did: an
// app's own references, and those of a document the merge left as it was.
func mergeDocumentsStep(schema *ir.Schema, byType map[string]*TableModel, holder documentsHolder, target *TableModel, sqlite bool) (*MergeStep, error) {
	documents := holder.td.RichTextColumns()
	// The database refuses every update of an append-only row (#925): it
	// keeps the words it was written with, and no trigger reads them again.
	if len(documents) == 0 || holder.row.AppendOnlyAudit {
		return nil, nil
	}
	key := target.KeyColumn()
	if key == nil {
		return nil, fmt.Errorf("sqlutil: table %s has no key a document could name (#1348)", target.Name)
	}
	var use string
	var drafted []string
	for _, ref := range holder.td.TableBehaviors() {
		if ref.Name != collaborativeBehavior {
			continue
		}
		var config struct {
			Fields []string `json:"fields"`
		}
		if len(ref.Config) > 0 {
			if err := json.Unmarshal(ref.Config, &config); err != nil {
				return nil, fmt.Errorf("sqlutil: %s's Collaborative config: %w", holder.td.Name, err)
			}
		}
		use, drafted = ref.UseID(), config.Fields
	}

	rows := Qualify(holder.row.Name, holder.row.Key) + " IN (" + holder.holds + ")"
	if holder.row.Type == target.Type {
		// The row merged away goes, or is stamped deleted, with its
		// documents as they are.
		rows += " AND " + Qualify(holder.row.Name, holder.row.Key) + " <> $1"
	}
	step := &MergeStep{Source: holder.row.Type, Field: mergeDocumentsField}
	merge := documentsMerge{holder: holder.row, rows: rows, table: target.Type, keys: documentKeysOf(key, sqlite)}
	for _, document := range documents {
		for _, ref := range document.Refs {
			block := DocumentBlock{Block: ref.Block, Attr: ref.Attr, Table: ref.Table}
			if ref.Table == target.Type && !slices.Contains(merge.refs.Blocks, block) {
				merge.refs.Blocks = append(merge.refs.Blocks, block)
			}
		}
		column := holder.row.columnOfField(document.Field.Name)
		if column == nil {
			return nil, fmt.Errorf("sqlutil: table %s has no column of field %s", holder.row.Name, document.Field.Name)
		}
		if slices.Contains(drafted, document.Field.Name) {
			step.Documents = &MergeDocuments{Type: holder.row.Type, Use: use, Operation: repointLinksOperation, Table: target.Type}
			continue
		}
		merge.columns, merge.documents = append(merge.columns, column.Quoted), append(merge.documents, column.Qualified)
	}
	if step.Documents != nil {
		live := ""
		if holder.row.SoftDelete {
			live = " AND " + holder.row.AuditQuoted(AuditDeletedAt) + " IS NULL"
		}
		quoted := Qualify(holder.row.Name, holder.row.Key)
		step.Documents.Rows = "SELECT CAST(" + quoted + " AS TEXT) FROM " + holder.row.Quoted + " WHERE " + rows + live + " ORDER BY " + quoted
	}
	switch {
	case len(merge.columns) == 0:
	case sqlite:
		step.Repoint = merge.sqlite()
	default:
		step.Repoint = merge.postgres()
	}
	if holder.td.Mentions != nil && holder.td.Mentions.People == target.Type {
		before, err := mergeMentions(schema, byType, holder.td)
		if err != nil {
			return nil, err
		}
		step.Before = before
	}
	return step, nil
}

// mergeMentions are the statements that make a @mentions table's rows of the
// person merged away the rows of the one who stays, before the documents
// change: the trigger tells whoever a write mentions and the table does not
// list, and a merge is no mention. A row whose documents mention both keeps
// one, taken out only when both were, and then at the later time.
func mergeMentions(schema *ir.Schema, byType map[string]*TableModel, holder *ir.TypeDef) ([]MergeStatement, error) {
	name := ir.MentionsTypeName(holder.Name)
	sub, td := byType[name], schema.Types[name]
	if sub == nil || td == nil || td.RowTable == nil {
		return nil, fmt.Errorf("sqlutil: @mentions on %s has no sub-table %s (#1348)", holder.Name, name)
	}
	row, person, removed := sub.columnOfField(td.RowTable.RowField), sub.columnOfField(ir.MentionPersonField), sub.columnOfField(ir.MentionRemovedAtField)
	if row == nil || person == nil || removed == nil {
		return nil, fmt.Errorf("sqlutil: @mentions sub-table %s lacks a column its merge needs (#1348)", name)
	}
	other := func(alias, key string) string {
		return "SELECT %s FROM " + sub.Quoted + " AS " + alias + " WHERE " + alias + "." + row.Quoted + " = " + sub.Quoted + "." + row.Quoted + " AND " + alias + "." + person.Quoted + " = " + key
	}
	gone := "gone." + removed.Quoted
	return []MergeStatement{
		{SQL: "UPDATE " + sub.Quoted + " SET " + removed.Quoted + " = (" + fmt.Sprintf(other("gone", "$1"), gone) + ")" +
			" WHERE " + person.Quoted + " = $2 AND " + removed.Quoted + " IS NOT NULL" +
			" AND EXISTS (" + fmt.Sprintf(other("gone", "$1"), "1") + " AND (" + gone + " IS NULL OR " + gone + " > " + sub.Quoted + "." + removed.Quoted + "))"},
		{SQL: "DELETE FROM " + sub.Quoted + " WHERE " + person.Quoted + " = $1 AND EXISTS (" + fmt.Sprintf(other("kept", "$2"), "1") + ")"},
		{SQL: "UPDATE " + sub.Quoted + " SET " + person.Quoted + " = $2 WHERE " + person.Quoted + " = $1"},
	}, nil
}

// mergeKeyParam is a merge's parameter as a value of the merged table's key.
// Postgres takes a parameter's type from where it first stands, so a
// statement that reads one both as a key and as a text casts it first.
func mergeKeyParam(param string, key *ColumnModel) string {
	if sqlType := key.SQLType(); sqlType != "" && !strings.EqualFold(sqlType, "TEXT") {
		return "CAST(" + param + " AS " + sqlType + ")"
	}
	return param
}

// mergeKeyText is a merge's parameter as the text a reference and a document
// hold: a UUID hyphenated, a number in decimal.
func mergeKeyText(param string, key *ColumnModel) string {
	return "CAST(" + mergeKeyParam(param, key) + " AS TEXT)"
}

// documentKeys is how the text of a document names the merged row. is
// writes the condition that a text, given by a name since it is read more
// than once, is a key of `from`, as the documents' own trigger finds it
// (DocumentRefs), and as writes the key of `into` in the form of that text. A
// UUID has two forms (D79), of which into_key.wire is the short one; shorter
// is the query that reads it, empty for a key of one form.
type documentKeys struct {
	is, as  func(text string) string
	shorter string
}

func documentKeysOf(key *ColumnModel, sqlite bool) documentKeys {
	from, fromText, into := mergeKeyParam("$1", key), mergeKeyText("$1", key), mergeKeyText("$2", key)
	if sqlite {
		// SQLite has a parameter in the type it was bound with, and a
		// document's key is text whatever the column's is.
		into = "($2 || '')"
	}
	keys := documentKeys{
		is: func(text string) string { return text + " = " + fromText },
		as: func(string) string { return into },
	}
	switch keyType, _, _ := strings.Cut(strings.ToUpper(key.SQLType()), "("); keyType {
	case "UUID":
		keys.as = func(text string) string {
			return "CASE WHEN length(" + text + ") = 36 THEN " + into + " ELSE (SELECT wire FROM into_key) END"
		}
		if sqlite {
			keys.is = func(text string) string { return SQLiteUUIDFromText(text) + " = $1" }
			keys.shorter = SQLiteBase62FromUUID("$2")
		} else {
			keys.is = func(text string) string { return PostgresUUIDFromText(text) + " = " + from }
			keys.shorter = PostgresBase62FromUUID(mergeKeyParam("$2", key))
		}
	case "CITEXT":
		if sqlite {
			keys.is = func(text string) string { return text + " = $1 COLLATE NOCASE" }
		} else {
			keys.is = func(text string) string { return "CAST(" + text + " AS CITEXT) = " + from }
		}
	case "SMALLINT", "INTEGER", "BIGINT":
		// Eighteen digits are a BIGINT's whatever they are.
		if sqlite {
			keys.is = func(text string) string {
				return "(" + text + " <> '' AND " + text + " NOT GLOB '*[^0-9-]*' AND CAST(" + text + " AS INTEGER) = $1 + 0)"
			}
		} else {
			keys.is = func(text string) string {
				return "CASE WHEN " + text + " ~ '^-?[0-9]{1,18}$' THEN CAST(" + text + " AS BIGINT) END = " + from
			}
		}
	}
	return keys
}

// PostgresBase62FromUUID reads the base62 form (D79) of uuid, an expression of
// type uuid, as one row of one column: its 128 bits as one number, and that
// number's digits, the first ones that are 0 left out.
func PostgresBase62FromUUID(uuid string) string {
	return "SELECT COALESCE(NULLIF(ltrim(string_agg(substr(" + QuoteLiteral(base62Digits) + ", mod(div(bits.n, 62::numeric ^ i), 62)::int + 1, 1), '' ORDER BY i DESC), '0'), ''), '0')" +
		" FROM (SELECT sum(('x' || substr(replace(" + uuid + "::text, '-', ''), 1 + 8 * part, 8))::bit(32)::bigint * 4294967296::numeric ^ (3 - part)) AS n FROM generate_series(0, 3) AS part) AS bits, generate_series(0, 21) AS i"
}

// SQLiteBase62FromUUID is [PostgresBase62FromUUID] on SQLite, of a UUID's hyphenated
// text. SQLite has no number of 128 bits: the hex digits are read into four
// of 32, which are divided by 62 together, each remainder carried into the
// one below.
func SQLiteBase62FromUUID(uuid string) string {
	limb := func(name string, at int) string {
		return fmt.Sprintf("h.%s * 16 + instr('0123456789abcdef', substr(replace(lower(%s), '-', ''), h.i + %d, 1)) - 1", name, uuid, at)
	}
	b := "((q.a % 62) << 32 | q.b)"
	c := "((" + b + " % 62) << 32 | q.c)"
	d := "((" + c + " % 62) << 32 | q.d)"
	return "SELECT * FROM (WITH RECURSIVE h(i, a, b, c, d) AS (SELECT 0, 0, 0, 0, 0 UNION ALL SELECT h.i + 1, " + limb("a", 1) + ", " + limb("b", 9) + ", " + limb("c", 17) + ", " + limb("d", 25) + " FROM h WHERE h.i < 8)" +
		", q(a, b, c, d, t) AS (SELECT a, b, c, d, '' FROM h WHERE i = 8 UNION ALL SELECT q.a / 62, " + b + " / 62, " + c + " / 62, " + d + " / 62, substr(" + QuoteLiteral(base62Digits) + ", " + d + " % 62 + 1, 1) || q.t FROM q WHERE q.t = '' OR q.a + q.b + q.c + q.d > 0)" +
		" SELECT t FROM q WHERE t <> '' AND a + b + c + d = 0)"
}

// documentsMerge writes how a merge changes the documents of a table: every
// place that names a row, a rowLink mark, a mention, a block's attribute, and
// nothing else, so text that holds the key, a link's address and a key of
// another table stay as they are. A document may hold thousands of links to
// one row, and changing them one at a time would write the document out once
// for each, so both databases write it once, each in its own way.
type documentsMerge struct {
	holder *TableModel
	// rows is the condition that a row of holder is one to write.
	rows string
	// columns are the RichText columns written, quoted, and documents the
	// same, qualified.
	columns, documents []string
	// table is the merged table's type, by which a document names it, and
	// refs what a document names it in, as the documents' trigger reads them:
	// the blocks of any of the table's documents.
	table string
	refs  DocumentRefs
	keys  documentKeys
}

// update is the statement that sets the columns to sets and stamps the rows
// where holds for.
func (m documentsMerge) update(with string, sets []string, where string) MergeStatement {
	stamps, actor := m.holder.stampedUpdate(m.columns)
	for i, column := range m.columns {
		sets[i] = column + " = " + sets[i]
	}
	return MergeStatement{Actor: actor, SQL: with + "UPDATE " + m.holder.Quoted + " SET " + strings.Join(sets, ", ") + stamps + " WHERE " + where}
}

// postgres writes the documents on Postgres. Each is computed from the row the
// UPDATE has at hand, so when another transaction wrote the row while the
// merge waited for its lock, its document is the one the merge changes.
func (m documentsMerge) postgres() MergeStatement {
	sets, names := make([]string, len(m.documents)), make([]string, len(m.documents))
	for i, document := range m.documents {
		sets[i] = m.postgresMoved(document)
		names[i] = "EXISTS (SELECT 1 FROM (" + m.postgresNamed(document) + ") AS named WHERE " + m.keys.is("named.key") + ")"
	}
	return m.update("", sets, m.rows+" AND ("+strings.Join(names, " OR ")+")")
}

// postgresNamed reads the keys of the table in document, each once.
func (m documentsMerge) postgresNamed(document string) string {
	types := m.refs.types()
	for i, name := range types {
		types[i] = `@.type == "` + name + `"`
	}
	return "SELECT DISTINCT node.v->'attrs'->>kind.attr AS key FROM jsonb_path_query(" + document + ", 'strict $.** ? (" + strings.Join(types, " || ") + ")') AS node(v)" +
		" JOIN (VALUES " + m.refs.kinds(QuoteLiteral) + ") AS kind(type, attr, target) ON kind.type = node.v->>'type' WHERE COALESCE(kind.target, node.v->'attrs'->>'table') = " + QuoteLiteral(m.table)
}

// postgresMoved is document with `into` where it names `from`, or as it is
// when it names it nowhere.
//
// It replaces each text that is a key of `from`, seldom more than one, in the
// document's own text. JSONB has one text for a value: an object's members
// in the order of their names' length and then of their bytes, so a node's
// type stands before its attributes and a key before its table, with one
// space after each colon and comma. And a quote inside a string is written
// \", so what is written as a member's name is one, whatever a string holds.
func (m documentsMerge) postgresMoved(document string) string {
	const (
		// member is a member of a node's attributes, which hold texts,
		// numbers, flags and lists of those.
		quoted = `"(?:[^"\\]|\\.)*"`
		member = `(?:` + quoted + `: (?:` + quoted + `|\[(?:` + quoted + `|[^]"])*\]|[^]["{}, ]+), )*`
	)
	replace := func(text, before, after string) string {
		return "regexp_replace(" + text + ", " + QuoteLiteral(before) + " || moved.was || " + QuoteLiteral(after) + ", moved.now, 'g')"
	}
	text := replace("done.t", `("type": "(?:mention|rowLink)", "attrs": \{`+member+`"key": )`, `(?=, `+member+`"table": `+regexpQuote(m.table)+`[,}])`)
	for _, block := range m.refs.Blocks {
		text = replace(text, `("type": `+regexpQuote(block.Block)+`, "attrs": \{`+member+regexpQuote(block.Attr)+`: )`, `(?=[,}])`)
	}
	shorter := ""
	if m.keys.shorter != "" {
		shorter = "into_key(wire) AS (" + m.keys.shorter + "), "
	}
	return "COALESCE((WITH RECURSIVE " + shorter + "moved(n, was, now) AS (SELECT row_number() OVER (), " +
		`regexp_replace(to_jsonb(named.key)::text, '([][\\.^$*+?(){}|])', '\\\1', 'g'), '\1' || replace(to_jsonb(` + m.keys.as("named.key") + `)::text, '\', '\\')` +
		" FROM (" + m.postgresNamed(document) + ") AS named WHERE " + m.keys.is("named.key") + ")" +
		", done(n, t) AS (SELECT 0::bigint, " + document + "::text UNION ALL SELECT moved.n, " + text + " FROM done JOIN moved ON moved.n = done.n + 1)" +
		" SELECT done.t::jsonb FROM done WHERE done.n > 0 ORDER BY done.n DESC LIMIT 1), " + document + ")"
}

// regexpQuote is the JSON text of a type's or a field's name, as a regular
// expression: a name holds letters, digits and underscores alone.
func regexpQuote(name string) string { return `"` + name + `"` }

// sqlite writes the documents on SQLite, whose documents are JSON text in
// whatever order and spacing it was written with, and which has no regular
// expressions. The documents of every row and column are taken apart
// together, once, each under a number of its own, and those that name `from`
// put together again: a node that holds a changed one is opened and closed
// around its content, a changed node goes in as it becomes, and any other
// part as it is. SQLite has one writer, so no row changes under the merge.
//
// A node has a place, a text of nine characters for each node from its
// document down to it, digits and then a slash; up, the place of the node
// that holds it, NULL for a document; n, its place in that one's content; v,
// the node, NULL for a value that is no object, since the JSON functions fail
// on a text that is no JSON and pass over NULL; and t, its JSON text whatever
// it is.
func (m documentsMerge) sqlite() MergeStatement {
	id := Qualify(m.holder.Name, m.holder.Key)
	held, sets := make([]string, len(m.documents)), make([]string, len(m.documents))
	for i, document := range m.documents {
		held[i] = fmt.Sprintf("SELECT %s AS id, %d AS part, %s AS v FROM %s WHERE %s AND json_type(%s) = 'object'", id, i, document, m.holder.Quoted, m.rows, sqliteJSON(document))
		sets[i] = fmt.Sprintf("COALESCE((SELECT written.v FROM written WHERE written.id = %s AND written.part = %d), %s)", id, i, document)
	}
	attr := func(v, name string) string {
		return "json_extract(" + v + ", " + QuoteLiteral(`$.attrs."`+name+`"`) + ")"
	}
	const (
		marks = "json_each(node.v, '$.marks') AS mark"
		mark  = "CASE WHEN mark.type = 'object' THEN mark.value END"
		now   = "COALESCE(changed.v, node.v)"
		comma = "CASE WHEN node.n > 0 THEN ',' ELSE '' END"
		attrs = "CASE WHEN own.place IS NULL THEN node.v ELSE json_patch(node.v, json_object('attrs', json(own.attrs))) END"
	)
	table := QuoteLiteral(m.table)
	named := []string{
		"SELECT node.place, -1, 'key', " + attr("node.v", "key") + " FROM node WHERE json_extract(node.v, '$.type') = 'mention' AND " + attr("node.v", "table") + " = " + table,
		"SELECT node.place, mark.key, 'key', " + attr(mark, "key") + " FROM node CROSS JOIN " + marks + " WHERE json_extract(" + mark + ", '$.type') = 'rowLink' AND " + attr(mark, "table") + " = " + table,
	}
	for _, block := range m.refs.Blocks {
		named = append(named, "SELECT node.place, -1, "+QuoteLiteral(block.Attr)+", "+attr("node.v", block.Attr)+" FROM node WHERE json_extract(node.v, '$.type') = "+QuoteLiteral(block.Block))
	}
	items := []string{
		"held(n, id, part, v) AS (SELECT row_number() OVER (ORDER BY found.id, found.part), found.id, found.part, found.v FROM (" + strings.Join(held, " UNION ALL ") + ") AS found)",
		"node(place, up, n, v, t) AS (SELECT printf('%08d/', held.n), NULL, 0, held.v, held.v FROM held" +
			" UNION ALL SELECT node.place || printf('%08d/', child.key), node.place, child.key, CASE WHEN child.type = 'object' THEN child.value END, " + sqliteItemText("child") +
			" FROM node CROSS JOIN json_each(CASE WHEN json_type(node.v, '$.content') = 'array' THEN node.v END, '$.content') AS child)",
		// Each text that stands where a key of the table does: the mark of
		// the node it is in, or -1 for the node's attributes, and the
		// attribute.
		"named(place, mark, attr, key) AS (" + strings.Join(named, " UNION ALL ") + ")",
	}
	if m.keys.shorter != "" {
		items = append(items, "into_key(wire) AS ("+m.keys.shorter+")")
	}
	items = append(items,
		"hit(place, mark, attr, moved) AS (SELECT named.place, named.mark, named.attr, "+m.keys.as("named.key")+" FROM named WHERE "+m.keys.is("named.key")+")",
		"own(place, attrs) AS (SELECT hit.place, json_group_object(hit.attr, hit.moved) FROM hit WHERE hit.mark < 0 GROUP BY hit.place)",
		"linked(place, marks) AS (SELECT node.place, '[' || group_concat(CASE WHEN hit.place IS NULL THEN "+sqliteItemText("mark")+" ELSE json_replace(mark.value, '$.attrs.key', hit.moved) END, ',' ORDER BY mark.key) || ']'"+
			" FROM (SELECT DISTINCT hit.place FROM hit WHERE hit.mark >= 0) AS linking JOIN node ON node.place = linking.place CROSS JOIN "+marks+" LEFT JOIN hit ON hit.place = node.place AND hit.mark = mark.key GROUP BY node.place)",
		// A mention may stand in a link, so a node's attributes and its marks
		// may both change.
		"changed(place, v) AS (SELECT node.place, CASE WHEN linked.place IS NULL THEN "+attrs+" ELSE json_replace("+attrs+", '$.marks', json(linked.marks)) END"+
			" FROM node LEFT JOIN own ON own.place = node.place LEFT JOIN linked ON linked.place = node.place WHERE own.place IS NOT NULL OR linked.place IS NOT NULL)",
		"above(place) AS (SELECT node.up FROM changed JOIN node ON node.place = changed.place WHERE node.up IS NOT NULL"+
			" UNION SELECT node.up FROM above JOIN node ON node.place = above.place WHERE node.up IS NOT NULL)",
		// A tilde sorts after every place in the node it closes.
		"part(place, t) AS (SELECT opened.place, opened.comma || CASE opened.t WHEN '{}' THEN '{' ELSE substr(opened.t, 1, length(opened.t) - 1) || ',' END || '\"content\":['"+
			" FROM (SELECT node.place, "+comma+" AS comma, json_remove("+now+", '$.content') AS t FROM above JOIN node ON node.place = above.place LEFT JOIN changed ON changed.place = node.place) AS opened"+
			" UNION ALL SELECT above.place || '~', ']}' FROM above"+
			" UNION ALL SELECT node.place, "+comma+" || COALESCE(changed.v, node.t) FROM above JOIN node ON node.up = above.place LEFT JOIN changed ON changed.place = node.place WHERE node.place NOT IN (SELECT above.place FROM above))",
		"written(id, part, v) AS (SELECT held.id, held.part, made.v FROM (SELECT CAST(substr(part.place, 1, 8) AS INTEGER) AS n, group_concat(part.t, '' ORDER BY part.place) AS v FROM part GROUP BY 1) AS made JOIN held ON held.n = made.n)",
	)
	return m.update("WITH RECURSIVE "+strings.Join(items, ",\n  ")+"\n  ", sets, id+" IN (SELECT written.id FROM written)")
}

// sqliteItemText is the JSON text of item, a row of json_each, whose value is
// a text's characters, a flag's number and a null's NULL.
func sqliteItemText(item string) string {
	return "CASE WHEN " + item + ".type IN ('true', 'false', 'null') THEN " + item + ".type WHEN " + item + ".type = 'text' THEN json_quote(" + item + ".value) ELSE " + item + ".value END"
}
