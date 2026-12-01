package sdkgen

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
)

// permissionsCheck is the file tsc checks an SDK with permissions.ts
// against: an operation's name is a key of operationPermissions, a name
// the API lacks is no OperationName, and each list is the tuple of the
// permissions its route requires.
const permissionsCheck = `import { operationPermissions, type OperationName } from './permissions';

export const name: OperationName = 'tenant.listTenants';
// @ts-expect-error fixture-api has no such operation.
export const missing: OperationName = 'tenant.dropTenants';
export const read: readonly ['tenants.read'] = operationPermissions['tenant.listTenants'];
export const open: readonly [] = operationPermissions['session.currentTenant'];
export const required: readonly string[] = operationPermissions[name];
`

// TestSDKOperationPermissions: with typescript.sdk_operation_permissions =
// "on" the SDK has permissions.ts, the permissions each operation's route
// requires by its tool name, and package.json exports it as ./permissions.
// Without the key the SDK has neither, and a build removes the file a
// build with the key left.
func TestSDKOperationPermissions(t *testing.T) {
	_, apiOutput, parseable := loadFixtureAPI(t)
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	dir := t.TempDir()
	write := func(n naming.Naming) (manifest string) {
		t.Helper()
		apiOutput.Naming = n
		output, err := Generate(apiOutput, parseable, clock)
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if err := WriteSDKWithTools(output, apiOutput, dir, clock); err != nil {
			t.Fatalf("WriteSDKWithTools: %v", err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "package.json"))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	on := naming.Default()
	on.TypeScript.SDKOperationPermissions = naming.TypeScriptOn
	manifest := write(on)
	if !strings.Contains(manifest, "\"./permissions\": {\n      \"types\": \"./permissions.ts\",\n      \"import\": \"./permissions.ts\"\n    }") {
		t.Errorf("package.json does not export ./permissions:\n%s", manifest)
	}
	data, err := os.ReadFile(filepath.Join(dir, PermissionsFile))
	if err != nil {
		t.Fatal(err)
	}
	permissions := string(data)
	for _, want := range []string{
		"export const operationPermissions = {\n",
		"  \"tenant.getTenant\": [\"tenants.read\"],\n",
		"  \"tenant.listTenants\": [\"tenants.read\"],\n",
		"  \"tenant.createTenant\": [\"tenants.write\"],\n",
		// A route that requires no permission has an empty list.
		"  \"session.currentTenant\": [],\n",
		"} as const satisfies Record<string, readonly string[]>;\n",
		"export type OperationName = keyof typeof operationPermissions;\n",
	} {
		if !strings.Contains(permissions, want) {
			t.Errorf("%s lacks %q:\n%s", PermissionsFile, want, permissions)
		}
	}
	// Every operation of the SDK has an entry.
	output, err := Generate(apiOutput, parseable, clock)
	if err != nil {
		t.Fatal(err)
	}
	operations := 0
	for _, namespace := range output.Namespaces {
		operations += len(namespace.Endpoints)
	}
	if entries := strings.Count(permissions, "\": ["); entries != operations || operations == 0 {
		t.Errorf("%s has %d entries for %d operations:\n%s", PermissionsFile, entries, operations, permissions)
	}

	manifest = write(naming.Default())
	if strings.Contains(manifest, "permissions") {
		t.Errorf("package.json exports ./permissions with the option off:\n%s", manifest)
	}
	if _, err := os.Stat(filepath.Join(dir, PermissionsFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s is left with the option off: %v", PermissionsFile, err)
	}
}
