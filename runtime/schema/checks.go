// Package schemaruntime holds the sources of the schema runtimes that the
// generators write into a generated package as they are. A generated
// TypeScript or Python package links no schema runtime, so it carries the
// one file that judges its @check declarations, and answers as the runtime
// does.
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
