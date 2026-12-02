package rustgen

import (
	"fmt"
	"path/filepath"
	"slices"
	"sort"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	ir "github.com/parable-work/superschematic/ir"
)

// resolvedImports holds the classified import surface of a schema for Rust:
// `pub type` aliases for dependency-owned definitions, the crate imports
// they require, and the Cargo.toml path dependencies needed to resolve
// them. Imported scalars need no aliases; scalar aliases are regenerated
// locally from the IR's scalar definitions.
type resolvedImports struct {
	types             []ImportedTypeInfo
	imports           []TypeImport
	cargoDependencies []CargoDependency

	// enumNames tracks imported enum names so default-literal classification
	// recognises enum-typed fields whose enum lives in a dependency.
	enumNames map[string]bool

	// enums carries the imported enums' values so @default literals on
	// fields typed by a dependency enum (e.g. a union discriminator) can be
	// rendered as Rust variant expressions.
	enums []codegen.EnumInfo

	// objectValidators maps each imported object type its dependency crate
	// generates with validators to that crate's validators module.
	objectValidators map[string]string

	// unionValidators maps each imported union its dependency crate
	// validates (every member a struct of that crate with validators) to
	// that crate's validators module.
	unionValidators map[string]string
}

// resolveImports classifies every named import in the schema against its
// dependency schema. DB dependencies stay named-only; other
// kinds expand to the full catalog. Imported definitions become `pub type`
// aliases re-exported from types.rs; scalars are skipped because their
// aliases are regenerated locally.
func resolveImports(schema *ir.Schema, opts Options) (*resolvedImports, error) {
	result := &resolvedImports{enumNames: map[string]bool{}, objectValidators: map[string]string{}, unionValidators: map[string]string{}}
	if len(schema.Imports) == 0 {
		return result, nil
	}

	usedAliases := map[string]struct{}{}
	aliasByDep := map[string]string{}
	crateByDep := map[string]string{}
	localSymbols := codegen.LocalSchemaSymbols(schema)
	seenSymbols := map[string]struct{}{}

	imports := append([]ir.Import{}, schema.Imports...)
	sort.Slice(imports, func(i, j int) bool {
		return imports[i].Package < imports[j].Package
	})

	for _, imp := range imports {
		depName := codegen.DependencyServiceName(imp.Package)
		depSchema, ok := opts.Dependencies[depName]
		if !ok || depSchema == nil {
			return nil, fmt.Errorf("rustgen: dependency schema %q (package %q) not loaded", depName, imp.Package)
		}

		crateName := opts.DependencyCrates[depName]
		if crateName == "" {
			crateName = opts.Naming.RustTypesCrate(depName)
		}

		alias, assigned := aliasByDep[depName]
		if !assigned {
			alias = codegen.UniqueImportAlias(codegen.SanitizeImportAlias(depName, rustutil.IsRustKeyword), usedAliases)
			aliasByDep[depName] = alias
		}

		symbols := codegen.ImportSymbols(imp, depSchema)
		sort.Strings(symbols)

		usedDep := false
		for _, symbol := range symbols {
			if _, ok := depSchema.Scalars[symbol]; ok {
				continue
			}
			// Locally defined types shadow dependency types of the same
			// name; emitting both would redeclare the symbol in types.rs.
			if _, collides := localSymbols[symbol]; collides {
				continue
			}
			if _, seen := seenSymbols[symbol]; seen {
				continue
			}

			var doc string
			switch {
			case depSchema.Enums[symbol] != nil:
				enumDef := depSchema.Enums[symbol]
				doc = codegen.DocText(enumDef.Description, enumDef.Comment)
				result.enumNames[symbol] = true
				result.enums = append(result.enums, importedEnumInfo(enumDef))
			case depSchema.Unions[symbol] != nil:
				unionDef := depSchema.Unions[symbol]
				doc = codegen.DocText(unionDef.Description, unionDef.Comment)
				// The dependency crate validates a union whose members it
				// emits as structs with validators.
				validated := len(unionDef.Types) > 0
				for _, member := range unionDef.Types {
					typeDef := depSchema.Types[member]
					if typeDef == nil || typeDef.IsTrait || (!slices.Contains(localObjectRoles, typeDef.Role) && typeDef.Role != ir.RoleAPIInput) {
						validated = false
					}
				}
				if validated {
					result.unionValidators[symbol] = rustutil.CrateNameToModulePath(crateName) + "::validators"
				}
			case depSchema.Types[symbol] != nil:
				typeDef := depSchema.Types[symbol]
				// Traits are flattened into tables, and projections are
				// emitted only as ORM row types, so neither is emitted in
				// types.rs of the dependency crate.
				if typeDef.IsTrait || typeDef.Role == ir.RoleTrait || typeDef.Role == ir.RoleProjection {
					continue
				}
				doc = codegen.DocText(typeDef.Description, typeDef.Comment)
				// The dependency crate generates validators for the roles
				// it emits as structs, and for its inputs.
				if slices.Contains(localObjectRoles, typeDef.Role) || typeDef.Role == ir.RoleAPIInput {
					result.objectValidators[symbol] = rustutil.CrateNameToModulePath(crateName) + "::validators"
				}
			default:
				return nil, fmt.Errorf("rustgen: imported symbol %q not found in dependency schema %q", symbol, depName)
			}

			seenSymbols[symbol] = struct{}{}
			result.types = append(result.types, ImportedTypeInfo{
				Name:        symbol,
				Doc:         doc,
				ImportAlias: alias,
			})
			usedDep = true
		}

		if usedDep {
			if _, ok := crateByDep[depName]; !ok {
				crateByDep[depName] = crateName
				result.imports = append(result.imports, TypeImport{
					Alias:          alias,
					CrateName:      crateName,
					CrateModule:    rustutil.CrateNameToModulePath(crateName),
					DependencyName: depName,
				})
				result.cargoDependencies = append(result.cargoDependencies, CargoDependency{
					Name:         crateName,
					RelativePath: filepath.ToSlash(filepath.Join("..", depName)),
				})
			}
		}
	}

	sort.Slice(result.enums, func(i, j int) bool { return result.enums[i].Name < result.enums[j].Name })
	sort.Slice(result.types, func(i, j int) bool { return result.types[i].Name < result.types[j].Name })
	sort.Slice(result.imports, func(i, j int) bool { return result.imports[i].Alias < result.imports[j].Alias })
	sort.Slice(result.cargoDependencies, func(i, j int) bool {
		return result.cargoDependencies[i].Name < result.cargoDependencies[j].Name
	})

	return result, nil
}

// importedEnumInfo converts a dependency-owned ir.EnumDef into the codegen
// enum shape, mirroring codegen.ExtractEnums' value handling (SerializedAs
// wins over the declared name).
func importedEnumInfo(enumDef *ir.EnumDef) codegen.EnumInfo {
	info := codegen.EnumInfo{
		Name:        enumDef.Name,
		Owner:       enumDef.Owner,
		Description: enumDef.Description,
		Comment:     enumDef.Comment,
		Values:      make([]codegen.EnumValueInfo, 0, len(enumDef.Values)),
	}
	for _, val := range enumDef.Values {
		valueInfo := codegen.EnumValueInfo{
			Name:        val.Name,
			Value:       val.Name,
			Description: val.Description,
			Comment:     val.Comment,
		}
		if val.SerializedAs != "" {
			valueInfo.Value = val.SerializedAs
		}
		info.Values = append(info.Values, valueInfo)
	}
	return info
}
