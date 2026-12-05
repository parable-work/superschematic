// Package moderationops adds moderation routes to an API for a
// @moderationOperations(Table) operation set (#931):
//   - POST /api/<table>/{id}/report: submit a private abuse report on a row
//   - GET /api/moderation/queue: paginated open reports grouped by target
//   - POST /api/moderation/act: atomic dismiss/remove/timeout/ban/escalate
//
// Because these expand into standard ir.FieldDef operations on the
// OperationSet with generated @docs and types/enums, OpenAPI and all four SDKs
// (TypeScript, Go, Python, Rust) automatically emit typed methods for them.
package moderationops

import (
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

const (
	uuidScalar     = "Identity.UUID"
	int64Scalar    = "Generic.Int64"
	dateTimeScalar = "Temporal.DateTime"
)

const (
	ReportInputType       = "ModerationReportInput"
	ReportResultType      = "ModerationReportResult"
	ReportStatusEnum      = "ModerationReportStatus"
	ActionEnum            = "ModerationAction"
	QueueReportType       = "ModerationQueueReport"
	AuthorHistoryType     = "ModerationAuthorHistory"
	QueueItemType         = "ModerationQueueItem"
	ActInputType          = "ModerationActInput"
	ActResultType         = "ModerationActResult"
	ReportPathParam       = "id"
	TargetTypeQueryParam  = "targetType"
	InputArgument         = "input"
	ActionHiddenMCPReason = "Moderation enforcement actions require explicit human moderator judgment and stay HTTP routes (#931)."
)

// Added is a type or enum the expansion adds.
type Added struct {
	Kind string
	Name string
}

// Plan holds everything the expansion adds for one @moderationOperations set.
type Plan struct {
	Table      string
	Operations []*ir.FieldDef
	Types      []*ir.TypeDef
	Enums      []*ir.EnumDef
	Added      []Added
	Scalars    []string
}

// ReportPath returns the REST path below /api for submitting a report on table.
func ReportPath(table, keyField string) string {
	return codegen.ToKebabCase(table) + "/{" + keyField + "}/report"
}

// ReportOperationName returns the operation name for submitting a report on table.
func ReportOperationName(table string) string {
	return "report" + table
}

// PlanSet computes the operations, types, and enums for a @moderationOperations set.
func PlanSet(set *ir.OperationSet, db *ir.Schema, reg *registry.Registry, includeShared bool) (*Plan, error) {
	cfg := set.ModerationOperations
	if cfg == nil {
		return nil, fmt.Errorf("moderationops: %s is not a @moderationOperations set", set.Name)
	}
	td := db.Types[cfg.Table]
	if td == nil {
		return nil, fmt.Errorf("moderationops: %s: %s declares no table %s", set.Name, db.Name, cfg.Table)
	}
	modCfg, ok := td.ModerationConfig()
	if !ok {
		return nil, fmt.Errorf("moderationops: %s: %s does not implement Moderation", set.Name, cfg.Table)
	}
	keyField := tableKeyField(td)
	if keyField == nil {
		return nil, fmt.Errorf("moderationops: %s: %s has no @key field", set.Name, cfg.Table)
	}
	ownerPerm := modCfg.OwnerPermission
	if cfg.OwnerPermission != "" {
		ownerPerm = cfg.OwnerPermission
	}
	baseMarker := ir.ModerationOperation{
		Database:            db.Name,
		Table:               td.Name,
		ModeratorPermission: modCfg.ModeratorPermission,
		EscalatePermission:  modCfg.EffectiveEscalatePermission(),
		OwnerPermission:     ownerPerm,
		Reasons:             slices.Clone(modCfg.Reasons),
		TombstoneField:      modCfg.TombstoneField,
		AuthorField:         modCfg.AuthorField,
		KeyField:            keyField.Name,
	}

	p := &Plan{Table: td.Name}
	b := &builder{plan: p, named: map[string]bool{}}
	policy := reg.ToolInvocationPolicy()

	p.Operations = append(p.Operations, b.reportOp(set, td, keyField, baseMarker, policy))
	if includeShared {
		p.Operations = append(p.Operations, b.queueOp(set, baseMarker, policy))
		p.Operations = append(p.Operations, b.actOp(set, baseMarker))
	}
	return p, nil
}

// Expand expands every @moderationOperations set in schema, returning added scalar names.
func Expand(schema *ir.Schema, db *ir.Schema, reg *registry.Registry) ([]string, error) {
	if schema == nil || db == nil {
		return nil, nil
	}
	var addedScalars []string
	sharedEmitted := false
	for _, set := range schema.OperationSets {
		if !set.IsModerationOperations() {
			continue
		}
		if len(set.Operations) > 0 {
			// Already expanded.
			sharedEmitted = true
			continue
		}
		plan, err := PlanSet(set, db, reg, !sharedEmitted)
		if err != nil {
			return nil, err
		}
		sharedEmitted = true
		set.Operations = append(set.Operations, plan.Operations...)
		if schema.Types == nil {
			schema.Types = map[string]*ir.TypeDef{}
		}
		if schema.Enums == nil {
			schema.Enums = map[string]*ir.EnumDef{}
		}
		if schema.Scalars == nil {
			schema.Scalars = map[string]*ir.ScalarDef{}
		}
		for _, td := range plan.Types {
			if schema.Types[td.Name] == nil {
				td.Owner = schema.Name
				schema.Types[td.Name] = td
			}
		}
		for _, ed := range plan.Enums {
			if schema.Enums[ed.Name] == nil {
				ed.Owner = schema.Name
				schema.Enums[ed.Name] = ed
			}
		}
		for _, scalar := range plan.Scalars {
			if schema.Scalars[scalar] == nil {
				schema.Scalars[scalar] = &ir.ScalarDef{Name: scalar}
			}
			if !slices.Contains(addedScalars, scalar) {
				addedScalars = append(addedScalars, scalar)
			}
		}
	}
	return addedScalars, nil
}

func tableKeyField(td *ir.TypeDef) *ir.FieldDef {
	for _, fd := range td.Fields {
		if fd != nil && fd.Key {
			return fd
		}
	}
	return nil
}

type builder struct {
	plan  *Plan
	named map[string]bool
}

func (b *builder) useScalar(name string) {
	if !slices.Contains(b.plan.Scalars, name) {
		b.plan.Scalars = append(b.plan.Scalars, name)
	}
}

func (b *builder) addType(td *ir.TypeDef) ir.TypeRef {
	if !b.named[td.Name] {
		b.named[td.Name] = true
		td.Origin = ir.OriginModeration
		for _, fd := range td.Fields {
			if fd != nil {
				fd.Origin = ir.OriginModeration
			}
		}
		b.plan.Types = append(b.plan.Types, td)
		b.plan.Added = append(b.plan.Added, Added{Kind: "type", Name: td.Name})
	}
	return ir.TypeRef{Name: td.Name}
}

func (b *builder) addEnum(ed *ir.EnumDef) ir.TypeRef {
	if !b.named[ed.Name] {
		b.named[ed.Name] = true
		ed.Origin = ir.OriginModeration
		b.plan.Enums = append(b.plan.Enums, ed)
		b.plan.Added = append(b.plan.Added, Added{Kind: "enum", Name: ed.Name})
	}
	return ir.TypeRef{Name: ed.Name}
}

func (b *builder) reportOp(set *ir.OperationSet, td *ir.TypeDef, keyField *ir.FieldDef, marker ir.ModerationOperation, policy registry.ToolInvocationPolicy) *ir.FieldDef {
	marker.Operation = ir.ModerationOpReport
	if keyField.TypeRef.Name == uuidScalar || keyField.TypeRef.Name == int64Scalar {
		b.useScalar(keyField.TypeRef.Name)
	}
	reasonEnum := b.reasonEnum(td.Name, marker.Reasons)
	inputRef := b.reportInput(td.Name, reasonEnum)
	resultRef := b.reportResult()

	desc := fmt.Sprintf("Files a private abuse report on a %s row as an authenticated reader. Validates the reason and deduplicates open reports per caller without exposing existing reports.", td.Name)
	op := &ir.FieldDef{
		Name:       ReportOperationName(td.Name),
		Comment:    desc,
		Required:   true,
		HTTPMethod: "POST",
		RestPath:   ReportPath(td.Name, keyField.Name),
		Auth:       true,
		Arguments: []*ir.ArgumentDef{
			{
				Name:     keyField.Name,
				Comment:  fmt.Sprintf("The key of the %s row being reported.", td.Name),
				TypeRef:  keyField.TypeRef,
				Required: true,
			},
			{
				Name:     InputArgument,
				Comment:  "The report reason and optional private note.",
				TypeRef:  inputRef,
				Required: true,
			},
		},
		TypeRef: resultRef,
		Docs: &ir.OperationDocs{
			Title:         fmt.Sprintf("Report %s", td.Name),
			Description:   desc,
			Capability:    "moderation." + codegen.ToKebabCase(td.Name) + ".report",
			Lifecycle:     ir.DocsLifecycleActive,
			Visibility:    ir.DocsVisibilityPublic,
			MappingStatus: ir.DocsMappingStatusMapped,
		},
		MCP: &ir.OperationMCP{
			Handle:     "moderation_report_" + codegen.ToSnakeCase(td.Name),
			Additive:   true,
			Invocation: ir.MCPInvocation{Key: policy.Key, Value: policy.Default},
		},
		Origin:              ir.OriginModeration,
		ModerationOperation: &marker,
	}
	if callers := ir.EffectiveServiceCallers(set, op); callers != nil && callers.Mode == ir.ServiceCallersRequire {
		op.MCP = &ir.OperationMCP{Hidden: true, HiddenReason: "Only calling services admitted by @requireService may call this route (D37)."}
	}
	return op
}

func (b *builder) queueOp(set *ir.OperationSet, marker ir.ModerationOperation, policy registry.ToolInvocationPolicy) *ir.FieldDef {
	marker.Operation = ir.ModerationOpQueue
	itemRef := b.queueItem()
	itemRef.IsArray = true
	desc := "Lists open moderation reports grouped by target (target_type, target_id), newest first, including reporter IDs and target author restriction history. Strictly requires moderatorPermission."
	op := &ir.FieldDef{
		Name:        ir.ModerationOpQueue,
		Comment:     desc,
		Required:    true,
		HTTPMethod:  "GET",
		RestPath:    ir.ModerationQueuePath,
		Auth:        true,
		Permissions: []string{marker.ModeratorPermission},
		Arguments: []*ir.ArgumentDef{
			{
				Name:    TargetTypeQueryParam,
				Comment: "Optional table type name filter (for example Post).",
				TypeRef: ir.TypeRef{Name: "string"},
				IsQuery: true,
			},
		},
		Page:    &ir.OperationPage{DefaultLimit: ir.ModerationDefaultLimit, MaxLimit: ir.ModerationMaxLimit},
		TypeRef: itemRef,
		Docs: &ir.OperationDocs{
			Title:         "Moderation queue",
			Description:   desc,
			Capability:    "moderation.queue.list",
			Lifecycle:     ir.DocsLifecycleActive,
			Visibility:    ir.DocsVisibilityPublic,
			MappingStatus: ir.DocsMappingStatusMapped,
			ReplayMode:    ir.DocsReplayModeReadOnly,
		},
		MCP: &ir.OperationMCP{
			Handle:     "moderation_queue",
			Invocation: ir.MCPInvocation{Key: policy.Key, Value: policy.Default},
		},
		Origin:              ir.OriginModeration,
		ModerationOperation: &marker,
	}
	if callers := ir.EffectiveServiceCallers(set, op); callers != nil && callers.Mode == ir.ServiceCallersRequire {
		op.MCP = &ir.OperationMCP{Hidden: true, HiddenReason: "Only calling services admitted by @requireService may call this route (D37)."}
	}
	return op
}

func (b *builder) actOp(_ *ir.OperationSet, marker ir.ModerationOperation) *ir.FieldDef {
	marker.Operation = ir.ModerationOpAct
	inputRef := b.actInput()
	resultRef := b.actResult()
	desc := "Applies an atomic moderation decision (dismiss, remove, timeout, ban, or escalate), records an immutable audit decision, enforces peer/owner guardrails, and dispatches best-effort closed-loop notices after commit."
	return &ir.FieldDef{
		Name:        ir.ModerationOpAct,
		Comment:     desc,
		Required:    true,
		HTTPMethod:  "POST",
		RestPath:    ir.ModerationActPath,
		Auth:        true,
		Permissions: []string{marker.ModeratorPermission},
		Arguments: []*ir.ArgumentDef{
			{
				Name:     InputArgument,
				Comment:  "The target, action, report IDs, optional durationSeconds, sanitizedReason, and optional internalNote.",
				TypeRef:  inputRef,
				Required: true,
			},
		},
		TypeRef: resultRef,
		Docs: &ir.OperationDocs{
			Title:         "Act on moderation report",
			Description:   desc,
			Capability:    "moderation.act",
			Lifecycle:     ir.DocsLifecycleActive,
			Visibility:    ir.DocsVisibilityPublic,
			MappingStatus: ir.DocsMappingStatusMapped,
		},
		MCP: &ir.OperationMCP{
			Hidden:       true,
			HiddenReason: ActionHiddenMCPReason,
		},
		Origin:              ir.OriginModeration,
		ModerationOperation: &marker,
	}
}

func (b *builder) reasonEnum(table string, reasons []string) ir.TypeRef {
	name := table + "ModerationReason"
	vals := make([]ir.EnumValueDef, 0, len(reasons))
	for _, r := range reasons {
		vals = append(vals, ir.EnumValueDef{Name: codegen.ToPascalCase(r), SerializedAs: r})
	}
	return b.addEnum(&ir.EnumDef{Name: name, Comment: fmt.Sprintf("Allowed abuse-report reasons for %s.", table), Values: vals})
}

func (b *builder) reportStatusEnum() ir.TypeRef {
	return b.addEnum(&ir.EnumDef{
		Name:    ReportStatusEnum,
		Comment: "Lifecycle status of a moderation report.",
		Values: []ir.EnumValueDef{
			{Name: "Open", SerializedAs: "open"},
			{Name: "Resolved", SerializedAs: "resolved"},
			{Name: "Dismissed", SerializedAs: "dismissed"},
			{Name: "Escalated", SerializedAs: "escalated"},
		},
	})
}

func (b *builder) actionEnum() ir.TypeRef {
	vals := make([]ir.EnumValueDef, 0, len(ir.ModerationActions))
	for _, a := range ir.ModerationActions {
		vals = append(vals, ir.EnumValueDef{Name: codegen.ToPascalCase(a), SerializedAs: a})
	}
	return b.addEnum(&ir.EnumDef{
		Name:    ActionEnum,
		Comment: "Atomic moderation action applied to a reported target.",
		Values:  vals,
	})
}

func (b *builder) reportInput(table string, reasonEnum ir.TypeRef) ir.TypeRef {
	name := table + ReportInputType
	return b.addType(&ir.TypeDef{
		Name:    name,
		Role:    ir.RoleAPIInput,
		Comment: fmt.Sprintf("Input for filing a private abuse report on %s.", table),
		Fields: []*ir.FieldDef{
			{Name: "reason", Comment: "The abuse reason.", TypeRef: reasonEnum, Required: true},
			{Name: "note", Comment: "Optional private context visible only to moderators.", TypeRef: ir.TypeRef{Name: "string"}, Required: false},
		},
	})
}

func (b *builder) reportResult() ir.TypeRef {
	b.useScalar(uuidScalar)
	statusEnum := b.reportStatusEnum()
	return b.addType(&ir.TypeDef{
		Name:    ReportResultType,
		Role:    ir.RoleEmbeddedStruct,
		Comment: "Receipt returned to the reporter without exposing other reports.",
		Fields: []*ir.FieldDef{
			{Name: "reportId", Comment: "Identifier of the recorded report.", TypeRef: ir.TypeRef{Name: uuidScalar}, Required: true},
			{Name: "status", Comment: "Initial status of the report (open).", TypeRef: statusEnum, Required: true},
		},
	})
}

func (b *builder) queueReport() ir.TypeRef {
	b.useScalar(uuidScalar)
	b.useScalar(dateTimeScalar)
	return b.addType(&ir.TypeDef{
		Name:    QueueReportType,
		Role:    ir.RoleEmbeddedStruct,
		Comment: "One open report inside a grouped moderation queue item.",
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: uuidScalar}, Required: true},
			{Name: "reporterId", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "reason", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "note", TypeRef: ir.TypeRef{Name: "string"}, Required: false},
			{Name: "createdAt", TypeRef: ir.TypeRef{Name: dateTimeScalar}, Required: true},
		},
	})
}

func (b *builder) authorHistory() ir.TypeRef {
	b.useScalar(int64Scalar)
	b.useScalar(dateTimeScalar)
	return b.addType(&ir.TypeDef{
		Name:    AuthorHistoryType,
		Role:    ir.RoleEmbeddedStruct,
		Comment: "Summary of prior and active restrictions on the target author.",
		Fields: []*ir.FieldDef{
			{Name: "priorRestrictionsCount", TypeRef: ir.TypeRef{Name: int64Scalar}, Required: true},
			{Name: "activeRestrictionKind", TypeRef: ir.TypeRef{Name: "string"}, Required: false},
			{Name: "activeRestrictionExpiresAt", TypeRef: ir.TypeRef{Name: dateTimeScalar}, Required: false},
		},
	})
}

func (b *builder) queueItem() ir.TypeRef {
	b.useScalar(int64Scalar)
	b.useScalar(dateTimeScalar)
	reportRef := b.queueReport()
	reportRef.IsArray = true
	historyRef := b.authorHistory()
	return b.addType(&ir.TypeDef{
		Name:    QueueItemType,
		Role:    ir.RoleEmbeddedStruct,
		Comment: "Open moderation reports grouped by target (target_type, target_id), newest first.",
		Fields: []*ir.FieldDef{
			{Name: "targetType", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "targetId", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "targetAuthorId", TypeRef: ir.TypeRef{Name: "string"}, Required: false},
			{Name: "reportCount", TypeRef: ir.TypeRef{Name: int64Scalar}, Required: true},
			{Name: "latestReportedAt", TypeRef: ir.TypeRef{Name: dateTimeScalar}, Required: true},
			{Name: "reasons", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true},
			{Name: "reports", TypeRef: reportRef, Required: true},
			{Name: "authorHistory", TypeRef: historyRef, Required: true},
		},
	})
}

func (b *builder) actInput() ir.TypeRef {
	b.useScalar(uuidScalar)
	b.useScalar(int64Scalar)
	actionRef := b.actionEnum()
	return b.addType(&ir.TypeDef{
		Name:    ActInputType,
		Role:    ir.RoleAPIInput,
		Comment: "Atomic moderation action payload.",
		Fields: []*ir.FieldDef{
			{Name: "targetType", Comment: "Type name of the target table (for example Post).", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "targetId", Comment: "Key of the target row, in wire form.", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "reportIds", Comment: "Optional specific open report IDs to resolve; defaults to all open reports on the target.", TypeRef: ir.TypeRef{Name: uuidScalar, IsArray: true}, Required: false},
			{Name: "action", Comment: "dismiss, remove, timeout, ban, or escalate.", TypeRef: actionRef, Required: true},
			{Name: "durationSeconds", Comment: "Required when action is timeout: positive number of seconds.", TypeRef: ir.TypeRef{Name: int64Scalar}, Required: false},
			{Name: "sanitizedReason", Comment: "User-safe reason shown on tombstones or restriction notices.", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "internalNote", Comment: "Optional private moderator note stored only in audit/restrictions/escalations.", TypeRef: ir.TypeRef{Name: "string"}, Required: false},
		},
	})
}

func (b *builder) actResult() ir.TypeRef {
	b.useScalar(uuidScalar)
	b.useScalar(dateTimeScalar)
	actionRef := b.actionEnum()
	return b.addType(&ir.TypeDef{
		Name:    ActResultType,
		Role:    ir.RoleEmbeddedStruct,
		Comment: "Outcome of an atomic moderation action.",
		Fields: []*ir.FieldDef{
			{Name: "decisionId", TypeRef: ir.TypeRef{Name: uuidScalar}, Required: true},
			{Name: "action", TypeRef: actionRef, Required: true},
			{Name: "targetType", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "targetId", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "resolvedReportIds", TypeRef: ir.TypeRef{Name: uuidScalar, IsArray: true}, Required: true},
			{Name: "restrictionId", TypeRef: ir.TypeRef{Name: uuidScalar}, Required: false},
			{Name: "expiresAt", TypeRef: ir.TypeRef{Name: dateTimeScalar}, Required: false},
			{Name: "escalationId", TypeRef: ir.TypeRef{Name: uuidScalar}, Required: false},
		},
	})
}
