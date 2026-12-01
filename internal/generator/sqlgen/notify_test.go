package sqlgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func notifySchema(by []string) *ir.Schema {
	s := ir.NewSchema("shop-db", ir.SchemaKindDB)
	s.Scalars["Identity.UUID"] = &ir.ScalarDef{
		Name:              "Identity.UUID",
		LanguagePrimitive: ir.LanguageString,
		TypeMappings:      map[string]string{"sql": "UUID"},
	}
	s.Types["Team"] = &ir.TypeDef{
		Name: "Team",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	s.Types["Order"] = &ir.TypeDef{
		Name:          "Order",
		Role:          ir.RoleDBTable,
		NotifyChanges: &ir.NotifyChangesDef{By: by},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
			{Name: "customerId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			{Name: "team", TypeRef: ir.TypeRef{Name: "Team"}, Relation: &ir.RelationDef{Type: "Team"}, Required: true},
			{Name: "status", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "secretNote", TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	return s
}

func TestSubscriptionTriggerPostgresAndSQLite(t *testing.T) {
	t.Run("with by columns", func(t *testing.T) {
		schema := notifySchema([]string{"customerId", "teamId"})
		out, err := Generate(schema, Options{SchemaName: "shop-db"})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.SubscriptionTriggers) != 1 {
			t.Fatalf("SubscriptionTriggers = %+v, want 1", out.SubscriptionTriggers)
		}
		tr := out.SubscriptionTriggers[0]
		fn := tr.FunctionSQL()
		for _, want := range []string{
			"CREATE OR REPLACE FUNCTION order_notify() RETURNS trigger AS $$",
			"PERFORM pg_notify('superschematic_changes', json_build_object('table', 'order', 'key', NEW.id::text, 'by', json_build_object('customer_id', NEW.customer_id::text, 'team_id', NEW.team_id::text))::text);",
			"IF OLD.id IS DISTINCT FROM NEW.id OR OLD.customer_id IS DISTINCT FROM NEW.customer_id OR OLD.team_id IS DISTINCT FROM NEW.team_id THEN",
			"PERFORM pg_notify('superschematic_changes', json_build_object('table', 'order', 'key', OLD.id::text, 'by', json_build_object('customer_id', OLD.customer_id::text, 'team_id', OLD.team_id::text))::text);",
		} {
			if !strings.Contains(fn, want) {
				t.Errorf("FunctionSQL missing %q:\n%s", want, fn)
			}
		}
		// Never leak row body columns.
		for _, forbidden := range []string{"secret_note", "status"} {
			if strings.Contains(fn, forbidden) {
				t.Errorf("FunctionSQL must never carry row body column %q:\n%s", forbidden, fn)
			}
		}

		trigSQL, err := tr.Trigger().SQL()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(trigSQL, "CREATE TRIGGER trg_order_notify\n  AFTER INSERT OR UPDATE OR DELETE ON \"order\"\n  FOR EACH ROW EXECUTE FUNCTION order_notify()") {
			t.Errorf("Trigger SQL unexpected:\n%s", trigSQL)
		}

		// create.sql & drop.sql contain the trigger & drop statements.
		pgDir := t.TempDir()
		if err := WriteDDL(out, pgDir); err != nil {
			t.Fatal(err)
		}
		createBytes, err := os.ReadFile(filepath.Join(pgDir, "create.sql"))
		if err != nil {
			t.Fatal(err)
		}
		createSQL := string(createBytes)
		if !strings.Contains(createSQL, "trg_order_notify") || !strings.Contains(createSQL, "pg_notify('superschematic_changes'") {
			t.Errorf("create.sql missing notify trigger:\n%s", createSQL)
		}
		dropBytes, err := os.ReadFile(filepath.Join(pgDir, "drop.sql"))
		if err != nil {
			t.Fatal(err)
		}
		dropSQL := string(dropBytes)
		if !strings.Contains(dropSQL, `DROP TRIGGER IF EXISTS trg_order_notify ON "order";`) ||
			!strings.Contains(dropSQL, `DROP FUNCTION IF EXISTS order_notify();`) {
			t.Errorf("drop.sql missing notify trigger drops:\n%s", dropSQL)
		}
	})

	t.Run("without by columns", func(t *testing.T) {
		schema := notifySchema(nil)
		out, err := Generate(schema, Options{SchemaName: "shop-db"})
		if err != nil {
			t.Fatal(err)
		}
		fn := out.SubscriptionTriggers[0].FunctionSQL()
		if strings.Contains(fn, "'by'") {
			t.Errorf("FunctionSQL without by columns should not include 'by':\n%s", fn)
		}
		if !strings.Contains(fn, "json_build_object('table', 'order', 'key', NEW.id::text)::text") {
			t.Errorf("FunctionSQL missing table/key payload:\n%s", fn)
		}
	})
}
