package typegen

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/goutil"
	"github.com/parable-work/superschematic/internal/profile"
)

// EnumImports returns the Go imports needed by enums.go: dependency modules
// referenced by imported enum aliases.
func (o *ModuleOutput) EnumImports() []ModuleImport {
	used := map[string]bool{}
	for _, e := range o.ImportedEnums {
		used[e.ImportAlias] = true
	}
	return o.filterImports(used)
}

// TypeImports returns the Go imports needed by types.go: dependency modules
// referenced by imported type and union aliases.
func (o *ModuleOutput) TypeImports() []ModuleImport {
	used := map[string]bool{}
	for _, t := range o.ImportedTypes {
		used[t.ImportAlias] = true
	}
	for _, u := range o.ImportedUnions {
		used[u.ImportAlias] = true
	}
	return o.filterImports(used)
}

// WritesScalars reports whether the module has a scalars.go. It carries the
// ValidationError aliases types.go's Validate() references, so it exists
// whenever types.go does; enums.go declares ValidationError only without it.
func (o *ModuleOutput) WritesScalars() bool {
	return len(o.Scalars) > 0 || len(o.Types) > 0 || len(o.ImportedTypes) > 0 || len(o.ImportedUnions) > 0
}

// ValidationPatterns returns the distinct patterns types.go checks text
// against, sorted. Each is a package variable (goutil.PatternVar) that
// compiles the pattern once.
func (o *ModuleOutput) ValidationPatterns() []string {
	var patterns []string
	for _, typeInfo := range o.Types {
		for _, field := range typeInfo.Fields {
			for _, rule := range append(append([]codegen.ValidationRule(nil), field.Validations...), field.ScalarRules...) {
				if rule.Validator == "pattern" {
					patterns = append(patterns, fmt.Sprint(rule.Value))
				}
			}
		}
	}
	return goutil.DistinctPatterns(patterns)
}

// NeedsRuneCount reports whether types.go emits a length check, which counts
// code points with unicode/utf8 as every other validator does.
func (o *ModuleOutput) NeedsRuneCount() bool {
	for _, typeInfo := range o.Types {
		for _, field := range typeInfo.Fields {
			for _, rule := range append(append([]codegen.ValidationRule(nil), field.Validations...), field.ScalarRules...) {
				if rule.Validator == "minLength" || rule.Validator == "maxLength" {
					return true
				}
			}
		}
	}
	return false
}

// ListFields returns the fields of t whose value is a list, T[] or T[][], in
// field order. UnmarshalJSON refuses a null element in them (D12): a list
// element is never null, and encoding/json would decode one to the
// element type's zero value, which Validate cannot tell from a real one. A
// map whose values are lists is not among them; no validator checks the
// elements of a map value. Nor is a list whose null elements
// go.json_list_null_elements = "keep" keeps (KeepsNullJSONElements), or
// one go.list_null_elements = "zero" leaves to encoding/json
// (ZeroesNullElements).
func (t TypeInfo) ListFields() []FieldInfo {
	var fields []FieldInfo
	for _, field := range t.Fields {
		if field.IsArray && !field.IsMap && !field.KeepsNullJSONElements && !field.ZeroesNullElements {
			fields = append(fields, field)
		}
	}
	return fields
}

// WritesNullList reports whether the field is a list that writes null when
// it is nil (@writeNull on T[] or T[][]).
func (f FieldInfo) WritesNullList() bool {
	return f.WriteNull && f.IsArray && !f.IsMap
}

// JSONTagOptions is what follows the field's name in its json struct tag:
// ",omitempty", ",omitzero" or nothing.
//
// A @writeNull field has no option, so encoding/json writes its nil as
// null. A @writeNull list is the exception: it keeps the omitzero of every
// optional list, which is what stops normalizeNilSlices, in this module and
// in one that holds the type, from making the nil list an empty one. The
// type's MarshalJSON writes its null (WriteNullLists).
func (f FieldInfo) JSONTagOptions() string {
	switch {
	case f.WriteNull && !f.WritesNullList():
		return ""
	case !f.Required:
		if f.UsesWrapper || (f.IsArray && !f.IsMap) {
			return ",omitzero"
		}
		if !f.KeepsZeroValue {
			return ",omitempty"
		}
	case f.OmitEmpty:
		return ",omitempty"
	case f.OmitsUnsetEnum:
		return ",omitzero"
	}
	return ""
}

// WriteNullLists returns the lists of t that write null when they are nil,
// in field order. MarshalJSON encodes a type that has one through a copy of
// its fields whose tags leave those lists' omitzero out.
func (t TypeInfo) WriteNullLists() []FieldInfo {
	var fields []FieldInfo
	for _, field := range t.Fields {
		if field.WritesNullList() {
			fields = append(fields, field)
		}
	}
	return fields
}

// KeptNullJSONFields returns the optional single Generic.JSON fields of t
// that are pointers (*GenericJSON), in field order. JSON null is a value
// there, apart from absent, but encoding/json leaves the pointer nil for
// null as for an absent key, so UnmarshalJSON sets it to the JSON null
// token. An input type's own field is an InputField, which keeps null
// itself.
func (t TypeInfo) KeptNullJSONFields() []FieldInfo {
	var fields []FieldInfo
	for _, field := range t.Fields {
		if keepsJSONNull(field) {
			fields = append(fields, field)
		}
	}
	return fields
}

// keepsJSONNull reports whether field is an optional single value of a
// scalar that holds any JSON value (Generic.JSON) and a pointer to it, and
// go.optional_json_null = "absent" does not read its null as absent.
func keepsJSONNull(field FieldInfo) bool {
	return field.RichText == nil && !field.Required && !field.UsesWrapper && !field.IsArray && !field.IsMap && !field.ReadsJSONNullAsAbsent &&
		field.IsScalar && field.ScalarInfo != nil && field.ScalarInfo.Traits.IsAnyJSON &&
		strings.HasPrefix(field.GoType, "*")
}

// JSONObjectFields returns the fields of t that hold JSON-object scalar
// values (isJSONObjectField), in field order. UnmarshalJSON checks each
// value's JSON with superscalar and notes a required struct value the JSON
// left absent or null (decodeJSONObjects); Validate reports what it found.
// A field go.validate_json_scalars = "off" leaves unchecked is not among
// them, and under go.decode_state_fields = "off" none is.
func (t TypeInfo) JSONObjectFields() []FieldInfo {
	var fields []FieldInfo
	for _, field := range t.Fields {
		if isJSONObjectField(field) && !field.UncheckedJSONScalar && !field.NoDecodeState {
			fields = append(fields, field)
		}
	}
	return fields
}

// HasJSONObjectFields reports whether any type in types.go has a field
// JSONObjectFields returns, so the file carries decodeJSONObjects.
func (o *ModuleOutput) HasJSONObjectFields() bool {
	for _, typeInfo := range o.Types {
		if len(typeInfo.JSONObjectFields()) > 0 {
			return true
		}
	}
	return false
}

// RequiredStringFields returns the required single builtin string fields of t
// (isRequiredStringField), in field order. UnmarshalJSON notes any of them
// that the JSON left absent or null, which encoding/json leaves as "" just
// like an explicit empty string; Validate reports "required" alone while the
// field still holds "".
func (t TypeInfo) RequiredStringFields() []FieldInfo {
	var fields []FieldInfo
	for _, field := range t.Fields {
		if isRequiredStringField(field) {
			fields = append(fields, field)
		}
	}
	return fields
}

// HasRequiredStringFields reports whether any type in types.go has a field
// RequiredStringFields returns, so the file carries decodeRequiredStrings.
func (o *ModuleOutput) HasRequiredStringFields() bool {
	for _, typeInfo := range o.Types {
		if len(typeInfo.RequiredStringFields()) > 0 {
			return true
		}
	}
	return false
}

// DurationFields returns the fields of t that hold a duration scalar's
// text (isDurationTextField), in field order. UnmarshalJSON reads each
// through the scalar's rules and the scalar core (decodeDurationField);
// Validate reports a text the rules refused.
func (t TypeInfo) DurationFields() []FieldInfo {
	var fields []FieldInfo
	for _, field := range t.Fields {
		if isDurationTextField(field) {
			fields = append(fields, field)
		}
	}
	return fields
}

// RecordedDurationFields returns DurationFields, whose refused texts the
// struct records for Validate in its durations field, or nil under
// go.decode_state_fields = "off": UnmarshalJSON then reads each text the
// same way and drops what it found.
func (t TypeInfo) RecordedDurationFields() []FieldInfo {
	if t.NoDecodeState {
		return nil
	}
	return t.DurationFields()
}

// HasDurationFields reports whether any type in types.go has a field
// DurationFields returns, so the file carries decodeDurationField.
func (o *ModuleOutput) HasDurationFields() bool {
	return len(o.DurationTextChecks()) > 0
}

// NormalizableScalarFields returns the string-backed fields of t whose scalar
// has a custom normalize step (isNormalizableScalarField), in field order.
// UnmarshalJSON normalizes each decoded value via scalars.Normalize before
// callers run Validate.
func (t TypeInfo) NormalizableScalarFields() []FieldInfo {
	var fields []FieldInfo
	for _, field := range t.Fields {
		if isNormalizableScalarField(field) {
			fields = append(fields, field)
		}
	}
	return fields
}

// HasNormalizableScalarFields reports whether any type in types.go has a field
// NormalizableScalarFields returns, so the file carries normalizeScalarValue.
func (o *ModuleOutput) HasNormalizableScalarFields() bool {
	for _, typeInfo := range o.Types {
		if len(typeInfo.NormalizableScalarFields()) > 0 {
			return true
		}
	}
	return false
}

// DurationTextCheck is one check<Symbol>Text function in types.go: a
// duration scalar's own rules and the scalar core's verdict, on the text.
type DurationTextCheck struct {
	Symbol string
	Name   string
	Rules  []codegen.ValidationRule
}

// DurationTextChecks returns one DurationTextCheck per duration scalar a
// field of types.go holds, in symbol order.
func (o *ModuleOutput) DurationTextChecks() []DurationTextCheck {
	bySymbol := map[string]DurationTextCheck{}
	for _, typeInfo := range o.Types {
		for _, field := range typeInfo.DurationFields() {
			symbol := scalarSymbol(field)
			if _, seen := bySymbol[symbol]; !seen {
				bySymbol[symbol] = DurationTextCheck{Symbol: symbol, Name: field.ScalarInfo.Name, Rules: field.ScalarRules}
			}
		}
	}
	checks := make([]DurationTextCheck, 0, len(bySymbol))
	for _, check := range bySymbol {
		checks = append(checks, check)
	}
	sort.Slice(checks, func(i, j int) bool { return checks[i].Symbol < checks[j].Symbol })
	return checks
}

// HasKeptNullJSONFields reports whether any type in types.go has a field
// KeptNullJSONFields returns, so the file carries nullJSONMembers.
func (o *ModuleOutput) HasKeptNullJSONFields() bool {
	for _, typeInfo := range o.Types {
		if len(typeInfo.KeptNullJSONFields()) > 0 {
			return true
		}
	}
	return false
}

// HasListFields reports whether any type in types.go has a list field, so
// the file carries the null-element check UnmarshalJSON calls.
func (o *ModuleOutput) HasListFields() bool {
	for _, typeInfo := range o.Types {
		if len(typeInfo.ListFields()) > 0 {
			return true
		}
	}
	return false
}

// HasTypesAllowingUnknownFields reports whether any type in types.go is
// @allowUnknownFields, whose UnmarshalJSON calls keepDeclaredKeys (D87).
func (o *ModuleOutput) HasTypesAllowingUnknownFields() bool {
	for _, typeInfo := range o.Types {
		if typeInfo.AllowUnknownFields {
			return true
		}
	}
	return false
}

// NeedsDecimalDigits and NeedsVectorDimensions report whether types.go's
// Validate checks a field's digit rules (D84), which call the
// checkDecimalDigits and checkVectorDimensions helpers.
func (o *ModuleOutput) NeedsDecimalDigits() bool {
	for _, typeInfo := range o.Types {
		for _, field := range typeInfo.Fields {
			if field.Digits != nil && field.Digits.Decimal {
				return true
			}
		}
	}
	return false
}

func (o *ModuleOutput) NeedsVectorDimensions() bool {
	for _, typeInfo := range o.Types {
		for _, field := range typeInfo.Fields {
			if field.Digits != nil && field.Digits.Dimensions > 0 {
				return true
			}
		}
	}
	return false
}

// RichTextField is a RichText field of one of the module's types (#1348).
type RichTextField struct {
	// Var is the package variable that checks its documents, and Spec the
	// JSON Schema it checks them against.
	Var, Name, Spec string
}

// RichTextFields lists the RichText fields of the module's types.
func (o *ModuleOutput) RichTextFields() []RichTextField {
	var fields []RichTextField
	for _, typeInfo := range o.Types {
		for _, field := range typeInfo.Fields {
			if field.RichText != nil {
				fields = append(fields, RichTextField{Var: codegen.GoRichTextVar(typeInfo.Name, field.Name), Name: field.Name, Spec: field.RichText.Spec})
			}
		}
	}
	return fields
}

// NeedsJSONValueMissing reports whether types.go's Validate checks a
// required any-JSON field (requiredAnyJSONField) or JSON array field
// (requiredStructuredJSONField), which call the jsonValueMissing helper.
func (o *ModuleOutput) NeedsJSONValueMissing() bool {
	for _, typeInfo := range o.Types {
		for _, field := range typeInfo.Fields {
			if requiredAnyJSONField(field) || requiredStructuredJSONField(field) {
				return true
			}
		}
	}
	return false
}

// ScalarValueCheck is one validate<Symbol>Value function in types.go: the
// scalar's own rules, checked before the scalar core's verdict is taken.
type ScalarValueCheck struct {
	Symbol string
	Name   string
	// Field is one field of the scalar, for validationStringExpr.
	Field FieldInfo
	Rules []codegen.ValidationRule
	// ScalarErrors is the field's go.scalar_errors value when it is "core"
	// (the scalar library's errors stand whenever the library refuses the
	// value) or "both" (the library's errors, then every rule error), and
	// empty for "rule".
	ScalarErrors string
}

// ScalarValueChecks returns one ScalarValueCheck per scalar whose values
// Validate hands to the scalar and that has rules of its own, in symbol
// order.
func (o *ModuleOutput) ScalarValueChecks() []ScalarValueCheck {
	bySymbol := map[string]ScalarValueCheck{}
	for _, typeInfo := range o.Types {
		for _, field := range typeInfo.Fields {
			if len(field.ScalarRules) == 0 || field.ScalarInfo == nil {
				continue
			}
			symbol := scalarSymbol(field)
			if _, seen := bySymbol[symbol]; seen {
				continue
			}
			bySymbol[symbol] = ScalarValueCheck{Symbol: symbol, Name: field.ScalarInfo.Name, Field: field, Rules: field.ScalarRules, ScalarErrors: field.ScalarErrors}
		}
	}
	checks := make([]ScalarValueCheck, 0, len(bySymbol))
	for _, check := range bySymbol {
		checks = append(checks, check)
	}
	sort.Slice(checks, func(i, j int) bool { return checks[i].Symbol < checks[j].Symbol })
	return checks
}

func (o *ModuleOutput) filterImports(usedAliases map[string]bool) []ModuleImport {
	var imports []ModuleImport
	for _, imp := range o.Imports {
		if usedAliases[imp.Alias] {
			imports = append(imports, imp)
		}
	}
	return imports
}

// WriteTypes writes all generated module files into outputDir: go.mod,
// scalars.go, enums.go, types.go, unions.go, identity.go, behaviors.go,
// state_machines.go, projection_capture.go, README.md and the descriptors,
// and with go.enums_package = "on" the enums package, enums/enums.go.
// Files whose content would be empty are removed when stale.
func WriteTypes(output *ModuleOutput, outputDir string) error {
	return WriteTypesWithProfile(output, outputDir, nil, false)
}

// WriteTypesWithProfile writes all generated module files with shared codegen profiling.
func WriteTypesWithProfile(output *ModuleOutput, outputDir string, prof *profile.Profiler, skipFormat bool, phasePrefixes ...string) error {
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return fmt.Errorf("failed to create directory: %w", err)
	}

	generator := codegen.NewFileGenerator(
		templatesFS,
		templateFuncs(),
		codegen.WithProfiler(prof, phasePrefixes...),
		codegen.WithSkipFormat(skipFormat),
	)
	if err := generateFile(generator, "module.tmpl", filepath.Join(outputDir, "go.mod"), output); err != nil {
		return fmt.Errorf("failed to generate go.mod: %w", err)
	}

	conditionalFiles := []codegen.ConditionalFile{
		// scalars.go also carries the ValidationErrors aliases types.go's
		// Validate() references, so it must exist whenever types.go does --
		// a schema with types but no scalars previously generated
		// uncompilable Go (the go.mod requires superscalar unconditionally).
		{Condition: output.WritesScalars(), Template: "scalars.tmpl", Filename: "scalars.go"},
		{Condition: len(output.Enums) > 0 || len(output.ImportedEnums) > 0, Template: "enums.tmpl", Filename: "enums.go"},
		{Condition: output.WritesEnumsPackage(), Template: "enums.tmpl", Filename: enumsPackageFile},
		{Condition: len(output.Types) > 0 || len(output.ImportedTypes) > 0 || len(output.ImportedUnions) > 0, Template: "types.tmpl", Filename: "types.go"},
		{Condition: len(output.Unions) > 0, Template: "unions.tmpl", Filename: "unions.go"},
		{Condition: output.Identity != nil, Template: "identity.tmpl", Filename: "identity.go"},
		{Condition: output.HasBehaviors(), Template: "behaviors.tmpl", Filename: "behaviors.go"},
		{Condition: output.HasStateMachines(), Template: "state_machines.tmpl", Filename: "state_machines.go"},
		{Condition: output.ProjectionCapture != nil, Template: "projection_capture.tmpl", Filename: "projection_capture.go"},
		{Condition: len(output.ArgumentLimits) > 0, Template: "argument_limits.tmpl", Filename: "argument_limits.go"},
	}

	// enums.tmpl renders a file of enums: enums.go of the types package,
	// and enums.go of the enums package (go.enums_package).
	enumsFiles := map[string]EnumsFile{
		filepath.Join(outputDir, "enums.go"):       output.enumsFile(),
		filepath.Join(outputDir, enumsPackageFile): output.enumsPackage(),
	}
	if err := codegen.WriteConditionalFilesParallel(conditionalFiles, outputDir, func(templateName, outputPath string) error {
		if file, ok := enumsFiles[outputPath]; ok {
			return generateFile(generator, templateName, outputPath, file)
		}
		return generateFile(generator, templateName, outputPath, output)
	}); err != nil {
		return err
	}
	if !output.WritesEnumsPackage() {
		if err := removeEmptyEnumsPackage(outputDir); err != nil {
			return err
		}
	}

	if err := generateFile(generator, "readme.tmpl", filepath.Join(outputDir, "README.md"), output); err != nil {
		return fmt.Errorf("failed to generate README.md: %w", err)
	}

	if err := writeDescriptors(output.VersionGraphs, filepath.Join(outputDir, "versiongraph")); err != nil {
		return err
	}
	var identity []DescriptorFile
	if output.Identity != nil {
		identity = append(identity, *output.Identity)
	}
	return writeDescriptors(identity, filepath.Join(outputDir, "identity"))
}

// writeDescriptors writes each descriptor as <dir>/<name>.json and removes
// the directory's other descriptors (each *.json the schema no longer
// writes), so a graph or a User table the schema dropped leaves none
// behind. Any other file stays; the directory goes only when nothing is
// left in it.
func writeDescriptors(descriptors []DescriptorFile, dir string) error {
	keep := map[string]bool{}
	if len(descriptors) > 0 {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("failed to create %s: %w", dir, err)
		}
	}
	for _, descriptor := range descriptors {
		name := descriptor.FileName + ".json"
		keep[name] = true
		if err := os.WriteFile(filepath.Join(dir, name), descriptor.JSON, 0o644); err != nil {
			return fmt.Errorf("failed to write %s/%s: %w", filepath.Base(dir), name, err)
		}
	}
	stale, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return err
	}
	for _, path := range stale {
		if !keep[filepath.Base(path)] {
			if err := os.Remove(path); err != nil {
				return fmt.Errorf("failed to remove stale %s: %w", path, err)
			}
		}
	}
	if len(descriptors) == 0 {
		if entries, err := os.ReadDir(dir); err == nil && len(entries) == 0 {
			if err := os.Remove(dir); err != nil {
				return fmt.Errorf("failed to remove the empty %s: %w", dir, err)
			}
		}
	}
	return nil
}

// generateFile generates a file from an embedded template, running .go
// outputs through gofmt.
func generateFile(generator *codegen.FileGenerator, templateName, outputPath string, data interface{}) error {
	return generator.GenerateFile(
		codegen.NewGoFileConfig(templatesFS, templateName, outputPath, data, templateFuncs()),
	)
}
