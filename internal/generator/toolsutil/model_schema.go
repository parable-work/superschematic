package toolsutil

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	ir "github.com/parable-work/superschematic/ir"
)

// ModelInputSchema is the input schema a model is shown for one tool,
// derived from its parameter schema. The parameter schema stays the
// contract a server validates and dispatches with; this is presentation
// only.
//
//   - Short is what a model sees by default. A shape used more than once
//     is written once under $defs, descriptions that only restate a name
//     are left out, and so are the vendor keys. When the definition would
//     exceed its budget, the largest named shapes are abbreviated to a
//     stub: an open object whose description names it.
//   - Full has every abbreviated shape spelled out under $defs, under the
//     same names, so a consumer can expand any of them on request. It is
//     nil when nothing is abbreviated.
type ModelInputSchema struct {
	Short       json.RawMessage
	Full        json.RawMessage
	Abbreviated []string
}

type modelKind int

const (
	modelOther modelKind = iota
	modelScalar
	modelShape // a named object type or union
)

// modelNode is one property of the parameter schema with its nullability
// and its field's description separated from its shape, so a shape can be
// written once and referenced.
type modelNode struct {
	name     string
	kind     modelKind
	nullable bool
	// useDescription is the field's description of a named shape, written
	// beside the reference (or over the shape's own when it is inline).
	useDescription string
	keywords       map[string]any
	props          map[string]*modelNode
	required       []string
	items          *modelNode
	values         *modelNode // typed map values
	closed         bool       // additionalProperties: false
	oneOf          []*modelNode
}

func newModelNode(property JSONSchemaProperty) *modelNode {
	node := &modelNode{keywords: map[string]any{}, nullable: property.Nullable}
	description := property.Description
	if property.TypeName != "" && property.DescribedUse {
		node.useDescription = description
		description = property.TypeDescription
	} else if property.GeneratedDescription {
		description = ""
	}
	if description != "" {
		node.keywords["description"] = description
	}
	switch property.Type {
	case "any":
		node.keywords["type"] = slices.Clone(jsonValueTypes)
		if property.anyNull {
			node.keywords["type"] = append(slices.Clone(jsonValueTypes), "null")
		}
	case "":
	default:
		node.keywords["type"] = property.Type
	}
	setString := func(key, value string) {
		if value != "" {
			node.keywords[key] = value
		}
	}
	setString("format", property.Format)
	setString("pattern", property.Pattern)
	if len(property.Enum) > 0 {
		node.keywords["enum"] = append([]string(nil), property.Enum...)
	}
	for key, value := range map[string]*int{
		"minLength": property.MinLength, "maxLength": property.MaxLength,
		"minItems": property.MinItems, "maxItems": property.MaxItems,
	} {
		if value != nil {
			node.keywords[key] = *value
		}
	}
	if property.Minimum != nil {
		node.keywords["minimum"] = *property.Minimum
	}
	if property.Maximum != nil {
		node.keywords["maximum"] = *property.Maximum
	}
	if property.Properties != nil {
		node.props = make(map[string]*modelNode, len(property.Properties))
		for name, child := range property.Properties {
			node.props[name] = newModelNode(child)
		}
		node.required = append([]string(nil), property.Required...)
	}
	if property.Items != nil {
		node.items = newModelNode(*property.Items)
	}
	if additional := property.AdditionalProperties; additional != nil {
		if additional.Schema != nil {
			node.values = newModelNode(*additional.Schema)
		} else if additional.Bool != nil && !*additional.Bool {
			node.closed = true
		}
	}
	for _, member := range property.OneOf {
		node.oneOf = append(node.oneOf, newModelNode(member))
	}
	switch {
	case property.TypeName != "":
		node.name, node.kind = property.TypeName, modelShape
	case property.ScalarType != "" && node.props == nil && node.items == nil && node.values == nil && node.oneOf == nil:
		node.name, node.kind = property.ScalarType, modelScalar
	}
	return node
}

func (n *modelNode) children(visit func(*modelNode)) {
	for _, name := range sortedNodeKeys(n.props) {
		visit(n.props[name])
	}
	if n.items != nil {
		visit(n.items)
	}
	if n.values != nil {
		visit(n.values)
	}
	for _, member := range n.oneOf {
		visit(member)
	}
}

func sortedNodeKeys(values map[string]*modelNode) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// modelRenderer writes nodes as JSON Schema. A node whose name is in defs
// is written as a $ref to that definition; a name in stubs is defined by
// its stub instead of its shape.
type modelRenderer struct {
	canonical map[string]*modelNode
	defs      map[string]bool
	stubs     map[string]bool
}

func (r *modelRenderer) use(node *modelNode) any {
	if node.name != "" && r.defs[node.name] && r.canonical[node.name] != nil {
		var result map[string]any
		ref := map[string]any{"$ref": "#/$defs/" + node.name}
		if node.nullable {
			result = map[string]any{"anyOf": []any{ref, map[string]any{"type": "null"}}}
		} else {
			result = ref
		}
		if node.useDescription != "" {
			result["description"] = node.useDescription
		}
		return result
	}
	body := r.body(node)
	if node.useDescription != "" {
		body["description"] = node.useDescription
	}
	if node.nullable {
		applyNullable(body)
	}
	return body
}

// body writes a node's shape without its nullability or its field's
// description.
func (r *modelRenderer) body(node *modelNode) map[string]any {
	result := make(map[string]any, len(node.keywords)+5)
	for key, value := range node.keywords {
		result[key] = value
	}
	if node.props != nil {
		properties := make(map[string]any, len(node.props))
		for name, child := range node.props {
			properties[name] = r.use(child)
		}
		result["properties"] = properties
		if len(node.required) > 0 {
			result["required"] = node.required
		}
	}
	if node.items != nil {
		result["items"] = r.use(node.items)
	}
	if node.values != nil {
		result["additionalProperties"] = r.use(node.values)
	} else if node.closed {
		result["additionalProperties"] = false
	}
	if node.oneOf != nil {
		members := make([]any, 0, len(node.oneOf))
		for _, member := range node.oneOf {
			members = append(members, r.use(member))
		}
		result["oneOf"] = members
	}
	return result
}

// applyNullable adds null to an inline shape as JSONSchemaProperty's
// encoding does: to its type, its enum and its oneOf members, or as a
// member of a oneOf without a type.
func applyNullable(body map[string]any) {
	switch typed := body["type"].(type) {
	case string:
		if typed == "null" {
			return
		}
		body["type"] = []string{typed, "null"}
	case []string:
		if !slices.Contains(typed, "null") {
			body["type"] = append(slices.Clone(typed), "null")
		}
		return
	default:
		if members, ok := body["oneOf"].([]any); ok {
			body["oneOf"] = append(slices.Clone(members), map[string]any{"type": "null"})
		}
		return
	}
	if values, ok := body["enum"].([]string); ok {
		withNull := make([]any, 0, len(values)+1)
		for _, value := range values {
			withNull = append(withNull, value)
		}
		body["enum"] = append(withNull, nil)
	}
	if members, ok := body["oneOf"].([]any); ok {
		body["oneOf"] = append(slices.Clone(members), map[string]any{"type": "null"})
	}
}

func abbreviatedStub(node *modelNode) map[string]any {
	what := "its fields"
	if node.oneOf != nil {
		what = "its shapes"
	}
	return map[string]any{
		"type":        "object",
		"description": fmt.Sprintf("Abbreviated. Request the full schema of %q to see %s.", node.name, what),
	}
}

// schema writes the root with every definition it reaches.
func (r *modelRenderer) schema(root *modelNode) map[string]any {
	result := r.body(root)
	definitions := map[string]any{}
	var reach func(any)
	reach = func(value any) {
		switch typed := value.(type) {
		case map[string]any:
			if ref, ok := typed["$ref"].(string); ok {
				name := strings.TrimPrefix(ref, "#/$defs/")
				if _, seen := definitions[name]; seen {
					return
				}
				if r.stubs[name] {
					definitions[name] = abbreviatedStub(r.canonical[name])
					return
				}
				body := r.body(r.canonical[name])
				definitions[name] = body
				reach(body)
				return
			}
			for _, child := range typed {
				reach(child)
			}
		case []any:
			for _, child := range typed {
				reach(child)
			}
		}
	}
	reach(result)
	if len(definitions) > 0 {
		result["$defs"] = definitions
	}
	return result
}

func encodeModelJSON(value any) []byte {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		panic(fmt.Sprintf("encode model input schema: %v", err))
	}
	return bytes.TrimRight(buffer.Bytes(), "\n")
}

func modelJSONChars(value any) int {
	return utf8.RuneCount(encodeModelJSON(value))
}

// BuildModelInputSchema derives the model-facing schema from a tool's
// parameter schema. fixedChars is the size of the rest of the definition
// (ModelDefinitionFixedChars); the schema is abbreviated until fixedChars
// plus the schema fit in budgetChars, or until no named shape is left to
// abbreviate.
func BuildModelInputSchema(parameters JSONSchemaObject, fixedChars, budgetChars int) ModelInputSchema {
	root := newModelNode(JSONSchemaProperty{
		Type: parameters.Type, Properties: parameters.Properties, Required: parameters.Required,
		AdditionalProperties: closedObject(),
	})
	root.name, root.kind = "", modelOther

	// Group every use of a name by its exact shape. One shape per name is
	// the canonical one that may become a definition; a use with another
	// shape (a scalar with its own validation, a union member with its
	// discriminator fixed) stays inline.
	uses := map[string]map[string][]*modelNode{}
	plain := &modelRenderer{canonical: map[string]*modelNode{}, defs: map[string]bool{}}
	var collect func(*modelNode)
	collect = func(node *modelNode) {
		if node.name != "" {
			shape := string(encodeModelJSON(plain.body(node)))
			if uses[node.name] == nil {
				uses[node.name] = map[string][]*modelNode{}
			}
			uses[node.name][shape] = append(uses[node.name][shape], node)
		}
		node.children(collect)
	}
	collect(root)

	canonical := map[string]*modelNode{}
	count := map[string]int{}
	shapeChars := map[string]int{}
	for name, shapes := range uses {
		best := ""
		for shape, nodes := range shapes {
			if best == "" || len(nodes) > len(shapes[best]) || (len(nodes) == len(shapes[best]) && shape < best) {
				best = shape
			}
		}
		canonical[name] = shapes[best][0]
		count[name] = len(shapes[best])
		shapeChars[name] = utf8.RuneCountInString(best)
		for shape, nodes := range shapes {
			if shape != best {
				for _, node := range nodes {
					node.name = ""
				}
			}
		}
	}

	// A shape used twice or more is written once. A scalar is, only when
	// that is shorter than repeating it.
	shared := map[string]bool{}
	for name, node := range canonical {
		if count[name] < 2 {
			continue
		}
		if node.kind == modelScalar {
			reference := utf8.RuneCountInString(fmt.Sprintf(`{"$ref":"#/$defs/%s"}`, name))
			entry := utf8.RuneCountInString(name) + 4 + shapeChars[name]
			if count[name]*shapeChars[name] <= count[name]*reference+entry {
				continue
			}
		}
		shared[name] = true
	}

	render := func(stubs map[string]bool, full bool) map[string]any {
		defs := make(map[string]bool, len(shared)+len(stubs))
		for name := range shared {
			defs[name] = true
		}
		for name := range stubs {
			defs[name] = true
		}
		renderer := &modelRenderer{canonical: canonical, defs: defs}
		if !full {
			renderer.stubs = stubs
		}
		return renderer.schema(root)
	}

	// Abbreviate the named shapes that carry the most of their own content
	// first, measured with every named shape inside them written as a
	// reference, so a container stays visible while the large shapes it
	// holds are cut.
	everyShape := map[string]bool{}
	for name, node := range canonical {
		if node.kind == modelShape {
			everyShape[name] = true
		}
	}
	selfMeasure := &modelRenderer{canonical: canonical, defs: everyShape}
	candidates := make([]string, 0, len(everyShape))
	selfChars := map[string]int{}
	for name := range everyShape {
		candidates = append(candidates, name)
		selfChars[name] = modelJSONChars(selfMeasure.body(canonical[name]))
	}
	sort.Slice(candidates, func(left, right int) bool {
		if selfChars[candidates[left]] != selfChars[candidates[right]] {
			return selfChars[candidates[left]] > selfChars[candidates[right]]
		}
		return candidates[left] < candidates[right]
	})

	stubs := map[string]bool{}
	short := render(stubs, false)
	for _, name := range candidates {
		if fixedChars+modelJSONChars(short) <= budgetChars {
			break
		}
		if !reachableShapes(root, canonical, stubs)[name] {
			continue
		}
		stubs[name] = true
		short = render(stubs, false)
	}

	result := ModelInputSchema{Short: encodeModelJSON(short)}
	if defs, ok := short["$defs"].(map[string]any); ok {
		for name := range stubs {
			if _, present := defs[name]; present {
				result.Abbreviated = append(result.Abbreviated, name)
			}
		}
	}
	sort.Strings(result.Abbreviated)
	if len(result.Abbreviated) > 0 {
		result.Full = encodeModelJSON(render(stubs, true))
	}
	return result
}

// reachableShapes lists the names a schema still shows (in full or as a
// stub) once the names in stubs are abbreviated.
func reachableShapes(root *modelNode, canonical map[string]*modelNode, stubs map[string]bool) map[string]bool {
	seen := map[string]bool{}
	var walk func(*modelNode)
	walk = func(node *modelNode) {
		if node.name != "" {
			if seen[node.name] && canonical[node.name] == node {
				return
			}
			seen[node.name] = true
			if stubs[node.name] {
				return
			}
		}
		node.children(walk)
	}
	walk(root)
	return seen
}

// ModelDefinitionFixedChars is the length of everything in a visible
// tool's definition apart from its input schema, as compact JSON: its
// handle as the name, and its description followed by when to use the
// tool and when not to, the way an MCP server that renders the guidance
// into the description writes it. BuildModelInputSchema takes it as
// fixedChars.
func ModelDefinitionFixedChars(handle, description, useWhen, doNotUseWhen string) int {
	var text strings.Builder
	text.WriteString(strings.TrimSpace(description))
	for _, line := range [][2]string{{"Use when", useWhen}, {"Do not use when", doNotUseWhen}} {
		if value := strings.TrimSpace(line[1]); value != "" {
			text.WriteString("\n" + line[0] + ": " + value)
		}
	}
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(map[string]string{"name": handle, "description": text.String()})
	// The schema joins the object as `,"input_schema":<schema>`.
	return utf8.RuneCount(bytes.TrimSpace(encoded.Bytes())) + len(`,"input_schema":`)
}

// modelInputSchemaFor is the model-facing schema of a visible tool under
// budget, or none: for a tool without a visible @mcp record, or a budget
// of 0.
func modelInputSchemaFor(mcp *ir.OperationMCP, guidance ir.ToolOperationGuidance, parameters JSONSchemaObject, budget int) ModelInputSchema {
	if budget <= 0 || mcp == nil || mcp.Hidden {
		return ModelInputSchema{}
	}
	fixed := ModelDefinitionFixedChars(mcp.Handle, mcp.Description, guidance.UseWhen, guidance.DoNotUseWhen)
	return BuildModelInputSchema(parameters, fixed, budget)
}
