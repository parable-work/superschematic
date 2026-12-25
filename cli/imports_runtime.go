package cli

import (
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/parable-work/superschematic/internal/buildplan"
	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/imports"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// importedCatalog resolves imported services across all [imports.<alias>]
// bundles loaded for the current schemas root.
type importedCatalog struct {
	resolved map[string]*imports.ResolvedImport
}

func newImportedCatalog(resolved map[string]*imports.ResolvedImport) *importedCatalog {
	if len(resolved) == 0 {
		return nil
	}
	return &importedCatalog{resolved: resolved}
}

// lookup finds an imported service by qualified ("<alias>:<name>") or
// unambiguous bare name.
func (c *importedCatalog) lookup(key string) (*imports.ResolvedImport, *imports.BundleService, error) {
	if c == nil || len(c.resolved) == 0 {
		return nil, nil, nil
	}
	alias, bare := ir.ParseQualifiedServiceName(key)
	if alias != "" {
		imp, svc, ok := imports.LookupService(c.resolved, alias, bare)
		if !ok {
			return nil, nil, fmt.Errorf("imported service %s:%s not found", alias, bare)
		}
		return imp, svc, nil
	}
	var (
		foundImp *imports.ResolvedImport
		foundSvc *imports.BundleService
		matches  []string
	)
	for _, a := range slices.Sorted(maps.Keys(c.resolved)) {
		if imp, svc, ok := imports.LookupService(c.resolved, a, bare); ok {
			foundImp, foundSvc = imp, svc
			matches = append(matches, a)
		}
	}
	if len(matches) > 1 {
		return nil, nil, fmt.Errorf("service %q is exported by multiple imports (%v); qualify the reference with its import alias", bare, matches)
	}
	return foundImp, foundSvc, nil
}

// wrapLoadDependency wraps a local dependency loader with imported bundle fallback.
func (c *importedCatalog) wrapLoadDependency(local func(name string) (*ir.Schema, error)) func(name string) (*ir.Schema, error) {
	if c == nil {
		return local
	}
	return func(name string) (*ir.Schema, error) {
		if _, bare := ir.ParseQualifiedServiceName(name); bare == name && local != nil {
			if s, err := local(name); err == nil {
				return s, nil
			}
		}
		_, svc, err := c.lookup(name)
		if err != nil {
			return nil, err
		}
		if svc != nil {
			return svc.Schema, nil
		}
		if local != nil {
			return local(name)
		}
		return nil, fmt.Errorf("schema service %s not found", name)
	}
}

// wrapLoadDependencyConfig wraps a local config loader with imported bundle fallback.
func (c *importedCatalog) wrapLoadDependencyConfig(local func(name string) (*schemaconfig.SchemaConfig, error)) func(name string) (*schemaconfig.SchemaConfig, error) {
	if c == nil {
		return local
	}
	return func(name string) (*schemaconfig.SchemaConfig, error) {
		if _, bare := ir.ParseQualifiedServiceName(name); bare == name && local != nil {
			if cfg, err := local(name); err == nil {
				return cfg, nil
			}
		}
		_, svc, err := c.lookup(name)
		if err != nil {
			return nil, err
		}
		if svc != nil {
			return svc.Config, nil
		}
		if local != nil {
			return local(name)
		}
		return nil, fmt.Errorf("schema service %s not found", name)
	}
}

// wrapDependencyConfig wraps a local non-error config lookup with imported bundle fallback.
func (c *importedCatalog) wrapDependencyConfig(local func(name string) (*schemaconfig.SchemaConfig, bool)) func(name string) (*schemaconfig.SchemaConfig, bool) {
	if c == nil {
		return local
	}
	return func(name string) (*schemaconfig.SchemaConfig, bool) {
		if local != nil {
			if cfg, ok := local(name); ok {
				return cfg, true
			}
		}
		_, svc, err := c.lookup(name)
		if err == nil && svc != nil {
			return svc.Config, true
		}
		return nil, false
	}
}

// fieldNamesFunc returns the [derived_fields] compiled into an imported
// service's prebuilt binaries, or nil for local services.
func (c *importedCatalog) fieldNamesFunc() func(name string) *ir.DerivedFieldNames {
	if c == nil {
		return nil
	}
	return func(name string) *ir.DerivedFieldNames {
		imp, _, err := c.lookup(name)
		if err != nil || imp == nil || imp.Bundle == nil {
			return nil
		}
		fn := imp.Bundle.Source.DerivedFields
		return &fn
	}
}

// artifactsFunc returns the prebuilt container image artifacts exported by an
// imported service's bundle, or nil for local services.
func (c *importedCatalog) artifactsFunc() func(name string) map[string]ir.PrebuiltImage {
	if c == nil {
		return nil
	}
	return func(name string) map[string]ir.PrebuiltImage {
		_, svc, err := c.lookup(name)
		if err != nil || svc == nil || len(svc.Artifacts) == 0 {
			return nil
		}
		out := make(map[string]ir.PrebuiltImage, len(svc.Artifacts))
		for k, art := range svc.Artifacts {
			out[k] = ir.PrebuiltImage{
				Image:   art.Image,
				Command: slices.Clone(art.Command),
				Args:    slices.Clone(art.Args),
			}
		}
		return out
	}
}

type importedClientRequest struct {
	alias     string
	name      string
	needSDK   bool
	langs     map[string]bool
	sdkLangs  map[string]bool
	bundle    *imports.Bundle
	bundleSvc *imports.BundleService
}

// buildReferencedClients generates consumer-side client types and SDKs for
// every imported service referenced by localServices (through dependencies or
// calls) and their transitive type dependencies inside their import bundle.
//
// Client artifacts are emitted into outputRoot using consumerNaming so Go,
// Rust, TypeScript, and Python consumers link against the consumer's own
// scalar and HTTP runtime coordinates with zero dependency-diamond conflicts.
func (c *importedCatalog) buildReferencedClients(
	localServices []buildplan.Service,
	outputRoot, repoRoot, schemasRoot string,
	consumerNaming naming.Naming,
	reg *registry.Registry,
	skipFormat bool,
	log io.Writer,
) ([]buildplan.Service, error) {
	if c == nil || len(c.resolved) == 0 {
		return nil, nil
	}
	localNames := make(map[string]bool, len(localServices))
	for _, svc := range localServices {
		localNames[svc.Name] = true
	}

	reqs := map[string]*importedClientRequest{}
	ensureReq := func(alias, name string) (*importedClientRequest, error) {
		if localNames[name] {
			return nil, fmt.Errorf("imported service %s:%s collides with local service %q", alias, name, name)
		}
		if existing, ok := reqs[name]; ok {
			if existing.alias != alias {
				return nil, fmt.Errorf("imported service %q is referenced from both %q and %q", name, existing.alias, alias)
			}
			return existing, nil
		}
		imp, svc, ok := imports.LookupService(c.resolved, alias, name)
		if !ok {
			return nil, fmt.Errorf("imported service %s:%s not found in import %q", alias, name, alias)
		}
		req := &importedClientRequest{
			alias:     alias,
			name:      name,
			langs:     map[string]bool{},
			sdkLangs:  map[string]bool{},
			bundle:    imp.Bundle,
			bundleSvc: svc,
		}
		reqs[name] = req
		return req, nil
	}

	addLangsFromLocal := func(req *importedClientRequest, cfg *schemaconfig.SchemaConfig, asCall bool) {
		// Mirror languages enabled by the calling/depending local service.
		if typesMap, ok := cfg.Outputs["types"].(map[string]any); ok {
			for lang, raw := range typesMap {
				if m, ok := raw.(map[string]any); ok {
					if en, _ := m["enabled"].(bool); en {
						req.langs[lang] = true
					}
				}
			}
		}
		if apiMap, ok := cfg.Outputs["api"].(map[string]any); ok {
			if en, _ := apiMap["enabled"].(bool); en {
				lang, _ := apiMap["language"].(string)
				switch lang {
				case registry.APILanguageRust:
					req.langs[registry.LangRust] = true
					if asCall {
						req.sdkLangs[registry.LangRust] = true
					}
				case registry.APILanguageTypeScript:
					req.langs[registry.LangTypeScript] = true
					if asCall {
						req.sdkLangs[registry.LangTypeScript] = true
					}
				default:
					req.langs[registry.LangGo] = true
					if asCall {
						req.sdkLangs[registry.LangGo] = true
					}
				}
			}
		}
		if cfg.Kind == ir.SchemaKindSite {
			req.langs[registry.LangTypeScript] = true
			if asCall {
				req.sdkLangs[registry.LangTypeScript] = true
			}
		}
		// Fallback to the imported service's own enabled type/sdk languages if none inferred.
		if len(req.langs) == 0 {
			if typesMap, ok := req.bundleSvc.Config.Outputs["types"].(map[string]any); ok {
				for lang, raw := range typesMap {
					if m, ok := raw.(map[string]any); ok {
						if en, _ := m["enabled"].(bool); en {
							req.langs[lang] = true
						}
					}
				}
			}
		}
		if asCall {
			for lang := range req.langs {
				req.sdkLangs[lang] = true
			}
		}
	}

	for _, svc := range localServices {
		if svc.Config == nil {
			continue
		}
		for _, dep := range svc.Config.Dependencies {
			if dep.Import == "" {
				continue
			}
			req, err := ensureReq(dep.Import, dep.Name)
			if err != nil {
				return nil, err
			}
			addLangsFromLocal(req, svc.Config, false)
		}
		for _, call := range svc.Config.Calls {
			if call.Import == "" {
				continue
			}
			req, err := ensureReq(call.Import, call.Name)
			if err != nil {
				return nil, err
			}
			req.needSDK = true
			addLangsFromLocal(req, svc.Config, true)
		}
	}

	if len(reqs) == 0 {
		return nil, nil
	}

	// Expand transitive dependencies within each import bundle.
	changed := true
	for changed {
		changed = false
		for _, name := range slices.Sorted(maps.Keys(reqs)) {
			req := reqs[name]
			for _, dep := range req.bundleSvc.Config.Dependencies {
				depAlias := req.alias
				if dep.Import != "" {
					depAlias = dep.Import
				}
				depReq, err := ensureReq(depAlias, dep.Name)
				if err != nil {
					return nil, err
				}
				for lang := range req.langs {
					if !depReq.langs[lang] {
						depReq.langs[lang] = true
						changed = true
					}
				}
			}
		}
	}

	// Build client configs and order topologically (dependencies before dependents).
	ordered := make([]*importedClientRequest, 0, len(reqs))
	visited := map[string]bool{}
	var visit func(name string)
	visit = func(name string) {
		if visited[name] {
			return
		}
		visited[name] = true
		req := reqs[name]
		for _, dep := range req.bundleSvc.Config.Dependencies {
			if _, ok := reqs[dep.Name]; ok {
				visit(dep.Name)
			}
		}
		ordered = append(ordered, req)
	}
	for _, name := range slices.Sorted(maps.Keys(reqs)) {
		visit(name)
	}

	clientCfgs := make(map[string]*schemaconfig.SchemaConfig, len(ordered))
	for _, req := range ordered {
		typesOut := map[string]any{}
		for lang := range req.langs {
			typesOut[lang] = map[string]any{"enabled": true}
		}
		outputs := map[string]any{}
		if len(typesOut) > 0 {
			outputs["types"] = typesOut
		}
		if req.needSDK && req.bundleSvc.Config.Kind == ir.SchemaKindAPI && len(req.sdkLangs) > 0 {
			sdkOut := map[string]any{}
			for lang := range req.sdkLangs {
				sdkOut[lang] = map[string]any{"enabled": true}
			}
			outputs["sdk"] = sdkOut
		}
		// Copy config as client-only (General for non-API so DB sql/orm do not run).
		clientKind := req.bundleSvc.Config.Kind
		if clientKind == ir.SchemaKindDB {
			clientKind = ir.SchemaKindGeneral
		}
		cfgCopy := *req.bundleSvc.Config
		cfgCopy.Kind = clientKind
		cfgCopy.AuthDB = ""
		cfgCopy.Outputs = outputs
		clientCfgs[req.name] = &cfgCopy
	}

	loadDep := func(name string) (*ir.Schema, error) {
		if req, ok := reqs[name]; ok {
			return req.bundleSvc.Schema, nil
		}
		_, svc, err := c.lookup(name)
		if err != nil {
			return nil, err
		}
		if svc != nil {
			return svc.Schema, nil
		}
		return nil, fmt.Errorf("imported dependency %q not found", name)
	}
	depCfg := func(name string) (*schemaconfig.SchemaConfig, bool) {
		cfg, ok := clientCfgs[name]
		return cfg, ok
	}

	var generated []buildplan.Service
	for _, req := range ordered {
		clientCfg := clientCfgs[req.name]
		schemaCopy := *req.bundleSvc.Schema
		schemaCopy.Kind = clientCfg.Kind
		if _, err := generator.Run(&schemaCopy, clientCfg, generator.Options{
			OutputRoot:       outputRoot,
			Paths:            consumerNaming.LocalPaths(repoRoot),
			Naming:           consumerNaming,
			Registry:         reg,
			LoadDependency:   loadDep,
			DependencyConfig: depCfg,
			LoadDependencyConfig: func(name string) (*schemaconfig.SchemaConfig, error) {
				if cfg, ok := clientCfgs[name]; ok {
					return cfg, nil
				}
				return nil, fmt.Errorf("imported dependency config %q not found", name)
			},
			Log:            log,
			SkipFormat:     skipFormat,
			RepositoryRoot: repoRoot,
			SchemasRoot:    schemasRoot,
		}); err != nil {
			return nil, fmt.Errorf("generate imported client %s:%s: %w", req.alias, req.name, err)
		}
		outDirs, err := generator.ExpectedOutputDirs(outputRoot, clientCfg, "", reg)
		if err != nil {
			return nil, err
		}
		generated = append(generated, buildplan.Service{
			Name:       req.name,
			Config:     clientCfg,
			OutputDirs: outDirs,
		})
		if log != nil {
			_, _ = fmt.Fprintf(log, "  IMPORT: %s:%s (client types/sdk)\n", req.alias, req.name)
		}
	}
	return generated, nil
}
