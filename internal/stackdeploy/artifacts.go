package stackdeploy

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

type artifactKind string

const (
	siteArtifact   artifactKind = "site"
	bundleArtifact artifactKind = "bundle"
)

func (k artifactKind) matches(d *ir.ResolvedDeployable) bool {
	if k == siteArtifact {
		return d.Kind == ir.DeployableSite
	}
	return d.HasBundle()
}

// store returns the publisher on the deployable's own target. A bundle
// must be placed beside the program, a site only when its publisher
// implements ArtifactFetcher.
func (k artifactKind) store(target registry.TargetSpec) any {
	if k == siteArtifact {
		return target.Sites
	}
	return target.Bundles
}

func (k artifactKind) placed(target registry.TargetSpec) bool {
	_, fetches := k.store(target).(registry.ArtifactFetcher)
	return k == bundleArtifact || fetches
}

func (s *session) hasArtifactStore(k artifactKind) bool {
	if k.store(s.target) != nil {
		return true
	}
	for _, g := range s.guests {
		if k.store(g.target) != nil {
			return true
		}
	}
	return false
}

func (k artifactKind) parse(values []string) (map[string]string, error) {
	key := "site"
	if k == bundleArtifact {
		key = "deployable"
	}
	out := map[string]string{}
	for _, value := range values {
		name, digest, ok := strings.Cut(value, "=")
		if !ok || name == "" || !digestPattern.MatchString(digest) {
			return nil, fmt.Errorf("--%s %q: want <%s>=sha256:<64 hex digits>, the digest a deploy or a build of the %s printed", k, value, key, k)
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("--%s names %s twice", k, name)
		}
		out[name] = digest
	}
	return out, nil
}

func artifactFlags(digests map[string]string) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(digests)) {
		out = append(out, name+"="+digests[name])
	}
	return out
}

// artifactPlan records each deployable's digest and any files we hold
// locally. Built and unchanged compare a build to the previous manifest.
type artifactPlan struct {
	kind      artifactKind
	digests   map[string]string
	files     map[string]*ArtifactFiles
	built     []string
	unchanged []string
	dir       string
}

// manifestPlan keeps only artifacts the current environment still uses.
func (s *session) manifestPlan(k artifactKind, prev *Manifest) *artifactPlan {
	p := &artifactPlan{kind: k, digests: map[string]string{}, files: map[string]*ArtifactFiles{}}
	if prev != nil {
		for _, d := range s.env.Deployables {
			if !k.matches(d) {
				continue
			}
			if k == siteArtifact {
				if digest, ok := prev.Sites[d.Name]; ok {
					p.digests[d.Name] = digest
				}
			} else if b := prev.Bundles[d.Name]; b != nil {
				p.digests[d.Name] = b.Digest
			}
		}
	}
	return p
}

// cleanup removes only plan-owned files. A site's build output belongs
// to its package, outside the plan's scratch directory.
func (p *artifactPlan) cleanup() {
	if p.dir != "" {
		_ = os.RemoveAll(p.dir)
	}
}

func (p *artifactPlan) path(name string) (string, error) {
	if p.dir == "" {
		dir, err := os.MkdirTemp("", "superschematic-"+string(p.kind)+"s-")
		if err != nil {
			return "", err
		}
		p.dir = dir
	}
	dir := filepath.Join(p.dir, name)
	return dir, os.MkdirAll(dir, 0o755)
}

func (p *artifactPlan) missing(env *ir.ResolvedEnvironment) []string {
	var out []string
	for _, d := range env.Deployables {
		if p.kind.matches(d) && p.digests[d.Name] == "" {
			out = append(out, d.Name)
		}
	}
	return out
}

// planArtifacts selects an explicit digest first, a build or a prepared
// archive next, then the manifest. Only a successful plan needs cleanup
// by its caller. All failures discard their own temporary files.
func (s *session) planArtifacts(ctx context.Context, k artifactKind, prev *Manifest, given map[string]string, src *Sources, only []string) (*artifactPlan, error) {
	p := s.manifestPlan(k, prev)
	for _, name := range slices.Sorted(maps.Keys(given)) {
		if d := s.env.Deployable(name); d == nil || !k.matches(d) {
			if k == siteArtifact {
				return nil, fmt.Errorf("--site names %s, which is no site of environment %s", name, s.env.Environment)
			}
			return nil, fmt.Errorf("--bundle names %s, which is no server, job or worker of environment %s that runs a bundle", name, s.env.Environment)
		}
	}
	maps.Copy(p.digests, given)
	if src == nil {
		return p, nil
	}
	for _, d := range s.env.Deployables {
		if _, ok := given[d.Name]; ok || !k.matches(d) || (len(only) > 0 && !slices.Contains(only, d.Name)) || k.store(s.targetOf(d.Name)) == nil {
			continue
		}
		files, err := s.artifactFiles(ctx, p, src, d, only)
		if err != nil {
			p.cleanup()
			return nil, err
		}
		if files == nil {
			continue
		}
		label, same := "files", "the ones it serves"
		if k == bundleArtifact {
			label, same = "bundle", "the one it runs"
		}
		what := kindOf(s.env, d.Name)
		if p.digests[d.Name] == files.Digest {
			s.logf("%s: %s %s, %s", what, label, shortDigest(files.Digest), same)
			p.unchanged = append(p.unchanged, d.Name)
		} else {
			s.logf("%s: %s %s, %d files, %s", what, label, shortDigest(files.Digest), files.Files, byteSize(files.Size))
			p.built = append(p.built, d.Name)
		}
		p.digests[d.Name] = files.Digest
		p.files[d.Name] = files
	}
	return p, nil
}

// artifactFiles returns nil when a build of the whole environment can
// skip this deployable. A prepared operation never runs a builder (D47).
func (s *session) artifactFiles(ctx context.Context, p *artifactPlan, src *Sources, d *ir.ResolvedDeployable, only []string) (*ArtifactFiles, error) {
	what := kindOf(s.env, d.Name)
	if prepared := src.Prepared; prepared != nil {
		a := prepared.Sites[d.Name]
		item, fallback := "files", "they come from --site"
		if p.kind == bundleArtifact {
			a = prepared.Bundles[d.Name]
			item, fallback = "bundle", "its bundle comes from --bundle"
		}
		if a == nil {
			if len(only) > 0 {
				return nil, fmt.Errorf("%s: %s holds no %s of it; run `superschematic stack prepare` for its environment", what, prepared.Dir, item)
			}
			s.logf("%s: %s holds no %s of it, so %s or the manifest", what, prepared.Dir, item, fallback)
			return nil, nil
		}
		dir, err := p.path(d.Name)
		if err != nil {
			return nil, err
		}
		files, err := prepared.extract(a, string(p.kind), dir)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		return files, nil
	}

	var dir string
	var err error
	if p.kind == siteArtifact {
		dir, err = s.buildSite(ctx, src, d)
		if err != nil {
			return nil, err
		}
	} else {
		dir, err = p.path(d.Name)
		if err != nil {
			return nil, err
		}
		built, err := s.buildBundle(ctx, src, d, only, dir)
		if err != nil || !built {
			return nil, err
		}
	}
	files, err := digestFiles(dir, string(p.kind))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return files, nil
}

// planDeployArtifacts also checks the publisher and requires a digest
// for every deployable of this kind. A preview may report missing files.
func (s *session) planDeployArtifacts(ctx context.Context, k artifactKind, prev *Manifest, given map[string]string, src *Sources) (*artifactPlan, error) {
	if err := s.checkArtifactStores(k); err != nil {
		return nil, err
	}
	p, err := s.planArtifacts(ctx, k, prev, given, src, nil)
	if err != nil {
		return nil, err
	}
	missing := p.missing(s.env)
	if len(missing) == 0 {
		return p, nil
	}
	p.cleanup()
	if k == siteArtifact {
		if src != nil {
			return nil, fmt.Errorf("no files for site %s: the manifest records none and no build made them; give the digest of files a build published with --site <site>=sha256:<digest>", strings.Join(missing, ", "))
		}
		return nil, fmt.Errorf("no files for site %s: the manifest records none, so build them (leave out --no-build) or pass --site <site>=sha256:<digest> for each", strings.Join(missing, ", "))
	}
	for i, name := range missing {
		missing[i] = kindOf(s.env, name)
	}
	if src != nil {
		return nil, fmt.Errorf("no bundle for %s: the manifest records none and no build made one; run `superschematic build-all`, or give the digest of a bundle a build published with --bundle <deployable>=sha256:<digest>", strings.Join(missing, ", "))
	}
	return nil, fmt.Errorf("no bundle for %s: the manifest records none, so build it (leave out --no-build) or pass --bundle <deployable>=sha256:<digest> for each", strings.Join(missing, ", "))
}

func (s *session) checkArtifactStores(k artifactKind) error {
	for _, d := range s.env.Deployables {
		if !k.matches(d) {
			continue
		}
		target := s.targetOf(d.Name)
		if k.store(target) != nil {
			continue
		}
		if k == bundleArtifact {
			return fmt.Errorf("%s runs a bundle, as platform %s builds one, and target %s keeps no bundles", kindOf(s.env, d.Name), d.Platform, target.Name)
		}
		if g := s.guestOf(d.Name); g != nil {
			return fmt.Errorf("site %s of environment %s is on guest provider %s, and its target %s publishes no sites", d.Name, s.env.Environment, g.Provider, target.Name)
		}
		return fmt.Errorf("environment %s has sites, and target %s publishes none", s.env.Environment, target.Name)
	}
	return nil
}

// fetchArtifacts fills in files that a plan knows only by digest.
func (s *session) fetchArtifacts(ctx context.Context, p *artifactPlan) error {
	if p.kind == bundleArtifact && len(p.files) < len(p.digests) {
		if err := s.checkArtifactStores(p.kind); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(p.digests)) {
		target := s.targetOf(name)
		if p.files[name] != nil || !p.kind.placed(target) {
			continue
		}
		dest, err := p.path(name + ".fetched")
		if err != nil {
			return err
		}
		files, err := s.fetchArtifact(ctx, target, p.kind, name, p.digests[name], dest)
		if err != nil {
			return err
		}
		p.files[name] = files
	}
	return nil
}

// placed returns the verified files to place beside the program.
func (s *session) placed(plans ...*artifactPlan) map[string]*ArtifactFiles {
	out := map[string]*ArtifactFiles{}
	for _, p := range plans {
		for name, digest := range p.digests {
			if files := p.files[name]; files != nil && files.Digest == digest && p.kind.placed(s.targetOf(name)) {
				out[name] = files
			}
		}
	}
	return out
}

// fetchArtifact retrieves a deployable's files and verifies their digest.
func (s *session) fetchArtifact(ctx context.Context, target registry.TargetSpec, k artifactKind, deployable, digest, dest string) (*ArtifactFiles, error) {
	what := string(k)
	fetcher, ok := k.store(target).(registry.ArtifactFetcher)
	if !ok {
		return nil, fmt.Errorf("the %s of %s is %s, which target %s cannot fetch to place beside the program: its store is no registry.ArtifactFetcher", what, kindOf(s.env, deployable), shortDigest(digest), target.Name)
	}
	run, err := s.runOf(ctx, deployable)
	if err != nil {
		return nil, err
	}
	s.logf("fetch the %s of %s: %s", what, kindOf(s.env, deployable), shortDigest(digest))
	if err := fetcher.Fetch(ctx, run, deployable, digest, dest); err != nil {
		return nil, fmt.Errorf("fetch the %s of %s at %s: %w", what, kindOf(s.env, deployable), digest, err)
	}
	files, err := digestFiles(dest, what)
	if err != nil {
		return nil, fmt.Errorf("the %s of %s that target %s fetched: %w", what, kindOf(s.env, deployable), s.target.Name, err)
	}
	if files.Digest != digest {
		return nil, fmt.Errorf("the %s of %s that target %s fetched under %s has digest %s", what, kindOf(s.env, deployable), s.target.Name, digest, files.Digest)
	}
	return files, nil
}
