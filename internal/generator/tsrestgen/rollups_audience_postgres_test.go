package tsrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/pgtest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

func loadRollupsAudienceFixture(t *testing.T) apiFixture {
	t.Helper()
	root := t.TempDir()
	dbDir := filepath.Join(root, "boards-db")
	apiDir := filepath.Join(root, "boards-api")
	write := func(path, content string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	tsconfig := `{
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
      "@superschematic/api": ["` + filepath.ToSlash(filepath.Join(repoRoot, "packages/api/src/index.ts")) + `"],
      "@superschematic/db": ["` + filepath.ToSlash(filepath.Join(repoRoot, "packages/db/src/index.ts")) + `"],
      "@superschematic/schema": ["` + filepath.ToSlash(filepath.Join(repoRoot, "packages/schema/src/index.ts")) + `"],
      "@superschematic/schema-config": ["` + filepath.ToSlash(filepath.Join(repoRoot, "packages/schema-config/src/index.ts")) + `"],
      "superscalar": ["` + filepath.ToSlash(filepath.Join(repoRoot, "third_party/superscalar/bindings/typescript/src/index.ts")) + `"],
      "@schemas/boards-db": ["` + filepath.ToSlash(filepath.Join(dbDir, "src/index.ts")) + `"]
    }
  },
  "include": ["src/**/*.ts"]
}`
	write(filepath.Join(dbDir, "package.json"), `{"name":"@schemas/boards-db","private":true}`+"\n")
	write(filepath.Join(dbDir, "tsconfig.json"), tsconfig)
	write(filepath.Join(dbDir, "src", "index.ts"), `export * from "./boards.schema";`+"\n")
	write(filepath.Join(apiDir, "tsconfig.json"), tsconfig)
	write(filepath.Join(apiDir, "src", "index.ts"), `export * from "./boards.schema";`+"\n")

	write(filepath.Join(dbDir, "schema.config.json"), `{
  "name": "boards-db",
  "kind": "DB",
  "outputs": {
    "sql": { "dialects": ["postgres"] },
    "types": { "typescript": { "enabled": true } }
  }
}`)
	write(filepath.Join(dbDir, "src", "boards.schema.ts"), `import { Contact, Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import {
  AutoGenerate,
  HasMany,
  Relation,
  Rollups,
  User,
  Workflow,
  audience,
  key,
  team,
  teamMembers,
  unique,
} from "@superschematic/db";

export abstract class Account implements User<{ login: "email" }> {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  email: Contact.Email;
}

@team()
@audience<Group>({})
export abstract class Group {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
  createdBy: Identity.UUID;
}

@teamMembers()
export abstract class GroupMember {}

@audience<Card>({ inheritFrom: "group" })
export abstract class Card {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  createdBy: Identity.UUID;
  group: Relation<Group, { onDelete: "RESTRICT" }>;
  board: Nullable<Relation<Board, { onDelete: "SET NULL" }>>;
  status: Workflow<{
    states: ["backlog", "in_review", "done"];
    transitions: [
      { from: "backlog"; to: "in_review" },
      { from: "in_review"; to: "done" },
      { from: "backlog"; to: "done" },
    ];
    outcomes: { done: "success" };
  }>;
}

export abstract class Board
  implements
    Rollups<Board, {
      rollups: {
        cards: { schema: "Card"; link: "board"; function: "count" };
        byStatus: { schema: "Card"; link: "board"; function: "countBy"; field: "status" };
        allDone: { schema: "Card"; link: "board"; function: "all"; outcomes: ["success"]; gatedStates: ["archived"] };
      };
    }>
{
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  status: Workflow<{
    states: ["active", "archived"];
    transitions: [{ from: "active"; to: "archived" }];
  }>;
  cards: HasMany<Card>;
}
`)

	write(filepath.Join(apiDir, "schema.config.json"), `{
  "name": "boards-api",
  "kind": "API",
  "dependencies": [
    { "name": "boards-db", "kind": "DB" }
  ],
  "outputs": {
    "api": { "enabled": true, "language": "TYPESCRIPT" },
    "types": { "typescript": { "enabled": true } }
  }
}`)
	write(filepath.Join(apiDir, "src", "boards.schema.ts"), `import { Generic, Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import {
  Authenticated,
  HttpMethod,
  auth,
  behaviorOperations,
  computed,
  paginated,
  rest,
  source,
  tableOperation,
} from "@superschematic/api";
import { Board, Card } from "@schemas/boards-db";

@source(Board)
export abstract class BoardView {
  id: Identity.UUID;
  title: string;
  status: string;
  @computed("rollups.values")
  progress: Generic.JSON;
}

@source(Card)
export abstract class CardView {
  id: Identity.UUID;
  title: string;
  boardId: Nullable<Identity.UUID>;
  status: string;
}

export class Boards extends Authenticated {
  @rest(HttpMethod.GET, "boards/{id}")
  @tableOperation()
  getBoard(id: Identity.UUID): BoardView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "boards")
  @paginated()
  @tableOperation()
  listBoards(): BoardView[] {
    throw new Error("schema declaration only");
  }
}

export class Cards extends Authenticated {
  @rest(HttpMethod.GET, "cards")
  @paginated()
  @tableOperation()
  listCards(): CardView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "cards/{id}")
  @tableOperation()
  getCard(id: Identity.UUID): CardView {
    throw new Error("schema declaration only");
  }
}

@behaviorOperations(Board)
@auth
export abstract class BoardActions {}
`)

	reg := registry.New(naming.Default())
	dbSchema, err := loader.LoadService(dbDir, loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load boards-db: %v", err)
	}
	apiSchema, err := loader.LoadService(apiDir, loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load boards-api: %v", err)
	}
	deps := map[string]*ir.Schema{"boards-db": dbSchema}
	endpoints, err := apigen.Generate(apiSchema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     "boards-api",
		Dependencies:   deps,
		Clock:          fixedClock,
		ToolInvocation: reg.ToolInvocationPolicy(),
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return apiFixture{
		name:      "boards-api",
		schema:    apiSchema,
		deps:      deps,
		endpoints: endpoints,
		registry:  reg,
		depsInfo: DepsInfo{
			Database:             "boards-db",
			Dialect:              "postgres",
			ORM:                  "BoardsDbOrm",
			DatabaseTypesPackage: "@schemas/boards-db-types",
		},
	}
}

// TestRollupsAudienceFilteringPostgresEndToEnd verifies Report 2 (#1008):
// a Rollups read for a caller (@computed("rollups.values") and
// GET /api/board/<id>/rollups/view) counts only linked rows the caller may
// read by the linked table's @audience, while a Workflow transition guard
// gated by Rollups keeps counting every live row regardless of caller.
func TestRollupsAudienceFilteringPostgresEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live Postgres Rollups audience E2E test in -short mode")
	}
	dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL or SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL to run live Postgres Rollups audience E2E test")
	}

	fx := loadRollupsAudienceFixture(t)
	ddlOut, err := sqlgen.Generate(fx.deps["boards-db"], sqlgen.Options{SchemaName: "boards-db"})
	if err != nil {
		t.Fatalf("sqlgen.Generate: %v", err)
	}
	sqlDir := t.TempDir()
	if err := sqlgen.WriteDDL(ddlOut, sqlDir); err != nil {
		t.Fatalf("sqlgen.WriteDDL: %v", err)
	}
	rawCreateSQL, err := os.ReadFile(filepath.Join(sqlDir, "create.sql"))
	if err != nil {
		t.Fatalf("read create.sql: %v", err)
	}

	tree := materializeAPI(t, fx)
	tree.typeCheck(t)

	createSQLPath := filepath.Join(tree.apiDir, "create.sql")
	if err := os.WriteFile(createSQLPath, pgtest.CreateSQL(rawCreateSQL), 0o644); err != nil {
		t.Fatalf("write create.sql: %v", err)
	}

	testScript := `import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { Hono } from 'hono';
import pg from 'pg';
import type { Principal, RequestContext } from '@superschematic/http-runtime';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';
import { teamAuthenticator } from '@superschematic/http-runtime/postgres';
import { createOrm } from '@schemas/boards-db-types/orm';
import { buildRouter } from './router';

const dsn = process.env.PG_DSN!;
const createSql = readFileSync(process.env.CREATE_SQL_PATH!, 'utf8');
const schema = 'rollups_audience_ts_' + process.hrtime.bigint();

const ADMIN_ID = '00000000-0000-4000-8000-000000000001';
const MEMBER_ID = '11111111-1111-4111-8111-111111111111';
const OUTSIDER_ID = '22222222-2222-4222-8222-222222222222';

const authenticate = Object.assign(
  async (ctx: RequestContext): Promise<Principal | null> => {
    const header = ctx.headers.get('authorization');
    if (!header?.startsWith('Bearer ')) return null;
    return { subject: header.slice('Bearer '.length), permissions: [] };
  },
  { readsAuthorization: true },
);

let admin: pg.Client;
let pool: pg.Pool;
let orm: ReturnType<typeof createOrm>;
let app: Hono;

beforeAll(async () => {
  admin = new pg.Client({ connectionString: dsn });
  await admin.connect();
  await admin.query('CREATE SCHEMA ' + schema);
  pool = new pg.Pool({ connectionString: dsn, options: '-c search_path=' + schema + ',public', max: 4 });
  await pool.query(createSql);
  orm = createOrm(pool);
  app = new Hono();
  app.route('/', buildRouter({}, { authenticate: teamAuthenticator({ orm, inner: authenticate }), orm }));
  app.notFound(notFoundHandler());
  app.onError(errorHandler());
});

afterAll(async () => {
  await pool?.end();
  await admin?.query('DROP SCHEMA IF EXISTS ' + schema + ' CASCADE');
  await admin?.end();
});

async function call(subject: string, method: string, path: string, body?: unknown) {
  const res = await app.request('/api' + path, {
    method,
    headers: {
      authorization: 'Bearer ' + subject,
      ...(body === undefined ? {} : { 'content-type': 'application/json' }),
    },
    ...(body === undefined ? {} : { body: JSON.stringify(body) }),
  });
  const text = await res.text();
  return { status: res.status, body: text ? JSON.parse(text) : null };
}

describe('Rollups @audience filtering (#1008)', () => {
  test('two callers see two counts on @computed and /rollups/view, while Workflow guard still counts hidden cards', async () => {
    const sys = orm.asSystem();
    await sys.account.createOne({ id: ADMIN_ID, email: 'admin@boards.test' } as any);
    await sys.account.createOne({ id: MEMBER_ID, email: 'member@boards.test' } as any);
    await sys.account.createOne({ id: OUTSIDER_ID, email: 'outsider@boards.test' } as any);
    const adminOrm = orm.withUser(ADMIN_ID);
    const publicGroup = await adminOrm.group.createOne({ name: 'Public Group', audience: 'everyone' } as any);
    const secretGroup = await adminOrm.group.createOne({ name: 'Secret Group', audience: 'named' } as any);
    await adminOrm.group.updateOne(secretGroup.id as any, { audienceNamed: [secretGroup.id] } as any);
    await sys.groupMember.createOne({ teamId: secretGroup.id, member: MEMBER_ID } as any);

    const board = await adminOrm.board.createOne({ title: 'Release Board' } as any);

    const publicCard = await adminOrm.card.createOne({
      title: 'Public Card',
      groupId: publicGroup.id,
      boardId: board.id,
    } as any);
    const secretCard = await adminOrm.card.createOne({
      title: 'Secret Card',
      groupId: secretGroup.id,
      boardId: board.id,
    } as any);

    // Move publicCard -> done, secretCard -> in_review.
    await orm.card.status.transition(publicCard.id as any, { to: 'done' } as any, { caller: { subject: MEMBER_ID, permissions: [] } });
    await orm.card.status.transition(secretCard.id as any, { to: 'in_review' } as any, { caller: { subject: MEMBER_ID, permissions: [] } });

    // Outsider lists cards -> sees only publicCard; direct GET on secretCard -> 404.
    const outsiderCards = await call(OUTSIDER_ID, 'GET', '/cards');
    expect(outsiderCards.status).toBe(200);
    expect(outsiderCards.body.data.items.map((c: any) => c.id)).toEqual([publicCard.id]);
    expect((await call(OUTSIDER_ID, 'GET', '/cards/' + secretCard.id)).status).toBe(404);

    // Outsider reads board (@computed) and /rollups/view -> sees ONLY the 1 visible card (no leak of secretCard or in_review!).
    const outsiderBoard = await call(OUTSIDER_ID, 'GET', '/boards/' + board.id);
    expect(outsiderBoard.status).toBe(200);
    expect(outsiderBoard.body.data.progress).toEqual({
      cards: 1,
      byStatus: { done: 1 },
      allDone: true,
    });

    const outsiderView = await call(OUTSIDER_ID, 'GET', '/board/' + board.id + '/rollups/view');
    expect(outsiderView.status).toBe(200);
    expect(outsiderView.body.data.values).toEqual({
      cards: 1,
      byStatus: { done: 1 },
      allDone: true,
    });

    // List boards for outsider also filters rollups to visible cards.
    const outsiderList = await call(OUTSIDER_ID, 'GET', '/boards');
    expect(outsiderList.status).toBe(200);
    expect(outsiderList.body.data.items[0].progress).toEqual({
      cards: 1,
      byStatus: { done: 1 },
      allDone: true,
    });

    // Member of secretGroup lists cards -> sees BOTH cards, and reads board (@computed) and /rollups/view -> sees BOTH cards and both states.
    const memberCards = await call(MEMBER_ID, 'GET', '/cards');
    expect(memberCards.status).toBe(200);
    expect(memberCards.body.data.items.length).toBe(2);

    const memberBoard = await call(MEMBER_ID, 'GET', '/boards/' + board.id);
    expect(memberBoard.status).toBe(200);
    expect(memberBoard.body.data.progress).toEqual({
      cards: 2,
      byStatus: { done: 1, in_review: 1 },
      allDone: false,
    });

    const memberView = await call(MEMBER_ID, 'GET', '/board/' + board.id + '/rollups/view');
    expect(memberView.status).toBe(200);
    expect(memberView.body.data.values).toEqual({
      cards: 2,
      byStatus: { done: 1, in_review: 1 },
      allDone: false,
    });

    // Critical invariant: Workflow transition guard (allDone gating archived) MUST still count the hidden secretCard,
    // even when triggered by OUTSIDER_ID (who sees allDone: true in their view)!
    const outsiderArchive = await call(OUTSIDER_ID, 'POST', '/board/' + board.id + '/status/transition', { to: 'archived' });
    expect(outsiderArchive.status).toBe(409);

    // Once secretCard is moved to done, archiving succeeds.
    await orm.card.status.transition(secretCard.id as any, { to: 'done' } as any, { caller: { subject: MEMBER_ID, permissions: [] } });
    const archived = await call(OUTSIDER_ID, 'POST', '/board/' + board.id + '/status/transition', { to: 'archived' });
    expect(archived.status).toBe(200);
    expect(archived.body.data).toMatchObject({ from: 'active', to: 'archived' });
  });
});
`

	testFile := filepath.Join(tree.apiDir, "rollups_audience_postgres.test.ts")
	if err := os.WriteFile(testFile, []byte(testScript), 0o644); err != nil {
		t.Fatalf("write test file: %v", err)
	}

	run := exec.Command(tree.bun, "test", testFile, "--timeout=120000")
	run.Dir = tree.apiDir
	run.Env = append(os.Environ(),
		"PG_DSN="+dsn,
		"CREATE_SQL_PATH="+createSQLPath,
	)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("rollups_audience_postgres.test.ts failed: %v\n%s", err, out)
	}
	if testing.Verbose() {
		t.Logf("rollups_audience_postgres.test.ts:\n%s", out)
	}
}
