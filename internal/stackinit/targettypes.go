package stackinit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// deployableKinds are the deployable kinds a target types settings for,
// in the order @superschematic/stack's LocalTarget lists them.
var deployableKinds = []ir.DeployableKind{
	ir.DeployableServer,
	ir.DeployableDatabase,
	ir.DeployableJob,
	ir.DeployableSite,
	ir.DeployableBucket,
	ir.DeployableWorker,
	ir.DeployableDeriver,
	ir.DeployableMemoryStore,
	ir.DeployableApp,
}

var identifier = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

// TargetTypes is the file that augments @superschematic/stack's Targets
// with a target's values and the settings of each deployable kind it
// places, as tsc checks an environment against them (docs/stack-model.md,
// section 4.3). Each type is read from the JSON Schema the target or its
// platform registers, which the loader checks the same values against, so
// the file says what the binary that wrote it checks.
func TargetTypes(target registry.TargetSpec, reg *registry.Registry, names naming.Naming) ([]byte, error) {
	var b bytes.Buffer
	fmt.Fprintf(&b, `// The authoring types of the %s target: its values and the settings of each
// deployable kind, read from the JSON Schemas the target and its platforms
// register, which the loader checks the same values against
// (docs/stack-model.md, section 4.3). superschematic stack init wrote it.
export {};

declare module %s {
  interface Targets {
    %s: {
`, target.Name, quote(names.Specifier("@superschematic/stack")), propertyName(target.Name))
	values, err := schemaType(target.Values)
	if err != nil {
		return nil, fmt.Errorf("target %s: values: %w", target.Name, err)
	}
	fmt.Fprintf(&b, "      values: %s;\n", indentType(values, "      "))
	for _, kind := range deployableKinds {
		var platforms []string
		if platform, ok := target.Platforms[kind]; ok {
			platforms = append(platforms, platform)
		}
		if kind == ir.DeployableDatabase {
			// A database goes on the platform of its DB services' first
			// dialect when the target names one, so its settings are any of
			// those platforms' (D92).
			for _, dialect := range slices.Sorted(maps.Keys(target.DatabasePlatforms)) {
				platforms = append(platforms, target.DatabasePlatforms[dialect])
			}
		}
		if len(platforms) == 0 {
			continue
		}
		var types []string
		for _, platform := range platforms {
			spec, ok := reg.Platform(platform)
			if !ok {
				return nil, fmt.Errorf("target %s places %s deployables on platform %s, which is not registered", target.Name, kind, platform)
			}
			settings, err := schemaType(spec.Settings)
			if err != nil {
				return nil, fmt.Errorf("platform %s: settings: %w", platform, err)
			}
			// A platform that takes no settings adds none to another's.
			if !slices.Contains(types, settings) && (settings != "{}" || len(types) == 0) {
				types = append(types, settings)
			}
		}
		if len(types) > 1 {
			types = slices.DeleteFunc(types, func(t string) bool { return t == "{}" })
		}
		fmt.Fprintf(&b, "      %s: %s;\n", kind, indentType(strings.Join(types, " | "), "      "))
	}
	b.WriteString("    };\n  }\n}\n")
	return b.Bytes(), nil
}

// NetworkTypesFile is the file that types a private network provider's values
// for tsc, relative to the stack service's directory: src/tailscale-network.ts.
func NetworkTypesFile(provider string) string {
	return "src/" + provider + "-network.ts"
}

// NetworkTypes emits a TypeScript module augmentation for @superschematic/stack's
// Networks interface describing one registered network provider's values schema.
func NetworkTypes(spec registry.NetworkPlatformSpec, names naming.Naming) ([]byte, error) {
	values, err := schemaType(spec.Values)
	if err != nil {
		return nil, fmt.Errorf("network platform %s: values: %w", spec.Name, err)
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, `// The authoring types of the %s network provider, read from the JSON Schema
// the network platform registers. superschematic stack init wrote it.
export {};

declare module %s {
  interface Networks {
    %s: %s;
  }
}
`, spec.Name, quote(names.Specifier("@superschematic/stack")), propertyName(spec.Name), indentType(values, "    "))
	return b.Bytes(), nil
}

// indentType aligns continuation lines with the property that names the type.
func indentType(t, indent string) string {
	return strings.ReplaceAll(t, "\n", "\n"+indent)
}

// schemaType renders a JSON Schema as a TypeScript type: an object's
// properties in the schema's order, each optional unless required, a
// string, number or boolean, an enum's or a const's literals, an array of
// its items, and unknown for the rest. A nil schema, which accepts
// nothing, is an object with no keys.
func schemaType(raw json.RawMessage) (string, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "{}", nil
	}
	var s jsonSchema
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", err
	}
	return s.typeScript()
}

// jsonSchema is the part of a JSON Schema schemaType reads. Properties
// keeps the order the schema lists them in.
type jsonSchema struct {
	Description          string            `json:"description"`
	Type                 any               `json:"type"`
	Enum                 []any             `json:"enum"`
	Const                any               `json:"const"`
	Properties           orderedProperties `json:"properties"`
	AdditionalProperties json.RawMessage   `json:"additionalProperties"`
	Required             []string          `json:"required"`
	Items                *jsonSchema       `json:"items"`
	OneOf                []*jsonSchema     `json:"oneOf"`
	AnyOf                []*jsonSchema     `json:"anyOf"`
}

// orderedProperties is a schema's properties, in order.
type orderedProperties struct {
	present bool
	names   []string
	schemas map[string]*jsonSchema
}

func (o *orderedProperties) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return fmt.Errorf("properties: want an object")
	}
	o.present = true
	o.schemas = map[string]*jsonSchema{}
	for {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		if tok == json.Delim('}') {
			break
		}
		name, ok := tok.(string)
		if !ok {
			return fmt.Errorf("properties: a key is not a string")
		}
		var s jsonSchema
		if err := dec.Decode(&s); err != nil {
			return fmt.Errorf("property %s: %w", name, err)
		}
		o.names = append(o.names, name)
		o.schemas[name] = &s
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("properties: trailing data")
	}
	return nil
}

func (s *jsonSchema) typeScript() (string, error) {
	switch {
	case s.Enum != nil:
		return literals(s.Enum)
	case s.Const != nil:
		return literals([]any{s.Const})
	case s.OneOf != nil:
		return union(s.OneOf)
	case s.AnyOf != nil:
		return union(s.AnyOf)
	}
	var types []string
	switch t := s.Type.(type) {
	case string:
		types = []string{t}
	case []any:
		for _, v := range t {
			if name, ok := v.(string); ok {
				types = append(types, name)
			}
		}
	}
	if len(types) == 0 && s.Properties.present {
		types = []string{"object"}
	}
	var out []string
	for _, t := range types {
		rendered, err := s.typeOf(t)
		if err != nil {
			return "", err
		}
		out = append(out, rendered)
	}
	if len(out) == 0 {
		return "unknown", nil
	}
	return strings.Join(out, " | "), nil
}

func (s *jsonSchema) typeOf(name string) (string, error) {
	switch name {
	case "string", "boolean", "number":
		return name, nil
	case "integer":
		return "number", nil
	case "null":
		return "null", nil
	case "array":
		if s.Items == nil {
			return "unknown[]", nil
		}
		item, err := s.Items.typeScript()
		if err != nil {
			return "", err
		}
		if strings.Contains(item, " | ") {
			item = "(" + item + ")"
		}
		return item + "[]", nil
	case "object":
		if len(s.Properties.names) == 0 {
			if s.Properties.present {
				return "{}", nil
			}
			if raw := bytes.TrimSpace(s.AdditionalProperties); len(raw) > 0 && raw[0] == '{' {
				var value jsonSchema
				if err := json.Unmarshal(raw, &value); err != nil {
					return "", fmt.Errorf("additionalProperties: %w", err)
				}
				t, err := value.typeScript()
				if err != nil {
					return "", fmt.Errorf("additionalProperties: %w", err)
				}
				return "{ [key: string]: " + t + " }", nil
			}
			return "{ [key: string]: unknown }", nil
		}
		parts := make([]string, 0, len(s.Properties.names))
		multiline := false
		for _, prop := range s.Properties.names {
			schema := s.Properties.schemas[prop]
			t, err := schema.typeScript()
			if err != nil {
				return "", fmt.Errorf("property %s: %w", prop, err)
			}
			optional := "?"
			for _, required := range s.Required {
				if required == prop {
					optional = ""
				}
			}
			decl := propertyName(prop) + optional + ": " + t
			if doc := codegen.JSDocText(schema.Description, " * "); doc != "" {
				decl = "/** " + doc + " */\n" + decl
			}
			multiline = multiline || strings.Contains(decl, "\n")
			parts = append(parts, decl)
		}
		// JSDoc must start on its own line for TypeScript to attach it
		// to the following property. Keep undocumented types compact.
		if multiline {
			return "{\n  " + indentType(strings.Join(parts, ";\n"), "  ") + ";\n}", nil
		}
		return "{ " + strings.Join(parts, "; ") + " }", nil
	}
	return "unknown", nil
}

// literals renders JSON values as a union of TypeScript literal types.
func literals(values []any) (string, error) {
	parts := make([]string, len(values))
	for i, v := range values {
		data, err := json.Marshal(v)
		if err != nil {
			return "", err
		}
		parts[i] = string(data)
	}
	return strings.Join(parts, " | "), nil
}

func union(schemas []*jsonSchema) (string, error) {
	parts := make([]string, 0, len(schemas))
	for _, s := range schemas {
		t, err := s.typeScript()
		if err != nil {
			return "", err
		}
		parts = append(parts, t)
	}
	return strings.Join(parts, " | "), nil
}
