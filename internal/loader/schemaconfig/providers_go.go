package schemaconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/parable-work/superschematic/procexec"
)

// A runtime provider listed by its Go module path (D184) resolves as the
// go command resolves the module in the service's directory: the version
// the go.mod there or above it (or a go.work) selects, from the module
// cache, which `go mod download` fills, as `npm install` fills a
// node_modules. The load reaches no network: the go command runs with
// GOPROXY=off and -mod=readonly, so a module it has not downloaded is
// refused, naming the command that downloads it. A module that a replace
// or a go.work puts in a directory of the project's resolves to that
// directory, as a provider listed by its directory does.

// goListedModule is what `go list -m -json` prints of a module.
type goListedModule struct {
	Path    string
	Version string
	Dir     string
	Main    bool
	Replace *goListedModule
	Error   *struct{ Err string }
}

// listGoModule runs `go list -m -json` for the module path in dir. A test
// swaps it.
var listGoModule = func(dir, path string) (goListedModule, error) {
	cmd := exec.Command("go", "list", "-m", "-json", "-mod=readonly", path)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOPROXY=off")
	stdout, err := procexec.Output(cmd)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return goListedModule{}, fmt.Errorf("the go command resolves a provider listed by its Go module path, and there is none on PATH: %w", err)
		}
		// go list's own message says what is wrong, and alone.
		var failed *procexec.Error
		if errors.As(err, &failed) && failed.Stderr != "" {
			return goListedModule{}, errors.New(failed.Stderr)
		}
		return goListedModule{}, err
	}
	var m goListedModule
	if err := json.Unmarshal(stdout, &m); err != nil {
		return goListedModule{}, fmt.Errorf("go list -m -json %s: %w", path, err)
	}
	return m, nil
}

// resolveProviderModule resolves the provider entry, a Go module path, as
// the go command resolves it in serviceDir: the directory of the version
// it selects in the module cache, or the directory a replace or a go.work
// puts the module in.
func resolveProviderModule(serviceDir, entry string) (ResolvedProvider, error) {
	dir, err := filepath.Abs(serviceDir)
	if err != nil {
		return ResolvedProvider{}, err
	}
	fix := fmt.Sprintf("require it in a go.mod of the service's directory or one above it (go get %s) and download it (go mod download %s), or list its directory, which starts with \"./\" or \"../\" (D184)", entry, entry)
	m, err := listGoModule(dir, entry)
	if err == nil && m.Error != nil {
		err = errors.New(m.Error.Err)
	}
	if err != nil {
		return ResolvedProvider{}, fmt.Errorf("the go command does not resolve module %s in %s: %w; %s", entry, dir, err, fix)
	}
	switch {
	case m.Main:
		return ResolvedProvider{}, fmt.Errorf("module %s is the main module of %s, which a provider is not; a provider is a module of its own (D184)", entry, dir)
	case m.Replace != nil && m.Replace.Version != "":
		return ResolvedProvider{}, fmt.Errorf("module %s is replaced by %s %s in %s; list the module that holds the provider, %s, or its directory (D184)", entry, m.Replace.Path, m.Replace.Version, dir, m.Replace.Path)
	case m.Dir == "" && m.Version != "":
		return ResolvedProvider{}, fmt.Errorf("module %s %s is not in the module cache, and the build downloads nothing; run go mod download %s in %s (D184)", entry, m.Version, entry, dir)
	case m.Dir == "":
		return ResolvedProvider{}, fmt.Errorf("the go command finds no directory of module %s in %s; %s", entry, dir, fix)
	}
	resolved := ResolvedProvider{Dir: m.Dir}
	if m.Replace == nil {
		resolved.ModuleVersion = m.Version
	}
	return resolved, nil
}
