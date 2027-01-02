import { Database } from 'bun:sqlite';
import { describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { Hono } from 'hono';
import { at, databaseKinds, postgresDDL } from './fixture.testing';
import {
  IdentityDescriptorError,
  IdentityService,
  bunSqlite,
  hashPassword,
  isStoreError,
  mountIdentityRoutes,
  parseIdentityDescriptor,
  sqliteIdentityStore,
  type IdentityStore,
} from './index.js';

const fixtureDir = new URL('../../../testdata/identity/', import.meta.url);
const baseSqliteDDL = readFileSync(fileURLToPath(new URL('sqlite/create.sql', fixtureDir)), 'utf8');
const baseDescriptor = JSON.parse(readFileSync(fileURLToPath(new URL('fixture-user-model-db.json', fixtureDir)), 'utf8')) as Record<string, unknown>;

const roleProposalDDL = `
CREATE TABLE user_role_proposal (
  id TEXT PRIMARY KEY DEFAULT (
    lower(hex(randomblob(4))) || '-' ||
    lower(hex(randomblob(2))) || '-4' ||
    substr(lower(hex(randomblob(2))), 2) || '-' ||
    substr('89ab', abs(random()) % 4 + 1, 1) ||
    substr(lower(hex(randomblob(2))), 2) || '-' ||
    lower(hex(randomblob(6)))
  ),
  kind TEXT NOT NULL,
  status TEXT NOT NULL,
  role_id TEXT NOT NULL REFERENCES role(id) ON DELETE CASCADE,
  user_id TEXT REFERENCES "user"(id) ON DELETE CASCADE,
  role_name TEXT,
  permissions TEXT,
  proposed_by_id TEXT NOT NULL REFERENCES "user"(id) ON DELETE CASCADE,
  proposed_at TEXT NOT NULL,
  decided_by_id TEXT REFERENCES "user"(id) ON DELETE SET NULL,
  decided_at TEXT
);
CREATE INDEX idx_user_role_proposal_status ON user_role_proposal(status);
`;

function descriptorWithRoleProposal(): Record<string, unknown> {
  return {
    ...structuredClone(baseDescriptor),
    roleProposal: {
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
    },
  };
}

function openReviewDb(): { db: Database; store: IdentityStore } {
  const db = new Database(':memory:');
  db.exec('PRAGMA foreign_keys = ON');
  db.exec(baseSqliteDDL);
  db.exec(roleProposalDDL);
  const store = sqliteIdentityStore(bunSqlite(db), descriptorWithRoleProposal());
  return { db, store };
}

for (const kind of databaseKinds) {
  test(`racing reviewers decide one proposal and preserve permission order on ${kind.name}`, async () => {
    const ddl = kind.name === 'postgres'
      ? postgresDDL + `
        CREATE TABLE user_role_proposal (
          id UUID PRIMARY KEY DEFAULT gen_random_uuid(), kind TEXT NOT NULL, status TEXT NOT NULL,
          role_id UUID NOT NULL REFERENCES role(id), user_id UUID REFERENCES "user"(id),
          role_name TEXT, permissions TEXT[], proposed_by_id UUID NOT NULL REFERENCES "user"(id),
          proposed_at TIMESTAMPTZ NOT NULL, decided_by_id UUID REFERENCES "user"(id), decided_at TIMESTAMPTZ
        );`
      : baseSqliteDDL + roleProposalDDL;
    const db = await kind.open(ddl);
    try {
      const store = db.store(JSON.stringify(descriptorWithRoleProposal()));
      const proposer = await store.createUser({ login: 'ada@example.com', name: 'Ada', passwordHash: 'h', at: at() });
      const reviewer = await store.createUser({ login: 'bob@example.com', name: 'Bob', passwordHash: 'h', at: at() });
      const role = await store.createRole('reader', ['read']);
      const permissions = ['write', 'read'];
      const proposal = await store.createRoleProposal({
        kind: 'updateRole', roleId: role.id, roleName: 'writer', permissions, proposedBy: proposer.id, proposedAt: at(),
      });
      const approve = () => store.approveRoleProposal(proposal.id, reviewer.id, at(1000));
      const results = await Promise.allSettled([approve(), approve()]);
      expect(results.filter(r => r.status === 'fulfilled')).toHaveLength(1);
      for (const result of results) {
        if (result.status === 'rejected') expect(isStoreError(result.reason, 'not_pending')).toBe(true);
      }
      expect(await store.getRole(role.id)).toEqual({ id: role.id, name: 'writer', permissions });
      const grant = await store.createRoleProposal({
        kind: 'grantRole', roleId: role.id, userId: reviewer.id, proposedBy: proposer.id, proposedAt: at(),
      });
      await store.approveRoleProposal(grant.id, reviewer.id, at(1000));
      expect((await store.userRoles(reviewer.id)).map(r => r.id)).toEqual([role.id]);
    } finally {
      await db.close();
    }
  });
}

describe('reviewed role edits (#625)', () => {
  test('descriptor parses roleProposal and refuses roleProposal without role', () => {
    const parsed = parseIdentityDescriptor(descriptorWithRoleProposal());
    expect(parsed.roleProposal?.table).toBe('user_role_proposal');

    const bad = descriptorWithRoleProposal();
    delete bad.role;
    delete bad.roleGrant;
    expect(() => parseIdentityDescriptor(bad)).toThrow(IdentityDescriptorError);
  });

  test('store applies role edits and grants atomically on approval and fires grant trigger', async () => {
    const { db, store } = openReviewDb();
    try {
      db.exec(`
        CREATE TABLE grant_events (id INTEGER PRIMARY KEY AUTOINCREMENT, user_id TEXT NOT NULL, role_id TEXT NOT NULL);
        CREATE TRIGGER trg_grant_event AFTER INSERT ON user_role_grant
        BEGIN
          INSERT INTO grant_events (user_id, role_id) VALUES (NEW.user_id, NEW.role_id);
        END;
      `);
      expect(store.hasRoleProposals?.()).toBe(true);
      const t0 = new Date('2026-06-01T10:00:00.000Z');
      const proposer = await store.createUser({ login: 'proposer@example.com', name: 'Proposer', passwordHash: 'h', at: t0 });
      const reviewer = await store.createUser({ login: 'reviewer@example.com', name: 'Reviewer', passwordHash: 'h', at: t0 });
      const target = await store.createUser({ login: 'target@example.com', name: 'Target', passwordHash: 'h', at: t0 });
      const role = await store.createRole('editor', ['docs.read']);

      // Propose edit -> pending, role unchanged.
      const edit = await store.createRoleProposal!({
        kind: 'updateRole',
        roleId: role.id,
        roleName: 'senior-editor',
        permissions: ['docs.read', 'docs.write'],
        proposedBy: proposer.id,
        proposedAt: new Date(t0.getTime() + 60_000),
      });
      expect(edit.status).toBe('pending');
      expect((await store.getRole(role.id)).name).toBe('editor');

      // Self-approval refused.
      let selfErr: unknown;
      try {
        await store.approveRoleProposal!(edit.id, proposer.id, new Date(t0.getTime() + 120_000));
      } catch (e) {
        selfErr = e;
      }
      expect(isStoreError(selfErr, 'self_approval')).toBe(true);

      // Reviewer approves edit.
      const approvedEdit = await store.approveRoleProposal!(edit.id, reviewer.id, new Date(t0.getTime() + 120_000));
      expect(approvedEdit.status).toBe('approved');
      expect(approvedEdit.decidedBy).toBe(reviewer.id);
      const updatedRole = await store.getRole(role.id);
      expect(updatedRole.name).toBe('senior-editor');
      expect(updatedRole.permissions).toEqual(['docs.read', 'docs.write']);

      // Re-approving refused not_pending.
      let replayErr: unknown;
      try {
        await store.approveRoleProposal!(edit.id, reviewer.id, new Date(t0.getTime() + 180_000));
      } catch (e) {
        replayErr = e;
      }
      expect(isStoreError(replayErr, 'not_pending')).toBe(true);

      // Propose grant -> trigger does NOT fire until approved.
      const grant = await store.createRoleProposal!({
        kind: 'grantRole',
        roleId: role.id,
        userId: target.id,
        proposedBy: proposer.id,
        proposedAt: new Date(t0.getTime() + 240_000),
      });
      expect((db.query('SELECT COUNT(*) AS n FROM grant_events').get() as { n: number }).n).toBe(0);

      const approvedGrant = await store.approveRoleProposal!(grant.id, reviewer.id, new Date(t0.getTime() + 300_000));
      expect(approvedGrant.status).toBe('approved');
      expect((await store.userRoles(target.id)).map(r => r.id)).toEqual([role.id]);
      expect((db.query('SELECT COUNT(*) AS n FROM grant_events').get() as { n: number }).n).toBe(1);
    } finally {
      db.close();
    }
  });

  test('Hono routes enforce review permission, self-approval 403, replay 409, and missing/stale 404', async () => {
    const { db, store } = openReviewDb();
    try {
      const now = new Date('2026-06-01T12:00:00.000Z');
      const argon2 = { memoryKiB: 64, iterations: 1, parallelism: 1 };
      const service = new IdentityService({
        store,
        now: () => now,
        config: { password: { argon2 } },
        roleReview: { permission: 'identity.roles.review' },
      });
      const app = new Hono();
      mountIdentityRoutes(app, service, { sessions: {}, administration: {} });

      const hash = await hashPassword('a long test password', argon2);
      const adminRole = await store.createRole('admin', ['identity', 'docs']);
      const reviewerRole = await store.createRole('reviewer', ['identity.roles.review']);
      const writerRole = await store.createRole('writer', ['identity.roles.write', 'docs']);
      const viewerRole = await store.createRole('viewer', ['docs.read']);

      const proposer = await store.createUser({ login: 'proposer@example.com', name: 'Proposer', passwordHash: hash, at: now });
      const reviewer = await store.createUser({ login: 'reviewer@example.com', name: 'Reviewer', passwordHash: hash, at: now });
      const writer = await store.createUser({ login: 'writer@example.com', name: 'Writer', passwordHash: hash, at: now });
      const member = await store.createUser({ login: 'member@example.com', name: 'Member', passwordHash: hash, at: now });
      await store.grantRole(proposer.id, adminRole.id, now);
      await store.grantRole(reviewer.id, reviewerRole.id, now);
      await store.grantRole(writer.id, writerRole.id, now);

      const login = async (email: string): Promise<string> => {
        const res = await app.request('/auth/login', {
          method: 'POST',
          headers: { 'content-type': 'application/json' },
          body: JSON.stringify({ login: email, password: 'a long test password' }),
        });
        expect(res.status).toBe(200);
        return ((await res.json()) as { data: { token: string } }).data.token;
      };
      const proposerTok = await login('proposer@example.com');
      const reviewerTok = await login('reviewer@example.com');
      const writerTok = await login('writer@example.com');

      // PUT /auth/admin/roles/{id} proposes an edit (preserving empty permissions[]).
      const editRes = await app.request(`/auth/admin/roles/${viewerRole.id}`, {
        method: 'PUT',
        headers: { authorization: `Bearer ${proposerTok}`, 'content-type': 'application/json' },
        body: JSON.stringify({ name: 'viewer-v2', permissions: [] }),
      });
      expect(editRes.status).toBe(200);
      const editProp = ((await editRes.json()) as { data: Record<string, unknown> }).data;
      expect(editProp.kind).toBe('updateRole');
      expect(editProp.status).toBe('pending');
      expect(editProp.permissions).toEqual([]);
      const editId = editProp.id as string;

      // Writer lacking review permission -> 403.
      expect((await app.request('/auth/admin/role-proposals', { headers: { authorization: `Bearer ${writerTok}` } })).status).toBe(403);
      expect(
        (await app.request(`/auth/admin/role-proposals/${editId}/approve`, { method: 'POST', headers: { authorization: `Bearer ${writerTok}` } }))
          .status
      ).toBe(403);

      // Proposer self-approval -> 403 forbidden.
      const selfRes = await app.request(`/auth/admin/role-proposals/${editId}/approve`, {
        method: 'POST',
        headers: { authorization: `Bearer ${proposerTok}` },
      });
      expect(selfRes.status).toBe(403);
      expect(((await selfRes.json()) as { code: string }).code).toBe('forbidden');

      // Invalid status query -> 400.
      expect(
        (await app.request('/auth/admin/role-proposals?status=bogus', { headers: { authorization: `Bearer ${reviewerTok}` } })).status
      ).toBe(400);

      // Reviewer lists and approves edit proposal -> 200; replay -> 409 not_pending.
      const listRes = await app.request('/auth/admin/role-proposals?status=pending', {
        headers: { authorization: `Bearer ${reviewerTok}` },
      });
      expect(listRes.status).toBe(200);
      expect(((await listRes.json()) as { data: unknown[] }).data).toHaveLength(1);

      const approveRes = await app.request(`/auth/admin/role-proposals/${editId}/approve`, {
        method: 'POST',
        headers: { authorization: `Bearer ${reviewerTok}` },
      });
      expect(approveRes.status).toBe(200);
      expect(((await approveRes.json()) as { data: { status: string } }).data.status).toBe('approved');

      const replayRes = await app.request(`/auth/admin/role-proposals/${editId}/approve`, {
        method: 'POST',
        headers: { authorization: `Bearer ${reviewerTok}` },
      });
      expect(replayRes.status).toBe(409);
      expect(((await replayRes.json()) as { code: string }).code).toBe('not_pending');

      // PUT /auth/admin/users/{id}/roles/{roleId} proposes grantRole (omits permissions).
      const grantRes = await app.request(`/auth/admin/users/${member.id}/roles/${viewerRole.id}`, {
        method: 'PUT',
        headers: { authorization: `Bearer ${proposerTok}` },
      });
      expect(grantRes.status).toBe(200);
      const grantProp = ((await grantRes.json()) as { data: Record<string, unknown> }).data;
      expect(grantProp.kind).toBe('grantRole');
      expect('permissions' in grantProp).toBe(false);
      const grantId = grantProp.id as string;

      // Reviewer denies -> 200; re-deny -> 409 not_pending.
      const denyRes = await app.request(`/auth/admin/role-proposals/${grantId}/deny`, {
        method: 'POST',
        headers: { authorization: `Bearer ${reviewerTok}` },
      });
      expect(denyRes.status).toBe(200);
      expect(((await denyRes.json()) as { data: { status: string } }).data.status).toBe('denied');

      const reDenyRes = await app.request(`/auth/admin/role-proposals/${grantId}/deny`, {
        method: 'POST',
        headers: { authorization: `Bearer ${reviewerTok}` },
      });
      expect(reDenyRes.status).toBe(409);
      expect(((await reDenyRes.json()) as { code: string }).code).toBe('not_pending');

      // Missing proposal -> 404.
      expect(
        (
          await app.request('/auth/admin/role-proposals/00000000-0000-4000-8000-000000000000/approve', {
            method: 'POST',
            headers: { authorization: `Bearer ${reviewerTok}` },
          })
        ).status
      ).toBe(404);

      // Stale proposal after target role deletion -> 404.
      const staleRes = await app.request(`/auth/admin/users/${member.id}/roles/${viewerRole.id}`, {
        method: 'PUT',
        headers: { authorization: `Bearer ${proposerTok}` },
      });
      const staleId = ((await staleRes.json()) as { data: { id: string } }).data.id;
      await store.deleteRole(viewerRole.id);
      expect(
        (await app.request(`/auth/admin/role-proposals/${staleId}/approve`, { method: 'POST', headers: { authorization: `Bearer ${reviewerTok}` } }))
          .status
      ).toBe(404);
    } finally {
      db.close();
    }
  });
});
