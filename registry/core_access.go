package registry

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// accessDecorators returns the per-record access decorators of
// @superschematic/db (D156), each only in DB schemas: @audience on a table,
// @accessGrants on the class that is the table of grants, and @accessLog on
// the class that is the access log; @team on the table whose rows are
// teams an audience may name, and @teamMembers on their membership (#735).
// Apply reads each declaration's shape;
// ir.Schema.Validate checks what the declaration alone decides, and the
// loader's verification pass checks it against the fields and the tables.
func accessDecorators() []DecoratorSpec {
	return []DecoratorSpec{
		{
			Name: "audience", Packages: []string{pkgDB}, Target: TargetType, externalSource: true,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if n.Type.Audience != nil {
					return fmt.Errorf("a class takes one @audience")
				}
				audience, err := audienceOf(n.Type.Name, args)
				if err != nil {
					return err
				}
				n.Type.Audience = audience
				return nil
			},
		},
		{
			Name: "accessGrants", Packages: []string{pkgDB}, Target: TargetType, externalSource: true,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if len(args) != 0 {
					return fmt.Errorf("@accessGrants on %s takes no arguments: the loader fills the class's fields", n.Type.Name)
				}
				n.Type.AccessGrants = &ir.AccessGrantsDef{}
				return nil
			},
		},
		{
			Name: "accessLog", Packages: []string{pkgDB}, Target: TargetType, externalSource: true,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if n.Type.AccessLog != nil {
					return fmt.Errorf("a class takes one @accessLog")
				}
				def, err := accessLogOf(n.Type.Name, args)
				if err != nil {
					return err
				}
				n.Type.AccessLog = def
				return nil
			},
		},
		{
			Name: "auditChain", Packages: []string{pkgDB}, Target: TargetType, externalSource: true,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if n.Type.AuditChain != nil {
					return fmt.Errorf("a class takes one @auditChain")
				}
				def, err := auditChainOf(n.Type.Name, args)
				if err != nil {
					return err
				}
				n.Type.AuditChain = def
				return nil
			},
		},
		{
			Name: "team", Packages: []string{pkgDB}, Target: TargetType, externalSource: true,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if len(args) != 0 {
					return fmt.Errorf("@team on %s takes no arguments: its rows are teams, whose members the @teamMembers class holds", n.Type.Name)
				}
				n.Type.Team = &ir.TeamDef{}
				return nil
			},
		},
		{
			Name: "teamMembers", Packages: []string{pkgDB}, Target: TargetType, externalSource: true,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if len(args) != 0 {
					return fmt.Errorf("@teamMembers on %s takes no arguments: the loader fills the class's fields", n.Type.Name)
				}
				n.Type.TeamMembers = &ir.TeamMembersDef{}
				return nil
			},
		},
	}
}

// audienceOf reads @audience<T>({ owner, inheritFrom, default, agents,
// queue, levels, sharePermission, operationLevels, public, links }) on the class named
// typeName. No argument is every option's
// default.
func audienceOf(typeName string, args []any) (*ir.AudienceDef, error) {
	const shape = "@audience<T>({ owner?, inheritFrom?, default?, agents?, queue?, levels?, sharePermission?, operationLevels?, public?, links? })"
	audience := &ir.AudienceDef{}
	if len(args) == 0 {
		return audience, nil
	}
	if len(args) != 1 {
		return nil, fmt.Errorf("@audience on %s takes at most one options object: %s", typeName, shape)
	}
	obj, ok := args[0].(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@audience on %s takes an options object: %s", typeName, shape)
	}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		if key == "queue" {
			queue, err := classOrName(obj[key])
			if err != nil {
				return nil, ArgErrorf(0, "@audience on %s: queue is the @queue class a parent's change of audience enqueues its children's resolving on: %v", typeName, err)
			}
			audience.Queue = queue
			continue
		}
		if key == "public" {
			public, ok := obj[key].(bool)
			if !ok {
				return nil, ArgErrorf(0, "@audience on %s: public is true for a table whose rows may be public; got %v", typeName, obj[key])
			}
			audience.Public = public
			continue
		}
		if key == "links" {
			links, err := classOrName(obj[key])
			if err != nil {
				return nil, ArgErrorf(0, "@audience on %s: links is the @shareLinks class whose links open the table's rows: %v", typeName, err)
			}
			audience.Links = links
			continue
		}
		if key == "levels" {
			levels, ok := obj[key].([]any)
			if !ok || len(levels) == 0 {
				return nil, ArgErrorf(0, "@audience on %s: levels is a list of %s, from the least; got %v", typeName, strings.Join(ir.AudienceLevels, ", "), obj[key])
			}
			for _, each := range levels {
				level, ok := each.(string)
				if !ok {
					return nil, ArgErrorf(0, "@audience on %s: levels is a list of %s, from the least; got %v", typeName, strings.Join(ir.AudienceLevels, ", "), each)
				}
				audience.Levels = append(audience.Levels, level)
			}
			continue
		}
		if key == "operationLevels" {
			levels, ok := obj[key].(map[string]any)
			if !ok {
				return nil, ArgErrorf(0, "@audience on %s: operationLevels maps a behavior's operation to a level ({ \"Comments.pin\": \"edit\" }); got %v", typeName, obj[key])
			}
			for _, operation := range slices.Sorted(maps.Keys(levels)) {
				level, ok := levels[operation].(string)
				if !ok || level == "" {
					return nil, ArgErrorf(0, "@audience on %s: operationLevels[%q] is a level; got %v", typeName, operation, levels[operation])
				}
				if audience.OperationLevels == nil {
					audience.OperationLevels = map[string]string{}
				}
				audience.OperationLevels[operation] = level
			}
			continue
		}
		value, ok := obj[key].(string)
		if !ok || value == "" {
			return nil, ArgErrorf(0, "@audience on %s: %s is a non-empty string; got %v", typeName, key, obj[key])
		}
		switch key {
		case "owner":
			audience.Owner = value
		case "inheritFrom":
			audience.InheritFrom = value
		case "default":
			audience.Default = value
		case "agents":
			audience.Agents = value
		case "sharePermission":
			audience.SharePermission = value
		default:
			return nil, ArgErrorf(0, "@audience on %s has no option %q; it takes owner, inheritFrom, default, agents, queue, levels, sharePermission, operationLevels, public and links", typeName, key)
		}
	}
	return audience, nil
}

// accessLogOf reads @accessLog({ chained?, scopeField?, signingKeyEnv?,
// retentionDays? }?) on the class named typeName (D156, #925).
func accessLogOf(typeName string, args []any) (*ir.AccessLogDef, error) {
	const shape = "@accessLog({ chained?, scopeField?, signingKeyEnv?, retentionDays? }?)"
	def := &ir.AccessLogDef{}
	if len(args) == 0 {
		return def, nil
	}
	if len(args) != 1 {
		return nil, fmt.Errorf("@accessLog on %s takes at most one options object: %s", typeName, shape)
	}
	obj, ok := args[0].(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@accessLog on %s takes an options object: %s", typeName, shape)
	}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		switch key {
		case "chained":
			b, ok := obj[key].(bool)
			if !ok {
				return nil, ArgErrorf(0, "@accessLog on %s: chained must be a boolean; got %v", typeName, obj[key])
			}
			def.Chained = b
		case "scopeField":
			s, ok := obj[key].(string)
			if !ok || s == "" {
				return nil, ArgErrorf(0, "@accessLog on %s: scopeField must be a non-empty string; got %v", typeName, obj[key])
			}
			def.ScopeField = s
		case "signingKeyEnv":
			s, ok := obj[key].(string)
			if !ok || s == "" {
				return nil, ArgErrorf(0, "@accessLog on %s: signingKeyEnv must be a non-empty string; got %v", typeName, obj[key])
			}
			def.SigningKeyEnv = s
		case "retentionDays":
			n, ok := wholeInt(obj[key])
			if !ok || n < 1 {
				return nil, ArgErrorf(0, "@accessLog on %s: retentionDays must be a positive integer; got %v", typeName, obj[key])
			}
			def.RetentionDays = n
		default:
			return nil, ArgErrorf(0, "@accessLog on %s has no option %q; it takes chained, scopeField, signingKeyEnv and retentionDays", typeName, key)
		}
	}
	return def, nil
}

// auditChainOf reads @auditChain({ scopeField?, signingKeyEnv?,
// retentionDays? }?) on the class named typeName (#925).
func auditChainOf(typeName string, args []any) (*ir.AuditChainDef, error) {
	const shape = "@auditChain({ scopeField?, signingKeyEnv?, retentionDays? }?)"
	def := &ir.AuditChainDef{}
	if len(args) == 0 {
		return def, nil
	}
	if len(args) != 1 {
		return nil, fmt.Errorf("@auditChain on %s takes at most one options object: %s", typeName, shape)
	}
	obj, ok := args[0].(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@auditChain on %s takes an options object: %s", typeName, shape)
	}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		switch key {
		case "scopeField":
			s, ok := obj[key].(string)
			if !ok || s == "" {
				return nil, ArgErrorf(0, "@auditChain on %s: scopeField must be a non-empty string; got %v", typeName, obj[key])
			}
			def.ScopeField = s
		case "signingKeyEnv":
			s, ok := obj[key].(string)
			if !ok || s == "" {
				return nil, ArgErrorf(0, "@auditChain on %s: signingKeyEnv must be a non-empty string; got %v", typeName, obj[key])
			}
			def.SigningKeyEnv = s
		case "retentionDays":
			n, ok := wholeInt(obj[key])
			if !ok || n < 1 {
				return nil, ArgErrorf(0, "@auditChain on %s: retentionDays must be a positive integer; got %v", typeName, obj[key])
			}
			def.RetentionDays = n
		default:
			return nil, ArgErrorf(0, "@auditChain on %s has no option %q; it takes scopeField, signingKeyEnv and retentionDays", typeName, key)
		}
	}
	return def, nil
}

func wholeInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if float64(int(n)) == n {
			return int(n), true
		}
		return 0, false
	default:
		return 0, false
	}
}
