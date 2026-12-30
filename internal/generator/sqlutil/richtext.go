package sqlutil

import (
	"fmt"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// What a database reads out of a RichText column (#1348): a document's
// plain text, which a @searchable table's index holds, and the rows it
// points at, which a @references table's trigger keeps. Both follow
// ir/richtext's PlainText and Refs, and the cases of
// runtime/schema/testdata/richtext/derive.json hold them to it.
//
// A column holds what a repository checked, or whatever other SQL wrote.
// Neither read fails on a value that is no document: it finds what it can,
// or nothing. So each walks every node of the JSON and asks of each only
// what a node may be, with no path that must exist.

// richTextBlocks are the nodes that give a document's text a line each.
var richTextBlocks = []string{"paragraph", "heading", "codeBlock", "tableCell", "image", "file"}

// PostgresRichTextText is the plain text of the document in column, a
// JSONB column a statement names with its table: the text of each block in
// document order, a line each, empty ones left out. NULL for none. $.** is
// every value of the document, a node before those it holds; under strict,
// a value with no type is passed over, and a list is not taken apart twice.
func PostgresRichTextText(column string) string {
	types := make([]string, len(richTextBlocks))
	for i, name := range richTextBlocks {
		types[i] = `@.type == "` + name + `"`
	}
	return `(SELECT string_agg(line.t, E'\n' ORDER BY line.n) FROM (SELECT block.n, CASE block.v->>'type'` +
		` WHEN 'image' THEN block.v->'attrs'->>'alt' WHEN 'file' THEN block.v->'attrs'->>'name'` +
		` ELSE (SELECT string_agg(CASE run.v->>'type' WHEN 'text' THEN run.v->>'text' WHEN 'hardBreak' THEN E'\n' END, '' ORDER BY run.n)` +
		` FROM jsonb_path_query(block.v, '$.content[*]') WITH ORDINALITY AS run(v, n)) END AS t` +
		` FROM jsonb_path_query(` + column + `, 'strict $.** ? (` + strings.Join(types, " || ") + `)') WITH ORDINALITY AS block(v, n)) AS line WHERE line.t <> '')`
}

// SQLiteRichTextText is [PostgresRichTextText] on SQLite and D1, whose
// column is JSON text. json_tree lists a node before those it holds, and a
// subquery's order is the order group_concat reads. json_extract fails on
// a value that is no JSON, so each is asked for its type first.
func SQLiteRichTextText(column string) string {
	return `(SELECT group_concat(line.t, char(10)) FROM (SELECT CASE block.k` +
		` WHEN 'image' THEN json_extract(block.v, '$.attrs.alt') WHEN 'file' THEN json_extract(block.v, '$.attrs.name')` +
		` ELSE (SELECT group_concat(part.t, '') FROM (SELECT CASE WHEN run.type = 'object' THEN CASE json_extract(run.value, '$.type') WHEN 'text' THEN json_extract(run.value, '$.text') WHEN 'hardBreak' THEN char(10) END END AS t` +
		` FROM json_each(block.v, '$.content') AS run ORDER BY run.id) AS part) END AS t` +
		` FROM (SELECT node.id AS n, node.value AS v, CASE WHEN node.type = 'object' THEN json_extract(node.value, '$.type') END AS k FROM json_tree(` + sqliteJSON(column) + `) AS node) AS block` +
		` WHERE block.k IN (` + quoteAll(richTextBlocks) + `) ORDER BY block.n) AS line WHERE line.t <> '')`
}

// sqliteJSON is column, NULL when its text is no JSON, which SQLite's JSON
// functions fail on.
func sqliteJSON(column string) string {
	return "CASE WHEN json_valid(" + column + ") THEN " + column + " END"
}

func quoteAll(texts []string) string {
	quoted := make([]string, len(texts))
	for i, text := range texts {
		quoted[i] = QuoteLiteral(text)
	}
	return strings.Join(quoted, ", ")
}

// SearchBody lists the expressions td's index row takes its body from, one
// per field of its @searchable's body: the field's column in t, its table,
// or of a RichText field its document's plain text. None when td is not
// @searchable.
func SearchBody(td *ir.TypeDef, t *TableModel, sqlite bool) ([]string, error) {
	if td == nil || td.Searchable == nil {
		return nil, nil
	}
	var out []string
	for _, field := range td.Searchable.Body {
		i := slices.IndexFunc(t.Columns, func(c ColumnModel) bool { return c.Field == field })
		switch {
		case i < 0:
			return nil, fmt.Errorf("@searchable on %s: table %s has no column of field %s", td.Name, t.Name, field)
		case !t.Columns[i].Def.IsRichText():
			out = append(out, t.Columns[i].Quoted)
		case sqlite:
			out = append(out, SQLiteRichTextText(t.Columns[i].Qualified))
		default:
			out = append(out, PostgresRichTextText(t.Columns[i].Qualified))
		}
	}
	return out, nil
}

// DocumentRefs is what a table's references read out of its documents: the
// columns that hold them, the tables a reference may point at, and the
// attributes of the project's own blocks that hold a key of one.
type DocumentRefs struct {
	// Columns are the RichText columns, quoted.
	Columns []string
	Targets []DocumentTarget
	Blocks  []DocumentBlock
	// MentionsOnly reads the mentions alone, and neither a link to a row
	// nor a block that holds one: whom a document mentions (@mentions).
	MentionsOnly bool
}

// DocumentTarget is a table a document's reference may point at.
type DocumentTarget struct {
	// Type names the table in a document and in a reference.
	Type string
	// Table is the table and Key its key column, quoted; KeyType is the
	// key's type on Postgres.
	Table, Key, KeyType string
	// Tenant holds a target to the tenant of the row that names it.
	Tenant bool
}

// DocumentBlock is an attribute of a @block class that holds a row's key.
type DocumentBlock struct {
	Block, Attr, Table string
}

// kinds lists what in a document names a row, as the rows of a VALUES: the
// type of the node or mark, where its key is, and the table a block's
// attribute names, NULL for one that says so itself. attr writes where.
func (r DocumentRefs) kinds(attr func(name string) string) string {
	rows := []string{"('mention', " + attr("key") + ", NULL)"}
	if r.MentionsOnly {
		return rows[0]
	}
	rows = append(rows, "('rowLink', "+attr("key")+", NULL)")
	for _, b := range r.Blocks {
		rows = append(rows, "("+QuoteLiteral(b.Block)+", "+attr(b.Attr)+", "+QuoteLiteral(b.Table)+")")
	}
	return strings.Join(rows, ", ")
}

// types are the types kinds holds, each once.
func (r DocumentRefs) types() []string {
	if r.MentionsOnly {
		return []string{"mention"}
	}
	out := []string{"mention", "rowLink"}
	for _, b := range r.Blocks {
		if !slices.Contains(out, b.Block) {
			out = append(out, b.Block)
		}
	}
	return out
}

func (r DocumentRefs) hasUUIDTarget() bool {
	return slices.ContainsFunc(r.Targets, func(t DocumentTarget) bool { return isUUIDKey(t.KeyType) })
}

func isUUIDKey(keyType string) bool { return strings.EqualFold(keyType, "uuid") }

// PostgresSQL selects the rows the documents of row point at, each once, as
// target, its table's type, and key, its key as the database's text. row is
// a trigger's NEW, or the alias of table, whose every row it then reads;
// holder and tenant, empty for a table with none, are what row's rows are
// told apart by and what tenant they are of. Only a row that is there is
// selected, so a document that names a row since gone is no error, and
// nothing a document can hold is: a key no key of its table can be is found
// nowhere.
func (r DocumentRefs) PostgresSQL(table, row, holder, tenant string) string {
	docs := make([]string, len(r.Columns))
	for i, column := range r.Columns {
		docs[i] = "(" + row + "." + column + ")"
	}
	from := "(VALUES " + strings.Join(docs, ", ") + ") AS doc(v)"
	if table != "" {
		from = table + " AS " + row + " CROSS JOIN LATERAL " + from
	}
	types := r.types()
	for i, name := range types {
		types[i] = `@.type == "` + name + `"`
	}
	named := "SELECT DISTINCT " + row + "." + holder + " AS holder" + tenantAs(row, tenant) + ", coalesce(kind.target, node.v->'attrs'->>'table') AS target, node.v->'attrs'->>kind.attr AS key\n" +
		"      FROM " + from + "\n" +
		"      CROSS JOIN LATERAL jsonb_path_query(doc.v, 'strict $.** ? (" + strings.Join(types, " || ") + ")') AS node(v)\n" +
		"      JOIN (VALUES " + r.kinds(QuoteLiteral) + ") AS kind(type, attr, target) ON kind.type = node.v->>'type'"
	if r.hasUUIDTarget() {
		named = "SELECT named.*, " + PostgresUUIDFromText("named.key") + " AS uuid FROM (\n      " + named + "\n    ) AS named"
	}
	return r.found(named, tenant, func(t DocumentTarget) (string, string) {
		switch keyType, _, _ := strings.Cut(strings.ToUpper(t.KeyType), "("); keyType {
		case "UUID":
			return "t." + t.Key + "::text", "t." + t.Key + " = named.uuid"
		case "TEXT", "VARCHAR", "CHARACTER VARYING":
			return "t." + t.Key + "::text", "t." + t.Key + " = named.key"
		case "CITEXT":
			return "t." + t.Key + "::text", "t." + t.Key + " = named.key::citext"
		case "SMALLINT", "INTEGER", "BIGINT":
			// Eighteen digits are a BIGINT's whatever they are.
			return "t." + t.Key + "::text", "t." + t.Key + " = CASE WHEN named.key ~ '^-?[0-9]{1,18}$' THEN named.key::bigint END"
		default:
			// A type few keys are of, whose cast could fail: no index has
			// its text.
			return "t." + t.Key + "::text", "t." + t.Key + "::text = named.key"
		}
	})
}

// SQLiteSQL is [DocumentRefs.PostgresSQL] on SQLite and D1. A document's
// node is the row json_tree has for its type beside the one it has for its
// attributes, one parent's, so each document is read once however many
// references it holds, and no text of the nodes between is written out.
func (r DocumentRefs) SQLiteSQL(table, row, holder, tenant string) string {
	// Each document of a row has a number, since json_tree counts each
	// one's nodes for itself.
	var doc, from, group string
	if table == "" {
		docs := make([]string, len(r.Columns))
		for i, column := range r.Columns {
			docs[i] = fmt.Sprintf("(%d, %s)", i, sqliteJSON(row+"."+column))
		}
		doc, from, group = "doc.column2", "(VALUES "+strings.Join(docs, ", ")+") AS doc", "doc.column1"
	} else {
		// A subquery in FROM reads no other table of it, so the documents
		// of a row are counted out beside it.
		parts, cases := make([]string, len(r.Columns)), ""
		for i, column := range r.Columns {
			parts[i] = fmt.Sprintf("(%d)", i)
			cases += fmt.Sprintf(" WHEN %d THEN %s", i, sqliteJSON(row+"."+column))
		}
		doc, from, group = "CASE part.column1"+cases+" END", table+" AS "+row+" CROSS JOIN (VALUES "+strings.Join(parts, ", ")+") AS part", row+"."+holder+", part.column1"
	}
	at := func(name string) string { return QuoteLiteral(`$."` + name + `"`) }
	columns := "holder"
	if tenant != "" {
		columns += ", tenant"
	}
	named := "SELECT DISTINCT " + columns + ", coalesce(kind.column3, json_extract(node.attrs, '$.table')) AS target, CAST(json_extract(node.attrs, kind.column2) AS TEXT) AS key FROM (\n" +
		"      SELECT " + row + "." + holder + " AS holder" + tenantAs(row, tenant) + ", max(CASE node.key WHEN 'type' THEN node.atom END) AS type, max(CASE node.key WHEN 'attrs' THEN node.value END) AS attrs\n" +
		"      FROM " + from + "\n" +
		"      CROSS JOIN json_tree(" + doc + ") AS node\n" +
		"      WHERE (node.key = 'type' AND node.atom IN (" + quoteAll(r.types()) + ")) OR (node.key = 'attrs' AND node.type = 'object')\n" +
		"      GROUP BY " + group + ", node.parent\n" +
		"      ) AS node JOIN (VALUES " + r.kinds(at) + ") AS kind ON kind.column1 = node.type"
	if r.hasUUIDTarget() {
		named = "SELECT named.*, " + SQLiteUUIDFromText("named.key") + " AS uuid FROM (\n      " + named + "\n    ) AS named"
	}
	return r.found(named, tenant, func(t DocumentTarget) (string, string) {
		key := "named.key"
		if isUUIDKey(t.KeyType) {
			key = "named.uuid"
		}
		return "CAST(t." + t.Key + " AS TEXT)", "t." + t.Key + " = " + key
	})
}

func tenantAs(row, tenant string) string {
	if tenant == "" {
		return ""
	}
	return ", " + row + "." + tenant + " AS tenant"
}

// found selects, of the rows named gives, those that are there. Each table
// is read by its key, a row at a time, whatever the planner knows of it.
func (r DocumentRefs) found(named, tenant string, match func(DocumentTarget) (key, on string)) string {
	var b strings.Builder
	columns := "holder"
	if tenant != "" {
		columns += ", tenant"
	}
	b.WriteString("SELECT DISTINCT " + columns + ", target, key FROM (\n    SELECT " + columns + ", target, CASE target\n")
	for _, t := range r.Targets {
		key, on := match(t)
		if t.Tenant && tenant != "" {
			on += " AND t." + QuoteIdentifier(ir.TenantIDColumn) + " = named.tenant"
		}
		fmt.Fprintf(&b, "      WHEN %s THEN (SELECT %s FROM %s AS t WHERE %s)\n", QuoteLiteral(t.Type), key, t.Table, on)
	}
	b.WriteString("    END AS key FROM (\n    " + named + "\n    ) AS named\n  ) AS found WHERE key IS NOT NULL")
	return b.String()
}

// PostgresUUIDFromText is the uuid of key, a text in either form a UUID
// has, hyphenated or base62 (D79), as the runtimes' uuidToDb reads it, and
// NULL for any other text.
func PostgresUUIDFromText(key string) string {
	// The base62 digits as one number, then its four 32-bit parts in hex.
	part := func(shift string) string {
		return `lpad(to_hex(mod(div(b.n, ` + shift + `), 4294967296)::bigint), 8, '0')`
	}
	return fmt.Sprintf(`CASE WHEN %[1]s ~ '^[0-9A-Fa-f]{8}(-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}$' THEN %[1]s::uuid`+
		` WHEN %[1]s ~ '^[0-9A-Za-z]{1,22}$' THEN (SELECT (%[2]s)::uuid`+
		` FROM (SELECT sum((strpos(%[3]s, substr(%[1]s, i, 1)) - 1) * 62::numeric ^ (length(%[1]s) - i)) AS n FROM generate_series(1, length(%[1]s)) AS i) AS b WHERE b.n < 340282366920938463463374607431768211456) END`,
		key, strings.Join([]string{part("79228162514264337593543950336"), part("18446744073709551616"), part("4294967296"), part("1")}, " || "), QuoteLiteral(base62Digits))
}

const base62Digits = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// SQLiteUUIDFromText is [PostgresUUIDFromText] on SQLite, where a UUID is
// its lowercase hyphenated text. SQLite has no number of 128 bits, so the
// digits are added into four of 32, each carrying into the one above.
func SQLiteUUIDFromText(key string) string {
	d := "(u.d * 62 + instr(" + QuoteLiteral(base62Digits) + ", substr(" + key + ", u.i + 1, 1)) - 1)"
	c := "(u.c * 62 + (" + d + " >> 32))"
	b := "(u.b * 62 + (" + c + " >> 32))"
	a := "(u.a * 62 + (" + b + " >> 32))"
	// D1 takes no GLOB pattern of more than 50 bytes, so the form is checked
	// by its hyphens.
	return `CASE WHEN length(` + key + `) = 36 AND ` + key + ` NOT GLOB '*[^0-9A-Fa-f-]*' AND length(replace(` + key + `, '-', '')) = 32` +
		` AND substr(` + key + `, 9, 1) || substr(` + key + `, 14, 1) || substr(` + key + `, 19, 1) || substr(` + key + `, 24, 1) = '----' THEN lower(` + key + `)` +
		` WHEN length(` + key + `) BETWEEN 1 AND 22 AND ` + key + ` NOT GLOB '*[^0-9A-Za-z]*' THEN (WITH RECURSIVE u(i, a, b, c, d) AS (SELECT 0, 0, 0, 0, 0 UNION ALL SELECT u.i + 1, ` +
		a + `, ` + b + ` & 4294967295, ` + c + ` & 4294967295, ` + d + ` & 4294967295 FROM u WHERE u.i < length(` + key + `))` +
		` SELECT printf('%08x-%04x-%04x-%04x-%04x%08x', u.a, u.b >> 16, u.b & 65535, u.c >> 16, u.c & 65535, u.d) FROM u WHERE u.i = length(` + key + `) AND u.a < 4294967296) END`
}
