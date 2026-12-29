// Package importops adds the operations of an API's @importer classes
// (#820). For
//
//	@importer<Contact>({ key: "handle", fields: ["handle", "name"] })
//	@requirePermission(["contacts.write"])
//	export abstract class ContactImports {}
//
// the set gains the routes a person starts, reads and cancels an import by:
//
//	start      POST contact-imports               a file, as multipart/form-data
//	list       GET  contact-imports               the imports its caller started
//	get        GET  contact-imports/{id}          how far one is
//	listLines  GET  contact-imports/{runId}/lines how each of its lines went
//	cancel     POST contact-imports/{id}/cancel
//
// The three reads are @tableOperations over the database's @imports tables,
// so every server, the OpenAPI document and the SDKs serve them as any
// other, and listLines takes an export. start and cancel carry a marker
// (ir.ImportOperation) that routes them to the runtime's importer.
//
// The worker settles a line through three more @tableOperations, which read,
// create and change one row of the table. They are kept beside the set's
// operations (ir.ImportRows), checked as the others are, and served by no
// route.
//
// The loader runs it before batchops, which adds the export, and the pass
// runs Problems again over the result.
package importops

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

const (
	jsonScalar     = "Generic.JSON"
	uuidScalar     = "Identity.UUID"
	dateTimeScalar = "Temporal.DateTime"

	// RunView and LineView are the types an import and a line's result are
	// answered as, which every importer of an API shares.
	RunView  = "ImportView"
	LineView = "ImportLineView"

	// The operations of a set.
	StartName  = "start"
	ListName   = "list"
	GetName    = "get"
	LinesName  = "listLines"
	CancelName = "cancel"

	// InputArgument is the body argument of start, and the members of its
	// type.
	InputArgument  = "input"
	FileMember     = "file"
	ColumnsMember  = "columns"
	ExistingMember = "existing"
	DryRunMember   = "dryRun"
)

// FileExtensions are the names a file may end in, which say its format.
var FileExtensions = []string{".csv", ".ndjson", ".jsonl"}

// Field is one member a file may set, as the worker reads it.
type Field struct {
	// Name is the member, as a view of the table names it.
	Name string
	// Def is the table's field it sets.
	Def *ir.FieldDef
	// Ref is the type of its value.
	Ref ir.TypeRef
	// Nullable is true for a column that may be null.
	Nullable bool
	// Required is true for a column a new row needs a value for.
	Required bool
	// Key is true for a member of the importer's key.
	Key bool
	// CreateOnly is true for one only a new row takes: a Workflow's state,
	// which its transitions change from then on.
	CreateOnly bool
}

// plan is what an API's importers ask for.
type plan struct {
	sets     []*planned
	types    []*ir.TypeDef
	enums    []*ir.EnumDef
	owner    map[string]string
	scalars  map[string]bool
	imported map[string]bool
	problems []string
}

type planned struct {
	set  *ir.OperationSet
	cfg  ir.ImporterConfig
	ops  []*ir.FieldDef
	rows *ir.ImportRows
}

func (p *plan) refuse(format string, args ...any) {
	p.problems = append(p.problems, fmt.Sprintf(format, args...))
}

// Problems are what keeps the API's importers from being served, each a
// message that names the class. It reads api before or after Expand. db is
// the API's database, nil when the loader could not read it.
func Problems(api, db *ir.Schema, reg *registry.Registry) []string {
	if len(api.Importers()) == 0 {
		return nil
	}
	return planOf(api, db, reg).problems
}

// FieldsOf are the members a file of set's importer may set, in the class's
// order, as the generators read them of a loaded schema.
func FieldsOf(api, db *ir.Schema, set *ir.OperationSet) ([]Field, error) {
	p := &plan{owner: map[string]string{}, scalars: map[string]bool{}, imported: map[string]bool{}}
	cfg := *set.Importer
	fields := p.fields(db, fmt.Sprintf("%s: @importer<%s>", set.Name, cfg.Type), &cfg)
	if fields == nil {
		return nil, fmt.Errorf("%s: %s", api.Name, strings.Join(p.problems, "; "))
	}
	return fields, nil
}

// Expand adds the operations and the types of api's importers, once Problems
// finds none, and returns the scalar names the added types use, so the
// caller can hydrate any api did not hold. external is the pass's types of
// other services, which gains the @imports tables the added views read. It
// may run again on its own output.
func Expand(api, db *ir.Schema, external map[string]*ir.TypeDef, reg *registry.Registry) []string {
	if len(api.Importers()) == 0 || db == nil {
		return nil
	}
	p := planOf(api, db, reg)
	if len(p.problems) > 0 {
		return nil
	}
	if api.Types == nil {
		api.Types = map[string]*ir.TypeDef{}
	}
	if api.Enums == nil {
		api.Enums = map[string]*ir.EnumDef{}
	}
	if api.Scalars == nil {
		api.Scalars = map[string]*ir.ScalarDef{}
	}
	for _, planned := range p.sets {
		planned.set.Importer = &planned.cfg
		planned.cfg.Rows = planned.rows
		planned.set.Operations = planned.ops
		if external != nil {
			for _, name := range []string{planned.cfg.Type, db.ImportsPart(ir.ImportsPartRuns).Name, db.ImportsPart(ir.ImportsPartLines).Name} {
				if external[db.Name+"."+name] == nil {
					external[db.Name+"."+name] = db.Types[name]
				}
			}
		}
	}
	for _, td := range p.types {
		td.Owner, td.Origin = api.Name, ir.OriginImporter
		for _, field := range td.Fields {
			field.Origin = ir.OriginImporter
		}
		api.Types[td.Name] = td
	}
	for _, ed := range p.enums {
		ed.Owner, ed.Origin = api.Name, ir.OriginImporter
		api.Enums[ed.Name] = ed
	}
	// A view names the database's own enums, as an authored view imports
	// them.
	for _, name := range slices.Sorted(maps.Keys(p.imported)) {
		importFrom(api, db.Name, name)
	}
	var added []string
	for _, name := range slices.Sorted(maps.Keys(p.scalars)) {
		if api.Scalars[name] == nil {
			api.Scalars[name] = &ir.ScalarDef{Name: name}
			added = append(added, name)
		}
	}
	return added
}

// importFrom adds name to what api imports from the service, beside the
// table its importer names.
func importFrom(api *ir.Schema, service, name string) {
	for i := range api.Imports {
		if serviceOf(api.Imports[i].Package) != service {
			continue
		}
		if !slices.Contains(api.Imports[i].Types, name) {
			api.Imports[i].Types = append(api.Imports[i].Types, name)
			slices.Sort(api.Imports[i].Types)
		}
		return
	}
}

func serviceOf(pkg string) string { return pkg[strings.LastIndex(pkg, "/")+1:] }

// importedFrom is the services api imports name from.
func importedFrom(api *ir.Schema, name string) []string {
	var out []string
	for _, imp := range api.Imports {
		if slices.Contains(imp.Types, name) {
			out = append(out, serviceOf(imp.Package))
		}
	}
	return out
}

func planOf(api, db *ir.Schema, reg *registry.Registry) *plan {
	p := &plan{owner: map[string]string{}, scalars: map[string]bool{}, imported: map[string]bool{}}
	dbName, _, ok := api.Database()
	paths := map[string]string{}
	for _, set := range api.Importers() {
		if !p.formed(set) {
			continue
		}
		cfg := *set.Importer
		at := fmt.Sprintf("%s: @importer<%s>", set.Name, cfg.Type)
		if !ok {
			p.refuse("%s writes a table of the API's database, and %s connects to none: set its authDb, or give it one DB dependency, the DB service that declares the table", at, api.Name)
			continue
		}
		if from := importedFrom(api, cfg.Type); !slices.Contains(from, dbName) {
			p.refuse("%s names no table %s imports from %s, its database", at, api.Name, dbName)
			continue
		}
		if cfg.Path == "" {
			cfg.Path = codegen.ToKebabCase(cfg.Type) + "-imports"
		}
		if other := paths[cfg.Path]; other != "" {
			p.refuse("%s and %s are both routed at %s; give one another path", at, other, cfg.Path)
			continue
		}
		paths[cfg.Path] = set.Name
		if !p.bucket(api, at, &cfg) || db == nil {
			continue
		}
		if !p.tables(api, db, at) {
			continue
		}
		fields := p.fields(db, at, &cfg)
		if fields == nil {
			continue
		}
		p.plan(api, db, set, cfg, fields, reg)
	}
	if len(p.sets) > 0 {
		p.shared(db)
		p.names(api)
	}
	return p
}

// formed holds a set to its own form.
func (p *plan) formed(set *ir.OperationSet) bool {
	found := len(p.problems)
	for _, op := range set.Operations {
		if op != nil && op.Origin != ir.OriginImporter && op.ExportOperation == nil {
			p.refuse("%s", Message(set, Member))
			break
		}
	}
	cfg := set.Importer
	switch {
	case set.Encrypted:
		p.refuse("%s", Message(set, Encrypted))
	case set.Public:
		p.refuse("%s: an import acts as the person who started it, and @publicRoute admits a request from no one; write @auth or @requirePermission on the class", set.Name)
	case !set.Auth && len(set.Permissions) == 0:
		p.refuse("%s: an import acts as the person who started it; write @auth or @requirePermission on the class", set.Name)
	case set.ServiceCallers != nil && set.ServiceCallers.Mode == ir.ServiceCallersAllow:
		p.refuse("%s: an import acts as the person who started it, and @allowService admits a service with none; take @allowService off the class", set.Name)
	case set.MCP != nil:
		p.refuse("%s: an @importer class takes no @mcp: its reads are tools, and a file is started by a person", set.Name)
	}
	if len(cfg.Key) == 0 || len(cfg.Fields) == 0 {
		p.refuse("%s: @importer names the key a line's row is found by, and the fields a file may set", set.Name)
	}
	if cfg.OverridePermission != "" && len(cfg.By) == 0 {
		p.refuse("%s: @importer names overridePermission %q, which lifts a row rule, and names no by", set.Name, cfg.OverridePermission)
	}
	for _, limit := range []struct {
		name        string
		value, most int64
	}{
		{"maxBytes", cfg.MaxBytes, ir.MaxImportMaxBytes},
		{"maxLines", int64(cfg.MaxLines), ir.MaxImportMaxLines},
		{"maxLineBytes", int64(cfg.MaxLineBytes), ir.MaxImportMaxLineBytes},
	} {
		if limit.value < 0 || limit.value > limit.most {
			p.refuse("%s: @importer names %s %d; it is from 1 to %d", set.Name, limit.name, limit.value, limit.most)
		}
	}
	if cfg.RetentionSeconds < 0 {
		p.refuse("%s: @importer names a retention below zero", set.Name)
	}
	return len(p.problems) == found
}

// bucket fills the bucket the file is kept in: the one the class names, or
// the API's one.
func (p *plan) bucket(api *ir.Schema, at string, cfg *ir.ImporterConfig) bool {
	var names []string
	for _, bucket := range api.Buckets {
		names = append(names, bucket.Name)
	}
	switch {
	case len(names) == 0:
		p.refuse("%s keeps a file in a bucket until its lines are settled, and %s lists none; add a Bucket service to its buckets", at, api.Name)
	case cfg.Bucket == "" && len(names) > 1:
		p.refuse("%s keeps a file in a bucket, and %s lists several (%s); name one, bucket: %q", at, api.Name, strings.Join(names, ", "), names[0])
	case cfg.Bucket == "":
		cfg.Bucket = names[0]
		return true
	case !slices.Contains(names, cfg.Bucket):
		p.refuse("%s names the bucket %s, which is none of %s's buckets (%s)", at, cfg.Bucket, api.Name, strings.Join(names, ", "))
	default:
		return true
	}
	return false
}

// tables holds the database to the @imports classes, and the API to a worker
// of their queue.
func (p *plan) tables(api, db *ir.Schema, at string) bool {
	var missing []string
	for _, part := range ir.ImportsParts {
		if db.ImportsPart(part) == nil {
			missing = append(missing, `@imports("`+part+`")`)
		}
	}
	if len(missing) > 0 {
		p.refuse("%s keeps its imports in the database, and %s declares no %s: declare a class for each part", at, db.Name, strings.Join(missing, ", "))
		return false
	}
	work := db.ImportsPart(ir.ImportsPartWork).Name
	if !slices.ContainsFunc(api.Workers, func(w *ir.Worker) bool { return w != nil && w.Queue == work }) {
		p.refuse("%s settles its lines in a worker, and no @worker of %s takes the queue %s: declare one, @worker({ queue: %s }), whose handler the build supplies", at, api.Name, work, work)
		return false
	}
	return true
}

// fields holds the key and the fields to the table, and is nil when one is
// refused.
func (p *plan) fields(db *ir.Schema, at string, cfg *ir.ImporterConfig) []Field {
	table := db.Types[cfg.Type]
	if table == nil {
		p.refuse("%s names no table of %s", at, db.Name)
		return nil
	}
	if table.Role != ir.RoleDBTable || table.Queue != nil || table.Projection != nil {
		p.refuse("%s names a class of %s that is no table; an import writes a table's rows", at, db.Name)
		return nil
	}
	runs := db.ImportsPart(ir.ImportsPartRuns)
	if table.TenantScoped && !runs.TenantScoped {
		p.refuse("%s: %s is @tenantScoped, and %s, which keeps its imports, is not: mark the @imports classes @tenantScoped too, so that an import stays inside its tenant", at, cfg.Type, runs.Name)
		return nil
	}
	models, err := sqlutil.TablesOf(db, nil)
	if err != nil {
		p.refuse("%s: reading the tables of %s: %v", at, db.Name, err)
		return nil
	}
	var model *sqlutil.TableModel
	for i := range models {
		if models[i].Type == cfg.Type {
			model = &models[i]
		}
	}
	if model == nil || model.KeyColumn() == nil {
		p.refuse("%s: %s has no @key, which an import finds its rows by", at, cfg.Type)
		return nil
	}
	found := len(p.problems)
	for _, name := range cfg.Key {
		if !slices.Contains(cfg.Fields, name) {
			p.refuse("%s: its key %s is none of its fields; a file gives each line's key, so add it to fields", at, name)
		}
	}
	if !unique(table, cfg.Key) {
		p.refuse("%s: its key %s is no unique field of %s and no unique set of its fields; an import finds the one row a line is of by it, so declare @unique, or an @index with { unique: true }, on just those fields", at, strings.Join(cfg.Key, ", "), cfg.Type)
	}
	var out []Field
	for _, name := range cfg.Fields {
		column := columnOf(model, name)
		if column == nil {
			p.refuse("%s: %s is no column of %s a file may set%s", at, name, cfg.Type, relationHint(model, name))
			continue
		}
		def := column.Def
		use, anchors := table.FieldBehavior(column.Field)
		state := anchors && use.Name == ir.WorkflowBehavior && column.Relation == ""
		why := ""
		switch {
		case column.Encrypted:
			why = "is encrypted"
		case column.Secret:
			why = "is @secret"
		case column.Audit != "":
			why = "is stamped by the server at a write"
		case column.Internal || column.Name == sqlutil.VersionColumn:
			why = "is the server's own"
		case column.Key && (column.AutoGenerated || column.Class.UUIDLike):
			why = "is the key " + cfg.Type + " generates; match rows by a unique field of theirs"
		case !state && (anchors || (def != nil && def.Owned())):
			why = "is a behavior's, which only its operations change"
		}
		if why != "" {
			p.refuse("%s: a file may not set %s, which %s", at, name, why)
			continue
		}
		ref := def.TypeRef
		if column.Relation != "" {
			target := db.Types[column.Relation]
			key := sqlutil.KeyFieldOf(target)
			if key == nil {
				p.refuse("%s: %s is the key of %s, which has none", at, name, column.Relation)
				continue
			}
			ref = ir.TypeRef{Name: key.TypeRef.Name}
		}
		if ref.IsMap || ref.IsArrayOfArrays || !p.value(db, ref.Name) {
			p.refuse("%s: %s holds %s, and a file sets text, numbers, booleans, scalars, enums, JSON and lists of them", at, name, ref.Name)
			continue
		}
		out = append(out, Field{
			Name: name, Def: def, Ref: ref,
			Nullable:   !column.Required,
			Required:   column.Required && !column.AutoGenerated && column.Default == nil && !column.DefaultsToNow() && !state,
			Key:        slices.Contains(cfg.Key, name),
			CreateOnly: state || namedState(table, column) || discriminates(db, table, column.Field),
		})
	}
	if len(p.problems) > found {
		return nil
	}
	return out
}

// value reports whether a file may give a value of the type, and records
// what the API's views need to name it.
func (p *plan) value(db *ir.Schema, name string) bool {
	switch {
	case slices.Contains([]string{"string", "number", "boolean"}, name):
	case db.Enums[name] != nil:
		p.imported[name] = true
	case db.Types[name] != nil || db.Inputs[name] != nil || db.Unions[name] != nil || !strings.Contains(name, "."):
		return false
	default:
		p.scalars[name] = true
	}
	return true
}

// unique reports whether key is a unique field of the table, or just the
// members of one of its unique keys.
func unique(table *ir.TypeDef, key []string) bool {
	named := map[string]bool{}
	for _, name := range key {
		named[name] = true
	}
	member := func(field string) string {
		for _, fd := range table.Fields {
			if fd != nil && fd.Name == field && fd.Relation != nil {
				return field + "Id"
			}
		}
		return field
	}
	if len(key) == 1 {
		for _, fd := range table.Fields {
			if fd != nil && (fd.Unique || fd.Key) && member(fd.Name) == key[0] {
				return true
			}
		}
	}
	for _, idx := range table.Indexes {
		fields, all := idx.FieldKeys()
		if !idx.Unique || !all || len(fields) != len(key) {
			continue
		}
		if !slices.ContainsFunc(fields, func(field string) bool { return !named[member(field)] && !named[field] }) {
			return true
		}
	}
	return false
}

// columnOf finds the column a member sets: the field of its own name, or the
// to-one relation whose key it is.
func columnOf(model *sqlutil.TableModel, name string) *sqlutil.ColumnModel {
	for i := range model.Columns {
		c := &model.Columns[i]
		if (c.Relation == "" && c.Field == name) || (c.Relation != "" && c.Field+"Id" == name) {
			return c
		}
	}
	return nil
}

func relationHint(model *sqlutil.TableModel, name string) string {
	for i := range model.Columns {
		if c := &model.Columns[i]; c.Relation != "" && c.Field == name {
			return ", which is a relation: a file gives its key, " + name + "Id"
		}
	}
	return ""
}

// namedState reports whether the column is the named state of a Workflow of
// the table (#817), which only a new row may name.
func namedState(table *ir.TypeDef, column *sqlutil.ColumnModel) bool {
	if column.Relation == "" {
		return false
	}
	for _, ref := range table.FieldBehaviors() {
		var config struct {
			Named *struct {
				Field string `json:"field"`
			} `json:"named"`
		}
		if ref.Name == ir.WorkflowBehavior && json.Unmarshal(ref.Config, &config) == nil && config.Named != nil && config.Named.Field == column.Field {
			return true
		}
	}
	return false
}

// discriminates reports whether a variant field of the table is read by the
// field (D149), which an update that changes one column at a time cannot
// keep in step.
func discriminates(db *ir.Schema, table *ir.TypeDef, field string) bool {
	for _, fd := range table.Fields {
		if fd == nil {
			continue
		}
		if union := db.Unions[fd.TypeRef.Name]; union.IsVariant() && union.By == field {
			return true
		}
	}
	return false
}

// plan plans the operations of one set.
func (p *plan) plan(api, db *ir.Schema, set *ir.OperationSet, cfg ir.ImporterConfig, fields []Field, reg *registry.Registry) {
	policy := reg.ToolInvocationPolicy()
	base := codegen.ToPascalCase(set.Name)
	source := func(table string) *ir.SourceRef { return &ir.SourceRef{Target: db.Name + "." + table} }
	words := strings.ReplaceAll(codegen.ToKebabCase(cfg.Type), "-", " ")
	handle := codegen.ToSnakeCase(set.Name)
	capability := codegen.ToKebabCase(set.Name)

	// The views and the bodies of a row.
	rowType, keyType, createType, changeType := base+"Row", base+"RowKey", base+"CreateRow", base+"ChangeRow"
	keyField := sqlutil.KeyFieldOf(db.Types[cfg.Type])
	p.value(db, keyField.TypeRef.Name)
	p.add(set, &ir.TypeDef{
		Name: rowType, Role: ir.RoleAPIView, Source: source(cfg.Type),
		Comment: fmt.Sprintf("The %s a line of an import made or changed.", words),
		Fields:  []*ir.FieldDef{{Name: keyField.Name, Required: true, TypeRef: ir.TypeRef{Name: keyField.TypeRef.Name}}},
	})
	key := &ir.TypeDef{
		Name: keyType, Role: ir.RoleAPIView, Source: source(cfg.Type),
		Comment: fmt.Sprintf("What a line of an import names a %s by.", words),
	}
	create := &ir.TypeDef{
		Name: createType, Role: ir.RoleAPIView, Source: source(cfg.Type),
		Comment: fmt.Sprintf("What a line of an import sets on a new %s.", words),
	}
	change := &ir.TypeDef{
		Name: changeType, Role: ir.RoleAPIView, Source: source(cfg.Type),
		Comment: fmt.Sprintf("What a line of an import sets on a %s that exists.", words),
	}
	for _, field := range fields {
		view := &ir.FieldDef{Name: field.Name, TypeRef: field.Ref, Comment: field.Def.Comment, ValueRules: field.Def.ValueRules}
		if rich := field.Def.RichText; rich != nil {
			// Its rules hold a file's document too (#1348).
			view.RichText = &ir.RichTextDef{Blocks: slices.Clone(rich.Blocks), Specs: slices.Clone(rich.Specs)}
		}
		if field.Name != field.Def.Name {
			// A relation's key has no rule of the relation's.
			view.ValueRules = ir.ValueRules{}
		}
		made := *view
		made.Required = field.Required
		create.Fields = append(create.Fields, &made)
		if field.Key {
			named := *view
			named.Required = true
			key.Fields = append(key.Fields, &named)
		}
		if !field.Key && !field.CreateOnly {
			change.Fields = append(change.Fields, view)
		}
	}
	p.add(set, key)
	p.add(set, create)
	if len(change.Fields) > 0 {
		p.add(set, change)
	}

	op := func(name, method, path, typeName, title, description string) *ir.FieldDef {
		return &ir.FieldDef{
			Name: name, Comment: description, Required: true,
			HTTPMethod: method, RestPath: path, TypeRef: ir.TypeRef{Name: typeName},
			Auth: set.Auth, Permissions: slices.Clone(set.Permissions), Origin: ir.OriginImporter,
			Docs: &ir.OperationDocs{
				Title: title, Description: description, Capability: capability + "." + codegen.ToKebabCase(name),
				Lifecycle: ir.DocsLifecycleActive, Visibility: ir.DocsVisibilityPublic, MappingStatus: ir.DocsMappingStatusMapped,
			},
		}
	}
	tool := func(op *ir.FieldDef) {
		if callers := ir.EffectiveServiceCallers(set, op); callers != nil && callers.Mode == ir.ServiceCallersRequire {
			op.MCP = &ir.OperationMCP{Hidden: true, HiddenReason: "Only the services that @requireService admits call it (D37)."}
			return
		}
		op.Docs.ReplayMode = ir.DocsReplayModeReadOnly
		op.MCP = &ir.OperationMCP{Handle: handle + "_" + codegen.ToSnakeCase(op.Name), Invocation: ir.MCPInvocation{Key: policy.Key, Value: policy.Default}}
	}
	keyArgument := func(name, comment string) *ir.ArgumentDef {
		return &ir.ArgumentDef{Name: name, Comment: comment, TypeRef: ir.TypeRef{Name: uuidScalar}, Required: true}
	}
	// Who may read an import: the person who started it, and the holder of
	// readPermission.
	reads := func(op *ir.FieldDef) {
		op.TableOperation = &ir.TableOperation{
			By: []string{"startedBy"}, OverridePermission: cfg.ReadPermission,
			Fixed: []ir.TableOperationFixed{{Member: "importer", Value: set.Name}},
		}
		if len(op.Permissions) > 0 && cfg.ReadPermission != "" && !slices.Contains(op.Permissions, cfg.ReadPermission) {
			op.Permissions = append(op.Permissions, cfg.ReadPermission)
		}
		tool(op)
	}

	maxBytes := cfg.EffectiveMaxBytes()
	inputType := base + "Input"
	p.add(set, &ir.TypeDef{
		Name: inputType, Role: ir.RoleAPIInput,
		Comment: fmt.Sprintf("A file of rows of %s, and what an import does with it.", cfg.Type),
		Fields: []*ir.FieldDef{
			{
				Name: FileMember, Required: true, TypeRef: ir.TypeRef{Name: "string"},
				Comment:    fmt.Sprintf("The rows, a line each: CSV with a header row, or NDJSON, which its name says. At most %d bytes and %d lines.", maxBytes, cfg.EffectiveMaxLines()),
				FileUpload: &ir.FileUploadConfig{MaxSize: int(maxBytes), AllowedExtensions: slices.Clone(FileExtensions)},
			},
			{
				Name: ColumnsMember, TypeRef: ir.TypeRef{Name: "string", IsMap: true},
				Comment: "The field each column of the file sets, by the column's name. A column it leaves out sets the field of its own name.",
			},
			{Name: ExistingMember, TypeRef: ir.TypeRef{Name: ir.ImportExistingType}, Comment: "What a line does whose row exists: update, the default, or skip."},
			{Name: DryRunMember, TypeRef: ir.TypeRef{Name: "boolean"}, Comment: "Try each line and keep nothing of it."},
		},
	})

	start := op(StartName, "POST", cfg.Path, RunView, "Import "+plural(words),
		fmt.Sprintf("Takes a file of %s, and has a worker create or update one for each line, as the caller. It answers the import, whose lines are not settled yet.", plural(words)))
	start.Arguments = []*ir.ArgumentDef{{Name: InputArgument, Comment: "The file, and what to do with it.", TypeRef: ir.TypeRef{Name: inputType}, Required: true}}
	start.ImportOperation = &ir.ImportOperation{Kind: ir.ImportOperationStart, Read: GetName}
	start.Idempotent = &ir.IdempotentConfig{TTLSeconds: cfg.EffectiveRetentionSeconds(), Own: true}
	start.MCP = &ir.OperationMCP{Hidden: true, HiddenReason: "It takes a file, which a tool call cannot carry."}

	list := op(ListName, "GET", cfg.Path, RunView, "List imports of "+plural(words), "Lists the imports the caller started, the newest first.")
	list.TypeRef.IsArray, list.TypeRef.ElemNonNull = true, true
	list.Page = &ir.OperationPage{DefaultLimit: ir.DefaultPageLimit, MaxLimit: ir.DefaultPageMaxLimit, DefaultSort: "-createdAt"}
	list.Arguments = []*ir.ArgumentDef{{Name: "sort", TypeRef: ir.TypeRef{Name: "string"}, IsQuery: true, Sort: []string{"createdAt"}}}
	reads(list)

	get := op(GetName, "GET", cfg.Path+"/{id}", RunView, "Get an import of "+plural(words), "Reads how far an import is, and how many of its lines made, changed and left a row, or were refused.")
	get.Arguments = []*ir.ArgumentDef{keyArgument("id", "The import.")}
	reads(get)

	results := op(LinesName, "GET", cfg.Path+"/{runId}/lines", LineView, "List the lines of an import of "+plural(words), "Lists what came of each settled line of an import, in the file's order.")
	results.TypeRef.IsArray, results.TypeRef.ElemNonNull = true, true
	results.Page = &ir.OperationPage{DefaultLimit: 100, MaxLimit: 500, DefaultSort: "line"}
	results.Arguments = []*ir.ArgumentDef{
		keyArgument("runId", "The import."),
		{Name: "sort", TypeRef: ir.TypeRef{Name: "string"}, IsQuery: true, Sort: []string{"line"}},
	}
	results.Filter = &ir.OperationFilter{Argument: "filter", Fields: []*ir.FilterField{{Name: "outcome"}, {Name: "line"}}}
	reads(results)
	results.TableOperation.Export = true
	if cfg.ReadPermission != "" {
		// The key of a row the reader may not be let read.
		results.TableOperation.Own = []string{"rowId"}
	}

	cancel := op(CancelName, "POST", cfg.Path+"/{id}/cancel", RunView, "Cancel an import of "+plural(words), "Stops an import at the line it is at. The rows its settled lines made and changed stay, and an import that has ended is left as it is.")
	cancel.Arguments = []*ir.ArgumentDef{keyArgument("id", "The import.")}
	cancel.Permissions = slices.Clone(get.Permissions)
	cancel.ImportOperation = &ir.ImportOperation{Kind: ir.ImportOperationCancel, Read: GetName}
	cancel.MCP = &ir.OperationMCP{Hidden: true, HiddenReason: "An import is started and cancelled by a person."}

	// The one-row operations of the worker.
	keyName := keyField.Name
	rowPath := cfg.Path + "/rows"
	rowKey := func() *ir.ArgumentDef {
		return &ir.ArgumentDef{Name: keyName, TypeRef: ir.TypeRef{Name: keyField.TypeRef.Name}, Required: true}
	}
	body := func(name string) *ir.ArgumentDef {
		return &ir.ArgumentDef{Name: InputArgument, TypeRef: ir.TypeRef{Name: name}, Required: true}
	}
	rows := &ir.ImportRows{
		Read:   op("readRow", "GET", rowPath+"/{"+keyName+"}", rowType, "Read a row", "Finds the row a line's key names."),
		Create: op("createRow", "POST", rowPath, rowType, "Create a row", "Creates the row of a line."),
	}
	rows.Find = op("findRow", "POST", rowPath+"/find", rowType, "Find a row", "Finds the row a line's key names.")
	rows.Find.Arguments = []*ir.ArgumentDef{body(keyType)}
	rows.Read.Arguments = []*ir.ArgumentDef{rowKey()}
	rows.Read.TableOperation = &ir.TableOperation{By: slices.Clone(cfg.By), OverridePermission: cfg.OverridePermission}
	rows.Create.Arguments = []*ir.ArgumentDef{body(createType)}
	rows.Create.TableOperation = &ir.TableOperation{}
	// A row rule's own members that no file sets are the importing person's
	// on a new row, as a create's are (D108).
	for _, member := range cfg.By {
		if !strings.ContainsAny(member, ".:") && !slices.Contains(cfg.Fields, member) {
			rows.Create.TableOperation.By = append(rows.Create.TableOperation.By, member)
		}
	}
	if len(change.Fields) > 0 {
		rows.Update = op("updateRow", "PATCH", rowPath+"/{"+keyName+"}", rowType, "Update a row", "Changes the row a line's key names.")
		rows.Update.Arguments = []*ir.ArgumentDef{rowKey(), body(changeType)}
		rows.Update.TableOperation = &ir.TableOperation{By: slices.Clone(cfg.By), OverridePermission: cfg.OverridePermission}
	}
	// What the pass filled an earlier expansion's rows with stays.
	if set.Importer.Rows != nil {
		rows = set.Importer.Rows
	}
	ops := []*ir.FieldDef{start, list, get, results, cancel}
	if len(set.Operations) > 0 {
		ops = set.Operations
	}
	p.sets = append(p.sets, &planned{set: set, cfg: cfg, ops: ops, rows: rows})
}

// add plans a type of one set.
func (p *plan) add(set *ir.OperationSet, td *ir.TypeDef) {
	if p.owner[td.Name] != "" {
		p.refuse("%s: its @importer adds the type %s, and so does %s; rename one", set.Name, td.Name, p.owner[td.Name])
		return
	}
	p.owner[td.Name] = set.Name
	p.types = append(p.types, td)
}

// shared plans the types every importer of the API answers with.
func (p *plan) shared(db *ir.Schema) {
	runs, lines := db.ImportsPart(ir.ImportsPartRuns), db.ImportsPart(ir.ImportsPartLines)
	view := func(name, comment string, of *ir.TypeDef, members ...string) {
		td := &ir.TypeDef{Name: name, Role: ir.RoleAPIView, Comment: comment, Source: &ir.SourceRef{Target: db.Name + "." + of.Name}}
		for _, member := range members {
			for _, fd := range of.Fields {
				if fd == nil || fd.Name != member {
					continue
				}
				td.Fields = append(td.Fields, &ir.FieldDef{Name: fd.Name, Comment: fd.Comment, TypeRef: fd.TypeRef, Required: fd.Required})
			}
		}
		p.owner[name] = "an importer"
		p.types = append(p.types, td)
	}
	view(RunView, "An import: what it was asked to do, and how far it is.", runs,
		"id", "state", "existing", "dryRun", "fileName", "columns", "ignoredColumns", "lineCount", "created", "updated", "skipped", "refused",
		"problemCode", "problemDetail", "startedBy", "createdAt", "startedAt", "finishedAt")
	view(LineView, "What came of one line of an import.", lines,
		"id", "line", "outcome", "rowId", "status", "code", "detail", "errors")
	for _, name := range []string{uuidScalar, dateTimeScalar, jsonScalar} {
		p.scalars[name] = true
	}
	p.owner[ir.ImportExistingType] = "an importer"
	p.enums = append(p.enums, &ir.EnumDef{
		Name: ir.ImportExistingType, Comment: "What a line of an import does whose row exists.",
		Values: []ir.EnumValueDef{
			{Name: "Update", SerializedAs: ir.ImportExistingUpdate, Comment: "The row is changed to what the line says."},
			{Name: "Skip", SerializedAs: ir.ImportExistingSkip, Comment: "The row is left as it is, and the line's result says so."},
		},
	})
}

// names refuses the types whose names the API holds already.
func (p *plan) names(api *ir.Schema) {
	imported := map[string]bool{}
	for _, imp := range api.Imports {
		for _, name := range imp.Types {
			imported[name] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(p.owner)) {
		taken := imported[name] || api.Unions[name] != nil || api.Inputs[name] != nil || api.Scalars[name] != nil
		if td := api.Types[name]; td != nil && td.Origin != ir.OriginImporter {
			taken = true
		}
		if ed := api.Enums[name]; ed != nil && ed.Origin != ir.OriginImporter {
			taken = true
		}
		if taken {
			p.refuse("%s: @importer adds the type %s, and %s declares or imports one of that name; rename it", p.owner[name], name, api.Name)
		}
	}
}

// plural is a table's words as a sentence says several of them.
func plural(words string) string { return words + " rows" }

// Problem is a refusal of an @importer class's own form.
type Problem int

const (
	// Member is a class with members of its own.
	Member Problem = iota
	// Authenticated is a class that extends Authenticated.
	Authenticated
	// Encrypted is a class that extends Encrypted.
	Encrypted
)

// Message words a refusal of set's own form, for the TypeScript reader and
// the pass alike.
func Message(set *ir.OperationSet, problem Problem) string {
	switch problem {
	case Member:
		return set.Name + ": an @importer class has no members: the loader adds the routes that start, read and cancel an import"
	case Authenticated:
		return set.Name + ": an @importer class does not extend Authenticated: write @auth on the class"
	case Encrypted:
		return set.Name + ": an @importer class is not Encrypted: a file is sent as multipart/form-data"
	}
	return ""
}
