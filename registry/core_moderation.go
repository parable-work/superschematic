package registry

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// moderationDecorators returns the @moderation("<part>") decorator from
// @superschematic/db for DB schemas (#931): marks an empty class as one of the
// moderation system's structural tables (reports, restrictions, audit,
// escalations).
func moderationDecorators() []DecoratorSpec {
	return []DecoratorSpec{
		{
			Name: "moderation", Packages: []string{pkgDB}, Target: TargetType, externalSource: true,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if n.Type.Moderation != nil {
					return fmt.Errorf("a class takes one @moderation")
				}
				shape := fmt.Sprintf("@moderation(part), part one of %s", strings.Join(ir.ModerationParts, ", "))
				if len(args) != 1 {
					return fmt.Errorf("@moderation on %s takes one argument: %s", n.Type.Name, shape)
				}
				part, ok := args[0].(string)
				if !ok || !slices.Contains(ir.ModerationParts, part) {
					return ArgErrorf(0, "@moderation on %s: %v is no part of moderation: %s", n.Type.Name, args[0], shape)
				}
				n.Type.Moderation = &ir.ModerationDef{Part: part}
				return nil
			},
		},
	}
}

// moderationOperationsDecorator registers @moderationOperations(Table, { ... })
// from @superschematic/api (#931): on a class with no members, which the walker
// reads as an operation set, naming a reportable table implementing Moderation.
func moderationOperationsDecorator() DecoratorSpec {
	return DecoratorSpec{
		Name: "moderationOperations", Packages: []string{pkgAPI}, Target: TargetOperationSet,
		Apply: func(n Node, args []any, _ Site) error { return applyModerationOperations(args, n.OperationSet) },
	}
}

func applyModerationOperations(args []any, set *ir.OperationSet) error {
	switch {
	case set.ModerationOperations != nil:
		return fmt.Errorf("@moderationOperations appears twice on the class")
	case set.BehaviorOperations != nil:
		return fmt.Errorf("@moderationOperations contradicts @behaviorOperations on the same class: a class takes one of them")
	case set.GraphOperations != nil:
		return fmt.Errorf("@moderationOperations contradicts @graphOperations on the same class: a class takes one of them")
	case set.RowFeatureOperations != nil:
		return fmt.Errorf("@moderationOperations contradicts @rowFeatureOperations on the same class: a class takes one of them")
	case set.TriageOperations != nil:
		return fmt.Errorf("@moderationOperations contradicts @triageOperations on the same class: a class takes one of them")
	case set.AccessGrantsOperations != nil:
		return fmt.Errorf("@moderationOperations contradicts @accessGrantsOperations on the same class: a class takes one of them")
	case set.ShareLinkOperations != nil:
		return fmt.Errorf("@moderationOperations contradicts @shareLinkOperations on the same class: a class takes one of them")
	case set.InvitationOperations != nil:
		return fmt.Errorf("@moderationOperations contradicts @invitationOperations on the same class: a class takes one of them")
	case set.UserSessions != nil:
		return fmt.Errorf("@moderationOperations contradicts @userSessions on the same class: a class takes one of them")
	case set.UserAdministration != nil:
		return fmt.Errorf("@moderationOperations contradicts @userAdministration on the same class: a class takes one of them")
	case set.ErasureOperations != nil:
		return fmt.Errorf("@moderationOperations contradicts @erasureOperations on the same class: a class takes one of them")
	case set.WebhookEndpointOperations != nil:
		return fmt.Errorf("@moderationOperations contradicts @webhookEndpointOperations on the same class: a class takes one of them")
	case set.Importer != nil:
		return fmt.Errorf("@moderationOperations contradicts @importer on the same class: a class takes one of them")
	}
	if len(args) != 1 && len(args) != 2 {
		return fmt.Errorf("@moderationOperations takes the reportable table implementing Moderation, imported from the API's database, and optional options: @moderationOperations(Post)")
	}
	table, err := DecodeClassRef(args[0])
	if err != nil {
		return ArgErrorf(0, "@moderationOperations takes a reportable table as a class, imported from the API's database: %v", err)
	}
	cfg := &ir.ModerationOperationsConfig{Table: table}
	if len(args) == 2 {
		options, ok := args[1].(map[string]any)
		if !ok {
			return ArgErrorf(1, "@moderationOperations takes its options as an object, { ownerPermission? }")
		}
		keys := slices.Sorted(maps.Keys(options))
		for _, key := range keys {
			switch key {
			case "ownerPermission":
				perm, ok := options[key].(string)
				if !ok || strings.TrimSpace(perm) == "" {
					return ArgErrorf(1, "@moderationOperations: ownerPermission must be a non-empty string")
				}
				cfg.OwnerPermission = perm
			default:
				return ArgErrorf(1, "@moderationOperations takes ownerPermission, not %s", key)
			}
		}
	}
	set.ModerationOperations = cfg
	return nil
}
