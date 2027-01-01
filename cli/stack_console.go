package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/parable-work/superschematic/internal/console"
	"github.com/parable-work/superschematic/internal/stack"
	"github.com/parable-work/superschematic/internal/stack/local"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// `superschematic stack dev` serves the console over the environment it
// runs (#700), on --console-port or a port derived for the checkout
// (local.ConsolePort), unless --console-port is 0: its pages and their
// API. It shows what
// the environment places, read from the environment the build resolved;
// what its databases hold, read with the migration runner, as stack queue
// reads a queue: each database's migration status, each table's rows, a
// masked column's masked, and each queue's messages; each job's runs; and
// each process's output and the lines of a trace. What it changes is what
// the command line may: a queue's retry and drop, with stack queue's
// document, and a job's run, with stack run's. It answers on loopback
// alone. Over an environment that builds as one binary (D116) it reads and
// changes the binary's SQLite files (local.SQLiteFiles) and runs no job.
// Over an environment on the workerd target it reads the SQLite files
// workerd keeps for each D1 database (workerdConsoleLive) and changes
// nothing.

// The local provisioner's reads and runs the console makes
// (local.Provisioner's MigrationStatus, Read, Queue, RunJobFor and
// JobRuns).
type (
	localMigrationStatus interface {
		MigrationStatus(ctx context.Context, req registry.ProvisionRequest, service string) ([]byte, error)
	}
	localReader interface {
		Read(ctx context.Context, req registry.ProvisionRequest, service string, document []byte) ([]byte, error)
	}
	localConsoleJobs interface {
		RunJobFor(ctx context.Context, req registry.ProvisionRequest, job, asker string) error
		JobRuns(req registry.ProvisionRequest, job string) []local.JobRun
	}
)

// consoleLive reads and runs on the environment stack dev runs, with the
// provisioner that runs it.
type consoleLive struct {
	prov registry.Provisioner
	req  registry.ProvisionRequest
}

func (l consoleLive) MigrationStatus(ctx context.Context, service string) ([]byte, error) {
	if p, ok := l.prov.(localMigrationStatus); ok {
		return p.MigrationStatus(ctx, l.req, service)
	}
	return nil, fmt.Errorf("provisioner %s reads no migration status", l.req.Environment.Provisioner)
}

func (l consoleLive) Read(ctx context.Context, service string, document []byte) ([]byte, error) {
	if p, ok := l.prov.(localReader); ok {
		return p.Read(ctx, l.req, service, document)
	}
	return nil, fmt.Errorf("provisioner %s reads no rows", l.req.Environment.Provisioner)
}

func (l consoleLive) Queue(ctx context.Context, service string, document []byte) ([]byte, error) {
	if p, ok := l.prov.(localQueueRunner); ok {
		return p.Queue(ctx, l.req, service, document)
	}
	return nil, fmt.Errorf("provisioner %s runs no queue operation", l.req.Environment.Provisioner)
}

func (l consoleLive) RunJob(ctx context.Context, job string) error {
	if p, ok := l.prov.(localConsoleJobs); ok {
		return p.RunJobFor(ctx, l.req, job, "the console")
	}
	return fmt.Errorf("provisioner %s runs no job on demand", l.req.Environment.Provisioner)
}

func (l consoleLive) JobRuns(job string) []console.JobRun {
	p, ok := l.prov.(localConsoleJobs)
	if !ok {
		return nil
	}
	runs := p.JobRuns(l.req, job)
	out := make([]console.JobRun, len(runs))
	for i, r := range runs {
		out[i] = console.JobRun{Job: r.Job, Trigger: r.Trigger, Outcome: r.Outcome, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt, Tries: r.Tries, Error: r.Error}
	}
	return out
}

// consoleShutdownTimeout bounds the wait for the console's requests to
// finish once stack dev stops.
const consoleShutdownTimeout = 5 * time.Second

// serveConsole serves the console over env on 127.0.0.1:port until ctx is
// done or the console it returns is stopped: the DB services of hosted describe
// its databases, live reads what they hold now and runs what the console
// changes (consoleLive over a local environment, local.SQLiteFiles over one
// binary's), and output holds each process's lines; nil keeps none.
func serveConsole(ctx context.Context, out io.Writer, port int, env *ir.ResolvedEnvironment, hosted map[string]console.Service, live console.Live, output *console.OutputLog) (*servedConsole, error) {
	c := &servedConsole{}
	described, err := c.show(ctx, env, hosted, live, output)
	if err != nil {
		return nil, err
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", addr, err)
	}
	server := &http.Server{
		Handler:           c,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			_, _ = fmt.Fprintf(out, "console: %v\n", err)
		}
	}()
	writes := consoleWrites(described, live)
	_, _ = fmt.Fprintf(out, "\nConsole: http://%s/ (its API under /api/; %s)\n", addr, writes)
	c.stop = func() {
		sctx, cancel := context.WithTimeout(context.Background(), consoleShutdownTimeout)
		defer cancel()
		_ = server.Shutdown(sctx)
		<-done
	}
	return c, nil
}

// servedConsole is a console stack dev serves.
type servedConsole struct {
	handler atomic.Pointer[http.Handler]
	stop    func()
}

// show has the console serve env from its next request on, in place of the
// environment it serves, with serveConsole's hosted, live and output: what
// stack dev --watch does once it reloaded the environment.
func (c *servedConsole) show(ctx context.Context, env *ir.ResolvedEnvironment, hosted map[string]console.Service, live console.Live, output *console.OutputLog) (*console.Environment, error) {
	described, err := console.Describe(env, hosted)
	if err != nil {
		return nil, err
	}
	// A console whose live source changes nothing, as over a workerd
	// environment's D1 files, only reads, and its pages offer no write.
	_, queues := live.(console.QueueRunner)
	_, jobs := live.(console.JobRunner)
	if !queues && !jobs {
		described.Writes = false
	}
	handler := console.Serve(console.Config{
		Environment: described,
		Services:    hosted,
		Live:        live,
		Output:      output,
		Context:     ctx,
	})
	c.handler.Store(&handler)
	return described, nil
}

func (c *servedConsole) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	(*c.handler.Load()).ServeHTTP(w, r)
}

// consoleWrites says what the console changes over the environment
// described, with live: what the command line may, as far as live runs it.
func consoleWrites(described *console.Environment, live console.Live) string {
	switch {
	case !described.Writes && described.Production:
		return "it changes nothing in a production environment"
	case !described.Writes:
		return "it changes nothing"
	}
	_, queues := live.(console.QueueRunner)
	_, jobs := live.(console.JobRunner)
	switch {
	case queues && jobs:
		return "it retries and drops a queue's dead messages and runs a job"
	case queues:
		return "it retries and drops a queue's dead messages, and runs no job"
	case jobs:
		return "it runs a job"
	}
	return "it changes nothing"
}

// startConsole serves the console as serveConsole does and returns its
// stop. The console is not the environment: when it cannot start, as when
// another process holds its port, stack dev says so and the environment
// runs on without it (#700).
func startConsole(ctx context.Context, out io.Writer, port int, env *ir.ResolvedEnvironment, hosted map[string]console.Service, live console.Live, output *console.OutputLog) func() {
	return startWatchedConsole(ctx, out, port, env, hosted, live, output).stop
}

// startWatchedConsole is startConsole, returning the console, which show
// has serve the environment's next version.
func startWatchedConsole(ctx context.Context, out io.Writer, port int, env *ir.ResolvedEnvironment, hosted map[string]console.Service, live console.Live, output *console.OutputLog) *servedConsole {
	served, err := serveConsole(ctx, out, port, env, hosted, live, output)
	if err != nil {
		_, _ = fmt.Fprintf(out, "\nConsole: not served (%v); the environment runs without it. --console-port <port> serves it on another port, and --console-port 0 serves none\n", err)
		return &servedConsole{stop: func() {}}
	}
	return served
}

// consolePort returns the port stack dev serves the console on: the
// --console-port given, where 0 serves none, or the port derived for the
// checkout of schemasRoot (local.ConsolePort).
func consolePort(flags *stackDevFlags, schemasRoot string, env *ir.ResolvedEnvironment) (int, error) {
	if flags.consoleSet {
		return flags.consolePort, nil
	}
	root, err := stack.CanonicalSchemasRoot(schemasRoot)
	if err != nil {
		return 0, err
	}
	return local.ConsolePort(root, env.Stack, env.Environment), nil
}
