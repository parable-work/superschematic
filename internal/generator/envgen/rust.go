package envgen

import (
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/template"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/ir"
)

// WriteRustConfig writes the generated Rust configuration loader to
// src/config.rs: load_config, the loader of the @envVars type, and, with
// output.EnvConfig, EnvConfig and load_env_config, which join the settings
// with the fields a stack sets for the API (D57). It names the HTTP
// runtime as `crate::runtime`, which the API crate's lib.rs re-exports.
// values-schema.json beside it lists the settings and the derived fields;
// an output with neither, whose EnvConfig holds only the fields that
// follow the environment's edges, writes none, as the TypeScript API's
// build writes none.
func WriteRustConfig(output *ConfigOutput, outputDir string) error {
	srcDir := filepath.Join(outputDir, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		return fmt.Errorf("failed to create output directory %s: %w", srcDir, err)
	}

	view := rustConfig{ConfigOutput: output, Env: rustEnvConfigOf(output)}
	if view.InCrate() {
		view.Patterns, view.patternNames = rustStringPatterns(output.Fields)
	}
	if output.Naming.Rust.WritesEnvFragmentMacros() {
		fragments, err := rustEnvFragments(output.Fields)
		if err != nil {
			return fmt.Errorf("failed to generate Rust config loader: %w", err)
		}
		view.Fragments = fragments
	}
	target := filepath.Join(srcDir, "config.rs")
	if err := generateRustFile("config.rust.tmpl", target, view); err != nil {
		return fmt.Errorf("failed to generate Rust config loader: %w", err)
	}

	if output.TypeName == "" && len(output.Derived) == 0 && output.ListedCallersField == "" && !output.ClientVersions {
		return nil
	}
	if err := WriteValuesSchema(output, outputDir); err != nil {
		return fmt.Errorf("failed to generate values schema: %w", err)
	}

	return nil
}

func generateRustFile(templateName, outputPath string, data any) error {
	return codegen.GenerateFile(
		codegen.NewFileConfig(templatesFS, templateName, outputPath, data, rustTemplateFuncs()),
	)
}

func rustTemplateFuncs() template.FuncMap {
	return template.FuncMap{
		"toRustFieldName":   toRustFieldName,
		"rustType":          rustType,
		"rustString":        rustutil.Quote,
		"formatRustStrings": formatRustStrings,
		"usesRustInt":       usesRustInt,
		"usesRustBool":      usesRustBool,
		"usesRustFloat":     usesRustFloat,
		"usesRustEnum":      usesRustEnum,
		"boundsRustInt":     func(fields []ConfigField) bool { return boundsRust(fields, "Int") },
		"boundsRustFloat":   func(fields []ConfigField) bool { return boundsRust(fields, "Float") },
		"hasSecret":         hasSecret,
		"rustAccessorType":  rustAccessorType,
		"rustAccessorExpr":  rustAccessorExpr,
		"hasRuntime":        hasRuntime,
	}
}

func toRustFieldName(key string) string {
	return RustFieldName(key)
}

// RustFieldName is the Rust field that holds the config field or setting
// named key, in the @envVars struct and in EnvConfig: the name in lower
// case (SHOP_DB_DATABASE is shop_db_database). A Rust entrypoint reads a
// derived, callers, CORS or identity field of an API's EnvConfig by it.
func RustFieldName(key string) string {
	return strings.ToLower(strings.TrimSpace(key))
}

func rustType(field ConfigField) string {
	if field.IsEnum {
		return "String"
	}

	switch loaderPrimitive(field) {
	case "Int":
		return "i64"
	case "Float":
		return "f64"
	case "Boolean":
		return "bool"
	default:
		return "String"
	}
}

// loaderPrimitive is the primitive a loader parses a non-enum field's text
// as: "Int", "Float", "Boolean" or "String". The Rust and TypeScript loaders
// share it, so both read a value the same way.
func loaderPrimitive(field ConfigField) string {
	if field.IsScalar {
		switch field.ScalarKind {
		case "Float":
			return "Float"
		case "Int":
			return "Int"
		case "Boolean":
			return "Boolean"
		}
	}
	if field.IsScalar && field.ScalarPrimitive != "" {
		return languagePrimitiveLoaderName(field.ScalarPrimitive)
	}
	return languagePrimitiveLoaderName(field.IRType)
}

// LoaderExpr renders the Rust expression that loads and validates field in
// load_config_from.
func (c rustConfig) LoaderExpr(field ConfigField) string {
	return rustLoaderExprWith(field, c.InCrate(), c.patternNames, c.HasStringPatterns())
}

// HasStringChecks reports whether any string field in the config has a
// minLength, maxLength, or (inside a generated API crate) regex pattern rule.
func (c rustConfig) HasStringChecks() bool {
	for _, field := range c.Fields {
		if fieldHasRustStringCheck(field, c.InCrate()) {
			return true
		}
	}
	return false
}

// HasStringPatterns reports whether the config declares compiled regex
// patterns for string env vars.
func (c rustConfig) HasStringPatterns() bool {
	return len(c.Patterns) > 0
}

func fieldHasRustStringCheck(field ConfigField, inCrate bool) bool {
	if field.IsEnum || loaderPrimitive(field) != "String" {
		return false
	}
	return field.MinLength != nil || field.MaxLength != nil || (inCrate && len(field.Patterns) > 0)
}

func rustLoaderExprWith(field ConfigField, inCrate bool, patternNames map[string]string, withPatternsParam bool) string {
	keyLiteral := rustutil.Quote(field.Key)

	if field.IsEnum {
		allowed := formatRustStrings(field.EnumValues)
		if field.Required && !field.HasDefault {
			return fmt.Sprintf("require_enum(lookup, %s, &%s)?", keyLiteral, allowed)
		}
		defaultLiteral := `""`
		if field.HasDefault {
			defaultLiteral = rustutil.Quote(field.DefaultValue)
		}
		return fmt.Sprintf("enum_or_default(lookup, %s, &%s, %s)?", keyLiteral, allowed, defaultLiteral)
	}

	switch loaderPrimitive(field) {
	case "Int":
		read := fmt.Sprintf("require_i64(lookup, %s)?", keyLiteral)
		if !field.Required || field.HasDefault {
			defaultInt := int64(0)
			if field.HasDefault {
				if parsed, err := strconv.ParseInt(field.DefaultValue, 10, 64); err == nil {
					defaultInt = parsed
				}
			}
			read = fmt.Sprintf("i64_or_default(lookup, %s, %d)?", keyLiteral, defaultInt)
		}
		return rustRangeCheck("i64", field, read, rustI64Literal)
	case "Boolean":
		if field.Required && !field.HasDefault {
			return fmt.Sprintf("require_bool(lookup, %s)?", keyLiteral)
		}
		defaultBool := false
		if field.HasDefault {
			if parsed, err := strconv.ParseBool(field.DefaultValue); err == nil {
				defaultBool = parsed
			}
		}
		return fmt.Sprintf("bool_or_default(lookup, %s, %t)?", keyLiteral, defaultBool)
	case "Float":
		read := fmt.Sprintf("require_f64(lookup, %s)?", keyLiteral)
		if !field.Required || field.HasDefault {
			defaultFloat := float64(0)
			if field.HasDefault {
				if parsed, err := strconv.ParseFloat(field.DefaultValue, 64); err == nil {
					defaultFloat = parsed
				}
			}
			read = fmt.Sprintf("f64_or_default(lookup, %s, %s)?", keyLiteral, rustF64Literal(defaultFloat))
		}
		return rustRangeCheck("f64", field, read, rustF64Literal)
	default:
		if fieldHasRustStringCheck(field, inCrate) {
			return rustStringCheck(field, inCrate, patternNames, withPatternsParam)
		}
		if field.Required && !field.HasDefault {
			return fmt.Sprintf("require_string(lookup, %s)?", keyLiteral)
		}
		defaultLiteral := `""`
		if field.HasDefault {
			defaultLiteral = rustutil.Quote(field.DefaultValue)
		}
		return fmt.Sprintf("string_or_default(lookup, %s, %s)", keyLiteral, defaultLiteral)
	}
}

func rustStringCheck(field ConfigField, inCrate bool, patternNames map[string]string, withPatternsParam bool) string {
	key := rustutil.Quote(field.Key)
	bound := func(value *int) string {
		if value == nil {
			return "None"
		}
		return fmt.Sprintf("Some(%d)", *value)
	}
	minLen, maxLen := bound(field.MinLength), bound(field.MaxLength)

	var patternsArg string
	if withPatternsParam {
		if inCrate && len(field.Patterns) > 0 {
			refs := make([]string, 0, len(field.Patterns))
			for _, pat := range field.Patterns {
				refs = append(refs, "&"+patternNames[pat])
			}
			patternsArg = "&[" + strings.Join(refs, ", ") + "]"
		} else {
			patternsArg = "&[]"
		}
	}

	const indent = "\n            "
	var check string
	var args []string
	if !field.Required && !field.HasDefault {
		check = "optional_string_checked"
		args = []string{"lookup", key, minLen, maxLen}
	} else {
		var read string
		if field.Required && !field.HasDefault {
			read = fmt.Sprintf("require_string(lookup, %s)?", key)
		} else {
			defaultLiteral := `""`
			if field.HasDefault {
				defaultLiteral = rustutil.Quote(field.DefaultValue)
			}
			read = fmt.Sprintf("string_or_default(lookup, %s, %s)", key, defaultLiteral)
		}
		check = "string_checked"
		args = []string{key, read, minLen, maxLen}
	}
	if withPatternsParam {
		args = append(args, patternsArg)
	}
	return check + "(" + indent + strings.Join(args, ","+indent) + ",\n        )?"
}

type rustStringPattern struct {
	Name   string
	Source string
}

func rustStringPatterns(fields []ConfigField) ([]rustStringPattern, map[string]string) {
	var list []rustStringPattern
	bySource := map[string]string{}
	usedNames := map[string]bool{}
	for _, field := range fields {
		if field.IsEnum || loaderPrimitive(field) != "String" {
			continue
		}
		base := strings.ToUpper(strings.TrimSpace(field.Key)) + "_PATTERN"
		for _, source := range field.Patterns {
			if _, ok := bySource[source]; ok {
				continue
			}
			name := base
			if usedNames[name] {
				for i := 2; ; i++ {
					candidate := fmt.Sprintf("%s_%d", base, i)
					if !usedNames[candidate] {
						name = candidate
						break
					}
				}
			}
			usedNames[name] = true
			bySource[source] = name
			list = append(list, rustStringPattern{Name: name, Source: source})
		}
	}
	return list, bySource
}

// rustRangeCheck wraps read, the expression that reads a number field of
// type kind (i64 or f64), in the helper that refuses a value outside the
// field's range (ConfigField.Minimum and Maximum). A field without a bound
// keeps the bare read. An optional field without a default reads as 0 when
// unset, which is no value to check, so it reads through
// optional_<kind>_in_range, which checks a set value only.
func rustRangeCheck(kind string, field ConfigField, read string, literal func(float64) string) string {
	if field.Minimum == nil && field.Maximum == nil {
		return read
	}
	bound := func(value *float64) string {
		if value == nil {
			return "None"
		}
		return "Some(" + literal(*value) + ")"
	}
	key, minimum, maximum := rustutil.Quote(field.Key), bound(field.Minimum), bound(field.Maximum)
	check, args := kind+"_in_range", []string{key, read, minimum, maximum}
	if !field.Required && !field.HasDefault {
		check, args = "optional_"+check, []string{"lookup", key, minimum, maximum}
	}
	// One argument per line, as rustfmt lays out a call this long in the
	// struct literal load_config_from returns.
	const indent = "\n            "
	return check + "(" + indent + strings.Join(args, ","+indent) + ",\n        )?"
}

// rustI64Literal writes an integer field's bound, a whole number, as an
// i64 literal. A bound past the ends of i64 is the end.
func rustI64Literal(value float64) string {
	switch {
	case value >= math.MaxInt64:
		return "i64::MAX"
	case value <= math.MinInt64:
		return "i64::MIN"
	}
	return strconv.FormatInt(int64(value), 10)
}

// rustF64Literal writes value as a Rust f64 literal, which needs a decimal
// point or an exponent: 1 is an integer literal, 1.0 is not.
func rustF64Literal(value float64) string {
	literal := strconv.FormatFloat(value, 'g', -1, 64)
	if !strings.ContainsAny(literal, ".e") {
		literal += ".0"
	}
	return literal
}

func formatRustStrings(values []string) string {
	if len(values) == 0 {
		return "[]"
	}

	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, rustutil.Quote(value))
	}

	return fmt.Sprintf("[%s]", strings.Join(quoted, ", "))
}

func usesRustInt(fields []ConfigField) bool {
	for _, field := range fields {
		if !field.IsEnum && loaderPrimitive(field) == "Int" {
			return true
		}
	}
	return false
}

func usesRustBool(fields []ConfigField) bool {
	for _, field := range fields {
		if !field.IsEnum && loaderPrimitive(field) == "Boolean" {
			return true
		}
	}
	return false
}

func usesRustFloat(fields []ConfigField) bool {
	for _, field := range fields {
		if !field.IsEnum && loaderPrimitive(field) == "Float" {
			return true
		}
	}
	return false
}

// boundsRust reports whether a field the loader reads as primitive, "Int"
// or "Float", has a bound, so the loader declares that primitive's range
// helpers.
func boundsRust(fields []ConfigField, primitive string) bool {
	for _, field := range fields {
		if !field.IsEnum && loaderPrimitive(field) == primitive && (field.Minimum != nil || field.Maximum != nil) {
			return true
		}
	}
	return false
}

func usesRustEnum(fields []ConfigField) bool {
	for _, field := range fields {
		if field.IsEnum {
			return true
		}
	}
	return false
}

// rustConfig is the template view of src/config.rs: the @envVars loader's
// output, and the EnvConfig that joins it with the derived fields when the
// output has one.
type rustConfig struct {
	*ConfigOutput
	// Env is nil without an EnvConfig.
	Env *rustEnvConfig
	// Fragments are the bases the @envVars class takes fields from, each
	// with its accessor macro (rust.env_fragment_macros); none with the
	// key off.
	Fragments []rustEnvFragment
	// Patterns are the compiled regex patterns for string env vars (only
	// emitted inside a generated API crate where crate::runtime::schema::Pattern
	// is available).
	Patterns     []rustStringPattern
	patternNames map[string]string
}

// InCrate reports whether config.rs is the config module of a generated
// API crate, which writes an EnvConfig for every API. Without one the
// file is the standalone loader, which another crate includes by #[path].
func (c rustConfig) InCrate() bool {
	return c.Env != nil
}

// rustEnvFragment is a class or trait the @envVars class extends or
// implements, with the fields it declares: an env fragment, the settings
// several services declare once.
type rustEnvFragment struct {
	// Name is the base's name.
	Name string
	// MacroName is the accessor macro, impl_ and Name in snake case.
	MacroName string
	// Fields are the fields the base declares, in the order the config
	// holds them.
	Fields []ConfigField
}

// rustEnvFragments groups the inherited fields by the base that declares
// them (ConfigField.InheritedFrom), in the order the bases first appear. A
// field a base takes from a base of its own belongs to that one, so each
// macro covers what one class declares. Two bases whose macros would share
// a name are refused.
func rustEnvFragments(fields []ConfigField) ([]rustEnvFragment, error) {
	var fragments []rustEnvFragment
	index := map[string]int{}
	macros := map[string]string{}
	for _, field := range fields {
		if field.InheritedFrom == "" {
			continue
		}
		i, ok := index[field.InheritedFrom]
		if !ok {
			macro := "impl_" + codegen.ToSnakeCase(field.InheritedFrom)
			if other, taken := macros[macro]; taken {
				return nil, fmt.Errorf("rust.env_fragment_macros: %s and %s both give the macro %s; rename one", other, field.InheritedFrom, macro)
			}
			macros[macro] = field.InheritedFrom
			i = len(fragments)
			index[field.InheritedFrom] = i
			fragments = append(fragments, rustEnvFragment{Name: field.InheritedFrom, MacroName: macro})
		}
		fragments[i].Fields = append(fragments[i].Fields, field)
	}
	return fragments, nil
}

// rustAccessorType is the type a fragment accessor returns: a borrowed
// str for a String field, and the field's own type, which is Copy, for
// any other.
func rustAccessorType(field ConfigField) string {
	if t := rustType(field); t != "String" {
		return t
	}
	return "&str"
}

// rustAccessorExpr is the body of a fragment accessor.
func rustAccessorExpr(field ConfigField) string {
	name := toRustFieldName(field.Key)
	if rustType(field) == "String" {
		return "&self." + name
	}
	return "self." + name
}

// rustEnvConfig is the template view of the Rust EnvConfig (D57).
type rustEnvConfig struct {
	// Settings are the Rust fields of the @envVars type, which EnvConfig
	// holds too.
	Settings []string
	// Fields are the fields a stack sets: each derived field, then the
	// callers, CORS and identity config fields.
	Fields []rustEnvField
	// Imports are the use declarations of the runtime's items.
	Imports []string
	// Pattern and Values are the match load_env_config ends with: the
	// pattern of each value loaded, and the variable that holds it, in
	// order. One is matched alone, more as a tuple.
	Pattern []string
	Values  []string
	// Stack reports whether a field is read with a stackconfig reader,
	// whose refusals problems_of collects, and Identity whether one is the
	// identity config, which load_identity reads.
	Stack    bool
	Identity bool
	// Background is true for an API with a callers field and a job, a
	// worker or a deriver: load_env_config and load_background_env_config,
	// which leaves
	// the callers field without issuers, share load, which reads it or
	// not (D65).
	Background bool
}

// UsesEnv reports whether config.rs reads std::env: the @envVars loader
// does, and so does load_identity.
func (c rustConfig) UsesEnv() bool {
	return c.TypeName != "" || (c.Env != nil && c.Env.Identity)
}

// rustEnvField is a field of EnvConfig a stack sets.
type rustEnvField struct {
	// Name is the Rust field, the config field's name in lower case.
	Name string
	// Type is its Rust type.
	Type string
	// Read is the Rust expression that reads it, of type
	// Result<Type, Vec<String>>.
	Read string
	// Doc is its doc comment, one line per element.
	Doc []string
	// Callers is true for the callers field, which a job's, a worker's and
	// a deriver's configuration leaves without issuers
	// (rustEnvConfig.Background).
	Callers bool
}

// Inline reports whether the field's read fits on one line, as rustfmt
// lays a call out: its arguments in 60 columns and the line in 100.
func (f rustEnvField) Inline() bool {
	args := "&mut problems, " + f.Read
	return len(args) <= 60 && len("    let "+f.Name+" = keep("+args+");") <= 100
}

func rustEnvConfigOf(output *ConfigOutput) *rustEnvConfig {
	if !output.EnvConfig {
		return nil
	}
	env := &rustEnvConfig{}
	for _, field := range output.Fields {
		env.Settings = append(env.Settings, toRustFieldName(field.Key))
	}
	stackItems, rootItems := map[string]bool{}, map[string]bool{}
	stack := func(key, reader, typ, doc string) {
		env.Stack = true
		stackItems["self"], stackItems[typ] = true, true
		env.Fields = append(env.Fields, rustEnvField{
			Name: toRustFieldName(key),
			Type: typ,
			Read: fmt.Sprintf("stackconfig::%s(%s).map_err(problems_of)", reader, rustutil.Quote(key)),
			Doc:  wrapRustDoc(doc),
		})
	}
	for _, field := range output.Derived {
		switch field.Kind {
		case ir.EdgeSQL:
			if field.From == "search" {
				stack(field.Key, "load_database", "Database",
					fmt.Sprintf("The connection to %s, the stack's search database (#740). It is read from %s_*.", field.Service, field.Key))
				break
			}
			from := "its one DB-kind dependency"
			if field.From == "authDb" {
				from = "its authDb"
			}
			stack(field.Key, "load_database", "Database",
				fmt.Sprintf("The connection to %s, the API's database: %s. It is read from %s_*.", field.Service, from, field.Key))
		case ir.EdgeBucket:
			stack(field.Key, "load_bucket", "Bucket",
				fmt.Sprintf("How the server reaches %s, a bucket the API lists. It is read from %s_*.", field.Service, field.Key))
		case ir.EdgeMemoryStore:
			// None when none of the field's variables is set: a disabled
			// store (D75).
			env.Stack = true
			stackItems["self"], stackItems["MemoryStore"] = true, true
			env.Fields = append(env.Fields, rustEnvField{
				Name: toRustFieldName(field.Key),
				Type: "Option<MemoryStore>",
				Read: fmt.Sprintf("stackconfig::load_memory_store(%s).map_err(problems_of)", rustutil.Quote(field.Key)),
				Doc:  wrapRustDoc(fmt.Sprintf("How the server reaches %s, a memory store the API uses (D75). It is read from %s_*; None when none of them is set, a disabled store.", field.Service, field.Key)),
			})
		default:
			stack(field.Key, "load_service", "Service",
				fmt.Sprintf("The endpoint of %s, which the API calls. It is read from %s_*.", field.Service, field.Key))
		}
	}
	if output.CallersField != "" {
		env.Stack = true
		stackItems["self"], rootItems["ServiceAuthConfig"] = true, true
		env.Fields = append(env.Fields, rustEnvField{
			Name:    toRustFieldName(output.CallersField),
			Type:    "ServiceAuthConfig",
			Read:    fmt.Sprintf("stackconfig::load_callers(%s).map_err(problems_of)", rustutil.Quote(output.CallersField)),
			Doc:     wrapRustDoc(fmt.Sprintf("What the server verifies a calling service's credential against: the API's callers field, for its service clauses. No issuers means no server calls the API. It is read from %s_*.", output.CallersField)),
			Callers: true,
		})
		env.Background = output.Background
	}
	if output.CORSField != "" {
		stack(output.CORSField, "load_cors", "Cors",
			fmt.Sprintf("The origins of the sites that call the API, which its server answers CORS for: none in an environment where no site calls it (D55). It is read from %s_ORIGINS.", output.CORSField))
	}
	if output.IdentityField != "" {
		env.Identity = true
		rootItems["identity"] = true
		env.Fields = append(env.Fields, rustEnvField{
			Name: toRustFieldName(output.IdentityField),
			Type: "identity::Config",
			Read: fmt.Sprintf("load_identity(%s)", rustutil.Quote(output.IdentityField)),
			Doc:  wrapRustDoc(fmt.Sprintf("The identity runtime's config (D50), parsed from the JSON in %s: the runtime's defaults when it is unset or empty.", output.IdentityField)),
		})
	}
	if output.ClientVersions {
		rootItems["client_version"] = true
		env.Fields = append(env.Fields, rustEnvField{
			Name: toRustFieldName(ir.MinClientVersionsSetting),
			Type: "client_version::Minimums",
			Read: "client_version::Minimums::from_env().map_err(|err| vec![err.to_string()])",
			Doc:  wrapRustDoc(fmt.Sprintf("The oldest version of each client the API serves (D143), read from %s, a list such as cli=0.5.0,desktop=2.1.0. Unset, it lists none and every client is served.", ir.MinClientVersionsSetting)),
		})
	}
	for _, use := range []struct {
		path  string
		items map[string]bool
	}{{"crate::runtime::stackconfig", stackItems}, {"crate::runtime", rootItems}} {
		if len(use.items) == 0 {
			continue
		}
		items := slices.Sorted(maps.Keys(use.items))
		env.Imports = append(env.Imports, rustutil.UseLine(use.path, items))
	}

	if output.TypeName != "" {
		if len(env.Settings) > 0 {
			env.Pattern = append(env.Pattern, "Some(settings)")
		} else {
			env.Pattern = append(env.Pattern, "Some(_)")
		}
		env.Values = append(env.Values, "settings")
	}
	for _, field := range env.Fields {
		env.Pattern = append(env.Pattern, "Some("+field.Name+")")
		env.Values = append(env.Values, field.Name)
	}
	return env
}

// rustDocWidth is the width a field's doc comment wraps at, its four
// spaces and `/// ` included.
const rustDocWidth = 80

// wrapRustDoc breaks text into the lines of a field's doc comment.
func wrapRustDoc(text string) []string {
	var lines []string
	line := ""
	for _, word := range strings.Fields(text) {
		if line != "" && 8+len(line)+1+len(word) > rustDocWidth {
			lines = append(lines, line)
			line = ""
		}
		if line != "" {
			line += " "
		}
		line += word
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

// hasSecret reports whether any field is Secret<T>. The Rust loader then
// writes Debug by hand for each struct that holds the settings, with
// `[secret]` in place of each such field, as the TypeScript loader's
// SecretValue prints it; a config without one keeps the derived Debug.
func hasSecret(fields []ConfigField) bool {
	for _, field := range fields {
		if field.Secret {
			return true
		}
	}
	return false
}

// hasRuntime reports whether any field is Runtime<T>. The Rust loader then
// writes LIVE_FIELDS and LiveConfig, which hold the config behind a tokio
// watch channel; the API crate that includes config.rs depends on tokio
// (D129).
func hasRuntime(fields []ConfigField) bool {
	for _, field := range fields {
		if field.Runtime {
			return true
		}
	}
	return false
}
