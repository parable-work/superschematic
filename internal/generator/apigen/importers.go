package apigen

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/goutil"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// ImporterRows are the operations the worker of an @importer class (#820)
// runs for a line (ir.ImportRows), each as the endpoint its route would be.
type ImporterRows struct {
	// Set is the class.
	Set string
	// Read, Create and Update are the table's; Update is nil for an
	// importer whose fields an update may set none of. Find is what the
	// worker decodes a line's key with.
	Read, Find, Create, Update *EndpointInfo
}

// importerRowsOf reads the rows of an @importer class, each through
// endpoint.
func importerRowsOf(set *ir.OperationSet, endpoint func(*ir.FieldDef) (*EndpointInfo, error)) (*ImporterRows, error) {
	rows := set.Importer.Rows
	if rows == nil || rows.Read == nil || rows.Find == nil || rows.Create == nil {
		return nil, fmt.Errorf("apigen: %s is an @importer class (#820) with no operations of a row; the loader adds them, so load the schema before generating", set.Name)
	}
	out := &ImporterRows{Set: set.Name}
	for _, op := range []struct {
		def  *ir.FieldDef
		into **EndpointInfo
	}{{rows.Read, &out.Read}, {rows.Find, &out.Find}, {rows.Create, &out.Create}, {rows.Update, &out.Update}} {
		if op.def == nil {
			continue
		}
		built, err := endpoint(op.def)
		if err != nil {
			return nil, err
		}
		*op.into = built
	}
	return out, nil
}

// ImportOperation is the marker of an importer's start and cancel (#820),
// which the runtime's importer serves; nil for every other operation.
func (e EndpointInfo) ImportOperation() *ir.ImportOperation {
	if e.Operation == nil {
		return nil
	}
	return e.Operation.ImportOperation
}

// HasImporters reports whether the API declares an @importer class (#820).
func (o *APIOutput) HasImporters() bool { return len(o.ImporterRows) > 0 }

// DepsImporters is what the Go server's importers.go holds of an API's
// importers beside their operations.
type DepsImporters struct {
	// Plan is the plan (importplan.Plan) as the runtimes read it, and Queue
	// the @imports("work") class.
	Plan  string
	Queue string
	// Retries is how many times the queue handles a failed message again.
	Retries int
	// Buckets are the members of Deps that hold their files.
	Buckets []DepsBucket
}

// PlanLiteral is the plan as a Go string literal.
func (d *DepsImporters) PlanLiteral() string {
	if strings.Contains(d.Plan, "`") {
		return strconv.Quote(d.Plan)
	}
	return "`" + d.Plan + "`"
}

// ImporterBuckets are the buckets of deps an API's importers name, or why
// one cannot keep their files.
func ImporterBuckets(api string, deps DepsInfo, services []string) ([]DepsBucket, error) {
	var out []DepsBucket
	for _, service := range services {
		at := slices.IndexFunc(deps.Buckets, func(b DepsBucket) bool { return b.Service == service })
		if at < 0 {
			return nil, fmt.Errorf("apigen: %s's @importer classes (#820) keep their files in the bucket %s, and Deps holds no member for it: list %s in the API's buckets", api, service, service)
		}
		if deps.Buckets[at].ContentAddressed {
			return nil, fmt.Errorf("apigen: %s's @importer classes (#820) keep their files in %s until their lines are settled, and it is content-addressed, so nothing deletes them; name another bucket", api, service)
		}
		out = append(out, deps.Buckets[at])
	}
	return out, nil
}

// ImporterSet is an @importer class as importers.go holds it: the read its
// routes answer with, the type of its start's fields, and the functions of
// tables.go its worker runs for a line.
type ImporterSet struct {
	*ImporterRows
	Get   EndpointInfo
	Start EndpointInfo
	// Key is the member of a row's view that is its key, and FileField the
	// member of the start's input that is the file.
	Key       string
	FileField string
}

// FindFunc is the function of tables.go that finds the row of a line's key.
func (r *ImporterRows) FindFunc() string { return r.Find.TableFunc() }

// ImporterSets are the API's importers, in declaration order.
func (o *APIOutput) ImporterSets() ([]ImporterSet, error) {
	out := make([]ImporterSet, 0, len(o.ImporterRows))
	for i := range o.ImporterRows {
		rows := &o.ImporterRows[i]
		set := ImporterSet{ImporterRows: rows, Key: codegen.ToPascalCase(rows.Read.TableOperation().Key)}
		for _, start := range o.ImporterEndpoints {
			if start.Namespace != rows.Read.Namespace || start.ImportOperation().Kind != ir.ImportOperationStart {
				continue
			}
			set.Start = start
			for _, get := range o.TableEndpoints {
				if get.Namespace == start.Namespace && get.Name == start.ImportOperation().Read {
					set.Get = get
				}
			}
		}
		if set.Get.Operation == nil {
			return nil, fmt.Errorf("apigen: %s's @importer %s serves no read of an import; load the schema before generating", o.SchemaName, rows.Set)
		}
		for _, upload := range set.Start.FileUploadFields {
			set.FileField = upload.Name
		}
		out = append(out, set)
	}
	return out, nil
}

// ImportWorkers are the API's @worker workers of the @imports("work") queue.
func (o *APIOutput) ImportWorkers() []WorkerInfo {
	return slices.DeleteFunc(o.RuntimeWorkers(), func(w WorkerInfo) bool { return w.Runtime != RuntimeImports })
}

// ImportsInTenant reports whether an import's message carries its tenant,
// which its worker restores.
func (o *APIOutput) ImportsInTenant() bool {
	return slices.ContainsFunc(o.ImportWorkers(), func(w WorkerInfo) bool { return w.TenantScoped })
}

// ImporterOf is the @importer class whose routes are in namespace.
func (o *APIOutput) ImporterOf(namespace string) (string, error) {
	for _, rows := range o.ImporterRows {
		if rows.Read.Namespace == namespace {
			return rows.Set, nil
		}
	}
	return "", fmt.Errorf("apigen: %s has an importer's route in %s, and no importer there; load the schema before generating", o.SchemaName, namespace)
}

// ImporterRawBodyCheckImports are what the raw-body checks of the bodies an
// importer's worker writes import.
func (o *APIOutput) ImporterRawBodyCheckImports() ([]RawBodyCheckImport, error) {
	var endpoints []EndpointInfo
	for _, rows := range o.ImporterRows {
		for _, endpoint := range []*EndpointInfo{rows.Find, rows.Create, rows.Update} {
			if endpoint != nil {
				endpoints = append(endpoints, *endpoint)
			}
		}
	}
	return rawBodyCheckImports(endpoints)
}

// importerRows models the functions the worker of an @importer class runs
// for a line: the table's create and update, and the read of the row a
// line's key names.
func (b *tableBuilder) importerRows(rows *ImporterRows) error {
	for _, op := range []struct {
		endpoint *EndpointInfo
		model    func(EndpointInfo) (*TableHandler, error)
	}{
		{rows.Find, func(EndpointInfo) (*TableHandler, error) { return b.importerFind(rows) }},
		{rows.Create, b.handler},
		{rows.Update, b.handler},
	} {
		if op.endpoint == nil {
			continue
		}
		handler, err := op.model(*op.endpoint)
		var left *unservedError
		if errors.As(err, &left) {
			return fmt.Errorf("apigen: the Go server cannot run what the @importer class %s (#820) does for a line: %s", rows.Set, left.reason)
		}
		if err != nil {
			return err
		}
		handler.OfLine = true
		b.info.Handlers = append(b.info.Handlers, *handler)
	}
	return nil
}

// importerFind models the read of the row a line's key names, under the row
// rule an update of it is held to: its result is the view of the row's own
// key.
func (b *tableBuilder) importerFind(rows *ImporterRows) (*TableHandler, error) {
	endpoint := *rows.Read
	to := endpoint.TableOperation()
	owner := rows.Set + "." + rows.Find.Name
	b.operation = rows.Find.Name
	result, err := b.viewOf(owner, "result", endpoint.OutputType, to)
	if err != nil {
		return nil, err
	}
	asView, err := b.view(owner, result, nil)
	if err != nil {
		return nil, err
	}
	tableRows, err := b.tableRows(owner, result)
	if err != nil {
		return nil, err
	}
	var conditions []string
	for _, field := range rows.Find.InputTypeFields {
		column := result.column(field.Name)
		if column == nil {
			return nil, fmt.Errorf("apigen: %s: the key names %s, which is no member of %s", owner, field.Name, to.Type)
		}
		field.GoName = "input." + goutil.GoPublicIdentifier(field.Name)
		condition, err := b.keyCondition(column, field)
		if err != nil {
			return nil, err
		}
		conditions = append(conditions, condition)
	}
	reach, err := b.reach(owner, result, to, []string{"return orm.ErrNotFound"})
	if err != nil {
		return nil, err
	}
	h := &TableHandler{
		Endpoint: *rows.Find,
		Kind:     TableHandlerFind,
		Func:     rows.Find.TableFunc(),
		Type:     to.Type,
		Params:   ", input *types." + rows.Find.InputType,
		Result:   "*types." + endpoint.OutputType,
		Zero:     "nil",
		Rows:     tableRows,
	}
	h.Body = append(h.Body, "where := &orm."+to.Type+"Filter{"+strings.Join(conditions, ", ")+"}")
	h.Body = append(h.Body, reach...)
	h.Body = append(h.Body,
		"row, err := tx.Get"+to.Type+"Repository().FindOne(ctx, where, nil)",
		"if err != nil {",
		"return err",
		"}")
	h.Body = append(h.Body, b.viewLines(asView, "row", "view", true)...)
	h.Body = append(h.Body, "result = &view", "return nil")
	return h, nil
}

// TableHandlerFind is the Kind of an importer's read of the row a line's key
// names (importerFind), which no route serves.
const TableHandlerFind = "find"

// fixed are the conditions of the members an operation's rows must hold
// whoever asks (ir.TableOperation.Fixed), and the statements that declare
// what they compare with.
func (b *tableBuilder) fixed(owner string, result *tableView, to *ir.TableOperation) (lines, conditions []string, err error) {
	for _, fixed := range to.Fixed {
		column := result.column(fixed.Member)
		if column == nil || column.Relation != "" || column.Filter != sqlutil.FilterString {
			return nil, nil, fmt.Errorf("apigen: operation %s: its @tableOperation fixes %s, which is no text of %s", owner, fixed.Member, to.Type)
		}
		name := codegen.ToPascalCase(column.Field)
		lines = append(lines, "fixed"+name+" := "+strconv.Quote(fixed.Value))
		conditions = append(conditions, name+": &orm.StringFilter{Eq: &fixed"+name+"}")
	}
	return lines, conditions, nil
}

// own are the statements that take from view the members only the caller the
// row rule names sees (ir.TableOperation.Own), for a caller another
// permission let read row.
func (b *tableBuilder) own(owner string, result *tableView, to *ir.TableOperation, row, view string) ([]string, error) {
	if len(to.Own) == 0 {
		return nil, nil
	}
	if len(to.By) != 1 {
		return nil, fmt.Errorf("apigen: operation %s: its @tableOperation keeps members of its view to the caller its row rule names, and names %d", owner, len(to.By))
	}
	by := result.column(to.By[0])
	if by == nil || by.Relation != "" || by.Filter != sqlutil.FilterString || !by.Required {
		return nil, fmt.Errorf("apigen: operation %s: its row rule names %s, which is no text every row of %s holds", owner, to.By[0], to.Type)
	}
	b.info.UsesRowSubject = true
	lines := []string{"if " + row + "." + goutil.GoPublicIdentifier(by.Field) + " != runtimesession.GetPrincipalID(ctx) {"}
	for _, member := range to.Own {
		var field *ir.FieldDef
		for _, held := range result.def.Fields {
			if held.Name == member {
				field = held
			}
		}
		held, ok := goMemberOf(b.source.types, "types", field)
		if !ok || field.Required {
			return nil, fmt.Errorf("apigen: operation %s: its @tableOperation keeps %s to the caller its row rule names, and its view cannot leave it out", owner, member)
		}
		none := "nil"
		if !held.nilable {
			none = "*new(" + held.valueType + ")"
			if held.valueType == "string" {
				none = `""`
			}
		}
		lines = append(lines, view+"."+goutil.GoPublicIdentifier(member)+" = "+none)
	}
	return append(lines, "}"), nil
}
