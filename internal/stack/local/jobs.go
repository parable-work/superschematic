package local

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The jobs of a local environment (docs/stack-model.md, section 8.7, D52).
// A rollout step builds each Go job's entrypoint module with go build, as
// it builds a server's, runs a TypeScript job's main.ts on Bun after
// installing the output root's workspace, as it runs a server's, and
// builds a Rust job's crate with cargo into the environment's Cargo target
// directory, as it builds a Rust server's (D65). While stack dev waits on
// the environment, each job with a schedule runs on it, in its time zone:
// never two runs of one job at once, each line of a run's output with the
// job's name in front, a run stopped at the job's timeout and run again up
// to its retries when it fails. A run's end, success or failure, is logged
// and never stops the environment. A job that runs on every deploy (D52,
// amended) also runs once in the deploy order's jobs step, after the last
// rollout wave, before stack dev waits. RunJob runs one job once, for stack
// run, against the environment stack dev runs.
//
// A lock file per job in the environment's state directory keeps a run
// stack run starts and one stack dev's schedule starts apart: the schedule
// skips its run while stack run's goes on, and stack run refuses to start
// while the schedule's does.

// JobsDir is the directory, in a local environment's state directory, that
// holds each job's lock file.
const JobsDir = "jobs"

// builtJob is a job a rollout built: the command that runs it, a Go or
// Rust job's binary or Bun with main.ts, its module directory and its
// whole environment.
type builtJob struct {
	job     *Job
	binary  string
	args    []string
	module  string
	env     []string
	workerd bool
	req     registry.ProvisionRequest
	prog    *Program

	// fingerprint is what the job runs, and pinned the copy of its binary
	// it runs from, which Watch keeps (reload.go).
	fingerprint string
	pinned      string
}

// What started a job's run (JobRun.Trigger).
const (
	// JobTriggerSchedule is a run the job's schedule started.
	JobTriggerSchedule = "schedule"
	// JobTriggerStart is the run of a job that runs on every deploy, after
	// the rollout (D52, amended).
	JobTriggerStart = "start"
	// JobTriggerDemand is a run RunJob started: stack run's, or the
	// console's (#700).
	JobTriggerDemand = "demand"
)

// What became of a job's run (JobRun.Outcome).
const (
	JobRunning   = "running"
	JobSucceeded = "succeeded"
	JobFailed    = "failed"
)

// JobRun is one run of a job this provisioner started, its tries and
// retries together: what the stack's console shows of a job's runs
// (#700). A run stack run starts in another process is that process's.
type JobRun struct {
	Job     string `json:"job"`
	Trigger string `json:"trigger"`
	Outcome string `json:"outcome"`

	// StartedAt and FinishedAt are RFC 3339 in UTC; FinishedAt is empty
	// while the run goes on.
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt,omitempty"`

	// Tries is how many tries the run has started, one and one more per
	// retry.
	Tries int `json:"tries"`

	// Error is why a failed run failed: its last try's error, or why no
	// try started.
	Error string `json:"error,omitempty"`
}

// keptJobRuns is how many runs of each job JobRuns keeps.
const keptJobRuns = 50

// startRun records a run of the job of the environment that begins now.
func (p *Provisioner) startRun(req registry.ProvisionRequest, job, trigger string) *JobRun {
	run := &JobRun{Job: job, Trigger: trigger, Outcome: JobRunning, StartedAt: p.clock().Now().UTC().Format(time.RFC3339)}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.runs == nil {
		p.runs = map[string]map[string][]*JobRun{}
	}
	k := key(req.Environment)
	if p.runs[k] == nil {
		p.runs[k] = map[string][]*JobRun{}
	}
	runs := append(p.runs[k][job], run)
	if len(runs) > keptJobRuns {
		runs = runs[len(runs)-keptJobRuns:]
	}
	p.runs[k][job] = runs
	return run
}

// tryRun counts a try of run.
func (p *Provisioner) tryRun(run *JobRun) {
	if run == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	run.Tries++
}

// endRun records the end of run, which failed with err, or succeeded.
func (p *Provisioner) endRun(run *JobRun, err error) {
	if run == nil {
		return
	}
	finished := p.clock().Now().UTC().Format(time.RFC3339)
	p.mu.Lock()
	defer p.mu.Unlock()
	run.FinishedAt = finished
	if err != nil {
		run.Outcome, run.Error = JobFailed, err.Error()
		return
	}
	run.Outcome = JobSucceeded
}

// JobRuns returns the runs of the job of the environment this provisioner
// started, the latest first, up to the last keptJobRuns: the runs of its
// schedule, of the environment's start and those RunJob started. The
// stack's console shows them (#700).
func (p *Provisioner) JobRuns(req registry.ProvisionRequest, job string) []JobRun {
	p.mu.Lock()
	defer p.mu.Unlock()
	runs := p.runs[key(req.Environment)][job]
	out := make([]JobRun, 0, len(runs))
	for i := len(runs) - 1; i >= 0; i-- {
		out = append(out, *runs[i])
	}
	return out
}

// Clock is the time a schedule reads; the provisioner takes the system's
// unless one is set, and its tests take a fake.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time                         { return time.Now() }
func (systemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

func (p *Provisioner) clock() Clock {
	if p.Clock == nil {
		return systemClock{}
	}
	return p.Clock
}

// jobEnviron resolves a job's env: the variables it inherits and each of
// its entries, with the environment's secrets, the run's parameters and
// the outputs, key pairs included.
func (p *Provisioner) jobEnviron(req registry.ProvisionRequest, prog *Program, j *Job) ([]string, error) {
	secrets, err := p.secretsFor(req, [][]EnvVar{j.Env})
	if err != nil {
		return nil, err
	}
	outputs, err := p.runOutputs(req, prog)
	if err != nil {
		return nil, err
	}
	env, err := processEnviron(j.Env, secrets, req.Parameters, outputs)
	if err != nil {
		return nil, fmt.Errorf("local: job %s: %w", j.Deployable, err)
	}
	return env, nil
}

// buildJob builds a Go job's entrypoint module into the program's bin
// directory, installs the output root's Bun workspace for a TypeScript
// one, or builds a Rust one's crate into the program's Cargo target
// directory, and returns the job with its command and its environment. A
// Rust job's binary is the one its Cargo.toml names, which no other Rust
// deployable of the environment may name too (rustBinaries).
func (p *Provisioner) buildJob(ctx context.Context, req registry.ProvisionRequest, prog *Program, j *Job) (*builtJob, error) {
	if req.OutputRoot == "" {
		return nil, errors.New("local: the request names no output root, where the build wrote each job's entrypoint module")
	}
	module := filepath.Join(req.OutputRoot, filepath.FromSlash(j.Module))
	if info, err := os.Stat(module); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("local: job %s: no entrypoint module at %s; the stack's build writes it (docs/stack-model.md, section 8.7)", j.Deployable, module)
	}
	env, err := p.jobEnviron(req, prog, j)
	if err != nil {
		return nil, err
	}
	b, err := p.compileJob(ctx, req, prog, j, module)
	if err != nil {
		return nil, err
	}
	b.env = env
	return b, nil
}

// compileJob is buildJob's build of the job whose entrypoint module is at
// module, its environment left out.
func (p *Provisioner) compileJob(ctx context.Context, req registry.ProvisionRequest, prog *Program, j *Job, module string) (*builtJob, error) {
	if j.Language == LanguageTypeScript {
		rt, err := p.effectiveRuntime(req.Environment)
		if err != nil {
			return nil, err
		}
		if rt == RuntimeWorkerd {
			if err := p.registerWorkerdJob(ctx, req, prog, j); err != nil {
				return nil, err
			}
			return &builtJob{job: j, module: module, workerd: true, req: req, prog: prog}, nil
		}
		bun, err := p.lookPath("bun")
		if err != nil {
			return nil, err
		}
		if err := p.InstallWorkspace(ctx, req.OutputRoot, bun); err != nil {
			return nil, err
		}
		return &builtJob{job: j, binary: bun, args: []string{TypeScriptEntrypoint}, module: module}, nil
	}
	if j.Language == LanguageRust {
		cargo, err := p.lookPath("cargo")
		if err != nil {
			return nil, err
		}
		binaries, err := rustBinaries(req.OutputRoot, prog)
		if err != nil {
			return nil, err
		}
		binary, err := p.buildRust(ctx, req, j.crate(), cargo, binaries[j.ID])
		if err != nil {
			return nil, err
		}
		return &builtJob{job: j, binary: binary, module: module}, nil
	}
	binary, err := filepath.Abs(filepath.Join(req.Dir, filepath.FromSlash(j.Binary)))
	if err != nil {
		return nil, err
	}
	goTool, err := p.lookPath("go")
	if err != nil {
		return nil, err
	}
	p.printf("build %s: go build %s", j.Deployable, j.Module)
	if err := p.runBuild(ctx, Command{Path: goTool, Args: []string{"build", "-o", binary, "."}, Dir: module}, p.goBuildEnv(req)); err != nil {
		return nil, fmt.Errorf("local: build job %s: %w", j.Deployable, err)
	}
	return &builtJob{job: j, binary: binary, module: module}, nil
}

// buildJobs builds each job a rollout step rolls out, and keeps them for
// Wait to run on their schedules. A job's schedule is printed, or that it
// runs only on demand.
func (p *Provisioner) buildJobs(ctx context.Context, req registry.ProvisionRequest, prog *Program, jobs []*Job) error {
	k := key(req.Environment)
	for _, j := range jobs {
		b, err := p.buildJob(ctx, req, prog, j)
		if err != nil {
			return err
		}
		if p.Watch {
			if b.fingerprint, err = p.jobFingerprint(req, b); err != nil {
				return err
			}
			// Those of an earlier run of the environment.
			if err := os.RemoveAll(filepath.Join(req.Dir, pinnedDir, j.Deployable)); err != nil {
				return err
			}
			if err := p.pinJob(req, b); err != nil {
				return err
			}
		}
		p.keepJob(k, b)
		if runsOnDeploy(req.Environment, j) {
			p.printf("job %s runs once the environment is up, as on every deploy", j.Deployable)
		}
		if j.Schedule == "" {
			p.printf("job %s runs only on demand: superschematic stack run %s %s", j.Deployable, req.Environment.Environment, j.Deployable)
			continue
		}
		p.printf("job %s runs on %s (%s)", j.Deployable, j.Schedule, j.TimeZone)
	}
	return nil
}

// keepJob keeps b as the build of its job in the environment k names, in
// place of an earlier one.
func (p *Provisioner) keepJob(k string, b *builtJob) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.jobs == nil {
		p.jobs = map[string][]*builtJob{}
	}
	p.jobs[k] = append(slices.DeleteFunc(slices.Clone(p.jobs[k]), func(other *builtJob) bool { return other.job.ID == b.job.ID }), b)
}

// runsOnDeploy reports whether the job runs once on every deploy (D52,
// amended).
func runsOnDeploy(env *ir.ResolvedEnvironment, j *Job) bool {
	d := env.Deployable(j.Deployable)
	return d != nil && d.Job != nil && d.Job.OnDeploy
}

// scheduleJobs runs each built job of the environment with a schedule on
// it until ctx ends, then stops the runs going and returns.
func (p *Provisioner) scheduleJobs(ctx context.Context, req registry.ProvisionRequest) {
	p.mu.Lock()
	jobs := slices.Clone(p.jobs[key(req.Environment)])
	p.mu.Unlock()
	var wg sync.WaitGroup
	for _, b := range jobs {
		if b.job.Schedule == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.schedule(ctx, req, b)
		}()
	}
	wg.Wait()
}

// schedule runs one job on its schedule until ctx ends. A run that comes
// due while the job's previous one goes on, from the schedule or from
// stack run, is skipped. When ctx ends, the run going on is stopped.
func (p *Provisioner) schedule(ctx context.Context, req registry.ProvisionRequest, b *builtJob) {
	j := b.job
	loc, err := time.LoadLocation(j.TimeZone)
	if err == nil {
		var sched interface{ Next(time.Time) time.Time }
		if sched, err = registry.ParseSchedule(j.Schedule, loc); err == nil {
			p.runSchedule(ctx, req, b, sched.Next)
			return
		}
	}
	p.printf("job %s: no schedule runs: %v", j.Deployable, err)
}

func (p *Provisioner) runSchedule(ctx context.Context, req registry.ProvisionRequest, b *builtJob, next func(time.Time) time.Time) {
	j := b.job
	clock := p.clock()
	var running chan struct{}
	runCtx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		if running != nil {
			<-running
		}
	}()
	for {
		now := clock.Now()
		due := next(now)
		select {
		case <-ctx.Done():
			return
		case <-clock.After(due.Sub(now)):
		}
		if running != nil {
			select {
			case <-running:
				running = nil
			default:
				p.printf("job %s: skipped the run due at %s: the previous run goes on", j.Deployable, due.Format(time.RFC3339))
				continue
			}
		}
		lock, held, err := p.lockJob(req, j)
		if err != nil {
			p.printf("job %s: skipped the run due at %s: %v", j.Deployable, due.Format(time.RFC3339), err)
			continue
		}
		if held {
			p.printf("job %s: skipped the run due at %s: a run of it goes on, from stack run", j.Deployable, due.Format(time.RFC3339))
			continue
		}
		done := make(chan struct{})
		running = done
		go func() {
			defer close(done)
			defer unlock(lock)
			run := p.startRun(req, j.Deployable, JobTriggerSchedule)
			p.endRun(run, p.runJob(runCtx, b, fmt.Sprintf("the run due at %s", due.Format(time.RFC3339)), run))
		}()
	}
}

// lockJob takes the job's lock file in the environment's state directory.
// held reports that another process holds it; then lock is nil. With no
// state directory there is nothing to lock, and lock is nil too.
func (p *Provisioner) lockJob(req registry.ProvisionRequest, j *Job) (lock *os.File, held bool, err error) {
	dir, err := stateDirOf(req.Backend)
	if err != nil {
		return nil, false, nil
	}
	if err := os.MkdirAll(filepath.Join(dir, JobsDir), 0o700); err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(filepath.Join(dir, JobsDir, j.Deployable+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	ok, err := tryLock(f)
	if err != nil || !ok {
		_ = f.Close()
		return nil, !ok && err == nil, err
	}
	return f, false, nil
}

func unlock(f *os.File) {
	if f != nil {
		_ = f.Close()
	}
}

// runJob runs a built job until it succeeds or its tries run out: one,
// and one more per retry. A try that outlives the job's timeout is
// stopped, SIGTERM first, and fails. Each line of a try's output is
// printed with the job's name in front, and each try's end is printed. It
// returns the last try's error, or nil when one succeeded. When ctx ends,
// the try going on is stopped and no other starts. Each try is counted on
// run, which the caller started and ends.
func (p *Provisioner) runJob(ctx context.Context, b *builtJob, what string, run *JobRun) error {
	j := b.job
	tries := j.Retries + 1
	var err error
	for try := 1; try <= tries; try++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		label := what
		if tries > 1 {
			label = fmt.Sprintf("%s, try %d of %d", what, try, tries)
		}
		p.printf("job %s: start %s", j.Deployable, label)
		p.tryRun(run)
		started := p.clock().Now()
		err = p.runOnce(ctx, b)
		took := p.clock().Now().Sub(started).Round(time.Millisecond)
		if err == nil {
			p.printf("job %s: %s succeeded in %s", j.Deployable, label, took)
			return nil
		}
		p.printf("job %s: %s failed after %s: %v", j.Deployable, label, took, err)
	}
	return err
}

// runOnce runs the job's binary once with its environment, or invokes its
// scheduled.ts entrypoint under local workerd.
func (p *Provisioner) runOnce(ctx context.Context, b *builtJob) error {
	j := b.job
	if b.workerd {
		timeout := time.Duration(j.TimeoutSeconds) * time.Second
		runCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		err := p.runWorkerdJob(runCtx, b.req, b.prog, j)
		if err != nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return fmt.Errorf("timed out after %s, the job's timeout", timeout)
		}
		return err
	}
	c := p.out()
	stdout, stderr := c.writer(j.Deployable), c.writer(j.Deployable)
	defer stdout.Flush()
	defer stderr.Flush()
	proc, err := p.runner().Start(Command{Path: b.binary, Args: b.args, Dir: b.module, Env: b.env, Stdout: stdout, Stderr: stderr})
	if err != nil {
		return fmt.Errorf("start: %w", err)
	}
	timeout := time.Duration(j.TimeoutSeconds) * time.Second
	select {
	case <-proc.Done():
		return proc.Err()
	case <-ctx.Done():
		if err := proc.Stop(p.stopTimeout()); err != nil {
			return err
		}
		return fmt.Errorf("stopped: %w", ctx.Err())
	case <-p.clock().After(timeout):
		if err := proc.Stop(p.stopTimeout()); err != nil {
			return err
		}
		return fmt.Errorf("timed out after %s, the job's timeout", timeout)
	}
}

// runDeployJobs runs each job named, a job that runs on every deploy (D52,
// amended), once, as the deploy order's jobs step: after the last rollout
// wave, which built it, so every server runs, and before the environment
// is handed to Wait. It waits for each run, its retries included. A run
// that fails is logged, as a scheduled run's is, and stops nothing: a
// job's run never stops the environment. A job whose run from stack run
// goes on is skipped. When ctx ends, the run going on is stopped.
func (p *Provisioner) runDeployJobs(ctx context.Context, req registry.ProvisionRequest, jobs []string) error {
	for _, name := range jobs {
		b := p.builtJob(req, name)
		if b == nil {
			return fmt.Errorf("local: job %s runs on each start of the environment, but no rollout step built it", name)
		}
		if err := p.runDeployJob(ctx, req, b); err != nil {
			return err
		}
	}
	return nil
}

// runDeployJob is runDeployJobs's run of one job.
func (p *Provisioner) runDeployJob(ctx context.Context, req registry.ProvisionRequest, b *builtJob) error {
	name := b.job.Deployable
	lock, held, err := p.lockJob(req, b.job)
	if err != nil {
		return err
	}
	if held {
		p.printf("job %s: skipped the run after the rollout: a run of it goes on, from stack run", name)
		return nil
	}
	run := p.startRun(req, name, JobTriggerStart)
	err = p.runJob(ctx, b, "the run after the rollout", run)
	p.endRun(run, err)
	unlock(lock)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		p.printf("job %s: the run after the rollout failed; the environment runs on: %v", name, err)
	}
	return nil
}

// builtJob returns the job of the environment a rollout built whose
// deployable is name, or nil.
func (p *Provisioner) builtJob(req registry.ProvisionRequest, name string) *builtJob {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, b := range p.jobs[key(req.Environment)] {
		if b.job.Deployable == name {
			return b
		}
	}
	return nil
}

// RunJob runs a job of the environment once, as `superschematic stack run`
// does locally (D52): against the environment stack dev runs, whose
// program, keys and secrets it reads. It refuses an environment whose
// Postgres container or servers do not answer, since the job would reach
// nothing, and a job whose run from stack dev's schedule goes on. It
// builds the job's entrypoint module, as the rollout did, runs it with its
// timeout and retries, and returns its error. JobRuns lists the run.
func (p *Provisioner) RunJob(ctx context.Context, req registry.ProvisionRequest, job string) error {
	return p.RunJobFor(ctx, req, job, "stack run")
}

// RunJobFor is RunJob for asker, who asked for the run, as its lines name
// them: stack run, or the console (#700), which runs a job from inside
// stack dev with the provisioner stack dev runs the environment with.
func (p *Provisioner) RunJobFor(ctx context.Context, req registry.ProvisionRequest, job, asker string) error {
	prog, err := p.program(req)
	if err != nil {
		return fmt.Errorf("%w (a job runs on demand against the program stack dev rendered from the last build: start the environment with superschematic stack dev)", err)
	}
	j := prog.JobOf(job)
	if j == nil {
		var names []string
		for _, other := range prog.Jobs {
			names = append(names, other.Deployable)
		}
		if len(names) == 0 {
			return fmt.Errorf("local: environment %s has no job %s: it has none", req.Environment.Environment, job)
		}
		return fmt.Errorf("local: environment %s has no job %s (its jobs: %s)", req.Environment.Environment, job, strings.Join(names, ", "))
	}
	run := p.startRun(req, j.Deployable, JobTriggerDemand)
	err = p.runOnDemand(ctx, req, prog, j, run, asker)
	p.endRun(run, err)
	return err
}

// runOnDemand is RunJob's run of job j of prog, which asker asked for,
// counted on run.
func (p *Provisioner) runOnDemand(ctx context.Context, req registry.ProvisionRequest, prog *Program, j *Job, run *JobRun, asker string) error {
	rt, err := p.effectiveRuntime(req.Environment)
	if err != nil {
		return err
	}
	if err := p.checkRunning(ctx, req.Environment, rt, prog); err != nil {
		return fmt.Errorf("local: environment %s is not running: %w; start it with superschematic stack dev, then run the job from another terminal", req.Environment.Environment, err)
	}
	lock, held, err := p.lockJob(req, j)
	if err != nil {
		return err
	}
	if held {
		return fmt.Errorf("local: a run of job %s goes on, from stack dev's schedule; run it again once that run ends", j.Deployable)
	}
	defer unlock(lock)
	var b *builtJob
	if j.Language == LanguageTypeScript && rt == RuntimeWorkerd {
		b = &builtJob{job: j, workerd: true, req: req, prog: prog}
	} else {
		var err error
		b, err = p.buildOnDemand(ctx, req, prog, j)
		if err != nil {
			return err
		}
	}
	if err := p.runJob(ctx, b, "the run "+asker+" asked for", run); err != nil {
		return fmt.Errorf("local: job %s failed: %w", j.Deployable, err)
	}
	return nil
}

// buildOnDemand is buildJob for a run asked for. With Watch it waits for
// the build a Reload runs, which writes the same files.
func (p *Provisioner) buildOnDemand(ctx context.Context, req registry.ProvisionRequest, prog *Program, j *Job) (*builtJob, error) {
	if p.Watch {
		p.building.Lock()
		defer p.building.Unlock()
	}
	return p.buildJob(ctx, req, prog, j)
}

// checkRunning reports what of the program does not answer: a container,
// Postgres's or the storage emulator's, that is not running or not ready,
// or a server that does not answer its readiness path, or an app that
// does not accept a connection on its port, which it dials alone (D78). A
// worker has no port to ask (D53), and a job does not need one, so it is
// not asked.
func (p *Provisioner) checkRunning(ctx context.Context, env *ir.ResolvedEnvironment, rt string, prog *Program) error {
	var activeContainers []*Container
	for _, c := range prog.Containers {
		if !skipContainer(env, rt, c.ID) {
			activeContainers = append(activeContainers, c)
		}
	}
	if len(activeContainers) > 0 {
		docker, err := p.lookPath("docker")
		if err != nil {
			return err
		}
		for _, c := range activeContainers {
			state, err := p.inspect(ctx, docker, c)
			if err != nil {
				return err
			}
			if !state.running || p.containerReady(ctx, docker, c) != nil {
				return fmt.Errorf("its container %s does not run", c.Name)
			}
		}
	}
	for _, s := range prog.Servers {
		if s.URL == "" {
			continue
		}
		if s.Readiness == ReadinessListening {
			if !p.runner().Listens(s.Port) {
				return fmt.Errorf("%s %s does not listen at %s", s.what(), s.Deployable, s.URL)
			}
			continue
		}
		if code, err := p.runner().Get(ctx, s.URL+s.Readiness); err != nil || code != 200 {
			return fmt.Errorf("%s %s does not answer %s", s.what(), s.Deployable, s.URL+s.Readiness)
		}
	}
	return nil
}
