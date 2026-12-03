import { describe, expect, test } from 'bun:test';
import { InboundError, createInbound, emailAuthenticated, matchInboundAddress } from './inbound.js';
import { identityLapsed, partyTablesOf, sameUUID } from './parties.js';

// The inbound path's pure parts (D157). The path itself, its conversations,
// sends, triage and run requests run against Postgres in
// TestPartiesEndToEnd (internal/generator/tsgen).

describe('emailAuthenticated', () => {
  test('DMARC passing, with neither SPF nor DKIM failing, is an email the core trusts', () => {
    expect(emailAuthenticated({ spf: 'pass', dkim: 'pass', dmarc: 'pass' })).toBe(true);
    // Forwarded mail often has SPF neutral, and DKIM carries its DMARC.
    expect(emailAuthenticated({ spf: 'neutral', dkim: 'pass', dmarc: 'PASS' })).toBe(true);
  });
  test('a failing result, or none, is an unknown sender', () => {
    expect(emailAuthenticated({ spf: 'pass', dkim: 'pass', dmarc: 'fail' })).toBe(false);
    expect(emailAuthenticated({ spf: 'fail', dkim: 'pass', dmarc: 'pass' })).toBe(false);
    expect(emailAuthenticated({ spf: 'pass', dkim: 'softfail', dmarc: 'pass' })).toBe(false);
    expect(emailAuthenticated({ spf: 'pass', dkim: 'pass' })).toBe(false);
    expect(emailAuthenticated(undefined)).toBe(false);
  });
});

describe('identityLapsed', () => {
  test("a user's identity never lapses", async () => {
    expect(await identityLapsed({ asSystem: () => ({}) }, { principalKind: 'user', principal: 'x' })).toBe(false);
  });
  test("a party's identity in a database with no grants table does not", async () => {
    expect(await identityLapsed({ asSystem: () => ({}) }, { principalKind: 'party', principal: 'x' })).toBe(false);
  });
});

describe('partyTablesOf and sameUUID', () => {
  test('the @party tables are found by their definitions', () => {
    const repository = (name: string, party?: object) => ({ def: { name, key: 'id', ...(party ? { party } : {}) }, findOne: async () => null });
    expect(partyTablesOf({ contact: repository('Contact', {}), job: repository('Job') })).toEqual({ Contact: 'contact' });
  });
  test('a UUID is the same in either form', () => {
    expect(sameUUID('0f8b6c4e-1b2a-4c3d-9e8f-123456789abc', '0F8B6C4E-1B2A-4C3D-9E8F-123456789ABC')).toBe(true);
    expect(sameUUID('SMS', 'SMS')).toBe(true);
    expect(sameUUID('SMS', 'MAIL')).toBe(false);
  });
});

describe('createInbound', () => {
  test('an ORM without the conversations is refused', () => {
    expect(() => createInbound({ orm: {}, notifier: {} as never, runs: {} as never })).toThrow('@conversations("conversations")');
  });
  test('its errors are InboundErrors', () => {
    expect(new InboundError('x').name).toBe('InboundError');
  });

  test('routes verified user forwarded email through multi-address + plus-tag into userIntake when no notice waits', async () => {
    const convs: Record<string, unknown>[] = [];
    const msgs: Record<string, unknown>[] = [];
    const repo = (name: string, convKind: string, rows: Record<string, unknown>[]) => ({
      def: { name, key: 'id', conversations: convKind },
      findOne: async () => null,
      findMany: async () => ({ rows: [] }),
      createOne: async (input: Record<string, unknown>) => {
        const row = { id: `${name}-${rows.length + 1}`, ...input };
        rows.push(row);
        return row;
      },
      updateOne: async (id: string, patch: Record<string, unknown>) => {
        const row = rows.find(r => r.id === id) ?? { id };
        Object.assign(row, patch);
        return row;
      },
      updateMany: async () => 0,
    });
    const sysOrm: Record<string, unknown> = {
      conversation: repo('Conversation', 'conversations', convs),
      message: repo('Message', 'messages', msgs),
      identity: { def: { name: 'ChannelIdentity', key: 'id', notifier: 'channelIdentities' }, findOne: async () => null, findMany: async () => ({ rows: [] }), createOne: async () => ({}), updateOne: async () => ({}), updateMany: async () => 0 },
    };
    const orm = {
      ...sysOrm,
      asSystem: () => sysOrm,
      transaction: async (fn: (tx: unknown) => Promise<unknown>) => fn({ ...sysOrm, asSystem: () => sysOrm }),
    };
    let replyArgs: unknown;
    let intakeSeen: unknown;
    const inbound = createInbound({
      orm,
      runs: {} as never,
      inboundAddresses: ['intake@example.test', 'support@example.test'],
      notifier: {
        resolveSender: async () => [{ id: 'ci-1', kind: 'email', address: 'alice@example.test', principalKind: 'user', principal: 'user-1', trust: 'verified' }],
        reply: async (arg: unknown) => {
          replyArgs = arg;
          return { outcome: 'unmatched', principal: { kind: 'user', id: 'user-1' } };
        },
      } as never,
      beforeInbound: async ctx => {
        if (ctx.input.subject === 'Ignore me') {
          return { action: 'ignore', reason: 'filtered', data: { skipped: true } };
        }
        return { action: 'continue', data: { category: ctx.aliasTag ?? 'general' } };
      },
      userIntake: async ctx => {
        intakeSeen = ctx;
        return { outcome: 'run', detail: 'enqueued worker' };
      },
    });

    const outcome = await inbound.receive({
      channel: 'email',
      from: 'Alice <Alice@Example.Test>',
      to: ['intake+billing@example.test'],
      subject: 'Quarterly invoice',
      body: 'Please file this invoice.',
      authentication: { dmarc: 'pass', spf: 'pass', dkim: 'pass' },
    });

    expect((replyArgs as { silentIfUnmatched?: boolean }).silentIfUnmatched).toBe(true);
    expect(outcome.outcome).toBe('run');
    expect(outcome.message).toBe('Message-1');
    expect(outcome.beforeData).toEqual({ category: 'billing' });
    expect(msgs).toHaveLength(1);
    expect((intakeSeen as { aliasTag?: string; userId: string; beforeData?: unknown }).aliasTag).toBe('billing');
    expect((intakeSeen as { userId: string }).userId).toBe('user-1');
    expect((intakeSeen as { beforeData?: unknown }).beforeData).toEqual({ category: 'billing' });

    // beforeInbound returning ignore drops the message before persisting any row.
    const ignored = await inbound.receive({
      channel: 'email',
      source: 'mailbox',
      from: 'noreply@vendor.example.test',
      to: ['alice@example.test'],
      subject: 'Ignore me',
      body: 'Automated notice',
    });
    expect(ignored.outcome).toBe('ignored');
    expect(ignored.beforeData).toEqual({ skipped: true });
    expect(msgs).toHaveLength(1);
  });

  test('ignores email not sent to any configured inboundAddresses', async () => {
    const repo = (name: string, convKind: string) => ({ def: { name, key: 'id', conversations: convKind }, findOne: async () => null });
    const orm = {
      conversation: repo('Conversation', 'conversations'),
      message: repo('Message', 'messages'),
      identity: { def: { name: 'ChannelIdentity', key: 'id', notifier: 'channelIdentities' }, findOne: async () => null },
      asSystem: () => orm,
    };
    const inbound = createInbound({
      orm,
      runs: {} as never,
      notifier: {} as never,
      inboundAddresses: ['intake@example.test', 'support@example.test'],
    });
    const res = await inbound.receive({
      channel: 'email',
      from: 'a@example.test',
      to: ['other@example.test'],
      body: 'hi',
    });
    expect(res.outcome).toBe('ignored');
  });

  test('carries the inbound message channel on party RunRequest (#713)', async () => {
    const convs: Record<string, unknown>[] = [];
    const msgs: Record<string, unknown>[] = [];
    const enqueued: { sql: string; values: unknown[] }[] = [];
    const repo = (name: string, extra: Record<string, unknown>, rows: Record<string, unknown>[]) => ({
      def: { name, key: 'id', ...extra },
      findOne: async () => rows[0] ?? null,
      findMany: async () => ({ rows }),
      createOne: async (input: Record<string, unknown>) => {
        const row = { id: `${name}-${rows.length + 1}`, ...input };
        rows.push(row);
        return row;
      },
      updateOne: async (id: string, patch: Record<string, unknown>) => {
        const row = rows.find(r => r.id === id) ?? { id };
        Object.assign(row, patch);
        return row;
      },
      updateMany: async () => 0,
    });
    const sysOrm: Record<string, unknown> = {
      conversation: repo('Conversation', { conversations: 'conversations' }, convs),
      message: repo('Message', { conversations: 'messages' }, msgs),
      identity: repo('ChannelIdentity', { notifier: 'channelIdentities' }, []),
      grant: repo('AccessGrant', { access: 'grants' }, [
        { id: 'grant-1', holder: 'party-1', holderKind: 'party', targetType: 'Ticket', targetId: 'ticket-1', revokedAt: null, endsAt: null },
      ]),
      customer: repo('Customer', { party: { title: 'name' } }, [{ id: 'party-1', name: 'Ben' }]),
    };
    const orm = {
      ...sysOrm,
      asSystem: () => sysOrm,
      transaction: async (fn: (tx: unknown) => Promise<unknown>) =>
        fn({
          ...sysOrm,
          asSystem: () => sysOrm,
          query: async (sqlOrConfig: string | { text: string; values?: unknown[] }, values: unknown[] = []) => {
            if (typeof sqlOrConfig === 'object' && sqlOrConfig !== null) {
              enqueued.push({ sql: sqlOrConfig.text, values: sqlOrConfig.values ?? [] });
            } else {
              enqueued.push({ sql: sqlOrConfig, values });
            }
            return { rows: [], rowCount: 1 };
          },
        }),
    };
    const runs = {
      name: 'AgentRunRequest',
      table: 'agent_run_request_queue',
      retries: 3,
      backoffSeconds: 10,
      maxBackoffSeconds: 60,
      leaseSeconds: 60,
      retainSeconds: 0,
      fields: [
        { name: 'trigger', column: 'trigger' },
        { name: 'party', column: 'party', json: true },
        { name: 'message', column: 'message' },
        { name: 'grant', column: 'grant' },
        { name: 'channel', column: 'channel' },
      ],
      statements: {
        insert: 'INSERT INTO agent_run_request_queue',
        dueIn: 'now()',
        expire: '',
        claim: '',
        complete: '',
        fail: '',
        extend: '',
        release: '',
        prune: '',
        slot: '',
        nextDue: '',
      },
    };
    const inbound = createInbound({
      orm,
      runs: runs as never,
      notifier: {
        resolveSender: async () => [
          { id: 'ci-1', kind: 'phone', address: '+15550100002', principalKind: 'party', principal: 'party-1', trust: 'verified' },
        ],
        reply: async () => ({ outcome: 'unmatched' }),
      } as never,
    });
    const outcome = await inbound.receive({
      channel: 'sms',
      from: '+15550100002',
      body: 'Running late, there by 4.',
    });
    expect(outcome.outcome).toBe('run');
    expect(enqueued).toHaveLength(1);
    expect(enqueued[0]!.values).toContain('sms');
  });

  test('WS1: steerUsers: false (and predicate) routes verified-user DM and group messages directly to userIntake while still steering external party messages', async () => {
    const makeEnv = () => {
      const convs: Record<string, unknown>[] = [];
      const msgs: Record<string, unknown>[] = [];
      const repo = (name: string, extra: Record<string, unknown>, rows: Record<string, unknown>[]) => ({
        def: { name, key: 'id', ...extra },
        findOne: async () => null,
        findMany: async () => ({ rows }),
        createOne: async (input: Record<string, unknown>) => {
          const row = { id: `${name}-${rows.length + 1}`, ...input };
          rows.push(row);
          return row;
        },
        updateOne: async (id: string, patch: Record<string, unknown>) => {
          const row = rows.find(r => r.id === id) ?? { id };
          Object.assign(row, patch);
          return row;
        },
        updateMany: async () => 0,
      });
      const sysOrm: Record<string, unknown> = {
        conversation: repo('Conversation', { conversations: 'conversations' }, convs),
        message: repo('Message', { conversations: 'messages' }, msgs),
        identity: repo('ChannelIdentity', { notifier: 'channelIdentities' }, []),
        grant: repo('AccessGrant', { access: 'grants' }, [
          { id: 'grant-1', holder: 'party-1', holderKind: 'party', targetType: 'Ticket', targetId: 'ticket-1', revokedAt: null, endsAt: null },
        ]),
        customer: repo('Customer', { party: { title: 'name' } }, [{ id: 'party-1', name: 'Ben' }]),
      };
      const orm = {
        ...sysOrm,
        asSystem: () => sysOrm,
        transaction: async (fn: (tx: unknown) => Promise<unknown>) => fn({ ...sysOrm, asSystem: () => sysOrm }),
      };
      return { orm, convs, msgs };
    };

    const steerCalls: unknown[] = [];
    const intakeCalls: unknown[] = [];
    let replyCallCount = 0;

    // 1. steerUsers: false skips steerRun on verified user 1:1 DM AND group chat, while still steering external party messages.
    const env1 = makeEnv();
    const inbound = createInbound({
      orm: env1.orm,
      runs: {} as never,
      steerUsers: false,
      notifier: {
        resolveSender: async (_kind: string, address: string) => {
          if (address === '+15550100001') {
            return [{ id: 'ci-user', kind: 'phone', address: '+15550100001', principalKind: 'user', principal: 'user-alice', trust: 'verified' }];
          }
          if (address === '+15550100002') {
            return [{ id: 'ci-party', kind: 'phone', address: '+15550100002', principalKind: 'party', principal: 'party-1', trust: 'verified' }];
          }
          return [];
        },
        reply: async (arg: { body: string }) => {
          replyCallCount++;
          if (arg.body.startsWith('approve #')) {
            return { outcome: 'handled', detail: 'approved #1' };
          }
          return { outcome: 'unmatched', principal: { kind: 'user', id: 'user-alice' } };
        },
      } as never,
      steerRun: async input => {
        steerCalls.push(input);
        return { steered: true, runId: 'run-open-1' };
      },
      userIntake: async ctx => {
        intakeCalls.push(ctx);
        return { outcome: 'run', detail: 'routed to coordinator' };
      },
    });

    // Verified user 1:1 DM -> skips steerRun, invokes userIntake
    const dmOut = await inbound.receive({
      channel: 'chat',
      from: '+15550100001',
      body: 'What time is dinner?',
    });
    expect(dmOut.outcome).toBe('run');
    expect(steerCalls).toHaveLength(0);
    expect(intakeCalls).toHaveLength(1);
    expect(replyCallCount).toBe(1);

    // Verified user group message -> skips steerRun, invokes userIntake
    const groupOut = await inbound.receive({
      channel: 'chat',
      from: '+15550100001',
      threadId: 'imsg-group-1',
      isGroup: true,
      body: 'Book 2 tickets for Tuesday',
    });
    expect(groupOut.outcome).toBe('run');
    expect(steerCalls).toHaveLength(0);
    expect(intakeCalls).toHaveLength(2);

    // Explicit deterministic notifier.reply command still handled when tryNotifierReplyFirst defaults to true
    const approveOut = await inbound.receive({
      channel: 'chat',
      from: '+15550100001',
      body: 'approve #1',
    });
    expect(approveOut.outcome).toBe('reply');
    expect(steerCalls).toHaveLength(0);
    expect(intakeCalls).toHaveLength(2);

    // External party message STILL calls steerRun even though steerUsers is false!
    const partyOut = await inbound.receive({
      channel: 'sms',
      from: '+15550100002',
      body: 'On my way to the job site',
    });
    expect(partyOut.outcome).toBe('steered');
    expect(steerCalls).toHaveLength(1);
    expect((steerCalls[0] as { sender: { kind: string; subject: string } }).sender).toMatchObject({
      kind: 'party',
      subject: 'party-1',
    });

    // 2. Per-message steerUsers predicate + tryNotifierReplyFirst: false
    const env2 = makeEnv();
    let reply2Count = 0;
    const steer2Calls: unknown[] = [];
    const intake2Calls: unknown[] = [];
    const inbound2 = createInbound({
      orm: env2.orm,
      runs: {} as never,
      steerUsers: msg => msg.channel !== 'chat',
      tryNotifierReplyFirst: false,
      notifier: {
        resolveSender: async () => [
          { id: 'ci-user', kind: 'phone', address: '+15550100001', principalKind: 'user', principal: 'user-alice', trust: 'verified' },
        ],
        reply: async () => {
          reply2Count++;
          return { outcome: 'handled', detail: 'should not run' };
        },
      } as never,
      steerRun: async input => {
        steer2Calls.push(input);
        return { steered: true, runId: 'run-sms-1' };
      },
      userIntake: async ctx => {
        intake2Calls.push(ctx);
        return { outcome: 'run', detail: 'coordinator handled directly' };
      },
    });

    // On 'chat', steerUsers returns false AND tryNotifierReplyFirst is false -> goes straight to userIntake without calling notifier.reply or steerRun.
    const chatDirect = await inbound2.receive({
      channel: 'chat',
      from: '+15550100001',
      body: 'approve #1',
    });
    expect(chatDirect.outcome).toBe('run');
    expect(reply2Count).toBe(0);
    expect(steer2Calls).toHaveLength(0);
    expect(intake2Calls).toHaveLength(1);

    // On 'sms', steerUsers returns true -> steers the active run.
    const smsSteered = await inbound2.receive({
      channel: 'sms',
      from: '+15550100001',
      body: 'Yes go ahead',
    });
    expect(smsSteered.outcome).toBe('steered');
    expect(steer2Calls).toHaveLength(1);
  });
});

describe('matchInboundAddress', () => {
  test('matches multiple inbound addresses, strips display names, and extracts plus-address alias tags', () => {
    const configured = ['intake@example.test', 'support@example.test'];
    expect(matchInboundAddress(['SUPPORT@example.test'], configured)).toEqual({
      matched: true,
      matchedAddress: 'support@example.test',
      recipient: 'support@example.test',
    });
    expect(matchInboundAddress(['Inbox <intake+receipts@example.test>'], configured)).toEqual({
      matched: true,
      matchedAddress: 'intake@example.test',
      recipient: 'intake+receipts@example.test',
      aliasTag: 'receipts',
    });
    expect(matchInboundAddress(['billing@example.test'], configured)).toEqual({ matched: false });
  });
});
