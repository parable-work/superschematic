package sqlmigrate

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	ir "github.com/parable-work/superschematic/ir"
)

func notifyMigrateSchema(notify *ir.NotifyChangesDef) *ir.Schema {
	s := ir.NewSchema("shop-db", ir.SchemaKindDB)
	s.Scalars["Identity.UUID"] = &ir.ScalarDef{
		Name:              "Identity.UUID",
		LanguagePrimitive: ir.LanguageString,
		TypeMappings:      map[string]string{"sql": "UUID"},
	}
	s.Types["Order"] = &ir.TypeDef{
		Name:          "Order",
		Role:          ir.RoleDBTable,
		NotifyChanges: notify,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
			{Name: "customerId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			{Name: "status", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	return s
}

func TestSubscriptionTriggerMigrations(t *testing.T) {
	opts := sqlgen.Options{SchemaName: "shop-db"}

	baseModel, err := BuildModel(notifyMigrateSchema(nil), opts, Postgres)
	if err != nil {
		t.Fatalf("base model: %v", err)
	}
	notifyModel, err := BuildModel(notifyMigrateSchema(&ir.NotifyChangesDef{}), opts, Postgres)
	if err != nil {
		t.Fatalf("notify model: %v", err)
	}
	byModel, err := BuildModel(notifyMigrateSchema(&ir.NotifyChangesDef{By: []string{"customerId"}}), opts, Postgres)
	if err != nil {
		t.Fatalf("by model: %v", err)
	}

	t.Run("add notify trigger", func(t *testing.T) {
		plan, err := Diff(baseModel, notifyModel, Options{})
		if err != nil {
			t.Fatalf("Diff add: %v", err)
		}
		sql := plan.SQL()
		if !strings.Contains(sql, "CREATE OR REPLACE FUNCTION order_notify()") ||
			!strings.Contains(sql, "CREATE TRIGGER trg_order_notify") {
			t.Fatalf("up SQL missing notify trigger creation:\n%s", sql)
		}
		downPlan, err := Diff(notifyModel, baseModel, Options{})
		if err != nil {
			t.Fatalf("Diff add reverse: %v", err)
		}
		down := downPlan.SQL()
		if !strings.Contains(down, `DROP TRIGGER trg_order_notify ON "order"`) ||
			!strings.Contains(down, "DROP FUNCTION order_notify()") {
			t.Fatalf("down SQL missing notify trigger drop:\n%s", down)
		}
	})

	t.Run("replace notify trigger when by columns change", func(t *testing.T) {
		plan, err := Diff(notifyModel, byModel, Options{})
		if err != nil {
			t.Fatalf("Diff replace: %v", err)
		}
		up := plan.SQL()
		if !strings.Contains(up, "CREATE OR REPLACE FUNCTION order_notify()") ||
			!strings.Contains(up, "'customer_id'") {
			t.Fatalf("up SQL missing updated notify function:\n%s", up)
		}
		downPlan, err := Diff(byModel, notifyModel, Options{})
		if err != nil {
			t.Fatalf("Diff replace reverse: %v", err)
		}
		down := downPlan.SQL()
		if !strings.Contains(down, "CREATE OR REPLACE FUNCTION order_notify()") ||
			strings.Contains(down, "'customer_id'") {
			t.Fatalf("down SQL should restore previous function without customer_id:\n%s", down)
		}
	})

	t.Run("drop notify trigger", func(t *testing.T) {
		plan, err := Diff(byModel, baseModel, Options{})
		if err != nil {
			t.Fatalf("Diff drop: %v", err)
		}
		up := plan.SQL()
		if !strings.Contains(up, `DROP TRIGGER trg_order_notify ON "order"`) ||
			!strings.Contains(up, "DROP FUNCTION order_notify()") {
			t.Fatalf("up SQL missing notify trigger drop:\n%s", up)
		}
		downPlan, err := Diff(baseModel, byModel, Options{})
		if err != nil {
			t.Fatalf("Diff drop reverse: %v", err)
		}
		down := downPlan.SQL()
		if !strings.Contains(down, "CREATE OR REPLACE FUNCTION order_notify()") ||
			!strings.Contains(down, "CREATE TRIGGER trg_order_notify") {
			t.Fatalf("down SQL missing notify trigger recreation:\n%s", down)
		}
	})

	t.Run("sqlite model is clean no-op", func(t *testing.T) {
		sqBase, err := BuildModel(notifyMigrateSchema(nil), opts, SQLite)
		if err != nil {
			t.Fatalf("sqlite base: %v", err)
		}
		sqNotify, err := BuildModel(notifyMigrateSchema(&ir.NotifyChangesDef{By: []string{"customerId"}}), opts, SQLite)
		if err != nil {
			t.Fatalf("sqlite notify: %v", err)
		}
		plan, err := Diff(sqBase, sqNotify, Options{})
		if err != nil {
			t.Fatalf("sqlite Diff: %v", err)
		}
		if len(plan.Steps) != 0 {
			t.Fatalf("expected empty SQLite migration plan for @notifyChanges, got %+v", plan.Steps)
		}
	})
}
