package sqlgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/notifications"
	ir "github.com/parable-work/superschematic/ir"
)

func TestPushDevicesDDLPostgresAndSQLite(t *testing.T) {
	schema := ir.NewSchema("wake-db", ir.SchemaKindDB)
	schema.Types = map[string]*ir.TypeDef{
		"Notice":      {Name: "Notice", Role: ir.RoleDBTable, Notifier: &ir.NotifierDef{Part: ir.NotifierInbox}},
		"Delivery":    {Name: "Delivery", Role: ir.RoleDBTable, Notifier: &ir.NotifierDef{Part: ir.NotifierDeliveries}},
		"NoticeRoute": {Name: "NoticeRoute", Role: ir.RoleDBTable, Notifier: &ir.NotifierDef{Part: ir.NotifierRoutes}},
		"PushDevice":  {Name: "PushDevice", Role: ir.RoleDBTable, Notifier: &ir.NotifierDef{Part: ir.NotifierPushDevices}},
	}
	if scalars := notifications.Expand(schema, notifications.Options{EncryptFields: true}); len(scalars) == 0 {
		t.Fatalf("Expand returned no notifier scalars")
	}

	out, err := Generate(schema, Options{SchemaName: "wake-db"})
	if err != nil {
		t.Fatalf("sqlgen.Generate: %v", err)
	}
	dir := t.TempDir()
	if err := WriteDDL(out, dir); err != nil {
		t.Fatalf("WriteDDL: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	ddl := string(raw)
	for _, want := range []string{
		"push_device",
		"device_token",
		"device_token_hash",
		"wake_capability_hash",
		"key_attestation",
		"last_seen_at",
		"failed_deliveries",
		"revoked_at",
		"revoked_reason",
	} {
		if !strings.Contains(ddl, want) {
			t.Errorf("create.sql missing %q:\n%s", want, ddl)
		}
	}
}
