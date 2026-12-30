package stackdeploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// PlanOptions is one plan of a run.
type PlanOptions struct {
	Options

	// Images, Sites, Bundles, Planner and Gate are a deploy's
	// (DeployOptions). A plan builds nothing: it fetches each bundle
	// Bundles or the manifest names, to place it beside the program.
	Images  map[string]string
	Sites   map[string]string
	Bundles map[string]string
	Planner Planner
	Gate    Gate

	// Sources, when set, is where a deploy would build the images from,
	// which the plan checks holds what they build from
	// (PlanResult.MissingSources). It reads the checkout and builds
	// nothing.
	Sources *Sources
}

// PlanResult is what a deploy of the run would do.
type PlanResult struct {
	// Run names the run.
	Run string `json:"run"`

	// Changes are the provisioner's plan of the whole program.
	Changes []registry.PlannedChange `json:"changes"`

	// Databases are the migration plans, from the schema the manifest
	// records, by database and then service.
	Databases []*DatabasePlan `json:"databases,omitempty"`

	// Pending are the migration phases a failed deploy left part-way,
	// which the deploy finishes first.
	Pending []PendingNote `json:"pending,omitempty"`

	// Unallowed are the plans' hazards the gate would stop the deploy on.
	Unallowed []Hazard `json:"unallowed,omitempty"`

	// Unmatched are the gate's acknowledgments that match no hazard of
	// the plans, which the deploy refuses (AcknowledgmentsError), each as
	// the problem with it.
	Unmatched []string `json:"unmatched,omitempty"`

	// Unpinned are the servers and jobs with no image yet, planned at their
	// repository with no digest.
	Unpinned []string `json:"unpinned,omitempty"`

	// MissingSources is what the checkout lacks of the sources the images
	// build from, which a deploy that builds them from it refuses.
	MissingSources *MissingSources `json:"missingSources,omitempty"`

	// Unpublished are the sites with no files yet, planned with no digest
	// where their platform serves their files from (D55).
	Unpublished []string `json:"unpublished,omitempty"`

	// Unbundled are the servers, jobs and workers whose platform builds a
	// bundle and that have none yet, planned with no digest where their
	// platform reads its files from (D64).
	Unbundled []string `json:"unbundled,omitempty"`

	// MissingSecrets are the secrets with no value.
	MissingSecrets []string `json:"missingSecrets,omitempty"`

	// ManualRecords are the DNS records to create by hand, when the
	// environment's domain has no DNS platform (section 6.9).
	ManualRecords []*ir.DNSRecord `json:"manualRecords,omitempty"`

	// Jobs are the jobs a deploy runs once after its rollout, before the
	// contract phase, as the environment's settings say (D52, amended).
	Jobs []string `json:"jobs,omitempty"`

	// ExternalCallers are the callers from outside the stack that its
	// servers admit (#1409), by server, API and name: who a deploy lets in.
	ExternalCallers []ExternalCallerNote `json:"externalCallers,omitempty"`

	// ExternalCalls are the calls its deployables make to APIs outside the
	// stack (ir.StackUse), by caller and API, each with the audience of
	// the service credential it carries, or none.
	ExternalCalls []ExternalCallNote `json:"externalCalls,omitempty"`

	// Lock is the run's deploy lock when a deploy or a destroy held it as
	// the plan read the manifest: what it plans from may change when that
	// one ends (D46, amended).
	Lock *registry.DeployLock `json:"lock,omitempty"`
}

// ExternalCallerNote names a caller from outside the stack that a server
// admits to an API.
type ExternalCallerNote struct {
	Server string `json:"server"`
	API    string `json:"api"`
	ir.ResolvedExternalCaller
}

// externalCallers are the callers from outside the stack that env's servers
// admit.
func externalCallers(env *ir.ResolvedEnvironment) []ExternalCallerNote {
	var out []ExternalCallerNote
	for _, d := range env.Deployables {
		for _, b := range d.Bindings {
			for _, c := range b.ExternalCallers {
				out = append(out, ExternalCallerNote{Server: d.Name, API: b.CallersOf, ResolvedExternalCaller: *c})
			}
		}
	}
	return out
}

// ExternalCallNote names a call a deployable makes to an API outside the
// stack, through the environment's `uses` entry Use: another stack's
// environment, or a URL. Audience is the audience of the service credential
// the call carries, which that side must admit; empty says it carries none.
type ExternalCallNote struct {
	Caller      string `json:"caller"`
	API         string `json:"api"`
	Use         string `json:"use"`
	Stack       string `json:"stack,omitempty"`
	Environment string `json:"environment,omitempty"`
	URL         string `json:"url,omitempty"`
	Audience    string `json:"audience,omitempty"`
}

// externalCalls are the calls env's deployables make to APIs outside the
// stack. A site's are left out: its browser carries no service credential.
func externalCalls(env *ir.ResolvedEnvironment) []ExternalCallNote {
	uses := map[string]*ir.ResolvedExternalStack{}
	for _, use := range env.ExternalStacks {
		for _, service := range use.Services {
			uses[service.Name] = use
		}
	}
	var out []ExternalCallNote
	for _, e := range env.Edges {
		use := uses[e.Service.Name]
		if use == nil || e.Kind != ir.EdgeHTTP {
			continue
		}
		out = append(out, ExternalCallNote{Caller: e.From, API: e.Service.Name, Use: use.Alias, Stack: use.Stack, Environment: use.Environment, URL: use.URL, Audience: use.Audience})
	}
	return out
}

// PendingNote names a migration phase a failed deploy left part-way.
type PendingNote struct {
	Database string            `json:"database"`
	Service  string            `json:"service"`
	Phase    ir.MigrationPhase `json:"phase"`
	Plan     string            `json:"plan"`
}

// Expected returns each DB service's plan hash, which a deploy checks it
// runs (DeployOptions.Expected).
func (r *PlanResult) Expected() map[string]string {
	out := map[string]string{}
	for _, plan := range r.Databases {
		out[plan.Service] = plan.Hash
	}
	return out
}

// Plan returns what a deploy of the run would do, changing nothing: the
// provisioner's plan of the whole program with the images, sites' files
// and bundles the manifest records or Images, Sites and Bundles name
// pinned, and the bundles fetched and placed beside the program, and the
// migration plan of each database from the schema the manifest records
// (docs/stack-model.md, sections 10 and 11.2). A cloud preview with the
// read-only planner account runs it.
func Plan(ctx context.Context, o PlanOptions) (*PlanResult, error) {
	s, err := open(o.Options)
	if err != nil {
		return nil, err
	}
	if err := s.requireDeploy(); err != nil {
		return nil, err
	}
	// A plan takes no lock, since the planner account writes nothing; it
	// says when a deploy holds one.
	held, err := s.readLock(ctx)
	if err != nil {
		return nil, err
	}
	prev, err := readManifest(ctx, s.target.State, s.run)
	if err != nil {
		return nil, err
	}
	images := map[string]string{}
	if prev != nil {
		for server, image := range prev.Images {
			if d := s.env.Deployable(server); d != nil && runsImage(d) {
				images[server] = image
			}
		}
	}
	maps.Copy(images, o.Images)
	unpinned, err := checkImages(s.env, images)
	if err != nil {
		return nil, err
	}
	pinned, err := PinImages(s.env, images)
	if err != nil {
		return nil, err
	}
	sites, err := s.planSites(ctx, prev, o.Sites, nil, nil)
	if err != nil {
		return nil, err
	}
	defer sites.cleanup()
	if err := s.fetchSites(ctx, sites); err != nil {
		return nil, err
	}
	if pinned, err = PinSites(pinned, sites.digests); err != nil {
		return nil, err
	}
	if err := s.checkBundles(); err != nil {
		return nil, err
	}
	bundles, err := s.planBundles(ctx, prev, o.Bundles, nil, nil)
	defer bundles.cleanup()
	if err != nil {
		return nil, err
	}
	if err := s.fetchBundles(ctx, bundles); err != nil {
		return nil, err
	}
	if pinned, err = PinBundles(pinned, bundles.pins()); err != nil {
		return nil, err
	}
	plans, pending, err := planMigrations(s.env, prev, o.Planner)
	if err != nil {
		return nil, err
	}
	unallowed, err := o.Gate.check(plans)
	var acks *AcknowledgmentsError
	if err != nil && !errors.As(err, &acks) {
		return nil, err
	}
	out := &PlanResult{Run: s.run.Name(), Databases: plans, Unpinned: unpinned, Unpublished: sites.missing(s.env), Unbundled: bundles.missing(s.env), Unallowed: unallowed, Jobs: deployJobs(s.env), ExternalCallers: externalCallers(s.env), ExternalCalls: externalCalls(s.env), Lock: held}
	if acks != nil {
		out.Unmatched = acks.Problems
	}
	if out.MissingSources, err = s.missingSources(o.Sources, o.Images, nil); err != nil {
		return nil, err
	}
	for _, database := range slices.Sorted(maps.Keys(pending)) {
		for _, p := range pending[database] {
			out.Pending = append(out.Pending, PendingNote{Database: database, Service: p.Plan.Service, Phase: p.Phase, Plan: p.Plan.Hash})
		}
	}
	missing, err := s.missingSecrets(ctx)
	if err != nil {
		return nil, err
	}
	for _, secret := range missing {
		out.MissingSecrets = append(out.MissingSecrets, secret.ID)
	}
	if s.env.DNS != nil && s.env.DNS.Platform == ir.ManualDNS {
		out.ManualRecords = s.env.DNS.Records
	}
	req, err := s.request(ctx, pinned, s.placed(sites, bundles))
	if err != nil {
		return nil, err
	}
	if out.Changes, err = s.prov.Plan(ctx, req); err != nil {
		return nil, err
	}
	return out, nil
}

// Destroy removes every resource of the run and its deploy manifest. It
// renders the program the last deploy applied, with the bundles it ran
// fetched and placed beside it, and has the registry.DestroyPreparer of its
// target, and of each guest provider's target, ready the run's resources
// before the provisioner destroys them (D64; D63, issue #643). It
// holds the run's deploy lock throughout, as a deploy does (D46, amended).
func Destroy(ctx context.Context, o Options) (err error) {
	s, err := open(o)
	if err != nil {
		return err
	}
	if err := s.requireDeploy(); err != nil {
		return err
	}
	release, err := s.lock(ctx, opDestroy, time.Now)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	req, cleanup, err := s.deployedRequest(ctx, true)
	defer cleanup()
	if err != nil {
		return err
	}
	if err := s.prepareDestroy(ctx); err != nil {
		return err
	}
	for _, dep := range s.env.Deployables {
		if !dep.HasHost() || dep.Host == nil {
			continue
		}
		deployer, err := s.hostDeployerFor(dep)
		if err != nil {
			return err
		}
		s.logf("uninstall host service %s on %s", dep.Name, dep.Host.Host)
		if err := deployer.UninstallHost(ctx, s.run, *dep); err != nil {
			return fmt.Errorf("uninstall host service %s on %s: %w", dep.Name, dep.Host.Host, err)
		}
	}
	s.logf("destroy %s", s.run.Name())
	if err := s.prov.Destroy(ctx, req); err != nil {
		return err
	}
	if err := s.target.State.DeleteManifest(ctx, s.run); err != nil {
		return fmt.Errorf("delete the deploy manifest of %s: %w", s.run.Name(), err)
	}
	return nil
}

// prepareDestroy has each target that serves the run ready its resources
// for the provisioner's Destroy (registry.DestroyPreparer, D64): the
// environment's target first, as before guests, then the target of each
// guest provider in the order the environment names them, once per target,
// each called with its provider's credentials in the run's Env (D63, issue
// #643). The first failure stops the destroy before the provisioner runs.
func (s *session) prepareDestroy(ctx context.Context) error {
	if s.target.PreDestroy != nil {
		s.logf("ready %s for its destroy", s.run.Name())
		if err := s.target.PreDestroy.PrepareDestroy(ctx, s.run, s.log); err != nil {
			return fmt.Errorf("ready %s for its destroy: %w", s.run.Name(), err)
		}
	}
	readied := map[string]bool{s.target.Name: true}
	for _, g := range s.env.Guests {
		if g == nil || len(g.Deployables) == 0 {
			continue
		}
		target := s.targetOf(g.Deployables[0])
		if readied[target.Name] {
			continue
		}
		readied[target.Name] = true
		if target.PreDestroy == nil {
			continue
		}
		run, err := s.runOf(ctx, g.Deployables[0])
		if err != nil {
			return err
		}
		s.logf("ready %s for its destroy on guest provider %s (target %s)", s.run.Name(), g.Provider, target.Name)
		if err := target.PreDestroy.PrepareDestroy(ctx, run, s.log); err != nil {
			return fmt.Errorf("ready %s for its destroy on guest provider %s (target %s): %w", s.run.Name(), g.Provider, target.Name, err)
		}
	}
	return nil
}

// Outputs returns the outputs file of the run: the outputs of its applied
// resources, by node ID and output name, with the stack, the environment
// and the run's parameter values. It is what the bindings generator reads
// as outputs.json (section 6.6).
func Outputs(ctx context.Context, o Options) (*RunOutputs, error) {
	s, err := open(o)
	if err != nil {
		return nil, err
	}
	if err := s.requireDeploy(); err != nil {
		return nil, err
	}
	req, cleanup, err := s.deployedRequest(ctx, false)
	defer cleanup()
	if err != nil {
		return nil, err
	}
	resources, err := s.prov.Outputs(ctx, req)
	if err != nil {
		return nil, err
	}
	return NewOutputs(s.env, maps.Clone(s.run.Parameters), resources), nil
}

// StatusVersion is the JSON format version of StatusResult.
const StatusVersion = 1

// StatusOptions configures Status, a read-only observation of a run's live
// deploy manifest, lock state, and optional outputs.
type StatusOptions struct {
	Options

	// IncludeOutputs also reads the provisioner's outputs.json when the run
	// has been deployed.
	IncludeOutputs bool
}

// DatabaseStatus summarizes the applied schema state of one DB service on a
// database deployable without embedding the full SQL model document.
type DatabaseStatus struct {
	Dialect         string            `json:"dialect"`
	Hash            string            `json:"hash,omitempty"`
	Servers         []string          `json:"servers,omitempty"`
	PendingPhase    ir.MigrationPhase `json:"pendingPhase,omitempty"`
	PendingPlanHash string            `json:"pendingPlanHash,omitempty"`
}

// StatusResult is the structured read-only status of one environment run as
// recorded in its target state store.
type StatusResult struct {
	Version     int                                   `json:"version"`
	Stack       string                                `json:"stack"`
	Environment string                                `json:"environment"`
	Run         string                                `json:"run"`
	Target      string                                `json:"target"`
	Parameters  map[string]string                     `json:"parameters,omitempty"`
	Deployed    bool                                  `json:"deployed"`
	Status      Status                                `json:"status,omitempty"`
	Step        string                                `json:"step,omitempty"`
	Error       string                                `json:"error,omitempty"`
	Time        *time.Time                            `json:"time,omitempty"`
	Provenance  *DeployProvenance                     `json:"provenance,omitempty"`
	Services    map[string]string                     `json:"services,omitempty"`
	Images      map[string]string                     `json:"images,omitempty"`
	Sites       map[string]string                     `json:"sites,omitempty"`
	Bundles     map[string]string                     `json:"bundles,omitempty"`
	Hosts       map[string]string                     `json:"hosts,omitempty"`
	Databases   map[string]map[string]*DatabaseStatus `json:"databases,omitempty"`
	Lock        *registry.DeployLock                  `json:"lock,omitempty"`
	Outputs     *RunOutputs                           `json:"outputs,omitempty"`
}

// ReadStatus reads the run's current deploy manifest and deploy lock without
// taking a lock or mutating any cloud state. When the run has never been
// deployed, Deployed is false and no error is returned.
func ReadStatus(ctx context.Context, o StatusOptions) (*StatusResult, error) {
	s, err := open(o.Options)
	if err != nil {
		return nil, err
	}
	if err := s.requireDeploy(); err != nil {
		return nil, err
	}
	held, err := s.readLock(ctx)
	if err != nil {
		return nil, err
	}
	prev, err := readManifest(ctx, s.target.State, s.run)
	if err != nil {
		return nil, err
	}
	res := &StatusResult{
		Version:     StatusVersion,
		Stack:       s.env.Stack,
		Environment: s.env.Environment,
		Run:         s.run.Name(),
		Target:      s.env.Target,
		Parameters:  maps.Clone(s.run.Parameters),
		Lock:        held,
	}
	if prev == nil {
		return res, nil
	}
	res.Deployed = true
	res.Status = prev.Status
	res.Step = prev.Step
	res.Error = prev.Error
	if !prev.Time.IsZero() {
		ts := prev.Time.UTC()
		res.Time = &ts
	}
	res.Provenance = prev.Provenance.Clone()
	res.Services = maps.Clone(prev.Services)
	res.Images = maps.Clone(prev.Images)
	res.Sites = maps.Clone(prev.Sites)
	res.Hosts = maps.Clone(prev.Hosts)
	if len(prev.Bundles) > 0 {
		res.Bundles = make(map[string]string, len(prev.Bundles))
		for _, dep := range slices.Sorted(maps.Keys(prev.Bundles)) {
			if b := prev.Bundles[dep]; b != nil {
				res.Bundles[dep] = b.Digest
			}
		}
	}
	if len(prev.Databases) > 0 {
		res.Databases = make(map[string]map[string]*DatabaseStatus, len(prev.Databases))
		for _, dbName := range slices.Sorted(maps.Keys(prev.Databases)) {
			svcs := prev.Databases[dbName]
			if len(svcs) == 0 {
				continue
			}
			dbMap := make(map[string]*DatabaseStatus, len(svcs))
			for _, svcName := range slices.Sorted(maps.Keys(svcs)) {
				applied := svcs[svcName]
				if applied == nil {
					continue
				}
				entry := &DatabaseStatus{
					Dialect: applied.Dialect,
					Hash:    applied.Hash,
					Servers: slices.Clone(applied.Servers),
				}
				if applied.Pending != nil {
					entry.PendingPhase = applied.Pending.Phase
					if applied.Pending.Plan != nil {
						entry.PendingPlanHash = applied.Pending.Plan.Hash
					}
				}
				dbMap[svcName] = entry
			}
			if len(dbMap) > 0 {
				res.Databases[dbName] = dbMap
			}
		}
	}
	if o.IncludeOutputs {
		outputs, err := Outputs(ctx, o.Options)
		if err != nil {
			return nil, err
		}
		res.Outputs = outputs
	}
	return res, nil
}

// RunJobOptions is one run of a deployed job on demand.
type RunJobOptions struct {
	Options

	// Job is the job deployable to run (`shop-orders-ship-orders`).
	Job string
}

// RunJob runs a deployed job of the run once, outside its schedule, through
// its target's job runner (`superschematic stack run`, docs/stack-model.md,
// section 8.7, D52): the job with the image the last deploy rolled out,
// which the deploy manifest records. It refuses a name that is no job of
// the environment, a target with no job runner, and a run whose last
// deploy did not roll the job out.
func RunJob(ctx context.Context, o RunJobOptions) error {
	s, err := open(o.Options)
	if err != nil {
		return err
	}
	if d := s.env.Deployable(o.Job); d == nil || d.Kind != ir.DeployableJob {
		var jobs []string
		for _, d := range s.env.Deployables {
			if d.Kind == ir.DeployableJob {
				jobs = append(jobs, d.Name)
			}
		}
		if len(jobs) == 0 {
			return fmt.Errorf("environment %s has no job %s: it has none", s.env.Environment, o.Job)
		}
		return fmt.Errorf("environment %s has no job %s (its jobs: %s)", s.env.Environment, o.Job, strings.Join(jobs, ", "))
	}
	jobs := s.targetOf(o.Job)
	if jobs.Jobs == nil {
		return fmt.Errorf("target %s runs no job on demand, so `stack run` does not run job %s of environment %s", jobs.Name, o.Job, s.env.Environment)
	}
	if err := s.requireDeploy(); err != nil {
		return err
	}
	prev, err := readManifest(ctx, s.target.State, s.run)
	if err != nil {
		return err
	}
	if prev == nil {
		return fmt.Errorf("%s was never deployed; deploy it, then run job %s", s.run.Name(), o.Job)
	}
	run, err := s.runOf(ctx, o.Job)
	if err != nil {
		return err
	}
	req := registry.JobRunRequest{Run: run, Job: o.Job, Log: s.log}
	if s.env.Deployable(o.Job).HasBundle() {
		// A job whose artifact is a bundle (D64) runs the bundle the last
		// deploy rolled out.
		if b := prev.Bundles[o.Job]; b != nil {
			req.Bundle = b.Digest
		}
	} else {
		req.Image = prev.Images[o.Job]
	}
	if req.Image == "" && req.Bundle == "" {
		return fmt.Errorf("the last deploy of %s did not roll job %s out; deploy it, then run the job", s.run.Name(), o.Job)
	}
	s.logf("run job %s of %s (%s)", o.Job, s.run.Name(), req.Artifact())
	return jobs.Jobs.RunJob(ctx, req)
}

// RunQueueOptions is one operation on a queue's dead messages in a
// deployed run.
type RunQueueOptions struct {
	Options

	// Database is the database deployable that hosts Service, the DB
	// service that declares the queue.
	Database string
	Service  string

	// Document is the queue document internal/queueops writes.
	Document []byte
}

// RunQueue runs a queue document on the database of a deployed run
// through the queue runner of its target, a guest provider's for a
// guest's database (`superschematic stack queue`, docs/stack-model.md,
// section 8.8, D68, amended), and returns the runner's result. It refuses a target with no queue runner and a run
// that was never deployed. It writes nothing of the result to the log:
// a listing holds the dead messages' bodies.
func RunQueue(ctx context.Context, o RunQueueOptions) ([]byte, error) {
	s, err := open(o.Options)
	if err != nil {
		return nil, err
	}
	// A database of a guest provider is reached through its guest target's
	// queue runner, with the guest provider's credentials in the run (D63,
	// issue #643): a D1 database beside Cloud SQL through the cloudflare
	// target's.
	queues := s.targetOf(o.Database)
	if queues.Queues == nil {
		if g := s.guestOf(o.Database); g != nil {
			return nil, fmt.Errorf("database %s of environment %s is on guest provider %s, and its target %s runs no queue operation, so `stack queue` does not reach it", o.Database, s.env.Environment, g.Provider, queues.Name)
		}
		return nil, fmt.Errorf("target %s runs no queue operation, so `stack queue` does not reach the databases of environment %s", s.target.Name, s.env.Environment)
	}
	if err := s.requireDeploy(); err != nil {
		return nil, err
	}
	prev, err := readManifest(ctx, s.target.State, s.run)
	if err != nil {
		return nil, err
	}
	if prev == nil {
		return nil, fmt.Errorf("%s was never deployed, so its database %s holds no queue yet; deploy it first", s.run.Name(), o.Database)
	}
	run, err := s.runOf(ctx, o.Database)
	if err != nil {
		return nil, err
	}
	req := registry.QueueRequest{Run: run, Database: o.Database, Service: o.Service, Document: o.Document, Log: s.log}
	if err := req.Check(); err != nil {
		return nil, err
	}
	// The applied graph's outputs, read only when the runner asks, as a
	// runner on D1 does for its database's uuid.
	req.Outputs = func(ctx context.Context) (map[string]map[string]any, error) {
		preq, cleanup, err := s.deployedRequest(ctx, false)
		defer cleanup()
		if err != nil {
			return nil, err
		}
		outputs, err := s.prov.Outputs(ctx, preq)
		if err != nil {
			return nil, fmt.Errorf("read the outputs of %s: %w", s.run.Name(), err)
		}
		return outputs, nil
	}
	s.logf("run a queue operation on %s, in database %s of %s", o.Service, o.Database, s.run.Name())
	return queues.Queues.RunQueue(ctx, req)
}

// deployedRequest is the provisioner's request over the environment with
// the images, the sites' files and the bundles the manifest records
// pinned, so the program it renders is the one the last deploy applied.
// With place, it fetches the bundles, and the sites' files when the target
// places them, and places them beside the program, for a provisioner that
// runs it. The cleanup it returns removes what it fetched.
func (s *session) deployedRequest(ctx context.Context, place bool) (registry.ProvisionRequest, func(), error) {
	sites := &sitePlan{digests: map[string]string{}, files: map[string]*ArtifactFiles{}}
	bundles := newBundlePlan()
	cleanup := func() {
		sites.cleanup()
		bundles.cleanup()
	}
	prev, err := readManifest(ctx, s.target.State, s.run)
	if err != nil {
		return registry.ProvisionRequest{}, cleanup, err
	}
	env := s.env
	pins := map[string]Bundle{}
	if prev != nil {
		images := map[string]string{}
		for server, image := range prev.Images {
			if d := s.env.Deployable(server); d != nil && runsImage(d) {
				images[server] = image
			}
		}
		if env, err = PinImages(s.env, images); err != nil {
			return registry.ProvisionRequest{}, cleanup, err
		}
		for site, digest := range prev.Sites {
			if d := s.env.Deployable(site); d != nil && d.Kind == ir.DeployableSite {
				sites.digests[site] = digest
			}
		}
		if env, err = PinSites(env, sites.digests); err != nil {
			return registry.ProvisionRequest{}, cleanup, err
		}
		for name, b := range prev.Bundles {
			if d := s.env.Deployable(name); d != nil && d.HasBundle() && b != nil {
				bundles.digests[name] = b.Digest
				pins[name] = *b
			}
		}
		if place {
			if err := s.fetchSites(ctx, sites); err != nil {
				return registry.ProvisionRequest{}, cleanup, err
			}
			if err := s.fetchBundles(ctx, bundles); err != nil {
				return registry.ProvisionRequest{}, cleanup, err
			}
			pins = bundles.pins()
		}
		if env, err = PinBundles(env, pins); err != nil {
			return registry.ProvisionRequest{}, cleanup, err
		}
	}
	var placed map[string]*ArtifactFiles
	if place {
		placed = s.placed(sites, bundles)
	}
	req, err := s.request(ctx, env, placed)
	return req, cleanup, err
}

// BootstrapOptions is one bootstrap of the cloud project an environment
// deploys to.
type BootstrapOptions struct {
	Options

	// Repository is the repository the generated CI runs in, read from
	// the git remote (`acme/shop`).
	Repository string

	// Branch is the branch the generated CI deploys from, and
	// Environments the stack's environments on the environment's target,
	// resolved, which the target's bootstrap scopes the CI's identities
	// by (registry.BootstrapRequest, D69).
	Branch       string
	Environments []*ir.ResolvedEnvironment

	// Workflow is the path of the generated CI's workflow from the
	// repository root (registry.BootstrapRequest, #646).
	Workflow string

	// Prompter asks for each credential of the environment that has no
	// value.
	Prompter Prompter

	// Source is the stack's schema source, where bootstrap records the
	// values the target's bootstrap returns (D47). Without one, it says
	// what to add by hand.
	Source *SchemaSource

	// GitHub has the target's bootstrap store what the generated CI signs
	// in with as the repository's Actions secrets (registry.BootstrapRequest,
	// D64).
	GitHub bool

	// Reveal receives what the target's bootstrap shows the person once:
	// a passphrase it generated, a token it could not store (D64).
	Reveal io.Writer
}

// Bootstrap prepares the cloud project an environment deploys to
// (docs/stack-model.md, section 7.3): the target's bootstrap, which also
// creates the storage of each platform credential; then it records each
// value the target's bootstrap returns in the schema source (D47), and
// asks for a value for each credential the secret store lacks. Each step
// is idempotent, so it is safe to run again: a value the schema holds
// leaves its file alone, a credential that has a value is not asked for,
// and one that environments share is asked for once. It returns what it
// did with each value, also when asking for a credential fails after it.
func Bootstrap(ctx context.Context, o BootstrapOptions) ([]RecordedValue, error) {
	s, err := openEnvironment(o.Options)
	if err != nil {
		return nil, err
	}
	creds := s.credentials()
	if len(creds) > 0 && s.target.Secrets == nil {
		return nil, fmt.Errorf("environment %s needs credentials, and target %s stores no secrets", s.env.Environment, s.target.Name)
	}
	var recorded []RecordedValue
	if s.target.Bootstrap != nil {
		if err := s.requireDeploy(); err != nil {
			return nil, err
		}
		s.logf("bootstrap target %s for environment %s", s.target.Name, s.env.Environment)
		result, err := s.target.Bootstrap.Bootstrap(ctx, registry.BootstrapRequest{
			Environment:  s.env,
			Repository:   o.Repository,
			Branch:       o.Branch,
			Workflow:     o.Workflow,
			Environments: o.Environments,
			Credentials:  creds,
			Provisioner:  s.prov,
			Dir:          s.dir,
			GitHub:       o.GitHub,
			Log:          s.log,
			Reveal:       o.Reveal,
		})
		if err != nil {
			return nil, fmt.Errorf("bootstrap %s: %w", s.env.Environment, err)
		}
		if result != nil {
			if recorded, err = s.record(o.Source, result.Values); err != nil {
				return recorded, err
			}
		}
	} else {
		s.logf("target %s needs no bootstrap", s.target.Name)
	}
	for _, net := range s.env.Networks {
		if net == nil {
			continue
		}
		spec, ok := s.reg.NetworkPlatform(net.Provider)
		if !ok || spec.Bootstrap == nil {
			continue
		}
		s.logf("bootstrap network %s (%s) for environment %s", net.Name, net.Provider, s.env.Environment)
		var netCreds []Credential
		for _, c := range net.Credentials {
			if c != nil {
				netCreds = append(netCreds, Credential{Secret: c.Secret, Env: c.Env, Config: c.Config, Description: c.Description})
			}
		}
		result, err := spec.Bootstrap.BootstrapNetwork(ctx, registry.NetworkBootstrapRequest{
			Environment: s.env,
			Network:     net,
			Credentials: netCreds,
			Secrets:     s.target.Secrets,
			Log:         s.log,
			Reveal:      o.Reveal,
		})
		if err != nil {
			return recorded, fmt.Errorf("bootstrap network %s of %s: %w", net.Name, s.env.Environment, err)
		}
		if result != nil {
			netRecorded, err := s.record(o.Source, result.Values)
			recorded = append(recorded, netRecorded...)
			if err != nil {
				return recorded, err
			}
		}
	}
	for _, c := range creds {
		ok, err := s.target.Secrets.Exists(ctx, s.env, c.Secret)
		if err != nil {
			return recorded, fmt.Errorf("credential %s: %w", c.Secret, err)
		}
		if ok {
			s.logf("credential %s has a value", c.Secret)
			continue
		}
		if o.Prompter == nil {
			return recorded, fmt.Errorf("credential %s has no value, and no terminal to ask for it on: run bootstrap at a terminal, or give it with `stack secrets set %s %s --from-stdin` or --value-file and run bootstrap again", c.Secret, s.env.Environment, c.Secret)
		}
		if err := promptSecret(ctx, s, o.Prompter, c.Secret, credentialPrompt(c)); err != nil {
			return recorded, err
		}
	}
	return recorded, nil
}

// SecretsOptions is one `stack secrets set`.
type SecretsOptions struct {
	Options

	// Only names the one secret to set, by its ID: a StackSecret's
	// (`PaymentsSecrets.STRIPE_KEY`) or a credential's secret. Empty sets
	// every secret and credential that has no value.
	Only string

	// Prompter asks for each value.
	Prompter Prompter

	// Store, when set, replaces the target's secret store: the CLI's
	// store for a local environment, whose secrets file sits under the
	// schemas root, which the registry does not know.
	Store registry.SecretStore
}

// SetSecrets asks for and stores secret values (docs/stack-model.md,
// section 4.2): the one Only names, which it asks for whether or not it
// has a value, or every secret and credential of the environment that has
// none. It returns the IDs it stored. A
// value goes from the prompter to the target's secret store and nowhere
// else.
func SetSecrets(ctx context.Context, o SecretsOptions) ([]string, error) {
	s, err := openEnvironment(o.Options)
	if err != nil {
		return nil, err
	}
	if o.Store != nil {
		s.target.Secrets = o.Store
	}
	if s.target.Secrets == nil {
		return nil, fmt.Errorf("target %s stores no secrets", s.target.Name)
	}
	if o.Prompter == nil {
		return nil, fmt.Errorf("no terminal to ask for secret values on")
	}
	// An application secret goes to the store of each target its readers
	// are on (D63, issue #643), a credential to the environment's.
	type entry struct {
		id, prompt string
		secret     *ir.StackSecret
	}
	var all []entry
	for _, secret := range s.env.Secrets {
		all = append(all, entry{secret.ID, secretPrompt(secret), secret})
	}
	for _, c := range s.credentials() {
		all = append(all, entry{c.Secret, credentialPrompt(c), nil})
	}
	var todo []entry
	if o.Only != "" {
		i := slices.IndexFunc(all, func(e entry) bool { return e.id == o.Only })
		if i < 0 {
			var ids []string
			for _, e := range all {
				ids = append(ids, e.id)
			}
			if len(ids) == 0 {
				return nil, fmt.Errorf("environment %s has no secret %s; it has no secrets", s.env.Environment, o.Only)
			}
			return nil, fmt.Errorf("environment %s has no secret %s (its secrets: %s)", s.env.Environment, o.Only, strings.Join(ids, ", "))
		}
		todo = []entry{all[i]}
	} else {
		for _, e := range all {
			var ok bool
			var err error
			if e.secret != nil {
				ok, err = s.secretExists(ctx, e.secret)
			} else if ok, err = s.target.Secrets.Exists(ctx, s.env, e.id); err != nil {
				err = fmt.Errorf("secret %s: %w", e.id, err)
			}
			if err != nil {
				return nil, err
			}
			if !ok {
				todo = append(todo, e)
			}
		}
		if len(todo) == 0 {
			s.logf("every secret of %s has a value; name one to replace it", s.env.Environment)
		}
	}
	var stored []string
	for _, e := range todo {
		var err error
		if e.secret != nil {
			err = promptStackSecret(ctx, s, o.Prompter, e.secret)
		} else {
			err = promptSecret(ctx, s, o.Prompter, e.id, e.prompt)
		}
		if err != nil {
			return stored, err
		}
		stored = append(stored, e.id)
	}
	return stored, nil
}
