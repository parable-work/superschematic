package rustgen

import (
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
	// Projections are emitted only as ORM row types, so the dependency
	// crate's types.rs has none to alias.
	deps, err := codegen.ClassifyImports("rustgen", schema, opts.Dependencies, func(td *ir.TypeDef) bool { return td.Role == ir.RoleProjection })
	if err != nil {
		return nil, err
	}
	usedAliases := map[string]struct{}{}
	aliasByDep := map[string]string{}
	crateByDep := map[string]string{}
	for _, dep := range deps {
		crateName := opts.DependencyCrates[dep.Name]
		if crateName == "" {
			crateName = opts.Naming.RustTypesCrate(dep.Name)
		}
		alias, assigned := aliasByDep[dep.Name]
		if !assigned {
			alias = codegen.UniqueImportAlias(codegen.SanitizeImportAlias(dep.Name, rustutil.IsRustKeyword), usedAliases)
			aliasByDep[dep.Name] = alias
		}
		validators := rustutil.CrateNameToModulePath(crateName) + "::validators"
		for _, symbol := range dep.Symbols {
			switch {
			case symbol.Enum != nil:
				result.enumNames[symbol.Name] = true
				result.enums = append(result.enums, importedEnumInfo(symbol.Enum))
			case symbol.Union != nil:
				// The dependency crate validates a union whose members it
				// emits as structs with validators.
				validated := len(symbol.Union.Types) > 0
				for _, member := range symbol.Union.Types {
					typeDef := dep.Schema.Types[member]
					if typeDef == nil || typeDef.IsTrait || (!slices.Contains(localObjectRoles, typeDef.Role) && typeDef.Role != ir.RoleAPIInput) {
						validated = false
					}
				}
				if validated {
					result.unionValidators[symbol.Name] = validators
				}
			case symbol.Type != nil:
				// The dependency crate generates validators for the roles
				// it emits as structs, and for its inputs.
				if slices.Contains(localObjectRoles, symbol.Type.Role) || symbol.Type.Role == ir.RoleAPIInput {
					result.objectValidators[symbol.Name] = validators
				}
			}
			result.types = append(result.types, ImportedTypeInfo{
				Name:        symbol.Name,
				Doc:         symbol.Doc(),
				ImportAlias: alias,
			})
		}
		if _, ok := crateByDep[dep.Name]; ok || len(dep.Symbols) == 0 {
			continue
		}
		crateByDep[dep.Name] = crateName
		result.imports = append(result.imports, TypeImport{
			Alias:          alias,
			CrateName:      crateName,
			CrateModule:    rustutil.CrateNameToModulePath(crateName),
			DependencyName: dep.Name,
		})
		result.cargoDependencies = append(result.cargoDependencies, CargoDependency{
			Name:         crateName,
			RelativePath: filepath.ToSlash(filepath.Join("..", dep.Name)),
		})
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
