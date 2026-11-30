package servergen_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// TestTypeScriptBehaviorWorkerBundlesAndRunsUnderWorkerd (#600): a behavior
// worker (fixture-timers-api-ticket-timers) on a sqlite-first database bundles
// drain.ts for Cloudflare Workers with @superschematic/rules's workerd entry
// and superschematic_rules_wasm.wasm (with no nodejs_compat and zero node:fs
// errors), and executes a Ticket deadline transition inside workerd over D1
// without passing a manual rules instance.
func TestTypeScriptBehaviorWorkerBundlesAndRunsUnderWorkerd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping bundle and workerd check in -short mode")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	if _, err := os.Stat(filepath.Join(paths.ScalarTypeScript, "dist", "workerd", "superscalar_wasm_bg.wasm")); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("superscalar's workerd build is not built (scripts/superscalar-dep.sh builds it): %v", err))
	}
	installTypeScriptRuntime(t, bun, paths)
	testpaths.BuildRulesPackage(t, bun, paths)

	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := loadTypeScriptTimersFixture(t)
	// List sqlite first so the Workers entrypoint uses D1 (NodeCompat=false:
	// only nodejs_als, no nodejs_compat), which enforces zero node:fs imports
	// from @superschematic/rules. Place fixture-timers-db on fake.lite in Edge
	// so the stack's dialect matches sqlite-first.
	f.configs[tsTimersDB].Outputs["sql"] = map[string]any{"dialects": []any{"sqlite", "postgres"}}
	if edge := f.schemas[tsTimersStack].Types["Edge"]; edge != nil && edge.Environment != nil {
		for _, s := range edge.Environment.Settings {
			if s.Of.Service != nil && s.Of.Service.Name == tsTimersDB {
				s.Platform = "fake.lite"
			}
		}
	}
	f.build(t, repoRoot, paths, tsTimersOrder...)

	out := filepath.Join(repoRoot, "schemas", "dist")
	workerDir := servergen.ServerDir(out, tsTimersStack, tsTimersWorker)
	apiServerDir := servergen.ServerDir(out, tsTimersStack, tsTimersAPI)
	implDir := naming.Default().TypeScriptImplementationDir(repoRoot, tsTimersAPI)

	// Implement authenticate so the scaffolded fixture-timers-api server admits
	// the test caller with tickets.write permission.
	implSrc := `import type { AuthenticatorFactory, Constructor } from '@schemas/fixture-timers-api-api';

export const authenticate: AuthenticatorFactory = () => async () => ({
  subject: 'tester',
  permissions: ['tickets.write', 'tickets.timers'],
});

export const create: Constructor = () => ({});
`
	if err := os.WriteFile(filepath.Join(implDir, "index.ts"), []byte(implSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(dir, name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s in %s: %v\n%s", name, strings.Join(args, " "), dir, err, output)
		}
		return string(output)
	}

	install := exec.Command(bun, "install")
	install.Dir = out
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}

	tsc := filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc")
	for _, dir := range []string{workerDir, apiServerDir, implDir} {
		run(dir, tsc, "--noEmit", "-p", "tsconfig.json")
	}

	// Verify bundle.ts --check and deterministic bundle output (including
	// superschematic_rules_wasm.wasm beside superscalar_wasm_bg.wasm) on the
	// behavior worker drain.ts.
	checkOut := run(workerDir, bun, "bundle.ts", "--check")
	if !strings.Contains(checkOut, "superschematic_rules_wasm.wasm") {
		t.Errorf("behavior worker bundle.ts --check output missing superschematic_rules_wasm.wasm: %s", checkOut)
	}

	first, second := t.TempDir(), filepath.Join(t.TempDir(), "nested", "dir")
	run(workerDir, bun, "bundle.ts", first)
	run(workerDir, bun, "bundle.ts", second)
	for _, file := range []string{"main.js", "main.js.map", "superscalar_wasm_bg.wasm", "superschematic_rules_wasm.wasm"} {
		a, err := os.ReadFile(filepath.Join(first, file))
		if err != nil {
			t.Fatalf("behavior worker bundle missing %s: %v", file, err)
		}
		b, err := os.ReadFile(filepath.Join(second, file))
		if err != nil || !bytes.Equal(a, b) {
			t.Errorf("%s differs across two bundles of the same behavior worker: %v", file, err)
		}
	}
	drainMain, err := os.ReadFile(filepath.Join(first, "main.js"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`./superscalar_wasm_bg.wasm`, `./superschematic_rules_wasm.wasm`} {
		if !bytes.Contains(drainMain, []byte(want)) {
			t.Errorf("behavior worker main.js missing %s", want)
		}
	}
	if bytes.Contains(drainMain, []byte("node:fs")) {
		t.Errorf("behavior worker main.js must not contain node:fs")
	}

	// Bundle the API server too so workerd can exercise create + deadline drain
	// end to end over one shared SQLite Durable Object stand-in for D1.
	serverBundle := t.TempDir()
	run(apiServerDir, bun, "bundle.ts", serverBundle)

	workerd := filepath.Join(paths.HTTPRuntimeTypeScript, "test", "workerd", "node_modules", ".bin", "workerd")
	if _, err := os.Stat(workerd); err != nil {
		testpaths.RequireOrSkipTS(t, "workerd is not installed: run bun install --frozen-lockfile in runtime/http/typescript/test/workerd")
		return
	}

	createSQL, err := os.ReadFile(filepath.Join(out, "sql", tsTimersDB, "sqlite", "create.sql"))
	if err != nil {
		t.Fatal(err)
	}

	runDir := t.TempDir()
	for dst, src := range map[string]string{
		filepath.Join(runDir, "drain", "main.js"):                        filepath.Join(first, "main.js"),
		filepath.Join(runDir, "drain", "superscalar_wasm_bg.wasm"):       filepath.Join(first, "superscalar_wasm_bg.wasm"),
		filepath.Join(runDir, "drain", "superschematic_rules_wasm.wasm"): filepath.Join(first, "superschematic_rules_wasm.wasm"),
		filepath.Join(runDir, "api", "main.js"):                          filepath.Join(serverBundle, "main.js"),
		filepath.Join(runDir, "api", "superscalar_wasm_bg.wasm"):         filepath.Join(serverBundle, "superscalar_wasm_bg.wasm"),
		filepath.Join(runDir, "api", "superschematic_rules_wasm.wasm"):   filepath.Join(serverBundle, "superschematic_rules_wasm.wasm"),
	} {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(runDir, "schema.sql"), createSQL, 0o644); err != nil {
		t.Fatal(err)
	}

	const d1ShimJS = `function d1Value(v) {
  if (typeof v === 'boolean') return v ? 1 : 0;
  if (v instanceof Uint8Array) return v.slice().buffer;
  return v;
}
function resultOf(r) {
  return { results: r.rows, success: true, meta: { duration: 0, changes: r.changes, last_row_id: 0, changed_db: r.changes > 0 } };
}
export default function(env) {
  const stmt = (sql, values = []) => {
    const all = async () => resultOf(await env.DB_SVC.query(sql, values));
    return {
      sql,
      values,
      bind: (...bound) => stmt(sql, bound.map(d1Value)),
      all,
      run: all,
      first: async col => {
        const row = (await all()).results[0];
        if (row === undefined) return null;
        return col === undefined ? row : row[col];
      },
      raw: async () => (await all()).results.map(row => Object.values(row)),
    };
  };
  return {
    prepare: sql => stmt(sql),
    batch: async stmts => (await env.DB_SVC.batch(stmts.map(s => ({ sql: s.sql, values: s.values })))).map(resultOf),
    exec: async sql => ({ count: await env.DB_SVC.script(sql), duration: 0 }),
  };
}
`
	const dbWorkerJS = `import { DurableObject, WorkerEntrypoint } from 'cloudflare:workers';

export class Store extends DurableObject {
  query(sql, values) {
    const rows = this.ctx.storage.sql.exec(sql, ...values).toArray();
    const changes = Number(this.ctx.storage.sql.exec('SELECT changes() AS n').one().n);
    return { rows, changes: /^\s*(INSERT|UPDATE|DELETE)\b/iu.test(sql) ? changes : 0 };
  }
  script(sql) {
    return this.ctx.storage.sql.exec(sql).rowsWritten;
  }
  batch(stmts) {
    return this.ctx.storage.transactionSync(() => stmts.map(({ sql, values }) => this.query(sql, values)));
  }
}

export class D1Svc extends WorkerEntrypoint {
  _stub() {
    return this.env.STORE.get(this.env.STORE.idFromName('timers'));
  }
  query(sql, values) { return this._stub().query(sql, values); }
  script(sql) { return this._stub().script(sql); }
  batch(stmts) { return this._stub().batch(stmts); }
}

export default {};
`
	const testerJS = `import schemaSql from './schema.sql';

function check(cond, msg) {
  if (!cond) throw new Error(msg);
}

export default {
  async test(_ctrl, env) {
    await env.DB.exec(schemaSql);

    // Confirm the API Worker starts cleanly under workerd (instantiating
    // @superschematic/rules via its workerd entry with zero node:fs).
    const ready = await env.API.fetch('https://timers-api/readyz');
    check(ready.status === 200, 'readyz failed: ' + ready.status + ' ' + await ready.text());

    // Insert a Ticket in state open; the table's AFTER INSERT trigger enqueues
    // the create write into ticket_change_queue. Firing drain.ts once processes
    // ticket_change_queue through @superschematic/rules (arming the respond
    // deadline in ticket_deadline_queue); backdating that deadline and firing
    // drain.ts again transitions the ticket from open to escalated.
    const id = '11111111-1111-4111-8111-111111111111';
    const now = Date.now();
    const enteredAt = new Date(now - 5000).toISOString();
    await env.DB.prepare(
      "INSERT INTO ticket (id, title, status, status_entered_at, _version) VALUES (?1, ?2, 'open', ?3, 1)"
    ).bind(id, 'Printer jammed', enteredAt).run();

    const armedChange = await env.DB.prepare('SELECT count(*) AS n FROM ticket_change_queue WHERE row_key = ?1').bind(id).first();
    check(armedChange && Number(armedChange.n) === 1, 'expected trigger to enqueue ticket_change_queue row, got ' + JSON.stringify(armedChange));

    await env.DRAIN.scheduled({ cron: '* * * * *', scheduledTime: now });

    const armedDeadline = await env.DB.prepare("SELECT id, name, state FROM ticket_deadline_queue WHERE row_key = ?1").bind(id).first();
    check(armedDeadline && armedDeadline.name === 'respond' && armedDeadline.state === 'ready', 'expected drain.ts to arm respond deadline, got ' + JSON.stringify(armedDeadline));

    // Backdate the armed respond deadline in both the queue and the deadlines
    // sub-table so @superschematic/rules sees it as overdue regardless of wall
    // clock speed, then fire drain.ts again.
    const pastMs = Date.now() - 2000;
    const pastIso = new Date(pastMs).toISOString();
    await env.DB.prepare('UPDATE ticket_deadline_queue SET at = ?1, due_at = ?2 WHERE row_key = ?3').bind(pastMs, pastIso, id).run();
    await env.DB.prepare('UPDATE ticket_timers_deadlines SET due_at = ?1 WHERE ticket_id = ?2').bind(pastIso, id).run();

    await env.DRAIN.scheduled({ cron: '* * * * *', scheduledTime: Date.now() });

    const ticket = await env.DB.prepare('SELECT status FROM ticket WHERE id = ?1').bind(id).first();
    check(ticket && ticket.status === 'escalated', 'expected ticket status escalated after behavior worker drain, got ' + JSON.stringify(ticket));
    const left = await env.DB.prepare('SELECT count(*) AS n FROM ticket_deadline_queue WHERE row_key = ?1').bind(id).first();
    check(left && Number(left.n) === 0, 'expected deadline queue item to be spent, got ' + JSON.stringify(left));
    const deadlineRow = await env.DB.prepare("SELECT fired, outcome FROM ticket_timers_deadlines WHERE ticket_id = ?1 AND name = 'respond'").bind(id).first();
    check(deadlineRow && Number(deadlineRow.fired) === 1, 'expected respond deadline row to record fired=1, got ' + JSON.stringify(deadlineRow));

    console.log('behavior worker drain.ts under workerd: instantiated @superschematic/rules from wasm module and escalated ticket');
  },
};
`
	const capnp = `using Workerd = import "/workerd/workerd.capnp";

const config :Workerd.Config = (
  services = [
    (name = "db", worker = .dbWorker),
    (name = "api", worker = .apiWorker),
    (name = "drain", worker = .drainWorker),
    (name = "tester", worker = .testerWorker),
    (name = "storage", disk = (path = ".", writable = true)),
  ],
  extensions = [
    (modules = [
      (name = "d1-shim", esModule = embed "d1-shim.js", internal = true),
    ]),
  ],
);

const dbWorker :Workerd.Worker = (
  modules = [(name = "db.js", esModule = embed "db.js")],
  durableObjectNamespaces = [(className = "Store", uniqueKey = "timers-store", enableSql = true)],
  durableObjectStorage = (localDisk = "storage"),
  bindings = [(name = "STORE", durableObjectNamespace = "Store")],
  compatibilityDate = "2026-09-15",
);

const apiWorker :Workerd.Worker = (
  modules = [
    (name = "main.js", esModule = embed "api/main.js"),
    (name = "superscalar_wasm_bg.wasm", wasm = embed "api/superscalar_wasm_bg.wasm"),
    (name = "superschematic_rules_wasm.wasm", wasm = embed "api/superschematic_rules_wasm.wasm"),
  ],
  bindings = [
    (name = "FIXTURE_TIMERS_DB_DATABASE", wrapped = (
      moduleName = "d1-shim",
      innerBindings = [(name = "DB_SVC", service = (name = "db", entrypoint = "D1Svc"))],
    )),
    (name = "FIXTURE_TIMERS_DB_DATABASE_D1_BINDING", text = "FIXTURE_TIMERS_DB_DATABASE"),
    (name = "FIXTURE_TIMERS_DB_DATABASE_D1_DATABASE", text = "timers-test-db"),
  ],
  compatibilityDate = "2026-09-15",
  compatibilityFlags = ["nodejs_als"],
);

const drainWorker :Workerd.Worker = (
  modules = [
    (name = "main.js", esModule = embed "drain/main.js"),
    (name = "superscalar_wasm_bg.wasm", wasm = embed "drain/superscalar_wasm_bg.wasm"),
    (name = "superschematic_rules_wasm.wasm", wasm = embed "drain/superschematic_rules_wasm.wasm"),
  ],
  bindings = [
    (name = "FIXTURE_TIMERS_DB_DATABASE", wrapped = (
      moduleName = "d1-shim",
      innerBindings = [(name = "DB_SVC", service = (name = "db", entrypoint = "D1Svc"))],
    )),
    (name = "FIXTURE_TIMERS_DB_DATABASE_D1_BINDING", text = "FIXTURE_TIMERS_DB_DATABASE"),
    (name = "FIXTURE_TIMERS_DB_DATABASE_D1_DATABASE", text = "timers-test-db"),
    (name = "WORKER_CONCURRENCY", text = "2"),
    (name = "WORKER_DRAIN_SECONDS", text = "1"),
  ],
  compatibilityDate = "2026-09-15",
  compatibilityFlags = ["nodejs_als"],
);

const testerWorker :Workerd.Worker = (
  modules = [
    (name = "tester.js", esModule = embed "tester.js"),
    (name = "schema.sql", text = embed "schema.sql"),
  ],
  bindings = [
    (name = "DB", wrapped = (
      moduleName = "d1-shim",
      innerBindings = [(name = "DB_SVC", service = (name = "db", entrypoint = "D1Svc"))],
    )),
    (name = "API", service = "api"),
    (name = "DRAIN", service = "drain"),
  ],
  compatibilityDate = "2026-09-15",
);
`
	for name, content := range map[string]string{
		"d1-shim.js":   d1ShimJS,
		"db.js":        dbWorkerJS,
		"tester.js":    testerJS,
		"timers.capnp": capnp,
	} {
		if err := os.WriteFile(filepath.Join(runDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	output := run(runDir, workerd, "test", "timers.capnp")
	if testing.Verbose() {
		t.Logf("workerd test timers.capnp:\n%s", output)
	}
	if !strings.Contains(output, "behavior worker drain.ts under workerd: instantiated @superschematic/rules from wasm module and escalated ticket") {
		t.Errorf("workerd output missing expected confirmation:\n%s", output)
	}
}
