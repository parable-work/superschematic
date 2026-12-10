package local

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The buckets of an environment kept in directories (#1088): a bucket a
// settings platform places on DirectoryPlatform is a directory under the
// environment's state directory, `buckets/<bucket>`, beside its SQLite
// files, so it is the machine's and never the output root's. No container
// runs it: the provisioner creates the directory, and each process opens
// it with its runtime's local bucket provider, which keeps an object as a
// file. Destroy leaves it for the next run, as it leaves the containers'
// data; Purge removes it. A directory signs no URL, since no HTTP endpoint
// serves it.

// BucketsDir is the directory, under the environment's state directory,
// that holds the directory of each bucket on DirectoryPlatform.
const BucketsDir = "buckets"

// BucketDir returns the directory of a bucket named name, relative to the
// environment's state directory: `buckets/<bucket>`.
func BucketDir(name string) string { return path.Join(BucketsDir, name) }

// LocalProvider is the provider a directory's connection names, the
// runtimes' `<field>_PROVIDER` for a bucket on a local directory.
const LocalProvider = "local"

// directoryID is the ID of a bucket deployable's directory node.
func directoryID(deployable string) string { return deployable + ".directory" }

// lowerDirectory lowers a bucket deployable to a directory under the
// environment's state directory. Its root output is the directory's
// absolute path, which only the provisioner knows, since the state
// directory is the machine's.
func lowerDirectory(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	name, _ := d.ResourceName.(string)
	if !bucketNamePattern.MatchString(name) {
		return registry.Lowered{}, fmt.Errorf("the bucket of %s would be named %q; a bucket's name is 3 to 63 lower-case letters, digits, hyphens and underscores, starting and ending with a letter or a digit", d.Name, name)
	}
	service := d.Name
	if len(d.Services) == 1 {
		service = d.Services[0].Name
	}
	return registry.Lowered{Resources: []*ir.Resource{{
		ID:   directoryID(d.Name),
		Type: TypeDirectory,
		Properties: map[string]any{
			"name":    name,
			"service": service,
			"dir":     BucketDir(name),
		},
	}}}, nil
}

// connectDirectory derives a connection to the bucket's directory on the
// runtimes' local provider: its name and a reference to its node's root
// output, which the provisioner resolves when it starts the process. The
// edge needs no resource: a directory checks no caller.
func connectDirectory(ctx registry.ConnectorContext) (registry.Connected, error) {
	return registry.Connected{Value: ir.BucketConnection{
		Name:     ctx.To.ResourceName,
		Provider: LocalProvider,
		Root:     ir.Output{Resource: directoryID(ctx.To.Name), Name: "root"},
	}}, nil
}

// Directory is a directory node: the directory of a bucket on
// DirectoryPlatform, at Dir under the environment's state directory.
type Directory struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Service string `json:"service"`
	Dir     string `json:"dir"`
}

// path is the directory's absolute path under the state directory dir.
func (b *Directory) path(dir string) string {
	return filepath.Join(dir, filepath.FromSlash(b.Dir))
}

// directoryOf reads a directory node.
func directoryOf(res *ir.Resource) (*Directory, error) {
	b := &Directory{ID: res.ID}
	var ok bool
	if b.Name, ok = res.Properties["name"].(string); !ok || !bucketNamePattern.MatchString(b.Name) {
		return nil, fmt.Errorf("its name is not a bucket's name")
	}
	if b.Service, ok = res.Properties["service"].(string); !ok || b.Service == "" {
		return nil, fmt.Errorf("its service is not a string")
	}
	// The directory stays under the state directory's buckets: a path that
	// climbs out of it would reach the rest of the machine.
	if b.Dir, ok = res.Properties["dir"].(string); !ok || b.Dir != BucketDir(b.Name) {
		return nil, fmt.Errorf("its dir is not %s", BucketDir(b.Name))
	}
	return b, nil
}

// directory returns the directory node id, or nil.
func (p *Program) directory(id string) *Directory {
	for _, b := range p.Directories {
		if b.ID == id {
			return b
		}
	}
	return nil
}

// directoryOutputs adds each directory's outputs, its name and its
// absolute path under the state directory dir.
func (prog *Program) directoryOutputs(dir string, out map[string]map[string]any) {
	for _, b := range prog.Directories {
		out[b.ID] = map[string]any{"name": b.Name, "root": b.path(dir)}
	}
}

// ensureDirectory creates the directory at path, and those above it, when
// it is missing, and reports whether it did.
func ensureDirectory(path string) (bool, error) {
	if info, err := os.Stat(path); err == nil {
		if !info.IsDir() {
			return false, fmt.Errorf("%s is not a directory", path)
		}
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return true, os.MkdirAll(path, 0o700)
}

// removeDirectory removes the directory at path with every object in it,
// and reports whether it was there.
func removeDirectory(path string) (bool, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return true, os.RemoveAll(path)
}

// checkDirectoriesRuntime refuses a directory under the workerd runtime,
// whose Workers have no file system to open one in.
func checkDirectoriesRuntime(env *ir.ResolvedEnvironment, rt string, prog *Program) error {
	if rt != RuntimeWorkerd || len(prog.Directories) == 0 {
		return nil
	}
	names := make([]string, len(prog.Directories))
	for i, b := range prog.Directories {
		names[i] = b.Service
	}
	slices.Sort(names)
	return fmt.Errorf("local: environment %s keeps bucket %s in a directory (%s), but it runs on the workerd runtime, whose Workers open no directory; place the bucket on %s, or run the environment on bun", env.Environment, names[0], DirectoryPlatform, BucketPlatform)
}

// RustFeatures are the features of the HTTP runtime a Rust process's crate
// is built with beyond its defaults, by the connections its bindings
// derive: bucket-local when a bucket of it is on a directory (#1088). The
// crate of a process with a bucket forwards the runtime's bucket features
// as its own. A deployable in another language has none.
func RustFeatures(d ir.ResolvedDeployable) ([]string, error) {
	if d.Language != registry.APILanguageRust {
		return nil, nil
	}
	var out []string
	for _, b := range d.Bindings {
		if b.Source != ir.BindingDerived {
			continue
		}
		vars, err := ir.DerivedVariables(b.Field, b.Value)
		if err != nil {
			return nil, fmt.Errorf("binding %s: %w", b.Field, err)
		}
		for _, v := range vars {
			if v.Name == ir.DerivedVariableName(b.Field, "provider") && v.Value == LocalProvider && !slices.Contains(out, "bucket-local") {
				out = append(out, "bucket-local")
			}
		}
	}
	return out, nil
}
