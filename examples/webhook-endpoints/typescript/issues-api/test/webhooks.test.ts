// Issues and the system that is told of them, end to end: the generated
// server and its two workers as a deploy runs them, on a SQLite file, and
// scripts/other-system.ts listening. The people use the generated SDK.
import { afterAll, beforeAll, expect, test } from 'bun:test';
import { Database } from 'bun:sqlite';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { ApiError, IssuesApiSDK } from '@issues/issues-api-sdk';
import { IssueStatus, SessionTransport, parseLoginInputJson, parseRegisterInputJson, type WebhookEndpointSecret } from '@issues/issues-api-types';
import { listen, signedWith, type Told } from '../../../scripts/other-system.ts';

const DIST = fileURLToPath(new URL('../../../schemas/dist/', import.meta.url));
/** A password for the people the tests register, on a file they delete. */
const PASSWORD = 'webhook-endpoints-tests-only';

const directory = mkdtempSync(join(tmpdir(), 'webhook-endpoints-'));
const processes: Bun.Subprocess[] = [];
const told: { event: Told; headers: Headers }[] = [];
let secret = '';
let receiver: ReturnType<typeof listen>;
let url = '';
let ada: IssuesApiSDK; // the first to register, who manages everyone's endpoints
let ben: IssuesApiSDK; // a member
let bensKey: IssuesApiSDK; // the other system, in ben's name
let registered: WebhookEndpointSecret;

function start(deployable: string, env: Record<string, string>): void {
  processes.push(Bun.spawn(['bun', 'main.ts'], { cwd: `${DIST}server/issues-stack/${deployable}`, env: { PATH: process.env.PATH, ...env }, stdout: 'ignore', stderr: 'inherit' }));
}

function freePort(): number {
  const probe = Bun.serve({ port: 0, fetch: () => new Response() });
  const { port } = probe;
  void probe.stop(true);
  return port!;
}

async function until(what: string, done: () => boolean | Promise<boolean>): Promise<void> {
  for (const end = Date.now() + 30_000; Date.now() < end; await Bun.sleep(50)) if (await done()) return;
  throw new Error(`waited 30 seconds for ${what}`);
}

async function signUp(name: string): Promise<IssuesApiSDK> {
  const signIn = { login: `${name}@issues.test`, password: PASSWORD, session: SessionTransport.Bearer };
  const visitor = new IssuesApiSDK({ baseUrl: url });
  await visitor.account.register(parseRegisterInputJson(signIn));
  const { token } = await visitor.account.login(parseLoginInputJson(signIn));
  return new IssuesApiSDK({ baseUrl: url, auth: { token: token! } });
}

async function refusal(call: Promise<unknown>): Promise<number> {
  const error = await call.then(
    () => undefined,
    (thrown: unknown) => thrown
  );
  if (!(error instanceof ApiError)) throw new Error(`expected a refusal, not ${error}`);
  return error.statusCode;
}

beforeAll(async () => {
  const file = join(directory, 'issues.sqlite');
  const database = new Database(file, { create: true });
  database.exec(await Bun.file(`${DIST}sql/issues-db/sqlite/create.sql`).text());
  database.close();
  const port = freePort();
  const env = {
    PORT: String(port),
    ISSUES_DB_DATABASE_URL: `sqlite:${file}`,
    ISSUES_FIELD_KEYS: Buffer.alloc(32, 7).toString('base64'),
    CHANNEL: 'stub-relay',
    // What the stack's Dev environment sets, for a receiver on this machine.
    MCP_WEBHOOK_ALLOW_CIDRS: '127.0.0.1/32',
    MCP_WEBHOOK_ALLOW_HTTP: 'true',
    // Plain HTTP, and more sign-ins in a second than a person makes.
    ISSUES_API_IDENTITY: JSON.stringify({ cookie: { secure: false }, rateLimits: { enabled: false } })
  };
  start('issues-api', env);
  start('issues-api-notify', { ...env, PORT: String(freePort()) });
  start('issues-api-send-webhooks', { ...env, PORT: String(freePort()) });
  url = `http://127.0.0.1:${port}`;
  await until('the server', async () => (await fetch(`${url}/readyz`).catch(() => undefined))?.ok ?? false);

  ada = await signUp('ada');
  ben = await signUp('ben');
  const key = await ben.account.createApiKey({ name: 'the other system', permissions: ['issues.read', 'webhooks.use'] });
  bensKey = new IssuesApiSDK({ baseUrl: url, auth: { token: key.token } });

  receiver = listen(0, () => secret, (event, headers) => void told.push({ event, headers }));
  registered = await bensKey.webhooks.createWebhookEndpoint({ event: 'issue.opened', url: `${receiver.url}issues` });
  secret = registered.secret;
}, 60_000);

afterAll(async () => {
  for (const each of processes) each.kill('SIGTERM');
  await Promise.all(processes.map(each => each.exited));
  await receiver?.stop(true);
  rmSync(directory, { recursive: true, force: true });
});

test('an issue that is opened reaches the other system, signed', async () => {
  const issue = await ben.issues.openIssue({ title: 'The door sticks' });
  await until('the delivery', () => told.length === 1);
  expect(told[0]!.event).toMatchObject({ name: 'issue.opened', data: { id: issue.id, title: 'The door sticks', status: 'open' } });
  expect(told[0]!.headers.get('webhook-id')).toBe(told[0]!.event.eventId);

  const { items } = await bensKey.webhooks.listWebhookDeliveries(registered.endpoint.id);
  expect(items).toHaveLength(1);
  expect(items[0]).toMatchObject({ event: 'issue.opened', eventId: told[0]!.event.eventId, test: false });
});

test('what ben may not read, his endpoint is not sent', async () => {
  await ada.issues.openIssue({ title: 'Between us', audience: 'private' });
  await ada.issues.openIssue({ title: 'For everyone' });
  await until('the delivery', () => told.length === 2);
  expect(told[1]!.event.data.title).toBe('For everyone');
  const { items } = await bensKey.webhooks.listWebhookDeliveries(registered.endpoint.id);
  expect(items).toHaveLength(2);
});

test('while the secret is changed over, both sign', async () => {
  const old = secret;
  ({ secret } = await bensKey.webhooks.rotateWebhookEndpointSecret(registered.endpoint.id, { overlapSeconds: 600 }));
  expect(secret).not.toBe(old);
  const sent = await bensKey.webhooks.testWebhookEndpoint(registered.endpoint.id);
  await until('the test', () => told.length === 3);
  const { event, headers } = told[2]!;
  expect(event).toMatchObject({ name: 'webhook.test', eventId: sent.eventId, data: {} });
  expect(headers.get('webhook-signature')!.split(' ')).toHaveLength(2);
});

test('an event sent again has the id it had, so the other system skips it', async () => {
  const { items } = await bensKey.webhooks.listWebhookDeliveries(registered.endpoint.id);
  const first = items.find(each => each.eventId === told[0]!.event.eventId)!;
  const again = await bensKey.webhooks.redeliverWebhookDelivery(registered.endpoint.id, first.id);
  expect(again.eventId).toBe(first.eventId);
  await until('the redelivery', async () => (await bensKey.webhooks.getWebhookDelivery(registered.endpoint.id, again.id)).state === 'delivered');
  expect(told).toHaveLength(3);
});

test('a failed delivery is dead until it is sent again', async () => {
  const kept = secret;
  secret = `whsec_${Buffer.alloc(32, 1).toString('base64')}`; // the other system has lost its secret, and answers 401
  const opened = await ben.issues.openIssue({ title: 'Lost' });
  const newest = async () => (await bensKey.webhooks.listWebhookDeliveries(registered.endpoint.id, { limit: 1 })).items[0]!;
  await until('the delivery to be dead', async () => (await newest()).state === 'dead');
  const dead = await newest();
  expect(dead).toMatchObject({ attempts: 1, lastError: expect.stringContaining('401') });
  expect(told).toHaveLength(3);

  secret = kept;
  await bensKey.webhooks.redeliverWebhookDelivery(registered.endpoint.id, dead.id);
  await until('the delivery', () => told.length === 4);
  expect(told[3]!.event).toMatchObject({ eventId: dead.eventId, data: { id: opened.id } });
});

test('the endpoint is ben’s, not the key’s it was registered with', async () => {
  const [key] = await ben.account.listApiKeys();
  await ben.account.revokeApiKey(key!.id);
  expect(await refusal(bensKey.webhooks.listWebhookEndpoints())).toBe(401);
  expect(await ben.webhooks.getWebhookEndpoint(registered.endpoint.id)).toMatchObject({ mine: true, status: 'active' });
  await ben.issues.openIssue({ title: 'After the key' });
  await until('the delivery', () => told.length === 5);
  expect(told[4]!.event.data.title).toBe('After the key');
});

test('ada sees where it goes and stops it, and does not use it', async () => {
  const id = registered.endpoint.id;
  const { items } = await ada.webhooks.listWebhookEndpoints({ all: true });
  expect(items).toHaveLength(1);
  expect(items[0]).toMatchObject({ id, mine: false, url: receiver.url.origin });
  expect(await refusal(ada.webhooks.rotateWebhookEndpointSecret(id, {}))).toBe(403);
  expect(await ada.webhooks.disableWebhookEndpoint(id)).toMatchObject({ status: 'disabled', disabledReason: 'manager' });
  expect(await refusal(ben.webhooks.testWebhookEndpoint(id))).toBe(409);
});

test('to anyone else there is no such endpoint', async () => {
  const cleo = await signUp('cleo');
  expect(await refusal(cleo.webhooks.getWebhookEndpoint(registered.endpoint.id))).toBe(404);
  expect((await cleo.webhooks.listWebhookEndpoints()).items).toEqual([]);
});

test('a changed body, another secret and an old request are none of its own', () => {
  const { headers, event } = told[2]!;
  const body = JSON.stringify(event);
  expect(signedWith(secret, headers, body)).toBe(true);
  expect(signedWith(`whsec_${Buffer.alloc(32, 1).toString('base64')}`, headers, body)).toBe(false);
  expect(signedWith(secret, headers, `${body} `)).toBe(false);
  const old = new Headers(headers);
  old.set('webhook-timestamp', String(Number(headers.get('webhook-timestamp')) - 3600));
  expect(signedWith(secret, old, body)).toBe(false);
});
