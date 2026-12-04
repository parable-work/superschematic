package ir

// EnqueueOnChange is an `@enqueueOnChange` declaration of a DB table
// (D80): a trigger the database runs after a write to the table's rows,
// which enqueues a message of a queue of the same schema whatever wrote
// the row: a generated repository, a script or psql. sqlgen writes the
// trigger in each dialect the service lists, and the migration planner
// adds, changes and drops it as it does a @versioned table's.
type EnqueueOnChange struct {
	// Queue is the `@queue` class of the schema whose message the trigger
	// enqueues.
	Queue string `json:"queue" yaml:"queue"`

	// On are the writes that enqueue, in the order EnqueueEvents lists
	// them: an insert and an update enqueue from the row as written, a
	// delete from the row as it was.
	On []string `json:"on" yaml:"on"`

	// Fields are the fields of the table whose change makes an update
	// enqueue: an update that changes none of them, as IS DISTINCT FROM
	// compares them, enqueues nothing. Empty enqueues on every update. A
	// relation is its key's column.
	Fields []string `json:"fields,omitempty" yaml:"fields,omitempty"`

	// When are the conditions the row must meet to enqueue, all of them,
	// in order: the row as written for an insert or an update, as it was
	// for a delete.
	When []*EnqueueCondition `json:"when,omitempty" yaml:"when,omitempty"`

	// Message maps each field of the message the trigger sets to the field
	// of the table whose column it takes. A field it leaves out takes its
	// column's default, so every required field of the message is mapped.
	Message map[string]string `json:"message" yaml:"message"`

	// DelaySeconds schedules each enqueued message to become due this many
	// seconds after the triggering write (D80, #659). Zero (the default)
	// makes messages due immediately.
	DelaySeconds int `json:"delaySeconds,omitempty" yaml:"delaySeconds,omitempty"`

	// Backfill makes the migration step that creates the trigger on a
	// table the database already has also enqueue one message for each row
	// that meets When, as an insert of the row would (D88). Without it the
	// trigger enqueues only for writes after it exists, and `stack queue
	// backfill` enqueues for the rows already there. It needs an insert or
	// an update among On.
	Backfill bool `json:"backfill,omitempty" yaml:"backfill,omitempty"`

	// BackfillOnWhenChange makes a migration step that changes When on an
	// existing trigger also enqueue one message for each row that meets the
	// new When, under the queue's onDuplicate (D88, #667). Without it,
	// changing When updates the trigger only, even when Backfill is true.
	// It needs an insert or an update among On.
	BackfillOnWhenChange bool `json:"backfillOnWhenChange,omitempty" yaml:"backfillOnWhenChange,omitempty"`

	// Of is EnqueueOfGrants on a UserRole table (#625): the trigger is its
	// grants', on the user model's UserRoleGrant table, whose fields
	// Fields, When and Message name (IdentityRoleGrantUserField and the
	// rest). The loader copies it onto UserRoleGrant with Of unset, and
	// writes no trigger of its own on the role table. Empty is a trigger
	// on the table that declares it.
	Of string `json:"of,omitempty" yaml:"of,omitempty"`
}

// EnqueueOfGrants is EnqueueOnChange.Of for a UserRole table's grants
// (#625): a role grant's event.
const EnqueueOfGrants = "grants"

// EnqueueCondition is one condition of an EnqueueOnChange (D80, #659): a
// typed predicate over one column of the row. Exactly one operator field
// is set.
type EnqueueCondition struct {
	// Field is a field of the table; a relation is its key's column.
	Field string `json:"field" yaml:"field"`

	IsNull  bool `json:"isNull,omitempty" yaml:"isNull,omitempty"`
	NotNull bool `json:"notNull,omitempty" yaml:"notNull,omitempty"`

	// Equals is a string, a number or a boolean the field's value equals:
	// an enum field's member, a text, a number or a boolean.
	Equals any `json:"equals,omitempty" yaml:"equals,omitempty" jsonschema:"oneof_type=string;number;boolean"`

	// NotEquals is a string, a number or a boolean the field's value must
	// differ from (null-safe: NULL rows satisfy NotEquals, matching D112).
	NotEquals any `json:"notEquals,omitempty" yaml:"notEquals,omitempty" jsonschema:"oneof_type=string;number;boolean"`

	// In is a non-empty list of literals the field's value must belong to.
	In []any `json:"in,omitempty" yaml:"in,omitempty"`

	// NotIn is a non-empty list of literals the field's value must not
	// belong to (null-safe: NULL rows satisfy NotIn, matching D112).
	NotIn []any `json:"notIn,omitempty" yaml:"notIn,omitempty"`

	// Ordered comparisons against a numeric or ordered text/time literal.
	Gt  any `json:"gt,omitempty" yaml:"gt,omitempty" jsonschema:"oneof_type=string;number"`
	Gte any `json:"gte,omitempty" yaml:"gte,omitempty" jsonschema:"oneof_type=string;number"`
	Lt  any `json:"lt,omitempty" yaml:"lt,omitempty" jsonschema:"oneof_type=string;number"`
	Lte any `json:"lte,omitempty" yaml:"lte,omitempty" jsonschema:"oneof_type=string;number"`
}

// The writes an EnqueueOnChange enqueues on.
const (
	EnqueueOnInsert = "insert"
	EnqueueOnUpdate = "update"
	EnqueueOnDelete = "delete"
)

// EnqueueEvents are the writes an EnqueueOnChange takes, in the order its
// On lists them.
func EnqueueEvents() []string {
	return []string{EnqueueOnInsert, EnqueueOnUpdate, EnqueueOnDelete}
}
