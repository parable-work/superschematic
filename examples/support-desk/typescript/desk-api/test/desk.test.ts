// The desk end to end: the generated server, the database's generated
// schema and the import job, reached as the site reaches them.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { ApiError, type DeskApiSDK } from '@desk/desk-api-sdk';
import { DeskApiLive } from '@desk/desk-api-sdk/live';
import { TicketPriority, TicketStatusState, type CustomerView, type TicketView } from '@desk/desk-api-types/types';
import { parseCreateCustomerInputJson } from '@desk/desk-api-types';
import helpdesk from '../../../testdata/old-helpdesk.json';
import { startDesk, type Desk } from './desk.ts';

let desk: Desk;
let ada: DeskApiSDK; // the administrator
let ben: DeskApiSDK; // an agent
let cleo: DeskApiSDK; // another agent
let customer: CustomerView;

beforeAll(async () => {
  desk = await startDesk();
  ada = await desk.join('Ada');
  ben = await desk.join('Ben');
  cleo = await desk.join('Cleo');
  customer = await addCustomer('Quill and Co');
}, 60_000);

afterAll(() => desk?.stop());

/** Adds a customer whose email address is made from their name. */
function addCustomer(name: string): Promise<CustomerView> {
  return ben.customers.createCustomer(parseCreateCustomerInputJson({ name, email: `${name.toLowerCase().replaceAll(' ', '-')}@example.test` }));
}

function openTicket(subject: string, more: { priority?: TicketPriority; audience?: 'private' } = {}): Promise<TicketView> {
  return ben.tickets.openTicket({ customerId: customer.id, subject, body: 'Please help.', ...more });
}

/** The status and code a call was refused with. */
async function refusal(call: Promise<unknown>): Promise<{ status: number; code?: string }> {
  const error = await call.then(
    () => undefined,
    (thrown: unknown) => thrown
  );
  if (!(error instanceof ApiError)) throw new Error(`expected a refusal, not ${error}`);
  return { status: error.statusCode, code: error.code };
}

async function collect<T>(items: AsyncIterable<T>): Promise<T[]> {
  const all: T[] = [];
  for await (const item of items) all.push(item);
  return all;
}

describe('people', () => {
  test('the first is the administrator, and one after is an agent', async () => {
    const rolesOf = async (sdk: DeskApiSDK) => (await sdk.account.me()).roles.map(role => String(role.name)).sort();
    expect(await rolesOf(ada)).toEqual(['admin', 'agent']);
    expect(await rolesOf(ben)).toEqual(['agent']);
    expect((await refusal(ben.reports.customerLoad({ days: 7 }))).status).toBe(403);
  });
});

describe('customers', () => {
  test('are read a page at a time, sorted, searched and filtered', async () => {
    for (const name of ['Page A', 'Page B', 'Page C']) await addCustomer(name);
    const first = await ben.customers.listCustomers({ q: 'Page', sort: '-name', limit: 2 });
    expect(first.items.map(item => item.name)).toEqual(['Page C', 'Page B']);
    const second = await ben.customers.listCustomers({ q: 'Page', sort: '-name', limit: 2, cursor: first.next });
    expect(second.items.map(item => item.name)).toEqual(['Page A']);
    expect(second.next).toBeNull();
    // The iterator asks for the pages itself.
    expect(await collect(ben.customers.listCustomersAll({ q: 'Page', limit: 1 }))).toHaveLength(3);
    const found = await ben.customers.listCustomers({ filter: { email: 'page-b@example.test' } });
    expect(found.items.map(item => item.name)).toEqual(['Page B']);
  });
});

describe('tickets', () => {
  test('an edit made on an old version is refused, and made again on the new one', async () => {
    const read = await openTicket('Two people edit');
    await cleo.tickets.updateTicket(read.id, { priority: TicketPriority.Urgent }, { ifMatch: read._version });

    const edit = { subject: 'Two people edited' };
    expect((await refusal(ben.tickets.updateTicket(read.id, edit, { ifMatch: read._version }))).status).toBe(409);

    const newer = await ben.tickets.getTicket(read.id);
    expect(newer.subject).toBe('Two people edit');
    const saved = await ben.tickets.updateTicket(read.id, edit, { ifMatch: newer._version });
    expect(saved).toMatchObject({ subject: 'Two people edited', priority: TicketPriority.Urgent });
  });

  test('a live list shows what someone else did', async () => {
    const live = new DeskApiLive(cleo);
    const list = live.tickets.listTicketsPages({ q: 'Seen live' });
    const seen = (check: (tickets: TicketView[]) => boolean) =>
      new Promise<void>(resolve => {
        const look = () => {
          const state = list.getSnapshot();
          if (state.status === 'success' && check(state.data)) resolve();
        };
        stops.push(list.subscribe(look));
        look();
      });
    const stops: (() => void)[] = [];
    await seen(tickets => tickets.length === 0);

    const ticket = await openTicket('Seen live');
    await seen(tickets => tickets[0]?.id === ticket.id && tickets[0].status === 'open');
    await ben.ticket.status.transition(ticket.id, { to: TicketStatusState.Pending });
    await seen(tickets => tickets[0]?.status === 'pending');
    for (const stop of stops) stop();
  }, 20_000);

  test('solving writes the reply and moves the ticket, both or neither', async () => {
    const ticket = await openTicket('To be solved');
    const solved = await ben.tickets.solveTicket(ticket.id, { reply: 'Fixed in today’s release.' });
    expect(solved).toMatchObject({ status: 'solved', customer: { name: customer.name } });

    // It is solved already: the move is refused, and the second reply is not kept.
    expect((await refusal(ben.tickets.solveTicket(ticket.id, { reply: 'Again.' }))).status).toBe(409);
    const comments = await collect(ben.comments.listCommentsAll(ticket.id));
    expect(comments.map(comment => comment.body)).toEqual(['Fixed in today’s release.']);
  });

  test('a closed ticket is reopened by one who may', async () => {
    const ticket = await openTicket('To be closed');
    await ben.tickets.solveTicket(ticket.id, { reply: 'Done.' });
    await ben.ticket.status.transition(ticket.id, { to: TicketStatusState.Closed });
    expect((await refusal(ben.ticket.status.transition(ticket.id, { to: TicketStatusState.Open }))).status).toBe(403);
    await ada.ticket.status.transition(ticket.id, { to: TicketStatusState.Open });
    expect((await ben.tickets.getTicket(ticket.id)).status).toBe('open');
  });

  test('a private one is its opener’s alone, comments and all', async () => {
    const ticket = await openTicket('Between us', { audience: 'private' });
    await ben.comments.addComment(ticket.id, { body: 'A note to myself.' });
    expect((await refusal(cleo.tickets.getTicket(ticket.id))).status).toBe(404);
    expect(await collect(cleo.tickets.listTicketsAll({ q: 'Between us' }))).toEqual([]);
    expect(await collect(cleo.comments.listCommentsAll(ticket.id))).toEqual([]);
    expect((await refusal(cleo.comments.addComment(ticket.id, { body: 'Hello?' }))).status).toBeOneOf([403, 404]);
    expect((await refusal(cleo.tickets.solveTicket(ticket.id, { reply: 'Mine now.' }))).status).toBeOneOf([403, 404]);
    expect(await collect(ben.tickets.listTicketsAll({ q: 'Between us' }))).toHaveLength(1);
  });
});

test('the report counts each customer’s tickets, but none its reader may not read', async () => {
  const busy = await addCustomer('Busy Bee');
  const open = (subject: string, audience?: string) => ben.tickets.openTicket({ customerId: busy.id, subject, body: 'Please help.', audience });
  const first = await open('One');
  await open('Two');
  await open('Hidden', 'private');
  await ben.comments.addComment(first.id, { body: 'Looking.' });
  await ben.tickets.solveTicket(first.id, { reply: 'Solved.' });

  const row = (await ada.reports.customerLoad({ days: 1 })).find(each => each.customerId === busy.id);
  expect(row).toMatchObject({ customerName: 'Busy Bee', tickets: 2, unsolved: 1, comments: 2 });
});

test('an import keeps the old times, and a second one writes only what changed', async () => {
  let customers = helpdesk.customers;
  const old = Bun.serve({ port: 0, fetch: () => Response.json({ ...helpdesk, customers }) });
  try {
    await desk.runImport(old.url.href);
    const imported = await collect(ben.tickets.listTicketsAll({ filter: { createdAt: { lt: '2026-04-01T00:00:00Z' } }, sort: 'createdAt' }));
    expect(imported.map(ticket => ticket.subject)).toEqual(helpdesk.tickets.map(ticket => ticket.subject));
    expect(imported.map(ticket => ticket.updatedAt.toISOString())).toEqual(helpdesk.tickets.map(ticket => new Date(ticket.updatedAt).toISOString()));

    // Someone works on a copied ticket, and the old helpdesk renames a customer.
    const [ticket] = imported;
    await ben.tickets.updateTicket(ticket!.id, { priority: TicketPriority.Urgent });
    customers = customers.map((each, i) => (i === 0 ? { ...each, company: 'Harbor Bakery and Cafe' } : each));
    await desk.runImport(old.url.href);

    expect((await ben.tickets.getTicket(ticket!.id)).priority).toBe(TicketPriority.Urgent);
    const after = await collect(ben.customers.listCustomersAll({ filter: { email: { in: customers.map(each => each.email) } } }));
    expect(after.map(each => each.company ?? undefined).sort()).toEqual(customers.map(each => each.company).sort());
    expect(await collect(ben.tickets.listTicketsAll({ filter: { createdAt: { lt: '2026-04-01T00:00:00Z' } } }))).toHaveLength(helpdesk.tickets.length);
  } finally {
    await old.stop(true);
  }
}, 60_000);
