package stackdeploy_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/parable-work/superschematic/internal/stackdeploy"
)

func TestPlanAndDeploySkipExternalMigrationsDatabase(t *testing.T) {
	f := newFixture(t)
	env := f.env(t, "Staging")
	f.ready(t, env)

	db := env.Deployable("shop-db")
	if db == nil {
		t.Fatal("fixture missing shop-db deployable")
	}
	if db.Settings == nil {
		db.Settings = map[string]any{}
	}
	db.Settings["externalMigrations"] = true

	// Clear the migration runner on the target to prove externalMigrations
	// succeeds without a MigrationRunner.
	f.ext.Migrations = nil

	noPlanner := func(service, dialect string, from json.RawMessage) (*stackdeploy.DatabasePlan, error) {
		t.Fatalf("unexpected planner call for externalMigrations database %s", service)
		return nil, nil
	}

	ctx := context.Background()
	planResult, err := stackdeploy.Plan(ctx, stackdeploy.PlanOptions{
		Options: f.options(t, env, nil),
		Images:  images(1),
		Planner: noPlanner,
	})
	if err != nil {
		t.Fatalf("Plan with externalMigrations: true failed: %v", err)
	}
	if len(planResult.Databases) != 0 {
		t.Fatalf("expected 0 migration plans, got %d", len(planResult.Databases))
	}

	opts := deployOptions(f, t, env, nil, &planner{to: 1}, images(1))
	opts.Planner = noPlanner
	if _, err := stackdeploy.Deploy(ctx, opts); err != nil {
		t.Fatalf("Deploy with externalMigrations: true failed: %v", err)
	}
}
