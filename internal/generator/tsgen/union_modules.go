package tsgen

import (
	"fmt"
	"path/filepath"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

// writeUnionModules writes validators/types/<union>.ts for each union when
// the module has union modules (typescript.union_validator_modules = "on"):
// a module that exports the union's functions from validators/unions.ts.
func writeUnionModules(generator *codegen.FileGenerator, output *ModuleOutput, validatorsDir string) error {
	if !output.UnionModules {
		return nil
	}
	tasks := make([]func() error, 0, len(output.Unions))
	for i := range output.Unions {
		union := &output.Unions[i]
		tasks = append(tasks, func() error {
			outPath := filepath.Join(validatorsDir, "types", typeFileName(union.Name)+".ts")
			if err := generateFile(generator, "validator_union_module.tmpl", outPath, union); err != nil {
				return fmt.Errorf("failed to generate %s: %w", outPath, err)
			}
			return nil
		})
	}
	return codegen.RunParallel(tasks)
}

// checkUnionModuleNames refuses a module where a union's module would take
// the file of a type's validator, of another union's module or of the
// directory's index: each is named by its name in lower case.
func checkUnionModuleNames(output *ModuleOutput) error {
	taken := map[string]string{"index": "the directory's index"}
	for _, typeInfo := range output.Types {
		taken[typeFileName(typeInfo.Name)] = "type " + typeInfo.Name
	}
	for _, union := range output.Unions {
		file := typeFileName(union.Name)
		if previous, ok := taken[file]; ok {
			return fmt.Errorf("tsgen: validators/types/%s.ts of union %s collides with the module of %s; rename one of them", file, union.Name, previous)
		}
		taken[file] = "union " + union.Name
	}
	return nil
}
