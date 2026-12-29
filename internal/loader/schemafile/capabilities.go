package schemafile

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The data forms have no decorators and no type wrappers: a schema file
// writes what each one sets as a property of the node it sits on. A
// registry's capability profile (registry.CapabilityProfile) names
// decorators and wrappers, so this file says which properties each one
// writes. Two things read it: the JSON Schema `superschematic json-schema`
// prints, which drops the properties only prohibited constructs write, and
// the loader, which reports each such property a document holds
// (CapabilityUses, verify.Input.CapabilityUses).
//
// A property more than one construct writes stands when the profile allows
// one of them. A property something outside a profile writes too (a base
// class, a plain declaration) has no entry here and always stands.

// propertyKey names one property of a $defs entry of the schema-file JSON
// Schema, which is the Go type of that name: {"TypeDef", "rawSql", ""}.
// With a value it names one value of a string property:
// {"ServiceCallers", "mode", "allow"}.
type propertyKey struct {
	def, property, value string
}

// The $defs entries a decorator's target writes to.
const (
	defDocument     = "Document"
	defType         = "TypeDef"
	defField        = "FieldDef"
	defOperationSet = "OperationSet"
	defArgument     = "ArgumentDef"
)

func typeProps(names ...string) []propertyKey     { return propsOf(defType, names) }
func fieldProps(names ...string) []propertyKey    { return propsOf(defField, names) }
func setProps(names ...string) []propertyKey      { return propsOf(defOperationSet, names) }
func documentProps(names ...string) []propertyKey { return propsOf(defDocument, names) }
func argumentProps(names ...string) []propertyKey { return propsOf(defArgument, names) }

func propsOf(def string, names []string) []propertyKey {
	keys := make([]propertyKey, len(names))
	for i, name := range names {
		keys[i] = propertyKey{def: def, property: name}
	}
	return keys
}

func join(lists ...[]propertyKey) []propertyKey {
	return slices.Concat(lists...)
}

// The middleware and the service callers of an operation or an operation
// set are each one object several decorators write a member of.
var (
	middlewareProps     = join(fieldProps("middleware"), setProps("middleware"))
	serviceCallersProps = join(fieldProps("serviceCallers"), setProps("serviceCallers"))
)

// decoratorProperties are the properties of the core decorators whose
// property is not the decorator's own name on its target's node: a name
// listed here is listed with every property it writes, on every target. A
// core decorator that is not listed writes the property of its name on the
// node of its target (defaultProperty), as @optimistic writes a type's
// optimistic.
var decoratorProperties = map[string][]propertyKey{
	// Classes that are no types: each is an entry of a list of the
	// document.
	"app":                  documentProps("apps"),
	"classificationPolicy": documentProps("classificationPolicies"),
	"deriver":              documentProps("derivers"),
	"job":                  documentProps("jobs"),
	"worker":               documentProps("workers"),
	"behaviorWorker":       join(documentProps("workers"), []propertyKey{{def: "Worker", property: "behaviorWorker"}}),
	"channel": join(documentProps("memoryStoreDeclarations"), []propertyKey{
		{def: "MemoryStoreDeclaration", property: "kind", value: string(ir.MemoryStoreChannel)},
	}),
	// @key is a field's key in a DB schema and a class's key in a
	// MemoryStore schema: one name, which a profile allows or not.
	"key": join(fieldProps("key"), documentProps("memoryStoreDeclarations"), []propertyKey{
		{def: "MemoryStoreDeclaration", property: "kind", value: string(ir.MemoryStoreCounter)},
		{def: "MemoryStoreDeclaration", property: "kind", value: string(ir.MemoryStoreClaim)},
		{def: "MemoryStoreDeclaration", property: "kind", value: string(ir.MemoryStoreSet)},
	}),

	// Types.
	"calendarSource": typeProps("calendarSources"),
	"check":          typeProps("checks"),
	"event":          typeProps("events"),
	"fenced":         typeProps("fences"),
	"index":          typeProps("indexes"),
	"join":           {{def: "ProjectionDef", property: "joins"}},
	"providers":      typeProps("providerSlots"),
	"references":     typeProps("rowReferences"),
	"stateMachine":   typeProps("stateMachines"),
	"table":          typeProps("sqlName"),
	"trait":          typeProps("isTrait", "traitConfig"),
	"versioned":      typeProps("versioned", "versionedConfig"),

	// Fields. @docs titles a field and documents an operation.
	"column":    fieldProps("sqlName", "projectedFrom", "projectedFunction"),
	"decrypted": fieldProps("decrypted", "revealPermission"),
	"docs":      fieldProps("title", "docs"),

	// Operations and operation sets.
	"allowService": join(serviceCallersProps, []propertyKey{
		{def: "ServiceCallers", property: "mode", value: string(ir.ServiceCallersAllow)},
	}),
	"requireService": join(serviceCallersProps, []propertyKey{
		{def: "ServiceCallers", property: "mode", value: string(ir.ServiceCallersRequire)},
	}),
	"bodyLimit":         join(middlewareProps, []propertyKey{{def: "MiddlewareConfig", property: "bodyLimit"}}),
	"rateLimit":         join(middlewareProps, []propertyKey{{def: "MiddlewareConfig", property: "rateLimit"}, {def: "MiddlewareConfig", property: "rateLimitKey"}}),
	"timeout":           join(middlewareProps, []propertyKey{{def: "MiddlewareConfig", property: "timeout"}}),
	"hmacVerified":      fieldProps("hmacVerifiedProvider"),
	"paginated":         fieldProps("page"),
	"publicRoute":       join(fieldProps("public", "publicAllowTenantGlobalDb"), setProps("public", "publicAllowTenantGlobalDb")),
	"requirePermission": join(fieldProps("permissions"), setProps("permissions")),
	"rest":              fieldProps("restMethod", "restPath"),
}

// decoratorsWithoutProperty are the core decorators the data forms give no
// property of their own, each with why. A profile that prohibits one holds
// in the TypeScript form, and in the data forms through what the reason
// names.
var decoratorsWithoutProperty = map[string]string{
	"behavior": "a type's behaviors list holds its uses, which the profile's behaviors narrow",
	"auth":     "an operation set that extends Authenticated writes the same auth property, and a base class is outside a profile",
}

// valueRuleProps are the keys Validate<T, C> writes on a field and on an
// argument (ir.ValueRules).
var valueRuleProps = []string{
	"validateMin", "validateMax", "validateMinLength", "validateMaxLength", "validateListMin", "validateListMax",
	"validatePattern", "validatePrecision", "validateScale", "validateDimensions", "validateIn",
}

// typeWrapperProperties are the properties each core type wrapper writes.
// Every wrapper the registry knows is listed, with no property when the
// data forms have none of its own (typeWrappersWithoutProperty).
var typeWrapperProperties = map[string][]propertyKey{
	"Default":         join(fieldProps("default"), argumentProps("default")),
	"PlatformDefault": fieldProps("platformDefault"),
	"Validate":        join(fieldProps(valueRuleProps...), fieldProps("validateUploadMaxBytes"), argumentProps(valueRuleProps...)),
	"Secret":          fieldProps("secret"),
	"Runtime":         fieldProps("runtime"),
	"RequiredNull":    fieldProps("requiredNull"),
	"Variant":         {{def: "UnionDef", property: "by"}, {def: "UnionDef", property: "arms"}},
	"Relation":        fieldProps(relationProp),
	"ForeignKey":      join(fieldProps(relationProp), []propertyKey{{def: "RelationDef", property: "value"}}),
	"HasMany":         fieldProps("hasMany"),
	"ManyToMany":      fieldProps("manyToMany"),
	"AutoGenerate":    fieldProps("autoGenerated", "uuidVersion"),
	"JsonField":       fieldProps("jsonField"),
	"Encrypted":       fieldProps("encryptedAtRest", "secret"),
	"QueryParam":      join(fieldProps("paramType"), argumentProps("isQuery")),
	"EncryptedField":  join(fieldProps("encrypted"), argumentProps("encrypted")),
	"RefersTo":        join(fieldProps("references"), argumentProps("references")),
	"SearchQuery":     argumentProps("search", "isQuery"),
	"SortBy":          argumentProps("sort", "isQuery"),
	"FilterBy":        fieldProps("filter"),
	"FileUpload":      fieldProps("fileUpload"),
	"RichText":        fieldProps("richText"),
	"FileDownload":    fieldProps("fileDownload"),
}

// relationProp is the one property that two wrappers write: Relation<T> on a
// field of the related type, and ForeignKey<T, Target, C> on a plain ID.
const relationProp = "relation"

// relationWriter is the wrapper of the two that writes the relation of field,
// a FieldDef.
func relationWriter(field reflect.Value) string {
	if fd, ok := field.Interface().(ir.FieldDef); ok && fd.IsForeignKey() {
		return "ForeignKey"
	}
	return "Relation"
}

// typeWrappersWithoutProperty are the core type wrappers the data forms
// give no property of their own, each with why.
var typeWrappersWithoutProperty = map[string]string{
	"Nullable": "a field that is not required has no required property, as an optional field has none",
}

// propertyWriters are the core constructs that write one property.
type propertyWriters struct {
	decorators []string
	wrappers   []string
}

// capabilityIndex maps each property a core decorator or type wrapper
// writes to its writers, for one registry.
type capabilityIndex struct {
	writers map[propertyKey]*propertyWriters
	// unmapped are the core decorators with no property: neither listed
	// nor named after a property of their target's node.
	unmapped []string
}

// nodeTypes are the Go types of the nodes a decorator sits on, by the
// $defs entry of each.
var nodeTypes = map[string]reflect.Type{
	defType:         reflect.TypeFor[ir.TypeDef](),
	defField:        reflect.TypeFor[ir.FieldDef](),
	defOperationSet: reflect.TypeFor[ir.OperationSet](),
}

// defOfTarget is the $defs entry of the node a decorator on target sits
// on. An operation is a FieldDef.
func defOfTarget(target registry.DecoratorTarget) string {
	switch target {
	case registry.TargetType:
		return defType
	case registry.TargetField, registry.TargetOperation:
		return defField
	case registry.TargetOperationSet:
		return defOperationSet
	}
	return ""
}

// defaultProperty is the property a core decorator that decoratorProperties
// does not list writes: the one of its name on its target's node, false
// when the node has none.
func defaultProperty(spec registry.DecoratorSpec) (propertyKey, bool) {
	def := defOfTarget(spec.Target)
	t, ok := nodeTypes[def]
	if !ok {
		return propertyKey{}, false
	}
	for _, field := range dataFields(t) {
		if field.name == spec.Name {
			return propertyKey{def: def, property: spec.Name}, true
		}
	}
	return propertyKey{}, false
}

// newCapabilityIndex builds the index of reg's core decorators and type
// wrappers.
func newCapabilityIndex(reg *registry.Registry) *capabilityIndex {
	idx := &capabilityIndex{writers: map[propertyKey]*propertyWriters{}}
	at := func(key propertyKey) *propertyWriters {
		w := idx.writers[key]
		if w == nil {
			w = &propertyWriters{}
			idx.writers[key] = w
		}
		return w
	}
	addDecorator := func(key propertyKey, name string) {
		if w := at(key); !slices.Contains(w.decorators, name) {
			w.decorators = append(w.decorators, name)
		}
	}
	mapped := map[string]bool{}
	for _, spec := range reg.Decorators() {
		if spec.Extension != "" {
			continue
		}
		if keys, listed := decoratorProperties[spec.Name]; listed {
			for _, key := range keys {
				addDecorator(key, spec.Name)
			}
			mapped[spec.Name] = true
			continue
		}
		if _, none := decoratorsWithoutProperty[spec.Name]; none {
			mapped[spec.Name] = true
			continue
		}
		if key, ok := defaultProperty(spec); ok {
			addDecorator(key, spec.Name)
			mapped[spec.Name] = true
			continue
		}
		if _, seen := mapped[spec.Name]; !seen {
			mapped[spec.Name] = false
		}
	}
	for name, ok := range mapped {
		if !ok {
			idx.unmapped = append(idx.unmapped, name)
		}
	}
	sort.Strings(idx.unmapped)
	for _, name := range reg.TypeWrapperNames() {
		for _, key := range typeWrapperProperties[name] {
			if w := at(key); !slices.Contains(w.wrappers, name) {
				w.wrappers = append(w.wrappers, name)
			}
		}
	}
	for _, w := range idx.writers {
		sort.Strings(w.decorators)
		sort.Strings(w.wrappers)
	}
	return idx
}

// keys returns the index's properties in a fixed order.
func (idx *capabilityIndex) keys() []propertyKey {
	keys := slices.Collect(maps.Keys(idx.writers))
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.def != b.def {
			return a.def < b.def
		}
		if a.property != b.property {
			return a.property < b.property
		}
		return a.value < b.value
	})
	return keys
}

// prohibited reports whether the profile allows none of the property's
// writers.
func (w *propertyWriters) prohibited(profile registry.CapabilityProfile) bool {
	for _, name := range w.decorators {
		if slices.Contains(profile.Decorators, name) {
			return false
		}
	}
	for _, name := range w.wrappers {
		if slices.Contains(profile.TypeWrappers, name) {
			return false
		}
	}
	return true
}

// PropertyUse is one property of a data-form document that core decorators
// or type wrappers write: where it is and which constructs write it.
type PropertyUse struct {
	// Path locates the property in the document:
	// "types.Order.fields[total].secret".
	Path string
	// Decorators and TypeWrappers are the constructs that write the
	// property, sorted. The property stands when a profile allows one.
	Decorators   []string
	TypeWrappers []string
}

// CapabilityUses lists every property of doc that a core decorator or type
// wrapper writes, in the order of the IR's fields and with a map's keys
// sorted, for the registry's capability profile
// (nil for the core registry). The loader hands them to the verification
// pass, which reports the ones the profile prohibits. doc is a *Document
// or, for the IR of another form, an *ir.Schema, whose lists a Document
// mirrors.
func CapabilityUses(doc any, reg *registry.Registry) []PropertyUse {
	idx := newCapabilityIndex(orCore(reg))
	var uses []PropertyUse
	walkProperties(reflect.ValueOf(doc), "", idx, &uses)
	return uses
}

// dataField is one key of a node as the data forms write it.
type dataField struct {
	name  string
	index []int
}

var rawMessageType = reflect.TypeFor[json.RawMessage]()

// dataFields returns the keys of a struct as the schema-file JSON Schema
// has them: the json name of each exported field, the fields of a struct
// embedded with no key of its own beside them, without the fields the
// loader alone writes (jsonschema:"-").
func dataFields(t reflect.Type) []dataField {
	var out []dataField
	for i := range t.NumField() {
		field := t.Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if field.Anonymous && name == "" && field.Type.Kind() == reflect.Struct {
			for _, inner := range dataFields(field.Type) {
				out = append(out, dataField{name: inner.name, index: append([]int{i}, inner.index...)})
			}
			continue
		}
		schemaTag, _, _ := strings.Cut(field.Tag.Get("jsonschema"), ",")
		if !field.IsExported() || name == "-" || schemaTag == "-" {
			continue
		}
		if name == "" {
			name = field.Name
		}
		out = append(out, dataField{name: name, index: []int{i}})
	}
	return out
}

// defName is the $defs entry of a Go type: its name, and Document for the
// IR's Schema, whose lists a Document mirrors.
func defName(t reflect.Type) string {
	if t == reflect.TypeFor[ir.Schema]() {
		return defDocument
	}
	return t.Name()
}

// walkProperties visits every value under v and records each set property
// the index has writers for.
func walkProperties(v reflect.Value, path string, idx *capabilityIndex, uses *[]PropertyUse) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			walkProperties(v.Elem(), path, idx, uses)
		}
	case reflect.Struct:
		def := defName(v.Type())
		for _, field := range dataFields(v.Type()) {
			value := v.FieldByIndex(field.index)
			if isUnset(value) {
				continue
			}
			at := field.name
			if path != "" {
				at = path + "." + field.name
			}
			record := func(key propertyKey) {
				if w, ok := idx.writers[key]; ok {
					wrappers := slices.Clone(w.wrappers)
					if def == defField && field.name == relationProp {
						wrappers = []string{relationWriter(v)}
					}
					*uses = append(*uses, PropertyUse{Path: at, Decorators: slices.Clone(w.decorators), TypeWrappers: wrappers})
				}
			}
			record(propertyKey{def: def, property: field.name})
			if value.Kind() == reflect.String {
				record(propertyKey{def: def, property: field.name, value: value.String()})
			}
			walkProperties(value, at, idx, uses)
		}
	case reflect.Slice:
		if v.Type() == rawMessageType || v.Type().Elem().Kind() == reflect.Uint8 {
			return
		}
		for i := range v.Len() {
			walkProperties(v.Index(i), fmt.Sprintf("%s[%s]", path, elementLabel(v.Index(i), i)), idx, uses)
		}
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			return
		}
		keys := make([]string, 0, v.Len())
		for _, key := range v.MapKeys() {
			keys = append(keys, key.String())
		}
		sort.Strings(keys)
		for _, key := range keys {
			at := key
			if path != "" {
				at = path + "." + key
			}
			walkProperties(v.MapIndex(reflect.ValueOf(key).Convert(v.Type().Key())), at, idx, uses)
		}
	}
}

// isUnset reports whether a field holds what the data forms leave out: the
// zero value, or a list or map with no entry.
func isUnset(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Slice, reflect.Map:
		return v.Len() == 0
	}
	return v.IsZero()
}

// elementLabel names a list's element in a path: its name when it has one,
// else its index.
func elementLabel(v reflect.Value, i int) string {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return fmt.Sprint(i)
		}
		v = v.Elem()
	}
	if v.Kind() == reflect.Struct {
		if name := v.FieldByName("Name"); name.IsValid() && name.Kind() == reflect.String && name.String() != "" {
			return name.String()
		}
	}
	return fmt.Sprint(i)
}

// restrictToProfile narrows the generated $defs to the registry's
// capability profile: every property the index has writers for, none of
// which the profile allows, is removed from its definition, which is
// closed, so a document that holds it fails validation; a value is removed
// from its property's enum. It runs once the properties are otherwise
// final and before the single-definition forms are copied from them.
func restrictToProfile(defs map[string]any, reg *registry.Registry) error {
	profile, ok := reg.CapabilityProfile()
	if !ok {
		return nil
	}
	idx := newCapabilityIndex(reg)
	for _, key := range idx.keys() {
		if !idx.writers[key].prohibited(profile) {
			continue
		}
		def, ok := defs[key.def].(map[string]any)
		if !ok {
			return fmt.Errorf("capability profile %q: the generated schema has no %s definition", profile.Name, key.def)
		}
		props, _ := def["properties"].(map[string]any)
		prop, ok := props[key.property].(map[string]any)
		if !ok {
			// A property an earlier key of the same name removed.
			if key.value != "" {
				continue
			}
			return fmt.Errorf("capability profile %q: $defs/%s has no %q property", profile.Name, key.def, key.property)
		}
		if key.value == "" {
			delete(props, key.property)
			if required, ok := def["required"].([]any); ok {
				def["required"] = slices.DeleteFunc(required, func(name any) bool { return name == key.property })
			}
			continue
		}
		enum, ok := prop["enum"].([]any)
		if !ok {
			return fmt.Errorf("capability profile %q: $defs/%s property %q has no enum to take %q from", profile.Name, key.def, key.property, key.value)
		}
		kept := slices.DeleteFunc(slices.Clone(enum), func(value any) bool { return value == key.value })
		// An enum takes one value or more. With none left the property
		// keeps its values: every construct that writes the object is
		// prohibited, so the properties that hold it are gone.
		if len(kept) > 0 {
			prop["enum"] = kept
		}
	}
	return nil
}

// allowedKinds are the registry's kinds its capability profile allows.
func allowedKinds(reg *registry.Registry) []string {
	var kinds []string
	for _, kind := range reg.Kinds() {
		if reg.AllowsKind(kind) {
			kinds = append(kinds, kind)
		}
	}
	return kinds
}

// CapabilityWithoutProperty reports whether the data forms give the core
// decorator name, or with decorator false the core type wrapper name, no
// property of its own: a profile that prohibits it holds in the TypeScript
// form alone.
func CapabilityWithoutProperty(name string, decorator bool) bool {
	if decorator {
		_, none := decoratorsWithoutProperty[name]
		return none
	}
	_, none := typeWrappersWithoutProperty[name]
	return none
}

// UnmappedDecorators returns the core decorators of the registry (nil for
// the core one) that have no property in the data forms and no entry that
// says why: a decorator added to the core without one. A test holds the
// list empty.
func UnmappedDecorators(reg *registry.Registry) []string {
	return newCapabilityIndex(orCore(reg)).unmapped
}
