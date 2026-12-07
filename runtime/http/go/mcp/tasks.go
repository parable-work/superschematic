package mcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"time"
)

// Extension identifiers and defaults for MCP Tasks (SEP-2663).
const (
	TasksExtension          = "io.modelcontextprotocol/tasks"
	RelatedTaskKey          = "io.modelcontextprotocol/related-task"
	DefaultTaskPollInterval = 2000
	DefaultTaskTTL          = 24 * time.Hour
	TaskStatusWorking       = "working"
	TaskStatusInputRequired = "input_required"
	TaskStatusCompleted     = "completed"
	TaskStatusFailed        = "failed"
	TaskStatusCancelled     = "cancelled"
	TaskModeOptional        = "optional"
	TaskModeRequired        = "required"
)

// TaskToolConfig is per-tool MCP Tasks configuration emitted by the compiler.
type TaskToolConfig struct {
	Mode           string `json:"mode"`
	PollIntervalMs int    `json:"pollIntervalMs,omitempty"`
	TTLSeconds     int    `json:"ttlSeconds,omitempty"`
	Cancellable    *bool  `json:"cancellable,omitempty"`
}

// EffectivePollIntervalMs returns PollIntervalMs or DefaultTaskPollInterval.
func (c *TaskToolConfig) EffectivePollIntervalMs() int {
	if c != nil && c.PollIntervalMs > 0 {
		return c.PollIntervalMs
	}
	return DefaultTaskPollInterval
}

// EffectiveTTL returns the task TTL or DefaultTaskTTL.
func (c *TaskToolConfig) EffectiveTTL() time.Duration {
	if c != nil && c.TTLSeconds > 0 {
		return time.Duration(c.TTLSeconds) * time.Second
	}
	return DefaultTaskTTL
}

// EffectiveCancellable returns Cancellable or true when nil.
func (c *TaskToolConfig) EffectiveCancellable() bool {
	if c != nil && c.Cancellable != nil {
		return *c.Cancellable
	}
	return true
}

// TaskAwareToolSet is an optional interface implemented by ToolSets that carry
// per-tool @mcp({ task }) declarations.
type TaskAwareToolSet interface {
	TaskConfig(ctx context.Context, name string) (*TaskToolConfig, error)
}

// TaskErrorPayload is a JSON-RPC error object stored on a failed task.
type TaskErrorPayload struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// CreateTaskResult is the polymorphic response returned by tools/call when
// deferred into a background task (resultType: "task").
type CreateTaskResult struct {
	ResultType     string `json:"resultType"`
	TaskID         string `json:"taskId"`
	Status         string `json:"status"`
	CreatedAt      string `json:"createdAt"`
	LastUpdatedAt  string `json:"lastUpdatedAt"`
	PollIntervalMs int    `json:"pollIntervalMs,omitempty"`
	TTLMs          int64  `json:"ttlMs,omitempty"`
	StatusMessage  string `json:"statusMessage,omitempty"`
}

// TaskRecord is the task representation returned by tasks/get, tasks/update,
// and tasks/cancel.
type TaskRecord struct {
	TaskID         string                    `json:"taskId"`
	Status         string                    `json:"status"`
	CreatedAt      string                    `json:"createdAt"`
	LastUpdatedAt  string                    `json:"lastUpdatedAt"`
	PollIntervalMs int                       `json:"pollIntervalMs,omitempty"`
	TTLMs          int64                     `json:"ttlMs,omitempty"`
	StatusMessage  string                    `json:"statusMessage,omitempty"`
	InputRequests  map[string]map[string]any `json:"inputRequests,omitempty"`
	Result         map[string]any            `json:"result,omitempty"`
	Error          *TaskErrorPayload         `json:"error,omitempty"`
}

// TaskCreateRequest describes a validated tools/call deferred into a task.
type TaskCreateRequest struct {
	Caller         string
	Tool           string
	Operation      string
	Args           map[string]any
	IdempotencyKey string
	PollIntervalMs int
	TTLMs          int64
	Cancellable    bool
	StatusMessage  string
}

// TaskError is an error returned by a TaskSet that maps directly to a JSON-RPC
// error code on the wire.
type TaskError struct {
	Code    int
	Message string
	Data    any
}

func (e *TaskError) Error() string { return e.Message }

// TaskSet is the backend wired into Options.Tasks / EndpointOptions.Tasks for
// SEP-2663 (io.modelcontextprotocol/tasks).
type TaskSet interface {
	Create(ctx context.Context, req TaskCreateRequest) (CreateTaskResult, error)
	Get(ctx context.Context, caller, taskID string) (*TaskRecord, error)
	Update(ctx context.Context, caller, taskID string, inputResponses map[string]any) (TaskRecord, error)
	Cancel(ctx context.Context, caller, taskID string) (TaskRecord, error)
}

// RelatedTaskMeta builds the _meta correlation map binding a message to taskID.
func RelatedTaskMeta(taskID string) map[string]any {
	return map[string]any{RelatedTaskKey: map[string]any{"taskId": taskID}}
}

type storedTask struct {
	taskID         string
	caller         string
	tool           string
	operation      string
	argsCanonical  string
	idempotencyKey string
	status         string
	createdAt      time.Time
	lastUpdatedAt  time.Time
	expiresAt      time.Time
	pollIntervalMs int
	ttlMs          int64
	cancellable    bool
	statusMessage  string
	inputRequests  map[string]map[string]any
	inputResponses map[string]any
	result         map[string]any
	errPayload     *TaskErrorPayload
}

// MemoryTaskStoreOptions configures a MemoryTaskStore.
type MemoryTaskStoreOptions struct {
	Now         func() time.Time
	IDGenerator func() string
	OnUpdate    func(ctx context.Context, task TaskRecord, inputResponses map[string]any) error
	OnCancel    func(ctx context.Context, task TaskRecord) error
}

// MemoryTaskStore is an in-memory implementation of TaskSet enforcing caller
// isolation, TTL expiration, idempotency deduplication, and SEP-2663 state
// transitions.
type MemoryTaskStore struct {
	mu               sync.Mutex
	tasks            map[string]*storedTask
	idempotencyIndex map[string]string
	now              func() time.Time
	nextID           func() string
	onUpdate         func(ctx context.Context, task TaskRecord, inputResponses map[string]any) error
	onCancel         func(ctx context.Context, task TaskRecord) error
}

// NewMemoryTaskStore creates a new MemoryTaskStore.
func NewMemoryTaskStore(opts MemoryTaskStoreOptions) *MemoryTaskStore {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	idFn := opts.IDGenerator
	if idFn == nil {
		idFn = func() string {
			b := make([]byte, 16)
			_, _ = rand.Read(b)
			return "tsk_" + hex.EncodeToString(b)
		}
	}
	return &MemoryTaskStore{
		tasks:            map[string]*storedTask{},
		idempotencyIndex: map[string]string{},
		now:              nowFn,
		nextID:           idFn,
		onUpdate:         opts.OnUpdate,
		onCancel:         opts.OnCancel,
	}
}

// Create creates a new task or deduplicates against an existing live task with
// the same (caller, tool, idempotencyKey).
func (s *MemoryTaskStore) Create(_ context.Context, req TaskCreateRequest) (CreateTaskResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now().UTC()
	s.pruneExpiredLocked(now)

	argsCanonical := CanonicalJSON(req.Args)
	if req.IdempotencyKey != "" {
		dedupeKey := req.Caller + "\x00" + req.Tool + "\x00" + req.IdempotencyKey
		if existingID, ok := s.idempotencyIndex[dedupeKey]; ok {
			if existing, exists := s.tasks[existingID]; exists && existing.expiresAt.After(now) {
				if existing.argsCanonical != argsCanonical {
					return CreateTaskResult{}, &TaskError{
						Code:    invalidParams,
						Message: fmt.Sprintf("Idempotency key %q was already used with different arguments", req.IdempotencyKey),
					}
				}
				return CreateTaskResult{
					ResultType:     "task",
					TaskID:         existing.taskID,
					Status:         TaskStatusWorking,
					CreatedAt:      existing.createdAt.Format(time.RFC3339Nano),
					LastUpdatedAt:  existing.lastUpdatedAt.Format(time.RFC3339Nano),
					PollIntervalMs: existing.pollIntervalMs,
					TTLMs:          existing.ttlMs,
					StatusMessage:  existing.statusMessage,
				}, nil
			}
		}
	}

	pollMs := req.PollIntervalMs
	if pollMs <= 0 {
		pollMs = DefaultTaskPollInterval
	}
	ttlMs := req.TTLMs
	if ttlMs <= 0 {
		ttlMs = int64(DefaultTaskTTL / time.Millisecond)
	}
	taskID := s.nextID()
	st := &storedTask{
		taskID:         taskID,
		caller:         req.Caller,
		tool:           req.Tool,
		operation:      req.Operation,
		argsCanonical:  argsCanonical,
		idempotencyKey: req.IdempotencyKey,
		status:         TaskStatusWorking,
		createdAt:      now,
		lastUpdatedAt:  now,
		expiresAt:      now.Add(time.Duration(ttlMs) * time.Millisecond),
		pollIntervalMs: pollMs,
		ttlMs:          ttlMs,
		cancellable:    req.Cancellable,
		statusMessage:  req.StatusMessage,
	}
	s.tasks[taskID] = st
	if req.IdempotencyKey != "" {
		s.idempotencyIndex[req.Caller+"\x00"+req.Tool+"\x00"+req.IdempotencyKey] = taskID
	}
	return CreateTaskResult{
		ResultType:     "task",
		TaskID:         st.taskID,
		Status:         TaskStatusWorking,
		CreatedAt:      st.createdAt.Format(time.RFC3339Nano),
		LastUpdatedAt:  st.lastUpdatedAt.Format(time.RFC3339Nano),
		PollIntervalMs: st.pollIntervalMs,
		TTLMs:          st.ttlMs,
		StatusMessage:  st.statusMessage,
	}, nil
}

// Get returns the task record if it exists, belongs to caller, and has not expired.
func (s *MemoryTaskStore) Get(_ context.Context, caller, taskID string) (*TaskRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now().UTC()
	s.pruneExpiredLocked(now)
	st, ok := s.tasks[taskID]
	if !ok || st.caller != caller || !st.expiresAt.After(now) {
		return nil, nil
	}
	rec := st.toRecord()
	return &rec, nil
}

// Update submits inputResponses to an input_required task and resumes it.
func (s *MemoryTaskStore) Update(ctx context.Context, caller, taskID string, inputResponses map[string]any) (TaskRecord, error) {
	s.mu.Lock()
	now := s.now().UTC()
	s.pruneExpiredLocked(now)
	st, ok := s.tasks[taskID]
	if !ok || st.caller != caller || !st.expiresAt.After(now) {
		s.mu.Unlock()
		return TaskRecord{}, &TaskError{Code: invalidParams, Message: fmt.Sprintf("Unknown task: %q", taskID)}
	}
	if st.status != TaskStatusInputRequired || len(st.inputRequests) == 0 {
		status := st.status
		s.mu.Unlock()
		return TaskRecord{}, &TaskError{Code: invalidParams, Message: fmt.Sprintf("Task %q is not awaiting input (status: %s)", taskID, status)}
	}
	for key := range st.inputRequests {
		if _, exists := inputResponses[key]; !exists {
			s.mu.Unlock()
			return TaskRecord{}, &TaskError{Code: invalidParams, Message: fmt.Sprintf("Task %q requires input response for %q", taskID, key)}
		}
	}
	for key := range inputResponses {
		if _, exists := st.inputRequests[key]; !exists {
			s.mu.Unlock()
			return TaskRecord{}, &TaskError{Code: invalidParams, Message: fmt.Sprintf("Task %q did not request input %q", taskID, key)}
		}
	}
	copied := make(map[string]any, len(inputResponses))
	for k, v := range inputResponses {
		copied[k] = v
	}
	st.inputResponses = copied
	st.inputRequests = nil
	st.status = TaskStatusWorking
	st.lastUpdatedAt = now
	rec := st.toRecord()
	cb := s.onUpdate
	s.mu.Unlock()

	if cb != nil {
		if err := cb(ctx, rec, copied); err != nil {
			return TaskRecord{}, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, exists := s.tasks[taskID]; exists {
		return cur.toRecord(), nil
	}
	return rec, nil
}

// Cancel cooperatively cancels a working or input_required task.
func (s *MemoryTaskStore) Cancel(ctx context.Context, caller, taskID string) (TaskRecord, error) {
	s.mu.Lock()
	now := s.now().UTC()
	s.pruneExpiredLocked(now)
	st, ok := s.tasks[taskID]
	if !ok || st.caller != caller || !st.expiresAt.After(now) {
		s.mu.Unlock()
		return TaskRecord{}, &TaskError{Code: invalidParams, Message: fmt.Sprintf("Unknown task: %q", taskID)}
	}
	if st.status == TaskStatusCancelled {
		rec := st.toRecord()
		s.mu.Unlock()
		return rec, nil
	}
	if !st.cancellable {
		s.mu.Unlock()
		return TaskRecord{}, &TaskError{Code: invalidParams, Message: fmt.Sprintf("Task %q cannot be cancelled", taskID)}
	}
	if st.status == TaskStatusCompleted || st.status == TaskStatusFailed {
		status := st.status
		s.mu.Unlock()
		return TaskRecord{}, &TaskError{Code: invalidParams, Message: fmt.Sprintf("Task %q is already in terminal state %q", taskID, status)}
	}
	st.status = TaskStatusCancelled
	st.inputRequests = nil
	st.lastUpdatedAt = now
	rec := st.toRecord()
	cb := s.onCancel
	s.mu.Unlock()

	if cb != nil {
		if err := cb(ctx, rec); err != nil {
			return TaskRecord{}, err
		}
	}
	return rec, nil
}

// SetInputRequired transitions a task to input_required with pending requests.
func (s *MemoryTaskStore) SetInputRequired(taskID string, inputRequests map[string]map[string]any, statusMessage string) (TaskRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.tasks[taskID]
	if !ok {
		return TaskRecord{}, fmt.Errorf("mcp: unknown task %q", taskID)
	}
	st.status = TaskStatusInputRequired
	st.inputRequests = inputRequests
	if statusMessage != "" {
		st.statusMessage = statusMessage
	}
	st.lastUpdatedAt = s.now().UTC()
	return st.toRecord(), nil
}

// SetProgress updates a working task's statusMessage.
func (s *MemoryTaskStore) SetProgress(taskID, statusMessage string) (TaskRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.tasks[taskID]
	if !ok {
		return TaskRecord{}, fmt.Errorf("mcp: unknown task %q", taskID)
	}
	st.statusMessage = statusMessage
	st.lastUpdatedAt = s.now().UTC()
	return st.toRecord(), nil
}

// Complete marks a task completed with its terminal tool result.
func (s *MemoryTaskStore) Complete(taskID string, result map[string]any, statusMessage string) (TaskRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.tasks[taskID]
	if !ok {
		return TaskRecord{}, fmt.Errorf("mcp: unknown task %q", taskID)
	}
	st.status = TaskStatusCompleted
	st.inputRequests = nil
	st.result = result
	if statusMessage != "" {
		st.statusMessage = statusMessage
	}
	st.lastUpdatedAt = s.now().UTC()
	return st.toRecord(), nil
}

// Fail marks a task failed with a JSON-RPC error payload.
func (s *MemoryTaskStore) Fail(taskID string, payload TaskErrorPayload, statusMessage string) (TaskRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.tasks[taskID]
	if !ok {
		return TaskRecord{}, fmt.Errorf("mcp: unknown task %q", taskID)
	}
	st.status = TaskStatusFailed
	st.inputRequests = nil
	cp := payload
	st.errPayload = &cp
	if statusMessage != "" {
		st.statusMessage = statusMessage
	}
	st.lastUpdatedAt = s.now().UTC()
	return st.toRecord(), nil
}

func (s *MemoryTaskStore) pruneExpiredLocked(now time.Time) {
	for id, st := range s.tasks {
		if !st.expiresAt.After(now) {
			delete(s.tasks, id)
			if st.idempotencyKey != "" {
				delete(s.idempotencyIndex, st.caller+"\x00"+st.tool+"\x00"+st.idempotencyKey)
			}
		}
	}
}

func (st *storedTask) toRecord() TaskRecord {
	rec := TaskRecord{
		TaskID:         st.taskID,
		Status:         st.status,
		CreatedAt:      st.createdAt.Format(time.RFC3339Nano),
		LastUpdatedAt:  st.lastUpdatedAt.Format(time.RFC3339Nano),
		PollIntervalMs: st.pollIntervalMs,
		TTLMs:          st.ttlMs,
		StatusMessage:  st.statusMessage,
	}
	if st.status == TaskStatusInputRequired && len(st.inputRequests) > 0 {
		rec.InputRequests = st.inputRequests
	}
	if st.status == TaskStatusCompleted && st.result != nil {
		rec.Result = st.result
	}
	if st.status == TaskStatusFailed && st.errPayload != nil {
		cp := *st.errPayload
		rec.Error = &cp
	}
	return rec
}
