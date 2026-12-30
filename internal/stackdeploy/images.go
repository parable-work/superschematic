package stackdeploy

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
)

// Images enter a deploy as parameters of the run: the image of each server
// and job it rolls out, by digest (`--image shop-api=<repository>@sha256:...`).
// A deployable with an image the run names none for is built from the
// Dockerfile the stack's build wrote, or keeps the one the deploy manifest
// records. A job has an image as a server does (D52).
//
// A platform writes a deployable's image into the graph as its repository
// path, with no tag or digest (docs/stack-model.md, section 7.2), and the
// deploy pins it: every string property of the deployable's own nodes equal
// to the repository becomes `<repository>@<digest>`. The rendered program
// then names each image by digest, so a deploy rolls out exactly what it
// was given.

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ParseImages reads `--image` values, `<deployable>=<image>`, into a map
// from a server or a job to its image. An image is
// `<repository>[:<tag>]@sha256:<digest>`; the tag is dropped, since the
// digest names the image.
func ParseImages(values []string) (map[string]string, error) {
	images := map[string]string{}
	for _, value := range values {
		server, image, ok := strings.Cut(value, "=")
		if !ok || server == "" || image == "" {
			return nil, fmt.Errorf("--image %q: want <deployable>=<repository>@sha256:<digest>", value)
		}
		repo, digest, err := SplitImage(image)
		if err != nil {
			return nil, fmt.Errorf("--image %s: %w", server, err)
		}
		if _, dup := images[server]; dup {
			return nil, fmt.Errorf("--image names %s twice", server)
		}
		images[server] = repo + "@" + digest
	}
	return images, nil
}

// SplitImage splits an image reference by digest into its repository,
// without a tag, and its digest.
func SplitImage(image string) (repository, digest string, err error) {
	repository, digest, ok := strings.Cut(image, "@")
	if !ok || !digestPattern.MatchString(digest) {
		return "", "", fmt.Errorf("image %q is not pinned by digest: want <repository>@sha256:<64 hex digits>", image)
	}
	if slash := strings.LastIndex(repository, "/"); strings.Contains(repository[slash+1:], ":") {
		repository = repository[:slash+1+strings.Index(repository[slash+1:], ":")]
	}
	if repository == "" || strings.ContainsAny(repository, " \t\n") {
		return "", "", fmt.Errorf("image %q has no repository", image)
	}
	return repository, digest, nil
}

// runsImage reports whether the environment runs d's image, so that a
// deploy needs, builds and pins one: d has an image (HasImage) and is not
// an app the environment turns off (D78) or a deployable disabled via settings.
// Such a deployable lowers to no node that holds an image; the manifest keeps
// the image it last ran, for when it is turned on again.
func runsImage(d *ir.ResolvedDeployable) bool {
	return d.HasImage() && !appOff(d) && !deployableDisabled(d)
}

// appOff reports whether d is an app the environment turns off (D78).
func appOff(d *ir.ResolvedDeployable) bool {
	return d.Kind == ir.DeployableApp && d.App != nil && !d.App.Enabled
}

// deployableDisabled reports whether d is disabled in its environment settings.
func deployableDisabled(d *ir.ResolvedDeployable) bool {
	if d == nil || d.Settings == nil {
		return false
	}
	disabled, _ := d.Settings["disabled"].(bool)
	return disabled
}

// checkImages refuses an image for a deployable env does not have or that
// has no image, a database or a server whose platform builds a bundle
// (D64), an app the environment turns off, or a deployable disabled in its
// settings, and returns the servers, jobs, workers and apps that run an image
// images names none for, sorted by name.
func checkImages(env *ir.ResolvedEnvironment, images map[string]string) (missing []string, err error) {
	var withImages []string
	for _, d := range env.Deployables {
		if runsImage(d) {
			withImages = append(withImages, d.Name)
			if _, ok := images[d.Name]; !ok {
				missing = append(missing, d.Name)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(images)) {
		d := env.Deployable(name)
		switch {
		case d == nil || !d.HasImage():
			return nil, fmt.Errorf("--image names %s, which is no server or job of environment %s that runs an image (its servers and jobs that do: %s)", name, env.Environment, strings.Join(withImages, ", "))
		case appOff(d):
			return nil, fmt.Errorf("--image names app %s, which environment %s turns off, so it runs no image; turn it on in the environment's settings, or leave its image out", name, env.Environment)
		case deployableDisabled(d):
			return nil, fmt.Errorf("--image names %s %s, which environment %s disables, so it runs no image; enable it in the environment's settings, or leave its image out", d.Kind, name, env.Environment)
		}
	}
	return missing, nil
}

// kindOf names a deployable of env with its kind, as an error quotes it:
// "server Orders", "job shop-orders-ship-orders".
func kindOf(env *ir.ResolvedEnvironment, name string) string {
	if d := env.Deployable(name); d != nil {
		return string(d.Kind) + " " + name
	}
	return name
}

// PinImages returns a copy of env in which each server's and job's image,
// by its repository, is pinned to the digest images names for it. It
// refuses an image whose repository no property of the deployable's own
// nodes holds. It skips an app the environment turns off (D78), whose
// nodes hold no image: the image the manifest keeps for it pins nothing.
func PinImages(env *ir.ResolvedEnvironment, images map[string]string) (*ir.ResolvedEnvironment, error) {
	pinned, err := copyEnvironment(env)
	if err != nil {
		return nil, err
	}
	for _, server := range slices.Sorted(maps.Keys(images)) {
		d := env.Deployable(server)
		if d != nil && appOff(d) {
			continue
		}
		image := images[server]
		repo, digest, err := SplitImage(image)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", kindOf(env, server), err)
		}
		ref := repo + "@" + digest
		matchOld := repo
		if d != nil && d.Prebuilt != nil && d.Prebuilt.Image != "" {
			matchOld = d.Prebuilt.Image
		}
		count := 0
		for _, res := range pinned.Resources.Resources {
			if res.Inherited || res.ExternalStack != "" || !slices.Contains(res.Owners, server) {
				continue
			}
			props, n := replaceString(map[string]any(res.Properties), matchOld, ref)
			if n == 0 && matchOld != repo {
				props, n = replaceString(props.(map[string]any), repo, ref)
			}
			res.Properties = props.(map[string]any)
			count += n
		}
		if count == 0 {
			kind := kindOf(env, server)
			return nil, fmt.Errorf("%s: no property of its nodes holds the image repository %s; "+
				"its platform writes the %s's image as a repository path, and --image gives that path with a digest", kind, repo, strings.Fields(kind)[0])
		}
	}
	return pinned, nil
}

// replaceString replaces every string in v equal to old with new, a part
// of a concatenation among them, as the gcp target writes the image into
// OTEL_RESOURCE_ATTRIBUTES (D67, amended), and returns how many it
// replaced.
func replaceString(v any, old, new string) (any, int) {
	switch v := v.(type) {
	case string:
		if v == old {
			return new, 1
		}
	case ir.Concat:
		n := 0
		for i, inner := range v {
			if s, ok := inner.(string); ok && s == old {
				v[i] = new
				n++
			}
		}
		return v, n
	case map[string]any:
		n := 0
		for key, inner := range v {
			replaced, count := replaceString(inner, old, new)
			v[key] = replaced
			n += count
		}
		return v, n
	case []any:
		n := 0
		for i, inner := range v {
			replaced, count := replaceString(inner, old, new)
			v[i] = replaced
			n += count
		}
		return v, n
	}
	return v, 0
}

// copyEnvironment returns a deep copy of env, through its JSON form.
func copyEnvironment(env *ir.ResolvedEnvironment) (*ir.ResolvedEnvironment, error) {
	data, err := stack.Marshal(env)
	if err != nil {
		return nil, err
	}
	return stack.Unmarshal(data)
}
