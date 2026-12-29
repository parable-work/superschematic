package validate

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"unicode/utf8"

	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/ir/richtext"
)

// Validator interprets an IR Schema to validate data at runtime. It applies
// the same validation rules as code-generated validators: required checks,
// scalar constraints (length, pattern, min/max), custom scalar validation,
// enum membership, and recursive nested-type validation.
type Validator struct {
	schema   *ir.Schema
	registry *Registry
	patterns map[string]*regexp.Regexp
	// fieldPatterns caches compiled @validatePattern regexes keyed by the
	// pattern string. A key present with a nil value marks a pattern that
	// failed to compile: enforcement fails closed (emits a pattern error
	// for any present value), matching the TS and Python behavior.
	fieldPatterns map[string]*regexp.Regexp
	// documents holds what each RichText field's documents are checked
	// against (#1348).
	documents      map[*ir.FieldDef]*richtext.Spec
	strictRegistry bool
}

// Option configures a Validator during construction.
type Option func(*Validator)

// WithRegistry sets a custom scalar validator registry. If not provided,
// an empty registry is used (IR constraints still apply; custom validation
// functions are simply not called).
func WithRegistry(r *Registry) Option {
	return func(v *Validator) {
		v.registry = r
	}
}

// WithStrictRegistry makes New panic when the schema declares HasCustomValidate
// scalars that have no entry in the registry. Use this in tests or service
// startup to catch silent gaps where a schema scalar's custom validator was
// never wired up. The default (strict=false) lets New succeed regardless;
// callers that want to inspect the gap without panicking can call
// Registry.MissingValidators directly.
func WithStrictRegistry(strict bool) Option {
	return func(v *Validator) {
		v.strictRegistry = strict
	}
}

// New creates a Validator for the given schema. All scalar regex patterns
// are pre-compiled during construction for efficient reuse.
//
// If WithStrictRegistry(true) is set, New panics when the schema has
// HasCustomValidate scalars without a matching registry entry; the panic
// message lists the missing canonical scalar names.
func New(schema *ir.Schema, opts ...Option) *Validator {
	v := &Validator{
		schema:        schema,
		registry:      NewRegistry(),
		patterns:      make(map[string]*regexp.Regexp),
		fieldPatterns: make(map[string]*regexp.Regexp),
		documents:     make(map[*ir.FieldDef]*richtext.Spec),
	}

	for _, opt := range opts {
		opt(v)
	}

	if v.strictRegistry {
		if missing := v.registry.MissingValidators(schema); len(missing) > 0 {
			panic(fmt.Sprintf(
				"validate: schema %q has HasCustomValidate scalars without registered validators: %v",
				schema.Name, missing,
			))
		}
	}

	for _, scalar := range schema.Scalars {
		if scalar.Pattern != "" {
			// Compile, never MustCompile: a schema can declare a scalar
			// of its own with any pattern, and any IR can reach New. A
			// pattern that does not compile is a nil entry, which
			// refuses every value, as a field's does.
			re, err := regexp.Compile(scalar.Pattern)
			if err != nil {
				re = nil
			}
			v.patterns[scalar.Pattern] = re
		}
	}

	for _, defs := range []map[string]*ir.TypeDef{schema.Types, schema.Inputs} {
		for _, td := range defs {
			for _, field := range td.Fields {
				if field.IsRichText() {
					// A schema that does not parse, which no loader makes,
					// leaves the standard blocks alone.
					spec, err := richtext.ParseSpec([]byte(field.RichTextSpecJSON()))
					if err != nil {
						spec = &richtext.Spec{}
					}
					v.documents[field] = spec
				}
				if field.ValidatePattern == "" {
					continue
				}
				if _, seen := v.fieldPatterns[field.ValidatePattern]; seen {
					continue
				}
				// Compile, never MustCompile: a bad pattern must not panic,
				// and it must not be skipped either -- the nil entry makes
				// validateFieldStringConstraints emit a pattern error.
				re, err := regexp.Compile(field.ValidatePattern)
				if err != nil {
					v.fieldPatterns[field.ValidatePattern] = nil
					continue
				}
				v.fieldPatterns[field.ValidatePattern] = re
			}
		}
	}

	return v
}

// ValidateType validates a data map against a named object type definition.
// Returns an empty ValidationErrors if the type is not found.
func (v *Validator) ValidateType(typeName string, data map[string]any) ValidationErrors {
	td, ok := v.schema.Types[typeName]
	if !ok {
		return NewValidationErrors()
	}
	return v.validateTypeDef(td, data)
}

// ValidateInput validates a data map against a named input type definition.
// Returns an empty ValidationErrors if the input is not found.
func (v *Validator) ValidateInput(typeName string, data map[string]any) ValidationErrors {
	td, ok := v.schema.Inputs[typeName]
	if !ok {
		return NewValidationErrors()
	}
	return v.validateTypeDef(td, data)
}

// validateTypeDef validates all fields of a type definition against a data map.
func (v *Validator) validateTypeDef(td *ir.TypeDef, data map[string]any) ValidationErrors {
	errs := NewValidationErrors()
	for _, field := range td.Fields {
		v.validateField(td, field, data, errs)
	}
	validateChecks(td, data, errs)
	return errs
}

// validateChecks judges data by the type's @check declarations, once each
// field they read holds by itself. A check names the fields, and data and
// errs have their keys.
func validateChecks(td *ir.TypeDef, data map[string]any, errs ValidationErrors) {
	if len(td.Checks) == 0 {
		return
	}
	keys := map[string]string{}
	for _, field := range td.Fields {
		if key := fieldKey(field); key != field.Name {
			keys[field.Name] = key
		}
	}
	checks := ir.Checks(td.Checks)
	if len(keys) > 0 {
		checks = make(ir.Checks, len(td.Checks))
		for i, check := range td.Checks {
			checks[i] = check.Rename(keys)
		}
	}
	values := func(key string) (any, bool) {
		value, there := data[key]
		return value, there
	}
	for _, refused := range checks.Refused(values, errs) {
		errs.AddFieldError(refused.Field, refused.Validator, refused.Message)
	}
}

// validateField validates a single field, dispatching to array or single-value logic.
func (v *Validator) validateField(td *ir.TypeDef, field *ir.FieldDef, data map[string]any, errs ValidationErrors) {
	key := fieldKey(field)
	value, exists := data[key]
	isRequired := field.Required && !field.AutoGenerated

	if isRequired && (!exists || value == nil) {
		errs.AddFieldError(key, "required", "required field")
		return
	}

	if !exists || value == nil {
		return
	}

	if u := v.schema.Unions[field.TypeRef.Name]; u.IsVariant() && !field.TypeRef.IsArray && !field.TypeRef.IsMap {
		v.validateVariantValue(td, u, key, data, value, errs)
		return
	}

	kind := v.resolveRefKind(field.TypeRef)

	if field.TypeRef.IsArray {
		// A required list means present, not non-empty: [] is a value, and
		// non-emptiness is declared with listMin. A present value that is not
		// a list is of the wrong JSON type, required or optional.
		if _, ok := value.([]any); !ok {
			errs.AddFieldError(key, "type", "expected an array")
			return
		}
		validateListBounds(field, key, value, errs)
		v.validateArrayField(field, key, kind, isRequired, value, errs)
	} else {
		v.validateSingleField(field, key, kind, isRequired, value, errs)
	}
}

// validateVariantValue validates the value of a field of the variant union u
// (D149) at key as the member its sibling names, as every generated
// validator does: "variant" while the sibling, u.By's field of td, holds no
// string u's arms map, "type" for a value that is no object, and otherwise
// the member's errors under key.
func (v *Validator) validateVariantValue(td *ir.TypeDef, u *ir.UnionDef, key string, data map[string]any, value any, errs ValidationErrors) {
	byKey := u.By
	for _, sibling := range td.Fields {
		if sibling != nil && sibling.Name == u.By {
			byKey = fieldKey(sibling)
		}
	}
	by, _ := data[byKey].(string)
	member, named := u.Arms[by]
	if !named {
		errs.AddFieldError(key, ir.VariantRule, "holds a value its "+byKey+" names no member for")
		return
	}
	m, ok := value.(map[string]any)
	if !ok {
		errs.AddFieldError(key, "type", "expected an object")
		return
	}
	if td := v.schema.Types[member]; td != nil {
		if nested := v.validateTypeDef(td, m); nested.HasErrors() {
			errs.AddNestedError(key, nested)
		}
	}
}

// validateListBounds enforces listMin and listMax on a list field. For an
// array of arrays (T[][]) they bound the outer list.
func validateListBounds(field *ir.FieldDef, key string, value any, errs ValidationErrors) {
	arr, ok := value.([]any)
	if !ok {
		return
	}
	if field.ValidateListMin != nil && len(arr) < *field.ValidateListMin {
		errs.AddFieldError(key, "listMin", "must contain at least "+strconv.Itoa(*field.ValidateListMin)+" items")
	}
	if field.ValidateListMax != nil && len(arr) > *field.ValidateListMax {
		errs.AddFieldError(key, "listMax", "must contain at most "+strconv.Itoa(*field.ValidateListMax)+" items")
	}
}

// validateSingleField validates a non-array field value based on its resolved kind.
func (v *Validator) validateSingleField(field *ir.FieldDef, key, kind string, required bool, value any, errs ValidationErrors) {
	switch kind {
	case "scalar":
		scalar := v.schema.Scalars[field.TypeRef.Name]
		var fieldErrs []ValidationError
		if required {
			fieldErrs = v.validateScalarRequired(scalar, value)
		} else {
			fieldErrs = v.validateScalarValue(scalar, value)
		}
		fieldErrs = append(fieldErrs, validateFieldNumericConstraints(field, value)...)
		fieldErrs = append(fieldErrs, v.validateFieldStringConstraints(field, value)...)
		fieldErrs = append(fieldErrs, validateFieldDigits(field, value)...)
		if len(fieldErrs) == 0 {
			fieldErrs = v.validateRichText(field, value)
		}
		errs.SetFieldErrors(key, fieldErrs)

	case "enum":
		enum := v.schema.Enums[field.TypeRef.Name]
		fieldErrs := v.validateEnumValue(enum, value)
		if len(fieldErrs) == 0 {
			fieldErrs = validateEnumPart(field, value)
		}
		errs.SetFieldErrors(key, fieldErrs)

	case "type", "input":
		v.validateObjectValue(field, key, kind, value, errs)

	case "builtin":
		if typeErr := builtinTypeError(field.TypeRef.Name, value); typeErr != nil {
			errs.SetFieldErrors(key, []ValidationError{*typeErr})
			return
		}
		// A required String or ID holding "" is missing, and its rules are
		// not checked, as the TS, Rust and Python validators read it.
		if required && isBuiltinString(field.TypeRef.Name) {
			if s, ok := value.(string); ok && s == "" {
				errs.AddFieldError(key, "required", "required field")
				return
			}
		}
		for _, fieldErr := range validateFieldNumericConstraints(field, value) {
			errs.AddFieldError(key, fieldErr.Validator, fieldErr.Message)
		}
		for _, fieldErr := range v.validateFieldStringConstraints(field, value) {
			errs.AddFieldError(key, fieldErr.Validator, fieldErr.Message)
		}
	}
}

// validateRichText holds a RichText field's value to the document's rules
// (#1348), one error for each problem.
func (v *Validator) validateRichText(field *ir.FieldDef, value any) []ValidationError {
	spec := v.documents[field]
	if spec == nil {
		return nil
	}
	// Through JSON: a value may hold its numbers as json.Number.
	text, err := json.Marshal(value)
	if err != nil {
		return []ValidationError{{Validator: "richText", Message: richtext.NotADocument}}
	}
	var errs []ValidationError
	for _, message := range richtext.Messages(richtext.Check(text, spec)) {
		errs = append(errs, ValidationError{Validator: "richText", Message: message})
	}
	return errs
}

// validateArrayField validates an array field, applying per-element
// validation at key[i]. For an array of arrays (T[][]) each element must be
// a list: a null one is "required" and any other value is "type", both at
// key[i]. Each inner element is validated at key[i][j].
func (v *Validator) validateArrayField(field *ir.FieldDef, key, kind string, required bool, value any, errs ValidationErrors) {
	arr, ok := value.([]any)
	if !ok {
		return
	}

	for i, elem := range arr {
		elemKey := fmt.Sprintf("%s[%d]", key, i)
		if !field.TypeRef.IsArrayOfArrays {
			v.validateArrayElem(field, elemKey, kind, required, elem, errs)
			continue
		}
		inner, isList := elem.([]any)
		if elem == nil || (isList && inner == nil) {
			errs.AddFieldError(elemKey, "required", "required field")
			continue
		}
		if !isList {
			errs.AddFieldError(elemKey, "type", "expected an array")
			continue
		}
		for j, innerElem := range inner {
			v.validateArrayElem(field, fmt.Sprintf("%s[%d]", elemKey, j), kind, required, innerElem, errs)
		}
	}
}

// validateArrayElem validates one element of an array field at elemKey. A
// list element is never null, in a required list and an optional one alike.
// The field's own constraints (length, pattern, bounds) apply to each element.
func (v *Validator) validateArrayElem(field *ir.FieldDef, elemKey, kind string, required bool, elem any, errs ValidationErrors) {
	if elem == nil {
		errs.AddFieldError(elemKey, "required", "required field")
		return
	}

	switch kind {
	case "scalar":
		scalar := v.schema.Scalars[field.TypeRef.Name]
		var elemErrs []ValidationError
		if required {
			elemErrs = v.validateScalarRequired(scalar, elem)
		} else {
			elemErrs = v.validateScalarValue(scalar, elem)
		}
		elemErrs = append(elemErrs, validateFieldNumericConstraints(field, elem)...)
		elemErrs = append(elemErrs, v.validateFieldStringConstraints(field, elem)...)
		elemErrs = append(elemErrs, validateFieldDigits(field, elem)...)
		errs.SetFieldErrors(elemKey, elemErrs)

	case "enum":
		enum := v.schema.Enums[field.TypeRef.Name]
		elemErrs := v.validateEnumValue(enum, elem)
		errs.SetFieldErrors(elemKey, elemErrs)

	case "type", "input":
		v.validateObjectValue(field, elemKey, kind, elem, errs)

	case "builtin":
		if typeErr := builtinTypeError(field.TypeRef.Name, elem); typeErr != nil {
			errs.SetFieldErrors(elemKey, []ValidationError{*typeErr})
			return
		}
		for _, elemErr := range validateFieldNumericConstraints(field, elem) {
			errs.AddFieldError(elemKey, elemErr.Validator, elemErr.Message)
		}
		for _, elemErr := range v.validateFieldStringConstraints(field, elem) {
			errs.AddFieldError(elemKey, elemErr.Validator, elemErr.Message)
		}
	}
}

// validateObjectValue validates a value of an object-typed field, or one
// element of a list of them, at key: an object's field errors nest under
// key, and any other JSON value is "type".
func (v *Validator) validateObjectValue(field *ir.FieldDef, key, kind string, value any, errs ValidationErrors) {
	m, ok := value.(map[string]any)
	if !ok {
		errs.AddFieldError(key, "type", "expected an object")
		return
	}
	td := v.schema.Types[field.TypeRef.Name]
	if kind == "input" {
		td = v.schema.Inputs[field.TypeRef.Name]
	}
	nested := v.validateTypeDef(td, m)
	if nested.HasErrors() {
		errs.AddNestedError(key, nested)
	}
}

func validateFieldNumericConstraints(field *ir.FieldDef, value any) []ValidationError {
	if !field.HasRange() {
		return nil
	}
	numericValue, ok := toFloat64(value)
	if !ok {
		return nil
	}

	var errs []ValidationError
	if field.ValidateMin != nil && numericValue < *field.ValidateMin {
		errs = append(errs, ValidationError{
			Validator: "min",
			Message: "must be at least " +
				strconv.FormatFloat(*field.ValidateMin, 'f', -1, 64),
		})
	}
	if field.ValidateMax != nil && numericValue > *field.ValidateMax {
		errs = append(errs, ValidationError{
			Validator: "max",
			Message: "must be at most " +
				strconv.FormatFloat(*field.ValidateMax, 'f', -1, 64),
		})
	}
	return errs
}

// validateFieldStringConstraints enforces the field-level string constraint
// triple (@validateMinLength, @validateMaxLength, @validatePattern), mirroring
// the TS validateFieldLevelStringConstraints and Python semantics: absent/nil
// values are skipped by the caller, a present empty string IS checked, and an
// uncompilable pattern fails closed with a pattern error.
func (v *Validator) validateFieldStringConstraints(field *ir.FieldDef, value any) []ValidationError {
	if !field.HasText() {
		return nil
	}
	s, ok := value.(string)
	if !ok {
		return nil
	}

	var errs []ValidationError
	length := utf8.RuneCountInString(s)
	if field.ValidateMinLength != nil && length < *field.ValidateMinLength {
		errs = append(errs, ValidationError{
			Validator: "minLength",
			Message:   "must be at least " + strconv.Itoa(*field.ValidateMinLength) + " characters",
		})
	}
	if field.ValidateMaxLength != nil && length > *field.ValidateMaxLength {
		errs = append(errs, ValidationError{
			Validator: "maxLength",
			Message:   "must be at most " + strconv.Itoa(*field.ValidateMaxLength) + " characters",
		})
	}
	if field.ValidatePattern != "" {
		re := v.fieldPatterns[field.ValidatePattern]
		if re == nil || !re.MatchString(s) {
			errs = append(errs, ValidationError{Validator: "pattern", Message: "invalid format"})
		}
	}
	return errs
}

// validateEnumValue checks that a value matches one of the enum's allowed values.
func (v *Validator) validateEnumValue(enum *ir.EnumDef, value any) []ValidationError {
	s, ok := value.(string)
	if !ok {
		return []ValidationError{{Validator: "type", Message: "expected string value"}}
	}

	for _, ev := range enum.Values {
		match := ev.SerializedAs
		if match == "" {
			match = ev.Name
		}
		if s == match {
			return nil
		}
	}

	return []ValidationError{{Validator: "enum", Message: "must be one of the allowed values"}}
}

// validateEnumPart refuses a member of the field's enum that its Validate's
// in leaves out.
func validateEnumPart(field *ir.FieldDef, value any) []ValidationError {
	if text, ok := value.(string); !field.HasIn() || !ok || slices.Contains(field.ValidateIn, text) {
		return nil
	}
	return []ValidationError{{Validator: "in", Message: field.InMessage()}}
}

// resolveRefKind determines what category a TypeRef refers to within the schema.
// Returns "scalar", "enum", "type", "input", or "builtin".
func (v *Validator) resolveRefKind(ref ir.TypeRef) string {
	if _, ok := v.schema.Scalars[ref.Name]; ok {
		return "scalar"
	}
	if _, ok := v.schema.Enums[ref.Name]; ok {
		return "enum"
	}
	if _, ok := v.schema.Types[ref.Name]; ok {
		return "type"
	}
	if _, ok := v.schema.Inputs[ref.Name]; ok {
		return "input"
	}
	if ir.IsBuiltinScalar(ref.Name) {
		return "builtin"
	}
	return "builtin"
}

// fieldKey returns the JSON key used to look up a field value in a data map.
// Uses JSONTag if set, otherwise falls back to the field name.
func fieldKey(f *ir.FieldDef) string {
	if f.JSONTag != "" {
		return f.JSONTag
	}
	return f.Name
}

// builtinTypeError returns the "type" error for a builtin field value of the
// wrong JSON type, or nil. The IR's string, number and boolean are checked,
// and so are the GraphQL builtin names; any other name is not. The field's
// own constraints are checked only on a value that passes.
func builtinTypeError(typeName string, value any) *ValidationError {
	switch typeName {
	case "string", "String", "ID":
		if _, ok := value.(string); ok {
			return nil
		}
		return &ValidationError{Validator: "type", Message: "expected a string"}
	case "number", "Float":
		if _, ok := toFloat64(value); ok {
			return nil
		}
		return &ValidationError{Validator: "type", Message: "expected a number"}
	case "Int":
		if _, ok := toInt64(value); ok {
			return nil
		}
		return &ValidationError{Validator: "type", Message: "expected an integer"}
	case "boolean", "Boolean":
		if _, ok := value.(bool); ok {
			return nil
		}
		return &ValidationError{Validator: "type", Message: "expected a boolean"}
	}
	return nil
}

// isBuiltinString returns true for built-in scalar types that are string-based.
func isBuiltinString(name string) bool {
	return name == "String" || name == "ID"
}
