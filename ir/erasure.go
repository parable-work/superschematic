package ir

import (
	"fmt"
	"slices"
)

// Cross-store erasure (#926): deleting a whole tenant, user or party, and
// every row, history image, file, search entry and memory-store key that
// belongs to it, as a durable staged pipeline an operator can review,
// abort until the point of no return, and resume after a crash.
//
// A DB table marked @erasureRoot({ approval?, settleDelaySeconds?,
// retentionExempt? }) is a root an erasure request names by its key. The
// loader walks every table the root reaches (a to-one relation into a table
// already reached, the tenant column of a @tenantScoped table when the root
// is the @tenant table, and through those the @attachments and @references
// sub-tables, the @versionGraph tables and the @queue tables that relate to
// them) and records the result as the root's ErasureGraph, ordered leaf to
// root, so a purge deletes children before their parents. A reached table
// that must keep its rows (TypeDef.RequiresRetention) fails the build
// unless the root lists it in retentionExempt, where the purge anonymizes
// its rows instead of deleting them.
//
// Four DB classes marked @erasure("<part>") hold the pipeline's state, and
// the loader fills their fields ([ErasureParts]): the requests, their
// frozen manifests, the serving-write leases a replica holds around an
// external side effect, and the @queue that drives the executor. An API
// marks a class with no members @erasureOperations(Root) to serve the
// operator routes of one root (ErasureOperationNames).

// OriginErasure marks a field, an index, a type or an operation the loader
// added for erasure (#926): an @erasure class's fields, and an
// @erasureOperations set's operations and types.
const OriginErasure = "erasure"

// The approval modes of an erasure root (ErasureRootDef.Approval).
const (
	// ErasureApprovalRequired waits, after the inventory, for an operator
	// to approve the inventory's digest before anything is fenced.
	ErasureApprovalRequired = "required"
	// ErasureApprovalOwnerAutomatic approves the inventory's digest as
	// soon as it is frozen, for a root whose owner asked for the erasure
	// and needs no review.
	ErasureApprovalOwnerAutomatic = "owner-automatic"
)

// ErasureApprovals are the values of ErasureRootDef.Approval, in order.
var ErasureApprovals = []string{ErasureApprovalRequired, ErasureApprovalOwnerAutomatic}

// ErasureDefaultSettleDelaySeconds is the verification settle window of a
// root that declares none: how long the executor waits after the purge
// before it checks again that nothing of the root is left.
const ErasureDefaultSettleDelaySeconds = 30

// ErasureMaxSettleDelaySeconds bounds settleDelaySeconds: a day.
const ErasureMaxSettleDelaySeconds = 86400

// ErasureRootDef is the @erasureRoot declaration of a DB table (#926).
//
// In TypeScript: @erasureRoot({ approval?, settleDelaySeconds?, retentionExempt? })
type ErasureRootDef struct {
	// Approval is one of ErasureApprovals. Empty is
	// ErasureApprovalRequired.
	Approval string `json:"approval,omitempty" yaml:"approval,omitempty"`

	// SettleDelaySeconds is the verification settle window, from 0 to
	// ErasureMaxSettleDelaySeconds. Nil is
	// ErasureDefaultSettleDelaySeconds.
	SettleDelaySeconds *int `json:"settleDelaySeconds,omitempty" yaml:"settleDelaySeconds,omitempty"`

	// RetentionExempt are the tables the root reaches whose rows the
	// purge keeps, anonymized, instead of deleting: the tables that must
	// retain their rows (TypeDef.RequiresRetention) and any other the
	// app chooses to keep. Sorted by table.
	RetentionExempt []ErasureRetention `json:"retentionExempt,omitempty" yaml:"retentionExempt,omitempty"`

	// Graph is what the root reaches, which the loader fills after every
	// other expansion. The data forms have no key for it.
	Graph *ErasureGraph `json:"graph,omitempty" yaml:"graph,omitempty" jsonschema:"-"`
}

// ApprovalMode is the root's approval mode: Approval, else
// ErasureApprovalRequired.
func (d *ErasureRootDef) ApprovalMode() string {
	if d == nil || d.Approval == "" {
		return ErasureApprovalRequired
	}
	return d.Approval
}

// SettleDelay is the root's settle window in seconds: SettleDelaySeconds,
// else ErasureDefaultSettleDelaySeconds.
func (d *ErasureRootDef) SettleDelay() int {
	if d == nil || d.SettleDelaySeconds == nil {
		return ErasureDefaultSettleDelaySeconds
	}
	return *d.SettleDelaySeconds
}

// Exemption is the retention exemption of the table typeName, and false
// for a table the root does not exempt.
func (d *ErasureRootDef) Exemption(typeName string) (ErasureRetention, bool) {
	if d == nil {
		return ErasureRetention{}, false
	}
	for _, r := range d.RetentionExempt {
		if r.Table == typeName {
			return r, true
		}
	}
	return ErasureRetention{}, false
}

// ErasureRetention is one table of an erasure root's retentionExempt: a
// table whose rows the purge keeps. Written as the class alone, or as
// { table, anonymize }.
type ErasureRetention struct {
	// Table is the table's type name.
	Table string `json:"table" yaml:"table"`

	// Anonymize are the fields of the table the purge sets to null on each
	// retained row, beside the relation that reached it, which it always
	// clears so the row no longer names the erased root. Each is optional.
	Anonymize []string `json:"anonymize,omitempty" yaml:"anonymize,omitempty"`
}

// RequiresRetention reports whether the table must keep its rows through
// an erasure: an erasure root that reaches it fails the build unless its
// retentionExempt lists the table (#926). Covers @accessLog (including
// chained @accessLog) and @auditChain (#925) tables.
func (td *TypeDef) RequiresRetention() bool {
	return td != nil && (td.AccessLog != nil || td.AuditChain != nil)
}

// ErasureDef marks a DB class that is one of the erasure pipeline's tables
// (#926), its part one of ErasureParts. The loader fills its fields.
type ErasureDef struct {
	Part string `json:"part" yaml:"part"`
}

// The parts of the erasure pipeline, each a class the app declares with
// @erasure("<part>").
const (
	// ErasurePartRequests is the table of erasure requests, one per
	// request id, at most one active per root.
	ErasurePartRequests = "requests"
	// ErasurePartManifests is the table of a request's frozen inventory,
	// a chunk of keys per row.
	ErasurePartManifests = "manifests"
	// ErasurePartServingLeases is the table of serving-write leases.
	ErasurePartServingLeases = "servingLeases"
	// ErasurePartWork is the @queue whose messages drive the executor.
	ErasurePartWork = "work"
)

// ErasureParts are the parts of the pipeline, in order.
var ErasureParts = []string{ErasurePartRequests, ErasurePartManifests, ErasurePartServingLeases, ErasurePartWork}

// The stages of an erasure request, in order, and its terminal abort.
const (
	ErasureStageSubmitted   = "submitted"
	ErasureStageInventoried = "inventoried"
	ErasureStageApproved    = "approved"
	ErasureStageFenced      = "fenced"
	ErasureStageDrained     = "drained"
	ErasureStagePurging     = "purging"
	ErasureStageVerifying   = "verifying"
	ErasureStageDeleted     = "deleted"
	ErasureStageAborted     = "aborted"
)

// ErasureStages are the stages of a request that runs to the end, in
// order.
var ErasureStages = []string{
	ErasureStageSubmitted, ErasureStageInventoried, ErasureStageApproved, ErasureStageFenced,
	ErasureStageDrained, ErasureStagePurging, ErasureStageVerifying, ErasureStageDeleted,
}

// ErasureFencedStages are the stages in which the root is fenced: every
// serving write against it is refused (403 root_fenced).
var ErasureFencedStages = []string{ErasureStageFenced, ErasureStageDrained, ErasureStagePurging, ErasureStageVerifying}

// ErasureAbortableStages are the stages an abort is accepted in; from
// drained on it is refused (409 erasure_irreversible).
var ErasureAbortableStages = []string{ErasureStageSubmitted, ErasureStageInventoried, ErasureStageApproved, ErasureStageFenced}

// The store kinds of a manifest chunk.
const (
	ErasureStoreDB          = "db"
	ErasureStoreBucket      = "bucket"
	ErasureStoreSearch      = "search"
	ErasureStoreMemoryStore = "memoryStore"
)

// ErasureStoreKinds are the store kinds in the order the purge clears
// them: objects first, then the search index, the memory store, and the
// rows last, leaf to root.
var ErasureStoreKinds = []string{ErasureStoreBucket, ErasureStoreSearch, ErasureStoreMemoryStore, ErasureStoreDB}

// The fields of an @erasure("requests") table, which the loader adds.
const (
	ErasureRequestIDField              = "id"
	ErasureRequestRootTypeField        = "rootType"
	ErasureRequestRootIDField          = "rootId"
	ErasureRequestStageField           = "stage"
	ErasureRequestRequestedByField     = "requestedBy"
	ErasureRequestMediatingActorField  = "mediatingActor"
	ErasureRequestInventoryDigestField = "inventoryDigest"
	ErasureRequestApprovedByField      = "approvedBy"
	ErasureRequestApprovedAtField      = "approvedAt"
	ErasureRequestLeaseHolderField     = "leaseHolder"
	ErasureRequestLeaseGenerationField = "leaseGeneration"
	ErasureRequestLeaseExpiresAtField  = "leaseExpiresAt"
	ErasureRequestDiagnosticField      = "diagnostic"
	ErasureRequestFenceWritersField    = "fenceWriters"
	ErasureRequestCreatedAtField       = "createdAt"
	ErasureRequestUpdatedAtField       = "updatedAt"
	ErasureRequestAbortedAtField       = "abortedAt"
	ErasureRequestCompletedAtField     = "completedAt"
)

// The fields of an @erasure("manifests") table, which the loader adds.
const (
	ErasureManifestIDField          = "id"
	ErasureManifestRequestField     = "requestId"
	ErasureManifestStoreKindField   = "storeKind"
	ErasureManifestChunkSeqField    = "chunkSeq"
	ErasureManifestPayloadField     = "payload"
	ErasureManifestChunkDigestField = "chunkDigest"
	ErasureManifestPurgedAtField    = "purgedAt"
	ErasureManifestCreatedAtField   = "createdAt"
)

// The fields of an @erasure("servingLeases") table, which the loader adds.
const (
	ErasureLeaseIDField         = "id"
	ErasureLeaseRootTypeField   = "rootType"
	ErasureLeaseRootIDField     = "rootId"
	ErasureLeaseOperationField  = "operation"
	ErasureLeaseHolderField     = "holder"
	ErasureLeaseExpiresAtField  = "expiresAt"
	ErasureLeaseReleasedAtField = "releasedAt"
	ErasureLeaseCreatedAtField  = "createdAt"
)

// The fields of an @erasure("work") queue's message, which the loader adds.
const (
	ErasureWorkRequestField = "requestId"
	ErasureWorkStageField   = "stage"
)

// ErasureActiveRootIndex is the name of the requests table's partial
// unique index that keeps one active request per root.
const ErasureActiveRootIndex = "active_root"

// ErasureFencedSQLState is the SQLSTATE the fence's triggers raise on a
// write into a fenced root: every runtime maps it to 403 root_fenced.
const ErasureFencedSQLState = "SSE01"

// The problem codes of erasure.
const (
	// ErasureCodeRootFenced refuses a write, or a serving-write lease,
	// against a root an erasure has fenced: 403.
	ErasureCodeRootFenced = "root_fenced"
	// ErasureCodeIrreversible refuses an abort from drained on: 409.
	ErasureCodeIrreversible = "erasure_irreversible"
	// ErasureCodeConflict refuses a request for a root that already has
	// an active request under another id, and a stage change the request
	// is not in the stage for: 409.
	ErasureCodeConflict = "conflict"
	// ErasureCodeDigestMismatch refuses an approval whose digest is not
	// the frozen inventory's: 409.
	ErasureCodeDigestMismatch = "digest_mismatch"
	// ErasureCodeServingLeaseLost answers a serving write whose lease
	// expired or whose heartbeat failed before it finished: 503, so the
	// client retries it.
	ErasureCodeServingLeaseLost = "serving_lease_lost"
)

// Why a table is in an erasure graph (ErasureNode.Reason).
const (
	// ErasureViaRoot is the root itself.
	ErasureViaRoot = "root"
	// ErasureViaRelation is a table with a to-one relation into a table
	// the graph already holds.
	ErasureViaRelation = "relation"
	// ErasureViaTenant is a @tenantScoped table, reached by its tenant
	// column, of a root that is the @tenant table.
	ErasureViaTenant = "tenantScoped"
	// ErasureViaAttachments is an @attachments sub-table.
	ErasureViaAttachments = "attachments"
	// ErasureViaReferences is a @references sub-table.
	ErasureViaReferences = "references"
	// ErasureViaVersionGraph is a table of a @versionGraph.
	ErasureViaVersionGraph = "versionGraph"
	// ErasureViaQueue is a @queue's table.
	ErasureViaQueue = "queue"
	// ErasureViaMentions is the sub-table of the people a @mentions table's
	// documents mention (#1348), reached from the people.
	ErasureViaMentions = "mentions"
	// ErasureViaInvitations is the @invitations table (#1360), reached from
	// the User table by who accepted an invitation, or by the address it
	// names.
	ErasureViaInvitations = "invitations"
)

// ErasureGraph is what an erasure root reaches (#926): every table whose
// rows belong to a root row, ordered leaf to root, so deleting the tables'
// rows in order never breaks a foreign key. The root is the last node.
type ErasureGraph struct {
	// Root is the root's type name.
	Root string `json:"root" yaml:"root"`

	// Tenant reports whether the root is the @tenant table: its rows'
	// bucket objects and memory-store keys sit under the tenant's prefix,
	// which the inventory lists.
	Tenant bool `json:"tenant,omitempty" yaml:"tenant,omitempty"`

	// Nodes are the tables, leaf to root. The @invitations table is there
	// twice when the root reaches the User table (#1360): by who accepted
	// an invitation, and by the address it names.
	Nodes []*ErasureNode `json:"nodes" yaml:"nodes"`

	// References are the @references sub-tables of the database, by type
	// name, sorted: a reference whose target is an erased row is deleted
	// with it, wherever its own row lives.
	References []string `json:"references,omitempty" yaml:"references,omitempty"`
}

// Node is the graph's first node of the table typeName, or nil.
func (g *ErasureGraph) Node(typeName string) *ErasureNode {
	if g == nil {
		return nil
	}
	for _, n := range g.Nodes {
		if n.Table == typeName {
			return n
		}
	}
	return nil
}

// Tables are the type names of the graph's nodes, leaf to root.
func (g *ErasureGraph) Tables() []string {
	if g == nil {
		return nil
	}
	out := make([]string, 0, len(g.Nodes))
	for _, n := range g.Nodes {
		out = append(out, n.Table)
	}
	return out
}

// ErasureNode is one table of an erasure graph.
type ErasureNode struct {
	// Table is the table's type name.
	Table string `json:"table" yaml:"table"`

	// Reason is why the graph holds it: one of the ErasureVia constants.
	Reason string `json:"reason" yaml:"reason"`

	// Path are the hops from the table up to the root, in order; empty for
	// the root. A row of the table belongs to the root row its path ends
	// at.
	Path []ErasureHop `json:"path,omitempty" yaml:"path,omitempty"`

	// Retain reports whether the root's retentionExempt lists the table:
	// the purge keeps its rows, clears the first hop's relation and sets
	// Anonymize's fields to null, instead of deleting them. The graph
	// reaches no table through a retained one.
	Retain bool `json:"retain,omitempty" yaml:"retain,omitempty"`

	// Anonymize are the fields of a retained table the purge sets to null.
	Anonymize []string `json:"anonymize,omitempty" yaml:"anonymize,omitempty"`

	// Detach are the optional to-one relations of the table into tables
	// that come after it in the order which are also on a cycle with it:
	// the purge sets them to null before it deletes the cycle's rows.
	Detach []string `json:"detach,omitempty" yaml:"detach,omitempty"`

	// Versioned reports whether the table is @versioned: the purge deletes
	// its rows' history images after the rows, since a delete writes one.
	Versioned bool `json:"versioned,omitempty" yaml:"versioned,omitempty"`

	// Searchable reports whether the table is @searchable: the purge
	// deletes its rows' entries in the search index.
	Searchable bool `json:"searchable,omitempty" yaml:"searchable,omitempty"`

	// Objects reports whether the table is an @attachments sub-table,
	// whose rows name bucket objects: the inventory records each row's
	// object, pending uploads among them, and the purge deletes it.
	Objects bool `json:"objects,omitempty" yaml:"objects,omitempty"`
}

// ErasureHop is one hop of an erasure node's path: from a row of the table
// to the row of Table it belongs to.
type ErasureHop struct {
	// Field is the to-one relation of the row that names its parent, or the
	// field that holds what ParentField names; empty for a tenant hop.
	Field string `json:"field,omitempty" yaml:"field,omitempty"`

	// ParentField is the parent's field Field's value is, when it is not
	// the parent's key: an invitation names a user by the address they sign
	// in with (#1360).
	ParentField string `json:"parentField,omitempty" yaml:"parentField,omitempty"`

	// Tenant reports whether the hop is the row's tenant column, to the
	// @tenant table.
	Tenant bool `json:"tenant,omitempty" yaml:"tenant,omitempty"`

	// Table is the parent's type name.
	Table string `json:"table" yaml:"table"`
}

// ErasureOperationsConfig is @erasureOperations(Root) on an operation set
// (#926).
type ErasureOperationsConfig struct {
	// Root is the type name of the @erasureRoot table of the API's
	// database whose erasures the set serves.
	Root string `json:"root" yaml:"root"`
}

// IsErasureOperations reports whether the set is @erasureOperations, whose
// operations the loader adds.
func (s *OperationSet) IsErasureOperations() bool {
	return s != nil && s.ErasureOperations != nil
}

// The operations of an @erasureOperations set, each a route below the
// API's prefix: erasure/<root>/...
const (
	ErasureOpSubmit    = "submitErasure"
	ErasureOpStatus    = "erasureStatus"
	ErasureOpInventory = "erasureInventory"
	ErasureOpApprove   = "approveErasure"
	ErasureOpAbort     = "abortErasure"
	ErasureOpDrain     = "drainErasure"
)

// ErasureOperationNames are the set's operations, in order.
var ErasureOperationNames = []string{ErasureOpSubmit, ErasureOpStatus, ErasureOpInventory, ErasureOpApprove, ErasureOpAbort, ErasureOpDrain}

// ErasureDefaultPermission is the permission an @erasureOperations set's
// operations need when its class names none.
const ErasureDefaultPermission = "erasure.admin"

// ErasureRequestParam is the path parameter that names a request.
const ErasureRequestParam = "request"

// The types the loader adds for an @erasureOperations set.
const (
	ErasureSubmitInputType  = "ErasureSubmitInput"
	ErasureApproveInputType = "ErasureApproveInput"
	ErasureStatusType       = "ErasureStatus"
	ErasureChunkType        = "ErasureChunk"
	ErasureInventoryType    = "ErasureInventory"
)

// ErasureOperation marks an operation the loader added for an
// @erasureOperations set (#926): a server routes it to the runtime's
// erasure engine.
type ErasureOperation struct {
	// Op is the operation, one of ErasureOperationNames.
	Op string `json:"op" yaml:"op"`

	// Database is the DB service whose tables hold the root and the
	// pipeline.
	Database string `json:"database" yaml:"database"`

	// Root is the root's type name.
	Root string `json:"root" yaml:"root"`
}

// ErasurePath is the route prefix of the root typeName's operations, below
// the API's prefix: erasure/<type name in snake case>, which the loader
// computes; this is its stable part.
const ErasurePath = "erasure"

// ErasureRoots are the schema's @erasureRoot tables, sorted by name.
func (s *Schema) ErasureRoots() []*TypeDef {
	if s == nil {
		return nil
	}
	var out []*TypeDef
	for _, name := range s.typeNames() {
		if td := s.Types[name]; td != nil && td.ErasureRoot != nil {
			out = append(out, td)
		}
	}
	return out
}

// ErasurePart is the schema's class of the erasure part part, or nil.
func (s *Schema) ErasurePart(part string) *TypeDef {
	if s == nil {
		return nil
	}
	for _, name := range s.typeNames() {
		if td := s.Types[name]; td != nil && td.Erasure != nil && td.Erasure.Part == part {
			return td
		}
	}
	return nil
}

// validateErasure checks what an @erasureRoot or @erasure declaration
// decides alone.
func validateErasure(td *TypeDef) error {
	if d := td.ErasureRoot; d != nil {
		if d.Approval != "" && !slices.Contains(ErasureApprovals, d.Approval) {
			return fmt.Errorf("type %q: @erasureRoot approval %q is not one of %v", td.Name, d.Approval, ErasureApprovals)
		}
		if d.SettleDelaySeconds != nil && (*d.SettleDelaySeconds < 0 || *d.SettleDelaySeconds > ErasureMaxSettleDelaySeconds) {
			return fmt.Errorf("type %q: @erasureRoot settleDelaySeconds %d is not between 0 and %d", td.Name, *d.SettleDelaySeconds, ErasureMaxSettleDelaySeconds)
		}
		seen := map[string]bool{}
		for _, r := range d.RetentionExempt {
			if r.Table == "" {
				return fmt.Errorf("type %q: @erasureRoot retentionExempt names a table with no name", td.Name)
			}
			if seen[r.Table] {
				return fmt.Errorf("type %q: @erasureRoot retentionExempt names %s twice", td.Name, r.Table)
			}
			seen[r.Table] = true
		}
	}
	if d := td.Erasure; d != nil && !slices.Contains(ErasureParts, d.Part) {
		return fmt.Errorf("type %q: @erasure part %q is not one of %v", td.Name, d.Part, ErasureParts)
	}
	return nil
}
