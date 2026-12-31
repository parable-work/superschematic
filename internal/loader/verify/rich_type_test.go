package verify

import (
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// richTypeSchema is a database with an invoice, a block that shows one, and
// a page with a RichText field that may hold the block (#1348).
func richTypeSchema() *ir.Schema {
	text := ir.TypeRef{Name: "string"}
	schema := ir.NewSchema("pages-db", ir.SchemaKindDB)
	schema.Scalars["Generic.JSON"] = &ir.ScalarDef{Name: "Generic.JSON", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"json_schema": "any"}}
	schema.Types["Invoice"] = &ir.TypeDef{Name: "Invoice", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: text, Key: true, Required: true},
	}}
	schema.Types["InvoiceCard"] = &ir.TypeDef{Name: "InvoiceCard", Role: ir.RoleDBTable, Block: &ir.BlockDef{Content: "none"}, Fields: []*ir.FieldDef{
		{Name: "invoice", TypeRef: ir.TypeRef{Name: "Invoice"}, Required: true, Relation: &ir.RelationDef{Type: "Invoice"}},
		{Name: "note", TypeRef: text},
	}}
	schema.Types["Page"] = &ir.TypeDef{Name: "Page", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: text, Key: true, Required: true},
		{Name: "body", TypeRef: ir.TypeRef{Name: "Generic.JSON"}, RichText: &ir.RichTextDef{Blocks: []string{"InvoiceCard"}}},
	}}
	return schema
}

// TestRichTypeRefusals: the schema loads as it is, and each change to it
// is refused with what to do instead.
func TestRichTypeRefusals(t *testing.T) {
	if r := CheckRichText(richTypeSchema(), Input{}); len(r.Errors) > 0 {
		t.Fatalf("the schema itself is refused: %v", r.Errors)
	}
	one, text := 1, "x"
	body := func(edit func(*ir.FieldDef)) func(*ir.Schema) {
		return func(s *ir.Schema) { edit(s.Types["Page"].Fields[1]) }
	}
	card := func(edit func(*ir.TypeDef)) func(*ir.Schema) {
		return func(s *ir.Schema) { edit(s.Types["InvoiceCard"]) }
	}
	note := func(edit func(*ir.FieldDef)) func(*ir.Schema) {
		return func(s *ir.Schema) { edit(s.Types["InvoiceCard"].Fields[1]) }
	}
	refersTo := func(name string) func(*ir.TypeDef) {
		return func(b *ir.TypeDef) {
			b.Fields[0].TypeRef.Name, b.Fields[0].Relation = name, &ir.RelationDef{Type: name}
		}
	}
	rename := func(name string) func(*ir.Schema) {
		return func(s *ir.Schema) {
			block := s.Types["InvoiceCard"]
			delete(s.Types, "InvoiceCard")
			block.Name = name
			s.Types[name] = block
			s.Types["Page"].Fields[1].RichText.Blocks = []string{name}
		}
	}
	for name, test := range map[string]struct {
		edit func(*ir.Schema)
		want string
	}{
		"a list":         {body(func(f *ir.FieldDef) { f.TypeRef.IsArray = true }), "it is no list and no map; keep each document in a row of its own"},
		"a map":          {body(func(f *ir.FieldDef) { f.TypeRef.IsMap = true }), "it is no list and no map"},
		"another type":   {body(func(f *ir.FieldDef) { f.TypeRef.Name = "string" }), "write typeRef: { name: Generic.JSON }"},
		"a key":          {body(func(f *ir.FieldDef) { f.Key = true }), "cannot be the @key: a document names no row; give the table another key"},
		"unique":         {body(func(f *ir.FieldDef) { f.Unique = true }), "drop @unique"},
		"a search field": {body(func(f *ir.FieldDef) { f.SearchField = true }), "name it in the body of @searchable"},
		"encrypted":      {body(func(f *ir.FieldDef) { f.EncryptedAtRest = true }), "drop Encrypted"},
		"secret":         {body(func(f *ir.FieldDef) { f.Secret = true }), "drop Secret"},
		"a default":      {body(func(f *ir.FieldDef) { f.Default = &text }), "make the field optional"},
		"validated":      {body(func(f *ir.FieldDef) { f.ValidateMaxLength = &one }), "drop Validate"},
		"a unique index": {func(s *ir.Schema) {
			s.Types["Page"].Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("body"), Unique: true}}
		}, "drop it from @index([\"body\"])"},
		"no plain table":   {func(s *ir.Schema) { s.Types["Page"].Role = ir.RoleEmbeddedStruct }, "move the field to a plain table"},
		"an unknown block": {body(func(f *ir.FieldDef) { f.RichText.Blocks = []string{"Nope"} }), "names Nope, which is no class of pages-db"},
		"a table as block": {body(func(f *ir.FieldDef) { f.RichText.Blocks = []string{"Invoice"} }), "names Invoice, which is no block; declare the class with @block"},
		"a block twice":    {body(func(f *ir.FieldDef) { f.RichText.Blocks = []string{"InvoiceCard", "InvoiceCard"} }), "lists InvoiceCard twice; list it once"},
		"blocks by case": {func(s *ir.Schema) {
			other := *s.Types["InvoiceCard"]
			other.Name = "Invoicecard"
			s.Types[other.Name] = &other
			s.Types["Page"].Fields[1].RichText.Blocks = []string{"InvoiceCard", "Invoicecard"}
		}, "by case alone; rename one"},

		"a standard block's name": {rename("Paragraph"), "every document has a node of the type paragraph"},
		"an inline node's name":   {rename("Mention"), "every document has a node of the type mention"},
		"a table's name":          {rename("Table"), "every document has a node of the type table"},
		"a table's part's name":   {rename("TableCell"), "every document has a node of the type tableCell"},
		"the name of columns":     {rename("Columns"), "every document has a node of the type columns"},
		"a name of the generator": {rename("RichTextCard"), "RichTextCard: pages-db has a RichText field"},
		"the field's rules' name": {rename("PageBodyRichText"), "keep the rules of Page.body's documents under this name"},
		"other content":           {card(func(b *ir.TypeDef) { b.Block.Content = "text" }), `content is "none" or "blocks"; got "text"`},
		"a block with a table":    {card(func(b *ir.TypeDef) { b.SQLName = "cards" }), "the class is a @table too"},
		"a block with an index":   {card(func(b *ir.TypeDef) { b.Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("note")}} }), "a table with an @index too"},
		"an attribute id":         {note(func(f *ir.FieldDef) { f.Name = "id" }), "rename the field"},
		"a key attribute":         {note(func(f *ir.FieldDef) { f.Key = true }), "drop @key"},
		"a map attribute":         {note(func(f *ir.FieldDef) { f.TypeRef.IsMap = true }), "an enum or one list of those"},
		"an encrypted attribute":  {note(func(f *ir.FieldDef) { f.EncryptedAtRest = true }), "hold the value in a table, and the row's key here"},
		"an attribute's default":  {note(func(f *ir.FieldDef) { f.Default = &text }), "make it optional"},
		"a precise attribute":     {note(func(f *ir.FieldDef) { f.ValidatePrecision = &one }), "use min and max"},
		"a JSON attribute":        {note(func(f *ir.FieldDef) { f.TypeRef.Name = "Generic.JSON" }), "declare a field for each part of it"},
		"an object attribute":     {note(func(f *ir.FieldDef) { f.TypeRef.Name = "Page" }), "declare a field for each part of it"},
		"a document attribute":    {note(func(f *ir.FieldDef) { f.TypeRef.Name = "Generic.JSON"; f.RichText = &ir.RichTextDef{} }), `declare the block with @block({ content: "blocks" })`},
		"many rows":               {card(func(b *ir.TypeDef) { b.Fields[0].TypeRef.IsArray = true }), "one block for each row"},
		"another service's table": {card(refersTo("Customer")), "refers to Customer, which is no table of pages-db"},
		"a reference to a block":  {card(refersTo("InvoiceCard")), "which is a block and no table"},
		"a plain ID with a key":   {card(func(b *ir.TypeDef) { b.Fields[0].TypeRef.Name = "Identity.UUID" }), "attribute invoice is a ForeignKey, and a block has no foreign key: the document keeps the reference when the row goes; use Relation<Invoice>"},
		"a reference with a rule": {card(func(b *ir.TypeDef) { b.Fields[0].Relation.OnDelete = "Cascade" }), "drop onDelete"},
		"a table of two keys": {func(s *ir.Schema) {
			invoice := s.Types["Invoice"]
			invoice.Fields = append(invoice.Fields, &ir.FieldDef{Name: "n", TypeRef: ir.TypeRef{Name: "string"}, Key: true})
		}, "whose key is 2 fields"},
		"a block as a field's type": {func(s *ir.Schema) {
			s.Types["Page"].Fields = append(s.Types["Page"].Fields, &ir.FieldDef{Name: "card", TypeRef: ir.TypeRef{Name: "InvoiceCard"}, JsonField: true})
		}, "Page.card: InvoiceCard is a @block class"},
		"a block in no database": {func(s *ir.Schema) { s.Kind = ir.SchemaKindGeneral }, "a block is a class of the DB service whose tables hold it"},
	} {
		t.Run(name, func(t *testing.T) {
			schema := richTypeSchema()
			test.edit(schema)
			r := CheckRichText(schema, Input{})
			if !hasError(r, test.want) {
				t.Errorf("want an error with %q, got %v", test.want, r.Errors)
			}
			for _, d := range r.Errors {
				if strings.Contains(d.Error(), "%!") {
					t.Errorf("a broken message: %v", d)
				}
			}
		})
	}
}

// TestRichTypeViewOfAColumn: a field of a @source view that reads a
// RichText column is RichText, with the column's blocks or none named.
func TestRichTypeViewOfAColumn(t *testing.T) {
	db := richTypeSchema()
	view := func(fd *ir.FieldDef) *Result {
		api := ir.NewSchema("pages-api", ir.SchemaKindAPI)
		api.Types["PageView"] = &ir.TypeDef{Name: "PageView", Role: ir.RoleAPIView, Source: &ir.SourceRef{Target: "pages-db.Page"}, Fields: []*ir.FieldDef{fd}}
		return CheckRichText(api, Input{ExternalTypes: map[string]*ir.TypeDef{"pages-db.Page": db.Types["Page"]}})
	}
	document := ir.TypeRef{Name: "Generic.JSON"}
	if r := view(&ir.FieldDef{Name: "body", TypeRef: document, RichText: &ir.RichTextDef{}}); len(r.Errors) > 0 {
		t.Errorf("a RichText view is refused: %v", r.Errors)
	}
	for want, fd := range map[string]*ir.FieldDef{
		"declare it RichText":             {Name: "body", TypeRef: document},
		"names blocks its column":         {Name: "body", TypeRef: document, RichText: &ir.RichTextDef{Blocks: []string{"Other"}}},
		"declare the column RichText, or": {Name: "id", TypeRef: document, RichText: &ir.RichTextDef{}},
	} {
		if r := view(fd); !hasError(r, want) {
			t.Errorf("want an error with %q, got %v", want, r.Errors)
		}
	}
}
