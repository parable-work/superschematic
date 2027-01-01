// Package schemaruntime holds the sources of the schema runtimes that the
// generators write into a generated package as they are. TypeScript and
// Python packages carry the files they need for @check declarations and
// RichText fields without linking a schema runtime.
package schemaruntime

import _ "embed"

// ChecksTypeScript judges a @check in TypeScript.
//
//go:embed typescript/src/runtime/validation/checks.ts
var ChecksTypeScript string

// ChecksPython judges a @check in Python.
//
//go:embed python/superschematic_schema_runtime/validation/checks.py
var ChecksPython string
