package tsrestgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// ModerationRoute is a moderation operation (#931) as the router mounts it:
// an operation expanded from @moderationOperations(Table) (report, queue, act),
// run by the runtime's moderationOperation over RouterOptions.moderation as
// the request's caller.
type ModerationRoute struct {
	// Set is the @moderationOperations set that serves the operation.
	Set string
	// Database, Target, KeyField and Operation are the loader's marker.
	Database  string
	Target    string
	KeyField  string
	Operation string
}

// Literal is the operation as router.ts's table of them holds it, a
// ModerationRouteOp: { table: 'Post', keyField: 'id', operation: 'report' }.
func (r *ModerationRoute) Literal() string {
	return "{ table: " + tsString(r.Target) + ", keyField: " + tsString(r.KeyField) + ", operation: " + tsString(r.Operation) + " }"
}

// ModerationRoutes are the moderation operations the router mounts, in the
// order of Endpoints.
func (o *APIOutput) ModerationRoutes() []*ModerationRoute {
	var out []*ModerationRoute
	for _, endpoint := range o.Endpoints {
		if endpoint.Moderation != nil {
			out = append(out, endpoint.Moderation)
		}
	}
	return out
}

// HasModeration reports whether the API serves @moderationOperations routes (#931).
func (o *APIOutput) HasModeration() bool {
	return len(o.ModerationRoutes()) > 0
}

// ModerationFile is the module of the API package that builds the moderation
// service its @moderationOperations routes run through, which index.ts
// exports.
const ModerationFile = "moderation.ts"

// HasModerationService reports whether the API package writes moderation.ts,
// whose moderationService a server's entrypoint gives the router as
// RouterOptions.moderation: the API serves @moderationOperations, and Deps
// holds the repositories the service runs over.
func (o *APIOutput) HasModerationService() bool {
	return o.moderation != nil && depsORM(o.Deps)
}

// Moderation is what the moderation service runs on: the database's tables
// and the API's reportable ones. Nil for an API with no moderation
// operation.
func (o *APIOutput) Moderation() *sqlutil.Moderation { return o.moderation }

// ModerationTargetLiteral is t as moderation.ts's moderationTargets holds
// it, a ModerationTargetConfig.
func ModerationTargetLiteral(t sqlutil.ModerationTarget) string {
	members := []string{
		"table: " + tsString(t.Table),
		"sqlTable: " + tsString(t.SQLTable),
		"keyColumn: " + tsString(t.KeyColumn),
		"reasons: " + tsStrings(t.Reasons),
		"moderatorPermission: " + tsString(t.ModeratorPermission),
		"escalatePermission: " + tsString(t.EscalatePermission),
	}
	if t.OwnerPermission != "" {
		members = append(members, "ownerPermission: "+tsString(t.OwnerPermission))
	}
	members = append(members,
		"tombstoneField: "+tsString(t.TombstoneField),
		"tombstoneColumn: "+tsString(t.TombstoneColumn),
		"authorField: "+tsString(t.AuthorField),
		"authorColumn: "+tsString(t.AuthorColumn),
	)
	return "{\n    " + strings.Join(members, ",\n    ") + ",\n  }"
}

// tsStrings is values as a TypeScript array of strings.
func tsStrings(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = tsString(v)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// setModeration reads what the moderation service runs on out of the
// database's schema.
func (b *builder) setModeration(output *APIOutput, operations []*ir.ModerationOperation) error {
	if len(operations) == 0 {
		return nil
	}
	moderation, err := sqlutil.ModerationOf(b.databaseSchema(operations[0].Database), operations)
	if err != nil {
		return fmt.Errorf("tsrestgen: %s: %w", b.schema.Name, err)
	}
	output.moderation = moderation
	return nil
}

// moderationEndpoint is a moderation operation (#931) as the router mounts it:
// its route, parameters, input, and result decoded as an implemented endpoint's,
// without adding a method to interfaces.ts.
func (b *builder) moderationEndpoint(ep apigen.EndpointInfo, op *ir.ModerationOperation) (EndpointInfo, error) {
	own := newBuilder(b.schema, b.opts)
	endpoint, err := own.endpoint(ep)
	if err != nil {
		return endpoint, err
	}
	owner := behaviorSet(b.schema, ep.Operation)
	if !slices.Contains(ir.ModerationOperationKinds, op.Operation) || op.Table == "" || op.KeyField == "" || op.Database == "" {
		return endpoint, fmt.Errorf("tsrestgen: %s.%s is a moderation operation (#931) whose marker is not whole (operation %q, table %q, key field %q, database %q); load the schema before generating", owner, ep.Operation.Name, op.Operation, op.Table, op.KeyField, op.Database)
	}
	endpoint.Moderation = &ModerationRoute{
		Set:       owner,
		Database:  op.Database,
		Target:    op.Table,
		KeyField:  op.KeyField,
		Operation: op.Operation,
	}
	for pkg, symbols := range own.validatorImports {
		for symbol := range symbols {
			b.addImport(b.validatorImports, pkg, symbol)
		}
	}
	return endpoint, nil
}
