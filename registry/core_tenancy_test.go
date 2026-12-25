package registry

import (
	"errors"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

func TestTenancyDecorators(t *testing.T) {
	reg := New(naming.Naming{})

	apply := func(name string, target DecoratorTarget, node Node, args ...any) error {
		spec, ok := reg.Decorator(name, target)
		if !ok {
			t.Fatalf("missing decorator @%s on %v", name, target)
		}
		return spec.Apply(node, args, Site{})
	}

	// Kind restriction: DB only.
	for _, name := range []string{"tenant", "tenantMembers", "tenantScoped", "tenantGlobal"} {
		spec, ok := reg.Decorator(name, TargetType)
		if !ok {
			t.Fatalf("missing @%s", name)
		}
		if !spec.AllowsKind(string(ir.SchemaKindDB)) || spec.AllowsKind(string(ir.SchemaKindAPI)) || spec.AllowsKind(string(ir.SchemaKindGeneral)) {
			t.Errorf("@%s kinds = %v, want DB only", name, spec.Kinds)
		}
		if !spec.DeclaredIn(pkgDB) {
			t.Errorf("@%s not declared in %s", name, pkgDB)
		}
	}

	// @tenant() without options.
	td := &ir.TypeDef{Name: "Workspace"}
	if err := apply("tenant", TargetType, Node{Type: td}); err != nil {
		t.Fatalf("@tenant(): %v", err)
	}
	if td.Tenant == nil || td.Tenant.HostField != "" {
		t.Fatalf("td.Tenant = %+v, want empty TenantDef", td.Tenant)
	}
	// Duplicate @tenant refused.
	if err := apply("tenant", TargetType, Node{Type: td}); err == nil || !strings.Contains(err.Error(), "one @tenant") {
		t.Fatalf("duplicate @tenant err = %v", err)
	}

	// @tenant({ hostField: "host" }).
	tdHost := &ir.TypeDef{Name: "Workspace"}
	if err := apply("tenant", TargetType, Node{Type: tdHost}, map[string]any{"hostField": "host"}); err != nil {
		t.Fatalf("@tenant({ hostField }): %v", err)
	}
	if tdHost.Tenant == nil || tdHost.Tenant.HostField != "host" {
		t.Fatalf("tdHost.Tenant = %+v", tdHost.Tenant)
	}

	// @tenant({}) empty options object.
	tdEmpty := &ir.TypeDef{Name: "Workspace"}
	if err := apply("tenant", TargetType, Node{Type: tdEmpty}, map[string]any{}); err != nil {
		t.Fatalf("@tenant({}): %v", err)
	}
	if tdEmpty.Tenant == nil || tdEmpty.Tenant.HostField != "" {
		t.Fatalf("tdEmpty.Tenant = %+v", tdEmpty.Tenant)
	}

	// Invalid @tenant args.
	for _, tc := range []struct {
		name    string
		args    []any
		wantSub string
		isArg   bool
	}{
		{"too many args", []any{map[string]any{}, map[string]any{}}, "at most one options object", false},
		{"non-object arg", []any{"host"}, "takes an options object", true},
		{"non-string hostField", []any{map[string]any{"hostField": 42}}, "hostField must be a non-empty string", true},
		{"empty hostField", []any{map[string]any{"hostField": ""}}, "hostField must be a non-empty string", true},
		{"unknown key", []any{map[string]any{"slugField": "slug"}}, `no option "slugField"`, true},
	} {
		t.Run("tenant/"+tc.name, func(t *testing.T) {
			err := apply("tenant", TargetType, Node{Type: &ir.TypeDef{Name: "Workspace"}}, tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantSub)
			}
			var argErr *ArgError
			if tc.isArg && !errors.As(err, &argErr) {
				t.Errorf("expected ArgError, got %T: %v", err, err)
			}
		})
	}

	// @tenantMembers(), @tenantScoped(), @tenantGlobal().
	m := &ir.TypeDef{Name: "WorkspaceMember"}
	if err := apply("tenantMembers", TargetType, Node{Type: m}); err != nil || m.TenantMembers == nil {
		t.Fatalf("@tenantMembers() = %v, def = %+v", err, m.TenantMembers)
	}
	guests := &ir.TypeDef{Name: "WorkspaceMember"}
	if err := apply("tenantMembers", TargetType, Node{Type: guests}, map[string]any{"guests": true}); err != nil || !guests.TenantMembers.Guests {
		t.Errorf("@tenantMembers({ guests: true }) = %v, def = %+v", err, guests.TenantMembers)
	}
	for _, arg := range []any{"guests", map[string]any{"guests": "yes"}, map[string]any{"guest": true}} {
		if err := apply("tenantMembers", TargetType, Node{Type: &ir.TypeDef{Name: "M"}}, arg); err == nil {
			t.Errorf("@tenantMembers accepted %v", arg)
		}
	}

	sc := &ir.TypeDef{Name: "Project"}
	if err := apply("tenantScoped", TargetType, Node{Type: sc}); err != nil || !sc.TenantScoped {
		t.Fatalf("@tenantScoped() = %v, flag = %v", err, sc.TenantScoped)
	}
	if err := apply("tenantScoped", TargetType, Node{Type: &ir.TypeDef{Name: "P"}}, true); err == nil {
		t.Error("@tenantScoped accepted argument")
	}

	gl := &ir.TypeDef{Name: "Country"}
	if err := apply("tenantGlobal", TargetType, Node{Type: gl}); err != nil || !gl.TenantGlobal {
		t.Fatalf("@tenantGlobal() = %v, flag = %v", err, gl.TenantGlobal)
	}
	if err := apply("tenantGlobal", TargetType, Node{Type: &ir.TypeDef{Name: "C"}}, true); err == nil {
		t.Error("@tenantGlobal accepted argument")
	}
}

func TestPublicRouteOptions(t *testing.T) {
	reg := New(naming.Naming{})

	apply := func(target DecoratorTarget, node Node, args ...any) error {
		spec, ok := reg.Decorator("publicRoute", target)
		if !ok {
			t.Fatalf("missing @publicRoute on %v", target)
		}
		return spec.Apply(node, args, Site{})
	}

	// Bare / 0-arg form on operation and operation set.
	op := &ir.FieldDef{Name: "health"}
	if err := apply(TargetOperation, Node{Field: op}); err != nil || !op.Public || op.PublicAllowTenantGlobalDB {
		t.Fatalf("bare op @publicRoute: err=%v public=%v global=%v", err, op.Public, op.PublicAllowTenantGlobalDB)
	}
	set := &ir.OperationSet{Name: "PublicSet"}
	if err := apply(TargetOperationSet, Node{OperationSet: set}); err != nil || !set.Public || set.PublicAllowTenantGlobalDB {
		t.Fatalf("bare set @publicRoute: err=%v public=%v global=%v", err, set.Public, set.PublicAllowTenantGlobalDB)
	}

	// Options form with allowTenantGlobalDb: true.
	opGlobal := &ir.FieldDef{Name: "signup"}
	if err := apply(TargetOperation, Node{Field: opGlobal}, map[string]any{"allowTenantGlobalDb": true}); err != nil || !opGlobal.Public || !opGlobal.PublicAllowTenantGlobalDB {
		t.Fatalf("op @publicRoute({ allowTenantGlobalDb: true }): err=%v public=%v global=%v", err, opGlobal.Public, opGlobal.PublicAllowTenantGlobalDB)
	}
	setGlobal := &ir.OperationSet{Name: "PublicGlobalSet"}
	if err := apply(TargetOperationSet, Node{OperationSet: setGlobal}, map[string]any{"allowTenantGlobalDb": true}); err != nil || !setGlobal.Public || !setGlobal.PublicAllowTenantGlobalDB {
		t.Fatalf("set @publicRoute({ allowTenantGlobalDb: true }): err=%v public=%v global=%v", err, setGlobal.Public, setGlobal.PublicAllowTenantGlobalDB)
	}

	// Options form with allowTenantGlobalDb: false and empty object.
	opFalse := &ir.FieldDef{Name: "status"}
	if err := apply(TargetOperation, Node{Field: opFalse}, map[string]any{"allowTenantGlobalDb": false}); err != nil || !opFalse.Public || opFalse.PublicAllowTenantGlobalDB {
		t.Fatalf("op @publicRoute({ allowTenantGlobalDb: false }): err=%v public=%v global=%v", err, opFalse.Public, opFalse.PublicAllowTenantGlobalDB)
	}
	opEmpty := &ir.FieldDef{Name: "ping"}
	if err := apply(TargetOperation, Node{Field: opEmpty}, map[string]any{}); err != nil || !opEmpty.Public || opEmpty.PublicAllowTenantGlobalDB {
		t.Fatalf("op @publicRoute({}): err=%v public=%v global=%v", err, opEmpty.Public, opEmpty.PublicAllowTenantGlobalDB)
	}

	// Invalid arguments on both targets.
	for _, target := range []DecoratorTarget{TargetOperation, TargetOperationSet} {
		mkNode := func() Node {
			if target == TargetOperation {
				return Node{Field: &ir.FieldDef{Name: "op"}}
			}
			return Node{OperationSet: &ir.OperationSet{Name: "Set"}}
		}
		for _, tc := range []struct {
			name    string
			args    []any
			wantSub string
		}{
			{"two args", []any{map[string]any{}, map[string]any{}}, "no arguments or one options object"},
			{"non-object", []any{true}, "no arguments or one options object"},
			{"non-bool allowTenantGlobalDb", []any{map[string]any{"allowTenantGlobalDb": "yes"}}, "allowTenantGlobalDb must be a boolean"},
			{"unknown key", []any{map[string]any{"bogus": true}}, `no option "bogus"`},
		} {
			t.Run(target.String()+"/"+tc.name, func(t *testing.T) {
				err := apply(target, mkNode(), tc.args...)
				if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantSub)
				}
			})
		}
	}
}
