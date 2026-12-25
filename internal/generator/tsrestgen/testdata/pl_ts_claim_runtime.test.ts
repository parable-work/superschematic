/*
Who claims an invitation, when, and what the claim writes (#1360), run by
TestPlTsClaimInvitations with FIXTURES holding, for each share fixture, its
identity descriptor and its DDL in both dialects, RUNTIME the TypeScript
runtime's package, whose sources it runs, and CLAIM_DATABASE_URL a Postgres
server, or empty.

The fixtures have no notifier's channel identities and no external sign-in,
so the test adds the two tables, and their part of the descriptor.
*/
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';

const { FIXTURES, RUNTIME, CLAIM_DATABASE_URL: dsn } = process.env;
if (!FIXTURES || !RUNTIME) throw new Error('FIXTURES and RUNTIME are required');
const identity = await import(`${RUNTIME}/src/identity/index.ts`);
const { createTestTenantContext, withTenant } = await import(`${RUNTIME}/src/tenancy.ts`);
const { openMockD1 } = await import(`${RUNTIME}/src/identity/fixture.testing.ts`);
const { createLogger } = await import(`${RUNTIME}/src/logger.ts`);
const { uuidFromDb, uuidToDb } = await import(`${RUNTIME}/src/uuid.ts`);
const pg = createRequire(`${RUNTIME}/package.json`)('pg');

const raw = (n: number) => `00000000-0000-4000-8000-${n.toString(16).padStart(12, '0')}`;
const ONE = raw(0x11);
const TWO = raw(0x12);
const OWNER = raw(0xa1);
const NOW = new Date('2026-12-24T12:00:00.000Z');
const PAST = '2026-01-01T00:00:00.000Z';
const FUTURE = '2099-01-01T00:00:00.000Z';

const DB = { tenants: 'fixture-share-db', plain: 'fixture-share-plain-db' };

/** The two tables the fixtures lack, as the compiler would write them. */
const extraTables = (postgres: boolean) => {
  const [id, uuid, time] = postgres
    ? ['UUID PRIMARY KEY DEFAULT gen_random_uuid()', 'UUID', 'TIMESTAMPTZ']
    : [`TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-a' || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6))))`, 'TEXT', 'TEXT'];
  return `
CREATE TABLE channel_identity (id ${id}, kind TEXT NOT NULL, address TEXT NOT NULL, principal_kind TEXT NOT NULL, principal ${uuid} NOT NULL,
  trust TEXT NOT NULL, verified_at ${time}, created_at ${time} NOT NULL, revoked_at ${time}, login_owned BOOLEAN NOT NULL DEFAULT FALSE);
CREATE TABLE user_external_identity (id ${id}, user_id ${uuid} NOT NULL, issuer TEXT NOT NULL, subject TEXT NOT NULL, created_at ${time} NOT NULL,
  last_seen_at ${time}, UNIQUE (issuer, subject));`;
};

const descriptorOf = (db: string) => ({
  ...JSON.parse(readFileSync(`${FIXTURES}/${db}.json`, 'utf8')),
  channelIdentity: {
    table: 'channel_identity',
    columns: {
      id: 'id', kind: 'kind', address: 'address', principalKind: 'principal_kind', principal: 'principal', trust: 'trust',
      verifiedAt: 'verified_at', createdAt: 'created_at', revokedAt: 'revoked_at', loginOwned: 'login_owned',
    },
  },
  externalIdentity: {
    table: 'user_external_identity',
    columns: { id: 'id', user: 'user_id', issuer: 'issuer', subject: 'subject', createdAt: 'created_at', lastSeenAt: 'last_seen_at' },
  },
});

interface Opened {
  readonly store: any;
  /** Runs statements as the test, whom no policy holds. */
  sql(text: string): Promise<any[]>;
  close(): Promise<void>;
}

let schemas = 0;
const kinds: Record<string, (db: string) => Promise<Opened>> = {
  sqlite: async db => {
    const { Database } = await import('bun:sqlite');
    const file = new Database(':memory:');
    file.exec('PRAGMA foreign_keys = ON');
    file.exec(readFileSync(`${FIXTURES}/${db}.sqlite.sql`, 'utf8'));
    file.exec(extraTables(false));
    return {
      store: identity.sqliteIdentityStore(identity.bunSqlite(file), descriptorOf(db)),
      sql: async text => file.prepare(text).all() as any[],
      close: async () => file.close(),
    };
  },
  d1: async db => {
    const mock = openMockD1(readFileSync(`${FIXTURES}/${db}.sqlite.sql`, 'utf8') + extraTables(false));
    return {
      store: identity.d1IdentityStore(mock.db, descriptorOf(db)),
      sql: async text => mock.raw.prepare(text).all() as any[],
      close: async () => mock.close(),
    };
  },
  ...(dsn
    ? {
        postgres: async (db: string) => {
          const schema = `claim_ts_${process.pid}_${process.hrtime.bigint()}_${schemas++}`;
          const admin = new pg.Client({ connectionString: dsn });
          await admin.connect();
          await admin.query(`CREATE SCHEMA ${schema}`);
          await admin.query(`SET search_path = ${schema}, public`);
          await admin.query(readFileSync(`${FIXTURES}/${db}.postgres.sql`, 'utf8') + extraTables(true));
          await admin.query(`CREATE ROLE ${schema} LOGIN PASSWORD 'claim'`);
          await admin.query(`GRANT USAGE ON SCHEMA ${schema} TO ${schema}; GRANT ALL ON ALL TABLES IN SCHEMA ${schema} TO ${schema}; GRANT ALL ON ALL SEQUENCES IN SCHEMA ${schema} TO ${schema}`);
          const url = new URL(dsn);
          url.username = schema;
          url.password = 'claim';
          const pool = new pg.Pool({ connectionString: url.toString(), options: `-c search_path=${schema},public`, max: 6 });
          return {
            store: identity.postgresIdentityStore(pool, descriptorOf(db)),
            sql: async (text: string) => (await admin.query(text)).rows ?? [],
            close: async () => {
              await pool.end();
              await admin.query(`DROP SCHEMA ${schema} CASCADE`);
              await admin.query(`DROP ROLE ${schema}`);
              await admin.end();
            },
          };
        },
      }
    : {}),
};

/** A user, a page and an invitation of their own for every test, by a counter. */
let next = 0x1000;

for (const [kind, open] of Object.entries(kinds)) {
  for (const db of Object.keys(DB) as (keyof typeof DB)[]) {
    const tenants = db === 'tenants';
    describe(`invitations on ${kind}, ${tenants ? 'with tenants' : 'with none'}`, () => {
      let at: Opened;
      const lines: string[] = [];
      let caller: any = null;
      let service: any;
      let external: any;

      beforeAll(async () => {
        at = await open(DB[db]);
        if (tenants) await at.sql(`INSERT INTO workspace (id, host) VALUES ('${ONE}', 'one.test'), ('${TWO}', 'two.test')`);
        await at.sql(`INSERT INTO person (id, email, name) VALUES ('${OWNER}', 'owner@example.test', 'Owner')`);
        const logger = createLogger({}, { write: (line: string) => lines.push(line) });
        const verifier = {
          startVerification: async () => undefined,
          confirmIdentity: async (id: string, code: string) => {
            if (code !== '123456') return false;
            await at.sql(`UPDATE channel_identity SET trust = 'verified' WHERE id = '${rawOf(id)}'`);
            return true;
          },
        };
        const options = { store: at.store, now: () => NOW, logger };
        service = new identity.IdentityService({ ...options, emailConfirmation: 'code', verifier });
        external = new identity.IdentityService({ ...options, passwords: false, signIn: { linkByEmail: true, authenticate: async () => caller } });
      });
      afterAll(() => at.close());

      const rawOf = (wire: string): string => uuidToDb(wire);
      const wire = (id: string): string => uuidFromDb(id);
      const user = async (email: string, more: { guest?: boolean } = {}): Promise<string> => {
        const id = raw(next++);
        await at.sql(`INSERT INTO person (id, email, name${tenants ? '' : ', guest'}) VALUES ('${id}', '${email}', 'Someone'${tenants ? '' : `, ${more.guest ? 'TRUE' : 'FALSE'}`})`);
        return id;
      };
      const confirmed = (id: string, address: string, trust = 'verified') =>
        at.sql(`INSERT INTO channel_identity (kind, address, principal_kind, principal, trust, created_at, login_owned) VALUES ('email', '${address}', 'user', '${id}', '${trust}', '${PAST}', TRUE)`);
      const page = async (tenant = ONE, audience = 'named'): Promise<string> => {
        const id = raw(next++);
        await at.sql(`INSERT INTO page (${tenants ? 'tenant_id, ' : ''}id, title, created_by, audience) VALUES (${tenants ? `'${tenant}', ` : ''}'${id}', 'A page', '${OWNER}', '${audience}')`);
        return id;
      };
      const invite = async (email: string, target: string, { tenant = ONE, level = 'read', type = 'Page', ends = '' } = {}): Promise<string> => {
        const id = raw(next++);
        await at.sql(
          `INSERT INTO invitation (${tenants ? 'tenant_id, ' : ''}id, email, target_type, target_id, level, invited_by, ends_at) VALUES (${tenants ? `'${tenant}', ` : ''}'${id}', '${email}', '${type}', '${target}', '${level}', '${OWNER}', ${ends ? `'${ends}'` : 'NULL'})`
        );
        return id;
      };
      const member = (id: string, tenant: string, { guest = false, revoked = false } = {}) =>
        at.sql(`INSERT INTO member (tenant_id, user_id, guest, revoked_at) VALUES ('${tenant}', '${id}', ${guest ? 'TRUE' : 'FALSE'}, ${revoked ? `'${PAST}'` : 'NULL'})`);
      const list = (value: unknown): string[] => (typeof value === 'string' ? (value.startsWith('{') ? value.slice(1, -1).split(',').filter(Boolean) : JSON.parse(value)) : ((value as string[] | null) ?? []));
      const pageOf = async (id: string) => {
        const [row] = await at.sql(`SELECT audience, audience_named, audience_comment, audience_edit, effective_audience, _version, updated_at FROM page WHERE id = '${id}'`);
        return { audience: row.audience, read: list(row.audience_named), comment: list(row.audience_comment), edit: list(row.audience_edit), sees: list(row.effective_audience), version: Number(row._version), updated: row.updated_at !== null };
      };
      const accepted = async (id: string) => (await at.sql(`SELECT accepted_by FROM invitation WHERE id = '${id}' AND accepted_at IS NOT NULL`)).map(row => row.accepted_by);
      const membership = async (id: string, tenant: string) => (await at.sql(`SELECT guest FROM member WHERE user_id = '${id}' AND tenant_id = '${tenant}'`)).map(row => Boolean(row.guest));
      const signIn = (email: string, emailVerified: boolean, tenant?: string): Promise<any> => {
        caller = { issuer: 'https://issuer.test', subject: email.toLowerCase(), email, emailVerified, name: 'Someone', client: false, permissions: [], claims: {}, transport: 'bearer' };
        const run = () => external.authenticateExternal({ method: 'GET', host: 'one.test', headers: new Headers() });
        return tenant ? withTenant(createTestTenantContext(tenant), run) : run();
      };
      const asked = (token: string, tenant?: string): Promise<any> => {
        const run = () => service.authenticateToken(token, 'bearer');
        return tenant ? withTenant(createTestTenantContext(tenant), run) : run();
      };
      const refusal = (run: Promise<unknown>) => run.then(() => 'admitted', (error: any) => `${error.status} ${error.code} ${error.message}`);

      test('1: an external sign-in claims for the address its issuer verified', async () => {
        const [first, second] = [await page(ONE), await page(TWO, 'named')];
        const email = 'oidc@example.test';
        const [a, b] = [await invite(email, first), await invite(email, second, { tenant: TWO, level: 'edit' })];
        const before = await pageOf(first);
        const p = await signIn('OIDC@example.test', true);
        const id = rawOf(p.id);
        expect(await accepted(a)).toEqual([id]);
        expect(await accepted(b)).toEqual([id]);
        const after = await pageOf(first);
        expect(after).toMatchObject({ audience: 'named', read: [id], comment: [], edit: [], updated: true });
        expect(after.sees.sort()).toEqual([OWNER, id].sort());
        expect(after.version).toBeGreaterThan(before.version);
        expect(await pageOf(second)).toMatchObject({ audience: 'named', read: [], edit: [id] });
        if (tenants) {
          expect([await membership(id, ONE), await membership(id, TWO)]).toEqual([[true], [true]]);
          expect((await signIn(email, true, ONE)).guest).toBe(true);
        } else {
          // Nobody but the invitation let them in.
          expect((await signIn(email, true)).guest).toBe(true);
          expect((await at.sql(`SELECT guest FROM person WHERE id = '${id}'`)).map(row => Boolean(row.guest))).toEqual([true]);
        }
      });

      test('1: an address the issuer did not verify claims nothing, and is not told of what waits', async () => {
        const target = await page();
        const waiting = await invite('unproven@example.test', target);
        if (tenants) {
          const refused = await refusal(signIn('unproven@example.test', false, ONE));
          expect(refused).toMatch(/^403 forbidden/u);
          expect(await refusal(signIn('nothing-waits@example.test', false, ONE))).toBe(refused);
        } else expect((await signIn('unproven@example.test', false)).guest).toBeUndefined();
        expect(await accepted(waiting)).toEqual([]);
        expect(await pageOf(target)).toMatchObject({ read: [], comment: [], edit: [] });
      });

      test('1: a verified address that is not the login claims nothing', async () => {
        const id = await user('login-of-one@example.test');
        await user('login-of-two@example.test');
        await at.sql(`INSERT INTO user_external_identity (user_id, issuer, subject, created_at) VALUES ('${id}', 'https://issuer.test', 'login-of-two@example.test', '${PAST}')`);
        const waiting = await invite('login-of-two@example.test', await page());
        // The address is another user's login, so this one keeps theirs.
        expect((await signIn('login-of-two@example.test', true)).login).toBe('login-of-one@example.test');
        expect(await accepted(waiting)).toEqual([]);
      });

      test('2: a sign-in claims for a login whose channel identity is verified, and for no other', async () => {
        for (const [name, trust, held, claims] of [
          ['verified', 'verified', undefined, true],
          ['unverified', 'unverified', undefined, false],
          ['entered', 'entered', undefined, false],
          ['moved', 'verified', 'before-it-moved@example.test', false],
        ] as [string, string, string | undefined, boolean][]) {
          const email = `${name}@example.test`;
          const id = await user(email);
          await confirmed(id, held ?? email, trust);
          const invitations = [await invite(email, await page())];
          if (held) invitations.push(await invite(held, await page()));
          await service.issueSession(wire(id));
          for (const each of invitations) expect([name, await accepted(each)]).toEqual([name, claims ? [id] : []]);
        }
      });

      test('2: a password sign-in claims too, and someone who exists stays what they are', async () => {
        const email = 'password@example.test';
        const registered = await service.register({ login: email, name: 'Someone', password: 'a long enough password' });
        const id = rawOf(registered.user.id);
        const target = await page();
        const waiting = await invite(email, target, { level: 'comment' });
        await service.login({ login: email, password: 'a long enough password' });
        expect(await accepted(waiting)).toEqual([]);
        await at.sql(`UPDATE channel_identity SET trust = 'verified' WHERE principal = '${id}'`);
        const { token } = await service.login({ login: email, password: 'a long enough password' });
        expect(await accepted(waiting)).toEqual([id]);
        expect((await pageOf(target)).comment).toEqual([id]);
        if (!tenants) expect((await asked(token)).guest).toBeUndefined();
      });

      test('3: confirming the address claims', async () => {
        const email = 'confirms@example.test';
        const id = await user(email);
        const { token } = await service.issueSession(wire(id));
        const waiting = await invite(email, await page());
        const p = await asked(token);
        await expect(service.confirmEmail(p, { code: '000000' })).rejects.toThrow();
        expect(await accepted(waiting)).toEqual([]);
        await service.confirmEmail(p, { code: '123456' });
        expect(await accepted(waiting)).toEqual([id]);
      });

      test('what is no longer there to claim stays as it is', async () => {
        const email = 'nothing-left@example.test';
        const id = await user(email);
        await confirmed(id, email);
        const [gone, trashed, revoked, ended, wrongLevel, wrongType] = [raw(next++), await page(), await page(), await page(), await page(), await page()];
        await at.sql(`UPDATE page SET deleted_at = '${PAST}' WHERE id = '${trashed}'`);
        const open = [
          await invite(email, gone),
          await invite(email, trashed),
          await invite(email, revoked),
          await invite(email, ended, { ends: PAST }),
          await invite(email, wrongLevel, { level: 'own' }),
          await invite(email, wrongType, { type: 'Board' }),
          // Postgres types the column by the tables' keys.
          ...(kind === 'postgres' ? [] : [await invite(email, 'no key')]),
        ];
        await at.sql(`UPDATE invitation SET revoked_at = '${PAST}' WHERE id = '${open[2]}'`);
        const good = await invite(email, await page(), { ends: FUTURE });
        await service.issueSession(wire(id));
        for (const each of open) expect(await accepted(each)).toEqual([]);
        for (const each of [trashed, revoked, ended, wrongLevel, wrongType]) expect(await pageOf(each)).toMatchObject({ audience: 'named', read: [], edit: [] });
        expect(await accepted(good)).toEqual([id]);
        // Out of the trash, its invitation is there still.
        await at.sql(`UPDATE page SET deleted_at = NULL WHERE id = '${trashed}'`);
        await service.issueSession(wire(id));
        expect(await accepted(open[1]!)).toEqual([id]);
      });

      test('a private page is closed to an invitation from before, which waits until the page is shared again', async () => {
        const [email, before] = ['closed-page@example.test', await user('named-before@example.test')];
        const target = await page();
        await at.sql(`UPDATE page SET audience_named = ${kind === 'postgres' ? `ARRAY['${before}']::uuid[]` : `'["${before}"]'`} WHERE id = '${target}'`);
        expect((await pageOf(target)).sees).toContain(before);
        const waiting = await invite(email, target, { level: 'edit' });
        await at.sql(`UPDATE page SET audience = 'private' WHERE id = '${target}'`);
        const closed = await pageOf(target);
        expect(closed.sees).toEqual([OWNER]);
        const id = await user(email);
        await confirmed(id, email);
        await service.issueSession(wire(id));
        expect(await accepted(waiting)).toEqual([]);
        // Neither the invited nor whom the list still names: the row is as it was.
        expect(await pageOf(target)).toEqual(closed);
        if (tenants) expect(await membership(id, ONE)).toEqual([]);
        await at.sql(`UPDATE page SET audience = 'named', audience_named = NULL WHERE id = '${target}'`);
        await service.issueSession(wire(id));
        expect(await accepted(waiting)).toEqual([id]);
        expect((await pageOf(target)).sees.sort()).toEqual([OWNER, id].sort());
      });

      // SQLite has one writer at a time.
      if (kind === 'postgres') {
        test('a claim waits for whoever opens the row, and neither for the other for good', async () => {
          // How the row is opened: a link's create revokes every invitation, and an invite to
          // the address itself writes the one there is anew. A page that is open already is held alike.
          for (const [audience, how] of [['named', 'create'], ['named', 'invite'], ['private', 'create'], ['private', 'invite']] as const) {
            const email = `opening-${audience}-${how}@example.test`;
            const [id, target] = [await user(email), await page(ONE, audience)];
            const waiting = await invite(email, target, { level: 'edit' });
            const said = lines.length;
            const opener = new pg.Client({ connectionString: dsn });
            await opener.connect();
            try {
              await opener.query(`SET search_path = ${(await at.sql('SHOW search_path'))[0].search_path}`);
              await opener.query('BEGIN');
              await opener.query(`SELECT 1 FROM page WHERE id = '${target}' FOR UPDATE`);
              const claimed = service.claimInvitations(wire(id), email);
              const blocked = `SELECT 1 FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND ${(await opener.query('SELECT pg_backend_pid() AS pid')).rows[0].pid} = ANY(pg_blocking_pids(pid))`;
              for (const end = Date.now() + 20_000; (await at.sql(blocked)).length === 0; await Bun.sleep(10)) {
                if (Date.now() > end) throw new Error('the claim waits for nobody');
              }
              await opener.query(`UPDATE page SET audience = 'named' WHERE id = '${target}'`);
              await opener.query(`UPDATE invitation SET ${how === 'create' ? 'revoked_at = now()' : "level = 'read'"} WHERE id = '${waiting}'`);
              await opener.query('COMMIT');
              expect(await claimed).toBe(how === 'create' ? 0 : 1);
            } finally {
              await opener.end();
            }
            expect(await accepted(waiting)).toEqual(how === 'create' ? [] : [id]);
            const { read, edit } = await pageOf(target);
            expect({ read, edit }).toEqual({ read: how === 'create' ? [] : [id], edit: [] });
            expect(lines.slice(said)).toEqual([]);
          }
        });
      }

      test('one who is disabled or waits for approval claims nothing, whoever vouches', async () => {
        for (const column of ['disabled_at', 'pending_at']) {
          const email = `${column.replace('_', '-')}@example.test`;
          const id = await user(email);
          await at.sql(`INSERT INTO user_credential (user_id, password_hash, ${column}) VALUES ('${id}', 'x', '${PAST}')`);
          const waiting = await invite(email, await page());
          expect(await service.claimInvitations(wire(id), email)).toBe(0);
          expect(await accepted(waiting)).toEqual([]);
        }
        expect(await service.claimInvitations(wire(raw(next++)), 'disabled-at@example.test')).toBe(0);
      });

      test('two sign-ins at once make one entry and one membership', async () => {
        const email = 'twice@example.test';
        const id = await user(email);
        const [first, second] = [await page(), await page()];
        const invitations = [await invite(email, first), await invite(email, second)];
        const claimed = await Promise.all([1, 2, 3, 4].map(() => service.claimInvitations(wire(id), email)));
        expect(claimed.reduce((a, b) => a + b, 0)).toBe(2);
        for (const each of invitations) expect(await accepted(each)).toEqual([id]);
        for (const each of [first, second]) expect((await pageOf(each)).read).toEqual([id]);
        if (tenants) expect(await membership(id, ONE)).toEqual([true]);
        // Someone the list names already is in it once.
        const again = await invite(email, first);
        expect(await service.claimInvitations(wire(id), email)).toBe(1);
        expect(await accepted(again)).toEqual([id]);
        expect((await pageOf(first)).read).toEqual([id]);
      });

      test('one that fails is logged without the address, and stops neither the sign-in nor the others', async () => {
        const email = 'one-fails@example.test';
        const id = await user(email);
        const [bad, good] = [await invite(email, await page()), await invite(email, await page())];
        const inner = at.store.invitations();
        const store = { invitations: () => ({ open: inner.open.bind(inner), claim: (each: any, ...rest: any[]) => (each.id === bad ? Promise.reject(new Error('the database went away')) : inner.claim(each, ...rest)) }) };
        lines.length = 0;
        expect(await identity.claimInvitations(store, wire(id), email, { now: NOW, logger: createLogger({}, { write: (line: string) => lines.push(line) }) })).toBe(1);
        expect(await accepted(good)).toEqual([id]);
        expect(lines).toHaveLength(1);
        expect(lines[0]).toContain(bad);
        expect(lines[0]).not.toContain(email);
        const broken = { invitations: () => ({ open: () => Promise.reject(new Error('the database went away')) }) };
        expect(await identity.claimInvitations(broken, wire(id), email, { logger: createLogger({}, { write: () => undefined }) })).toBe(0);
        expect(await identity.claimInvitations({}, wire(id), email)).toBe(0);
      });

      if (!tenants) {
        test('a first sign-in no invitation waits for makes no guest', async () => {
          expect((await signIn('walks-in@example.test', true)).guest).toBeUndefined();
          const id = await user('a-guest@example.test', { guest: true });
          const { token } = await service.issueSession(wire(id));
          expect((await asked(token)).guest).toBe(true);
          // The issuer keeps their permissions, so a task has those it recorded, as a guest.
          expect(await identity.identityTaskPrincipal(service)(wire(id), { subject: wire(id), permissions: ['a'] })).toEqual({ subject: wire(id), permissions: ['a'], guest: true });
          expect(await identity.identityTaskPrincipal(service)(wire(await user('no-guest@example.test')), { subject: null, permissions: ['a'] })).toBeNull();
        });
        return;
      }

      test("4: the membership check claims the request's tenant's, and asks once more", async () => {
        const email = 'fourth@example.test';
        const id = await user(email);
        await confirmed(id, email);
        const { token } = await service.issueSession(wire(id));
        expect(await refusal(asked(token, ONE))).toMatch(/^403 forbidden/u);
        const [here, there] = [await invite(email, await page(ONE)), await invite(email, await page(TWO), { tenant: TWO })];
        expect((await asked(token, ONE)).guest).toBe(true);
        expect([await accepted(here), await accepted(there)]).toEqual([[id], []]);
        expect(await membership(id, TWO)).toEqual([]);
        // An address that is not confirmed is refused as it was.
        const other = await user('fourth-unproven@example.test');
        const session = await service.issueSession(wire(other));
        const waiting = await invite('fourth-unproven@example.test', await page(ONE));
        expect(await refusal(asked(session.token, ONE))).toMatch(/^403 forbidden/u);
        expect(await accepted(waiting)).toEqual([]);
      });

      test('4: an external sign-in at a tenant that does not know them is let in by its invitation', async () => {
        const email = 'external-fourth@example.test';
        await signIn(email, true);
        expect(await refusal(signIn(email, true, TWO))).toMatch(/^403 forbidden/u);
        await invite(email, await page(TWO), { tenant: TWO });
        expect(await refusal(signIn(email, false, TWO))).toMatch(/^403 forbidden/u);
        expect((await signIn(email, true, TWO)).guest).toBe(true);
      });

      test('a membership that ended is not brought back, and one that stands is kept', async () => {
        const email = 'ended@example.test';
        const id = await user(email);
        await confirmed(id, email);
        await member(id, ONE, { revoked: true });
        await member(id, TWO);
        const target = await page(ONE);
        const [ended, stands] = [await invite(email, target), await invite(email, await page(TWO), { tenant: TWO })];
        const { token } = await service.issueSession(wire(id));
        expect([await accepted(ended), await accepted(stands)]).toEqual([[], [id]]);
        expect(await pageOf(target)).toMatchObject({ read: [], comment: [], edit: [] });
        expect(await refusal(asked(token, ONE))).toMatch(/^403 forbidden/u);
        expect(await membership(id, TWO)).toEqual([false]);
        expect((await asked(token, TWO)).guest).toBeUndefined();
      });

      test('a guest of one tenant is a full member of another, by every credential and in every later look', async () => {
        const id = await user('both@example.test');
        await member(id, ONE, { guest: true });
        await member(id, TWO);
        const { token } = await service.issueSession(wire(id));
        const guestIn = async (ask: () => Promise<any>) => [
          Boolean((await withTenant(createTestTenantContext(ONE), ask)).guest),
          Boolean((await withTenant(createTestTenantContext(TWO), ask)).guest),
        ];
        const key = identity.newApiKey();
        await at.store.createApiKey({ userId: wire(id), name: 'key', tokenHash: identity.hashToken(key), permissions: null, createdAt: NOW, expiresAt: new Date(FUTURE) });
        expect(await guestIn(() => service.authenticateToken(token, 'bearer'))).toEqual([true, false]);
        expect(await guestIn(() => service.authenticateToken(key, 'bearer'))).toEqual([true, false]);
        expect(await guestIn(async () => identity.principalOf(await service.authenticateToken(token, 'bearer')))).toEqual([true, false]);
        // The external table is there, so what a later look answers is asked of a store without it.
        const { externalIdentity: _, ...descriptor } = descriptorOf(DB[db]);
        const later = { store: new identity.SqlIdentityStore((at.store as any).runner, descriptor) };
        expect(await guestIn(() => identity.identityTaskPrincipal(later)(wire(id)))).toEqual([true, false]);
        expect(await guestIn(() => identity.identityImportPerson(later)({ subject: wire(id), permissions: [] }))).toEqual([true, false]);
        expect(await guestIn(() => identity.identityEventSubscriberPrincipal(later)({ subject: wire(id), kind: 'user' }))).toEqual([true, false]);
        // An event's subscriber who left is refused nothing there, and sees no more than a guest.
        await at.sql(`UPDATE member SET revoked_at = '${PAST}' WHERE user_id = '${id}' AND tenant_id = '${TWO}'`);
        expect(await guestIn(() => identity.identityEventSubscriberPrincipal(later)({ subject: wire(id), kind: 'user' }))).toEqual([true, true]);
      });
    });
  }
}
