package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/registry"
)

// The Topcoat asset bundle of a Rust app under stack dev (#654). A
// Topcoat app's image carries the bundle at /assets, beside its binary,
// where `AssetBundle::load()` finds it: its Dockerfile runs `topcoat asset
// bundle --release --bin <binary>` with the Topcoat CLI servergen pins
// (servergen.TopcoatCLIVersion). stack dev bundles it the same way when
// the CLI is on PATH, so the app serves Topcoat's runtime, and a live list
// renders in place, as it does deployed. Without the CLI the app runs as
// before, with no bundle, and serves each live list as a GET form.

const (
	// TopcoatCLI is the Topcoat CLI's executable, which bundles a Topcoat
	// app's assets.
	TopcoatCLI = "topcoat"

	// AppsDir is the directory, under the program directory, a Topcoat
	// app runs from: `apps/<deployable>/<binary>`, with its asset bundle
	// beside it in `assets`. Every Rust deployable builds into one target
	// directory, whose `release/assets` two apps would share, and a bundle
	// that lacks an asset its binary renders makes the binary panic, so
	// each app's binary and bundle are a directory of their own.
	AppsDir = "apps"

	// topcoatPackage is the Cargo package of Topcoat's runtime.
	topcoatPackage = "topcoat"
)

// bundleAppAssets returns the binary a Rust app runs (s, built at binary):
// a Topcoat app's own copy beside the asset bundle the Topcoat CLI wrote
// for it, or binary as it is. An app runs as it is built, with no bundle,
// when its crate reaches no `topcoat` package in its Cargo.lock, when the
// CLI is not on PATH, or when the build is Cranelift's or turns features
// on, which the CLI, whose own build takes neither, would build over;
// each of the last three says so, and how to bundle. With stage the copy
// and its bundle are written into another directory, which it returns, and
// the app that runs keeps its own until placeStaged puts the new one in
// its place (Reload).
func (p *Provisioner) bundleAppAssets(ctx context.Context, req registry.ProvisionRequest, s *Server, binary string, stage bool) (run, staged string, err error) {
	module := filepath.Join(req.OutputRoot, filepath.FromSlash(s.Module))
	uses, err := reachesTopcoat(req.OutputRoot, module)
	if err != nil {
		return "", "", fmt.Errorf("local: app %s: %w", s.Deployable, err)
	}
	if !uses {
		return binary, "", nil
	}
	mode, err := p.rustCodegen()
	if err != nil {
		return "", "", err
	}
	if mode == RustCodegenCranelift {
		p.printf("app %s runs with no Topcoat asset bundle, which the Cranelift build does not make; a live list is a GET form", s.Deployable)
		return binary, "", nil
	}
	features, err := rustFeaturesOf(req.Environment, s.Deployable)
	if err != nil {
		return "", "", err
	}
	if features != "" {
		p.printf("app %s runs with no Topcoat asset bundle: it is built with the features %s, which the Topcoat CLI's build would leave out; a live list is a GET form", s.Deployable, features)
		return binary, "", nil
	}
	cli, err := p.runner().LookPath(TopcoatCLI)
	if err != nil {
		p.printf("app %s runs with no Topcoat asset bundle: %s is not on PATH, so a live list is a GET form; cargo install --locked topcoat-cli --version %s installs the CLI its image bundles with", s.Deployable, TopcoatCLI, servergen.TopcoatCLIVersion)
		return binary, "", nil
	}
	dir, err := filepath.Abs(filepath.Join(req.Dir, AppsDir, s.Deployable))
	if err != nil {
		return "", "", err
	}
	into := dir
	if stage {
		into = filepath.Join(filepath.Dir(dir), stagedDir, s.Deployable)
		staged = into
		if err := os.RemoveAll(into); err != nil {
			return "", "", fmt.Errorf("local: app %s: %w", s.Deployable, err)
		}
	}
	assets := filepath.Join(into, "assets")
	// A bundle of an earlier build is no bundle of this one: the CLI
	// writes the whole bundle again.
	if err := os.RemoveAll(assets); err != nil {
		return "", "", fmt.Errorf("local: app %s: %w", s.Deployable, err)
	}
	if err := os.MkdirAll(into, 0o755); err != nil {
		return "", "", fmt.Errorf("local: app %s: %w", s.Deployable, err)
	}
	target, err := filepath.Abs(filepath.Join(req.Dir, RustTargetDir))
	if err != nil {
		return "", "", err
	}
	name := filepath.Base(binary)
	p.printf("bundle %s: topcoat asset bundle --release --bin %s in %s", s.Deployable, name, s.Module)
	if err := p.runBuild(ctx, Command{
		Path: cli,
		Args: []string{"asset", "bundle", "--release", "--bin", name, "--out", assets},
		Dir:  module,
	}, func(env []string) []string {
		return setEnvVar(env, "CARGO_TARGET_DIR", target)
	}); err != nil {
		return "", "", fmt.Errorf("local: bundle the assets of app %s: %w", s.Deployable, err)
	}
	if err := placeBinary(binary, filepath.Join(into, name)); err != nil {
		return "", "", fmt.Errorf("local: app %s: %w", s.Deployable, err)
	}
	return filepath.Join(dir, name), staged, nil
}

// stagedDir is the directory, under AppsDir, an app's binary and bundle
// wait in, in a directory of the app's own, until the app starts from
// them. No deployable's name begins with a dot.
const stagedDir = ".next"

// placeStaged puts the directory staged in the place of dir.
func placeStaged(staged, dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.Rename(staged, dir)
}

// placeBinary puts the binary built at from at to: a hard link, or a copy
// where the two are on different devices. A link outlives the next build,
// which writes a new file at from.
func placeBinary(from, to string) error {
	if err := os.Remove(to); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Link(from, to); err == nil {
		return nil
	}
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return err
	}
	return dst.Close()
}

// reachesTopcoat reports whether the crate in module depends on the
// `topcoat` package, directly or through the crates it depends on, as the
// Cargo.lock of its workspace, at the output root or in module, records
// them: the dependency that makes servergen bundle an app's assets in its
// image. A crate with no Cargo.lock reaches none.
func reachesTopcoat(outputRoot, module string) (bool, error) {
	var manifest struct {
		Package struct {
			Name string `toml:"name"`
		} `toml:"package"`
	}
	if _, err := toml.DecodeFile(filepath.Join(module, "Cargo.toml"), &manifest); err != nil {
		return false, fmt.Errorf("read %s: %w", filepath.Join(module, "Cargo.toml"), err)
	}
	var lock struct {
		Package []struct {
			Name         string   `toml:"name"`
			Dependencies []string `toml:"dependencies"`
		} `toml:"package"`
	}
	found := false
	for _, path := range []string{filepath.Join(outputRoot, "Cargo.lock"), filepath.Join(module, "Cargo.lock")} {
		_, err := toml.DecodeFile(path, &lock)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("read %s: %w", path, err)
		}
		found = true
		break
	}
	if !found {
		return false, nil
	}
	// A lock names a dependency `name`, `name version` or `name version
	// (source)`; two versions of one package are one node here, which
	// reaches what either reaches.
	deps := map[string][]string{}
	for _, pkg := range lock.Package {
		for _, dep := range pkg.Dependencies {
			name, _, _ := strings.Cut(dep, " ")
			deps[pkg.Name] = append(deps[pkg.Name], name)
		}
	}
	seen := map[string]bool{}
	queue := []string{manifest.Package.Name}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if seen[name] {
			continue
		}
		seen[name] = true
		if name == topcoatPackage {
			return true, nil
		}
		queue = append(queue, deps[name]...)
	}
	return false, nil
}
