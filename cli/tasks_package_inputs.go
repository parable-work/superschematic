package cli

import (
	"errors"
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/tasks"
)

// Apply the same experiment on both sides of --base. A consumer family can
// be new at the head, so only the head must match each requested kind.
func previewPackageInputs(head, base *tasks.File, kinds []string) error {
	if len(kinds) == 0 {
		return errors.New("specify a consumer family resolver kind")
	}
	for _, kind := range kinds {
		if !selectPackageInputs(head, kind) {
			return fmt.Errorf("no eligible schema inputs for consumer families of kind %q", kind)
		}
		if base != nil {
			selectPackageInputs(base, kind)
		}
	}
	return nil
}

func selectPackageInputs(file *tasks.File, kind string) bool {
	matched := false
	selectUses := func(uses []tasks.Use) {
		for i, use := range uses {
			if use.By != tasks.EdgeByCovering && use.By != tasks.EdgeByPackage {
				continue
			}
			producer := file.Families[use.Family]
			if producer.Over.Kind != tasks.InputSchema {
				continue
			}
			if slices.ContainsFunc(producer.Outputs, func(out tasks.Output) bool {
				return out.Name == use.Output && out.Kind == tasks.OutputPaths && out.OutputKeyBy() == tasks.OutputKeyByContent
			}) {
				uses[i].By = tasks.EdgeByPackage
				matched = true
			}
		}
	}
	for _, family := range file.Families {
		if family.Over.Kind == kind {
			selectUses(family.Uses)
			for _, unit := range family.UnitOverrides {
				selectUses(unit.Uses)
			}
		}
	}
	return matched
}
