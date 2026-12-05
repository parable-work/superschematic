package gcp

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The Cloud Run worker pool platform (docs/stack-model.md, sections 7.2
// and 8.8, D53): a worker is a Cloud Run worker pool, which runs its image
// with no port and no URL, as many instances as the environment says,
// with its own service account and what a server of its API takes
// (lowerWorkload): the API's secrets, its Cloud SQL volume, its VPC egress
// when it calls a server, and its config. Nothing calls a worker, so the
// pool has no invoker and no IAM of its own.
//
// A worker pool scales manually: its instance count is the worker's
// `instances` setting, one unless set, or, when its settings give it a
// range, what the worker scaler sets within it (scalerNodes). A worker the
// environment turns off
// keeps its pool at zero instances, so its messages wait, its image stays
// pinned in the graph, and a later deploy turns it on again. Each instance
// handles as many messages at a time as the worker's concurrency, which
// reaches the entrypoint as ir.WorkerConcurrencyVariable. A worker pool's
// CPU is always allocated: it bills for its instances' whole lives, as a
// process that claims between messages needs.
//
// Cloud Run sends SIGTERM to an instance it stops and SIGKILL ten seconds
// later. The entrypoint gives its running handlers the worker's grace,
// then releases what has not finished, so a grace of ten seconds or more
// would be cut short and is refused.
//
// A worker in drain mode (D145) is no worker pool: it is a Cloud Run job,
// lowerDrainWorker's, which runs when something starts it and exits when
// its queue is empty, so a queue that is empty most of the day runs
// nothing.

// workerShutdownSeconds is how long Cloud Run lets an instance run after
// SIGTERM before it kills it.
const workerShutdownSeconds = 10

// lowerWorker lowers a worker to what lowerWorkload makes of it and the
// worker pool, named after the deployable as a server's service is
// (serviceName), with manual scaling to the worker's instances.
func lowerWorker(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	v := valuesOf(ctx.Environment)
	run := d.Worker
	if run == nil {
		return registry.Lowered{}, fmt.Errorf("worker %s has no run", d.Name)
	}
	if run.Drains() {
		return lowerDrainWorker(ctx)
	}
	if run.TickSeconds > 0 {
		return registry.Lowered{}, fmt.Errorf("worker %s sets tick, how often a worker in drain mode is run; it runs as a worker pool, whose instances keep running, so leave tick out or set its mode to %q (D145)", d.Name, ir.WorkerModeDrain)
	}
	if run.Scales() {
		if err := checkScaled(ctx); err != nil {
			return registry.Lowered{}, err
		}
	}
	if run.GraceSeconds >= workerShutdownSeconds {
		return registry.Lowered{}, fmt.Errorf("worker %s lets its handlers finish for %ds when it stops, and Cloud Run stops a worker pool's instance %ds after SIGTERM; give its @worker a grace under %ds", d.Name, run.GraceSeconds, workerShutdownSeconds, workerShutdownSeconds)
	}
	out, w, err := lowerWorkload(ctx)
	if err != nil {
		return registry.Lowered{}, err
	}
	container := w.container
	envs, _ := container["envs"].([]any)
	container["envs"] = append(envs, map[string]any{"name": ir.WorkerConcurrencyVariable, "value": strconv.Itoa(run.Concurrency)})
	template := w.template
	template["containers"] = w.containers()
	pool := &ir.Resource{ID: d.Name + ".worker-pool", Type: TypeWorkerPool, Properties: w.labeled(map[string]any{
		"project":            v.project,
		"location":           v.region,
		"name":               d.ResourceName,
		"deletionProtection": false,
		"scaling": map[string]any{
			"scalingMode":         "MANUAL",
			"manualInstanceCount": run.Instances,
		},
		"template": template,
	})}
	out.Resources = append(out.Resources, pool)
	if run.Scales() {
		nodes, err := scalerNodes(ctx, v, pool)
		if err != nil {
			return registry.Lowered{}, err
		}
		out.Resources = append(out.Resources, nodes...)
	}
	return out, nil
}

// The worker scaler (D53, amended; docs/stack-model.md, section 8.8). A
// worker pool runs the instance count it is given, and Cloud Run scales
// none by itself, so a worker whose settings give it a range, maxInstances
// over instances, is scaled by the stack's migration job, run every minute
// with `superschematic-migrate scale` (runtime/migrate, "Scaling"). Its
// nodes:
//
//   - the pool's annotation migrate.ScaleAnnotation holds its scale
//     document: the range, the concurrency, and the database and queue
//     tables its depth is read from, the instance and the database by
//     their nodes' outputs, which the scaler reads from the pool; and the
//     pool ignores its instance count once it exists (IgnoreChanges), so
//     a deploy creates it at instances and leaves the scaler's count. A
//     deploy that moves the range moves the document, and the scaler
//     takes a count outside it to its bound within a minute;
//   - `<worker>.scaler`, the migrator's role on this pool alone: the
//     stack's worker pool scaler role, which bootstrap creates with
//     run.workerPools.get and run.workerPools.update and nothing else
//     (scalerRole). Update is the narrowest permission that sets a count;
//     it does not let the migrator change the pool's image or
//     environment, which makes a revision that runs as the worker's
//     account and so needs iam.serviceAccounts.actAs on it, which the
//     migrator does not hold;
//   - `scaler.run`, the migrator's right to run the migration job with
//     overrides (roles/run.jobsExecutorWithOverrides on that job alone),
//     which the scheduler's call needs: one node, which every scaled
//     worker of the environment shares. The job is not a node (D45); a
//     deploy's migrations create it before the rollout, which a worker's
//     nodes are in;
//   - `<worker>.scale`, a Cloud Scheduler job, named as the pool is with
//     -scale, that runs the migration job every minute as the migrator,
//     with the scale command naming the pool. Its body is literal, which
//     Cloud Scheduler takes base64-encoded, so the pool's name must be
//     too: a range in a parameterized environment is refused
//     (checkScaled).
//
// Each run of the scheduler is an execution of the migration job, a few
// seconds of one CPU, a running cost of every scaled worker: one
// execution a minute, about 43,200 a month. Only a worker with a range
// has one, so a stack whose workers run a fixed count pays nothing.

// scaleSchedule is how often a scaled worker's scaler runs: every minute,
// the most often Cloud Scheduler runs a job.
const scaleSchedule = "* * * * *"

// scaleAnnotation is the worker pool's annotation that holds its scale
// document, migrate.ScaleAnnotation in the runner, which this module does
// not import (D27).
const scaleAnnotation = "superschematic.dev/scale"

// scaleVersion is the version of the scale document,
// migrate.ScaleVersion.
const scaleVersion = 1

// checkScaled refuses a range a worker pool's scaler cannot run: in a
// parameterized environment, whose pool's name holds a parameter that the
// scheduler's literal body cannot, and where each member would add a job
// execution a minute.
func checkScaled(ctx registry.PlatformContext) error {
	d, run := ctx.Deployable, ctx.Deployable.Worker
	if _, ok := d.ResourceName.(string); !ok || len(ctx.Environment.Parameters) > 0 {
		return registry.Unrealizable("worker %s may run from %d to %d instances in environment %s, which has a parameter; its scaler would be a job execution a minute per member, so a parameterized environment's worker runs a fixed count: set instances alone (D53, amended)", d.Name, run.Instances, run.MaxInstances, ctx.Environment.Name)
	}
	return nil
}

// scalerRoleID is the id of the stack's worker pool scaler role, which
// bootstrap creates in the project: the stack's account part, in snake
// case, with _worker_pool_scaler.
func scalerRoleID(stack string) string {
	return strings.ReplaceAll(accountStack(stack), "-", "_") + "_worker_pool_scaler"
}

// scalerRole is the stack's worker pool scaler role's name.
func scalerRole(v values, stack string) string {
	return "projects/" + v.project + "/roles/" + scalerRoleID(stack)
}

// scalerPermissions are the scaler role's permissions: read a worker pool
// and set its instance count.
var scalerPermissions = []string{"run.workerPools.get", "run.workerPools.update"}

// scalerNodes annotates pool with its scale document, ignores its count,
// and returns the scaler's grants and its scheduler job.
func scalerNodes(ctx registry.PlatformContext, v values, pool *ir.Resource) ([]*ir.Resource, error) {
	d, env, run := ctx.Deployable, ctx.Environment, ctx.Deployable.Worker
	instance, database, ok := scaleDatabase(d, run.Database)
	if !ok {
		return nil, fmt.Errorf("worker %s may run from %d to %d instances, and it reaches database %s through no Cloud SQL connection its scaler could read the queue's depth on", d.Name, run.Instances, run.MaxInstances, run.Database)
	}
	if len(run.Tables) == 0 {
		return nil, fmt.Errorf("worker %s may run from %d to %d instances, and its run names no queue table", d.Name, run.Instances, run.MaxInstances)
	}
	tables, _ := json.Marshal(run.Tables)
	worker, _ := json.Marshal(d.Name)
	user, _ := json.Marshal(migratorUser(env.Stack, v.project))
	pool.Properties["annotations"] = map[string]any{scaleAnnotation: join(
		fmt.Sprintf(`{"version":%d,"worker":%s,"instances":%d,"maxInstances":%d,"concurrency":%d,"cloudSql":{"instance":"`,
			scaleVersion, worker, run.Instances, run.MaxInstances, run.Concurrency),
		instance, `","user":`+string(user)+`},"database":"`, database, `","tables":`+string(tables)+`}`,
	)}
	pool.IgnoreChanges = []string{"scaling.manualInstanceCount"}

	name := d.ResourceName.(string)
	poolName := "projects/" + v.project + "/locations/" + v.region + "/workerPools/" + name
	migrator := accountMember(v, env.Stack, "migrator")
	scaler := d.Name + ".scaler"
	body, _ := json.Marshal(map[string]any{"overrides": map[string]any{"containerOverrides": []any{map[string]any{
		"name": migrateContainer,
		"args": []string{"scale", "--worker-pool", poolName},
	}}}})
	return []*ir.Resource{
		{
			ID:   scaler,
			Type: TypeWorkerPoolIAMMember,
			Properties: map[string]any{
				"project":  v.project,
				"location": v.region,
				"name":     ir.Output{Resource: pool.ID, Name: "name"},
				"role":     scalerRole(v, env.Stack),
				"member":   migrator,
			},
		},
		{
			ID:   "scaler.run",
			Type: TypeJobIAMMember,
			Properties: map[string]any{
				"project":  v.project,
				"location": v.region,
				"name":     migrationJobName(env.Stack),
				"role":     "roles/run.jobsExecutorWithOverrides",
				"member":   migrator,
			},
		},
		{
			ID:        d.Name + ".scale",
			Type:      TypeSchedulerJob,
			DependsOn: []string{scaler, "scaler.run"},
			Properties: map[string]any{
				"project":     v.project,
				"region":      v.region,
				"name":        name + "-scale",
				"description": fmt.Sprintf("Scales worker %s of %s %s from %d to %d instances with its queue's depth, every minute", d.Name, env.Stack, env.Name, run.Instances, run.MaxInstances),
				"schedule":    scaleSchedule,
				"timeZone":    "Etc/UTC",
				"httpTarget": map[string]any{
					"httpMethod": "POST",
					"uri":        "https://run.googleapis.com/v2/projects/" + v.project + "/locations/" + v.region + "/jobs/" + migrationJobName(env.Stack) + ":run",
					"headers":    map[string]any{"Content-Type": "application/json"},
					"body":       base64.StdEncoding.EncodeToString(body),
					"oauthToken": map[string]any{"serviceAccountEmail": accountEmail(v, env.Stack, "migrator")},
				},
			},
		},
	}, nil
}

// scaleDatabase returns the Cloud SQL instance's connection name and the
// database's name of a worker's sql edge to service, as its binding
// derives them (connectSQL).
func scaleDatabase(d ir.ResolvedDeployable, service string) (instance, database any, ok bool) {
	for _, b := range d.Bindings {
		if b.Source != ir.BindingDerived {
			continue
		}
		m, _ := b.Value.(map[string]any)
		c, _ := m["cloudSql"].(map[string]any)
		db, isOutput := c["database"].(ir.Output)
		if c == nil || !isOutput || !strings.HasSuffix(db.Resource, ".database."+service) {
			continue
		}
		return c["instance"], db, true
	}
	return nil, nil, false
}

// The drain worker (D145). A worker whose settings give it mode drain is a
// Cloud Run job with the worker's image, account, config and connections,
// and no worker pool. Each execution is one task, the worker's
// entrypoint, which the environment tells to drain
// (ir.WorkerModeVariable): it claims as a pool's instance does and exits 0
// once no message was ready or held for the worker's idle time. Three
// things start an execution:
//
//   - a wake: each deployable that may enqueue to the queue holds
//     roles/run.invoker on this job alone (wakerNodes) and the job's run
//     method in ir.QueueWakesVariable (wakesEnv), and its queue client
//     calls it after an enqueue, at most once per queue in five seconds
//     per process;
//   - the tick: a Cloud Scheduler job that runs the job every `tick`, five
//     minutes unless the worker's settings say, as the job's own account,
//     as a scheduled job's schedule does (scheduleNodes). It finds a
//     message a trigger enqueued, a retry or a delayed message that is due
//     later, and a message whose wake was lost;
//   - nothing else: Cloud Run retries no task of it, since the next wake
//     or tick runs it again.
//
// `instances` is how many of the worker may run at once, one unless set:
// each task takes one of that many advisory locks named for its queue as
// it starts (ir.WorkerSlotsVariable) and exits at once when none is free,
// so starts that overlap cost a start and nothing else, and the target
// asks Cloud Run nothing before a wake. A worker the environment turns off
// keeps its job, which pins its image, and loses its tick and its wakes,
// so nothing runs it.
//
// A task that outlives drainTaskSeconds is stopped as any instance is, with
// SIGTERM and the worker's grace, and the next wake or tick starts
// another. A worker of every language drains, a behavior worker among
// them, whose loops take one slot for them all and whose deployables'
// wakes name each of its queues.

// drainTaskSeconds is the longest one task of a drain worker runs: a day,
// which a queue that never empties reaches.
const drainTaskSeconds = 24 * 60 * 60

// defaultDrainTickSeconds is how often a drain worker's job is run unless
// its settings say (5m).
const defaultDrainTickSeconds = 5 * 60

// lowerDrainWorker lowers a worker in drain mode to what lowerWorkload
// makes of it, the Cloud Run job, named after the deployable as a pool
// would be, and the tick's nodes, unless the environment turns the worker
// off.
func lowerDrainWorker(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	env := ctx.Environment
	v := valuesOf(env)
	run := d.Worker
	if run.GraceSeconds >= workerShutdownSeconds {
		return registry.Lowered{}, fmt.Errorf("worker %s lets its handlers finish for %ds when it stops, and Cloud Run stops a job's task %ds after SIGTERM; give its @worker a grace under %ds", d.Name, run.GraceSeconds, workerShutdownSeconds, workerShutdownSeconds)
	}
	if name, ok := d.ResourceName.(string); ok && name == migrationJobName(env.Stack) {
		return registry.Lowered{}, fmt.Errorf("worker %s would be Cloud Run job %s, the stack's migration job (section 8.4); rename the worker's class or its API", d.Name, name)
	}
	tickSeconds := run.TickSeconds
	if tickSeconds <= 0 {
		tickSeconds = defaultDrainTickSeconds
	}
	tick, schedule, err := registry.WorkerTickCron(tickSeconds)
	if err != nil {
		return registry.Lowered{}, fmt.Errorf("worker %s: %w", d.Name, err)
	}
	out, w, err := lowerWorkload(ctx)
	if err != nil {
		return registry.Lowered{}, err
	}
	slots := max(run.Instances, 1)
	idle := run.IdleSeconds
	if idle <= 0 {
		idle = ir.DefaultWorkerIdleSeconds
	}
	container := w.container
	envs, _ := container["envs"].([]any)
	container["envs"] = append(envs,
		map[string]any{"name": ir.WorkerConcurrencyVariable, "value": strconv.Itoa(run.Concurrency)},
		map[string]any{"name": ir.WorkerModeVariable, "value": ir.WorkerModeDrain},
		map[string]any{"name": ir.WorkerIdleSecondsVariable, "value": strconv.Itoa(idle)},
		map[string]any{"name": ir.WorkerSlotsVariable, "value": strconv.Itoa(slots)},
	)
	task := w.template
	task["containers"] = w.containers()
	task["timeout"] = fmt.Sprintf("%ds", drainTaskSeconds)
	// Cloud Run's default is 3 retries, so none is written as 0.
	task["maxRetries"] = 0
	out.Resources = append(out.Resources, &ir.Resource{ID: d.Name + ".job", Type: TypeJob, Properties: w.labeled(map[string]any{
		"project":            v.project,
		"location":           v.region,
		"name":               d.ResourceName,
		"deletionProtection": false,
		"template": map[string]any{
			"taskCount": 1,
			"template":  task,
		},
	})})
	if run.Instances > 0 {
		out.Resources = append(out.Resources, tickNodes(env, v, d, tick, schedule)...)
		out.Resources = append(out.Resources, wakerNodes(v, d)...)
	}
	return out, nil
}

// wakerPlatforms are the platforms whose deployables run as an account of
// their own, `<deployable>.account` (lowerWorkload), which a drain
// worker's job can grant the right to run it.
var wakerPlatforms = []string{CloudRun, CloudRunJob, CloudRunWorker, CloudRunApp}

// wakerNodes are the grants that let a drain worker's wakers start it
// (D145): roles/run.invoker on the worker's job alone, for the account of
// each deployable that may enqueue to its queue (the worker's WokenBy).
// They are the worker's nodes, not the wakers': the job rolls out in the
// worker's wave, which may be after a waker's, and a grant on it cannot
// come sooner. A waker that rolled out first sends wakes the job refuses
// until then, which its queue client logs, and the tick finds the
// messages. A waker another target runs gets no grant.
func wakerNodes(v values, d ir.ResolvedDeployable) []*ir.Resource {
	var nodes []*ir.Resource
	for _, waker := range d.WokenBy {
		if !slices.Contains(wakerPlatforms, waker.Platform) {
			continue
		}
		nodes = append(nodes, &ir.Resource{
			ID:   d.Name + ".woken-by." + waker.Deployable,
			Type: TypeJobIAMMember,
			Properties: map[string]any{
				"project":  v.project,
				"location": v.region,
				"name":     ir.Output{Resource: d.Name + ".job", Name: "name"},
				"role":     "roles/run.invoker",
				"member":   ir.Output{Resource: waker.Deployable + ".account", Name: "member"},
			},
		})
	}
	return nodes
}

// tickNodes are the nodes of a drain worker's tick (D145), as a job's
// schedule's are (scheduleNodes): the worker's account's
// roles/run.invoker on its job, and the Cloud Scheduler job, named as the
// job is, that runs it on the schedule, in UTC, as that account.
func tickNodes(env registry.StackEnvironment, v values, d ir.ResolvedDeployable, tick, schedule string) []*ir.Resource {
	job := ir.Output{Resource: d.Name + ".job", Name: "name"}
	account := d.Name + ".account"
	invoker := d.Name + ".tick-invoker"
	return []*ir.Resource{
		{
			ID:   invoker,
			Type: TypeJobIAMMember,
			Properties: map[string]any{
				"project":  v.project,
				"location": v.region,
				"name":     job,
				"role":     "roles/run.invoker",
				"member":   ir.Output{Resource: account, Name: "member"},
			},
		},
		{
			ID:        d.Name + ".tick",
			Type:      TypeSchedulerJob,
			DependsOn: []string{invoker},
			Properties: map[string]any{
				"project":     v.project,
				"region":      v.region,
				"name":        d.ResourceName,
				"description": fmt.Sprintf("Runs worker %s of %s %s every %s, to drain its queue", d.Name, env.Stack, env.Name, tick),
				"schedule":    schedule,
				"timeZone":    "Etc/UTC",
				"httpTarget": map[string]any{
					"httpMethod": "POST",
					"uri":        join("https://run.googleapis.com/v2/projects/", v.project, "/locations/", v.region, "/jobs/", job, ":run"),
					"oauthToken": map[string]any{"serviceAccountEmail": ir.Output{Resource: account, Name: "email"}},
				},
			},
		},
	}
}

// The wake of a drain worker (D145), as the deployables that may enqueue
// to its queue take it (ir.ResolvedDeployable.Wakes): the Cloud Run Admin
// API's run method of the worker's job, with the access token the
// metadata server gives the deployable's own account. The runtimes' queue
// clients read it as an ir.QueueWake and name no provider.
const (
	metadataTokenURL    = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
	metadataFlavor      = "Metadata-Flavor"
	metadataFlavorValue = "Google"
)

// wakeKey is the QUEUE_WAKES map key for a queue of database: "<database>/<queue>"
// when database is set, or the bare queue class otherwise.
func wakeKey(database, queue string) string {
	if database == "" {
		return queue
	}
	return database + "/" + queue
}

// wakesEnv is the environment variable that gives a deployable the wakes
// of the drain workers its enqueues may leave a message for,
// ir.QueueWakesVariable: a JSON object that gives each queue, keyed by
// "<database>/<queue>", the list of its wakes. The job is named by the
// worker's resource name, not by its node's output, so the deployable's
// Cloud Run resource does not wait for the worker's job, which may itself
// wait for the deployable when the worker calls its API. The right to run
// the job is the worker's node (wakerNodes). It returns nil for a
// deployable with no wake on this platform: a worker another target runs
// is left to its own tick.
func wakesEnv(v values, d ir.ResolvedDeployable) map[string]any {
	byQueue := map[string][]any{}
	for _, wake := range d.Wakes {
		if wake.Platform != CloudRunWorker {
			continue
		}
		key := wakeKey(wake.Database, wake.Queue)
		byQueue[key] = append(byQueue[key], wake.ResourceName)
	}
	if len(byQueue) == 0 {
		return nil
	}
	token, _ := json.Marshal(ir.QueueWakeToken{URL: metadataTokenURL, Headers: map[string]string{metadataFlavor: metadataFlavorValue}})
	parts := []any{"{"}
	queues := make([]string, 0, len(byQueue))
	for queue := range byQueue {
		queues = append(queues, queue)
	}
	slices.Sort(queues)
	for i, queue := range queues {
		if i > 0 {
			parts = append(parts, ",")
		}
		name, _ := json.Marshal(queue)
		parts = append(parts, string(name), ":[")
		for j, job := range byQueue[queue] {
			if j > 0 {
				parts = append(parts, ",")
			}
			parts = append(parts, `{"url":"https://run.googleapis.com/v2/projects/`, v.project, "/locations/", v.region, "/jobs/", job, `:run","token":`, string(token), "}")
		}
		parts = append(parts, "]")
	}
	parts = append(parts, "}")
	return map[string]any{"name": ir.QueueWakesVariable, "value": join(parts...)}
}

// lowerDeriver lowers a deriver (D74) to what lowerWorkload makes of it and
// a worker pool of its own, named after the deployable, with manual
// scaling to the deriver's instances: one, or none when the environment
// turns it off, which leaves its fields stale. Its concurrency, how many
// answers it runs at a time, reaches the entrypoint as
// ir.WorkerConcurrencyVariable, as a worker's does, and its models and its
// cost cap as ir.DeriverModelsVariable and ir.DeriverDailyCostCapVariable
// (#651). A worker pool's CPU is always allocated, which a loop that waits
// for commits needs.
func lowerDeriver(ctx registry.PlatformContext) (registry.Lowered, error) {
	d := ctx.Deployable
	v := valuesOf(ctx.Environment)
	run := d.Deriver
	if run == nil {
		return registry.Lowered{}, fmt.Errorf("deriver %s has no run", d.Name)
	}
	out, w, err := lowerWorkload(ctx)
	if err != nil {
		return registry.Lowered{}, err
	}
	container := w.container
	envs, _ := container["envs"].([]any)
	envs = append(envs, map[string]any{"name": ir.WorkerConcurrencyVariable, "value": strconv.Itoa(run.Concurrency)})
	// Its models and its cost cap, which the deriver loop reads (#651).
	variables := run.Variables()
	for _, name := range slices.Sorted(maps.Keys(variables)) {
		envs = append(envs, map[string]any{"name": name, "value": variables[name]})
	}
	container["envs"] = envs
	template := w.template
	template["containers"] = w.containers()
	out.Resources = append(out.Resources, &ir.Resource{ID: d.Name + ".worker-pool", Type: TypeWorkerPool, Properties: w.labeled(map[string]any{
		"project":            v.project,
		"location":           v.region,
		"name":               d.ResourceName,
		"deletionProtection": false,
		"scaling": map[string]any{
			"scalingMode":         "MANUAL",
			"manualInstanceCount": run.Instances,
		},
		"template": template,
	})})
	return out, nil
}
