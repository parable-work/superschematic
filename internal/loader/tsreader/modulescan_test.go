package tsreader

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestScanModuleReadsImportsAndCalls: every form that names another module
// is an import, and a call carries the text and keys a rule reads.
func TestScanModuleReadsImportsAndCalls(t *testing.T) {
	scan, err := ScanModule("handler.ts", `// a "../comment" is no import
import { a } from "../shared/a";
import type { B } from "../shared/b";
export { c } from "./c.js";
export * from "../d";
const lazy = await import("../lazy");
const old = require("../old");

export async function list(ctx: Ctx) {
  const rows = await deps.db
    // the open ones
    .query<Row>(`+"`select * from ticket where id = ${id} and open`"+`, [id]);
  await deps.orm.ticket.createOne({ title }, { import: { createdAt }, ...rest });
  return deps.orm.withBehaviorCaller({ subject: ctx.principal.id, permissions });
}
`)
	require.NoError(t, err)
	assert.Equal(t, []ModuleImport{
		{Specifier: "../shared/a", Line: 2, Column: 19},
		{Specifier: "../shared/b", TypeOnly: true, Line: 3, Column: 24},
		{Specifier: "./c.js", Line: 4, Column: 19},
		{Specifier: "../d", Line: 5, Column: 15},
		{Specifier: "../lazy", Line: 6, Column: 27},
		{Specifier: "../old", Line: 7, Column: 21},
	}, scan.Imports)

	require.Len(t, scan.Calls, 3)
	query := scan.Calls[0]
	assert.Equal(t, 12, query.Line)
	assert.Equal(t, ModuleArgument{Kind: ArgumentText, Text: "select * from ticket where id = ${} and open"}, query.Args[0])
	create := scan.Calls[1]
	assert.Equal(t, "deps.orm.ticket.createOne", create.Callee)
	assert.Equal(t, []string{"import"}, create.Args[1].Keys)
	assert.Equal(t, "deps.orm.withBehaviorCaller", scan.Calls[2].Callee)
	assert.Contains(t, scan.Calls[2].Args[0].Text, "ctx.principal.id")
}

// TestScanModuleNamesASyntaxError: text that does not parse says where.
func TestScanModuleNamesASyntaxError(t *testing.T) {
	_, err := ScanModule("web/broken.ts", "const a = 1;\nconst = 2;\n")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "web/broken.ts:2:")
}
