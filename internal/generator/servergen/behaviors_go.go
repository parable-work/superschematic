package servergen

import (
	"fmt"
	"path"
	"path/filepath"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
)

// checkBehaviorCallers verifies that a Go server serving behavior operations
// (D103) authenticates end-user callers for any protected behavior route.
// Public APIs and user-model APIs wire auth via AuthWired; non-public,
// non-user-model APIs with protected behavior routes accept and wire the
// implementation's AuthMiddleware through Config.AuthMiddleware.
func checkBehaviorCallers(in Input, o *apigen.APIOutput) error {
	if o.AuthWired() || o.HasOptionalAuthMiddleware() {
		return nil
	}
	for _, ep := range o.HandlerEndpoints() {
		bo := ep.BehaviorOperation()
		if bo == nil || !ep.RequiresAuth {
			continue
		}
		return fmt.Errorf("stack %s: server %s serves %s, whose route %s %s runs %s's %s, %s (D103), for the caller its @behaviorOperations set requires, and the Go server authenticates no caller", in.Stack, in.Server, o.SchemaName, ep.Method, ep.Path, bo.Type, bo.Use, behaviortypes.An(bo.Behavior))
	}
	return nil
}

// rulesDocker is where a checkout's Dockerfile builds the behaviors'
// core's static archive (D103), which the ORM of a database whose tables'
// fields are behaviors links through the rules module: the staticlib of the
// rules-wasm crate, a member of the engine's Cargo workspace, which
// scripts/rules-archive.sh stages for the host as libsuperschematic_rules.a.
type rulesDocker struct {
	// Go is the rules module, Workspace the engine's Cargo workspace,
	// which holds the rules-wasm crate.
	Go        string
	Workspace string

	// Crates are the paths outside the workspace that cargo reaches while
	// it loads the workspace whole: engineCrates.
	Crates []string
}

// engineCrates are the paths, relative to the checkout's root, that the
// Cargo workspace runtime/engine/rust, which holds the behaviors' core's
// crates, reaches by path. superscalar's core, which the behaviors read
// scalars with, inherits its lints from its workspace's manifest, which
// names every crate under crates/ a member. Cargo reads the manifest of
// every member's path dependency, an optional one too, to load the
// workspace: development mode's server (rules-dev's server feature, D117)
// reaches the Rust http runtime and, through it, the schema runtime,
// runtime mode (rules-runtime) the Rust migration runner, and the jit
// feature of rules-behaviors and rules-handler the data-plane compiler,
// which reaches the schema runtime too. Ordered shares the version
// graph's pure order-key crate without linking the graph or its C ABI.
// TestEngineCratesAreTheWorkspacesPathDependencies holds the list to the
// manifests.
var engineCrates = []string{
	"runtime/schema/rust",
	"runtime/http/rust",
	"runtime/migrate/rust",
	"runtime/dataplane/rust",
	"runtime/versiongraph/rust/order-keys",
	"third_party/superscalar/Cargo.toml",
	"third_party/superscalar/crates",
}

// rulesWasmArchive is the static library cargo builds of the rules-wasm
// crate, in the workspace's target directory.
const rulesWasmArchive = "libsuperschematic_rules_wasm.a"

// planRulesDocker plans the rules stage of a checkout's Dockerfile from the
// rules module at rulesGo, or says why it cannot: the module and the
// checkout it lies in, <checkout>/runtime/rules/go, whose engine workspace
// is <checkout>/runtime/engine/rust, must be under the build context, root.
func planRulesDocker(rulesGo, root string, rel func(string) (string, bool)) (*rulesDocker, string) {
	module, ok := rel(rulesGo)
	if !ok {
		return nil, fmt.Sprintf("the rules module %s lies outside the repository root %s, the build context", rulesGo, root)
	}
	workspace, crates, why := rulesWorkspace(rulesGo, "the rules module", root, rel)
	if why != "" {
		return nil, why
	}
	return &rulesDocker{Go: module, Workspace: workspace, Crates: crates}, ""
}

// rulesWorkspace is the engine's Cargo workspace of the checkout that
// entry, a package of the behaviors' core three levels below its root
// (runtime/rules/go, runtime/rules/typescript), lies in, which holds the
// core's crates, and the crates outside it that the workspace reaches by
// path (engineCrates), each relative to the build context, root; or why
// one lies outside it, naming entry as what.
func rulesWorkspace(entry, what, root string, rel func(string) (string, bool)) (string, []string, string) {
	checkout := filepath.Dir(filepath.Dir(filepath.Dir(entry)))
	workspace, ok := rel(filepath.Join(checkout, "runtime", "engine", "rust"))
	if !ok {
		return "", nil, fmt.Sprintf("the engine's Cargo workspace beside %s %s lies outside the repository root %s, the build context", what, entry, root)
	}
	var crates []string
	for _, crate := range engineCrates {
		dir, ok := rel(filepath.Join(checkout, filepath.FromSlash(crate)))
		if !ok {
			return "", nil, fmt.Sprintf("%s, which the engine's workspace reaches, lies outside the repository root %s, the build context", crate, root)
		}
		crates = append(crates, dir)
	}
	return workspace, crates, ""
}

// Manifest is the rules-wasm crate's manifest, which the stage builds.
func (d *rulesDocker) Manifest() string {
	return path.Join(d.Workspace, "rules-wasm", "Cargo.toml")
}

// Archive is the static library the stage's build leaves in the
// workspace's target directory.
func (d *rulesDocker) Archive() string {
	return path.Join(d.Workspace, "target", "release", rulesWasmArchive)
}
