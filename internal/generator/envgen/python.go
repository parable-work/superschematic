package envgen

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

// PythonConfigFile is the loader's file name inside the module directory of
// the generated Python types package. A service imports it as
// <module>.config.
const PythonConfigFile = "config.py"

// pythonConfig is the template view of one @envVars class.
type pythonConfig struct {
	SchemaName string
	TypeName   string
	// LoaderName is the entry point, load_<snake type name>.
	LoaderName string
	Fields     []pythonField
}

// pythonField is one variable: its loaded type annotation and its field
// spec, both rendered in Go so the template stays declarative.
type pythonField struct {
	Key         string
	Description string
	Annotation  string
	Spec        string
}

// PythonLoaderName is the entry point config.py declares for the @envVars
// type typeName: load_<snake type name>, such as load_shop_config.
func PythonLoaderName(typeName string) string {
	return "load_" + codegen.ToSnakeCase(typeName)
}

// WritePythonConfig writes config.py, the Python env loader, into the module
// directory of a generated Python types package. It loads through the
// package's own Pydantic model, so pygen must have written the package
// first. scalarSymbols maps a scalar's schema name, such as "Network.Uri", to
// the symbol pygen exports for it, such as "NetworkUri".
func WritePythonConfig(output *ConfigOutput, moduleDir string, scalarSymbols map[string]string) error {
	view, err := buildPythonConfig(output, scalarSymbols)
	if err != nil {
		return err
	}
	target := filepath.Join(moduleDir, PythonConfigFile)
	if err := codegen.GenerateFile(
		codegen.NewFileConfig(templatesFS, "config.py.tmpl", target, view, nil),
	); err != nil {
		return fmt.Errorf("failed to generate Python config loader: %w", err)
	}
	return nil
}

func buildPythonConfig(output *ConfigOutput, scalarSymbols map[string]string) (pythonConfig, error) {
	view := pythonConfig{
		SchemaName: output.SchemaName,
		TypeName:   output.TypeName,
		LoaderName: PythonLoaderName(output.TypeName),
		Fields:     make([]pythonField, 0, len(output.Fields)),
	}
	for _, field := range output.Fields {
		if err := pythonDefaultCheck(field); err != nil {
			return pythonConfig{}, fmt.Errorf("envgen: %s.%s: %w", output.TypeName, field.Key, err)
		}
		annotation, err := pythonLoadedType(field, scalarSymbols)
		if err != nil {
			return pythonConfig{}, fmt.Errorf("envgen: %s.%s: %w", output.TypeName, field.Key, err)
		}
		view.Fields = append(view.Fields, pythonField{
			Key:         field.Key,
			Description: pythonComment(field.Description),
			Annotation:  annotation,
			Spec:        pythonFieldSpec(field),
		})
	}
	return view, nil
}

// pythonLoadedType is the field's type after loading. Enums and scalars name
// the symbols the types package already holds, so the loader never restates
// a schema type: a default makes it non-optional, and Secret<T> wraps it. A
// number the loader reads as an integer is an int, though the model holds a
// float.
func pythonLoadedType(field ConfigField, scalarSymbols map[string]string) (string, error) {
	var loaded string
	switch {
	case field.IsEnum:
		loaded = "_types." + field.IRType
	case field.IsScalar:
		symbol, ok := scalarSymbols[field.IRType]
		if !ok {
			return "", fmt.Errorf("scalar %s has no Python symbol in the types package", field.IRType)
		}
		loaded = "_types." + symbol
	default:
		switch loaderPrimitive(field) {
		case "Int":
			loaded = "int"
		case "Float":
			loaded = "float"
		case "Boolean":
			loaded = "bool"
		default:
			loaded = "str"
		}
	}
	if field.Secret {
		loaded = "SecretValue[" + loaded + "]"
	}
	if !field.Required && !field.HasDefault {
		loaded += " | None"
	}
	return loaded, nil
}

// pythonFieldSpec renders the _FieldSpec the loader reads a field by. The
// kind is the same text check the TypeScript loader makes; the Pydantic
// model then parses and validates the text.
func pythonFieldSpec(field ConfigField) string {
	parts := []string{
		"key=" + pyString(field.Key),
		"kind=" + pyString(typeScriptKind(field)),
		"required=" + pyBool(field.Required && !field.HasDefault),
		"secret=" + pyBool(field.Secret),
	}
	if field.IsEnum {
		allowed := make([]string, 0, len(field.EnumValues))
		for _, value := range field.EnumValues {
			allowed = append(allowed, pyString(value))
		}
		// A one-value tuple needs its trailing comma.
		parts = append(parts, "allowed=("+strings.Join(allowed, ", ")+",)", "enum=_types."+field.IRType)
	}
	return "_FieldSpec(" + strings.Join(parts, ", ") + ")"
}

// pyString renders a Python string literal. JSON string syntax is a valid
// Python literal, and its escapes mean the same thing in both.
func pyString(value string) string {
	return jsString(value)
}

func pyBool(value bool) string {
	if value {
		return "True"
	}
	return "False"
}

// pythonComment flattens a schema description into one comment line: its
// runs of white space, line breaks among them, are one space, and any other
// control character, which Python refuses in source (NUL) or is no text,
// is written as its \xNN escape.
func pythonComment(description string) string {
	var b strings.Builder
	for _, r := range strings.Join(strings.Fields(description), " ") {
		if r < 0x20 || r == 0x7f {
			fmt.Fprintf(&b, `\x%02x`, r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// pythonDefaultCheck refuses a default that the field's kind cannot hold,
// as typeScriptDefault does, so the two loaders accept the same schemas.
func pythonDefaultCheck(field ConfigField) error {
	if !field.HasDefault {
		return nil
	}
	_, err := typeScriptDefault(typeScriptKind(field), field.DefaultValue)
	return err
}
