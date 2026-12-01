package tsgen

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

// enumHasText reports whether a member of the enum carries a `title:` or
// an `action:` comment line, so types/enums.ts writes <Enum>Text (D165).
func enumHasText(enum codegen.EnumInfo) bool {
	return codegen.EnumValuesHaveText(enum.Values)
}

// checkEnumTextNames refuses a module where an enum's <Enum>Text constant
// takes the name of a type, an enum or a union, which TypeScript would
// refuse as a duplicate export of the types entry.
func checkEnumTextNames(output *ModuleOutput) error {
	taken := declaredNames(output)
	for _, enum := range output.Enums {
		if !enumHasText(enum) {
			continue
		}
		if previous, ok := taken[enum.Name+"Text"]; ok {
			return fmt.Errorf("tsgen: %sText, the text of enum %s, collides with %s; rename one of them", enum.Name, enum.Name, previous)
		}
	}
	return nil
}
