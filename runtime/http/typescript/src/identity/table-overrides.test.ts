import { afterEach, describe, expect, test } from 'bun:test';
import { hashToken, type SqlIdentityStore } from './index';
import { HOUR, MINUTE, at, databaseKinds, descriptorWith, postgresDDL, sqliteDDL, type TestDatabase } from './fixture.testing';

/*
The API key, OAuth and role proposal tables under the names the User
trait's apiKey, oauthClient, oauthGrant, oauthCode and oauthToken options
and the UserRole trait's proposal give them (#661): the store reads and
writes them by the descriptor's names, on every database the store tests
run on. The fixture's names are renamed away, so a statement that still
uses one fails.
*/

const sqliteProposalDDL = `
CREATE TABLE user_role_proposal (
  id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(4))) || '-' || lower(hex(randomblob(2))) || '-4' || substr(lower(hex(randomblob(2))), 2) || '-' || substr('89ab', abs(random()) % 4 + 1, 1) || substr(lower(hex(randomblob(2))), 2) || '-' || lower(hex(randomblob(6)))),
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
`;

const postgresProposalDDL = `
CREATE TABLE user_role_proposal (
  id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  kind TEXT NOT NULL,
  status TEXT NOT NULL,
  role_id UUID NOT NULL REFERENCES role(id) ON DELETE CASCADE,
  user_id UUID REFERENCES "user"(id) ON DELETE CASCADE,
  role_name TEXT,
  permissions TEXT[],
  proposed_by_id UUID NOT NULL REFERENCES "user"(id) ON DELETE CASCADE,
  proposed_at TIMESTAMPTZ NOT NULL,
  decided_by_id UUID REFERENCES "user"(id) ON DELETE SET NULL,
  decided_at TIMESTAMPTZ
);
`;

const renameDDL = `
ALTER TABLE "user_api_key" RENAME TO "auth_api_keys";
ALTER TABLE "auth_api_keys" RENAME COLUMN "user_id" TO "account_id";
ALTER TABLE "auth_api_keys" RENAME COLUMN "token_hash" TO "key_hash";
ALTER TABLE "oauth_client" RENAME TO "auth_oauth_clients";
ALTER TABLE "auth_oauth_clients" RENAME COLUMN "client_id" TO "client_key";
ALTER TABLE "oauth_grant" RENAME TO "auth_oauth_grants";
ALTER TABLE "auth_oauth_grants" RENAME COLUMN "client_id" TO "client_ref";
ALTER TABLE "auth_oauth_grants" RENAME COLUMN "revoked_at" TO "withdrawn_at";
ALTER TABLE "oauth_code" RENAME TO "auth_oauth_codes";
ALTER TABLE "auth_oauth_codes" RENAME COLUMN "code_hash" TO "code_digest";
ALTER TABLE "oauth_token" RENAME TO "auth_oauth_tokens";
ALTER TABLE "auth_oauth_tokens" RENAME COLUMN "grant_id" TO "grant_ref";
ALTER TABLE "user_role_proposal" RENAME TO "auth_role_proposals";
ALTER TABLE "auth_role_proposals" RENAME COLUMN "proposed_by_id" TO "proposer_id";
`;

const renamedDescriptor = descriptorWith(d => {
  d.apiKey.table = 'auth_api_keys';
  d.apiKey.columns.user = 'account_id';
  d.apiKey.columns.tokenHash = 'key_hash';
  d.oauth.client.table = 'auth_oauth_clients';
  d.oauth.client.columns.clientId = 'client_key';
  d.oauth.grant.table = 'auth_oauth_grants';
  d.oauth.grant.columns.client = 'client_ref';
  d.oauth.grant.columns.revokedAt = 'withdrawn_at';
  d.oauth.code.table = 'auth_oauth_codes';
  d.oauth.code.columns.codeHash = 'code_digest';
  d.oauth.token.table = 'auth_oauth_tokens';
  d.oauth.token.columns.grant = 'grant_ref';
  d.roleProposal = {
    table: 'auth_role_proposals',
    columns: {
      id: 'id',
      kind: 'kind',
      status: 'status',
      role: 'role_id',
      user: 'user_id',
      roleName: 'role_name',
      permissions: 'permissions',
      proposedBy: 'proposer_id',
      proposedAt: 'proposed_at',
      decidedBy: 'decided_by_id',
      decidedAt: 'decided_at',
    },
  };
});

const hashOf = (n: number) => hashToken(`token-${n}`);

const open: TestDatabase[] = [];
afterEach(async () => {
  while (open.length > 0) await open.pop()!.close();
});

for (const kind of databaseKinds) {
  describe(`renamed identity tables on ${kind.name} (#661)`, () => {
    test('API keys, the OAuth flow and role proposals use the descriptor names', async () => {
      // SQLite rewrites the references to a renamed table only with
      // foreign keys on.
      const base = kind.name === 'postgres' ? postgresDDL + postgresProposalDDL : 'PRAGMA foreign_keys = ON;\n' + sqliteDDL + sqliteProposalDDL;
      const db = await kind.open(base + renameDDL);
      open.push(db);
      const store: SqlIdentityStore = db.store(renamedDescriptor);
      const alice = await store.createUser({ login: 'alice@example.com', name: 'Alice', passwordHash: 'h', at: at() });
      const bob = await store.createUser({ login: 'bob@example.com', name: 'Bob', passwordHash: 'h', at: at() });

      // API keys.
      const key = await store.createApiKey({
        userId: alice.id,
        name: 'ci',
        tokenHash: hashOf(1),
        tokenHint: 'abcd',
        permissions: ['notes.read'],
        createdAt: at(),
        expiresAt: at(HOUR),
      });
      expect((await store.findApiKey(hashOf(1))).user.id).toBe(alice.id);
      await store.touchApiKey(key.id, at(MINUTE), at());
      expect((await store.listApiKeys(alice.id)).map(k => k.id)).toEqual([key.id]);
      await store.rotateApiKey(alice.id, key.id, hashOf(2), 'efgh', at(2 * MINUTE));
      expect((await store.findApiKey(hashOf(2))).apiKey.id).toBe(key.id);

      // The OAuth flow: a client, a request, its approval into a grant and
      // a code, the code's redemption, and the grant's tokens.
      const oauth = store.oauth()!;
      const client = await oauth.registerClient({
        clientId: 'dcr_test_client',
        kind: 'registered',
        name: 'Claude',
        uri: null,
        redirectUris: ['https://claude.ai/callback'],
        at: at(),
        freshUntil: null,
      });
      expect((await oauth.findClient('dcr_test_client')).id).toBe(client.id);
      const request = await oauth.createRequest({
        clientId: client.id,
        redirectUri: 'https://claude.ai/callback',
        codeChallenge: 'challenge',
        state: null,
        scope: null,
        resource: 'https://app.example.com/api/mcp',
        nonce: 'nonce',
        createdAt: at(),
        expiresAt: at(10 * MINUTE),
      });
      const grant = await oauth.approveRequest(
        request.id,
        { userId: alice.id, permissions: null, createdAt: at(MINUTE), grantExpiresAt: at(HOUR), codeHash: hashOf(3), codeExpiresAt: at(2 * MINUTE) },
        at(MINUTE),
      );
      expect((await oauth.findCode(hashOf(3))).id).toBe(request.id);
      expect((await oauth.redeemCode(hashOf(3), at(MINUTE))).replay).toBe(false);
      await oauth.createTokens(grant.id, [{ kind: 'access', tokenHash: hashOf(4), createdAt: at(MINUTE), expiresAt: at(HOUR) }]);
      const token = await oauth.findToken(hashOf(4));
      expect(token.grant.id).toBe(grant.id);
      await oauth.touchGrant(grant.id, at(2 * MINUTE), at(MINUTE));
      expect((await oauth.listGrants(alice.id, at(2 * MINUTE))).map(g => g.grant.id)).toEqual([grant.id]);

      // Role proposals.
      const role = await store.createRole('editor', ['notes.read']);
      const proposal = await store.createRoleProposal!({ kind: 'grantRole', roleId: role.id, userId: alice.id, proposedBy: alice.id, proposedAt: at(MINUTE) });
      expect((await store.listRoleProposals!('pending')).map(p => p.proposedBy)).toEqual([alice.id]);
      expect((await store.approveRoleProposal!(proposal.id, bob.id, at(2 * MINUTE))).status).toBe('approved');
      expect((await store.userRoles(alice.id)).map(r => r.name)).toEqual(['editor']);

      // Disabling the user revokes the key and the grant.
      await store.setDisabled(alice.id, true, at(5 * MINUTE));
      expect((await store.findApiKey(hashOf(2))).apiKey.revokedAt).not.toBeNull();
      expect((await oauth.getGrant(grant.id)).revokedAt).not.toBeNull();
    });
  });
}
