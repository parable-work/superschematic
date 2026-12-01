import { describe, expect, test } from 'bun:test';
import { createLogger } from './logger.js';
import { NotifierError, createNotifier, normaliseAddress, quietDelaySeconds, sameId, type NoticeRow, type RecipientSpec } from './notify.js';

// The notifier's pure parts (D153). Its routing, deliveries and replies run
// against Postgres in TestNotificationsEndToEnd (internal/generator/tsgen).

describe('normaliseAddress', () => {
  test('an email address is lower case, a phone number + and its digits, a handle trimmed', () => {
    expect(normaliseAddress('email', ' Ann@Example.TEST ')).toBe('ann@example.test');
    expect(normaliseAddress('phone', '+1 (555) 010-0001')).toBe('+15550100001');
    expect(normaliseAddress('phone', '0044 20 7946 0000')).toBe('+442079460000');
    expect(normaliseAddress('handle', ' @ann ')).toBe('@ann');
  });
});

describe('quietDelaySeconds', () => {
  const at = (iso: string) => new Date(iso);
  test('a time inside a window across midnight waits for its end, in the zone', () => {
    expect(quietDelaySeconds(at('2027-03-10T23:30:00Z'), 'UTC', '22:00', '07:00')).toBe(7.5 * 3600);
    expect(quietDelaySeconds(at('2027-03-11T06:59:00Z'), 'UTC', '22:00', '07:00')).toBe(60);
    // 23:30 UTC is 00:30 in Paris in March, still quiet there.
    expect(quietDelaySeconds(at('2027-03-10T23:30:00Z'), 'Europe/Paris', '22:00', '07:00')).toBe(6.5 * 3600);
  });
  test('a time outside the window, or no window, waits for nothing', () => {
    expect(quietDelaySeconds(at('2027-03-10T12:00:00Z'), 'UTC', '22:00', '07:00')).toBe(0);
    expect(quietDelaySeconds(at('2027-03-10T12:00:00Z'), 'UTC', '12:00', '13:00')).toBe(3600);
    expect(quietDelaySeconds(at('2027-03-10T12:00:00Z'), 'UTC', null, null)).toBe(0);
    expect(quietDelaySeconds(at('2027-03-10T12:00:00Z'), 'UTC', '09:00', '09:00')).toBe(0);
  });
  test('a window stored as a Temporal.Time, HH:MM:SS, reads as its HH:MM', () => {
    expect(quietDelaySeconds(at('2027-03-10T23:30:00Z'), 'UTC', '22:00:00', '07:00:00')).toBe(7.5 * 3600);
    expect(quietDelaySeconds(at('2027-03-10T12:00:00Z'), 'UTC', '12:00:00', '13:00:00')).toBe(3600);
  });
});

describe('sameId', () => {
  test('a UUID reads alike in either form', () => {
    const hyphenated = '0f8b6c4e-1b2a-4c3d-9e8f-123456789abc';
    const base62 = sameId(hyphenated);
    expect(base62).not.toBe(hyphenated);
    expect(sameId(base62)).toBe(base62);
    expect(sameId(hyphenated.toUpperCase())).toBe(base62);
    expect(sameId('SMS')).toBe('SMS');
  });
});

describe('createNotifier', () => {
  test('an ORM without the parts routing writes is refused', () => {
    expect(() => createNotifier({ orm: {}, dispatch: {} as never })).toThrow('@notifier("inbox")');
  });
  test('its errors are NotifierErrors', () => {
    expect(new NotifierError('x').name).toBe('NotifierError');
  });
});

interface MockTableConfig {
  readonly def: Record<string, unknown>;
  readonly rows: Record<string, unknown>[];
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
    }
  }
  return true;
}

function mockRepo(cfg: MockTableConfig) {
  let seq = 0;
  return {
    def: cfg.def,
    async findOne(filter?: Record<string, unknown>) {
      return cfg.rows.find(r => matchesFilter(r, filter)) ?? null;
    },
    async findMany(filter?: Record<string, unknown>) {
      const rows = cfg.rows.filter(r => matchesFilter(r, filter));
      return { rows, total: rows.length };
    },
    async createOne(input: Record<string, unknown>) {
      const row = { id: `row-${++seq}`, ...input };
      cfg.rows.push(row);
      return row;
    },
    async updateOne(id: unknown, patch: Record<string, unknown>) {
      const row = cfg.rows.find(r => r.id === id);
      if (row) Object.assign(row, patch);
      return row ?? null;
    },
    async updateMany() {
      return 0;
    },
    async deleteOne() {},
    async deleteMany() {
      return 0;
    },
  };
}

function mockRoutingOrm(routes: Record<string, unknown>[], tickets: Record<string, unknown>[], projects: Record<string, unknown>[] = []) {
  const notices: Record<string, unknown>[] = [];
  const deliveries: Record<string, unknown>[] = [];
  const accounts: Record<string, unknown>[] = [{ id: 'u-ann' }, { id: 'u-ben' }, { id: 'u-cal' }];
  const orm: Record<string, unknown> = {
    account: mockRepo({ def: { name: 'Account', key: 'id' }, rows: accounts }),
    project: mockRepo({
      def: {
        name: 'Project',
        key: 'id',
        relations: [{ field: 'lead', column: 'leadId', target: 'account', probe: '' }],
      },
      rows: projects,
    }),
    ticket: mockRepo({
      def: {
        name: 'Ticket',
        key: 'id',
        events: [{ kind: 'ticket.assigned', urgency: 'normal', title: 'title' }],
        relations: [
          { field: 'assignee', column: 'assigneeId', target: 'account', probe: '' },
          { field: 'project', column: 'projectId', target: 'project', probe: '' },
        ],
      },
      rows: tickets,
    }),
    notice: mockRepo({ def: { name: 'Notice', key: 'id', notifier: 'inbox' }, rows: notices }),
    delivery: mockRepo({ def: { name: 'Delivery', key: 'id', notifier: 'deliveries' }, rows: deliveries }),
    noticeRoute: mockRepo({ def: { name: 'NoticeRoute', key: 'id', notifier: 'routes' }, rows: routes }),
  };
  orm.asSystem = () => orm;
  orm.as = () => orm;
  orm.transaction = async (fn: (tx: unknown) => Promise<unknown>) => fn(orm);
  return { orm, notices: notices as unknown as NoticeRow[] };
}

describe('recipient path parity and zero-recipient warnings', () => {
  test('a to-one relation resolves alike by field name and by key member, single-hop and multi-hop', async () => {
    const routes = [
      { id: 'r-1', name: 'By field', enabled: true, eventKind: 'ticket.assigned', subjectTable: 'Ticket', recipients: [{ path: 'assignee' }] satisfies RecipientSpec[] },
      { id: 'r-2', name: 'By key', enabled: true, eventKind: 'ticket.assigned', subjectTable: 'Ticket', recipients: [{ path: 'assigneeId' }] satisfies RecipientSpec[] },
      { id: 'r-3', name: 'Multi-hop field', enabled: true, eventKind: 'ticket.assigned', subjectTable: 'Ticket', recipients: [{ path: 'project.lead' }] satisfies RecipientSpec[] },
      { id: 'r-4', name: 'Multi-hop key', enabled: true, eventKind: 'ticket.assigned', subjectTable: 'Ticket', recipients: [{ path: 'project.leadId' }] satisfies RecipientSpec[] },
    ];
    const tickets = [{ id: 't-1', title: 'Fix valve', assigneeId: 'u-ben', projectId: 'p-1' }];
    const projects = [{ id: 'p-1', leadId: 'u-cal' }];
    const { orm, notices } = mockRoutingOrm(routes, tickets, projects);
    const warnings: Record<string, unknown>[] = [];
    const log = createLogger({}, { level: 'warn', write: line => warnings.push(JSON.parse(line) as Record<string, unknown>) });
    const notifier = createNotifier({ orm, dispatch: {} as never, log });

    await notifier.handle({
      step: 'route',
      event: { id: 'ev-1', table: 'Ticket', key: 't-1', kind: 'ticket.assigned', payload: {}, at: 0 },
    });

    expect(notices.map(n => n.recipient).sort()).toEqual(['u-ben', 'u-cal']);
    expect(warnings).toEqual([]);
  });

  test('a matched route resolving zero recipients logs a structured warning and completes cleanly', async () => {
    const routes = [
      { id: 'r-missing', name: 'Broken route', enabled: true, eventKind: 'ticket.assigned', subjectTable: 'Ticket', recipients: [{ path: 'nonexistent' }] satisfies RecipientSpec[] },
      { id: 'r-null', name: 'Unassigned route', enabled: true, eventKind: 'ticket.assigned', subjectTable: 'Ticket', recipients: [{ path: 'assignee' }] satisfies RecipientSpec[] },
    ];
    const tickets = [{ id: 't-1', title: 'Fix valve', assigneeId: null, projectId: null }];
    const { orm, notices } = mockRoutingOrm(routes, tickets);
    const warnings: Record<string, unknown>[] = [];
    const log = createLogger({}, { level: 'warn', write: line => warnings.push(JSON.parse(line) as Record<string, unknown>) });
    const notifier = createNotifier({ orm, dispatch: {} as never, log });

    await expect(
      notifier.handle({
        step: 'route',
        event: { id: 'ev-2', table: 'Ticket', key: 't-1', kind: 'ticket.assigned', payload: {}, at: 0 },
      })
    ).resolves.toBeUndefined();

    expect(notices).toEqual([]);
    expect(warnings.length).toBe(2);
    expect(warnings[0]).toMatchObject({
      level: 'warn',
      msg: 'route resolved no recipients',
      route: 'Broken route',
      routeId: 'r-missing',
      eventKind: 'ticket.assigned',
      subjectTable: 'Ticket',
      paths: ['nonexistent'],
    });
    expect(warnings[1]).toMatchObject({
      level: 'warn',
      msg: 'route resolved no recipients',
      route: 'Unassigned route',
      routeId: 'r-null',
      eventKind: 'ticket.assigned',
      subjectTable: 'Ticket',
      paths: ['assignee'],
    });
  });

  test('a route that only dispatches an agent does not emit a zero-recipient warning', async () => {
    const routes = [
      { id: 'r-agent', name: 'Triage agent', enabled: true, eventKind: 'ticket.assigned', subjectTable: 'Ticket', recipients: [{ agent: 'triage' }] satisfies RecipientSpec[] },
    ];
    const tickets = [{ id: 't-1', title: 'Fix valve', assigneeId: null }];
    const { orm, notices } = mockRoutingOrm(routes, tickets);
    const warnings: Record<string, unknown>[] = [];
    const requested: string[] = [];
    const log = createLogger({}, { level: 'warn', write: line => warnings.push(JSON.parse(line) as Record<string, unknown>) });
    const notifier = createNotifier({
      orm,
      dispatch: {} as never,
      log,
      agents: {
        async request(_tx, input) {
          requested.push(input.agent);
        },
      },
    });

    await notifier.handle({
      step: 'route',
      event: { id: 'ev-3', table: 'Ticket', key: 't-1', kind: 'ticket.assigned', payload: {}, at: 0 },
    });

    expect(requested).toEqual(['triage']);
    expect(notices).toEqual([]);
    expect(warnings).toEqual([]);
  });
});
