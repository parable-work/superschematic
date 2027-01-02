package stackdeploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// DeployOptions is one deploy of a run.
type DeployOptions struct {
	Options

	// Images are the images of the servers the deploy rolls out, by
	// server (ParseImages). A server without one is built when Sources is
	// set and its context changed, and keeps the image the manifest
	// records otherwise; a server with none of them is refused.
	Images map[string]string

	// Sources, when set, says where the stack's build wrote each server's
	// Dockerfile, and the deploy builds through the target's ImageBuilder
	// the image of each server Images names none for whose context
	// changed since the image the manifest records. It also says where
	// each site's package is, and the deploy builds each site Sites names
	// no digest for, and each bundle Bundles names none for (D64). Nil
	// builds nothing.
	Sources *Sources

	// Sites are the digests of the files of the sites the deploy rolls
	// out, by site (ParseSites): files an earlier deploy or build
	// published, which the deploy serves again without a build. A site
	// without one is built when Sources is set, and keeps the files the
	// manifest records otherwise (D55).
	Sites map[string]string

	// Bundles are the digests of the bundles of the servers, jobs and
	// workers whose platform builds one, by deployable (ParseBundles):
	// files an earlier deploy or build published, which the deploy fetches
	// and runs again without a build. One without a digest is built when
	// Sources is set, and keeps the bundle the manifest records otherwise
	// (D64).
	Bundles map[string]string

	// Planner plans each database's migration. Required when the
	// environment has a database.
	Planner Planner

	// Services holds the IR digest of each service the stack reaches,
	// which the manifest records.
	Services map[string]string

	// Provenance records the source repository, commit, release version, and
	// imported bundle pins applied by this deploy.
	Provenance *DeployProvenance

	// Gate is the hazards the deploy refuses unless acknowledged.
	Gate Gate

	// Expected, when set, holds the plan hash of each DB service that
	// `stack plan` showed; a deploy whose plans differ is refused.
	Expected map[string]string

	// Prompter asks for the value of a secret that has none when the
	// deploy reaches its first step after infrastructure. Nil fails
	// instead, naming each secret.
	Prompter Prompter

	// Now returns the time the manifest records; time.Now when nil.
	Now func() time.Time
}

// Deploy deploys a run (docs/stack-model.md, section 11.2) and returns the
// manifest it wrote:
//
//  1. it reads the manifest of the previous deploy, decides where each
//     server's image comes from (--image, a build, the manifest) and plans
//     each database's migration from the schema the manifest records, then
//     checks the plans against the gate and, when given, against the plans
//     `stack plan` showed; when a migration phase is to run, it has the
//     target's runner ready what the phases need, when the runner is a
//     registry.MigrationPreparer; it builds each site and each bundle;
//     then it builds the images it decided to build, publishes the
//     bundles it built and fetches the ones it did not, pins each server's
//     image, each site's files and each bundle (PinImages, PinSites,
//     PinBundles), renders the program and places the bundles' files
//     beside it;
//  2. it runs the deploy order a step at a time: the provisioner applies
//     the infrastructure; every secret then needs a value; the target's
//     migration runner runs the expand phase of each plan (first finishing
//     any phase a failed deploy left part-way); the provisioner rolls the
//     servers out wave by wave, callees first, each wave returning once
//     the platform reports its servers ready; the target's job runner runs
//     each job that runs on every deploy, once, and waits for it (D52,
//     amended); the runner runs the contract phases; the provisioner
//     applies exposure;
//  3. it writes the manifest after each step, and at the end.
//
// It holds the run's deploy lock throughout, from before it reads the
// manifest until it returns, when the target's state store keeps one
// (registry.StateLocker): a deploy or a destroy of the run that another
// holds the lock for is refused, with who holds it and since when (D46,
// amended).
//
// A step that fails stops the deploy, and the manifest records the
// failure. A rollout that fails runs no contract step, so the servers of
// the previous version keep the expanded schema, and the manifest records
// the model between the phases: the next deploy plans from it, and its
// plan supersedes the pending contract (D27, amended). A job of the jobs
// step whose last try fails stops the deploy in the same place, before the
// contract, and the next deploy runs it again. A migration phase that
// fails is recorded as pending, and the next deploy finishes it before
// anything else migrates, as the runner requires.
func Deploy(ctx context.Context, o DeployOptions) (m *Manifest, err error) {
	s, err := open(o.Options)
	if err != nil {
		return nil, err
	}
	if err := s.requireDeploy(); err != nil {
		return nil, err
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	// A checkout that cannot build the images stops here, before the lock.
	if err := s.checkSources(o.Sources, o.Images, nil); err != nil {
		return nil, err
	}
	// The lock comes before the manifest is read: a deploy plans its
	// migrations and its images from the manifest it then replaces.
	release, err := s.lock(ctx, opDeploy, now)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, release()) }()
	prev, err := readManifest(ctx, s.target.State, s.run)
	if err != nil {
		return nil, err
	}

	if _, err := checkImages(s.env, o.Images); err != nil {
		return nil, err
	}
	images, err := s.planImages(prev, o.Images, o.Sources, nil, false)
	defer images.cleanup()
	if err != nil {
		return nil, err
	}
	missing, err := checkImages(s.env, images.wanted())
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		return nil, errors.New(describeMissing(s.env, missing, o.Sources != nil && s.target.Builder != nil))
	}

	plans, pending, err := planMigrations(s.env, prev, o.Planner)
	if err != nil {
		return nil, err
	}
	hazards, err := o.Gate.check(plans)
	if err != nil {
		return nil, err
	}
	if len(hazards) > 0 {
		return nil, &HazardsError{Hazards: hazards, File: o.Gate.File}
	}
	if err := checkExpected(plans, o.Expected); err != nil {
		return nil, err
	}
	if err := s.checkMigrationRunners(plans, pending); err != nil {
		return nil, err
	}
	if err := s.checkDeployJobs(); err != nil {
		return nil, err
	}
	if err := s.prepareMigrations(ctx, prev, plans, pending); err != nil {
		return nil, err
	}

	sites, err := s.planDeployArtifacts(ctx, siteArtifact, prev, o.Sites, o.Sources)
	if err != nil {
		return nil, err
	}
	defer sites.cleanup()
	bundles, err := s.planDeployArtifacts(ctx, bundleArtifact, prev, o.Bundles, o.Sources)
	if err != nil {
		return nil, err
	}
	defer bundles.cleanup()

	if err := s.runBuilds(ctx, images); err != nil {
		return nil, err
	}
	if err := s.publishBundles(ctx, bundles, false); err != nil {
		return nil, err
	}
	if err := s.fetchArtifacts(ctx, bundles); err != nil {
		return nil, err
	}
	if err := s.fetchArtifacts(ctx, sites); err != nil {
		return nil, err
	}
	pinned, err := PinImages(s.env, images.images)
	if err != nil {
		return nil, err
	}
	if pinned, err = PinSites(pinned, sites.digests); err != nil {
		return nil, err
	}
	pins := bundles.pins()
	if pinned, err = PinBundles(pinned, pins); err != nil {
		return nil, err
	}
	req, err := s.request(ctx, pinned, s.placed(sites, bundles))
	if err != nil {
		return nil, err
	}
	if factory, ok := s.prov.(registry.DeployProvisioner); ok {
		s.prov = factory.ForDeploy()
	}
	d := &deploy{session: s, opts: o, now: now, req: req, images: images.images, contexts: images.contexts, sites: sites, bundles: pins, plans: plans, pending: pending}
	d.manifest = nextManifest(prev, s.run, o.Services, o.Provenance)
	if err := d.checkpoint(ctx, ""); err != nil {
		return nil, err
	}
	for i, step := range s.env.DeployOrder {
		if step.Step != ir.StepInfrastructure && !d.secretsChecked {
			if err := d.ensureSecrets(ctx); err != nil {
				return d.fail(ctx, step, err)
			}
		}
		s.logf("step %d/%d: %s", i+1, len(s.env.DeployOrder), stepName(step))
		if err := d.step(ctx, step); err != nil {
			return d.fail(ctx, step, err)
		}
		if err := d.checkpoint(ctx, stepName(step)); err != nil {
			return nil, err
		}
	}
	if !d.secretsChecked {
		if err := d.ensureSecrets(ctx); err != nil {
			return d.fail(ctx, nil, err)
		}
	}
	d.manifest.Status = StatusDeployed
	if err := d.write(ctx); err != nil {
		return nil, err
	}
	// The log ends with the last step: the command says the run is
	// deployed, once, on its output.
	return d.manifest, nil
}

// deploy is one Deploy under way.
type deploy struct {
	*session
	opts     DeployOptions
	now      func() time.Time
	req      registry.ProvisionRequest
	images   map[string]string
	contexts map[string]string
	sites    *artifactPlan
	bundles  map[string]Bundle
	plans    []*DatabasePlan
	pending  map[string][]*PendingMigration
	manifest *Manifest

	secretsChecked bool
}

func hasSteps(plans []*DatabasePlan) bool {
	for _, plan := range plans {
		if plan.ExpandSteps+plan.ContractSteps > 0 {
			return true
		}
	}
	return false
}

// runsMigrations reports whether a deploy that starts from prev runs a
// phase through the target's migration runner: a phase a failed deploy
// left pending, a plan with steps, or the expand phase of a plan whose
// connecting servers changed since the runner last ran on its DB service,
// as migrate decides.
func runsMigrations(env *ir.ResolvedEnvironment, prev *Manifest, plans []*DatabasePlan, pending map[string][]*PendingMigration) bool {
	for _, p := range pending {
		if len(p) > 0 {
			return true
		}
	}
	if hasSteps(plans) {
		return true
	}
	for _, plan := range plans {
		var servers []string
		if applied := prev.applied(plan.Database, plan.Service); applied != nil {
			servers = applied.Servers
		}
		if !slices.Equal(servers, connecting(env, plan.Database, plan.Service)) {
			return true
		}
	}
	return false
}

// preparesMigrations reports whether a deploy that starts from prev
// prepares runner: when it runs a phase through it (runsMigrations), but
// for a runner with no privileges to grant, only when a phase has steps
// or is pending, since a phase whose connecting servers alone changed
// does nothing there (D64).
func preparesMigrations(runner registry.MigrationRunner, env *ir.ResolvedEnvironment, prev *Manifest, plans []*DatabasePlan, pending map[string][]*PendingMigration) bool {
	if _, ok := runner.(registry.PrivilegelessMigrations); !ok {
		return runsMigrations(env, prev, plans, pending)
	}
	for _, p := range pending {
		if len(p) > 0 {
			return true
		}
	}
	return hasSteps(plans)
}

// checkMigrationRunners refuses, before any step, a deploy with a
// migration to run on a database whose target has no migration runner:
// the environment's target for a database of its own provider, the guest
// provider's target for one of a guest's (D63, issue #643), so a D1
// database migrates through the cloudflare target's runner beside a Cloud
// SQL one through gcp's.
func (s *session) checkMigrationRunners(plans []*DatabasePlan, pending map[string][]*PendingMigration) error {
	for _, database := range migratingDatabases(plans, pending) {
		if t := s.targetOf(database); t.Migrations == nil {
			if t.Name == s.target.Name {
				return fmt.Errorf("environment %s has migrations to run, and target %s has no migration runner", s.env.Environment, t.Name)
			}
			return fmt.Errorf("environment %s has migrations to run on database %s of guest provider %s, and its target %s has no migration runner", s.env.Environment, database, s.guestOf(database).Provider, t.Name)
		}
	}
	return nil
}

// migratingDatabases returns the databases with a pending phase or a plan
// with steps, sorted.
func migratingDatabases(plans []*DatabasePlan, pending map[string][]*PendingMigration) []string {
	var out []string
	for database, p := range pending {
		if len(p) > 0 && !slices.Contains(out, database) {
			out = append(out, database)
		}
	}
	for _, plan := range plans {
		if plan.ExpandSteps+plan.ContractSteps > 0 && !slices.Contains(out, plan.Database) {
			out = append(out, plan.Database)
		}
	}
	slices.Sort(out)
	return out
}

// prepareMigrations has each migration runner that is a
// registry.MigrationPreparer ready what the deploy's phases on its
// databases need, once per target, the environment's first: each runner
// sees only the plans of the databases its target serves (D63, issue
// #643).
func (s *session) prepareMigrations(ctx context.Context, prev *Manifest, plans []*DatabasePlan, pending map[string][]*PendingMigration) error {
	type byTarget struct {
		target   registry.TargetSpec
		database string
		plans    []*DatabasePlan
		pending  map[string][]*PendingMigration
	}
	var targets []*byTarget
	of := func(database string) *byTarget {
		t := s.targetOf(database)
		for _, b := range targets {
			if b.target.Name == t.Name {
				return b
			}
		}
		b := &byTarget{target: t, database: database, pending: map[string][]*PendingMigration{}}
		targets = append(targets, b)
		return b
	}
	of("") // the environment's target, first, as before guests
	for _, plan := range plans {
		b := of(plan.Database)
		b.plans = append(b.plans, plan)
	}
	for _, database := range slices.Sorted(maps.Keys(pending)) {
		of(database).pending[database] = pending[database]
	}
	for _, b := range targets {
		p, ok := b.target.Migrations.(registry.MigrationPreparer)
		if !ok || !preparesMigrations(b.target.Migrations, s.env, prev, b.plans, b.pending) {
			continue
		}
		run := s.run
		if b.target.Name != s.target.Name {
			var err error
			if run, err = s.runOf(ctx, b.database); err != nil {
				return err
			}
		}
		if err := p.PrepareMigrations(ctx, run, s.log); err != nil {
			return fmt.Errorf("the migration runner of target %s: %w", b.target.Name, err)
		}
	}
	return nil
}

// step runs one step of the deploy order.
func (d *deploy) step(ctx context.Context, step *ir.DeployStep) error {
	switch step.Step {
	case ir.StepInfrastructure, ir.StepExposure:
		return d.prov.Apply(ctx, d.req, *step)
	case ir.StepRollout:
		// A site's files and its config go up before the wave's apply
		// points the site at them (D55).
		for _, name := range step.Deployables {
			if dep := d.env.Deployable(name); dep != nil && dep.Kind == ir.DeployableSite {
				if err := d.publishSite(ctx, name); err != nil {
					return err
				}
			}
		}
		if len(step.Resources) > 0 {
			if err := d.prov.Apply(ctx, d.req, *step); err != nil {
				return err
			}
		}
		for _, name := range step.Deployables {
			dep := d.env.Deployable(name)
			if dep != nil && dep.HasHost() {
				rel, err := d.deployHost(ctx, dep)
				if err != nil {
					return err
				}
				d.manifest.setHost(name, rel)
				continue
			}
			switch {
			case dep != nil && dep.Kind == ir.DeployableSite:
				d.manifest.setSite(name, d.sites.digests[name])
			case dep != nil && dep.HasBundle():
				d.manifest.setBundle(name, d.bundles[name])
			case dep != nil && appOff(dep):
				// An app turned off runs no image (D78): the manifest
				// keeps the one it last ran.
			default:
				d.manifest.setImage(name, d.images[name], d.contexts[name])
			}
		}
		return nil
	case ir.StepMigrate:
		for _, database := range step.Deployables {
			if step.Migration == ir.MigrationExpand {
				if err := d.finishPending(ctx, database); err != nil {
					return err
				}
			}
			if err := d.migrate(ctx, database, step.Migration); err != nil {
				return err
			}
		}
		return nil
	case ir.StepJobs:
		// The jobs that run on every deploy (D52, amended), one at a time,
		// each with the image or the bundle the rollout gave it: the one the
		// manifest now records.
		for _, name := range step.Deployables {
			run, err := d.runOf(ctx, name)
			if err != nil {
				return err
			}
			req := registry.JobRunRequest{Run: run, Job: name, Log: d.log}
			if dep := d.env.Deployable(name); dep != nil && dep.HasBundle() {
				req.Bundle = d.bundles[name].Digest
			} else {
				req.Image = d.images[name]
			}
			d.logf("  run job %s (%s) and wait for it to end", name, req.Artifact())
			if err := d.targetOf(name).Jobs.RunJob(ctx, req); err != nil {
				return fmt.Errorf("job %s: %w", name, err)
			}
		}
		return nil
	}
	return fmt.Errorf("the deploy order has a step of kind %q", step.Step)
}

// checkDeployJobs refuses, before any step, a deploy whose order runs a job
// on the deploy (D52, amended) that the target cannot run: one with no job
// runner, or a job with neither an image nor a bundle, which a job runner
// runs by its artifact.
func (s *session) checkDeployJobs() error {
	for _, step := range s.env.DeployOrder {
		if step.Step != ir.StepJobs {
			continue
		}
		for _, name := range step.Deployables {
			d := s.env.Deployable(name)
			switch {
			case d == nil || d.Kind != ir.DeployableJob:
				return fmt.Errorf("the deploy order runs %s on each deploy, which is no job of environment %s", name, s.env.Environment)
			case s.targetOf(name).Jobs == nil:
				return fmt.Errorf("environment %s runs job %s on each deploy, and target %s runs no job on demand; turn its onDeploy off", s.env.Environment, name, s.targetOf(name).Name)
			case !d.HasImage() && !d.HasBundle():
				return fmt.Errorf("environment %s runs job %s on each deploy, and its platform %s runs neither an image nor a bundle, which a job runner runs; turn its onDeploy off", s.env.Environment, name, d.Platform)
			}
		}
	}
	return nil
}

// deployJobs are the jobs the run's deploy order runs on each deploy.
func deployJobs(env *ir.ResolvedEnvironment) []string {
	var out []string
	for _, step := range env.DeployOrder {
		if step.Step == ir.StepJobs {
			out = append(out, step.Deployables...)
		}
	}
	return out
}

// finishPending runs, on database, each phase a failed deploy left
// part-way, expand phases first, and records the schema each leaves.
func (d *deploy) finishPending(ctx context.Context, database string) error {
	for _, phase := range []ir.MigrationPhase{ir.MigrationExpand, ir.MigrationContract} {
		var plans []*DatabasePlan
		for _, p := range d.pending[database] {
			if p.Phase == phase {
				plans = append(plans, p.Plan)
			}
		}
		if len(plans) == 0 {
			continue
		}
		d.logf("  finish the %s phase a previous deploy left part-way on %s", phase, database)
		if err := d.runPhase(ctx, database, phase, plans); err != nil {
			return fmt.Errorf("finish the pending %s phase on %s: %w", phase, database, err)
		}
	}
	return nil
}

// migrate runs one phase of the new plans on database: each plan with
// steps in the phase, and in the expand phase each plan whose connecting
// servers changed since the runner last ran on its DB service, so the
// runner can give a new server its privileges before the server rolls out
// and take a removed one's back before its database user goes (D46).
func (d *deploy) migrate(ctx context.Context, database string, phase ir.MigrationPhase) error {
	var plans []*DatabasePlan
	for _, plan := range d.plans {
		if plan.Database != database {
			continue
		}
		var servers []string
		if prev := d.manifest.applied(database, plan.Service); prev != nil {
			servers = prev.Servers
		}
		changed := d.targetOf(database).Migrations != nil && phase == ir.MigrationExpand &&
			!slices.Equal(servers, connecting(d.env, database, plan.Service))
		if plan.Steps(phase) == 0 && !changed {
			// Nothing to run: the database holds what the phase would
			// leave, so record it.
			if phase == ir.MigrationExpand || plan.ContractSteps > 0 {
				applied := plan.after(phase)
				applied.Servers = servers
				d.manifest.setApplied(database, plan.Service, applied)
			}
			continue
		}
		plans = append(plans, plan)
	}
	if len(plans) == 0 {
		return nil
	}
	return d.runPhase(ctx, database, phase, plans)
}

// connecting returns the servers whose sql edges reach service on
// database, sorted.
func connecting(env *ir.ResolvedEnvironment, database, service string) []string {
	var out []string
	for _, e := range env.Edges {
		if e.Kind == ir.EdgeSQL && e.To == database && e.Service.Name == service && !slices.Contains(out, e.From) {
			out = append(out, e.From)
		}
	}
	slices.Sort(out)
	return out
}

// runnerPhase returns the phase passed to the migration runner for plan
// during deploy phase. It is registry.MigrationAll for the contract phase
// of a plan that has no expand steps (ExpandSteps == 0 && ContractSteps >
// 0). Because the deploy did not start the plan in the expand phase (or a
// target runner skipped a 0-step expand), running --phase contract would
// be refused as not in progress; --phase all starts the plan (or
// supersedes an already-expanded plan) and runs every contract step in one
// invocation.
func runnerPhase(phase ir.MigrationPhase, plan *DatabasePlan) ir.MigrationPhase {
	if phase == ir.MigrationContract && plan.ExpandSteps == 0 && plan.ContractSteps > 0 {
		return registry.MigrationAll
	}
	return phase
}

// runPhase runs one phase of plans on database, and records the schema it
// leaves and the servers the runner saw connect; when the runner fails,
// it records each plan's phase as pending on the schema the database
// held before.
//
// In the contract phase, plans with no expand steps run with runner phase
// "all" while plans that expanded stay on "contract". When a database
// hosts both kinds, each runs in its own Migrate call while keeping
// PendingMigration.Phase as contract.
func (d *deploy) runPhase(ctx context.Context, database string, phase ir.MigrationPhase, plans []*DatabasePlan) error {
	var same, all []*DatabasePlan
	for _, plan := range plans {
		if runnerPhase(phase, plan) == registry.MigrationAll {
			all = append(all, plan)
		} else {
			same = append(same, plan)
		}
	}
	if len(same) > 0 {
		if err := d.runPhaseBatch(ctx, database, phase, phase, same); err != nil {
			return err
		}
	}
	if len(all) > 0 {
		if err := d.runPhaseBatch(ctx, database, phase, registry.MigrationAll, all); err != nil {
			return err
		}
	}
	return nil
}

func (d *deploy) runPhaseBatch(ctx context.Context, database string, phase, reqPhase ir.MigrationPhase, plans []*DatabasePlan) error {
	run, err := d.runOf(ctx, database)
	if err != nil {
		return err
	}
	req := registry.MigrationRequest{Run: run, Database: database, Phase: reqPhase, Log: d.log, Outputs: d.outputs}
	var names []string
	for _, plan := range plans {
		req.Plans = append(req.Plans, registry.MigrationPlan{
			Service: plan.Service,
			Plan:    plan.Document,
			Steps:   plan.Steps(phase),
			Servers: connecting(d.env, database, plan.Service),
		})
		names = append(names, plan.Service)
	}
	if reqPhase != phase {
		d.logf("  migrate %s: %s phase of %s (runner phase %s)", database, phase, strings.Join(names, ", "), reqPhase)
	} else {
		d.logf("  migrate %s: %s phase of %s", database, phase, strings.Join(names, ", "))
	}
	if err := d.targetOf(database).Migrations.Migrate(ctx, req); err != nil {
		for _, plan := range plans {
			applied := d.manifest.applied(database, plan.Service)
			if applied == nil {
				// An empty database: what the plan starts from.
				applied = &AppliedSchema{Dialect: plan.Dialect}
			} else {
				copied := *applied
				applied = &copied
			}
			applied.Pending = &PendingMigration{Phase: phase, Plan: plan}
			d.manifest.setApplied(database, plan.Service, applied)
		}
		return err
	}
	for _, plan := range plans {
		applied := plan.after(phase)
		applied.Servers = connecting(d.env, database, plan.Service)
		d.manifest.setApplied(database, plan.Service, applied)
	}
	return nil
}

// outputs reads the outputs of the graph the run has applied so far, which
// a migration runner reads through MigrationRequest.Outputs.
func (d *deploy) outputs(ctx context.Context) (map[string]map[string]any, error) {
	outputs, err := d.prov.Outputs(ctx, d.req)
	if err != nil {
		return nil, fmt.Errorf("read the outputs of %s: %w", d.run.Name(), err)
	}
	return outputs, nil
}

// ensureSecrets checks, once, that every secret of the environment has a
// value, asking the prompter for each one that has none.
func (d *deploy) ensureSecrets(ctx context.Context) error {
	d.secretsChecked = true
	missing, err := d.missingSecrets(ctx)
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		return nil
	}
	if d.opts.Prompter == nil {
		var ids []string
		for _, secret := range missing {
			ids = append(ids, secret.ID)
		}
		return fmt.Errorf("secret %s has no value: run `stack secrets set %s`, then deploy again", strings.Join(ids, ", "), d.env.Environment)
	}
	for _, secret := range missing {
		if err := promptStackSecret(ctx, d.session, d.opts.Prompter, secret); err != nil {
			return err
		}
	}
	return nil
}

// checkpoint records that the deploy finished a step.
func (d *deploy) checkpoint(ctx context.Context, step string) error {
	if step != "" {
		d.manifest.Step = step
	}
	return d.write(ctx)
}

func (d *deploy) write(ctx context.Context) error {
	d.manifest.Time = d.now().UTC()
	data, err := d.manifest.Marshal()
	if err != nil {
		return err
	}
	if err := d.target.State.WriteManifest(ctx, d.run, data); err != nil {
		return fmt.Errorf("write the deploy manifest of %s: %w", d.run.Name(), err)
	}
	return nil
}

// fail records a failed step in the manifest and returns the error.
func (d *deploy) fail(ctx context.Context, step *ir.DeployStep, err error) (*Manifest, error) {
	name := "secrets"
	if step != nil {
		name = stepName(step)
	}
	err = fmt.Errorf("deploy %s, step %s: %w", d.run.Name(), name, err)
	d.manifest.Status = StatusFailed
	d.manifest.Step = name
	d.manifest.Error = err.Error()
	if werr := d.write(ctx); werr != nil {
		return d.manifest, errors.Join(err, werr)
	}
	return d.manifest, err
}
