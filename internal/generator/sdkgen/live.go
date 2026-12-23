package sdkgen

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/template"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The live client's files (#698), written beside the SDK of an API with a
// @subscribable operation: the store, which knows no UI library; the client
// typed from the schema, a query per subscribable operation and its
// arguments; and React's binding, a hook per subscribable operation and one
// per write.
const (
	LiveStoreFile = "store.ts"
	LiveFile      = "live.ts"
	LiveReactFile = "react.ts"
)

// ReactTypesVersion is the @types/react the SDK's devDependencies pin, which
// tsc checks react.ts against; react itself is an optional peer.
const ReactTypesVersion = "19.2.18"

// liveFiles are the live client's files, in the order they are written.
var liveFiles = []struct{ template, file string }{
	{"store.tmpl", LiveStoreFile},
	{"live.tmpl", LiveFile},
	{"react.tmpl", LiveReactFile},
}

// liveHelperHooks are the names react.ts declares beside the operations'
// hooks; an operation whose hook would take one is named with its namespace.
var liveHelperHooks = map[string]bool{
	"useLiveQuery": true,
	"useLiveWrite": true,
}

// LiveClient is the live client of an SDK (#698): one class per namespace
// holding a query per subscribable operation, and React's hooks.
type LiveClient struct {
	// ClassName is the client's class (FixtureSubApiLive), ProviderName
	// the React provider handing it down (FixtureSubApiLiveProvider) and
	// HookName the hook reading it (useFixtureSubApiLive).
	ClassName, ProviderName, HookName string
	// ReadsName is the interface of every live read, by its operation, with
	// its arguments and result (FixtureSubApiReads), which a write's
	// optimistic change is typed by; WritesName the interface of every
	// write, by its operation, with the reads it touches
	// (FixtureSubApiWrites).
	ReadsName, WritesName string
	// Namespaces are the SDK's namespaces with a live read or a write, by
	// name.
	Namespaces []LiveNamespace
}

// LiveNamespace is one namespace's live reads and writes.
type LiveNamespace struct {
	// Name is the namespace's name, File its file under namespaces/ without
	// the extension, Property the SDK's member holding it and ClassName the
	// SDK's class of it (OrdersNamespace).
	Name, File, Property, ClassName string
	// LiveClassName is the live client's class of it (OrdersLive).
	LiveClassName string
	// ScopeParamName is the scope a scoped namespace takes, "" for one
	// that takes none: the SDK's member is then a method of it.
	ScopeParamName string
	// Reads are the namespace's live reads, Writes its writes.
	Reads  []LiveRead
	Writes []LiveWrite
}

// HasReads reports whether the namespace has a live read, and so a class in
// live.ts.
func (n LiveNamespace) HasReads() bool { return len(n.Reads) > 0 }

// LiveRead is a @subscribable operation the live client reads.
type LiveRead struct {
	// Name is the operation's method, Subscribe the SDK's subscribe method
	// whose stream the store shares, and Hook its React hook.
	Name, Subscribe, Hook string
	// Operation is the store key's operation: the namespace and the
	// method (orders.getOrder).
	Operation string
	// Params are the subscribe method's parameters before its options.
	Params []LiveParam
	// Delta is how the store applies a delta subscription's frames (#927):
	// "row" for a single result, "rows" for a list keyed by each row's
	// id; "" for a snapshot subscription, whose every result replaces the
	// one before.
	Delta string
	// Tables are the tables the operation watches, by their names in the
	// database (its @subscribable's resolved watches): a write of one marks
	// the read's results stale (#698).
	Tables []string
	// MinIntervalMs is the subscription's minIntervalMs: how long the
	// server may wait after a change before it runs the operation again.
	MinIntervalMs int
	// Paged marks a @paginated operation (D60), which the live client also
	// reads a page at a time, each page a subscription (#698): its
	// <name>Pages method and PagesHook.
	Paged bool
	// PagesHook is a paged read's hook of its pages (use<Name>Pages).
	PagesHook string
}

// DataType is the TypeScript type of the read's result, below the
// namespace's class: what its subscribe method yields, or a list of it for
// a delta list, whose subscribe method yields a row at a time (#927) that
// the store gathers into the list.
func (r LiveRead) DataType(className string) string {
	streamed := fmt.Sprintf("Streamed<%s['%s']>", className, r.Subscribe)
	if r.Delta == "rows" {
		return streamed + "[]"
	}
	return streamed
}

// PagesName is a paged read's method of its pages: <name>Pages.
func (r LiveRead) PagesName() string { return r.Name + "Pages" }

// PagesArgs is a paged read's arguments for one page: its own, but its
// query parameters, its last, with the page's cursor.
func (r LiveRead) PagesArgs() string {
	var args []string
	for i, p := range r.Params {
		if i == len(r.Params)-1 {
			args = append(args, "{ ..."+p.Name+", cursor }")
			continue
		}
		args = append(args, p.Name)
	}
	return strings.Join(args, ", ")
}

// ArgsTuple is the read's store arguments as a TypeScript tuple type, a
// scoped namespace's scope first: what a write's optimistic change of the
// read is given beside each result.
func (r LiveRead) ArgsTuple(className, scope string) string {
	var parts []string
	if scope != "" {
		parts = append(parts, scope+": string")
	}
	for i, p := range r.Params {
		optional := ""
		if p.Optional {
			optional = "?"
		}
		parts = append(parts, fmt.Sprintf("%s%s: MethodArgs<%s['%s']>[%d]", p.Name, optional, className, r.Subscribe, i))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// Signature is the parameters of the read's live method and hook, typed as
// the subscribe method's below the namespace's class, after scope, a scoped
// namespace's scope ("" for none).
func (r LiveRead) Signature(className, scope string) string {
	var params []string
	if scope != "" {
		params = append(params, scope+": string")
	}
	for i, p := range r.Params {
		optional := ""
		if p.Optional {
			optional = "?"
		}
		params = append(params, fmt.Sprintf("%s%s: MethodArgs<%s['%s']>[%d]", p.Name, optional, className, r.Subscribe, i))
	}
	return strings.Join(params, ", ")
}

// Args is the read's arguments, after first when it is not "".
func (r LiveRead) Args(first string) string {
	var args []string
	if first != "" {
		args = append(args, first)
	}
	for _, p := range r.Params {
		args = append(args, p.Name)
	}
	return strings.Join(args, ", ")
}

// LiveParam is a parameter of a subscribe method.
type LiveParam struct {
	Name     string
	Optional bool
}

// LiveWrite is an operation that writes (any method but GET, but for a
// behavior operation that writes nothing, #1360), which React's binding
// gives a hook.
type LiveWrite struct {
	// Path is the method below its namespace (status.transition for a
	// behavior operation, D103), and Hook its React hook.
	Path, Hook string
	// Operation names the write in the live client: the namespace and the
	// path (orders.updateOrder).
	Operation string
	// Table is the table the write changes ("" for one that names none):
	// the results of the reads that watch it are marked stale while the
	// write is unanswered (#698).
	Table string
	// Touches are the operations of the reads whose results the write's
	// optimistic change may edit: those that watch Table, or every read of
	// the API for a write that names no table.
	Touches []string
	// Idempotent marks an @idempotent write (D140): a retry of it sends the
	// key its first send did, in the options argument at OptionsIndex.
	Idempotent   bool
	OptionsIndex int
}

// TouchesType is the union of the operations the write's optimistic change
// may edit, as a TypeScript type: never for none.
func (w LiveWrite) TouchesType() string {
	if len(w.Touches) == 0 {
		return "never"
	}
	quoted := make([]string, len(w.Touches))
	for i, op := range w.Touches {
		quoted[i] = "'" + op + "'"
	}
	return strings.Join(quoted, " | ")
}

// Method is the SDK's type of the write's method, below the namespace's
// class: OrdersNamespace['updateOrder'] or
// OrdersNamespace['status']['transition'].
func (w LiveWrite) Method(className string) string {
	var b strings.Builder
	b.WriteString(className)
	for _, part := range strings.Split(w.Path, ".") {
		b.WriteString("['" + part + "']")
	}
	return b.String()
}

// liveDelta is how the store applies the operation's delta frames, and
// whether the live client reads it: a delta subscription of a single result
// or of a plain list, not of a page, a map or a list of lists, whose rows
// the delta frames do not address. A snapshot subscription of a page is
// read, and read a page at a time (LiveRead.Paged).
func liveDelta(e EndpointInfo) (string, bool) {
	if e.Subscribable == nil {
		return "", false
	}
	if e.Subscribable.Mode != ir.SubscribableModeDelta {
		return "", true
	}
	switch {
	case e.Page != nil || e.OutputIsMap || e.OutputIsArrayOfArrays:
		return "", false
	case e.OutputIsArray:
		return "rows", true
	default:
		return "row", true
	}
}

// DecodesDeltaRow reports whether the subscribe method of a delta list
// decodes a single row: each item frame of a delta subscription carries one
// row of the list (#927).
func (e EndpointInfo) DecodesDeltaRow() bool {
	delta, ok := liveDelta(e)
	return ok && delta == "rows" && e.HasOutputParser
}

// subscribeParams are the parameters of the endpoint's subscribe method
// before its options, as namespace.tmpl writes them: the path parameters
// but a scoped namespace's scope, the scalar arguments of an endpoint
// without an input, and the query object.
func subscribeParams(e EndpointInfo, ns NamespaceInfo) []LiveParam {
	var params []LiveParam
	for _, p := range e.PathParams {
		if ns.IsScopedNS && p.TSName == ns.ScopeParamName {
			continue
		}
		params = append(params, LiveParam{Name: p.TSName})
	}
	if len(e.ScalarArgs) > 0 && !e.HasInput {
		for _, arg := range e.ScalarArgs {
			params = append(params, LiveParam{Name: tsutil.ToCamelCase(arg.Name), Optional: !arg.Required})
		}
	}
	if e.HasQuery() {
		params = append(params, LiveParam{Name: "params", Optional: true})
	}
	return params
}

// writeTable is the table an operation writes, by its name in the database:
// a @tableOperation's (D106) but a projection's, which is never written, or
// a behavior operation's that writes (D103); "" for any other.
func writeTable(op *ir.FieldDef) string {
	if op == nil {
		return ""
	}
	if top := op.TableOperation; top != nil && !top.Projection && top.Kind != ir.TableOperationRead && top.Kind != ir.TableOperationList {
		return top.Type
	}
	if b := op.BehaviorOperation; b != nil && b.Writes {
		return b.Type
	}
	return ""
}

// readsByPost reports whether an operation is a read its route takes as a
// POST (#1360): a behavior operation whose declaration writes nothing, such
// as Tree's subtree, which sends its parameters in a body.
func readsByPost(op *ir.FieldDef) bool {
	return op != nil && op.BehaviorOperation != nil && !op.BehaviorOperation.Writes
}

// watchedTables are the tables a @subscribable operation watches, each
// once, in the order verification resolved them.
func watchedTables(cfg *ir.SubscribableConfig) []string {
	var tables []string
	for _, w := range cfg.ResolvedWatches {
		if !slices.Contains(tables, w.Table) {
			tables = append(tables, w.Table)
		}
	}
	return tables
}

// optionsIndex is the index of a method's options argument, the last it
// takes, as namespace.tmpl writes it: after its path parameters but a
// scoped namespace's scope, its input or its scalar arguments, and its
// query object.
func optionsIndex(e EndpointInfo, scope string) int {
	n := 0
	for _, p := range e.PathParams {
		if scope != "" && p.TSName == scope {
			continue
		}
		n++
	}
	if e.HasInput {
		n++
	} else {
		n += len(e.ScalarArgs)
	}
	if e.HasQuery() {
		n++
	}
	return n
}

// LiveReadSignature is a read of an API's live client as a site's code
// calls it (#698).
type LiveReadSignature struct {
	// Operation is the read's namespace, as the client's member of it, and
	// its operation: product.listProducts, called as
	// live.product.listProducts(...).
	Operation string
	// Tool is the operation's tool name, product.listProducts, which
	// names its model in the API's form and record models (#699).
	Tool string
	// NoArguments reports whether the read may be called with no argument:
	// it takes no path parameter and no required argument, only its
	// optional query object, if any.
	NoArguments bool
}

// LiveReadSignatures returns the reads of the live client beside the
// TypeScript SDK of the API schema, sorted by operation: each
// @subscribable operation but a delta subscription of a page, a map or a
// list of lists (liveDelta). It reads the schema alone, so a site's
// scaffold can name an API's reads without generating the API.
func LiveReadSignatures(schema *ir.Schema) []LiveReadSignature {
	if schema == nil {
		return nil
	}
	var reads []LiveReadSignature
	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		namespace := codegen.OperationNamespace(set.Name)
		member := tsutil.ToCamelCase(namespace)
		for _, op := range set.Operations {
			if op == nil || !liveReadable(op) {
				continue
			}
			reads = append(reads, LiveReadSignature{
				Operation:   member + "." + op.Name,
				Tool:        apigen.ToolName(namespace, op.Name),
				NoArguments: takesNoArguments(op),
			})
		}
	}
	slices.SortFunc(reads, func(a, b LiveReadSignature) int { return strings.Compare(a.Operation, b.Operation) })
	return reads
}

// liveReadable is liveDelta's choice read from the operation: whether the
// live client reads it.
func liveReadable(op *ir.FieldDef) bool {
	if op.Subscribable == nil {
		return false
	}
	if op.Subscribable.Mode != ir.SubscribableModeDelta {
		return true
	}
	return op.Page == nil && !op.TypeRef.IsMap && !op.TypeRef.IsArrayOfArrays
}

// takesNoArguments reports whether an operation may be read with no
// argument: its path names no parameter, so its namespace takes no scope
// either, and each of its arguments is an optional query parameter, which
// the subscribe method's optional query object holds with its page and its
// filter. A required query parameter counts, since the server refuses a
// read without it.
func takesNoArguments(op *ir.FieldDef) bool {
	if op.RestPath == "" || strings.Contains(op.RestPath, "{") {
		return op.RestPath == "" && len(op.Arguments) == 0
	}
	for _, arg := range op.Arguments {
		if arg == nil || !arg.IsQuery || arg.Required {
			return false
		}
	}
	return true
}

// buildLive is the live client of an SDK with a @subscribable operation, nil
// for one without.
func buildLive(output *SDKOutput) *LiveClient {
	if !output.HasSubscribableEndpoints {
		return nil
	}
	base := strings.TrimSuffix(output.SDKClassName, "SDK")
	live := &LiveClient{
		ClassName:    base + "Live",
		ProviderName: base + "LiveProvider",
		HookName:     "use" + base + "Live",
		ReadsName:    base + "Reads",
		WritesName:   base + "Writes",
	}
	for _, ns := range output.Namespaces {
		info := LiveNamespace{
			Name:          ns.Name,
			File:          strings.ToLower(ns.Name),
			Property:      tsutil.ToCamelCase(ns.Name),
			ClassName:     ns.ClassName,
			LiveClassName: tsutil.ToClassName(ns.Name) + "Live",
		}
		if ns.IsScopedNS {
			info.ScopeParamName = ns.ScopeParamName
		}
		for _, e := range ns.Endpoints {
			delta, ok := liveDelta(e)
			if !ok {
				continue
			}
			minInterval := ir.DefaultSubscribableMinIntervalMs
			if e.Subscribable.MinIntervalMs != nil {
				minInterval = *e.Subscribable.MinIntervalMs
			}
			read := LiveRead{
				Name:          e.Name,
				Subscribe:     e.SubscribeName(),
				Hook:          "use" + codegen.ToPascalCase(e.Name),
				Operation:     ns.Name + "." + e.Name,
				Params:        subscribeParams(e, ns),
				Delta:         delta,
				Tables:        watchedTables(e.Subscribable),
				MinIntervalMs: minInterval,
			}
			if e.Page != nil && delta == "" && len(read.Params) > 0 && read.Params[len(read.Params)-1].Name == "params" {
				read.Paged = true
				read.PagesHook = read.Hook + "Pages"
			}
			info.Reads = append(info.Reads, read)
		}
		for _, e := range ns.Endpoints {
			if w, ok := liveWrite(ns.Name, e, info.ScopeParamName); ok {
				info.Writes = append(info.Writes, w)
			}
		}
		for _, member := range ns.Members {
			for _, e := range member.Endpoints {
				// A member's methods take no scope (MemberData).
				if w, ok := liveWrite(ns.Name, e, ""); ok {
					info.Writes = append(info.Writes, w)
				}
			}
		}
		if len(info.Reads) > 0 || len(info.Writes) > 0 {
			live.Namespaces = append(live.Namespaces, info)
		}
	}
	touchReads(live)
	nameHooks(live)
	return live
}

// liveWrite is the write of an endpoint that writes (LiveWrite), whose
// positional arguments leave out scope when it is not "". A read that is a
// POST has no hook, as a GET that is not @subscribable has none.
func liveWrite(namespace string, e EndpointInfo, scope string) (LiveWrite, bool) {
	if e.Method == "GET" || e.Method == "HEAD" || e.ReadsByPost {
		return LiveWrite{}, false
	}
	path := e.MethodPath()
	w := LiveWrite{
		Path:      path,
		Hook:      "use" + codegen.ToPascalCase(strings.ReplaceAll(path, ".", "_")),
		Operation: namespace + "." + path,
		Table:     e.WriteTable,
	}
	if e.Idempotent != nil {
		w.Idempotent = true
		w.OptionsIndex = optionsIndex(e, scope)
	}
	return w, true
}

// touchReads sets each write's Touches: the reads that watch the table it
// writes, or every read for a write that names no table.
func touchReads(live *LiveClient) {
	var all []LiveRead
	for _, ns := range live.Namespaces {
		all = append(all, ns.Reads...)
	}
	for i := range live.Namespaces {
		for j := range live.Namespaces[i].Writes {
			w := &live.Namespaces[i].Writes[j]
			w.Touches = nil
			for _, r := range all {
				if w.Table == "" || slices.Contains(r.Tables, w.Table) {
					w.Touches = append(w.Touches, r.Operation)
				}
			}
		}
	}
}

// nameHooks names each hook with its namespace when its name alone is taken
// twice, by a hook of another namespace or by one react.ts declares.
func nameHooks(live *LiveClient) {
	counts := map[string]int{}
	for _, ns := range live.Namespaces {
		for _, r := range ns.Reads {
			counts[r.Hook]++
			if r.Paged {
				counts[r.PagesHook]++
			}
		}
		for _, w := range ns.Writes {
			counts[w.Hook]++
		}
	}
	taken := func(hook string) bool {
		return counts[hook] > 1 || liveHelperHooks[hook] || hook == live.HookName
	}
	qualify := func(ns LiveNamespace, hook string) string {
		return "use" + tsutil.ToClassName(ns.Name) + strings.TrimPrefix(hook, "use")
	}
	for i := range live.Namespaces {
		ns := &live.Namespaces[i]
		for j := range ns.Reads {
			if taken(ns.Reads[j].Hook) {
				ns.Reads[j].Hook = qualify(*ns, ns.Reads[j].Hook)
			}
			if ns.Reads[j].Paged && taken(ns.Reads[j].PagesHook) {
				ns.Reads[j].PagesHook = qualify(*ns, ns.Reads[j].PagesHook)
			}
		}
		for j := range ns.Writes {
			if taken(ns.Writes[j].Hook) {
				ns.Writes[j].Hook = qualify(*ns, ns.Writes[j].Hook)
			}
		}
	}
}

// writeLive writes the live client's files when the SDK has one, and
// removes the ones a build with a @subscribable operation left otherwise.
func writeLive(renderer *codegen.FileGenerator, output *SDKOutput, outputDir string, customFuncs template.FuncMap) error {
	for _, f := range liveFiles {
		path := filepath.Join(outputDir, f.file)
		if output.Live == nil {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("failed to remove %s: %w", f.file, err)
			}
			continue
		}
		if err := generateFile(renderer, f.template, path, output, customFuncs); err != nil {
			return fmt.Errorf("failed to generate %s: %w", f.file, err)
		}
	}
	return nil
}
