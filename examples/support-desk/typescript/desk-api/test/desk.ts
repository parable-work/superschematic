// A desk of the test's own: a new database holding the generated schema, and
// the generated server and job over it, as a deploy runs them. The tests
// reach it as the site does, through the generated SDK.
import { fileURLToPath } from 'node:url';
import { SQL } from 'bun';
import { DeskApiSDK } from '@desk/desk-api-sdk';
import { SessionTransport, parseLoginInputJson, parseRegisterInputJson } from '@desk/desk-api-types';

const DIST = fileURLToPath(new URL('../../../schemas/dist/', import.meta.url));

/** A password for the people the tests register, on databases they drop. */
const PASSWORD = 'support-desk-tests-only';

export interface Desk {
  readonly url: string;
  /** Registers someone and signs them in: the first is the administrator, who approves each after. */
  join(name: string): Promise<DeskApiSDK>;
  /** Runs the job ImportHelpdesk once, against an export. */
  runImport(exportUrl: string): Promise<void>;
  stop(): Promise<void>;
}

export async function startDesk(): Promise<Desk> {
  const admin = process.env.SUPPORT_DESK_TEST_DATABASE_URL;
  if (!admin) throw new Error('set SUPPORT_DESK_TEST_DATABASE_URL to a Postgres where the tests may create a database');
  const name = `support_desk_test_${process.pid}_${Date.now()}`;
  await sql(admin, `CREATE DATABASE ${name}`);
  const database = new URL(admin);
  database.pathname = `/${name}`;
  await sql(database.href, await Bun.file(`${DIST}sql/desk-db/create.sql`).text());

  const port = freePort();
  const env = {
    PATH: process.env.PATH,
    PORT: String(port),
    DESK_DB_DATABASE_URL: database.href,
    MCP_CONFIRMATION_KEY: 'a-confirmation-key-for-the-tests-only',
    // Plain HTTP, and more sign-ins in a second than a person makes.
    DESK_API_IDENTITY: JSON.stringify({ cookie: { secure: false }, rateLimits: { enabled: false } })
  };
  const server = Bun.spawn(['bun', 'main.ts'], { cwd: `${DIST}server/desk-stack/desk-api`, env, stdout: 'ignore', stderr: 'inherit' });
  const url = `http://127.0.0.1:${port}`;
  while (!(await fetch(`${url}/readyz`).catch(() => undefined))?.ok) {
    if (server.exitCode !== null) throw new Error('the server did not start');
    await Bun.sleep(50);
  }

  let administrator: DeskApiSDK | undefined;
  return {
    url,
    async join(who) {
      const signIn = { login: `${who.toLowerCase()}@desk.test`, password: PASSWORD, session: SessionTransport.Bearer };
      const visitor = new DeskApiSDK({ baseUrl: url });
      const { user, pending } = await visitor.account.register(parseRegisterInputJson({ ...signIn, name: who }));
      if (pending) await administrator!.admin.approveUser(user.id);
      const { token } = await visitor.account.login(parseLoginInputJson(signIn));
      const sdk = new DeskApiSDK({ baseUrl: url, auth: { token: token! } });
      administrator ??= sdk;
      return sdk;
    },
    async runImport(exportUrl) {
      const job = Bun.spawn(['bun', 'main.ts'], {
        cwd: `${DIST}server/desk-stack/desk-api-import-helpdesk`,
        env: { ...env, HELPDESK_EXPORT_URL: exportUrl },
        stdout: 'ignore',
        stderr: 'inherit'
      });
      if ((await job.exited) !== 0) throw new Error('the job failed');
    },
    async stop() {
      server.kill('SIGTERM');
      await server.exited;
      await sql(admin, `DROP DATABASE ${name} WITH (FORCE)`);
    }
  };
}

async function sql(url: string, statements: string): Promise<void> {
  const connection = new SQL(url, { max: 1 });
  try {
    await connection.unsafe(statements).simple();
  } finally {
    await connection.close();
  }
}

function freePort(): number {
  const probe = Bun.serve({ port: 0, fetch: () => new Response() });
  const { port } = probe;
  void probe.stop(true);
  return port!;
}
