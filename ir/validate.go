package ir

import (
	"fmt"
	"maps"
	"slices"
)

// validateConfig holds options that modify validation behavior.
type validateConfig struct {
	knownExternals         map[string]bool
	scalarAliasIdx         ScalarAliasIndex
	strictScalarResolution bool
}

// ValidateOption configures schema validation behavior.
type ValidateOption func(*validateConfig)

// WithKnownExternals supplies a set of external type names that should be
// treated as resolved during validation. This is used for types imported
// from other schemas that are not present in the current schema definition.
func WithKnownExternals(externals map[string]bool) ValidateOption {
	return func(cfg *validateConfig) {
		cfg.knownExternals = externals
	}
}

// WithScalarAliasIndex supplies a scalar alias index for resolving short
// scalar aliases (e.g., "Slug") and namespaced canonical names (e.g.,
// "Identity.UUID") during validation.
func WithScalarAliasIndex(index ScalarAliasIndex) ValidateOption {
	return func(cfg *validateConfig) {
		cfg.scalarAliasIdx = index
	}
}

// WithStrictScalarResolution requires scalar alias lookups to resolve
// unambiguously. When enabled, a short alias that maps to multiple
// namespaced scalars (e.g., "Slug" matching both "Identity.Slug" and
// "Content.Slug") is treated as unresolvable.
func WithStrictScalarResolution() ValidateOption {
	return func(cfg *validateConfig) {
		cfg.strictScalarResolution = true
	}
}

// Validate checks the schema for dangling type references and malformed
// imports. It walks all TypeRef.Name values in types, operations, and union
// member lists, verifying that each resolves to a known definition, and
// verifies that every import is a named import. It also checks the TypeRef
// invariants of an array of arrays: isArrayOfArrays requires isArray and
// excludes isMap, and what a type's @stateMachine and @fenced declarations
// decide alone (D118, validateStateMachines; D119, validateFences), and
// refuses a wire rule on a field that cannot carry it (validateWireRules).
// The checks that read hydrated scalar metadata are
// [Schema.ValidateHydrated]'s.
//
// Resolution sources (checked in order):
//   - schema.Scalars
//   - schema.Types
//   - schema.Enums
//   - schema.Unions
//   - Known externals (via [WithKnownExternals])
//   - Scalar alias index (via [WithScalarAliasIndex])
func (s *Schema) Validate(opts ...ValidateOption) []error {
	cfg := &validateConfig{}
	for _, opt := range opts {
		opt(cfg)
	}

	var errs []error

	errs = append(errs, s.validateImports()...)
	errs = append(errs, s.validateDocs()...)
	errs = append(errs, s.validateEnums()...)
	errs = append(errs, s.validateSchemaTenancy()...)
	errs = append(errs, s.validateClassificationPolicies()...)

	for _, name := range slices.Sorted(maps.Keys(s.Types)) {
		errs = append(errs, s.validateTypeDef(cfg, s.Types[name])...)
	}

	for _, set := range s.OperationSets {
		if set == nil {
			continue
		}
		errs = append(errs, s.validateOperationSet(cfg, set)...)
	}

	for _, name := range slices.Sorted(maps.Keys(s.Unions)) {
		u := s.Unions[name]
		for _, memberName := range u.Types {
			if !s.isResolvable(cfg, memberName) {
				errs = append(errs, fmt.Errorf("union %s references unknown member type %q", u.Name, memberName))
			}
		}
		if err := u.ValidateVariant(); err != nil {
			errs = append(errs, err)
		}
	}

	for _, name := range slices.Sorted(maps.Keys(s.CompositeDefaults)) {
		def := s.CompositeDefaults[name]
		if def == nil {
			errs = append(errs, fmt.Errorf("composite default %q is nil", name))
			continue
		}
		if def.Type != name {
			errs = append(errs, fmt.Errorf("composite default key %q does not match target type %q", name, def.Type))
		}
		if _, ok := s.Types[def.Type]; !ok {
			errs = append(errs, fmt.Errorf("composite default %q references unknown local type %q", name, def.Type))
		}
	}

	return errs
}

// validateImports enforces the named-import invariant: every import names its
// package and lists at least one symbol, and the "*" wildcard does not exist
// in v2.
func (s *Schema) validateImports() []error {
	var errs []error
	for i, imp := range s.Imports {
		if imp.Package == "" {
			errs = append(errs, fmt.Errorf("import[%d] has an empty package", i))
		}
		if len(imp.Types) == 0 {
			errs = append(errs, fmt.Errorf("import of %q lists no symbols; imports are always named in v2", imp.Package))
		}
		for _, typeName := range imp.Types {
			switch typeName {
			case "*":
				errs = append(errs, fmt.Errorf("import of %q uses the %q wildcard; imports are always named in v2", imp.Package, "*"))
			case "":
				errs = append(errs, fmt.Errorf("import of %q lists an empty symbol name", imp.Package))
			}
		}
	}
	return errs
}

func (s *Schema) validateTypeDef(cfg *validateConfig, td *TypeDef) []error {
	var errs []error
	for _, f := range td.Fields {
		if f.RequiredNull {
			if invalidRequiredNullField(f) {
				errs = append(errs, fmt.Errorf("%s.%s has an invalid required-null field definition: RequiredNull is required, has no value type and takes no wrapper, default or rule", td.Name, f.Name))
			}
			continue
		}
		if !s.isResolvable(cfg, f.TypeRef.Name) {
			errs = append(errs, fmt.Errorf("%s.%s references unknown type %q", td.Name, f.Name, f.TypeRef.Name))
		}
		if f.PlatformDefault != "" && f.PlatformDefault != f.TypeRef.Name {
			errs = append(errs, fmt.Errorf("%s.%s platform default %q does not match field type %q", td.Name, f.Name, f.PlatformDefault, f.TypeRef.Name))
		}
		errs = append(errs, validateArrayOfArrays(td.Name+"."+f.Name, f.TypeRef)...)
		errs = append(errs, validateDigitRules(td.Name, f)...)
		errs = append(errs, validateEnumPart(td.Name+"."+f.Name, f.TypeRef, f.ValueRules)...)
		errs = append(errs, validateWireRules(td, f)...)
		if f.Relation != nil && f.Relation.OnDelete != "" {
			switch f.Relation.OnDelete {
			case "CASCADE", "RESTRICT", "NO ACTION":
			case "SET NULL":
				// SET NULL writes null into the foreign key column, which a
				// required relation's NOT NULL column refuses (D83).
				if f.Required && f.IsForeignKey() {
					errs = append(errs, fmt.Errorf(`%s.%s ForeignKey onDelete "SET NULL" needs a nullable ID: declare it Nullable<ForeignKey<%s, %s, { onDelete: "SET NULL" }>>, or pick CASCADE, RESTRICT or NO ACTION`, td.Name, f.Name, f.TypeRef.Name, f.Relation.Type))
				} else if f.Required {
					errs = append(errs, fmt.Errorf(`%s.%s relation onDelete "SET NULL" needs a nullable relation: declare it Nullable<Relation<%s, { onDelete: "SET NULL" }>>, or pick CASCADE, RESTRICT or NO ACTION`, td.Name, f.Name, f.Relation.Type))
				}
			case "SET DEFAULT":
				// SET DEFAULT writes the foreign key column's DEFAULT on
				// delete, which a required relation's NOT NULL column
				// refuses unless Default<Relation<T, ...>, V> supplies one
				// (D83). A nullable relation defaults to NULL when unset.
				if f.Required && f.Default == nil && f.IsForeignKey() {
					errs = append(errs, fmt.Errorf(`%s.%s ForeignKey onDelete "SET DEFAULT" needs a default on a required ID: declare it Default<ForeignKey<%s, %s, { onDelete: "SET DEFAULT" }>, V>, make it nullable, or pick CASCADE, RESTRICT or NO ACTION`, td.Name, f.Name, f.TypeRef.Name, f.Relation.Type))
				} else if f.Required && f.Default == nil {
					errs = append(errs, fmt.Errorf(`%s.%s relation onDelete "SET DEFAULT" needs a default on a required relation: declare it Default<Relation<%s, { onDelete: "SET DEFAULT" }>, V>, make it nullable, or pick CASCADE, RESTRICT or NO ACTION`, td.Name, f.Name, f.Relation.Type))
				}
			default:
				errs = append(errs, fmt.Errorf("%s.%s relation onDelete %q is invalid (want CASCADE, RESTRICT, NO ACTION, SET NULL, or SET DEFAULT)", td.Name, f.Name, f.Relation.OnDelete))
			}
		}
		for _, arg := range f.Arguments {
			if !s.isResolvable(cfg, arg.TypeRef.Name) {
				errs = append(errs, fmt.Errorf("%s.%s argument %q references unknown type %q", td.Name, f.Name, arg.Name, arg.TypeRef.Name))
			}
			where := fmt.Sprintf("%s.%s argument %q", td.Name, f.Name, arg.Name)
			errs = append(errs, validateArrayOfArrays(where, arg.TypeRef)...)
			errs = append(errs, validateArgDigitRules(where, arg)...)
			errs = append(errs, validateEnumPart(where, arg.TypeRef, arg.ValueRules)...)
		}
	}
	if err := ValidateTypeDisplay(td.Display); err != nil {
		errs = append(errs, fmt.Errorf("type %s: %w", td.Name, err))
	}
	errs = append(errs, s.validateChecks(td)...)
	errs = append(errs, s.validateStateMachines(td)...)
	errs = append(errs, s.validateFences(td)...)
	errs = append(errs, validateAudience(td)...)
	errs = append(errs, validateShare(td)...)
	errs = append(errs, validateAudit(td)...)
	errs = append(errs, validateClassification(td)...)
	errs = append(errs, validateTeams(td)...)
	errs = append(errs, validateTenancy(td)...)
	errs = append(errs, validateRowFeatures(td)...)
	errs = append(errs, validateSearchable(td)...)
	errs = append(errs, validateEvents(td)...)
	errs = append(errs, validateAgents(td)...)
	errs = append(errs, validateParties(td)...)
	if err := validateErasure(td); err != nil {
		errs = append(errs, err)
	}
	return errs
}

func (s *Schema) validateOperationSet(cfg *validateConfig, set *OperationSet) []error {
	var errs []error
	if err := ValidateOperationSetMCP(set.MCP); err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", set.Name, err))
	}
	for _, op := range set.Operations {
		switch {
		case op.FileDownload != nil:
			// A FileDownload result (D81) is a file, which names no type.
			if op.TypeRef != (TypeRef{}) {
				errs = append(errs, fmt.Errorf("%s.%s answers a FileDownload, which names no result type, and names %q", set.Name, op.Name, op.TypeRef.Name))
			}
			errs = append(errs, ValidateFileDownload(set.Name+"."+op.Name, op.FileDownload)...)
		case !s.isResolvable(cfg, op.TypeRef.Name):
			errs = append(errs, fmt.Errorf("%s.%s references unknown type %q", set.Name, op.Name, op.TypeRef.Name))
		}
		errs = append(errs, validateArrayOfArrays(set.Name+"."+op.Name, op.TypeRef)...)
		errs = append(errs, validateOperationWireRules(set, op)...)
		for _, arg := range op.Arguments {
			if !s.isResolvable(cfg, arg.TypeRef.Name) {
				errs = append(errs, fmt.Errorf("%s.%s argument %q references unknown type %q", set.Name, op.Name, arg.Name, arg.TypeRef.Name))
			}
			where := fmt.Sprintf("%s.%s argument %q", set.Name, op.Name, arg.Name)
			errs = append(errs, validateArrayOfArrays(where, arg.TypeRef)...)
			errs = append(errs, validateArgDigitRules(where, arg)...)
			errs = append(errs, validateEnumPart(where, arg.TypeRef, arg.ValueRules)...)
		}
		if err := ValidateOperationPage(set.Name+"."+op.Name, op); err != nil {
			errs = append(errs, err.(interface{ Unwrap() []error }).Unwrap()...)
		}
	}
	return errs
}

// ValidateHydrated runs the checks that read the metadata a loader hydrates
// onto each ScalarDef from the scalar registry. Validate cannot run them: a
// frontend validates the IR it built before the loader hydrates it, and a
// TypeScript brand carries only the scalar's name until then. Run it once
// the scalars are hydrated.
//
// It checks that the validators hold every scalar whose language primitive
// is object to JSON (ScalarDef.ObjectJSONError): a data-form scalar written
// by name and primitive only is a catalog reference, which only hydration
// fills in. And it checks
// Validate<T, { uploadMaxBytes }> on every field of a type and every
// operation: the bound is positive and the field is a single file-upload
// scalar, one whose ScalarDef carries FileUpload metadata. And it refuses
// @writeNull on an optional single any-JSON scalar
// (validateHydratedWireRules).
func (s *Schema) ValidateHydrated() []error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(s.Scalars)) {
		if err := s.Scalars[name].ObjectJSONError(); err != nil {
			errs = append(errs, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(s.Types)) {
		td := s.Types[name]
		if td == nil {
			continue
		}
		for _, f := range td.Fields {
			errs = append(errs, s.validateFieldUploadMaxBytes(td.Name, f)...)
			errs = append(errs, s.validateHydratedWireRules(td, f)...)
		}
	}
	for _, set := range s.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			errs = append(errs, s.validateFieldUploadMaxBytes(set.Name, op)...)
		}
	}
	return errs
}

// validateFieldUploadMaxBytes checks Validate<T, { uploadMaxBytes }>: the
// bound is positive and the field is a single file-upload scalar, one whose
// ScalarDef carries FileUpload metadata.
func (s *Schema) validateFieldUploadMaxBytes(owner string, field *FieldDef) []error {
	if field.ValidateUploadMaxBytes == nil {
		return nil
	}
	var errs []error
	if *field.ValidateUploadMaxBytes <= 0 {
		errs = append(errs, fmt.Errorf("%s.%s uploadMaxBytes must be positive", owner, field.Name))
	}
	if field.TypeRef.IsArray || field.TypeRef.IsMap || !s.isUploadScalar(field.TypeRef.Name) {
		errs = append(errs, fmt.Errorf("%s.%s uploadMaxBytes requires a file-upload scalar", owner, field.Name))
	}
	return errs
}

func (s *Schema) isUploadScalar(name string) bool {
	scalar, ok := s.Scalars[name]
	return ok && scalar != nil && scalar.FileUpload != nil
}

func (s *Schema) isResolvable(cfg *validateConfig, name string) bool {
	if _, ok := s.Scalars[name]; ok {
		return true
	}
	if _, ok := s.Types[name]; ok {
		return true
	}
	if _, ok := s.Enums[name]; ok {
		return true
	}
	if _, ok := s.Unions[name]; ok {
		return true
	}
	if cfg.knownExternals != nil && cfg.knownExternals[name] {
		return true
	}
	res := cfg.scalarAliasIdx.Resolve(name)
	if res.Status == ScalarAliasResolutionResolved {
		return true
	}
	if res.Status == ScalarAliasResolutionAmbiguous && !cfg.strictScalarResolution {
		return true
	}
	return false
}

// invalidRequiredNullField keeps the data forms as narrow as the TypeScript
// RequiredNull marker (D130): a required-null field is required, has no
// value type, and takes no wrapper, default or rule.
func invalidRequiredNullField(f *FieldDef) bool {
	return !f.Required ||
		f.TypeRef.Name != "" || f.TypeRef.IsArray || f.TypeRef.IsMap ||
		f.Default != nil || f.PlatformDefault != "" ||
		f.Any() || f.ValidateUploadMaxBytes != nil ||
		f.AutoGenerated || f.JsonField || f.RichText != nil || f.Secret || f.Runtime || f.Encrypted || f.EncryptedAtRest ||
		f.Relation != nil || f.HasMany || f.ManyToMany || f.HasWireRule()
}
