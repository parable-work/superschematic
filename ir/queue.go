package ir

import (
	"slices"
	"sort"
)

// QueueDef is a queue a DB service declares with `@queue` on a message
// class of its schema (docs/stack-model.md, section 8.8, D53). The class
// stays a type, the message: its fields are the message's, and the
// generated types declare it in every language. Its role is
// RoleEmbeddedStruct, so no generator makes a table of it as a table:
// sqlgen writes the queue's table instead, with a column per field and the
// columns a queue keeps (QueueColumns), and the DB's Go ORM enqueues and
// claims its messages.
//
// The decorator's arguments are all optional. Retries is a pointer, since
// zero retries is a choice the data forms must keep; the durations are
// empty unless set. The Queue* methods give each with its default.
type QueueDef struct {
	// Retries is how many times a message whose handler fails is handled
	// again before it is dead. Nil is DefaultQueueRetries.
	Retries *int `json:"retries,omitempty" yaml:"retries,omitempty"`

	// Backoff is how long a message that failed once waits before it is
	// due again, a duration of whole seconds as Go writes one (`30s`,
	// `5m`). Each failure after the first doubles the wait, up to
	// MaxBackoff: attempt n waits Backoff × 2^(n−1). Empty is
	// DefaultQueueBackoffSeconds.
	Backoff string `json:"backoff,omitempty" yaml:"backoff,omitempty"`

	// MaxBackoff caps the wait a failure doubles, a duration of whole
	// seconds, the backoff or more; equal to it, every failure waits the
	// backoff. Empty is DefaultQueueMaxBackoffSeconds, or the backoff when
	// that is longer.
	MaxBackoff string `json:"maxBackoff,omitempty" yaml:"maxBackoff,omitempty"`

	// Lease is how long a claim holds a message before it returns to
	// ready, unless the worker extends it, which it does while the
	// handler runs. Empty is DefaultQueueLeaseSeconds.
	Lease string `json:"lease,omitempty" yaml:"lease,omitempty"`

	// Retain is how long a done message stays in the table before a
	// worker removes it, a duration of whole seconds, zero or more. Zero
	// (`0s`) keeps none: completing a message removes it. Dead messages
	// stay whatever it says, for an operator. Empty is
	// DefaultQueueRetainSeconds.
	Retain string `json:"retain,omitempty" yaml:"retain,omitempty"`

	// Key names the field of the message that keys it (D80): a required
	// scalar field, whose column holds the key. Empty for a queue whose
	// messages have none, or whose key is several fields (Keys).
	Key string `json:"key,omitempty" yaml:"key,omitempty"`

	// Keys names the fields of a key over several fields (D80, amended),
	// two or more, each a required scalar field: two messages share a key
	// when they agree on every one. Empty for a queue with no key, or with
	// a key of one field, which Key names. KeyFields reads either.
	Keys []string `json:"keys,omitempty" yaml:"keys,omitempty"`

	// OnDuplicate is what an enqueue does when a ready message holds its
	// key (D80): QueueOnDuplicateAppend adds another message, Replace
	// overwrites the ready one, and Skip leaves it and adds none. Empty is
	// append. Replace and skip need a key.
	OnDuplicate string `json:"onDuplicate,omitempty" yaml:"onDuplicate,omitempty"`

	// Serialize holds the queue to one claim per key at a time (D80): a
	// claim takes no message whose key another claim holds, and of a key's
	// ready messages takes the first due. It needs a key.
	Serialize bool `json:"serialize,omitempty" yaml:"serialize,omitempty"`
}

// What an enqueue does when a ready message holds its key (D80).
const (
	// QueueOnDuplicateAppend adds another message, as a queue with no key
	// does: the default.
	QueueOnDuplicateAppend = "append"
	// QueueOnDuplicateReplace overwrites the ready message with the new
	// one: its fields, due at once, with no attempts and no last error.
	QueueOnDuplicateReplace = "replace"
	// QueueOnDuplicateSkip leaves the ready message as it is and adds
	// none.
	QueueOnDuplicateSkip = "skip"
)

// KeyFields are the fields of the message that key it, in the order the
// queue names them: Key alone, or Keys (D80). None for a queue with no key.
func (q *QueueDef) KeyFields() []string {
	switch {
	case q == nil:
		return nil
	case q.Key != "":
		return []string{q.Key}
	}
	return q.Keys
}

// HasKey reports whether the queue's messages have a key, of one field or
// of several.
func (q *QueueDef) HasKey() bool {
	return len(q.KeyFields()) > 0
}

// Dedupes reports whether the queue keeps at most one ready message per
// key: its onDuplicate is replace or skip.
func (q *QueueDef) Dedupes() bool {
	return q.HasKey() && (q.OnDuplicate == QueueOnDuplicateReplace || q.OnDuplicate == QueueOnDuplicateSkip)
}

// Serializes reports whether the queue holds one claim per key at a time.
func (q *QueueDef) Serializes() bool {
	return q.HasKey() && q.Serialize
}

// The defaults of a queue and a worker that leave an argument out (D53).
const (
	// DefaultQueueRetries handles a message six times in all before it is
	// dead.
	DefaultQueueRetries = 5

	// DefaultQueueBackoffSeconds is how long a message that failed once
	// waits before it is due again.
	DefaultQueueBackoffSeconds = 30

	// DefaultQueueMaxBackoffSeconds caps the wait a failure doubles: an
	// hour.
	DefaultQueueMaxBackoffSeconds = 60 * 60

	// DefaultQueueRetainSeconds is how long a done message stays before a
	// worker removes it: a week.
	DefaultQueueRetainSeconds = 7 * 24 * 60 * 60

	// DefaultQueueLeaseSeconds is how long a claim holds a message: a
	// worker that dies holding it gives it back within a minute.
	DefaultQueueLeaseSeconds = 60

	// DefaultWorkerConcurrency is how many messages a worker instance
	// handles at a time: one, so a handler need not be safe to run beside
	// itself unless its worker says so.
	DefaultWorkerConcurrency = 1

	// DefaultWorkerGraceSeconds is how long a worker told to stop lets the
	// handlers that run finish before it gives their messages back: eight
	// seconds, under the ten Cloud Run gives a container between SIGTERM
	// and SIGKILL.
	DefaultWorkerGraceSeconds = 8

	// DefaultWorkerInstances is how many instances of a worker an
	// environment runs unless its settings say otherwise.
	DefaultWorkerInstances = 1

	// DefaultWorkerDrainSeconds is how long each firing of the Cron
	// Trigger of a worker on Cloudflare Workers claims unless its settings
	// say otherwise (D92): within the minute between firings, with room
	// for the default grace.
	DefaultWorkerDrainSeconds = 50

	// MaxWorkerTickSeconds is the longest fallback tick interval a worker
	// may set: an hour, which bounds how late a retry, a delayed message
	// past the wake horizon, or one whose wake was lost runs.
	MaxWorkerTickSeconds = 60 * 60
)

// The modes a worker runs in (D145), which its settings in an environment
// choose.
const (
	// WorkerModePool keeps the worker's instances running, each polling
	// its queue: the default.
	WorkerModePool = "pool"

	// WorkerModeDrain runs the worker as a job: it claims as a pool's
	// instance does and exits 0 once no message was ready or held for its
	// idle time, so a queue that is empty runs nothing. Something starts
	// it: a platform's wake after an enqueue, and a tick on a schedule.
	WorkerModeDrain = "drain"
)

// DefaultWorkerIdleSeconds is how long a worker in drain mode waits with
// no message ready or held before it exits, unless its settings say
// otherwise (D145): long enough that a transaction that enqueued just
// before a wake has committed, and a burst's next message finds the
// worker still up.
const DefaultWorkerIdleSeconds = 30

// The environment variables a platform sets on a worker in drain mode
// (D145), which its entrypoint reads as it reads
// WorkerConcurrencyVariable: WorkerModeVariable is WorkerModeDrain,
// WorkerIdleSecondsVariable how long it waits idle before it exits, and
// WorkerSlotsVariable how many of it may run at once, each holding one of
// that many locks named for its queue. A worker with no WorkerModeVariable
// runs as a pool's instance.
const (
	WorkerModeVariable        = "WORKER_MODE"
	WorkerIdleSecondsVariable = "WORKER_IDLE_SECONDS"
	WorkerSlotsVariable       = "WORKER_SLOTS"
)

// QueueWakesVariable is the environment variable a platform sets on a
// deployable that may enqueue to the queue of a worker in drain mode
// (D145): a JSON object that maps each such queue, by its `@queue` class,
// to the wake that starts its worker, a QueueWake. A queue client reads it
// after an enqueue.
const QueueWakesVariable = "QUEUE_WAKES"

// QueueWake is how a queue client starts the worker of a queue after an
// enqueue (D145), as a platform gives it in QueueWakesVariable: an HTTP
// POST of an empty JSON object to URL, with a bearer token when Token
// says where one comes from; or, with Binding and no URL, the create of a
// run of the object the deployable holds under that binding, which waits
// until the message is due and drains the worker's queues (D151). It
// names no provider: the gcp target fills it with the Cloud Run job's run
// method and the metadata server's token, and the cloudflare target with
// the binding of the worker's Workflow.
type QueueWake struct {
	// URL is what the client POSTs to.
	URL string `json:"url,omitempty"`

	// Token is where the client reads the bearer token it sends, nil for a
	// wake that needs none.
	Token *QueueWakeToken `json:"token,omitempty"`

	// Binding names the deployable's binding whose create starts a run of
	// the worker (D151): a Workflow's on Cloudflare.
	Binding string `json:"binding,omitempty"`

	// HorizonMs overrides the default binding wake horizon (60s) when the
	// woken worker's fallback tick is longer than a minute, so delayed
	// messages and deadlines due before the next fallback tick still create
	// a sleeping Workflow wake. Zero uses the runtime's default (60s).
	HorizonMs int `json:"horizonMs,omitempty"`
}

// QueueWakeClass is the class a worker's bundle on Cloudflare Workers
// exports beside its scheduled handler (D151): a Workflow whose instance a
// wake creates, which sleeps until the message it was created for is due
// and runs one firing of the worker's drain. The server generator writes
// it into drain.ts and the cloudflare target names it.
const QueueWakeClass = "QueueWake"

// QueueWakeToken is where a wake's bearer token comes from: a GET of URL
// with Headers answers a JSON object whose `access_token` member is the
// token and whose `expires_in` member is how many seconds it lasts.
type QueueWakeToken struct {
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
}

// WorkerConcurrencyVariable is the environment variable a worker platform
// sets on each instance of a worker to the concurrency its environment
// gives it (ResolvedWorker.Concurrency), which the worker's entrypoint
// reads (runtime/http/go/worker.ConcurrencyVariable).
const WorkerConcurrencyVariable = "WORKER_CONCURRENCY"

// WorkerDrainSecondsVariable is the variable, a binding on Workers, the
// cloudflare target sets on a worker's Worker to how long each firing of
// its Cron Trigger claims, which its drain.ts reads (D92; the TypeScript
// runtime's ./worker workerDrainSeconds).
const WorkerDrainSecondsVariable = "WORKER_DRAIN_SECONDS"

// WorkerTickSecondsVariable is the variable, a binding on Workers, the
// cloudflare target sets on a drainer Worker when its fallback cron interval
// is longer than a minute: drain.ts drains until idle on Cron firings
// instead of polling the whole window, and schedules self-wakes for backlogs
// or upcoming messages due within the tick interval.
const WorkerTickSecondsVariable = "WORKER_TICK_SECONDS"

// WorkerSelfWakeVariable is the variable, a binding on Workers, the
// cloudflare target sets on a drainer Worker with a lengthened tick, or of
// more than one instance (#670), to the name of the service binding
// pointing to its own wake relay, so a firing can schedule a QueueWake
// Workflow for backlogs, retries, or upcoming deadlines without waiting for
// the next fallback cron, and start its other instances' claim loops.
const WorkerSelfWakeVariable = "WORKER_SELF_WAKE"

// WorkerInstancesVariable is the variable, a binding on Workers, the
// cloudflare target sets on a drainer Worker its environment runs on more
// than one instance to that count (#670): each firing of its Cron Trigger
// starts a run of the worker's Workflow, through the relay
// WorkerSelfWakeVariable names, for each instance past its own, so the
// firing runs that many claim loops (the TypeScript runtime's ./worker
// workerInstances and ./workers fanOutFiring).
const WorkerInstancesVariable = "WORKER_INSTANCES"

// The states of a queue's message, in its table's state column.
const (
	// QueueStateReady is a message that is due at its due time.
	QueueStateReady = "ready"
	// QueueStateClaimed is a message a worker holds until the claim
	// expires.
	QueueStateClaimed = "claimed"
	// QueueStateDone is a message a handler handled, which nothing changes
	// again: its updated_at is when it was done, by which a worker removes
	// it once the queue's retention passes.
	QueueStateDone = "done"
	// QueueStateDead is a message whose handler failed on every try,
	// which stays for an operator to read.
	QueueStateDead = "dead"
)

// The columns a queue's table keeps beside its message's, one per message
// field: the message's ID, its state, how many times a worker has claimed
// it, when it is next due, when the claim on it expires and the claim's
// token, the error of its last failed try, and when it was enqueued and
// last changed. No field of a message takes one of their names.
const (
	QueueColumnID             = "id"
	QueueColumnState          = "state"
	QueueColumnAttempts       = "attempts"
	QueueColumnDueAt          = "due_at"
	QueueColumnClaimExpiresAt = "claim_expires_at"
	QueueColumnClaimToken     = "claim_token"
	QueueColumnLastError      = "last_error"
	QueueColumnTraceparent    = "traceparent"
	QueueColumnCreatedAt      = "created_at"
	QueueColumnUpdatedAt      = "updated_at"
)

// QueueColumns are the columns a queue's table keeps beside its message's,
// in the table's order: the ID first, the rest after the message's.
func QueueColumns() []string {
	return []string{
		QueueColumnID, QueueColumnState, QueueColumnAttempts, QueueColumnDueAt, QueueColumnClaimExpiresAt,
		QueueColumnClaimToken, QueueColumnLastError, QueueColumnTraceparent, QueueColumnCreatedAt, QueueColumnUpdatedAt,
	}
}

// DeclaresIndex reports whether the class has an index of its author's: one
// the loader did not add (IndexDef.Origin). A queue's class declares none, and
// the loader indexes the deliveries of a database that keeps webhook
// endpoints (#821).
func (td *TypeDef) DeclaresIndex() bool {
	return slices.ContainsFunc(td.Indexes, func(idx IndexDef) bool { return idx.Origin == "" })
}

// QueueTableSuffix ends the name of a queue's table, which is its class's
// name in snake case, as sqlgen names a table, before it: OrderPlaced's is
// order_placed_queue.
const QueueTableSuffix = "_queue"

// Worker is a worker an API service declares with `@worker` on a class of
// its schema: a deployable that claims the messages of one queue and
// handles each with the API's Deps (docs/stack-model.md, section 8.8,
// D53). The class's name is the worker's, and the class holds nothing
// else, so a worker is no type: the loaders record it in Schema.Workers
// and in no other place, as they do a job (Job).
type Worker struct {
	// Name is the class's name: the method of the API's generated Workers
	// interface that handles a message.
	Name string `json:"name" yaml:"name"`

	// Comment stores the node-attached comment of the class declaration.
	Comment string `json:"comment,omitempty" yaml:"comment,omitempty"`

	// Queue is the name of the `@queue` class whose messages the worker
	// handles. It is a class of the DB service the API connects to, its
	// authDb or its one DB dependency, which the schema imports. A
	// behavior worker's is the first of its Queues (D103), which the
	// loader fills.
	Queue string `json:"queue,omitempty" yaml:"queue,omitempty"`

	// Queues are a behavior worker's queues: its table's deadlines, then
	// changes, then events, each when the database holds it (D103, D104).
	// The loader fills it with Queue, which is its first; the data forms
	// have no key for it.
	Queues []string `json:"queues,omitempty" yaml:"queues,omitempty" jsonschema:"-"`

	// Events are the events a behavior worker's event queue carries, each
	// handed to a method of the API's Workers (D104), in the order of the
	// table's uses and then of each declaration's events. The loader fills
	// it; the data forms have no key for it.
	Events []BehaviorWorkerEvent `json:"events,omitempty" yaml:"events,omitempty" jsonschema:"-"`

	// BoundSinks are a behavior worker's sinks (BehaviorWorker.Sinks) as
	// the loader resolved them (#1096), in the order of Events and, for one
	// event, its operation sinks in the order declared and then its host
	// sinks in the order declared. An event with one is dispatched by what
	// they say, and a TypeScript worker hands it to no method of the API's
	// Workers. The loader fills it; the data forms have no key for it.
	BoundSinks []*EventSinkBinding `json:"boundSinks,omitempty" yaml:"boundSinks,omitempty" jsonschema:"-"`

	// Concurrency is how many messages an instance handles at a time.
	// Zero is DefaultWorkerConcurrency; an environment's settings change
	// it.
	Concurrency int `json:"concurrency,omitempty" yaml:"concurrency,omitempty"`

	// Grace is how long a worker told to stop lets its running handlers
	// finish before it gives their messages back, a duration of whole
	// seconds. Empty is DefaultWorkerGraceSeconds.
	Grace string `json:"grace,omitempty" yaml:"grace,omitempty"`

	// MCP attaches the API's generated in-process MCP bridge onto
	// Deps.agents inside the worker's generated entrypoints (main.ts and
	// Cloudflare drain.ts), so worker handlers can invoke
	// deps.agents.userMcpTools(...) without building a second router (#793).
	MCP bool `json:"mcp,omitempty" yaml:"mcp,omitempty"`

	// BehaviorWorker is @behaviorWorker(Type, options) (D103): the worker
	// runs the table's behavior queues through the behaviors' core, by a
	// handler the API's generator writes; the API's Workers has no method
	// for it but one per event its table's behaviors emit (Events, D104).
	// The loader fills Queues with the table's deadline queue, change queue
	// and event queue, and Queue with the first.
	BehaviorWorker *BehaviorWorkerConfig `json:"behaviorWorker,omitempty" yaml:"behaviorWorker,omitempty"`

	// Origin is [OriginBehavior] once the loader filled Queue from
	// BehaviorWorker; the data forms have no key for it.
	Origin string `json:"origin,omitempty" yaml:"origin,omitempty" jsonschema:"-"`
}

// BehaviorWorkerEvent is an event a use of a behavior worker's table emits
// (D104), which the worker's event queue carries and a method of the API's
// Workers handles: the use, its member, its behavior, the event's kind, the
// Workers method, and the API types of the event and its payload, which the
// loader adds.
type BehaviorWorkerEvent struct {
	Use         string `json:"use" yaml:"use"`           // Schedules
	Member      string `json:"member" yaml:"member"`     // schedules (behaviorlayout.UseMember)
	Behavior    string `json:"behavior" yaml:"behavior"` // Schedules
	Kind        string `json:"kind" yaml:"kind"`         // run
	Method      string `json:"method" yaml:"method"`     // ProblemWakeUpsSchedulesRun
	Event       string `json:"event" yaml:"event"`       // ProblemSchedulesRunEvent
	Payload     string `json:"payload" yaml:"payload"`   // ProblemSchedulesRunPayload
	Description string `json:"description,omitempty" yaml:"description,omitempty"`
}

// BehaviorWorkerConfig is what @behaviorWorker names (D103): the table
// whose behaviors' queues the worker runs, and the permissions its
// commands hold.
type BehaviorWorkerConfig struct {
	// Type is the table, as the API imports it from its database.
	Type string `json:"type" yaml:"type"`

	// Permissions are the permissions the worker's commands hold, which
	// the core checks a move's permission against (a Workflow transition's
	// that a Timers deadline's then makes). None unless set.
	Permissions []string `json:"permissions,omitempty" yaml:"permissions,omitempty"`

	// Sinks bind the events the table's behaviors emit to targets the
	// schema names, with no method of the project's (#1096): each an
	// operation of the schema or a named host sink. None unless set.
	Sinks []*EventSink `json:"sinks,omitempty" yaml:"sinks,omitempty"`
}

// BehaviorWorkerSubject is the subject a behavior worker's commands run as
// (D103): the API service's name and the worker's class, so a deadline
// runs as the system, not a user.
func BehaviorWorkerSubject(api, worker string) string { return api + "/" + worker }

// Worker returns the worker named name, or nil.
func (s *Schema) Worker(name string) *Worker {
	for _, worker := range s.Workers {
		if worker != nil && worker.Name == name {
			return worker
		}
	}
	return nil
}

// Queues returns the schema's `@queue` classes, sorted by name.
func (s *Schema) Queues() []*TypeDef {
	var out []*TypeDef
	for _, td := range s.Types {
		if td != nil && td.Queue != nil {
			out = append(out, td)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// WorkerDeployableName names the deployable of worker of the API service
// api as a job's is named (JobDeployableName): the API's name, a hyphen,
// and the worker's name in kebab case (`shop-orders-fulfil-orders`).
func WorkerDeployableName(api, worker string) string {
	return JobDeployableName(api, worker)
}
