// Package erasureops adds the operator and owner routes of an @erasureRoot
// table to an API (#926). An API marks a class with no members
// @erasureOperations(Root) from @superschematic/api:
//
//	@erasureOperations(Workspace)
//	@requirePermission(["erasure.admin"])
//	export abstract class WorkspaceErasure {}
//
// Once the set passes verify.CheckErasureOperations, Expand fills it with six
// operations under erasure/<root_snake>: submitErasure, erasureStatus,
// erasureInventory, approveErasure, abortErasure, and drainErasure, along with
// their input and response types.
package erasureops

import (
	"fmt"
	"maps"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

const (
	uuidScalar     = "Identity.UUID"
	dateTimeScalar = "Temporal.DateTime"
	int64Scalar    = "Generic.Int64"
	jsonScalar     = "Generic.JSON"
)

// Plan is what the expansion adds for one @erasureOperations set.
type Plan struct {
	Operations []*ir.FieldDef
	Types      []*ir.TypeDef
	Scalars    []string
}

// PlanSet computes the operations and types for an @erasureOperations set.
func PlanSet(set *ir.OperationSet, db *ir.Schema, reg *registry.Registry) (*Plan, error) {
	if set == nil || set.ErasureOperations == nil {
		return nil, nil
	}
	rootName := set.ErasureOperations.Root
	root := db.Types[rootName]
	if root == nil || root.ErasureRoot == nil {
		return nil, fmt.Errorf("%s declares no @erasureRoot table %s", db.Name, rootName)
	}
	snake := codegen.ToSnakeCase(root.Name)
	prefix := ir.ErasurePath + "/" + snake
	perms := slices.Clone(set.Permissions)
	if len(perms) == 0 {
		perms = []string{ir.ErasureDefaultPermission}
	}
	policy := reg.ToolInvocationPolicy()
	hiddenMCP := false
	hiddenReason := ""
	if callers := set.ServiceCallers; callers != nil && callers.Mode == ir.ServiceCallersRequire {
		hiddenMCP = true
		hiddenReason = "Only the services that @requireService on " + set.Name + " admits call it (D37)."
	}

	makeOp := func(name, method, path, title, desc, capability string, replay ir.DocsReplayMode, idempotencyPtrs []string, mcpHandle string, args []*ir.ArgumentDef, retType string) *ir.FieldDef {
		op := &ir.FieldDef{
			Name:        name,
			Comment:     desc,
			Required:    true,
			HTTPMethod:  method,
			RestPath:    path,
			Auth:        true,
			Permissions: slices.Clone(perms),
			Docs: &ir.OperationDocs{
				Title:                  title,
				Description:            desc,
				Capability:             capability,
				Lifecycle:              ir.DocsLifecycleActive,
				Visibility:             ir.DocsVisibilityPublic,
				MappingStatus:          ir.DocsMappingStatusMapped,
				ReplayMode:             replay,
				IdempotencyKeyPointers: idempotencyPtrs,
			},
			Origin: ir.OriginErasure,
			ErasureOperation: &ir.ErasureOperation{
				Op:       name,
				Database: db.Name,
				Root:     root.Name,
			},
			Arguments: args,
			TypeRef:   ir.TypeRef{Name: retType},
		}
		if hiddenMCP {
			op.MCP = &ir.OperationMCP{Hidden: true, HiddenReason: hiddenReason}
		} else {
			op.MCP = &ir.OperationMCP{Handle: mcpHandle, Invocation: ir.MCPInvocation{Key: policy.Key, Value: policy.Default}}
		}
		return op
	}

	reqArg := func() *ir.ArgumentDef {
		return &ir.ArgumentDef{
			Name:    ir.ErasureRequestParam,
			Comment: "The erasure request id.",
			TypeRef: ir.TypeRef{Name: uuidScalar},
		}
	}

	ops := []*ir.FieldDef{
		makeOp(
			ir.ErasureOpSubmit,
			"POST",
			prefix,
			"Submit "+root.Name+" erasure",
			"Submits an idempotent cross-store erasure request for a "+root.Name+" row, returning its current stage.",
			"erasure."+snake+".submit",
			ir.DocsReplayModeIdempotent,
			[]string{"/input/requestId"},
			snake+"_submit_erasure",
			[]*ir.ArgumentDef{{Name: "input", Comment: "Request id, target root id, and optional mediating actor.", TypeRef: ir.TypeRef{Name: ir.ErasureSubmitInputType}, Required: true}},
			ir.ErasureStatusType,
		),
		makeOp(
			ir.ErasureOpStatus,
			"GET",
			prefix+"/{"+ir.ErasureRequestParam+"}",
			root.Name+" erasure status",
			"Returns the current stage, inventory digest, approval metadata, and diagnostics of an erasure request.",
			"erasure."+snake+".status",
			ir.DocsReplayModeReadOnly,
			nil,
			snake+"_erasure_status",
			[]*ir.ArgumentDef{reqArg()},
			ir.ErasureStatusType,
		),
		makeOp(
			ir.ErasureOpInventory,
			"GET",
			prefix+"/{"+ir.ErasureRequestParam+"}/inventory",
			root.Name+" erasure inventory",
			"Returns the frozen chunked inventory manifest and SHA-256 inventory digest of an erasure request.",
			"erasure."+snake+".inventory",
			ir.DocsReplayModeReadOnly,
			nil,
			snake+"_erasure_inventory",
			[]*ir.ArgumentDef{reqArg()},
			ir.ErasureInventoryType,
		),
		makeOp(
			ir.ErasureOpApprove,
			"POST",
			prefix+"/{"+ir.ErasureRequestParam+"}/approve",
			"Approve "+root.Name+" erasure",
			"Approves the inventory of an erasure request, bound strictly to its inventoryDigest: the first one, or a later one that lists what was written since.",
			"erasure."+snake+".approve",
			"",
			nil,
			snake+"_approve_erasure",
			[]*ir.ArgumentDef{
				reqArg(),
				{Name: "input", Comment: "The frozen inventoryDigest being approved.", TypeRef: ir.TypeRef{Name: ir.ErasureApproveInputType}, Required: true},
			},
			ir.ErasureStatusType,
		),
		makeOp(
			ir.ErasureOpAbort,
			"POST",
			prefix+"/{"+ir.ErasureRequestParam+"}/abort",
			"Abort "+root.Name+" erasure",
			"Aborts an erasure request in submitted, inventoried, approved, or fenced stage and restores writes; returns 409 from drained onward.",
			"erasure."+snake+".abort",
			"",
			nil,
			snake+"_abort_erasure",
			[]*ir.ArgumentDef{reqArg()},
			ir.ErasureStatusType,
		),
		makeOp(
			ir.ErasureOpDrain,
			"POST",
			prefix+"/{"+ir.ErasureRequestParam+"}/drain",
			"Advance "+root.Name+" erasure",
			"Triggers an executor pass to advance an erasure request through inventory, fencing, draining, purging, and verification.",
			"erasure."+snake+".drain",
			"",
			nil,
			snake+"_drain_erasure",
			[]*ir.ArgumentDef{reqArg()},
			ir.ErasureStatusType,
		),
	}

	return &Plan{
		Operations: ops,
		Types:      erasureTypes(),
		Scalars:    []string{uuidScalar, dateTimeScalar, int64Scalar, jsonScalar},
	}, nil
}

func erasureTypes() []*ir.TypeDef {
	field := func(name, typeName string, required bool, comment string) *ir.FieldDef {
		return &ir.FieldDef{Name: name, Comment: comment, TypeRef: ir.TypeRef{Name: typeName}, Required: required, Origin: ir.OriginErasure}
	}
	return []*ir.TypeDef{
		{
			Name:    ir.ErasureSubmitInputType,
			Comment: "Input for submitting an idempotent cross-store erasure request (#926).",
			Role:    ir.RoleEmbeddedStruct,
			Origin:  ir.OriginErasure,
			Fields: []*ir.FieldDef{
				field("requestId", uuidScalar, true, "Caller-supplied idempotency UUID for this erasure request."),
				field("rootId", uuidScalar, true, "Primary key of the @erasureRoot row to erase."),
				field("mediatingActor", uuidScalar, false, "Optional actor mediating the request."),
			},
		},
		{
			Name:    ir.ErasureApproveInputType,
			Comment: "Input for approving a frozen erasure inventory (#926).",
			Role:    ir.RoleEmbeddedStruct,
			Origin:  ir.OriginErasure,
			Fields: []*ir.FieldDef{
				field("inventoryDigest", "string", true, "SHA-256 hex digest of the frozen inventory being approved."),
			},
		},
		{
			Name:    ir.ErasureStatusType,
			Comment: "Current status of a staged cross-store erasure request (#926).",
			Role:    ir.RoleEmbeddedStruct,
			Origin:  ir.OriginErasure,
			Fields: []*ir.FieldDef{
				field("id", uuidScalar, true, "The erasure request id."),
				field("rootType", "string", true, "The @erasureRoot table's type name."),
				field("rootId", uuidScalar, true, "The root row's primary key."),
				field("stage", "string", true, "Current pipeline stage."),
				field("requestedBy", uuidScalar, false, "Principal that submitted the request."),
				field("mediatingActor", uuidScalar, false, "Actor mediating the request."),
				field("inventoryDigest", "string", false, "SHA-256 hex digest of the frozen inventory."),
				field("approvedBy", uuidScalar, false, "Principal that approved the inventory."),
				field("approvedAt", dateTimeScalar, false, "When the inventory was approved."),
				field("diagnostic", "string", false, "Last diagnostic recorded by the executor."),
				field("createdAt", dateTimeScalar, true, "When the request was submitted."),
				field("updatedAt", dateTimeScalar, true, "When the request was last updated."),
				field("abortedAt", dateTimeScalar, false, "When the request was aborted."),
				field("completedAt", dateTimeScalar, false, "When the request reached deleted."),
			},
		},
		{
			Name:    ir.ErasureChunkType,
			Comment: "One frozen manifest chunk of an erasure request (#926).",
			Role:    ir.RoleEmbeddedStruct,
			Origin:  ir.OriginErasure,
			Fields: []*ir.FieldDef{
				field("id", uuidScalar, true, "The chunk row id."),
				field("storeKind", "string", true, "Store kind: db, bucket, search, or memoryStore."),
				field("chunkSeq", int64Scalar, true, "Zero-based sequence number within storeKind."),
				field("payload", jsonScalar, true, "Chunk payload listing keys, prefixes, or ranges."),
				field("chunkDigest", "string", true, "SHA-256 hex digest of the chunk payload."),
				field("purgedAt", dateTimeScalar, false, "When the chunk was purged; null if not yet purged."),
			},
		},
		{
			Name:    ir.ErasureInventoryType,
			Comment: "Frozen chunked inventory manifest for an erasure request (#926).",
			Role:    ir.RoleEmbeddedStruct,
			Origin:  ir.OriginErasure,
			Fields: []*ir.FieldDef{
				field("requestId", uuidScalar, true, "The erasure request id."),
				field("rootType", "string", true, "The @erasureRoot table's type name."),
				field("rootId", uuidScalar, true, "The root row's primary key."),
				field("stage", "string", true, "Current pipeline stage."),
				field("inventoryDigest", "string", false, "SHA-256 hex digest over all frozen chunks."),
				{
					Name:     "chunks",
					Comment:  "Ordered manifest chunks for this request.",
					TypeRef:  ir.TypeRef{Name: ir.ErasureChunkType, IsArray: true},
					Required: true,
					Origin:   ir.OriginErasure,
				},
			},
		},
	}
}

// Expand fills every @erasureOperations set of api with its six routes and
// adds the erasure DTO types. Returns the scalar names used so the caller can
// hydrate any api did not hold.
func Expand(api, db *ir.Schema, reg *registry.Registry) ([]string, error) {
	if api == nil || db == nil {
		return nil, nil
	}
	var allScalars []string
	addedTypes := false
	for _, set := range api.OperationSets {
		if !set.IsErasureOperations() {
			continue
		}
		plan, err := PlanSet(set, db, reg)
		if err != nil {
			return nil, fmt.Errorf("erasureops: %s: %w", set.Name, err)
		}
		set.Operations = plan.Operations
		if !addedTypes {
			if api.Types == nil {
				api.Types = map[string]*ir.TypeDef{}
			}
			for _, td := range plan.Types {
				td.Owner = api.Name
				api.Types[td.Name] = td
			}
			addedTypes = true
		}
		if api.Scalars == nil {
			api.Scalars = map[string]*ir.ScalarDef{}
		}
		for _, name := range plan.Scalars {
			if !slices.Contains(allScalars, name) {
				allScalars = append(allScalars, name)
			}
			if api.Scalars[name] != nil {
				continue
			}
			def := &ir.ScalarDef{Name: name}
			if declared := db.Scalars[name]; declared != nil {
				copied := *declared
				copied.TypeMappings = maps.Clone(declared.TypeMappings)
				copied.ReservedWords = slices.Clone(declared.ReservedWords)
				def = &copied
			}
			api.Scalars[name] = def
		}
	}
	return allScalars, nil
}
