package tsuigen

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/uimodel"
)

// Choice is where the choices of a reference come from (RefersTo, D61):
// the SDK method of its options operation, and of its lookup.
type Choice struct {
	Const  string
	Target string
	Noun   string
	Value  string
	Label  string
	Search bool
	// List and Lookup are the TypeScript of the source's list and lookup
	// functions; Lookup is empty when the options operation has no lookup
	// argument.
	List   string
	Lookup string
	key    string
}

// reference is the source of the choices of a field, at its site, that
// refers to an item of another list, or nil: a field that refers to
// nothing, or whose options operation the API's SDK does not call, which
// the notes say.
func (g *generator) reference(at site, f *uimodel.Field) (*Choice, error) {
	var ref *uimodel.Reference
	var err error
	holder := ""
	if at.owner != nil {
		ref, err = uimodel.FieldReference(g.opts.Schema, g.opts.Dependencies, at.owner, f.Def)
		holder = at.owner.Name + "." + f.Def.Name
	} else {
		ref, err = uimodel.ArgumentReference(g.opts.Schema, g.opts.Dependencies, at.arg)
		holder = "argument " + f.Def.Name
	}
	if err != nil {
		g.note(fmt.Sprintf("%s refers to an item the models ignore: %v", holder, err))
		return nil, nil
	}
	if ref == nil {
		return nil, nil
	}
	return g.choiceOf(holder, ref), nil
}

// choiceOf is the source of ref's choices, added once per options
// operation, value and label.
func (g *generator) choiceOf(holder string, ref *uimodel.Reference) *Choice {
	if ref.Remote() {
		g.note(fmt.Sprintf("%s refers to %s, whose options operation is %s's: only a client of that API lists them", holder, ref.TargetName, ref.OptionsService))
		return nil
	}
	sdkEp, ns, ok := g.endpointOf(ref.Options)
	if !ok {
		g.note(fmt.Sprintf("%s refers to %s, whose options operation %s.%s the SDK does not call", holder, ref.TargetName, ref.OptionsSet.Name, ref.Options.Name))
		return nil
	}
	if ns.IsScopedNS {
		g.note(fmt.Sprintf("%s refers to %s, whose options operation %s is under a scope the form does not know", holder, ref.TargetName, sdkEp.ToolName))
		return nil
	}
	label := ""
	if ref.Label != nil {
		label = ref.Label.Name
	}
	key := sdkEp.ToolName + "|" + ref.Value.Name + "|" + label
	if c, ok := g.choices[key]; ok {
		return c
	}
	base := codegen.LowerFirst(tsutil.ToClassName(ns.Name)) + tsutil.ToClassName(sdkEp.Name)
	if sdkEp.Member != "" {
		base = codegen.LowerFirst(tsutil.ToClassName(ns.Name)) + tsutil.ToClassName(sdkEp.Member) + tsutil.ToClassName(sdkEp.Name)
	}
	name := base + "Choices"
	for i := 2; g.consts[name] != "" && g.consts[name] != "choices "+key; i++ {
		name = base + "Choices" + strconv.Itoa(i)
	}
	g.consts[name] = "choices " + key
	c := &Choice{Const: name, Target: ref.TargetName, Noun: ref.Noun, Value: ref.Value.Name, Label: label, Search: ref.Search != nil, key: key}
	limit := ""
	if sdkEp.Page != nil {
		limit = strconv.Itoa(sdkEp.Page.MaxLimit)
	}
	values := func(arg string, expr string) map[string]string {
		out := map[string]string{}
		if arg != "" {
			out[arg] = expr
		}
		if limit != "" {
			out["limit"] = limit
		}
		return out
	}
	search := ""
	if ref.Search != nil {
		search = ref.Search.Name
	}
	toChoices := fmt.Sprintf(".then(result => toChoices(result, %s%s))", tsutil.Quote(c.Value), labelArg(label))
	c.List = fmt.Sprintf("(sdk: %s, search?: string, signal?: AbortSignal) => %s%s", g.pkg.SDKClass, g.call("sdk", ns, sdkEp, values(search, "search"), "", "", "", "signal"), toChoices)
	if ref.Lookup != nil {
		c.Lookup = fmt.Sprintf("(sdk: %s, values: readonly string[], signal?: AbortSignal) => %s%s", g.pkg.SDKClass, g.call("sdk", ns, sdkEp, values(ref.Lookup.Name, "[...values]"), "", "", "", "signal"), toChoices)
	}
	g.choices[key] = c
	return c
}

func labelArg(label string) string {
	if label == "" {
		return ""
	}
	return ", " + tsutil.Quote(label)
}

// endpointOf is the SDK's endpoint of the schema's operation op, and its
// namespace.
func (g *generator) endpointOf(op *ir.FieldDef) (sdkgen.EndpointInfo, sdkgen.NamespaceInfo, bool) {
	var handler string
	for _, ep := range g.opts.API.Endpoints {
		if ep.Operation == op && !ep.IsWebhook {
			handler = ep.HandlerName
			break
		}
	}
	if handler == "" {
		return sdkgen.EndpointInfo{}, sdkgen.NamespaceInfo{}, false
	}
	for _, ns := range g.opts.SDK.Namespaces {
		for _, ep := range ns.AllEndpoints() {
			if ep.OperationID == handler {
				return ep, ns, true
			}
		}
	}
	return sdkgen.EndpointInfo{}, sdkgen.NamespaceInfo{}, false
}

// call is the TypeScript of the call of ep's SDK method on client: each
// argument the method takes, in its order, from values by the argument's
// name (undefined for one values lacks), input and files for an
// operation's input and its files, and query spread into the method's
// query object beside its query parameters.
func (g *generator) call(client string, ns sdkgen.NamespaceInfo, ep sdkgen.EndpointInfo, values map[string]string, input, files, query, signal string) string {
	target, args := methodCall(client, ns, ep, values, input, files, query)
	if ep.Encrypted && apigen.EncryptedBodyMethod(ep.Method) {
		args = append(args, "{ signal: "+signal+" }")
	} else {
		args = append(args, signal)
	}
	return target + "(" + strings.Join(args, ", ") + ")"
}

// methodCall is the method of ep on client, the SDK's or its live
// client's, whose members are named alike, and the arguments the method
// takes before its options, as call describes them.
func methodCall(client string, ns sdkgen.NamespaceInfo, ep sdkgen.EndpointInfo, values map[string]string, input, files, query string) (string, []string) {
	value := func(name string) string {
		if expr, ok := values[name]; ok {
			return expr
		}
		return "undefined"
	}
	target := member(client, tsutil.ToCamelCase(ns.Name))
	if ns.IsScopedNS {
		target += "(" + value(scopeArgument(ns, ep)) + " as never)"
	}
	if ep.Member != "" {
		target = member(target, ep.Member)
	}
	target = member(target, ep.Name)
	var args []string
	for _, p := range ep.PathParams {
		if ns.IsScopedNS && p.TSName == ns.ScopeParamName {
			continue
		}
		args = append(args, value(p.Name)+" as never")
	}
	queryObject := func() string {
		var props []string
		if query != "" {
			props = append(props, "..."+query)
		}
		for _, q := range ep.QueryParams {
			if expr, ok := values[q.Name]; ok {
				props = append(props, property(q.Name)+": "+expr)
			}
		}
		if expr, ok := values["limit"]; ok && ep.Page != nil {
			props = append(props, "limit: "+expr)
		}
		if len(props) == 0 {
			return "{}"
		}
		return "{ " + strings.Join(props, ", ") + " }"
	}
	if ep.HasFileUpload {
		if ep.HasInput {
			args = append(args, orUndefined(input)+" as never")
		}
		args = append(args, orEmpty(files)+" as never")
		if len(ep.QueryParams) > 0 {
			args = append(args, queryObject()+" as never")
		}
	} else {
		if ep.HasInput {
			args = append(args, orUndefined(input)+" as never")
		} else {
			for _, a := range ep.ScalarArgs {
				args = append(args, value(a.Name)+" as never")
			}
		}
		if ep.HasQuery() {
			args = append(args, queryObject()+" as never")
		}
	}
	return target, args
}

// scopeArgument is the name of the argument a scoped namespace's
// constructor takes.
func scopeArgument(ns sdkgen.NamespaceInfo, ep sdkgen.EndpointInfo) string {
	for _, p := range ep.PathParams {
		if p.TSName == ns.ScopeParamName {
			return p.Name
		}
	}
	return ns.ScopeParamName
}

func orUndefined(expr string) string {
	if expr == "" {
		return "undefined"
	}
	return expr
}

func orEmpty(expr string) string {
	if expr == "" {
		return "{}"
	}
	return expr
}
