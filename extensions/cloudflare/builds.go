package cloudflare

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Cloudflare Containers image builder (`TargetSpec.Builder`).
//
// Builds a deployable's OCI image from its build context using `docker`,
// optionally wraps the image with an `in-container` private network companion
// binary (such as `superschematic-net-tailscale --exec -- <original cmd>`),
// authenticates to `registry.cloudflare.com` with short-lived credentials from
// Cloudflare's REST API, pushes the image, ensures the Cloudflare Container
// Application references the pushed digest, and returns `<repo>@sha256:<digest>`.

const (
	containerRegistryHost   = "registry.cloudflare.com"
	companionBinaryDestPath = "/usr/local/bin/superschematic-net"
	companionBinarySrcPath  = "/superschematic-net-tailscale"
)

var containerDigestPattern = regexp.MustCompile(`sha256:[0-9a-f]{64}`)

type containerBuilder struct{ ext Extension }

var _ registry.ImageBuilder = containerBuilder{}

// Build builds and pushes a Cloudflare Container image and returns its
// immutable digest reference (`<repo>@sha256:<digest>`).
func (b containerBuilder) Build(ctx context.Context, req registry.BuildRequest) (string, error) {
	if err := req.Check(); err != nil {
		return "", err
	}
	env := req.Run.Environment
	v, err := envValues(env)
	if err != nil {
		return "", err
	}
	d := env.Deployable(req.Deployable)
	if d == nil {
		return "", fmt.Errorf("cloudflare: deployable %s is not in environment %s", req.Deployable, env.Environment)
	}
	if d.Platform != Container && d.Platform != ContainerWorker && d.Platform != ContainerApp {
		return "", fmt.Errorf("cloudflare: deployable %s runs on %s, not a container platform", d.Name, d.Platform)
	}
	log := req.Log
	if log == nil {
		log = io.Discard
	}
	logf := func(format string, args ...any) { _, _ = fmt.Fprintf(log, "  "+format+"\n", args...) }

	b.ext = b.ext.forRun(req.Run)
	cloud, err := b.ext.cloud()
	if err != nil {
		return "", err
	}

	tmpDir, err := os.MkdirTemp("", "superschematic-cf-build-*")
	if err != nil {
		return "", fmt.Errorf("cloudflare: create build temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	ctxDir := filepath.Join(tmpDir, "context")
	if err := unpackTarGz(req.Context, ctxDir); err != nil {
		return "", fmt.Errorf("cloudflare: unpack build context: %w", err)
	}

	hexDigest := strings.TrimPrefix(req.ContextDigest, "sha256:")
	repo := ContainerImageRepo(v.accountID, env.Stack, d.Name)
	tag := "context-" + hexDigest
	fullRef := repo + ":" + tag
	baseRef := fullRef
	if d.Platform == Container || d.Platform == ContainerWorker || d.Platform == ContainerApp {
		if inContainerAttachment(d) != nil {
			baseRef = repo + ":base-" + hexDigest
		}
	}

	// 1. Build the base application image (and optional project Extend Dockerfile).
	dockerfilePath := filepath.Join(ctxDir, filepath.FromSlash(req.Dockerfile))
	buildTarget := baseRef
	if req.Extend != "" {
		buildTarget = repo + ":generated-" + hexDigest
	}
	logf("build container image %s from %s", buildTarget, req.Dockerfile)
	if err := b.runDocker(ctx, log, nil, "build", "--platform", "linux/amd64", "-f", dockerfilePath, "-t", buildTarget, ctxDir); err != nil {
		return "", fmt.Errorf("cloudflare: docker build %s: %w", d.Name, err)
	}
	if req.Extend != "" {
		extendPath := filepath.Join(ctxDir, filepath.FromSlash(req.Extend))
		logf("extend container image %s with %s", baseRef, req.Extend)
		if err := b.runDocker(ctx, log, nil, "build", "--platform", "linux/amd64", "--build-arg", "BASE_IMAGE="+buildTarget, "-f", extendPath, "-t", baseRef, ctxDir); err != nil {
			return "", fmt.Errorf("cloudflare: docker build extend %s: %w", d.Name, err)
		}
	}

	// 2. If attached to an in-container private network, wrap with the companion binary.
	if att := inContainerAttachment(d); att != nil {
		baseCmd, err := b.inspectCommand(ctx, baseRef)
		if err != nil {
			return "", fmt.Errorf("cloudflare: inspect base image %s: %w", baseRef, err)
		}
		wrapperText, err := WrapNetworkDockerfile(baseRef, att.Runtime.Image, companionBinarySrcPath, companionBinaryDestPath, baseCmd)
		if err != nil {
			return "", err
		}
		wrapperDir := filepath.Join(tmpDir, "wrapper")
		if err := os.MkdirAll(wrapperDir, 0o755); err != nil {
			return "", err
		}
		wrapperFile := filepath.Join(wrapperDir, "Dockerfile")
		if err := os.WriteFile(wrapperFile, []byte(wrapperText), 0o600); err != nil {
			return "", err
		}
		logf("wrap %s with network companion %s", fullRef, att.Runtime.Image)
		if err := b.runDocker(ctx, log, nil, "build", "--platform", "linux/amd64", "-f", wrapperFile, "-t", fullRef, wrapperDir); err != nil {
			return "", fmt.Errorf("cloudflare: docker build network wrapper for %s: %w", d.Name, err)
		}
	}

	digest, err := b.push(ctx, cloud, v.accountID, fullRef, log)
	if err != nil {
		return "", err
	}
	pinnedRef := repo + "@" + digest

	// Sync the Container Application record with Cloudflare Containers API.
	appSpec := containerAppSpec(env, d, pinnedRef)
	if _, err := cloud.EnsureContainerApplication(ctx, v.accountID, appSpec); err != nil {
		return "", fmt.Errorf("cloudflare: ensure container application %s: %w", appSpec.Name, err)
	}
	logf("pushed %s", pinnedRef)
	return pinnedRef, nil
}

// Docker stores a single login per registry in the user's configured
// credential store. Builds can run together, but a login for another
// account must not replace this one's credentials before the push finishes.
// Obtain short-lived credentials only after taking the slot.
var dockerPush = make(chan struct{}, 1)

func (b containerBuilder) push(ctx context.Context, cloud Cloud, accountID, fullRef string, log io.Writer) (string, error) {
	select {
	case dockerPush <- struct{}{}:
		defer func() { <-dockerPush }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	creds, err := cloud.ContainerRegistryCredentials(ctx, accountID)
	if err != nil {
		return "", fmt.Errorf("cloudflare: registry credentials: %w", err)
	}
	registryHost := creds.Registry
	if registryHost == "" {
		registryHost = containerRegistryHost
	}
	if err := b.runDocker(ctx, io.Discard, strings.NewReader(creds.Password), "login", "--username", creds.Username, "--password-stdin", registryHost); err != nil {
		return "", fmt.Errorf("cloudflare: docker login %s: %w", registryHost, err)
	}

	_, _ = fmt.Fprintf(log, "  push container image %s\n", fullRef)
	var pushOut bytes.Buffer
	if err := b.runDocker(ctx, io.MultiWriter(log, &pushOut), nil, "push", fullRef); err != nil {
		return "", fmt.Errorf("cloudflare: docker push %s: %w", fullRef, err)
	}

	digest := containerDigestPattern.FindString(pushOut.String())
	if digest == "" {
		var inspectOut bytes.Buffer
		if err := b.runDocker(ctx, &inspectOut, nil, "inspect", "--format", "{{index .RepoDigests 0}}", fullRef); err == nil {
			digest = containerDigestPattern.FindString(inspectOut.String())
		}
	}
	if digest == "" {
		return "", fmt.Errorf("cloudflare: docker push %s did not report an image digest", fullRef)
	}
	return digest, nil
}

func (b containerBuilder) runDocker(ctx context.Context, out io.Writer, stdin io.Reader, args ...string) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout = out
	cmd.Stderr = out
	if stdin != nil {
		cmd.Stdin = stdin
	}
	if b.ext.Exec != nil {
		return b.ext.Exec(cmd)
	}
	return cmd.Run()
}

func (b containerBuilder) inspectCommand(ctx context.Context, image string) ([]string, error) {
	var buf bytes.Buffer
	if err := b.runDocker(ctx, &buf, nil, "inspect", "--format", "{{json .Config}}", image); err != nil {
		return nil, err
	}
	var cfg struct {
		Entrypoint []string `json:"Entrypoint"`
		Cmd        []string `json:"Cmd"`
	}
	if raw := strings.TrimSpace(buf.String()); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			return nil, fmt.Errorf("decode docker inspect config: %w", err)
		}
	}
	combined := append(append([]string{}, cfg.Entrypoint...), cfg.Cmd...)
	return combined, nil
}

// imageReferencePattern is a container image reference a Dockerfile's
// FROM holds as it is: a registry host with an optional port, or a first
// path component, then lowercase path components, an optional tag and an
// optional sha256 digest, the grammar Docker reads a reference by.
var imageReferencePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*(:[0-9]+)?(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(@sha256:[0-9a-f]{64})?$`)

// imagePathPattern is an absolute path in an image that a COPY holds as it
// is: no space, quote, line break or glob character.
var imagePathPattern = regexp.MustCompile(`^/[A-Za-z0-9._/@+~-]+$`)

// WrapNetworkDockerfile generates a deterministic multi-stage wrapper
// Dockerfile that copies the private network companion binary into the app
// image and launches the original command under `<companion> --exec --`.
// The images are written into FROM lines and the paths into a COPY as they
// are, so an image that is no image reference, which a network's
// sidecarImage value may name, or a path with more than a path's
// characters is refused rather than written (#1223).
func WrapNetworkDockerfile(baseImage, companionImage, srcPath, dstPath string, baseCmd []string) (string, error) {
	for _, image := range []string{companionImage, baseImage} {
		if !imageReferencePattern.MatchString(image) {
			return "", fmt.Errorf("cloudflare: the image %q is not an image reference a Dockerfile holds as it is: name it as registry/path:tag or registry/path@sha256:digest", image)
		}
	}
	for _, path := range []string{srcPath, dstPath} {
		if !imagePathPattern.MatchString(path) {
			return "", fmt.Errorf("cloudflare: the path %q is not one a Dockerfile's COPY holds as it is: an absolute path of letters, digits and . _ / @ + ~ -", path)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "FROM %s AS superschematic_net\n", companionImage)
	fmt.Fprintf(&b, "FROM %s\n", baseImage)
	fmt.Fprintf(&b, "COPY --from=superschematic_net %s %s\n", srcPath, dstPath)
	entryJSON, _ := json.Marshal([]string{dstPath, "--exec", "--"})
	fmt.Fprintf(&b, "ENTRYPOINT %s\n", string(entryJSON))
	if len(baseCmd) > 0 {
		cmdJSON, _ := json.Marshal(baseCmd)
		fmt.Fprintf(&b, "CMD %s\n", string(cmdJSON))
	}
	return b.String(), nil
}

func inContainerAttachment(d *ir.ResolvedDeployable) *ir.ResolvedNetworkAttachment {
	for _, att := range d.Networks {
		if att.Mode == ir.NetworkModeInContainer && att.Runtime != nil && att.Runtime.Image != "" {
			return att
		}
	}
	return nil
}

func containerAppSpec(env *ir.ResolvedEnvironment, d *ir.ResolvedDeployable, imageRef string) ContainerAppSpec {
	name := literalText(d.ResourceName)
	if name == "" {
		name = kebab(env.Stack + "-" + env.Environment + "-" + d.Name)
	}
	maxInstances := defaultContainerMaxInstances
	if m, ok := wholeNumber(d.Settings["maxInstances"]); ok && m > 0 {
		maxInstances = int(m)
	}
	if minInst, ok := wholeNumber(d.Settings["minInstances"]); ok && int(minInst) > maxInstances {
		maxInstances = int(minInst)
	}
	return ContainerAppSpec{
		Name:         name,
		Image:        imageRef,
		InstanceType: settingString(d.Settings, "instanceType", defaultContainerInstanceType),
		MaxInstances: maxInstances,
		ClassName:    ContainerClassName,
	}
}

func unpackTarGz(archivePath, destDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	cleanDest := filepath.Clean(destDir) + string(filepath.Separator)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		target := filepath.Join(destDir, filepath.FromSlash(hdr.Name))
		if !strings.HasPrefix(filepath.Clean(target)+string(filepath.Separator), cleanDest) && filepath.Clean(target) != filepath.Clean(destDir) {
			return fmt.Errorf("archive entry %q escapes destination", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(hdr.Mode)&0o777)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				_ = out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		}
	}
}
