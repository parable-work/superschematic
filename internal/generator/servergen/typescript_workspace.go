package servergen

import (
	"path/filepath"
	"sync"

	"github.com/parable-work/superschematic/internal/generator/tsgen"
)

// TypeScriptWorkspace caches the filesystem inputs shared by the Docker
// plans for one stack. The zero value is ready to use. Share it only
// across inputs with the same roots, naming and checkout, before writing
// anything to the workspace. A subsequent build needs a fresh instance.
type TypeScriptWorkspace struct {
	scan                   sync.Once
	hasApps, hasStandalone bool
	providers              []string
	scanErr                error

	pin      sync.Once
	prebuilt *tsRulesPrebuilt
}

func (w *TypeScriptWorkspace) inspect(in TypeScriptInput) error {
	w.scan.Do(func() {
		if in.ImplementationRoot != "" {
			appGlob := in.Naming.OrDefault().TypeScriptAppGlob()
			matches, _ := filepath.Glob(filepath.Join(in.ImplementationRoot, filepath.FromSlash(appGlob), TypeScriptPackageFile))
			w.hasApps = len(matches) > 0
		}
		matches, _ := filepath.Glob(filepath.Join(in.OutputRoot, filepath.FromSlash(tsgen.StandalonePackagePattern), TypeScriptPackageFile))
		w.hasStandalone = len(matches) > 0
		w.providers, w.scanErr = tsgen.WorkspaceProviderDirs(in.OutputRoot)
	})
	return w.scanErr
}

// Only a Docker plan with behaviors needs to hash the rules workspace.
// Cache the absence of a matching pin as well as a successful lookup.
func (w *TypeScriptWorkspace) rulesPrebuilt(checkout string) *tsRulesPrebuilt {
	w.pin.Do(func() { w.prebuilt = pinnedRulesPrebuilt(checkout) })
	return w.prebuilt
}
