package generator

import (
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/sitegen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/registry"
)

// generateSite writes a Site service's typed browser config into its
// package, at the naming file's [implementation_paths] site template under
// the repository root, scaffolding the package once when it is missing,
// and the Bun workspace's root, of which the package is a member (D55). A
// build with no repository root, such as a build into a scratch output
// root alone, writes nothing.
//
// In an output root other than the default one (tsgen.Mirrored), whose Bun
// workspace lists the mirrors under impl/ in place of the project's
// packages, it also brings the site's mirror there up to date with the
// package, which the site builds in (D65, amended): the root's install
// links the mirror, and leaves the package's node_modules as the default
// root's install linked them.
func (r run) generateSite() error {
	if r.Options.RepositoryRoot == "" {
		r.Skip(sitegen.Name)
		return nil
	}
	site, err := sitegen.Of(r.Schema, r.Options.Naming, r.siteSDKs, r.siteLiveReads, r.siteUIs)
	if err != nil {
		return err
	}
	dir := r.Options.Naming.SiteImplementationDir(r.Options.RepositoryRoot, r.Config.Name)
	if site.Workspace, err = r.siteWorkspace(dir); err != nil {
		return err
	}
	scaffolded, err := site.Write(dir)
	if err != nil {
		return err
	}
	if scaffolded {
		r.Logf("  + site scaffold of %s written to %s\n", r.Config.Name, dir)
		r.wroteSources(filesUnder(dir)) // none was there before
	} else {
		r.wroteSources([]string{filepath.Join(dir, sitegen.ConfigFile)})
	}
	// The build rewrites the config, which imports each SDK, but not the
	// package.json it scaffolded, which a site that calls an API it did
	// not call then lacks (D100).
	r.warnScaffoldDependencies(fmt.Sprintf("site %s: its package", r.Config.Name), dir, site.Dependencies(), "config.generated.ts imports")
	// Nor does it rewrite the build script, which a package scaffolded
	// before D101 runs without a type-check.
	r.warnUncheckedSiteBuild(site, dir)
	if tsgen.Mirrored(r.Options.OutputRoot, r.Options.SchemasRoot) {
		m, err := servergen.PlanSiteMirror(r.Options.OutputRoot, tsgen.DefaultOutputRoot(r.Options.SchemasRoot), r.Config.Name, dir)
		if err != nil {
			return err
		}
		if err := servergen.WriteTypeScriptMirror(m); err != nil {
			return err
		}
	}
	if err := r.writeTypeScriptWorkspace(); err != nil {
		return err
	}
	r.Done(sitegen.Name, dir)
	return nil
}

// filesUnder lists the files of the directory dir and those below it.
func filesUnder(dir string) []string {
	var files []string
	_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			files = append(files, path)
		}
		return nil
	})
	return files
}

// siteWorkspace is the workspace the scaffold of the site at dir declares
// over the generated packages (#1050). Its paths are to the project's
// default output root, whichever one the build writes into, since the
// package is the project's; a build with no schemas root to find that by
// takes its own.
func (r run) siteWorkspace(dir string) (sitegen.Workspace, error) {
	root := tsgen.DefaultOutputRoot(r.Options.SchemasRoot)
	if root == "" {
		root = r.Options.OutputRoot
	}
	ws, err := tsgen.NewSiteWorkspace(dir, root, r.Options.Naming, r.Options.Paths)
	return sitegen.Workspace{SiteWorkspace: ws, BunVersion: servergen.BunVersion}, err
}

// warnUncheckedSiteBuild warns when the site's package at dir builds with
// the script its scaffold wrote before D101, word for word, which bundles
// without a type-check, so a call an SDK's TypeScript refuses reaches the
// browser. It names the script the scaffold writes now, which runs the
// typecheck script first; a package whose script is any other is its
// author's choice and draws no warning.
func (r run) warnUncheckedSiteBuild(site *sitegen.Site, dir string) {
	// A package.json the build cannot read, warnScaffoldDependencies has
	// warned of already.
	if unchecked, err := site.UncheckedBuild(dir); err != nil || !unchecked {
		return
	}
	build := site.Config.Build
	r.Warnf("site %s: its package, at %s, builds without a type-check, with the %s script its scaffold wrote before D101; the build wrote the package's package.json once and does not write it again, so change the script to\n\n    %q: %q\n\nwhich type-checks the site, and the SDKs it calls, before it bundles them (D101)",
		r.Config.Name, r.repositoryPath(dir), build, build, site.BuildScript())
}

// siteSDKs reports whether the config of an API the site calls generates
// a TypeScript SDK, of which the site's config hands out a client (D55,
// amended). An API whose config the build cannot read is taken to have
// one, as a TypeScript server's Deps take it (typeScriptDeps).
func (r run) siteSDKs(service string) bool {
	if r.Options.DependencyConfig == nil {
		return true
	}
	cfg, ok := r.Options.DependencyConfig(service)
	if !ok {
		return true
	}
	outputs, err := registry.ParseOutputs(cfg.Outputs, r.Registry)
	if err != nil {
		return true
	}
	return outputs.SDKEnabled(LangTypeScript)
}

// siteUIs reports whether the config of an API the site calls sets ui on
// its TypeScript SDK, so that the build writes the API's form and record
// models beside it (#699), which a site's scaffold shows its first read
// through. An API whose config the build cannot read has none.
func (r run) siteUIs(service string) bool {
	if r.Options.DependencyConfig == nil {
		return false
	}
	cfg, ok := r.Options.DependencyConfig(service)
	if !ok {
		return false
	}
	outputs, err := registry.ParseOutputs(cfg.Outputs, r.Registry)
	if err != nil {
		return false
	}
	return outputs.SDKUI()
}

// siteLiveReads returns the reads of the live client beside the SDK of an
// API the site calls, `<namespace>.<operation>` as the client names them
// (#698), each with whether it takes an argument, which a site's scaffold
// reads it through. It reads the API's schema, and names none when it
// cannot, so the scaffold reads the API through its SDK alone.
func (r run) siteLiveReads(service string) []sdkgen.LiveReadSignature {
	if r.LoadDependency == nil || r.Options.LoadDependency == nil {
		return nil
	}
	schema, err := r.LoadDependency(service)
	if err != nil || schema == nil {
		return nil
	}
	return sdkgen.LiveReadSignatures(schema)
}
