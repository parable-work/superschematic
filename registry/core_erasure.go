package registry

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// erasureDecorators returns the decorators of cross-store erasure (#926),
// each from @superschematic/db and only in DB schemas: @erasureRoot on a
// table whose rows an erasure request deletes with everything they reach,
// and @erasure("<part>") on each class that is one of the pipeline's
// tables. Apply reads each declaration's shape; ir.Schema.Validate checks
// what the declaration alone decides, and the loader's erasure pass checks
// it against the tables.
func erasureDecorators() []DecoratorSpec {
	return []DecoratorSpec{
		{
			Name: "erasureRoot", Packages: []string{pkgDB}, Target: TargetType,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if n.Type.ErasureRoot != nil {
					return fmt.Errorf("a class takes one @erasureRoot")
				}
				def, err := erasureRootOf(n.Type.Name, args)
				if err != nil {
					return err
				}
				n.Type.ErasureRoot = def
				return nil
			},
		},
		{
			Name: "erasure", Packages: []string{pkgDB}, Target: TargetType, externalSource: true,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if n.Type.Erasure != nil {
					return fmt.Errorf("a class takes one @erasure")
				}
				shape := fmt.Sprintf("@erasure(part), part one of %s", strings.Join(ir.ErasureParts, ", "))
				if len(args) != 1 {
					return fmt.Errorf("@erasure on %s takes one argument: %s", n.Type.Name, shape)
				}
				part, ok := args[0].(string)
				if !ok || !slices.Contains(ir.ErasureParts, part) {
					return ArgErrorf(0, "@erasure on %s: %v is no part of the erasure pipeline: %s", n.Type.Name, args[0], shape)
				}
				n.Type.Erasure = &ir.ErasureDef{Part: part}
				return nil
			},
		},
	}
}

// erasureRootOf reads @erasureRoot({ approval?, settleDelaySeconds?,
// retentionExempt? }) on the class named typeName. Zero arguments selects
// the defaults.
func erasureRootOf(typeName string, args []any) (*ir.ErasureRootDef, error) {
	const shape = "@erasureRoot({ approval?, settleDelaySeconds?, retentionExempt? })"
	def := &ir.ErasureRootDef{}
	if len(args) == 0 {
		return def, nil
	}
	if len(args) != 1 {
		return nil, fmt.Errorf("@erasureRoot on %s takes at most one options object: %s", typeName, shape)
	}
	obj, ok := args[0].(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@erasureRoot on %s takes an options object: %s", typeName, shape)
	}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		value := obj[key]
		switch key {
		case "approval":
			s, ok := value.(string)
			if !ok || !slices.Contains(ir.ErasureApprovals, s) {
				return nil, ArgErrorf(0, "@erasureRoot on %s: approval is one of %s; got %v", typeName, strings.Join(ir.ErasureApprovals, ", "), value)
			}
			def.Approval = s
		case "settleDelaySeconds":
			n, ok := wholeNumber(value)
			if !ok || n < 0 || n > ir.ErasureMaxSettleDelaySeconds {
				return nil, ArgErrorf(0, "@erasureRoot on %s: settleDelaySeconds is a whole number of seconds from 0 to %d; got %v", typeName, ir.ErasureMaxSettleDelaySeconds, value)
			}
			def.SettleDelaySeconds = &n
		case "retentionExempt":
			list, ok := value.([]any)
			if !ok {
				return nil, ArgErrorf(0, "@erasureRoot on %s: retentionExempt lists tables, each a class or { table, anonymize? }; got %v", typeName, value)
			}
			for i, item := range list {
				r, err := erasureRetentionOf(item)
				if err != nil {
					return nil, ArgErrorf(0, "@erasureRoot on %s: retentionExempt[%d]: %v", typeName, i, err)
				}
				def.RetentionExempt = append(def.RetentionExempt, r)
			}
			sort.SliceStable(def.RetentionExempt, func(i, j int) bool {
				return def.RetentionExempt[i].Table < def.RetentionExempt[j].Table
			})
		default:
			return nil, ArgErrorf(0, "@erasureRoot on %s has no option %q; it takes approval, settleDelaySeconds and retentionExempt", typeName, key)
		}
	}
	return def, nil
}

// erasureRetentionOf reads one entry of retentionExempt: a class, or
// { table: Class, anonymize?: ["field", ...] }.
func erasureRetentionOf(v any) (ir.ErasureRetention, error) {
	if name, err := DecodeClassRef(v); err == nil {
		return ir.ErasureRetention{Table: name}, nil
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return ir.ErasureRetention{}, fmt.Errorf("want a class or { table, anonymize? }, got %v", v)
	}
	var r ir.ErasureRetention
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		switch key {
		case "table":
			name, err := DecodeClassRef(obj[key])
			if err != nil {
				return ir.ErasureRetention{}, fmt.Errorf("table names the retained table as a class: %w", err)
			}
			r.Table = name
		case "anonymize":
			list, ok := obj[key].([]any)
			if !ok {
				return ir.ErasureRetention{}, fmt.Errorf("anonymize lists field names; got %v", obj[key])
			}
			for _, item := range list {
				s, ok := item.(string)
				if !ok || s == "" {
					return ir.ErasureRetention{}, fmt.Errorf("anonymize lists field names; got %v", item)
				}
				r.Anonymize = append(r.Anonymize, s)
			}
		default:
			return ir.ErasureRetention{}, fmt.Errorf("has no option %q; it takes table and anonymize", key)
		}
	}
	if r.Table == "" {
		return ir.ErasureRetention{}, fmt.Errorf("names no table: { table: AuditEntry, anonymize?: [...] }")
	}
	return r, nil
}

// erasureOperationsDecorator registers @erasureOperations(Root) from
// @superschematic/api (#926): on a class with no members, which the walker
// reads as an operation set, the operator routes of the erasures of Root,
// an @erasureRoot table of the API's database. A class takes it once, and
// not beside another set the loader fills.
func erasureOperationsDecorator() DecoratorSpec {
	return DecoratorSpec{
		Name: "erasureOperations", Packages: []string{pkgAPI}, Target: TargetOperationSet,
		Apply: func(n Node, args []any, _ Site) error { return applyErasureOperations(args, n.OperationSet) },
	}
}

// applyErasureOperations reads @erasureOperations(Root): the root table as
// a class reference.
func applyErasureOperations(args []any, set *ir.OperationSet) error {
	switch {
	case set.ErasureOperations != nil:
		return fmt.Errorf("@erasureOperations appears twice on the class: an API serves one root's erasures from one set")
	case set.BehaviorOperations != nil:
		return fmt.Errorf("@erasureOperations contradicts @behaviorOperations on the same class: a class takes one of them")
	case set.GraphOperations != nil:
		return fmt.Errorf("@erasureOperations contradicts @graphOperations on the same class: a class takes one of them")
	case set.RowFeatureOperations != nil:
		return fmt.Errorf("@erasureOperations contradicts @rowFeatureOperations on the same class: a class takes one of them")
	case set.TriageOperations != nil:
		return fmt.Errorf("@erasureOperations contradicts @triageOperations on the same class: a class takes one of them")
	case set.AccessGrantsOperations != nil:
		return fmt.Errorf("@erasureOperations contradicts @accessGrantsOperations on the same class: a class takes one of them")
	case set.ShareLinkOperations != nil:
		return fmt.Errorf("@erasureOperations contradicts @shareLinkOperations on the same class: a class takes one of them")
	case set.InvitationOperations != nil:
		return fmt.Errorf("@erasureOperations contradicts @invitationOperations on the same class: a class takes one of them")
	case set.UserSessions != nil:
		return fmt.Errorf("@erasureOperations contradicts @userSessions on the same class: a class takes one of them")
	case set.UserAdministration != nil:
		return fmt.Errorf("@erasureOperations contradicts @userAdministration on the same class: a class takes one of them")
	case set.ModerationOperations != nil:
		return fmt.Errorf("@erasureOperations contradicts @moderationOperations on the same class: a class takes one of them")
	case set.WebhookEndpointOperations != nil:
		return fmt.Errorf("@erasureOperations contradicts @webhookEndpointOperations on the same class: a class takes one of them")
	case set.Importer != nil:
		return fmt.Errorf("@erasureOperations contradicts @importer on the same class: a class takes one of them")
	}
	if len(args) != 1 {
		return fmt.Errorf("@erasureOperations takes the @erasureRoot table, imported from the API's database: @erasureOperations(Workspace)")
	}
	root, err := DecodeClassRef(args[0])
	if err != nil {
		return ArgErrorf(0, "@erasureOperations takes the @erasureRoot table as a class, imported from the API's database: %v", err)
	}
	set.ErasureOperations = &ir.ErasureOperationsConfig{Root: root}
	return nil
}
