package generator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/gosdkgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/pysdkgen"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/rustsdkgen"
	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
)

func writeModerationFixture(t *testing.T, dbExtra, apiExtra string) (string, string) {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	dbDir := filepath.Join(root, "services", "forum-db")
	apiDir := filepath.Join(root, "services", "forum-api")
	for _, dir := range []string{filepath.Join(dbDir, "src"), filepath.Join(apiDir, "src")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tsconfigBase := `{
  "compilerOptions": {
    "target": "ES2022",
    "module": "ESNext",
    "moduleResolution": "Bundler",
    "lib": ["ES2022"],
    "strict": true,
    "strictPropertyInitialization": false,
    "experimentalDecorators": true,
    "emitDecoratorMetadata": false,
    "esModuleInterop": true,
    "skipLibCheck": true,
    "noEmit": true,
    "baseUrl": ".",
    "paths": {
      "@superschematic/api": ["` + filepath.Join(repoRoot, "packages/api/src/index.ts") + `"],
      "@superschematic/db": ["` + filepath.Join(repoRoot, "packages/db/src/index.ts") + `"],
      "@superschematic/schema": ["` + filepath.Join(repoRoot, "packages/schema/src/index.ts") + `"],
      "@superschematic/schema-config": ["` + filepath.Join(repoRoot, "packages/schema-config/src/index.ts") + `"],
      "superscalar": ["` + filepath.Join(repoRoot, "third_party/superscalar/bindings/typescript/src/index.ts") + `"],
      "@schemas/*": ["./services/*/src/index.ts"]
    }
  }
}
`
	if err := os.WriteFile(filepath.Join(root, "tsconfig.base.json"), []byte(tsconfigBase), 0o644); err != nil {
		t.Fatal(err)
	}
	svcTsconfig := `{
  "extends": "../../tsconfig.base.json",
  "include": ["schema.config.ts", "src/**/*.ts"]
}
`

	dbConfig := `import { defineConfig, SchemaKind, TargetLanguage } from '@superschematic/schema-config';

export default defineConfig({
  name: 'forum-db',
  kind: SchemaKind.DB,
  outputs: {
    sql: { dialects: ['postgres', 'sqlite'] },
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true },
    },
  },
});
`
	dbSchema := `import { Identity, Temporal } from 'superscalar';
import {
  AutoGenerate,
  Comments,
  Moderation,
  key,
  moderation,
  queue,
} from '@superschematic/db';

export abstract class Post
  implements
    Comments<Post, {}>,
    Moderation<
      Post,
      {
        reasons: ['spam', 'harassment', 'illegal'];
        moderatorPermission: 'moderation.act';
        escalatePermission: 'moderation.escalate';
        ownerPermission: 'moderation.owner';
        tombstoneField: 'body';
        authorField: 'createdBy';
      }
    >
{
  @key
  id: AutoGenerate<Identity.UUID>;

  body: string;

  createdBy: Identity.UUID;

  createdAt: Temporal.DateTime;
}

@moderation('reports')
export abstract class ModerationReport {}

@moderation('restrictions')
export abstract class ModerationRestriction {}

@moderation('audit')
export abstract class ModerationDecision {}

@moderation('escalations')
@queue()
export abstract class PlatformEscalation {}
` + dbExtra

	dbServiceGen := `import { service, SchemaKind } from '@superschematic/schema-config';
export const ForumDb = service({ name: 'forum-db', kind: SchemaKind.DB });
`

	apiConfig := `import { defineConfig, SchemaKind, TargetLanguage } from '@superschematic/schema-config';
import { ForumDb } from '@schemas/forum-db';

export default defineConfig({
  name: 'forum-api',
  kind: SchemaKind.API,
  dependencies: [ForumDb],
  outputs: {
    types: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Python]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true },
    },
    api: { enabled: true },
    sdk: {
      [TargetLanguage.Go]: { enabled: true },
      [TargetLanguage.TypeScript]: { enabled: true },
      [TargetLanguage.Python]: { enabled: true },
      [TargetLanguage.Rust]: { enabled: true },
    },
  },
});
`
	apiSchema := `import { Identity, Temporal } from 'superscalar';
import {
  HttpMethod,
  auth,
  moderationOperations,
  paginated,
  rest,
  source,
  tableOperation,
} from '@superschematic/api';
import { Post } from '@schemas/forum-db';

@source(Post)
export abstract class PostView {
  id: Identity.UUID;
  body?: string;
  createdBy: Identity.UUID;
  moderationRemovedAt?: Temporal.DateTime;
  moderationTombstoneReason?: string;
  moderationRemovedBy?: string;
}

export class PostOperations {
  @auth
  @rest(HttpMethod.GET, 'posts/{id}')
  @tableOperation()
  getPost(_id: Identity.UUID): PostView {
    throw new Error('schema declaration only');
  }

  @auth
  @rest(HttpMethod.GET, 'posts')
  @paginated()
  @tableOperation()
  listPosts(): PostView[] {
    throw new Error('schema declaration only');
  }
}

@moderationOperations(Post)
export abstract class PostModeration {}
` + apiExtra

	if err := os.WriteFile(filepath.Join(dbDir, "package.json"), []byte(`{"name":"@schemas/forum-db"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "tsconfig.json"), []byte(svcTsconfig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "schema.config.ts"), []byte(dbConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "src", "service.generated.ts"), []byte(dbServiceGen), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "src", "forum.schema.ts"), []byte(dbSchema), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "src", "index.ts"), []byte("export * from './service.generated';\nexport * from './forum.schema';\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "package.json"), []byte(`{"name":"@schemas/forum-api"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "tsconfig.json"), []byte(svcTsconfig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "schema.config.ts"), []byte(apiConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "src", "forum.schema.ts"), []byte(apiSchema), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "src", "index.ts"), []byte("export * from './forum.schema';\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dbDir, apiDir
}

func TestModerationEndToEndCompilerSQLSDKsAndServers(t *testing.T) {
	dbDir, apiDir := writeModerationFixture(t, "", "")
	reg := CoreRegistry(naming.Default())

	dbSchema, err := loader.LoadService(dbDir, loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load forum-db: %v", err)
	}
	if !dbSchema.UsesModeration() {
		t.Fatal("expected dbSchema.UsesModeration() == true")
	}
	for _, part := range ir.ModerationParts {
		if dbSchema.ModerationTable(part) == nil {
			t.Fatalf("missing @moderation(%q) table", part)
		}
	}
	postTD := dbSchema.Types["Post"]
	if postTD == nil {
		t.Fatal("missing Post table")
	}
	for _, wantField := range []string{"moderationRemovedAt", "moderationTombstoneReason", "moderationRemovedBy"} {
		found := false
		for _, f := range postTD.Fields {
			if f != nil && f.Name == wantField {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("Post missing Moderation owned field %q", wantField)
		}
	}

	// 1. SQL DDL generation for BOTH Postgres and SQLite.
	pgOut, err := sqlgen.Generate(dbSchema, sqlgen.Options{SchemaName: "forum-db"})
	if err != nil {
		t.Fatalf("sqlgen postgres: %v", err)
	}
	pgDir := filepath.Join(t.TempDir(), "pg")
	if err := sqlgen.WriteDDL(pgOut, pgDir); err != nil {
		t.Fatalf("sqlgen WriteDDL postgres: %v", err)
	}
	pgCreateBytes, err := os.ReadFile(filepath.Join(pgDir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	pgCreate := string(pgCreateBytes)
	for _, want := range []string{
		"CREATE TABLE moderation_report",
		"CREATE TABLE moderation_restriction",
		"CREATE TABLE moderation_decision",
		"CREATE TABLE platform_escalation_queue",
		"moderation_removed_at",
		"moderation_tombstone_reason",
		"moderation_removed_by",
		"CREATE UNIQUE INDEX",
		"WHERE status = 'open'",
	} {
		if !strings.Contains(pgCreate, want) {
			t.Errorf("Postgres create.sql missing %q:\n%s", want, pgCreate)
		}
	}

	sqModel, err := sqlmigrate.BuildModel(dbSchema, sqlgen.Options{SchemaName: "forum-db"}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("sqlmigrate sqlite BuildModel: %v", err)
	}
	sqCreate, err := sqlmigrate.CreateSQL(sqModel)
	if err != nil {
		t.Fatalf("sqlmigrate sqlite CreateSQL: %v", err)
	}
	for _, want := range []string{
		`CREATE TABLE "moderation_report"`,
		"CREATE UNIQUE INDEX",
		"WHERE status = 'open'",
	} {
		if !strings.Contains(sqCreate, want) {
			t.Errorf("SQLite create.sql missing %q:\n%s", want, sqCreate)
		}
	}

	// 2. Load API schema with @moderationOperations(Post) and @source(Post) views.
	apiSchema, err := loader.LoadService(apiDir, loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load forum-api: %v", err)
	}

	// Verify @tableOperation read/list views carry ModerationTombstone.
	var sawTombstone bool
	for _, set := range apiSchema.OperationSets {
		for _, op := range set.Operations {
			if op.TableOperation != nil && op.TableOperation.Tombstone != nil {
				sawTombstone = true
				if op.TableOperation.Tombstone.Field != "body" || op.TableOperation.Tombstone.ModeratorPermission != "moderation.act" {
					t.Fatalf("unexpected tombstone config on %s: %+v", op.Name, op.TableOperation.Tombstone)
				}
			}
		}
	}
	if !sawTombstone {
		t.Fatal("expected @tableOperation views of Post to carry ModerationTombstone")
	}

	// 3. Go API + OpenAPI + wiring.go + moderation.go + tables.go.
	clock := codegen.FixedClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	apiOut, err := apigen.Generate(apiSchema, apigen.Options{
		SchemaName:   "forum-api",
		ModulePath:   "example.com/forum-api",
		TypesModule:  "example.com/forum-api/types",
		Naming:       naming.Default(),
		Provider:     sessionauth.Provider{},
		Dependencies: map[string]*ir.Schema{"forum-db": dbSchema},
		Clock:        clock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	if !apiOut.HasModerationOperations() {
		t.Fatal("expected apiOut.HasModerationOperations() == true")
	}
	apiOut.SetDeps(apigen.DepsInfo{
		Database:  "forum-db",
		ORMModule: "example.com/forum-db/orm",
		Wiring:    apigen.WiringOf(dbSchema, false),
	})
	if apiOut.Deps.Wiring == nil || apiOut.Deps.Wiring.ModerationRestrictionsTable != "moderation_restriction" {
		t.Fatalf("expected Go wiring ModerationRestrictionsTable = moderation_restriction, got %+v", apiOut.Deps.Wiring)
	}
	goAPIDir := filepath.Join(t.TempDir(), "go-api")
	if err := apigen.WriteAPI(apiOut, goAPIDir); err != nil {
		t.Fatalf("apigen.WriteAPI: %v", err)
	}
	for _, check := range []struct {
		file string
		want []string
	}{
		{"openapi.json", []string{"/api/post/{id}/report", "/api/moderation/queue", "/api/moderation/act"}},
		{"moderation.go", []string{"r.service.Report(", "r.service.Queue(", "r.service.Act(", "moderationErr("}},
		{"wiring.go", []string{"moderation.Authenticator(moderation.NewORMRestrictions(db, \"moderation_restriction\")"}},
		{"tables.go", []string{"tombstonePostView("}},
	} {
		data, err := os.ReadFile(filepath.Join(goAPIDir, check.file))
		if err != nil {
			t.Fatalf("read Go %s: %v", check.file, err)
		}
		text := string(data)
		for _, w := range check.want {
			if !strings.Contains(text, w) {
				t.Errorf("Go %s missing %q", check.file, w)
			}
		}
	}

	readTree := func(dir string) string {
		var sb strings.Builder
		_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() {
				b, _ := os.ReadFile(path)
				sb.Write(b)
				sb.WriteByte('\n')
			}
			return nil
		})
		return sb.String()
	}

	// 4. All 4 SDKs (TS, Go, Python, Rust) include moderation endpoints!
	tsSDK, err := sdkgen.Generate(apiOut, nil, clock)
	if err != nil {
		t.Fatalf("sdkgen.Generate: %v", err)
	}
	tsSDKDir := filepath.Join(t.TempDir(), "ts-sdk")
	if err := sdkgen.WriteSDKWithTools(tsSDK, apiOut, tsSDKDir, clock); err != nil {
		t.Fatalf("sdkgen.WriteSDKWithTools: %v", err)
	}
	tsSDKAll := readTree(tsSDKDir)
	for _, want := range []string{"reportPost", "moderationQueue", "moderationAct"} {
		if !strings.Contains(tsSDKAll, want) {
			t.Errorf("TS SDK missing %q", want)
		}
	}

	goSDK, err := gosdkgen.Generate(apiOut, "example.com/forum-sdk", "forumsdk", clock)
	if err != nil {
		t.Fatalf("gosdkgen.Generate: %v", err)
	}
	goSDKDir := filepath.Join(t.TempDir(), "go-sdk")
	if err := gosdkgen.WriteSDK(goSDK, goSDKDir, "", clock); err != nil {
		t.Fatalf("gosdkgen.WriteSDK: %v", err)
	}
	goSDKAll := readTree(goSDKDir)
	for _, want := range []string{"ReportPost", "ModerationQueue", "ModerationAct"} {
		if !strings.Contains(goSDKAll, want) {
			t.Errorf("Go SDK missing %q", want)
		}
	}

	pySDK, err := pysdkgen.Generate(apiOut, "forum_sdk", "forum_types", clock)
	if err != nil {
		t.Fatalf("pysdkgen.Generate: %v", err)
	}
	pySDKDir := filepath.Join(t.TempDir(), "py-sdk")
	if err := pysdkgen.WriteSDK(pySDK, pySDKDir); err != nil {
		t.Fatalf("pysdkgen.WriteSDK: %v", err)
	}
	pySDKAll := readTree(pySDKDir)
	for _, want := range []string{"report_post", "moderation_queue", "moderation_act"} {
		if !strings.Contains(pySDKAll, want) {
			t.Errorf("Python SDK missing %q", want)
		}
	}

	rustSDK, err := rustsdkgen.Generate(apiOut, "forum-sdk", "forum-types", clock)
	if err != nil {
		t.Fatalf("rustsdkgen.Generate: %v", err)
	}
	rustSDKDir := filepath.Join(t.TempDir(), "rust-sdk")
	if err := rustsdkgen.WriteSDKWithTools(rustSDK, apiOut, rustSDKDir, "", clock); err != nil {
		t.Fatalf("rustsdkgen.WriteSDKWithTools: %v", err)
	}
	rustSDKAll := readTree(rustSDKDir)
	for _, want := range []string{"report_post", "moderation_queue", "moderation_act"} {
		if !strings.Contains(rustSDKAll, want) {
			t.Errorf("Rust SDK missing %q", want)
		}
	}

	// 5. TypeScript REST API + servergen moderationAuthenticator auto-wiring.
	tsAPIOut, err := tsrestgen.Generate(apiSchema, apiOut, tsrestgen.Options{
		SchemaName:   "forum-api",
		Naming:       naming.Default(),
		Dependencies: map[string]*ir.Schema{"forum-db": dbSchema},
		Clock:        clock,
	})
	if err != nil {
		t.Fatalf("tsrestgen.Generate: %v", err)
	}
	if !tsAPIOut.HasModeration() {
		t.Fatal("expected tsAPIOut.HasModeration() == true")
	}
	tsDeps := tsrestgen.DepsInfo{
		Database:             "forum-db",
		DatabaseTypesPackage: "@types/forum-db",
		ORM:                  "ForumDbOrm",
	}
	typeScriptRuntime(&tsDeps, dbSchema)
	if !tsDeps.Routes.Moderation {
		t.Fatal("expected tsDeps.Routes.Moderation == true")
	}
	if err := tsAPIOut.SetDeps(tsDeps); err != nil {
		t.Fatalf("tsAPIOut.SetDeps: %v", err)
	}
	tsAPIDir := filepath.Join(t.TempDir(), "ts-api")
	if err := tsrestgen.WriteAPI(tsAPIOut, tsAPIDir); err != nil {
		t.Fatalf("tsrestgen.WriteAPI: %v", err)
	}
	tsRouterBytes, err := os.ReadFile(filepath.Join(tsAPIDir, "router.ts"))
	if err != nil {
		t.Fatal(err)
	}
	tsRouter := string(tsRouterBytes)
	for _, want := range []string{
		"moderationOperation",
		"export const moderationOperations =",
		"moderation: ModerationService;",
		"tombstone: { field: 'body', moderatorPermission: 'moderation.act' }",
	} {
		if !strings.Contains(tsRouter, want) {
			t.Errorf("TS router.ts missing %q", want)
		}
	}
	tsAPIModel := &servergen.TypeScriptAPI{
		Service:    "forum-api",
		Module:     "forumApi",
		Impl:       "forumApiImpl",
		Deps:       "forumApiDeps",
		Moderation: true,
	}
	if got := tsAPIModel.AuthenticatorFactory(); !strings.Contains(got, "moderationAuthenticator({ orm: forumApiDeps.orm") {
		t.Errorf("TypeScriptAPI.AuthenticatorFactory() = %q, want moderationAuthenticator", got)
	}

	// 6. Rust REST API + wiring.rs + moderation.rs + tables.rs tombstone JSON.
	rustAPIOut, err := rustrestgen.Generate(apiSchema, apiOut, rustrestgen.Options{
		SchemaName:   "forum-api",
		TypesCrate:   "forum-types",
		Naming:       naming.Default(),
		Dependencies: map[string]*ir.Schema{"forum-db": dbSchema},
		Clock:        clock,
	})
	if err != nil {
		t.Fatalf("rustrestgen.Generate: %v", err)
	}
	if !rustAPIOut.HasModerationOperations() {
		t.Fatal("expected rustAPIOut.HasModerationOperations() == true")
	}
	if err := rustAPIOut.SetDeps(rustrestgen.DepsInfo{
		Database:           "forum-db",
		DatabaseTypesCrate: "forum-db-types",
	}); err != nil {
		t.Fatalf("rustrestgen.SetDeps: %v", err)
	}
	rustAPIDir := filepath.Join(t.TempDir(), "rust-api")
	if err := rustrestgen.WriteAPI(rustAPIOut, rustAPIDir); err != nil {
		t.Fatalf("rustrestgen.WriteAPI: %v", err)
	}
	for _, check := range []struct {
		file string
		want []string
	}{
		{"src/moderation.rs", []string{"ModerationHandler", ".report(", "service.queue(", ".act("}},
		{"src/wiring.rs", []string{"ModerationAuthenticator::new(", "PostgresRestrictions::from_tables(&self.tables, \"moderation_restriction\")"}},
		{"src/tables.rs", []string{`"tombstone":{"field":"body","moderatorPermission":"moderation.act"}`}},
	} {
		data, err := os.ReadFile(filepath.Join(rustAPIDir, check.file))
		if err != nil {
			t.Fatalf("read Rust %s: %v", check.file, err)
		}
		text := string(data)
		for _, w := range check.want {
			if !strings.Contains(text, w) {
				t.Errorf("Rust %s missing %q", check.file, w)
			}
		}
	}
}

func TestModerationVerificationRefusals(t *testing.T) {
	reg := CoreRegistry(naming.Default())

	cases := []struct {
		name     string
		dbExtra  string
		apiExtra string
		checkAPI bool
		wantErr  string
	}{
		{
			name: "refuses @searchable on @moderation table",
			dbExtra: `
import { searchable } from '@superschematic/db';
@queue()
export abstract class SearchQueue {}
@moderation('reports')
@searchable({ title: 'reason', queue: SearchQueue })
export abstract class BadReport {}
`,
			wantErr: "moderation",
		},
		{
			name: "refuses duplicate @moderation part",
			dbExtra: `
@moderation('audit')
export abstract class DuplicateAudit {}
`,
			wantErr: "moderation",
		},
		{
			name: "refuses invalid tombstoneField on Moderation",
			dbExtra: `
export abstract class BadPost implements Moderation<BadPost, { reasons: ['spam']; moderatorPermission: 'mod.act'; tombstoneField: 'nope'; authorField: 'authorId' }> {
  @key
  id: AutoGenerate<Identity.UUID>;
  authorId: Identity.UUID;
}
`,
			wantErr: "tombstoneField",
		},
		{
			name: "refuses @moderationOperations on table without Moderation",
			dbExtra: `
export abstract class PlainItem {
  @key
  id: AutoGenerate<Identity.UUID>;
}
`,
			apiExtra: `
import { PlainItem } from '@schemas/forum-db';
@moderationOperations(PlainItem)
export abstract class PlainModeration {}
`,
			checkAPI: true,
			wantErr:  "Moderation",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbDir, apiDir := writeModerationFixture(t, tc.dbExtra, tc.apiExtra)
			var err error
			if tc.checkAPI {
				_, err = loader.LoadService(apiDir, loader.WithRegistry(reg))
			} else {
				_, err = loader.LoadService(dbDir, loader.WithRegistry(reg))
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}
