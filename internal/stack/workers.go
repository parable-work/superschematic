package stack

import (
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// The workers of a stack (docs/stack-model.md, section 8.8, D53). Each
// `@worker` of a member API service is a deployable of kind worker, named
// after its API and its class as a job is (ir.WorkerDeployableName). Its
// edges, its config and its identity are its API's, as a job's are: the
// resolver treats a worker as it treats a job wherever a deployable runs
// code (ir.DeployableKind.RunsCode). What is its own is decided here: the
// queue it claims from, which must be a queue of the database its API
// connects to, a database the environment runs on Postgres, how many
// instances run, each handling how many messages at a time, and its mode
// (D145): a pool whose instances keep running, or a job that drains its
// queue and exits, which the deployables that may enqueue to it wake.

// Workers returns the workers of in.Stack, which no environment changes: a
// worker per `@worker` of every API service the stack reaches, sorted by
// name. Each has its Name, Services (its API), Calls (its API's), Language
// and Worker's API, Name and Queue; the rest is the environment's to
// resolve. in.Environment is not read. The error is an *Errors with every
// failure found among the checks that decide the workers.
func Workers(in Input) ([]*ir.ResolvedDeployable, error) {
	if in.Stack == nil {
		return nil, &Errors{List: []Error{{Code: CodeInvalidStack, Message: "no stack to read workers from"}}}
	}
	in.Environment = ""
	r := newResolver(nil, in)
	r.indexServices()
	r.collectMembers()
	r.declareDeployables()
	r.defaultDeployables()
	r.defaultWorkers()
	r.resolveCalls()
	var workers []*ir.ResolvedDeployable
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		res := r.deployables[name].res
		if res.Kind != ir.DeployableWorker {
			continue
		}
		res.Language, _ = r.serverLanguage(res)
		workers = append(workers, res)
	}
	if r.failed() {
		return nil, r.errs
	}
	return workers, nil
}

// defaultWorkers makes each worker of a member API service a deployable of
// its own, named after its API and its class.
func (r *resolver) defaultWorkers() {
	if r.byWorker == nil {
		r.byWorker = map[string]string{}
	}
	for _, name := range slices.Sorted(maps.Keys(r.members)) {
		svc := r.services[name]
		if svc.Kind != ir.SchemaKindAPI {
			continue
		}
		for i := range svc.Workers {
			worker := &svc.Workers[i]
			key := name + "/" + worker.Name
			if _, dup := r.byWorker[key]; dup {
				r.fail(CodeInvalidStack, "service %s declares worker %s twice", name, worker.Name)
				continue
			}
			workerName := ir.WorkerDeployableName(name, worker.Name)
			if !namePattern.MatchString(workerName) {
				r.fail(CodeInvalidStack, "worker %s of %s would be named %q; a deployable's name is letters, digits, hyphens and underscores", worker.Name, name, workerName)
				continue
			}
			if other, clash := r.deployables[workerName]; clash {
				r.fail(CodeInvalidStack, "worker %s of %s would be named %s, like the %s %s; rename the worker or the %s", worker.Name, name, workerName, other.res.Kind, workerName, other.res.Kind)
				continue
			}
			r.deployables[workerName] = &deployable{
				res: &ir.ResolvedDeployable{
					Name:     workerName,
					Kind:     ir.DeployableWorker,
					Services: []ir.ServiceRef{{Name: svc.Name, Kind: svc.Kind}},
					Worker:   &ir.ResolvedWorker{API: name, Name: worker.Name, Queue: worker.Queue, GraceSeconds: registry.WorkerGraceSeconds(worker)},
				},
				worker: worker,
			}
			r.byWorker[key] = workerName
		}
	}
}

// resolveWorkerRef finds the worker a settings `of` names beside its API's
// handle.
func (r *resolver) resolveWorkerRef(where string, ref ir.DeployableRef) (*deployable, bool) {
	if ref.Service == nil {
		r.fail(CodeInvalidStack, "%s names worker %s but no API service; a worker is named beside its API's handle", where, ref.Worker)
		return nil, false
	}
	if ref.Job != "" {
		r.fail(CodeInvalidStack, "%s names both job %s and worker %s; an element names one", where, ref.Job, ref.Worker)
		return nil, false
	}
	if !r.checkRef(where, *ref.Service, ir.SchemaKindAPI) {
		return nil, false
	}
	if !r.members[ref.Service.Name] {
		r.fail(CodeUnknownDeployable, "%s names service %s, which is not in stack %s", where, ref.Service.Name, r.stack.Name)
		return nil, false
	}
	name, ok := r.byWorker[ref.Service.Name+"/"+ref.Worker]
	if !ok {
		var workers []string
		for _, worker := range r.services[ref.Service.Name].Workers {
			workers = append(workers, worker.Name)
		}
		declared := "none"
		if len(workers) > 0 {
			declared = strings.Join(workers, ", ")
		}
		r.fail(CodeUnknownDeployable, "%s names worker %s of %s, which declares no such @worker class (its workers: %s)", where, ref.Worker, ref.Service.Name, declared)
		return nil, false
	}
	return r.deployables[name], true
}

// applyWorkerSettings merges a worker's settings of one element, from
// environment env: instances, concurrency, enabled, mode, idle and tick. It
// reports whether the element is done with: it named a worker, or set what
// only a worker takes on another deployable, which it refuses.
func (r *resolver) applyWorkerSettings(where, env string, d *deployable, entry *ir.DeployableSettings) bool {
	if d.res.Kind != ir.DeployableWorker {
		if entry.Instances != nil || entry.Concurrency != nil || entry.MaxInstances != nil || entry.Mode != "" || entry.Idle != "" || entry.Tick != "" {
			var set []string
			for name, on := range map[string]bool{"instances": entry.Instances != nil, "maxInstances": entry.MaxInstances != nil, "concurrency": entry.Concurrency != nil, "mode": entry.Mode != "", "idle": entry.Idle != "", "tick": entry.Tick != ""} {
				if on {
					set = append(set, name)
				}
			}
			slices.Sort(set)
			r.fail(CodeInvalidSettings, "%s sets %s on %s %s; only a worker takes instances, maxInstances, concurrency, mode, idle and tick, named beside its API's handle with `worker`", where, strings.Join(set, " and "), d.res.Kind, d.res.Name)
			return true
		}
		return false
	}
	if entry.Schedule != "" || entry.TimeZone != "" {
		r.fail(CodeInvalidSettings, "%s sets a schedule or a time zone on worker %s, which runs until it is stopped; only a job takes them", where, d.res.Name)
	}
	if entry.OnDeploy != nil {
		r.fail(CodeInvalidSettings, "%s sets onDeploy on worker %s, which runs until it is stopped; only a job runs on each deploy", where, d.res.Name)
	}
	s := &d.settings
	if s.workerFrom == nil {
		s.workerFrom = map[string]string{}
	}
	if entry.Instances != nil {
		if *entry.Instances < 0 {
			r.fail(CodeInvalidSettings, "%s instances is %d; it is zero or more", where, *entry.Instances)
		}
		instances := *entry.Instances
		s.instances, s.workerFrom["instances"] = &instances, env
	}
	if entry.MaxInstances != nil {
		if *entry.MaxInstances < 1 {
			r.fail(CodeInvalidSettings, "%s maxInstances is %d; it is one or more", where, *entry.MaxInstances)
		}
		maxInstances := *entry.MaxInstances
		s.maxInstances, s.workerFrom["maxInstances"] = &maxInstances, env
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
	if err := registry.CheckWorkerMode(entry.Mode, entry.Idle); err != nil {
		r.fail(CodeInvalidSettings, "%s %v", where, err)
		return true
	}
	if err := registry.CheckWorkerTick(entry.Tick); err != nil {
		r.fail(CodeInvalidSettings, "%s %v", where, err)
		return true
	}
	if entry.Mode != "" {
		s.mode, s.workerFrom["mode"] = entry.Mode, env
	}
	if entry.Idle != "" {
		s.idle, s.workerFrom["idle"] = entry.Idle, env
	}
	if entry.Tick != "" {
		s.tick, s.workerFrom["tick"] = entry.Tick, env
	}
	return true
}

// runWorkers decides what each worker runs in the environment (D53): its
// queue, which must be a `@queue` of the database its API connects to, on
// a database the environment runs on Postgres or on a SQLite file, whose
// platform does not refuse a worker's claims (D53, amended); its
// concurrency, the
// decorator's unless the settings change it; and its instances, one unless
// the settings change them, and none when they turn it off. Its grace is
// the decorator's. A worker its settings put in drain mode (D145) runs as
// a job that empties its queue and exits: its instances are then how many
// of it may run at once, so a range of them is refused, and its idle time
// is the settings', ir.DefaultWorkerIdleSeconds unless they say. A worker
// whose settings give it a range, maxInstances over instances, gets its
// queues' tables, which a target's scaler counts the messages of (D53,
// amended).
func (r *resolver) runWorkers() {
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		d := r.deployables[name]
		if d.res.Kind != ir.DeployableWorker || d.worker == nil {
			continue
		}
		run, s := d.res.Worker, d.settings
		if err := registry.CheckWorker(d.worker); err != nil {
			r.fail(CodeInvalidStack, "worker %s of %s: %v", d.worker.Name, run.API, err)
			continue
		}
		db, ok := r.databaseOf(r.services[run.API])
		if !ok {
			r.fail(CodeInvalidStack, "worker %s of %s handles queue %s, and %s connects to no database; a worker's queue is a queue of its API's database, its authDb or its one DB dependency", d.worker.Name, run.API, run.Queue, run.API)
			continue
		}
		if !slices.Contains(r.services[db].Queues, run.Queue) {
			declared := "none"
			if queues := r.services[db].Queues; len(queues) > 0 {
				declared = strings.Join(queues, ", ")
			}
			r.fail(CodeInvalidStack, "worker %s of %s handles queue %s, which is no @queue class of %s, the database %s connects to (its queues: %s)", d.worker.Name, run.API, run.Queue, db, run.API, declared)
			continue
		}
		run.Database = db
		if d.worker.BehaviorWorker != nil {
			// A behavior worker claims each of its table's queues the
			// database holds (D103, D151).
			for _, queue := range d.worker.Queues {
				if slices.Contains(r.services[db].Queues, queue) {
					run.Queues = append(run.Queues, queue)
				}
			}
		}
		if host := r.deployables[r.byService[db]]; host != nil && host.res.Dialect != "" {
			switch {
			case host.platform.NoQueueClaims != "":
				r.fail(CodeUnrealizable, "worker %s claims the messages of queue %s of %s, which environment %s places on %s, a %s database on platform %s, where no worker claims: %s (D53, amended)",
					name, run.Queue, db, r.envName(), host.res.Name, host.res.Dialect, host.platform.Name, host.platform.NoQueueClaims)
			case host.res.Dialect != registry.SQLDialectPostgres && host.res.Dialect != registry.SQLDialectSQLite:
				r.fail(CodeUnrealizable, "worker %s claims the messages of queue %s of %s, which environment %s places on %s, a %s database; a worker claims on Postgres or SQLite, the dialects the queue clients claim on (D53, amended)",
					name, run.Queue, db, r.envName(), host.res.Name, host.res.Dialect)
			}
		}
		run.Concurrency = registry.WorkerConcurrency(d.worker)
		if s.concurrency != nil {
			run.Concurrency = *s.concurrency
		}
		run.Instances = ir.DefaultWorkerInstances
		if s.instances != nil {
			run.Instances = *s.instances
		}
		if s.maxInstances != nil {
			if *s.maxInstances < run.Instances {
				r.fail(CodeInvalidSettings, "worker %s may run up to %d instances (maxInstances), under its %d (instances), the fewest it runs", name, *s.maxInstances, run.Instances)
			}
			run.MaxInstances = *s.maxInstances
		}
		switch {
		case s.mode == ir.WorkerModeDrain:
			run.Mode = ir.WorkerModeDrain
			run.IdleSeconds = ir.DefaultWorkerIdleSeconds
			if s.idle != "" {
				// applyWorkerSettings checked it.
				run.IdleSeconds, _ = registry.TimeoutSeconds(s.idle)
			}
			if s.maxInstances != nil {
				r.fail(CodeInvalidSettings, "worker %s runs in drain mode (%s set it) and sets maxInstances (%s set it); a worker in drain mode runs when its queue has messages and exits when it has none, and instances is how many of it may run at once, so leave maxInstances out (D145)",
					name, s.workerFrom["mode"], s.workerFrom["maxInstances"])
			}
			// A behavior worker drains too (D145): its loops take one slot
			// for them all and stop together, the behaviors' core wakes
			// it for the events, the deadlines due soon and the row writes
			// of each command, and wakeWorkers wakes it for each of its
			// queues. A write past the core, a raw SQL one, and a deadline
			// due later wait for its tick.
		case s.idle != "":
			r.fail(CodeInvalidSettings, "worker %s sets idle (%s set it) and does not run in drain mode; only a worker with mode %q exits when it is idle (D145)", name, s.workerFrom["idle"], ir.WorkerModeDrain)
		}
		if s.tick != "" {
			// applyWorkerSettings checked it.
			run.TickSeconds, _, _ = registry.WorkerTick(s.tick)
		}
		if s.enabled != nil && !*s.enabled {
			run.Instances, run.MaxInstances = 0, 0
		}
		if run.Scales() {
			// A scaler counts the messages of each of its queues' tables
			// (D53, amended): a table its class's @table names (D85), or
			// the class's name with _queue.
			for _, queue := range run.AllQueues() {
				table := r.services[db].QueueTables[queue]
				if table == "" {
					table = sqlutil.QueueTableName(&ir.TypeDef{Name: queue})
				}
				run.Tables = append(run.Tables, table)
			}
		}
		run.GraceSeconds = registry.WorkerGraceSeconds(d.worker)
	}
}

// wakeWorkers gives each deployable that may enqueue to the queue of a
// worker in drain mode that worker among its Wakes (D145). Nothing of such
// a worker runs while its queue is empty, so an enqueue has to start it,
// where its platform can be started: the deployable's platform gives it
// the wake, the worker's platform gives it the right to use it (the
// worker's WokenBy), and a platform that provides none leaves the worker
// to its tick. The resolver cannot see
// which code enqueues, so it takes every deployable that runs an API's
// code, a server, a job, a worker or an app, with a sql edge to the
// database that holds the queue, but the worker itself, which runs
// whenever it enqueues. A worker the environment turns off is not woken.
//
// A worker whose platform runs it at the firings of a schedule
// (registry.PlatformSpec.WakesWorkers: a Cron Trigger's on Cloudflare) is
// woken whatever its mode (D151): a message due before the next firing,
// an urgent deadline or an event, starts a run that waits for it. A
// behavior worker is woken for each of its queues, in drain mode too: its
// deadline queue, its change queue, whose trigger the behaviors' core
// wakes for, and its event queue.
func (r *resolver) wakeWorkers() {
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		w := r.deployables[name]
		run := w.res.Worker
		if w.res.Kind != ir.DeployableWorker || (!run.Drains() && !w.platform.WakesWorkers) || run.Instances == 0 || run.Database == "" {
			continue
		}
		queues := run.AllQueues()
		for _, id := range slices.Sorted(maps.Keys(r.edges)) {
			e := r.edges[id]
			if e.res.Kind != ir.EdgeSQL || e.res.Service.Name != run.Database || e.from == w {
				continue
			}
			switch e.from.res.Kind {
			case ir.DeployableServer, ir.DeployableJob, ir.DeployableWorker, ir.DeployableApp:
			default:
				continue
			}
			for _, queue := range queues {
				e.from.res.Wakes = append(e.from.res.Wakes, ir.ResolvedWake{Worker: name, Queue: queue, Database: run.Database, Platform: w.res.Platform, ResourceName: w.res.ResourceName, TickSeconds: run.TickSeconds})
			}
			w.res.WokenBy = append(w.res.WokenBy, ir.ResolvedWaker{Deployable: e.from.res.Name, Platform: e.from.res.Platform})
		}
	}
}

// behaviorQueueWhat names what a behavior queue of each kind holds, for
// the refusal of one nothing drains.
var behaviorQueueWhat = map[string]string{
	ir.BehaviorQueueDeadlines: "deadline queue",
	ir.BehaviorQueueChanges:   "change queue",
	ir.BehaviorQueueEvents:    "event queue",
}

// checkBehaviorQueues refuses an environment that runs a database one of
// whose tables keeps a deadline, change or event queue (D103, D104) that
// no worker the environment runs drains (D151). Its change trigger writes
// a message for every write of a row, its behaviors arm deadlines and emit
// events into the others, and nothing else claims them: they would grow
// while no deadline fires, no change is heard and no event is handled.
// The verifier warns of a table no @behaviorWorker of an API runs; this is
// the deploy's check, which sees which workers the environment runs: a
// worker counts once it claims the queue and the environment runs at
// least one instance of it. Each refusal names the database, the table,
// the queue and what it holds.
func (r *resolver) checkBehaviorQueues() {
	drained := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		d := r.deployables[name]
		run := d.res.Worker
		if d.res.Kind != ir.DeployableWorker || run == nil || (run.Instances == 0 && !run.Scales()) || run.Database == "" {
			continue
		}
		for _, queue := range run.AllQueues() {
			drained[run.Database+"/"+queue] = true
		}
	}
	for _, db := range slices.Sorted(maps.Keys(r.members)) {
		svc := r.services[db]
		if svc == nil || svc.Kind != ir.SchemaKindDB || len(svc.BehaviorQueues) == 0 {
			continue
		}
		if host, ok := r.byService[db]; !ok || r.deployables[host] == nil {
			continue
		}
		for _, queue := range slices.Sorted(maps.Keys(svc.BehaviorQueues)) {
			if drained[db+"/"+queue] {
				continue
			}
			bq := svc.BehaviorQueues[queue]
			what := behaviorQueueWhat[bq.Kind]
			if what == "" {
				what = bq.Kind + " queue"
			}
			r.fail(CodeUnrealizable, "environment %s runs database %s, whose table %s keeps its %s in queue %s, and no worker the environment runs drains it: its messages would wait for good; declare @behaviorWorker(%s) on an API over %s and run it in environment %s, or turn on the one its settings turn off (D103, D151)",
				r.envName(), db, bq.Row, what, queue, bq.Row, db, r.envName())
		}
	}
}
