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
