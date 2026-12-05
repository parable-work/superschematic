package cloudflare_test

import (
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestDrainerInstances (#670): a lone drainer, which no peer drainer
// wakes, that the environment runs on three instances at the default 1m
// tick binds WORKER_INSTANCES and WORKER_SELF_WAKE, a service binding to
// its own wake relay, and emits the relay, through which each firing
// starts its other two claim loops; it binds no WORKER_TICK_SECONDS, which
// only a lengthened tick sets. maxInstances equal to instances is no range
// and is taken; on one instance the drainer emits none of it.
func TestDrainerInstances(t *testing.T) {
	reg := assemble(t)
	oneWorker := ledgerServices()
	for i := range oneWorker {
		if oneWorker[i].Name == "finances-api" {
			oneWorker[i].Workers = slices.DeleteFunc(slices.Clone(oneWorker[i].Workers), func(w ir.Worker) bool {
				return w.Name == "SyncPlaidItem"
			})
		}
	}
	const (
		embedWorker = "finances-api-embed-line-items"
		selfBinding = "WAKE_FINANCES_API_EMBED_LINE_ITEMS"
	)
	resolveWith := func(t *testing.T, instances, maxInstances *int) *ir.ResolvedEnvironment {
		t.Helper()
		s := ledgerStack()
		for _, set := range s.Environments[0].Settings {
			if set.Of.Worker == "EmbedLineItems" {
				set.Instances, set.MaxInstances = instances, maxInstances
			}
		}
		env, errs := resolveOver(t, reg, s, oneWorker, "Staging")
		if errs != nil {
			t.Fatal(errs)
		}
		return env
	}

	t.Run("three instances", func(t *testing.T) {
		three := 3
		env := resolveWith(t, &three, &three)
		assertWakeRelayBootstrapInvariants(t, env)
		bindings := versionBindings(t, node(t, env, embedWorker+".version"))
		if got := bindings[ir.WorkerInstancesVariable]; got["type"] != "plain_text" || got["text"] != "3" {
			t.Errorf("WORKER_INSTANCES = %v, want plain_text 3", got)
		}
		if got := bindings[ir.WorkerSelfWakeVariable]["text"]; got != selfBinding {
			t.Errorf("WORKER_SELF_WAKE = %v, want %s", got, selfBinding)
		}
		if b := bindings[ir.WorkerTickSecondsVariable]; b != nil {
			t.Errorf("a 1m drainer of three instances binds WORKER_TICK_SECONDS: %v", b)
		}
		self := bindings[selfBinding]
		if out, _ := self["service"].(ir.Output); self["type"] != "service" || out != (ir.Output{Resource: embedWorker + ".wake-relay.worker", Name: "name"}) {
			t.Errorf("self binding = %v, want a service binding to %s.wake-relay.worker", self, embedWorker)
		}
		if deps := node(t, env, embedWorker+".worker").DependsOn; !slices.Contains(deps, embedWorker+".wake-relay.worker") {
			t.Errorf("worker depends on %v, want %s.wake-relay.worker", deps, embedWorker)
		}
		if deps := node(t, env, embedWorker+".version").DependsOn; !slices.Contains(deps, embedWorker+".wake-relay.bootstrap") {
			t.Errorf("version depends on %v, want %s.wake-relay.bootstrap", deps, embedWorker)
		}
		for _, id := range []string{".wake-relay.worker", ".wake-relay.bootstrap", ".wake-relay.version", ".wake-relay.deployment", ".workflow", ".schedule"} {
			node(t, env, embedWorker+id)
		}
		if got := mustJSON(t, node(t, env, embedWorker+".schedule").Properties["schedules"]); !strings.Contains(got, `"* * * * *"`) {
			t.Errorf("schedule = %s, want * * * * *: instances fan out within a firing, not as more triggers", got)
		}
	})

	t.Run("one instance", func(t *testing.T) {
		one := 1
		env := resolveWith(t, &one, nil)
		bindings := versionBindings(t, node(t, env, embedWorker+".version"))
		for _, name := range []string{ir.WorkerInstancesVariable, ir.WorkerSelfWakeVariable, selfBinding} {
			if b := bindings[name]; b != nil {
				t.Errorf("a drainer of one instance binds %s: %v", name, b)
			}
		}
		for _, res := range env.Resources.Resources {
			if strings.HasPrefix(res.ID, embedWorker+".wake-relay") {
				t.Errorf("a lone drainer of one instance emitted %s", res.ID)
			}
		}
	})
}
