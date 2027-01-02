package rules

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The adapter of the behaviors' pure core (D103): the one host every Go
// database runs it through, generic and small, which holds no behavior's
// name. Execute runs one command inside the caller's transaction, as the
// core's README (runtime/engine/rust/rules/README.md, "The host loop" and
// "The adapter") says a host does: it runs the core with the answers it
// has; for a step's reads it reads each row by its key through the store
// (ReadRow), a soft-deletable table's live rows alone, and answers; for a
// step's locks it takes each lock and records it; and for a done step it
// returns the refusal or applies the change set whole, every row write
// fenced on the version the change set expects it at. On Postgres a lock is
// pg_advisory_xact_lock on a hash of the key, which the transaction holds
// until it ends. SQLite takes none, so there the unit first checks that
// each read made under a lock still answers as it did (LocksFenced): of two
// commands that take one key, the second then runs again over the first's
// writes. When a fenced write finds its row moved, or a check its read
// changed, the unit applies nothing, the adapter forgets its answers and
// runs the command again from fresh state with the same request id, up to
// MaxAttempts runs, and then refuses it as busy. A kind of read, step or
// write it does not know (the core's enums are open) refuses the command as
// internal.
//
// A soft-deletable table's deleted rows are the core's to read and write
// too (#1360). A row read, and a walk below a row, asks for the soft-deleted
// ones in place of the live with Deleted; a walk above or below a row by an
// own field that holds the key of a row of the same type (readWalk) is one
// recursive statement, whose rows the caller's filter leaves out hide none
// beyond them. A delete, a restore (RunRestore) and a purge write every row
// the change set names, those a use takes along with the command's own among
// them: each delete of the command's type takes the caller's soft-delete
// stamp, a restore clears it, and a purge deletes a soft-deleted row for
// good. A deadline that purges stays armed on the row a soft delete keeps,
// and a worker runs it on that row, so nothing here asks for a live row
// first; on a row that is live again, or gone, the core answers no change
// and the message is spent.
//
// A change set's events, those a behavior emits about a row (Cx::emit,
// D104), are written to their row's table's event queue (the layout's
// Events) in the unit, after the sub-table rows, each with the command's
// time, and kept when the row is deleted, since the app may still need to
// hear them; one of a row whose table keeps no event queue refuses the
// command as internal. A behavior worker hands each message to the
// project's handler, spending it in the handler's transaction
// (SpendEvent).
//
// A change set's sub-table rows are rows of the tables the layout names
// for each use's declared tables, and its deadlines messages of the
// table's deadline queue (D103): an arm replaces the live message of its
// row, use and name, a clear deletes it, and a row's delete deletes all of
// its messages but those its own change set arms and, hard, its sub-table
// rows. A deadline command spends
// the arming it runs in the unit that applies its change set, right after
// the row writes and before the deadline changes, so a deadline the fired
// command arms again survives it: a worker's run (RunDeadline with a
// claim) by completing its claimed message, any other run by deleting the
// message armed at the time it names, which it reads before each run. The
// queue message is the only record of an arming, so the host, not the
// core, checks that a deadline is still armed.
//
// A change command runs the uses that hear a write of a row, whoever made
// it, as the table's change queue hands it over (RunChange): its unit
// spends the claimed message after the row writes, as a deadline's does,
// and a row the core found gone deletes what no row of its key keeps.
//
// A command without a row, an operation of a use on the table as a whole
// (D104, RunTableOperation), runs through the same loop: it names no key,
// so the adapter reads no row of its own and its change set holds only the
// rows the operation's calls on them wrote, each fenced on its version; a
// run that writes nothing applies nothing. A read across a table (D104)
// reads one page of a type's live rows at a time, each own field the
// request names held to its value by equality, the one rule over a table's
// rows the adapter learns, and each row's rows of the sub-tables it names,
// one query per sub-table per page.
//
// On a host with a formula evaluator (Host.Formulas, SettleFormulasWith), the
// rows a unit left with a stale formula that gives its source are settled
// once the unit applied, in the same transaction (settleStale, #1314).
//
// A generated repository calls it: each use's operations run
// RunOperation, or RunTableOperation for one of the table, and a table
// that composes behaviors creates, updates and deletes its rows through
// the core (RunCreate, RunUpdate, RunDelete) so its uses' initializers,
// guards and validation run, and binds in an upsert's insert the owned
// fields the core's create of each row gives it (PrepareCreate). A
// behavior worker's handler runs each due deadline with
// RunDeadline and each change of its table with RunChange, and spends each
// event it hands to the project's handler with SpendEvent. A hand-written
// server runs Execute on a store of its own transaction. The owned columns
// and the sub-tables are read-only in a repository's inputs; a raw SQL
// write of one is never refused (D103), and the change queue hears it.

const (
	// MaxAttempts is how many times Execute runs a command whose row moved
	// before it refuses it as busy (D103).
	MaxAttempts = 8
	// MaxRounds is how many runs of one attempt Execute makes before it
	// refuses a run still asking as internal, the core's MAX_ROUNDS.
	MaxRounds = 256
)

// Host is what a command runs with: per transaction.
type Host struct {
	// Core is the core the command runs on; nil is Native().
	Core Core
	// Layout maps the core's logical names onto tables and columns.
	Layout *Layout
	// Store is the caller's transaction.
	Store Store
	// Now is the time a command the wrappers build runs at, in epoch
	// milliseconds; time.Now().UnixMilli() when nil.
	Now func() int64
	// Request is a request id unique per command; a random UUID's
	// hyphenated text when nil.
	Request func() string
	// Wake wakes the worker of a behavior queue (D145, D151): once a
	// command's unit has applied, before the caller's transaction commits,
	// Execute calls it with the `@queue` class of each queue the unit gave
	// a message its worker should not wait for its next start to find,
	// each once: the event queue of each event, the deadline queue of each
	// deadline armed due within WakeHorizon of the command's time, and the
	// change queue of each row it wrote, every row a delete or a restore
	// took along among them, whose trigger writes the message, and the
	// search queue of each, a purge's alone (#1360).
	// The generated ORM gives the function its OnEnqueue was given, the
	// HTTP runtime's wake.Notifier's Enqueued, which sends a queue's at
	// most once in five seconds. It returns at once and fails nothing. Nil
	// wakes nothing.
	Wake func(queue string)
	// ReadFilter, when set, returns additional SQL WHERE conditions (and appends
	// their bound values to args, with placeholders numbered from offset+1) that
	// restrict a caller-scoped read (ReadRequest.AsCaller: a linked read's, e.g.,
	// Rollups' view, and a row read's, e.g., a Comments ref block's row) of
	// typeName to rows ctx's caller may read by the read table's @audience and
	// row access rules. Nil applies no extra filter.
	ReadFilter func(ctx context.Context, typeName string, args *[]any, offset int) ([]string, error)
	// WriteFilter is ReadFilter for a read of what the caller may write
	// (ReadRequest.Write beside AsCaller, #1360): the rows a delete or a
	// restore of the caller's reaches. A host that sets a ReadFilter and no
	// WriteFilter refuses such a read as internal, since it cannot tell a
	// row the caller may read from one it may write; a host with neither
	// answers every row.
	WriteFilter func(ctx context.Context, typeName string, args *[]any, offset int) ([]string, error)
	// PersistReceipt persists an accepted governance decision receipt inside
	// the caller's transaction right after the change set applies (#925).
	PersistReceipt func(ctx context.Context, receipt DecisionReceiptRecord) error
	// PersistRefusalReceipt persists a refused governance decision receipt in
	// an independent audit transaction when a gate vetoes with recordRefusals
	// enabled (#925).
	PersistRefusalReceipt func(ctx context.Context, receipt DecisionReceiptRecord) error
	// Signals hears the signals a command's unit sent (D77's primitive 2),
	// once the unit has applied, before the caller's transaction commits,
	// as the TypeScript adapter's onSignals does: the host holds them and
	// publishes them once the transaction commits, and drops them when it
	// rolls back (#1169). Layout.SignalRow names each one's row as a
	// subscription notice does. Nil drops them.
	Signals func(signals []Signal)
	// Formulas is an evaluator that runs the source of a Formulas field
	// (#1314) and who settles with it: a command that leaves a row with a
	// stale formula of a type that gives one settles it in the command's
	// own transaction. Nil takes the process's (SettleFormulasWith), and
	// with neither such a row stays stale until a host with one, or its own
	// code, settles it.
	Formulas *FormulaSettling

	// settle is whether the host runs a settle's own commands, which settle
	// nothing more.
	settle bool
}

// WakeHorizon is how far ahead of a command's time a deadline it arms
// wakes its worker (Host.Wake, D145): a worker in drain mode that found its
// queue idle waits for a message due within this long, the HTTP runtime's
// worker.DrainHorizon, and its tick finds one due later. Rust's adapter and
// the TypeScript runtime's HTTP wake look as far.
const WakeHorizon = 5 * time.Minute

func (h Host) core() Core {
	if h.Core == nil {
		return Native()
	}
	return h.Core
}

func (h Host) now() int64 {
	if h.Now == nil {
		return time.Now().UnixMilli()
	}
	return h.Now()
}

func (h Host) request() string {
	if h.Request == nil {
		return uuid.NewString()
	}
	return h.Request()
}

// check refuses a host that cannot run a command: no layout or no store.
func (h Host) check() error {
	if h.Layout == nil {
		return errors.New("rules: the host has no layout")
	}
	if h.Store == nil {
		return errors.New("rules: the host has no store")
	}
	return nil
}

// ExecuteOptions is what Execute takes beside the command.
type ExecuteOptions struct {
	// OwnColumns are the own columns of the command's own row as the
	// store binds them, by column: a repository's encoding of its input
	// (the driver's values, audit stamps among them), bound in place of the
	// change set's own fields by a create's insert and an update's set,
	// columns sorted by name. Nil: the change set's own fields, converted
	// by the layout.
	OwnColumns map[string]any
	// CreatedColumns are the columns a create's insert binds in a row of the
	// command's type other than the command's own, by column, as the store
	// binds them: the createdBy and updatedBy a repository stamps, on the
	// rows an operation makes (Tree's copy, #1360). The change set's own
	// fields stand beside them. Nil for none.
	CreatedColumns map[string]any
	// Created, when set, is asked about the rows of the command's type an
	// applied command made beside its own (Tree's copy, #1360), by their
	// keys as the store binds them: a repository holds them to what its
	// caller may create. Its error is Execute's, and the caller's
	// transaction rolls back with it. Not called for none.
	Created func(ctx context.Context, keys []any) error
	// NowColumns are the columns an update of the command's own row sets
	// to the database's clock (stampNow), after its own columns: the
	// updatedAt a repository stamps, which then comes from the clock its
	// insert's default read, whatever the host's says. A restore sets them
	// when it writes an own field of the row (#1360).
	NowColumns []string
	// SoftDelete are the columns a delete of a row of the command's type
	// sets in place of deleting it, by column, as the store binds them,
	// fenced on the version as the delete would be. Every row the command
	// deletes takes them, the ones its own row takes along too (#1360), so
	// all of them hold one time.
	SoftDelete map[string]any
	// RestoreClears are the columns a restore clears beside the layout's
	// deletedAt (#1360): the deletedBy a repository's delete stamped, on
	// every row the command restores. Nil for none.
	RestoreClears []string
	// Preconditions are the caller's preconditions (D16, D104), each use's
	// entry by its use id, added to the command's own, an entry here
	// standing in for the command's of the same use, as TypeScript's and
	// Rust's adapters merge them: what a repository's WithPreconditions
	// gives an update, a delete, a restore or an operation. The core refuses any other
	// command that presents one.
	Preconditions Preconditions
	// ExpectedVersion, when non-nil, fences an update, a delete or a
	// restore of the command's own row on that _version: Execute returns
	// ErrVersionConflict when the live row, or for a restore the
	// soft-deleted one (#1360), exists at another version, and the core's
	// not_found refusal when no such row holds the key.
	ExpectedVersion *int64
	// ListOps are concurrent-safe list deltas on an update command, by own
	// field name (#814): each entry's additions, removals and optional
	// length ceiling are resolved by the core against the live row inside
	// the optimistic-concurrency retry loop. Ignored on commands other than
	// update.
	ListOps map[string]ListOp
}

// ErrVersionConflict is returned by Execute when ExecuteOptions.ExpectedVersion
// is set and the command's own row exists at a different version.
var ErrVersionConflict = errors.New("rules: version conflict")

// CreateOptions is what a create through the core takes beside its own
// fields.
type CreateOptions struct {
	// ID is the key in its wire form; "" for one the adapter makes.
	ID string
	// Params are each use's create parameters, by use id.
	Params map[string]any
	// ExecuteOptions are ignored by PrepareCreate but for Preconditions,
	// which it presents for the core to refuse, as a create presenting any
	// is refused.
	ExecuteOptions
}

// Owned is a row's owned fields by use id, then declared name, as the core
// gives them.
type Owned map[string]map[string]json.RawMessage

// Result is what an applied command came to.
type Result struct {
	// Changes is the change set applied.
	Changes ChangeSet
	// Result is what the command returns: an operation's result; null for
	// the rest.
	Result json.RawMessage
	// Key is the command's row's key: a create's (the adapter's when it
	// named none); "" for define and publish, and for a command without a
	// row (D104).
	Key string
	// Attempts is how many times the command ran: 1 unless a row moved.
	Attempts int
}

// Execute runs one command on a type of the layout to its outcome, in the
// store's transaction: answers its reads, takes its locks, applies its
// change set whole with each row fenced on its version, and runs it again
// from fresh state when a row moved, up to MaxAttempts times. It returns a
// *Refusal for the core's refusal, a busy one after the last attempt or
// when the store's error wraps ErrBusy, and an internal one for a kind it
// does not know or a type the layout lacks; any other failure of the
// database is the store's error.
//
// A command with no request id gets one (host.Request), kept for every
// run; a create with no id gets one when its key is a UUID or a string,
// and is refused otherwise, since the change set names every row it writes
// by its key. A create of a key the table holds is refused as conflict, as
// the reference host refuses it.
//
// A deadline command runs only while its deadline is armed at the time it
// names: before each run the adapter reads the arming, refusing the
// command as not_found when none is armed at that time and as
// invalid_argument when it falls due after the command's time, and the
// unit spends the arming it read.
func Execute(ctx context.Context, host Host, typeName string, command Command, opts *ExecuteOptions) (*Result, error) {
	return execute(ctx, host, typeName, command, opts, nil)
}

// errClaimLost is what execute returns for a deadline command run for a
// claim the worker no longer holds: nothing applied.
var errClaimLost = errors.New("rules: the claim of the deadline's message is lost")

// execute is Execute, a deadline command spending claim's message in its
// unit when claim is set, in place of the arming at the time it names.
func execute(ctx context.Context, host Host, typeName string, command Command, opts *ExecuteOptions, claim *Claim) (*Result, error) {
	return executeWithSpend(ctx, host, typeName, command, opts, claim, new(Statement))
}

// Keep the exact message read on this attempt for RunDeadline. When a row
// or use is gone, the caller spends that message in a unit of its own.
func executeWithSpend(ctx context.Context, host Host, typeName string, command Command, opts *ExecuteOptions, claim *Claim, spend *Statement) (*Result, error) {
	if err := host.check(); err != nil {
		return nil, err
	}
	if opts == nil {
		opts = &ExecuteOptions{}
	}
	table, err := host.Layout.table(typeName)
	if err != nil {
		return nil, err
	}
	core := host.core()
	refused, err := host.Layout.refusalOf(core, typeName)
	if err != nil {
		return nil, err
	}
	if refused != nil {
		return nil, refused
	}
	run, err := prepared(host, table, command, opts)
	if err != nil {
		return nil, err
	}
	if err := refuseOwnedWrites(table, run); err != nil {
		return nil, err
	}
	if opts.ExpectedVersion != nil {
		if run.Action.Kind != ActionUpdate && run.Action.Kind != ActionDelete && run.Action.Kind != ActionRestore {
			return nil, Internal("expected version check is only supported on update, delete and restore commands")
		}
		if table.Version == "" {
			return nil, Internal("expected version check requires a version column on %s", typeName)
		}
	}
	deadline := run.Action.Kind == ActionDeadline
	if deadline && table.Deadlines == nil {
		return nil, Internal("a deadline %s.%s of %s ran, and the behaviors' layout gives %s no deadline queue", run.Action.UseID, run.Action.Name, typeName, typeName)
	}
	change := run.Action.Kind == ActionChange
	if change && claim != nil && table.Changes == nil {
		return nil, Internal("a change of %s ran for a claim of its change queue, and the behaviors' layout gives %s no change queue", typeName, typeName)
	}
	// claimed is the queue whose message claim is: the deadline queue's
	// for a deadline command, the change queue's for a change command.
	claimed := ""
	switch {
	case claim == nil:
	case deadline:
		claimed = table.Deadlines.Table
	case change:
		claimed = table.Changes.Table
	}
	if claimed != "" {
		*spend = claimSpend(host.Store.Dialect(), claimed, claim)
	}
	for attempt := 1; attempt <= MaxAttempts; attempt++ {
		if deadline && claim == nil {
			*spend, err = readDeadlineSpend(ctx, host.Store, table, run)
			if err != nil {
				return nil, busyOr(err, typeName, run, attempt)
			}
		}
		changes, reads, err := settle(ctx, host, core, table.Spec, run, opts.ExpectedVersion)
		if err != nil {
			var ref *Refusal
			if errors.As(err, &ref) && host.PersistRefusalReceipt != nil {
				if rec, ok := ExtractRefusalReceipt(ref); ok {
					_ = host.PersistRefusalReceipt(ctx, *rec)
				}
			}
			return nil, busyOr(err, typeName, run, attempt)
		}
		fences, err := fencesOf(ctx, host, reads)
		if err != nil {
			return nil, err
		}
		// A change another command goes on with keeps its message, which
		// goes back behind the ones that wait (#1315).
		spent := *spend
		if resume := resumeOf(changes.Result); change && claim != nil && resume != nil {
			spent = claimRest(host.Store.Dialect(), table.Changes, claim, resume)
		}
		statements, err := statementsOf(ctx, host, typeName, run, changes, opts, spent)
		if err != nil {
			return nil, busyOr(err, typeName, run, attempt)
		}
		applied, err := host.Store.Apply(ctx, append(fences, statements...))
		if err != nil {
			held, err := heldInDraft(table, run, err)
			if err != nil {
				return nil, busyOr(err, typeName, run, attempt)
			}
			// The refused unit is undone. The same merge again, its commit
			// put off for the database's reason, starts a run of its own.
			run, attempt = held, 0
			continue
		}
		if applied {
			if host.PersistReceipt != nil {
				for _, rec := range changes.Receipts {
					if err := host.PersistReceipt(ctx, rec); err != nil {
						return nil, err
					}
				}
			}
			if opts.Created != nil {
				keys, err := createdBeside(host.Layout, typeName, run, changes)
				if err != nil {
					return nil, err
				}
				if len(keys) > 0 {
					if err := opts.Created(ctx, keys); err != nil {
						return nil, err
					}
				}
			}
			wakeQueues(host, changes, run.Now)
			if host.Signals != nil && len(changes.Signals) > 0 {
				host.Signals(changes.Signals)
			}
			if settling := host.settling(); settling != nil {
				if err := settleStale(ctx, host, settling, staleRows(host.Layout, run, changes, reads), run.Now); err != nil {
					return nil, err
				}
			}
			result := changes.Result
			if len(result) == 0 {
				result = json.RawMessage(`null`)
			}
			return &Result{Changes: *changes, Result: result, Key: keyOfCommand(run), Attempts: attempt}, nil
		}
		if claimed != "" {
			// The unit moved: a fenced row, or the claim's completion found
			// its message gone. A claim the worker no longer holds is a
			// deadline another command moved, cleared or ran, or a message
			// another claim took after the lease ran out: nothing of it
			// runs.
			held, err := claimHeld(ctx, host.Store, claimed, claim)
			if err != nil {
				return nil, busyOr(err, typeName, run, attempt)
			}
			if !held {
				return nil, errClaimLost
			}
		}
	}
	return nil, BusyRefusal(typeName, run, MaxAttempts)
}

// createdBeside are the keys, as the store binds them, of the rows of
// typeName the change set creates other than the command's own.
func createdBeside(layout *Layout, typeName string, command Command, changes *ChangeSet) ([]any, error) {
	own := keyOfCommand(command)
	var keys []any
	for _, write := range changes.Rows {
		if write.Kind != RowCreate || write.Type != typeName || write.Key == nil || *write.Key == own {
			continue
		}
		table, err := layout.table(write.Type)
		if err != nil {
			return nil, err
		}
		key, err := keyValue(table, *write.Key)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// wakeQueues tells the host's Wake of what a unit that applied left a
// behavior or search worker (D145, D151, D155): each event, on its row's
// table's event queue; each deadline it armed due within WakeHorizon of now,
// on its table's deadline queue; each row it wrote, on its table's change
// queue and search indexing queue, a purge on the search queue alone, since
// the delete before it was heard already (#1360); and each sub-table row it wrote whose
// sub-table carries a search indexing queue (Comments messages). Each queue
// is qualified with "<database>/<queue>" when the layout names a database,
// and named once.
func wakeQueues(host Host, changes *ChangeSet, now int64) {
	if host.Wake == nil {
		return
	}
	table := func(typeName string) *Table { return host.Layout.Types[typeName] }
	qualify := func(queue string) string {
		if host.Layout.Database != "" && !strings.Contains(queue, "/") {
			return host.Layout.Database + "/" + queue
		}
		return queue
	}
	var queues []string
	for _, event := range changes.Events {
		if t := table(event.Row.Type); t != nil && t.Events != nil {
			queues = append(queues, qualify(t.Events.Queue))
		}
	}
	for _, deadline := range changes.Deadlines {
		if deadline.Kind != DeadlineArm || deadline.At-now > WakeHorizon.Milliseconds() {
			continue
		}
		if t := table(deadline.Row.Type); t != nil && t.Deadlines != nil {
			queues = append(queues, qualify(t.Deadlines.Queue))
		}
	}
	for _, row := range changes.Rows {
		if row.Kind == RowGone {
			continue
		}
		if t := table(row.Type); t != nil {
			if t.Changes != nil && row.Kind != RowPurge {
				queues = append(queues, qualify(t.Changes.Queue))
			}
			if t.SearchQueue != "" {
				queues = append(queues, qualify(t.SearchQueue))
			}
		}
	}
	for _, sub := range changes.SubRows {
		t := table(sub.Row.Type)
		if t == nil {
			continue
		}
		for i := range t.Uses {
			if t.Uses[i].ID != sub.UseID {
				continue
			}
			for j := range t.Uses[i].Tables {
				if t.Uses[i].Tables[j].Name == sub.Table && t.Uses[i].Tables[j].SearchQueue != "" {
					queues = append(queues, qualify(t.Uses[i].Tables[j].SearchQueue))
				}
			}
		}
	}
	woken := map[string]bool{}
	for _, queue := range queues {
		if !woken[queue] {
			host.Wake(queue)
			woken[queue] = true
		}
	}
}

// collaborativeMerges are the operations of a Collaborative that merge into
// the row's draft and then commit it.
var collaborativeMerges = map[string]bool{"applyUpdate": true, "editDocument": true, "annotate": true, "removeAnnotation": true, "repointLinks": true}

// deferCommitReason is the parameter by which a host tells such an operation
// to keep its merge in the draft, for the reason it gives. No caller may
// send it: an operation's schema has no member of the name.
const deferCommitReason = "_deferCommitReason"

// heldInDraft is what follows err, a unit's refusal by the store, for a
// Collaborative operation whose commit a constraint of the database refused:
// the core judges a draft by the schema, which does not say that a title is
// taken. A merge runs again with its commit put off, so what a person typed
// stays in the draft with the reason beside it, and an explicit commit is
// refused as an invalid draft (#697, #1348). Any other error is returned.
func heldInDraft(table *Table, run Command, err error) (Command, error) {
	var refused *ConstraintError
	if run.Action.Kind != ActionOperation || !errors.As(err, &refused) {
		return run, err
	}
	use := useOf(table, run.Action.UseID)
	if use == nil || use.Behavior != "Collaborative" {
		return run, err
	}
	reason := map[string]string{"code": "db_constraint", "message": refused.Message}
	if run.Action.Operation == "commit" {
		details, encodeErr := encodeValue(map[string]any{
			"useId":       run.Action.UseID,
			"behavior":    use.Behavior,
			"vetoCode":    "invalid_draft",
			"vetoDetails": map[string]any{"reasons": []any{reason}},
		})
		if encodeErr != nil {
			return run, err
		}
		return run, &Refusal{
			Code:    CodeVetoed,
			Status:  422,
			Class:   "RuleError",
			Message: "merged draft failed database constraint: " + refused.Message,
			Details: details,
		}
	}
	params := map[string]json.RawMessage{}
	if !collaborativeMerges[run.Action.Operation] || (len(run.Action.Params) > 0 && json.Unmarshal(run.Action.Params, &params) != nil) {
		return run, err
	}
	if _, put := params[deferCommitReason]; put {
		return run, err
	}
	encoded, encodeErr := encodeValue(reason)
	if encodeErr != nil {
		return run, err
	}
	params[deferCommitReason] = encoded
	if run.Action.Params, encodeErr = encodeValue(params); encodeErr != nil {
		return run, err
	}
	return run, nil
}

// busyOr is a store's error as a command returns it: the busy refusal,
// after the runs made so far, when it wraps ErrBusy (another's lock kept
// the store from the database, and nothing was written); the error itself
// otherwise.
func busyOr(err error, typeName string, command Command, attempts int) error {
	if errors.Is(err, ErrBusy) {
		refusal := BusyRefusal(typeName, command, attempts)
		refusal.fromStore = true
		var state interface{ SQLState() string }
		refusal.ended = errors.As(err, &state) && (state.SQLState() == "40001" || state.SQLState() == "40P01")
		return refusal
	}
	return err
}

// RunOperation runs an operation of a use on a row and returns its result.
// Nil params, or params that encode as null, are {}.
func RunOperation(ctx context.Context, host Host, typeName, key, useID, operation string, params any, caller Caller, opts *ExecuteOptions) (json.RawMessage, error) {
	raw := emptyObject
	if params != nil {
		encoded, err := encodeValue(params)
		if err != nil {
			return nil, fmt.Errorf("rules: encode the parameters of %s: %w", operation, err)
		}
		if !isNull(encoded) {
			raw = encoded
		}
	}
	command := commandOf(host, caller, Action{Kind: ActionOperation, Key: key, UseID: useID, Operation: operation, Params: raw})
	result, err := Execute(ctx, host, typeName, command, opts)
	if err != nil {
		return nil, err
	}
	return result.Result, nil
}

// RunRead reads the row key names through the core as caller (the core's
// read, D104's step 4, #713) and returns each use's fields it computes
// through its reads, by use id: a reader's own (Comments' unread). It runs
// no guard and writes nothing; a use with none is absent.
func RunRead(ctx context.Context, host Host, typeName, key string, caller Caller) (map[string]json.RawMessage, error) {
	command := commandOf(host, caller, Action{Kind: ActionRead, Key: key})
	result, err := Execute(ctx, host, typeName, command, nil)
	if err != nil {
		return nil, err
	}
	out := map[string]json.RawMessage{}
	if len(result.Result) == 0 || isNull(result.Result) {
		return out, nil
	}
	if err := json.Unmarshal(result.Result, &out); err != nil {
		return nil, fmt.Errorf("rules: the read of %s %s, %s: %w", typeName, key, result.Result, err)
	}
	return out, nil
}

// RunTableOperation runs an operation of a use on the table as a whole
// (D104), a command without a row, and returns its result. Nil params, or
// params that encode as null, are {}. The core refuses a command without a
// row that presents preconditions, so opts gives none for it.
func RunTableOperation(ctx context.Context, host Host, typeName, useID, operation string, params any, caller Caller, opts *ExecuteOptions) (json.RawMessage, error) {
	raw := emptyObject
	if params != nil {
		encoded, err := encodeValue(params)
		if err != nil {
			return nil, fmt.Errorf("rules: encode the parameters of %s: %w", operation, err)
		}
		if !isNull(encoded) {
			raw = encoded
		}
	}
	command := commandOf(host, caller, Action{Kind: ActionTableOperation, UseID: useID, Operation: operation, Params: raw})
	result, err := Execute(ctx, host, typeName, command, opts)
	if err != nil {
		return nil, err
	}
	return result.Result, nil
}

// RunCreate creates a row through the core, its uses' initializers,
// validation and guards run, and returns its key in its wire form.
func RunCreate(ctx context.Context, host Host, typeName string, own map[string]any, caller Caller, opts *CreateOptions) (string, error) {
	if opts == nil {
		opts = &CreateOptions{}
	}
	action, err := createAction(own, opts)
	if err != nil {
		return "", err
	}
	result, err := Execute(ctx, host, typeName, commandOf(host, caller, action), &opts.ExecuteOptions)
	if err != nil {
		return "", err
	}
	return result.Key, nil
}

// RunUpdate updates a row's own fields through the core with a merge
// patch (and optional concurrent-safe list deltas via opts.ListOps); a
// patch or list op that names an owned field is refused (invalid_instance).
func RunUpdate(ctx context.Context, host Host, typeName, key string, patch map[string]any, caller Caller, opts *ExecuteOptions) error {
	encoded, err := encodeValues(patch)
	if err != nil {
		return fmt.Errorf("rules: encode the patch of %s %s: %w", typeName, key, err)
	}
	var listOps map[string]ListOp
	if opts != nil && len(opts.ListOps) > 0 {
		listOps = opts.ListOps
	}
	_, err = Execute(ctx, host, typeName, commandOf(host, caller, Action{Kind: ActionUpdate, Key: key, Patch: encoded, ListOps: listOps}), opts)
	return err
}

// RunDelete deletes a row through the core, with the rows its uses take
// along (#1360), their guards run; opts.SoftDelete stamps each deleted in
// place of deleting it.
func RunDelete(ctx context.Context, host Host, typeName, key string, caller Caller, opts *ExecuteOptions) error {
	_, err := Execute(ctx, host, typeName, commandOf(host, caller, Action{Kind: ActionDelete, Key: key}), opts)
	return err
}

// RunRestore restores a soft-deleted row through the core (#1360), with the
// rows its uses bring back along with it, their guards run: each has the
// layout's deletedAt and opts.RestoreClears cleared, and the command's own
// row takes patch, a merge patch as an update's (the row's new parent, when
// its own is not live; nil for none). A key that holds no soft-deleted row,
// a live row's among them, is refused as not_found.
func RunRestore(ctx context.Context, host Host, typeName, key string, patch map[string]any, caller Caller, opts *ExecuteOptions) error {
	action := Action{Kind: ActionRestore, Key: key}
	if len(patch) > 0 {
		encoded, err := encodeValues(patch)
		if err != nil {
			return fmt.Errorf("rules: encode the patch of %s %s: %w", typeName, key, err)
		}
		action.Patch = encoded
	}
	_, err := Execute(ctx, host, typeName, commandOf(host, caller, action), opts)
	return err
}

// PrepareCreate runs a create of a row through the core to its change set
// and applies nothing: its uses' create parameters, validation, guards and
// initializers run, its reads are answered and its locks taken as Execute
// answers and takes them, and it returns the owned fields the change set
// gives the row, or the core's refusal. An upsert's insert binds them, so
// the row it inserts holds what a create would have given it, in the
// caller's transaction, which holds the locks. A create with no id runs
// with none, the key being the insert's to make. A change set that writes
// anything but the one row, or that reads under a lock a store fences
// (only its unit could check them), refuses the create as internal.
func PrepareCreate(ctx context.Context, host Host, typeName string, own map[string]any, caller Caller, opts *CreateOptions) (Owned, error) {
	if err := host.check(); err != nil {
		return nil, err
	}
	if opts == nil {
		opts = &CreateOptions{}
	}
	table, err := host.Layout.table(typeName)
	if err != nil {
		return nil, err
	}
	core := host.core()
	refused, err := host.Layout.refusalOf(core, typeName)
	if err != nil {
		return nil, err
	}
	if refused != nil {
		return nil, refused
	}
	action, err := createAction(own, opts)
	if err != nil {
		return nil, err
	}
	command := commandOf(host, caller, action)
	command.Preconditions = opts.Preconditions
	if err := refuseOwnedWrites(table, command); err != nil {
		return nil, err
	}
	changes, reads, err := settle(ctx, host, core, table.Spec, command, nil)
	if err != nil {
		return nil, busyOr(err, typeName, command, 1)
	}
	alone := len(changes.Rows) == 1 && changes.Rows[0].Kind == RowCreate && changes.Rows[0].Type == typeName
	if !alone || len(changes.SubRows) > 0 || len(changes.SharedRows) > 0 || len(changes.Events) > 0 || len(changes.Deadlines) > 0 {
		return nil, Internal("an upsert of %s inserts the row a create of the core gives it, and that create writes more than the row; create the row with a create of its own", typeName)
	}
	fences, err := fencesOf(ctx, host, reads)
	if err != nil {
		return nil, err
	}
	if len(fences) > 0 {
		return nil, Internal("an upsert of %s binds what a create of the core gives the row, and that create reads under a lock this store holds only in a unit of its own; create the row with a create of its own", typeName)
	}
	owned := Owned{}
	for useID, fields := range changes.Rows[0].Owned {
		owned[useID] = fields
	}
	return owned, nil
}

// ReadRow reads a row of a type by its key as the core reads it: its own
// fields and owned fields, each column with no value absent, and its
// version; nil, nil when the table has no such row, or none that is live.
func ReadRow(ctx context.Context, host Host, typeName, key string) (*Row, error) {
	if err := host.check(); err != nil {
		return nil, err
	}
	table, err := host.Layout.table(typeName)
	if err != nil {
		return nil, err
	}
	return readRow(ctx, host, table, ReadRequest{Kind: ReadKindRow, Type: typeName, Key: key})
}

// readRow answers a row read. One read as its caller (AsCaller, e.g., a
// Comments ref block's row) is the row when the caller may read it
// (Host.ReadFilter), or with Write may write it (Host.WriteFilter, #1360),
// and none when it may not, as for a key the table holds no row of. With
// Deleted the row is a soft-deleted one in place of a live one, and none
// for a table that keeps none.
func readRow(ctx context.Context, host Host, table *Table, request ReadRequest) (*Row, error) {
	store, key := host.Store, request.Key
	state := live(table)
	if request.Deleted {
		if table.Live == nil {
			return nil, nil
		}
		var err error
		if state, err = softDeleted(table); err != nil {
			return nil, err
		}
	}
	dialect := store.Dialect()
	bound, err := keyValue(table, key)
	if err != nil {
		return nil, err
	}
	values := []any{bound}
	where := fmt.Sprintf("%s = %s%s", quote(table.Key.Column), placeholder(dialect, 1), state)
	extra, err := callerConditions(ctx, host, request, &values)
	if err != nil {
		return nil, err
	}
	for _, condition := range extra {
		where += " AND (" + condition + ")"
	}
	text := fmt.Sprintf("SELECT %s FROM %s WHERE %s", strings.Join(rowSelect(table), ", "), quote(table.Table), where)
	rows, err := store.Query(ctx, text, values...)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return rowOf(table, rows[0], key)
}

// rowSelect is a row read's select list: each own column, each audit
// column, each use's owned column, each under an alias of its place so no
// two columns' names meet in the row, and the version.
func rowSelect(table *Table) []string {
	selected := make([]string, 0, len(table.Own)+len(table.Audit)+1)
	at := 0
	alias := func(column string) {
		selected = append(selected, fmt.Sprintf("%s AS c%d", quote(column), at))
		at++
	}
	for _, column := range ownAndAudit(table) {
		alias(column.Column)
	}
	for _, use := range table.Uses {
		for _, field := range use.Fields {
			alias(field.Column.Column)
		}
	}
	return append(selected, versionRead(table)+" AS v")
}

// versionRead is what a row read selects as its version: the version
// column, or 0 for a table the layout holds read-only, which composes no
// behavior and a use reads (D152).
func versionRead(table *Table) string {
	if table.Version == "" {
		return "0"
	}
	return quote(table.Version)
}

// rowOf is the row of key as the core reads it from the values of
// rowSelect's columns: its own fields, its audit fields among them (D104),
// and its owned fields, each column with no value absent, and its version.
func rowOf(table *Table, values []any, key string) (*Row, error) {
	want := len(table.Own) + len(table.Audit) + 1
	for _, use := range table.Uses {
		want += len(use.Fields)
	}
	if len(values) != want {
		return nil, Internal("a read of %s selected %d columns and the store gave %d", table.Type, want, len(values))
	}
	row := &Row{Own: map[string]json.RawMessage{}, Owned: map[string]map[string]json.RawMessage{}}
	at := 0
	for _, column := range ownAndAudit(table) {
		value, present, err := fromColumn(values[at], column, table)
		if err != nil {
			return nil, err
		}
		if present {
			row.Own[column.Field] = value
		}
		at++
	}
	for _, use := range table.Uses {
		fields := map[string]json.RawMessage{}
		for _, field := range use.Fields {
			value, present, err := fromColumn(values[at], field.Column, table)
			if err != nil {
				return nil, err
			}
			if present {
				fields[field.Name] = value
			}
			at++
		}
		if len(fields) > 0 {
			row.Owned[use.ID] = fields
		}
	}
	version, err := versionOf(values[at])
	if err != nil {
		return nil, Internal("%s %s's version: %v", table.Type, key, err)
	}
	row.Version = version
	return row, nil
}

// ownAndAudit is the columns a row read holds among a row's own fields:
// each own column, then each audit column.
func ownAndAudit(table *Table) []Column {
	if len(table.Audit) == 0 {
		return table.Own
	}
	return append(append(make([]Column, 0, len(table.Own)+len(table.Audit)), table.Own...), table.Audit...)
}

// commandOf is the command a wrapper builds: the caller, the host's time
// and a request id of its own.
func commandOf(host Host, caller Caller, action Action) Command {
	return Command{Caller: caller, Now: host.now(), Action: action, Request: host.request()}
}

// createAction is a create's action from a wrapper's own fields and
// options.
func createAction(own map[string]any, opts *CreateOptions) (Action, error) {
	encodedOwn, err := encodeValues(own)
	if err != nil {
		return Action{}, fmt.Errorf("rules: encode a create's own fields: %w", err)
	}
	action := Action{Kind: ActionCreate, ID: opts.ID, Own: encodedOwn}
	if opts.Params != nil {
		params, err := encodeValues(opts.Params)
		if err != nil {
			return Action{}, fmt.Errorf("rules: encode a create's parameters: %w", err)
		}
		action.Params, err = json.Marshal(params)
		if err != nil {
			return Action{}, fmt.Errorf("rules: encode a create's parameters: %w", err)
		}
	}
	return action, nil
}

// encodeValues is each value as the core's JSON.
func encodeValues(values map[string]any) (map[string]json.RawMessage, error) {
	if values == nil {
		return nil, nil
	}
	out := make(map[string]json.RawMessage, len(values))
	for name, value := range values {
		encoded, err := encodeValue(value)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out[name] = encoded
	}
	return out, nil
}

// encodeValue is a Go value as the core's JSON: a json.RawMessage as it
// is, nil as null, any other as encoding/json writes it.
func encodeValue(value any) (json.RawMessage, error) {
	if raw, ok := value.(json.RawMessage); ok {
		if len(raw) == 0 {
			return json.RawMessage(`null`), nil
		}
		if !json.Valid(raw) {
			return nil, fmt.Errorf("%q is no JSON", raw)
		}
		return raw, nil
	}
	return json.Marshal(value)
}

// prepared is the command as every run of it runs: a request id, a
// create's key, and opts.Preconditions added to the command's own, use by
// use, the options' entry standing in for the command's of the same use.
func prepared(host Host, table *Table, command Command, opts *ExecuteOptions) (Command, error) {
	run := command
	if run.Request == "" {
		run.Request = host.request()
	}
	if len(opts.Preconditions) > 0 {
		merged := make(Preconditions, len(run.Preconditions)+len(opts.Preconditions))
		maps.Copy(merged, run.Preconditions)
		maps.Copy(merged, opts.Preconditions)
		run.Preconditions = merged
	}
	if len(opts.ListOps) > 0 && run.Action.Kind == ActionUpdate {
		merged := make(map[string]ListOp, len(run.Action.ListOps)+len(opts.ListOps))
		maps.Copy(merged, run.Action.ListOps)
		maps.Copy(merged, opts.ListOps)
		run.Action.ListOps = merged
	}
	if run.Action.Kind == ActionCreate && run.Action.ID == "" {
		key, err := newKey(table, host.now())
		if err != nil {
			return Command{}, err
		}
		run.Action.ID = key
	}
	return run, nil
}

// newKey is a key for a create that names none at now: a new UUID's wire form,
// of the key's version, or a random one's hyphenated text for a string key.
func newKey(table *Table, now int64) (string, error) {
	switch {
	case uuidTypes[table.Key.Type]:
		raw := uuid.New()
		if table.Key.UUIDVersion == 7 {
			// Version 7 (RFC 9562) is the milliseconds in 48 bits and the
			// version before random ones. The variant is version 4's.
			copy(raw[:6], binary.BigEndian.AppendUint64(nil, uint64(max(now, 0)))[2:])
			raw[6] = 0x70 | raw[6]&0x0f
		}
		return base62(new(big.Int).SetBytes(raw[:])), nil
	case table.Key.Type == "string":
		return uuid.NewString(), nil
	}
	return "", &Refusal{
		Code:    CodeInvalidArgument,
		Status:  400,
		Class:   "EngineError",
		Message: fmt.Sprintf("a create of %s names no key, and the adapter makes none for a key of type %s: pass the id", table.Type, table.Key.Type),
	}
}

// keyOfCommand is the key of a command's row: a create's id or the key it
// names; "" for a define or publish check and for a command without a row
// (D104).
func keyOfCommand(command Command) string {
	switch command.Action.Kind {
	case ActionCreate:
		return command.Action.ID
	case ActionUpdate, ActionDelete, ActionRestore, ActionOperation, ActionDeadline, ActionChange:
		return command.Action.Key
	}
	return ""
}

// refuseOwnedWrites refuses a create, an update or a restore whose own
// fields name a field a behavior owns under its field's IR name (statusEnteredAt), as
// the core refuses one that names a field anchor's own field (rule owned):
// only the behavior's operations change it. The anchor field itself is
// left to the core, which refuses it in its own words.
func refuseOwnedWrites(table *Table, command Command) error {
	var own map[string]json.RawMessage
	var listOps map[string]ListOp
	switch command.Action.Kind {
	case ActionCreate:
		own = command.Action.Own
	case ActionUpdate:
		own = command.Action.Patch
		listOps = command.Action.ListOps
	case ActionRestore:
		own = command.Action.Patch
	default:
		return nil
	}
	ownFields := map[string]bool{}
	for _, column := range table.Own {
		ownFields[column.Field] = true
	}
	var issues []ownedIssue
	for _, use := range table.Uses {
		for _, field := range use.Fields {
			_, named := own[field.Field]
			_, inListOps := listOps[field.Field]
			if (field.Value && use.Anchor != "") || ownFields[field.Field] || (!named && !inListOps) {
				continue
			}
			issues = append(issues, ownedIssue{
				Path:    field.Field,
				Rule:    "owned",
				Message: fmt.Sprintf("%s is behavior %s's field: only its operations change it", field.Field, use.Behavior),
			})
		}
	}
	if len(issues) == 0 {
		return nil
	}
	parts := make([]string, len(issues))
	for i, issue := range issues {
		parts[i] = issue.Path + ": " + issue.Message
	}
	details, err := json.Marshal(struct {
		Issues []ownedIssue `json:"issues"`
	}{issues})
	if err != nil {
		return fmt.Errorf("rules: encode the owned fields' issues: %w", err)
	}
	return &Refusal{
		Code:    CodeInvalidInstance,
		Status:  422,
		Class:   "InstanceValidationError",
		Message: table.Type + ": " + strings.Join(parts, "; "),
		Details: details,
	}
}

// settle runs the core until its outcome: it answers each read through
// the store, recording with it how many locks were held when it was made,
// and takes each lock asked for. It returns the change set and the answers
// the core decided on, or the core's refusal.
func settle(ctx context.Context, host Host, core Core, spec TypeSpec, command Command, expectedVersion *int64) (*ChangeSet, []Answered, error) {
	var reads []Answered
	var locks []string
	// Where the requests alike in their main members stand in reads: a
	// delete that takes a thousand rows along asks for some of each (#1360).
	known := map[string][]int{}
	for round := 0; round < MaxRounds; round++ {
		step, err := core.Run(spec, command, Answers{Reads: reads, Locks: locks})
		if err != nil {
			return nil, nil, err
		}
		switch {
		case step.Done != nil:
			switch outcome := step.Done; {
			case outcome.Refused != nil:
				return nil, nil, outcome.Refused
			case outcome.Changed != nil:
				return outcome.Changed, reads, nil
			default:
				return nil, nil, Internal("the core's outcome is of a kind the adapter does not take: %s", jsonText(outcome))
			}
		case step.Read != nil:
			for _, request := range step.Read {
				answer, rawSubRows, err := answerOf(ctx, host, request)
				if err != nil {
					return nil, nil, err
				}
				if expectedVersion != nil &&
					request.Kind == ReadKindRow &&
					request.Type == spec.Name &&
					request.Key == keyOfCommand(command) &&
					answer.Row != nil &&
					answer.Row.Version != *expectedVersion {
					return nil, nil, ErrVersionConflict
				}
				answered := Answered{Request: request, Answer: answer, Held: len(locks), rawSubRows: rawSubRows}
				replaced := false
				like := strings.Join([]string{string(request.Kind), request.Type, request.Key, request.UseID, request.Table, request.Value, request.After}, "\x00")
				for _, i := range known[like] {
					if sameRequest(reads[i].Request, request) {
						reads[i] = answered
						replaced = true
						break
					}
				}
				if !replaced {
					known[like] = append(known[like], len(reads))
					reads = append(reads, answered)
				}
			}
		case step.Lock != nil:
			for _, key := range step.Lock {
				if slices.Contains(locks, key) {
					continue
				}
				if err := host.Store.Lock(ctx, key); err != nil {
					return nil, nil, err
				}
				locks = append(locks, key)
			}
		default:
			return nil, nil, Internal("the core's step is of a kind the adapter does not take: %s", jsonText(step))
		}
	}
	return nil, nil, Internal("%s of %s: the run still asked for reads or locks after %d rounds", command.Action.name(), spec.Name, MaxRounds)
}

// sameCursor reports whether two walks go on after the same row.
func sameCursor(a, b *Cursor) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// sameRequest reports whether a and b ask for one read: each member alike,
// a read across a table's values and a sub-table read's condition (#588)
// by their JSON text.
func sameRequest(a, b ReadRequest) bool {
	if a.Kind != b.Kind || a.Type != b.Type || a.Key != b.Key || a.UseID != b.UseID || a.Table != b.Table ||
		a.Field != b.Field || a.Value != b.Value || a.After != b.After || a.Limit != b.Limit ||
		len(a.Equal) != len(b.Equal) || len(a.Where) != len(b.Where) || !slices.Equal(a.Tables, b.Tables) || !slices.Equal(a.Subjects, b.Subjects) || !slices.Equal(a.Agents, b.Agents) ||
		// A row read as deleted, or as the caller may write it, is another
		// read than the live row's of the same key (#1360).
		a.AsCaller != b.AsCaller || a.Write != b.Write || a.Deleted != b.Deleted || a.Depth != b.Depth || !sameCursor(a.Cursor, b.Cursor) ||
		a.Side != b.Side || !slices.Equal(a.Except, b.Except) ||
		a.Descending != b.Descending || !slices.Equal(a.Without, b.Without) {
		return false
	}
	for name, value := range a.Equal {
		other, ok := b.Equal[name]
		if !ok || compactText(value) != compactText(other) {
			return false
		}
	}
	for field, tests := range a.Where {
		others, ok := b.Where[field]
		if !ok || len(tests) != len(others) {
			return false
		}
		for test, operand := range tests {
			other, ok := others[test]
			if !ok || compactText(operand) != compactText(other) {
				return false
			}
		}
	}
	return true
}

// jsonText is a value's JSON, for a message.
func jsonText(value any) string {
	out, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprintf("%+v", value)
	}
	return string(out)
}

// answerOf is the answer to one of the core's reads, through the store; a
// kind of read the adapter does not take refuses the command as internal.
// A holding read and a read across a table are answered as a linked read is.
// When the read reads sub-table rows, the returned capture retains their
// raw cells for fenced checks on SQLite and D1 (fencesOf).
func answerOf(ctx context.Context, host Host, request ReadRequest) (Answer, *rawSubRowsCapture, error) {
	switch request.Kind {
	case ReadKindRow:
		table := host.Layout.Types[request.Type]
		if table == nil {
			return Answer{Kind: ReadKindRow}, nil, nil
		}
		row, err := readRow(ctx, host, table, request)
		if err != nil {
			return Answer{}, nil, err
		}
		return Answer{Kind: ReadKindRow, Row: row}, nil, nil
	case ReadKindHasRows:
		table := host.Layout.Types[request.Type]
		if table == nil {
			return Answer{Kind: ReadKindHasRows}, nil, nil
		}
		where := ""
		if table.Live != nil {
			where = fmt.Sprintf(" WHERE %s IS NULL", quote(table.Live.Column))
		}
		rows, err := host.Store.Query(ctx, fmt.Sprintf("SELECT 1 AS one FROM %s%s LIMIT 1", quote(table.Table), where))
		if err != nil {
			return Answer{}, nil, err
		}
		return Answer{Kind: ReadKindHasRows, HasRows: len(rows) > 0}, nil, nil
	case ReadKindSpec:
		table := host.Layout.Types[request.Type]
		if table == nil {
			return Answer{Kind: ReadKindSpec}, nil, nil
		}
		spec := table.Spec
		return Answer{Kind: ReadKindSpec, Spec: &spec}, nil, nil
	case ReadKindComposing:
		// The layout's types that compose the behavior, in name order: an
		// operation of the namespace runs over them (D77's primitive 3). The
		// layout is one database's and the table's API authorizes, so none is
		// left out (D103).
		names := slices.Sorted(maps.Keys(host.Layout.Types))
		specs := []TypeSpec{}
		for _, name := range names {
			spec := host.Layout.Types[name].Spec
			for _, use := range spec.Uses {
				if use.Behavior == request.Behavior {
					specs = append(specs, spec)
					break
				}
			}
		}
		return Answer{Kind: ReadKindComposing, Specs: specs}, nil, nil
	case ReadKindPermissions:
		held, err := readPermissions(ctx, host.Store, host.Layout.Permissions, request.Subjects, request.Agents)
		if err != nil {
			return Answer{}, nil, err
		}
		return Answer{Kind: ReadKindPermissions, Permissions: held}, nil, nil
	case ReadKindSubRows:
		table := host.Layout.Types[request.Type]
		if table == nil {
			return Answer{Kind: ReadKindSubRows, SubRows: []SubRow{}}, nil, nil
		}
		rows, raw, err := readSubRowsRaw(ctx, host.Store, table, request)
		if err != nil {
			return Answer{}, nil, err
		}
		return Answer{Kind: ReadKindSubRows, SubRows: rows}, &rawSubRowsCapture{subRows: raw}, nil
	case ReadKindCount:
		// How many of a row's sub-table rows meet a condition (#587),
		// counted in SQL: every test of the condition maps, since the core
		// has no rows to apply one the adapter left out to.
		table := host.Layout.Types[request.Type]
		if table == nil {
			return Answer{Kind: ReadKindCount}, nil, nil
		}
		count, err := countSubRows(ctx, host.Store, table, request.Key, request.UseID, request.Table, request.Where)
		if err != nil {
			return Answer{}, nil, err
		}
		return Answer{Kind: ReadKindCount, Count: count}, nil, nil
	case ReadKindSharedRow:
		// Each write of a shared row is held to the version it was read
		// at, so the read needs no check of its own under a lock.
		table, err := host.Layout.table(request.Type)
		if err != nil {
			return Answer{}, nil, err
		}
		row, err := readSharedRow(ctx, host.Store, table, request.UseID, request.Table, request.Key)
		if err != nil {
			return Answer{}, nil, err
		}
		return Answer{Kind: ReadKindSharedRow, SharedRow: row}, nil, nil
	case ReadKindLinked:
		table := host.Layout.Types[request.Type]
		if table == nil {
			return Answer{Kind: ReadKindLinked, Linked: &LinkedRows{Rows: []KeyedRow{}}}, nil, nil
		}
		linked, err := readLinked(ctx, host.Store, table, request, host.ReadFilter)
		if err != nil {
			return Answer{}, nil, err
		}
		return Answer{Kind: ReadKindLinked, Linked: linked}, nil, nil
	case ReadKindHolding:
		table := host.Layout.Types[request.Type]
		if table == nil {
			return Answer{Kind: ReadKindLinked, Linked: &LinkedRows{Rows: []KeyedRow{}}}, nil, nil
		}
		holding, err := readHolding(ctx, host.Store, table, request)
		if err != nil {
			return Answer{}, nil, err
		}
		return Answer{Kind: ReadKindLinked, Linked: holding}, nil, nil
	case ReadKindRows:
		table := host.Layout.Types[request.Type]
		if table == nil {
			return Answer{Kind: ReadKindLinked, Linked: &LinkedRows{Rows: []KeyedRow{}}}, nil, nil
		}
		rows, rawSubRows, err := readRows(ctx, host.Store, table, request)
		if err != nil {
			return Answer{}, nil, err
		}
		var capture *rawSubRowsCapture
		if len(rawSubRows) > 0 {
			capture = &rawSubRowsCapture{page: rawSubRows}
		}
		return Answer{Kind: ReadKindLinked, Linked: rows}, capture, nil
	case ReadKindNeighbor:
		table := host.Layout.Types[request.Type]
		if table == nil {
			return Answer{Kind: ReadKindLinked, Linked: &LinkedRows{Rows: []KeyedRow{}}}, nil, nil
		}
		neighbor, err := readNeighbor(ctx, host.Store, table, request)
		if err != nil {
			return Answer{}, nil, err
		}
		return Answer{Kind: ReadKindLinked, Linked: neighbor}, nil, nil
	case ReadKindAbove, ReadKindBelow:
		walked, err := readWalk(ctx, host, request)
		if err != nil {
			return Answer{}, nil, err
		}
		return Answer{Kind: ReadKindLinked, Linked: walked}, nil, nil
	default:
		return Answer{}, nil, Internal("the adapter answers no read of this kind: %s", jsonText(request))
	}
}

// fencesOf is the checks that hold a store whose locks are fenced to the
// reads a command made under a lock, each a condition the unit checks
// before its writes: a row read is still at the version read, a row read
// absent is still absent, a table read to have rows still has them or
// still none, each multi-row page read (linked, holding, rows) still holds
// the exact page read with each returned row at its version and no phantom
// inserts before its end, a walk above or below a row still answers the
// same rows at the same versions (walkFence, #1360), a neighbor read still
// finds the same row at its version, or none (neighborFence, #1360), and each
// sub-table read of a behavior that writes beside its rows still holds the exact sub-rows and values read. A
// read of a type the layout lacks, or of a spec, answers from the layout
// and needs none. Answers made before the latest lock are asked for again,
// so a command that takes a lock decides on reads made under it alone.
func fencesOf(ctx context.Context, host Host, reads []Answered) ([]Statement, error) {
	if host.Store.Locks() != LocksFenced {
		return nil, nil
	}
	dialect := host.Store.Dialect()
	var fences []Statement
	// The rows read under a lock, whose versions the checks below hold: one a
	// row read asked for, and each a walk answered (#1360).
	heldRows := map[rowID]bool{}
	for _, read := range reads {
		switch {
		case read.Held == 0:
		case read.Request.Kind == ReadKindRow:
			heldRows[rowID{read.Request.Type, read.Request.Key}] = true
		case (read.Request.Kind == ReadKindAbove || read.Request.Kind == ReadKindBelow) && read.Answer.Linked != nil:
			for _, keyed := range read.Answer.Linked.Rows {
				heldRows[rowID{read.Request.Type, keyed.Key}] = true
			}
		}
	}
	for _, read := range reads {
		if read.Held == 0 || read.Request.Kind == ReadKindSpec || read.Request.Kind == ReadKindComposing || read.Request.Kind == ReadKindPermissions {
			continue
		}
		table := host.Layout.Types[read.Request.Type]
		if table == nil {
			continue
		}
		switch {
		case read.Request.Kind == ReadKindNeighbor && read.Answer.Linked != nil:
			next, err := neighborFence(dialect, table, read.Request, read.Answer.Linked)
			if err != nil {
				return nil, err
			}
			fences = append(fences, next...)
		case (read.Request.Kind == ReadKindAbove || read.Request.Kind == ReadKindBelow) && read.Answer.Linked != nil:
			walked, err := walkFence(ctx, host, table, read.Request, read.Answer.Linked)
			if err != nil {
				return nil, err
			}
			fences = append(fences, walked...)
		case read.Request.Kind == ReadKindRow && read.Answer.Kind == ReadKindRow:
			state := live(table)
			if read.Request.Deleted {
				// A table with no soft delete holds no deleted row, whatever
				// is written.
				if table.Live == nil {
					continue
				}
				var err error
				if state, err = softDeleted(table); err != nil {
					return nil, err
				}
			}
			key, err := keyValue(table, read.Request.Key)
			if err != nil {
				return nil, err
			}
			if read.Answer.Row == nil {
				// A row read as the caller that answered none says the
				// caller reads no such row, not that the table holds none,
				// and is held by no check: whether the caller reads it is
				// read once.
				if read.Request.AsCaller {
					continue
				}
				found := fmt.Sprintf("SELECT 1 FROM %s WHERE %s = %s%s", quote(table.Table), quote(table.Key.Column), placeholder(dialect, 1), state)
				fences = append(fences, Statement{Text: "NOT EXISTS (" + found + ")", Values: []any{key}, Check: true})
				continue
			}
			if table.Version == "" {
				// A table the layout holds read-only (D152) is read at version 0.
				found := fmt.Sprintf("SELECT 1 FROM %s WHERE %s = %s%s", quote(table.Table), quote(table.Key.Column), placeholder(dialect, 1), state)
				fences = append(fences, Statement{Text: "EXISTS (" + found + ")", Values: []any{key}, Check: true})
				continue
			}
			found := fmt.Sprintf("SELECT 1 FROM %s WHERE %s = %s AND %s = %s%s", quote(table.Table), quote(table.Key.Column), placeholder(dialect, 1), quote(table.Version), placeholder(dialect, 2), state)
			fences = append(fences, Statement{Text: "EXISTS (" + found + ")", Values: []any{key, read.Answer.Row.Version}, Check: true})
		case read.Request.Kind == ReadKindHasRows && read.Answer.Kind == ReadKindHasRows:
			rows := "SELECT 1 FROM " + quote(table.Table)
			if table.Live != nil {
				rows += fmt.Sprintf(" WHERE %s IS NULL", quote(table.Live.Column))
			}
			not := ""
			if !read.Answer.HasRows {
				not = "NOT "
			}
			fences = append(fences, Statement{Text: not + "EXISTS (" + rows + ")", Values: []any{}, Check: true})
		case read.Request.Kind == ReadKindSubRows && read.Answer.Kind == ReadKindSubRows:
			beside, err := writesBeside(host, read.Request.Type, read.Request.UseID)
			if err != nil {
				return nil, err
			}
			if beside {
				_, sub, err := subTableOf(table, read.Request.UseID, read.Request.Table)
				if err != nil {
					return nil, err
				}
				var rawRows []rawSubRow
				if read.rawSubRows != nil {
					rawRows = read.rawSubRows.subRows
				} else {
					rawRows, err = rawSubRowsFromAnswer(table, sub, dialect, read.Answer.SubRows)
					if err != nil {
						return nil, err
					}
				}
				subFences, err := subRowFences(dialect, table, sub, rawRows, read.Request)
				if err != nil {
					return nil, err
				}
				fences = append(fences, subFences...)
				continue
			}
			// A sub-table's rows change only with a write of their row,
			// which moves its version, so the check of the row's own read
			// under the lock holds them too (Stock's records, Calendar's
			// bookings, D103's step 4).
			if !heldRows[rowID{read.Request.Type, read.Request.Key}] {
				return nil, Internal("a read under a lock of sub-table rows of %s %s is held to its row's version, and the run read no row of it under the lock (D103)", read.Request.Type, read.Request.Key)
			}
		case read.Request.Kind == ReadKindCount && read.Answer.Kind == ReadKindCount:
			// A count under a lock (#587) is held to the number it read: the
			// unit's check counts the rows again, so a sub-row another writer
			// added or took moves the command, whether or not the write moved
			// its row's version.
			text, values, err := countStatement(dialect, table, read.Request.Key, read.Request.UseID, read.Request.Table, read.Request.Where)
			if err != nil {
				return nil, err
			}
			values = append(values, int64(read.Answer.Count))
			fences = append(fences, Statement{Text: fmt.Sprintf("(%s) = %s", text, placeholder(dialect, len(values))), Values: values, Check: true})
		case read.Request.Kind == ReadKindLinked && read.Answer.Kind == ReadKindLinked && read.Answer.Linked != nil:
			var column *Column
			for i := range table.Own {
				if table.Own[i].Field == read.Request.Field {
					column = &table.Own[i]
				}
			}
			if column == nil {
				return nil, Internal("%s has no own field %s in the behaviors' layout", table.Type, read.Request.Field)
			}
			encoded, err := json.Marshal(read.Request.Key)
			if err != nil {
				return nil, fmt.Errorf("rules: encode the key %q: %w", read.Request.Key, err)
			}
			bound, err := toColumn(encoded, *column, table, dialect)
			if err != nil {
				return nil, err
			}
			baseValues := []any{bound}
			baseConditions := []string{quote(column.Column) + " = " + placeholder(dialect, 1)}
			if table.Live != nil {
				baseConditions = append(baseConditions, quote(table.Live.Column)+" IS NULL")
			}
			if read.Request.After != "" {
				after, err := keyValue(table, read.Request.After)
				if err != nil {
					return nil, err
				}
				baseValues = append(baseValues, after)
				baseConditions = append(baseConditions, quote(table.Key.Column)+" > "+placeholder(dialect, len(baseValues)))
			}
			pf, err := pageFences(dialect, table, baseConditions, baseValues, read.Answer.Linked)
			if err != nil {
				return nil, err
			}
			fences = append(fences, pf...)
		case read.Request.Kind == ReadKindHolding && read.Answer.Kind == ReadKindLinked && read.Answer.Linked != nil:
			use := useOf(table, read.Request.UseID)
			if use == nil {
				return nil, Internal("%s has no use %s in the behaviors' layout", table.Type, read.Request.UseID)
			}
			field := fieldOf(use, read.Request.Field)
			if field == nil {
				return nil, Internal("%s's use %s (%s) has no field %s in the behaviors' layout", table.Type, read.Request.UseID, use.Behavior, read.Request.Field)
			}
			bound, err := toColumn(json.RawMessage(read.Request.Value), field.Column, table, dialect)
			if err != nil {
				return nil, err
			}
			baseValues := []any{bound}
			baseConditions := []string{quote(field.Column.Column) + " = " + placeholder(dialect, 1)}
			if table.Live != nil {
				baseConditions = append(baseConditions, quote(table.Live.Column)+" IS NULL")
			}
			if read.Request.After != "" {
				after, err := keyValue(table, read.Request.After)
				if err != nil {
					return nil, err
				}
				baseValues = append(baseValues, after)
				baseConditions = append(baseConditions, quote(table.Key.Column)+" > "+placeholder(dialect, len(baseValues)))
			}
			pf, err := pageFences(dialect, table, baseConditions, baseValues, read.Answer.Linked)
			if err != nil {
				return nil, err
			}
			fences = append(fences, pf...)
		case read.Request.Kind == ReadKindRows && read.Answer.Kind == ReadKindLinked && read.Answer.Linked != nil:
			names := slices.Sorted(maps.Keys(read.Request.Equal))
			var baseValues []any
			var baseConditions []string
			impossible := false
			for _, name := range names {
				var column *Column
				for i := range table.Own {
					if table.Own[i].Field == name {
						column = &table.Own[i]
					}
				}
				if column == nil {
					return nil, Internal("%s has no own field %s in the behaviors' layout", table.Type, name)
				}
				raw := read.Request.Equal[name]
				if isNull(raw) {
					baseConditions = append(baseConditions, quote(column.Column)+" IS NULL")
					continue
				}
				if uuidTypes[column.Type] && !column.List {
					var text string
					if json.Unmarshal(raw, &text) != nil {
						impossible = true
						break
					}
					if _, ok := uuidValue(text); !ok {
						impossible = true
						break
					}
				}
				value, err := toColumn(raw, *column, table, dialect)
				if err != nil {
					return nil, err
				}
				baseValues = append(baseValues, value)
				baseConditions = append(baseConditions, quote(column.Column)+" = "+placeholder(dialect, len(baseValues)))
			}
			if impossible {
				continue
			}
			if table.Live != nil {
				baseConditions = append(baseConditions, quote(table.Live.Column)+" IS NULL")
			}
			if read.Request.After != "" {
				after, err := keyValue(table, read.Request.After)
				if err != nil {
					return nil, err
				}
				baseValues = append(baseValues, after)
				baseConditions = append(baseConditions, quote(table.Key.Column)+" > "+placeholder(dialect, len(baseValues)))
			}
			pf, err := pageFences(dialect, table, baseConditions, baseValues, read.Answer.Linked)
			if err != nil {
				return nil, err
			}
			fences = append(fences, pf...)
			for _, ref := range read.Request.Tables {
				beside, err := writesBeside(host, read.Request.Type, ref.UseID)
				if err != nil {
					return nil, err
				}
				if !beside && table.Version != "" {
					continue
				}
				_, sub, err := subTableOf(table, ref.UseID, ref.Table)
				if err != nil {
					return nil, err
				}
				for _, keyed := range read.Answer.Linked.Rows {
					var rawRows []rawSubRow
					if read.rawSubRows != nil && read.rawSubRows.page != nil {
						rawRows = read.rawSubRows.page[rawSubRowKey{rowKey: keyed.Key, useID: ref.UseID, table: ref.Table}]
					} else {
						var decoded []SubRow
						if byUse := keyed.Tables[ref.UseID]; byUse != nil {
							decoded = byUse[ref.Table]
						}
						rawRows, err = rawSubRowsFromAnswer(table, sub, dialect, decoded)
						if err != nil {
							return nil, err
						}
					}
					subFences, err := subRowFences(dialect, table, sub, rawRows, ReadRequest{Kind: ReadKindSubRows, Type: table.Type, Key: keyed.Key, UseID: ref.UseID, Table: ref.Table})
					if err != nil {
						return nil, err
					}
					fences = append(fences, subFences...)
				}
			}
		}
	}
	return fences, nil
}

func fenceRawCell(dialect Dialect, cell any) any {
	if dialect == DialectSQLite {
		if t, ok := cell.(time.Time); ok {
			return isoText(t)
		}
	}
	return cell
}

func rawSubRowsFromAnswer(table *Table, sub *SubTable, dialect Dialect, rows []SubRow) ([]rawSubRow, error) {
	out := make([]rawSubRow, 0, len(rows))
	for _, row := range rows {
		fields := make([]any, len(sub.Fields))
		for i, field := range sub.Fields {
			raw, ok := row.Values[field.Name]
			if !ok {
				fields[i] = nil
				continue
			}
			v, err := toColumn(raw, field.Column, table, dialect)
			if err != nil {
				return nil, err
			}
			fields[i] = v
		}
		out = append(out, rawSubRow{key: row.Key, fields: fields})
	}
	return out, nil
}

func pageFences(dialect Dialect, table *Table, baseConditions []string, baseValues []any, page *LinkedRows) ([]Statement, error) {
	where := func(extra ...string) string {
		all := make([]string, 0, len(baseConditions)+len(extra))
		all = append(all, baseConditions...)
		all = append(all, extra...)
		if len(all) == 0 {
			return ""
		}
		return " WHERE " + strings.Join(all, " AND ")
	}
	// A row is held by its version, which every write of it moves. A table
	// the layout holds read-only (D152) has none, so nothing in a row says a
	// write changed what the core read of it: its rows are not held, and the
	// read is refused rather than checked by key and filter alone. A page of
	// no rows is held whole by the checks of what matches.
	if table.Version == "" && len(page.Rows) > 0 {
		return nil, Internal("a read under a lock of rows of %s, which has no version column, cannot be checked when the command writes: nothing in a row says it moved since (D103)", table.Table)
	}
	var fences []Statement
	for _, keyed := range page.Rows {
		boundKey, err := keyValue(table, keyed.Key)
		if err != nil {
			return nil, err
		}
		values := make([]any, 0, len(baseValues)+2)
		values = append(values, baseValues...)
		values = append(values, boundKey, keyed.Row.Version)
		extra := []string{
			quote(table.Key.Column) + " = " + placeholder(dialect, len(values)-1),
			quote(table.Version) + " = " + placeholder(dialect, len(values)),
		}
		fences = append(fences, Statement{
			Text:   fmt.Sprintf("EXISTS (SELECT 1 FROM %s%s)", quote(table.Table), where(extra...)),
			Values: values,
			Check:  true,
		})
	}
	if len(page.Rows) == 0 {
		not := "NOT "
		if page.More {
			not = ""
		}
		values := append([]any(nil), baseValues...)
		if values == nil {
			values = []any{}
		}
		fences = append(fences, Statement{
			Text:   fmt.Sprintf("%sEXISTS (SELECT 1 FROM %s%s)", not, quote(table.Table), where()),
			Values: values,
			Check:  true,
		})
		return fences, nil
	}
	if page.More {
		lastKey, err := keyValue(table, page.Rows[len(page.Rows)-1].Key)
		if err != nil {
			return nil, err
		}
		countValues := make([]any, 0, len(baseValues)+2)
		countValues = append(countValues, baseValues...)
		countValues = append(countValues, lastKey, int64(len(page.Rows)))
		fences = append(fences, Statement{
			Text: fmt.Sprintf("(SELECT COUNT(*) FROM %s%s) = %s",
				quote(table.Table),
				where(quote(table.Key.Column)+" <= "+placeholder(dialect, len(baseValues)+1)),
				placeholder(dialect, len(baseValues)+2)),
			Values: countValues,
			Check:  true,
		})
		moreValues := make([]any, 0, len(baseValues)+1)
		moreValues = append(moreValues, baseValues...)
		moreValues = append(moreValues, lastKey)
		fences = append(fences, Statement{
			Text: fmt.Sprintf("EXISTS (SELECT 1 FROM %s%s)",
				quote(table.Table),
				where(quote(table.Key.Column)+" > "+placeholder(dialect, len(baseValues)+1))),
			Values: moreValues,
			Check:  true,
		})
		return fences, nil
	}
	countValues := make([]any, 0, len(baseValues)+1)
	countValues = append(countValues, baseValues...)
	countValues = append(countValues, int64(len(page.Rows)))
	fences = append(fences, Statement{
		Text:   fmt.Sprintf("(SELECT COUNT(*) FROM %s%s) = %s", quote(table.Table), where(), placeholder(dialect, len(baseValues)+1)),
		Values: countValues,
		Check:  true,
	})
	return fences, nil
}

// subRowFences is the checks under a lock of a read of a sub-table's rows
// of a row a beside-writing use made: that the rows that meet the read's
// condition (#588), every row without one, are as many as it read, and
// each as it read it. A page (#1360) is held the same way over the rows it
// covers: those past its After and, when it is full, up to its last row, so
// a row past the page moves nothing; a field it is without was not read and
// is not held.
func subRowFences(dialect Dialect, table *Table, sub *SubTable, rawRows []rawSubRow, read ReadRequest) ([]Statement, error) {
	boundRow, err := keyValue(table, read.Key)
	if err != nil {
		return nil, err
	}
	if len(rawRows) == 0 {
		clauses, binds, _, err := pageClauses(dialect, table, sub, read, 2)
		if err != nil {
			return nil, err
		}
		return []Statement{{
			Text:   fmt.Sprintf("NOT EXISTS (SELECT 1 FROM %s WHERE %s = %s%s)", quote(sub.Table), quote(sub.Row), placeholder(dialect, 1), andClauses(clauses)),
			Values: append([]any{boundRow}, binds...),
			Check:  true,
		}}, nil
	}
	clauses, binds, limit, err := pageClauses(dialect, table, sub, read, 3)
	if err != nil {
		return nil, err
	}
	if limit > 0 && len(rawRows) >= limit {
		through := "<="
		if read.Descending {
			through = ">="
		}
		binds = append(binds, fenceRawCell(dialect, rawRows[len(rawRows)-1].key))
		clauses = append(clauses, fmt.Sprintf("%s %s %s", subKeyOrder(dialect, sub), through, placeholder(dialect, 2+len(binds))))
	}
	fences := []Statement{{
		Text:   fmt.Sprintf("(SELECT COUNT(*) FROM %s WHERE %s = %s%s) = %s", quote(sub.Table), quote(sub.Row), placeholder(dialect, 1), andClauses(clauses), placeholder(dialect, 2)),
		Values: append([]any{boundRow, int64(len(rawRows))}, binds...),
		Check:  true,
	}}
	for _, raw := range rawRows {
		values := []any{boundRow, fenceRawCell(dialect, raw.key)}
		conds := []string{
			quote(sub.Row) + " = " + placeholder(dialect, 1),
			quote(sub.Key.Column.Column) + " = " + placeholder(dialect, 2),
		}
		for i, field := range sub.Fields {
			if slices.Contains(read.Without, field.Name) {
				continue
			}
			var cell any
			if i < len(raw.fields) {
				cell = raw.fields[i]
			}
			if cell == nil {
				conds = append(conds, quote(field.Column.Column)+" IS NULL")
				continue
			}
			values = append(values, fenceRawCell(dialect, cell))
			conds = append(conds, quote(field.Column.Column)+" = "+placeholder(dialect, len(values)))
		}
		fences = append(fences, Statement{
			Text:   fmt.Sprintf("EXISTS (SELECT 1 FROM %s WHERE %s)", quote(sub.Table), strings.Join(conds, " AND ")),
			Values: values,
			Check:  true,
		})
	}
	return fences, nil
}

// writesBeside reports whether a use's behavior writes beside its rows
// (D77's primitive 1), or through an operation of the namespace that
// writes (D77's primitive 3), which writes its use's sub-table rows beside
// the row as one beside it does: its sub-tables then change with no write
// of the row, so a read of them under a lock has no row's version to hold
// it to.
func writesBeside(host Host, typeName, useID string) (bool, error) {
	table := host.Layout.Types[typeName]
	if table == nil {
		return false, nil
	}
	behavior := ""
	for _, use := range table.Uses {
		if use.ID == useID {
			behavior = use.Behavior
		}
	}
	if behavior == "" {
		return false, nil
	}
	declarations, err := declarationsOf(host.core())
	if err != nil {
		return false, err
	}
	for _, declaration := range declarations {
		if declaration.Name != behavior {
			continue
		}
		for _, operation := range declaration.Operations {
			if operation.Beside || (operation.Scope == "namespace" && operation.Writes) {
				return true, nil
			}
		}
	}
	return false, nil
}

// live is the condition a fenced statement or a read adds for a
// soft-deletable table: the row is live.
func live(table *Table) string {
	if table.Live == nil {
		return ""
	}
	return fmt.Sprintf(" AND %s IS NULL", quote(table.Live.Column))
}

// statementsOf is the statements of a change set, in the unit's order
// (D103). First its row writes, in the change set's order: a create's
// insert of its key, own fields and owned columns, an update's set of the
// patch's own columns, its owned columns and the next version where the row
// is live and at the version expected, a delete where the row is live and at
// the version expected (for a row of the command's type a soft delete's set
// of opts.SoftDelete and the owned fields that land with it), a restore's
// set and a purge's delete where the row is soft-deleted and at the version
// expected (#1360), each fenced to change the rows it names, rows written
// alike together (heldWrite), and a gone row's deletes of what no row of its
// key keeps (goneStatements). Then a deadline command's spend of its arming
// (claim's message, or the message armed at the time it names), or a change
// command's of claim's message; the sub-table row writes; the events, each a
// message of its row's table's event queue (D104); for each row deleted its
// deadline messages and, on a hard delete and a purge, its sub-table rows;
// and last the deadline changes, so the deadline that purges a soft-deleted
// row stays armed (#1360). A sub-table row write of a row the change set
// deletes is left out, and so is a deadline change of one deleted for good
// and a clear of a soft-deleted one's; each sub-table row write is held to
// change one row; a deleted row's events are written. The command's own row
// binds its own columns from opts.OwnColumns when the caller encoded them,
// and an update of it sets opts.NowColumns to the database's clock; an
// update of another row's columns sets its table's UpdatedAt to that clock
// (#818). A create of another row of the command's type binds
// opts.CreatedColumns, the stamps of its creator (#1360). A create of a key
// the table holds is refused as conflict; an event
// of a row whose table keeps no event queue, and a kind of write the adapter
// does not know, refuse the command as internal.
func statementsOf(ctx context.Context, host Host, typeName string, command Command, changes *ChangeSet, opts *ExecuteOptions, spend Statement) ([]Statement, error) {
	dialect := host.Store.Dialect()
	commandKey := keyOfCommand(command)
	var statements []Statement
	// The rows the change set deletes, purges among them, in its order, and
	// whether each delete is for good.
	var deleted []deletedRow
	hard := map[rowID]bool{}
	remove := func(table *Table, key any, wire string, forGood bool) {
		id := rowID{table.Type, wire}
		if _, twice := hard[id]; !twice {
			deleted = append(deleted, deletedRow{table: table, key: key, hard: forGood})
		}
		hard[id] = forGood
	}
	// pending is the held write the last row write made or joined, whose
	// statements come when a row is written otherwise.
	var pending *heldWrite
	flush := func() error {
		if pending == nil {
			return nil
		}
		held, err := pending.statements(dialect)
		if err != nil {
			return err
		}
		statements = append(statements, held...)
		pending = nil
		return nil
	}
	hold := func(write *heldWrite) error {
		if pending != nil && pending.alike(write) {
			pending.rows = append(pending.rows, write.rows...)
			return nil
		}
		if err := flush(); err != nil {
			return err
		}
		pending = write
		return nil
	}
	// A shared table's rows first (D103's step 4): a concurrent writer that
	// moved one, or inserted it first, moves the unit here, before a row
	// write that a uniqueness over what the shared row counts (a label)
	// would refuse as an error; and every command takes their locks before
	// its rows'. A row's delete leaves them, and each write is held to one
	// row.
	for _, write := range changes.SharedRows {
		statement, err := sharedRowStatement(host.Layout, dialect, write)
		if err != nil {
			return nil, err
		}
		statements = append(statements, *statement)
	}
	for _, write := range changes.Rows {
		table, err := host.Layout.table(write.Type)
		if err != nil {
			return nil, err
		}
		var values []any
		bind := func(value any) string {
			values = append(values, value)
			return placeholder(dialect, len(values))
		}
		mine := write.Type == typeName && write.Key != nil && *write.Key == commandKey
		var encoded map[string]any
		if mine {
			encoded = opts.OwnColumns
		} else if write.Kind == RowCreate && write.Type == typeName {
			encoded = opts.CreatedColumns
		}
		switch write.Kind {
		case RowDelete, RowRestore, RowPurge:
		default:
			if err := flush(); err != nil {
				return nil, err
			}
		}
		switch write.Kind {
		case RowCreate:
			if write.Key == nil {
				return nil, Internal("a create of %s reached the adapter without a key", write.Type)
			}
			key, err := keyValue(table, *write.Key)
			if err != nil {
				return nil, err
			}
			found, err := host.Store.Query(ctx, fmt.Sprintf("SELECT 1 AS one FROM %s WHERE %s = %s", quote(table.Table), quote(table.Key.Column), placeholder(dialect, 1)), key)
			if err != nil {
				return nil, err
			}
			if len(found) > 0 {
				return nil, conflictRefusal(write.Type, *write.Key)
			}
			own, err := ownColumns(table, dialect, write.Own, encoded)
			if err != nil {
				return nil, err
			}
			owned, err := ownedColumns(table, dialect, write.Owned)
			if err != nil {
				return nil, err
			}
			assigned := append(append([]assignment{{table.Key.Column, key}}, own...), owned...)
			columns := make([]string, len(assigned))
			placeholders := make([]string, len(assigned))
			for i, a := range assigned {
				columns[i] = quote(a.column)
				placeholders[i] = bind(a.value)
			}
			statements = append(statements, Statement{
				Text:   fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", quote(table.Table), strings.Join(columns, ", "), strings.Join(placeholders, ", ")),
				Values: values,
				Expect: 1,
			})
		case RowUpdate:
			if write.Key == nil {
				return nil, Internal("an update of %s reached the adapter without a key", write.Type)
			}
			own, err := ownColumns(table, dialect, write.Own, encoded)
			if err != nil {
				return nil, err
			}
			owned, err := ownedColumns(table, dialect, write.Owned)
			if err != nil {
				return nil, err
			}
			sets := make([]string, 0, len(own)+len(owned)+len(opts.NowColumns)+1+len(table.Fences))
			assignedCols := make(map[string]bool, len(own)+len(owned)+len(opts.NowColumns))
			for _, a := range append(own, owned...) {
				sets = append(sets, quote(a.column)+" = "+bind(a.value))
				assignedCols[a.column] = true
			}
			if mine {
				for _, column := range opts.NowColumns {
					sets = append(sets, quote(column)+" = "+stampNow(dialect))
					assignedCols[column] = true
				}
			} else if table.UpdatedAt != "" && len(write.Own)+len(write.Owned) > 0 && !assignedCols[table.UpdatedAt] {
				// Another row a rule of the command writes (a Reactions
				// set or move through a link or on each row, #818, or an
				// operation a rule calls on it, #587) takes the clock a
				// repository's update stamps.
				sets = append(sets, quote(table.UpdatedAt)+" = "+stampNow(dialect))
				assignedCols[table.UpdatedAt] = true
			}
			// The version moves on with every write, the core's own: on
			// Postgres @optimistic's trigger sets it to the same value. A
			// table the layout holds read-only (D152) has none to move.
			sets = append(sets, versionBump(table)...)
			// Each @fenced counter covering an assigned column (or every
			// update when covers is empty) advances by one unless set itself.
			sets = append(sets, fenceBumps(table.Fences, assignedCols, len(sets) > 0)...)
			where, err := fencedWhere(table, *write.Key, write.ExpectedVersion, bind)
			if err != nil {
				return nil, err
			}
			statements = append(statements, Statement{
				Text:   fmt.Sprintf("UPDATE %s SET %s WHERE %s", quote(table.Table), strings.Join(sets, ", "), where),
				Values: values,
				Expect: 1,
			})
		case RowDelete:
			if write.Key == nil {
				return nil, Internal("a delete of %s reached the adapter without a key", write.Type)
			}
			key, err := keyValue(table, *write.Key)
			if err != nil {
				return nil, err
			}
			rows := []heldRow{{key: key, version: write.ExpectedVersion}}
			// Every row of the command's type takes the stamp, the rows its
			// own takes along too, so one delete is one time (#1360).
			if write.Type != typeName || opts.SoftDelete == nil {
				if err := hold(&heldWrite{table: table, rows: rows}); err != nil {
					return nil, err
				}
				remove(table, key, *write.Key, true)
				continue
			}
			owned, err := ownedColumns(table, dialect, write.Owned)
			if err != nil {
				return nil, err
			}
			sets := heldSets(table, assignedSets(append(sortedAssignments(opts.SoftDelete), owned...)))
			if err := hold(&heldWrite{table: table, sets: sets, rows: rows}); err != nil {
				return nil, err
			}
			remove(table, key, *write.Key, false)
		case RowRestore:
			if write.Key == nil {
				return nil, Internal("a restore of %s reached the adapter without a key", write.Type)
			}
			key, err := keyValue(table, *write.Key)
			if err != nil {
				return nil, err
			}
			sets, err := restoredSets(table, dialect, command, write, mine, write.Type == typeName, opts)
			if err != nil {
				return nil, err
			}
			if err := hold(&heldWrite{table: table, sets: sets, deleted: true, rows: []heldRow{{key: key, version: write.ExpectedVersion}}}); err != nil {
				return nil, err
			}
		case RowPurge:
			if write.Key == nil {
				return nil, Internal("a purge of %s reached the adapter without a key", write.Type)
			}
			key, err := keyValue(table, *write.Key)
			if err != nil {
				return nil, err
			}
			if err := hold(&heldWrite{table: table, deleted: true, rows: []heldRow{{key: key, version: write.ExpectedVersion}}}); err != nil {
				return nil, err
			}
			remove(table, key, *write.Key, true)
		case RowGone:
			if write.Key == nil {
				return nil, Internal("a gone row of %s reached the adapter without a key", write.Type)
			}
			gone, err := goneStatements(table, dialect, *write.Key, write.Keeps)
			if err != nil {
				return nil, err
			}
			statements = append(statements, gone...)
		default:
			return nil, Internal("the adapter takes no row write of this kind: %s", rawOrJSON(write))
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	// gone reports whether the change set deletes the row, and for good.
	gone := func(row RowRef) (gone, forGood bool) {
		if row.Key == nil {
			return false, false
		}
		forGood, gone = hard[rowID{row.Type, *row.Key}]
		return gone, forGood
	}

	if spend.Text != "" {
		statements = append(statements, spend)
	}

	for _, write := range changes.SubRows {
		if gone, _ := gone(write.Row); gone {
			continue
		}
		statement, err := subRowStatement(host.Layout, dialect, write)
		if err != nil {
			return nil, err
		}
		if statement != nil {
			statements = append(statements, *statement)
		}
	}

	for _, event := range changes.Events {
		statement, err := eventStatement(host.Layout, dialect, typeName, command, event)
		if err != nil {
			return nil, err
		}
		statements = append(statements, statement)
	}

	// The rows deleted, by table, so a thousand of them go in a few
	// statements (#1360).
	type keys struct {
		table     *Table
		all, hard []any
	}
	var byTable []*keys
	for _, d := range deleted {
		at := slices.IndexFunc(byTable, func(k *keys) bool { return k.table == d.table })
		if at < 0 {
			at = len(byTable)
			byTable = append(byTable, &keys{table: d.table})
		}
		byTable[at].all = append(byTable[at].all, d.key)
		if d.hard {
			byTable[at].hard = append(byTable[at].hard, d.key)
		}
	}
	for _, of := range byTable {
		if queue := of.table.Deadlines; queue != nil {
			statements = append(statements, deletesAmong(dialect, queue.Table, queue.RowKey, of.all)...)
		}
		// Deleted explicitly, since SQLite enforces no foreign key unless
		// the connection turned it on. A soft-deleted row keeps its
		// sub-table rows, its state for a restore, which no command reads
		// while it is not live.
		for _, use := range of.table.Uses {
			for _, sub := range use.Tables {
				statements = append(statements, deletesAmong(dialect, sub.Table, sub.Row, of.hard)...)
			}
		}
	}

	// Clears of one deadline that follow one another, which a restore writes
	// for every row it brings back, go together (#1360).
	var clears []any
	var cleared DeadlineChange
	var queue *Deadlines
	flushClears := func() {
		if len(clears) > 0 {
			statements = append(statements, deletesAmong(dialect, queue.Table, queue.RowKey, clears, assignment{queue.Use, cleared.UseID}, assignment{queue.Name, cleared.Name})...)
		}
		clears = nil
	}
	for _, change := range changes.Deadlines {
		if gone, forGood := gone(change.Row); gone && (forGood || change.Kind != DeadlineArm) {
			continue
		}
		if table := host.Layout.Types[change.Row.Type]; change.Kind == DeadlineClear && change.Row.Key != nil && table != nil && table.Deadlines != nil {
			key, err := keyValue(table, *change.Row.Key)
			if err != nil {
				return nil, err
			}
			if len(clears) > 0 && (queue != table.Deadlines || cleared.UseID != change.UseID || cleared.Name != change.Name) {
				flushClears()
			}
			queue, cleared = table.Deadlines, change
			clears = append(clears, key)
			continue
		}
		flushClears()
		more, err := deadlineStatements(host.Layout, dialect, change)
		if err != nil {
			return nil, err
		}
		statements = append(statements, more...)
	}
	flushClears()
	return statements, nil
}

// restoredSets are the sets of a restore's write (#1360): the row's own
// fields it lands and its owned ones, the layout's deletedAt cleared, and
// for a row of the command's type opts.RestoreClears. Only a restore that
// writes an own field moves updatedAt: any other leaves the row as its
// delete found it, as a repository's does.
func restoredSets(table *Table, dialect Dialect, command Command, write RowWrite, mine, ofType bool, opts *ExecuteOptions) ([]heldSet, error) {
	var encoded map[string]any
	if mine {
		encoded = restoredOwn(table, command, write.Own, opts.OwnColumns)
	}
	own, err := ownColumns(table, dialect, write.Own, encoded)
	if err != nil {
		return nil, err
	}
	owned, err := ownedColumns(table, dialect, write.Owned)
	if err != nil {
		return nil, err
	}
	stamps := len(own) > 0
	sets := assignedSets(append(own, owned...))
	if table.Live != nil {
		sets = append(sets, heldSet{column: table.Live.Column, sql: "NULL"})
	}
	if ofType {
		for _, column := range opts.RestoreClears {
			sets = append(sets, heldSet{column: column, sql: "NULL"})
		}
	}
	if stamps {
		var columns []string
		switch {
		case mine:
			// A use may set a field of its own, as Tree does for a row
			// whose parent is gone: that is no update of the caller's.
			if len(command.Action.Patch) > 0 {
				columns = opts.NowColumns
			}
		case table.UpdatedAt != "":
			columns = []string{table.UpdatedAt}
		}
		for _, column := range columns {
			if !slices.ContainsFunc(sets, func(set heldSet) bool { return set.column == column }) {
				sets = append(sets, heldSet{column: column, sql: stampNow(dialect)})
			}
		}
	}
	return heldSets(table, sets), nil
}

// restoredOwn is the caller's encoded columns of a restore, less those whose
// field a behavior set otherwise (#1360): the patch a use lands on the row
// it restores wins over the caller's own (a parent that is not live, set to
// none), where an update's caller has no such rival.
func restoredOwn(table *Table, command Command, own map[string]json.RawMessage, encoded map[string]any) map[string]any {
	if encoded == nil || command.Action.Kind != ActionRestore {
		return encoded
	}
	out := maps.Clone(encoded)
	for _, column := range table.Own {
		landed, ok := own[column.Field]
		if !ok {
			continue
		}
		if asked, ok := command.Action.Patch[column.Field]; !ok || !sameValue(landed, asked) {
			delete(out, column.Column)
		}
	}
	return out
}

// rowID names a row by its type and its key in the core's form.
type rowID struct{ typeName, key string }

// deletedRow is a row a change set deletes: its table, its key as its
// column binds it, and whether the delete is hard (not a soft delete's
// stamp).
type deletedRow struct {
	table *Table
	key   any
	hard  bool
}

// fencedWhere is the condition an update or a delete holds its row to: its
// key, the version the change set expects, and live.
func fencedWhere(table *Table, key string, version int64, bind func(any) string) (string, error) {
	bound, err := keyValue(table, key)
	if err != nil {
		return "", err
	}
	if table.Version == "" {
		return fmt.Sprintf("%s = %s%s", quote(table.Key.Column), bind(bound), live(table)), nil
	}
	return fmt.Sprintf("%s = %s AND %s = %s%s", quote(table.Key.Column), bind(bound), quote(table.Version), bind(version), live(table)), nil
}

// versionBump is the set that moves a row's version on with a write: none
// for a table the layout holds read-only (D152), which composes no
// behavior and has no version column; its repository's write runs through
// the core all the same, which writes its own fields alone.
func versionBump(table *Table) []string {
	if table.Version == "" {
		return nil
	}
	return []string{quote(table.Version) + " = " + quote(table.Version) + " + 1"}
}

// fenceBumps returns the SET assignments that advance @fenced counters on a
// row update or soft delete (D119): each fence covering an assigned column,
// or any update when Covers is empty and hasSets is true, unless the write
// assigns the fence column itself.
func fenceBumps(fences []Fence, assigned map[string]bool, hasSets bool) []string {
	var bumps []string
	for _, column := range fencesMoved(fences, assigned, hasSets) {
		bumps = append(bumps, quote(column)+" = "+quote(column)+" + 1")
	}
	return bumps
}

// fencesMoved are the columns of the fences a write moves, as fenceBumps
// sets them.
func fencesMoved(fences []Fence, assigned map[string]bool, hasSets bool) []string {
	if !hasSets {
		return nil
	}
	var moved []string
	for _, fence := range fences {
		if assigned[fence.Column] {
			continue
		}
		covered := len(fence.Covers) == 0
		for _, col := range fence.Covers {
			if assigned[col] {
				covered = true
				break
			}
		}
		if covered {
			moved = append(moved, fence.Column)
		}
	}
	return moved
}

// rawOrJSON is a row write as the core wrote it, for a message.
func rawOrJSON(write RowWrite) string {
	if len(write.Raw) > 0 {
		return compactText(write.Raw)
	}
	return jsonText(write)
}

// assignment is one column a write sets and the value it binds.
type assignment struct {
	column string
	value  any
}

// sortedAssignments is a caller's columns, sorted by name.
func sortedAssignments(columns map[string]any) []assignment {
	names := slices.Sorted(maps.Keys(columns))
	out := make([]assignment, len(names))
	for i, name := range names {
		out[i] = assignment{name, columns[name]}
	}
	return out
}

// stampNow is the database's clock as an update stamps a row with it,
// sqlutil's StampNow: on Postgres the statement's time, later than every
// earlier statement of its transaction and so than the row's insert; on
// SQLite its 'now', the statement's, in the form of its default.
func stampNow(dialect Dialect) string {
	if dialect == DialectSQLite {
		return "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')"
	}
	return "statement_timestamp()"
}

// ownColumns is the own columns a write sets: the caller's encoded columns
// for the command's own row, sorted by name, then each own field of the
// change set by the layout's column that they do not name, in the layout's
// order: an operation's write of the row's own fields (Revisions' approve,
// D103's step 4) beside the audit stamps its caller encoded. A null for a
// field the table has no column for clears nothing, as a merge patch's
// null for a member the document lacks; a value for one refuses the
// command as internal.
func ownColumns(table *Table, dialect Dialect, own map[string]json.RawMessage, encoded map[string]any) ([]assignment, error) {
	out := sortedAssignments(encoded)
	named := map[string]bool{}
	for _, assigned := range out {
		named[assigned.column] = true
	}
	known := map[string]bool{}
	for _, column := range table.Own {
		known[column.Field] = true
	}
	names := slices.Sorted(maps.Keys(own))
	for _, name := range names {
		if !known[name] && !isNull(own[name]) {
			return nil, Internal("%s has no own field %s in the behaviors' layout", table.Type, name)
		}
	}
	for _, column := range table.Own {
		raw, ok := own[column.Field]
		if !ok || named[column.Column] {
			continue
		}
		value, err := toColumn(raw, column, table, dialect)
		if err != nil {
			return nil, err
		}
		out = append(out, assignment{column.Column, value})
	}
	return out, nil
}

// ownedColumns is the owned columns a write sets, each use's declared
// field by its layout column, in the layout's order; null clears one.
func ownedColumns(table *Table, dialect Dialect, owned map[string]map[string]json.RawMessage) ([]assignment, error) {
	uses := slices.Sorted(maps.Keys(owned))
	for _, useID := range uses {
		use := useOf(table, useID)
		if use == nil {
			return nil, Internal("%s has no use %s in the behaviors' layout", table.Type, useID)
		}
		names := slices.Sorted(maps.Keys(owned[useID]))
		for _, name := range names {
			if fieldOf(use, name) == nil {
				return nil, Internal("%s's use %s (%s) has no field %s in the behaviors' layout", table.Type, useID, use.Behavior, name)
			}
		}
	}
	var out []assignment
	for _, use := range table.Uses {
		fields, ok := owned[use.ID]
		if !ok {
			continue
		}
		for _, field := range use.Fields {
			raw, ok := fields[field.Name]
			if !ok {
				continue
			}
			value, err := toColumn(raw, field.Column, table, dialect)
			if err != nil {
				return nil, err
			}
			out = append(out, assignment{field.Column.Column, value})
		}
	}
	return out, nil
}

func useOf(table *Table, id string) *Use {
	for i := range table.Uses {
		if table.Uses[i].ID == id {
			return &table.Uses[i]
		}
	}
	return nil
}

func fieldOf(use *Use, name string) *OwnedField {
	for i := range use.Fields {
		if use.Fields[i].Name == name {
			return &use.Fields[i]
		}
	}
	return nil
}

// quote is an identifier quoted as Postgres and SQLite both read one.
func quote(identifier string) string {
	return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"`
}

// placeholder is the nth placeholder in a dialect: $n on Postgres, ?n on
// SQLite.
func placeholder(dialect Dialect, n int) string {
	if dialect == DialectPostgres {
		return fmt.Sprintf("$%d", n)
	}
	return fmt.Sprintf("?%d", n)
}
