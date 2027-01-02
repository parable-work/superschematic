package verify

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// CheckRichText holds each RichText field and each @block class to what a
// document can carry (#1348). It runs before the loader expands them
// (richtext.Expand), which makes a @block class a JSON shape and its
// references strings, so what it reads is what the schema wrote. Each
// refusal names the fix.
func CheckRichText(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
	bases := codegen.BaseTypeNames(schema)
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		if td.Block != nil {
			checkBlock(schema, td, bases, r)
		}
		for _, fd := range td.Fields {
			if fd == nil {
				continue
			}
			if fd.RichText != nil {
				checkRichTextField(schema, td, fd, bases, r)
			}
			checkBlockUse(schema, td, fd, r)
		}
		checkRichTextProjection(schema, in, td, r)
	}
	checkRichTextNames(schema, r)
	return r
}

// checkRichTextNames refuses a definition whose name a types package takes
// for a document: the names that start with RichText, and the one a
// field's own rules are under, MemoBodyRichText.
func checkRichTextNames(schema *ir.Schema, r *Result) {
	taken := map[string]string{}
	for _, name := range sortedTypeNames(schema.Types) {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		for _, fd := range td.Fields {
			if fd != nil && fd.RichText != nil {
				taken[codegen.GoRichTextVar(td.Name, fd.Name)] = td.Name + "." + fd.Name
			}
		}
	}
	if len(taken) == 0 {
		return
	}
	check := func(name, owner string) {
		field, exact := taken[name]
		switch {
		case exact:
			r.errorOn(name, owner, "%s: the generated types keep the rules of %s's documents under this name; rename the definition", name, field)
		case strings.HasPrefix(name, "RichText"):
			r.errorOn(name, owner, "%s: %s has a RichText field, and its generated types name a document's parts RichText and what follows; rename the definition", name, schema.Name)
		}
	}
	for _, name := range sortedTypeNames(schema.Types) {
		if td := schema.Types[name]; td != nil {
			check(name, td.Owner)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(schema.Enums)) {
		check(name, "")
	}
	for _, name := range slices.Sorted(maps.Keys(schema.Unions)) {
		check(name, "")
	}
}

func checkRichTextField(schema *ir.Schema, td *ir.TypeDef, fd *ir.FieldDef, bases map[string]bool, r *Result) {
	owner := td.Name + "." + fd.Name
	refuse := func(what, why string) {
		r.typeError(td, "%s: a RichText field %s: %s", owner, what, why)
	}
	switch {
	case fd.TypeRef.IsArray || fd.TypeRef.IsMap:
		refuse("holds one document", "it is no list and no map; keep each document in a row of its own, of a table that relates to "+td.Name)
		return
	case fd.TypeRef.Name != ir.RichTextScalarName:
		refuse("has the type "+ir.RichTextScalarName, "its richText says what the document may hold, and its type is "+typeLabel(fd.TypeRef)+"; write typeRef: { name: "+ir.RichTextScalarName+" }")
		return
	}
	switch schema.Kind {
	case ir.SchemaKindDB:
		switch {
		case td.Block != nil:
			r.typeError(td, "%s: a block's attribute is no document; declare the block with @block({ content: \"blocks\" }), and it holds blocks of its own", owner)
			return
		case bases[td.Name]:
			// A base class's fields are checked on each table that extends
			// it, where they are copied.
		case !plainTable(td):
			refuse("is a field of a table whose rows the generated repositories write", td.Name+" is none; move the field to a plain table, and hold the row's key here")
			return
		}
	case ir.SchemaKindAPI:
	default:
		refuse("is a field of a DB table, or of an API's type that carries one", fmt.Sprintf("%s is a schema of kind %s; hold the document's text there, or the row's key", schema.Name, schema.Kind))
		return
	}
	if fd.Key {
		refuse("cannot be the @key", "a document names no row; give the table another key")
	}
	if fd.Unique {
		refuse("cannot be @unique", "two documents are compared by no index; drop @unique, or keep a field of its own that names the row")
	}
	if fd.SearchField {
		refuse("cannot be a @searchField", "the search column would hold its JSON; name it in the body of @searchable")
	}
	if fd.EncryptedAtRest || fd.Encrypted {
		refuse("cannot be Encrypted<T>", "the database reads a document for its text and its references; drop Encrypted, or hold the value as an Encrypted<string>")
	} else if fd.Secret {
		refuse("cannot be Secret<T>", "a document is for its readers to see; drop Secret, or hold the value as a Secret<string>")
	}
	if fd.JsonField {
		refuse("cannot be a JsonField<T>", "its column is JSON already; drop JsonField")
	}
	if fd.Relation != nil || fd.HasMany || fd.ManyToMany || fd.References != nil {
		refuse("is no relation", "the references of a document are in its blocks, its mentions and its links; drop the relation")
	}
	if fd.AutoGenerated {
		refuse("cannot be AutoGenerate<T>", "the database writes no document; drop AutoGenerate")
	}
	if fd.Default != nil || fd.PlatformDefault != "" {
		refuse("takes no Default<T, V>", "a row with no document holds null, so make the field optional; a page that starts from a template is written by the code that creates the row")
	}
	if fd.Any() {
		refuse("takes no Validate<T, C>", "a document has rules of its own, and its limits are 32 blocks deep and 20000 nodes; drop Validate")
	}
	for _, idx := range td.Indexes {
		if slices.Contains(idx.Reads(), fd.Name) && idx.Unique {
			refuse("cannot be a key of a unique index", "two documents are compared by no index; drop it from "+indexLabel(idx))
			break
		}
	}
	checkRichTextBlocks(schema, td, fd, owner, r)
}

// checkRichTextBlocks checks the blocks a field lists: each a @block class,
// listed once.
func checkRichTextBlocks(schema *ir.Schema, td *ir.TypeDef, fd *ir.FieldDef, owner string, r *Result) {
	seen := map[string]string{}
	for _, name := range fd.RichText.Blocks {
		folded := strings.ToLower(name)
		if first, twice := seen[folded]; twice {
			if first == name {
				r.typeError(td, "%s: RichText blocks lists %s twice; list it once", owner, name)
			} else {
				r.typeError(td, "%s: RichText blocks lists %s and %s, which a document's reader tells apart by case alone; rename one", owner, first, name)
			}
			continue
		}
		seen[folded] = name
		block := schema.Types[name]
		if schema.Kind != ir.SchemaKindDB && block == nil {
			// The database's, which the loader looks up as it expands the
			// field.
			continue
		}
		switch {
		case block == nil:
			r.typeError(td, "%s: RichText blocks names %s, which is no class of %s; a field's blocks are @block classes of its own service", owner, name, schema.Name)
		case block.Block == nil:
			r.typeError(td, "%s: RichText blocks names %s, which is no block; declare the class with @block({ content: \"none\" }) or @block({ content: \"blocks\" })", owner, name)
		}
	}
}

// checkBlock checks a @block class: its name, that it is nothing else, and
// its fields, the block's attributes.
func checkBlock(schema *ir.Schema, td *ir.TypeDef, bases map[string]bool, r *Result) {
	if schema.Kind != ir.SchemaKindDB {
		r.typeError(td, "@block on %s: a block is a class of the DB service whose tables hold it, and %s is a schema of kind %s; declare it there", td.Name, schema.Name, schema.Kind)
		return
	}
	fail := func(format string, args ...any) {
		r.typeError(td, "@block on %s: %s", td.Name, fmt.Sprintf(format, args...))
	}
	if content := td.Block.Content; content != ir.RichTextContentNone && content != ir.RichTextContentBlocks {
		fail("content is %q or %q; got %q", ir.RichTextContentNone, ir.RichTextContentBlocks, content)
	}
	if ir.IsRichTextNodeType(td.Name) {
		fail("every document has a node of the type %s, and a reader would take one for the other; rename the class", standardNodeType(td.Name))
	}
	if other := blockUsedAs(td); other != "" {
		fail("the class is %s too; a block is nothing else, so declare the block as a class of its own", other)
	}
	if bases[td.Name] {
		fail("another class extends it; a block is no base class, so put the fields they share in a class neither the block nor @block names")
	}
	for _, fd := range td.Fields {
		if fd != nil {
			checkBlockAttr(schema, td, fd, fail)
		}
	}
}

// standardNodeType is the node type name collides with, as a document
// spells it.
func standardNodeType(name string) string {
	for _, t := range ir.RichTextNodeTypes {
		if strings.EqualFold(t, name) {
			return t
		}
	}
	return name
}

// blockUsedAs says what else a @block class declares itself to be, or "".
func blockUsedAs(td *ir.TypeDef) string {
	switch {
	case td.Queue != nil:
		return "a @queue"
	case td.Projection != nil:
		return "a @projection"
	case td.Query != nil:
		return "a @query"
	case td.IsTrait:
		return "a trait"
	case td.SQLName != "":
		return "a @table"
	case td.Versioned || td.Optimistic:
		return "a table with a row version"
	case td.VersionGraph != nil || td.GraphMember != nil:
		return "part of a version graph"
	case td.Searchable != nil || td.RowReferences != nil || td.Attachments != nil || td.Audience != nil || len(td.Events) > 0 ||
		len(td.EnqueueOnChange) > 0 || td.NotifyChanges != nil || len(td.CalendarSources) > 0 || td.SeedRows != nil:
		return "a table with features of its own"
	case len(td.Indexes) > 0:
		return "a table with an @index"
	case len(td.StateMachines) > 0 || len(td.Fences) > 0:
		return "a table with rules on its writes"
	case len(td.Behaviors) > 0 || len(td.Bundles) > 0:
		return "a table with a behavior"
	case td.User != nil || td.UserRole != nil:
		return "part of the user model"
	case td.EnvVars:
		return "an @envVars class"
	case td.Role != ir.RoleDBTable && td.Role != ir.RoleEmbeddedStruct:
		return "of the role " + string(td.Role)
	}
	return ""
}

func checkBlockAttr(schema *ir.Schema, td *ir.TypeDef, fd *ir.FieldDef, fail func(string, ...any)) {
	attr := "attribute " + fd.Name
	switch {
	case fd.Name == "id":
		fail("%s is the block's own id, which every block has; rename the field", attr)
		return
	case fd.Key:
		fail("%s is a @key, and a block is no row; drop @key, since every block has an id of its own", attr)
		return
	case fd.RichText != nil:
		// The field's own refusal says what to do.
		return
	case fd.HasMany || fd.ManyToMany:
		fail("%s is a relation to many rows, and an attribute holds one key; use Relation<%s>, one block for each row, or a list of keys", attr, fd.TypeRef.Name)
		return
	case fd.IsForeignKey():
		fail("%s is a ForeignKey, and a block has no foreign key: the document keeps the reference when the row goes; use Relation<%s>", attr, fd.Relation.Type)
		return
	case fd.Relation != nil:
		checkBlockRef(schema, fd, attr, fail)
		return
	case fd.TypeRef.IsMap || fd.TypeRef.IsArrayOfArrays:
		fail("%s is %s; an attribute is a string, a number, a boolean, an enum or one list of those", attr, typeLabel(fd.TypeRef))
		return
	case fd.Unique || fd.SearchField || fd.AutoGenerated:
		fail("%s has a rule of a table's column (@unique, @searchField or AutoGenerate), and a block has no column; drop it", attr)
		return
	case fd.EncryptedAtRest || fd.Encrypted || fd.Secret:
		fail("%s is encrypted or secret, and a document holds its attributes in the clear; hold the value in a table, and the row's key here", attr)
		return
	case fd.Default != nil || fd.PlatformDefault != "":
		fail("%s has a default, which nothing would write into a document; make it optional, and let the code that draws the block choose", attr)
		return
	case fd.RequiredNull || fd.FileUpload != nil || fd.References != nil || fd.Runtime:
		fail("%s has a wrapper a document does not carry; hold a plain value", attr)
		return
	case fd.ValidatePrecision != nil || fd.ValidateScale != nil || fd.ValidateDimensions != nil:
		fail("%s has a rule JSON Schema has no word for (precision, scale or dimensions); use min and max", attr)
		return
	}
	if fd.ValidatePattern != "" && !corePatternRuns(fd.ValidatePattern) {
		fail("%s has the pattern %q, which the behaviors' core cannot run, so it could check no document; the core runs %s", attr, fd.ValidatePattern, corePatternSubset)
	}
	name := fd.TypeRef.Name
	if schema.Enums[name] != nil {
		return
	}
	if scalar := schema.Scalars[name]; scalar != nil {
		switch {
		case scalar.FileUpload != nil:
			fail("%s is a file upload; hold the key of an attachment", attr)
		case scalar.IsAnyJSON() || scalar.StructuredJSONType() != "" || scalar.LanguagePrimitive == ir.LanguageObject:
			fail("%s is %s, a JSON value no rule describes; declare a field for each part of it", attr, name)
		case scalar.Pattern != "" && !corePatternRuns(scalar.Pattern):
			fail("%s is %s, whose pattern the behaviors' core cannot run, so it could check no document; use a string", attr, name)
		}
		return
	}
	if _, primitive := blockAttrPrimitives[name]; primitive {
		return
	}
	fail("%s is %s; an attribute is a string, a number, a boolean, an enum or a list of those, so declare a field for each part of it", attr, typeLabel(fd.TypeRef))
}

// blockAttrPrimitives are the primitives' names in either form.
var blockAttrPrimitives = map[string]bool{
	"string": true, "String": true, "ID": true, "number": true, "Int": true, "Float": true, "boolean": true, "Boolean": true,
}

// checkBlockRef checks an attribute that names a row: a table of this
// service, named by one key.
func checkBlockRef(schema *ir.Schema, fd *ir.FieldDef, attr string, fail func(string, ...any)) {
	target := schema.Types[fd.TypeRef.Name]
	switch {
	case fd.TypeRef.IsArray || fd.TypeRef.IsMap:
		fail("%s is a relation to many rows, and an attribute holds one key; use Relation<%s>, one block for each row", attr, fd.TypeRef.Name)
	case target == nil:
		fail("%s refers to %s, which is no table of %s; hold the key as a string, or a table of this service that mirrors the row", attr, fd.TypeRef.Name, schema.Name)
	case target.Block != nil:
		fail("%s refers to %s, which is a block and no table; a block that holds blocks is @block({ content: \"blocks\" })", attr, fd.TypeRef.Name)
	case !plainTable(target):
		fail("%s refers to %s, which is no table of rows; refer to a table", attr, fd.TypeRef.Name)
	case keyCount(target) > 1:
		fail("%s refers to %s, whose key is %d fields, and an attribute holds one; give the table a key of one field", attr, fd.TypeRef.Name, keyCount(target))
	case fd.Relation.OnDelete != "":
		fail("%s has an onDelete, and a block has no foreign key: the reference stays in the document when the row goes; drop onDelete", attr)
	}
}

// checkBlockUse refuses a field, other than a RichText field's blocks,
// whose type is a @block class.
func checkBlockUse(schema *ir.Schema, td *ir.TypeDef, fd *ir.FieldDef, r *Result) {
	if fd.RichText != nil || td.Block != nil {
		return
	}
	target := schema.Types[fd.TypeRef.Name]
	if target == nil || target.Block == nil {
		return
	}
	r.fieldError(td, fd.Name, "%s.%s: %s is a @block class, which only the blocks of a RichText field name; declare a @jsonField class for a value of the field's own", td.Name, fd.Name, target.Name)
}

// checkRichTextProjection holds a @source view to its columns: a field that
// reads a RichText column is RichText, with the column's blocks or none
// named, and no other field is RichText by it.
func checkRichTextProjection(schema *ir.Schema, in Input, td *ir.TypeDef, r *Result) {
	if td.Source == nil {
		return
	}
	src, ok := resolveSourceType(schema, in, td.Source.Target)
	if !ok {
		return
	}
	for _, fd := range td.Fields {
		if fd == nil || fd.Virtual || fd.Computed != "" {
			continue
		}
		column := src.Field(fd.Name)
		switch {
		case column == nil:
		case column.RichText != nil && fd.RichText == nil:
			r.fieldError(td, fd.Name, "%s.%s reads %s.%s, a RichText column, and is %s; declare it RichText, so its readers and writers have the document's type and its checks", td.Name, fd.Name, td.Source.Target, fd.Name, typeLabel(fd.TypeRef))
		case column.RichText == nil && fd.RichText != nil:
			r.fieldError(td, fd.Name, "%s.%s is RichText and reads %s.%s, which is %s; declare the column RichText, or the view's field as the column's type", td.Name, fd.Name, td.Source.Target, fd.Name, typeLabel(column.TypeRef))
		case column.RichText != nil && len(fd.RichText.Blocks) > 0 && !sameNames(fd.RichText.Blocks, column.RichText.Blocks):
			r.fieldError(td, fd.Name, "%s.%s names blocks its column %s.%s does not; write RichText alone, and the field has its column's blocks", td.Name, fd.Name, td.Source.Target, fd.Name)
		}
	}
}

func sameNames(a, b []string) bool {
	set := func(names []string) map[string]bool {
		out := map[string]bool{}
		for _, n := range names {
			out[n] = true
		}
		return out
	}
	return maps.Equal(set(a), set(b))
}
