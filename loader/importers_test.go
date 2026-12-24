package loader

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

// importerLoad loads fixture-importer-api and its database.
func importerLoad(t *testing.T) (api, db *ir.Schema) {
	t.Helper()
	services := filepath.Join("..", "internal", "loader", "tsreader", "testdata", "services")
	api, err := LoadService(filepath.Join(services, "fixture-importer-api"))
	if err != nil {
		t.Fatalf("LoadService(fixture-importer-api): %v", err)
	}
	db, err = LoadService(filepath.Join(services, "fixture-importer-db"))
	if err != nil {
		t.Fatalf("LoadService(fixture-importer-db): %v", err)
	}
	return api, db
}

func importerSet(t *testing.T, api *ir.Schema, name string) *ir.OperationSet {
	t.Helper()
	for _, set := range api.Importers() {
		if set.Name == name {
			return set
		}
	}
	t.Fatalf("no importer %s", name)
	return nil
}

// TestImporterOperationsAreAdded: an @importer class gains the routes of an
// import, and holds the operations of a line beside them, where no route
// serves them (#820).
func TestImporterOperationsAreAdded(t *testing.T) {
	api, _ := importerLoad(t)
	set := importerSet(t, api, "ContactImports")

	routes := map[string]string{}
	for _, op := range set.Operations {
		routes[op.Name] = op.HTTPMethod + " " + op.RestPath
	}
	if want := map[string]string{
		"start":       "POST contact-imports",
		"list":        "GET contact-imports",
		"get":         "GET contact-imports/{id}",
		"cancel":      "POST contact-imports/{id}/cancel",
		"listLines":   "GET contact-imports/{runId}/lines",
		"exportLines": "GET contact-imports/{runId}/lines/export-lines",
	}; !reflect.DeepEqual(routes, want) {
		t.Errorf("the routes are %v; want %v", routes, want)
	}
	for _, op := range set.Operations {
		if table := op.TableOperation; table != nil && !slices.Equal(table.By, []string{"startedBy"}) {
			t.Errorf("%s reads the imports of anyone: by %v", op.Name, table.By)
		}
	}
	var rows []string
	for _, op := range set.Importer.Rows.Each() {
		rows = append(rows, op.Name)
	}
	slices.Sort(rows)
	if want := []string{"createRow", "findRow", "readRow", "updateRow"}; !slices.Equal(rows, want) {
		t.Errorf("a line runs %v; want %v", rows, want)
	}
	for name, want := range map[string][]string{
		"ContactImportsInput":     {"file: string", "columns?: string", "existing?: ImportExisting", "dryRun?: boolean"},
		"ContactImportsRowKey":    {"handle: string"},
		"ContactImportsCreateRow": {"handle: string", "name: string", "note?: string", "score?: number", "vip?: boolean", "kind?: ContactKind", "birthday?: Temporal.DateTime", "tags?: string[]", "about?: Generic.JSON", "teamId?: Identity.UUID", "status?: string"},
		// Neither its key nor its state: a line changes a row it found by
		// the one, and a transition changes the other.
		"ContactImportsChangeRow": {"name?: string", "note?: string", "score?: number", "vip?: boolean", "kind?: ContactKind", "birthday?: Temporal.DateTime", "tags?: string[]", "about?: Generic.JSON", "teamId?: Identity.UUID"},
	} {
		if got := batchOpFields(t, api, name); !slices.Equal(got, want) {
			t.Errorf("%s holds %q; want %q", name, got, want)
		}
	}
	for _, field := range api.Types["ContactImportsCreateRow"].Fields {
		if field.Name == "about" && field.RichText == nil {
			t.Error("a line's document is held to no rules")
		}
	}
	if members := importerSet(t, api, "MemberImports").Importer; members.Path != "member-imports" || members.Bucket != "fixture-importer-files" {
		t.Errorf("MemberImports is at %q, on the bucket %q", members.Path, members.Bucket)
	}
}

// TestImporterRefusals: an importer the build cannot serve is refused, with
// what to write instead.
func TestImporterRefusals(t *testing.T) {
	loaded, database := importerLoad(t)
	// As they were before the loader added the operations.
	for _, set := range loaded.Importers() {
		set.Operations, set.Importer.Rows = nil, nil
	}
	const contact = "ContactImports: @importer<Contact>"
	field := func(schema *ir.Schema, name, field string) *ir.FieldDef {
		for _, fd := range schema.Types[name].Fields {
			if fd.Name == field {
				return fd
			}
		}
		t.Fatalf("no %s.%s", name, field)
		return nil
	}
	importer := func(edit func(cfg *ir.ImporterConfig)) func(api, db *ir.Schema) {
		return func(api, _ *ir.Schema) { edit(importerSet(t, api, "ContactImports").Importer) }
	}
	class := func(edit func(set *ir.OperationSet)) func(api, db *ir.Schema) {
		return func(api, _ *ir.Schema) { edit(importerSet(t, api, "ContactImports")) }
	}
	adds := func(name string) func(api, db *ir.Schema) {
		return importer(func(cfg *ir.ImporterConfig) { cfg.Fields = append(cfg.Fields, name) })
	}
	for _, test := range []struct {
		name string
		edit func(api, db *ir.Schema)
		want []string
	}{
		{"as declared", func(_, _ *ir.Schema) {}, nil},
		{"a public class", class(func(set *ir.OperationSet) { set.Public, set.Permissions = true, nil }), []string{
			"ContactImports: an import acts as the person who started it, and @publicRoute admits a request from no one; write @auth or @requirePermission on the class"}},
		{"a class anyone may call", class(func(set *ir.OperationSet) { set.Permissions = nil }), []string{
			"ContactImports: an import acts as the person who started it; write @auth or @requirePermission on the class"}},
		{"a class a service may call", class(func(set *ir.OperationSet) {
			set.ServiceCallers = &ir.ServiceCallers{Mode: ir.ServiceCallersAllow}
		}), []string{"ContactImports: an import acts as the person who started it, and @allowService admits a service with none; take @allowService off the class"}},
		{"a class of tools", class(func(set *ir.OperationSet) { set.MCP = &ir.OperationSetMCP{} }), []string{
			"ContactImports: an @importer class takes no @mcp: its reads are tools, and a file is started by a person"}},
		{"no key", importer(func(cfg *ir.ImporterConfig) { cfg.Key = nil }), []string{
			"ContactImports: @importer names the key a line's row is found by, and the fields a file may set"}},
		{"a key no file gives", importer(func(cfg *ir.ImporterConfig) { cfg.Fields = cfg.Fields[1:] }), []string{
			contact + ": its key handle is none of its fields; a file gives each line's key, so add it to fields"}},
		{"a key two rows may share", importer(func(cfg *ir.ImporterConfig) { cfg.Key = []string{"name"} }), []string{
			contact + ": its key name is no unique field of Contact and no unique set of its fields; an import finds the one row a line is of by it, so declare @unique, or an @index with { unique: true }, on just those fields"}},
		{"a part of a key", func(api, _ *ir.Schema) {
			importerSet(t, api, "MemberImports").Importer.Key = []string{"externalId"}
		}, []string{"MemberImports: @importer<Member>: its key externalId is no unique field of Member and no unique set of its fields; an import finds the one row a line is of by it, so declare @unique, or an @index with { unique: true }, on just those fields"}},
		{"a field the table has not", adds("nickname"), []string{
			contact + ": nickname is no column of Contact a file may set"}},
		{"a relation", adds("team"), []string{
			contact + ": team is no column of Contact a file may set, which is a relation: a file gives its key, teamId"}},
		{"who made the row", adds("createdBy"), []string{
			contact + ": a file may not set createdBy, which is stamped by the server at a write"}},
		{"when it was changed", adds("updatedAt"), []string{
			contact + ": a file may not set updatedAt, which is stamped by the server at a write"}},
		{"the key the table generates", adds("id"), []string{
			contact + ": a file may not set id, which is the key Contact generates; match rows by a unique field of theirs"}},
		{"a secret", func(_, db *ir.Schema) { field(db, "Contact", "note").Secret = true }, []string{
			contact + ": a file may not set note, which is @secret"}},
		{"an encrypted field", func(_, db *ir.Schema) { field(db, "Contact", "note").EncryptedAtRest = true }, []string{
			contact + ": a file may not set note, which is encrypted"}},
		{"a tenant's table", func(_, db *ir.Schema) { db.Types["Contact"].TenantScoped = true }, []string{
			contact + ": Contact is @tenantScoped, and ImportRun, which keeps its imports, is not: mark the @imports classes @tenantScoped too, so that an import stays inside its tenant"}},
		{"too many lines", importer(func(cfg *ir.ImporterConfig) { cfg.MaxLines = ir.MaxImportMaxLines + 1 }), []string{
			"ContactImports: @importer names maxLines 10000001; it is from 1 to 10000000"}},
		{"no bucket", func(api, _ *ir.Schema) { api.Buckets = nil }, []string{
			contact + " keeps a file in a bucket until its lines are settled, and fixture-importer-api lists none; add a Bucket service to its buckets",
			"LabelImports: @importer<Label> keeps a file in a bucket until its lines are settled, and fixture-importer-api lists none; add a Bucket service to its buckets",
			"MemberImports: @importer<Member> keeps a file in a bucket until its lines are settled, and fixture-importer-api lists none; add a Bucket service to its buckets",
		}},
		{"a bucket of another API", importer(func(cfg *ir.ImporterConfig) { cfg.Bucket = "elsewhere" }), []string{
			contact + " names the bucket elsewhere, which is none of fixture-importer-api's buckets (fixture-importer-files)"}},
		{"two at one path", importer(func(cfg *ir.ImporterConfig) { cfg.Path = "label-imports" }), []string{
			"LabelImports: @importer<Label> and ContactImports are both routed at label-imports; give one another path"}},
		{"a type the API holds", func(api, _ *ir.Schema) { api.Types["ContactImportsInput"].Origin = "" }, []string{
			"ContactImports: @importer adds the type ContactImportsInput, and fixture-importer-api declares or imports one of that name; rename it"}},
		{"an operation of its own", class(func(set *ir.OperationSet) {
			set.Operations = []*ir.FieldDef{{Name: "extra"}}
		}), []string{"ContactImports: an @importer class has no members: the loader adds the routes that start, read and cancel an import"}},
	} {
		api, db := copyOf(t, loaded), copyOf(t, database)
		test.edit(api, db)
		var got []string
		for _, d := range verify.CheckImporters(api, verify.Input{Database: db}).Errors {
			got = append(got, d.Error())
		}
		slices.Sort(got)
		slices.Sort(test.want)
		if !slices.Equal(got, test.want) {
			t.Errorf("%s:\n got %q\nwant %q", test.name, got, test.want)
		}
	}
}

// TestImportsRefusals: the @imports classes of a database are one of each
// part.
func TestImportsRefusals(t *testing.T) {
	_, database := importerLoad(t)
	for _, test := range []struct {
		name string
		edit func(db *ir.Schema)
		want []string
	}{
		{"as declared", func(*ir.Schema) {}, nil},
		{"a part there is none of", func(db *ir.Schema) { db.Types["ImportRun"].Imports.Part = "files" }, []string{
			`ImportRun: @imports("files") names no part of an import; the parts are runs, lines, work`,
			`fixture-importer-db declares @imports("lines") and no @imports("runs"): declare a class for each part`}},
		{"a table for a queue", func(db *ir.Schema) { db.Types["ImportWork"].Queue = nil }, []string{
			`@imports("work") on ImportWork: the work part is a transactional queue; mark the class @queue() too`}},
		{"two of a part", func(db *ir.Schema) { db.Types["ImportLine"].Imports.Part = "runs" }, []string{
			`@imports("runs") marks ImportLine and ImportRun; a schema has one`,
			`fixture-importer-db declares @imports("runs") and no @imports("lines"): declare a class for each part`}},
		{"a tenant's lines of no tenant's import", func(db *ir.Schema) { db.Types["ImportLine"].TenantScoped = true }, []string{
			"ImportRun and ImportLine keep one import between them, and one of them is @tenantScoped: mark both, or neither"}},
		{"a tenant's work of no tenant's import", func(db *ir.Schema) { db.Types["ImportWork"].TenantScoped = true }, []string{
			"ImportRun and ImportWork keep one import between them, and one of them is @tenantScoped: mark both, or neither"}},
	} {
		db := copyOf(t, database)
		test.edit(db)
		var got []string
		for _, d := range verify.CheckImporters(db, verify.Input{}).Errors {
			got = append(got, strings.TrimPrefix(d.Error(), "src/contacts.schema.ts: "))
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("%s:\n got %q\nwant %q", test.name, got, test.want)
		}
	}
}

// TestImportsWorkerOfNoImporter: the build supplies the handler of a worker
// of the @imports("work") queue from its API's importers, so an API with
// none declares no such worker (#820).
func TestImportsWorkerOfNoImporter(t *testing.T) {
	api, db := importerLoad(t)
	api.OperationSets = slices.DeleteFunc(api.OperationSets, func(set *ir.OperationSet) bool { return set.Importer != nil })
	got := verify.Run(api, verify.Input{Database: db}).Err()
	const want = `worker RunImports of fixture-importer-api takes ImportWork, the @imports("work") queue of fixture-importer-db, whose handler the build supplies for an API's @importer classes, and fixture-importer-api declares none (#820); declare the worker in the API that does`
	if got == nil || !strings.Contains(got.Error(), want) {
		t.Errorf("got %v", got)
	}
}
