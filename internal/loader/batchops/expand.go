// Package batchops adds the operations a batch option (#819) and an export
// option (#820) ask for to the operation set that writes the option.
//
// A @tableOperation({ batch: true }) update or delete, and an operation a
// @behaviorOperations set's batch names, gain a sibling in their set:
//
//	batchUpdateIssue(input: UpdateIssueBatchInput): UpdateIssueBatchResult
//	POST issues/batch-update-issue
//
// whose input is the ids, the one-row operation's body for each of them and
// what to do at a row that fails, and whose result says how each row went.
// A list with @tableOperation({ export: true }) gains
//
//	exportIssues(filter: ...): a stream of IssueView, one JSON value a line
//	GET issues/export-issues
//
// Each carries the clause, the service clause, the middleware, the
// idempotency and the audience of the operation it repeats, which it names
// in its marker (ir.FieldDef.BatchOperation, ExportOperation), so every
// check the pass makes of an authored operation holds for it, and the
// OpenAPI document, the SDKs, the permission catalog and the tool documents
// read it as any other. Only the servers know better: they route it to a
// handler that runs the operation it names, once for each id or each page.
//
// The loader runs it once the behavior sets hold their operations
// (behaviorops.Expand) and before the rest of the pass, and the pass runs
// Problems again over the result.
package batchops

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// jsonScalar is the scalar of a value no type describes: a problem's
// details and its field errors.
const jsonScalar = "Generic.JSON"

// ExportContentType is the media type of an export (#820): one JSON value a
// line.
const ExportContentType = "application/x-ndjson"

// BatchName is the name of the operation that runs op for each id
// (batchUpdateIssue).
func BatchName(op string) string { return "batch" + codegen.ToPascalCase(op) }

// ExportName is the name of the operation that streams the rows of the list
// op: export in place of its list (exportIssues for listIssues), or before
// its name (exportOverdue for overdue).
func ExportName(op string) string {
	if rest, ok := strings.CutPrefix(op, "list"); ok && rest != "" && strings.ToUpper(rest[:1]) == rest[:1] {
		return "export" + rest
	}
	return "export" + codegen.ToPascalCase(op)
}

// BatchPath is the route of a batch of op, routed at path, whose {key}
// names the row: the collection the row is in, and the batch's name
// (issues/{id} is issues/batch-update-issue; teams/{teamId}/issues/{id} is
// teams/{teamId}/issues/batch-update-issue). What follows the key is the
// row's own, so it goes with it, but for a parameter, which holds the row
// to its parent and stays.
func BatchPath(path, key, op string) string {
	var kept []string
	after := false
	for _, segment := range strings.Split(strings.Trim(path, "/"), "/") {
		switch {
		case segment == "{"+key+"}":
			after = true
		case !after || strings.HasPrefix(segment, "{"):
			kept = append(kept, segment)
		}
	}
	return strings.Join(append(kept, codegen.ToKebabCase(BatchName(op))), "/")
}

// behaviorBatchPath is the route of a batch of a behavior's operation: the
// use's own, as an operation of the table as a whole is routed (D104), with
// the row's key gone (order/status/batch-transition).
func behaviorBatchPath(path, key string) string {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	kept := segments[:0:0]
	for _, segment := range segments {
		if segment != "{"+key+"}" {
			kept = append(kept, segment)
		}
	}
	kept[len(kept)-1] = "batch-" + kept[len(kept)-1]
	return strings.Join(kept, "/")
}

// added is one operation to add, beside the operation it repeats.
type added struct {
	set    *ir.OperationSet
	beside *ir.FieldDef
	op     *ir.FieldDef
}

// plan is what the options of an API's sets ask for.
type plan struct {
	ops   []added
	types []*ir.TypeDef
	enums []*ir.EnumDef
	// owner says which operation each type is for, by the type's name.
	owner    map[string]string
	problems []string
}

func (p *plan) refuse(format string, args ...any) {
	p.problems = append(p.problems, fmt.Sprintf(format, args...))
}

// Problems are what keeps the API's batch and export options from being
// served, each a message that names the operation. It reads api before or
// after Expand. db is the API's database, nil when the loader could not
// read it, of which the pass says why.
func Problems(api, db *ir.Schema) []string {
	return planOf(api, db).problems
}

// Expand adds the operations and the types api's batch and export options
// ask for, once Problems finds none, and returns the scalar names the added
// types use, so the caller can hydrate any api did not hold. It may run
// again on its own output.
func Expand(api, db *ir.Schema) []string {
	p := planOf(api, db)
	if len(p.problems) > 0 || len(p.ops) == 0 {
		return nil
	}
	for _, set := range api.OperationSets {
		if set == nil || !slices.ContainsFunc(p.ops, func(a added) bool { return a.set == set }) {
			continue
		}
		var out []*ir.FieldDef
		for _, op := range set.Operations {
			if repeats(op) {
				continue
			}
			out = append(out, op)
			for _, a := range p.ops {
				if a.set == set && a.beside == op {
					out = append(out, a.op)
				}
			}
		}
		set.Operations = out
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
	for _, td := range p.types {
		td.Owner = api.Name
		api.Types[td.Name] = td
	}
	for _, ed := range p.enums {
		ed.Owner = api.Name
		api.Enums[ed.Name] = ed
	}
	if len(p.types) == 0 || api.Scalars[jsonScalar] != nil {
		return nil
	}
	api.Scalars[jsonScalar] = &ir.ScalarDef{Name: jsonScalar}
	return []string{jsonScalar}
}

// repeats reports whether op is one Expand added.
func repeats(op *ir.FieldDef) bool {
	return op != nil && (op.BatchOperation != nil || op.ExportOperation != nil)
}

func planOf(api, db *ir.Schema) *plan {
	p := &plan{owner: map[string]string{}}
	if api == nil {
		return p
	}
	// How many batches name their types for one operation name: two sets
	// that each batch an update name theirs for the set too.
	named := map[string]int{}
	for _, set := range api.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op != nil && op.TableOperation != nil && op.TableOperation.Batch != nil {
				named[codegen.ToPascalCase(op.Name)]++
			}
		}
	}
	for _, set := range api.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op == nil || op.TableOperation == nil {
				continue
			}
			if op.TableOperation.Batch != nil {
				base := codegen.ToPascalCase(op.Name)
				if named[base] > 1 {
					base = codegen.ToPascalCase(set.Name) + base
				}
				p.tableBatch(api, db, set, op, base)
			}
			if op.TableOperation.Export {
				p.export(set, op)
			}
		}
		if set.IsBehaviorOperations() {
			p.behaviorBatches(set)
		}
	}
	p.names(api)
	return p
}

// tableBatch plans the batch of a @tableOperation. The kind of the
// operation is the pass's to fill, so the method and the shape are read
// here as it reads them; what it refuses of the operation itself is left to
// it.
func (p *plan) tableBatch(api, db *ir.Schema, set *ir.OperationSet, op *ir.FieldDef, base string) {
	owner := set.Name + "." + op.Name
	batch := op.TableOperation.Batch
	if batch.Max < 0 || batch.Max > ir.MaxBatchRows {
		p.refuse("%s: its batch names max %d; a batch takes from 1 to %d rows, and %d when it names none", owner, batch.Max, ir.MaxBatchRows, ir.DefaultBatchRows)
		return
	}
	switch method := strings.ToUpper(op.HTTPMethod); {
	case op.TableOperation.Member != "":
		p.refuse("%s: batch repeats an update, a delete or a restore for each id, and this one adds or removes a member of %s; leave batch out", owner, op.TableOperation.Member)
		return
	case method != "PATCH" && method != "DELETE" && !restores(op):
		p.refuse("%s: batch repeats an update (PATCH), a delete (DELETE) or a restore (a POST whose path ends in /restore) for each id, and this is a %s; leave batch out", owner, method)
		return
	case set.Encrypted || op.Encrypted:
		p.refuse("%s: batch on an encrypted operation, whose payload is one row's; leave batch out", owner)
		return
	}
	if db == nil {
		return
	}
	view := typeOf(api, op.TypeRef.Name)
	if view == nil || view.Source == nil || op.TypeRef.IsArray {
		return
	}
	table := db.Types[view.Source.Target[strings.LastIndex(view.Source.Target, ".")+1:]]
	if table == nil {
		return
	}
	key := ""
	for _, field := range table.Fields {
		if field != nil && field.Key {
			key = field.Name
		}
	}
	var input *ir.ArgumentDef
	for _, arg := range op.Arguments {
		if arg != nil && !strings.Contains(op.RestPath, "{"+arg.Name+"}") {
			input = arg
		}
	}
	if argument(op, key) == nil || !strings.Contains(op.RestPath, "{"+key+"}") {
		return
	}
	p.batch(set, op, batch, key, input, base, BatchPath(op.RestPath, key, op.Name))
}

// restores reports whether op is a restore as the pass will read it
// (#1360): a POST whose path ends in /restore. One that holds no key is
// refused by the pass, or is no batch's below.
func restores(op *ir.FieldDef) bool {
	return strings.EqualFold(op.HTTPMethod, "POST") && strings.HasSuffix(strings.TrimRight(op.RestPath, "/"), "/"+ir.TableOperationRestoreSegment)
}

// behaviorBatches plans the batches a @behaviorOperations set names, once
// it holds its operations: one the pass refused to fill has none, and its
// refusal is the finding.
func (p *plan) behaviorBatches(set *ir.OperationSet) {
	named := set.BehaviorOperations.Batch
	if len(named) == 0 || !slices.ContainsFunc(set.Operations, func(op *ir.FieldDef) bool { return op != nil && op.BehaviorOperation != nil }) {
		return
	}
	var takes []string
	for _, op := range set.Operations {
		if op != nil && op.BehaviorOperation != nil && batchRefusal(op) == "" {
			takes = append(takes, op.Name)
		}
	}
	slices.Sort(takes)
	first := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(named)) {
		config := named[name]
		at := fmt.Sprintf("%s: @behaviorOperations(%s) batch names %q", set.Name, set.BehaviorOperations.Type, name)
		var op *ir.FieldDef
		for _, held := range set.Operations {
			if held != nil && held.BehaviorOperation != nil && (held.Name == name || dotted(held) == name) {
				op = held
			}
		}
		switch {
		case op == nil:
			p.refuse("%s, which is not a served operation of %s (a batch takes: %s)", at, set.BehaviorOperations.Type, strings.Join(takes, ", "))
		case first[op.Name] != "":
			p.refuse("%s and %q, which are one operation", at, first[op.Name])
		case batchRefusal(op) != "":
			p.refuse("%s, %s; leave it out", at, batchRefusal(op))
		case config != nil && (config.Max < 0 || config.Max > ir.MaxBatchRows):
			p.refuse("%s with max %d; a batch takes from 1 to %d rows, and %d when it names none", at, config.Max, ir.MaxBatchRows, ir.DefaultBatchRows)
		default:
			first[op.Name] = name
			key := op.BehaviorOperation.Key
			base := op.BehaviorOperation.Type + codegen.ToPascalCase(op.Name)
			p.batch(set, op, config, key, argument(op, ir.BehaviorInputArgument), base, behaviorBatchPath(op.RestPath, key))
		}
	}
}

// dotted is a behavior operation's name as an option's key writes it, the
// use's member and the operation: status.transition.
func dotted(op *ir.FieldDef) string {
	return strings.TrimSuffix(op.Name, codegen.ToPascalCase(op.BehaviorOperation.Operation)) + "." + op.BehaviorOperation.Operation
}

// batchRefusal says why a behavior's operation takes no batch, and is empty
// for one that does.
func batchRefusal(op *ir.FieldDef) string {
	switch bo := op.BehaviorOperation; {
	case bo.Table:
		return "an operation of the table as a whole, which names no row to repeat it for"
	case bo.View || !bo.Writes || !strings.EqualFold(op.HTTPMethod, "POST"):
		return "which reads, and a batch repeats a write"
	}
	return ""
}

// batch plans the batch of op, whose path parameter key names the row and
// whose body, if it takes one, is input.
func (p *plan) batch(set *ir.OperationSet, op *ir.FieldDef, config *ir.BatchConfig, key string, input *ir.ArgumentDef, base, path string) {
	least, limit := 1, config.EffectiveMax()
	inputType, rowType, resultType := base+"BatchInput", base+"BatchRow", base+"BatchResult"
	keyRef := argument(op, key).TypeRef

	in := &ir.TypeDef{
		Name: inputType, Role: ir.RoleAPIInput, Origin: ir.OriginBatch,
		Comment: fmt.Sprintf("The rows a batch of %s runs on, and what it does to each.", op.Name),
		Fields: []*ir.FieldDef{{
			Name: ir.BatchIDsMember, Required: true, Origin: ir.OriginBatch,
			Comment: fmt.Sprintf("The %s of each row, in the order the rows are written: 1 to %d, each once.", key, limit),
			TypeRef: ir.TypeRef{Name: keyRef.Name, IsArray: true, ElemNonNull: true},
			// The types' own validation refuses a request of no row or of too
			// many, in every language, and the documents say the limit.
			ValidateListMin: &least, ValidateListMax: &limit,
		}},
	}
	if input != nil {
		in.Fields = append(in.Fields, &ir.FieldDef{
			Name: ir.BatchInputMember, Required: true, Origin: ir.OriginBatch,
			Comment: fmt.Sprintf("What %s takes, the same for every row.", op.Name),
			TypeRef: input.TypeRef,
		})
	}
	in.Fields = append(in.Fields, &ir.FieldDef{
		Name: ir.BatchOnErrorMember, Origin: ir.OriginBatch,
		Comment: "What a row that is refused does to the batch: abort, the default, keeps none of the rows; continue keeps the others.",
		TypeRef: ir.TypeRef{Name: ir.BatchOnErrorType},
	})

	row := &ir.TypeDef{
		Name: rowType, Role: ir.RoleEmbeddedStruct, Origin: ir.OriginBatch,
		Comment: fmt.Sprintf("How one row of a batch of %s went.", op.Name),
		Fields: []*ir.FieldDef{
			{Name: "id", Required: true, Origin: ir.OriginBatch, TypeRef: ir.TypeRef{Name: keyRef.Name}, Comment: "The row's " + key + "."},
			{Name: "ok", Required: true, Origin: ir.OriginBatch, TypeRef: ir.TypeRef{Name: "boolean"}, Comment: "Whether the row was written."},
		},
	}
	if op.TypeRef.Name != "" {
		row.Fields = append(row.Fields, &ir.FieldDef{Name: "value", Origin: ir.OriginBatch, TypeRef: op.TypeRef, Comment: fmt.Sprintf("What %s answers for the row, when it was written.", op.Name)})
	}
	row.Fields = append(row.Fields, &ir.FieldDef{Name: "problem", Origin: ir.OriginBatch, TypeRef: ir.TypeRef{Name: ir.BatchProblemType}, Comment: fmt.Sprintf("What %s refuses the row with, when it was not.", op.Name)})

	result := &ir.TypeDef{
		Name: resultType, Role: ir.RoleEmbeddedStruct, Origin: ir.OriginBatch,
		Comment: fmt.Sprintf("How each row of a batch of %s went.", op.Name),
		Fields: []*ir.FieldDef{{
			Name: ir.BatchResultsMember, Required: true, Origin: ir.OriginBatch,
			Comment: "One entry for each id, in the order the request names them.",
			TypeRef: ir.TypeRef{Name: rowType, IsArray: true, ElemNonNull: true},
		}},
	}
	if len(p.types) == 0 {
		p.shared()
	}
	for _, td := range []*ir.TypeDef{in, row, result} {
		p.owner[td.Name] = set.Name + "." + op.Name
		p.types = append(p.types, td)
	}

	out := sibling(op)
	out.Name = BatchName(op.Name)
	out.Comment = fmt.Sprintf("Runs %s for each id of the request, in one transaction.", op.Name)
	out.TypeRef, out.Required = ir.TypeRef{Name: resultType}, true
	out.HTTPMethod, out.RestPath = "POST", path
	out.Arguments = nil
	for _, arg := range op.Arguments {
		if arg != nil && arg != input && arg.Name != key {
			out.Arguments = append(out.Arguments, arg)
		}
	}
	out.Arguments = append(out.Arguments, &ir.ArgumentDef{Name: ir.BatchInputArgument, TypeRef: ir.TypeRef{Name: inputType}, Required: true})
	out.Origin = ir.OriginBatch
	out.BatchOperation = &ir.BatchOperation{Operation: op.Name, Key: key, Max: limit, Input: input != nil}
	out.Middleware = bounded(set, op)
	p.ops = append(p.ops, added{set: set, beside: op, op: out})
}

// bounded is op's middleware for its batch: with a @timeout, when op takes
// an Idempotency-Key and has none (#819). A route without one runs as long
// as it takes, and a key is held for DefaultIdempotencyInFlightSeconds: a
// repeat after that runs again beside the first. One row's request is over
// long before. A batch is as long as its rows, and with onError continue the
// repeat would write the rows the first had not reached twice. So its time
// is what the key is held for: past it the batch is rolled back, and a
// repeat runs it once. An op with a @timeout holds its key as long.
func bounded(set *ir.OperationSet, op *ir.FieldDef) *ir.MiddlewareConfig {
	if op.Idempotent == nil || set.Middleware != nil && set.Middleware.Timeout != nil || op.Middleware != nil && op.Middleware.Timeout != nil {
		return op.Middleware
	}
	var out ir.MiddlewareConfig
	if op.Middleware != nil {
		out = *op.Middleware
	}
	seconds := ir.DefaultIdempotencyInFlightSeconds
	out.Timeout = &seconds
	return &out
}

// shared plans the types every batch of the API shares.
func (p *plan) shared() {
	p.owner[ir.BatchOnErrorType], p.owner[ir.BatchProblemType] = "a batch", "a batch"
	p.enums = append(p.enums, &ir.EnumDef{
		Name: ir.BatchOnErrorType, Origin: ir.OriginBatch,
		Comment: "What a row that is refused does to a batch.",
		Values: []ir.EnumValueDef{
			{Name: "Abort", SerializedAs: ir.BatchOnErrorAbort, Comment: "Every row of the batch is rolled back, and the answer is the refused row's."},
			{Name: "Continue", SerializedAs: ir.BatchOnErrorContinue, Comment: "The refused row alone is rolled back, and the answer says how each row went."},
		},
	})
	p.types = append(p.types, &ir.TypeDef{
		Name: ir.BatchProblemType, Role: ir.RoleEmbeddedStruct, Origin: ir.OriginBatch,
		Comment: "Why a batch did not write one of its rows: the problem the row's own request would have been answered with.",
		Fields: []*ir.FieldDef{
			{Name: "status", Required: true, Origin: ir.OriginBatch, TypeRef: ir.TypeRef{Name: "number"}, Comment: "The HTTP status the row's own request would have been answered with."},
			{Name: "title", Required: true, Origin: ir.OriginBatch, TypeRef: ir.TypeRef{Name: "string"}, Comment: "The status's name."},
			{Name: "detail", Required: true, Origin: ir.OriginBatch, TypeRef: ir.TypeRef{Name: "string"}, Comment: "What was refused, for a person."},
			{Name: "code", Origin: ir.OriginBatch, TypeRef: ir.TypeRef{Name: "string"}, Comment: "What was refused, for a program."},
			{Name: "details", Origin: ir.OriginBatch, TypeRef: ir.TypeRef{Name: jsonScalar}, Comment: "What the refusal says beside its detail, as its code defines it."},
			{Name: "errors", Origin: ir.OriginBatch, TypeRef: ir.TypeRef{Name: jsonScalar}, Comment: "The input's field errors, by path."},
		},
	})
}

// export plans the export of a list.
func (p *plan) export(set *ir.OperationSet, op *ir.FieldDef) {
	owner := set.Name + "." + op.Name
	switch {
	case !strings.EqualFold(op.HTTPMethod, "GET") || !op.TypeRef.IsArray:
		p.refuse("%s: export streams the rows of a list, a GET whose result is a list of views, and this is none; leave export out", owner)
		return
	case set.Encrypted || op.Encrypted:
		p.refuse("%s: export on an encrypted operation, whose payload is sealed whole; leave export out", owner)
		return
	}
	out := sibling(op)
	out.Name = ExportName(op.Name)
	out.Comment = fmt.Sprintf("Streams every row %s lists, one JSON value a line.", op.Name)
	out.RestPath = strings.Trim(op.RestPath, "/") + "/" + codegen.ToKebabCase(out.Name)
	out.Page = nil
	out.Origin = ir.OriginExport
	out.ExportOperation = &ir.ExportOperation{Operation: op.Name}
	out.HTTPBinaryStream = &ir.HTTPBinaryStreamDef{ContentType: ExportContentType}
	p.ops = append(p.ops, added{set: set, beside: op, op: out})
}

// sibling is a copy of op without what is its own alone: its markers, its
// documents and its events.
func sibling(op *ir.FieldDef) *ir.FieldDef {
	out := *op
	out.Title, out.Purpose, out.Description = "", "", ""
	out.Docs, out.MCP = nil, nil
	out.TableOperation, out.BehaviorOperation = nil, nil
	out.Subscribable, out.MCPEvent = nil, nil
	return &out
}

// names refuses the operations and the types whose names the API holds
// already.
func (p *plan) names(api *ir.Schema) {
	for _, a := range p.ops {
		for _, held := range a.set.Operations {
			if held != nil && !repeats(held) && held.Name == a.op.Name {
				option := "batch"
				if a.op.ExportOperation != nil {
					option = "export"
				}
				p.refuse("%s.%s: its %s adds the operation %s, and %s holds one of that name; rename it", a.set.Name, a.beside.Name, option, a.op.Name, a.set.Name)
			}
		}
	}
	imported := map[string]bool{}
	for _, imp := range api.Imports {
		for _, name := range imp.Types {
			imported[name] = true
		}
	}
	seen := map[string]string{}
	check := func(name string) {
		taken := imported[name] || api.Unions[name] != nil || api.Inputs[name] != nil || api.Scalars[name] != nil
		if td := api.Types[name]; td != nil && td.Origin != ir.OriginBatch {
			taken = true
		}
		if ed := api.Enums[name]; ed != nil && ed.Origin != ir.OriginBatch {
			taken = true
		}
		switch {
		case taken:
			p.refuse("%s: its batch adds the type %s, and %s declares or imports one of that name; rename it", p.owner[name], name, api.Name)
		case seen[name] != "":
			p.refuse("%s: its batch adds the type %s, and so does another operation's; rename one", p.owner[name], name)
		}
		seen[name] = p.owner[name]
	}
	for _, td := range p.types {
		check(td.Name)
	}
	for _, ed := range p.enums {
		check(ed.Name)
	}
}

// Document gives each operation Expand added the documents of the one it
// repeats, which the pass has filled by then (D111): its title, its
// description and its capability, each said of a batch or an export, and
// its tool. A batch is a tool wherever the one-row operation is one, under
// the same policy; an export is none, since a tool's answer is read whole.
func Document(api *ir.Schema) {
	for _, set := range api.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if !repeats(op) {
				continue
			}
			row := api.RepeatedOperation(op)
			if row == nil {
				continue
			}
			batch := op.BatchOperation != nil
			if op.Docs == nil && row.Docs != nil {
				docs := *row.Docs
				description := strings.TrimSuffix(strings.TrimSpace(docs.Description), ".") + "."
				if batch {
					docs.Title += ", in a batch"
					docs.Description = description + fmt.Sprintf(" Runs so for each of up to %d ids, in one transaction, and answers how each row went; a refused row rolls the others back unless onError is continue.", op.BatchOperation.Max)
					// The pointers are into the one-row operation's arguments.
					docs.IdempotencyKeyPointers, docs.ExpectedRevisionPointers = nil, nil
				} else {
					docs.Title += ", as a stream"
					docs.Description = description + " Streams every row, one JSON value a line, and ends with a line that says how many."
				}
				cut := strings.LastIndex(docs.Capability, ".") + 1
				docs.Capability = docs.Capability[:cut] + codegen.ToKebabCase(op.Name)
				op.Docs = &docs
			}
			if op.MCP != nil {
				continue
			}
			switch {
			case !batch:
				op.MCP = &ir.OperationMCP{Hidden: true, HiddenReason: "It streams every row; a tool reads " + row.Name + " a page at a time."}
			case row.MCP != nil:
				mcp := *row.MCP
				// The generators fill these from the documents above.
				mcp.Name, mcp.Description, mcp.Icon = "", "", nil
				if !mcp.Hidden {
					mcp.Handle = "batch_" + mcp.Handle
				}
				op.MCP = &mcp
			}
		}
	}
}

func typeOf(api *ir.Schema, name string) *ir.TypeDef {
	if td := api.Types[name]; td != nil {
		return td
	}
	return api.Inputs[name]
}

func argument(op *ir.FieldDef, name string) *ir.ArgumentDef {
	for _, arg := range op.Arguments {
		if arg != nil && arg.Name == name {
			return arg
		}
	}
	return nil
}
