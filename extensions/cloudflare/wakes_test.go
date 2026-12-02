package cloudflare_test

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/cloudflare"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
)

// behaviorLedger is the ledger whose finances-db keeps LineItem's deadline,
// change and event queues (D103, D104), which finances-api's behavior
// worker LineItemTimers runs.
func behaviorLedger() []stack.Service {
	services := ledgerServices()
	for i := range services {
		switch services[i].Name {
		case "finances-db":
			services[i].Queues = append(services[i].Queues, "LineItemChange", "LineItemDeadline", "LineItemEvent")
			services[i].BehaviorQueues = map[string]ir.BehaviorQueue{
				"LineItemDeadline": {Row: "LineItem", Kind: ir.BehaviorQueueDeadlines},
				"LineItemChange":   {Row: "LineItem", Kind: ir.BehaviorQueueChanges},
				"LineItemEvent":    {Row: "LineItem", Kind: ir.BehaviorQueueEvents},
			}
		case "finances-api":
			services[i].Workers = append(services[i].Workers, ir.Worker{
				Name: "LineItemTimers", Queue: "LineItemDeadline", Queues: []string{"LineItemDeadline", "LineItemChange", "LineItemEvent"},
				BehaviorWorker: &ir.BehaviorWorkerConfig{Type: "LineItem"}, Origin: ir.OriginBehavior,
			})
		}
	}
	return services
}

// TestBehaviorWorkerOnWorkers (D151): a behavior worker resolves on
// cloudflare.drainer, a Worker under a Cron Trigger every minute whose
// window and grace fit in a firing's default CPU time, 30 s, so its window
// is 22 s; and, as every drainer, a Workflow of the class its drain.ts
// exports, QueueWake, which waits for its deployment. The server and the
// job, which may write to its queues, each bind the Workflow of every
// drainer and hold QUEUE_WAKES, which gives each queue, the behavior
// worker's three among them, the binding of the worker that drains it;
// their versions wait for the Workflows. A drainer binds no wake of its
// own.
func TestBehaviorWorkerOnWorkers(t *testing.T) {
	env, errs := resolveOver(t, assemble(t), ledgerStack(), behaviorLedger(), "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	const timers = "finances-api-line-item-timers"
	bindings := func(deployable string) map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, b := range node(t, env, deployable+".version").Properties["bindings"].([]any) {
			b := b.(map[string]any)
			out[b["name"].(string)] = b
		}
		return out
	}
	if got := bindings(timers)[ir.WorkerDrainSecondsVariable]["text"]; got != "22" {
		t.Errorf("the behavior worker's window is %v, want 22: the CPU time's 30 s less the 8 s grace", got)
	}
	if got := node(t, env, timers+".schedule").Properties["schedules"]; !strings.Contains(mustJSON(t, got), cloudflare.DrainSchedule) {
		t.Errorf("the behavior worker's Cron Trigger fires %v, want every minute", got)
	}
	workflow := node(t, env, timers+".workflow")
	if workflow.Type != cloudflare.TypeWorkflow || workflow.Properties["className"] != ir.QueueWakeClass || !slices.Contains(workflow.DependsOn, timers+".deployment") {
		t.Errorf("the behavior worker's Workflow is %+v, want one of QueueWake after its deployment", workflow)
	}
	for _, waker := range []string{"finances-api", "finances-api-sync-all-plaid-items"} {
		b := bindings(waker)
		var wakes map[string][]ir.QueueWake
		if err := json.Unmarshal([]byte(b[ir.QueueWakesVariable]["text"].(string)), &wakes); err != nil {
			t.Fatalf("%s's QUEUE_WAKES: %v", waker, err)
		}
		for queue, binding := range map[string]string{
			"finances-db/LineItemDeadline":   "WAKE_FINANCES_API_LINE_ITEM_TIMERS",
			"finances-db/LineItemChange":     "WAKE_FINANCES_API_LINE_ITEM_TIMERS",
			"finances-db/LineItemEvent":      "WAKE_FINANCES_API_LINE_ITEM_TIMERS",
			"finances-db/PlaidSyncRequested": "WAKE_FINANCES_API_SYNC_PLAID_ITEM",
			"finances-db/EmbedLineItem":      "WAKE_FINANCES_API_EMBED_LINE_ITEMS",
		} {
			if got := wakes[queue]; len(got) != 1 || got[0].Binding != binding || got[0].URL != "" {
				t.Errorf("%s wakes %s through %+v, want the binding %s", waker, queue, got, binding)
			}
		}
		wf := b["WAKE_FINANCES_API_LINE_ITEM_TIMERS"]
		if wf["type"] != "workflow" || wf["workflowName"] != "ledger-stack-staging-"+timers {
			t.Errorf("%s binds the behavior worker's Workflow as %v", waker, wf)
		}
		if deps := node(t, env, waker+".version").DependsOn; !slices.Contains(deps, timers+".workflow") {
			t.Errorf("%s's version waits for %v, want the behavior worker's Workflow among them", waker, deps)
		}
	}
	if b := bindings(timers)["WAKE_FINANCES_API_LINE_ITEM_TIMERS"]; b != nil {
		t.Errorf("the behavior worker binds a wake of its own: %v", b)
	}
}

// TestADrainerWakesAnotherThroughItsRelay (#600): drainers over one
// database wake each other without a cycle in the graph. Each drainer
// another drainer may write to has a wake relay, a Worker named as its own
// with -wake after it, workers.dev off, running the script the extension
// embeds, whose version binds the drainer's Workflow as WORKFLOW and waits
// for it. A drainer's QUEUE_WAKES gives each other drainer's queues the
// binding WAKE_<WORKER>, a service binding to that worker's relay, and its
// Worker node waits for each relay's Worker node; its version waits for no
// other drainer's Workflow. The server and the job keep their workflow
// bindings, and nothing but a drainer has a relay. The graph resolves,
// which refuses a cycle.
func TestADrainerWakesAnotherThroughItsRelay(t *testing.T) {
	env, errs := resolveOver(t, assemble(t), ledgerStack(), behaviorLedger(), "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	drainers := map[string]string{
		"finances-api-line-item-timers": "WAKE_FINANCES_API_LINE_ITEM_TIMERS",
		"finances-api-sync-plaid-item":  "WAKE_FINANCES_API_SYNC_PLAID_ITEM",
		"finances-api-embed-line-items": "WAKE_FINANCES_API_EMBED_LINE_ITEMS",
	}
	queues := map[string][]string{
		"finances-api-line-item-timers": {"finances-db/LineItemDeadline", "finances-db/LineItemChange", "finances-db/LineItemEvent"},
		"finances-api-sync-plaid-item":  {"finances-db/PlaidSyncRequested"},
		"finances-api-embed-line-items": {"finances-db/EmbedLineItem"},
	}
	for drainer := range drainers {
		relay := drainer + ".wake-relay"
		worker := node(t, env, relay+".worker")
		if worker.Type != cloudflare.TypeWorker || worker.Properties["name"] != "ledger-stack-staging-"+drainer+"-wake" || worker.Phase != ir.PhaseInfrastructure || len(worker.DependsOn) != 0 {
			t.Errorf("%s's relay Worker is %+v, want ledger-stack-staging-%s-wake in infrastructure, waiting for nothing", drainer, worker, drainer)
		}
		if sub := worker.Properties["subdomain"].(map[string]any); sub["enabled"] != false || sub["previewsEnabled"] != false {
			t.Errorf("%s's relay turns workers.dev on: %v", drainer, sub)
		}
		bootstrap := node(t, env, relay+".bootstrap")
		if bootstrap.Type != cloudflare.TypeWorkerVersion || bootstrap.Phase != ir.PhaseInfrastructure || !slices.Equal(bootstrap.DependsOn, []string{relay + ".worker"}) {
			t.Errorf("%s's relay bootstrap is %+v, want WorkerVersion in infrastructure waiting on its Worker alone", drainer, bootstrap)
		}
		if bootstrap.Properties["deploy"] != true {
			t.Errorf("%s's relay bootstrap deploy = %v, want true", drainer, bootstrap.Properties["deploy"])
		}
		if bootstrap.Properties["mainModule"] != cloudflare.WakeRelayBootstrapModule {
			t.Errorf("%s's relay bootstrap runs %v, want %s", drainer, bootstrap.Properties["mainModule"], cloudflare.WakeRelayBootstrapModule)
		}
		if _, hasBindings := bootstrap.Properties["bindings"]; hasBindings {
			t.Errorf("%s's relay bootstrap unexpectedly binds %v", drainer, bootstrap.Properties["bindings"])
		}
		bootModules := bootstrap.Properties["modules"].([]any)
		if content, _ := bootModules[0].(map[string]any)["contentBase64"].(string); len(bootModules) != 1 || content != base64.StdEncoding.EncodeToString([]byte(cloudflare.WakeRelayBootstrapScript())) {
			t.Errorf("%s's relay bootstrap holds modules %v, want the embedded bootstrap script alone", drainer, bootModules)
		}
		version := node(t, env, relay+".version")
		if !slices.Equal(version.DependsOn, []string{relay + ".bootstrap", relay + ".worker", drainer + ".workflow"}) {
			t.Errorf("%s's relay version waits for %v, want its bootstrap, its Worker and its drainer's Workflow", drainer, version.DependsOn)
		}
		if version.Properties["mainModule"] != cloudflare.WakeRelayModule {
			t.Errorf("%s's relay runs %v, want %s", drainer, version.Properties["mainModule"], cloudflare.WakeRelayModule)
		}
		modules := version.Properties["modules"].([]any)
		if content, _ := modules[0].(map[string]any)["contentBase64"].(string); len(modules) != 1 || content != base64.StdEncoding.EncodeToString([]byte(cloudflare.WakeRelayScript())) {
			t.Errorf("%s's relay holds modules %v, want the embedded script alone", drainer, modules)
		}
		if b := versionBindings(t, version)[cloudflare.WakeRelayWorkflowBinding]; b["type"] != "workflow" || b["workflowName"] != "ledger-stack-staging-"+drainer {
			t.Errorf("%s's relay binds WORKFLOW as %v, want its Workflow", drainer, b)
		}
		node(t, env, relay+".deployment")

		bindings := versionBindings(t, node(t, env, drainer+".version"))
		var wakes map[string][]ir.QueueWake
		if err := json.Unmarshal([]byte(bindings[ir.QueueWakesVariable]["text"].(string)), &wakes); err != nil {
			t.Fatalf("%s's QUEUE_WAKES: %v", drainer, err)
		}
		var relays, bootstraps []string
		for other, name := range drainers {
			for _, queue := range queues[other] {
				got, woken := wakes[queue]
				if other == drainer {
					if woken {
						t.Errorf("%s wakes its own queue %s through %v", drainer, queue, got)
					}
					continue
				}
				if len(got) != 1 || got[0].Binding != name {
					t.Errorf("%s wakes %s through %+v, want the binding %s", drainer, queue, got, name)
				}
			}
			if other == drainer {
				continue
			}
			b := bindings[name]
			if out, _ := b["service"].(ir.Output); b["type"] != "service" || out != (ir.Output{Resource: other + ".wake-relay.worker", Name: "name"}) {
				t.Errorf("%s binds %s as %v, want a service binding to %s's relay", drainer, name, b, other)
			}
			relays = append(relays, other+".wake-relay.worker")
			bootstraps = append(bootstraps, other+".wake-relay.bootstrap")
		}
		if deps := node(t, env, drainer+".worker").DependsOn; !containsAll(deps, relays) {
			t.Errorf("%s's Worker waits for %v, want the relays %v among them", drainer, deps, relays)
		}
		if deps := node(t, env, drainer+".version").DependsOn; !containsAll(deps, bootstraps) {
			t.Errorf("%s's version waits for %v, want the relay bootstraps %v among them", drainer, deps, bootstraps)
		}
		for _, dep := range node(t, env, drainer+".version").DependsOn {
			if strings.HasSuffix(dep, ".workflow") {
				t.Errorf("%s's version waits for the Workflow %s", drainer, dep)
			}
		}
	}
	for _, waker := range []string{"finances-api", "finances-api-sync-all-plaid-items"} {
		if b := versionBindings(t, node(t, env, waker+".version"))["WAKE_FINANCES_API_SYNC_PLAID_ITEM"]; b["type"] != "workflow" {
			t.Errorf("%s wakes the sync worker through %v, want its Workflow", waker, b)
		}
		if env.Resources.Resource(waker+".wake-relay.worker") != nil {
			t.Errorf("%s, no drainer, has a wake relay", waker)
		}
	}
}

// containsAll reports whether every one of want is in have.
func containsAll(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

// TestAWorkerWindowFitsItsCPUTime (#600): a @worker's window and grace fit
// in the CPU time a firing may take, as a behavior worker's do (D151): its
// window is 22 s by default, 30 s of CPU time less the 8 s grace, cpuMs
// raises it to its 50 s default (D92), and a drainSeconds past what the CPU
// time leaves does not resolve, naming both.
func TestAWorkerWindowFitsItsCPUTime(t *testing.T) {
	reg := assemble(t)
	with := func(settings map[string]any) (*ir.ResolvedEnvironment, *stack.Errors) {
		s := ledgerStack()
		s.Environments[0].Settings = append(s.Environments[0].Settings, &ir.DeployableSettings{Of: worker("SyncPlaidItem"), Values: settings})
		return resolveOver(t, reg, s, ledgerServices(), "Staging")
	}
	window := func(env *ir.ResolvedEnvironment) any {
		return versionBindings(t, node(t, env, "finances-api-sync-plaid-item.version"))[ir.WorkerDrainSecondsVariable]["text"]
	}
	env, errs := with(map[string]any{})
	if errs != nil {
		t.Fatal(errs)
	}
	if got := window(env); got != "22" {
		t.Errorf("by default the @worker's window is %v, want 22", got)
	}
	if env, errs = with(map[string]any{"cpuMs": 120000}); errs != nil {
		t.Fatal(errs)
	}
	if got := window(env); got != "50" {
		t.Errorf("with 120 s of CPU time the @worker's window is %v, want its default, 50", got)
	}
	_, errs = with(map[string]any{"drainSeconds": 25})
	if errs == nil || !strings.Contains(errs.Error(), "worker finances-api-sync-plaid-item claims for 25s and lets its handlers finish for 8s at each firing, and a firing on Workers may take 30000ms of CPU time") || !strings.Contains(errs.Error(), "shorten drainSeconds to 22 or raise cpuMs") {
		t.Errorf("a @worker's window past the CPU time resolved with %v", errs)
	}
	_, errs = with(map[string]any{"cpuMs": 8000})
	if errs == nil || !strings.Contains(errs.Error(), "worker finances-api-sync-plaid-item lets its handlers finish for 8s, and a firing on Workers may take 8000ms of CPU time (cpuMs), which leaves it no time to claim; raise cpuMs or shorten its @worker's grace") {
		t.Errorf("a @worker's CPU time within its grace resolved with %v", errs)
	}
}

// TestBehaviorWorkerWindowFitsItsCPUTime (D151): a behavior worker's
// window and grace fit in the CPU time a firing may take: cpuMs raises the
// window up to its 50 s default, and a drainSeconds past what the CPU time
// leaves does not resolve, naming both.
func TestBehaviorWorkerWindowFitsItsCPUTime(t *testing.T) {
	reg := assemble(t)
	with := func(settings map[string]any) (*ir.ResolvedEnvironment, *stack.Errors) {
		s := ledgerStack()
		s.Environments[0].Settings = append(s.Environments[0].Settings, &ir.DeployableSettings{Of: worker("LineItemTimers"), Values: settings})
		return resolveOver(t, reg, s, behaviorLedger(), "Staging")
	}
	env, errs := with(map[string]any{"cpuMs": 120000})
	if errs != nil {
		t.Fatal(errs)
	}
	for _, b := range node(t, env, "finances-api-line-item-timers.version").Properties["bindings"].([]any) {
		if b := b.(map[string]any); b["name"] == ir.WorkerDrainSecondsVariable && b["text"] != "50" {
			t.Errorf("with 120 s of CPU time the window is %v, want its default, 50", b["text"])
		}
	}
	_, errs = with(map[string]any{"drainSeconds": 25})
	if errs == nil || !strings.Contains(errs.Error(), "behavior worker finances-api-line-item-timers claims for 25s and lets its handlers finish for 8s at each firing") || !strings.Contains(errs.Error(), "shorten drainSeconds to 22 or raise cpuMs") {
		t.Errorf("a window past the CPU time resolved with %v", errs)
	}
}

// TestWakesKeyedByDatabaseAndQueue (#596): when two databases declare a queue
// of the same name and one Worker serves APIs over both, QUEUE_WAKES separates
// their bindings under "<database>/<queue>" instead of colliding on the bare
// name.
func TestWakesKeyedByDatabaseAndQueue(t *testing.T) {
	otherDB := ir.ServiceRef{Name: "billing-db", Kind: ir.SchemaKindDB}
	billingAPI := ir.ServiceRef{Name: "billing-api", Kind: ir.SchemaKindAPI}
	s := ledgerStack()
	s.Deploy = append(s.Deploy, otherDB, billingAPI)
	s.Deployables = []*ir.DeployableDecl{{
		Name:   "combined",
		Kind:   ir.DeployableServer,
		Serves: []ir.ServiceRef{financesAPI, billingAPI},
	}}
	s.Expose = []ir.DeployableRef{{Deployable: "combined"}}
	s.Environments[0].Settings = append(s.Environments[0].Settings,
		&ir.DeployableSettings{Of: ir.DeployableRef{Service: &otherDB}, Values: map[string]any{"hyperdrive": productionHyperdrive}},
	)
	services := append(ledgerServices(),
		stack.Service{
			Name:      "billing-db",
			Kind:      ir.SchemaKindDB,
			Queues:    []string{"EmbedLineItem"},
			QueueKeys: map[string][]string{"EmbedLineItem": {"line_item_id"}},
		},
		stack.Service{
			Name:         "billing-api",
			Kind:         ir.SchemaKindAPI,
			Language:     registry.APILanguageTypeScript,
			Dependencies: []ir.ServiceRef{otherDB},
			Operations:   []stack.Operation{{Name: "Billing.get"}},
			Workers:      []ir.Worker{{Name: "EmbedBillingItems", Queue: "EmbedLineItem", Concurrency: 2}},
		},
	)
	env, errs := resolveOver(t, assemble(t), s, services, "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	b := versionBindings(t, node(t, env, "combined.version"))
	var wakes map[string][]ir.QueueWake
	if err := json.Unmarshal([]byte(b[ir.QueueWakesVariable]["text"].(string)), &wakes); err != nil {
		t.Fatalf("combined QUEUE_WAKES: %v", err)
	}
	if got := wakes["finances-db/EmbedLineItem"]; len(got) != 1 || got[0].Binding != "WAKE_FINANCES_API_EMBED_LINE_ITEMS" {
		t.Errorf("finances-db/EmbedLineItem wakes = %+v, want [WAKE_FINANCES_API_EMBED_LINE_ITEMS]", got)
	}
	if got := wakes["billing-db/EmbedLineItem"]; len(got) != 1 || got[0].Binding != "WAKE_BILLING_API_EMBED_BILLING_ITEMS" {
		t.Errorf("billing-db/EmbedLineItem wakes = %+v, want [WAKE_BILLING_API_EMBED_BILLING_ITEMS]", got)
	}
	if _, bare := wakes["EmbedLineItem"]; bare {
		t.Errorf("QUEUE_WAKES unexpectedly contains bare EmbedLineItem key: %+v", wakes)
	}
}

// assertWakeRelayBootstrapInvariants verifies the #862 graph invariants for an
// environment:
//   - the full resource graph is strictly acyclic;
//   - every WAKE_<WORKER> service binding targets a wake relay whose
//     infrastructure-phase .bootstrap WorkerVersion deploys (deploy=true) with
//     no bindings strictly earlier in both DeployOrder and DependsOn than the
//     waking drainer's WorkerVersion;
//   - every wake relay has exactly one WorkersDeployment (in rollout), which
//     routes 100% traffic to wake-relay.js bound to WORKFLOW strictly after
//     the bootstrap version.
func assertWakeRelayBootstrapInvariants(t *testing.T, env *ir.ResolvedEnvironment) {
	t.Helper()
	byID := map[string]*ir.Resource{}
	indeg := map[string]int{}
	dependents := map[string][]string{}
	for _, res := range env.Resources.Resources {
		byID[res.ID] = res
		indeg[res.ID] = 0
	}
	for _, res := range env.Resources.Resources {
		for _, dep := range res.DependsOn {
			if byID[dep] == nil {
				t.Fatalf("resource %s depends on missing resource %s", res.ID, dep)
			}
			dependents[dep] = append(dependents[dep], res.ID)
			indeg[res.ID]++
		}
	}
	var queue []string
	for _, res := range env.Resources.Resources {
		if indeg[res.ID] == 0 {
			queue = append(queue, res.ID)
		}
	}
	topoPos := map[string]int{}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		topoPos[id] = len(topoPos)
		for _, next := range dependents[id] {
			indeg[next]--
			if indeg[next] == 0 {
				queue = append(queue, next)
			}
		}
	}
	if len(topoPos) != len(env.Resources.Resources) {
		t.Fatalf("resource graph has a cycle: sorted %d of %d nodes", len(topoPos), len(env.Resources.Resources))
	}
	stepIndex := map[string]int{}
	stepKind := map[string]ir.DeployStepKind{}
	for i, step := range env.DeployOrder {
		for _, id := range step.Resources {
			stepIndex[id] = i
			stepKind[id] = step.Step
		}
	}
	deploymentsByScript := map[string][]string{}
	for _, res := range env.Resources.Resources {
		if res.Type == cloudflare.TypeWorkersDeployment {
			if out, ok := res.Properties["scriptName"].(ir.Output); ok {
				deploymentsByScript[out.Resource] = append(deploymentsByScript[out.Resource], res.ID)
			}
		}
	}
	checkedWakes := 0
	checkedRelays := map[string]bool{}
	for _, res := range env.Resources.Resources {
		if res.Type != cloudflare.TypeWorkerVersion {
			continue
		}
		rawBindings, _ := res.Properties["bindings"].([]any)
		for _, raw := range rawBindings {
			b, _ := raw.(map[string]any)
			name, _ := b["name"].(string)
			if b["type"] != "service" || !strings.HasPrefix(name, "WAKE_") {
				continue
			}
			checkedWakes++
			out, ok := b["service"].(ir.Output)
			if !ok || !strings.HasSuffix(out.Resource, ".wake-relay.worker") || out.Name != "name" {
				t.Fatalf("%s binding %s targets %v, want <worker>.wake-relay.worker name output", res.ID, name, b["service"])
			}
			relay := strings.TrimSuffix(out.Resource, ".worker")
			bootID := relay + ".bootstrap"
			boot := byID[bootID]
			if boot == nil {
				t.Fatalf("%s binds %s to %s, which has no bootstrap node %s", res.ID, name, out.Resource, bootID)
			}
			if boot.Type != cloudflare.TypeWorkerVersion || boot.Phase != ir.PhaseInfrastructure {
				t.Errorf("%s = (%s, phase %s), want WorkerVersion in infrastructure", bootID, boot.Type, boot.Phase)
			}
			if boot.Properties["deploy"] != true {
				t.Errorf("%s deploy = %v, want true so target script has a live deployment before rollout", bootID, boot.Properties["deploy"])
			}
			if wid, _ := boot.Properties["workerId"].(ir.Output); wid != (ir.Output{Resource: out.Resource, Name: "id"}) {
				t.Errorf("%s workerId = %v, want %s id", bootID, boot.Properties["workerId"], out.Resource)
			}
			if _, hasBindings := boot.Properties["bindings"]; hasBindings {
				t.Errorf("%s must hold no bindings, got %v", bootID, boot.Properties["bindings"])
			}
			if stepKind[bootID] != ir.StepInfrastructure {
				t.Errorf("%s lands in step %q, want %q", bootID, stepKind[bootID], ir.StepInfrastructure)
			}
			if stepIndex[bootID] >= stepIndex[res.ID] {
				t.Errorf("%s (step %d) is not strictly earlier than waking version %s (step %d)", bootID, stepIndex[bootID], res.ID, stepIndex[res.ID])
			}
			if !slices.Contains(res.DependsOn, bootID) {
				t.Errorf("waking version %s does not depend on %s (dependsOn=%v)", res.ID, bootID, res.DependsOn)
			}
			if topoPos[bootID] >= topoPos[res.ID] {
				t.Errorf("%s (topo %d) is not strictly before %s (topo %d)", bootID, topoPos[bootID], res.ID, topoPos[res.ID])
			}
			if checkedRelays[relay] {
				continue
			}
			checkedRelays[relay] = true
			if got := deploymentsByScript[out.Resource]; !slices.Equal(got, []string{relay + ".deployment"}) {
				t.Errorf("relay %s has WorkersDeployment resources %v, want single %s.deployment", relay, got, relay)
			}
			ver := byID[relay+".version"]
			dep := byID[relay+".deployment"]
			if ver == nil || dep == nil {
				t.Fatalf("relay %s missing rollout version or deployment", relay)
			}
			if ver.Phase != ir.PhaseRollout || dep.Phase != ir.PhaseRollout {
				t.Errorf("relay %s rollout nodes have phases (%s, %s), want rollout", relay, ver.Phase, dep.Phase)
			}
			if !slices.Contains(ver.DependsOn, bootID) {
				t.Errorf("%s must depend on %s so real relay replaces bootstrap even in single-pass apply", ver.ID, bootID)
			}
			if stepIndex[bootID] >= stepIndex[dep.ID] || topoPos[bootID] >= topoPos[dep.ID] {
				t.Errorf("%s must precede %s in both step and dependency order", bootID, dep.ID)
			}
			versions, _ := dep.Properties["versions"].([]any)
			if len(versions) != 1 {
				t.Fatalf("%s versions = %v, want single 100%% entry", dep.ID, versions)
			}
			entry := versions[0].(map[string]any)
			if entry["percentage"] != float64(100) && entry["percentage"] != 100 {
				t.Errorf("%s percentage = %v, want 100", dep.ID, entry["percentage"])
			}
			if vid, _ := entry["versionId"].(ir.Output); vid != (ir.Output{Resource: ver.ID, Name: "id"}) {
				t.Errorf("%s routes to %v, want %s id", dep.ID, entry["versionId"], ver.ID)
			}
		}
	}
	if checkedWakes == 0 {
		t.Fatal("expected at least one relayed WAKE_ service binding to verify")
	}
}

// TestWakeRelayBootstrapOrdering (#862): mutually waking drainers (both a
// 2-drainer pair and a 3-drainer set) resolve to an acyclic graph where every
// WAKE_<WORKER> service binding targets a wake relay that has an active
// bootstrap deployment in infrastructure strictly before any waking drainer's
// WorkerVersion uploads in rollout.
func TestWakeRelayBootstrapOrdering(t *testing.T) {
	reg := assemble(t)
	for name, services := range map[string][]stack.Service{
		"two mutually waking drainers":   ledgerServices(),
		"three mutually waking drainers": behaviorLedger(),
	} {
		t.Run(name, func(t *testing.T) {
			env, errs := resolveOver(t, reg, ledgerStack(), services, "Staging")
			if errs != nil {
				t.Fatal(errs)
			}
			assertWakeRelayBootstrapInvariants(t, env)
		})
	}
}

// TestWakeRelayAddingAndRemovingDrainer (#862): adding a new drainer to an
// existing stack with mutually waking drainers deploys the new relay's
// bootstrap in infrastructure before existing drainers' updated versions bind
// WAKE_<NEW>, while leaving existing relays' bootstrap/version/deployment nodes
// untouched; removing a drainer tears down its relay with no dangling
// references.
func TestWakeRelayAddingAndRemovingDrainer(t *testing.T) {
	reg := assemble(t)
	before, errs := resolveOver(t, reg, ledgerStack(), ledgerServices(), "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	assertWakeRelayBootstrapInvariants(t, before)

	// Add a third drainer (LineItemTimers) sharing finances-db.
	afterAdd, errs := resolveOver(t, reg, ledgerStack(), behaviorLedger(), "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	assertWakeRelayBootstrapInvariants(t, afterAdd)

	const added = "finances-api-line-item-timers"
	for _, existing := range []string{"finances-api-embed-line-items", "finances-api-sync-plaid-item"} {
		for _, suffix := range []string{".wake-relay.bootstrap", ".wake-relay.version", ".wake-relay.deployment"} {
			id := existing + suffix
			if got, want := mustJSON(t, node(t, afterAdd, id)), mustJSON(t, node(t, before, id)); got != want {
				t.Errorf("adding %s mutated existing relay node %s:\ngot:  %s\nwant: %s", added, id, got, want)
			}
		}
		if deps := node(t, afterAdd, existing+".version").DependsOn; !slices.Contains(deps, added+".wake-relay.bootstrap") {
			t.Errorf("existing drainer %s.version depends on %v, want %s.wake-relay.bootstrap", existing, deps, added)
		}
		if deps := node(t, afterAdd, existing+".worker").DependsOn; !slices.Contains(deps, added+".wake-relay.worker") {
			t.Errorf("existing drainer %s.worker depends on %v, want %s.wake-relay.worker", existing, deps, added)
		}
	}

	// Remove SyncPlaidItem, leaving EmbedLineItems and LineItemTimers.
	twoLeft := behaviorLedger()
	for i := range twoLeft {
		if twoLeft[i].Name == "finances-api" {
			twoLeft[i].Workers = slices.DeleteFunc(slices.Clone(twoLeft[i].Workers), func(w ir.Worker) bool {
				return w.Name == "SyncPlaidItem"
			})
		}
	}
	afterRemoveOne, errs := resolveOver(t, reg, ledgerStack(), twoLeft, "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	assertWakeRelayBootstrapInvariants(t, afterRemoveOne)
	for _, res := range afterRemoveOne.Resources.Resources {
		if strings.Contains(res.ID, "sync-plaid-item") {
			t.Errorf("removed drainer left resource %s", res.ID)
		}
		for _, dep := range res.DependsOn {
			if strings.Contains(dep, "sync-plaid-item") {
				t.Errorf("resource %s still depends on removed drainer resource %s", res.ID, dep)
			}
		}
	}

	// Remove LineItemTimers too, leaving a single drainer (EmbedLineItems) that
	// needs no wake relay at all.
	oneLeft := ledgerServices()
	for i := range oneLeft {
		if oneLeft[i].Name == "finances-api" {
			oneLeft[i].Workers = slices.DeleteFunc(slices.Clone(oneLeft[i].Workers), func(w ir.Worker) bool {
				return w.Name == "SyncPlaidItem"
			})
		}
	}
	afterRemoveAllPeers, errs := resolveOver(t, reg, ledgerStack(), oneLeft, "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	for _, res := range afterRemoveAllPeers.Resources.Resources {
		if strings.Contains(res.ID, ".wake-relay.") {
			t.Errorf("single drainer unexpectedly kept wake relay resource %s", res.ID)
		}
	}
}

// TestWakeRelayBootstrapSteadyStateNoFlap (#862): successive bundle rollouts
// and drainer setting changes leave every wake relay's .bootstrap, .version,
// and .deployment nodes completely unchanged, so steady-state deploys never
// re-deploy the bootstrap placeholder or flap live wake-relay traffic.
func TestWakeRelayBootstrapSteadyStateNoFlap(t *testing.T) {
	reg := assemble(t)
	env, errs := resolveOver(t, reg, ledgerStack(), behaviorLedger(), "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	bundleFor := func(hexByte string) map[string]stack.Bundle {
		digest := "sha256:" + strings.Repeat(hexByte, 64)
		sum := strings.Repeat(hexByte, 64)
		files := map[string]string{
			cloudflare.MainModule:      sum,
			cloudflare.SourceMap:       sum,
			cloudflare.WasmModule:      sum,
			cloudflare.RulesWasmModule: sum,
		}
		out := map[string]stack.Bundle{}
		for _, d := range env.Deployables {
			if d.HasBundle() {
				out[d.Name] = stack.Bundle{Digest: digest, Files: files}
			}
		}
		return out
	}
	roll1, err := stack.PinBundles(env, bundleFor("a"))
	if err != nil {
		t.Fatalf("PinBundles roll1: %v", err)
	}
	roll2, err := stack.PinBundles(env, bundleFor("b"))
	if err != nil {
		t.Fatalf("PinBundles roll2: %v", err)
	}

	sChanged := ledgerStack()
	sChanged.Environments[0].Settings = append(sChanged.Environments[0].Settings,
		&ir.DeployableSettings{
			Of:     worker("LineItemTimers"),
			Values: map[string]any{"drainSeconds": float64(15), "cpuMs": float64(60000), "logs": false},
		},
	)
	envChanged, errs := resolveOver(t, reg, sChanged, behaviorLedger(), "Staging")
	if errs != nil {
		t.Fatal(errs)
	}

	for _, drainer := range []string{"finances-api-line-item-timers", "finances-api-sync-plaid-item", "finances-api-embed-line-items"} {
		for _, suffix := range []string{".wake-relay.bootstrap", ".wake-relay.version", ".wake-relay.deployment"} {
			id := drainer + suffix
			r1 := mustJSON(t, node(t, roll1, id))
			r2 := mustJSON(t, node(t, roll2, id))
			if r1 != r2 {
				t.Errorf("%s changed across bundle rollouts (would flap):\nroll1: %s\nroll2: %s", id, r1, r2)
			}
			rc := mustJSON(t, node(t, envChanged, id))
			if r1 != rc {
				t.Errorf("%s changed when drainer settings changed:\nbase:    %s\nchanged: %s", id, r1, rc)
			}
		}
	}
}

// TestContainerWorkerWakesDrainerThroughBootstrappedRelay (#862): a worker on
// cloudflare.container-worker sharing a database with a cloudflare.drainer
// wakes that drainer through its bootstrapped wake relay, with its version
// waiting on the relay's infrastructure bootstrap node.
func TestContainerWorkerWakesDrainerThroughBootstrappedRelay(t *testing.T) {
	s := ledgerStack()
	s.Environments[0].Settings = append(s.Environments[0].Settings, &ir.DeployableSettings{
		Of:       worker("SyncPlaidItem"),
		Platform: cloudflare.ContainerWorker,
	})
	env, errs := resolveOver(t, assemble(t), s, ledgerServices(), "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	assertWakeRelayBootstrapInvariants(t, env)
	const (
		cw      = "finances-api-sync-plaid-item"
		drainer = "finances-api-embed-line-items"
	)
	if deps := node(t, env, cw+".version").DependsOn; !slices.Contains(deps, drainer+".wake-relay.bootstrap") {
		t.Errorf("container worker %s.version depends on %v, want %s.wake-relay.bootstrap", cw, deps, drainer)
	}
	if deps := node(t, env, cw+".worker").DependsOn; !slices.Contains(deps, drainer+".wake-relay.worker") {
		t.Errorf("container worker %s.worker depends on %v, want %s.wake-relay.worker", cw, deps, drainer)
	}
}
