package buildcache

import (
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/parable-work/superschematic/internal/buildplan"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// A build that means its key to name what it read compares the files the key
// covers with what they were before it read any. The hasher says which they
// are, from the configs discovery read and the depfiles in dist: after a
// service's build, the ones that build wrote.

// Reaches lists the discovered services whose files the key of service may
// cover, itself among them, sorted: every one it reaches through configs and
// schema references, and, for a stack whose workflow builds the whole
// services root, through the other stacks'.
func (ih *InputHasher) Reaches(service buildplan.Service) []string {
	pending := []string{service.Name}
	if service.Config != nil && service.Config.Kind == ir.SchemaKindStack {
		if _, ok := service.Config.Outputs["ci"]; ok {
			for _, name := range slices.Sorted(maps.Keys(ih.services)) {
				other := ih.services[name]
				if other.Config != nil && other.Config.Kind == ir.SchemaKindStack {
					pending = append(pending, name)
				}
			}
		}
	}
	seen := map[string]bool{}
	var reached []string
	for len(pending) > 0 {
		name := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		current, ok := ih.services[name]
		if seen[name] || !ok {
			continue
		}
		seen[name] = true
		reached = append(reached, name)
		if current.Config != nil {
			pending = append(pending, configNames(current)...)
		}
		pending = append(pending, parseSchemaReferences(ih.depfiles(name, false)["schema-references"]).References...)
	}
	slices.Sort(reached)
	return reached
}

// SharedInputs returns the digests of the files every service's key covers,
// by their paths: the [cache] inputs of names, which are relative to the
// repository root, and the schemas root's package.json and bun.lock. A file
// that is not there has the digest "missing".
func SharedInputs(schemasRoot string, names naming.Naming) map[string]string {
	shared := map[string]string{}
	for _, name := range []string{"package.json", "bun.lock"} {
		path := filepath.Join(schemasRoot, name)
		shared[path] = fileHashOrMissing(path)
	}
	for _, rel := range names.OrDefault().Cache.Inputs {
		path := filepath.Join(filepath.Dir(schemasRoot), filepath.FromSlash(rel))
		shared[path] = fileHashOrMissing(path)
	}
	return shared
}

// SharedInputs returns the digests the hasher's keys cover of those files.
func (ih *InputHasher) SharedInputs() map[string]string {
	return ih.shared
}

// OutsideFiles calls visit with each file the key of the named service
// covers outside the service directories: the sources its documents import
// and the packages of the runtime providers its config lists.
func (ih *InputHasher) OutsideFiles(name string, visit func(path string, info os.FileInfo)) {
	for _, rel := range parseAuthoringImports(ih.depfiles(name, false)["authoring-imports"]) {
		path := filepath.Join(ih.repoRoot, filepath.FromSlash(rel))
		if info, err := os.Stat(path); err == nil {
			visit(path, info)
		}
	}
	for _, tree := range providerTrees(ih.services[name]) {
		if tree.dir == "" {
			continue
		}
		_ = walkTree(tree.dir, tree.skip, func(path, _ string, d os.DirEntry) error {
			if info, err := d.Info(); err == nil {
				visit(path, info)
			}
			return nil
		})
	}
}
