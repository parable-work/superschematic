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
			Name: "tenant", Packages: []string{pkgDB}, Target: TargetType,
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
			Name: "tenantMembers", Packages: []string{pkgDB}, Target: TargetType,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if len(args) != 0 {
					return fmt.Errorf("@tenantMembers on %s takes no arguments: the loader fills the class's fields", n.Type.Name)
				}
				n.Type.TenantMembers = &ir.TenantMembersDef{}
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
