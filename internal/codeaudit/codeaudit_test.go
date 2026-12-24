package codeaudit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// project writes a DB, a TypeScript API on it with an SDK, and a site, and
// returns the audit's input. files are paths from the repository root.
func project(t *testing.T, files map[string]string) Project {
	t.Helper()
	root := t.TempDir()
	base := map[string]string{
		"schemas/services/desk-db/schema.config.ts":   "export default {\n  outputs: { sql: { importPermission: \"data.import\" } },\n};\n",
		"schemas/services/desk-db/src/desk.schema.ts": "export abstract class Ticket {\n  status: Workflow<{}>;\n}\n",
		"typescript/desk-api/index.ts":                "await deps.orm.ticket.status.transition(id, { to: 'done' });\nawait orm.ticket.createOne({}, { import: { createdAt } });\n",
	}
	for path, text := range files {
		base[path] = text
	}
	for path, text := range base {
		full := filepath.Join(root, filepath.FromSlash(path))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(text), 0o644))
	}
	workflow := json.RawMessage(`{"states":["open","done"],"transitions":[{"from":"open","to":"done"}]}`)
	return Project{
		RepoRoot:   root,
		OutputRoot: filepath.Join(root, "schemas", "dist"),
		Naming:     naming.Default(),
		Services: map[string]Service{
			"desk-db": {
				Dir: filepath.Join(root, "schemas/services/desk-db"),
				Schema: &ir.Schema{Name: "desk-db", Kind: ir.SchemaKindDB, Types: map[string]*ir.TypeDef{
					"Ticket": {Name: "Ticket", Role: ir.RoleDBTable, Behaviors: []ir.BehaviorRef{{Name: "Workflow", Field: "status", Config: workflow}}},
				}},
				Outputs: &registry.Outputs{SQL: &registry.SQLOutputConfig{ImportPermission: "data.import"}},
			},
			"desk-api": {
				Dir:    filepath.Join(root, "schemas/services/desk-api"),
				Schema: &ir.Schema{Name: "desk-api", Kind: ir.SchemaKindAPI, AuthDB: "desk-db"},
				Outputs: &registry.Outputs{
					API: &registry.APIOutputConfig{Enabled: true, Language: registry.APILanguageTypeScript},
					SDK: map[string]registry.TargetOutputConfig{registry.LangTypeScript: {Enabled: true}},
				},
			},
			"desk-web": {
				Dir:    filepath.Join(root, "schemas/services/desk-web"),
				Schema: &ir.Schema{Name: "desk-web", Kind: ir.SchemaKindSite},
			},
		},
	}
}

// found is a finding without its message.
type found struct {
	File string
	Line int
	Rule Rule
}

func run(t *testing.T, p Project) []found {
	t.Helper()
	findings, err := Run(p)
	require.NoError(t, err)
	out := []found{}
	for _, f := range findings {
		rel, err := filepath.Rel(p.RepoRoot, f.File)
		require.NoError(t, err)
		assert.Equal(t, f.Rule == EscapedImport, f.Error, f.Rule)
		out = append(out, found{filepath.ToSlash(rel), f.Line, f.Rule})
	}
	return out
}

func TestACleanProjectHasNoFinding(t *testing.T) {
	assert.Empty(t, run(t, project(t, nil)))
}

func TestImportsThatLeaveThePackage(t *testing.T) {
	got := run(t, project(t, map[string]string{
		"typescript/desk-api/lib/a.ts": `import { x } from "../index";
import { y } from "../../shared/y";
import type { Z } from "../../shared/z";
import { T } from "../../../schemas/dist/types/typescript/desk-db/index";
`,
		"typescript/desk-api/a.test.ts": `import { y } from "../shared/y";`,
		"web/desk-web/src/main.ts":      `import { y } from "../../shared/y";`,
	}))
	assert.Equal(t, []found{{"typescript/desk-api/lib/a.ts", 2, EscapedImport}}, got)
}

func TestQueriesOnAModeledTable(t *testing.T) {
	got := run(t, project(t, map[string]string{
		"typescript/desk-api/q.ts": `await deps.db.query("select id from ticket");
await deps.db.query(` + "`update \"ticket\" set a = ${a}`" + `);
await deps.orm.query("select id from ticket", [], { decode });
await deps.db.query("select 1");
await deps.db.query("select id from pg_stat_activity");
`,
	}))
	assert.Equal(t, []found{{"typescript/desk-api/q.ts", 1, RawSQL}, {"typescript/desk-api/q.ts", 2, RawSQL}}, got)
}

func TestCallersWrittenFromTheRequest(t *testing.T) {
	got := run(t, project(t, map[string]string{
		"typescript/desk-api/c.ts": `deps.orm.withBehaviorCaller({ subject: ctx.principal.id, permissions: ctx.principal.permissions });
deps.orm.withBehaviorCaller(behaviorCaller(ctx));
deps.orm.asSystem().withBehaviorCaller({ subject: "importer", permissions: ["data.import"] });
deps.orm.asSystem().withBehaviorCaller({ subject: ctx.principal.id, permissions: [] });
`,
	}))
	assert.Equal(t, []found{{"typescript/desk-api/c.ts", 1, ManualCaller}}, got)
}

func TestRequestsWrittenByHand(t *testing.T) {
	files := map[string]string{
		"web/desk-web/src/main.tsx": `await fetch("/api/tickets?open=1");
await fetch(` + "`${base}/api/tickets/${id}`" + `);
await fetch("/api/auth/me");
await fetch("https://example.com/api/tickets");
await fetch("/__superschematic/config.json");
`,
		"app/src/main.ts": `await fetch("/api/tickets");`,
	}
	p := project(t, files)
	site := []found{{"web/desk-web/src/main.tsx", 1, RawFetch}, {"web/desk-web/src/main.tsx", 2, RawFetch}}
	assert.Equal(t, site, run(t, p))

	p.ClientDirs = []string{filepath.Join(p.RepoRoot, "app")}
	assert.Equal(t, append([]found{{"app/src/main.ts", 1, RawFetch}}, site...), run(t, p))

	// With no generated SDK there is nothing to call in its place.
	api := p.Services["desk-api"]
	api.Outputs.SDK = nil
	assert.Empty(t, run(t, p))

	p.ClientDirs = []string{filepath.Join(p.RepoRoot, "missing")}
	_, err := Run(p)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestDeclarationsNothingUses(t *testing.T) {
	idle := map[string]string{"typescript/desk-api/index.ts": "export {};\n"}
	workflow := found{"schemas/services/desk-db/src/desk.schema.ts", 1, UnusedWorkflow}
	permission := found{"schemas/services/desk-db/schema.config.ts", 2, UnusedImportPermission}

	p := project(t, idle)
	assert.Equal(t, []found{permission, workflow}, run(t, p))

	// A @behaviorOperations set serves the workflow, and an import script
	// outside the implementation names the times.
	p.Services["desk-api"].Schema.OperationSets = []*ir.OperationSet{{Name: "TicketActions", BehaviorOperations: &ir.BehaviorOperationsConfig{Type: "Ticket"}}}
	assert.Equal(t, []found{permission}, run(t, p))
	require.NoError(t, os.MkdirAll(filepath.Join(p.RepoRoot, "scripts"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(p.RepoRoot, "scripts/import.ts"), []byte("orm.ticket.createOne(row, { import: { createdAt } });"), 0o644))
	p.ClientDirs = []string{filepath.Join(p.RepoRoot, "scripts")}
	assert.Empty(t, run(t, p))

	// A deadline that moves the row is a use of the workflow.
	p = project(t, idle)
	ticket := p.Services["desk-db"].Schema.Types["Ticket"]
	ticket.Behaviors = append(ticket.Behaviors, ir.BehaviorRef{Name: "Timers", Implements: true, Config: json.RawMessage(`{"deadlines":{"due":{"then":{"transition":"done"}}}}`)})
	assert.Equal(t, []found{permission}, run(t, p))

	// With no implementation there is nothing to judge a declaration by.
	p = project(t, nil)
	require.NoError(t, os.RemoveAll(filepath.Join(p.RepoRoot, "typescript")))
	assert.Empty(t, run(t, p))
}

func TestIgnoreComments(t *testing.T) {
	got := run(t, project(t, map[string]string{
		"typescript/desk-api/q.ts": `// superschematic-audit-ignore raw-sql: a scan no @query states
await deps.db.query("select id from ticket");
await deps.db.query("select id from ticket"); // superschematic-audit-ignore raw-sql: the same scan
// superschematic-audit-ignore raw-fetch: another rule's
await deps.db.query("select id from ticket");
// superschematic-audit-ignore raw-sql
await deps.db.query("select id from ticket");
// superschematic-audit-ignore raw-sqll: a name no rule has
`,
		"schemas/services/desk-db/src/desk.schema.ts": "// superschematic-audit-ignore unused-workflow: a later release serves it\nexport abstract class Ticket {}\n",
	}))
	file := "typescript/desk-api/q.ts"
	assert.Equal(t, []found{{file, 5, RawSQL}, {file, 6, EmptyIgnore}, {file, 7, RawSQL}, {file, 8, EmptyIgnore}}, got)
}
