package verify

import (
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/internal/loader/erasureops"
	ir "github.com/parable-work/superschematic/ir"
)

// CheckErasureOperations runs the @erasureOperations checks alone so the
// loader can verify before erasureops.Expand adds the operations and types.
func CheckErasureOperations(schema *ir.Schema, in Input) *Result {
	r := &Result{}
	checkErasureOperations(schema, in, r)
	return r
}

func checkErasureOperations(schema *ir.Schema, in Input, r *Result) {
	if schema == nil {
		return
	}
	seenRoots := map[string]string{}
	for _, set := range schema.OperationSets {
		if set == nil || !set.IsErasureOperations() {
			continue
		}
		if schema.Kind != ir.SchemaKindAPI {
			r.errorf("", "%s: @erasureOperations is only allowed in an API schema (this schema has kind %s)", set.Name, schema.Kind)
			continue
		}
		if set.Public {
			r.errorf("", "%s: @publicRoute on an @erasureOperations class would expose cross-store erasure routes without authentication", set.Name)
		}
		if set.Encrypted {
			r.errorf("", "%s: an @erasureOperations class cannot be Encrypted", set.Name)
		}
		for _, op := range set.Operations {
			if op != nil && op.Origin != ir.OriginErasure {
				r.errorf("", "%s: an @erasureOperations class has no members: the loader adds the erasure routes; leave the class empty", set.Name)
				break
			}
		}
		rootName := set.ErasureOperations.Root
		if prev, dup := seenRoots[rootName]; dup {
			r.errorf("", "%s: @erasureOperations(%s) is already declared on %s", set.Name, rootName, prev)
			continue
		}
		seenRoots[rootName] = set.Name

		if in.Database == nil {
			r.errorf("", "%s: @erasureOperations(%s) serves erasures of the API's database, and %s connects to none: set its authDb or give it one DB dependency", set.Name, rootName, schema.Name)
			continue
		}
		root := in.Database.Types[rootName]
		if root == nil || root.ErasureRoot == nil {
			r.errorf("", "%s: @erasureOperations(%s): %s declares no @erasureRoot table %s", set.Name, rootName, in.Database.Name, rootName)
			continue
		}
		for _, part := range ir.ErasureParts {
			if in.Database.ErasurePart(part) == nil {
				r.errorf("", "%s: @erasureOperations(%s): database %s is missing @erasure(%q)", set.Name, rootName, in.Database.Name, part)
			}
		}
		for _, perm := range set.Permissions {
			if !identityPermission.MatchString(perm) {
				r.errorf("", "%s: @erasureOperations names invalid permission %q", set.Name, perm)
			}
		}
		plan, err := erasureops.PlanSet(set, in.Database, in.registry())
		if err != nil {
			r.errorf("", "%s: @erasureOperations: %v", set.Name, err)
			continue
		}
		for _, td := range plan.Types {
			if existing := schema.Types[td.Name]; existing != nil && existing.Origin != ir.OriginErasure {
				r.errorf("", "%s: @erasureOperations adds type %s, and %s already declares one of that name; rename it", set.Name, td.Name, schema.Name)
			}
		}
		_ = fmt.Sprint
		_ = slices.Contains(ir.ErasureOperationNames, ir.ErasureOpSubmit)
	}
}
