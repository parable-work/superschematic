package pulumi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/pulumi/pulumi/sdk/v3/go/auto"
	"github.com/pulumi/pulumi/sdk/v3/go/auto/events"
	"github.com/pulumi/pulumi/sdk/v3/go/auto/optdestroy"
	"github.com/pulumi/pulumi/sdk/v3/go/auto/optpreview"
	"github.com/pulumi/pulumi/sdk/v3/go/auto/optrefresh"
	"github.com/pulumi/pulumi/sdk/v3/go/auto/optup"
	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource/plugin"
	"github.com/pulumi/pulumi/sdk/v3/go/common/workspace"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// ErrNoCLI is the error, wrapped, of a run when the pulumi CLI is not on
// PATH. Render needs no CLI.
var ErrNoCLI = errors.New("the pulumi provisioner runs the pulumi CLI, which is not on PATH; " +
	"install it from https://www.pulumi.com/docs/iac/download-install/")

// PassphraseProvider is the secrets provider that encrypts with the
// passphrase in PULUMI_CONFIG_PASSPHRASE. Tests use it with a file://
// backend; an environment the gcp target applies uses a gcpkms:// key.
const PassphraseProvider = "passphrase"

// Plan previews the whole program and returns the change of every node it
// would create, update, replace or delete, sorted by node ID. It writes no
// state, so the preview still deletes a node that Apply hands over to the
// parent environment or to another node (handOver), and creates that other
// node. Plan leaves both out, since handing over changes no resource. The
// preview does not know the other node is one the state holds, so Plan
// lists no update its provider makes to it in the same deploy, and lists a
// node that reads one of its outputs as one whose input is unknown.
func (p *Provisioner) Plan(ctx context.Context, req registry.ProvisionRequest) ([]registry.PlannedChange, error) {
	opened, err := p.open(ctx, req, true)
	if err != nil {
		return nil, err
	}
	r := &stepRun{run: opened}
	if err := r.checkParent(ctx); err != nil {
		return nil, err
	}
	_, handed, err := r.handOvers(ctx, false)
	if err != nil {
		return nil, err
	}
	ch := make(chan events.EngineEvent)
	collected := make(chan map[string]string)
	go func() {
		changes := map[string]string{}
		for e := range ch {
			if e.ResourcePreEvent == nil {
				continue
			}
			md := e.ResourcePreEvent.Metadata
			action, ok := plannedAction(md.Op)
			if !ok || strings.HasPrefix(md.Type, "pulumi:") {
				continue
			}
			if action, ok = handed.planned(md, action); !ok {
				continue
			}
			changes[urnName(md.URN)] = action
		}
		collected <- changes
	}()
	opts := []optpreview.Option{optpreview.EventStreams(ch), optpreview.Color("never")}
	if p.Progress != nil {
		opts = append(opts, optpreview.ProgressStreams(p.Progress))
	}
	// A preview that ran has closed ch when it returns. One that failed
	// before it tailed the CLI's events never closes it, so only a
	// successful one waits for the collector.
	if _, err := r.stack.Preview(ctx, opts...); err != nil {
		return nil, fmt.Errorf("pulumi: preview %s: %w", r.name, err)
	}
	changes := <-collected
	inherited, moved := handed.split()
	if len(inherited) > 0 {
		p.progressf("%s holds %s, which stack %s holds too; the deploy takes each out of the state and deletes none\n", r.name, nodeList(inherited), r.prog.parent)
	}
	for _, to := range moved.nodes() {
		p.progressf("%s holds %s; the deploy keeps the resource as %s and deletes none\n", r.name, nodeList(moved.of(to)), to)
	}
	out := make([]registry.PlannedChange, 0, len(changes))
	for id, action := range changes {
		out = append(out, registry.PlannedChange{Resource: id, Action: action})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Resource < out[j].Resource })
	return out, nil
}

// plannedAction maps an engine step to a PlannedChange action. A replace
// is one change, whichever of its steps reports it; a step that changes
// nothing reports none.
func plannedAction(op apitype.OpType) (string, bool) {
	switch op {
	case apitype.OpCreate, apitype.OpImport:
		return "create", true
	case apitype.OpUpdate:
		return "update", true
	case apitype.OpReplace, apitype.OpCreateReplacement, apitype.OpDeleteReplaced, apitype.OpImportReplacement:
		return "replace", true
	case apitype.OpDelete:
		return "delete", true
	}
	return "", false
}

// urnName returns the name part of a URN: a node's ID.
func urnName(urn string) string {
	if i := strings.LastIndex(urn, "::"); i >= 0 {
		return urn[i+2:]
	}
	return urn
}

// Apply runs `up` over the nodes of one step of the deploy order, and
// leaves every other node as it is. The last step that holds nodes runs
// `up` over the whole program, which also deletes the nodes the graph no
// longer has. A node the graph no longer has goes earlier only when it
// depends on a node of the step, since an update of a node deletes the
// dependents the program dropped. A node the member now inherits is first
// taken out of its state, so no `up` deletes it from the parent, and one
// the state holds under another ID becomes its node (handOver).
// A step without nodes, such as a migrate step, runs nothing.
func (p *Provisioner) Apply(ctx context.Context, req registry.ProvisionRequest, step ir.DeployStep) error {
	return (&deployment{Provisioner: p}).Apply(ctx, req, step)
}

func (p *deployment) Apply(ctx context.Context, req registry.ProvisionRequest, step ir.DeployStep) error {
	if len(step.Resources) == 0 {
		return nil
	}
	opened, err := p.open(ctx, req, true)
	if err != nil {
		return err
	}
	r := &stepRun{run: opened}
	if err := r.checkParent(ctx); err != nil {
		return err
	}
	if err := p.handOver(ctx, r, false); err != nil {
		return err
	}
	if err := p.refreshExpiring(ctx, r, req.Environment, step); err != nil {
		return err
	}
	opts := []optup.Option{optup.Color("never")}
	if p.Progress != nil {
		opts = append(opts, optup.ProgressStreams(p.Progress))
	}
	if !isLastStep(req.Environment, step) {
		if err := r.repointDefaultProviders(ctx, p.ProviderVersions, p.PluginDownloadURLs); err != nil {
			return err
		}
		var targets []string
		for _, id := range step.Resources {
			if r.prog.inherited[id] {
				return fmt.Errorf("pulumi: step %s applies node %s, which environment %s inherits", stepName(step), id, req.Environment.Environment)
			}
			if _, ok := r.prog.keys[id]; !ok {
				return fmt.Errorf("pulumi: step %s applies node %s, which the graph lacks", stepName(step), id)
			}
			// The type part is a wildcard, so the target matches however
			// the engine records the node's type token.
			targets = append(targets, fmt.Sprintf("urn:pulumi:%s::%s::**::%s", r.name, r.prog.project, id))
		}
		orphans, err := r.dependentOrphans(ctx, step.Resources)
		if err != nil {
			return err
		}
		opts = append(opts, optup.Target(append(targets, orphans...)))
	}
	r.exported = nil
	if _, err := r.stack.Up(ctx, opts...); err != nil {
		return fmt.Errorf("pulumi: up %s, step %s: %w", r.name, stepName(step), err)
	}
	return nil
}

// refreshExpiring refreshes the nodes of a step that expire
// (ir.Resource.Expires) and that the stack already holds, before the step's
// `up`: the `time` provider's Rotating node notices that its rotation time
// has passed only when it reads the node, and then drops it from the
// state, so the `up` recreates it, and the key nodes it replaces with it
// (docs/stack-model.md, section 9.2). A step with no such node refreshes
// nothing.
func (p *Provisioner) refreshExpiring(ctx context.Context, r *stepRun, env *ir.ResolvedEnvironment, step ir.DeployStep) error {
	expires := map[string]bool{}
	if env != nil && env.Resources != nil {
		for _, res := range env.Resources.Resources {
			if res.Expires && !res.Inherited {
				expires[res.ID] = true
			}
		}
	}
	var ids []string
	for _, id := range step.Resources {
		if expires[id] {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	exported, err := r.export(ctx)
	if err != nil {
		return fmt.Errorf("pulumi: read the state of %s: %w", r.name, err)
	}
	var state struct {
		Resources []struct {
			URN string `json:"urn"`
		} `json:"resources"`
	}
	if len(exported.Deployment) > 0 {
		if err := json.Unmarshal(exported.Deployment, &state); err != nil {
			return fmt.Errorf("pulumi: read the state of %s: %w", r.name, err)
		}
	}
	var targets []string
	for _, res := range state.Resources {
		if slices.Contains(ids, urnName(res.URN)) {
			targets = append(targets, res.URN)
		}
	}
	if len(targets) == 0 {
		return nil
	}
	opts := []optrefresh.Option{optrefresh.Color("never"), optrefresh.Target(targets)}
	if p.Progress != nil {
		opts = append(opts, optrefresh.ProgressStreams(p.Progress))
	}
	r.exported = nil
	if _, err := r.stack.Refresh(ctx, opts...); err != nil {
		return fmt.Errorf("pulumi: refresh the rotating nodes of %s, step %s: %w", r.name, stepName(step), err)
	}
	return nil
}

// dependentOrphans returns the extra URNs a targeted update must include
// alongside step.Resources:
//   - dependent orphans: resources the stack still holds that the graph no
//     longer has and that depend, directly or through other resources, on one
//     of the nodes ids; and
//   - pending deletes: resources marked `"delete": true` in the stack state
//     (for example, the old half of a create-before-replace left behind when
//     an earlier rollout failed mid-wave).
//
// Pulumi's engine always schedules both kinds for destruction during a
// targeted update and refuses to proceed unless their URNs are in `--target`.
func (r *stepRun) dependentOrphans(ctx context.Context, ids []string) ([]string, error) {
	exported, err := r.export(ctx)
	if err != nil {
		return nil, fmt.Errorf("pulumi: read the state of %s: %w", r.name, err)
	}
	extra, err := extraTargetsFromDeployment(exported.Deployment, r.prog.keys, ids)
	if err != nil {
		return nil, fmt.Errorf("pulumi: read the state of %s: %w", r.name, err)
	}
	return extra, nil
}

func extraTargetsFromDeployment(deployment []byte, graphKeys map[string]string, ids []string) ([]string, error) {
	var state struct {
		Resources []struct {
			URN                  string              `json:"urn"`
			Type                 string              `json:"type"`
			Delete               bool                `json:"delete"`
			Parent               string              `json:"parent"`
			DeletedWith          string              `json:"deletedWith"`
			Dependencies         []string            `json:"dependencies"`
			PropertyDependencies map[string][]string `json:"propertyDependencies"`
		} `json:"resources"`
	}
	if len(deployment) > 0 {
		if err := json.Unmarshal(deployment, &state); err != nil {
			return nil, err
		}
	}
	dependents := map[string][]string{}
	types := map[string]string{}
	var queue []string
	extraSet := map[string]bool{}
	for _, res := range state.Resources {
		types[res.URN] = res.Type
		deps := append([]string{res.Parent, res.DeletedWith}, res.Dependencies...)
		for _, more := range res.PropertyDependencies {
			deps = append(deps, more...)
		}
		for _, dep := range deps {
			if dep != "" {
				dependents[dep] = append(dependents[dep], res.URN)
			}
		}
		if strings.HasPrefix(res.Type, "pulumi:") {
			continue
		}
		if res.Delete && res.URN != "" {
			extraSet[res.URN] = true
		}
		if slices.Contains(ids, urnName(res.URN)) {
			queue = append(queue, res.URN)
		}
	}
	seen := map[string]bool{}
	for len(queue) > 0 {
		urn := queue[0]
		queue = queue[1:]
		for _, dependent := range dependents[urn] {
			if seen[dependent] {
				continue
			}
			seen[dependent] = true
			queue = append(queue, dependent)
			if _, inGraph := graphKeys[urnName(dependent)]; !inGraph && !strings.HasPrefix(types[dependent], "pulumi:") {
				extraSet[dependent] = true
			}
		}
	}
	if len(extraSet) == 0 {
		return nil, nil
	}
	extra := make([]string, 0, len(extraSet))
	for urn := range extraSet {
		extra = append(extra, urn)
	}
	sort.Strings(extra)
	return extra, nil
}

// repointDefaultProviders migrates stale pinned default providers (for example
// `default_6_22_0` -> `default_6_25_0`) in stack state before a targeted step.
// Pulumi's engine rejects `--target` updates when untargeted resources in state
// still reference an older default provider that the rendered program no longer
// registers ("this is due to a change of providers mixed with --target").
// Repointing default provider references in place keeps untargeted resources on
// the active default provider without touching or deploying them during the
// targeted step.
func (r *stepRun) repointDefaultProviders(ctx context.Context, providerVersions, pluginDownloadURLs map[string]string) error {
	if len(providerVersions) == 0 {
		return nil
	}
	exported, err := r.export(ctx)
	if err != nil {
		return fmt.Errorf("pulumi: read the state of %s: %w", r.name, err)
	}
	updated, changed, err := repointDefaultProvidersInDeployment(exported.Deployment, providerVersions, pluginDownloadURLs)
	if err != nil {
		return fmt.Errorf("pulumi: migrate default providers of %s: %w", r.name, err)
	}
	if !changed {
		return nil
	}
	if err := r.importState(ctx, apitype.UntypedDeployment{
		Version:    exported.Version,
		Deployment: updated,
	}); err != nil {
		return fmt.Errorf("pulumi: import migrated provider state of %s: %w", r.name, err)
	}
	return nil
}

func defaultProviderName(version string) string {
	return "default_" + strings.ReplaceAll(strings.TrimPrefix(version, "v"), ".", "_")
}

func isDefaultProviderName(name string) bool {
	return name == "default" || strings.HasPrefix(name, "default_")
}

func replaceURNName(urn, newName string) string {
	if i := strings.LastIndex(urn, "::"); i >= 0 {
		return urn[:i+2] + newName
	}
	return urn
}

func repointDefaultProvidersInDeployment(deployment []byte, providerVersions, pluginDownloadURLs map[string]string) ([]byte, bool, error) {
	if len(deployment) == 0 || len(providerVersions) == 0 {
		return nil, false, nil
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(deployment, &top); err != nil {
		return nil, false, err
	}
	rawResources, ok := top["resources"]
	if !ok || len(rawResources) == 0 || string(rawResources) == "null" {
		return nil, false, nil
	}
	var resources []map[string]json.RawMessage
	if err := json.Unmarshal(rawResources, &resources); err != nil {
		return nil, false, err
	}

	type providerEntry struct {
		index int
		pkg   string
		urn   string
		id    string
	}
	readStr := func(m map[string]json.RawMessage, key string) string {
		raw, ok := m[key]
		if !ok {
			return ""
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return ""
		}
		return s
	}
	writeJSON := func(v any) (json.RawMessage, error) {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		return json.RawMessage(b), nil
	}

	const providerPrefix = "pulumi:providers:"
	targets := map[string]providerEntry{}
	var stale []providerEntry
	for i, res := range resources {
		typ := readStr(res, "type")
		if !strings.HasPrefix(typ, providerPrefix) {
			continue
		}
		pkg := strings.TrimPrefix(typ, providerPrefix)
		wantVer := providerVersions[pkg]
		if wantVer == "" || pluginDownloadURLs[pkg] != "" {
			continue
		}
		urn := readStr(res, "urn")
		name := urnName(urn)
		if !isDefaultProviderName(name) {
			continue
		}
		entry := providerEntry{
			index: i,
			pkg:   pkg,
			urn:   urn,
			id:    readStr(res, "id"),
		}
		if name == defaultProviderName(wantVer) {
			targets[pkg] = entry
		} else {
			stale = append(stale, entry)
		}
	}
	if len(stale) == 0 {
		return nil, false, nil
	}

	urnMap := map[string]string{}
	refMap := map[string]string{}
	drop := map[int]bool{}
	earliestIdx := map[string]int{}
	for pkg, t := range targets {
		earliestIdx[pkg] = t.index
	}

	updateVersionField := func(res map[string]json.RawMessage, field, wantVer string) error {
		obj := map[string]json.RawMessage{}
		if raw, ok := res[field]; ok && len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &obj); err != nil {
				return err
			}
		}
		verJSON, err := writeJSON(wantVer)
		if err != nil {
			return err
		}
		obj["version"] = verJSON
		encoded, err := writeJSON(obj)
		if err != nil {
			return err
		}
		res[field] = encoded
		return nil
	}

	for _, s := range stale {
		wantVer := providerVersions[s.pkg]
		wantName := defaultProviderName(wantVer)
		oldRef := s.urn + "::" + s.id
		if target, exists := targets[s.pkg]; exists {
			urnMap[s.urn] = target.urn
			refMap[oldRef] = target.urn + "::" + target.id
			drop[s.index] = true
			if s.index < earliestIdx[s.pkg] {
				earliestIdx[s.pkg] = s.index
			}
			continue
		}
		newURN := replaceURNName(s.urn, wantName)
		urnJSON, err := writeJSON(newURN)
		if err != nil {
			return nil, false, err
		}
		resources[s.index]["urn"] = urnJSON
		if err := updateVersionField(resources[s.index], "inputs", wantVer); err != nil {
			return nil, false, err
		}
		if err := updateVersionField(resources[s.index], "outputs", wantVer); err != nil {
			return nil, false, err
		}
		targets[s.pkg] = providerEntry{index: s.index, pkg: s.pkg, urn: newURN, id: s.id}
		earliestIdx[s.pkg] = s.index
		urnMap[s.urn] = newURN
		refMap[oldRef] = newURN + "::" + s.id
	}

	// Ensure any pre-existing target default provider that absorbed an earlier
	// stale provider precedes every resource that referenced the stale one
	// (Pulumi's snapshot integrity requires providers to appear before their
	// dependents).
	moveTo := map[int]int{}
	movedTarget := map[int]bool{}
	for pkg, target := range targets {
		if wantIdx := earliestIdx[pkg]; wantIdx < target.index {
			moveTo[wantIdx] = target.index
			movedTarget[target.index] = true
		}
	}

	reordered := make([]map[string]json.RawMessage, 0, len(resources)-len(drop))
	for i, res := range resources {
		if targetIdx, ok := moveTo[i]; ok {
			reordered = append(reordered, resources[targetIdx])
		}
		if drop[i] || movedTarget[i] {
			continue
		}
		reordered = append(reordered, res)
	}

	for _, res := range reordered {
		if prov := readStr(res, "provider"); prov != "" {
			if replacement, ok := refMap[prov]; ok {
				enc, err := writeJSON(replacement)
				if err != nil {
					return nil, false, err
				}
				res["provider"] = enc
			}
		}
		if rawDeps, ok := res["dependencies"]; ok && len(rawDeps) > 0 && string(rawDeps) != "null" {
			var deps []string
			if err := json.Unmarshal(rawDeps, &deps); err == nil {
				dirty := false
				for i, d := range deps {
					if repl, ok := urnMap[d]; ok {
						deps[i] = repl
						dirty = true
					}
				}
				if dirty {
					enc, err := writeJSON(deps)
					if err != nil {
						return nil, false, err
					}
					res["dependencies"] = enc
				}
			}
		}
		if rawPropDeps, ok := res["propertyDependencies"]; ok && len(rawPropDeps) > 0 && string(rawPropDeps) != "null" {
			var propDeps map[string][]string
			if err := json.Unmarshal(rawPropDeps, &propDeps); err == nil {
				dirty := false
				for k, deps := range propDeps {
					for i, d := range deps {
						if repl, ok := urnMap[d]; ok {
							deps[i] = repl
							dirty = true
						}
					}
					propDeps[k] = deps
				}
				if dirty {
					enc, err := writeJSON(propDeps)
					if err != nil {
						return nil, false, err
					}
					res["propertyDependencies"] = enc
				}
			}
		}
	}

	encodedResources, err := writeJSON(reordered)
	if err != nil {
		return nil, false, err
	}
	top["resources"] = encodedResources
	out, err := json.Marshal(top)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// isLastStep reports whether step is the last step of env's deploy order
// that holds nodes.
func isLastStep(env *ir.ResolvedEnvironment, step ir.DeployStep) bool {
	for i := len(env.DeployOrder) - 1; i >= 0; i-- {
		last := env.DeployOrder[i]
		if len(last.Resources) == 0 {
			continue
		}
		return last.Step == step.Step && last.Wave == step.Wave && last.Migration == step.Migration &&
			slices.Equal(last.Resources, step.Resources)
	}
	return false
}

func stepName(step ir.DeployStep) string {
	if step.Wave > 0 {
		return fmt.Sprintf("%s %d", step.Step, step.Wave)
	}
	return string(step.Step)
}

// Destroy deletes every node of the environment's run and removes its
// stack, settings file included. A node the member inherits, and its state
// still holds as its own, stays for the parent (handOver). A run that was
// never applied has no stack, and Destroy does nothing.
func (p *Provisioner) Destroy(ctx context.Context, req registry.ProvisionRequest) error {
	opened, err := p.open(ctx, req, false)
	if errors.Is(err, errNoStack) {
		return nil
	}
	if err != nil {
		return err
	}
	r := &stepRun{run: opened}
	if err := p.handOver(ctx, r, true); err != nil {
		return err
	}
	opts := []optdestroy.Option{optdestroy.Color("never"), optdestroy.Remove()}
	if p.Progress != nil {
		opts = append(opts, optdestroy.ProgressStreams(p.Progress))
	}
	r.exported = nil
	if _, err := r.stack.Destroy(ctx, opts...); err != nil {
		return fmt.Errorf("pulumi: destroy %s: %w", r.name, err)
	}
	return nil
}

// Outputs reads the outputs the program exports (Exports), by node ID and
// output name. A secret output is left out: neither the bindings nor the
// deploy manifest holds a secret. So is an output the stack lacks or holds
// as unknown, which a step not yet applied has not produced.
func (p *Provisioner) Outputs(ctx context.Context, req registry.ProvisionRequest) (map[string]map[string]any, error) {
	return (&deployment{Provisioner: p}).Outputs(ctx, req)
}

func (p *deployment) Outputs(ctx context.Context, req registry.ProvisionRequest) (map[string]map[string]any, error) {
	r, err := p.open(ctx, req, false)
	if errors.Is(err, errNoStack) {
		return nil, fmt.Errorf("pulumi: environment %s has no stack %s; apply it first", req.Environment.Environment, r.name)
	}
	if err != nil {
		return nil, err
	}
	values, err := r.stack.Outputs(ctx)
	if err != nil {
		return nil, fmt.Errorf("pulumi: outputs of %s: %w", r.name, err)
	}
	out := map[string]map[string]any{}
	for _, exp := range r.prog.exports {
		value, ok := values[exp.Key]
		// A targeted update can export an empty physical ID for a
		// resource scheduled in a later step. Other empty strings are
		// legitimate outputs.
		if !ok || value.Secret || !known(value.Value) || (exp.Name == "id" && value.Value == "") {
			continue
		}
		if out[exp.Resource] == nil {
			out[exp.Resource] = map[string]any{}
		}
		out[exp.Resource][exp.Name] = value.Value
	}
	return out, nil
}

var _ registry.SecretOutputReader = (*Provisioner)(nil)

// SecretOutput reads one top-level output of an applied node from the
// stack's state, decrypted: the value of a secret output, which Outputs
// leaves out, for a bootstrap that hands it to the person or to CI, such
// as the cloudflare target's account tokens (D64). The program exports
// nothing for it, so the value never becomes a stack output.
func (p *Provisioner) SecretOutput(ctx context.Context, req registry.ProvisionRequest, out ir.Output) (string, error) {
	return (&deployment{Provisioner: p}).SecretOutput(ctx, req, out)
}

func (p *deployment) SecretOutput(ctx context.Context, req registry.ProvisionRequest, out ir.Output) (string, error) {
	if strings.ContainsAny(out.Name, ".[") {
		return "", fmt.Errorf("pulumi: output %q of node %s is a path; SecretOutput reads a top-level output", out.Name, out.Resource)
	}
	r, err := p.open(ctx, req, false)
	if errors.Is(err, errNoStack) {
		return "", fmt.Errorf("pulumi: environment %s has no stack %s; apply it first", req.Environment.Environment, r.name)
	}
	if err != nil {
		return "", err
	}
	node := req.Environment.Resources.Resource(out.Resource)
	if node == nil {
		return "", fmt.Errorf("pulumi: environment %s has no node %s", req.Environment.Environment, out.Resource)
	}
	// The export decrypts every secret (`pulumi stack export
	// --show-secrets`), which this reads one value of and drops.
	exported, err := r.stack.Export(ctx)
	if err != nil {
		return "", fmt.Errorf("pulumi: read the state of %s: %w", r.name, err)
	}
	var state struct {
		Resources []struct {
			URN     string                     `json:"urn"`
			Type    string                     `json:"type"`
			Outputs map[string]json.RawMessage `json:"outputs"`
		} `json:"resources"`
	}
	if len(exported.Deployment) > 0 {
		if err := json.Unmarshal(exported.Deployment, &state); err != nil {
			return "", fmt.Errorf("pulumi: read the state of %s: %w", r.name, err)
		}
	}
	for _, res := range state.Resources {
		if res.Type != node.Type || urnName(res.URN) != out.Resource {
			continue
		}
		raw, ok := res.Outputs[out.Name]
		if !ok {
			return "", fmt.Errorf("pulumi: node %s of %s has no output %s", out.Resource, r.name, out.Name)
		}
		value, err := plainValue(raw)
		if err != nil {
			return "", fmt.Errorf("pulumi: output %s of node %s: %w", out.Name, out.Resource, err)
		}
		return value, nil
	}
	return "", fmt.Errorf("pulumi: stack %s holds no node %s; apply it first", r.name, out.Resource)
}

// secretSig is the key the state marks a secret value with, beside its
// plaintext once the export decrypted it.
const secretSig = "4dabf18193072939515e22adb298388d"

// plainValue reads a string output of an exported state: a string, or a
// decrypted secret, whose plaintext is the value's JSON.
func plainValue(raw json.RawMessage) (string, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var secret map[string]json.RawMessage
	if err := json.Unmarshal(raw, &secret); err != nil || secret[secretSig] == nil {
		return "", errors.New("is not a string")
	}
	plaintext, ok := secret["plaintext"]
	if !ok {
		return "", errors.New("is a secret the export left encrypted")
	}
	var inner string
	if err := json.Unmarshal(plaintext, &inner); err != nil {
		return "", err
	}
	if err := json.Unmarshal([]byte(inner), &s); err != nil {
		return "", errors.New("is a secret that is not a string")
	}
	return s, nil
}

// errNoStack is open's error for a run that has no stack yet.
var errNoStack = errors.New("no stack")

// run is the workspace, stack and checked program of a provision request.
type run struct {
	ws    auto.Workspace
	stack auto.Stack
	name  string
	prog  *program

	// parameters are the values of the environment's parameters.
	parameters map[string]string

	// rendered is the expected program. Recheck the file between steps,
	// even when opening the workspace just once.
	rendered []byte
}

// open checks req, finds the CLI, opens a local workspace over the
// rendered program and selects the run's stack. With create it creates a
// stack that does not exist yet; without, it returns errNoStack, with
// r.name set.
func (p *Provisioner) open(ctx context.Context, req registry.ProvisionRequest, create bool) (*run, error) {
	r := &run{parameters: req.Parameters}
	env := req.Environment
	if env == nil {
		return r, fmt.Errorf("pulumi: the request has no environment")
	}
	var err error
	if r.name, err = StackName(env.Environment, env.Parameters, req.Parameters); err != nil {
		return r, fmt.Errorf("pulumi: %w", err)
	}
	if r.prog, err = newProgram(env, p.ProviderVersions, p.PluginDownloadURLs); err != nil {
		return r, err
	}
	if err := r.checkProgram(req.Dir); err != nil {
		return r, err
	}
	if req.Backend.URL == "" {
		return r, fmt.Errorf("pulumi: environment %s has no state backend; the target's bootstrap creates one (gs://, or file:// in tests)", env.Environment)
	}
	if req.Backend.SecretsProvider == "" {
		return r, fmt.Errorf("pulumi: environment %s has no secrets provider; the target's bootstrap creates one (gcpkms://, or %s in tests)", env.Environment, PassphraseProvider)
	}
	cmd, err := p.command()
	if err != nil {
		return r, err
	}
	// The CLI runs with the provisioner's environment, then the run's
	// credentials, which the providers read (ProvisionRequest.Env), then
	// what the state store gives the run to reach the state and decrypt
	// its secrets (StateBackend.Env, D64). Each reaches the CLI's process
	// only, never a file.
	vars := map[string]string{}
	for _, env := range []map[string]string{p.Env, req.Env, req.Backend.Env} {
		for k, v := range env {
			vars[k] = v
		}
	}
	vars["PULUMI_BACKEND_URL"] = req.Backend.URL
	vars["PULUMI_SKIP_UPDATE_CHECK"] = "true"
	r.ws, err = auto.NewLocalWorkspace(ctx,
		auto.WorkDir(req.Dir),
		auto.Pulumi(cmd),
		auto.EnvVars(vars),
		auto.SecretsProvider(req.Backend.SecretsProvider),
	)
	if err != nil {
		return r, fmt.Errorf("pulumi: workspace over %s: %w", req.Dir, err)
	}
	if create {
		r.stack, err = auto.UpsertStack(ctx, r.name, r.ws)
	} else {
		r.stack, err = auto.SelectStack(ctx, r.name, r.ws)
		if auto.IsSelectStack404Error(err) {
			return r, errNoStack
		}
	}
	if err != nil {
		return r, fmt.Errorf("pulumi: stack %s: %w", r.name, err)
	}
	if err := r.keepSecretsProvider(ctx, req.Backend.SecretsProvider); err != nil {
		return r, err
	}
	if len(env.Parameters) > 0 || len(r.prog.configs) > 0 {
		config := auto.ConfigMap{}
		for _, param := range env.Parameters {
			config[param] = auto.ConfigValue{Value: req.Parameters[param]}
		}
		bindCredConfig := func(c *ir.PlatformCredential) {
			if c == nil || c.Config == "" || c.Env == "" {
				return
			}
			if val, ok := req.Env[c.Env]; ok {
				config[c.Config] = auto.ConfigValue{Value: val, Secret: true}
			}
		}
		if env.DNS != nil {
			for _, c := range env.DNS.Credentials {
				bindCredConfig(c)
			}
		}
		for _, net := range env.Networks {
			if net == nil {
				continue
			}
			for _, c := range net.Credentials {
				bindCredConfig(c)
			}
		}
		if len(config) > 0 {
			if err := r.stack.SetAllConfig(ctx, config); err != nil {
				return r, fmt.Errorf("pulumi: set the config of %s: %w", r.name, err)
			}
		}
	}
	return r, nil
}

// command finds the pulumi CLI on PATH and checks its version, once per
// provisioner.
func (p *Provisioner) command() (auto.PulumiCommand, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd != nil {
		return p.cmd, nil
	}
	if _, err := exec.LookPath("pulumi"); err != nil {
		return nil, ErrNoCLI
	}
	cmd, err := auto.NewPulumiCommand(nil)
	if err != nil {
		return nil, fmt.Errorf("pulumi: %w", err)
	}
	p.cmd = cmd
	return cmd, nil
}

// checkProgram refuses a directory whose Pulumi.yaml is not the one Render
// writes for env, so a run never applies a stale program.
func (r *run) checkProgram(dir string) error {
	if dir == "" {
		return fmt.Errorf("pulumi: the request names no program directory")
	}
	if r.rendered == nil {
		data, err := r.prog.render()
		if err != nil {
			return err
		}
		r.rendered = data
	}
	env := r.prog.env
	got, err := os.ReadFile(filepath.Join(dir, ProgramFile))
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("pulumi: %s has no %s; render environment %s first", dir, ProgramFile, env.Environment)
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(got, r.rendered) {
		return fmt.Errorf("pulumi: %s is not the program environment %s renders; render it again", filepath.Join(dir, ProgramFile), env.Environment)
	}
	return nil
}

// keepSecretsProvider writes the request's secrets provider into the
// stack's settings file when the file lacks one. The CLI keeps the file
// beside the program, and a fresh checkout has none: without the
// provider, a stack in a file:// or gs:// backend would fall back to the
// passphrase provider. A settings file that names a provider is left as it
// is.
func (r *run) keepSecretsProvider(ctx context.Context, provider string) error {
	if provider == PassphraseProvider {
		return nil
	}
	settings := &workspace.ProjectStack{}
	path := filepath.Join(r.ws.WorkDir(), "Pulumi."+r.name+".yaml")
	if _, err := os.Stat(path); err == nil {
		if settings, err = r.ws.StackSettings(ctx, r.name); err != nil {
			return fmt.Errorf("pulumi: settings of %s: %w", r.name, err)
		}
	}
	if settings.SecretsProvider != "" {
		return nil
	}
	settings.SecretsProvider = provider
	if err := r.ws.SaveStackSettings(ctx, r.name, settings); err != nil {
		return fmt.Errorf("pulumi: settings of %s: %w", r.name, err)
	}
	return nil
}

// checkParent checks, for a member of a parameterized environment, that
// the parent environment's stack exports every output the member reads
// from it. A stack reference reads a missing output as null, which would
// reach a property unnoticed.
func (r *stepRun) checkParent(ctx context.Context) error {
	if r.prog.parent == "" {
		return nil
	}
	env := r.prog.env
	outputs, err := r.parentOutputs(ctx)
	if err != nil {
		return fmt.Errorf("pulumi: environment %s inherits nodes from environment %s, whose stack %s cannot be read; apply %s first: %w",
			env.Environment, env.Extends, r.prog.parent, env.Extends, err)
	}
	var missing []string
	for _, exp := range r.prog.exports {
		if !r.prog.inherited[exp.Resource] {
			continue
		}
		if value, ok := outputs[exp.Key]; !ok || !known(value.Value) {
			missing = append(missing, exp.Key)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("pulumi: environment %s reads %s from the stack %s of environment %s, which does not export it; apply %s first",
			env.Environment, strings.Join(missing, ", "), r.prog.parent, env.Extends, env.Extends)
	}
	return nil
}

// parentOutputs reads the outputs of the parent environment's stack.
func (r *stepRun) parentOutputs(ctx context.Context) (auto.OutputMap, error) {
	if r.parentOut != nil {
		return r.parentOut, nil
	}
	outputs, err := r.ws.StackOutputs(ctx, r.prog.parent)
	if err != nil {
		return nil, err
	}
	r.parentOut = outputs
	return outputs, nil
}

// known reports whether an output value is set and holds no unknown: a
// node a targeted update has not created yet exports the CLI's unknown
// placeholder.
func known(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case string:
		return v != plugin.UnknownStringValue
	case map[string]any:
		for _, inner := range v {
			if inner != nil && !known(inner) {
				return false
			}
		}
	case []any:
		for _, inner := range v {
			if inner != nil && !known(inner) {
				return false
			}
		}
	}
	return true
}
