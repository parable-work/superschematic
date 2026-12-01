package sdkgen

import (
	"encoding/json"
	"strings"
)

// PermissionsFile is the module of a TypeScript SDK that holds the
// permissions each operation's route requires, written with
// typescript.sdk_operation_permissions = "on" and exported as
// ./permissions.
const PermissionsFile = "permissions.ts"

// OperationPermissionsEntry is one operation's entry of
// operationPermissions, each part a TypeScript literal.
type OperationPermissionsEntry struct {
	// Key is the operation's tool name (apigen.ToolName), its namespace
	// and method joined by a dot, as a string literal:
	// "catalog.listItems".
	Key string
	// Permissions are the permissions the operation's route requires, as
	// an array literal. A caller holding any one of them is admitted.
	Permissions string
}

// OperationPermissionEntries returns the entries of operationPermissions,
// in the order of the namespaces and of each one's endpoints.
func (o *SDKOutput) OperationPermissionEntries() []OperationPermissionsEntry {
	var entries []OperationPermissionsEntry
	for _, namespace := range o.Namespaces {
		for _, endpoint := range namespace.Endpoints {
			permissions := make([]string, len(endpoint.RequiredPerms))
			for i, permission := range endpoint.RequiredPerms {
				permissions[i] = tsStringLiteral(permission)
			}
			name := endpoint.ToolName
			if name == "" {
				name = namespace.Name + "." + endpoint.Name
			}
			entries = append(entries, OperationPermissionsEntry{
				Key:         tsStringLiteral(name),
				Permissions: "[" + strings.Join(permissions, ", ") + "]",
			})
		}
	}
	return entries
}

// tsStringLiteral writes value as a TypeScript string literal.
func tsStringLiteral(value string) string {
	literal, err := json.Marshal(value)
	if err != nil {
		// A string always encodes.
		panic(err)
	}
	return string(literal)
}
