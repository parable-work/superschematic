// Package erasure expands a DB schema's @erasure("<part>") declarations (#926)
// into ordinary tables and queues, and derives each @erasureRoot table's
// deterministic leaf-to-root ErasureGraph.
//
// Expand runs before verify.Run so verification checks the expanded fields and
// indexes uniformly. Every field and index it adds carries ir.OriginErasure so
// the schema writer skips them and writes the @erasure declaration instead.
package erasure

import (
	"maps"
	"slices"

	"github.com/parable-work/superschematic/internal/loader/fielddef"
	ir "github.com/parable-work/superschematic/ir"
)

// Scalars the added @erasure fields use.
const (
	uuidScalar     = "Identity.UUID"
	dateTimeScalar = "Temporal.DateTime"
	int64Scalar    = "Generic.Int64"
	jsonScalar     = "Generic.JSON"
)

// Expand fills the fields and indexes of every @erasure("<part>") class that
// declares none. It returns the scalar names any added fields reference so the
// loader can hydrate them from the registry.
func Expand(schema *ir.Schema) []string {
	if schema == nil || schema.Kind != ir.SchemaKindDB {
		return nil
	}
	requestsTable := schema.ErasurePart(ir.ErasurePartRequests)
	used := false
	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		td := schema.Types[name]
		if td == nil || td.Erasure == nil || len(td.Fields) > 0 {
			continue
		}
		fields, indexes := partFields(td.Erasure.Part, td.Queue != nil, requestsTable)
		if fields == nil {
			continue
		}
		fill(td, fields, indexes)
		used = true
	}
	if !used {
		return nil
	}
	scalars := []string{uuidScalar, dateTimeScalar, int64Scalar, jsonScalar}
	if schema.Scalars == nil {
		schema.Scalars = map[string]*ir.ScalarDef{}
	}
	for _, name := range scalars {
		if schema.Scalars[name] == nil {
			schema.Scalars[name] = &ir.ScalarDef{Name: name}
		}
	}
	return scalars
}

// ExpandExternal fills @erasure classes of another service the schema reads
// (for cross-service @source views), mirroring notifications.ExpandExternal.
func ExpandExternal(types map[string]*ir.TypeDef) {
	for _, name := range slices.Sorted(maps.Keys(types)) {
		td := types[name]
		if td == nil || td.Erasure == nil || len(td.Fields) > 0 {
			continue
		}
		if fields, indexes := partFields(td.Erasure.Part, td.Queue != nil, nil); fields != nil {
			fill(td, fields, indexes)
		}
	}
}

func fill(td *ir.TypeDef, fields []*ir.FieldDef, indexes []ir.IndexDef) {
	for _, fd := range fields {
		fd.Origin = ir.OriginErasure
	}
	for i := range indexes {
		indexes[i].Origin = ir.OriginErasure
	}
	td.Fields = fields
	td.Indexes = append(td.Indexes, indexes...)
}

// partFields returns the fields and indexes of one @erasure("<part>") class.
// The work part is a @queue class; the other three are regular tables. A part
// of the wrong role gets no fields, which verify.checkErasure refuses.
func partFields(part string, queue bool, requestsTable *ir.TypeDef) ([]*ir.FieldDef, []ir.IndexDef) {
	if (part == ir.ErasurePartWork) != queue {
		return nil, nil
	}
	switch part {
	case ir.ErasurePartRequests:
		return requestFields()
	case ir.ErasurePartManifests:
		return manifestFields(requestsTable)
	case ir.ErasurePartServingLeases:
		return servingLeaseFields()
	case ir.ErasurePartWork:
		return workFields(), nil
	}
	return nil, nil
}

func requestFields() ([]*ir.FieldDef, []ir.IndexDef) {
	submitted := ir.ErasureStageSubmitted
	zero := "0"
	return []*ir.FieldDef{
		fielddef.Key(),
		fielddef.Required(ir.ErasureRequestRootTypeField, "string", "The @erasureRoot table's type name."),
		fielddef.Required(ir.ErasureRequestRootIDField, uuidScalar, "The root row's primary key."),
		fielddef.WithDefault(fielddef.Required(ir.ErasureRequestStageField, "string", "Current pipeline stage: submitted, inventoried, approved, fenced, drained, purging, verifying, deleted, or aborted."), &submitted),
		fielddef.Optional(ir.ErasureRequestRequestedByField, uuidScalar, "Principal that submitted the erasure request."),
		fielddef.Optional(ir.ErasureRequestMediatingActorField, uuidScalar, "Actor mediating the request on behalf of another principal."),
		fielddef.Optional(ir.ErasureRequestInventoryDigestField, "string", "Deterministic SHA-256 hex digest of the frozen inventory manifest."),
		fielddef.Optional(ir.ErasureRequestApprovedByField, uuidScalar, "Principal that approved the frozen inventory digest."),
		fielddef.Optional(ir.ErasureRequestApprovedAtField, dateTimeScalar, "When the frozen inventory was approved."),
		fielddef.Optional(ir.ErasureRequestLeaseHolderField, "string", "Identifier of the executor currently holding the work lease."),
		fielddef.WithDefault(fielddef.Required(ir.ErasureRequestLeaseGenerationField, int64Scalar, "Monotonic fencing generation incremented on each lease claim."), &zero),
		fielddef.Optional(ir.ErasureRequestLeaseExpiresAtField, dateTimeScalar, "When the executor lease expires."),
		fielddef.Optional(ir.ErasureRequestDiagnosticField, "string", "Last diagnostic or retry detail recorded by the executor."),
		fielddef.Optional(ir.ErasureRequestFenceWritersField, "string", "The transactions that were writing the root when it was fenced and are still open; the drain waits for them."),
		fielddef.WithDefault(fielddef.Required(ir.ErasureRequestCreatedAtField, dateTimeScalar, "When the request was created."), fielddef.Now()),
		fielddef.WithDefault(fielddef.Required(ir.ErasureRequestUpdatedAtField, dateTimeScalar, "When the request was last updated."), fielddef.Now()),
		fielddef.Optional(ir.ErasureRequestAbortedAtField, dateTimeScalar, "When the request was aborted."),
		fielddef.Optional(ir.ErasureRequestCompletedAtField, dateTimeScalar, "When the request reached deleted."),
	}, []ir.IndexDef{
		{
			Keys:   ir.IndexKeys(ir.ErasureRequestRootTypeField, ir.ErasureRequestRootIDField),
			Unique: true,
			Name:   ir.ErasureActiveRootIndex,
			Where:  "stage NOT IN ('aborted', 'deleted')",
		},
		{
			Keys: ir.IndexKeys(ir.ErasureRequestStageField, ir.ErasureRequestUpdatedAtField),
			Name: "stage",
		},
	}
}

func manifestFields(requestsTable *ir.TypeDef) ([]*ir.FieldDef, []ir.IndexDef) {
	reqField := fielddef.Required(ir.ErasureManifestRequestField, uuidScalar, "The erasure request this manifest chunk belongs to.")
	if requestsTable != nil {
		reqField = &ir.FieldDef{
			Name:        ir.ErasureManifestRequestField,
			SQLName:     "request_id",
			Description: "The erasure request this manifest chunk belongs to.",
			TypeRef:     ir.TypeRef{Name: requestsTable.Name},
			Required:    true,
			Relation:    &ir.RelationDef{Type: requestsTable.Name, OnDelete: "CASCADE"},
		}
	}
	return []*ir.FieldDef{
		fielddef.Key(),
		reqField,
		fielddef.Required(ir.ErasureManifestStoreKindField, "string", "Store kind for this chunk: db, bucket, search, or memoryStore."),
		fielddef.Required(ir.ErasureManifestChunkSeqField, int64Scalar, "Zero-based chunk sequence within (requestId, storeKind)."),
		fielddef.Required(ir.ErasureManifestPayloadField, jsonScalar, "Bounded chunk payload of keys, prefixes, or table ranges."),
		fielddef.Required(ir.ErasureManifestChunkDigestField, "string", "SHA-256 hex digest of this chunk's canonical payload."),
		fielddef.Optional(ir.ErasureManifestPurgedAtField, dateTimeScalar, "When this chunk was idempotently purged."),
		fielddef.WithDefault(fielddef.Required(ir.ErasureManifestCreatedAtField, dateTimeScalar, "When this chunk was written."), fielddef.Now()),
	}, []ir.IndexDef{
		{
			Keys:   ir.IndexKeys(ir.ErasureManifestRequestField, ir.ErasureManifestStoreKindField, ir.ErasureManifestChunkSeqField),
			Unique: true,
			Name:   "request_chunk",
		},
		{
			Keys: ir.IndexKeys(ir.ErasureManifestRequestField, ir.ErasureManifestPurgedAtField),
			Name: "request_unpurged",
		},
	}
}

func servingLeaseFields() ([]*ir.FieldDef, []ir.IndexDef) {
	return []*ir.FieldDef{
		fielddef.Key(),
		fielddef.Required(ir.ErasureLeaseRootTypeField, "string", "The @erasureRoot table's type name."),
		fielddef.Required(ir.ErasureLeaseRootIDField, uuidScalar, "The root row's primary key."),
		fielddef.Required(ir.ErasureLeaseOperationField, "string", "External side-effect operation guarded by this lease."),
		fielddef.Required(ir.ErasureLeaseHolderField, "string", "Replica or worker identifier holding this lease."),
		fielddef.Required(ir.ErasureLeaseExpiresAtField, dateTimeScalar, "Heartbeat expiry timestamp; leases past this time are reaped during drain."),
		fielddef.Optional(ir.ErasureLeaseReleasedAtField, dateTimeScalar, "When the guard released this lease."),
		fielddef.WithDefault(fielddef.Required(ir.ErasureLeaseCreatedAtField, dateTimeScalar, "When the lease was acquired."), fielddef.Now()),
	}, []ir.IndexDef{
		{
			Keys: ir.IndexKeys(ir.ErasureLeaseRootTypeField, ir.ErasureLeaseRootIDField, ir.ErasureLeaseExpiresAtField),
			Name: "root_expiry",
		},
	}
}

func workFields() []*ir.FieldDef {
	return []*ir.FieldDef{
		fielddef.Required(ir.ErasureWorkRequestField, uuidScalar, "The erasure request to advance."),
		fielddef.Required(ir.ErasureWorkStageField, "string", "The stage expected when this work item was enqueued."),
	}
}
