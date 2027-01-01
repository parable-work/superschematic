package registry

import (
	"fmt"
	"maps"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// tenancyDecorators returns the row-level multi-tenancy decorators of
// @superschematic/db (#923), each valid in DB schemas only: @tenant on the
// table of tenants, @tenantMembers on their membership table, @tenantScoped
// on a tenant-scoped table, and @tenantGlobal on an explicitly global table.
func tenancyDecorators() []DecoratorSpec {
	return []DecoratorSpec{
		{
			Name: "tenant", Packages: []string{pkgDB}, Target: TargetType, externalSource: true,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if n.Type.Tenant != nil {
					return fmt.Errorf("a class takes one @tenant")
				}
				def, err := tenantOf(n.Type.Name, args)
				if err != nil {
					return err
				}
				n.Type.Tenant = def
				return nil
			},
		},
		{
			Name: "tenantMembers", Packages: []string{pkgDB}, Target: TargetType, externalSource: true,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				def, err := tenantMembersOf(n.Type.Name, args)
				if err != nil {
					return err
				}
				n.Type.TenantMembers = def
				return nil
			},
		},
		{
			Name: "tenantScoped", Packages: []string{pkgDB}, Target: TargetType,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if len(args) != 0 {
					return fmt.Errorf("@tenantScoped on %s takes no arguments", n.Type.Name)
				}
				n.Type.TenantScoped = true
				return nil
			},
		},
		{
			Name: "tenantGlobal", Packages: []string{pkgDB}, Target: TargetType,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if len(args) != 0 {
					return fmt.Errorf("@tenantGlobal on %s takes no arguments", n.Type.Name)
				}
				n.Type.TenantGlobal = true
				return nil
			},
		},
	}
}

// tenantMembersOf reads @tenantMembers({ guests? }) on the class named
// typeName. The loader fills the class's fields.
func tenantMembersOf(typeName string, args []any) (*ir.TenantMembersDef, error) {
	const shape = "@tenantMembers({ guests? })"
	def := &ir.TenantMembersDef{}
	if len(args) == 0 {
		return def, nil
	}
	if len(args) != 1 {
		return nil, fmt.Errorf("@tenantMembers on %s takes at most one options object: %s", typeName, shape)
	}
	obj, ok := args[0].(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@tenantMembers on %s takes an options object: %s", typeName, shape)
	}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		if key != "guests" {
			return nil, ArgErrorf(0, "@tenantMembers on %s has no option %q; it takes guests", typeName, key)
		}
		if def.Guests, ok = obj[key].(bool); !ok {
			return nil, ArgErrorf(0, "@tenantMembers on %s: guests is true for memberships that may mark a guest; got %v", typeName, obj[key])
		}
	}
	return def, nil
}

// tenantOf reads @tenant({ hostField? }) on the class named typeName.
// Zero arguments selects defaults (no hostField).
func tenantOf(typeName string, args []any) (*ir.TenantDef, error) {
	const shape = "@tenant({ hostField? })"
	def := &ir.TenantDef{}
	if len(args) == 0 {
		return def, nil
	}
	if len(args) != 1 {
		return nil, fmt.Errorf("@tenant on %s takes at most one options object: %s", typeName, shape)
	}
	obj, ok := args[0].(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@tenant on %s takes an options object: %s", typeName, shape)
	}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		switch key {
		case "hostField":
			value, ok := obj[key].(string)
			if !ok || value == "" {
				return nil, ArgErrorf(0, "@tenant on %s: hostField must be a non-empty string; got %v", typeName, obj[key])
			}
			def.HostField = value
		default:
			return nil, ArgErrorf(0, "@tenant on %s has no option %q; it takes hostField", typeName, key)
		}
	}
	return def, nil
}
