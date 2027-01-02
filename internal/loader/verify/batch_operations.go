package verify

import (
	"github.com/parable-work/superschematic/internal/loader/batchops"
	ir "github.com/parable-work/superschematic/ir"
)

// CheckBatchOperations runs the checks of the API's batch and export options
// alone (checkBatchOperations), which Run runs among the rest. The loader
// runs it before it adds the operations they ask for (batchops.Expand),
// which it does before Run, so the operations meet every check an authored
// one meets.
func CheckBatchOperations(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
	checkBatchOperations(schema, in, r)
	return r
}

// checkBatchOperations refuses a batch option (#819) on an operation it
// cannot repeat for each id and an export option (#820) on one that is no
// list, a max out of range, and a name the added operation or its types
// would take from one the API holds. Whether the operation itself is one
// the build serves is checkTableOperations' and checkBehaviorOperations' to
// say. Run runs it again after the expansion, which it does not refuse.
func checkBatchOperations(schema *ir.Schema, in Input, r *Result) {
	if schema.Kind != ir.SchemaKindAPI {
		// Their own checks refuse both decorators in any other schema.
		return
	}
	for _, problem := range batchops.Problems(schema, in.Database) {
		r.errorf("", "%s", problem)
	}
}
