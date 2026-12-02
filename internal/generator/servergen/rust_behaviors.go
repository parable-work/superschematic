package servergen

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
)

// BehaviorOperations reports whether an API the entrypoint builds serves
// behavior operations (D103), whose crate depends on the behaviors'
// adapter and core by path.
func (s *RustServer) BehaviorOperations() bool {
	return slices.ContainsFunc(s.APIs, func(a *RustAPI) bool { return a.Behaviors })
}

// BehaviorWorkerUsesArc reports whether a Postgres behavior worker's
// main.rs references Arc (for Workers, providers, or memory stores).
func (s *RustServer) BehaviorWorkerUsesArc() bool {
	if s.Worker != nil && s.Worker.Behavior != nil && s.Worker.Behavior.NeedsWorkers() {
		return true
	}
	if len(s.MemoryStores) > 0 {
		return true
	}
	if len(s.APIs) > 0 && s.APIs[0].Wiring != nil && s.APIs[0].Wiring.Providers != "" {
		return true
	}
	return false
}

// BehaviorWorkerCrateUses returns main.rs's crate uses for a behavior
// worker, omitting the API implementation crate when neither create_workers
// nor runtime wiring calls into it (#713).
func (s *RustServer) BehaviorWorkerCrateUses() []string {
	uses := s.CrateUses()
	if s.Worker == nil || s.Worker.Behavior == nil || s.Worker.Behavior.NeedsWorkers() || len(s.APIs) == 0 {
		return uses
	}
	api := s.APIs[0]
	if api.Wiring != nil {
		return uses
	}
	skip := "use " + api.ImplLib + " as " + api.ImplAlias + ";"
	out := make([]string, 0, len(uses))
	for _, u := range uses {
		if u != skip {
			out = append(out, u)
		}
	}
	return out
}

// BehaviorHandlerBlock is the async block of a behavior queue's handler
// inside the closure in behavior_worker.rs.tmpl, forwarding Workers and/or
// Notifier for an event queue (#713).
func (w *RustWorker) BehaviorHandlerBlock(q rustrestgen.BehaviorQueue) string {
	const indent = "        "
	var argList []string
	argList = append(argList, "&pool")
	prefix := ""
	if q.Events() {
		if w.Behavior != nil && w.Behavior.NeedsWorkers() {
			argList = append(argList, "&*workers")
			prefix += indent + "let workers = Arc::clone(&workers);\n"
		}
		if w.Behavior != nil && w.Behavior.Notifies() {
			argList = append(argList, "&notifier")
			prefix += indent + "let notifier = notifier.clone();\n"
		}
	}
	argList = append(argList, "claimed")
	args := strings.Join(argList, ", ")
	fn := w.API + "::behaviors::" + q.Handler
	call := fn + "(" + args + ").await"
	if line := indent + "async move { " + call + " }"; len(line) <= rustWidth {
		return prefix + line
	}
	if len(indent)+4+len(call) <= rustWidth {
		return prefix + indent + "async move {\n" + indent + "    " + call + "\n" + indent + "}"
	}
	inner := indent + "    "
	if len(inner)+4+len(args)+1 <= rustWidth {
		return prefix + indent + "async move {\n" + inner + fn + "(\n" + inner + "    " + args + ",\n" + inner + ")\n" + inner + ".await\n" + indent + "}"
	}
	return prefix + indent + "async move {\n" + inner + fn + "(\n" + inner + "    " + strings.Join(argList, ",\n"+inner+"    ") + ",\n" + inner + ")\n" + inner + ".await\n" + indent + "}"
}

// BehaviorDrainLet is main.rs's statement that builds a SQLite behavior
// worker, passing workers and/or notifier from api's Deps (#713).
func (w *RustWorker) BehaviorDrainLet(api *RustAPI) string {
	var args []string
	needsWorkers := w.Behavior != nil && w.Behavior.NeedsWorkers()
	if needsWorkers {
		args = append(args, "workers")
	}
	if w.Behavior != nil && w.Behavior.Notifies() {
		if needsWorkers && api.Wiring != nil {
			args = append(args, api.Wiring.Wired+".notifier.clone()")
		} else {
			args = append(args, api.Deps+".notifier")
		}
	}
	return rustLetCall("queues", w.API+"::behaviors::"+rustutil.ToSnakeCase(w.Name)+"_worker", "?", args...)
}

// behaviorDockerIncludes are the paths, relative to the build context, of
// the crates a Rust image builds for an API with behavior operations or a
// behavior worker (D103): the Cargo workspace of
// superschematic-rules-adapter and of superschematic-rules-behaviors
// ([paths] rules_adapter_rust and rules_behaviors_rust, the engine's
// workspace in a checkout), which holds the core they reach by path and
// the manifest they inherit their package fields from, and the crates
// outside it the workspace names. A workspace is taken in whenever it is on
// disk, since any member of the output root's workspace may reach it, and
// the entrypoint whose APIs run behaviors needs it; the crates outside it
// are taken in when they are on disk. It says why there is no image when a
// crate lies outside the build context.
func behaviorDockerIncludes(in RustInput, rel func(string) (string, bool)) ([]string, string) {
	needed := slices.ContainsFunc(in.APIs, func(a RustAPIInput) bool {
		return a.Output != nil && a.Output.HasBehaviors()
	})
	var include []string
	for _, crate := range []struct{ what, dir string }{
		{"the behaviors' adapter, superschematic-rules-adapter", in.Paths.RulesAdapterRust},
		{"the behaviors' crate, superschematic-rules-behaviors", in.Paths.RulesBehaviorsRust},
	} {
		if crate.dir == "" {
			continue
		}
		// The crate is <checkout>/runtime/engine/rust/<crate>, in the
		// workspace beside it.
		workspace := filepath.Dir(crate.dir)
		if _, err := os.Stat(filepath.Join(workspace, RustManifestFile)); err != nil {
			if needed {
				return nil, fmt.Sprintf("%s at %s has no Cargo workspace beside it, whose manifest it inherits its package fields from", crate.what, crate.dir)
			}
			continue
		}
		r, ok := rel(workspace)
		if !ok {
			return nil, fmt.Sprintf("the Cargo workspace %s of %s lies outside the repository root, the build context", workspace, crate.what)
		}
		include = append(include, r)
		checkout := filepath.Dir(filepath.Dir(filepath.Dir(workspace)))
		for _, other := range engineCrates {
			abs := filepath.Join(checkout, filepath.FromSlash(other))
			if _, err := os.Stat(abs); err != nil {
				continue
			}
			r, ok := rel(abs)
			if !ok {
				return nil, fmt.Sprintf("%s, which the Cargo workspace of %s names, lies outside the repository root, the build context", other, crate.what)
			}
			include = append(include, r)
		}
	}
	return include, ""
}
