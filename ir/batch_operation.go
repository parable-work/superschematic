package ir

// The routes the loader adds beside a generated operation (#819, #820): a
// batch of an operation that writes one row, and an export of a list. An
// API declares each on the operation it repeats:
//
//	@rest(HttpMethod.PATCH, "issues/{id}")
//	@tableOperation({ batch: { max: 200 } })
//	updateIssue(id: Identity.UUID, input: UpdateIssueInput): IssueView { … }
//
//	@rest(HttpMethod.GET, "issues")
//	@paginated()
//	@tableOperation({ export: true })
//	listIssues(filter: FilterBy<IssueView, ["status"]>): IssueView[] { … }
//
//	@behaviorOperations(Order, { batch: { "status.transition": true } })
//	export abstract class OrderActions {}
//
// The loader adds a sibling operation to the same set, with the one-row
// operation's clause, guards and policy as its own: batchUpdateIssue, POST
// issues/batch-update-issue, and exportIssues, GET issues/export-issues. The
// OpenAPI document, the SDKs, the permission catalog and the tool documents
// read each as any other operation. A server
// routes one whose BatchOperation or ExportOperation is set to a generated
// handler that runs the operation it names, once for each id or each page,
// by the path a request to that operation's own route takes, so neither
// reaches a row the one-row operation or the list would not.

// OriginBatch and OriginExport are the Origin of each operation and type
// the loader adds for a batch (#819) and for an export (#820), so the
// schema writer writes the option in their place.
const (
	OriginBatch  = "batch"
	OriginExport = "export"
)

// The limits of a batch (#819).
const (
	// MaxBatchRows is the most rows a batch may be declared to take. A
	// batch is one transaction, which holds the locks of every row it
	// writes until its last.
	MaxBatchRows = 1000
	// DefaultBatchRows is the most rows a batch takes when its declaration
	// names no max.
	DefaultBatchRows = 100
)

// The members of a batch's input and of its result (#819).
const (
	BatchInputArgument   = "input"
	BatchIDsMember       = "ids"
	BatchInputMember     = "input"
	BatchOnErrorMember   = "onError"
	BatchResultsMember   = "results"
	BatchOnErrorAbort    = "abort"
	BatchOnErrorContinue = "continue"
	// BatchProblemType and BatchOnErrorType are the types every batch of an
	// API shares: a refused row's problem, and what a batch does at one.
	BatchProblemType = "BatchProblem"
	BatchOnErrorType = "BatchOnError"
)

// BatchConfig is the batch option of a @tableOperation and of one operation
// of a @behaviorOperations set (#819).
type BatchConfig struct {
	// Max is the most rows one request may name, 1 to [MaxBatchRows]; zero
	// means [DefaultBatchRows].
	Max int `json:"max,omitempty" yaml:"max,omitempty"`
}

// EffectiveMax is the most rows one request of the batch may name.
func (c *BatchConfig) EffectiveMax() int {
	if c == nil || c.Max == 0 {
		return DefaultBatchRows
	}
	return c.Max
}

// BatchOperation marks an operation the loader added for a batch option
// (#819): the operation of its set it runs once for each id, in one
// transaction.
type BatchOperation struct {
	// Operation is the one-row operation, by its name in the same set.
	Operation string `json:"operation" yaml:"operation"`

	// Key is the one-row operation's path parameter that names the row,
	// which each id of the request takes the place of.
	Key string `json:"key" yaml:"key"`

	// Max is the most ids a request may name.
	Max int `json:"max" yaml:"max"`

	// Input is true when the one-row operation takes a body, which the
	// batch's input member holds.
	Input bool `json:"input,omitempty" yaml:"input,omitempty"`
}

// ExportOperation marks an operation the loader added for a list's export
// option (#820): the list of its set whose rows it streams.
type ExportOperation struct {
	// Operation is the list, by its name in the same set.
	Operation string `json:"operation" yaml:"operation"`
}

// Operation returns the operation of the set by its name, or nil.
func (s *OperationSet) Operation(name string) *FieldDef {
	if s == nil {
		return nil
	}
	for _, op := range s.Operations {
		if op != nil && op.Name == name {
			return op
		}
	}
	return nil
}

// RepeatedOperation is the operation a batch or an export runs (#819,
// #820), and op itself for every other operation. A reader that asks what
// an operation does to its table asks it of this one. It is nil for a
// batch or an export whose set holds no operation of that name.
func (s *Schema) RepeatedOperation(op *FieldDef) *FieldDef {
	if s == nil || op == nil || (op.BatchOperation == nil && op.ExportOperation == nil) {
		return op
	}
	name := ""
	if op.BatchOperation != nil {
		name = op.BatchOperation.Operation
	} else {
		name = op.ExportOperation.Operation
	}
	for _, set := range s.OperationSets {
		if set == nil {
			continue
		}
		for _, held := range set.Operations {
			if held == op {
				return set.Operation(name)
			}
		}
	}
	return nil
}
