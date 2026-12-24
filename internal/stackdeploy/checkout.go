package stackdeploy

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// superscalarDir is where scripts/superscalar-dep.sh puts superscalar in a
// superschematic checkout: its sources with --checkout and with no flag,
// its prebuilt bindings alone with --prebuilt.
const superscalarDir = "third_party/superscalar/"

// MissingSources is what the images of an environment build from that the
// checkout lacks. An image compiles superscalar for its own platform, from
// sources a checkout staged with `scripts/superscalar-dep.sh --prebuilt`
// does not have.
type MissingSources struct {
	// Deployables are what cannot be built, by name.
	Deployables []string `json:"deployables"`

	// Paths are the sources missing, relative to the build context.
	Paths []string `json:"paths"`

	// Fix is the command that checks them out, run in the build context.
	Fix string `json:"fix"`
}

// MissingSourcesError refuses a deploy or a build whose images cannot be
// built from the checkout.
type MissingSourcesError struct{ Missing *MissingSources }

func (e *MissingSourcesError) Error() string {
	return fmt.Sprintf("the checkout has no superscalar sources, which the images of %s build from (a checkout staged with --prebuilt holds superscalar's bindings alone): it lacks %s; run `%s`, or give each image with --image",
		strings.Join(e.Missing.Deployables, ", "), strings.Join(e.Missing.Paths, ", "), e.Missing.Fix)
}

// missingSources returns what the images of deployables lack in the
// checkout, or nil when they lack nothing: the paths of superscalar that
// the ignore file beside each one's Dockerfile takes in by name, as a
// generated one names every path its Dockerfile builds from. A stage that
// takes a release's prebuilt archive or module copies no sources, so it
// names none. A deployable with no Dockerfile yet has nothing to check.
func (s Sources) missingSources(stack string, deployables []*ir.ResolvedDeployable) (*MissingSources, error) {
	if s.Prepared != nil {
		return nil, nil // its contexts were checked as they were written
	}
	out := &MissingSources{}
	for _, d := range deployables {
		if !runsImage(d) {
			continue
		}
		data, err := os.ReadFile(s.Dockerfile(stack, d.Name) + ".dockerignore")
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		patterns, err := readIgnoreFile(data)
		if err != nil {
			return nil, fmt.Errorf("%s %s: its Dockerfile.dockerignore: %w", d.Kind, d.Name, err)
		}
		lacks := false
		for _, p := range patterns {
			name, taken := strings.CutPrefix(p, "!")
			at := strings.Index("/"+name, "/"+superscalarDir)
			if !taken || at < 0 || strings.ContainsAny(name, `*?[\`) {
				continue
			}
			if _, err := os.Stat(filepath.Join(s.RepositoryRoot, filepath.FromSlash(name))); err == nil {
				continue
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			lacks = true
			if !slices.Contains(out.Paths, name) {
				out.Paths = append(out.Paths, name)
			}
			out.Fix = name[:at] + "scripts/superscalar-dep.sh --checkout"
		}
		if lacks {
			out.Deployables = append(out.Deployables, d.Name)
		}
	}
	if len(out.Paths) == 0 {
		return nil, nil
	}
	slices.Sort(out.Deployables)
	slices.Sort(out.Paths)
	return out, nil
}

// missingSources returns what the images src builds for the run lack in
// the checkout: of the deployables in only, or of every one when only is
// empty, but those given names an image for and those whose target builds
// no image.
func (s *session) missingSources(src *Sources, given map[string]string, only []string) (*MissingSources, error) {
	if src == nil {
		return nil, nil
	}
	var built []*ir.ResolvedDeployable
	for _, d := range s.env.Deployables {
		_, named := given[d.Name]
		if named || s.targetOf(d.Name).Builder == nil || len(only) > 0 && !slices.Contains(only, d.Name) {
			continue
		}
		built = append(built, d)
	}
	return src.missingSources(s.env.Stack, built)
}

// checkSources refuses what missingSources returns.
func (s *session) checkSources(src *Sources, given map[string]string, only []string) error {
	missing, err := s.missingSources(src, given, only)
	if err != nil {
		return err
	}
	if missing != nil {
		return &MissingSourcesError{Missing: missing}
	}
	return nil
}
