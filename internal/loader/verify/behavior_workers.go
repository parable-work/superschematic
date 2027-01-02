package verify

import (
	"github.com/parable-work/superschematic/internal/behaviorconfig"
	"github.com/parable-work/superschematic/internal/loader/behaviorops"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// CheckBehaviorWorkers runs the checks of the API's @behaviorWorker
// classes alone (checkBehaviorWorkers), which Run runs among the rest. The
// loader runs it before it gives each its table's queue
// (behaviorops.ExpandWorkers), which it runs before Run, so the worker
// meets every check an authored worker meets.
func CheckBehaviorWorkers(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
	checkBehaviorWorkers(schema, in, r)
	return r
}

// checkBehaviorWorkers validates the API's @behaviorWorker classes (D103):
// each is in an API, names no queue of its own, and names a table of the
// API's database (its authDb, or its one DB dependency, in.Database) that
// the API imports from it, which is a table, and whose
// behaviors arm deadlines, hear its writes or emit events (D104), so the
// database holds a queue the worker runs; and an API runs a table's
// behaviors from one worker. A worker of a table whose behaviors emit
// events hands each to a method of the API's Workers, and adds the types
// of each event and its payload (behaviorops.ExpandWorkers): no @worker
// takes a method's name, and no type the API declares takes a type's
// (checkBehaviorWorkerEvents). Run runs it again after the loader filled
// each worker's queue, which it does not refuse.
func checkBehaviorWorkers(schema *ir.Schema, in Input, r *Result) {
	var workers []*ir.Worker
	for _, worker := range schema.Workers {
		if worker != nil && worker.BehaviorWorker != nil {
			workers = append(workers, worker)
		}
	}
	if len(workers) == 0 {
		return
	}
	if schema.Kind != ir.SchemaKindAPI {
		for _, worker := range workers {
			r.errorOn(worker.Name, "", "%s: @behaviorWorker is only allowed in an API schema (this schema has kind %s)", worker.Name, schema.Kind)
		}
		return
	}
	var formed []*ir.Worker
	for _, worker := range workers {
		if worker.Queue != "" && worker.Origin != ir.OriginBehavior {
			r.errorOn(worker.Name, "", "@behaviorWorker %s names queue %s: a behavior worker runs its table's queues, which the build adds (D103)", worker.Name, worker.Queue)
			continue
		}
		formed = append(formed, worker)
	}
	if len(formed) == 0 {
		return
	}
	db, ok := apiDatabase(schema, formed, "@behaviorWorker", "behaviors", func(worker *ir.Worker) (string, string) {
		return worker.Name, worker.BehaviorWorker.Type
	}, r)
	if !ok {
		return
	}
	reg := in.registry()
	run := map[string]string{}
	for _, worker := range formed {
		typeName := worker.BehaviorWorker.Type
		if !importedFromDatabase(schema, db, worker.Name, "@behaviorWorker", typeName, tableImport, r) || in.Database == nil {
			continue
		}
		td := in.Database.Types[typeName]
		switch {
		case td == nil:
			r.errorOn(worker.Name, "", "%s: @behaviorWorker names %s, which %s does not declare", worker.Name, typeName, in.Database.Name)
			continue
		case td.Role != ir.RoleDBTable || td.JsonField:
			r.errorOn(worker.Name, "", "%s: @behaviorWorker names %s, which is not a table of %s: a behavior worker runs a table's behaviors (D103)", worker.Name, typeName, in.Database.Name)
			continue
		case !runsDeadlines(td, in.Database, reg) && in.Database.BehaviorQueueOf(typeName, ir.BehaviorQueueChanges) == nil && in.Database.BehaviorQueueOf(typeName, ir.BehaviorQueueEvents) == nil:
			r.errorOn(worker.Name, "", "%s: @behaviorWorker names %s, whose behaviors arm no deadlines, hear no writes and emit no events, so the worker has nothing to run (D103, D104)", worker.Name, typeName)
			continue
		}
		if other, taken := run[typeName]; taken {
			r.errorOn(worker.Name, "", "%s: @behaviorWorker names %s, which %s names too: an API runs a table's behaviors from one worker", worker.Name, typeName, other)
			continue
		}
		run[typeName] = worker.Name
		checkBehaviorWorkerEvents(schema, worker, td, in.Database, reg, r)
		warnReleaseLeasesUnheld(schema, worker, td, in.Database, r)
	}
}

// checkBehaviorWorkerEvents refuses a name the events of worker's table,
// td, give the API that it already holds (D104): the Workers method each
// event is handed to (behaviorops.EventMethod) is no @worker's, whose
// method of Workers has its class's name, and the types the loader adds
// for each event and its payload (behaviorops.EventType, EventPayloadType)
// are no type or input the API declares. A type the loader added
// (ir.OriginBehavior), as Run meets it after the expansion, is its own.
func checkBehaviorWorkerEvents(schema *ir.Schema, worker *ir.Worker, td *ir.TypeDef, db *ir.Schema, reg *registry.Registry, r *Result) {
	if db.BehaviorQueueOf(td.Name, ir.BehaviorQueueEvents) == nil {
		return
	}
	workers := map[string]bool{}
	for _, other := range schema.Workers {
		if other != nil && other.BehaviorWorker == nil {
			workers[other.Name] = true
		}
	}
	for _, event := range behaviorops.WorkerEvents(worker.Name, td, reg) {
		if workers[event.Method] {
			r.errorOn(worker.Name, "", "%s: @behaviorWorker(%s) hands %s's event %s to the Workers method %s, which is the name of the @worker %s: rename one (D104)", worker.Name, td.Name, event.Use, event.Kind, event.Method, event.Method)
		}
		for _, name := range []string{event.Payload, event.Event} {
			if declared := schema.Types[name]; (declared != nil && declared.Origin != ir.OriginBehavior) || schema.Inputs[name] != nil {
				r.errorOn(worker.Name, "", "%s: @behaviorWorker(%s) adds the type %s for %s's event %s, which %s declares: rename it (D104)", worker.Name, td.Name, name, event.Use, event.Kind, schema.Name)
			}
		}
	}
}

// warnReleaseLeasesUnheld warns, never refuses, when worker runs the misses
// of td's Presence, whose releaseLeases names a table whose Lease names an
// overridePermission the worker's permissions do not cover (D104): a miss
// expires the principal's leases there through Lease's expire, which checks
// that permission against the deadline's caller, the worker, so without it
// every miss fails and the worker releases it to fall due again.
func warnReleaseLeasesUnheld(schema *ir.Schema, worker *ir.Worker, td *ir.TypeDef, db *ir.Schema, r *Result) {
	config, ok := implementedConfig(td, presenceBehavior)
	if !ok {
		return
	}
	presence, read := behaviorconfig.Read[behaviorconfig.Presence](config)
	if len(config.Config) == 0 || !read {
		return
	}
	for _, name := range presence.ReleaseLeases {
		leased := db.Types[name]
		if leased == nil {
			continue
		}
		lease, ok := implementedConfig(leased, leaseBehavior)
		if !ok {
			continue
		}
		permission := leaseOverridePermission(lease)
		if permission == "" || coveredBy(permission, worker.BehaviorWorker.Permissions) {
			continue
		}
		r.warnOn(worker.Name, "", "%s: %s runs %s's misses, which expire the leases %s's Presence releases on %s through Lease's expire, which needs %s's Lease overridePermission %s: list it in the worker's permissions, or every miss fails (D104)", schema.Name, worker.Name, td.Name, td.Name, name, name, permission)
	}
}

// runsDeadlines reports whether td's behaviors arm deadlines and db holds
// their queue.
func runsDeadlines(td *ir.TypeDef, db *ir.Schema, reg *registry.Registry) bool {
	return len(armingBehaviors(td, reg)) > 0 && db.BehaviorQueueOf(td.Name, ir.BehaviorQueueDeadlines) != nil
}
