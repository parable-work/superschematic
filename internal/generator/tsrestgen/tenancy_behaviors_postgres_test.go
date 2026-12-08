package tsrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

func loadTenancyBehaviorsPostgresFixture(t *testing.T) apiFixture {
	t.Helper()
	root := t.TempDir()
	dbDir := filepath.Join(root, "orders-db")
	apiDir := filepath.Join(root, "orders-api")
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
      "@schemas/orders-db": ["` + filepath.ToSlash(filepath.Join(dbDir, "src/index.ts")) + `"]
    }
  },
  "include": ["src/**/*.ts"]
}`
	write(filepath.Join(dbDir, "package.json"), `{"name":"@schemas/orders-db","private":true}`+"\n")
	write(filepath.Join(dbDir, "tsconfig.json"), tsconfig)
	write(filepath.Join(dbDir, "src", "index.ts"), `export * from "./orders.schema";`+"\n")
	write(filepath.Join(apiDir, "tsconfig.json"), tsconfig)
	write(filepath.Join(apiDir, "src", "index.ts"), `export * from "./orders.schema";`+"\n")

	write(filepath.Join(dbDir, "schema.config.json"), `{
  "name": "orders-db",
  "kind": "DB",
  "tenancy": {
    "table": "Workspace",
    "defaultScoped": true
  },
  "outputs": {
    "sql": { "dialects": ["postgres"] },
    "types": { "typescript": { "enabled": true } }
  }
}`)
	write(filepath.Join(dbDir, "src", "orders.schema.ts"), `import { Contact, Identity } from "superscalar";
import {
  AutoGenerate,
  HasMany,
  Relation,
  Rollups,
  Seats,
  User,
  UserRole,
  Workflow,
  key,
  tenant,
  tenantGlobal,
  tenantMembers,
  unique,
} from "@superschematic/db";

@tenant({ hostField: "hostname" })
export abstract class Workspace {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  hostname: string;
  name: string;
}

@tenantMembers()
export abstract class WorkspaceMember {}

export abstract class Account implements User<{ login: "email"; name: "name" }> {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  email: Contact.Email;
  name: string;
}

@tenantGlobal()
export abstract class Role implements UserRole {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  name: string;
  permissions: string[];
}

export abstract class Order
  implements
    Rollups<Order, {
      rollups: {
        items: { schema: "OrderItem"; link: "order"; function: "count" };
      };
    }>,
    Seats<Order, {
      seats: {
        owner: { max: 1; take: "orders.own" };
      };
    }>
{
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  status: Workflow<{
    states: ["draft", "placed"];
    transitions: [{ from: "draft"; to: "placed"; permission: "orders.place" }];
  }>;
  items: HasMany<OrderItem>;
}

export abstract class OrderItem {
  @key
  id: AutoGenerate<Identity.UUID>;
  order: Relation<Order>;
  name: string;
  status: Workflow<{
    states: ["open", "packed"];
    transitions: [{ from: "open"; to: "packed" }];
  }>;
}
`)

	write(filepath.Join(apiDir, "schema.config.json"), `{
  "name": "orders-api",
  "kind": "API",
  "authDb": "orders-db",
  "dependencies": [
    { "name": "orders-db", "kind": "DB" }
  ],
  "tenancy": {
    "resolve": "host",
    "failClosedOnUnknownHost": true
  },
  "outputs": {
    "api": { "enabled": true, "language": "TYPESCRIPT" },
    "types": { "typescript": { "enabled": true } }
  }
}`)
	write(filepath.Join(apiDir, "src", "orders.schema.ts"), `import { Generic, Identity } from "superscalar";
import {
  Authenticated,
  HttpMethod,
  auth,
  behaviorOperations,
  computed,
  requirePermission,
  rest,
  source,
  tableOperation,
  userSessions,
} from "@superschematic/api";
import { Order, OrderItem } from "@schemas/orders-db";

@source(Order)
export abstract class OrderView {
  id: Identity.UUID;
  title: string;
  status: string;
  @computed("rollups.values")
  summary: Generic.JSON;
}

@source(Order)
export abstract class CreateOrderInput {
  title: string;
}

@source(Order)
export abstract class UpdateOrderInput {
  title?: string;
}

@source(OrderItem)
export abstract class OrderItemView {
  id: Identity.UUID;
  orderId: Identity.UUID;
  name: string;
}

@source(OrderItem)
export abstract class CreateOrderItemInput {
  name: string;
}

@userSessions({ register: true })
export abstract class Auth {}

export class Orders extends Authenticated {
  @rest(HttpMethod.POST, "orders")
  @requirePermission(["orders.write"])
  @tableOperation()
  createOrder(input: CreateOrderInput): OrderView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "orders/{id}")
  @requirePermission(["orders.read"])
  @tableOperation()
  getOrder(id: Identity.UUID): OrderView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "orders/{id}")
  @requirePermission(["orders.write"])
  @tableOperation()
  updateOrder(id: Identity.UUID, input: UpdateOrderInput): OrderView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "orders/{orderId}/items")
  @requirePermission(["orders.write"])
  @tableOperation()
  createOrderItem(orderId: Identity.UUID, input: CreateOrderItemInput): OrderItemView {
    throw new Error("schema declaration only");
  }
}

@behaviorOperations(Order)
@auth
export abstract class OrderActions {}
`)

	reg := registry.New(naming.Default())
	dbSchema, err := loader.LoadService(dbDir, loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load orders-db: %v", err)
	}
	apiSchema, err := loader.LoadService(apiDir, loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load orders-api: %v", err)
	}
	deps := map[string]*ir.Schema{"orders-db": dbSchema}
	endpoints, err := apigen.Generate(apiSchema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     "orders-api",
		Dependencies:   deps,
		Clock:          fixedClock,
		ToolInvocation: reg.ToolInvocationPolicy(),
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return apiFixture{
		name:      "orders-api",
		schema:    apiSchema,
		deps:      deps,
		authDB:    dbSchema,
		endpoints: endpoints,
		registry:  reg,
		depsInfo: DepsInfo{
			Database:             "orders-db",
			Dialect:              "postgres",
			ORM:                  "OrdersDbOrm",
			DatabaseTypesPackage: "@schemas/orders-db-types",
		},
	}
}

// TestTenancyBehaviorsPostgresEndToEnd verifies that with tenancy, behavior
// operations (Workflow transition, Rollups view, Seats sub-table read/write)
// cannot operate on another tenant's row under BOTH a superuser connection
// (bypassing RLS) and a NOSUPERUSER NOBYPASSRLS role (with RLS active).
func TestTenancyBehaviorsPostgresEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live Postgres tenancy behaviors E2E test in -short mode")
	}
	adminDSN := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if adminDSN == "" {
		adminDSN = os.Getenv("SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL")
	}
	if adminDSN == "" {
		adminDSN = os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	}
	if adminDSN == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL, or SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run live Postgres tenancy behaviors E2E test")
	}

	fx := loadTenancyBehaviorsPostgresFixture(t)

	ddlOut, err := sqlgen.Generate(fx.authDB, sqlgen.Options{SchemaName: "orders-db"})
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
	for _, want := range []string{
		`ALTER TABLE "order" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "order" FORCE ROW LEVEL SECURITY;`,
		`ALTER TABLE "order_item" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "order_item" FORCE ROW LEVEL SECURITY;`,
		`ALTER TABLE "order_seats_occupants" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "order_seats_occupants" FORCE ROW LEVEL SECURITY;`,
	} {
		if !strings.Contains(string(rawCreateSQL), want) {
			t.Fatalf("generated create.sql missing %q:\n%s", want, string(rawCreateSQL))
		}
	}

	tree := materializeAPI(t, fx)
	tree.typeCheck(t)

	createSQLPath := filepath.Join(tree.apiDir, "create.sql")
	if err := os.WriteFile(createSQLPath, pgtest.CreateSQL(rawCreateSQL), 0o644); err != nil {
		t.Fatalf("write create.sql: %v", err)
	}

	suffix := randomHexSuffix(t)
	pgSchema := "tenancy_behaviors_ts_" + suffix
	pgRole := "tenancy_behaviors_ts_app_" + suffix
	const pgPass = "testpass"
	roleDSN := withPostgresRoleCredentials(t, adminDSN, pgRole, pgPass)

	testScript := `import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { Hono } from 'hono';
import pg from 'pg';
import { NoTenantError, createTestTenantContext, withTenant } from '@superschematic/http-runtime';
import { postgresIdentityStore } from '@superschematic/http-runtime/identity';
import { identityDescriptor } from '@schemas/orders-db-types/identity';
import { createOrm } from '@schemas/orders-db-types/orm';
import { buildRouter, identityService } from './router';

const adminDsn = process.env.PG_ADMIN_DSN!;
const roleDsn = process.env.PG_ROLE_DSN!;
const pgSchema = process.env.PG_SCHEMA!;
const pgRole = process.env.PG_ROLE!;
const pgPass = process.env.PG_PASS!;
const createSql = readFileSync(process.env.CREATE_SQL_PATH!, 'utf8');

const HOST_A = 'alpha.orders.test';
const HOST_B = 'beta.orders.test';
const TENANT_A = '11111111-1111-4111-8111-111111111111';
const TENANT_B = '22222222-2222-4222-8222-222222222222';
const ctxA = createTestTenantContext(TENANT_A, { host: HOST_A });
const ctxB = createTestTenantContext(TENANT_B, { host: HOST_B });

let admin: pg.Client;

beforeAll(async () => {
  admin = new pg.Client({ connectionString: adminDsn });
  await admin.connect();
  await admin.query('CREATE SCHEMA ' + pgSchema);
  await admin.query('SET search_path TO ' + pgSchema + ', public');
  await admin.query(createSql);
  await admin.query(
    "CREATE ROLE " + pgRole + " LOGIN PASSWORD '" + pgPass + "' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE",
  );
  await admin.query('GRANT USAGE ON SCHEMA ' + pgSchema + ' TO ' + pgRole);
  await admin.query('GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA ' + pgSchema + ' TO ' + pgRole);
  await admin.query('GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA ' + pgSchema + ' TO ' + pgRole);
  await admin.query('GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA ' + pgSchema + ' TO ' + pgRole);
  await admin.query('ALTER ROLE ' + pgRole + ' SET search_path TO ' + pgSchema + ', public');

  await admin.query('INSERT INTO workspace (id, hostname, name) VALUES ($1::uuid, $2, $3)', [TENANT_A, HOST_A, 'Tenant A']);
  await admin.query('INSERT INTO workspace (id, hostname, name) VALUES ($1::uuid, $2, $3)', [TENANT_B, HOST_B, 'Tenant B']);
});

afterAll(async () => {
  try {
    await admin.query('SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1', [pgRole]);
    await admin.query('DROP SCHEMA IF EXISTS ' + pgSchema + ' CASCADE');
    await admin.query('DROP OWNED BY ' + pgRole);
    await admin.query('DROP ROLE IF EXISTS ' + pgRole);
  } finally {
    await admin.end();
  }
});

async function runScenario(label: string, dsn: string, email: string) {
  const pool = new pg.Pool({
    connectionString: dsn,
    options: '-c search_path=' + pgSchema + ',public',
    max: 4,
  });
  try {
    // Confirm the role's BYPASSRLS status matches what this mode tests.
    const roleInfo = await pool.query('SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user');
    if (label === 'nobypassrls') {
      expect(roleInfo.rows[0].rolsuper).toBe(false);
      expect(roleInfo.rows[0].rolbypassrls).toBe(false);
    } else {
      expect(roleInfo.rows[0].rolsuper || roleInfo.rows[0].rolbypassrls).toBe(true);
    }

    const identityStore = postgresIdentityStore(pool, identityDescriptor);
    const identity = identityService({
      store: identityStore,
      config: {
        password: {
          argon2: { memoryKiB: 64, iterations: 1, parallelism: 1 },
        },
      },
    });
    const orm = createOrm(pool);

    const app = new Hono();
    app.route('/', buildRouter({}, { identity, orm }));

    // Seed one user who is a member of BOTH Tenant A and Tenant B with full permissions in both.
    const role = await identityStore.createRole('operator_' + label, [
      'orders.read',
      'orders.write',
      'orders.place',
      'orders.own',
    ]);
    const reg = await identity.register({
      login: email,
      name: 'Alice',
      password: 'a very strong operator password',
      session: 'bearer',
    });
    expect(reg.pending).toBe(false);
    if (reg.pending) throw new Error('expected registration not pending');
    const userId = reg.user.id;
    await orm.workspaceMember.createOne({ tenantId: TENANT_A, userId, createdAt: new Date() });
    await orm.workspaceMember.createOne({ tenantId: TENANT_B, userId, createdAt: new Date() });
    await withTenant(ctxA, () => identityStore.grantRole(userId, role.id, new Date()));
    await withTenant(ctxB, () => identityStore.grantRole(userId, role.id, new Date()));

    const loginRes = await app.request('http://' + HOST_A + '/api/auth/login', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({
        login: email,
        password: 'a very strong operator password',
        session: 'bearer',
      }),
    });
    expect(loginRes.status).toBe(200);
    const loginBody = await loginRes.json();
    const token: string = loginBody.data.token;

    const call = async (host: string, method: string, path: string, body?: unknown) => {
      const res = await app.request('http://' + host + '/api' + path, {
        method,
        headers: {
          authorization: 'Bearer ' + token,
          ...(body === undefined ? {} : { 'content-type': 'application/json' }),
        },
        ...(body === undefined ? {} : { body: JSON.stringify(body) }),
      });
      const text = await res.text();
      return { status: res.status, body: text ? JSON.parse(text) : null };
    };

    // 1. Create an Order and OrderItem in Tenant A, and take the owner seat.
    const createdOrder = await call(HOST_A, 'POST', '/orders', { title: 'Alpha Order ' + label });
    expect(createdOrder.status).toBe(200);
    const orderId: string = createdOrder.body.data.id;
    expect(createdOrder.body.data.status).toBe('draft');

    const createdItem = await call(HOST_A, 'POST', '/orders/' + orderId + '/items', { name: 'Widget' });
    expect(createdItem.status).toBe(200);

    const tookSeat = await call(HOST_A, 'POST', '/order/' + orderId + '/seats/take-seat', { seat: 'owner' });
    expect(tookSeat.status).toBe(200);

    // 2. Verify Tenant A reads work (table op, rollups view, seats sub-table).
    const readA = await call(HOST_A, 'GET', '/orders/' + orderId);
    expect(readA.status).toBe(200);
    expect(readA.body.data.status).toBe('draft');
    expect(readA.body.data.summary).toEqual({ items: 1 });

    const rollupsA = await call(HOST_A, 'GET', '/order/' + orderId + '/rollups/view');
    expect(rollupsA.status).toBe(200);
    expect(rollupsA.body.data.values).toEqual({ items: 1 });

    const seatsA = await call(HOST_A, 'POST', '/order/' + orderId + '/seats/list-seats', {});
    expect(seatsA.status).toBe(200);
    expect(seatsA.body.data.items.length).toBe(1);

    // 3. From Tenant B's host, every operation on Tenant A's order must answer 404.
    expect((await call(HOST_B, 'GET', '/orders/' + orderId)).status).toBe(404);
    expect((await call(HOST_B, 'PATCH', '/orders/' + orderId, { title: 'Hijacked' })).status).toBe(404);
    expect((await call(HOST_B, 'POST', '/order/' + orderId + '/status/transition', { to: 'placed' })).status).toBe(404);
    expect((await call(HOST_B, 'GET', '/order/' + orderId + '/rollups/view')).status).toBe(404);
    expect((await call(HOST_B, 'POST', '/order/' + orderId + '/seats/list-seats', {})).status).toBe(404);
    expect((await call(HOST_B, 'POST', '/order/' + orderId + '/seats/take-seat', { seat: 'owner' })).status).toBe(404);

    // 4. Confirm the row in Tenant A did NOT move.
    const stillDraft = await call(HOST_A, 'GET', '/orders/' + orderId);
    expect(stillDraft.status).toBe(200);
    expect(stillDraft.body.data.status).toBe('draft');
    expect(stillDraft.body.data.title).toBe('Alpha Order ' + label);

    // 5. Confirm legitimate transition in Tenant A succeeds.
    const placed = await call(HOST_A, 'POST', '/order/' + orderId + '/status/transition', { to: 'placed' });
    expect(placed.status).toBe(200);
    expect(placed.body.data).toMatchObject({ from: 'draft', to: 'placed' });

    const afterPlace = await call(HOST_A, 'GET', '/orders/' + orderId);
    expect(afterPlace.status).toBe(200);
    expect(afterPlace.body.data.status).toBe('placed');

    // 6. Fail closed when no tenant is active on the behaviors store.
    await expect(
      orm.order.rollups.view(orderId as never),
    ).rejects.toThrow(NoTenantError);
  } finally {
    await pool.end();
  }
}

describe('tenancy isolation for behavior operations on Postgres', () => {
  test('superuser role (RLS bypassed): behavior store confines every statement to active tenant', async () => {
    await runScenario('superuser', adminDsn, 'alice-super@orders.test');
  });

  test('NOSUPERUSER NOBYPASSRLS role (RLS enforced): app.tenant_id set and behavior ops isolated', async () => {
    await runScenario('nobypassrls', roleDsn, 'alice-rls@orders.test');
  });
});
`

	testFile := filepath.Join(tree.apiDir, "tenancy_behaviors_postgres.test.ts")
	if err := os.WriteFile(testFile, []byte(testScript), 0o644); err != nil {
		t.Fatalf("write test file: %v", err)
	}

	run := exec.Command(tree.bun, "test", testFile, "--timeout=120000")
	run.Dir = tree.apiDir
	run.Env = append(os.Environ(),
		"PG_ADMIN_DSN="+adminDSN,
		"PG_ROLE_DSN="+roleDSN,
		"PG_SCHEMA="+pgSchema,
		"PG_ROLE="+pgRole,
		"PG_PASS="+pgPass,
		"CREATE_SQL_PATH="+createSQLPath,
	)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("tenancy_behaviors_postgres.test.ts failed: %v\n%s", err, out)
	}
	if testing.Verbose() {
		t.Logf("tenancy_behaviors_postgres.test.ts:\n%s", out)
	}
}
