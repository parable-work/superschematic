package registry

import "sort"

// coreTypeWrappers are the type wrappers of the core's authoring packages:
// the generic aliases the TypeScript frontend reads from a field's, an
// argument's or a result's type, and Variant, which declares a union. The
// frontend resolves each by its declaring package and reads it itself, so an
// extension registers none. A behavior written as a field's type
// (Workflow<{ ... }>) is a behavior, not a wrapper, and the classes a
// schema extends or implements (Authenticated, Trait<T>) are neither.
//
// The list is here, not in the frontend, so a CapabilityProfile can name a
// wrapper and Finalize can check the name; a test of the frontend holds it
// to the names the frontend reads.
var coreTypeWrappers = []string{
	// @superschematic/schema
	"Default", "PlatformDefault", "Nullable", "Validate", "Secret", "Runtime", "RequiredNull", "Variant", "RichText",
	// @superschematic/db
	"Relation", "ForeignKey", "HasMany", "ManyToMany", "AutoGenerate", "JsonField", "Encrypted",
	// @superschematic/api
	"QueryParam", "EncryptedField", "RefersTo", "SearchQuery", "SortBy", "FilterBy", "FileUpload", "FileDownload",
}

// TypeWrapperNames returns the names of the type wrappers the registry
// knows, sorted: the names a CapabilityProfile's TypeWrappers may list. It
// is safe to call after Finalize.
func (r *Registry) TypeWrapperNames() []string {
	names := make([]string, 0, len(r.typeWrappers))
	for name := range r.typeWrappers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// IsTypeWrapper reports whether name is a type wrapper the registry knows.
func (r *Registry) IsTypeWrapper(name string) bool {
	return r.typeWrappers[name]
}
