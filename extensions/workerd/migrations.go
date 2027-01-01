package workerd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/migraterunner"
)

// Environment variables controlling `stack deploy` migrations on the `workerd`
// target.
const (
	// MigrateBinary is the SQL migration runner binary name on PATH.
	MigrateBinary = migraterunner.Binary

	// MigrateBinaryEnv overrides the path to superschematic-migrate.
	MigrateBinaryEnv = migraterunner.Env

	// EnvAdminURL is the base URL of the running workerd cluster/instance
	// exposing the authenticated `POST /__superschematic/admin/d1-migrate` hook.
	EnvAdminURL = "WORKERD_ADMIN_URL"

	// EnvMigrateToken is the bearer token authenticating D1 admin migration
	// requests against `POST /__superschematic/admin/d1-migrate`.
	EnvMigrateToken = "WORKERD_MIGRATE_TOKEN"

	// AdminD1MigratePath is the authenticated internal route handled by the
	// generated workerd entrypoint/router to apply D1 SQLite migration batches.
	AdminD1MigratePath = "/__superschematic/admin/d1-migrate"
)

// PostgresOriginEnv returns the environment variable carrying the direct TCP
// Postgres connection string for migrating a `workerd.postgres` DB service.
func PostgresOriginEnv(service string) string {
	return "WORKERD_POSTGRES_URL_" + ir.EnvName(service)
}

type migrationRunner struct{ ext Extension }

var (
	_ registry.MigrationRunner            = migrationRunner{}
	_ registry.MigrationPreparer          = migrationRunner{}
	_ registry.DeployingMachineMigrations = migrationRunner{}
	_ registry.PrivilegelessMigrations    = migrationRunner{}
)

func (e Extension) migrationRunner() registry.MigrationRunner {
	return migrationRunner{ext: e}
}

func (migrationRunner) MigratesOnTheDeployingMachine() {}
func (migrationRunner) GrantsNoPrivileges()            {}

func (e Extension) getenv(key string) string {
	if e.Getenv != nil {
		return e.Getenv(key)
	}
	return os.Getenv(key)
}

func (e Extension) httpClient() *http.Client {
	if e.HTTPClient != nil {
		return e.HTTPClient
	}
	return &http.Client{Timeout: 60 * time.Second}
}

func (e Extension) migrateBinary() (string, error) {
	p, err := migraterunner.FindWith(e.getenv, nil, "the workerd target migrates its Postgres databases with it")
	if err != nil {
		return "", fmt.Errorf("workerd migrations: %w", err)
	}
	return p, nil
}

// PrepareMigrations checks prerequisites before `stack deploy` mutates any
// infrastructure or runs rollout waves:
//   - For `workerd.d1` databases: requires `WORKERD_MIGRATE_TOKEN` and an
//     address of the bundle's admin hook (`WORKERD_ADMIN_URL`, an environment
//     domain, or the port of a single-mode environment without `kubernetes`).
//   - For `workerd.postgres` databases: requires `superschematic-migrate` and
//     `WORKERD_POSTGRES_URL_<SERVICE>` (or `DATABASE_URL`).
func (r migrationRunner) PrepareMigrations(_ context.Context, run registry.Run, log io.Writer) error {
	if err := run.Check(); err != nil {
		return err
	}
	v := valuesFromMap(run.Environment.Values)
	var hasD1, hasPostgres bool
	var pgServices []string
	for _, d := range run.Environment.Deployables {
		if d.Kind != ir.DeployableDatabase {
			continue
		}
		switch d.Platform {
		case D1:
			hasD1 = true
		case Postgres:
			hasPostgres = true
			for _, svc := range d.Services {
				pgServices = append(pgServices, svc.Name)
			}
		}
	}

	if hasD1 {
		token := strings.TrimSpace(r.ext.getenv(EnvMigrateToken))
		adminURL := r.resolveAdminURL(run.Environment, v)
		if token == "" {
			return fmt.Errorf("workerd D1 migrations require %s to authenticate %s", EnvMigrateToken, AdminD1MigratePath)
		}
		if adminURL == "" {
			return fmt.Errorf("workerd D1 migrations require %s (or an environment domain) to reach %s", EnvAdminURL, AdminD1MigratePath)
		}
		if log != nil {
			_, _ = fmt.Fprintf(log, "  D1 migrations will run via %s%s\n", strings.TrimRight(adminURL, "/"), AdminD1MigratePath)
		}
	}

	if hasPostgres {
		if _, err := r.ext.migrateBinary(); err != nil {
			return err
		}
		for _, svc := range pgServices {
			if strings.TrimSpace(r.ext.getenv(PostgresOriginEnv(svc))) == "" && strings.TrimSpace(r.ext.getenv("DATABASE_URL")) == "" {
				return fmt.Errorf("workerd Postgres migrations for %s require %s (or DATABASE_URL)", svc, PostgresOriginEnv(svc))
			}
		}
	}
	return nil
}

// Migrate applies one migration phase (`expand`, `contract`, or
// registry.MigrationAll for plans with no expand steps) for a database
// deployable on the `workerd` target.
func (r migrationRunner) Migrate(ctx context.Context, req registry.MigrationRequest) error {
	if err := req.Run.Check(); err != nil {
		return err
	}
	switch req.Phase {
	case ir.MigrationExpand, ir.MigrationContract, registry.MigrationAll:
	default:
		return fmt.Errorf("workerd migrations: unknown phase %q of %s", req.Phase, req.Database)
	}
	dep := req.Run.Environment.Deployable(req.Database)
	if dep == nil {
		return fmt.Errorf("workerd migrations: unknown database deployable %q", req.Database)
	}
	switch dep.Platform {
	case D1:
		return r.migrateD1(ctx, req)
	case Postgres:
		return r.migratePostgres(ctx, req)
	default:
		return fmt.Errorf("workerd migrations: unsupported database platform %q for %s", dep.Platform, req.Database)
	}
}

type planDoc struct {
	Service string     `json:"service"`
	Steps   []planStep `json:"steps"`
}

type planStep struct {
	Index      int               `json:"index"`
	Phase      ir.MigrationPhase `json:"phase"`
	Statements []string          `json:"statements"`
}

// statementsForPhase returns the statements of the plan's steps in phase, in
// order, or of every step for registry.MigrationAll.
func statementsForPhase(doc json.RawMessage, phase ir.MigrationPhase) ([]string, error) {
	if len(doc) == 0 {
		return nil, nil
	}
	var p planDoc
	if err := json.Unmarshal(doc, &p); err != nil {
		return nil, fmt.Errorf("decode migration plan: %w", err)
	}
	var stmts []string
	for _, s := range p.Steps {
		stepPhase := s.Phase
		if stepPhase == "" {
			stepPhase = ir.MigrationExpand
		}
		if phase != registry.MigrationAll && stepPhase != phase {
			continue
		}
		for _, sql := range s.Statements {
			if trimmed := strings.TrimSpace(sql); trimmed != "" {
				stmts = append(stmts, trimmed)
			}
		}
	}
	return stmts, nil
}

func d1BindingForService(env *ir.ResolvedEnvironment, dbDeployable, service string) string {
	edgesByID := map[string]*ir.Edge{}
	for _, e := range env.Edges {
		edgesByID[e.ID] = e
	}
	for _, d := range env.Deployables {
		for _, b := range d.Bindings {
			if b.Source != ir.BindingDerived {
				continue
			}
			e := edgesByID[b.Edge]
			if e != nil && e.Kind == ir.EdgeSQL && e.To == dbDeployable && e.Service.Name == service {
				return b.Field
			}
		}
	}
	return ir.EnvName(service)
}

func (r migrationRunner) resolveAdminURL(env *ir.ResolvedEnvironment, v envValues) string {
	if u := strings.TrimSpace(r.ext.getenv(EnvAdminURL)); u != "" {
		return strings.TrimRight(u, "/")
	}
	if env != nil && env.Domain != "" {
		return "https://" + strings.TrimRight(env.Domain, "/")
	}
	if v.mode == ModeSingle && v.kubernetes == nil {
		return fmt.Sprintf("http://127.0.0.1:%d", v.port)
	}
	return ""
}

func (r migrationRunner) migrateD1(ctx context.Context, req registry.MigrationRequest) error {
	v := valuesFromMap(req.Run.Environment.Values)
	token := strings.TrimSpace(r.ext.getenv(EnvMigrateToken))
	adminURL := r.resolveAdminURL(req.Run.Environment, v)

	for _, plan := range req.Plans {
		stmts, err := statementsForPhase(plan.Plan, req.Phase)
		if err != nil {
			return fmt.Errorf("workerd D1 migration %s (%s): %w", plan.Service, req.Phase, err)
		}
		if len(stmts) == 0 {
			continue
		}
		if token == "" {
			return fmt.Errorf("workerd D1 migration %s: %s is required", plan.Service, EnvMigrateToken)
		}
		if adminURL == "" {
			return fmt.Errorf("workerd D1 migration %s: %s (or environment domain) is required", plan.Service, EnvAdminURL)
		}

		binding := d1BindingForService(req.Run.Environment, req.Database, plan.Service)
		payload, err := json.Marshal(struct {
			Binding    string   `json:"binding"`
			Statements []string `json:"statements"`
		}{
			Binding:    binding,
			Statements: stmts,
		})
		if err != nil {
			return err
		}

		endpoint := adminURL + AdminD1MigratePath
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		httpReq.Header.Set("Authorization", "Bearer "+token)
		httpReq.Header.Set("Content-Type", "application/json")

		resp, err := r.ext.httpClient().Do(httpReq)
		if err != nil {
			return fmt.Errorf("workerd D1 migration %s (%s) POST %s: %w", plan.Service, req.Phase, endpoint, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("workerd D1 migration %s (%s) POST %s returned %d: %s",
				plan.Service, req.Phase, endpoint, resp.StatusCode, strings.TrimSpace(string(body)))
		}
		if req.Log != nil {
			_, _ = fmt.Fprintf(req.Log, "  migrated D1 %s (%s, %d statements) via %s\n",
				plan.Service, req.Phase, len(stmts), endpoint)
		}
	}
	return nil
}

func (r migrationRunner) migratePostgres(ctx context.Context, req registry.MigrationRequest) error {
	bin, err := r.ext.migrateBinary()
	if err != nil {
		return err
	}
	tmpDir, err := os.MkdirTemp("", "superschematic-workerd-pg-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	var outputs map[string]map[string]any
	if req.Outputs != nil {
		outputs, _ = req.Outputs(ctx)
	}

	for _, plan := range req.Plans {
		// A plan with no steps in the phase is here for its servers'
		// privileges alone, which this target does not manage. One with
		// steps runs even when they hold no statements: the runner records
		// the schema the plan leaves, which the next plan starts from.
		if plan.Steps == 0 {
			continue
		}
		if len(plan.Plan) == 0 {
			return fmt.Errorf("workerd Postgres migration %s (%s): the plan has steps and no document", plan.Service, req.Phase)
		}

		dbURL := strings.TrimSpace(r.ext.getenv(PostgresOriginEnv(plan.Service)))
		if dbURL == "" {
			dbURL = strings.TrimSpace(r.ext.getenv("DATABASE_URL"))
		}
		if dbURL == "" && outputs != nil {
			if nodeOut := outputs[postgresResourceID(req.Database, plan.Service)]; nodeOut != nil {
				dbURL, _ = nodeOut["url"].(string)
			}
		}
		if dbURL == "" {
			return fmt.Errorf("workerd Postgres migration %s: set %s or DATABASE_URL", plan.Service, PostgresOriginEnv(plan.Service))
		}

		planPath := filepath.Join(tmpDir, plan.Service+".plan.json")
		if err := os.WriteFile(planPath, plan.Plan, 0o600); err != nil {
			return err
		}

		args := []string{"apply", "--plan", planPath, "--phase", string(req.Phase)}
		env := append(os.Environ(), "DATABASE_URL="+dbURL)
		var out []byte
		if r.ext.MigrateExec != nil {
			out, err = r.ext.MigrateExec(ctx, env, bin, args...)
		} else {
			cmd := exec.CommandContext(ctx, bin, args...)
			cmd.Env = env
			out, err = cmd.CombinedOutput()
		}
		if err != nil {
			return fmt.Errorf("workerd Postgres migration %s (%s): %w: %s", plan.Service, req.Phase, err, strings.TrimSpace(string(out)))
		}
		if req.Log != nil {
			_, _ = fmt.Fprintf(req.Log, "  migrated Postgres %s (%s) via %s\n", plan.Service, req.Phase, bin)
		}
	}
	return nil
}
