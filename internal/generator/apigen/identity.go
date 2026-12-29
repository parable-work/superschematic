package apigen

import (
	"strconv"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// The user model's operations (D50), the ones the loader adds to a
// @userSessions or @userAdministration set, are the identity runtime's to
// serve: the implementation the project writes has no method for them. The
// OpenAPI document, the SDKs and the tool manifest read them as any other
// operation, so they stay in APIOutput.Endpoints, and each server writer
// leaves them out of what it renders the implementation from.

// ImplementedOutput returns the view of output the Go server's
// implementation interfaces, scaffolds and router are written from: the
// endpoints without the user model's operations (EndpointInfo.
// IdentityOperation), which the identity runtime serves (D50), in
// IdentityEndpoints, and the flags, namespaces and imports the endpoints
// give. The router mounts the identity runtime's routes too, so the flags
// it reads count them (HasAuth, RoutesNeedTime, HasServiceCallers): a
// server whose only routes that need a caller are the user model's still
// wires its auth middleware. The
// OpenAPI document it embeds still describes every route. output itself is
// unchanged, and an output without such an operation is returned as it is.
//
// A table's behavior operations (D103, EndpointInfo.BehaviorOperation) go
// to BehaviorEndpoints in the same way: the generated handlers run them
// through the ORM of the API's database, so the interfaces and the
// scaffold have no method for them, and a namespace whose every operation
// is a behavior's has no implementation. The router mounts them, so the
// flags it reads count them, the permission check's imports included.
//
// The table operations (D106, EndpointInfo.TableOperation) go to
// TableEndpoints likewise: the generated handlers serve them from the
// tables of the API's database, which Tables models, so the interfaces and
// the scaffold hold only the operations of a set the project writes. A
// table operation the Go handlers cannot serve yet stays among Endpoints,
// marked TableByHand, an operation the project implements
// (UnservedTableOperations); one the loader did not fill is an error that
// names it.
func ImplementedOutput(output *APIOutput) (*APIOutput, error) {
	identity, behavior, table, graph, rowFeature, grants, shares, triage, erasureOps, moderation, webhookEndpoints, imports := false, false, false, false, false, false, false, false, false, false, false, false
	for _, endpoint := range output.Endpoints {
		identity = identity || endpoint.IdentityOperation != ""
		behavior = behavior || endpoint.BehaviorOperation() != nil
		table = table || endpoint.ServedTable() != nil
		graph = graph || endpoint.GraphOperation() != nil
		rowFeature = rowFeature || endpoint.RowFeatureOperation() != nil
		grants = grants || endpoint.AccessGrantsOperation() != nil
		shares = shares || endpoint.ShareOperation() != nil
		triage = triage || endpoint.TriageOperation() != nil
		erasureOps = erasureOps || endpoint.ErasureOperation() != nil
		moderation = moderation || endpoint.ModerationOperation() != nil
		webhookEndpoints = webhookEndpoints || endpoint.WebhookEndpointOperation() != nil
		imports = imports || endpoint.ImportOperation() != nil
	}
	if !identity && !behavior && !table && !graph && !rowFeature && !grants && !shares && !triage && !erasureOps && !moderation && !webhookEndpoints && !imports {
		filterCopies, err := planFilterCopies(output)
		if err != nil {
			return nil, err
		}
		if filterCopies == nil {
			return output, nil
		}
		view := *output
		view.FilterCopies = filterCopies
		return &view, nil
	}
	// The row feature operations go to RowFeatureEndpoints, and
	// rowfeatures.go serves them (#723).
	if rowFeature {
		if err := output.checkRowFeatures(); err != nil {
			return nil, err
		}
	}
	// The active grants go to AccessGrantEndpoints, and accessgrants.go
	// serves them (#735).
	if grants {
		if err := output.checkAccessGrants(); err != nil {
			return nil, err
		}
	}
	// The operations of links and invitations go to ShareEndpoints, and
	// shares.go serves them (#1360).
	if shares {
		if err := output.checkShares(); err != nil {
			return nil, err
		}
	}
	// The triage operations go to TriageEndpoints, and triage.go serves
	// them (#746).
	if triage {
		if err := output.checkTriage(); err != nil {
			return nil, err
		}
	}
	if erasureOps {
		if err := output.checkErasure(); err != nil {
			return nil, err
		}
	}
	if moderation {
		if err := output.checkModeration(); err != nil {
			return nil, err
		}
	}
	// The webhook endpoints' operations go to WebhookEndpoints, and
	// webhook_endpoints.go serves them (#821).
	if webhookEndpoints {
		if err := output.checkWebhookEndpoints(); err != nil {
			return nil, err
		}
	}
	var tables *tablePlan
	if table {
		var err error
		if tables, err = planTables(output, true); err != nil {
			return nil, err
		}
	}
	// The graph operations go to GraphEndpoints, and graphs.go serves them
	// (D138).
	var graphs *GraphsInfo
	var graphSets map[*ir.FieldDef]*GraphSetInfo
	if graph {
		var err error
		if graphs, graphSets, err = planGraphs(output, output.Endpoints); err != nil {
			return nil, err
		}
	}
	view := *output
	view.Endpoints = make([]EndpointInfo, 0, len(output.Endpoints))
	view.IdentityEndpoints = nil
	view.BehaviorEndpoints = nil
	view.TableEndpoints = nil
	view.GraphEndpoints = nil
	view.RowFeatureEndpoints = nil
	view.AccessGrantEndpoints = nil
	view.ShareEndpoints = nil
	view.TriageEndpoints = nil
	view.ErasureEndpoints = nil
	view.ModerationEndpoints = nil
	view.WebhookEndpoints = nil
	view.RepeatedEndpoints = nil
	view.ImporterEndpoints = nil
	view.Graphs = graphs
	if graphs != nil && graphs.DBTypesModule != "" {
		view.AddIndirectModules([]string{graphs.DBTypesModule})
	}
	for _, endpoint := range output.Endpoints {
		switch {
		case endpoint.IdentityOperation != "":
			view.IdentityEndpoints = append(view.IdentityEndpoints, endpoint)
		case endpoint.GraphOperation() != nil:
			set := graphSets[endpoint.Operation]
			endpoint.GraphRoutes, endpoint.GraphMember = set.Routes, set.Member
			view.GraphEndpoints = append(view.GraphEndpoints, endpoint)
		case endpoint.RowFeatureOperation() != nil:
			view.RowFeatureEndpoints = append(view.RowFeatureEndpoints, endpoint)
		case endpoint.AccessGrantsOperation() != nil:
			view.AccessGrantEndpoints = append(view.AccessGrantEndpoints, endpoint)
		case endpoint.ShareOperation() != nil:
			view.ShareEndpoints = append(view.ShareEndpoints, endpoint)
		case endpoint.TriageOperation() != nil:
			view.TriageEndpoints = append(view.TriageEndpoints, endpoint)
		case endpoint.ErasureOperation() != nil:
			view.ErasureEndpoints = append(view.ErasureEndpoints, endpoint)
		case endpoint.ModerationOperation() != nil:
			view.ModerationEndpoints = append(view.ModerationEndpoints, endpoint)
		case endpoint.WebhookEndpointOperation() != nil:
			view.WebhookEndpoints = append(view.WebhookEndpoints, endpoint)
		case endpoint.ImportOperation() != nil:
			view.ImporterEndpoints = append(view.ImporterEndpoints, endpoint)
		case endpoint.BehaviorOperation() != nil:
			view.BehaviorEndpoints = append(view.BehaviorEndpoints, endpoint)
		case endpoint.ServedTable() != nil && tables.byHand[endpoint.Operation]:
			endpoint.TableByHand = true
			view.Endpoints = append(view.Endpoints, endpoint)
		case endpoint.ServedTable() != nil:
			view.TableEndpoints = append(view.TableEndpoints, endpoint)
		default:
			view.Endpoints = append(view.Endpoints, endpoint)
		}
	}
	// The batches (#819) and the exports (#820) of what the generated
	// handlers serve go to RepeatedEndpoints.
	if err := view.bindRepeated(); err != nil {
		return nil, err
	}
	if err := view.summarizeEndpoints(); err != nil {
		return nil, err
	}
	// The router mounts the identity runtime's routes too: one that needs
	// a caller sits behind the auth middleware, and one with a rate limit
	// calls time. Its permission check is the identity service's, not the
	// provider's routePermissions, so HasPermissionEndpoints, which gates
	// the snippet's imports, counts the project's routes alone.
	for _, endpoint := range view.IdentityEndpoints {
		permissions := view.HasPermissionEndpoints
		view.summarizeRoute(endpoint)
		view.HasPermissionEndpoints = permissions
	}
	// A behavior operation's route checks its permissions as the
	// project's routes do, with the provider's routePermissions.
	for _, endpoint := range view.BehaviorEndpoints {
		view.summarizeRoute(endpoint)
	}
	// So does a table operation's route.
	for _, endpoint := range view.TableEndpoints {
		view.summarizeRoute(endpoint)
	}
	// And a graph operation's (D138).
	for _, endpoint := range view.GraphEndpoints {
		view.summarizeRoute(endpoint)
	}
	// And a row feature operation's (#723).
	for _, endpoint := range view.RowFeatureEndpoints {
		view.summarizeRoute(endpoint)
	}
	// And the active grants' (#735).
	for _, endpoint := range view.AccessGrantEndpoints {
		view.summarizeRoute(endpoint)
	}
	// And the operations' of links and invitations (#1360).
	for _, endpoint := range view.ShareEndpoints {
		view.summarizeRoute(endpoint)
	}
	// And the triage operations' (#746).
	for _, endpoint := range view.TriageEndpoints {
		view.summarizeRoute(endpoint)
	}
	// And the erasure operations' (#926).
	for _, endpoint := range view.ErasureEndpoints {
		view.summarizeRoute(endpoint)
	}
	// And the moderation operations' (#931).
	for _, endpoint := range view.ModerationEndpoints {
		view.summarizeRoute(endpoint)
	}
	// And the webhook endpoints' (#821).
	for _, endpoint := range view.WebhookEndpoints {
		view.summarizeRoute(endpoint)
	}
	// And the importers' (#820).
	for _, endpoint := range view.ImporterEndpoints {
		view.summarizeRoute(endpoint)
	}
	// And the batches' and the exports'.
	for _, endpoint := range view.RepeatedEndpoints {
		view.summarizeRoute(endpoint)
	}
	if table {
		view.Tables = tables.info
	}
	filterCopies, err := planFilterCopies(&view)
	if err != nil {
		return nil, err
	}
	view.FilterCopies = filterCopies
	checkImports, err := rawBodyCheckImports(view.HandlerEndpoints())
	if err != nil {
		return nil, err
	}
	view.RawBodyCheckImports = checkImports
	return &view, nil
}

// IdentityRegistration returns schema's @userSessions config when its
// register admits users otherwise than open registration with no roles
// does (D81): under approval, with default roles or with a first
// administrator. Every server's identity wiring hands it to its runtime;
// for any other API it is nil and the wiring is unchanged.
func IdentityRegistration(schema *ir.Schema) *ir.UserSessionsConfig {
	for _, set := range schema.OperationSets {
		cfg := set.UserSessions
		if cfg != nil && cfg.Register && !cfg.NoLogin && (cfg.Approval() || len(cfg.DefaultRoles) > 0 || cfg.FirstUser != nil) {
			return cfg
		}
	}
	return nil
}

// IdentityOAuth returns schema's @userSessions config when it turns the
// API's OAuth authorization server on (#695), and nil otherwise. Every
// server's identity wiring hands its oauth to its runtime.
func IdentityOAuth(schema *ir.Schema) *ir.UserSessionsConfig {
	for _, set := range schema.OperationSets {
		if cfg := set.UserSessions; cfg != nil && cfg.OAuth != nil && !cfg.NoLogin {
			return cfg
		}
	}
	return nil
}

// IdentityEmailConfirmation returns schema's @userSessions({
// emailConfirmation }) (#815): ir.IdentityEmailConfirmationCode,
// ir.IdentityEmailConfirmationTrusted, or "" for none. Every server's
// identity wiring hands it to its runtime, with the notifier whose
// verification functions its routes run over.
func IdentityEmailConfirmation(schema *ir.Schema) string {
	for _, set := range schema.OperationSets {
		if cfg := set.UserSessions; cfg != nil && cfg.EmailConfirmation != "" && !cfg.NoLogin {
			return cfg.EmailConfirmation
		}
	}
	return ""
}

// IdentityOAuthAdministration reports whether schema's @userAdministration
// turns the administration set's OAuth grant routes on (#695).
func IdentityOAuthAdministration(schema *ir.Schema) bool {
	for _, set := range schema.OperationSets {
		if cfg := set.UserAdministration; cfg != nil && cfg.OAuth {
			return true
		}
	}
	return false
}

// IdentityRoleReview returns the active role-review config of schema's
// @userAdministration set (#625), or nil when reviewed role edits are off.
// It reads cfg.Review first, falling back to the permission placed on the
// expanded approveRoleProposal operation when review was inherited from the
// authDb's UserRole trait.
func IdentityRoleReview(schema *ir.Schema) *ir.RoleReviewConfig {
	for _, set := range schema.OperationSets {
		if cfg := set.UserAdministration; cfg != nil {
			if cfg.Review != nil {
				return cfg.Review
			}
			for _, op := range set.Operations {
				if op.IdentityOperation == ir.IdentityOpApproveRoleProposal && len(op.Permissions) > 0 {
					return &ir.RoleReviewConfig{Permission: op.Permissions[0]}
				}
			}
		}
	}
	return nil
}

// addIdentityErrorResponses adds to an operation's OpenAPI responses the
// errors the identity runtime answers the user model's operation op with
// (ir.IdentityOperationErrors): one response per status, whose description
// names each code it carries and when.
func addIdentityErrorResponses(responses map[string]interface{}, op string) {
	var statuses []int
	meanings := map[int][]string{}
	for _, e := range ir.IdentityOperationErrors(op) {
		if _, seen := meanings[e.Status]; !seen {
			statuses = append(statuses, e.Status)
		}
		meanings[e.Status] = append(meanings[e.Status], e.Code+": "+e.Meaning)
	}
	for _, status := range statuses {
		responses[strconv.Itoa(status)] = problemResponse(strings.Join(meanings[status], " "))
	}
}
