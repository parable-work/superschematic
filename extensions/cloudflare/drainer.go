package cloudflare

import (
	"encoding/json"
	"fmt"
	"strconv"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The drainer platform (D92): a TypeScript queue worker is a Cloudflare
// Worker of its own, named as a server's is (workerName), which runs the
// bundle its package's bundle.ts writes from the generated drain.ts, under
// a Cron Trigger that fires it every minute. A Worker runs per firing, not
// until it is stopped, so each firing runs the worker's claim loop for a
// window, WORKER_DRAIN_SECONDS, then stops it as SIGTERM stops a process:
// it claims no more, lets the running handlers finish within the grace and
// gives back the rest. Its window and grace together fit within the CPU
// time a firing may take (DefaultCPUMilliseconds, or its cpuMs), so a
// firing ends before Cloudflare stops it, whatever its handlers do: the
// window is ir.DefaultWorkerDrainSeconds, or less when the CPU time leaves
// less, and a drainSeconds that does not fit is refused (D151, #600). The
// queue stays its table, so its keys, serialization, backoff,
// retention and dead messages are the table's
// (D53, D68, D80) whoever claims it, an enqueue still commits with the
// write that caused it, and @enqueueOnChange's triggers still feed it. A
// message waits at most the gap between one firing's window and the next
// minute, and the claim loop's idle wait, a second, within a window.
//
// Its Worker is the three nodes a server's is (workerNodes), workers.dev
// off, since a worker serves no request, and its version holds the
// bundle, the API's config as bindings (bundleVersion), and two plain_text
// bindings the runtime reads: WORKER_CONCURRENCY, how many messages a
// firing handles at a time, and WORKER_DRAIN_SECONDS. Its database is on
// Hyperdrive (hyperdrive.go), or on D1 (d1.go), whose queues its drain.ts
// claims over the d1 binding, each claim in the binding's turn with the
// repositories' (D189, #702).
//
// A behavior worker (D103, D151) is a drainer too: its drain.ts runs its
// table's deadline, change and event queues at each firing, each claiming
// batches of up to its concurrency, with the handlers its main.ts runs
// under stack dev, its window held to its CPU time as every drainer's is.
// A firing that leaves a backlog logs a warning naming the queue, and the
// next firing takes the rest.
//
// Every drainer's Worker is also a Workflow of the class its drain.ts
// exports, which a write wakes before the next firing, and a drainer
// another drainer wakes has a wake relay too (wakes.go).
//
// A worker the environment runs on more than one instance (#670) runs that
// many claim loops at each firing: the firing's own, and one run of its
// Workflow for each other instance, which the firing starts through its own
// wake relay before it claims (fanOutFiring in the TypeScript runtime's
// ./workers), each an invocation with CPU time of its own. Its version binds
// WORKER_INSTANCES, WORKER_SELF_WAKE and the relay, as a lengthened tick's
// does. A run's id is the firing's and the instance's, so a firing
// Cloudflare retries starts none twice, and a run stops once the queue held
// and found nothing for a while, as a wake's does, so a quiet queue keeps
// one claim loop for the window, not each. Overlapping claims are what a
// wake's run and a firing already make: a claim takes a message once,
// whoever claims (D53, D80). Instances are at most MaxDrainerInstances.

// Drainer runs TypeScript workers as Cloudflare Workers that drain their
// queues at each firing of a Cron Trigger.
const Drainer = "cloudflare.drainer"

// A worker's edges are its API's (D53): its calls to a server on Workers,
// its buckets on R2 and its database on Hyperdrive. Their connectors are a
// server's: a worker calls through a service binding, since it has no app
// of its own to call in process.
const (
	DrainerHTTPConnector = "cloudflare.drainer-workers"
	DrainerR2Connector   = "cloudflare.drainer-r2"
)

// MaxDrainerInstances is the most instances a worker on the drainer
// platform runs (#670): each holds up to the runtime's four connections
// through Hyperdrive (DEFAULT_MAX_CONNECTIONS in ./hyperdrive), so a firing
// of 25 holds at most 100, and its fan-out is 24 calls to its relay, each
// a subrequest of the firing's invocation. A queue that needs more claims
// at once raises the worker's concurrency.
const MaxDrainerInstances = 25

// DefaultCPUMilliseconds is the CPU time an invocation of a Worker may
// take unless its version's limits say otherwise: 30 seconds, by the CPU
// time table of Cloudflare's Workers limits (developers.cloudflare.com/
// workers/platform/limits). A behavior worker's window and grace fit
// within it, or within its cpuMs (D151).
const DefaultCPUMilliseconds = 30_000

// DrainSchedule is the default Cron Trigger a drainer's Worker fires on:
// every minute, the shortest a Cron Trigger takes. A worker's `tick`
// setting or the environment's `cloudflare.drainerTick` lengthens it to
// any evenly spaced minute divisor up to 1h (e.g. `*/15 * * * *` or
// `0 * * * *`).
const DrainSchedule = "* * * * *"

// DefaultDrainTickSeconds is the default fallback tick of a drainer in
// seconds (1 minute, matching DrainSchedule).
const DefaultDrainTickSeconds = 60

// defaultDrainerTickSeconds returns the environment's default drainer tick
// in seconds: DefaultDrainTickSeconds unless cloudflare.drainerTick sets
// another valid worker tick duration.
func defaultDrainerTickSeconds(v accountValues) (int, error) {
	if v.drainerTick == "" {
		return DefaultDrainTickSeconds, nil
	}
	seconds, _, err := registry.WorkerTick(v.drainerTick)
	if err != nil {
		return 0, fmt.Errorf("cloudflare drainerTick: %w", err)
	}
	return seconds, nil
}

// drainerTick returns a drainer's effective tick in seconds and its
// five-field UTC Cron Trigger schedule: the worker's own `tick` overrides
// the environment's `cloudflare.drainerTick`, which overrides the 1m
// default.
func drainerTick(v accountValues, run *ir.ResolvedWorker) (int, string, error) {
	seconds, err := defaultDrainerTickSeconds(v)
	if err != nil {
		return 0, "", err
	}
	if run != nil && run.TickSeconds > 0 {
		seconds = run.TickSeconds
	}
	_, schedule, err := registry.WorkerTickCron(seconds)
	if err != nil {
		return 0, "", err
	}
	return seconds, schedule, nil
}

// drainerSettings is the schema of a worker's settings on the drainer
// platform: Workers Logs, on by default; cpuMs, the CPU time a firing may
// take, Cloudflare's default when unset, whose handlers' work counts and
// whose waits do not; telemetry, as a job's; and drainSeconds, how long each
// firing claims, ir.DefaultWorkerDrainSeconds unless set.
const drainerSettings = `{
  "type": "object",
  "properties": {
    "logs": {"type": "boolean"},
    "cpuMs": {"type": "integer", "minimum": 1, "maximum": 300000},
    "telemetry": {"type": "boolean"},
    "drainSeconds": {"type": "integer", "minimum": 1, "maximum": 900}
  },
  "additionalProperties": false
}`

// drainerPlatform is the drainer platform's registration.
func drainerPlatform() registry.PlatformSpec {
	return registry.PlatformSpec{
		Name:      Drainer,
		Kind:      ir.DeployableWorker,
		Languages: []string{registry.APILanguageTypeScript},
		Artifact:  ir.ArtifactBundle,
		Settings:  json.RawMessage(drainerSettings),
		NameOf:    workerName,
		AddressOf: func(registry.PlatformContext) any { return nil },
		Lower:     lowerDrainer,
		// A worker here drains at a Cron Trigger's firings, so a message
		// due before the next one wakes it, whatever its mode (D151).
		WakesWorkers: true,
	}
}

// lowerDrainer lowers a worker to its Worker's three nodes, workers.dev
// off, whose version runs its bundle, and, unless the environment runs it
// on no instance, a Cron Trigger every minute once its deployment is there.
// More than one instance binds WORKER_INSTANCES and the worker's own wake
// relay, through which each firing starts its other claim loops (#670).
// It refuses, as unrealizable: more than MaxDrainerInstances; an instance
// range, maxInstances over instances, which only gcp's worker pools scale
// (D53, amended; #688): a drainer's instances are claim loops each firing
// starts, which exit once the queue is empty, so its instances are already
// the most it runs; and a window and grace past the CPU time a firing may
// take, which Cloudflare would cut short. The CPU time is at most 300 s, so
// they never reach MaxScheduledRunSeconds.
func lowerDrainer(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	env := ctx.Environment
	v := targetValuesOf(env.Values)
	run := d.Worker
	if run == nil {
		return registry.Lowered{}, fmt.Errorf("worker %s has no run", d.Name)
	}
	if err := checkWorkerName("the Worker of worker "+d.Name, d.ResourceName, workerNameParts(env, d, "the worker")); err != nil {
		return registry.Lowered{}, err
	}
	if run.Instances > MaxDrainerInstances {
		return registry.Lowered{}, registry.Unrealizable("worker %s runs %d instances in environment %s, and on Workers each firing of its Cron Trigger starts a claim loop per instance, %d at most (MaxDrainerInstances), each holding up to 4 connections to its database; raise its concurrency, %d, which each claim loop handles at a time, and set instances to %d or fewer", d.Name, run.Instances, env.Name, MaxDrainerInstances, run.Concurrency, MaxDrainerInstances)
	}
	if run.MaxInstances > run.Instances {
		return registry.Lowered{}, registry.Unrealizable("worker %s may run up to %d instances (maxInstances) in environment %s, over its %d (instances), and a drainer scales with no queue's depth: each firing starts its instances' claim loops, which exit once the queue is empty, so instances is already the most it runs (D53, amended); leave maxInstances out and set instances to the most it should run", d.Name, run.MaxInstances, env.Name, run.Instances)
	}
	grace := run.GraceSeconds
	if grace <= 0 {
		grace = ir.DefaultWorkerGraceSeconds
	}
	drain := ir.DefaultWorkerDrainSeconds
	set, hasDrain := wholeNumber(d.Settings["drainSeconds"])
	if hasDrain {
		drain = int(set)
	}
	// A firing ends before the invocation's CPU limit (D151, #600): its
	// window and grace, wall time, bound the CPU time it takes, whatever
	// its handlers do, a @worker's as a behavior worker's.
	what, decorator := "worker", "@worker"
	if len(run.Queues) > 0 {
		what, decorator = "behavior worker", "@behaviorWorker"
	}
	cpu := DefaultCPUMilliseconds
	if n, ok := wholeNumber(d.Settings["cpuMs"]); ok {
		cpu = int(n)
	}
	budget := cpu/1000 - grace
	switch {
	case budget < 1:
		return registry.Lowered{}, registry.Unrealizable("%s %s lets its handlers finish for %s, and a firing on Workers may take %dms of CPU time (cpuMs), which leaves it no time to claim; raise cpuMs or shorten its %s's grace (D151)", what, d.Name, seconds(grace), cpu, decorator)
	case hasDrain && drain > budget:
		return registry.Lowered{}, registry.Unrealizable("%s %s claims for %s and lets its handlers finish for %s at each firing, and a firing on Workers may take %dms of CPU time (cpuMs), which the two must fit within so the firing ends before Cloudflare stops it; shorten drainSeconds to %d or raise cpuMs (D151)", what, d.Name, seconds(drain), seconds(grace), cpu, budget)
	case !hasDrain && drain > budget:
		drain = budget
	}
	tickSeconds, cron, err := drainerTick(v, run)
	if err != nil {
		return registry.Lowered{}, fmt.Errorf("worker %s: %w", d.Name, err)
	}
	version, err := bundleVersion(ctx, v)
	if err != nil {
		return registry.Lowered{}, err
	}
	plainBindings := []map[string]any{
		{"type": bindingPlainText, "name": ir.WorkerConcurrencyVariable, "text": strconv.Itoa(run.Concurrency)},
		{"type": bindingPlainText, "name": ir.WorkerDrainSecondsVariable, "text": strconv.Itoa(drain)},
	}
	if tickSeconds > DefaultDrainTickSeconds {
		plainBindings = append(plainBindings, map[string]any{
			"type": bindingPlainText,
			"name": ir.WorkerTickSecondsVariable,
			"text": strconv.Itoa(tickSeconds),
		})
	}
	// When the fallback cron is lengthened beyond 1 minute, an active
	// drainer binds its own wake relay so a firing that ends with a
	// backlog or an upcoming retry/deadline due before the next cron can
	// schedule a one-shot continuation run without keeping the database
	// awake on empty cron ticks.
	selfWake := tickSeconds > DefaultDrainTickSeconds && run.Instances > 0
	// A drainer of more than one instance starts its other claim loops at
	// each firing as runs of its Workflow, through the same relay (#670).
	fanOut := run.Instances > 1
	if fanOut {
		plainBindings = append(plainBindings, map[string]any{
			"type": bindingPlainText,
			"name": ir.WorkerInstancesVariable,
			"text": strconv.Itoa(run.Instances),
		})
	}
	if selfWake || fanOut {
		plainBindings = append(plainBindings, map[string]any{
			"type": bindingPlainText,
			"name": ir.WorkerSelfWakeVariable,
			"text": wakeBinding(d.Name),
		})
	}
	for _, b := range plainBindings {
		if err := addBinding(version, b); err != nil {
			return registry.Lowered{}, fmt.Errorf("worker %s: %w", d.Name, err)
		}
	}
	// A drainer wakes another drainer through the other's wake relay
	// (#600, #862, wakes.go): a service binding to the relay's Worker, which
	// its own Worker waits for (destroy ordering), and whose bootstrap
	// deployment its version waits for (so Cloudflare resolves WAKE_<WORKER>
	// on first deploy without error 10145), so nothing waits for the other's
	// version.
	waits, err := addWakes(d, v, version, true)
	if err != nil {
		return registry.Lowered{}, err
	}
	if selfWake || fanOut {
		relayWorker := workerID(relayID(d.Name))
		binding := map[string]any{"type": bindingService, "name": wakeBinding(d.Name), "service": ir.Output{Resource: relayWorker, Name: "name"}}
		if err := addBinding(version, binding); err != nil {
			return registry.Lowered{}, fmt.Errorf("worker %s: %w", d.Name, err)
		}
		waits.worker = append(waits.worker, relayWorker)
		waits.version = append(waits.version, relayBootstrapID(d.Name))
	}
	logs := settingBool(d.Settings, "logs", true)
	out := registry.Lowered{Resources: workerNodes(d, v, false, logs, version)}
	// The Worker waits for each Worker its service bindings name, so a
	// destroy removes it, with its bindings, first (calls.go), and its
	// version waits for each wake relay's bootstrap deployment (#862).
	out.Resources[0].DependsOn = bindingDependencies(d)
	waitForWakes(out.Resources, waits)
	waitForMemoryStores(out.Resources, d)
	if run.Instances > 0 {
		// The Workflow a wake creates an instance of, of the class the
		// deployment's version exports, so it waits for the deployment
		// (D151).
		out.Resources = append(out.Resources, &ir.Resource{
			ID:        workflowID(d.Name),
			Type:      TypeWorkflow,
			DependsOn: []string{deploymentID(d.Name)},
			Properties: map[string]any{
				"accountId":    v.accountID,
				"workflowName": d.ResourceName,
				"scriptName":   ir.Output{Resource: workerID(d.Name), Name: "name"},
				"className":    ir.QueueWakeClass,
			},
		})
		out.Resources = append(out.Resources, &ir.Resource{
			ID:        scheduleID(d.Name),
			Type:      TypeWorkersCronTrigger,
			DependsOn: []string{deploymentID(d.Name)},
			Properties: map[string]any{
				"accountId":  v.accountID,
				"scriptName": ir.Output{Resource: workerID(d.Name), Name: "name"},
				"schedules":  []any{map[string]any{"cron": cron}},
			},
		})
		// Another drainer's writes reach this one's queues, this drainer
		// self-wakes between lengthened fallback ticks, or its firings start
		// its other instances: it uses a wake relay whose version binds the
		// Workflow (#600, #670).
		if wokenByDrainer(d) || selfWake || fanOut {
			relay, err := wakeRelay(ctx, v, logs)
			if err != nil {
				return registry.Lowered{}, err
			}
			out.Resources = append(out.Resources, relay...)
		}
	}
	out.Secrets = telemetrySecrets(env, d)
	return out, nil
}
