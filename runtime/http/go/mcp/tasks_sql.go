package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/identity"
	"github.com/parable-work/superschematic/runtime/http/go/serviceauth"
	"github.com/parable-work/superschematic/runtime/http/go/session"
)

// A durable task set (SEP-2663) over the tables of @mcpTasks("tasks") and
// @queue() @mcpTasks("work") (#1106). tools/call writes the task's row and
// a start message to the work queue in one transaction, and the replica
// that accepted the call runs it through the tool's route as the caller,
// whose credentials only that request holds: it writes the run's result,
// its failure or its progress to the row, conditionally, so a cancel that
// lands first wins, and stamps the row's updatedAt while the call runs.
// The worker of the work queue, which any replica runs, takes each start
// message and watches its task until it ends: a task whose run stopped
// stamping, because its replica stopped, it fails as interrupted, so no
// task is left working after a restart. tasks/get, tasks/update and
// tasks/cancel read and write the row on any replica, as its caller only,
// and a row past its expiresAt is gone.

// TaskTables names the tables of @mcpTasks("tasks") and @queue()
// @mcpTasks("work") and their columns, by field; a field the maps do not
// name is its snake_case. The build writes them in the API package
// (MCPTaskTables).
type TaskTables struct {
	Tasks       string
	TaskColumns map[string]string
	// Work is the work queue's table, the queue class's table name with
	// _queue, and WorkColumns its fields' columns.
	Work        string
	WorkColumns map[string]string
}

// SQLTaskStoreOptions configure a SQLTaskStore.
type SQLTaskStoreOptions struct {
	Dialect Dialect
	Tables  TaskTables
	// Tools are the task options of the API's tools, by name: a tool's
	// cancellable, which the row does not hold. A tool it does not name
	// is cancellable.
	Tools map[string]*TaskToolConfig
	// Now is the store's clock; time.Now unless set.
	Now func() time.Time
	// IDGenerator names a new task's row, a UUID; random unless set.
	IDGenerator func() string
	// OnEnqueue hears that a message was written to the work queue, once
	// its transaction committed: the queue's wake (D145).
	OnEnqueue func()
	// Heartbeat is how often a running call stamps its task's updatedAt
	// and reads whether it was cancelled; DefaultTaskHeartbeat unless set.
	// A task not stamped for three heartbeats is interrupted.
	Heartbeat time.Duration
	// Log hears a failure the store cannot answer a request with.
	Log func(err error)
	// CurrentPermissions are the permissions subject's roles give it now,
	// where the server can read its identity: a task's call runs with the
	// permissions its caller had when it was created (TaskCaller), and
	// with those of them the subject still holds. Unset, the call runs
	// with the creating caller's alone.
	CurrentPermissions func(ctx context.Context, subject string) ([]string, error)
}

// DefaultTaskWorkers is how many messages of the work queue a server's
// worker handles at a time: a start message holds its slot while its
// task's call runs.
const DefaultTaskWorkers = 16

// DefaultTaskHeartbeat is how often a running task's call stamps its row.
const DefaultTaskHeartbeat = 5 * time.Second

// TaskInterruptedCode is the JSON-RPC error code of a task whose call
// stopped with the replica that ran it.
const TaskInterruptedCode = -32603

// ErrTaskFinished is what a worker-side write returns for a task that is
// already completed, failed or cancelled, or gone.
var ErrTaskFinished = errors.New("mcp: the task is finished or gone")

// TaskCall is a task's tool call: what tools/call would have answered.
type TaskCall func(ctx context.Context) (CallOutcome, error)

// TaskRunner is a TaskSet that runs a created task's call itself, which
// the mount hands each new task's call to.
type TaskRunner interface {
	TaskSet
	CreateAndRun(ctx context.Context, req TaskCreateRequest, call TaskCall) (CreateTaskResult, error)
}

// SQLTaskStore is a durable TaskSet over a Postgres or SQLite database.
type SQLTaskStore struct {
	sqlStore
	tasks     sqlTable
	work      sqlTable
	tools     map[string]*TaskToolConfig
	nextID    func() string
	onEnqueue func()
	heartbeat time.Duration
	log       func(error)
	current   func(ctx context.Context, subject string) ([]string, error)

	mu      sync.Mutex
	running map[string]*heldTask
}

// heldTask is a call this replica runs.
type heldTask struct {
	cancel context.CancelFunc
	done   chan struct{}
}

var taskFields = []string{"id", "callerSubject", "toolName", "operationKey", "idempotencyKey", "argumentsJson", "status", "statusMessage", "inputRequestsJson", "inputResponsesJson", "resultJson", "errorJson", "pollIntervalMs", "expiresAt", "traceparent", "callerJson", "createdAt", "updatedAt"}

// NewSQLTaskStore is the durable task set over db.
func NewSQLTaskStore(db *sql.DB, opts SQLTaskStoreOptions) (*SQLTaskStore, error) {
	if db == nil {
		return nil, fmt.Errorf("mcp: the task store has no database")
	}
	if opts.Tables.Tasks == "" || opts.Tables.Work == "" {
		return nil, fmt.Errorf("mcp: the task store needs the tables of @mcpTasks(\"tasks\") and @mcpTasks(\"work\")")
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	nextID := opts.IDGenerator
	if nextID == nil {
		nextID = newRowID
	}
	heartbeat := opts.Heartbeat
	if heartbeat <= 0 {
		heartbeat = DefaultTaskHeartbeat
	}
	return &SQLTaskStore{
		sqlStore:  sqlStore{db: db, dialect: opts.Dialect, now: now},
		tasks:     newSQLTable(opts.Tables.Tasks, opts.Tables.TaskColumns, taskFields...),
		work:      newSQLTable(opts.Tables.Work, opts.Tables.WorkColumns, "taskId", "action"),
		tools:     opts.Tools,
		nextID:    nextID,
		onEnqueue: opts.OnEnqueue,
		heartbeat: heartbeat,
		log:       opts.Log,
		current:   opts.CurrentPermissions,
		running:   map[string]*heldTask{},
	}, nil
}

// TaskConfigsOf are the task options of tools, by name, as
// SQLTaskStoreOptions.Tools takes them.
func TaskConfigsOf(tools []RouteTool) map[string]*TaskToolConfig {
	out := map[string]*TaskToolConfig{}
	for _, tool := range tools {
		if tool.Task != nil {
			out[tool.Name] = tool.Task
		}
	}
	return out
}

// storedRow is a task's row as the store reads it.
type storedRow struct {
	id, caller, tool, status, statusMessage      string
	arguments, inputRequests, result, errPayload any
	pollIntervalMs                               int64
	expiresAt, createdAt, updatedAt              time.Time
	// updatedCell is updatedAt as the database returned it, which a
	// conditional write compares as it is.
	updatedCell any
}

func (s *SQLTaskStore) selectList() string {
	t := s.tasks
	return t.c("id") + ", " + t.c("callerSubject") + ", " + t.c("toolName") + ", " + t.c("status") + ", " + t.c("statusMessage") + ", " +
		t.c("argumentsJson") + ", " + t.c("inputRequestsJson") + ", " + t.c("resultJson") + ", " + t.c("errorJson") + ", " +
		t.c("pollIntervalMs") + ", " + t.c("expiresAt") + ", " + t.c("createdAt") + ", " + t.c("updatedAt")
}

func scanTask(scan func(dest ...any) error) (*storedRow, error) {
	var id, caller, tool, status, message, args, requests, result, failure, poll, expires, created, updated any
	if err := scan(&id, &caller, &tool, &status, &message, &args, &requests, &result, &failure, &poll, &expires, &created, &updated); err != nil {
		return nil, err
	}
	row := &storedRow{
		id: textOf(id), caller: textOf(caller), tool: textOf(tool), status: textOf(status), statusMessage: textOf(message),
		pollIntervalMs: int64Of(poll), expiresAt: timeOf(expires), createdAt: timeOf(created), updatedAt: timeOf(updated),
		updatedCell: updated,
	}
	var err error
	if row.arguments, err = jsonOf(args); err != nil {
		return nil, err
	}
	if row.inputRequests, err = jsonOf(requests); err != nil {
		return nil, err
	}
	if row.result, err = jsonOf(result); err != nil {
		return nil, err
	}
	if row.errPayload, err = jsonOf(failure); err != nil {
		return nil, err
	}
	return row, nil
}

// read is the row of id, locked in tx on Postgres when lock; nil for none.
func (s *SQLTaskStore) read(ctx context.Context, q querier, id string, lock bool) (*storedRow, error) {
	if id == "" {
		return nil, nil
	}
	query := "SELECT " + s.selectList() + " FROM " + s.tasks.name + " WHERE " + s.tasks.c("id") + " = ?"
	if lock {
		query += s.forUpdate()
	}
	row, err := scanTask(s.queryRow(ctx, q, query, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return row, err
}

// live is the row of id when it belongs to caller and has not expired.
func (s *SQLTaskStore) live(row *storedRow, caller string, now time.Time) bool {
	return row != nil && row.caller == caller && row.expiresAt.After(now)
}

func (s *SQLTaskStore) cancellable(tool string) bool {
	return s.tools[tool].EffectiveCancellable()
}

func (r *storedRow) record() TaskRecord {
	rec := TaskRecord{
		TaskID:         wireIDOf(r.id),
		Status:         r.status,
		CreatedAt:      r.createdAt.Format(time.RFC3339Nano),
		LastUpdatedAt:  r.updatedAt.Format(time.RFC3339Nano),
		PollIntervalMs: int(r.pollIntervalMs),
		TTLMs:          r.expiresAt.Sub(r.createdAt).Milliseconds(),
		StatusMessage:  r.statusMessage,
	}
	if r.status == TaskStatusInputRequired {
		if requests := inputRequestsOf(r.inputRequests); len(requests) > 0 {
			rec.InputRequests = requests
		}
	}
	if r.status == TaskStatusCompleted {
		if result, ok := r.result.(map[string]any); ok {
			rec.Result = result
		}
	}
	if r.status == TaskStatusFailed && r.errPayload != nil {
		var payload TaskErrorPayload
		if json.Unmarshal(marshal(r.errPayload), &payload) == nil {
			rec.Error = &payload
		}
	}
	return rec
}

func inputRequestsOf(v any) map[string]map[string]any {
	obj, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]map[string]any, len(obj))
	for key, item := range obj {
		if request, ok := item.(map[string]any); ok {
			out[key] = request
		}
	}
	return out
}

func (r *storedRow) created() CreateTaskResult {
	rec := r.record()
	return CreateTaskResult{
		ResultType:     "task",
		TaskID:         rec.TaskID,
		Status:         rec.Status,
		CreatedAt:      rec.CreatedAt,
		LastUpdatedAt:  rec.LastUpdatedAt,
		PollIntervalMs: rec.PollIntervalMs,
		TTLMs:          rec.TTLMs,
		StatusMessage:  rec.StatusMessage,
	}
}

func unknownTask(taskID string) error {
	return &TaskError{Code: invalidParams, Message: fmt.Sprintf("Unknown task: %q", taskID)}
}

// prune deletes the tasks that expired.
func (s *SQLTaskStore) prune(ctx context.Context, q querier, now time.Time) error {
	_, err := s.exec(ctx, q, "DELETE FROM "+s.tasks.name+" WHERE "+s.tasks.c("expiresAt")+" <= ?", s.at(now))
	return err
}

// enqueue writes a message to the work queue in tx.
func (s *SQLTaskStore) enqueue(ctx context.Context, tx *sql.Tx, id, action string) error {
	_, err := s.exec(ctx, tx, "INSERT INTO "+s.work.name+" ("+s.work.c("taskId")+", "+s.work.c("action")+") VALUES (?, ?)", id, action)
	if err != nil {
		return fmt.Errorf("mcp: enqueue task work: %w", err)
	}
	return nil
}

func (s *SQLTaskStore) enqueued() {
	if s.onEnqueue != nil {
		s.onEnqueue()
	}
}

// Create implements TaskSet: a new task, or the live task of the same
// caller, tool and idempotency key.
func (s *SQLTaskStore) Create(ctx context.Context, req TaskCreateRequest) (CreateTaskResult, error) {
	result, _, err := s.create(ctx, req)
	return result, err
}

// CreateAndRun implements TaskRunner: Create, and a new task's call run on
// this replica until it ends, is cancelled or the task expires.
func (s *SQLTaskStore) CreateAndRun(ctx context.Context, req TaskCreateRequest, call TaskCall) (CreateTaskResult, error) {
	result, id, err := s.create(ctx, req)
	if err != nil || id == "" || call == nil {
		return result, err
	}
	s.RunTask(ctx, wireIDOf(id), call)
	return result, nil
}

// TaskCaller is the principal a task's call runs as, which its row's
// callerJson holds: the creating caller's subject and deployable, and
// the permissions its roles gave it then, as granted, an API key's
// narrowing kept.
type TaskCaller struct {
	Subject     string   `json:"subject,omitempty"`
	Deployable  string   `json:"deployable,omitempty"`
	Permissions []string `json:"permissions"`
}

// TaskCallerOf is the caller of ctx, the request that creates a task.
func TaskCallerOf(ctx context.Context) TaskCaller {
	caller := TaskCaller{Subject: session.GetPrincipalID(ctx)}
	if service, ok := serviceauth.CallerFromContext(ctx); ok && service != nil {
		caller.Deployable = service.Deployable
	}
	caller.Permissions = identity.EffectivePermissions(rolesOf(ctx))
	return caller
}

// rolesOf are the roles ctx's caller holds: the identity principal's,
// else the session's.
func rolesOf(ctx context.Context) []session.Role {
	if p, ok := identity.PrincipalFromContext(ctx); ok {
		return p.Roles
	}
	return session.GetRoles(ctx)
}

// IdentityPermissions is SQLTaskStoreOptions.CurrentPermissions over an
// identity store's UserRoles: the permissions of the roles a user holds
// now. A user gone is an error, so their task does not run.
func IdentityPermissions(userRoles func(ctx context.Context, userID string) ([]identity.Role, error)) func(ctx context.Context, subject string) ([]string, error) {
	return func(ctx context.Context, subject string) ([]string, error) {
		roles, err := userRoles(ctx, subject)
		if err != nil {
			return nil, err
		}
		permissions := []string{}
		for _, role := range roles {
			for _, p := range role.Permissions {
				if !slices.Contains(permissions, p) {
					permissions = append(permissions, p)
				}
			}
		}
		return permissions, nil
	}
}

// ErrNoTaskCaller is a task's failure when its row records no caller.
var ErrNoTaskCaller = errors.New("the task records no caller (callerJson), so its call does not run; call the tool again")

// callerOf is the caller task id's row records.
func (s *SQLTaskStore) callerOf(ctx context.Context, id string) (TaskCaller, error) {
	var cell any
	err := s.queryRow(ctx, s.db, "SELECT "+s.tasks.c("callerJson")+" FROM "+s.tasks.name+" WHERE "+s.tasks.c("id")+" = ?", id).Scan(&cell)
	if err != nil {
		return TaskCaller{}, err
	}
	decoded, err := jsonOf(cell)
	if err != nil {
		return TaskCaller{}, err
	}
	if decoded == nil {
		return TaskCaller{}, ErrNoTaskCaller
	}
	var caller TaskCaller
	if err := json.Unmarshal(marshal(decoded), &caller); err != nil || caller.Permissions == nil {
		return TaskCaller{}, ErrNoTaskCaller
	}
	return caller, nil
}

// restrict is ctx with its caller's roles narrowed to the permissions
// caller had when the task was created, and to those the subject holds
// now where CurrentPermissions reads them: never more than either. A run
// with no request behind it holds the recorded permissions as one role.
func (s *SQLTaskStore) restrict(ctx context.Context, caller TaskCaller) (context.Context, error) {
	roles := rolesOf(ctx)
	if len(roles) == 0 {
		roles = []session.Role{{Name: "task", Permissions: append([]string(nil), caller.Permissions...)}}
	}
	roles = intersectRoles(roles, caller.Permissions)
	if s.current != nil && caller.Subject != "" {
		current, err := s.current(ctx, caller.Subject)
		if err != nil {
			return nil, fmt.Errorf("the roles its caller holds now: %w", err)
		}
		roles = intersectRoles(roles, current)
	}
	if p, ok := identity.PrincipalFromContext(ctx); ok {
		p.Roles, p.Permissions = roles, identity.EffectivePermissions(roles)
		return identity.WithPrincipal(ctx, p), nil
	}
	return session.ContextWithRoles(ctx, roles), nil
}

// intersectRoles are roles each holding what both it and granted allow:
// its permissions granted covers, and granted's it covers (a role with
// "reports" and a grant of "reports.read" hold "reports.read", and the
// other way round). A role left with none is dropped.
func intersectRoles(roles []session.Role, granted []string) []session.Role {
	out := []session.Role{}
	for _, role := range roles {
		permissions := identity.NarrowPermissions(granted, role.Permissions)
		for _, p := range identity.NarrowPermissions(role.Permissions, granted) {
			if !slices.Contains(permissions, p) {
				permissions = append(permissions, p)
			}
		}
		if len(permissions) > 0 {
			out = append(out, session.Role{ID: role.ID, Name: role.Name, Permissions: permissions})
		}
	}
	return out
}

// create is Create, with the new row's key; "" when the task was there.
func (s *SQLTaskStore) create(ctx context.Context, req TaskCreateRequest) (CreateTaskResult, string, error) {
	now := s.clock()
	args := CanonicalJSON(req.Args)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return CreateTaskResult{}, "", err
	}
	defer rollback(tx)
	if err := s.prune(ctx, tx, now); err != nil {
		return CreateTaskResult{}, "", err
	}
	t := s.tasks
	if req.IdempotencyKey != "" {
		if s.dialect == Postgres {
			// Two calls with one key wait for each other here, so the
			// second finds the first's row.
			if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", s.tasks.name+"\n"+req.Caller+"\n"+req.Tool+"\n"+req.IdempotencyKey); err != nil {
				return CreateTaskResult{}, "", err
			}
		}
		existing, err := scanTask(s.queryRow(ctx, tx, "SELECT "+s.selectList()+" FROM "+t.name+" WHERE "+t.c("callerSubject")+" = ? AND "+t.c("toolName")+" = ? AND "+t.c("idempotencyKey")+" = ? AND "+t.c("expiresAt")+" > ? ORDER BY "+t.c("createdAt")+" DESC LIMIT 1",
			req.Caller, req.Tool, req.IdempotencyKey, s.at(now)).Scan)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return CreateTaskResult{}, "", err
		default:
			if CanonicalJSON(existing.arguments) != args {
				return CreateTaskResult{}, "", &TaskError{Code: invalidParams, Message: fmt.Sprintf("Idempotency key %q was already used with different arguments", req.IdempotencyKey)}
			}
			return existing.created(), "", tx.Commit()
		}
	}
	poll := req.PollIntervalMs
	if poll <= 0 {
		poll = DefaultTaskPollInterval
	}
	ttl := req.TTLMs
	if ttl <= 0 {
		ttl = int64(DefaultTaskTTL / time.Millisecond)
	}
	operation := req.Operation
	if operation == "" {
		operation = req.Tool
	}
	var key any
	if req.IdempotencyKey != "" {
		key = req.IdempotencyKey
	}
	id := rowIDOf(s.nextID())
	if id == "" {
		id = newRowID()
	}
	caller := TaskCallerOf(ctx)
	row := &storedRow{id: id, caller: req.Caller, tool: req.Tool, status: TaskStatusWorking, statusMessage: req.StatusMessage, pollIntervalMs: int64(poll), createdAt: now, updatedAt: now, expiresAt: now.Add(time.Duration(ttl) * time.Millisecond)}
	var message any
	if req.StatusMessage != "" {
		message = req.StatusMessage
	}
	if _, err := s.exec(ctx, tx, "INSERT INTO "+t.name+" ("+t.c("id")+", "+t.c("callerSubject")+", "+t.c("toolName")+", "+t.c("operationKey")+", "+t.c("idempotencyKey")+", "+t.c("argumentsJson")+", "+t.c("status")+", "+t.c("statusMessage")+", "+t.c("pollIntervalMs")+", "+t.c("expiresAt")+", "+t.c("callerJson")+", "+t.c("createdAt")+", "+t.c("updatedAt")+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		id, req.Caller, req.Tool, operation, key, args, TaskStatusWorking, message, int64(poll), s.at(row.expiresAt), jsonArg(caller), s.at(now), s.at(now)); err != nil {
		return CreateTaskResult{}, "", fmt.Errorf("mcp: create task: %w", err)
	}
	if err := s.enqueue(ctx, tx, id, "start"); err != nil {
		return CreateTaskResult{}, "", err
	}
	if err := tx.Commit(); err != nil {
		return CreateTaskResult{}, "", err
	}
	s.enqueued()
	return row.created(), id, nil
}

// Get implements TaskSet.
func (s *SQLTaskStore) Get(ctx context.Context, caller, taskID string) (*TaskRecord, error) {
	row, err := s.read(ctx, s.db, rowIDOf(taskID), false)
	if err != nil {
		return nil, err
	}
	if !s.live(row, caller, s.clock()) {
		return nil, nil
	}
	rec := row.record()
	return &rec, nil
}

// Update implements TaskSet: inputResponses answer an input_required
// task's inputRequests, and the task works again; a resume message tells
// the replica that runs it.
func (s *SQLTaskStore) Update(ctx context.Context, caller, taskID string, inputResponses map[string]any) (TaskRecord, error) {
	now := s.clock()
	id := rowIDOf(taskID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TaskRecord{}, err
	}
	defer rollback(tx)
	row, err := s.read(ctx, tx, id, true)
	if err != nil {
		return TaskRecord{}, err
	}
	if !s.live(row, caller, now) {
		return TaskRecord{}, unknownTask(taskID)
	}
	requests := inputRequestsOf(row.inputRequests)
	if row.status != TaskStatusInputRequired || len(requests) == 0 {
		return TaskRecord{}, &TaskError{Code: invalidParams, Message: fmt.Sprintf("Task %q is not awaiting input (status: %s)", taskID, row.status)}
	}
	for key := range requests {
		if _, ok := inputResponses[key]; !ok {
			return TaskRecord{}, &TaskError{Code: invalidParams, Message: fmt.Sprintf("Task %q requires input response for %q", taskID, key)}
		}
	}
	for key := range inputResponses {
		if _, ok := requests[key]; !ok {
			return TaskRecord{}, &TaskError{Code: invalidParams, Message: fmt.Sprintf("Task %q did not request input %q", taskID, key)}
		}
	}
	t := s.tasks
	if _, err := s.exec(ctx, tx, "UPDATE "+t.name+" SET "+t.c("status")+" = ?, "+t.c("inputRequestsJson")+" = NULL, "+t.c("inputResponsesJson")+" = ?, "+t.c("updatedAt")+" = ? WHERE "+t.c("id")+" = ?",
		TaskStatusWorking, jsonArg(inputResponses), s.at(now), id); err != nil {
		return TaskRecord{}, err
	}
	if err := s.enqueue(ctx, tx, id, "resume"); err != nil {
		return TaskRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return TaskRecord{}, err
	}
	s.enqueued()
	row.status, row.inputRequests, row.updatedAt = TaskStatusWorking, nil, now
	return row.record(), nil
}

// Cancel implements TaskSet: a working or input_required task of a
// cancellable tool is cancelled, again and again; the replica that runs
// its call stops it.
func (s *SQLTaskStore) Cancel(ctx context.Context, caller, taskID string) (TaskRecord, error) {
	now := s.clock()
	id := rowIDOf(taskID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TaskRecord{}, err
	}
	defer rollback(tx)
	row, err := s.read(ctx, tx, id, true)
	if err != nil {
		return TaskRecord{}, err
	}
	if !s.live(row, caller, now) {
		return TaskRecord{}, unknownTask(taskID)
	}
	if row.status == TaskStatusCancelled {
		return row.record(), nil
	}
	if !s.cancellable(row.tool) {
		return TaskRecord{}, &TaskError{Code: invalidParams, Message: fmt.Sprintf("Task %q cannot be cancelled", taskID)}
	}
	if row.status == TaskStatusCompleted || row.status == TaskStatusFailed {
		return TaskRecord{}, &TaskError{Code: invalidParams, Message: fmt.Sprintf("Task %q is already in terminal state %q", taskID, row.status)}
	}
	t := s.tasks
	if _, err := s.exec(ctx, tx, "UPDATE "+t.name+" SET "+t.c("status")+" = ?, "+t.c("inputRequestsJson")+" = NULL, "+t.c("updatedAt")+" = ? WHERE "+t.c("id")+" = ?",
		TaskStatusCancelled, s.at(now), id); err != nil {
		return TaskRecord{}, err
	}
	if err := s.enqueue(ctx, tx, id, "cancel"); err != nil {
		return TaskRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return TaskRecord{}, err
	}
	s.enqueued()
	s.stopLocal(id)
	row.status, row.inputRequests, row.updatedAt = TaskStatusCancelled, nil, now
	return row.record(), nil
}

// finish writes sets to the task taskID when it is working or waits for
// input, and reads it back; ErrTaskFinished for one that ended or is gone.
func (s *SQLTaskStore) finish(ctx context.Context, taskID string, sets map[string]any) (TaskRecord, error) {
	now := s.clock()
	id := rowIDOf(taskID)
	t := s.tasks
	query := "UPDATE " + t.name + " SET " + t.c("updatedAt") + " = ?"
	args := []any{s.at(now)}
	for _, field := range []string{"status", "statusMessage", "inputRequestsJson", "inputResponsesJson", "resultJson", "errorJson"} {
		value, ok := sets[field]
		if !ok {
			continue
		}
		query += ", " + t.c(field) + " = ?"
		args = append(args, value)
	}
	query += " WHERE " + t.c("id") + " = ? AND " + t.c("status") + " IN (?, ?) AND " + t.c("expiresAt") + " > ?"
	args = append(args, id, TaskStatusWorking, TaskStatusInputRequired, s.at(now))
	n, err := s.exec(ctx, s.db, query, args...)
	if err != nil {
		return TaskRecord{}, err
	}
	if n == 0 {
		return TaskRecord{}, ErrTaskFinished
	}
	row, err := s.read(ctx, s.db, id, false)
	if err != nil {
		return TaskRecord{}, err
	}
	if row == nil {
		return TaskRecord{}, ErrTaskFinished
	}
	return row.record(), nil
}

// SetInputRequired has the task wait for inputRequests, which tasks/update
// answers.
func (s *SQLTaskStore) SetInputRequired(ctx context.Context, taskID string, inputRequests map[string]map[string]any, statusMessage string) (TaskRecord, error) {
	sets := map[string]any{"status": TaskStatusInputRequired, "inputRequestsJson": jsonArg(inputRequests), "inputResponsesJson": nil}
	if statusMessage != "" {
		sets["statusMessage"] = statusMessage
	}
	return s.finish(ctx, taskID, sets)
}

// SetProgress sets a working task's statusMessage.
func (s *SQLTaskStore) SetProgress(ctx context.Context, taskID, statusMessage string) (TaskRecord, error) {
	return s.finish(ctx, taskID, map[string]any{"statusMessage": statusMessage})
}

// Complete ends the task with its tool result.
func (s *SQLTaskStore) Complete(ctx context.Context, taskID string, result map[string]any, statusMessage string) (TaskRecord, error) {
	sets := map[string]any{"status": TaskStatusCompleted, "inputRequestsJson": nil, "resultJson": jsonArg(result)}
	if statusMessage != "" {
		sets["statusMessage"] = statusMessage
	}
	return s.finish(ctx, taskID, sets)
}

// Fail ends the task with a JSON-RPC error.
func (s *SQLTaskStore) Fail(ctx context.Context, taskID string, payload TaskErrorPayload, statusMessage string) (TaskRecord, error) {
	sets := map[string]any{"status": TaskStatusFailed, "inputRequestsJson": nil, "errorJson": jsonArg(payload)}
	if statusMessage != "" {
		sets["statusMessage"] = statusMessage
	}
	return s.finish(ctx, taskID, sets)
}

// taskContextKey holds the running task of a call's context.
type taskContextKey struct{}

// RunningTask is the task a call runs as, which its context carries: the
// implementation reports progress and asks for input through it.
type RunningTask struct {
	store *SQLTaskStore
	id    string
}

// TaskOf is the task ctx's call runs as; nil for a call that runs at once.
func TaskOf(ctx context.Context) *RunningTask {
	task, _ := ctx.Value(taskContextKey{}).(*RunningTask)
	return task
}

// ID is the task's id, as tasks/get takes it.
func (t *RunningTask) ID() string { return wireIDOf(t.id) }

// Progress sets the task's statusMessage, which tasks/get reports.
func (t *RunningTask) Progress(ctx context.Context, statusMessage string) error {
	_, err := t.store.SetProgress(ctx, t.id, statusMessage)
	return err
}

// Input has the task wait for inputRequests, then returns the responses
// tasks/update gave, on any replica; ctx's end or the task's cancel or
// expiry ends the wait with an error.
func (t *RunningTask) Input(ctx context.Context, inputRequests map[string]map[string]any, statusMessage string) (map[string]any, error) {
	if _, err := t.store.SetInputRequired(ctx, t.id, inputRequests, statusMessage); err != nil {
		return nil, err
	}
	ticker := time.NewTicker(t.store.heartbeat / 5)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
		var status, responses any
		err := t.store.queryRow(ctx, t.store.db, "SELECT "+t.store.tasks.c("status")+", "+t.store.tasks.c("inputResponsesJson")+" FROM "+t.store.tasks.name+" WHERE "+t.store.tasks.c("id")+" = ?", t.id).Scan(&status, &responses)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrTaskFinished
		}
		if err != nil {
			return nil, err
		}
		switch textOf(status) {
		case TaskStatusWorking:
			decoded, err := jsonOf(responses)
			if err != nil {
				return nil, err
			}
			out, _ := decoded.(map[string]any)
			return out, nil
		case TaskStatusInputRequired:
		default:
			return nil, ErrTaskFinished
		}
	}
}

// RunTask runs call for task taskID on this replica, from ctx's values
// without its end, so the call outlives the request that created it, as
// the caller its row records (TaskCaller), with no more permissions than
// that caller had then or holds now. A row that records no caller fails.
func (s *SQLTaskStore) RunTask(ctx context.Context, taskID string, call TaskCall) {
	id := rowIDOf(taskID)
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	runCtx = context.WithValue(runCtx, taskContextKey{}, &RunningTask{store: s, id: id})
	held := &heldTask{cancel: cancel, done: make(chan struct{})}
	s.mu.Lock()
	s.running[id] = held
	s.mu.Unlock()
	go func() {
		defer func() {
			cancel()
			s.mu.Lock()
			delete(s.running, id)
			s.mu.Unlock()
			close(held.done)
		}()
		record := context.WithoutCancel(runCtx)
		caller, err := s.callerOf(runCtx, id)
		if err == nil {
			var restricted context.Context
			if restricted, err = s.restrict(runCtx, caller); err == nil {
				runCtx = restricted
			}
		}
		if err != nil {
			s.report(fmt.Errorf("mcp: task %s: %w", wireIDOf(id), err))
			message := "The task's caller could not be read, so its call does not run; call the tool again."
			if errors.Is(err, ErrNoTaskCaller) {
				message = "The task records no caller (callerJson), so its call does not run; call the tool again."
			}
			s.record(record, id, func() error {
				_, err := s.Fail(record, id, TaskErrorPayload{Code: internalError, Message: message}, "")
				return err
			})
			return
		}
		stop := s.stamp(runCtx, id, cancel)
		outcome, err := runCall(runCtx, call)
		stop()
		switch {
		case err != nil && runCtx.Err() != nil:
			// Cancelled, or the task ended under it: nothing to record.
		case err != nil:
			s.report(fmt.Errorf("mcp: task %s: %w", wireIDOf(id), err))
			s.record(record, id, func() error {
				_, err := s.Fail(record, id, TaskErrorPayload{Code: internalError, Message: "Internal error"}, "")
				return err
			})
		default:
			s.record(record, id, func() error {
				_, err := s.Complete(record, id, toolResultMap(outcome), "")
				return err
			})
		}
	}()
}

// runCall runs call, turning a panic into an error.
func runCall(ctx context.Context, call TaskCall) (outcome CallOutcome, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return call(ctx)
}

// record runs write, reporting a failure other than a task that ended.
func (s *SQLTaskStore) record(_ context.Context, id string, write func() error) {
	if err := write(); err != nil && !errors.Is(err, ErrTaskFinished) {
		s.report(fmt.Errorf("mcp: record task %s: %w", wireIDOf(id), err))
	}
}

func (s *SQLTaskStore) report(err error) {
	if s.log != nil {
		s.log(err)
	}
}

// toolResultMap is the tool result outcome answers, as the task's result.
func toolResultMap(outcome CallOutcome) map[string]any {
	var out map[string]any
	_ = json.Unmarshal(marshal(toolResult(outcome)), &out)
	return out
}

// stamp stamps the task's updatedAt every heartbeat while its call runs,
// and stops the call with cancel once the task is cancelled, ended or
// gone; the function it returns stops it.
func (s *SQLTaskStore) stamp(ctx context.Context, id string, cancel context.CancelFunc) func() {
	stop := make(chan struct{})
	var once sync.Once
	go func() {
		ticker := time.NewTicker(s.heartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			now := s.clock()
			t := s.tasks
			n, err := s.exec(ctx, s.db, "UPDATE "+t.name+" SET "+t.c("updatedAt")+" = ? WHERE "+t.c("id")+" = ? AND "+t.c("status")+" IN (?, ?) AND "+t.c("expiresAt")+" > ?",
				s.at(now), id, TaskStatusWorking, TaskStatusInputRequired, s.at(now))
			if err != nil {
				if ctx.Err() == nil {
					s.report(fmt.Errorf("mcp: stamp task %s: %w", wireIDOf(id), err))
				}
				continue
			}
			if n == 0 {
				cancel()
				return
			}
		}
	}()
	return func() { once.Do(func() { close(stop) }) }
}

// stopLocal stops the call of task id when this replica runs it.
func (s *SQLTaskStore) stopLocal(id string) {
	s.mu.Lock()
	held := s.running[id]
	s.mu.Unlock()
	if held != nil {
		held.cancel()
	}
}

// HandleWork is the work queue's handler: what a worker that claimed a
// message of @mcpTasks("work") for taskID runs. A start or a resume
// watches the task until it ends: the replica that runs its call writes
// its end, and a task whose call stopped stamping it for three heartbeats,
// with the replica that ran it, is failed as interrupted. A cancel stops
// the call where this replica runs it. A prune deletes expired tasks. A
// task that ended or is gone has nothing to do.
func (s *SQLTaskStore) HandleWork(ctx context.Context, taskID, action string) error {
	id := rowIDOf(taskID)
	switch action {
	case "cancel":
		s.stopLocal(id)
		return nil
	case "prune":
		return s.prune(ctx, s.db, s.clock())
	}
	for {
		row, err := s.read(ctx, s.db, id, false)
		if err != nil {
			return err
		}
		now := s.clock()
		if row == nil || !row.expiresAt.After(now) || (row.status != TaskStatusWorking && row.status != TaskStatusInputRequired) {
			return nil
		}
		s.mu.Lock()
		held := s.running[id]
		s.mu.Unlock()
		switch {
		case held != nil:
			select {
			case <-held.done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		case row.status == TaskStatusWorking && now.Sub(row.updatedAt) > 3*s.heartbeat:
			return s.interrupt(ctx, row)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.heartbeat):
		}
	}
}

// interrupt fails a working task whose call stopped, unless it was
// stamped since row was read.
func (s *SQLTaskStore) interrupt(ctx context.Context, row *storedRow) error {
	now := s.clock()
	t := s.tasks
	payload := TaskErrorPayload{Code: TaskInterruptedCode, Message: "The task was interrupted: the server that ran its call stopped before the call finished. Call the tool again."}
	_, err := s.exec(ctx, s.db, "UPDATE "+t.name+" SET "+t.c("status")+" = ?, "+t.c("errorJson")+" = ?, "+t.c("updatedAt")+" = ? WHERE "+t.c("id")+" = ? AND "+t.c("status")+" = ? AND "+t.c("updatedAt")+" = ?",
		TaskStatusFailed, jsonArg(payload), s.at(now), row.id, TaskStatusWorking, row.updatedCell)
	return err
}

// Close stops the calls this replica runs, as a replica that shuts down
// does, without recording an end: another replica's worker fails each
// such task as interrupted once its stamps stop. It returns when the
// calls returned.
func (s *SQLTaskStore) Close() {
	s.mu.Lock()
	held := make([]*heldTask, 0, len(s.running))
	for _, h := range s.running {
		held = append(held, h)
	}
	s.mu.Unlock()
	for _, h := range held {
		h.cancel()
		<-h.done
	}
}

// Running reports how many task calls this replica runs.
func (s *SQLTaskStore) Running() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.running)
}

// Wait waits for the calls this replica runs to end, or ctx's.
func (s *SQLTaskStore) Wait(ctx context.Context) error {
	for {
		s.mu.Lock()
		var held *heldTask
		for _, h := range s.running {
			held = h
			break
		}
		s.mu.Unlock()
		if held == nil {
			return nil
		}
		select {
		case <-held.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

var _ TaskRunner = (*SQLTaskStore)(nil)
