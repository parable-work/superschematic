package stack

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// namePattern is the shape of a stack, environment or deployable name: it
// is a path segment of environment.json and a part of edge and resource
// IDs.
var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// parameterPattern is the shape of a parameter name.
var parameterPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Resolve resolves in.Environment of in.Stack against the platforms,
// connectors, targets and DNS platforms reg holds. It returns the resolved
// environment, or an *Errors with every failure it found. reg must be
// finalized.
func Resolve(reg *registry.Registry, in Input) (*ir.ResolvedEnvironment, error) {
	if in.Stack == nil {
		return nil, &Errors{Environment: in.Environment, List: []Error{{Code: CodeInvalidStack, Message: "no stack to resolve"}}}
	}
	if err := in.FieldNames.Validate(); err != nil {
		return nil, &Errors{Stack: in.Stack.Name, Environment: in.Environment, List: []Error{{Code: CodeInvalidStack, Message: err.Error()}}}
	}
	r := newResolver(reg, in)
	env := r.resolve()
	if len(r.errs.List) > 0 {
		return nil, r.errs
	}
	return env, nil
}

// Servers returns the servers of in.Stack, which no environment changes:
// each declared server and the default server of every API service the
// stack reaches and no declared server serves (section 3.2), sorted by
// name. Each has its Name, Declared, Services sorted by name, Calls,
// Buckets, MemoryStores and Language; the rest is the environment's to resolve. in.Environment is
// not read. The error is an *Errors with every failure found among the
// checks that decide the servers.
func Servers(in Input) ([]*ir.ResolvedDeployable, error) {
	if in.Stack == nil {
		return nil, &Errors{List: []Error{{Code: CodeInvalidStack, Message: "no stack to read servers from"}}}
	}
	in.Environment = ""
	r := newResolver(nil, in)
	r.indexServices()
	r.collectMembers()
	r.declareDeployables()
	r.defaultDeployables()
	r.resolveCalls()
	r.resolveBuckets()
	r.resolveMemoryStores()
	var servers []*ir.ResolvedDeployable
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		res := r.deployables[name].res
		if res.Kind != ir.DeployableServer {
			continue
		}
		slices.SortFunc(res.Services, func(a, b ir.ServiceRef) int { return strings.Compare(a.Name, b.Name) })
		res.Language, _ = r.serverLanguage(res)
		servers = append(servers, res)
	}
	if r.failed() {
		return nil, r.errs
	}
	return servers, nil
}

// Jobs returns the jobs of in.Stack, which no environment changes: a job
// per `@job` of every API service the stack reaches (D52), sorted by name.
// Each has its Name, Services (its API), Calls, Buckets and MemoryStores (its API's),
// Language and Job's API and Name; the rest is the environment's to
// resolve.
// in.Environment is not read. The error is an *Errors with every failure
// found among the checks that decide the jobs.
func Jobs(in Input) ([]*ir.ResolvedDeployable, error) {
	if in.Stack == nil {
		return nil, &Errors{List: []Error{{Code: CodeInvalidStack, Message: "no stack to read jobs from"}}}
	}
	in.Environment = ""
	r := newResolver(nil, in)
	r.indexServices()
	r.collectMembers()
	r.declareDeployables()
	r.defaultDeployables()
	r.resolveCalls()
	r.resolveBuckets()
	r.resolveMemoryStores()
	var jobs []*ir.ResolvedDeployable
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		res := r.deployables[name].res
		if res.Kind != ir.DeployableJob {
			continue
		}
		res.Language, _ = r.serverLanguage(res)
		jobs = append(jobs, res)
	}
	if r.failed() {
		return nil, r.errs
	}
	return jobs, nil
}

func newResolver(reg *registry.Registry, in Input) *resolver {
	return &resolver{
		reg:         reg,
		in:          in,
		stack:       in.Stack,
		services:    map[string]*Service{},
		members:     map[string]bool{},
		declared:    map[string]*ir.DeployableDecl{},
		deployables: map[string]*deployable{},
		byService:   map[string]string{},
		byJob:       map[string]string{},
		disabled:    map[string]*ir.DisabledDeployable{},
		edges:       map[string]*edge{},
		errs:        &Errors{Stack: in.Stack.Name, Environment: in.Environment},
	}
}

// resolver is one resolution's state.
type resolver struct {
	reg   *registry.Registry
	in    Input
	stack *ir.Stack
	errs  *Errors

	services map[string]*Service
	// members are the services the stack reaches.
	members map[string]bool
	// declared are the declared deployables by name.
	declared map[string]*ir.DeployableDecl

	env    effectiveEnv
	target registry.TargetSpec

	deployables map[string]*deployable
	// byService maps a member service to the deployable that hosts or
	// serves it; byJob maps a job, `<api>/<job>`, to its deployable, and
	// byWorker a worker, `<api>/<worker>` (D53), byDeriver a deriver,
	// `<api>/<deriver>` (D74), and byApp an app, `<api>/<app>` (D78).
	byService map[string]string
	byJob     map[string]string
	byWorker  map[string]string
	byDeriver map[string]string
	byApp     map[string]string
	edges     map[string]*edge
	// disabled are the deployables the environment's settings turn off,
	// by name: memory stores with `enabled: false` (D75), which
	// disableDeployables takes out of deployables.
	disabled map[string]*ir.DisabledDeployable

	// produced are the resources producers returned, in order.
	produced []produced
	// parentEnv is the parent environment, resolved once for the inherited
	// nodes' check.
	parentEnv *ir.ResolvedEnvironment
	parentErr error
	// rolloutWaves are the rollout waves of the servers and jobs, callees
	// first.
	rolloutWaves map[string]int
	// unplaced are the apps the environment turns off on a target that
	// places no app, which dropUnplaced leaves out of it (D78).
	unplaced []string

	// networks are the enabled private networks of this environment, keyed by
	// @network class name; disabledNetworks records networks explicitly set to
	// enabled: false; nextForwardPort tracks deterministic 18000+ localhost
	// port allocation per deployable across peer forwards and private EdgeHTTP.
	networks         map[string]*resolvedNetwork
	disabledNetworks map[string]bool
	nextForwardPort  map[string]int

	// externalServices maps an API service name provided by `@environment({ uses })`
	// to its external stack binding so collectMembers and deriveEdges treat it
	// as an external target rather than deploying a second copy locally.
	externalServices map[string]externalServiceRef
}

type externalServiceRef struct {
	alias string
	use   *ir.StackUse
	ref   ir.ServiceRef
}

// deployable is one deployable while it is resolved.
type deployable struct {
	res      *ir.ResolvedDeployable
	decl     *ir.DeployableDecl
	settings settings
	// baseValues are the platform settings the deployable has in the
	// environment a parameterized one's members share the resources of
	// (registry.PlatformContext.BaseSettings), nil when that sets none.
	baseValues map[string]any
	platform   registry.PlatformSpec
	// fields are a server's or a job's config fields by name.
	fields map[string]*field
	// job is a job's declaration, nil for every other kind.
	job *ir.Job
	// worker is a worker's declaration, nil for every other kind (D53).
	worker *ir.Worker
	// deriver is a deriver's declaration, nil for every other kind (D74).
	deriver *ir.Deriver
	// app is an app's declaration, nil for every other kind (D78).
	app *ir.App
}

// settings are a deployable's settings merged over the environment chain.
type settings struct {
	platform string
	dialect  string
	values   map[string]any
	env      map[string]ir.EnvValue
	// envFrom names the environment that set each env key.
	envFrom map[string]string
	// inherited are a job's env keys taken from its API's server, which a
	// job whose fields lack one leaves out rather than refuses.
	inherited map[string]bool

	// schedule, timeZone, enabled and onDeploy are a job's: what the
	// environment chain sets, the later over the earlier. scheduleFrom
	// names the environment that set each.
	schedule, timeZone string
	enabled, onDeploy  *bool
	scheduleFrom       map[string]string

	// instances, maxInstances and concurrency are a worker's, with
	// enabled: what the environment chain sets, the later over the
	// earlier. workerFrom names the environment that set each (D53). A
	// deriver takes enabled, instances and concurrency (D74). An app takes
	// enabled alone (D78).
	instances, maxInstances, concurrency *int
	workerFrom                           map[string]string

	// mode, idle and tick are a worker's (D145): how it runs, how long one
	// in drain mode waits idle before it exits, and how often a scheduled
	// fallback sweep runs.
	mode, idle, tick string

	// models and dailyCostCap are a deriver's (#651): its model labels'
	// provider models, merged label by label over the chain, the later over
	// the earlier, and the cap on what its answers cost in a day.
	// modelsFrom names the environment that mapped each label.
	models       map[string]string
	modelsFrom   map[string]string
	dailyCostCap *int64

	// externalCallers are a server's callers from outside the stack by
	// name (#1409), the later environment of the chain over the earlier,
	// and callersFrom names the environment that set each.
	externalCallers map[string]*ir.ExternalCaller
	callersFrom     map[string]string
}

// effectiveEnv is an environment with its parents' values merged in.
type effectiveEnv struct {
	// chain is the environment and its ancestors, the root first.
	chain      []*ir.Environment
	target     string
	values     map[string]any
	domain     string
	dns        *ir.DNSPlacement
	networks   map[string]*effectiveNetwork
	uses       map[string]*ir.StackUse
	parameters []string
}

func (r *resolver) fail(code Code, format string, args ...any) {
	r.errs.List = append(r.errs.List, Error{Code: code, Message: fmt.Sprintf(format, args...)})
}

func (r *resolver) failed() bool { return len(r.errs.List) > 0 }

// resolve runs the stages in order. A stage that needs a sound model stops
// at the first stage that failed, so the model checks all report before any
// platform runs.
func (r *resolver) resolve() *ir.ResolvedEnvironment {
	r.indexServices()
	if !r.resolveEnvironment() {
		return nil
	}
	r.resolveTarget()
	r.collectMembers()
	r.declareDeployables()
	r.defaultDeployables()
	r.defaultWorkers()
	r.defaultDerivers()
	r.defaultApps()
	r.resolvePrebuiltImages()
	r.resolveImages()
	r.applySettings()
	r.disableDeployables()
	r.place()
	r.checkImages()
	r.checkIdentityDatabases()
	r.expose()
	r.dropUnplaced()
	r.resolveCalls()
	r.resolveBuckets()
	r.resolveMemoryStores()
	r.resolveOrigins()
	r.checkCalls()
	r.scheduleJobs()
	r.runWorkers()
	r.checkBehaviorQueues()
	r.runDerivers()
	r.runApps()
	r.resolveNetworks()
	if r.failed() {
		return nil
	}
	r.nameDeployables()
	r.deriveEdges()
	r.wakeWorkers()
	r.checkDatabaseDialects()
	r.orderRollout()
	r.bindConfig()
	r.checkFieldKeys()
	r.resolveProviders()
	if r.failed() {
		return nil
	}
	out := r.output()
	r.connectEdges()
	r.checkOriginURLs()
	if r.failed() {
		return nil
	}
	r.lower(out)
	if r.failed() {
		return nil
	}
	r.checkGraph(out)
	if r.failed() {
		return nil
	}
	r.order(out)
	if r.failed() {
		return nil
	}
	r.checkPolicies(out)
	return out
}

func (r *resolver) indexServices() {
	for i := range r.in.Services {
		svc := &r.in.Services[i]
		if _, dup := r.services[svc.Name]; dup {
			r.fail(CodeInvalidStack, "service %s is given twice", svc.Name)
			continue
		}
		r.services[svc.Name] = svc
	}
	if !namePattern.MatchString(r.stack.Name) {
		r.fail(CodeInvalidStack, "stack name %q must be letters, digits, hyphens and underscores", r.stack.Name)
	}
}

// resolveEnvironment finds the environment, walks its `extends` chain and
// merges the chain's values. It returns false when there is no environment
// to resolve.
func (r *resolver) resolveEnvironment() bool {
	seenNames := map[string]bool{}
	for _, env := range r.stack.Environments {
		if env == nil {
			continue
		}
		if !namePattern.MatchString(env.Name) {
			r.fail(CodeInvalidStack, "environment name %q must be letters, digits, hyphens and underscores", env.Name)
		}
		if seenNames[env.Name] {
			r.fail(CodeInvalidStack, "stack %s declares environment %s twice", r.stack.Name, env.Name)
		}
		seenNames[env.Name] = true
	}
	env := r.stack.Environment(r.in.Environment)
	if env == nil {
		r.fail(CodeInvalidStack, "stack %s has no environment %s", r.stack.Name, r.in.Environment)
		return false
	}
	var chain []*ir.Environment
	visiting := map[string]bool{}
	for cur := env; cur != nil; {
		if visiting[cur.Name] {
			r.fail(CodeInvalidStack, "environment %s extends itself through %s", env.Name, cur.Name)
			return false
		}
		visiting[cur.Name] = true
		chain = append([]*ir.Environment{cur}, chain...)
		if cur.Extends == "" {
			break
		}
		parent := r.stack.Environment(cur.Extends)
		if parent == nil {
			r.fail(CodeInvalidStack, "environment %s extends %s, which stack %s does not declare", cur.Name, cur.Extends, r.stack.Name)
			return false
		}
		cur = parent
	}
	eff := effectiveEnv{
		chain:    chain,
		values:   map[string]any{},
		networks: map[string]*effectiveNetwork{},
		uses:     map[string]*ir.StackUse{},
	}
	seenParams := map[string]bool{}
	for _, e := range chain {
		if e.Target != "" {
			eff.target = e.Target
		}
		for key, value := range e.Values {
			eff.values[key] = deepCopy(value)
		}
		if e.Domain != "" {
			eff.domain = e.Domain
		}
		if e.DNS != nil {
			eff.dns = e.DNS
		}
		seenNet := map[string]bool{}
		for _, np := range e.Networks {
			if np == nil {
				continue
			}
			if np.Of == "" {
				r.fail(CodeInvalidStack, "environment %s has a networks entry with no network class", e.Name)
				continue
			}
			if seenNet[np.Of] {
				r.fail(CodeInvalidStack, "environment %s places network %s twice", e.Name, np.Of)
				continue
			}
			seenNet[np.Of] = true
			cur, ok := eff.networks[np.Of]
			if !ok {
				cur = &effectiveNetwork{of: np.Of, enabled: true, values: map[string]any{}, from: e.Name}
				eff.networks[np.Of] = cur
			}
			cur.from = e.Name
			if np.Enabled != nil {
				cur.enabled = *np.Enabled
			}
			if np.Provider != "" {
				if cur.provider != "" && cur.provider != np.Provider {
					cur.values = map[string]any{}
				}
				cur.provider = np.Provider
			}
			for key, value := range np.Values {
				cur.values[key] = deepCopy(value)
			}
		}
		for _, param := range e.Parameters {
			if !parameterPattern.MatchString(param) {
				r.fail(CodeInvalidStack, "environment %s declares parameter %q; a parameter name is a letter or underscore and then letters, digits and underscores", e.Name, param)
				continue
			}
			if seenParams[param] {
				r.fail(CodeInvalidStack, "environment %s declares parameter %s, which it already has", e.Name, param)
				continue
			}
			seenParams[param] = true
			eff.parameters = append(eff.parameters, param)
		}
		for _, alias := range slices.Sorted(maps.Keys(e.Uses)) {
			u := e.Uses[alias]
			if u == nil {
				continue
			}
			copied := *u
			copied.Services = slices.Clone(u.Services)
			eff.uses[alias] = &copied
		}
	}
	r.externalServices = map[string]externalServiceRef{}
	for _, alias := range slices.Sorted(maps.Keys(eff.uses)) {
		u := eff.uses[alias]
		if !namePattern.MatchString(alias) {
			r.fail(CodeInvalidStack, "environment %s uses alias %q must be letters, digits, hyphens and underscores", env.Name, alias)
			continue
		}
		if u.URL == "" && (u.Stack == "" || u.Environment == "") {
			r.fail(CodeInvalidStack, "environment %s uses.%s must set either url or both stack and environment", env.Name, alias)
			continue
		}
		for _, svcRef := range u.Services {
			if svcRef.Name == "" {
				continue
			}
			if prev, dup := r.externalServices[svcRef.Name]; dup {
				r.fail(CodeInvalidStack, "environment %s provides service %s in both uses.%s and uses.%s", env.Name, svcRef.Name, prev.alias, alias)
				continue
			}
			r.externalServices[svcRef.Name] = externalServiceRef{alias: alias, use: u, ref: svcRef}
		}
	}
	if eff.dns != nil && eff.domain == "" {
		r.fail(CodeInvalidStack, "environment %s places DNS on %s but sets no domain", env.Name, eff.dns.Platform)
	}
	r.env = eff
	return true
}

func (r *resolver) envName() string { return r.in.Environment }

func (r *resolver) resolveTarget() {
	if r.env.target == "" {
		r.fail(CodeUnknownTarget, "environment %s names no target", r.envName())
		return
	}
	target, ok := r.reg.Target(r.env.target)
	if !ok {
		r.fail(CodeUnknownTarget, "environment %s names target %s, which is not registered (registered targets: %v)", r.envName(), r.env.target, r.reg.Targets())
		return
	}
	r.target = target
	if err := target.ValidateValues(r.env.values); err != nil {
		r.fail(CodeInvalidValues, "environment %s: values for target %s: %v", r.envName(), target.Name, err)
	}
	if r.env.domain == "" {
		return
	}
	platform := target.DNS
	var values map[string]any
	if r.env.dns != nil {
		platform, values = r.env.dns.Platform, r.env.dns.Values
	}
	switch platform {
	case "", ir.ManualDNS:
		if len(values) > 0 {
			r.fail(CodeInvalidValues, "environment %s sets values for DNS, but no DNS platform holds its records", r.envName())
		}
		return
	}
	dns, ok := r.reg.DNSPlatform(platform)
	if !ok {
		r.fail(CodeUnknownPlatform, "environment %s places DNS on %s, which is not a registered DNS platform (registered DNS platforms: %v)", r.envName(), platform, r.reg.DNSPlatforms())
		return
	}
	if err := dns.ValidateValues(values); err != nil {
		r.fail(CodeInvalidValues, "environment %s: values for DNS platform %s: %v", r.envName(), dns.Name, err)
	}
}

// checkRef checks a handle: it names a service the input gives, of the
// kind it claims, and of one of the kinds its place takes.
func (r *resolver) checkRef(where string, ref ir.ServiceRef, want ...ir.SchemaKind) bool {
	svc, ok := r.services[ref.Name]
	if !ok {
		r.fail(CodeUnknownService, "%s names service %s, which is not among the stack's services", where, ref.Name)
		return false
	}
	if ref.Kind != svc.Kind {
		r.fail(CodeKindMismatch, "%s holds a handle to %s of kind %s, but %s is a %s service", where, ref.Name, ref.Kind, ref.Name, svc.Kind)
		return false
	}
	if len(want) > 0 && !slices.Contains(want, svc.Kind) {
		r.fail(CodeKindMismatch, "%s names %s, a %s service; it takes %s", where, ref.Name, svc.Kind, kindList(want))
		return false
	}
	return true
}

func kindList(kinds []ir.SchemaKind) string {
	names := make([]string, len(kinds))
	for i, kind := range kinds {
		names[i] = string(kind) + " services"
	}
	return strings.Join(names, " or ")
}

// collectMembers finds the services the stack reaches: its entry points,
// the services its declared deployables name, and everything those reach
// through `authDb`, DB dependencies, `calls`, `buckets` and
// `memoryStores` (section 4.1, D54, D75).
func (r *resolver) collectMembers() {
	var queue []string
	add := func(name string) {
		if !r.members[name] {
			r.members[name] = true
			queue = append(queue, name)
		}
	}
	for _, ref := range r.stack.Deploy {
		if r.checkRef("deploy", ref, ir.SchemaKindAPI, ir.SchemaKindDB, ir.SchemaKindSite) {
			add(ref.Name)
		}
	}
	// The search database joins the stack (#740).
	if ref := r.stack.Search; ref != nil && r.checkRef("search", *ref, ir.SchemaKindDB) {
		add(ref.Name)
	}
	for _, decl := range r.stack.Deployables {
		if decl == nil {
			continue
		}
		for _, ref := range decl.Serves {
			if r.checkRef(fmt.Sprintf("server %s serves", decl.Name), ref, ir.SchemaKindAPI) {
				add(ref.Name)
			}
		}
		for _, ref := range decl.Hosts {
			if r.checkRef(fmt.Sprintf("database %s hosts", decl.Name), ref, ir.SchemaKindDB) {
				add(ref.Name)
			}
		}
	}
	for len(queue) > 0 {
		svc := r.services[queue[0]]
		queue = queue[1:]
		if svc.Kind == ir.SchemaKindSite {
			// A site reaches the APIs it calls (D55), unless provided externally by `uses`.
			for _, ref := range svc.Calls {
				if _, ext := r.externalServices[ref.Name]; ext {
					continue
				}
				if r.checkRef(fmt.Sprintf("site %s calls", svc.Name), ref, ir.SchemaKindAPI) {
					add(ref.Name)
				}
			}
			continue
		}
		if svc.Kind != ir.SchemaKindAPI {
			continue
		}
		if svc.AuthDB != nil && r.checkRef(fmt.Sprintf("service %s authDb", svc.Name), *svc.AuthDB, ir.SchemaKindDB) {
			add(svc.AuthDB.Name)
		}
		for _, dep := range svc.Dependencies {
			if dep.Kind != ir.SchemaKindDB {
				// Only DB dependencies join the stack; a handle of another
				// kind is still checked against a service the input gives.
				if other, ok := r.services[dep.Name]; ok && other.Kind != dep.Kind {
					r.checkRef(fmt.Sprintf("service %s dependencies", svc.Name), dep)
				}
				continue
			}
			if r.checkRef(fmt.Sprintf("service %s dependencies", svc.Name), dep, ir.SchemaKindDB) {
				add(dep.Name)
			}
		}
		for _, ref := range svc.Calls {
			if _, ext := r.externalServices[ref.Name]; ext {
				continue
			}
			if r.checkRef(fmt.Sprintf("service %s calls", svc.Name), ref, ir.SchemaKindAPI) {
				add(ref.Name)
			}
		}
		for _, ref := range svc.Buckets {
			if r.checkRef(fmt.Sprintf("service %s buckets", svc.Name), ref, ir.SchemaKindBucket) {
				add(ref.Name)
			}
		}
		for _, ref := range svc.MemoryStores {
			if r.checkRef(fmt.Sprintf("service %s memoryStores", svc.Name), ref, ir.SchemaKindMemoryStore) {
				add(ref.Name)
			}
		}
	}
}

// declareDeployables records the declared deployables and the services
// each claims.
func (r *resolver) declareDeployables() {
	for _, decl := range r.stack.Deployables {
		if decl == nil {
			continue
		}
		if !namePattern.MatchString(decl.Name) {
			r.fail(CodeInvalidStack, "deployable name %q must be letters, digits, hyphens and underscores", decl.Name)
			continue
		}
		if _, dup := r.declared[decl.Name]; dup {
			r.fail(CodeInvalidStack, "stack %s declares deployable %s twice", r.stack.Name, decl.Name)
			continue
		}
		r.declared[decl.Name] = decl
		var claims []ir.ServiceRef
		switch decl.Kind {
		case ir.DeployableServer:
			if len(decl.Serves) == 0 {
				r.fail(CodeInvalidStack, "server %s serves no API", decl.Name)
			}
			if len(decl.Hosts) > 0 {
				r.fail(CodeInvalidStack, "server %s hosts DB schemas; a database hosts them", decl.Name)
			}
			claims = decl.Serves
		case ir.DeployableDatabase:
			if len(decl.Hosts) == 0 {
				r.fail(CodeInvalidStack, "database %s hosts no DB schema", decl.Name)
			}
			if len(decl.Serves) > 0 {
				r.fail(CodeInvalidStack, "database %s serves APIs; a server does", decl.Name)
			}
			claims = decl.Hosts
		default:
			r.fail(CodeInvalidStack, "deployable %s has kind %q (want %s or %s)", decl.Name, decl.Kind, ir.DeployableDatabase, ir.DeployableServer)
			continue
		}
		d := &deployable{
			res:  &ir.ResolvedDeployable{Name: decl.Name, Kind: decl.Kind, Declared: true},
			decl: decl,
		}
		r.deployables[decl.Name] = d
		for _, ref := range claims {
			svc, ok := r.services[ref.Name]
			if !ok || svc.Kind != ref.Kind {
				continue // collectMembers reported it
			}
			if prev, dup := r.byService[ref.Name]; dup {
				r.fail(CodeInvalidStack, "%s is claimed by both %s and %s; a service runs in one deployable", ref.Name, prev, decl.Name)
				continue
			}
			r.byService[ref.Name] = decl.Name
			d.res.Services = append(d.res.Services, ir.ServiceRef{Name: svc.Name, Kind: svc.Kind})
		}
	}
}

// defaultDeployables gives each member API service no declared server
// serves a server of its own, each member DB service no declared database
// hosts a database of its own (section 3.2), each member Bucket service a
// bucket of its own (D54), and each member MemoryStore service a memory
// store of its own (D75). Then each job of a
// member API service is a job of its own, named after its API and its
// class (ir.JobDeployableName, D52).
func (r *resolver) defaultDeployables() {
	for _, name := range slices.Sorted(maps.Keys(r.members)) {
		if _, claimed := r.byService[name]; claimed {
			continue
		}
		svc := r.services[name]
		var kind ir.DeployableKind
		switch svc.Kind {
		case ir.SchemaKindAPI:
			kind = ir.DeployableServer
		case ir.SchemaKindDB:
			kind = ir.DeployableDatabase
		case ir.SchemaKindSite:
			// Each Site service is a site of its own (D55).
			kind = ir.DeployableSite
		case ir.SchemaKindBucket:
			kind = ir.DeployableBucket
		case ir.SchemaKindMemoryStore:
			kind = ir.DeployableMemoryStore
		default:
			continue
		}
		if _, clash := r.deployables[name]; clash {
			r.fail(CodeInvalidStack, "the default %s of %s would be named %s, like the declared deployable %s", kind, name, name, name)
			continue
		}
		res := &ir.ResolvedDeployable{
			Name:     name,
			Kind:     kind,
			Services: []ir.ServiceRef{{Name: svc.Name, Kind: svc.Kind}},
		}
		if kind == ir.DeployableSite {
			if svc.Site == nil {
				r.fail(CodeInvalidStack, "site %s: the stack's inputs say nothing of how it builds or where its code is", name)
				continue
			}
			site := *svc.Site
			res.Site = &site
		}
		r.deployables[name] = &deployable{res: res}
		r.byService[name] = name
	}
	for _, name := range slices.Sorted(maps.Keys(r.members)) {
		svc := r.services[name]
		if svc.Kind != ir.SchemaKindAPI {
			continue
		}
		for i := range svc.Jobs {
			job := &svc.Jobs[i]
			key := name + "/" + job.Name
			if _, dup := r.byJob[key]; dup {
				r.fail(CodeInvalidStack, "service %s declares job %s twice", name, job.Name)
				continue
			}
			jobName := ir.JobDeployableName(name, job.Name)
			if !namePattern.MatchString(jobName) {
				r.fail(CodeInvalidStack, "job %s of %s would be named %q; a deployable's name is letters, digits, hyphens and underscores", job.Name, name, jobName)
				continue
			}
			if other, clash := r.deployables[jobName]; clash {
				r.fail(CodeInvalidStack, "job %s of %s would be named %s, like the %s %s; rename the job or the %s", job.Name, name, jobName, other.res.Kind, jobName, other.res.Kind)
				continue
			}
			r.deployables[jobName] = &deployable{
				res: &ir.ResolvedDeployable{
					Name:     jobName,
					Kind:     ir.DeployableJob,
					Services: []ir.ServiceRef{{Name: svc.Name, Kind: svc.Kind}},
					Job:      &ir.ResolvedJob{API: name, Name: job.Name},
				},
				job: job,
			}
			r.byJob[key] = jobName
		}
	}
}

// resolveDeployableRef finds the deployable a settings `of` or an
// `expose` entry names.
func (r *resolver) resolveDeployableRef(where string, ref ir.DeployableRef) (*deployable, bool) {
	switch {
	case ref.Service != nil && ref.Deployable != "":
		r.fail(CodeInvalidStack, "%s names both service %s and deployable %s", where, ref.Service.Name, ref.Deployable)
		return nil, false
	case ref.App != "":
		return r.resolveAppRef(where, ref)
	case ref.Deriver != "":
		return r.resolveDeriverRef(where, ref)
	case ref.Worker != "":
		return r.resolveWorkerRef(where, ref)
	case ref.Job != "" && ref.Service == nil:
		r.fail(CodeInvalidStack, "%s names job %s but no API service; a job is named beside its API's handle", where, ref.Job)
		return nil, false
	case ref.Job != "":
		if !r.checkRef(where, *ref.Service, ir.SchemaKindAPI) {
			return nil, false
		}
		if !r.members[ref.Service.Name] {
			r.fail(CodeUnknownDeployable, "%s names service %s, which is not in stack %s", where, ref.Service.Name, r.stack.Name)
			return nil, false
		}
		name, ok := r.byJob[ref.Service.Name+"/"+ref.Job]
		if !ok {
			var jobs []string
			for _, job := range r.services[ref.Service.Name].Jobs {
				jobs = append(jobs, job.Name)
			}
			declared := "none"
			if len(jobs) > 0 {
				declared = strings.Join(jobs, ", ")
			}
			r.fail(CodeUnknownDeployable, "%s names job %s of %s, which declares no such @job class (its jobs: %s)", where, ref.Job, ref.Service.Name, declared)
			return nil, false
		}
		return r.deployables[name], true
	case ref.Service != nil:
		if !r.checkRef(where, *ref.Service, ir.SchemaKindAPI, ir.SchemaKindDB, ir.SchemaKindSite, ir.SchemaKindBucket, ir.SchemaKindMemoryStore) {
			return nil, false
		}
		name, ok := r.byService[ref.Service.Name]
		if !ok {
			r.fail(CodeUnknownDeployable, "%s names service %s, which is not in stack %s", where, ref.Service.Name, r.stack.Name)
			return nil, false
		}
		return r.deployables[name], true
	case ref.Deployable != "":
		if _, ok := r.declared[ref.Deployable]; !ok {
			r.fail(CodeUnknownDeployable, "%s names deployable %s, which stack %s does not declare", where, ref.Deployable, r.stack.Name)
			return nil, false
		}
		d, ok := r.deployables[ref.Deployable]
		return d, ok
	}
	r.fail(CodeInvalidStack, "%s names no service and no deployable", where)
	return nil, false
}

// applySettings merges each deployable's settings over the environment
// chain, the root first: a later platform replaces an earlier one, and
// values and env keys merge key by key.
func (r *resolver) applySettings() {
	member := false
	for _, env := range r.env.chain {
		if len(env.Parameters) > 0 && !member {
			// What is merged so far is the base's (stackEnvironment).
			member = true
			for _, d := range r.deployables {
				if d.settings.values != nil {
					d.baseValues = deepCopy(d.settings.values).(map[string]any)
				}
			}
		}
		seen := map[string]bool{}
		for i, entry := range env.Settings {
			if entry == nil {
				continue
			}
			where := fmt.Sprintf("environment %s settings[%d] (of %s)", env.Name, i, entry.Of)
			d, ok := r.resolveDeployableRef(where, entry.Of)
			if !ok {
				continue
			}
			if seen[d.res.Name] {
				r.fail(CodeInvalidStack, "environment %s sets %s twice", env.Name, d.res.Name)
				continue
			}
			seen[d.res.Name] = true
			s := &d.settings
			if entry.Platform != "" {
				s.platform = entry.Platform
			}
			if entry.Dialect != "" {
				if d.res.Kind != ir.DeployableDatabase {
					r.fail(CodeInvalidSettings, "%s sets dialect on %s %s; only a database takes dialect", where, d.res.Kind, d.res.Name)
					continue
				}
				s.dialect = entry.Dialect
			}
			for key, value := range entry.Values {
				if s.values == nil {
					s.values = map[string]any{}
				}
				s.values[key] = deepCopy(value)
			}
			for key, value := range entry.Env {
				if s.env == nil {
					s.env = map[string]ir.EnvValue{}
					s.envFrom = map[string]string{}
				}
				s.env[key] = value
				s.envFrom[key] = env.Name
			}
			if (entry.Models != nil || entry.DailyCostCapMicros != nil) && d.res.Kind != ir.DeployableDeriver {
				r.fail(CodeInvalidSettings, "%s sets models or dailyCostCapMicros on %s %s; only a deriver takes them, named beside its API's handle with `deriver` (#651)", where, d.res.Kind, d.res.Name)
				continue
			}
			if !r.applyExternalCallers(where, env.Name, d, entry) {
				continue
			}
			if r.applyAppSettings(where, env.Name, d, entry) || r.applyDeriverSettings(where, env.Name, d, entry) || r.applyWorkerSettings(where, env.Name, d, entry) || r.applyMemoryStoreSettings(where, env.Name, d, entry) {
				continue
			}
			if entry.Schedule == "" && entry.TimeZone == "" && entry.Enabled == nil && entry.OnDeploy == nil {
				continue
			}
			if d.res.Kind != ir.DeployableJob {
				r.fail(CodeInvalidSettings, "%s sets a schedule, a time zone, enabled or onDeploy on %s %s; only a job takes them, named beside its API's handle with `job`", where, d.res.Kind, d.res.Name)
				continue
			}
			if s.scheduleFrom == nil {
				s.scheduleFrom = map[string]string{}
			}
			if entry.Schedule != "" {
				if err := registry.CheckSchedule(entry.Schedule); err != nil {
					r.fail(CodeInvalidSettings, "%s schedule: %v", where, err)
				}
				s.schedule, s.scheduleFrom["schedule"] = entry.Schedule, env.Name
			}
			if entry.TimeZone != "" {
				if err := registry.CheckTimeZone(entry.TimeZone); err != nil {
					r.fail(CodeInvalidSettings, "%s timeZone: %v", where, err)
				}
				s.timeZone, s.scheduleFrom["timeZone"] = entry.TimeZone, env.Name
			}
			if entry.Enabled != nil {
				enabled := *entry.Enabled
				s.enabled, s.scheduleFrom["enabled"] = &enabled, env.Name
			}
			if entry.OnDeploy != nil {
				onDeploy := *entry.OnDeploy
				s.onDeploy, s.scheduleFrom["onDeploy"] = &onDeploy, env.Name
			}
		}
	}
	r.inheritServerEnv()
}

// inheritServerEnv gives each job the env its API's server is given, under
// the job's own (D52): a job's config is its API's, so a value a person
// sets on the server reaches the job too. A key the server takes for
// another API it serves is left out of the job's fields when they are
// bound, not refused. A worker takes its API's server's env as a job does
// (D53), and so do a deriver (D74) and an app (D78).
func (r *resolver) inheritServerEnv() {
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		d := r.deployables[name]
		var api string
		switch {
		case d.res.Kind == ir.DeployableJob && d.res.Job != nil:
			api = d.res.Job.API
		case d.res.Kind == ir.DeployableWorker && d.res.Worker != nil:
			api = d.res.Worker.API
		case d.res.Kind == ir.DeployableDeriver && d.res.Deriver != nil:
			api = d.res.Deriver.API
		case d.res.Kind == ir.DeployableApp && d.res.App != nil:
			api = d.res.App.API
		default:
			continue
		}
		server, ok := r.deployables[r.byService[api]]
		if !ok {
			continue
		}
		for key, value := range server.settings.env {
			if _, own := d.settings.env[key]; own {
				continue
			}
			if d.settings.env == nil {
				d.settings.env = map[string]ir.EnvValue{}
				d.settings.envFrom = map[string]string{}
			}
			if d.settings.inherited == nil {
				d.settings.inherited = map[string]bool{}
			}
			d.settings.env[key] = value
			d.settings.envFrom[key] = server.settings.envFrom[key]
			d.settings.inherited[key] = true
		}
	}
}

// scheduleJobs decides what each job runs on in the environment (D52): the
// decorator's schedule and time zone, each replaced by the environment's
// settings, and run unless the settings turn it off. A parameterized
// environment's members run no schedule unless their settings turn it on.
// The timeout and retries are the decorator's, the timeout ten minutes
// unless it sets one. A job runs on every deploy when the settings say
// onDeploy, a member's inherited from its parent as any setting is (D52,
// amended).
func (r *resolver) scheduleJobs() {
	parameterized := len(r.env.parameters) > 0
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		d := r.deployables[name]
		if d.res.Kind != ir.DeployableJob || d.job == nil {
			continue
		}
		job, s := d.res.Job, d.settings
		if err := registry.CheckJob(d.job); err != nil {
			r.fail(CodeInvalidStack, "job %s of %s: %v", d.job.Name, job.API, err)
			continue
		}
		schedule := d.job.Schedule
		if s.schedule != "" {
			schedule = s.schedule
		}
		job.TimeZone = ir.DefaultJobTimeZone
		if d.job.TimeZone != "" {
			job.TimeZone = d.job.TimeZone
		}
		if s.timeZone != "" {
			job.TimeZone = s.timeZone
		}
		enabled := !parameterized
		if s.enabled != nil {
			enabled = *s.enabled
		}
		switch {
		case schedule == "" && s.enabled != nil && *s.enabled:
			r.fail(CodeInvalidSettings, "environment %s turns on the schedule of job %s of %s, which has none; set its schedule", s.scheduleFrom["enabled"], d.job.Name, job.API)
		case enabled:
			job.Schedule = schedule
		}
		job.TimeoutSeconds = ir.DefaultJobTimeoutSeconds
		if d.job.Timeout != "" {
			job.TimeoutSeconds, _ = registry.TimeoutSeconds(d.job.Timeout) // CheckJob read it
		}
		job.Retries = d.job.Retries
		job.OnDeploy = s.onDeploy != nil && *s.onDeploy
	}
}

// place puts each deployable on its platform and checks the platform can
// realize it.
func (r *resolver) place() {
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		d := r.deployables[name]
		res := d.res
		slices.SortFunc(res.Services, func(a, b ir.ServiceRef) int { return strings.Compare(a.Name, b.Name) })
		platformName := d.settings.platform
		if platformName == "" {
			if r.target.Name == "" {
				continue // resolveTarget reported it
			}
			platformName = r.target.Platforms[res.Kind]
			if res.Kind == ir.DeployableDatabase {
				prefDialect := d.settings.dialect
				if prefDialect == "" {
					prefDialect = r.firstDialectOf(res)
				}
				if p := r.target.DatabasePlatforms[prefDialect]; p != "" {
					platformName = p
				}
			}
			if platformName == "" {
				off := ""
				if res.Kind == ir.DeployableMemoryStore {
					// A store the environment turns off needs no platform
					// (D75).
					off = fmt.Sprintf("; to run without it, turn it off in this environment with `settings: [{ of: %s, enabled: false }]`, and every workload opens it disabled", tsHandle(name))
				}
				if why := r.target.Unplaced[res.Kind]; why != "" {
					if res.Kind == ir.DeployableApp && d.settings.enabled != nil && !*d.settings.enabled {
						// An app turned off runs nothing here, so a target
						// that places no app leaves it out (D78).
						r.unplaced = append(r.unplaced, name)
						continue
					}
					r.fail(CodeUnrealizable, "%s %s: target %s places no %s: %s%s", res.Kind, name, r.target.Name, res.Kind, why, off)
					continue
				}
				if off != "" {
					r.fail(CodeUnrealizable, "%s %s: target %s has no platform for a memory store; place it with a settings platform%s", res.Kind, name, r.target.Name, off)
					continue
				}
				r.fail(CodeUnrealizable, "%s %s: target %s has no platform for %s %s; place it with a settings platform", res.Kind, name, r.target.Name, article(res.Kind), res.Kind)
				continue
			}
		}
		platform, ok := r.reg.Platform(platformName)
		if !ok {
			r.fail(CodeUnknownPlatform, "%s %s is placed on platform %s, which is not registered (registered platforms: %v)", res.Kind, name, platformName, r.reg.Platforms())
			continue
		}
		if platform.Kind != res.Kind {
			r.fail(CodeUnrealizable, "%s %s is placed on platform %s, which realizes a %s", res.Kind, name, platformName, platform.Kind)
			continue
		}
		res.Platform = platformName
		d.platform = platform
		switch res.Kind {
		case ir.DeployableServer, ir.DeployableJob, ir.DeployableWorker, ir.DeployableDeriver, ir.DeployableApp:
			r.placeServer(d)
		case ir.DeployableDatabase:
			r.placeDatabase(d)
		case ir.DeployableSite:
			// A site serves the files its own build writes, in no
			// language or dialect of the platform's (D55).
		}
		if len(d.settings.values) > 0 {
			res.Settings = d.settings.values
		}
		if err := platform.ValidateSettings(d.settings.values); err != nil {
			r.fail(CodeInvalidSettings, "settings of %s on platform %s: %v", name, platformName, err)
		}
	}
}

// placeServer gives a server, or a job, the language of its APIs and its
// platform's artifact, an image unless the platform builds a bundle (D64),
// and checks its platform runs the language. A job is written in its API's
// language.
func (r *resolver) placeServer(d *deployable) {
	d.res.Artifact = d.platform.Artifact
	if d.res.Artifact == "" {
		d.res.Artifact = ir.ArtifactImage
	}
	lang, ok := r.serverLanguage(d.res)
	if !ok {
		return
	}
	d.res.Language = lang
	if !slices.Contains(d.platform.Languages, d.res.Language) {
		msg := fmt.Sprintf("%s %s is a %s %s, and platform %s runs only %s", d.res.Kind, d.res.Name, d.res.Language, d.res.Kind, d.platform.Name, strings.Join(d.platform.Languages, ", "))
		if scope := unbuiltDeployable(d.res.Kind, d.res.Language); scope != "" {
			msg += "; " + scope
		}
		r.fail(CodeUnrealizable, "%s", msg)
	}
	// A platform that serves the user model over some database platforms
	// alone is checked once every database is placed (checkIdentityDatabases).
	if reason := d.platform.NoIdentity; reason != "" && len(d.platform.IdentityDatabases) == 0 && (d.res.Kind == ir.DeployableServer || d.res.Kind == ir.DeployableApp) {
		for _, served := range d.res.Services {
			if svc := r.services[served.Name]; svc != nil && svc.Identity {
				r.fail(CodeUnrealizable, "%s %s serves %s, an API over the user model, which authenticates with the identity runtime (D50), and platform %s runs none: %s", d.res.Kind, d.res.Name, svc.Name, d.platform.Name, reason)
			}
		}
	}
}

// unbuiltDeployables names, by kind and then language, the decision that
// leaves a deployable of that kind in that language out, so that a
// refusal of one names the scope rather than the platform alone: a job or
// a worker is written in its API's language, and has an entrypoint only
// in a language a decision built one for. Go, TypeScript and Rust
// servers, jobs and workers all have one (D51, D52, D53, D57, D65), so it
// lists none; a decision that leaves a kind out in a language adds it here
// with its reason.
var unbuiltDeployables = map[ir.DeployableKind]map[string]string{}

// unbuiltDeployable says which decision left a deployable of kind in lang
// out, or "" when none did and the platform alone refuses it.
func unbuiltDeployable(kind ir.DeployableKind, lang string) string {
	return unbuiltDeployables[kind][lang]
}

// serverLanguage returns the language of a server: that of the APIs it
// serves, Go for an API that names none. It reports false, and fails the
// resolution, when the APIs are written in more than one.
func (r *resolver) serverLanguage(res *ir.ResolvedDeployable) (string, bool) {
	languages := map[string][]string{}
	for _, ref := range res.Services {
		lang := r.services[ref.Name].Language
		if lang == "" {
			lang = registry.APILanguageGo
		}
		languages[lang] = append(languages[lang], ref.Name)
	}
	if len(languages) > 1 {
		var parts []string
		for _, lang := range slices.Sorted(maps.Keys(languages)) {
			parts = append(parts, fmt.Sprintf("%s in %s", strings.Join(languages[lang], ", "), lang))
		}
		r.fail(CodeUnrealizable, "server %s serves %s; one process runs one language", res.Name, strings.Join(parts, " and "))
		return "", false
	}
	for lang := range languages {
		return lang, true
	}
	return "", true
}

// firstDialect is the dialect a DB service lists first in its
// outputs.sql.dialects, postgres when it lists none: what a TypeScript
// API's Deps.db is typed by (D64).
func firstDialect(svc *Service) string {
	if svc == nil || len(svc.Dialects) == 0 {
		return registry.SQLDialectPostgres
	}
	return svc.Dialects[0]
}

// firstDialectOf is the dialect every DB service a database hosts lists
// first, or "" when they disagree.
func (r *resolver) firstDialectOf(res *ir.ResolvedDeployable) string {
	first := ""
	for _, ref := range res.Services {
		dialect := firstDialect(r.services[ref.Name])
		if first != "" && dialect != first {
			return ""
		}
		first = dialect
	}
	return first
}

func (r *resolver) placeDatabase(d *deployable) {
	if want := d.settings.dialect; want != "" {
		if !slices.Contains(d.platform.Dialects, want) {
			r.fail(CodeUnrealizable, "database %s requests dialect %s, and platform %s runs only %s", d.res.Name, want, d.platform.Name, strings.Join(d.platform.Dialects, ", "))
			return
		}
		for _, ref := range d.res.Services {
			dialects := r.services[ref.Name].Dialects
			if len(dialects) == 0 {
				dialects = []string{registry.SQLDialectPostgres}
			}
			if !slices.Contains(dialects, want) {
				r.fail(CodeUnrealizable, "database %s requests dialect %s, but DB service %s declares only %s", d.res.Name, want, ref.Name, strings.Join(dialects, ", "))
				return
			}
		}
		d.res.Dialect = want
		return
	}
	for _, dialect := range d.platform.Dialects {
		supported := true
		for _, ref := range d.res.Services {
			dialects := r.services[ref.Name].Dialects
			if len(dialects) == 0 {
				dialects = []string{registry.SQLDialectPostgres}
			}
			if !slices.Contains(dialects, dialect) {
				supported = false
				break
			}
		}
		if supported {
			d.res.Dialect = dialect
			return
		}
	}
	var hosted []string
	for _, ref := range d.res.Services {
		dialects := r.services[ref.Name].Dialects
		if len(dialects) == 0 {
			dialects = []string{registry.SQLDialectPostgres}
		}
		hosted = append(hosted, fmt.Sprintf("%s (%s)", ref.Name, strings.Join(dialects, ", ")))
	}
	r.fail(CodeUnrealizable, "database %s hosts %s, and platform %s runs only %s", d.res.Name, strings.Join(hosted, ", "), d.platform.Name, strings.Join(d.platform.Dialects, ", "))
}

// expose marks the deployables reachable from outside the environment:
// the servers and the apps (D78) the stack exposes, and every site, which
// is always exposed, whether the stack names it or not (D55).
func (r *resolver) expose() {
	for i, ref := range r.stack.Expose {
		d, ok := r.resolveDeployableRef(fmt.Sprintf("expose[%d] (%s)", i, ref), ref)
		if !ok {
			continue
		}
		if d.res.Kind != ir.DeployableServer && d.res.Kind != ir.DeployableSite && d.res.Kind != ir.DeployableApp {
			r.fail(CodeExposeNotServer, "stack %s exposes %s, a %s; only a server, a site or an app is exposed", r.stack.Name, d.res.Name, d.res.Kind)
			continue
		}
		d.res.Exposed = true
	}
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		if d := r.deployables[name]; d.res.Kind == ir.DeployableSite {
			d.res.Exposed = true
		}
	}
}

// dropUnplaced leaves out of the environment each app it turns off on a
// target that places no app (D78): the app runs nothing here, so it has no
// platform, no edges and no nodes. It runs after expose, which takes an
// exposed one as it takes any app turned off: with no address.
func (r *resolver) dropUnplaced() {
	for _, name := range r.unplaced {
		delete(r.deployables, name)
		for key, app := range r.byApp {
			if app == name {
				delete(r.byApp, key)
			}
		}
	}
}

// resolveCalls gives each server the APIs it calls: the union of the
// `calls` of the APIs it serves. A call to an API the same server serves
// stays a call, to the server's own address. A job calls what its API
// calls (D52), and a site what its Site service calls (D55). An app calls
// what its API calls (D78), and its API itself when it declares so
// (ir.App.CallsAPI, #1394): the app is a deployable of its own, so the
// call reaches the API's server as another deployable's does.
func (r *resolver) resolveCalls() {
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		d := r.deployables[name]
		if !d.res.Kind.RollsOut() {
			continue
		}
		seen := map[string]bool{}
		for _, served := range d.res.Services {
			for _, ref := range r.services[served.Name].Calls {
				svc, ok := r.services[ref.Name]
				if !ok || svc.Kind != ir.SchemaKindAPI || ref.Kind != svc.Kind || seen[ref.Name] {
					continue // collectMembers reported a bad handle
				}
				seen[ref.Name] = true
				d.res.Calls = append(d.res.Calls, ir.ServiceRef{Name: svc.Name, Kind: svc.Kind})
			}
			if svc := r.services[served.Name]; d.app != nil && d.app.CallsAPI && !seen[svc.Name] {
				seen[svc.Name] = true
				d.res.Calls = append(d.res.Calls, ir.ServiceRef{Name: svc.Name, Kind: svc.Kind})
			}
		}
		slices.SortFunc(d.res.Calls, func(a, b ir.ServiceRef) int { return strings.Compare(a.Name, b.Name) })
	}
}

// resolveBuckets gives each server the buckets it reaches: the union of
// the `buckets` of the APIs it serves, so two APIs of one server that list
// one bucket share it. A job reaches what its API lists (D54).
func (r *resolver) resolveBuckets() {
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		d := r.deployables[name]
		if !d.res.Kind.RunsCode() {
			continue
		}
		seen := map[string]bool{}
		for _, served := range d.res.Services {
			for _, ref := range r.services[served.Name].Buckets {
				svc, ok := r.services[ref.Name]
				if !ok || svc.Kind != ir.SchemaKindBucket || ref.Kind != svc.Kind || seen[ref.Name] {
					continue // collectMembers reported a bad handle
				}
				seen[ref.Name] = true
				d.res.Buckets = append(d.res.Buckets, ir.ServiceRef{Name: svc.Name, Kind: svc.Kind})
			}
		}
		slices.SortFunc(d.res.Buckets, func(a, b ir.ServiceRef) int { return strings.Compare(a.Name, b.Name) })
	}
}

// stackEnvironment is the environment as platforms see it.
func (r *resolver) stackEnvironment() registry.StackEnvironment {
	env := r.env.chain[len(r.env.chain)-1]
	base, baseValues := "", map[string]any(nil)
	if len(r.env.parameters) > 0 {
		for _, e := range r.env.chain {
			if len(e.Parameters) > 0 {
				break
			}
			if baseValues == nil {
				baseValues = map[string]any{}
			}
			base = e.Name
			for key, value := range e.Values {
				baseValues[key] = deepCopy(value)
			}
		}
	}
	return registry.StackEnvironment{
		Stack:       r.stack.Name,
		Name:        env.Name,
		Extends:     env.Extends,
		Target:      r.env.target,
		Values:      deepCopy(r.env.values).(map[string]any),
		Base:        base,
		BaseValues:  baseValues,
		Domain:      r.env.domain,
		Parameters:  slices.Clone(r.env.parameters),
		SchemasRoot: r.in.SchemasRoot,
		Vectors:     slices.ContainsFunc(r.in.Services, func(svc Service) bool { return svc.Vectors }),
	}
}

// platformContext builds the PlatformContext handed to a deployable's platform.
func (r *resolver) platformContext(d *deployable) registry.PlatformContext {
	identity := false
	if d.res.Kind == ir.DeployableServer || d.res.Kind == ir.DeployableApp {
		for _, served := range d.res.Services {
			if svc := r.services[served.Name]; svc != nil && svc.Identity {
				identity = true
				break
			}
		}
	}
	ctx := registry.PlatformContext{
		Environment: r.stackEnvironment(),
		Deployable:  cloneDeployable(d.res),
		Identity:    identity,
	}
	if d.baseValues != nil {
		ctx.BaseSettings = deepCopy(d.baseValues).(map[string]any)
	}
	return ctx
}

// nameDeployables asks each platform for its deployable's name and
// address, and for an exposed deployable's public address.
func (r *resolver) nameDeployables() {
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		d := r.deployables[name]
		ctx := r.platformContext(d)
		where := fmt.Sprintf("platform %s names %s with", d.platform.Name, name)
		d.res.ResourceName = r.normalize(where, d.platform.NameOf(ctx))
		r.checkParameters(where, d.res.ResourceName)
		ctx = r.platformContext(d)
		where = fmt.Sprintf("platform %s addresses %s with", d.platform.Name, name)
		d.res.Address = r.normalize(where, d.platform.AddressOf(ctx))
		r.checkParameters(where, d.res.Address)
		if !d.res.Exposed || d.platform.PublicAddressOf == nil {
			continue
		}
		// Where a browser reaches an exposed deployable: what a site edge
		// to a server derives, and a site's origin (D55).
		ctx = r.platformContext(d)
		where = fmt.Sprintf("platform %s gives %s the public address", d.platform.Name, name)
		d.res.PublicAddress = r.normalize(where, d.platform.PublicAddressOf(ctx))
		r.checkParameters(where, d.res.PublicAddress)
	}
}

// normalize returns a value a platform, connector or DNS platform
// produced in the form environment.json reads back: it encodes the value
// and decodes it again, so typed Go containers become maps and lists,
// every reference becomes an Output, Parameter or Concat, and the resolver
// holds its own copy. A value that does not encode, or whose references
// are malformed, fails.
func (r *resolver) normalize(where string, v any) any {
	if v == nil {
		return nil
	}
	data, err := json.Marshal(v)
	if err == nil {
		var raw any
		if err = json.Unmarshal(data, &raw); err == nil {
			if v, err = ir.DecodeValue(raw); err == nil {
				return v
			}
		}
	}
	r.fail(CodeLowering, "%s a value environment.json cannot hold: %v", where, err)
	return nil
}

// checkParameters reports a parameter v references that the environment
// does not declare.
func (r *resolver) checkParameters(where string, v any) {
	_, params := ir.ValueRefs(v)
	for _, param := range params {
		if !slices.Contains(r.env.parameters, param) {
			r.fail(CodeUnknownParameter, "%s parameter %s, which environment %s does not declare", where, param, r.envName())
		}
	}
}

// output assembles the resolved environment from the resolved model.
func (r *resolver) output() *ir.ResolvedEnvironment {
	env := r.env.chain[len(r.env.chain)-1]
	out := &ir.ResolvedEnvironment{
		Version:     ir.ResolvedEnvironmentVersion,
		Stack:       r.stack.Name,
		Environment: env.Name,
		Extends:     env.Extends,
		Target:      r.target.Name,
		Provisioner: r.target.Provisioner,
		Parameters:  slices.Clone(r.env.parameters),
		Domain:      r.env.domain,
		Search:      r.resolveSearch(),
		Deployables: []*ir.ResolvedDeployable{},
		Resources:   &ir.ResourceGraph{Parameters: slices.Clone(r.env.parameters), Resources: []*ir.Resource{}},
	}
	if len(r.env.values) > 0 {
		out.Values = deepCopy(r.env.values).(map[string]any)
	}
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		out.Deployables = append(out.Deployables, r.deployables[name].res)
	}
	for _, id := range slices.Sorted(maps.Keys(r.edges)) {
		out.Edges = append(out.Edges, r.edges[id].res)
	}
	for _, name := range slices.Sorted(maps.Keys(r.disabled)) {
		out.Disabled = append(out.Disabled, r.disabled[name])
	}
	for _, alias := range slices.Sorted(maps.Keys(r.env.uses)) {
		u := r.env.uses[alias]
		out.ExternalStacks = append(out.ExternalStacks, &ir.ResolvedExternalStack{
			Alias:       alias,
			Stack:       u.Stack,
			Environment: u.Environment,
			Services:    slices.Clone(u.Services),
			URL:         u.URL,
			Audience:    u.Audience,
		})
	}
	out.Secrets = r.secrets()
	return out
}

// resolvePrebuiltImages attaches any digest-pinned prebuilt image artifact
// exported by an imported service's bundle to each deployable that runs code.
func (r *resolver) resolvePrebuiltImages() {
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		d := r.deployables[name]
		if !d.res.Kind.RunsCode() {
			continue
		}
		var (
			apiName string
			key     string
		)
		switch d.res.Kind {
		case ir.DeployableServer:
			if len(d.res.Services) == 1 {
				apiName = d.res.Services[0].Name
				key = "server"
			}
		case ir.DeployableJob:
			if d.res.Job != nil {
				apiName = d.res.Job.API
				key = "job:" + d.res.Job.Name
			}
		case ir.DeployableWorker:
			if d.res.Worker != nil {
				apiName = d.res.Worker.API
				key = "worker:" + d.res.Worker.Name
			}
		case ir.DeployableDeriver:
			if d.res.Deriver != nil {
				apiName = d.res.Deriver.API
				key = "deriver:" + d.res.Deriver.Name
			}
		case ir.DeployableApp:
			if d.res.App != nil {
				apiName = d.res.App.API
				key = "app:" + d.res.App.Name
			}
		}
		if apiName == "" || key == "" {
			continue
		}
		svc := r.services[apiName]
		if svc == nil || len(svc.Artifacts) == 0 {
			continue
		}
		art, ok := svc.Artifacts[key]
		if !ok || art.Image == "" {
			continue
		}
		d.res.Prebuilt = &ir.PrebuiltImage{
			Image:   art.Image,
			Command: slices.Clone(art.Command),
			Args:    slices.Clone(art.Args),
		}
	}
}

// article is the indefinite article of a deployable kind's name: an app,
// a server.
func article(kind ir.DeployableKind) string {
	if strings.ContainsRune("aeiou", rune(kind[0])) {
		return "an"
	}
	return "a"
}

// cloneDeployable copies a deployable for a platform, deep enough that the
// platform cannot change the resolver's copy.
func cloneDeployable(d *ir.ResolvedDeployable) ir.ResolvedDeployable {
	c := *d
	c.Services = slices.Clone(d.Services)
	c.Calls = slices.Clone(d.Calls)
	c.Buckets = slices.Clone(d.Buckets)
	c.MemoryStores = slices.Clone(d.MemoryStores)
	c.Origins = slices.Clone(d.Origins)
	if d.Settings != nil {
		c.Settings = deepCopy(d.Settings).(map[string]any)
	}
	c.ResourceName = deepCopy(d.ResourceName)
	c.Address = deepCopy(d.Address)
	c.PublicAddress = deepCopy(d.PublicAddress)
	if d.Image != nil {
		image := *d.Image
		image.Packages = slices.Clone(d.Image.Packages)
		c.Image = &image
	}
	if d.Prebuilt != nil {
		pb := *d.Prebuilt
		pb.Command = slices.Clone(d.Prebuilt.Command)
		pb.Args = slices.Clone(d.Prebuilt.Args)
		c.Prebuilt = &pb
	}
	if d.Job != nil {
		job := *d.Job
		c.Job = &job
	}
	if d.Site != nil {
		site := *d.Site
		if site.Dev != nil {
			dev := *site.Dev
			site.Dev = &dev
		}
		site.Origin = nil
		for _, api := range d.Site.Origin {
			copied := *api
			site.Origin = append(site.Origin, &copied)
		}
		c.Site = &site
	}
	if d.Worker != nil {
		worker := *d.Worker
		c.Worker = &worker
	}
	if d.Deriver != nil {
		deriver := *d.Deriver
		deriver.Schemas = slices.Clone(d.Deriver.Schemas)
		c.Deriver = &deriver
	}
	if d.App != nil {
		app := *d.App
		app.Extensions = slices.Clone(d.App.Extensions)
		c.App = &app
	}
	if d.Bindings != nil {
		c.Bindings = make([]*ir.Binding, len(d.Bindings))
		for i, b := range d.Bindings {
			copied := *b
			copied.Value = deepCopy(b.Value)
			copied.Edges = slices.Clone(b.Edges)
			if b.ExternalCallers != nil {
				copied.ExternalCallers = make([]*ir.ResolvedExternalCaller, len(b.ExternalCallers))
				for j, caller := range b.ExternalCallers {
					cp := *caller
					cp.Serves = slices.Clone(caller.Serves)
					copied.ExternalCallers[j] = &cp
				}
			}
			if b.Peer != nil {
				cp := *b.Peer
				copied.Peer = &cp
			}
			c.Bindings[i] = &copied
		}
	}
	if d.Networks != nil {
		c.Networks = make([]*ir.ResolvedNetworkAttachment, len(d.Networks))
		for i, att := range d.Networks {
			ca := *att
			ca.Forwards = slices.Clone(att.Forwards)
			if att.Inbound != nil {
				ci := *att.Inbound
				ci.FromPeers = slices.Clone(att.Inbound.FromPeers)
				ci.FromMembers = slices.Clone(att.Inbound.FromMembers)
				ca.Inbound = &ci
			}
			if att.Runtime != nil {
				cr := *att.Runtime
				if att.Runtime.Env != nil {
					cr.Env = deepCopy(att.Runtime.Env).(map[string]any)
				}
				if att.Runtime.Secrets != nil {
					cr.Secrets = make([]ir.NetworkSecretRef, len(att.Runtime.Secrets))
					for j, sec := range att.Runtime.Secrets {
						cr.Secrets[j] = ir.NetworkSecretRef{Env: sec.Env, Value: deepCopy(sec.Value)}
					}
				}
				ca.Runtime = &cr
			}
			c.Networks[i] = &ca
		}
	}
	if d.Host != nil {
		ch := *d.Host
		c.Host = &ch
	}
	return c
}

// deepCopy copies the maps, lists and concatenations of a JSON-shaped
// value.
func deepCopy(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, inner := range v {
			out[key] = deepCopy(inner)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, inner := range v {
			out[i] = deepCopy(inner)
		}
		return out
	case ir.Concat:
		out := make(ir.Concat, len(v))
		for i, inner := range v {
			out[i] = deepCopy(inner)
		}
		return out
	}
	return v
}
