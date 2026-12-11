package console

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/parable-work/superschematic/internal/queueops"
)

// Live reads what a running environment's databases hold now. Under stack
// dev it is the local provisioner's, which runs the migration runner
// against the databases stack dev runs.
type Live interface {
	// MigrationStatus returns what `superschematic-migrate status --json`
	// prints for the DB service on its database.
	MigrationStatus(ctx context.Context, service string) ([]byte, error)
}

// Reader is a Live that reads rows: it runs a read document on the DB
// service's database and returns what `superschematic-migrate read`
// prints.
type Reader interface {
	Read(ctx context.Context, service string, document []byte) ([]byte, error)
}

// QueueRunner is a Live that runs a queue document (internal/queueops) on
// the DB service's database, as `superschematic stack queue` does, and
// returns what `superschematic-migrate queue` prints.
type QueueRunner interface {
	Queue(ctx context.Context, service string, document []byte) ([]byte, error)
}

// JobRunner is a Live that runs a job once, as `superschematic stack run`
// does, and lists the runs of a job it started.
type JobRunner interface {
	// RunJob runs the job once and returns when its run ends.
	RunJob(ctx context.Context, job string) error
	// JobRuns lists the job's runs, the latest first.
	JobRuns(job string) []JobRun
}

// JobRun is one run of a job: its trigger (schedule, start or demand), its
// outcome (running, succeeded or failed), when it started and finished,
// how many tries it started, and why it failed.
type JobRun struct {
	Job        string `json:"job"`
	Trigger    string `json:"trigger"`
	Outcome    string `json:"outcome"`
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt,omitempty"`
	Tries      int    `json:"tries"`
	Error      string `json:"error,omitempty"`
}

// JobRunning is a run's outcome while it goes on.
const JobRunning = "running"

// MigrationStatus is a DB service's migration status, as the migration
// runner reports it (runtime/migrate/README.md, "status").
type MigrationStatus struct {
	Version  int    `json:"version"`
	Service  string `json:"service"`
	Recorded bool   `json:"recorded"`
	Dialect  string `json:"dialect,omitempty"`

	// ModelHash is the applied model's hash; empty while none is applied.
	ModelHash string `json:"modelHash,omitempty"`

	// PlanHash is the plan in progress, and PlanPhase its phase once its
	// expand steps are done: "expand" or "expanded".
	PlanHash  string `json:"planHash,omitempty"`
	PlanPhase string `json:"planPhase,omitempty"`

	UpdatedAt string `json:"updatedAt,omitempty"`

	// Steps are the logged steps of the plan in progress.
	Steps []MigrationStep `json:"steps,omitempty"`
}

// MigrationStep is one logged step of a plan in progress.
type MigrationStep struct {
	Step       int    `json:"step"`
	Phase      string `json:"phase"`
	Subject    string `json:"subject"`
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt,omitempty"`
}

// Migrations is a database's migration status, each DB service's.
type Migrations struct {
	Version  int                `json:"version"`
	Database string             `json:"database"`
	Services []ServiceMigration `json:"services"`
}

// ServiceMigration is the migration status of one DB service on its
// database.
type ServiceMigration struct {
	Service string `json:"service"`

	// Model is the hash of the model the build migrates the database to.
	Model string `json:"model"`

	// Current is true when the applied model is Model and no plan is in
	// progress.
	Current bool `json:"current"`

	// Status is what the runner reports; Error says why it could not be
	// read, in its place.
	Status *MigrationStatus `json:"status,omitempty"`
	Error  string           `json:"error,omitempty"`
}

// Error is the body of every answer that is not a 200 or a 202.
type Error struct {
	Error string `json:"error"`
}

// Config is what a console serves.
type Config struct {
	// Environment is what it shows of the environment (Describe).
	Environment *Environment

	// Services are the DB services its databases host, by name, whose
	// schemas a queue's retry and drop read. Nil serves no retry or drop.
	Services map[string]Service

	// Live reads the running databases, and, when it is a Reader, a
	// QueueRunner or a JobRunner, their rows, their queues and the jobs.
	Live Live

	// Output keeps each process's output; nil serves none.
	Output *OutputLog

	// Context bounds the work a request starts and does not wait for: a
	// job's run. Nil is context.Background.
	Context context.Context
}

// WriteHeader is the header a request that changes something carries, with
// the value WriteHeaderValue: a page of another origin cannot send it
// without the console's leave, which the console never gives, so it cannot
// retry, drop or run anything through a visitor's browser.
const (
	WriteHeader      = "X-Superschematic-Console"
	WriteHeaderValue = "write"
)

// Handler serves the console's API over env, with live reading what its
// databases hold, and no writes: Serve with a Config serves the rest.
func Handler(env *Environment, live Live) http.Handler {
	return Serve(Config{Environment: env, Live: live})
}

// writeRoutes are the paths a POST may name: a queue's retry and drop, and
// a job's run.
var writeRoutes = regexp.MustCompile(`^/api/(queues/[^/]+/[^/]+/(retry|drop)|jobs/[^/]+/run)$`)

// Serve serves the console: its pages, and its API over cfg's environment.
// It answers only a request addressed to a loopback host, so a page of
// another origin cannot reach it through a name it rebinds to this
// machine. It reads with GET; the few writes, the command line's, are a
// POST that carries WriteHeader, refused in an environment whose Writes
// is false.
//
//	GET  /api/environment                                        the Environment
//	GET  /api/deployables[/{name}]                               its deployables
//	GET  /api/databases[/{name}]                                 its databases and their tables
//	GET  /api/databases/{name}/migrations                        each DB service's migration status
//	GET  /api/databases/{name}/services/{service}/tables/{table}/rows   a page of a table's rows
//	GET  /api/queues                                             its queues
//	GET  /api/queues/{service}/{queue}                           a queue's messages in each state
//	GET  /api/queues/{service}/{queue}/messages?state=           a page of its messages in a state
//	POST /api/queues/{service}/{queue}/retry|drop                retry or drop dead messages
//	GET  /api/jobs                                               its jobs
//	GET  /api/jobs/{name}/runs                                   a job's runs
//	POST /api/jobs/{name}/run                                    run a job once
//	GET  /api/processes                                          the processes stack dev runs
//	GET  /api/processes/{name}/output                            a process's output
//	GET  /api/traces[/{id}]                                      the traces the output names, and a trace's lines
//	GET  /                                                       the pages
func Serve(cfg Config) http.Handler {
	s := &server{cfg: cfg, running: map[string]bool{}}
	if s.cfg.Context == nil {
		s.cfg.Context = context.Background()
	}
	env := cfg.Environment
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/environment", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, env)
	})
	mux.HandleFunc("GET /api/deployables", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, env.Deployables)
	})
	mux.HandleFunc("GET /api/deployables/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		for _, d := range env.Deployables {
			if d.Name == name {
				writeJSON(w, http.StatusOK, d)
				return
			}
		}
		writeError(w, http.StatusNotFound, "environment %s has no deployable %s", env.Environment, name)
	})
	mux.HandleFunc("GET /api/databases", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, env.Databases)
	})
	mux.HandleFunc("GET /api/databases/{name}", func(w http.ResponseWriter, r *http.Request) {
		if db, ok := database(w, env, r.PathValue("name")); ok {
			writeJSON(w, http.StatusOK, db)
		}
	})
	mux.HandleFunc("GET /api/databases/{name}/migrations", func(w http.ResponseWriter, r *http.Request) {
		db, ok := database(w, env, r.PathValue("name"))
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, migrations(r.Context(), cfg.Live, db))
	})
	mux.HandleFunc("GET /api/databases/{name}/services/{service}/tables/{table}/rows", s.rows)
	mux.HandleFunc("GET /api/queues", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, env.Queues)
	})
	mux.HandleFunc("GET /api/queues/{service}/{queue}", s.queueCounts)
	mux.HandleFunc("GET /api/queues/{service}/{queue}/messages", s.queueMessages)
	mux.HandleFunc("POST /api/queues/{service}/{queue}/retry", func(w http.ResponseWriter, r *http.Request) { s.queueWrite(w, r, queueops.Retry) })
	mux.HandleFunc("POST /api/queues/{service}/{queue}/drop", func(w http.ResponseWriter, r *http.Request) { s.queueWrite(w, r, queueops.Drop) })
	mux.HandleFunc("GET /api/jobs", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, env.Jobs)
	})
	mux.HandleFunc("GET /api/jobs/{name}/runs", s.jobRuns)
	mux.HandleFunc("POST /api/jobs/{name}/run", s.runJob)
	mux.HandleFunc("GET /api/processes", s.processes)
	mux.HandleFunc("GET /api/processes/{name}/output", s.processOutput)
	mux.HandleFunc("GET /api/traces", s.traces)
	mux.HandleFunc("GET /api/traces/{id}", s.trace)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "the console's API has no %s", r.URL.Path)
	})
	mux.Handle("/", site())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) {
			writeError(w, http.StatusForbidden, "the console answers a request to a loopback host, not to %q", r.Host)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		switch {
		case r.Method == http.MethodGet || r.Method == http.MethodHead:
		case r.Method == http.MethodPost && writeRoutes.MatchString(r.URL.Path):
			if err := checkWrite(r); err != nil {
				writeError(w, http.StatusForbidden, "%v", err)
				return
			}
			if !env.Writes {
				if env.Production {
					writeError(w, http.StatusForbidden, "environment %s is production: the console changes nothing in it", env.Environment)
				} else {
					writeError(w, http.StatusForbidden, "this console only reads environment %s: it changes nothing in it", env.Environment)
				}
				return
			}
		default:
			w.Header().Set("Allow", "GET, HEAD")
			writeError(w, http.StatusMethodNotAllowed, "the console's API reads, and writes only a queue's retry and drop and a job's run: %s %s is not one of its requests", r.Method, r.URL.Path)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// checkWrite refuses a write a page of another origin could have sent: one
// without WriteHeader, which no such page can send, and one whose Origin
// is not the console's own.
func checkWrite(r *http.Request) error {
	if r.Header.Get(WriteHeader) != WriteHeaderValue {
		return fmt.Errorf("a write to the console carries the header %s: %s", WriteHeader, WriteHeaderValue)
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host != r.Host || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("a write to the console comes from its own pages, not from %s", origin)
		}
	}
	return nil
}

// server is the state of a console's handler: the jobs whose run it
// started and that have not ended.
type server struct {
	cfg Config

	mu      sync.Mutex
	running map[string]bool
}

// database writes a 404 when env has no database named name.
func database(w http.ResponseWriter, env *Environment, name string) (Database, bool) {
	for _, db := range env.Databases {
		if db.Name == name {
			return db, true
		}
	}
	writeError(w, http.StatusNotFound, "environment %s has no database %s", env.Environment, name)
	return Database{}, false
}

// table finds a table of a DB service a database hosts, or writes a 404.
func (s *server) table(w http.ResponseWriter, r *http.Request) (Database, Table, bool) {
	db, ok := database(w, s.cfg.Environment, r.PathValue("name"))
	if !ok {
		return Database{}, Table{}, false
	}
	service, name := r.PathValue("service"), r.PathValue("table")
	for _, svc := range db.Services {
		if svc.Name != service {
			continue
		}
		for _, t := range svc.Tables {
			if t.Name == name {
				return db, t, true
			}
		}
		writeError(w, http.StatusNotFound, "%s has no table %s", service, name)
		return Database{}, Table{}, false
	}
	writeError(w, http.StatusNotFound, "database %s hosts no DB service %s", db.Name, service)
	return Database{}, Table{}, false
}

// reader is the Live source's Reader, or writes why there is none.
func (s *server) reader(w http.ResponseWriter) (Reader, bool) {
	if reader, ok := s.cfg.Live.(Reader); ok {
		return reader, true
	}
	writeError(w, http.StatusServiceUnavailable, "this console reads no running database's rows")
	return nil, false
}

// rows answers a page of a table's rows.
func (s *server) rows(w http.ResponseWriter, r *http.Request) {
	db, table, ok := s.table(w, r)
	if !ok {
		return
	}
	page, err := ParsePage(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, "%v", err)
		return
	}
	read, err := buildRead(r.PathValue("service"), db.Dialect, table, page)
	if err != nil {
		writeError(w, http.StatusBadRequest, "%v", err)
		return
	}
	s.answerRead(w, r, db.Name, read)
}

// answerRead runs read with the Live source's Reader and answers its rows.
func (s *server) answerRead(w http.ResponseWriter, r *http.Request, database string, read *readOf) {
	reader, ok := s.reader(w)
	if !ok {
		return
	}
	doc, err := json.Marshal(read.doc)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	out, err := reader.Read(r.Context(), read.service, doc)
	if err != nil {
		writeError(w, http.StatusBadGateway, "%v", err)
		return
	}
	rows, err := read.rows(database, out)
	if err != nil {
		writeError(w, http.StatusBadGateway, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

// queue finds a queue of the environment and the database and table that
// hold it, or writes a 404.
func (s *server) queue(w http.ResponseWriter, r *http.Request) (Queue, Database, Table, bool) {
	env := s.cfg.Environment
	service, name := r.PathValue("service"), r.PathValue("queue")
	for _, q := range env.Queues {
		if q.Service != service || q.Queue != name {
			continue
		}
		for _, db := range env.Databases {
			if db.Name != q.Database {
				continue
			}
			for _, svc := range db.Services {
				for _, t := range svc.Tables {
					if svc.Name == service && t.Name == q.Table {
						return q, db, t, true
					}
				}
			}
		}
	}
	writeError(w, http.StatusNotFound, "environment %s has no queue %s.%s", env.Environment, service, name)
	return Queue{}, Database{}, Table{}, false
}

// queueCounts answers how many messages of a queue are in each state.
func (s *server) queueCounts(w http.ResponseWriter, r *http.Request) {
	q, db, _, ok := s.queue(w, r)
	if !ok {
		return
	}
	reader, ok := s.reader(w)
	if !ok {
		return
	}
	doc, err := queueRead(q.Service, db.Dialect, q.Table)
	if err != nil {
		writeError(w, http.StatusBadRequest, "%v", err)
		return
	}
	data, err := json.Marshal(doc)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	out, err := reader.Read(r.Context(), q.Service, data)
	if err != nil {
		writeError(w, http.StatusBadGateway, "%v", err)
		return
	}
	counts, err := readCounts(q.Service, out)
	if err != nil {
		writeError(w, http.StatusBadGateway, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, QueueCounts{Version: Version, Queue: q, Counts: counts})
}

// queueMessages answers a page of a queue's messages in one state.
func (s *server) queueMessages(w http.ResponseWriter, r *http.Request) {
	q, db, table, ok := s.queue(w, r)
	if !ok {
		return
	}
	page, err := ParsePage(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, "%v", err)
		return
	}
	read, err := messagesRead(q, db.Dialect, table, r.URL.Query().Get("state"), page)
	if err != nil {
		writeError(w, http.StatusBadRequest, "%v", err)
		return
	}
	s.answerRead(w, r, db.Name, read)
}

// maxWriteBody bounds the body of a write.
const maxWriteBody = 1 << 16

// queueWrite retries or drops dead messages of a queue, with the queue
// document stack queue runs, and answers what the runner did.
func (s *server) queueWrite(w http.ResponseWriter, r *http.Request, op queueops.Operation) {
	q, db, _, ok := s.queue(w, r)
	if !ok {
		return
	}
	runner, ok := s.cfg.Live.(QueueRunner)
	svc, known := s.cfg.Services[q.Service]
	if !ok || !known || svc.Schema == nil {
		writeError(w, http.StatusServiceUnavailable, "this console runs no queue operation")
		return
	}
	var body QueueWrite
	decoder := json.NewDecoder(io.LimitReader(r.Body, maxWriteBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "the body of a %s: %v", op, err)
		return
	}
	req, doc, err := queueDocument(svc.Schema, q, db.Dialect, op, body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "%v", err)
		return
	}
	out, err := runner.Queue(r.Context(), q.Service, doc)
	if err != nil {
		// A refusal, as of a message that is not dead, changes nothing.
		writeError(w, http.StatusConflict, "%v", err)
		return
	}
	result, err := queueops.ReadResult(req, out)
	if err != nil {
		writeError(w, http.StatusBadGateway, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// job finds a job of the environment, or writes a 404.
func (s *server) job(w http.ResponseWriter, r *http.Request) (Job, bool) {
	name := r.PathValue("name")
	for _, j := range s.cfg.Environment.Jobs {
		if j.Name == name {
			return j, true
		}
	}
	writeError(w, http.StatusNotFound, "environment %s has no job %s", s.cfg.Environment.Environment, name)
	return Job{}, false
}

// JobRuns is a job's runs, as GET /api/jobs/{name}/runs answers them.
type JobRuns struct {
	Version int `json:"version"`
	Job
	// Running is true while a run the console started goes on.
	Running bool     `json:"running"`
	Runs    []JobRun `json:"runs"`
}

// jobRuns answers a job's runs.
func (s *server) jobRuns(w http.ResponseWriter, r *http.Request) {
	j, ok := s.job(w, r)
	if !ok {
		return
	}
	runner, ok := s.cfg.Live.(JobRunner)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "this console runs no job")
		return
	}
	runs := runner.JobRuns(j.Name)
	if runs == nil {
		runs = []JobRun{}
	}
	s.mu.Lock()
	running := s.running[j.Name]
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, JobRuns{Version: Version, Job: j, Running: running, Runs: runs})
}

// JobStarted is the answer to a job's run: the run began, and its runs say
// when it ends.
type JobStarted struct {
	Job     string `json:"job"`
	Started bool   `json:"started"`
}

// runJob starts a run of a job, as stack run does, and answers once it
// has begun: the run goes on after the request, until it ends or the
// console stops. A job whose run goes on is refused.
func (s *server) runJob(w http.ResponseWriter, r *http.Request) {
	j, ok := s.job(w, r)
	if !ok {
		return
	}
	runner, ok := s.cfg.Live.(JobRunner)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "this console runs no job")
		return
	}
	if runs := runner.JobRuns(j.Name); len(runs) > 0 && runs[0].Outcome == JobRunning {
		writeError(w, http.StatusConflict, "a run of job %s goes on, started %s; run it again once that run ends", j.Name, runs[0].StartedAt)
		return
	}
	s.mu.Lock()
	if s.running[j.Name] {
		s.mu.Unlock()
		writeError(w, http.StatusConflict, "a run of job %s the console started goes on; run it again once that run ends", j.Name)
		return
	}
	s.running[j.Name] = true
	s.mu.Unlock()
	go func() {
		defer func() {
			s.mu.Lock()
			delete(s.running, j.Name)
			s.mu.Unlock()
		}()
		// The run's end is in its runs, and its lines in stack dev's
		// output.
		_ = runner.RunJob(s.cfg.Context, j.Name)
	}()
	writeJSON(w, http.StatusAccepted, JobStarted{Job: j.Name, Started: true})
}

// output is the output log, or writes why there is none.
func (s *server) output(w http.ResponseWriter) (*OutputLog, bool) {
	if s.cfg.Output == nil {
		writeError(w, http.StatusServiceUnavailable, "this console keeps no process's output")
		return nil, false
	}
	return s.cfg.Output, true
}

// processes answers the processes stack dev runs, each deployable that
// runs as one and each that wrote a line, with stack dev's own.
func (s *server) processes(w http.ResponseWriter, _ *http.Request) {
	log, ok := s.output(w)
	if !ok {
		return
	}
	names := []string{StackProcess}
	for _, d := range s.cfg.Environment.Deployables {
		switch {
		case d.Process != "":
			names = append(names, d.Process)
		case slices.Contains([]string{"server", "job", "worker", "deriver", "app", "site"}, d.Kind):
			names = append(names, d.Name)
		}
	}
	writeJSON(w, http.StatusOK, log.Processes(names...))
}

// ProcessLines is a page of a process's output, as GET
// /api/processes/{name}/output answers it.
type ProcessLines struct {
	Process string       `json:"process"`
	Lines   []OutputLine `json:"lines"`
	// Next is the seq to ask for lines after, the last line's, or the
	// request's after when there is none.
	Next int64 `json:"next"`
}

// processOutput answers the lines of a process after ?after=, up to
// ?limit=, the last ones without after.
func (s *server) processOutput(w http.ResponseWriter, r *http.Request) {
	log, ok := s.output(w)
	if !ok {
		return
	}
	after, limit, err := afterAndLimit(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, "%v", err)
		return
	}
	lines := log.Lines(r.PathValue("name"), after, limit)
	next := after
	if len(lines) > 0 {
		next = lines[len(lines)-1].Seq
	}
	writeJSON(w, http.StatusOK, ProcessLines{Process: r.PathValue("name"), Lines: lines, Next: next})
}

// defaultOutputLimit is how many lines an output page holds unless asked.
const defaultOutputLimit = 500

func afterAndLimit(query url.Values) (int64, int, error) {
	var after int64
	limit := defaultOutputLimit
	if s := query.Get("after"); s != "" {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n < 0 {
			return 0, 0, fmt.Errorf("after %q: want 0 or more", s)
		}
		after = n
	}
	if s := query.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > DefaultKeptLines {
			return 0, 0, fmt.Errorf("limit %q: want 1 to %d", s, DefaultKeptLines)
		}
		limit = n
	}
	return after, limit, nil
}

// Trace is a trace's lines, as GET /api/traces/{id} answers them.
type Trace struct {
	TraceID string `json:"traceId"`
	// Link is the trace in the environment's trace viewer, Cloud Trace on
	// gcp; empty when the console knows none.
	Link  string       `json:"link,omitempty"`
	Lines []OutputLine `json:"lines"`
}

// traces answers the traces the kept output names, the latest first.
func (s *server) traces(w http.ResponseWriter, r *http.Request) {
	log, ok := s.output(w)
	if !ok {
		return
	}
	_, limit, err := afterAndLimit(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, log.Traces(limit))
}

// trace answers the lines of every process that carry one trace's ID.
func (s *server) trace(w http.ResponseWriter, r *http.Request) {
	log, ok := s.output(w)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !traceIDPattern.MatchString(id) {
		writeError(w, http.StatusBadRequest, "trace %q: want a trace ID, 32 lowercase hex digits", id)
		return
	}
	trace := Trace{TraceID: id, Lines: log.Trace(id)}
	if link := s.cfg.Environment.TraceLink; link != "" {
		trace.Link = strings.ReplaceAll(link, "{traceId}", id)
	}
	writeJSON(w, http.StatusOK, trace)
}

// migrations reads the migration status of each DB service db hosts. A
// service whose status cannot be read says why, and the others are still
// read.
func migrations(ctx context.Context, live Live, db Database) Migrations {
	out := Migrations{Version: Version, Database: db.Name, Services: []ServiceMigration{}}
	for _, svc := range db.Services {
		m := ServiceMigration{Service: svc.Name, Model: svc.Model}
		status, err := readStatus(ctx, live, svc.Name)
		if err != nil {
			m.Error = err.Error()
		} else {
			m.Status = status
			m.Current = status.ModelHash == svc.Model && status.PlanHash == ""
		}
		out.Services = append(out.Services, m)
	}
	return out
}

// readStatus reads the runner's status of service.
func readStatus(ctx context.Context, live Live, service string) (*MigrationStatus, error) {
	if live == nil {
		return nil, errors.New("this console reads no running database")
	}
	data, err := live.MigrationStatus(ctx, service)
	if err != nil {
		return nil, err
	}
	var status MigrationStatus
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&status); err != nil {
		return nil, fmt.Errorf("the migration runner's status of %s: %w", service, err)
	}
	switch {
	case status.Version != Version:
		return nil, fmt.Errorf("the migration runner's status of %s is version %d; this console reads version %d (is the runner older than this superschematic?)", service, status.Version, Version)
	case status.Service != service:
		return nil, fmt.Errorf("the migration runner's status is of %s, not of %s", status.Service, service)
	}
	return &status, nil
}

// loopbackHost reports whether host, a request's Host, names this machine
// by its loopback address or as localhost.
func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		writeError(w, http.StatusInternalServerError, "encode the answer: %v", err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(buf.Bytes())
}

func writeError(w http.ResponseWriter, code int, format string, args ...any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(Error{Error: fmt.Sprintf(format, args...)})
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(buf.Bytes())
}
