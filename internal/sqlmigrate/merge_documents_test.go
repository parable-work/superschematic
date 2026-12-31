package sqlmigrate

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/loader"
)

// The documents a merge writes (#1348): its statements, as sqlutil writes
// them for the repositories of every language, run on both databases beside
// the triggers that read the documents again.

// mergeDocPlan is the merge of a table of a fixture, marked Mergeable here
// when it is not there.
func mergeDocPlan(t *testing.T, dialect Dialect, fixture, name string) *sqlutil.MergePlan {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(sqlgenFixtures, fixture))
	if err != nil {
		t.Fatal(err)
	}
	schema.Types[name].Mergeable = true
	tables, err := sqlutil.TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	planOf := sqlutil.MergePlanOf
	if dialect == SQLite {
		planOf = sqlutil.SQLiteMergePlanOf
	}
	plan, err := planOf(schema, tables, name)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

var mergeDocParam = regexp.MustCompile(`[$?]([0-9]+)`)

// mergeDocRun is one statement of a merge with its parameters bound. On
// Postgres it is prepared first with no type given, as a driver does, so a
// parameter two places read as two types fails here too.
func mergeDocRun(dialect Dialect, name, sql string, params ...string) []richDeriveStep {
	if dialect == SQLite {
		return []richDeriveStep{{Name: name, SQL: mergeDocParam.ReplaceAllStringFunc(sql, func(p string) string {
			n, _ := strconv.Atoi(p[1:])
			return params[n-1]
		})}}
	}
	last := 0
	for _, p := range mergeDocParam.FindAllStringSubmatch(sql, -1) {
		if n, _ := strconv.Atoi(p[1]); n > last {
			last = n
		}
	}
	return []richDeriveStep{
		{Name: name + ", prepared", SQL: "PREPARE merge_doc AS " + sql},
		{Name: name, SQL: "EXECUTE merge_doc(" + strings.Join(params[:last], ", ") + ")"},
		{Name: name + ", done", SQL: "DEALLOCATE merge_doc"},
	}
}

// mergeDocMerge is what a repository runs of plan, but for its locks, its
// rows' own statements and the operations of a Collaborative table.
func mergeDocMerge(dialect Dialect, plan *sqlutil.MergePlan, from, into, actor string) []richDeriveStep {
	params := []string{sqlutil.QuoteLiteral(from), sqlutil.QuoteLiteral(into), "NULL"}
	if actor != "" {
		params[2] = sqlutil.QuoteLiteral(actor)
	}
	var out []richDeriveStep
	for _, step := range plan.Steps {
		statements := slices.Concat(step.Before, step.Collisions)
		if step.Repoint.SQL != "" {
			statements = append(statements, step.Repoint)
		}
		for i, statement := range statements {
			out = append(out, mergeDocRun(dialect, fmt.Sprintf("merge %s into %s: %s.%s %d", from, into, step.Source, step.Field, i), statement.SQL, params...)...)
		}
	}
	return out
}

// mergeDocValue is a JSON value whose objects keep the order of their
// members, as SQLite's text does.
type mergeDocValue struct {
	raw     json.RawMessage
	members []mergeDocMember
	items   []*mergeDocValue
	object  bool
	list    bool
}

type mergeDocMember struct {
	name  string
	value *mergeDocValue
}

func mergeDocParse(t *testing.T, raw json.RawMessage) *mergeDocValue {
	t.Helper()
	out := &mergeDocValue{raw: raw}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	open, err := decoder.Token()
	if err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	out.object, out.list = open == json.Delim('{'), open == json.Delim('[')
	for (out.object || out.list) && decoder.More() {
		var name string
		if out.object {
			token, err := decoder.Token()
			if err != nil {
				t.Fatal(err)
			}
			name = token.(string)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			t.Fatal(err)
		}
		if out.object {
			out.members = append(out.members, mergeDocMember{name, mergeDocParse(t, value)})
		} else {
			out.items = append(out.items, mergeDocParse(t, value))
		}
	}
	return out
}

func (v *mergeDocValue) at(name string) *mergeDocValue {
	if v != nil {
		for _, m := range v.members {
			if m.name == name {
				return m.value
			}
		}
	}
	return nil
}

func (v *mergeDocValue) text() string {
	var out string
	if v != nil && !v.object && !v.list {
		_ = json.Unmarshal(v.raw, &out)
	}
	return out
}

func (v *mergeDocValue) String() string {
	parts := make([]string, 0, len(v.members)+len(v.items))
	for _, m := range v.members {
		parts = append(parts, strconv.Quote(m.name)+":"+m.value.String())
	}
	for _, item := range v.items {
		parts = append(parts, item.String())
	}
	switch {
	case v.object:
		return "{" + strings.Join(parts, ",") + "}"
	case v.list:
		return "[" + strings.Join(parts, ",") + "]"
	}
	return string(v.raw)
}

// mergeDocWant is doc with into where it names a row of table by one of
// from's keys: what the statements are held to, written apart from them. It
// reads what a node may be and nothing else.
func mergeDocWant(t *testing.T, doc string, table string, blocks map[string][]string, into map[string]string) string {
	t.Helper()
	set := func(attrs *mergeDocValue, attr string) {
		if key := attrs.at(attr); key != nil && into[key.text()] != "" {
			key.raw = json.RawMessage(strconv.Quote(into[key.text()]))
		}
	}
	link := func(v *mergeDocValue, name string) {
		if v.at("type").text() == name && v.at("attrs").at("table").text() == table {
			set(v.at("attrs"), "key")
		}
	}
	var walk func(*mergeDocValue)
	walk = func(node *mergeDocValue) {
		link(node, "mention")
		for _, attr := range blocks[node.at("type").text()] {
			set(node.at("attrs"), attr)
		}
		if marks := node.at("marks"); marks != nil {
			for _, mark := range marks.items {
				link(mark, "rowLink")
			}
		}
		if content := node.at("content"); content != nil {
			for _, child := range content.items {
				walk(child)
			}
		}
	}
	root := mergeDocParse(t, json.RawMessage(doc))
	walk(root)
	return root.String()
}

// mergeDocForms are the texts that name a key's row in a document, each with
// what it becomes.
func mergeDocForms(from, into int) map[string]string {
	return map[string]string{
		richDeriveID(from): richDeriveID(into), strings.ToUpper(richDeriveID(from)): richDeriveID(into),
		richDeriveWire(from): richDeriveWire(into),
	}
}

// mergeDocBody is a document of blocks.
func mergeDocBody(blocks ...string) string {
	return `{"type":"doc","content":[` + strings.Join(blocks, ",") + `]}`
}

func mergeDocBlock(name, attrs string, content ...string) string {
	out := `{"type":"` + name + `"`
	if attrs != "" {
		out += `,"attrs":` + attrs
	}
	if content != nil {
		out += `,"content":[` + strings.Join(content, ",") + `]`
	}
	return out + "}"
}

// mergeDocCases are documents that name invoice 11, which goes, in every
// place and form, beside what must stay as it is.
func mergeDocCases() map[string]string {
	from, text := richDeriveWire(11), func(s string, marks ...string) string {
		out := `{"type":"text","text":` + strconv.Quote(s)
		if marks != nil {
			out += `,"marks":[` + strings.Join(marks, ",") + `]`
		}
		return out + "}"
	}
	link := func(table, key string) string {
		return fmt.Sprintf(`{"type":"rowLink","attrs":{"table":%q,"key":%q}}`, table, key)
	}
	deep := richDeriveLink("Invoice", from)
	deep = mergeDocBlock("paragraph", "", deep)
	for range 30 {
		deep = mergeDocBlock("blockquote", `{"id":"q"}`, mergeDocBlock("paragraph", ""), deep, mergeDocBlock("paragraph", "", text("after")))
	}
	var many []string
	for i := range 400 {
		key := from
		if i%2 == 1 {
			key = richDeriveID(11)
		}
		many = append(many, mergeDocBlock("listItem", fmt.Sprintf(`{"id":"i%d"}`, i), mergeDocBlock("paragraph", "", text("item "), richDeriveLink("Invoice", key), richDeriveMention("Invoice", richDeriveWire(12)))))
	}
	return map[string]string{
		"a link in each form": mergeDocBody(mergeDocBlock("paragraph", `{"id":"p1"}`, text("see "), richDeriveLink("Invoice", from), text(" and "),
			richDeriveLink("Invoice", richDeriveID(11)), richDeriveLink("Invoice", strings.ToUpper(richDeriveID(11))))),
		"a mention in each form":  mergeDocBody(mergeDocBlock("heading", `{"level":2}`, richDeriveMention("Invoice", from), richDeriveMention("Invoice", richDeriveID(11)))),
		"a mention in a link":     mergeDocBody(mergeDocBlock("paragraph", "", fmt.Sprintf(`{"type":"mention","attrs":{"key":%q,"table":"Invoice"},"marks":[{"type":"italic"},%s,%s]}`, from, link("Topic", "intro"), link("Invoice", richDeriveID(11))))),
		"a block's attributes":    mergeDocBody(mergeDocBlock("InvoiceCard", fmt.Sprintf(`{"id":"c","invoice":%q,"replaces":%q}`, from, richDeriveID(12))), mergeDocBlock("InvoiceCard", fmt.Sprintf(`{"invoice":%q,"replaces":%q,"vault":%q}`, richDeriveID(12), richDeriveID(11), richDeriveID(11)))),
		"a block with less":       mergeDocBody(mergeDocBlock("InvoiceCard", fmt.Sprintf(`{"invoice":%q}`, from)), mergeDocBlock("InvoiceCard", fmt.Sprintf(`{"invoice":%q,"replaces":null}`, from))),
		"links to other rows":     mergeDocBody(mergeDocBlock("paragraph", "", richDeriveLink("Invoice", richDeriveWire(12)), richDeriveLink("Page", from), richDeriveLink("Vault", richDeriveID(11)), richDeriveMention("Page", richDeriveID(11)), richDeriveMention("invoice", from), richDeriveLink("Invoice", from))),
		"text that holds the key": mergeDocBody(mergeDocBlock("paragraph", `{"id":"`+richDeriveID(11)[:36]+`"}`, text(from+` {"type":"rowLink","attrs":{"table":"Invoice","key":"`+from+`"}} é \ "`), text("x", `{"type":"link","attrs":{"href":"/invoices/`+from+`"}}`), richDeriveLink("Invoice", from)), mergeDocBlock("codeBlock", `{"language":"`+from+`"}`, text(richDeriveID(11))), mergeDocBlock("image", `{"src":"/`+from+`","alt":"`+from+`"}`)),
		"keys that are nearly it": mergeDocBody(mergeDocBlock("paragraph", "", richDeriveMention("Invoice", from+"0"), richDeriveMention("Invoice", strings.ToLower(from)), richDeriveMention("Invoice", ""), richDeriveMention("Invoice", "x-"+from), richDeriveLink("Invoice", from))),
		"deep in others":          mergeDocBody(mergeDocBlock("paragraph", "", text("before")), deep, mergeDocBlock("horizontalRule", "")),
		"cells of a table": mergeDocBody(mergeDocBlock("table", `{"headerRow":true,"id":"t"}`, mergeDocBlock("tableColumn", `{"id":"c1"}`), mergeDocBlock("tableColumn", `{"id":"c2","width":120}`),
			mergeDocBlock("tableRow", `{"id":"r1"}`, mergeDocBlock("tableCell", `{"id":"a"}`, text("See "), richDeriveLink("Invoice", from)), mergeDocBlock("tableCell", "")),
			// Two people made one cell at once: it reads as the lines of both.
			mergeDocBlock("tableRow", `{"id":"r2"}`, mergeDocBlock("tableCell", "", richDeriveMention("Invoice", richDeriveID(12))), mergeDocBlock("tableCell", `{"id":"b"}`, richDeriveLink("Invoice", richDeriveID(11)), mergeDocBlock("hardBreak", ""), richDeriveMention("Invoice", from))))),
		"many in one list":            mergeDocBody(mergeDocBlock("paragraph", ""), mergeDocBlock("bulletList", "", many...), mergeDocBlock("paragraph", "", text("the end"))),
		"numbers and flags":           mergeDocBody(mergeDocBlock("toggle", `{"open":true}`, mergeDocBlock("taskList", "", mergeDocBlock("taskItem", `{"checked":false}`, mergeDocBlock("paragraph", "", richDeriveLink("Invoice", from))))), mergeDocBlock("image", `{"src":"https://a.example","width":640,"height":480.5,"alt":null}`)),
		"parts no document may have":  `{"type":"doc","version":1,"content":[7,"a",null,true,false,1.5,[{"type":"mention"}],{},{"content":[` + richDeriveMention("Invoice", from) + `]},` + mergeDocBlock("paragraph", "", richDeriveLink("Invoice", from)) + `]}`,
		"marks no document may have":  mergeDocBody(mergeDocBlock("paragraph", "", `{"type":"text","text":"a","marks":[7,null,"b",true,{"type":"rowLink"},{"type":"rowLink","attrs":7},`+link("Invoice", from)+`]}`, `{"type":"text","text":"b","marks":{"type":"rowLink"}}`)),
		"content that is no list":     mergeDocBody(mergeDocBlock("paragraph", "", richDeriveLink("Invoice", from)), `{"type":"paragraph","content":{"type":"text"}}`),
		"nothing that names the row":  mergeDocBody(mergeDocBlock("paragraph", "", richDeriveLink("Invoice", richDeriveWire(12)))),
		"an empty document":           `{"type":"doc"}`,
		"a document of an empty list": `{"type":"doc","content":[]}`,
	}
}

// TestMergeDocDocuments merges an invoice away and reads each document that
// named it, each in a page's body and again in its second document.
func TestMergeDocDocuments(t *testing.T) {
	cards := map[string][]string{"InvoiceCard": {"invoice", "replaces"}}
	for _, dialect := range []Dialect{Postgres, SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			create, err := CreateSQL(richDeriveModel(t, dialect, nil))
			if err != nil {
				t.Fatal(err)
			}
			steps := append([]richDeriveStep{{Name: "create", File: "create.sql"}}, richDeriveSeed()...)
			same := func(column, want string) string {
				if dialect == Postgres {
					return column + " = " + sqlutil.QuoteLiteral(want) + "::jsonb"
				}
				return "json(" + column + ") = json(" + sqlutil.QuoteLiteral(want) + ")"
			}
			cases := mergeDocCases()
			names := slices.Sorted(maps.Keys(cases))
			for i, name := range names {
				steps = append(steps, richDeriveStep{Name: name, SQL: fmt.Sprintf(`INSERT INTO page (id, title, owner, body, aside, deleted_at) VALUES ('%s', 'p', '%s', %s, %s, %s)`,
					richDeriveID(1000+i), richDeriveID(99), sqlutil.QuoteLiteral(cases[name]),
					[]string{"NULL", richDeriveDoc(richDeriveMention("Topic", "intro")), richDeriveDoc(richDeriveMention("Invoice", richDeriveID(11)))}[i%3],
					[]string{"NULL", "'2026-01-01T00:00:00Z'"}[i%2])})
			}
			steps = append(steps, mergeDocMerge(dialect, mergeDocPlan(t, dialect, richDeriveFixture, "Invoice"), richDeriveID(11), richDeriveID(12), "")...)
			for i, name := range names {
				body, id := cases[name], richDeriveID(1000+i)
				want := mergeDocWant(t, body, "Invoice", cards, mergeDocForms(11, 12))
				steps = append(steps, richDeriveStep{Name: name + " after", SQL: fmt.Sprintf("SELECT CASE WHEN %s THEN 'as wanted' ELSE body%s END FROM page WHERE id = '%s'", same("body", want), map[Dialect]string{Postgres: "::text"}[dialect], id), Want: []string{"as wanted"}})
				aside := []string{"SELECT 1 FROM page WHERE id = '%s' AND aside IS NULL", "SELECT 1 FROM page WHERE id = '%s' AND " + same("aside", mergeDocBody(mergeDocBlock("paragraph", "", richDeriveMention("Topic", "intro")))), "SELECT 1 FROM page WHERE id = '%s' AND " + same("aside", mergeDocBody(mergeDocBlock("paragraph", "", richDeriveMention("Invoice", richDeriveID(12)))))}[i%3]
				steps = append(steps, richDeriveStep{Name: name + ", its second document", SQL: fmt.Sprintf(aside, id), Want: []string{"1"}})
			}
			held := "SELECT count(*) FROM page_references WHERE target_table = 'Invoice' AND target_key = '" + richDeriveID(11) + "'"
			steps = append(steps,
				richDeriveStep{Name: "no reference to the one merged away", SQL: held, Want: []string{"0"}},
				richDeriveStep{Name: "the references", SQL: "CREATE TABLE held AS SELECT id, page_id, target_table, target_key, role FROM page_references"},
				richDeriveStep{Name: "each page written again", SQL: "UPDATE page SET body = body, aside = aside"},
				richDeriveStep{Name: "keeps its references", SQL: "SELECT (SELECT count(*) FROM held) - (SELECT count(*) FROM held JOIN page_references USING (id, page_id, target_table, target_key, role)), (SELECT count(*) FROM page_references) - (SELECT count(*) FROM held)", Want: []string{"0 0"}},
			)
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "merge", "create.sql"), []byte(create))
			writeJSON(t, filepath.Join(dir, "merge", "script.json"), steps)
			runRichDeriveScripts(t, dialect, dir)
		})
	}
}

// TestMergeDocKeysOfEachType merges a row of a text key and one of an
// integer key, which a document writes one way.
func TestMergeDocKeysOfEachType(t *testing.T) {
	for _, dialect := range []Dialect{Postgres, SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			create, err := CreateSQL(richDeriveModel(t, dialect, nil))
			if err != nil {
				t.Fatal(err)
			}
			body := richDeriveDoc(richDeriveLink("Topic", "it's"), richDeriveMention("Release", "7"), richDeriveLink("Release", "007"), richDeriveMention("Topic", "It's"), richDeriveMention("Release", "70"), richDeriveMention("Release", "seven"), richDeriveMention("Release", ""))
			steps := append([]richDeriveStep{{Name: "create", File: "create.sql"}}, richDeriveSeed()...)
			steps = append(steps, richDeriveStep{Name: "a page", SQL: fmt.Sprintf(`INSERT INTO page (id, title, owner, body) VALUES ('%s', 'p', '%s', %s)`, richDeriveID(3), richDeriveID(99), body)})
			steps = append(steps, mergeDocMerge(dialect, mergeDocPlan(t, dialect, richDeriveFixture, "Topic"), "it's", "intro", "")...)
			steps = append(steps, mergeDocMerge(dialect, mergeDocPlan(t, dialect, richDeriveFixture, "Release"), "7", "9007199254740991", "")...)

			// Keys that a pattern and a replacement would read as more than
			// their characters.
			odd, plain, even := `C++ (a.b)|[x]*\1 "é" $1 ?1`, `C++ (aXb)|[x]*\1 "é" $1 ?1`, `\1\2 & "ok" \\ {n} $2`
			topic := func(slug string) richDeriveStep {
				return richDeriveStep{Name: "topic " + slug, SQL: "INSERT INTO topic (slug, title) VALUES (" + sqlutil.QuoteLiteral(slug) + ", 't')"}
			}
			steps = append(steps, topic(odd), topic(plain), topic(even), richDeriveStep{Name: "a page of odd keys", SQL: fmt.Sprintf(`INSERT INTO page (id, title, owner, body) VALUES ('%s', 'odd', '%s', %s)`, richDeriveID(4), richDeriveID(99),
				richDeriveDoc(richDeriveLink("Topic", odd), richDeriveMention("Topic", plain), richDeriveMention("Topic", odd)))})
			steps = append(steps, mergeDocMerge(dialect, mergeDocPlan(t, dialect, richDeriveFixture, "Topic"), odd, even, "")...)
			oddWant := richDeriveDoc(richDeriveLink("Topic", even), richDeriveMention("Topic", plain), richDeriveMention("Topic", even))
			want := richDeriveDoc(richDeriveLink("Topic", "intro"), richDeriveMention("Release", "9007199254740991"), richDeriveLink("Release", "9007199254740991"), richDeriveMention("Topic", "It's"), richDeriveMention("Release", "70"), richDeriveMention("Release", "seven"), richDeriveMention("Release", ""))
			read := func(want string) string {
				if dialect == Postgres {
					return "SELECT count(*) FROM page WHERE body = " + want
				}
				return "SELECT count(*) FROM page WHERE json(body) = json(" + want + ")"
			}
			steps = append(steps,
				richDeriveStep{Name: "the document", SQL: read(want), Want: []string{"1"}},
				richDeriveStep{Name: "the document of odd keys", SQL: read(oddWant), Want: []string{"1"}},
				richDeriveStep{Name: "its references", SQL: heldBy(3, false), Want: richDeriveRows("Release 9007199254740991", "Topic intro")})
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "keys", "create.sql"), []byte(create))
			writeJSON(t, filepath.Join(dir, "keys", "script.json"), steps)
			runRichDeriveScripts(t, dialect, dir)
		})
	}
}

// TestMergeDocOfTheTableItself merges a page into another, of a table whose
// documents point at its own rows.
func TestMergeDocOfTheTableItself(t *testing.T) {
	for _, dialect := range []Dialect{Postgres, SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			create, err := CreateSQL(richDeriveModel(t, dialect, nil))
			if err != nil {
				t.Fatal(err)
			}
			page := func(n int, nodes ...string) richDeriveStep {
				return richDeriveStep{Name: fmt.Sprintf("page %d", n), SQL: fmt.Sprintf(`UPDATE page SET body = %s WHERE id = '%s'`, richDeriveDoc(nodes...), richDeriveID(n))}
			}
			steps := append([]richDeriveStep{{Name: "create", File: "create.sql"}}, richDeriveSeed()...)
			steps = append(steps,
				richDeriveStep{Name: "a third page", SQL: fmt.Sprintf(`INSERT INTO page (id, title, owner) VALUES ('%s', 'three', '%s')`, richDeriveID(3), richDeriveID(99))},
				page(1, richDeriveLink("Page", richDeriveWire(1)), richDeriveLink("Page", richDeriveWire(2))),
				page(2, richDeriveLink("Page", richDeriveWire(1))),
				page(3, richDeriveLink("Page", richDeriveWire(1)), richDeriveLink("Page", richDeriveWire(2))),
				richDeriveStep{Name: "an app's", SQL: fmt.Sprintf(`INSERT INTO page_references (page_id, target_table, target_key, role) VALUES ('%s', 'Page', '%s', 'see')`, richDeriveID(3), richDeriveID(1))},
			)
			steps = append(steps, mergeDocMerge(dialect, mergeDocPlan(t, dialect, richDeriveFixture, "Page"), richDeriveID(1), richDeriveID(2), "")...)
			text := "body::text"
			if dialect == SQLite {
				text = "body"
			}
			has := func(n int) string {
				return fmt.Sprintf("SELECT CASE WHEN %[1]s LIKE '%%%[2]s%%' THEN 'one' ELSE '' END, CASE WHEN %[1]s LIKE '%%%[3]s%%' THEN 'two' ELSE '' END FROM page WHERE id = '%[4]s'", text, richDeriveWire(1), richDeriveWire(2), richDeriveID(n))
			}
			steps = append(steps,
				richDeriveStep{Name: "the page merged away as it was", SQL: has(1), Want: []string{"one two"}},
				richDeriveStep{Name: "the page that stays names itself", SQL: has(2), Want: []string{" two"}},
				richDeriveStep{Name: "and refers to itself", SQL: heldBy(2, false), Want: richDeriveRows("Page " + richDeriveID(2))},
				richDeriveStep{Name: "a page that named both names one", SQL: has(3), Want: []string{" two"}},
				richDeriveStep{Name: "with one reference", SQL: heldBy(3, false), Want: richDeriveRows("Page " + richDeriveID(2))},
				richDeriveStep{Name: "and the app's moved", SQL: heldBy(3, true), Want: richDeriveRows("Page " + richDeriveID(2))},
				richDeriveStep{Name: "the page merged away holds none", SQL: heldBy(1, false), Want: []string{}},
			)
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "self", "create.sql"), []byte(create))
			writeJSON(t, filepath.Join(dir, "self", "script.json"), steps)
			runRichDeriveScripts(t, dialect, dir)
		})
	}
}

// TestMergeDocMentions merges a person into another and holds the merge to
// telling nobody of it, on both databases: the rows of the @mentions
// sub-table are the other's before the documents change. It also holds what
// the documents' statement stamps, and that a table's drafted fields are not
// its to write.
func TestMergeDocMentions(t *testing.T) {
	const fixture = "fixture-merge-doc-db"
	from, into, writer, merger := richDeriveID(11), richDeriveID(12), richDeriveID(21), richDeriveID(22)
	for _, dialect := range []Dialect{Postgres, SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			schema, err := loader.LoadService(filepath.Join(sqlgenFixtures, fixture))
			if err != nil {
				t.Fatal(err)
			}
			model, err := BuildModel(schema, sqlgen.Options{SchemaName: fixture}, dialect)
			if err != nil {
				t.Fatal(err)
			}
			create, err := CreateSQL(model)
			if err != nil {
				t.Fatal(err)
			}
			person := func(id, email string) string { return fmt.Sprintf("('%s', '%s', '%s')", id, email, email) }
			page := func(n int, nodes ...string) richDeriveStep {
				return richDeriveStep{Name: fmt.Sprintf("page %d", n), SQL: fmt.Sprintf(`INSERT INTO page (id, title, owner, created_by, updated_at, body) VALUES ('%s', 'p%d', '%s', '%s', '2026-01-01T00:00:00Z', %s)`,
					richDeriveID(n), n, writer, writer, richDeriveDoc(nodes...))}
			}
			write := func(n int, nodes ...string) richDeriveStep {
				return richDeriveStep{Name: fmt.Sprintf("page %d again", n), SQL: fmt.Sprintf("UPDATE page SET body = %s WHERE id = '%s'", richDeriveDoc(nodes...), richDeriveID(n))}
			}
			one, two := richDeriveMention("Person", from), richDeriveMention("Person", richDeriveWire(12))
			held := func(n int) string {
				return fmt.Sprintf("SELECT person, CASE WHEN removed_at IS NULL THEN 'held' ELSE 'out' END FROM page_mentioned_people WHERE page_id = '%s' ORDER BY person", richDeriveID(n))
			}
			steps := []richDeriveStep{
				{Name: "create", File: "create.sql"},
				{Name: "the people", SQL: "INSERT INTO person (id, email, name) VALUES " + strings.Join([]string{person(from, "a@a.example"), person(into, "b@a.example"), person(writer, "c@a.example"), person(merger, "d@a.example")}, ", ")},
				page(1, one), page(2, one, two), page(3, one, two), page(4, one, two), page(5, one, two), page(6, two),
				// One mention of the two is taken out, or both.
				write(3, two), write(4, one), write(5, richDeriveMention("Topic", "none")),
				{Name: "a board", SQL: fmt.Sprintf(`INSERT INTO board (id, title, owner, created_by, updated_at, status, body, notes) VALUES ('%s', 'b', '%s', '%s', '2026-01-01T00:00:00Z', 'open', %s, %s)`, richDeriveID(31), writer, writer, richDeriveDoc(one), richDeriveDoc(one))},
				{Name: "whom the writes told", SQL: "SELECT count(*) FROM page_mentions_queue", Want: []string{"6"}},
				{Name: "no more to tell", SQL: "DELETE FROM page_mentions_queue"},
				{Name: "the times", SQL: "CREATE TABLE times AS SELECT page_id, person, mentioned_at FROM page_mentioned_people"},
			}
			steps = append(steps, mergeDocMerge(dialect, mergeDocPlan(t, dialect, fixture, "Person"), from, into, merger)...)
			steps = append(steps,
				richDeriveStep{Name: "the merge tells nobody", SQL: "SELECT count(*) FROM page_mentions_queue", Want: []string{"0"}},
				richDeriveStep{Name: "one that named the person merged away", SQL: held(1), Want: richDeriveRows(into + " held")},
				richDeriveStep{Name: "one that named both", SQL: held(2), Want: richDeriveRows(into + " held")},
				richDeriveStep{Name: "one that named the one who stays", SQL: held(3), Want: richDeriveRows(into + " held")},
				richDeriveStep{Name: "one that had taken out the one who stays", SQL: held(4), Want: richDeriveRows(into + " held")},
				richDeriveStep{Name: "one that had taken out both", SQL: held(5), Want: richDeriveRows(into + " out")},
				richDeriveStep{Name: "one that never named the person", SQL: held(6), Want: richDeriveRows(into + " held")},
				richDeriveStep{Name: "their references", SQL: "SELECT count(*), count(DISTINCT target_key) FROM page_references WHERE target_table = 'Person' AND role = '@document'", Want: []string{"5 1"}},
				richDeriveStep{Name: "who wrote the documents changed", SQL: fmt.Sprintf("SELECT title FROM page WHERE updated_by = '%s' AND updated_at > '2026-06-01T00:00:00Z' ORDER BY title", merger), Want: richDeriveRows("p1", "p2", "p4")},
				richDeriveStep{Name: "the board's notes alone", SQL: fmt.Sprintf("SELECT CASE WHEN body = %s THEN 'as it was' ELSE 'written' END, CASE WHEN notes = %s THEN 'as it was' ELSE 'written' END FROM board", richDeriveDoc(one), richDeriveDoc(one)), Want: []string{"as it was written"}},
				write(5, two),
				richDeriveStep{Name: "a mention put back soon tells nobody", SQL: "SELECT count(*) FROM page_mentions_queue", Want: []string{"0"}},
			)
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "mentions", "create.sql"), []byte(create))
			writeJSON(t, filepath.Join(dir, "mentions", "script.json"), steps)
			runRichDeriveScripts(t, dialect, dir)
		})
	}
}

// TestMergeDocBase62 holds the SQL that writes a UUID's short form to the
// one that reads it, and to the runtimes' own.
func TestMergeDocBase62(t *testing.T) {
	want := map[string]string{"00000000-0000-0000-0000-000000000000": "0", "00000000-0000-0000-0000-00000000003d": "z", "00000000-0000-0000-0000-00000000003e": "10"}
	most := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))
	for _, n := range []*big.Int{most, new(big.Int).Lsh(big.NewInt(1), 32), new(big.Int).Lsh(big.NewInt(1), 64), new(big.Int).Lsh(big.NewInt(1), 96), new(big.Int).Rsh(most, 1), new(big.Int).Rsh(most, 33)} {
		hex := fmt.Sprintf("%032x", n)
		want[strings.Join([]string{hex[:8], hex[8:12], hex[12:16], hex[16:20], hex[20:]}, "-")] = strings.Map(func(r rune) rune {
			switch {
			case r >= 'a' && r <= 'z':
				return r - 'a' + 'A'
			case r >= 'A' && r <= 'Z':
				return r - 'A' + 'a'
			}
			return r
		}, n.Text(62))
	}
	for n := range 40 {
		want[richDeriveID(n*n*n)] = richDeriveWire(n * n * n)
	}
	for _, dialect := range []Dialect{Postgres, SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			var steps []richDeriveStep
			for uuid, wire := range want {
				sql := sqlutil.PostgresBase62FromUUID(sqlutil.QuoteLiteral(uuid) + "::uuid")
				if dialect == SQLite {
					sql = sqlutil.SQLiteBase62FromUUID(sqlutil.QuoteLiteral(uuid))
				}
				steps = append(steps, richDeriveStep{Name: uuid, SQL: sql, Want: []string{wire}})
			}
			dir := t.TempDir()
			writeJSON(t, filepath.Join(dir, "base62", "script.json"), steps)
			runRichDeriveScripts(t, dialect, dir)
		})
	}
}
