package tsrestgen

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// ErasureRoute describes one @erasureOperations(Root) route mounted by router.ts (#926).
type ErasureRoute struct {
	Set      string
	Database string
	Op       string
	Root     string
}

// Literal renders the ErasureOperationDescriptor literal in router.ts.
func (r *ErasureRoute) Literal() string {
	return "{ op: " + tsString(r.Op) + ", root: " + tsString(r.Root) + " }"
}

// ErasureRoutes returns all erasure routes in Endpoints order.
func (o *APIOutput) ErasureRoutes() []*ErasureRoute {
	var out []*ErasureRoute
	for _, ep := range o.Endpoints {
		if ep.Erasure != nil {
			out = append(out, ep.Erasure)
		}
	}
	return out
}

// HasErasure reports whether the API serves any @erasureOperations routes.
func (o *APIOutput) HasErasure() bool {
	return len(o.ErasureRoutes()) > 0
}

func (b *builder) erasureEndpoint(ep apigen.EndpointInfo, op *ir.ErasureOperation) (EndpointInfo, error) {
	own := newBuilder(b.schema, b.opts)
	endpoint, err := own.endpoint(ep)
	if err != nil {
		return endpoint, err
	}
	owner := behaviorSet(b.schema, ep.Operation)
	if op.Database == "" || op.Root == "" || op.Op == "" {
		return endpoint, fmt.Errorf("tsrestgen: %s.%s serves erasure (#926) and its marker is incomplete (database=%q root=%q op=%q)", owner, ep.Operation.Name, op.Database, op.Root, op.Op)
	}
	endpoint.Erasure = &ErasureRoute{Set: owner, Database: op.Database, Op: op.Op, Root: op.Root}
	for pkg, symbols := range own.validatorImports {
		for symbol := range symbols {
			b.addImport(b.validatorImports, pkg, symbol)
		}
	}
	return endpoint, nil
}

// ErasureFile is the module of the API package that builds the erasure
// service its @erasureOperations routes run through, which index.ts exports.
const ErasureFile = "erasure.ts"

// HasErasureService reports whether the API package writes erasure.ts,
// whose erasureService a server's entrypoint gives the router as
// RouterOptions.erasure: the API serves @erasureOperations, and Deps holds
// the repositories the service runs over.
func (o *APIOutput) HasErasureService() bool {
	return o.erasure != nil && depsORM(o.Deps)
}

// Erasure is what the erasure service runs on: the database's tables and the
// plan of each root the API erases. Nil for an API with no erasure
// operation.
func (o *APIOutput) Erasure() *sqlutil.Erasure { return o.erasure }

// setErasure reads what the erasure service runs on out of the database's
// schema.
func (b *builder) setErasure(output *APIOutput, operations []*ir.ErasureOperation) error {
	if len(operations) == 0 {
		return nil
	}
	erasure, err := sqlutil.ErasureOf(b.databaseSchema(operations[0].Database), operations)
	if err != nil {
		return fmt.Errorf("tsrestgen: %s: %w", b.schema.Name, err)
	}
	output.erasure = erasure
	return nil
}

// ErasureTableLiteral is table as erasure.ts's erasureRoots holds it, an
// ErasureTablePlan.
func ErasureTableLiteral(table sqlutil.ErasureTable) string {
	members := []string{
		"typeName: " + tsString(table.Type),
		"tableName: " + tsString(table.SQLTable),
		"pkColumn: " + tsString(table.KeyColumn),
	}
	if len(table.Path) > 0 {
		hops := make([]string, len(table.Path))
		for i, hop := range table.Path {
			hops[i] = "{ column: " + tsString(hop.Column) + ", parentTable: " + tsString(hop.ParentTable) + ", parentPkColumn: " + tsString(hop.ParentKeyColumn) + " }"
		}
		members = append(members, "path: ["+strings.Join(hops, ", ")+"]")
	}
	if table.Retain {
		members = append(members, "retain: true")
	}
	if len(table.Anonymize) > 0 {
		members = append(members, "anonymizeCols: "+tsStrings(table.Anonymize))
	}
	if len(table.Detach) > 0 {
		members = append(members, "detachCols: "+tsStrings(table.Detach))
	}
	if table.History != "" {
		members = append(members, "versioned: true", "historyTable: "+tsString(table.History))
	}
	if table.Searchable {
		members = append(members, "searchable: true")
	}
	return "{ " + strings.Join(members, ", ") + " }"
}
