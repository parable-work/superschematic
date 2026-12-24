import { describe, expect, it } from 'bun:test';
import { Database } from 'bun:sqlite';
import { Hono } from 'hono';
import type { Authenticator, Principal } from './auth.js';
import { mountOperation } from './hono.js';
import { mountMcp } from './mcp.js';
import { InProcessMemoryStore } from './memorystore.js';
import {
  ModerationErrorCode,
  checkRestrictionHierarchy,
  createModeration,
  moderationAuthenticator,
  subscribeBanRevocations,
  type BanRevocationEvent,
} from './moderation.js';
import type { OperationSpec } from './operation.js';
import { NotFoundError } from './orm.js';
import { HttpProblem } from './problem.js';
import { tableRead, type TableOperation } from './table-routes.js';
import { uuidFromDb } from './uuid.js';

/** Minimal SQLite-backed ORM wrapper matching the shape read by moderation.ts and table-routes.ts. */
function makeSqliteModerationOrm(db: Database) {
  const execQuery = async (sql: string, values: readonly unknown[]) => {
    const trimmed = sql.trim().toUpperCase();
    if (trimmed.startsWith('SELECT')) {
      const stmt = db.query(sql);
      const rows = stmt.all(...(values as never[])) as Record<string, unknown>[];
      return { rows };
    }
    db.query(sql).run(...(values as never[]));
    return { rows: [] };
  };

  const makeOrm = (principal?: Principal) => {
    const orm: Record<string, unknown> = {
      __dialect: 'sqlite',
      asSystem: () => makeOrm(),
      as: (p: Principal) => makeOrm(p),
      withBehaviorCaller: () => makeOrm(principal),
      query: execQuery,
      transaction: async <T>(fn: (tx: unknown) => Promise<T>): Promise<T> => {
        db.exec('BEGIN');
        try {
          const out = await fn(makeOrm(principal));
          db.exec('COMMIT');
          return out;
        } catch (err) {
          db.exec('ROLLBACK');
          throw err;
        }
      },
      moderationReport: { def: { table: 'moderation_report', moderation: 'reports', key: 'id' } },
      moderationRestriction: { def: { table: 'moderation_restriction', moderation: 'restrictions', key: 'id' } },
      moderationDecision: { def: { table: 'moderation_decision', moderation: 'audit', key: 'id' } },
      platformEscalation: { def: { table: 'platform_escalation_queue', moderation: 'escalations', key: 'id' } },
      post: {
        def: {
          type: 'Post',
          table: 'post',
          key: 'id',
          moderationConfig: {
            reasons: ['spam', 'harassment', 'impersonation', 'illegal', 'other'],
            moderatorPermission: 'moderation.act',
            escalatePermission: 'moderation.escalate',
            ownerPermission: 'moderation.owner',
            tombstoneField: 'body',
            authorField: 'createdBy',
          },
        },
        findById: async (id: string) => {
          const row = db
            .query(
              'SELECT id, body, created_by, scope_id, private_to, moderation_removed_at, moderation_tombstone_reason, moderation_removed_by FROM post WHERE id = ?'
            )
            .get(id) as Record<string, unknown> | null;
          if (!row) return null;
          if (row.private_to && principal && row.private_to !== principal.subject) {
            return null;
          }
          return {
            id: row.id,
            body: row.body,
            createdBy: row.created_by,
            scopeId: row.scope_id,
            moderationRemovedAt: row.moderation_removed_at,
            moderationTombstoneReason: row.moderation_tombstone_reason,
            moderationRemovedBy: row.moderation_removed_by,
          };
        },
        findOne: async (where?: { id?: { eq?: string } }) => {
          const id = where?.id?.eq;
          if (!id) return null;
          const row = db
            .query(
              'SELECT id, body, created_by, scope_id, private_to, moderation_removed_at, moderation_tombstone_reason, moderation_removed_by FROM post WHERE id = ?'
            )
            .get(id) as Record<string, unknown> | null;
          if (!row) return null;
          if (row.private_to && principal && row.private_to !== principal.subject) return null;
          return {
            id: row.id,
            body: row.body,
            createdBy: row.created_by,
            scopeId: row.scope_id,
            moderationRemovedAt: row.moderation_removed_at,
            moderationTombstoneReason: row.moderation_tombstone_reason,
            moderationRemovedBy: row.moderation_removed_by,
          };
        },
        findMany: async (opts?: { where?: { id?: { eq?: string } } }) => {
          const id = opts?.where?.id?.eq;
          if (!id) return [];
          const row = db
            .query(
              'SELECT id, body, created_by, scope_id, private_to, moderation_removed_at, moderation_tombstone_reason, moderation_removed_by FROM post WHERE id = ?'
            )
            .get(id) as Record<string, unknown> | null;
          if (!row) return [];
          if (row.private_to && principal && row.private_to !== principal.subject) return [];
          return [
            {
              id: row.id,
              body: row.body,
              createdBy: row.created_by,
              scopeId: row.scope_id,
              moderationRemovedAt: row.moderation_removed_at,
              moderationTombstoneReason: row.moderation_tombstone_reason,
              moderationRemovedBy: row.moderation_removed_by,
            },
          ];
        },
      },
    };
    return orm;
  };
  return makeOrm();
}

function initModerationDb(): Database {
  const db = new Database(':memory:');
  db.exec(`
    CREATE TABLE post (
      id TEXT PRIMARY KEY,
      body TEXT NOT NULL,
      created_by TEXT NOT NULL,
      scope_id TEXT NOT NULL DEFAULT '',
      private_to TEXT,
      moderation_removed_at TEXT,
      moderation_tombstone_reason TEXT,
      moderation_removed_by TEXT
    );
    CREATE TABLE moderation_report (
      id TEXT PRIMARY KEY,
      scope_id TEXT NOT NULL DEFAULT '',
      target_type TEXT NOT NULL,
      target_id TEXT NOT NULL,
      target_author_id TEXT,
      reporter_id TEXT NOT NULL,
      reason TEXT NOT NULL,
      note TEXT,
      status TEXT NOT NULL DEFAULT 'open',
      created_at TEXT NOT NULL,
      resolved_at TEXT,
      resolved_by TEXT
    );
    CREATE UNIQUE INDEX uq_moderation_report_open_report
      ON moderation_report (scope_id, target_type, target_id, reporter_id)
      WHERE status = 'open';
    CREATE TABLE moderation_restriction (
      id TEXT PRIMARY KEY,
      scope_id TEXT NOT NULL DEFAULT '',
      principal_id TEXT NOT NULL,
      kind TEXT NOT NULL,
      sanitized_reason TEXT NOT NULL,
      internal_note TEXT,
      issued_by TEXT NOT NULL,
      starts_at TEXT NOT NULL,
      expires_at TEXT,
      revoked_at TEXT
    );
    CREATE TABLE moderation_decision (
      id TEXT PRIMARY KEY,
      scope_id TEXT NOT NULL DEFAULT '',
      decision_kind TEXT NOT NULL,
      actor_id TEXT NOT NULL,
      target_type TEXT NOT NULL,
      target_id TEXT NOT NULL,
      restricted_principal_id TEXT,
      sanitized_reason TEXT NOT NULL,
      internal_reason TEXT,
      report_ids TEXT NOT NULL,
      enforced_at TEXT NOT NULL
    );
    CREATE TABLE platform_escalation_queue (
      id TEXT PRIMARY KEY,
      report_ids TEXT NOT NULL,
      scope_id TEXT NOT NULL DEFAULT '',
      target_type TEXT NOT NULL,
      target_id TEXT NOT NULL,
      target_snapshot TEXT NOT NULL,
      escalated_by TEXT NOT NULL,
      reason TEXT NOT NULL,
      internal_note TEXT,
      state TEXT NOT NULL DEFAULT 'ready',
      attempts INTEGER NOT NULL DEFAULT 0
    );
  `);
  return db;
}

describe('moderation runtime and auth seam (#931)', () => {
  it('enforces bans and timeouts at the identity seam across REST, behavior ops, MCP, and agent actingFor', async () => {
    const db = initModerationDb();
    const orm = makeSqliteModerationOrm(db);
    let currentTime = Date.parse('2026-06-01T12:00:00.000Z');
    const now = () => new Date(currentTime);

    const store = new InProcessMemoryStore('test-store');
    const revocations: BanRevocationEvent[] = [];
    const sub = await subscribeBanRevocations(store, ev => {
      revocations.push(ev);
    });

    db.query('INSERT INTO post (id, body, created_by, scope_id) VALUES (?, ?, ?, ?)').run(
      'post-1',
      'hello world',
      'user-bad',
      'scope-a'
    );

    const mod = createModeration({
      orm,
      dialect: 'sqlite',
      memoryStore: store,
      now,
      permissionsOf: async id => {
        if (id === 'mod-2') return ['moderation.act'];
        if (id === 'owner-1') return ['moderation.act', 'moderation.owner'];
        return [];
      },
      notifier: {
        notify: async () => {
          throw new Error('SMS provider down');
        },
      },
    });

    const principals: Record<string, Principal> = {
      'tok-bad': { subject: 'user-bad', permissions: ['posts.read', 'posts.write'], claims: { scopeId: 'scope-a' } },
      'tok-agent-for-bad': {
        subject: 'agent-run-9',
        kind: 'agent',
        actingFor: { kind: 'user', subject: 'user-bad' },
        permissions: ['posts.read', 'posts.write'],
        claims: { scopeId: 'scope-a' },
      },
      'tok-mod': {
        subject: 'mod-1',
        permissions: ['posts.read', 'posts.write', 'moderation.act', 'moderation.escalate'],
        claims: { scopeId: 'scope-a' },
      },
    };

    const innerAuth: Authenticator = async ctx => {
      const token = ctx.bearerToken ?? '';
      return principals[token] ?? null;
    };

    const auth = moderationAuthenticator({ inner: innerAuth, orm, dialect: 'sqlite', now });

    const app = new Hono();
    const readPostSpec: OperationSpec = {
      name: 'getPost',
      namespace: 'posts',
      method: 'GET',
      path: '/api/posts/:id',
      auth: { required: true, public: false, permissions: ['posts.read'] },
      pathParams: [{ name: 'id', required: true }],
      queryParams: [],
      bodyParams: [],
    };
    const writePostSpec: OperationSpec = {
      name: 'createPost',
      namespace: 'posts',
      method: 'POST',
      path: '/api/posts',
      auth: { required: true, public: false, permissions: ['posts.write'] },
      pathParams: [],
      queryParams: [],
      bodyParams: [],
    };
    const behaviorOpSpec: OperationSpec = {
      name: 'commentsPost',
      namespace: 'posts',
      method: 'POST',
      path: '/api/post/:id/comments/post',
      auth: { required: true, public: false, permissions: ['posts.write'] },
      pathParams: [{ name: 'id', required: true }],
      queryParams: [],
      bodyParams: [],
    };
    const logoutSpec: OperationSpec = {
      name: 'logout',
      namespace: 'auth',
      method: 'POST',
      path: '/api/auth/logout',
      auth: { required: true, public: false, permissions: [] },
      pathParams: [],
      queryParams: [],
      bodyParams: [],
    };

    mountOperation(app, readPostSpec, async () => ({ ok: true }), { authenticate: auth });
    mountOperation(app, writePostSpec, async () => ({ created: true }), { authenticate: auth });
    mountOperation(app, behaviorOpSpec, async () => ({ posted: true }), { authenticate: auth });
    mountOperation(app, logoutSpec, async () => ({ loggedOut: true }), { authenticate: auth });

    mountMcp(
      app,
      { getPost: readPostSpec, createPost: writePostSpec },
      [
        {
          name: 'posts_read',
          description: 'Read post',
          inputSchema: { type: 'object', properties: { id: { type: 'string' } }, required: ['id'] },
          operation: 'getPost',
          arguments: [{ key: 'id', in: 'path', name: 'id' }],
        },
        {
          name: 'posts_create',
          description: 'Create post',
          inputSchema: { type: 'object', properties: {} },
          operation: 'createPost',
          arguments: [],
        },
      ],
      { authenticate: auth },
      { api: 'test-api', version: '1.0.0', requiresAuth: true }
    );

    // 1. Timeout user-bad for 60 seconds (even though notifier throws, enforcement MUST commit!)
    const modPrincipal = principals['tok-mod']!;
    const timeoutRes = await mod.act(modPrincipal, {
      targetType: 'Post',
      targetId: 'post-1',
      action: 'timeout',
      durationSeconds: 60,
      sanitizedReason: 'Cooling off period for spam',
      internalNote: 'Repeat link spam',
    });
    expect(timeoutRes.restrictionId).toBeDefined();
    expect(timeoutRes.expiresAt).toBe('2026-06-01T12:01:00.000Z');

    // Timed-out user can READ (200)
    const readRes = await app.request('/api/posts/post-1', {
      headers: { authorization: 'Bearer tok-bad' },
    });
    expect(readRes.status).toBe(200);

    // Timed-out user cannot WRITE on REST (403 account_timed_out with expiresAt)
    const writeRes = await app.request('/api/posts', {
      method: 'POST',
      headers: { authorization: 'Bearer tok-bad', 'content-type': 'application/json' },
      body: JSON.stringify({}),
    });
    expect(writeRes.status).toBe(403);
    const writeProblem = (await writeRes.json()) as { code: string; details: { reason: string; expiresAt: string } };
    expect(writeProblem.code).toBe(ModerationErrorCode.ACCOUNT_TIMED_OUT);
    expect(writeProblem.details.reason).toBe('Cooling off period for spam');
    expect(writeProblem.details.expiresAt).toBe('2026-06-01T12:01:00.000Z');

    // Timed-out user cannot run mutating behavior ops (403 account_timed_out)
    const behRes = await app.request('/api/post/post-1/comments/post', {
      method: 'POST',
      headers: { authorization: 'Bearer tok-bad', 'content-type': 'application/json' },
      body: JSON.stringify({}),
    });
    expect(behRes.status).toBe(403);
    expect(((await behRes.json()) as { code: string }).code).toBe(ModerationErrorCode.ACCOUNT_TIMED_OUT);

    // Agent actingFor timed-out user is ALSO blocked on writes (403 account_timed_out)
    const agentWriteRes = await app.request('/api/posts', {
      method: 'POST',
      headers: { authorization: 'Bearer tok-agent-for-bad', 'content-type': 'application/json' },
      body: JSON.stringify({}),
    });
    expect(agentWriteRes.status).toBe(403);
    expect(((await agentWriteRes.json()) as { code: string }).code).toBe(ModerationErrorCode.ACCOUNT_TIMED_OUT);

    const mcpMeta = {
      'io.modelcontextprotocol/protocolVersion': '2026-07-28',
      'io.modelcontextprotocol/clientInfo': { name: 'test', version: '1.0' },
      'io.modelcontextprotocol/clientCapabilities': {},
    };
    const mcpHeaders = (tok: string) => ({
      authorization: `Bearer ${tok}`,
      'content-type': 'application/json',
      accept: 'application/json, text/event-stream',
      'mcp-protocol-version': '2026-07-28',
    });

    // Timed-out user on MCP: read tool succeeds, mutating tool returns account_timed_out
    const mcpReadRes = await app.request('/api/mcp', {
      method: 'POST',
      headers: mcpHeaders('tok-bad'),
      body: JSON.stringify({
        jsonrpc: '2.0',
        id: 1,
        method: 'tools/call',
        params: {
          name: 'posts_read',
          arguments: { id: 'post-1' },
          _meta: mcpMeta,
        },
      }),
    });
    expect(mcpReadRes.status).toBe(200);
    const mcpReadBody = (await mcpReadRes.json()) as { result: { isError?: boolean } };
    expect(mcpReadBody.result.isError).toBeFalsy();

    const mcpWriteRes = await app.request('/api/mcp', {
      method: 'POST',
      headers: mcpHeaders('tok-bad'),
      body: JSON.stringify({
        jsonrpc: '2.0',
        id: 2,
        method: 'tools/call',
        params: {
          name: 'posts_create',
          arguments: {},
          _meta: mcpMeta,
        },
      }),
    });
    expect(mcpWriteRes.status).toBe(200);
    const mcpWriteBody = (await mcpWriteRes.json()) as {
      result: { isError?: boolean; structuredContent?: { code?: string } };
    };
    expect(mcpWriteBody.result.isError).toBe(true);
    expect(mcpWriteBody.result.structuredContent?.code).toBe(ModerationErrorCode.ACCOUNT_TIMED_OUT);

    // Advance clock past timeout expiry -> writes automatically succeed again!
    currentTime = Date.parse('2026-06-01T12:02:00.000Z');
    const afterExpiryRes = await app.request('/api/posts', {
      method: 'POST',
      headers: { authorization: 'Bearer tok-bad', 'content-type': 'application/json' },
      body: JSON.stringify({}),
    });
    expect(afterExpiryRes.status).toBe(200);

    // 2. Ban user-bad -> 403 account_banned across REST, behavior ops, MCP, AND agent actingFor, plus MemoryStore revocation signal!
    await mod.act(modPrincipal, {
      targetType: 'Post',
      targetId: 'post-1',
      action: 'ban',
      sanitizedReason: 'Severe abuse violation',
    });

    expect(revocations).toHaveLength(1);
    expect(revocations[0]?.principalId).toBe('user-bad');
    expect(revocations[0]?.kind).toBe('ban');

    for (const token of ['tok-bad', 'tok-agent-for-bad']) {
      const bannedRead = await app.request('/api/posts/post-1', {
        headers: { authorization: `Bearer ${token}` },
      });
      expect(bannedRead.status).toBe(403);
      const body = (await bannedRead.json()) as { code: string; details: { reason: string; expiresAt: null } };
      expect(body.code).toBe(ModerationErrorCode.ACCOUNT_BANNED);
      expect(body.details.expiresAt).toBeNull();
      expect(body.details.reason).toBe('Severe abuse violation');

      const bannedBeh = await app.request('/api/post/post-1/comments/post', {
        method: 'POST',
        headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json' },
        body: JSON.stringify({}),
      });
      expect(bannedBeh.status).toBe(403);
      expect(((await bannedBeh.json()) as { code: string }).code).toBe(ModerationErrorCode.ACCOUNT_BANNED);

      const bannedMcp = await app.request('/api/mcp', {
        method: 'POST',
        headers: mcpHeaders(token),
        body: JSON.stringify({
          jsonrpc: '2.0',
          id: 3,
          method: 'tools/call',
          params: {
            name: 'posts_read',
            arguments: { id: 'post-1' },
            _meta: mcpMeta,
          },
        }),
      });
      expect(bannedMcp.status).toBe(403);
      expect(((await bannedMcp.json()) as { code: string }).code).toBe(ModerationErrorCode.ACCOUNT_BANNED);
    }

    // Logout stays accessible even when banned
    const logoutRes = await app.request('/api/auth/logout', {
      method: 'POST',
      headers: { authorization: 'Bearer tok-bad' },
    });
    expect(logoutRes.status).toBe(200);

    await sub.unsubscribe();
  });

  it('enforces report dedup, private row 404, peer/owner guardrails, escalation durability, and tombstone masking', async () => {
    const db = initModerationDb();
    const orm = makeSqliteModerationOrm(db);
    const notices: { kind: string; recipient: string; payload: Record<string, unknown> }[] = [];

    db.query('INSERT INTO post (id, body, created_by, scope_id, private_to) VALUES (?, ?, ?, ?, ?)').run(
      'post-public',
      'bad content',
      'author-1',
      'scope-a',
      null
    );
    db.query('INSERT INTO post (id, body, created_by, scope_id, private_to) VALUES (?, ?, ?, ?, ?)').run(
      'post-private',
      'secret post',
      'author-1',
      'scope-a',
      'author-1'
    );
    db.query('INSERT INTO post (id, body, created_by, scope_id) VALUES (?, ?, ?, ?)').run(
      'post-by-mod',
      'mod post',
      'mod-2',
      'scope-a'
    );
    db.query('INSERT INTO post (id, body, created_by, scope_id) VALUES (?, ?, ?, ?)').run(
      'post-by-owner',
      'owner post',
      'owner-1',
      'scope-a'
    );

    const mod = createModeration({
      orm,
      dialect: 'sqlite',
      permissionsOf: async id => {
        if (id === 'mod-2') return ['moderation.act'];
        if (id === 'owner-1') return ['moderation.act', 'moderation.owner'];
        return [];
      },
      notifier: {
        notify: async (kind, recipient, payload) => {
          notices.push({ kind, recipient, payload: { ...payload } });
        },
      },
    });

    const reporter: Principal = { subject: 'rep-1', permissions: [], claims: { scopeId: 'scope-a' } };
    const moderator: Principal = {
      subject: 'mod-1',
      permissions: ['moderation.act', 'moderation.escalate'],
      claims: { scopeId: 'scope-a' },
    };
    const owner: Principal = {
      subject: 'owner-1',
      permissions: ['moderation.act', 'moderation.owner'],
      claims: { scopeId: 'scope-a' },
    };

    // Reporting a private row the caller cannot read returns 404
    let privateErr: unknown;
    try {
      await mod.report(reporter, { targetType: 'Post', targetId: 'post-private', reason: 'spam' });
    } catch (err) {
      privateErr = err;
    }
    expect(privateErr).toBeInstanceOf(HttpProblem);
    expect((privateErr as HttpProblem).status).toBe(404);

    // Reporting a readable row succeeds; duplicate open report returns 409 duplicate_report
    const receipt = await mod.report(reporter, {
      targetType: 'Post',
      targetId: 'post-public',
      reason: 'spam',
      note: 'private reporter note',
    });
    expect(receipt.status).toBe('open');

    let dupErr: unknown;
    try {
      await mod.report(reporter, { targetType: 'Post', targetId: 'post-public', reason: 'harassment' });
    } catch (err) {
      dupErr = err;
    }
    expect(dupErr).toBeInstanceOf(HttpProblem);
    expect((dupErr as HttpProblem).status).toBe(409);
    expect((dupErr as HttpProblem).code).toBe(ModerationErrorCode.DUPLICATE_REPORT);

    // Queue groups open reports for moderators and isolates scopes
    const q = await mod.queue(moderator);
    expect(q).toHaveLength(1);
    expect(q[0]?.targetId).toBe('post-public');
    expect(q[0]?.reports[0]?.reporterId).toBe('rep-1');

    const otherScopeMod: Principal = { subject: 'mod-b', permissions: ['moderation.act'], claims: { scopeId: 'scope-b' } };
    expect(await mod.queue(otherScopeMod)).toHaveLength(0);

    // Peer moderator and owner hierarchy guardrails
    for (const targetId of ['post-by-mod', 'post-by-owner']) {
      let err: unknown;
      try {
        await mod.act(moderator, {
          targetType: 'Post',
          targetId,
          action: 'ban',
          sanitizedReason: 'hostile takeover',
        });
      } catch (e) {
        err = e;
      }
      expect(err).toBeInstanceOf(HttpProblem);
      expect((err as HttpProblem).status).toBe(403);
      expect((err as HttpProblem).code).toBe(ModerationErrorCode.CANNOT_RESTRICT_PEER_OR_OWNER);
    }

    // Owner CAN restrict a regular moderator
    const ownerRes = await mod.act(owner, {
      targetType: 'Post',
      targetId: 'post-by-mod',
      action: 'timeout',
      durationSeconds: 300,
      sanitizedReason: 'Abuse of moderator role',
    });
    expect(ownerRes.restrictionId).toBeDefined();

    // Escalation lands durably on PlatformEscalation with frozen targetSnapshot and resolves report
    const escRes = await mod.act(moderator, {
      targetType: 'Post',
      targetId: 'post-public',
      action: 'escalate',
      sanitizedReason: 'Requires platform safety review',
      internalNote: 'Suspected illegal content',
    });
    expect(escRes.escalationId).toBeDefined();
    expect(escRes.resolvedReportIds).toEqual([receipt.reportId]);

    const escRows = db.query('SELECT * FROM platform_escalation_queue').all() as Record<string, string>[];
    expect(escRows).toHaveLength(1);
    expect(escRows[0]).toMatchObject({ state: 'ready', scope_id: 'scope-a', target_type: 'Post', target_id: 'post-public', reason: 'Requires platform safety review' });
    expect((JSON.parse(escRows[0]!.target_snapshot!) as { body: string }).body).toBe('bad content');
    expect(JSON.parse(escRows[0]!.report_ids!)).toEqual([receipt.reportId]);

    // Reporter received closed-loop notice without internalNote
    const reporterNotice = notices.find(n => n.kind === 'moderation.reportResolved' && n.recipient === 'rep-1');
    expect(reporterNotice?.payload.outcome).toBe('escalated');
    expect(JSON.stringify(reporterNotice?.payload)).not.toContain('Suspected illegal content');

    // Remove sets tombstone columns, and @source view tableOperation masks body for non-moderators
    await mod.act(moderator, {
      targetType: 'Post',
      targetId: 'post-public',
      action: 'remove',
      sanitizedReason: 'Removed for spam',
    });

    const readOp: TableOperation = {
      kind: 'read',
      type: 'Post',
      repository: 'post',
      key: 'id',
      view: ['id', 'body'],
      tombstone: { field: 'body', moderatorPermission: 'moderation.act' },
    };
    const fakeCtx = (p: Principal) =>
      ({
        requestId: 'r1',
        method: 'GET',
        path: '/api/posts/post-public',
        headers: new Headers(),
        pathParams: { id: 'post-public' },
        query: new URLSearchParams(),
        principal: p,
        operation: { name: 'getPost', namespace: 'posts', method: 'GET', path: '/api/posts/:id', auth: { required: true, public: false, permissions: [] }, pathParams: [], queryParams: [] },
      }) as never;

    const nonModRead = (await tableRead(orm, readOp, fakeCtx(reporter), { path: { id: 'post-public' }, query: {} })) as Record<string, unknown>;
    expect(nonModRead.body).toBeNull();
    expect(nonModRead.tombstone).toEqual({ removed: true, reason: 'Removed for spam' });

    const modRead = (await tableRead(orm, readOp, fakeCtx(moderator), { path: { id: 'post-public' }, query: {} })) as Record<string, unknown>;
    expect(modRead.body).toBe('bad content');
    expect(modRead.tombstone).toBeUndefined();
  });

  it('holds an author whose field is a UUID, which a row holds hyphenated and a subject in base62', async () => {
    const hyphenated = '0f8b6c4e-1b2a-4c3d-9e8f-123456789abc';
    const base62 = 'TKbHsHDO6x9RCjbs5c2u4';
    const db = initModerationDb();
    const orm = makeSqliteModerationOrm(db);
    const now = () => new Date('2026-06-01T12:00:00.000Z');
    const mod = createModeration({ orm, dialect: 'sqlite', now });
    db.query('INSERT INTO post (id, body, created_by) VALUES (?, ?, ?)').run('post-1', 'hello world', hyphenated);

    const write = async (principal: Principal) => {
      const authenticate = moderationAuthenticator({ inner: async () => principal, orm, dialect: 'sqlite', now });
      const ctx = { method: 'POST', path: '/api/posts' } as never;
      return Promise.resolve(authenticate(ctx)).then(
        () => 'ok',
        (err: HttpProblem) => err.code
      );
    };
    const user = (subject: string): Principal => ({ subject, permissions: [] });
    const agentFor = (subject: string): Principal => ({ subject: 'agent-1', kind: 'agent', actingFor: { kind: 'user', subject }, permissions: [] });
    const restrict = (principal: string) =>
      db
        .query(`INSERT INTO moderation_restriction (id, principal_id, kind, sanitized_reason, issued_by, starts_at) VALUES (?, ?, 'ban', 'Before', 'mod-1', '2026-05-01T00:00:00.000Z')`)
        .run(crypto.randomUUID(), principal);
    const moderator: Principal = { subject: 'mod-1', permissions: ['moderation.act'] };

    for (const [action, code] of [
      ['timeout', ModerationErrorCode.ACCOUNT_TIMED_OUT],
      ['ban', ModerationErrorCode.ACCOUNT_BANNED],
    ] as const) {
      db.exec('DELETE FROM moderation_restriction');
      await mod.act(moderator, { targetType: 'Post', targetId: 'post-1', action, durationSeconds: 60, sanitizedReason: 'Spam' });
      for (const subject of [base62, hyphenated, hyphenated.toUpperCase()]) {
        expect(await write(user(subject))).toBe(code);
        expect(await write(agentFor(subject))).toBe(code);
      }
      expect(await write(user('1JwchoUsfFfo9IGmolouwH'))).toBe('ok');
    }

    // A restriction written by the subject's own form holds too, and the queue's history of the author counts both.
    db.exec('DELETE FROM moderation_restriction');
    restrict(base62);
    for (const subject of [base62, hyphenated]) expect(await write(user(subject))).toBe(ModerationErrorCode.ACCOUNT_BANNED);
    restrict(hyphenated);
    await mod.report(user('reporter'), { targetType: 'Post', targetId: 'post-1', reason: 'spam' });
    expect((await mod.queue(moderator))[0]?.authorHistory).toEqual({ priorRestrictionsCount: 2, activeRestrictionKind: 'ban' });

    // A moderator cannot restrict themselves, whose subject is base62.
    await expect(
      mod.act({ subject: base62, permissions: ['moderation.act'] }, { targetType: 'Post', targetId: 'post-1', action: 'ban', sanitizedReason: 'Spam' })
    ).rejects.toMatchObject({ code: ModerationErrorCode.CANNOT_RESTRICT_PEER_OR_OWNER });

    // Two subjects that are no UUIDs stay two, though base62 reads them as one number.
    restrict('7');
    expect(await write(user('7'))).toBe(ModerationErrorCode.ACCOUNT_BANNED);
    expect(await write(user('007'))).toBe('ok');
  });

  it("reads a target through its generated repository, whose getOne refuses a row the caller does not see", async () => {
    const hyphenated = '0f8b6c4e-1b2a-4c3d-9e8f-123456789abc';
    const base62 = 'TKbHsHDO6x9RCjbs5c2u4';
    const author = '00000000-0000-4000-8000-0000000000a1';
    const db = initModerationDb();
    db.query('INSERT INTO post (id, body, created_by, private_to) VALUES (?, ?, ?, ?)').run(hyphenated, 'hello', author, 'friend');
    const generated = (principal?: Principal): object => ({
      ...(makeSqliteModerationOrm(db) as object),
      as: generated,
      post: {
        def: {
          name: 'Post',
          table: 'post',
          key: 'id',
          columns: [
            { name: 'id', field: 'id', column: 'id', key: true, uuid: true },
            { name: 'createdBy', field: 'createdBy', column: 'created_by', uuid: true },
          ],
        },
        getOne: async (id: string) => {
          const row = db.query('SELECT private_to, created_by FROM post WHERE id = ?').get(id) as { private_to: string; created_by: string } | null;
          if (row?.private_to !== principal?.subject) throw new NotFoundError(`Post ${id} not found`);
          return { id: base62, createdBy: uuidFromDb(row!.created_by) };
        },
      },
    });
    const targets = {
      Post: { table: 'Post', sqlTable: 'post', reasons: ['spam'], moderatorPermission: 'moderation.act', tombstoneField: 'body', authorField: 'createdBy' },
    };
    const mod = createModeration({ orm: generated(), targets, dialect: 'sqlite' });
    const user = (subject: string): Principal => ({ subject, permissions: [] });
    for (const targetId of [base62, hyphenated]) {
      await expect(mod.report(user('stranger'), { targetType: 'Post', targetId, reason: 'spam' })).rejects.toMatchObject({ status: 404 });
    }
    // A text that is no UUID names no post.
    await expect(mod.report(user('friend'), { targetType: 'Post', targetId: 'no-uuid', reason: 'spam' })).rejects.toMatchObject({ status: 404 });
    const { reportId } = await mod.report(user('friend'), { targetType: 'Post', targetId: base62, reason: 'spam' });
    expect(db.query('SELECT target_id, target_author_id FROM moderation_report').all()).toEqual([{ target_id: base62, target_author_id: author }]);
    // A decision by either form of the post's id resolves the report, named by either form of its own.
    const moderator: Principal = { subject: 'mod-1', permissions: ['moderation.act'] };
    const decision = await mod.act(moderator, { targetType: 'Post', targetId: hyphenated, action: 'remove', reportIds: [uuidFromDb(reportId)], sanitizedReason: 'Spam' });
    expect(decision.resolvedReportIds).toEqual([reportId]);
    expect(db.query('SELECT moderation_tombstone_reason AS reason FROM post').all()).toEqual([{ reason: 'Spam' }]);
  });
});

// The table the Go and Rust runtimes run: an owner holds the target's
// ownerPermission or the bare owner, and only a holder of ownerPermission
// restricts one.
describe('checkRestrictionHierarchy', () => {
  const owner = 'moderation.owner';
  for (const [ownerPermission, actor, author, allowed] of [
    [owner, 'moderation.owner', 'moderation.owner', true],
    [owner, 'moderation.owner', 'owner', true],
    [owner, 'moderation.owner', 'moderation.act', true],
    [owner, 'posts.read', 'moderation.owner', false],
    [owner, 'posts.read', 'owner', false],
    [owner, 'posts.read', 'moderation.act', false],
    [owner, 'posts.read', 'posts.read', true],
    // The bare permission makes an owner, and gives no right over one.
    [owner, 'owner', 'owner', false],
    [undefined, 'moderation.owner', 'owner', false],
    [undefined, 'moderation.owner', 'moderation.act', false],
  ] as const) {
    it(`${allowed ? 'lets' : 'refuses'} ${actor} over ${author}, the owner permission ${ownerPermission ?? 'unset'}`, () => {
      let refused: unknown;
      try {
        checkRestrictionHierarchy({
          actor: { subject: 'mod-1', permissions: ['moderation.act', actor] },
          targetPrincipalId: 'user-bad',
          targetPermissions: [author],
          moderatorPermission: 'moderation.act',
          ownerPermission,
        });
      } catch (e) {
        refused = (e as HttpProblem).code;
      }
      expect(refused).toBe(allowed ? undefined : ModerationErrorCode.CANNOT_RESTRICT_PEER_OR_OWNER);
    });
  }
});
