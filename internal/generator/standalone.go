package generator

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/parable-work/superschematic/internal/generator/standalonegen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
)

// StandaloneDir returns the directory of an API's standalone package
// (outputs.api.standalone, #1098).
func StandaloneDir(root, schemaName string) string {
	return standalonegen.Dir(root, schemaName)
}

// generateStandalone writes the standalone package of the run's TypeScript
// API, output, with outputs.api.standalone on (#1098): the entry and the
// script of its bundle, its OpenAPI document and its MCP tool manifest.
func (r run) generateStandalone(output *tsrestgen.APIOutput) error {
	routes, err := r.APIOutput()
	if err != nil {
		return err
	}
	pkg, err := standalonegen.Plan(standalonegen.Input{
		API:    output,
		Routes: routes,
		MCP:    r.Outputs.API.MCP,
		Naming: r.Options.Naming,
		Clock:  r.Options.Clock,
	})
	if err != nil {
		return fmt.Errorf("generator: %w", err)
	}
	dir := StandaloneDir(r.Options.OutputRoot, r.Config.Name)
	if err := pkg.Write(dir); err != nil {
		return fmt.Errorf("generator: %w", err)
	}
	r.Done("api-standalone", dir)
	return nil
}

// removeStandalone removes the standalone package an earlier build of the
// run's API wrote, when outputs.api.standalone is off: the output root's
// workspace lists the package while it is there.
func (r run) removeStandalone() error {
	dir := StandaloneDir(r.Options.OutputRoot, r.Config.Name)
	if _, err := os.Lstat(dir); err == nil {
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("generator: remove the standalone package of %s: %w", r.Config.Name, err)
		}
	}
	// The directory that held the packages goes with the last of them; it
	// stays while it holds another.
	_ = os.Remove(filepath.Dir(dir))
	return nil
}
