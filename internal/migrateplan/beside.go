package migrateplan

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/jsonreader"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/loader/schemafile"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// A runtime environment may publish types to the database a build's service
// stands in, and a published type may point at one of that service's tables
// (#1325): a to-one relation, an audience it inherits, a reference it holds.
// The planner is then given the service's documents and its recorded model
// beside the published ones. It reduces the types that are pointed at to
// what a read of their tables needs, loads them with the published ones as
// one schema, each marked with its service (ir.TypeDef.Borrowed), and plans
// what is the published service's alone.

// Beside is the compiled service of a Request, whose types the request's
// documents may point at (#1325).
type Beside struct {
	// Documents are every schema document of the service, as Documents are
	// the published one's.
	Documents []json.RawMessage `json:"documents"`
	// Model is the model the service's deploy recorded in the database, or
	// null where it has recorded none.
	Model json.RawMessage `json:"model"`
}

// BesideService is the compiled service whose types a plan's documents may
// point at (#1325): Request's Beside, read.
type BesideService struct {
	Documents []Source
	// Model is nil for a database the service has not been deployed to: an
	// error only when a document points at one of its types.
	Model *sqlmigrate.Model
}

// besideOf reads a request's beside.
func besideOf(req *Beside) (*BesideService, error) {
	if len(req.Documents) == 0 {
		return nil, errors.New("beside.documents holds no schema document: give every document of the compiled service, as format --to=json writes them")
	}
	service := &BesideService{Documents: make([]Source, len(req.Documents))}
	for i, doc := range req.Documents {
		service.Documents[i] = Source{Name: fmt.Sprintf("beside.documents[%d]", i), Data: doc}
	}
	switch trimmed := bytes.TrimSpace(req.Model); {
	case len(trimmed) == 0:
		return nil, errors.New("beside names no model: give the model the compiled service's database recorded, as superschematic-migrate status --model prints it, or null for one it has recorded none in")
	case string(trimmed) == "null":
	default:
		model, err := ReadModel(trimmed)
		if err != nil {
			return nil, fmt.Errorf("beside.model: %w", err)
		}
		service.Model = model
	}
	return service, nil
}

// compiledService is the compiled service a plan is made beside: its types
// with every field its tables store, and the model its deploy recorded.
type compiledService struct {
	name   string
	kind   ir.SchemaKind
	schema *ir.Schema
	model  *sqlmigrate.Model
	// tables are the types that have a table, a queue's apart.
	tables   map[string]bool
	registry *registry.Registry
}

// The compiled documents serve the load, the model checks and the layout.
// Only the current schema may reuse the DDL tables. A behavior baseline
// loads a different schema from its previous documents in the same request.
type besidePlan struct {
	dialect  sqlmigrate.Dialect
	compiled *compiledService
	schema   *ir.Schema
	tables   []*sqlmigrate.Table
}

func (env Env) forPlan(dialect sqlmigrate.Dialect) Env {
	if env.Beside != nil && (env.besidePlan == nil || env.besidePlan.dialect != dialect) {
		env.besidePlan = &besidePlan{dialect: dialect}
		env.Registry = env.registry()
	}
	return env
}

// compiled reads the service env is beside, for a plan in dialect. It is
// nil for a plan beside none.
func (env Env) compiled(dialect sqlmigrate.Dialect) (*compiledService, error) {
	if env.Beside == nil {
		return nil, nil
	}
	b := env.besidePlan
	if b != nil && b.dialect == dialect && b.compiled != nil {
		return b.compiled, nil
	}
	reg := env.registry()
	docs := make([]loader.SourcedDocument, len(env.Beside.Documents))
	for i, source := range env.Beside.Documents {
		doc, err := jsonreader.ReadWith(source.Data, source.Name, reg)
		if err != nil {
			return nil, fmt.Errorf("not a schema document: %w", err)
		}
		if doc.Name == "" || doc.Kind == "" {
			return nil, fmt.Errorf("%s: the document names no service (name) or no kind (kind); a plan beside a compiled service reads both from each of its documents, as format --to=json writes them", source.Name)
		}
		docs[i] = loader.SourcedDocument{Source: source.Name, Document: doc}
	}
	if len(docs) == 0 {
		return nil, errors.New("the compiled service has no schema document")
	}
	first := docs[0].Document
	for _, sourced := range docs {
		if name := sourced.Document.Name; name != first.Name {
			return nil, fmt.Errorf("%s is a document of %s, and %s of %s: types are published beside one compiled service, whose documents these are to be", docs[0].Source, first.Name, sourced.Source, name)
		}
	}
	if first.Kind == ir.SchemaKindGeneral || !hasDatabase(reg, string(first.Kind)) {
		return nil, fmt.Errorf("%s is of kind %s, which has no database: types are published beside a compiled DB service", first.Name, first.Kind)
	}
	schema, err := loader.StoredFields(docs, loader.WithRegistry(reg), loader.WithNaming(env.Naming))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", first.Name, err)
	}
	service := &compiledService{name: first.Name, kind: first.Kind, schema: schema, model: env.Beside.Model, tables: map[string]bool{}, registry: reg}
	bases := codegen.BaseTypeNames(schema)
	for name, td := range schema.Types {
		if td != nil && td.Role == ir.RoleDBTable && !td.JsonField && td.Queue == nil && !bases[name] {
			service.tables[name] = true
		}
	}
	if service.model != nil {
		if err := CheckModel(service.model, service.name, dialect); err != nil {
			return nil, fmt.Errorf("beside.model: %w", err)
		}
	}
	if b != nil && b.dialect == dialect {
		b.compiled = service
	}
	return service, nil
}

// pointer is a member that points at a compiled type: a published type's
// ("Record.page"), or one of a compiled type a published one points at.
type pointer struct {
	member string
	target string
}

// borrow finds what docs, the published service's documents, point at of the
// compiled service, and returns the documents with those types added to
// them, reduced, as a document of their own. It returns docs as they are
// when they point at none.
func (c *compiledService) borrow(docs []loader.SourcedDocument) ([]loader.SourcedDocument, error) {
	if name := docs[0].Document.Name; name == c.name {
		return nil, fmt.Errorf("beside holds the documents of %s, the service the plan is of: it takes those of the compiled service the types are published beside", name)
	}
	declared := map[string]string{}
	scalars := map[string]bool{}
	for _, sourced := range docs {
		for _, name := range slices.Sorted(maps.Keys(sourced.Document.Types)) {
			declared[name] = "type"
			if other := c.schema.Types[name]; other != nil {
				return nil, fmt.Errorf("%s: the type %s is also %s's, the compiled service's these types are published beside: give one of the two another name", sourced.Source, name, c.name)
			}
		}
		for name := range sourced.Document.Enums {
			declared[name] = "enum"
		}
		for name := range sourced.Document.Unions {
			declared[name] = "union"
		}
		for name := range sourced.Document.Scalars {
			scalars[name] = true
		}
	}
	if err := c.checkDocuments(docs, declared); err != nil {
		return nil, err
	}
	pointers, err := c.pointers(docs, declared)
	if err != nil || len(pointers) == 0 {
		return docs, err
	}
	reduced, err := c.reduce(pointers)
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(reduced.Enums)) {
		if kind := declared[name]; kind != "" {
			return nil, fmt.Errorf("the published %s %s has the name of an enum of %s that a type the published ones point at has a field of: give the published one another name", kind, name, c.name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(reduced.Unions)) {
		if kind := declared[name]; kind != "" {
			return nil, fmt.Errorf("the published %s %s has the name of a union of %s that a type the published ones point at has a field of: give the published one another name", kind, name, c.name)
		}
	}
	// The types load as the published schema's, which a scalar both
	// services declare is declared in once; a column it gives another type
	// than the compiled service's is found when the tables are checked.
	first := docs[0].Document
	reduced.Name, reduced.Kind = first.Name, first.Kind
	maps.DeleteFunc(reduced.Scalars, func(name string, _ *ir.ScalarDef) bool { return scalars[name] })
	return append(slices.Clone(docs), loader.SourcedDocument{Source: c.name, Document: reduced, Borrowed: c.name}), nil
}

// pointers are the members of the published documents that point at a type
// of the compiled service, in the documents' order and by name. One that
// names a type of it that no published type may point at is refused.
func (c *compiledService) pointers(docs []loader.SourcedDocument, declared map[string]string) ([]pointer, error) {
	var out []pointer
	point := func(member, name string) error {
		if name == "" || declared[name] != "" {
			return nil
		}
		switch {
		case c.tables[name]:
			out = append(out, pointer{member, name})
			return nil
		case c.schema.Types[name] != nil && c.schema.Types[name].Queue != nil:
			return fmt.Errorf("%s names %s, a queue of %s, the compiled service: a published type uses queues of its own service", member, name, c.name)
		case c.schema.Types[name] != nil:
			return fmt.Errorf("%s names %s, which is no table of %s, the compiled service: a published type points at a table's rows, and declares any other type it uses itself", member, name, c.name)
		case c.schema.Enums[name] != nil, c.schema.Unions[name] != nil:
			return fmt.Errorf("%s is of %s, an enum or a union of %s, the compiled service: a published type points at a table's rows, and declares any other type it uses itself", member, name, c.name)
		}
		return nil
	}
	for _, sourced := range docs {
		for _, typeName := range slices.Sorted(maps.Keys(sourced.Document.Types)) {
			td := sourced.Document.Types[typeName]
			if td == nil {
				continue
			}
			if err := c.checkHeritage(td, declared); err != nil {
				return nil, err
			}
			for _, fd := range td.Fields {
				if fd == nil {
					continue
				}
				member := td.Name + "." + fd.Name
				name := fd.TypeRef.Name
				if c.tables[name] && declared[name] == "" {
					if err := c.checkPointingField(td, fd); err != nil {
						return nil, err
					}
				}
				if err := point(member, name); err != nil {
					return nil, err
				}
				if fd.Relation != nil && fd.Relation.Type != name {
					if err := point(member, fd.Relation.Type); err != nil {
						return nil, err
					}
				}
			}
			if a := td.Audience; a != nil {
				if err := point(td.Name+"'s audience.links", a.Links); err != nil {
					return nil, err
				}
			}
			for _, queue := range queuesOf(td) {
				if name := queue.target; c.tables[name] && declared[name] == "" {
					return nil, fmt.Errorf("%s names %s, a table of %s, the compiled service: it takes a queue of its own service", queue.member, name, c.name)
				}
				if err := point(queue.member, queue.target); err != nil {
					return nil, err
				}
			}
			if m := td.Mentions; m != nil && declared[m.People] == "" && c.schema.Types[m.People] != nil {
				return nil, fmt.Errorf("%s's mentions.people names %s, a type of %s, the compiled service: the people a published document mentions are rows of its own service", td.Name, m.People, c.name)
			}
			if td.RowReferences != nil {
				for _, name := range td.RowReferences.Tables {
					if err := point(td.Name+".references", name); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return out, nil
}

// queuesOf are the queues td's declarations name.
func queuesOf(td *ir.TypeDef) []pointer {
	var out []pointer
	add := func(member, queue string) {
		if queue != "" {
			out = append(out, pointer{td.Name + "'s " + member, queue})
		}
	}
	if td.Audience != nil {
		add("audience.queue", td.Audience.Queue)
	}
	if td.RowReferences != nil {
		add("references.cleared", td.RowReferences.Cleared)
	}
	if a := td.Attachments; a != nil {
		add("attachments.released", a.Released)
		if a.Derivatives != nil {
			add("attachments.derivatives.queue", a.Derivatives.Queue)
		}
	}
	if td.Searchable != nil {
		add("searchable.queue", td.Searchable.Queue)
	}
	if td.Mentions != nil {
		add("mentions.queue", td.Mentions.Queue)
	}
	for _, change := range td.EnqueueOnChange {
		if change != nil {
			add("enqueueOnChange.queue", change.Queue)
		}
	}
	return out
}

// checkHeritage refuses a published type that is built on one of the
// compiled service's, or that is a view of its tables.
func (c *compiledService) checkHeritage(td *ir.TypeDef, declared map[string]string) error {
	of := func(name string) bool { return declared[name] == "" && c.schema.Types[name] != nil }
	if of(td.Extends) {
		return fmt.Errorf("%s extends %s, a type of %s, the compiled service: a published type is built on types of its own service", td.Name, td.Extends, c.name)
	}
	for _, trait := range td.Implements {
		if of(trait.Name) {
			return fmt.Errorf("%s implements %s, a type of %s, the compiled service: a published type is built on types of its own service", td.Name, trait.Name, c.name)
		}
	}
	if p := td.Projection; p != nil {
		reads := []string{p.Source}
		for _, join := range p.Joins {
			reads = append(reads, join.Type)
		}
		for _, name := range reads {
			if of(name) {
				return fmt.Errorf("the projection %s reads %s, a table of %s, the compiled service: a published view reads its own service's tables", td.Name, name, c.name)
			}
		}
	}
	return nil
}

// checkPointingField refuses a field that is typed by a compiled table and
// is no to-one relation to it: a list of its rows by a key they would hold,
// which would be a column of its table, and a value of its shape.
func (c *compiledService) checkPointingField(td *ir.TypeDef, fd *ir.FieldDef) error {
	switch name := fd.TypeRef.Name; {
	case fd.JsonField, fd.TypeRef.IsMap:
		return fmt.Errorf("%s.%s holds a value of the shape of %s, a table of %s, the compiled service: point at its rows with a to-one relation, or declare the shape", td.Name, fd.Name, name, c.name)
	case fd.TypeRef.IsArray && !fd.ManyToMany:
		return fmt.Errorf("%s.%s is a list of %s, a table of %s, the compiled service, whose rows would hold %s's key: a publish adds no column to another service's table; point at its rows with a to-one relation", td.Name, fd.Name, name, c.name, td.Name)
	}
	return nil
}

// reduce is the document of the types pointers point at, and of those they
// point at in turn through their own to-one relations, each reduced to what
// a read of its table needs: its key and stored fields, its audience, its
// soft delete, its version. What a type's behaviors own, its queues, its
// search, references, attachments, history, operations, raw SQL, seeds and
// graph are the compiled service's own to run. It refuses a table no
// caller of runtime mode could read, by the path that leads to it.
func (c *compiledService) reduce(pointers []pointer) (*schemafile.Document, error) {
	doc := &schemafile.Document{Name: c.name, Kind: c.kind, Scalars: map[string]*ir.ScalarDef{}, Types: map[string]*ir.TypeDef{}, Enums: map[string]*ir.EnumDef{}, Unions: map[string]*ir.UnionDef{}}
	queue := slices.Clone(pointers)
	for len(queue) > 0 {
		at := queue[0]
		queue = queue[1:]
		if doc.Types[at.target] != nil {
			continue
		}
		td := c.schema.Types[at.target]
		if c.tables[at.target] {
			if err := c.checkReadable(td, at.member); err != nil {
				return nil, err
			}
		}
		out, next := c.reduceType(doc, td)
		doc.Types[td.Name] = out
		for _, p := range next {
			p.member = at.member + " → " + p.member
			queue = append(queue, p)
		}
	}
	return doc, nil
}

// checkReadable refuses a table the runtime could not read, or could not
// hold a caller to: a @tenantScoped one, since a caller of runtime mode
// names no tenant, and one whose rows no single key names.
func (c *compiledService) checkReadable(td *ir.TypeDef, member string) error {
	if td.TenantScoped {
		return fmt.Errorf("%s points at %s, a type of %s that is @tenantScoped: a caller of a published type names no tenant, so none of its rows could be read", member, td.Name, c.name)
	}
	if c.model == nil {
		return fmt.Errorf("%s points at %s, a type of %s, and %s has recorded no model in this database; deploy it first", member, td.Name, c.name, c.name)
	}
	table := c.table(td)
	if table == nil {
		return fmt.Errorf("%s points at %s, a type of %s, and the model %s recorded in this database has no table %s: these are not the documents of the deployed version; deploy them first, or pass the deployed ones", member, td.Name, c.name, c.name, sqlutil.TableName(td))
	}
	key := sqlutil.KeyFieldOf(td)
	if key == nil || table.PrimaryKey == nil || len(table.PrimaryKey.Columns) != 1 || table.PrimaryKey.Columns[0] != sqlutil.ColumnNameIn(c.schema, key) {
		return fmt.Errorf("%s points at %s, a type of %s whose table %s has no key of one column that a field holds: no published row could name one of its rows", member, td.Name, c.name, table.Name)
	}
	return nil
}

// table is td's table as the compiled service's model records it, or nil.
func (c *compiledService) table(td *ir.TypeDef) *sqlmigrate.Table {
	if c.model == nil {
		return nil
	}
	name := sqlutil.TableName(td)
	for _, t := range c.model.Tables {
		if t.Name == name {
			return t
		}
	}
	return nil
}

// recordedColumn is the column of table named name, or nil.
func recordedColumn(table *sqlmigrate.Table, name string) *sqlmigrate.Column {
	for _, column := range table.Columns {
		if column.Name == name {
			return column
		}
	}
	return nil
}

// reduceType is td, a table or a shape a table's field holds, reduced, with
// what it points at in turn. The enums, unions and scalars its fields are
// of are added to doc.
func (c *compiledService) reduceType(doc *schemafile.Document, td *ir.TypeDef) (*ir.TypeDef, []pointer) {
	out := &ir.TypeDef{Name: td.Name, Role: td.Role, Kind: td.Kind, SQLName: td.SQLName, JsonField: td.JsonField}
	var next []pointer
	if a := td.Audience; a != nil {
		audience := *a
		audience.Queue, audience.SharePermission, audience.OperationLevels = "", "", nil
		out.Audience = &audience
		if a.Links != "" {
			next = append(next, pointer{td.Name + "'s audience.links", a.Links})
		}
	}
	if td.ShareLinks != nil {
		// The loader fills the class's fields, as it does for a build.
		out.ShareLinks = &ir.ShareLinksDef{}
		return out, next
	}
	if c.tables[td.Name] {
		// Each gives the table its version column.
		out.Optimistic = td.Optimistic || td.Versioned || len(td.TableBehaviors()) > 0 || len(td.Bundles) > 0
	}
	for _, fd := range td.Fields {
		if fd == nil || fd.Virtual || fd.Owned() || fd.Origin == ir.OriginAudit || td.Audience != nil && fd.Origin == ir.OriginAccess {
			continue
		}
		name := fd.TypeRef.Name
		relation := fd.Relation
		table := c.tables[name] && !fd.JsonField && !fd.TypeRef.IsMap
		if table && fd.TypeRef.IsArray {
			continue
		}
		if relation != nil && !table {
			// A scalar that holds a table's key.
			if c.tables[relation.Type] && !fd.TypeRef.IsArray {
				next = append(next, pointer{td.Name + "." + fd.Name, relation.Type})
			} else {
				relation = nil
			}
		}
		switch {
		case table:
			next = append(next, pointer{td.Name + "." + fd.Name, name})
		case c.schema.Types[name] != nil:
			next = append(next, pointer{td.Name + "." + fd.Name, name})
		case c.schema.Enums[name] != nil:
			enum := *c.schema.Enums[name]
			enum.Owner = ""
			doc.Enums[name] = &enum
		case c.schema.Unions[name] != nil:
			union := c.schema.Unions[name]
			doc.Unions[name] = union
			for _, member := range union.Types {
				if c.schema.Types[member] != nil {
					next = append(next, pointer{td.Name + "." + fd.Name, member})
				}
			}
		case c.schema.Scalars[name] != nil:
			doc.Scalars[name] = c.schema.Scalars[name]
		case name == "" || unicode.IsUpper(rune(name[0])):
			// No primitive ("string"), but a type of a service the compiled
			// one imports from, whose documents are not given: the field is
			// left out of the read.
			continue
		}
		field := &ir.FieldDef{
			Name: fd.Name, TypeRef: fd.TypeRef, Required: fd.Required, Key: fd.Key, AutoGenerated: fd.AutoGenerated,
			SQLName: fd.SQLName, Halfvec: fd.Halfvec, JsonField: fd.JsonField, ValueRules: fd.ValueRules,
			Secret: fd.Secret, EncryptedAtRest: fd.EncryptedAtRest, InternalMetadata: fd.InternalMetadata,
		}
		if fd.RichText != nil {
			// The blocks are what a write of the document is held to.
			field.RichText = &ir.RichTextDef{}
		}
		if relation != nil {
			field.Relation = &ir.RelationDef{Type: relation.Type, Field: relation.Field}
		}
		out.Fields = append(out.Fields, field)
	}
	return out, next
}

// checkBorrowed holds the tables schema borrows to the model the compiled
// service recorded: each is there, with every column of its type, of the
// type a build of the documents gives it. The documents passed are the
// deployed ones, or what the published service makes would rest on columns
// that are not there. It holds every object of model, the published
// service's, to a name the recorded model does not have, too.
func (c *compiledService) checkBorrowed(schema *ir.Schema, model *sqlmigrate.Model, tables []*sqlmigrate.Table) error {
	for _, table := range tables {
		recorded := c.table(schema.Types[table.Origin])
		if recorded == nil {
			return fmt.Errorf("the model %s recorded in this database has no table %s, which its documents give %s: these are not the documents of the deployed version; deploy them first, or pass the deployed ones", c.name, table.Name, table.Origin)
		}
		for _, column := range table.Columns {
			at := recordedColumn(recorded, column.Name)
			switch {
			case at == nil:
				return fmt.Errorf("the model %s recorded in this database has no column %s in %s, which its documents give %s: these are not the documents of the deployed version; deploy them first, or pass the deployed ones", c.name, column.Name, table.Name, column.Origin)
			case at.Type != column.Type || at.Holds != column.Holds || at.Element != column.Element:
				return fmt.Errorf("the model %s recorded in this database has the column %s of %s as %s, and its documents give %s %s: these are not the documents of the deployed version; deploy them first, or pass the deployed ones", c.name, column.Name, table.Name, at.Type, column.Origin, column.Type)
			}
		}
	}
	return c.checkNames(model)
}

// searchIndexTable is the table of a published service's search index where
// it is not ir.SearchIndexTable: a table of another name beside a compiled
// service, whether that one has an index yet or not, since a later deploy
// of it may add one. A database keeps the table it has, whose words would be
// indexed again in another: the model a plan is made from says which.
func (c *compiledService) searchIndexTable(from *sqlmigrate.Model) string {
	if from != nil {
		for _, t := range from.Tables {
			switch {
			case t.Origin != ir.SearchIndexTypeName:
			case t.Name == ir.PublishedSearchIndexTable:
				return ir.PublishedSearchIndexTable
			case t.Name == ir.SearchIndexTable:
				return ""
			}
		}
	}
	if c != nil {
		return ir.PublishedSearchIndexTable
	}
	return ""
}

// publishedSearchIndex reports whether t is the search index of a service
// published beside another that has one.
func publishedSearchIndex(t *sqlmigrate.Table) bool {
	return t.Name == ir.PublishedSearchIndexTable && t.Origin == ir.SearchIndexTypeName
}

// checkNames refuses an object of model, the published service's, that has
// the name of one the compiled service's database holds.
func (c *compiledService) checkNames(model *sqlmigrate.Model) error {
	taken := objectNames(c.model)
	for _, object := range slices.Sorted(maps.Keys(objectNames(model))) {
		if by, ok := taken[object]; ok {
			return fmt.Errorf("the published service %s would create %s, which %s, the compiled service in this database, already has%s: give the published type another name", model.Service, object, c.name, by)
		}
	}
	// What a search's options make in raw SQL has one name in a database.
	for _, made := range []struct{ option, piece, object string }{
		{"foldDiacritics", ir.SearchUnaccentPiece, "the text search configuration " + ir.SearchFoldedConfig},
		{"environment", ir.SearchEnvironmentPiece, "the sequence " + ir.SearchEnvironmentSequence},
	} {
		makes := func(m *sqlmigrate.Model) bool {
			return slices.ContainsFunc(m.RawSQL, func(p *sqlmigrate.RawSQL) bool { return p.ID == made.piece && p.Origin == ir.SearchIndexTypeName })
		}
		if makes(model) && makes(c.model) {
			return fmt.Errorf("the published service %s has sql.search.%s on, and so has %s, the compiled service in this database: both would keep %s; leave it off for the published one", model.Service, made.option, c.name, made.object)
		}
	}
	return nil
}

// objectNames are the objects of model whose names the database holds once,
// each as "table page" with the type it comes from (" (Page)"). A table, a
// view and an index share a namespace in both dialects, so each is named by
// the name alone there.
func objectNames(model *sqlmigrate.Model) map[string]string {
	out := map[string]string{}
	of := func(origin string) string {
		if origin == "" {
			return ""
		}
		return " (" + origin + ")"
	}
	for _, t := range model.Tables {
		out["relation "+t.Name] = of(t.Origin)
		for _, p := range t.Partitions {
			out["relation "+p.Name] = of(t.Origin)
		}
		for _, index := range t.Indexes {
			out["relation "+index.Name] = of(t.Origin)
		}
	}
	for _, f := range model.Functions {
		out["function "+f.Name] = of(f.Origin)
	}
	for _, v := range model.Views {
		out["relation "+strings.TrimPrefix(v.Schema+"."+v.Name, ".")] = of(v.Origin)
	}
	for _, t := range model.Triggers {
		out["trigger "+t.Name+" on "+t.Table] = of(t.Origin)
	}
	return out
}

// borrowedTables are the tables schema borrows, as a build of the service
// they are of models them in dialect.
func (env Env) borrowedTables(schema *ir.Schema, dialect sqlmigrate.Dialect) ([]*sqlmigrate.Table, error) {
	if b := env.besidePlan; b != nil && b.schema == schema && b.dialect == dialect {
		return b.tables, nil
	}
	deps, err := env.resolveDependencies()
	if err != nil {
		return nil, err
	}
	cfg := &schemaconfig.SchemaConfig{Name: schema.Name, Kind: schema.Kind}
	return sqlmigrate.BorrowedTables(schema, generator.SQLOptions(cfg, env.sqlOutputs(), deps, env.Naming), dialect)
}

// layBorrowed fills what layout says of the compiled service whose types
// schema borrows: the hash of its recorded model, the reduced documents, and
// each table's columns, with those the published service's own objects rest
// on.
func (c *compiledService) layBorrowed(layout *behaviorlayout.Borrowed, schema *ir.Schema, dialect sqlmigrate.Dialect, env Env) error {
	hash, err := c.model.Hash()
	if err != nil {
		return err
	}
	layout.Model = hash
	var names []pointer
	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		if schema.Types[name].Borrowed != "" {
			names = append(names, pointer{name, name})
		}
	}
	doc, err := c.reduce(names)
	if err != nil {
		return err
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	layout.Documents = []json.RawMessage{data}
	tables, err := env.borrowedTables(schema, dialect)
	if err != nil {
		return err
	}
	rests := borrowedUses(schema)
	layout.Tables = make(map[string]*behaviorlayout.BorrowedTable, len(tables))
	for _, table := range tables {
		recorded := c.table(schema.Types[table.Origin])
		out := &behaviorlayout.BorrowedTable{Type: table.Origin, Columns: make(map[string]string, len(table.Columns)), Pinned: []string{}, By: []string{}}
		for _, column := range table.Columns {
			out.Columns[column.Name] = recordedColumn(recorded, column.Name).Type
		}
		if use := rests[table.Origin]; use != nil {
			out.Pinned = slices.Sorted(maps.Keys(use.columns))
			out.By = slices.Sorted(maps.Keys(use.members))
		}
		layout.Tables[table.Name] = out
	}
	return nil
}

// borrowedUse is what the published types make of a table they borrow: the
// columns their objects in the database rest on, and the members that point
// at it.
type borrowedUse struct {
	columns, members map[string]bool
}

// borrowedUses are the uses schema's own types make of the tables it
// borrows, by the borrowed type.
func borrowedUses(schema *ir.Schema) map[string]*borrowedUse {
	out := map[string]*borrowedUse{}
	// use records that member points at the rows of name by their key,
	// which a foreign key or a clear trigger names.
	use := func(member, name string) *borrowedUse {
		target := schema.Types[name]
		if target == nil || target.Borrowed == "" {
			return nil
		}
		at := out[name]
		if at == nil {
			at = &borrowedUse{columns: map[string]bool{}, members: map[string]bool{}}
			out[name] = at
		}
		at.members[member] = true
		at.columns[sqlutil.KeyColumnOf(target)] = true
		return at
	}
	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		td := schema.Types[name]
		if td == nil || td.Borrowed != "" {
			continue
		}
		for _, fd := range td.Fields {
			if fd == nil {
				continue
			}
			target := fd.TypeRef.Name
			if fd.Relation != nil && fd.Relation.Type != "" {
				target = fd.Relation.Type
			}
			at := use(td.Name+"."+fd.Name, target)
			if at == nil || td.Audience == nil || td.Audience.InheritFrom != fd.Name || schema.Types[target].Audience == nil {
				continue
			}
			// The row's trigger reads its parent's resolved audience, and
			// the cascade watches it.
			parent := schema.Types[target]
			resolved := []string{ir.EffectiveAudienceField, ir.EffectiveAgentsField}
			for _, level := range parent.Audience.Levels {
				resolved = append(resolved, ir.EffectiveField(level))
			}
			for _, field := range resolved {
				at.columns[sqlutil.AuditColumnIn(parent, field)] = true
			}
		}
		if td.RowReferences != nil {
			for _, target := range td.RowReferences.Tables {
				use(td.Name+".references", target)
			}
		}
	}
	return out
}

// withoutImports is doc without its imports of the compiled
// service's package, which say no more than the names its types point at
// (#1325).
func (c *compiledService) withoutImports(doc *schemafile.Document, env Env) *schemafile.Document {
	if c == nil || len(doc.Imports) == 0 {
		return doc
	}
	out := *doc
	out.Imports = slices.DeleteFunc(slices.Clone(doc.Imports), func(imp ir.Import) bool { return depServiceName(imp.Package, env.Naming) == c.name })
	return &out
}
