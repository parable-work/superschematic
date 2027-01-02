package cloudflare

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

// The wake of a worker on Workers (D151). A worker's Worker drains its
// queues at each firing of a Cron Trigger, a minute apart (drainer.go), so a
// message due before the next firing, an urgent deadline, an event or a
// short delay, would wait for it. Each drainer's Worker is also a
// Workflow, `<worker>.workflow`, of the class its drain.ts exports
// (ir.QueueWakeClass), named as the Worker is: an instance sleeps until the
// message it was created for is due and runs one firing of the drain. A
// deployable that may enqueue to one of the worker's queues
// (ir.ResolvedDeployable.Wakes, which resolution fills for every worker on
// a platform that takes wakes, registry.PlatformSpec.WakesWorkers) holds a
// workflow binding to that Workflow and QUEUE_WAKES, a plain_text binding
// that gives each queue the bindings that wake its workers; its runtime's
// queue client, rules adapter and entrypoint create the instance
// (installQueueWakes in the TypeScript runtime's ./workers).
//
// The binding names the Workflow by the worker's resource name, and the
// deployable's version waits for the Workflow's node, so the Workflow
// exists before a version binds to it. The Workflow waits for the worker's
// deployment, which waits for its version and its Worker, whose service
// bindings wait for its callees' Worker nodes alone (calls.go), never a
// version: a server the worker calls may wake it without a cycle. A
// server and a job bind the Workflow itself.
//
// A drainer wakes another drainer through the other's wake relay (#600):
// two drainers over one database each wake the other, and a version that
// bound the other's Workflow would wait for it, which waits for the other's
// version, which would wait for the first's Workflow. The relay is a Worker
// of the woken drainer's own, `<worker>.wake-relay`, named as the worker's
// Worker with `-wake` after it, which runs the script the extension embeds
// (wake-relay.js): its version binds the drainer's Workflow as WORKFLOW and
// waits for it, and its default entrypoint answers the waker's create with
// the Workflow's. A waking drainer holds a service binding of the name a
// server's workflow binding has, WAKE_<WORKER>, to the relay's Worker node,
// which sits in infrastructure and waits for nothing, and its own Worker
// node waits for the relay's, so a destroy removes the binding first, as a
// service binding's caller goes before its callee (calls.go).
//
// Cloudflare rejects a WorkerVersion upload whose service binding targets a
// Worker script with zero deployments (error 10145, #862). Because a relay's
// real version binds WORKFLOW and must wait for the woken drainer's Workflow,
// first deploys (or adding a new drainer to an existing stack) would deadlock
// if the relay had no deployment before rollout. Each relay therefore also
// emits `<worker>.wake-relay.bootstrap`, a frozen zero-binding WorkerVersion
// (wake-relay-bootstrap.js) with deploy=true in infrastructure, and every
// waking drainer's version waits for each target relay's bootstrap node. Once
// the woken drainer's Workflow exists in rollout, `<worker>.wake-relay.version`
// (which waits for both the bootstrap node and the Workflow) and the relay's
// single `<worker>.wake-relay.deployment` switch 100% of traffic to
// wake-relay.js. Keeping the bootstrap script and compatibility date frozen
// ensures steady-state deploys and future upgrades to wake-relay.js or
// CompatibilityDate leave `<worker>.wake-relay.bootstrap` untouched and never
// flap live traffic back to the placeholder. Nothing of the waking drainer's
// waits for the woken one's version, so the graph stays acyclic however the
// drainers wake each other. A drainer no other drainer wakes has no relay.
//
// A Durable Object per environment holding the earliest due time, whose
// alarm runs the drain, is the alternative not taken: a Durable Object
// class is created by a migration that Cloudflare applies on a deploy of a
// script, not on the upload of a version, and this target deploys every
// Worker as a version and a deployment. Nor a workflow binding of the
// other drainer's with no wait, which a first deploy may upload before the
// Workflow exists; nor a Cloudflare Queue between them, resources of
// another kind for a hint the relay carries.

// bindingWorkflow is the binding type of a Workflow.
const bindingWorkflow = "workflow"

// wakeBinding names the workflow binding through which a deployable wakes
// worker, a worker deployable: WAKE_ and its name in upper snake case.
func wakeBinding(worker string) string {
	var b strings.Builder
	b.WriteString("WAKE_")
	for _, r := range worker {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r - 'a' + 'A')
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// wakeKey is the QUEUE_WAKES map key for a queue of database: "<database>/<queue>"
// when database is set, or the bare queue class otherwise.
func wakeKey(database, queue string) string {
	if database == "" {
		return queue
	}
	return database + "/" + queue
}

// wakeWaits are the resource IDs a deployable's Worker and WorkerVersion nodes
// wait for to back its wake bindings: relay Worker nodes on the Worker (for
// destroy ordering), and Workflow or relay bootstrap nodes on the Version (so
// target Workflows or relay deployments exist before upload).
type wakeWaits struct {
	worker  []string
	version []string
}

// addWakes adds to version, a deployable's version on Workers, the wakes of
// the workers on the drainer platform its writes may leave a message for
// (d.Wakes): a binding through which it wakes each worker, and QUEUE_WAKES,
// a JSON object that gives each queue, keyed by "<database>/<queue>", the
// bindings of the workers that drain it, sorted. A server's or a job's
// binding is a workflow binding to the worker's Workflow, and addWakes
// returns those Workflow IDs in version waits; a drainer's (relayed) is a
// service binding to the worker's wake relay, and addWakes returns the relays'
// Worker IDs in worker waits and their bootstrap deployment IDs in version
// waits (#862). All sorted; empty for a deployable with no such wake. A wake
// of a worker another platform runs is that platform's.
func addWakes(d ir.ResolvedDeployable, v accountValues, version map[string]any, relayed bool) (wakeWaits, error) {
	defaultTickSeconds, err := defaultDrainerTickSeconds(v)
	if err != nil {
		return wakeWaits{}, err
	}
	byQueue := map[string]map[string]int{}
	workers := map[string]any{}
	for _, wake := range d.Wakes {
		if wake.Platform != Drainer {
			continue
		}
		name := wakeBinding(wake.Worker)
		key := wakeKey(wake.Database, wake.Queue)
		tickSeconds := wake.TickSeconds
		if tickSeconds <= 0 {
			tickSeconds = defaultTickSeconds
		}
		horizonMs := 0
		if tickSeconds > DefaultDrainTickSeconds {
			horizonMs = tickSeconds * 1000
		}
		if byQueue[key] == nil {
			byQueue[key] = map[string]int{}
		}
		if prev, seen := byQueue[key][name]; !seen || horizonMs > prev {
			byQueue[key][name] = horizonMs
		}
		workers[wake.Worker] = wake.ResourceName
	}
	if len(byQueue) == 0 {
		return wakeWaits{}, nil
	}
	wakes := map[string][]ir.QueueWake{}
	for queue, bindings := range byQueue {
		for _, name := range slices.Sorted(maps.Keys(bindings)) {
			wakes[queue] = append(wakes[queue], ir.QueueWake{Binding: name, HorizonMs: bindings[name]})
		}
	}
	text, err := json.Marshal(wakes)
	if err != nil {
		return wakeWaits{}, fmt.Errorf("the wakes of %s: %w", d.Name, err)
	}
	if err := addBinding(version, map[string]any{"type": bindingPlainText, "name": ir.QueueWakesVariable, "text": string(text)}); err != nil {
		return wakeWaits{}, fmt.Errorf("%s %s: %w", d.Kind, d.Name, err)
	}
	var waits wakeWaits
	for _, worker := range slices.Sorted(maps.Keys(workers)) {
		if relayed {
			relayWorker := workerID(relayID(worker))
			binding := map[string]any{"type": bindingService, "name": wakeBinding(worker), "service": ir.Output{Resource: relayWorker, Name: "name"}}
			if err := addBinding(version, binding); err != nil {
				return wakeWaits{}, fmt.Errorf("%s %s: %w", d.Kind, d.Name, err)
			}
			waits.worker = append(waits.worker, relayWorker)
			waits.version = append(waits.version, relayBootstrapID(worker))
			continue
		}
		binding := map[string]any{"type": bindingWorkflow, "name": wakeBinding(worker), "workflowName": workers[worker]}
		if err := addBinding(version, binding); err != nil {
			return wakeWaits{}, fmt.Errorf("%s %s: %w", d.Kind, d.Name, err)
		}
		waits.version = append(waits.version, workflowID(worker))
	}
	return waits, nil
}

// waitForWakes adds waits to the Worker and WorkerVersion nodes of a
// deployable's Worker nodes (workerNodes).
func waitForWakes(resources []*ir.Resource, waits wakeWaits) {
	if len(waits.worker) > 0 {
		worker := resources[0]
		worker.DependsOn = append(worker.DependsOn, waits.worker...)
		slices.Sort(worker.DependsOn)
		worker.DependsOn = slices.Compact(worker.DependsOn)
	}
	if len(waits.version) > 0 {
		version := resources[1]
		version.DependsOn = append(version.DependsOn, waits.version...)
		slices.Sort(version.DependsOn)
		version.DependsOn = slices.Compact(version.DependsOn)
	}
}

// The script of a wake relay's Worker, the binding through which it creates
// the woken drainer's runs (wake-relay.js), and the frozen bootstrap module
// deployed once in infrastructure so service bindings resolve on first deploy
// without Cloudflare error 10145 (#862).
const (
	WakeRelayModule                     = "wake-relay.js"
	WakeRelayBootstrapModule            = "wake-relay-bootstrap.js"
	WakeRelayWorkflowBinding            = "WORKFLOW"
	wakeRelayBootstrapCompatibilityDate = "2026-09-15"
)

//go:embed wake-relay-bootstrap.js
var wakeRelayBootstrapScript string

// WakeRelayScript returns the script every wake relay's Worker runs: an ES
// module whose default entrypoint answers a waker's create with its
// WORKFLOW binding's (#600).
func WakeRelayScript() string { return workerdconfig.WakeRelayScript }

// WakeRelayBootstrapScript returns the frozen placeholder script every wake
// relay deploys once in infrastructure so waking drainers can bind
// WAKE_<WORKER> before the woken drainer's Workflow exists (#862).
func WakeRelayBootstrapScript() string { return wakeRelayBootstrapScript }

// relayID names a worker's wake relay as its nodes' IDs are made from it:
// `<worker>.wake-relay.worker`, `.bootstrap`, `.version` and `.deployment`.
func relayID(worker string) string { return worker + ".wake-relay" }

// relayBootstrapID names the infrastructure-phase bootstrap WorkerVersion node
// that gives a wake relay an initial live deployment before rollout (#862).
func relayBootstrapID(worker string) string { return relayID(worker) + ".bootstrap" }

// wokenByDrainer reports whether a drainer or container worker may write to
// one of d's queues, so d, a drainer, needs a wake relay.
func wokenByDrainer(d ir.ResolvedDeployable) bool {
	return slices.ContainsFunc(d.WokenBy, func(w ir.ResolvedWaker) bool {
		return w.Platform == Drainer || w.Platform == ContainerWorker
	})
}

// wakeRelay returns the four nodes of the wake relay of the context's
// deployable, a drainer another drainer wakes: a Worker named as the
// drainer's with `-wake` after it, workers.dev off, logs as the drainer's;
// a frozen zero-binding bootstrap WorkerVersion with deploy=true in
// infrastructure so waking drainers can bind WAKE_<WORKER> on first deploy
// (#862); a rollout WorkerVersion running wake-relay.js with the drainer's
// Workflow bound as WORKFLOW (waiting for both the bootstrap node and the
// Workflow); and the relay's single WorkersDeployment switching 100% of
// traffic to that rollout version.
func wakeRelay(ctx registry.PlatformContext, v accountValues, logs bool) ([]*ir.Resource, error) {
	d := ctx.Deployable
	env := ctx.Environment
	name := accountName(env, d.Name, "wake")
	if err := checkWorkerName("the wake relay of worker "+d.Name, name, partsOf(env, "the worker", d.Name, "wake")); err != nil {
		return nil, err
	}
	relay := relayID(d.Name)
	bootstrapID := relayBootstrapID(d.Name)
	bootstrap := &ir.Resource{
		ID:    bootstrapID,
		Type:  TypeWorkerVersion,
		Phase: ir.PhaseInfrastructure,
		Properties: map[string]any{
			"accountId":         v.accountID,
			"workerId":          ir.Output{Resource: workerID(relay), Name: "id"},
			"deploy":            true,
			"mainModule":        WakeRelayBootstrapModule,
			"compatibilityDate": wakeRelayBootstrapCompatibilityDate,
			"modules": []any{map[string]any{
				"name":          WakeRelayBootstrapModule,
				"contentType":   "application/javascript+module",
				"contentBase64": base64.StdEncoding.EncodeToString([]byte(wakeRelayBootstrapScript)),
			}},
		},
	}
	version := map[string]any{
		"mainModule": WakeRelayModule,
		"modules": []any{map[string]any{
			"name":          WakeRelayModule,
			"contentType":   "application/javascript+module",
			"contentBase64": base64.StdEncoding.EncodeToString([]byte(workerdconfig.WakeRelayScript)),
		}},
		"compatibilityDate": CompatibilityDate,
		"bindings": []any{
			map[string]any{"type": bindingWorkflow, "name": WakeRelayWorkflowBinding, "workflowName": d.ResourceName},
		},
	}
	nodes := workerNodes(ir.ResolvedDeployable{Name: relay, ResourceName: name}, v, false, logs, version)
	nodes[1].DependsOn = []string{bootstrapID, workflowID(d.Name)}
	return []*ir.Resource{nodes[0], bootstrap, nodes[1], nodes[2]}, nil
}
