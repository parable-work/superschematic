package schemaconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// A runtime provider an API's config lists (D159) is a directory, an npm
// name (#608) or a Go module path (D184). A directory starts with "." or
// "/", as Node.js tells a path from a package: "./providers/sms-relay",
// "../relays/sms". A Go module path has a slash and a first element with a
// dot, a host name, "example.com/acme/sms-relay", which no npm name has:
// an npm name's one slash follows its "@scope". It resolves as the go
// command resolves it in the service's directory, from the module cache
// (resolveProviderModule). Anything else is a package's npm name,
// "@scope/sms-relay" or "sms-relay", which resolves from the service's
// node_modules as Node.js resolves it: the first node_modules/<name> in
// the service's directory or one above it.

// npmName is the form of a package name npm takes for a new package: an
// optional scope, and a name of lower-case URL-safe characters.
var npmName = regexp.MustCompile(`^(@[a-z0-9-~][a-z0-9-._~]*/)?[a-z0-9-~][a-z0-9-._~]*$`)

// maxNpmName is the longest package name npm takes.
const maxNpmName = 214

// goModulePath is the form of a Go module path a config lists a provider
// by (D184): a host name of lower-case letters, digits and dashes with a
// dot in it, then one element or more of the characters the go command
// takes in a module path, none starting or ending with a dot. The go
// command checks the rest when it resolves it.
var goModulePath = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*(\.[a-z0-9-]+)+(/[A-Za-z0-9_~-]([A-Za-z0-9._~-]*[A-Za-z0-9_~-])?)+$`)

// isProviderDirectory reports whether entry names a provider by its
// directory: it starts with "." or "/".
func isProviderDirectory(entry string) bool {
	return strings.HasPrefix(entry, ".") || strings.HasPrefix(entry, "/")
}

// IsProviderModulePath reports whether entry, one of a config's
// providers, names the provider by its Go module path (D184): it is no
// directory, does not start with "@" as a scoped npm name does, and has a
// slash after a first element with a dot in it, a host name. A config's
// check refuses one whose form is no module path's.
func IsProviderModulePath(entry string) bool {
	if entry == "" || isProviderDirectory(entry) || strings.HasPrefix(entry, "@") {
		return false
	}
	host, _, ok := strings.Cut(entry, "/")
	return ok && strings.Contains(host, ".")
}

// IsProviderPackageName reports whether entry, one of a config's
// providers, names the package by its npm name rather than its directory
// or its Go module path: it starts with neither "." nor "/" (#608), and
// is no module path (IsProviderModulePath).
func IsProviderPackageName(entry string) bool {
	return entry != "" && !isProviderDirectory(entry) && !IsProviderModulePath(entry)
}

// checkProviderEntry checks one entry of a config's providers: a clean
// relative directory in slash form that starts with "./" or "../", a
// valid npm name, or a Go module path.
func checkProviderEntry(entry string) error {
	if IsProviderModulePath(entry) {
		if !goModulePath.MatchString(entry) {
			return fmt.Errorf("%q is no Go module path; a provider listed by its module path is the path its go.mod names, a host name and its elements, example.com/acme/sms-relay (D184)", entry)
		}
		return nil
	}
	if IsProviderPackageName(entry) {
		if len(entry) > maxNpmName || !npmName.MatchString(entry) {
			return fmt.Errorf("%q is no npm name; a provider is its package's npm name (@scope/name or name, lower-case), its Go module path (example.com/acme/name) or its directory, which starts with \"./\" or \"../\" (#608, D184)", entry)
		}
		return nil
	}
	clean := path.Clean(entry)
	switch {
	case path.IsAbs(entry):
		return fmt.Errorf("%q is an absolute path; a provider's directory is relative to the service's directory, so the config builds in any checkout", entry)
	case strings.Contains(entry, `\`):
		return fmt.Errorf("%q is no path in slash form", entry)
	case clean != entry && "./"+clean != entry:
		return fmt.Errorf("%q is no clean path; write %q", entry, cleanEntry(clean))
	}
	return nil
}

// cleanEntry is the clean form of a directory entry, which starts with
// "." so that it stays a directory.
func cleanEntry(clean string) string {
	if strings.HasPrefix(clean, ".") {
		return clean
	}
	return "./" + clean
}

// ResolvedProvider is where ResolveProviderPackage found a provider an
// API's config lists and, for an npm-named provider, the dependency spec
// the enclosing package.json declares for it (#608).
type ResolvedProvider struct {
	// Dir is the provider package's directory.
	Dir string
	// Spec is the dependency spec (registry range, file:, or workspace:)
	// declared for an npm-named provider in a package.json from serviceDir
	// up to ModuleRoot, or "" when entry is a directory or no package.json
	// declares it.
	Spec string
	// SpecDir is the absolute directory of the package.json Spec came from.
	SpecDir string
	// ModuleRoot is the absolute directory containing the node_modules
	// where an npm-named provider resolved.
	ModuleRoot string
	// ModuleVersion is the version the go command selects in the
	// service's directory of a provider listed by its Go module path, whose
	// directory in the module cache Dir is (D184). It is empty for every
	// other entry, and for a module the go command finds in a directory
	// of the project's: a replace onto a directory, or a module of a
	// go.work.
	ModuleVersion string
}

// ResolveProvider returns the directory of the provider entry names, one
// of the providers the config of the service in serviceDir lists: the
// directory itself, relative to serviceDir, the first
// node_modules/<entry> in serviceDir or a directory above it for an npm
// name (#608), or the directory the go command finds the module in for a
// Go module path (D184). A package that no node_modules holds is refused,
// naming every place looked in, and so is a module the go command does
// not find. The directory is absolute when serviceDir is.
func ResolveProvider(serviceDir, entry string) (string, error) {
	resolved, err := ResolveProviderPackage(serviceDir, entry)
	if err != nil {
		return "", err
	}
	return resolved.Dir, nil
}

// ResolveProviderPackage resolves a provider entry as ResolveProvider does
// and, for an npm-named provider, also reads its dependency spec from the
// nearest enclosing package.json up to the directory whose node_modules
// holds it (#608).
func ResolveProviderPackage(serviceDir, entry string) (ResolvedProvider, error) {
	if IsProviderModulePath(entry) {
		return resolveProviderModule(serviceDir, entry)
	}
	if !IsProviderPackageName(entry) {
		return ResolvedProvider{Dir: filepath.Join(serviceDir, filepath.FromSlash(entry))}, nil
	}
	start, err := filepath.Abs(serviceDir)
	if err != nil {
		return ResolvedProvider{}, err
	}
	var looked []string
	for dir := start; ; {
		if filepath.Base(dir) != "node_modules" {
			candidate := filepath.Join(dir, "node_modules", filepath.FromSlash(entry))
			if info, err := os.Stat(candidate); err == nil && info.IsDir() {
				spec, specDir, err := readProviderDepSpec(start, dir, entry)
				if err != nil {
					return ResolvedProvider{}, err
				}
				return ResolvedProvider{
					Dir:        candidate,
					Spec:       spec,
					SpecDir:    specDir,
					ModuleRoot: dir,
				}, nil
			}
			looked = append(looked, filepath.Join(dir, "node_modules"))
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ResolvedProvider{}, fmt.Errorf("no package %s in the service's node_modules or one above it (looked in %s); install it, or list its directory, which starts with \"./\" or \"../\" (#608)", entry, strings.Join(looked, ", "))
}

// readProviderDepSpec walks from serviceDir up to moduleRoot (inclusive),
// returning the first dependency spec declared for pkg in any package.json
// along the way and the directory of that package.json.
func readProviderDepSpec(serviceDir, moduleRoot, pkg string) (string, string, error) {
	for dir := serviceDir; ; {
		manifest := filepath.Join(dir, "package.json")
		data, err := os.ReadFile(manifest)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return "", "", err
			}
		} else {
			var doc struct {
				Dependencies         map[string]string `json:"dependencies"`
				OptionalDependencies map[string]string `json:"optionalDependencies"`
				DevDependencies      map[string]string `json:"devDependencies"`
				PeerDependencies     map[string]string `json:"peerDependencies"`
			}
			if err := json.Unmarshal(data, &doc); err != nil {
				return "", "", fmt.Errorf("%s: %w", manifest, err)
			}
			for _, table := range []map[string]string{
				doc.Dependencies,
				doc.OptionalDependencies,
				doc.DevDependencies,
				doc.PeerDependencies,
			} {
				if spec := strings.TrimSpace(table[pkg]); spec != "" {
					return spec, dir, nil
				}
			}
		}
		if dir == moduleRoot {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", "", nil
}
