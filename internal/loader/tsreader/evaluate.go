package tsreader

import (
	"encoding/json"
	"math"
	"path"
	"reflect"
	"strconv"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// serviceHandle is the evaluated value of a @superschematic/schema-config service({...})
// sentinel expression.
type serviceHandle struct {
	name        string
	kind        string
	importAlias string

	// sentinel is the sentinel file the handle was imported from, an
	// absolute path, or "" for a service({...}) written in place.
	sentinel string
}

// MarshalJSON renders the handle as the object service({...}) was called
// with, so a decorator argument that carries sentinels reaches
// DecoratorSpec.Apply through the JSON round trip as
// {"name": ..., "kind": ..., "import"?: ...}: the shape the data forms write
// for the same reference.
func (h serviceHandle) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Name   string `json:"name"`
		Kind   string `json:"kind"`
		Import string `json:"import,omitempty"`
	}{Name: h.name, Kind: h.kind, Import: h.importAlias})
}

// maxEvalDepth bounds identifier reach-through so initializer cycles fail
// instead of recursing forever.
const maxEvalDepth = 16

// evaluateExpression statically evaluates a decorator or config argument.
// Only literals are supported: strings (a template literal too, as
// @rawSql's multi-line SQL, whose substitutions are string or number
// constants, as a @query's shared SQL is (D95)), numbers, booleans, null,
// arrays, object literals, enum member references, constants (a const's
// initializer, a service sentinel's service({...}) call among them) and,
// in a decorator argument, classes named as values. Anything computed is
// rejected -- the execution path is the backstop for runtime values.
//
// Results are Go values: string, float64, bool, nil, []any, map[string]any,
// and serviceHandle. Only the null literal evaluates to nil: [] and {}
// evaluate to an empty, non-nil []any and map[string]any, so they marshal
// as the empty list and object the data forms write for the same argument
// (extension-model.md, sections 2 and 4). A class evaluates to the
// map[string]any {"class": name}, the class reference the data forms write
// (ir.ClassRef).
func (w *walker) evaluateExpression(node *astNode) (any, *SchemaError) {
	return w.evaluateExpressionDepth(node, 0)
}

func (w *walker) evaluateExpressionDepth(node *astNode, depth int) (any, *SchemaError) {
	if depth > maxEvalDepth {
		return nil, errorAtNode(node, "argument expression is too deeply nested to evaluate statically")
	}

	switch node.Kind {
	case kindStringLiteral, kindNoSubstitutionTemplate:
		return node.Text(), nil

	case kindNumericLiteral:
		v, err := strconv.ParseFloat(node.Text(), 64)
		if err != nil {
			return nil, errorAtNode(node, "invalid numeric literal %q", node.Text())
		}
		return v, nil

	case kindTrueKeyword:
		return true, nil

	case kindFalseKeyword:
		return false, nil

	case kindNullKeyword:
		return nil, nil

	case kindPrefixUnaryExpression:
		unary := node.AsPrefixUnaryExpression()
		if unary.Operator != kindMinusToken {
			return nil, errorAtNode(node, "unsupported unary operator in argument; only negation of numeric literals is allowed")
		}
		inner, serr := w.evaluateExpressionDepth(unary.Operand, depth+1)
		if serr != nil {
			return nil, serr
		}
		n, ok := inner.(float64)
		if !ok {
			return nil, errorAtNode(node, "negation is only supported on numeric literals")
		}
		return -n, nil

	case kindArrayLiteralExpression:
		elems := node.AsArrayLiteralExpression().Elements
		// Not nil, which would marshal to null (see evaluateExpression).
		out := []any{}
		if elems != nil {
			for _, e := range elems.Nodes {
				v, serr := w.evaluateExpressionDepth(e, depth+1)
				if serr != nil {
					return nil, serr
				}
				out = append(out, v)
			}
		}
		return out, nil

	case kindObjectLiteralExpression:
		props := node.AsObjectLiteralExpression().Properties
		out := make(map[string]any)
		if props != nil {
			for _, p := range props.Nodes {
				if p.Kind != kindPropertyAssignment {
					return nil, errorAtNode(p, "object arguments must use plain property assignments")
				}
				assignment := p.AsPropertyAssignment()
				key, serr := w.evaluatePropertyName(p.Name(), depth+1)
				if serr != nil {
					return nil, serr
				}
				v, serr := w.evaluateExpressionDepth(assignment.Initializer, depth+1)
				if serr != nil {
					return nil, serr
				}
				out[key] = v
			}
		}
		// The data forms write a class reference as {"class": name}, and
		// the shape is reserved in a decorator argument, so TypeScript
		// names the class itself rather than spelling the reference.
		if ref, ok := ir.AsClassRef(out); ok && w.schema != nil {
			return nil, errorAtNode(node, "write the class itself, not { class: %q }: an object whose only key is class is a class reference", ref.Class)
		}
		return out, nil

	case kindAsExpression:
		// A type assertion has no runtime value of its own, so the walk
		// reads through it. SchemaKindName admits any kind string, and a
		// config that still casts an extension kind (`kind: "Catalog" as
		// SchemaKind`) loads the same way (extension-model.md, 6.3).
		return w.evaluateExpressionDepth(node.AsAsExpression().Expression, depth+1)

	case kindPropertyAccessExpression, kindIdentifier:
		return w.evaluateReference(node, depth)

	case kindCallExpression:
		return w.evaluateCall(node, depth)

	case kindTemplateExpression:
		return w.evaluateTemplate(node, depth)

	case kindBinaryExpression:
		return nil, errorAtNode(node, "argument must be a literal; join strings with a template literal whose ${...} are string or number constants, as `${FILTER} AND x`, not with an operator; computed values are read by the execution path, not the static walk")
	}

	return nil, errorAtNode(node, "argument must be a literal: a string, a number, a boolean, null, an array or object of them, an enum member, a class, a const whose initializer is one, or a template literal whose ${...} are string or number constants; computed values are read by the execution path, not the static walk")
}

// templateSubstitutions says what a template literal's ${...} may be, for
// its errors (D95).
const templateSubstitutions = "a template literal's ${...} names a string or number constant: a const declared with a string, a finite number, or a template literal of such constants, in this file or one it imports"

// formatTemplateNumber formats a finite float64 for template literal
// interpolation, normalizing -0 to "0" and refusing NaN and Infinity.
func formatTemplateNumber(n float64) (string, bool) {
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return "", false
	}
	if n == 0 {
		n = 0
	}
	return strconv.FormatFloat(n, 'f', -1, 64), true
}

// evaluateTemplate evaluates a template literal with substitutions, the
// way a @query's SQL shares a fragment with other queries (D95): each
// ${...} is a string or finite number constant, which evaluates through
// its const's initializer to a string, a finite number, or a template
// literal of such constants, and the text is the template's with each in
// place. A substitution that does not evaluate statically, or evaluates
// to anything else (including NaN or Infinity), is refused, saying what
// one may be.
func (w *walker) evaluateTemplate(node *astNode, depth int) (any, *SchemaError) {
	template := node.AsTemplateExpression()
	var b strings.Builder
	b.WriteString(template.Head.Text())
	if template.TemplateSpans != nil {
		for _, span := range template.TemplateSpans.Nodes {
			sub := span.AsTemplateSpan()
			v, serr := w.evaluateExpressionDepth(sub.Expression, depth+1)
			if serr != nil {
				// The reason, located where it is when that is elsewhere: in
				// a constant's initializer, in this file or another.
				reason := serr.Error()
				if file, line, col := locationOfNode(sub.Expression); serr.File == file && serr.Line == line && serr.Col == col {
					reason = serr.Msg
				}
				return nil, errorAtNode(sub.Expression, "${%s} does not evaluate statically (%s); %s", w.nodeText(sub.Expression), reason, templateSubstitutions)
			}
			switch val := v.(type) {
			case string:
				b.WriteString(val)
			case float64:
				text, ok := formatTemplateNumber(val)
				if !ok {
					return nil, errorAtNode(sub.Expression, "${%s} is not a finite number; %s", w.nodeText(sub.Expression), templateSubstitutions)
				}
				b.WriteString(text)
			default:
				return nil, errorAtNode(sub.Expression, "${%s} is %s, not a string or number; %s", w.nodeText(sub.Expression), describeValue(v), templateSubstitutions)
			}
			b.WriteString(sub.Literal.Text())
		}
	}
	return b.String(), nil
}

// describeValue names the kind of an evaluated value, for an error.
func describeValue(v any) string {
	switch v := v.(type) {
	case nil:
		return "null"
	case string:
		return "a string"
	case float64:
		return "a number"
	case bool:
		return "a boolean"
	case []any:
		return "an array"
	case serviceHandle:
		return "a service sentinel"
	case map[string]any:
		if _, ok := ir.AsClassRef(v); ok {
			return "a class"
		}
		return "an object"
	}
	return "an unsupported value"
}

// evaluatePropertyName evaluates an object literal key: identifiers, string
// literals, and computed names that statically evaluate to strings (for
// example [TargetLanguage.TypeScript]).
func (w *walker) evaluatePropertyName(name *astNode, depth int) (string, *SchemaError) {
	if name == nil {
		return "", &SchemaError{Msg: "object property has no name"}
	}
	switch name.Kind {
	case kindIdentifier, kindStringLiteral:
		return name.Text(), nil
	case kindComputedPropertyName:
		v, serr := w.evaluateExpressionDepth(name.AsComputedPropertyName().Expression, depth)
		if serr != nil {
			return "", serr
		}
		s, ok := v.(string)
		if !ok {
			return "", errorAtNode(name, "computed property keys must evaluate to strings")
		}
		return s, nil
	}
	return "", errorAtNode(name, "unsupported object property key")
}

// evaluateReference evaluates an identifier or property access: enum members
// resolve to their literal value; classes to a class reference; const
// variables resolve through their initializer (service sentinels).
func (w *walker) evaluateReference(node *astNode, depth int) (any, *SchemaError) {
	target := node
	if node.Kind == kindPropertyAccessExpression {
		target = node.Name()
	}
	sym := w.checker.GetSymbolAtLocation(target)
	if sym == nil {
		return nil, errorAtNode(node, "cannot resolve %q in argument position", target.Text())
	}
	sym = w.checker.SkipAlias(sym)

	if sym.Flags&symbolFlagsEnumMember != 0 {
		t := w.checker.GetTypeOfSymbol(sym)
		if v, ok := literalValue(t); ok {
			return v, nil
		}
		return nil, errorAtNode(node, "enum member %q has no literal value", sym.Name)
	}

	if sym.Flags&symbolFlagsClass != 0 {
		return w.evaluateClass(node)
	}

	if decl := sym.ValueDeclaration; decl != nil && decl.Kind == kindVariableDeclaration {
		if list := decl.Parent; list != nil && list.Kind == kindVariableDeclarationList && list.Flags&nodeFlagsConst == 0 {
			keyword := "var"
			if list.Flags&nodeFlagsLet != 0 {
				keyword = "let"
			}
			return nil, errorAtNode(node, "%q is declared with %s; the static walk reads a const's initializer, which no assignment changes: declare it const", sym.Name, keyword)
		}
		init := decl.AsVariableDeclaration().Initializer
		if init == nil {
			return nil, errorAtNode(node, "const %q has no initializer to evaluate", sym.Name)
		}
		v, serr := w.evaluateExpressionDepth(init, depth+1)
		if handle, ok := v.(serviceHandle); ok && handle.sentinel == "" {
			if file := getSourceFileOfNode(decl); file != nil && path.Base(file.FileName()) == sentinelFile {
				handle.sentinel = file.FileName()
				v = handle
			}
		}
		return v, serr
	}

	return nil, errorAtNode(node, "%q does not statically evaluate to a literal", sym.Name)
}

// evaluateClass evaluates an identifier or property access naming a class
// (of: Backend) to a class reference, {"class": <declared name>}: the shape
// the data forms write for it, so Apply sees the same value from every form.
// A class declared in another service's package is recorded as an import of
// that package, as a field type from it is, and is named without its
// service. Whether the schema declares or imports the class is a
// verification rule (verify.checkClassRefs), so it holds for the data forms
// too; here the compiler has already resolved the name.
func (w *walker) evaluateClass(node *astNode) (any, *SchemaError) {
	if w.schema == nil {
		return nil, errorAtNode(node, "a class is not a schema.config value")
	}
	id, ok := w.classIdentity(node)
	if !ok {
		return nil, errorAtNode(node, "cannot resolve %q to a class declaration", w.nodeText(node))
	}
	declFile := getSourceFileOfNode(id.decl)
	if declFile == nil || !strings.HasPrefix(declFile.FileName(), w.servicePath+"/") {
		if id.pkg == "" {
			return nil, errorAtNode(node, "class %q is declared outside the service and outside any named package", id.name)
		}
		if w.isAuthoring(id) {
			return nil, errorAtNode(node, "class %q from %s is not a schema class", id.name, w.reg.Naming().Specifier(id.pkg))
		}
		if !w.suppressRecording {
			w.recordImportSymbol(id.pkg, id.name)
		}
	}
	return map[string]any{"class": id.name}, nil
}

// evaluateCall evaluates the one call form the static walk understands: the
// service({...}) sentinel constructor from @superschematic/schema-config.
func (w *walker) evaluateCall(node *astNode, depth int) (any, *SchemaError) {
	call := node.AsCallExpression()
	id, ok := w.identityOf(call.Expression)
	if !ok || !id.is("@superschematic/schema-config", "service") {
		return nil, errorAtNode(node, "function calls are not statically evaluable (only service({...}) sentinels are)")
	}
	if call.Arguments == nil || len(call.Arguments.Nodes) != 1 {
		return nil, errorAtNode(node, "service(...) takes exactly one object literal argument")
	}
	v, serr := w.evaluateExpressionDepth(call.Arguments.Nodes[0], depth+1)
	if serr != nil {
		return nil, serr
	}
	cfg, ok := v.(map[string]any)
	if !ok {
		return nil, errorAtNode(node, "service(...) argument must be an object literal")
	}
	name, _ := cfg["name"].(string)
	kind, _ := cfg["kind"].(string)
	importAlias, _ := cfg["import"].(string)
	if name == "" || kind == "" {
		return nil, errorAtNode(node, "service(...) requires literal name and kind")
	}
	return serviceHandle{name: name, kind: kind, importAlias: importAlias}, nil
}

// literalValue extracts the Go value of a literal type: string, number
// (float64), or boolean.
func literalValue(t *checkerType) (any, bool) {
	if t == nil {
		return nil, false
	}
	flags := t.Flags()
	switch {
	case flags&typeFlagsStringLiteral != 0:
		v := t.AsLiteralType().Value()
		if s, ok := v.(string); ok {
			return s, true
		}
	case flags&typeFlagsNumberLiteral != 0:
		v := t.AsLiteralType().Value()
		// The compiler represents numeric literal values with its own
		// float64-backed number type; read it reflectively to avoid
		// depending on that package.
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Float64 {
			return rv.Float(), true
		}
	case flags&typeFlagsBooleanLiteral != 0:
		if lt, ok := literalTypeValueAny(t); ok {
			if b, isBool := lt.(bool); isBool {
				return b, true
			}
		}
		// Boolean literal types are intrinsics in some compiler versions;
		// fall back to the type's string form.
		return nil, false
	}
	return nil, false
}

// literalTypeValueAny guards AsLiteralType for types whose data may not be a
// literal payload.
func literalTypeValueAny(t *checkerType) (v any, ok bool) {
	defer func() {
		if recover() != nil {
			v, ok = nil, false
		}
	}()
	return t.AsLiteralType().Value(), true
}
