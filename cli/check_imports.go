package cli

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/parable-work/superschematic/internal/buildplan"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/imports"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/loader/tsreader"
	"github.com/parable-work/superschematic/internal/loader/verify"
	"github.com/parable-work/superschematic/registry"
)

// checkImports are the [imports.<alias>] a checker resolved: the ones its
// services read, as build-all resolves them, from the same sources, held to
// the same lock and materialized to the same files. An import that does not
// resolve ends a build; a check reports it once and goes on with the other
// imports and with the services that do not read it.
type checkImports struct {
	// names is the naming that declares them.
	names naming.Naming
	// aliases are the imports the services read, sorted, and services the
	// services of those that resolved.
	aliases  []string
	services *importedCatalog
	// failed holds the error of each import that did not resolve.
	failed map[string]error

	// naming stamps the files that say what the imports are (stampNaming),
	// and sources the files in this file system that path imports read, all
	// as they were before the imports resolved: an edit since is the next
	// run's.
	naming, sources map[string]fileStamp
	schemasRoot     string
	paths           []naming.ImportConfig
	// taskSchemas are the task section schemas of the trees the path
	// imports name, which their naming files point to.
	taskSchemas []string
}

// importBlocker names an import in a report's blockedBy, as the table of the
// naming file that declares it.
func importBlocker(alias string) string { return "imports." + alias }

// resolveImports resolves the imports of names the services read, unless
// the last run did and none of the files it read changed since. An import
// that did not resolve is tried again: what keeps a remote one away leaves
// no file changed. named are the stamps of the files names was read from,
// taken before it was.
func (c *checker) resolveImports(names naming.Naming, named map[string]fileStamp) {
	aliases := detectReferencedImportAliases(names, serviceDirectories(c.servicesRoot))
	if len(aliases) == 0 {
		c.imports = nil
		return
	}
	next := &checkImports{names: names, aliases: aliases, failed: map[string]error{}, naming: named, sources: map[string]fileStamp{}, schemasRoot: c.schemasRoot}
	for _, alias := range aliases {
		cfg := names.Imports[alias]
		if cfg.Kind() != "path" {
			continue
		}
		next.paths = append(next.paths, cfg)
	}
	next.stampSources(next.sources)
	next.findTaskSchemas()
	if c.imports.current(next) {
		return
	}
	c.imports = next
	resolved, _, err := imports.ResolveAll(c.context(), imports.ResolveOptions{
		SchemasRoot: c.schemasRoot,
		Naming:      names,
		OnlyAliases: aliases,
		Materialize: true,
		Unresolved:  func(alias string, err error) { next.failed[alias] = err },
	})
	if err != nil {
		// What the imports share, such as the lock, does not read.
		for _, alias := range aliases {
			next.failed[alias] = err
		}
	}
	next.services = newImportedCatalog(resolved)
}

// readsNewImport reports whether one of the named services reads an import
// the last resolution left out, since none did.
func (c *checker) readsNewImport(services []string) bool {
	var dirs []string
	for _, service := range c.services {
		if slices.Contains(services, service.Name) {
			dirs = append(dirs, service.Dir)
		}
	}
	for _, alias := range detectReferencedImportAliases(c.names, dirs) {
		if c.imports == nil || !slices.Contains(c.imports.aliases, alias) {
			return true
		}
	}
	return false
}

// context is the context a check resolves imports under.
func (c *checker) context() context.Context {
	if c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}

// current reports whether i resolved what next is to resolve from the same
// files, and what it materialized is there.
func (i *checkImports) current(next *checkImports) bool {
	if i == nil || len(i.failed) > 0 || !slices.Equal(i.aliases, next.aliases) || !maps.Equal(i.naming, next.naming) || !maps.Equal(i.sources, next.sources) {
		return false
	}
	_, err := os.Stat(imports.ImportsTSConfigPath(i.schemasRoot))
	return err == nil
}

// stampSources stamps what the path imports read: a bundle's file, or the
// files of a schema tree.
func (i *checkImports) stampSources(files map[string]fileStamp) {
	if i == nil {
		return
	}
	for _, cfg := range i.paths {
		bundle, servicesRoot, err := imports.PathSource(cfg, i.schemasRoot)
		switch {
		case err != nil:
			// The file or directory that was missing is an edit.
		case bundle != "":
			stampFile(files, bundle)
		default:
			root := filepath.Dir(servicesRoot)
			stampFile(files, filepath.Join(root, naming.FileName))
			stampFile(files, filepath.Join(root, "tsconfig.base.json"))
			stampServices(files, servicesRoot, true)
		}
	}
	for _, path := range i.taskSchemas {
		stampFile(files, path)
	}
}

// findTaskSchemas finds the task section schemas the path imports' trees
// export, and stamps them.
func (i *checkImports) findTaskSchemas() {
	for _, cfg := range i.paths {
		_, servicesRoot, err := imports.PathSource(cfg, i.schemasRoot)
		if err != nil || servicesRoot == "" {
			continue
		}
		root := filepath.Dir(servicesRoot)
		names, err := naming.Load(root)
		if err != nil {
			continue // the resolution says so
		}
		for _, key := range slices.Sorted(maps.Keys(names.Tasks.Sections)) {
			section := names.Tasks.Sections[key]
			for _, file := range []string{section.File, section.Task} {
				if file != "" {
					i.taskSchemas = append(i.taskSchemas, filepath.Join(root, filepath.FromSlash(file)))
				}
			}
		}
	}
	for _, path := range i.taskSchemas {
		stampFile(i.sources, path)
	}
}

// followImports has seen, the snapshot a run began from, hold the files of
// the imports the run resolved as they were when it did, in place of those
// of before, which the runs up to it followed: only an edit since is one.
func (c *checker) followImports(seen map[string]fileStamp, before *checkImports) {
	if c.imports == before {
		return
	}
	if before != nil {
		for path := range before.sources {
			delete(seen, path)
		}
	}
	if c.imports != nil {
		maps.Copy(seen, c.imports.sources)
	}
}

// catalog resolves the services of the imports that resolved.
func (i *checkImports) catalog() *importedCatalog {
	if i == nil {
		return nil
	}
	return i.services
}

// findings reports each import that did not resolve, in the naming file that
// declares it: those the services of scope read, or, without a scope, all.
func (i *checkImports) findings(namingFile string, scope ...buildplan.Service) []checkDiagnostic {
	if i == nil || len(i.failed) == 0 {
		return nil
	}
	aliases := slices.Sorted(maps.Keys(i.failed))
	if len(scope) > 0 {
		dirs := make([]string, len(scope))
		for n, service := range scope {
			dirs[n] = service.Dir
		}
		aliases = i.unresolved(detectReferencedImportAliases(i.names, dirs))
	}
	var out []checkDiagnostic
	for _, alias := range aliases {
		d := checkDiagnostic{File: namingFile, Severity: string(verify.SeverityError), Message: i.failed[alias].Error()}
		if !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

// unresolved returns those of aliases that did not resolve.
func (i *checkImports) unresolved(aliases []string) []string {
	if i == nil || len(i.failed) == 0 {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(aliases), func(alias string) bool { return i.failed[alias] == nil })
}

// namingFile is the file the naming is read from.
func (c *checker) namingFile() string {
	if c.namingPath != "" {
		if abs, err := filepath.Abs(c.namingPath); err == nil {
			return abs
		}
	}
	return filepath.Join(c.schemasRoot, naming.FileName)
}

// readConfig reads a service's config for discovery. One that does not read
// because of an import that did not resolve, whose handles it names, stands
// by its name and kind, and its check is blocked by the import.
func (c *checker) readConfig(dir string, reg *registry.Registry) (*schemaconfig.SchemaConfig, error) {
	cfg, err := buildplan.ReadConfig(dir, reg)
	if err == nil || c.imports == nil || len(c.imports.failed) == 0 {
		return cfg, err
	}
	blockers := c.imports.unresolved(detectReferencedImportAliases(c.names, []string{dir}))
	if len(blockers) == 0 {
		return nil, err
	}
	identity, identityErr := tsreader.ReadServiceIdentity(dir, reg)
	if identityErr != nil {
		return nil, err
	}
	if len(identity.Outputs) == 0 {
		// Discovery refuses a dependency on a service with no outputs.
		identity.Outputs = map[string]any{"types": map[string]any{}}
	}
	c.unread[filepath.Clean(dir)] = blockers
	return identity, nil
}

// blockingImports lists the blockers of the imports that did not resolve and
// that the service's config reads, which a build needs before it loads the
// service.
func (c *checker) blockingImports(service buildplan.Service) []string {
	aliases := c.unread[filepath.Clean(service.Dir)]
	if len(aliases) == 0 {
		for _, imported := range service.ImportedServices() {
			aliases = append(aliases, imported.Alias)
		}
		aliases = c.imports.unresolved(aliases)
	}
	blockers := make([]string, len(aliases))
	for n, alias := range aliases {
		blockers[n] = importBlocker(alias)
	}
	return blockers
}

// checkImportedClients returns why a build refuses to generate the client of
// a service that the named one depends on or calls in an import, or that one
// of those depends on there (importedCatalog.clientRequests).
func (l *checkLoad) checkImportedClients(service string) error {
	if l.refused == nil {
		l.refused = l.checker.refusedClients(l.built)
	}
	refusal, ok := l.refused[service]
	if !ok && !slices.ContainsFunc(l.built, func(built buildplan.Service) bool { return built.Name == service }) {
		// Loaded for a service that names it, such as a stack, whose build
		// takes it with others that only the stack's schema tells.
		for _, other := range l.checker.services {
			if other.Name == service {
				refusal = l.checker.refusedClients([]buildplan.Service{other})[service]
			}
		}
	}
	switch {
	case refusal == nil:
		return nil
	case l.checker.imports != nil && l.checker.imports.failed[refusal.alias] != nil:
		return &dependencyFailedError{name: importBlocker(refusal.alias)}
	}
	return refusal
}

// refusedClients returns the services of built, which one build takes, whose
// imported clients it refuses to generate, and the first reason of each. A
// service an import blocks asks for none.
func (c *checker) refusedClients(built []buildplan.Service) map[string]*importRefusal {
	refused, skip := map[string]*importRefusal{}, map[string]bool{}
	for _, service := range built {
		if len(c.blockingImports(service)) > 0 {
			skip[service.Name] = true
		}
	}
	for {
		_, refusal := c.imports.catalog().clientRequests(built, skip)
		if refusal == nil {
			return refused
		}
		refused[refusal.service], skip[refusal.service] = refusal, true
	}
}
