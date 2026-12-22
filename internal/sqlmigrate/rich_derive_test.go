package sqlmigrate

import (
	"encoding/json"
	"fmt"
	"math/big"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/tenancy"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// The references a table's documents hold (#1348), which a trigger keeps in
// the table's references sub-table, on both databases.

// richDeriveID is the n-th id of the tests, as a database holds it.
func richDeriveID(n int) string { return fmt.Sprintf("a0000000-0000-4000-8000-%012d", n) }

// richDeriveWire is richDeriveID in base62, as an API writes it (D79).
func richDeriveWire(n int) string {
	number, _ := new(big.Int).SetString(strings.ReplaceAll(richDeriveID(n), "-", ""), 16)
	// Text writes the digits 0-9, a-z, A-Z, and a UUID's are 0-9, A-Z, a-z.
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case r >= 'A' && r <= 'Z':
			return r - 'A' + 'a'
		}
		return r
	}, number.Text(62))
}

// richDeriveDoc is a document whose one paragraph holds nodes, as a SQL
// literal; a node of blocks follows it.
func richDeriveDoc(nodes ...string) string {
	return sqlutil.QuoteLiteral(`{"type":"doc","content":[{"type":"paragraph","content":[` + strings.Join(nodes, ",") + `]}]}`)
}

func richDeriveLink(table, key string) string {
	return fmt.Sprintf(`{"type":"text","text":"a link","marks":[{"type":"bold"},{"type":"rowLink","attrs":{"table":%q,"key":%q}}]}`, table, key)
}

func richDeriveMention(table, key string) string {
	return fmt.Sprintf(`{"type":"mention","attrs":{"table":%q,"key":%q}}`, table, key)
}

// heldBy selects the references holder holds, or with added those an app
// added, in order.
func heldBy(holder int, added bool) string {
	role := "= '@document'"
	if added {
		role = "<> '@document'"
	}
	return fmt.Sprintf("SELECT target_table, target_key FROM page_references WHERE page_id = '%s' AND role %s ORDER BY 1, 2", richDeriveID(holder), role)
}

func richDeriveRows(rows ...string) []string { return append([]string{}, rows...) }

// richDeriveSeed are the rows the tests' documents point at: pages 1 and 2,
// invoices 11 and 12, a topic, a release and a vault.
func richDeriveSeed() []richDeriveStep {
	owner := richDeriveID(99)
	return []richDeriveStep{
		{Name: "the pages", SQL: fmt.Sprintf(`INSERT INTO page (id, title, owner) VALUES ('%s', 'one', '%s'), ('%s', 'two', '%s')`, richDeriveID(1), owner, richDeriveID(2), owner)},
		{Name: "the invoices", SQL: fmt.Sprintf(`INSERT INTO invoice (id, number) VALUES ('%s', 'I-1'), ('%s', 'I-2')`, richDeriveID(11), richDeriveID(12))},
		{Name: "the topic", SQL: `INSERT INTO topic (slug, title) VALUES ('intro', 'Intro'), ('it''s', 'Quoted')`},
		{Name: "the release", SQL: `INSERT INTO release (number, title) VALUES (7, 'Seven'), (9007199254740991, 'Last')`},
		{Name: "the vault", SQL: fmt.Sprintf(`INSERT INTO vault (id, title) VALUES ('%s', 'Vault')`, richDeriveID(21))},
	}
}

// TestRichDeriveReferences writes documents by plain SQL and reads the
// references the trigger keeps, on both databases.
func TestRichDeriveReferences(t *testing.T) {
	page := func(n int, body string) string {
		return fmt.Sprintf(`INSERT INTO page (id, title, owner, body) VALUES ('%s', 'p', '%s', %s)`, richDeriveID(n), richDeriveID(99), body)
	}
	set := func(n int, assign string) string {
		return fmt.Sprintf(`UPDATE page SET %s WHERE id = '%s'`, assign, richDeriveID(n))
	}
	invoiceBlock := func(attrs string) string {
		return sqlutil.QuoteLiteral(`{"type":"doc","content":[{"type":"blockquote","content":[{"type":"InvoiceCard","attrs":` + attrs + `}]}]}`)
	}
	upper := strings.ToUpper(richDeriveID(2))
	steps := append(richDeriveSeed(), []richDeriveStep{
		{Name: "an insert", SQL: page(3, richDeriveDoc(
			richDeriveLink("Page", richDeriveWire(1)), richDeriveMention("Page", upper), richDeriveMention("Page", richDeriveID(2)),
			richDeriveLink("Invoice", richDeriveWire(11)), richDeriveMention("Topic", "intro"), richDeriveMention("Topic", "it's"),
			richDeriveLink("Release", "7"), richDeriveLink("Release", "9007199254740991"),
			// A row that is gone, a table the declaration leaves out, one
			// that is none, and keys no key of its table can be.
			richDeriveLink("Page", richDeriveWire(404)), richDeriveMention("Vault", richDeriveWire(21)), richDeriveMention("page", richDeriveWire(1)), richDeriveMention("Nothing", "x"),
			richDeriveMention("Page", "no key"), richDeriveMention("Release", "seven"), richDeriveMention("Release", "99999999999999999999999"), richDeriveMention("Topic", "")))},
		{Name: "an insert keeps each row that is there once", SQL: heldBy(3, false), Want: richDeriveRows(
			"Invoice "+richDeriveID(11), "Page "+richDeriveID(1), "Page "+richDeriveID(2), "Release 7", "Release 9007199254740991", "Topic intro", "Topic it's")},
		{Name: "who added them", SQL: "SELECT count(*) FROM page_references WHERE added_by IS NOT NULL OR added_at IS NULL", Want: []string{"0"}},

		// Beside those an app adds, whatever their role.
		{Name: "an app's", SQL: fmt.Sprintf(`INSERT INTO page_references (page_id, target_table, target_key, role) VALUES ('%[1]s', 'Page', '%[2]s', ''), ('%[1]s', 'Page', '%[2]s', 'see'), ('%[1]s', 'Invoice', '%[3]s', '')`, richDeriveID(3), richDeriveID(1), richDeriveID(12))},
		{Name: "the ids", SQL: "CREATE TABLE held AS SELECT id, added_at FROM page_references"},
		{Name: "a write that changes the text alone", SQL: set(3, "body = "+richDeriveDoc(`{"type":"text","text":"new words"}`,
			richDeriveMention("Release", "9007199254740991"), richDeriveMention("Release", "007"), richDeriveLink("Topic", "it's"), richDeriveLink("Topic", "intro"),
			richDeriveLink("Invoice", richDeriveID(11)), richDeriveLink("Page", upper), richDeriveLink("Page", richDeriveID(1))))},
		{Name: "it writes no reference", SQL: "SELECT count(*), (SELECT count(*) FROM page_references) FROM held JOIN page_references USING (id, added_at)", Want: []string{"10 10"}},
		{Name: "a write that sets no document", SQL: set(3, "title = 'renamed', deleted_at = '2026-01-01T00:00:00Z'")},
		{Name: "a soft delete keeps them", SQL: "SELECT count(*) FROM page_references", Want: []string{"10"}},
		{Name: "a restore", SQL: set(3, "deleted_at = NULL")},

		{Name: "a link removed and one made", SQL: set(3, "body = "+richDeriveDoc(richDeriveLink("Page", richDeriveWire(1)), richDeriveLink("Invoice", richDeriveWire(12))))},
		{Name: "the document's", SQL: heldBy(3, false), Want: richDeriveRows("Invoice "+richDeriveID(12), "Page "+richDeriveID(1))},
		{Name: "the app's", SQL: heldBy(3, true), Want: richDeriveRows("Invoice "+richDeriveID(12), "Page "+richDeriveID(1), "Page "+richDeriveID(1))},
		{Name: "a second document", SQL: set(3, "aside = "+richDeriveDoc(richDeriveLink("Topic", "intro"), richDeriveLink("Page", richDeriveWire(1))))},
		{Name: "both documents'", SQL: heldBy(3, false), Want: richDeriveRows("Invoice "+richDeriveID(12), "Page "+richDeriveID(1), "Topic intro")},
		{Name: "the first document gone", SQL: set(3, "body = NULL")},
		{Name: "the second's", SQL: heldBy(3, false), Want: richDeriveRows("Page "+richDeriveID(1), "Topic intro")},
		{Name: "no document", SQL: set(3, "aside = NULL")},
		{Name: "none", SQL: heldBy(3, false), Want: []string{}},
		{Name: "the app's still", SQL: heldBy(3, true), Want: richDeriveRows("Invoice "+richDeriveID(12), "Page "+richDeriveID(1), "Page "+richDeriveID(1))},

		{Name: "a block's", SQL: set(3, "body = "+invoiceBlock(fmt.Sprintf(`{"invoice":%q,"replaces":%q,"vault":%q}`, richDeriveWire(11), richDeriveID(12), richDeriveID(21))))},
		{Name: "a block's references", SQL: heldBy(3, false), Want: richDeriveRows("Invoice "+richDeriveID(11), "Invoice "+richDeriveID(12))},
		{Name: "a block with less", SQL: set(3, "body = "+invoiceBlock(fmt.Sprintf(`{"invoice":%q,"replaces":null}`, richDeriveWire(11))))},
		{Name: "a block's one reference", SQL: heldBy(3, false), Want: richDeriveRows("Invoice " + richDeriveID(11))},

		// Of the rows it points at: a soft-deleted one is there, and a
		// deleted one takes its references with it, and tells the page.
		{Name: "an invoice soft deleted", SQL: fmt.Sprintf("UPDATE invoice SET deleted_at = '2026-01-01T00:00:00Z' WHERE id = '%s'", richDeriveID(11))},
		{Name: "written again", SQL: set(3, "body = body")},
		{Name: "the soft-deleted invoice", SQL: heldBy(3, false), Want: richDeriveRows("Invoice " + richDeriveID(11))},
		{Name: "an invoice deleted", SQL: fmt.Sprintf("DELETE FROM invoice WHERE id = '%s'", richDeriveID(11))},
		{Name: "no reference to it", SQL: heldBy(3, false), Want: []string{}},
		{Name: "the page is told", SQL: "SELECT holder_table, holder_key, target_table, target_key, role FROM reference_cleared_queue", Want: richDeriveRows("Page " + richDeriveID(3) + " Invoice " + richDeriveID(11) + " @document")},
		{Name: "the page written again", SQL: set(3, "body = body")},
		{Name: "still none", SQL: heldBy(3, false), Want: []string{}},
		{Name: "the invoice made again", SQL: fmt.Sprintf("INSERT INTO invoice (id, number) VALUES ('%s', 'I-1')", richDeriveID(11))},
		{Name: "not until the page's next write", SQL: heldBy(3, false), Want: []string{}},
		{Name: "the page's next write", SQL: set(3, "body = body")},
		{Name: "the invoice's again", SQL: heldBy(3, false), Want: richDeriveRows("Invoice " + richDeriveID(11))},

		{Name: "many at once", SQL: fmt.Sprintf(`INSERT INTO page (id, title, owner, body) SELECT id, title, owner, %s FROM (SELECT '%s' AS id, 'p' AS title, '%s' AS owner UNION ALL SELECT '%s', 'p', '%s') AS made`,
			richDeriveDoc(richDeriveLink("Topic", "intro")), richDeriveID(4), richDeriveID(99), richDeriveID(5), richDeriveID(99))},
		{Name: "each has its own", SQL: "SELECT count(*), count(DISTINCT page_id) FROM page_references WHERE target_table = 'Topic'", Want: []string{"2 2"}},
		{Name: "many updated", SQL: "UPDATE page SET body = NULL WHERE title = 'p'"},
		{Name: "each has none", SQL: "SELECT count(*) FROM page_references WHERE target_table = 'Topic'", Want: []string{"0"}},

		{Name: "a page of itself", SQL: page(6, richDeriveDoc(richDeriveLink("Page", richDeriveWire(6)), richDeriveLink("Page", richDeriveWire(1))))},
		{Name: "it points at itself", SQL: heldBy(6, false), Want: richDeriveRows("Page "+richDeriveID(1), "Page "+richDeriveID(6))},
		{Name: "the page deleted", SQL: fmt.Sprintf("DELETE FROM page WHERE id = '%s'", richDeriveID(6))},
		{Name: "its references with it", SQL: heldBy(6, false), Want: []string{}},

		{Name: "a table of its own", SQL: fmt.Sprintf(`INSERT INTO board (id, title, body) VALUES ('%s', 'b', %s)`, richDeriveID(31), richDeriveDoc(richDeriveLink("Page", richDeriveWire(1)), richDeriveLink("Invoice", richDeriveWire(12))))},
		{Name: "the board's", SQL: "SELECT target_table, target_key, role FROM board_references", Want: richDeriveRows("Page " + richDeriveID(1) + " @document")},
	}...)

	for _, dialect := range []Dialect{Postgres, SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			create, err := CreateSQL(richDeriveModel(t, dialect, nil))
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			steps := slices.Clone(steps)
			// Values no repository writes neither fail the write nor
			// leave a reference.
			for _, value := range richDeriveInvalid {
				if dialect == Postgres && !json.Valid([]byte(value)) {
					continue
				}
				steps = append(steps, richDeriveStep{Name: value, SQL: set(3, "body = "+sqlutil.QuoteLiteral(value))},
					richDeriveStep{Name: value, SQL: heldBy(3, false), Want: []string{}})
			}
			if dialect == Postgres {
				for i := range steps {
					steps[i].SQL = strings.ReplaceAll(steps[i].SQL, "SELECT id, title, owner, '", "SELECT id::uuid, title, owner::uuid, jsonb '")
				}
			}
			writeFile(t, filepath.Join(dir, "references", "create.sql"), []byte(create))
			writeJSON(t, filepath.Join(dir, "references", "script.json"), append([]richDeriveStep{{Name: "create", File: "create.sql"}}, steps...))
			runRichDeriveScripts(t, dialect, dir)
		})
	}
}

// TestRichDeriveReferencesOfEveryCase holds the SQL that finds a document's
// references to every case of derive.json, on both databases: each table a
// case names has a row for each key it names.
func TestRichDeriveReferencesOfEveryCase(t *testing.T) {
	for _, dialect := range []Dialect{Postgres, SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			bodyType := "JSONB"
			if dialect == SQLite {
				bodyType = "TEXT"
			}
			steps := []richDeriveStep{{Name: "the documents", SQL: "CREATE TABLE doc_page (n INTEGER, body " + bodyType + ")"}}
			tables := map[string]string{}
			rows := map[string]bool{}
			for _, c := range richDeriveCases(t) {
				for _, ref := range c.Refs {
					if tables[ref.Table] == "" {
						tables[ref.Table] = fmt.Sprintf("target_%d", len(tables))
						steps = append(steps, richDeriveStep{Name: ref.Table, SQL: "CREATE TABLE " + tables[ref.Table] + " (k TEXT PRIMARY KEY)"})
					}
					if row := ref.Table + " " + ref.Key; !rows[row] {
						rows[row] = true
						steps = append(steps, richDeriveStep{Name: row, SQL: "INSERT INTO " + tables[ref.Table] + " (k) VALUES (" + sqlutil.QuoteLiteral(ref.Key) + ")"})
					}
				}
			}
			for i, c := range richDeriveCases(t) {
				reads := sqlutil.DocumentRefs{Columns: []string{"body"}}
				for table, name := range tables {
					reads.Targets = append(reads.Targets, sqlutil.DocumentTarget{Type: table, Table: name, Key: "k", KeyType: "TEXT"})
				}
				var spec struct {
					RichText struct {
						Blocks []struct {
							Name string `json:"name"`
							Refs []ir.RichTextRef
						} `json:"blocks"`
					} `json:"x-rich-text"`
				}
				if err := json.Unmarshal(c.Spec, &spec); err != nil {
					t.Fatal(err)
				}
				for _, b := range spec.RichText.Blocks {
					for _, ref := range b.Refs {
						reads.Blocks = append(reads.Blocks, sqlutil.DocumentBlock{Block: b.Name, Attr: ref.Attr, Table: ref.Table})
					}
				}
				doc := "NULL"
				if len(c.Doc) > 0 {
					doc = sqlutil.QuoteLiteral(string(c.Doc))
				}
				sql := reads.PostgresSQL("doc_page", "h", "n", "")
				if dialect == SQLite {
					sql = reads.SQLiteSQL("doc_page", "h", "n", "")
				}
				want := []string{}
				for _, ref := range c.Refs {
					want = append(want, ref.Table+" "+ref.Key)
				}
				slices.Sort(want)
				steps = append(steps, richDeriveStep{Name: c.Name, SQL: fmt.Sprintf("INSERT INTO doc_page (n, body) VALUES (%d, %s)", i, doc)},
					richDeriveStep{Name: c.Name, SQL: fmt.Sprintf("SELECT refs.target || ' ' || refs.key AS ref FROM (%s) AS refs WHERE refs.holder = %d ORDER BY %s", sql, i, map[Dialect]string{Postgres: `(refs.target || ' ' || refs.key) COLLATE "C"`, SQLite: "1"}[dialect]), Want: want})
			}
			if len(rows) < 3 {
				t.Fatalf("derive.json names %d rows", len(rows))
			}
			dir := t.TempDir()
			writeJSON(t, filepath.Join(dir, "refs", "script.json"), steps)
			runRichDeriveScripts(t, dialect, dir)
		})
	}
}

// richDeriveTenant makes each table of the fixture a Workspace's.
func richDeriveTenant(schema *ir.Schema) {
	reg := registry.New(naming.Default())
	schema.Types["Workspace"] = &ir.TypeDef{Name: "Workspace", Role: ir.RoleDBTable, Tenant: &ir.TenantDef{}, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true, AutoGenerated: true},
		{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	schema.Tenancy = &ir.TenancyConfig{Table: "Workspace", DefaultScoped: true}
	tenancy.Expand(schema)
	if err := loader.HydrateScalars(schema, reg.Scalars()); err != nil {
		panic(err)
	}
}

// TestRichDeriveReferencesKeepToATenant: a document of one tenant's row
// that names a row of another's keeps no reference to it, whoever writes
// it: the role here is one no policy holds.
func TestRichDeriveReferencesKeepToATenant(t *testing.T) {
	const ours, theirs = "b0000000-0000-4000-8000-000000000001", "b0000000-0000-4000-8000-000000000002"
	insert := func(n int, tenant, body string) string {
		return fmt.Sprintf(`INSERT INTO page (id, tenant_id, title, owner, body) VALUES ('%s', '%s', 'p', '%s', %s)`, richDeriveID(n), tenant, richDeriveID(99), body)
	}
	steps := []richDeriveStep{
		{Name: "create", File: "create.sql"},
		{Name: "the tenants", SQL: fmt.Sprintf(`INSERT INTO workspace (id, name) VALUES ('%s', 'ours'), ('%s', 'theirs')`, ours, theirs)},
		{Name: "our page", SQL: insert(1, ours, "NULL")},
		{Name: "their page", SQL: insert(2, theirs, "NULL")},
		{Name: "a page that names both", SQL: insert(3, ours, richDeriveDoc(richDeriveLink("Page", richDeriveWire(1)), richDeriveLink("Page", richDeriveWire(2))))},
		{Name: "ours alone", SQL: "SELECT tenant_id, target_key FROM page_references", Want: richDeriveRows(ours + " " + richDeriveID(1))},
		{Name: "written again", SQL: "UPDATE page SET body = body"},
		{Name: "ours alone still", SQL: "SELECT tenant_id, target_key FROM page_references", Want: richDeriveRows(ours + " " + richDeriveID(1))},
		{Name: "the references gone", SQL: "DELETE FROM page_references"},
		{Name: "the backfill", SQL: ""},
		{Name: "the backfill's", SQL: "SELECT tenant_id, target_key FROM page_references", Want: richDeriveRows(ours + " " + richDeriveID(1))},
	}
	for _, dialect := range []Dialect{Postgres, SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			model := richDeriveModel(t, dialect, richDeriveTenant)
			create, err := CreateSQL(model)
			if err != nil {
				t.Fatal(err)
			}
			steps := slices.Clone(steps)
			for i := range steps {
				if steps[i].Name == "the backfill" {
					steps[i].SQL = richDeriveTrigger(t, model).Backfill
				}
			}
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "tenant", "create.sql"), []byte(create))
			writeJSON(t, filepath.Join(dir, "tenant", "script.json"), steps)
			runRichDeriveScripts(t, dialect, dir)
		})
	}
}

// richDeriveTrigger is the trigger of the pages' documents that holds the
// backfill.
func richDeriveTrigger(t *testing.T, model *Model) *Trigger {
	t.Helper()
	for _, trigger := range model.Triggers {
		if strings.HasPrefix(trigger.Name, "trg_page_references_document") && trigger.Backfill != "" {
			return trigger
		}
	}
	t.Fatal("the pages have no trigger that keeps their documents' references")
	return nil
}
