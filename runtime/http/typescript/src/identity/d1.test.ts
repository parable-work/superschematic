import { describe, expect, test } from 'bun:test';
import { D1_NO_TRANSACTIONS } from '../orm-sqlite';
import {
  d1IdentityStore,
  d1Runner,
  hashToken,
  isStoreError,
  type IdentityStoreErrorKind,
} from './index';
import { HOUR, MINUTE, at, descriptorJSON, descriptorWith, openMockD1, sqliteDDL } from './fixture.testing';

/*
Dedicated D1 identity store tests (D92, #670): verify that d1IdentityStore
never issues interactive BEGIN/COMMIT/ROLLBACK statements, rejects
interactive run(..., true) calls, rolls back partial writes atomically when a
statement inside a batch fails, and covers role proposals, non-UUID keys, and
OAuth grant/token revocation isolation on D1.
*/

const roleProposalDDL = `
CREATE TABLE "user_role_proposal" (
  "id" TEXT PRIMARY KEY DEFAULT (
    lower(hex(randomblob(4))) || '-' ||
    lower(hex(randomblob(2))) || '-4' ||
    substr(lower(hex(randomblob(2))), 2) || '-' ||
    substr('89ab', abs(random()) % 4 + 1, 1) ||
    substr(lower(hex(randomblob(2))), 2) || '-' ||
    lower(hex(randomblob(6)))
  ),
  "kind" TEXT NOT NULL,
  "status" TEXT NOT NULL,
  "role_id" TEXT NOT NULL REFERENCES "role"("id") ON DELETE CASCADE,
  "user_id" TEXT REFERENCES "user"("id") ON DELETE CASCADE,
  "role_name" TEXT,
  "permissions" TEXT,
  "proposed_by_id" TEXT NOT NULL REFERENCES "user"("id") ON DELETE CASCADE,
  "proposed_at" TEXT NOT NULL,
  "decided_by_id" TEXT REFERENCES "user"("id") ON DELETE SET NULL,
  "decided_at" TEXT
);
CREATE INDEX "idx_user_role_proposal_status" ON "user_role_proposal"("status");
`;

function descriptorWithRoleProposal(): string {
  return descriptorWith(d => {
    d.roleProposal = {
      table: 'user_role_proposal',
      columns: {
        id: 'id',
        kind: 'kind',
        status: 'status',
        role: 'role_id',
        user: 'user_id',
        roleName: 'role_name',
        permissions: 'permissions',
        proposedBy: 'proposed_by_id',
        proposedAt: 'proposed_at',
        decidedBy: 'decided_by_id',
        decidedAt: 'decided_at',
      },
    };
  });
}

async function rejection(promise: Promise<unknown>): Promise<unknown> {
  try {
    await promise;
  } catch (error) {
    return error;
  }
  throw new Error('the promise resolved');
}

async function expectKind(promise: Promise<unknown>, kind: IdentityStoreErrorKind): Promise<void> {
  const error = await rejection(promise);
  if (!isStoreError(error, kind)) throw new Error(`want a ${kind} refusal, got ${String(error)}`);
}

describe('d1IdentityStore', () => {
  test('d1Runner refuses interactive run(..., true) calls with D1_NO_TRANSACTIONS', async () => {
    const mock = openMockD1(sqliteDDL);
    try {
      const runner = d1Runner(mock.db);
      const err = await rejection(
        runner.run(function* () {
          return 1;
        }, true)
      );
      expect(String(err)).toContain(D1_NO_TRANSACTIONS);
    } finally {
      mock.close();
    }
  });

  test('failed statement in a D1 batch rolls back earlier writes atomically', async () => {
    let failCredential = true;
    const mock = openMockD1(sqliteDDL, {
      failOn: sql => (failCredential && sql.startsWith('INSERT INTO "user_credential"') ? new Error('injected credential failure') : undefined),
    });
    try {
      const store = d1IdentityStore(mock.db, descriptorJSON);
      const err = await rejection(
        store.createUser({
          login: 'alice@example.com',
          name: 'Alice',
          passwordHash: 'h',
          at: at(),
          roles: ['member'],
          first: { role: 'admin', permissions: ['identity'] },
        })
      );
      expect(String(err)).toContain('injected credential failure');
      // User, credential, role and grant tables must all remain empty.
      expect(mock.raw.query('SELECT * FROM "user"').all()).toEqual([]);
      expect(mock.raw.query('SELECT * FROM "user_credential"').all()).toEqual([]);
      expect(mock.raw.query('SELECT * FROM "role"').all()).toEqual([]);
      expect(mock.raw.query('SELECT * FROM "user_role_grant"').all()).toEqual([]);

      // Once the failure clears, the same registration succeeds cleanly.
      failCredential = false;
      const created = await store.createUser({
        login: 'alice@example.com',
        name: 'Alice',
        passwordHash: 'h',
        at: at(),
        roles: ['member'],
        first: { role: 'admin', permissions: ['identity'] },
      });
      expect(created.pending).toBe(false);
      expect(created.roles.map(r => r.name)).toEqual(['admin', 'member']);
    } finally {
      mock.close();
    }
  });

  test('duplicate login with roles and first-user option leaves no stray roles or grants', async () => {
    const mock = openMockD1(sqliteDDL);
    try {
      const store = d1IdentityStore(mock.db, descriptorJSON);
      const alice = await store.createUser({ login: 'alice@example.com', name: 'Alice', passwordHash: 'h1', at: at() });
      expect(alice.roles).toEqual([]);

      // Even though user_role_grant is empty, duplicate login must not create the first-user role.
      await expectKind(
        store.createUser({
          login: 'ALICE@example.com',
          name: 'Duplicate',
          passwordHash: 'h2',
          at: at(MINUTE),
          roles: ['member'],
          first: { role: 'admin', permissions: ['identity'] },
        }),
        'login_taken'
      );
      expect(mock.raw.query('SELECT * FROM "role"').all()).toEqual([]);
      expect(mock.raw.query('SELECT * FROM "user_role_grant"').all()).toEqual([]);
      expect((await store.findLogin('alice@example.com')).passwordHash).toBe('h1');
    } finally {
      mock.close();
    }
  });

  test('non-UUID integer user keys create atomically and reject duplicate logins without partial writes', async () => {
    const intUserDDL = sqliteDDL
      .replace(/"id" TEXT DEFAULT \([^)]+\) NOT NULL,\s*"email"/u, '"id" INTEGER PRIMARY KEY AUTOINCREMENT, "email"')
      .replace(/PRIMARY KEY \("id"\)\s*\);\s*CREATE UNIQUE INDEX "user_email_key"/u, '); CREATE UNIQUE INDEX "user_email_key"')
      .replace(/FOREIGN KEY \("user_id"\) REFERENCES "user" \("id"\) ON DELETE CASCADE/gu, 'FOREIGN KEY ("user_id") REFERENCES "user" ("id") ON DELETE CASCADE');
    const intDDL = `
      CREATE TABLE "user" (
        "id" INTEGER PRIMARY KEY AUTOINCREMENT,
        "email" TEXT COLLATE NOCASE NOT NULL,
        "display_name" TEXT NOT NULL
      );
      CREATE UNIQUE INDEX "user_email_key" ON "user" ("email");
      CREATE TABLE "user_credential" (
        "id" TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
        "user_id" INTEGER NOT NULL UNIQUE REFERENCES "user"("id") ON DELETE CASCADE,
        "password_hash" TEXT NOT NULL,
        "password_changed_at" TEXT NOT NULL,
        "disabled_at" TEXT,
        "pending_at" TEXT
      );
      CREATE TABLE "session" (
        "id" TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
        "user_id" INTEGER NOT NULL REFERENCES "user"("id") ON DELETE CASCADE,
        "token_hash" TEXT NOT NULL UNIQUE,
        "created_at" TEXT NOT NULL,
        "expires_at" TEXT NOT NULL,
        "last_seen_at" TEXT,
        "revoked_at" TEXT
      );
      CREATE TABLE "role" (
        "id" TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(4))) || '-' || lower(hex(randomblob(2))) || '-4' || substr(lower(hex(randomblob(2))), 2) || '-a' || substr(lower(hex(randomblob(2))), 2) || '-' || lower(hex(randomblob(6)))),
        "name" TEXT NOT NULL UNIQUE,
        "permissions" TEXT DEFAULT '[]' NOT NULL
      );
      CREATE TABLE "user_role_grant" (
        "id" TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
        "user_id" INTEGER NOT NULL REFERENCES "user"("id") ON DELETE CASCADE,
        "role_id" TEXT NOT NULL REFERENCES "role"("id") ON DELETE CASCADE,
        "granted_at" TEXT NOT NULL,
        UNIQUE("user_id", "role_id")
      );
    `;
    void intUserDDL;
    const mock = openMockD1(intDDL);
    try {
      const desc = descriptorWith(d => {
        d.user.keyScalar = 'int64';
        delete d.apiKey;
        delete d.oauth;
      });
      const store = d1IdentityStore(mock.db, desc);
      const first = await store.createUser({
        login: 'ada@example.com',
        name: 'Ada',
        passwordHash: 'h1',
        at: at(),
        pending: true,
        roles: ['member'],
        first: { role: 'admin', permissions: ['identity'] },
      });
      expect(first.id).toBe('1');
      expect(first.pending).toBe(false);
      expect(first.roles.map(r => r.name)).toEqual(['admin', 'member']);

      await expectKind(store.createUser({ login: 'ADA@example.com', name: 'Again', passwordHash: 'h2', at: at(MINUTE), roles: ['extra'] }), 'login_taken');
      expect((await store.listRoles()).map(r => r.name)).toEqual(['admin', 'member']);

      const second = await store.createUser({
        login: 'bob@example.com',
        name: 'Bob',
        passwordHash: 'h3',
        at: at(2 * MINUTE),
        pending: true,
        roles: ['member'],
        first: { role: 'admin', permissions: ['identity'] },
      });
      expect(second.id).toBe('2');
      expect(second.pending).toBe(true);
      expect(second.roles.map(r => r.name)).toEqual(['member']);
    } finally {
      mock.close();
    }
  });

  test('role proposals on D1 enforce self-approval, conflicts, replay, stale targets, and trigger atomicity', async () => {
    const mock = openMockD1(`${sqliteDDL}\n${roleProposalDDL}`);
    try {
      mock.raw.exec(`
        CREATE TABLE "grant_events" ("id" INTEGER PRIMARY KEY AUTOINCREMENT, "user_id" TEXT NOT NULL, "role_id" TEXT NOT NULL);
        CREATE TRIGGER "trg_grant_event" AFTER INSERT ON "user_role_grant"
        BEGIN
          INSERT INTO "grant_events" ("user_id", "role_id") VALUES (NEW."user_id", NEW."role_id");
        END;
      `);
      const store = d1IdentityStore(mock.db, descriptorWithRoleProposal());
      const proposer = await store.createUser({ login: 'proposer@example.com', name: 'Proposer', passwordHash: 'h', at: at() });
      const reviewer = await store.createUser({ login: 'reviewer@example.com', name: 'Reviewer', passwordHash: 'h', at: at() });
      const target = await store.createUser({ login: 'target@example.com', name: 'Target', passwordHash: 'h', at: at() });
      const editor = await store.createRole('editor', ['docs.read']);
      const viewer = await store.createRole('viewer', ['docs.read']);

      // Conflict at proposal creation.
      await expectKind(
        store.createRoleProposal({ kind: 'updateRole', roleId: editor.id, roleName: 'viewer', permissions: [], proposedBy: proposer.id, proposedAt: at() }),
        'role_name_taken'
      );

      // Propose valid edit, then create conflict before approval.
      const edit = await store.createRoleProposal({
        kind: 'updateRole',
        roleId: editor.id,
        roleName: 'senior-editor',
        permissions: ['docs.read', 'docs.write'],
        proposedBy: proposer.id,
        proposedAt: at(MINUTE),
      });
      await expectKind(store.approveRoleProposal(edit.id, proposer.id, at(2 * MINUTE)), 'self_approval');
      expect((await store.getRole(editor.id)).name).toBe('editor');

      // Conflict introduced after proposal creation refuses approval without mutating proposal or role.
      await store.updateRole(viewer.id, 'senior-editor', ['docs.read']);
      await expectKind(store.approveRoleProposal(edit.id, reviewer.id, at(2 * MINUTE)), 'role_name_taken');
      expect((await store.listRoleProposals('pending')).map(p => p.id)).toEqual([edit.id]);
      await store.updateRole(viewer.id, 'viewer', ['docs.read']);

      // Now approval succeeds atomically, and replay fails.
      const approved = await store.approveRoleProposal(edit.id, reviewer.id, at(3 * MINUTE));
      expect(approved.status).toBe('approved');
      expect(approved.decidedBy).toBe(reviewer.id);
      expect(await store.getRole(editor.id)).toEqual({ id: editor.id, name: 'senior-editor', permissions: ['docs.read', 'docs.write'] });
      await expectKind(store.approveRoleProposal(edit.id, reviewer.id, at(4 * MINUTE)), 'not_pending');
      await expectKind(store.denyRoleProposal(edit.id, reviewer.id, at(4 * MINUTE)), 'not_pending');

      // Propose grant: trigger fires only on approval.
      const grantProp = await store.createRoleProposal({
        kind: 'grantRole',
        roleId: editor.id,
        userId: target.id,
        proposedBy: proposer.id,
        proposedAt: at(5 * MINUTE),
      });
      expect((mock.raw.query('SELECT COUNT(*) AS n FROM "grant_events"').get() as { n: number }).n).toBe(0);
      await expectKind(store.approveRoleProposal(grantProp.id, proposer.id, at(6 * MINUTE)), 'self_approval');
      expect((mock.raw.query('SELECT COUNT(*) AS n FROM "grant_events"').get() as { n: number }).n).toBe(0);

      const approvedGrant = await store.approveRoleProposal(grantProp.id, reviewer.id, at(7 * MINUTE));
      expect(approvedGrant.status).toBe('approved');
      expect((await store.userRoles(target.id)).map(r => r.id)).toEqual([editor.id]);
      expect((mock.raw.query('SELECT COUNT(*) AS n FROM "grant_events"').get() as { n: number }).n).toBe(1);

      // Deny works once and refuses replay.
      const toDeny = await store.createRoleProposal({
        kind: 'grantRole',
        roleId: viewer.id,
        userId: target.id,
        proposedBy: proposer.id,
        proposedAt: at(8 * MINUTE),
      });
      const denied = await store.denyRoleProposal(toDeny.id, reviewer.id, at(9 * MINUTE));
      expect(denied.status).toBe('denied');
      await expectKind(store.denyRoleProposal(toDeny.id, reviewer.id, at(10 * MINUTE)), 'not_pending');
      expect((mock.raw.query('SELECT COUNT(*) AS n FROM "grant_events"').get() as { n: number }).n).toBe(1);
    } finally {
      mock.close();
    }
  });

  test('OAuth grant revocation on D1 never revokes another user tokens and approveRequest rejects races/expired atomically', async () => {
    const mock = openMockD1(sqliteDDL);
    try {
      const store = d1IdentityStore(mock.db, descriptorJSON);
      const oauth = store.oauth()!;
      const alice = await store.createUser({ login: 'alice@example.com', name: 'Alice', passwordHash: 'h', at: at() });
      const bob = await store.createUser({ login: 'bob@example.com', name: 'Bob', passwordHash: 'h', at: at() });
      const client = await oauth.registerClient({
        clientId: 'cli-1',
        kind: 'registered',
        name: 'CLI',
        uri: null,
        redirectUris: ['http://127.0.0.1/cb'],
        at: at(),
        freshUntil: null,
      });
      const req = await oauth.createRequest({
        clientId: client.id,
        redirectUri: 'http://127.0.0.1/cb',
        codeChallenge: 'c'.repeat(43),
        state: 's1',
        scope: 'notes.read',
        resource: 'https://api.example.com/mcp',
        nonce: 'n1',
        createdAt: at(),
        expiresAt: at(5 * MINUTE),
      });
      // Expired approval writes no grant.
      await expectKind(
        oauth.approveRequest(
          req.id,
          { userId: bob.id, permissions: ['notes.read'], createdAt: at(6 * MINUTE), grantExpiresAt: at(HOUR), codeHash: hashToken('code-expired'), codeExpiresAt: at(7 * MINUTE) },
          at(6 * MINUTE)
        ),
        'not_found'
      );
      expect(mock.raw.query('SELECT * FROM "oauth_grant"').all()).toEqual([]);

      // Valid approval creates grant and code atomically; second approval is refused with no stray grant.
      const grant = await oauth.approveRequest(
        req.id,
        { userId: bob.id, permissions: ['notes.read'], createdAt: at(MINUTE), grantExpiresAt: at(HOUR), codeHash: hashToken('code-1'), codeExpiresAt: at(2 * MINUTE) },
        at(MINUTE)
      );
      await expectKind(
        oauth.approveRequest(
          req.id,
          { userId: bob.id, permissions: ['notes.read'], createdAt: at(MINUTE), grantExpiresAt: at(HOUR), codeHash: hashToken('code-2'), codeExpiresAt: at(2 * MINUTE) },
          at(MINUTE)
        ),
        'not_found'
      );
      expect(mock.raw.query('SELECT * FROM "oauth_grant"').all()).toHaveLength(1);

      await oauth.createTokens(grant.id, [
        { kind: 'access', tokenHash: hashToken('oat-1'), createdAt: at(MINUTE), expiresAt: at(HOUR) },
        { kind: 'refresh', tokenHash: hashToken('ort-1'), createdAt: at(MINUTE), expiresAt: at(2 * HOUR) },
      ]);

      // Alice attempting to revoke Bob's grant must fail not_found and leave Bob's tokens live!
      await expectKind(oauth.revokeGrant(grant.id, at(2 * MINUTE), alice.id), 'not_found');
      expect((await oauth.findToken(hashToken('oat-1'))).token.revokedAt).toBeNull();
      expect((await oauth.findToken(hashToken('ort-1'))).token.revokedAt).toBeNull();

      // Disabling Bob revokes his grant and both tokens in one batch.
      await store.setDisabled(bob.id, true, at(3 * MINUTE));
      expect((await oauth.getGrant(grant.id)).revokedAt).toEqual(at(3 * MINUTE));
      expect((await oauth.findToken(hashToken('oat-1'))).token.revokedAt).toEqual(at(3 * MINUTE));
      expect((await oauth.findToken(hashToken('ort-1'))).token.revokedAt).toEqual(at(3 * MINUTE));
    } finally {
      mock.close();
    }
  });
});
