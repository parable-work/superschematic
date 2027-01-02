package stackdeploy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/parable-work/superschematic/internal/generator/servergen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// A deploy builds the image of each server it is given no --image for,
// through its target's ImageBuilder, from the Dockerfile the stack's build
// wrote (docs/stack-model.md, sections 8.2 and 11.2). A job's image is
// built the same way, from the Dockerfile beside its entrypoint (D52). A
// server's or a job's image is built again only when its context changed:
// the deploy checks the context's digest, and when it is the one the
// manifest records for the image the deployable runs, it keeps that
// image without writing an archive. One whose Dockerfile the build has
// not written keeps the manifest's image or takes one from --image.

// Sources says where a stack's build wrote each server's and job's
// Dockerfile, and the directory every image builds from.
type Sources struct {
	// OutputRoot is where the stack's build wrote: a server's Dockerfile,
	// whatever its language (D51, D57), is at
	// server/<stack>/<server>/Dockerfile under it, and a Go job's at
	// server/<stack>/<job>/Dockerfile.
	OutputRoot string

	// RepositoryRoot is every image's build context: the repository root,
	// the parent of the schemas root, or the naming file's [paths]
	// build_context.
	RepositoryRoot string

	// ImplementationRoot is the root a site's package is relative to
	// (ir.ResolvedSite.Dir): the parent of the schemas root, which the
	// naming file's [implementation_paths] are relative to (D55).
	ImplementationRoot string

	// Run runs a site's build and a bundle's (`bun bundle.ts <dir>` in
	// server/<stack>/<deployable>/ under OutputRoot, D64), and the frozen
	// install of the workspace before them; nil runs them with os/exec,
	// each with no credential in its environment (D47, amended).
	Run RunCommand

	// Prepared, when set, is what `stack prepare` wrote: the operation
	// takes each image's build context, each site's files and each bundle
	// from it, and installs, builds and writes nothing itself, so no
	// project code runs beside its credentials (D47, amended). The other
	// fields are then unread.
	Prepared *Prepared
}

// Dockerfile returns the path of a server's or a job's Dockerfile.
func (s Sources) Dockerfile(stack, server string) string {
	return filepath.Join(servergen.ServerDir(s.OutputRoot, stack, server), servergen.DockerFile)
}

// Extension returns the path on disk of the Dockerfile the stack extends
// d's image with (D144), which the stack names relative to the repository
// root, or "" when it extends it with none.
func (s Sources) Extension(d *ir.ResolvedDeployable) string {
	if d.Image == nil || d.Image.Extend == "" {
		return ""
	}
	root := s.ImplementationRoot
	if root == "" {
		root = s.RepositoryRoot
	}
	return filepath.Join(root, filepath.FromSlash(d.Image.Extend))
}

// serverBuild is one image a deploy or a build builds.
type serverBuild struct {
	server  string
	archive string
	context *Context
}

// imagePlan is where each server's image comes from in one deploy or
// build: those decided before any build, by --image or the manifest, and
// those to build.
type imagePlan struct {
	// images and contexts hold, by server, each image decided so far, and
	// the digest of the context each was built from when a deploy built
	// it; a build fills both in.
	images   map[string]string
	contexts map[string]string

	// builds are the images to build, in server order; unchanged are the
	// servers whose context is the one their image was built from.
	builds    []*serverBuild
	unchanged []string
	built     []string

	dir string
}

// cleanup removes the archives the plan wrote.
func (p *imagePlan) cleanup() {
	if p.dir != "" {
		_ = os.RemoveAll(p.dir)
	}
}

// wanted returns every server the plan gives an image, decided or to be
// built, with the decided image or "" for one to build.
func (p *imagePlan) wanted() map[string]string {
	out := maps.Clone(p.images)
	for _, b := range p.builds {
		out[b.server] = ""
	}
	return out
}

// planImages decides where each server's image comes from: given, the
// images --image names, first; then, when src is set and the target
// builds images, a build of each server in only (every server when only is
// empty) whose Dockerfile exists and whose context changed since the
// image the manifest records, or every such server when force is set;
// then the manifest's image.
func (s *session) planImages(ctx context.Context, prev *Manifest, given map[string]string, src *Sources, only []string, force bool) (*imagePlan, error) {
	p := &imagePlan{images: map[string]string{}, contexts: map[string]string{}}
	if prev != nil {
		for server, image := range prev.Images {
			if d := s.env.Deployable(server); d != nil && runsImage(d) {
				p.images[server] = image
				if c := prev.Contexts[server]; c != "" {
					p.contexts[server] = c
				}
			}
		}
	}
	for server, image := range given {
		p.images[server] = image
		delete(p.contexts, server)
	}
	// Prebuilt images exported by an imported schema bundle satisfy their
	// deployable directly without a local Dockerfile build unless --image
	// overrides them.
	for _, d := range s.env.Deployables {
		if !runsImage(d) || d.Prebuilt == nil || d.Prebuilt.Image == "" {
			continue
		}
		if _, ok := given[d.Name]; ok {
			continue
		}
		p.images[d.Name] = d.Prebuilt.Image
		delete(p.contexts, d.Name)
	}
	if src == nil {
		return p, ctx.Err()
	}
	var candidates []*ir.ResolvedDeployable
	previous := map[string]string{}
	for _, d := range s.env.Deployables {
		if err := ctx.Err(); err != nil {
			return p, err
		}
		// The deployable's target builds its image: a guest provider's
		// for a deployable of a guest's (D63, issue #643).
		if !runsImage(d) || s.targetOf(d.Name).Builder == nil {
			continue
		}
		if d.Prebuilt != nil && d.Prebuilt.Image != "" {
			continue
		}
		if _, ok := given[d.Name]; ok {
			continue
		}
		if len(only) > 0 && !slices.Contains(only, d.Name) {
			continue
		}
		what := string(d.Kind) + " " + d.Name
		if src.Prepared != nil {
			// The context `stack prepare` wrote, with no credentials
			// (D47, amended).
			pc := src.Prepared.Contexts[d.Name]
			if pc == nil {
				if len(only) > 0 {
					return p, fmt.Errorf("%s: %s holds no build context of it; run `superschematic stack prepare` for its environment, or give its image with --image", what, src.Prepared.Dir)
				}
				s.logf("%s: %s holds no build context of it, so its image comes from --image or the manifest", what, src.Prepared.Dir)
				continue
			}
		} else {
			dockerfile := src.Dockerfile(s.env.Stack, d.Name)
			if _, err := os.Stat(dockerfile); errors.Is(err, fs.ErrNotExist) {
				if len(only) > 0 {
					return p, fmt.Errorf("%s has no Dockerfile at %s: run `superschematic build-all` first, or give its image with --image", what, dockerfile)
				}
				s.logf("%s: no Dockerfile at %s, so its image comes from --image or the manifest", what, dockerfile)
				continue
			} else if err != nil {
				return p, err
			}
			if p.dir == "" {
				dir, err := os.MkdirTemp("", "superschematic-build-")
				if err != nil {
					return p, err
				}
				p.dir = dir
			}
		}
		if !force && p.images[d.Name] != "" {
			previous[d.Name] = p.contexts[d.Name]
		}
		candidates = append(candidates, d)
	}

	contexts, err := imageContexts(ctx, src, s.env.Stack, p.dir, candidates, previous)
	if err != nil {
		return p, err
	}
	for i, b := range contexts {
		d := candidates[i]
		what := string(d.Kind) + " " + d.Name
		c := b.context
		if d.Image != nil && d.Image.Extend != "" && c.Extend == "" {
			// A context `stack prepare` wrote before the stack extended
			// the image would build it unextended.
			return p, fmt.Errorf("%s: the stack extends its image with %s, and its build context names no Dockerfile that extends it; run `superschematic build-all` and `superschematic stack prepare` again (D144)", what, d.Image.Extend)
		}
		if previous[d.Name] == c.Digest {
			s.logf("%s: context %s is the one %s was built from; keeping it", what, shortDigest(c.Digest), p.images[d.Name])
			p.unchanged = append(p.unchanged, d.Name)
			continue
		}
		s.logf("%s: context %s, %d files, %s", what, shortDigest(c.Digest), c.Files, byteSize(c.Size))
		p.builds = append(p.builds, b)
	}
	return p, nil
}

// Limit simultaneous repository walks and remote builds. In particular,
// one large stack must not submit an unbounded number of cloud builds.
const imageParallelism = 4

// parallelImages runs a phase, canceling its siblings on the first error.
// Wait for them even on failure: the caller owns their files and results.
func parallelImages(ctx context.Context, n int, work func(context.Context, int) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(n, imageParallelism) {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				if err := work(ctx, i); err != nil {
					cancel(err)
					return
				}
			}
		})
	}
	wg.Wait()
	return context.Cause(ctx)
}

// imageContexts writes or checks the archives in parallel. Each worker
// owns its slot, so callers can apply the results in deployable order.
func imageContexts(ctx context.Context, src *Sources, stack, dir string, images []*ir.ResolvedDeployable, previous map[string]string) ([]*serverBuild, error) {
	builds := make([]*serverBuild, len(images))
	err := parallelImages(ctx, len(images), func(ctx context.Context, i int) error {
		d := images[i]
		b := &serverBuild{server: d.Name}
		var err error
		if src.Prepared != nil && dir == "" {
			b.archive, b.context, err = src.Prepared.context(ctx, src.Prepared.Contexts[d.Name])
		} else {
			b.archive = filepath.Join(dir, d.Name+".tar.gz")
			b.context, err = writeContextFile(ctx, b.archive, src.RepositoryRoot, src.Dockerfile(stack, d.Name), src.Extension(d), previous[d.Name])
		}
		if err != nil {
			return fmt.Errorf("%s %s: %w", d.Kind, d.Name, err)
		}
		builds[i] = b
		return nil
	})
	return builds, err
}

// writeContextFile skips gzip and disk output for an unchanged context.
// Only a changed image with a prior digest needs a second pass. Always
// record the digest of the bytes actually archived, even if a file changed
// between the check and the write.
func writeContextFile(ctx context.Context, path, root, dockerfile, extend, previous string) (*Context, error) {
	dir := filepath.Dir(path)
	if previous != "" {
		c, err := writeContext(ctx, io.Discard, root, dockerfile, dir, extend)
		if err != nil || c.Digest == previous {
			return c, err
		}
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	c, err := writeContext(ctx, f, root, dockerfile, dir, extend)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return c, err
}

// A builder may split a progress line over several writes. Give each
// active build a bounded line buffer and serialize writes to the shared
// log, which need not itself be safe for concurrent use.
type buildLog struct {
	mu  *sync.Mutex
	out *bufio.Writer
}

func (l *buildLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	end := bytes.LastIndexByte(p, '\n') + 1
	if end > 0 {
		if n, err := l.out.Write(p[:end]); err != nil {
			return n, err
		}
		if err := l.out.Flush(); err != nil {
			return end, err
		}
	}
	n, err := l.out.Write(p[end:])
	return end + n, err
}

func (l *buildLog) finish() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.out.Buffered() != 0 {
		_ = l.out.WriteByte('\n')
		_ = l.out.Flush()
	}
}

// runBuilds resolves each run before starting any builder: runOf can
// populate the session's cache of a guest provider's credentials. As in
// planning, commit only after the phase succeeds, in the original order.
func (s *session) runBuilds(ctx context.Context, p *imagePlan) error {
	var logMu sync.Mutex
	requests := make([]registry.BuildRequest, len(p.builds))
	for i, b := range p.builds {
		if err := ctx.Err(); err != nil {
			return err
		}
		run, err := s.runOf(ctx, b.server)
		if err != nil {
			return err
		}
		run.Parameters = maps.Clone(run.Parameters)
		if s.guestOf(b.server) == nil {
			run.Env = maps.Clone(run.Env)
		}
		requests[i] = registry.BuildRequest{
			Run:           run,
			Deployable:    b.server,
			Context:       b.archive,
			ContextDigest: b.context.Digest,
			Dockerfile:    b.context.Dockerfile,
			Extend:        b.context.Extend,
		}
		if err := requests[i].Check(); err != nil {
			return err
		}
	}
	images := make([]string, len(requests))
	err := parallelImages(ctx, len(requests), func(ctx context.Context, i int) error {
		req := requests[i]
		// Do not let bufio reuse a caller's own *bufio.Writer as the
		// individual builder's line buffer.
		log := &buildLog{mu: &logMu, out: bufio.NewWriter(struct{ io.Writer }{s.log})}
		defer log.finish()
		req.Log = log
		target := s.targetOf(req.Deployable)
		if req.Extend != "" {
			_, _ = fmt.Fprintf(log, "build %s from %s, extended with %s\n", req.Deployable, req.Dockerfile, req.Extend)
		} else {
			_, _ = fmt.Fprintf(log, "build %s from %s\n", req.Deployable, req.Dockerfile)
		}
		image, err := target.Builder.Build(ctx, req)
		if err != nil {
			return fmt.Errorf("build the image of %s: %w", req.Deployable, err)
		}
		repo, digest, err := SplitImage(image)
		if err != nil {
			return fmt.Errorf("the image target %s built for %s: %w", target.Name, req.Deployable, err)
		}
		images[i] = repo + "@" + digest
		return nil
	})
	if err != nil {
		return err
	}
	for i, image := range images {
		req := requests[i]
		s.logf("built %s: %s", req.Deployable, image)
		p.images[req.Deployable] = image
		p.contexts[req.Deployable] = req.ContextDigest
		p.built = append(p.built, req.Deployable)
	}
	return nil
}

// buildsImages reports whether the environment's target, or the target of
// one of its guest providers (D63, issue #643), builds images.
func (s *session) buildsImages() bool {
	if s.target.Builder != nil {
		return true
	}
	for _, g := range s.guests {
		if g.target.Builder != nil {
			return true
		}
	}
	return false
}

func shortDigest(digest string) string {
	if len(digest) > len("sha256:")+12 {
		return digest[:len("sha256:")+12]
	}
	return digest
}

func byteSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// BuildOptions is one `stack build`.
type BuildOptions struct {
	Options

	// Sources says where the stack's build wrote each Dockerfile.
	Sources Sources

	// Deployables names the servers and jobs to build; empty builds every
	// one that has a Dockerfile.
	Deployables []string

	// Force builds a deployable whose context is the one the image the
	// manifest records was built from.
	Force bool
}

// BuildResult is what a build made.
type BuildResult struct {
	// Run names the run.
	Run string `json:"run"`

	// Images holds the image of each server and job built or unchanged,
	// by deployable: what `stack deploy --image` takes.
	Images map[string]string `json:"images"`

	// Sites holds the digest of each site's files, built and uploaded or
	// unchanged, by site: what `stack deploy --site` takes (D55).
	Sites map[string]string `json:"sites,omitempty"`

	// Bundles holds the digest of each bundle, built and published or
	// unchanged, by deployable: what `stack deploy --bundle` takes (D64).
	Bundles map[string]string `json:"bundles,omitempty"`

	// Built are the deployables built; Unchanged those whose context is
	// the one their deployed image was built from, or a site whose files
	// are the ones it serves, or a bundle that is the one it runs.
	Built     []string `json:"built,omitempty"`
	Unchanged []string `json:"unchanged,omitempty"`
}

// Build builds the images of a run's servers and jobs without deploying
// them (docs/stack-model.md, section 11.1): each one's whose context
// changed since the image the manifest records, as a deploy would build
// it. It writes no manifest, so a deploy takes the images with --image;
// the target's builder may also find an image it built for the same
// context without building it again. It builds each site and each bundle
// too, and has the target keep the files whose digest is new, which a
// deploy takes with --site and --bundle.
func Build(ctx context.Context, o BuildOptions) (*BuildResult, error) {
	s, err := open(o.Options)
	if err != nil {
		return nil, err
	}
	if !s.buildsImages() && !s.hasArtifactStore(siteArtifact) && !s.hasArtifactStore(bundleArtifact) {
		return nil, fmt.Errorf("target %s builds no images; give each server's and job's image with --image", s.target.Name)
	}
	if s.target.State == nil {
		return nil, fmt.Errorf("target %s keeps no deploy state, so environment %s does not deploy", s.target.Name, s.env.Environment)
	}
	for _, name := range o.Deployables {
		d := s.env.Deployable(name)
		if d == nil || !d.Kind.RollsOut() {
			return nil, fmt.Errorf("environment %s has no server, job or site %s", s.env.Environment, name)
		}
		if appOff(d) {
			return nil, fmt.Errorf("environment %s turns app %s off, so it runs no image to build; turn it on in the environment's settings", s.env.Environment, name)
		}
	}
	src := o.Sources
	if err := s.checkSources(&src, nil, o.Deployables); err != nil {
		return nil, err
	}
	prev, err := readManifest(ctx, s.target.State, s.run)
	if err != nil {
		return nil, err
	}
	out := &BuildResult{Run: s.run.Name(), Images: map[string]string{}}
	if s.buildsImages() {
		p, err := s.planImages(ctx, prev, nil, &src, o.Deployables, o.Force)
		defer p.cleanup()
		if err != nil {
			return nil, err
		}
		if err := s.runBuilds(ctx, p); err != nil {
			return nil, err
		}
		out.Built, out.Unchanged = p.built, p.unchanged
		for _, server := range append(slices.Clone(p.built), p.unchanged...) {
			out.Images[server] = p.images[server]
		}
	}
	if s.hasArtifactStore(siteArtifact) {
		// A site's files go up under their digest and serve nothing until
		// a deploy takes the digest with --site, or builds the same files
		// and finds them there (D55).
		sites, err := s.planArtifacts(ctx, siteArtifact, prev, nil, &src, o.Deployables)
		if err != nil {
			return nil, err
		}
		defer sites.cleanup()
		upload := slices.Clone(sites.built)
		if o.Force {
			upload = append(upload, sites.unchanged...)
		}
		for _, site := range upload {
			// A guest's site goes up through its guest target, with the
			// guest provider's credentials (D63, issue #643).
			run, err := s.runOf(ctx, site)
			if err != nil {
				return nil, err
			}
			req := registry.SitePublishRequest{Run: run, Site: site, Digest: sites.digests[site], Dir: sites.files[site].Dir, Log: s.log}
			if err := req.Check(); err != nil {
				return nil, err
			}
			s.logf("upload site %s: files %s", site, shortDigest(req.Digest))
			if err := s.targetOf(site).Sites.Publish(ctx, req); err != nil {
				return nil, fmt.Errorf("upload site %s: %w", site, err)
			}
		}
		out.Built = append(out.Built, sites.built...)
		out.Unchanged = append(out.Unchanged, sites.unchanged...)
		for site, files := range sites.files {
			if out.Sites == nil {
				out.Sites = map[string]string{}
			}
			out.Sites[site] = files.Digest
		}
	}
	if err := s.checkArtifactStores(bundleArtifact); err != nil {
		return nil, err
	}
	if s.hasArtifactStore(bundleArtifact) {
		// A bundle's files are kept under their digest and run nowhere
		// until a deploy takes the digest with --bundle, or builds the same
		// files (D64).
		bundles, err := s.planArtifacts(ctx, bundleArtifact, prev, nil, &src, o.Deployables)
		if err != nil {
			return nil, err
		}
		defer bundles.cleanup()
		if err := s.publishBundles(ctx, bundles, o.Force); err != nil {
			return nil, err
		}
		out.Built = append(out.Built, bundles.built...)
		out.Unchanged = append(out.Unchanged, bundles.unchanged...)
		for name, files := range bundles.files {
			if out.Bundles == nil {
				out.Bundles = map[string]string{}
			}
			out.Bundles[name] = files.Digest
		}
	}
	slices.Sort(out.Built)
	slices.Sort(out.Unchanged)
	return out, nil
}

// SiteFlags returns the sites' digests as `--site` values, in site order.
func (r *BuildResult) SiteFlags() []string {
	return artifactFlags(r.Sites)
}

// ImageFlags returns the images as `--image` values, in server order.
func (r *BuildResult) ImageFlags() []string {
	var out []string
	for _, server := range slices.Sorted(maps.Keys(r.Images)) {
		out = append(out, server+"="+r.Images[server])
	}
	return out
}

// describeMissing explains why servers and jobs of env have no image, each
// named with its kind.
func describeMissing(env *ir.ResolvedEnvironment, missing []string, builds bool) string {
	named := make([]string, len(missing))
	for i, name := range missing {
		named[i] = kindOf(env, name)
	}
	if builds {
		return fmt.Sprintf("no image for %s: the manifest records none and there is no Dockerfile to build one from; "+
			"run `superschematic build-all`, or pass --image <deployable>=<repository>@sha256:<digest> for each", strings.Join(named, ", "))
	}
	return fmt.Sprintf("no image for %s: the manifest records none, so pass --image <deployable>=<repository>@sha256:<digest> for each", strings.Join(named, ", "))
}
