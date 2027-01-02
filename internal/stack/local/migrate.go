package local

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/migraterunner"
)

// noAppliedModel is what `superschematic-migrate status --model` says of a
// database no plan has finished on.
const noAppliedModel = "has no applied model"

// migrateBinary locates the migration runner. It runs as a binary of its
// own because it holds the database drivers, which stay out of the
// compiler's module (D27, Apply).
func (p *Provisioner) migrateBinary() (string, error) {
	if p.Migrate != "" {
		return p.Migrate, nil
	}
	path, err := migraterunner.FindWith(nil, p.runner().LookPath, "the local target applies migrations with it")
	if err != nil {
		return "", fmt.Errorf("local: %w", err)
	}
	return path, nil
}

// targetModel reads the model the deploy wrote for a migration.
func targetModel(req registry.ProvisionRequest, m *Migration) (*sqlmigrate.Model, error) {
	path := filepath.Join(req.Dir, filepath.FromSlash(m.Model))
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("local: migrate %s: no model to migrate to (the deploy writes it before it applies): %w", m.Service, err)
	}
	model, err := sqlmigrate.DecodeModel(data)
	if err != nil {
		return nil, fmt.Errorf("local: migrate %s: %s: %w", m.Service, path, err)
	}
	if model.Service != m.Service || model.Dialect != m.dialect() {
		return nil, fmt.Errorf("local: migrate %s: %s is the %s model of %s", m.Service, path, model.Dialect, model.Service)
	}
	return model, nil
}

// databaseURL is the URL the runner reaches the migration's database at: a
// Postgres database's connection string, or a SQLite file's sqlite: URL
// under the environment's state directory (D64).
func databaseURL(req registry.ProvisionRequest, m *Migration) (string, error) {
	if m.File == "" {
		return m.URL, nil
	}
	dir, err := stateDirOf(req.Backend)
	if err != nil {
		return "", fmt.Errorf("local: migrate %s, a SQLite database under the state directory, but %w", m.Service, err)
	}
	if d1Path, ok := workerdD1Path(dir, m.Service); ok {
		return SQLiteURL(d1Path), nil
	}
	return SQLiteURL(filepath.Join(dir, filepath.FromSlash(m.File))), nil
}

// appliedModel asks the runner for the model the database recorded; nil is
// none, an empty database.
func (p *Provisioner) appliedModel(ctx context.Context, runner, url string, m *Migration) (*sqlmigrate.Model, error) {
	out, err := p.runner().Run(ctx, Command{Path: runner, Args: []string{"status", "--service", m.Service, "--model", "--database-url", url}})
	if err != nil {
		if stderrContains(err, noAppliedModel) {
			return nil, nil
		}
		return nil, fmt.Errorf("local: migrate %s: read the applied model: %w", m.Service, err)
	}
	model, err := sqlmigrate.DecodeModel(out)
	if err != nil {
		return nil, fmt.Errorf("local: migrate %s: the applied model: %w", m.Service, err)
	}
	return model, nil
}

// migrationState is what `superschematic-migrate status --json` says of a
// database (runtime/migrate/README.md, "status"): the applied model, and the
// plan in progress with its logged steps.
type migrationState struct {
	ModelHash string       `json:"modelHash"`
	PlanHash  string       `json:"planHash"`
	PlanPhase string       `json:"planPhase"`
	Steps     []loggedStep `json:"steps"`
}

type loggedStep struct {
	Phase sqlmigrate.Phase `json:"phase"`
}

// left is what the plan in progress left of the database, LeftNothing with
// none in progress.
func (s *migrationState) left() Left {
	contract := slices.ContainsFunc(s.Steps, func(step loggedStep) bool { return step.Phase == sqlmigrate.Contract })
	switch {
	case contract:
		return LeftPart
	case s.PlanPhase == "expanded":
		return LeftExpanded
	case s.PlanPhase != "":
		return LeftPart
	case len(s.Steps) > 0:
		return LeftExpanding
	}
	return LeftNothing
}

func (p *Provisioner) migrationState(ctx context.Context, req registry.ProvisionRequest, service, url string) (*migrationState, error) {
	out, err := p.migrationStatusAt(ctx, req.Environment, service, url)
	if err != nil {
		return nil, err
	}
	state := &migrationState{}
	if err := json.Unmarshal(out, state); err != nil {
		return nil, fmt.Errorf("local: migrate %s: the database's status: %w", service, err)
	}
	return state, nil
}

// Left is what a migration that did not apply left of its database.
type Left int

const (
	// LeftPart is part of the migration, whose contract began, or nothing
	// says what. No other migration runs before this one has finished.
	LeftPart Left = iota

	// LeftNothing is the database as it was: another plan may take the
	// place of the one that failed.
	LeftNothing

	// LeftExpanding is part of what the migration adds, over all that was
	// there. No other migration runs before this one has finished, and with
	// its edit undone the environment runs on.
	LeftExpanding

	// LeftExpanded is all that the migration adds, and all that it is to
	// remove: another plan may take the place of the rest.
	LeftExpanded
)

// MigrationError is a migration of the DB service Service that did not
// apply.
type MigrationError struct {
	Service string
	Left    Left
	Err     error
}

func (e *MigrationError) Error() string { return "local: migrate " + e.Service + ": " + e.Err.Error() }

func (e *MigrationError) Unwrap() error { return e.Err }

// migrationPending reports whether the database's applied model is not the
// one the deploy wrote.
func (p *Provisioner) migrationPending(ctx context.Context, req registry.ProvisionRequest, m *Migration) (bool, error) {
	to, err := targetModel(req, m)
	if err != nil {
		return false, err
	}
	runner, err := p.migrateBinary()
	if err != nil {
		return false, err
	}
	url, err := databaseURL(req, m)
	if err != nil {
		return false, err
	}
	from, err := p.appliedModel(ctx, runner, url, m)
	if err != nil || from == nil {
		return true, err
	}
	return !sameModel(from, to), nil
}

func sameModel(a, b *sqlmigrate.Model) bool {
	ha, errA := a.Hash()
	hb, errB := b.Hash()
	return errA == nil && errB == nil && ha == hb
}

// migrate plans a DB schema's migration from the model its database
// recorded to the one the deploy wrote, writes the plan into
// MigrationsDir, and applies both phases back to back. As an environment
// starts, no server of the previous version runs during the migration, so
// nothing needs the contract to wait; Reload, which applies an edit while
// the previous version's servers run, holds a plan that deletes data or
// that the rows may refuse.
func (p *Provisioner) migrate(ctx context.Context, req registry.ProvisionRequest, m *Migration) error {
	planned, err := p.planMigration(ctx, req, m)
	if err != nil {
		return err
	}
	if planned.plan == nil {
		if planned.unfinished != nil {
			p.printf("migrate %s: %v", m.Service, planned.unfinished.Err)
		} else {
			p.printf("migrate %s: up to date at model %s", m.Service, short(planned.toHash))
		}
		p.noteMigrated(req, planned)
		return nil
	}
	if planned.unfinished != nil {
		return planned.unfinished
	}
	return p.applyMigration(ctx, req, planned)
}

// plannedMigration is a DB schema's migration, planned: plan is nil when
// the database is at the model the deploy wrote. from is the model it
// recorded, nil in an empty database. resumes is set when the database
// holds part of plan, and unfinished when it holds part of another, which
// plan would be refused for.
type plannedMigration struct {
	migration   *Migration
	runner, url string
	from        *sqlmigrate.Model
	toHash      string
	plan        *sqlmigrate.Plan
	resumes     bool
	unfinished  *MigrationError
}

// planMigration plans m from the model its database recorded to the one
// the deploy wrote. It changes nothing and prints nothing.
//
// A failed migration leaves its plan in progress. One that holds part of
// the database goes on where the target is that plan's, from the plan as it
// was written: a contract that started is of no plan from the model the
// database records by then. One that left the database at the target, its
// edit undone, makes place for the plan of no step, which ends it.
func (p *Provisioner) planMigration(ctx context.Context, req registry.ProvisionRequest, m *Migration) (*plannedMigration, error) {
	to, err := targetModel(req, m)
	if err != nil {
		return nil, err
	}
	planned := &plannedMigration{migration: m}
	if planned.runner, err = p.migrateBinary(); err != nil {
		return nil, err
	}
	if planned.url, err = databaseURL(req, m); err != nil {
		return nil, err
	}
	if planned.from, err = p.appliedModel(ctx, planned.runner, planned.url, m); err != nil {
		return nil, err
	}
	if planned.toHash, err = to.Hash(); err != nil {
		return nil, err
	}
	state := &migrationState{}
	if planned.from != nil {
		if state, err = p.migrationState(ctx, req, m.Service, planned.url); err != nil {
			return nil, err
		}
	}
	if planned.from == nil || state.PlanHash != "" || !sameModel(planned.from, to) {
		if planned.plan, err = sqlmigrate.Diff(planned.from, to, sqlmigrate.Options{}); err != nil {
			return nil, fmt.Errorf("local: migrate %s: plan: %w", m.Service, err)
		}
	}
	left := state.left()
	if left == LeftNothing || left == LeftExpanded {
		return planned, nil
	}
	if planned.plan.Hash == state.PlanHash {
		planned.resumes = true
		return planned, nil
	}
	if begun := writtenPlan(req, m); begun != nil && begun.Hash == state.PlanHash && begun.To == planned.toHash {
		planned.plan, planned.resumes = begun, true
		return planned, nil
	}
	if planned.plan.From == planned.plan.To {
		planned.plan = nil
	}
	planned.unfinished = &MigrationError{Service: m.Service, Left: left, Err: fmt.Errorf(
		"plan %s is in progress: an edit's migration began and did not finish, so the database holds part of it, and no other migration runs before it has. To finish it, put right in the database what stopped it and bring that edit back as it was; or remove the environment's data (stack dev --remove-data)", short(state.PlanHash))}
	return planned, nil
}

// writtenPlan is the plan the last migration of m wrote into MigrationsDir,
// or nil when none reads.
func writtenPlan(req registry.ProvisionRequest, m *Migration) *sqlmigrate.Plan {
	data, err := os.ReadFile(filepath.Join(req.Dir, filepath.FromSlash(m.Plan)))
	if err != nil {
		return nil
	}
	plan := &sqlmigrate.Plan{}
	if err := json.Unmarshal(data, plan); err != nil {
		return nil
	}
	return plan
}

// applyMigration writes the plan into MigrationsDir and applies both of
// its phases.
func (p *Provisioner) applyMigration(ctx context.Context, req registry.ProvisionRequest, planned *plannedMigration) error {
	m, plan := planned.migration, planned.plan
	data, err := plan.CanonicalJSON()
	if err != nil {
		return err
	}
	path, err := filepath.Abs(filepath.Join(req.Dir, filepath.FromSlash(m.Plan)))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("local: migrate %s: %w", m.Service, err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("local: migrate %s: %w", m.Service, err)
	}
	start := "an empty database"
	if plan.From != "" {
		start = "model " + short(plan.From)
	}
	p.printf("migrate %s: %d steps from %s to model %s, expand and contract back to back (%s)", m.Service, len(plan.Steps), start, short(planned.toHash), path)
	if hazards := plan.Hazards(); len(hazards) > 0 {
		ids := make([]string, len(hazards))
		for i, h := range hazards {
			ids[i] = h.ID
		}
		p.printf("migrate %s: hazards: %s", m.Service, strings.Join(ids, ", "))
	}
	output := p.out().writer("migrate " + m.Service)
	defer output.Flush()
	if _, err := p.runner().Run(ctx, Command{
		Path:   planned.runner,
		Args:   []string{"apply", "--plan", path, "--phase", "all", "--database-url", planned.url},
		Stdout: output,
		Stderr: output,
	}); err != nil {
		p.forgetMigrated(req, m)
		stopped := &MigrationError{Service: m.Service, Err: err}
		if state, err := p.migrationState(ctx, req, m.Service, planned.url); err == nil {
			// One that finished, and whose runner failed after it, is at
			// another model than it started from.
			if left := state.left(); left != LeftNothing || state.ModelHash == plan.From {
				stopped.Left = left
			}
		}
		return stopped
	}
	p.noteMigrated(req, planned)
	return nil
}

func short(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}
