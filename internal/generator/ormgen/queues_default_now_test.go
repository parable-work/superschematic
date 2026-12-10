package ormgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/generator/typegen"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
)

// TestQueueDefaultNowOnSQLite tests Default<T, "now"> on a @queue message
// end-to-end (#667): from TypeScript schema authoring, verification, Postgres
// and SQLite DDL, and @enqueueOnChange leaving defaulted queue fields unmapped,
// to live SQLite enqueue and claim across generated Go, Rust, and TypeScript
// code.
func TestQueueDefaultNowOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live cross-language queue test in -short mode")
	}
	paths := testpaths.Local(t)

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	const serviceName = "fixture-queue-now-db"
	serviceDir := filepath.Join(root, "services", serviceName)
	if err := os.MkdirAll(filepath.Join(serviceDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	baseTSConfig, err := filepath.Abs(filepath.Join("..", "..", "loader", "tsreader", "testdata", "tsconfig.base.json"))
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"package.json": `{"name":"@schemas/fixture-queue-now-db","private":true}`,
		"tsconfig.json": fmt.Sprintf(`{
  "extends": %q,
  "include": ["schema.config.ts", "src/**/*.ts"]
}
`, filepath.ToSlash(baseTSConfig)),
		"schema.config.ts": `import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

export default defineConfig({
  name: "fixture-queue-now-db",
  kind: SchemaKind.DB,
  outputs: {
    types: {
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true }
    },
    sql: { dialects: ["postgres", "sqlite"] }
  }
});
`,
		"src/clock.schema.ts": `import { Identity, Temporal } from "superscalar";
import { Default } from "@superschematic/schema";
import { AutoGenerate, enqueueOnChange, key, queue } from "@superschematic/db";

@queue({ retain: "1h" })
export abstract class JobStamped {
  label: string;
  at: Default<Temporal.DateTime, "now">;
  on: Default<Temporal.Date, "now">;
  clock: Default<Temporal.Time, "now">;
}

@enqueueOnChange(JobStamped, {
  on: ["insert"],
  message: { label: "title" }
})
export abstract class Job {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
}
`,
	} {
		if err := os.WriteFile(filepath.Join(serviceDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	schema, err := loader.LoadService(serviceDir)
	if err != nil {
		t.Fatalf("LoadService: %v", err)
	}

	// Verify Postgres DDL emits CURRENT_TIMESTAMP / CURRENT_DATE / CURRENT_TIME.
	pgDDL, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: serviceName})
	if err != nil {
		t.Fatalf("sqlgen.Generate: %v", err)
	}
	ddlDir := filepath.Join(root, "ddl")
	if err := sqlgen.WriteDDL(pgDDL, ddlDir); err != nil {
		t.Fatal(err)
	}
	pgCreate, err := os.ReadFile(filepath.Join(ddlDir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"DEFAULT CURRENT_TIMESTAMP", "DEFAULT CURRENT_DATE", "DEFAULT CURRENT_TIME"} {
		if !strings.Contains(string(pgCreate), want) {
			t.Errorf("postgres create.sql missing %q:\n%s", want, pgCreate)
		}
	}

	// Build SQLite DDL via sqlmigrate.
	sqliteModel, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: serviceName}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("sqlmigrate.BuildModel(sqlite): %v", err)
	}
	sqliteDDL, err := sqlmigrate.CreateSQL(sqliteModel)
	if err != nil {
		t.Fatalf("sqlmigrate.CreateSQL: %v", err)
	}

	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))

	// Generate Go types and ORM (Postgres + SQLite).
	typesModule := "example.com/schemas/types/go/" + serviceName
	typesDir := filepath.Join(root, "types", "go", serviceName)
	ormDir := filepath.Join(root, "orm", serviceName)
	typesOutput, err := typegen.Generate(schema, typegen.Options{SchemaName: serviceName, ModulePath: typesModule, Clock: clock})
	if err != nil {
		t.Fatalf("typegen.Generate: %v", err)
	}
	if err := typegen.SetReplacePaths(typesOutput, paths, typesDir); err != nil {
		t.Fatal(err)
	}
	if err := typegen.WriteTypes(typesOutput, typesDir); err != nil {
		t.Fatal(err)
	}
	ormOutput, err := Generate(schema, Options{SchemaName: serviceName, ModulePath: "example.com/schemas/orm/" + serviceName, TypesModule: typesModule, SQLite: true, Clock: clock})
	if err != nil {
		t.Fatalf("ormgen.Generate: %v", err)
	}
	if err := SetReplacePaths(ormOutput, paths, ormDir); err != nil {
		t.Fatal(err)
	}
	if err := WriteORM(ormOutput, ormDir); err != nil {
		t.Fatal(err)
	}
	// Verify generated Postgres queues.go checks zero values on Default<T, "now"> fields.
	pgQueuesGo, err := os.ReadFile(filepath.Join(ormDir, "queues.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"!time.Time(msg.At).IsZero()",
		`msg.On != ""`,
		`msg.Clock != ""`,
	} {
		if !strings.Contains(string(pgQueuesGo), want) {
			t.Errorf("queues.go missing %q:\n%s", want, pgQueuesGo)
		}
	}
	if err := os.MkdirAll(filepath.Join(ormDir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ormDir, "testdata", "create_sqlite.sql"), []byte(sqliteDDL), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build Rust binary crate if cargo is available.
	var rustBin string
	if cargo, err := exec.LookPath("cargo"); err == nil {
		rustTypesDir := filepath.Join(root, "types", "rust", serviceName)
		rustOutput, err := rustgen.Generate(schema, rustgen.Options{SchemaName: serviceName, SQLite: true, Clock: clock})
		if err != nil {
			t.Fatalf("rustgen.Generate: %v", err)
		}
		if err := rustgen.SetLocalPaths(rustOutput, paths, rustTypesDir); err != nil {
			t.Fatal(err)
		}
		if err := rustgen.WriteTypes(rustOutput, rustTypesDir); err != nil {
			t.Fatal(err)
		}
		rustCrateDir := filepath.Join(root, "server", "default-now-rust")
		if err := os.MkdirAll(filepath.Join(rustCrateDir, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
		if err != nil {
			t.Fatal(err)
		}
		rustManifest := fmt.Sprintf(queueDefaultNowRustManifest, filepath.ToSlash(paths.HTTPRuntimeRust), rustOutput.CrateName, filepath.ToSlash(rustTypesDir))
		for name, content := range map[string]string{
			"Cargo.toml":  rustManifest,
			"Cargo.lock":  string(lock),
			"src/main.rs": queueDefaultNowRustMain,
		} {
			if err := os.WriteFile(filepath.Join(rustCrateDir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		target := os.Getenv("CARGO_TARGET_DIR")
		if target == "" {
			target = filepath.Join(root, "target")
		}
		build := exec.Command(cargo, "build", "--quiet")
		build.Dir = rustCrateDir
		build.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("cargo build in %s: %v\n%s", rustCrateDir, err, out)
		}
		built, err := os.ReadFile(filepath.Join(target, "debug", "ormgen-queue-default-now"))
		if err != nil {
			t.Fatal(err)
		}
		rustBin = filepath.Join(root, "bin", "ormgen-queue-default-now")
		if err := os.MkdirAll(filepath.Dir(rustBin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(rustBin, built, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Build TypeScript types and script when bun and the HTTP runtime build are available.
	var bunPath, tsScriptPath string
	if bun, err := exec.LookPath("bun"); err == nil {
		tsBuilt := false
		t.Run("PrepareTypeScript", func(t *testing.T) {
			testpaths.BuildHTTPRuntime(t, bun, paths)
			tsTypesDir := filepath.Join(root, "types", "typescript", serviceName)
			tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: serviceName, SQLite: true, Clock: clock})
			if err != nil {
				t.Fatalf("tsgen.Generate: %v", err)
			}
			if err := tsgen.SetScalarLibSpec(tsOutput, paths, tsTypesDir); err != nil {
				t.Fatal(err)
			}
			if err := tsgen.WriteTypes(tsOutput, tsTypesDir); err != nil {
				t.Fatal(err)
			}
			if err := (tsgen.WorkspaceRoot{OutputRoot: root, Paths: paths}).Write(); err != nil {
				t.Fatal(err)
			}
			tsScriptDir := filepath.Join(root, "server", "default-now", "runner")
			if err := os.MkdirAll(tsScriptDir, 0o755); err != nil {
				t.Fatal(err)
			}
			tsPkg := naming.Default().NpmTypesPackage(serviceName)
			tsManifest := fmt.Sprintf(`{
  "name": "queue-default-now-ts",
  "private": true,
  "type": "module",
  "dependencies": {
    %q: "workspace:*",
    %q: "*"
  }
}
`, tsPkg, naming.Default().HTTPRuntimeNpmPackage)
			tsScript := strings.ReplaceAll(queueDefaultNowTSScript, "@TYPES@", tsPkg)
			for name, content := range map[string]string{"package.json": tsManifest, "run.ts": tsScript} {
				if err := os.WriteFile(filepath.Join(tsScriptDir, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			install := exec.Command(bun, "install")
			install.Dir = root
			if out, err := install.CombinedOutput(); err != nil {
				testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed: %v\n%s", err, out))
			}
			tsBuilt = true
			bunPath = bun
			tsScriptPath = filepath.Join(tsScriptDir, "run.ts")
		})
		_ = tsBuilt
	}

	t.Setenv("QUEUE_NOW_BUN", bunPath)
	t.Setenv("QUEUE_NOW_TS", tsScriptPath)
	t.Setenv("QUEUE_NOW_RUST", rustBin)
	out := runGeneratedORMModule(t, ormDir, filepath.Join(ddlDir, "create.sql"), "default_now_test.go", queueDefaultNowGoTest)
	if !strings.Contains(out, "--- PASS: TestQueueDefaultNow ") {
		t.Fatalf("TestQueueDefaultNow did not pass:\n%s", out)
	}
}

const queueDefaultNowTSScript = `import { openSqlite, enqueueSqlite, sqliteQueue } from "@superschematic/http-runtime/sqlite";
import { jobStampedQueue } from "@TYPES@/queues";
import type { JobStamped, JobStampedEnqueue } from "@TYPES@/types";

const [step, dbPath] = process.argv.slice(2);
const db = openSqlite(dbPath);
try {
  if (step === "enqueue") {
    // JobStampedEnqueue allows omitting Default<T, "now"> fields at compile time.
    const omitted: JobStampedEnqueue = { label: "ts-omitted" };
    await enqueueSqlite(db, jobStampedQueue, omitted);
    await enqueueSqlite(db, jobStampedQueue, {
      label: "ts-explicit",
      at: new Date("2026-01-02T03:04:05.500Z"),
      on: "2026-01-02",
      clock: "03:04:05",
    });
  } else if (step === "claim") {
    const q = sqliteQueue(db, jobStampedQueue);
    const claims = await q.claim(10);
    // Claimed messages are full JobStamped with required at, on, clock.
    const out = claims.map((c) => {
      const m: JobStamped = c.message;
      return {
        label: m.label,
        at: m.at instanceof Date ? m.at.toISOString() : String(m.at),
        on: m.on,
        clock: m.clock,
      };
    });
    for (const c of claims) {
      await q.release(c.id, c.token);
    }
    console.log(JSON.stringify(out));
  } else {
    throw new Error("unknown step: " + step);
  }
} finally {
  db.close();
}
`

const queueDefaultNowRustManifest = `[package]
name = "ormgen-queue-default-now"
version = "0.0.0"
edition = "2021"
publish = false

[dependencies]
rusqlite = { version = "0.40.2", features = ["bundled"] }
serde = "1.0.228"
serde_json = "1.0.149"
superschematic-http-runtime = { path = %q, features = ["sqlite"] }
tokio = { version = "1.52.2", features = ["macros", "rt"] }
types = { package = %q, path = %q }

[workspace]
`

const queueDefaultNowRustMain = `use std::time::Duration;
use superschematic_http_runtime::queue::{enqueue_sqlite, QueueDefinition, SqliteQueue};
use types::{JobStamped, JobStampedEnqueue, JOB_STAMPED_QUEUE};

#[tokio::main(flavor = "current_thread")]
async fn main() {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let step = &args[0];
    let db_path = &args[1];
    let def = QueueDefinition::parse(JOB_STAMPED_QUEUE).expect("parse JOB_STAMPED_QUEUE");
    if step == "enqueue" {
        let conn = rusqlite::Connection::open(db_path).expect("open sqlite");
        let omitted = JobStampedEnqueue {
            label: "rust-omitted".into(),
            at: None,
            on: None,
            clock: None,
        };
        enqueue_sqlite(&conn, &def, &omitted).expect("enqueue omitted");
        let explicit = JobStampedEnqueue {
            label: "rust-explicit".into(),
            at: Some(serde_json::from_str("\"2026-01-02T03:04:05.500Z\"").unwrap()),
            on: Some(serde_json::from_str("\"2026-01-02\"").unwrap()),
            clock: Some(serde_json::from_str("\"03:04:05\"").unwrap()),
        };
        enqueue_sqlite(&conn, &def, &explicit).expect("enqueue explicit");
    } else if step == "claim" {
        let q: SqliteQueue<JobStamped> = SqliteQueue::open(db_path, def).expect("open queue");
        let claims = q.claim(10, Duration::from_secs(60)).await.expect("claim");
        let messages: Vec<&JobStamped> = claims.iter().map(|c| &c.message).collect();
        println!("{}", serde_json::to_string(&messages).unwrap());
        for c in &claims {
            q.release(&c.id, &c.token).await.expect("release");
        }
    } else {
        panic!("unknown step: {step}");
    }
}
`

const queueDefaultNowGoTest = `package orm

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	types "example.com/schemas/types/go/fixture-queue-now-db"
	scalars "github.com/parable-work/superscalar/go"
	_ "modernc.org/sqlite"
)

func TestQueueDefaultNow(t *testing.T) {
	ctx := context.Background()
	ddl, err := os.ReadFile(filepath.Join("testdata", "create_sqlite.sql"))
	if err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "clock.sqlite")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatalf("apply sqlite ddl: %v", err)
	}

	q := NewJobStampedSQLiteQueue(raw)

	omittedLabels := []string{"go-omitted", "trigger-omitted"}
	explicitLabels := []string{"go-explicit"}

	// 1. Go enqueues with zero At/On/Clock (left to SQLite's DEFAULT) and with explicit values.
	tx, err := raw.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := EnqueueJobStampedSQLite(ctx, tx, &types.JobStamped{Label: "go-omitted"}); err != nil {
		t.Fatalf("go enqueue omitted: %v", err)
	}
	explicitAt := time.Date(2026, 1, 2, 3, 4, 5, 500000000, time.UTC)
	if err := EnqueueJobStampedSQLite(ctx, tx, &types.JobStamped{
		Label: "go-explicit",
		At:    scalars.TemporalDateTime(explicitAt),
		On:    scalars.TemporalDate("2026-01-02"),
		Clock: scalars.TemporalTime("03:04:05"),
	}); err != nil {
		t.Fatalf("go enqueue explicit: %v", err)
	}
	// Trigger @enqueueOnChange leaving at, on, clock unmapped.
	if _, err := tx.ExecContext(ctx, "INSERT INTO \"job\" (\"title\") VALUES ('trigger-omitted')"); err != nil {
		t.Fatalf("insert job for trigger: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// 2. TypeScript enqueues omitted and explicit messages when available.
	bun := os.Getenv("QUEUE_NOW_BUN")
	tsScript := os.Getenv("QUEUE_NOW_TS")
	if bun != "" && tsScript != "" {
		if out, err := exec.Command(bun, tsScript, "enqueue", dbPath).CombinedOutput(); err != nil {
			t.Fatalf("ts enqueue: %v\n%s", err, out)
		}
		omittedLabels = append(omittedLabels, "ts-omitted")
		explicitLabels = append(explicitLabels, "ts-explicit")
	}

	// 3. Rust enqueues omitted and explicit messages when available.
	rustBin := os.Getenv("QUEUE_NOW_RUST")
	if rustBin != "" {
		if out, err := exec.Command(rustBin, "enqueue", dbPath).CombinedOutput(); err != nil {
			t.Fatalf("rust enqueue: %v\n%s", err, out)
		}
		omittedLabels = append(omittedLabels, "rust-omitted")
		explicitLabels = append(explicitLabels, "rust-explicit")
	}

	dateRe := regexp.MustCompile(` + "`^\\d{4}-\\d{2}-\\d{2}$`" + `)
	timeRe := regexp.MustCompile(` + "`^\\d{2}:\\d{2}:\\d{2}(\\.\\d+)?$`" + `)
	wantTotal := len(omittedLabels) + len(explicitLabels)
	checkMessages := func(side string, msgs []struct {
		Label string ` + "`json:\"label\"`" + `
		At    string ` + "`json:\"at\"`" + `
		On    string ` + "`json:\"on\"`" + `
		Clock string ` + "`json:\"clock\"`" + `
	}) {
		t.Helper()
		if len(msgs) != wantTotal {
			t.Fatalf("%s claimed %d messages, want %d: %+v", side, len(msgs), wantTotal, msgs)
		}
		byLabel := map[string]struct{ At, On, Clock string }{}
		for _, m := range msgs {
			byLabel[m.Label] = struct{ At, On, Clock string }{m.At, m.On, m.Clock}
		}
		for _, label := range omittedLabels {
			got, ok := byLabel[label]
			if !ok {
				t.Errorf("%s missing %s", side, label)
				continue
			}
			parsed, err := time.Parse(time.RFC3339Nano, got.At)
			if err != nil || parsed.IsZero() {
				t.Errorf("%s %s invalid at %q: %v", side, label, got.At, err)
			}
			if !dateRe.MatchString(got.On) {
				t.Errorf("%s %s invalid on %q", side, label, got.On)
			}
			if !timeRe.MatchString(got.Clock) {
				t.Errorf("%s %s invalid clock %q", side, label, got.Clock)
			}
		}
		for _, label := range explicitLabels {
			got, ok := byLabel[label]
			if !ok {
				t.Errorf("%s missing %s", side, label)
				continue
			}
			parsed, err := time.Parse(time.RFC3339Nano, got.At)
			if err != nil || !parsed.Equal(explicitAt) {
				t.Errorf("%s %s at = %q, want %v", side, label, got.At, explicitAt)
			}
			if got.On != "2026-01-02" {
				t.Errorf("%s %s on = %q, want 2026-01-02", side, label, got.On)
			}
			if got.Clock != "03:04:05" {
				t.Errorf("%s %s clock = %q, want 03:04:05", side, label, got.Clock)
			}
		}
	}

	// 4. Go claims all messages and releases them.
	claims, err := q.Claim(ctx, 10, time.Minute)
	if err != nil {
		t.Fatalf("go claim: %v", err)
	}
	var goMsgs []struct {
		Label string ` + "`json:\"label\"`" + `
		At    string ` + "`json:\"at\"`" + `
		On    string ` + "`json:\"on\"`" + `
		Clock string ` + "`json:\"clock\"`" + `
	}
	for _, c := range claims {
		goMsgs = append(goMsgs, struct {
			Label string ` + "`json:\"label\"`" + `
			At    string ` + "`json:\"at\"`" + `
			On    string ` + "`json:\"on\"`" + `
			Clock string ` + "`json:\"clock\"`" + `
		}{
			Label: c.Message.Label,
			At:    time.Time(c.Message.At).UTC().Format(time.RFC3339Nano),
			On:    string(c.Message.On),
			Clock: string(c.Message.Clock),
		})
		if err := q.Release(ctx, c.ID, c.Token); err != nil {
			t.Fatalf("go release: %v", err)
		}
	}
	checkMessages("go", goMsgs)

	// 5. TypeScript claims all messages and releases them.
	if bun != "" && tsScript != "" {
		tsOut, err := exec.Command(bun, tsScript, "claim", dbPath).CombinedOutput()
		if err != nil {
			t.Fatalf("ts claim: %v\n%s", err, tsOut)
		}
		var tsMsgs []struct {
			Label string ` + "`json:\"label\"`" + `
			At    string ` + "`json:\"at\"`" + `
			On    string ` + "`json:\"on\"`" + `
			Clock string ` + "`json:\"clock\"`" + `
		}
		if err := json.Unmarshal(tsOut, &tsMsgs); err != nil {
			t.Fatalf("unmarshal ts claim %q: %v", tsOut, err)
		}
		checkMessages("typescript", tsMsgs)
	}

	// 6. Rust claims all messages and releases them.
	if rustBin != "" {
		rustOut, err := exec.Command(rustBin, "claim", dbPath).CombinedOutput()
		if err != nil {
			t.Fatalf("rust claim: %v\n%s", err, rustOut)
		}
		var rustMsgs []struct {
			Label string ` + "`json:\"label\"`" + `
			At    string ` + "`json:\"at\"`" + `
			On    string ` + "`json:\"on\"`" + `
			Clock string ` + "`json:\"clock\"`" + `
		}
		if err := json.Unmarshal(rustOut, &rustMsgs); err != nil {
			t.Fatalf("unmarshal rust claim %q: %v", rustOut, err)
		}
		checkMessages("rust", rustMsgs)
	}
}
`
