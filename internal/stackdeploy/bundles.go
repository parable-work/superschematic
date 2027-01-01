package stackdeploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/servergen"
	ir "github.com/parable-work/superschematic/ir"
)

// A deploy builds the bundle of each server, job or worker whose
// platform's artifact is a bundle (docs/stack-model.md, section 18.5,
// D64). After the frozen install of the Bun workspace that a site's build
// also runs, it runs `bun bundle.ts <dir>` in the deployable's package,
// server/<stack>/<deployable>/ under the output root, and digests the
// files bundle.ts wrote into dir as it digests a site's, recording each
// file's SHA-256. When the digest is not the one the manifest records, the
// target's BundlePublisher keeps the files under it, before the deploy
// changes anything. The platform writes where the files are, and each
// file's hash, into the deployable's nodes with ir.BundleDigestToken and
// ir.BundleFileToken; the deploy pins both (PinBundles), and after it
// renders the program it places the files at
// artifacts/<deployable>/<hex>/ beside it (placeArtifacts): the files it
// built, or for a bundle it did not build, the ones it fetched from the
// store (registry.ArtifactFetcher) and checked against the digest. The
// manifest records each bundle, and a deploy given an earlier digest with
// --bundle rolls the deployable back with no build.

// BundleScript is the script in a deployable's package that writes its
// bundle: `bun bundle.ts <dir>` writes the files into dir (D64).
const BundleScript = "bundle.ts"

// ParseBundles reads `--bundle` values, `<deployable>=sha256:<digest>`,
// into a map from a server, a job or a worker to the digest of its
// bundle's files.
func ParseBundles(values []string) (map[string]string, error) {
	return bundleArtifact.parse(values)
}

// Bundle is the bundle a deployable runs, as a deploy pins it and the
// manifest records it (D64).
type Bundle struct {
	// Digest is `sha256:` and the hex SHA-256 of the files' tar stream, as
	// DigestBundle digests them.
	Digest string `json:"digest"`

	// Files holds the hex SHA-256 of each file's content, by its
	// slash-separated path in the bundle: what ir.BundleFileToken pins.
	Files map[string]string `json:"files"`
}

// pins returns the bundle of each deployable whose files the plan holds,
// as PinBundles takes it.
func (p *artifactPlan) pins() map[string]Bundle {
	out := map[string]Bundle{}
	for name, digest := range p.digests {
		if files := p.files[name]; files != nil && files.Digest == digest {
			out[name] = Bundle{Digest: digest, Files: maps.Clone(files.Sums)}
		}
	}
	return out
}

// buildBundle builds the bundle of d with `bun bundle.ts out` in its
// package, after the frozen install of the workspace. It reports false for
// a package with no bundle.ts, which a build of every deployable passes
// over and one of only refuses.
func (s *session) buildBundle(ctx context.Context, src *Sources, d *ir.ResolvedDeployable, only []string, out string) (bool, error) {
	what := kindOf(s.env, d.Name)
	pkg := servergen.ServerDir(src.OutputRoot, s.env.Stack, d.Name)
	script := filepath.Join(pkg, BundleScript)
	if _, err := os.Stat(script); errors.Is(err, fs.ErrNotExist) {
		if len(only) > 0 {
			return false, fmt.Errorf("%s has no %s at %s: run `superschematic build-all` first, or give its bundle with --bundle", what, BundleScript, script)
		}
		s.logf("%s: no %s at %s, so its bundle comes from --bundle or the manifest", what, BundleScript, script)
		return false, nil
	} else if err != nil {
		return false, err
	}
	if err := s.install(ctx, src, "bundle"); err != nil {
		return false, err
	}
	s.logf("%s: bun %s %s in %s", what, BundleScript, out, pkg)
	if err := src.run()(ctx, pkg, s.log, "bun", BundleScript, out); err != nil {
		return false, fmt.Errorf("bundle %s: %w", what, err)
	}
	return true, nil
}

// publishBundles keeps, through the target's store, the files of each
// bundle the plan built that the manifest does not record, and with force
// each unchanged one too.
func (s *session) publishBundles(ctx context.Context, p *artifactPlan, force bool) error {
	names := slices.Clone(p.built)
	if force {
		names = append(names, p.unchanged...)
	}
	slices.Sort(names)
	for _, name := range names {
		files := p.files[name]
		s.logf("publish the bundle of %s: %s", kindOf(s.env, name), shortDigest(files.Digest))
		run, err := s.runOf(ctx, name)
		if err != nil {
			return err
		}
		if err := s.targetOf(name).Bundles.Publish(ctx, run, name, files.Dir, files.Digest); err != nil {
			return fmt.Errorf("publish the bundle of %s: %w", kindOf(s.env, name), err)
		}
	}
	return nil
}

// bundleFileToken matches an ir.BundleFileToken, its file in group 1.
var bundleFileToken = regexp.MustCompile(regexp.QuoteMeta(ir.BundleFileTokenPrefix) + `([^{}]+)\}`)

// PinBundles returns a copy of env in which each deployable's own nodes
// hold, for the bundle bundles names for it, the hex digest of its files in
// place of ir.BundleDigestToken, and each file's hex SHA-256 in place of
// its ir.BundleFileToken (D64). It refuses a digest for a deployable whose
// nodes hold no ir.BundleDigestToken, and a token of a file the bundle
// does not hold.
func PinBundles(env *ir.ResolvedEnvironment, bundles map[string]Bundle) (*ir.ResolvedEnvironment, error) {
	pinned, err := copyEnvironment(env)
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(bundles)) {
		b := bundles[name]
		hex, ok := strings.CutPrefix(b.Digest, "sha256:")
		if !ok || !digestPattern.MatchString(b.Digest) {
			return nil, fmt.Errorf("%s: bundle digest %q is not sha256:<64 hex digits>", kindOf(env, name), b.Digest)
		}
		count := 0
		var unknown []string
		for _, res := range pinned.Resources.Resources {
			if res.Inherited || !slices.Contains(res.Owners, name) {
				continue
			}
			props, n := rewriteStrings(map[string]any(res.Properties), func(s string) (string, bool) {
				changed := strings.Contains(s, ir.BundleDigestToken)
				s = strings.ReplaceAll(s, ir.BundleDigestToken, hex)
				return s, changed
			})
			count += n
			props, _ = rewriteStrings(props, func(s string) (string, bool) {
				if !strings.Contains(s, ir.BundleFileTokenPrefix) {
					return s, false
				}
				return bundleFileToken.ReplaceAllStringFunc(s, func(token string) string {
					file := bundleFileToken.FindStringSubmatch(token)[1]
					sum, ok := b.Files[file]
					if !ok {
						unknown = append(unknown, file)
						return token
					}
					return sum
				}), true
			})
			res.Properties = props.(map[string]any)
		}
		if len(unknown) > 0 {
			slices.Sort(unknown)
			return nil, fmt.Errorf("%s: its nodes name file %s of its bundle %s, which holds %s", kindOf(env, name), strings.Join(slices.Compact(unknown), ", "), shortDigest(b.Digest), strings.Join(slices.Sorted(maps.Keys(b.Files)), ", "))
		}
		if count == 0 {
			return nil, fmt.Errorf("%s: no property of its nodes holds %s, where its platform writes the digest of its bundle's files", kindOf(env, name), ir.BundleDigestToken)
		}
	}
	return pinned, nil
}

// placeArtifacts places the files of each bundle and site of files beside
// the program in dir, at artifacts/<deployable>/<hex digest>/, in place of
// what artifacts/ held, so the program finds the files its pinned nodes
// name (ir.ArtifactsDir, D64). With none, it leaves the directory alone.
func placeArtifacts(dir string, files map[string]*ArtifactFiles) error {
	if len(files) == 0 {
		return nil
	}
	root := filepath.Join(dir, ir.ArtifactsDir)
	if err := os.RemoveAll(root); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		f := files[name]
		dest := filepath.Join(root, name, strings.TrimPrefix(f.Digest, "sha256:"))
		if err := copyFiles(f.Dir, dest); err != nil {
			return fmt.Errorf("place the files of %s at %s: %w", name, dest, err)
		}
	}
	return nil
}

// copyFiles copies the directories and regular files under src to dest,
// each file executable when it was.
func copyFiles(src, dest string) error {
	return filepath.WalkDir(src, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		switch {
		case entry.IsDir():
			return os.MkdirAll(target, 0o755)
		case !entry.Type().IsRegular():
			return fmt.Errorf("%s is not a file", filepath.ToSlash(rel))
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if info.Mode()&0o111 != 0 {
			mode = 0o755
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
}

// BundleFlags returns the bundles' digests as `--bundle` values, in
// deployable order.
func (r *BuildResult) BundleFlags() []string {
	return artifactFlags(r.Bundles)
}
