import { afterAll, beforeAll, expect, test } from 'bun:test';
import { fileURLToPath } from 'node:url';
import { buildRouter, identityService, loadEnvConfig } from '@people/people-api-api';
import { identityDescriptor } from '@people/people-db-types/identity';
import { createOrm } from '@people/people-db-types/orm';
import { postgresIdentityStore } from '@superschematic/http-runtime/identity';
import { Client, Pool } from 'pg';
import { googleSignIn } from '../google.ts';
import { playGoogle, type Account } from './google.ts';

const CLIENT_ID = 'test-client.apps.googleusercontent.com';
const ada: Account = { email: 'ada@acme.test', name: 'Ada', hd: 'acme.test' };

const admin = process.env.WORKSPACE_SIGN_IN_TEST_DATABASE_URL!;
const name = `workspace_sign_in_test_${process.pid}_${Date.now()}`;
let db: Pool;
let app: ReturnType<typeof buildRouter>;
let google: Awaited<ReturnType<typeof playGoogle>>;

async function onServer(statement: string): Promise<void> {
  const client = new Client(admin);
  await client.connect();
  await client.query(statement).finally(() => client.end());
}

beforeAll(async () => {
  if (!admin) throw new Error('set WORKSPACE_SIGN_IN_TEST_DATABASE_URL to a Postgres where the tests may create a database');
  await onServer(`CREATE DATABASE ${name}`);
  const url = new URL(admin);
  url.pathname = `/${name}`;
  db = new Pool({ connectionString: url.href });
  await db.query(await Bun.file(fileURLToPath(new URL('../../../schemas/dist/sql/people-db/create.sql', import.meta.url))).text());

  google = await playGoogle(CLIENT_ID);
  const config = loadEnvConfig({
    PEOPLE_DB_DATABASE_URL: url.href,
    GOOGLE_CLIENT_ID: CLIENT_ID,
    GOOGLE_CLIENT_SECRET: 'a-client-secret-for-the-tests-only',
    GOOGLE_REDIRECT_URI: 'https://people.acme.test/api/auth/google/callback',
    GOOGLE_WORKSPACE_DOMAIN: 'acme.test',
    SIGN_IN_SECRET: 'a-sign-in-secret-for-the-tests-only'
  });
  // The router as the generated server builds it, but for Google's side.
  app = buildRouter(
    {},
    {
      identity: identityService({ store: postgresIdentityStore(db, identityDescriptor) }),
      orm: createOrm(db),
      manualRoutes: googleSignIn({ config, db }, google.network)
    }
  );
});

afterAll(async () => {
  await db?.end();
  await onServer(`DROP DATABASE IF EXISTS ${name} WITH (FORCE)`);
});

const get = (path: string, cookie = '') => app.request(`https://people.acme.test${path}`, { headers: { cookie } });

/** The cookies an answer sets, as the browser sends them back. */
const cookiesOf = (answer: Response) =>
  answer.headers
    .getSetCookie()
    .map(cookie => cookie.split(';')[0]!)
    .filter(cookie => !cookie.endsWith('='))
    .join('; ');

async function signIn(account: Account, returnTo = '/people'): Promise<Response> {
  const login = await get(`/api/auth/google/login?return_to=${encodeURIComponent(returnTo)}`);
  expect(login.status).toBe(302);
  const query = google.agree(login.headers.get('location')!, account);
  return get(`/api/auth/google/callback?${query}`, cookiesOf(login));
}

test('a person of the Workspace signs in, and is a member from the first time', async () => {
  const answer = await signIn(ada);
  expect(answer.status).toBe(302);
  expect(answer.headers.get('location')).toBe('https://people.acme.test/people');
  const session = cookiesOf(answer);

  const me = await (await get('/api/auth/me', session)).json();
  expect(me).toMatchObject({ data: { user: { login: ada.email, name: ada.name }, roles: [{ name: 'member' }] } });
  expect((await get('/api/people', session)).status).toBe(200);

  // The second time they are the same person.
  expect((await signIn(ada)).status).toBe(302);
  expect((await db.query('SELECT 1 FROM "user" WHERE email = $1', [ada.email])).rowCount).toBe(1);
});

test('an account outside the Workspace gets no session, whatever its address says', async () => {
  for (const account of [{ email: 'eve@acme.test', name: 'Eve' }, { ...ada, hd: 'other.test' }]) {
    const answer = await signIn(account);
    expect(answer.status).toBe(403);
    expect(cookiesOf(answer)).toBe('');
  }
});

test('a person an administrator disabled stays out', async () => {
  const bob = { ...ada, email: 'bob@acme.test', name: 'Bob' };
  expect((await signIn(bob)).status).toBe(302);
  const store = postgresIdentityStore(db, identityDescriptor);
  await store.setDisabled((await store.findLogin(bob.email)).user.id, true, new Date());
  expect((await signIn(bob)).status).toBe(403);
});

test('there is no way in with a password', async () => {
  for (const path of ['login', 'register', 'password']) {
    const answer = await app.request(`https://people.acme.test/api/auth/${path}`, {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ login: ada.email, password: 'a-password-for-the-tests-only' })
    });
    expect(answer.status).toBe(404);
  }
});

test('nobody reads the people without a session', async () => {
  expect((await get('/api/people')).status).toBe(401);
});
