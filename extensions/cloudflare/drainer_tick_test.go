package cloudflare_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/cloudflare"
	ir "github.com/parable-work/superschematic/ir"
)

// TestDrainerTickPerWorker: a worker's `tick` lengthens its Cron Trigger
// schedule, sets WORKER_TICK_SECONDS and WORKER_SELF_WAKE, binds its own
// wake relay for backlog/retry continuation, and writes horizonMs into
// every waker's QUEUE_WAKES while leaving workers at the 1m default
// untouched.
func TestDrainerTickPerWorker(t *testing.T) {
	reg := assemble(t)
	s := ledgerStack()
	s.Environments[0].Settings = append(s.Environments[0].Settings, &ir.DeployableSettings{
		Of:   worker("SyncPlaidItem"),
		Tick: "15m",
	})
	env, errs := resolveOver(t, reg, s, ledgerServices(), "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	assertWakeRelayBootstrapInvariants(t, env)

	const (
		syncWorker  = "finances-api-sync-plaid-item"
		embedWorker = "finances-api-embed-line-items"
	)

	if got := mustJSON(t, node(t, env, syncWorker+".schedule").Properties["schedules"]); !strings.Contains(got, `"*/15 * * * *"`) {
		t.Errorf("sync schedule = %s, want */15 * * * *", got)
	}
	if got := mustJSON(t, node(t, env, embedWorker+".schedule").Properties["schedules"]); !strings.Contains(got, `"* * * * *"`) {
		t.Errorf("embed schedule = %s, want * * * * *", got)
	}

	syncBindings := versionBindings(t, node(t, env, syncWorker+".version"))
	if got := syncBindings[ir.WorkerTickSecondsVariable]["text"]; got != "900" {
		t.Errorf("sync WORKER_TICK_SECONDS = %v, want 900", got)
	}
	if got := syncBindings[ir.WorkerSelfWakeVariable]["text"]; got != "WAKE_FINANCES_API_SYNC_PLAID_ITEM" {
		t.Errorf("sync WORKER_SELF_WAKE = %v, want WAKE_FINANCES_API_SYNC_PLAID_ITEM", got)
	}
	selfBinding := syncBindings["WAKE_FINANCES_API_SYNC_PLAID_ITEM"]
	if out, _ := selfBinding["service"].(ir.Output); selfBinding["type"] != "service" || out != (ir.Output{Resource: syncWorker + ".wake-relay.worker", Name: "name"}) {
		t.Errorf("sync self-wake binding = %v, want service binding to %s.wake-relay.worker", selfBinding, syncWorker)
	}
	if deps := node(t, env, syncWorker+".worker").DependsOn; !slices.Contains(deps, syncWorker+".wake-relay.worker") {
		t.Errorf("sync worker depends on %v, want %s.wake-relay.worker", deps, syncWorker)
	}
	if deps := node(t, env, syncWorker+".version").DependsOn; !slices.Contains(deps, syncWorker+".wake-relay.bootstrap") {
		t.Errorf("sync version depends on %v, want %s.wake-relay.bootstrap", deps, syncWorker)
	}

	embedBindings := versionBindings(t, node(t, env, embedWorker+".version"))
	for _, unexpected := range []string{ir.WorkerTickSecondsVariable, ir.WorkerSelfWakeVariable, "WAKE_FINANCES_API_EMBED_LINE_ITEMS"} {
		if b := embedBindings[unexpected]; b != nil {
			t.Errorf("default 1m drainer unexpectedly binds %s: %v", unexpected, b)
		}
	}

	// Every waker (server, job, and peer drainer) records horizonMs=900000 for
	// SyncPlaidItem and omits horizonMs for default 1m EmbedLineItems.
	for _, waker := range []string{"finances-api", "finances-api-sync-all-plaid-items", embedWorker} {
		raw := versionBindings(t, node(t, env, waker+".version"))[ir.QueueWakesVariable]["text"].(string)
		var wakes map[string][]ir.QueueWake
		if err := json.Unmarshal([]byte(raw), &wakes); err != nil {
			t.Fatalf("%s QUEUE_WAKES: %v", waker, err)
		}
		if got := wakes["finances-db/PlaidSyncRequested"]; len(got) != 1 || got[0].HorizonMs != 900_000 {
			t.Errorf("%s PlaidSyncRequested wakes = %+v, want horizonMs 900000", waker, got)
		}
		if waker != embedWorker {
			if got := wakes["finances-db/EmbedLineItem"]; len(got) != 1 || got[0].HorizonMs != 0 {
				t.Errorf("%s EmbedLineItem wakes = %+v, want horizonMs omitted (0)", waker, got)
			}
		}
	}
}

// TestDrainerTickEnvironmentDefaultAndOverride: cloudflare.drainerTick sets
// the default tick for every drainer in the environment, and per-worker
// `tick` overrides it both upward (1h) and back down to 1m.
func TestDrainerTickEnvironmentDefaultAndOverride(t *testing.T) {
	reg := assemble(t)
	s := ledgerStack()
	s.Environments[0].Values["drainerTick"] = "15m"
	s.Environments[0].Settings = append(s.Environments[0].Settings,
		&ir.DeployableSettings{Of: worker("SyncPlaidItem"), Tick: "1m"},
		&ir.DeployableSettings{Of: worker("LineItemTimers"), Tick: "1h"},
	)
	env, errs := resolveOver(t, reg, s, behaviorLedger(), "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	assertWakeRelayBootstrapInvariants(t, env)

	wantSchedules := map[string]string{
		"finances-api-sync-plaid-item":  "* * * * *",
		"finances-api-embed-line-items": "*/15 * * * *",
		"finances-api-line-item-timers": "0 * * * *",
	}
	for drainer, want := range wantSchedules {
		got := mustJSON(t, node(t, env, drainer+".schedule").Properties["schedules"])
		if !strings.Contains(got, `"`+want+`"`) {
			t.Errorf("%s schedule = %s, want %s", drainer, got, want)
		}
	}

	raw := versionBindings(t, node(t, env, "finances-api.version"))[ir.QueueWakesVariable]["text"].(string)
	var wakes map[string][]ir.QueueWake
	if err := json.Unmarshal([]byte(raw), &wakes); err != nil {
		t.Fatalf("server QUEUE_WAKES: %v", err)
	}
	wantHorizons := map[string]int{
		"finances-db/PlaidSyncRequested": 0,
		"finances-db/EmbedLineItem":      900_000,
		"finances-db/LineItemDeadline":   3_600_000,
		"finances-db/LineItemChange":     3_600_000,
		"finances-db/LineItemEvent":      3_600_000,
	}
	for queue, want := range wantHorizons {
		if got := wakes[queue]; len(got) != 1 || got[0].HorizonMs != want {
			t.Errorf("server wake for %s = %+v, want horizonMs %d", queue, got, want)
		}
	}

	// SyncPlaidItem overrode tick back to 1m, so it emits no self-wake bindings.
	syncBindings := versionBindings(t, node(t, env, "finances-api-sync-plaid-item.version"))
	if syncBindings[ir.WorkerTickSecondsVariable] != nil || syncBindings[ir.WorkerSelfWakeVariable] != nil || syncBindings["WAKE_FINANCES_API_SYNC_PLAID_ITEM"] != nil {
		t.Errorf("1m override drainer unexpectedly emitted self-wake bindings: %v", syncBindings)
	}
}

// TestSingleDrainerWithTickEmitsSelfWakeRelay: a lone drainer (not woken by
// any peer drainer) gets its own wake relay when tick > 1m, and emits none
// when disabled (enabled: false).
func TestSingleDrainerWithTickEmitsSelfWakeRelay(t *testing.T) {
	reg := assemble(t)
	oneWorker := ledgerServices()
	for i := range oneWorker {
		if oneWorker[i].Name == "finances-api" {
			oneWorker[i].Workers = slices.DeleteFunc(slices.Clone(oneWorker[i].Workers), func(w ir.Worker) bool {
				return w.Name == "SyncPlaidItem"
			})
		}
	}

	const embedWorker = "finances-api-embed-line-items"
	embedSettings := func(s *ir.Stack) *ir.DeployableSettings {
		for _, set := range s.Environments[0].Settings {
			if set.Of.Worker == "EmbedLineItems" {
				return set
			}
		}
		set := &ir.DeployableSettings{Of: worker("EmbedLineItems")}
		s.Environments[0].Settings = append(s.Environments[0].Settings, set)
		return set
	}

	s := ledgerStack()
	embedSettings(s).Tick = "30m"
	env, errs := resolveOver(t, reg, s, oneWorker, "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	assertWakeRelayBootstrapInvariants(t, env)
	node(t, env, embedWorker+".wake-relay.worker")
	node(t, env, embedWorker+".wake-relay.bootstrap")
	node(t, env, embedWorker+".wake-relay.version")
	node(t, env, embedWorker+".wake-relay.deployment")

	// When disabled, no workflow, schedule, wake relay, or self-wake binding is emitted.
	off := false
	sOff := ledgerStack()
	setOff := embedSettings(sOff)
	setOff.Tick = "30m"
	setOff.Enabled = &off
	envOff, errs := resolveOver(t, reg, sOff, oneWorker, "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	for _, res := range envOff.Resources.Resources {
		if strings.Contains(res.ID, ".wake-relay.") || res.ID == embedWorker+".schedule" || res.ID == embedWorker+".workflow" {
			t.Errorf("disabled drainer unexpectedly emitted %s", res.ID)
		}
	}
	offBindings := versionBindings(t, node(t, envOff, embedWorker+".version"))
	if offBindings[ir.WorkerSelfWakeVariable] != nil || offBindings["WAKE_FINANCES_API_EMBED_LINE_ITEMS"] != nil {
		t.Errorf("disabled drainer unexpectedly emitted self-wake bindings: %v", offBindings)
	}
}

// TestDrainerTickRefusals: invalid cloudflare.drainerTick values and setting
// tick on a continuous cloudflare.container-worker are refused.
func TestDrainerTickRefusals(t *testing.T) {
	reg := assemble(t)
	for name, tc := range map[string]struct {
		drainerTick string
		want        string
	}{
		"non-divisor":  {drainerTick: "7m", want: "evenly spaced firings"},
		"over an hour": {drainerTick: "2h", want: "an hour at most"},
		"seconds":      {drainerTick: "30s", want: "drainerTick"},
	} {
		t.Run("drainerTick "+name, func(t *testing.T) {
			s := ledgerStack()
			s.Environments[0].Values["drainerTick"] = tc.drainerTick
			_, errs := resolveOver(t, reg, s, ledgerServices(), "Staging")
			if errs == nil || !strings.Contains(errs.Error(), tc.want) {
				t.Errorf("drainerTick=%q resolved with %v, want error containing %q", tc.drainerTick, errs, tc.want)
			}
		})
	}

	t.Run("tick on container-worker", func(t *testing.T) {
		s := ledgerStack()
		s.Environments[0].Settings = append(s.Environments[0].Settings, &ir.DeployableSettings{
			Of:       worker("SyncPlaidItem"),
			Platform: cloudflare.ContainerWorker,
			Tick:     "15m",
		})
		_, errs := resolveOver(t, reg, s, ledgerServices(), "Staging")
		if errs == nil || !strings.Contains(errs.Error(), "continuous container process") {
			t.Errorf("tick on container-worker resolved with %v, want refusal", errs)
		}
	})
}
