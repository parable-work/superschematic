package tsuigen

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/uimodel"
)

// Operation is the model of one operation's form: its arguments beside
// its input, its input's form, and the call of its SDK method.
type Operation struct {
	// Const is the model's name, <namespace><Operation>Operation; Tool the
	// operation as its tool is named, accounts.signUp.
	Const  string
	Tool   string
	Title  string
	Method string
	// Permissions are the ones the route requires.
	Permissions []string
	// Fields are the TypeScript literals of its arguments beside its
	// input, each with where the method sends it.
	Fields []string
	// Input is its input's form, empty without one; InputOptional marks
	// an input the operation may be called without.
	Input         string
	InputOptional bool
	// Record is the record model of its result's object type, empty for
	// any other result.
	Record string
	// Submit is the TypeScript of its submit function.
	Submit string
	// values are the TypeScript of each argument beside the input, by
	// its name, as submit reads them.
	values map[string]string
}

// PermissionsLiteral is the permissions as a TypeScript array.
func (o *Operation) PermissionsLiteral() string {
	quoted := make([]string, len(o.Permissions))
	for i, p := range o.Permissions {
		quoted[i] = tsutil.Quote(p)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// operations builds the model of each operation the SDK calls, with the
// forms of their inputs and the records of their results.
func (g *generator) operations() error {
	sdkEndpoints := map[string]struct {
		ep sdkgen.EndpointInfo
		ns sdkgen.NamespaceInfo
	}{}
	for _, ns := range g.opts.SDK.Namespaces {
		for _, ep := range ns.AllEndpoints() {
			sdkEndpoints[ep.OperationID] = struct {
				ep sdkgen.EndpointInfo
				ns sdkgen.NamespaceInfo
			}{ep, ns}
		}
	}
	for _, api := range g.opts.API.Endpoints {
		found, ok := sdkEndpoints[api.HandlerName]
		if api.IsWebhook || api.Operation == nil || !ok {
			continue
		}
		op, reason, err := g.operation(api, found.ep, found.ns)
		if err != nil {
			return err
		}
		if reason != "" {
			g.note(fmt.Sprintf("no form for %s: %s", found.ep.ToolName, reason))
			continue
		}
		g.pkg.Operations = append(g.pkg.Operations, op)
		g.modeled[api.Operation] = modeled{op: op, ep: found.ep, ns: found.ns}
	}
	return nil
}

// operation builds the model of the operation api serves, which the SDK
// calls as ep, or the reason it has none.
func (g *generator) operation(api apigen.EndpointInfo, ep sdkgen.EndpointInfo, ns sdkgen.NamespaceInfo) (*Operation, string, error) {
	switch {
	case ep.FileDownload != nil:
		return nil, "it answers a file, which no record holds", nil
	case ep.BinaryStream != nil:
		return nil, "it answers a stream, which no record holds", nil
	}
	o := &Operation{
		Tool:          ep.ToolName,
		Title:         ep.Title,
		Method:        ep.Method,
		Permissions:   append([]string(nil), ep.RequiredPerms...),
		InputOptional: ep.HasInput && !ep.InputRequired,
	}
	if o.Title == "" {
		o.Title = uimodel.Humanize(api.Operation.Name)
	}
	base := codegen.LowerFirst(tsutil.ToClassName(ns.Name))
	if ep.Member != "" {
		base += tsutil.ToClassName(ep.Member)
	}
	o.Const = base + tsutil.ToClassName(ep.Name) + "Operation"
	if err := g.claim(o.Const, "the operation "+ep.ToolName); err != nil {
		return nil, "", err
	}

	names := map[string]string{}
	if ep.HasInput {
		input := g.schemas.ObjectType(api.InputType)
		if input == nil {
			return nil, fmt.Sprintf("its input %s is not an object type", api.InputType), nil
		}
		form, err := g.formOf(input, ep.HasFileUpload)
		if err != nil {
			return nil, "", err
		}
		form.Validator = "validate" + form.TSType
		o.Input = form.Const
		for _, field := range input.Fields {
			names[field.Name] = "its input's field " + field.Name
		}
	}

	args := map[string]*ir.ArgumentDef{}
	for _, arg := range api.Operation.Arguments {
		args[arg.Name] = arg
	}
	values := map[string]string{}
	addArg := func(name, location string) error {
		arg := args[name]
		if arg == nil {
			return fmt.Errorf("tsuigen: %s: argument %s is not among the operation's", ep.ToolName, name)
		}
		if other, taken := names[name]; taken {
			return errTaken{fmt.Sprintf("argument %s and %s share a form field's name", name, other)}
		}
		names[name] = "argument " + name
		field := g.formBuilder.ArgumentField(arg)
		literal, err := g.fieldLiteral(field, site{arg: arg, location: location})
		if err != nil {
			return err
		}
		o.Fields = append(o.Fields, literal)
		values[name] = member("v.args", name)
		return nil
	}
	var err error
	for _, p := range ep.PathParams {
		if err = addArg(p.Name, "path"); err != nil {
			break
		}
	}
	if err == nil && !ep.HasInput {
		for _, a := range ep.ScalarArgs {
			if err = addArg(a.Name, "body"); err != nil {
				break
			}
		}
	}
	if err == nil {
		for _, q := range ep.QueryParams {
			// A list's sort is a list view's, which sends it with the page.
			if q.Sort != nil {
				continue
			}
			if err = addArg(q.Name, "query"); err != nil {
				break
			}
		}
	}
	if taken, ok := err.(errTaken); ok {
		return nil, taken.reason, nil
	}
	if err != nil {
		return nil, "", err
	}

	if result := g.schemas.ObjectType(api.OutputType); result != nil && !api.OutputIsMap && !api.OutputIsArrayOfArrays {
		o.Record = g.recordName(g.recordBuilder.RecordOf(result).Type.Name)
	}
	input, files := "", ""
	if ep.HasInput {
		input = "v.input"
	}
	if ep.HasFileUpload {
		files = "v.files"
	}
	o.values = values
	o.Submit = fmt.Sprintf("(sdk: %s, v: OperationValue, signal?: AbortSignal) => %s", g.pkg.SDKClass, g.call("sdk", ns, ep, values, input, files, "v.query", "signal"))
	return o, "", nil
}

// errTaken is an operation whose argument shares a name with another
// member of its form, which then has none.
type errTaken struct{ reason string }

func (e errTaken) Error() string { return e.reason }
