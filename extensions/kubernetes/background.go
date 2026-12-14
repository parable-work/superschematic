package kubernetes

import (
	"fmt"
	"maps"
	"slices"
	"strconv"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/resname"
)

// The platforms of what serves no HTTP (section 21.2): jobs, workers and
// derivers. Each is what lowerPod makes of it, a ServiceAccount and its
// pods' template, as a server's are, so it takes its API's config,
// secrets and calls the way a server of the API does, and a NetworkPolicy
// that admits no peer to its pods, since nothing calls it. It has no
// Service, no port and no probe: its entrypoint serves none (sections 8.7
// and 8.8).

const (
	// onDemandSchedule is the schedule of a job's CronJob when the
	// environment runs it on no schedule: February 31, which never comes.
	// The CronJob is suspended as well, so it holds the job's pod template,
	// its image pinned, for a run on demand to start a Job from.
	onDemandSchedule = "0 0 31 2 *"

	// cronJobNameMax is the longest a CronJob's name may be: the
	// controller names each Job it starts after it, with eleven characters
	// more, and a Job's name is a label of at most 63.
	cronJobNameMax = 52

	// workerReleaseSeconds is how long a worker's pod has, past the
	// worker's grace, to give back the messages its handlers did not finish
	// and exit, before the kubelet kills it.
	workerReleaseSeconds = 10
)

// lowerCronJob lowers a job (D52) to what lowerPod makes of it, a CronJob
// named after the deployable and its NetworkPolicy:
//
//   - a schedule the environment runs is the CronJob's, in the job's time
//     zone. A job the environment runs on no schedule has a suspended
//     CronJob that never fires, which holds its pod template for a run on
//     demand, as the gcp target's Cloud Run job does;
//   - each run is a Job of one pod that is never restarted in place, so
//     each try is a pod of its own: the job's retries are the Job's
//     backoffLimit, and its timeout each pod's activeDeadlineSeconds, so
//     it bounds each try, as on Cloud Run;
//   - runs may overlap (concurrencyPolicy Allow), as a Cloud Scheduler
//     job starts an execution whether or not the last one ended.
//
// A job whose name is longer than a CronJob's may be is unrealizable.
func lowerCronJob(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	env := ctx.Environment
	v := valuesOf(env)
	run := d.Job
	if run == nil {
		return registry.Lowered{}, fmt.Errorf("job %s has no run", d.Name)
	}
	if n, _ := resname.LiteralLength(d.ResourceName); n > cronJobNameMax {
		return registry.Lowered{}, registry.Unrealizable("job %s: its name on kubernetes, %s, is %d characters before any parameter's value, and a CronJob's name is at most %d, since each Job it starts takes its name and eleven characters more; rename the job's class or its API", d.Name, kebab(d.Name), n, cronJobNameMax)
	}
	out, p, err := lowerPod(ctx, nil)
	if err != nil {
		return registry.Lowered{}, err
	}
	timeout := run.TimeoutSeconds
	if timeout <= 0 {
		timeout = ir.DefaultJobTimeoutSeconds
	}
	p.spec["restartPolicy"] = "Never"
	p.spec["activeDeadlineSeconds"] = timeout
	schedule, suspend := run.Schedule, false
	if schedule == "" {
		schedule, suspend = onDemandSchedule, true
	}
	spec := map[string]any{
		"schedule":          schedule,
		"suspend":           suspend,
		"concurrencyPolicy": "Allow",
		"jobTemplate": map[string]any{
			"metadata": map[string]any{"labels": labels(env, d)},
			"spec": map[string]any{
				// Kubernetes' default is 6 retries, so none is written as 0.
				"backoffLimit": run.Retries,
				"template":     p.template(),
			},
		},
	}
	if run.TimeZone != "" {
		spec["timeZone"] = run.TimeZone
	}
	out.Resources = append(out.Resources,
		&ir.Resource{ID: d.Name + ".cronjob", Type: TypeCronJob, Properties: map[string]any{
			"metadata": metadata(env, v, d, d.ResourceName),
			"spec":     spec,
		}},
		ingressPolicy(env, v, d, false),
	)
	return out, nil
}

// lowerWorker lowers a worker (D53) to what lowerPod makes of it, a
// Deployment of the worker's instances, none when the environment turns
// it off, so its messages wait and its image stays pinned, and its
// NetworkPolicy. Each pod handles as many messages at a time as the
// worker's concurrency, which reaches the entrypoint as
// ir.WorkerConcurrencyVariable. A stopping pod has the worker's grace and
// workerReleaseSeconds more before the kubelet kills it.
//
// A worker in drain mode (D145), which runs as a job its wakes and a tick
// start, and one whose settings give it a range of instances, which a
// scaler moves with its queues' depth, are unrealizable here yet.
func lowerWorker(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	run := d.Worker
	if run == nil {
		return registry.Lowered{}, fmt.Errorf("worker %s has no run", d.Name)
	}
	if run.Drains() {
		return registry.Lowered{}, registry.Unrealizable("worker %s runs in drain mode, as a job its wakes and its tick start (D145), which the kubernetes target does not run yet (#634); leave its mode out, and its instances keep running", d.Name)
	}
	if run.TickSeconds > 0 {
		return registry.Lowered{}, registry.Unrealizable("worker %s sets tick, how often a worker in drain mode is run; on kubernetes its instances keep running, so leave tick out (D145)", d.Name)
	}
	if run.Scales() {
		return registry.Lowered{}, registry.Unrealizable("worker %s may run from %d to %d instances, and the kubernetes target scales no worker with its queues' depth yet (#634); set instances alone", d.Name, run.Instances, run.MaxInstances)
	}
	vars := []any{map[string]any{"name": ir.WorkerConcurrencyVariable, "value": strconv.Itoa(run.Concurrency)}}
	return lowerLoop(ctx, run.Instances, vars, run.GraceSeconds+workerReleaseSeconds)
}

// lowerDeriver lowers a deriver (D74) to what lowerPod makes of it, a
// Deployment of the deriver's instances, one, or none when the
// environment turns it off, which leaves its fields stale, and its
// NetworkPolicy. Its concurrency reaches the entrypoint as
// ir.WorkerConcurrencyVariable, as a worker's does, and its models and its
// cost cap as ir.DeriverModelsVariable and ir.DeriverDailyCostCapVariable
// (#651).
func lowerDeriver(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	run := d.Deriver
	if run == nil {
		return registry.Lowered{}, fmt.Errorf("deriver %s has no run", d.Name)
	}
	vars := []any{map[string]any{"name": ir.WorkerConcurrencyVariable, "value": strconv.Itoa(run.Concurrency)}}
	variables := run.Variables()
	for _, name := range slices.Sorted(maps.Keys(variables)) {
		vars = append(vars, map[string]any{"name": name, "value": variables[name]})
	}
	return lowerLoop(ctx, run.Instances, vars, 0)
}

// lowerLoop lowers what runs until it is stopped and serves no HTTP, a
// worker or a deriver: a Deployment of instances of its pods, with vars
// after its config, and a stopping pod's grace, Kubernetes' own unless
// graceSeconds is set; and a NetworkPolicy that admits no peer.
func lowerLoop(ctx registry.PlatformContext, instances int, vars []any, graceSeconds int) (registry.Lowered, error) {
	d := ctx.Deployable
	env := ctx.Environment
	v := valuesOf(env)
	out, p, err := lowerPod(ctx, nil)
	if err != nil {
		return registry.Lowered{}, err
	}
	envs, _ := p.container["env"].([]any)
	p.container["env"] = append(envs, vars...)
	if graceSeconds > 0 {
		p.spec["terminationGracePeriodSeconds"] = graceSeconds
	}
	out.Resources = append(out.Resources, deploymentNode(env, v, d, instances, p), ingressPolicy(env, v, d, false))
	return out, nil
}
