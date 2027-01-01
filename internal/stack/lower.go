package stack

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// produced is a resource some producer returned, before resources are
// merged into the graph.
type produced struct {
	owner    string
	phase    ir.ResourcePhase
	resource *ir.Resource

	// mayInherit says the producer named the resource among those a member
	// of a parameterized environment may inherit (inheritSame).
	mayInherit bool
}

// produce records the resources a producer returned. phase is the
// producer's default for a resource that names none, and mayInherit are the
// IDs of those a member may inherit (registry.Lowered.MayInherit).
func (r *resolver) produce(owner string, phase ir.ResourcePhase, resources []*ir.Resource, mayInherit ...string) {
	for _, res := range resources {
		if res == nil {
			continue
		}
		r.produced = append(r.produced, produced{owner: owner, phase: phase, resource: res, mayInherit: slices.Contains(mayInherit, res.ID)})
	}
}

// lower asks each network platform for its resources and per-member runtime
// specs, then each deployable's platform for its resources and DNS records,
// then the DNS platform for the records' resources, and merges everything into
// the graph.
func (r *resolver) lower(out *ir.ResolvedEnvironment) {
	r.lowerNetworks(out)
	if r.failed() {
		return
	}
	var records []*ir.DNSRecord
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		d := r.deployables[name]
		ctx := r.platformContext(d)
		for _, other := range slices.Sorted(maps.Keys(r.deployables)) {
			ctx.Deployables = append(ctx.Deployables, cloneDeployable(r.deployables[other].res))
		}
		lowered, err := d.platform.Lower(ctx)
		var unrealizable *registry.UnrealizableError
		switch {
		case errors.As(err, &unrealizable):
			r.fail(CodeUnrealizable, "%s %s: platform %s cannot realize it: %v", d.res.Kind, name, d.platform.Name, err)
			continue
		case err != nil:
			r.fail(CodeLowering, "platform %s lowering %s: %v", d.platform.Name, name, err)
			continue
		}
		phase := ir.PhaseInfrastructure
		if d.res.Kind.RollsOut() {
			phase = ir.PhaseRollout
		}
		r.produce(name, phase, lowered.Resources, lowered.MayInherit...)
		r.readSecrets(out, name, d.platform.Name, lowered.Secrets)
		if lowered.Host != nil {
			h := *lowered.Host
			d.res.Host = &h
		}
		if len(lowered.Records) == 0 {
			continue
		}
		switch {
		case !d.res.Exposed:
			r.fail(CodeLowering, "platform %s returned DNS records for %s, which is not exposed", d.platform.Name, name)
			continue
		case r.env.domain == "":
			r.fail(CodeLowering, "platform %s returned DNS records for %s, but environment %s sets no domain", d.platform.Name, name, r.envName())
			continue
		}
		for _, rec := range lowered.Records {
			if rec == nil {
				continue
			}
			copied := *rec
			copied.Deployable = name
			where := fmt.Sprintf("platform %s names a DNS record of %s with", d.platform.Name, name)
			copied.Name = r.normalize(where, rec.Name)
			r.checkParameters(where, copied.Name)
			where = fmt.Sprintf("platform %s sets a DNS record of %s to", d.platform.Name, name)
			copied.Value = r.normalize(where, rec.Value)
			r.checkParameters(where, copied.Value)
			records = append(records, &copied)
		}
	}
	r.lowerDNS(out, records)
	if r.failed() {
		return
	}
	r.resolveGuests(out)
	r.mergeResources(out)
}

// lowerDNS places the environment's records on its DNS platform: the one
// the environment names, else the target's default, else ir.ManualDNS,
// whose records nothing writes (section 6.9).
func (r *resolver) lowerDNS(out *ir.ResolvedEnvironment, records []*ir.DNSRecord) {
	if r.env.domain == "" {
		return
	}
	dns := &ir.ResolvedDNS{Platform: r.target.DNS, Records: records}
	if r.env.dns != nil {
		dns.Platform = r.env.dns.Platform
		if len(r.env.dns.Values) > 0 {
			dns.Values = deepCopy(r.env.dns.Values).(map[string]any)
		}
	}
	if dns.Platform == "" {
		dns.Platform = ir.ManualDNS
	}
	out.DNS = dns
	if dns.Platform == ir.ManualDNS {
		return
	}
	spec, _ := r.reg.DNSPlatform(dns.Platform)
	newContext := func() registry.DNSContext {
		ctx := registry.DNSContext{Environment: r.stackEnvironment(), Values: deepCopy(dns.Values).(map[string]any)}
		if ctx.Values == nil {
			ctx.Values = map[string]any{}
		}
		return ctx
	}
	if spec.Credentials != nil {
		dns.Credentials = r.dnsCredentials(spec.Name, spec.Credentials(newContext()))
	}
	if len(records) == 0 {
		return
	}
	ctx := newContext()
	for _, rec := range records {
		copied := *rec
		copied.Name = deepCopy(rec.Name)
		copied.Value = deepCopy(rec.Value)
		ctx.Records = append(ctx.Records, copied)
	}
	resources, err := spec.Lower(ctx)
	if err != nil {
		r.fail(CodeLowering, "DNS platform %s: %v", spec.Name, err)
		return
	}
	r.produce("dns", ir.PhaseExposure, resources)
}

// envVarPattern is an environment variable's name, as a shell spells one.
var envVarPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// dnsCredentials checks the credentials a DNS platform names: each names a
// secret and an environment variable, and no two name the same of either,
// since a run sets one variable from one secret.
func (r *resolver) dnsCredentials(platform string, creds []ir.DNSCredential) []*ir.DNSCredential {
	var out []*ir.DNSCredential
	secrets, envs := map[string]bool{}, map[string]bool{}
	for _, c := range creds {
		switch {
		case c.Secret == "":
			r.fail(CodeLowering, "DNS platform %s names a credential with no secret", platform)
		case !envVarPattern.MatchString(c.Env):
			r.fail(CodeLowering, "DNS platform %s reads secret %s from environment variable %q, which is not a variable name", platform, c.Secret, c.Env)
		case secrets[c.Secret] || envs[c.Env]:
			r.fail(CodeLowering, "DNS platform %s names secret %s or environment variable %s for two credentials", platform, c.Secret, c.Env)
		default:
			secrets[c.Secret], envs[c.Env] = true, true
			copied := c
			out = append(out, &copied)
		}
	}
	return out
}

// mergeResources builds the graph from the produced resources. Two
// producers that return the same node share it; two that return different
// nodes under one ID fail. Each node's dependencies become the ones its
// producer named plus every node its properties reference. A node a member
// may inherit then becomes its parent's when that makes the same one
// (inheritSame).
func (r *resolver) mergeResources(out *ir.ResolvedEnvironment) {
	byID := map[string]*ir.Resource{}
	mayInherit := map[string]bool{}
	for _, p := range r.produced {
		src := p.resource
		if src.ID == "" || src.Type == "" {
			r.fail(CodeGraph, "%s produced a resource without an ID or a type", p.owner)
			continue
		}
		res := &ir.Resource{
			ID:             src.ID,
			Type:           src.Type,
			Phase:          src.Phase,
			Inherited:      src.Inherited,
			ExternalStack:  src.ExternalStack,
			ExternalOutput: src.ExternalOutput,
			Provider:       src.Provider,
			SecretOutputs:  slices.Clone(src.SecretOutputs),
			IgnoreChanges:  slices.Clone(src.IgnoreChanges),
			Expires:        src.Expires,
			ByProperties:   src.ByProperties,
			Owners:         []string{p.owner},
		}
		slices.Sort(res.SecretOutputs)
		res.SecretOutputs = slices.Compact(res.SecretOutputs)
		slices.Sort(res.IgnoreChanges)
		res.IgnoreChanges = slices.Compact(res.IgnoreChanges)
		if src.ReplacedBy != nil {
			replacedBy := *src.ReplacedBy
			res.ReplacedBy = &replacedBy
		}
		if res.Phase == "" {
			res.Phase = p.phase
		}
		if len(src.Properties) > 0 {
			normalized := r.normalize(fmt.Sprintf("%s gives resource %s properties holding", p.owner, src.ID), src.Properties)
			if normalized == nil {
				continue
			}
			props, ok := normalized.(map[string]any)
			if !ok {
				r.fail(CodeLowering, "%s gives resource %s properties that are not an object", p.owner, src.ID)
				continue
			}
			res.Properties = props
		}
		deps := slices.Clone(src.DependsOn)
		outputs, _ := ir.ValueRefs(res.Properties)
		for _, o := range outputs {
			deps = append(deps, o.Resource)
		}
		if res.ReplacedBy != nil {
			deps = append(deps, res.ReplacedBy.Resource)
		}
		slices.Sort(deps)
		res.DependsOn = slices.Compact(deps)
		if p.mayInherit {
			mayInherit[res.ID] = true
		}
		prev, ok := byID[res.ID]
		if !ok {
			byID[res.ID] = res
			continue
		}
		if !sameResource(prev, res) {
			r.fail(CodeGraph, "resource %s: %s and %s produce it differently", res.ID, strings.Join(prev.Owners, ", "), p.owner)
			continue
		}
		if !slices.Contains(prev.Owners, p.owner) {
			prev.Owners = append(prev.Owners, p.owner)
			slices.Sort(prev.Owners)
		}
	}
	r.inheritSame(byID, mayInherit)
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		out.Resources.Resources = append(out.Resources.Resources, byID[id])
	}
}

// inheritSame marks Inherited, in a member of a parameterized environment,
// each node of mayInherit that the parent's graph has too, with its type
// and properties. Two nodes that read alike are one only where what they
// read is, so a node that reads a parameter, or an output of a node the
// member makes, is the member's own. So is one that only a parameterized
// parent makes, which has no run for its members to share.
func (r *resolver) inheritSame(byID map[string]*ir.Resource, mayInherit map[string]bool) {
	if len(r.env.parameters) == 0 {
		return
	}
	own := func(id string) bool { return byID[id] == nil || !byID[id].Inherited }
	for _, id := range slices.Sorted(maps.Keys(mayInherit)) {
		res := byID[id]
		if res == nil || res.Inherited || res.ExternalStack != "" || (res.Provider != "" && own(res.Provider)) {
			continue
		}
		outputs, parameters := ir.ValueRefs(res.Properties)
		if len(parameters) > 0 || slices.ContainsFunc(outputs, func(o ir.Output) bool { return own(o.Resource) }) {
			continue
		}
		parent, err := r.parent()
		if err != nil {
			r.fail(CodeGraph, "resource %s may be one environment %s makes, which does not resolve: %v", id, r.env.chain[len(r.env.chain)-1].Extends, err)
			return
		}
		theirs := parent.Resources.Resource(id)
		if theirs == nil || theirs.Type != res.Type || (len(parent.Parameters) > 0 && !theirs.Inherited) {
			continue
		}
		res.Inherited = sameProperties(theirs, res)
	}
}

func sameProperties(a, b *ir.Resource) bool {
	pa, errA := json.Marshal(a.Properties)
	pb, errB := json.Marshal(b.Properties)
	return errA == nil && errB == nil && bytes.Equal(pa, pb)
}

func sameResource(a, b *ir.Resource) bool {
	if a.Type != b.Type || a.Phase != b.Phase || a.Inherited != b.Inherited || a.ExternalStack != b.ExternalStack || a.ExternalOutput != b.ExternalOutput || a.Provider != b.Provider || !slices.Equal(a.SecretOutputs, b.SecretOutputs) || !slices.Equal(a.DependsOn, b.DependsOn) {
		return false
	}
	if a.Expires != b.Expires || a.ByProperties != b.ByProperties || !slices.Equal(a.IgnoreChanges, b.IgnoreChanges) || (a.ReplacedBy == nil) != (b.ReplacedBy == nil) || (a.ReplacedBy != nil && *a.ReplacedBy != *b.ReplacedBy) {
		return false
	}
	return sameProperties(a, b)
}

// checkGraph runs the graph checks of validation level 3 (section 10):
// every dependency and referenced output names a node, every referenced
// parameter is declared, the graph has no cycle, every node's properties
// validate against the schema of its type, and every inherited node is a
// node of the parent environment.
func (r *resolver) checkGraph(out *ir.ResolvedEnvironment) {
	graph := out.Resources
	ids := map[string]*ir.Resource{}
	for _, res := range graph.Resources {
		ids[res.ID] = res
	}
	checkOutputs := func(where string, v any) {
		outputs, _ := ir.ValueRefs(v)
		for _, o := range outputs {
			if _, ok := ids[o.Resource]; !ok {
				r.fail(CodeGraph, "%s references output %s of resource %s, which no platform, connector or DNS platform produced", where, o.Name, o.Resource)
			}
		}
	}
	declaredConfigs := map[string]bool{}
	if out.DNS != nil {
		for _, c := range out.DNS.Credentials {
			if c != nil && c.Config != "" {
				declaredConfigs[c.Config] = true
			}
		}
	}
	for _, net := range out.Networks {
		if net == nil {
			continue
		}
		for _, c := range net.Credentials {
			if c != nil && c.Config != "" {
				declaredConfigs[c.Config] = true
			}
		}
	}
	for _, g := range out.Guests {
		for _, c := range g.Credentials {
			if c != nil && c.Config != "" {
				declaredConfigs[c.Config] = true
			}
		}
	}
	for _, res := range graph.Resources {
		if res.Phase.Rank() < 0 {
			r.fail(CodeGraph, "resource %s has phase %q (want %s, %s or %s)", res.ID, res.Phase, ir.PhaseInfrastructure, ir.PhaseRollout, ir.PhaseExposure)
		}
		if res.Provider != "" {
			if res.Provider == res.ID {
				r.fail(CodeGraph, "resource %s uses itself as its provider", res.ID)
			} else if _, ok := ids[res.Provider]; !ok {
				r.fail(CodeGraph, "resource %s uses provider %s, which no platform, connector, network or DNS platform produced", res.ID, res.Provider)
			}
		}
		for _, dep := range res.DependsOn {
			if dep == res.ID {
				r.fail(CodeGraph, "resource %s depends on itself", res.ID)
			} else if _, ok := ids[dep]; !ok {
				r.fail(CodeGraph, "resource %s depends on %s, which no platform, connector or DNS platform produced", res.ID, dep)
			}
		}
		r.checkParameters(fmt.Sprintf("resource %s references", res.ID), res.Properties)
		for _, cfg := range ir.ConfigRefs(res.Properties) {
			if !declaredConfigs[cfg] {
				r.fail(CodeGraph, "resource %s references secret config key %s, which no platform credential declares", res.ID, cfg)
			}
		}
		if res.ExternalStack != "" {
			if _, ok := r.env.uses[res.ExternalStack]; !ok {
				r.fail(CodeGraph, "resource %s references external stack %q, which environment %s does not declare in uses", res.ID, res.ExternalStack, r.envName())
			}
			continue
		}
		ok, err := r.reg.ValidateResource(res)
		switch {
		case !ok:
			r.fail(CodeGraph, "resource %s has type %s, which no registered target or DNS platform has a schema for", res.ID, res.Type)
		case err != nil:
			r.fail(CodeGraph, "resource %s (%s): %v", res.ID, res.Type, err)
		}
		if res.Inherited {
			r.checkInherited(res)
		}
	}
	for _, d := range out.Deployables {
		checkOutputs(fmt.Sprintf("the address of %s", d.Name), d.Address)
		checkOutputs(fmt.Sprintf("the name of %s", d.Name), d.ResourceName)
		for _, b := range d.Bindings {
			checkOutputs(fmt.Sprintf("binding %s of %s", b.Field, d.Name), b.Value)
		}
		for _, att := range d.Networks {
			if att != nil && att.Runtime != nil {
				checkOutputs(fmt.Sprintf("network %s runtime env of %s", att.Network, d.Name), att.Runtime.Env)
				for _, sec := range att.Runtime.Secrets {
					checkOutputs(fmt.Sprintf("network %s runtime secret %s of %s", att.Network, sec.Env, d.Name), sec.Value)
				}
			}
		}
	}
	if out.DNS != nil {
		for _, rec := range out.DNS.Records {
			checkOutputs(fmt.Sprintf("a DNS record of %s", rec.Deployable), []any{rec.Name, rec.Value})
		}
	}
	if cycle := findCycle(graph); cycle != nil {
		r.fail(CodeGraph, "resources depend on each other in a cycle: %s", strings.Join(cycle, " -> "))
	}
}

// checkInherited checks that an inherited node is a node of the same type
// in the parent environment's graph.
func (r *resolver) checkInherited(res *ir.Resource) {
	env := r.env.chain[len(r.env.chain)-1]
	if env.Extends == "" {
		r.fail(CodeGraph, "resource %s is inherited, but environment %s extends no environment", res.ID, env.Name)
		return
	}
	parent, err := r.parent()
	if err != nil {
		r.fail(CodeGraph, "resource %s is inherited from environment %s, which does not resolve: %v", res.ID, env.Extends, err)
		return
	}
	theirs := parent.Resources.Resource(res.ID)
	switch {
	case theirs == nil:
		r.fail(CodeGraph, "resource %s is inherited, but environment %s has no such resource", res.ID, env.Extends)
	case theirs.Type != res.Type:
		r.fail(CodeGraph, "resource %s is inherited as a %s, but in environment %s it is a %s", res.ID, res.Type, env.Extends, theirs.Type)
	}
}

// parent resolves the parent environment once.
func (r *resolver) parent() (*ir.ResolvedEnvironment, error) {
	if r.parentEnv == nil && r.parentErr == nil {
		env := r.env.chain[len(r.env.chain)-1]
		r.parentEnv, r.parentErr = Resolve(r.reg, Input{Stack: r.stack, Services: r.in.Services, Environment: env.Extends})
	}
	return r.parentEnv, r.parentErr
}

// findCycle returns the IDs of one dependency cycle, the first repeated at
// the end, or nil.
func findCycle(graph *ir.ResourceGraph) []string {
	const (
		unvisited = iota
		visiting
		done
	)
	state := map[string]int{}
	var stack []string
	var cycle []string
	var visit func(id string) bool
	visit = func(id string) bool {
		state[id] = visiting
		stack = append(stack, id)
		res := graph.Resource(id)
		if res != nil {
			deps := res.DependsOn
			if res.Provider != "" {
				deps = append([]string{res.Provider}, deps...)
			}
			for _, dep := range deps {
				if graph.Resource(dep) == nil {
					continue
				}
				switch state[dep] {
				case visiting:
					start := slices.Index(stack, dep)
					cycle = append(slices.Clone(stack[start:]), dep)
					return true
				case unvisited:
					if visit(dep) {
						return true
					}
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[id] = done
		return false
	}
	for _, res := range graph.Resources {
		if state[res.ID] == unvisited && visit(res.ID) {
			return cycle
		}
	}
	return nil
}

// policyView is a copy of the resolved environment for a policy rule, so
// a rule cannot change the result.
func policyView(out *ir.ResolvedEnvironment) (*ir.ResolvedEnvironment, error) {
	data, err := Marshal(out)
	if err != nil {
		return nil, err
	}
	return Unmarshal(data)
}

// checkPolicies runs the target's policy rules over the resolved
// environment, and each guest provider's target's rules over that
// provider's part of it (D63, issue #643): each rule sees its own
// provider's deployables and nodes, and leaves another provider's alone
// (providerView).
func (r *resolver) checkPolicies(out *ir.ResolvedEnvironment) {
	run := func(target registry.TargetSpec, provider, subject string) {
		for _, rule := range target.Policies {
			view, err := policyView(out)
			if !rule.Whole {
				view, err = providerView(out, provider)
			}
			if err != nil {
				r.fail(CodePolicy, "target %s policy %s%s: %v", target.Name, rule.Name, subject, err)
				continue
			}
			for _, msg := range rule.Check(view) {
				r.fail(CodePolicy, "target %s policy %s%s: %s", target.Name, rule.Name, subject, msg)
			}
		}
	}
	run(r.target, "", "")
	for _, g := range out.Guests {
		target, ok := r.reg.Target(g.Target)
		if g.Target == "" || !ok {
			continue
		}
		run(target, g.Provider, fmt.Sprintf(" (guest provider %s)", g.Provider))
	}
}
