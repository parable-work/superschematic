package workerd_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/kubernetes"
	"github.com/parable-work/superschematic/extensions/workerd"
	"github.com/parable-work/superschematic/generator"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
)

func TestClusterD1MigrationRunner(t *testing.T) {
	type callRecord struct {
		auth       string
		binding    string
		statements []string
	}
	var calls []callRecord
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != workerd.AdminD1MigratePath {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-mig-token" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		var body struct {
			Binding    string   `json:"binding"`
			Statements []string `json:"statements"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		calls = append(calls, callRecord{
			auth:       r.Header.Get("Authorization"),
			binding:    body.Binding,
			statements: body.Statements,
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	envVars := map[string]string{
		workerd.EnvAdminURL:                    srv.URL,
		workerd.EnvMigrateToken:                "test-mig-token",
		workerd.MigrateBinaryEnv:               "/usr/local/bin/superschematic-migrate",
		workerd.PostgresOriginEnv("ledger-db"): "postgres://user:pass@pg.internal:5432/ledger",
	}
	var pgInvocations [][]string
	ext := workerd.Extension{
		Getenv:     func(k string) string { return envVars[k] },
		HTTPClient: srv.Client(),
		MigrateExec: func(_ context.Context, _ []string, binary string, args ...string) ([]byte, error) {
			pgInvocations = append(pgInvocations, append([]string{binary}, args...))
			return []byte("applied"), nil
		},
	}

	reg, err := generator.Assemble(registry.DefaultNaming(), pulumiStub{}, kubernetes.Extension{}, ext)
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	st := fullStack(&ir.Environment{
		Name:   "Prod",
		Target: workerd.Target,
		Values: map[string]any{
			"mode":                workerd.ModeCluster,
			"experimentalCluster": true,
			"cluster":             map[string]any{"bucket": "s3://acme-state/prod"},
		},
	})
	resolved, err := stack.Resolve(reg, stack.Input{Stack: st, Services: fullTSServices(), Environment: "Prod"})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	targetSpec, ok := reg.Target(workerd.Target)
	if !ok || targetSpec.Migrations == nil {
		t.Fatalf("expected workerd target to register MigrationRunner")
	}
	preparer, ok := targetSpec.Migrations.(registry.MigrationPreparer)
	if !ok {
		t.Fatalf("expected workerd MigrationRunner to implement MigrationPreparer")
	}

	run := registry.Run{Environment: resolved}
	var logBuf bytes.Buffer
	if err := preparer.PrepareMigrations(context.Background(), run, &logBuf); err != nil {
		t.Fatalf("PrepareMigrations: %v", err)
	}
	if !strings.Contains(logBuf.String(), workerd.AdminD1MigratePath) {
		t.Errorf("expected log to mention %s, got %q", workerd.AdminD1MigratePath, logBuf.String())
	}

	planDoc := json.RawMessage(`{
	  "version": 1,
	  "dialect": "sqlite",
	  "service": "notes-db",
	  "steps": [
	    {"index": 1, "phase": "expand", "statements": ["CREATE TABLE notes (id TEXT PRIMARY KEY, title TEXT)"]},
	    {"index": 2, "phase": "contract", "statements": ["DROP TABLE legacy_notes"]}
	  ]
	}`)

	// Expand phase hits POST /__superschematic/admin/d1-migrate with only expand statements.
	if err := targetSpec.Migrations.Migrate(context.Background(), registry.MigrationRequest{
		Run:      run,
		Database: "notes-db",
		Phase:    ir.MigrationExpand,
		Plans:    []registry.MigrationPlan{{Service: "notes-db", Plan: planDoc, Steps: 1}},
		Log:      &logBuf,
	}); err != nil {
		t.Fatalf("Migrate D1 expand: %v", err)
	}
	if len(calls) != 1 || calls[0].binding != "NOTES_DB_DATABASE" || len(calls[0].statements) != 1 || !strings.Contains(calls[0].statements[0], "CREATE TABLE notes") {
		t.Fatalf("unexpected D1 expand call: %+v", calls)
	}

	// Contract phase hits POST /__superschematic/admin/d1-migrate with only contract statements.
	if err := targetSpec.Migrations.Migrate(context.Background(), registry.MigrationRequest{
		Run:      run,
		Database: "notes-db",
		Phase:    ir.MigrationContract,
		Plans:    []registry.MigrationPlan{{Service: "notes-db", Plan: planDoc, Steps: 1}},
		Log:      &logBuf,
	}); err != nil {
		t.Fatalf("Migrate D1 contract: %v", err)
	}
	if len(calls) != 2 || len(calls[1].statements) != 1 || calls[1].statements[0] != "DROP TABLE legacy_notes" {
		t.Fatalf("unexpected D1 contract call: %+v", calls)
	}

	// Postgres migration runs superschematic-migrate apply over direct TCP URL.
	pgDoc := json.RawMessage(`{
	  "version": 1,
	  "dialect": "postgres",
	  "service": "ledger-db",
	  "steps": [{"index": 1, "phase": "expand", "statements": ["CREATE TABLE ledger (id TEXT PRIMARY KEY)"]}]
	}`)
	if err := targetSpec.Migrations.Migrate(context.Background(), registry.MigrationRequest{
		Run:      run,
		Database: "ledger-db",
		Phase:    ir.MigrationExpand,
		Plans:    []registry.MigrationPlan{{Service: "ledger-db", Plan: pgDoc, Steps: 1}},
		Log:      &logBuf,
	}); err != nil {
		t.Fatalf("Migrate Postgres expand: %v", err)
	}
	if len(pgInvocations) != 1 || !strings.Contains(strings.Join(pgInvocations[0], " "), "apply --plan") {
		t.Fatalf("unexpected Postgres migration invocation: %+v", pgInvocations)
	}

	// Missing token is refused before deploy starts.
	delete(envVars, workerd.EnvMigrateToken)
	if err := preparer.PrepareMigrations(context.Background(), run, nil); err == nil || !strings.Contains(err.Error(), workerd.EnvMigrateToken) {
		t.Fatalf("expected missing WORKERD_MIGRATE_TOKEN error, got %v", err)
	}
}

// TestMigrationRunnerPhases: the runner runs the steps of the phase a deploy
// asks for, registry.MigrationAll among them, which it asks for in contract's
// place when a plan has no expand steps. A phase the runner does not know is
// an error, never a migration that ran nothing and answered nil, which the
// deploy would record as applied.
func TestMigrationRunnerPhases(t *testing.T) {
	var sent [][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Statements []string `json:"statements"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sent = append(sent, body.Statements)
		_, _ = w.Write([]byte(`{"applied":1}`))
	}))
	defer srv.Close()
	envVars := map[string]string{
		workerd.EnvAdminURL:                    srv.URL,
		workerd.EnvMigrateToken:                "test-mig-token",
		workerd.MigrateBinaryEnv:               "/usr/local/bin/superschematic-migrate",
		workerd.PostgresOriginEnv("ledger-db"): "postgres://user:pass@pg.internal:5432/ledger",
	}
	var ran []string
	reg, err := generator.Assemble(registry.DefaultNaming(), pulumiStub{}, kubernetes.Extension{}, workerd.Extension{
		Getenv:     func(k string) string { return envVars[k] },
		HTTPClient: srv.Client(),
		MigrateExec: func(_ context.Context, _ []string, _ string, args ...string) ([]byte, error) {
			ran = append(ran, args[len(args)-1])
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	resolved, err := stack.Resolve(reg, stack.Input{
		Stack:       fullStack(&ir.Environment{Name: "Prod", Target: workerd.Target, Values: map[string]any{"mode": workerd.ModeSingle}}),
		Services:    fullTSServices(),
		Environment: "Prod",
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	target, ok := reg.Target(workerd.Target)
	if !ok {
		t.Fatal("no workerd target")
	}

	const (
		contractOnly = `{"steps": [{"index": 1, "phase": "contract", "statements": ["DROP TABLE a", "DROP TABLE b"]}]}`
		// A change of an enum's values changes the model and no table.
		noSQL = `{"steps": [{"index": 1, "phase": "expand", "statements": []}]}`
	)
	for _, tc := range []struct {
		name     string
		database string
		phase    ir.MigrationPhase
		plan     string
		steps    int
		// sent is what the D1 hook is given, and ran the phase
		// superschematic-migrate is run with, or empty.
		sent []string
		ran  string
		err  string
	}{
		{name: "D1, no expand steps", database: "notes-db", phase: registry.MigrationAll, plan: contractOnly, steps: 1, sent: []string{"DROP TABLE a", "DROP TABLE b"}},
		{name: "D1, a step with no statements", database: "notes-db", phase: ir.MigrationExpand, plan: noSQL, steps: 1},
		{name: "D1, an unknown phase", database: "notes-db", phase: "later", plan: contractOnly, steps: 1, err: `unknown phase "later"`},
		{name: "Postgres, no expand steps", database: "ledger-db", phase: registry.MigrationAll, plan: contractOnly, steps: 1, ran: "all"},
		{name: "Postgres, a step with no statements", database: "ledger-db", phase: ir.MigrationExpand, plan: noSQL, steps: 1, ran: "expand"},
		{name: "Postgres, no steps in the phase", database: "ledger-db", phase: ir.MigrationExpand, plan: contractOnly},
		{name: "Postgres, an unknown phase", database: "ledger-db", phase: "later", plan: contractOnly, steps: 1, err: `unknown phase "later"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent, ran = nil, nil
			err := target.Migrations.Migrate(context.Background(), registry.MigrationRequest{
				Run:      registry.Run{Environment: resolved},
				Database: tc.database,
				Phase:    tc.phase,
				Plans:    []registry.MigrationPlan{{Service: tc.database, Plan: json.RawMessage(tc.plan), Steps: tc.steps}},
			})
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Errorf("Migrate = %v, want an error with %q", err, tc.err)
				}
			} else if err != nil {
				t.Errorf("Migrate: %v", err)
			}
			if got := slices.Concat(sent...); !slices.Equal(got, tc.sent) {
				t.Errorf("the D1 hook was sent %q, want %q", got, tc.sent)
			}
			if got := strings.Join(ran, ","); got != tc.ran {
				t.Errorf("superschematic-migrate ran phase %q, want %q", got, tc.ran)
			}
		})
	}
}
