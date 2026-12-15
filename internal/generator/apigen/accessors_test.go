package apigen_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	ir "github.com/parable-work/superschematic/ir"
)

func TestSubscriptionSettings(t *testing.T) {
	var unset apigen.SubscriptionSettings
	if !unset.SubscriptionsSSEEnabled() || unset.MultiplexWebSocketPath() != "" ||
		unset.MultiplexMaxSubsPerConnection() != ir.DefaultSubscribableMaxSubsPerConnection ||
		unset.SubscriptionsDrainJitterMs() != 0 || unset.SubscriptionsSingleflightAuthCacheMs() != 0 ||
		unset.HasSubscriptionQueueLimits() {
		t.Errorf("unset settings do not read as the defaults")
	}
	set := apigen.SubscriptionSettings{Subscriptions: &apigen.SubscriptionsConfig{
		MultiplexWebSocket: "/api/subscriptions", MaxSubsPerConnection: 8,
		DrainJitterMs: 250, SingleflightAuthCacheMs: -1, MaxQueueFrames: 16,
	}}
	if set.SubscriptionsSSEEnabled() || set.MultiplexWebSocketPath() != "/api/subscriptions" ||
		set.MultiplexMaxSubsPerConnection() != 8 || set.SubscriptionsDrainJitterMs() != 250 ||
		set.SubscriptionsSingleflightAuthCacheMs() != 0 || !set.HasSubscriptionQueueLimits() {
		t.Errorf("set settings read as %+v", set.Subscriptions)
	}
	// An API output reads them through its embedded settings.
	out := &apigen.APIOutput{SubscriptionSettings: set}
	if out.MultiplexMaxSubsPerConnection() != 8 {
		t.Errorf("APIOutput does not promote its subscription settings")
	}
}

func TestSortedJobsAndWorkers(t *testing.T) {
	schema := &ir.Schema{
		Jobs:    []*ir.Job{{Name: "Sweep"}, nil, {Name: "Archive"}},
		Workers: []*ir.Worker{nil, {Name: "Ship"}, {Name: "Bill"}},
	}
	jobs := apigen.SortedJobs(schema)
	if len(jobs) != 2 || jobs[0].Name != "Archive" || jobs[1].Name != "Sweep" {
		t.Errorf("SortedJobs = %v", jobs)
	}
	workers := apigen.SortedWorkers(schema)
	if len(workers) != 2 || workers[0].Name != "Bill" || workers[1].Name != "Ship" {
		t.Errorf("SortedWorkers = %v", workers)
	}
	if schema.Jobs[1] != nil || schema.Workers[0] != nil {
		t.Errorf("sorting reordered the schema's own lists")
	}
}

func TestImplementationHasFile(t *testing.T) {
	dir := t.TempDir()
	if ok, err := apigen.ImplementationHasFile(filepath.Join(dir, "missing"), ".ts"); ok || err != nil {
		t.Errorf("a missing dir: %v, %v", ok, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.ts"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, _ := apigen.ImplementationHasFile(dir, ".ts"); !ok {
		t.Errorf("index.ts is no .ts file")
	}
	if ok, _ := apigen.ImplementationHasFile(dir, ".go"); ok {
		t.Errorf("index.ts is a .go file")
	}
}
