package loader

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

type siblingRead uint8

const (
	requiredDatabase siblingRead = iota
	optionalDatabase
	importedEnums
	referencedTypes
)

// sibling shares a successful read across all consumers within one root
// load, including a diamond of dependencies. A missing optional directory
// must never satisfy a later required read. Check the current path even on
// a cache hit so memoization cannot conceal a cycle.
func (o *loadOptions) sibling(servicePath, parent, name string, use siblingRead) (*ir.Schema, error) {
	reading := append(slices.Clone(o.reading), parent)
	if slices.Contains(reading, name) {
		detail := ""
		if use == referencedTypes {
			detail = " for its references"
		}
		return nil, fmt.Errorf("%s is already being read%s (%s), a cycle", name, detail, strings.Join(append(reading, name), " -> "))
	}
	dir := filepath.Join(servicePath, "..", name)
	if loaded := o.siblings[dir]; loaded != nil {
		return loaded, nil
	}
	if o.siblings == nil {
		o.siblings = make(map[string]*ir.Schema)
	}
	var dep *ir.Schema
	var err error
	if o.loadDependency != nil {
		dep, err = o.loadDependency(name)
	} else {
		if use == optionalDatabase || use == importedEnums {
			info, statErr := os.Stat(dir)
			if statErr != nil && use == importedEnums && !os.IsNotExist(statErr) {
				return nil, statErr
			}
			if statErr != nil || !info.IsDir() {
				return nil, nil
			}
		}
		dep, err = LoadService(dir,
			WithRegistry(o.registryOrCore()), WithNaming(o.naming), WithProfiler(o.profile),
			WithSchemaCatalog(o.schemaCatalog), WithTSProgramCache(o.tsProgramCache), WithModuleRunner(o.runModule),
			WithUncheckedFormulas(),
			func(nested *loadOptions) {
				nested.authDBRead = true
				nested.reading = reading
				nested.siblings = o.siblings
			})
	}
	if err == nil && dep != nil {
		o.siblings[dir] = dep
	}
	return dep, err
}
