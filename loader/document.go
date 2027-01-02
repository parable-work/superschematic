package loader

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/loader/access"
	"github.com/parable-work/superschematic/internal/loader/agents"
	"github.com/parable-work/superschematic/internal/loader/conversations"
	"github.com/parable-work/superschematic/internal/loader/erasure"
	"github.com/parable-work/superschematic/internal/loader/idempotency"
	"github.com/parable-work/superschematic/internal/loader/imports"
	"github.com/parable-work/superschematic/internal/loader/mcpevents"
	"github.com/parable-work/superschematic/internal/loader/mcptasks"
	"github.com/parable-work/superschematic/internal/loader/moderation"
	"github.com/parable-work/superschematic/internal/loader/notifications"
	"github.com/parable-work/superschematic/internal/loader/schemafile"
	"github.com/parable-work/superschematic/internal/loader/tenancy"
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// LoadDocument builds the Schema IR of one schema file's document on its
// own, the way an engine takes a schema (D16): the document names its
// schema and kind, and there is no service config, sidecar file or
// dependency. It runs the checks a service load runs on its data files:
// the merge with the registry's decorators and behaviors, the scalar
// catalog, the IR checks and the verification pass, which holds each
// type's behaviors to their declarations. source names the file in errors.
func LoadDocument(doc *schemafile.Document, source string, opts ...Option) (*ir.Schema, error) {
	return LoadDocuments([]SourcedDocument{{Source: source, Document: doc}}, opts...)
}

// SourcedDocument is one schema file's document and the name its errors
// give it: a file's path, or its place in a request.
type SourcedDocument struct {
	Source   string
	Document *schemafile.Document
	// Borrowed names the DB service the document's types are of when it is
	// another's than the schema's: the types come to the schema marked with
	// it (ir.TypeDef.Borrowed, #1325). Empty for a document of the schema's
	// own.
	Borrowed string
}

// LoadDocuments builds the Schema IR of one schema from the documents of
// several schema files, as LoadDocument builds it from one: the documents a
// publish carries of a database's schemas (D117), as format --to=json
// writes them. Each document names the schema and its kind, and every one
// names the same. The documents merge in order, as a service load merges
// its data files, and the checks run once on the merged schema. A
// database's documents are loaded for its dialect (WithDialects).
func LoadDocuments(docs []SourcedDocument, opts ...Option) (*ir.Schema, error) {
	var o loadOptions
	for _, opt := range opts {
		opt(&o)
	}
	reg := o.registryOrCore()
	var importSites []verify.ImportSite
	var capabilityUses []verify.CapabilityUse
	locations := make(map[string]verify.SourceLocation)
	for _, sourced := range docs {
		recordDocumentLocations(locations, sourced.Document, sourced.Source)
		if len(o.dependencies) > 0 {
			for _, imp := range sourced.Document.Imports {
				importSites = append(importSites, verify.ImportSite{Package: imp.Package, File: sourced.Source})
			}
		}
		capabilityUses = append(capabilityUses, documentCapabilityUses(sourced.Document, sourced.Source, reg)...)
	}
	schema, err := mergeDocuments(docs, reg)
	if err != nil {
		return nil, err
	}
	var errs []error
	var externalEnums map[string]*ir.EnumDef
	var externalUnions map[string]*ir.UnionDef
	var depKinds map[string]ir.SchemaKind
	if len(o.dependencies) > 0 {
		depKinds = make(map[string]ir.SchemaKind, len(o.dependencies))
		for _, name := range slices.Sorted(maps.Keys(o.dependencies)) {
			dep := o.dependencies[name]
			if dep == nil {
				continue
			}
			depKinds[name] = dep.Kind
			schema.Dependencies = append(schema.Dependencies, ir.ServiceRef{Name: name, Kind: dep.Kind})
			for enumName, enumDef := range dep.Enums {
				if externalEnums == nil {
					externalEnums = make(map[string]*ir.EnumDef)
				}
				externalEnums[enumName] = enumDef
			}
			for unionName, unionDef := range dep.Unions {
				if unionDef == nil || !unionDef.IsVariant() {
					continue
				}
				if externalUnions == nil {
					externalUnions = make(map[string]*ir.UnionDef)
				}
				externalUnions[unionName] = unionDef
			}
		}
	}
	if err := applyCompositeDefaults(schema, o.compositeDefaults, externalEnums); err != nil {
		return nil, err
	}
	externals := schemafile.ImportedTypeNames(schema)
	for _, name := range languagePrimitiveNames {
		externals[name] = true
	}
	for _, e := range schema.Validate(ir.WithKnownExternals(externals)) {
		errs = append(errs, fmt.Errorf("%s: %s", schema.Name, e.Error()))
	}
	if err := validateHydrated(schema); err != nil {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if err := validateDefaultValues(schema, externalEnums); err != nil {
		return nil, err
	}
	if err := applySidecars(schema, o.sidecars, reg); err != nil {
		return nil, err
	}
	return o.runVerify(schema, verify.Input{
		Naming:                 o.naming,
		Registry:               reg,
		Dialects:               o.dialects,
		Dependencies:           depKinds,
		DependencySchemas:      o.dependencies,
		Locations:              locations,
		ImportSites:            importSites,
		CapabilityUses:         capabilityUses,
		ExternalEnums:          externalEnums,
		ExternalUnions:         externalUnions,
		SearchFoldsDiacritics:  o.searchFoldsDiacritics,
		SearchEnvironment:      o.searchEnvironment,
		SearchEnvironmentIndex: o.searchEnvironmentIndex,
		SearchIndexTable:       o.searchIndexTable,
	})
}

// mergeDocuments merges the documents of one schema in order, marks the
// types of a borrowed one, and hydrates the scalars they name.
func mergeDocuments(docs []SourcedDocument, reg *registry.Registry) (*ir.Schema, error) {
	if len(docs) == 0 {
		return nil, errors.New("no schema documents to load")
	}
	first := docs[0]
	for _, sourced := range docs {
		doc, source := sourced.Document, sourced.Source
		if doc.Name == "" {
			return nil, fmt.Errorf("%s: the document names no schema (name)", source)
		}
		if doc.Kind == "" {
			return nil, fmt.Errorf("%s: the document names no kind (kind)", source)
		}
		if doc.Name != first.Document.Name {
			return nil, fmt.Errorf("%s is a document of %s, and %s of %s: the documents are one schema's", first.Source, first.Document.Name, source, doc.Name)
		}
		if doc.Kind != first.Document.Kind {
			return nil, fmt.Errorf("%s names the kind %s, and %s the kind %s: the documents are one schema's", first.Source, first.Document.Kind, source, doc.Kind)
		}
	}
	schema := ir.NewSchema(first.Document.Name, first.Document.Kind)
	var errs []error
	for _, sourced := range docs {
		errs = append(errs, schemafile.MergeWith(sourced.Document, schema, sourced.Source, reg)...)
		if sourced.Borrowed != "" {
			for _, td := range sourced.Document.Types {
				td.Borrowed = sourced.Borrowed
			}
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
		return nil, err
	}
	return schema, nil
}

// StoredFields merges a DB schema's documents and gives each class the
// fields a build stores in its table that the documents do not write: those
// the loader fills a marked class with (a table of teams' members, a
// notifier's inbox, #1360's share links), and an @audience's columns. A
// class that is a JSON shape though it does not say so is marked as one. It
// runs no check and expands nothing else, so the schema is no one's to
// build from: a planner reads another service's tables from it, whose own
// build has checked them, and whose dependencies and extensions it need not
// have (#1325).
func StoredFields(docs []SourcedDocument, opts ...Option) (*ir.Schema, error) {
	var o loadOptions
	for _, opt := range opts {
		opt(&o)
	}
	reg := o.registryOrCore()
	schema, err := mergeDocuments(docs, reg)
	if err != nil {
		return nil, err
	}
	inferJSONShapes(schema)
	if _, err := idempotency.Expand(schema); err != nil {
		return nil, err
	}
	access.Expand(schema)
	conversations.Expand(schema)
	notifications.Expand(schema)
	moderation.Expand(schema)
	agents.Expand(schema)
	mcptasks.Expand(schema)
	mcpevents.Expand(schema)
	imports.Expand(schema)
	erasure.Expand(schema)
	tenancy.Expand(schema)
	return schema, hydrateScalarsFromRegistry(schema, reg.Scalars())
}

func applySidecars(schema *ir.Schema, sidecars map[string]json.RawMessage, reg *registry.Registry) error {
	if len(sidecars) == 0 {
		return nil
	}
	specs := make(map[string]registry.DocumentSpec, len(reg.Documents()))
	for _, spec := range reg.Documents() {
		specs[spec.Name] = spec
	}
	for _, name := range slices.Sorted(maps.Keys(sidecars)) {
		spec, ok := specs[name]
		if !ok {
			return fmt.Errorf("sidecar %q is not a registered document", name)
		}
		if len(spec.Kinds) > 0 && !slices.Contains(spec.Kinds, string(schema.Kind)) {
			return fmt.Errorf("sidecar %s: document %s is not allowed in %s schemas (allowed kinds: %s)", name, spec.Name, schema.Kind, strings.Join(spec.Kinds, ", "))
		}
		if _, dup := schema.Documents[name]; dup {
			return fmt.Errorf("sidecar %s: document %s is already defined by the schema files (documents.%s)", name, spec.Name, spec.Name)
		}
		raw := sidecars[name]
		if len(spec.Schema) > 0 {
			if err := validateDocument(raw, spec.Schema, "sidecar "+name); err != nil {
				return err
			}
		}
		canonical, err := ir.CanonicalJSON(raw)
		if err != nil {
			return fmt.Errorf("sidecar %s: %w", name, err)
		}
		if schema.Documents == nil {
			schema.Documents = make(map[string]json.RawMessage)
		}
		schema.Documents[name] = canonical
	}
	return nil
}

func applyCompositeDefaults(schema *ir.Schema, defaults map[string]json.RawMessage, externalEnums map[string]*ir.EnumDef) error {
	if len(defaults) == 0 {
		return nil
	}
	if schema.CompositeDefaults == nil {
		schema.CompositeDefaults = make(map[string]*ir.CompositeDefaultDef)
	}
	var errs []error
	for _, typeName := range slices.Sorted(maps.Keys(defaults)) {
		owner := typeName + compositeDefaultSuffix
		if _, exists := schema.Types[typeName]; !exists {
			errs = append(errs, fmt.Errorf("%s: platform default target type %q is not declared in this schema", owner, typeName))
			continue
		}
		raw := defaults[typeName]
		var value any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			errs = append(errs, fmt.Errorf("%s: decode platform default value: %w", owner, err))
			continue
		}
		if err := ensureJSONEOF(decoder); err != nil {
			errs = append(errs, fmt.Errorf("%s: decode platform default value: %w", owner, err))
			continue
		}
		if err := validateCompositeValue(schema, externalEnums, ir.TypeRef{Name: typeName}, value, typeName); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", owner, err))
			continue
		}
		canonical, err := json.Marshal(value)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: canonicalize platform default: %w", owner, err))
			continue
		}
		schema.CompositeDefaults[typeName] = &ir.CompositeDefaultDef{
			Type:          typeName,
			CanonicalJSON: string(canonical),
			Owner:         owner,
		}
	}
	return errors.Join(errs...)
}

// documentCapabilityUses lists the properties of a data-form document that
// core decorators and type wrappers write, each at its file, for the
// registry's capability profile (verify.Input.CapabilityUses). A use
// names its property's path in place of a line.
// It lists nothing when the registry has no profile.
func documentCapabilityUses(doc *schemafile.Document, source string, reg *registry.Registry) []verify.CapabilityUse {
	if _, profiled := reg.CapabilityProfile(); !profiled {
		return nil
	}
	var uses []verify.CapabilityUse
	for _, use := range schemafile.CapabilityUses(doc, reg) {
		uses = append(uses, verify.CapabilityUse{
			Decorators:   use.Decorators,
			TypeWrappers: use.TypeWrappers,
			File:         source,
			Node:         use.Path,
		})
	}
	return uses
}
