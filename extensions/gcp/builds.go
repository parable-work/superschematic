package gcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"time"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Image builds (docs/stack-model.md, sections 7.2 and 11.2). The deploy
// hands the target each server's build context, a gzipped tarball of the
// repository root as the server's Dockerfile.dockerignore cuts it down,
// named by its digest. The builder uploads it to the state bucket and runs
// a Cloud Build build of the server's Dockerfile from it, as the stack's
// `builder` account, which pushes the image to the stack's Artifact
// Registry repository under the tag `context-<digest>`. A context whose
// tag already exists is not built again: the deploy that built it may have
// failed before it recorded the image, or `stack build` built it.

// buildTimeout bounds one build: a server's image compiles superscalar's
// Rust archive before its Go binary.
const buildTimeout = time.Hour

// buildPrefix is where the build contexts sit in the state bucket.
const buildPrefix = "superschematic/builds/"

// imageRepository is the Artifact Registry repository path of an image of
// the stack, in the repository bootstrap creates, named after the stack
// (section 7.3): `<region>-docker.pkg.dev/<project>/<stack>/<image>`. The
// Cloud Run platform writes a server's into the graph.
func imageRepository(v values, stack, image string) string {
	return v.region + "-docker.pkg.dev/" + v.project + "/" + kebab(stack) + "/" + kebab(image)
}

// accountEmail is the email of one of the stack's bootstrap accounts.
func accountEmail(v values, stack, role string) string {
	return accountID(stack, role) + "@" + v.project + ".iam.gserviceaccount.com"
}

// digestPattern is an image digest.
var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ImageLocation names the build's GCS context location and Artifact
// Registry repository. Stack and Name use the target's spelling. An empty
// ServiceAccount leaves account selection to Cloud Build.
type ImageLocation struct {
	Provider, Project, Region   string
	Bucket, Prefix, Stack, Name string
	Repository, ServiceAccount  string
}

func imageLocation(env *ir.ResolvedEnvironment, name string) (ImageLocation, error) {
	v, err := envValues(env)
	if err != nil {
		return ImageLocation{}, err
	}
	return ImageLocation{Provider: Name, Project: v.project, Region: v.region,
		Bucket: stateBucket(v.project), Stack: kebab(env.Stack), Name: kebab(name),
		Repository: imageRepository(v, env.Stack, name), ServiceAccount: accountEmail(v, env.Stack, "builder"),
	}, nil
}

// ImageBuilder builds each deployable in its target's location.
func (e Extension) ImageBuilder(locate func(*ir.ResolvedEnvironment, string) (ImageLocation, error)) registry.ImageBuilder {
	return imageBuilder{ext: e, locate: locate}
}

type imageBuilder struct {
	ext    Extension
	locate func(*ir.ResolvedEnvironment, string) (ImageLocation, error)
}

func (b imageBuilder) Build(ctx context.Context, req registry.BuildRequest) (string, error) {
	if err := req.Check(); err != nil {
		return "", err
	}
	loc, err := b.locate(req.Run.Environment, req.Deployable)
	if err != nil {
		return "", err
	}
	hex := strings.TrimPrefix(req.ContextDigest, "sha256:")
	return b.ext.BuildImage(ctx, loc, ImageBuild{
		Tag: "context-" + hex, ContextKey: hex, Dockerfile: req.Dockerfile, Extend: req.Extend, Log: req.Log,
		Archive: func() ([]byte, error) { return os.ReadFile(req.Context) },
	})
}

// ImageBuild describes a deployable's or migration runner's tagged build.
// Archive is evaluated only for a cache miss.
type ImageBuild struct {
	Tag, ContextKey, Dockerfile, Extend string
	Archive                             func() ([]byte, error)
	Log                                 io.Writer
}

// BuildImage reuses an existing tag, or uploads the archive to the target
// bucket, runs Cloud Build and returns the resulting immutable image.
func (e Extension) BuildImage(ctx context.Context, loc ImageLocation, build ImageBuild) (string, error) {
	cloud := e.cloud()
	log := build.Log
	if log == nil {
		log = io.Discard
	}
	logf := func(format string, args ...any) { _, _ = fmt.Fprintf(log, "  "+format+"\n", args...) }
	image := loc.Repository + ":" + build.Tag
	switch digest, err := cloud.ImageDigest(ctx, image); {
	case err == nil:
		logf("%s exists: %s", image, digest)
		return loc.Repository + "@" + digest, nil
	case !errors.Is(err, fs.ErrNotExist):
		return "", err
	}
	archive, err := build.Archive()
	if err != nil {
		return "", err
	}
	object := prefixedObject(loc.Prefix, buildPrefix+loc.Stack+"/"+loc.Name+"/"+build.ContextKey+".tar.gz")
	if err := cloud.WriteObject(ctx, loc.Bucket, object, archive); err != nil {
		return "", err
	}
	logf("build %s with Cloud Build from gs://%s/%s", image, loc.Bucket, object)
	result, err := cloud.RunBuild(ctx, loc.Project, loc.Region, BuildSpec{
		Bucket: loc.Bucket, Object: object, Dockerfile: build.Dockerfile, Extend: build.Extend,
		Image: image, ServiceAccount: loc.ServiceAccount, Timeout: buildTimeout,
	})
	if err != nil {
		return "", err
	}
	if !digestPattern.MatchString(result.Digest) {
		return "", fmt.Errorf("%s: build %s pushed %s with digest %q", loc.Provider, result.ID, image, result.Digest)
	}
	logf("built %s: %s (logs: %s)", image, result.Digest, result.LogURL)
	return loc.Repository + "@" + result.Digest, nil
}
