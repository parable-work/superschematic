package registry

import (
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// coreKinds returns the core kinds, each with the authoring rules
// verify/kind.go and the tsreader walker apply to it and its generator
// pipeline. The generators the pipelines name are registered by
// generator.RegisterCore. r is the registry the kinds are registered
// in, which the Tasks kind's verification reads.
//
// ForbiddenPackages is keyed on the declaring authoring package (pkgAPI,
// pkgDB). verify folds the import specifier a schema file writes onto its
// declaring package through Naming.DeclaringPackage before the lookup, so a
// distribution that re-exports the core packages under other names needs
// only the [package_aliases] table, not a second key here.
//
// NamingKeys bounds what a build of each kind reads of the naming file
// (D203). cli's TestACoreKindsBuildReadsOnlyTheNamingKeysItDeclares holds
// each to a build of a service of the kind under each key it leaves out
// changed.
func coreKinds(r *Registry) []KindSpec {
	return []KindSpec{
		{
			Name:       string(ir.SchemaKindDB),
			StructRole: ir.RoleDBTable,
			ForbiddenPackages: map[string]bool{
				pkgAPI: true,
			},
			AllowedReferences: map[string]bool{
				string(ir.SchemaKindGeneral): true,
			},
			Pipeline: []string{"sql", "orm", "types"},
			// Its DDL, ORM and types read nearly every key, and the General
			// services it references are loaded as their own builds load
			// them; none of it is an API's own code.
			NamingKeys: namingKeysBut(slices.Concat(buildAllNamingKeys, apiNamingKeys)...),
		},
		{
			Name:                 string(ir.SchemaKindAPI),
			StructRole:           ir.RoleEmbeddedStruct,
			SourceProjectionRole: ir.RoleAPIView,
			AllowsOperationSets:  true,
			ForbiddenPackages: map[string]bool{
				pkgDB: true,
			},
			// An API may reference another API's types: one that returns
			// what it reads from an API it calls says so in its own
			// schema (D66).
			AllowedReferences: map[string]bool{
				string(ir.SchemaKindAPI):     true,
				string(ir.SchemaKindDB):      true,
				string(ir.SchemaKindGeneral): true,
			},
			Pipeline: []string{"types", "api", "sdks"},
			// Its types, servers and SDKs read every key a build reads.
			NamingKeys: namingKeysBut(buildAllNamingKeys...),
		},
		{
			Name:                 string(ir.SchemaKindGeneral),
			StructRole:           ir.RoleEmbeddedStruct,
			SourceProjectionRole: ir.RoleEmbeddedStruct,
			ForbiddenPackages: map[string]bool{
				pkgAPI: true,
				pkgDB:  true,
			},
			DeniedReferences: map[string]bool{
				string(ir.SchemaKindAPI): true,
				string(ir.SchemaKindDB):  true,
			},
			Pipeline: []string{"types", "envConfig"},
			// Its types and env-var loaders read nearly every key, and they
			// are no API's own code.
			NamingKeys: namingKeysBut(slices.Concat(buildAllNamingKeys, apiNamingKeys)...),
		},
		stackKind(),
		siteKind(),
		bucketKind(),
		memoryStoreKind(),
		tasksKind(r),
	}
}
