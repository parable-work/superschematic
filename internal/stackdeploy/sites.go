package stackdeploy

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/childenv"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// A deploy publishes each site's files (docs/stack-model.md, section 8.10,
// D55). It builds the site, `bun run <build>` in its package after one
// frozen install of the Bun workspace, or, from an output root other than
// the default one, in the site's mirror there (tsgen.SiteDir, D65,
// amended), and digests the directory the build
// wrote as it digests a build context: every file in path order, at the
// epoch, owned by root. The target's SitePublisher puts the files under
// that digest unless they are there already, and writes the site's config
// for the run beside them, each API it calls with its public address,
// read from the run's outputs once the servers it calls rolled out. The
// site's platform writes where it serves its files from into the graph
// with ir.SiteDigestToken, and the deploy pins it to the digest
// (PinSites), so the provisioner's apply of the site's wave switches it to
// the new files at once. The manifest records each site's digest, and a
// deploy given an earlier one with --site rolls the site back with no
// build.

// ParseSites reads `--site` values, `<site>=sha256:<digest>`, into a map
// from a site to the digest of the files it serves.
func ParseSites(values []string) (map[string]string, error) {
	sites := map[string]string{}
	for _, value := range values {
		site, digest, ok := strings.Cut(value, "=")
		if !ok || site == "" || !digestPattern.MatchString(digest) {
			return nil, fmt.Errorf("--site %q: want <site>=sha256:<64 hex digits>, the digest a deploy or a build of the site printed", value)
		}
		if _, dup := sites[site]; dup {
			return nil, fmt.Errorf("--site names %s twice", site)
		}
		sites[site] = digest
	}
	return sites, nil
}

// ArtifactFiles is the output of a site's or a bundle's build, digested,
// or the files a deploy fetched under a digest (D55, D64).
type ArtifactFiles struct {
	// Dir is the directory that holds the files.
	Dir string

	// Digest is `sha256:` and the hex SHA-256 of the files' tar stream.
	Digest string

	// Files counts the files, and Size the bytes of the tar stream.
	Files int
	Size  int64

	// Sums holds the hex SHA-256 of each file's content, by its
	// slash-separated path below Dir: what a bundle's platform pins with
	// ir.BundleFileToken (D64).
	Sums map[string]string
}

// DigestSite digests the files under dir as WriteContext digests a build
// context: a tar stream of every directory and regular file, in path
// order, at the epoch, owned by root, with mode 0644, or 0755 for a
// directory or an executable file. It records each file's SHA-256 too. It
// refuses a directory that holds no file, and a symbolic link, which a
// site's publisher could not upload as the file it points at.
func DigestSite(dir string) (*ArtifactFiles, error) { return digestFiles(dir, "site") }

// DigestBundle digests the files a bundle's build wrote under dir as
// DigestSite digests a site's (D64).
func DigestBundle(dir string) (*ArtifactFiles, error) { return digestFiles(dir, "bundle") }

// digestFiles digests the files of a site's or a bundle's build, what.
func digestFiles(dir, what string) (*ArtifactFiles, error) {
	return digestFilesTo(dir, what, io.Discard)
}

// digestFilesTo digests the files under dir as digestFiles does, and
// writes to w the tar stream the digest is of: the archive `stack
// prepare` keeps of a site or a bundle (D47, amended).
func digestFilesTo(dir, what string, w io.Writer) (*ArtifactFiles, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("no directory %s, which the %s's build writes", root, what)
	}
	sum := sha256.New()
	counter := &countWriter{}
	tw := tar.NewWriter(io.MultiWriter(sum, counter, w))
	out := &ArtifactFiles{Dir: root, Sums: map[string]string{}}
	err = filepath.WalkDir(root, func(p string, entry fs.DirEntry, err error) error {
		if err != nil || p == root {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		switch {
		case entry.Type()&fs.ModeSymlink != 0:
			return fmt.Errorf("%s is a symbolic link; a %s's files are files", name, what)
		case entry.IsDir():
		case entry.Type().IsRegular():
			out.Files++
			if out.Sums[name], err = fileSum(p); err != nil {
				return err
			}
		default:
			return nil
		}
		return writeEntry(tw, p, name, entry)
	})
	if err != nil {
		return nil, fmt.Errorf("digest the %s at %s: %w", what, root, err)
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if out.Files == 0 {
		return nil, fmt.Errorf("the %s's build wrote no file into %s", what, root)
	}
	out.Digest = "sha256:" + hex.EncodeToString(sum.Sum(nil))
	out.Size = counter.n
	return out, nil
}

// fileSum returns the hex SHA-256 of a file's content.
func fileSum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// RunCommand runs name with args in dir, writing its output to log.
type RunCommand func(ctx context.Context, dir string, log io.Writer, name string, args ...string) error

// run returns src.Run, or execCommand when it is nil.
func (src *Sources) run() RunCommand {
	if src.Run == nil {
		return execCommand
	}
	return src.Run
}

// install runs one frozen install of the Bun workspace at the output root,
// the first time a site or a bundle builds in the operation, what naming
// the first (D51, amended).
//
// An output root built for one stack holds a partial workspace, whose
// root leaves out the implementations and sites whose generated packages
// it lacks (tsgen.WorkspaceRoot). Bun takes a lockfile that pins more
// members than the manifest names for one that changes, which a frozen
// install refuses, so that install runs with --no-save instead: it
// installs the versions the lockfile pins and leaves the lockfile as it
// is. Only an output root every service is built into, as the generated
// CI builds it, checks the lockfile is current.
func (s *session) install(ctx context.Context, src *Sources, what string) error {
	if s.installed {
		return nil
	}
	mode := "--frozen-lockfile"
	leftOut, err := tsgen.WorkspaceLeftOut(src.OutputRoot)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("install the TypeScript workspace: %w", err)
	}
	if len(leftOut) > 0 {
		mode = "--no-save"
		s.logf("the TypeScript workspace leaves out %s, whose packages %s lacks: its install keeps the lockfile as it is, and does not check it is current", strings.Join(leftOut, ", "), src.OutputRoot)
	}
	s.logf("install the TypeScript workspace: bun install %s in %s", mode, src.OutputRoot)
	if err := src.run()(ctx, src.OutputRoot, s.log, "bun", "install", mode); err != nil {
		return fmt.Errorf("install the TypeScript workspace, whose lockfile the %s's build installs from (D51, amended): %w", what, err)
	}
	s.installed = true
	return nil
}

// execCommand is RunCommand with os/exec. What it runs is the project's
// code, an install's scripts or a build's plugins, so it runs with no
// credential in its environment, and a scratch home (childenv, D47,
// amended).
func execCommand(ctx context.Context, dir string, log io.Writer, name string, args ...string) error {
	env, cleanup, err := childenv.Environ()
	if err != nil {
		return err
	}
	defer cleanup()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr, cmd.Env = dir, log, log, env
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s in %s: %w", name, strings.Join(args, " "), dir, err)
	}
	return nil
}

// sitePlan is where each site's files come from in one deploy or build:
// the digests decided by --site or the manifest, and the builds.
type sitePlan struct {
	// digests holds, by site, the digest of the files it serves.
	digests map[string]string

	// files holds, by site, the files a build wrote, or the deploy fetched
	// to place beside the program; built and unchanged name the sites
	// whose build's files differ from and match the manifest's.
	files     map[string]*ArtifactFiles
	built     []string
	unchanged []string

	// dir holds the files fetched.
	dir string
}

// cleanup removes the files the plan fetched.
func (p *sitePlan) cleanup() {
	if p.dir != "" {
		_ = os.RemoveAll(p.dir)
	}
}

// sitesOf returns the site publisher of site's target: the environment's
// target's, or for a site of a guest provider that provider's target's
// (D63, issue #643), so a Workers site beside Cloud Run publishes through
// the cloudflare target. It is nil for a target that publishes none.
func (s *session) sitesOf(site string) registry.SitePublisher {
	return s.targetOf(site).Sites
}

// publishesSites reports whether the environment's target, or the target
// of one of its guest providers, publishes sites.
func (s *session) publishesSites() bool {
	if s.target.Sites != nil {
		return true
	}
	for _, g := range s.guests {
		if g.target.Sites != nil {
			return true
		}
	}
	return false
}

// placesSite reports whether the site publisher of site's target fetches
// its files, so the deploy places them beside the program (D64).
func (s *session) placesSite(site string) bool {
	_, ok := s.sitesOf(site).(registry.ArtifactFetcher)
	return ok
}

// fetchSites fetches the files of each site the plan gives a digest and
// holds no files of, whose target places sites' files, and checks them
// against the digest.
func (s *session) fetchSites(ctx context.Context, p *sitePlan) error {
	for _, site := range slices.Sorted(maps.Keys(p.digests)) {
		if p.files[site] != nil || !s.placesSite(site) {
			continue
		}
		if p.dir == "" {
			dir, err := os.MkdirTemp("", "superschematic-sites-")
			if err != nil {
				return err
			}
			p.dir = dir
		}
		dest := filepath.Join(p.dir, site)
		if err := os.MkdirAll(dest, 0o755); err != nil {
			return err
		}
		files, err := s.fetchArtifact(ctx, s.targetOf(site), s.sitesOf(site), "site", site, p.digests[site], dest)
		if err != nil {
			return err
		}
		p.files[site] = files
	}
	return nil
}

// placed returns the files of each site the deploy places beside the
// program, when its target places them, and of each bundle, by deployable.
func (s *session) placed(sites *sitePlan, bundles *bundlePlan) map[string]*ArtifactFiles {
	out := map[string]*ArtifactFiles{}
	if sites != nil {
		for site, digest := range sites.digests {
			if files := sites.files[site]; files != nil && files.Digest == digest && s.placesSite(site) {
				out[site] = files
			}
		}
	}
	if bundles != nil {
		for name, digest := range bundles.digests {
			if files := bundles.files[name]; files != nil && files.Digest == digest {
				out[name] = files
			}
		}
	}
	return out
}

// planSites decides the files of each site: given, by --site, first; then,
// when src is set, a build of each site in only (every site when only is
// empty) whose target publishes sites; then the manifest's digest. A site
// is built on every deploy, which is quick, and its files uploaded only
// when their digest is new. A site of a guest provider builds as any
// other, and publishes through its guest target (D63, issue #643).
func (s *session) planSites(ctx context.Context, prev *Manifest, given map[string]string, src *Sources, only []string) (*sitePlan, error) {
	p := &sitePlan{digests: map[string]string{}, files: map[string]*ArtifactFiles{}}
	var sites []*ir.ResolvedDeployable
	for _, d := range s.env.Deployables {
		if d.Kind == ir.DeployableSite {
			sites = append(sites, d)
		}
	}
	for _, site := range slices.Sorted(maps.Keys(given)) {
		if d := s.env.Deployable(site); d == nil || d.Kind != ir.DeployableSite {
			return nil, fmt.Errorf("--site names %s, which is no site of environment %s", site, s.env.Environment)
		}
	}
	if prev != nil {
		for site, digest := range prev.Sites {
			if d := s.env.Deployable(site); d != nil && d.Kind == ir.DeployableSite {
				p.digests[site] = digest
			}
		}
	}
	maps.Copy(p.digests, given)
	if src == nil || len(sites) == 0 {
		return p, nil
	}
	for _, d := range sites {
		if _, ok := given[d.Name]; ok || (len(only) > 0 && !slices.Contains(only, d.Name)) || s.sitesOf(d.Name) == nil {
			continue
		}
		var files *ArtifactFiles
		if src.Prepared != nil {
			// The files `stack prepare` built, with no credentials: the
			// deploy builds nothing (D47, amended).
			a := src.Prepared.Sites[d.Name]
			if a == nil {
				if len(only) > 0 {
					p.cleanup()
					return nil, fmt.Errorf("site %s: %s holds no files of it; run `superschematic stack prepare` for its environment", d.Name, src.Prepared.Dir)
				}
				s.logf("site %s: %s holds no files of it, so they come from --site or the manifest", d.Name, src.Prepared.Dir)
				continue
			}
			if p.dir == "" {
				dir, err := os.MkdirTemp("", "superschematic-sites-")
				if err != nil {
					return nil, err
				}
				p.dir = dir
			}
			var err error
			if files, err = src.Prepared.extract(a, "site", filepath.Join(p.dir, d.Name)); err != nil {
				p.cleanup()
				return nil, fmt.Errorf("site %s: %w", d.Name, err)
			}
		} else {
			dir, err := s.buildSite(ctx, src, d)
			if err != nil {
				return nil, err
			}
			if files, err = DigestSite(dir); err != nil {
				return nil, fmt.Errorf("site %s: %w", d.Name, err)
			}
		}
		if p.digests[d.Name] == files.Digest {
			s.logf("site %s: files %s, the ones it serves", d.Name, shortDigest(files.Digest))
			p.unchanged = append(p.unchanged, d.Name)
		} else {
			s.logf("site %s: files %s, %d files, %s", d.Name, shortDigest(files.Digest), files.Files, byteSize(files.Size))
			p.built = append(p.built, d.Name)
		}
		p.digests[d.Name] = files.Digest
		p.files[d.Name] = files
	}
	return p, nil
}

// buildSite builds site d, after the frozen install of the workspace, in
// its package, and returns the directory its build wrote its files to.
func (s *session) buildSite(ctx context.Context, src *Sources, d *ir.ResolvedDeployable) (string, error) {
	if d.Site == nil {
		return "", fmt.Errorf("site %s says nothing of how it builds", d.Name)
	}
	if src.ImplementationRoot == "" {
		return "", fmt.Errorf("site %s: the deploy names no repository root, under which its package lies", d.Name)
	}
	if err := s.install(ctx, src, "site"); err != nil {
		return "", err
	}
	dir, err := tsgen.SiteDir(src.OutputRoot, src.ImplementationRoot, d.Name, d.Site.Dir)
	if err != nil {
		return "", err
	}
	s.logf("site %s: bun run %s in %s", d.Name, d.Site.Build, dir)
	if err := src.run()(ctx, dir, s.log, "bun", "run", d.Site.Build); err != nil {
		return "", fmt.Errorf("build site %s: %w", d.Name, err)
	}
	return filepath.Join(dir, filepath.FromSlash(d.Site.Output)), nil
}

// BuildSite builds site d as a deploy builds it, after the frozen install
// of the workspace, and digests the files its build wrote. A target that
// publishes no site takes them from here: the embedded target compiles
// them into the environment's binary (D116).
func BuildSite(ctx context.Context, src *Sources, d *ir.ResolvedDeployable, log io.Writer) (*ArtifactFiles, error) {
	if log == nil {
		log = io.Discard
	}
	s := &session{log: log}
	dir, err := s.buildSite(ctx, src, d)
	if err != nil {
		return nil, err
	}
	return DigestSite(dir)
}

// planSitesFor plans the sites of a deploy: it refuses a site on a target
// that publishes none, the environment's or its guest provider's, and a
// site the plan gives no files.
func (s *session) planSitesFor(ctx context.Context, prev *Manifest, given map[string]string, src *Sources) (*sitePlan, error) {
	for _, d := range s.env.Deployables {
		if d.Kind != ir.DeployableSite || s.sitesOf(d.Name) != nil {
			continue
		}
		if g := s.guestOf(d.Name); g != nil {
			return nil, fmt.Errorf("site %s of environment %s is on guest provider %s, and its target %s publishes no sites", d.Name, s.env.Environment, g.Provider, s.targetOf(d.Name).Name)
		}
		return nil, fmt.Errorf("environment %s has sites, and target %s publishes none", s.env.Environment, s.target.Name)
	}
	p, err := s.planSites(ctx, prev, given, src, nil)
	if err != nil {
		return nil, err
	}
	if missing := p.missing(s.env); len(missing) > 0 {
		if src != nil {
			return nil, fmt.Errorf("no files for site %s: the manifest records none and no build made them; give the digest of files a build published with --site <site>=sha256:<digest>", strings.Join(missing, ", "))
		}
		return nil, fmt.Errorf("no files for site %s: the manifest records none, so build them (leave out --no-build) or pass --site <site>=sha256:<digest> for each", strings.Join(missing, ", "))
	}
	return p, nil
}

// missing returns the sites of env the plan gives no files, sorted.
func (p *sitePlan) missing(env *ir.ResolvedEnvironment) []string {
	var out []string
	for _, d := range env.Deployables {
		if d.Kind == ir.DeployableSite && p.digests[d.Name] == "" {
			out = append(out, d.Name)
		}
	}
	return out
}

// PinSites returns a copy of env in which each site's own nodes hold the
// hex digest of the files digests names for it in place of
// ir.SiteDigestToken. It refuses a digest for a site whose nodes hold no
// token.
func PinSites(env *ir.ResolvedEnvironment, digests map[string]string) (*ir.ResolvedEnvironment, error) {
	pinned, err := copyEnvironment(env)
	if err != nil {
		return nil, err
	}
	for _, site := range slices.Sorted(maps.Keys(digests)) {
		hex, ok := strings.CutPrefix(digests[site], "sha256:")
		if !ok || !digestPattern.MatchString(digests[site]) {
			return nil, fmt.Errorf("site %s: digest %q is not sha256:<64 hex digits>", site, digests[site])
		}
		count := 0
		for _, res := range pinned.Resources.Resources {
			if res.Inherited || !slices.Contains(res.Owners, site) {
				continue
			}
			props, n := replaceToken(map[string]any(res.Properties), ir.SiteDigestToken, hex)
			res.Properties = props.(map[string]any)
			count += n
		}
		if count == 0 {
			return nil, fmt.Errorf("site %s: no property of its nodes holds %s, where its platform writes the digest of the files it serves", site, ir.SiteDigestToken)
		}
	}
	return pinned, nil
}

// replaceToken replaces token in every string in v with value, and returns
// how many strings it changed.
func replaceToken(v any, token, value string) (any, int) {
	return rewriteStrings(v, func(s string) (string, bool) {
		if !strings.Contains(s, token) {
			return s, false
		}
		return strings.ReplaceAll(s, token, value), true
	})
}

// rewriteStrings replaces every string in v, in place, with what rewrite
// returns for it, and returns how many strings rewrite said it changed.
func rewriteStrings(v any, rewrite func(string) (string, bool)) (any, int) {
	switch v := v.(type) {
	case string:
		if s, changed := rewrite(v); changed {
			return s, 1
		}
	case ir.Concat:
		n := 0
		for i, inner := range v {
			replaced, count := rewriteStrings(inner, rewrite)
			v[i] = replaced
			n += count
		}
		return v, n
	case map[string]any:
		n := 0
		for key, inner := range v {
			replaced, count := rewriteStrings(inner, rewrite)
			v[key] = replaced
			n += count
		}
		return v, n
	case []any:
		n := 0
		for i, inner := range v {
			replaced, count := rewriteStrings(inner, rewrite)
			v[i] = replaced
			n += count
		}
		return v, n
	}
	return v, 0
}

// SiteConfig is the config a site reads at ir.SiteConfigPath: each API it
// calls, by name, with its public address.
type SiteConfig struct {
	APIs map[string]SiteAPI `json:"apis"`
}

// SiteAPI is an API in a site's config.
type SiteAPI struct {
	URL string `json:"url"`
}

// SiteConfigOf returns the config of site in env for a run with
// parameters: each binding's URL, its references resolved against
// outputs, the run's outputs by node and name.
func SiteConfigOf(env *ir.ResolvedEnvironment, site string, parameters map[string]string, outputs map[string]map[string]any) ([]byte, error) {
	d := env.Deployable(site)
	if d == nil || d.Kind != ir.DeployableSite {
		return nil, fmt.Errorf("environment %s has no site %s", env.Environment, site)
	}
	cfg := SiteConfig{APIs: map[string]SiteAPI{}}
	for _, b := range d.Bindings {
		value, _ := b.Value.(map[string]any)
		url, err := resolveString(value["url"], parameters, outputs)
		if err != nil {
			return nil, fmt.Errorf("site %s: the URL of %s: %w", site, b.Field, err)
		}
		if url == "" {
			return nil, fmt.Errorf("site %s: the URL of %s is empty", site, b.Field)
		}
		cfg.APIs[b.Field] = SiteAPI{URL: url}
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// resolveString renders a value whose references resolve against a run:
// a string as it is, a parameter as the run's value, an output as the
// run's, and a concatenation joined.
func resolveString(v any, parameters map[string]string, outputs map[string]map[string]any) (string, error) {
	switch v := v.(type) {
	case string:
		return v, nil
	case ir.Parameter:
		value, ok := parameters[string(v)]
		if !ok {
			return "", fmt.Errorf("the run gives no value for parameter %s", v)
		}
		return value, nil
	case ir.Output:
		value, ok := outputs[v.Resource][v.Name]
		if !ok {
			return "", fmt.Errorf("resource %s has no output %s yet", v.Resource, v.Name)
		}
		switch value := value.(type) {
		case string:
			return value, nil
		case float64:
			return strconv.FormatFloat(value, 'f', -1, 64), nil
		case int:
			return strconv.Itoa(value), nil
		}
		return "", fmt.Errorf("output %s of resource %s is %v, not a string", v.Name, v.Resource, value)
	case ir.Concat:
		var b strings.Builder
		for _, part := range v {
			s, err := resolveString(part, parameters, outputs)
			if err != nil {
				return "", err
			}
			b.WriteString(s)
		}
		return b.String(), nil
	case nil:
		return "", errors.New("it has no value")
	}
	return "", fmt.Errorf("%v is not a string or a reference", v)
}

// publishSite publishes one site's files and its config for the run,
// whose servers it calls rolled out before it, through its target's site
// publisher: a guest's site through its guest target's, with the guest
// provider's credentials in the run (D63, issue #643).
func (d *deploy) publishSite(ctx context.Context, site string) error {
	digest := d.sites.digests[site]
	outputs, err := d.prov.Outputs(ctx, d.req)
	if err != nil {
		return fmt.Errorf("read the outputs of %s for the config of site %s: %w", d.run.Name(), site, err)
	}
	config, err := SiteConfigOf(d.env, site, d.run.Parameters, outputs)
	if err != nil {
		return err
	}
	run, err := d.runOf(ctx, site)
	if err != nil {
		return err
	}
	req := registry.SitePublishRequest{Run: run, Site: site, Digest: digest, Config: config, Log: d.log}
	if files := d.sites.files[site]; files != nil && slices.Contains(d.sites.built, site) {
		// Files the site does not serve yet go up; the ones it serves, or
		// an earlier deploy's that --site names, are there.
		req.Dir = files.Dir
	}
	if err := req.Check(); err != nil {
		return err
	}
	d.logf("  publish site %s: files %s", site, shortDigest(digest))
	if err := d.sitesOf(site).Publish(ctx, req); err != nil {
		return fmt.Errorf("publish site %s: %w", site, err)
	}
	return nil
}
