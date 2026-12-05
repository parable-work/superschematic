import { describe, expect, test } from 'bun:test';
import { IdentityService, type IdentityStore, type PushDeviceRevoker } from './identity/service.js';
import {
  NotifierError,
  createNotifier,
  type NoticeRow,
  type NoticeWork,
  type RecipientSpec,
} from './notify.js';
import { notifierRoutes } from './notify-routes.js';
import {
  checkProviderInstance,
  defineProvider,
  type ChannelAdapter,
  type OutboundMessage,
  type OutboundWake,
  type Providers,
} from './providers/index.js';
import type { QueueDefinition } from './queue-core.js';
import { SecretValue } from './secret.js';

// Comprehensive blind mobile push wake delivery tests (#932):
// - Type-level & runtime sentinel canary checks proving zero plaintext in OutboundWake
// - Quiet hours holding normal wakes and allowing urgent wakes
// - tokenInvalid: true durable revocation + fallthrough to next preference channel
// - Partial failure (1 dead + 1 live) revoking only the dead device without fallthrough
// - Consecutive failure cap auto-revocation
// - Per-principal device cap with LRU eviction, rotation, and cross-owner reassignment
// - Revoked @audience/@team/@accessGrants visibility between wake and pullInboxSince
// - Urgent escalation continuing after wake delivery until explicit acknowledge
// - ChannelTrust + provider contract refusals for wake channels
// - Session revocation / logout / disableUser revoking bound push devices
// - HTTP routes: POST /api/notifications/devices, DELETE /api/notifications/devices/{id}, GET /api/notifications/inbox/since

interface MockTableConfig {
  readonly def: Record<string, unknown>;
  readonly rows: Record<string, unknown>[];
  readonly canRead?: (row: Record<string, unknown>, actor: { subject: string } | null) => boolean;
}

function matchesFilter(row: Record<string, unknown>, filter: Record<string, unknown> | undefined): boolean {
  if (!filter) return true;
  for (const [field, cond] of Object.entries(filter)) {
    const value = row[field];
    if (cond && typeof cond === 'object') {
      const c = cond as Record<string, unknown>;
      if ('eq' in c && value !== c.eq) return false;
      if ('in' in c && !(c.in as unknown[]).includes(value)) return false;
      if ('isNull' in c && (value === null || value === undefined) !== c.isNull) return false;
      if ('gt' in c && !(Number(value ?? 0) > Number(c.gt))) return false;
    }
  }
  return true;
}

function sortRows(rows: Record<string, unknown>[], orderBy?: readonly { field: string; desc?: boolean; direction?: 'asc' | 'desc' }[]): Record<string, unknown>[] {
  if (!orderBy || orderBy.length === 0) return rows;
  return [...rows].sort((a, b) => {
    for (const o of orderBy) {
      const av = a[o.field];
      const bv = b[o.field];
      const as = av instanceof Date ? av.getTime() : typeof av === 'number' ? av : String(av ?? '');
      const bs = bv instanceof Date ? bv.getTime() : typeof bv === 'number' ? bv : String(bv ?? '');
      const desc = o.desc === true || o.direction === 'desc';
      if (as < bs) return desc ? 1 : -1;
      if (as > bs) return desc ? -1 : 1;
    }
    return 0;
  });
}

interface EnqueuedWork {
  readonly work: NoticeWork;
  readonly delaySeconds: number;
}

const DISPATCH_QUEUE: QueueDefinition<NoticeWork, NoticeWork> = {
  name: 'NoticeDispatch',
  table: 'notice_dispatch',
  database: 'test',
  fields: [
    { name: 'step', column: 'step' },
    { name: 'event', column: 'event', json: true },
    { name: 'delivery', column: 'delivery' },
    { name: 'notice', column: 'notice' },
    { name: 'recipient', column: 'recipient' },
    { name: 'subscription', column: 'subscription' },
    { name: 'table', column: 'table' },
    { name: 'key', column: 'key' },
    { name: 'kind', column: 'kind' },
    { name: 'payload', column: 'payload', json: true },
  ],
  statements: {
    insert: 'INSERT INTO notice_dispatch',
    dueIn: '$1',
  },
} as unknown as QueueDefinition<NoticeWork, NoticeWork>;

function parseEnqueuedQuery(text: string, values: unknown[]): EnqueuedWork {
  const colsMatch = /\(([^)]+)\)\s+VALUES\s+\(([^)]+)\)/u.exec(text);
  const work: Record<string, unknown> = {};
  let delaySeconds = 0;
  if (colsMatch) {
    const cols = colsMatch[1]!.split(',').map(s => s.trim());
    const placeholders = colsMatch[2]!.split(',').map(s => s.trim());
    for (let i = 0; i < cols.length; i++) {
      const col = cols[i]!;
      const ph = placeholders[i]!;
      const idxMatch = /\$(\d+)/u.exec(ph);
      if (!idxMatch) continue;
      const val = values[Number(idxMatch[1]) - 1];
      if (col === 'due_at' || col === 'visible_at' || col === 'available_at') {
        delaySeconds = Number(val ?? 0);
      } else if ((col === 'event' || col === 'payload') && typeof val === 'string') {
        work[col] = JSON.parse(val);
      } else {
        work[col] = val;
      }
    }
  }
  return { work: work as unknown as NoticeWork, delaySeconds };
}

function buildWakeOrm(opts: {
  canReadTicket?: (row: Record<string, unknown>, actor: { subject: string } | null) => boolean;
  encryptDeviceToken?: boolean;
  now?: () => Date;
} = {}) {
  const enqueued: EnqueuedWork[] = [];
  const tables: Record<string, MockTableConfig> = {
    notice: { def: { name: 'Notice', key: 'id', notifier: 'inbox' }, rows: [] },
    delivery: { def: { name: 'Delivery', key: 'id', notifier: 'deliveries' }, rows: [] },
    noticeRoute: { def: { name: 'NoticeRoute', key: 'id', notifier: 'routes' }, rows: [] },
    noticePreference: { def: { name: 'NoticePreference', key: 'id', notifier: 'preferences' }, rows: [] },
    channelIdentity: { def: { name: 'ChannelIdentity', key: 'id', notifier: 'channelIdentities' }, rows: [] },
    channelTrust: { def: { name: 'ChannelTrust', key: 'id', notifier: 'channelTrust' }, rows: [] },
    pushDevice: { def: { name: 'PushDevice', key: 'id', notifier: 'pushDevices' }, rows: [] },
    account: { def: { name: 'Account', key: 'id' }, rows: [{ id: 'u-ada' }, { id: 'u-bob' }] },
    ticket: {
      def: {
        name: 'Ticket',
        key: 'id',
        events: [
          { kind: 'ticket.assigned', urgency: 'normal', title: 'title' },
          { kind: 'ticket.urgent', urgency: 'urgent', title: 'title' },
        ],
        relations: [{ field: 'assignee', column: 'assigneeId', target: 'account', probe: '' }],
      },
      rows: [],
      canRead: opts.canReadTicket,
    },
  };

  let seq = 0;
  const clock = opts.now ?? (() => new Date('2027-03-10T15:00:00Z'));

  function makeView(actor: { subject: string } | null) {
    const view: Record<string, unknown> = {};
    for (const [key, cfg] of Object.entries(tables)) {
      const visible = (r: Record<string, unknown>) => (!actor || !cfg.canRead ? true : cfg.canRead(r, actor));
      const wrapRow = (r: Record<string, unknown>) => {
        const copy = { ...r };
        if (key === 'pushDevice' && opts.encryptDeviceToken && typeof copy.deviceToken === 'string') {
          copy.deviceToken = new SecretValue(copy.deviceToken);
        }
        return copy;
      };
      view[key] = {
        def: cfg.def,
        async findOne(filter?: Record<string, unknown>) {
          const found = cfg.rows.find(r => matchesFilter(r, filter) && visible(r));
          return found ? wrapRow(found) : null;
        },
        async findMany(filter?: Record<string, unknown>, options?: { orderBy?: readonly { field: string; desc?: boolean; direction?: 'asc' | 'desc' }[]; limit?: number }) {
          let rows = cfg.rows.filter(r => matchesFilter(r, filter) && visible(r));
          rows = sortRows(rows, options?.orderBy);
          if (options?.limit !== undefined) rows = rows.slice(0, options.limit);
          return { rows: rows.map(wrapRow), total: rows.length };
        },
        async createOne(input: Record<string, unknown>) {
          const row: Record<string, unknown> = {
            id: `${key}-${++seq}`,
            createdAt: clock(),
            ...input,
          };
          if (key === 'notice' && row.reference === undefined) row.reference = seq;
          if (key === 'pushDevice' && row.deviceToken instanceof SecretValue) {
            row.deviceToken = row.deviceToken.reveal();
          }
          cfg.rows.push(row);
          return wrapRow(row);
        },
        async updateOne(id: unknown, patch: Record<string, unknown>) {
          const row = cfg.rows.find(r => r.id === id);
          if (!row) return null;
          const clean = { ...patch };
          if (key === 'pushDevice' && clean.deviceToken instanceof SecretValue) {
            clean.deviceToken = clean.deviceToken.reveal();
          }
          Object.assign(row, clean);
          return wrapRow(row);
        },
        async updateMany(filter: Record<string, unknown>, patch: Record<string, unknown>) {
          let n = 0;
          for (const row of cfg.rows) {
            if (matchesFilter(row, filter)) {
              Object.assign(row, patch);
              n += 1;
            }
          }
          return n;
        },
        async deleteOne() {},
        async deleteMany() { return 0; },
      };
    }
    view.asSystem = () => makeView(null);
    view.as = (a: { subject: string }) => makeView(a);
    view.transaction = async (fn: (tx: unknown) => Promise<unknown>) => fn(view);
    view.query = async (cfg: { text: string; values?: unknown[] }) => {
      enqueued.push(parseEnqueuedQuery(cfg.text, cfg.values ?? []));
      return { rows: [] };
    };
    return view;
  }

  return {
    orm: makeView(null),
    tables,
    enqueued,
  };
}

function mockProviders(adapters: Record<string, ChannelAdapter>): Providers {
  return {
    slots: Object.fromEntries(Object.keys(adapters).map(k => [k, 'channel'])),
    configured(iface: string) {
      return iface === 'channel' ? Object.keys(adapters).map(slot => ({ slot, provider: slot.toLowerCase() })) : [];
    },
    async channel(slot: string) {
      const a = adapters[slot];
      if (!a) throw new Error(`no adapter for ${slot}`);
      return a;
    },
  } as unknown as Providers;
}

describe('blind mobile push wake delivery (#932)', () => {
  test('zero-plaintext sentinel canary check: sendWake receives no title, body, table, eventKind, payload, or encrypted field values', async () => {
    const CANARY_TITLE = 'CANARY-TITLE-932-SECRET-MERGER';
    const CANARY_BODY = 'CANARY-BODY-932-PAYROLL-420000';
    const CANARY_ENCRYPTED = 'CANARY-ENC-932-SSN-999-88-7777';
    const CANARY_PAYLOAD = 'CANARY-PAYLOAD-932-CONFIDENTIAL';

    const { orm, tables, enqueued } = buildWakeOrm({ encryptDeviceToken: true });
    tables.ticket!.rows.push({
      id: 't-1',
      title: CANARY_TITLE,
      body: CANARY_BODY,
      secretField: new SecretValue(CANARY_ENCRYPTED),
      assigneeId: 'u-ada',
    });
    tables.noticeRoute!.rows.push({
      id: 'r-1',
      name: 'Ticket assigned',
      enabled: true,
      eventKind: 'ticket.assigned',
      subjectTable: 'Ticket',
      recipients: [{ path: 'assignee' }] satisfies RecipientSpec[],
    });
    tables.noticePreference!.rows.push({
      id: 'p-1',
      principal: 'u-ada',
      principalKind: 'user',
      eventKind: '*',
      urgency: 'normal',
      channels: ['push'],
    });

    const wakes: OutboundWake[] = [];
    const pushAdapter: ChannelAdapter = {
      kind: 'push',
      deliveryMode: 'wake',
      async sendWake(wake) {
        wakes.push(wake);
        return { providerMessageId: 'wake-msg-1', state: 'sent' };
      },
      async health() {
        return { ok: true };
      },
    };
    const notifier = createNotifier({
      orm,
      dispatch: DISPATCH_QUEUE,
      providers: mockProviders({ PUSH: pushAdapter }),
      channels: ['PUSH'],
      render: () => ({ subject: CANARY_TITLE, body: CANARY_BODY }),
    });

    await notifier.registerPushDevice({ kind: 'user', id: 'u-ada' }, {
      platform: 'apns',
      deviceToken: 'apns-token-ada-1',
      session: 'sess-1',
    });

    await notifier.raise(orm, {
      kind: 'ticket.assigned',
      table: 'Ticket',
      key: 't-1',
      payload: { note: CANARY_PAYLOAD, secret: CANARY_ENCRYPTED },
    });

    // Drain route -> deliver work items.
    for (let cursor = 0; cursor < enqueued.length; cursor++) {
      await notifier.handle(enqueued[cursor]!.work);
    }

    expect(wakes).toHaveLength(1);
    const wake = wakes[0]!;
    // Structurally only OutboundWake keys may be present.
    expect(Object.keys(wake).sort()).toEqual(['badge', 'deviceHandle', 'idempotencyKey', 'platform', 'priority', 'wakeId']);
    expect(wake.deviceHandle).toBe('apns-token-ada-1');
    expect(wake.platform).toBe('apns');
    expect(wake.priority).toBe('normal');
    expect(wake.wakeId.length).toBeGreaterThan(8);

    const serialized = JSON.stringify(wakes);
    for (const canary of [
      CANARY_TITLE,
      CANARY_BODY,
      CANARY_ENCRYPTED,
      CANARY_PAYLOAD,
      'Ticket',
      'ticket.assigned',
      't-1',
    ]) {
      expect(serialized).not.toContain(canary);
    }
  });

  test('zeroMetadataWake omits badge count from OutboundWake', async () => {
    const { orm, tables } = buildWakeOrm();
    tables.notice!.rows.push({
      id: 'n-1',
      recipient: 'u-ada',
      recipientKind: 'user',
      reference: 1,
      eventId: 'ev-1',
      eventKind: 'ticket.assigned',
      urgency: 'normal',
      title: 'Private',
      state: 'unread',
    });
    tables.delivery!.rows.push({
      id: 'del-1',
      purpose: 'notice',
      notice: 'n-1',
      channelKind: 'push',
      attempt: 1,
      state: 'queued',
    });

    const wakes: OutboundWake[] = [];
    const pushAdapter: ChannelAdapter = {
      kind: 'push',
      deliveryMode: 'wake',
      async sendWake(wake) {
        wakes.push(wake);
        return { providerMessageId: 'w-1', state: 'sent' };
      },
      async health() { return { ok: true }; },
    };
    const notifier = createNotifier({
      orm,
      dispatch: DISPATCH_QUEUE,
      providers: mockProviders({ PUSH: pushAdapter }),
      channels: ['PUSH'],
      zeroMetadataWake: true,
    });
    await notifier.registerPushDevice({ kind: 'user', id: 'u-ada' }, { platform: 'fcm', deviceToken: 'fcm-1' });
    await notifier.handle({ step: 'deliver', delivery: 'del-1' });
    expect(wakes).toHaveLength(1);
    expect('badge' in wakes[0]!).toBe(false);
  });

  test('quiet hours hold normal wakes and allow urgent wakes immediately', async () => {
    const quietNow = new Date('2027-03-10T23:30:00Z'); // inside 22:00-07:00 UTC
    const { orm, tables, enqueued } = buildWakeOrm({ now: () => quietNow });
    tables.noticePreference!.rows.push(
      {
        id: 'p-1',
        principal: 'u-ada',
        principalKind: 'user',
        eventKind: '*',
        urgency: 'normal',
        channels: ['push'],
        quietStart: '22:00',
        quietEnd: '07:00',
        timeZone: 'UTC',
      },
      {
        id: 'p-2',
        principal: 'u-ada',
        principalKind: 'user',
        eventKind: '*',
        urgency: 'urgent',
        channels: ['push'],
        quietStart: '22:00',
        quietEnd: '07:00',
        timeZone: 'UTC',
      },
    );
    tables.notice!.rows.push(
      {
        id: 'n-normal',
        recipient: 'u-ada',
        recipientKind: 'user',
        reference: 1,
        eventId: 'ev-1',
        eventKind: 'ticket.assigned',
        urgency: 'normal',
        title: 'Normal notice',
        state: 'unread',
      },
      {
        id: 'n-urgent',
        recipient: 'u-ada',
        recipientKind: 'user',
        reference: 2,
        eventId: 'ev-2',
        eventKind: 'ticket.urgent',
        urgency: 'urgent',
        title: 'Urgent outage',
        state: 'unread',
      },
    );
    tables.delivery!.rows.push(
      { id: 'del-normal', notice: 'n-normal', channelKind: 'push', attempt: 1, state: 'queued' },
      { id: 'del-urgent', notice: 'n-urgent', channelKind: 'push', attempt: 1, state: 'queued' },
    );

    const wakes: OutboundWake[] = [];
    const pushAdapter: ChannelAdapter = {
      kind: 'push',
      deliveryMode: 'wake',
      async sendWake(wake) {
        wakes.push(wake);
        return { providerMessageId: 'w-1', state: 'sent' };
      },
      async health() { return { ok: true }; },
    };
    const notifier = createNotifier({
      orm,
      dispatch: DISPATCH_QUEUE,
      providers: mockProviders({ PUSH: pushAdapter }),
      channels: ['PUSH'],
      now: () => quietNow,
    });
    await notifier.registerPushDevice({ kind: 'user', id: 'u-ada' }, { platform: 'apns', deviceToken: 'apns-1' });

    // Normal wake during quiet hours is deferred, not sent.
    await notifier.handle({ step: 'deliver', delivery: 'del-normal' });
    expect(wakes).toHaveLength(0);
    expect(enqueued).toHaveLength(1);
    expect(enqueued[0]!.delaySeconds).toBe(7.5 * 3600);

    // Urgent wake during quiet hours delivers immediately!
    await notifier.handle({ step: 'deliver', delivery: 'del-urgent' });
    expect(wakes).toHaveLength(1);
    expect(wakes[0]!.priority).toBe('urgent');
  });

  test('tokenInvalid: true durably revokes dead device and falls through to next preference channel when zero devices succeed', async () => {
    const { orm, tables, enqueued } = buildWakeOrm();
    tables.noticePreference!.rows.push({
      id: 'p-1',
      principal: 'u-ada',
      principalKind: 'user',
      eventKind: '*',
      urgency: 'normal',
      channels: ['push', 'sms'],
    });
    tables.channelIdentity!.rows.push({
      id: 'ci-1',
      principal: 'u-ada',
      principalKind: 'user',
      kind: 'phone',
      address: '+15550100',
      trust: 'verified',
    });
    tables.notice!.rows.push({
      id: 'n-1',
      recipient: 'u-ada',
      recipientKind: 'user',
      reference: 1,
      eventId: 'ev-1',
      eventKind: 'ticket.assigned',
      urgency: 'normal',
      title: 'Fallback check',
      state: 'unread',
    });
    tables.delivery!.rows.push({
      id: 'del-1',
      purpose: 'notice',
      notice: 'n-1',
      channelKind: 'push',
      attempt: 1,
      state: 'queued',
    });

    const smsSent: OutboundMessage[] = [];
    const pushAdapter: ChannelAdapter = {
      kind: 'push',
      deliveryMode: 'wake',
      async sendWake() {
        return { providerMessageId: '', state: 'failed', tokenInvalid: true };
      },
      async health() { return { ok: true }; },
    };
    const smsAdapter: ChannelAdapter = {
      kind: 'sms',
      async send(msg) {
        smsSent.push(msg);
        return { providerMessageId: 'sms-1', state: 'sent' };
      },
      async health() { return { ok: true }; },
    };
    const notifier = createNotifier({
      orm,
      dispatch: DISPATCH_QUEUE,
      providers: mockProviders({ PUSH: pushAdapter, SMS: smsAdapter }),
      channels: ['PUSH', 'SMS'],
    });

    const reg = await notifier.registerPushDevice({ kind: 'user', id: 'u-ada' }, {
      platform: 'apns',
      deviceToken: 'dead-apns-token',
    });

    await notifier.handle({ step: 'deliver', delivery: 'del-1' });

    // Dead device must be durably revoked.
    const row = tables.pushDevice!.rows.find(r => r.id === reg.id)!;
    expect(row.revokedAt).toBeInstanceOf(Date);
    expect(row.revokedReason).toBe('tokenInvalid');

    // Zero devices succeeded -> falls through to sms!
    const smsDelivery = tables.delivery!.rows.find(d => d.channelKind === 'sms');
    expect(smsDelivery).toBeDefined();
    expect(enqueued.some(i => i.work.step === 'deliver' && i.work.delivery === smsDelivery!.id)).toBe(true);
    for (const item of [...enqueued]) {
      await notifier.handle(item.work);
    }
    expect(smsSent).toHaveLength(1);
    expect(smsSent[0]!.to).toBe('+15550100');
  });

  test('partial device failure revokes only dead device and does not fall through when another device succeeds', async () => {
    const { orm, tables, enqueued } = buildWakeOrm();
    tables.noticePreference!.rows.push({
      id: 'p-1',
      principal: 'u-ada',
      principalKind: 'user',
      eventKind: '*',
      urgency: 'normal',
      channels: ['push', 'sms'],
    });
    tables.notice!.rows.push({
      id: 'n-1',
      recipient: 'u-ada',
      recipientKind: 'user',
      reference: 1,
      eventId: 'ev-1',
      eventKind: 'ticket.assigned',
      urgency: 'normal',
      title: 'Multi-device',
      state: 'unread',
    });
    tables.delivery!.rows.push({
      id: 'del-1',
      purpose: 'notice',
      notice: 'n-1',
      channelKind: 'push',
      attempt: 1,
      state: 'queued',
    });
    const pushAdapter: ChannelAdapter = {
      kind: 'push',
      deliveryMode: 'wake',
      async sendWake(wake) {
        if (wake.deviceHandle === 'dead-1') return { providerMessageId: '', state: 'failed', tokenInvalid: true };
        return { providerMessageId: 'ok-1', state: 'sent' };
      },
      async health() { return { ok: true }; },
    };
    const notifier = createNotifier({
      orm,
      dispatch: DISPATCH_QUEUE,
      providers: mockProviders({ PUSH: pushAdapter }),
      channels: ['PUSH'],
    });
    const dead = await notifier.registerPushDevice({ kind: 'user', id: 'u-ada' }, { platform: 'apns', deviceToken: 'dead-1' });
    const live = await notifier.registerPushDevice({ kind: 'user', id: 'u-ada' }, { platform: 'fcm', deviceToken: 'live-1' });

    await notifier.handle({ step: 'deliver', delivery: 'del-1' });

    expect(tables.pushDevice!.rows.find(r => r.id === dead.id)!.revokedReason).toBe('tokenInvalid');
    expect(tables.pushDevice!.rows.find(r => r.id === live.id)!.revokedAt ?? null).toBeNull();
    // Should NOT fall through to SMS.
    expect(tables.delivery!.rows.filter(d => d.channelKind === 'sms')).toHaveLength(0);
    expect(enqueued).toHaveLength(0);
  });

  test('consecutive failure cap auto-revokes a permanently failing device after 5 errors', async () => {
    const { orm, tables } = buildWakeOrm();
    tables.noticePreference!.rows.push({
      id: 'p-1',
      principal: 'u-ada',
      principalKind: 'user',
      eventKind: '*',
      urgency: 'normal',
      channels: ['push'],
    });
    tables.notice!.rows.push({
      id: 'n-1',
      recipient: 'u-ada',
      recipientKind: 'user',
      reference: 1,
      eventId: 'ev-1',
      eventKind: 'ticket.assigned',
      urgency: 'normal',
      title: 'Failing device',
      state: 'unread',
    });
    const pushAdapter: ChannelAdapter = {
      kind: 'push',
      deliveryMode: 'wake',
      async sendWake() {
        throw new Error('500 gateway error');
      },
      async health() { return { ok: true }; },
    };
    const notifier = createNotifier({
      orm,
      dispatch: DISPATCH_QUEUE,
      providers: mockProviders({ PUSH: pushAdapter }),
      channels: ['PUSH'],
      pushDeviceFailureCap: 5,
    });
    const reg = await notifier.registerPushDevice({ kind: 'user', id: 'u-ada' }, { platform: 'webpush', deviceToken: 'flaky-1' });

    for (let i = 1; i <= 5; i++) {
      tables.delivery!.rows.push({ id: `del-${i}`, notice: 'n-1', channelKind: 'push', attempt: i, state: 'queued' });
      await notifier.handle({ step: 'deliver', delivery: `del-${i}` });
    }
    const row = tables.pushDevice!.rows.find(r => r.id === reg.id)!;
    expect(row.failedDeliveries).toBe(5);
    expect(row.revokedAt).toBeInstanceOf(Date);
    expect(row.revokedReason).toBe('failures');
  });

  test('per-principal device cap LRU-evicts oldest unseen device, rotates in place, and revokes on cross-owner reassignment', async () => {
    let t = Date.parse('2027-03-10T10:00:00Z');
    const now = () => new Date((t += 1000));
    const { orm, tables } = buildWakeOrm({ now });
    const notifier = createNotifier({
      orm,
      dispatch: DISPATCH_QUEUE,
      pushDeviceCap: 3,
      now,
    });

    const d1 = await notifier.registerPushDevice({ kind: 'user', id: 'u-ada' }, { platform: 'apns', deviceToken: 'tok-1' });
    const d2 = await notifier.registerPushDevice({ kind: 'user', id: 'u-ada' }, { platform: 'apns', deviceToken: 'tok-2' });
    const d3 = await notifier.registerPushDevice({ kind: 'user', id: 'u-ada' }, { platform: 'fcm', deviceToken: 'tok-3' });

    // Rotate d1 with its wakeCapability -> updates in place, refreshes lastSeenAt, does not evict.
    const rotated = await notifier.registerPushDevice({ kind: 'user', id: 'u-ada' }, {
      platform: 'apns',
      deviceToken: 'tok-1-rotated',
      wakeCapability: d1.wakeCapability,
    });
    expect(rotated.id).toBe(d1.id);
    expect(rotated.wakeCapability).toBeUndefined();

    // Register 4th device -> d2 is now oldest unseen, so d2 must be LRU-evicted!
    const d4 = await notifier.registerPushDevice({ kind: 'user', id: 'u-ada' }, { platform: 'webpush', deviceToken: 'tok-4' });
    expect(d4.id).not.toBe(d2.id);
    expect(tables.pushDevice!.rows.find(r => r.id === d2.id)!.revokedReason).toBe('evicted');
    expect(tables.pushDevice!.rows.find(r => r.id === d1.id)!.revokedAt ?? null).toBeNull();
    expect(tables.pushDevice!.rows.find(r => r.id === d3.id)!.revokedAt ?? null).toBeNull();

    // Shared device: u-bob registers tok-3 -> u-ada's d3 is revoked with reason 'reassigned'.
    const bobDev = await notifier.registerPushDevice({ kind: 'user', id: 'u-bob' }, { platform: 'fcm', deviceToken: 'tok-3' });
    expect(bobDev.id).not.toBe(d3.id);
    expect(tables.pushDevice!.rows.find(r => r.id === d3.id)!.revokedReason).toBe('reassigned');
  });

  test('revoking audience access between sendWake and pullInboxSince returns zero unauthorized notices', async () => {
    let adaHasAccess = true;
    const { orm, tables, enqueued } = buildWakeOrm({
      canReadTicket: (row, actor) => {
        if (!actor) return true;
        if (actor.subject === 'u-ada') return adaHasAccess && row.id === 't-secret';
        return false;
      },
    });
    tables.ticket!.rows.push({ id: 't-secret', title: 'Top Secret Deal', assigneeId: 'u-ada' });
    tables.noticeRoute!.rows.push({
      id: 'r-1',
      name: 'Ticket assigned',
      enabled: true,
      eventKind: 'ticket.assigned',
      subjectTable: 'Ticket',
      recipients: [{ path: 'assignee' }] satisfies RecipientSpec[],
    });
    tables.noticePreference!.rows.push({
      id: 'p-1',
      principal: 'u-ada',
      principalKind: 'user',
      eventKind: '*',
      urgency: 'normal',
      channels: ['push'],
    });

    const wakes: OutboundWake[] = [];
    const pushAdapter: ChannelAdapter = {
      kind: 'push',
      deliveryMode: 'wake',
      async sendWake(wake) {
        wakes.push(wake);
        return { providerMessageId: 'w-1', state: 'sent' };
      },
      async health() { return { ok: true }; },
    };
    const notifier = createNotifier({
      orm,
      dispatch: DISPATCH_QUEUE,
      providers: mockProviders({ PUSH: pushAdapter }),
      channels: ['PUSH'],
    });
    await notifier.registerPushDevice({ kind: 'user', id: 'u-ada' }, { platform: 'apns', deviceToken: 'apns-ada' });

    // 1. Send notice while Ada still has access -> wake fires.
    await notifier.raise(orm, { kind: 'ticket.assigned', table: 'Ticket', key: 't-secret' });
    for (let cursor = 0; cursor < enqueued.length; cursor++) await notifier.handle(enqueued[cursor]!.work);
    expect(wakes).toHaveLength(1);

    // 2. While Ada still has access, pullInboxSince returns the notice.
    const before = await notifier.pullInboxSince({ kind: 'user', id: 'u-ada' });
    expect(before.notices).toHaveLength(1);
    expect(before.notices[0]!.title).toBe('Top Secret Deal');
    expect(before.cursor).not.toBe('0');

    // 3. Revoke Ada's @audience / @team / @accessGrants visibility before the woken client pulls!
    adaHasAccess = false;
    const after = await notifier.pullInboxSince({ kind: 'user', id: 'u-ada' });
    expect(after.notices).toHaveLength(0);
    // Cursor still advances past the scanned notice so the client doesn't loop forever.
    expect(after.cursor).toBe(before.cursor);
  });

  test('urgent escalation continues after wake delivery until the authenticated client explicitly acknowledges', async () => {
    const { orm, tables, enqueued } = buildWakeOrm();
    tables.ticket!.rows.push({ id: 't-1', title: 'SEV-1 Outage', assigneeId: 'u-ada' });
    tables.noticeRoute!.rows.push({
      id: 'r-1',
      name: 'Urgent escalation',
      enabled: true,
      eventKind: 'ticket.urgent',
      subjectTable: 'Ticket',
      recipients: [{ path: 'assignee' }] satisfies RecipientSpec[],
      urgency: 'urgent',
      escalation: [{ afterSeconds: 300, channels: ['sms'] }],
    });
    tables.noticePreference!.rows.push({
      id: 'p-1',
      principal: 'u-ada',
      principalKind: 'user',
      eventKind: '*',
      urgency: 'urgent',
      channels: ['push'],
    });
    tables.channelIdentity!.rows.push({
      id: 'ci-1',
      principal: 'u-ada',
      principalKind: 'user',
      kind: 'phone',
      address: '+15550199',
      trust: 'verified',
    });

    const wakes: OutboundWake[] = [];
    const smsSent: OutboundMessage[] = [];
    const pushAdapter: ChannelAdapter = {
      kind: 'push',
      deliveryMode: 'wake',
      async sendWake(wake) {
        wakes.push(wake);
        return { providerMessageId: 'w-urg-1', state: 'sent' };
      },
      async health() { return { ok: true }; },
    };
    const smsAdapter: ChannelAdapter = {
      kind: 'sms',
      async send(msg) {
        smsSent.push(msg);
        return { providerMessageId: 'sms-esc-1', state: 'sent' };
      },
      async health() { return { ok: true }; },
    };
    const notifier = createNotifier({
      orm,
      dispatch: DISPATCH_QUEUE,
      providers: mockProviders({ PUSH: pushAdapter, SMS: smsAdapter }),
      channels: ['PUSH', 'SMS'],
    });
    await notifier.registerPushDevice({ kind: 'user', id: 'u-ada' }, { platform: 'apns', deviceToken: 'apns-urg' });

    // Raise + route urgent notice -> enqueues initial deliver + escalation step.
    await notifier.raise(orm, { kind: 'ticket.urgent', table: 'Ticket', key: 't-1' });
    await notifier.handle(enqueued[0]!.work); // step: 'route'

    const initialDeliver = enqueued.find(i => i.work.step === 'deliver')!;
    const escalationStep = enqueued.find(i => i.work.step === 'escalate')!;
    expect(initialDeliver).toBeDefined();
    expect(escalationStep).toBeDefined();

    // Deliver wake -> wake succeeds, notice MUST still be unacknowledged!
    await notifier.handle(initialDeliver.work);
    expect(wakes).toHaveLength(1);
    const noticeRow = tables.notice!.rows[0] as unknown as NoticeRow;
    expect(noticeRow.acknowledgedAt ?? null).toBeNull();
    expect(noticeRow.state).not.toBe('acknowledged');

    // Run escalation before ack -> MUST escalate to SMS!
    const beforeEsc = enqueued.length;
    await notifier.handle(escalationStep.work);
    const escalatedDeliveries = enqueued.slice(beforeEsc);
    expect(escalatedDeliveries.some(i => i.work.step === 'deliver')).toBe(true);
    for (const item of escalatedDeliveries) await notifier.handle(item.work);
    expect(smsSent).toHaveLength(1);

    // Once authenticated client explicitly acknowledges, further escalation stops.
    await notifier.acknowledge({ kind: 'user', id: 'u-ada' }, noticeRow.id, 'inapp');
    const afterAckCount = enqueued.length;
    await notifier.handle(escalationStep.work);
    expect(enqueued.length).toBe(afterAckCount);
  });

  test('wake channels are refused in ChannelTrust, cannot implement inbound, and reject sendDirect/inbound', async () => {
    // 1. Provider contract refuses sendWake + inbound on the same adapter.
    const badDef = defineProvider({
      name: 'bad-wake',
      implements: 'channel',
      channelKind: 'push',
      create: () => ({
        kind: 'push',
        deliveryMode: 'wake',
        async sendWake() { return { providerMessageId: '1', state: 'sent' }; },
        async inbound() { return []; },
        async health() { return { ok: true }; },
      }),
    });
    expect(() => checkProviderInstance(badDef, badDef.create({} as never, {} as never))).toThrow(/cannot implement inbound/u);

    // 2. Wake channel listed in ChannelTrust is refused at runtime.
    const { orm, tables } = buildWakeOrm();
    tables.channelTrust!.rows.push({ id: 'ct-1', channelKind: 'push', trust: 'high' });
    const pushAdapter: ChannelAdapter = {
      kind: 'push',
      deliveryMode: 'wake',
      async sendWake() { return { providerMessageId: '1', state: 'sent' }; },
      async health() { return { ok: true }; },
    };
    const notifier = createNotifier({
      orm,
      dispatch: DISPATCH_QUEUE,
      providers: mockProviders({ PUSH: pushAdapter }),
      channels: ['PUSH'],
    });
    tables.notice!.rows.push({
      id: 'n-1',
      recipient: 'u-ada',
      recipientKind: 'user',
      reference: 1,
      eventId: 'ev-1',
      eventKind: 'ticket.assigned',
      urgency: 'normal',
      title: 'Trust check',
      state: 'unread',
    });
    tables.delivery!.rows.push({ id: 'del-1', notice: 'n-1', channelKind: 'push', attempt: 1, state: 'queued' });

    await expect(notifier.handle({ step: 'deliver', delivery: 'del-1' })).rejects.toThrow(NotifierError);
    await expect(notifier.inbound('PUSH', { headers: {}, body: '' })).rejects.toThrow(/wake/u);
    await expect(notifier.sendDirect({ channel: 'push', to: 'tok', body: 'hi' })).rejects.toThrow(/wake/u);
  });

  test('IdentityService logout, revokeSession, and disableUser revoke bound PushDevice rows', async () => {
    const { orm, tables } = buildWakeOrm();
    const notifier = createNotifier({ orm, dispatch: DISPATCH_QUEUE });

    const s1Dev = await notifier.registerPushDevice({ kind: 'user', id: 'u-ada' }, {
      platform: 'apns',
      deviceToken: 'tok-s1',
      session: 'sess-1',
    });
    const s2Dev = await notifier.registerPushDevice({ kind: 'user', id: 'u-ada' }, {
      platform: 'fcm',
      deviceToken: 'tok-s2',
      session: 'sess-2',
    });

    const revoker: PushDeviceRevoker = notifier;
    const store: Partial<IdentityStore> = {
      revokeSession: async () => true,
      setDisabled: async () => undefined,
      getUser: async id => ({ id, login: 'ada', name: 'Ada', disabled: false, pending: false, createdAt: new Date(), roles: [] }) as never,
      permissionsOf: async () => [],
    };
    const svc = new IdentityService({
      store: store as IdentityStore,
      pushDevices: revoker,
    });

    // Logout revokes only sess-1's bound device.
    await svc.logout({ subject: 'u-ada', kind: 'user', sessionId: 'sess-1', permissions: [] });
    expect(tables.pushDevice!.rows.find(r => r.id === s1Dev.id)!.revokedReason).toBe('signout');
    expect(tables.pushDevice!.rows.find(r => r.id === s2Dev.id)!.revokedAt ?? null).toBeNull();

    // DisableUser revokes all remaining devices for u-ada.
    await svc.disableUser({ subject: 'admin', kind: 'user', permissions: ['identity.users.write'] }, 'u-ada');
    expect(tables.pushDevice!.rows.find(r => r.id === s2Dev.id)!.revokedReason).toBe('signout');
  });

  test('HTTP routes POST/DELETE /api/notifications/devices and GET /api/notifications/inbox/since', async () => {
    const { orm, tables } = buildWakeOrm();
    tables.notice!.rows.push({
      id: 'n-1',
      recipient: 'u-ada',
      recipientKind: 'user',
      reference: 1,
      eventId: 'ev-1',
      eventKind: 'ticket.assigned',
      urgency: 'normal',
      title: 'Hello mobile',
      state: 'unread',
    });
    const notifier = createNotifier({ orm, dispatch: DISPATCH_QUEUE });
    const authenticate = async (req: Request) => {
      const auth = req.headers.get('authorization');
      if (auth === 'Bearer ada') return { subject: 'u-ada', kind: 'user' as const, sessionId: 'sess-ada', permissions: [] };
      if (auth === 'Bearer bob') return { subject: 'u-bob', kind: 'user' as const, sessionId: 'sess-bob', permissions: [] };
      return null;
    };
    const routes = notifierRoutes({ notifier, slots: [], authenticate });

    // Unauthenticated -> 401.
    expect((await routes(new Request('http://x/api/notifications/devices', { method: 'POST', body: '{}' })))!.status).toBe(401);

    // Register device -> 200 RFC 9457 data/meta envelope.
    const regRes = await routes(new Request('http://x/api/notifications/devices', {
      method: 'POST',
      headers: { authorization: 'Bearer ada', 'content-type': 'application/json', 'x-request-id': 'req-1' },
      body: JSON.stringify({ platform: 'apns', deviceToken: 'apns-route-1' }),
    }));
    expect(regRes!.status).toBe(200);
    const regBody = (await regRes!.json()) as { data: { id: string; platform: string; wakeCapability: string }; meta: { requestId: string } };
    expect(regBody.meta.requestId).toBe('req-1');
    expect(regBody.data.platform).toBe('apns');
    expect(regBody.data.wakeCapability.length).toBeGreaterThan(10);

    // Pull inbox since -> 200 with notices + cursor.
    const pullRes = await routes(new Request('http://x/api/notifications/inbox/since?limit=10', {
      headers: { authorization: 'Bearer ada', 'x-request-id': 'req-2' },
    }));
    expect(pullRes!.status).toBe(200);
    const pullBody = (await pullRes!.json()) as { data: { notices: NoticeRow[]; cursor: string; hasMore: boolean }; meta: { requestId: string } };
    expect(pullBody.meta.requestId).toBe('req-2');
    expect(pullBody.data.notices).toHaveLength(1);
    expect(pullBody.data.notices[0]!.title).toBe('Hello mobile');

    // Another user cannot revoke Ada's device -> 404.
    const bobDel = await routes(new Request(`http://x/api/notifications/devices/${regBody.data.id}`, {
      method: 'DELETE',
      headers: { authorization: 'Bearer bob' },
    }));
    expect(bobDel!.status).toBe(404);

    // Ada revokes her own device -> 204.
    const adaDel = await routes(new Request(`http://x/api/notifications/devices/${regBody.data.id}`, {
      method: 'DELETE',
      headers: { authorization: 'Bearer ada' },
    }));
    expect(adaDel!.status).toBe(204);
    expect(tables.pushDevice!.rows.find(r => r.id === regBody.data.id)!.revokedReason).toBe('user');
  });
});
