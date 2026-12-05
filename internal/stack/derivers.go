package stack

import (
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// The derivers of a stack (D74). Each `@deriver` of a member API service
// is a deployable of kind deriver, named after its API and its class as a
// worker is (ir.DeriverDeployableName). Its edges, its config and its
// identity are its API's, as a worker's are: the resolver treats a deriver
// as it treats a worker wherever a deployable runs code
// (ir.DeployableKind.RunsCode). What is its own is decided here: the
// tables whose Derived fields it fills, which must be tables of the
// database its API connects to that implement Derived (D146), whether its
// one instance runs, and the provider's model of each model label of its
// tables and the cap on what its answers cost in a day (#651). It claims
// from no queue.

// Derivers returns the derivers of in.Stack, which no environment
// changes: a deriver per `@deriver` of every API service the stack
// reaches, sorted by name. Each has its Name, Services (its API), Calls
// (its API's), Language and Deriver's API, Name, Database and Schemas;
// the rest is the environment's to resolve. in.Environment is not read.
// The error is an *Errors with every failure found among the checks that
// decide the derivers.
func Derivers(in Input) ([]*ir.ResolvedDeployable, error) {
	if in.Stack == nil {
		return nil, &Errors{List: []Error{{Code: CodeInvalidStack, Message: "no stack to read derivers from"}}}
	}
	in.Environment = ""
	r := newResolver(nil, in)
	r.indexServices()
	r.collectMembers()
	r.declareDeployables()
	r.defaultDeployables()
	r.defaultWorkers()
	r.defaultDerivers()
	r.resolveCalls()
	r.runDerivers()
	var derivers []*ir.ResolvedDeployable
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		res := r.deployables[name].res
		if res.Kind != ir.DeployableDeriver {
			continue
		}
		res.Language, _ = r.serverLanguage(res)
		derivers = append(derivers, res)
	}
	if r.failed() {
		return nil, r.errs
	}
	return derivers, nil
}

// defaultDerivers makes each deriver of a member API service a deployable
// of its own, named after its API and its class.
func (r *resolver) defaultDerivers() {
	if r.byDeriver == nil {
		r.byDeriver = map[string]string{}
	}
	for _, name := range slices.Sorted(maps.Keys(r.members)) {
		svc := r.services[name]
		if svc.Kind != ir.SchemaKindAPI {
			continue
		}
		for i := range svc.Derivers {
			deriver := &svc.Derivers[i]
			key := name + "/" + deriver.Name
			if _, dup := r.byDeriver[key]; dup {
				r.fail(CodeInvalidStack, "service %s declares deriver %s twice", name, deriver.Name)
				continue
			}
			deriverName := ir.DeriverDeployableName(name, deriver.Name)
			if !namePattern.MatchString(deriverName) {
				r.fail(CodeInvalidStack, "deriver %s of %s would be named %q; a deployable's name is letters, digits, hyphens and underscores", deriver.Name, name, deriverName)
				continue
			}
			if other, clash := r.deployables[deriverName]; clash {
				r.fail(CodeInvalidStack, "deriver %s of %s would be named %s, like the %s %s; rename the deriver or the %s", deriver.Name, name, deriverName, other.res.Kind, deriverName, other.res.Kind)
				continue
			}
			r.deployables[deriverName] = &deployable{
				res: &ir.ResolvedDeployable{
					Name:     deriverName,
					Kind:     ir.DeployableDeriver,
					Services: []ir.ServiceRef{{Name: svc.Name, Kind: svc.Kind}},
					Deriver:  &ir.ResolvedDeriver{API: name, Name: deriver.Name},
				},
				deriver: deriver,
			}
			r.byDeriver[key] = deriverName
		}
	}
}

// resolveDeriverRef finds the deriver a settings `of` names beside its
// API's handle.
func (r *resolver) resolveDeriverRef(where string, ref ir.DeployableRef) (*deployable, bool) {
	switch {
	case ref.Service == nil:
		r.fail(CodeInvalidStack, "%s names deriver %s but no API service; a deriver is named beside its API's handle", where, ref.Deriver)
		return nil, false
	case ref.Job != "" || ref.Worker != "":
		r.fail(CodeInvalidStack, "%s names deriver %s and a job or a worker; an element names one", where, ref.Deriver)
		return nil, false
	}
	if !r.checkRef(where, *ref.Service, ir.SchemaKindAPI) {
		return nil, false
	}
	if !r.members[ref.Service.Name] {
		r.fail(CodeUnknownDeployable, "%s names service %s, which is not in stack %s", where, ref.Service.Name, r.stack.Name)
		return nil, false
	}
	name, ok := r.byDeriver[ref.Service.Name+"/"+ref.Deriver]
	if !ok {
		var derivers []string
		for _, deriver := range r.services[ref.Service.Name].Derivers {
			derivers = append(derivers, deriver.Name)
		}
		declared := "none"
		if len(derivers) > 0 {
			declared = strings.Join(derivers, ", ")
		}
		r.fail(CodeUnknownDeployable, "%s names deriver %s of %s, which declares no such @deriver class (its derivers: %s)", where, ref.Deriver, ref.Service.Name, declared)
		return nil, false
	}
	return r.deployables[name], true
}

// applyDeriverSettings merges a deriver's settings of one element, from
// environment env: instances, zero or one, concurrency, enabled, models,
// label by label, and dailyCostCapMicros (#651). It
// reports whether d is a deriver, whose element it was; a schedule, a time
// zone, onDeploy or maxInstances on one is refused.
func (r *resolver) applyDeriverSettings(where, env string, d *deployable, entry *ir.DeployableSettings) bool {
	if d.res.Kind != ir.DeployableDeriver {
		return false
	}
	if entry.Schedule != "" || entry.TimeZone != "" {
		r.fail(CodeInvalidSettings, "%s sets a schedule or a time zone on deriver %s, which runs until it is stopped; only a job takes them", where, d.res.Name)
	}
	if entry.OnDeploy != nil {
		r.fail(CodeInvalidSettings, "%s sets onDeploy on deriver %s, which runs until it is stopped; only a job runs on each deploy", where, d.res.Name)
	}
	if entry.MaxInstances != nil {
		r.fail(CodeInvalidSettings, "%s sets maxInstances on deriver %s, which runs one instance or none", where, d.res.Name)
	}
	if entry.Mode != "" || entry.Idle != "" || entry.Tick != "" {
		r.fail(CodeInvalidSettings, "%s sets mode, idle or tick on deriver %s; only a worker takes them", where, d.res.Name)
	}
	s := &d.settings
	if s.workerFrom == nil {
		s.workerFrom = map[string]string{}
	}
	if entry.Instances != nil {
		if *entry.Instances < 0 || *entry.Instances > 1 {
			r.fail(CodeInvalidSettings, "%s instances is %d; a deriver runs zero instances or one", where, *entry.Instances)
		}
		instances := *entry.Instances
		s.instances, s.workerFrom["instances"] = &instances, env
	}
	if entry.Concurrency != nil {
		if *entry.Concurrency < 1 {
			r.fail(CodeInvalidSettings, "%s concurrency is %d; it is one or more", where, *entry.Concurrency)
		}
		concurrency := *entry.Concurrency
		s.concurrency, s.workerFrom["concurrency"] = &concurrency, env
	}
	if entry.Enabled != nil {
		enabled := *entry.Enabled
		s.enabled, s.workerFrom["enabled"] = &enabled, env
	}
	for _, label := range slices.Sorted(maps.Keys(entry.Models)) {
		model := entry.Models[label]
		if label == "" || model == "" || len([]rune(model)) > ir.MaxDeriverModelLength {
			r.fail(CodeInvalidSettings, "%s models.%s is %q; a model label maps to a provider's model, a string of 1 to %d characters", where, label, model, ir.MaxDeriverModelLength)
			continue
		}
		if s.models == nil {
			s.models, s.modelsFrom = map[string]string{}, map[string]string{}
		}
		s.models[label], s.modelsFrom[label] = model, env
	}
	if entry.DailyCostCapMicros != nil {
		if *entry.DailyCostCapMicros < 1 {
			r.fail(CodeInvalidSettings, "%s dailyCostCapMicros is %d; it is one or more", where, *entry.DailyCostCapMicros)
		}
		capMicros := *entry.DailyCostCapMicros
		s.dailyCostCap, s.workerFrom["dailyCostCapMicros"] = &capMicros, env
	}
	return true
}

// runDerivers decides what each deriver runs in the environment (D74,
// D146): the database its API connects to, one with a table that
// implements Derived; the tables whose Derived fields it fills, those its
// decorator names, each a table of that database that implements Derived,
// or every such table when it names none, and at least one; its
// concurrency and batch size, the decorator's unless the settings change
// the concurrency; and its instances, one unless the settings turn it off.
// It fills them through their repositories, on a TypeScript, Rust or Go
// API (D146).
func (r *resolver) runDerivers() {
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		d := r.deployables[name]
		if d.res.Kind != ir.DeployableDeriver || d.deriver == nil {
			continue
		}
		run, s := d.res.Deriver, d.settings
		if err := registry.CheckDeriver(d.deriver); err != nil {
			r.fail(CodeInvalidStack, "deriver %s of %s: %v", d.deriver.Name, run.API, err)
			continue
		}
		db, ok := r.connectsQuietly(r.services[run.API])
		if !ok || len(r.services[db].DerivedTables) == 0 {
			r.fail(CodeInvalidStack, "deriver %s of %s fills Derived fields, and %s connects to no database with a table that implements Derived; a deriver's schemas are tables of its API's database, its authDb or its one DB dependency", d.deriver.Name, run.API, run.API)
			continue
		}
		run.Database = db
		derived := slices.Clone(r.services[db].DerivedTables)
		slices.Sort(derived)
		run.Schemas = nil
		unknown := false
		for _, schema := range d.deriver.Schemas {
			if !slices.Contains(derived, schema) {
				declared := "none"
				if len(derived) > 0 {
					declared = strings.Join(derived, ", ")
				}
				r.fail(CodeInvalidStack, "deriver %s of %s fills the derived fields of %s, which is no table of %s that implements Derived (its tables that do: %s)", d.deriver.Name, run.API, schema, db, declared)
				unknown = true
				continue
			}
			run.Schemas = append(run.Schemas, schema)
		}
		if unknown {
			continue
		}
		if len(d.deriver.Schemas) == 0 {
			run.Schemas = slices.Clone(derived)
			if len(run.Schemas) == 0 {
				r.fail(CodeInvalidStack, "deriver %s of %s fills the derived fields of %s, and no table of %s implements Derived; implement Derived on a table, or remove the deriver", d.deriver.Name, run.API, db, db)
				continue
			}
		}
		run.Concurrency = registry.DeriverConcurrency(d.deriver)
		if s.concurrency != nil {
			run.Concurrency = *s.concurrency
		}
		run.BatchSize = registry.DeriverBatchSize(d.deriver)
		run.Instances = ir.DefaultDeriverInstances
		if s.instances != nil {
			run.Instances = *s.instances
		}
		if s.enabled != nil && !*s.enabled {
			run.Instances = 0
		}
		r.deriverModels(d, run)
	}
}

// deriverModels decides the provider's model of each model label of
// deriver d and the cap on what its answers cost in the environment
// (#651). The labels are the `model` of each field of the Derived configs
// of its tables. A label the settings map is one of them. Once any
// environment of the stack maps a label of the deriver, the environment,
// when it runs the deriver, maps every label: so an environment the
// mapping was forgotten in fails the build, rather than hand the methods
// a label where they expect a model. A deriver no environment maps a label
// of hands its methods the labels alone, which the project maps itself.
func (r *resolver) deriverModels(d *deployable, run *ir.ResolvedDeriver) {
	s := d.settings
	if s.dailyCostCap != nil {
		run.DailyCostCapMicros = *s.dailyCostCap
	}
	var labels []string
	for _, schema := range run.Schemas {
		for _, label := range r.services[run.Database].DerivedModels[schema] {
			if !slices.Contains(labels, label) {
				labels = append(labels, label)
			}
		}
	}
	slices.Sort(labels)
	declared := "none"
	if len(labels) > 0 {
		declared = strings.Join(labels, ", ")
	}
	unknown := false
	for _, label := range slices.Sorted(maps.Keys(s.models)) {
		if !slices.Contains(labels, label) {
			r.fail(CodeInvalidSettings, "environment %s maps model label %s for deriver %s, which no Derived field of its tables (%s) names (its labels: %s)", s.modelsFrom[label], label, run.Name+" of "+run.API, strings.Join(run.Schemas, ", "), declared)
			unknown = true
		}
	}
	if unknown {
		return
	}
	if len(s.models) > 0 {
		run.Models = maps.Clone(s.models)
	}
	if run.Instances == 0 || len(r.env.chain) == 0 {
		return
	}
	mappedIn := r.env.chain[len(r.env.chain)-1].Name
	if len(s.models) == 0 {
		mappedIn = r.mapsDeriverModels(run)
		if mappedIn == "" {
			return
		}
	}
	var missing []string
	for _, label := range labels {
		if _, ok := s.models[label]; !ok {
			missing = append(missing, label)
		}
	}
	if len(missing) == 0 {
		return
	}
	var example []string
	for _, label := range missing {
		example = append(example, label+`: "<model>"`)
	}
	env := r.env.chain[len(r.env.chain)-1].Name
	r.fail(CodeInvalidSettings, "environment %s runs deriver %s of %s and maps no provider's model for its model label %s; once an environment maps a deriver's labels (%s does), each environment that runs it maps every one: add `models: { %s }` to its settings element, or turn it off", env, run.Name, run.API, strings.Join(missing, ", "), mappedIn, strings.Join(example, ", "))
}

// mapsDeriverModels names the first environment of the stack, in
// declaration order, whose settings map a model label of run's deriver,
// or "" when none does.
func (r *resolver) mapsDeriverModels(run *ir.ResolvedDeriver) string {
	for _, env := range r.stack.Environments {
		if env == nil {
			continue
		}
		for _, entry := range env.Settings {
			if entry != nil && len(entry.Models) > 0 && entry.Of.Deriver == run.Name && entry.Of.Service != nil && entry.Of.Service.Name == run.API {
				return env.Name
			}
		}
	}
	return ""
}

// connectsQuietly is databaseOf without its failure, which the server of
// the API reports: the DB service an API connects to.
func (r *resolver) connectsQuietly(svc *Service) (string, bool) {
	if svc.AuthDB != nil {
		return svc.AuthDB.Name, true
	}
	var dbs []string
	for _, dep := range svc.Dependencies {
		if db, ok := r.services[dep.Name]; ok && dep.Kind == ir.SchemaKindDB && db.Kind == ir.SchemaKindDB {
			dbs = append(dbs, dep.Name)
		}
	}
	if len(dbs) != 1 {
		return "", false
	}
	return dbs[0], true
}
